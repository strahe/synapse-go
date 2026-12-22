//go:build integration

package interop_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"

	synapse "github.com/strahe/synapse-go"
	"github.com/strahe/synapse-go/chain"
	"github.com/strahe/synapse-go/internal/integrationtest"
	"github.com/strahe/synapse-go/internal/safehttp"
	"github.com/strahe/synapse-go/payments"
	"github.com/strahe/synapse-go/signer"
	"github.com/strahe/synapse-go/storage"
	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

func TestIntegrationRestrictedCopies(t *testing.T) {
	if os.Getenv("INTEGRATION_RESTRICTED") != "1" {
		t.Skip("set INTEGRATION_RESTRICTED=1 to send Calibration transactions")
	}
	if err := integrationtest.LoadDotEnv("../.env"); err != nil {
		t.Fatal(err)
	}
	privateKey := os.Getenv(integrationtest.EnvPrivateKey)
	raw, err := hex.DecodeString(strings.TrimPrefix(strings.TrimSpace(privateKey), "0x"))
	if err != nil || len(raw) != 32 {
		clear(raw)
		t.Fatal("a Calibration integration wallet is required")
	}
	wallet, err := signer.NewSecp256k1SignerFromBytes(raw)
	clear(raw)
	if err != nil {
		t.Fatal("invalid Calibration integration wallet")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Minute)
	defer cancel()
	client := integrationtest.NewClient(t, ctx, privateKey, synapse.WithChain(chain.Calibration), synapse.WithAllowPrivateNetworks(false))
	if client.Chain() != chain.Calibration || client.Address() != wallet.EVMAddress() {
		t.Fatal("unexpected network or payer")
	}
	f := newFixture(t, wallet, time.Time{})
	metadata := f.metadata()
	run := "restricted-" + time.Now().UTC().Format("20060102T150405.000000000")
	metadata["run"] = run
	service := client.Storage()
	selected, err := service.SelectUploadContexts(ctx, storage.SelectUploadContextsOptions{
		Copies: 2, DataSetMetadata: metadata, ReadMode: storage.ReadRestricted,
	})
	if err != nil {
		t.Fatalf("select two restricted providers: %v", err)
	}
	if selected == nil || !selected.Complete || len(selected.Contexts) != 2 {
		t.Fatal("expected two restricted providers")
	}
	targets := selected.Contexts
	downloads, authorize := f.authorizer(t, targets)

	prepared, err := service.Prepare(ctx, &storage.PrepareOptions{
		Contexts: targets, PieceSizes: []uint64{uint64(len(f.piece))},
		ExtraRunwayEpochs: integrationtest.FundingExtraRunwayEpochs,
	})
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if prepared.Transaction != nil {
		tx, err := prepared.Transaction.Execute(ctx, payments.WithWait(3*time.Minute))
		if err != nil || tx == nil || tx.Receipt == nil || tx.Receipt.Status != 1 {
			t.Fatalf("fund restricted upload: %v", err)
		}
	}

	byProvider := make(map[string]types.BigInt, len(targets))
	for _, target := range targets {
		byProvider[target.ProviderID().String()] = types.BigInt{}
	}
	t.Cleanup(func() { cleanupRestricted(t, client, run, byProvider) })
	upload, err := service.UploadToContexts(ctx, bytes.NewReader(f.piece), targets, &storage.UploadToContextsOptions{
		PullAuthorization: authorize,
	})
	var failures []storage.FailedAttempt
	if upload != nil {
		failures = upload.FailedAttempts
		for _, cp := range upload.Copies {
			key := cp.ProviderID.String()
			if _, selected := byProvider[key]; selected && cp.IsNewDataSet {
				byProvider[key] = cp.DataSetID
			}
		}
	} else if failed, ok := errors.AsType[*storage.CommitError](err); ok {
		failures = failed.FailedAttempts
	} else {
		clear(byProvider)
	}
	for _, failure := range failures {
		if failure.Stage != storage.CopyStageCommit {
			delete(byProvider, failure.ProviderID.String())
		}
	}
	if err != nil {
		t.Fatalf("restricted upload: %v", err)
	}
	if upload == nil || !upload.Complete || len(upload.Copies) != 2 || !upload.PieceCID.Equals(f.cid) ||
		upload.Copies[0].DataSetID.Equal(upload.Copies[1].DataSetID) {
		t.Fatal("expected two new restricted copies of the encrypted CAR")
	}

	unauthenticated := safehttp.NewClient(time.Minute, false)
	defer unauthenticated.CloseIdleConnections()
	unauthenticated.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	for i, cp := range upload.Copies {
		if !cp.IsNewDataSet || cp.DataSetID.IsZero() || !cp.ProviderID.Equal(targets[i].ProviderID()) || cp.RetrievalURL != downloads[i] {
			t.Fatalf("unexpected result for copy %d", i)
		}
		publicURL, err := url.JoinPath(targets[i].ServiceURL(), "public", f.cid.String())
		if err != nil {
			t.Fatal(err)
		}
		for endpoint, want := range map[string]int{downloads[i]: http.StatusUnauthorized, publicURL: http.StatusNotFound} {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := unauthenticated.Do(req)
			if err != nil {
				t.Fatalf("unauthenticated request for copy %d: %v", i, err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != want {
				t.Fatalf("unauthenticated request for copy %d returned %d, want %d", i, resp.StatusCode, want)
			}
		}
		body, err := service.DownloadWithAuthorization(ctx, f.cid, &storage.DownloadOptions{
			DataSetID: &cp.DataSetID, AuthorizationRequired: true,
		}, authorize)
		if err != nil {
			t.Fatalf("authorized download for copy %d: %v", i, err)
		}
		f.check(t, readAll(t, body))
	}
}

func cleanupRestricted(t *testing.T, client *synapse.Client, run string, byProvider map[string]types.BigInt) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	discovery, stop := context.WithTimeout(ctx, 3*time.Minute)
	err := reconcileRestricted(discovery, client.Storage(), client.Address(), run, byProvider)
	stop()
	if err != nil {
		t.Errorf("check run %s for unconfirmed data sets: %v", run, err)
	}
	for provider, id := range byProvider {
		if id.IsZero() {
			continue
		}
		ds, metadata, err := client.WarmStorage().GetDataSetWithMetadata(ctx, id)
		if err != nil || ds == nil || ds.Payer != client.Address() || ds.ProviderID.String() != provider || metadata["run"] != run {
			t.Errorf("cannot verify data set %s for provider %s in run %s: %v", id, provider, run, err)
			continue
		}
		tx, err := client.WarmStorage().TerminateDataSet(ctx, id, warmstorage.WithWait(3*time.Minute))
		if err != nil || tx == nil || tx.Receipt == nil || tx.Receipt.Status != 1 {
			t.Errorf("terminate test data set %s for run %s: %v", id, run, err)
		}
	}
}

func reconcileRestricted(ctx context.Context, service *storage.Service, payer common.Address, run string, byProvider map[string]types.BigInt) error {
	missing := 0
	for _, id := range byProvider {
		if id.IsZero() {
			missing++
		}
	}
	if missing == 0 {
		return nil
	}
	drain, stop := context.WithTimeout(ctx, time.Minute)
	flushErr := service.Flush(drain)
	stop()
	for {
		sets, err := service.FindDataSets(ctx, &storage.FindDataSetsOptions{Payer: payer, OnlyManaged: true})
		for _, ds := range sets {
			if ds == nil || ds.DataSetID.IsZero() || ds.Payer != payer || ds.Metadata["run"] != run {
				continue
			}
			key := ds.ProviderID.String()
			if id, selected := byProvider[key]; selected && id.IsZero() {
				byProvider[key] = ds.DataSetID
				missing--
			}
		}
		if missing == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return errors.Join(ctx.Err(), flushErr, err)
		case <-time.After(5 * time.Second):
		}
	}
}
