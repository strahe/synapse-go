// Package typeddata implements EIP-712 typed data signing for storage
// provider authentication.
//
// Supported message types:
//   - CreateDataSet: authorize dataset creation on a provider
//   - AddPieces: authorize adding pieces to a dataset
//   - TerminateService: authorize service termination
//   - SchedulePieceRemovals: authorize piece removal scheduling
//
// Domain: FilecoinWarmStorageService with chain-specific separation.
//
// [Types] and [NewDomain] must match what the FWSS contract verifies at the
// version pinned by internal/upstream.FilecoinServicesRef: the same type names,
// field names, field order and field types. Any difference changes the hash,
// so the contract rejects every signature. Unit tests don't catch a mismatch;
// integration tests do.
package typeddata
