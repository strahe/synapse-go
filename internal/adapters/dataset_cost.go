package adapters

import (
	"context"

	"github.com/strahe/synapse-go/payments"
	"github.com/strahe/synapse-go/storage"
	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

type dataSetCostReader struct {
	PDPReader
	ws  *warmstorage.Service
	pay *payments.Service
}

// NewDataSetCostReader combines the three contracts used to price an append.
func NewDataSetCostReader(pdp PDPReader, ws *warmstorage.Service, pay *payments.Service) storage.DataSetCostReader {
	return &dataSetCostReader{PDPReader: pdp, ws: ws, pay: pay}
}

func (a *dataSetCostReader) GetDataSetAt(ctx context.Context, id types.BigInt, block uint64) (*warmstorage.DataSetInfo, error) {
	return a.ws.GetDataSetAt(ctx, id, block)
}

func (a *dataSetCostReader) GetDataSetWithMetadataAt(ctx context.Context, id types.BigInt, block uint64) (*warmstorage.DataSetInfo, map[string]string, error) {
	return a.ws.GetDataSetWithMetadataAt(ctx, id, block)
}

func (a *dataSetCostReader) GetRailAt(ctx context.Context, id types.BigInt, block uint64) (*payments.RailView, error) {
	return a.pay.GetRailAt(ctx, id, block)
}
