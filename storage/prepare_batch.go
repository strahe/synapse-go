package storage

import (
	"context"
	"errors"
	"fmt"

	"github.com/strahe/synapse-go/types"
)

// A snapshot tracks the existing change channel without joining a batch.
// A nil channel means the key did not exist when pricing started.
type batchCostTarget struct {
	key      string
	changed  <-chan struct{}
	ref      *DataSetRef
	lookupID *types.BigInt
}

func (b *UploadBatcher) snapshotCostTargets(contexts []StorageContext) ([]batchCostTarget, error) {
	targets := make([]batchCostTarget, len(contexts))
	for i, target := range contexts {
		if err := b.validateTarget(target); err != nil {
			return nil, err
		}
		if _, bound := target.DataSetRef(); bound {
			continue
		}
		key, _, err := uploadBatchTargetKey(target)
		if err != nil {
			return nil, err
		}
		targets[i].key = key
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, ErrClosed
	}
	for i := range targets {
		t := &targets[i]
		state := b.newTargets[t.key]
		if state == nil {
			continue
		}
		if state.phase != uploadBatchNewTargetIdle {
			return nil, ErrUploadTargetPending
		}
		t.changed = state.changed
		if state.ref != nil {
			t.ref = new(copyDataSetRef(*state.ref))
		}
		if state.needsLookup || (state.ref != nil && !state.refVisible) {
			t.lookupID = new(state.clientDataSetID.Copy())
		}
	}
	return targets, nil
}

func (t batchCostTarget) resolve(ctx context.Context, target uploadBatchUnboundTarget) (*DataSetRef, error) {
	if t.lookupID == nil {
		return t.ref, nil
	}
	ref, found, err := target.findDataSetByClientDataSetID(ctx, *t.lookupID)
	switch {
	case errors.Is(err, ErrDataSetCorrelationConflict) && t.ref == nil:
		// The next upload replaces a consumed ID after a failed create.
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("recover shared data set: %w", err)
	case !found && t.ref != nil:
		return nil, ErrUploadTargetPending
	case !found:
		// The next upload can create with the original client ID.
		return nil, nil
	case !ref.valid() || !ref.ProviderID().Equal(target.ProviderID()) || !ref.ClientDataSetID().Equal(*t.lookupID):
		return nil, ErrDataSetCorrelationConflict
	default:
		return &ref, nil
	}
}

func (b *UploadBatcher) checkCostTargets(targets []batchCostTarget) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return ErrClosed
	}
	for _, target := range targets {
		if target.key == "" {
			continue
		}
		state := b.newTargets[target.key]
		if state == nil {
			if target.changed != nil {
				return ErrUploadTargetPending
			}
			continue
		}
		if state.phase != uploadBatchNewTargetIdle || state.changed != target.changed {
			return ErrUploadTargetPending
		}
	}
	return nil
}
