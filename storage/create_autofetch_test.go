package storage

import (
	"context"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

type defaultTermsReader struct{ ref DataSetRef }

func (r defaultTermsReader) GetDataSetWithMetadata(ctx context.Context, id types.BigInt) (*warmstorage.DataSetInfo, map[string]string, error) {
	info, err := r.GetDataSet(ctx, id)
	return info, map[string]string{}, err
}

func (r defaultTermsReader) GetDataSet(_ context.Context, id types.BigInt) (*warmstorage.DataSetInfo, error) {
	return &warmstorage.DataSetInfo{
		DataSetID: id, Payer: testPayer(), ProviderID: r.ref.ProviderID(),
		ClientDataSetID: r.ref.ClientDataSetID(), StorageTermsID: new(common.Hash),
	}, nil
}

func (defaultTermsReader) FindDataSetByClientDataSetID(context.Context, common.Address, types.BigInt) (*warmstorage.DataSetInfo, error) {
	return nil, warmstorage.ErrNotFound
}

func (defaultTermsReader) FindAddedPiecesByNonce(context.Context, common.Address, types.BigInt, int) (*warmstorage.AddedPieces, error) {
	return nil, warmstorage.ErrNotFound
}

type fakeFWSSDataSetReader struct {
	snapshotFn         func(context.Context, types.BigInt) (*warmstorage.DataSetInfo, map[string]string, error)
	calls              int
	gotID              types.BigInt
	info               *warmstorage.DataSetInfo
	infoErr            error
	findCalls          int
	gotPayer           common.Address
	gotClientDataSetID types.BigInt
	findInfo           *warmstorage.DataSetInfo
	findErr            error
	findFn             func(context.Context, common.Address, types.BigInt) (*warmstorage.DataSetInfo, error)
	addedCalls         int
	// addedFn answers FindAddedPiecesByNonce; nil reports no record.
	addedFn func(context.Context, common.Address, types.BigInt, int) (*warmstorage.AddedPieces, error)
	// infoFn answers GetDataSet in place of info and infoErr when set.
	infoFn func(context.Context, types.BigInt) (*warmstorage.DataSetInfo, error)
}

func (f *fakeFWSSDataSetReader) GetDataSetWithMetadata(ctx context.Context, id types.BigInt) (*warmstorage.DataSetInfo, map[string]string, error) {
	if f.snapshotFn != nil {
		return f.snapshotFn(ctx, id)
	}
	info, err := f.GetDataSet(ctx, id)
	return info, map[string]string{}, err
}

func (f *fakeFWSSDataSetReader) GetDataSet(ctx context.Context, id types.BigInt) (*warmstorage.DataSetInfo, error) {
	f.calls++
	f.gotID = id
	if f.infoFn != nil {
		return f.infoFn(ctx, id)
	}
	return f.info, f.infoErr
}

func (f *fakeFWSSDataSetReader) FindDataSetByClientDataSetID(
	ctx context.Context,
	payer common.Address,
	clientDataSetID types.BigInt,
) (*warmstorage.DataSetInfo, error) {
	f.findCalls++
	f.gotPayer = payer
	f.gotClientDataSetID = clientDataSetID
	if f.findFn != nil {
		return f.findFn(ctx, payer, clientDataSetID)
	}
	return f.findInfo, f.findErr
}

func (f *fakeFWSSDataSetReader) FindAddedPiecesByNonce(
	ctx context.Context,
	payer common.Address,
	nonce types.BigInt,
	pieceCount int,
) (*warmstorage.AddedPieces, error) {
	f.addedCalls++
	if f.addedFn != nil {
		return f.addedFn(ctx, payer, nonce, pieceCount)
	}
	return nil, warmstorage.ErrNotFound
}

func TestValidateUploadContextsWritable_DoesNotMutateImmutableTarget(t *testing.T) {
	dataSetID := types.NewBigInt(99)
	clientDataSetID := types.NewBigInt(0xBEEF)
	reader := &fakeFWSSDataSetReader{
		info: &warmstorage.DataSetInfo{
			DataSetID:       dataSetID,
			Payer:           testPayer(),
			StorageTermsID:  new(common.Hash),
			ProviderID:      testProvider().ID,
			ClientDataSetID: clientDataSetID,
		},
	}
	dataSetCtx, err := newDataSetContext(
		testProvider(),
		&fakePDPProviderClient{},
		mustTestSigner(t),
		testDataSetRef(dataSetID, clientDataSetID), WithFWSSDataSetReader(reader),
	)
	if err != nil {
		t.Fatalf("NewDataSetContext: %v", err)
	}

	svc := newTestService()
	svc.dsReader = reader
	if _, err := svc.resolveUploadTargets(context.Background(), "test", []StorageContext{dataSetCtx}, ""); err != nil {
		t.Fatalf("validateUploadContextsWritable: %v", err)
	}
	if reader.calls != 1 || !reader.gotID.Equal(dataSetID) {
		t.Fatalf("reader calls=%d dataSetID=%s", reader.calls, reader.gotID.String())
	}
	ref, ok := dataSetCtx.DataSetRef()
	if !ok || !ref.ClientDataSetID().Equal(clientDataSetID) {
		t.Fatalf("DataSetRef()=(%+v, %t), want immutable clientDataSetID %s", ref, ok, clientDataSetID.String())
	}
}
