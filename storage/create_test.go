package storage

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/strahe/synapse-go/spregistry"
	"github.com/strahe/synapse-go/types"
)

type fakeContextResolver struct {
	providerFn func(context.Context, types.BigInt, NewProviderContextOptions) (*ProviderContext, error)
	dataSetFn  func(context.Context, types.BigInt, NewDataSetContextOptions) (*DataSetContext, error)
}

func (r *fakeContextResolver) ResolveProviderContext(ctx context.Context, id types.BigInt, opts NewProviderContextOptions) (*ProviderContext, error) {
	if r.providerFn == nil {
		return nil, errors.New("unexpected ResolveProviderContext")
	}
	return r.providerFn(ctx, id, opts)
}

func (r *fakeContextResolver) ResolveDataSetContext(ctx context.Context, id types.BigInt, opts NewDataSetContextOptions) (*DataSetContext, error) {
	if r.dataSetFn == nil {
		return nil, errors.New("unexpected ResolveDataSetContext")
	}
	return r.dataSetFn(ctx, id, opts)
}

type fakeContextSelector struct {
	providerFn func(context.Context, SelectProviderContextOptions) (*ProviderContext, error)
	uploadFn   func(context.Context, SelectUploadContextsOptions) (*UploadContextSelection, error)
}

func (s *fakeContextSelector) SelectProviderContext(ctx context.Context, opts SelectProviderContextOptions) (*ProviderContext, error) {
	if s.providerFn == nil {
		return nil, errors.New("unexpected SelectProviderContext")
	}
	return s.providerFn(ctx, opts)
}

func (s *fakeContextSelector) SelectUploadContexts(ctx context.Context, opts SelectUploadContextsOptions) (*UploadContextSelection, error) {
	if s.uploadFn == nil {
		return nil, errors.New("unexpected SelectUploadContexts")
	}
	return s.uploadFn(ctx, opts)
}

func testProviderContextWithID(t *testing.T, id types.BigInt, identity ContextIdentity) *ProviderContext {
	t.Helper()
	provider := testProvider()
	provider.ID = id
	ctx, err := newProviderContext(
		provider,
		&fakePDPProviderClient{},
		mustTestSigner(t),
		WithPayer(identity.Payer),
		WithChainID(identity.ChainID),
		WithRecordKeeper(identity.RecordKeeper),
	)
	if err != nil {
		t.Fatalf("NewProviderContext: %v", err)
	}
	return ctx
}

func serviceTestIdentity() ContextIdentity {
	return ContextIdentity{Payer: testPayer(), ChainID: types.ChainID(314159), RecordKeeper: testRecordKeeper()}
}

func TestServiceNewProviderContextResolvesDefaultsAndCopiesInputs(t *testing.T) {
	svc := newTestService()
	svc.source = "app"
	svc.defaultWithCDN = true
	want := testProviderContextWithID(t, types.NewBigInt(9), serviceTestIdentity())
	metadata := map[string]string{"env": "prod"}
	withCDN := false

	svc.contextResolver = &fakeContextResolver{providerFn: func(_ context.Context, id types.BigInt, opts NewProviderContextOptions) (*ProviderContext, error) {
		if !id.Equal(types.NewBigInt(9)) {
			t.Fatalf("providerID=%s want 9", id.String())
		}
		if opts.DataSetMetadata["source"] != "app" || opts.DataSetMetadata["env"] != "prod" {
			t.Fatalf("metadata=%v", opts.DataSetMetadata)
		}
		if opts.WithCDN == nil || *opts.WithCDN {
			t.Fatalf("WithCDN=%v want false", opts.WithCDN)
		}
		metadata["env"] = "mutated"
		withCDN = true
		if opts.DataSetMetadata["env"] != "prod" || *opts.WithCDN {
			t.Fatal("resolver options alias caller-owned values")
		}
		return want, nil
	}}

	got, err := svc.NewProviderContext(context.Background(), types.NewBigInt(9), NewProviderContextOptions{
		DataSetMetadata: metadata,
		WithCDN:         &withCDN,
	})
	if err != nil {
		t.Fatalf("NewProviderContext: %v", err)
	}
	if got == want || got.core.targets != svc.uploadTargets() || want.core.targets == got.core.targets ||
		!got.ProviderID().Equal(want.ProviderID()) || got.ServiceURL() != want.ServiceURL() || got.CDNEnabled() != want.CDNEnabled() {
		t.Fatal("service context must keep the provider and use the service's own upload state")
	}
}

func TestServiceNewDataSetContextValidatesReturnedTarget(t *testing.T) {
	svc := newTestService()
	providerID := testProvider().ID
	dataSetID := types.NewBigInt(42)
	provider := mustWritableProviderContext(t, &fakePDPProviderClient{})
	want, err := provider.bindSnapshot(testDataSetRef(dataSetID, types.BigInt{}), map[string]string{}, dataSetBinding{payer: testPayer()})
	if err != nil {
		t.Fatal(err)
	}
	svc.contextResolver = &fakeContextResolver{dataSetFn: func(_ context.Context, id types.BigInt, opts NewDataSetContextOptions) (*DataSetContext, error) {
		if !id.Equal(dataSetID) || opts.ProviderID == nil || !opts.ProviderID.Equal(providerID) {
			t.Fatalf("id/options mismatch: %s %+v", id.String(), opts)
		}
		return want, nil
	}}

	got, err := svc.NewDataSetContext(context.Background(), dataSetID, NewDataSetContextOptions{ProviderID: &providerID})
	if err != nil {
		t.Fatalf("NewDataSetContext: %v", err)
	}
	if got != want {
		t.Fatalf("got=%p want=%p", got, want)
	}
}

func TestServiceRejectsReadModeDowngrade(t *testing.T) {
	svc := newTestService()
	public := mustWritableProviderContext(t, &fakePDPProviderClient{})
	svc.contextResolver = &fakeContextResolver{providerFn: func(_ context.Context, _ types.BigInt, opts NewProviderContextOptions) (*ProviderContext, error) {
		if opts.DataSetMetadata["read"] != "restricted" {
			t.Fatalf("read metadata missing: %v", opts.DataSetMetadata)
		}
		delete(opts.DataSetMetadata, "read")
		return public, nil
	}}
	if target, err := svc.NewProviderContext(t.Context(), public.ProviderID(), NewProviderContextOptions{ReadMode: ReadRestricted}); target != nil || !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("accepted public provider: %v, %v", target, err)
	}

	svc.contextSelector = &fakeContextSelector{uploadFn: func(_ context.Context, opts SelectUploadContextsOptions) (*UploadContextSelection, error) {
		if opts.ReadMode != ReadRestricted || opts.DataSetMetadata["read"] != " Restricted " {
			t.Fatalf("mode=%q metadata=%v", opts.ReadMode, opts.DataSetMetadata)
		}
		return &UploadContextSelection{Contexts: []StorageContext{public}, RequestedCopies: 1, Complete: true}, nil
	}}
	selected, err := svc.SelectUploadContexts(t.Context(), SelectUploadContextsOptions{
		Copies: 1, DataSetMetadata: map[string]string{"read": " Restricted "},
	})
	if selected != nil || !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("accepted public provider for restricted metadata: %v, %v", selected, err)
	}
}

func TestFactoryReadModeOnManualBinding(t *testing.T) {
	ref := testDataSetRef(testID(42), testID(7))
	reader := restrictedSnapshot{defaultTermsReader{ref: ref}}
	shared := mustWritableProviderContext(t, &fakePDPProviderClient{}, WithFWSSDataSetReader(reader))
	defaultKey, _, err := uploadTargetKey(shared)
	if err != nil {
		t.Fatal(err)
	}
	resolver := newTestServiceResolver(t, serviceResolverFixture{
		approvedProviderIDs: []types.BigInt{shared.ProviderID()},
		activeProviders:     []spregistry.PDPProvider{testPDPProvider(shared.ProviderID(), shared.ServiceURL())},
	})
	resolver.newContext = func(_ Provider, opts ContextFactoryOptions) (*ProviderContext, error) {
		if len(opts.DataSetMetadata) == 0 {
			return shared, nil
		}
		return mustWritableProviderContext(t, &fakePDPProviderClient{}, WithFWSSDataSetReader(reader), WithDataSetMetadata(opts.DataSetMetadata)), nil
	}
	svc := newTestService()
	svc.contextResolver, svc.contextSelector = resolver, resolver
	cached := *resolver
	cached.newContext = func(Provider, ContextFactoryOptions) (*ProviderContext, error) { return shared, nil }
	current := *resolver
	current.newContext = func(_ Provider, opts ContextFactoryOptions) (*ProviderContext, error) {
		return mustWritableProviderContext(t, &fakePDPProviderClient{}, WithFWSSDataSetReader(reader), WithDataSetMetadata(opts.DataSetMetadata), WithReadMode(opts.ReadMode)), nil
	}
	custom := newTestService()
	custom.contextResolver = &fakeContextResolver{providerFn: func(context.Context, types.BigInt, NewProviderContextOptions) (*ProviderContext, error) {
		return shared, nil
	}}
	custom.contextSelector = &fakeContextSelector{
		providerFn: func(context.Context, SelectProviderContextOptions) (*ProviderContext, error) { return shared, nil },
		uploadFn: func(_ context.Context, opts SelectUploadContextsOptions) (*UploadContextSelection, error) {
			result := &UploadContextSelection{Contexts: []StorageContext{shared}, RequestedCopies: opts.Copies, Complete: opts.Copies == 1}
			if !result.Complete {
				return result, &InsufficientUploadContextsError{Requested: opts.Copies, Available: 1}
			}
			return result, nil
		},
	}
	pc := mustPieceInfo(t).CIDv2
	for _, tc := range []struct {
		name     string
		open     func(context.Context, types.BigInt, NewProviderContextOptions) (*ProviderContext, error)
		selector ContextSelector
	}{
		{"resolver", resolver.ResolveProviderContext, resolver},
		{"cached", cached.ResolveProviderContext, &cached},
		{"current", current.ResolveProviderContext, &current},
		{"service", svc.NewProviderContext, svc},
		{"custom", custom.NewProviderContext, custom},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check := func(t *testing.T, mode ReadMode, md map[string]string, want error) {
				t.Helper()
				ctx := t.Context()
				verify := func(op string, target *ProviderContext, err error) {
					t.Helper()
					if err != nil {
						t.Fatalf("%s: %v", op, err)
					}
					if !maps.Equal(target.DataSetMetadata(), md) {
						t.Fatalf("%s: metadata=%v, want %v", op, target.DataSetMetadata(), md)
					}
					if key, _, err := uploadTargetKey(target); err != nil || (key == defaultKey) != (md == nil) {
						t.Fatalf("%s: unexpected batch key for mode=%q metadata=%v: %v", op, mode, md, err)
					}
					bound, err := target.ForDataSet(ref)
					if err != nil {
						t.Fatalf("%s: %v", op, err)
					}
					if _, err := bound.Download(ctx, pc); !errors.Is(err, want) {
						t.Errorf("%s: mode=%q metadata=%v, download=%v, want %v", op, mode, md, err, want)
					}
				}
				target, err := tc.open(ctx, ref.ProviderID(), NewProviderContextOptions{ReadMode: mode, DataSetMetadata: md})
				verify("open", target, err)
				target, err = tc.selector.SelectProviderContext(ctx, SelectProviderContextOptions{ReadMode: mode, DataSetMetadata: md})
				verify("select provider", target, err)
				for _, copies := range []int{1, 2} {
					result, err := tc.selector.SelectUploadContexts(ctx, SelectUploadContextsOptions{Copies: copies, ReadMode: mode, DataSetMetadata: md})
					var wantErr error
					if copies == 2 {
						wantErr = ErrInsufficientUploadContexts
					}
					if result == nil || len(result.Contexts) != 1 || result.Complete != (copies == 1) || !errors.Is(err, wantErr) {
						t.Fatalf("copies=%d selection=%+v error=%v", copies, result, err)
					}
					verify("select upload", result.Contexts[0].(*ProviderContext), nil)
				}
			}
			for range 2 {
				check(t, "", nil, ErrAuthorization)
				check(t, ReadPublic, nil, ErrInvalidArgument)
			}
			check(t, "", map[string]string{"read": ""}, ErrInvalidArgument)
			check(t, "", map[string]string{"read": " Public "}, ErrInvalidArgument)
			t.Run("default", func(t *testing.T) {
				t.Parallel()
				check(t, "", nil, ErrAuthorization)
			})
			t.Run("public", func(t *testing.T) {
				t.Parallel()
				check(t, ReadPublic, nil, ErrInvalidArgument)
			})
		})
	}
	if shared.core.readExplicit || len(shared.DataSetMetadata()) != 0 {
		t.Fatal("changed the factory's shared provider")
	}
}

func TestFactoryReadMetadataLimit(t *testing.T) {
	md := make(map[string]string, maxDataSetMetadataKeys)
	for i := range maxDataSetMetadataKeys {
		md[fmt.Sprint(i)] = "x"
	}
	provider := mustWritableProviderContext(t, &fakePDPProviderClient{}, WithDataSetMetadata(md))
	svc := newTestService()
	svc.contextResolver = &fakeContextResolver{providerFn: func(context.Context, types.BigInt, NewProviderContextOptions) (*ProviderContext, error) {
		return provider, nil
	}}
	opts := NewProviderContextOptions{DataSetMetadata: map[string]string{"read": " Public "}}
	if got, err := svc.NewProviderContext(t.Context(), provider.ProviderID(), opts); got != nil || !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("accepted too much metadata: %v, %v", got, err)
	}
	delete(md, "0")
	md["read"] = ""
	provider = mustWritableProviderContext(t, &fakePDPProviderClient{}, WithDataSetMetadata(md))
	got, err := svc.NewProviderContext(t.Context(), provider.ProviderID(), opts)
	if err != nil || got.DataSetMetadata()["read"] != " Public " || !maps.Equal(provider.DataSetMetadata(), md) {
		t.Fatalf("existing key: got=%v, original=%v, err=%v", got, provider.DataSetMetadata(), err)
	}
}

func TestServiceContextConstructorsRejectWrongResolverTargets(t *testing.T) {
	identity := serviceTestIdentity()
	requestedProviderID := types.NewBigInt(9)

	t.Run("provider mismatch", func(t *testing.T) {
		svc := newTestService()
		svc.contextResolver = &fakeContextResolver{providerFn: func(context.Context, types.BigInt, NewProviderContextOptions) (*ProviderContext, error) {
			return testProviderContextWithID(t, types.NewBigInt(8), identity), nil
		}}
		result, err := svc.NewProviderContext(context.Background(), requestedProviderID, NewProviderContextOptions{})
		if result != nil || !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("result=%v error=%v want ErrInvalidArgument", result, err)
		}
	})

	t.Run("data-set mismatch", func(t *testing.T) {
		svc := newTestService()
		wrong := mustWritableDataSetContext(t, &fakePDPProviderClient{}, testDataSetRef(types.NewBigInt(43), types.NewBigInt(1)))
		svc.contextResolver = &fakeContextResolver{dataSetFn: func(context.Context, types.BigInt, NewDataSetContextOptions) (*DataSetContext, error) {
			return wrong, nil
		}}
		result, err := svc.NewDataSetContext(context.Background(), types.NewBigInt(42), NewDataSetContextOptions{})
		if result != nil || !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("result=%v error=%v want ErrInvalidArgument", result, err)
		}
	})

	t.Run("typed nil data set", func(t *testing.T) {
		svc := newTestService()
		svc.contextResolver = &fakeContextResolver{dataSetFn: func(context.Context, types.BigInt, NewDataSetContextOptions) (*DataSetContext, error) {
			return nil, nil
		}}
		result, err := svc.NewDataSetContext(context.Background(), types.NewBigInt(42), NewDataSetContextOptions{})
		if result != nil || !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("result=%v error=%v want ErrInvalidArgument", result, err)
		}
	})
}

func TestServiceContextConstructorsRequireExplicitNonZeroIDs(t *testing.T) {
	svc := newTestService()
	for name, call := range map[string]func() error{
		"provider": func() error {
			_, err := svc.NewProviderContext(context.Background(), types.BigInt{}, NewProviderContextOptions{})
			return err
		},
		"data set": func() error {
			_, err := svc.NewDataSetContext(context.Background(), types.BigInt{}, NewDataSetContextOptions{})
			return err
		},
		"data-set provider assertion": func() error {
			zero := types.BigInt{}
			_, err := svc.NewDataSetContext(context.Background(), types.NewBigInt(1), NewDataSetContextOptions{ProviderID: &zero})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			if err := call(); !errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("error=%v want ErrInvalidArgument", err)
			}
		})
	}
}

func TestServiceSelectUploadContextsPreservesUsablePartialSelection(t *testing.T) {
	svc := newTestService()
	ctx1 := testProviderContextWithID(t, types.NewBigInt(1), serviceTestIdentity())
	svc.contextSelector = &fakeContextSelector{uploadFn: func(_ context.Context, opts SelectUploadContextsOptions) (*UploadContextSelection, error) {
		return &UploadContextSelection{
			Contexts:        []StorageContext{ctx1},
			RequestedCopies: opts.Copies,
			Complete:        false,
		}, &InsufficientUploadContextsError{Requested: opts.Copies, Available: 1}
	}}

	selection, err := svc.SelectUploadContexts(context.Background(), SelectUploadContextsOptions{Copies: 2})
	if !errors.Is(err, ErrInsufficientUploadContexts) {
		t.Fatalf("error=%v want ErrInsufficientUploadContexts", err)
	}
	var insufficient *InsufficientUploadContextsError
	if !errors.As(err, &insufficient) || insufficient.Requested != 2 || insufficient.Available != 1 {
		t.Fatalf("error=%#v", err)
	}
	if selection == nil || len(selection.Contexts) != 1 || !selection.Contexts[0].ProviderID().Equal(ctx1.ProviderID()) || selection.Contexts[0].(*ProviderContext).core.targets != svc.uploadTargets() || selection.Complete {
		t.Fatalf("selection=%+v", selection)
	}
}

func TestServiceSelectUploadContextsDiscardsHardErrorResult(t *testing.T) {
	svc := newTestService()
	wantErr := errors.New("rpc failed")
	ctx1 := testProviderContextWithID(t, types.NewBigInt(1), serviceTestIdentity())
	svc.contextSelector = &fakeContextSelector{uploadFn: func(context.Context, SelectUploadContextsOptions) (*UploadContextSelection, error) {
		return &UploadContextSelection{Contexts: []StorageContext{ctx1}, RequestedCopies: 1, Complete: true}, wantErr
	}}

	selection, err := svc.SelectUploadContexts(context.Background(), SelectUploadContextsOptions{Copies: 1})
	if selection != nil || !errors.Is(err, wantErr) {
		t.Fatalf("selection=%v error=%v", selection, err)
	}
}

func TestServiceSelectProviderContextRejectsNilCore(t *testing.T) {
	svc := newTestService()
	svc.contextSelector = &fakeContextSelector{providerFn: func(context.Context, SelectProviderContextOptions) (*ProviderContext, error) {
		return &ProviderContext{}, nil
	}}
	result, err := svc.SelectProviderContext(context.Background(), SelectProviderContextOptions{})
	if result != nil || !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("result=%v error=%v want ErrInvalidArgument", result, err)
	}
}

func TestServiceUploadToContextsIncompleteServiceIdentity(t *testing.T) {
	svc, err := New(Options{PayerAddress: testPayer()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	reader := &readCountingReader{}
	result, err := svc.UploadToContexts(context.Background(), reader, []StorageContext{&fakeUploadContext{id: types.NewBigInt(1)}}, nil)
	if result != nil || !errors.Is(err, ErrInvalidArgument) || !strings.Contains(err.Error(), "service identity") || strings.Contains(err.Error(), "does not match") {
		t.Fatalf("result=%v error=%v want ErrInvalidArgument service identity", result, err)
	}
	if reader.reads != 0 {
		t.Fatalf("reader reads=%d want 0", reader.reads)
	}
}

func TestServiceSelectUploadContextsRejectsTypedNilAndIdentityMismatch(t *testing.T) {
	for _, tt := range []struct {
		name string
		ctx  StorageContext
	}{
		{name: "typed nil", ctx: (*ProviderContext)(nil)},
		{name: "nil core", ctx: &ProviderContext{}},
		{name: "wrong payer", ctx: testProviderContextWithID(t, types.NewBigInt(1), ContextIdentity{
			Payer: common.HexToAddress("0x9999"), ChainID: types.ChainID(314159), RecordKeeper: testRecordKeeper(),
		})},
	} {
		t.Run(tt.name, func(t *testing.T) {
			svc := newTestService()
			svc.contextSelector = &fakeContextSelector{uploadFn: func(context.Context, SelectUploadContextsOptions) (*UploadContextSelection, error) {
				return &UploadContextSelection{Contexts: []StorageContext{tt.ctx}, RequestedCopies: 1, Complete: true}, nil
			}}
			selection, err := svc.SelectUploadContexts(context.Background(), SelectUploadContextsOptions{Copies: 1})
			if selection != nil || !errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("selection=%v error=%v", selection, err)
			}
		})
	}
}

func TestServiceSelectUploadContextsRejectsEveryIdentityMismatch(t *testing.T) {
	valid := serviceTestIdentity()
	tests := map[string]ContextIdentity{
		"zero payer":         {ChainID: valid.ChainID, RecordKeeper: valid.RecordKeeper},
		"wrong payer":        {Payer: common.HexToAddress("0x9999"), ChainID: valid.ChainID, RecordKeeper: valid.RecordKeeper},
		"zero chain":         {Payer: valid.Payer, RecordKeeper: valid.RecordKeeper},
		"wrong chain":        {Payer: valid.Payer, ChainID: types.ChainID(1), RecordKeeper: valid.RecordKeeper},
		"zero recordKeeper":  {Payer: valid.Payer, ChainID: valid.ChainID},
		"wrong recordKeeper": {Payer: valid.Payer, ChainID: valid.ChainID, RecordKeeper: common.HexToAddress("0x8888")},
	}
	for name, identity := range tests {
		t.Run(name, func(t *testing.T) {
			svc := newTestService()
			storageCtx := testProviderContextWithID(t, types.NewBigInt(1), identity)
			svc.contextSelector = &fakeContextSelector{uploadFn: func(context.Context, SelectUploadContextsOptions) (*UploadContextSelection, error) {
				return &UploadContextSelection{Contexts: []StorageContext{storageCtx}, RequestedCopies: 1, Complete: true}, nil
			}}
			selection, err := svc.SelectUploadContexts(context.Background(), SelectUploadContextsOptions{Copies: 1})
			if selection != nil || !errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("selection=%v error=%v", selection, err)
			}
		})
	}
}

func TestServiceSelectUploadContextsRejectsDuplicateProviderAndInconsistentResult(t *testing.T) {
	ctx1 := testProviderContextWithID(t, types.NewBigInt(1), serviceTestIdentity())
	for name, selectFn := range map[string]func(context.Context, SelectUploadContextsOptions) (*UploadContextSelection, error){
		"duplicate provider": func(context.Context, SelectUploadContextsOptions) (*UploadContextSelection, error) {
			return &UploadContextSelection{Contexts: []StorageContext{ctx1, ctx1}, RequestedCopies: 2, Complete: true}, nil
		},
		"wrong requested copies": func(context.Context, SelectUploadContextsOptions) (*UploadContextSelection, error) {
			return &UploadContextSelection{Contexts: []StorageContext{ctx1}, RequestedCopies: 2, Complete: true}, nil
		},
		"partial without typed error": func(context.Context, SelectUploadContextsOptions) (*UploadContextSelection, error) {
			return &UploadContextSelection{Contexts: []StorageContext{ctx1}, RequestedCopies: 2, Complete: false}, nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			svc := newTestService()
			svc.contextSelector = &fakeContextSelector{uploadFn: selectFn}
			selection, err := svc.SelectUploadContexts(context.Background(), SelectUploadContextsOptions{Copies: 2})
			if selection != nil || !errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("selection=%v error=%v", selection, err)
			}
		})
	}
}

func TestServiceSelectorsRejectExcludedProviderResults(t *testing.T) {
	providerID := types.NewBigInt(1)
	storageCtx := testProviderContextWithID(t, providerID, serviceTestIdentity())

	t.Run("provider", func(t *testing.T) {
		svc := newTestService()
		svc.contextSelector = &fakeContextSelector{providerFn: func(context.Context, SelectProviderContextOptions) (*ProviderContext, error) {
			return storageCtx, nil
		}}
		result, err := svc.SelectProviderContext(context.Background(), SelectProviderContextOptions{ExcludeProviderIDs: []types.BigInt{providerID}})
		if result != nil || !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("result=%v error=%v want ErrInvalidArgument", result, err)
		}
	})

	t.Run("upload", func(t *testing.T) {
		svc := newTestService()
		svc.contextSelector = &fakeContextSelector{uploadFn: func(context.Context, SelectUploadContextsOptions) (*UploadContextSelection, error) {
			return &UploadContextSelection{Contexts: []StorageContext{storageCtx}, RequestedCopies: 1, Complete: true}, nil
		}}
		result, err := svc.SelectUploadContexts(context.Background(), SelectUploadContextsOptions{
			Copies:             1,
			ExcludeProviderIDs: []types.BigInt{providerID},
		})
		if result != nil || !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("result=%v error=%v want ErrInvalidArgument", result, err)
		}
	})
}
