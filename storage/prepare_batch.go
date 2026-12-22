package storage

import (
	"context"
	"errors"
	"fmt"

	"github.com/strahe/synapse-go/types"
)

// A snapshot tracks the existing change channel without joining a batch.
// A nil channel means the key did not exist when pricing started.
type batchTargetSnapshot struct {
	key        string
	changed    <-chan struct{}
	ref        *DataSetRef
	refVisible bool
	lookupID   *types.BigInt
}

func (b *UploadBatcher) snapshotCostTargets(contexts []StorageContext) ([]batchTargetSnapshot, error) {
	targets := make([]batchTargetSnapshot, len(contexts))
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
		t.captureLocked(state)
	}
	return targets, nil
}

func (t *batchTargetSnapshot) captureLocked(state *uploadBatchNewTarget) {
	t.changed = state.changed
	t.ref = copyDataSetRefPtr(state.ref)
	t.refVisible = state.refVisible
	if state.needsLookup || (state.ref != nil && !state.refVisible) {
		t.lookupID = new(state.clientDataSetID.Copy())
	}
}

func (t batchTargetSnapshot) resolve(ctx context.Context, target uploadBatchUnboundTarget) (*DataSetRef, error) {
	ref, _, err := t.lookup(ctx, target)
	return ref, err
}

// A failed create can leave a consumed client ID. Only a writer allocates
// its replacement. A matching record can also carry a write rejection.
func (t batchTargetSnapshot) lookup(ctx context.Context, target uploadBatchUnboundTarget) (resolved *DataSetRef, consumed bool, err error) {
	if t.lookupID == nil {
		return t.ref, false, nil
	}
	ref, found, err := target.findDataSetByClientDataSetID(ctx, *t.lookupID)
	if !found && t.ref == nil && errors.Is(err, ErrDataSetCorrelationConflict) {
		return nil, true, nil
	}
	if err != nil {
		err = fmt.Errorf("recover shared data set: %w", err)
		if t.ref != nil && errors.Is(err, ErrDataSetCorrelationConflict) {
			err = t.ref.conflict(err)
		}
	}
	if !found {
		return nil, false, err
	}
	if !ref.valid() || !ref.ProviderID().Equal(target.ProviderID()) || !ref.ClientDataSetID().Equal(*t.lookupID) ||
		(t.refVisible && t.ref != nil && !ref.Equal(*t.ref)) {
		return nil, false, ref.conflict(ErrDataSetCorrelationConflict)
	}
	return &ref, false, err
}

func (b *UploadBatcher) checkCostTargets(targets []batchTargetSnapshot) error {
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
