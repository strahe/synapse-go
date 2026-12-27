// Package fwssrecovery carries verified FWSS lookup outcomes between services.
package fwssrecovery

import (
	"errors"

	"github.com/ethereum/go-ethereum/common"

	"github.com/strahe/synapse-go/types"
)

var ErrMappingChanged = errors.New("client data-set ID mapping changed")

// ConsumedClientDataSetIDError identifies a consumed nonce whose data set
// was missing or mismatched in the same chain snapshot.
type ConsumedClientDataSetIDError struct {
	Payer common.Address
	ID    types.BigInt
	Err   error
}

func (e *ConsumedClientDataSetIDError) Error() string { return e.Err.Error() }
func (e *ConsumedClientDataSetIDError) Unwrap() error { return e.Err }
