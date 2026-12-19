package storage

import (
	"math/big"

	"github.com/ethereum/go-ethereum/common"

	"github.com/strahe/synapse-go/costs"
	"github.com/strahe/synapse-go/spregistry"
	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

// DataSetDetails aliases warmstorage.EnhancedDataSetInfo, the richer record
// returned by Service.FindDataSets. Kept as an alias (not a copy) so that
// callers that already hold *warmstorage.EnhancedDataSetInfo can pass
// values through without conversion.
type DataSetDetails = warmstorage.EnhancedDataSetInfo

// PricePerTiB holds the effective price per TiB for one provisioning
// profile at three time granularities.
type PricePerTiB struct {
	PerMonth *big.Int
	PerDay   *big.Int
	PerEpoch *big.Int
}

// PricingInfo is the pricing sub-structure of StorageInfo.
type PricingInfo struct {
	NoCDN        PricePerTiB
	WithCDN      PricePerTiB
	TokenAddress common.Address
	TokenSymbol  string
	PriceList    *warmstorage.PriceList
}

// ServiceParameters captures the immutable chain/service geometry that
// StorageInfo callers want to show alongside pricing.
type ServiceParameters struct {
	EpochsPerMonth int64
	EpochsPerDay   int64
	EpochDuration  int64 // seconds per epoch
	MinUploadSize  int64
	MaxUploadSize  int64
}

// Allowances is the client-specific operator-approval view embedded in
// StorageInfo. Nil when the caller has no wallet or the lookup failed.
type Allowances struct {
	Service         common.Address
	IsApproved      bool
	RateAllowance   *big.Int
	LockupAllowance *big.Int
	RateUsed        *big.Int
	LockupUsed      *big.Int
	MaxLockupPeriod *big.Int
}

// StorageInfo aggregates the chain-wide storage view a client needs
// before authoring an upload.
type StorageInfo struct {
	Pricing           PricingInfo
	Providers         []spregistry.PDPProvider
	ServiceParameters ServiceParameters
	Allowances        *Allowances
}

// ContextCostRef references one prospective upload target for
// multi-context cost aggregation. A nil DataSetID means "a new data set
// will be created on this provider". An existing data set is described either
// by its DataSetID alone, which [Service.CalculateMultiContextCosts] prices
// from on-chain state, or by the state fields below: once any of them is set,
// pricing, leaf count, reserve balance, pending fees and PDP end epoch are all
// required. WithCDN determines whether the CDN-fixed lockup is included for
// this ref.
type ContextCostRef struct {
	DataSetID *types.BigInt
	Provider  Provider
	// Pricing supplies the current payment rail and storage terms for an
	// explicit existing target. It is ignored for a new data set.
	Pricing *costs.DataSetPricing
	// CurrentDataSetLeafCount is the non-negative leaf count of an existing
	// data set. Zero means known empty. It is ignored for a new data set.
	CurrentDataSetLeafCount *big.Int
	// CurrentLifecycleReserveBalance is the non-negative lifecycle reserve
	// balance of an existing data set. It is ignored for a new data set.
	CurrentLifecycleReserveBalance *big.Int
	// PendingOneTimePayments is the non-negative operation-fee total already
	// waiting to be paid from an existing data set's reserve. Supply an
	// explicit zero when no fees are due. Ignored for a new data set.
	PendingOneTimePayments *big.Int
	// PDPEndEpoch is the PDP end epoch of an existing data set and must point
	// to zero. It is ignored for a new data set.
	PDPEndEpoch *types.Epoch
	WithCDN     bool
}
