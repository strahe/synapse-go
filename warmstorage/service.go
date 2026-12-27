package warmstorage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/big"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"

	iabi "github.com/strahe/synapse-go/internal/abi"
	"github.com/strahe/synapse-go/internal/contracts/fwss"
	"github.com/strahe/synapse-go/internal/contracts/fwssview"
	"github.com/strahe/synapse-go/internal/contracts/pdpverifier"
	"github.com/strahe/synapse-go/internal/fwssrecovery"
	"github.com/strahe/synapse-go/internal/idconv"
	"github.com/strahe/synapse-go/internal/ifaceutil"
	"github.com/strahe/synapse-go/internal/txutil"
	"github.com/strahe/synapse-go/signer"
	"github.com/strahe/synapse-go/types"
)

// EthClient provides the Ethereum contract calls used for WarmStorage reads.
// The root Client supplies its configured Ethereum client.
type EthClient interface {
	bind.ContractCaller
}

// Backend extends EthClient with the Ethereum RPC methods used for writes. The
// root Client supplies its configured Ethereum client.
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

// Service provides read access to FilecoinWarmStorageService (FWSS) and its
// companion StateView contract, plus a small number of writes that are
// semantically owned by the WarmStorage contract (TopUpCDNPaymentRails).
//
// Most writes still flow through the payments service or the curio HTTP
// client. FWSS is invoked here for queries that back SDK decisions
// (service pricing, dataset existence, provider approval, dataset
// management checks).
type Service struct {
	caller            EthClient
	backend           Backend
	chainID           types.ChainID
	fwssAddr          common.Address
	viewAddr          common.Address
	pdpVerifierAdr    common.Address
	fwssBind          *fwss.FWSSCaller
	viewBind          *fwssview.FWSSViewCaller
	pdpBind           *pdpverifier.PDPVerifierCaller
	fwssWrite         *fwss.FWSSTransactor
	signer            signer.EVMSigner
	nonces            NonceManager
	logger            *slog.Logger
	lifecycle         interface{ CheckClosed() error }
	maxMulticallCalls int
}

// Options bundle the caller and contract addresses.
type Options struct {
	// Client is required; nil and typed-nil are invalid.
	Client       EthClient
	FWSS         common.Address
	ViewContract common.Address
	// PDPVerifier is the PDPVerifier contract address. Optional. Required
	// only for methods that call PDPVerifier directly (ValidateDataSet,
	// GetActivePieceCount, HasActivePieces, GetScheduledRemovals, and the
	// isLive / listener decorators on GetClientDataSetsWithDetails).
	PDPVerifier common.Address
	// ChainID is required only when writes are used (TopUpCDNPaymentRails).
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

// New creates a Service. Both FWSS and ViewContract addresses are required.
// The root synapse Client supplies the canonical chain addresses; low-level
// callers must provide the addresses they want this Service to use.
func New(opts Options) (*Service, error) {
	opts.Client = ifaceutil.NormalizeNil(opts.Client)
	opts.Backend = ifaceutil.NormalizeNil(opts.Backend)
	opts.Signer = ifaceutil.NormalizeNil(opts.Signer)
	if opts.Client == nil {
		return nil, fmt.Errorf("warmstorage.New: %w: nil Client", ErrInvalidArgument)
	}
	if (opts.FWSS == common.Address{}) {
		return nil, fmt.Errorf("warmstorage.New: %w: zero FWSS address", ErrInvalidArgument)
	}
	if (opts.ViewContract == common.Address{}) {
		return nil, fmt.Errorf("warmstorage.New: %w: zero ViewContract address", ErrInvalidArgument)
	}
	if opts.MaxMulticallCalls < 0 {
		return nil, fmt.Errorf("warmstorage.New: %w: MaxMulticallCalls must be >= 0", ErrInvalidArgument)
	}
	maxMulticallCalls := opts.MaxMulticallCalls
	if maxMulticallCalls == 0 {
		maxMulticallCalls = iabi.DefaultMaxMulticallCalls
	}
	fb, err := fwss.NewFWSSCaller(opts.FWSS, opts.Client)
	if err != nil {
		return nil, fmt.Errorf("warmstorage.New: bind fwss: %w", err)
	}
	vb, err := fwssview.NewFWSSViewCaller(opts.ViewContract, opts.Client)
	if err != nil {
		return nil, fmt.Errorf("warmstorage.New: bind fwssview: %w", err)
	}
	s := &Service{
		caller:            opts.Client,
		backend:           opts.Backend,
		chainID:           opts.ChainID,
		fwssAddr:          opts.FWSS,
		viewAddr:          opts.ViewContract,
		pdpVerifierAdr:    opts.PDPVerifier,
		fwssBind:          fb,
		viewBind:          vb,
		signer:            opts.Signer,
		logger:            opts.Logger,
		nonces:            ifaceutil.NormalizeNil(opts.NonceManager),
		lifecycle:         ifaceutil.NormalizeNil(opts.Lifecycle),
		maxMulticallCalls: maxMulticallCalls,
	}
	if (opts.PDPVerifier != common.Address{}) {
		pb, err := pdpverifier.NewPDPVerifierCaller(opts.PDPVerifier, opts.Client)
		if err != nil {
			return nil, fmt.Errorf("warmstorage.New: bind pdpverifier: %w", err)
		}
		s.pdpBind = pb
	}
	if opts.Backend != nil {
		tw, err := fwss.NewFWSSTransactor(opts.FWSS, opts.Backend)
		if err != nil {
			return nil, fmt.Errorf("warmstorage.New: bind fwss transactor: %w", err)
		}
		s.fwssWrite = tw
	}
	if s.nonces == nil && s.signer != nil && s.backend != nil {
		s.nonces = txutil.NewNonceManager(opts.Backend, s.signer.EVMAddress())
	}
	return s, nil
}

// FWSSAddress returns the configured FWSS contract address.
func (s *Service) FWSSAddress() common.Address { return s.fwssAddr }

// ViewAddress returns the configured StateView contract address.
func (s *Service) ViewAddress() common.Address { return s.viewAddr }

// PDPVerifierAddress returns the configured PDPVerifier address. Zero when
// the Service was constructed without a PDPVerifier.
func (s *Service) PDPVerifierAddress() common.Address { return s.pdpVerifierAdr }

// PriceList is the canonical warm-storage pricing view. All amounts are in
// base units of the payment token.
type PriceList struct {
	Token   common.Address
	Rates   PriceListRates
	Fees    PriceListFees
	Lockups PriceListLockups
}

// PriceListRates contains recurring storage and egress rates.
type PriceListRates struct {
	StoragePerTiBPerMonth *big.Int
	DatasetFeePerMonth    *big.Int
	CDNEgressPerTiB       *big.Int
	CacheMissEgressPerTiB *big.Int
}

// PriceListFees contains one-time operation fees.
type PriceListFees struct {
	CreateDataSetFee         *big.Int
	AddPiecesBaseFee         *big.Int
	AddPiecesPerPieceFee     *big.Int
	SchedulePieceRemovalsFee *big.Int
	TerminateFee             *big.Int
}

// PriceListLockups contains required lockup amounts and periods.
type PriceListLockups struct {
	LifecycleReserveTarget *big.Int
	ReplenishThreshold     *big.Int
	DefaultLockupPeriod    *big.Int
	CDNLockupAmount        *big.Int
	CacheMissLockupAmount  *big.Int
	CDNLockupPeriod        *big.Int
}

// GetPriceList returns the canonical warm-storage price list.
func (s *Service) GetPriceList(ctx context.Context) (*PriceList, error) {
	if err := s.checkInit(); err != nil {
		return nil, err
	}
	p, err := s.viewBind.GetPriceList(&bind.CallOpts{Context: ctx})
	if err != nil {
		return nil, fmt.Errorf("warmstorage.GetPriceList: %w", err)
	}
	return &PriceList{
		Token: p.Token,
		Rates: PriceListRates{
			StoragePerTiBPerMonth: copyBigInt(p.Rates.StoragePerTibPerMonth),
			DatasetFeePerMonth:    copyBigInt(p.Rates.DatasetFeePerMonth),
			CDNEgressPerTiB:       copyBigInt(p.Rates.CdnEgressPerTib),
			CacheMissEgressPerTiB: copyBigInt(p.Rates.CacheMissEgressPerTib),
		},
		Fees: PriceListFees{
			CreateDataSetFee:         copyBigInt(p.Fees.CreateDataSetFee),
			AddPiecesBaseFee:         copyBigInt(p.Fees.AddPiecesBaseFee),
			AddPiecesPerPieceFee:     copyBigInt(p.Fees.AddPiecesPerPieceFee),
			SchedulePieceRemovalsFee: copyBigInt(p.Fees.SchedulePieceRemovalsFee),
			TerminateFee:             copyBigInt(p.Fees.TerminateFee),
		},
		Lockups: PriceListLockups{
			LifecycleReserveTarget: copyBigInt(p.Lockups.LifecycleReserveTarget),
			ReplenishThreshold:     copyBigInt(p.Lockups.ReplenishThreshold),
			DefaultLockupPeriod:    copyBigInt(p.Lockups.DefaultLockupPeriod),
			CDNLockupAmount:        copyBigInt(p.Lockups.CdnLockupAmount),
			CacheMissLockupAmount:  copyBigInt(p.Lockups.CacheMissLockupAmount),
			CDNLockupPeriod:        copyBigInt(p.Lockups.CdnLockupPeriod),
		},
	}, nil
}

// DataSetInfo is the FWSS record for one data set.
type DataSetInfo struct {
	DataSetID       types.BigInt
	PDPRailID       types.BigInt // payment rail for PDP proofs
	CacheMissRailID types.BigInt // payment rail for cache-miss egress
	CDNRailID       types.BigInt // payment rail for CDN egress
	Payer           common.Address
	Payee           common.Address
	ServiceProvider common.Address
	CommissionBps   *big.Int     // commission rate in basis points (out of 10 000)
	ClientDataSetID types.BigInt // caller-assigned ID used in EIP-712 payloads
	PDPEndEpoch     types.Epoch  // epoch at which PDP service expires; 0 = indefinite
	ProviderID      types.BigInt // storage provider ID
	// PendingOneTimePayments is the operation-fee total waiting to be paid from
	// the lifecycle reserve.
	PendingOneTimePayments *big.Int
	// LifecycleReserveBalance is the current fixed lockup balance available for
	// lifecycle operation fees.
	LifecycleReserveBalance *big.Int
	// StorageTermsID is zero for the default USDFC terms and nil if unknown.
	StorageTermsID *common.Hash
}

// HasDefaultStorageTerms reports whether the data set uses the default USDFC terms.
func (d *DataSetInfo) HasDefaultStorageTerms() bool {
	return d != nil && d.StorageTermsID != nil && *d.StorageTermsID == (common.Hash{})
}

func toDataSetInfo(v fwss.DataSetInfoViewV2) (*DataSetInfo, error) {
	dsID, err := idconv.FromBig("DataSetID", v.DataSetId)
	if err != nil {
		return nil, err
	}
	pdpRail, err := idconv.FromBig("PDPRailID", v.PdpRailId)
	if err != nil {
		return nil, err
	}
	cacheRail, err := idconv.FromBig("CacheMissRailID", v.CacheMissRailId)
	if err != nil {
		return nil, err
	}
	cdnRail, err := idconv.FromBig("CDNRailID", v.CdnRailId)
	if err != nil {
		return nil, err
	}
	endEpoch, err := epochFromBig("PDPEndEpoch", v.PdpEndEpoch)
	if err != nil {
		return nil, err
	}
	provID, err := idconv.FromBig("ProviderID", v.ProviderId)
	if err != nil {
		return nil, err
	}
	clientDataSetID, err := idconv.FromBig("ClientDataSetID", v.ClientDataSetId)
	if err != nil {
		return nil, err
	}
	return &DataSetInfo{
		DataSetID:               dsID,
		PDPRailID:               pdpRail,
		CacheMissRailID:         cacheRail,
		CDNRailID:               cdnRail,
		Payer:                   v.Payer,
		Payee:                   v.Payee,
		ServiceProvider:         v.ServiceProvider,
		CommissionBps:           copyBigInt(v.CommissionBps),
		ClientDataSetID:         clientDataSetID,
		PDPEndEpoch:             endEpoch,
		ProviderID:              provID,
		PendingOneTimePayments:  copyBigInt(v.PendingOneTimePayments),
		LifecycleReserveBalance: copyBigInt(v.LifecycleReserveBalance),
		StorageTermsID:          new(common.Hash(v.StorageTermsId)),
	}, nil
}

func copyBigInt(v *big.Int) *big.Int {
	if v == nil {
		return nil
	}
	return new(big.Int).Set(v)
}

func epochFromBig(name string, v *big.Int) (types.Epoch, error) {
	if v == nil {
		return 0, fmt.Errorf("%s: nil", name)
	}
	if v.Sign() < 0 {
		return 0, fmt.Errorf("%s: negative: %s", name, v.String())
	}
	if !v.IsUint64() {
		return 0, fmt.Errorf("%s: exceeds uint64: %s", name, v.String())
	}
	return types.Epoch(v.Uint64()), nil
}

// GetDataSet returns the data set record for dataSetID. Returns an error
// wrapping ErrNotFound when no such data set exists (the contract convention
// is pdpRailId == 0 for "not found"). RPC or ABI errors are wrapped and
// propagated as-is.
func (s *Service) GetDataSet(ctx context.Context, dataSetID types.BigInt) (*DataSetInfo, error) {
	return s.getDataSet(ctx, "warmstorage.GetDataSet", dataSetID, nil)
}

// GetDataSetAt is [Service.GetDataSet] at a specific block number, including block zero.
func (s *Service) GetDataSetAt(ctx context.Context, dataSetID types.BigInt, block uint64) (*DataSetInfo, error) {
	return s.getDataSet(ctx, "warmstorage.GetDataSetAt", dataSetID, new(big.Int).SetUint64(block))
}

func (s *Service) getDataSet(ctx context.Context, op string, dataSetID types.BigInt, block *big.Int) (*DataSetInfo, error) {
	if err := s.checkInit(); err != nil {
		return nil, err
	}
	if dataSetID.IsZero() {
		return nil, fmt.Errorf("%s: %w: zero dataSetID", op, ErrInvalidArgument)
	}
	v, err := s.fwssBind.GetDataSetV2(&bind.CallOpts{Context: ctx, BlockNumber: block}, dataSetID.Big())
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	return checkedDataSetInfo(op, v)
}

func checkedDataSetInfo(op string, v fwss.DataSetInfoViewV2) (*DataSetInfo, error) {
	if v.PdpRailId == nil || v.PdpRailId.Sign() == 0 {
		return nil, fmt.Errorf("%s: %w", op, ErrNotFound)
	}
	info, err := toDataSetInfo(v)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	return info, nil
}

// GetDataSetWithMetadata reads the data set and its metadata in one Multicall3
// request. A missing data set returns [ErrNotFound]. A present data set with
// no metadata returns a non-nil empty map.
func (s *Service) GetDataSetWithMetadata(ctx context.Context, dataSetID types.BigInt) (*DataSetInfo, map[string]string, error) {
	return s.getDataSetWithMetadata(ctx, "warmstorage.GetDataSetWithMetadata", dataSetID, nil)
}

// GetDataSetWithMetadataAt is [Service.GetDataSetWithMetadata] at a specific block number, including block zero.
func (s *Service) GetDataSetWithMetadataAt(ctx context.Context, dataSetID types.BigInt, block uint64) (*DataSetInfo, map[string]string, error) {
	return s.getDataSetWithMetadata(ctx, "warmstorage.GetDataSetWithMetadataAt", dataSetID, new(big.Int).SetUint64(block))
}

func (s *Service) getDataSetWithMetadata(ctx context.Context, op string, dataSetID types.BigInt, block *big.Int) (*DataSetInfo, map[string]string, error) {
	if err := s.checkInit(); err != nil {
		return nil, nil, err
	}
	if dataSetID.IsZero() {
		return nil, nil, fmt.Errorf("%s: %w: zero dataSetID", op, ErrInvalidArgument)
	}
	var metadata struct{ Keys, Values []string }
	view, err := s.readDataSetWithView(ctx, dataSetID, block, "getAllDataSetMetadata", &metadata, dataSetID.Big())
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", op, err)
	}
	info, err := checkedDataSetInfo(op, *view)
	if err != nil {
		return nil, nil, err
	}
	if !info.DataSetID.Equal(dataSetID) {
		return nil, nil, fmt.Errorf("%s: %w: unexpected data set ID %s, want %s", op, iabi.ErrInconsistentSnapshot, info.DataSetID.String(), dataSetID.String())
	}
	entries, err := dataSetMetadataMap(metadata.Keys, metadata.Values)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w: %w", op, iabi.ErrInconsistentSnapshot, err)
	}
	if len(entries) != len(metadata.Keys) {
		return nil, nil, fmt.Errorf("%s: %w: duplicate metadata key", op, iabi.ErrInconsistentSnapshot)
	}
	return info, entries, nil
}

// FindDataSetByClientDataSetID resolves a caller-owned client data-set ID to
// its current on-chain data-set record. ErrNotFound means no stable mapping is
// visible in the queried chain state. ErrDataSetCorrelationConflict means the
// ID was consumed but does not resolve to a matching record, so callers must
// not reuse it. Client data-set IDs share their payer-scoped namespace with
// add-pieces nonces and remain consumed after data-set deletion.
//
// A successful result reports current chain visibility only. It does not
// establish transaction finality or confirm that pieces from a combined
// create-and-add request were added.
func (s *Service) FindDataSetByClientDataSetID(
	ctx context.Context,
	payer common.Address,
	clientDataSetID types.BigInt,
) (*DataSetInfo, error) {
	const op = "warmstorage.FindDataSetByClientDataSetID"
	if err := s.checkInit(); err != nil {
		return nil, err
	}
	if payer == (common.Address{}) {
		return nil, fmt.Errorf("%s: %w: zero payer", op, ErrInvalidArgument)
	}

	dataSetID, consumed, err := s.clientNonceValue(ctx, payer, clientDataSetID)
	if err != nil {
		return nil, fmt.Errorf("%s: read client nonce: %w", op, err)
	}
	if !consumed {
		return nil, fmt.Errorf("%s: %w", op, ErrNotFound)
	}
	return s.confirmDataSetCorrelation(ctx, payer, clientDataSetID, dataSetID)
}

// AddedPieces is the on-chain record of one add-pieces submission.
type AddedPieces struct {
	DataSetID types.BigInt
	// PieceIDs lists the assigned piece IDs in submission order.
	PieceIDs []types.BigInt
}

// FindAddedPiecesByNonce resolves an add-pieces nonce to the data set and
// piece IDs recorded on-chain for that submission. The nonce of a
// create-and-add submission is the one in its add-pieces payload, not its
// client data-set ID. pieceCount is the number of pieces the nonce authorized;
// the record stores only the next piece ID.
//
// ErrNotFound means no record is visible in the queried chain state. It does
// not establish that the submission was rejected or that it cannot still be
// included. A record whose next piece ID is below pieceCount, including a
// create-data-set record, returns an error matching
// ErrDataSetCorrelationConflict. A successful result reports current chain
// visibility only and does not establish transaction finality.
func (s *Service) FindAddedPiecesByNonce(
	ctx context.Context,
	payer common.Address,
	nonce types.BigInt,
	pieceCount int,
) (*AddedPieces, error) {
	const op = "warmstorage.FindAddedPiecesByNonce"
	if err := s.checkInit(); err != nil {
		return nil, err
	}
	if payer == (common.Address{}) {
		return nil, fmt.Errorf("%s: %w: zero payer", op, ErrInvalidArgument)
	}
	if pieceCount < 1 {
		return nil, fmt.Errorf("%s: %w: pieceCount must be positive, got %d", op, ErrInvalidArgument, pieceCount)
	}

	raw, err := s.viewBind.ClientNonces(&bind.CallOpts{Context: ctx}, payer, nonce.Big())
	if err != nil {
		return nil, fmt.Errorf("%s: read client nonce: %w", op, err)
	}
	dataSetID, consumed, err := dataSetIDFromClientNonce(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	if !consumed {
		return nil, fmt.Errorf("%s: %w", op, ErrNotFound)
	}

	// The upper 128 bits hold the piece ID following the last one added. A
	// create-data-set record leaves them zero.
	next := new(big.Int).Rsh(raw, 128)
	count := big.NewInt(int64(pieceCount))
	if next.Cmp(count) < 0 {
		return nil, fmt.Errorf(
			"%s: %w: recorded next piece ID %s is below piece count %d",
			op,
			ErrDataSetCorrelationConflict,
			next.String(),
			pieceCount,
		)
	}
	first := new(big.Int).Sub(next, count)
	pieceIDs := make([]types.BigInt, pieceCount)
	for i := range pieceIDs {
		id, err := idconv.FromBig("PieceID", new(big.Int).Add(first, big.NewInt(int64(i))))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", op, err)
		}
		pieceIDs[i] = id
	}
	return &AddedPieces{DataSetID: dataSetID, PieceIDs: pieceIDs}, nil
}

func (s *Service) clientNonceValue(
	ctx context.Context,
	payer common.Address,
	clientDataSetID types.BigInt,
) (types.BigInt, bool, error) {
	raw, err := s.viewBind.ClientNonces(&bind.CallOpts{Context: ctx}, payer, clientDataSetID.Big())
	if err != nil {
		return types.BigInt{}, false, err
	}
	return dataSetIDFromClientNonce(raw)
}

func (s *Service) readDataSetWithView(
	ctx context.Context, dataSetID types.BigInt, block *big.Int, method string, out any, args ...any,
) (*fwss.DataSetInfoViewV2, error) {
	viewABI, err := fwssview.FWSSViewMetaData.GetAbi()
	if err != nil {
		return nil, fmt.Errorf("parse FWSSView ABI: %w", err)
	}
	viewCall, err := viewABI.Pack(method, args...)
	if err != nil {
		return nil, fmt.Errorf("pack %s: %w", method, err)
	}
	fwssABI, err := fwss.FWSSMetaData.GetAbi()
	if err != nil {
		return nil, fmt.Errorf("parse FWSS ABI: %w", err)
	}
	dataSetCall, err := fwssABI.Pack("getDataSetV2", dataSetID.Big())
	if err != nil {
		return nil, fmt.Errorf("pack getDataSetV2: %w", err)
	}
	results, err := iabi.BatchCallAt(ctx, s.caller, []iabi.Call3{
		{Target: s.viewAddr, CallData: viewCall},
		{Target: s.fwssAddr, CallData: dataSetCall},
	}, block)
	if err != nil {
		return nil, err
	}
	if len(results) != 2 {
		return nil, fmt.Errorf("expected 2 results, got %d", len(results))
	}
	if err := validateDataSetResult(results[0]); err != nil {
		return nil, fmt.Errorf("%s: %w", method, err)
	}
	if err := viewABI.UnpackIntoInterface(out, method, results[0].ReturnData); err != nil {
		return nil, fmt.Errorf("unpack %s: %w", method, err)
	}
	if err := validateDataSetResult(results[1]); err != nil {
		return nil, fmt.Errorf("getDataSetV2: %w", err)
	}
	var record struct{ Info fwss.DataSetInfoViewV2 }
	if err := fwssABI.UnpackIntoInterface(&record, "getDataSetV2", results[1].ReturnData); err != nil {
		return nil, fmt.Errorf("unpack getDataSetV2: %w", err)
	}
	return &record.Info, nil
}

func (s *Service) confirmDataSetCorrelation(
	ctx context.Context,
	payer common.Address,
	clientDataSetID types.BigInt,
	dataSetID types.BigInt,
) (*DataSetInfo, error) {
	const op = "warmstorage.FindDataSetByClientDataSetID"
	var rawNonce *big.Int
	view, err := s.readDataSetWithView(ctx, dataSetID, nil, "clientNonces", &rawNonce, payer, clientDataSetID.Big())
	if err != nil {
		return nil, fmt.Errorf("%s: confirm correlation: %w", op, err)
	}
	current, consumed, err := dataSetIDFromClientNonce(rawNonce)
	if err != nil {
		return nil, fmt.Errorf("%s: confirm client nonce: %w", op, err)
	}
	if !consumed || !current.Equal(dataSetID) {
		return nil, fmt.Errorf("%s: %w: %w", op, ErrNotFound, fwssrecovery.ErrMappingChanged)
	}

	conflict := func(detail string) error {
		return &fwssrecovery.ConsumedClientDataSetIDError{
			Payer: payer,
			ID:    clientDataSetID.Copy(),
			Err:   fmt.Errorf("%s: %w: %s", op, ErrDataSetCorrelationConflict, detail),
		}
	}
	if view.PdpRailId == nil || view.PdpRailId.Sign() == 0 {
		return nil, conflict(fmt.Sprintf("data set %s is missing", dataSetID.String()))
	}
	info, err := toDataSetInfo(*view)
	if err != nil {
		return nil, fmt.Errorf("%s: confirm data set %s: %w", op, dataSetID.String(), err)
	}
	if mismatch := dataSetCorrelationMismatch(info, payer, clientDataSetID, dataSetID); mismatch != "" {
		return nil, conflict(mismatch)
	}
	return info, nil
}

func dataSetIDFromClientNonce(raw *big.Int) (types.BigInt, bool, error) {
	value, err := idconv.FromBig("ClientNonce", raw)
	if err != nil {
		return types.BigInt{}, false, err
	}
	if value.IsZero() {
		return types.BigInt{}, false, nil
	}

	// AddPieces stores its next piece ID in the upper 128 bits. The lower
	// 128 bits continue to identify the data set created with this nonce.
	mask := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 128), big.NewInt(1))
	dataSetID, err := idconv.FromBig("DataSetID", new(big.Int).And(raw, mask))
	if err != nil {
		return types.BigInt{}, false, err
	}
	return dataSetID, true, nil
}

func validateDataSetResult(result iabi.Result3) error {
	if !result.Success {
		return errors.New("sub-call failed")
	}
	if len(result.ReturnData) == 0 {
		return errors.New("empty return data")
	}
	return nil
}

func dataSetCorrelationMismatch(
	info *DataSetInfo,
	payer common.Address,
	clientDataSetID types.BigInt,
	dataSetID types.BigInt,
) string {
	switch {
	case info == nil:
		return fmt.Sprintf("data set %s returned no record", dataSetID.String())
	case !info.DataSetID.Equal(dataSetID):
		return fmt.Sprintf("record dataSetID %s does not match mapped ID %s", info.DataSetID.String(), dataSetID.String())
	case info.Payer != payer:
		return fmt.Sprintf("record payer %s does not match %s", info.Payer.Hex(), payer.Hex())
	case !info.ClientDataSetID.Equal(clientDataSetID):
		return fmt.Sprintf(
			"record clientDataSetID %s does not match %s",
			info.ClientDataSetID.String(),
			clientDataSetID.String(),
		)
	case info.ProviderID.IsZero():
		return "record has zero providerID"
	}
	return ""
}

// GetClientDataSets returns one page of data sets owned by payer. opts.Limit
// must be > 0; use IterateAllClientDataSets for unbounded traversal.
func (s *Service) GetClientDataSets(ctx context.Context, payer common.Address, opts types.ListOptions) ([]*DataSetInfo, error) {
	if err := s.checkInit(); err != nil {
		return nil, err
	}
	if (payer == common.Address{}) {
		return nil, fmt.Errorf("warmstorage.GetClientDataSets: %w: zero payer", ErrInvalidArgument)
	}
	if err := opts.Validate(); err != nil {
		return nil, fmt.Errorf("warmstorage.GetClientDataSets: %w: %w", ErrInvalidArgument, err)
	}
	offset := new(big.Int).SetUint64(opts.Offset)
	limit := new(big.Int).SetUint64(opts.Limit)
	raw, err := s.fwssBind.GetClientDataSetsV2(&bind.CallOpts{Context: ctx}, payer, offset, limit)
	if err != nil {
		return nil, fmt.Errorf("warmstorage.GetClientDataSets: %w", err)
	}
	out := make([]*DataSetInfo, 0, len(raw))
	for _, v := range raw {
		info, err := toDataSetInfo(v)
		if err != nil {
			return nil, fmt.Errorf("warmstorage.GetClientDataSets: %w", err)
		}
		out = append(out, info)
	}
	return out, nil
}

// GetAllDataSetMetadata returns all metadata entries for the given dataset as a
// key/value map. The returned map is non-nil; an empty map signals "no metadata
// entries" (which the contract also returns when the dataset itself does not
// exist — the two cases are indistinguishable at this layer). Mismatched
// response lengths are treated as an RPC/ABI error.
func (s *Service) GetAllDataSetMetadata(ctx context.Context, dataSetID types.BigInt) (map[string]string, error) {
	if err := s.checkInit(); err != nil {
		return nil, err
	}
	if dataSetID.IsZero() {
		return nil, fmt.Errorf("warmstorage.GetAllDataSetMetadata: %w: zero dataSetID", ErrInvalidArgument)
	}
	raw, err := s.viewBind.GetAllDataSetMetadata(&bind.CallOpts{Context: ctx}, dataSetID.Big())
	if err != nil {
		return nil, fmt.Errorf("warmstorage.GetAllDataSetMetadata: %w", err)
	}
	out, err := dataSetMetadataMap(raw.Keys, raw.Values)
	if err != nil {
		return nil, fmt.Errorf("warmstorage.GetAllDataSetMetadata: %w", err)
	}
	return out, nil
}

func dataSetMetadataMap(keys, values []string) (map[string]string, error) {
	if len(keys) != len(values) {
		return nil, fmt.Errorf("mismatched keys (%d) and values (%d)", len(keys), len(values))
	}
	out := make(map[string]string, len(keys))
	for i, key := range keys {
		out[key] = values[i]
	}
	return out, nil
}

// GetClientDataSetsLength returns the total number of data sets for a payer.
func (s *Service) GetClientDataSetsLength(ctx context.Context, payer common.Address) (*big.Int, error) {
	if err := s.checkInit(); err != nil {
		return nil, err
	}
	if (payer == common.Address{}) {
		return nil, fmt.Errorf("warmstorage.GetClientDataSetsLength: %w: zero payer", ErrInvalidArgument)
	}
	n, err := s.viewBind.GetClientDataSetsLength(&bind.CallOpts{Context: ctx}, payer)
	if err != nil {
		return nil, fmt.Errorf("warmstorage.GetClientDataSetsLength: %w", err)
	}
	return n, nil
}

// GetApprovedProviderIDs returns one page of approved-provider ids.
// opts.Limit must be > 0; use IterateAllApprovedProviderIDs for unbounded
// traversal.
func (s *Service) GetApprovedProviderIDs(ctx context.Context, opts types.ListOptions) ([]types.BigInt, error) {
	if err := s.checkInit(); err != nil {
		return nil, err
	}
	if err := opts.Validate(); err != nil {
		return nil, fmt.Errorf("warmstorage.GetApprovedProviderIDs: %w: %w", ErrInvalidArgument, err)
	}
	offset := new(big.Int).SetUint64(opts.Offset)
	limit := new(big.Int).SetUint64(opts.Limit)
	ids, err := s.viewBind.GetApprovedProviders(&bind.CallOpts{Context: ctx}, offset, limit)
	if err != nil {
		return nil, fmt.Errorf("warmstorage.GetApprovedProviderIDs: %w", err)
	}
	out, err := idconv.FromBigSlice("ProviderID", ids)
	if err != nil {
		return nil, fmt.Errorf("warmstorage.GetApprovedProviderIDs: %w", err)
	}
	return out, nil
}

// GetApprovedProvidersLength returns the total number of approved providers.
func (s *Service) GetApprovedProvidersLength(ctx context.Context) (*big.Int, error) {
	if err := s.checkInit(); err != nil {
		return nil, err
	}
	n, err := s.viewBind.GetApprovedProvidersLength(&bind.CallOpts{Context: ctx})
	if err != nil {
		return nil, fmt.Errorf("warmstorage.GetApprovedProvidersLength: %w", err)
	}
	return n, nil
}

// IsProviderApproved returns true if providerID is on the approved list.
func (s *Service) IsProviderApproved(ctx context.Context, providerID types.BigInt) (bool, error) {
	if err := s.checkInit(); err != nil {
		return false, err
	}
	if providerID.IsZero() {
		return false, fmt.Errorf("warmstorage.IsProviderApproved: %w: zero providerID", ErrInvalidArgument)
	}
	ok, err := s.viewBind.IsProviderApproved(&bind.CallOpts{Context: ctx}, providerID.Big())
	if err != nil {
		return false, fmt.Errorf("warmstorage.IsProviderApproved: %w", err)
	}
	return ok, nil
}
