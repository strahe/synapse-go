package storage

import (
	"context"
	"errors"
	"fmt"

	"github.com/strahe/synapse-go/types"
)

// A snapshot tracks the existing change channel without joining a batch.
// A nil channel means the key did not exist when pricing started.
type uploadTargetSnapshot struct {
	key        string
	changed    <-chan struct{}
	ref        *DataSetRef
	refVisible bool
	lookupID   *types.BigInt
}

func (b *uploadTargets) snapshotCostTargets(contexts []StorageContext) ([]uploadTargetSnapshot, error) {
	targets := make([]uploadTargetSnapshot, len(contexts))
	for i, target := range contexts {
		if _, bound := target.DataSetRef(); bound {
			continue
		}
		if _, ok := target.(unboundUploadTarget); !ok {
			return nil, fmt.Errorf("%w: invalid unbound upload target", ErrInvalidArgument)
		}
		key, _, err := uploadTargetKey(target)
		if err != nil {
			return nil, err
		}
		targets[i].key = key
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed() {
		return nil, ErrClosed
	}
	for i := range targets {
		t := &targets[i]
		state := b.byKey[t.key]
		if state == nil {
			continue
		}
		if state.phase != sharedUploadTargetIdle {
			return nil, ErrUploadTargetPending
		}
		t.captureLocked(state)
	}
	return targets, nil
}

func (t *uploadTargetSnapshot) captureLocked(state *sharedUploadTarget) {
	t.changed = state.changed
	t.ref = copyDataSetRefPtr(state.ref)
	t.refVisible = state.refVisible
	if state.requiresLookup() {
		t.lookupID = new(state.clientDataSetID.Copy())
	}
}

func (t uploadTargetSnapshot) resolve(ctx context.Context, target unboundUploadTarget) (*DataSetRef, error) {
	ref, _, err := t.lookup(ctx, target)
	return ref, err
}

// A failed create can leave a consumed client ID. Only a writer allocates
// its replacement. A matching record can also carry a write rejection.
func (t uploadTargetSnapshot) lookup(ctx context.Context, target unboundUploadTarget) (resolved *DataSetRef, consumed bool, err error) {
	if t.lookupID == nil {
		return t.ref, false, nil
	}
	ref, found, err := target.findDataSetByClientDataSetID(ctx, *t.lookupID)
	if !found && t.ref == nil {
		consumed = consumedClientDataSetID(err, target.ContextIdentity().Payer, *t.lookupID)
		if err == nil || consumed {
			err = target.confirmDataSetAbsence(ctx, *t.lookupID, consumed)
			if err == nil {
				return nil, consumed, nil
			}
		}
	}
	if err != nil {
		err = fmt.Errorf("recover shared data set: %w", err)
		if errors.Is(err, ErrDataSetCorrelationConflict) {
			err = &targetCheckError{providerID: target.ProviderID(), cause: err}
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

func (b *uploadTargets) checkCostTargets(targets []uploadTargetSnapshot) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed() {
		return ErrClosed
	}
	for _, target := range targets {
		if target.key == "" {
			continue
		}
		state := b.byKey[target.key]
		if state == nil {
			if target.changed != nil {
				return ErrUploadTargetPending
			}
			continue
		}
		if state.phase != sharedUploadTargetIdle || state.changed != target.changed {
			return ErrUploadTargetPending
		}
	}
	return nil
}
