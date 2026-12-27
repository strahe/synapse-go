package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/rpc"
	"github.com/ipfs/go-cid"

	"github.com/strahe/synapse-go/internal/fwssrecovery"
	"github.com/strahe/synapse-go/pdp"
	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

func TestUploadSecondaryRecoveryAfterLostCreateResponse(t *testing.T) {
	mappingChanged := errors.Join(warmstorage.ErrNotFound, fwssrecovery.ErrMappingChanged)
	denied := errors.New("access denied, try again after approval")
	unavailable := &rpc.HTTPError{StatusCode: 503}
	forbidden := &rpc.HTTPError{StatusCode: 403, Body: []byte("try again")}
	for _, batched := range []bool{false, true} {
		for _, tc := range []struct {
			name           string
			preflightMatch bool
			readErr        error
			validatorErr   error
			wantErr        error
			replacements   int
		}{
			{name: "wrong provider", wantErr: ErrDataSetCorrelationConflict},
			{name: "snapshot conflict", preflightMatch: true, readErr: ErrDataSetCorrelationConflict, wantErr: ErrDataSetCorrelationConflict},
			{name: "changed mapping", readErr: mappingChanged, wantErr: ErrDataSetCorrelationConflict},
			{name: "disappeared", preflightMatch: true, readErr: warmstorage.ErrNotFound, wantErr: ErrUploadTargetPending},
			{name: "RPC failure", readErr: io.ErrUnexpectedEOF, wantErr: io.ErrUnexpectedEOF, replacements: 1},
			{name: "validator RPC failure", preflightMatch: true, validatorErr: fmt.Errorf("getDataSetListener: %w", io.ErrUnexpectedEOF), wantErr: io.ErrUnexpectedEOF, replacements: 1},
			{name: "gateway unavailable", preflightMatch: true, validatorErr: unavailable, wantErr: unavailable, replacements: 1},
			{name: "gateway refusal", preflightMatch: true, validatorErr: forbidden, wantErr: forbidden},
			{name: "validator rejection", preflightMatch: true, validatorErr: ErrDataSetUnavailable, wantErr: ErrDataSetUnavailable},
			{name: "mixed rejection", preflightMatch: true, validatorErr: errors.Join(ErrDataSetUnavailable, io.ErrUnexpectedEOF), wantErr: ErrDataSetUnavailable},
			{name: "wrapped rejection", preflightMatch: true, validatorErr: fmt.Errorf("policy timeout: %w", ErrAuthorization), wantErr: ErrAuthorization},
			{name: "custom rejection", preflightMatch: true, validatorErr: denied, wantErr: denied},
		} {
			t.Run(fmt.Sprintf("%s/batched=%t", tc.name, batched), func(t *testing.T) {
				primary, secondary, spare := newDirectUploadSP(t, 58), newDirectUploadSP(t, 12), newDirectUploadSP(t, 24)
				spare.reader.findInfo, spare.reader.findErr = nil, warmstorage.ErrNotFound
				resolver := &fakeResolver{
					contexts:     []StorageContext{primary.target, secondary.target},
					replacements: []StorageContext{spare.target},
				}
				signer := &atomicStorageSigner{StorageSigner: mustTestSigner(t)}
				opts := Options{Resolver: resolver, MaxSecondaryAttempts: 2}
				if batched {
					opts.UploadBatcher = mustUploadBatcher(t, serviceTestIdentity(), signer, WithUploadIdleWait(0))
				} else {
					primary.target.core.signer, secondary.target.core.signer, spare.target.core.signer = signer, signer, signer
				}
				svc := mustNewService(t, opts)

				validator := &fakeDataSetValidator{}
				secondary.target.core.dataSetValidator = validator
				loseCreateResponse(t, svc, secondary)
				signaturesPerCreate := signer.calls.Swap(0)

				reader := secondary.reader
				if !tc.preflightMatch {
					reader.findInfo, reader.findErr = nil, warmstorage.ErrNotFound
				}
				result, err := svc.Upload(t.Context(), bytes.NewReader(bytes.Repeat([]byte{'b'}, 127)), &UploadOptions{
					Copies: 2,
					OnStored: func(types.BigInt, cid.Cid) {
						if tc.validatorErr != nil {
							validator.err = tc.validatorErr
							return
						}
						if errors.Is(tc.readErr, ErrDataSetCorrelationConflict) {
							reader.snapshotFn = func(context.Context, types.BigInt) (*warmstorage.DataSetInfo, map[string]string, error) {
								return nil, nil, fmt.Errorf("custom reader: %w", tc.readErr)
							}
							return
						}
						reader.findInfo, reader.findErr = nil, tc.readErr
						if tc.readErr == nil {
							reader.info.ProviderID = testID(13)
							reader.findInfo = reader.info
						}
					},
				})
				if err != nil || result.SuccessCount() == 0 || len(result.FailedAttempts) != 1 ||
					result.Copies[0].Role != CopyRolePrimary || !result.Copies[0].ProviderID.Equal(primary.target.ProviderID()) {
					t.Fatalf("expected primary success and one failed attempt, got %+v, %v", result, err)
				}
				if f := result.FailedAttempts[0]; f.Role != CopyRoleSecondary || f.Stage != CopyStagePresign ||
					!f.ProviderID.Equal(secondary.target.ProviderID()) || !errors.Is(f.Err, tc.wantErr) {
					t.Errorf("failure=%+v, want secondary presign failure: %v", f, tc.wantErr)
				}
				if len(secondary.pulls) != 0 || len(secondary.writes) != 1 {
					t.Error("unexpected secondary pull or write")
				}
				if calls := signer.calls.Load(); tc.replacements == 0 && calls != signaturesPerCreate {
					t.Errorf("signatures=%d, want %d for the primary alone", calls, signaturesPerCreate)
				}
				if resolver.replacementCalls != tc.replacements || len(spare.writes) != tc.replacements ||
					result.SuccessCount() != 1+tc.replacements || result.Complete != (tc.replacements == 1) {
					t.Errorf("replacements=%d spare writes=%d copies=%d complete=%t, want %d replacements",
						resolver.replacementCalls, len(spare.writes), result.SuccessCount(), result.Complete, tc.replacements)
				}
			})
		}
	}
}

func TestUploadSecondaryConflictAfterStore(t *testing.T) {
	changeTerms := func(r *fakeFWSSDataSetReader) { r.info.StorageTermsID = nil }
	changePayer := func(r *fakeFWSSDataSetReader) { r.info.Payer = testProvider().Payee }
	missing := func(r *fakeFWSSDataSetReader) {
		r.info, r.infoErr = nil, fmt.Errorf("warmstorage.GetDataSet: %w", warmstorage.ErrNotFound)
	}
	for _, batched := range []bool{false, true} {
		for _, tc := range []struct {
			name        string
			copies      int
			change      func(*fakeFWSSDataSetReader)
			wantErr     error
			primaryFail bool
			confirmed   []string
		}{
			{"queue-full", 3, nil, pdp.ErrPullQueueFull, false, []string{"1", "3", "4"}},
			{"missing", 3, missing, warmstorage.ErrNotFound, false, []string{"1", "4"}},
			{"empty-record", 3, func(r *fakeFWSSDataSetReader) { r.info = nil }, ErrDataSetUnavailable, false, []string{"1", "4"}},
			{"terms", 3, changeTerms, ErrUnsupportedStorageTerms, false, []string{"1", "4"}},
			{"payer", 3, changePayer, ErrInvalidArgument, true, []string{"4"}},
			{"none-confirmed", 2, changeTerms, ErrUnsupportedStorageTerms, true, nil},
		} {
			t.Run(fmt.Sprintf("%s/batched=%t", tc.name, batched), func(t *testing.T) {
				resolver, pc := restrictedUploadResolver(t, true)
				primary := resolver.contexts[0].(*fakeUploadContext)
				if tc.primaryFail {
					primary.waitCommitFn = func(context.Context, CommitSubmission) (*CommitResult, error) {
						return nil, io.ErrUnexpectedEOF
					}
				}
				if tc.copies == 3 {
					targets, _ := pipelineTestTargets(t, 4)
					targets[3].(*fakeUploadContext).dataSetMetadata = primary.dataSetMetadata
					resolver.contexts = append(resolver.contexts, targets[3])
				}
				secondary := resolver.contexts[1].(*DataSetContext)
				info := activePrepareDataSetInfo(secondary.ref.DataSetID())
				info.ProviderID = secondary.ProviderID()
				reader := &fakeFWSSDataSetReader{info: info}
				reader.snapshotFn = func(ctx context.Context, id types.BigInt) (*warmstorage.DataSetInfo, map[string]string, error) {
					record, err := reader.GetDataSet(ctx, id)
					return record, primary.DataSetMetadata(), err
				}
				secondary.core.dataSetReader = reader
				signer := &atomicStorageSigner{StorageSigner: mustTestSigner(t)}
				secondary.core.signer = signer
				opts := Options{Resolver: resolver, MaxSecondaryAttempts: 3}
				if batched {
					opts.UploadBatcher = chainCheckUploadBatcher(t)
				}
				var mu sync.Mutex
				var added, confirmed []string
				result, err := mustNewService(t, opts).Upload(t.Context(), strings.NewReader("data"), &UploadOptions{
					Copies: tc.copies, ReadMode: ReadRestricted,
					OnStored: func(types.BigInt, cid.Cid) {
						if tc.change != nil {
							tc.change(reader)
						}
					},
					PullAuthorization: func(_ context.Context, req AuthorizationRequest) (string, error) {
						if req.Endpoint == secondary.ServiceURL()+"/pdp/piece/pull" {
							if tc.change != nil {
								t.Errorf("unexpected pull authorization for %s after conflict", req.Endpoint)
							}
							return "FOC-Grant for-2", nil
						}
						return "FOC-Grant for-3", nil
					},
					OnPiecesAdded: func(_ string, id types.BigInt, _ []SubmittedPiece) {
						mu.Lock()
						defer mu.Unlock()
						added = append(added, id.String())
					},
					OnPiecesConfirmed: func(_, id types.BigInt, _ []ConfirmedPiece) {
						confirmed = append(confirmed, id.String())
					},
				})
				var failures []FailedAttempt
				if len(tc.confirmed) == 0 {
					commit, ok := errors.AsType[*CommitError](err)
					if result != nil || !ok || !errors.Is(err, io.ErrUnexpectedEOF) || commit.PieceCID != pc ||
						!commit.ProviderID.Equal(primary.id) || commit.Size != 1 {
						t.Fatalf("result=%+v err=%v, want primary CommitError for %s", result, err, pc)
					}
					failures = commit.FailedAttempts
				} else {
					_, hasPrimary := result.PrimaryDataSetID()
					if err != nil || result == nil || result.RequestedCopies != tc.copies || result.Complete != (tc.change == nil) ||
						result.SuccessCount() != len(tc.confirmed) || hasPrimary == tc.primaryFail {
						t.Fatalf("result=%+v err=%v, want providers %v", result, err, tc.confirmed)
					}
					for i, cp := range result.Copies {
						if cp.ProviderID.String() != tc.confirmed[i] {
							t.Fatalf("copies=%+v, want providers %v", result.Copies, tc.confirmed)
						}
					}
					failures = result.FailedAttempts
				}
				wantAdded := tc.confirmed
				if tc.primaryFail {
					wantAdded = append([]string{"1"}, tc.confirmed...)
					if len(failures) != 2 || failures[1].Role != CopyRolePrimary || failures[1].Stage != CopyStageCommit ||
						!failures[1].ProviderID.Equal(primary.id) || !errors.Is(failures[1].Err, io.ErrUnexpectedEOF) ||
						failures[1].Submission == nil || failures[1].Submission.TransactionID != "0x11" ||
						!slices.Equal(failures[1].Submission.PieceCIDs, []cid.Cid{pc}) {
						t.Fatalf("missing primary submission: %+v", failures)
					}
					failures = failures[:1]
				}
				slices.Sort(added)
				if !slices.Equal(added, wantAdded) || !slices.Equal(confirmed, tc.confirmed) {
					t.Errorf("added=%v confirmed=%v, want %v and %v", added, confirmed, wantAdded, tc.confirmed)
				}
				wantStage, wantReplacements := CopyStagePresign, 0
				if tc.change == nil {
					wantStage, wantReplacements = CopyStagePull, 1
				} else if signer.calls.Load() != 0 {
					t.Error("secondary signed after a conflicting chain read")
				}
				if len(failures) != 1 || !failures[0].ProviderID.Equal(secondary.ProviderID()) || failures[0].Explicit ||
					failures[0].Role != CopyRoleSecondary || failures[0].Stage != wantStage || !errors.Is(failures[0].Err, tc.wantErr) {
					t.Errorf("secondary failure=%+v, want %s: %v", failures, wantStage, tc.wantErr)
				}
				if reader.calls != 2 || resolver.replacementCalls != wantReplacements {
					t.Errorf("reads=%d replacements=%d, want 2 and %d", reader.calls, resolver.replacementCalls, wantReplacements)
				}
			})
		}
	}
}
