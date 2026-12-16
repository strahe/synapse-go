package storage

import (
	"context"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ipfs/go-cid"

	"github.com/strahe/synapse-go/costs"
	"github.com/strahe/synapse-go/payments"
	sdktypes "github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

// PDPVerifierReader is the read-only PDPVerifier surface required by
// [DataSetContext] for piece lifecycle queries (scheduled removals, ID lookup,
// next challenge epoch) and proving-window calculations. The root Client
// supplies a PDPVerifier adapter.
type PDPVerifierReader interface {
	FindPieceIdsByCid(ctx context.Context, dataSetID sdktypes.BigInt, pieceCID cid.Cid, start, limit uint64) ([]sdktypes.BigInt, error)
	FindPieceIDsByCIDs(ctx context.Context, dataSetID sdktypes.BigInt, pieceCIDs []cid.Cid) ([][]sdktypes.BigInt, error)
	GetScheduledRemovals(ctx context.Context, dataSetID sdktypes.BigInt) ([]sdktypes.BigInt, error)
	GetNextChallengeEpoch(ctx context.Context, dataSetID sdktypes.BigInt) (*big.Int, error)
	BlockNumber(ctx context.Context) (uint64, error)
}

// PDPConfigReader reads proving-period configuration. The root Client
// supplies [warmstorage.Service].
type PDPConfigReader interface {
	GetPDPConfig(ctx context.Context) (*warmstorage.PDPConfig, error)
}

// FWSSTerminationOptions configures a data-set termination request.
type FWSSTerminationOptions struct {
	// WriteOptions carry WarmStorage write settings. Submission overrides
	// WithWait and WithOnSubmitted so it only broadcasts without notification.
	WriteOptions []warmstorage.WriteOption
}

// FWSSTerminator terminates data sets through FWSS. The root Client supplies a
// WarmStorage adapter. Submission errors before sending must not wrap
// types.BroadcastError; errors from sending must wrap it. Waiting is read-only.
type FWSSTerminator interface {
	TerminateDataSet(ctx context.Context, dataSetID sdktypes.BigInt, opts FWSSTerminationOptions) (*sdktypes.WriteResult, error)
	// WaitForTermination succeeds only after the requested confirmation depth,
	// successful execution, and a termination event matching the configured
	// FWSS address and dataSetID. A returned receipt reached that depth, even
	// alongside an error. Timeout overrides WithWait; confirmations are preserved
	// and submission callbacks are ignored.
	WaitForTermination(ctx context.Context, dataSetID sdktypes.BigInt, hash common.Hash, timeout time.Duration, writeOpts []warmstorage.WriteOption) (*sdktypes.WriteResult, sdktypes.Epoch, error)
}

// DataSetValidator checks that a data set is live in PDPVerifier and managed
// by the current FWSS listener. The root Client supplies
// [warmstorage.Service].
type DataSetValidator interface {
	ValidateDataSet(ctx context.Context, dataSetID sdktypes.BigInt) error
}

// DataSetDetailsCatalog lists data sets with PDP liveness, FWSS-listener
// ownership, and metadata. The root Client supplies [warmstorage.Service].
type DataSetDetailsCatalog interface {
	GetClientDataSetsWithDetails(ctx context.Context, payer common.Address, onlyManaged bool) ([]*warmstorage.EnhancedDataSetInfo, error)
}

// FWSSDataSetReader reads data-set records including their storage terms.
// Resolvers use it before construction to obtain complete immutable targets;
// upload paths use it to reject ended or unsupported data sets before sending bytes
// to a provider; ProviderContext uses it to recover creation by caller-owned
// client data-set ID. The implementation must target the same chain and record
// keeper configured on the context. Termination recovery also uses it to
// reconcile provider observation failures, and commit waits use it to confirm
// a submission from its add-pieces nonce when the provider cannot report it.
// Satisfied by *warmstorage.Service.
type FWSSDataSetReader interface {
	GetDataSet(ctx context.Context, dataSetID sdktypes.BigInt) (*warmstorage.DataSetInfo, error)
	FindDataSetByClientDataSetID(ctx context.Context, payer common.Address, clientDataSetID sdktypes.BigInt) (*warmstorage.DataSetInfo, error)
	FindAddedPiecesByNonce(ctx context.Context, payer common.Address, nonce sdktypes.BigInt, pieceCount int) (*warmstorage.AddedPieces, error)
}

// ProviderResolver resolves storage providers by provider ID. The root Client
// supplies [ServiceResolver].
type ProviderResolver interface {
	ResolveProvider(ctx context.Context, providerID sdktypes.BigInt) (Provider, error)
}

// PaymentStateReader reads payment account state for termination pre-checks.
// The root Client supplies [payments.Service].
type PaymentStateReader interface {
	AccountInfo(ctx context.Context, token, owner common.Address) (*payments.AccountState, error)
}

// EpochReader returns the current chain epoch. The root Client supplies its
// configured Ethereum client.
type EpochReader interface {
	BlockNumber(ctx context.Context) (uint64, error)
}

// DataSetFinder lists enriched data sets owned by payer. The root Client
// supplies a WarmStorage adapter.
type DataSetFinder interface {
	FindDataSets(ctx context.Context, payer common.Address, onlyManaged bool) ([]*DataSetDetails, error)
}

// StorageInfoReader reads the chain-wide StorageInfo view. The root Client
// supplies an adapter.
type StorageInfoReader interface {
	GetStorageInfo(ctx context.Context, client common.Address) (*StorageInfo, error)
}

// MultiCostOptions customises the multi-context cost calculation.
type MultiCostOptions struct {
	// EnableCDN forces CDN pricing on every ref (in addition to any
	// per-ref `WithCDN` flag) and governs whether the CDN-fixed lockup
	// is added for new datasets.
	EnableCDN bool
	// ExtraRunwayEpochs is additional runway (epochs) on top of the
	// minimum lockup period. Defaults to 0. Negative values return ErrInvalidArgument.
	ExtraRunwayEpochs int64
	// BufferEpochs is the deposit cushion above current lockup usage to
	// cover transaction latency. Nil uses the cost service default; a pointer
	// to zero disables the buffer. Negative values return ErrInvalidArgument.
	BufferEpochs *int64
}

// MultiCostCalculator calculates aggregate upload costs. The root Client
// supplies [costs.Service]. Its input contract is defined by
// [costs.Service.CalculateMultiContextCosts]: leaf count, lifecycle reserve
// state, pricing, PDP end epoch, and CDN are supplied through refs, not opts.
type MultiCostCalculator interface {
	CalculateMultiContextCosts(ctx context.Context, payer common.Address, pieceSizes []uint64, refs []costs.MultiContextRef, opts *costs.UploadCostOptions) (*costs.MultiContextCosts, error)
}

// DataSetCostReader reads the inputs for existing data sets at one block
// per estimate. Calls for different targets and contracts can overlap.
// GetDataSetLeafCountAt returns [ErrDataSetUnavailable] for missing or
// non-live data sets. Successful reads must return non-nil values.
type DataSetCostReader interface {
	BlockNumber(context.Context) (uint64, error)
	GetDataSetLeafCountAt(ctx context.Context, dataSetID sdktypes.BigInt, block uint64) (*big.Int, error)
	GetDataSetAt(ctx context.Context, dataSetID sdktypes.BigInt, block uint64) (*warmstorage.DataSetInfo, error)
	GetRailAt(ctx context.Context, railID sdktypes.BigInt, block uint64) (*payments.RailView, error)
}

// PaymentsFunder tops up the Payments contract for an upload. The root Client
// supplies a Payments adapter.
type PaymentsFunder interface {
	FundSync(ctx context.Context, amount *big.Int, opts ...payments.WriteOption) (*sdktypes.WriteResult, error)
}
