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

func TestBatchReplacementWhilePending(t *testing.T) {
	old, replacement := common.HexToHash("0xbb"), common.HexToHash("0xcc")
	for _, tc := range []struct {
		name        string
		pendingHash common.Hash
		final       *pdp.AddPiecesStatus
		wantHash    string
		wantErr     error
	}{
		{"confirmed", replacement, confirmedAddStatus(replacement, 8, 9), replacement.Hex(), nil},
		{"provider unavailable", replacement, nil, "", nil},
		{"pending at deadline", replacement, pendingAddStatus(), "", nil},
		{"assignment changed", replacement, confirmedAddStatus(replacement, 9, 10), "", ErrDataSetCorrelationConflict},
		{"hash omitted before replacement", common.Hash{}, confirmedAddStatus(replacement, 8, 9), replacement.Hex(), nil},
		{"hash omitted at deadline", common.Hash{}, pendingAddStatus(), "", nil},
		{"hash omitted before outage", common.Hash{}, nil, "", nil},
		{"hash omitted before conflict", common.Hash{}, confirmedAddStatus(replacement, 9, 10), "", ErrDataSetCorrelationConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				client := &fakePDPProviderClient{getAddedFn: func(context.Context, string) (*pdp.AddPiecesStatus, error) {
					calls++
					switch calls {
					case 1:
						return confirmedAddStatus(old, 8, 9), nil
					case 2:
						status := pendingAddStatus()
						status.ConfirmedTxHash = tc.pendingHash
						return status, nil
					default:
						if tc.final == nil {
							return nil, errors.New("status unavailable")
						}
						return tc.final, nil
					}
				}}
				reader := &fakeFWSSDataSetReader{}
				reader.addedFn = func(ctx context.Context, payer common.Address, nonce types.BigInt, count int) (*warmstorage.AddedPieces, error) {
					if reader.addedCalls == 1 {
						return nil, warmstorage.ErrNotFound
					}
					return recordedPieces(42, 8, 9)(ctx, payer, nonce, count)
				}
				ctx, cancel := context.WithTimeout(t.Context(), 2*commitPollInterval+time.Second)
				defer cancel()
				target := chainCheckDataSetContext(t, client, reader)
				res, err := target.WaitForCommit(ctx, chainCheckStatusURL(), WithCommitNonce(types.NewBigInt(99), 2))
				if calls != 3 || !errors.Is(err, tc.wantErr) || (res == nil) != (tc.wantErr != nil) {
					t.Fatalf("result=%+v error=%v calls=%d, want %v on third round", res, err, calls, tc.wantErr)
				}
				if errors.Is(err, ErrDataSetCorrelationConflict) && reader.addedCalls != 2 {
					t.Fatal("changed provider assignment should conflict before a third lookup")
				}
				if tc.final != nil && !tc.final.PiecesAdded && ctx.Err() == nil {
					t.Fatal("pending replacement confirmed before the deadline")
				}
				if res != nil {
					assertPieceIDs(t, res.PieceIDs, 8, 9)
					if res.ConfirmedTransactionID != tc.wantHash {
						t.Fatalf("confirmed hash=%q, want %q", res.ConfirmedTransactionID, tc.wantHash)
					}
				}
			})
		})
	}
}

func batchCreateStatus(hash common.Hash) *pdp.CreateAndAddPiecesStatus {
	add := confirmedAddStatus(hash, 8, 9)
	return &pdp.CreateAndAddPiecesStatus{
		Create: &pdp.CreateDataSetStatus{
			CreateMessageHash: add.TxHash, ConfirmedTxHash: hash, TxStatus: "confirmed",
			DataSetCreated: true, OK: new(true), DataSetID: &add.DataSetID,
		},
		Add: add,
	}
}

func TestBatchCreateReplacementDuringAddOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clientID := types.NewBigInt(7)
		reader := &fakeFWSSDataSetReader{info: matchingRecoveryDataSetInfo(testProvider(), types.NewBigInt(42), clientID)}
		outage := errors.New("add status unavailable")
		client := &fakePDPProviderClient{getCreateAndAddFn: func(context.Context, string) (*pdp.CreateAndAddPiecesStatus, error) {
			if reader.addedCalls == 0 {
				return batchCreateStatus(common.HexToHash("0xbb")), nil
			}
			status := batchCreateStatus(common.HexToHash("0xcc"))
			status.Add = nil
			reader.addedFn = recordedPieces(42, 8, 9)
			return status, outage
		}}
		target := mustWritableProviderContext(t, client, WithFWSSDataSetReader(reader))
		ctx, cancel := context.WithTimeout(t.Context(), 2*commitPollInterval)
		defer cancel()
		url := "https://sp.example.com/pdp/data-sets/created/" + chainCheckTx
		res, err := target.WaitForCreateAndAdd(ctx, url, clientID, WithCommitNonce(types.NewBigInt(99), 2))
		if err != nil || res == nil || res.ConfirmedTransactionID != "" || reader.addedCalls != 2 {
			t.Fatalf("result=%+v error=%v reads=%d, want only the recorded assignment", res, err, reader.addedCalls)
		}
		assertPieceIDs(t, res.PieceIDs, 8, 9)
		if status, err := target.GetCreateAndAddStatus(ctx, url, clientID); status != nil || !errors.Is(err, outage) {
			t.Fatalf("partial snapshot escaped: status=%+v err=%v", status, err)
		}
	})
}

func partialBatchCreate(id uint64, hash common.Hash) *pdp.CreateAndAddPiecesStatus {
	status := batchCreateStatus(hash)
	status.Create.DataSetID = new(types.NewBigInt(id))
	status.Add = nil
	return status
}

func TestBatchCreateTargetAcrossRounds(t *testing.T) {
	hash := common.HexToHash("0xbb")
	outage := errors.New("add status unavailable")
	reorg := &pdp.CreateAndAddPiecesStatus{Create: &pdp.CreateDataSetStatus{
		CreateMessageHash: common.HexToHash(chainCheckTx), TxStatus: "reorged",
	}}
	for _, tc := range []struct {
		name              string
		first, next       *pdp.CreateAndAddPiecesStatus
		firstErr, nextErr error
		conflict          bool
		wantHash          string
	}{
		{"add not published", batchCreateStatus(hash), partialBatchCreate(43, hash), nil, nil, true, ""},
		{"add unavailable", batchCreateStatus(hash), partialBatchCreate(43, hash), nil, outage, true, ""},
		{"partial before full", partialBatchCreate(43, hash), batchCreateStatus(hash), outage, nil, true, ""},
		{"partial before chain", partialBatchCreate(43, hash), nil, nil, outage, true, ""},
		{"same target during outage", batchCreateStatus(hash), partialBatchCreate(42, hash), nil, outage, false, hash.Hex()},
		{"same target pending", batchCreateStatus(hash), partialBatchCreate(42, common.Hash{}), nil, nil, false, ""},
		{"reorg revokes target", partialBatchCreate(43, hash), reorg, nil, pdp.ErrTxRejected, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				id := types.NewBigInt(7)
				reader := &fakeFWSSDataSetReader{info: matchingRecoveryDataSetInfo(testProvider(), types.NewBigInt(42), id)}
				url := "https://sp.example.com/pdp/data-sets/created/" + chainCheckTx
				client := &fakePDPProviderClient{
					createAndAddFn: func(context.Context, common.Address, []pdp.AddPieceInput, []byte) (*pdp.CreateDataSetResult, error) {
						return &pdp.CreateDataSetResult{TxHash: common.HexToHash(chainCheckTx), StatusURL: url}, nil
					},
					getCreateAndAddFn: func(context.Context, string) (*pdp.CreateAndAddPiecesStatus, error) {
						if reader.addedCalls == 0 {
							return tc.first, tc.firstErr
						}
						reader.addedFn = recordedPieces(42, 8, 9)
						return tc.next, tc.nextErr
					},
				}
				target := mustWritableProviderContext(t, client, WithFWSSDataSetReader(reader))
				ctx, cancel := context.WithTimeout(t.Context(), 2*commitPollInterval)
				defer cancel()
				res, err := target.CreateAndAdd(ctx, CreateAndAddRequest{Pieces: compactTestPieces(t, 2), ClientDataSetID: &id})
				if tc.conflict {
					recovery, ok := errors.AsType[*CommitRecoveryError](err)
					if res != nil || !ok || !errors.Is(err, ErrDataSetCorrelationConflict) {
						t.Fatalf("result=%+v error=%v, want a recoverable target conflict", res, err)
					}
					if sub := recovery.Submission(); sub == nil || sub.StatusURL != url || sub.Nonce == nil || len(sub.PieceCIDs) != 2 {
						t.Fatalf("missing batch handle: %+v", sub)
					}
					return
				}
				if err != nil || res == nil || res.ConfirmedTransactionID != tc.wantHash || !res.DataSet.DataSetID().Equal(types.NewBigInt(42)) {
					t.Fatalf("result=%+v error=%v, want data set 42 and hash %q", res, err, tc.wantHash)
				}
			})
		})
	}
}

func TestBatchGetPartialCreate(t *testing.T) {
	id := types.NewBigInt(7)
	reader := &fakeFWSSDataSetReader{info: matchingRecoveryDataSetInfo(testProvider(), types.NewBigInt(42), id), addedFn: recordedPieces(42, 8, 9)}
	var addErr error
	client := &fakePDPProviderClient{getCreateAndAddFn: func(context.Context, string) (*pdp.CreateAndAddPiecesStatus, error) {
		return partialBatchCreate(43, common.HexToHash("0xbb")), addErr
	}}
	target := mustWritableProviderContext(t, client, WithFWSSDataSetReader(reader))
	url := "https://sp.example.com/pdp/data-sets/created/" + chainCheckTx
	opt := WithCommitNonce(types.NewBigInt(99), 2)
	status, err := target.GetCreateAndAddStatus(t.Context(), url, id, opt)
	if err != nil || status == nil || status.State != CommitStatePending || status.DataSet != nil || reader.addedCalls != 0 {
		t.Fatalf("status=%+v error=%v reads=%d, want pending without a target or chain read", status, err, reader.addedCalls)
	}
	addErr = errors.New("add status unavailable")
	status, err = target.GetCreateAndAddStatus(t.Context(), url, id, opt)
	if status != nil || !errors.Is(err, ErrDataSetCorrelationConflict) || reader.addedCalls != 1 {
		t.Fatalf("status=%+v error=%v reads=%d, want target conflict", status, err, reader.addedCalls)
	}
}

func TestBatchCancelDuringAddQuery(t *testing.T) {
	for _, id := range []uint64{42, 43} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			clientID := types.NewBigInt(7)
			reader := &fakeFWSSDataSetReader{info: matchingRecoveryDataSetInfo(testProvider(), types.NewBigInt(42), clientID), addedFn: recordedPieces(42, 8, 9)}
			client := &fakePDPProviderClient{getCreateAndAddFn: func(round context.Context, _ string) (*pdp.CreateAndAddPiecesStatus, error) {
				if reader.addedCalls == 0 {
					return &pdp.CreateAndAddPiecesStatus{Create: &pdp.CreateDataSetStatus{
						CreateMessageHash: common.HexToHash(chainCheckTx), TxStatus: "pending",
					}}, nil
				}
				cancel()
				return partialBatchCreate(id, common.HexToHash("0xcc")), round.Err()
			}}
			target := mustWritableProviderContext(t, client, WithFWSSDataSetReader(reader))
			url := "https://sp.example.com/pdp/data-sets/created/" + chainCheckTx
			res, err := target.WaitForCreateAndAdd(ctx, url, clientID, WithCommitNonce(types.NewBigInt(99), 2))
			if id == 43 {
				if res != nil || !errors.Is(err, context.Canceled) {
					t.Fatalf("result=%+v error=%v, want cancellation without the old target", res, err)
				}
			} else if err != nil || res == nil || res.ConfirmedTransactionID != "" || !res.DataSet.DataSetID().Equal(types.NewBigInt(42)) {
				t.Fatalf("result=%+v error=%v, want the chain result", res, err)
			}
		})
	}
}

func TestBatchCancelWhileRecheckingChangedDataSet(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		reader := &fakeFWSSDataSetReader{}
		reader.addedFn = func(round context.Context, payer common.Address, nonce types.BigInt, count int) (*warmstorage.AddedPieces, error) {
			switch reader.addedCalls {
			case 1:
				return recordedPieces(42, 8, 9)(round, payer, nonce, count)
			case 2:
				return recordedPieces(43, 8, 9)(round, payer, nonce, count)
			default:
				cancel()
				return nil, round.Err()
			}
		}
		clientID := types.NewBigInt(7)
		reader.infoFn = func(_ context.Context, id types.BigInt) (*warmstorage.DataSetInfo, error) {
			info := matchingRecoveryDataSetInfo(testProvider(), id, clientID)
			if id.Equal(types.NewBigInt(43)) {
				info.ClientDataSetID = types.NewBigInt(8)
			}
			return info, nil
		}
		client := &fakePDPProviderClient{getCreateAndAddFn: func(context.Context, string) (*pdp.CreateAndAddPiecesStatus, error) {
			return &pdp.CreateAndAddPiecesStatus{Create: &pdp.CreateDataSetStatus{
				CreateMessageHash: common.HexToHash(chainCheckTx), TxStatus: "pending",
			}}, nil
		}}
		target := mustWritableProviderContext(t, client, WithFWSSDataSetReader(reader))
		url := "https://sp.example.com/pdp/data-sets/created/" + chainCheckTx
		res, err := target.WaitForCreateAndAdd(ctx, url, clientID, WithCommitNonce(types.NewBigInt(99), 2))
		if res != nil || !errors.Is(err, context.Canceled) || reader.addedCalls != 3 {
			t.Fatalf("result=%+v err=%v reads=%d, want cancellation without the old data set", res, err, reader.addedCalls)
		}
	})
}

func TestBatchCancelAfterVerifiedPending(t *testing.T) {
	for _, stage := range []string{"interval", "provider query", "record query", "unverified success"} {
		t.Run(stage, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				reader := &fakeFWSSDataSetReader{}
				reader.addedFn = func(round context.Context, payer common.Address, nonce types.BigInt, count int) (*warmstorage.AddedPieces, error) {
					if reader.addedCalls == 1 {
						return recordedPieces(42, 8, 9)(round, payer, nonce, count)
					}
					cancel()
					return nil, round.Err()
				}
				client := &fakePDPProviderClient{getAddedFn: func(round context.Context, _ string) (*pdp.AddPiecesStatus, error) {
					if reader.addedCalls > 0 {
						switch stage {
						case "provider query":
							cancel()
							return nil, round.Err()
						case "unverified success":
							return confirmedAddStatus(common.HexToHash("0xbb"), 18, 19), nil
						}
					}
					return pendingAddStatus(), nil
				}}
				target := chainCheckDataSetContext(t, client, reader)
				if stage == "interval" {
					time.AfterFunc(commitPollInterval/2, cancel)
				}
				res, err := target.WaitForCommit(ctx, chainCheckStatusURL(), WithCommitNonce(types.NewBigInt(99), 2))
				if stage == "unverified success" {
					if res != nil || !errors.Is(err, context.Canceled) {
						t.Fatalf("result=%+v err=%v, want cancellation without stale IDs", res, err)
					}
					return
				}
				if err != nil || res == nil || res.ConfirmedTransactionID != "" {
					t.Fatalf("result=%+v err=%v, want verified chain result", res, err)
				}
				assertPieceIDs(t, res.PieceIDs, 8, 9)
			})
		})
	}
}

func TestGetCommitStatusCanceledDuringProviderQuery(t *testing.T) {
	for _, count := range []int{1, 2} {
		ctx, cancel := context.WithCancel(t.Context())
		reader := &fakeFWSSDataSetReader{}
		client := &fakePDPProviderClient{getAddedFn: func(context.Context, string) (*pdp.AddPiecesStatus, error) {
			cancel()
			return nil, &pdp.HTTPError{StatusCode: 429, RetryAfter: time.Minute}
		}}
		target := chainCheckDataSetContext(t, client, reader)
		status, err := target.GetCommitStatus(ctx, chainCheckStatusURL(), WithCommitNonce(types.NewBigInt(99), count))
		cancel()
		resp, ok := errors.AsType[*pdp.HTTPError](err)
		if status != nil || !errors.Is(err, context.Canceled) || !ok || resp.RetryAfter != time.Minute || reader.addedCalls != 0 {
			t.Fatalf("count=%d status=%+v err=%v reads=%d, want cancellation and provider error without a read", count, status, err, reader.addedCalls)
		}
	}
}

func TestBatchQueryRetainsProviderAndReaderFailures(t *testing.T) {
	for _, mode := range []string{"get", "canceled get", "closed reader", "round timeout"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), commitPollInterval+time.Second)
				defer cancel()
				spErr := &pdp.HTTPError{StatusCode: 503, RetryAfter: time.Minute}
				rpcErr := errors.New("chain unavailable")
				switch mode {
				case "closed reader":
					rpcErr = warmstorage.ErrClosed
				case "canceled get":
					rpcErr = context.Canceled
				}
				reader := &fakeFWSSDataSetReader{}
				reader.addedFn = func(context.Context, common.Address, types.BigInt, int) (*warmstorage.AddedPieces, error) {
					if mode == "round timeout" && reader.addedCalls == 1 {
						return nil, warmstorage.ErrNotFound
					}
					if mode == "canceled get" {
						cancel()
					}
					return nil, rpcErr
				}
				client := &fakePDPProviderClient{getAddedFn: func(ctx context.Context, _ string) (*pdp.AddPiecesStatus, error) {
					if reader.addedCalls == 0 {
						return nil, spErr
					}
					<-ctx.Done()
					return nil, ctx.Err()
				}}
				target := chainCheckDataSetContext(t, client, reader)
				opt := WithCommitNonce(types.NewBigInt(99), 2)
				var err error
				if mode == "get" || mode == "canceled get" {
					_, err = target.GetCommitStatus(ctx, chainCheckStatusURL(), opt)
				} else {
					_, err = target.WaitForCommit(ctx, chainCheckStatusURL(), opt)
				}
				httpErr, ok := errors.AsType[*pdp.HTTPError](err)
				if !ok || httpErr.RetryAfter != time.Minute || !errors.Is(err, rpcErr) || errors.Is(err, context.DeadlineExceeded) != (mode == "round timeout") {
					t.Fatalf("expected provider and reader errors, got %v", err)
				}
			})
		})
	}
}

func TestBatchAppendToWrongDataSet(t *testing.T) {
	for _, tc := range []struct {
		name         string
		recordID     uint64
		wantConflict bool
	}{
		{"not visible", 0, false},
		{"record matches target", 42, true},
		{"record matches provider", 43, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := &fakeFWSSDataSetReader{}
			if tc.recordID != 0 {
				reader.addedFn = recordedPieces(tc.recordID, 8, 9)
			}
			client := &fakePDPProviderClient{
				addPiecesFn: func(context.Context, types.BigInt, []pdp.AddPieceInput, []byte) (*pdp.AddPiecesResult, error) {
					return &pdp.AddPiecesResult{TxHash: common.HexToHash(chainCheckTx), StatusURL: chainCheckStatusURL()}, nil
				},
				getAddedFn: func(context.Context, string) (*pdp.AddPiecesStatus, error) {
					s := confirmedAddStatus(common.HexToHash("0xbb"), 8, 9)
					s.DataSetID = types.NewBigInt(43)
					return s, nil
				},
			}
			target := chainCheckDataSetContext(t, client, reader)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			res, err := target.Commit(ctx, CommitRequest{Pieces: compactTestPieces(t, 2)})
			recovery, ok := errors.AsType[*CommitRecoveryError](err)
			if res != nil || !ok || recovery.Submission() == nil || !errors.Is(err, pdp.ErrInvalidStatus) ||
				errors.Is(err, ErrDataSetCorrelationConflict) != tc.wantConflict || reader.addedCalls != 1 {
				t.Fatalf("Commit result=%+v err=%v reads=%d", res, err, reader.addedCalls)
			}
			sub := recovery.Submission()
			status, err := target.GetCommitStatus(ctx, sub.StatusURL, WithCommitNonce(*sub.Nonce, len(sub.PieceCIDs)))
			if status != nil || !errors.Is(err, pdp.ErrInvalidStatus) || errors.Is(err, ErrDataSetCorrelationConflict) != tc.wantConflict || reader.addedCalls != 2 {
				t.Fatalf("GetCommitStatus result=%+v err=%v reads=%d", status, err, reader.addedCalls)
			}
		})
	}
}

func TestLegacyOversizedStatusSkipsNonceLookup(t *testing.T) {
	ids := make([]uint64, pdp.MaxLegacyAddPiecesBatchSize+1)
	for i := range ids {
		ids[i] = uint64(i)
	}
	for _, tc := range []struct {
		name       string
		id         uint64
		count      int
		withReader bool
	}{
		{"single", 42, 1, true},
		{"batch", 42, 2, true},
		{"wrong data set", 43, 2, true},
		{"provider only", 42, 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &fakePDPProviderClient{getAddedFn: func(context.Context, string) (*pdp.AddPiecesStatus, error) {
				s := confirmedAddStatus(common.HexToHash("0xbb"), ids...)
				s.DataSetID = types.NewBigInt(tc.id)
				return s, nil
			}}
			reader := &fakeFWSSDataSetReader{addedFn: recordedPieces(42, ids[:tc.count]...)}
			ref := testDataSetRef(types.NewBigInt(42), types.NewBigInt(7))
			opts := []ContextOption{WithLegacyPieceStorageIDLimit(100)}
			if tc.withReader {
				opts = append(opts, WithFWSSDataSetReader(reader))
			}
			target := mustWritableDataSetContext(t, client, ref, opts...)
			opt := WithCommitNonce(types.NewBigInt(99), tc.count)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			status, getErr := target.GetCommitStatus(ctx, chainCheckStatusURL(), opt)
			result, waitErr := target.WaitForCommit(ctx, chainCheckStatusURL(), opt)
			for _, err := range []error{getErr, waitErr} {
				if !errors.Is(err, pdp.ErrInvalidStatus) || !errors.Is(err, pdp.ErrTooManyPieces) || errors.Is(err, ErrInvalidArgument) {
					t.Errorf("error=%v, want an oversized provider response", err)
				}
			}
			if status != nil || result != nil || reader.addedCalls != 0 {
				t.Fatalf("status=%+v result=%+v reads=%d", status, result, reader.addedCalls)
			}
		})
	}
}

func TestBatchCreateIdentityRecheck(t *testing.T) {
	rpcErr := errors.New("rpc unavailable")
	for _, tc := range []struct {
		name         string
		nonceErr     error
		infoErr      error
		secondPieces []uint64
		secondID     uint64
		want         error
	}{
		{name: "nonce error", nonceErr: rpcErr, want: rpcErr},
		{name: "identity error", infoErr: rpcErr, want: rpcErr},
		{name: "nonce closed", nonceErr: warmstorage.ErrClosed, want: warmstorage.ErrClosed},
		{name: "identity closed", infoErr: warmstorage.ErrClosed, want: warmstorage.ErrClosed},
		{name: "uninitialized reader", infoErr: warmstorage.ErrUninitialized, want: warmstorage.ErrUninitialized},
		{name: "nonce disappeared", nonceErr: warmstorage.ErrNotFound},
		{name: "identity disappeared", infoErr: warmstorage.ErrNotFound},
		{name: "nonce changed", secondPieces: []uint64{9, 10}, secondID: 8},
		{name: "identity changed", secondID: 7},
		{name: "identity repeated", secondID: 8, want: ErrDataSetCorrelationConflict},
		{name: "nonce conflict", nonceErr: warmstorage.ErrDataSetCorrelationConflict, want: ErrDataSetCorrelationConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := &fakeFWSSDataSetReader{}
			reader.addedFn = func(ctx context.Context, payer common.Address, nonce types.BigInt, count int) (*warmstorage.AddedPieces, error) {
				if reader.addedCalls == 2 && tc.nonceErr != nil {
					return nil, tc.nonceErr
				}
				if reader.addedCalls == 2 && tc.secondPieces != nil {
					return recordedPieces(42, tc.secondPieces...)(ctx, payer, nonce, count)
				}
				return recordedPieces(42, 8, 9)(ctx, payer, nonce, count)
			}
			reader.infoFn = func(_ context.Context, id types.BigInt) (*warmstorage.DataSetInfo, error) {
				if reader.calls == 1 {
					return matchingRecoveryDataSetInfo(testProvider(), id, types.NewBigInt(8)), nil
				}
				if tc.infoErr != nil {
					return nil, tc.infoErr
				}
				return matchingRecoveryDataSetInfo(testProvider(), id, types.NewBigInt(tc.secondID)), nil
			}
			client := &fakePDPProviderClient{getCreateAndAddFn: func(context.Context, string) (*pdp.CreateAndAddPiecesStatus, error) {
				return batchCreateStatus(common.HexToHash("0xbb")), nil
			}}
			target := mustWritableProviderContext(t, client, WithFWSSDataSetReader(reader))
			url := "https://sp.example.com/pdp/data-sets/created/" + chainCheckTx
			opt := WithCommitNonce(types.NewBigInt(99), 2)
			status, err := target.GetCreateAndAddStatus(t.Context(), url, types.NewBigInt(7), opt)
			if !errors.Is(err, tc.want) || reader.addedCalls != 2 {
				t.Fatalf("status=%+v err=%v reads=%d, want %v", status, err, reader.addedCalls, tc.want)
			}
			if err == nil && (status == nil || status.State != CommitStatePending || len(status.PieceIDs) != 0) {
				t.Fatalf("unverified status=%+v, want pending", status)
			}
			if tc.want != nil && !errors.Is(tc.want, rpcErr) {
				reader.calls, reader.addedCalls = 0, 0
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				res, err := target.WaitForCreateAndAdd(ctx, url, types.NewBigInt(7), opt)
				if res != nil || !errors.Is(err, tc.want) || ctx.Err() != nil {
					t.Fatalf("result=%+v error=%v, want %v without retrying", res, err, tc.want)
				}
			}
		})
	}
}
