package warmstorage

import (
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/strahe/synapse-go/internal/lifecycle"
	"github.com/strahe/synapse-go/types"
)

// ErrNotFound is returned, wrapped via fmt.Errorf with %w, when a queried
// record (e.g. a data set) does not exist on-chain. Callers should use
// errors.Is(err, warmstorage.ErrNotFound) rather than comparing for nil
// results.
var ErrNotFound = errors.New("warmstorage: not found")

// ErrUnsupportedStorageTerms indicates that an upload or cost estimate
// requires a data set with known default storage terms.
var ErrUnsupportedStorageTerms = errors.New("warmstorage: unsupported storage terms")

// ErrDataSetCorrelationConflict is returned when a client data-set ID or an
// add-pieces nonce has been consumed on-chain but does not resolve to a
// matching record. The value must not be reused.
var ErrDataSetCorrelationConflict = errors.New("warmstorage: data set correlation conflict")

// ErrUninitialized is returned when a method is invoked on a zero-value
// Service (one that was not constructed via [New]).
var ErrUninitialized = errors.New("warmstorage: service not initialized; use warmstorage.New")

// ErrClosed is returned when a method is called after the owning Client
// has been closed. It aliases the shared closed-client sentinel.
var ErrClosed = lifecycle.ErrClosed

// ErrReceiptTimeout is a convenience re-export of [types.ErrReceiptTimeout].
// The same value can be matched interchangeably with errors.Is.
var ErrReceiptTimeout = types.ErrReceiptTimeout

// ErrReceiptRPCFailure is a convenience re-export of [types.ErrReceiptRPCFailure].
// The same value can be matched interchangeably with errors.Is.
var ErrReceiptRPCFailure = types.ErrReceiptRPCFailure

// BroadcastError is a convenience re-export of the same [types.BroadcastError]
// type. Either type can be used to match a transaction send error.
type BroadcastError = types.BroadcastError

// ErrInvalidArgument is returned, wrapped, when a caller passes an argument
// that fails local precondition checks (nil IDs, zero addresses, etc.).
// Use errors.Is to detect it.
var ErrInvalidArgument = errors.New("warmstorage: invalid argument")

// ErrDataSetUnavailable is returned when PDPVerifier reports that a data set
// does not exist or is no longer live.
var ErrDataSetUnavailable = errors.New("warmstorage: data set unavailable")

// DataSetNotLiveError is returned when PDPVerifier reports that a data set is
// not live, which prevents adding pieces to it.
type DataSetNotLiveError struct {
	DataSetID types.BigInt
}

func (e *DataSetNotLiveError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("warmstorage: data set %s does not exist or is not live", e.DataSetID.String())
}

// Is makes DataSetNotLiveError match ErrDataSetUnavailable.
func (e *DataSetNotLiveError) Is(target error) bool {
	return target == ErrDataSetUnavailable
}

// DataSetNotManagedError is returned when a data set is live but managed by a
// listener other than this WarmStorage contract.
type DataSetNotManagedError struct {
	DataSetID        types.BigInt
	Listener         common.Address
	ExpectedListener common.Address
}

func (e *DataSetNotManagedError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf(
		"warmstorage: data set %s is managed by %s, not this WarmStorage contract (%s)",
		e.DataSetID.String(), e.Listener.Hex(), e.ExpectedListener.Hex(),
	)
}
