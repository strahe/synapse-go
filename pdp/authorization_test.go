package pdp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/strahe/synapse-go/piece"
)

func restrictedServer(t *testing.T, h http.HandlerFunc) (*Client, *httptest.Server) {
	t.Helper()
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	c, err := New(srv.URL, WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatal(err)
	}
	c.retryDelayFn = noRetryDelay
	c.pullQueueFullDelayFn = func(error) time.Duration { return 0 }
	return c, srv
}

func TestUploadRestrictedBeforeReading(t *testing.T) {
	var probes atomic.Int32
	upload := &streamingUploadHandler{t: t}
	c, _ := restrictedServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/version" {
			version := "1.29.5+mainnet"
			if probes.Add(1) != 2 {
				version = "1.29.4"
			}
			_, _ = io.WriteString(w, version)
			return
		}
		upload.ServeHTTP(w, r)
	})
	data := bytes.NewReader(bytes.Repeat([]byte{0xab}, 512))
	for _, mode := range []ReadMode{"unsupported", ReadRestricted} {
		if _, err := c.UploadPieceStreaming(t.Context(), data, UploadPieceStreamingOptions{ReadMode: mode}); err == nil || data.Len() != 512 || upload.uuid != "" {
			t.Fatalf("read mode %q: err=%v, left=%d, uuid=%q", mode, err, data.Len(), upload.uuid)
		}
	}
	got, err := c.UploadPieceStreaming(t.Context(), data, UploadPieceStreamingOptions{ReadMode: ReadRestricted})
	if err != nil {
		t.Fatal(err)
	}
	if probes.Load() != 2 || upload.finalizeRead != ReadRestricted || upload.finalizePieceCID != got.PieceCID.String() {
		t.Fatalf("probes=%d mode=%q piece=%q", probes.Load(), upload.finalizeRead, upload.finalizePieceCID)
	}
	data.Reset([]byte{1})
	if _, err := c.UploadPieceStreaming(t.Context(), data, UploadPieceStreamingOptions{ReadMode: ReadRestricted}); !errors.Is(err, ErrRestrictedUnsupported) || data.Len() != 1 {
		t.Fatalf("upload after downgrade: err=%v, unread=%d", err, data.Len())
	}
}

func TestRestrictedDownload(t *testing.T) {
	pc := testPieceInfoV2(t).CIDv2
	var calls atomic.Int32
	c, srv := restrictedServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/download/"+pc.String() || r.Header.Get("Authorization") != "FOC-Grant test" {
			t.Errorf("unexpected download request: %s %s", r.Method, r.URL)
		}
		if calls.Add(1) == 1 && r.UserAgent() != "test-sdk" {
			t.Errorf("User-Agent=%q", r.UserAgent())
		}
		_, _ = io.WriteString(w, "ciphertext")
	})
	c.userAgent = "test-sdk"
	raw := srv.URL + "/download/" + pc.String()
	authorize := func(_ context.Context, request AuthorizationRequest) (string, error) {
		if request.Operation != AuthorizeDownload || request.Endpoint != raw || !slices.Equal(request.Pieces, []PullPieceInput{{PieceCID: pc, SourceURL: raw}}) {
			t.Fatalf("unexpected request: %+v", request)
		}
		return "FOC-Grant test", nil
	}
	check := func(reader io.ReadCloser, size int64, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(reader)
		_ = reader.Close()
		if err != nil || string(body) != "ciphertext" || size != int64(len(body)) {
			t.Fatalf("download: body=%q size=%d err=%v", body, size, err)
		}
	}
	check(c.DownloadPieceWithAuthorization(t.Context(), pc, authorize))
	check(DownloadPieceWithAuthorization(t.Context(), srv.Client(), raw, pc, authorize))
	if calls.Load() != 2 {
		t.Fatalf("download requests=%d", calls.Load())
	}
}

func TestRestrictedDownloadValidation(t *testing.T) {
	pc := testPieceInfoV2(t).CIDv2
	suffix := "/download/" + pc.String()
	noAuth := func(context.Context, AuthorizationRequest) (string, error) {
		t.Fatal("authorized invalid request")
		return "", nil
	}
	for _, bad := range []string{
		"http://sp.example" + suffix,
		"https://user:secret@sp.example" + suffix,
		"https://sp.example/public/" + pc.String(),
		"https://sp.example/download/wrong",
		"https://sp.example/" + suffix,
		"https://sp.example/.." + suffix,
		"https://sp.example" + suffix + "?token=secret",
		"https://sp.example" + suffix + "#secret",
		"/download/" + pc.String(),
	} {
		_, _, err := DownloadPieceWithAuthorization(t.Context(), http.DefaultClient, bad, pc, noAuth)
		if !errors.Is(err, ErrAuthorization) || strings.Contains(err.Error(), "secret") {
			t.Fatalf("invalid URL: %v", err)
		}
	}
	client := &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("unauthorized request sent")
		return nil, nil
	})}
	raw := "https://sp.example/prefix" + suffix
	declined := errors.New("secret credential details")
	for _, tc := range []struct {
		fn    AuthorizeFunc
		cause error
	}{
		{nil, ErrAuthorization},
		{func(context.Context, AuthorizationRequest) (string, error) { return "secret", declined }, declined},
		{func(context.Context, AuthorizationRequest) (string, error) { return "", nil }, ErrAuthorization},
		{func(context.Context, AuthorizationRequest) (string, error) { return "secret\r\nextra: value", nil }, ErrAuthorization},
	} {
		_, _, err := DownloadPieceWithAuthorization(t.Context(), client, raw, pc, tc.fn)
		if !errors.Is(err, ErrAuthorization) || !errors.Is(err, tc.cause) || strings.Contains(err.Error(), "secret") {
			t.Fatalf("authorization: %v", err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := DownloadPieceWithAuthorization(ctx, client, raw, pc, noAuth); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled request: %v", err)
	}
}

func TestRestrictedPullAuthorizationLifetime(t *testing.T) {
	pc := testPieceInfoV2(t).CIDv2
	other, err := piece.CalculateFromBytes(bytes.Repeat([]byte{0x88}, 512))
	if err != nil {
		t.Fatal(err)
	}
	want := []PullPieceInput{
		{PieceCID: pc, SourceURL: "https://source-a.example/download/" + pc.String()},
		{PieceCID: other.CIDv2, SourceURL: "https://source-b.example/prefix/download/" + other.CIDv2.String()},
	}
	var probes, calls atomic.Int32
	c, srv := restrictedServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/version" {
			probes.Add(1)
			_, _ = io.WriteString(w, "1.29.5+calibnet")
			return
		}
		attempt := calls.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/pdp/piece/pull" || r.Header.Get("Authorization") != fmt.Sprintf("FOC-Grant try-%d", min(attempt, 3)) {
			t.Errorf("unexpected pull request %d", attempt)
		}
		var body pullPiecesBody
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Pieces) != 2 || body.ExtraData != "0x01" {
			t.Errorf("body=%+v err=%v", body, err)
			http.Error(w, "", http.StatusBadRequest)
			return
		}
		for i, p := range want {
			if body.Pieces[i].PieceCid != p.PieceCID.String() || body.Pieces[i].SourceURL != p.SourceURL {
				t.Errorf("changed piece %d", i)
			}
		}
		switch attempt {
		case 1:
			w.WriteHeader(http.StatusTooManyRequests)
		case 2:
			http.Error(w, r.Header.Get("Authorization"), http.StatusServiceUnavailable)
		case 3:
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"status":"pending"}`)
		default:
			_ = json.NewEncoder(w).Encode(pullResponse{Status: "complete", Pieces: []pullPieceRespItem{{pc.String(), "complete"}, {other.CIDv2.String(), "complete"}}})
		}
	})
	var logs bytes.Buffer
	c.logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	req := PullRequest{
		RecordKeeper: common.HexToAddress("0xabc"), ExtraData: []byte{1}, ReadMode: ReadRestricted,
		Pieces: slices.Clone(want), AuthorizationRequired: true,
	}
	authCalls := 0
	authorize := func(_ context.Context, request AuthorizationRequest) (string, error) {
		authCalls++
		if request.Operation != AuthorizePull || request.Endpoint != srv.URL+"/pdp/piece/pull" || !slices.Equal(request.Pieces, want) {
			t.Fatalf("request=%+v", request)
		}
		request.Pieces[0].SourceURL = "changed"
		req.Pieces[1].SourceURL = "changed"
		req.ExtraData[0] = 255
		return fmt.Sprintf("FOC-Grant try-%d", authCalls), nil
	}
	got, err := c.WaitForPullCompleteWithAuthorization(t.Context(), req, time.Millisecond, nil, authorize)
	if err != nil || got.Status != PullStatusComplete || calls.Load() != 4 || probes.Load() != 1 || authCalls != 3 {
		t.Fatalf("pull=%v err=%v requests=%d probes=%d auth=%d", got, err, calls.Load(), probes.Load(), authCalls)
	}
	if strings.Contains(logs.String(), "FOC-Grant") {
		t.Fatal("retry log contains authorization")
	}
}

func TestAuthorizedRequestsRejectRedirects(t *testing.T) {
	pc := testPieceInfoV2(t).CIDv2
	var calls atomic.Int32
	c, srv := restrictedServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/version" {
			t.Error("source authorization must not determine the destination read mode")
			return
		}
		calls.Add(1)
		if r.URL.Path == "/redirected" {
			t.Error("redirect followed")
			return
		}
		w.Header().Set("Location", "/redirected")
		http.Error(w, r.Header.Get("Authorization"), http.StatusTemporaryRedirect)
	})
	auth := func(context.Context, AuthorizationRequest) (string, error) { return "FOC-Grant secret", nil }
	check := func(err error) {
		t.Helper()
		h, ok := errors.AsType[*HTTPError](err)
		if !ok || h.StatusCode != http.StatusTemporaryRedirect || h.Body != "" || strings.Contains(err.Error(), "secret") {
			t.Fatalf("redirect: %v", err)
		}
	}
	_, _, err := c.DownloadPieceWithAuthorization(t.Context(), pc, auth)
	check(err)
	_, err = c.PullPiecesWithAuthorization(t.Context(), PullRequest{
		RecordKeeper: common.HexToAddress("0xabc"), ExtraData: []byte{1}, AuthorizationRequired: true,
		Pieces: []PullPieceInput{{PieceCID: pc, SourceURL: "https://sp.example/download/" + pc.String()}},
	}, auth)
	check(err)
	if calls.Load() != 2 || srv.Client().CheckRedirect != nil {
		t.Fatal("caller client changed or additional requests sent")
	}
}

func TestRestrictedPullDeclinedAndFullQueue(t *testing.T) {
	pc := testPieceInfoV2(t).CIDv2
	var calls atomic.Int32
	c, _ := restrictedServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/version" {
			_, _ = io.WriteString(w, "1.29.5")
			return
		}
		calls.Add(1)
		http.Error(w, r.Header.Get("Authorization"), http.StatusTooManyRequests)
	})
	declined := errors.New("secret details")
	req := PullRequest{
		RecordKeeper: common.HexToAddress("0xabc"), ExtraData: []byte{1}, FailOnQueueFull: true,
		Pieces:                []PullPieceInput{{PieceCID: pc, SourceURL: "https://sp.example/public/" + pc.String()}},
		AuthorizationRequired: true,
	}
	authorize := func(context.Context, AuthorizationRequest) (string, error) {
		t.Fatal("invalid source was authorized")
		return "", nil
	}
	if _, err := c.PullPiecesWithAuthorization(t.Context(), req, authorize); !errors.Is(err, ErrAuthorization) {
		t.Fatalf("public source with an authorization: %v", err)
	}
	req.Pieces[0].SourceURL = "https://sp.example/download/" + pc.String()
	authorize = func(context.Context, AuthorizationRequest) (string, error) { return "", declined }
	if _, err := c.PullPiecesWithAuthorization(t.Context(), req, authorize); !errors.Is(err, declined) || !errors.Is(err, ErrAuthorization) || strings.Contains(err.Error(), "secret") {
		t.Fatalf("denied: %v", err)
	}
	authorize = func(context.Context, AuthorizationRequest) (string, error) { return "FOC-Grant secret", nil }
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err := c.WaitForPullCompleteWithAuthorization(ctx, req, 0, nil, authorize)
	if !errors.Is(err, ErrPullQueueFull) || calls.Load() != 1 || strings.Contains(err.Error(), "secret") {
		t.Fatalf("err=%v requests=%d", err, calls.Load())
	}
}
