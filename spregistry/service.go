package spregistry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"slices"
	"strings"

	gethabi "github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"

	iabi "github.com/strahe/synapse-go/internal/abi"
	provideridset "github.com/strahe/synapse-go/internal/contracts/provideridset"
	spr "github.com/strahe/synapse-go/internal/contracts/spregistry"
	"github.com/strahe/synapse-go/internal/idconv"
	"github.com/strahe/synapse-go/internal/ifaceutil"
	"github.com/strahe/synapse-go/internal/txutil"
	"github.com/strahe/synapse-go/signer"
	"github.com/strahe/synapse-go/types"
)

// EthClient provides the Ethereum contract calls used for registry reads. The
// root Client supplies its configured Ethereum client.
type EthClient interface {
	bind.ContractCaller
}

// Backend extends EthClient with the Ethereum RPC methods used for registry
// writes. The root Client supplies its configured Ethereum client.
type Backend interface {
	bind.ContractBackend
	TransactionReceipt(ctx context.Context, txHash common.Hash) (*ethtypes.Receipt, error)
	BlockNumber(ctx context.Context) (uint64, error)
}

// NonceManager serializes transaction-nonce acquisition for one signing
// address. The root Client supplies a shared coordinator. On success, Acquire
// must return the next pending nonce and a non-nil, idempotent release function.
// Callers may invoke release more than once, but must invoke it after
// broadcasting or abandoning the transaction.
type NonceManager interface {
	Acquire(ctx context.Context) (nonce uint64, release func(), err error)
}

// Service provides read access to the ServiceProviderRegistry contract,
// and (when constructed with a Signer + Backend) a small, typed set of
// state-changing provider-management methods.
type Service struct {
	caller            EthClient
	backend           Backend
	chainID           types.ChainID
	addr              common.Address
	contract          *spr.SPRegistryCaller
	endorsementsAddr  common.Address
	endorsements      *provideridset.ProviderIDSetCaller
	write             *spr.SPRegistryTransactor
	signer            signer.EVMSigner
	nonces            NonceManager
	logger            *slog.Logger
	lifecycle         interface{ CheckClosed() error }
	maxMulticallCalls int
}

// Options configures the service.
type Options struct {
	// Client is required; nil and typed-nil are invalid.
	Client  EthClient
	Address common.Address
	// EndorsementsAddress is the independently deployed ProviderIdSet used
	// for endorsed-provider reads. A zero address keeps those reads disabled;
	// [Service.GetEndorsedProviderIDs] then returns
	// [ErrEndorsementsNotConfigured].
	EndorsementsAddress common.Address
	// ChainID is required only when writes are used.
	ChainID types.ChainID
	// Backend provides a full RPC surface for writes. Nil or typed-nil keeps the
	// Service read-only; write methods return ErrWriteNotConfigured.
	Backend Backend
	// Signer signs write transactions. Nil or typed-nil keeps writes disabled.
	Signer signer.EVMSigner
	// NonceManager is optional. The root synapse Client injects a shared
	// coordinator across all write-capable services; standalone callers may
	// leave this nil to create one when Backend and Signer are both set. A
	// typed-nil value is treated as nil.
	NonceManager NonceManager
	// Logger is optional.
	Logger *slog.Logger
	// MaxMulticallCalls limits the number of actual contract calls in each
	// dynamic Multicall3 request. Zero uses the default of 64. Negative values
	// are invalid. Batches execute serially and may observe different blocks;
	// this count does not bound request or response bytes, gas, or execution
	// time.
	MaxMulticallCalls int
	// Lifecycle is checked before service operations that can touch configured
	// backends. Any error returned by CheckClosed is returned without touching
	// those backends. The root synapse Client injects a shared checker whose
	// closed error matches ErrClosed. Nil is allowed for standalone use. A
	// typed-nil value is treated as nil.
	Lifecycle interface{ CheckClosed() error }
}

// New creates a Service bound to the given registry address.
func New(opts Options) (*Service, error) {
	opts.Client = ifaceutil.NormalizeNil(opts.Client)
	opts.Backend = ifaceutil.NormalizeNil(opts.Backend)
	opts.Signer = ifaceutil.NormalizeNil(opts.Signer)
	if opts.Client == nil {
		return nil, fmt.Errorf("spregistry.New: %w: nil Client", ErrInvalidArgument)
	}
	if (opts.Address == common.Address{}) {
		return nil, fmt.Errorf("spregistry.New: %w: zero Address", ErrInvalidArgument)
	}
	if opts.MaxMulticallCalls < 0 {
		return nil, fmt.Errorf("spregistry.New: %w: MaxMulticallCalls must be >= 0", ErrInvalidArgument)
	}
	if opts.Backend != nil && opts.Signer != nil && !opts.ChainID.IsValid() {
		return nil, fmt.Errorf("spregistry.New: %w: ChainID is required when writes are enabled (Backend+Signer provided)", ErrInvalidArgument)
	}
	c, err := spr.NewSPRegistryCaller(opts.Address, opts.Client)
	if err != nil {
		return nil, fmt.Errorf("spregistry.New: bind: %w", err)
	}
	maxMulticallCalls := opts.MaxMulticallCalls
	if maxMulticallCalls == 0 {
		maxMulticallCalls = iabi.DefaultMaxMulticallCalls
	}
	s := &Service{
		caller:            opts.Client,
		backend:           opts.Backend,
		chainID:           opts.ChainID,
		addr:              opts.Address,
		contract:          c,
		endorsementsAddr:  opts.EndorsementsAddress,
		signer:            opts.Signer,
		nonces:            ifaceutil.NormalizeNil(opts.NonceManager),
		logger:            opts.Logger,
		lifecycle:         ifaceutil.NormalizeNil(opts.Lifecycle),
		maxMulticallCalls: maxMulticallCalls,
	}
	if opts.EndorsementsAddress != (common.Address{}) {
		endorsements, err := provideridset.NewProviderIDSetCaller(opts.EndorsementsAddress, opts.Client)
		if err != nil {
			return nil, fmt.Errorf("spregistry.New: bind endorsements: %w", err)
		}
		s.endorsements = endorsements
	}
	if opts.Backend != nil {
		tw, err := spr.NewSPRegistryTransactor(opts.Address, opts.Backend)
		if err != nil {
			return nil, fmt.Errorf("spregistry.New: bind transactor: %w", err)
		}
		s.write = tw
	}
	if s.nonces == nil && s.signer != nil && s.backend != nil {
		s.nonces = txutil.NewNonceManager(opts.Backend, s.signer.EVMAddress())
	}
	return s, nil
}

// Address returns the configured registry contract address.
func (s *Service) Address() common.Address { return s.addr }

// requireSigner returns ErrWriteNotConfigured unless the service was built
// with the dependencies needed to submit transactions.
func (s *Service) requireSigner() error {
	if s.signer == nil || s.backend == nil || s.write == nil || s.nonces == nil {
		return ErrWriteNotConfigured
	}
	return nil
}

// newTransactOpts obtains a fresh bind.TransactOpts bound to ctx and a
// nonce allocated from the shared NonceManager. The returned release
// function is idempotent and must eventually be called.
func (s *Service) newTransactOpts(ctx context.Context) (*bind.TransactOpts, func(), error) {
	topts, err := s.signer.Transactor(s.chainID.BigInt())
	if err != nil {
		return nil, nil, fmt.Errorf("transactor: %w", err)
	}
	topts, err = txutil.PrepareTransactOpts(topts, s.signer.EVMAddress(), ctx, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("transactor: %w: %w", ErrInvalidArgument, err)
	}
	nonce, release, err := s.nonces.Acquire(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("nonce: %w", err)
	}
	if release == nil {
		return nil, nil, fmt.Errorf("nonce: %w: nonce manager returned nil release", ErrInvalidArgument)
	}
	topts.Nonce = new(big.Int).SetUint64(nonce)
	return topts, release, nil
}

func (s *Service) signAndSend(ctx context.Context, opts *bind.TransactOpts, build func(*bind.TransactOpts) (*ethtypes.Transaction, error)) (*ethtypes.Transaction, error) {
	tx, err := txutil.SignAndSend(ctx, s.backend, opts, build)
	if err != nil && tx != nil {
		err = &BroadcastError{Transaction: tx, Cause: err}
	}
	return tx, err
}

// WaitForTransaction waits for an existing transaction without broadcasting or
// requiring a signer. Non-positive WithWait values select five minutes;
// WithOnSubmitted is ignored. Errors retain the hash; Receipt is set only after
// the requested confirmations, including for a failed transaction. A hash does
// not prove broadcast, and a timeout does not prove that the transaction does
// not exist.
func (s *Service) WaitForTransaction(ctx context.Context, hash common.Hash, opts ...WriteOption) (*WriteResult, error) {
	if err := s.checkInit(); err != nil {
		return nil, fmt.Errorf("spregistry.WaitForTransaction: %w", err)
	}
	if hash == (common.Hash{}) {
		return nil, fmt.Errorf("spregistry.WaitForTransaction: %w: zero transaction hash", ErrInvalidArgument)
	}
	if s.backend == nil {
		return nil, fmt.Errorf("spregistry.WaitForTransaction: %w", ErrWriteNotConfigured)
	}
	cfg := newWriteConfig(opts)
	if cfg.waitTimeout <= 0 {
		cfg.waitTimeout = txutil.DefaultReceiptWaitConfig().Timeout
	}
	res := &WriteResult{Hash: hash}
	receipt, err := txutil.AwaitReceipt(ctx, s.backend, hash, cfg.waitTimeout, cfg.confirmations)
	res.Receipt = receipt
	if err != nil {
		return res, fmt.Errorf("spregistry.WaitForTransaction: %w", err)
	}
	return res, nil
}

// finalize applies WriteOption post-broadcast semantics: it returns the
// transaction hash immediately, unless the caller asked to wait for a
// receipt (WithWait). When the transaction reverts on-chain, the returned
// error wraps ErrTxFailed and the receipt is still populated for inspection.
func (s *Service) finalize(ctx context.Context, tx *ethtypes.Transaction, opts []WriteOption) (*WriteResult, error) {
	cfg := newWriteConfig(opts)
	res := &WriteResult{Hash: tx.Hash()}
	if cfg.onSubmitted != nil {
		cfg.onSubmitted(res.Hash)
	}
	if cfg.waitTimeout <= 0 {
		return res, nil
	}
	receipt, err := txutil.AwaitReceipt(ctx, s.backend, tx.Hash(), cfg.waitTimeout, cfg.confirmations)
	if err != nil {
		if errors.Is(err, txutil.ErrTxFailed) {
			res.Receipt = receipt
		}
		return res, fmt.Errorf("wait receipt: %w", err)
	}
	res.Receipt = receipt
	return res, nil
}

// GetProvider returns the provider by ID or an error wrapping [ErrNotFound]
// when the provider does not exist.
func (s *Service) GetProvider(ctx context.Context, providerID types.BigInt) (*ProviderInfo, error) {
	if err := s.checkInit(); err != nil {
		return nil, err
	}
	if providerID.IsZero() {
		return nil, fmt.Errorf("spregistry.GetProvider: %w: zero providerID", ErrInvalidArgument)
	}
	v, err := s.contract.GetProvider(&bind.CallOpts{Context: ctx}, providerID.Big())
	if err != nil {
		if isProviderNotFound(err) {
			return nil, fmt.Errorf("spregistry.GetProvider: %w", ErrNotFound)
		}
		return nil, fmt.Errorf("spregistry.GetProvider: %w", err)
	}
	if (v.Info.ServiceProvider == common.Address{}) {
		return nil, fmt.Errorf("spregistry.GetProvider: %w", ErrNotFound)
	}
	info, err := fromRawView(v)
	if err != nil {
		return nil, fmt.Errorf("spregistry.GetProvider: %w", err)
	}
	return info, nil
}

// GetProviderByAddress returns the provider whose current or former
// serviceProvider is addr; compare the returned ServiceProvider with addr to
// tell them apart. Returns an error wrapping ErrNotFound when no provider is
// registered for that address.
func (s *Service) GetProviderByAddress(ctx context.Context, addr common.Address) (*ProviderInfo, error) {
	if err := s.checkInit(); err != nil {
		return nil, err
	}
	if (addr == common.Address{}) {
		return nil, fmt.Errorf("spregistry.GetProviderByAddress: %w: zero address", ErrInvalidArgument)
	}
	v, err := s.contract.GetProviderByAddress(&bind.CallOpts{Context: ctx}, addr)
	if err != nil {
		return nil, fmt.Errorf("spregistry.GetProviderByAddress: %w", err)
	}
	if (v.Info.ServiceProvider == common.Address{}) {
		return nil, fmt.Errorf("spregistry.GetProviderByAddress: %w", ErrNotFound)
	}
	info, err := fromRawView(v)
	if err != nil {
		return nil, fmt.Errorf("spregistry.GetProviderByAddress: %w", err)
	}
	return info, nil
}

// GetProviderIDByAddress returns the provider ID for addr. Returns a zero ID
// when addr is not registered (contract convention).
func (s *Service) GetProviderIDByAddress(ctx context.Context, addr common.Address) (types.BigInt, error) {
	if err := s.checkInit(); err != nil {
		return types.BigInt{}, err
	}
	if (addr == common.Address{}) {
		return types.BigInt{}, fmt.Errorf("spregistry.GetProviderIDByAddress: %w: zero address", ErrInvalidArgument)
	}
	id, err := s.contract.GetProviderIdByAddress(&bind.CallOpts{Context: ctx}, addr)
	if err != nil {
		return types.BigInt{}, fmt.Errorf("spregistry.GetProviderIDByAddress: %w", err)
	}
	if id == nil || id.Sign() == 0 {
		return types.BigInt{}, nil
	}
	pid, err := idconv.FromBig("providerID", id)
	if err != nil {
		return types.BigInt{}, fmt.Errorf("spregistry.GetProviderIDByAddress: %w", err)
	}
	return pid, nil
}

// IsProviderActive returns true if the provider id is registered AND active.
func (s *Service) IsProviderActive(ctx context.Context, providerID types.BigInt) (bool, error) {
	if err := s.checkInit(); err != nil {
		return false, err
	}
	if providerID.IsZero() {
		return false, fmt.Errorf("spregistry.IsProviderActive: %w: zero providerID", ErrInvalidArgument)
	}
	ok, err := s.contract.IsProviderActive(&bind.CallOpts{Context: ctx}, providerID.Big())
	if err != nil {
		if isProviderNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("spregistry.IsProviderActive: %w", err)
	}
	return ok, nil
}

// IsRegisteredProvider reports whether addr is the current or a former
// serviceProvider of an active provider.
func (s *Service) IsRegisteredProvider(ctx context.Context, addr common.Address) (bool, error) {
	if err := s.checkInit(); err != nil {
		return false, err
	}
	if (addr == common.Address{}) {
		return false, fmt.Errorf("spregistry.IsRegisteredProvider: %w: zero address", ErrInvalidArgument)
	}
	ok, err := s.contract.IsRegisteredProvider(&bind.CallOpts{Context: ctx}, addr)
	if err != nil {
		return false, fmt.Errorf("spregistry.IsRegisteredProvider: %w", err)
	}
	return ok, nil
}

// GetProviderCount returns the total number of registered providers
// (active + inactive).
func (s *Service) GetProviderCount(ctx context.Context) (*big.Int, error) {
	if err := s.checkInit(); err != nil {
		return nil, err
	}
	n, err := s.contract.GetProviderCount(&bind.CallOpts{Context: ctx})
	if err != nil {
		return nil, fmt.Errorf("spregistry.GetProviderCount: %w", err)
	}
	return n, nil
}

// GetActiveProviderCount returns the number of providers whose IsActive flag
// is true.
func (s *Service) GetActiveProviderCount(ctx context.Context) (*big.Int, error) {
	if err := s.checkInit(); err != nil {
		return nil, err
	}
	n, err := s.contract.ActiveProviderCount(&bind.CallOpts{Context: ctx})
	if err != nil {
		return nil, fmt.Errorf("spregistry.GetActiveProviderCount: %w", err)
	}
	return n, nil
}

// GetPDPProvider returns the provider + decoded PDP offering for providerID.
// Returns an error wrapping [ErrNotFound] when the provider does not exist
// or has no active PDP product.
func (s *Service) GetPDPProvider(ctx context.Context, providerID types.BigInt) (*PDPProvider, error) {
	if err := s.checkInit(); err != nil {
		return nil, err
	}
	if providerID.IsZero() {
		return nil, fmt.Errorf("spregistry.GetPDPProvider: %w: zero providerID", ErrInvalidArgument)
	}
	v, err := s.contract.GetProviderWithProduct(&bind.CallOpts{Context: ctx}, providerID.Big(), uint8(ProductTypePDP))
	if err != nil {
		if isProviderNotFound(err) {
			return nil, fmt.Errorf("spregistry.GetPDPProvider: %w", ErrNotFound)
		}
		return nil, fmt.Errorf("spregistry.GetPDPProvider: %w", err)
	}
	if (v.ProviderInfo.ServiceProvider == common.Address{}) {
		return nil, fmt.Errorf("spregistry.GetPDPProvider: %w", ErrNotFound)
	}
	if !hasActivePDPProduct(v) {
		return nil, fmt.Errorf("spregistry.GetPDPProvider: %w", ErrNotFound)
	}
	provider, err := decodeProviderWithProduct(v)
	if err != nil {
		return nil, fmt.Errorf("spregistry.GetPDPProvider: %w", err)
	}
	return provider, nil
}

// GetPDPProviderByAddress returns the PDP provider whose current or former
// service-provider address is addr.
func (s *Service) GetPDPProviderByAddress(ctx context.Context, addr common.Address) (*PDPProvider, error) {
	if err := s.checkInit(); err != nil {
		return nil, err
	}
	if (addr == common.Address{}) {
		return nil, fmt.Errorf("spregistry.GetPDPProviderByAddress: %w: zero address", ErrInvalidArgument)
	}
	providerID, err := s.GetProviderIDByAddress(ctx, addr)
	if err != nil {
		return nil, fmt.Errorf("spregistry.GetPDPProviderByAddress: %w", err)
	}
	if providerID.IsZero() {
		return nil, fmt.Errorf("spregistry.GetPDPProviderByAddress: %w", ErrNotFound)
	}
	provider, err := s.GetPDPProvider(ctx, providerID)
	if err != nil {
		return nil, fmt.Errorf("spregistry.GetPDPProviderByAddress: %w", err)
	}
	return provider, nil
}

// GetPDPProviders lists PDP providers with pagination. When onlyActive is
// true the registry filters out inactive providers BEFORE applying offset
// and limit (matches the contract semantics). opts.Limit must be > 0; use
// IterateAllPDPProviders for unbounded traversal.
// Empty registry slots are skipped. Advance by the requested limit while
// HasMore is true, even on an empty page. A nonempty record with ID zero
// invalidates the whole page.
func (s *Service) GetPDPProviders(ctx context.Context, onlyActive bool, opts types.ListOptions) (*PaginatedPDPProviders, error) {
	if err := s.checkInit(); err != nil {
		return nil, err
	}
	if err := opts.Validate(); err != nil {
		return nil, fmt.Errorf("spregistry.GetPDPProviders: %w: %w", ErrInvalidArgument, err)
	}
	offsetBig := new(big.Int).SetUint64(opts.Offset)
	limitBig := new(big.Int).SetUint64(opts.Limit)
	raw, err := s.contract.GetProvidersByProductType(&bind.CallOpts{Context: ctx}, uint8(ProductTypePDP), onlyActive, offsetBig, limitBig)
	if err != nil {
		return nil, fmt.Errorf("spregistry.GetPDPProviders: %w", err)
	}
	out := &PaginatedPDPProviders{HasMore: raw.HasMore, Providers: make([]PDPProvider, 0, len(raw.Providers))}
	for _, p := range raw.Providers {
		if p.ProviderId != nil && p.ProviderId.Sign() == 0 {
			if p.ProviderInfo != (spr.ServiceProviderRegistryStorageServiceProviderInfo{}) ||
				p.Product.ProductType != 0 || p.Product.IsActive ||
				len(p.Product.CapabilityKeys) != 0 || len(p.ProductCapabilityValues) != 0 {
				return nil, errors.New("spregistry.GetPDPProviders: nonempty provider record with zero ID")
			}
			continue
		}
		dec, err := decodeProviderWithProduct(p)
		if err != nil {
			return nil, fmt.Errorf("spregistry.GetPDPProviders: %w", err)
		}
		out.Providers = append(out.Providers, *dec)
	}
	return out, nil
}

// GetPDPProvidersByIDs returns PDP providers for the given ids using serial,
// size-limited Multicall3 batches. Failed, missing, or non-PDP entries are
// skipped.
func (s *Service) GetPDPProvidersByIDs(ctx context.Context, providerIDs []types.BigInt) ([]PDPProvider, error) {
	if err := s.checkInit(); err != nil {
		return nil, err
	}
	if len(providerIDs) == 0 {
		return []PDPProvider{}, nil
	}
	registryABI, err := spr.SPRegistryMetaData.GetAbi()
	if err != nil {
		return nil, fmt.Errorf("spregistry.GetPDPProvidersByIDs: parse ABI: %w", err)
	}
	calls := make([]iabi.Call3, len(providerIDs))
	for i, providerID := range providerIDs {
		data, err := registryABI.Pack("getProviderWithProduct", providerID.Big(), uint8(ProductTypePDP))
		if err != nil {
			return nil, fmt.Errorf("spregistry.GetPDPProvidersByIDs: pack call %d: %w", i, err)
		}
		calls[i] = iabi.Call3{
			Target:       s.addr,
			AllowFailure: true,
			CallData:     data,
		}
	}
	results, err := iabi.BatchCallChunked(ctx, s.caller, calls, s.maxMulticallCalls)
	if err != nil {
		return nil, fmt.Errorf("spregistry.GetPDPProvidersByIDs: batch call: %w", err)
	}
	if len(results) != len(providerIDs) {
		return nil, fmt.Errorf("spregistry.GetPDPProvidersByIDs: expected %d results, got %d", len(providerIDs), len(results))
	}
	method := registryABI.Methods["getProviderWithProduct"]
	out := make([]PDPProvider, 0, len(results))
	for i, result := range results {
		if !result.Success {
			continue
		}
		if len(result.ReturnData) == 0 {
			return nil, fmt.Errorf("spregistry.GetPDPProvidersByIDs: result %d: empty return data", i)
		}
		values, err := method.Outputs.Unpack(result.ReturnData)
		if err != nil {
			return nil, fmt.Errorf("spregistry.GetPDPProvidersByIDs: unpack result %d: %w", i, err)
		}
		if len(values) != 1 {
			return nil, fmt.Errorf("spregistry.GetPDPProvidersByIDs: result %d: expected 1 output, got %d", i, len(values))
		}
		raw := *gethabi.ConvertType(values[0], new(spr.ServiceProviderRegistryStorageProviderWithProduct)).(*spr.ServiceProviderRegistryStorageProviderWithProduct)
		if (raw.ProviderInfo.ServiceProvider == common.Address{}) {
			continue
		}
		if !hasActivePDPProduct(raw) {
			continue
		}
		provider, err := decodeProviderWithProduct(raw)
		if err != nil {
			return nil, fmt.Errorf("spregistry.GetPDPProvidersByIDs: decode result %d: %w", i, err)
		}
		out = append(out, *provider)
	}
	return out, nil
}

// GetProvidersByIDs returns the provider records for the given ids, in the
// same order. Entries whose validIds flag was false come back as nil.
// An empty input slice returns an empty (non-nil) result slice.
func (s *Service) GetProvidersByIDs(ctx context.Context, providerIDs []types.BigInt) ([]*ProviderInfo, error) {
	if err := s.checkInit(); err != nil {
		return nil, err
	}
	if len(providerIDs) == 0 {
		return []*ProviderInfo{}, nil
	}
	bigIDs := idconv.BigSlice(providerIDs)
	raw, err := s.contract.GetProvidersByIds(&bind.CallOpts{Context: ctx}, bigIDs)
	if err != nil {
		return nil, fmt.Errorf("spregistry.GetProvidersByIDs: %w", err)
	}
	if len(raw.ValidIds) != len(providerIDs) || len(raw.ProviderInfos) != len(providerIDs) {
		return nil, fmt.Errorf("spregistry.GetProvidersByIDs: malformed response: got %d valid_ids and %d provider_infos for %d requested ids", len(raw.ValidIds), len(raw.ProviderInfos), len(providerIDs))
	}
	out := make([]*ProviderInfo, len(providerIDs))
	for i := range providerIDs {
		if !raw.ValidIds[i] {
			continue
		}
		info, err := fromRawView(raw.ProviderInfos[i])
		if err != nil {
			return nil, fmt.Errorf("spregistry.GetProvidersByIDs: %w", err)
		}
		out[i] = info
	}
	return out, nil
}

// SelectActivePDPProviders fetches all active PDP providers (handling
// pagination internally), applies f, and returns the survivors sorted
// deterministically by provider ID (ascending). This is the entry point
// that storage uses for provider selection; it deliberately avoids exposing
// raw pagination to the caller.
//
// Filter semantics (all conditions are ANDed):
//   - PieceSizeBytes: provider must satisfy
//     minPieceSizeInBytes ≤ PieceSizeBytes ≤ maxPieceSizeInBytes.
//     When maxPieceSizeInBytes is zero the upper bound is skipped.
//   - PaymentToken: when non-nil, provider must declare exactly this
//     payment token address. The zero address is a valid value and
//     means FIL, matching the on-chain/TS semantics.
//   - ExcludeIDs: providers whose ID appears in this slice are removed.
//
// An error is returned if pagination exceeds maxSelectPages to guard against
// a misbehaving RPC that returns HasMore=true indefinitely.
func (s *Service) SelectActivePDPProviders(ctx context.Context, f ProviderFilter) ([]PDPProvider, error) {
	if err := s.checkInit(); err != nil {
		return nil, err
	}
	const (
		pageSize       = 50
		maxSelectPages = 200 // safety cap: 200 × 50 = 10 000 providers
	)

	excludeSet := make(map[string]struct{}, len(f.ExcludeIDs))
	for _, id := range f.ExcludeIDs {
		excludeSet[idconv.Key(id)] = struct{}{}
	}

	var all []PDPProvider
	offset := uint64(0)
	for page := 0; ; page++ {
		if page >= maxSelectPages {
			return nil, fmt.Errorf("spregistry.SelectActivePDPProviders: pagination exceeded %d pages; possible RPC misbehaviour", maxSelectPages)
		}
		result, err := s.GetPDPProviders(ctx, true, types.ListOptions{Offset: offset, Limit: pageSize})
		if err != nil {
			return nil, fmt.Errorf("spregistry.SelectActivePDPProviders: %w", err)
		}
		for _, p := range result.Providers {
			if matchesFilter(p, f, excludeSet) {
				all = append(all, p)
			}
		}
		if !result.HasMore {
			break
		}
		offset += pageSize
	}

	if len(all) < 2 {
		return all, nil
	}

	order := make([]int, len(all))
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int {
		return all[a].Info.ID.Cmp(all[b].Info.ID)
	})

	sorted := make([]PDPProvider, len(all))
	for i, idx := range order {
		sorted[i] = all[idx]
	}
	return sorted, nil
}

// matchesFilter returns true when p satisfies all criteria in f.
// Providers with a zero ID are always rejected.
func matchesFilter(p PDPProvider, f ProviderFilter, excludeSet map[string]struct{}) bool {
	if p.Info.ID.IsZero() {
		return false
	}
	if _, excluded := excludeSet[idconv.Key(p.Info.ID)]; excluded {
		return false
	}
	if f.PieceSizeBytes != nil && f.PieceSizeBytes.Sign() > 0 {
		if p.Offering.MinPieceSizeInBytes != nil && p.Offering.MinPieceSizeInBytes.Sign() > 0 {
			if f.PieceSizeBytes.Cmp(p.Offering.MinPieceSizeInBytes) < 0 {
				return false
			}
		}
		if p.Offering.MaxPieceSizeInBytes != nil && p.Offering.MaxPieceSizeInBytes.Sign() > 0 {
			if f.PieceSizeBytes.Cmp(p.Offering.MaxPieceSizeInBytes) > 0 {
				return false
			}
		}
	}
	if f.PaymentToken != nil {
		if p.Offering.PaymentTokenAddress != *f.PaymentToken {
			return false
		}
	}
	return true
}

// --- helpers ---

func fromRawView(v spr.ServiceProviderRegistryServiceProviderInfoView) (*ProviderInfo, error) {
	id, err := idconv.FromBig("providerID", v.ProviderId)
	if err != nil {
		return nil, err
	}
	return &ProviderInfo{
		ID:              id,
		ServiceProvider: v.Info.ServiceProvider,
		Payee:           v.Info.Payee,
		Name:            v.Info.Name,
		Description:     v.Info.Description,
		IsActive:        v.Info.IsActive,
	}, nil
}

func decodeProviderWithProduct(v spr.ServiceProviderRegistryStorageProviderWithProduct) (*PDPProvider, error) {
	caps := CapabilitiesListToMap(v.Product.CapabilityKeys, v.ProductCapabilityValues)
	off, err := DecodePDPOffering(caps)
	if err != nil {
		return nil, fmt.Errorf("spregistry.decodeProviderWithProduct: %w", err)
	}
	id, err := idconv.FromBig("providerID", v.ProviderId)
	if err != nil {
		return nil, fmt.Errorf("spregistry.decodeProviderWithProduct: %w", err)
	}
	return &PDPProvider{
		Info: ProviderInfo{
			ID:              id,
			ServiceProvider: v.ProviderInfo.ServiceProvider,
			Payee:           v.ProviderInfo.Payee,
			Name:            v.ProviderInfo.Name,
			Description:     v.ProviderInfo.Description,
			IsActive:        v.ProviderInfo.IsActive,
		},
		Product: ServiceProduct{
			ProductType:    ProductType(v.Product.ProductType),
			CapabilityKeys: v.Product.CapabilityKeys,
			IsActive:       v.Product.IsActive,
		},
		Offering: off,
	}, nil
}

func hasActivePDPProduct(v spr.ServiceProviderRegistryStorageProviderWithProduct) bool {
	return v.Product.IsActive && len(v.Product.CapabilityKeys) > 0
}

func isProviderNotFound(err error) bool {
	if rpcErr, ok := errors.AsType[rpc.DataError](err); ok {
		raw := rpcErr.ErrorData()
		encoded, ok := raw.(string)
		if raw != nil && !ok {
			return false
		}
		if encoded != "" && !strings.EqualFold(encoded, "0x") {
			data, decodeErr := hexutil.Decode(encoded)
			if decodeErr != nil {
				return false
			}
			reason, unpackErr := gethabi.UnpackRevert(data)
			return unpackErr == nil && isMissingProviderReason(reason)
		}
	}
	for ; err != nil; err = errors.Unwrap(err) {
		msg := err.Error()
		if reason, ok := strings.CutPrefix(msg, "execution reverted: "); ok {
			return isMissingProviderReason(reason)
		}
		if strings.HasPrefix(msg, "message execution failed (exit=[") {
			_, rest, ok := strings.Cut(msg, "], revert reason=[Error(")
			reason, _, closed := strings.Cut(rest, ")]")
			return ok && closed && isMissingProviderReason(reason)
		}
	}
	return false
}

func isMissingProviderReason(reason string) bool {
	return reason == "Provider does not exist" || reason == "Provider not found"
}
