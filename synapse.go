package synapse

import (
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	ethcrypto "github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/strahe/synapse-go/chain"
	"github.com/strahe/synapse-go/costs"
	"github.com/strahe/synapse-go/filbeam"
	"github.com/strahe/synapse-go/internal/adapters"
	"github.com/strahe/synapse-go/internal/ifaceutil"
	"github.com/strahe/synapse-go/internal/lifecycle"
	"github.com/strahe/synapse-go/internal/safehttp"
	"github.com/strahe/synapse-go/internal/txutil"
	"github.com/strahe/synapse-go/payments"
	"github.com/strahe/synapse-go/sessionkey"
	"github.com/strahe/synapse-go/signer"
	"github.com/strahe/synapse-go/spregistry"
	"github.com/strahe/synapse-go/storage"
	"github.com/strahe/synapse-go/warmstorage"
)

// Client is the root entry point for the Filecoin Onchain Cloud SDK.
// It composes all sub-services, all of which are initialised eagerly by [New].
// Create with [New]; release resources with [Client.Close].
//
// All methods are safe for concurrent use.
type Client struct {
	ethClient              *ethclient.Client
	ownsClient             bool
	evmSigner              signer.EVMSigner
	storageSigner          signer.StorageSigner
	selectedChain          chain.Chain
	addresses              ResolvedAddresses
	nonces                 *txutil.NonceManager
	logger                 *slog.Logger
	httpClient             *http.Client
	ownedHTTPClient        *http.Client
	source                 string
	withCDN                bool
	filbeamRetrievalDomain string
	uploadBatching         bool
	uploadBatcherOptions   []storage.UploadBatcherOption
	uploadBatcher          *storage.UploadBatcher
	uploadPullConcurrency  int

	lifecycle *lifecycle.Lifecycle
	closeOnce sync.Once
	closeErr  error

	warmStorage *warmstorage.Service
	spRegistry  *spregistry.Service
	payments    *payments.Service
	sessionKey  *sessionkey.Service
	costs       *costs.Service
	filbeam     *filbeam.Service
	storage     *storage.Service
	pdpReader   adapters.PDPReader

	allowPrivateNetworks bool
	maxMulticallCalls    int
}

type clientConfig struct {
	privateKey             *ecdsa.PrivateKey
	privateKeyHex          string
	storageSigner          signer.StorageSigner
	rpcURL                 string
	ethClient              *ethclient.Client
	chain                  *chain.Chain
	logger                 *slog.Logger
	httpClient             *http.Client
	source                 string
	withCDN                bool
	filbeamRetrievalDomain string
	uploadBatching         bool
	uploadBatcherOptions   []storage.UploadBatcherOption
	uploadPullConcurrency  int
	allowPrivateNetworks   bool
	maxMulticallCalls      int
}

// ClientOption configures a [Client] via [New]. Nil options are ignored.
type ClientOption func(*clientConfig)

// WithPrivateKey sets the ECDSA private key used for transaction signing.
// If both WithPrivateKey and [WithPrivateKeyHex] are provided,
// WithPrivateKey takes precedence.
func WithPrivateKey(key *ecdsa.PrivateKey) ClientOption {
	return func(cfg *clientConfig) { cfg.privateKey = key }
}

// WithPrivateKeyHex sets the private key from a hex-encoded string.
// Both "0x"-prefixed and raw hex are accepted. Ignored when
// [WithPrivateKey] is also provided.
func WithPrivateKeyHex(hex string) ClientOption {
	return func(cfg *clientConfig) { cfg.privateKeyHex = hex }
}

// WithStorageSigner sets the signer used for Storage EIP-712 authorizations.
// The root private key remains the payer and continues to sign transactions,
// including payments, operator approvals, and direct storage termination via
// Storage().SubmitTerminateService with SkipProvider or WarmStorage().TerminateDataSet.
//
// Before the first storage write, authorize the signer's address by calling
// Login or LoginWithOptions on [Client.SessionKey]. [New] does not query or
// validate on-chain authorization. [signer.Secp256k1Signer], KMS/HSM-backed
// implementations, remote signers, and decorators are supported when they
// implement [signer.StorageSigner]. A nil or typed-nil signer uses the root
// signer.
func WithStorageSigner(storageSigner signer.StorageSigner) ClientOption {
	return func(cfg *clientConfig) { cfg.storageSigner = storageSigner }
}

// WithUploadBatching enables root-managed batching for high-level storage
// uploads and applies the supplied batching options. Batching is enabled by
// default with a three-second idle wait, no maximum batch formation wait, and
// four concurrent submissions. Each successful provider submission has a
// five-minute confirmation limit; pass [storage.WithUploadCommitTimeout] or
// [storage.WithoutUploadCommitTimeout] to change or disable it. See
// [storage.UploadCommitTimeoutError] for recovering a timed-out submission.
// Call [WithoutUploadBatching] to retain immediate per-upload commits.
func WithUploadBatching(opts ...storage.UploadBatcherOption) ClientOption {
	options := append([]storage.UploadBatcherOption(nil), opts...)
	return func(cfg *clientConfig) {
		cfg.uploadBatching = true
		cfg.uploadBatcherOptions = append([]storage.UploadBatcherOption(nil), options...)
	}
}

// WithoutUploadBatching disables root-managed upload batching. High-level
// storage uploads submit their commit as soon as the piece is ready.
func WithoutUploadBatching() ClientOption {
	return func(cfg *clientConfig) {
		cfg.uploadBatching = false
		cfg.uploadBatcherOptions = nil
	}
}

// WithUploadPullConcurrency caps concurrent secondary copy workflows within
// each upload. Values <= 0 select the default of 4. A value of 1 serializes
// secondary pulls while still allowing commits to overlap with them.
func WithUploadPullConcurrency(concurrency int) ClientOption {
	return func(cfg *clientConfig) { cfg.uploadPullConcurrency = concurrency }
}

// WithRPCURL sets the JSON-RPC endpoint URL. An ethclient is dialed
// during [New] and closed by [Client.Close]. The endpoint must be trusted for
// chain state; address validation does not authenticate RPC responses.
func WithRPCURL(url string) ClientOption {
	return func(cfg *clientConfig) { cfg.rpcURL = url }
}

// WithMaxMulticallCalls limits the number of actual contract calls in each
// dynamic Multicall3 request made by Payments, Storage, WarmStorage, SPRegistry, and
// SessionKey methods. Zero uses the default of 64. Negative values cause [New]
// to return [ErrInvalidArgument].
//
// Batches execute serially. Payments account summaries pin all reads to one
// block; other methods may observe different blocks. The call-count
// limit does not bound request or response bytes, gas, or execution time.
// Choose a value based on the RPC node's request and response limits, eth_call
// gas cap, timeout, and rate limits. Lower it when requests are rejected or
// time out; raise it for a self-hosted node only after testing those limits.
func WithMaxMulticallCalls(max int) ClientOption {
	return func(cfg *clientConfig) { cfg.maxMulticallCalls = max }
}

// WithEthClient provides a pre-created [ethclient.Client].
// When set, [WithRPCURL] is ignored and the client is NOT closed
// by [Client.Close]. The client must be trusted for chain state; see [New]
// for address validation.
func WithEthClient(c *ethclient.Client) ClientOption {
	return func(cfg *clientConfig) { cfg.ethClient = c }
}

// WithChain sets the expected Filecoin network. [New] rejects an RPC endpoint
// whose chain ID differs. When omitted, New detects the chain from the RPC
// endpoint, except when both chain and RPC source are omitted; that path
// defaults to Calibration and verifies the default endpoint's chain ID.
func WithChain(c chain.Chain) ClientOption {
	return func(cfg *clientConfig) {
		cc := c
		cfg.chain = &cc
	}
}

// WithLogger sets the structured logger passed to sub-services.
// Nil disables logging (the default).
func WithLogger(l *slog.Logger) ClientOption {
	return func(cfg *clientConfig) { cfg.logger = l }
}

// WithHTTPClient sets the HTTP client used by every service that makes HTTP
// calls:
//
//   - filbeam.Service (stats API and CDN downloads)
//   - storage.Service (URL-based downloads via Service.HTTPClient)
//   - provider HTTP clients used for upload, pull, provider RPC calls, and
//     manager-level relayed termination
//
// Services communicating over Ethereum JSON-RPC (payments, sessionkey,
// warmstorage, spregistry, costs) reuse the chain client instead and are not
// affected by this option.
//
// If nil, the root client installs HTTP clients that reject private and
// reserved network destinations with [ErrPrivateNetwork] and do not use
// environment-variable proxies. PDP control requests keep their 30-second
// timeout, PDP streaming requests and FilBeam have no client-wide timeout, and
// Storage URL downloads keep their 24-hour timeout.
//
// A non-nil client's Timeout bounds control and streaming requests, including
// response body reads. The caller configures SSRF protection, proxy policy,
// and redirects subject to PDP endpoint restrictions. The SDK does not
// modify or close a caller-provided client.
func WithHTTPClient(c *http.Client) ClientOption {
	return func(cfg *clientConfig) { cfg.httpClient = c }
}

// WithSource sets the application-level source identifier used for
// dataset namespace isolation. Datasets with different source values
// are treated as distinct namespaces; reuse only occurs within the
// same source.
func WithSource(s string) ClientOption {
	return func(cfg *clientConfig) { cfg.source = s }
}

// WithCDN sets the Client-wide default for CDN-first context downloads
// and the withCDN dataset-metadata flag used during provider selection.
//
// This is a default only: [storage.UploadOptions] and the context-construction
// and selection option types carry their own *bool WithCDN override. Leaving
// the per-operation value nil inherits this Client default, except when
// opening an existing restricted data set, which always disables CDN.
//
// Example — override per upload:
//
//	b := false
//	_, err := client.Storage().Upload(ctx, r, &storage.UploadOptions{WithCDN: &b})
func WithCDN(enabled bool) ClientOption {
	return func(cfg *clientConfig) { cfg.withCDN = enabled }
}

// WithFilBeamRetrievalDomain overrides the chain default FilBeam retrieval
// domain. Leave unset for the built-in Mainnet / Calibration defaults.
func WithFilBeamRetrievalDomain(domain string) ClientOption {
	return func(cfg *clientConfig) { cfg.filbeamRetrievalDomain = domain }
}

// WithAllowPrivateNetworks disables the built-in SSRF guard for root-managed
// provider PDP requests, FilBeam requests, and URL-based
// [storage.Service.Download] calls. When false (the default), these clients
// refuse to dial local, private, multicast, unspecified, or otherwise reserved
// address ranges, returning [ErrPrivateNetwork].
//
// Set to true only when you knowingly need to fetch content from a
// private network (e.g. in-cluster storage nodes). This is an explicit
// SSRF opt-in for trusted private infrastructure; do not enable it for
// untrusted user-supplied URLs.
//
// Root-managed clients continue to ignore environment-variable proxies when
// this option is true. This option has no effect when [WithHTTPClient] is also
// provided: the custom client's transport is responsible for any SSRF
// safeguards.
func WithAllowPrivateNetworks(allow bool) ClientOption {
	return func(cfg *clientConfig) { cfg.allowPrivateNetworks = allow }
}

// New creates a Client, connecting to the given RPC endpoint and
// resolving the chain and contract addresses.
// New returns [ErrContractAddressMismatch] if a resolved Payments, USDFC,
// SessionKeyRegistry, or SPRegistry address differs from the selected chain's
// built-in deployment. Other contract addresses use the resolved topology.
//
// Required options: a private key ([WithPrivateKey] or [WithPrivateKeyHex]).
// If no RPC source is provided, the client uses the selected chain's default
// RPC endpoint, defaulting to Calibration when no chain is selected.
func New(ctx context.Context, opts ...ClientOption) (*Client, error) {
	cfg := clientConfig{uploadBatching: true}
	for _, o := range opts {
		if o != nil {
			o(&cfg)
		}
	}
	if cfg.maxMulticallCalls < 0 {
		return nil, fmt.Errorf("synapse.New: %w: MaxMulticallCalls must be >= 0", ErrInvalidArgument)
	}
	if cfg.chain != nil && cfg.chain.ChainID() == 0 {
		return nil, fmt.Errorf("synapse.New: %w: unsupported chain %v", ErrInvalidArgument, *cfg.chain)
	}

	cleanup, err := resolvePrivateKey(&cfg)
	if err != nil {
		return nil, fmt.Errorf("synapse.New: %w", err)
	}
	defer cleanup()

	ec, ownsClient, err := resolveEthClient(ctx, &cfg)
	if err != nil {
		return nil, fmt.Errorf("synapse.New: %w", err)
	}

	success := false
	defer func() {
		if !success && ownsClient {
			ec.Close()
		}
	}()
	selectedChain, err := resolveChain(ctx, ec, &cfg)
	if err != nil {
		return nil, fmt.Errorf("synapse.New: %w", err)
	}

	addresses, err := resolveAddresses(ctx, ec, selectedChain)
	if err != nil {
		return nil, fmt.Errorf("synapse.New: %w", err)
	}

	client, err := newClient(&cfg, ec, ownsClient, selectedChain, addresses)
	if err != nil {
		return nil, fmt.Errorf("synapse.New: %w", err)
	}
	success = true
	return client, nil
}

// Close releases resources held by the Client. If the ethclient was
// created internally (via [WithRPCURL]), it is closed. User-provided
// clients (via [WithEthClient] or [WithHTTPClient]) are left open. Idle
// connections belonging to the root-managed HTTP transport are closed. Safe
// to call concurrently or multiple times.
//
// Close aborts pending upload batches rather than flushing them. Call
// Client.Storage().Flush before Close when accepted uploads must reach final
// confirmation. Close cannot retract a provider submission that already
// succeeded. After Close returns, the Client and all services obtained from it
// must not be used.
func (c *Client) Close() error {
	c.closeOnce.Do(func() {
		if c.uploadBatcher != nil {
			c.closeErr = c.uploadBatcher.Close()
		}
		if c.lifecycle != nil {
			c.lifecycle.Close()
		}
		if c.ownsClient && c.ethClient != nil {
			c.ethClient.Close()
		}
		if c.ownedHTTPClient != nil {
			c.ownedHTTPClient.CloseIdleConnections()
		}
	})
	return c.closeErr
}

// Chain returns the resolved [chain.Chain].
func (c *Client) Chain() chain.Chain {
	return c.selectedChain
}

// Address returns the root EVM address derived from the private key.
func (c *Client) Address() common.Address {
	return c.evmSigner.EVMAddress()
}

func parsePrivateKeyHex(raw string) (*ecdsa.PrivateKey, error) {
	hexStr := strings.TrimPrefix(strings.TrimSpace(raw), "0x")
	decoded, err := hex.DecodeString(hexStr)
	defer func() {
		for i := range decoded {
			decoded[i] = 0
		}
	}()
	if err != nil {
		return nil, fmt.Errorf("decode private key hex: %w: %w", ErrInvalidArgument, err)
	}
	key, err := ethcrypto.ToECDSA(decoded)
	if err != nil {
		return nil, fmt.Errorf("invalid private key: %w: %w", ErrInvalidArgument, err)
	}
	return key, nil
}

func resolvePrivateKey(cfg *clientConfig) (func(), error) {
	if cfg.privateKey == nil && cfg.privateKeyHex != "" {
		key, err := parsePrivateKeyHex(cfg.privateKeyHex)
		if err != nil {
			return nil, err
		}
		cfg.privateKey = key
		// Return a cleanup that zeros only this intermediate key.
		return func() { zeroPrivateKey(cfg.privateKey) }, nil
	}
	if cfg.privateKey == nil {
		return nil, fmt.Errorf("%w: missing private key (use WithPrivateKey or WithPrivateKeyHex)", ErrInvalidArgument)
	}
	// No cleanup for user-provided key.
	return func() {}, nil
}

// zeroPrivateKey clears the private key D scalar. The signer deep-copies D,
// so this does not affect the created signer. The backing words are cleared in
// place before SetInt64 truncates the logical value; SetInt64 alone only changes
// the length and can leave key bits in the heap.
//
//nolint:staticcheck // zeroing secp256k1 key material requires clearing D in place.
func zeroPrivateKey(key *ecdsa.PrivateKey) {
	if key != nil && key.D != nil {
		bits := key.D.Bits()
		clear(bits[:cap(bits)])
		key.D.SetInt64(0)
	}
}

func resolveEthClient(ctx context.Context, cfg *clientConfig) (*ethclient.Client, bool, error) {
	if cfg.ethClient == nil && cfg.rpcURL == "" {
		if cfg.chain == nil {
			cal := chain.Calibration
			cfg.chain = &cal
		}
		cfg.rpcURL = cfg.chain.DefaultRPCURL()
	}
	switch {
	case cfg.ethClient != nil:
		return cfg.ethClient, false, nil
	case cfg.rpcURL != "":
		c, err := ethclient.DialContext(ctx, cfg.rpcURL)
		if err != nil {
			return nil, false, fmt.Errorf("dial RPC: %w", err)
		}
		return c, true, nil
	default:
		return nil, false, errors.New("missing RPC source (use WithRPCURL or WithEthClient)")
	}
}

func resolveChain(ctx context.Context, ec *ethclient.Client, cfg *clientConfig) (chain.Chain, error) {
	chainID, err := ec.ChainID(ctx)
	if err != nil {
		return 0, fmt.Errorf("detect chain: %w", err)
	}
	if !chainID.IsInt64() {
		return 0, fmt.Errorf("chain ID %s exceeds int64 range", chainID)
	}
	if cfg.chain != nil {
		if chainID.Int64() != cfg.chain.ChainID() {
			return 0, fmt.Errorf("%w: RPC chain ID %s does not match expected chain ID %d", ErrInvalidArgument, chainID, cfg.chain.ChainID())
		}
		return *cfg.chain, nil
	}
	detected, err := chain.FromID(chainID.Int64())
	if err != nil {
		return 0, fmt.Errorf("unsupported chain %d: %w", chainID.Int64(), err)
	}
	return detected, nil
}

func resolveAddresses(ctx context.Context, ec *ethclient.Client, c chain.Chain) (ResolvedAddresses, error) {
	expected := c.Addresses()
	if expected.FWSS == (common.Address{}) {
		return ResolvedAddresses{}, fmt.Errorf("no FWSS address for chain %s", c)
	}
	resolved, err := ResolveAddresses(ctx, ec, expected.FWSS)
	if err != nil {
		return ResolvedAddresses{}, err
	}
	for _, contract := range []struct {
		name             string
		expected, actual common.Address
	}{
		{name: "Payments", expected: expected.Payments, actual: resolved.Payments},
		{name: "USDFC", expected: expected.USDFC, actual: resolved.USDFC},
		{name: "SessionKeyRegistry", expected: expected.SessionKeyRegistry, actual: resolved.SessionKeyRegistry},
		{name: "SPRegistry", expected: expected.SPRegistry, actual: resolved.SPRegistry},
	} {
		if contract.actual != contract.expected {
			return ResolvedAddresses{}, fmt.Errorf("%w: %s: expected %s, got %s",
				ErrContractAddressMismatch, contract.name, contract.expected.Hex(), contract.actual.Hex())
		}
	}
	return resolved, nil
}

func newClient(cfg *clientConfig, ec *ethclient.Client, ownsClient bool, selectedChain chain.Chain, addresses ResolvedAddresses) (*Client, error) {
	evmSigner, err := signer.NewSecp256k1Signer(cfg.privateKey)
	if err != nil {
		return nil, fmt.Errorf("create signer: %w: %w", ErrInvalidArgument, err)
	}
	storageSigner := ifaceutil.NormalizeNil(cfg.storageSigner)
	if storageSigner == nil {
		storageSigner = evmSigner
	}
	nonces := txutil.NewNonceManager(ec, evmSigner.EVMAddress())
	httpClient := cfg.httpClient
	var ownedHTTPClient *http.Client
	if httpClient == nil {
		httpClient = safehttp.NewClient(0, cfg.allowPrivateNetworks)
		ownedHTTPClient = httpClient
	}

	c := &Client{
		ethClient:              ec,
		ownsClient:             ownsClient,
		evmSigner:              evmSigner,
		storageSigner:          storageSigner,
		selectedChain:          selectedChain,
		addresses:              addresses,
		nonces:                 nonces,
		logger:                 cfg.logger,
		httpClient:             httpClient,
		ownedHTTPClient:        ownedHTTPClient,
		source:                 cfg.source,
		withCDN:                cfg.withCDN,
		filbeamRetrievalDomain: cfg.filbeamRetrievalDomain,
		uploadBatching:         cfg.uploadBatching,
		uploadBatcherOptions:   append([]storage.UploadBatcherOption(nil), cfg.uploadBatcherOptions...),
		uploadPullConcurrency:  cfg.uploadPullConcurrency,
		allowPrivateNetworks:   cfg.allowPrivateNetworks,
		maxMulticallCalls:      cfg.maxMulticallCalls,
		lifecycle:              lifecycle.New(),
	}
	if err := c.initServices(); err != nil {
		if c.uploadBatcher != nil {
			_ = c.uploadBatcher.Close()
		}
		if c.ownedHTTPClient != nil {
			c.ownedHTTPClient.CloseIdleConnections()
		}
		return nil, err
	}
	return c, nil
}
