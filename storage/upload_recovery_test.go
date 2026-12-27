package storage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/big"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ipfs/go-cid"

	"github.com/strahe/synapse-go/costs"
	"github.com/strahe/synapse-go/internal/fwssrecovery"
	"github.com/strahe/synapse-go/internal/lifecycle"
	"github.com/strahe/synapse-go/pdp"
	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

func TestUploadRecoveryAfterLostCreateResponse(t *testing.T) {
	rpcErr := errors.New("RPC failed")
	for _, mode := range []string{"direct", "batched"} {
		for _, tc := range []struct {
			name                string
			record              func(types.BigInt) *warmstorage.DataSetInfo
			readErr             error
			consumedAtPreflight bool
			consumedAtCommit    bool
			wantErr             error
		}{
			{name: "empty response", wantErr: ErrDataSetCorrelationConflict},
			{name: "zero data set ID", wantErr: ErrDataSetCorrelationConflict, record: func(id types.BigInt) *warmstorage.DataSetInfo {
				return matchingRecoveryDataSetInfo(testProvider(), types.BigInt{}, id)
			}},
			{name: "wrong provider", wantErr: ErrDataSetCorrelationConflict, record: func(id types.BigInt) *warmstorage.DataSetInfo {
				info := matchingRecoveryDataSetInfo(testProvider(), types.NewBigInt(42), id)
				info.ProviderID = types.NewBigInt(2)
				return info
			}},
			{name: "unverified conflict", readErr: ErrDataSetCorrelationConflict, wantErr: ErrDataSetCorrelationConflict},
			{name: "not found with conflict", readErr: errors.Join(warmstorage.ErrNotFound, ErrDataSetCorrelationConflict), wantErr: ErrDataSetCorrelationConflict},
			{name: "not found with RPC failure", readErr: errors.Join(warmstorage.ErrNotFound, rpcErr), wantErr: rpcErr},
			{name: "not found with cancellation", readErr: errors.Join(warmstorage.ErrNotFound, context.Canceled), wantErr: context.Canceled},
			{name: "reader unavailable", readErr: ErrUninitialized, wantErr: ErrUninitialized},
			{name: "RPC failure", readErr: rpcErr, wantErr: rpcErr},
			{name: "changed mapping", readErr: errors.Join(warmstorage.ErrNotFound, fwssrecovery.ErrMappingChanged), wantErr: ErrDataSetCorrelationConflict},
			{name: "not found", readErr: warmstorage.ErrNotFound},
			{name: "record and consumed ID", consumedAtPreflight: true, wantErr: ErrDataSetCorrelationConflict, record: func(id types.BigInt) *warmstorage.DataSetInfo {
				return matchingRecoveryDataSetInfo(testProvider(), types.NewBigInt(42), id)
			}},
			{name: "consumed ID", consumedAtPreflight: true, consumedAtCommit: true},
			{name: "consumed only at commit", readErr: warmstorage.ErrNotFound, consumedAtCommit: true},
			{name: "consumed only at preflight", consumedAtPreflight: true},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				signer := &atomicStorageSigner{StorageSigner: mustTestSigner(t)}
				var batcher *UploadBatcher
				if mode == "batched" {
					batcher = mustUploadBatcher(t, serviceTestIdentity(), signer, WithUploadIdleWait(0))
				}
				calc := &stubCostCalc{out: &costs.MultiContextCosts{Ready: true}}
				svc := mustNewService(t, Options{CostCalculator: calc, UploadBatcher: batcher})
				var creates, adds int
				client := &fakePDPProviderClient{
					uploadStreamingFn: streamBatchTestPiece,
					waitForPieceFn:    func(context.Context, cid.Cid, time.Duration) error { return nil },
					createAndAddFn: func(context.Context, common.Address, []pdp.AddPieceInput, []byte) (*pdp.CreateDataSetResult, error) {
						creates++
						return nil, io.ErrUnexpectedEOF
					},
					addPiecesFn: func(context.Context, types.BigInt, []pdp.AddPieceInput, []byte) (*pdp.AddPiecesResult, error) {
						adds++
						return nil, errors.New("unexpected append")
					},
				}
				reader := &fakeFWSSDataSetReader{}
				target := mustWritableProviderContext(t, client, WithFWSSDataSetReader(reader))
				target.core.signer = signer
				targets := []StorageContext{target}
				opts := &UploadToContextsOptions{}
				upload := func(value byte) error {
					_, err := svc.UploadToContexts(t.Context(), bytes.NewReader(bytes.Repeat([]byte{value}, 127)), targets, opts)
					return err
				}
				lostCreate := func(value byte) *CommitRecoveryError {
					t.Helper()
					err := upload(value)
					recovery, ok := errors.AsType[*CommitRecoveryError](err)
					if !ok || !errors.Is(err, io.ErrUnexpectedEOF) || recovery.ClientDataSetID() == nil || recovery.Nonce() == nil || len(recovery.PieceCIDs()) != 1 {
						t.Fatalf("expected recovery information after lost response, got %v", err)
					}
					return recovery
				}
				first := lostCreate(1)
				id := *first.ClientDataSetID()
				reader.findErr = tc.readErr
				if tc.record != nil {
					reader.findInfo = tc.record(id)
				}
				consumed := &fwssrecovery.ConsumedClientDataSetIDError{Payer: testPayer(), ID: id, Err: ErrDataSetCorrelationConflict}
				if tc.consumedAtPreflight {
					reader.findErr = consumed
				}

				quote, err := svc.Prepare(t.Context(), &PrepareOptions{Contexts: targets, PieceSizes: []uint64{127}})
				if !reader.gotClientDataSetID.Equal(id) {
					t.Fatal("Prepare did not look up the original client ID")
				}
				if tc.wantErr == nil {
					if err != nil || quote == nil || len(calc.gotRefs) != 1 || !calc.gotRefs[0].IsNewDataSet {
						t.Fatalf("expected a new data set quote, got %+v, %v", quote, err)
					}
				} else {
					if !errors.Is(err, tc.wantErr) || quote != nil || len(calc.gotRefs) != 0 {
						t.Fatalf("Prepare = %+v, %v, want no quote and %v", quote, err, tc.wantErr)
					}
					input := new(readCountingReader)
					if _, err := svc.UploadToContexts(t.Context(), input, targets, nil); input.reads != 0 || !errors.Is(err, tc.wantErr) || creates != 1 || adds != 0 {
						t.Fatalf("upload error = %v, creates = %d, adds = %d, want no write and %v", err, creates, adds, tc.wantErr)
					}
					reader.findInfo, reader.findErr = nil, warmstorage.ErrNotFound
				}

				if tc.wantErr == nil && tc.consumedAtPreflight && !tc.consumedAtCommit {
					opts.OnStored = func(types.BigInt, cid.Cid) { reader.findErr = warmstorage.ErrNotFound }
					signer.calls.Store(0)
					if err := upload(3); !errors.Is(err, ErrDataSetCorrelationConflict) || signer.calls.Load() != 0 || creates != 1 || adds != 0 {
						t.Fatalf("expected conflict before signing, got %v, signatures=%d creates=%d adds=%d", err, signer.calls.Load(), creates, adds)
					}
					opts.OnStored = nil
				}
				if tc.consumedAtCommit && !tc.consumedAtPreflight {
					opts.OnStored = func(types.BigInt, cid.Cid) { reader.findErr = consumed }
				}
				reader.gotClientDataSetID = types.BigInt{}
				next := lostCreate(2)
				if creates != 2 || adds != 0 {
					t.Fatalf("expected one further create, got %d creates and %d appends", creates, adds)
				}
				if !reader.gotClientDataSetID.Equal(id) || next.ClientDataSetID().Equal(id) == tc.consumedAtCommit {
					t.Fatalf("original ID = %s, lookup = %s, next = %s, consumed = %t", id, reader.gotClientDataSetID, next.ClientDataSetID(), tc.consumedAtCommit)
				}
				if first.Nonce().Equal(*next.Nonce()) || first.PieceCIDs()[0].Equals(next.PieceCIDs()[0]) {
					t.Fatal("retry reused the first piece or write nonce")
				}
			})
		}
	}
}

func TestBatchedUploadSeparatesConsumedIDPreflight(t *testing.T) {
	b := chainCheckUploadBatcher(t, WithoutUploadIdleWait())
	svc := mustNewService(t, Options{UploadBatcher: b})
	sp := newDirectUploadSP(t, 58)
	plan, _, err := b.authorizePull(t.Context(), sp.target, []PieceInput{batchTestPiece(t, "pull")})
	if err != nil {
		t.Fatal(err)
	}
	b.targets.recordBatchPull(plan)
	sp.client.createAndAddFn = func(context.Context, common.Address, []pdp.AddPieceInput, []byte) (*pdp.CreateDataSetResult, error) {
		return nil, io.ErrUnexpectedEOF
	}
	sp.reader.findInfo, sp.reader.findErr = nil, warmstorage.ErrNotFound
	missing := startDirectUpload(t.Context(), svc, 'a', sp.target)
	waitForUploadBatchWindowSlots(t, b, 1)
	sp.reader.findErr = &fwssrecovery.ConsumedClientDataSetIDError{Payer: testPayer(), ID: plan.clientDataSetID, Err: ErrDataSetCorrelationConflict}
	consumed := startDirectUpload(t.Context(), svc, 'b', sp.target)
	waitForUploadBatchWindowSlots(t, b, 2)

	sp.reader.findErr = warmstorage.ErrNotFound
	if err := svc.Flush(t.Context()); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("expected a lost create response, got %v", err)
	}
	first, second := awaitPipeline(t, missing), awaitPipeline(t, consumed)
	if !errors.Is(first.err, io.ErrUnexpectedEOF) || !errors.Is(second.err, ErrDataSetCorrelationConflict) {
		t.Fatalf("missing ID: %v, consumed ID: %v, want a create only for the first upload", first.err, second.err)
	}
}

func TestQueuedUploadWaitsForStableMapping(t *testing.T) {
	for _, mode := range []string{"direct", "batched"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var batcher *UploadBatcher
				if mode == "batched" {
					batcher = chainCheckUploadBatcher(t)
				}
				svc := mustNewService(t, Options{UploadBatcher: batcher})
				sp := newDirectUploadSP(t, 58)
				release := make(chan struct{})
				sp.confirmCreate = release
				sp.reader.findFn = func(context.Context, common.Address, types.BigInt) (*warmstorage.DataSetInfo, error) {
					if sp.reader.findCalls == 1 {
						return nil, errors.Join(warmstorage.ErrNotFound, fwssrecovery.ErrMappingChanged)
					}
					return sp.reader.info, nil
				}
				first := startDirectUpload(t.Context(), svc, 'a', sp.target)
				synctest.Wait()
				second := startDirectUpload(t.Context(), svc, 'b', sp.target)
				synctest.Wait()
				start := time.Now()
				close(release)
				if out := awaitPipeline(t, first); out.err != nil {
					t.Fatal(out.err)
				}
				if out := <-second; out.err != nil || sp.reader.findCalls != 2 || len(sp.writes) != 2 || sp.writes[1].create {
					t.Fatalf("expected an append after rechecking the mapping, reads=%d writes=%d err=%v", sp.reader.findCalls, len(sp.writes), out.err)
				}
				if time.Since(start) < svc.uploadTargets().pollInterval {
					t.Fatal("retried the mapping before the visibility polling interval")
				}
			})
		})
	}
}

func TestSerialUploadDoesNotPollAfterPreflight(t *testing.T) {
	for _, mode := range []string{"direct", "batched"} {
		for _, source := range []string{"nonce", "provider"} {
			t.Run(mode+"/"+source, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					var b *UploadBatcher
					if mode == "batched" {
						b = chainCheckUploadBatcher(t)
					}
					svc := mustNewService(t, Options{UploadBatcher: b})
					sp := newDirectUploadSP(t, 58)
					if source == "nonce" {
						sp.reader.addedFn = recordedPieces(158, 1)
						sp.client.waitForCreateAndAddFn = func(context.Context, string, time.Duration) (*pdp.AddPiecesStatus, error) {
							return nil, io.ErrUnexpectedEOF
						}
					}
					sp.upload(t, svc, sp.target, 'a', true)
					sp.reader.findFn = func(context.Context, common.Address, types.BigInt) (*warmstorage.DataSetInfo, error) {
						if sp.reader.findCalls == 2 {
							return nil, errors.Join(warmstorage.ErrNotFound, fwssrecovery.ErrMappingChanged)
						}
						return sp.reader.info, nil
					}
					out := <-startDirectUpload(t.Context(), svc, 'b', sp.target)
					if !errors.Is(out.err, ErrDataSetCorrelationConflict) || sp.reader.findCalls != 2 || len(sp.writes) != 1 {
						t.Fatalf("error=%v reads=%d writes=%d, want conflict without polling or appending", out.err, sp.reader.findCalls, len(sp.writes))
					}
				})
			})
		}
	}
}

func TestVisibilityTimeoutStopsReplacement(t *testing.T) {
	for _, mode := range []string{"direct", "batched"} {
		for _, selection := range []string{"automatic", "explicit"} {
			for _, lookupErr := range []error{warmstorage.ErrNotFound, errors.Join(warmstorage.ErrNotFound, fwssrecovery.ErrMappingChanged)} {
				t.Run(mode+"/"+selection+"/"+lookupErr.Error(), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						checkVisibilityTimeout(t, mode == "batched", selection == "automatic", lookupErr)
					})
				})
			}
		}
	}
}

func checkVisibilityTimeout(t *testing.T, batched, automatic bool, lookupErr error) {
	t.Helper()
	primary, secondary, spare := newDirectUploadSP(t, 58), newDirectUploadSP(t, 12), newDirectUploadSP(t, 24)
	targets := []StorageContext{primary.target, secondary.target}
	resolver := &fakeResolver{contexts: targets, replacements: []StorageContext{spare.target}}
	opts := Options{Resolver: resolver}
	if batched {
		opts.UploadBatcher = chainCheckUploadBatcher(t)
	}
	svc := mustNewService(t, opts)
	secondary.reader.findInfo, secondary.reader.findErr = nil, lookupErr
	release := make(chan struct{}, 1)
	defer close(release)
	secondary.confirmCreate = release
	creator := startDirectUpload(t.Context(), svc, 'a', secondary.target)
	synctest.Wait()
	done := make(chan sharedServiceUploadOutcome, 1)
	go func() {
		input := bytes.NewReader(bytes.Repeat([]byte{'b'}, 127))
		var out sharedServiceUploadOutcome
		if automatic {
			out.result, out.err = svc.Upload(t.Context(), input, &UploadOptions{Copies: 2})
		} else {
			out.result, out.err = svc.UploadToContexts(t.Context(), input, targets, nil)
		}
		done <- out
	}()
	synctest.Wait()
	if len(done) != 0 || len(primary.writes) != 1 || len(secondary.writes) != 1 || secondary.reader.findCalls != 0 {
		t.Fatal("expected the secondary to wait behind the first creation")
	}
	release <- struct{}{}
	if out := awaitPipeline(t, creator); out.err != nil {
		t.Fatal(out.err)
	}
	out := <-done
	if out.err != nil || !out.result.PartialSuccess() || len(out.result.FailedAttempts) != 1 || !out.result.Copies[0].ProviderID.Equal(testID(58)) {
		t.Fatalf("expected only the primary to succeed, got %+v, %v", out.result, out.err)
	}
	failure := out.result.FailedAttempts[0]
	if failure.Stage != CopyStagePresign || !failure.ProviderID.Equal(testID(12)) || !errors.Is(failure.Err, ErrDataSetUnavailable) ||
		secondary.reader.findCalls < 2 || len(secondary.pulls) != 0 || resolver.replacementCalls != 0 || len(spare.pulls)+len(spare.writes) != 0 {
		t.Fatalf("expected timeout without replacement, got %+v, reads=%d replacements=%d", failure, secondary.reader.findCalls, resolver.replacementCalls)
	}
}

func TestUploadRecoveryRespectsVerifiedDataSetID(t *testing.T) {
	for _, tc := range []struct {
		name            string
		fallback, batch bool
	}{
		{name: "provider only"},
		{name: "single piece recovered from chain", fallback: true},
		{name: "batch verified on chain", batch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sp := newDirectUploadSP(t, 58)
			sp.reader.info.DataSetID = testID(55)
			var batcher *UploadBatcher
			if tc.batch {
				batcher = chainCheckUploadBatcher(t, WithoutUploadIdleWait())
				sp.reader.addedFn = recordedPieces(55, 1, 2)
				confirm := sp.client.waitForCreateAndAddFn
				sp.client.waitForCreateAndAddFn = func(ctx context.Context, url string, interval time.Duration) (*pdp.AddPiecesStatus, error) {
					status, err := confirm(ctx, url, interval)
					status.ConfirmedPieceIDs = append(status.ConfirmedPieceIDs, testID(2))
					return status, err
				}
			} else if tc.fallback {
				sp.reader.addedFn = recordedPieces(55, 1)
				sp.client.waitForCreateAndAddFn = func(context.Context, string, time.Duration) (*pdp.AddPiecesStatus, error) {
					return nil, io.ErrUnexpectedEOF
				}
			}
			calc := &stubCostCalc{out: &costs.MultiContextCosts{Ready: true}}
			svc := mustNewService(t, Options{
				UploadBatcher: batcher, CostCalculator: calc, PaymentToken: common.HexToAddress("0x5005"),
				DataSetCostReader: &prepareCostReader{info: sp.reader.info, leaves: big.NewInt(4)},
			})
			uploads := []<-chan sharedServiceUploadOutcome{startDirectUpload(t.Context(), svc, 'a', sp.target)}
			if tc.batch {
				uploads = append(uploads, startDirectUpload(t.Context(), svc, 'b', sp.target))
				waitForUploadBatchWindowSlots(t, batcher, 2)
				if err := svc.Flush(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			for _, upload := range uploads {
				out := awaitPipeline(t, upload)
				if out.err != nil || out.result == nil || len(out.result.Copies) != 1 || !out.result.Copies[0].DataSetID.Equal(testID(55)) {
					t.Fatalf("expected initial data set 55, got %+v, %v", out.result, out.err)
				}
			}

			sp.reader.info.DataSetID = testID(56)
			targets := []StorageContext{sp.target}
			quote, err := svc.Prepare(t.Context(), &PrepareOptions{Contexts: targets, PieceSizes: []uint64{127}})
			if tc.fallback || tc.batch {
				if !errors.Is(err, ErrDataSetCorrelationConflict) || quote != nil || len(calc.gotRefs) != 0 {
					t.Fatalf("expected conflict without a quote, got %+v, %v", quote, err)
				}
				input := new(readCountingReader)
				_, err = svc.UploadToContexts(t.Context(), input, targets, nil)
				if !errors.Is(err, ErrDataSetCorrelationConflict) || input.reads != 0 || len(sp.writes) != 1 {
					t.Fatalf("expected conflict before transfer, got %v, reads=%d writes=%d", err, input.reads, len(sp.writes))
				}
				return
			}
			if err != nil || quote == nil || len(calc.gotRefs) != 1 || calc.gotRefs[0].IsNewDataSet || !sp.reader.gotID.Equal(testID(56)) {
				t.Fatalf("expected append pricing for 56, got %+v, %v, read ID %s", quote, err, sp.reader.gotID)
			}
			next := awaitPipeline(t, startDirectUpload(t.Context(), svc, 'c', sp.target))
			if next.err != nil || next.result == nil || len(next.result.Copies) != 1 || !next.result.Copies[0].DataSetID.Equal(testID(56)) ||
				len(sp.writes) != 2 || sp.writes[1].create {
				t.Fatalf("expected append to 56, got %+v, %v", next.result, next.err)
			}
		})
	}
}

func TestUploadCloseInterruptsVisibilityRead(t *testing.T) {
	owner := lifecycle.New()
	svc := mustNewService(t, Options{Lifecycle: owner})
	sp := newDirectUploadSP(t, 58)
	first := awaitPipeline(t, startDirectUpload(t.Context(), svc, 'a', sp.target))
	if first.err != nil {
		t.Fatal(first.err)
	}
	started := make(chan struct{})
	sp.reader.findFn = func(ctx context.Context, _ common.Address, _ types.BigInt) (*warmstorage.DataSetInfo, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	second := startDirectUpload(ctx, svc, 'b', sp.target)
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("visibility check never started")
	}
	owner.Close()
	if out := awaitPipeline(t, second); !errors.Is(out.err, ErrClosed) || len(sp.writes) != 1 {
		t.Fatalf("error=%v writes=%d, want closed before another write", out.err, len(sp.writes))
	}
}
