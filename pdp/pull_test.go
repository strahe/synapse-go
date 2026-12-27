package pdp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/strahe/synapse-go/internal/testutil"
	"github.com/strahe/synapse-go/internal/uploadcheck"
	"github.com/strahe/synapse-go/piece"
	"github.com/strahe/synapse-go/types"
)

// pullTestServer builds a test server that handles POST /pdp/piece/pull.
// It calls handleFn with the decoded request body and must return the response.
func pullTestServer(t *testing.T, handleFn func(body pullPiecesBody, callCount int) (int, pullResponse)) (*Client, *httptest.Server) {
	t.Helper()
	callCount := 0
	return newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/pdp/piece/pull" || r.Method != http.MethodPost {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		callCount++
		var body pullPiecesBody
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		code, resp := handleFn(body, callCount)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(resp)
	}))
}

// pullPiecesBody mirrors the wire shape sent by PullPieces.
type pullPiecesBody struct {
	ExtraData    string              `json:"extraData"`
	RecordKeeper string              `json:"recordKeeper,omitempty"`
	DataSetID    *json.Number        `json:"dataSetId,omitempty"`
	Pieces       []pullPieceBodyItem `json:"pieces"`
}

type pullPieceBodyItem struct {
	PieceCid  string `json:"pieceCid"`
	SourceURL string `json:"sourceUrl"`
}

// pullResponse mirrors PullResult wire shape.
type pullResponse struct {
	Status string              `json:"status"`
	Pieces []pullPieceRespItem `json:"pieces"`
}

type pullPieceRespItem struct {
	PieceCid string `json:"pieceCid"`
	Status   string `json:"status"`
}

func TestPullPieces_CreateNew(t *testing.T) {
	pc := testPieceInfoV2(t).CIDv2
	rk := common.HexToAddress("0xabc")
	extraData := []byte{0xde, 0xad}
	sourceURL := fmt.Sprintf("https://sp.example.com/piece/%s", pc.String())

	c, _ := pullTestServer(t, func(body pullPiecesBody, _ int) (int, pullResponse) {
		// Validate request shape.
		if body.ExtraData == "" {
			t.Error("extraData must not be empty")
		}
		if body.RecordKeeper == "" {
			t.Error("recordKeeper required for new dataset")
		}
		if body.DataSetID != nil {
			t.Errorf("dataSetId should be absent for new dataset, got %s", body.DataSetID)
		}
		if len(body.Pieces) != 1 {
			t.Errorf("pieces len=%d want 1", len(body.Pieces))
		}
		if len(body.Pieces) > 0 {
			if body.Pieces[0].PieceCid != pc.String() {
				t.Errorf("pieceCid=%q want %q", body.Pieces[0].PieceCid, pc.String())
			}
			if body.Pieces[0].SourceURL != sourceURL {
				t.Errorf("sourceUrl=%q want %q", body.Pieces[0].SourceURL, sourceURL)
			}
		}

		return http.StatusOK, pullResponse{
			Status: "pending",
			Pieces: []pullPieceRespItem{{PieceCid: pc.String(), Status: "pending"}},
		}
	})

	res, err := c.PullPieces(context.Background(), PullRequest{
		RecordKeeper: rk,
		ExtraData:    extraData,
		Pieces: []PullPieceInput{
			{PieceCID: pc, SourceURL: sourceURL},
		},
	})
	if err != nil {
		t.Fatalf("PullPieces: %v", err)
	}
	if res.Status != PullStatusPending {
		t.Errorf("status=%q want pending", res.Status)
	}
	if len(res.Pieces) != 1 {
		t.Fatalf("pieces len=%d want 1", len(res.Pieces))
	}
	if res.Pieces[0].Status != PullStatusPending {
		t.Errorf("piece status=%q want pending", res.Pieces[0].Status)
	}
}

func TestPullPieces_ExistingDataSet(t *testing.T) {
	pc := testPieceInfoV2(t).CIDv2
	rk := common.HexToAddress("0xabc")
	extraData := []byte{0xca, 0xfe}
	dataSetID := types.NewBigInt(42)
	sourceURL := fmt.Sprintf("https://sp.example.com/piece/%s", pc.String())

	c, _ := pullTestServer(t, func(body pullPiecesBody, _ int) (int, pullResponse) {
		if body.DataSetID == nil || body.DataSetID.String() != dataSetID.String() {
			t.Errorf("dataSetId: got %v want %s", body.DataSetID, dataSetID.String())
		}
		if body.RecordKeeper != rk.Hex() {
			t.Errorf("recordKeeper=%q want %q", body.RecordKeeper, rk.Hex())
		}
		return http.StatusOK, pullResponse{
			Status: "inProgress",
			Pieces: []pullPieceRespItem{{PieceCid: pc.String(), Status: "inProgress"}},
		}
	})

	res, err := c.PullPieces(context.Background(), PullRequest{
		RecordKeeper: rk,
		ExtraData:    extraData,
		DataSetID:    &dataSetID,
		Pieces:       []PullPieceInput{{PieceCID: pc, SourceURL: sourceURL}},
	})
	if err != nil {
		t.Fatalf("PullPieces: %v", err)
	}
	if res.Status != PullStatusInProgress {
		t.Errorf("status=%q want inProgress", res.Status)
	}
}

func TestPullPieces_ResponseStatuses(t *testing.T) {
	pc := testPieceInfoV2(t).CIDv2
	items := func(statuses ...PullStatus) []PullPieceStatus {
		pieces := make([]PullPieceStatus, len(statuses))
		for i, status := range statuses {
			pieces[i] = PullPieceStatus{PieceCID: pc.String(), Status: status}
		}
		return pieces
	}
	tests := []struct {
		name string
		want PullResult
		body string
	}{
		{name: "pending", want: PullResult{Status: PullStatusPending, Pieces: items(PullStatusPending)}},
		{name: "in progress", want: PullResult{Status: PullStatusInProgress, Pieces: items(PullStatusInProgress)}},
		{name: "retrying", want: PullResult{Status: PullStatusRetrying, Pieces: items(PullStatusRetrying)}},
		{name: "complete", want: PullResult{Status: PullStatusComplete, Pieces: items(PullStatusComplete)}},
		{name: "failed", want: PullResult{Status: PullStatusFailed, Pieces: items(PullStatusFailed)}},
		{name: "retrying takes precedence", want: PullResult{Status: PullStatusRetrying, Pieces: items(PullStatusComplete, PullStatusInProgress, PullStatusRetrying, PullStatusPending, PullStatusFailed)}},
		{name: "in progress takes precedence", want: PullResult{Status: PullStatusInProgress, Pieces: items(PullStatusComplete, PullStatusPending, PullStatusInProgress, PullStatusFailed)}},
		{name: "duplicate complete and pending", want: PullResult{Status: PullStatusPending, Pieces: items(PullStatusComplete, PullStatusPending)}},
		{name: "duplicate complete and failed", want: PullResult{Status: PullStatusComplete, Pieces: items(PullStatusComplete, PullStatusFailed)}},
		{name: "missing pending pieces", want: PullResult{Status: PullStatusPending}, body: `{"status":"pending"}`},
		{name: "null pending pieces", want: PullResult{Status: PullStatusPending}, body: `{"status":"pending","pieces":null}`},
		{name: "empty pending pieces", want: PullResult{Status: PullStatusPending}, body: `{"status":"pending","pieces":[]}`},
		{
			name: "unknown fields",
			want: PullResult{Status: PullStatusComplete, Pieces: items(PullStatusComplete)},
			body: fmt.Sprintf(`{"status":"complete","future":true,"pieces":[{"pieceCid":%q,"status":"complete","sourceUrl":"https://source.example/piece"}]}`, pc.String()),
		},
	}
	req := PullRequest{
		RecordKeeper: common.HexToAddress("0xabc"),
		ExtraData:    []byte{0x01},
		Pieces:       []PullPieceInput{{PieceCID: pc, SourceURL: "https://source.example/piece"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := tt.body
			if body == "" {
				encoded, err := json.Marshal(tt.want)
				if err != nil {
					t.Fatal(err)
				}
				body = string(encoded)
			}
			c, _ := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(body))
			}))
			got, err := c.PullPieces(context.Background(), req)
			if err != nil {
				t.Fatalf("PullPieces: %v", err)
			}
			if got.Status != tt.want.Status || !slices.Equal(got.Pieces, tt.want.Pieces) {
				t.Fatalf("result = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestPullPiecesMatchRequestedPieces(t *testing.T) {
	info := testPieceInfoV2(t)
	first := PullPieceInput{PieceCID: info.CIDv2, SourceURL: "https://a.example/piece"}
	second := PullPieceInput{PieceCID: testutil.PieceCIDv2WithRawSize(t, info.CIDv1, info.RawSize+1), SourceURL: first.SourceURL}
	req := PullRequest{
		RecordKeeper: common.HexToAddress("0xabc"),
		ExtraData:    []byte{1},
		Pieces:       []PullPieceInput{first, second},
	}
	complete := PullPieceStatus{PieceCID: first.PieceCID.String(), Status: PullStatusComplete}
	failed := PullPieceStatus{PieceCID: second.PieceCID.String(), Status: PullStatusFailed}
	pending := PullPieceStatus{PieceCID: first.PieceCID.String(), Status: PullStatusPending}
	inProgress := PullPieceStatus{PieceCID: first.PieceCID.String(), Status: PullStatusInProgress}
	retrying := PullPieceStatus{PieceCID: second.PieceCID.String(), Status: PullStatusRetrying}
	newClient := func(t *testing.T, response PullResult) *Client {
		t.Helper()
		client, _ := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(response)
		}))
		return client
	}
	for _, tc := range []struct {
		name    string
		overall PullStatus
		pieces  []PullPieceStatus
		invalid bool
	}{
		{"partial progress", PullStatusPending, []PullPieceStatus{pending}, false},
		{"missing piece pending", PullStatusPending, []PullPieceStatus{complete}, false},
		{"duplicate leaves one missing", PullStatusInProgress, []PullPieceStatus{complete, complete}, false},
		{"missing piece retrying", PullStatusRetrying, []PullPieceStatus{inProgress}, false},
		{"pending despite progress", PullStatusPending, []PullPieceStatus{inProgress}, true},
		{"in progress despite retry", PullStatusInProgress, []PullPieceStatus{retrying}, true},
		{"all pieces terminal", PullStatusInProgress, []PullPieceStatus{complete, failed}, true},
		{"reordered mixed result", PullStatusComplete, []PullPieceStatus{failed, complete}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := PullResult{Status: tc.overall, Pieces: tc.pieces}
			client := newClient(t, response)
			got, err := client.PullPieces(t.Context(), req)
			if tc.invalid {
				if got != nil || !errors.Is(err, ErrInvalidStatus) {
					t.Fatalf("result=%+v err=%v, want nil and ErrInvalidStatus", got, err)
				}
				return
			}
			if err != nil || got.Status != tc.overall || !slices.Equal(got.Pieces, tc.pieces) {
				t.Fatalf("result=%+v err=%v, want %+v", got, err, response)
			}
		})
	}

	for _, want := range []PullResult{
		{Status: PullStatusComplete, Pieces: []PullPieceStatus{failed}},
		{Status: PullStatusFailed, Pieces: []PullPieceStatus{complete}},
	} {
		t.Run(string(want.Status)+" missing piece", func(t *testing.T) {
			client := newClient(t, want)
			check := func(got *PullResult, err error) {
				t.Helper()
				if !errors.Is(err, ErrInvalidStatus) || !errors.Is(err, ErrPullFailed) ||
					got == nil || got.Status != want.Status || !slices.Equal(got.Pieces, want.Pieces) {
					t.Errorf("result=%+v err=%v, want %+v with ErrInvalidStatus and ErrPullFailed", got, err, want)
				}
			}
			check(client.PullPieces(t.Context(), req))
			var progress int
			check(client.WaitForPullComplete(t.Context(), req, time.Millisecond, func(*PullResult) { progress++ }))
			if progress != 0 {
				t.Fatalf("callbacks=%d, want 0", progress)
			}
		})
	}
}

func TestWaitForPullComplete_RejectsInvalidResponseBeforeProgress(t *testing.T) {
	info := testPieceInfoV2(t)
	pc := info.CIDv2
	otherSize := testutil.PieceCIDv2WithRawSize(t, info.CIDv1, info.RawSize+1)
	for _, tt := range []struct {
		name      string
		body      string
		wantCause error
		syntax    bool
	}{
		{name: "unknown overall", body: `{"status":"done","pieces":[]}`},
		{name: "missing status", body: `{"pieces":[]}`},
		{name: "unknown piece status", body: fmt.Sprintf(`{"status":"pending","pieces":[{"pieceCid":%q,"status":"queued"}]}`, pc.String())},
		{name: "missing piece status", body: fmt.Sprintf(`{"status":"pending","pieces":[{"pieceCid":%q}]}`, pc.String())},
		{name: "complete with empty pieces", body: `{"status":"complete","pieces":[]}`, wantCause: ErrPullFailed},
		{name: "failed with empty pieces", body: `{"status":"failed"}`, wantCause: ErrPullFailed},
		{name: "retrying with empty pieces", body: `{"status":"retrying","pieces":null}`},
		{name: "in progress with empty pieces", body: `{"status":"inProgress","pieces":[]}`},
		{name: "malformed JSON", body: `{"status":`, syntax: true},
		{name: "null response", body: `null`},
		{name: "invalid CID", body: `{"status":"complete","pieces":[{"pieceCid":"invalid","status":"complete"}]}`},
		{name: "missing CID", body: `{"status":"complete","pieces":[{"status":"complete"}]}`},
		{name: "v1 CID", body: fmt.Sprintf(`{"status":"complete","pieces":[{"pieceCid":%q,"status":"complete"}]}`, info.CIDv1.String()), wantCause: piece.ErrNotV2},
		{name: "wrong size", body: fmt.Sprintf(`{"status":"complete","pieces":[{"pieceCid":%q,"status":"complete"}]}`, otherSize.String())},
		{name: "extra pending piece", body: fmt.Sprintf(`{"status":"pending","pieces":[{"pieceCid":%q,"status":"complete"},{"pieceCid":%q,"status":"pending"}]}`, pc.String(), otherSize.String())},
		{name: "complete before pending", body: fmt.Sprintf(`{"status":"complete","pieces":[{"pieceCid":%q,"status":"complete"},{"pieceCid":%q,"status":"pending"}]}`, pc.String(), pc.String())},
		{name: "failed with completed record", body: fmt.Sprintf(`{"status":"failed","pieces":[{"pieceCid":%q,"status":"complete"},{"pieceCid":%q,"status":"failed"}]}`, pc.String(), pc.String())},
		{name: "pending before retrying", body: fmt.Sprintf(`{"status":"pending","pieces":[{"pieceCid":%q,"status":"pending"},{"pieceCid":%q,"status":"retrying"}]}`, pc.String(), pc.String())},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var calls, progress int
			c, _ := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls++
				_, _ = w.Write([]byte(tt.body))
			}))
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			result, err := c.WaitForPullComplete(ctx, PullRequest{
				RecordKeeper: common.HexToAddress("0xabc"),
				ExtraData:    []byte{0x01},
				Pieces:       []PullPieceInput{{PieceCID: pc, SourceURL: "https://source.example/piece"}},
			}, time.Millisecond, func(*PullResult) { progress++ })
			if result != nil || !errors.Is(err, ErrInvalidStatus) {
				t.Fatalf("result = %+v, error = %v, want nil and ErrInvalidStatus", result, err)
			}
			if calls != 1 || progress != 0 {
				t.Fatalf("requests = %d, callbacks = %d, want 1 and 0", calls, progress)
			}
			if tt.wantCause != nil && !errors.Is(err, tt.wantCause) {
				t.Fatalf("error = %v, want cause %v", err, tt.wantCause)
			}
			if tt.syntax {
				if _, ok := errors.AsType[*json.SyntaxError](err); !ok {
					t.Fatalf("error = %v, want JSON syntax cause", err)
				}
			}
		})
	}
}

func TestPullPieces_ZeroDataSetIDRejected(t *testing.T) {
	pc := testPieceInfoV2(t).CIDv2
	c, _ := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("should not reach server when dataSetID is zero")
	}))
	zero := types.NewBigInt(0)

	_, err := c.PullPieces(context.Background(), PullRequest{
		RecordKeeper: common.HexToAddress("0xabc"),
		ExtraData:    []byte{0xca, 0xfe},
		DataSetID:    &zero,
		Pieces: []PullPieceInput{{
			PieceCID:  pc,
			SourceURL: fmt.Sprintf("https://sp.example.com/piece/%s", pc.String()),
		}},
	})
	if err == nil {
		t.Fatal("expected error when dataSetID is zero")
	}
}

func TestPullPieces_ExistingDataSetRequiresRecordKeeper(t *testing.T) {
	pc := testPieceInfoV2(t).CIDv2
	c, _ := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("should not reach server when recordKeeper is missing")
	}))

	_, err := c.PullPieces(context.Background(), PullRequest{
		ExtraData: []byte{0xca, 0xfe},
		DataSetID: func() *types.BigInt {
			id := types.NewBigInt(42)
			return &id
		}(),
		Pieces: []PullPieceInput{{
			PieceCID:  pc,
			SourceURL: fmt.Sprintf("https://sp.example.com/piece/%s", pc.String()),
		}},
	})
	if err == nil {
		t.Fatal("expected error when recordKeeper is missing")
	}
}

func TestPullPieces_EmptyInputs(t *testing.T) {
	c, _ := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("should not reach server")
	}))

	if _, err := c.PullPieces(context.Background(), PullRequest{
		ExtraData: []byte{0x01},
		Pieces:    []PullPieceInput{},
	}); err == nil {
		t.Error("expected error for empty pieces")
	}

	if _, err := c.PullPieces(context.Background(), PullRequest{
		ExtraData: nil,
		Pieces:    []PullPieceInput{{PieceCID: emptyCID(), SourceURL: "https://x.com/piece/x"}},
	}); err == nil {
		t.Error("expected error for empty extraData")
	}
}

func TestPullPieces_ServerError(t *testing.T) {
	pc := testPieceInfoV2(t).CIDv2
	c, _ := pullTestServer(t, func(_ pullPiecesBody, _ int) (int, pullResponse) {
		return http.StatusInternalServerError, pullResponse{}
	})

	_, err := c.PullPieces(context.Background(), PullRequest{
		RecordKeeper: common.HexToAddress("0xabc"),
		ExtraData:    []byte{0x01},
		Pieces:       []PullPieceInput{{PieceCID: pc, SourceURL: fmt.Sprintf("https://sp.example.com/piece/%s", pc.String())}},
	})
	if err == nil {
		t.Fatal("expected error for server 500")
	}
	he, ok := errors.AsType[*HTTPError](err)
	if !ok {
		t.Fatalf("want HTTPError, got %T", err)
	}
	if he.StatusCode != http.StatusInternalServerError {
		t.Errorf("status=%d want 500", he.StatusCode)
	}
}

func TestPullPieces_RetriesTransientHTTP(t *testing.T) {
	pc := testPieceInfoV2(t).CIDv2
	var calls int
	c, _ := pullTestServer(t, func(_ pullPiecesBody, callCount int) (int, pullResponse) {
		calls = callCount
		if callCount == 1 {
			return http.StatusServiceUnavailable, pullResponse{}
		}
		return http.StatusOK, pullResponse{
			Status: "pending",
			Pieces: []pullPieceRespItem{{PieceCid: pc.String(), Status: "pending"}},
		}
	})

	res, err := c.PullPieces(context.Background(), PullRequest{
		RecordKeeper: common.HexToAddress("0xabc"),
		ExtraData:    []byte{0x01},
		Pieces: []PullPieceInput{{
			PieceCID:  pc,
			SourceURL: fmt.Sprintf("https://sp.example.com/piece/%s", pc.String()),
		}},
	})
	if err != nil {
		t.Fatalf("PullPieces: %v", err)
	}
	if calls != 2 {
		t.Fatalf("calls=%d want 2", calls)
	}
	if res.Status != PullStatusPending {
		t.Fatalf("status=%q want pending", res.Status)
	}
}

func TestPullPieces_QueueFullNotRetried(t *testing.T) {
	pc := testPieceInfoV2(t).CIDv2
	tests := []struct {
		name  string
		write func(http.ResponseWriter)
	}{
		{
			name: "complete body",
			write: func(w http.ResponseWriter) {
				http.Error(w, "pull queue backpressure", http.StatusTooManyRequests)
			},
		},
		{
			name: "truncated body",
			write: func(w http.ResponseWriter) {
				w.Header().Set("Content-Length", "100")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte("pull queue"))
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			c, _ := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls++
				w.Header().Set("Retry-After", "120")
				tt.write(w)
			}))

			_, err := c.PullPieces(context.Background(), PullRequest{
				RecordKeeper: common.HexToAddress("0xabc"),
				ExtraData:    []byte{0x01},
				Pieces: []PullPieceInput{{
					PieceCID:  pc,
					SourceURL: fmt.Sprintf("https://sp.example.com/piece/%s", pc.String()),
				}},
			})
			if calls != 1 {
				t.Fatalf("calls=%d want 1", calls)
			}
			if !errors.Is(err, ErrPullQueueFull) {
				t.Fatalf("err=%v want ErrPullQueueFull", err)
			}
			httpErr, ok := errors.AsType[*HTTPError](err)
			if !ok || httpErr.StatusCode != http.StatusTooManyRequests || httpErr.RetryAfter != 2*time.Minute {
				t.Fatalf("HTTPError=%+v ok=%t, want 429 with RetryAfter=2m", httpErr, ok)
			}
		})
	}
}

func TestWaitForPullComplete_WaitsWhenQueueFull(t *testing.T) {
	pc := testPieceInfoV2(t).CIDv2
	req := PullRequest{
		RecordKeeper: common.HexToAddress("0xabc"),
		ExtraData:    []byte{0x01},
		Pieces: []PullPieceInput{{
			PieceCID:  pc,
			SourceURL: fmt.Sprintf("https://sp.example.com/piece/%s", pc.String()),
		}},
	}
	// newServer reports a full queue for the first queueFullCalls requests,
	// then a complete pull.
	newServer := func(t *testing.T, queueFullCalls int) (*Client, *int) {
		calls := 0
		c, _ := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls++
			if calls <= queueFullCalls {
				w.Header().Set("Retry-After", "120")
				http.Error(w, "pull queue backpressure", http.StatusTooManyRequests)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(pullResponse{
				Status: "complete",
				Pieces: []pullPieceRespItem{{PieceCid: pc.String(), Status: "complete"}},
			})
		}))
		return c, &calls
	}

	t.Run("resends after Retry-After", func(t *testing.T) {
		c, calls := newServer(t, 1)
		var waits []time.Duration
		c.pullQueueFullDelayFn = func(err error) time.Duration {
			waits = append(waits, pullQueueFullDelay(err))
			return 0
		}
		res, err := c.WaitForPullComplete(context.Background(), req, time.Millisecond, nil)
		if err != nil {
			t.Fatalf("WaitForPullComplete: %v", err)
		}
		if res.Status != PullStatusComplete || *calls != 2 {
			t.Fatalf("status=%q calls=%d, want complete after 2 calls", res.Status, *calls)
		}
		// The provider's delay is used in full, not the 30s generic retry cap.
		if len(waits) != 1 || waits[0] != 2*time.Minute {
			t.Fatalf("waits=%v want [2m]", waits)
		}
	})

	t.Run("stops when context ends", func(t *testing.T) {
		c, calls := newServer(t, math.MaxInt)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		c.pullQueueFullDelayFn = func(error) time.Duration {
			cancel()
			return time.Hour
		}
		_, err := c.WaitForPullComplete(ctx, req, time.Millisecond, nil)
		if !errors.Is(err, context.Canceled) || *calls != 1 {
			t.Fatalf("err=%v calls=%d, want context.Canceled after 1 call", err, *calls)
		}
	})
}

func TestPullQueueFullDelay(t *testing.T) {
	tests := []struct {
		name       string
		retryAfter time.Duration
		want       time.Duration
	}{
		{name: "no Retry-After", want: time.Minute},
		{name: "sub-second Retry-After", retryAfter: 512 * time.Nanosecond, want: time.Minute},
		{name: "oversized Retry-After", retryAfter: time.Hour, want: 5 * time.Minute},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := fmt.Errorf("%w: %w", ErrPullQueueFull, &HTTPError{StatusCode: http.StatusTooManyRequests, RetryAfter: tt.retryAfter})
			if got := pullQueueFullDelay(err); got != tt.want {
				t.Fatalf("pullQueueFullDelay=%v want %v", got, tt.want)
			}
		})
	}
}

func TestWaitForPullComplete_CompletesImmediately(t *testing.T) {
	pc := testPieceInfoV2(t).CIDv2
	sourceURL := fmt.Sprintf("https://sp.example.com/piece/%s", pc.String())

	c, _ := pullTestServer(t, func(_ pullPiecesBody, _ int) (int, pullResponse) {
		return http.StatusOK, pullResponse{
			Status: "complete",
			Pieces: []pullPieceRespItem{{PieceCid: pc.String(), Status: "complete"}},
		}
	})

	res, err := c.WaitForPullComplete(context.Background(), PullRequest{
		RecordKeeper: common.HexToAddress("0xabc"),
		ExtraData:    []byte{0x01},
		Pieces:       []PullPieceInput{{PieceCID: pc, SourceURL: sourceURL}},
	}, 10*time.Millisecond, nil)
	if err != nil {
		t.Fatalf("WaitForPullComplete: %v", err)
	}
	if res.Status != PullStatusComplete {
		t.Errorf("status=%q want complete", res.Status)
	}
}

func TestWaitForPullComplete_EventuallyComplete(t *testing.T) {
	info := testPieceInfoV2(t)
	second := testutil.PieceCIDv2WithRawSize(t, info.CIDv1, info.RawSize+1)
	firstDone := pullPieceRespItem{PieceCid: info.CIDv2.String(), Status: "complete"}
	c, _ := pullTestServer(t, func(_ pullPiecesBody, callCount int) (int, pullResponse) {
		switch callCount {
		case 1:
			return http.StatusOK, pullResponse{Status: "pending"}
		case 2:
			return http.StatusOK, pullResponse{Status: "inProgress", Pieces: []pullPieceRespItem{firstDone}}
		}
		return http.StatusOK, pullResponse{
			Status: "complete",
			Pieces: []pullPieceRespItem{firstDone, {PieceCid: second.String(), Status: "complete"}},
		}
	})

	var progress []PullStatus
	res, err := c.WaitForPullComplete(t.Context(), PullRequest{
		RecordKeeper: common.HexToAddress("0xabc"),
		ExtraData:    []byte{0x01},
		Pieces: []PullPieceInput{
			{PieceCID: info.CIDv2, SourceURL: "https://sp.example.com/piece/" + info.CIDv2.String()},
			{PieceCID: second, SourceURL: "https://sp.example.com/piece/" + second.String()},
		},
	}, time.Millisecond, func(r *PullResult) { progress = append(progress, r.Status) })
	if err != nil {
		t.Fatalf("WaitForPullComplete: %v", err)
	}
	if res.Status != PullStatusComplete {
		t.Errorf("status=%q want complete", res.Status)
	}
	if want := []PullStatus{PullStatusPending, PullStatusInProgress, PullStatusComplete}; !slices.Equal(progress, want) {
		t.Errorf("progress=%v, want %v", progress, want)
	}
}

func TestWaitForPullComplete_Failed(t *testing.T) {
	pc := testPieceInfoV2(t).CIDv2
	sourceURL := fmt.Sprintf("https://sp.example.com/piece/%s", pc.String())

	c, _ := pullTestServer(t, func(_ pullPiecesBody, _ int) (int, pullResponse) {
		return http.StatusOK, pullResponse{
			Status: "failed",
			Pieces: []pullPieceRespItem{{PieceCid: pc.String(), Status: "failed"}},
		}
	})

	res, err := c.WaitForPullComplete(context.Background(), PullRequest{
		RecordKeeper: common.HexToAddress("0xabc"),
		ExtraData:    []byte{0x01},
		Pieces:       []PullPieceInput{{PieceCID: pc, SourceURL: sourceURL}},
	}, 5*time.Millisecond, nil)
	if !errors.Is(err, ErrPullFailed) {
		t.Fatalf("want ErrPullFailed, got %v", err)
	}
	if res == nil {
		t.Fatal("result should not be nil on ErrPullFailed")
	}
	if res.Status != PullStatusFailed {
		t.Errorf("status=%q want failed", res.Status)
	}
}

func TestWaitForPullComplete_ContextCancelled(t *testing.T) {
	pc := testPieceInfoV2(t).CIDv2
	sourceURL := fmt.Sprintf("https://sp.example.com/piece/%s", pc.String())

	c, _ := pullTestServer(t, func(_ pullPiecesBody, _ int) (int, pullResponse) {
		return http.StatusOK, pullResponse{
			Status: "pending",
			Pieces: []pullPieceRespItem{{PieceCid: pc.String(), Status: "pending"}},
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	// Cancel immediately after first poll.
	go func() { time.Sleep(20 * time.Millisecond); cancel() }()

	_, err := c.WaitForPullComplete(ctx, PullRequest{
		RecordKeeper: common.HexToAddress("0xabc"),
		ExtraData:    []byte{0x01},
		Pieces:       []PullPieceInput{{PieceCID: pc, SourceURL: sourceURL}},
	}, 5*time.Millisecond, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
}

// Issue 1: PullPieces must reject DataSetID==0 + zero RecordKeeper locally.
func TestPullPieces_ZeroDataSetIDRequiresRecordKeeper(t *testing.T) {
	pc := testPieceInfoV2(t).CIDv2
	sourceURL := fmt.Sprintf("https://sp.example.com/piece/%s", pc.String())

	c, _ := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("should not reach server when local validation fails")
	}))

	_, err := c.PullPieces(context.Background(), PullRequest{
		// DataSetID is 0 (default) and RecordKeeper is zero address — invalid.
		ExtraData: []byte{0x01},
		Pieces:    []PullPieceInput{{PieceCID: pc, SourceURL: sourceURL}},
	})
	if err == nil {
		t.Fatal("expected error for zero DataSetID without RecordKeeper")
	}
	// Must be a local validation error, not an HTTP round-trip.
	if _, ok := errors.AsType[*HTTPError](err); ok {
		t.Fatalf("expected local validation error, got HTTPError: %v", err)
	}
}

// Issue 3: PullPieces must accept HTTP 201 and 202 in addition to 200.
func TestPullPieces_Accepts201And202(t *testing.T) {
	pc := testPieceInfoV2(t).CIDv2
	sourceURL := fmt.Sprintf("https://sp.example.com/piece/%s", pc.String())

	for _, code := range []int{http.StatusCreated, http.StatusAccepted} {
		t.Run(fmt.Sprintf("HTTP%d", code), func(t *testing.T) {
			c, _ := pullTestServer(t, func(_ pullPiecesBody, _ int) (int, pullResponse) {
				return code, pullResponse{
					Status: "pending",
					Pieces: []pullPieceRespItem{{PieceCid: pc.String(), Status: "pending"}},
				}
			})

			res, err := c.PullPieces(context.Background(), PullRequest{
				RecordKeeper: common.HexToAddress("0xabc"),
				ExtraData:    []byte{0x01},
				Pieces:       []PullPieceInput{{PieceCID: pc, SourceURL: sourceURL}},
			})
			if err != nil {
				t.Fatalf("PullPieces with %d: %v", code, err)
			}
			if res.Status != PullStatusPending {
				t.Errorf("status=%q want pending", res.Status)
			}
		})
	}
}

func TestPullPieces_RejectsV1(t *testing.T) {
	c, _ := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("unexpected req %s %s", r.Method, r.URL.Path)
	}))
	pc := testPieceInfoV2(t).CIDv1
	_, err := c.PullPieces(context.Background(), PullRequest{
		RecordKeeper: common.HexToAddress("0xabc"),
		ExtraData:    []byte{0x01},
		Pieces:       []PullPieceInput{{PieceCID: pc, SourceURL: "https://sp.example.com/piece/ignored"}},
	})
	if err == nil {
		t.Fatal("expected PieceCIDv2 validation error")
	}
}

func TestPullPiecesLimitCountsDistinctPieces(t *testing.T) {
	info := testPieceInfoV2(t)
	req := PullRequest{RecordKeeper: common.HexToAddress("0xabc"), ExtraData: []byte{1}}
	for i := range 109 {
		pc := testutil.PieceCIDv2WithRawSize(t, info.CIDv1, info.RawSize+uint64(i))
		req.Pieces = append(req.Pieces, PullPieceInput{PieceCID: pc, SourceURL: "https://sp.example.com/piece/" + pc.String()})
	}
	requests := 0
	client, _ := pullTestServer(t, func(_ pullPiecesBody, _ int) (int, pullResponse) {
		requests++
		return http.StatusOK, pullResponse{Status: "pending"}
	})
	if _, err := client.PullPieces(t.Context(), req); !errors.Is(err, ErrTooManyPieces) || requests != 0 {
		t.Fatalf("109 distinct pieces: err=%v requests=%d", err, requests)
	}
	req.Pieces[108] = req.Pieces[0]
	if _, err := client.PullPieces(t.Context(), req); err != nil || requests != 1 {
		t.Fatalf("108 distinct pieces: err=%v requests=%d", err, requests)
	}
}

func TestPullPieces_TooManyPieces(t *testing.T) {
	c, _ := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("unexpected req %s %s", r.Method, r.URL.Path)
	}))
	c.legacyPieceStorageIDLimit = 10
	id := types.NewBigInt(5)
	reqPieces := make([]PullPieceInput, MaxLegacyAddPiecesBatchSize+1)
	_, err := c.PullPieces(context.Background(), PullRequest{
		DataSetID:    &id,
		RecordKeeper: common.HexToAddress("0xabc"),
		ExtraData:    []byte{0x01},
		Pieces:       reqPieces,
	})
	if !errors.Is(err, ErrTooManyPieces) {
		t.Fatalf("err=%v want ErrTooManyPieces", err)
	}
}

func TestPullSendSignal(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		declineAt, wantPosts int
	}{
		{"public retry and poll", 0, 3},
		{"declined locally", 1, 0},
		{"declined after retryable response", 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var grants, posts, signals int
			req := pullErrorRequest(t)
			req.Pieces = req.Pieces[:1]
			var header string
			if tc.declineAt != 0 {
				header = "FOC-Grant test"
			}
			checkContext := func(ctx context.Context) {
				t.Helper()
				if _, check, delivery := uploadcheck.SplitPull(ctx); check != nil || delivery != nil {
					t.Fatal("internal tracking exposed to application")
				}
			}
			client, _ := newAuthorizationErrorClient(t, header, func(r *http.Request) (*http.Response, error) {
				checkContext(r.Context())
				posts++
				if signals != 1 {
					t.Fatalf("POST %d: got %d signals", posts, signals)
				}
				w := httptest.NewRecorder()
				switch posts {
				case 1:
					w.WriteHeader(http.StatusServiceUnavailable)
				case 2:
					_, _ = w.WriteString(`{"status":"pending"}`)
				default:
					_, _ = fmt.Fprintf(w, `{"status":"complete","pieces":[{"pieceCid":%q,"status":"complete"}]}`, req.Pieces[0].PieceCID.String())
				}
				return w.Result(), nil
			})
			var scope uploadcheck.Scope
			ctx, delivery := uploadcheck.TrackPull(scope.Request(t.Context()), func() { signals++ })
			if tc.declineAt == 0 {
				if _, err := client.WaitForPullComplete(ctx, req, time.Millisecond, nil); err != nil {
					t.Fatal(err)
				}
			} else {
				req.AuthorizationRequired = true
				_, err := client.WaitForPullCompleteWithAuthorization(ctx, req, 0, nil, func(ctx context.Context, _ AuthorizationRequest) (string, error) {
					checkContext(ctx)
					grants++
					if grants == tc.declineAt {
						return "", errors.New("decline")
					}
					return header, nil
				})
				if !errors.Is(err, ErrAuthorization) || grants != tc.declineAt {
					t.Fatalf("grants=%d error=%v", grants, err)
				}
			}
			if posts != tc.wantPosts || signals != min(1, posts) || delivery.Finish() != (posts > 0) {
				t.Fatalf("posts=%d signals=%d may have sent=%t", posts, signals, delivery.Finish())
			}
		})
	}
}
