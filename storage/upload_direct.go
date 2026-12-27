package storage

import (
	"context"
	"errors"
	"fmt"

	"github.com/strahe/synapse-go/internal/uploadcheck"
)

// New targets can turn into offline bindings between preflight and submission.
func checkUploadReader(target StorageContext) error {
	reader := target.dataSetReader()
	if reader == nil {
		return &targetCheckError{providerID: target.ProviderID(), cause: fmt.Errorf("%w: upload requires a FWSSDataSetReader", ErrUninitialized)}
	}
	if ds, ok := target.(*DataSetContext); ok && ds.core.binding != nil {
		return nil
	}
	if _, ok := reader.(DataSetSnapshotReader); !ok {
		return errMissingSnapshotReader
	}
	return nil
}

// Batched pulls borrow the ID without owning the creation slot. Other
// callers may price or use it as soon as the provider receives the grant.
func (p *uploadPipeline) trackPull(plan uploadTargetPlan) (context.Context, *uploadcheck.Pull) {
	if plan.createID() == nil {
		return p.ctx, nil
	}
	var onSend func()
	if p.service.uploadBatcher != nil {
		onSend = func() { p.service.uploadTargets().recordBatchPull(plan) }
	}
	return uploadcheck.TrackPull(p.ctx, onSend)
}

func (b *uploadTargets) recordBatchPull(plan uploadTargetPlan) {
	b.mu.Lock()
	defer b.mu.Unlock()
	state := plan.state
	if b.byKey[plan.key] == state {
		state.needsLookup = true
		state.notifyLocked()
	}
}

func (p *uploadPipeline) releasePull(plan *uploadTargetPlan, sent bool) {
	if p.service.uploadBatcher == nil && plan.createID() != nil {
		p.service.uploadTargets().releaseCreate(plan.state, sent)
	}
}

func (b *uploadTargets) releaseCreate(state *sharedUploadTarget, pullSent bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	state.phase = sharedUploadTargetIdle
	state.needsLookup = pullSent || state.needsLookup
	state.notifyLocked()
}

func (b *uploadTargets) commitDirect(ctx context.Context, plan uploadTargetPlan, req CommitRequest) (result *CommitResult, submission *CommitSubmission, err error) {
	id := plan.createID()
	request := commitRequest{CommitRequest: req, clientDataSetID: id}
	if id != nil {
		var submitting bool
		request.onSubmitting = func(CommitSubmission) { submitting = true }
		defer func() {
			if !submitting && unsentCommit(submission, err) {
				b.releaseCreate(plan.state, len(req.ExtraData) > 0)
				return
			}
			err = b.finishSharedCreate(plan.state, *id, plan.target.ProviderID(), result, err)
			if err != nil {
				result = nil
			}
		}()
	}
	if err = ctx.Err(); err != nil {
		return nil, nil, err
	}
	if b.closed() {
		return nil, nil, ErrClosed
	}
	submission, err = plan.target.submitCommit(ctx, request)
	if err != nil {
		return nil, submission, err
	}
	if submission == nil {
		return nil, nil, errors.New("submit commit returned nil submission")
	}
	result, err = plan.target.waitForCommit(ctx, *submission)
	return result, submission, err
}

func unsentCommit(submission *CommitSubmission, err error) bool {
	if err == nil || submission != nil {
		return false
	}
	_, uncertain := errors.AsType[*CommitRecoveryError](err)
	return !uncertain
}

func (b *uploadTargets) retireUnsent(plan uploadTargetPlan, submission *CommitSubmission, err error) bool {
	return plan.state != nil && plan.ref != nil && unsentCommit(submission, err) &&
		b.forgetTerminatedSharedDataSet(plan.key, plan.state, *plan.ref, err)
}
