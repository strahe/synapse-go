package storage

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/strahe/synapse-go/pdp"
	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

func TestBatchStatusChecksProviderAssignment(t *testing.T) {
	tx := common.HexToHash("0xbb")
	rpcErr := errors.New("reader unavailable")
	opt := WithCommitNonce(types.NewBigInt(99), 2)
	for _, tc := range []struct {
		name    string
		ids     []uint64
		readErr error
		want    error
	}{
		{"match", []uint64{8, 9}, nil, nil},
		{"shifted", []uint64{9, 10}, nil, ErrDataSetCorrelationConflict},
		{"not visible", nil, warmstorage.ErrNotFound, nil},
		{"read failed", nil, rpcErr, rpcErr},
		{"closed", nil, warmstorage.ErrClosed, warmstorage.ErrClosed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &fakePDPProviderClient{getAddedFn: func(context.Context, string) (*pdp.AddPiecesStatus, error) {
				return confirmedAddStatus(tx, 8, 9), nil
			}}
			reader := &fakeFWSSDataSetReader{addedFn: recordedPieces(42, tc.ids...)}
			if tc.readErr != nil {
				reader.addedFn = func(context.Context, common.Address, types.BigInt, int) (*warmstorage.AddedPieces, error) {
					return nil, tc.readErr
				}
			}
			target := chainCheckDataSetContext(t, client, reader)
			status, err := target.GetCommitStatus(t.Context(), chainCheckStatusURL(), opt)
			if !errors.Is(err, tc.want) || reader.addedCalls != 1 {
				t.Fatalf("status=%+v err=%v reads=%d", status, err, reader.addedCalls)
			}
			switch {
			case tc.want != nil:
				if status != nil {
					t.Fatalf("unexpected status on error: %+v", status)
				}
			case tc.readErr != nil:
				if status.State != CommitStatePending || len(status.PieceIDs) != 0 || status.ConfirmedTransactionID != "" {
					t.Fatalf("unverified assignment: %+v", status)
				}
			default:
				if status.State != CommitStateConfirmed || status.ConfirmedTransactionID != tx.Hex() {
					t.Fatalf("status=%+v", status)
				}
				assertPieceIDs(t, status.PieceIDs, 8, 9)
			}
		})
	}
}

func TestWaitForBatchReconcilesAcrossRounds(t *testing.T) {
	tx := common.HexToHash("0xbb")
	rpcErr := errors.New("rpc unavailable")
	spDown := errors.New("provider unavailable")
	rejected := func(state string) *pdp.AddPiecesStatus {
		return &pdp.AddPiecesStatus{TxHash: common.HexToHash(chainCheckTx), DataSetID: types.NewBigInt(42), TxStatus: state}
	}
	for _, tc := range []struct {
		name      string
		first     *pdp.AddPiecesStatus
		firstRead error
		next      *pdp.AddPiecesStatus
		nextErr   error
		nextRead  error
		want      error
	}{
		{"visible later", confirmedAddStatus(tx, 8, 9), warmstorage.ErrNotFound, nil, spDown, nil, nil},
		{"reader recovers", confirmedAddStatus(tx, 8, 9), rpcErr, confirmedAddStatus(tx, 8, 9), nil, nil, nil},
		{"shifted before outage", confirmedAddStatus(tx, 18, 19), warmstorage.ErrNotFound, nil, spDown, nil, ErrDataSetCorrelationConflict},
		{"provider changes assignment", confirmedAddStatus(tx, 18, 19), warmstorage.ErrNotFound, confirmedAddStatus(tx, 8, 9), nil, nil, ErrDataSetCorrelationConflict},
		{"reorg revokes assignment", confirmedAddStatus(tx, 18, 19), warmstorage.ErrNotFound, rejected("reorged"), pdp.ErrTxRejected, nil, nil},
		{"rejection after unverified success", confirmedAddStatus(tx, 8, 9), warmstorage.ErrNotFound, rejected("failed"), pdp.ErrTxRejected, warmstorage.ErrNotFound, pdp.ErrTxRejected},
		{"rejection with matching record", confirmedAddStatus(tx, 8, 9), warmstorage.ErrNotFound, rejected("failed"), pdp.ErrTxRejected, nil, nil},
		{"record disappears", pendingAddStatus(), nil, confirmedAddStatus(tx, 8, 9), nil, warmstorage.ErrNotFound, context.DeadlineExceeded},
		{"reader closes", pendingAddStatus(), nil, confirmedAddStatus(tx, 8, 9), nil, warmstorage.ErrClosed, warmstorage.ErrClosed},
		{"stalled confirmation", pendingAddStatus(), nil, confirmedAddStatus(tx, 8, 9), nil, rpcErr, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var calls int
				client := &fakePDPProviderClient{getAddedFn: func(context.Context, string) (*pdp.AddPiecesStatus, error) {
					calls++
					if calls == 1 {
						return tc.first, nil
					}
					return tc.next, tc.nextErr
				}}
				reader := &fakeFWSSDataSetReader{}
				reader.addedFn = func(ctx context.Context, payer common.Address, nonce types.BigInt, count int) (*warmstorage.AddedPieces, error) {
					err := tc.nextRead
					if reader.addedCalls == 1 {
						err = tc.firstRead
					}
					if err != nil {
						return nil, err
					}
					return recordedPieces(42, 8, 9)(ctx, payer, nonce, count)
				}
				target := chainCheckDataSetContext(t, client, reader)
				ctx, cancel := context.WithTimeout(t.Context(), commitPollInterval+time.Second)
				defer cancel()
				res, err := target.WaitForCommit(ctx, chainCheckStatusURL(), WithCommitNonce(types.NewBigInt(99), 2))
				if calls != 2 || !errors.Is(err, tc.want) || (tc.want != nil) != (res == nil) {
					t.Fatalf("result=%+v error=%v calls=%d, want %v on second round", res, err, calls, tc.want)
				}
				if errors.Is(tc.nextRead, rpcErr) && !errors.Is(err, rpcErr) {
					t.Fatalf("lost read error: %v", err)
				}
				if res != nil {
					assertPieceIDs(t, res.PieceIDs, 8, 9)
					if errors.Is(tc.nextErr, pdp.ErrTxRejected) != (res.ConfirmedTransactionID == "") {
						t.Fatalf("unexpected confirmation hash: %+v", res)
					}
				}
			})
		})
	}
}
