package payments

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"

	"github.com/strahe/synapse-go/internal/txutil"
	"github.com/strahe/synapse-go/internal/typeddata"
	"github.com/strahe/synapse-go/signer"
	sdktypes "github.com/strahe/synapse-go/types"
)

// PermitDeadlineDuration is the default validity window appended to the
// current wall-clock time when the caller does not provide an explicit
// permit deadline.
const PermitDeadlineDuration = time.Hour

// permitERC20ABI contains the token metadata methods required to sign a permit.
var permitERC20ABI = mustParsePermitABI()

func mustParsePermitABI() abi.ABI {
	const src = `[
{"type":"function","name":"name","inputs":[],"outputs":[{"name":"","type":"string"}],"stateMutability":"view"},
{"type":"function","name":"version","inputs":[],"outputs":[{"name":"","type":"string"}],"stateMutability":"view"},
{"type":"function","name":"nonces","inputs":[{"name":"owner","type":"address"}],"outputs":[{"name":"","type":"uint256"}],"stateMutability":"view"}
]`
	parsed, err := abi.JSON(strings.NewReader(src))
	if err != nil {
		panic(fmt.Sprintf("payments: parse permit ABI: %v", err)) //nolint:forbidigo // init-time ABI parse: error implies a build/codegen bug, not a runtime condition
	}
	return parsed
}

type permitInputs struct {
	Name    string
	Version string
	Nonce   *big.Int
}

func (s *Service) fetchPermitInputs(ctx context.Context, token, owner common.Address) (*permitInputs, error) {
	bound := bind.NewBoundContract(token, permitERC20ABI, s.backend, nil, nil)
	call := &bind.CallOpts{Context: ctx}

	nameOut, err := readPermitInput(bound, call, "name")
	if err != nil {
		return nil, err
	}
	name, ok := nameOut.(string)
	if !ok {
		return nil, fmt.Errorf("payments.fetchPermitInputs: name(): unexpected type %T: %w", nameOut, ErrPermitUnsupported)
	}

	versionOut, err := readPermitInput(bound, call, "version")
	if err != nil {
		return nil, err
	}
	version, ok := versionOut.(string)
	if !ok {
		return nil, fmt.Errorf("payments.fetchPermitInputs: version(): unexpected type %T: %w", versionOut, ErrPermitUnsupported)
	}

	nonceOut, err := readPermitInput(bound, call, "nonces", owner)
	if err != nil {
		return nil, err
	}
	nonce, ok := nonceOut.(*big.Int)
	if !ok || nonce == nil {
		return nil, fmt.Errorf("payments.fetchPermitInputs: nonces(): unexpected type %T: %w", nonceOut, ErrPermitUnsupported)
	}

	return &permitInputs{Name: name, Version: version, Nonce: nonce}, nil
}

func readPermitInput(bound *bind.BoundContract, call *bind.CallOpts, method string, args ...any) (any, error) {
	input, err := permitERC20ABI.Pack(method, args...)
	if err != nil {
		return nil, fmt.Errorf("payments.fetchPermitInputs: %s(): %w", method, err)
	}
	output, err := bound.CallRaw(call, input)
	if err != nil {
		if errors.Is(err, bind.ErrNoCode) {
			return nil, fmt.Errorf("payments.fetchPermitInputs: %s(): %w: %w", method, ErrPermitUnsupported, err)
		}
		return nil, fmt.Errorf("payments.fetchPermitInputs: %s(): %w", method, err)
	}
	results, err := permitERC20ABI.Unpack(method, output)
	if err != nil {
		return nil, fmt.Errorf("payments.fetchPermitInputs: %s(): %w: %w", method, ErrPermitUnsupported, err)
	}
	if len(results) != 1 {
		return nil, fmt.Errorf("payments.fetchPermitInputs: %s(): expected one result, got %d: %w", method, len(results), ErrPermitUnsupported)
	}
	return results[0], nil
}

// DepositWithPermit deposits `amount` of `token` into the Filecoin Pay
// contract on behalf of the signer in a single on-chain transaction by
// attaching an ERC-2612 permit signature. No prior ERC20 approval is
// required.
//
// `to` must be the signer EOA or zero; zero defaults to the signer EOA.
// `deadline` is the permit expiry (unix seconds); when nil or non-positive, now +
// [PermitDeadlineDuration] is used. `token` must be an ERC-2612 /
// ERC20Permit-compliant token (e.g. USDFC).
func (s *Service) DepositWithPermit(
	ctx context.Context,
	token, to common.Address,
	amount, deadline *big.Int,
	opts ...WriteOption,
) (*sdktypes.WriteResult, error) {
	return s.depositWithPermit(ctx, token, to, amount, deadline, nil, nil, nil, nil, opts)
}

// DepositWithPermitAndApproveOperator combines DepositWithPermit with a
// SetOperatorApproval in the same transaction. Use this to onboard a new
// client: deposit + grant WarmStorage (or another operator) the allowances
// it needs in one transaction. `to` must be the signer EOA or zero; zero
// defaults to the signer EOA.
func (s *Service) DepositWithPermitAndApproveOperator(
	ctx context.Context,
	token, to common.Address,
	amount, deadline *big.Int,
	operator common.Address,
	rateAllowance, lockupAllowance, maxLockupPeriod *big.Int,
	opts ...WriteOption,
) (*sdktypes.WriteResult, error) {
	return s.depositWithPermit(
		ctx, token, to, amount, deadline,
		&operator, rateAllowance, lockupAllowance, maxLockupPeriod,
		opts,
	)
}

func (s *Service) depositWithPermit(
	ctx context.Context,
	token, to common.Address,
	amount, deadline *big.Int,
	operator *common.Address,
	rateAllowance, lockupAllowance, maxLockupPeriod *big.Int,
	writeOpts []WriteOption,
) (*sdktypes.WriteResult, error) {
	if err := s.checkInit(); err != nil {
		return nil, err
	}
	method := "DepositWithPermit"
	if operator != nil {
		method = "DepositWithPermitAndApproveOperator"
	}
	if err := s.requireSigner(method); err != nil {
		return nil, err
	}
	if (token == common.Address{}) {
		return nil, invalidZeroAddressError("payments."+method, "token")
	}
	if err := validatePositive("payments."+method+" amount", amount); err != nil {
		return nil, err
	}
	if deadline != nil && deadline.Sign() > 0 {
		if err := validatePositive("payments."+method+" deadline", deadline); err != nil {
			return nil, err
		}
	}
	if operator != nil {
		if (*operator == common.Address{}) {
			return nil, invalidZeroAddressError("payments."+method, "operator")
		}
		for name, v := range map[string]*big.Int{
			"rateAllowance":   rateAllowance,
			"lockupAllowance": lockupAllowance,
			"maxLockupPeriod": maxLockupPeriod,
		} {
			if err := validateNonNegative("payments."+method+" "+name, v); err != nil {
				return nil, err
			}
		}
	}

	owner := s.signer.EVMAddress()
	recipient := to
	if (recipient == common.Address{}) {
		recipient = owner
	} else if recipient != owner {
		return nil, fmt.Errorf("payments.%s: to must be the signer: %w", method, ErrInvalidArgument)
	}

	cfg := newWriteConfig(writeOpts)
	releasePermit, err := s.permits.acquire(ctx, permitKey{chainID: s.chainID, token: token, owner: owner})
	if err != nil {
		return nil, fmt.Errorf("payments.%s: permit lock: %w", method, err)
	}
	permitOwned := true
	defer func() {
		if permitOwned {
			releasePermit()
		}
	}()

	// Resolve the default deadline after waiting for any prior permit write.
	if deadline == nil || deadline.Sign() <= 0 {
		deadline = big.NewInt(time.Now().Add(PermitDeadlineDuration).Unix())
	}

	if !cfg.skipPrecheck {
		bal, err := s.WalletBalance(ctx, token, owner)
		if err != nil {
			return nil, fmt.Errorf("payments.%s: precheck balance: %w", method, err)
		}
		if bal.Cmp(amount) < 0 {
			return nil, fmt.Errorf("payments.%s: %w (have %s, want %s)", method, ErrInsufficientBalance, bal, amount)
		}
	}

	inputs, err := s.fetchPermitInputs(ctx, token, owner)
	if err != nil {
		return nil, fmt.Errorf("payments.%s: fetch permit inputs: %w", method, err)
	}

	domain := typeddata.NewERC20PermitDomain(s.chainID.BigInt(), inputs.Name, inputs.Version, token)
	sig, err := typeddata.SignERC20Permit(
		func(h []byte) ([]byte, error) { return signer.SignHash(s.signer, h) },
		domain,
		owner,
		s.filPayAddr,
		amount,
		inputs.Nonce,
		deadline,
	)
	if err != nil {
		return nil, fmt.Errorf("payments.%s: sign permit: %w", method, err)
	}

	txOpts, release, err := s.newTransactOpts(ctx)
	if err != nil {
		return nil, fmt.Errorf("payments.%s: %w", method, err)
	}
	defer release()

	tx, err := s.signAndSend(ctx, txOpts, func(opts *bind.TransactOpts) (*ethtypes.Transaction, error) {
		if operator == nil {
			return s.filPayWrite.DepositWithPermit(opts, token, recipient, amount, deadline, sig.V, sig.R, sig.S)
		}
		return s.filPayWrite.DepositWithPermitAndApproveOperator(
			opts, token, recipient, amount, deadline, sig.V, sig.R, sig.S,
			*operator, rateAllowance, lockupAllowance, maxLockupPeriod,
		)
	})
	release()
	if err != nil {
		if tx != nil {
			permitOwned = false
			go s.watchPermitReceiptAndRelease(ctx, tx.Hash(), cfg.permitConfirmations(), releasePermit)
		}
		return nil, fmt.Errorf("payments.%s: %w", method, err)
	}
	permitOwned = false
	return s.finalizePermitWrite(ctx, tx, cfg, releasePermit)
}

func (cfg writeConfig) permitConfirmations() uint64 {
	if cfg.waitTimeout <= 0 {
		return 0
	}
	return cfg.confirmations
}

func (s *Service) finalizePermitWrite(
	ctx context.Context,
	tx *ethtypes.Transaction,
	cfg writeConfig,
	releasePermit func(),
) (*sdktypes.WriteResult, error) {
	res := &sdktypes.WriteResult{Hash: tx.Hash()}
	var observed permitReceipt
	switch {
	case cfg.onSubmitted != nil:
		observed = s.notifyPermitSubmission(ctx, res.Hash, cfg, releasePermit)
	case cfg.waitTimeout > 0:
		observed = s.waitForPermitReceipt(ctx, res.Hash, cfg, releasePermit)
	default:
		go s.watchPermitReceiptAndRelease(ctx, res.Hash, 0, releasePermit)
	}
	res.Receipt = observed.receipt
	if observed.err != nil {
		return res, fmt.Errorf("wait receipt: %w", observed.err)
	}
	return res, nil
}

type permitReceipt struct {
	receipt *ethtypes.Receipt
	err     error
}

func (s *Service) waitForPermitReceipt(ctx context.Context, hash common.Hash, cfg writeConfig, releasePermit func()) permitReceipt {
	receipt, err := s.waitForWriteReceipt(ctx, hash, cfg)
	if receipt != nil {
		releasePermit()
	} else {
		go s.watchPermitReceiptAndRelease(ctx, hash, cfg.confirmations, releasePermit)
	}
	return permitReceipt{receipt, err}
}

// The callback poller keeps the permit until confirmation or an explicit
// handoff. Closing the handoff channel leaves it responsible for tracking.
func (s *Service) notifyPermitSubmission(ctx context.Context, hash common.Hash, cfg writeConfig, releasePermit func()) permitReceipt {
	pollCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
	defer stop()
	handoff := make(chan struct{})
	defer close(handoff)
	result := make(chan permitReceipt, 1)
	go func() {
		confirmations := cfg.permitConfirmations()
		receipt, err := s.trackPermitReceipt(pollCtx, hash, confirmations)
		if receipt != nil {
			if ctx.Err() == nil {
				result <- permitReceipt{receipt, err}
			}
			releasePermit()
			return
		}
		if _, claimed := <-handoff; !claimed {
			s.watchPermitReceiptAndRelease(ctx, hash, confirmations, releasePermit)
		}
	}()

	cfg.onSubmitted(hash)
	if cfg.waitTimeout <= 0 {
		return permitReceipt{}
	}

	waitCtx, cancel := context.WithTimeout(ctx, cfg.waitTimeout)
	defer cancel()
	stop()
	select {
	case observed := <-result:
		return observed
	case handoff <- struct{}{}:
		return s.waitForPermitReceipt(waitCtx, hash, cfg, releasePermit)
	case <-waitCtx.Done():
		// Prefer a result already confirmed during the callback.
		select {
		case observed := <-result:
			return observed
		default:
		}
		err := waitCtx.Err()
		if errors.Is(err, context.DeadlineExceeded) {
			err = fmt.Errorf("%w: %w", txutil.ErrReceiptTimeout, err)
		}
		return permitReceipt{err: err}
	}
}

func (s *Service) watchPermitReceiptAndRelease(ctx context.Context, txHash common.Hash, confirmations uint64, releasePermit func()) {
	defer releasePermit()
	timeout := s.permitReceiptWait
	if timeout <= 0 {
		timeout = txutil.DefaultReceiptWaitConfig().Timeout
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	receipt, err := s.trackPermitReceipt(ctx, txHash, confirmations)
	if receipt == nil && s.logger != nil {
		s.logger.Warn("permit receipt watcher released lock before terminal receipt or confirmations", "tx", txHash.Hex(), "err", err)
	}
}

func (s *Service) trackPermitReceipt(ctx context.Context, hash common.Hash, confirmations uint64) (*ethtypes.Receipt, error) {
	ticker := time.NewTicker(txutil.DefaultReceiptWaitConfig().PollInterval)
	defer ticker.Stop()
	var lastErr error
	for ctx.Err() == nil {
		receipt, err := txutil.PollReceipt(ctx, s.backend, hash, confirmations)
		if receipt != nil {
			return receipt, err
		}
		if err != nil {
			lastErr = err
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, ctx.Err()
}

func validatePositive(name string, v *big.Int) error {
	if err := validateNonNegative(name, v); err != nil {
		return err
	}
	if v.Sign() == 0 {
		return fmt.Errorf("%s: %w: must be > 0", name, ErrInvalidArgument)
	}
	return nil
}
