package costs

import (
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/strahe/synapse-go/payments"
	"github.com/strahe/synapse-go/warmstorage"
)

func fwssPriceList() *warmstorage.PriceList {
	return &warmstorage.PriceList{
		Rates: warmstorage.PriceListRates{
			StoragePerTiBPerMonth: bi(2_500_000_000_000_000_000),
			DatasetFeePerMonth:    bi(120_000_000_000_000_000),
		},
		Fees: warmstorage.PriceListFees{
			CreateDataSetFee:     bi(25e15),
			AddPiecesBaseFee:     bi(8e15),
			AddPiecesPerPieceFee: bi(3e15),
		},
		Lockups: warmstorage.PriceListLockups{
			LifecycleReserveTarget: bi(500e15),
			ReplenishThreshold:     bi(25e15),
			DefaultLockupPeriod:    bi(86_400),
		},
	}
}

func TestCalculateMultiContextCosts_NewDataSetFunding(t *testing.T) {
	svc := buildSvc(t, &mockWS{priceList: fwssPriceList()}, &mockPay{
		account: &payments.AccountState{}, approval: maxApproval(),
	})
	for _, tt := range []struct {
		name           string
		size           uint64
		pieces, copies int
		buffer         *int64
		wantDeposit    int64
	}{
		{"127 bytes", 127, 1, 1, nil, 620_000_000_288_758_400},
		{"1 MiB", 1 << 20, 1, 1, new(int64(120)), 620_002_384_256_220_800},
		{"two copies without buffer", 256 << 20, 1, 2, new(int64(0)), 1_241_220_703_261_254_400},
		{"two copies with default buffer", 256 << 20, 1, 2, nil, 1_241_234_662_792_693_130},
		{"two copies with custom buffer", 256 << 20, 1, 2, new(int64(120)), 1_241_555_732_015_783_920},
		{"one target with two commits", 2 << 20, 2, 1, nil, 620_016_481_878_123_325},
		{"partial batch", 1 << 20, 42, 1, new(int64(0)), 1_099_100_138_786_281_600},
	} {
		t.Run(tt.name, func(t *testing.T) {
			refs := slices.Repeat([]MultiContextRef{{IsNewDataSet: true}}, tt.copies)
			sizes := slices.Repeat([]uint64{tt.size}, tt.pieces)
			got, err := svc.CalculateMultiContextCosts(t.Context(), common.Address{}, sizes, refs,
				&UploadCostOptions{BufferEpochs: tt.buffer})
			if err != nil {
				t.Fatal(err)
			}
			assertBigIntEquals(t, "deposit", got.DepositNeeded, bi(tt.wantDeposit))
		})
	}
}

func TestGetUploadCosts_BatchedAppend(t *testing.T) {
	svc := buildSvc(t, &mockWS{priceList: fwssPriceList()}, &mockPay{
		account: &payments.AccountState{LockupRate: bi(1_389_992_711_502)}, approval: maxApproval(),
	})
	opts := existingUploadCostOptions(bi(40 * 33_027))
	opts.CurrentLifecycleReserveBalance = bi(35e15)
	opts.BufferEpochs = new(int64(0))
	got, err := svc.GetUploadCosts(t.Context(), common.Address{}, []uint64{1 << 20, 1 << 20}, opts)
	if err != nil {
		t.Fatal(err)
	}
	assertBigIntEquals(t, "rate", got.Rate.RatePerEpoch, bi(1_390_047_902_619))
	assertBigIntEquals(t, "streaming lockup", got.Lockup.StreamingLockup, bi(4_768_512_508_800))
	assertBigIntEquals(t, "fees", got.Fees.Total, bi(22e15))
	assertBigIntEquals(t, "replenishment", got.Lockup.ReserveReplenishment, bi(479e15))
	assertBigIntEquals(t, "deposit", got.DepositNeeded, bi(479_004_768_512_508_800))
}

func TestGetUploadCosts_ReadyAfterBuffer(t *testing.T) {
	const lockup = 620_610_351_630_627_200
	const rate = 1_395_953_143_873
	const buffer = 5 * (rate + rate)
	for _, surplus := range []int64{-1, 0, 1, buffer - 1, buffer, buffer + 1} {
		svc := buildSvc(t, &mockWS{priceList: fwssPriceList()}, &mockPay{
			account:  &payments.AccountState{Funds: bi(lockup + surplus), LockupRate: bi(rate)},
			approval: maxApproval(),
		})
		got, err := svc.GetUploadCosts(t.Context(), common.Address{}, []uint64{256 << 20}, &UploadCostOptions{IsNewDataSet: true})
		if err != nil {
			t.Fatal(err)
		}
		want := max(buffer-surplus, 0)
		if got.DepositNeeded.Cmp(bi(want)) != 0 || got.Ready != (want == 0) {
			t.Errorf("surplus %d: deposit=%s ready=%t, want %d and %t", surplus, got.DepositNeeded, got.Ready, want, want == 0)
		}
	}
}
