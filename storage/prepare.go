package storage

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"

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
	// It is required when Costs is nil. All targets must share one read mode.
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
// of PieceSizes across the supplied contexts. A missing or mismatched payer,
// chain ID or [Options.RecordKeeper] returns [ErrInvalidArgument]. Pricing an
// existing data set without [Options.DataSetCostReader] or [Options.PaymentToken]
// returns [ErrUninitialized]. Contexts require the same readers as uploads.
// Supplying [PrepareOptions.Costs] skips target resolution and these checks.
//
// Prepare prices the same shared data sets as [Service.UploadToContexts],
// including when batching is disabled.
// A terminated shared target is priced as a new data set. An explicitly bound
// terminated target returns [DataSetPDPPaymentTerminatedError].
// [ErrUploadTargetPending] means the target is not yet stable enough to price.
// If creation fails without a known data-set reference, a lookup with no
// match prices a new data set. This does not establish that retrying the
// upload is safe.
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
		var err error
		summary, err = s.prepareCosts(ctx, opts)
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

func (s *Service) prepareCosts(ctx context.Context, opts *PrepareOptions) (*costs.MultiContextCosts, error) {
	if s.costCalc == nil {
		return nil, fmt.Errorf("%w: no CostCalculator configured", ErrUninitialized)
	}
	for i, target := range opts.Contexts {
		if err := checkUploadReader(target); err != nil {
			return nil, fmt.Errorf("contexts[%d]: %w", i, err)
		}
	}
	targets := s.uploadTargets()
	var release func()
	if b := s.uploadBatcher; b != nil {
		for _, target := range opts.Contexts {
			if err := b.validateTarget(target); err != nil {
				return nil, err
			}
		}
		ctx, release = b.bindContext(ctx)
	} else {
		ctx, release = targets.lookupContext(ctx)
	}
	defer release()
	snapshots, err := targets.snapshotCostTargets(opts.Contexts)
	if err != nil {
		return nil, err
	}
	if err := uploadBatchContextError(ctx, nil); err != nil {
		return nil, err
	}
	var summary *costs.MultiContextCosts
	refs, err := s.prepareRefs(ctx, opts, snapshots)
	if err == nil {
		summary, err = s.calculateMultiContextCosts(ctx, s.payerAddr, opts.PieceSizes, refs, MultiCostOptions{
			ExtraRunwayEpochs: opts.ExtraRunwayEpochs,
			BufferEpochs:      opts.BufferEpochs,
		})
	}
	err = uploadBatchContextError(ctx, err)
	if targetErr := targets.checkCostTargets(snapshots); targetErr != nil {
		if err == nil || errors.Is(targetErr, ErrClosed) {
			return nil, targetErr
		}
		return nil, errors.Join(targetErr, err)
	}
	if err != nil {
		return nil, err
	}
	return summary, nil
}

func (s *Service) prepareRefs(ctx context.Context, opts *PrepareOptions, snapshots []uploadTargetSnapshot) ([]ContextCostRef, error) {
	const op = "prepare upload"
	refs := make([]ContextCostRef, len(opts.Contexts))
	targets := slices.Clone(opts.Contexts)
	var existing []dataSetCostTarget
	for i, target := range targets {
		refs[i].Provider = target.GetProviderInfo()
		cost := dataSetCostTarget{index: i}
		dataSet, bound := target.DataSetRef()
		if bound {
			cost.clientID = new(dataSet.ClientDataSetID())
		} else {
			parent := target.(unboundUploadTarget)
			if provider, ok := parent.(*ProviderContext); ok {
				parent = s.uploadProvider(provider)
			}
			ref, err := snapshots[i].resolve(ctx, parent)
			if ref != nil && terminatedSharedDataSet(*ref, err) {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("contexts[%d]: %w", i, err)
			}
			if ref == nil {
				if snapshots[i].ref != nil {
					return nil, ErrUploadTargetPending
				}
				continue
			}
			targets[i], err = parent.forDataSet(*ref)
			if err != nil {
				return nil, fmt.Errorf("contexts[%d]: %w", i, err)
			}
			dataSet = *ref
			cost.shared = ref
		}
		refs[i].DataSetID = new(dataSet.DataSetID())
		existing = append(existing, cost)
	}

	var block uint64
	if len(existing) > 0 {
		var err error
		block, err = s.dataSetCostBlock(ctx, op)
		if err != nil {
			return nil, err
		}
	}
	active := existing[:0]
	for _, cost := range existing {
		i := cost.index
		if bound, ok := targets[i].(*DataSetContext); ok {
			resolved, err := s.prepareBinding(ctx, bound, &cost, block)
			if err != nil {
				return nil, fmt.Errorf("contexts[%d]: %w", i, err)
			}
			if resolved == nil {
				targets[i] = opts.Contexts[i]
				refs[i].DataSetID = nil
				continue
			}
			targets[i] = resolved
		}
		active = append(active, cost)
	}
	if _, err := resolveTargetModes(ctx, op, targets, ""); err != nil {
		return nil, err
	}
	for i, target := range targets {
		refs[i].WithCDN = target.CDNEnabled()
	}
	if err := s.readDataSetCostStateAt(ctx, op, s.payerAddr, refs, active, block); err != nil {
		return nil, err
	}
	for _, cost := range active {
		i := cost.index
		if cost.shared != nil && refs[i].DataSetID != nil {
			if err := validateSharedAppend(ctx, targets[i]); err != nil {
				return nil, fmt.Errorf("contexts[%d]: %w", i, err)
			}
		}
	}
	return refs, nil
}

type costSnapshotAt struct {
	reader dataSetCostSnapshotReader
	block  uint64
}

func (r costSnapshotAt) GetDataSetWithMetadata(ctx context.Context, id types.BigInt) (*warmstorage.DataSetInfo, map[string]string, error) {
	return r.reader.GetDataSetWithMetadataAt(ctx, id, r.block)
}

// A nil binding prices a verified, terminated shared data set as a new target.
func (s *Service) prepareBinding(ctx context.Context, bound *DataSetContext, cost *dataSetCostTarget, block uint64) (*DataSetContext, error) {
	ref := bound.ref
	if bound.core.binding != nil {
		return bound, bound.core.checkBoundWrite(ref)
	}
	var info *warmstorage.DataSetInfo
	var md map[string]string
	var err error
	reader := bound.dataSetReader()
	pinned, ok := s.dataSetCostReader.(dataSetCostSnapshotReader)
	_, supportsSnapshot := reader.(DataSetSnapshotReader)
	if !ok || !supportsSnapshot || !sameDataSetReader(reader, s.dsReader) {
		info, md, err = bound.readTransferRecord(ctx, cost.shared != nil)
	}
	if ok && err == nil {
		local := md
		info, md, err = ref.readUploadSnapshot(ctx, costSnapshotAt{reader: pinned, block: block}, s.payerAddr, cost.shared != nil)
		if err == nil && local != nil && !metadataMatches(local, md) {
			return nil, fmt.Errorf("%w: context and pricing data set metadata differ", ErrDataSetCorrelationConflict)
		}
		cost.record = info
	}
	if err != nil {
		if cost.shared != nil && terminatedSharedDataSet(ref, err) {
			return nil, nil
		}
		return nil, err
	}
	if cost.shared != nil && !metadataMatches(bound.DataSetMetadata(), md) {
		return nil, fmt.Errorf("%w: shared data set metadata does not match the upload target", ErrDataSetCorrelationConflict)
	}
	return (&ProviderContext{core: bound.core}).bindSnapshot(ref, md, dataSetBinding{payer: info.Payer})
}
