package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/ethereum/go-ethereum/common"

	"github.com/strahe/synapse-go/costs"
	"github.com/strahe/synapse-go/pdp"
	"github.com/strahe/synapse-go/signer"
)

func TestBatchPullInvalidatesQuoteBeforeResponse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		primary, sp := newDirectUploadSP(t, 58), newDirectUploadSP(t, 12)
		b := chainCheckUploadBatcher(t, WithoutUploadIdleWait())
		calc := &stubCostCalc{out: &costs.MultiContextCosts{Ready: true}}
		svc := mustNewService(t, Options{
			UploadBatcher: b, CostCalculator: calc, PaymentToken: common.HexToAddress("0x5005"),
			DataSetCostReader: &prepareCostReader{info: sp.reader.info, leaves: big.NewInt(4)},
		})
		targets := []StorageContext{sp.target}
		release := make(chan struct{}, 1)
		defer close(release)
		var snapshots []uploadTargetSnapshot
		sp.client.waitForPullWithCbFn = func(ctx context.Context, req pdp.PullRequest, progress func(*pdp.PullResult)) (*pdp.PullResult, error) {
			id, err := decodeCreateAndAddIdentity("test", req.ExtraData, testPayer(), false, ReadPublic)
			if err != nil {
				return nil, err
			}
			snapshots, err = b.targets.snapshotCostTargets(targets)
			if err != nil {
				return nil, err
			}
			client, err := pdp.New(sp.target.ServiceURL(), pdp.WithHTTPClient(&http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				defer func() { _ = r.Body.Close() }()
				sp.reader.info.ClientDataSetID = *id
				<-release
				w := httptest.NewRecorder()
				_, _ = fmt.Fprintf(w, `{"status":"complete","pieces":[{"pieceCid":%q,"status":"complete"}]}`, req.Pieces[0].PieceCID.String())
				return w.Result(), nil
			})}))
			if err != nil {
				return nil, err
			}
			return client.WaitForPullComplete(ctx, req, 0, progress)
		}
		done := startDirectUpload(t.Context(), svc, 'a', primary.target, sp.target)
		synctest.Wait()
		if len(snapshots) != 1 || !errors.Is(b.targets.checkCostTargets(snapshots), ErrUploadTargetPending) {
			t.Error("in-flight authorization did not invalidate the quote")
		}
		for _, stage := range []string{"in flight", "queued"} {
			if stage == "queued" {
				release <- struct{}{}
				synctest.Wait()
			}
			_, err := svc.Prepare(t.Context(), &PrepareOptions{Contexts: targets, PieceSizes: []uint64{127}})
			if err != nil || len(calc.gotRefs) != 1 || calc.gotRefs[0].IsNewDataSet || !sp.reader.gotClientDataSetID.Equal(sp.reader.info.ClientDataSetID) || len(sp.writes) != 0 {
				t.Errorf("%s: expected an append quote before submission, got %+v, %v", stage, calc.gotRefs, err)
			}
		}
		if err := svc.Flush(t.Context()); err != nil {
			t.Fatal(err)
		}
		out := awaitPipeline(t, done)
		if out.err != nil || !out.result.Complete || len(sp.writes) != 1 || sp.writes[0].create {
			t.Fatalf("expected append on Flush, got %+v, %v", out.result, out.err)
		}
	})
}

type failFirstBatchSign struct {
	signer.StorageSigner
	called  atomic.Bool
	release chan struct{}
}

func (s *failFirstBatchSign) SignHash(digest []byte) ([]byte, error) {
	if !s.called.Swap(true) {
		<-s.release
		return nil, io.ErrUnexpectedEOF
	}
	return s.StorageSigner.SignHash(digest)
}

func TestBatchSigningFailurePreservesOnlySentAuthorizations(t *testing.T) {
	for _, borrow := range []bool{false, true} {
		t.Run(fmt.Sprintf("borrow=%t", borrow), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				sign := &failFirstBatchSign{StorageSigner: mustTestSigner(t), release: make(chan struct{}, 1)}
				defer close(sign.release)
				b := mustUploadBatcher(t, serviceTestIdentity(), sign, WithUploadIdleWait(0))
				svc := mustNewService(t, Options{UploadBatcher: b})
				sp := newDirectUploadSP(t, 12)
				a := startDirectUpload(t.Context(), svc, 'a', sp.target)
				synctest.Wait()
				if !sign.called.Load() {
					t.Fatal("creator did not reach signing")
				}
				done := make(chan error, 1)
				if borrow {
					pieces := []PieceInput{batchTestPiece(t, "other")}
					plan, _, err := b.authorizePull(t.Context(), sp.target, pieces)
					if err != nil {
						t.Fatal(err)
					}
					sp.reader.info.ClientDataSetID = plan.clientDataSetID

					b.targets.recordBatchPull(plan)
					if _, err := b.targets.snapshotCostTargets([]StorageContext{sp.target}); !errors.Is(err, ErrUploadTargetPending) {
						t.Errorf("expected pending while signing, got %v", err)
					}
					next := []PieceInput{batchTestPiece(t, "next")}
					go func() {
						plan, _, err := b.authorizePull(t.Context(), sp.target, next)
						if err == nil && (plan.ref == nil || !plan.ref.DataSetID().Equal(testID(112))) {
							err = fmt.Errorf("expected append to 112, got %v", plan.ref)
						}
						done <- err
					}()
					synctest.Wait()
					if len(done) != 0 {
						t.Error("borrowed an unchecked ID during creation")
					}
				}
				sign.release <- struct{}{}
				if out := awaitPipeline(t, a); !errors.Is(out.err, io.ErrUnexpectedEOF) || len(sp.writes) != 0 {
					t.Fatalf("expected local sign failure, got %+v", out)
				}
				if borrow {
					err := awaitPipeline(t, done)
					if err != nil || sp.reader.findCalls != 1 {
						t.Fatalf("expected append after checking the borrowed ID, reads=%d err=%v", sp.reader.findCalls, err)
					}
				} else {
					sp.upload(t, svc, sp.target, 'b', true)
					if sp.reader.findCalls != 0 {
						t.Error("looked up an unsent authorization")
					}
				}
			})
		})
	}
}

func TestLateBatchPullInvalidatesOnlyItsOwnTarget(t *testing.T) {
	for _, ended := range []bool{false, true} {
		t.Run(fmt.Sprintf("ended=%t", ended), func(t *testing.T) {
			b := chainCheckUploadBatcher(t)
			sp := newDirectUploadSP(t, 12)
			grant := func(piece string) uploadTargetPlan {
				t.Helper()
				plan, _, err := b.authorizePull(t.Context(), sp.target, []PieceInput{batchTestPiece(t, piece)})
				if err != nil {
					t.Fatal(err)
				}
				return plan
			}
			first, late := grant("first"), grant("late")
			b.targets.recordBatchPull(first)
			sp.reader.info.ClientDataSetID = first.clientDataSetID
			if ended {
				sp.reader.info.PDPEndEpoch = 42
			}
			current := grant("next")
			if (current.createID() != nil) != ended || (ended && current.clientDataSetID.Equal(late.clientDataSetID)) {
				t.Fatalf("unexpected target after lookup: %+v", current)
			}
			snapshot, err := b.targets.snapshotCostTargets([]StorageContext{sp.target})
			if err != nil {
				t.Fatal(err)
			}
			b.targets.recordBatchPull(late)
			var want error
			if !ended {
				want = ErrUploadTargetPending
			}
			if err := b.targets.checkCostTargets(snapshot); !errors.Is(err, want) {
				t.Fatalf("quote after late grant: %v, want %v", err, want)
			}
		})
	}
}
