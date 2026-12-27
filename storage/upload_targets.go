package storage

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/strahe/synapse-go/types"
)

// uploadTargets tracks the data set for each unbound target of one identity.
// Only the caller that acquires the create slot may publish its result.
type uploadTargets struct {
	mu                           sync.Mutex
	byKey                        map[string]*sharedUploadTarget
	lifetime                     context.Context
	pollInterval, visibleTimeout time.Duration
}

func newUploadTargets(lifetime context.Context, interval, timeout time.Duration) *uploadTargets {
	return &uploadTargets{
		byKey:          make(map[string]*sharedUploadTarget),
		lifetime:       lifetime,
		pollInterval:   interval,
		visibleTimeout: timeout,
	}
}

func (b *uploadTargets) closed() bool { return b.lifetime.Err() != nil }

// Limit cancellation to resolution. The uploader owns direct submissions.
func (b *uploadTargets) lookupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if b.lifetime.Done() == nil {
		return ctx, func() {}
	}
	ctx, cancel := context.WithCancelCause(ctx)
	stop := context.AfterFunc(b.lifetime, func() { cancel(ErrClosed) })
	return ctx, func() { stop(); cancel(nil) }
}

func (b *uploadTargets) clientID(key string) (types.BigInt, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	state, err := b.newTargetLocked(key)
	if err != nil {
		return types.BigInt{}, err
	}
	return copyBigInt(state.clientDataSetID), nil
}

type sharedUploadTargetPhase int

const (
	sharedUploadTargetIdle sharedUploadTargetPhase = iota
	sharedUploadTargetLookingUp
	sharedUploadTargetCreating
	sharedUploadTargetSubmitted
)

// sharedUploadTarget is the data set shared by one new-target key. Its client
// data-set ID stays fixed across create retries, so at most one create succeeds.
type sharedUploadTarget struct {
	clientDataSetID types.BigInt
	ref             *DataSetRef
	refVisible      bool
	phase           sharedUploadTargetPhase
	needsLookup     bool
	changed         chan struct{}
}

func (t *sharedUploadTarget) notifyLocked() {
	close(t.changed)
	t.changed = make(chan struct{})
}

// unboundUploadTarget can join the data set shared by its new-target key.
type unboundUploadTarget interface {
	StorageContext
	forDataSet(DataSetRef) (StorageContext, error)
	findDataSetByClientDataSetID(context.Context, types.BigInt) (DataSetRef, bool, error)
}

func (c *ProviderContext) forDataSet(ref DataSetRef) (StorageContext, error) {
	dataSetCtx, err := c.ForDataSet(ref)
	if err != nil {
		return nil, err
	}
	return dataSetCtx, nil
}

func (c *ProviderContext) findDataSetByClientDataSetID(ctx context.Context, clientDataSetID types.BigInt) (DataSetRef, bool, error) {
	ref, info, err := c.lookupDataSetByClientDataSetID(ctx, clientDataSetID)
	if err != nil || info == nil {
		return DataSetRef{}, false, err
	}
	return ref, true, ref.checkWriteTerms(info.PDPEndEpoch, info.HasDefaultStorageTerms())
}

type uploadTargetPlan struct {
	state           *sharedUploadTarget
	target          StorageContext
	ref             *DataSetRef
	clientDataSetID types.BigInt
}

func uploadTargetKey(target StorageContext) (string, *DataSetRef, error) {
	providerID := target.ProviderID()
	if providerID.IsZero() {
		return "", nil, fmt.Errorf("%w: zero provider ID", ErrInvalidArgument)
	}
	if target.ServiceURL() == "" {
		return "", nil, fmt.Errorf("%w: empty service URL", ErrInvalidArgument)
	}
	if ref, ok := target.DataSetRef(); ok {
		if !ref.valid() || !ref.ProviderID().Equal(providerID) {
			return "", nil, fmt.Errorf("%w: invalid data-set target", ErrInvalidArgument)
		}
		key := strings.Join([]string{
			"existing",
			providerID.String(),
			ref.DataSetID().String(),
			ref.ClientDataSetID().String(),
			lengthPrefixed(target.ServiceURL()),
		}, "\x00")
		return key, &ref, nil
	}
	provider := target.GetProviderInfo()
	if provider.ID.IsZero() || !provider.ID.Equal(providerID) {
		return "", nil, fmt.Errorf("%w: provider info does not match provider ID", ErrInvalidArgument)
	}
	if provider.Payee == (common.Address{}) {
		return "", nil, fmt.Errorf("%w: zero provider payee", ErrInvalidArgument)
	}
	metadata := target.DataSetMetadata()
	keys := make([]string, 0, len(metadata))
	for key := range metadata {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := []string{"new", providerID.String(), lengthPrefixed(target.ServiceURL()), provider.Payee.Hex(), strconv.FormatBool(target.CDNEnabled())}
	for _, key := range keys {
		parts = append(parts, lengthPrefixed(key), lengthPrefixed(metadata[key]))
	}
	return strings.Join(parts, "\x00"), nil, nil
}

func lengthPrefixed(value string) string { return strconv.Itoa(len(value)) + ":" + value }

// A preflight match belongs to this upload. Keep the target unbound so
// verified termination can still retire it without mutating the caller.
type checkedUploadTarget struct {
	unboundUploadTarget
	ref DataSetRef
}

func (b *uploadTargets) checkSharedUpload(ctx context.Context, target StorageContext) (StorageContext, error) {
	key, _, err := uploadTargetKey(target)
	if err != nil {
		return nil, err
	}
	unbound, ok := target.(unboundUploadTarget)
	if !ok {
		return nil, fmt.Errorf("%w: unbound context cannot join a shared data set", ErrInvalidArgument)
	}
	ctx, release := b.lookupContext(ctx)
	defer release()
	for {
		if b.closed() {
			return nil, ErrClosed
		}
		var snapshot uploadTargetSnapshot
		b.mu.Lock()
		state := b.byKey[key]
		if state == nil || (state.ref == nil && !state.needsLookup) {
			b.mu.Unlock()
			return target, nil
		}
		snapshot.captureLocked(state)
		b.mu.Unlock()

		ref, err := snapshot.resolve(ctx, unbound)
		if err == nil && ref != nil {
			_, err = resolveSharedTarget(ctx, unbound, *ref)
		}
		if b.closed() {
			return nil, ErrClosed
		}
		if err != nil && (ref == nil || !b.forgetTerminatedSharedDataSet(state, *ref, err)) {
			return nil, err
		}
		select {
		case <-snapshot.changed:
			continue
		default:
		}
		if err != nil || (ref == nil && snapshot.ref != nil) {
			return nil, ErrUploadTargetPending
		}
		if ref != nil && !snapshot.refVisible {
			return &checkedUploadTarget{unboundUploadTarget: unbound, ref: *ref}, nil
		}
		return target, nil
	}
}

func (b *uploadTargets) newTargetLocked(key string) (*sharedUploadTarget, error) {
	if state := b.byKey[key]; state != nil {
		return state, nil
	}
	clientDataSetID, err := randomClientDataSetID()
	if err != nil {
		return nil, err
	}
	state := &sharedUploadTarget{clientDataSetID: clientDataSetID, changed: make(chan struct{})}
	b.byKey[key] = state
	return state, nil
}

// Resolve before entering a commit worker. Secondary copies also use this
// plan for the authorization sent with Pull.
func (b *uploadTargets) planUpload(ctx context.Context, target StorageContext, reserve bool) (uploadTargetPlan, error) {
	if b.closed() {
		return uploadTargetPlan{}, ErrClosed
	}
	if ref, ok := target.DataSetRef(); ok {
		return uploadTargetPlan{target: target, ref: &ref}, nil
	}
	key, _, err := uploadTargetKey(target)
	if err != nil {
		return uploadTargetPlan{}, err
	}
	unbound, ok := target.(unboundUploadTarget)
	if !ok {
		return uploadTargetPlan{}, fmt.Errorf("%w: invalid unbound upload target", ErrInvalidArgument)
	}
	ctx, release := b.lookupContext(ctx)
	defer release()
	plan, err := b.resolveSharedDataSet(ctx, key, unbound, reserve)
	if err != nil {
		return uploadTargetPlan{}, uploadBatchContextError(ctx, err)
	}
	if plan.ref == nil {
		plan.target = target
	}
	return plan, nil
}

func (plan *uploadTargetPlan) createID() *types.BigInt {
	if plan.state == nil || plan.ref != nil {
		return nil
	}
	return &plan.clientDataSetID
}

// A caller reserving creation owns the slot until it publishes the result
// or releases an interrupted pull. Batched pulls only borrow the client ID.
func (b *uploadTargets) resolveSharedDataSet(ctx context.Context, key string, unbound unboundUploadTarget, create bool) (uploadTargetPlan, error) {
	canLookup := unbound.canCheckCommitRecord()
	checked, _ := unbound.(*checkedUploadTarget)
	for {
		if err := ctx.Err(); err != nil {
			return uploadTargetPlan{}, uploadBatchContextError(ctx, err)
		}
		b.mu.Lock()
		if b.closed() {
			b.mu.Unlock()
			return uploadTargetPlan{}, ErrClosed
		}
		state, err := b.newTargetLocked(key)
		if err != nil {
			b.mu.Unlock()
			return uploadTargetPlan{}, err
		}
		idle := state.phase == sharedUploadTargetIdle
		var expected *DataSetRef
		if checked != nil && checked.ref.clientDataSetID.Equal(state.clientDataSetID) {
			expected = &checked.ref
			if state.refVisible && state.ref != nil && !state.ref.Equal(*expected) {
				b.mu.Unlock()
				return uploadTargetPlan{}, expected.conflict(ErrDataSetCorrelationConflict)
			}
		}
		switch {
		case idle && canLookup && state.requiresLookup():
			state.phase = sharedUploadTargetLookingUp
			var snapshot uploadTargetSnapshot
			snapshot.captureLocked(state)
			b.mu.Unlock()
			plan, err := b.lookupSharedDataSet(ctx, state, unbound, snapshot, expected, create)
			if err != nil || plan.state != nil {
				return plan, err
			}
		case idle && state.ref != nil:
			ref := copyDataSetRef(*state.ref)
			changed := state.changed
			b.mu.Unlock()
			target, err := resolveSharedTarget(ctx, unbound, ref)
			if b.forgetTerminatedSharedDataSet(state, ref, err) {
				continue
			}
			if err != nil {
				return uploadTargetPlan{}, err
			}
			select {
			case <-changed:
				continue
			default:
				return uploadTargetPlan{state: state, target: target, ref: &ref}, nil
			}
		case idle || (!create && state.phase == sharedUploadTargetCreating):
			if expected != nil {
				b.mu.Unlock()
				return uploadTargetPlan{}, ErrUploadTargetPending
			}
			plan := state.creationPlanLocked(create)
			b.mu.Unlock()
			return plan, nil
		default:
			changed := state.changed
			b.mu.Unlock()
			select {
			case <-changed:
			case <-ctx.Done():
				return uploadTargetPlan{}, ctx.Err()
			case <-b.lifetime.Done():
				return uploadTargetPlan{}, ErrClosed
			}
		}
	}
}

func (s *sharedUploadTarget) creationPlanLocked(reserve bool) uploadTargetPlan {
	if reserve {
		s.phase = sharedUploadTargetCreating
	}
	return uploadTargetPlan{state: s, clientDataSetID: copyBigInt(s.clientDataSetID)}
}

func (s *sharedUploadTarget) requiresLookup() bool {
	return s.needsLookup || (s.ref != nil && !s.refVisible)
}

// A missing record permits this attempt to use the original ID, but does
// not settle any earlier authorization that the provider may still submit.
func (b *uploadTargets) lookupSharedDataSet(ctx context.Context, state *sharedUploadTarget, unbound unboundUploadTarget, snapshot uploadTargetSnapshot, expected *DataSetRef, reserve bool) (uploadTargetPlan, error) {
	var ref *DataSetRef
	var replace bool
	var err error
	if expected != nil {
		snapshot.ref, snapshot.refVisible = expected, true
		ref, replace, err = snapshot.lookup(ctx, unbound)
		if err == nil && ref == nil {
			err = ErrUploadTargetPending
		}
	} else {
		ref, replace, err = b.waitSharedDataSetVisible(ctx, unbound, snapshot)
	}
	if ref != nil && terminatedSharedDataSet(*ref, err) {
		replace = true
		ref = nil
	}
	var replacementID types.BigInt
	if replace {
		replacementID, err = randomClientDataSetID()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	state.phase = sharedUploadTargetIdle
	defer state.notifyLocked()
	if err != nil {
		return uploadTargetPlan{}, err
	}
	if b.closed() {
		return uploadTargetPlan{}, ErrClosed
	}
	if ctx.Err() != nil {
		return uploadTargetPlan{}, ctx.Err()
	}
	if state.changed != snapshot.changed {
		// A second interrupted pull invalidated the in-flight lookup.
		return uploadTargetPlan{}, nil
	}
	if ref == nil && !replace {
		return state.creationPlanLocked(reserve), nil
	}
	state.ref = ref
	state.refVisible = ref != nil
	state.needsLookup = false
	if replace {
		state.clientDataSetID = replacementID
	}
	return uploadTargetPlan{}, nil
}

func (b *uploadTargets) waitSharedDataSetVisible(ctx context.Context, unbound unboundUploadTarget, snapshot uploadTargetSnapshot) (*DataSetRef, bool, error) {
	if snapshot.ref == nil {
		return snapshot.lookup(ctx, unbound)
	}
	ctx, cancel := context.WithTimeoutCause(ctx, b.visibleTimeout, ErrDataSetUnavailable)
	defer cancel()
	var lastErr error
	for {
		ref, consumed, err := snapshot.lookup(ctx, unbound)
		if ref != nil || errors.Is(err, ErrDataSetCorrelationConflict) {
			return ref, consumed, err
		}
		if err != nil && ctx.Err() == nil {
			lastErr = err
		}
		select {
		case <-time.After(b.pollInterval):
		case <-ctx.Done():
			if !errors.Is(context.Cause(ctx), ErrDataSetUnavailable) {
				return nil, false, uploadBatchContextError(ctx, ctx.Err())
			}
			return nil, false, fmt.Errorf("storage: data set %s is not visible: %w", snapshot.ref.DataSetID(), errors.Join(ErrDataSetUnavailable, lastErr))
		}
	}
}

func (b *uploadTargets) markSharedCreateSubmitted(state *sharedUploadTarget) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if state.phase == sharedUploadTargetCreating {
		state.phase = sharedUploadTargetSubmitted
		state.notifyLocked()
	}
}

// finishSharedCreate records the outcome of a create. After a
// failure, the next caller with a reader checks for the data set on chain.
func (b *uploadTargets) finishSharedCreate(state *sharedUploadTarget, clientDataSetID, providerID types.BigInt, result *CommitResult, err error) error {
	if err == nil && (result == nil || !result.DataSet.valid() ||
		!result.DataSet.ProviderID().Equal(providerID) ||
		!result.DataSet.ClientDataSetID().Equal(clientDataSetID)) {
		err = errors.New("storage: create result does not match the shared data set")
	}
	var ref *DataSetRef
	var verified bool
	if err == nil {
		ref = copyDataSetRefPtr(&result.DataSet)
		verified = result.DataSet.verifiedByNonce
	} else if verifiedErr, ok := errors.AsType[*verifiedCreateError](err); ok {
		ref = copyDataSetRefPtr(&verifiedErr.ref)
		verified = true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	state.phase = sharedUploadTargetIdle
	state.ref, state.refVisible = ref, verified
	// Reconcile by client ID before reuse. A nonce-verified reference must
	// match exactly, even if a different chain head is read next.
	state.needsLookup = true
	state.notifyLocked()
	return err
}

func terminatedSharedDataSet(ref DataSetRef, err error) bool {
	ended, ok := errors.AsType[*verifiedTerminationError](err)
	return ok && ended.ref.Equal(ref)
}

// forgetTerminatedSharedDataSet reports whether an upload should retry with a
// replacement for a terminated shared data set.
func (b *uploadTargets) forgetTerminatedSharedDataSet(state *sharedUploadTarget, ref DataSetRef, err error) bool {
	if !terminatedSharedDataSet(ref, err) {
		return false
	}
	clientDataSetID, idErr := randomClientDataSetID()
	if idErr != nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed() {
		return false
	}
	if state.phase != sharedUploadTargetIdle {
		return true
	}
	if !state.clientDataSetID.Equal(ref.clientDataSetID) {
		return state.ref == nil || !state.ref.Equal(ref)
	}
	if state.refVisible && (state.ref == nil || !state.ref.Equal(ref)) {
		return false
	}
	state.ref = nil
	state.refVisible = false
	state.needsLookup = false
	state.clientDataSetID = clientDataSetID
	state.notifyLocked()
	return true
}
