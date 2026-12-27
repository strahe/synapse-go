package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ipfs/go-cid"

	"github.com/strahe/synapse-go/pdp"
	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

func TestDirectUploadSharesDataSetsWithinTheReceivingService(t *testing.T) {
	sp := newDirectUploadSP(t, 58)
	a, b := sp.target, sp.newTarget(t, sp.target.GetProviderInfo())
	svc := mustNewService(t, Options{ContextSelector: &fakeContextSelector{
		providerFn: func(context.Context, SelectProviderContextOptions) (*ProviderContext, error) {
			return b, nil
		},
	}})

	sp.upload(t, nil, a, 'a', true)
	first := *sp.reader.info
	sp.upload(t, nil, a, 'b', false)
	sp.reader.info.DataSetID = testID(258)
	sp.upload(t, nil, b, 'c', true)
	second := *sp.reader.info
	if first.ClientDataSetID.Equal(second.ClientDataSetID) {
		t.Fatal("standalone contexts shared a client data set ID")
	}

	sp.reader.info.DataSetID = testID(358)
	sp.upload(t, svc, a, 'd', true)
	if id := sp.reader.info.ClientDataSetID; id.Equal(first.ClientDataSetID) || id.Equal(second.ClientDataSetID) {
		t.Fatal("service reused a standalone client data set ID")
	}
	sp.upload(t, svc, b, 'e', false)
	selected, err := svc.SelectProviderContext(t.Context(), SelectProviderContextOptions{})
	if err != nil {
		t.Fatal(err)
	}
	sp.upload(t, nil, selected, 'f', false)

	*sp.reader.info = first
	sp.upload(t, nil, a, 'g', false)
	*sp.reader.info = second
	sp.upload(t, nil, b, 'h', false)
}

func TestDirectUploadSkipsRecoveryAfterLocalValidationFailure(t *testing.T) {
	for _, mode := range []string{"service", "standalone"} {
		t.Run(mode, func(t *testing.T) {
			sp := newDirectUploadSP(t, 58)
			sp.reader.findInfo, sp.reader.findErr = nil, io.ErrUnexpectedEOF
			var svc *Service
			if mode == "service" {
				svc = mustNewService(t, Options{})
			}
			sp.uploadInvalidMetadata(t, svc)
			sp.upload(t, svc, sp.target, 'b', true)
			if sp.reader.findCalls != 0 {
				t.Fatalf("lookups = %d, want none for an unsent create", sp.reader.findCalls)
			}
		})
	}
}

func (sp *directUploadSP) uploadInvalidMetadata(t *testing.T, svc *Service) {
	t.Helper()
	data := bytes.NewReader(bytes.Repeat([]byte{'b'}, 127))
	invalid := map[string]string{"a": "1", "b": "2", "c": "3", "d": "4"}
	var err error
	if svc == nil {
		_, err = sp.target.Upload(t.Context(), data, &ContextUploadOptions{PieceMetadata: invalid})
	} else {
		_, err = svc.UploadToContexts(t.Context(), data, []StorageContext{sp.target}, &UploadToContextsOptions{PieceMetadata: invalid})
	}
	if _, ok := errors.AsType[*CommitError](err); !ok || len(sp.writes) != 0 {
		t.Fatalf("expected local commit failure, got %v and %d writes", err, len(sp.writes))
	}
}

func TestDirectUploadChecksForDataSetAfterProviderRejection(t *testing.T) {
	sp := newDirectUploadSP(t, 58)
	sp.client.createAndAddFn = func(context.Context, common.Address, []pdp.AddPieceInput, []byte) (*pdp.CreateDataSetResult, error) {
		return nil, pdp.ErrTxRejected
	}
	sp.reader.findInfo, sp.reader.findErr = nil, io.ErrUnexpectedEOF
	for _, want := range []error{pdp.ErrTxRejected, io.ErrUnexpectedEOF} {
		_, err := sp.target.Upload(t.Context(), bytes.NewReader(bytes.Repeat([]byte{'a'}, 127)), nil)
		if !errors.Is(err, want) {
			t.Fatalf("upload error = %v, want %v", err, want)
		}
	}
}

func TestDirectUploadRetriesAfterTermination(t *testing.T) {
	for _, mode := range []string{"standalone", "service"} {
		for _, outcome := range []string{"confirmed", "canceled after submission"} {
			t.Run(mode+"/"+outcome, func(t *testing.T) {
				var svc *Service
				if mode == "service" {
					svc = mustNewService(t, Options{})
				}
				checkDirectUploadRetry(t, svc, outcome == "confirmed")
			})
		}
	}
}

func checkDirectUploadRetry(t *testing.T, svc *Service, confirmed bool) {
	t.Helper()
	sp := newDirectUploadSP(t, 58)
	sp.upload(t, svc, sp.target, 'a', true)
	active := *sp.reader.info
	sp.reader.snapshotFn = func(context.Context, types.BigInt) (*warmstorage.DataSetInfo, map[string]string, error) {
		return &active, map[string]string{}, nil
	}
	var terminated int
	sp.reader.infoFn = func(_ context.Context, id types.BigInt) (*warmstorage.DataSetInfo, error) {
		if !id.Equal(active.DataSetID) {
			return sp.reader.info, nil
		}
		terminated++
		ended := active
		ended.PDPEndEpoch = 42
		sp.reader.info.DataSetID = testID(258)
		return &ended, nil
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if !confirmed {
		sp.client.waitForCreateAndAddFn = func(context.Context, string, time.Duration) (*pdp.AddPiecesStatus, error) {
			cancel()
			return nil, ctx.Err()
		}
	}

	result, err := tryDirectUpload(ctx, svc, sp.target, 'b')
	if terminated != 1 || len(sp.writes) != 2 || !sp.writes[1].create || sp.reader.info.ClientDataSetID.Equal(active.ClientDataSetID) {
		t.Fatalf("expected one retry with a fresh client data set ID, got %d termination checks, %d writes, err=%v", terminated, len(sp.writes), err)
	}
	var first FailedAttempt
	if confirmed {
		if err != nil || result == nil || !result.Complete || len(result.Copies) != 1 || !result.Copies[0].IsNewDataSet ||
			!sp.writes[1].piece.Equals(result.PieceCID) || !result.Copies[0].DataSetID.Equal(sp.reader.info.DataSetID) || len(result.FailedAttempts) != 1 {
			t.Fatalf("expected one failure before success, got %+v, %v", result, err)
		}
		first = result.FailedAttempts[0]
	} else {
		commit, ok := errors.AsType[*CommitError](err)
		if result != nil || !ok || !errors.Is(err, context.Canceled) || len(commit.FailedAttempts) != 2 {
			t.Fatalf("expected two failed attempts, got %+v, %+v", result, commit)
		}
		first = commit.FailedAttempts[0]
		last := commit.FailedAttempts[1]
		sub := last.Submission
		recovery, ok := errors.AsType[*CommitRecoveryError](err)
		if !ok || !errors.Is(last.Err, recovery) || sub == nil || sub.StatusURL == "" || sub.ClientDataSetID == nil ||
			!sub.ClientDataSetID.Equal(sp.reader.info.ClientDataSetID) {
			t.Fatalf("missing recovery handle for canceled retry: %+v", last)
		}
	}
	if first.Submission != nil || first.Stage != CopyStageCommit || first.Role != CopyRolePrimary ||
		!first.Explicit || !first.ProviderID.Equal(sp.target.ProviderID()) {
		t.Fatalf("expected an unsent primary commit: %+v", first)
	}
	requireDataSetPDPPaymentTerminated(t, first.Err, active.DataSetID, 42)
}

func tryDirectUpload(ctx context.Context, svc *Service, target *ProviderContext, value byte) (*UploadResult, error) {
	r := bytes.NewReader(bytes.Repeat([]byte{value}, 127))
	if svc == nil {
		return target.Upload(ctx, r, nil)
	}
	return svc.UploadToContexts(ctx, r, []StorageContext{target}, nil)
}

func (sp *directUploadSP) upload(t *testing.T, svc *Service, target *ProviderContext, value byte, create bool) {
	t.Helper()
	before := len(sp.writes)
	result, err := tryDirectUpload(t.Context(), svc, target, value)
	if err != nil || result == nil || !result.Complete || len(result.Copies) != 1 {
		t.Fatalf("upload %q: result=%+v err=%v", value, result, err)
	}
	if len(sp.writes) != before+1 || sp.writes[before].create != create || !sp.writes[before].piece.Equals(result.PieceCID) ||
		result.Copies[0].IsNewDataSet != create || !result.Copies[0].DataSetID.Equal(sp.reader.info.DataSetID) {
		t.Fatalf("upload %q: got %+v and %d writes, want one write to %s with create=%t", value, result.Copies[0], len(sp.writes)-before, sp.reader.info.DataSetID, create)
	}
}

func TestDirectUploadReusesTargetsInReverseOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc := mustNewService(t, Options{CommitConcurrency: 1})
		a, b := newDirectUploadSP(t, 58), newDirectUploadSP(t, 12)
		release := make(chan struct{})
		a.confirmCreate = release

		first := startDirectUpload(t.Context(), svc, 'a', a.target, b.target)
		synctest.Wait()
		second := startDirectUpload(t.Context(), svc, 'b', b.target, a.target)
		synctest.Wait()
		close(release)

		for _, upload := range []<-chan sharedServiceUploadOutcome{first, second} {
			out := awaitPipeline(t, upload)
			if out.err != nil || out.result == nil || !out.result.Complete || len(out.result.Copies) != 2 {
				t.Fatalf("result=%+v err=%v, want two confirmed copies", out.result, out.err)
			}
		}
		for _, sp := range []*directUploadSP{a, b} {
			if len(sp.writes) != 2 || !sp.writes[0].create || sp.writes[1].create ||
				sp.writes[0].piece.Equals(sp.writes[1].piece) {
				t.Fatalf("SP %s: expected a create and an append for different pieces", sp.target.ProviderID())
			}
			sp.checkPullCommit(t)
		}
	})
}

func TestDirectUploadPreservesPullRecoveryAcrossUnsentCommits(t *testing.T) {
	svc := mustNewService(t, Options{})
	primary, secondary := newDirectUploadSP(t, 58), newDirectUploadSP(t, 12)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, err := svc.UploadToContexts(ctx, bytes.NewReader(bytes.Repeat([]byte{'a'}, 127)), []StorageContext{primary.target, secondary.target}, &UploadToContextsOptions{
		OnCopyComplete: func(types.BigInt, cid.Cid) { cancel() },
	})
	if (err != nil && !errors.Is(err, context.Canceled)) || len(secondary.pulls) != 1 || len(secondary.writes) != 0 {
		t.Fatalf("expected cancellation after the pull but before the secondary commit, got %v", err)
	}
	id, err := decodeCreateAndAddIdentity("test", secondary.pulls[0].ExtraData, testPayer(), false, ReadPublic)
	if err != nil {
		t.Fatal(err)
	}

	secondary.reader.findInfo, secondary.reader.findErr = nil, warmstorage.ErrNotFound
	secondary.uploadInvalidMetadata(t, svc)
	if !secondary.reader.gotClientDataSetID.Equal(*id) {
		t.Fatalf("lookup ID = %s, want %s from pull", secondary.reader.gotClientDataSetID, id)
	}
	secondary.reader.info.ClientDataSetID = *id
	secondary.reader.findInfo, secondary.reader.findErr = secondary.reader.info, nil
	secondary.upload(t, svc, secondary.target, 'b', false)
}

func TestDirectUploadRecoversInterruptedPull(t *testing.T) {
	for _, tc := range []struct {
		name  string
		found bool
		cause error
	}{
		{"timeout with visible data set", true, context.DeadlineExceeded},
		{"canceled with no record", false, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				svc := mustNewService(t, Options{CommitConcurrency: 1})
				primary, secondary := newDirectUploadSP(t, 58), newDirectUploadSP(t, 12)
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				var interrupted pdp.PullRequest
				pull := secondary.client.waitForPullFn
				secondary.client.waitForPullFn = func(ctx context.Context, req pdp.PullRequest) (*pdp.PullResult, error) {
					interrupted = req
					interrupted.ExtraData = bytes.Clone(req.ExtraData)
					<-ctx.Done()
					return nil, ctx.Err()
				}
				first := startDirectUpload(ctx, svc, 'a', primary.target, secondary.target)
				synctest.Wait()
				original, err := decodeCreateAndAddIdentity("test", interrupted.ExtraData, testPayer(), false, ReadPublic)
				if err != nil || interrupted.DataSetID != nil || len(interrupted.Pieces) != 1 {
					t.Fatalf("expected a create authorization before interruption: %v", err)
				}

				pullStarted := make(chan struct{}, 1)
				secondary.client.waitForPullFn = func(ctx context.Context, req pdp.PullRequest) (*pdp.PullResult, error) {
					pullStarted <- struct{}{}
					if secondary.reader.findCalls == 0 {
						t.Error("authorized another pull before looking up the first client data set ID")
					}
					return pull(ctx, req)
				}
				secondary.reader.info.ClientDataSetID = *original
				secondary.reader.findFn = func(_ context.Context, payer common.Address, id types.BigInt) (*warmstorage.DataSetInfo, error) {
					if payer != testPayer() || !id.Equal(*original) {
						t.Errorf("lookup payer=%s id=%s, want %s and %s", payer, id, testPayer(), original)
					}
					if !tc.found {
						return nil, warmstorage.ErrNotFound
					}
					return secondary.reader.info, nil
				}
				waiter := startDirectUpload(t.Context(), svc, 'b', primary.target, secondary.target)
				synctest.Wait()
				if len(pullStarted) != 0 || len(waiter) != 0 {
					t.Fatal("second upload did not wait for the first pull")
				}
				if errors.Is(tc.cause, context.Canceled) {
					cancel()
				}
				failed := awaitPipeline(t, first)
				if failed.err != nil || failed.result == nil || !failed.result.PartialSuccess() || len(failed.result.FailedAttempts) != 1 ||
					failed.result.FailedAttempts[0].Stage != CopyStagePull || !errors.Is(failed.result.FailedAttempts[0].Err, tc.cause) {
					t.Fatalf("result=%+v err=%v, want interrupted secondary pull", failed.result, failed.err)
				}
				next := awaitPipeline(t, waiter)
				if next.err != nil || next.result == nil || !next.result.Complete || len(secondary.writes) != 1 || secondary.reader.findCalls == 0 {
					t.Fatalf("result=%+v err=%v, writes=%d lookups=%d", next.result, next.err, len(secondary.writes), secondary.reader.findCalls)
				}
				secondary.checkPullCommit(t)
				write := secondary.writes[0]
				if write.create == tc.found || !write.piece.Equals(next.result.PieceCID) || write.piece.Equals(interrupted.Pieces[0].PieceCID) {
					t.Fatalf("recovery create=%t piece=%s, want create=%t piece=%s", write.create, write.piece, !tc.found, next.result.PieceCID)
				}
				if write.create && !secondary.reader.info.ClientDataSetID.Equal(*original) {
					t.Fatal("changed the client data set ID after a missing record")
				}
				if signedAddPiecesNonce(t, true, interrupted.ExtraData).Cmp(signedAddPiecesNonce(t, write.create, write.auth)) == 0 {
					t.Fatal("reused the interrupted pull's write nonce")
				}
			})
		})
	}
}

func TestBatchedUploadRecoversInterruptedPull(t *testing.T) {
	svc := mustNewService(t, Options{UploadBatcher: chainCheckUploadBatcher(t)})
	primary, secondary := newDirectUploadSP(t, 58), newDirectUploadSP(t, 12)
	var auth []byte
	secondary.client.waitForPullFn = func(_ context.Context, req pdp.PullRequest) (*pdp.PullResult, error) {
		auth = bytes.Clone(req.ExtraData)
		return nil, context.DeadlineExceeded
	}
	targets := []StorageContext{primary.target, secondary.target}
	first, err := svc.UploadToContexts(t.Context(), bytes.NewReader(bytes.Repeat([]byte{'a'}, 127)), targets, nil)
	if err != nil || first == nil || !first.PartialSuccess() || len(first.FailedAttempts) != 1 ||
		first.FailedAttempts[0].Stage != CopyStagePull || !errors.Is(first.FailedAttempts[0].Err, context.DeadlineExceeded) || len(secondary.writes) != 0 {
		t.Fatalf("expected a failed pull without a secondary commit, got %+v, %v", first, err)
	}
	original, err := decodeCreateAndAddIdentity("test", auth, testPayer(), false, ReadPublic)
	if err != nil {
		t.Fatal(err)
	}
	reader := secondary.reader
	reader.info.ClientDataSetID = *original
	next, err := svc.UploadToContexts(t.Context(), bytes.NewReader(bytes.Repeat([]byte{'b'}, 127)), targets[1:], nil)
	if err != nil || next == nil || !next.Complete || len(next.Copies) != 1 || !next.Copies[0].DataSetID.Equal(reader.info.DataSetID) ||
		len(secondary.writes) != 1 || secondary.writes[0].create {
		t.Fatalf("expected an append to the recovered data set, got %+v, %v", next, err)
	}
	if reader.gotPayer != testPayer() || !reader.gotClientDataSetID.Equal(*original) {
		t.Fatalf("lookup payer=%s id=%s, want %s and %s", reader.gotPayer, reader.gotClientDataSetID, testPayer(), original)
	}
}

func startDirectUpload(ctx context.Context, svc *Service, value byte, targets ...StorageContext) <-chan sharedServiceUploadOutcome {
	done := make(chan sharedServiceUploadOutcome, 1)
	go func() {
		result, err := svc.UploadToContexts(ctx, bytes.NewReader(bytes.Repeat([]byte{value}, 127)), targets, nil)
		done <- sharedServiceUploadOutcome{result: result, err: err}
	}()
	return done
}

type directUploadWrite struct {
	create bool
	piece  cid.Cid
	auth   []byte
}

type directUploadSP struct {
	target        *ProviderContext
	client        *fakePDPProviderClient
	reader        *fakeFWSSDataSetReader
	confirmCreate <-chan struct{}
	pulls         []pdp.PullRequest
	writes        []directUploadWrite
}

func newDirectUploadSP(t *testing.T, id uint64) *directUploadSP {
	t.Helper()
	provider := buildProvider(testPDPProvider(testID(id), fmt.Sprintf("https://sp-%d.example.com", id)))
	info := activePrepareDataSetInfo(testID(id + 100))
	info.ProviderID = provider.ID
	sp := &directUploadSP{reader: &fakeFWSSDataSetReader{info: info, findInfo: info}}
	createTx, addTx := common.HexToHash("0x01"), common.HexToHash("0x02")
	sp.client = &fakePDPProviderClient{
		uploadStreamingFn: streamBatchTestPiece,
		waitForPieceFn:    func(context.Context, cid.Cid, time.Duration) error { return nil },
		waitForPullFn: func(_ context.Context, req pdp.PullRequest) (*pdp.PullResult, error) {
			req.ExtraData = bytes.Clone(req.ExtraData)
			sp.pulls = append(sp.pulls, req)
			return completePullResult(req), nil
		},
		createAndAddFn: func(_ context.Context, _ common.Address, pieces []pdp.AddPieceInput, auth []byte) (*pdp.CreateDataSetResult, error) {
			clientID, err := decodeCreateAndAddIdentity("test", auth, testPayer(), false, ReadPublic)
			if err != nil {
				return nil, err
			}
			info.ClientDataSetID = *clientID
			sp.writes = append(sp.writes, directUploadWrite{true, pieces[0].PieceCID, bytes.Clone(auth)})
			return &pdp.CreateDataSetResult{TxHash: createTx, StatusURL: provider.ServiceURL + "/create"}, nil
		},
		waitForCreateAndAddFn: func(context.Context, string, time.Duration) (*pdp.AddPiecesStatus, error) {
			if sp.confirmCreate != nil {
				<-sp.confirmCreate
			}
			return &pdp.AddPiecesStatus{TxHash: createTx, DataSetID: info.DataSetID, PiecesAdded: true, ConfirmedPieceIDs: []types.BigInt{testID(1)}}, nil
		},
		addPiecesFn: func(_ context.Context, dataSetID types.BigInt, pieces []pdp.AddPieceInput, auth []byte) (*pdp.AddPiecesResult, error) {
			if !dataSetID.Equal(info.DataSetID) {
				t.Errorf("append to %s, want %s", dataSetID, info.DataSetID)
			}
			sp.writes = append(sp.writes, directUploadWrite{false, pieces[0].PieceCID, bytes.Clone(auth)})
			return &pdp.AddPiecesResult{TxHash: addTx, StatusURL: provider.ServiceURL + "/add"}, nil
		},
		waitForAddedFn: func(context.Context, string, time.Duration) (*pdp.AddPiecesStatus, error) {
			return &pdp.AddPiecesStatus{TxHash: addTx, DataSetID: info.DataSetID, PiecesAdded: true, ConfirmedPieceIDs: []types.BigInt{testID(2)}}, nil
		},
	}
	sp.target = sp.newTarget(t, provider)
	return sp
}

func (sp *directUploadSP) newTarget(t *testing.T, provider Provider) *ProviderContext {
	t.Helper()
	target, err := newProviderContext(provider, sp.client, mustTestSigner(t), WithPayer(testPayer()),
		WithChainID(serviceTestIdentity().ChainID), WithRecordKeeper(testRecordKeeper()), WithFWSSDataSetReader(sp.reader))
	if err != nil {
		t.Fatal(err)
	}
	return target
}

func (sp *directUploadSP) checkPullCommit(t *testing.T) {
	t.Helper()
	if len(sp.pulls) != 1 || len(sp.pulls[0].Pieces) != 1 {
		t.Fatalf("SP %s: want one completed pull for one piece", sp.target.ProviderID())
	}
	pull := sp.pulls[0]
	for _, write := range sp.writes {
		if write.piece.Equals(pull.Pieces[0].PieceCID) && bytes.Equal(write.auth, pull.ExtraData) &&
			write.create == (pull.DataSetID == nil) && (write.create || pull.DataSetID.Equal(sp.reader.info.DataSetID)) {
			return
		}
	}
	t.Errorf("SP %s did not commit the pull's piece, target and authorization together", sp.target.ProviderID())
}

func (sp *directUploadSP) terminateOnPull() {
	pull := sp.client.waitForPullFn
	sp.client.waitForPullFn = func(ctx context.Context, req pdp.PullRequest) (*pdp.PullResult, error) {
		result, err := pull(ctx, req)
		switch {
		case req.DataSetID != nil:
			sp.reader.info.PDPEndEpoch = 42
		case req.FailOnQueueFull:
			return nil, pdp.ErrPullQueueFull
		default:
			sp.reader.info.PDPEndEpoch = 0
			sp.reader.info.DataSetID = testID(212)
		}
		return result, err
	}
}

func TestDirectUploadReauthorizesAfterSharedSetTerminates(t *testing.T) {
	svc := mustNewService(t, Options{CommitConcurrency: 1})
	primary, secondary := newDirectUploadSP(t, 58), newDirectUploadSP(t, 12)
	initial := awaitPipeline(t, startDirectUpload(t.Context(), svc, 'a', secondary.target))
	if initial.err != nil {
		t.Fatal(initial.err)
	}
	oldID := secondary.reader.info.ClientDataSetID
	oldSet := secondary.reader.info.DataSetID
	secondary.terminateOnPull()
	next := awaitPipeline(t, startDirectUpload(t.Context(), svc, 'b', primary.target, secondary.target))
	if next.err != nil || next.result == nil || !next.result.Complete || len(secondary.pulls) != 2 || len(secondary.writes) != 2 {
		t.Fatalf("result=%+v err=%v pulls=%d writes=%d", next.result, next.err, len(secondary.pulls), len(secondary.writes))
	}
	first, last := secondary.pulls[0], secondary.pulls[1]
	write := secondary.writes[1]
	if first.DataSetID == nil || !first.DataSetID.Equal(oldSet) || last.DataSetID != nil || !write.create ||
		!bytes.Equal(last.ExtraData, write.auth) || oldID.Equal(secondary.reader.info.ClientDataSetID) || !next.result.Copies[1].DataSetID.Equal(testID(212)) {
		t.Fatal("expected a fresh create authorization after the shared set terminated")
	}
}

func TestDirectUploadReauthorizesWhilePrimaryWaits(t *testing.T) {
	for _, tc := range []struct {
		name      string
		budget    int
		confirmed uint64
	}{
		{"explicit", 0, 12},
		{"automatic replacement", 3, 24},
		{"budget exhausted", 2, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				primary, secondary := newDirectUploadSP(t, 58), newDirectUploadSP(t, 12)
				spare, busy := newDirectUploadSP(t, 24), newDirectUploadSP(t, 7)
				busy.client.waitForPullFn = func(context.Context, pdp.PullRequest) (*pdp.PullResult, error) {
					return nil, pdp.ErrPullQueueFull
				}
				resolver := &fakeResolver{
					contexts:     []StorageContext{primary.target, busy.target},
					replacements: []StorageContext{secondary.target, spare.target},
				}
				svc := mustNewService(t, Options{
					Resolver: resolver, CommitConcurrency: 1, PullConcurrency: 1, MaxSecondaryAttempts: tc.budget,
				})
				secondary.upload(t, svc, secondary.target, 'p', true)
				secondary.terminateOnPull()
				release := make(chan struct{}, 1)
				defer close(release)
				primary.confirmCreate = release
				creator := startDirectUpload(t.Context(), svc, 'a', primary.target)
				synctest.Wait()
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				data := bytes.NewReader(bytes.Repeat([]byte{'b'}, 127))
				var result *UploadResult
				var err error
				if tc.budget == 0 {
					result, err = svc.UploadToContexts(ctx, data, []StorageContext{primary.target, secondary.target}, nil)
				} else {
					result, err = svc.Upload(ctx, data, &UploadOptions{Copies: 2})
				}
				if len(secondary.pulls) != 2 || secondary.pulls[0].DataSetID == nil || secondary.pulls[1].DataSetID != nil || secondary.pulls[1].FailOnQueueFull != (tc.budget != 0) {
					t.Fatalf("expected an append Pull and a fresh create Pull, got %d, err=%v", len(secondary.pulls), err)
				}
				var failures []FailedAttempt
				if tc.confirmed == 0 {
					commit, ok := errors.AsType[*CommitError](err)
					if !ok || !errors.Is(err, context.DeadlineExceeded) || result != nil || resolver.replacementCalls != 1 || len(spare.writes) != 0 {
						t.Fatalf("expected exhausted budget, got %+v, %v with %d replacements", result, err, resolver.replacementCalls)
					}
					failures = commit.FailedAttempts
				} else {
					if err != nil || !result.PartialSuccess() || result.Copies[0].Role != CopyRoleSecondary || !result.Copies[0].ProviderID.Equal(testID(tc.confirmed)) {
						t.Fatalf("expected only SP %d confirmed, got %+v, %v", tc.confirmed, result, err)
					}
					failures = result.FailedAttempts
				}
				if tc.budget != 0 {
					if len(failures) != 4 || !errors.Is(failures[0].Err, pdp.ErrPullQueueFull) || !errors.Is(failures[2].Err, pdp.ErrPullQueueFull) ||
						!failures[0].ProviderID.Equal(testID(7)) || !failures[2].ProviderID.Equal(testID(12)) {
						t.Fatalf("missing queue failures: %+v", failures)
					}
					failures = []FailedAttempt{failures[1], failures[3]}
				}
				if len(failures) != 2 || failures[0].Stage != CopyStageCommit || failures[0].Submission != nil || !failures[0].ProviderID.Equal(testID(12)) ||
					failures[1].Role != CopyRolePrimary || !errors.Is(failures[1].Err, context.DeadlineExceeded) {
					t.Fatalf("expected unsent secondary and timed-out primary: %+v", failures)
				}
				requireDataSetPDPPaymentTerminated(t, failures[0].Err, testID(112), 42)
				release <- struct{}{}
				if out := awaitPipeline(t, creator); out.err != nil {
					t.Fatal(out.err)
				}
			})
		})
	}
}

func TestDirectUploadRetryRespectsPullLimit(t *testing.T) {
	for _, tc := range []struct {
		name         string
		limit        int
		waitingFirst bool
		pulls        int
	}{
		{"free worker", 2, false, 2},
		{"sole worker busy", 1, false, 1},
		{"waiting first", 1, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				svc := mustNewService(t, Options{CommitConcurrency: 1, PullConcurrency: tc.limit})
				primary, secondary, waiting := newDirectUploadSP(t, 58), newDirectUploadSP(t, 12), newDirectUploadSP(t, 24)
				secondary.upload(t, svc, secondary.target, 'p', true)
				release := make(chan struct{}, 1)
				defer close(release)
				waiting.confirmCreate = release
				creator := startDirectUpload(t.Context(), svc, 'a', waiting.target)
				synctest.Wait()
				check := make(chan struct{})
				secondary.terminateOnPull()
				secondary.reader.infoFn = func(context.Context, types.BigInt) (*warmstorage.DataSetInfo, error) {
					if secondary.reader.info.PDPEndEpoch != 0 {
						<-check
					}
					return secondary.reader.info, nil
				}
				targets := []StorageContext{primary.target, secondary.target, waiting.target}
				if tc.waitingFirst {
					targets[1], targets[2] = targets[2], targets[1]
				}
				done := startDirectUpload(t.Context(), svc, 'b', targets...)
				synctest.Wait()
				close(check)
				synctest.Wait()
				if len(secondary.pulls) != tc.pulls || len(waiting.pulls) != 0 || len(done) != 0 {
					t.Errorf("pulls=%d want %d before the waiting target is available", len(secondary.pulls), tc.pulls)
				}
				release <- struct{}{}
				if out := awaitPipeline(t, creator); out.err != nil {
					t.Fatal(out.err)
				}
				out := awaitPipeline(t, done)
				if out.err != nil || !out.result.Complete || len(secondary.pulls) != 2 || len(secondary.writes) != 2 {
					t.Fatalf("expected successful retry, got %+v, %v", out.result, out.err)
				}
			})
		})
	}
}
