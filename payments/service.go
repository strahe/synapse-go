package payments

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	iabi "github.com/strahe/synapse-go/internal/abi"
	"github.com/strahe/synapse-go/internal/contracts/erc20"
	"github.com/strahe/synapse-go/internal/contracts/filpay"
	"github.com/strahe/synapse-go/internal/ifaceutil"
	"github.com/strahe/synapse-go/internal/txutil"
	"github.com/strahe/synapse-go/signer"
	sdktypes "github.com/strahe/synapse-go/types"
)

// Backend provides the Ethereum RPC methods used by Service. The root Client
// supplies its configured Ethereum client.
type Backend interface {
	bind.ContractBackend
	BalanceAt(ctx context.Context, account common.Address, blockNumber *big.Int) (*big.Int, error)
	TransactionReceipt(ctx context.Context, txHash common.Hash) (*types.Receipt, error)
	BlockNumber(ctx context.Context) (uint64, error)
}

// NonceManager serializes transaction-nonce acquisition for one signing
// address. The root Client supplies a shared coordinator. On success, Acquire
// must return the next pending nonce and a non-nil, idempotent release function.
// Callers may invoke release more than once, but must invoke it after
// broadcasting or abandoning the transaction.
type NonceManager interface {
	Acquire(ctx context.Context) (nonce uint64, release func(), err error)
}

// ApprovalLockupPeriodReader returns the maximum lockup period Fund should
// grant to the WarmStorage operator. The root Client supplies a WarmStorage
// adapter.
type ApprovalLockupPeriodReader interface {
	ApprovalLockupPeriod(ctx context.Context) (*big.Int, error)
}

// Service provides read and write access to the Filecoin Pay contract
// plus convenience wrappers around ERC20 allowance management.
//
// It is safe for concurrent use. All state-changing calls return a
// [sdktypes.WriteResult] whose Receipt is only populated when WithWait is
// supplied.
type Service struct {
	backend           Backend
	chainID           sdktypes.ChainID
	filPayAddr        common.Address
	warmStorage       common.Address
	usdfcToken        common.Address
	filPayCall        *filpay.FilPayCaller
	filPayWrite       *filpay.FilPayTransactor
	maxMulticallCalls int
	signer            signer.EVMSigner
	nonces            NonceManager
	permits           *permitCoordinator
	lockups           ApprovalLockupPeriodReader
	logger            *slog.Logger
	permitReceiptWait time.Duration
	lifecycle         interface{ CheckClosed() error }
}

// Options bundles the dependencies for constructing a Service.
type Options struct {
	// Backend is the Ethereum RPC client. Required; nil and typed-nil are invalid.
	Backend Backend
	// ChainID of the target FEVM chain. Required; must be > 0.
	ChainID sdktypes.ChainID
	// FilPayAddress is the Filecoin Pay contract address. Required.
	FilPayAddress common.Address
	// WarmStorageAddress is the FilecoinWarmStorageService contract address.
	// Optional; required for Fund / FundSync smart-route helpers because
	// they route through WarmStorage operator approval state. When zero
	// Fund / FundSync return ErrInvalidArgument.
	WarmStorageAddress common.Address
	// USDFCTokenAddress is the USDFC (or other ERC-2612) token address
	// used as the default for Fund / FundSync and for permit operations
	// that do not receive an explicit token argument. Optional; callers
	// may always pass a token explicitly to DepositWithPermit.
	USDFCTokenAddress common.Address
	// MaxMulticallCalls limits rail detail calls per Multicall3 request in
	// AccountSummary and TotalAccountFixedLockup. Zero uses 64; negative values
	// return ErrInvalidArgument.
	MaxMulticallCalls int
	// Signer is used to sign transactions. Required for write methods;
	// may be nil or typed-nil when the Service is used for reads only.
	Signer signer.EVMSigner
	// ApprovalLockupPeriod reads the default WarmStorage approval lockup
	// period. Nil or typed-nil uses a fallback of one Filecoin month.
	ApprovalLockupPeriod ApprovalLockupPeriodReader
	// Logger is optional. When nil, logging is disabled.
	Logger *slog.Logger
	// NonceManager is optional. The root synapse Client injects a shared
	// coordinator across all write-capable services; standalone callers may
	// leave this nil to create one for this Service. A typed-nil value is treated
	// as nil.
	NonceManager NonceManager
	// PermitReceiptWait limits background receipt tracking. Its timer starts
	// after any submission callback, in-flight poll cleanup, and foreground
	// wait. Non-positive values use five minutes.
	PermitReceiptWait time.Duration
	// Lifecycle is checked before service operations that can touch configured
	// backends. Any error returned by CheckClosed is returned without touching
	// those backends. The root synapse Client injects a shared checker whose
	// closed error matches ErrClosed. Nil is allowed for standalone use. A
	// typed-nil value is treated as nil.
	Lifecycle interface{ CheckClosed() error }
}

// New constructs a Service.
func New(opts Options) (*Service, error) {
	opts.Backend = ifaceutil.NormalizeNil(opts.Backend)
	opts.Signer = ifaceutil.NormalizeNil(opts.Signer)
	opts.ApprovalLockupPeriod = ifaceutil.NormalizeNil(opts.ApprovalLockupPeriod)
	if opts.Backend == nil {
		return nil, fmt.Errorf("payments.New: %w: nil Backend", ErrInvalidArgument)
	}
	if !opts.ChainID.IsValid() {
		return nil, fmt.Errorf("payments.New: %w: invalid ChainID", ErrInvalidArgument)
	}
	if (opts.FilPayAddress == common.Address{}) {
		return nil, fmt.Errorf("payments.New: %w: zero FilPayAddress", ErrInvalidArgument)
	}
	if opts.MaxMulticallCalls < 0 {
		return nil, fmt.Errorf("payments.New: %w: negative MaxMulticallCalls", ErrInvalidArgument)
	}
	maxCalls := opts.MaxMulticallCalls
	if maxCalls == 0 {
		maxCalls = iabi.DefaultMaxMulticallCalls
	}
	caller, err := filpay.NewFilPayCaller(opts.FilPayAddress, opts.Backend)
	if err != nil {
		return nil, fmt.Errorf("payments.New: bind caller: %w", err)
	}
	writer, err := filpay.NewFilPayTransactor(opts.FilPayAddress, opts.Backend)
	if err != nil {
		return nil, fmt.Errorf("payments.New: bind transactor: %w", err)
	}
	s := &Service{
		backend:           opts.Backend,
		chainID:           opts.ChainID,
		filPayAddr:        opts.FilPayAddress,
		warmStorage:       opts.WarmStorageAddress,
		usdfcToken:        opts.USDFCTokenAddress,
		filPayCall:        caller,
		filPayWrite:       writer,
		maxMulticallCalls: maxCalls,
		signer:            opts.Signer,
		lockups:           opts.ApprovalLockupPeriod,
		logger:            opts.Logger,
		nonces:            ifaceutil.NormalizeNil(opts.NonceManager),
		permits:           newPermitCoordinator(),
		permitReceiptWait: opts.PermitReceiptWait,
		lifecycle:         ifaceutil.NormalizeNil(opts.Lifecycle),
	}
	if s.nonces == nil && s.signer != nil {
		s.nonces = txutil.NewNonceManager(opts.Backend, s.signer.EVMAddress())
	}
	return s, nil
}

func invalidZeroAddressError(op, arg string) error {
	return fmt.Errorf("%s: %w: %w (%s)", op, ErrInvalidArgument, ErrZeroAddress, arg)
}

// Address returns the FilPay contract address.
func (s *Service) Address() common.Address { return s.filPayAddr }

// ChainID returns the configured chain id.
func (s *Service) ChainID() sdktypes.ChainID { return s.chainID }

// Account returns the EOA address used for writes, or the zero address
// when the service was constructed without a signer.
func (s *Service) Account() common.Address {
	if s.signer == nil {
		return common.Address{}
	}
	return s.signer.EVMAddress()
}

// ---------- reads ----------

// AccountInfo queries account state for (token, owner). ERC20 raw fields and
// the balance projected by settlement are read separately at latest; they are
// not an atomic snapshot. AvailableFunds returns the observed settled balance.
//
// For the zero token address, Funds and AvailableFunds report the owner's
// native FIL wallet balance from BalanceAt. Lockup fields are zero.
// This query does not read the separate native FIL account in Filecoin Pay.
func (s *Service) AccountInfo(ctx context.Context, token, owner common.Address) (*AccountState, error) {
	if err := s.checkInit(); err != nil {
		return nil, err
	}
	if (owner == common.Address{}) {
		return nil, invalidZeroAddressError("payments.AccountInfo", "owner")
	}
	if (token == common.Address{}) {
		bal, err := s.backend.BalanceAt(ctx, owner, nil)
		if err != nil {
			return nil, fmt.Errorf("payments.AccountInfo (FIL): %w", err)
		}
		if bal == nil {
			bal = new(big.Int)
		}
		return &AccountState{
			Funds:               copyBig(bal),
			LockupCurrent:       big.NewInt(0),
			LockupRate:          big.NewInt(0),
			LockupLastSettledAt: big.NewInt(0),
			FundedUntilEpoch:    big.NewInt(0),
			availableFunds:      copyBig(bal),
		}, nil
	}
	v, err := s.filPayCall.Accounts(&bind.CallOpts{Context: ctx}, token, owner)
	if err != nil {
		return nil, fmt.Errorf("payments.AccountInfo: %w", err)
	}
	settled, err := s.filPayCall.GetAccountInfoIfSettled(&bind.CallOpts{Context: ctx}, token, owner)
	if err != nil {
		return nil, fmt.Errorf("payments.AccountInfo: getAccountInfoIfSettled: %w", err)
	}
	return &AccountState{
		Funds:               copyBig(v.Funds),
		LockupCurrent:       copyBig(v.LockupCurrent),
		LockupRate:          copyBig(v.LockupRate),
		LockupLastSettledAt: copyBig(v.LockupLastSettledAt),
		FundedUntilEpoch:    copyBig(settled.FundedUntilEpoch),
		availableFunds:      copyBig(settled.AvailableFunds),
	}, nil
}

// Balance is a convenience that returns AccountInfo.AvailableFunds.
func (s *Service) Balance(ctx context.Context, token, owner common.Address) (*big.Int, error) {
	if err := s.checkInit(); err != nil {
		return nil, err
	}
	info, err := s.AccountInfo(ctx, token, owner)
	if err != nil {
		return nil, err
	}
	return info.AvailableFunds(), nil
}

// WalletBalance returns the EOA balance of token. When token is the zero
// address the native FIL balance is returned via BalanceAt. Otherwise the
// ERC20 balanceOf(account) is queried.
func (s *Service) WalletBalance(ctx context.Context, token, account common.Address) (*big.Int, error) {
	if err := s.checkInit(); err != nil {
		return nil, err
	}
	if (account == common.Address{}) {
		return nil, invalidZeroAddressError("payments.WalletBalance", "account")
	}
	if (token == common.Address{}) {
		bal, err := s.backend.BalanceAt(ctx, account, nil)
		if err != nil {
			return nil, fmt.Errorf("payments.WalletBalance (FIL): %w", err)
		}
		return bal, nil
	}
	c, err := erc20.NewERC20Caller(token, s.backend)
	if err != nil {
		return nil, fmt.Errorf("payments.WalletBalance: bind token: %w", err)
	}
	bal, err := c.BalanceOf(&bind.CallOpts{Context: ctx}, account)
	if err != nil {
		return nil, fmt.Errorf("payments.WalletBalance: %w", err)
	}
	return bal, nil
}

// Allowance returns the ERC20 allowance of owner towards spender for token.
func (s *Service) Allowance(ctx context.Context, token, owner, spender common.Address) (*big.Int, error) {
	if err := s.checkInit(); err != nil {
		return nil, err
	}
	if (token == common.Address{}) {
		return nil, invalidZeroAddressError("payments.Allowance", "token")
	}
	if (owner == common.Address{}) {
		return nil, invalidZeroAddressError("payments.Allowance", "owner")
	}
	if (spender == common.Address{}) {
		return nil, invalidZeroAddressError("payments.Allowance", "spender")
	}
	c, err := erc20.NewERC20Caller(token, s.backend)
	if err != nil {
		return nil, fmt.Errorf("payments.Allowance: bind token: %w", err)
	}
	allow, err := c.Allowance(&bind.CallOpts{Context: ctx}, owner, spender)
	if err != nil {
		return nil, fmt.Errorf("payments.Allowance: %w", err)
	}
	return allow, nil
}

// ServiceApproval returns the operator approval record for
// (token, client, operator).
func (s *Service) ServiceApproval(ctx context.Context, token, client, operator common.Address) (*OperatorApproval, error) {
	if err := s.checkInit(); err != nil {
		return nil, err
	}
	if (token == common.Address{}) {
		return nil, invalidZeroAddressError("payments.ServiceApproval", "token")
	}
	if (client == common.Address{}) {
		return nil, invalidZeroAddressError("payments.ServiceApproval", "client")
	}
	if (operator == common.Address{}) {
		return nil, invalidZeroAddressError("payments.ServiceApproval", "operator")
	}
	v, err := s.filPayCall.OperatorApprovals(&bind.CallOpts{Context: ctx}, token, client, operator)
	if err != nil {
		return nil, fmt.Errorf("payments.ServiceApproval: %w", err)
	}
	return &OperatorApproval{
		IsApproved:      v.IsApproved,
		RateAllowance:   copyBig(v.RateAllowance),
		LockupAllowance: copyBig(v.LockupAllowance),
		RateUsage:       copyBig(v.RateUsage),
		LockupUsage:     copyBig(v.LockupUsage),
		MaxLockupPeriod: copyBig(v.MaxLockupPeriod),
	}, nil
}

// ---------- writes ----------

// Approve calls ERC20.approve(spender, amount) on the given token.
//
// spender is typically the FilPay contract address; use service.Address()
// for that convenience.
func (s *Service) Approve(ctx context.Context, token, spender common.Address, amount *big.Int, opts ...WriteOption) (*sdktypes.WriteResult, error) {
	if err := s.checkInit(); err != nil {
		return nil, err
	}
	if err := s.requireSigner("Approve"); err != nil {
		return nil, err
	}
	if (token == common.Address{}) {
		return nil, invalidZeroAddressError("payments.Approve", "token")
	}
	if (spender == common.Address{}) {
		return nil, invalidZeroAddressError("payments.Approve", "spender")
	}
	if err := validateNonNegative("payments.Approve amount", amount); err != nil {
		return nil, err
	}
	tw, err := erc20.NewERC20Transactor(token, s.backend)
	if err != nil {
		return nil, fmt.Errorf("payments.Approve: bind token: %w", err)
	}
	txOpts, release, err := s.newTransactOpts(ctx)
	if err != nil {
		return nil, fmt.Errorf("payments.Approve: %w", err)
	}
	defer release()
	tx, err := s.signAndSend(ctx, txOpts, func(opts *bind.TransactOpts) (*types.Transaction, error) {
		return tw.Approve(opts, spender, amount)
	})
	release()
	if err != nil {
		return nil, fmt.Errorf("payments.Approve: %w", err)
	}
	return s.finalize(ctx, tx, opts)
}

// Deposit calls FilPay.deposit(token, to, amount). The caller must have
// first approved at least `amount` on the token contract for FilPay.
// When `to` is the zero address the caller's EOA is used.
func (s *Service) Deposit(ctx context.Context, token, to common.Address, amount *big.Int, opts ...WriteOption) (*sdktypes.WriteResult, error) {
	if err := s.checkInit(); err != nil {
		return nil, err
	}
	if err := s.requireSigner("Deposit"); err != nil {
		return nil, err
	}
	if (token == common.Address{}) {
		return nil, invalidZeroAddressError("payments.Deposit", "token")
	}
	if err := validateNonNegative("payments.Deposit amount", amount); err != nil {
		return nil, err
	}
	owner := s.signer.EVMAddress()
	recipient := to
	if (recipient == common.Address{}) {
		recipient = owner
	}

	cfg := newWriteConfig(opts)
	if !cfg.skipPrecheck {
		bal, err := s.WalletBalance(ctx, token, owner)
		if err != nil {
			return nil, fmt.Errorf("payments.Deposit: precheck balance: %w", err)
		}
		if bal.Cmp(amount) < 0 {
			return nil, fmt.Errorf("payments.Deposit: %w (have %s, want %s)", ErrInsufficientBalance, bal, amount)
		}
		allow, err := s.Allowance(ctx, token, owner, s.filPayAddr)
		if err != nil {
			return nil, fmt.Errorf("payments.Deposit: precheck allowance: %w", err)
		}
		if allow.Cmp(amount) < 0 {
			return nil, fmt.Errorf("payments.Deposit: %w (have %s, want %s)", ErrInsufficientAllowance, allow, amount)
		}
	}

	txOpts, release, err := s.newTransactOpts(ctx)
	if err != nil {
		return nil, fmt.Errorf("payments.Deposit: %w", err)
	}
	defer release()
	tx, err := s.signAndSend(ctx, txOpts, func(opts *bind.TransactOpts) (*types.Transaction, error) {
		return s.filPayWrite.Deposit(opts, token, recipient, amount)
	})
	release()
	if err != nil {
		return nil, fmt.Errorf("payments.Deposit: %w", err)
	}
	return s.finalize(ctx, tx, opts)
}

// Withdraw calls FilPay.withdraw(token, amount). The amount must not
// exceed AccountInfo.AvailableFunds (pre-check can be disabled via
// WithSkipPrecheck).
func (s *Service) Withdraw(ctx context.Context, token common.Address, amount *big.Int, opts ...WriteOption) (*sdktypes.WriteResult, error) {
	if err := s.checkInit(); err != nil {
		return nil, err
	}
	if err := s.requireSigner("Withdraw"); err != nil {
		return nil, err
	}
	if (token == common.Address{}) {
		return nil, invalidZeroAddressError("payments.Withdraw", "token")
	}
	if err := validateNonNegative("payments.Withdraw amount", amount); err != nil {
		return nil, err
	}
	cfg := newWriteConfig(opts)
	if !cfg.skipPrecheck {
		info, err := s.AccountInfo(ctx, token, s.signer.EVMAddress())
		if err != nil {
			return nil, fmt.Errorf("payments.Withdraw: precheck: %w", err)
		}
		avail := info.AvailableFunds()
		if avail == nil || avail.Cmp(amount) < 0 {
			return nil, fmt.Errorf("payments.Withdraw: %w (available %s, want %s)", ErrInsufficientBalance, avail, amount)
		}
	}

	txOpts, release, err := s.newTransactOpts(ctx)
	if err != nil {
		return nil, fmt.Errorf("payments.Withdraw: %w", err)
	}
	defer release()
	tx, err := s.signAndSend(ctx, txOpts, func(opts *bind.TransactOpts) (*types.Transaction, error) {
		return s.filPayWrite.Withdraw(opts, token, amount)
	})
	release()
	if err != nil {
		return nil, fmt.Errorf("payments.Withdraw: %w", err)
	}
	return s.finalize(ctx, tx, opts)
}

// ApproveService calls FilPay.setOperatorApproval(token, operator, true,
// rateAllowance, lockupAllowance, maxLockupPeriod). Use RevokeService to
// clear the approval.
func (s *Service) ApproveService(ctx context.Context, token, operator common.Address, rateAllowance, lockupAllowance, maxLockupPeriod *big.Int, opts ...WriteOption) (*sdktypes.WriteResult, error) {
	if err := s.checkInit(); err != nil {
		return nil, err
	}
	if err := s.requireSigner("ApproveService"); err != nil {
		return nil, err
	}
	if (token == common.Address{}) {
		return nil, invalidZeroAddressError("payments.ApproveService", "token")
	}
	if (operator == common.Address{}) {
		return nil, invalidZeroAddressError("payments.ApproveService", "operator")
	}
	for name, v := range map[string]*big.Int{
		"rateAllowance":   rateAllowance,
		"lockupAllowance": lockupAllowance,
		"maxLockupPeriod": maxLockupPeriod,
	} {
		if err := validateNonNegative("payments.ApproveService "+name, v); err != nil {
			return nil, err
		}
	}

	txOpts, release, err := s.newTransactOpts(ctx)
	if err != nil {
		return nil, fmt.Errorf("payments.ApproveService: %w", err)
	}
	defer release()
	tx, err := s.signAndSend(ctx, txOpts, func(opts *bind.TransactOpts) (*types.Transaction, error) {
		return s.filPayWrite.SetOperatorApproval(opts, token, operator, true, rateAllowance, lockupAllowance, maxLockupPeriod)
	})
	release()
	if err != nil {
		return nil, fmt.Errorf("payments.ApproveService: %w", err)
	}
	return s.finalize(ctx, tx, opts)
}

// RevokeService clears a prior ApproveService by setting approved=false
// and all allowances to zero.
func (s *Service) RevokeService(ctx context.Context, token, operator common.Address, opts ...WriteOption) (*sdktypes.WriteResult, error) {
	if err := s.checkInit(); err != nil {
		return nil, err
	}
	if err := s.requireSigner("RevokeService"); err != nil {
		return nil, err
	}
	if (token == common.Address{}) {
		return nil, invalidZeroAddressError("payments.RevokeService", "token")
	}
	if (operator == common.Address{}) {
		return nil, invalidZeroAddressError("payments.RevokeService", "operator")
	}
	zero := big.NewInt(0)
	txOpts, release, err := s.newTransactOpts(ctx)
	if err != nil {
		return nil, fmt.Errorf("payments.RevokeService: %w", err)
	}
	defer release()
	tx, err := s.signAndSend(ctx, txOpts, func(opts *bind.TransactOpts) (*types.Transaction, error) {
		return s.filPayWrite.SetOperatorApproval(opts, token, operator, false, zero, zero, zero)
	})
	release()
	if err != nil {
		return nil, fmt.Errorf("payments.RevokeService: %w", err)
	}
	return s.finalize(ctx, tx, opts)
}

// ---------- internals ----------

func (s *Service) requireSigner(method string) error {
	if s.signer == nil {
		return fmt.Errorf("payments.%s: signer required for write methods", method)
	}
	return nil
}

// newTransactOpts builds a bind.TransactOpts with a freshly-fetched pending
// nonce and returns a release function. The caller MUST invoke release
// after either broadcasting the transaction or abandoning it (e.g. on
// bind.Transactor.* failure). release is idempotent. Until release is called
// all other nonce acquisitions on this service are blocked.
func (s *Service) newTransactOpts(ctx context.Context) (*bind.TransactOpts, func(), error) {
	opts, err := s.signer.Transactor(s.chainID.BigInt())
	if err != nil {
		return nil, nil, fmt.Errorf("transactor: %w", err)
	}
	opts, err = txutil.PrepareTransactOpts(opts, s.signer.EVMAddress(), ctx, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("transactor: %w: %w", ErrInvalidArgument, err)
	}
	nonce, release, err := s.nonces.Acquire(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("nonce: %w", err)
	}
	if release == nil {
		return nil, nil, fmt.Errorf("nonce: %w: nonce manager returned nil release", ErrInvalidArgument)
	}
	opts.Nonce = new(big.Int).SetUint64(nonce)
	return opts, release, nil
}

func (s *Service) signAndSend(ctx context.Context, opts *bind.TransactOpts, build func(*bind.TransactOpts) (*types.Transaction, error)) (*types.Transaction, error) {
	tx, err := txutil.SignAndSend(ctx, s.backend, opts, build)
	if err != nil && tx != nil {
		err = &BroadcastError{Transaction: tx, Cause: err}
	}
	return tx, err
}

// WaitForTransaction waits for an existing transaction without broadcasting or
// requiring a signer. Non-positive WithWait values select five minutes;
// WithOnSubmitted is ignored. Errors retain the hash; Receipt is set only after
// the requested confirmations, including for a failed transaction. A hash does
// not prove broadcast, and a timeout does not prove that the transaction does
// not exist.
func (s *Service) WaitForTransaction(ctx context.Context, hash common.Hash, opts ...WriteOption) (*sdktypes.WriteResult, error) {
	if err := s.checkInit(); err != nil {
		return nil, fmt.Errorf("payments.WaitForTransaction: %w", err)
	}
	if hash == (common.Hash{}) {
		return nil, fmt.Errorf("payments.WaitForTransaction: %w: zero transaction hash", ErrInvalidArgument)
	}
	cfg := newWriteConfig(opts)
	if cfg.waitTimeout <= 0 {
		cfg.waitTimeout = txutil.DefaultReceiptWaitConfig().Timeout
	}
	res := &sdktypes.WriteResult{Hash: hash}
	receipt, err := txutil.AwaitReceipt(ctx, s.backend, hash, cfg.waitTimeout, cfg.confirmations)
	res.Receipt = receipt
	if err != nil {
		return res, fmt.Errorf("payments.WaitForTransaction: %w", err)
	}
	return res, nil
}

func (s *Service) finalize(ctx context.Context, tx *types.Transaction, opts []WriteOption) (*sdktypes.WriteResult, error) {
	cfg := newWriteConfig(opts)
	res := &sdktypes.WriteResult{Hash: tx.Hash()}
	if cfg.onSubmitted != nil {
		cfg.onSubmitted(res.Hash)
	}
	if cfg.waitTimeout <= 0 {
		return res, nil
	}
	receipt, err := s.waitForWriteReceipt(ctx, tx.Hash(), cfg)
	if err != nil {
		if errors.Is(err, txutil.ErrTxFailed) {
			res.Receipt = receipt
		}
		return res, fmt.Errorf("wait receipt: %w", err)
	}
	res.Receipt = receipt
	return res, nil
}

func (s *Service) waitForWriteReceipt(ctx context.Context, txHash common.Hash, cfg writeConfig) (*types.Receipt, error) {
	return txutil.AwaitReceipt(ctx, s.backend, txHash, cfg.waitTimeout, cfg.confirmations)
}

func copyBig(v *big.Int) *big.Int {
	if v == nil {
		return nil
	}
	return new(big.Int).Set(v)
}

func validateNonNegative(name string, v *big.Int) error {
	if err := txutil.ValidateUint256(v); err != nil {
		return fmt.Errorf("%s: %w: %w", name, ErrInvalidArgument, err)
	}
	return nil
}
