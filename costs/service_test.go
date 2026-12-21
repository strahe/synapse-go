package costs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/strahe/synapse-go/chain"
	"github.com/strahe/synapse-go/payments"
	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

// --- mocks ---

type mockWS struct {
	priceList          *warmstorage.PriceList
	priceListErr       error
	nilPriceListResult bool
}

func (m *mockWS) GetPriceList(_ context.Context) (*warmstorage.PriceList, error) {
	if m.priceListErr != nil {
		return nil, m.priceListErr
	}
	if m.nilPriceListResult {
		return nil, nil
	}
	if m.priceList == nil {
		return defaultPriceList(), nil
	}
	return m.priceList, nil
}

type mockPay struct {
	account     *payments.AccountState
	approval    *payments.OperatorApproval
	accountErr  error
	approvalErr error
}

func (m *mockPay) AccountInfo(_ context.Context, _, _ common.Address) (*payments.AccountState, error) {
	return m.account, m.accountErr
}

func (m *mockPay) ServiceApproval(_ context.Context, _, _, _ common.Address) (*payments.OperatorApproval, error) {
	return m.approval, m.approvalErr
}

type strictPay struct {
	mu           sync.Mutex
	wantToken    common.Address
	wantOwner    common.Address
	wantOperator common.Address
	account      *payments.AccountState
	approval     *payments.OperatorApproval
	accountCalls int
	approvalCall int
}

func (m *strictPay) AccountInfo(_ context.Context, token, owner common.Address) (*payments.AccountState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if token != m.wantToken {
		return nil, fmt.Errorf("AccountInfo token=%s want %s", token, m.wantToken)
	}
	if owner != m.wantOwner {
		return nil, fmt.Errorf("AccountInfo owner=%s want %s", owner, m.wantOwner)
	}
	m.accountCalls++
	return m.account, nil
}

func (m *strictPay) ServiceApproval(_ context.Context, token, client, operator common.Address) (*payments.OperatorApproval, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if token != m.wantToken {
		return nil, fmt.Errorf("ServiceApproval token=%s want %s", token, m.wantToken)
	}
	if client != m.wantOwner {
		return nil, fmt.Errorf("ServiceApproval client=%s want %s", client, m.wantOwner)
	}
	if operator != m.wantOperator {
		return nil, fmt.Errorf("ServiceApproval operator=%s want %s", operator, m.wantOperator)
	}
	m.approvalCall++
	return m.approval, nil
}

func (m *strictPay) calls() (account, approval int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.accountCalls, m.approvalCall
}

type mockCaller struct {
	blockNumber uint64
	blockErr    error
}

func (m *mockCaller) BlockNumber(_ context.Context) (uint64, error) {
	if m.blockErr != nil {
		return 0, m.blockErr
	}
	return m.blockNumber, nil
}

// mockPayErr is a PaymentsReader that returns errors on all calls.
type mockPayErr struct{ err error }

func (m *mockPayErr) AccountInfo(_ context.Context, _, _ common.Address) (*payments.AccountState, error) {
	return nil, m.err
}

func (m *mockPayErr) ServiceApproval(_ context.Context, _, _, _ common.Address) (*payments.OperatorApproval, error) {
	return nil, m.err
}

// --- helpers ---

func maxApproval() *payments.OperatorApproval {
	return &payments.OperatorApproval{
		IsApproved:      true,
		RateAllowance:   new(big.Int).Set(maxUint256),
		LockupAllowance: new(big.Int).Set(maxUint256),
		MaxLockupPeriod: big.NewInt(DefaultLockupPeriod),
	}
}

func buildSvc(t *testing.T, ws WarmStorageReader, pay PaymentsReader) *Service {
	t.Helper()
	svc, err := New(Options{
		Chain:       chain.Calibration,
		WarmStorage: ws,
		Payments:    pay,
		Caller:      &mockCaller{},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return svc
}

// --- tests ---

func TestGetPriceList(t *testing.T) {
	want := defaultPriceList()
	svc := buildSvc(t, &mockWS{priceList: want}, &mockPay{
		account:  &payments.AccountState{},
		approval: &payments.OperatorApproval{},
	})

	got, err := svc.GetPriceList(context.Background())
	if err != nil {
		t.Fatalf("GetPriceList: %v", err)
	}
	if got != want {
		t.Fatalf("GetPriceList returned %p, want delegated value %p", got, want)
	}
}

func TestGetPriceList_RejectsMissingOrFailedRead(t *testing.T) {
	wantErr := errors.New("price list unavailable")
	for name, ws := range map[string]*mockWS{
		"reader error": {priceListErr: wantErr},
		"nil result":   {nilPriceListResult: true},
	} {
		t.Run(name, func(t *testing.T) {
			svc := buildSvc(t, ws, &mockPay{})
			got, err := svc.GetPriceList(context.Background())
			if got != nil || err == nil {
				t.Fatalf("GetPriceList = %v, %v; want nil result and error", got, err)
			}
			if !strings.Contains(err.Error(), "GetPriceList") || errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("GetPriceList error = %v; want reader context without ErrInvalidArgument", err)
			}
			if ws.priceListErr != nil && !errors.Is(err, wantErr) {
				t.Fatalf("GetPriceList error = %v, want %v", err, wantErr)
			}
		})
	}
}

func TestService_UsesExplicitPaymentAddresses(t *testing.T) {
	token := common.HexToAddress("0x0000000000000000000000000000000000000aAa")
	operator := common.HexToAddress("0x0000000000000000000000000000000000000bBb")
	owner := common.HexToAddress("0x0000000000000000000000000000000000000cCc")
	pay := &strictPay{
		wantToken:    token,
		wantOwner:    owner,
		wantOperator: operator,
		account: &payments.AccountState{
			Funds:         usdfc(1_000_000),
			LockupCurrent: new(big.Int),
			LockupRate:    new(big.Int),
		},
		approval: maxApproval(),
	}
	svc, err := New(Options{
		Chain:              chain.Calibration,
		USDFCTokenAddress:  token,
		WarmStorageAddress: operator,
		WarmStorage:        &mockWS{priceList: defaultPriceList()},
		Payments:           pay,
		Caller:             &mockCaller{},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if svc.usdfc != token {
		t.Fatalf("service USDFC=%s want %s", svc.usdfc, token)
	}
	if svc.fwss != operator {
		t.Fatalf("service FWSS=%s want %s", svc.fwss, operator)
	}

	if _, err := svc.GetUploadCosts(context.Background(), owner, []uint64{1024}, &UploadCostOptions{IsNewDataSet: true}); err != nil {
		t.Fatalf("GetUploadCosts: %v", err)
	}
	if _, err := svc.CalculateMultiContextCosts(
		context.Background(),
		owner,
		[]uint64{1024},
		[]MultiContextRef{{IsNewDataSet: true}},
		&UploadCostOptions{},
	); err != nil {
		t.Fatalf("CalculateMultiContextCosts: %v", err)
	}
	accountCalls, approvalCalls := pay.calls()
	if accountCalls != 2 {
		t.Fatalf("AccountInfo calls=%d want 2", accountCalls)
	}
	if approvalCalls != 2 {
		t.Fatalf("ServiceApproval calls=%d want 2", approvalCalls)
	}
}

func TestGetUploadCosts_NeedsApproval(t *testing.T) {
	notApproved := &payments.OperatorApproval{
		IsApproved:      false,
		RateAllowance:   big.NewInt(1_000_000),
		LockupAllowance: new(big.Int),
		MaxLockupPeriod: big.NewInt(DefaultLockupPeriod),
	}
	svc := buildSvc(t,
		&mockWS{},
		&mockPay{
			account:  &payments.AccountState{Funds: usdfc(100), LockupCurrent: new(big.Int), LockupRate: new(big.Int)},
			approval: notApproved,
		})

	costs, err := svc.GetUploadCosts(context.Background(), common.Address{}, []uint64{1024}, &UploadCostOptions{IsNewDataSet: true})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !costs.NeedsFWSSMaxApproval {
		t.Error("expected NeedsFWSSMaxApproval=true")
	}
	if costs.Ready {
		t.Error("expected Ready=false when needs approval")
	}
}

func TestGetUploadCosts_ReadyWhenFundedAndApproved(t *testing.T) {
	svc := buildSvc(t,
		&mockWS{},
		&mockPay{
			account:  &payments.AccountState{Funds: usdfc(1_000_000), LockupCurrent: new(big.Int), LockupRate: new(big.Int)},
			approval: maxApproval(),
		})

	costs, err := svc.GetUploadCosts(context.Background(), common.Address{}, []uint64{1024}, &UploadCostOptions{IsNewDataSet: true})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if costs.NeedsFWSSMaxApproval {
		t.Error("expected NeedsFWSSMaxApproval=false")
	}
	if costs.DepositNeeded.Sign() != 0 {
		t.Errorf("expected zero deposit for well-funded account: got %s", costs.DepositNeeded)
	}
	if !costs.Ready {
		t.Error("expected Ready=true")
	}
}

func TestGetUploadCosts_DepositPositive_WhenUnderfunded(t *testing.T) {
	svc := buildSvc(t,
		&mockWS{},
		&mockPay{
			account:  &payments.AccountState{Funds: new(big.Int), LockupCurrent: new(big.Int), LockupRate: new(big.Int)},
			approval: maxApproval(),
		})

	costs, err := svc.GetUploadCosts(context.Background(), common.Address{}, []uint64{chain.MaxUploadSize}, &UploadCostOptions{IsNewDataSet: true})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if costs.DepositNeeded.Sign() <= 0 {
		t.Errorf("expected positive deposit: got %s", costs.DepositNeeded)
	}
	if costs.Ready {
		t.Error("expected Ready=false when deposit needed")
	}
}

func TestGetUploadCosts_UsesPriceListFeesAndLifecycleLockup(t *testing.T) {
	priceList := defaultPriceList()
	svc := buildSvc(t,
		&mockWS{priceList: priceList},
		&mockPay{
			account:  &payments.AccountState{Funds: usdfc(1_000_000), LockupCurrent: new(big.Int), LockupRate: new(big.Int)},
			approval: maxApproval(),
		})

	newDataSet, err := svc.GetUploadCosts(context.Background(), common.Address{}, slices.Repeat([]uint64{128}, 41), &UploadCostOptions{
		IsNewDataSet: true,
	})
	if err != nil {
		t.Fatalf("new dataset GetUploadCosts: %v", err)
	}
	wantFees, err := CalculateUploadFees(priceList, true, slices.Repeat([]uint64{128}, 41))
	if err != nil {
		t.Fatal(err)
	}
	if newDataSet.Fees.Total.Cmp(wantFees.Total) != 0 {
		t.Errorf("new dataset fees: got %s, want %s", newDataSet.Fees.Total, wantFees.Total)
	}
	if newDataSet.Lockup.LifecycleLockup.Cmp(priceList.Lockups.LifecycleReserveTarget) != 0 {
		t.Errorf("new dataset lifecycle lockup: got %s, want %s", newDataSet.Lockup.LifecycleLockup, priceList.Lockups.LifecycleReserveTarget)
	}

	existingOpts := existingUploadCostOptions(bi(chain.TiB))
	existingDataSet, err := svc.GetUploadCosts(context.Background(), common.Address{}, []uint64{1024}, existingOpts)
	if err != nil {
		t.Fatalf("existing dataset GetUploadCosts: %v", err)
	}
	wantExistingFees, err := CalculateUploadFees(priceList, false, []uint64{1024})
	if err != nil {
		t.Fatal(err)
	}
	if existingDataSet.Fees.Total.Cmp(wantExistingFees.Total) != 0 {
		t.Errorf("existing dataset fees: got %s, want %s", existingDataSet.Fees.Total, wantExistingFees.Total)
	}
	if existingDataSet.Lockup.LifecycleLockup.Sign() != 0 {
		t.Errorf("existing dataset lifecycle lockup: got %s, want 0", existingDataSet.Lockup.LifecycleLockup)
	}
}

func TestGetUploadCosts_NilOpts_RejectsMissingState(t *testing.T) {
	svc := buildSvc(t,
		&mockWS{},
		&mockPay{
			account:  &payments.AccountState{Funds: usdfc(1_000_000), LockupCurrent: new(big.Int), LockupRate: new(big.Int)},
			approval: maxApproval(),
		})

	got, err := svc.GetUploadCosts(context.Background(), common.Address{}, []uint64{1024}, nil)
	if got != nil || !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("GetUploadCosts = (%v, %v), want ErrInvalidArgument", got, err)
	}
}

func TestGetUploadCosts_RejectsTerminatedDataSetBeforeBackendReads(t *testing.T) {
	backend := forbiddenCostBackend{t}
	svc := buildSvc(t, backend, backend)
	svc.caller = backend
	opts := existingUploadCostOptions(new(big.Int))
	endEpoch := types.Epoch(1234)
	opts.PDPEndEpoch = &endEpoch

	got, err := svc.GetUploadCosts(context.Background(), common.Address{}, []uint64{1024}, opts)
	if got != nil {
		t.Fatalf("GetUploadCosts returned costs: %+v", got)
	}
	var terminated *DataSetServiceTerminatedError
	if !errors.As(err, &terminated) || terminated.PDPEndEpoch != endEpoch {
		t.Fatalf("GetUploadCosts error=%v want DataSetServiceTerminatedError{%d}", err, endEpoch)
	}
	if errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("terminated error must not match ErrInvalidArgument: %v", err)
	}
}

func TestGetUploadCosts_DepositExcludesFeesButIncludesReserveReplenishment(t *testing.T) {
	priceList := &warmstorage.PriceList{
		Fees: warmstorage.PriceListFees{
			CreateDataSetFee:     bi(20),
			AddPiecesBaseFee:     bi(7),
			AddPiecesPerPieceFee: bi(3),
		},
		Lockups: warmstorage.PriceListLockups{
			LifecycleReserveTarget: bi(100),
			ReplenishThreshold:     bi(10),
			DefaultLockupPeriod:    bi(DefaultLockupPeriod),
		},
	}
	svc := buildSvc(t, &mockWS{priceList: priceList}, &mockPay{
		account:  &payments.AccountState{Funds: new(big.Int), LockupCurrent: new(big.Int), LockupRate: new(big.Int)},
		approval: maxApproval(),
	})
	zeroBuffer := int64(0)

	newDataSet, err := svc.GetUploadCosts(context.Background(), common.Address{}, []uint64{1024}, &UploadCostOptions{
		IsNewDataSet: true,
		BufferEpochs: &zeroBuffer,
	})
	if err != nil {
		t.Fatal(err)
	}
	assertBigIntEquals(t, "new fees", newDataSet.Fees.Total, bi(30))
	assertBigIntEquals(t, "new reserve replenishment", newDataSet.Lockup.ReserveReplenishment, new(big.Int))
	assertBigIntEquals(t, "new deposit", newDataSet.DepositNeeded, bi(100))

	endEpoch := types.Epoch(0)
	existingDataSet, err := svc.GetUploadCosts(context.Background(), common.Address{}, []uint64{1024}, &UploadCostOptions{
		CurrentDataSetLeafCount:        new(big.Int),
		CurrentLifecycleReserveBalance: bi(19),
		PendingOneTimePayments:         bi(0),
		PDPEndEpoch:                    &endEpoch,
		Pricing:                        railPricing(0, DefaultLockupPeriod),
		BufferEpochs:                   &zeroBuffer,
	})
	if err != nil {
		t.Fatal(err)
	}
	assertBigIntEquals(t, "existing fees", existingDataSet.Fees.Total, bi(10))
	assertBigIntEquals(t, "existing reserve replenishment", existingDataSet.Lockup.ReserveReplenishment, bi(91))
	assertBigIntEquals(t, "existing deposit", existingDataSet.DepositNeeded, bi(91))
}

func TestCostServices_ReturnAccountUsedForDeposit(t *testing.T) {
	const epoch = 1000
	endEpoch := types.Epoch(0)
	existing := MultiContextRef{
		CurrentDataSetLeafCount:        bi(1 << 20),
		CurrentLifecycleReserveBalance: usdfcFrac(4),
		PendingOneTimePayments:         bi(0),
		PDPEndEpoch:                    &endEpoch,
		Pricing:                        railPricing(0, DefaultLockupPeriod),
	}
	for _, tc := range []struct {
		name          string
		account       *payments.AccountState
		wantAvailable *big.Int
		wantDebt      *big.Int
	}{
		{
			name:          "idle",
			account:       &payments.AccountState{Funds: usdfc(10), LockupCurrent: usdfc(5), LockupRate: new(big.Int), LockupLastSettledAt: new(big.Int)},
			wantAvailable: usdfc(5),
			wantDebt:      new(big.Int),
		},
		{
			name:          "spending",
			account:       &payments.AccountState{Funds: usdfc(10), LockupCurrent: usdfc(2), LockupRate: bi(7), LockupLastSettledAt: bi(900)},
			wantAvailable: new(big.Int).Sub(usdfc(8), bi(700)),
			wantDebt:      new(big.Int),
		},
		{
			name:          "in deficit",
			account:       &payments.AccountState{Funds: bi(500), LockupCurrent: bi(400), LockupRate: bi(7), LockupLastSettledAt: bi(900)},
			wantAvailable: new(big.Int),
			wantDebt:      bi(600),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, err := New(Options{
				Chain:       chain.Calibration,
				WarmStorage: &mockWS{},
				Payments:    &mockPay{account: tc.account, approval: maxApproval()},
				Caller:      &mockCaller{blockNumber: epoch},
			})
			if err != nil {
				t.Fatal(err)
			}
			wantRunway := tc.account.ResolveAt(bi(epoch)).RunwayInEpochs
			check := func(label string, got AccountSnapshot, lockup AdditionalLockup, deposit *big.Int, singleNew bool, bufferEpochs int64) {
				t.Helper()
				assertBigIntEquals(t, label+" available funds", got.AvailableFunds, tc.wantAvailable)
				assertBigIntEquals(t, label+" debt", got.Debt, tc.wantDebt)
				assertBigIntEquals(t, label+" runway", got.RunwayInEpochs, wantRunway)
				assertBigIntEquals(t, label+" deposit", deposit, CalculateDepositNeeded(DepositCalculation{
					AdditionalLockup:  lockup.Total,
					RateDelta:         lockup.RateDeltaPerEpoch,
					CurrentLockupRate: tc.account.LockupRate,
					Debt:              got.Debt,
					AvailableFunds:    got.AvailableFunds,
					BufferEpochs:      bufferEpochs,
					IsNewDataSet:      singleNew,
				}))
			}

			single, err := svc.GetUploadCosts(context.Background(), common.Address{}, []uint64{1024}, &UploadCostOptions{IsNewDataSet: true})
			if err != nil {
				t.Fatal(err)
			}
			check("single", single.Account, single.Lockup, single.DepositNeeded, true, DefaultBufferEpochs)

			multi, err := svc.CalculateMultiContextCosts(
				context.Background(), common.Address{}, []uint64{1024}, []MultiContextRef{{IsNewDataSet: true}, existing}, nil,
			)
			if err != nil {
				t.Fatal(err)
			}
			check("multi", multi.Account, multi.Lockup, multi.DepositNeeded, false, DefaultMultiContextBufferEpochs)
		})
	}
}

func TestGetUploadCosts_BufferEpochOptions(t *testing.T) {
	account := &payments.AccountState{
		Funds:         new(big.Int),
		LockupCurrent: new(big.Int),
		LockupRate:    bi(100),
	}
	svc := buildSvc(t,
		&mockWS{priceList: defaultPriceList()},
		&mockPay{account: account, approval: maxApproval()})

	withoutBufferOpts := existingUploadCostOptions(new(big.Int))
	withoutBufferOpts.BufferEpochs = new(int64(0))
	withoutBuffer, err := svc.GetUploadCosts(
		context.Background(), common.Address{}, []uint64{1024},
		withoutBufferOpts,
	)
	if err != nil {
		t.Fatalf("GetUploadCosts without buffer: %v", err)
	}

	tests := []struct {
		name         string
		bufferEpochs *int64
		wantEpochs   int64
	}{
		{name: "default", wantEpochs: DefaultBufferEpochs},
		{name: "explicit zero", bufferEpochs: new(int64(0))},
		{name: "positive", bufferEpochs: new(int64(9)), wantEpochs: 9},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := existingUploadCostOptions(new(big.Int))
			opts.BufferEpochs = tt.bufferEpochs
			got, err := svc.GetUploadCosts(
				context.Background(), common.Address{}, []uint64{1024},
				opts,
			)
			if err != nil {
				t.Fatalf("GetUploadCosts: %v", err)
			}

			combinedRate := new(big.Int).Add(account.LockupRate, got.Lockup.RateDeltaPerEpoch)
			wantDelta := new(big.Int).Mul(combinedRate, big.NewInt(tt.wantEpochs))
			gotDelta := new(big.Int).Sub(got.DepositNeeded, withoutBuffer.DepositNeeded)
			if gotDelta.Cmp(wantDelta) != 0 {
				t.Fatalf("buffer deposit delta=%s want %s", gotDelta, wantDelta)
			}
		})
	}
}

func TestCostServicesRejectNegativeBufferEpochsBeforeBackendReads(t *testing.T) {
	backendErr := errors.New("backend must not be called")
	svc := buildSvc(t,
		&mockWS{priceListErr: backendErr},
		&mockPayErr{err: backendErr})
	svc.caller = &mockCaller{blockErr: backendErr}
	negative := new(int64(-1))

	tests := []struct {
		name string
		call func() error
	}{
		{
			name: "GetUploadCosts",
			call: func() error {
				_, err := svc.GetUploadCosts(
					context.Background(), common.Address{}, []uint64{1024},
					&UploadCostOptions{CurrentDataSetLeafCount: new(big.Int), BufferEpochs: negative},
				)
				return err
			},
		},
		{
			name: "CalculateMultiContextCosts",
			call: func() error {
				_, err := svc.CalculateMultiContextCosts(
					context.Background(), common.Address{}, []uint64{1024},
					[]MultiContextRef{{CurrentDataSetLeafCount: new(big.Int)}}, &UploadCostOptions{CurrentDataSetLeafCount: new(big.Int), BufferEpochs: negative},
				)
				return err
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.call()
			if !errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("error=%v want ErrInvalidArgument", err)
			}
			if errors.Is(err, backendErr) {
				t.Fatalf("error=%v unexpectedly includes backend error", err)
			}
		})
	}
}

func TestGetUploadCosts_RejectsMissingReaderResults(t *testing.T) {
	for _, method := range []string{"GetPriceList", "AccountInfo", "ServiceApproval"} {
		t.Run(method, func(t *testing.T) {
			ws := &mockWS{}
			pay := &mockPay{account: &payments.AccountState{}, approval: maxApproval()}
			switch method {
			case "GetPriceList":
				ws.nilPriceListResult = true
			case "AccountInfo":
				pay.account = nil
			case "ServiceApproval":
				pay.approval = nil
			}
			svc := buildSvc(t, ws, pay)
			got, err := svc.GetUploadCosts(context.Background(), common.Address{}, []uint64{1024}, existingUploadCostOptions(new(big.Int)))
			if got != nil || err == nil {
				t.Fatalf("GetUploadCosts = %v, %v; want nil estimate and error", got, err)
			}
			if !strings.Contains(err.Error(), method) || errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("error = %v; want %s context without ErrInvalidArgument", err, method)
			}
		})
	}
}

func TestCostServices_AcceptZeroValuePriceList(t *testing.T) {
	svc := buildSvc(t, &mockWS{priceList: &warmstorage.PriceList{}}, &mockPay{
		account:  &payments.AccountState{},
		approval: &payments.OperatorApproval{},
	})
	single, err := svc.GetUploadCosts(context.Background(), common.Address{}, []uint64{1024}, &UploadCostOptions{IsNewDataSet: true})
	if err != nil {
		t.Fatalf("GetUploadCosts: %v", err)
	}
	multi, err := svc.CalculateMultiContextCosts(context.Background(), common.Address{}, []uint64{1024}, []MultiContextRef{{IsNewDataSet: true}}, nil)
	if err != nil {
		t.Fatalf("CalculateMultiContextCosts: %v", err)
	}
	if single.Rate.RatePerMonth.Sign() != 0 || single.Fees.Total.Sign() != 0 ||
		multi.RatePerMonth.Sign() != 0 || multi.Fees.Total.Sign() != 0 {
		t.Fatalf("zero price produced non-zero rates or fees: single=%+v multi=%+v", single, multi)
	}
}

func TestAdditionalLockup_OnlyExposesCurrentFields(t *testing.T) {
	typ := reflect.TypeFor[AdditionalLockup]()
	got := make([]string, typ.NumField())
	for i := range typ.NumField() {
		got[i] = typ.Field(i).Name
	}
	want := []string{
		"RateDeltaPerEpoch",
		"StreamingLockup",
		"LifecycleLockup",
		"ReserveReplenishment",
		"CDNLockup",
		"CacheMissLockup",
		"Total",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("AdditionalLockup fields=%v want %v", got, want)
	}
}

func TestUploadCostOptions_OnlyExposeCurrentFields(t *testing.T) {
	typ := reflect.TypeFor[UploadCostOptions]()
	got := make([]string, typ.NumField())
	for i := range typ.NumField() {
		got[i] = typ.Field(i).Name
	}
	want := []string{
		"ExtraRunwayEpochs",
		"BufferEpochs",
		"EnableCDN",
		"IsNewDataSet",
		"CurrentDataSetLeafCount",
		"CurrentLifecycleReserveBalance",
		"PendingOneTimePayments",
		"PDPEndEpoch",
		"Pricing",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("UploadCostOptions fields=%v want %v", got, want)
	}
}

func TestCurrentEpochPrefersCallerBlockNumber(t *testing.T) {
	svc := buildSvc(t,
		&mockWS{},
		&mockPay{account: &payments.AccountState{}, approval: &payments.OperatorApproval{}})

	svc.caller = &mockCaller{blockNumber: 1234}

	got, err := svc.currentEpoch(context.Background())
	if err != nil {
		t.Fatalf("currentEpoch: %v", err)
	}

	if got.Cmp(big.NewInt(1234)) != 0 {
		t.Fatalf("currentEpoch = %s, want 1234", got)
	}
}

func TestCurrentEpochErrorsWhenBlockNumberFails(t *testing.T) {
	svc := buildSvc(t,
		&mockWS{},
		&mockPay{account: &payments.AccountState{}, approval: &payments.OperatorApproval{}})

	svc.caller = &mockCaller{blockErr: errors.New("rpc down")}

	_, err := svc.currentEpoch(context.Background())
	if err == nil {
		t.Fatal("expected BlockNumber error")
	}
}

func TestCostServices_PreserveReaderErrors(t *testing.T) {
	for _, entry := range []string{"single", "multi"} {
		t.Run(entry, func(t *testing.T) {
			priceErr := errors.New("price RPC unavailable")
			payErr := errors.New("payment RPC unavailable")
			svc := buildSvc(t, &mockWS{priceListErr: priceErr}, &mockPay{
				account:    &payments.AccountState{},
				accountErr: payErr,
			})
			var err error
			if entry == "single" {
				var got *UploadCosts
				got, err = svc.GetUploadCosts(context.Background(), common.Address{}, []uint64{1024}, &UploadCostOptions{IsNewDataSet: true})
				if got != nil {
					t.Fatalf("GetUploadCosts returned partial estimate: %+v", got)
				}
			} else {
				var got *MultiContextCosts
				got, err = svc.CalculateMultiContextCosts(context.Background(), common.Address{}, []uint64{1024}, []MultiContextRef{{IsNewDataSet: true}}, nil)
				if got != nil {
					t.Fatalf("CalculateMultiContextCosts returned partial estimate: %+v", got)
				}
			}
			if !errors.Is(err, priceErr) || !errors.Is(err, payErr) {
				t.Fatalf("error = %v; want both reader causes", err)
			}
			if !strings.Contains(err.Error(), "ServiceApproval") || errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("error = %v; want missing approval context without ErrInvalidArgument", err)
			}
		})
	}
}

// --- New validation ---

func TestNew_NilWarmStorage(t *testing.T) {
	for name, value := range map[string]WarmStorageReader{"nil": nil, "typed nil": (*mockWS)(nil)} {
		t.Run(name, func(t *testing.T) {
			svc, err := New(Options{
				Chain:       chain.Calibration,
				WarmStorage: value,
				Payments:    &mockPay{},
				Caller:      &mockCaller{},
			})
			if svc != nil || !errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("New = %v, %v; want nil service and ErrInvalidArgument", svc, err)
			}
		})
	}
}

func TestNew_NilPayments(t *testing.T) {
	for name, value := range map[string]PaymentsReader{"nil": nil, "typed nil": (*mockPay)(nil)} {
		t.Run(name, func(t *testing.T) {
			svc, err := New(Options{
				Chain:       chain.Calibration,
				WarmStorage: &mockWS{},
				Payments:    value,
				Caller:      &mockCaller{},
			})
			if svc != nil || !errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("New = %v, %v; want nil service and ErrInvalidArgument", svc, err)
			}
		})
	}
}

func TestNew_NilCaller(t *testing.T) {
	for name, value := range map[string]ContractCaller{"nil": nil, "typed nil": (*mockCaller)(nil)} {
		t.Run(name, func(t *testing.T) {
			svc, err := New(Options{
				Chain:       chain.Calibration,
				WarmStorage: &mockWS{},
				Payments:    &mockPay{},
				Caller:      value,
			})
			if svc != nil || !errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("New = %v, %v; want nil service and ErrInvalidArgument", svc, err)
			}
		})
	}
}

func TestNew_LoggerViaOptions(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc, err := New(Options{
		Chain:       chain.Calibration,
		WarmStorage: &mockWS{},
		Payments:    &mockPay{},
		Caller:      &mockCaller{},
		Logger:      logger,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if svc.logger != logger {
		t.Error("expected logger to be set")
	}
}

func TestNew_ExplicitAddressesWithoutChain(t *testing.T) {
	token := common.HexToAddress("0x1001")
	operator := common.HexToAddress("0x1002")
	svc, err := New(Options{
		USDFCTokenAddress:  token,
		WarmStorageAddress: operator,
		WarmStorage:        &mockWS{},
		Payments:           &mockPay{},
		Caller:             &mockCaller{},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if svc.usdfc != token || svc.fwss != operator {
		t.Errorf("usdfc = %s, fwss = %s; want %s, %s", svc.usdfc, svc.fwss, token, operator)
	}
}

func TestNew_UnsupportedChain(t *testing.T) {
	for _, c := range []chain.Chain{0, 255} {
		_, err := New(Options{
			Chain:       c,
			WarmStorage: &mockWS{},
			Payments:    &mockPay{},
			Caller:      &mockCaller{},
		})
		if !errors.Is(err, chain.ErrUnknownChain) {
			t.Errorf("New with %v: expected wrapped ErrUnknownChain, got %v", c, err)
		}
	}
}
