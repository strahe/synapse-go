package storage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ipfs/go-cid"

	"github.com/strahe/synapse-go/costs"
	"github.com/strahe/synapse-go/pdp"
	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

func TestUploadKeepsPreflightReference(t *testing.T) {
	for _, mode := range []string{"direct", "batched", "standalone"} {
		for _, scenario := range []string{"changed", "disappeared"} {
			t.Run(mode+"/"+scenario, func(t *testing.T) {
				var b *UploadBatcher
				if mode == "batched" {
					b = chainCheckUploadBatcher(t)
				}
				svc := mustNewService(t, Options{UploadBatcher: b})
				sp := newDirectUploadSP(t, 58)
				sp.reader.info.DataSetID = testID(55)
				upload := func(value byte, stored func(types.BigInt, cid.Cid)) error {
					data := bytes.NewReader(bytes.Repeat([]byte{value}, 127))
					if mode == "standalone" {
						_, err := sp.target.Upload(t.Context(), data, &ContextUploadOptions{OnStored: stored})
						return err
					}
					_, err := svc.UploadToContexts(t.Context(), data, []StorageContext{sp.target}, &UploadToContextsOptions{OnStored: stored})
					return err
				}
				create := sp.client.createAndAddFn
				var want error
				if scenario == "disappeared" {
					want = io.ErrUnexpectedEOF
					sp.client.createAndAddFn = func(ctx context.Context, addr common.Address, pieces []pdp.AddPieceInput, auth []byte) (*pdp.CreateDataSetResult, error) {
						_, _ = create(ctx, addr, pieces, auth)
						return nil, io.ErrUnexpectedEOF
					}
				}
				if err := upload('a', nil); !errors.Is(err, want) {
					t.Fatalf("first upload: %v", err)
				}
				sp.client.createAndAddFn = create
				sp.reader.info.DataSetID = testID(56)
				want = ErrDataSetCorrelationConflict
				err := upload('b', func(types.BigInt, cid.Cid) {
					if !sp.reader.gotID.Equal(testID(56)) {
						t.Errorf("preflight read %s, want 56", sp.reader.gotID)
					}
					if scenario == "disappeared" {
						sp.reader.findInfo, sp.reader.findErr = nil, warmstorage.ErrNotFound
						want = ErrUploadTargetPending
					} else {
						sp.reader.info.DataSetID = testID(57)
					}
				})
				if !errors.Is(err, want) || len(sp.writes) != 1 {
					t.Fatalf("got %v and %d writes, want %v before another write", err, len(sp.writes), want)
				}
			})
		}
	}
}

func TestFailedPresignPreservesEarlierPullRecovery(t *testing.T) {
	primary, secondary := newDirectUploadSP(t, 58), newDirectUploadSP(t, 12)
	calc := &stubCostCalc{out: &costs.MultiContextCosts{Ready: true}}
	svc := mustNewService(t, Options{CostCalculator: calc, DataSetCostReader: &prepareCostReader{info: secondary.reader.info, leaves: big.NewInt(4)}, PaymentToken: common.HexToAddress("0x5005")})
	var auth []byte
	secondary.client.waitForPullFn = func(_ context.Context, req pdp.PullRequest) (*pdp.PullResult, error) {
		auth = bytes.Clone(req.ExtraData)
		return nil, context.DeadlineExceeded
	}
	first := awaitPipeline(t, startDirectUpload(t.Context(), svc, 'a', primary.target, secondary.target))
	if first.err != nil || first.result == nil || !first.result.PartialSuccess() {
		t.Fatalf("first upload: %+v, %v", first.result, first.err)
	}
	id, err := decodeCreateAndAddIdentity("test", auth, testPayer(), false, ReadPublic)
	if err != nil {
		t.Fatal(err)
	}
	secondary.reader.findInfo, secondary.reader.findErr = nil, warmstorage.ErrNotFound
	core := *secondary.target.core
	core.signer = nil
	next := awaitPipeline(t, startDirectUpload(t.Context(), svc, 'b', primary.target, &ProviderContext{core: &core}))
	if next.err != nil || next.result == nil || !next.result.PartialSuccess() || len(next.result.FailedAttempts) != 1 || next.result.FailedAttempts[0].Stage != CopyStagePresign {
		t.Fatalf("expected pre-sign failure: %+v, %v", next.result, next.err)
	}
	secondary.reader.info.ClientDataSetID = *id
	secondary.reader.findInfo, secondary.reader.findErr = secondary.reader.info, nil
	before := secondary.reader.findCalls
	_, err = svc.Prepare(t.Context(), &PrepareOptions{Contexts: []StorageContext{secondary.target}, PieceSizes: []uint64{127}})
	if err != nil || secondary.reader.findCalls == before || !secondary.reader.gotClientDataSetID.Equal(*id) || len(calc.gotRefs) != 1 || calc.gotRefs[0].IsNewDataSet {
		t.Fatalf("expected append quote after looking up the first pull, refs=%+v err=%v", calc.gotRefs, err)
	}
}

func TestBatchPullInterruptedDuringRecoveryLookup(t *testing.T) {
	b := chainCheckUploadBatcher(t)
	svc := mustNewService(t, Options{UploadBatcher: b})
	sp := newDirectUploadSP(t, 12)
	pipeline := uploadPipeline{service: svc}
	pieces := []PieceInput{batchTestPiece(t, "a")}
	first, _, err := b.authorizePull(t.Context(), sp.target, pieces)
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := b.authorizePull(t.Context(), sp.target, []PieceInput{batchTestPiece(t, "b")})
	if err != nil || !first.clientDataSetID.Equal(second.clientDataSetID) {
		t.Fatalf("expected the same client ID: %v", err)
	}
	pipeline.releasePull(&first, true)
	sp.reader.info.ClientDataSetID = first.clientDataSetID
	sp.reader.findFn = func(context.Context, common.Address, types.BigInt) (*warmstorage.DataSetInfo, error) {
		if sp.reader.findCalls == 1 {
			pipeline.releasePull(&second, true)
			return nil, warmstorage.ErrNotFound
		}
		return sp.reader.info, nil
	}
	plan, _, err := b.authorizePull(t.Context(), sp.target, pieces)
	if err != nil || plan.ref == nil || !plan.ref.Equal(testCommitDataSetRefWithClientID(t, 12, 112, first.clientDataSetID)) {
		t.Fatalf("expected an append after rechecking the interrupted pull, calls=%d err=%v", sp.reader.findCalls, err)
	}
}
