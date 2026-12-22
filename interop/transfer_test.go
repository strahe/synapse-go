package interop_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ipfs/go-cid"

	"github.com/strahe/go-keysmith"
	"github.com/strahe/synapse-go/chain"
	"github.com/strahe/synapse-go/pdp"
	"github.com/strahe/synapse-go/spregistry"
	"github.com/strahe/synapse-go/storage"
	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

// The registry and chain are local. Both providers serve the PDP protocol over TLS.
type registry struct {
	storage.PDPProviderSource
	storage.DataSetCatalog
	storage.FWSSDataSetReader
	owner     common.Address
	providers map[string]*spregistry.PDPProvider
	metadata  map[string]string
}

func (r *registry) GetPDPProvider(_ context.Context, id types.BigInt) (*spregistry.PDPProvider, error) {
	p, ok := r.providers[id.String()]
	if !ok {
		return nil, errors.New("unexpected provider")
	}
	return p, nil
}

func (r *registry) GetDataSet(ctx context.Context, id types.BigInt) (*warmstorage.DataSetInfo, error) {
	info, _, err := r.GetDataSetWithMetadata(ctx, id)
	return info, err
}

func (r *registry) GetDataSetWithMetadata(_ context.Context, id types.BigInt) (*warmstorage.DataSetInfo, map[string]string, error) {
	return &warmstorage.DataSetInfo{
		DataSetID: id, ProviderID: id, Payer: r.owner,
		ClientDataSetID: types.NewBigInt(1), StorageTermsID: new(common.Hash),
	}, r.metadata, nil
}

type provider struct {
	*httptest.Server
	files  sync.Map
	public sync.Map
	probes atomic.Int32
}

func (p *provider) downloadURL(pc cid.Cid) string {
	if _, ok := p.public.Load(pc.String()); ok {
		return p.URL + "/public/" + pc.String()
	}
	return p.URL + "/download/" + pc.String()
}

func newProvider(t *testing.T, f *fixture, id uint64, primary *provider) *provider {
	t.Helper()
	mux := http.NewServeMux()
	p := &provider{Server: httptest.NewTLSServer(mux)}
	t.Cleanup(p.Close)
	mux.HandleFunc("GET /version", func(w http.ResponseWriter, _ *http.Request) {
		p.probes.Add(1)
		_, _ = fmt.Fprint(w, "1.29.5+calibnet+git_test")
	})
	mux.HandleFunc("GET /public/{cid}", func(w http.ResponseWriter, r *http.Request) {
		value, ok := p.public.Load(r.PathValue("cid"))
		if !ok || r.Header.Values("Authorization") != nil {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = w.Write(value.(object).piece)
	})
	mux.HandleFunc("GET /download/{cid}", func(w http.ResponseWriter, r *http.Request) {
		value, ok := p.files.Load(r.PathValue("cid"))
		if !ok {
			http.NotFound(w, r)
			return
		}
		file := value.(object)
		if err := verify(r.Header.Get("Authorization"), file, chain.Calibration.ChainID(), f.now); err != nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write(file.piece)
	})
	if primary == nil {
		mux.HandleFunc("POST /pdp/piece/uploads", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "/pdp/piece/uploads/test")
			w.WriteHeader(http.StatusCreated)
		})
		mux.HandleFunc("PUT /pdp/piece/uploads/test", func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil || !bytes.Equal(body, f.piece) {
				t.Error("wrong upload body")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		})
		mux.HandleFunc("POST /pdp/piece/uploads/test", func(w http.ResponseWriter, r *http.Request) {
			var req struct{ PieceCID, Read string }
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.PieceCID != f.cid.String() || req.Read != "restricted" {
				t.Error("upload did not finalize as restricted")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			p.files.Store(req.PieceCID, f.object)
			w.WriteHeader(http.StatusNoContent)
		})
		mux.HandleFunc("GET /pdp/piece", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(pdp.FindPieceResult{PieceCID: r.URL.Query().Get("pieceCid")})
		})
	} else {
		mux.HandleFunc("POST /pdp/piece/pull", func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Pieces    []struct{ PieceCID, SourceURL string }
				ExtraData string
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Pieces) == 0 || req.ExtraData == "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			result := pdp.PullResult{Status: pdp.PullStatusComplete}
			for _, item := range req.Pieces {
				value, ok := primary.files.Load(item.PieceCID)
				if !ok {
					value, ok = primary.public.Load(item.PieceCID)
				}
				if !ok || item.SourceURL != primary.downloadURL(value.(object).cid) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				file := value.(object)
				if err := primary.copyTo(r.Context(), file, r.Header.Get("Authorization"), p); err != nil {
					t.Errorf("pull: %v", err)
					w.WriteHeader(http.StatusForbidden)
					return
				}
				result.Pieces = append(result.Pieces, pdp.PullPieceStatus{PieceCID: item.PieceCID, Status: pdp.PullStatusComplete})
			}
			_ = json.NewEncoder(w).Encode(result)
		})
	}
	tx := fmt.Sprintf("0x%064x", id)
	status := "/pdp/data-sets/created/" + tx
	added := fmt.Sprintf("/pdp/data-sets/%d/pieces/added/%s", id, tx)
	commit := func(location string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Pieces []struct{ PieceCID string }
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Pieces) != 1 {
				t.Error("invalid commit request")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if _, ok := p.files.Load(req.Pieces[0].PieceCID); !ok {
				t.Error("commit before store")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("Location", location)
			w.WriteHeader(http.StatusCreated)
		}
	}
	mux.HandleFunc("POST /pdp/data-sets/create-and-add", commit(status))
	mux.HandleFunc(fmt.Sprintf("POST /pdp/data-sets/%d/pieces", id), commit(added))
	mux.HandleFunc("GET "+status, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"createMessageHash":%q,"txStatus":"confirmed","dataSetCreated":true,"ok":true,"dataSetId":%d}`, tx, id)
	})
	mux.HandleFunc("GET "+added, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"txHash":%q,"txStatus":"confirmed","dataSetId":%d,"pieceCount":1,"addMessageOk":true,"piecesAdded":true,"confirmedPieceIds":[7]}`, tx, id)
	})
	return p
}

func (p *provider) copyTo(ctx context.Context, file object, header string, target *provider) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.downloadURL(file.cid), nil)
	if err != nil {
		return err
	}
	if header != "" {
		req.Header.Set("Authorization", header)
	}
	resp, err := p.Client().Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK || !bytes.Equal(data, file.piece) {
		return errors.New("primary did not serve the encrypted CAR")
	}
	file.piece = data
	target.files.Store(file.cid.String(), file)
	return nil
}

func (f *fixture) authorizer(t *testing.T, targets []storage.StorageContext) ([]string, storage.AuthorizeFunc) {
	t.Helper()
	downloads := make([]string, len(targets))
	for i, target := range targets {
		if _, bound := target.DataSetRef(); bound || target.DataSetMetadata()["read"] != "restricted" {
			t.Fatal("expected a new restricted data set")
		}
		u, err := url.Parse(target.ServiceURL())
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			t.Fatal("expected a trusted HTTPS provider URL")
		}
		downloads[i] = u.JoinPath("download", f.cid.String()).String()
	}
	pullURL, err := url.JoinPath(targets[1].ServiceURL(), "pdp/piece/pull")
	if err != nil {
		t.Fatal(err)
	}
	authorize := func(ctx context.Context, req storage.AuthorizationRequest) (string, error) {
		if len(req.Pieces) != 1 || !req.Pieces[0].PieceCID.Equals(f.cid) {
			return "", errors.New("unexpected authorization scope")
		}
		source := req.Pieces[0].SourceURL
		pull := req.Operation == storage.AuthorizePull && req.Endpoint == pullURL && source == downloads[0]
		download := req.Operation == storage.AuthorizeDownload && req.Endpoint == source &&
			(source == downloads[0] || source == downloads[1])
		if !pull && !download {
			return "", errors.New("unexpected authorization destination")
		}
		return f.claims.AuthorizationHeader(ctx, f.signer, f.cid.Bytes(), keysmith.HeaderOptions{Now: f.now})
	}
	return downloads, authorize
}

func TestRestrictedCopies(t *testing.T) {
	for _, tc := range []struct {
		name              string
		batched, existing bool
	}{
		{name: "create"},
		{name: "append", existing: true},
		{name: "batched create", batched: true},
		{name: "batched append", batched: true, existing: true},
	} {
		t.Run(tc.name, func(t *testing.T) { testRestrictedCopies(t, tc.batched, tc.existing) })
	}
}

func testRestrictedCopies(t *testing.T, batched, existing bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	wallet, f := localFixture(t)
	a := newProvider(t, f, 1, nil)
	b := newProvider(t, f, 2, a)
	catalog := &registry{owner: wallet.EVMAddress(), metadata: f.metadata(), providers: make(map[string]*spregistry.PDPProvider)}
	catalog.metadata["read"] = "restricted"
	for i, s := range []*provider{a, b} {
		id := types.NewBigInt(uint64(i + 1))
		catalog.providers[id.String()] = &spregistry.PDPProvider{
			Info:     spregistry.ProviderInfo{ID: id, ServiceProvider: wallet.EVMAddress(), Payee: wallet.EVMAddress(), IsActive: true},
			Offering: spregistry.PDPOffering{ServiceURL: s.URL},
		}
	}
	network := types.ChainID(chain.Calibration.ChainID())
	fwss := chain.Calibration.Addresses().FWSS
	var batcher *storage.UploadBatcher
	if batched {
		id := storage.ContextIdentity{Payer: wallet.EVMAddress(), ChainID: network, RecordKeeper: fwss}
		var err error
		batcher, err = storage.NewUploadBatcher(storage.UploadBatcherOptions{Identity: id, Signer: wallet}, storage.WithUploadIdleWait(0))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := batcher.Close(); err != nil {
				t.Error(err)
			}
		})
	}
	resolver, err := storage.NewServiceResolver(storage.ServiceResolverOptions{
		Payer: wallet.EVMAddress(), SPRegistry: catalog, WarmStorage: catalog,
		NewContext: func(p storage.Provider, o storage.ContextFactoryOptions) (*storage.ProviderContext, error) {
			client, err := pdp.New(p.ServiceURL, pdp.WithHTTPClient(a.Client()), pdp.WithMaxRetries(0))
			if err != nil {
				return nil, err
			}
			return storage.NewProviderContext(p, client, wallet, storage.WithPayer(wallet.EVMAddress()),
				storage.WithChainID(network), storage.WithRecordKeeper(fwss),
				storage.WithDataSetMetadata(o.DataSetMetadata), storage.WithReadMode(o.ReadMode),
				storage.WithUploadBatcher(batcher), storage.WithFWSSDataSetReader(catalog))
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	service, err := storage.New(storage.Options{
		Resolver: resolver, DataSetDownloader: resolver, HTTPClient: a.Client(),
		Signer: wallet, ChainID: network, RecordKeeper: fwss, UploadBatcher: batcher,
	})
	if err != nil {
		t.Fatal(err)
	}
	targets := make([]storage.StorageContext, 2)
	for i := range targets {
		targets[i], err = service.NewProviderContext(ctx, types.NewBigInt(uint64(i+1)), storage.NewProviderContextOptions{
			DataSetMetadata: f.metadata(), ReadMode: storage.ReadRestricted,
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	_, authorize := f.authorizer(t, targets)
	if existing {
		for i := range targets {
			targets[i], err = service.NewDataSetContext(ctx, types.NewBigInt(uint64(i+1)), storage.NewDataSetContextOptions{})
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	upload, err := service.UploadToContexts(ctx, bytes.NewReader(f.piece), targets, &storage.UploadToContextsOptions{PullAuthorization: authorize})
	if err != nil {
		t.Fatal(err)
	}
	if !upload.Complete || len(upload.Copies) != 2 || !upload.PieceCID.Equals(f.cid) {
		t.Fatalf("incomplete restricted upload: %d/2", len(upload.Copies))
	}
	wantProbes := int32(1)
	if batched {
		wantProbes++ // The batch owns its submission independently of the transfer.
	}
	for i, s := range []*provider{a, b} {
		if got := s.probes.Load(); got != wantProbes {
			t.Fatalf("provider %d: got %d version probes, want %d", i, got, wantProbes)
		}
		if upload.Copies[i].IsNewDataSet == existing || !upload.Copies[i].DataSetID.Equal(types.NewBigInt(uint64(i+1))) {
			t.Fatalf("unexpected data set for copy %d", i)
		}
		if upload.Copies[i].RetrievalURL != s.downloadURL(f.cid) {
			t.Fatalf("wrong retrieval URL for copy %d", i)
		}
	}
	for source, opts := range map[string]storage.DownloadOptions{
		"context":  {Context: targets[0]},
		"data set": {DataSetID: &upload.Copies[1].DataSetID},
		"URL":      {URL: upload.Copies[1].RetrievalURL},
	} {
		t.Run(source, func(t *testing.T) {
			if body, err := service.Download(ctx, f.cid, &opts); err == nil {
				_ = body.Close()
				t.Fatal("download succeeded without a grant")
			}
			opts.AuthorizationRequired = true
			body, err := service.DownloadWithAuthorization(ctx, f.cid, &opts, authorize)
			if err != nil {
				t.Fatal(err)
			}
			f.check(t, readAll(t, body))
		})
	}
	if existing || batched {
		return
	}
	t.Run("public source to restricted destination", func(t *testing.T) {
		file := *f
		file.object = f.seal(t)
		a.public.Store(file.cid.String(), file.object)
		target, err := service.NewDataSetContext(ctx, upload.Copies[1].DataSetID, storage.NewDataSetContextOptions{})
		if err != nil {
			t.Fatal(err)
		}
		pieces := []storage.PieceInput{{PieceCID: file.cid}}
		extra, err := target.PresignForCommit(ctx, pieces)
		if err != nil {
			t.Fatal(err)
		}
		sourceProbes, targetProbes := a.probes.Load(), b.probes.Load()
		if _, err := target.Pull(ctx, storage.PullRequest{
			Pieces: []cid.Cid{file.cid}, From: a.downloadURL, ExtraData: extra,
		}); err != nil {
			t.Fatal(err)
		}
		if a.probes.Load() != sourceProbes || b.probes.Load() != targetProbes+1 {
			t.Fatal("expected one version check on the destination only")
		}
		result, err := target.Commit(ctx, storage.CommitRequest{Pieces: pieces, ExtraData: extra})
		if err != nil || result.IsNewDataSet || !result.DataSet.DataSetID().Equal(upload.Copies[1].DataSetID) || len(result.PieceIDs) != 1 {
			t.Fatalf("append pulled piece: %+v, %v", result, err)
		}
		if body, err := target.Download(ctx, file.cid); !errors.Is(err, storage.ErrAuthorization) {
			if body != nil {
				_ = body.Close()
			}
			t.Fatalf("download without grant: %v", err)
		}
		_, authorize := file.authorizer(t, targets)
		body, err := target.DownloadWithAuthorization(ctx, file.cid, authorize)
		if err != nil {
			t.Fatal(err)
		}
		file.check(t, readAll(t, body))
	})
	t.Run("explicit scope for two pieces", func(t *testing.T) {
		other := f.seal(t)
		a.files.Store(other.cid.String(), other)
		target := targets[1].(*storage.ProviderContext)
		inputs := []storage.PieceInput{{PieceCID: f.cid}, {PieceCID: other.cid}}
		extra, err := target.PresignForCommit(ctx, inputs)
		if err != nil {
			t.Fatal(err)
		}
		request := storage.PullRequest{Pieces: []cid.Cid{f.cid, other.cid}, From: a.downloadURL, ExtraData: extra, PullAuthorization: authorize}
		if _, err := target.Pull(ctx, request); !errors.Is(err, pdp.ErrAuthorization) {
			t.Fatalf("single-piece authorizer accepted a batch: %v", err)
		}
		request.PullAuthorization = func(ctx context.Context, req storage.AuthorizationRequest) (string, error) {
			if req.Operation != storage.AuthorizePull || req.Endpoint != b.URL+"/pdp/piece/pull" || len(req.Pieces) != len(inputs) {
				return "", errors.New("unexpected batch target")
			}
			for i, input := range inputs {
				if !req.Pieces[i].PieceCID.Equals(input.PieceCID) || req.Pieces[i].SourceURL != a.downloadURL(input.PieceCID) {
					return "", errors.New("unexpected batch source")
				}
			}
			return f.claims.ScopeAuthorizationHeader(ctx, f.signer, keysmith.HeaderOptions{Now: f.now})
		}
		if _, err := target.Pull(ctx, request); err != nil {
			t.Fatal(err)
		}
		if _, ok := b.files.Load(other.cid.String()); !ok {
			t.Fatal("second piece not copied")
		}
	})
}
