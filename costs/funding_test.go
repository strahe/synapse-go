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
		{"two copies with default buffer", 256 << 20, 1, 2, nil, 1_241_890_760_770_313_440},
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
	opts.Pricing = railPricing(1_389_992_711_502, 86_400)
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

func TestCalculateMultiContextCosts_ReadyAfterBuffer(t *testing.T) {
	const lockup = 3 * 620_610_351_630_627_200
	const rate = 3 * 1_395_953_143_873
	const buffer = 240 * rate
	refs := slices.Repeat([]MultiContextRef{{IsNewDataSet: true}}, 3)
	for _, surplus := range []int64{5 * rate, buffer - 1, buffer, buffer + 1} {
		svc := buildSvc(t, &mockWS{priceList: fwssPriceList()}, &mockPay{
			account:  &payments.AccountState{Funds: bi(lockup + surplus)},
			approval: maxApproval(),
		})
		got, err := svc.CalculateMultiContextCosts(t.Context(), common.Address{}, []uint64{256 << 20}, refs, nil)
		if err != nil {
			t.Fatal(err)
		}
		want := max(buffer-surplus, 0)
		if got.DepositNeeded.Cmp(bi(want)) != 0 || got.Ready != (want == 0) {
			t.Errorf("surplus %d: deposit=%s ready=%t, want %d and %t", surplus, got.DepositNeeded, got.Ready, want, want == 0)
		}
	}
}

func TestAppendRailFunding(t *testing.T) {
	for _, tc := range []struct {
		name                           string
		leaves, reserve, pending       int64
		currentRate, period, finalRate int64
		streaming, replenishment       int64
	}{
		{
			"mainnet 1405", 15, 72_600_000_000_000_000, 0,
			277_777_790_303, 86_400, 1_388_916_496_974,
			96_002_384_256_374_400, 0,
		},
		{
			"mainnet 2015", 0, 132e15, 35e15,
			1_388_889_008_365, 86_400, 1_388_916_484_447,
			2_373_933_484_800, 0,
		},
		{
			"period reset before rate decrease", 0, 30e15, 0,
			2e12, 43_200, 1_388_916_484_447,
			86_400_000_000_000_000, 481e15,
		},
		{
			"no reset without replenishment", 0, 36e15, 0,
			1_388_916_484_447, 43_200, 1_388_916_484_447,
			0, 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := existingUploadCostOptions(bi(tc.leaves))
			opts.Pricing = railPricing(tc.currentRate, tc.period)
			opts.CurrentLifecycleReserveBalance = bi(tc.reserve)
			opts.PendingOneTimePayments = bi(tc.pending)
			opts.BufferEpochs = new(int64)
			svc := buildSvc(t, &mockWS{priceList: fwssPriceList()}, &mockPay{
				account: &payments.AccountState{LockupRate: bi(tc.currentRate)}, approval: maxApproval(),
			})
			got, err := svc.GetUploadCosts(t.Context(), common.Address{}, []uint64{1 << 20}, opts)
			if err != nil {
				t.Fatal(err)
			}
			assertBigIntEquals(t, "post-upload rate", got.Rate.RatePerEpoch, bi(tc.finalRate))
			assertBigIntEquals(t, "rate increase", got.Lockup.RateDeltaPerEpoch, bi(max(0, tc.finalRate-tc.currentRate)))
			assertBigIntEquals(t, "streaming lockup", got.Lockup.StreamingLockup, bi(tc.streaming))
			assertBigIntEquals(t, "replenishment", got.Lockup.ReserveReplenishment, bi(tc.replenishment))
			assertBigIntEquals(t, "deposit", got.DepositNeeded, bi(tc.streaming+tc.replenishment))
			assertBigIntEquals(t, "original rate", opts.Pricing.PaymentRate, bi(tc.currentRate))
			assertBigIntEquals(t, "original period", opts.Pricing.LockupPeriod, bi(tc.period))
		})
	}
}

func TestMultiContextFundingDoesNotOffsetRateDecreases(t *testing.T) {
	svc := buildSvc(t, &mockWS{priceList: leafAccountingPriceList()}, &mockPay{
		account: &payments.AccountState{LockupRate: bi(400)}, approval: maxApproval(),
	})
	first, second := existingMultiContextRef(bi(0)), existingMultiContextRef(bi(0))
	first.Pricing = railPricing(300, 10)
	second.Pricing = railPricing(100, 15)
	got, err := svc.CalculateMultiContextCosts(t.Context(), common.Address{}, []uint64{127}, []MultiContextRef{first, second}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Both target rates are 130. The second rail can increase first.
	assertBigIntEquals(t, "post-upload rate", got.RatePerEpoch, bi(260))
	assertBigIntEquals(t, "increase", got.Lockup.RateDeltaPerEpoch, bi(30))
	assertBigIntEquals(t, "streaming lockup", got.Lockup.StreamingLockup, bi(30*15))
	assertBigIntEquals(t, "deposit", got.DepositNeeded, bi(30*15+DefaultMultiContextBufferEpochs*430))
}
