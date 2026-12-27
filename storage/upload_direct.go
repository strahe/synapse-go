package storage

import (
	"context"
	"errors"
	"fmt"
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

// No commit worker will own this copy. Once the provider may have received
// the authorization, a later upload must recover by the same client ID.
func (p *uploadPipeline) releasePull(plan *uploadTargetPlan, sent bool) {
	if plan.createID() == nil {
		return
	}
	b := p.service.uploadTargets()
	if p.service.uploadBatcher == nil {
		b.releaseDirectCreate(plan.state, sent)
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	// A batched pull only borrows the ID. A concurrent batch owns
	// any active creation and must publish its own result.
	if sent && (plan.state.phase == sharedUploadTargetIdle || plan.state.phase == sharedUploadTargetLookingUp) && plan.state.ref == nil && plan.state.clientDataSetID.Equal(plan.clientDataSetID) {
		plan.state.needsLookup = true
		plan.state.notifyLocked()
	}
}

func (b *uploadTargets) releaseDirectCreate(state *sharedUploadTarget, pullSent bool) {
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
				b.releaseDirectCreate(plan.state, len(req.ExtraData) > 0)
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
