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

func streamBatchTestPiece(_ context.Context, r io.Reader, _ pdp.UploadPieceStreamingOptions) (*pdp.UploadStreamingResult, error) {
	info, err := piece.Calculate(r)
	if err != nil {
		return nil, err
	}
	return &pdp.UploadStreamingResult{PieceCID: info.CIDv2, Size: int64(info.RawSize)}, nil
}

func TestBatchedUploadRequiresReaderBeforeStore(t *testing.T) {
	provider := &fakePDPProviderClient{uploadStreamingFn: streamBatchTestPiece}
	target := mustWritableProviderContext(t, provider, WithUploadBatcher(chainCheckUploadBatcher(t)), WithFWSSDataSetReader(nil))
	bound, err := target.ForDataSet(testDataSetRef(types.NewBigInt(42), types.NewBigInt(7)))
	if err != nil {
		t.Fatal(err)
	}
	for name, upload := range map[string]func(context.Context, io.Reader, *ContextUploadOptions) (*UploadResult, error){
		"unbound": target.Upload, "offline binding": bound.Upload,
	} {
		t.Run(name, func(t *testing.T) {
			input := &readCountingReader{}
			result, err := upload(t.Context(), input, nil)
			if result != nil || !errors.Is(err, ErrUninitialized) || input.reads != 0 {
				t.Fatalf("result=%+v err=%v reads=%d, want ErrUninitialized before reading", result, err, input.reads)
			}
		})
	}
}

func TestUploadBatcherChecksAppendsToSharedDataSet(t *testing.T) {
	synctest.Test(t, checkSharedDataSetConfirmation)
}

func checkSharedDataSetConfirmation(t *testing.T) {
	t.Helper()
	batcher := chainCheckUploadBatcher(t)
	id := types.NewBigInt(42)
	reader := &fakeFWSSDataSetReader{
		findFn: func(_ context.Context, _ common.Address, clientID types.BigInt) (*warmstorage.DataSetInfo, error) {
			info := matchingRecoveryDataSetInfo(testProvider(), id, clientID)
			info.StorageTermsID = new(common.Hash)
			return info, nil
		},
		addedFn: recordedPieces(42, 8, 9),
	}
	reader.infoFn = func(_ context.Context, id types.BigInt) (*warmstorage.DataSetInfo, error) {
		info := activePrepareDataSetInfo(id)
		info.ClientDataSetID = reader.gotClientDataSetID
		return info, nil
	}
	var creates, adds int
	provider := &fakePDPProviderClient{
		uploadStreamingFn: streamBatchTestPiece,
		waitForPieceFn:    func(context.Context, cid.Cid, time.Duration) error { return nil },
		createAndAddFn: func(_ context.Context, _ common.Address, pieces []pdp.AddPieceInput, _ []byte) (*pdp.CreateDataSetResult, error) {
			creates++
			if len(pieces) != 1 {
				t.Errorf("create-and-add pieces=%d, want 1", len(pieces))
			}
			return &pdp.CreateDataSetResult{TxHash: common.HexToHash("0xab"), StatusURL: "https://sp.example.com/create"}, nil
		},
		waitForCreateAndAddFn: func(context.Context, string, time.Duration) (*pdp.AddPiecesStatus, error) {
			return &pdp.AddPiecesStatus{
				TxHash:            common.HexToHash("0xab"),
				DataSetID:         id,
				PiecesAdded:       true,
				ConfirmedPieceIDs: []types.BigInt{types.NewBigInt(7)},
			}, nil
		},
		addPiecesFn: func(_ context.Context, dataSetID types.BigInt, pieces []pdp.AddPieceInput, _ []byte) (*pdp.AddPiecesResult, error) {
			adds++
			if !dataSetID.Equal(id) || len(pieces) != 2 {
				t.Errorf("add-pieces data set=%s, pieces=%d, want 42 and 2", dataSetID, len(pieces))
			}
			return &pdp.AddPiecesResult{TxHash: common.HexToHash(chainCheckTx), StatusURL: chainCheckStatusURL()}, nil
		},
		getAddedFn: func(context.Context, string) (*pdp.AddPiecesStatus, error) {
			return confirmedAddStatus(common.HexToHash(chainCheckTx), 18, 19), nil
		},
	}
	newTarget := func() *ProviderContext {
		return mustWritableProviderContext(t, provider, WithUploadBatcher(batcher), WithFWSSDataSetReader(reader))
	}
	first, err := newTarget().Upload(t.Context(), bytes.NewReader(make([]byte, 256)), nil)
	if err != nil || first == nil || !first.Complete || len(first.Copies) != 1 ||
		!first.Copies[0].IsNewDataSet || !first.Copies[0].DataSetID.Equal(id) || !first.Copies[0].PieceID.Equal(types.NewBigInt(7)) {
		t.Fatalf("first upload result=%+v, err=%v, want piece 7 in new data set 42", first, err)
	}
	var uploads [2]struct {
		result *UploadResult
		err    error
	}
	release := make(chan struct{})
	var wg sync.WaitGroup
	for i := range uploads {
		u := &uploads[i]
		target := newTarget()
		wg.Go(func() {
			data := bytes.NewReader(bytes.Repeat([]byte{byte(i + 1)}, 256))
			u.result, u.err = target.Upload(t.Context(), data, &ContextUploadOptions{
				OnStored: func(types.BigInt, cid.Cid) { <-release },
			})
		})
		synctest.Wait()
	}
	close(release)
	wg.Wait()
	if creates != 1 || adds != 1 || reader.addedCalls != 1 {
		t.Fatalf("creates=%d, adds=%d, nonce lookups=%d, want one each", creates, adds, reader.addedCalls)
	}
	for _, u := range uploads {
		if u.result != nil || !errors.Is(u.err, ErrDataSetCorrelationConflict) {
			t.Errorf("reader upload result=%+v, err=%v, want correlation conflict", u.result, u.err)
		}
	}
}

func TestUploadBatcherSeparatesCommitChecksOnBoundDataSet(t *testing.T) {
	batcher := chainCheckUploadBatcher(t, WithoutUploadIdleWait())
	ref := testDataSetRef(types.NewBigInt(42), types.NewBigInt(7))
	provider := &fakePDPProviderClient{}
	for i, reader := range []FWSSDataSetReader{&fakeFWSSDataSetReader{}, &fakeFWSSDataSetReader{}, nil} {
		target := mustWritableDataSetContext(t, provider, ref, WithFWSSDataSetReader(reader))
		enqueueBatchTestPiece(t, batcher, target, batchTestPiece(t, fmt.Sprint(i)))
	}
	var checked, unchecked int
	for _, window := range batcher.windows {
		if window.target.canCheckCommitRecord() {
			checked = len(window.slots)
		} else {
			unchecked = len(window.slots)
		}
	}
	if checked != 2 || unchecked != 1 {
		t.Fatalf("window sizes with and without a reader=%d and %d, want 2 and 1", checked, unchecked)
	}
}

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
		uploadStreamingFn: streamBatchTestPiece,
		waitForPieceFn:    func(context.Context, cid.Cid, time.Duration) error { return nil },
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
