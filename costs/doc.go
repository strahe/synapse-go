// Package costs provides cost calculation for storage operations.
//
// It computes upload costs from the warmstorage PriceList, per-piece raw sizes,
// lifecycle reserve state, one-time operation fees, lockup requirements, and
// CDN options. The calculation matches on-chain Solidity integer division for
// accuracy.
//
// # Entry points
//
//   - [Service.GetUploadCosts] — single-dataset upload cost.
//   - [Service.CalculateMultiContextCosts] — aggregate cost for any mix of new
//     and existing data sets, used by the storage manager's Prepare flow.
//   - [CalculateUploadFees] and [CalculateLifecycleReserveFunding] — pure
//     helpers for fee and reserve simulations.
//   - [PieceSizesToLeafCount] and [LeafCountToBillableBytes] — the size
//     conversions to use when composing [CalculateEffectiveRate] directly.
//
// Service reads require non-nil price, account, and approval results. Missing
// results return an error without an estimate. Explicit zero-value results are
// accepted; pure calculation helpers retain their documented nil semantics.
//
// # Piece sizes and existing state
//
// Service entry points accept a non-empty []uint64 of raw payload sizes,
// replicated to each target. Every size must be between chain.MinUploadSize
// and chain.MaxUploadSize. Added leaves are summed per piece using
// ceil(4*rawSize/127). Current and final aggregate leaf counts are converted
// to billable bytes using floor(leaves*32*127/128) before calculating rates.
// Leaf counts and aggregate sizes use arbitrary-precision integers.
//
// A new dataset requires UploadCostOptions.IsNewDataSet=true and ignores any
// supplied existing-dataset state. An existing dataset requires a non-negative
// CurrentDataSetLeafCount and CurrentLifecycleReserveBalance, plus a non-nil
// PDPEndEpoch that points to zero. PendingOneTimePayments defaults to zero and
// must otherwise be non-negative. A non-zero PDP end epoch returns
// [DataSetServiceTerminatedError]. Consequently, nil or empty single-target
// options return ErrInvalidArgument. Multi-target state comes from refs; nil
// options still uses defaults. Negative service runway and buffer values return
// ErrInvalidArgument.
//
// Supply each raw piece size to preserve per-piece rounding. Obtain the current
// leaf count from PDPVerifier.
//
// # Funding estimates
//
// A new data set locks the reserve target in AdditionalLockup.LifecycleLockup.
// For each data set, [CalculateLifecycleReserveFunding] bounds the top-ups
// in AdditionalLockup.ReserveReplenishment across all batch groupings. The
// grouping with the highest fees can differ from the one requiring the most
// reserve funding. FWSS pays operation fees from the reserve, so DepositNeeded
// does not add them separately.
//
// The service estimates each data set independently, then applies debt,
// available funds, extra runway and the execution buffer once per account.
// It skips the buffer only for a zero-rate account uploading one piece to
// one new data set. Multiple pieces can land in separate commits.
// [AccountSnapshot] reports the account state before the upload.
//
// # Glossary
//
// Epoch — Filecoin block interval (30 seconds on mainnet and calibration).
// All on-chain rates and durations are denominated in epochs; 120 epochs
// equal one hour, ~86 400 equal one month. On-chain lockup rates are
// per-epoch; effective monthly rates preserve monthly pricing precision for
// display and comparison.
//
// Basis points (bps) — one hundredth of one percent (1 bps = 0.01 %).
// Commission rates returned by warmstorage are expressed in basis points
// out of 10 000 (e.g. 500 bps = 5 %).
//
// Fees — one-time operation charges such as dataset creation and add-pieces
// submission fees. Estimates conservatively charge one add-pieces base fee per
// piece and report the result separately from the required deposit.
//
// Lifecycle reserve — fixed lockup used by FWSS to pay lifecycle operation
// fees. A new dataset starts at the configured target; an active reserve is
// replenished only when pending fees plus the threshold exceed its balance.
//
// Lockup — funds reserved on the FilecoinPay contract to guarantee a
// stream of payments. Upload cost calculations include any additional lockup
// required by the new data and report the resulting deposit requirement.
package costs
