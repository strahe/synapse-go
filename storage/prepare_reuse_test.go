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

func TestPrepareFundsTwoDirectUploadsToOneDataSet(t *testing.T) {
	state := &directUploadFunds{account: payments.AccountState{
		Funds: big.NewInt(3), LockupCurrent: new(big.Int), LockupRate: new(big.Int),
		LockupLastSettledAt: big.NewInt(17),
	}}
	token := common.HexToAddress("0x5005")
	calc, err := costs.New(costs.Options{
		WarmStorageAddress: testRecordKeeper(), USDFCTokenAddress: token,
		WarmStorage: state, Payments: state, Caller: state,
	})
	if err != nil {
		t.Fatal(err)
	}
	svc := mustNewService(t, Options{
		CostCalculator: calc, DataSetCostReader: state, PaymentToken: token, PaymentsFunder: state,
	})
	sp := newDirectUploadSP(t, 58)
	target := sp.target
	id := sp.reader.info.DataSetID
	contexts := []StorageContext{target}
	prepare := func(sizes ...uint64) *PrepareResult {
		t.Helper()
		quote, err := svc.Prepare(t.Context(), &PrepareOptions{
			Contexts: contexts, PieceSizes: sizes, ExtraRunwayEpochs: 0, BufferEpochs: new(int64),
		})
		if err != nil {
			t.Fatal(err)
		}
		return quote
	}
	upload := func(value string) CopyResult {
		t.Helper()
		result, err := svc.UploadToContexts(t.Context(), strings.NewReader(strings.Repeat(value, 127)), contexts, nil)
		if err != nil || result == nil || !result.Complete || len(result.Copies) != 1 {
			t.Fatalf("upload %q: result=%+v err=%v", value, result, err)
		}
		return result.Copies[0]
	}

	quote := prepare(127, 127)
	lockup := quote.Costs.Lockup
	if lockup.StreamingLockup.Cmp(big.NewInt(10)) != 0 || lockup.LifecycleLockup.Cmp(big.NewInt(10)) != 0 ||
		lockup.ReserveReplenishment.Cmp(big.NewInt(6)) != 0 {
		t.Fatalf("lockup=%+v, want 10 streaming, 10 reserve and 6 refill", lockup)
	}
	if quote.Costs.DepositNeeded.Cmp(big.NewInt(23)) != 0 || quote.Transaction == nil || quote.Transaction.IncludesApproval {
		t.Fatalf("costs=%+v transaction=%+v, want a deposit of 23 only", quote.Costs, quote.Transaction)
	}
	if _, err := quote.Transaction.Execute(t.Context()); err != nil {
		t.Fatal(err)
	}
	if state.account.Funds.Cmp(big.NewInt(26)) != 0 {
		t.Fatalf("funded balance=%s, want 26", state.account.Funds)
	}
	first := upload("a")
	if !first.IsNewDataSet || !first.DataSetID.Equal(id) || len(sp.writes) != 1 || !sp.writes[0].create {
		t.Fatalf("first copy=%+v writes=%d, want one new data set %s", first, len(sp.writes), id)
	}
	state.info = sp.reader.info
	const firstFees = 2 + 1 + 1
	state.account.Funds.Sub(state.account.Funds, big.NewInt(firstFees))
	state.account.LockupCurrent.SetInt64(10 + (10 - firstFees))
	state.account.LockupRate.SetInt64(1)
	state.info.LifecycleReserveBalance = big.NewInt(10 - firstFees)
	state.info.PendingOneTimePayments = new(big.Int)
	state.leaves = big.NewInt(4)

	remaining := prepare(127)
	if !remaining.Costs.Ready || remaining.Transaction != nil || remaining.Costs.DepositNeeded.Sign() != 0 ||
		remaining.Costs.Account.AvailableFunds.Cmp(big.NewInt(6)) != 0 ||
		remaining.Costs.Lockup.ReserveReplenishment.Cmp(big.NewInt(6)) != 0 {
		t.Fatalf("remaining costs=%+v, want 6 available to cover the refill without another deposit", remaining.Costs)
	}
	second := upload("b")
	if len(sp.writes) != 2 || sp.writes[1].create || second.IsNewDataSet || !second.DataSetID.Equal(first.DataSetID) {
		t.Fatalf("want one create then one append, got %+v then %+v", first, second)
	}
	if _, bound := target.DataSetRef(); bound {
		t.Fatal("upload bound the original provider context")
	}
}

type directUploadFunds struct {
	prepareCostReader
	account payments.AccountState
}

func (*directUploadFunds) GetPriceList(context.Context) (*warmstorage.PriceList, error) {
	return &warmstorage.PriceList{
		Rates: warmstorage.PriceListRates{DatasetFeePerMonth: big.NewInt(chain.EpochsPerMonth)},
		Fees: warmstorage.PriceListFees{
			CreateDataSetFee: big.NewInt(2), AddPiecesBaseFee: big.NewInt(1), AddPiecesPerPieceFee: big.NewInt(1),
		},
		Lockups: warmstorage.PriceListLockups{
			DefaultLockupPeriod: big.NewInt(10), LifecycleReserveTarget: big.NewInt(10), ReplenishThreshold: big.NewInt(5),
		},
	}, nil
}

func (s *directUploadFunds) AccountInfo(context.Context, common.Address, common.Address) (*payments.AccountState, error) {
	return &s.account, nil
}

func (*directUploadFunds) ServiceApproval(context.Context, common.Address, common.Address, common.Address) (*payments.OperatorApproval, error) {
	maxAllowance := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
	return &payments.OperatorApproval{
		IsApproved: true, RateAllowance: maxAllowance, LockupAllowance: maxAllowance, MaxLockupPeriod: big.NewInt(10),
	}, nil
}

func (s *directUploadFunds) FundSync(_ context.Context, amount *big.Int, _ ...payments.WriteOption) (*types.WriteResult, error) {
	s.account.Funds.Add(s.account.Funds, amount)
	return &types.WriteResult{}, nil
}

func (*directUploadFunds) GetRailAt(context.Context, types.BigInt, uint64) (*payments.RailView, error) {
	return &payments.RailView{
		From: testPayer(), Operator: testRecordKeeper(), Token: common.HexToAddress("0x5005"),
		PaymentRate: big.NewInt(1), LockupPeriod: big.NewInt(10), EndEpoch: new(big.Int),
	}, nil
}
