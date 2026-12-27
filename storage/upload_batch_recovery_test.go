package storage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ipfs/go-cid"

	"github.com/strahe/synapse-go/pdp"
	"github.com/strahe/synapse-go/piece"
	"github.com/strahe/synapse-go/types"
)

func TestUploadBatchRecoveryWhileSubmitting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		batcher := chainCheckUploadBatcher(t, WithoutUploadIdleWait())
		release := make(chan struct{})
		defer close(release)
		var signed []byte
		var submitted []cid.Cid
		client := &fakePDPProviderClient{
			uploadStreamingFn: func(_ context.Context, r io.Reader, _ pdp.UploadPieceStreamingOptions) (*pdp.UploadStreamingResult, error) {
				info, err := piece.Calculate(r)
				return &pdp.UploadStreamingResult{PieceCID: info.CIDv2, Size: int64(info.RawSize)}, err
			},
			waitForPieceFn: func(context.Context, cid.Cid, time.Duration) error { return nil },
			createAndAddFn: func(_ context.Context, _ common.Address, pieces []pdp.AddPieceInput, extraData []byte) (*pdp.CreateDataSetResult, error) {
				signed = bytes.Clone(extraData)
				for _, p := range pieces {
					submitted = append(submitted, p.PieceCID)
				}
				<-release
				return nil, io.ErrUnexpectedEOF
			},
		}
		target := mustWritableProviderContext(t, client, WithUploadBatcher(batcher), WithFWSSDataSetReader(defaultTermsReader{}))
		upload := func(ctx context.Context, b byte) <-chan error {
			done := make(chan error, 1)
			go func() {
				_, err := target.Upload(ctx, bytes.NewReader(bytes.Repeat([]byte{b}, 256)), &ContextUploadOptions{
					OnPiecesAdded: func(string, types.BigInt, []SubmittedPiece) { t.Error("unconfirmed submission callback") },
				})
				done <- err
			}()
			return done
		}
		queuedCtx, stop := context.WithCancel(t.Context())
		queued := upload(queuedCtx, 0)
		ctx, cancel := context.WithCancel(t.Context())
		first := upload(ctx, 1)
		second := upload(t.Context(), 2)
		synctest.Wait()
		stop()
		err := <-queued
		if _, ok := errors.AsType[*CommitRecoveryError](err); ok || !errors.Is(err, context.Canceled) {
			t.Fatalf("queued upload error=%v, want cancellation without a recovery snapshot", err)
		}
		flushed := make(chan error, 1)
		go func() { flushed <- batcher.Flush(t.Context()) }()
		synctest.Wait()
		if len(submitted) != 3 {
			t.Fatalf("submitted=%v, want one batch of three", submitted)
		}
		nonce := signedAddPiecesNonce(t, true, signed)
		check := func(err, cause error) *CommitRecoveryError {
			t.Helper()
			failed, ok := errors.AsType[*CommitError](err)
			if !ok || !errors.Is(err, cause) || len(failed.FailedAttempts) != 1 || failed.FailedAttempts[0].Submission != nil {
				t.Fatalf("Upload error=%v, want %v without a provider handle", err, cause)
			}
			recovery, ok := errors.AsType[*CommitRecoveryError](failed.FailedAttempts[0].Err)
			if !ok || recovery.Submission() != nil || recovery.ClientDataSetID() == nil || recovery.Nonce() == nil ||
				recovery.Nonce().Big().Cmp(nonce) != 0 || !slices.Equal(recovery.PieceCIDs(), submitted) {
				t.Fatalf("recovery=%v, want the signed create-and-add batch", recovery)
			}
			return recovery
		}
		cancel()
		a := check(<-first, context.Canceled)
		a.PieceCIDs()[0] = cid.Undef
		*a.Nonce() = types.BigInt{}
		if err := batcher.Close(); err != nil {
			t.Fatal(err)
		}
		b := check(<-second, ErrClosed)
		if !a.ClientDataSetID().Equal(*b.ClientDataSetID()) {
			t.Fatal("waiters recovered different client data-set IDs")
		}
		if err := <-flushed; !errors.Is(err, ErrClosed) {
			t.Fatalf("Flush error=%v, want ErrClosed", err)
		}
	})
}

func TestUploadRecoveryOnPartialSuccess(t *testing.T) {
	t.Run("direct", func(t *testing.T) { checkPartialCommitRecovery(t, nil) })
	t.Run("batched", func(t *testing.T) { checkPartialCommitRecovery(t, chainCheckUploadBatcher(t)) })
}

func checkPartialCommitRecovery(t *testing.T, batcher *UploadBatcher) {
	t.Helper()
	input := batchTestPiece(t, "secondary-commit")
	primaryRef := testCommitDataSetRef(2, 22)
	primary := batchTestTarget(serviceTestIdentity(), primaryRef)
	primary.pieceURL = "https://primary.example.com/piece/" + input.PieceCID.String()
	primary.storeFn = func(context.Context, io.Reader, *StoreOptions) (*StoreResult, error) {
		return &StoreResult{PieceCID: input.PieceCID, Size: 128}, nil
	}
	configureBatchTargetCommit(primary, primaryRef, nil)
	ref := testDataSetRef(types.NewBigInt(42), types.NewBigInt(7))
	var signed []byte
	var posts int
	secondary := mustWritableDataSetContext(t, &fakePDPProviderClient{
		waitForPullFn: func(_ context.Context, req pdp.PullRequest) (*pdp.PullResult, error) {
			return completePullResult(req), nil
		},
		addPiecesFn: func(_ context.Context, _ types.BigInt, _ []pdp.AddPieceInput, extraData []byte) (*pdp.AddPiecesResult, error) {
			posts++
			signed = bytes.Clone(extraData)
			return nil, io.ErrUnexpectedEOF
		},
	}, ref)
	service := mustNewService(t, Options{UploadBatcher: batcher})
	result, err := service.UploadToContexts(t.Context(), bytes.NewReader([]byte("data")), []StorageContext{primary, secondary}, nil)
	if err != nil || result == nil || result.Complete || len(result.Copies) != 1 || len(result.FailedAttempts) != 1 || posts != 1 {
		t.Fatalf("result=%+v, err=%v, posts=%d, want one failed secondary commit", result, err, posts)
	}
	failure := result.FailedAttempts[0]
	recovery, ok := errors.AsType[*CommitRecoveryError](failure.Err)
	if !ok || !errors.Is(failure.Err, io.ErrUnexpectedEOF) || failure.Submission != nil ||
		recovery.DataSet() == nil || !recovery.DataSet().Equal(ref) || recovery.Nonce() == nil ||
		recovery.Nonce().Big().Cmp(signedAddPiecesNonce(t, false, signed)) != 0 {
		t.Fatalf("failure=%+v, want the secondary's add-pieces nonce and target", failure)
	}
}

func TestUploadBatchTimeoutIsolatesWaitersAndFlush(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		batcher := chainCheckUploadBatcher(t, WithoutUploadIdleWait())
		target := batchTestTarget(serviceTestIdentity(), testCommitDataSetRef(1, 11))
		target.submitCommitFn = func(_ context.Context, req CommitRequest) (*CommitSubmission, error) {
			return &CommitSubmission{TransactionID: "shared", PieceCIDs: pieceCIDs(req.Pieces)}, nil
		}
		target.waitCommitFn = func(ctx context.Context, _ CommitSubmission) (*CommitResult, error) {
			<-ctx.Done()
			return nil, &commitWaitStoppedError{ctxErr: ctx.Err(), lastStatus: pdp.ErrInvalidStatus}
		}
		first := batchTestPiece(t, "first")
		a := enqueueBatchTestPiece(t, batcher, target, first)
		b := enqueueBatchTestPiece(t, batcher, target, batchTestPiece(t, "second"))
		check := func(err error) {
			t.Helper()
			timeout, ok := errors.AsType[*UploadCommitTimeoutError](err)
			if !ok || !errors.Is(timeout.LastStatusError, pdp.ErrInvalidStatus) ||
				len(timeout.Submission.PieceCIDs) != 2 || !timeout.Submission.PieceCIDs[0].Equals(first.PieceCID) {
				t.Fatalf("timeout=%v, want the original batch", err)
			}
			timeout.Submission.PieceCIDs[0] = cid.Undef
		}
		check(batcher.Flush(t.Context()))
		for _, task := range []*uploadBatchTask{a, b} {
			_, _, err := task.wait(t.Context(), nil)
			check(err)
		}
	})
}
