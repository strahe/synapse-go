package storage

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/strahe/synapse-go/costs"
	"github.com/strahe/synapse-go/internal/fwssrecovery"
	"github.com/strahe/synapse-go/types"
)

func TestPrepareSharedTargetStates(t *testing.T) {
	lookupErr := errors.New("chain unavailable")
	for _, tc := range []struct {
		name                           string
		phase                          sharedUploadTargetPhase
		created, visible, found, ended bool
		consumed                       bool
		lookupErr                      error
		wantNew                        bool
		wantErr                        error
	}{
		{name: "creating", phase: sharedUploadTargetCreating, wantErr: ErrUploadTargetPending},
		{name: "submitted", phase: sharedUploadTargetSubmitted, wantErr: ErrUploadTargetPending},
		{name: "lookup in progress", phase: sharedUploadTargetLookingUp, wantErr: ErrUploadTargetPending},
		{name: "created, not yet visible", created: true, wantErr: ErrUploadTargetPending},
		{name: "created, now visible", created: true, found: true},
		{name: "active", created: true, visible: true},
		{name: "terminated", created: true, visible: true, ended: true, wantNew: true},
		{name: "recovered", found: true},
		{name: "failed and not found", wantNew: true},
		{name: "consumed ID", consumed: true, wantNew: true},
		{name: "unverified conflict", lookupErr: ErrDataSetCorrelationConflict, wantErr: ErrDataSetCorrelationConflict},
		{name: "failed lookup", lookupErr: lookupErr, wantErr: lookupErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, b, target, key, ref := prepareSharedFixture(t)
			state := &sharedUploadTarget{
				clientDataSetID: ref.ClientDataSetID(),
				phase:           tc.phase,
				changed:         make(chan struct{}),
				needsLookup:     !tc.created && tc.phase == sharedUploadTargetIdle,
				refVisible:      tc.visible,
			}
			if tc.created {
				state.ref = &ref
			}
			b.targets.byKey[key] = state
			original := *state
			if tc.ended {
				reader := svc.dataSetCostReader.(*prepareCostReader)
				reader.info.PDPEndEpoch = 999
				reader.err = ErrDataSetUnavailable
			}
			calls := 0
			target.findDataSetFn = func(_ context.Context, id types.BigInt) (DataSetRef, bool, error) {
				calls++
				if !id.Equal(ref.ClientDataSetID()) {
					t.Fatal("changed lookup ID")
				}
				if tc.consumed {
					return DataSetRef{}, false, &fwssrecovery.ConsumedClientDataSetIDError{Payer: target.ContextIdentity().Payer, ID: id, Err: ErrDataSetCorrelationConflict}
				}
				return ref, tc.found, tc.lookupErr
			}
			result, err := svc.Prepare(t.Context(), &PrepareOptions{PieceSizes: []uint64{127}, Contexts: []StorageContext{target}})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err=%v want %v", err, tc.wantErr)
			}
			gotRefs := svc.costCalc.(*stubCostCalc).gotRefs
			if tc.wantErr != nil {
				if result != nil || len(gotRefs) != 0 {
					t.Fatalf("unexpected quote %+v, refs=%+v", result, gotRefs)
				}
			} else if result == nil || len(gotRefs) != 1 || gotRefs[0].IsNewDataSet != tc.wantNew {
				t.Fatalf("result=%+v refs=%+v want new=%v", result, gotRefs, tc.wantNew)
			}
			expectedCalls := 0
			if tc.phase == sharedUploadTargetIdle && !tc.visible {
				expectedCalls = 1
			}
			if calls != expectedCalls || state.ref != original.ref || state.phase != original.phase ||
				state.changed != original.changed || state.refVisible != original.refVisible ||
				state.needsLookup != original.needsLookup || !state.clientDataSetID.Equal(original.clientDataSetID) {
				t.Fatalf("calls=%d want %d, state before=%+v after=%+v", calls, expectedCalls, original, state)
			}
		})
	}
}

func prepareSharedFixture(t *testing.T) (*Service, *UploadBatcher, *fakeUploadContext, string, DataSetRef) {
	t.Helper()
	identity := serviceTestIdentity()
	b := mustUploadBatcher(t, identity, mustTestSigner(t))
	target := sharedBatchTestTarget(identity, 1)
	key, _, err := uploadTargetKey(target)
	if err != nil {
		t.Fatal(err)
	}
	ref := testCommitDataSetRef(1, 42)
	info := activePrepareDataSetInfo(ref.DataSetID())
	info.ClientDataSetID = ref.ClientDataSetID()
	svc := newTestService()
	svc.uploadBatcher = b
	svc.dataSetCostReader = &prepareCostReader{leaves: big.NewInt(4), info: info}
	svc.costCalc = &stubCostCalc{out: &costs.MultiContextCosts{Ready: true}}
	return svc, b, target, key, ref
}

func TestPrepareDoesNotAllocateSharedTarget(t *testing.T) {
	svc, b, target, key, ref := prepareSharedFixture(t)
	b.targets.byKey[key] = &sharedUploadTarget{ref: &ref, refVisible: true, changed: make(chan struct{})}
	for _, md := range []map[string]string{{"source": "other"}, {"withCDN": ""}} {
		target.dataSetMetadata = md
		if _, err := svc.Prepare(t.Context(), &PrepareOptions{PieceSizes: []uint64{127}, Contexts: []StorageContext{target}}); err != nil {
			t.Fatal(err)
		}
		if !svc.costCalc.(*stubCostCalc).gotRefs[0].IsNewDataSet || len(b.targets.byKey) != 1 || b.nextReservation != 0 {
			t.Fatal("Prepare reused another key, allocated state or reserved an upload")
		}
	}
}

func TestPrepareSharedTargetChangesDuringLookup(t *testing.T) {
	for _, action := range []string{"target changed", "canceled", "closed"} {
		t.Run(action, func(t *testing.T) {
			svc, b, target, key, ref := prepareSharedFixture(t)
			state := &sharedUploadTarget{clientDataSetID: ref.ClientDataSetID(), ref: &ref, changed: make(chan struct{})}
			b.targets.byKey[key] = state
			started, release := make(chan struct{}), make(chan struct{})
			target.findDataSetFn = func(ctx context.Context, _ types.BigInt) (DataSetRef, bool, error) {
				close(started)
				select {
				case <-release:
					return ref, true, nil
				case <-ctx.Done():
					return DataSetRef{}, false, ctx.Err()
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := svc.Prepare(ctx, &PrepareOptions{PieceSizes: []uint64{127}, Contexts: []StorageContext{target}})
				done <- err
			}()
			select {
			case <-started:
			case err := <-done:
				t.Fatalf("no lookup: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			var want error
			switch action {
			case "target changed":
				b.targets.mu.Lock()
				state.ref = nil
				state.notifyLocked()
				b.targets.mu.Unlock()
				close(release)
				want = ErrUploadTargetPending
			case "canceled":
				cancel()
				want = context.Canceled
			case "closed":
				if err := b.Close(); err != nil {
					t.Fatal(err)
				}
				want = ErrClosed
			}
			if err := <-done; !errors.Is(err, want) {
				t.Fatalf("err=%v want %v", err, want)
			}
		})
	}
}

type failingPrepareCalculator func() error

func (fail failingPrepareCalculator) CalculateMultiContextCosts(context.Context, common.Address, []uint64, []costs.MultiContextRef, *costs.UploadCostOptions) (*costs.MultiContextCosts, error) {
	return nil, fail()
}

func TestPrepareRechecksSharedTargetAfterFailure(t *testing.T) {
	cause := errors.New("backend unavailable")
	for _, stage := range []string{"lookup", "pricing"} {
		for _, action := range []string{"stable", "changed", "closed"} {
			t.Run(stage+"/"+action, func(t *testing.T) {
				svc, b, target, key, ref := prepareSharedFixture(t)
				state := &sharedUploadTarget{
					clientDataSetID: ref.ClientDataSetID(), ref: &ref,
					refVisible: stage == "pricing", changed: make(chan struct{}),
				}
				b.targets.byKey[key] = state
				fail := func() error {
					switch action {
					case "changed":
						b.targets.mu.Lock()
						state.ref = nil
						state.notifyLocked()
						b.targets.mu.Unlock()
					case "closed":
						if err := b.Close(); err != nil {
							t.Fatal(err)
						}
					}
					return cause
				}
				if stage == "lookup" {
					target.findDataSetFn = func(context.Context, types.BigInt) (DataSetRef, bool, error) {
						return DataSetRef{}, false, fail()
					}
				} else {
					svc.costCalc = failingPrepareCalculator(fail)
				}
				result, err := svc.Prepare(t.Context(), &PrepareOptions{PieceSizes: []uint64{127}, Contexts: []StorageContext{target}})
				if result != nil || errors.Is(err, ErrClosed) != (action == "closed") ||
					errors.Is(err, ErrUploadTargetPending) != (action == "changed") ||
					(action != "closed" && !errors.Is(err, cause)) {
					t.Fatalf("result=%+v err=%v", result, err)
				}
			})
		}
	}
}

func TestSharedUploadChecksTermsBeforeStore(t *testing.T) {
	svc, b, _, _, ref := prepareSharedFixture(t)
	reader := &fakeFWSSDataSetReader{info: matchingRecoveryDataSetInfo(testProvider(), ref.DataSetID(), ref.ClientDataSetID())}
	target := mustWritableProviderContext(t, &fakePDPProviderClient{}, WithUploadBatcher(b), WithFWSSDataSetReader(reader))
	key, _, err := uploadTargetKey(target)
	if err != nil {
		t.Fatal(err)
	}
	b.targets.byKey[key] = &sharedUploadTarget{ref: &ref, refVisible: true, changed: make(chan struct{})}
	input := &readCountingReader{}
	if _, err := target.Upload(t.Context(), input, nil); !errors.Is(err, ErrUnsupportedStorageTerms) {
		t.Fatalf("context upload: %v", err)
	}
	if _, err := svc.UploadToContexts(t.Context(), input, []StorageContext{target}, nil); !errors.Is(err, ErrUnsupportedStorageTerms) {
		t.Fatalf("service upload: %v", err)
	}
	if input.reads != 0 {
		t.Fatal("upload consumed the reader before checking terms")
	}
}

func TestPrepareOnlyReplacesMatchingTerminatedTarget(t *testing.T) {
	svc, b, target, key, ref := prepareSharedFixture(t)
	b.targets.byKey[key] = &sharedUploadTarget{ref: &ref, refVisible: true, changed: make(chan struct{})}
	reader := svc.dataSetCostReader.(*prepareCostReader)
	reader.info.PDPEndEpoch = 999
	reader.info.ClientDataSetID = types.NewBigInt(9999)
	opts := &PrepareOptions{PieceSizes: []uint64{127}, Contexts: []StorageContext{target}}
	if result, err := svc.Prepare(t.Context(), opts); result != nil || !errors.Is(err, ErrDataSetCorrelationConflict) || errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("mismatched target result=%+v err=%v", result, err)
	}
	reader.info.ClientDataSetID = ref.ClientDataSetID()
	reader.info.DataSetID = testID(43)
	if result, err := svc.Prepare(t.Context(), opts); result != nil || !errors.Is(err, ErrDataSetCorrelationConflict) {
		t.Fatalf("wrong data set result=%+v err=%v", result, err)
	}
	reader.info.DataSetID = ref.DataSetID()
	reader.err = errors.New("RPC unavailable")
	if result, err := svc.Prepare(t.Context(), opts); result != nil || !errors.Is(err, reader.err) {
		t.Fatalf("leaf read failure result=%+v err=%v", result, err)
	}
}

func TestPreparePrioritizesSharedIdentityBeforeTerms(t *testing.T) {
	for _, shared := range []bool{false, true} {
		svc, b, target, key, ref := prepareSharedFixture(t)
		var upload StorageContext = target
		if shared {
			b.targets.byKey[key] = &sharedUploadTarget{clientDataSetID: ref.ClientDataSetID(), ref: &ref, refVisible: true, changed: make(chan struct{})}
		} else {
			upload = batchTestTarget(serviceTestIdentity(), ref)
		}
		reader := svc.dataSetCostReader.(*prepareCostReader)
		reader.info.StorageTermsID = nil
		reader.info.ProviderID = testID(77)
		want := ErrUnsupportedStorageTerms
		if shared {
			want = ErrDataSetCorrelationConflict
		}
		quote, err := svc.Prepare(t.Context(), &PrepareOptions{Contexts: []StorageContext{upload}, PieceSizes: []uint64{127}})
		if quote != nil || !errors.Is(err, want) || svc.costCalc.(*stubCostCalc).gotRefs != nil {
			t.Fatalf("shared=%v: quote=%v err=%v, want %v before pricing", shared, quote, err, want)
		}
	}
}
