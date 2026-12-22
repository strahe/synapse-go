package pdp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ipfs/go-cid"

	"github.com/strahe/synapse-go/piece"
	"github.com/strahe/synapse-go/types"
)

type pullJob struct {
	JobID    string
	PieceCID cid.Cid
	Receiver string
	PullRequest
}

func TestPublicPullRequestJSON(t *testing.T) {
	pc := testPieceInfoV2(t).CIDv2
	type named struct {
		JobID    string
		PieceCID cid.Cid
		Receiver string
		Request  PullRequest
	}
	legacy := fmt.Sprintf(`{"RecordKeeper":"0x0000000000000000000000000000000000000001","ExtraData":"AQI=","DataSetID":"42","Pieces":[{"PieceCID":{"/":"%s"},"SourceURL":"https://source.example.com/piece/%s"}]}`, pc, pc)
	fields := fmt.Sprintf(`{"JobID":"job-1","PieceCID":{"/":"%s"},"Receiver":"https://target.example.com/api",`, pc)
	for _, tt := range []struct {
		name string
		data string
		dst  any
	}{
		{"zero", `{"RecordKeeper":"0x0000000000000000000000000000000000000000","ExtraData":null,"DataSetID":null,"Pieces":null}`, new(PullRequest)},
		{"direct", legacy, new(PullRequest)},
		{"named", fields + `"Request":` + legacy + "}", new(named)},
		{"embedded", fields + legacy[1:], new(pullJob)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := json.Unmarshal([]byte(tt.data), tt.dst); err != nil {
				t.Fatal(err)
			}
			got, err := json.Marshal(tt.dst)
			if err != nil || string(got) != tt.data {
				t.Fatalf("round trip: %s, %v", got, err)
			}
		})
	}
}

func TestPullRequestAuthorizationMismatch(t *testing.T) {
	pc := testPieceInfoV2(t).CIDv2
	raw := fmt.Sprintf(`{"RecordKeeper":"0x0000000000000000000000000000000000000001","ExtraData":"AQI=","DataSetID":"42","Pieces":[{"PieceCID":{"/":"%s"},"SourceURL":"https://source.example.com/download/%s"}],"ReadMode":"restricted","FailOnQueueFull":true,"AuthorizationRequired":true}`, pc, pc)
	var req PullRequest
	if err := json.Unmarshal([]byte(raw), &req); err != nil {
		t.Fatal(err)
	}
	if saved, err := json.Marshal(req); err != nil || string(saved) != raw {
		t.Fatalf("round trip: %s, %v", saved, err)
	}

	client, err := New("https://target.example.com", WithHTTPClient(&http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("unexpected version check or pull")
		return nil, nil
	})}))
	if err != nil {
		t.Fatal(err)
	}
	authorize := func(context.Context, AuthorizationRequest) (string, error) {
		t.Fatal("unexpected authorization")
		return "", nil
	}
	reject := func(result *PullResult, err error) {
		t.Helper()
		if result != nil || !errors.Is(err, ErrAuthorization) {
			t.Fatalf("pull=%v err=%v", result, err)
		}
	}
	ctx := t.Context()
	reject(client.PullPieces(ctx, req))
	reject(client.WaitForPullComplete(ctx, req, 0, nil))
	reject(client.PullPiecesWithAuthorization(ctx, req, nil))
	reject(client.WaitForPullCompleteWithAuthorization(ctx, req, 0, nil, nil))

	req.AuthorizationRequired = false
	reject(client.PullPiecesWithAuthorization(ctx, req, authorize))
	reject(client.WaitForPullCompleteWithAuthorization(ctx, req, 0, nil, authorize))
	reject(client.PullPiecesWithAuthorization(ctx, req, nil))
	reject(client.WaitForPullCompleteWithAuthorization(ctx, req, 0, nil, nil))
}

func TestPullRequestJSONRequiresFreshAuthorization(t *testing.T) {
	pc := testPieceInfoV2(t).CIDv2
	other, err := piece.CalculateFromBytes([]byte("other piece"))
	if err != nil {
		t.Fatal(err)
	}
	pieces := []PullPieceInput{
		{PieceCID: pc, SourceURL: "https://source.example.com/download/" + pc.String()},
		{PieceCID: other.CIDv2, SourceURL: "https://other.example.com/api/download/" + other.CIDv2.String()},
	}
	const receiver = "https://target.example.com/api"
	id := types.NewBigInt(42)
	original := pullJob{
		JobID: "job-1", PieceCID: pc, Receiver: receiver,
		PullRequest: PullRequest{
			RecordKeeper: common.HexToAddress("0x1"), ExtraData: []byte{1, 2}, DataSetID: &id,
			Pieces: pieces, FailOnQueueFull: true, AuthorizationRequired: true,
		},
	}
	raw, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	var posts, grants int
	httpClient := &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodPost || r.URL.String() != receiver+"/pdp/piece/pull" {
			t.Fatalf("unexpected %s %s", r.Method, r.URL)
		}
		defer func() { _ = r.Body.Close() }()
		posts++
		if r.Header.Get("Authorization") != fmt.Sprintf("FOC-Grant try-%d", min(posts, 2)) {
			t.Fatalf("unexpected authorization on request %d", posts)
		}
		var body pullPiecesBody
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body.RecordKeeper != original.RecordKeeper.Hex() || body.ExtraData != "0x0102" || body.DataSetID == nil || *body.DataSetID != "42" || len(body.Pieces) != len(pieces) {
			t.Fatalf("changed pull body: %+v", body)
		}
		for i, p := range pieces {
			if body.Pieces[i].PieceCid != p.PieceCID.String() || body.Pieces[i].SourceURL != p.SourceURL {
				t.Fatalf("changed piece %d: %+v", i, body.Pieces[i])
			}
		}
		w := httptest.NewRecorder()
		if posts < 3 {
			_, _ = w.WriteString(`{"status":"pending"}`)
		} else {
			_ = json.NewEncoder(w).Encode(pullResponse{Status: "complete", Pieces: []pullPieceRespItem{{pc.String(), "complete"}, {other.CIDv2.String(), "complete"}}})
		}
		return w.Result(), nil
	})}
	restore := func(data []byte) (*Client, pullJob) {
		t.Helper()
		var job pullJob
		if err := json.Unmarshal(data, &job); err != nil {
			t.Fatal(err)
		}
		if job.JobID != original.JobID || job.PieceCID != pc || job.Receiver != receiver || !job.AuthorizationRequired || !job.FailOnQueueFull {
			t.Fatalf("restored job: %+v", job)
		}
		client, err := New(job.Receiver, WithHTTPClient(httpClient))
		if err != nil {
			t.Fatal(err)
		}
		return client, job
	}
	denied := errors.New("unexpected receiver")
	authorize := func(_ context.Context, r AuthorizationRequest) (string, error) {
		if r.Operation != AuthorizePull || !slices.Equal(r.Pieces, pieces) {
			t.Fatalf("authorization request: %+v", r)
		}
		if r.Endpoint != receiver+"/pdp/piece/pull" {
			return "", denied
		}
		grants++
		return fmt.Sprintf("FOC-Grant try-%d", grants), nil
	}

	ctx := t.Context()
	client, job := restore(raw)
	if _, err := client.PullPieces(ctx, job.PullRequest); !errors.Is(err, ErrAuthorization) || posts != 0 {
		t.Fatalf("missing callback: posts=%d, err=%v", posts, err)
	}
	if result, err := client.PullPiecesWithAuthorization(ctx, job.PullRequest, authorize); err != nil || result.Status != PullStatusPending || posts != 1 {
		t.Fatalf("submit: %+v, %v, posts=%d", result, err, posts)
	}
	again, err := json.Marshal(job)
	if err != nil || !bytes.Equal(raw, again) {
		t.Fatalf("unexpected persisted state: %s, %v", again, err)
	}
	client, job = restore(again)
	if _, err := client.WaitForPullComplete(ctx, job.PullRequest, 0, nil); !errors.Is(err, ErrAuthorization) || posts != 1 {
		t.Fatalf("missing callback after restart: posts=%d, err=%v", posts, err)
	}
	wrong, err := New("https://target.example.com/wrong", WithHTTPClient(httpClient))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wrong.PullPiecesWithAuthorization(ctx, job.PullRequest, authorize); !errors.Is(err, denied) || !errors.Is(err, ErrAuthorization) {
		t.Fatalf("wrong receiver: %v", err)
	}
	if _, err := wrong.WaitForPullCompleteWithAuthorization(ctx, job.PullRequest, 0, nil, authorize); !errors.Is(err, denied) || !errors.Is(err, ErrAuthorization) {
		t.Fatalf("wrong receiver while waiting: %v", err)
	}
	var progress []PullStatus
	result, err := client.WaitForPullCompleteWithAuthorization(ctx, job.PullRequest, time.Millisecond, func(r *PullResult) {
		progress = append(progress, r.Status)
	}, authorize)
	if err != nil || result.Status != PullStatusComplete || posts != 3 || grants != 2 || !slices.Equal(progress, []PullStatus{PullStatusPending, PullStatusComplete}) {
		t.Fatalf("resumed pull: %+v, %v, posts=%d, grants=%d, progress=%v", result, err, posts, grants, progress)
	}
}

func TestRestorePublicSourceToRestrictedTarget(t *testing.T) {
	pc := testPieceInfoV2(t).CIDv2
	req := PullRequest{
		RecordKeeper: common.HexToAddress("0x1"), ExtraData: []byte{1}, ReadMode: ReadRestricted,
		Pieces: []PullPieceInput{{PieceCID: pc, SourceURL: "https://source.example.com/public/" + pc.String()}},
	}
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	var saved PullRequest
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	var probes, posts int
	client, err := New("https://target.example.com", WithHTTPClient(&http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		if r.Header.Get("Authorization") != "" {
			t.Error("unexpected source grant")
		}
		switch r.URL.Path {
		case "/version":
			probes++
			_, _ = w.WriteString("1.29.5")
		case "/pdp/piece/pull":
			posts++
			defer func() { _ = r.Body.Close() }()
			var body pullPiecesBody
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Pieces) != 1 || body.Pieces[0].SourceURL != req.Pieces[0].SourceURL || body.Pieces[0].PieceCid != pc.String() {
				t.Fatalf("pull: %+v, %v", body, err)
			}
			_, _ = fmt.Fprintf(w, `{"status":"complete","pieces":[{"pieceCid":%q,"status":"complete"}]}`, pc.String())
		default:
			t.Errorf("unexpected endpoint %s", r.URL.Path)
		}
		return w.Result(), nil
	})}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.PullPieces(t.Context(), saved); err != nil || probes != 1 || posts != 1 {
		t.Fatalf("restore: probes=%d posts=%d err=%v", probes, posts, err)
	}
	if _, err := client.WaitForPullComplete(t.Context(), saved, 0, nil); err != nil || probes != 2 || posts != 2 {
		t.Fatalf("wait: probes=%d posts=%d err=%v", probes, posts, err)
	}
	saved.ReadMode = ReadPublic
	if _, err := client.PullPieces(t.Context(), saved); err != nil || probes != 2 || posts != 3 {
		t.Fatalf("public destination: probes=%d posts=%d err=%v", probes, posts, err)
	}
}
