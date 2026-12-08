package chain

import (
	"errors"
	"fmt"
	"math/big"
)

// ErrUnknownChain is returned when an unrecognized chain or chain ID is used.
var ErrUnknownChain = errors.New("chain: unknown chain")

// Chain identifies a Filecoin network. The zero value is not a valid chain.
type Chain uint8

const (
	// Calibration is the Filecoin test network (chain ID 314159).
	Calibration Chain = iota + 1
	// Mainnet is the Filecoin production network (chain ID 314).
	Mainnet

	chainCount // sentinel for array sizing; unexported
)

var chainIDs = [chainCount]int64{
	Mainnet:     314,
	Calibration: 314159,
}

var chainNames = [chainCount]string{
	Mainnet:     "mainnet",
	Calibration: "calibration",
}

func (c Chain) known() bool {
	return c != 0 && c < chainCount
}

// ChainID returns the EIP-155 chain ID for this chain.
func (c Chain) ChainID() int64 {
	if c.known() {
		return chainIDs[c]
	}
	return 0
}

// BigChainID returns the chain ID as a *big.Int, convenient for go-ethereum calls.
func (c Chain) BigChainID() *big.Int {
	return big.NewInt(c.ChainID())
}

// LegacyPieceStorageIDLimit returns the first data set ID using compact piece
// storage. Unknown chains return zero. Earlier IDs retain legacy storage.
func (c Chain) LegacyPieceStorageIDLimit() uint64 {
	switch c {
	case Mainnet:
		return 1559
	case Calibration:
		return 32331
	default:
		return 0
	}
}

// String returns the human-readable network name.
func (c Chain) String() string {
	if c.known() {
		return chainNames[c]
	}
	return fmt.Sprintf("chain(%d)", c)
}

// FromID returns the Chain for the given EIP-155 chain ID.
func FromID(id int64) (Chain, error) {
	for c := Chain(1); c < chainCount; c++ {
		if chainIDs[c] == id {
			return c, nil
		}
	}
	return 0, fmt.Errorf("%w: chain ID %d", ErrUnknownChain, id)
}
