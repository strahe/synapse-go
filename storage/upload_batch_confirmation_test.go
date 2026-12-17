package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ipfs/go-cid"

	"github.com/strahe/synapse-go/pdp"
	"github.com/strahe/synapse-go/piece"
	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

func TestConcurrentUploadsConfirmBatchInSubmissionOrder(t *testing.T) {
	for _, tc := range []struct {
		name string
		ids  string
		want error
	}{
		{"matching", "[0,1,2,3,4,5]", nil},
		{"duplicate", "[0,1,1,3,4,5]", pdp.ErrInvalidStatus},
		{"reversed", "[5,4,3,2,1,0]", pdp.ErrInvalidStatus},
		{"shifted", "[1,2,3,4,5,6]", ErrDataSetCorrelationConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				checkBatchConfirmation(t, tc.ids, tc.want)
			})
		})
	}
}

func checkBatchConfirmation(t *testing.T, ids string, want error) {
	t.Helper()
	const count = 6
	body := fmt.Sprintf(`{"txHash":%q,"txStatus":"confirmed","dataSetId":42,"pieceCount":6,"addMessageOk":true,"piecesAdded":true,"confirmedPieceIds":%s}`, chainCheckTx, ids)
	client, err := pdp.New(testProvider().ServiceURL, pdp.WithHTTPClient(&http.Client{
		Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		}),
	}))
	if err != nil {
		t.Fatal(err)
	}
	var submitted []cid.Cid
	var posts, reads int
	var signedNonce *types.BigInt
	provider := &fakePDPProviderClient{
		uploadStreamingFn: func(_ context.Context, r io.Reader, _ pdp.UploadPieceStreamingOptions) (*pdp.UploadStreamingResult, error) {
			info, err := piece.Calculate(r)
			return &pdp.UploadStreamingResult{PieceCID: info.CIDv2, Size: int64(info.RawSize)}, err
		},
		waitForPieceFn: func(context.Context, cid.Cid, time.Duration) error { return nil },
		addPiecesFn: func(_ context.Context, _ types.BigInt, pieces []pdp.AddPieceInput, extraData []byte) (*pdp.AddPiecesResult, error) {
			posts++
			signedNonce = decodeAddPiecesNonce(false, extraData)
			for _, p := range pieces {
				submitted = append(submitted, p.PieceCID)
			}
			return &pdp.AddPiecesResult{TxHash: common.HexToHash(chainCheckTx), StatusURL: chainCheckStatusURL()}, nil
		},
		getAddedFn: client.GetAddPiecesStatus,
	}
	service := mustNewService(t, Options{UploadBatcher: chainCheckUploadBatcher(t, WithoutUploadIdleWait())})
	record := recordedPieces(42, 0, 1, 2, 3, 4, 5)
	lookup := func(ctx context.Context, payer common.Address, nonce types.BigInt, n int) (*warmstorage.AddedPieces, error) {
		reads++
		if signedNonce == nil || !nonce.Equal(*signedNonce) {
			t.Errorf("lookup nonce=%s, signed nonce=%v", nonce, signedNonce)
		}
		return record(ctx, payer, nonce, n)
	}
	var uploads [count]struct {
		result    *UploadResult
		err       error
		added     []SubmittedPiece
		confirmed []ConfirmedPiece
	}
	var wg sync.WaitGroup
	for i := range uploads {
		u := &uploads[i]
		target := chainCheckDataSetContext(t, provider, &fakeFWSSDataSetReader{addedFn: lookup})
		wg.Go(func() {
			data := bytes.NewReader(bytes.Repeat([]byte{byte(i)}, 256))
			u.result, u.err = service.UploadToContexts(t.Context(), data, []StorageContext{target}, &UploadToContextsOptions{
				OnPiecesAdded: func(tx string, _ types.BigInt, pieces []SubmittedPiece) {
					if tx != chainCheckTx {
						t.Errorf("transaction=%s, want %s", tx, chainCheckTx)
					}
					u.added = append(u.added, pieces...)
				},
				OnPiecesConfirmed: func(_, _ types.BigInt, pieces []ConfirmedPiece) {
					u.confirmed = append(u.confirmed, pieces...)
				},
			})
		})
	}
	synctest.Wait()
	err = service.Flush(t.Context())
	wg.Wait()
	if !errors.Is(err, want) || posts != 1 || len(submitted) != count {
		t.Fatalf("Flush=%v, posts=%d, pieces=%d, want %v, 1, %d", err, posts, len(submitted), want, count)
	}
	if want != nil {
		recovery, ok := errors.AsType[*CommitRecoveryError](err)
		if !ok || recovery.Submission() == nil || !slices.Equal(recovery.PieceCIDs(), submitted) {
			t.Fatalf("Flush lost the failed batch: %v", err)
		}
	}
	for _, u := range uploads {
		if !errors.Is(u.err, want) || len(u.added) != 1 {
			t.Fatalf("upload error=%v, added=%v, want %v and one piece", u.err, u.added, want)
		}
		if want != nil {
			failed, ok := errors.AsType[*CommitError](u.err)
			if !ok || u.result != nil || len(u.confirmed) != 0 || len(failed.FailedAttempts) != 1 {
				t.Fatalf("result=%+v, error=%v, confirmed=%v, want unconfirmed commit failure", u.result, u.err, u.confirmed)
			}
			sub := failed.FailedAttempts[0].Submission
			if sub == nil || sub.StatusURL != chainCheckStatusURL() || sub.Nonce == nil || signedNonce == nil ||
				!sub.Nonce.Equal(*signedNonce) || !slices.Equal(sub.PieceCIDs, submitted) {
				t.Fatalf("lost batch submission: %+v", sub)
			}
			continue
		}
		pc := u.added[0].PieceCID
		index := slices.Index(submitted, pc)
		if index < 0 || u.result == nil || !u.result.Complete || u.result.PieceCID != pc || len(u.result.Copies) != 1 {
			t.Fatalf("result=%+v, want one copy for submitted piece %s", u.result, pc)
		}
		id := types.NewBigInt(uint64(index))
		if !u.result.Copies[0].PieceID.Equal(id) || len(u.confirmed) != 1 || u.confirmed[0].PieceCID != pc || !u.confirmed[0].PieceID.Equal(id) {
			t.Errorf("piece %s: copy=%+v, confirmed=%v, want ID %s", pc, u.result.Copies[0], u.confirmed, id)
		}
	}
	if want == nil && reads != 1 {
		t.Errorf("nonce lookups=%d, want one for the whole batch", reads)
	}
}
