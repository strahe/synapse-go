package interop_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethcrypto "github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/signer/core/apitypes"
	"github.com/ipfs/go-cid"

	"github.com/strahe/go-keysmith"
	"github.com/strahe/synapse-go/chain"
	"github.com/strahe/synapse-go/internal/fwssauth"
	"github.com/strahe/synapse-go/internal/typeddata"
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
	owner     common.Address
	providers map[string]*spregistry.PDPProvider
	metadata  map[string]string
	sets      sync.Map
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

func (r *registry) FindDataSetByClientDataSetID(ctx context.Context, payer common.Address, clientID types.BigInt) (*warmstorage.DataSetInfo, error) {
	if payer != r.owner {
		return nil, errors.New("unexpected payer")
	}
	var match string
	r.sets.Range(func(_, value any) bool {
		set := value.(dataSet)
		if !set.clientID.Equal(clientID) {
			return true
		}
		match = set.id
		return false
	})
	if match == "" {
		return nil, warmstorage.ErrNotFound
	}
	id, err := types.ParseBigInt(match)
	if err != nil {
		return nil, err
	}
	return r.GetDataSet(ctx, id)
}

func (*registry) FindAddedPiecesByNonce(context.Context, common.Address, types.BigInt, int) (*warmstorage.AddedPieces, error) {
	return nil, warmstorage.ErrNotFound
}

type dataSet struct {
	providerID uint64
	id         string
	clientID   types.BigInt
	mode       storage.ReadMode
}

func (r *registry) GetDataSetWithMetadata(_ context.Context, id types.BigInt) (*warmstorage.DataSetInfo, map[string]string, error) {
	value, ok := r.sets.Load(id.String())
	if !ok {
		return nil, nil, errors.New("unknown data set")
	}
	set := value.(dataSet)
	metadata := maps.Clone(r.metadata)
	if set.mode == storage.ReadRestricted {
		metadata["read"] = "restricted"
	}
	return &warmstorage.DataSetInfo{
		DataSetID: id, ProviderID: types.NewBigInt(set.providerID), Payer: r.owner,
		ClientDataSetID: set.clientID, StorageTermsID: new(common.Hash),
	}, metadata, nil
}

type transferRequest struct {
	RecordKeeper common.Address
	DataSetID    json.RawMessage `json:"dataSetId"`
	ExtraData    hexutil.Bytes
	Pieces       []struct{ PieceCID, SourceURL string }
}

type transfer struct {
	set     dataSet
	extra   []byte
	pieceID uint64
}

var addPiecesArgs = fwssauth.MustArguments("uint256", "string[][]", "string[][]", "bytes")

func (r *registry) verify(kind string, message apitypes.TypedDataMessage, signature []byte) error {
	digest, _, err := apitypes.TypedDataAndHash(apitypes.TypedData{
		Types: typeddata.Types, PrimaryType: kind, Message: message,
		Domain: typeddata.NewDomain(big.NewInt(chain.Calibration.ChainID()), chain.Calibration.Addresses().FWSS),
	})
	if err != nil || len(signature) != 65 {
		return fmt.Errorf("invalid %s authorization", kind)
	}
	sig := bytes.Clone(signature)
	sig[64] -= 27
	key, err := ethcrypto.SigToPub(digest, sig)
	if err != nil || ethcrypto.PubkeyToAddress(*key) != r.owner {
		return fmt.Errorf("invalid %s signature for this target", kind)
	}
	return nil
}

func (r *registry) creation(providerID uint64, extra []byte) (dataSet, []byte, error) {
	combined, err := fwssauth.CreateAndAdd.Unpack(extra)
	if err != nil {
		return dataSet{}, nil, err
	}
	fields, err := fwssauth.CreateDataSet.Unpack(combined[0].([]byte))
	if err != nil || fields[0].(common.Address) != r.owner {
		return dataSet{}, nil, errors.New("invalid creation authorization")
	}
	client, err := types.BigIntFromBig(fields[1].(*big.Int))
	if err != nil {
		return dataSet{}, nil, err
	}
	keys, values := fields[2].([]string), fields[3].([]string)
	if len(keys) != len(values) {
		return dataSet{}, nil, errors.New("invalid creation metadata")
	}
	metadata := make([]typeddata.MetadataEntry, len(keys))
	var read string
	for i, key := range keys {
		metadata[i] = typeddata.MetadataEntry{Key: key, Value: values[i]}
		if key == "read" {
			read = values[i]
		}
	}
	mode, err := fwssauth.ParseReadMode(read)
	if err != nil {
		return dataSet{}, nil, err
	}
	payee := r.providers[fmt.Sprint(providerID)].Info.Payee
	message := typeddata.CreateDataSetMessage(client.Big(), payee, metadata)
	set := dataSet{providerID: providerID, clientID: client, mode: storage.ReadMode(mode)}
	return set, combined[1].([]byte), r.verify("CreateDataSet", message, fields[4].([]byte))
}

func (r *registry) target(providerID uint64, id string, req transferRequest) (dataSet, error) {
	var set dataSet
	add := req.ExtraData
	if id == "" {
		var err error
		set, add, err = r.creation(providerID, req.ExtraData)
		if err != nil {
			return set, err
		}
	} else {
		value, ok := r.sets.Load(id)
		if !ok || value.(dataSet).providerID != providerID {
			return set, fmt.Errorf("provider %d has no data set %q", providerID, id)
		}
		set = value.(dataSet)
	}
	pieces := make([]cid.Cid, len(req.Pieces))
	for i, piece := range req.Pieces {
		pc, err := cid.Parse(piece.PieceCID)
		if err != nil {
			return set, err
		}
		pieces[i] = pc
	}
	args, err := addPiecesArgs.Unpack(add)
	if err != nil || len(args[1].([][]string)) != 0 || len(args[2].([][]string)) != 0 {
		return set, errors.New("expected an add authorization without piece metadata")
	}
	message, err := typeddata.AddPiecesMessage(set.clientID.Big(), args[0].(*big.Int), pieces, nil)
	if err != nil {
		return set, err
	}
	return set, r.verify("AddPieces", message, args[3].([]byte))
}

type provider struct {
	*httptest.Server
	id, dataSetID uint64
	restricted    sync.Map
	public        sync.Map
	pulled        sync.Map
	committed     sync.Map
	probes        atomic.Int32
	pulls         atomic.Int32
	commits       atomic.Uint64
}

func checkTransfer(t *testing.T, records *sync.Map, pc cid.Cid, id string, mode storage.ReadMode, extra []byte) transfer {
	t.Helper()
	value, ok := records.Load(pc.String())
	if !ok {
		t.Fatalf("provider did not receive %s", pc)
	}
	got := value.(transfer)
	if got.set.id != id || got.set.mode != mode {
		t.Fatalf("piece %s on %s data set %q, want %s %q", pc, got.set.mode, got.set.id, mode, id)
	}
	if extra != nil && !bytes.Equal(got.extra, extra) {
		t.Fatalf("changed storage authorization for %s", pc)
	}
	return got
}

func (p *provider) downloadURL(pc cid.Cid) string {
	if _, ok := p.public.Load(pc.String()); ok {
		return p.URL + "/public/" + pc.String()
	}
	return p.URL + "/download/" + pc.String()
}

func newProvider(t *testing.T, f *fixture, catalog *registry, id, dataSetID uint64, primary *provider) *provider {
	t.Helper()
	mux := http.NewServeMux()
	p := &provider{Server: httptest.NewTLSServer(mux), id: id, dataSetID: dataSetID}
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
		value, ok := p.restricted.Load(r.PathValue("cid"))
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
			p.restricted.Store(req.PieceCID, f.object)
			w.WriteHeader(http.StatusNoContent)
		})
		mux.HandleFunc("GET /pdp/piece", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(pdp.FindPieceResult{PieceCID: r.URL.Query().Get("pieceCid")})
		})
	} else {
		mux.HandleFunc("POST /pdp/piece/pull", func(w http.ResponseWriter, r *http.Request) {
			p.pulls.Add(1)
			var req transferRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Pieces) == 0 || req.RecordKeeper != chain.Calibration.Addresses().FWSS {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			set, err := catalog.target(id, string(req.DataSetID), req)
			if err != nil || (set.mode == storage.ReadPublic && r.Header.Values("Authorization") != nil) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			result := pdp.PullResult{Status: pdp.PullStatusComplete}
			for _, item := range req.Pieces {
				value, ok := primary.restricted.Load(item.PieceCID)
				if !ok {
					value, ok = primary.public.Load(item.PieceCID)
				}
				if !ok || item.SourceURL != primary.downloadURL(value.(object).cid) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				file := value.(object)
				if err := primary.copyTo(r.Context(), file, r.Header.Get("Authorization"), p, set.mode); err != nil {
					t.Errorf("pull: %v", err)
					w.WriteHeader(http.StatusForbidden)
					return
				}
				p.pulled.Store(item.PieceCID, transfer{set: set, extra: req.ExtraData})
				result.Pieces = append(result.Pieces, pdp.PullPieceStatus{PieceCID: item.PieceCID, Status: pdp.PullStatusComplete})
			}
			_ = json.NewEncoder(w).Encode(result)
		})
	}
	commit := func(w http.ResponseWriter, r *http.Request) {
		var req transferRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Pieces) != 1 || req.DataSetID != nil {
			t.Error("invalid commit request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		set, err := catalog.target(id, r.PathValue("id"), req)
		if err != nil || (set.id == "" && req.RecordKeeper != chain.Calibration.Addresses().FWSS) {
			t.Errorf("invalid commit target: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		pc := req.Pieces[0].PieceCID
		if _, ok := p.filesFor(set.mode).Load(pc); !ok {
			t.Error("commit before store or wrong read mode")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		created := set.id == ""
		if created {
			set.id = fmt.Sprint(dataSetID)
			if _, exists := catalog.sets.LoadOrStore(set.id, set); exists {
				t.Error("unexpected second creation")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
		}
		pieceID := 1000*id + p.commits.Add(1)
		p.committed.Store(pc, transfer{set: set, extra: req.ExtraData, pieceID: pieceID})
		tx := fmt.Sprintf("0x%064x", pieceID)
		location := "/pdp/data-sets/" + set.id + "/pieces/added/" + tx
		mux.HandleFunc("GET "+location, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprintf(w, `{"txHash":%q,"txStatus":"confirmed","dataSetId":%s,"pieceCount":1,"addMessageOk":true,"piecesAdded":true,"confirmedPieceIds":[%d]}`, tx, set.id, pieceID)
		})
		if created {
			location = "/pdp/data-sets/created/" + tx
			mux.HandleFunc("GET "+location, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprintf(w, `{"createMessageHash":%q,"txStatus":"confirmed","dataSetCreated":true,"ok":true,"dataSetId":%s}`, tx, set.id)
			})
		}
		w.Header().Set("Location", location)
		w.WriteHeader(http.StatusCreated)
	}
	mux.HandleFunc("POST /pdp/data-sets/create-and-add", commit)
	mux.HandleFunc("POST /pdp/data-sets/{id}/pieces", commit)
	return p
}

func (p *provider) filesFor(mode storage.ReadMode) *sync.Map {
	if mode == storage.ReadPublic {
		return &p.public
	}
	return &p.restricted
}

func (p *provider) copyTo(ctx context.Context, file object, header string, target *provider, mode storage.ReadMode) error {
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
	target.filesFor(mode).Store(file.cid.String(), file)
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
	catalog := &registry{owner: wallet.EVMAddress(), metadata: f.metadata(), providers: make(map[string]*spregistry.PDPProvider)}
	a := newProvider(t, f, catalog, 1, 101, nil)
	b := newProvider(t, f, catalog, 2, 202, a)
	publicID := types.NewBigInt(203)
	catalog.sets.Store(publicID.String(), dataSet{providerID: b.id, id: publicID.String(), clientID: types.NewBigInt(303), mode: storage.ReadPublic})
	providers := []*provider{a, b}
	for _, s := range providers {
		id := types.NewBigInt(s.id)
		if existing {
			ds := fmt.Sprint(s.dataSetID)
			catalog.sets.Store(ds, dataSet{providerID: s.id, id: ds, clientID: types.NewBigInt(300 + s.id), mode: storage.ReadRestricted})
		}
		addr := common.BigToAddress(id.Big())
		catalog.providers[id.String()] = &spregistry.PDPProvider{
			Info:     spregistry.ProviderInfo{ID: id, ServiceProvider: addr, Payee: addr, IsActive: true},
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
		targets[i], err = service.NewProviderContext(ctx, types.NewBigInt(providers[i].id), storage.NewProviderContextOptions{
			DataSetMetadata: f.metadata(), ReadMode: storage.ReadRestricted,
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	_, authorize := f.authorizer(t, targets)
	if existing {
		for i := range targets {
			targets[i], err = service.NewDataSetContext(ctx, types.NewBigInt(providers[i].dataSetID), storage.NewDataSetContextOptions{})
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	upload, err := service.UploadToContexts(ctx, bytes.NewReader(f.piece), targets, &storage.UploadToContextsOptions{PullAuthorization: authorize})
	if err != nil {
		t.Fatal(err)
	}
	if !upload.Complete || len(upload.Copies) != 2 || b.pulls.Load() != 1 || !upload.PieceCID.Equals(f.cid) {
		t.Fatalf("incomplete restricted upload: %d/2, failures: %+v", len(upload.Copies), upload.FailedAttempts)
	}
	wantProbes := int32(1)
	if batched {
		wantProbes++ // The batch owns its submission independently of the transfer.
	}
	for i, s := range providers {
		if got := s.probes.Load(); got != wantProbes {
			t.Fatalf("provider %d: got %d version probes, want %d", s.id, got, wantProbes)
		}
		replica := upload.Copies[i]
		if replica.IsNewDataSet == existing || !replica.DataSetID.Equal(types.NewBigInt(s.dataSetID)) ||
			!replica.ProviderID.Equal(types.NewBigInt(s.id)) {
			t.Fatalf("unexpected data set for copy %d: %+v", i, replica)
		}

		receipt := checkTransfer(t, &s.committed, f.cid, replica.DataSetID.String(), storage.ReadRestricted, nil)
		if !replica.PieceID.Equal(types.NewBigInt(receipt.pieceID)) {
			t.Fatalf("provider %d confirmed the wrong piece ID", s.id)
		}
		if s == b {
			id := ""
			if existing {
				id = replica.DataSetID.String()
			}
			pull := checkTransfer(t, &s.pulled, f.cid, id, storage.ReadRestricted, nil)
			if !batched && !bytes.Equal(pull.extra, receipt.extra) {
				t.Fatal("commit did not reuse the pull authorization")
			}
			if !pull.set.clientID.Equal(receipt.set.clientID) {
				t.Fatal("pull and commit used different client data set IDs")
			}
		}
		if replica.RetrievalURL != s.downloadURL(f.cid) {
			t.Fatalf("wrong retrieval URL for copy %d", i)
		}
	}
	for source, opts := range map[string]storage.DownloadOptions{
		"context":  {Context: targets[0]},
		"data set": {DataSetID: &upload.Copies[1].DataSetID},
		"URL":      {URL: upload.Copies[1].RetrievalURL},
	} {
		t.Run(source, func(t *testing.T) {
			body, err := service.Download(ctx, f.cid, &opts)
			if body != nil {
				_ = body.Close()
				t.Fatal("download returned a body without a grant")
			}
			if opts.URL != "" {
				if failure, ok := errors.AsType[*storage.DownloadError](err); !ok || failure.StatusCode != http.StatusUnauthorized {
					t.Fatalf("direct URL: expected provider rejection, got %v", err)
				}
			} else if !errors.Is(err, storage.ErrAuthorization) {
				t.Fatalf("expected local authorization failure, got %v", err)
			}
			opts.AuthorizationRequired = true
			if _, err := service.Download(ctx, f.cid, &opts); !errors.Is(err, storage.ErrAuthorization) {
				t.Fatalf("missing authorizer: %v", err)
			}
			body, err = service.DownloadWithAuthorization(ctx, f.cid, &opts, authorize)
			if err != nil {
				t.Fatal(err)
			}
			f.check(t, readAll(t, body))
		})
	}
	if !existing {
		t.Run("reuse both data sets", func(t *testing.T) {
			first := f.object
			f.object = f.seal(t)
			defer func() { f.object = first }()
			_, grant := f.authorizer(t, targets)
			next, err := service.UploadToContexts(ctx, bytes.NewReader(f.piece), targets, &storage.UploadToContextsOptions{PullAuthorization: grant})
			if err != nil || next == nil || !next.Complete || len(next.Copies) != len(providers) || !next.PieceCID.Equals(f.cid) || next.PieceCID.Equals(upload.PieceCID) {
				t.Fatalf("second restricted upload: %+v, %v", next, err)
			}
			for i, replica := range next.Copies {
				if replica.IsNewDataSet || !replica.DataSetID.Equal(upload.Copies[i].DataSetID) {
					t.Fatalf("provider %d did not reuse its data set", providers[i].id)
				}
				checkTransfer(t, &providers[i].committed, f.cid, replica.DataSetID.String(), storage.ReadRestricted, nil)
			}
			checkTransfer(t, &b.pulled, f.cid, next.Copies[1].DataSetID.String(), storage.ReadRestricted, nil)
		})
	}
	if existing || batched {
		return
	}
	public, err := service.NewDataSetContext(ctx, publicID, storage.NewDataSetContextOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		mode   storage.ReadMode
		id     types.BigInt
		probes int32
	}{
		{storage.ReadRestricted, upload.Copies[1].DataSetID, 1},
		{storage.ReadPublic, publicID, 0},
	} {
		t.Run("public source to "+string(tc.mode)+" destination", func(t *testing.T) {
			file := *f
			file.object = f.seal(t)
			a.public.Store(file.cid.String(), file.object)
			target, err := service.NewDataSetContext(ctx, tc.id, storage.NewDataSetContextOptions{})
			if err != nil {
				t.Fatal(err)
			}
			pieces := []storage.PieceInput{{PieceCID: file.cid}}
			extra, err := target.PresignForCommit(ctx, pieces)
			if err != nil {
				t.Fatal(err)
			}
			req := storage.PullRequest{Pieces: []cid.Cid{file.cid}, From: a.downloadURL, ExtraData: extra}
			if tc.mode == storage.ReadRestricted {
				_, err := public.Pull(ctx, req)
				if h, ok := errors.AsType[*pdp.HTTPError](err); !ok || h.StatusCode != http.StatusBadRequest {
					t.Fatalf("wrong data set accepted the pull authorization: %v", err)
				}
				if _, ok := b.pulled.Load(file.cid.String()); ok {
					t.Fatal("copied to the wrong data set")
				}
			}
			sourceProbes, targetProbes := a.probes.Load(), b.probes.Load()
			pull, err := target.Pull(ctx, req)
			if err != nil || pull.Status != storage.PullStatusComplete || len(pull.Pieces) != 1 ||
				pull.Pieces[0].PieceCID != file.cid || pull.Pieces[0].Status != storage.PullStatusComplete {
				t.Fatalf("pull public piece: %+v, %v", pull, err)
			}
			if a.probes.Load() != sourceProbes || b.probes.Load() != targetProbes+tc.probes {
				t.Fatal("unexpected version checks during pull")
			}
			checkTransfer(t, &b.pulled, file.cid, tc.id.String(), tc.mode, extra)
			result, err := target.Commit(ctx, storage.CommitRequest{Pieces: pieces, ExtraData: extra})
			if err != nil || result.IsNewDataSet || !result.DataSet.DataSetID().Equal(tc.id) ||
				!result.DataSet.ProviderID().Equal(types.NewBigInt(b.id)) || len(result.PieceIDs) != 1 {
				t.Fatalf("append pulled piece: %+v, %v", result, err)
			}
			receipt := checkTransfer(t, &b.committed, file.cid, tc.id.String(), tc.mode, extra)
			if !result.PieceIDs[0].Equal(types.NewBigInt(receipt.pieceID)) {
				t.Fatalf("wrong confirmed piece ID %s, want %d", result.PieceIDs[0], receipt.pieceID)
			}
			if a.probes.Load() != sourceProbes || b.probes.Load() != targetProbes+2*tc.probes {
				t.Fatal("unexpected version checks during commit")
			}
			body, err := target.Download(ctx, file.cid)
			if tc.mode == storage.ReadRestricted {
				if !errors.Is(err, storage.ErrAuthorization) || body != nil {
					if body != nil {
						_ = body.Close()
					}
					t.Fatalf("download without grant: %v", err)
				}
				_, authorize := file.authorizer(t, targets)
				body, err = target.DownloadWithAuthorization(ctx, file.cid, authorize)
			}
			if err != nil {
				t.Fatal(err)
			}
			file.check(t, readAll(t, body))
		})
	}
	t.Run("explicit scope for two pieces", func(t *testing.T) {
		other := f.seal(t)
		a.restricted.Store(other.cid.String(), other)
		target := targets[1].(*storage.ProviderContext)
		inputs := []storage.PieceInput{{PieceCID: f.cid}, {PieceCID: other.cid}}
		extra, err := target.PresignForCommit(ctx, inputs)
		if err != nil {
			t.Fatal(err)
		}
		request := storage.PullRequest{Pieces: []cid.Cid{f.cid, other.cid}, From: a.downloadURL, ExtraData: extra, PullAuthorization: authorize}
		probes, pulls := b.probes.Load(), b.pulls.Load()
		if _, err := target.Pull(ctx, request); !errors.Is(err, pdp.ErrAuthorization) {
			t.Fatalf("single-piece authorizer accepted a batch: %v", err)
		}
		if b.pulls.Load() != pulls || b.probes.Load() != probes+1 {
			t.Fatal("expected only a version check before authorization refusal")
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
		result, err := target.Pull(ctx, request)
		if err != nil || result.Status != storage.PullStatusComplete || len(result.Pieces) != len(inputs) {
			t.Fatalf("pull two pieces: %+v, %v", result, err)
		}
		if b.pulls.Load() != pulls+1 || b.probes.Load() != probes+2 {
			t.Fatal("expected one independent version check and pull after reauthorization")
		}
		for _, input := range inputs {
			checkTransfer(t, &b.pulled, input.PieceCID, "", storage.ReadRestricted, extra)
			if _, ok := b.restricted.Load(input.PieceCID.String()); !ok {
				t.Fatalf("piece %s not copied", input.PieceCID)
			}
		}
	})
}
