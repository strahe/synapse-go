package storage

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/ethereum/go-ethereum/common"

	"github.com/strahe/synapse-go/internal/lifecycle"
	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

func TestDirectPrepareCloseInterruptsLookup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		owner := lifecycle.New()
		svc := mustNewService(t, Options{Lifecycle: owner, CostCalculator: &stubCostCalc{}})
		sp := newDirectUploadSP(t, 58)
		if out := awaitPipeline(t, startDirectUpload(t.Context(), svc, 'a', sp.target)); out.err != nil {
			t.Fatal(out.err)
		}
		sp.reader.findFn = func(ctx context.Context, _ common.Address, _ types.BigInt) (*warmstorage.DataSetInfo, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, err := svc.Prepare(ctx, &PrepareOptions{PieceSizes: []uint64{127}, Contexts: []StorageContext{sp.target}})
			done <- err
		}()
		synctest.Wait()
		if sp.reader.findCalls == 0 || len(done) != 0 {
			t.Fatal("expected Prepare to be waiting for a lookup")
		}
		owner.Close()
		if err := awaitPipeline(t, done); !errors.Is(err, ErrClosed) || ctx.Err() != nil {
			t.Fatalf("Prepare error = %v, caller error = %v", err, ctx.Err())
		}
	})
}

func TestDirectUploadCloseStopsSecondaryAfterPrimaryWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		owner := lifecycle.New()
		svc := mustNewService(t, Options{Lifecycle: owner})
		primary, secondary := newDirectUploadSP(t, 58), newDirectUploadSP(t, 12)
		bound, err := secondary.target.ForDataSet(testCommitDataSetRef(12, 112))
		if err != nil {
			t.Fatal(err)
		}
		release := make(chan struct{}, 1)
		defer close(release)
		primary.confirmCreate = release
		creator := startDirectUpload(t.Context(), svc, 'a', primary.target)
		synctest.Wait()
		waiter := startDirectUpload(t.Context(), svc, 'b', primary.target, bound)
		synctest.Wait()
		reads := secondary.reader.calls
		if len(primary.writes) != 1 || reads == 0 || len(waiter) != 0 {
			t.Fatal("expected the second upload to be waiting for the primary data set")
		}
		owner.Close()
		if out := awaitPipeline(t, waiter); out.result != nil || !errors.Is(out.err, ErrClosed) {
			t.Fatalf("waiting upload = %+v, %v, want ErrClosed", out.result, out.err)
		}
		if secondary.reader.calls != reads || len(secondary.pulls) != 0 || len(secondary.writes) != 0 {
			t.Fatal("started a secondary after close")
		}
		release <- struct{}{}
		if out := awaitPipeline(t, creator); out.err != nil || out.result == nil || !out.result.Complete {
			t.Fatalf("in-flight upload = %+v, %v, want confirmation", out.result, out.err)
		}
	})
}

func TestDirectUploadCloseStopsReplacementAfterSecondaryWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		owner := lifecycle.New()
		primary, secondary := newDirectUploadSP(t, 58), newDirectUploadSP(t, 12)
		resolver := &fakeResolver{contexts: []StorageContext{primary.target, secondary.target}}
		svc := mustNewService(t, Options{Lifecycle: owner, Resolver: resolver})
		release := make(chan struct{}, 1)
		defer close(release)
		secondary.confirmCreate = release
		creator := startDirectUpload(t.Context(), svc, 'a', secondary.target)
		synctest.Wait()
		confirmed := 0
		done := make(chan sharedServiceUploadOutcome, 1)
		go func() {
			result, err := svc.Upload(t.Context(), bytes.NewReader(bytes.Repeat([]byte{'b'}, 127)), &UploadOptions{
				Copies: 2,
				OnPiecesConfirmed: func(_, id types.BigInt, _ []ConfirmedPiece) {
					if id.Equal(primary.target.ProviderID()) {
						confirmed++
					}
				},
			})
			done <- sharedServiceUploadOutcome{result: result, err: err}
		}()
		synctest.Wait()
		if len(primary.writes) != 1 || len(secondary.writes) != 1 || len(done) != 0 {
			t.Fatal("expected the upload to be waiting for the secondary data set")
		}
		owner.Close()
		out := awaitPipeline(t, done)
		if out.err != nil || !out.result.PartialSuccess() || confirmed != 1 || len(out.result.FailedAttempts) != 1 ||
			!errors.Is(out.result.FailedAttempts[0].Err, ErrClosed) {
			t.Fatalf("result = %+v, error = %v, confirmations = %d, want only the primary confirmed", out.result, out.err, confirmed)
		}
		if resolver.replacementCalls != 0 || len(secondary.pulls) != 0 {
			t.Fatalf("replacements = %d, pulls = %d after close", resolver.replacementCalls, len(secondary.pulls))
		}
		release <- struct{}{}
		if out := awaitPipeline(t, creator); out.err != nil {
			t.Fatal(out.err)
		}
	})
}

func TestDirectUploadCloseSkipsQueuedCommit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		owner := lifecycle.New()
		svc := mustNewService(t, Options{Lifecycle: owner, CommitConcurrency: 1})
		primary, secondary := newDirectUploadSP(t, 58), newDirectUploadSP(t, 12)
		release := make(chan struct{}, 1)
		defer close(release)
		primary.confirmCreate = release
		done := startDirectUpload(t.Context(), svc, 'a', primary.target, secondary.target)
		synctest.Wait()
		if len(primary.writes) != 1 || len(secondary.pulls) != 1 || len(secondary.writes) != 0 {
			t.Fatal("expected the secondary commit to be queued behind the primary")
		}
		owner.Close()
		release <- struct{}{}
		out := awaitPipeline(t, done)
		if out.err != nil || !out.result.PartialSuccess() || len(secondary.writes) != 0 || len(out.result.FailedAttempts) != 1 {
			t.Fatalf("result = %+v, error = %v, secondary writes = %d", out.result, out.err, len(secondary.writes))
		}
		failure := out.result.FailedAttempts[0]
		if failure.Stage != CopyStageCommit || failure.Submission != nil || !errors.Is(failure.Err, ErrClosed) {
			t.Fatalf("expected a secondary commit stopped before submission, got %+v", failure)
		}
	})
}
