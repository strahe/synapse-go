package storage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/ipfs/go-cid"

	"github.com/strahe/synapse-go/pdp"
	"github.com/strahe/synapse-go/piece"
	"github.com/strahe/synapse-go/spregistry"
	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

type restrictedSnapshot struct{ defaultTermsReader }

func (r restrictedSnapshot) GetDataSetWithMetadata(ctx context.Context, id types.BigInt) (*warmstorage.DataSetInfo, map[string]string, error) {
	info, md, err := r.defaultTermsReader.GetDataSetWithMetadata(ctx, id)
	md["read"] = "restricted"
	return info, md, err
}

func TestAuthorizedDownloadSources(t *testing.T) {
	const base = "https://sp.example.com/prefix"
	const grant = "FOC-Grant example"
	data := []byte("encrypted data")
	info, err := piece.CalculateFromBytes(data)
	if err != nil {
		t.Fatal(err)
	}
	pc := info.CIDv2
	url := base + "/download/" + pc.String()
	var requests int
	httpClient := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		if req.URL.String() != url || req.Method != http.MethodGet {
			t.Fatal("unexpected download target")
		}
		switch req.Header.Get("Authorization") {
		case "":
			return &http.Response{StatusCode: http.StatusUnauthorized, Body: http.NoBody}, nil
		case "FOC-Grant wrong-scope":
			return &http.Response{StatusCode: http.StatusForbidden, Body: http.NoBody}, nil
		case grant:
		default:
			t.Fatal("unexpected authorization")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(data)), ContentLength: int64(len(data))}, nil
	})}
	client, err := pdp.New(base, pdp.WithHTTPClient(httpClient))
	if err != nil {
		t.Fatal(err)
	}
	retriever := fakeCDNRetriever{downloadPieceFn: func(context.Context, cid.Cid) (io.ReadCloser, error) {
		t.Fatal("restricted download attempted CDN")
		return nil, nil
	}}
	ref := testDataSetRef(testID(42), testID(7))
	id := ref.DataSetID()
	metadata := map[string]string{"read": " Restricted "}
	fixture := serviceResolverFixture{
		dataSetsByID:    map[string]*warmstorage.DataSetInfo{testIDKey(42): {DataSetID: id, ClientDataSetID: ref.ClientDataSetID(), ProviderID: ref.ProviderID(), Payer: testPayer()}},
		dataSetMetadata: map[string]map[string]string{testIDKey(42): metadata},
		activeProviders: []spregistry.PDPProvider{testPDPProvider(ref.ProviderID(), base)},
	}
	resolver, err := NewServiceResolver(ServiceResolverOptions{
		Payer: testPayer(), SPRegistry: &fakePDPProviderSource{fixture: fixture}, WarmStorage: &fakeDataSetCatalog{fixture: fixture}, CDNRetriever: retriever,
		NewContext: func(provider Provider, opts ContextFactoryOptions) (*ProviderContext, error) {
			return NewProviderContext(provider, client, nil, WithPayer(testPayer()), WithDataSetMetadata(opts.DataSetMetadata), WithCDNRetriever(retriever))
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	svc := mustNewService(t, Options{DataSetDownloader: resolver, HTTPClient: httpClient})
	sp := testProvider()
	sp.ServiceURL = base
	provider, err := NewProviderContext(sp, client, nil, WithReadMode(ReadRestricted))
	if err != nil {
		t.Fatal(err)
	}
	bound, err := NewDataSetContext(sp, client, nil, ref, WithFWSSDataSetReader(restrictedSnapshot{defaultTermsReader{ref: ref}}))
	if err != nil {
		t.Fatal(err)
	}
	opened, err := resolver.ResolveDataSetContext(t.Context(), id, NewDataSetContextOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if opened.PieceURL(pc) != url || provider.PieceURL(pc) != url || bound.PieceURL(pc) != "" {
		t.Fatal("unexpected online or offline retrieval URL")
	}
	t.Run("restricted factory", func(t *testing.T) {
		r := *resolver
		r.newContext = func(Provider, ContextFactoryOptions) (*ProviderContext, error) { return provider, nil }
		target, err := r.ResolveDataSetContext(t.Context(), id, NewDataSetContextOptions{})
		if err != nil {
			t.Error(err)
		} else if target.DataSetMetadata()["read"] != metadata["read"] {
			t.Error("opened context lost the on-chain metadata")
		}
		if _, err := r.ResolveDataSetContext(t.Context(), id, NewDataSetContextOptions{WithCDN: new(true)}); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("explicit CDN: %v, want ErrInvalidArgument", err)
		}
		authorize := func(context.Context, AuthorizationRequest) (string, error) { return grant, nil }
		body, err := r.DownloadDataSetWithAuthorization(t.Context(), id, pc, authorize)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(body)
		_ = body.Close()
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("body=%q, err=%v", got, err)
		}
		if provider.DataSetMetadata()["read"] != string(ReadRestricted) {
			t.Fatal("binding changed the shared provider")
		}
	})
	for name, opts := range map[string]DownloadOptions{
		"owned data set": {DataSetID: &id},
		"bound data set": {Context: bound},
		"provider":       {Context: provider},
		"URL":            {URL: url},
	} {
		t.Run(name, func(t *testing.T) {
			requests = 0
			var calls int
			opts.AuthorizationRequired = true
			opts = restoreDownloadOptions(t, opts)
			authorize := func(_ context.Context, req AuthorizationRequest) (string, error) {
				calls++
				if req.Operation != AuthorizeDownload || req.Endpoint != url || len(req.Pieces) != 1 || req.Pieces[0].PieceCID != pc || req.Pieces[0].SourceURL != url {
					t.Fatalf("unexpected authorization request: %+v", req)
				}
				return grant, nil
			}
			body, err := svc.DownloadWithAuthorization(t.Context(), pc, &opts, authorize)
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(body)
			_ = body.Close()
			if err != nil || !bytes.Equal(got, data) || requests != 1 || calls != 1 {
				t.Fatalf("body=%q, err=%v, requests=%d calls=%d", got, err, requests, calls)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if body, err := svc.DownloadWithAuthorization(ctx, pc, &opts, authorize); body != nil || !errors.Is(err, context.Canceled) || calls != 1 || requests != 1 {
				t.Fatalf("canceled download: body=%v, err=%v, requests=%d calls=%d", body, err, requests, calls)
			}
			denied := errors.New("private refusal detail")
			authorize = func(context.Context, AuthorizationRequest) (string, error) { return "", denied }
			body, err = svc.DownloadWithAuthorization(t.Context(), pc, &opts, authorize)
			if body != nil || !errors.Is(err, denied) || !errors.Is(err, ErrAuthorization) || requests != 1 {
				t.Fatalf("denied download: body=%v, err=%v, requests=%d", body, err, requests)
			}
			if strings.Contains(err.Error(), denied.Error()) {
				t.Fatal("authorization callback error disclosed")
			}
			authorize = func(context.Context, AuthorizationRequest) (string, error) { return "FOC-Grant wrong-scope", nil }
			body, err = svc.DownloadWithAuthorization(t.Context(), pc, &opts, authorize)
			httpErr, ok := errors.AsType[*pdp.HTTPError](err)
			if body != nil || !ok || httpErr.StatusCode != http.StatusForbidden || errors.Is(err, ErrAuthorization) || requests != 2 {
				t.Fatalf("wrong grant scope: body=%v, err=%v, requests=%d", body, err, requests)
			}
			opts.AuthorizationRequired = false
			body, err = svc.Download(t.Context(), pc, &opts)
			if opts.URL != "" {
				// Direct URL downloads do not consult the chain or reuse a previous header.
				downloadErr, ok := errors.AsType[*DownloadError](err)
				if body != nil || !ok || downloadErr.StatusCode != http.StatusUnauthorized || errors.Is(err, ErrAuthorization) || requests != 3 {
					t.Fatalf("uncredentialed URL: body=%v, err=%v, requests=%d", body, err, requests)
				}
			} else if body != nil || !errors.Is(err, ErrAuthorization) || requests != 2 {
				t.Fatalf("missing authorization: body=%v, err=%v, requests=%d", body, err, requests)
			}
		})
	}
}

func TestAuthorizedDownloadRejectsUnsupportedTargets(t *testing.T) {
	type legacy struct {
		DownloadContext
		DataSetDownloader
	}
	client := &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("request should not be sent")
		return nil, nil
	})}
	svc := mustNewService(t, Options{DataSetDownloader: legacy{}, HTTPClient: client})
	public := mustProviderContext(t, &fakePDPProviderClient{}, WithCDN(true))
	info := mustPieceInfo(t)
	pc := info.CIDv2
	id := testID(17)
	for name, opts := range map[string]DownloadOptions{
		"context without authorization support":  {Context: legacy{}},
		"data set without authorization support": {DataSetID: &id},
		"public context":                         {Context: public},
		"public URL":                             {URL: "https://sp.example.com/public/" + pc.String()},
		"insecure URL":                           {URL: "http://sp.example.com/download/" + pc.String()},
		"other CID":                              {URL: "https://sp.example.com/download/" + info.CIDv1.String()},
	} {
		t.Run(name, func(t *testing.T) {
			opts.AuthorizationRequired = true
			authorize := func(context.Context, AuthorizationRequest) (string, error) {
				t.Fatal("unauthorized destination reached callback")
				return "", nil
			}
			if body, err := svc.DownloadWithAuthorization(t.Context(), pc, &opts, authorize); body != nil || !errors.Is(err, ErrAuthorization) {
				t.Fatalf("body=%v error=%v, want ErrAuthorization", body, err)
			}
		})
	}
	opts := &DownloadOptions{
		URL:                   "https://sp.example.com/download/" + info.CIDv1.String(),
		AuthorizationRequired: true,
	}
	authorize := func(context.Context, AuthorizationRequest) (string, error) {
		t.Fatal("authorized a legacy piece")
		return "", nil
	}
	if body, err := svc.DownloadWithAuthorization(t.Context(), info.CIDv1, opts, authorize); body != nil || !errors.Is(err, ErrInvalidDownloadOptions) {
		t.Fatalf("legacy piece: body=%v error=%v, want ErrInvalidDownloadOptions", body, err)
	}
}

func TestAuthorizedURLValidatesStream(t *testing.T) {
	data := bytes.Repeat([]byte("x"), 255)
	info, err := piece.CalculateFromBytes(data)
	if err != nil {
		t.Fatal(err)
	}
	opts := &DownloadOptions{
		URL:                   "https://sp.example.com/download/" + info.CIDv2.String(),
		AuthorizationRequired: true,
	}
	authorize := func(context.Context, AuthorizationRequest) (string, error) { return "FOC-Grant example", nil }
	for _, tc := range []struct {
		name          string
		payload       []byte
		length, limit int64
	}{
		{"declared too long", data, 256, 0},
		{"configured cap", data, 255, 254},
		{"streamed too long", append(bytes.Clone(data), 0), -1, 0},
		{"truncated", data[:254], -1, 0},
		{"wrong content", bytes.Repeat([]byte("y"), 255), 255, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := &trackingReadCloser{Reader: bytes.NewReader(tc.payload)}
			client := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Body: source, ContentLength: tc.length}, nil
			})}
			svc := mustNewService(t, Options{HTTPClient: client, DownloadMaxBytes: tc.limit})
			body, err := svc.DownloadWithAuthorization(t.Context(), info.CIDv2, opts, authorize)
			if tc.length > int64(len(data)) || tc.limit > 0 {
				if body != nil || !errors.Is(err, ErrMaxBytesExceeded) || !source.closed {
					t.Fatalf("body=%v error=%v closed=%t", body, err, source.closed)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(body)
			_ = body.Close()
			if len(tc.payload) > len(data) {
				if !errors.Is(err, ErrMaxBytesExceeded) || len(got) != len(data) {
					t.Fatalf("got %d bytes error=%v", len(got), err)
				}
			} else if _, ok := errors.AsType[*CIDMismatchError](err); !ok {
				t.Fatalf("got error=%v, want CIDMismatchError", err)
			}
		})
	}
}
