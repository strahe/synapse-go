package storage

import (
	"errors"
	"testing"
	"testing/synctest"

	"github.com/strahe/synapse-go/types"
)

func TestBatchRecoveryRetainsFirstRecord(t *testing.T) {
	for _, tc := range []struct {
		name      string
		pending   bool
		ended     bool
		preflight bool
	}{
		{"failed", false, false, true},
		{"pending", true, false, true},
		{"failed-terminated", false, true, false},
		{"pending-terminated", true, true, false},
		{"preflight-terminated", true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			signer := &atomicStorageSigner{StorageSigner: mustTestSigner(t)}
			b := mustUploadBatcher(t, serviceTestIdentity(), signer)
			first := activePrepareDataSetInfo(types.NewBigInt(56))
			first.ClientDataSetID = types.NewBigInt(77)
			later := *first
			if tc.ended {
				first.PDPEndEpoch = 10
			} else {
				first.StorageTermsID = nil
			}
			reader := &fakeFWSSDataSetReader{findInfo: first, info: &later}
			target := mustWritableProviderContext(t, &fakePDPProviderClient{}, WithFWSSDataSetReader(reader))
			id := first.ClientDataSetID
			if got, ok, err := target.FindDataSetByClientDataSetID(t.Context(), id); err != nil || !ok || !got.DataSetID().Equal(first.DataSetID) {
				t.Fatalf("read-only recovery: ref=%v found=%v err=%v", got, ok, err)
			}
			key, _, err := uploadTargetKey(target)
			if err != nil {
				t.Fatal(err)
			}
			state := &sharedUploadTarget{clientDataSetID: id, needsLookup: !tc.pending, changed: make(chan struct{})}
			if tc.pending {
				ref := testCommitDataSetRefWithClientID(t, 1, 55, id)
				state.ref = &ref
			}
			b.targets.byKey[key] = state
			if tc.preflight {
				want := ErrUnsupportedStorageTerms
				if tc.ended {
					want = nil
				}
				if _, err := b.targets.checkSharedUpload(t.Context(), target); !errors.Is(err, want) {
					t.Errorf("preflight error = %v, want %v", err, want)
				}
				if tc.ended {
					reader.findInfo = &later
				}
			}
			pull, auth, err := b.authorizePull(t.Context(), target, []PieceInput{batchTestPiece(t, "recover")})
			if !tc.ended {
				if !errors.Is(err, ErrUnsupportedStorageTerms) || signer.calls.Load() != 0 {
					t.Fatalf("authorizePull error = %v, signatures = %d", err, signer.calls.Load())
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			newID, err := decodeCreateAndAddIdentity("test", auth, testPayer(), false, ReadPublic)
			if _, bound := pull.target.DataSetRef(); err != nil || bound || newID.Equal(id) {
				t.Fatalf("expected replacement for terminated data set, id=%v bound=%v err=%v", newID, bound, err)
			}
		})
	}
}

func TestBatchRejectsConflictingReadModeBeforeJoining(t *testing.T) {
	identity := serviceTestIdentity()
	b := mustUploadBatcher(t, identity, mustTestSigner(t), WithoutUploadIdleWait(), WithoutUploadMaxWait())
	ref := testCommitDataSetRef(1, 42)
	target := batchTestTarget(identity, ref)
	enqueueBatchTestPiece(t, b, target, batchTestPiece(t, "first"))
	conflict := batchTestTarget(identity, ref)
	conflict.dataSetMetadata = map[string]string{"read": "restricted"}
	if _, err := b.enqueue(t.Context(), 2, conflict, batchTestPiece(t, "second"), nil); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("conflicting enqueue = %v", err)
	}
	explicit := batchTestTarget(identity, ref)
	explicit.dataSetMetadata = map[string]string{"read": " public "}
	enqueueBatchTestPiece(t, b, explicit, batchTestPiece(t, "third"))
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.windows) != 1 {
		t.Fatalf("windows = %d, want one", len(b.windows))
	}
	for _, window := range b.windows {
		if len(window.slots) != 2 {
			t.Fatalf("batched %d slots, want two public pieces", len(window.slots))
		}
	}
}

func TestOnlineSigningValidatesFinalTarget(t *testing.T) {
	for _, stage := range []string{"batch-commit", "batch-pull", "pull"} {
		t.Run(stage, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				signer := &atomicStorageSigner{StorageSigner: mustTestSigner(t)}
				b := mustUploadBatcher(t, serviceTestIdentity(), signer, WithoutUploadIdleWait(), WithoutUploadMaxWait())
				ref := testCommitDataSetRef(1, 42)
				info := activePrepareDataSetInfo(ref.DataSetID())
				reader := &fakeFWSSDataSetReader{info: info}
				target := mustWritableDataSetContext(t, &fakePDPProviderClient{}, ref, WithFWSSDataSetReader(reader))
				target.core.signer = signer
				piece := batchTestPiece(t, "one")
				service := newTestService()
				if _, err := service.resolveUploadTargets(t.Context(), "test", []StorageContext{target}, ""); err != nil {
					t.Fatal(err)
				}
				var err error
				switch stage {
				case "batch-commit":
					gate := &uploadBatchDataSetGate{slot: make(chan struct{}, 1), refs: 1}
					gate.slot <- struct{}{}
					b.datasetGates[uploadBatchGateKey(ref, target.ServiceURL())] = gate
					enqueueBatchTestPiece(t, b, target, piece)
					flushed := make(chan error, 1)
					go func() { flushed <- b.Flush(t.Context()) }()
					synctest.Wait()
					info.StorageTermsID = nil
					<-gate.slot
					err = <-flushed
				case "batch-pull":
					info.StorageTermsID = nil
					_, _, err = b.authorizePull(t.Context(), target, []PieceInput{piece})
				case "pull":
					info.StorageTermsID = nil
					p := uploadPipeline{
						ctx: t.Context(), service: service, pieces: []PieceInput{piece},
						copies:      []uploadCopy{{target: target}, {target: target}},
						storeResult: &StoreResult{PieceCID: piece.PieceCID},
					}
					p.pullAttempt(1, false)
					attempts := p.copies[1].failedAttempts
					if len(attempts) != 1 || attempts[0].Stage != CopyStagePresign {
						t.Fatalf("attempts=%+v, signatures=%d", attempts, signer.calls.Load())
					}
					err = attempts[0].Err
				}
				if !errors.Is(err, ErrUnsupportedStorageTerms) || signer.calls.Load() != 0 {
					t.Fatalf("error = %v, signatures = %d", err, signer.calls.Load())
				}
				if reader.calls != 2 {
					t.Fatalf("validation reads = %d, want one per stage", reader.calls)
				}
			})
		})
	}
}
