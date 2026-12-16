package costs

import (
	"slices"
	"testing"

	"github.com/strahe/synapse-go/chain"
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
