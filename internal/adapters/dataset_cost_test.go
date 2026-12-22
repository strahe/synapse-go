package adapters

import (
	"context"
	"errors"
	"math/big"
	"testing"

	ethereum "github.com/ethereum/go-ethereum"

	"github.com/strahe/synapse-go/chain"
	"github.com/strahe/synapse-go/internal/contracts/pdpverifier"
	"github.com/strahe/synapse-go/payments"
	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

type costReadBackend struct {
	payments.Backend
	block *big.Int
	err   error
}

func (b *costReadBackend) CallContract(_ context.Context, _ ethereum.CallMsg, block *big.Int) ([]byte, error) {
	b.block = block
	return nil, b.err
}

func TestDataSetCostReaderPinsOnlyCostReads(t *testing.T) {
	backend := &costReadBackend{err: errors.New("block unavailable")}
	addrs := chain.Calibration.Addresses()
	caller, err := pdpverifier.NewPDPVerifierCaller(addrs.PDPVerifier, backend)
	if err != nil {
		t.Fatal(err)
	}
	ws, err := warmstorage.New(warmstorage.Options{Client: backend, FWSS: addrs.FWSS, ViewContract: addrs.StateView})
	if err != nil {
		t.Fatal(err)
	}
	pay, err := payments.New(payments.Options{Backend: backend, ChainID: 314159, FilPayAddress: addrs.Payments})
	if err != nil {
		t.Fatal(err)
	}
	reader := NewDataSetCostReader(NewPDPVerifierReader(caller, backend, addrs.PDPVerifier, 0), ws, pay)
	snapshots, ok := reader.(interface {
		GetDataSetWithMetadataAt(context.Context, types.BigInt, uint64) (*warmstorage.DataSetInfo, map[string]string, error)
	})
	if !ok {
		t.Fatal("missing block-pinned data set snapshots")
	}
	ctx, id := t.Context(), types.NewBigInt(42)
	check := func(err error, want *big.Int) {
		t.Helper()
		if !errors.Is(err, backend.err) {
			t.Fatalf("read error = %v, want wrapped RPC failure", err)
		}
		if (backend.block == nil) != (want == nil) || want != nil && want.Cmp(backend.block) != 0 {
			t.Fatalf("read at block %v, want %v", backend.block, want)
		}
		backend.block = nil
	}
	for _, height := range []uint64{0, 12345} {
		block := new(big.Int).SetUint64(height)
		_, err := reader.GetDataSetLeafCountAt(ctx, id, height)
		check(err, block)
		_, err = reader.GetDataSetAt(ctx, id, height)
		check(err, block)
		_, _, err = snapshots.GetDataSetWithMetadataAt(ctx, id, height)
		check(err, block)
		_, err = reader.GetRailAt(ctx, id, height)
		check(err, block)
	}
	_, err = ws.GetDataSet(ctx, id)
	check(err, nil)
	_, _, err = ws.GetDataSetWithMetadata(ctx, id)
	check(err, nil)
	_, err = pay.GetRail(ctx, id)
	check(err, nil)
}
