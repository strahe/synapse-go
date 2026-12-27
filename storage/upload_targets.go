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
	retired         *DataSetRef // Termination evidence for calls that still hold this ID.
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
	confirmDataSetAbsence(context.Context, types.BigInt, bool) error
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
	err = ref.checkWriteTerms(info.PDPEndEpoch, info.HasDefaultStorageTerms())
	if terminatedSharedDataSet(ref, err) {
		err = c.core.checkSharedRecord(ctx, ref, err)
	}
	return ref, true, err
}

type uploadTargetPlan struct {
	key             string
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

// Preflight evidence is scoped to one upload and one client data-set ID.
// A nil ref records verified consumption without a matching data set.
type checkedUploadTarget struct {
	unboundUploadTarget
	state *sharedUploadTarget
	ref   *DataSetRef
}

func (c *checkedUploadTarget) expectedLocked(state *sharedUploadTarget) (*checkedUploadTarget, error) {
	if c == nil {
		return nil, nil
	}
	if c.state != state {
		if c.ref == nil || (c.state.retired != nil && c.state.retired.Equal(*c.ref)) {
			return nil, nil
		}
		return nil, c.ref.conflict(ErrDataSetCorrelationConflict)
	}
	if state.ref != nil && (c.ref == nil || (state.refVisible && !state.ref.Equal(*c.ref))) {
		return nil, state.ref.conflict(ErrDataSetCorrelationConflict)
	}
	return c, nil
}

// Recheck the same evidence both when a preflight snapshot changes and
// immediately before a writer uses the ID.
func (t uploadTargetSnapshot) recheck(ctx context.Context, target unboundUploadTarget, expected *checkedUploadTarget) (*DataSetRef, bool, error) {
	if expected != nil && expected.ref != nil {
		t.ref, t.refVisible = expected.ref, true
	}
	ref, consumed, err := t.lookup(ctx, target)
	if err == nil && expected != nil {
		switch {
		case expected.ref == nil && !consumed:
			err = &targetCheckError{providerID: target.ProviderID(), cause: fmt.Errorf("%w: previously consumed client data set ID %s", ErrDataSetCorrelationConflict, expected.state.clientDataSetID)}
		case expected.ref != nil && ref == nil:
			err = expected.ref.conflict(ErrUploadTargetPending)
		}
	}
	return ref, consumed, err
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
	var checked *checkedUploadTarget
	for {
		if b.closed() {
			return nil, ErrClosed
		}
		if err := ctx.Err(); err != nil {
			return nil, uploadBatchContextError(ctx, err)
		}
		var snapshot uploadTargetSnapshot
		b.mu.Lock()
		state := b.byKey[key]
		expected, err := checked.expectedLocked(state)
		if err != nil {
			b.mu.Unlock()
			return nil, err
		}
		if state == nil || (state.ref == nil && !state.needsLookup) {
			b.mu.Unlock()
			if expected != nil {
				return nil, &targetCheckError{providerID: target.ProviderID(), cause: ErrUploadTargetPending}
			}
			return target, nil
		}
		snapshot.captureLocked(state)
		b.mu.Unlock()

		ref, consumed, err := snapshot.recheck(ctx, unbound, expected)
		if err == nil && ref != nil {
			_, err = resolveSharedTarget(ctx, unbound, *ref)
		}
		if b.closed() {
			return nil, ErrClosed
		}
		if err != nil && (ref == nil || !b.forgetTerminatedSharedDataSet(key, state, *ref, err)) {
			return nil, err
		}
		// Keep the verified match across a concurrent publication or rotation.
		if ref != nil || consumed {
			checked = &checkedUploadTarget{unboundUploadTarget: unbound, state: state, ref: ref}
		}
		select {
		case <-snapshot.changed:
			continue
		default:
		}
		if err != nil || (ref == nil && snapshot.ref != nil) {
			return nil, &targetCheckError{providerID: target.ProviderID(), cause: ErrUploadTargetPending}
		}
		if ref != nil || consumed {
			return checked, nil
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
		plan.key = key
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
		expected, err := checked.expectedLocked(state)
		if err != nil {
			b.mu.Unlock()
			return uploadTargetPlan{}, err
		}
		switch {
		case idle && canLookup && state.requiresLookup():
			state.phase = sharedUploadTargetLookingUp
			snapshot := uploadTargetSnapshot{key: key}
			snapshot.captureLocked(state)
			b.mu.Unlock()
			plan, match, err := b.lookupSharedDataSet(ctx, state, unbound, snapshot, expected, create)
			if err != nil || plan.state != nil {
				return plan, err
			}
			if match != nil {
				checked = match
			}
		case idle && state.ref != nil:
			ref := copyDataSetRef(*state.ref)
			changed := state.changed
			b.mu.Unlock()
			target, err := resolveSharedTarget(ctx, unbound, ref)
			if b.forgetTerminatedSharedDataSet(key, state, ref, err) {
				continue
			}
			if err != nil {
				return uploadTargetPlan{}, err
			}
			select {
			case <-changed:
				continue
			default:
				return uploadTargetPlan{key: key, state: state, target: target, ref: &ref}, nil
			}
		case idle || (!create && state.phase == sharedUploadTargetCreating && !state.needsLookup):
			if expected != nil {
				b.mu.Unlock()
				return uploadTargetPlan{}, &targetCheckError{providerID: unbound.ProviderID(), cause: ErrUploadTargetPending}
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
func (b *uploadTargets) lookupSharedDataSet(ctx context.Context, state *sharedUploadTarget, unbound unboundUploadTarget, snapshot uploadTargetSnapshot, expected *checkedUploadTarget, reserve bool) (uploadTargetPlan, *checkedUploadTarget, error) {
	var ref *DataSetRef
	var replace bool
	var err error
	if expected != nil {
		ref, replace, err = snapshot.recheck(ctx, unbound, expected)
	} else {
		ref, replace, err = b.waitSharedDataSetVisible(ctx, unbound, snapshot)
	}

	// Check the candidate before publishing it to other calls.
	var target StorageContext
	if ref != nil && err == nil {
		select {
		case <-snapshot.changed:
			// Recheck the ID before reading a superseded candidate's metadata.
		default:
			target, err = resolveSharedTarget(ctx, unbound, *ref)
		}
	}
	if ref != nil && terminatedSharedDataSet(*ref, err) {
		replace = true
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
		return uploadTargetPlan{}, nil, err
	}
	if b.closed() {
		return uploadTargetPlan{}, nil, ErrClosed
	}
	if ctx.Err() != nil {
		return uploadTargetPlan{}, nil, ctx.Err()
	}
	if state.changed != snapshot.changed {
		// A newer authorization invalidates publication, not this call's evidence.
		if ref != nil || replace {
			return uploadTargetPlan{}, &checkedUploadTarget{unboundUploadTarget: unbound, state: state, ref: ref}, nil
		}
		return uploadTargetPlan{}, nil, nil
	}
	if replace {
		b.replaceTargetLocked(snapshot.key, state, replacementID, ref)
		return uploadTargetPlan{}, nil, nil
	}
	if ref == nil {
		return state.creationPlanLocked(reserve), nil, nil
	}
	state.ref, state.refVisible, state.needsLookup = ref, true, false
	return uploadTargetPlan{key: snapshot.key, state: state, target: target, ref: ref}, nil, nil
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
		// Only a changing mapping can become consistent on the next poll.
		if ref != nil || (errors.Is(err, ErrDataSetCorrelationConflict) && !errors.Is(err, errUnstableDataSetMapping)) {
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
			return nil, false, snapshot.ref.conflict(fmt.Errorf("storage: data set %s is not visible: %w", snapshot.ref.DataSetID(), errors.Join(ErrDataSetUnavailable, lastErr)))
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
func (b *uploadTargets) forgetTerminatedSharedDataSet(key string, state *sharedUploadTarget, ref DataSetRef, err error) bool {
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
	if b.byKey[key] != state {
		return state.retired != nil && state.retired.Equal(ref)
	}
	if !state.clientDataSetID.Equal(ref.clientDataSetID) || (state.refVisible && (state.ref == nil || !state.ref.Equal(ref))) {
		return false
	}
	if state.phase == sharedUploadTargetIdle {
		b.replaceTargetLocked(key, state, clientDataSetID, copyDataSetRefPtr(&ref))
		state.notifyLocked()
	}
	return true
}

// Old callers retain the evidence for their ID without keeping a history.
func (b *uploadTargets) replaceTargetLocked(key string, state *sharedUploadTarget, id types.BigInt, retired *DataSetRef) {
	state.retired = retired
	b.byKey[key] = &sharedUploadTarget{clientDataSetID: id, changed: make(chan struct{})}
}
