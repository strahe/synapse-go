//go:build integration

package integration_test

import (
	"bytes"
	"context"
	crypto_rand "crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/ipfs/go-cid"

	synapse "github.com/strahe/synapse-go"
	"github.com/strahe/synapse-go/costs"
	"github.com/strahe/synapse-go/internal/contracts/pdpverifier"
	"github.com/strahe/synapse-go/internal/integrationtest"
	"github.com/strahe/synapse-go/payments"
	"github.com/strahe/synapse-go/pdp"
	"github.com/strahe/synapse-go/piece"
	"github.com/strahe/synapse-go/storage"
	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

type pipelineGateTransport struct {
	base         http.RoundTripper
	mu           sync.Mutex
	endpoint     string
	entered      chan struct{}
	release      <-chan struct{}
	once         *sync.Once
	putDeadlines []time.Duration
}

func (tr *pipelineGateTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	tr.mu.Lock()
	endpoint, entered, release, once := tr.endpoint, tr.entered, tr.release, tr.once
	if req.Method == http.MethodPut {
		remaining := time.Duration(0)
		if deadline, ok := req.Context().Deadline(); ok {
			remaining = time.Until(deadline)
		}
		tr.putDeadlines = append(tr.putDeadlines, remaining)
	}
	tr.mu.Unlock()
	if req.Method == http.MethodPost && req.URL.String() == endpoint {
		once.Do(func() { close(entered) })
		select {
		case <-release:
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
	}
	return tr.base.RoundTrip(req)
}

func (tr *pipelineGateTransport) arm(t *testing.T, baseURL string) (<-chan struct{}, func()) {
	t.Helper()
	endpoint, err := url.JoinPath(baseURL, "pdp/piece/pull")
	if err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	tr.mu.Lock()
	tr.endpoint, tr.entered, tr.release, tr.once = endpoint, entered, release, &sync.Once{}
	tr.mu.Unlock()
	return entered, sync.OnceFunc(func() { close(release) })
}

type pipelineFixture struct {
	client    *synapse.Client
	transport *pipelineGateTransport
	contexts  []storage.StorageContext
	created   map[string]types.BigInt
}

func newPipelineFixture(t *testing.T, ctx context.Context, batched bool, copies int) *pipelineFixture {
	t.Helper()
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.Proxy = nil
	t.Cleanup(base.CloseIdleConnections)
	transport := &pipelineGateTransport{base: base}
	opts := []synapse.ClientOption{
		synapse.WithHTTPClient(&http.Client{Transport: transport, Timeout: 10 * time.Minute}),
		synapse.WithUploadPullConcurrency(2),
	}
	if batched {
		opts = append(opts, synapse.WithUploadBatching(storage.WithUploadIdleWait(0)))
	}
	client := integrationtest.NewDefaultClient(t, ctx, opts...)
	if client.Chain().ChainID() != calibrationChainID {
		t.Fatal("upload pipeline acceptance requires calibration")
	}
	run := fmt.Sprintf("pipeline-%d", time.Now().UnixNano())
	metadata := map[string]string{"source": "integration-upload-pipeline", "run": run}
	selection, err := client.Storage().SelectUploadContexts(ctx, storage.SelectUploadContextsOptions{
		Copies: copies, DataSetMetadata: metadata, AllowUnendorsedPrimary: true,
	})
	if err != nil {
		t.Fatalf("%d healthy providers required for pipeline acceptance: %v", copies, err)
	}
	if selection == nil || !selection.Complete || len(selection.Contexts) != copies {
		t.Fatalf("selection=%+v, want %d contexts", selection, copies)
	}
	for _, target := range selection.Contexts {
		if _, bound := target.DataSetRef(); bound {
			t.Fatal("unique pipeline metadata unexpectedly reused a dataset")
		}
		t.Logf("selected provider=%s endpoint=%s", target.ProviderID(), target.ServiceURL())
	}
	created := make(map[string]types.BigInt)
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cleanupCancel()
		if err := client.Storage().Flush(cleanupCtx); err != nil {
			t.Logf("pipeline cleanup Flush: %v", err)
		}
		if len(created) < copies {
			dataSets, err := client.Storage().FindDataSets(cleanupCtx, &storage.FindDataSetsOptions{OnlyManaged: true})
			if err != nil {
				t.Errorf("reconcile pipeline datasets: %v", err)
			}
			for _, ds := range dataSets {
				if ds != nil && ds.Payer == client.Address() && ds.Metadata["run"] == run {
					created[ds.DataSetID.String()] = ds.DataSetID
				}
			}
		}
		for _, id := range created {
			info, meta, err := client.WarmStorage().GetDataSetWithMetadata(cleanupCtx, id)
			if err != nil || info == nil || info.Payer != client.Address() || meta["run"] != run {
				t.Errorf("cannot verify pipeline data set %s for cleanup: %v", id, err)
				continue
			}
			terminateDataSetOnCleanup(t, client, id, "UploadPipeline")
		}
	})
	return &pipelineFixture{client: client, transport: transport, contexts: selection.Contexts, created: created}
}

func (f *pipelineFixture) remember(result *storage.UploadResult) {
	if result != nil {
		for _, cp := range result.Copies {
			if cp.IsNewDataSet && !cp.DataSetID.IsZero() {
				f.created[cp.DataSetID.String()] = cp.DataSetID
			}
		}
	}
}

const pipelinePieceSize = 128 * 1024

func pipelinePayload(t *testing.T) []byte {
	t.Helper()
	payload := make([]byte, pipelinePieceSize)
	if _, err := crypto_rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	return payload
}

func (f *pipelineFixture) prepare(t *testing.T, ctx context.Context, sizes ...uint64) {
	t.Helper()
	prep, err := f.client.Storage().Prepare(ctx, &storage.PrepareOptions{
		Contexts: f.contexts, PieceSizes: sizes,
		ExtraRunwayEpochs: integrationtest.FundingExtraRunwayEpochs,
		BufferEpochs:      new(int64(integrationtest.FundingBufferEpochs)),
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if prep.Transaction != nil {
		result, err := prep.Transaction.Execute(ctx, payments.WithWait(txWaitTimeout))
		if err != nil {
			t.Fatalf("Prepare.Execute: %v", err)
		}
		if result.Receipt == nil || result.Receipt.Status != 1 {
			t.Fatalf("funding receipt=%+v", result.Receipt)
		}
	}
}

func (f *pipelineFixture) bind(t *testing.T, ctx context.Context, result *storage.UploadResult) {
	t.Helper()
	if result == nil || !result.Complete || len(result.Copies) != len(f.contexts) {
		t.Fatalf("result=%+v, want %d confirmed copies", result, len(f.contexts))
	}
	for i, cp := range result.Copies {
		if !cp.ProviderID.Equal(f.contexts[i].ProviderID()) {
			t.Fatalf("result order changed at slot %d", i)
		}
		bound, err := f.client.Storage().NewDataSetContext(ctx, cp.DataSetID, storage.NewDataSetContextOptions{})
		if err != nil {
			t.Fatalf("open confirmed pipeline dataset: %v", err)
		}
		f.contexts[i] = bound
	}
}

func TestIntegration_UploadPipelines(t *testing.T) {
	for _, batched := range []bool{false, true} {
		t.Run(fmt.Sprintf("batched=%t", batched), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Minute)
			defer cancel()
			f := newPipelineFixture(t, ctx, batched, 3)
			if f.contexts[1].ServiceURL() == f.contexts[2].ServiceURL() {
				t.Fatal("pipeline gate requires distinct secondary endpoints")
			}
			for _, stage := range []string{"new-data-sets", "existing-data-sets"} {
				f.prepare(t, ctx, pipelinePieceSize)
				result := f.uploadWithGate(t, ctx, pipelinePayload(t), stage)
				f.bind(t, ctx, result)
			}
			f.transport.mu.Lock()
			putDeadlines := slices.Clone(f.transport.putDeadlines)
			f.transport.mu.Unlock()
			if len(putDeadlines) == 0 {
				t.Fatal("no streaming PUT observed")
			}
			for _, remaining := range putDeadlines {
				if remaining <= 0 || remaining > 10*time.Minute {
					t.Fatalf("streaming PUT deadline remaining=%s, want within custom HTTP timeout of 10m", remaining)
				}
			}
		})
	}
}

func TestIntegration_CancelAfterCompletedPull(t *testing.T) {
	for _, batched := range []bool{false, true} {
		t.Run(fmt.Sprintf("batched=%t", batched), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Minute)
			defer cancel()
			f := newPipelineFixture(t, ctx, batched, 2)
			f.prepare(t, ctx, pipelinePieceSize, pipelinePieceSize)
			service := f.client.Storage()
			seed, err := service.UploadToContexts(ctx, bytes.NewReader(pipelinePayload(t)), f.contexts, nil)
			f.remember(seed)
			if err != nil {
				t.Fatalf("create pipeline data sets: %v", err)
			}
			f.bind(t, ctx, seed)

			uploadCtx, cancelUpload := context.WithCancel(ctx)
			defer cancelUpload()
			var completedPulls, completedCallbacks int
			result, err := service.UploadToContexts(uploadCtx, bytes.NewReader(pipelinePayload(t)), f.contexts, &storage.UploadToContextsOptions{
				OnPullProgress: func(_ types.BigInt, _ cid.Cid, status storage.PullStatus) {
					if status == storage.PullStatusComplete {
						completedPulls++
						cancelUpload()
					}
				},
				OnCopyComplete: func(types.BigInt, cid.Cid) { completedCallbacks++ },
			})
			f.remember(result)
			var failures []storage.FailedAttempt
			switch {
			case err == nil && result != nil:
				if result.Complete {
					t.Fatalf("result=%+v, want incomplete upload after cancellation", result)
				}
				failures = result.FailedAttempts
			case errors.Is(err, context.Canceled):
				commitErr, ok := errors.AsType[*storage.CommitError](err)
				if !ok {
					t.Fatalf("error=%v, want CommitError", err)
				}
				failures = commitErr.FailedAttempts
			default:
				t.Fatalf("result=%+v error=%v, want cancellation diagnostics", result, err)
			}
			if completedPulls != 1 || completedCallbacks != 0 {
				t.Fatalf("completed pulls=%d copy callbacks=%d, want completed pull and suppressed callback", completedPulls, completedCallbacks)
			}
			if !slices.ContainsFunc(failures, func(failure storage.FailedAttempt) bool {
				return failure.ProviderID.Equal(f.contexts[1].ProviderID()) && failure.Stage == storage.CopyStageCommit &&
					errors.Is(failure.Err, context.Canceled)
			}) {
				t.Fatalf("failures=%+v, want cancellation recorded for completed secondary pull", failures)
			}
		})
	}
}

func (f *pipelineFixture) uploadWithGate(t *testing.T, ctx context.Context, payload []byte, stage string) *storage.UploadResult {
	t.Helper()
	uploadCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	entered, release := f.transport.arm(t, f.contexts[1].ServiceURL())
	defer release()
	added := make(chan types.BigInt, len(f.contexts))
	type outcome struct {
		result *storage.UploadResult
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		result, err := f.client.Storage().UploadToContexts(uploadCtx, bytes.NewReader(payload), f.contexts, &storage.UploadToContextsOptions{
			OnPiecesAdded: func(txHash string, providerID types.BigInt, _ []storage.SubmittedPiece) {
				t.Logf("%s submitted provider=%s tx=%s", stage, providerID, txHash)
				added <- providerID
			},
		})
		done <- outcome{result, err}
	}()
	consumed := false
	defer func() {
		if consumed {
			return
		}
		release()
		cancel()
		select {
		case got := <-done:
			f.remember(got.result)
		case <-time.After(10 * time.Second):
			t.Error("pipeline upload did not stop after cancellation")
		}
	}()
	proofCtx, proofCancel := context.WithTimeout(ctx, 2*time.Minute)
	defer proofCancel()
	seen := make(map[string]bool)
	blocked := false
	for !blocked || !seen[f.contexts[0].ProviderID().String()] || !seen[f.contexts[2].ProviderID().String()] {
		select {
		case <-entered:
			blocked = true
			entered = nil
		case id := <-added:
			seen[id.String()] = true
		case got := <-done:
			consumed = true
			f.remember(got.result)
			t.Fatalf("%s upload ended before independent submission proof: result=%+v error=%v", stage, got.result, got.err)
		case <-proofCtx.Done():
			t.Fatalf("%s ready copies did not submit while slow pull was blocked: %v", stage, proofCtx.Err())
		}
	}
	t.Logf("%s primary and fast secondary submitted before releasing provider=%s", stage, f.contexts[1].ProviderID())
	release()
	select {
	case got := <-done:
		consumed = true
		f.remember(got.result)
		if got.err != nil {
			t.Fatalf("%s upload: %v", stage, got.err)
		}
		return got.result
	case <-ctx.Done():
		t.Fatalf("%s confirmations: %v", stage, ctx.Err())
		return nil
	}
}

// commitTimeoutTransport records the create-and-add submission to endpoint and
// alters the provider's answers for its status URL: hold rewrites them as
// pending, failStatus replaces them with 503 responses.
type commitTimeoutTransport struct {
	base             http.RoundTripper
	mu               sync.Mutex
	endpoint         string
	statusURL        string
	hold             bool
	failStatus       bool
	submissions      int
	pendingResponses int
	failedResponses  int
}

func (tr *commitTimeoutTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	tr.mu.Lock()
	submission := req.Method == http.MethodPost && req.URL.String() == tr.endpoint
	if submission {
		tr.submissions++
	}
	fail := tr.failStatus && req.Method == http.MethodGet && tr.statusURL != "" && req.URL.String() == tr.statusURL
	if fail {
		tr.failedResponses++
	}
	tr.mu.Unlock()
	if fail {
		return &http.Response{
			StatusCode: http.StatusServiceUnavailable,
			Status:     "503 Service Unavailable",
			Header:     make(http.Header),
			Body:       io.NopCloser(bytes.NewReader([]byte("status unavailable"))),
			Request:    req,
		}, nil
	}
	resp, err := tr.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	tr.mu.Lock()
	if submission && (resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated || resp.StatusCode == http.StatusAccepted) {
		if location := resp.Header.Get("Location"); location != "" {
			if statusURL, err := req.URL.Parse(location); err == nil && statusURL.Scheme == req.URL.Scheme && statusURL.Host == req.URL.Host {
				tr.statusURL = statusURL.String()
			}
		}
	}
	hold := tr.hold && req.Method == http.MethodGet && req.URL.String() == tr.statusURL
	tr.mu.Unlock()
	if !hold || (resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted) {
		return resp, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, pdp.MaxControlResponseBytes+1))
	_ = resp.Body.Close()
	if err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(body, &fields) == nil {
		var status, hash string
		_ = json.Unmarshal(fields["txStatus"], &status)
		_ = json.Unmarshal(fields["createMessageHash"], &hash)
		if (status == "pending" || status == "confirmed") && common.IsHexHash(hash) && common.HexToHash(hash) != (common.Hash{}) {
			fields["txStatus"] = json.RawMessage(`"pending"`)
			fields["dataSetCreated"] = json.RawMessage(`false`)
			delete(fields, "dataSetId")
			delete(fields, "ok")
			delete(fields, "confirmedTxHash")
			if pending, err := json.Marshal(fields); err == nil {
				body = pending
				tr.mu.Lock()
				tr.pendingResponses++
				tr.mu.Unlock()
			}
		}
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
	return resp, nil
}

func (tr *commitTimeoutTransport) restore() {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.hold = false
	tr.failStatus = false
}

func (tr *commitTimeoutTransport) failedStatusResponses() int {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return tr.failedResponses
}

// failNextSubmission records a new submission to endpoint and fails the status
// requests for it, starting the counters again.
func (tr *commitTimeoutTransport) failNextSubmission(endpoint string) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.endpoint = endpoint
	tr.statusURL = ""
	tr.hold = false
	tr.failStatus = true
	tr.submissions = 0
	tr.failedResponses = 0
}

type commitRPC struct {
	base          http.RoundTripper
	nonceSelector string
	leafSelector  string
	t             *testing.T
	held          atomic.Bool
	blocked       atomic.Int32
	client        *ethclient.Client
}

func newCommitRPC(t *testing.T, ctx context.Context) *commitRPC {
	t.Helper()
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.Proxy = nil
	t.Cleanup(base.CloseIdleConnections)
	h := &commitRPC{
		base:          base,
		t:             t,
		leafSelector:  "0x" + common.Bytes2Hex(crypto.Keccak256([]byte("getDataSetLeafCount(uint256)"))[:4]),
		nonceSelector: "0x" + common.Bytes2Hex(crypto.Keccak256([]byte("clientNonces(address,uint256)"))[:4]),
	}
	rpcClient, err := rpc.DialOptions(ctx, integrationtest.RPCURL(), rpc.WithHTTPClient(&http.Client{Transport: h}))
	if err != nil {
		t.Fatal(err)
	}
	h.client = ethclient.NewClient(rpcClient)
	t.Cleanup(h.client.Close)
	return h
}

func (h *commitRPC) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body == nil {
		return h.base.RoundTrip(req)
	}
	body, err := io.ReadAll(req.Body)
	_ = req.Body.Close()
	if err != nil {
		return nil, err
	}
	req.Body = io.NopCloser(bytes.NewReader(body))
	var call struct {
		ID     json.RawMessage   `json:"id"`
		Method string            `json:"method"`
		Params []json.RawMessage `json:"params"`
	}
	if json.Unmarshal(body, &call) == nil && call.Method == "eth_call" && len(call.Params) > 0 {
		var args struct {
			Input string `json:"input"`
			Data  string `json:"data"`
		}
		if json.Unmarshal(call.Params[0], &args) != nil {
			return h.base.RoundTrip(req)
		}
		matches := func(selector string) bool {
			return strings.HasPrefix(strings.ToLower(args.Input), selector) || strings.HasPrefix(strings.ToLower(args.Data), selector)
		}
		if matches(h.leafSelector) && len(call.Params) > 1 {
			var block rpc.BlockNumber
			if json.Unmarshal(call.Params[1], &block) == nil {
				h.t.Logf("getDataSetLeafCount block=%d", block)
			}
		}
		if h.held.Load() && matches(h.nonceSelector) {
			h.blocked.Add(1)
			reply := fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"error":{"code":-32000,"message":"held by test"}}`, call.ID)
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(reply)),
				Request:    req,
			}, nil
		}
	}
	return h.base.RoundTrip(req)
}

func (h *commitRPC) release() { h.held.Store(false) }

func prepareCommitStatusFunding(t *testing.T, ctx context.Context, client *synapse.Client, target storage.StorageContext, size int) {
	t.Helper()
	prep, err := client.Storage().Prepare(ctx, &storage.PrepareOptions{
		Contexts: []storage.StorageContext{target}, PieceSizes: []uint64{uint64(size)},
		ExtraRunwayEpochs: integrationtest.FundingExtraRunwayEpochs,
		BufferEpochs:      new(int64(integrationtest.FundingBufferEpochs)),
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if prep.Transaction != nil {
		res, err := prep.Transaction.Execute(ctx, payments.WithWait(txWaitTimeout))
		if err != nil || res == nil || res.Receipt == nil || res.Receipt.Status != 1 {
			t.Fatalf("Prepare.Execute: result=%+v err=%v", res, err)
		}
	}
}

func (tr *commitTimeoutTransport) snapshot() (string, int, int) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return tr.statusURL, tr.submissions, tr.pendingResponses
}

// commitStatusFixture is a create-and-add upload target behind a transport
// that alters the provider's status answers. Cleanup terminates the data set
// the run created, found through createdID, the submission, or its metadata.
type commitStatusFixture struct {
	client    *synapse.Client
	transport *commitTimeoutTransport
	target    *storage.ProviderContext
	payload   []byte
	pieceCID  cid.Cid
	createdID types.BigInt
}

func newCommitStatusFixture(
	t *testing.T,
	ctx context.Context,
	source string,
	transport *commitTimeoutTransport,
	clientOpts []synapse.ClientOption,
	batching ...storage.UploadBatcherOption,
) *commitStatusFixture {
	t.Helper()
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.Proxy = nil
	t.Cleanup(base.CloseIdleConnections)
	transport.base = base
	httpClient := &http.Client{Transport: transport, Timeout: 2 * time.Minute}
	opts := append([]synapse.ClientOption{
		synapse.WithHTTPClient(httpClient),
		synapse.WithUploadBatching(batching...),
	}, clientOpts...)
	f := &commitStatusFixture{
		client:    integrationtest.NewDefaultClient(t, ctx, opts...),
		transport: transport,
	}
	client := f.client
	if client.Chain().ChainID() != calibrationChainID {
		t.Fatal("commit status acceptance requires Calibration")
	}
	run := fmt.Sprintf("%s-%d", source, time.Now().UnixNano())
	metadata := map[string]string{"source": source, "run": run}
	t.Cleanup(func() {
		transport.restore()
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 8*time.Minute)
		defer cleanupCancel()
		flushCtx, flushCancel := context.WithTimeout(cleanupCtx, 30*time.Second)
		if err := client.Storage().Flush(flushCtx); err != nil {
			t.Logf("commit status cleanup Flush: %v", err)
		}
		flushCancel()
		statusURL, submissions, _ := transport.snapshot()
		if f.createdID.IsZero() && f.target != nil && statusURL != "" {
			provider, err := pdp.New(f.target.ServiceURL(), pdp.WithHTTPClient(httpClient))
			if err != nil {
				t.Errorf("commit status cleanup client: %v", err)
			} else {
				statusCtx, statusCancel := context.WithTimeout(cleanupCtx, 2*time.Minute)
				status, err := provider.WaitForDataSetCreated(statusCtx, statusURL, 4*time.Second)
				statusCancel()
				if err == nil && status != nil && status.DataSetID != nil {
					f.createdID = *status.DataSetID
				} else {
					t.Logf("commit status cleanup creation status: %v", err)
				}
			}
		}
		if f.createdID.IsZero() && submissions > 0 {
			discoveryCtx, discoveryCancel := context.WithTimeout(cleanupCtx, 2*time.Minute)
			defer discoveryCancel()
			for f.createdID.IsZero() && discoveryCtx.Err() == nil {
				dataSets, err := client.Storage().FindDataSets(discoveryCtx, &storage.FindDataSetsOptions{Payer: client.Address(), OnlyManaged: true})
				if err != nil {
					t.Logf("commit status cleanup discovery: %v", err)
				}
				for _, ds := range dataSets {
					if ds != nil && ds.Payer == client.Address() && ds.Metadata["run"] == run && ds.Metadata["source"] == source {
						f.createdID = ds.DataSetID
						break
					}
				}
				if f.createdID.IsZero() {
					select {
					case <-time.After(4 * time.Second):
					case <-discoveryCtx.Done():
					}
				}
			}
			if f.createdID.IsZero() {
				t.Error("commit status cleanup could not reconcile the submitted data set")
				return
			}
		}
		if f.createdID.IsZero() {
			return
		}
		info, err := retryIntegrationRead(cleanupCtx, func(ctx context.Context) (*warmstorage.DataSetInfo, error) {
			return client.WarmStorage().GetDataSet(ctx, f.createdID)
		})
		if err != nil || info == nil || info.Payer != client.Address() {
			t.Errorf("commit status cleanup ownership: dataSet=%s info=%+v err=%v", f.createdID, info, err)
			return
		}
		meta, err := retryIntegrationRead(cleanupCtx, func(ctx context.Context) (map[string]string, error) {
			return client.WarmStorage().GetAllDataSetMetadata(ctx, f.createdID)
		})
		if err != nil || meta["run"] != run || meta["source"] != source {
			t.Errorf("commit status cleanup metadata mismatch: dataSet=%s err=%v", f.createdID, err)
			return
		}
		if info.PDPEndEpoch != 0 {
			return
		}
		res, err := client.WarmStorage().TerminateDataSet(cleanupCtx, f.createdID, warmstorage.WithWait(txWaitTimeout))
		if err != nil || res == nil || res.Receipt == nil || res.Receipt.Status != 1 {
			t.Errorf("commit status cleanup termination: result=%+v err=%v", res, err)
		}
	})
	var err error
	f.target, err = client.Storage().SelectProviderContext(ctx, storage.SelectProviderContextOptions{DataSetMetadata: metadata})
	if err != nil {
		t.Fatalf("SelectProviderContext: %v", err)
	}
	endpoint, err := url.JoinPath(f.target.ServiceURL(), "pdp/data-sets/create-and-add")
	if err != nil {
		t.Fatal(err)
	}
	transport.mu.Lock()
	transport.endpoint = endpoint
	transport.mu.Unlock()
	f.payload = make([]byte, 128*1024)
	if _, err := crypto_rand.Read(f.payload); err != nil {
		t.Fatal(err)
	}
	pieceInfo, err := piece.CalculateFromBytes(f.payload)
	if err != nil {
		t.Fatal(err)
	}
	f.pieceCID = pieceInfo.CIDv2
	prepareCommitStatusFunding(t, ctx, client, f.target, len(f.payload))
	return f
}

func TestIntegration_UploadCommitTimeoutRecovery(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Minute)
	defer cancel()
	transport := &commitTimeoutTransport{hold: true}
	// Holding the provider status as pending and the on-chain record unreadable
	// keeps the upload from confirming within its 15-second limit.
	chainHold := newCommitRPC(t, ctx)
	chainHold.held.Store(true)
	f := newCommitStatusFixture(t, ctx, "integration-commit-timeout", transport,
		[]synapse.ClientOption{synapse.WithEthClient(chainHold.client)},
		storage.WithUploadIdleWait(0), storage.WithUploadCommitTimeout(15*time.Second))
	t.Cleanup(chainHold.release)
	client, target := f.client, f.target

	result, err := target.Upload(ctx, bytes.NewReader(f.payload), nil)
	timeout, ok := errors.AsType[*storage.UploadCommitTimeoutError](err)
	if !ok || result != nil || !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		t.Fatalf("Upload result=%+v err=%v callerErr=%v, want recoverable commit timeout", result, err, ctx.Err())
	}
	transport.restore()
	chainHold.release()
	if chainHold.blocked.Load() == 0 {
		t.Fatal("the commit wait never read the on-chain record")
	}
	submission := timeout.Submission
	statusURL, submissions, pendingResponses := transport.snapshot()
	parsedStatus, parseErr := url.Parse(submission.StatusURL)
	if submission.Kind != storage.CommitKindCreateAndAdd || submission.StatusURL != statusURL || parseErr != nil ||
		!common.IsHexHash(submission.TransactionID) || common.HexToHash(submission.TransactionID) != common.HexToHash(path.Base(parsedStatus.Path)) ||
		!submission.ProviderID.Equal(target.ProviderID()) || submission.Identity.Payer != client.Address() ||
		submission.Identity.ChainID != types.ChainID(calibrationChainID) || submission.Identity.RecordKeeper != client.ResolvedAddresses().FWSS ||
		submission.DataSet != nil ||
		submission.ClientDataSetID == nil || submission.ClientDataSetID.IsZero() ||
		len(submission.PieceCIDs) != 1 || !submission.PieceCIDs[0].Equals(f.pieceCID) {
		t.Fatalf("incomplete timeout submission: %+v", submission)
	}
	if submissions != 1 || pendingResponses == 0 {
		t.Fatalf("submissions=%d pending responses=%d, want one real submission with pending confirmation", submissions, pendingResponses)
	}
	recoveryCtx, recoveryCancel := context.WithTimeout(ctx, 6*time.Minute)
	defer recoveryCancel()
	recovered, err := target.WaitForCreateAndAdd(recoveryCtx, submission.StatusURL, *submission.ClientDataSetID)
	if err != nil || recovered == nil {
		t.Fatalf("WaitForCreateAndAdd: result=%+v err=%v", recovered, err)
	}
	f.createdID = recovered.DataSet.DataSetID()
	if recovered.TransactionID != submission.TransactionID || !recovered.DataSet.ProviderID().Equal(submission.ProviderID) ||
		!recovered.DataSet.ClientDataSetID().Equal(*submission.ClientDataSetID) || len(recovered.PieceIDs) != 1 {
		t.Fatalf("recovered result=%+v does not match original submission=%+v", recovered, submission)
	}
	if _, got, _ := transport.snapshot(); got != 1 {
		t.Fatalf("create-and-add submissions=%d after recovery, want one", got)
	}
	t.Logf("commit timeout recovered: provider=%s dataSet=%s tx=%s", submission.ProviderID, f.createdID, submission.TransactionID)
}

func TestIntegration_UploadCommitStatusOutage(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Minute)
	defer cancel()
	transport := &commitTimeoutTransport{failStatus: true}
	chain := newCommitRPC(t, ctx)
	f := newCommitStatusFixture(t, ctx, "integration-commit-status-outage", transport,
		[]synapse.ClientOption{synapse.WithEthClient(chain.client)}, storage.WithUploadIdleWait(0))

	result, err := f.target.Upload(ctx, bytes.NewReader(f.payload), nil)
	if err != nil || result == nil || len(result.Copies) != 1 {
		t.Fatalf("Upload result=%+v err=%v, want confirmation from the on-chain record", result, err)
	}
	created := result.Copies[0]
	f.createdID = created.DataSetID
	if !created.IsNewDataSet || !created.ProviderID.Equal(f.target.ProviderID()) || result.PieceCID != f.pieceCID {
		t.Fatalf("copy=%+v piece=%s, want a new data set holding %s", created, result.PieceCID, f.pieceCID)
	}
	f.requirePieceAtCostBlock(t, ctx, chain.client, created)
	_, submissions, _ := transport.snapshot()
	if failed := transport.failedStatusResponses(); submissions != 1 || failed == 0 {
		t.Fatalf("submissions=%d failed status responses=%d, want one create-and-add confirmed while status failed", submissions, failed)
	}
	t.Logf("create-and-add confirmed during status outage: dataSet=%s piece=%s failedStatus=%d", created.DataSetID, created.PieceID, transport.failedStatusResponses())

	// Add a piece to the same data set while its add-pieces status fails too.
	dataSet, err := f.client.Storage().NewDataSetContext(ctx, created.DataSetID, storage.NewDataSetContextOptions{})
	if err != nil {
		t.Fatalf("NewDataSetContext: %v", err)
	}
	endpoint, err := url.JoinPath(dataSet.ServiceURL(), "pdp/data-sets", created.DataSetID.String(), "pieces")
	if err != nil {
		t.Fatal(err)
	}
	transport.failNextSubmission(endpoint)
	payload := make([]byte, 128*1024)
	if _, err := crypto_rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	prepareCommitStatusFunding(t, ctx, f.client, dataSet, len(payload))
	result, err = dataSet.Upload(ctx, bytes.NewReader(payload), nil)
	if err != nil || result == nil || len(result.Copies) != 1 {
		t.Fatalf("add-pieces Upload result=%+v err=%v, want confirmation from the on-chain record", result, err)
	}
	added := result.Copies[0]
	if !added.DataSetID.Equal(created.DataSetID) || added.IsNewDataSet || added.PieceID.Cmp(created.PieceID) <= 0 {
		t.Fatalf("copy=%+v, want a later piece in data set %s", added, created.DataSetID)
	}
	requirePieceAt(t, ctx, f.client, added.DataSetID, added.PieceID, result.PieceCID)
	_, submissions, _ = transport.snapshot()
	if failed := transport.failedStatusResponses(); submissions != 1 || failed == 0 {
		t.Fatalf("submissions=%d failed status responses=%d, want one add-pieces confirmed while status failed", submissions, failed)
	}
	t.Logf("add-pieces confirmed during status outage: dataSet=%s piece=%s failedStatus=%d", added.DataSetID, added.PieceID, transport.failedStatusResponses())
}

func (f *commitStatusFixture) requirePieceAtCostBlock(t *testing.T, ctx context.Context, eth *ethclient.Client, created storage.CopyResult) {
	t.Helper()
	verifier, err := pdpverifier.NewPDPVerifierCaller(f.client.ResolvedAddresses().PDPVerifier, eth)
	if err != nil {
		t.Fatal(err)
	}
	want, err := costs.PieceSizesToLeafCount([]uint64{uint64(len(f.payload))})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	check := func(block uint64) error {
		opts := &bind.CallOpts{Context: ctx, BlockNumber: new(big.Int).SetUint64(block)}
		stored, err := verifier.GetPieceCid(opts, created.DataSetID.Big(), created.PieceID.Big())
		if err != nil {
			return err
		}
		if !bytes.Equal(stored.Data, f.pieceCID.Bytes()) {
			return fmt.Errorf("piece %s holds %x, want %s", created.PieceID, stored.Data, f.pieceCID)
		}
		leaves, err := verifier.GetDataSetLeafCount(opts, created.DataSetID.Big())
		if err != nil {
			return err
		}
		if leaves.Cmp(want) != 0 {
			return fmt.Errorf("got %s leaves, want %s", leaves, want)
		}
		return nil
	}
	for {
		block, err := eth.BlockNumber(ctx)
		if err == nil {
			err = check(block)
		}
		if err == nil {
			t.Logf("data set %s visible at block %d with %s leaves", created.DataSetID, block, want)
			return
		}
		if !pdpverifier.IsDataSetUnavailable(err) && !isIntegrationReadTransient(err) {
			t.Fatalf("data set %s at block %d: %v", created.DataSetID, block, err)
		}
		t.Logf("data set %s not yet visible at block %d: %v", created.DataSetID, block, err)
		select {
		case <-ctx.Done():
			t.Fatalf("waiting for data set %s at block %d: %v", created.DataSetID, block, ctx.Err())
		case <-time.After(3 * time.Second):
		}
	}
}

// readDataSetLeafCount reads the data set's leaf count from PDPVerifier.
func readDataSetLeafCount(t *testing.T, ctx context.Context, client *synapse.Client, dataSetID types.BigInt) *big.Int {
	t.Helper()
	eth, err := ethclient.DialContext(ctx, integrationtest.RPCURL())
	if err != nil {
		t.Fatal(err)
	}
	defer eth.Close()
	verifier, err := pdpverifier.NewPDPVerifierCaller(client.ResolvedAddresses().PDPVerifier, eth)
	if err != nil {
		t.Fatal(err)
	}
	leaves, err := retryIntegrationRead(ctx, func(ctx context.Context) (*big.Int, error) {
		return verifier.GetDataSetLeafCount(&bind.CallOpts{Context: ctx}, dataSetID.Big())
	})
	if err != nil {
		t.Fatalf("PDPVerifier leaf count for data set %s: %v", dataSetID, err)
	}
	return leaves
}

// requirePieceAt fails unless the data set stores pieceCID under pieceID on
// chain. It rereads for up to a minute in case the RPC lags the confirmed block.
func requirePieceAt(t *testing.T, ctx context.Context, client *synapse.Client, dataSetID, pieceID types.BigInt, pieceCID cid.Cid) {
	t.Helper()
	eth, err := ethclient.DialContext(ctx, integrationtest.RPCURL())
	if err != nil {
		t.Fatal(err)
	}
	defer eth.Close()
	verifier, err := pdpverifier.NewPDPVerifierCaller(client.ResolvedAddresses().PDPVerifier, eth)
	if err != nil {
		t.Fatal(err)
	}
	readCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	for {
		stored, readErr := verifier.GetPieceCid(&bind.CallOpts{Context: readCtx}, dataSetID.Big(), pieceID.Big())
		got, castErr := cid.Cast(stored.Data)
		if readErr == nil && castErr == nil && got.Equals(pieceCID) {
			return
		}
		select {
		case <-readCtx.Done():
			t.Fatalf("data set %s piece %s holds %s (read: %v, decode: %v), want %s", dataSetID, pieceID, got, readErr, castErr, pieceCID)
		case <-time.After(3 * time.Second):
		}
	}
}
