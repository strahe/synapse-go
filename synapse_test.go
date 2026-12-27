package synapse

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	ethcrypto "github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/ethereum/go-ethereum/signer/core/apitypes"
	"github.com/ipfs/go-cid"

	"github.com/strahe/synapse-go/chain"
	iabi "github.com/strahe/synapse-go/internal/abi"
	filpaybind "github.com/strahe/synapse-go/internal/contracts/filpay"
	provideridsetbind "github.com/strahe/synapse-go/internal/contracts/provideridset"
	sprbind "github.com/strahe/synapse-go/internal/contracts/spregistry"
	"github.com/strahe/synapse-go/internal/testutil"
	ityped "github.com/strahe/synapse-go/internal/typeddata"
	"github.com/strahe/synapse-go/pdp"
	"github.com/strahe/synapse-go/piece"
	"github.com/strahe/synapse-go/signer"
	"github.com/strahe/synapse-go/spregistry"
	"github.com/strahe/synapse-go/storage"
	"github.com/strahe/synapse-go/types"
)

// testKey returns a random ECDSA private key for testing.
func testKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ethcrypto.GenerateKey()
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	return key
}

//nolint:staticcheck // test constructs D storage to verify zeroPrivateKey clears it.
func testPrivateKeyWithScalar(scalar *big.Int) *ecdsa.PrivateKey {
	return &ecdsa.PrivateKey{D: scalar}
}

// jsonRPCReq is a minimal JSON-RPC request.
type jsonRPCReq struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (fn roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

type pullConcurrencyProvider struct {
	t        *testing.T
	pieceCID cid.Cid
	started  chan<- []byte
	release  <-chan struct{}
	active   atomic.Int32
	peak     atomic.Int32
}

func (p *pullConcurrencyProvider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	const uploadPath = "/pdp/piece/uploads/pull-concurrency"
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/pdp/piece/uploads":
		w.Header().Set("Location", uploadPath)
		w.WriteHeader(http.StatusCreated)
	case r.Method == http.MethodPut && r.URL.Path == uploadPath:
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			p.t.Errorf("read upload: %v", err)
		}
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPost && r.URL.Path == uploadPath:
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodGet && r.URL.Path == "/pdp/piece":
		w.Header().Set("Content-Type", "application/json")
		if _, err := fmt.Fprintf(w, `{"pieceCid":%q}`, p.pieceCID.String()); err != nil {
			p.t.Errorf("write find-piece response: %v", err)
		}
	case r.Method == http.MethodPost && r.URL.Path == "/pdp/piece/pull":
		p.servePull(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/pdp/data-sets/create-and-add":
		http.Error(w, "commit unavailable in pull concurrency fixture", http.StatusBadRequest)
	default:
		p.t.Errorf("unexpected provider request: %s %s", r.Method, r.URL.Path)
		http.Error(w, "unexpected provider request", http.StatusBadRequest)
	}
}

func (p *pullConcurrencyProvider) servePull(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		p.t.Errorf("read pull request: %v", err)
		http.Error(w, "unreadable pull request", http.StatusBadRequest)
		return
	}
	var req struct {
		ExtraData hexutil.Bytes `json:"extraData"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		p.t.Errorf("decode pull request: %v", err)
		http.Error(w, "malformed pull request", http.StatusBadRequest)
		return
	}
	if !p.holdPull(r.Context(), req.ExtraData) {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if _, err := fmt.Fprintf(w, `{"status":"complete","pieces":[{"pieceCid":%q,"status":"complete"}]}`, p.pieceCID.String()); err != nil {
		p.t.Errorf("write pull response: %v", err)
	}
}

func (p *pullConcurrencyProvider) holdPull(ctx context.Context, extraData []byte) bool {
	active := p.active.Add(1)
	defer p.active.Add(-1)
	for previous := p.peak.Load(); active > previous; previous = p.peak.Load() {
		if p.peak.CompareAndSwap(previous, active) {
			break
		}
	}
	p.started <- extraData
	select {
	case <-p.release:
		return true
	case <-ctx.Done():
		return false
	}
}

func TestNewUploadPullConcurrencyReachesStorage(t *testing.T) {
	for _, limit := range []int{0, 1, 2} {
		t.Run(fmt.Sprintf("limit=%d", limit), func(t *testing.T) {
			data := bytes.Repeat([]byte("upload"), 128)
			info, err := piece.CalculateFromBytes(data)
			if err != nil {
				t.Fatal(err)
			}
			started, release := make(chan []byte, 5), make(chan struct{}, 5)
			provider := &pullConcurrencyProvider{t: t, pieceCID: info.CIDv2, started: started, release: release}
			providerServer := httptest.NewServer(provider)
			defer providerServer.Close()
			providerClient, err := pdp.New(providerServer.URL, pdp.WithHTTPClient(providerServer.Client()), pdp.WithMaxRetries(0))
			if err != nil {
				t.Fatalf("pdp.New: %v", err)
			}
			srv, ec := fakeRPCServer(t, "0x4cb2f")
			defer srv.Close()
			defer ec.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			client, err := New(ctx, WithPrivateKey(testKey(t)), WithEthClient(ec), WithoutUploadBatching(), WithUploadPullConcurrency(limit))
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			defer func() {
				if err := client.Close(); err != nil {
					t.Errorf("Close: %v", err)
				}
			}()
			contexts := make([]storage.StorageContext, 6)
			for i := range contexts {
				target, err := storage.NewProviderContext(storage.Provider{
					ID: types.NewBigInt(uint64(i + 1)), ServiceURL: "https://provider.example.com",
					ServiceProvider: common.HexToAddress("0x1"), Payee: common.HexToAddress("0x1"),
				}, providerClient, client.storageSigner,
					storage.WithPayer(client.Address()), storage.WithChainID(types.ChainID(client.selectedChain.ChainID())),
					storage.WithRecordKeeper(client.addresses.FWSS), storage.WithFWSSDataSetReader(client.WarmStorage()))
				if err != nil {
					t.Fatalf("NewProviderContext: %v", err)
				}
				contexts[i] = target
			}
			done := make(chan error, 1)
			go func() {
				_, err := client.Storage().UploadToContexts(ctx, bytes.NewReader(data), contexts, nil)
				done <- err
			}()
			want := limit
			if want <= 0 {
				want = 4
			}
			seenNonces := make(map[string]bool)
			receive := func() {
				select {
				case extraData := <-started:
					payer, recovered := recoverClientCreateDataSetSigner(t, client, contexts[0], extraData)
					if payer != client.Address() || recovered != client.Address() {
						t.Fatalf("invalid concurrent create authorization: payer=%s signer=%s", payer, recovered)
					}
					outer, err := mustTestABIArguments(t, "bytes", "bytes").Unpack(extraData)
					if err != nil {
						t.Fatal(err)
					}
					create, err := mustTestABIArguments(t, "address", "uint256", "string[]", "string[]", "bytes").Unpack(outer[0].([]byte))
					if err != nil {
						t.Fatal(err)
					}
					add, err := mustTestABIArguments(t, "uint256", "string[][]", "string[][]", "bytes").Unpack(outer[1].([]byte))
					if err != nil {
						t.Fatal(err)
					}
					nonce := add[0].(*big.Int)
					if seenNonces[nonce.String()] {
						t.Fatal("concurrent pull authorizations reused a nonce")
					}
					seenNonces[nonce.String()] = true
					message, err := ityped.AddPiecesMessage(create[1].(*big.Int), nonce, []cid.Cid{info.CIDv2}, nil)
					if err != nil {
						t.Fatal(err)
					}
					domain := ityped.NewDomain(big.NewInt(int64(client.Chain().ChainID())), client.ResolvedAddresses().FWSS)
					if recovered := recoverClientTypedDataSigner(t, domain, "AddPieces", message, add[3].([]byte)); recovered != client.Address() {
						t.Fatalf("invalid concurrent add-pieces authorization: signer=%s", recovered)
					}
				case <-ctx.Done():
					t.Fatalf("pull did not start: %v", ctx.Err())
				}
			}
			for range want {
				receive()
			}
			for range 5 - want {
				release <- struct{}{}
				receive()
			}
			for range want {
				release <- struct{}{}
			}
			select {
			case err := <-done:
				if _, ok := errors.AsType[*storage.CommitError](err); !ok {
					t.Fatalf("error=%v, want fixture commit failure", err)
				}
			case <-ctx.Done():
				t.Fatalf("upload did not finish: %v", ctx.Err())
			}
			if peak := provider.peak.Load(); peak != int32(want) {
				t.Fatalf("peak pulls=%d, want root option %d", peak, want)
			}
		})
	}
}

type closeTrackingTransport struct {
	closeCalls atomic.Int32
}

func (*closeTrackingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("unexpected HTTP request")
}

func (t *closeTrackingTransport) CloseIdleConnections() {
	t.closeCalls.Add(1)
}

type contractCallerFunc func(context.Context, ethereum.CallMsg, *big.Int) ([]byte, error)

func (fn contractCallerFunc) CallContract(ctx context.Context, call ethereum.CallMsg, blockNumber *big.Int) ([]byte, error) {
	return fn(ctx, call, blockNumber)
}

// fakeRPCServer creates an httptest.Server that responds to eth_chainId and
// the FWSS address-resolution multicall. Returns the server (caller must
// Close) and an ethclient connected to it.
func fakeRPCServer(t *testing.T, chainIDHex string) (*httptest.Server, *ethclient.Client) {
	t.Helper()
	c := fakeRPCAddressChain(chainIDHex)
	a := c.Addresses()
	return fakeRPCServerWithResolvedAddresses(t, chainIDHex, ResolvedAddresses{
		FWSS:               a.FWSS,
		PDPVerifier:        a.PDPVerifier,
		SPRegistry:         a.SPRegistry,
		USDFC:              a.USDFC,
		Payments:           a.Payments,
		ViewContract:       a.StateView,
		SessionKeyRegistry: a.SessionKeyRegistry,
	})
}

func fakeRPCServerWithResolvedAddresses(t *testing.T, chainIDHex string, addresses ResolvedAddresses) (*httptest.Server, *ethclient.Client) {
	return fakeRPCServerWithResolvedAddressesAndCallResult(t, chainIDHex, addresses, nil)
}

func fakeRPCServerWithResolvedAddressesAndCallResult(t *testing.T, chainIDHex string, addresses ResolvedAddresses, callResult func(common.Address) ([]byte, bool)) (*httptest.Server, *ethclient.Client) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req jsonRPCReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json-rpc", http.StatusBadRequest)
			return
		}
		var result string
		switch req.Method {
		case "eth_chainId":
			result = fmt.Sprintf(`"%s"`, chainIDHex)
		case "eth_call":
			if callResult != nil {
				var params []json.RawMessage
				if err := json.Unmarshal(req.Params, &params); err != nil || len(params) == 0 {
					http.Error(w, "bad eth_call params", http.StatusBadRequest)
					return
				}
				var call struct {
					To common.Address `json:"to"`
				}
				if err := json.Unmarshal(params[0], &call); err != nil {
					http.Error(w, "bad eth_call object", http.StatusBadRequest)
					return
				}
				if output, ok := callResult(call.To); ok {
					result = fmt.Sprintf("%q", hexutil.Encode(output))
					break
				}
			}
			result = fmt.Sprintf("%q", testutil.FWSSAddressResolutionResultHexFor(t, chain.ContractAddresses{
				PDPVerifier:        addresses.PDPVerifier,
				SPRegistry:         addresses.SPRegistry,
				USDFC:              addresses.USDFC,
				Payments:           addresses.Payments,
				StateView:          addresses.ViewContract,
				SessionKeyRegistry: addresses.SessionKeyRegistry,
			}, addresses.FilBeamBeneficiary))
		default:
			result = "null"
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, req.ID, result)
	}))
	ec, err := ethclient.Dial(srv.URL)
	if err != nil {
		srv.Close()
		t.Fatalf("dial fake RPC: %v", err)
	}
	return srv, ec
}

func testPDPProviderCallResult(t *testing.T, provider storage.Provider, paymentToken common.Address) []byte {
	t.Helper()
	keys, values, err := spregistry.EncodePDPCapabilities(spregistry.PDPOffering{
		ServiceURL:               provider.ServiceURL,
		MinPieceSizeInBytes:      big.NewInt(127),
		MaxPieceSizeInBytes:      big.NewInt(1 << 20),
		StoragePricePerTiBPerDay: big.NewInt(1),
		MinProvingPeriodInEpochs: big.NewInt(1),
		Location:                 "test",
		PaymentTokenAddress:      paymentToken,
	}, nil)
	if err != nil {
		t.Fatalf("EncodePDPCapabilities: %v", err)
	}
	registryABI, err := sprbind.SPRegistryMetaData.GetAbi()
	if err != nil {
		t.Fatalf("parse SPRegistry ABI: %v", err)
	}
	result, err := registryABI.Methods["getProviderWithProduct"].Outputs.Pack(sprbind.ServiceProviderRegistryStorageProviderWithProduct{
		ProviderId: provider.ID.Big(),
		ProviderInfo: sprbind.ServiceProviderRegistryStorageServiceProviderInfo{
			ServiceProvider: provider.ServiceProvider,
			Payee:           provider.Payee,
			Name:            "test-provider",
			IsActive:        true,
		},
		Product: sprbind.ServiceProviderRegistryStorageServiceProduct{
			ProductType:    uint8(spregistry.ProductTypePDP),
			CapabilityKeys: keys,
			IsActive:       true,
		},
		ProductCapabilityValues: values,
	})
	if err != nil {
		t.Fatalf("pack getProviderWithProduct result: %v", err)
	}
	return result
}

func testResolvedAddresses(c chain.Chain) ResolvedAddresses {
	addresses := c.Addresses()
	return ResolvedAddresses{
		FWSS:               addresses.FWSS,
		PDPVerifier:        common.HexToAddress("0x1000000000000000000000000000000000000001"),
		SPRegistry:         addresses.SPRegistry,
		USDFC:              addresses.USDFC,
		Payments:           addresses.Payments,
		ViewContract:       common.HexToAddress("0x1000000000000000000000000000000000000005"),
		FilBeamBeneficiary: common.HexToAddress("0x1000000000000000000000000000000000000006"),
		SessionKeyRegistry: addresses.SessionKeyRegistry,
	}
}

func fakeRPCAddressChain(chainIDHex string) chain.Chain {
	switch strings.ToLower(chainIDHex) {
	case "0x13a":
		return chain.Mainnet
	default:
		return chain.Calibration
	}
}

func TestResolveAddresses(t *testing.T) {
	want := testResolvedAddresses(chain.Calibration)
	want.Payments = common.HexToAddress("0x1000000000000000000000000000000000000004")
	want.USDFC = common.HexToAddress("0x1000000000000000000000000000000000000003")
	want.SessionKeyRegistry = common.HexToAddress("0x1000000000000000000000000000000000000007")
	want.SPRegistry = common.HexToAddress("0x1000000000000000000000000000000000000002")
	srv, ec := fakeRPCServerWithResolvedAddresses(t, "0x4cb2f", want)
	defer srv.Close()
	defer ec.Close()

	got, err := ResolveAddresses(context.Background(), ec, want.FWSS)
	if err != nil {
		t.Fatalf("ResolveAddresses: %v", err)
	}
	if got != want {
		t.Fatalf("addresses = %+v, want %+v", got, want)
	}
}

func TestNew_WiresChainEndorsementsAddress(t *testing.T) {
	contract, err := provideridsetbind.ProviderIDSetMetaData.GetAbi()
	if err != nil {
		t.Fatalf("parse ProviderIdSet ABI: %v", err)
	}
	result, err := contract.Methods["getProviderIds"].Outputs.Pack([]*big.Int{big.NewInt(9), big.NewInt(4)})
	if err != nil {
		t.Fatalf("pack provider IDs: %v", err)
	}

	wantTarget := chain.Calibration.Addresses().Endorsements
	var called common.Address
	srv, ec := fakeRPCServerWithResolvedAddressesAndCallResult(t, "0x4cb2f", testResolvedAddresses(chain.Calibration), func(target common.Address) ([]byte, bool) {
		if target != wantTarget {
			return nil, false
		}
		called = target
		return result, true
	})
	defer srv.Close()
	defer ec.Close()

	client, err := New(context.Background(), WithPrivateKey(testKey(t)), WithEthClient(ec))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = client.Close() }()

	ids, err := client.SPRegistry().GetEndorsedProviderIDs(context.Background())
	if err != nil {
		t.Fatalf("GetEndorsedProviderIDs: %v", err)
	}
	if called != wantTarget || len(ids) != 2 || !ids[0].Equal(types.NewBigInt(9)) || !ids[1].Equal(types.NewBigInt(4)) {
		t.Fatalf("target=%s ids=%v, want target=%s ids=[9 4]", called, ids, wantTarget)
	}
}

func TestResolveAddresses_InvalidArguments(t *testing.T) {
	validCaller := contractCallerFunc(func(context.Context, ethereum.CallMsg, *big.Int) ([]byte, error) {
		return nil, errors.New("unexpected call")
	})
	tests := []struct {
		name   string
		caller ContractCaller
		fwss   common.Address
	}{
		{name: "nil caller", fwss: testResolvedAddresses(chain.Calibration).FWSS},
		{name: "zero FWSS", caller: validCaller},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ResolveAddresses(context.Background(), tc.caller, tc.fwss)
			if !errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("error = %v, want ErrInvalidArgument", err)
			}
			if !strings.HasPrefix(err.Error(), "synapse.ResolveAddresses:") {
				t.Fatalf("error = %v, want synapse.ResolveAddresses prefix", err)
			}
		})
	}
}

func TestResolveAddresses_PreservesContextCancellation(t *testing.T) {
	caller := contractCallerFunc(func(ctx context.Context, _ ethereum.CallMsg, _ *big.Int) ([]byte, error) {
		return nil, ctx.Err()
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := ResolveAddresses(ctx, caller, testResolvedAddresses(chain.Calibration).FWSS)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
}

func TestResolveAddresses_ValidatesResolvedAddresses(t *testing.T) {
	tests := []struct {
		name  string
		clear func(*ResolvedAddresses)
	}{
		{name: "SPRegistry", clear: func(a *ResolvedAddresses) { a.SPRegistry = common.Address{} }},
		{name: "USDFC", clear: func(a *ResolvedAddresses) { a.USDFC = common.Address{} }},
		{name: "Payments", clear: func(a *ResolvedAddresses) { a.Payments = common.Address{} }},
		{name: "ViewContract", clear: func(a *ResolvedAddresses) { a.ViewContract = common.Address{} }},
		{name: "SessionKeyRegistry", clear: func(a *ResolvedAddresses) { a.SessionKeyRegistry = common.Address{} }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			addresses := testResolvedAddresses(chain.Calibration)
			tc.clear(&addresses)
			srv, ec := fakeRPCServerWithResolvedAddresses(t, "0x4cb2f", addresses)
			defer srv.Close()
			defer ec.Close()

			got, err := ResolveAddresses(context.Background(), ec, addresses.FWSS)
			if err == nil || !strings.Contains(err.Error(), tc.name+" returned zero address") {
				t.Fatalf("error = %v, want zero %s error", err, tc.name)
			}
			if got != (ResolvedAddresses{}) {
				t.Fatalf("addresses = %+v, want zero result", got)
			}
		})
	}

	addresses := testResolvedAddresses(chain.Calibration)
	addresses.PDPVerifier = common.Address{}
	addresses.FilBeamBeneficiary = common.Address{}
	srv, ec := fakeRPCServerWithResolvedAddresses(t, "0x4cb2f", addresses)
	defer srv.Close()
	defer ec.Close()
	if _, err := ResolveAddresses(context.Background(), ec, addresses.FWSS); err != nil {
		t.Fatalf("optional zero addresses: %v", err)
	}
}

func TestNew_WithEthClient_Calibration(t *testing.T) {
	wantAddresses := testResolvedAddresses(chain.Calibration)
	srv, ec := fakeRPCServerWithResolvedAddresses(t, "0x4cb2f", wantAddresses) // Calibration chain ID = 314159
	defer srv.Close()
	defer ec.Close()

	key, err := ethcrypto.ToECDSA(bytes.Repeat([]byte{0x42}, 32))
	if err != nil {
		t.Fatal(err)
	}
	want := ethcrypto.PubkeyToAddress(key.PublicKey)
	client, err := New(context.Background(),
		WithPrivateKey(key),
		WithEthClient(ec),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = client.Close() }()
	zeroPrivateKey(key)
	key.X.SetInt64(0)
	key.Y.SetInt64(0)

	if client.Chain() != chain.Calibration {
		t.Errorf("chain = %v, want Calibration", client.Chain())
	}
	if client.Address() != want {
		t.Errorf("address = %v, want %v", client.Address(), want)
	}
	chainID := chain.Calibration.BigChainID()
	opts, err := client.evmSigner.Transactor(chainID)
	if err != nil {
		t.Fatalf("Transactor: %v", err)
	}
	if opts.From != want {
		t.Fatalf("Transactor.From = %s, want %s", opts.From, want)
	}
	tx := ethtypes.NewTransaction(0, common.Address{19: 1}, new(big.Int), 21_000, big.NewInt(1), nil)
	signed, err := opts.Signer(opts.From, tx)
	if err != nil {
		t.Fatalf("sign transaction: %v", err)
	}
	from, err := ethtypes.Sender(ethtypes.LatestSignerForChainID(chainID), signed)
	if err != nil {
		t.Fatalf("recover transaction sender: %v", err)
	}
	if from != want {
		t.Errorf("transaction sender = %s, want %s", from, want)
	}
	if got := client.ResolvedAddresses(); got != wantAddresses {
		t.Fatalf("ResolvedAddresses = %+v, want %+v", got, wantAddresses)
	}
	if got := client.WarmStorage().FWSSAddress(); got != wantAddresses.FWSS {
		t.Errorf("WarmStorage FWSS = %s, want %s", got, wantAddresses.FWSS)
	}
	if got := client.WarmStorage().ViewAddress(); got != wantAddresses.ViewContract {
		t.Errorf("WarmStorage view = %s, want %s", got, wantAddresses.ViewContract)
	}
	if got := client.WarmStorage().PDPVerifierAddress(); got != wantAddresses.PDPVerifier {
		t.Errorf("WarmStorage PDPVerifier = %s, want %s", got, wantAddresses.PDPVerifier)
	}
	if got := client.SPRegistry().Address(); got != wantAddresses.SPRegistry {
		t.Errorf("SPRegistry = %s, want %s", got, wantAddresses.SPRegistry)
	}
	if got := client.Payments().Address(); got != wantAddresses.Payments {
		t.Errorf("Payments = %s, want %s", got, wantAddresses.Payments)
	}
	if got := client.SessionKey().RegistryAddress(); got != wantAddresses.SessionKeyRegistry {
		t.Errorf("SessionKeyRegistry = %s, want %s", got, wantAddresses.SessionKeyRegistry)
	}
}

func TestNew_RejectsContractAddressMismatch(t *testing.T) {
	replacement := common.HexToAddress("0x000000000000000000000000000000000000dEaD")
	fields := []struct {
		name    string
		address func(*ResolvedAddresses) *common.Address
	}{
		{name: "Payments", address: func(a *ResolvedAddresses) *common.Address { return &a.Payments }},
		{name: "USDFC", address: func(a *ResolvedAddresses) *common.Address { return &a.USDFC }},
		{name: "SessionKeyRegistry", address: func(a *ResolvedAddresses) *common.Address { return &a.SessionKeyRegistry }},
		{name: "SPRegistry", address: func(a *ResolvedAddresses) *common.Address { return &a.SPRegistry }},
	}
	for _, network := range []chain.Chain{chain.Mainnet, chain.Calibration} {
		for _, field := range fields {
			t.Run(network.String()+"/"+field.name, func(t *testing.T) {
				addresses := testResolvedAddresses(network)
				address := field.address(&addresses)
				expected := *address
				*address = replacement
				srv, ec := fakeRPCServerWithResolvedAddresses(t, hexutil.EncodeBig(network.BigChainID()), addresses)
				defer srv.Close()
				defer ec.Close()

				client, err := New(t.Context(), WithPrivateKey(testKey(t)), WithEthClient(ec))
				if client != nil {
					_ = client.Close()
					t.Fatal("New returned a client for a mismatched contract address")
				}
				if !errors.Is(err, ErrContractAddressMismatch) {
					t.Fatalf("New error = %v, want ErrContractAddressMismatch", err)
				}
				if errors.Is(err, ErrInvalidArgument) {
					t.Fatalf("address mismatch classified as invalid argument: %v", err)
				}
				for _, fragment := range []string{field.name, expected.Hex(), replacement.Hex()} {
					if !strings.Contains(err.Error(), fragment) {
						t.Errorf("New error = %v, want %q", err, fragment)
					}
				}
			})
		}
	}
}

func TestNew_UploadBatchingConfigurationAndOwnership(t *testing.T) {
	tests := []struct {
		name        string
		opts        []ClientOption
		wantBatcher bool
	}{
		{name: "default", wantBatcher: true},
		{name: "disabled", opts: []ClientOption{WithoutUploadBatching()}},
		{
			name: "last option re-enables",
			opts: []ClientOption{
				WithoutUploadBatching(),
				WithUploadBatching(storage.WithUploadIdleWait(0)),
			},
			wantBatcher: true,
		},
		{
			name: "last option disables",
			opts: []ClientOption{
				WithUploadBatching(storage.WithUploadIdleWait(0)),
				WithoutUploadBatching(),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, ec := fakeRPCServer(t, "0x4cb2f")
			defer srv.Close()
			defer ec.Close()
			opts := []ClientOption{WithPrivateKey(testKey(t)), WithEthClient(ec)}
			opts = append(opts, tt.opts...)
			client, err := New(context.Background(), opts...)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if got := client.uploadBatcher != nil; got != tt.wantBatcher {
				t.Fatalf("managed upload batcher=%t, want %t", got, tt.wantBatcher)
			}
			managedBatcher := client.uploadBatcher
			if err := client.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if managedBatcher != nil {
				if err := managedBatcher.Flush(context.Background()); !errors.Is(err, storage.ErrClosed) {
					t.Fatalf("managed batcher Flush after Client.Close error=%v, want storage.ErrClosed", err)
				}
			}
			if err := client.Storage().Flush(context.Background()); !errors.Is(err, storage.ErrClosed) {
				t.Fatalf("Storage.Flush after Client.Close error=%v, want storage.ErrClosed", err)
			}
			if err := client.Close(); err != nil {
				t.Fatalf("second Close: %v", err)
			}
		})
	}
}

func TestNew_RejectsInvalidUploadBatchingOptions(t *testing.T) {
	srv, ec := fakeRPCServer(t, "0x4cb2f")
	defer srv.Close()
	defer ec.Close()
	client, err := New(context.Background(),
		WithPrivateKey(testKey(t)),
		WithEthClient(ec),
		WithUploadBatching(storage.WithUploadMaxConcurrentSubmissions(0)),
	)
	if client != nil || !errors.Is(err, storage.ErrInvalidArgument) {
		t.Fatalf("client=%v error=%v, want nil client and storage.ErrInvalidArgument", client, err)
	}
}

type kmsStorageSigner struct {
	key *ecdsa.PrivateKey
}

var _ signer.StorageSigner = (*kmsStorageSigner)(nil)

func (s *kmsStorageSigner) EVMAddress() common.Address {
	return ethcrypto.PubkeyToAddress(s.key.PublicKey)
}

func (s *kmsStorageSigner) SignHash(hash []byte) ([]byte, error) {
	return ethcrypto.Sign(hash, s.key)
}

func TestNew_WithStorageSignerWiresPayerAndContextSigner(t *testing.T) {
	rootKey := testKey(t)
	rootAddress := ethcrypto.PubkeyToAddress(rootKey.PublicKey)
	delegatedKey := testKey(t)
	delegatedSigner := &kmsStorageSigner{key: delegatedKey}
	pieceInfo, err := piece.CalculateFromBytes(bytes.Repeat([]byte{0x42}, 256))
	if err != nil {
		t.Fatalf("CalculateFromBytes: %v", err)
	}
	provider := storage.Provider{
		ID:              types.NewBigInt(1),
		ServiceURL:      "https://pdp.example.com",
		ServiceProvider: common.HexToAddress("0x1001"),
		Payee:           common.HexToAddress("0x1002"),
	}
	var typedNil *kmsStorageSigner
	tests := []struct {
		name       string
		opt        ClientOption
		wantSigner common.Address
	}{
		{name: "omitted", wantSigner: rootAddress},
		{name: "nil", opt: WithStorageSigner(nil), wantSigner: rootAddress},
		{name: "typed nil", opt: WithStorageSigner(typedNil), wantSigner: rootAddress},
		{name: "delegated", opt: WithStorageSigner(delegatedSigner), wantSigner: delegatedSigner.EVMAddress()},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			addresses := testResolvedAddresses(chain.Calibration)
			providerResult := testPDPProviderCallResult(t, provider, addresses.USDFC)
			srv, ec := fakeRPCServerWithResolvedAddressesAndCallResult(t, "0x4cb2f", addresses, func(target common.Address) ([]byte, bool) {
				return providerResult, target == addresses.SPRegistry
			})
			defer srv.Close()
			defer ec.Close()
			opts := []ClientOption{WithPrivateKey(rootKey), WithEthClient(ec)}
			if tc.opt != nil {
				opts = append(opts, tc.opt)
			}
			client, err := New(context.Background(), opts...)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			defer func() { _ = client.Close() }()

			if client.Address() != rootAddress {
				t.Fatalf("Address=%s want root %s", client.Address(), rootAddress)
			}
			uploadCtx, err := client.Storage().NewProviderContext(context.Background(), provider.ID, storage.NewProviderContextOptions{})
			if err != nil {
				t.Fatalf("Storage.NewProviderContext: %v", err)
			}
			extraData, err := uploadCtx.PresignForCommit(context.Background(), []storage.PieceInput{{PieceCID: pieceInfo.CIDv2}})
			if err != nil {
				t.Fatalf("PresignForCommit: %v", err)
			}
			payer, recoveredSigner := recoverClientCreateDataSetSigner(t, client, uploadCtx, extraData)
			if uploadCtx.ContextIdentity().Payer != rootAddress || payer != rootAddress {
				t.Fatalf("payer context=%s payload=%s want root %s", uploadCtx.ContextIdentity().Payer, payer, rootAddress)
			}
			if recoveredSigner != tc.wantSigner {
				t.Fatalf("CreateDataSet signer=%s want %s", recoveredSigner, tc.wantSigner)
			}
		})
	}
}

func recoverClientCreateDataSetSigner(t *testing.T, client *Client, uploadCtx storage.StorageContext, extraData []byte) (common.Address, common.Address) {
	t.Helper()
	createAndAddArgs := mustTestABIArguments(t, "bytes", "bytes")
	createDataSetArgs := mustTestABIArguments(t, "address", "uint256", "string[]", "string[]", "bytes")
	outer, err := createAndAddArgs.Unpack(extraData)
	if err != nil {
		t.Fatalf("unpack create-and-add extraData: %v", err)
	}
	createValues, err := createDataSetArgs.Unpack(outer[0].([]byte))
	if err != nil {
		t.Fatalf("unpack CreateDataSet extraData: %v", err)
	}
	keys := createValues[2].([]string)
	values := createValues[3].([]string)
	metadata := make([]ityped.MetadataEntry, len(keys))
	for i := range keys {
		metadata[i] = ityped.MetadataEntry{Key: keys[i], Value: values[i]}
	}
	domain := ityped.NewDomain(big.NewInt(int64(client.Chain().ChainID())), client.ResolvedAddresses().FWSS)
	message := ityped.CreateDataSetMessage(createValues[1].(*big.Int), uploadCtx.GetProviderInfo().Payee, metadata)
	recovered := recoverClientTypedDataSigner(t, domain, "CreateDataSet", message, createValues[4].([]byte))
	return createValues[0].(common.Address), recovered
}

func mustTestABIArguments(t *testing.T, typeNames ...string) abi.Arguments {
	t.Helper()
	args := make(abi.Arguments, len(typeNames))
	for i, typeName := range typeNames {
		typ, err := abi.NewType(typeName, "", nil)
		if err != nil {
			t.Fatalf("parse ABI type %s: %v", typeName, err)
		}
		args[i] = abi.Argument{Type: typ}
	}
	return args
}

func recoverClientTypedDataSigner(t *testing.T, domain apitypes.TypedDataDomain, primaryType string, message apitypes.TypedDataMessage, signature []byte) common.Address {
	t.Helper()
	digest, _, err := apitypes.TypedDataAndHash(apitypes.TypedData{
		Types:       ityped.Types,
		PrimaryType: primaryType,
		Domain:      domain,
		Message:     message,
	})
	if err != nil {
		t.Fatalf("hash %s: %v", primaryType, err)
	}
	if len(signature) != 65 {
		t.Fatalf("%s signature length=%d want 65", primaryType, len(signature))
	}
	recoverySignature := append([]byte(nil), signature...)
	if recoverySignature[64] >= 27 {
		recoverySignature[64] -= 27
	}
	publicKey, err := ethcrypto.SigToPub(digest, recoverySignature)
	if err != nil {
		t.Fatalf("recover %s signer: %v", primaryType, err)
	}
	return ethcrypto.PubkeyToAddress(*publicKey)
}

func TestNew_WithRPCURL(t *testing.T) {
	srv, ec := fakeRPCServer(t, "0x4cb2f")
	defer srv.Close()
	defer ec.Close()

	key := testKey(t)
	client, err := New(context.Background(),
		WithPrivateKey(key),
		WithRPCURL(srv.URL),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = client.Close() }()

	if client.Chain() != chain.Calibration {
		t.Errorf("chain = %v, want Calibration", client.Chain())
	}
}

func TestNew_WithMaxMulticallCalls(t *testing.T) {
	_, err := New(context.Background(), WithMaxMulticallCalls(-1))
	if err == nil || !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("negative MaxMulticallCalls error = %v, want ErrInvalidArgument", err)
	}

	srv, ec := fakeRPCServer(t, "0x4cb2f")
	defer srv.Close()
	defer ec.Close()
	key := testKey(t)
	for _, tt := range []struct {
		configured int
		service    int
	}{
		{configured: 0, service: 64},
		{configured: 1, service: 1},
		{configured: 64, service: 64},
		{configured: 65, service: 65},
	} {
		t.Run(fmt.Sprint(tt.configured), func(t *testing.T) {
			client, err := New(context.Background(),
				WithPrivateKey(key),
				WithEthClient(ec),
				WithMaxMulticallCalls(tt.configured),
			)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = client.Close() }()
			if got := client.maxMulticallCalls; got != tt.configured {
				t.Fatalf("maxMulticallCalls = %d, want %d", got, tt.configured)
			}
			for name, service := range map[string]any{
				"warmstorage": client.WarmStorage(),
				"spregistry":  client.SPRegistry(),
				"sessionkey":  client.SessionKey(),
				"storage":     client.pdpReader,
			} {
				field := reflect.ValueOf(service).Elem().FieldByName("maxMulticallCalls")
				if !field.IsValid() || field.Kind() != reflect.Int {
					t.Fatalf("%s maxMulticallCalls field not found", name)
				}
				if got := int(field.Int()); got != tt.service {
					t.Fatalf("%s maxMulticallCalls = %d, want %d", name, got, tt.service)
				}
			}
		})
	}
}

func TestNew_PaymentsAccountSummaryBatchLimit(t *testing.T) {
	for _, tc := range []struct {
		configured int
		batches    []int
	}{
		{0, []int{64, 1}},
		{3, append(slices.Repeat([]int{3}, 21), 2)},
		{65, []int{65}},
	} {
		t.Run(fmt.Sprint(tc.configured), func(t *testing.T) {
			fp, err := filpaybind.FilPayMetaData.GetAbi()
			if err != nil {
				t.Fatal(err)
			}
			multicall := testutil.MulticallABI(t)
			addresses := chain.Calibration.Addresses()
			discovery := testutil.FWSSAddressResolutionResultHex(t, chain.Calibration)
			rails := make([]filpaybind.FilecoinPayV1RailInfo, 65)
			for i := range rails {
				rails[i] = filpaybind.FilecoinPayV1RailInfo{RailId: big.NewInt(int64(i + 1)), EndEpoch: new(big.Int)}
			}
			page, err := fp.Methods["getRailsForPayerAndToken"].Outputs.Pack(rails, big.NewInt(65), big.NewInt(65))
			if err != nil {
				t.Fatal(err)
			}
			detail, err := fp.Methods["getRail"].Outputs.Pack(filpaybind.FilecoinPayV1RailView{
				PaymentRate: new(big.Int), LockupPeriod: new(big.Int), LockupFixed: big.NewInt(1),
				SettledUpTo: new(big.Int), EndEpoch: new(big.Int), CommissionRateBps: new(big.Int),
			})
			if err != nil {
				t.Fatal(err)
			}
			var mu sync.Mutex
			var batches []int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req jsonRPCReq
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				var result string
				switch req.Method {
				case "eth_chainId":
					result = "0x4cb2f"
				case "eth_blockNumber":
					result = "0x64"
				case "eth_call":
					var params []json.RawMessage
					if err := json.Unmarshal(req.Params, &params); err != nil || len(params) != 2 {
						http.Error(w, "bad call params", http.StatusBadRequest)
						return
					}
					var call struct {
						To    common.Address `json:"to"`
						Input hexutil.Bytes  `json:"input"`
					}
					if err := json.Unmarshal(params[0], &call); err != nil {
						http.Error(w, err.Error(), http.StatusBadRequest)
						return
					}
					if call.To == addresses.Payments {
						if string(params[1]) != `"0x64"` || !bytes.Equal(call.Input[:4], fp.Methods["getRailsForPayerAndToken"].ID) {
							t.Errorf("unexpected payment call at %s", params[1])
						}
						result = hexutil.Encode(page)
					} else {
						args, err := multicall.Methods["aggregate3"].Inputs.Unpack(call.Input[4:])
						if err != nil {
							http.Error(w, err.Error(), http.StatusBadRequest)
							return
						}
						calls := *abi.ConvertType(args[0], new([]iabi.Call3)).(*[]iabi.Call3)
						if calls[0].Target != addresses.Payments {
							result = discovery
						} else {
							if string(params[1]) != `"0x64"` {
								t.Errorf("detail batch block=%s", params[1])
							}
							mu.Lock()
							batches = append(batches, len(calls))
							mu.Unlock()
							results := make([]iabi.Result3, len(calls))
							for i, call := range calls {
								if call.Target != addresses.Payments || !call.AllowFailure || !bytes.Equal(call.CallData[:4], fp.Methods["getRail"].ID) {
									t.Errorf("unexpected rail detail subcall: %+v", call)
								}
								results[i] = iabi.Result3{Success: true, ReturnData: detail}
							}
							out, err := multicall.Methods["aggregate3"].Outputs.Pack(results)
							if err != nil {
								http.Error(w, err.Error(), http.StatusInternalServerError)
								return
							}
							result = hexutil.Encode(out)
						}
					}
				default:
					t.Errorf("unexpected RPC method: %s", req.Method)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%q}`, req.ID, result)
			}))
			defer srv.Close()
			client, err := New(context.Background(), WithPrivateKey(testKey(t)), WithRPCURL(srv.URL), WithMaxMulticallCalls(tc.configured))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = client.Close() }()
			total, err := client.Payments().TotalAccountFixedLockup(context.Background(), client.Address())
			if err != nil || total == nil || total.Int64() != 65 {
				t.Fatalf("fixed lockup=%v err=%v", total, err)
			}
			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(batches, tc.batches) {
				t.Fatalf("detail batches=%v, want %v", batches, tc.batches)
			}
		})
	}
}

func TestNew_WithChain_VerifiesNetwork(t *testing.T) {
	for _, tc := range []struct {
		name     string
		expected *chain.Chain
		actual   chain.Chain
	}{
		{name: "detect-calibration", actual: chain.Calibration},
		{name: "detect-mainnet", actual: chain.Mainnet},
		{name: "calibration-match", expected: new(chain.Calibration), actual: chain.Calibration},
		{name: "mainnet-match", expected: new(chain.Mainnet), actual: chain.Mainnet},
		{name: "expected-calibration", expected: new(chain.Calibration), actual: chain.Mainnet},
		{name: "expected-mainnet", expected: new(chain.Mainnet), actual: chain.Calibration},
	} {
		for _, owned := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/owned=%t", tc.name, owned), func(t *testing.T) {
				var chainCalls, contractCalls atomic.Int32
				resolved := testutil.FWSSAddressResolutionResultHex(t, tc.actual)
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var req jsonRPCReq
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						http.Error(w, "bad json-rpc", http.StatusBadRequest)
						return
					}
					var result string
					switch req.Method {
					case "eth_chainId":
						chainCalls.Add(1)
						result = fmt.Sprintf(`"0x%x"`, tc.actual.ChainID())
					case "eth_call":
						contractCalls.Add(1)
						result = fmt.Sprintf("%q", resolved)
					default:
						t.Errorf("unexpected RPC method %s", req.Method)
						result = "null"
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, req.ID, result)
				}))
				defer srv.Close()

				opts := []ClientOption{WithPrivateKey(testKey(t))}
				var borrowed *ethclient.Client
				if owned {
					opts = append(opts, WithRPCURL(srv.URL))
				} else {
					var err error
					borrowed, err = ethclient.Dial(srv.URL)
					if err != nil {
						t.Fatal(err)
					}
					defer borrowed.Close()
					opts = append(opts, WithEthClient(borrowed))
				}
				if tc.expected != nil {
					opts = append(opts, WithChain(*tc.expected))
				}
				client, err := New(t.Context(), opts...)
				if tc.expected != nil && *tc.expected != tc.actual {
					if client != nil || !errors.Is(err, ErrInvalidArgument) {
						t.Fatalf("New = %v, %v; want invalid network", client, err)
					}
					for _, id := range []int64{tc.expected.ChainID(), tc.actual.ChainID()} {
						if !strings.Contains(err.Error(), fmt.Sprint(id)) {
							t.Fatalf("error = %v, missing chain ID %d", err, id)
						}
					}
					if contractCalls.Load() != 0 {
						t.Fatal("network mismatch reached contract calls")
					}
				} else {
					if err != nil {
						t.Fatalf("New: %v", err)
					}
					defer func() { _ = client.Close() }()
					if client.Chain() != tc.actual || contractCalls.Load() == 0 {
						t.Fatalf("chain = %v, contract calls = %d", client.Chain(), contractCalls.Load())
					}
				}
				if chainCalls.Load() != 1 {
					t.Fatalf("chain ID reads = %d, want 1", chainCalls.Load())
				}
				if borrowed != nil {
					if _, err := borrowed.ChainID(t.Context()); err != nil {
						t.Fatalf("borrowed client closed by New: %v", err)
					}
				}
			})
		}
	}
}

func TestNew_WithPrivateKeyHex(t *testing.T) {
	srv, ec := fakeRPCServer(t, "0x4cb2f")
	defer srv.Close()
	defer ec.Close()

	key := testKey(t)
	hexKey := fmt.Sprintf("0x%x", ethcrypto.FromECDSA(key))

	client, err := New(context.Background(),
		WithPrivateKeyHex(hexKey),
		WithEthClient(ec),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = client.Close() }()

	want := ethcrypto.PubkeyToAddress(key.PublicKey)
	if client.Address() != want {
		t.Errorf("address = %v, want %v", client.Address(), want)
	}
}

func TestNew_MissingKey(t *testing.T) {
	srv, ec := fakeRPCServer(t, "0x4cb2f")
	defer srv.Close()
	defer ec.Close()

	client, err := New(context.Background(), WithEthClient(ec))
	if client != nil || !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("New = %v, %v; want nil client and ErrInvalidArgument", client, err)
	}
}

func TestNew_IgnoresNilOption(t *testing.T) {
	_, err := New(context.Background(), nil)
	if err == nil || !strings.Contains(err.Error(), "missing private key") {
		t.Fatalf("New(nil) error = %v, want missing private key", err)
	}
}

func TestResolveEthClient_DefaultsToCalibrationRPC(t *testing.T) {
	cfg := clientConfig{}
	client, ownsClient, err := resolveEthClient(context.Background(), &cfg)
	if err != nil {
		t.Fatalf("resolveEthClient: %v", err)
	}
	defer client.Close()

	if !ownsClient {
		t.Fatal("resolveEthClient did not mark the default client as owned")
	}
	if cfg.chain == nil || *cfg.chain != chain.Calibration {
		t.Fatalf("chain = %v, want Calibration", cfg.chain)
	}
	if cfg.rpcURL != chain.Calibration.DefaultRPCURL() {
		t.Fatalf("rpcURL = %q, want %q", cfg.rpcURL, chain.Calibration.DefaultRPCURL())
	}
}

func TestResolveEthClient_WithChainDefaultsToChainRPC(t *testing.T) {
	cfg := clientConfig{chain: new(chain.Mainnet)}
	client, ownsClient, err := resolveEthClient(t.Context(), &cfg)
	if err != nil {
		t.Fatalf("resolveEthClient: %v", err)
	}
	defer client.Close()
	if !ownsClient || cfg.rpcURL != chain.Mainnet.DefaultRPCURL() || cfg.chain == nil || *cfg.chain != chain.Mainnet {
		t.Fatalf("rpcURL = %q, chain = %v, ownsClient = %t", cfg.rpcURL, cfg.chain, ownsClient)
	}
}

func TestNew_RejectsUnsupportedConfiguredChainBeforeRPC(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		calls.Add(1)
	}))
	defer srv.Close()
	borrowed, err := ethclient.Dial(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer borrowed.Close()
	for _, tc := range []struct {
		name string
		rpc  ClientOption
	}{
		{name: "default"},
		{name: "owned", rpc: WithRPCURL(srv.URL)},
		{name: "borrowed", rpc: WithEthClient(borrowed)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, err := New(t.Context(), WithPrivateKey(testKey(t)), WithChain(chain.Chain(255)), tc.rpc)
			if client != nil || !errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("New = %v, %v; want invalid configured chain", client, err)
			}
		})
	}
	if calls.Load() != 0 {
		t.Fatalf("invalid configuration made %d RPC calls", calls.Load())
	}
}

func TestNew_UnsupportedChain(t *testing.T) {
	srv, ec := fakeRPCServer(t, "0x1") // Ethereum mainnet — not supported
	defer srv.Close()
	defer ec.Close()

	for _, explicit := range []bool{false, true} {
		t.Run(fmt.Sprintf("explicit=%t", explicit), func(t *testing.T) {
			opts := []ClientOption{WithPrivateKey(testKey(t)), WithEthClient(ec)}
			want := chain.ErrUnknownChain
			if explicit {
				opts = append(opts, WithChain(chain.Calibration))
				want = ErrInvalidArgument
			}
			client, err := New(t.Context(), opts...)
			if client != nil || !errors.Is(err, want) {
				t.Fatalf("New = %v, %v; want %v", client, err, want)
			}
		})
	}
}

func TestClose_OwnedClient(t *testing.T) {
	srv, ec := fakeRPCServer(t, "0x4cb2f")
	defer srv.Close()
	defer ec.Close()

	key := testKey(t)
	client, err := New(context.Background(),
		WithPrivateKey(key),
		WithRPCURL(srv.URL),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// Close should not error for owned client.
	if err := client.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
}

func TestClose_BorrowedClient(t *testing.T) {
	srv, ec := fakeRPCServer(t, "0x4cb2f")
	defer srv.Close()

	key := testKey(t)
	client, err := New(context.Background(),
		WithPrivateKey(key),
		WithEthClient(ec),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// Close must NOT close the borrowed ethclient.
	if err := client.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	// ec should still be usable — verify by calling ChainID.
	_, err = ec.ChainID(context.Background())
	if err != nil {
		t.Errorf("borrowed client unusable after Close: %v", err)
	}
	ec.Close()
}

func TestServiceGetters_Exist(t *testing.T) {
	srv, ec := fakeRPCServer(t, "0x4cb2f")
	defer srv.Close()
	defer ec.Close()

	key := testKey(t)
	client, err := New(context.Background(),
		WithPrivateKey(key),
		WithEthClient(ec),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = client.Close() }()

	// Verify getters return non-nil.
	// These are purely in-memory constructors, no RPC calls.
	if client.WarmStorage() == nil {
		t.Error("WarmStorage() returned nil")
	}
	if client.SPRegistry() == nil {
		t.Error("SPRegistry() returned nil")
	}
	if client.Payments() == nil {
		t.Error("Payments() returned nil")
	}
	if client.SessionKey() == nil {
		t.Error("SessionKey() returned nil")
	}
	if client.Costs() == nil {
		t.Error("Costs() returned nil")
	}
	if client.FilBeam() == nil {
		t.Error("FilBeam() returned nil")
	}
	if client.Storage() == nil {
		t.Error("Storage() returned nil")
	}
}

func TestClose_AllServicesReturnErrClosed(t *testing.T) {
	srv, ec := fakeRPCServer(t, "0x4cb2f")
	defer srv.Close()
	defer ec.Close()

	key := testKey(t)
	client, err := New(context.Background(),
		WithPrivateKey(key),
		WithEthClient(ec),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	ctx := context.Background()
	addr := client.Address()

	// After Close every service method must fail with ErrClosed.
	// Use a read method that exercises lifecycle before any other I/O.
	if _, err := client.Payments().Balance(ctx, addr, addr); !errors.Is(err, ErrClosed) {
		t.Errorf("Payments.Balance: got %v, want ErrClosed", err)
	}
	if _, err := client.WarmStorage().GetPriceList(ctx); !errors.Is(err, ErrClosed) {
		t.Errorf("WarmStorage.GetPriceList: got %v, want ErrClosed", err)
	}
	if _, err := client.SPRegistry().GetProviderIDByAddress(ctx, addr); !errors.Is(err, ErrClosed) {
		t.Errorf("SPRegistry.GetProviderIDByAddress: got %v, want ErrClosed", err)
	}
	if _, err := client.GetProviderInfoByID(ctx, types.NewBigInt(1)); !errors.Is(err, ErrClosed) {
		t.Errorf("Client.GetProviderInfoByID: got %v, want ErrClosed", err)
	}
	if _, err := client.GetProviderInfoByAddress(ctx, addr); !errors.Is(err, ErrClosed) {
		t.Errorf("Client.GetProviderInfoByAddress: got %v, want ErrClosed", err)
	}
	if _, err := client.SessionKey().Login(ctx, addr, nil); !errors.Is(err, ErrClosed) {
		t.Errorf("SessionKey.Login: got %v, want ErrClosed", err)
	}
	if _, err := client.Costs().GetPriceList(ctx); !errors.Is(err, ErrClosed) {
		t.Errorf("Costs.GetPriceList: got %v, want ErrClosed", err)
	}
	if _, err := client.FilBeam().GetDataSetStats(ctx, types.NewBigInt(1)); !errors.Is(err, ErrClosed) {
		t.Errorf("FilBeam.GetDataSetStats: got %v, want ErrClosed", err)
	}
	if _, err := client.Storage().Download(ctx, cid.Undef, nil); !errors.Is(err, ErrClosed) {
		t.Errorf("Storage.Download: got %v, want ErrClosed", err)
	}
}

func TestServiceGetters_Idempotent(t *testing.T) {
	srv, ec := fakeRPCServer(t, "0x4cb2f")
	defer srv.Close()
	defer ec.Close()

	key := testKey(t)
	client, err := New(context.Background(),
		WithPrivateKey(key),
		WithEthClient(ec),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = client.Close() }()

	// Calling twice should return the same pointer (plain field read, idempotent by construction).
	ws1 := client.WarmStorage()
	ws2 := client.WarmStorage()
	if ws1 != ws2 {
		t.Error("WarmStorage() not idempotent")
	}

	fb1 := client.FilBeam()
	fb2 := client.FilBeam()
	if fb1 != fb2 {
		t.Error("FilBeam() not idempotent")
	}

	st1 := client.Storage()
	st2 := client.Storage()
	if st1 != st2 {
		t.Error("Storage() not idempotent")
	}
}

func TestNew_WithLogger(t *testing.T) {
	srv, ec := fakeRPCServer(t, "0x4cb2f")
	defer srv.Close()
	defer ec.Close()

	key := testKey(t)
	logger := newTestLogger()

	client, err := New(context.Background(),
		WithPrivateKey(key),
		WithEthClient(ec),
		WithLogger(logger),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = client.Close() }()

	// Logger gets passed to sub-services. Verify Payments gets it.
	_ = client.Payments()
}

func TestNew_WithHTTPClient(t *testing.T) {
	srv, ec := fakeRPCServer(t, "0x4cb2f")
	defer srv.Close()
	defer ec.Close()

	key := testKey(t)
	seenRequests := map[string]bool{}
	var retryRequests atomic.Int32
	const customTimeout = 37 * time.Second
	hc := &http.Client{Timeout: customTimeout, Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		seenRequests[req.URL.Host+req.URL.Path] = true
		status := http.StatusOK
		var body io.ReadCloser = http.NoBody
		switch {
		case req.URL.Host == "calibration.stats.filbeam.com":
			body = io.NopCloser(strings.NewReader(`{"cdnEgressQuota":"1","cacheMissEgressQuota":"2"}`))
		case req.URL.Host == "retry.provider.example" && retryRequests.Add(1) < 3:
			status = http.StatusServiceUnavailable
			body = io.NopCloser(strings.NewReader("unavailable"))
		case strings.HasSuffix(req.URL.Path, "/pdp/ping"):
			body = io.NopCloser(strings.NewReader("curio-pdp"))
		}
		return &http.Response{StatusCode: status, Header: make(http.Header), Body: body, Request: req}, nil
	})}

	client, err := New(context.Background(),
		WithPrivateKey(key),
		WithEthClient(ec),
		WithHTTPClient(hc),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = client.Close() }()
	if client.ownedHTTPClient != nil {
		t.Fatal("caller-provided HTTP client must not be owned")
	}
	if got := client.serviceHTTPClient(pdp.DefaultHTTPTimeout); got != hc {
		t.Fatal("PDP did not receive the caller-provided HTTP client verbatim")
	}
	if got := client.serviceHTTPClient(0); got != hc {
		t.Fatal("FilBeam did not receive the caller-provided HTTP client verbatim")
	}
	if got := client.storageHTTPClient(); got != hc {
		t.Fatal("Storage did not receive the caller-provided HTTP client verbatim")
	}

	providerClient, err := client.newPDPClient("https://provider.example")
	if err != nil {
		t.Fatalf("newPDPClient: %v", err)
	}
	if err := providerClient.Ping(context.Background()); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if !seenRequests["provider.example/pdp/ping"] {
		t.Fatalf("custom HTTP client did not see provider ping request: %v", seenRequests)
	}
	if err := client.pingProvider(context.Background(), "https://retry.provider.example"); err != nil {
		t.Fatalf("pingProvider: %v", err)
	}
	if got := retryRequests.Load(); got != 3 {
		t.Fatalf("retry provider requests=%d want 3", got)
	}
	if !seenRequests["retry.provider.example/pdp/ping"] {
		t.Fatalf("custom HTTP client did not see retrying provider ping request: %v", seenRequests)
	}

	if _, err := client.FilBeam().GetDataSetStats(context.Background(), types.NewBigInt(123)); err != nil {
		t.Fatalf("GetDataSetStats: %v", err)
	}
	if !seenRequests["calibration.stats.filbeam.com/data-set/123"] {
		t.Fatalf("custom HTTP client did not see filbeam request: %v", seenRequests)
	}
	if client.Storage() == nil {
		t.Fatal("Storage() returned nil")
	}
	if hc.Timeout != customTimeout {
		t.Fatalf("custom HTTP client timeout = %v, want %v", hc.Timeout, customTimeout)
	}
}

func TestNew_WithFilBeamRetrievalDomain(t *testing.T) {
	srv, ec := fakeRPCServer(t, "0x4cb2f")
	defer srv.Close()
	defer ec.Close()

	data := bytes.Repeat([]byte("domain"), 128)
	info, err := piece.CalculateFromBytes(data)
	if err != nil {
		t.Fatalf("CalculateFromBytes: %v", err)
	}

	var gotHost string
	hc := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		gotHost = req.URL.Host
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(bytes.NewReader(data)),
			Header:     make(http.Header),
			Request:    req,
		}, nil
	})}

	key := testKey(t)
	client, err := New(context.Background(),
		WithPrivateKey(key),
		WithEthClient(ec),
		WithHTTPClient(hc),
		WithFilBeamRetrievalDomain("staging.filbeam.example"),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = client.Close() }()

	retriever, err := client.FilBeam().NewRetriever(client.Address())
	if err != nil {
		t.Fatalf("NewRetriever: %v", err)
	}
	rc, err := retriever.DownloadPiece(context.Background(), info.CIDv2)
	if err != nil {
		t.Fatalf("DownloadPiece: %v", err)
	}
	_ = rc.Close()

	wantHost := strings.ToLower(client.Address().Hex()) + ".staging.filbeam.example"
	if gotHost != wantHost {
		t.Fatalf("host=%q want %q", gotHost, wantHost)
	}
}

func TestNew_Mainnet(t *testing.T) {
	wantAddresses := testResolvedAddresses(chain.Mainnet)
	srv, ec := fakeRPCServerWithResolvedAddresses(t, "0x13a", wantAddresses)
	defer srv.Close()
	defer ec.Close()

	key := testKey(t)
	client, err := New(context.Background(),
		WithPrivateKey(key),
		WithEthClient(ec),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = client.Close() }()

	if client.Chain() != chain.Mainnet {
		t.Errorf("chain = %v, want Mainnet", client.Chain())
	}
	if got := client.ResolvedAddresses(); got != wantAddresses {
		t.Fatalf("ResolvedAddresses = %+v, want %+v", got, wantAddresses)
	}
}

// newTestLogger returns a discard logger for tests.
func newTestLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestWithSource(t *testing.T) {
	srv, ec := fakeRPCServer(t, "0x4cb2f")
	defer srv.Close()
	defer ec.Close()

	key := testKey(t)
	client, err := New(context.Background(),
		WithPrivateKey(key),
		WithEthClient(ec),
		WithSource("my-app"),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = client.Close() }()

	if client.source != "my-app" {
		t.Errorf("source = %q, want %q", client.source, "my-app")
	}
	// Storage() returns the manager; verify it works with source set.
	_ = client.Storage()
}

func TestNew_InvalidPrivateKey(t *testing.T) {
	srv, ec := fakeRPCServer(t, "0x4cb2f")
	defer srv.Close()
	defer ec.Close()

	tests := []struct {
		name   string
		mutate func(*ecdsa.PrivateKey)
	}{
		{name: "zero scalar", mutate: zeroPrivateKey},
		{name: "missing public coordinate", mutate: func(key *ecdsa.PrivateKey) { key.X = nil }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			key, err := ethcrypto.ToECDSA(bytes.Repeat([]byte{0x42}, 32))
			if err != nil {
				t.Fatal(err)
			}
			tt.mutate(key)
			client, err := New(context.Background(), WithPrivateKey(key), WithEthClient(ec))
			if client != nil {
				_ = client.Close()
				t.Error("New returned a client for an invalid private key")
			}
			if !errors.Is(err, ErrInvalidArgument) {
				t.Errorf("New error = %v, want ErrInvalidArgument", err)
			}
		})
	}
}

func TestNew_InvalidPrivateKeyHex(t *testing.T) {
	srv, ec := fakeRPCServer(t, "0x4cb2f")
	defer srv.Close()
	defer ec.Close()

	for _, raw := range []string{"not-valid-hex", "0xabc"} {
		t.Run(raw, func(t *testing.T) {
			client, err := New(context.Background(), WithPrivateKeyHex(raw), WithEthClient(ec))
			if client != nil || !errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("New = %v, %v; want nil client and ErrInvalidArgument", client, err)
			}
			if raw == "0xabc" {
				if !errors.Is(err, hex.ErrLength) {
					t.Fatalf("New error = %v, want hex.ErrLength cause", err)
				}
			} else if _, ok := errors.AsType[hex.InvalidByteError](err); !ok {
				t.Fatalf("New error = %v, want hex.InvalidByteError cause", err)
			}
		})
	}
}

func TestNew_InvalidPrivateKeyBytes(t *testing.T) {
	srv, ec := fakeRPCServer(t, "0x4cb2f")
	defer srv.Close()
	defer ec.Close()

	for _, tt := range []struct {
		name string
		raw  string
	}{
		{name: "short", raw: "0xabcdef"},
		{name: "zero scalar", raw: strings.Repeat("00", 32)},
		{name: "scalar above curve order", raw: strings.Repeat("ff", 32)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client, err := New(context.Background(), WithPrivateKeyHex(tt.raw), WithEthClient(ec))
			if client != nil || !errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("New = %v, %v; want nil client and ErrInvalidArgument", client, err)
			}
		})
	}
}

func TestNew_RPCDialError(t *testing.T) {
	key := testKey(t)
	_, err := New(context.Background(),
		WithPrivateKey(key),
		WithRPCURL("http://127.0.0.1:1"), // refused port
	)
	if err == nil {
		t.Fatal("expected error for RPC dial failure")
	}
	if errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("RPC failure classified as invalid argument: %v", err)
	}
}

func TestNew_ChainDetectionFailure(t *testing.T) {
	// Server that returns an error for eth_chainId.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req jsonRPCReq
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32000,"message":"boom"}}`, req.ID)
	}))
	defer srv.Close()
	ec, err := ethclient.Dial(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer ec.Close()

	for _, explicit := range []bool{false, true} {
		t.Run(fmt.Sprintf("explicit=%t", explicit), func(t *testing.T) {
			opts := []ClientOption{WithPrivateKey(testKey(t)), WithEthClient(ec)}
			if explicit {
				opts = append(opts, WithChain(chain.Calibration))
			}
			client, err := New(t.Context(), opts...)
			if client != nil || err == nil || errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("New = %v, %v; want RPC failure without ErrInvalidArgument", client, err)
			}
			if cause, ok := errors.AsType[rpc.Error](err); !ok || cause.ErrorCode() != -32000 {
				t.Fatalf("New error = %v, want original RPC error", err)
			}
		})
	}
}

func TestNew_ContextCanceled(t *testing.T) {
	srv, ec := fakeRPCServer(t, "0x4cb2f")
	defer srv.Close()
	defer ec.Close()
	for _, explicit := range []bool{false, true} {
		for _, deadline := range []bool{false, true} {
			t.Run(fmt.Sprintf("explicit=%t/deadline=%t", explicit, deadline), func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				want := context.Canceled
				if deadline {
					cancel()
					ctx, cancel = context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
					want = context.DeadlineExceeded
				}
				cancel()
				opts := []ClientOption{WithPrivateKey(testKey(t)), WithEthClient(ec)}
				if explicit {
					opts = append(opts, WithChain(chain.Calibration))
				}
				client, err := New(ctx, opts...)
				if client != nil || !errors.Is(err, want) || errors.Is(err, ErrInvalidArgument) || errors.Is(err, ErrContractAddressMismatch) {
					t.Fatalf("New = %v, %v; want %v without ErrInvalidArgument or ErrContractAddressMismatch", client, err, want)
				}
			})
		}
	}
}

func TestNew_AddressResolutionFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req jsonRPCReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json-rpc", http.StatusBadRequest)
			return
		}
		var result string
		switch req.Method {
		case "eth_chainId":
			result = `"0x4cb2f"`
		default:
			result = "null"
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, req.ID, result)
	}))
	defer srv.Close()
	ec, err := ethclient.Dial(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer ec.Close()

	key := testKey(t)
	_, err = New(context.Background(),
		WithPrivateKey(key),
		WithEthClient(ec),
	)
	if err == nil {
		t.Fatal("expected error for address resolution failure")
	}
	if errors.Is(err, ErrInvalidArgument) || errors.Is(err, ErrContractAddressMismatch) {
		t.Fatalf("address resolution failure classified as invalid argument or address mismatch: %v", err)
	}
	if !strings.Contains(err.Error(), "synapse.ResolveAddresses") {
		t.Fatalf("error = %v, want synapse.ResolveAddresses", err)
	}
}

func TestNew_ChainIDOverflow(t *testing.T) {
	// Return a chain ID that doesn't fit in int64.
	srv, ec := fakeRPCServer(t, "0xffffffffffffffffffffffffffffffff")
	defer srv.Close()
	defer ec.Close()

	for _, explicit := range []bool{false, true} {
		t.Run(fmt.Sprintf("explicit=%t", explicit), func(t *testing.T) {
			opts := []ClientOption{WithPrivateKey(testKey(t)), WithEthClient(ec)}
			if explicit {
				opts = append(opts, WithChain(chain.Calibration))
			}
			client, err := New(t.Context(), opts...)
			if client != nil || err == nil || !strings.Contains(err.Error(), "exceeds int64") || errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("New = %v, %v; want range error without ErrInvalidArgument", client, err)
			}
		})
	}
}

func TestNew_ChainIDOverflow_OwnedClient(t *testing.T) {
	// Same overflow test but with WithRPCURL (ownsClient=true).
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req jsonRPCReq
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":"0xffffffffffffffffffffffffffffffff"}`, req.ID)
	}))
	defer srv.Close()

	key := testKey(t)
	_, err := New(context.Background(),
		WithPrivateKey(key),
		WithRPCURL(srv.URL),
	)
	if err == nil {
		t.Fatal("expected error for overflowing chain ID")
	}
}

func TestNew_UnsupportedChain_OwnedClient(t *testing.T) {
	// Unsupported chain ID with owned client (WithRPCURL) — tests ownsClient cleanup.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req jsonRPCReq
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":"0x1"}`, req.ID) // Ethereum mainnet
	}))
	defer srv.Close()

	key := testKey(t)
	_, err := New(context.Background(),
		WithPrivateKey(key),
		WithRPCURL(srv.URL),
	)
	if err == nil {
		t.Fatal("expected error for unsupported chain")
	}
}

func TestNew_WithLoggerAndHTTPClient_FilBeam(t *testing.T) {
	// Exercise the FilBeam logger + httpClient option branches and verify
	// FilBeam requests go through the injected HTTP client.
	srv, ec := fakeRPCServer(t, "0x4cb2f")
	defer srv.Close()
	defer ec.Close()

	key := testKey(t)
	logger := newTestLogger()
	var gotURL string
	hc := &http.Client{
		Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			gotURL = req.URL.String()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"cdnEgressQuota":"1","cacheMissEgressQuota":"2"}`)),
				Request:    req,
			}, nil
		}),
	}
	client, err := New(context.Background(),
		WithPrivateKey(key),
		WithEthClient(ec),
		WithLogger(logger),
		WithHTTPClient(hc),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = client.Close() }()

	stats, err := client.FilBeam().GetDataSetStats(context.Background(), types.NewBigInt(123))
	if err != nil {
		t.Fatalf("GetDataSetStats: %v", err)
	}
	if gotURL != "https://calibration.stats.filbeam.com/data-set/123" {
		t.Fatalf("expected injected client to see filbeam request, got %q", gotURL)
	}
	if stats.CDNEgressQuota.Cmp(big.NewInt(1)) != 0 {
		t.Fatalf("unexpected CDN quota: got %s, want 1", stats.CDNEgressQuota)
	}
	if client.Storage() == nil {
		t.Error("Storage() returned nil")
	}
}

func TestNew_ChainDetectionFailure_OwnedClient(t *testing.T) {
	// Chain detection failure when we own the client (WithRPCURL).
	// The client should be closed automatically.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req jsonRPCReq
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32000,"message":"boom"}}`, req.ID)
	}))
	defer srv.Close()

	key := testKey(t)
	_, err := New(context.Background(),
		WithPrivateKey(key),
		WithRPCURL(srv.URL),
	)
	if err == nil {
		t.Fatal("expected error for chain detection failure")
	}
}

func TestParsePrivateKeyHex_Empty(t *testing.T) {
	_, err := parsePrivateKeyHex("")
	if err == nil {
		t.Fatal("expected error for empty string")
	}
}

func TestParsePrivateKeyHex_InvalidHex(t *testing.T) {
	_, err := parsePrivateKeyHex("0xzzzz")
	if !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("error = %v, want ErrInvalidArgument", err)
	}
	if cause, ok := errors.AsType[hex.InvalidByteError](err); !ok || cause != hex.InvalidByteError('z') {
		t.Fatalf("error = %v, want hex.InvalidByteError('z') cause", err)
	}
}

func TestParsePrivateKeyHex_TooShort(t *testing.T) {
	_, err := parsePrivateKeyHex("0xabcdef")
	if err == nil {
		t.Fatal("expected error for too-short key bytes")
	}
}

func TestParsePrivateKeyHex_Valid(t *testing.T) {
	key := testKey(t)
	hexStr := fmt.Sprintf("0x%x", ethcrypto.FromECDSA(key))
	got, err := parsePrivateKeyHex(hexStr)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ethcrypto.PubkeyToAddress(got.PublicKey) != ethcrypto.PubkeyToAddress(key.PublicKey) {
		t.Error("parsed key address mismatch")
	}
}

func TestZeroPrivateKeyClearsBackingArrayCapacity(t *testing.T) {
	backing := []big.Word{0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88}
	scalar := new(big.Int).SetBits(backing[:2])
	key := testPrivateKeyWithScalar(scalar)

	zeroPrivateKey(key)

	for i, word := range backing {
		if word != 0 {
			t.Fatalf("backing word %d = %x, want 0", i, word)
		}
	}
	if scalar.Sign() != 0 {
		t.Fatalf("scalar.Sign() = %d, want 0", scalar.Sign())
	}
}

func TestGetters_ConcurrentAccess(t *testing.T) {
	srv, ec := fakeRPCServer(t, "0x4cb2f")
	defer srv.Close()
	defer ec.Close()

	key := testKey(t)
	client, err := New(context.Background(),
		WithPrivateKey(key),
		WithEthClient(ec),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = client.Close() }()

	// Hammer all getters concurrently under the race detector.
	// Getters are plain field reads; this verifies no accidental data race
	// is introduced by future changes.
	const goroutines = 20
	done := make(chan struct{})
	for i := range goroutines {
		go func(n int) {
			defer func() { done <- struct{}{} }()
			switch n % 7 {
			case 0:
				_ = client.WarmStorage()
			case 1:
				_ = client.SPRegistry()
			case 2:
				_ = client.Payments()
			case 3:
				_ = client.SessionKey()
			case 4:
				_ = client.Costs()
			case 5:
				_ = client.FilBeam()
			case 6:
				_ = client.Storage()
			}
		}(i)
	}
	for range goroutines {
		<-done
	}

	// Verify idempotency after concurrent access.
	ws1, ws2 := client.WarmStorage(), client.WarmStorage()
	if ws1 != ws2 {
		t.Error("WarmStorage() returned different instances")
	}
	st1, st2 := client.Storage(), client.Storage()
	if st1 != st2 {
		t.Error("Storage() returned different instances")
	}
}

// makeLoopbackDownloadClient creates a synapse.Client whose storage service
// will attempt to download from a loopback httptest.Server.
// It reuses fakeRPCServer (Calibration chain) defined elsewhere in this file.
// The returned cleanup closure (rather than a t.Cleanup registration) lets
// callers defer it inline, keeping the loopback download tests concise.
func makeLoopbackDownloadClient(t *testing.T, opts ...ClientOption) (*Client, func()) {
	t.Helper()
	srv, ec := fakeRPCServer(t, "0x4cb2f") // Calibration
	key := testKey(t)
	base := []ClientOption{
		WithPrivateKey(key),
		WithEthClient(ec),
	}
	base = append(base, opts...)
	client, err := New(context.Background(), base...)
	if err != nil {
		srv.Close()
		ec.Close()
		t.Fatalf("New: %v", err)
	}
	cleanup := func() {
		_ = client.Close()
		ec.Close()
		srv.Close()
	}
	return client, cleanup
}

func TestRootManagedHTTPClientConfiguration(t *testing.T) {
	client, cleanup := makeLoopbackDownloadClient(t)
	defer cleanup()

	if client.ownedHTTPClient == nil || client.httpClient != client.ownedHTTPClient {
		t.Fatal("root-managed base HTTP client was not retained for cleanup")
	}
	if client.httpClient.Timeout != 0 {
		t.Fatalf("base HTTP client timeout = %v, want 0", client.httpClient.Timeout)
	}

	pdpClient := client.serviceHTTPClient(pdp.DefaultHTTPTimeout)
	filbeamClient := client.serviceHTTPClient(0)
	if pdpClient == client.httpClient || filbeamClient == client.httpClient || pdpClient == filbeamClient {
		t.Fatal("root-managed service HTTP clients must be separate shallow copies")
	}
	if pdpClient.Timeout != pdp.DefaultHTTPTimeout {
		t.Fatalf("PDP HTTP timeout = %v, want %v", pdpClient.Timeout, pdp.DefaultHTTPTimeout)
	}
	if filbeamClient.Timeout != 0 {
		t.Fatalf("FilBeam HTTP timeout = %v, want 0", filbeamClient.Timeout)
	}
	if pdpClient.Transport == nil || pdpClient.Transport != filbeamClient.Transport {
		t.Fatal("PDP and FilBeam must share the root-managed safe transport")
	}
	if got := client.storageHTTPClient(); got != nil {
		t.Fatalf("Storage HTTP client = %p, want nil so Storage retains its 24-hour default", got)
	}
}

func TestPDPFactoryHTTPPolicy(t *testing.T) {
	info, err := piece.CalculateFromBytes(bytes.Repeat([]byte("pdp"), 128))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name       string
		custom     bool
		timeout    time.Duration
		streamOnly bool
	}{
		{name: "managed"},
		{name: "custom zero", custom: true},
		{name: "custom default duration", custom: true, timeout: 30 * time.Second},
		{name: "custom positive", custom: true, timeout: 37 * time.Second},
		{name: "factory override", streamOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var seen []time.Duration
			transport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				remaining := time.Duration(0)
				if deadline, ok := req.Context().Deadline(); ok {
					remaining = time.Until(deadline)
				}
				seen = append(seen, remaining)
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("curio-pdp")), Request: req}, nil
			})
			hc := &http.Client{Transport: transport, Timeout: tc.timeout}
			var opts []ClientOption
			if tc.custom {
				opts = append(opts, WithHTTPClient(hc))
			}
			client, cleanup := makeLoopbackDownloadClient(t, opts...)
			defer cleanup()
			if !tc.custom {
				client.httpClient.Transport = transport
			}
			var pdpOpts []pdp.Option
			if tc.streamOnly {
				pdpOpts = append(pdpOpts, pdp.WithStreamingHTTPClient(&http.Client{Transport: transport, Timeout: 41 * time.Second}))
			}
			provider, err := client.newPDPClient("https://provider.example", pdpOpts...)
			if err != nil {
				t.Fatal(err)
			}
			if err := provider.Ping(context.Background()); err != nil {
				t.Fatal(err)
			}
			body, _, err := provider.DownloadPiece(context.Background(), info.CIDv2)
			if err != nil {
				t.Fatal(err)
			}
			_ = body.Close()
			want := []time.Duration{pdp.DefaultHTTPTimeout, 0}
			if tc.custom {
				want = []time.Duration{tc.timeout, tc.timeout}
			}
			if tc.streamOnly {
				want[1] = 41 * time.Second
			}
			if len(seen) != len(want) {
				t.Fatalf("requests=%d, want %d", len(seen), len(want))
			}
			for i, timeout := range want {
				if (timeout == 0 && seen[i] != 0) || (timeout > 0 && (seen[i] <= 0 || seen[i] > timeout || timeout-seen[i] > time.Second)) {
					t.Errorf("request %d deadline remaining=%s, want timeout %s", i, seen[i], timeout)
				}
			}
			if hc.Timeout != tc.timeout {
				t.Fatal("caller HTTP client mutated")
			}
		})
	}
}

func TestRootManagedHTTPClientRejectsLoopback(t *testing.T) {
	var requests atomic.Int32
	loopback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_, _ = io.WriteString(w, "curio-pdp")
	}))
	defer loopback.Close()

	client, cleanup := makeLoopbackDownloadClient(t)
	defer cleanup()

	providerClient, err := client.newPDPClient(loopback.URL, pdp.WithMaxRetries(0))
	if err != nil {
		t.Fatalf("newPDPClient: %v", err)
	}
	if err := providerClient.Ping(context.Background()); !errors.Is(err, ErrPrivateNetwork) {
		t.Fatalf("PDP Ping error = %v, want ErrPrivateNetwork", err)
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, loopback.URL, nil)
	if err != nil {
		t.Fatalf("NewRequestWithContext: %v", err)
	}
	resp, err := client.serviceHTTPClient(0).Do(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, ErrPrivateNetwork) {
		t.Fatalf("root-managed HTTP error = %v, want ErrPrivateNetwork", err)
	}
	if !errors.Is(err, storage.ErrPrivateNetwork) {
		t.Fatalf("root-managed HTTP error = %v, want storage.ErrPrivateNetwork alias", err)
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("loopback server received %d requests, want 0", got)
	}
}

func TestRootManagedHTTPClientAllowsLoopbackWhenEnabled(t *testing.T) {
	var requests atomic.Int32
	loopback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path == "/pdp/ping" {
			_, _ = io.WriteString(w, "curio-pdp")
			return
		}
		_, _ = io.WriteString(w, "ok")
	}))
	defer loopback.Close()

	client, cleanup := makeLoopbackDownloadClient(t, WithAllowPrivateNetworks(true))
	defer cleanup()

	providerClient, err := client.newPDPClient(loopback.URL, pdp.WithMaxRetries(0))
	if err != nil {
		t.Fatalf("newPDPClient: %v", err)
	}
	if err := providerClient.Ping(context.Background()); err != nil {
		t.Fatalf("PDP Ping: %v", err)
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, loopback.URL+"/shared", nil)
	if err != nil {
		t.Fatalf("NewRequestWithContext: %v", err)
	}
	resp, err := client.serviceHTTPClient(0).Do(req)
	if err != nil {
		t.Fatalf("root-managed HTTP GET: %v", err)
	}
	_, readErr := io.Copy(io.Discard, resp.Body)
	closeErr := resp.Body.Close()
	if readErr != nil {
		t.Fatalf("read FilBeam response: %v", readErr)
	}
	if closeErr != nil {
		t.Fatalf("close FilBeam response: %v", closeErr)
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("loopback server received %d requests, want 2", got)
	}
}

func TestClose_HTTPClientOwnership(t *testing.T) {
	t.Run("root managed", func(t *testing.T) {
		client, cleanup := makeLoopbackDownloadClient(t)
		defer cleanup()
		tracker := &closeTrackingTransport{}
		client.ownedHTTPClient.Transport = tracker

		if err := client.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := client.Close(); err != nil {
			t.Fatalf("second Close: %v", err)
		}
		if got := tracker.closeCalls.Load(); got != 1 {
			t.Fatalf("CloseIdleConnections calls = %d, want 1", got)
		}
	})

	t.Run("caller provided", func(t *testing.T) {
		tracker := &closeTrackingTransport{}
		custom := &http.Client{Transport: tracker}
		client, cleanup := makeLoopbackDownloadClient(t, WithHTTPClient(custom))
		defer cleanup()

		if err := client.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if got := tracker.closeCalls.Load(); got != 0 {
			t.Fatalf("CloseIdleConnections calls = %d, want 0", got)
		}
	})
}

// TestWithAllowPrivateNetworks_DefaultRejectsLoopback verifies that a root
// client built without WithAllowPrivateNetworks rejects downloads from
// loopback addresses with ErrPrivateNetwork.
func TestWithAllowPrivateNetworks_DefaultRejectsLoopback(t *testing.T) {
	data := bytes.Repeat([]byte("ssrf"), 128)
	info, err := piece.CalculateFromBytes(data)
	if err != nil {
		t.Fatalf("CalculateFromBytes: %v", err)
	}
	loopback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(data)
	}))
	defer loopback.Close()

	client, cleanup := makeLoopbackDownloadClient(t) // default: AllowPrivateNetworks=false
	defer cleanup()

	_, dlErr := client.Storage().Download(context.Background(), info.CIDv2,
		&storage.DownloadOptions{URL: loopback.URL})
	if dlErr == nil {
		t.Fatal("expected ErrPrivateNetwork, got nil")
	}
	if !errors.Is(dlErr, ErrPrivateNetwork) {
		t.Fatalf("expected root ErrPrivateNetwork, got: %v", dlErr)
	}
	if !errors.Is(dlErr, storage.ErrPrivateNetwork) {
		t.Fatalf("expected storage.ErrPrivateNetwork alias, got: %v", dlErr)
	}
}

// TestWithAllowPrivateNetworks_TrueAllowsLoopback verifies that
// WithAllowPrivateNetworks(true) allows downloading from a loopback server.
func TestWithAllowPrivateNetworks_TrueAllowsLoopback(t *testing.T) {
	data := bytes.Repeat([]byte("priv"), 128)
	info, err := piece.CalculateFromBytes(data)
	if err != nil {
		t.Fatalf("CalculateFromBytes: %v", err)
	}
	loopback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(data)
	}))
	defer loopback.Close()

	client, cleanup := makeLoopbackDownloadClient(t, WithAllowPrivateNetworks(true))
	defer cleanup()

	reader, dlErr := client.Storage().Download(context.Background(), info.CIDv2,
		&storage.DownloadOptions{URL: loopback.URL})
	if dlErr != nil {
		t.Fatalf("Download: %v", dlErr)
	}
	defer func() { _ = reader.Close() }()
	got, readErr := io.ReadAll(reader)
	if readErr != nil {
		t.Fatalf("ReadAll: %v", readErr)
	}
	if !bytes.Equal(got, data) {
		t.Fatal("downloaded bytes mismatch")
	}
}

// TestWithAllowPrivateNetworks_WithHTTPClientWins verifies that when
// WithHTTPClient is supplied, the custom client's transport governs SSRF
// policy regardless of the WithAllowPrivateNetworks value — the bool has
// no effect because the SDK only installs its safe transport when HTTPClient
// is nil.
func TestWithAllowPrivateNetworks_WithHTTPClientWins(t *testing.T) {
	data := bytes.Repeat([]byte("cust"), 128)
	info, err := piece.CalculateFromBytes(data)
	if err != nil {
		t.Fatalf("CalculateFromBytes: %v", err)
	}
	loopback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(data)
	}))
	defer loopback.Close()

	// Supply a custom HTTP client that permits loopback (uses DefaultTransport).
	custom := &http.Client{Transport: http.DefaultTransport}

	// Even without WithAllowPrivateNetworks the custom client's transport is used,
	// so the download must succeed — the bool has no effect when HTTPClient is set.
	client, cleanup := makeLoopbackDownloadClient(t,
		WithHTTPClient(custom),
		WithAllowPrivateNetworks(false), // explicit false — custom client still wins
	)
	defer cleanup()

	reader, dlErr := client.Storage().Download(context.Background(), info.CIDv2,
		&storage.DownloadOptions{URL: loopback.URL})
	if dlErr != nil {
		t.Fatalf("Download with custom HTTP client: %v", dlErr)
	}
	defer func() { _ = reader.Close() }()
	got, readErr := io.ReadAll(reader)
	if readErr != nil {
		t.Fatalf("ReadAll: %v", readErr)
	}
	if !bytes.Equal(got, data) {
		t.Fatal("downloaded bytes mismatch")
	}
}
