package storage

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/strahe/synapse-go/costs"
	"github.com/strahe/synapse-go/internal/idconv"
	"github.com/strahe/synapse-go/pdp"
	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

type uploadSelectionCatalog struct {
	fakeDataSetCatalog
	prepareCostReader
}

func (c *uploadSelectionCatalog) publish(info *warmstorage.DataSetInfo, metadata map[string]string) {
	c.fixture.clientDataSets = append(c.fixture.clientDataSets, info)
	c.fixture.dataSetMetadata[idconv.Key(info.DataSetID)] = metadata
}

func (c *uploadSelectionCatalog) GetDataSetAt(ctx context.Context, id types.BigInt, _ uint64) (*warmstorage.DataSetInfo, error) {
	info, _, err := c.GetDataSetWithMetadata(ctx, id)
	return info, err
}

func (*uploadSelectionCatalog) GetDataSetLeafCountAt(context.Context, types.BigInt, uint64) (*big.Int, error) {
	return big.NewInt(4), nil
}

func (c *uploadSelectionCatalog) newService(t *testing.T, providers ...*directUploadSP) *Service {
	t.Helper()
	registry := &fakePDPProviderSource{}
	byID := make(map[string]*directUploadSP)
	for _, sp := range providers {
		id := sp.target.ProviderID()
		registry.fixture.activeProviders = append(registry.fixture.activeProviders, testPDPProvider(id, sp.target.ServiceURL()))
		byID[idconv.Key(id)] = sp
	}
	resolver, err := NewServiceResolver(ServiceResolverOptions{
		Payer: testPayer(), SPRegistry: registry, WarmStorage: c, DataSetValidator: allowAllDataSetValidator{},
		NewContext: func(provider Provider, opts ContextFactoryOptions) (*ProviderContext, error) {
			sp := byID[idconv.Key(provider.ID)]
			return newTestContextForSelection(t, provider, opts, sp.client, WithFWSSDataSetReader(sp.reader),
				WithPayer(testPayer()), WithChainID(serviceTestIdentity().ChainID), WithRecordKeeper(testRecordKeeper()))
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	token := common.HexToAddress("0x5005")
	prices := sharedDataSetPrices{}
	calc, err := costs.New(costs.Options{
		WarmStorageAddress: testRecordKeeper(), USDFCTokenAddress: token,
		WarmStorage: prices, Payments: prices, Caller: c,
	})
	if err != nil {
		t.Fatal(err)
	}
	return mustNewService(t, Options{
		Resolver: resolver, CostCalculator: calc, DataSetCostReader: c, PaymentToken: token, PaymentsFunder: &mutatingFunder{},
	})
}

func TestSelectUploadContextsReusesExplicitProvidersAcrossServices(t *testing.T) {
	ctx := t.Context()
	primary, secondary := newDirectUploadSP(t, 58), newDirectUploadSP(t, 12)
	secondary.reader.info.ClientDataSetID = testID(42)
	catalog := &uploadSelectionCatalog{}
	catalog.fixture.dataSetMetadata = make(map[string]map[string]string)
	selectTargets := func(svc *Service, app string) []StorageContext {
		t.Helper()
		selection, err := svc.SelectUploadContexts(ctx, SelectUploadContextsOptions{
			ProviderIDs: []types.BigInt{testID(58), testID(12)}, DataSetMetadata: map[string]string{"app": app},
		})
		if err != nil || selection == nil || !selection.Complete || len(selection.Contexts) != 2 {
			t.Fatalf("select %q: %+v, %v", app, selection, err)
		}
		return selection.Contexts
	}

	catalog.publish(secondary.reader.info, map[string]string{"app": "archive"})
	first := catalog.newService(t, primary, secondary)
	targets := selectTargets(first, "archive")
	result, err := first.UploadToContexts(ctx, strings.NewReader(strings.Repeat("a", 127)), targets, nil)
	if err != nil || result == nil || !result.Complete || len(result.Copies) != 2 ||
		result.Copies[0].Role != CopyRolePrimary || !result.Copies[0].ProviderID.Equal(testID(58)) || !result.Copies[0].IsNewDataSet ||
		!result.Copies[1].DataSetID.Equal(secondary.reader.info.DataSetID) || result.Copies[1].IsNewDataSet {
		t.Fatalf("want create on SP 58 and append on SP 12, got %+v, %v", result, err)
	}

	catalog.publish(primary.reader.info, targets[0].DataSetMetadata())
	second := catalog.newService(t, primary, secondary)
	reused := selectTargets(second, "archive")
	for i, target := range reused {
		want := result.Copies[i]
		ref, ok := target.DataSetRef()
		if !ok || !ref.ProviderID().Equal(want.ProviderID) || !ref.DataSetID().Equal(want.DataSetID) {
			t.Fatalf("target %d: got %+v, want provider %s and data set %s", i, ref, want.ProviderID, want.DataSetID)
		}
	}
	quote, err := second.Prepare(ctx, &PrepareOptions{Contexts: reused, PieceSizes: []uint64{127}})
	if err != nil {
		t.Fatal(err)
	}
	if quote.Costs.RatePerEpoch.Cmp(big.NewInt(2*13)) != 0 ||
		quote.Costs.Fees.CreateDataSetFee.Sign() != 0 || quote.Costs.Lockup.LifecycleLockup.Sign() != 0 {
		t.Fatalf("want two appends, got %+v", quote.Costs)
	}
	for _, target := range selectTargets(second, "other") {
		if ref, ok := target.DataSetRef(); ok {
			t.Fatalf("changed metadata reused data set %s", ref.DataSetID())
		}
	}

	offline := errors.New("SP 12 offline")
	secondary.client.waitForPullFn = func(context.Context, pdp.PullRequest) (*pdp.PullResult, error) {
		return nil, offline
	}
	partial, err := second.UploadToContexts(ctx, strings.NewReader(strings.Repeat("b", 127)), reused, nil)
	if err != nil || partial == nil || partial.Complete || partial.RequestedCopies != 2 ||
		len(partial.Copies) != 1 || !partial.Copies[0].ProviderID.Equal(testID(58)) || partial.Copies[0].IsNewDataSet ||
		!partial.Copies[0].DataSetID.Equal(result.Copies[0].DataSetID) || len(partial.FailedAttempts) != 1 {
		t.Fatalf("want only SP 58 confirmed, got %+v, %v", partial, err)
	}
	failure := partial.FailedAttempts[0]
	if !failure.ProviderID.Equal(testID(12)) || !failure.Explicit || failure.Stage != CopyStagePull || !errors.Is(failure.Err, offline) {
		t.Fatalf("want explicit SP 12 pull failure, got %+v", failure)
	}
}
