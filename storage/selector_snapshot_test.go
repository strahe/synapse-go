package storage

import (
	"context"
	"errors"
	"io"
	"testing"
	"testing/synctest"
	"time"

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
		return newProviderContext(p, client, nil, WithReadMode(opts.ReadMode))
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
