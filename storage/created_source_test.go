package storage

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ipfs/go-cid"

	"github.com/strahe/synapse-go/pdp"
	"github.com/strahe/synapse-go/spregistry"
	"github.com/strahe/synapse-go/warmstorage"
)

func TestPullFromReopenedCreatedDataSet(t *testing.T) {
	ctx := t.Context()
	tx := common.HexToHash("0x1234")
	info := activePrepareDataSetInfo(testID(42))
	info.ClientDataSetID = testID(7)
	source := mustWritableProviderContext(t, &fakePDPProviderClient{
		createDataSetFn: func(context.Context, common.Address, []byte) (*pdp.CreateDataSetResult, error) {
			return &pdp.CreateDataSetResult{TxHash: tx, StatusURL: testProvider().ServiceURL + "/create/" + tx.Hex()}, nil
		},
		waitForCreatedFn: func(context.Context, string, time.Duration) (*pdp.CreateDataSetStatus, error) {
			return &pdp.CreateDataSetStatus{CreateMessageHash: tx, DataSetID: &info.DataSetID}, nil
		},
		uploadStreamingFn: streamBatchTestPiece,
		waitForPieceFn:    func(context.Context, cid.Cid, time.Duration) error { return nil },
	}, WithFWSSDataSetReader(&fakeFWSSDataSetReader{info: info}))
	created, err := source.CreateDataSet(ctx, &CreateDataSetOptions{ClientDataSetID: &info.ClientDataSetID})
	if err != nil {
		t.Fatal(err)
	}
	offline, err := source.ForDataSet(created.DataSet)
	if err != nil {
		t.Fatal(err)
	}
	pc := mustPieceInfo(t).CIDv2
	if offline.PieceURL(pc) != "" {
		t.Fatal("offline binding inferred a retrieval URL")
	}

	resolver := newTestServiceResolver(t, serviceResolverFixture{
		activeProviders: []spregistry.PDPProvider{testPDPProvider(info.ProviderID, source.ServiceURL())},
		dataSetsByID:    map[string]*warmstorage.DataSetInfo{testIDKey(42): info},
	})
	resolver.newContext = func(Provider, ContextFactoryOptions) (*ProviderContext, error) { return source, nil }
	svc := mustNewService(t, Options{ContextResolver: resolver})
	providerID := created.DataSet.ProviderID()
	opened, err := svc.NewDataSetContext(ctx, created.DataSet.DataSetID(), NewDataSetContextOptions{ProviderID: &providerID})
	if err != nil {
		t.Fatal(err)
	}
	if ref, ok := opened.DataSetRef(); !ok || !ref.Equal(created.DataSet) {
		t.Fatalf("reopened target %v differs from created target %v", ref, created.DataSet)
	}

	targetRef := testCommitDataSetRef(2, 99)
	targetProvider := buildProvider(testPDPProvider(targetRef.ProviderID(), "https://target.example.com"))
	targetClient := &fakePDPProviderClient{
		waitForPullFn: func(_ context.Context, req pdp.PullRequest) (*pdp.PullResult, error) {
			if len(req.Pieces) != 1 || !req.Pieces[0].PieceCID.Equals(pc) || req.Pieces[0].SourceURL != source.ServiceURL()+"/public/"+pc.String() {
				t.Errorf("unexpected pull input: %v", req.Pieces)
			}
			return completePullResult(req), nil
		},
	}
	target, err := newDataSetContext(targetProvider, targetClient, mustTestSigner(t), targetRef,
		WithPayer(testPayer()), WithRecordKeeper(testRecordKeeper()), WithChainID(serviceTestIdentity().ChainID),
		WithFWSSDataSetReader(defaultTermsReader{ref: targetRef}))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		parked bool
	}{{"already parked", true}, {"store first", false}} {
		t.Run(tc.name, func(t *testing.T) {
			if !tc.parked {
				stored, err := opened.Store(t.Context(), bytes.NewReader(bytes.Repeat([]byte("pi"), 128)), nil)
				if err != nil || !stored.PieceCID.Equals(pc) {
					t.Fatalf("Store = %+v, %v", stored, err)
				}
			}
			extra, err := target.PresignForCommit(t.Context(), []PieceInput{{PieceCID: pc}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := target.Pull(t.Context(), PullRequest{Pieces: []cid.Cid{pc}, From: opened.PieceURL, ExtraData: extra}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
