package costs

import (
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"

	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

// EffectiveRate is the per-epoch and per-month storage rate for a given data size.
// RatePerEpoch uses integer division to match on-chain Solidity truncation.
// RatePerMonth preserves monthly pricing precision for display and comparison.
type EffectiveRate struct {
	RatePerEpoch *big.Int
	RatePerMonth *big.Int
}

// UploadFees is the one-time fee breakdown for an upload.
type UploadFees struct {
	CreateDataSetFee *big.Int
	AddPiecesFee     *big.Int
	Total            *big.Int
}

// LifecycleReserveCalculation is the input to
// [CalculateLifecycleReserveFunding].
type LifecycleReserveCalculation struct {
	// PriceList is the canonical warm-storage price list. Nil uses zero values.
	PriceList *warmstorage.PriceList
	// PieceSizes contains every raw payload size in the planned upload.
	PieceSizes []uint64
	// IsNewDataSet is true when the upload creates a new data set.
	IsNewDataSet bool
	// CurrentLifecycleReserveBalance is required and non-negative for an
	// existing data set. It is ignored for a new data set.
	CurrentLifecycleReserveBalance *big.Int
	// PendingOneTimePayments is the non-negative fee total already waiting to be
	// paid from the reserve. It is required for existing data sets and defaults
	// to zero for new ones.
	PendingOneTimePayments *big.Int
}

// LifecycleReserveFunding is the fixed-lockup funding required for lifecycle
// operation fees.
type LifecycleReserveFunding struct {
	// InitialLockup is the reserve target locked when a new data set is created.
	InitialLockup *big.Int
	// ReserveReplenishment is the largest total top-up across all batch groupings.
	ReserveReplenishment *big.Int
	// Total is InitialLockup plus ReserveReplenishment.
	Total *big.Int
	// FinalReserveBalance is the balance under the grouping used for the
	// maximum top-up. If no top-up is needed, it assumes one piece per batch.
	FinalReserveBalance *big.Int
}

// DataSetPricing holds the storage terms and actual PDP rail state at the
// same block as the leaf count and lifecycle reserve. All fields are required.
type DataSetPricing struct {
	// StorageTermsID must point to the default USDFC terms (the zero hash).
	StorageTermsID *common.Hash
	// PaymentRate is the non-negative payment per epoch, even for an empty data set.
	PaymentRate *big.Int
	// LockupPeriod is the non-negative period in epochs on the current rail.
	LockupPeriod *big.Int
}

// Validate checks for known default storage terms and complete rail values.
// Unsupported terms match [ErrUnsupportedStorageTerms]. Missing fields and
// invalid amounts match [ErrInvalidArgument].
func (p *DataSetPricing) Validate() error {
	switch {
	case p == nil:
		return fmt.Errorf("%w: Pricing is required for an existing data set", ErrInvalidArgument)
	case p.StorageTermsID == nil:
		return fmt.Errorf("%w: missing StorageTermsID: %w", ErrInvalidArgument, ErrUnsupportedStorageTerms)
	case *p.StorageTermsID != (common.Hash{}):
		return fmt.Errorf("%w: %s", ErrUnsupportedStorageTerms, p.StorageTermsID)
	case p.PaymentRate == nil || p.PaymentRate.Sign() < 0 || p.PaymentRate.BitLen() > 256:
		return fmt.Errorf("%w: PaymentRate must be a uint256", ErrInvalidArgument)
	case p.LockupPeriod == nil || p.LockupPeriod.Sign() < 0 || p.LockupPeriod.BitLen() > 256:
		return fmt.Errorf("%w: LockupPeriod must be a uint256", ErrInvalidArgument)
	default:
		return nil
	}
}

// AdditionalLockupCalculation supplies the raw piece sizes, prices and target
// state for [CalculateAdditionalLockupRequired]. Existing data sets require
// the same state as [UploadCostOptions]. New data sets ignore that state.
type AdditionalLockupCalculation struct {
	PieceSizes []uint64
	PriceList  *warmstorage.PriceList
	// LockupPeriod overrides the price list's default period for creation
	// and reserve replenishment. Nil or nonpositive values use the price
	// list default, falling back to [DefaultLockupPeriod].
	LockupPeriod                   *big.Int
	IsNewDataSet                   bool
	EnableCDN                      bool
	CurrentDataSetLeafCount        *big.Int
	CurrentLifecycleReserveBalance *big.Int
	PendingOneTimePayments         *big.Int
	PDPEndEpoch                    *types.Epoch
	Pricing                        *DataSetPricing
}

// AdditionalLockup bounds the incremental lockup during an upload.
type AdditionalLockup struct {
	// RateDeltaPerEpoch is the sum of non-negative increases per target.
	RateDeltaPerEpoch *big.Int
	// StreamingLockup covers both payment rate increases and period resets.
	StreamingLockup      *big.Int
	LifecycleLockup      *big.Int
	ReserveReplenishment *big.Int
	CDNLockup            *big.Int
	CacheMissLockup      *big.Int
	Total                *big.Int
}

// AccountSnapshot is the payer account state a cost estimate used to compute
// DepositNeeded, projected to the chain epoch of the estimate. The balance
// available after depositing DepositNeeded is
// AvailableFunds + DepositNeeded - Debt.
type AccountSnapshot struct {
	// AvailableFunds is the balance available for new commitments, as
	// resolved by [payments.AccountState.ResolveAt].
	AvailableFunds *big.Int
	// Debt is the amount owed beyond the account's funds, as returned by
	// [payments.AccountState.DebtAt]. It is zero unless the account is in
	// deficit.
	Debt *big.Int
	// RunwayInEpochs is the number of epochs until the account enters deficit;
	// [payments.AccountStateResolution] defines its special values.
	RunwayInEpochs *big.Int
}

// UploadCosts is the result of GetUploadCosts.
type UploadCosts struct {
	Rate                 EffectiveRate
	Fees                 UploadFees
	Lockup               AdditionalLockup
	DepositNeeded        *big.Int
	RequiredLockupPeriod *big.Int
	NeedsFWSSMaxApproval bool
	Ready                bool
	// Account is the payer account state used to compute DepositNeeded.
	Account AccountSnapshot
}

// UploadCostOptions configures [Service.GetUploadCosts] and [Service.CalculateMultiContextCosts].
type UploadCostOptions struct {
	// ExtraRunwayEpochs is extra epoch runway on top of lockup. Defaults to 0.
	// Negative values return ErrInvalidArgument.
	ExtraRunwayEpochs int64
	// BufferEpochs is the deposit buffer for execution latency.
	// Nil uses [DefaultBufferEpochs] for one target and
	// [DefaultMultiContextBufferEpochs] for multiple targets.
	// A pointer to zero disables the buffer.
	// Negative values return ErrInvalidArgument.
	BufferEpochs *int64
	// EnableCDN adds CDN and cache-miss lockup for a new dataset.
	EnableCDN bool
	// IsNewDataSet must be true when creating a fresh dataset.
	IsNewDataSet bool
	// CurrentDataSetLeafCount is required and non-negative for an existing
	// dataset. Zero means known empty. Ignored when IsNewDataSet is true.
	CurrentDataSetLeafCount *big.Int
	// CurrentLifecycleReserveBalance is required and non-negative for an
	// existing dataset. Ignored when IsNewDataSet is true.
	CurrentLifecycleReserveBalance *big.Int
	// PendingOneTimePayments is required and non-negative for an existing
	// data set. Zero means no pending fees. Ignored when IsNewDataSet is true.
	PendingOneTimePayments *big.Int
	// PDPEndEpoch is required for an existing dataset. It must point to zero;
	// a non-zero epoch means the dataset can no longer accept uploads. Ignored
	// when IsNewDataSet is true.
	PDPEndEpoch *types.Epoch
	// Pricing is required for an existing data set and ignored for a new one.
	Pricing *DataSetPricing
}

// DepositCalculation is the input to CalculateDepositNeeded.
type DepositCalculation struct {
	// AdditionalLockup is the incremental lockup required by the upload.
	AdditionalLockup *big.Int
	// RateDelta is the incremental per-epoch payment rate added by the upload.
	RateDelta *big.Int
	// CurrentLockupRate is the account's existing per-epoch payment rate.
	CurrentLockupRate *big.Int
	// Debt is already-accrued payment debt that must be covered.
	Debt *big.Int
	// AvailableFunds is the account balance available after projected lockup.
	AvailableFunds *big.Int
	// RunwayInEpochs is ignored.
	RunwayInEpochs *big.Int
	// ExtraRunwayEpochs is extra epoch runway on top of the required lockup.
	ExtraRunwayEpochs int64
	// BufferEpochs is the deposit buffer for execution latency.
	// Zero means no buffer for direct calculations; service options apply their
	// own default before calling CalculateDepositNeeded.
	BufferEpochs int64
	// IsNewDataSet enables the zero-rate buffer exemption. Set it only when
	// one commit creates a single data set and adds all planned pieces.
	// Leave it false for multiple targets or potentially separate commits.
	IsNewDataSet bool
}
