package pdp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/strahe/synapse-go/piece"
	"github.com/strahe/synapse-go/types"
)

const (
	testOriginalTx  = "0x0000000000000000000000000000000000000000000000000000000000000011"
	testConfirmedTx = "0x0000000000000000000000000000000000000000000000000000000000000022"
	testTxOne       = "0x0000000000000000000000000000000000000000000000000000000000000001"
)

func TestGetAddPiecesStatusNormalizesWireStates(t *testing.T) {
	tests := []struct {
		name      string
		body      string
		wantError error
	}{
		{
			name: "pending",
			body: fmt.Sprintf(`{"txHash":%q,"txStatus":"pending","dataSetId":5,"pieceCount":0,"piecesAdded":false}`, testOriginalTx),
		},
		{
			name:      "failed",
			body:      fmt.Sprintf(`{"txHash":%q,"txStatus":"failed","dataSetId":5,"pieceCount":1,"addMessageOk":false,"piecesAdded":false}`, testOriginalTx),
			wantError: ErrTxRejected,
		},
		{
			name:      "legacy rejected",
			body:      fmt.Sprintf(`{"txHash":%q,"txStatus":"rejected","dataSetId":5,"pieceCount":1,"addMessageOk":false,"piecesAdded":false}`, testOriginalTx),
			wantError: ErrTxRejected,
		},
		{
			name:      "confirmed false",
			body:      fmt.Sprintf(`{"txHash":%q,"txStatus":"confirmed","dataSetId":5,"pieceCount":1,"addMessageOk":false,"piecesAdded":false}`, testOriginalTx),
			wantError: ErrTxRejected,
		},
		{
			name:      "reorged after success",
			body:      fmt.Sprintf(`{"txHash":%q,"txStatus":"reorged","dataSetId":5,"pieceCount":1,"addMessageOk":true,"piecesAdded":true}`, testOriginalTx),
			wantError: ErrTxRejected,
		},
		{
			name:      "reorged with stale ids",
			body:      fmt.Sprintf(`{"txHash":%q,"txStatus":"reorged","dataSetId":5,"pieceCount":2,"addMessageOk":true,"piecesAdded":true,"confirmedPieceIds":[8,7]}`, testOriginalTx),
			wantError: ErrTxRejected,
		},
		{
			name: "confirmed processing",
			body: fmt.Sprintf(`{"txHash":%q,"txStatus":"confirmed","dataSetId":5,"pieceCount":1,"addMessageOk":true,"piecesAdded":false}`, testOriginalTx),
		},
		{
			name: "confirmed without result",
			body: fmt.Sprintf(`{"txHash":%q,"txStatus":"confirmed","dataSetId":5,"pieceCount":1,"addMessageOk":null,"piecesAdded":false}`, testOriginalTx),
		},
		{
			name:      "confirmed processing without result",
			body:      fmt.Sprintf(`{"txHash":%q,"txStatus":"confirmed","dataSetId":5,"pieceCount":1,"addMessageOk":null,"piecesAdded":true,"confirmedPieceIds":[7]}`, testOriginalTx),
			wantError: ErrInvalidStatus,
		},
		{
			name: "confirmed",
			body: fmt.Sprintf(`{"txHash":%q,"confirmedTxHash":%q,"txStatus":"confirmed","dataSetId":5,"pieceCount":1,"addMessageOk":true,"piecesAdded":true,"confirmedPieceIds":[7]}`, testOriginalTx, testConfirmedTx),
		},
		{
			name:      "unknown",
			body:      fmt.Sprintf(`{"txHash":%q,"txStatus":"queued","dataSetId":5,"pieceCount":0,"piecesAdded":false}`, testOriginalTx),
			wantError: ErrInvalidStatus,
		},
		{
			name:      "contradictory",
			body:      fmt.Sprintf(`{"txHash":%q,"txStatus":"pending","dataSetId":5,"pieceCount":1,"addMessageOk":true,"piecesAdded":true,"confirmedPieceIds":[7]}`, testOriginalTx),
			wantError: ErrInvalidStatus,
		},
		{
			name:      "zero data set id",
			body:      fmt.Sprintf(`{"txHash":%q,"txStatus":"pending","dataSetId":0,"pieceCount":0,"piecesAdded":false}`, testOriginalTx),
			wantError: ErrInvalidStatus,
		},
		{
			name:      "negative piece count",
			body:      fmt.Sprintf(`{"txHash":%q,"txStatus":"pending","dataSetId":5,"pieceCount":-1,"piecesAdded":false}`, testOriginalTx),
			wantError: ErrInvalidStatus,
		},
		{
			name:      "confirmed ids before pieces added",
			body:      fmt.Sprintf(`{"txHash":%q,"txStatus":"confirmed","dataSetId":5,"pieceCount":1,"addMessageOk":true,"piecesAdded":false,"confirmedPieceIds":[7]}`, testOriginalTx),
			wantError: ErrInvalidStatus,
		},
		{
			name:      "failed with successful add",
			body:      fmt.Sprintf(`{"txHash":%q,"txStatus":"failed","dataSetId":5,"pieceCount":1,"addMessageOk":true,"piecesAdded":false}`, testOriginalTx),
			wantError: ErrInvalidStatus,
		},
		{
			name:      "confirmed with zero pieces",
			body:      fmt.Sprintf(`{"txHash":%q,"txStatus":"confirmed","dataSetId":5,"pieceCount":0,"addMessageOk":true,"piecesAdded":true}`, testOriginalTx),
			wantError: ErrInvalidStatus,
		},
		{
			name:      "confirmed piece count mismatch",
			body:      fmt.Sprintf(`{"txHash":%q,"txStatus":"confirmed","dataSetId":5,"pieceCount":2,"addMessageOk":true,"piecesAdded":true,"confirmedPieceIds":[7]}`, testOriginalTx),
			wantError: ErrInvalidStatus,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			requests := 0
			client, _ := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests++
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, test.body)
			}))
			status, err := client.GetAddPiecesStatus(context.Background(), client.BaseURL().String()+"status/"+testOriginalTx)
			if !errors.Is(err, test.wantError) {
				t.Fatalf("error=%v want %v", err, test.wantError)
			}
			if requests != 1 {
				t.Fatalf("requests=%d want 1", requests)
			}
			if status == nil {
				t.Fatal("expected decoded snapshot")
			}
			if test.name == "confirmed" && status.ConfirmedTxHash != common.HexToHash(testConfirmedTx) {
				t.Fatalf("confirmedTxHash=%s", status.ConfirmedTxHash)
			}
		})
	}
}

func TestGetAddPiecesStatusRequiresConsecutivePieceIDs(t *testing.T) {
	for _, test := range []struct {
		name string
		ids  string
		want error
	}{
		{"start at zero", "0,1,2", nil},
		{"cross uint64 boundary", "18446744073709551615,18446744073709551616", nil},
		{"duplicate", "8,8", ErrInvalidStatus},
		{"reversed", "9,8", ErrInvalidStatus},
		{"gap", "8,9,11", ErrInvalidStatus},
		{"uint64 wrap", "18446744073709551615,0", ErrInvalidStatus},
		{"uint256 wrap", "115792089237316195423570985008687907853269984665640564039457584007913129639935,0", ErrInvalidStatus},
	} {
		t.Run(test.name, func(t *testing.T) {
			ids := strings.Split(test.ids, ",")
			client, server := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprintf(w, `{"txHash":%q,"txStatus":"confirmed","dataSetId":5,"pieceCount":%d,"addMessageOk":true,"piecesAdded":true,"confirmedPieceIds":[%s]}`, testOriginalTx, len(ids), test.ids)
			}))
			status, err := client.GetAddPiecesStatus(t.Context(), server.URL+"/status/"+testOriginalTx)
			if !errors.Is(err, test.want) {
				t.Fatalf("error=%v, want %v", err, test.want)
			}
			if status == nil || len(status.ConfirmedPieceIDs) != len(ids) {
				t.Fatalf("status=%+v, want original IDs [%s]", status, test.ids)
			}
			for i, id := range status.ConfirmedPieceIDs {
				if id.String() != ids[i] {
					t.Fatalf("confirmedPieceIds[%d]=%s, want %s", i, id, ids[i])
				}
			}
		})
	}
}

func TestGetDataSetCreationStatusNormalizesWireStates(t *testing.T) {
	tests := []struct {
		name      string
		body      string
		wantError error
	}{
		{
			name: "pending",
			body: fmt.Sprintf(`{"createMessageHash":%q,"txStatus":"pending","dataSetCreated":false}`, testOriginalTx),
		},
		{
			name:      "failed",
			body:      fmt.Sprintf(`{"createMessageHash":%q,"txStatus":"failed","dataSetCreated":false,"ok":false}`, testOriginalTx),
			wantError: ErrTxRejected,
		},
		{
			name:      "confirmed false",
			body:      fmt.Sprintf(`{"createMessageHash":%q,"txStatus":"confirmed","dataSetCreated":false,"ok":false}`, testOriginalTx),
			wantError: ErrTxRejected,
		},
		{
			name:      "reorged after success",
			body:      fmt.Sprintf(`{"createMessageHash":%q,"txStatus":"reorged","dataSetCreated":true,"ok":true,"dataSetId":5}`, testOriginalTx),
			wantError: ErrTxRejected,
		},
		{
			name: "confirmed processing",
			body: fmt.Sprintf(`{"createMessageHash":%q,"txStatus":"confirmed","dataSetCreated":false,"ok":true}`, testOriginalTx),
		},
		{
			name: "confirmed",
			body: fmt.Sprintf(`{"createMessageHash":%q,"confirmedTxHash":%q,"txStatus":"confirmed","dataSetCreated":true,"ok":true,"dataSetId":5}`, testOriginalTx, testConfirmedTx),
		},
		{
			name: "confirmed without result",
			body: fmt.Sprintf(`{"createMessageHash":%q,"txStatus":"confirmed","dataSetCreated":false}`, testOriginalTx),
		},
		{
			name:      "created without result",
			body:      fmt.Sprintf(`{"createMessageHash":%q,"txStatus":"confirmed","dataSetCreated":true,"dataSetId":5}`, testOriginalTx),
			wantError: ErrInvalidStatus,
		},
		{
			name:      "created without data set id",
			body:      fmt.Sprintf(`{"createMessageHash":%q,"txStatus":"confirmed","dataSetCreated":true,"ok":true}`, testOriginalTx),
			wantError: ErrInvalidStatus,
		},
		{
			name:      "pending with result",
			body:      fmt.Sprintf(`{"createMessageHash":%q,"txStatus":"pending","dataSetCreated":false,"ok":true}`, testOriginalTx),
			wantError: ErrInvalidStatus,
		},
		{
			name:      "failed with successful result",
			body:      fmt.Sprintf(`{"createMessageHash":%q,"txStatus":"failed","dataSetCreated":false,"ok":true}`, testOriginalTx),
			wantError: ErrInvalidStatus,
		},
		{
			name:      "rejected with created data set",
			body:      fmt.Sprintf(`{"createMessageHash":%q,"txStatus":"confirmed","dataSetCreated":true,"dataSetId":5,"ok":false}`, testOriginalTx),
			wantError: ErrInvalidStatus,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client, _ := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, test.body)
			}))
			status, err := client.GetDataSetCreationStatus(context.Background(), client.BaseURL().String()+"status/"+testOriginalTx)
			if !errors.Is(err, test.wantError) {
				t.Fatalf("error=%v want %v", err, test.wantError)
			}
			if status == nil {
				t.Fatal("expected decoded snapshot")
			}
		})
	}
}

func TestStatusResponsesMustMatchTransactionHashInURL(t *testing.T) {
	tests := []struct {
		name string
		call func(context.Context, *Client, string) error
		body string
	}{
		{
			name: "add pieces",
			call: func(ctx context.Context, client *Client, statusURL string) error {
				_, err := client.GetAddPiecesStatus(ctx, statusURL)
				return err
			},
			body: fmt.Sprintf(`{"txHash":%q,"txStatus":"pending","dataSetId":5,"pieceCount":0,"piecesAdded":false}`, testOriginalTx),
		},
		{
			name: "create data set",
			call: func(ctx context.Context, client *Client, statusURL string) error {
				_, err := client.GetDataSetCreationStatus(ctx, statusURL)
				return err
			},
			body: fmt.Sprintf(`{"createMessageHash":%q,"txStatus":"pending","dataSetCreated":false}`, testOriginalTx),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client, _ := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, test.body)
			}))
			err := test.call(context.Background(), client, client.BaseURL().String()+"status/"+testConfirmedTx)
			if !errors.Is(err, ErrInvalidStatus) || errors.Is(err, ErrInvalidStatusURL) {
				t.Fatalf("error=%v want ErrInvalidStatus only", err)
			}
		})
	}
}

func TestStatusMethodsRejectURLWithoutTransactionHashBeforeRequest(t *testing.T) {
	requests := 0
	client, _ := newTestClient(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		requests++
	}))
	for _, call := range []func() error{
		func() error {
			_, err := client.GetAddPiecesStatus(context.Background(), client.BaseURL().String()+"status/not-a-hash")
			return err
		},
		func() error {
			_, err := client.GetDataSetCreationStatus(context.Background(), client.BaseURL().String()+"status/not-a-hash")
			return err
		},
	} {
		if err := call(); !errors.Is(err, ErrInvalidStatusURL) || errors.Is(err, ErrStatusURLOrigin) {
			t.Fatalf("error=%v want ErrInvalidStatusURL only", err)
		}
	}
	if requests != 0 {
		t.Fatalf("requests=%d want 0", requests)
	}
}

func TestStatusURLTransactionHash(t *testing.T) {
	want := common.HexToHash(testOriginalTx)
	tests := []struct {
		name      string
		statusURL string
		wantErr   bool
	}{
		{name: "prefixed hash", statusURL: "https://sp.example.com/pdp/data-sets/1/pieces/added/" + testOriginalTx},
		{name: "unprefixed hash", statusURL: "https://sp.example.com/pdp/data-sets/created/" + strings.TrimPrefix(testOriginalTx, "0x")},
		{name: "trailing slash", statusURL: "https://sp.example.com/pdp/data-sets/created/" + testOriginalTx + "/"},
		{name: "query is ignored", statusURL: "https://sp.example.com/pdp/data-sets/created/" + testOriginalTx + "?token=x"},
		{name: "encoded question mark in an earlier segment", statusURL: "https://sp.example.com/proxy%3Ftenant/status/" + testOriginalTx},
		{name: "encoded question mark after the hash", statusURL: "https://sp.example.com/status/" + testOriginalTx + "%3Fextra", wantErr: true},
		{name: "encoded hash mark after the hash", statusURL: "https://sp.example.com/status/" + testOriginalTx + "%23extra", wantErr: true},
		{name: "empty", statusURL: "", wantErr: true},
		{name: "not a hash", statusURL: "https://sp.example.com/status/add", wantErr: true},
		{name: "zero hash", statusURL: "https://sp.example.com/status/0x" + strings.Repeat("0", 64), wantErr: true},
		{name: "bare hash", statusURL: testOriginalTx, wantErr: true},
		{name: "relative path", statusURL: "pdp/data-sets/created/" + testOriginalTx, wantErr: true},
		{name: "unparsable URL", statusURL: "://sp.example.com/" + testOriginalTx, wantErr: true},
		{name: "hash only in the query", statusURL: "https://sp.example.com?next=/" + testOriginalTx, wantErr: true},
		{name: "non-HTTP scheme", statusURL: "ftp://sp.example.com/" + testOriginalTx, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := StatusURLTransactionHash(tc.statusURL)
			if tc.wantErr {
				if !errors.Is(err, ErrInvalidStatusURL) {
					t.Fatalf("error=%v, want ErrInvalidStatusURL", err)
				}
				return
			}
			if err != nil || got != want {
				t.Fatalf("hash=%s error=%v, want %s", got.Hex(), err, want.Hex())
			}
		})
	}
}

func TestGetAddPiecesStatusRetriesTransportStatusButNotPending(t *testing.T) {
	requests := 0
	client, _ := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		if requests == 1 {
			http.Error(w, "try again", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"txHash":%q,"txStatus":"pending","dataSetId":5,"pieceCount":0,"piecesAdded":false}`, testOriginalTx)
	}))
	status, err := client.GetAddPiecesStatus(context.Background(), client.BaseURL().String()+"status/"+testOriginalTx)
	if err != nil {
		t.Fatal(err)
	}
	if status.TxStatus != "pending" || requests != 2 {
		t.Fatalf("status=%q requests=%d", status.TxStatus, requests)
	}
}

func TestGetAddPiecesStatusRetriesTransportTimeout(t *testing.T) {
	attempts := 0
	rt := roundTripperFunc(func(*http.Request) (*http.Response, error) {
		attempts++
		if attempts == 1 {
			return nil, timeoutError{}
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body: io.NopCloser(strings.NewReader(fmt.Sprintf(
				`{"txHash":%q,"txStatus":"pending","dataSetId":5,"pieceCount":0,"piecesAdded":false}`,
				testOriginalTx,
			))),
		}, nil
	})
	client, err := New(
		"https://provider.example",
		WithHTTPClient(&http.Client{Transport: rt}),
		WithMaxRetries(1),
	)
	if err != nil {
		t.Fatal(err)
	}
	client.retryDelayFn = noRetryDelay
	status, err := client.GetAddPiecesStatus(context.Background(), "https://provider.example/status/"+testOriginalTx)
	if err != nil {
		t.Fatal(err)
	}
	if status.TxStatus != "pending" || attempts != 2 {
		t.Fatalf("status=%q attempts=%d", status.TxStatus, attempts)
	}
}

func TestStatusTimeoutPreservesClassificationAndRedactsURL(t *testing.T) {
	rt := roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return nil, timeoutError{}
	})
	client, err := New(
		"https://provider.example",
		WithHTTPClient(&http.Client{Transport: rt}),
		WithMaxRetries(0),
	)
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.GetAddPiecesStatus(context.Background(), "https://provider.example/status/"+testOriginalTx+"?token=secret")
	if err == nil {
		t.Fatal("expected timeout")
	}
	urlErr, ok := errors.AsType[*url.Error](err)
	if !ok || !urlErr.Timeout() {
		t.Fatalf("error=%T %v want timeout url.Error", err, err)
	}
	if strings.Contains(err.Error(), "secret") {
		t.Fatalf("error leaked sensitive query: %v", err)
	}
}

func TestGetAddPiecesStatusDoesNotRetryCallerCancellation(t *testing.T) {
	attempts := 0
	ctx, cancel := context.WithCancel(context.Background())
	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		attempts++
		cancel()
		<-req.Context().Done()
		return nil, req.Context().Err()
	})
	client, err := New(
		"https://provider.example",
		WithHTTPClient(&http.Client{Transport: rt}),
		WithMaxRetries(2),
	)
	if err != nil {
		t.Fatal(err)
	}
	client.retryDelayFn = noRetryDelay
	_, err = client.GetAddPiecesStatus(ctx, "https://provider.example/status/"+testOriginalTx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error=%v want context.Canceled", err)
	}
	if attempts != 1 {
		t.Fatalf("attempts=%d want 1", attempts)
	}
}

func TestStatusURLOriginValidation(t *testing.T) {
	client, err := New("https://Example.COM/provider")
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{
		"https://example.com/status",
		"https://example.com:443/status?tx=1",
	} {
		u, parseErr := url.Parse(raw)
		if parseErr != nil {
			t.Fatal(parseErr)
		}
		if err := client.validateStatusURL(u); err != nil {
			t.Fatalf("validate %q: %v", raw, err)
		}
	}
	for _, raw := range []string{
		"/relative",
		"ftp://example.com/status",
		"http://example.com/status",
		"https://example.com:444/status",
		"https://other.example/status",
	} {
		u, parseErr := url.Parse(raw)
		if parseErr != nil {
			t.Fatal(parseErr)
		}
		if err := client.validateStatusURL(u); !errors.Is(err, ErrStatusURLOrigin) || !errors.Is(err, ErrInvalidStatusURL) {
			t.Fatalf("validate %q: %v", raw, err)
		}
	}
}

func TestGetStatusRejectsCrossOriginRedirectBeforeFollowing(t *testing.T) {
	targetRequests := 0
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		targetRequests++
	}))
	t.Cleanup(target.Close)

	customRedirectCalls := 0
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/status?token=secret", http.StatusFound)
	}))
	t.Cleanup(source.Close)
	client, err := New(source.URL, WithHTTPClient(&http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			customRedirectCalls++
			return nil
		},
	}))
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.GetAddPiecesStatus(context.Background(), source.URL+"/start/"+testOriginalTx)
	if !errors.Is(err, ErrStatusURLOrigin) || !errors.Is(err, ErrInvalidStatusURL) {
		t.Fatalf("error=%v want ErrStatusURLOrigin", err)
	}
	if targetRequests != 0 || customRedirectCalls != 0 {
		t.Fatalf("targetRequests=%d customRedirectCalls=%d", targetRequests, customRedirectCalls)
	}
	if strings.Contains(err.Error(), "secret") {
		t.Fatalf("error leaked sensitive query value: %v", err)
	}
}

func TestGetStatusPreservesCustomRedirectPolicy(t *testing.T) {
	want := errors.New("redirect denied")
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start/"+testOriginalTx {
			http.Redirect(w, r, "/status/"+testOriginalTx, http.StatusFound)
			return
		}
		t.Fatal("custom redirect policy should stop the redirect")
	}))
	t.Cleanup(source.Close)
	client, err := New(source.URL, WithHTTPClient(&http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return want },
	}))
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.GetAddPiecesStatus(context.Background(), source.URL+"/start/"+testOriginalTx)
	if !errors.Is(err, want) {
		t.Fatalf("error=%v want custom redirect error", err)
	}
}

func TestCommitRedirectPolicyIsLocal(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/moved" {
			w.Header().Set("Location", "/status/"+testOriginalTx)
			w.WriteHeader(http.StatusCreated)
			return
		}
		http.Redirect(w, r, "/moved", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(server.Close)
	shared := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return nil }}
	client, err := New(server.URL, WithHTTPClient(shared))
	if err != nil {
		t.Fatal(err)
	}
	pieces := []AddPieceInput{{PieceCID: testPieceInfoV2(t).CIDv2}}
	rk := common.HexToAddress("0x1")
	t.Run("commit", func(t *testing.T) {
		t.Parallel()
		_, err := client.CreateDataSetAndAddPieces(t.Context(), rk, pieces, []byte{1})
		if resp, ok := errors.AsType[*HTTPError](err); !ok || resp.StatusCode != http.StatusTemporaryRedirect {
			t.Fatalf("commit error=%v, want original redirect", err)
		}
	})
	t.Run("standalone create", func(t *testing.T) {
		t.Parallel()
		if _, err := client.CreateDataSet(t.Context(), rk, []byte{1}); err != nil {
			t.Fatalf("standalone create: %v", err)
		}
	})
}

func TestCommitLocationRequiresOwnTransactionHash(t *testing.T) {
	pieces := []AddPieceInput{{PieceCID: testPieceInfoV2(t).CIDv2}}
	for _, tc := range []struct {
		name, location string
		valid          bool
	}{
		{"empty", "", false},
		{"query only", "?token=secret&next=/" + testOriginalTx, false},
		{"fragment only", "#secret/" + testOriginalTx, false},
		{"current directory", "./", false},
		{"parent directory", "status/..", false},
		{"malformed", "broken%?token=secret", false},
		{"zero", "/status/0x" + strings.Repeat("0", 64), false},
		{"relative", "status/" + testOriginalTx + "/?token=secret", true},
		{"unprefixed", strings.TrimPrefix(testOriginalTx, "0x"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", tc.location)
				w.WriteHeader(http.StatusCreated)
			}))
			t.Cleanup(server.Close)
			base := server.URL + "/" + testConfirmedTx + "/"
			client, err := New(base)
			if err != nil {
				t.Fatal(err)
			}
			res, err := client.AddPieces(t.Context(), types.NewBigInt(5), pieces, []byte{1})
			if !tc.valid {
				if res != nil || !errors.Is(err, ErrLocationHeader) || !errors.Is(err, ErrInvalidStatusURL) || strings.Contains(err.Error(), "secret") {
					t.Fatalf("result=%+v error=%v, want invalid Location without query or fragment", res, err)
				}
				return
			}
			if err != nil || res.StatusURL != base+"pdp/data-sets/5/"+tc.location || res.TxHash != common.HexToHash(testOriginalTx) {
				t.Fatalf("result=%+v error=%v", res, err)
			}
		})
	}
}

func TestCommitLocationResolvesAgainstSubmission(t *testing.T) {
	pieces := []AddPieceInput{{PieceCID: testPieceInfoV2(t).CIDv2}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Query().Get("key") != "value" {
			t.Error("missing status query parameter")
		}
		switch r.URL.Path {
		case "/prefix/pdp/data-sets/5/pieces", "/prefix/pdp/data-sets/create-and-add":
			w.Header().Set("Location", "status/"+testOriginalTx+"?key=value")
			w.WriteHeader(http.StatusCreated)
		case "/prefix/pdp/data-sets/5/status/" + testOriginalTx:
			_, _ = fmt.Fprintf(w, `{"txHash":%q,"txStatus":"pending","dataSetId":5}`, testOriginalTx)
		case "/prefix/pdp/data-sets/status/" + testOriginalTx:
			_, _ = fmt.Fprintf(w, `{"createMessageHash":%q,"txStatus":"pending"}`, testOriginalTx)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	client, err := New(server.URL + "/prefix")
	if err != nil {
		t.Fatal(err)
	}
	t.Run("append", func(t *testing.T) {
		res, err := client.AddPieces(t.Context(), types.NewBigInt(5), pieces, []byte{1})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := client.GetAddPiecesStatus(t.Context(), res.StatusURL); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("create and add", func(t *testing.T) {
		res, err := client.CreateDataSetAndAddPieces(t.Context(), common.HexToAddress("0x1"), pieces, []byte{1})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := client.GetCreateDataSetAndAddPiecesStatus(t.Context(), res.StatusURL); err != nil {
			t.Fatal(err)
		}
	})
}

func TestSubmissionsRejectCrossOriginStatusLocations(t *testing.T) {
	info, err := piece.CalculateFromBytes(make([]byte, 256))
	if err != nil {
		t.Fatal(err)
	}
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("status target should not be queried during submission")
	}))
	t.Cleanup(target.Close)
	location := target.URL + "/status/" + testOriginalTx + "?token=secret"

	for _, test := range []struct {
		name string
		call func(context.Context, *Client) error
	}{
		{
			name: "create data set",
			call: func(ctx context.Context, client *Client) error {
				_, err := client.CreateDataSet(ctx, common.HexToAddress("0x1"), []byte{1})
				return err
			},
		},
		{
			name: "add pieces",
			call: func(ctx context.Context, client *Client) error {
				_, err := client.AddPieces(ctx, types.NewBigInt(5), []AddPieceInput{{PieceCID: info.CIDv2}}, []byte{1})
				return err
			},
		},
		{
			name: "create and add",
			call: func(ctx context.Context, client *Client) error {
				_, err := client.CreateDataSetAndAddPieces(ctx, common.HexToAddress("0x1"), []AddPieceInput{{PieceCID: info.CIDv2}}, []byte{1})
				return err
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			client, _ := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", location)
				w.WriteHeader(http.StatusCreated)
			}))
			if err := test.call(context.Background(), client); !errors.Is(err, ErrStatusURLOrigin) || !errors.Is(err, ErrInvalidStatusURL) {
				t.Fatalf("error=%v want ErrStatusURLOrigin", err)
			} else if strings.Contains(err.Error(), "secret") {
				t.Fatalf("error leaked Location query value: %v", err)
			}
		})
	}
}

func TestGetCreateDataSetAndAddPiecesStatusRejectsCrossStageMismatch(t *testing.T) {
	client, server := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/create/" + testOriginalTx:
			_, _ = fmt.Fprintf(w, `{"createMessageHash":%q,"txStatus":"confirmed","dataSetCreated":true,"ok":true,"dataSetId":42}`, testOriginalTx)
		case "/pdp/data-sets/42/pieces/added/" + testOriginalTx:
			_, _ = fmt.Fprintf(w, `{"txHash":%q,"txStatus":"confirmed","dataSetId":99,"pieceCount":1,"addMessageOk":true,"piecesAdded":true,"confirmedPieceIds":[7]}`, testOriginalTx)
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	}))
	status, err := client.GetCreateDataSetAndAddPiecesStatus(context.Background(), server.URL+"/create/"+testOriginalTx)
	if !errors.Is(err, ErrInvalidStatus) {
		t.Fatalf("error=%v want ErrInvalidStatus", err)
	}
	if status == nil || status.Create == nil || status.Add == nil {
		t.Fatalf("expected both decoded snapshots: %+v", status)
	}
}

func TestGetCreateDataSetAndAddPiecesStatusRejectsConfirmedHashConflict(t *testing.T) {
	createConfirmed := "0x00000000000000000000000000000000000000000000000000000000000000a1"
	addConfirmed := "0x00000000000000000000000000000000000000000000000000000000000000a2"
	client, server := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/create/" + testOriginalTx:
			_, _ = fmt.Fprintf(w, `{"createMessageHash":%q,"confirmedTxHash":%q,"txStatus":"confirmed","dataSetCreated":true,"ok":true,"dataSetId":42}`, testOriginalTx, createConfirmed)
		case "/pdp/data-sets/42/pieces/added/" + testOriginalTx:
			_, _ = fmt.Fprintf(w, `{"txHash":%q,"confirmedTxHash":%q,"txStatus":"confirmed","dataSetId":42,"pieceCount":1,"addMessageOk":true,"piecesAdded":true,"confirmedPieceIds":[7]}`, testOriginalTx, addConfirmed)
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	}))
	_, err := client.GetCreateDataSetAndAddPiecesStatus(context.Background(), server.URL+"/create/"+testOriginalTx)
	if !errors.Is(err, ErrInvalidStatus) {
		t.Fatalf("error=%v want ErrInvalidStatus", err)
	}
}
