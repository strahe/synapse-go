package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/strahe/synapse-go/pdp"
	"github.com/strahe/synapse-go/spregistry"
	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

func TestRestrictedSelectionProbesOnlyForRestrictedUploads(t *testing.T) {
	versions := []string{"1.29.4", "busy", "unknown", "1.29.6", "1.29.5+mainnet"}
	fixture := serviceResolverFixture{
		endorsementsSet:     true,
		endorsedProviderIDs: []types.BigInt{testID(1), testID(2), testID(3), testID(5)},
	}
	for i := range versions {
		id := testID(uint64(i + 1))
		fixture.approvedProviderIDs = append(fixture.approvedProviderIDs, id)
		fixture.activeProviders = append(fixture.activeProviders, testPDPProvider(id, fmt.Sprintf("https://sp-%d.example.com", i+1)))
	}
	resolver := newTestServiceResolver(t, fixture)
	factories := make([]int, len(versions))
	probes := make([]atomic.Int32, len(versions))
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	wantDeadline, _ := ctx.Deadline()
	resolver.newContext = func(provider Provider, opts ContextFactoryOptions) (*ProviderContext, error) {
		n, _ := provider.ID.Uint64()
		idx := n - 1
		factories[idx]++
		client, err := pdp.New(provider.ServiceURL, pdp.WithMaxRetries(0), pdp.WithHTTPClient(&http.Client{
			Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				probes[idx].Add(1)
				if req.Method != http.MethodGet || req.URL.String() != provider.ServiceURL+"/version" {
					t.Errorf("unexpected request %s %s", req.Method, req.URL)
				}
				if deadline, ok := req.Context().Deadline(); !ok || deadline.After(wantDeadline) {
					t.Error("version probe did not inherit the shorter parent deadline")
				}
				w := httptest.NewRecorder()
				if versions[idx] == "busy" {
					w.WriteHeader(http.StatusTooManyRequests)
				} else {
					_, _ = io.WriteString(w, versions[idx])
				}
				return w.Result(), nil
			}),
		}))
		if err != nil {
			return nil, err
		}
		return NewProviderContext(provider, client, nil, WithDataSetMetadata(opts.DataSetMetadata), WithReadMode(opts.ReadMode))
	}

	public, err := resolver.SelectUploadContexts(ctx, SelectUploadContextsOptions{Copies: 1})
	if err != nil || !public.Contexts[0].ProviderID().Equal(testID(1)) {
		t.Fatalf("public selection=%v err=%v", public, err)
	}
	if !slices.Equal(factories, []int{1, 0, 0, 0, 0}) || probes[0].Load() != 0 {
		t.Fatalf("public selection constructed extra contexts or queried /version: %v %d", factories, probes[0].Load())
	}
	clear(factories)
	selection, err := resolver.SelectUploadContexts(ctx, SelectUploadContextsOptions{
		Copies: 2, DataSetMetadata: map[string]string{"read": " Restricted "},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := providerIDs(selection.Contexts); !slices.Equal(got, []string{"5", "4"}) {
		t.Fatalf("providers=%v, want endorsed 5 then 4", got)
	}
	for i := range versions {
		if factories[i] != 1 || probes[i].Load() != 1 {
			t.Fatalf("provider %d factories=%d version probes=%d, want 1 each", i+1, factories[i], probes[i].Load())
		}
	}
	replacement, err := resolver.SelectReplacement(ctx, SelectProviderContextOptions{
		ReadMode: ReadRestricted, ExcludeProviderIDs: []types.BigInt{testID(5)},
	})
	if err != nil || !replacement.ProviderID().Equal(testID(4)) {
		t.Fatalf("replacement=%v err=%v", replacement, err)
	}
	if probes[3].Load() != 2 || probes[4].Load() != 1 {
		t.Fatal("replacement reused an earlier version check or probed an excluded provider")
	}
	_, err = resolver.SelectUploadContexts(ctx, SelectUploadContextsOptions{
		Copies: 1, ReadMode: ReadRestricted, ExcludeProviderIDs: []types.BigInt{testID(5)},
	})
	if !errors.Is(err, ErrNoEndorsedProvider) || !errors.Is(err, pdp.ErrRestrictedUnsupported) {
		t.Fatalf("unsupported endorsed providers: %v", err)
	}
	var httpErr *pdp.HTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("rate limit cause lost: %v", err)
	}

	t.Run("explicit providers", func(t *testing.T) {
		providers := slices.Clone(fixture.activeProviders)
		providers[2].Offering.ServiceURL = "http://sp-3.example.com"
		explicit := newTestServiceResolver(t, serviceResolverFixture{
			activeProviders: providers,
			providerPing: func(context.Context, string) error {
				t.Error("pinged an explicit provider")
				return nil
			},
		})
		explicit.newContext = resolver.newContext
		for i := range probes {
			probes[i].Store(0)
		}
		opts := SelectUploadContextsOptions{
			ProviderIDs: []types.BigInt{testID(4), testID(5)}, DataSetMetadata: map[string]string{"read": "restricted"},
		}
		got, err := explicit.SelectUploadContexts(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		if ids := providerIDs(got.Contexts); !slices.Equal(ids, []string{"4", "5"}) || probes[3].Load() != 1 || probes[4].Load() != 1 {
			t.Fatalf("providers=%v version probes=%d,%d", ids, probes[3].Load(), probes[4].Load())
		}
		for _, id := range []types.BigInt{testID(1), testID(3)} {
			opts.ProviderIDs[1] = id
			got, err := explicit.SelectUploadContexts(ctx, opts)
			if got != nil || !errors.Is(err, pdp.ErrRestrictedUnsupported) {
				t.Fatalf("incompatible secondary %s: selection=%v err=%v", id, got, err)
			}
		}
		if probes[0].Load() != 1 || probes[2].Load() != 0 {
			t.Fatalf("old version probes=%d HTTP probes=%d", probes[0].Load(), probes[2].Load())
		}
	})
}

func TestExplicitSelectionChecksFactoryBeforeVersion(t *testing.T) {
	id := testID(58)
	registered := testPDPProvider(id, "https://sp.example.com/current")
	for _, mismatch := range []string{"payer", "service URL", "provider", "payee", "client host", "client path", "uninitialized client"} {
		t.Run(mismatch, func(t *testing.T) {
			r := newTestServiceResolver(t, serviceResolverFixture{activeProviders: []spregistry.PDPProvider{registered}})
			r.newContext = func(p Provider, opts ContextFactoryOptions) (*ProviderContext, error) {
				payer, endpoint := r.payer, p.ServiceURL
				switch mismatch {
				case "payer":
					payer = common.HexToAddress("0x1234")
				case "service URL":
					p.ServiceURL = "https://old.example.com"
				case "provider":
					p.ServiceProvider = common.HexToAddress("0x1234")
				case "payee":
					p.Payee = common.HexToAddress("0x1234")
				case "client host":
					endpoint = "https://old.example.com/current"
				case "client path":
					endpoint = "https://sp.example.com/old"
				case "uninitialized client":
					return NewProviderContext(p, new(pdp.Client), nil, WithReadMode(opts.ReadMode))
				}
				client, err := pdp.New(endpoint, pdp.WithHTTPClient(&http.Client{
					Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
						t.Errorf("unexpected request to %s", req.URL)
						return nil, errors.New("unexpected probe")
					}),
				}), pdp.WithMaxRetries(0))
				if err != nil {
					return nil, err
				}
				return NewProviderContext(p, client, nil, WithPayer(payer), WithReadMode(opts.ReadMode))
			}
			got, err := r.SelectUploadContexts(t.Context(), SelectUploadContextsOptions{
				ProviderIDs: []types.BigInt{id}, ReadMode: ReadRestricted,
			})
			if got != nil || !errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("selection=%v err=%v", got, err)
			}
		})
	}
}

func TestUploadToContextsRechecksRestrictedProviders(t *testing.T) {
	var probes [2]int
	var sessions int
	var targets []StorageContext
	for i := range probes {
		p := testProvider()
		p.ID = testID(uint64(i + 1))
		p.ServiceURL = fmt.Sprintf("https://sp-%d.example.com", i)
		transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			w := httptest.NewRecorder()
			switch req.URL.Path {
			case "/version":
				probes[i]++
				switch {
				case i == 1 && probes[i] == 2:
					_, _ = io.WriteString(w, "1.29.4")
				case i == 1 && probes[i] > 2:
					w.WriteHeader(http.StatusServiceUnavailable)
				default:
					_, _ = io.WriteString(w, "1.29.5")
				}
			case "/pdp/piece/uploads":
				sessions++
				w.WriteHeader(http.StatusBadRequest)
			default:
				t.Errorf("unexpected endpoint %s", req.URL.Path)
			}
			return w.Result(), nil
		})
		client, err := pdp.New(p.ServiceURL, pdp.WithMaxRetries(0), pdp.WithHTTPClient(&http.Client{Transport: transport}))
		if err != nil {
			t.Fatal(err)
		}
		target, err := NewProviderContext(p, client, mustTestSigner(t), WithReadMode(ReadRestricted),
			WithPayer(testPayer()), WithChainID(serviceTestIdentity().ChainID), WithRecordKeeper(testRecordKeeper()),
			WithFWSSDataSetReader(defaultTermsReader{}))
		if err != nil {
			t.Fatal(err)
		}
		targets = append(targets, target)
	}
	opts := &UploadToContextsOptions{PullAuthorization: func(context.Context, AuthorizationRequest) (string, error) {
		t.Error("unexpected pull")
		return "", ErrAuthorization
	}}
	svc := newTestService()
	for attempt := 1; attempt <= 3; attempt++ {
		input := new(readCountingReader)
		_, err := svc.UploadToContexts(t.Context(), input, targets, opts)
		if err == nil || sessions != 1 || probes != [2]int{attempt, attempt} || input.reads != 0 {
			t.Fatalf("attempt %d: probes=%v sessions=%d reads=%d err=%v", attempt, probes, sessions, input.reads, err)
		}
		if attempt == 2 && !errors.Is(err, pdp.ErrRestrictedUnsupported) {
			t.Fatalf("downgrade: %v", err)
		}
		if e, ok := errors.AsType[*pdp.HTTPError](err); attempt == 3 && (!ok || e.StatusCode != http.StatusServiceUnavailable) {
			t.Fatalf("version unavailable: %v", err)
		}
	}
}

func TestRestrictedReuseChecksSnapshotBeforeVersion(t *testing.T) {
	info := warmstorage.DataSetInfo{DataSetID: testID(7), ProviderID: testID(1), StorageTermsID: new(common.Hash)}
	r := newTestServiceResolver(t, serviceResolverFixture{
		approvedProviderIDs: []types.BigInt{info.ProviderID},
		activeProviders:     []spregistry.PDPProvider{testPDPProvider(info.ProviderID, "https://sp.example.com")},
		detailedDataSets: []*warmstorage.EnhancedDataSetInfo{{
			DataSetInfo: info, IsLive: true, IsManaged: true, Metadata: map[string]string{"read": "restricted"},
		}},
		// The authoritative snapshot has no read key.
		dataSetsByID: map[string]*warmstorage.DataSetInfo{testIDKey(7): &info},
	})
	r.newContext = func(p Provider, opts ContextFactoryOptions) (*ProviderContext, error) {
		return newProviderContext(p, &fakePDPProviderClient{checkRestrictedFn: func(context.Context) error {
			t.Error("queried version for a data set with a conflicting snapshot")
			return nil
		}}, nil, WithReadMode(opts.ReadMode))
	}
	_, err := r.SelectUploadContexts(t.Context(), SelectUploadContextsOptions{Copies: 1, ReadMode: ReadRestricted})
	if !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("snapshot conflict: %v", err)
	}
	r.endorsements = nil
	got, err := r.SelectUploadContexts(t.Context(), SelectUploadContextsOptions{
		ProviderIDs: []types.BigInt{info.ProviderID}, ReadMode: ReadRestricted,
	})
	if got != nil || !isTargetCheckError(err) || !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("explicit snapshot conflict: selection=%v err=%v", got, err)
	}
}

func TestExplicitCopiesCheckAllTargetsBeforeStore(t *testing.T) {
	primary := &fakeUploadContext{
		id: testID(2), endpoint: "https://primary.example.com", dataSetMetadata: map[string]string{"read": "restricted"},
		storeFn: func(context.Context, io.Reader, *StoreOptions) (*StoreResult, error) {
			t.Fatal("started primary upload with an incompatible secondary")
			return nil, nil
		},
	}
	opts := &UploadToContextsOptions{PullAuthorization: func(context.Context, AuthorizationRequest) (string, error) {
		t.Error("unexpected authorization")
		return "", ErrAuthorization
	}}
	for _, tc := range []struct {
		mode ReadMode
		want error
	}{
		{ReadPublic, ErrInvalidArgument},
		{ReadRestricted, pdp.ErrRestrictedUnsupported},
	} {
		t.Run(string(tc.mode), func(t *testing.T) {
			secondary := mustWritableProviderContext(t, &fakePDPProviderClient{
				checkRestrictedFn: func(context.Context) error { return pdp.ErrRestrictedUnsupported },
			}, WithReadMode(tc.mode), WithFWSSDataSetReader(defaultTermsReader{}))
			input := new(readCountingReader)
			_, err := newTestService().UploadToContexts(t.Context(), input, []StorageContext{primary, secondary}, opts)
			if !errors.Is(err, tc.want) || input.reads != 0 {
				t.Fatalf("upload error=%v reads=%d", err, input.reads)
			}
		})
	}
}

func TestAutomaticUploadKeepsVersionCheckPrivate(t *testing.T) {
	provider := testProvider()
	resolver := newTestServiceResolver(t, serviceResolverFixture{
		approvedProviderIDs: []types.BigInt{provider.ID},
		activeProviders:     []spregistry.PDPProvider{testPDPProvider(provider.ID, provider.ServiceURL)},
	})
	var probes, sessions int
	client := transferClient(t, func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/version":
			probes++
			if probes == 1 {
				_, _ = io.WriteString(w, "1.29.5")
				return
			}
			_, _ = io.WriteString(w, "1.29.4")
		case "/pdp/piece/uploads":
			sessions++
			w.WriteHeader(http.StatusBadRequest)
		default:
			t.Errorf("unexpected path %s", req.URL.Path)
		}
	})
	target := mustWritableProviderContext(t, client, WithReadMode(ReadRestricted), WithFWSSDataSetReader(defaultTermsReader{}))
	resolver.newContext = func(Provider, ContextFactoryOptions) (*ProviderContext, error) { return target, nil }
	service := mustNewService(t, Options{Resolver: resolver})
	opts := &UploadOptions{Copies: 1, ReadMode: ReadRestricted, AllowUnendorsedPrimary: true}
	input := new(readCountingReader)
	if _, err := service.Upload(t.Context(), input, opts); err == nil || probes != 1 || sessions != 1 {
		t.Fatalf("automatic upload: probes=%d sessions=%d err=%v", probes, sessions, err)
	}
	if _, err := target.Store(t.Context(), input, nil); !errors.Is(err, pdp.ErrRestrictedUnsupported) || probes != 2 || sessions != 1 || input.reads != 0 {
		t.Fatalf("independent store: probes=%d sessions=%d reads=%d err=%v", probes, sessions, input.reads, err)
	}
}
