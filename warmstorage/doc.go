// Package warmstorage provides the WarmStorage (FWSS) service for managing
// storage contracts, data sets, and pricing.
//
// FWSS (Filecoin Warm Storage Service) is the canonical storage contract.
// The root synapse Client supplies the chain's known FWSS, StateView, and
// PDPVerifier addresses when constructing this service. Low-level callers
// that instantiate Service directly must provide those addresses explicitly.
//
// Key operations: data set management (including [Service.TerminateDataSet]
// for direct FWSS teardown), constant-cost active-piece presence checks through
// [Service.HasActivePieces], cursor-based exact counts through
// [Service.GetActivePieceCount], [Service.GetPriceList], approved-provider
// reads, and provider allocation.
//
// [EnhancedDataSetInfo] exposes its embedded [DataSetInfo] fields directly.
// Reading a promoted field from a zero EnhancedDataSetInfo does not panic;
// each field retains its ordinary zero value, including nil pointer and map
// fields. Callers should check identifiers when they require a complete
// on-chain identity.
//
// The root synapse Client wires WarmStorage together with the other
// write-capable services so transaction nonce allocation is coordinated for
// a shared signer. Standalone services create their own nonce coordinator
// when constructed with write dependencies.
//
// Write methods accept [WithOnSubmitted] to report successful broadcast
// synchronously, before any receipt waiting. This notification does not indicate
// confirmation. Sending errors return [BroadcastError] with the original signed
// transaction and cause; a nil result does not establish that the node rejected
// it. Persist the hash from the callback, the result, or that transaction, then
// resume with [Service.WaitForTransaction].
//
// [Service.TopUpCDNPaymentRails] requires each amount to be within [0, 2^256-1]
// and at least one amount to be positive. Invalid amounts return
// [ErrInvalidArgument] before nonce acquisition or signing.
//
// Errors are returned as wrapped sentinels or typed errors. Use errors.Is for
// sentinels and errors.AsType for typed errors:
//
//   - ErrNotFound: returned when a queried record (e.g. data set) does not
//     exist. Getter methods document which lookups can produce this.
//   - ErrDataSetCorrelationConflict: returned when a payer-scoped client
//     data-set ID or add-pieces nonce is consumed but does not resolve to the
//     expected record. The value must not be reused.
//   - ErrInvalidArgument: returned when required arguments are nil, zero,
//     or otherwise malformed.
//   - ErrPDPVerifierNotConfigured: returned when a PDPVerifier-dependent read
//     is used without configuring a PDPVerifier address.
//   - ErrDataSetUnavailable: returned by strict PDPVerifier-backed queries when
//     a data set is missing or no longer live. HasActivePieces is deliberately
//     an existence predicate and reports those data sets as false, nil;
//     GetActivePieceCount remains a strict exact-value query and returns the
//     sentinel.
//   - ErrWriteNotConfigured: returned when a write method is used without
//     write dependencies.
//   - DataSetNotLiveError: returned by ValidateDataSet when PDPVerifier reports
//     that the data set is not live. It matches ErrDataSetUnavailable.
//   - DataSetNotManagedError: returned by ValidateDataSet when the data set is
//     managed by another listener.
package warmstorage
