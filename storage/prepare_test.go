package storage

import (
	"context"
	"errors"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/strahe/synapse-go/chain"
	"github.com/strahe/synapse-go/costs"
	"github.com/strahe/synapse-go/internal/contracts/filpay"
	"github.com/strahe/synapse-go/internal/lifecycle"
	"github.com/strahe/synapse-go/payments"
	"github.com/strahe/synapse-go/signer"
	sdktypes "github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

type stubCostCalc struct {
	out           *costs.MultiContextCosts
	err           error
	gotPayer      common.Address
	gotPieceSizes []uint64
	gotRefs       []costs.MultiContextRef
	gotOpts       costs.UploadCostOptions
	mutateInputs  bool
}

func (s *stubCostCalc) CalculateMultiContextCosts(_ context.Context, payer common.Address, pieceSizes []uint64, refs []costs.MultiContextRef, opts *costs.UploadCostOptions) (*costs.MultiContextCosts, error) {
	s.gotPayer = payer
	s.gotPieceSizes = slices.Clone(pieceSizes)
	s.gotRefs = append([]costs.MultiContextRef(nil), refs...)
	s.gotOpts = *opts
	if s.mutateInputs {
		pieceSizes[0] = 999
	}
	return s.out, s.err
}

type prepareCostReader struct {
	leaves    *big.Int
	err       error
	info      *warmstorage.DataSetInfo
	infoErr   error
	calls     int
	infoCalls int
	started   chan<- string
	release   <-chan struct{}
}

func (*prepareCostReader) BlockNumber(context.Context) (uint64, error) { return 17, nil }

func (r *prepareCostReader) GetDataSetAt(context.Context, sdktypes.BigInt, uint64) (*warmstorage.DataSetInfo, error) {
	r.infoCalls++
	if r.started != nil {
		r.started <- "data set"
		<-r.release
	}
	return r.info, r.infoErr
}

func (r *prepareCostReader) GetDataSetLeafCountAt(context.Context, sdktypes.BigInt, uint64) (*big.Int, error) {
	r.calls++
	if r.started != nil {
		r.started <- "leaf count"
		<-r.release
	}
	return r.leaves, r.err
}

func (*prepareCostReader) GetRailAt(context.Context, sdktypes.BigInt, uint64) (*payments.RailView, error) {
	return &payments.RailView{
		From: testPayer(), Operator: testRecordKeeper(), Token: common.HexToAddress("0x5005"),
		PaymentRate: big.NewInt(13), LockupPeriod: big.NewInt(86400), EndEpoch: new(big.Int),
	}, nil
}

func activePrepareDataSetInfo(dataSetID sdktypes.BigInt) *warmstorage.DataSetInfo {
	return &warmstorage.DataSetInfo{
		DataSetID: dataSetID,
		Payer:     testPayer(), ProviderID: sdktypes.NewBigInt(1), PDPRailID: sdktypes.NewBigInt(5),
		StorageTermsID:          new(common.Hash),
		LifecycleReserveBalance: big.NewInt(17),
		PendingOneTimePayments:  big.NewInt(3),
	}
}

func newTestService() *Service {
	return &Service{
		directTargets: newUploadTargets(context.Background(), defaultSharedDataSetPollInterval, defaultSharedDataSetVisibleTimeout),
		httpClient:    &http.Client{},
		lifecycle:     lifecycle.New(),
		payerAddr:     testPayer(),
		chainID:       sdktypes.ChainID(314159),
		recordKeeper:  testRecordKeeper(),
		paymentToken:  common.HexToAddress("0x5005"),
	}
}

func assertInvalidArgument(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("Prepare error = %v, want ErrInvalidArgument", err)
	}
}

func (c *fakeUploadContext) GetProviderInfo() Provider {
	p := testProvider()
	if !c.id.IsZero() {
		p.ID = c.id
	}
	return p
}

func (c *fakeUploadContext) CDNEnabled() bool {
	if c.dataSetMetadata == nil {
		return false
	}
	_, ok := c.dataSetMetadata["withCDN"]
	return ok
}

func TestPrepare_ReadyShortCircuits(t *testing.T) {
	svc := newTestService()
	calc := &stubCostCalc{out: &costs.MultiContextCosts{Ready: true}}
	svc.costCalc = calc
	svc.payerAddr = testPayer()

	res, err := svc.Prepare(context.Background(), &PrepareOptions{Costs: &costs.MultiContextCosts{Ready: true}})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if res.Transaction != nil {
		t.Fatalf("want nil Transaction when Ready=true, got %+v", res.Transaction)
	}
	if calc.gotRefs != nil {
		t.Fatalf("cost calculator called for precomputed costs: %+v", calc.gotRefs)
	}
}

func TestPrepareRefs_LeafCountModes(t *testing.T) {
	dataSetID := sdktypes.NewBigInt(10)
	uploadCtx := &fakeUploadContext{id: sdktypes.NewBigInt(1), dataSetID: &dataSetID}
	opts := &PrepareOptions{Contexts: []StorageContext{uploadCtx}}

	t.Run("configured reader propagates unavailable", func(t *testing.T) {
		reader := &prepareCostReader{err: ErrDataSetUnavailable}
		svc := newTestService()
		svc.dataSetCostReader = reader
		reader.info = activePrepareDataSetInfo(dataSetID)
		refs, err := svc.prepareRefs(context.Background(), opts, nil)
		if refs != nil || !errors.Is(err, ErrDataSetUnavailable) {
			t.Fatalf("prepareRefs = (%v, %v), want unavailable sentinel", refs, err)
		}
		if reader.calls != 1 {
			t.Fatalf("leaf count reader calls = %d, want 1", reader.calls)
		}
	})

	t.Run("unconfigured reader rejects missing state", func(t *testing.T) {
		svc := newTestService()
		refs, err := svc.prepareRefs(context.Background(), opts, nil)
		if refs != nil || !errors.Is(err, ErrUninitialized) {
			t.Fatalf("prepareRefs = (%v, %v), want ErrUninitialized", refs, err)
		}
	})
	for _, tc := range []struct {
		name   string
		leaves *big.Int
		err    error
		valid  bool
	}{
		{"known empty", big.NewInt(0), nil, true},
		{"nonempty", big.NewInt(5), nil, true},
		{"nil response", nil, nil, false},
		{"negative response", big.NewInt(-1), nil, false},
		{"read failure", nil, context.Canceled, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := newTestService()
			reader := &prepareCostReader{leaves: tc.leaves, err: tc.err}
			svc.dataSetCostReader = reader
			reader.info = activePrepareDataSetInfo(dataSetID)
			refs, err := svc.prepareRefs(context.Background(), opts, nil)
			if tc.valid {
				if err != nil || len(refs) != 1 || refs[0].CurrentDataSetLeafCount.Cmp(tc.leaves) != 0 {
					t.Fatalf("prepareRefs = (%v, %v), want leaf count %s", refs, err, tc.leaves)
				}
				tc.leaves.SetInt64(999)
				if refs[0].CurrentDataSetLeafCount.Int64() == 999 {
					t.Fatal("reader result aliases prepared state")
				}
			} else {
				if refs != nil || err == nil || errors.Is(err, ErrInvalidArgument) || errors.Is(err, ErrDataSetUnavailable) || errors.Is(err, ErrUninitialized) {
					t.Fatalf("prepareRefs = (%v, %v), want backend error", refs, err)
				}
				if tc.err != nil && !errors.Is(err, tc.err) {
					t.Fatalf("lost original cause: %v", err)
				}
			}
		})
	}
}

func TestPrepareRefs_FWSSStateModes(t *testing.T) {
	dataSetID := sdktypes.NewBigInt(10)
	uploadCtx := &fakeUploadContext{id: sdktypes.NewBigInt(1), dataSetID: &dataSetID}
	opts := &PrepareOptions{Contexts: []StorageContext{uploadCtx}}
	noReserve := activePrepareDataSetInfo(dataSetID)
	noReserve.LifecycleReserveBalance = nil
	negativeReserve := activePrepareDataSetInfo(dataSetID)
	negativeReserve.LifecycleReserveBalance.SetInt64(-1)
	negativePending := activePrepareDataSetInfo(dataSetID)
	negativePending.PendingOneTimePayments.SetInt64(-1)
	tests := []struct {
		name string
		info *warmstorage.DataSetInfo
		err  error
	}{
		{name: "nil response"},
		{name: "read failure", err: context.Canceled},
		{name: "mismatched data set", info: activePrepareDataSetInfo(sdktypes.NewBigInt(11))},
		{name: "nil reserve", info: noReserve},
		{name: "negative reserve", info: negativeReserve},
		{name: "negative pending", info: negativePending},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := newTestService()
			svc.dataSetCostReader = &prepareCostReader{leaves: new(big.Int), info: tt.info, infoErr: tt.err}
			refs, err := svc.prepareRefs(context.Background(), opts, nil)
			if refs != nil || err == nil || errors.Is(err, ErrInvalidArgument) || errors.Is(err, ErrUninitialized) {
				t.Fatalf("prepareRefs = (%v, %v), want FWSS reader error", refs, err)
			}
			if tt.err != nil && !errors.Is(err, tt.err) {
				t.Fatalf("lost original cause: %v", err)
			}
		})
	}
}

func TestPrepareRefs_ReadsLeafCountAndFWSSStateConcurrently(t *testing.T) {
	dataSetID := sdktypes.NewBigInt(10)
	started := make(chan string, 2)
	release := make(chan struct{})
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()
	svc := newTestService()
	svc.dataSetCostReader = &prepareCostReader{
		leaves:  big.NewInt(5),
		started: started,
		release: release,
		info:    activePrepareDataSetInfo(dataSetID),
	}
	result := make(chan error, 1)
	go func() {
		_, err := svc.prepareRefs(context.Background(), &PrepareOptions{Contexts: []StorageContext{
			&fakeUploadContext{id: sdktypes.NewBigInt(1), dataSetID: &dataSetID},
		}}, nil)
		result <- err
	}()

	seen := make(map[string]bool, 2)
	for range 2 {
		select {
		case operation := <-started:
			seen[operation] = true
		case <-time.After(time.Second):
			t.Fatalf("reads did not overlap; started=%v", seen)
		}
	}
	close(release)
	released = true
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if !seen["leaf count"] || !seen["data set"] {
		t.Fatalf("started reads=%v want both leaf count and data set", seen)
	}
}

func TestPrepareRefs_RejectsTerminatedDataSet(t *testing.T) {
	dataSetID := sdktypes.NewBigInt(10)
	info := activePrepareDataSetInfo(dataSetID)
	info.PDPEndEpoch = 1234
	svc := newTestService()
	svc.dataSetCostReader = &prepareCostReader{leaves: new(big.Int), info: info}

	refs, err := svc.prepareRefs(context.Background(), &PrepareOptions{Contexts: []StorageContext{
		&fakeUploadContext{id: sdktypes.NewBigInt(1), dataSetID: &dataSetID},
	}}, nil)
	if refs != nil {
		t.Fatalf("prepareRefs returned refs: %+v", refs)
	}
	requireDataSetPDPPaymentTerminated(t, err, dataSetID, 1234)
}

func TestPrepare_ForwardsPiecesAndLeafCounts(t *testing.T) {
	svc := newTestService()
	calc := &stubCostCalc{out: &costs.MultiContextCosts{Ready: true}, mutateInputs: true}
	svc.costCalc = calc
	reader := &prepareCostReader{leaves: big.NewInt(5)}
	svc.dataSetCostReader = reader
	dataSetID := sdktypes.NewBigInt(10)
	dataSetInfo := activePrepareDataSetInfo(dataSetID)
	dataSetInfo.ProviderID = sdktypes.NewBigInt(2)
	reader.info = dataSetInfo
	opts := &PrepareOptions{
		PieceSizes: []uint64{128, 190},
		Contexts: []StorageContext{
			&fakeUploadContext{id: sdktypes.NewBigInt(1), endpoint: testProvider().ServiceURL},
			&fakeUploadContext{id: sdktypes.NewBigInt(2), dataSetID: &dataSetID},
		},
	}
	if _, err := svc.Prepare(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	if reader.calls != 1 || !slices.Equal(calc.gotPieceSizes, []uint64{128, 190}) ||
		len(calc.gotRefs) != 2 || !calc.gotRefs[0].IsNewDataSet || calc.gotRefs[1].IsNewDataSet ||
		calc.gotRefs[1].CurrentDataSetLeafCount.Cmp(big.NewInt(5)) != 0 ||
		calc.gotRefs[1].Pricing.PaymentRate.Int64() != 13 || calc.gotRefs[1].Pricing.LockupPeriod.Int64() != 86400 ||
		calc.gotRefs[1].CurrentLifecycleReserveBalance.Cmp(big.NewInt(17)) != 0 ||
		calc.gotRefs[1].PendingOneTimePayments.Cmp(big.NewInt(3)) != 0 ||
		calc.gotRefs[1].PDPEndEpoch == nil || *calc.gotRefs[1].PDPEndEpoch != 0 || reader.infoCalls != 1 {
		t.Fatalf("incorrect preparation: pieces=%v refs=%+v reader calls=%d", calc.gotPieceSizes, calc.gotRefs, reader.calls)
	}
	reader.leaves.SetInt64(999)
	dataSetInfo.LifecycleReserveBalance.SetInt64(999)
	dataSetInfo.PendingOneTimePayments.SetInt64(999)
	if opts.PieceSizes[0] != 128 || calc.gotRefs[1].CurrentDataSetLeafCount.Int64() != 5 ||
		calc.gotRefs[1].CurrentLifecycleReserveBalance.Int64() != 17 || calc.gotRefs[1].PendingOneTimePayments.Int64() != 3 {
		t.Fatal("preparation did not preserve independent input state")
	}
}

func TestPrepare_PrecomputedCostsSkipReader(t *testing.T) {
	svc := newTestService()
	reader := &prepareCostReader{err: errors.New("must not read")}
	svc.dataSetCostReader = reader
	reader.infoErr = errors.New("must not read")
	for _, sizes := range [][]uint64{nil, {}} {
		got, err := svc.Prepare(context.Background(), &PrepareOptions{Costs: &costs.MultiContextCosts{Ready: true}, PieceSizes: sizes})
		if err != nil || got.Transaction != nil || reader.calls != 0 || reader.infoCalls != 0 {
			t.Fatalf("precomputed preparation = (%v, %v), reader calls=(%d, %d)", got, err, reader.calls, reader.infoCalls)
		}
	}
}

func TestPrepareRejectsContextIdentityBeforeCostCalculation(t *testing.T) {
	calc := &stubCostCalc{out: &costs.MultiContextCosts{Ready: true}}
	svc := newTestService()
	svc.costCalc = calc
	identity := serviceTestIdentity()
	identity.Payer = common.HexToAddress("0x9999")
	uploadCtx := &fakeUploadContext{id: sdktypes.NewBigInt(1), identity: &identity}

	result, err := svc.Prepare(context.Background(), &PrepareOptions{
		PieceSizes: []uint64{chain.MinUploadSize},
		Contexts:   []StorageContext{uploadCtx},
	})
	if result != nil || !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("result=%v error=%v want ErrInvalidArgument", result, err)
	}
	if calc.gotRefs != nil {
		t.Fatalf("cost calculator called with refs=%+v", calc.gotRefs)
	}
}

func TestPrepareChecksCopyModesBeforePricing(t *testing.T) {
	ref := testDataSetRef(testID(42), testID(7))
	provider := mustWritableProviderContext(t, &fakePDPProviderClient{}, WithFWSSDataSetReader(restrictedSnapshot{defaultTermsReader{ref: ref}}))
	bound, err := provider.ForDataSet(ref)
	if err != nil {
		t.Fatal(err)
	}
	public := &fakeUploadContext{id: testID(2), endpoint: testProvider().ServiceURL}
	restricted := &fakeUploadContext{id: testID(2), endpoint: testProvider().ServiceURL, dataSetMetadata: map[string]string{"read": "restricted"}}
	for _, tc := range []struct {
		name    string
		targets []StorageContext
		mixed   bool
	}{
		{"new targets", []StorageContext{provider, restricted}, true},
		{"restricted on chain", []StorageContext{bound, public}, true},
		{"matching restricted", []StorageContext{bound, restricted}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := newTestService()
			calc := &stubCostCalc{out: &costs.MultiContextCosts{DepositNeeded: big.NewInt(17)}}
			info := activePrepareDataSetInfo(ref.DataSetID())
			info.ClientDataSetID = ref.ClientDataSetID()
			reader := &prepareCostReader{info: info, leaves: new(big.Int)}
			svc.costCalc, svc.dataSetCostReader, svc.funder = calc, reader, &mutatingFunder{}
			original := slices.Clone(tc.targets)
			result, err := svc.Prepare(t.Context(), &PrepareOptions{PieceSizes: []uint64{1}, Contexts: tc.targets})
			if !slices.Equal(original, tc.targets) {
				t.Fatal("Prepare replaced the caller's targets")
			}
			if tc.mixed {
				if result != nil || !errors.Is(err, ErrInvalidArgument) || calc.gotRefs != nil || reader.calls != 0 {
					t.Fatalf("mixed targets: result=%v err=%v refs=%v reads=%d", result, err, calc.gotRefs, reader.calls)
				}
				return
			}
			if err != nil || result == nil || result.Transaction == nil || len(calc.gotRefs) != 2 {
				t.Fatalf("matching targets: result=%v err=%v refs=%v", result, err, calc.gotRefs)
			}
		})
	}
}

func TestPrepareNeedsSnapshotReaderOnlyForUnconfirmedBindings(t *testing.T) {
	ref := testDataSetRef(testID(42), testID(7))
	bound, err := mustWritableProviderContext(t, &fakePDPProviderClient{}).ForDataSet(ref)
	if err != nil {
		t.Fatal(err)
	}
	info := activePrepareDataSetInfo(ref.DataSetID())
	info.ClientDataSetID = ref.ClientDataSetID()
	svc := newTestService()
	reader := &prepareCostReader{info: info, leaves: new(big.Int)}
	calc := &stubCostCalc{out: &costs.MultiContextCosts{Ready: true}}
	svc.dataSetCostReader, svc.costCalc = reader, calc
	opts := &PrepareOptions{PieceSizes: []uint64{1}, Contexts: []StorageContext{bound}}
	if result, err := svc.Prepare(t.Context(), opts); result != nil || !errors.Is(err, ErrUninitialized) || calc.gotRefs != nil {
		t.Fatalf("unconfirmed binding: result=%v err=%v refs=%v", result, err, calc.gotRefs)
	}
	opts.Contexts[0] = mustWritableDataSetContext(t, &fakePDPProviderClient{}, ref)
	if _, err := svc.Prepare(t.Context(), opts); err != nil {
		t.Fatal(err)
	}
	refs := []ContextCostRef{{Provider: testProvider(), DataSetID: new(ref.DataSetID())}}
	if _, err := svc.CalculateMultiContextCosts(t.Context(), opts.PieceSizes, refs, MultiCostOptions{}, testPayer()); err != nil {
		t.Fatal(err)
	}
}

func TestPrepare_RejectsInvalidOptions(t *testing.T) {
	readyCosts := &costs.MultiContextCosts{Ready: true}
	uploadCtx := &fakeUploadContext{id: sdktypes.NewBigInt(1), endpoint: testProvider().ServiceURL}

	tests := []struct {
		name string
		opts *PrepareOptions
	}{
		{
			name: "nil options",
			opts: nil,
		},
		{
			name: "zero data size without costs",
			opts: &PrepareOptions{},
		},
		{
			name: "costs with contexts",
			opts: &PrepareOptions{
				Costs:    readyCosts,
				Contexts: []StorageContext{uploadCtx},
			},
		},
		{
			name: "costs with data size",
			opts: &PrepareOptions{
				Costs:      readyCosts,
				PieceSizes: []uint64{128},
			},
		},
		{
			name: "zero piece size without costs",
			opts: &PrepareOptions{
				PieceSizes: []uint64{0},
				Contexts:   []StorageContext{uploadCtx},
			},
		},
		{
			name: "piece size below minimum",
			opts: &PrepareOptions{
				PieceSizes: []uint64{chain.MinUploadSize - 1},
				Contexts:   []StorageContext{uploadCtx},
			},
		},
		{
			name: "piece size above maximum",
			opts: &PrepareOptions{
				PieceSizes: []uint64{chain.MaxUploadSize + 1},
				Contexts:   []StorageContext{uploadCtx},
			},
		},
		{
			name: "costs with extra runway",
			opts: &PrepareOptions{
				Costs:             readyCosts,
				ExtraRunwayEpochs: 1,
			},
		},
		{
			name: "costs with explicit zero buffer",
			opts: &PrepareOptions{
				Costs:        readyCosts,
				BufferEpochs: new(int64(0)),
			},
		},
		{
			name: "negative extra runway",
			opts: &PrepareOptions{
				PieceSizes:        []uint64{128},
				ExtraRunwayEpochs: -1,
			},
		},
		{
			name: "negative buffer",
			opts: &PrepareOptions{
				PieceSizes:   []uint64{128},
				BufferEpochs: new(int64(-1)),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := newTestService()

			_, err := svc.Prepare(context.Background(), tt.opts)
			assertInvalidArgument(t, err)
		})
	}
}

type prepareBackend struct {
	payments.Backend
	sent        []*ethtypes.Transaction
	checkedHead bool
}

func (*prepareBackend) CallContract(_ context.Context, call ethereum.CallMsg, _ *big.Int) ([]byte, error) {
	switch [4]byte(call.Data) {
	case [4]byte(crypto.Keccak256([]byte("name()"))):
		return mustABIArguments("string").Pack("USDFC")
	case [4]byte(crypto.Keccak256([]byte("version()"))):
		return mustABIArguments("string").Pack("1")
	case [4]byte(crypto.Keccak256([]byte("nonces(address)"))):
		return mustABIArguments("uint256").Pack(new(big.Int))
	default:
		return nil, errors.New("unexpected contract read during prepared funding")
	}
}

func (*prepareBackend) PendingNonceAt(context.Context, common.Address) (uint64, error) {
	return 0, nil
}

func (*prepareBackend) HeaderByNumber(context.Context, *big.Int) (*ethtypes.Header, error) {
	return &ethtypes.Header{BaseFee: big.NewInt(1)}, nil
}

func (*prepareBackend) SuggestGasTipCap(context.Context) (*big.Int, error) {
	return big.NewInt(1), nil
}

func (*prepareBackend) PendingCodeAt(context.Context, common.Address) ([]byte, error) {
	return []byte{1}, nil
}

func (*prepareBackend) EstimateGas(context.Context, ethereum.CallMsg) (uint64, error) {
	return 100_000, nil
}

func (b *prepareBackend) SendTransaction(_ context.Context, tx *ethtypes.Transaction) error {
	b.sent = append(b.sent, tx)
	return nil
}

func (*prepareBackend) TransactionReceipt(_ context.Context, hash common.Hash) (*ethtypes.Receipt, error) {
	return &ethtypes.Receipt{TxHash: hash, Status: ethtypes.ReceiptStatusSuccessful, BlockNumber: big.NewInt(9)}, nil
}

func (b *prepareBackend) BlockNumber(context.Context) (uint64, error) {
	b.checkedHead = true
	return 10, nil
}

func TestPrepareExecute_FundingDecision(t *testing.T) {
	payABI, err := filpay.FilPayMetaData.GetAbi()
	if err != nil {
		t.Fatal(err)
	}
	addresses := chain.Calibration.Addresses()
	maxAllowance := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
	for _, tt := range []struct {
		name     string
		deposit  int64
		approve  bool
		override bool
		method   string
	}{
		{"deposit without probing approval", 1234, false, false, "depositWithPermit"},
		{"deposit despite approval override", 1234, false, true, "depositWithPermit"},
		{"deposit and approve", 1234, true, true, "depositWithPermitAndApproveOperator"},
		{"approve only", 0, true, true, "setOperatorApproval"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			backend := &prepareBackend{}
			pay, err := payments.New(payments.Options{
				Backend:            backend,
				ChainID:            314159,
				FilPayAddress:      addresses.Payments,
				WarmStorageAddress: addresses.FWSS,
				USDFCTokenAddress:  addresses.USDFC,
				Signer:             mustTestSigner(t).(signer.EVMSigner),
			})
			if err != nil {
				t.Fatal(err)
			}
			svc := newTestService()
			svc.funder = pay
			input := &costs.MultiContextCosts{
				DepositNeeded:        big.NewInt(tt.deposit),
				NeedsFWSSMaxApproval: tt.approve,
			}
			if tt.approve {
				input.RequiredLockupPeriod = big.NewInt(456)
			}
			res, err := svc.Prepare(t.Context(), &PrepareOptions{Costs: input})
			if err != nil {
				t.Fatal(err)
			}
			tx := res.Transaction
			if tx == nil || tx.IncludesApproval != tt.approve || tx.DepositAmount.Cmp(big.NewInt(tt.deposit)) != 0 {
				t.Fatalf("unexpected preview: %+v", tx)
			}
			input.NeedsFWSSMaxApproval = !tt.approve
			input.DepositNeeded.SetInt64(1)
			tx.DepositAmount.SetInt64(2)
			if tt.approve {
				input.RequiredLockupPeriod.SetInt64(3)
			}
			opts := []payments.WriteOption{payments.WithWait(time.Second), payments.WithConfirmations(2), payments.WithSkipPrecheck()}
			if tt.override {
				opts = append(opts, payments.WithFundNeedsFwssApproval(!tt.approve), payments.WithFundApprovalLockupPeriod(big.NewInt(789)))
			}
			_, err = tx.Execute(t.Context(), opts...)
			if err != nil {
				t.Fatal(err)
			}
			if len(backend.sent) != 1 || !backend.checkedHead {
				t.Fatalf("sent %d transactions, checked confirmations: %v", len(backend.sent), backend.checkedHead)
			}
			data := backend.sent[0].Data()
			method, err := payABI.MethodById(data)
			if err != nil || method.Name != tt.method {
				t.Fatalf("got method %v, error %v, want %s", method, err, tt.method)
			}
			args := make(map[string]any)
			if err := method.Inputs.UnpackIntoMap(args, data[4:]); err != nil {
				t.Fatal(err)
			}
			if args["token"] != addresses.USDFC {
				t.Fatalf("unexpected token: %v", args["token"])
			}
			if tt.deposit > 0 && (args["to"] != pay.Account() || args["amount"].(*big.Int).Cmp(big.NewInt(tt.deposit)) != 0) {
				t.Fatalf("unexpected deposit: %v", args)
			}
			if tt.approve && (args["operator"] != addresses.FWSS ||
				args["rateAllowance"].(*big.Int).Cmp(maxAllowance) != 0 ||
				args["lockupAllowance"].(*big.Int).Cmp(maxAllowance) != 0 ||
				args["maxLockupPeriod"].(*big.Int).Cmp(big.NewInt(456)) != 0 ||
				(tt.deposit == 0 && args["approved"] != true)) {
				t.Fatalf("unexpected approval: %v", args)
			}
		})
	}
}

type mutatingFunder struct {
	amounts []*big.Int
}

func (f *mutatingFunder) FundSync(_ context.Context, amount *big.Int, _ ...payments.WriteOption) (*sdktypes.WriteResult, error) {
	f.amounts = append(f.amounts, new(big.Int).Set(amount))
	amount.SetInt64(0)
	return &sdktypes.WriteResult{Hash: common.HexToHash("0xdeadbeef")}, nil
}

func TestPrepareExecute_UsesValuesFixedAtPrepare(t *testing.T) {
	funder := &mutatingFunder{}
	svc := newTestService()
	svc.funder = funder
	svc.payerAddr = testPayer()

	input := &costs.MultiContextCosts{
		Ready:                false,
		DepositNeeded:        big.NewInt(1234),
		NeedsFWSSMaxApproval: true,
		RequiredLockupPeriod: big.NewInt(456),
	}
	res, err := svc.Prepare(context.Background(), &PrepareOptions{Costs: input})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	input.DepositNeeded.SetInt64(1)
	res.Transaction.DepositAmount.SetInt64(2)
	res.Costs.RequiredLockupPeriod.SetInt64(3)

	callerOpts := make([]payments.WriteOption, 1, 4)
	callerOpts[0] = payments.WithWait(time.Second)
	for range 2 {
		if _, err := res.Transaction.Execute(context.Background(), callerOpts...); err != nil {
			t.Fatalf("Execute: %v", err)
		}
	}

	if len(funder.amounts) != 2 {
		t.Fatalf("funder called %d times, want 2", len(funder.amounts))
	}
	for i, got := range funder.amounts {
		if got.Int64() != 1234 {
			t.Fatalf("Execute call %d funded %s, want 1234", i, got)
		}
	}
	for i, opt := range callerOpts[1:cap(callerOpts)] {
		if opt != nil {
			t.Fatalf("Execute wrote approval option into caller slice spare capacity at index %d", i+1)
		}
	}
}

func TestPrepare_RejectsInvalidNotReadyCosts(t *testing.T) {
	for _, tt := range []struct {
		name    string
		deposit *big.Int
		approve bool
		period  *big.Int
	}{
		{"nil deposit", nil, false, nil},
		{"negative deposit", big.NewInt(-1), false, nil},
		{"nil period", big.NewInt(1), true, nil},
		{"zero period", big.NewInt(0), true, big.NewInt(0)},
		{"negative period", big.NewInt(1), true, big.NewInt(-1)},
		{"overflow period", big.NewInt(1), true, new(big.Int).Lsh(big.NewInt(1), 256)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			svc := newTestService()
			input := &costs.MultiContextCosts{
				DepositNeeded:        tt.deposit,
				NeedsFWSSMaxApproval: tt.approve,
				RequiredLockupPeriod: tt.period,
			}
			_, err := svc.Prepare(t.Context(), &PrepareOptions{Costs: input})
			assertInvalidArgument(t, err)

			svc.costCalc = &stubCostCalc{out: input}
			_, err = svc.Prepare(t.Context(), &PrepareOptions{
				PieceSizes: []uint64{128},
				Contexts:   []StorageContext{&fakeUploadContext{id: sdktypes.NewBigInt(1), endpoint: testProvider().ServiceURL}},
			})
			assertInvalidArgument(t, err)
		})
	}
}

func TestPrepare_RejectsZeroDefaultPayer(t *testing.T) {
	svc := newTestService()
	svc.payerAddr = common.Address{}
	svc.costCalc = &stubCostCalc{out: &costs.MultiContextCosts{Ready: true}}

	_, err := svc.Prepare(context.Background(), &PrepareOptions{
		PieceSizes: []uint64{128},
		Contexts:   []StorageContext{&fakeUploadContext{id: sdktypes.NewBigInt(1), endpoint: testProvider().ServiceURL}},
	})
	if !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("Prepare error = %v, want ErrInvalidArgument", err)
	}
}

func TestPrepare_RequiresExplicitContexts(t *testing.T) {
	svc := newTestService()
	svc.costCalc = &stubCostCalc{out: &costs.MultiContextCosts{Ready: true}}
	_, err := svc.Prepare(context.Background(), &PrepareOptions{PieceSizes: []uint64{128}})
	assertInvalidArgument(t, err)
}

func TestPrepare_ForwardsRunwayAndBufferOptions(t *testing.T) {
	tests := []struct {
		name         string
		bufferEpochs *int64
	}{
		{name: "default"},
		{name: "explicit zero", bufferEpochs: new(int64(0))},
		{name: "positive", bufferEpochs: new(int64(9))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			costCalc := &stubCostCalc{out: &costs.MultiContextCosts{Ready: true}}
			svc := newTestService()
			svc.costCalc = costCalc
			svc.payerAddr = testPayer()

			_, err := svc.Prepare(context.Background(), &PrepareOptions{
				PieceSizes:        []uint64{128},
				Contexts:          []StorageContext{&fakeUploadContext{id: sdktypes.NewBigInt(1), endpoint: testProvider().ServiceURL}},
				ExtraRunwayEpochs: 7,
				BufferEpochs:      tt.bufferEpochs,
			})
			if err != nil {
				t.Fatalf("Prepare: %v", err)
			}
			if costCalc.gotPayer != testPayer() || !slices.Equal(costCalc.gotPieceSizes, []uint64{128}) {
				t.Fatalf("cost calculation payer=%s pieceSizes=%v want %s and [128]", costCalc.gotPayer, costCalc.gotPieceSizes, testPayer())
			}
			if costCalc.gotOpts.ExtraRunwayEpochs != 7 {
				t.Fatalf("ExtraRunwayEpochs=%d want 7", costCalc.gotOpts.ExtraRunwayEpochs)
			}
			if tt.bufferEpochs == nil {
				if costCalc.gotOpts.BufferEpochs != nil {
					t.Fatalf("BufferEpochs=%v want nil", costCalc.gotOpts.BufferEpochs)
				}
			} else if costCalc.gotOpts.BufferEpochs == nil || *costCalc.gotOpts.BufferEpochs != *tt.bufferEpochs {
				t.Fatalf("BufferEpochs=%v want %d", costCalc.gotOpts.BufferEpochs, *tt.bufferEpochs)
			}
			if len(costCalc.gotRefs) != 1 {
				t.Fatalf("len(gotRefs)=%d want 1", len(costCalc.gotRefs))
			}
		})
	}
}

func TestPrepare_ReturnsErrorWhenCostCalculatorFails(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{name: "nil costs"},
		{name: "calculator error", err: context.Canceled},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := newTestService()
			svc.costCalc = &stubCostCalc{err: tt.err}
			svc.payerAddr = testPayer()

			_, err := svc.Prepare(context.Background(), &PrepareOptions{
				PieceSizes: []uint64{128},
				Contexts: []StorageContext{
					&fakeUploadContext{id: sdktypes.NewBigInt(1), endpoint: testProvider().ServiceURL},
				},
			})
			if err == nil {
				t.Fatal("Prepare error = nil, want error")
			}
			if tt.err != nil {
				if !errors.Is(err, tt.err) || !strings.HasPrefix(err.Error(), "storage.Service.Prepare: ") {
					t.Fatalf("Prepare error = %v, want wrapped %v", err, tt.err)
				}
				return
			}
			if errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("Prepare error = %v, want internal error", err)
			}
			if !strings.Contains(err.Error(), "cost calculator returned nil costs") {
				t.Fatalf("Prepare error = %v, want nil-costs message", err)
			}
		})
	}
}

func TestPrepareChecksClientDataSetID(t *testing.T) {
	id := sdktypes.NewBigInt(91)
	info := activePrepareDataSetInfo(id)
	info.ClientDataSetID = sdktypes.NewBigInt(42)
	svc := newTestService()
	svc.dataSetCostReader = &prepareCostReader{leaves: new(big.Int), info: info}
	calc := &stubCostCalc{out: &costs.MultiContextCosts{Ready: true}}
	svc.costCalc = calc
	target := &fakeUploadContext{id: info.ProviderID, dataSetID: &id}
	opts := &PrepareOptions{PieceSizes: []uint64{128}, Contexts: []StorageContext{target}}
	if result, err := svc.Prepare(t.Context(), opts); result != nil || !errors.Is(err, ErrInvalidArgument) || calc.gotRefs != nil {
		t.Fatalf("mismatched client ID: result=%+v err=%v refs=%+v", result, err, calc.gotRefs)
	}
	target.clientDataSetID = &info.ClientDataSetID
	if _, err := svc.Prepare(t.Context(), opts); err != nil {
		t.Fatalf("matching client ID: %v", err)
	}
}
