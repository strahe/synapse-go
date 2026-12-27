package storage

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/strahe/synapse-go/costs"
	"github.com/strahe/synapse-go/payments"
	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

type snapshotCostReader struct {
	*prepareCostReader
	metadata                            map[string]string
	snapshots                           int
	snapshotBlock, leafBlock, railBlock uint64
}

func (r *snapshotCostReader) GetDataSetWithMetadataAt(_ context.Context, id types.BigInt, block uint64) (*warmstorage.DataSetInfo, map[string]string, error) {
	r.snapshots++
	r.snapshotBlock = block
	if !id.Equal(r.info.DataSetID) {
		return nil, nil, errors.New("wrong data set")
	}
	return r.info, r.metadata, r.infoErr
}

func (r *snapshotCostReader) GetDataSetLeafCountAt(ctx context.Context, id types.BigInt, block uint64) (*big.Int, error) {
	r.leafBlock = block
	return r.prepareCostReader.GetDataSetLeafCountAt(ctx, id, block)
}

func (r *snapshotCostReader) GetRailAt(ctx context.Context, id types.BigInt, block uint64) (*payments.RailView, error) {
	r.railBlock = block
	return r.prepareCostReader.GetRailAt(ctx, id, block)
}

func TestPreparePinsSnapshotAndReusesRecord(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		confirmed, shared, noReader bool
		wantSnapshots               int
	}{
		{name: "manual", wantSnapshots: 1},
		{name: "shared", shared: true, wantSnapshots: 1},
		{name: "confirmed", confirmed: true},
		{name: "missing context reader", noReader: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, b, _, _, ref := prepareSharedFixture(t)
			reader := &snapshotCostReader{prepareCostReader: svc.dataSetCostReader.(*prepareCostReader), metadata: map[string]string{}}
			svc.dataSetCostReader = reader
			svc.dsReader = &fakeFWSSDataSetReader{snapshotFn: func(context.Context, types.BigInt) (*warmstorage.DataSetInfo, map[string]string, error) {
				return nil, nil, errors.New("unexpected latest snapshot")
			}}
			var opts []ContextOption
			if !tc.noReader {
				opts = append(opts, WithFWSSDataSetReader(svc.dsReader))
			}
			provider := mustWritableProviderContext(t, &fakePDPProviderClient{}, opts...)
			var target StorageContext
			var err error
			switch {
			case tc.shared:
				target = provider
				key, _, err := uploadTargetKey(target)
				if err != nil {
					t.Fatal(err)
				}
				b.targets.byKey[key] = &sharedUploadTarget{clientDataSetID: ref.ClientDataSetID(), ref: &ref, refVisible: true, changed: make(chan struct{})}
			case tc.confirmed:
				target, err = provider.bindSnapshot(ref, map[string]string{}, dataSetBinding{payer: svc.payerAddr})
			default:
				target, err = provider.ForDataSet(ref)
			}
			if err != nil {
				t.Fatal(err)
			}
			result, err := svc.Prepare(t.Context(), &PrepareOptions{PieceSizes: []uint64{1}, Contexts: []StorageContext{target}})
			if tc.noReader {
				if result != nil || !errors.Is(err, ErrUninitialized) || svc.costCalc.(*stubCostCalc).gotRefs != nil {
					t.Fatalf("missing reader: result=%v error=%v", result, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if reader.snapshots != tc.wantSnapshots || reader.infoCalls+reader.snapshots != 1 ||
				reader.snapshots == 1 && reader.snapshotBlock != 17 || reader.railBlock != 17 || reader.leafBlock != 17 {
				t.Fatalf("snapshots=%d record reads=%d blocks=%d/%d/%d", reader.snapshots, reader.infoCalls, reader.snapshotBlock, reader.railBlock, reader.leafBlock)
			}
		})
	}
}

func TestPrepareValidatesEffectiveTargetBeforeFunding(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		metadata                     map[string]string
		shared, ended, wrongIdentity bool
		wantErr                      error
	}{
		{name: "single explicit public", metadata: map[string]string{"read": "restricted"}, wantErr: ErrInvalidArgument},
		{name: "missing metadata", wantErr: ErrDataSetUnavailable},
		{name: "shared metadata mismatch", shared: true, metadata: map[string]string{"source": "other"}, wantErr: ErrDataSetCorrelationConflict},
		{name: "shared terminated", shared: true, ended: true, metadata: map[string]string{"read": "restricted"}},
		{name: "shared terminated wrong identity", shared: true, ended: true, wrongIdentity: true, metadata: map[string]string{}, wantErr: ErrDataSetCorrelationConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, b, _, _, ref := prepareSharedFixture(t)
			calc := &stubCostCalc{out: &costs.MultiContextCosts{DepositNeeded: big.NewInt(1)}}
			svc.costCalc, svc.funder = calc, &mutatingFunder{}
			reader := &snapshotCostReader{prepareCostReader: svc.dataSetCostReader.(*prepareCostReader), metadata: tc.metadata}
			if tc.ended {
				reader.info.PDPEndEpoch = 42
			}
			if tc.wrongIdentity {
				reader.info.ClientDataSetID = testID(777)
			}
			svc.dataSetCostReader = reader
			svc.dsReader = &fakeFWSSDataSetReader{snapshotFn: func(context.Context, types.BigInt) (*warmstorage.DataSetInfo, map[string]string, error) {
				return reader.info, reader.metadata, nil
			}}
			provider := mustWritableProviderContext(t, &fakePDPProviderClient{}, WithFWSSDataSetReader(svc.dsReader), WithReadMode(ReadPublic))
			var target StorageContext = provider
			if tc.shared {
				key, _, err := uploadTargetKey(target)
				if err != nil {
					t.Fatal(err)
				}
				b.targets.byKey[key] = &sharedUploadTarget{clientDataSetID: ref.ClientDataSetID(), ref: &ref, refVisible: true, changed: make(chan struct{})}
			} else {
				var err error
				target, err = provider.ForDataSet(ref)
				if err != nil {
					t.Fatal(err)
				}
			}
			result, err := svc.Prepare(t.Context(), &PrepareOptions{PieceSizes: []uint64{1}, Contexts: []StorageContext{target}})
			if tc.shared {
				_, checkErr := b.targets.checkSharedUpload(t.Context(), provider)
				if !errors.Is(checkErr, tc.wantErr) {
					t.Fatalf("upload preflight: %v, want %v", checkErr, tc.wantErr)
				}
			}
			if tc.wantErr != nil {
				if result != nil || !errors.Is(err, tc.wantErr) || calc.gotRefs != nil {
					t.Fatalf("result=%v error=%v refs=%v", result, err, calc.gotRefs)
				}
				return
			}
			if err != nil || result.Transaction == nil || len(calc.gotRefs) != 1 || !calc.gotRefs[0].IsNewDataSet {
				t.Fatalf("replacement result=%v error=%v refs=%v", result, err, calc.gotRefs)
			}
		})
	}
}

func TestPrepareChecksIndependentSnapshotBeforeFunding(t *testing.T) {
	for _, tc := range []struct {
		name    string
		pinned  bool
		wantErr error
	}{
		{name: "unsupported terms", wantErr: ErrUnsupportedStorageTerms},
		{name: "different metadata", pinned: true, wantErr: ErrDataSetCorrelationConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, _, _, _, ref := prepareSharedFixture(t)
			local := &fakeFWSSDataSetReader{info: activePrepareDataSetInfo(ref.DataSetID())}
			local.info.ClientDataSetID = ref.ClientDataSetID()
			if tc.pinned {
				svc.dsReader = &defaultTermsReader{ref: ref}
				svc.dataSetCostReader = &snapshotCostReader{
					prepareCostReader: svc.dataSetCostReader.(*prepareCostReader),
					metadata:          map[string]string{"read": "restricted"},
				}
			} else {
				local.info.StorageTermsID = nil
			}
			provider := mustWritableProviderContext(t, &fakePDPProviderClient{}, WithFWSSDataSetReader(local))
			bound, err := provider.ForDataSet(ref)
			if err != nil {
				t.Fatal(err)
			}
			result, err := svc.Prepare(t.Context(), &PrepareOptions{PieceSizes: []uint64{1}, Contexts: []StorageContext{bound}})
			if result != nil || !errors.Is(err, tc.wantErr) || svc.costCalc.(*stubCostCalc).gotRefs != nil {
				t.Fatalf("result=%v err=%v", result, err)
			}
		})
	}
}

func TestPrepareRequiresVerifiedTerminationForReplacement(t *testing.T) {
	for _, verified := range []bool{false, true} {
		svc, b, target, key, ref := prepareSharedFixture(t)
		b.targets.byKey[key] = &sharedUploadTarget{clientDataSetID: ref.ClientDataSetID(), needsLookup: true, changed: make(chan struct{})}
		var termination error = &DataSetPDPPaymentTerminatedError{DataSetID: ref.DataSetID(), PDPEndEpoch: 42}
		if verified {
			termination = ref.checkWriteTerms(42, true)
		}
		target.findDataSetFn = func(context.Context, types.BigInt) (DataSetRef, bool, error) {
			return ref, verified, termination
		}
		svc.dataSetCostReader = nil
		result, err := svc.Prepare(t.Context(), &PrepareOptions{PieceSizes: []uint64{1}, Contexts: []StorageContext{target}})
		refs := svc.costCalc.(*stubCostCalc).gotRefs
		if !verified {
			if result != nil || !errors.Is(err, termination) || refs != nil {
				t.Fatalf("unverified termination: result=%v err=%v refs=%v", result, err, refs)
			}
			continue
		}
		if err != nil || len(refs) != 1 || !refs[0].IsNewDataSet {
			t.Fatalf("verified termination: result=%v err=%v refs=%v", result, err, refs)
		}
	}
}

func TestSharedTargetRejectsUnverifiedTermination(t *testing.T) {
	svc, b, _, _, ref := prepareSharedFixture(t)
	ended := &DataSetPDPPaymentTerminatedError{DataSetID: ref.DataSetID(), PDPEndEpoch: 42}
	reader := &fakeFWSSDataSetReader{snapshotFn: func(context.Context, types.BigInt) (*warmstorage.DataSetInfo, map[string]string, error) {
		return nil, nil, ended
	}}
	target := mustWritableProviderContext(t, &fakePDPProviderClient{}, WithFWSSDataSetReader(reader))
	key, _, err := uploadTargetKey(target)
	if err != nil {
		t.Fatal(err)
	}
	state := &sharedUploadTarget{clientDataSetID: ref.ClientDataSetID(), ref: &ref, refVisible: true, changed: make(chan struct{})}
	b.targets.byKey[key] = state
	result, err := svc.Prepare(t.Context(), &PrepareOptions{PieceSizes: []uint64{1}, Contexts: []StorageContext{target}})
	if result != nil || !errors.Is(err, ended) {
		t.Fatalf("prepare=%v err=%v", result, err)
	}
	if _, err := b.targets.checkSharedUpload(t.Context(), target); !errors.Is(err, ended) || state.ref == nil || !state.ref.Equal(ref) {
		t.Fatalf("preflight=%v ref=%v", err, state.ref)
	}
}

func TestPrepareRejectsExplicitCDNForRestrictedTarget(t *testing.T) {
	for _, ready := range []bool{false, true} {
		svc, _, _, _, ref := prepareSharedFixture(t)
		calc := &stubCostCalc{out: &costs.MultiContextCosts{Ready: ready, DepositNeeded: big.NewInt(1)}}
		svc.costCalc, svc.funder = calc, &mutatingFunder{}
		provider := mustWritableProviderContext(t, &fakePDPProviderClient{}, WithCDN(true),
			WithFWSSDataSetReader(restrictedSnapshot{defaultTermsReader{ref: ref}}))
		target, err := provider.ForDataSet(ref)
		if err != nil {
			t.Fatal(err)
		}
		result, err := svc.Prepare(t.Context(), &PrepareOptions{PieceSizes: []uint64{1}, Contexts: []StorageContext{target}})
		if result != nil || !errors.Is(err, ErrInvalidArgument) || calc.gotRefs != nil {
			t.Fatalf("ready=%v prepare=%v error=%v refs=%v", ready, result, err, calc.gotRefs)
		}
	}
}
