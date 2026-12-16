package storage

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"

	"github.com/ethereum/go-ethereum/common"

	"github.com/strahe/synapse-go/chain"
	"github.com/strahe/synapse-go/costs"
)

// FindDataSetsOptions configures Service.FindDataSets. A nil pointer or
// zero value selects the configured default payer and
// disables the "only managed" filter.
type FindDataSetsOptions struct {
	// Payer overrides the address configured via Options.PayerAddress.
	// Zero means use the configured default payer.
	Payer common.Address
	// OnlyManaged restricts the returned set to data sets whose
	// record-keeper is the configured FWSS contract.
	OnlyManaged bool
}

// FindDataSets returns the enriched list of data sets owned by the caller
// or by the payer in opts.
func (s *Service) FindDataSets(ctx context.Context, opts *FindDataSetsOptions) ([]*DataSetDetails, error) {
	if err := s.checkInit(); err != nil {
		return nil, err
	}
	if s.finder == nil {
		return nil, fmt.Errorf("storage.Service.FindDataSets: %w: no DataSetFinder configured", ErrUninitialized)
	}
	payer := s.payerAddr
	onlyManaged := false
	if opts != nil {
		if opts.Payer != (common.Address{}) {
			payer = opts.Payer
		}
		onlyManaged = opts.OnlyManaged
	}
	if payer == (common.Address{}) {
		return nil, fmt.Errorf("storage.Service.FindDataSets: %w: zero payer and no default payer", ErrInvalidArgument)
	}
	return s.finder.FindDataSets(ctx, payer, onlyManaged)
}

// GetStorageInfoOptions configures Service.GetStorageInfo. A nil pointer
// selects the configured default payer as the client address.
type GetStorageInfoOptions struct {
	// Client overrides the default payer. Zero means use the address
	// configured via Options.PayerAddress; if that too is zero the
	// allowances section of the returned StorageInfo will be nil.
	Client common.Address
}

// GetStorageInfo returns the comprehensive chain-wide storage view needed
// to author an upload.
func (s *Service) GetStorageInfo(ctx context.Context, opts *GetStorageInfoOptions) (*StorageInfo, error) {
	if err := s.checkInit(); err != nil {
		return nil, err
	}
	if s.info == nil {
		return nil, fmt.Errorf("storage.Service.GetStorageInfo: %w: no StorageInfoReader configured", ErrUninitialized)
	}
	client := s.payerAddr
	if opts != nil && opts.Client != (common.Address{}) {
		client = opts.Client
	}
	return s.info.GetStorageInfo(ctx, client)
}

// CalculateMultiContextCosts estimates aggregate costs for the given storage
// targets. pieceSizes contains the raw payload size of each piece, replicated
// to every target. Each size must be between chain.MinUploadSize and
// chain.MaxUploadSize. A zero payer uses the configured default payer.
//
// A ref that carries a DataSetID and no state fields is priced from the data
// set's current on-chain state. This needs [Options.DataSetCostReader],
// [Options.PaymentToken] and [Options.RecordKeeper] and returns [ErrUninitialized] without
// them. Read errors keep their cause: a data set that is missing from
// PDPVerifier or no longer live there returns [ErrDataSetUnavailable], and
// one the configured FWSS has no record of returns [warmstorage.ErrNotFound].
// An ended data set returns [DataSetPDPPaymentTerminatedError], and one owned
// by another payer [ErrInvalidArgument]. A ref that carries a DataSetID and
// any state field must also set a non-negative leaf count and lifecycle
// reserve balance and pending fees, [costs.DataSetPricing] and a zero PDP end epoch.
func (s *Service) CalculateMultiContextCosts(ctx context.Context, pieceSizes []uint64, refs []ContextCostRef, opts MultiCostOptions, payer common.Address) (*costs.MultiContextCosts, error) {
	if err := s.checkInit(); err != nil {
		return nil, err
	}
	if opts.BufferEpochs != nil && *opts.BufferEpochs < 0 {
		return nil, fmt.Errorf("storage.Service.CalculateMultiContextCosts: %w: BufferEpochs must be non-negative", ErrInvalidArgument)
	}
	if opts.ExtraRunwayEpochs < 0 {
		return nil, fmt.Errorf("storage.Service.CalculateMultiContextCosts: %w: ExtraRunwayEpochs must be non-negative", ErrInvalidArgument)
	}
	if err := validateCostPieceSizes(pieceSizes); err != nil {
		return nil, fmt.Errorf("storage.Service.CalculateMultiContextCosts: %w", err)
	}
	if len(refs) == 0 {
		return nil, fmt.Errorf("storage.Service.CalculateMultiContextCosts: %w: empty refs", ErrInvalidArgument)
	}
	var byID []dataSetCostTarget
	for i, ref := range refs {
		if ref.DataSetID == nil {
			continue
		}
		if ref.DataSetID.IsZero() {
			return nil, fmt.Errorf("storage.Service.CalculateMultiContextCosts: %w: refs[%d] has a zero DataSetID", ErrInvalidArgument, i)
		}
		if !hasCostState(ref) {
			byID = append(byID, dataSetCostTarget{index: i})
			continue
		}
		if ref.CurrentDataSetLeafCount == nil || ref.CurrentDataSetLeafCount.Sign() < 0 {
			return nil, fmt.Errorf("storage.Service.CalculateMultiContextCosts: %w: refs[%d] requires a non-negative CurrentDataSetLeafCount", ErrInvalidArgument, i)
		}
		if ref.CurrentLifecycleReserveBalance == nil || ref.CurrentLifecycleReserveBalance.Sign() < 0 {
			return nil, fmt.Errorf("storage.Service.CalculateMultiContextCosts: %w: refs[%d] requires a non-negative CurrentLifecycleReserveBalance", ErrInvalidArgument, i)
		}
		if ref.PendingOneTimePayments == nil || ref.PendingOneTimePayments.Sign() < 0 {
			return nil, fmt.Errorf("storage.Service.CalculateMultiContextCosts: %w: refs[%d] requires non-negative PendingOneTimePayments", ErrInvalidArgument, i)
		}
		if ref.PDPEndEpoch == nil {
			return nil, fmt.Errorf("storage.Service.CalculateMultiContextCosts: %w: refs[%d] requires PDPEndEpoch", ErrInvalidArgument, i)
		}
		if err := validateDataSetAcceptsUploads(*ref.DataSetID, *ref.PDPEndEpoch); err != nil {
			return nil, fmt.Errorf("storage.Service.CalculateMultiContextCosts: refs[%d]: %w", i, err)
		}
		if err := ref.Pricing.Validate(); err != nil {
			if errors.Is(err, costs.ErrInvalidArgument) {
				err = fmt.Errorf("%w: %w", ErrInvalidArgument, err)
			}
			return nil, fmt.Errorf("storage.Service.CalculateMultiContextCosts: refs[%d]: %w", i, err)
		}
	}
	if s.costCalc == nil {
		return nil, fmt.Errorf("storage.Service.CalculateMultiContextCosts: %w: no CostCalculator configured", ErrUninitialized)
	}
	if payer == (common.Address{}) {
		payer = s.payerAddr
	}
	if payer == (common.Address{}) {
		return nil, fmt.Errorf("storage.Service.CalculateMultiContextCosts: %w: zero payer and no default payer", ErrInvalidArgument)
	}
	if len(byID) > 0 {
		// The state is filled into a copy so the caller's refs stay as supplied.
		refs = slices.Clone(refs)
		if err := s.readDataSetCostState(ctx, "storage.Service.CalculateMultiContextCosts", payer, refs, byID); err != nil {
			return nil, err
		}
	}
	return s.calculateMultiContextCosts(ctx, payer, pieceSizes, refs, opts)
}

// hasCostState reports whether ref carries any explicit data-set cost state.
func hasCostState(ref ContextCostRef) bool {
	return ref.Pricing != nil || ref.CurrentDataSetLeafCount != nil ||
		ref.CurrentLifecycleReserveBalance != nil ||
		ref.PendingOneTimePayments != nil ||
		ref.PDPEndEpoch != nil
}

func (s *Service) calculateMultiContextCosts(ctx context.Context, payer common.Address, pieceSizes []uint64, refs []ContextCostRef, opts MultiCostOptions) (*costs.MultiContextCosts, error) {
	costRefs := make([]costs.MultiContextRef, len(refs))
	for i, ref := range refs {
		target := &costRefs[i]
		target.WithCDN = ref.WithCDN || opts.EnableCDN
		target.IsNewDataSet = ref.DataSetID == nil
		if target.IsNewDataSet {
			continue
		}
		target.Pricing = &costs.DataSetPricing{
			StorageTermsID: new(*ref.Pricing.StorageTermsID),
			PaymentRate:    new(big.Int).Set(ref.Pricing.PaymentRate),
			LockupPeriod:   new(big.Int).Set(ref.Pricing.LockupPeriod),
		}
		target.CurrentDataSetLeafCount = new(big.Int).Set(ref.CurrentDataSetLeafCount)
		target.CurrentLifecycleReserveBalance = new(big.Int).Set(ref.CurrentLifecycleReserveBalance)
		target.PendingOneTimePayments = new(big.Int).Set(ref.PendingOneTimePayments)
		target.PDPEndEpoch = new(*ref.PDPEndEpoch)
	}
	return s.costCalc.CalculateMultiContextCosts(ctx, payer, pieceSizes, costRefs, &costs.UploadCostOptions{
		ExtraRunwayEpochs: opts.ExtraRunwayEpochs,
		BufferEpochs:      opts.BufferEpochs,
	})
}

func validateCostPieceSizes(pieceSizes []uint64) error {
	if len(pieceSizes) == 0 {
		return fmt.Errorf("%w: PieceSizes must not be empty", ErrInvalidArgument)
	}
	for i, size := range pieceSizes {
		if size < chain.MinUploadSize || size > chain.MaxUploadSize {
			return fmt.Errorf(
				"%w: PieceSizes[%d] must be between %d and %d bytes",
				ErrInvalidArgument, i, chain.MinUploadSize, uint64(chain.MaxUploadSize),
			)
		}
	}
	return nil
}
