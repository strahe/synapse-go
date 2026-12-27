package storage

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ipfs/go-cid"

	iabi "github.com/strahe/synapse-go/internal/abi"
	"github.com/strahe/synapse-go/pdp"
	"github.com/strahe/synapse-go/spregistry"
	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

func TestTransferUsesCompleteSnapshot(t *testing.T) {
	ref := testDataSetRef(testID(42), testID(7))
	active := activePrepareDataSetInfo(ref.DataSetID())
	active.ClientDataSetID = ref.ClientDataSetID()
	for _, tc := range []struct {
		name   string
		change func(*warmstorage.DataSetInfo)
		want   error
	}{
		{"ended", func(i *warmstorage.DataSetInfo) { i.PDPEndEpoch = 123 }, nil},
		{"unsupported", func(i *warmstorage.DataSetInfo) { i.StorageTermsID = nil }, ErrUnsupportedStorageTerms},
		{"different provider", func(i *warmstorage.DataSetInfo) { i.ProviderID = testID(2) }, ErrInvalidArgument},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := *active
			tc.change(&bad)
			reader := &fakeFWSSDataSetReader{info: active, snapshotFn: func(context.Context, types.BigInt) (*warmstorage.DataSetInfo, map[string]string, error) {
				return &bad, map[string]string{}, nil
			}}
			bound, err := mustWritableProviderContext(t, &fakePDPProviderClient{}, WithFWSSDataSetReader(reader)).ForDataSet(ref)
			if err != nil {
				t.Fatal(err)
			}
			input := new(readCountingReader)
			svc := newTestService()
			svc.dsReader = reader
			check := func(op string, err error) {
				t.Helper()
				if tc.want == nil {
					if _, ok := errors.AsType[*DataSetPDPPaymentTerminatedError](err); !ok {
						t.Errorf("%s: expected termination, got %v", op, err)
					}
				} else if !errors.Is(err, tc.want) {
					t.Errorf("%s: %v", op, err)
				}
			}
			_, err = svc.UploadToContexts(t.Context(), input, []StorageContext{bound}, nil)
			check("explicit upload", err)
			_, err = bound.Store(t.Context(), input, nil)
			check("store", err)
			pull := PullRequest{
				Pieces: []cid.Cid{mustPieceInfo(t).CIDv2}, ExtraData: []byte{1},
				From: func(cid.Cid) string {
					t.Fatal("requested a source for an invalid target")
					return ""
				},
			}
			_, err = bound.SubmitPull(t.Context(), pull)
			check("submit pull", err)
			_, err = bound.Pull(t.Context(), pull)
			check("pull", err)
			if reader.calls != 0 || input.reads != 0 {
				t.Fatalf("ordinary reads=%d, input reads=%d", reader.calls, input.reads)
			}
		})
	}
}

func TestResolverRetainsVerifiedPayerForExternalCommit(t *testing.T) {
	info := activePrepareDataSetInfo(testID(42))
	info.ClientDataSetID = testID(7)
	other := *info
	other.Payer = testProvider().Payee
	for _, payer := range []common.Address{{}, other.Payer, info.Payer} {
		t.Run(payer.Hex(), func(t *testing.T) {
			r := newTestServiceResolver(t, serviceResolverFixture{
				activeProviders: []spregistry.PDPProvider{testPDPProvider(info.ProviderID, testProvider().ServiceURL)},
				dataSetsByID:    map[string]*warmstorage.DataSetInfo{testIDKey(42): info},
			})
			reader := &fakeFWSSDataSetReader{info: &other}
			r.newContext = func(p Provider, _ ContextFactoryOptions) (*ProviderContext, error) {
				return newProviderContext(p, &fakePDPProviderClient{}, nil, WithPayer(payer), WithFWSSDataSetReader(reader))
			}
			target, err := r.ResolveDataSetContext(t.Context(), info.DataSetID, NewDataSetContextOptions{})
			if payer == other.Payer {
				if !errors.Is(err, ErrInvalidArgument) || target != nil {
					t.Fatalf("conflicting factory: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if target.ContextIdentity().Payer != payer {
				t.Fatal("overwrote signer configuration")
			}
			req := CommitRequest{Pieces: []PieceInput{{PieceCID: mustPieceInfo(t).CIDv2}}, ExtraData: []byte{1}}
			if _, err = target.SubmitCommit(t.Context(), req); !errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("submit after payer change: %v", err)
			}
		})
	}
}

func TestUploadRejectsConflictingDataSetRecord(t *testing.T) {
	ref := testDataSetRef(testID(42), testID(7))
	client := &fakePDPProviderClient{
		uploadStreamingFn: func(context.Context, io.Reader, pdp.UploadPieceStreamingOptions) (*pdp.UploadStreamingResult, error) {
			t.Fatal("started upload after reading a conflicting data set record")
			return nil, nil
		},
	}
	current := activePrepareDataSetInfo(ref.DataSetID())
	current.ClientDataSetID = ref.ClientDataSetID()
	reader := &fakeFWSSDataSetReader{
		info:       current,
		snapshotFn: defaultTermsReader{ref: ref}.GetDataSetWithMetadata,
	}
	provider := mustWritableProviderContext(t, client, WithFWSSDataSetReader(reader))
	bound, err := provider.ForDataSet(ref)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	opened, err := bound.resolveReadMode(ctx)
	if err != nil {
		t.Fatal(err)
	}
	input := new(readCountingReader)
	current.Payer = testProvider().Payee
	if _, err := opened.Upload(ctx, input, nil); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("changed payer on opened target: %v", err)
	}

	current.Payer = testPayer()
	current.ProviderID = testID(2)
	service := newTestService()
	if _, err := service.UploadToContexts(ctx, input, []StorageContext{opened}, nil); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("changed provider after snapshot: %v", err)
	}

	current.ProviderID = ref.ProviderID()
	other := *current
	other.ClientDataSetID = testID(8)
	service.dsReader = &fakeFWSSDataSetReader{info: &other}
	if _, err := service.UploadToContexts(ctx, input, []StorageContext{opened}, nil); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("conflicting service reader: %v", err)
	}
	if input.reads != 0 {
		t.Fatalf("read input %d times", input.reads)
	}
}

func TestSharedSnapshotIdentity(t *testing.T) {
	for _, tc := range []struct {
		name             string
		readErr          error
		shared, conflict bool
	}{
		{"wrong ID", iabi.ErrUnexpectedDataSetID, true, true},
		{"malformed metadata", iabi.ErrInconsistentSnapshot, true, false},
		{"explicit data set", iabi.ErrUnexpectedDataSetID, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref := testDataSetRef(testID(42), testID(7))
			reader := &fakeFWSSDataSetReader{infoErr: tc.readErr}
			_, _, err := ref.readUploadSnapshot(t.Context(), reader, testPayer(), tc.shared)
			if !errors.Is(err, tc.readErr) || !isTargetCheckError(err) || errors.Is(err, ErrDataSetCorrelationConflict) != tc.conflict {
				t.Fatalf("expected snapshot error with correlation conflict=%t, got %v", tc.conflict, err)
			}
		})
	}
}

func TestSharedUploadRejectsConflictingTermination(t *testing.T) {
	_, b, _, _, ref := prepareSharedFixture(t)
	record := activePrepareDataSetInfo(ref.DataSetID())
	record.ClientDataSetID = testID(8)
	record.PDPEndEpoch = 123
	reader := &fakeFWSSDataSetReader{info: record}
	target := mustWritableProviderContext(t, &fakePDPProviderClient{}, WithFWSSDataSetReader(reader))
	key, _, err := uploadTargetKey(target)
	if err != nil {
		t.Fatal(err)
	}
	b.targets.byKey[key] = &sharedUploadTarget{ref: &ref, refVisible: true, changed: make(chan struct{})}
	if _, err := b.targets.checkSharedUpload(t.Context(), target); !errors.Is(err, ErrDataSetCorrelationConflict) || errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("termination on another target: %v", err)
	}
	record.ClientDataSetID = ref.ClientDataSetID()
	record.DataSetID = testID(43)
	if _, err := b.targets.checkSharedUpload(t.Context(), target); !errors.Is(err, ErrDataSetCorrelationConflict) {
		t.Fatalf("termination on another data set: %v", err)
	}
	record.DataSetID = ref.DataSetID()
	if _, err := b.targets.checkSharedUpload(t.Context(), target); err != nil {
		t.Fatalf("matching termination should allow replacement: %v", err)
	}
}

func TestSharedUploadRejectsIdentityChangeBeforeCommit(t *testing.T) {
	for _, mode := range []string{"direct", "batched"} {
		t.Run(mode, func(t *testing.T) {
			var opts Options
			if mode == "batched" {
				opts.UploadBatcher = chainCheckUploadBatcher(t)
			}
			svc := mustNewService(t, opts)
			sp := newDirectUploadSP(t, 58)
			sp.upload(t, svc, sp.target, 'a', true)
			active := *sp.reader.info
			sp.reader.snapshotFn = func(context.Context, types.BigInt) (*warmstorage.DataSetInfo, map[string]string, error) {
				return &active, map[string]string{}, nil
			}
			sp.reader.infoFn = func(context.Context, types.BigInt) (*warmstorage.DataSetInfo, error) {
				changed := active
				changed.Payer = common.HexToAddress("0xbad")
				return &changed, nil
			}
			out := awaitPipeline(t, startDirectUpload(t.Context(), svc, 'b', sp.target))
			commit, ok := errors.AsType[*CommitError](out.err)
			if !ok || !errors.Is(out.err, ErrDataSetCorrelationConflict) || errors.Is(out.err, ErrInvalidArgument) ||
				len(commit.FailedAttempts) != 1 || commit.FailedAttempts[0].Submission != nil || len(sp.writes) != 1 {
				t.Fatalf("error=%v writes=%d, want a shared identity conflict before submission", out.err, len(sp.writes))
			}
		})
	}
}
