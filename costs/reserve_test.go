package costs

import (
	"slices"
	"testing"

	"github.com/strahe/synapse-go/chain"
	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

func TestCalculateLifecycleReserveFunding_MaximumAcrossBatches(t *testing.T) {
	const target, threshold, createFee int64 = 10, 2, 4
	for _, tt := range []struct {
		name          string
		base, per     int64
		reserve, owed int64
		newDataSet    bool
	}{
		{"below threshold", 2, 1, 5, 1, false},
		{"at threshold", 2, 1, 6, 1, false},
		{"above threshold", 2, 1, 7, 1, false},
		{"creation fee", 2, 1, target, 0, true},
		{"no base fee", 0, 3, target, 0, false},
		{"no fees", 0, 0, target, 0, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			prices := &warmstorage.PriceList{
				Fees: warmstorage.PriceListFees{
					CreateDataSetFee:     bi(createFee),
					AddPiecesBaseFee:     bi(tt.base),
					AddPiecesPerPieceFee: bi(tt.per),
				},
				Lockups: warmstorage.PriceListLockups{
					LifecycleReserveTarget: bi(target),
					ReplenishThreshold:     bi(threshold),
				},
			}
			var maxRefill func(int, int64, int64) int64
			maxRefill = func(remaining int, balance, pending int64) int64 {
				var best int64
				for batch := 1; batch <= remaining; batch++ {
					after := balance - pending - tt.base - int64(batch)*tt.per
					var refill int64
					if after < threshold {
						refill = target - after
						after = target
					}
					best = max(best, refill+maxRefill(remaining-batch, after, 0))
				}
				return best
			}

			pending := tt.owed
			if tt.newDataSet {
				pending += createFee
			}
			for n := 1; n <= 8; n++ {
				got, err := CalculateLifecycleReserveFunding(LifecycleReserveCalculation{
					PriceList:                      prices,
					PieceSizes:                     slices.Repeat([]uint64{chain.MinUploadSize}, n),
					IsNewDataSet:                   tt.newDataSet,
					CurrentLifecycleReserveBalance: bi(tt.reserve),
					PendingOneTimePayments:         bi(tt.owed),
				})
				if err != nil {
					t.Fatal(err)
				}
				if want := maxRefill(n, tt.reserve, pending); got.ReserveReplenishment.Cmp(bi(want)) != 0 {
					t.Fatalf("%d pieces: ReserveReplenishment=%s, want %d", n, got.ReserveReplenishment, want)
				}
			}
		})
	}
}

func TestAdditionalLockupCoversEveryBatchPeak(t *testing.T) {
	prices := leafAccountingPriceList()
	for _, tc := range []struct {
		currentRate, period, balance int64
	}{
		{0, 5, 60},    // Only some partitions need a refill.
		{1400, 5, 18}, // The period increases before the rate decreases.
		{130, 20, 45}, // A refill shortens the existing period.
		{130, 5, 100}, // No refill.
	} {
		for n := 1; n <= 8; n++ {
			input := AdditionalLockupCalculation{
				PriceList: prices, PieceSizes: slices.Repeat([]uint64{chain.MinUploadSize}, n),
				CurrentDataSetLeafCount: bi(0), CurrentLifecycleReserveBalance: bi(tc.balance),
				PendingOneTimePayments: bi(0),
				PDPEndEpoch:            new(types.Epoch), Pricing: railPricing(tc.currentRate, tc.period),
			}
			got, err := CalculateAdditionalLockupRequired(input)
			if err != nil {
				t.Fatal(err)
			}
			// Each bit places a batch boundary after one piece. Track both
			// locked funds and fees already spent at each contract operation.
			for mask := 0; mask < 1<<(n-1); mask++ {
				rate, period, reserve := tc.currentRate, tc.period, tc.balance
				start, spent := 0, int64(0)
				available := rate*period + reserve + got.Total.Int64()
				for end := 1; end <= n; end++ {
					if end < n && mask&(1<<(end-1)) == 0 {
						continue
					}
					fees := 7 + 2*int64(end-start)
					if reserve-fees < 10 {
						reserve = 100 + fees
						period = 10
					}
					before := spent + reserve + rate*period
					spent += fees
					reserve -= fees
					rate = 3 + 127*int64(end)
					after := spent + reserve + rate*period
					if max(before, after) > available {
						t.Fatalf("%+v n=%d mask=%b end=%d: need %d, funded %d", tc, n, mask, end, max(before, after), available)
					}
					start = end
				}
			}
		}
	}
}
