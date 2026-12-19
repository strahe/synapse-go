package costs

import (
	"fmt"
	"math/big"

	"github.com/strahe/synapse-go/chain"
	"github.com/strahe/synapse-go/warmstorage"
)

// CalculateEffectiveRate computes the storage rate for the given contract
// billable size in bytes, not the sum of raw piece payload sizes; obtain it
// with [PieceSizesToLeafCount] and [LeafCountToBillableBytes].
// The per-epoch rate is the combined monthly charge divided by epochsPerMonth.
// If epochsPerMonth is zero or negative, chain.EpochsPerMonth is used as a safe default.
// Nil sizeBytes, pricePerTiBPerMonth, or datasetFeePerMonth are treated as zero.
func CalculateEffectiveRate(
	sizeBytes *big.Int,
	pricePerTiBPerMonth *big.Int,
	datasetFeePerMonth *big.Int,
	epochsPerMonth int64,
) EffectiveRate {
	if epochsPerMonth <= 0 {
		epochsPerMonth = chain.EpochsPerMonth
	}
	epm := big.NewInt(epochsPerMonth)

	if sizeBytes == nil {
		sizeBytes = new(big.Int)
	}
	if pricePerTiBPerMonth == nil {
		pricePerTiBPerMonth = new(big.Int)
	}
	if datasetFeePerMonth == nil {
		datasetFeePerMonth = new(big.Int)
	}

	if sizeBytes.Sign() == 0 {
		return EffectiveRate{
			RatePerEpoch: new(big.Int),
			RatePerMonth: new(big.Int),
		}
	}

	ratePerMonth := new(big.Int).Mul(pricePerTiBPerMonth, sizeBytes)
	ratePerMonth.Div(ratePerMonth, bigTiB)
	ratePerMonth.Add(ratePerMonth, datasetFeePerMonth)

	return EffectiveRate{
		RatePerEpoch: new(big.Int).Div(ratePerMonth, epm),
		RatePerMonth: ratePerMonth,
	}
}

// CalculateUploadFees computes a conservative one-time upload fee estimate from
// the price list. Every piece is priced as its own add-pieces operation because
// runtime batch boundaries cannot be inferred from raw sizes alone.
func CalculateUploadFees(priceList *warmstorage.PriceList, isNewDataSet bool, pieceSizes []uint64) (UploadFees, error) {
	if err := validatePieceSizes(pieceSizes); err != nil {
		return UploadFees{}, fmt.Errorf("costs.CalculateUploadFees: %w", err)
	}
	if priceList == nil {
		priceList = &warmstorage.PriceList{}
	}
	pieces := new(big.Int).SetUint64(uint64(len(pieceSizes)))

	createDataSetFee := new(big.Int)
	if isNewDataSet {
		createDataSetFee.Set(zeroBig(priceList.Fees.CreateDataSetFee))
	}
	singlePieceFee := new(big.Int).Add(zeroBig(priceList.Fees.AddPiecesBaseFee), zeroBig(priceList.Fees.AddPiecesPerPieceFee))
	addPiecesFee := new(big.Int).Mul(singlePieceFee, pieces)
	total := new(big.Int).Add(createDataSetFee, addPiecesFee)

	return UploadFees{
		CreateDataSetFee: createDataSetFee,
		AddPiecesFee:     addPiecesFee,
		Total:            total,
	}, nil
}

func resolvePendingPayments(isNew bool, pending *big.Int) (*big.Int, error) {
	if !isNew && pending == nil {
		return nil, fmt.Errorf("%w: PendingOneTimePayments is required for an existing data set", ErrInvalidArgument)
	}
	if pending != nil && pending.Sign() < 0 {
		return nil, fmt.Errorf("%w: PendingOneTimePayments must be non-negative", ErrInvalidArgument)
	}
	return copyBigOrDefault(pending, nil), nil
}

// CalculateLifecycleReserveFunding computes the maximum lifecycle reserve lockup
// across all ways to batch the planned pieces. For a new data set, the current
// reserve is ignored and the reserve starts at the configured target.
// Pending payments are required for an existing data set and default to zero
// for a new one.
// The calculation does not modify its inputs.
func CalculateLifecycleReserveFunding(calc LifecycleReserveCalculation) (LifecycleReserveFunding, error) {
	if err := validatePieceSizes(calc.PieceSizes); err != nil {
		return LifecycleReserveFunding{}, fmt.Errorf("costs.CalculateLifecycleReserveFunding: %w", err)
	}

	pending, err := resolvePendingPayments(calc.IsNewDataSet, calc.PendingOneTimePayments)
	if err != nil {
		return LifecycleReserveFunding{}, fmt.Errorf("costs.CalculateLifecycleReserveFunding: %w", err)
	}
	priceList := calc.PriceList
	if priceList == nil {
		priceList = &warmstorage.PriceList{}
	}
	target := zeroBig(priceList.Lockups.LifecycleReserveTarget)
	threshold := zeroBig(priceList.Lockups.ReplenishThreshold)
	initialLockup := new(big.Int)
	reserveBalance := new(big.Int)
	if calc.IsNewDataSet {
		initialLockup.Set(target)
		reserveBalance.Set(target)
		pending.Add(pending, zeroBig(priceList.Fees.CreateDataSetFee))
	} else {
		if calc.CurrentLifecycleReserveBalance == nil {
			return LifecycleReserveFunding{}, fmt.Errorf(
				"costs.CalculateLifecycleReserveFunding: %w: CurrentLifecycleReserveBalance is required for an existing dataset",
				ErrInvalidArgument,
			)
		}
		if calc.CurrentLifecycleReserveBalance.Sign() < 0 {
			return LifecycleReserveFunding{}, fmt.Errorf(
				"costs.CalculateLifecycleReserveFunding: %w: CurrentLifecycleReserveBalance must be non-negative",
				ErrInvalidArgument,
			)
		}
		reserveBalance.Set(calc.CurrentLifecycleReserveBalance)
	}

	perPiece := zeroBig(priceList.Fees.AddPiecesPerPieceFee)
	singlePieceFee := new(big.Int).Add(zeroBig(priceList.Fees.AddPiecesBaseFee), perPiece)
	reserveReplenishment := new(big.Int)
	remaining := 0
	reserveBalance.Sub(reserveBalance, pending)
	for i := range calc.PieceSizes {
		reserveBalance.Sub(reserveBalance, singlePieceFee)
		if reserveBalance.Cmp(threshold) < 0 {
			refill := new(big.Int).Sub(target, reserveBalance)
			reserveReplenishment.Add(reserveReplenishment, refill)
			reserveBalance.Set(target)
			remaining = len(calc.PieceSizes) - i - 1
		}
	}

	// Single-piece batches maximize the number of base fees through the last
	// refill. Including every remaining piece in that batch also covers all
	// per-piece fees and leaves the reserve at its target.
	if remaining > 0 {
		tailFees := new(big.Int).Mul(perPiece, big.NewInt(int64(remaining)))
		reserveReplenishment.Add(reserveReplenishment, tailFees)
		reserveBalance.Set(target)
	}

	return LifecycleReserveFunding{
		InitialLockup:        initialLockup,
		ReserveReplenishment: reserveReplenishment,
		Total:                new(big.Int).Add(initialLockup, reserveReplenishment),
		FinalReserveBalance:  reserveBalance,
	}, nil
}

// CalculateAdditionalLockupRequired bounds the additional lockup across all
// batch groupings, including lifecycle reserve replenishment. A nil price
// list uses zero prices. It does not modify its inputs.
func CalculateAdditionalLockupRequired(calc AdditionalLockupCalculation) (AdditionalLockup, error) {
	const op = "costs.CalculateAdditionalLockupRequired"
	if err := validatePieceSizes(calc.PieceSizes); err != nil {
		return AdditionalLockup{}, fmt.Errorf("%s: %w", op, err)
	}
	state, err := resolveDataSetCostState(
		calc.IsNewDataSet,
		calc.CurrentDataSetLeafCount,
		calc.CurrentLifecycleReserveBalance,
		calc.PendingOneTimePayments,
		calc.PDPEndEpoch,
		calc.Pricing,
	)
	if err != nil {
		return AdditionalLockup{}, fmt.Errorf("%s: %w", op, err)
	}
	period := calc.LockupPeriod
	if period == nil || period.Sign() <= 0 {
		period = requiredLockupPeriod(calc.PriceList)
	}
	target := uploadCostTarget{isNewDataSet: calc.IsNewDataSet, withCDN: calc.EnableCDN, state: state}
	lockup, _, err := calculateAdditionalLockupRequired(
		calc.PieceSizes, pieceSizesToLeafCount(calc.PieceSizes), calc.PriceList, period, target,
	)
	if err != nil {
		return AdditionalLockup{}, fmt.Errorf("%s: %w", op, err)
	}
	return lockup, nil
}

func calculateAdditionalLockupRequired(
	pieceSizes []uint64,
	addedLeaves *big.Int,
	priceList *warmstorage.PriceList,
	defaultPeriod *big.Int,
	target uploadCostTarget,
) (AdditionalLockup, EffectiveRate, error) {
	if priceList == nil {
		priceList = &warmstorage.PriceList{}
	}
	state := target.state
	reserve, err := CalculateLifecycleReserveFunding(LifecycleReserveCalculation{
		PriceList:                      priceList,
		PieceSizes:                     pieceSizes,
		IsNewDataSet:                   target.isNewDataSet,
		CurrentLifecycleReserveBalance: state.reserveBalance,
		PendingOneTimePayments:         state.pendingPayments,
	})
	if err != nil {
		return AdditionalLockup{}, EffectiveRate{}, err
	}
	rate := CalculateEffectiveRate(
		leafCountToBillableBytes(new(big.Int).Add(state.leaves, addedLeaves)),
		priceList.Rates.StoragePerTiBPerMonth,
		priceList.Rates.DatasetFeePerMonth,
		chain.EpochsPerMonth,
	)

	peakRate := rate.RatePerEpoch
	if state.paymentRate.Cmp(peakRate) > 0 {
		peakRate = state.paymentRate
	}
	// Replenishment resets the period before the payment rate changes.
	peakPeriod := state.lockupPeriod
	if target.isNewDataSet || (reserve.ReserveReplenishment.Sign() > 0 && defaultPeriod.Cmp(peakPeriod) > 0) {
		peakPeriod = defaultPeriod
	}
	rateDelta := new(big.Int).Sub(peakRate, state.paymentRate)
	streamingLockup := new(big.Int).Mul(peakRate, peakPeriod)
	streamingLockup.Sub(streamingLockup, new(big.Int).Mul(state.paymentRate, state.lockupPeriod))

	cdnLockup := new(big.Int)
	cacheMissLockup := new(big.Int)
	if target.isNewDataSet && target.withCDN {
		cdnLockup.Set(zeroBig(priceList.Lockups.CDNLockupAmount))
		cacheMissLockup.Set(zeroBig(priceList.Lockups.CacheMissLockupAmount))
	}

	totalLockup := new(big.Int).Add(streamingLockup, reserve.Total)
	totalLockup.Add(totalLockup, cdnLockup)
	totalLockup.Add(totalLockup, cacheMissLockup)

	return AdditionalLockup{
		RateDeltaPerEpoch:    rateDelta,
		StreamingLockup:      streamingLockup,
		LifecycleLockup:      reserve.InitialLockup,
		ReserveReplenishment: reserve.ReserveReplenishment,
		CDNLockup:            cdnLockup,
		CacheMissLockup:      cacheMissLockup,
		Total:                totalLockup,
	}, rate, nil
}

// CalculateDepositNeeded computes the USDFC deposit required to cover lockup,
// runway, and buffer.
//
// Extra runway and buffer cover the current rate plus all increases.
// The buffer is skipped only for a single new data set committed in one
// operation on an account with zero current lockup rate.
//
// Nil *big.Int fields are treated as zero. Negative epoch counts are clamped
// to zero. The calculation does not modify its inputs.
func CalculateDepositNeeded(calc DepositCalculation) *big.Int {
	currentLockupRate := zeroBig(calc.CurrentLockupRate)
	combinedRate := new(big.Int).Add(currentLockupRate, zeroBig(calc.RateDelta))
	epochs := big.NewInt(max(calc.ExtraRunwayEpochs, 0))
	if currentLockupRate.Sign() != 0 || !calc.IsNewDataSet {
		epochs.Add(epochs, big.NewInt(max(calc.BufferEpochs, 0)))
	}

	deposit := new(big.Int).Mul(combinedRate, epochs)
	deposit.Add(deposit, zeroBig(calc.AdditionalLockup))
	deposit.Add(deposit, zeroBig(calc.Debt))
	deposit.Sub(deposit, zeroBig(calc.AvailableFunds))
	if deposit.Sign() < 0 {
		deposit.SetInt64(0)
	}
	return deposit
}

func zeroBig(v *big.Int) *big.Int {
	if v == nil {
		return new(big.Int)
	}
	return v
}

// isFWSSMaxApproved returns true when all FWSS approval conditions are met.
// Nil *big.Int fields are treated as zero (not approved).
func isFWSSMaxApproved(approved bool, rateAllowance, lockAllowance, maxLockPeriod, requiredLockupPeriod *big.Int) bool {
	if !approved {
		return false
	}
	if rateAllowance == nil || rateAllowance.Cmp(maxUint256) != 0 {
		return false
	}
	// lockAllowance uses a threshold (not exact) because the contract decrements it on CDN payments.
	if lockAllowance == nil || lockAllowance.Cmp(halfMaxUint256) < 0 {
		return false
	}
	required := copyBigOrDefault(requiredLockupPeriod, big.NewInt(DefaultLockupPeriod))
	if required.Sign() <= 0 {
		required.SetInt64(DefaultLockupPeriod)
	}
	if maxLockPeriod == nil || maxLockPeriod.Cmp(required) < 0 {
		return false
	}
	return true
}

func copyBigOrDefault(v, def *big.Int) *big.Int {
	if v != nil {
		return new(big.Int).Set(v)
	}
	if def != nil {
		return new(big.Int).Set(def)
	}
	return new(big.Int)
}

func requiredLockupPeriod(priceList *warmstorage.PriceList) *big.Int {
	if priceList != nil && priceList.Lockups.DefaultLockupPeriod != nil && priceList.Lockups.DefaultLockupPeriod.Sign() > 0 {
		return new(big.Int).Set(priceList.Lockups.DefaultLockupPeriod)
	}
	return big.NewInt(DefaultLockupPeriod)
}
