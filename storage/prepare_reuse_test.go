package storage

import (
	"context"
	"io"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/strahe/synapse-go/chain"
	"github.com/strahe/synapse-go/costs"
	"github.com/strahe/synapse-go/payments"
	"github.com/strahe/synapse-go/piece"
	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

func TestPreparePricesSharedDataSetAsAppend(t *testing.T) {
	svc := newTestService()
	identity := serviceTestIdentity()
	svc.uploadBatcher = mustUploadBatcher(t, identity, mustTestSigner(t), WithUploadIdleWait(0))
	target := sharedBatchTestTarget(identity, 1)
	target.dataSetMetadata = map[string]string{"withCDN": ""}
	commits := recordSharedBatchCommits(target)
	target.findDataSetFn = func(_ context.Context, id types.BigInt) (DataSetRef, bool, error) {
		ref := commits.lastDataSet()
		return ref, ref.ClientDataSetID().Equal(id), nil
	}
	target.storeFn = func(_ context.Context, r io.Reader, _ *StoreOptions) (*StoreResult, error) {
		info, err := piece.Calculate(r)
		return &StoreResult{PieceCID: info.CIDv2, Size: int64(info.RawSize)}, err
	}
	contexts := []StorageContext{target}
	upload := func(value string) CopyResult {
		t.Helper()
		result, err := svc.UploadToContexts(t.Context(), strings.NewReader(strings.Repeat(value, 127)), contexts, nil)
		if err != nil {
			t.Fatal(err)
		}
		return result.Copies[0]
	}
	first := upload("a")
	info := activePrepareDataSetInfo(first.DataSetID)
	info.ClientDataSetID = commits.lastDataSet().ClientDataSetID()
	reader := &prepareCostReader{info: info, leaves: big.NewInt(4)}
	prices := sharedDataSetPrices{}
	calc, err := costs.New(costs.Options{
		WarmStorageAddress: svc.recordKeeper, USDFCTokenAddress: svc.paymentToken,
		WarmStorage: prices, Payments: prices, Caller: reader,
	})
	if err != nil {
		t.Fatal(err)
	}
	svc.costCalc, svc.dataSetCostReader, svc.funder = calc, reader, &mutatingFunder{}
	sizes := []uint64{127}
	quote, err := svc.Prepare(t.Context(), &PrepareOptions{Contexts: contexts, PieceSizes: sizes})
	if err != nil {
		t.Fatal(err)
	}
	want, err := svc.CalculateMultiContextCosts(t.Context(), sizes, []ContextCostRef{{DataSetID: &first.DataSetID}}, MultiCostOptions{}, testPayer())
	if err != nil {
		t.Fatal(err)
	}
	second := upload("b")
	if !first.IsNewDataSet || second.IsNewDataSet || !second.DataSetID.Equal(first.DataSetID) {
		t.Fatalf("expected append to first data set, got %+v then %+v", first, second)
	}
	got := quote.Costs
	if got.DepositNeeded.Cmp(want.DepositNeeded) != 0 || got.Fees.CreateDataSetFee.Sign() != 0 ||
		got.Lockup.LifecycleLockup.Sign() != 0 || got.Lockup.CDNLockup.Sign() != 0 || got.Lockup.CacheMissLockup.Sign() != 0 {
		t.Fatalf("shared target deposit=%s, want %s by ID, fees=%+v lockup=%+v", got.DepositNeeded, want.DepositNeeded, got.Fees, got.Lockup)
	}
}

type sharedDataSetPrices struct{}

func (sharedDataSetPrices) GetPriceList(context.Context) (*warmstorage.PriceList, error) {
	return &warmstorage.PriceList{
		Rates: warmstorage.PriceListRates{DatasetFeePerMonth: big.NewInt(13 * chain.EpochsPerMonth)},
		Fees:  warmstorage.PriceListFees{CreateDataSetFee: big.NewInt(3)},
		Lockups: warmstorage.PriceListLockups{
			LifecycleReserveTarget: big.NewInt(17), CDNLockupAmount: big.NewInt(5), CacheMissLockupAmount: big.NewInt(7),
		},
	}, nil
}

func (sharedDataSetPrices) AccountInfo(context.Context, common.Address, common.Address) (*payments.AccountState, error) {
	return &payments.AccountState{Funds: new(big.Int), LockupCurrent: new(big.Int), LockupRate: big.NewInt(13)}, nil
}

func (sharedDataSetPrices) ServiceApproval(context.Context, common.Address, common.Address, common.Address) (*payments.OperatorApproval, error) {
	return &payments.OperatorApproval{}, nil
}
