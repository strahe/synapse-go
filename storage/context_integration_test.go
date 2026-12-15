//go:build integration

package storage_test

import (
	"bytes"
	"context"
	crypto_rand "crypto/rand"
	"errors"
	"math/big"
	"strconv"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ipfs/go-cid"

	"github.com/strahe/synapse-go/chain"
	"github.com/strahe/synapse-go/internal/contracts/filpay"
	"github.com/strahe/synapse-go/internal/integrationtest"
	"github.com/strahe/synapse-go/internal/txutil"
	"github.com/strahe/synapse-go/payments"
	"github.com/strahe/synapse-go/storage"
	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

const (
	contextIntegrationDataSize = 64 * 1024
	contextIntegrationTxWait   = 10 * time.Minute
)

// TestIntegration_ContextCreateDataSetStagedFlow directly exercises the
// immutable storage context surface. Store, create/add, pull, delete and provider
// termination also provide real delegated coverage of the corresponding PDP
// HTTP writes. Direct FWSS termination and both terminated-rail settlement
// routes are asserted from their receipts and on-chain state. Direct termination
// retains a long lockup period, so an empty provider-terminated fixture supplies
// the second mature rail needed to exercise both settlement entry points.
func TestIntegration_ContextCreateDataSetStagedFlow(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Minute)
	defer cancel()

	client := integrationtest.NewDefaultClient(t, ctx)
	sm := client.Storage()

	data := make([]byte, contextIntegrationDataSize)
	if _, err := crypto_rand.Read(data); err != nil {
		t.Fatalf("generate test data: %v", err)
	}

	withCDN := false
	metadata := map[string]string{
		"staged": strconv.FormatInt(time.Now().UnixNano(), 10),
	}
	start := time.Now()
	t.Log("start storage staged SelectUploadContexts")
	selection, err := sm.SelectUploadContexts(ctx, storage.SelectUploadContextsOptions{
		Copies:          2,
		DataSetMetadata: metadata,
		WithCDN:         &withCDN,
	})
	t.Logf("done storage staged SelectUploadContexts elapsed=%s", time.Since(start).Round(time.Second))
	if err != nil && !errors.Is(err, storage.ErrInsufficientUploadContexts) {
		t.Fatalf("SelectUploadContexts: %v", err)
	}
	if selection == nil {
		t.Fatal("SelectUploadContexts returned nil selection")
	}
	contexts := selection.Contexts
	if len(contexts) < 2 {
		t.Skipf("need at least two storage contexts, got %d", len(contexts))
	}
	primary, ok := contexts[0].(*storage.ProviderContext)
	if !ok {
		t.Fatalf("primary context type = %T, want *storage.ProviderContext", contexts[0])
	}
	secondary, ok := contexts[1].(*storage.ProviderContext)
	if !ok {
		t.Fatalf("secondary context type = %T, want *storage.ProviderContext", contexts[1])
	}

	var cleanupIDs []types.BigInt
	terminatedIDs := make(map[string]struct{})
	t.Cleanup(func() {
		for _, id := range cleanupIDs {
			if _, terminated := terminatedIDs[id.String()]; terminated {
				continue
			}
			cctx, cancel := context.WithTimeout(context.Background(), contextIntegrationTxWait)
			start := time.Now()
			t.Logf("start storage staged cleanup TerminateDataSet(%s)", id)
			_, err := client.WarmStorage().TerminateDataSet(cctx, id, warmstorage.WithWait(contextIntegrationTxWait))
			t.Logf("done storage staged cleanup TerminateDataSet(%s) elapsed=%s", id, time.Since(start).Round(time.Second))
			cancel()
			if err != nil {
				t.Logf("cleanup TerminateDataSet(%s): %v", id, err)
			}
		}
	})

	executePrepare := func(label string, prepare *storage.PrepareResult) {
		t.Helper()
		if prepare == nil {
			t.Fatalf("%s returned nil prepare result", label)
		}
		if prepare.Transaction == nil {
			return
		}
		start := time.Now()
		t.Logf("start %s", label)
		res, err := prepare.Transaction.Execute(ctx, payments.WithWait(contextIntegrationTxWait))
		t.Logf("done %s elapsed=%s", label, time.Since(start).Round(time.Second))
		if err != nil {
			if errors.Is(err, payments.ErrPermitUnsupported) {
				t.Skip("needs-usdfc-permit-support: storage.Prepare funding requires permit support")
			}
			t.Fatalf("%s: %v", label, err)
		}
		if res.Receipt == nil || res.Receipt.Status != 1 {
			t.Fatalf("%s receipt = %+v", label, res.Receipt)
		}
	}

	start = time.Now()
	t.Log("start storage staged Prepare")
	// Each Prepare below is followed by several epochs of confirmations before
	// its funded operation executes, while the wallet's existing rails keep
	// draining available funds; the default buffer is too tight for that.
	prepare, err := sm.Prepare(ctx, &storage.PrepareOptions{
		PieceSizes:        []uint64{uint64(len(data))},
		ExtraRunwayEpochs: integrationtest.FundingExtraRunwayEpochs,
		BufferEpochs:      new(int64(integrationtest.FundingBufferEpochs)),
		Contexts: []storage.StorageContext{
			primary,
			secondary,
		},
	})
	t.Logf("done storage staged Prepare elapsed=%s", time.Since(start).Round(time.Second))
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	executePrepare("Prepare.Execute", prepare)

	start = time.Now()
	t.Log("start storage staged primary Store")
	primaryStore, err := primary.Store(ctx, bytes.NewReader(data), nil)
	t.Logf("done storage staged primary Store elapsed=%s", time.Since(start).Round(time.Second))
	if err != nil {
		t.Fatalf("primary Store: %v", err)
	}
	if !primaryStore.PieceCID.Defined() {
		t.Fatal("primary Store returned undefined PieceCID")
	}
	if primaryStore.Size != int64(len(data)) {
		t.Fatalf("primary Store size = %d, want %d", primaryStore.Size, len(data))
	}
	primaryPiece := storage.PieceInput{PieceCID: primaryStore.PieceCID}
	primaryExtra, err := primary.PresignForCommit(ctx, []storage.PieceInput{primaryPiece})
	if err != nil {
		t.Fatalf("primary PresignForCommit: %v", err)
	}
	start = time.Now()
	t.Log("start storage staged primary CreateAndAdd")
	primaryCommit, err := primary.CreateAndAdd(ctx, storage.CreateAndAddRequest{
		Pieces:    []storage.PieceInput{primaryPiece},
		ExtraData: primaryExtra,
	})
	t.Logf("done storage staged primary CreateAndAdd elapsed=%s", time.Since(start).Round(time.Second))
	if err != nil {
		t.Fatalf("primary CreateAndAdd: %v", err)
	}
	if primaryCommit.DataSet.DataSetID().IsZero() || !primaryCommit.IsNewDataSet {
		t.Fatalf("primary CreateAndAdd = %+v, want a new non-zero data set", primaryCommit)
	}
	if len(primaryCommit.PieceIDs) != 1 {
		t.Fatalf("primary CreateAndAdd PieceIDs = %d, want 1", len(primaryCommit.PieceIDs))
	}
	primaryURL := primary.PieceURL(primaryStore.PieceCID)
	if primaryURL == "" {
		t.Fatal("primary PieceURL returned empty URL")
	}
	cleanupIDs = append(cleanupIDs, primaryCommit.DataSet.DataSetID())

	submitCtx, cancelSubmit := context.WithCancel(ctx)
	defer cancelSubmit()
	var submission storage.CreateDataSetSubmission
	start = time.Now()
	t.Log("start storage staged secondary CreateDataSet")
	_, err = secondary.CreateDataSet(submitCtx, &storage.CreateDataSetOptions{
		OnSubmitted: func(s storage.CreateDataSetSubmission) {
			submission = s
			cancelSubmit()
		},
	})
	t.Logf("done storage staged secondary CreateDataSet elapsed=%s", time.Since(start).Round(time.Second))
	if err == nil {
		t.Fatal("CreateDataSet returned nil error after submit context cancellation")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("CreateDataSet error = %v, want context.Canceled", err)
	}
	if submission.TransactionID == "" {
		t.Fatal("CreateDataSet submission missing TransactionID")
	}
	if submission.StatusURL == "" {
		t.Fatal("CreateDataSet submission missing StatusURL")
	}
	if submission.ClientDataSetID.IsZero() {
		t.Fatal("CreateDataSet submission missing ClientDataSetID")
	}

	start = time.Now()
	t.Log("start storage staged WaitForDataSetCreated")
	created, err := secondary.WaitForDataSetCreated(ctx, submission.StatusURL, submission.ClientDataSetID)
	t.Logf("done storage staged WaitForDataSetCreated elapsed=%s", time.Since(start).Round(time.Second))
	if err != nil {
		t.Fatalf("WaitForDataSetCreated: %v", err)
	}
	if created.DataSet.DataSetID().IsZero() {
		t.Fatal("WaitForDataSetCreated returned zero DataSetID")
	}
	if !created.DataSet.ClientDataSetID().Equal(submission.ClientDataSetID) {
		t.Fatalf("ClientDataSetID mismatch: got %v want %v", created.DataSet.ClientDataSetID(), submission.ClientDataSetID)
	}
	recovered, err := secondary.ForDataSet(created.DataSet)
	if err != nil {
		t.Fatalf("ForDataSet(recovery): %v", err)
	}
	if got := recovered.DataSetID(); !got.Equal(created.DataSet.DataSetID()) {
		t.Fatalf("recovered DataSetID = %v, want %s", got, created.DataSet.DataSetID())
	}
	cleanupIDs = append(cleanupIDs, created.DataSet.DataSetID())

	beforeCount, err := client.WarmStorage().GetActivePieceCount(ctx, created.DataSet.DataSetID())
	if err != nil {
		t.Fatalf("GetActivePieceCount(before): %v", err)
	}
	if beforeCount == nil || beforeCount.Sign() != 0 {
		t.Fatalf("active piece count before commit = %v, want 0", beforeCount)
	}
	beforeActive, err := client.WarmStorage().HasActivePieces(ctx, created.DataSet.DataSetID())
	if err != nil {
		t.Fatalf("HasActivePieces(before): %v", err)
	}
	if beforeActive {
		t.Fatal("HasActivePieces(before) = true, want false")
	}

	pieceInput := storage.PieceInput{PieceCID: primaryStore.PieceCID}
	extraData, err := recovered.PresignForCommit(ctx, []storage.PieceInput{pieceInput})
	if err != nil {
		t.Fatalf("PresignForCommit: %v", err)
	}
	checkSubmittedPull := func(label string, res *storage.PullResult) {
		t.Helper()
		if res == nil || res.Status == storage.PullStatusFailed || len(res.Pieces) != 1 ||
			!res.Pieces[0].PieceCID.Equals(primaryStore.PieceCID) || res.Pieces[0].Status == storage.PullStatusFailed {
			t.Fatalf("%s result = %+v, want one unfailed piece %s", label, res, primaryStore.PieceCID)
		}
	}
	pullRequest := storage.PullRequest{
		Pieces: []cid.Cid{primaryStore.PieceCID},
		From: func(cid.Cid) string {
			return primaryURL
		},
		ExtraData: extraData,
	}
	start = time.Now()
	t.Log("start storage staged SubmitPull")
	submittedPull, err := recovered.SubmitPull(ctx, pullRequest)
	t.Logf("done storage staged SubmitPull elapsed=%s", time.Since(start).Round(time.Second))
	if err != nil {
		t.Fatalf("SubmitPull: %v", err)
	}
	checkSubmittedPull("SubmitPull", submittedPull)

	// Pull repeats the submitted request, so it resumes the same provider pull.
	start = time.Now()
	t.Log("start storage staged Pull")
	pull, err := recovered.Pull(ctx, pullRequest)
	t.Logf("done storage staged Pull elapsed=%s", time.Since(start).Round(time.Second))
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if pull.Status != storage.PullStatusComplete {
		t.Fatalf("Pull status = %s, want %s", pull.Status, storage.PullStatusComplete)
	}
	if len(pull.Pieces) != 1 || pull.Pieces[0].Status != storage.PullStatusComplete {
		t.Fatalf("Pull pieces = %+v, want one complete piece", pull.Pieces)
	}

	start = time.Now()
	t.Log("start storage staged Prepare(commit)")
	commitPrepare, err := sm.Prepare(ctx, &storage.PrepareOptions{
		PieceSizes:        []uint64{uint64(len(data))},
		ExtraRunwayEpochs: integrationtest.FundingExtraRunwayEpochs,
		BufferEpochs:      new(int64(integrationtest.FundingBufferEpochs)),
		Contexts: []storage.StorageContext{
			recovered,
		},
	})
	t.Logf("done storage staged Prepare(commit) elapsed=%s", time.Since(start).Round(time.Second))
	if err != nil {
		t.Fatalf("Prepare(commit): %v", err)
	}
	executePrepare("Prepare(commit).Execute", commitPrepare)

	start = time.Now()
	t.Log("start storage staged Commit")
	commit, err := recovered.Commit(ctx, storage.CommitRequest{
		Pieces:    []storage.PieceInput{pieceInput},
		ExtraData: extraData,
	})
	t.Logf("done storage staged Commit elapsed=%s", time.Since(start).Round(time.Second))
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if !commit.DataSet.DataSetID().Equal(created.DataSet.DataSetID()) {
		t.Fatalf("Commit DataSetID = %s, want %s", commit.DataSet.DataSetID(), created.DataSet.DataSetID())
	}
	if commit.IsNewDataSet {
		t.Fatal("Commit unexpectedly used create-and-add path")
	}
	if len(commit.PieceIDs) != 1 {
		t.Fatalf("Commit PieceIDs = %d, want 1", len(commit.PieceIDs))
	}

	afterCount, err := client.WarmStorage().GetActivePieceCount(ctx, created.DataSet.DataSetID())
	if err != nil {
		t.Fatalf("GetActivePieceCount(after): %v", err)
	}
	wantAfter := new(big.Int).Add(beforeCount, big.NewInt(1))
	if afterCount == nil || afterCount.Cmp(wantAfter) != 0 {
		t.Fatalf("active piece count after commit = %v, want %v", afterCount, wantAfter)
	}
	afterActive, err := client.WarmStorage().HasActivePieces(ctx, created.DataSet.DataSetID())
	if err != nil {
		t.Fatalf("HasActivePieces(after): %v", err)
	}
	if !afterActive {
		t.Fatal("HasActivePieces(after) = false, want true")
	}

	// A pull through an unbound ProviderContext stages the piece without a data
	// set; the same create-and-add authorization then creates it in one commit.
	start = time.Now()
	t.Log("start storage staged Prepare(provider pull)")
	providerPullPrepare, err := sm.Prepare(ctx, &storage.PrepareOptions{
		PieceSizes:        []uint64{uint64(len(data))},
		ExtraRunwayEpochs: integrationtest.FundingExtraRunwayEpochs,
		BufferEpochs:      new(int64(integrationtest.FundingBufferEpochs)),
		Contexts: []storage.StorageContext{
			secondary,
		},
	})
	t.Logf("done storage staged Prepare(provider pull) elapsed=%s", time.Since(start).Round(time.Second))
	if err != nil {
		t.Fatalf("Prepare(provider pull): %v", err)
	}
	executePrepare("Prepare(provider pull).Execute", providerPullPrepare)

	providerExtra, err := secondary.PresignForCommit(ctx, []storage.PieceInput{pieceInput})
	if err != nil {
		t.Fatalf("secondary PresignForCommit: %v", err)
	}
	providerPullRequest := storage.PullRequest{
		Pieces: []cid.Cid{primaryStore.PieceCID},
		From: func(cid.Cid) string {
			return primaryURL
		},
		ExtraData: providerExtra,
	}
	start = time.Now()
	t.Log("start storage staged secondary SubmitPull")
	providerSubmittedPull, err := secondary.SubmitPull(ctx, providerPullRequest)
	t.Logf("done storage staged secondary SubmitPull elapsed=%s", time.Since(start).Round(time.Second))
	if err != nil {
		t.Fatalf("secondary SubmitPull: %v", err)
	}
	checkSubmittedPull("secondary SubmitPull", providerSubmittedPull)

	start = time.Now()
	t.Log("start storage staged secondary Pull")
	providerPull, err := secondary.Pull(ctx, providerPullRequest)
	t.Logf("done storage staged secondary Pull elapsed=%s", time.Since(start).Round(time.Second))
	if err != nil {
		t.Fatalf("secondary Pull: %v", err)
	}
	if providerPull.Status != storage.PullStatusComplete || len(providerPull.Pieces) != 1 ||
		providerPull.Pieces[0].Status != storage.PullStatusComplete {
		t.Fatalf("secondary Pull = %+v, want one complete piece", providerPull)
	}

	start = time.Now()
	t.Log("start storage staged secondary SubmitCreateAndAdd")
	providerSubmission, err := secondary.SubmitCreateAndAdd(ctx, storage.CreateAndAddRequest{
		Pieces:    []storage.PieceInput{pieceInput},
		ExtraData: providerExtra,
	})
	t.Logf("done storage staged secondary SubmitCreateAndAdd elapsed=%s", time.Since(start).Round(time.Second))
	if err != nil {
		t.Fatalf("secondary SubmitCreateAndAdd: %v", err)
	}
	if providerSubmission.ClientDataSetID == nil {
		t.Fatal("secondary SubmitCreateAndAdd submission missing ClientDataSetID")
	}
	start = time.Now()
	t.Log("start storage staged secondary WaitForCreateAndAdd")
	providerCommit, err := secondary.WaitForCreateAndAdd(ctx, providerSubmission.StatusURL, *providerSubmission.ClientDataSetID)
	t.Logf("done storage staged secondary WaitForCreateAndAdd elapsed=%s", time.Since(start).Round(time.Second))
	if err != nil {
		t.Fatalf("secondary WaitForCreateAndAdd: %v", err)
	}
	if providerCommit.DataSet.DataSetID().IsZero() || !providerCommit.IsNewDataSet {
		t.Fatalf("secondary WaitForCreateAndAdd = %+v, want a new non-zero data set", providerCommit)
	}
	cleanupIDs = append(cleanupIDs, providerCommit.DataSet.DataSetID())
	if providerCommit.DataSet.DataSetID().Equal(created.DataSet.DataSetID()) {
		t.Fatalf("secondary WaitForCreateAndAdd reused data set %s", created.DataSet.DataSetID())
	}
	if len(providerCommit.PieceIDs) != 1 {
		t.Fatalf("secondary WaitForCreateAndAdd PieceIDs = %d, want 1", len(providerCommit.PieceIDs))
	}

	t.Run("DeletePieceByID", func(t *testing.T) {
		start := time.Now()
		t.Log("start storage staged DeletePieceByID")
		deleted, err := recovered.DeletePieceByID(ctx, commit.PieceIDs[0])
		t.Logf("done storage staged DeletePieceByID elapsed=%s", time.Since(start).Round(time.Second))
		if err != nil {
			t.Fatalf("DeletePieceByID: %v", err)
		}
		if deleted == nil || deleted.Hash == (common.Hash{}) {
			t.Fatalf("DeletePieceByID result = %+v, want non-zero transaction hash", deleted)
		}
		t.Logf("DeletePieceByID tx=%s piece=%s", deleted.Hash, commit.PieceIDs[0])
		waitForCalibrationReceipt(t, ctx, deleted.Hash)

		deadline := time.Now().Add(3 * time.Minute)
		var lastRemovals []types.BigInt
		for {
			removals, err := recovered.GetScheduledRemovals(ctx)
			if err == nil {
				lastRemovals = removals
				for _, removalID := range removals {
					if removalID.Equal(commit.PieceIDs[0]) {
						t.Logf("scheduled removal observed for piece %s", removalID)
						return
					}
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("scheduled removal for piece %s was not indexed within 3m after confirmation (last error: %v removals=%v)", commit.PieceIDs[0], err, lastRemovals)
			}
			select {
			case <-ctx.Done():
				t.Fatalf("wait for scheduled removal: %v", ctx.Err())
			case <-time.After(2 * time.Second):
			}
		}
	})

	ws := client.WarmStorage()
	primaryInfo, err := ws.GetDataSet(ctx, primaryCommit.DataSet.DataSetID())
	if err != nil {
		t.Fatalf("GetDataSet(primary before terminate): %v", err)
	}
	secondaryInfo, err := ws.GetDataSet(ctx, created.DataSet.DataSetID())
	if err != nil {
		t.Fatalf("GetDataSet(secondary before terminate): %v", err)
	}
	if primaryInfo.PDPRailID.IsZero() || secondaryInfo.PDPRailID.IsZero() {
		t.Fatalf("termination rails must be non-zero: primary=%s secondary=%s", primaryInfo.PDPRailID, secondaryInfo.PDPRailID)
	}
	start = time.Now()
	t.Log("start storage staged primary WarmStorage.TerminateDataSet")
	directTermination, err := ws.TerminateDataSet(ctx, primaryCommit.DataSet.DataSetID(), warmstorage.WithWait(contextIntegrationTxWait))
	t.Logf("done storage staged primary WarmStorage.TerminateDataSet elapsed=%s", time.Since(start).Round(time.Second))
	if err != nil {
		t.Fatalf("primary WarmStorage.TerminateDataSet: %v", err)
	}
	if directTermination == nil || directTermination.Receipt == nil || directTermination.Receipt.Status != 1 {
		t.Fatalf("primary WarmStorage.TerminateDataSet receipt = %+v", directTermination)
	}
	directEvent, err := ws.PDPPaymentTerminatedEvent(directTermination.Receipt, primaryCommit.DataSet.DataSetID())
	if err != nil {
		t.Fatalf("PDPPaymentTerminatedEvent(primary): %v", err)
	}
	if !directEvent.DataSetID.Equal(primaryCommit.DataSet.DataSetID()) || !directEvent.PDPRailID.Equal(primaryInfo.PDPRailID) || directEvent.EndEpoch == 0 {
		t.Fatalf("primary termination event = %+v, want dataSet=%s rail=%s and non-zero end epoch", directEvent, primaryCommit.DataSet.DataSetID(), primaryInfo.PDPRailID)
	}
	terminatedIDs[primaryCommit.DataSet.DataSetID().String()] = struct{}{}

	start = time.Now()
	t.Log("start storage staged secondary DataSetContext.TerminateService")
	providerTermination, err := recovered.TerminateService(ctx, &storage.TerminateServiceOptions{
		ProviderWaitTimeout: 10 * time.Minute,
		PollInterval:        2 * time.Second,
	})
	t.Logf("done storage staged secondary DataSetContext.TerminateService elapsed=%s", time.Since(start).Round(time.Second))
	if err != nil {
		t.Fatalf("secondary DataSetContext.TerminateService: %v", err)
	}
	if providerTermination == nil || providerTermination.TxHash == nil || providerTermination.DataSetID.IsZero() || providerTermination.EndEpoch == 0 {
		t.Fatalf("secondary DataSetContext.TerminateService result = %+v", providerTermination)
	}
	if !providerTermination.DataSetID.Equal(created.DataSet.DataSetID()) {
		t.Fatalf("secondary termination DataSetID = %s, want %s", providerTermination.DataSetID, created.DataSet.DataSetID())
	}
	terminatedIDs[created.DataSet.DataSetID().String()] = struct{}{}

	settlementProviderID := secondary.ProviderID()
	settlementProvider, err := sm.NewProviderContext(ctx, settlementProviderID, storage.NewProviderContextOptions{
		DataSetMetadata: map[string]string{"staged-settlement": metadata["staged"]},
		WithCDN:         &withCDN,
	})
	if err != nil {
		t.Fatalf("NewProviderContext(settlement fixture): %v", err)
	}
	settlementPrepare, err := sm.Prepare(ctx, &storage.PrepareOptions{
		PieceSizes:        []uint64{chain.MinUploadSize},
		ExtraRunwayEpochs: integrationtest.FundingExtraRunwayEpochs,
		BufferEpochs:      new(int64(integrationtest.FundingBufferEpochs)),
		Contexts:          []storage.StorageContext{settlementProvider},
	})
	if err != nil {
		t.Fatalf("Prepare(settlement fixture): %v", err)
	}
	executePrepare("Prepare(settlement fixture).Execute", settlementPrepare)
	start = time.Now()
	t.Log("start storage staged settlement fixture CreateDataSet")
	settlementCreated, err := settlementProvider.CreateDataSet(ctx, nil)
	t.Logf("done storage staged settlement fixture CreateDataSet elapsed=%s", time.Since(start).Round(time.Second))
	if err != nil {
		t.Fatalf("settlement fixture CreateDataSet: %v", err)
	}
	if settlementCreated == nil || settlementCreated.DataSet.DataSetID().IsZero() {
		t.Fatalf("settlement fixture CreateDataSet result = %+v", settlementCreated)
	}
	cleanupIDs = append(cleanupIDs, settlementCreated.DataSet.DataSetID())
	settlementDataSet, err := settlementProvider.ForDataSet(settlementCreated.DataSet)
	if err != nil {
		t.Fatalf("ForDataSet(settlement fixture): %v", err)
	}

	settlementInfo, err := ws.GetDataSet(ctx, settlementCreated.DataSet.DataSetID())
	if err != nil {
		t.Fatalf("GetDataSet(settlement fixture): %v", err)
	}
	if settlementInfo.PDPRailID.IsZero() {
		t.Fatal("settlement fixture has zero PDP rail ID")
	}

	start = time.Now()
	t.Log("start storage staged settlement fixture DataSetContext.TerminateService")
	settlementTermination, err := settlementDataSet.TerminateService(ctx, &storage.TerminateServiceOptions{
		ProviderWaitTimeout: 10 * time.Minute,
		PollInterval:        2 * time.Second,
	})
	t.Logf("done storage staged settlement fixture DataSetContext.TerminateService elapsed=%s", time.Since(start).Round(time.Second))
	if err != nil {
		t.Fatalf("settlement fixture DataSetContext.TerminateService: %v", err)
	}
	if settlementTermination == nil || settlementTermination.TxHash == nil || settlementTermination.EndEpoch == 0 ||
		!settlementTermination.DataSetID.Equal(settlementCreated.DataSet.DataSetID()) {
		t.Fatalf("settlement fixture termination result = %+v", settlementTermination)
	}
	terminatedIDs[settlementCreated.DataSet.DataSetID().String()] = struct{}{}

	directRail, err := client.Payments().GetRail(ctx, primaryInfo.PDPRailID)
	if err != nil {
		t.Fatalf("GetRail(direct termination): %v", err)
	}
	if directRail.EndEpoch == nil {
		t.Fatalf("direct terminated rail has no end epoch: %+v", directRail)
	}
	if directRail.EndEpoch.Cmp(new(big.Int).SetUint64(uint64(directEvent.EndEpoch))) != 0 {
		t.Fatalf("direct rail end epoch = %s, termination event = %d", directRail.EndEpoch, directEvent.EndEpoch)
	}

	providerRail, err := client.Payments().GetRail(ctx, secondaryInfo.PDPRailID)
	if err != nil {
		t.Fatalf("GetRail(provider termination): %v", err)
	}
	if providerRail.EndEpoch == nil {
		t.Fatalf("provider terminated rail has no end epoch: %+v", providerRail)
	}
	if providerRail.EndEpoch.Cmp(new(big.Int).SetUint64(uint64(providerTermination.EndEpoch))) != 0 {
		t.Fatalf("provider rail end epoch = %s, termination result = %d", providerRail.EndEpoch, providerTermination.EndEpoch)
	}

	settlementRail, err := client.Payments().GetRail(ctx, settlementInfo.PDPRailID)
	if err != nil {
		t.Fatalf("GetRail(settlement fixture): %v", err)
	}
	if settlementRail.EndEpoch == nil || settlementRail.EndEpoch.Cmp(new(big.Int).SetUint64(uint64(settlementTermination.EndEpoch))) != 0 {
		t.Fatalf("settlement fixture rail end epoch = %v, termination result = %d", settlementRail.EndEpoch, settlementTermination.EndEpoch)
	}

	var summary *payments.AccountSummary
	maturityDeadline := time.Now().Add(3 * time.Minute)
	for {
		summary, err = client.Payments().AccountSummary(ctx, client.Address())
		if err != nil {
			t.Fatalf("AccountSummary(after termination): %v", err)
		}
		if summary == nil || summary.CurrentEpoch == nil {
			t.Fatalf("AccountSummary(after termination) returned no current epoch: %+v", summary)
		}
		if summary.CurrentEpoch.Cmp(providerRail.EndEpoch) > 0 && summary.CurrentEpoch.Cmp(settlementRail.EndEpoch) > 0 {
			break
		}
		if time.Now().After(maturityDeadline) {
			t.Fatalf(
				"provider-terminated rails did not mature within 3m: current=%s providerEnd=%s fixtureEnd=%s",
				summary.CurrentEpoch,
				providerRail.EndEpoch,
				settlementRail.EndEpoch,
			)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("wait for provider-terminated rail maturity: %v", ctx.Err())
		case <-time.After(2 * time.Second):
		}
	}
	if directRail.EndEpoch.Sign() <= 0 {
		t.Fatalf("direct terminated rail has invalid end epoch: %+v", directRail)
	}
	t.Logf("direct termination confirmed; settlement unlocks at epoch %s (current %s)", directRail.EndEpoch, summary.CurrentEpoch)

	assertMatureRail := func(label string, rail *payments.RailView) {
		t.Helper()
		if rail.From != client.Address() || rail.Token != client.ResolvedAddresses().USDFC ||
			rail.EndEpoch == nil || rail.SettledUpTo == nil || rail.PaymentRate == nil ||
			rail.PaymentRate.Sign() < 0 || rail.SettledUpTo.Cmp(rail.EndEpoch) >= 0 ||
			summary.CurrentEpoch.Cmp(rail.EndEpoch) <= 0 {
			t.Fatalf("%s is not a mature unsettled terminated rail: current=%s rail=%+v", label, summary.CurrentEpoch, rail)
		}
	}
	assertMatureRail("provider termination", providerRail)
	assertMatureRail("settlement fixture", settlementRail)

	pay := client.Payments()
	events, err := filpay.NewFilPayFilterer(pay.Address(), nil)
	if err != nil {
		t.Fatal(err)
	}
	checkSettlement := func(result *types.WriteResult, id types.BigInt, end *big.Int) *big.Int {
		t.Helper()
		if result == nil || result.Receipt == nil || result.Receipt.Status != 1 {
			t.Fatalf("settlement failed for rail %s: %+v", id, result)
		}
		for _, log := range result.Receipt.Logs {
			if log == nil || log.Address != pay.Address() {
				continue
			}
			event, err := events.ParseRailSettled(*log)
			if err != nil || event.RailId.Cmp(id.Big()) != 0 {
				continue
			}
			if event.SettledUpTo.Cmp(end) != 0 {
				t.Fatalf("rail %s settled through %s, want %s", id, event.SettledUpTo, end)
			}
			total := new(big.Int).Add(event.TotalNetPayeeAmount, event.OperatorCommission)
			total.Add(total, event.NetworkFee)
			if event.TotalSettledAmount.Cmp(total) != 0 {
				t.Fatalf("rail %s settled %s, payouts and fees total %s", id, event.TotalSettledAmount, total)
			}
			return event.TotalSettledAmount
		}
		t.Fatalf("no RailSettled event for rail %s in %s", id, result.Hash)
		return nil
	}

	emergency, err := pay.SettleTerminatedRail(ctx, secondaryInfo.PDPRailID, payments.WithWait(contextIntegrationTxWait))
	if err != nil {
		t.Fatalf("SettleTerminatedRail(%s): %v", secondaryInfo.PDPRailID, err)
	}
	checkSettlement(emergency, secondaryInfo.PDPRailID, providerRail.EndEpoch)

	regular, err := pay.Settle(ctx, settlementInfo.PDPRailID, settlementRail.EndEpoch, payments.WithWait(contextIntegrationTxWait))
	if err != nil {
		t.Fatalf("Settle(%s): %v", settlementInfo.PDPRailID, err)
	}
	if amount := checkSettlement(regular, settlementInfo.PDPRailID, settlementRail.EndEpoch); amount.Sign() != 0 {
		t.Fatalf("settled %s for empty data set, want zero", amount)
	}
}

func waitForCalibrationReceipt(t *testing.T, ctx context.Context, hash common.Hash) {
	t.Helper()
	eth, err := ethclient.DialContext(ctx, integrationtest.RPCURL())
	if err != nil {
		t.Fatalf("dial RPC: %v", err)
	}
	defer eth.Close()
	start := time.Now()
	receipt, err := txutil.WaitForReceipt(ctx, eth, hash, contextIntegrationTxWait)
	if err != nil {
		t.Fatalf("wait for %s: %v", hash, err)
	}
	if receipt == nil || receipt.Status != 1 {
		t.Fatalf("tx %s receipt = %+v after %s", hash, receipt, time.Since(start).Round(time.Second))
	}
	t.Logf("tx %s confirmed in %s", hash, time.Since(start).Round(time.Second))
}
