package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	iabi "github.com/strahe/synapse-go/internal/abi"
	"github.com/strahe/synapse-go/pdp"
	"github.com/strahe/synapse-go/spregistry"
	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

type probeSnapshotCatalog struct {
	*fakeDataSetCatalog
	beforeRead func(context.Context, types.BigInt) error
}

func (c probeSnapshotCatalog) GetDataSetWithMetadata(ctx context.Context, id types.BigInt) (*warmstorage.DataSetInfo, map[string]string, error) {
	if err := c.beforeRead(ctx, id); err != nil {
		return nil, nil, err
	}
	return c.fakeDataSetCatalog.GetDataSetWithMetadata(ctx, id)
}

func newSnapshotProbeResolver(t *testing.T, sets int, beforeRead func(context.Context, types.BigInt) error) *ServiceResolver {
	t.Helper()
	fixture := serviceResolverFixture{
		approvedProviderIDs: []types.BigInt{testID(1), testID(2)},
		activeProviders: []spregistry.PDPProvider{
			testPDPProvider(testID(1), "https://one.example.com"),
			testPDPProvider(testID(2), "https://two.example.com"),
		},
	}
	for _, id := range fixture.approvedProviderIDs[:sets] {
		info := activePrepareDataSetInfo(id)
		info.ProviderID = id
		fixture.detailedDataSets = append(fixture.detailedDataSets, &warmstorage.EnhancedDataSetInfo{
			DataSetInfo: *info, IsLive: true, IsManaged: true, Metadata: map[string]string{"read": "restricted"},
		})
	}
	r := newTestServiceResolver(t, fixture)
	r.warmStorage = probeSnapshotCatalog{&fakeDataSetCatalog{fixture: fixture}, beforeRead}
	r.newContext = func(p Provider, opts ContextFactoryOptions) (*ProviderContext, error) {
		client := &fakePDPProviderClient{checkRestrictedFn: func(ctx context.Context) error {
			if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > providerPingTimeout {
				t.Error("missing provider timeout on version check")
			}
			return ctx.Err()
		}}
		return newProviderContext(p, client, nil, WithReadMode(opts.ReadMode),
			WithPayer(testPayer()), WithChainID(serviceTestIdentity().ChainID), WithRecordKeeper(testRecordKeeper()))
	}
	return r
}

func TestRestrictedSelectionUsesCallerBudgetForSnapshots(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		r := newSnapshotProbeResolver(t, 1, func(ctx context.Context, _ types.BigInt) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(9 * time.Second):
				return nil
			}
		})
		targets, err := r.ResolveUploadContexts(ctx, SelectUploadContextsOptions{Copies: 1, ReadMode: ReadRestricted})
		if err != nil {
			t.Fatal(err)
		}
		if ref, bound := targets[0].DataSetRef(); !bound || !ref.DataSetID().Equal(testID(1)) {
			t.Fatal("slow snapshot caused selection to skip a reusable data set")
		}
	})
}

func TestRestrictedSelectionRequiresSnapshotReaderForReusableDataSet(t *testing.T) {
	r := newSnapshotProbeResolver(t, 1, nil)
	r.warmStorage = struct{ DataSetCatalog }{r.warmStorage}
	var calls atomic.Int32
	source := r.spRegistry.(*fakePDPProviderSource)
	source.fixture.activeProviderCalls = &calls
	source.fixture.activeProviders[0] = testPDPProvider(testID(1), "https://timeout.example.com")
	ctx := t.Context()
	_, err := r.ResolveUploadContexts(ctx, SelectUploadContextsOptions{Copies: 1, ReadMode: ReadRestricted})
	if !errors.Is(err, ErrUninitialized) || calls.Load() != 1 {
		t.Errorf("primary selection: %v, attempts=%d", err, calls.Load())
	}
	_, err = r.SelectReplacement(ctx, SelectProviderContextOptions{ReadMode: ReadRestricted})
	if !errors.Is(err, ErrUninitialized) {
		t.Errorf("replacement selection: %v", err)
	}

	// Only the provider without a data set is eligible for the primary.
	r.endorsements = &fakeEndorsedProviderSource{fixture: serviceResolverFixture{
		endorsementsSet: true, endorsedProviderIDs: []types.BigInt{testID(2)},
	}}
	_, err = r.ResolveUploadContexts(ctx, SelectUploadContextsOptions{Copies: 2, ReadMode: ReadRestricted})
	if !errors.Is(err, ErrUninitialized) {
		t.Errorf("secondary selection: %v", err)
	}
}

func TestRestrictedSelectionIgnoresUnneededSnapshotFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newSnapshotProbeResolver(t, 2, func(ctx context.Context, id types.BigInt) error {
			if id.Equal(testID(1)) {
				time.Sleep(time.Second)
				return ctx.Err()
			}
			return errMissingSnapshotReader
		})
		targets, err := r.ResolveUploadContexts(t.Context(), SelectUploadContextsOptions{Copies: 1, ReadMode: ReadRestricted})
		if err != nil || len(targets) != 1 || !targets[0].ProviderID().Equal(testID(1)) {
			t.Fatalf("targets=%v err=%v", targets, err)
		}
	})
}

type missingSnapshotResolver struct {
	*fakeResolver
}

func (r missingSnapshotResolver) SelectReplacement(context.Context, SelectProviderContextOptions) (StorageContext, error) {
	r.replacementCalls++
	return nil, errMissingSnapshotReader
}

func TestUploadStopsReplacingOnMissingSnapshotReader(t *testing.T) {
	for _, stage := range []string{"selection", "validation", "presign"} {
		t.Run(stage, func(t *testing.T) {
			targets, _ := pipelineTestTargets(t, 4)
			targets[1].(*fakeUploadContext).pullFn = func(context.Context, PullRequest) (*PullResult, error) {
				return nil, errors.New("pull unavailable")
			}
			fake := &fakeResolver{contexts: targets[:2], replacements: targets[2:]}
			var resolver UploadResolver = fake
			switch stage {
			case "selection":
				resolver = missingSnapshotResolver{fake}
			case "validation":
				target, err := testProviderContextWithID(t, testID(3), serviceTestIdentity()).ForDataSet(testCommitDataSetRef(3, 13))
				if err != nil {
					t.Fatal(err)
				}
				fake.replacements[0] = target
			case "presign":
				targets[2].(*fakeUploadContext).presignFn = func(context.Context, []PieceInput) ([]byte, error) {
					return nil, errMissingSnapshotReader
				}
			}
			service := mustNewService(t, Options{Resolver: resolver, MaxSecondaryAttempts: 3})
			got, err := service.Upload(t.Context(), strings.NewReader("data"), &UploadOptions{Copies: 2})
			if err != nil || got == nil || !got.PartialSuccess() || got.Copies[0].Role != CopyRolePrimary ||
				fake.replacementCalls != 1 || len(got.FailedAttempts) != 2 || !errors.Is(got.FailedAttempts[1].Err, ErrUninitialized) {
				t.Fatalf("result=%+v replacements=%d err=%v", got, fake.replacementCalls, err)
			}
		})
	}
}

func TestRestrictedSelectionRetriesTransientSnapshotError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		var reads int
		started := make(chan struct{}, 1)
		r := newSnapshotProbeResolver(t, 2, func(ctx context.Context, id types.BigInt) error {
			if id.Equal(testID(2)) {
				started <- struct{}{}
				<-ctx.Done()
				return ctx.Err()
			}
			reads++
			if reads == 1 {
				<-started
				return io.ErrUnexpectedEOF
			}
			return nil
		})
		targets, err := r.ResolveUploadContexts(ctx, SelectUploadContextsOptions{Copies: 1, ReadMode: ReadRestricted})
		if err != nil {
			t.Fatal(err)
		}
		if _, bound := targets[0].DataSetRef(); !bound || reads != 2 {
			t.Fatalf("bound=%t reads=%d, want reuse after one retry", bound, reads)
		}
	})
}

func TestRestrictedExplicitSelectionRetriesTransientSnapshotError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var reads int
		r := newSnapshotProbeResolver(t, 2, func(_ context.Context, id types.BigInt) error {
			if !id.Equal(testID(2)) {
				return fmt.Errorf("unexpected snapshot for data set %s", id)
			}
			reads++
			if reads == 1 {
				return io.ErrUnexpectedEOF
			}
			return nil
		})
		targets, err := r.ResolveUploadContexts(t.Context(), SelectUploadContextsOptions{
			ProviderIDs: []types.BigInt{testID(2)}, ReadMode: ReadRestricted,
		})
		if err != nil {
			t.Fatal(err)
		}
		if ref, bound := targets[0].DataSetRef(); !bound || !ref.DataSetID().Equal(testID(2)) || reads != 2 {
			t.Fatalf("ref=%v bound=%t reads=%d, want data set 2 after one retry", ref, bound, reads)
		}
	})
}

func TestRestrictedSelectionCancelsSpeculativeSnapshot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		var stopped error
		r := newSnapshotProbeResolver(t, 2, func(ctx context.Context, id types.BigInt) error {
			if id.Equal(testID(1)) {
				<-started
				return nil
			}
			close(started)
			<-ctx.Done()
			stopped = ctx.Err()
			return stopped
		})
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		targets, err := r.ResolveUploadContexts(ctx, SelectUploadContextsOptions{Copies: 1, ReadMode: ReadRestricted})
		if err != nil {
			t.Fatal(err)
		}
		if !targets[0].ProviderID().Equal(testID(1)) || !errors.Is(stopped, context.Canceled) {
			t.Fatalf("provider=%s second snapshot error=%v", targets[0].ProviderID(), stopped)
		}
	})
}

func TestRestrictedSelectionRetriesWhenEarlierProbesCannotFillCopies(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		firstStarted := make(chan struct{})
		var firstReads, secondReads int
		r := newSnapshotProbeResolver(t, 2, func(ctx context.Context, id types.BigInt) error {
			if id.Equal(testID(1)) {
				firstReads++
				if firstReads == 1 {
					close(firstStarted)
					<-ctx.Done()
					return ctx.Err()
				}
			} else {
				secondReads++
				if secondReads == 1 {
					<-firstStarted
					return io.ErrUnexpectedEOF
				}
			}
			return nil
		})
		targets, err := r.ResolveUploadContexts(ctx, SelectUploadContextsOptions{
			Copies: 2, ReadMode: ReadRestricted, AllowUnendorsedPrimary: true,
		})
		if err != nil || len(targets) != 2 || firstReads != 2 || secondReads != 2 {
			t.Fatalf("targets=%d reads=%d,%d err=%v", len(targets), firstReads, secondReads, err)
		}
	})
}

func TestUploadRejectsChangedSnapshotBeforeTransfer(t *testing.T) {
	for _, mode := range []ReadMode{ReadPublic, ReadRestricted} {
		for _, change := range []string{"unchanged", "payer", "metadata", "terminated", "terms"} {
			t.Run(string(mode)+"/"+change, func(t *testing.T) {
				info := activePrepareDataSetInfo(testID(11))
				discovered := &warmstorage.EnhancedDataSetInfo{DataSetInfo: *info, IsLive: true, IsManaged: true}
				if mode == ReadRestricted {
					discovered.Metadata = map[string]string{"read": "restricted"}
				}
				md := discovered.Metadata
				want := ErrInvalidArgument
				switch change {
				case "payer":
					info.Payer = testProvider().Payee
				case "metadata":
					md = map[string]string{"source": "different"}
				case "terminated":
					info.PDPEndEpoch = 100
				case "terms":
					info.StorageTermsID = nil
					want = ErrUnsupportedStorageTerms
				}

				var selections atomic.Int32
				r := newTestServiceResolver(t, serviceResolverFixture{
					approvedProviderIDs: []types.BigInt{testID(1), testID(2)},
					activeProviders: []spregistry.PDPProvider{
						testPDPProvider(testID(1), "https://timeout.example.com"),
						testPDPProvider(testID(2), "https://backup.example.com"),
					},
					activeProviderCalls: &selections,
					detailedDataSets:    []*warmstorage.EnhancedDataSetInfo{discovered},
					dataSetsByID:        map[string]*warmstorage.DataSetInfo{testIDKey(11): info},
					dataSetMetadata:     map[string]map[string]string{testIDKey(11): md},
				})
				var stored types.BigInt
				stop := errors.New("reached store")
				r.newContext = func(p Provider, opts ContextFactoryOptions) (*ProviderContext, error) {
					client := &fakePDPProviderClient{
						checkRestrictedFn: func(context.Context) error { return nil },
						uploadStreamingFn: func(context.Context, io.Reader, pdp.UploadPieceStreamingOptions) (*pdp.UploadStreamingResult, error) {
							stored = p.ID
							return nil, stop
						},
					}
					return newProviderContext(p, client, mustTestSigner(t), WithReadMode(opts.ReadMode),
						WithPayer(testPayer()), WithChainID(serviceTestIdentity().ChainID), WithRecordKeeper(testRecordKeeper()),
						WithFWSSDataSetReader(&fakeFWSSDataSetReader{info: info}))
				}
				s := mustNewService(t, Options{Resolver: r})
				_, err := s.Upload(t.Context(), strings.NewReader("data"), &UploadOptions{Copies: 1, ReadMode: mode})
				if change == "unchanged" {
					if !errors.Is(err, stop) || !stored.Equal(info.ProviderID) {
						t.Fatalf("control: stored=%v error=%v", stored, err)
					}
					return
				}
				if !stored.IsZero() || selections.Load() != 1 || errors.Is(err, ErrNoEndorsedProvider) {
					t.Fatalf("stored=%v selections=%d err=%v", stored, selections.Load(), err)
				}
				if change == "terminated" {
					requireDataSetPDPPaymentTerminated(t, err, info.DataSetID, info.PDPEndEpoch)
				} else if !errors.Is(err, want) {
					t.Fatalf("want %v, got %v", want, err)
				}
			})
		}
	}
}

func TestSnapshotFailureCannotBecomePartialSelection(t *testing.T) {
	for _, wrapped := range []error{ErrInvalidArgument, ErrNoHealthyProviders, ErrInsufficientUploadContexts} {
		cause := fmt.Errorf("snapshot failed: %w", wrapped)
		r := newSnapshotProbeResolver(t, 2, func(_ context.Context, id types.BigInt) error {
			if id.Equal(testID(2)) {
				return cause
			}
			return nil
		})
		opts := SelectUploadContextsOptions{Copies: 1, ReadMode: ReadRestricted}
		if got, err := r.ResolveUploadContexts(t.Context(), opts); err != nil || len(got) != 1 {
			t.Fatalf("unneeded candidate: got=%v err=%v", got, err)
		}
		opts.Copies = 2
		if got, err := r.ResolveUploadContexts(t.Context(), opts); got != nil || !errors.Is(err, cause) {
			t.Errorf("secondary: got=%v want=%v err=%v", got, cause, err)
		}
		svc := mustNewService(t, Options{Resolver: r})
		if got, err := svc.SelectUploadContexts(t.Context(), opts); got != nil || !errors.Is(err, cause) {
			t.Errorf("service selection: got=%v want=%v err=%v", got, cause, err)
		}
	}
}

type snapshotReplacementResolver struct {
	*fakeResolver
	selectTarget *ServiceResolver
}

func (r snapshotReplacementResolver) SelectReplacement(ctx context.Context, opts SelectProviderContextOptions) (StorageContext, error) {
	r.replacementCalls++
	return r.selectTarget.SelectReplacement(ctx, opts)
}

func TestReplacementSnapshotConflictStopsCopy(t *testing.T) {
	for _, tc := range []struct {
		stage   string
		readErr error
	}{
		{"selection", nil},
		{"binding", nil},
		{"preflight", nil},
		{"missing", fmt.Errorf("missing snapshot: %w", warmstorage.ErrNotFound)},
		{"inconsistent", fmt.Errorf("duplicate metadata key: %w", iabi.ErrInconsistentSnapshot)},
		{"transient", io.ErrUnexpectedEOF},
	} {
		t.Run(tc.stage, func(t *testing.T) {
			targets, _ := pipelineTestTargets(t, 4)
			pullErr := errors.New("pull failed")
			targets[3].(*fakeUploadContext).pullFn = func(context.Context, PullRequest) (*PullResult, error) {
				return nil, pullErr
			}
			fake := &fakeResolver{contexts: targets[2:], replacements: targets[:2]}
			var resolver UploadResolver = fake
			wantErr := ErrInvalidArgument
			restricted := tc.stage == "selection" || tc.stage == "binding"
			if restricted {
				r := newSnapshotProbeResolver(t, 1, func(context.Context, types.BigInt) error { return nil })
				if tc.stage == "selection" {
					catalog := r.warmStorage.(probeSnapshotCatalog)
					// The directory advertises restricted access, the snapshot does not.
					catalog.fixture.dataSetsByID = map[string]*warmstorage.DataSetInfo{testIDKey(1): activePrepareDataSetInfo(testID(1))}
				} else {
					factory := r.newContext
					r.newContext = func(p Provider, opts ContextFactoryOptions) (*ProviderContext, error) {
						c, err := factory(p, opts)
						if err == nil {
							c.core.payer = testProvider().Payee
						}
						return c, err
					}
				}
				resolver = snapshotReplacementResolver{fake, r}
				for _, c := range targets[2:] {
					c.(*fakeUploadContext).dataSetMetadata = map[string]string{"read": "restricted"}
				}
			} else {
				ref, _ := targets[0].DataSetRef()
				reader := &fakeFWSSDataSetReader{infoErr: tc.readErr}
				if tc.readErr == nil {
					reader.info, _ = defaultTermsReader{ref: ref}.GetDataSet(t.Context(), ref.DataSetID())
					reader.info.Payer = testProvider().Payee
				} else {
					wantErr = tc.readErr
				}
				bad := mustWritableProviderContext(t, &fakePDPProviderClient{}, WithFWSSDataSetReader(reader))
				target, err := bad.ForDataSet(ref)
				if err != nil {
					t.Fatal(err)
				}
				fake.replacements[0] = target
			}
			svc := mustNewService(t, Options{Resolver: resolver, MaxSecondaryAttempts: 3})
			opts := &UploadOptions{Copies: 2}
			if restricted {
				opts.ReadMode = ReadRestricted
				opts.PullAuthorization = func(context.Context, AuthorizationRequest) (string, error) { return "FOC-Grant source", nil }
			}
			got, err := svc.Upload(t.Context(), strings.NewReader("data"), opts)
			if err != nil || got == nil || len(got.FailedAttempts) != 2 {
				t.Fatalf("result=%+v replacements=%d err=%v", got, fake.replacementCalls, err)
			}
			if tc.stage == "transient" {
				if !got.Complete || fake.replacementCalls != 2 {
					t.Fatalf("expected successful replacement after temporary failure: %+v", got)
				}
			} else if !got.PartialSuccess() || fake.replacementCalls != 1 {
				t.Fatalf("expected replacement to stop after conflict: %+v", got)
			}
			attempt := got.FailedAttempts[1]
			if !errors.Is(got.FailedAttempts[0].Err, pullErr) || !attempt.ProviderID.Equal(testID(1)) || !errors.Is(attempt.Err, wantErr) || attempt.Stage != CopyStagePresign {
				t.Fatalf("attempts=%+v", got.FailedAttempts)
			}
		})
	}
}

func TestConflictingReplacementIsExcludedFromOtherSlots(t *testing.T) {
	conflict := errors.New("snapshot failed")
	r := newSnapshotProbeResolver(t, 1, func(context.Context, types.BigInt) error { return conflict })
	r.newContext = func(p Provider, opts ContextFactoryOptions) (*ProviderContext, error) {
		client := &fakePDPProviderClient{checkRestrictedFn: func(context.Context) error { return nil }}
		return newProviderContext(p, client, nil, WithReadMode(opts.ReadMode), WithPayer(testPayer()),
			WithChainID(serviceTestIdentity().ChainID), WithRecordKeeper(testRecordKeeper()), WithFWSSDataSetReader(defaultTermsReader{}))
	}
	p := uploadPipeline{
		ctx: t.Context(), service: mustNewService(t, Options{Resolver: r}), opts: &UploadOptions{ReadMode: ReadRestricted},
		replacementGate: make(chan struct{}, 1), usedProviders: make(map[string]types.BigInt),
	}
	if _, err := p.selectReplacement(); !errors.Is(err, conflict) {
		t.Fatalf("first slot: %v", err)
	}
	replacement, err := p.selectReplacement()
	if err != nil || replacement.err != nil || !replacement.target.ProviderID().Equal(testID(2)) {
		t.Fatalf("second slot: %+v err=%v", replacement, err)
	}
}
