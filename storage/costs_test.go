package storage_test

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/strahe/synapse-go/chain"
	"github.com/strahe/synapse-go/costs"
	"github.com/strahe/synapse-go/payments"
	"github.com/strahe/synapse-go/storage"
	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

func costPricing(rate int64) *costs.DataSetPricing {
	return &costs.DataSetPricing{
		StorageTermsID: new(common.Hash),
		PaymentRate:    big.NewInt(rate),
		LockupPeriod:   big.NewInt(costs.DefaultLockupPeriod),
	}
}

func activeStorageCostRef(dataSetID types.BigInt, leaves *big.Int) storage.ContextCostRef {
	return storage.ContextCostRef{
		DataSetID:                      &dataSetID,
		Pricing:                        costPricing(0),
		CurrentDataSetLeafCount:        leaves,
		CurrentLifecycleReserveBalance: big.NewInt(1_000_000),
		PendingOneTimePayments:         new(big.Int),
		PDPEndEpoch:                    new(types.Epoch),
	}
}

func activeCostsRef(leaves *big.Int) costs.MultiContextRef {
	return costs.MultiContextRef{
		Pricing:                        costPricing(0),
		CurrentDataSetLeafCount:        leaves,
		CurrentLifecycleReserveBalance: big.NewInt(1_000_000),
		PendingOneTimePayments:         new(big.Int),
		PDPEndEpoch:                    new(types.Epoch),
	}
}

func TestServiceCalculateMultiContextCosts_EnableCDNPropagatesToRefs(t *testing.T) {
	costSvc, err := costs.New(costs.Options{
		Chain: chain.Calibration,
		WarmStorage: fixedWarmStorageReader{priceList: &warmstorage.PriceList{
			Token: common.HexToAddress("0xbeef"),
			Rates: warmstorage.PriceListRates{
				StoragePerTiBPerMonth: big.NewInt(288000),
			},
			Fees: warmstorage.PriceListFees{
				AddPiecesBaseFee:     big.NewInt(10),
				AddPiecesPerPieceFee: big.NewInt(1),
			},
			Lockups: warmstorage.PriceListLockups{
				DefaultLockupPeriod:   big.NewInt(costs.DefaultLockupPeriod),
				CDNLockupAmount:       big.NewInt(17),
				CacheMissLockupAmount: big.NewInt(23),
			},
		}},
		Payments: fixedPaymentsReader{
			account: &payments.AccountState{
				Funds:         new(big.Int),
				LockupCurrent: new(big.Int),
				LockupRate:    new(big.Int),
			},
			approval: &payments.OperatorApproval{
				IsApproved:      true,
				RateAllowance:   new(big.Int).SetUint64(^uint64(0)),
				LockupAllowance: new(big.Int).SetUint64(^uint64(0)),
				RateUsage:       new(big.Int),
				LockupUsage:     new(big.Int),
				MaxLockupPeriod: big.NewInt(0),
			},
		},
		Caller: noopContractCaller{},
	})
	if err != nil {
		t.Fatalf("costs.New: %v", err)
	}

	payer := common.HexToAddress("0x1001")
	svc, err := storage.New(storage.Options{CostCalculator: costSvc, PayerAddress: payer})
	if err != nil {
		t.Fatalf("storage.New: %v", err)
	}
	actual, err := svc.CalculateMultiContextCosts(
		context.Background(),
		slices.Repeat([]uint64{128}, 41),
		[]storage.ContextCostRef{{CurrentDataSetLeafCount: new(big.Int)}},
		storage.MultiCostOptions{EnableCDN: true},
		common.Address{},
	)
	if err != nil {
		t.Fatalf("storage.CalculateMultiContextCosts: %v", err)
	}

	expected, err := costSvc.CalculateMultiContextCosts(
		context.Background(),
		payer,
		slices.Repeat([]uint64{128}, 41),
		[]costs.MultiContextRef{{IsNewDataSet: true, WithCDN: true}},
		nil,
	)
	if err != nil {
		t.Fatalf("costSvc.CalculateMultiContextCosts: %v", err)
	}

	assertMultiContextCostsEqual(t, actual, expected)
}

func TestServiceCalculateMultiContextCosts_IgnoresCurrentSizeForNewDataSets(t *testing.T) {
	costSvc, err := costs.New(costs.Options{
		Chain: chain.Calibration,
		WarmStorage: fixedWarmStorageReader{priceList: &warmstorage.PriceList{
			Token: common.HexToAddress("0xbeef"),
			Rates: warmstorage.PriceListRates{
				StoragePerTiBPerMonth: big.NewInt(1000),
			},
			Lockups: warmstorage.PriceListLockups{
				DefaultLockupPeriod: big.NewInt(costs.DefaultLockupPeriod),
			},
		}},
		Payments: fixedPaymentsReader{
			account: &payments.AccountState{
				Funds:         new(big.Int),
				LockupCurrent: new(big.Int),
				LockupRate:    new(big.Int),
			},
			approval: &payments.OperatorApproval{
				IsApproved:      true,
				RateAllowance:   new(big.Int).SetUint64(^uint64(0)),
				LockupAllowance: new(big.Int).SetUint64(^uint64(0)),
				RateUsage:       new(big.Int),
				LockupUsage:     new(big.Int),
				MaxLockupPeriod: big.NewInt(0),
			},
		},
		Caller: noopContractCaller{},
	})
	if err != nil {
		t.Fatalf("costs.New: %v", err)
	}

	payer := common.HexToAddress("0x1001")
	svc, err := storage.New(storage.Options{CostCalculator: costSvc, PayerAddress: payer})
	if err != nil {
		t.Fatalf("storage.New: %v", err)
	}
	actual, err := svc.CalculateMultiContextCosts(
		context.Background(),
		[]uint64{chain.MaxUploadSize},
		[]storage.ContextCostRef{{
			CurrentDataSetLeafCount: big.NewInt(chain.TiB),
			Pricing:                 &costs.DataSetPricing{StorageTermsID: &common.Hash{1}},
		}},
		storage.MultiCostOptions{},
		common.Address{},
	)
	if err != nil {
		t.Fatalf("storage.CalculateMultiContextCosts: %v", err)
	}

	expected, err := costSvc.CalculateMultiContextCosts(
		context.Background(),
		payer,
		[]uint64{chain.MaxUploadSize},
		[]costs.MultiContextRef{{IsNewDataSet: true, WithCDN: false}},
		nil,
	)
	if err != nil {
		t.Fatalf("costSvc.CalculateMultiContextCosts: %v", err)
	}

	assertMultiContextCostsEqual(t, actual, expected)
}

func TestServiceCalculateMultiContextCosts_PreservesExplicitZeroBuffer(t *testing.T) {
	costSvc, err := costs.New(costs.Options{
		Chain: chain.Calibration,
		WarmStorage: fixedWarmStorageReader{priceList: &warmstorage.PriceList{
			Rates: warmstorage.PriceListRates{StoragePerTiBPerMonth: big.NewInt(288000)},
			Lockups: warmstorage.PriceListLockups{
				DefaultLockupPeriod: big.NewInt(costs.DefaultLockupPeriod),
			},
		}},
		Payments: fixedPaymentsReader{
			account: &payments.AccountState{
				Funds:         new(big.Int),
				LockupCurrent: new(big.Int),
				LockupRate:    big.NewInt(100),
			},
			approval: &payments.OperatorApproval{},
		},
		Caller: noopContractCaller{},
	})
	if err != nil {
		t.Fatalf("costs.New: %v", err)
	}

	zeroBuffer := int64(0)
	dataSetID := types.NewBigInt(1)
	payer := common.HexToAddress("0x1001")
	svc, err := storage.New(storage.Options{CostCalculator: costSvc, PayerAddress: payer})
	if err != nil {
		t.Fatalf("storage.New: %v", err)
	}
	actual, err := svc.CalculateMultiContextCosts(
		context.Background(),
		[]uint64{chain.MaxUploadSize},
		[]storage.ContextCostRef{activeStorageCostRef(dataSetID, new(big.Int))},
		storage.MultiCostOptions{BufferEpochs: &zeroBuffer},
		common.Address{},
	)
	if err != nil {
		t.Fatalf("storage.CalculateMultiContextCosts: %v", err)
	}

	expected, err := costSvc.CalculateMultiContextCosts(
		context.Background(),
		payer,
		[]uint64{chain.MaxUploadSize},
		[]costs.MultiContextRef{activeCostsRef(new(big.Int))},
		&costs.UploadCostOptions{BufferEpochs: &zeroBuffer},
	)
	if err != nil {
		t.Fatalf("costSvc.CalculateMultiContextCosts with zero buffer: %v", err)
	}
	withDefault, err := costSvc.CalculateMultiContextCosts(
		context.Background(),
		payer,
		[]uint64{chain.MaxUploadSize},
		[]costs.MultiContextRef{activeCostsRef(new(big.Int))},
		nil,
	)
	if err != nil {
		t.Fatalf("costSvc.CalculateMultiContextCosts with default buffer: %v", err)
	}

	assertMultiContextCostsEqual(t, actual, expected)
	if actual.DepositNeeded.Cmp(withDefault.DepositNeeded) >= 0 {
		t.Fatalf("explicit-zero deposit=%s want less than default %s", actual.DepositNeeded, withDefault.DepositNeeded)
	}
}

func assertMultiContextCostsEqual(t *testing.T, actual, expected *costs.MultiContextCosts) {
	t.Helper()
	if actual == nil || expected == nil {
		t.Fatalf("costs actual=%+v expected=%+v", actual, expected)
	}
	fields := []struct {
		name         string
		actual, want *big.Int
	}{
		{"RatePerEpoch", actual.RatePerEpoch, expected.RatePerEpoch},
		{"RatePerMonth", actual.RatePerMonth, expected.RatePerMonth},
		{"Fees.CreateDataSetFee", actual.Fees.CreateDataSetFee, expected.Fees.CreateDataSetFee},
		{"Fees.AddPiecesFee", actual.Fees.AddPiecesFee, expected.Fees.AddPiecesFee},
		{"Fees.Total", actual.Fees.Total, expected.Fees.Total},
		{"Lockup.RateDeltaPerEpoch", actual.Lockup.RateDeltaPerEpoch, expected.Lockup.RateDeltaPerEpoch},
		{"Lockup.StreamingLockup", actual.Lockup.StreamingLockup, expected.Lockup.StreamingLockup},
		{"Lockup.LifecycleLockup", actual.Lockup.LifecycleLockup, expected.Lockup.LifecycleLockup},
		{"Lockup.ReserveReplenishment", actual.Lockup.ReserveReplenishment, expected.Lockup.ReserveReplenishment},
		{"Lockup.CDNLockup", actual.Lockup.CDNLockup, expected.Lockup.CDNLockup},
		{"Lockup.CacheMissLockup", actual.Lockup.CacheMissLockup, expected.Lockup.CacheMissLockup},
		{"Lockup.Total", actual.Lockup.Total, expected.Lockup.Total},
		{"DepositNeeded", actual.DepositNeeded, expected.DepositNeeded},
		{"RequiredLockupPeriod", actual.RequiredLockupPeriod, expected.RequiredLockupPeriod},
		{"Account.AvailableFunds", actual.Account.AvailableFunds, expected.Account.AvailableFunds},
		{"Account.Debt", actual.Account.Debt, expected.Account.Debt},
		{"Account.RunwayInEpochs", actual.Account.RunwayInEpochs, expected.Account.RunwayInEpochs},
	}
	for _, field := range fields {
		if field.actual == nil || field.want == nil {
			if field.actual != field.want {
				t.Fatalf("%s=%v want %v", field.name, field.actual, field.want)
			}
			continue
		}
		if field.actual.Cmp(field.want) != 0 {
			t.Fatalf("%s=%s want %s", field.name, field.actual, field.want)
		}
	}
	if actual.NeedsFWSSMaxApproval != expected.NeedsFWSSMaxApproval || actual.Ready != expected.Ready {
		t.Fatalf("NeedsFWSSMaxApproval=%v Ready=%v want %v %v", actual.NeedsFWSSMaxApproval, actual.Ready, expected.NeedsFWSSMaxApproval, expected.Ready)
	}
}

type trackingCostCalculator struct {
	called bool
}

func (c *trackingCostCalculator) CalculateMultiContextCosts(
	context.Context,
	common.Address,
	[]uint64,
	[]costs.MultiContextRef,
	*costs.UploadCostOptions,
) (*costs.MultiContextCosts, error) {
	c.called = true
	return &costs.MultiContextCosts{}, nil
}

func TestServiceCalculateMultiContextCosts_RejectsUnsupportedExplicitTerms(t *testing.T) {
	calc := &trackingCostCalculator{}
	svc := newDataSetCostService(t, common.HexToAddress("0x1001"), calc, nil)
	for _, terms := range []*common.Hash{nil, {1}} {
		ref := activeStorageCostRef(types.NewBigInt(7), new(big.Int))
		ref.Pricing.StorageTermsID = terms
		got, err := svc.CalculateMultiContextCosts(t.Context(), []uint64{128}, []storage.ContextCostRef{ref}, storage.MultiCostOptions{}, common.Address{})
		if got != nil || calc.called || !errors.Is(err, storage.ErrUnsupportedStorageTerms) {
			t.Fatalf("terms %v: costs=%v err=%v calculator called=%v", terms, got, err, calc.called)
		}
	}
}

func TestServiceCalculateMultiContextCosts_RejectsTerminatedDataSetBeforeCostCalculation(t *testing.T) {
	calc := &trackingCostCalculator{}
	payer := common.HexToAddress("0x1001")
	svc, err := storage.New(storage.Options{CostCalculator: calc, PayerAddress: payer})
	if err != nil {
		t.Fatal(err)
	}
	dataSetID := types.NewBigInt(9)
	ref := activeStorageCostRef(dataSetID, new(big.Int))
	endEpoch := types.Epoch(1234)
	ref.PDPEndEpoch = &endEpoch

	got, err := svc.CalculateMultiContextCosts(
		context.Background(), []uint64{chain.MinUploadSize}, []storage.ContextCostRef{ref}, storage.MultiCostOptions{}, common.Address{},
	)
	if got != nil {
		t.Fatalf("CalculateMultiContextCosts returned costs: %+v", got)
	}
	var terminated *storage.DataSetPDPPaymentTerminatedError
	if !errors.As(err, &terminated) || !terminated.DataSetID.Equal(dataSetID) || terminated.PDPEndEpoch != endEpoch {
		t.Fatalf("CalculateMultiContextCosts error=%v want terminated data set %s at %d", err, dataSetID, endEpoch)
	}
	if calc.called {
		t.Fatal("cost calculator was called for a terminated data set")
	}
}

func TestServiceCalculateMultiContextCosts_PricesDataSetByID(t *testing.T) {
	costSvc, err := costs.New(costs.Options{
		Chain: chain.Calibration,
		WarmStorage: fixedWarmStorageReader{priceList: &warmstorage.PriceList{
			Rates: warmstorage.PriceListRates{StoragePerTiBPerMonth: new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)},
			Fees:  warmstorage.PriceListFees{AddPiecesBaseFee: big.NewInt(7), AddPiecesPerPieceFee: big.NewInt(3)},
			Lockups: warmstorage.PriceListLockups{
				LifecycleReserveTarget: big.NewInt(100),
				ReplenishThreshold:     big.NewInt(10),
				DefaultLockupPeriod:    big.NewInt(costs.DefaultLockupPeriod),
			},
		}},
		Payments: fixedPaymentsReader{
			account:  &payments.AccountState{Funds: new(big.Int), LockupCurrent: new(big.Int), LockupRate: big.NewInt(100)},
			approval: &payments.OperatorApproval{},
		},
		Caller: noopContractCaller{},
	})
	if err != nil {
		t.Fatalf("costs.New: %v", err)
	}

	payer := common.HexToAddress("0x1001")
	dataSetID := types.NewBigInt(7)
	secondID := types.NewBigInt(9)
	state := newDataSetStateReader(payer, 7, 9)
	state.leaves["7"] = big.NewInt(1 << 20)
	state.records["7"].LifecycleReserveBalance = big.NewInt(15)
	state.records["7"].PendingOneTimePayments = big.NewInt(4)
	state.rails["107"].PaymentRate = big.NewInt(30)
	state.rails["109"].PaymentRate = big.NewInt(50)
	state.rails["109"].LockupPeriod = big.NewInt(1000)
	svc := newDataSetCostService(t, payer, costSvc, state)

	sizes := []uint64{chain.MinUploadSize, 1 << 20}
	explicit := storage.ContextCostRef{
		DataSetID:                      &dataSetID,
		Pricing:                        costPricing(30),
		CurrentDataSetLeafCount:        big.NewInt(1 << 20),
		CurrentLifecycleReserveBalance: big.NewInt(15),
		PendingOneTimePayments:         big.NewInt(4),
		PDPEndEpoch:                    new(types.Epoch),
	}
	other := activeStorageCostRef(types.NewBigInt(8), big.NewInt(5))
	second := activeStorageCostRef(secondID, new(big.Int))
	second.Pricing.PaymentRate = big.NewInt(50)
	second.Pricing.LockupPeriod = big.NewInt(1000)
	want, err := svc.CalculateMultiContextCosts(
		t.Context(), sizes, []storage.ContextCostRef{explicit, other, {}, second}, storage.MultiCostOptions{}, common.Address{},
	)
	if err != nil {
		t.Fatalf("explicit state: %v", err)
	}
	if reads := state.reads(); len(reads) != 0 {
		t.Fatalf("explicit and new refs read data-set state: %v", reads)
	}

	refs := []storage.ContextCostRef{{DataSetID: &dataSetID}, other, {}, {DataSetID: &secondID}}
	got, err := svc.CalculateMultiContextCosts(context.Background(), sizes, refs, storage.MultiCostOptions{}, common.Address{})
	if err != nil {
		t.Fatalf("by ID: %v", err)
	}
	assertMultiContextCostsEqual(t, got, want)
	// Only data set 7 needs a top-up, largest when both pieces share one batch.
	const wantRefill = 100 + 4 + (7 + 2*3) - 15
	if got.Lockup.ReserveReplenishment.Cmp(big.NewInt(wantRefill)) != 0 {
		t.Fatalf("ReserveReplenishment=%s want %d from the data set's on-chain reserve state", got.Lockup.ReserveReplenishment, wantRefill)
	}
	wantReads := []string{"block", "leaf count 7@123", "leaf count 9@123", "rail 107@123", "rail 109@123", "record 7@123", "record 9@123"}
	if reads := state.reads(); !slices.Equal(reads, wantReads) {
		t.Fatalf("data-set reads=%v want %v", reads, wantReads)
	}
	if refs[0].CurrentDataSetLeafCount != nil || refs[0].CurrentLifecycleReserveBalance != nil ||
		refs[0].PendingOneTimePayments != nil || refs[0].PDPEndEpoch != nil || refs[0].Pricing != nil {
		t.Fatalf("caller ref was modified: %+v", refs[0])
	}
}

func TestServiceCalculateMultiContextCosts_RejectsUnusableDataSetID(t *testing.T) {
	payer := common.HexToAddress("0x1001")
	dataSetID := types.NewBigInt(7)
	stateWith := func(edit func(*warmstorage.DataSetInfo)) *dataSetStateReader {
		state := newDataSetStateReader(payer, 7)
		edit(state.records["7"])
		return state
	}
	const endEpoch = types.Epoch(1234)
	for _, tc := range []struct {
		name      string
		dataSetID types.BigInt
		// state is nil when the service has no data-set readers.
		state     *dataSetStateReader
		wantErr   error
		wantEnded bool
		wantReads bool
	}{
		{name: "zero ID", state: newDataSetStateReader(payer, 7), wantErr: storage.ErrInvalidArgument},
		{name: "readers not configured", dataSetID: dataSetID, wantErr: storage.ErrUninitialized},
		{name: "unknown data set", dataSetID: dataSetID, state: &dataSetStateReader{}, wantErr: storage.ErrDataSetUnavailable, wantReads: true},
		{
			name:      "ended data set",
			dataSetID: dataSetID,
			state:     stateWith(func(record *warmstorage.DataSetInfo) { record.PDPEndEpoch = endEpoch }),
			wantEnded: true,
			wantReads: true,
		},
		{
			name:      "data set of another payer",
			dataSetID: dataSetID,
			state:     stateWith(func(record *warmstorage.DataSetInfo) { record.Payer = common.HexToAddress("0x2002") }),
			wantErr:   storage.ErrInvalidArgument,
			wantReads: true,
		},
		{
			name:      "non-default terms",
			dataSetID: dataSetID,
			state:     stateWith(func(record *warmstorage.DataSetInfo) { record.StorageTermsID = &common.Hash{1} }),
			wantErr:   storage.ErrUnsupportedStorageTerms,
			wantReads: true,
		},
		{
			name:      "unknown terms",
			dataSetID: dataSetID,
			state:     stateWith(func(record *warmstorage.DataSetInfo) { record.StorageTermsID = nil }),
			wantErr:   storage.ErrUnsupportedStorageTerms,
			wantReads: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calc := &trackingCostCalculator{}
			svc := newDataSetCostService(t, payer, calc, tc.state)

			got, err := svc.CalculateMultiContextCosts(
				context.Background(), []uint64{chain.MinUploadSize}, []storage.ContextCostRef{{DataSetID: &tc.dataSetID}},
				storage.MultiCostOptions{}, common.Address{},
			)
			if got != nil || calc.called {
				t.Fatalf("costs=%+v calculator called=%v, want neither", got, calc.called)
			}
			if tc.wantEnded {
				ended, ok := errors.AsType[*storage.DataSetPDPPaymentTerminatedError](err)
				if !ok || !ended.DataSetID.Equal(tc.dataSetID) || ended.PDPEndEpoch != endEpoch {
					t.Fatalf("error=%v want data set %s ended at %d", err, tc.dataSetID, endEpoch)
				}
			} else if !errors.Is(err, tc.wantErr) {
				t.Fatalf("error=%v want %v", err, tc.wantErr)
			}
			if tc.state != nil && (len(tc.state.reads()) > 0) != tc.wantReads {
				t.Fatalf("data-set reads=%v want reads=%v", tc.state.reads(), tc.wantReads)
			}
		})
	}
}

func TestServiceCalculateMultiContextCosts_ChecksDataSetOwnerAgainstGivenPayer(t *testing.T) {
	owner := common.HexToAddress("0x2002")
	dataSetID := types.NewBigInt(7)
	state := newDataSetStateReader(owner, 7)
	calc := &trackingCostCalculator{}
	svc := newDataSetCostService(t, common.HexToAddress("0x1001"), calc, state)
	// A new target comes first, so the by-ID ref is not at index 0.
	refs := []storage.ContextCostRef{{}, {DataSetID: &dataSetID}}
	sizes := []uint64{chain.MinUploadSize}

	_, err := svc.CalculateMultiContextCosts(context.Background(), sizes, refs, storage.MultiCostOptions{}, owner)
	if err != nil || !calc.called {
		t.Fatalf("owner as payer: error=%v calculator called=%v, want priced", err, calc.called)
	}
	calc.called = false
	_, err = svc.CalculateMultiContextCosts(context.Background(), sizes, refs, storage.MultiCostOptions{}, common.Address{})
	if !errors.Is(err, storage.ErrInvalidArgument) || calc.called {
		t.Fatalf("default payer: error=%v calculator called=%v, want ErrInvalidArgument before pricing", err, calc.called)
	}
}

func TestServiceCalculateMultiContextCosts_RejectsInconsistentTarget(t *testing.T) {
	payer := common.HexToAddress("0x1001")
	id := types.NewBigInt(7)
	for _, tc := range []struct {
		name string
		edit func(*warmstorage.DataSetInfo, *payments.RailView)
	}{
		{"wrong provider", func(d *warmstorage.DataSetInfo, _ *payments.RailView) { d.ProviderID = types.NewBigInt(8) }},
		{"missing pending fees", func(d *warmstorage.DataSetInfo, _ *payments.RailView) { d.PendingOneTimePayments = nil }},
		{"missing PDP rail", func(d *warmstorage.DataSetInfo, _ *payments.RailView) { d.PDPRailID = types.BigInt{} }},
		{"wrong payer", func(_ *warmstorage.DataSetInfo, r *payments.RailView) { r.From = common.HexToAddress("0x2002") }},
		{"wrong operator", func(_ *warmstorage.DataSetInfo, r *payments.RailView) { r.Operator = common.HexToAddress("0x2002") }},
		{"wrong token", func(_ *warmstorage.DataSetInfo, r *payments.RailView) { r.Token = common.HexToAddress("0x2002") }},
		{"terminated rail", func(_ *warmstorage.DataSetInfo, r *payments.RailView) { r.EndEpoch = big.NewInt(1) }},
		{"missing end epoch", func(_ *warmstorage.DataSetInfo, r *payments.RailView) { r.EndEpoch = nil }},
		{"missing payment rate", func(_ *warmstorage.DataSetInfo, r *payments.RailView) { r.PaymentRate = nil }},
		{"negative payment rate", func(_ *warmstorage.DataSetInfo, r *payments.RailView) { r.PaymentRate = big.NewInt(-1) }},
		{"missing period", func(_ *warmstorage.DataSetInfo, r *payments.RailView) { r.LockupPeriod = nil }},
		{"negative period", func(_ *warmstorage.DataSetInfo, r *payments.RailView) { r.LockupPeriod = big.NewInt(-1) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := newDataSetStateReader(payer, 7)
			tc.edit(state.records["7"], state.rails["107"])
			calc := &trackingCostCalculator{}
			svc := newDataSetCostService(t, payer, calc, state)
			ref := storage.ContextCostRef{DataSetID: &id, Provider: storage.Provider{ID: types.NewBigInt(1)}}
			got, err := svc.CalculateMultiContextCosts(t.Context(), []uint64{128}, []storage.ContextCostRef{ref}, storage.MultiCostOptions{}, payer)
			if err == nil || got != nil || calc.called {
				t.Fatalf("costs=%v err=%v calculator called=%v, want rejection before pricing", got, err, calc.called)
			}
		})
	}
}

func newDataSetCostService(t *testing.T, payer common.Address, calc storage.MultiCostCalculator, state *dataSetStateReader) *storage.Service {
	t.Helper()
	svc, err := storage.New(storage.Options{
		CostCalculator:    calc,
		PayerAddress:      payer,
		DataSetCostReader: state,
		RecordKeeper:      chain.Calibration.Addresses().FWSS,
		PaymentToken:      chain.Calibration.Addresses().USDFC,
	})
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

type dataSetStateReader struct {
	mu      sync.Mutex
	leaves  map[string]*big.Int
	records map[string]*warmstorage.DataSetInfo
	rails   map[string]*payments.RailView
	log     []string
}

func newDataSetStateReader(payer common.Address, ids ...uint64) *dataSetStateReader {
	r := &dataSetStateReader{
		leaves:  make(map[string]*big.Int),
		records: make(map[string]*warmstorage.DataSetInfo),
		rails:   make(map[string]*payments.RailView),
	}
	for i, n := range ids {
		id, railID := types.NewBigInt(n), types.NewBigInt(n+100)
		r.leaves[id.String()] = new(big.Int)
		r.records[id.String()] = &warmstorage.DataSetInfo{
			DataSetID:               id,
			StorageTermsID:          new(common.Hash),
			Payer:                   payer,
			ProviderID:              types.NewBigInt(uint64(i + 1)),
			PDPRailID:               railID,
			LifecycleReserveBalance: big.NewInt(1_000_000),
			PendingOneTimePayments:  new(big.Int),
		}
		r.rails[railID.String()] = &payments.RailView{
			From:         payer,
			Operator:     chain.Calibration.Addresses().FWSS,
			Token:        chain.Calibration.Addresses().USDFC,
			EndEpoch:     new(big.Int),
			PaymentRate:  new(big.Int),
			LockupPeriod: big.NewInt(costs.DefaultLockupPeriod),
		}
	}
	return r
}

func (r *dataSetStateReader) BlockNumber(context.Context) (uint64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.log = append(r.log, "block")
	return 123, nil
}

func (r *dataSetStateReader) GetDataSetLeafCountAt(_ context.Context, id types.BigInt, block uint64) (*big.Int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.log = append(r.log, fmt.Sprintf("leaf count %s@%d", id, block))
	leaves, ok := r.leaves[id.String()]
	if !ok {
		return nil, storage.ErrDataSetUnavailable
	}
	return leaves, nil
}

func (r *dataSetStateReader) GetDataSetAt(_ context.Context, id types.BigInt, block uint64) (*warmstorage.DataSetInfo, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.log = append(r.log, fmt.Sprintf("record %s@%d", id, block))
	record, ok := r.records[id.String()]
	if !ok {
		return nil, warmstorage.ErrNotFound
	}
	return record, nil
}

func (r *dataSetStateReader) GetRailAt(_ context.Context, id types.BigInt, block uint64) (*payments.RailView, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.log = append(r.log, fmt.Sprintf("rail %s@%d", id, block))
	rail, ok := r.rails[id.String()]
	if !ok {
		return nil, fmt.Errorf("unexpected rail ID %s", id)
	}
	return rail, nil
}

// reads returns the reads served so far in a stable order.
func (r *dataSetStateReader) reads() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Sorted(slices.Values(r.log))
}

type noopContractCaller struct{}

func (noopContractCaller) BlockNumber(context.Context) (uint64, error) {
	return 0, nil
}

type fixedWarmStorageReader struct {
	priceList *warmstorage.PriceList
}

func (r fixedWarmStorageReader) GetPriceList(context.Context) (*warmstorage.PriceList, error) {
	return r.priceList, nil
}

type fixedPaymentsReader struct {
	account  *payments.AccountState
	approval *payments.OperatorApproval
}

func (r fixedPaymentsReader) AccountInfo(context.Context, common.Address, common.Address) (*payments.AccountState, error) {
	return r.account, nil
}

func (r fixedPaymentsReader) ServiceApproval(context.Context, common.Address, common.Address, common.Address) (*payments.OperatorApproval, error) {
	return r.approval, nil
}

func TestExplicitCostRequiresPendingFees(t *testing.T) {
	calc := &trackingCostCalculator{}
	svc := newDataSetCostService(t, common.HexToAddress("0x1001"), calc, nil)
	ref := activeStorageCostRef(types.NewBigInt(7), new(big.Int))
	ref.PendingOneTimePayments = nil
	got, err := svc.CalculateMultiContextCosts(t.Context(), []uint64{128}, []storage.ContextCostRef{ref}, storage.MultiCostOptions{}, common.Address{})
	if got != nil || calc.called || !errors.Is(err, storage.ErrInvalidArgument) {
		t.Fatalf("costs=%v err=%v calculator called=%v, want rejection for missing pending fees", got, err, calc.called)
	}
}
