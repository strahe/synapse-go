package payments

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	filpaybind "github.com/strahe/synapse-go/internal/contracts/filpay"
	sdktypes "github.com/strahe/synapse-go/types"
)

// ------------------------------------------------------------------
// GetRail / GetRailsAsPayee
// ------------------------------------------------------------------

func TestGetRail_HappyPath(t *testing.T) {
	s, mb := newTestService(t)
	mb.setFilPayReply(t, filPayAddr, "getRail", filpaybind.FilecoinPayV1RailView{
		Token:               tokenAddr,
		From:                otherAddr,
		To:                  operatorAddr,
		Operator:            operatorAddr,
		Validator:           common.Address{},
		PaymentRate:         big.NewInt(1),
		LockupPeriod:        big.NewInt(10),
		LockupFixed:         big.NewInt(0),
		SettledUpTo:         big.NewInt(0),
		EndEpoch:            big.NewInt(0),
		CommissionRateBps:   big.NewInt(0),
		ServiceFeeRecipient: common.Address{},
	})

	view, err := s.GetRail(context.Background(), sdktypes.NewBigInt(7))
	if err != nil {
		t.Fatalf("GetRail: %v", err)
	}
	if view.Token != tokenAddr || view.From != otherAddr {
		t.Fatalf("decoded rail mismatch: %+v", view)
	}
	if view.PaymentRate.Cmp(big.NewInt(1)) != 0 {
		t.Fatalf("PaymentRate = %s, want 1", view.PaymentRate)
	}
}

func TestGetRail_InvalidRailID(t *testing.T) {
	s, _ := newTestService(t)
	if _, err := s.GetRail(context.Background(), sdktypes.NewBigInt(0)); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("GetRail(0) err=%v, want ErrInvalidArgument", err)
	}
}

func TestGetRailsAsPayee_PaginatesAndUnpacks(t *testing.T) {
	s, mb := newTestService(t)
	mb.setFilPayReply(t, filPayAddr, "getRailsForPayeeAndToken", []filpaybind.FilecoinPayV1RailInfo{
		{RailId: big.NewInt(1), IsTerminated: false, EndEpoch: big.NewInt(0)},
		{RailId: big.NewInt(2), IsTerminated: true, EndEpoch: big.NewInt(99)},
	}, big.NewInt(5), big.NewInt(20))

	page, err := s.GetRailsAsPayee(context.Background(), operatorAddr, tokenAddr,
		sdktypes.ListOptions{Offset: 2, Limit: 10})
	if err != nil {
		t.Fatalf("GetRailsAsPayee: %v", err)
	}
	if len(page.Rails) != 2 || page.Total.Cmp(big.NewInt(20)) != 0 {
		t.Fatalf("page decode: %+v", page)
	}
	if !page.Rails[1].IsTerminated || page.Rails[1].EndEpoch.Cmp(big.NewInt(99)) != 0 {
		t.Fatalf("rail[1] = %+v", page.Rails[1])
	}

	mth := mb.filPayABI.Methods["getRailsForPayeeAndToken"]
	args, err := mth.Inputs.Unpack(mb.lastIn[filPayAddr.Hex()+":getRailsForPayeeAndToken"][4:])
	if err != nil {
		t.Fatalf("unpack args: %v", err)
	}
	if args[2].(*big.Int).Cmp(big.NewInt(2)) != 0 || args[3].(*big.Int).Cmp(big.NewInt(10)) != 0 {
		t.Fatalf("offset/limit args = %v", args[2:])
	}
}

// ------------------------------------------------------------------
// Settle / SettleTerminatedRail
// ------------------------------------------------------------------

func assertSettlementCall(t *testing.T, mb *mockBackend, method string, args ...any) {
	t.Helper()
	want, err := mb.filPayABI.Pack(method, args...)
	if err != nil {
		t.Fatal(err)
	}
	if len(mb.sent) != 1 {
		t.Fatalf("sent %d transactions, want 1", len(mb.sent))
	}
	if got := mb.sent[0].Data(); !bytes.Equal(got, want) {
		t.Fatalf("calldata = %x, want %s %x", got, method, want)
	}
}

func TestSettle_HappyPath(t *testing.T) {
	s, mb := newTestService(t)
	if _, err := s.Settle(t.Context(), sdktypes.NewBigInt(7), big.NewInt(100)); err != nil {
		t.Fatalf("Settle: %v", err)
	}
	assertSettlementCall(t, mb, "settleRail", big.NewInt(7), big.NewInt(100))
}

func TestSettle_InvalidRailID(t *testing.T) {
	s, _ := newTestService(t)
	if _, err := s.Settle(context.Background(), sdktypes.NewBigInt(0), nil); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("Settle(0) err=%v, want ErrInvalidArgument", err)
	}
}

func TestSettle_DefaultUntilEpochUsesBlockNumber(t *testing.T) {
	for _, tt := range []struct {
		name  string
		epoch *big.Int
	}{
		{name: "nil"},
		{name: "zero", epoch: new(big.Int)},
		{name: "negative", epoch: big.NewInt(-1)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, mb := newTestService(t)
			if _, err := s.Settle(context.Background(), sdktypes.NewBigInt(1), tt.epoch); err != nil {
				t.Fatalf("Settle default epoch: %v", err)
			}
			assertSettlementCall(t, mb, "settleRail", big.NewInt(1), big.NewInt(10))
		})
	}
}

func TestSettleTerminatedRail_HappyAndInvalid(t *testing.T) {
	s, mb := newTestService(t)
	if _, err := s.SettleTerminatedRail(context.Background(), sdktypes.NewBigInt(7)); err != nil {
		t.Fatalf("SettleTerminatedRail: %v", err)
	}
	assertSettlementCall(t, mb, "settleTerminatedRailWithoutValidation", big.NewInt(7))
	if _, err := s.SettleTerminatedRail(context.Background(), sdktypes.NewBigInt(0)); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("SettleTerminatedRail(0) err=%v, want ErrInvalidArgument", err)
	}
}

// ------------------------------------------------------------------
// GetSettlementAmounts (eth_call simulating settleRail)
// ------------------------------------------------------------------

func TestGetSettlementAmounts_DecodesTuple(t *testing.T) {
	s, mb := newTestService(t)
	// settleRail is a state-changing method but the SDK simulates it via
	// eth_call + static ABI; we must seed a reply under that method name.
	mb.setFilPayReply(t, filPayAddr, "settleRail",
		big.NewInt(100), big.NewInt(90), big.NewInt(5), big.NewInt(5),
		big.NewInt(50), "ok",
	)
	res, err := s.GetSettlementAmounts(context.Background(), sdktypes.NewBigInt(3), big.NewInt(50))
	if err != nil {
		t.Fatalf("GetSettlementAmounts: %v", err)
	}
	if res.TotalSettledAmount.Cmp(big.NewInt(100)) != 0 || res.Note != "ok" {
		t.Fatalf("decoded = %+v", res)
	}
	if res.TotalNetPayeeAmount.Cmp(big.NewInt(90)) != 0 {
		t.Fatalf("netPayee = %s", res.TotalNetPayeeAmount)
	}
}

func TestReadsDoNotSetCallFrom(t *testing.T) {
	s, mb := newTestService(t)
	if s.Account() == (common.Address{}) {
		t.Fatal("test service has no signer account")
	}
	mb.rejectNonZeroCallFrom = true
	mb.setFilPayReply(t, filPayAddr, "accounts",
		big.NewInt(1000), big.NewInt(200), big.NewInt(5), big.NewInt(42))
	mb.setFilPayReply(t, filPayAddr, "getAccountInfoIfSettled",
		big.NewInt(0), big.NewInt(1000), big.NewInt(123), big.NewInt(5))
	mb.setFilPayReply(t, filPayAddr, "settleRail",
		big.NewInt(100), big.NewInt(90), big.NewInt(5), big.NewInt(5),
		big.NewInt(50), "ok",
	)

	if _, err := s.AccountInfo(context.Background(), tokenAddr, s.Account()); err != nil {
		t.Fatalf("AccountInfo: %v", err)
	}
	if _, err := s.GetSettlementAmounts(context.Background(), sdktypes.NewBigInt(3), big.NewInt(50)); err != nil {
		t.Fatalf("GetSettlementAmounts: %v", err)
	}
}

func TestGetSettlementAmounts_InvalidRailID(t *testing.T) {
	s, _ := newTestService(t)
	if _, err := s.GetSettlementAmounts(context.Background(), sdktypes.NewBigInt(0), nil); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("GetSettlementAmounts(0) err=%v, want ErrInvalidArgument", err)
	}
}

// ------------------------------------------------------------------
// isFwssMaxApproved
// ------------------------------------------------------------------

func TestIsFwssMaxApproved_AllApproved(t *testing.T) {
	s, mb := newTestService(t)
	s.warmStorage = operatorAddr
	s.usdfcToken = tokenAddr
	lockupPeriod := defaultApprovalLockupPeriod()
	mb.setFilPayReply(t, filPayAddr, "operatorApprovals",
		true, maxUint256, maxUint256, big.NewInt(0), big.NewInt(0), lockupPeriod,
	)
	ok, err := s.isFwssMaxApproved(context.Background(), lockupPeriod)
	if err != nil {
		t.Fatalf("isFwssMaxApproved: %v", err)
	}
	if !ok {
		t.Fatal("expected true for fully-max approval")
	}
}

func TestIsFwssMaxApproved_Unapproved(t *testing.T) {
	s, mb := newTestService(t)
	s.warmStorage = operatorAddr
	s.usdfcToken = tokenAddr
	lockupPeriod := defaultApprovalLockupPeriod()
	mb.setFilPayReply(t, filPayAddr, "operatorApprovals",
		false, maxUint256, maxUint256, big.NewInt(0), big.NewInt(0), lockupPeriod,
	)
	ok, err := s.isFwssMaxApproved(context.Background(), lockupPeriod)
	if err != nil {
		t.Fatalf("isFwssMaxApproved: %v", err)
	}
	if ok {
		t.Fatal("expected false when IsApproved=false")
	}
}

func TestIsFwssMaxApproved_RateTooLow(t *testing.T) {
	s, mb := newTestService(t)
	s.warmStorage = operatorAddr
	s.usdfcToken = tokenAddr
	lockupPeriod := defaultApprovalLockupPeriod()
	mb.setFilPayReply(t, filPayAddr, "operatorApprovals",
		true, big.NewInt(1), maxUint256, big.NewInt(0), big.NewInt(0), lockupPeriod,
	)
	ok, err := s.isFwssMaxApproved(context.Background(), lockupPeriod)
	if err != nil {
		t.Fatalf("isFwssMaxApproved: %v", err)
	}
	if ok {
		t.Fatal("expected false when RateAllowance < maxUint256")
	}
}

// TestIsFwssMaxApproved_LockupTooLow covers the LockupAllowance < halfMax
// branch in isFwssMaxApproved (payments/fund.go:146).
func TestIsFwssMaxApproved_LockupTooLow(t *testing.T) {
	s, mb := newTestService(t)
	s.warmStorage = operatorAddr
	s.usdfcToken = tokenAddr
	lockupPeriod := defaultApprovalLockupPeriod()
	mb.setFilPayReply(t, filPayAddr, "operatorApprovals",
		true, maxUint256, big.NewInt(1), big.NewInt(0), big.NewInt(0), lockupPeriod,
	)
	ok, err := s.isFwssMaxApproved(context.Background(), lockupPeriod)
	if err != nil {
		t.Fatalf("isFwssMaxApproved: %v", err)
	}
	if ok {
		t.Fatal("expected false when LockupAllowance < halfMax")
	}
}

// TestIsFwssMaxApproved_MaxLockupPeriodTooShort covers the
// MaxLockupPeriod shorter than the requested period branch.
func TestIsFwssMaxApproved_MaxLockupPeriodTooShort(t *testing.T) {
	s, mb := newTestService(t)
	s.warmStorage = operatorAddr
	s.usdfcToken = tokenAddr
	lockupPeriod := defaultApprovalLockupPeriod()
	mb.setFilPayReply(t, filPayAddr, "operatorApprovals",
		true, maxUint256, maxUint256, big.NewInt(0), big.NewInt(0), big.NewInt(0),
	)
	ok, err := s.isFwssMaxApproved(context.Background(), lockupPeriod)
	if err != nil {
		t.Fatalf("isFwssMaxApproved: %v", err)
	}
	if ok {
		t.Fatal("expected false when MaxLockupPeriod is shorter than requested")
	}
}

// ------------------------------------------------------------------
// DepositWithPermit (full ERC-2612 signing path)
// ------------------------------------------------------------------

func TestDepositWithPermit_HappyPath(t *testing.T) {
	for _, explicitOwner := range []bool{false, true} {
		t.Run(fmt.Sprintf("explicit owner=%t", explicitOwner), func(t *testing.T) {
			s, mb := newTestService(t)
			seedPermitInputs(t, mb)
			mb.receiptFn = func(context.Context, common.Hash) (*types.Receipt, error) {
				return successfulReceipt(), nil
			}
			to := common.Address{}
			if explicitOwner {
				to = s.Account()
			}
			_, err := s.DepositWithPermit(context.Background(), tokenAddr, to,
				big.NewInt(1_000), nil, WithSkipPrecheck(), WithWait(time.Second))
			if err != nil {
				t.Fatalf("DepositWithPermit: %v", err)
			}
			if len(mb.sent) != 1 {
				t.Fatalf("sent = %d, want 1", len(mb.sent))
			}
			args, err := mb.filPayABI.Methods["depositWithPermit"].Inputs.Unpack(mb.sent[0].Data()[4:])
			if err != nil {
				t.Fatal(err)
			}
			if args[1].(common.Address) != s.Account() {
				t.Fatalf("recipient = %s, want %s", args[1], s.Account())
			}
		})
	}
}

func TestDepositWithPermit_InvalidInputs(t *testing.T) {
	s, _ := newTestService(t)
	if _, err := s.DepositWithPermit(context.Background(), common.Address{}, common.Address{}, big.NewInt(1), nil); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("zero token err=%v, want ErrInvalidArgument", err)
	}
	if _, err := s.DepositWithPermit(context.Background(), tokenAddr, common.Address{}, big.NewInt(0), nil); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("zero amount err=%v, want ErrInvalidArgument", err)
	}
	if _, err := s.DepositWithPermit(context.Background(), tokenAddr, common.Address{}, nil, nil); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("nil amount err=%v, want ErrInvalidArgument", err)
	}
}

func TestDepositWithPermitAndApproveOperator_ZeroOperatorRejected(t *testing.T) {
	s, _ := newTestService(t)
	_, err := s.DepositWithPermitAndApproveOperator(
		context.Background(), tokenAddr, common.Address{},
		big.NewInt(1), nil,
		common.Address{},
		big.NewInt(0), big.NewInt(0), big.NewInt(0),
	)
	if !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("zero operator err=%v, want ErrInvalidArgument", err)
	}
}

func TestDepositWithPermitAndApproveOperator_HappyPath(t *testing.T) {
	for _, explicitOwner := range []bool{false, true} {
		t.Run(fmt.Sprintf("explicit owner=%t", explicitOwner), func(t *testing.T) {
			s, mb := newTestService(t)
			seedPermitInputs(t, mb)
			mb.receiptFn = func(context.Context, common.Hash) (*types.Receipt, error) {
				return successfulReceipt(), nil
			}
			to := common.Address{}
			if explicitOwner {
				to = s.Account()
			}
			amount := big.NewInt(1_000)
			rate := big.NewInt(42)
			lockup := big.NewInt(43)
			maxPeriod := big.NewInt(44)
			_, err := s.DepositWithPermitAndApproveOperator(context.Background(), tokenAddr,
				to, amount, nil, operatorAddr, rate, lockup, maxPeriod,
				WithSkipPrecheck(), WithWait(time.Second))
			if err != nil {
				t.Fatalf("DepositWithPermitAndApproveOperator: %v", err)
			}
			if len(mb.sent) != 1 {
				t.Fatalf("sent = %d, want 1", len(mb.sent))
			}
			args, err := mb.filPayABI.Methods["depositWithPermitAndApproveOperator"].Inputs.Unpack(mb.sent[0].Data()[4:])
			if err != nil {
				t.Fatalf("unpack depositWithPermitAndApproveOperator: %v", err)
			}
			if args[0].(common.Address) != tokenAddr {
				t.Errorf("token arg = %s, want %s", args[0], tokenAddr)
			}
			if args[1].(common.Address) != s.Account() {
				t.Errorf("recipient arg = %s, want %s", args[1], s.Account())
			}
			if got := args[2].(*big.Int); got.Cmp(amount) != 0 {
				t.Errorf("amount arg = %s, want %s", got, amount)
			}
			if args[7].(common.Address) != operatorAddr {
				t.Errorf("operator arg = %s, want %s", args[7], operatorAddr)
			}
			if got := args[8].(*big.Int); got.Cmp(rate) != 0 {
				t.Errorf("rateAllowance arg = %s, want %s", got, rate)
			}
			if got := args[9].(*big.Int); got.Cmp(lockup) != 0 {
				t.Errorf("lockupAllowance arg = %s, want %s", got, lockup)
			}
			if got := args[10].(*big.Int); got.Cmp(maxPeriod) != 0 {
				t.Errorf("maxLockupPeriod arg = %s, want %s", got, maxPeriod)
			}
		})
	}
}

func TestValidatePositive(t *testing.T) {
	if err := validatePositive("x", nil); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("nil err=%v, want ErrInvalidArgument", err)
	}
	if err := validatePositive("x", big.NewInt(0)); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("zero err=%v, want ErrInvalidArgument", err)
	}
	if err := validatePositive("x", big.NewInt(-1)); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("negative err=%v, want ErrInvalidArgument", err)
	}
	if err := validatePositive("x", big.NewInt(1)); err != nil {
		t.Fatalf("positive err=%v, want nil", err)
	}
}
