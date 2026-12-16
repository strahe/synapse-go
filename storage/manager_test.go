package storage

import (
	"context"
	"errors"
	"math/big"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/strahe/synapse-go/chain"
	"github.com/strahe/synapse-go/costs"
	"github.com/strahe/synapse-go/spregistry"
	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

type managerDataSetFinder struct {
	payer       common.Address
	onlyManaged bool
	result      []*DataSetDetails
	err         error
}

func (f *managerDataSetFinder) FindDataSets(_ context.Context, payer common.Address, onlyManaged bool) ([]*DataSetDetails, error) {
	f.payer = payer
	f.onlyManaged = onlyManaged
	return f.result, f.err
}

type managerStorageInfoReader struct {
	client common.Address
	result *StorageInfo
	err    error
}

func (r *managerStorageInfoReader) GetStorageInfo(_ context.Context, client common.Address) (*StorageInfo, error) {
	r.client = client
	return r.result, r.err
}

type managerCostCalculator struct {
	payer      common.Address
	pieceSizes []uint64
	refs       []costs.MultiContextRef
	opts       costs.UploadCostOptions
	result     *costs.MultiContextCosts
	err        error
}

func (c *managerCostCalculator) CalculateMultiContextCosts(
	_ context.Context,
	payer common.Address,
	pieceSizes []uint64,
	refs []costs.MultiContextRef,
	opts *costs.UploadCostOptions,
) (*costs.MultiContextCosts, error) {
	c.payer = payer
	c.pieceSizes = slices.Clone(pieceSizes)
	c.refs = refs
	c.opts = *opts
	return c.result, c.err
}

func TestServiceManagerFacades_ForwardConfiguredInputs(t *testing.T) {
	defaultPayer := common.HexToAddress("0x1001")
	override := common.HexToAddress("0x2002")
	wantSets := []*DataSetDetails{{DataSetInfo: warmstorage.DataSetInfo{DataSetID: types.NewBigInt(7)}}}
	wantInfo := &StorageInfo{}
	wantCosts := &costs.MultiContextCosts{RatePerEpoch: big.NewInt(3)}
	finder := &managerDataSetFinder{result: wantSets}
	info := &managerStorageInfoReader{result: wantInfo}
	calculator := &managerCostCalculator{result: wantCosts}
	svc, err := New(Options{
		PayerAddress:      defaultPayer,
		DataSetFinder:     finder,
		StorageInfoReader: info,
		CostCalculator:    calculator,
	})
	if err != nil {
		t.Fatal(err)
	}

	sets, err := svc.FindDataSets(context.Background(), &FindDataSetsOptions{Payer: override, OnlyManaged: true})
	if err != nil || len(sets) != 1 || sets[0] != wantSets[0] {
		t.Fatalf("FindDataSets = %+v, %v", sets, err)
	}
	if finder.payer != override || !finder.onlyManaged {
		t.Fatalf("FindDataSets forwarded payer=%s onlyManaged=%v", finder.payer, finder.onlyManaged)
	}

	gotInfo, err := svc.GetStorageInfo(context.Background(), &GetStorageInfoOptions{Client: override})
	if err != nil || gotInfo != wantInfo || info.client != override {
		t.Fatalf("GetStorageInfo = %+v, %v; client=%s", gotInfo, err, info.client)
	}

	dataSetID := types.NewBigInt(7)
	otherDataSetID := types.NewBigInt(8)
	activeRef := func(id *types.BigInt, leaves int64, withCDN bool) ContextCostRef {
		return ContextCostRef{
			DataSetID:                      id,
			Pricing:                        &costs.DataSetPricing{StorageTermsID: new(common.Hash), PaymentRate: big.NewInt(17), LockupPeriod: big.NewInt(31)},
			CurrentDataSetLeafCount:        big.NewInt(leaves),
			CurrentLifecycleReserveBalance: big.NewInt(500),
			PendingOneTimePayments:         big.NewInt(7),
			PDPEndEpoch:                    new(types.Epoch),
			WithCDN:                        withCDN,
		}
	}
	refs := []ContextCostRef{
		{Provider: testProvider(), CurrentDataSetLeafCount: big.NewInt(9999), Pricing: &costs.DataSetPricing{}},
		activeRef(&dataSetID, 2048, false),
		activeRef(&otherDataSetID, 8192, true),
	}
	opts := MultiCostOptions{EnableCDN: true, ExtraRunwayEpochs: 7, BufferEpochs: new(int64(0))}
	gotCosts, err := svc.CalculateMultiContextCosts(context.Background(), []uint64{128, 190}, refs, opts, common.Address{})
	if err != nil || gotCosts == nil || gotCosts.RatePerEpoch.Cmp(wantCosts.RatePerEpoch) != 0 {
		t.Fatalf("CalculateMultiContextCosts = %+v, %v", gotCosts, err)
	}
	if calculator.payer != defaultPayer || !slices.Equal(calculator.pieceSizes, []uint64{128, 190}) || len(calculator.refs) != len(refs) {
		t.Fatalf("CalculateMultiContextCosts forwarded payer=%s pieceSizes=%v refs=%d opts=%+v", calculator.payer, calculator.pieceSizes, len(calculator.refs), calculator.opts)
	}
	if calculator.opts.BufferEpochs == nil || *calculator.opts.BufferEpochs != 0 {
		t.Fatalf("CalculateMultiContextCosts BufferEpochs=%v want explicit zero", calculator.opts.BufferEpochs)
	}
	if calculator.opts.ExtraRunwayEpochs != 7 {
		t.Fatalf("CalculateMultiContextCosts forwarded opts=%+v", calculator.opts)
	}
	if !calculator.refs[0].IsNewDataSet || calculator.refs[0].CurrentDataSetLeafCount != nil || calculator.refs[0].Pricing != nil {
		t.Fatalf("new ref=%+v want new dataset without existing state", calculator.refs[0])
	}
	for i := 1; i < len(refs); i++ {
		pricing := calculator.refs[i].Pricing
		if pricing == nil || pricing.StorageTermsID == nil || *pricing.StorageTermsID != (common.Hash{}) ||
			pricing.PaymentRate == nil || pricing.PaymentRate.Int64() != 17 ||
			pricing.LockupPeriod == nil || pricing.LockupPeriod.Int64() != 31 {
			t.Fatalf("ref[%d] pricing=%+v want default terms and current rail state", i, pricing)
		}
		if calculator.refs[i].IsNewDataSet || calculator.refs[i].CurrentDataSetLeafCount.Cmp(refs[i].CurrentDataSetLeafCount) != 0 ||
			calculator.refs[i].CurrentLifecycleReserveBalance.Cmp(refs[i].CurrentLifecycleReserveBalance) != 0 ||
			calculator.refs[i].PendingOneTimePayments.Cmp(refs[i].PendingOneTimePayments) != 0 ||
			calculator.refs[i].PDPEndEpoch == nil || *calculator.refs[i].PDPEndEpoch != 0 {
			t.Fatalf("ref[%d]=%+v want complete existing data set state", i, calculator.refs[i])
		}
	}
	calculator.refs[1].CurrentDataSetLeafCount.SetInt64(999)
	calculator.refs[1].CurrentLifecycleReserveBalance.SetInt64(999)
	calculator.refs[1].PendingOneTimePayments.SetInt64(999)
	*calculator.refs[1].PDPEndEpoch = 999
	calculator.refs[1].Pricing.PaymentRate.SetInt64(999)
	calculator.refs[1].Pricing.LockupPeriod.SetInt64(999)
	*calculator.refs[1].Pricing.StorageTermsID = common.Hash{1}
	if refs[1].CurrentDataSetLeafCount.Int64() != 2048 || refs[1].CurrentLifecycleReserveBalance.Int64() != 500 ||
		refs[1].Pricing.PaymentRate.Int64() != 17 || refs[1].Pricing.LockupPeriod.Int64() != 31 || *refs[1].Pricing.StorageTermsID != (common.Hash{}) ||
		refs[1].PendingOneTimePayments.Int64() != 7 || *refs[1].PDPEndEpoch != 0 {
		t.Fatal("forwarded data set state aliases caller input")
	}
	for i, ref := range calculator.refs {
		if !ref.WithCDN {
			t.Fatalf("ref[%d] CDN not enabled by global option", i)
		}
	}

	opts.EnableCDN = false
	if _, err := svc.CalculateMultiContextCosts(context.Background(), []uint64{128, 190}, refs, opts, override); err != nil {
		t.Fatal(err)
	}
	if calculator.payer != override {
		t.Fatalf("payer=%s want explicit payer %s", calculator.payer, override)
	}
	for i, ref := range calculator.refs {
		if ref.WithCDN != refs[i].WithCDN {
			t.Fatalf("ref[%d].WithCDN=%v want %v", i, ref.WithCDN, refs[i].WithCDN)
		}
	}

	calculator.err = context.Canceled
	if _, err := svc.CalculateMultiContextCosts(context.Background(), []uint64{128, 190}, refs, opts, override); !errors.Is(err, context.Canceled) || errors.Unwrap(err) != nil {
		t.Fatalf("CalculateMultiContextCosts error=%v want unwrapped cancellation", err)
	}
	calculator.err = nil
	calculator.result = nil
	if result, err := svc.CalculateMultiContextCosts(context.Background(), []uint64{128, 190}, refs, opts, override); result != nil || err != nil {
		t.Fatalf("CalculateMultiContextCosts=%+v, %v want nil calculator result unchanged", result, err)
	}
}

func TestCalculateMultiContextCosts_RejectsInvalidPlansBeforeCalculator(t *testing.T) {
	dataSetID := types.NewBigInt(10)
	for _, tc := range []struct {
		name  string
		sizes []uint64
		refs  []ContextCostRef
		opts  MultiCostOptions
	}{
		{"nil sizes", nil, []ContextCostRef{{}}, MultiCostOptions{}},
		{"empty sizes", []uint64{}, []ContextCostRef{{}}, MultiCostOptions{}},
		{"zero piece", []uint64{128, 0}, []ContextCostRef{{}}, MultiCostOptions{}},
		{"below minimum", []uint64{chain.MinUploadSize - 1}, []ContextCostRef{{}}, MultiCostOptions{}},
		{"above maximum", []uint64{chain.MaxUploadSize + 1}, []ContextCostRef{{}}, MultiCostOptions{}},
		{"missing leaves", []uint64{128}, []ContextCostRef{{DataSetID: &dataSetID, CurrentLifecycleReserveBalance: new(big.Int), PendingOneTimePayments: new(big.Int), PDPEndEpoch: new(types.Epoch)}}, MultiCostOptions{}},
		{"pending only", []uint64{128}, []ContextCostRef{{DataSetID: &dataSetID, PendingOneTimePayments: new(big.Int)}}, MultiCostOptions{}},
		{"pricing only", []uint64{128}, []ContextCostRef{{DataSetID: &dataSetID, Pricing: &costs.DataSetPricing{}}}, MultiCostOptions{}},
		{"missing pricing", []uint64{128}, []ContextCostRef{{DataSetID: &dataSetID, CurrentDataSetLeafCount: new(big.Int), CurrentLifecycleReserveBalance: new(big.Int), PendingOneTimePayments: new(big.Int), PDPEndEpoch: new(types.Epoch)}}, MultiCostOptions{}},
		{"negative leaves", []uint64{128}, []ContextCostRef{{DataSetID: &dataSetID, CurrentDataSetLeafCount: big.NewInt(-1)}}, MultiCostOptions{}},
		{"missing reserve", []uint64{128}, []ContextCostRef{{DataSetID: &dataSetID, CurrentDataSetLeafCount: new(big.Int), PDPEndEpoch: new(types.Epoch)}}, MultiCostOptions{}},
		{"negative reserve", []uint64{128}, []ContextCostRef{{DataSetID: &dataSetID, CurrentDataSetLeafCount: new(big.Int), CurrentLifecycleReserveBalance: big.NewInt(-1), PDPEndEpoch: new(types.Epoch)}}, MultiCostOptions{}},
		{"negative pending", []uint64{128}, []ContextCostRef{{DataSetID: &dataSetID, CurrentDataSetLeafCount: new(big.Int), CurrentLifecycleReserveBalance: new(big.Int), PendingOneTimePayments: big.NewInt(-1), PDPEndEpoch: new(types.Epoch)}}, MultiCostOptions{}},
		{"missing end epoch", []uint64{128}, []ContextCostRef{{DataSetID: &dataSetID, CurrentDataSetLeafCount: new(big.Int), CurrentLifecycleReserveBalance: new(big.Int), PendingOneTimePayments: new(big.Int)}}, MultiCostOptions{}},
		{"negative runway", []uint64{128}, []ContextCostRef{{}}, MultiCostOptions{ExtraRunwayEpochs: -1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calc := &managerCostCalculator{}
			svc := newTestService()
			svc.costCalc = calc
			got, err := svc.CalculateMultiContextCosts(context.Background(), tc.sizes, tc.refs, tc.opts, testPayer())
			if got != nil || !errors.Is(err, ErrInvalidArgument) || calc.pieceSizes != nil {
				t.Fatalf("costs=(%v, %v), calculator input=%v", got, err, calc.pieceSizes)
			}
		})
	}
}

func TestCalculateMultiContextCosts_AcceptsPieceSizeBounds(t *testing.T) {
	calculator := &managerCostCalculator{result: &costs.MultiContextCosts{}}
	svc, err := New(Options{CostCalculator: calculator, PayerAddress: testPayer()})
	if err != nil {
		t.Fatal(err)
	}
	for _, size := range []uint64{chain.MinUploadSize, chain.MaxUploadSize} {
		if _, err := svc.CalculateMultiContextCosts(
			context.Background(), []uint64{size}, []ContextCostRef{{}}, MultiCostOptions{}, common.Address{},
		); err != nil {
			t.Fatalf("CalculateMultiContextCosts(%d): %v", size, err)
		}
		if !slices.Equal(calculator.pieceSizes, []uint64{size}) {
			t.Fatalf("calculator sizes=%v want [%d]", calculator.pieceSizes, size)
		}
	}
}

func TestServiceManagerFacades_ValidateConfiguration(t *testing.T) {
	svc, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	typedNilSvc, err := New(Options{CostCalculator: (*costs.Service)(nil)})
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		call func() error
		want error
	}{
		{"FindDataSets", func() error { _, err := svc.FindDataSets(context.Background(), nil); return err }, ErrUninitialized},
		{"GetStorageInfo", func() error { _, err := svc.GetStorageInfo(context.Background(), nil); return err }, ErrUninitialized},
		{"CalculateMultiContextCosts", func() error {
			_, err := svc.CalculateMultiContextCosts(context.Background(), []uint64{chain.MinUploadSize}, []ContextCostRef{{}}, MultiCostOptions{}, common.Address{})
			return err
		}, ErrUninitialized},
		{"CalculateMultiContextCosts typed nil", func() error {
			_, err := typedNilSvc.CalculateMultiContextCosts(context.Background(), []uint64{chain.MinUploadSize}, []ContextCostRef{{}}, MultiCostOptions{}, common.Address{})
			return err
		}, ErrUninitialized},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.call(); !errors.Is(err, tt.want) {
				t.Fatalf("error = %v, want %v", err, tt.want)
			}
		})
	}
}

func TestServiceManagerFacades_ValidateArguments(t *testing.T) {
	defaultPayer := common.HexToAddress("0x3003")
	calculator := &managerCostCalculator{}
	svc, err := New(Options{
		DataSetFinder:     &managerDataSetFinder{},
		StorageInfoReader: &managerStorageInfoReader{},
		CostCalculator:    calculator,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.FindDataSets(context.Background(), nil); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("FindDataSets error = %v, want ErrInvalidArgument", err)
	}
	if _, err := svc.CalculateMultiContextCosts(context.Background(), []uint64{chain.MinUploadSize}, nil, MultiCostOptions{}, defaultPayer); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("CalculateMultiContextCosts(empty refs) error = %v, want ErrInvalidArgument", err)
	}
	if _, err := svc.CalculateMultiContextCosts(context.Background(), []uint64{chain.MinUploadSize}, []ContextCostRef{{}}, MultiCostOptions{}, common.Address{}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("CalculateMultiContextCosts(zero payer) error = %v, want ErrInvalidArgument", err)
	}
	if _, err := svc.CalculateMultiContextCosts(context.Background(), []uint64{chain.MinUploadSize}, []ContextCostRef{{}}, MultiCostOptions{BufferEpochs: new(int64(-1))}, defaultPayer); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("CalculateMultiContextCosts(negative buffer) error = %v, want ErrInvalidArgument", err)
	}
	if calculator.pieceSizes != nil {
		t.Fatalf("cost calculator called with pieceSizes=%v", calculator.pieceSizes)
	}
}

type managerProviderSource struct {
	provider *spregistry.PDPProvider
	err      error
}

func (s *managerProviderSource) GetPDPProvider(context.Context, types.BigInt) (*spregistry.PDPProvider, error) {
	return s.provider, s.err
}

func (*managerProviderSource) SelectActivePDPProviders(context.Context, spregistry.ProviderFilter) ([]spregistry.PDPProvider, error) {
	return nil, nil
}

func TestServiceResolverResolveProvider(t *testing.T) {
	want := spregistry.PDPProvider{
		Info: spregistry.ProviderInfo{
			ID:              types.NewBigInt(44),
			ServiceProvider: common.HexToAddress("0x4401"),
			Payee:           common.HexToAddress("0x4402"),
		},
		Offering: spregistry.PDPOffering{ServiceURL: "https://provider.example"},
	}
	resolver := &ServiceResolver{spRegistry: &managerProviderSource{provider: &want}}
	got, err := resolver.ResolveProvider(context.Background(), want.Info.ID)
	if err != nil {
		t.Fatalf("ResolveProvider: %v", err)
	}
	if !got.ID.Equal(want.Info.ID) || got.ServiceURL != want.Offering.ServiceURL ||
		got.ServiceProvider != want.Info.ServiceProvider || got.Payee != want.Info.Payee {
		t.Fatalf("ResolveProvider = %+v, want %+v", got, want)
	}
	if _, err := resolver.ResolveProvider(context.Background(), types.NewBigInt(0)); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("ResolveProvider(0) error = %v, want ErrInvalidArgument", err)
	}
}
