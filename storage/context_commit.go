package storage

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ipfs/go-cid"

	"github.com/strahe/synapse-go/chain"
	"github.com/strahe/synapse-go/pdp"
	"github.com/strahe/synapse-go/piece"
	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

const (
	commitPollInterval = 4 * time.Second
	// commitStatusRoundTimeout bounds one provider status query, including its
	// retries, or one on-chain record read when the record can confirm the
	// submission.
	commitStatusRoundTimeout = pdp.DefaultHTTPTimeout
)

// CommitStatusOption configures a commit status check or wait.
type CommitStatusOption func(*commitStatusConfig)

type commitStatusConfig struct {
	nonce      *types.BigInt
	pieceCount int
}

// WithCommitNonce supplies [CommitSubmission.Nonce] and the length of the
// original submission's PieceCIDs. A provider result that confirms a different
// number of pieces returns an error matching [pdp.ErrInvalidStatus]. With an
// [FWSSDataSetReader] and a payer, a batch of two or more pieces needs a matching
// on-chain record even when the provider reports success. The record can also
// confirm a submission when provider status is unavailable or reports failure.
//
// The record stores only the data set and the next piece ID. Reusing a nonce
// makes submissions indistinguishable. An incorrect count can shift the IDs
// recovered from the record. A count above the next piece ID or a conflicting
// batch assignment returns an error matching [ErrDataSetCorrelationConflict].
// The arguments are validated even when the context cannot read the record.
func WithCommitNonce(nonce types.BigInt, pieceCount int) CommitStatusOption {
	nonce = copyBigInt(nonce)
	return func(cfg *commitStatusConfig) {
		cfg.nonce = copyBigIntPtr(&nonce)
		cfg.pieceCount = pieceCount
	}
}

// commitChainCheck carries what a wait needs to confirm a submission from its
// on-chain add-pieces record.
type commitChainCheck struct {
	nonce         types.BigInt
	pieceCount    int
	transactionID string
}

// resumeChainCheck builds the chain check for a status URL supplied by the
// caller. ok is false when no nonce was supplied.
func resumeChainCheck(op, statusURL string, opts []CommitStatusOption) (check commitChainCheck, ok bool, err error) {
	var cfg commitStatusConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.nonce == nil {
		return commitChainCheck{}, false, nil
	}
	if cfg.pieceCount < 1 {
		return commitChainCheck{}, false, fmt.Errorf("%s: %w: pieceCount must be positive, got %d", op, ErrInvalidArgument, cfg.pieceCount)
	}
	hash, err := pdp.StatusURLTransactionHash(statusURL)
	if err != nil {
		return commitChainCheck{}, false, fmt.Errorf("%s: %w: %w", op, ErrInvalidArgument, err)
	}
	return commitChainCheck{
		nonce:         *cfg.nonce,
		pieceCount:    cfg.pieceCount,
		transactionID: hash.Hex(),
	}, true, nil
}

type commitRequest struct {
	CommitRequest
	clientDataSetID *types.BigInt
	onSubmitting    func(CommitSubmission)
}

func createAndAddCommitRequest(req CreateAndAddRequest) commitRequest {
	return commitRequest{
		CommitRequest: CommitRequest{
			Pieces:      req.Pieces,
			ExtraData:   req.ExtraData,
			OnSubmitted: req.OnSubmitted,
		},
		clientDataSetID: req.ClientDataSetID,
	}
}

// SubmitCreateAndAdd submits one create-and-add transaction and returns
// without waiting for confirmation.
func (c *ProviderContext) SubmitCreateAndAdd(ctx context.Context, req CreateAndAddRequest) (*CommitSubmission, error) {
	return c.submitCommit(ctx, createAndAddCommitRequest(req))
}

func (c *ProviderContext) submitCommit(ctx context.Context, req commitRequest) (*CommitSubmission, error) {
	if c == nil || c.core == nil {
		return nil, fmt.Errorf("storage.ProviderContext.SubmitCreateAndAdd: %w: nil context", ErrInvalidArgument)
	}
	return c.core.submitCommit(ctx, "storage.ProviderContext.SubmitCreateAndAdd", nil, req)
}

// GetCreateAndAddStatus checks a create-and-add status URL once. An invalid
// status URL returns an error matching [ErrInvalidArgument] and
// [pdp.ErrInvalidStatusURL]. An origin mismatch also matches
// [pdp.ErrStatusURLOrigin]. ClientDataSetID must be the value used for the
// original submission; zero is valid only when that original value was zero.
// See [WithCommitNonce] for confirming from the on-chain record.
func (c *ProviderContext) GetCreateAndAddStatus(
	ctx context.Context,
	statusURL string,
	clientDataSetID types.BigInt,
	opts ...CommitStatusOption,
) (*CommitStatus, error) {
	if c == nil || c.core == nil {
		return nil, fmt.Errorf("storage.ProviderContext.GetCreateAndAddStatus: %w: nil context", ErrInvalidArgument)
	}
	return c.core.getCommitStatus(
		ctx,
		"storage.ProviderContext.GetCreateAndAddStatus",
		nil,
		statusURL,
		clientDataSetID,
		opts,
	)
}

// WaitForCreateAndAdd waits for a create-and-add status URL to confirm or
// reject. An invalid status URL returns an error matching [ErrInvalidArgument]
// and [pdp.ErrInvalidStatusURL]. An origin mismatch also matches
// [pdp.ErrStatusURLOrigin]. ClientDataSetID must be the value used for the
// original submission; zero is valid only when that original value was zero.
// Set a deadline on ctx. See [WithCommitNonce] for on-chain confirmation.
func (c *ProviderContext) WaitForCreateAndAdd(
	ctx context.Context,
	statusURL string,
	clientDataSetID types.BigInt,
	opts ...CommitStatusOption,
) (*CommitResult, error) {
	if c == nil || c.core == nil {
		return nil, fmt.Errorf("storage.ProviderContext.WaitForCreateAndAdd: %w: nil context", ErrInvalidArgument)
	}
	return c.core.waitForCommit(
		ctx,
		"storage.ProviderContext.WaitForCreateAndAdd",
		nil,
		statusURL,
		clientDataSetID,
		opts,
	)
}

// waitForCommit waits for a submission whose extraData the SDK signed.
func (c *ProviderContext) waitForCommit(ctx context.Context, submission CommitSubmission) (*CommitResult, error) {
	return c.waitForSubmission(ctx, submission, true)
}

func (c *ProviderContext) waitForSubmission(ctx context.Context, submission CommitSubmission, sdkSigned bool) (*CommitResult, error) {
	if c == nil || c.core == nil {
		return nil, fmt.Errorf("storage.ProviderContext.WaitForCreateAndAdd: %w: nil context", ErrInvalidArgument)
	}
	return c.core.waitForSubmission(
		ctx,
		"storage.ProviderContext.WaitForCreateAndAdd",
		nil,
		submission,
		sdkSigned,
	)
}

// SubmitCommit submits one add-pieces transaction and returns without waiting
// for confirmation.
func (c *DataSetContext) SubmitCommit(ctx context.Context, req CommitRequest) (*CommitSubmission, error) {
	return c.submitCommit(ctx, commitRequest{CommitRequest: req})
}

func (c *DataSetContext) submitCommit(ctx context.Context, req commitRequest) (*CommitSubmission, error) {
	if c == nil || c.core == nil {
		return nil, fmt.Errorf("storage.DataSetContext.SubmitCommit: %w: nil context", ErrInvalidArgument)
	}
	return c.core.submitCommit(ctx, "storage.DataSetContext.SubmitCommit", &c.ref, req)
}

// GetCommitStatus checks an add-pieces status URL once. A caller-supplied
// invalid status URL returns an error matching [ErrInvalidArgument] and
// [pdp.ErrInvalidStatusURL]. An origin mismatch also matches
// [pdp.ErrStatusURLOrigin]. See [WithCommitNonce] for confirming from the
// on-chain record.
func (c *DataSetContext) GetCommitStatus(ctx context.Context, statusURL string, opts ...CommitStatusOption) (*CommitStatus, error) {
	if c == nil || c.core == nil {
		return nil, fmt.Errorf("storage.DataSetContext.GetCommitStatus: %w: nil context", ErrInvalidArgument)
	}
	return c.core.getCommitStatus(
		ctx,
		"storage.DataSetContext.GetCommitStatus",
		&c.ref,
		statusURL,
		types.BigInt{},
		opts,
	)
}

// WaitForCommit waits for an add-pieces status URL to confirm or reject. A
// caller-supplied invalid status URL returns an error matching
// [ErrInvalidArgument] and [pdp.ErrInvalidStatusURL]. An origin mismatch also
// matches [pdp.ErrStatusURLOrigin]. Set a deadline on ctx.
// See [WithCommitNonce] for on-chain confirmation.
func (c *DataSetContext) WaitForCommit(ctx context.Context, statusURL string, opts ...CommitStatusOption) (*CommitResult, error) {
	if c == nil || c.core == nil {
		return nil, fmt.Errorf("storage.DataSetContext.WaitForCommit: %w: nil context", ErrInvalidArgument)
	}
	return c.core.waitForCommit(
		ctx,
		"storage.DataSetContext.WaitForCommit",
		&c.ref,
		statusURL,
		types.BigInt{},
		opts,
	)
}

// waitForCommit waits for a submission whose extraData the SDK signed.
func (c *DataSetContext) waitForCommit(ctx context.Context, submission CommitSubmission) (*CommitResult, error) {
	return c.waitForSubmission(ctx, submission, true)
}

func (c *DataSetContext) waitForSubmission(ctx context.Context, submission CommitSubmission, sdkSigned bool) (*CommitResult, error) {
	if c == nil || c.core == nil {
		return nil, fmt.Errorf("storage.DataSetContext.WaitForCommit: %w: nil context", ErrInvalidArgument)
	}
	return c.core.waitForSubmission(
		ctx,
		"storage.DataSetContext.WaitForCommit",
		&c.ref,
		submission,
		sdkSigned,
	)
}

func (c *contextCore) resolveWritableTarget(ctx context.Context, op string, ref *DataSetRef) (*contextCore, error) {
	if ref == nil || c.readConfirmed {
		return c, c.validateWritableDataSet(ctx, op, ref)
	}
	info, metadata, err := readDataSetSnapshot(ctx, c.dataSetReader, ref.dataSetID)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	target, err := (&DataSetContext{core: c, ref: *ref}).bindReadMode(info, metadata)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	if err := validateUploadRecord(ref.dataSetID, info); err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	return target.core, target.core.validateDataSet(ctx, op, ref)
}

func (c *contextCore) submitCommit(
	ctx context.Context,
	op string,
	ref *DataSetRef,
	req commitRequest,
) (*CommitSubmission, error) {
	if err := validateLegacyAddPiecesBatch(op, ref, c.legacyPieceStorageIDLimit, len(req.Pieces)); err != nil {
		return nil, err
	}
	if ref != nil && req.clientDataSetID != nil {
		return nil, fmt.Errorf("%s: %w: ClientDataSetID is only valid when creating a data set", op, ErrInvalidArgument)
	}
	pieceCIDs, err := validateCommitRequest(op, req.CommitRequest)
	if err != nil {
		return nil, err
	}
	c, err = c.resolveWritableTarget(ctx, op, ref)
	if err != nil {
		return nil, err
	}
	if err := c.checkUploadSupport(ctx); err != nil {
		return nil, err
	}

	extraData := append([]byte(nil), req.ExtraData...)
	var clientDataSetID *types.BigInt
	if len(extraData) == 0 {
		extraData, clientDataSetID, err = c.presignForCommit(ctx, op, ref, req.Pieces, req.clientDataSetID)
		if err != nil {
			return nil, err
		}
	} else if ref == nil {
		if !identityComplete(c.identity()) {
			return nil, fmt.Errorf("%s: %w: create-and-add requires a complete context identity", op, ErrInvalidArgument)
		}
		clientDataSetID, err = decodeCreateAndAddIdentity(op, extraData, c.payer, c.withCDN, c.readMode)
		if err != nil {
			return nil, err
		}
		if req.clientDataSetID != nil && !req.clientDataSetID.Equal(*clientDataSetID) {
			return nil, fmt.Errorf(
				"%s: %w: ClientDataSetID %s does not match create-and-add extraData ID %s",
				op,
				ErrInvalidArgument,
				req.clientDataSetID.String(),
				clientDataSetID.String(),
			)
		}
	}

	pieces := make([]pdp.AddPieceInput, len(pieceCIDs))
	for i, pieceCID := range pieceCIDs {
		pieces[i] = pdp.AddPieceInput{PieceCID: pieceCID}
	}
	if err := validateAddPiecesMessageSize(op, pieceCIDs, extraData); err != nil {
		return nil, err
	}

	submission := CommitSubmission{
		ProviderID: copyBigInt(c.provider.ID),
		Identity:   c.identity(),
		PieceCIDs:  append([]cid.Cid(nil), pieceCIDs...),
		Nonce:      decodeAddPiecesNonce(ref == nil, extraData),
	}
	if ref != nil {
		submission.Kind = CommitKindAddPieces
		submission.DataSet = copyDataSetRefPtr(ref)
	} else {
		submission.Kind = CommitKindCreateAndAdd
		submission.ClientDataSetID = copyBigIntPtr(clientDataSetID)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if req.onSubmitting != nil {
		req.onSubmitting(copyCommitSubmission(submission))
	}
	if ref != nil {
		added, err := c.client.AddPieces(ctx, ref.dataSetID, pieces, extraData)
		if err != nil {
			return nil, commitSubmissionError(submission, fmt.Errorf("%s: add pieces: %w", op, err))
		}
		if added == nil {
			return nil, newCommitRecoveryError(submission, errors.New(op+": add pieces returned nil result"))
		}
		submission.TransactionID = added.TxHash.Hex()
		submission.StatusURL = added.StatusURL
	} else {
		created, err := c.client.CreateDataSetAndAddPieces(ctx, c.recordKeeper, pieces, extraData)
		if err != nil {
			return nil, commitSubmissionError(submission, fmt.Errorf("%s: create and add pieces: %w", op, err))
		}
		if created == nil {
			return nil, newCommitRecoveryError(submission, errors.New(op+": create and add pieces returned nil result"))
		}
		submission.TransactionID = created.TxHash.Hex()
		submission.StatusURL = created.StatusURL
	}

	validated, err := c.validateCommitSubmission(op, ref, submission)
	if err != nil {
		submission.TransactionID = ""
		submission.StatusURL = ""
		return nil, newCommitRecoveryError(submission, err)
	}
	if req.OnSubmitted != nil {
		req.OnSubmitted(copyCommitSubmission(validated))
	}
	out := copyCommitSubmission(validated)
	return &out, nil
}

func validateCommitRequest(op string, req CommitRequest) ([]cid.Cid, error) {
	return validateCommitPieces(op, req.Pieces)
}

func validateCommitPieces(op string, pieces []PieceInput) ([]cid.Cid, error) {
	if len(pieces) == 0 {
		return nil, fmt.Errorf("%s: %w: no pieces provided", op, ErrInvalidArgument)
	}
	pieceCIDs := make([]cid.Cid, len(pieces))
	for i, piece := range pieces {
		pieceCIDs[i] = piece.PieceCID
	}
	if err := validateCommitPieceCIDs(op, pieceCIDs); err != nil {
		return nil, err
	}
	for i, pieceCID := range pieceCIDs {
		if err := validateUploadPieceCID(op, i, pieceCID); err != nil {
			return nil, err
		}
	}
	return pieceCIDs, nil
}

// validateUploadPieceCID requires a PieceCIDv2 whose encoded raw size is within
// the provider upload bounds; providers reject other pieces for add and pull.
func validateUploadPieceCID(op string, index int, pieceCID cid.Cid) error {
	info, err := piece.ParseV2(pieceCID)
	if err != nil {
		return fmt.Errorf("%s: %w: pieceCID at index %d: %w", op, ErrInvalidArgument, index, err)
	}
	if info.RawSize < chain.MinUploadSize || info.RawSize > chain.MaxUploadSize {
		return fmt.Errorf(
			"%s: %w: pieceCID at index %d has raw size %d, want %d to %d bytes",
			op, ErrInvalidArgument, index, info.RawSize, chain.MinUploadSize, uint64(chain.MaxUploadSize),
		)
	}
	return nil
}

func validateCommitPieceCIDs(op string, pieceCIDs []cid.Cid) error {
	seen := make(map[string]int, len(pieceCIDs))
	for i, pieceCID := range pieceCIDs {
		if !pieceCID.Defined() {
			return fmt.Errorf("%s: %w: undefined pieceCID at index %d", op, ErrInvalidArgument, i)
		}
		key := canonicalCommitPieceCIDKey(pieceCID)
		if first, ok := seen[key]; ok {
			return fmt.Errorf("%s: %w: duplicate pieceCID at indexes %d and %d", op, ErrInvalidArgument, first, i)
		}
		seen[key] = i
	}
	return nil
}

func decodeCreateAndAddAuthorization(op string, extraData []byte, withCDN bool, mode ReadMode) ([]any, error) {
	outer, err := createAndAddArgs.Unpack(extraData)
	if err != nil || len(outer) != 2 {
		return nil, fmt.Errorf("%s: %w: invalid create-and-add extraData", op, ErrInvalidArgument)
	}
	createPayload, createOK := outer[0].([]byte)
	addPayload, addOK := outer[1].([]byte)
	if !createOK || !addOK || len(createPayload) < 160 {
		return nil, fmt.Errorf("%s: %w: invalid create-and-add extraData", op, ErrInvalidArgument)
	}
	// FWSS uses the metadata keys offset to distinguish the two ABI heads.
	args := createDataSetArgs
	switch [32]byte(createPayload[64:96]) {
	case [32]byte{31: 160}:
	case [32]byte{31: 192}:
		args = createDataSetWithTermsArgs
	default:
		return nil, fmt.Errorf("%s: %w: unsupported create-dataset extraData format", op, ErrInvalidArgument)
	}
	createValues, err := args.Unpack(createPayload)
	if err != nil || len(createValues) != len(args) {
		return nil, fmt.Errorf("%s: %w: invalid create-dataset extraData", op, ErrInvalidArgument)
	}
	if len(createValues) == 6 && createValues[5] != ([32]byte{}) {
		return nil, fmt.Errorf("%s: %w", op, ErrUnsupportedStorageTerms)
	}
	keys, keysOK := createValues[2].([]string)
	values, valuesOK := createValues[3].([]string)
	if !keysOK || !valuesOK || len(keys) != len(values) {
		return nil, fmt.Errorf("%s: %w: invalid create-dataset metadata", op, ErrInvalidArgument)
	}
	var hasCDN, hasRead bool
	var read string
	for i, key := range keys {
		switch key {
		case cdnMetadataKey:
			if hasCDN || values[i] != "" {
				return nil, fmt.Errorf("%s: %w: invalid withCDN marker in extraData", op, ErrInvalidArgument)
			}
			hasCDN = true
		case readMetadataKey:
			if hasRead {
				return nil, fmt.Errorf("%s: %w: duplicate read key in extraData", op, ErrInvalidArgument)
			}
			hasRead = true
			read = values[i]
		}
	}
	if hasCDN != withCDN {
		return nil, fmt.Errorf("%s: %w: create-and-add CDN setting does not match context", op, ErrInvalidArgument)
	}
	signedMode, err := parseReadMode(read)
	if err != nil {
		return nil, fmt.Errorf("%s: read mode in extraData: %w", op, err)
	}
	if signedMode != mode {
		return nil, fmt.Errorf("%s: %w: create-and-add read mode does not match context", op, ErrInvalidArgument)
	}
	if _, err := addPiecesArgs.Unpack(addPayload); err != nil {
		return nil, fmt.Errorf("%s: %w: invalid add-pieces extraData", op, ErrInvalidArgument)
	}
	return createValues, nil
}

func decodeCreateAndAddIdentity(op string, extraData []byte, payer common.Address, withCDN bool, mode ReadMode) (*types.BigInt, error) {
	createValues, err := decodeCreateAndAddAuthorization(op, extraData, withCDN, mode)
	if err != nil {
		return nil, err
	}
	signedPayer, ok := createValues[0].(common.Address)
	if !ok || signedPayer != payer {
		return nil, fmt.Errorf("%s: %w: create-and-add payer does not match context identity", op, ErrInvalidArgument)
	}
	rawClientDataSetID, ok := createValues[1].(*big.Int)
	if !ok || rawClientDataSetID == nil {
		return nil, fmt.Errorf("%s: %w: invalid clientDataSetID in extraData", op, ErrInvalidArgument)
	}
	clientDataSetID, err := types.BigIntFromBig(rawClientDataSetID)
	if err != nil {
		return nil, fmt.Errorf("%s: %w: invalid clientDataSetID in extraData", op, ErrInvalidArgument)
	}
	return copyBigIntPtr(&clientDataSetID), nil
}

// decodeAddPiecesNonce returns the add-pieces nonce signed into extraData. It
// returns nil for a payload that does not decode; such a payload can only be
// caller-supplied, and the provider or contract decides whether it is valid.
func decodeAddPiecesNonce(createAndAdd bool, extraData []byte) *types.BigInt {
	addPayload := extraData
	if createAndAdd {
		outer, err := createAndAddArgs.Unpack(extraData)
		if err != nil || len(outer) != 2 {
			return nil
		}
		payload, ok := outer[1].([]byte)
		if !ok {
			return nil
		}
		addPayload = payload
	}
	values, err := addPiecesArgs.Unpack(addPayload)
	if err != nil || len(values) == 0 {
		return nil
	}
	raw, ok := values[0].(*big.Int)
	if !ok || raw == nil {
		return nil
	}
	nonce, err := types.BigIntFromBig(raw)
	if err != nil {
		return nil
	}
	return &nonce
}

func (c *contextCore) getCommitStatus(
	ctx context.Context,
	op string,
	ref *DataSetRef,
	statusURL string,
	clientDataSetID types.BigInt,
	opts []CommitStatusOption,
) (*CommitStatus, error) {
	if err := validateRecoveryStatusURL(op, c.provider.ServiceURL, statusURL); err != nil {
		return nil, err
	}
	check, ok, err := resumeChainCheck(op, statusURL, opts)
	if err != nil {
		return nil, err
	}
	if !ok || !c.canCheckCommitRecord() {
		obs, err := c.getValidatedCommitStatus(ctx, op, ref, statusURL, clientDataSetID)
		if err != nil {
			return nil, err
		}
		if !ok {
			return obs.status, nil
		}
		return requireConfirmedPieceCount(op, obs.status, check.pieceCount)
	}

	state := commitReconciliation{check: check}
	return c.readCommitRound(ctx, op, ref, statusURL, clientDataSetID, &state, false)
}

// canCheckCommitRecord reports whether this context can read the on-chain
// add-pieces record: the record is keyed by the payer.
func (c *contextCore) canCheckCommitRecord() bool {
	return c.dataSetReader != nil && c.payer != (common.Address{})
}

// commitRoundTimeout bounds one provider status query or chain read, so a
// stalled provider or RPC delays the other by at most this timeout. With a
// deadline on ctx, it is at most half the remaining time.
func (c *contextCore) commitRoundTimeout(ctx context.Context) time.Duration {
	timeout := c.commitStatusRound
	if timeout <= 0 {
		timeout = commitStatusRoundTimeout
	}
	if deadline, ok := ctx.Deadline(); ok {
		if half := time.Until(deadline) / 2; half < timeout {
			timeout = half
		}
	}
	return timeout
}

// A confirmed creation can precede the add status or survive an add query failure.
type commitObservation struct {
	status   *CommitStatus
	creation *pdp.CreateDataSetStatus
	reorged  bool
}

// queryCommitStatus reads the provider status once, including its retries,
// within one round. expired reports a query that failed because the round ran
// out of time while ctx was still live.
func (c *contextCore) queryCommitStatus(
	ctx context.Context,
	op string,
	ref *DataSetRef,
	statusURL string,
	clientDataSetID types.BigInt,
) (obs commitObservation, expired bool, err error) {
	roundCtx, cancel := context.WithTimeout(ctx, c.commitRoundTimeout(ctx))
	defer cancel()
	obs, err = c.getValidatedCommitStatus(roundCtx, op, ref, statusURL, clientDataSetID)
	expired = errors.Is(err, context.DeadlineExceeded) && roundCtx.Err() != nil && ctx.Err() == nil
	return obs, expired, err
}

// commitRoundSP is one provider status reading in a wait that can confirm from
// the on-chain record.
type commitRoundSP uint8

const (
	commitSPPending commitRoundSP = iota
	commitSPConfirmed
	commitSPRejected
	commitSPQueryError
)

// commitRoundChain is the on-chain record of the submission's add-pieces
// nonce, as checked against the context.
type commitRoundChain uint8

const (
	commitChainNotRead commitRoundChain = iota
	commitChainMatch
	commitChainNone
	commitChainUnreadable
	// commitChainNoReader means the reader is closed or uninitialized and will
	// not read the record again.
	commitChainNoReader
	commitChainConflict
)

type commitRoundAction uint8

const (
	commitActionWait commitRoundAction = iota
	commitActionReturnSP
	commitActionReturnChain
	commitActionReject
	commitActionConflict
	// commitActionStatusError ends the wait with the last query error.
	commitActionStatusError
)

func commitRoundFromStatus(op string, status *CommitStatus, statusErr error) (commitRoundSP, error) {
	if statusErr != nil {
		return commitSPQueryError, nil
	}
	switch status.State {
	case CommitStateConfirmed:
		return commitSPConfirmed, nil
	case CommitStateRejected:
		return commitSPRejected, nil
	case CommitStatePending:
		return commitSPPending, nil
	default:
		return commitSPPending, invalidCommitStatusf(op, "unknown commit state %q", status.State)
	}
}

// A confirmed single piece needs no chain read. A batch needs a matching
// record. Pending provider status keeps the wait open for the confirmed hash.
func decideCommitRound(sp commitRoundSP, chain commitRoundChain) commitRoundAction {
	if sp == commitSPConfirmed && (chain == commitChainNotRead || chain == commitChainMatch) {
		return commitActionReturnSP
	}
	switch chain {
	case commitChainConflict:
		return commitActionConflict
	case commitChainMatch:
		if sp != commitSPPending {
			return commitActionReturnChain
		}
	case commitChainNoReader:
		if sp == commitSPQueryError {
			return commitActionStatusError
		}
	}
	if sp == commitSPRejected {
		return commitActionReject
	}
	return commitActionWait
}

// checkCommitRecord reads the nonce record and verifies the create target
// when it differs from the last match.
func (c *contextCore) checkCommitRecord(
	ctx context.Context,
	op string,
	ref *DataSetRef,
	clientDataSetID types.BigInt,
	state *commitReconciliation,
) (commitRoundChain, *CommitStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, c.commitRoundTimeout(ctx))
	defer cancel()
	check := state.check
	added, err := c.dataSetReader.FindAddedPiecesByNonce(ctx, c.payer, check.nonce, check.pieceCount)
	if err != nil {
		return c.commitLookupError(op, err)
	}
	if added == nil || len(added.PieceIDs) != check.pieceCount {
		err = errors.New("reader returned an incomplete record")
		return c.commitRecordReadFailed(op, err), nil, err
	}

	if ref != nil {
		if !added.DataSetID.Equal(ref.DataSetID()) {
			return commitChainConflict, nil, fmt.Errorf(
				"%s: %w: add-pieces nonce is recorded for data set %s, not %s",
				op,
				ErrDataSetCorrelationConflict,
				added.DataSetID.String(),
				ref.DataSetID().String(),
			)
		}
		return commitChainMatch, &CommitStatus{
			Kind:          CommitKindAddPieces,
			State:         CommitStateConfirmed,
			TransactionID: check.transactionID,
			DataSet:       copyDataSetRefPtr(ref),
			PieceIDs:      copyBigInts(added.PieceIDs),
		}, nil
	}

	var mismatch string
	if state.matched == nil || !state.matched.DataSet.DataSetID().Equal(added.DataSetID) {
		// Cancellation during verification must not return a superseded record.
		state.matched = nil
		info, err := c.dataSetReader.GetDataSet(ctx, added.DataSetID)
		if err != nil || info == nil {
			if err == nil {
				err = errors.New("reader returned no data-set record")
			}
			return c.commitRecordReadFailed(op, err), nil, err
		}
		mismatch = c.dataSetIdentityMismatch(info, clientDataSetID)
		if mismatch == "" && !info.DataSetID.Equal(added.DataSetID) {
			mismatch = fmt.Sprintf("record dataSetID %s does not match nonce record %s", info.DataSetID.String(), added.DataSetID.String())
		}
		if mismatch != "" {
			repeated, err := c.commitRecordRepeats(ctx, check, added, info)
			if err != nil {
				return c.commitLookupError(op, err)
			}
			if !repeated {
				return commitChainNone, nil, nil
			}
		}
	}
	dataSet, err := NewDataSetRef(c.provider.ID, added.DataSetID, clientDataSetID)
	if mismatch == "" && err != nil {
		mismatch = "invalid recorded data set"
	}
	if mismatch != "" {
		return commitChainConflict, nil, fmt.Errorf("%s: %w: %s", op, ErrDataSetCorrelationConflict, mismatch)
	}
	return commitChainMatch, &CommitStatus{
		Kind:          CommitKindCreateAndAdd,
		State:         CommitStateConfirmed,
		TransactionID: check.transactionID,
		DataSet:       &dataSet,
		PieceIDs:      copyBigInts(added.PieceIDs),
	}, nil
}

// commitRecordRepeats reads the nonce record and the data set it names again
// and reports whether they repeat the first reading. Separate reads can see
// different chain heads, so a data set that does not match the context is a
// conflict only when a second reading agrees.
func (c *contextCore) commitRecordRepeats(
	ctx context.Context,
	check commitChainCheck,
	record *warmstorage.AddedPieces,
	first *warmstorage.DataSetInfo,
) (bool, error) {
	added, err := c.dataSetReader.FindAddedPiecesByNonce(ctx, c.payer, check.nonce, check.pieceCount)
	if err != nil || added == nil || !added.DataSetID.Equal(record.DataSetID) ||
		!slices.EqualFunc(added.PieceIDs, record.PieceIDs, types.BigInt.Equal) {
		return false, err
	}
	current, err := c.dataSetReader.GetDataSet(ctx, record.DataSetID)
	return err == nil && sameRecoveryCorrelation(first, current), err
}

func (c *contextCore) commitLookupError(op string, err error) (commitRoundChain, *CommitStatus, error) {
	switch {
	case errors.Is(err, warmstorage.ErrNotFound):
		return commitChainNone, nil, nil
	case errors.Is(err, ErrDataSetCorrelationConflict):
		return commitChainConflict, nil, fmt.Errorf("%s: %w", op, err)
	default:
		return c.commitRecordReadFailed(op, err), nil, err
	}
}

// commitRecordReadFailed logs a failed record read and classifies it: a closed
// or uninitialized reader cannot read the record again.
func (c *contextCore) commitRecordReadFailed(op string, err error) commitRoundChain {
	c.logCommitRecordUnavailable(op, err)
	if commitReaderUnavailable(err) {
		return commitChainNoReader
	}
	return commitChainUnreadable
}

func commitReaderUnavailable(err error) bool {
	return errors.Is(err, warmstorage.ErrClosed) || errors.Is(err, warmstorage.ErrUninitialized)
}

func (c *contextCore) logCommitRecordUnavailable(op string, err error) {
	if c.logger == nil {
		return
	}
	c.logger.Debug(op+": on-chain commit record unavailable",
		"providerId", c.provider.ID.String(), "error", err)
}

func commitStatusKind(ref *DataSetRef) CommitKind {
	if ref == nil {
		return CommitKindCreateAndAdd
	}
	return CommitKindAddPieces
}

// commitWaitStoppedError retains the last query failure when a wait expires.
type commitWaitStoppedError struct {
	ctxErr     error
	lastStatus error
}

func (e *commitWaitStoppedError) Error() string {
	return fmt.Sprintf("%v; last status error: %v", e.ctxErr, e.lastStatus)
}

// Unwrap matches both the context error and the last status error.
func (e *commitWaitStoppedError) Unwrap() []error {
	return []error{e.ctxErr, e.lastStatus}
}

func (c *contextCore) getValidatedCommitStatus(
	ctx context.Context,
	op string,
	ref *DataSetRef,
	statusURL string,
	clientDataSetID types.BigInt,
) (commitObservation, error) {
	if ref != nil {
		return c.getAddPiecesCommitStatus(ctx, op, *ref, statusURL)
	}
	return c.getCreateAndAddCommitStatus(ctx, op, statusURL, clientDataSetID)
}

type confirmedTargetMismatchError struct {
	txHash common.Hash
	count  int
}

func (*confirmedTargetMismatchError) Error() string {
	return "confirmed dataSetID does not match context"
}

func (*confirmedTargetMismatchError) Unwrap() error { return pdp.ErrInvalidStatus }

func (c *contextCore) getAddPiecesCommitStatus(
	ctx context.Context,
	op string,
	ref DataSetRef,
	statusURL string,
) (commitObservation, error) {
	snapshot, err := c.client.GetAddPiecesStatus(ctx, statusURL)
	rejected := errors.Is(err, pdp.ErrTxRejected)
	if err != nil && !rejected {
		return commitObservation{}, wrapRecoveryStatusError(op, "get add-pieces status", err)
	}
	if snapshot == nil {
		return commitObservation{}, invalidCommitStatusf(op, "nil add-pieces status")
	}
	if snapshot.TxHash == (common.Hash{}) {
		return commitObservation{}, invalidCommitStatusf(op, "zero transactionID")
	}
	if !rejected && snapshot.PiecesAdded && (snapshot.PieceCount <= 0 || snapshot.PieceCount != len(snapshot.ConfirmedPieceIDs)) {
		return commitObservation{}, invalidCommitStatusf(op, "confirmed piece counts differ")
	}
	if exceedsLegacyBatchLimit(&ref, c.legacyPieceStorageIDLimit, snapshot.PieceCount) {
		return commitObservation{}, fmt.Errorf("%s: %w: %w: got %d, max %d", op, pdp.ErrInvalidStatus, pdp.ErrTooManyPieces, snapshot.PieceCount, pdp.MaxLegacyAddPiecesBatchSize)
	}
	if !snapshot.DataSetID.Equal(ref.DataSetID()) {
		if !rejected && snapshot.PiecesAdded && !snapshot.DataSetID.IsZero() {
			return commitObservation{}, fmt.Errorf("%s: %w", op, &confirmedTargetMismatchError{snapshot.TxHash, snapshot.PieceCount})
		}
		return commitObservation{}, invalidCommitStatusf(op, "dataSetID does not match context")
	}

	state := CommitStatePending
	if rejected {
		state = CommitStateRejected
	} else if snapshot.PiecesAdded {
		state = CommitStateConfirmed
	}
	status := &CommitStatus{
		Kind:                   CommitKindAddPieces,
		State:                  state,
		TransactionID:          snapshot.TxHash.Hex(),
		ConfirmedTransactionID: optionalHashString(snapshot.ConfirmedTxHash),
		DataSet:                copyDataSetRefPtr(&ref),
	}
	if state == CommitStateConfirmed {
		status.PieceIDs = copyBigInts(snapshot.ConfirmedPieceIDs)
	}
	return commitObservation{status: status, reorged: snapshot.TxStatus == "reorged"}, nil
}

func (c *contextCore) getCreateAndAddCommitStatus(
	ctx context.Context,
	op string,
	statusURL string,
	clientDataSetID types.BigInt,
) (commitObservation, error) {
	snapshot, err := c.client.GetCreateDataSetAndAddPiecesStatus(ctx, statusURL)
	var obs commitObservation
	if snapshot != nil && snapshot.Create != nil {
		create := snapshot.Create
		if create.TxStatus == "confirmed" && create.OK != nil && *create.OK &&
			create.DataSetCreated && create.DataSetID != nil && !create.DataSetID.IsZero() {
			obs.creation = create
		}
	}
	rejected := errors.Is(err, pdp.ErrTxRejected)
	if err != nil && !rejected {
		return obs, wrapRecoveryStatusError(op, "get create-and-add status", err)
	}
	if snapshot == nil || snapshot.Create == nil {
		return commitObservation{}, invalidCommitStatusf(op, "nil create status")
	}
	if snapshot.Create.CreateMessageHash == (common.Hash{}) {
		return commitObservation{}, invalidCommitStatusf(op, "zero transactionID")
	}

	confirmedHash := snapshot.Create.ConfirmedTxHash
	if snapshot.Add != nil {
		if snapshot.Add.TxHash != snapshot.Create.CreateMessageHash {
			return commitObservation{}, invalidCommitStatusf(op, "create and add transactionIDs differ")
		}
		if snapshot.Create.DataSetID == nil || !snapshot.Add.DataSetID.Equal(*snapshot.Create.DataSetID) {
			return commitObservation{}, invalidCommitStatusf(op, "create and add dataSetIds differ")
		}
		if confirmedHash != (common.Hash{}) && snapshot.Add.ConfirmedTxHash != (common.Hash{}) && confirmedHash != snapshot.Add.ConfirmedTxHash {
			return commitObservation{}, invalidCommitStatusf(op, "create and add confirmed transactionIDs differ")
		}
		if snapshot.Add.ConfirmedTxHash != (common.Hash{}) {
			confirmedHash = snapshot.Add.ConfirmedTxHash
		}
		if !rejected && snapshot.Add.PiecesAdded &&
			(snapshot.Add.PieceCount <= 0 || snapshot.Add.PieceCount != len(snapshot.Add.ConfirmedPieceIDs)) {
			return commitObservation{}, invalidCommitStatusf(op, "confirmed piece counts differ")
		}
	}

	state := CommitStatePending
	if rejected {
		state = CommitStateRejected
	} else if snapshot.Add != nil && snapshot.Add.PiecesAdded {
		state = CommitStateConfirmed
	}
	status := &CommitStatus{
		Kind:                   CommitKindCreateAndAdd,
		State:                  state,
		TransactionID:          snapshot.Create.CreateMessageHash.Hex(),
		ConfirmedTransactionID: optionalHashString(confirmedHash),
	}
	if state == CommitStateConfirmed {
		dataSet, err := NewDataSetRef(
			c.provider.ID,
			*snapshot.Create.DataSetID,
			clientDataSetID,
		)
		if err != nil {
			return commitObservation{}, invalidCommitStatusf(op, "invalid confirmed data-set identity")
		}
		status.DataSet = &dataSet
		status.PieceIDs = copyBigInts(snapshot.Add.ConfirmedPieceIDs)
	}
	obs.status = status
	obs.reorged = snapshot.Create.TxStatus == "reorged" || (snapshot.Add != nil && snapshot.Add.TxStatus == "reorged")
	return obs, nil
}

func (c *contextCore) waitForCommit(
	ctx context.Context,
	op string,
	ref *DataSetRef,
	statusURL string,
	clientDataSetID types.BigInt,
	opts []CommitStatusOption,
) (*CommitResult, error) {
	if err := validateRecoveryStatusURL(op, c.provider.ServiceURL, statusURL); err != nil {
		return nil, err
	}
	check, ok, err := resumeChainCheck(op, statusURL, opts)
	if err != nil {
		return nil, err
	}
	if !ok {
		return c.waitForValidatedCommit(ctx, op, ref, statusURL, clientDataSetID, nil)
	}
	result, err := c.waitForValidatedCommit(ctx, op, ref, statusURL, clientDataSetID, &check)
	if err != nil {
		return nil, err
	}
	if len(result.PieceIDs) != check.pieceCount {
		return nil, confirmedPieceCountError(op, len(result.PieceIDs), check.pieceCount)
	}
	return result, nil
}

func (c *contextCore) waitForValidatedCommit(
	ctx context.Context,
	op string,
	ref *DataSetRef,
	statusURL string,
	clientDataSetID types.BigInt,
	check *commitChainCheck,
) (*CommitResult, error) {
	if check == nil || !c.canCheckCommitRecord() {
		return c.pollProviderCommit(ctx, op, ref, statusURL, clientDataSetID)
	}
	status, err := c.reconcileCommit(ctx, op, ref, statusURL, clientDataSetID, *check)
	if err != nil {
		return nil, err
	}
	return commitResultFromStatus(op, status)
}

// pollProviderCommit waits on provider status alone.
func (c *contextCore) pollProviderCommit(
	ctx context.Context,
	op string,
	ref *DataSetRef,
	statusURL string,
	clientDataSetID types.BigInt,
) (*CommitResult, error) {
	for {
		obs, err := c.getValidatedCommitStatus(ctx, op, ref, statusURL, clientDataSetID)
		if err != nil {
			return nil, err
		}
		status := obs.status
		switch status.State {
		case CommitStateConfirmed:
			return commitResultFromStatus(op, status)
		case CommitStateRejected:
			return nil, newCommitRejectedError(c.provider.ID, *status)
		case CommitStatePending:
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(commitPollInterval):
			}
		default:
			return nil, invalidCommitStatusf(op, "unknown commit state %q", status.State)
		}
	}
}

// A batch keeps its target and piece IDs until a reorg, even if the
// provider withdraws its confirmation.
type commitReconciliation struct {
	check       commitChainCheck
	dataSetID   *types.BigInt
	pieceIDs    []types.BigInt
	confirmed   *CommitStatus
	matched     *CommitStatus
	providerErr error
	recordErr   error
}

func (s *commitReconciliation) observeBatch(op string, obs commitObservation) error {
	if obs.reorged {
		s.dataSetID, s.pieceIDs = nil, nil
		s.confirmed, s.matched = nil, nil
		return nil
	}
	if status := obs.status; status != nil && status.State == CommitStateConfirmed {
		if !s.matchesAssignment(status) {
			return fmt.Errorf("%s: %w: provider changed the confirmed batch", op, ErrDataSetCorrelationConflict)
		}
		s.dataSetID = &status.DataSet.dataSetID
		s.pieceIDs = status.PieceIDs
		s.confirmed = status
		return nil
	}
	if obs.status != nil {
		s.confirmed = nil
	}

	create := obs.creation
	if create == nil || create.CreateMessageHash.Hex() != s.check.transactionID {
		return nil
	}
	if s.dataSetID != nil && !s.dataSetID.Equal(*create.DataSetID) {
		return fmt.Errorf("%s: %w: provider changed the created data set", op, ErrDataSetCorrelationConflict)
	}
	s.dataSetID = copyBigIntPtr(create.DataSetID)
	if s.matched != nil && !s.matchesAssignment(s.matched) {
		s.matched = nil
	}
	if s.confirmed != nil && create.ConfirmedTxHash != (common.Hash{}) &&
		create.ConfirmedTxHash.Hex() != s.confirmed.ConfirmedTransactionID {
		s.confirmed = nil
	}
	return nil
}

func (s *commitReconciliation) matchesAssignment(status *CommitStatus) bool {
	return (s.dataSetID == nil || s.dataSetID.Equal(status.DataSet.dataSetID)) &&
		(s.pieceIDs == nil || slices.EqualFunc(s.pieceIDs, status.PieceIDs, types.BigInt.Equal))
}

func (s *commitReconciliation) observeRecord(op string, chain commitRoundChain, record *CommitStatus) error {
	if chain != commitChainMatch {
		if s.check.pieceCount > 1 || chain == commitChainNone {
			s.matched = nil
		}
		return nil
	}
	if !s.matchesAssignment(record) {
		return fmt.Errorf("%s: %w: provider batch differs from add-pieces record", op, ErrDataSetCorrelationConflict)
	}
	s.matched = record
	return nil
}

func (c *contextCore) readCommitRound(
	ctx context.Context,
	op string,
	ref *DataSetRef,
	statusURL string,
	clientDataSetID types.BigInt,
	state *commitReconciliation,
	wait bool,
) (*CommitStatus, error) {
	obs, expired, statusErr := c.queryCommitStatus(ctx, op, ref, statusURL, clientDataSetID)
	batch := state.check.pieceCount > 1
	if statusErr != nil {
		if !wait && ctx.Err() != nil {
			return nil, errors.Join(ctx.Err(), statusErr)
		}
		if mismatch, ok := errors.AsType[*confirmedTargetMismatchError](statusErr); ok && batch &&
			mismatch.count == state.check.pieceCount && mismatch.txHash.Hex() == state.check.transactionID {
			chain, _, err := c.checkCommitRecord(ctx, op, ref, clientDataSetID, state)
			if chain == commitChainMatch {
				err = ErrDataSetCorrelationConflict
			}
			return nil, errors.Join(statusErr, err)
		}
		if errors.Is(statusErr, ErrInvalidArgument) || errors.Is(statusErr, pdp.ErrTooManyPieces) ||
			(batch && errors.Is(statusErr, pdp.ErrInvalidStatus)) {
			return nil, statusErr
		}
	}
	status := obs.status
	sp, err := commitRoundFromStatus(op, status, statusErr)
	if err != nil {
		return nil, err
	}
	if sp == commitSPConfirmed {
		if _, err := requireConfirmedPieceCount(op, status, state.check.pieceCount); err != nil {
			return nil, err
		}
	}
	if !wait && sp == commitSPPending {
		return status, nil
	}
	if batch {
		if err := state.observeBatch(op, obs); err != nil {
			return nil, errors.Join(err, statusErr)
		}
	}
	if wait && statusErr != nil && ctx.Err() != nil {
		return state.stopped(ctx)
	}
	if !expired || state.providerErr == nil {
		state.providerErr = statusErr
	}
	chain := commitChainNotRead
	var readErr error
	if batch || sp != commitSPConfirmed {
		var record *CommitStatus
		chain, record, readErr = c.checkCommitRecord(ctx, op, ref, clientDataSetID, state)
		if wait && sp != commitSPRejected && chain == commitChainUnreadable &&
			ctx.Err() != nil && isContextError(readErr) {
			return state.stopped(ctx)
		}
		if err := state.observeRecord(op, chain, record); err != nil {
			return nil, err
		}
	}
	if batch && sp != commitSPRejected && chain != commitChainConflict {
		if state.recordErr == nil || !errors.Is(readErr, context.DeadlineExceeded) {
			state.recordErr = readErr
		}
		if readErr != nil && (chain == commitChainNoReader || !wait) {
			return nil, errors.Join(state.providerErr, fmt.Errorf("%s: read commit record: %w", op, readErr))
		}
	}
	if state.confirmed != nil && sp == commitSPQueryError {
		status, sp = state.confirmed, commitSPConfirmed
	}
	switch decideCommitRound(sp, chain) {
	case commitActionConflict:
		return nil, readErr
	case commitActionReturnSP:
		return status, nil
	case commitActionReturnChain:
		return state.matched, nil
	case commitActionReject:
		return status, nil
	case commitActionStatusError:
		if state.matched != nil {
			return state.matched, nil
		}
		return nil, state.providerErr
	}
	if !wait && statusErr != nil {
		return nil, statusErr
	}
	return &CommitStatus{
		Kind: commitStatusKind(ref), State: CommitStatePending,
		TransactionID: state.check.transactionID, DataSet: copyDataSetRefPtr(ref),
	}, nil
}

func (c *contextCore) reconcileCommit(
	ctx context.Context,
	op string,
	ref *DataSetRef,
	statusURL string,
	clientDataSetID types.BigInt,
	check commitChainCheck,
) (*CommitStatus, error) {
	state := commitReconciliation{check: check}
	for {
		status, err := c.readCommitRound(ctx, op, ref, statusURL, clientDataSetID, &state, true)
		if err != nil {
			return nil, err
		}
		switch status.State {
		case CommitStateConfirmed:
			return status, nil
		case CommitStateRejected:
			return nil, newCommitRejectedError(c.provider.ID, *status)
		}
		select {
		case <-ctx.Done():
			return state.stopped(ctx)
		case <-time.After(commitPollInterval):
		}
	}
}

func (s *commitReconciliation) stopped(ctx context.Context) (*CommitStatus, error) {
	if s.matched != nil && s.confirmed == nil {
		return s.matched, nil
	}
	lastStatusErr := s.providerErr
	if s.recordErr != nil {
		lastStatusErr = errors.Join(lastStatusErr, s.recordErr)
	}
	if lastStatusErr == nil {
		return nil, ctx.Err()
	}
	return nil, &commitWaitStoppedError{ctxErr: ctx.Err(), lastStatus: lastStatusErr}
}

func commitResultFromStatus(op string, status *CommitStatus) (*CommitResult, error) {
	if status.DataSet == nil {
		return nil, invalidCommitStatusf(op, "confirmed commit is missing data-set identity")
	}
	return &CommitResult{
		TransactionID:          status.TransactionID,
		ConfirmedTransactionID: status.ConfirmedTransactionID,
		DataSet:                copyDataSetRef(*status.DataSet),
		PieceIDs:               copyBigInts(status.PieceIDs),
		IsNewDataSet:           status.Kind == CommitKindCreateAndAdd,
	}, nil
}

// waitForSubmission waits for a submission this context made. sdkSigned
// reports that the SDK signed its extraData. Only such a submission is
// confirmed from its on-chain record: the SDK draws a random nonce, while a
// caller-signed nonce may also have signed another submission.
func (c *contextCore) waitForSubmission(
	ctx context.Context,
	op string,
	ref *DataSetRef,
	submission CommitSubmission,
	sdkSigned bool,
) (*CommitResult, error) {
	validated, err := c.validateCommitSubmission(op, ref, submission)
	if err != nil {
		return nil, err
	}
	var clientDataSetID types.BigInt
	if validated.ClientDataSetID != nil {
		clientDataSetID = *validated.ClientDataSetID
	}
	var check *commitChainCheck
	if sdkSigned && validated.Nonce != nil {
		check = &commitChainCheck{
			nonce:         *validated.Nonce,
			pieceCount:    len(validated.PieceCIDs),
			transactionID: validated.TransactionID,
		}
	}
	// validateCommitSubmission has already checked the status URL origin.
	result, err := c.waitForValidatedCommit(ctx, op, ref, validated.StatusURL, clientDataSetID, check)
	if err == nil && len(result.PieceIDs) != len(validated.PieceCIDs) {
		err = confirmedPieceCountError(op, len(result.PieceIDs), len(validated.PieceCIDs))
	}
	if err != nil && !errors.Is(err, pdp.ErrTxRejected) {
		return nil, newCommitRecoveryError(validated, err)
	}
	return result, err
}

// requireConfirmedPieceCount returns status unless it confirms a number of
// pieces other than pieceCount.
func requireConfirmedPieceCount(op string, status *CommitStatus, pieceCount int) (*CommitStatus, error) {
	if status.State == CommitStateConfirmed && len(status.PieceIDs) != pieceCount {
		return nil, confirmedPieceCountError(op, len(status.PieceIDs), pieceCount)
	}
	return status, nil
}

func confirmedPieceCountError(op string, got, want int) error {
	return invalidCommitStatusf(op, "confirmed piece ID count %d does not match submission count %d", got, want)
}

func (c *contextCore) validateCommitSubmission(
	op string,
	ref *DataSetRef,
	submission CommitSubmission,
) (CommitSubmission, error) {
	submission = copyCommitSubmission(submission)
	invalid := func(format string, args ...any) (CommitSubmission, error) {
		message := fmt.Sprintf(format, args...)
		return CommitSubmission{}, fmt.Errorf("%s: invalid provider submission: %s", op, message)
	}

	expectedKind := CommitKindCreateAndAdd
	if ref != nil {
		expectedKind = CommitKindAddPieces
	}
	if submission.Kind != expectedKind {
		return invalid("submission kind %q does not match context", submission.Kind)
	}
	if submission.ProviderID.IsZero() || !submission.ProviderID.Equal(c.provider.ID) {
		return invalid("submission provider does not match context")
	}
	if !common.IsHexHash(submission.TransactionID) || common.HexToHash(submission.TransactionID) == (common.Hash{}) {
		return invalid("invalid transactionID")
	}
	submission.TransactionID = common.HexToHash(submission.TransactionID).Hex()
	if err := validateProviderStatusURL(c.provider.ServiceURL, submission.StatusURL); err != nil {
		return CommitSubmission{}, fmt.Errorf("%s: %w", op, err)
	}
	if len(submission.PieceCIDs) == 0 {
		return invalid("pieceCIDs must not be empty")
	}
	if err := validateLegacyAddPiecesBatch(op, ref, c.legacyPieceStorageIDLimit, len(submission.PieceCIDs)); err != nil {
		return CommitSubmission{}, err
	}
	// Recovery has no extraData; the empty payload proves only a size lower bound.
	if err := validateAddPiecesMessageSize(op, submission.PieceCIDs, nil); err != nil {
		return CommitSubmission{}, err
	}
	if err := validateCommitPieceCIDs(op, submission.PieceCIDs); err != nil {
		return CommitSubmission{}, err
	}

	if ref != nil {
		if submission.DataSet == nil || !submission.DataSet.valid() || !submission.DataSet.Equal(*ref) {
			return invalid("submission data set does not match context")
		}
		if submission.ClientDataSetID != nil {
			return invalid("add-pieces submission must not contain clientDataSetID")
		}
		if submission.Identity != c.identity() {
			return invalid("submission identity does not match context")
		}
	} else {
		if submission.DataSet != nil {
			return invalid("create-and-add submission must not contain a data set")
		}
		if submission.ClientDataSetID == nil {
			return invalid("create-and-add submission is missing clientDataSetID")
		}
		if !identityComplete(submission.Identity) || submission.Identity != c.identity() {
			return invalid("submission identity does not match complete context identity")
		}
	}
	return submission, nil
}

func canonicalCommitPieceCIDKey(pieceCID cid.Cid) string {
	if info, err := piece.ParseV2(pieceCID); err == nil {
		return info.CIDv1.KeyString()
	}
	return pieceCID.KeyString()
}

func identityComplete(identity ContextIdentity) bool {
	return identity.Payer != (common.Address{}) &&
		identity.ChainID.IsValid() &&
		identity.RecordKeeper != (common.Address{})
}

func validateProviderStatusURL(serviceURL, statusURL string) error {
	base, baseErr := url.Parse(serviceURL)
	status, statusErr := url.Parse(statusURL)
	if baseErr != nil || statusErr != nil ||
		base == nil || status == nil ||
		!base.IsAbs() || !status.IsAbs() ||
		!validStatusScheme(base.Scheme) || !validStatusScheme(status.Scheme) ||
		base.Hostname() == "" || status.Hostname() == "" ||
		!strings.EqualFold(base.Scheme, status.Scheme) ||
		!strings.EqualFold(base.Hostname(), status.Hostname()) ||
		effectiveStatusPort(base) != effectiveStatusPort(status) {
		return fmt.Errorf(
			"%w: %w: provider status URL origin does not match service URL",
			pdp.ErrInvalidStatusURL,
			pdp.ErrStatusURLOrigin,
		)
	}
	return nil
}

func validateRecoveryStatusURL(op, serviceURL, statusURL string) error {
	if err := validateProviderStatusURL(serviceURL, statusURL); err != nil {
		return fmt.Errorf("%s: %w: %w", op, ErrInvalidArgument, err)
	}
	return nil
}

func wrapRecoveryStatusError(op, action string, err error) error {
	// The PDP client validates the original URL before issuing HTTP. An origin
	// error inside url.Error therefore comes from redirect handling.
	_, requestErr := errors.AsType[*url.Error](err)
	providerRedirect := requestErr && errors.Is(err, pdp.ErrStatusURLOrigin)
	if errors.Is(err, pdp.ErrInvalidStatusURL) && !providerRedirect {
		return fmt.Errorf("%s: %w: %s: %w", op, ErrInvalidArgument, action, err)
	}
	return fmt.Errorf("%s: %s: %w", op, action, err)
}

func validStatusScheme(scheme string) bool {
	return strings.EqualFold(scheme, "http") || strings.EqualFold(scheme, "https")
}

func effectiveStatusPort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	if strings.EqualFold(u.Scheme, "http") {
		return "80"
	}
	if strings.EqualFold(u.Scheme, "https") {
		return "443"
	}
	return ""
}

func invalidCommitStatusf(op, format string, args ...any) error {
	return fmt.Errorf("%s: %w: %s", op, pdp.ErrInvalidStatus, fmt.Sprintf(format, args...))
}

func optionalHashString(hash common.Hash) string {
	if hash == (common.Hash{}) {
		return ""
	}
	return hash.Hex()
}

func copyCommitSubmission(in CommitSubmission) CommitSubmission {
	out := in
	out.ProviderID = copyBigInt(in.ProviderID)
	out.DataSet = copyDataSetRefPtr(in.DataSet)
	out.ClientDataSetID = copyBigIntPtr(in.ClientDataSetID)
	out.PieceCIDs = append([]cid.Cid(nil), in.PieceCIDs...)
	out.Nonce = copyBigIntPtr(in.Nonce)
	return out
}

func copyCommitStatus(in CommitStatus) CommitStatus {
	out := in
	out.DataSet = copyDataSetRefPtr(in.DataSet)
	out.PieceIDs = copyBigInts(in.PieceIDs)
	return out
}

func copyDataSetRefPtr(in *DataSetRef) *DataSetRef {
	if in == nil {
		return nil
	}
	out := copyDataSetRef(*in)
	return &out
}

func copyBigInts(in []types.BigInt) []types.BigInt {
	if len(in) == 0 {
		return nil
	}
	out := make([]types.BigInt, len(in))
	for i := range in {
		out[i] = copyBigInt(in[i])
	}
	return out
}

func newCommitRejectedError(providerID types.BigInt, status CommitStatus) *CommitRejectedError {
	return &CommitRejectedError{
		ProviderID: copyBigInt(providerID),
		Status:     copyCommitStatus(status),
	}
}
