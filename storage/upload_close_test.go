package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/ethereum/go-ethereum/common"

	"github.com/strahe/synapse-go/internal/lifecycle"
	"github.com/strahe/synapse-go/pdp"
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

func TestDirectUploadCloseKeepsSecondaryDuringPrimaryWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		owner := lifecycle.New()
		svc := mustNewService(t, Options{Lifecycle: owner, CommitConcurrency: 1})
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
		if len(primary.writes) != 1 || len(secondary.writes) != 1 || len(waiter) != 0 {
			t.Fatal("expected the secondary to finish while the primary waits for creation")
		}
		owner.Close()
		out := awaitPipeline(t, waiter)
		if out.err != nil || !out.result.PartialSuccess() || out.result.Copies[0].Role != CopyRoleSecondary ||
			len(out.result.FailedAttempts) != 1 || !errors.Is(out.result.FailedAttempts[0].Err, ErrClosed) {
			t.Fatalf("waiting upload = %+v, %v, want only the secondary confirmed", out.result, out.err)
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
	for _, stop := range []string{"close", "cancel"} {
		t.Run(stop, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				owner := lifecycle.New()
				svc := mustNewService(t, Options{Lifecycle: owner, CommitConcurrency: 1})
				primary, secondary := newDirectUploadSP(t, 58), newDirectUploadSP(t, 12)
				signer := &blockingStorageSigner{StorageSigner: mustTestSigner(t), started: make(chan struct{}), release: make(chan struct{})}
				primary.target.core.signer = signer
				pull := secondary.client.waitForPullFn
				secondary.client.waitForPullFn = func(ctx context.Context, req pdp.PullRequest) (*pdp.PullResult, error) {
					<-signer.started
					return pull(ctx, req)
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := startDirectUpload(ctx, svc, 'a', primary.target, secondary.target)
				synctest.Wait()
				if len(primary.writes) != 0 || len(secondary.pulls) != 1 || len(secondary.writes) != 0 {
					t.Error("expected the secondary commit to be queued behind the signing primary")
				}
				if stop == "cancel" {
					cancel()
				} else {
					owner.Close()
				}
				close(signer.release)
				out := awaitPipeline(t, done)
				if stop == "cancel" {
					if !errors.Is(out.err, context.Canceled) || len(primary.writes)+len(secondary.writes) != 0 {
						t.Fatalf("canceled upload = %+v, %v, want no writes", out.result, out.err)
					}
					return
				}
				if out.err != nil || !out.result.PartialSuccess() || len(primary.writes) != 1 || len(secondary.writes) != 0 || len(out.result.FailedAttempts) != 1 {
					t.Fatalf("result = %+v, error = %v, want only the primary confirmed", out.result, out.err)
				}
				f := out.result.FailedAttempts[0]
				if f.Stage != CopyStageCommit || f.Submission != nil || !errors.Is(f.Err, ErrClosed) {
					t.Fatalf("expected a secondary commit stopped before submission, got %+v", f)
				}
			})
		})
	}
}

func TestUploadStopDuringPullQueueWait(t *testing.T) {
	for _, tc := range []struct {
		name         string
		wantRequests int32
		stage        CopyStage
		cause        error
	}{
		{"direct close", 2, CopyStageCommit, ErrClosed},
		{"batch close", 1, CopyStagePull, ErrClosed},
		{"cancel", 1, CopyStagePull, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				owner := lifecycle.New()
				opts := Options{Lifecycle: owner}
				if tc.name == "batch close" {
					opts.UploadBatcher = mustUploadBatcher(t, serviceTestIdentity(), mustTestSigner(t), WithUploadIdleWait(0))
				}
				svc := mustNewService(t, opts)
				primary, secondary := newDirectUploadSP(t, 58), newDirectUploadSP(t, 12)
				var requests atomic.Int32
				var pieceCID string
				transport := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
					defer func() { _ = r.Body.Close() }()
					if r.URL.Path != "/pdp/piece/pull" {
						return nil, fmt.Errorf("unexpected request %s", r.URL.Path)
					}

					w := httptest.NewRecorder()
					if requests.Add(1) == 1 {
						w.Header().Set("Retry-After", "1")
						w.WriteHeader(http.StatusTooManyRequests)
					} else {
						_, _ = fmt.Fprintf(w, `{"status":"complete","pieces":[{"pieceCid":%q,"status":"complete"}]}`, pieceCID)
					}
					return w.Result(), nil
				})
				client, err := pdp.New(secondary.target.ServiceURL(), pdp.WithHTTPClient(&http.Client{Transport: transport}))
				if err != nil {
					t.Fatal(err)
				}
				secondary.client.waitForPullFn = func(ctx context.Context, r pdp.PullRequest) (*pdp.PullResult, error) {
					pieceCID = r.Pieces[0].PieceCID.String()
					return client.WaitForPullComplete(ctx, r, 0, nil)
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := startDirectUpload(ctx, svc, 'a', primary.target, secondary.target)
				synctest.Wait()
				if requests.Load() != 1 || len(primary.writes) != 1 || len(done) != 0 {
					t.Fatal("expected a pending Pull retry and a completed primary")
				}
				switch tc.name {
				case "cancel":
					cancel()
				case "batch close":
					if err := opts.UploadBatcher.Close(); err != nil {
						t.Fatal(err)
					}
				default:
					owner.Close()
				}
				out := awaitPipeline(t, done)
				if requests.Load() != tc.wantRequests || out.err != nil || !out.result.PartialSuccess() || len(out.result.FailedAttempts) != 1 {
					t.Fatalf("requests=%d result=%+v err=%v", requests.Load(), out.result, out.err)
				}
				if failure := out.result.FailedAttempts[0]; failure.Stage != tc.stage || !errors.Is(failure.Err, tc.cause) || failure.Submission != nil {
					t.Fatalf("unexpected secondary failure: %+v", failure)
				}
			})
		})
	}
}
