package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/ipfs/go-cid"

	"github.com/strahe/synapse-go/internal/idconv"
	"github.com/strahe/synapse-go/internal/redact"
	"github.com/strahe/synapse-go/types"
)

// A direct copy belongs to one worker at a time, including during a retry.
type uploadCopy struct {
	plan           uploadTargetPlan
	target         StorageContext
	role           CopyRole
	extraData      []byte
	ready          bool
	retried        bool
	attemptsUsed   int
	failedAttempts []FailedAttempt
	result         *CommitResult
	submission     *CommitSubmission
	err            error
}

type uploadPipeline struct {
	service          *Service
	ctx              context.Context
	op               string
	opts             *UploadOptions
	storeResult      *StoreResult
	pieces           []PieceInput
	copies           []uploadCopy
	allowReplacement bool
	reservation      *uploadReservation
	usedProviders    map[string]types.BigInt
	replacementGate  chan struct{}
	workers          sync.WaitGroup
}

func (s *Service) uploadWithContexts(ctx context.Context, op string, r io.Reader, contexts []StorageContext, opts *UploadOptions, requestedCopies int, allowReplacement bool, reservation *uploadReservation) (*UploadResult, error) {
	if s.uploadTargets().closed() {
		return nil, fmt.Errorf("%s: %w", op, ErrClosed)
	}
	ctx, guard := newUploadCallbackGuard(ctx, op, s.logger)
	defer guard.rethrow()
	opts = guard.wrapUploadOptions(opts)
	if s.uploadBatcher != nil {
		for _, target := range contexts {
			if err := s.uploadBatcher.validateTarget(target); err != nil {
				return nil, fmt.Errorf("%s: %w", op, err)
			}
		}
	}
	primary := contexts[0]
	var transfer *uploadBatchTransfer
	if s.uploadBatcher != nil {
		var err error
		transfer, err = reservation.beginTransfer(primary)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", op, err)
		}
	}
	storeOpts := &StoreOptions{}
	if opts != nil {
		storeOpts.PieceCID = opts.PieceCID
		storeOpts.OnProgress = opts.OnProgress
	}
	stored, err := primary.Store(ctx, r, storeOpts)
	if err != nil {
		transfer.end()
		return nil, &StoreError{
			ProviderID: primary.ProviderID(),
			Endpoint:   redact.URLString(primary.ServiceURL()),
			Cause:      uploadBatchContextError(ctx, err),
		}
	}
	if opts != nil && opts.OnStored != nil {
		opts.OnStored(primary.ProviderID(), stored.PieceCID)
	}
	p := &uploadPipeline{
		service: s, ctx: ctx, op: op, opts: opts, storeResult: stored,
		pieces:           []PieceInput{{PieceCID: stored.PieceCID, PieceMetadata: cloneMetadata(opts)}},
		copies:           make([]uploadCopy, len(contexts)),
		allowReplacement: allowReplacement,
		reservation:      reservation,
		usedProviders:    make(map[string]types.BigInt, len(contexts)),
		replacementGate:  make(chan struct{}, 1),
	}
	for i, target := range contexts {
		p.copies[i] = uploadCopy{target: target, role: CopyRoleSecondary, attemptsUsed: 1}
		id := target.ProviderID()
		p.usedProviders[idconv.Key(id)] = copyBigInt(id)
	}
	p.copies[0].role = CopyRolePrimary
	if s.uploadBatcher == nil {
		p.runDirect()
	} else {
		p.admitCopy(0, nil, transfer)
		p.pullSecondaries()
		// Flush needs the reservation back before it can submit these copies.
		reservation.release()
	}
	p.workers.Wait()
	return p.result(requestedCopies)
}

// A copy is either in one queue or owned by a worker. Both queues have room
// for all their copies, so a commit worker never waits for a pull worker.
func (p *uploadPipeline) runDirect() {
	pullJobs := make(chan int, len(p.copies)-1)
	commitJobs := make(chan int, len(p.copies))
	var pending sync.WaitGroup
	pending.Add(len(p.copies))

	prepare := func(i int) {
		if i == 0 {
			p.admitCopy(0, nil, nil)
		} else {
			p.pullSecondary(i)
		}
		if slot := &p.copies[i]; slot.ready && slot.err == nil {
			commitJobs <- i
		} else {
			pending.Done()
		}
	}
	schedule := func(i int) {
		if i == 0 {
			p.workers.Go(func() { prepare(0) })
		} else {
			pullJobs <- i
		}
	}
	startCopyWorkers(&p.workers, pullJobs, p.service.pullConcurrency, prepare)
	startCopyWorkers(&p.workers, commitJobs, p.service.commitConcurrency, func(i int) {
		p.commitCopy(i)
		slot := &p.copies[i]
		if slot.err != nil && !slot.retried && p.schedulingError() == nil &&
			p.service.uploadTargets().retireUnsent(slot.plan, slot.submission, slot.err) {
			slot.failedAttempts = append(slot.failedAttempts, failedCommit(slot.target, slot.role, !p.allowReplacement, slot.submission, slot.err))
			slot.ready, slot.retried, slot.err = false, true, nil
			schedule(i)
			return
		}
		pending.Done()
	})
	for i := range p.copies {
		schedule(i)
	}
	pending.Wait()
	close(commitJobs)
	close(pullJobs)
}

func startCopyWorkers(wg *sync.WaitGroup, jobs <-chan int, limit int, run func(int)) {
	for range min(limit, cap(jobs)) {
		wg.Go(func() {
			for i := range jobs {
				run(i)
			}
		})
	}
}

// Closing the service stops new work. Direct submissions and their callbacks
// still run on the caller's context.
func (p *uploadPipeline) schedulingError() error {
	if p.service.uploadTargets().closed() {
		return ErrClosed
	}
	return p.ctx.Err()
}

func (p *uploadPipeline) pullSecondaries() {
	if len(p.copies) == 1 || p.schedulingError() != nil {
		return
	}
	jobs := make(chan int, len(p.copies)-1)
	for i := 1; i < len(p.copies); i++ {
		jobs <- i
	}
	close(jobs)
	var workers sync.WaitGroup
	startCopyWorkers(&workers, jobs, p.service.pullConcurrency, p.pullSecondary)
	workers.Wait()
}

func (p *uploadPipeline) pullSecondary(index int) {
	slot := &p.copies[index]
	for replacement := false; p.schedulingError() == nil; replacement = true {
		if p.pullAttempt(index, replacement) || !p.allowReplacement {
			return
		}
		found := false
		for slot.attemptsUsed < p.service.maxSecondaryAttempts && p.schedulingError() == nil {
			selection, err := p.selectReplacement()
			if err != nil {
				if check, ok := errors.AsType[*targetCheckError](err); ok {
					p.recordPullFailure(slot, check.providerID, CopyStagePresign, err)
				}
				return
			}
			slot.attemptsUsed++
			if selection.err == nil {
				targets := []StorageContext{selection.target}
				selection.err = p.service.validateUploadContextsWritable(p.ctx, targets)
				if selection.err == nil {
					selection.target = targets[0]
				}
			}
			if selection.err != nil {
				var providerID types.BigInt
				if !isNilStorageContext(selection.target) {
					providerID = selection.target.ProviderID()
				}
				p.recordPullFailure(slot, providerID, CopyStagePresign, selection.err)
				if isTargetCheckError(selection.err) || errors.Is(selection.err, ErrClosed) {
					return
				}
				continue
			}
			slot.target = selection.target
			slot.retried = false
			found = true
			break
		}
		if !found {
			return
		}
	}
}

type uploadReplacement struct {
	target StorageContext
	err    error
}

func (p *uploadPipeline) selectReplacement() (uploadReplacement, error) {
	select {
	case p.replacementGate <- struct{}{}:
	case <-p.service.uploadTargets().lifetime.Done():
		return uploadReplacement{}, ErrClosed
	case <-p.ctx.Done():
		return uploadReplacement{}, uploadBatchContextError(p.ctx, p.ctx.Err())
	}
	defer func() { <-p.replacementGate }()
	if err := p.schedulingError(); err != nil {
		return uploadReplacement{}, uploadBatchContextError(p.ctx, err)
	}
	target, err := resolverForUpload(p.service.resolver).SelectReplacement(p.ctx, selectProviderContextOptionsForReplacement(p.opts, p.usedProviders))
	if err != nil {
		if check, ok := errors.AsType[*targetCheckError](err); ok && !check.providerID.IsZero() {
			p.usedProviders[idconv.Key(check.providerID)] = check.providerID
		}
		return uploadReplacement{}, err
	}
	if err := p.schedulingError(); err != nil {
		return uploadReplacement{}, uploadBatchContextError(p.ctx, err)
	}
	var excluded []types.BigInt
	var mode ReadMode
	if p.opts != nil {
		mode = p.opts.ReadMode
		excluded = p.opts.ExcludeProviderIDs
	}
	validationErr := p.service.validateUploadReplacement(p.op, target, p.usedProviders, excluded)
	if validationErr == nil {
		targets := []StorageContext{target}
		_, validationErr = p.service.resolveUploadTargets(p.ctx, p.op, targets, mode)
		if validationErr == nil {
			target = uploadTarget(targets[0])
			validationErr = target.checkUploadSupport(p.ctx)
		}
	}
	if !isNilStorageContext(target) {
		id := target.ProviderID()
		if !id.IsZero() {
			p.usedProviders[idconv.Key(id)] = copyBigInt(id)
		}
	}
	return uploadReplacement{target: target, err: validationErr}, nil
}

// A replacement was just checked by selectReplacement. Initial copies may
// have waited through a store or earlier pulls before signing.
func (p *uploadPipeline) pullAttempt(index int, replacement bool) bool {
	slot := &p.copies[index]
	target := slot.target
	slot.plan = uploadTargetPlan{}
	pullTarget := target
	var transfer *uploadBatchTransfer
	var extraData []byte
	var err error
	if b := p.service.uploadBatcher; b != nil {
		transfer, err = p.reservation.beginTransfer(target)
		if err == nil {
			if replacement {
				slot.plan, extraData, err = b.authorizeResolvedPull(p.ctx, target, p.pieces)
			} else {
				slot.plan, extraData, err = b.authorizePull(p.ctx, target, p.pieces)
			}
		}
	} else {
		if !replacement {
			pullTarget, err = resolveUploadTarget(p.ctx, target, p.service.payerAddr)
		}
		if err == nil {
			slot.plan, err = p.service.uploadTargets().planUpload(p.ctx, pullTarget, true)
		}
		if err == nil {
			err = p.schedulingError()
		}
		if err == nil {
			extraData, err = slot.plan.target.presignForCommit(p.ctx, p.pieces, slot.plan.createID())
		}
	}
	defer transfer.end()
	if err != nil {
		p.releasePull(&slot.plan, false)
		p.recordPullFailure(slot, target.ProviderID(), CopyStagePresign, err)
		return isTargetCheckError(err) || errors.Is(err, ErrClosed)
	}
	if err := p.schedulingError(); err != nil {
		p.releasePull(&slot.plan, false)
		p.recordPullFailure(slot, target.ProviderID(), CopyStagePull, err)
		return true
	}
	var authorize AuthorizeFunc
	var onProgress func(cid.Cid, PullStatus)
	if p.opts != nil {
		authorize = p.opts.PullAuthorization
	}
	if p.opts != nil && p.opts.OnPullProgress != nil {
		onProgress = func(pieceCID cid.Cid, status PullStatus) {
			p.opts.OnPullProgress(target.ProviderID(), pieceCID, status)
		}
	}
	// With replacement allowed, another provider is a better use of a full
	// queue than waiting for this one.
	pullCtx, delivery := p.trackPull(slot.plan)
	result, err := slot.plan.target.pull(pullCtx, PullRequest{
		Pieces: []cid.Cid{p.storeResult.PieceCID}, From: p.copies[0].target.PieceURL,
		ExtraData: extraData, OnProgress: onProgress, PullAuthorization: authorize,
	}, p.allowReplacement)
	sent := delivery.Finish()
	if err == nil {
		switch {
		case result == nil:
			err = errors.New("pull returned nil result")
		case result.Status != PullStatusComplete:
			err = fmt.Errorf("pull status %s", result.Status)
		}
	}
	if err != nil {
		p.releasePull(&slot.plan, sent)
		if p.ctx.Err() == nil && p.opts != nil && p.opts.OnCopyFailed != nil {
			p.opts.OnCopyFailed(target.ProviderID(), p.storeResult.PieceCID, err)
		}
		p.recordPullFailure(slot, target.ProviderID(), CopyStagePull, err)
		// A local refusal must not turn into a request to another provider.
		return errors.Is(err, ErrAuthorization) || errors.Is(err, ErrClosed)
	}
	if p.ctx.Err() == nil && p.opts != nil && p.opts.OnCopyComplete != nil {
		p.opts.OnCopyComplete(target.ProviderID(), p.storeResult.PieceCID)
	}
	p.admitCopy(index, extraData, transfer)
	return true
}

func (p *uploadPipeline) recordPullFailure(slot *uploadCopy, providerID types.BigInt, stage CopyStage, err error) {
	slot.failedAttempts = append(slot.failedAttempts, FailedAttempt{
		ProviderID: providerID, Role: CopyRoleSecondary, Stage: stage,
		Err: uploadBatchContextError(p.ctx, err), Explicit: !p.allowReplacement,
	})
}

func (p *uploadPipeline) admitCopy(index int, extraData []byte, transfer *uploadBatchTransfer) {
	defer transfer.end()
	slot := &p.copies[index]
	slot.ready = true
	if p.service.uploadBatcher == nil {
		if index == 0 {
			slot.plan, slot.err = p.service.uploadTargets().planUpload(p.ctx, slot.target, true)
			if slot.err != nil {
				slot.err = uploadBatchContextError(p.ctx, slot.err)
				return
			}
		} else if p.service.uploadTargets().closed() {
			p.releasePull(&slot.plan, true)
			slot.err = ErrClosed
			return
		}
		slot.extraData = append([]byte(nil), extraData...)
		return
	}
	task, err := p.service.uploadBatcher.enqueue(p.ctx, p.reservation.seq, slot.target, p.pieces[0], transfer)
	if err != nil {
		slot.err = uploadBatchContextError(p.ctx, err)
		return
	}
	p.workers.Go(func() {
		var onSubmitted func(string)
		if p.opts != nil && p.opts.OnPiecesAdded != nil {
			onSubmitted = func(txHash string) { p.onPiecesAdded(slot, txHash) }
		}
		slot.result, slot.submission, slot.err = task.wait(p.ctx, onSubmitted)
	})
}

func (p *uploadPipeline) onPiecesAdded(slot *uploadCopy, txHash string) {
	p.opts.OnPiecesAdded(txHash, slot.target.ProviderID(), []SubmittedPiece{{PieceCID: p.storeResult.PieceCID}})
}

func (p *uploadPipeline) commitCopy(index int) {
	slot := &p.copies[index]
	var onSubmitted func(CommitSubmission)
	if p.opts != nil && p.opts.OnPiecesAdded != nil {
		onSubmitted = func(submission CommitSubmission) { p.onPiecesAdded(slot, submission.TransactionID) }
	}
	slot.result, slot.submission, slot.err = p.service.uploadTargets().commitDirect(p.ctx, slot.plan, CommitRequest{Pieces: p.pieces, ExtraData: slot.extraData, OnSubmitted: onSubmitted})
	if slot.err != nil {
		slot.err = uploadBatchContextError(p.ctx, slot.err)
	}
}

func failedCommit(target StorageContext, role CopyRole, explicit bool, submission *CommitSubmission, err error) FailedAttempt {
	return FailedAttempt{
		ProviderID: target.ProviderID(), Role: role, Stage: CopyStageCommit,
		Err: err, Explicit: explicit, Submission: submission,
	}
}

func (p *uploadPipeline) result(requestedCopies int) (*UploadResult, error) {
	var failedAttempts []FailedAttempt
	for _, slot := range p.copies {
		failedAttempts = append(failedAttempts, slot.failedAttempts...)
	}
	copies := make([]CopyResult, 0, len(p.copies))
	var primaryCommitErr error
	for _, slot := range p.copies {
		if !slot.ready {
			continue
		}
		err := slot.err
		if err == nil {
			switch {
			case slot.result == nil:
				err = errors.New("commit result missing confirmed identifiers: nil result")
			case !slot.result.DataSet.valid():
				err = errors.New("commit result missing confirmed identifiers: zero dataSetID")
			case !slot.result.DataSet.ProviderID().Equal(slot.target.ProviderID()):
				err = errors.New("commit result data-set provider does not match target context")
			default:
				err = validateConfirmedPieceIDs(slot.result.PieceIDs, len(p.pieces))
			}
		}
		if err != nil {
			if slot.role == CopyRolePrimary {
				primaryCommitErr = err
			}
			failedAttempts = append(failedAttempts, failedCommit(slot.target, slot.role, !p.allowReplacement, slot.submission, err))
			continue
		}
		if p.opts != nil && p.opts.OnPiecesConfirmed != nil && p.ctx.Err() == nil {
			confirmed := make([]ConfirmedPiece, len(slot.result.PieceIDs))
			for j, id := range slot.result.PieceIDs {
				confirmed[j] = ConfirmedPiece{PieceID: id, PieceCID: p.storeResult.PieceCID}
			}
			p.opts.OnPiecesConfirmed(slot.result.DataSet.DataSetID(), slot.target.ProviderID(), confirmed)
		}
		copies = append(copies, CopyResult{
			ProviderID: slot.target.ProviderID(), DataSetID: slot.result.DataSet.DataSetID(),
			PieceID: slot.result.PieceIDs[0], Role: slot.role,
			RetrievalURL: slot.target.PieceURL(p.storeResult.PieceCID), IsNewDataSet: slot.result.IsNewDataSet,
		})
	}
	if len(copies) == 0 {
		primary := p.copies[0].target
		return nil, &CommitError{
			ProviderID: primary.ProviderID(), Endpoint: redact.URLString(primary.ServiceURL()),
			Cause: primaryCommitErr, PieceCID: p.storeResult.PieceCID,
			Size: p.storeResult.Size, FailedAttempts: failedAttempts,
		}
	}
	return &UploadResult{
		PieceCID: p.storeResult.PieceCID, Size: p.storeResult.Size, RequestedCopies: requestedCopies,
		Complete: len(copies) >= requestedCopies, Copies: copies, FailedAttempts: failedAttempts,
	}, nil
}
