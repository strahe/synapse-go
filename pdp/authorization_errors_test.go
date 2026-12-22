package pdp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/strahe/synapse-go/internal/testutil"
)

const providerEcho = "@test-echo"

func newAuthorizationErrorClient(t *testing.T, header string, respond roundTripperFunc) (*Client, *bytes.Buffer) {
	t.Helper()
	rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		if r.Body != nil {
			_ = r.Body.Close()
		}
		if r.Header.Get("Authorization") != header {
			t.Fatal("unexpected request authorization")
		}
		return respond(r)
	})
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	client, err := New("https://provider.example", WithHTTPClient(&http.Client{Transport: rt}), WithLogger(logger), WithMaxRetries(2))
	if err != nil {
		t.Fatal(err)
	}
	client.retryDelayFn = noRetryDelay
	return client, &logs
}

func checkErrorDetails(t *testing.T, err error, logs *bytes.Buffer, public bool, retries int) {
	t.Helper()
	if strings.Contains(err.Error(), providerEcho) != public || strings.Contains(logs.String(), providerEcho) != (public && retries > 0) {
		t.Errorf("unexpected error details: err=%v logs=%s", err, logs)
	}
	if got := strings.Count(logs.String(), "pdp retry"); got != retries {
		t.Errorf("logged retries=%d, want %d", got, retries)
	}
}

func TestAuthorizedDownloadTransportError(t *testing.T) {
	injected := fmt.Errorf("%s: %w", providerEcho, syscall.ECONNRESET)
	var calls int
	client, logs := newAuthorizationErrorClient(t, providerEcho, func(*http.Request) (*http.Response, error) {
		calls++
		return nil, injected
	})
	authorize := func(context.Context, AuthorizationRequest) (string, error) { return providerEcho, nil }
	reader, _, err := client.DownloadPieceWithAuthorization(t.Context(), testPieceInfoV2(t).CIDv2, authorize)
	if reader != nil || !errors.Is(err, injected) || calls != 1 {
		t.Fatalf("reader=%v err=%v calls=%d, want one transport failure", reader, err, calls)
	}
	checkErrorDetails(t, err, logs, false, 0)
}

func pullErrorRequest(t *testing.T) PullRequest {
	t.Helper()
	first := testPieceInfoV2(t)
	second := testutil.PieceCIDv2WithRawSize(t, first.CIDv1, first.RawSize+1)
	return PullRequest{
		RecordKeeper: common.HexToAddress("0xabc"),
		ExtraData:    []byte{1},
		Pieces: []PullPieceInput{
			{PieceCID: first.CIDv2, SourceURL: "https://source.example/download/" + first.CIDv2.String()},
			{PieceCID: second, SourceURL: "https://source.example/download/" + second.String()},
		},
	}
}

func TestPullIOErrorDetails(t *testing.T) {
	for _, tc := range []struct {
		name             string
		cause            error
		readBody         bool
		attempts, grants int
	}{
		{"transport reset", syscall.ECONNRESET, false, 3, 3},
		{"public transport reset", syscall.ECONNRESET, false, 3, 0},
		{"permanent transport failure", errors.New("unavailable transport"), false, 1, 1},
		{"canceled in transit", context.Canceled, false, 1, 1},
		{"interrupted accepted body", io.ErrUnexpectedEOF, true, 3, 1},
		{"public interrupted body", io.ErrUnexpectedEOF, true, 3, 0},
		{"permanent body failure", io.ErrClosedPipe, true, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			req := pullErrorRequest(t)
			var attempts, grants int
			var header string
			if tc.grants > 0 {
				header = providerEcho
			}
			injected := fmt.Errorf("%s: %w", providerEcho, tc.cause)
			client, logs := newAuthorizationErrorClient(t, header, func(*http.Request) (*http.Response, error) {
				attempts++
				if errors.Is(tc.cause, context.Canceled) {
					cancel()
				}
				if tc.readBody {
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(&errReader{err: injected})}, nil
				}
				return nil, injected
			})
			var got *PullResult
			var err error
			if tc.grants == 0 {
				got, err = client.PullPieces(ctx, req)
			} else {
				req.AuthorizationRequired = true
				authorize := func(context.Context, AuthorizationRequest) (string, error) {
					grants++
					return providerEcho, nil
				}
				got, err = client.PullPiecesWithAuthorization(ctx, req, authorize)
			}
			if got != nil || !errors.Is(err, injected) || !errors.Is(err, tc.cause) {
				t.Fatalf("result=%+v err=%v, want original cause", got, err)
			}
			if _, ok := errors.AsType[*url.Error](err); !tc.readBody && !ok {
				t.Error("missing transport error")
			}
			if attempts != tc.attempts || grants != tc.grants {
				t.Errorf("attempts=%d grants=%d, want %d and %d", attempts, grants, tc.attempts, tc.grants)
			}
			checkErrorDetails(t, err, logs, tc.grants == 0, tc.attempts-1)
		})
	}
}

func TestProviderHTTPErrorDetails(t *testing.T) {
	for _, tc := range []struct {
		name, path, header, wantBody string
	}{
		{"public pull", "/pdp/piece/pull", "", providerEcho},
		{"authorized pull", "/pdp/piece/pull", providerEcho, ""},
		{"version", "/version", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts int
			client, logs := newAuthorizationErrorClient(t, tc.header, func(r *http.Request) (*http.Response, error) {
				attempts++
				if r.URL.Path != tc.path {
					t.Fatalf("path=%s, want %s", r.URL.Path, tc.path)
				}
				status := http.StatusForbidden
				if attempts == 1 {
					status = http.StatusServiceUnavailable
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(" " + providerEcho + "\n"))}, nil
			})
			var err error
			switch {
			case tc.path == "/version":
				err = client.CheckRestrictedSupport(t.Context())
			case tc.header != "":
				req := pullErrorRequest(t)
				req.AuthorizationRequired = true
				authorize := func(context.Context, AuthorizationRequest) (string, error) { return providerEcho, nil }
				_, err = client.PullPiecesWithAuthorization(t.Context(), req, authorize)
			default:
				_, err = client.PullPieces(t.Context(), pullErrorRequest(t))
			}
			httpErr, ok := errors.AsType[*HTTPError](err)
			if !ok || httpErr.StatusCode != http.StatusForbidden || httpErr.Body != tc.wantBody || attempts != 2 || errors.Is(err, ErrAuthorization) {
				t.Fatalf("err=%v attempts=%d, want HTTP 403 after one retry with body %q", err, attempts, tc.wantBody)
			}
			checkErrorDetails(t, err, logs, tc.wantBody != "", 1)
		})
	}
}

func TestAuthorizedPullInvalidStatus(t *testing.T) {
	req := pullErrorRequest(t)
	req.AuthorizationRequired = true
	authorize := func(context.Context, AuthorizationRequest) (string, error) { return providerEcho, nil }
	pc := req.Pieces[1].PieceCID.String()
	for _, tc := range []struct {
		name, body string
		missing    bool
		want       *PullResult
	}{
		{"malformed JSON", `{"status":` + providerEcho + `}`, false, nil},
		{"unknown overall status", fmt.Sprintf(`{"status":%q}`, providerEcho), false, nil},
		{"unknown piece status", fmt.Sprintf(`{"status":"pending","pieces":[{"pieceCid":%q,"status":%q}]}`, pc, providerEcho), false, nil},
		{"missing all pieces", `{"status":"failed"}`, true, nil},
		{
			"missing first piece", fmt.Sprintf(`{"status":"complete","pieces":[{"pieceCid":%q,"status":"complete"}]}`, pc), true,
			&PullResult{Status: PullStatusComplete, Pieces: []PullPieceStatus{{PieceCID: pc, Status: PullStatusComplete}}},
		},
		{
			"failed with one completed piece", fmt.Sprintf(`{"status":"failed","pieces":[{"pieceCid":%q,"status":"complete"}]}`, pc), true,
			&PullResult{Status: PullStatusFailed, Pieces: []PullPieceStatus{{PieceCID: pc, Status: PullStatusComplete}}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts int
			client, logs := newAuthorizationErrorClient(t, providerEcho, func(*http.Request) (*http.Response, error) {
				attempts++
				if attempts > 1 {
					t.Fatal("unexpected pull attempt")
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})
			got, err := client.WaitForPullCompleteWithAuthorization(t.Context(), req, time.Millisecond, func(*PullResult) {
				t.Fatal("reported invalid progress")
			}, authorize)
			if !errors.Is(err, ErrInvalidStatus) || errors.Is(err, ErrPullFailed) != tc.missing || attempts != 1 {
				t.Fatalf("err=%v attempts=%d, want invalid status with missing pieces=%t", err, attempts, tc.missing)
			}
			checkErrorDetails(t, err, logs, false, 0)
			if strings.Contains(err.Error(), "'@'") {
				t.Error("malformed response echoed the invalid character")
			}
			if (got == nil) != (tc.want == nil) || got != nil && (got.Status != tc.want.Status || !slices.Equal(got.Pieces, tc.want.Pieces)) {
				t.Errorf("result=%+v, want %+v", got, tc.want)
			}
		})
	}
}
