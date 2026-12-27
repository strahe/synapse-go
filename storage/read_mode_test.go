package storage

import (
	"context"
	"errors"
	"maps"
	"math/big"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/ipfs/go-cid"

	"github.com/strahe/synapse-go/costs"
	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

func TestReadModeMetadata(t *testing.T) {
	for _, tt := range []struct {
		name    string
		mode    ReadMode
		md      map[string]string
		cdn     bool
		want    map[string]string
		invalid bool
	}{
		{"default", "", nil, false, nil, false},
		{"explicit public", ReadPublic, map[string]string{"source": "app"}, false, map[string]string{"source": "app"}, false},
		{"explicit restricted", ReadRestricted, map[string]string{"source": "app"}, false, map[string]string{"source": "app", "read": "restricted"}, false},
		{"inherit restricted", "", map[string]string{"read": " Restricted "}, false, map[string]string{"read": " Restricted "}, false},
		{"same mode", ReadRestricted, map[string]string{"read": " RESTRICTED "}, false, map[string]string{"read": " RESTRICTED "}, false},
		{"Unicode whitespace", ReadRestricted, map[string]string{"read": "\u2003ReStRiCtEd\u00a0"}, false, map[string]string{"read": "\u2003ReStRiCtEd\u00a0"}, false},
		{"restricted with dotted I", ReadRestricted, map[string]string{"read": "RESTR\u0130CTED"}, false, nil, true},
		{"inherited public with dotted I", "", map[string]string{"read": "PUBL\u0130C"}, false, nil, true},
		{"restricted with long s", "", map[string]string{"read": "re\u017ftricted"}, false, nil, true},
		{"empty value", ReadPublic, map[string]string{"read": ""}, false, map[string]string{"read": ""}, false},
		{"public conflict", ReadPublic, map[string]string{"read": "restricted"}, false, nil, true},
		{"restricted conflict", ReadRestricted, map[string]string{"read": ""}, false, nil, true},
		{"invalid mode", "other", nil, false, nil, true},
		{"invalid metadata", "", map[string]string{"read": "other"}, false, nil, true},
		{"CDN", ReadRestricted, nil, true, nil, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			original := maps.Clone(tt.md)
			got, mode, err := normalizedDataSetMetadata(tt.md, tt.cdn, tt.mode)
			if err == nil {
				if parsed, parseErr := readModeFromMetadata(got); parseErr != nil || parsed != mode {
					t.Fatalf("inconsistent read mode %q for %v", mode, got)
				}
			}
			if (err != nil) != tt.invalid || tt.invalid && !errors.Is(err, ErrInvalidArgument) || !maps.Equal(got, tt.want) {
				t.Fatalf("metadata=%v err=%v", got, err)
			}
			if got != nil {
				got["test"] = "changed"
			}
			if !maps.Equal(original, tt.md) {
				t.Fatal("mutated caller metadata")
			}
		})
	}
}

func TestManualBindingRequiresMatchingSnapshot(t *testing.T) {
	ref := testDataSetRef(testID(42), testID(7))
	fail := errors.New("snapshot unavailable")
	for _, tt := range []struct {
		name   string
		reader FWSSDataSetReader
		want   error
	}{
		{"unknown", nil, ErrUninitialized},
		{"not found", &fakeFWSSDataSetReader{infoErr: warmstorage.ErrNotFound}, warmstorage.ErrNotFound},
		{"read failure", &fakeFWSSDataSetReader{infoErr: fail}, fail},
		{"other owner", &fakeFWSSDataSetReader{info: &warmstorage.DataSetInfo{DataSetID: ref.DataSetID(), ProviderID: testID(1), ClientDataSetID: testID(7)}}, ErrInvalidArgument},
		{"other target", defaultTermsReader{ref: testDataSetRef(testID(42), testID(8))}, ErrInvalidArgument},
		{"explicit conflict", &restrictedCommitReader{defaultTermsReader: defaultTermsReader{ref: ref}}, ErrInvalidArgument},
	} {
		t.Run(tt.name, func(t *testing.T) {
			target, err := mustWritableProviderContext(t, &fakePDPProviderClient{}, WithFWSSDataSetReader(tt.reader), WithReadMode(ReadPublic)).ForDataSet(ref)
			if err != nil {
				t.Fatal(err)
			}
			data := new(readCountingReader)
			ctx := t.Context()
			if _, err := target.Store(ctx, data, nil); !errors.Is(err, tt.want) {
				t.Fatalf("Store: %v", err)
			}
			if _, err := target.Upload(ctx, data, nil); !errors.Is(err, tt.want) {
				t.Fatalf("Upload: %v", err)
			}
			if _, err := newTestService().UploadToContexts(ctx, data, []StorageContext{target}, nil); !errors.Is(err, tt.want) {
				t.Fatalf("UploadToContexts: %v", err)
			}
			if data.reads != 0 {
				t.Fatalf("read input %d times", data.reads)
			}
		})
	}
}

func TestFactoryReadModeBeforeWrites(t *testing.T) {
	svc, _, _, _, ref := prepareSharedFixture(t)
	calc := &stubCostCalc{out: &costs.MultiContextCosts{DepositNeeded: big.NewInt(1)}}
	svc.costCalc, svc.funder = calc, &mutatingFunder{}
	reader := &restrictedCommitReader{defaultTermsReader: defaultTermsReader{ref: ref}}
	signer := &trackingStorageSigner{inner: mustTestSigner(t)}
	client := &fakePDPProviderClient{
		uploadStreamingFn: streamBatchTestPiece,
		checkRestrictedFn: func(context.Context) error {
			t.Error("probed a conflicting target")
			return nil
		},
	}
	shared := mustWritableProviderContext(t, client, WithFWSSDataSetReader(reader))
	shared.core.signer = signer
	svc.contextResolver = &fakeContextResolver{providerFn: func(context.Context, types.BigInt, NewProviderContextOptions) (*ProviderContext, error) {
		return shared, nil
	}}
	ctx := t.Context()
	bind := func(mode ReadMode) *DataSetContext {
		t.Helper()
		provider, err := svc.NewProviderContext(ctx, ref.ProviderID(), NewProviderContextOptions{ReadMode: mode})
		if err != nil {
			t.Fatal(err)
		}
		target, err := provider.ForDataSet(ref)
		if err != nil {
			t.Fatal(err)
		}
		return target
	}
	target, inherited := bind(ReadPublic), bind("")
	pc := mustPieceInfo(t).CIDv2
	pieces := []PieceInput{{PieceCID: pc}}
	signed, err := target.PresignForCommit(ctx, pieces)
	if err != nil || reader.snapshots != 0 || signer.calls != 1 {
		t.Fatalf("offline presign: error=%v snapshots=%d signatures=%d", err, reader.snapshots, signer.calls)
	}
	request := PullRequest{
		Pieces: []cid.Cid{pc}, ExtraData: signed,
		From: func(cid.Cid) string {
			t.Error("resolved a source for a conflicting target")
			return shared.PieceURL(pc)
		},
	}
	check := func(op string, err error) {
		t.Helper()
		if !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("%s: %v, want ErrInvalidArgument", op, err)
		}
	}
	store, upload := strings.NewReader("x"), strings.NewReader("x")
	_, err = target.Store(ctx, store, nil)
	check("Store", err)
	_, err = target.Upload(ctx, upload, nil)
	check("Upload", err)
	_, err = target.Pull(ctx, request)
	check("Pull", err)
	_, err = target.SubmitPull(ctx, request)
	check("SubmitPull", err)
	_, err = target.Commit(ctx, CommitRequest{Pieces: pieces})
	check("Commit", err)
	if store.Len() != 1 || upload.Len() != 1 || signer.calls != 1 || reader.snapshots != 5 {
		t.Errorf("bytes left=%d/%d signatures=%d snapshots=%d", store.Len(), upload.Len(), signer.calls, reader.snapshots)
	}
	prepare := func(bound *DataSetContext) (*PrepareResult, error) {
		return svc.Prepare(ctx, &PrepareOptions{PieceSizes: []uint64{1}, Contexts: []StorageContext{bound}})
	}
	if result, err := prepare(target); result != nil || !errors.Is(err, ErrInvalidArgument) || calc.gotRefs != nil {
		t.Errorf("public: result=%v error=%v refs=%v", result, err, calc.gotRefs)
	}
	if result, err := prepare(inherited); err != nil || result.Transaction == nil || len(calc.gotRefs) != 1 || calc.gotRefs[0].IsNewDataSet {
		t.Fatalf("inherited: result=%v error=%v refs=%v", result, err, calc.gotRefs)
	}
}

func TestBatchedUploadTracksSnapshotLookup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		batcher := mustUploadBatcher(t, serviceTestIdentity(), mustTestSigner(t))
		started := make(chan struct{})
		reader := &fakeFWSSDataSetReader{snapshotFn: func(ctx context.Context, _ types.BigInt) (*warmstorage.DataSetInfo, map[string]string, error) {
			close(started)
			<-ctx.Done()
			return nil, nil, ctx.Err()
		}}
		provider := mustWritableProviderContext(t, &fakePDPProviderClient{}, WithFWSSDataSetReader(reader), WithUploadBatcher(batcher))
		target, err := provider.ForDataSet(testCommitDataSetRef(1, 42))
		if err != nil {
			t.Fatal(err)
		}
		input := new(readCountingReader)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		upload := make(chan error, 1)
		go func() {
			_, err := target.Upload(ctx, input, nil)
			upload <- err
		}()
		select {
		case <-started:
		case err := <-upload:
			t.Fatalf("upload stopped before snapshot: %v", err)
		}
		flush := make(chan error, 1)
		go func() { flush <- batcher.Flush(ctx) }()
		synctest.Wait()
		select {
		case err := <-flush:
			t.Fatalf("Flush returned during snapshot lookup: %v", err)
		default:
		}
		if err := batcher.Close(); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		select {
		case err := <-upload:
			if !errors.Is(err, ErrClosed) || input.reads != 0 {
				t.Fatalf("upload error=%v reads=%d", err, input.reads)
			}
		default:
			t.Fatal("Close did not cancel the snapshot lookup")
		}
		if err := <-flush; !errors.Is(err, ErrClosed) {
			t.Fatalf("Flush: %v", err)
		}
	})
}

func TestForDataSetUsesIndependentChainModes(t *testing.T) {
	reader := &fakeFWSSDataSetReader{snapshotFn: func(_ context.Context, id types.BigInt) (*warmstorage.DataSetInfo, map[string]string, error) {
		metadata := map[string]string{}
		if id.Equal(testID(43)) {
			metadata["read"] = "restricted"
		}
		return activePrepareDataSetInfo(id), metadata, nil
	}}
	provider := mustWritableProviderContext(t, &fakePDPProviderClient{}, WithFWSSDataSetReader(reader))
	for _, id := range []uint64{43, 42} {
		bound, err := provider.ForDataSet(testDataSetRef(testID(id), types.BigInt{}))
		if err != nil {
			t.Fatal(err)
		}
		got, err := bound.resolveReadMode(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if (got.core.readMode == ReadRestricted) != (id == 43) || got.core.binding == nil || bound.core.binding != nil || provider.core.readMode != ReadPublic {
			t.Fatalf("data set %d resolved to %q or changed the source", id, got.core.readMode)
		}
	}
}

func TestSharedDataSetRequiresExactReadMetadata(t *testing.T) {
	ref := testCommitDataSetRef(1, 42)
	reader := &fakeFWSSDataSetReader{snapshotFn: func(_ context.Context, id types.BigInt) (*warmstorage.DataSetInfo, map[string]string, error) {
		return activePrepareDataSetInfo(id), map[string]string{"read": "public"}, nil
	}}
	provider := mustWritableProviderContext(t, &fakePDPProviderClient{}, WithFWSSDataSetReader(reader))
	if _, err := resolveSharedTarget(t.Context(), provider, ref); !errors.Is(err, ErrDataSetCorrelationConflict) {
		t.Fatalf("shared metadata mismatch: %v", err)
	}
}
