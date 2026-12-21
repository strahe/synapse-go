//go:build integration

package integration_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/strahe/synapse-go/internal/integrationtest"
	"github.com/strahe/synapse-go/piece"
	"github.com/strahe/synapse-go/storage"
	"github.com/strahe/synapse-go/warmstorage"
)

func TestCalibrationOneByteUpload(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Minute)
	defer cancel()
	client := integrationtest.NewDefaultClient(t, ctx)
	if client.Chain().ChainID() != calibrationChainID {
		t.Fatal("one-byte upload requires Calibration")
	}
	const source = "integration-one-byte"
	run := fmt.Sprintf("%d", time.Now().UnixNano())
	target, err := client.Storage().SelectProviderContext(ctx, storage.SelectProviderContextOptions{
		DataSetMetadata: map[string]string{"source": source, "run": run},
	})
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte{0x42}
	prepareCommitStatusFunding(t, ctx, client, target, len(payload))
	result, uploadErr := target.Upload(ctx, bytes.NewReader(payload), nil)
	if _, failed := errors.AsType[*storage.StoreError](uploadErr); failed {
		t.Fatal(uploadErr)
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
		defer cancel()
		discovery, stop := context.WithTimeout(cleanupCtx, 2*time.Minute)
		defer stop()
		for {
			sets, err := client.Storage().FindDataSets(discovery, &storage.FindDataSetsOptions{OnlyManaged: true})
			for _, ds := range sets {
				if ds == nil || ds.Payer != client.Address() || !ds.ProviderID.Equal(target.ProviderID()) ||
					ds.Metadata["source"] != source || ds.Metadata["run"] != run {
					continue
				}
				term, err := client.WarmStorage().TerminateDataSet(cleanupCtx, ds.DataSetID, warmstorage.WithWait(txWaitTimeout))
				if err != nil || term == nil || term.Receipt == nil || term.Receipt.Status != 1 {
					t.Errorf("terminate data set %s: result=%+v err=%v", ds.DataSetID, term, err)
				}
				return
			}
			select {
			case <-discovery.Done():
				t.Errorf("could not locate one-byte data set for run %s: %v", run, err)
				return
			case <-time.After(5 * time.Second):
			}
		}
	})
	if uploadErr != nil || result == nil || !result.Complete || len(result.Copies) != 1 || !result.Copies[0].IsNewDataSet {
		t.Fatalf("one-byte upload: result=%+v err=%v", result, uploadErr)
	}
	info, err := piece.ParseV2(result.PieceCID)
	if err != nil || info.RawSize != 1 || result.Size != 1 {
		t.Fatalf("one-byte size: upload=%d piece=%d err=%v", result.Size, info.RawSize, err)
	}
	created := result.Copies[0]
	requirePieceAt(t, ctx, client, created.DataSetID, created.PieceID, result.PieceCID)
	body, err := target.Download(ctx, result.PieceCID)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(body)
	_ = body.Close()
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("downloaded %x, want %x: %v", got, payload, err)
	}
}
