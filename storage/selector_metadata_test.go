package storage

import (
	"context"
	"errors"
	"maps"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/strahe/synapse-go/internal/idconv"
	"github.com/strahe/synapse-go/spregistry"
	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

type trackingDataSetCatalog struct {
	*fakeDataSetCatalog
	mu              sync.Mutex
	errByID         map[string]error
	calls           []types.BigInt
	metadataContext context.Context
}

func (t *trackingDataSetCatalog) GetAllDataSetMetadata(ctx context.Context, dataSetID types.BigInt) (map[string]string, error) {
	t.mu.Lock()
	t.calls = append(t.calls, dataSetID)
	t.metadataContext = ctx
	err := t.errByID[idconv.Key(dataSetID)]
	t.mu.Unlock()

	if err != nil {
		return nil, err
	}
	return t.fakeDataSetCatalog.GetAllDataSetMetadata(ctx, dataSetID)
}

func (t *trackingDataSetCatalog) metadataCalls() []types.BigInt {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]types.BigInt, len(t.calls))
	copy(out, t.calls)
	return out
}

func (t *trackingDataSetCatalog) capturedMetadataContext() context.Context {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.metadataContext
}

func newTrackingMetadataResolver(t *testing.T, fixture serviceResolverFixture, catalog *trackingDataSetCatalog) *ServiceResolver {
	t.Helper()
	resolver, err := NewServiceResolver(ServiceResolverOptions{
		Payer:            testPayer(),
		SPRegistry:       &fakePDPProviderSource{fixture: fixture},
		Endorsements:     &fakeEndorsedProviderSource{fixture: fixture},
		WarmStorage:      catalog,
		DataSetValidator: allowAllDataSetValidator{},
		ProviderPing:     healthyProviderPing,
		NewContext:       newResolvedTestContext,
	})
	if err != nil {
		t.Fatalf("NewServiceResolver: %v", err)
	}
	return resolver
}

func TestServiceResolverSelectUploadContexts_ExactMetadata(t *testing.T) {
	for _, tt := range []struct {
		name               string
		includeMatchingSet bool
		mode               ReadMode
	}{
		{name: "reuses exact match over active mismatched set", includeMatchingSet: true},
		{name: "explicit public reuses an unmarked set", includeMatchingSet: true, mode: ReadPublic},
		{name: "returns unbound context without an exact match"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			providerID := testID(1)
			dataSets := []*warmstorage.EnhancedDataSetInfo{{
				DataSetInfo: warmstorage.DataSetInfo{
					StorageTermsID:  new(common.Hash),
					DataSetID:       testID(11),
					ClientDataSetID: testID(101),
					ProviderID:      providerID,
					Payer:           testPayer(),
				},
				IsLive:          true,
				IsManaged:       true,
				HasActivePieces: true,
				Metadata:        map[string]string{"emptyFlag": ""},
			}}
			if tt.includeMatchingSet {
				dataSets = append(dataSets, &warmstorage.EnhancedDataSetInfo{
					DataSetInfo: warmstorage.DataSetInfo{
						StorageTermsID:  new(common.Hash),
						DataSetID:       testID(12),
						ClientDataSetID: testID(102),
						ProviderID:      providerID,
						Payer:           testPayer(),
					},
					IsLive:    true,
					IsManaged: true,
					Metadata:  map[string]string{"withCDN": ""},
				})
			}
			resolver := newTestServiceResolver(t, serviceResolverFixture{
				approvedProviderIDs: []types.BigInt{providerID},
				endorsedProviderIDs: []types.BigInt{providerID},
				endorsementsSet:     true,
				activeProviders:     []spregistry.PDPProvider{testPDPProvider(providerID, "https://sp1.example.com")},
				detailedDataSets:    dataSets,
				providerPing:        healthyProviderPing,
			})

			withCDN := true
			selection, err := resolver.SelectUploadContexts(t.Context(), SelectUploadContextsOptions{
				Copies:   1,
				ReadMode: tt.mode,
				WithCDN:  &withCDN,
			})
			if err != nil {
				t.Fatalf("SelectUploadContexts: %v", err)
			}
			if selection == nil || len(selection.Contexts) != 1 {
				t.Fatalf("selection=%+v want one context", selection)
			}
			selected := selection.Contexts[0]
			if !selected.ProviderID().Equal(providerID) {
				t.Fatalf("provider=%s want %s", selected.ProviderID(), providerID)
			}
			ref, bound := selected.DataSetRef()
			if tt.includeMatchingSet {
				if !bound || !ref.DataSetID().Equal(testID(12)) || !ref.ClientDataSetID().Equal(testID(102)) {
					t.Fatalf("dataset=%s clientDataSetID=%s bound=%v want dataset=12 clientDataSetID=102", ref.DataSetID(), ref.ClientDataSetID(), bound)
				}
			} else {
				if bound {
					t.Fatalf("dataset=%s want an unbound context", ref.DataSetID())
				}
				if _, ok := selected.(*ProviderContext); !ok {
					t.Fatalf("context type=%T want *ProviderContext", selected)
				}
			}
			if metadata := selected.DataSetMetadata(); !maps.Equal(metadata, map[string]string{"withCDN": ""}) {
				t.Fatalf("metadata=%v want exactly withCDN with an empty value", metadata)
			}
		})
	}
}

func TestExistingDataSetCDNPreference(t *testing.T) {
	for _, tc := range []struct {
		name             string
		restricted       bool
		preference       *bool
		wantCDN, wantErr bool
	}{
		{"restricted inherits", true, nil, false, false},
		{"restricted disabled", true, new(false), false, false},
		{"restricted enabled", true, new(true), false, true},
		{"public inherits", false, nil, true, false},
		{"public disabled", false, new(false), false, false},
		{"public enabled", false, new(true), true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			metadata := map[string]string{"withCDN": ""}
			if tc.restricted {
				metadata = map[string]string{"read": "restricted"}
			}
			info := activePrepareDataSetInfo(testID(11))
			resolver := newTestServiceResolver(t, serviceResolverFixture{
				activeProviders: []spregistry.PDPProvider{testPDPProvider(info.ProviderID, "https://sp.example.com")},
				dataSetsByID:    map[string]*warmstorage.DataSetInfo{testIDKey(11): info},
				dataSetMetadata: map[string]map[string]string{testIDKey(11): metadata},
			})
			reader := &fakeFWSSDataSetReader{snapshotFn: func(context.Context, types.BigInt) (*warmstorage.DataSetInfo, map[string]string, error) {
				return info, metadata, nil
			}}
			resolver.newContext = func(p Provider, opts ContextFactoryOptions) (*ProviderContext, error) {
				return newTestContextForSelection(t, p, opts, &fakePDPProviderClient{},
					WithPayer(testPayer()), WithRecordKeeper(testRecordKeeper()), WithChainID(serviceTestIdentity().ChainID),
					WithFWSSDataSetReader(reader))
			}
			svc := newTestService()
			svc.defaultWithCDN = true
			svc.contextResolver = resolver
			check := func(target *DataSetContext, err error) {
				t.Helper()
				if tc.wantErr {
					if !errors.Is(err, ErrInvalidArgument) || target != nil {
						t.Fatalf("target=%v err=%v", target, err)
					}
					return
				}
				if err != nil || target.CDNEnabled() != tc.wantCDN || !maps.Equal(target.DataSetMetadata(), metadata) {
					t.Fatalf("target=%v err=%v, want CDN=%t and original metadata", target, err, tc.wantCDN)
				}
			}
			check(svc.NewDataSetContext(t.Context(), info.DataSetID, NewDataSetContextOptions{WithCDN: tc.preference}))
			provider, err := svc.NewProviderContext(t.Context(), info.ProviderID, NewProviderContextOptions{WithCDN: tc.preference})
			if err != nil {
				t.Fatal(err)
			}
			bound, err := provider.ForDataSet(testDataSetRef(info.DataSetID, info.ClientDataSetID))
			if err != nil {
				t.Fatal(err)
			}
			check(bound.resolveReadMode(t.Context()))
			if provider.CDNEnabled() != resolveBoolDefault(tc.preference, true) {
				t.Fatal("binding changed the parent provider")
			}
		})
	}
}

func TestServiceResolverOpensWithChainMetadata(t *testing.T) {
	for _, tt := range []struct {
		name     string
		metadata map[string]string
		withCDN  bool
		wantErr  bool
	}{
		{"restricted", map[string]string{"read": " Restricted "}, false, false},
		{"public CDN disabled for reading", map[string]string{"withCDN": ""}, false, false},
		{"restricted with CDN requested", map[string]string{"read": "restricted"}, true, true},
		{"restricted with CDN marker", map[string]string{"read": "restricted", "withCDN": ""}, false, true},
		{"non-ASCII restricted", map[string]string{"read": "RESTR\u0130CTED"}, false, true},
		{"unknown mode", map[string]string{"read": "other"}, false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resolver := newTestServiceResolver(t, serviceResolverFixture{
				activeProviders: []spregistry.PDPProvider{testPDPProvider(testID(1), "https://sp.example.com")},
				dataSetsByID: map[string]*warmstorage.DataSetInfo{
					testIDKey(11): {DataSetID: testID(11), ProviderID: testID(1), Payer: testPayer()},
				},
				dataSetMetadata: map[string]map[string]string{testIDKey(11): tt.metadata},
			})
			got, err := resolver.ResolveDataSetContext(t.Context(), testID(11), NewDataSetContextOptions{WithCDN: &tt.withCDN})
			if tt.wantErr {
				if !errors.Is(err, ErrInvalidArgument) || got != nil {
					t.Fatalf("target=%v error=%v, want invalid argument", got, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.core.binding == nil || got.CDNEnabled() || !maps.Equal(got.DataSetMetadata(), tt.metadata) {
				t.Fatalf("confirmed=%v CDN=%v metadata=%v", got.core.binding != nil, got.CDNEnabled(), got.DataSetMetadata())
			}
		})
	}
}

func TestServiceResolverRequiresCombinedSnapshot(t *testing.T) {
	resolver := newTestServiceResolver(t, serviceResolverFixture{
		activeProviders: []spregistry.PDPProvider{testPDPProvider(testID(1), "https://sp.example.com")},
		dataSetsByID: map[string]*warmstorage.DataSetInfo{
			testIDKey(11): {DataSetID: testID(11), ProviderID: testID(1), Payer: testPayer()},
		},
	})
	resolver.warmStorage = struct{ DataSetCatalog }{resolver.warmStorage}
	got, err := resolver.ResolveDataSetContext(t.Context(), testID(11), NewDataSetContextOptions{})
	if !errors.Is(err, ErrUninitialized) || got != nil {
		t.Fatalf("opened data set without snapshot: %v, %v", got, err)
	}
}

func TestServiceResolverRejectsStaleDiscovery(t *testing.T) {
	info := warmstorage.DataSetInfo{
		Payer: testPayer(), DataSetID: testID(11), ProviderID: testID(1),
		ClientDataSetID: testID(101), StorageTermsID: new(common.Hash),
	}
	for _, change := range []string{"metadata", "payer", "provider", "client ID", "record ID", "terminated"} {
		t.Run(change, func(t *testing.T) {
			current := info
			metadata := map[string]string{}
			switch change {
			case "metadata":
				metadata["read"] = "restricted"
			case "payer":
				current.Payer = common.HexToAddress("0x9999")
			case "provider":
				current.ProviderID = testID(2)
			case "client ID":
				current.ClientDataSetID = testID(102)
			case "record ID":
				current.DataSetID = testID(12)
			case "terminated":
				current.PDPEndEpoch = 23
			}
			resolver := newTestServiceResolver(t, serviceResolverFixture{
				approvedProviderIDs: []types.BigInt{info.ProviderID},
				activeProviders:     []spregistry.PDPProvider{testPDPProvider(info.ProviderID, "https://sp.example.com")},
				detailedDataSets: []*warmstorage.EnhancedDataSetInfo{{
					DataSetInfo: info, IsLive: true, IsManaged: true,
				}},
				dataSetsByID:    map[string]*warmstorage.DataSetInfo{testIDKey(11): &current},
				dataSetMetadata: map[string]map[string]string{testIDKey(11): metadata},
			})
			for _, opts := range []SelectUploadContextsOptions{
				{Copies: 1},
				{ProviderIDs: []types.BigInt{info.ProviderID}},
			} {
				selection, err := resolver.SelectUploadContexts(t.Context(), opts)
				if err == nil || selection != nil {
					t.Fatalf("accepted stale target with %+v: %v", opts, selection)
				}
			}
		})
	}
}

func TestServiceResolver_MetadataFetchStopsAtFirstWritableMatch(t *testing.T) {
	providerID := testID(1)
	fixture := serviceResolverFixture{
		approvedProviderIDs: []types.BigInt{providerID},
		activeProviders:     []spregistry.PDPProvider{testPDPProvider(providerID, "https://sp1.example.com")},
		clientDataSets: []*warmstorage.DataSetInfo{
			{StorageTermsID: new(common.Hash), DataSetID: testID(1), ProviderID: providerID, ClientDataSetID: testID(1)},
			{StorageTermsID: new(common.Hash), DataSetID: testID(2), ProviderID: providerID, ClientDataSetID: testID(2)},
		},
		dataSetMetadata: map[string]map[string]string{
			testIDKey(1): {"source": "app"},
			testIDKey(2): {"source": "app"},
		},
		providersByID: map[string]*spregistry.PDPProvider{
			testIDKey(1): ptrPDPProvider(testPDPProvider(providerID, "https://sp1.example.com")),
		},
	}
	catalog := &trackingDataSetCatalog{
		fakeDataSetCatalog: &fakeDataSetCatalog{fixture: fixture},
		errByID: map[string]error{
			testIDKey(2): errors.New("later metadata must not be fetched"),
		},
	}
	resolver := newTrackingMetadataResolver(t, fixture, catalog)

	contexts, err := resolver.ResolveUploadContexts(context.Background(), SelectUploadContextsOptions{
		Copies:          1,
		DataSetMetadata: map[string]string{"source": "app"},
	})
	if err != nil {
		t.Fatalf("ResolveUploadContexts: %v", err)
	}
	got := contextsToFake(t, contexts)
	if len(got) != 1 || dataSetIDOf(got[0]) == nil || !dataSetIDOf(got[0]).Equal(testID(1)) {
		t.Fatalf("context=%+v want dataSetID 1", got)
	}
	calls := catalog.metadataCalls()
	if len(calls) != 1 || !calls[0].Equal(testID(1)) {
		t.Fatalf("metadata calls=%v want only dataSetID 1", calls)
	}
}

func TestServiceResolver_MetadataFetchUsesCallerContextBudget(t *testing.T) {
	providerID := testID(1)
	fixture := serviceResolverFixture{
		approvedProviderIDs: []types.BigInt{providerID},
		activeProviders:     []spregistry.PDPProvider{testPDPProvider(providerID, "https://sp1.example.com")},
		clientDataSets: []*warmstorage.DataSetInfo{
			{StorageTermsID: new(common.Hash), DataSetID: testID(1), ProviderID: providerID, ClientDataSetID: testID(1)},
		},
		dataSetMetadata: map[string]map[string]string{
			testIDKey(1): {"source": "app"},
		},
		providersByID: map[string]*spregistry.PDPProvider{
			testIDKey(1): ptrPDPProvider(testPDPProvider(providerID, "https://sp1.example.com")),
		},
	}
	catalog := &trackingDataSetCatalog{
		fakeDataSetCatalog: &fakeDataSetCatalog{fixture: fixture},
	}
	resolver := newTrackingMetadataResolver(t, fixture, catalog)

	deadline := time.Now().Add(time.Minute)
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	contexts, err := resolver.ResolveUploadContexts(ctx, SelectUploadContextsOptions{
		Copies:          1,
		DataSetMetadata: map[string]string{"source": "app"},
	})
	if err != nil {
		t.Fatalf("ResolveUploadContexts: %v", err)
	}
	got := contextsToFake(t, contexts)
	if len(got) != 1 || dataSetIDOf(got[0]) == nil || !dataSetIDOf(got[0]).Equal(testID(1)) {
		t.Fatalf("context=%+v want dataSetID 1", got)
	}
	metadataCtx := catalog.capturedMetadataContext()
	gotDeadline, ok := metadataCtx.Deadline()
	if !ok {
		t.Fatal("metadata context has no deadline")
	}
	if !gotDeadline.Equal(deadline) {
		t.Fatalf("metadata deadline=%s want %s", gotDeadline, deadline)
	}
}

func TestServiceResolver_MetadataFetchErrorRejectsReuse(t *testing.T) {
	providerID := testID(1)
	want := errors.New("metadata unavailable")
	fixture := serviceResolverFixture{
		approvedProviderIDs: []types.BigInt{providerID},
		activeProviders:     []spregistry.PDPProvider{testPDPProvider(providerID, "https://sp1.example.com")},
		clientDataSets: []*warmstorage.DataSetInfo{
			{StorageTermsID: new(common.Hash), DataSetID: testID(1), ProviderID: providerID, ClientDataSetID: testID(1)},
			{StorageTermsID: new(common.Hash), DataSetID: testID(2), ProviderID: providerID, ClientDataSetID: testID(2)},
		},
		dataSetMetadata: map[string]map[string]string{
			testIDKey(2): {"source": "app", "env": "prod"},
		},
		providersByID: map[string]*spregistry.PDPProvider{
			testIDKey(1): ptrPDPProvider(testPDPProvider(providerID, "https://sp1.example.com")),
		},
	}
	catalog := &trackingDataSetCatalog{
		fakeDataSetCatalog: &fakeDataSetCatalog{fixture: fixture},
		errByID: map[string]error{
			testIDKey(1): want,
		},
	}
	resolver := newTrackingMetadataResolver(t, fixture, catalog)

	_, err := resolver.ResolveUploadContexts(context.Background(), SelectUploadContextsOptions{
		Copies:          1,
		DataSetMetadata: map[string]string{"source": "app", "env": "prod"},
	})
	if !errors.Is(err, want) {
		t.Fatalf("ResolveUploadContexts err=%v want %v", err, want)
	}
}

func TestResolverKeepsInheritedCDNOnSharedContext(t *testing.T) {
	ref := testDataSetRef(testID(42), testID(7))
	src := mustWritableProviderContext(t, &fakePDPProviderClient{}, WithCDN(true),
		WithFWSSDataSetReader(restrictedSnapshot{defaultTermsReader{ref: ref}}))
	svc := newTestService()
	svc.defaultWithCDN = true
	svc.contextResolver = &fakeContextResolver{providerFn: func(context.Context, types.BigInt, NewProviderContextOptions) (*ProviderContext, error) {
		return src, nil
	}}
	cached, err := svc.NewProviderContext(t.Context(), ref.ProviderID(), NewProviderContextOptions{})
	if err != nil {
		t.Fatal(err)
	}
	r := newTestServiceResolver(t, serviceResolverFixture{activeProviders: []spregistry.PDPProvider{testPDPProvider(ref.ProviderID(), src.ServiceURL())}})
	r.newContext = func(Provider, ContextFactoryOptions) (*ProviderContext, error) { return cached, nil }
	for _, cdn := range []*bool{nil, new(true), nil} {
		provider, err := r.ResolveProviderContext(t.Context(), ref.ProviderID(), NewProviderContextOptions{WithCDN: cdn})
		if err != nil {
			t.Fatal(err)
		}
		bound, err := provider.ForDataSet(ref)
		if err != nil {
			t.Fatal(err)
		}
		target, err := bound.resolveReadMode(t.Context())
		if cdn == nil {
			if err != nil || target.CDNEnabled() {
				t.Fatalf("inherited CDN: target=%v error=%v", target, err)
			}
		} else if !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("explicit CDN: %v", err)
		}
	}
}
