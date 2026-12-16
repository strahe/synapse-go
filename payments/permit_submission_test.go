package payments

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	sdktypes "github.com/strahe/synapse-go/types"
)

func TestPermitSubmissionReentry(t *testing.T) {
	type routeKey struct{}
	for _, tt := range []struct {
		name      string
		combined  bool
		wait      time.Duration
		status    uint64
		wantErr   error
		wantNonce int64
	}{
		{"deposit", false, 0, types.ReceiptStatusSuccessful, nil, 1},
		{"combined", true, 0, types.ReceiptStatusFailed, nil, 0},
		{"confirmed deposit", false, time.Second, types.ReceiptStatusFailed, ErrTxFailed, 0},
		{"confirmed combined", true, time.Second, types.ReceiptStatusSuccessful, nil, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, mb := newTestService(t, func(opts *Options) { opts.PermitReceiptWait = time.Second })
				seedPermitInputs(t, mb)
				one := big.NewInt(1)
				write := func(ctx context.Context, combined bool, opts ...WriteOption) (*sdktypes.WriteResult, error) {
					if combined {
						return s.DepositWithPermitAndApproveOperator(ctx, tokenAddr, s.Account(), one, nil,
							operatorAddr, one, one, one, opts...)
					}
					return s.DepositWithPermit(ctx, tokenAddr, s.Account(), one, nil, opts...)
				}

				checkPollContext := func(ctx context.Context) {
					t.Helper()
					route := ctx.Value(routeKey{})
					if _, ok := ctx.Deadline(); ok || ctx.Err() != nil || route != "primary" {
						t.Errorf("callback poll: route=%v deadline=%t err=%v", route, ok, ctx.Err())
					}
				}
				var polls, heads int
				mb.receiptFn = func(ctx context.Context, hash common.Hash) (*types.Receipt, error) {
					mb.mu.Lock()
					defer mb.mu.Unlock()
					if hash != mb.sent[0].Hash() {
						return successfulReceipt(), nil
					}
					checkPollContext(ctx)
					polls++
					if polls == 1 {
						return nil, errors.New("receipt unavailable")
					}
					if tt.status == types.ReceiptStatusSuccessful {
						mb.replies[tokenAddr.Hex()+":nonces"], _ = permitERC20ABI.Methods["nonces"].Outputs.Pack(one)
					}
					return &types.Receipt{TxHash: hash, Status: tt.status, BlockNumber: big.NewInt(5)}, nil
				}
				mb.blockFn = func(ctx context.Context) (uint64, error) {
					checkPollContext(ctx)
					mb.mu.Lock()
					defer mb.mu.Unlock()
					heads++
					switch heads {
					case 1:
						return 0, errors.New("head unavailable")
					case 2:
						return 5, nil
					default:
						return 6, nil
					}
				}

				ctx, cancel := context.WithTimeout(context.WithValue(t.Context(), routeKey{}, "primary"), time.Minute)
				defer cancel()
				callback := WithOnSubmitted(func(hash common.Hash) {
					if sentCount(mb) != 1 || hash != mb.sent[0].Hash() {
						t.Fatal("unexpected submission notification")
					}
					inner, stop := context.WithTimeout(t.Context(), time.Minute)
					defer stop()
					if _, err := write(inner, !tt.combined, WithSkipPrecheck(), WithWait(time.Second)); err != nil {
						t.Errorf("nested permit: %v", err)
					}
					cancel()
				})
				res, err := write(ctx, tt.combined, WithSkipPrecheck(), WithWait(tt.wait), WithConfirmations(2), callback)
				synctest.Wait()
				if !errors.Is(err, tt.wantErr) || res == nil || res.Hash != mb.sent[0].Hash() || sentCount(mb) != 2 {
					t.Fatalf("result=%v error=%v sent=%d", res, err, sentCount(mb))
				}
				if tt.wait > 0 {
					if res.Receipt == nil || res.Receipt.Status != tt.status || res.Receipt.TxHash != res.Hash || polls != 4 || heads != 3 {
						t.Fatalf("receipt=%v polls=%d heads=%d", res.Receipt, polls, heads)
					}
				} else if res.Receipt != nil || polls != 2 || heads != 0 {
					t.Fatalf("receipt=%v polls=%d heads=%d", res.Receipt, polls, heads)
				}
				assertTransactionPermitNonce(t, s, mb, mb.sent[0], 0)
				assertTransactionPermitNonce(t, s, mb, mb.sent[1], tt.wantNonce)
			})
		})
	}
}

func TestPermitSubmissionReceiptAfterContextDone(t *testing.T) {
	for _, tt := range []struct {
		name    string
		cancel  bool
		wantErr error
	}{
		{"deadline", false, ErrReceiptTimeout},
		{"canceled", true, context.Canceled},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, mb := newTestService(t)
				seedPermitInputs(t, mb)
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				mb.receiptFn = func(context.Context, common.Hash) (*types.Receipt, error) {
					<-ctx.Done()
					return successfulReceipt(), nil
				}
				callback := WithOnSubmitted(func(common.Hash) {
					if tt.cancel {
						cancel()
					}
					<-ctx.Done()
					waitForPermitLockReleased(t, s)
				})
				res, err := s.DepositWithPermit(ctx, tokenAddr, s.Account(), big.NewInt(1), nil,
					WithSkipPrecheck(), WithWait(time.Minute), callback)
				if !errors.Is(err, tt.wantErr) || !errors.Is(err, ctx.Err()) {
					t.Errorf("error = %v, want %v and %v", err, tt.wantErr, ctx.Err())
				}
				if res == nil || res.Hash != mb.sent[0].Hash() || res.Receipt != nil {
					t.Fatalf("result = %+v, want submitted hash without receipt", res)
				}
			})
		})
	}
}

func TestPermitReceiptHandoffPreservesRPCError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, mb := newTestService(t)
		seedPermitInputs(t, mb)
		rpcErr := errors.New("temporary failure")
		mb.receiptFn = func(ctx context.Context, _ common.Hash) (*types.Receipt, error) {
			if deadline, ok := ctx.Deadline(); !ok {
				<-ctx.Done()
				return nil, ctx.Err()
			} else if time.Until(deadline) <= time.Second {
				return nil, rpcErr
			}
			return successfulReceipt(), nil
		}
		err := depositWithPermitForRaceTest(t.Context(), s, WithWait(time.Second),
			WithOnSubmitted(func(common.Hash) { synctest.Wait() }))
		waitForPermitLockReleased(t, s)
		if !errors.Is(err, ErrReceiptTimeout) || !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, rpcErr) {
			t.Fatalf("want timeout preserving the RPC error, got %v", err)
		}
	})
}

func TestPermitReceiptHandoff(t *testing.T) {
	const (
		callbackDuration = 6 * time.Second
		cleanup          = 3 * time.Second
		background       = time.Second
	)
	for _, tt := range []struct {
		name        string
		wait        time.Duration
		cancelAfter time.Duration
		panicValue  any
		wantDelay   time.Duration
		wantErr     error
	}{
		{name: "no wait"},
		{name: "wait", wait: 5 * time.Second, wantDelay: cleanup},
		{name: "canceled during callback", wait: time.Second, cancelAfter: time.Second, wantErr: context.Canceled},
		{name: "panic", wait: time.Second, panicValue: new(int)},
		{name: "timeout", wait: time.Second, wantDelay: time.Second, wantErr: ErrReceiptTimeout},
		{
			name: "canceled during cleanup", wait: time.Second, cancelAfter: callbackDuration + time.Second/2,
			wantDelay: time.Second / 2, wantErr: context.Canceled,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, mb := newTestService(t, func(opts *Options) { opts.PermitReceiptWait = background })
				seedPermitInputs(t, mb)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				wantReceipt := tt.wait > 0 && tt.wantErr == nil && tt.panicValue == nil
				wantBudget := background
				if wantReceipt {
					wantBudget = tt.wait - cleanup
				}
				stopped := make(chan struct{})
				var polls int
				mb.receiptFn = func(ctx context.Context, _ common.Hash) (*types.Receipt, error) {
					deadline, ok := ctx.Deadline()
					if !ok {
						<-ctx.Done()
						time.Sleep(cleanup)
						close(stopped)
						return nil, ctx.Err()
					}
					select {
					case <-stopped:
					default:
						t.Error("receipt waiting started before callback tracking stopped")
					}
					polls++
					if got := time.Until(deadline); got != wantBudget {
						t.Errorf("receipt budget = %s, want %s", got, wantBudget)
					}
					return successfulReceipt(), nil
				}
				var callbackEnd time.Time
				callback := WithOnSubmitted(func(common.Hash) {
					if tt.cancelAfter > 0 {
						time.AfterFunc(tt.cancelAfter, cancel)
					}
					time.Sleep(callbackDuration)
					callbackEnd = time.Now()
					if tt.panicValue != nil {
						panic(tt.panicValue)
					}
				})
				var caught any
				func() {
					defer func() { caught = recover() }()
					res, err := s.DepositWithPermit(ctx, tokenAddr, s.Account(), big.NewInt(1), nil,
						WithSkipPrecheck(), WithWait(tt.wait), callback)
					if !errors.Is(err, tt.wantErr) || res == nil || res.Hash != mb.sent[0].Hash() || (res.Receipt != nil) != wantReceipt {
						t.Errorf("result=%v error=%v, want receipt=%t error=%v", res, err, wantReceipt, tt.wantErr)
					}
				}()
				if delay := time.Since(callbackEnd); caught != tt.panicValue || delay != tt.wantDelay {
					t.Fatalf("panic=%v delay=%v, want %v after %v", caught, delay, tt.panicValue, tt.wantDelay)
				}
				lockCtx, stop := context.WithTimeout(t.Context(), cleanup+time.Second)
				defer stop()
				key := permitKey{chainID: s.chainID, token: tokenAddr, owner: s.Account()}
				release, err := s.permits.acquire(lockCtx, key)
				if err != nil {
					t.Fatalf("permit still locked after receipt: %v", err)
				}
				release()
				synctest.Wait()
				if got := time.Since(callbackEnd); got != cleanup || polls != 1 {
					t.Fatalf("permit released after %s with %d polls, want %s and 1 poll", got, polls, cleanup)
				}
			})
		})
	}
}
