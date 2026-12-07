//go:build integration

package spregistry_test

import (
	"context"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/strahe/synapse-go/chain"
	"github.com/strahe/synapse-go/internal/integrationtest"
	"github.com/strahe/synapse-go/spregistry"
	"github.com/strahe/synapse-go/types"
)

// TestIntegration_Endorsements performs a read-only ProviderIdSet call on
// Calibration. It requires no private key or funded account.
func TestIntegration_Endorsements(t *testing.T) {
	integrationtest.EnsureEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	client, err := ethclient.DialContext(ctx, integrationtest.RPCURL())
	if err != nil {
		t.Fatalf("dial RPC: %v", err)
	}
	defer client.Close()

	addresses := chain.Calibration.Addresses()
	service, err := spregistry.New(spregistry.Options{
		Client:              client,
		Address:             addresses.SPRegistry,
		EndorsementsAddress: addresses.Endorsements,
	})
	if err != nil {
		t.Fatalf("spregistry.New: %v", err)
	}
	ids, err := service.GetEndorsedProviderIDs(ctx)
	if err != nil {
		t.Fatalf("GetEndorsedProviderIDs: %v", err)
	}
	if len(ids) == 0 {
		t.Fatal("GetEndorsedProviderIDs returned an empty set")
	}
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if id.IsZero() {
			t.Fatal("GetEndorsedProviderIDs returned zero")
		}
		key := id.String()
		if _, duplicate := seen[key]; duplicate {
			t.Fatalf("GetEndorsedProviderIDs returned duplicate %s", key)
		}
		seen[key] = struct{}{}
	}
}

// TestIntegration_SPRegistry directly exercises every read-only method on
// spregistry.Service against calibration. The write methods are external-
// condition coverage: they require a disposable provider-owner or payee wallet,
// which this shared-account suite intentionally does not accept.
func TestIntegration_SPRegistry(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	client := integrationtest.NewDefaultClient(t, ctx)
	reg := client.SPRegistry()

	// Address — trivially covered.
	if (reg.Address() == common.Address{}) {
		t.Fatal("spregistry.Address returned zero")
	}

	total, err := reg.GetProviderCount(ctx)
	if err != nil {
		t.Fatalf("GetProviderCount: %v", err)
	}
	if total == nil || total.Sign() <= 0 {
		t.Fatalf("GetProviderCount should be > 0, got %v", total)
	}
	active, err := reg.GetActiveProviderCount(ctx)
	if err != nil {
		t.Fatalf("GetActiveProviderCount: %v", err)
	}
	if active == nil || active.Sign() < 0 {
		t.Fatalf("GetActiveProviderCount should be >= 0, got %v", active)
	}
	if active.Cmp(total) > 0 {
		t.Errorf("active count %s > total %s", active, total)
	}
	t.Logf("providers: total=%s active=%s", total, active)

	// Paginated listing: first page of up to 10 active PDP providers.
	page, err := reg.GetPDPProviders(ctx, true, types.ListOptions{Offset: 0, Limit: 10})
	if err != nil {
		t.Fatalf("GetPDPProviders: %v", err)
	}
	if len(page.Providers) == 0 {
		t.Skip("no active PDP providers on calibration; cannot exercise per-provider reads")
	}
	first := page.Providers[0]
	if first.Info.ID.IsZero() {
		t.Fatalf("GetPDPProviders returned provider with zero ID")
	}

	// SelectActivePDPProviders (unbounded traversal).
	selected, err := reg.SelectActivePDPProviders(ctx, spregistry.ProviderFilter{})
	if err != nil {
		t.Fatalf("SelectActivePDPProviders: %v", err)
	}
	if len(selected) == 0 {
		t.Fatal("SelectActivePDPProviders returned empty despite GetPDPProviders seeing one")
	}
	// Sorted ascending by ID (documented invariant).
	for i := 1; i < len(selected); i++ {
		if selected[i-1].Info.ID.Cmp(selected[i].Info.ID) >= 0 {
			t.Errorf("SelectActivePDPProviders not sorted ascending: %s >= %s",
				selected[i-1].Info.ID, selected[i].Info.ID)
			break
		}
	}
	t.Logf("active PDP providers: page=%d select=%d", len(page.Providers), len(selected))

	// Per-provider reads on `first`.
	pdp, err := reg.GetPDPProvider(ctx, first.Info.ID)
	if err != nil {
		t.Fatalf("GetPDPProvider(%s): %v", first.Info.ID, err)
	}
	if pdp.Info.ServiceProvider != first.Info.ServiceProvider {
		t.Errorf("GetPDPProvider ServiceProvider mismatch")
	}

	info, err := reg.GetProvider(ctx, first.Info.ID)
	if err != nil {
		t.Fatalf("GetProvider(%s): %v", first.Info.ID, err)
	}
	if info.ServiceProvider != first.Info.ServiceProvider {
		t.Errorf("GetProvider ServiceProvider mismatch")
	}

	byAddr, err := reg.GetProviderByAddress(ctx, info.ServiceProvider)
	if err != nil {
		t.Fatalf("GetProviderByAddress(%s): %v", info.ServiceProvider, err)
	}
	if !byAddr.ID.Equal(info.ID) {
		t.Errorf("GetProviderByAddress ID mismatch: %s != %s", byAddr.ID, info.ID)
	}

	idByAddr, err := reg.GetProviderIDByAddress(ctx, info.ServiceProvider)
	if err != nil {
		t.Fatalf("GetProviderIDByAddress: %v", err)
	}
	if !idByAddr.Equal(info.ID) {
		t.Errorf("GetProviderIDByAddress mismatch: %s != %s", idByAddr, info.ID)
	}

	isActive, err := reg.IsProviderActive(ctx, info.ID)
	if err != nil {
		t.Fatalf("IsProviderActive: %v", err)
	}
	if !isActive {
		t.Errorf("IsProviderActive should be true for selected active provider %s", info.ID)
	}

	// Zero-address returns zero providerID (not an error for 0 input? yes — zero
	// address is rejected; use a random-but-unregistered address to assert the
	// contract-convention zero result path).
	unreg, err := reg.GetProviderIDByAddress(ctx, common.HexToAddress("0x1111111111111111111111111111111111111111"))
	if err != nil {
		t.Fatalf("GetProviderIDByAddress(unreg): %v", err)
	}
	if !unreg.IsZero() {
		t.Errorf("GetProviderIDByAddress(unreg) = %s, want 0", unreg)
	}

	// Batch lookup including one valid ID and one sentinel invalid. Base
	// the invalid ID on the live total so we don't assume calibration has
	// fewer than 2^30 registrations.
	bogusID := types.NewBigInt(total.Uint64() + 1_000_000)
	batch, err := reg.GetProvidersByIDs(ctx, []types.BigInt{info.ID, bogusID})
	if err != nil {
		t.Fatalf("GetProvidersByIDs: %v", err)
	}
	if len(batch) != 2 {
		t.Fatalf("GetProvidersByIDs len = %d, want 2", len(batch))
	}
	if batch[0] == nil || !batch[0].ID.Equal(info.ID) {
		t.Errorf("GetProvidersByIDs[0] ID mismatch: %+v", batch[0])
	}
	if batch[1] != nil {
		t.Errorf("GetProvidersByIDs[1] should be nil for invalid ID, got %+v", batch[1])
	}

	pdpByAddr, err := reg.GetPDPProviderByAddress(ctx, info.ServiceProvider)
	if err != nil {
		t.Fatalf("GetPDPProviderByAddress(%s): %v", info.ServiceProvider, err)
	}
	if !pdpByAddr.Info.ID.Equal(info.ID) {
		t.Errorf("GetPDPProviderByAddress ID mismatch: %s != %s", pdpByAddr.Info.ID, info.ID)
	}

	pdpBatch, err := reg.GetPDPProvidersByIDs(ctx, []types.BigInt{info.ID, bogusID})
	if err != nil {
		t.Fatalf("GetPDPProvidersByIDs: %v", err)
	}
	if len(pdpBatch) != 1 {
		t.Fatalf("GetPDPProvidersByIDs len = %d, want 1", len(pdpBatch))
	}
	if !pdpBatch[0].Info.ID.Equal(info.ID) {
		t.Errorf("GetPDPProvidersByIDs[0] ID mismatch: %+v", pdpBatch[0])
	}

	registered, err := reg.IsRegisteredProvider(ctx, info.ServiceProvider)
	if err != nil {
		t.Fatalf("IsRegisteredProvider(%s): %v", info.ServiceProvider, err)
	}
	if !registered {
		t.Errorf("IsRegisteredProvider(%s) = false, want true", info.ServiceProvider)
	}

	registered, err = reg.IsRegisteredProvider(ctx, common.HexToAddress("0x1111111111111111111111111111111111111111"))
	if err != nil {
		t.Fatalf("IsRegisteredProvider(unreg): %v", err)
	}
	if registered {
		t.Error("IsRegisteredProvider(unreg) = true, want false")
	}

	// IterateAllPDPProviders — stop after the first to bound duration.
	var iterCount int
	for p, err := range reg.IterateAllPDPProviders(ctx, true) {
		if err != nil {
			t.Fatalf("IterateAllPDPProviders: %v", err)
		}
		if p.Info.ID.IsZero() {
			t.Fatal("iterator yielded zero-ID provider")
		}
		iterCount++
		if iterCount >= 3 {
			break
		}
	}
	if iterCount == 0 {
		t.Fatal("IterateAllPDPProviders yielded zero providers")
	}

	// The write methods require provider-owner or payee authority and mutable
	// provider/product fixtures. Each subtest records that external condition;
	// their calldata, receipt and failure contracts are covered by unit tests.
	writeMethods := []string{
		"RegisterProvider", "UpdateProviderInfo", "RemoveProvider", "RemoveProviderByID",
		"AddPDPProduct", "UpdatePDPProduct", "RemoveProduct",
	}
	for _, m := range writeMethods {
		t.Run(m, func(t *testing.T) {
			t.Skip("needs-sp-owner")
		})
	}
}
