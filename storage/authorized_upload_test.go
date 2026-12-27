package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/strahe/synapse-go/costs"
	"github.com/strahe/synapse-go/pdp"
	"github.com/strahe/synapse-go/types"
)

func restrictedUploadResolver(t *testing.T, allowPull bool) (*fakeResolver, cid.Cid) {
	t.Helper()
	return restrictedUploadCandidates(t, allowPull, 1, nil)
}

func restrictedUploadCandidates(t *testing.T, allowPull bool, slots int, onProbe func(uint64)) (*fakeResolver, cid.Cid) {
	t.Helper()
	targets, piece := pipelineTestTargets(t, 1)
	primary := targets[0].(*fakeUploadContext)
	primary.dataSetMetadata = map[string]string{"read": "restricted"}
	primary.pieceURL = primary.endpoint + "/download/" + piece.PieceCID.String()

	secondary := func(id uint64) *DataSetContext {
		t.Helper()
		provider := testProvider()
		provider.ID = testID(id)
		provider.ServiceURL = fmt.Sprintf("https://sp-%d.example.com", id)
		ref := testCommitDataSetRef(id, id+10)
		add := "/pdp/data-sets/" + ref.DataSetID().String() + "/pieces"
		status := add + "/added/" + chainCheckTx
		transport := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			if r.Body != nil {
				defer func() { _ = r.Body.Close() }()
			}
			resp := httptest.NewRecorder()
			if r.URL.Path != "/pdp/piece/pull" && r.Header.Get("Authorization") != "" {
				t.Error("unexpected authorization outside pull")
			}
			switch r.URL.Path {
			case "/version":
				if onProbe != nil {
					onProbe(id)
				}
				_, _ = resp.WriteString("1.29.5")
			case "/pdp/piece/pull":
				if !allowPull {
					t.Error("sent pull without permission")
				}
				if r.Header.Get("Authorization") != fmt.Sprintf("FOC-Grant for-%d", id) {
					t.Errorf("wrong authorization for provider %d", id)
				}
				if id%2 == 0 {
					resp.WriteHeader(http.StatusTooManyRequests)
				} else {
					_, _ = fmt.Fprintf(resp, `{"status":"complete","pieces":[{"pieceCid":%q,"status":"complete"}]}`, piece.PieceCID.String())
				}
			case add:
				resp.Header().Set("Location", status)
			case status:
				_, _ = fmt.Fprintf(resp, `{"txHash":%q,"txStatus":"confirmed","dataSetId":%s,
					"pieceCount":1,"addMessageOk":true,"piecesAdded":true,"confirmedPieceIds":[1]}`, chainCheckTx, ref.DataSetID())
			default:
				return nil, fmt.Errorf("unexpected path %s", r.URL.Path)
			}
			return resp.Result(), nil
		})
		client, err := pdp.New(provider.ServiceURL, pdp.WithHTTPClient(&http.Client{Transport: transport}))
		if err != nil {
			t.Fatal(err)
		}
		identity := serviceTestIdentity()
		target, err := NewDataSetContext(provider, client, mustTestSigner(t), ref,
			WithPayer(identity.Payer), WithChainID(identity.ChainID), WithRecordKeeper(identity.RecordKeeper),
			WithFWSSDataSetReader(restrictedSnapshot{defaultTermsReader{ref: ref}}))
		if err != nil {
			t.Fatal(err)
		}
		return target
	}
	r := &fakeResolver{contexts: []StorageContext{primary}}
	for i := range uint64(slots) {
		r.contexts = append(r.contexts, secondary(2*i+2))
		r.replacements = append(r.replacements, secondary(2*i+3))
	}
	return r, piece.PieceCID
}

func TestConcurrentRestrictedReplacementsProbeEachClient(t *testing.T) {
	var probes [6]atomic.Int32
	resolver, _ := restrictedUploadCandidates(t, true, 2, func(id uint64) { probes[id].Add(1) })
	service := mustNewService(t, Options{Resolver: resolver, PullConcurrency: 2})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ready := make(chan struct{})
	var replacements atomic.Int32
	got, err := service.Upload(ctx, strings.NewReader("data"), &UploadOptions{
		Copies: 3, ReadMode: ReadRestricted,
		PullAuthorization: func(ctx context.Context, req AuthorizationRequest) (string, error) {
			var id int
			if _, err := fmt.Sscanf(req.Endpoint, "https://sp-%d.example.com/pdp/piece/pull", &id); err != nil {
				return "", err
			}
			if id%2 == 1 {
				if replacements.Add(1) == 2 {
					close(ready)
				}
				select {
				case <-ready:
				case <-ctx.Done():
					return "", ctx.Err()
				}
			}
			return fmt.Sprintf("FOC-Grant for-%d", id), nil
		},
	})
	if err != nil || !got.Complete || len(got.FailedAttempts) != 2 || replacements.Load() != 2 {
		t.Fatalf("upload=%+v err=%v", got, err)
	}
	for id := 2; id <= 5; id++ {
		if n := probes[id].Load(); n != 1 {
			t.Errorf("provider %d: %d probes, want 1", id, n)
		}
	}
}

func TestRestrictedPullResumeKeepsAcceptedGrant(t *testing.T) {
	pc := mustPieceInfo(t).CIDv2
	source := "https://source.example.com/download/" + pc.String()
	validGrant := "FOC-Grant first"
	var acceptedGrant string
	var original []byte
	var grants []string
	transport := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		switch r.URL.Path {
		case "/version":
			_, _ = rec.WriteString("1.29.5")
		case "/pdp/piece/pull":
			defer func() { _ = r.Body.Close() }()
			body, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			header := r.Header.Get("Authorization")
			grants = append(grants, header)
			if original == nil {
				original = body
				acceptedGrant = header
				_, _ = rec.WriteString(`{"status":"pending"}`)
			} else {
				if !bytes.Equal(body, original) {
					t.Error("resumed pull changed the original request body")
				}
				status := PullStatusComplete
				if acceptedGrant != validGrant {
					status = PullStatusFailed
				}
				_, _ = fmt.Fprintf(rec, `{"status":%q,"pieces":[{"pieceCid":%q,"status":%q}]}`, status, pc.String(), status)
			}
		default:
			return nil, fmt.Errorf("unexpected path %s", r.URL.Path)
		}
		return rec.Result(), nil
	})
	client, err := pdp.New(testProvider().ServiceURL, pdp.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	target := mustWritableProviderContext(t, client, WithReadMode(ReadRestricted))
	extra, err := target.PresignForCommit(t.Context(), []PieceInput{{PieceCID: pc}})
	if err != nil {
		t.Fatal(err)
	}
	var resolutions int
	req := PullRequest{
		Pieces: []cid.Cid{pc}, ExtraData: extra,
		From: func(cid.Cid) string {
			resolutions++
			return source
		},
		PullAuthorization: func(context.Context, AuthorizationRequest) (string, error) { return validGrant, nil },
	}
	if result, err := target.SubmitPull(t.Context(), req); err != nil || result.Status != PullStatusPending {
		t.Fatalf("submit: %+v, %v", result, err)
	}
	validGrant = "FOC-Grant second"
	result, err := target.Pull(t.Context(), req)
	if !errors.Is(err, pdp.ErrPullFailed) || result == nil || result.Status != PullStatusFailed ||
		len(result.Pieces) != 1 || result.Pieces[0].PieceCID != pc || result.Pieces[0].Status != PullStatusFailed {
		t.Fatalf("resume with expired original grant: %+v, %v", result, err)
	}
	if resolutions != 2 || !slices.Equal(grants, []string{"FOC-Grant first", "FOC-Grant second"}) {
		t.Fatalf("source resolutions=%d, grants=%v", resolutions, grants)
	}
}

func TestRestrictedUploadRequiresAuthorizationBeforeStore(t *testing.T) {
	resolver, _ := restrictedUploadResolver(t, false)
	resolver.captureFn = func(SelectUploadContextsOptions) {
		t.Fatal("selected providers before validating authorization options")
	}
	resolver.contexts[0].(*fakeUploadContext).storeFn = func(context.Context, io.Reader, *StoreOptions) (*StoreResult, error) {
		t.Fatal("started store without pull authorization")
		return nil, nil
	}
	svc := mustNewService(t, Options{Resolver: resolver})
	input := &readCountingReader{}
	if _, err := svc.Upload(t.Context(), input, &UploadOptions{Copies: 2, ReadMode: ReadRestricted}); !errors.Is(err, ErrAuthorization) {
		t.Fatalf("automatic upload: %v", err)
	}
	if _, err := svc.Upload(t.Context(), input, &UploadOptions{
		Copies: 1,
		PullAuthorization: func(context.Context, AuthorizationRequest) (string, error) {
			return "", errors.New("unexpected public authorization")
		},
	}); !errors.Is(err, ErrAuthorization) {
		t.Fatalf("public upload: %v", err)
	}
	if _, err := svc.UploadToContexts(t.Context(), input, resolver.contexts, nil); !errors.Is(err, ErrAuthorization) {
		t.Fatalf("explicit upload: %v", err)
	}
	if input.reads != 0 {
		t.Fatalf("read input %d times", input.reads)
	}
}

func TestRestrictedUploadDeclinedKeepsPrimary(t *testing.T) {
	resolver, _ := restrictedUploadResolver(t, false)
	denied := errors.New("private refusal")
	svc := mustNewService(t, Options{Resolver: resolver})
	result, err := svc.Upload(t.Context(), strings.NewReader("data"), &UploadOptions{
		Copies: 2, ReadMode: ReadRestricted,
		PullAuthorization: func(context.Context, AuthorizationRequest) (string, error) { return "", denied },
	})
	if err != nil || result == nil || !result.PartialSuccess() || result.RequestedCopies != 2 || len(result.Copies) != 1 ||
		result.Copies[0].Role != CopyRolePrimary || resolver.replacementCalls != 0 || len(result.FailedAttempts) != 1 {
		t.Fatalf("result=%+v error=%v replacements=%d", result, err, resolver.replacementCalls)
	}
	failure := result.FailedAttempts[0]
	if failure.Stage != CopyStagePull || !failure.ProviderID.Equal(testID(2)) || !errors.Is(failure.Err, ErrAuthorization) ||
		!errors.Is(failure.Err, denied) || strings.Contains(failure.Err.Error(), denied.Error()) {
		t.Fatalf("unexpected authorization failure: %+v", failure)
	}
}

func TestRestrictedPullRecoveryAfterRefusal(t *testing.T) {
	for _, batched := range []bool{false, true} {
		for _, declineAt := range []int{1, 2} {
			t.Run(fmt.Sprintf("batched=%t/declineAt=%d", batched, declineAt), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					var posts, grants int
					client := transferClient(t, func(w http.ResponseWriter, r *http.Request) {
						if r.URL.Path == "/version" {
							_, _ = io.WriteString(w, "1.29.5")
							return
						}
						if r.URL.Path != "/pdp/piece/pull" || r.Method != http.MethodPost || posts != 0 {
							t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
							w.WriteHeader(http.StatusBadRequest)
							return
						}
						posts++
						w.WriteHeader(http.StatusTooManyRequests)
					})
					targets, piece := pipelineTestTargets(t, 2)
					primary := targets[1].(*fakeUploadContext)
					primary.dataSetMetadata = map[string]string{"read": "restricted"}
					primary.pieceURL = primary.endpoint + "/download/" + piece.PieceCID.String()
					reader := &fakeFWSSDataSetReader{findErr: io.ErrUnexpectedEOF}
					secondary := mustWritableProviderContext(t, client, WithReadMode(ReadRestricted), WithFWSSDataSetReader(reader))
					opts := Options{CostCalculator: &stubCostCalc{out: &costs.MultiContextCosts{Ready: true}}}
					if batched {
						opts.UploadBatcher = chainCheckUploadBatcher(t)
					}
					svc := mustNewService(t, opts)
					denied := errors.New("declined")
					result, err := svc.UploadToContexts(t.Context(), strings.NewReader("data"), []StorageContext{primary, secondary}, &UploadToContextsOptions{
						PullAuthorization: func(context.Context, AuthorizationRequest) (string, error) {
							grants++
							if grants >= declineAt {
								return "", denied
							}
							return "FOC-Grant test", nil
						},
					})
					if err != nil || result == nil || !result.PartialSuccess() || len(result.FailedAttempts) != 1 {
						t.Fatalf("result=%+v error=%v", result, err)
					}
					failure := result.FailedAttempts[0]
					if failure.Stage != CopyStagePull || !errors.Is(failure.Err, denied) || grants != declineAt || posts != declineAt-1 {
						t.Fatalf("failure=%+v grants=%d posts=%d", failure, grants, posts)
					}
					quote, err := svc.Prepare(t.Context(), &PrepareOptions{Contexts: []StorageContext{secondary}, PieceSizes: []uint64{127}})
					if posts == 0 {
						if reader.findCalls != 0 || err != nil || quote == nil {
							t.Fatalf("unsent pull: lookups=%d quote=%v error=%v", reader.findCalls, quote, err)
						}
					} else if reader.findCalls != 1 || !errors.Is(err, reader.findErr) || quote != nil {
						t.Fatalf("posts=%d lookups=%d quote=%v error=%v", posts, reader.findCalls, quote, err)
					}
				})
			})
		}
	}
}

func TestRestrictedUploadReauthorizesReplacement(t *testing.T) {
	for _, batched := range []bool{false, true} {
		t.Run(fmt.Sprintf("batched=%t", batched), func(t *testing.T) {
			resolver, pc := restrictedUploadResolver(t, true)
			opts := Options{Resolver: resolver}
			if batched {
				opts.UploadBatcher = mustUploadBatcher(t, serviceTestIdentity(), mustTestSigner(t), WithUploadIdleWait(0))
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var endpoints []string
			svc := mustNewService(t, opts)
			result, err := svc.Upload(ctx, strings.NewReader("data"), &UploadOptions{
				Copies: 2, DataSetMetadata: map[string]string{"read": "restricted"},
				PullAuthorization: func(_ context.Context, req AuthorizationRequest) (string, error) {
					if req.Operation != AuthorizePull || len(req.Pieces) != 1 || req.Pieces[0].PieceCID != pc ||
						req.Pieces[0].SourceURL != resolver.contexts[0].PieceURL(pc) {
						t.Errorf("unexpected pull authorization: %+v", req)
					}
					endpoints = append(endpoints, req.Endpoint)
					return fmt.Sprintf("FOC-Grant for-%d", len(endpoints)+1), nil
				},
			})
			if err != nil || result == nil || !result.Complete || len(result.Copies) != 2 ||
				!result.Copies[1].ProviderID.Equal(testID(3)) || len(result.FailedAttempts) != 1 ||
				!errors.Is(result.FailedAttempts[0].Err, pdp.ErrPullQueueFull) {
				t.Fatalf("result=%+v error=%v", result, err)
			}
			want := []string{"https://sp-2.example.com/pdp/piece/pull", "https://sp-3.example.com/pdp/piece/pull"}
			if !slices.Equal(endpoints, want) || result.Copies[1].RetrievalURL != "https://sp-3.example.com/download/"+pc.String() {
				t.Fatalf("endpoints=%v replacement=%+v", endpoints, result.Copies[1])
			}
		})
	}
}

func TestRestrictedUploadsShareCommitButNotAuthorization(t *testing.T) {
	identity := serviceTestIdentity()
	batcher := mustUploadBatcher(t, identity, mustTestSigner(t), WithoutUploadIdleWait(), WithoutUploadMaxWait())
	svc := mustNewService(t, Options{UploadBatcher: batcher})
	primary, secondary := sharedServiceTestTargets(t, identity, 2)
	primary.dataSetMetadata = map[string]string{"read": "restricted"}
	secondary.dataSetMetadata = map[string]string{"read": "restricted"}
	commits := recordSharedBatchCommits(secondary)
	secondary.pullFn = func(ctx context.Context, req PullRequest) (*PullResult, error) {
		if req.PullAuthorization == nil || len(req.Pieces) != 1 {
			t.Error("expected a separately authorized pull for one piece")
			return nil, ErrAuthorization
		}
		pc := req.Pieces[0]
		header, err := req.PullAuthorization(ctx, AuthorizationRequest{
			Operation: AuthorizePull, Endpoint: secondary.endpoint,
			Pieces: []pdp.PullPieceInput{{PieceCID: pc}},
		})
		if err != nil || header != "FOC-Grant "+pc.String() {
			t.Errorf("pull used the wrong authorization for %s: %v", pc, err)
		}
		return &PullResult{Status: PullStatusComplete}, nil
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	entered, release := make(chan struct{}, 2), make(chan struct{})
	outcomes := make(chan sharedServiceUploadOutcome, 2)
	for range 2 {
		go func() {
			var stored cid.Cid
			result, err := svc.UploadToContexts(ctx, strings.NewReader("data"), []StorageContext{primary, secondary}, &UploadToContextsOptions{
				OnStored: func(_ types.BigInt, pc cid.Cid) { stored = pc },
				PullAuthorization: func(ctx context.Context, _ AuthorizationRequest) (string, error) {
					entered <- struct{}{}
					select {
					case <-release:
						return "FOC-Grant " + stored.String(), nil
					case <-ctx.Done():
						return "", ctx.Err()
					}
				},
			})
			outcomes <- sharedServiceUploadOutcome{result: result, err: err}
		}()
	}
	for range 2 {
		awaitPipeline(t, entered)
	}
	close(release)
	if err := svc.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	assertSharedSecondaryUploads(t, outcomes, 2)
	if got := commits.snapshot(); len(got) != 1 || got[0].pieces != 2 {
		t.Fatalf("secondary commits=%+v, want both pieces in one commit", got)
	}
}

func TestRestrictedUploadAuthorizationPanic(t *testing.T) {
	resolver, _ := restrictedUploadResolver(t, false)
	var logs bytes.Buffer
	svc := mustNewService(t, Options{Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	const secret = "private authorization detail"
	caught := recoverPanic(func() {
		_, _ = svc.UploadToContexts(t.Context(), strings.NewReader("data"), resolver.contexts, &UploadToContextsOptions{
			PullAuthorization: func(context.Context, AuthorizationRequest) (string, error) { panic(secret) },
		})
	})
	if caught != secret || strings.Contains(logs.String(), secret) {
		t.Fatal("authorization panic was not propagated privately to the caller")
	}
}

func TestNestedStoreChecksVersionIndependently(t *testing.T) {
	for _, hook := range []string{"authorization", "transport"} {
		t.Run(hook, func(t *testing.T) {
			resolver, _ := restrictedUploadResolver(t, false)
			target := resolver.contexts[1].(*DataSetContext)
			input := new(readCountingReader)
			var nestedErr error
			var probes, sessions int
			nested := func(ctx context.Context) {
				_, nestedErr = target.Store(ctx, input, nil)
			}
			transport := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				switch r.URL.Path {
				case "/version":
					probes++
					if probes == 1 {
						_, _ = rec.WriteString("1.29.5")
					} else {
						_, _ = rec.WriteString("1.29.4")
					}
				case "/pdp/piece/pull":
					nested(r.Context())
					rec.WriteHeader(http.StatusBadRequest)
				case "/pdp/piece/uploads":
					sessions++
					rec.WriteHeader(http.StatusBadRequest)
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
				}
				return rec.Result(), nil
			})
			client, err := pdp.New(target.ServiceURL(), pdp.WithMaxRetries(0), pdp.WithHTTPClient(&http.Client{Transport: transport}))
			if err != nil {
				t.Fatal(err)
			}
			target.core.client = client
			opts := &UploadToContextsOptions{PullAuthorization: func(ctx context.Context, _ AuthorizationRequest) (string, error) {
				if hook == "authorization" {
					nested(ctx)
					return "", ErrAuthorization
				}
				return "FOC-Grant outer", nil
			}}
			res, outerErr := mustNewService(t, Options{}).UploadToContexts(t.Context(), strings.NewReader("data"), resolver.contexts, opts)
			if outerErr != nil || res == nil || !res.PartialSuccess() || !errors.Is(nestedErr, pdp.ErrRestrictedUnsupported) || probes != 2 || sessions != 0 || input.reads != 0 {
				t.Logf("outer=%+v err=%v", res, outerErr)
				t.Fatalf("nested store: err=%v probes=%d sessions=%d reads=%d", nestedErr, probes, sessions, input.reads)
			}
		})
	}
}
