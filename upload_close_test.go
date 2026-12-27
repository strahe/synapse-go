package synapse

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/strahe/synapse-go/chain"
	"github.com/strahe/synapse-go/storage"
	"github.com/strahe/synapse-go/types"
)

func TestDirectUploadWaiter(t *testing.T) {
	for _, tc := range []struct {
		name string
		want error
	}{
		{"close client", ErrClosed},
		{"cancel waiter", context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				checkDirectUploadWaiter(t, tc.want)
			})
		})
	}
}

func checkDirectUploadWaiter(t *testing.T, want error) {
	t.Helper()
	release := make(chan struct{})
	defer close(release)
	tx := common.HexToHash("0xab").Hex()
	uploads := &pullConcurrencyProvider{t: t}
	var parked, creates int
	httpClient := &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		switch r.URL.Path {
		case "/pdp/piece":
			parked++
			_, _ = fmt.Fprintf(w, `{"pieceCid":%q}`, r.URL.Query().Get("pieceCid"))
		case "/pdp/data-sets/create-and-add":
			creates++
			<-release
			if err := r.Context().Err(); err != nil {
				return nil, err
			}
			w.Header().Set("Location", "/pdp/data-sets/created/"+tx)
			w.WriteHeader(http.StatusCreated)
		case "/pdp/data-sets/created/" + tx:
			_, _ = fmt.Fprintf(w, `{"createMessageHash":%q,"txStatus":"confirmed","dataSetCreated":true,"ok":true,"dataSetId":42}`, tx)
		case "/pdp/data-sets/42/pieces/added/" + tx:
			_, _ = fmt.Fprintf(w, `{"txHash":%q,"txStatus":"confirmed","dataSetId":42,"pieceCount":1,"addMessageOk":true,"piecesAdded":true,"confirmedPieceIds":[7]}`, tx)
		default:
			uploads.ServeHTTP(w, r)
		}
		return w.Result(), nil
	})}
	client, target := directUploadClient(t, httpClient)
	waitCtx, cancel := context.WithCancel(t.Context())
	defer cancel()

	type outcome struct {
		result *storage.UploadResult
		err    error
	}
	creator := make(chan outcome, 1)
	go func() {
		r := bytes.NewReader(bytes.Repeat([]byte("a"), 127))
		result, err := client.Storage().UploadToContexts(t.Context(), r, []storage.StorageContext{target}, nil)
		creator <- outcome{result, err}
	}()
	synctest.Wait()
	if creates != 1 {
		t.Fatalf("create requests = %d, want one blocked request", creates)
	}

	waiter := make(chan error, 1)
	go func() {
		_, err := target.Upload(waitCtx, bytes.NewReader(bytes.Repeat([]byte("b"), 127)), nil)
		waiter <- err
	}()
	synctest.Wait()
	if parked != 2 || creates != 1 || len(waiter) != 0 {
		t.Fatalf("parked=%d creates=%d waiter done=%t, want second upload waiting for creation", parked, creates, len(waiter) != 0)
	}

	if errors.Is(want, ErrClosed) {
		if err := client.Close(); err != nil {
			t.Fatal(err)
		}
	} else {
		cancel()
	}
	synctest.Wait()
	select {
	case err := <-waiter:
		if !errors.Is(err, want) {
			t.Fatalf("waiter error = %v, want %v", err, want)
		}
	default:
		t.Fatal("waiter did not exit while the create request was blocked")
	}
	if len(creator) != 0 {
		t.Fatal("creator returned before the create request was released")
	}
	release <- struct{}{}
	if out := <-creator; out.err != nil || out.result == nil || !out.result.Complete {
		t.Fatalf("in-flight creation: result=%+v error=%v, want a confirmed copy", out.result, out.err)
	}
}

func directUploadClient(t *testing.T, httpClient *http.Client) (*Client, *storage.ProviderContext) {
	t.Helper()
	addresses := testResolvedAddresses(chain.Calibration)
	provider := storage.Provider{
		ID: types.NewBigInt(58), ServiceURL: "https://provider.example.com",
		ServiceProvider: common.HexToAddress("0x1"), Payee: common.HexToAddress("0x2"),
	}
	result := testPDPProviderCallResult(t, provider, addresses.USDFC)
	registry := &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		var req jsonRPCReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			return nil, err
		}
		w := httptest.NewRecorder()
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":"0x%x"}`, req.ID, result)
		return w.Result(), nil
	})}
	conn, err := rpc.DialOptions(t.Context(), "https://rpc.example.com", rpc.WithHTTPClient(registry))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Close)
	cfg := &clientConfig{privateKey: testKey(t), httpClient: httpClient, uploadBatching: false}
	client, err := newClient(cfg, ethclient.NewClient(conn), false, chain.Calibration, addresses)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	target, err := client.Storage().NewProviderContext(t.Context(), provider.ID, storage.NewProviderContextOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return client, target
}
