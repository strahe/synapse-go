package storage

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/strahe/synapse-go/pdp"
)

func TestUploadRejectsConflictingDataSetRecord(t *testing.T) {
	ref := testDataSetRef(testID(42), testID(7))
	client := &fakePDPProviderClient{
		uploadStreamingFn: func(context.Context, io.Reader, pdp.UploadPieceStreamingOptions) (*pdp.UploadStreamingResult, error) {
			t.Fatal("started upload after reading a conflicting data set record")
			return nil, nil
		},
	}
	current := activePrepareDataSetInfo(ref.DataSetID())
	current.ClientDataSetID = ref.ClientDataSetID()
	reader := &fakeFWSSDataSetReader{
		info:       current,
		snapshotFn: defaultTermsReader{ref: ref}.GetDataSetWithMetadata,
	}
	provider := mustWritableProviderContext(t, client, WithFWSSDataSetReader(reader))
	bound, err := provider.ForDataSet(ref)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	opened, err := bound.resolveReadMode(ctx)
	if err != nil {
		t.Fatal(err)
	}
	input := new(readCountingReader)
	current.Payer = testProvider().Payee
	if _, err := opened.Upload(ctx, input, nil); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("changed payer on opened target: %v", err)
	}

	current.Payer = testPayer()
	current.ProviderID = testID(2)
	service := newTestService()
	if _, err := service.UploadToContexts(ctx, input, []StorageContext{bound}, nil); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("changed provider after snapshot: %v", err)
	}

	current.ProviderID = ref.ProviderID()
	other := *current
	other.ClientDataSetID = testID(8)
	service.dsReader = &fakeFWSSDataSetReader{info: &other}
	if _, err := service.UploadToContexts(ctx, input, []StorageContext{opened}, nil); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("conflicting service reader: %v", err)
	}
	if input.reads != 0 {
		t.Fatalf("read input %d times", input.reads)
	}
}

func TestSharedUploadRejectsConflictingTermination(t *testing.T) {
	_, b, _, _, ref := prepareSharedFixture(t)
	record := activePrepareDataSetInfo(ref.DataSetID())
	record.ClientDataSetID = testID(8)
	record.PDPEndEpoch = 123
	reader := &fakeFWSSDataSetReader{info: record}
	target := mustWritableProviderContext(t, &fakePDPProviderClient{}, WithFWSSDataSetReader(reader))
	key, _, err := uploadBatchTargetKey(target)
	if err != nil {
		t.Fatal(err)
	}
	b.newTargets[key] = &uploadBatchNewTarget{ref: &ref, refVisible: true, changed: make(chan struct{})}
	if err := b.checkSharedUpload(t.Context(), target); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("termination on another target: %v", err)
	}
	record.ClientDataSetID = ref.ClientDataSetID()
	if err := b.checkSharedUpload(t.Context(), target); err != nil {
		t.Fatalf("matching termination should allow replacement: %v", err)
	}
}
