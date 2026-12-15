package storage

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"sync"

	"github.com/ethereum/go-ethereum/common"

	"github.com/strahe/synapse-go/costs"
	"github.com/strahe/synapse-go/internal/txutil"
	"github.com/strahe/synapse-go/payments"
	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

// PrepareOptions configures Service.Prepare. Costs and context-based cost
// calculation are mutually exclusive modes.
type PrepareOptions struct {
	// PieceSizes contains the raw payload size of each piece, copied to every
	// context. Each size must be between chain.MinUploadSize and
	// chain.MaxUploadSize. Required when Costs is nil; must be empty otherwise.
	PieceSizes []uint64
	// Contexts is the exact set of upload targets used for cost calculation.
	// It is required when Costs is nil.
	Contexts []StorageContext
	// Costs short-circuits cost calculation. When set, no other
	// PrepareOptions fields are accepted. Funding that includes FWSS
	// approval requires a positive uint256 RequiredLockupPeriod.
	Costs *costs.MultiContextCosts
	// ExtraRunwayEpochs is additional runway (epochs) above the
	// minimum lockup period passed through to the cost calculator. It is
	// valid only when Costs is nil and must be non-negative.
	ExtraRunwayEpochs int64
	// BufferEpochs is the deposit cushion above current lockup usage
	// used to absorb transaction-latency epochs. Nil uses the cost service
	// default; a pointer to zero disables the buffer. It is valid only when
	// Costs is nil. Negative values return ErrInvalidArgument.
	BufferEpochs *int64
}

// PrepareTransaction is the deferred funding step returned by Prepare
// when the account is not yet Ready. Execute performs the top-up.
type PrepareTransaction struct {
	// DepositAmount is the USDFC amount that will be moved into the
	// payments account. It is a copy; modifying it does not change what
	// Execute sends.
	DepositAmount *big.Int
	// IncludesApproval reports whether the call will also set the FWSS
	// operator to max allowance.
	IncludesApproval bool
	// Execute performs the funding operation. Prepare fixes the deposit
	// amount, approval decision, and max lockup period when it returns; later
	// changes to DepositAmount, PrepareResult.Costs, or PrepareOptions.Costs
	// do not affect Execute. Write controls such as wait, confirmations, and
	// prechecks apply, but funding options cannot override the preview.
	Execute func(ctx context.Context, opts ...payments.WriteOption) (*types.WriteResult, error)
}

// PrepareResult is the value returned by Service.Prepare.
type PrepareResult struct {
	// Costs is the aggregated cost calculation that drove the decision.
	Costs *costs.MultiContextCosts
	// Transaction is non-nil only when funding is required (Ready=false).
	Transaction *PrepareTransaction
}

// Prepare returns the funding transaction needed, if any, to cover one upload
// of PieceSizes across the supplied contexts. Existing data sets require a
// DataSetLeafCountReader and FWSSDataSetReader; missing configuration returns
// [ErrUninitialized], and unavailable data sets return [ErrDataSetUnavailable].
// Precomputed Costs bypasses these reads.
func (s *Service) Prepare(ctx context.Context, opts *PrepareOptions) (*PrepareResult, error) {
	if err := s.checkInit(); err != nil {
		return nil, err
	}
	opts = clonePrepareOptions(opts)
	if err := validatePrepareOptions(opts); err != nil {
		return nil, fmt.Errorf("storage.Service.Prepare: %w", err)
	}

	summary := opts.Costs
	if summary == nil {
		if err := s.validateStorageContexts("storage.Service.Prepare", opts.Contexts); err != nil {
			return nil, err
		}
		refs, err := s.prepareRefs(ctx, opts)
		if err != nil {
			return nil, err
		}
		if s.costCalc == nil {
			return nil, fmt.Errorf("storage.Service.Prepare: %w: no CostCalculator configured", ErrUninitialized)
		}
		payer := s.payerAddr
		if payer == (common.Address{}) {
			return nil, fmt.Errorf("storage.Service.Prepare: %w: zero payer and no default payer", ErrInvalidArgument)
		}
		summary, err = s.calculateMultiContextCosts(ctx, payer, opts.PieceSizes, refs, MultiCostOptions{
			ExtraRunwayEpochs: opts.ExtraRunwayEpochs,
			BufferEpochs:      opts.BufferEpochs,
		})
		if err != nil {
			return nil, fmt.Errorf("storage.Service.Prepare: %w", err)
		}
		if summary == nil {
			return nil, errors.New("storage.Service.Prepare: cost calculator returned nil costs")
		}
	}

	if err := validatePrepareCosts(summary); err != nil {
		return nil, fmt.Errorf("storage.Service.Prepare: %w", err)
	}

	if summary.Ready {
		return &PrepareResult{Costs: summary}, nil
	}

	if s.funder == nil {
		return nil, fmt.Errorf("storage.Service.Prepare: %w: no PaymentsFunder configured", ErrUninitialized)
	}

	// Execute works from a private snapshot so later changes to the returned
	// Costs, DepositAmount, or caller-owned opts.Costs cannot alter the payment.
	deposit := new(big.Int).Set(summary.DepositNeeded)
	needsApproval := summary.NeedsFWSSMaxApproval
	approvalOpts := []payments.WriteOption{payments.WithFundNeedsFwssApproval(needsApproval)}
	if needsApproval {
		period := new(big.Int).Set(summary.RequiredLockupPeriod)
		approvalOpts = append(approvalOpts, payments.WithFundApprovalLockupPeriod(period))
	}
	funder := s.funder

	return &PrepareResult{
		Costs: summary,
		Transaction: &PrepareTransaction{
			DepositAmount:    new(big.Int).Set(deposit),
			IncludesApproval: needsApproval,
			Execute: func(ctx context.Context, extraOpts ...payments.WriteOption) (*types.WriteResult, error) {
				if err := s.checkInit(); err != nil {
					return nil, err
				}
				return funder.FundSync(ctx, new(big.Int).Set(deposit), slices.Concat(extraOpts, approvalOpts)...)
			},
		},
	}, nil
}

func clonePrepareOptions(opts *PrepareOptions) *PrepareOptions {
	if opts == nil {
		return nil
	}
	out := *opts
	out.Contexts = slices.Clone(opts.Contexts)
	out.PieceSizes = slices.Clone(opts.PieceSizes)
	if opts.BufferEpochs != nil {
		bufferEpochs := *opts.BufferEpochs
		out.BufferEpochs = &bufferEpochs
	}
	return &out
}

func validatePrepareOptions(opts *PrepareOptions) error {
	if opts == nil {
		return fmt.Errorf("%w: options must not be nil", ErrInvalidArgument)
	}
	if opts.ExtraRunwayEpochs < 0 {
		return fmt.Errorf("%w: ExtraRunwayEpochs must be non-negative", ErrInvalidArgument)
	}
	if opts.BufferEpochs != nil && *opts.BufferEpochs < 0 {
		return fmt.Errorf("%w: BufferEpochs must be non-negative", ErrInvalidArgument)
	}
	if opts.Costs != nil {
		if len(opts.Contexts) != 0 {
			return fmt.Errorf("%w: Contexts cannot be set when Costs is set", ErrInvalidArgument)
		}
		if len(opts.PieceSizes) != 0 {
			return fmt.Errorf("%w: PieceSizes cannot be set when Costs is set", ErrInvalidArgument)
		}
		if opts.ExtraRunwayEpochs != 0 {
			return fmt.Errorf("%w: ExtraRunwayEpochs cannot be set when Costs is set", ErrInvalidArgument)
		}
		if opts.BufferEpochs != nil {
			return fmt.Errorf("%w: BufferEpochs cannot be set when Costs is set", ErrInvalidArgument)
		}
		return nil
	}
	if err := validateCostPieceSizes(opts.PieceSizes); err != nil {
		return err
	}
	if len(opts.Contexts) == 0 {
		return fmt.Errorf("%w: Contexts must not be empty when Costs is nil", ErrInvalidArgument)
	}
	return nil
}

func validatePrepareCosts(summary *costs.MultiContextCosts) error {
	if summary.Ready {
		return nil
	}
	if summary.DepositNeeded == nil {
		return fmt.Errorf("%w: DepositNeeded is required when costs are not ready", ErrInvalidArgument)
	}
	if summary.DepositNeeded.Sign() < 0 {
		return fmt.Errorf("%w: DepositNeeded must be non-negative", ErrInvalidArgument)
	}
	if summary.NeedsFWSSMaxApproval {
		period := summary.RequiredLockupPeriod
		if txutil.ValidateUint256(period) != nil || period.Sign() == 0 {
			return fmt.Errorf("%w: RequiredLockupPeriod must be a positive uint256 for FWSS approval", ErrInvalidArgument)
		}
	}
	return nil
}

// prepareRefs builds storage cost refs from the user-supplied contexts and
// reads the on-chain cost state of every existing data set.
func (s *Service) prepareRefs(ctx context.Context, opts *PrepareOptions) ([]ContextCostRef, error) {
	refs := make([]ContextCostRef, len(opts.Contexts))
	var existing []int
	for i, uploadCtx := range opts.Contexts {
		refs[i] = ContextCostRef{
			Provider: uploadCtx.GetProviderInfo(),
			WithCDN:  uploadCtx.CDNEnabled(),
		}
		if dataSet, ok := uploadCtx.DataSetRef(); ok {
			id := dataSet.DataSetID()
			refs[i].DataSetID = &id
			existing = append(existing, i)
		}
	}
	if _, err := s.readDataSetCostState(ctx, "storage.Service.Prepare", refs, existing); err != nil {
		return nil, err
	}
	return refs, nil
}

// readDataSetCostState reads, for every refs[i] with i in idxs, the data set's
// leaf count and FWSS record in parallel and stores the validated cost state
// in the ref, so estimates reflect real storage usage and lifecycle reserve
// funding. It returns the FWSS records in idxs order. op prefixes errors.
func (s *Service) readDataSetCostState(ctx context.Context, op string, refs []ContextCostRef, idxs []int) ([]*warmstorage.DataSetInfo, error) {
	if len(idxs) == 0 {
		return nil, nil
	}
	if s.leafCountReader == nil {
		return nil, fmt.Errorf("%s: %w: no DataSetLeafCountReader configured", op, ErrUninitialized)
	}
	if s.dsReader == nil {
		return nil, fmt.Errorf("%s: %w: no FWSSDataSetReader configured", op, ErrUninitialized)
	}
	// An error returns before every read has finished; cancel the rest.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	type dataSetStateResult struct {
		pos     int
		leaves  *big.Int
		leafErr error
		dataSet *warmstorage.DataSetInfo
		dataErr error
	}
	results := make(chan dataSetStateResult, len(idxs))
	for pos, idx := range idxs {
		id := *refs[idx].DataSetID
		go func() {
			result := dataSetStateResult{pos: pos}
			var wg sync.WaitGroup
			wg.Go(func() {
				result.leaves, result.leafErr = s.leafCountReader.GetDataSetLeafCount(ctx, id)
			})
			wg.Go(func() {
				result.dataSet, result.dataErr = s.dsReader.GetDataSet(ctx, id)
			})
			wg.Wait()
			results <- result
		}()
	}

	records := make([]*warmstorage.DataSetInfo, len(idxs))
	for range idxs {
		r := <-results
		ref := &refs[idxs[r.pos]]
		if r.leafErr != nil {
			return nil, fmt.Errorf("%s: GetDataSetLeafCount for data set %s: %w", op, ref.DataSetID, r.leafErr)
		}
		if r.leaves == nil {
			return nil, fmt.Errorf("%s: reader returned nil leaf count for data set %s", op, ref.DataSetID)
		}
		if r.leaves.Sign() < 0 {
			return nil, fmt.Errorf("%s: reader returned negative leaf count for data set %s", op, ref.DataSetID)
		}
		if r.dataErr != nil {
			return nil, fmt.Errorf("%s: GetDataSet for data set %s: %w", op, ref.DataSetID, r.dataErr)
		}
		if r.dataSet == nil {
			return nil, fmt.Errorf("%s: FWSS reader returned nil data set %s", op, ref.DataSetID)
		}
		if !r.dataSet.DataSetID.Equal(*ref.DataSetID) {
			return nil, fmt.Errorf("%s: FWSS reader returned data set %s for requested data set %s", op, r.dataSet.DataSetID, ref.DataSetID)
		}
		if err := validateDataSetAcceptsUploads(*ref.DataSetID, r.dataSet.PDPEndEpoch); err != nil {
			return nil, fmt.Errorf("%s: %w", op, err)
		}
		if r.dataSet.LifecycleReserveBalance == nil {
			return nil, fmt.Errorf("%s: FWSS reader returned nil lifecycle reserve balance for data set %s", op, ref.DataSetID)
		}
		if r.dataSet.LifecycleReserveBalance.Sign() < 0 {
			return nil, fmt.Errorf("%s: FWSS reader returned negative lifecycle reserve balance for data set %s", op, ref.DataSetID)
		}
		if r.dataSet.PendingOneTimePayments != nil && r.dataSet.PendingOneTimePayments.Sign() < 0 {
			return nil, fmt.Errorf("%s: FWSS reader returned negative pending one-time payments for data set %s", op, ref.DataSetID)
		}
		ref.CurrentDataSetLeafCount = new(big.Int).Set(r.leaves)
		ref.CurrentLifecycleReserveBalance = new(big.Int).Set(r.dataSet.LifecycleReserveBalance)
		if r.dataSet.PendingOneTimePayments != nil {
			ref.PendingOneTimePayments = new(big.Int).Set(r.dataSet.PendingOneTimePayments)
		}
		endEpoch := r.dataSet.PDPEndEpoch
		ref.PDPEndEpoch = &endEpoch
		records[r.pos] = r.dataSet
	}
	return records, nil
}
