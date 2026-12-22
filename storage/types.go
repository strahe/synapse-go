package storage

import (
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ipfs/go-cid"

	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

// TerminateServiceSubmission identifies a termination for read-only recovery.
// Restore it with a client for the original chain and record keeper. Hashes
// identify transactions; Accepted records positive acknowledgement separately.
type TerminateServiceSubmission struct {
	DataSetID              types.BigInt `json:"dataSetId"`
	Direct                 bool         `json:"direct"`
	ProviderID             types.BigInt `json:"providerId"`
	Accepted               bool         `json:"accepted"`
	Queued                 bool         `json:"queued"`
	TransactionID          string       `json:"transactionId"`
	ConfirmedTransactionID string       `json:"confirmedTransactionId"`
}

// TerminateServiceStage identifies where a termination call failed. A wait
// failure does not establish that the original submission was acknowledged.
type TerminateServiceStage string

const (
	// TerminateServiceStagePrepare guarantees this submission did not send a
	// termination authorization or transaction. Preparation can perform reads.
	TerminateServiceStagePrepare TerminateServiceStage = "prepare"
	TerminateServiceStageSubmit  TerminateServiceStage = "submit"
	TerminateServiceStageWait    TerminateServiceStage = "wait"
)

// TerminateServiceWaitOptions configures read-only termination confirmation.
type TerminateServiceWaitOptions struct {
	// Timeout bounds observation, including provider resolution and any chain
	// reconciliation. A non-positive value selects five minutes.
	Timeout time.Duration
	// PollInterval applies only to provider-relayed status polling.
	PollInterval time.Duration
	// WriteOptions apply only to direct receipt waiting. Timeout overrides
	// WithWait, and WithOnSubmitted is ignored. WithConfirmations is preserved.
	WriteOptions []warmstorage.WriteOption
}

// CopyRole identifies the role a provider plays in a multi-copy upload.
type CopyRole string

const (
	// CopyRolePrimary is the provider that received the original store.
	CopyRolePrimary CopyRole = "primary"
	// CopyRoleSecondary is a provider that pulled data from the primary.
	CopyRoleSecondary CopyRole = "secondary"
)

// CopyStage identifies the pipeline stage at which a provider attempt failed.
type CopyStage string

const (
	CopyStageStore   CopyStage = "store"
	CopyStagePull    CopyStage = "pull"
	CopyStagePresign CopyStage = "presign"
	CopyStageCommit  CopyStage = "commit"
)

// PullStatus is the per-piece or overall status returned by a pull operation.
type PullStatus string

const (
	PullStatusPending    PullStatus = "pending"
	PullStatusInProgress PullStatus = "inProgress"
	PullStatusRetrying   PullStatus = "retrying"
	PullStatusComplete   PullStatus = "complete"
	PullStatusFailed     PullStatus = "failed"
)

// StoreOptions configures a single provider or data-set context Store call.
type StoreOptions struct {
	// PieceCID, when defined, is a pre-computed PieceCIDv2 of the payload.
	// When set, the client skips inline commP calculation; the server still
	// verifies the uploaded bytes match this value.
	PieceCID cid.Cid
	// OnProgress is invoked after each non-empty Read from the reader, with
	// the cumulative bytes sent so far. It may be nil. It can run on the HTTP
	// transport goroutine; a panic aborts the upload and is re-raised with the
	// same value on the goroutine that called Store. The PDP client logs the
	// original stack at Error level when it has a logger.
	OnProgress func(bytesUploaded int64)
}

// StoreResult is returned by a successful Store call.
type StoreResult struct {
	PieceCID cid.Cid // PieceCIDv2 of the stored data
	Size     int64   // raw (unpadded) byte count
}

// SubmittedPiece carries the piece identity reported by an OnPiecesAdded callback.
type SubmittedPiece struct {
	PieceCID cid.Cid
}

// ConfirmedPiece carries the on-chain identity reported by an OnPiecesConfirmed callback.
type ConfirmedPiece struct {
	PieceID  types.BigInt
	PieceCID cid.Cid
}

// PieceInput describes a single piece being committed on-chain. PieceCID must
// be a PieceCIDv2 whose raw size is between chain.MinUploadSize and
// chain.MaxUploadSize; other pieces return ErrInvalidArgument.
type PieceInput struct {
	PieceCID      cid.Cid
	PieceMetadata map[string]string // optional key-value metadata emitted in the FWSS PieceAdded event
}

// DataSetRef identifies one data set and the provider that owns it.
// ProviderID and DataSetID must be non-zero. ClientDataSetID is the
// caller-chosen uint256 used by EIP-712 authorization and may be zero.
type DataSetRef struct {
	providerID      types.BigInt
	dataSetID       types.BigInt
	clientDataSetID types.BigInt
}

// ContextIdentity identifies the account and chain configuration used by a
// storage context for signing and on-chain operations. Its JSON form uses
// strict lowerCamel field names.
type ContextIdentity struct {
	Payer        common.Address `json:"payer"`
	ChainID      types.ChainID  `json:"chainId"`
	RecordKeeper common.Address `json:"recordKeeper"`
}

// PullRequest asks a secondary provider to pull pieces from a primary.
type PullRequest struct {
	// Pieces must be PieceCIDv2 values whose raw sizes are between
	// chain.MinUploadSize and chain.MaxUploadSize.
	Pieces []cid.Cid
	From   func(cid.Cid) string // returns the HTTPS URL for a given piece CID
	// PullAuthorization approves the receiving provider and every source.
	// Leave nil for public sources, including copies into restricted data sets.
	// Authorized sources require a restricted destination.
	PullAuthorization AuthorizeFunc
	// ExtraData is the required EIP-712 signed payload authorising the pull,
	// usually from PresignForCommit. Oversized payloads are rejected before
	// submission.
	ExtraData []byte
	// OnProgress runs for each piece status in a valid provider response.
	// It may be nil. Direct Pull and SubmitPull calls do not recover callback
	// panics.
	OnProgress func(pieceCID cid.Cid, status PullStatus)
}

// PullPieceResult is the per-piece outcome within a PullResult.
type PullPieceResult struct {
	PieceCID cid.Cid
	Status   PullStatus
}

// PullResult is the aggregate outcome of a pull operation.
type PullResult struct {
	// Status is the provider's overall status. In a SubmitPull result, a
	// complete status does not guarantee that every piece completed; check
	// each entry in Pieces. Pull returns an error in that case.
	Status PullStatus
	// Pieces lists every piece status the provider reports.
	Pieces []PullPieceResult
}

// CreateAndAddRequest creates a data set for a provider and adds pieces to it.
type CreateAndAddRequest struct {
	Pieces []PieceInput
	// ExtraData is an EIP-712 signed create-and-add payload. Leave it nil to
	// let the ProviderContext sign the request. The payload must use default
	// storage terms and match the context's read mode. Include one empty
	// "withCDN" marker when CDN is enabled, or none when disabled.
	// The encoded add-pieces calldata must fit pdp.MaxAddPiecesMessageSize.
	ExtraData []byte
	// ClientDataSetID is the caller-owned uint256 used when creating the data
	// set. Nil generates a random ID. When ExtraData is set, the value must
	// match the ID embedded in its create payload.
	ClientDataSetID *types.BigInt
	// OnSubmitted is invoked with an independent runtime snapshot immediately
	// after the provider returns a valid handle, before confirmation. For restart
	// recovery, persist StatusURL and the original ClientDataSetID; Submission
	// recovery in the package docs says when to also keep the nonce. Do not
	// treat the complete CommitSubmission as a persistence schema. It may be
	// nil. Direct calls do not recover callback panics.
	OnSubmitted func(CommitSubmission)
}

// CommitRequest adds pieces to an existing data set.
type CommitRequest struct {
	Pieces []PieceInput
	// ExtraData is an EIP-712 signed add-pieces payload. Leave it nil to let the
	// DataSetContext sign the request. Payloads whose encoded add-pieces calldata
	// exceeds pdp.MaxAddPiecesMessageSize are rejected.
	ExtraData []byte
	// OnSubmitted is invoked with an independent runtime snapshot immediately
	// after the provider returns a valid handle, before confirmation. For restart
	// recovery, persist StatusURL together with the target DataSetRef;
	// Submission recovery in the package docs says when to also keep the nonce.
	// Do not treat the complete CommitSubmission as a persistence schema. It may
	// be nil. Direct calls do not recover callback panics.
	OnSubmitted func(CommitSubmission)
}

// CommitKind identifies whether a submission creates a data set or adds to an
// existing one.
type CommitKind string

const (
	// CommitKindCreateAndAdd creates a new data set and adds pieces to it.
	CommitKindCreateAndAdd CommitKind = "create-and-add"
	// CommitKindAddPieces adds pieces to an existing data set.
	CommitKindAddPieces CommitKind = "add-pieces"
)

// CommitState is the durable, provider-independent state of a submission.
type CommitState string

const (
	// CommitStatePending means provider processing or chain verification is incomplete.
	CommitStatePending CommitState = "pending"
	// CommitStateConfirmed means all submitted pieces were added successfully.
	CommitStateConfirmed CommitState = "confirmed"
	// CommitStateRejected means the transaction failed or was rejected.
	CommitStateRejected CommitState = "rejected"
)

// CommitSubmission describes one successful provider submission. It is a
// runtime result for callbacks and diagnostics, not a durable recovery record.
// Persist StatusURL to resume add-pieces. Create-and-add recovery also requires
// the original ClientDataSetID.
//
// Nonce is the add-pieces nonce signed into the request; see [WithCommitNonce].
// It is nil when a caller-supplied ExtraData payload does not decode.
type CommitSubmission struct {
	Kind            CommitKind      `json:"kind"`
	TransactionID   string          `json:"transactionId"`
	StatusURL       string          `json:"statusUrl"`
	ProviderID      types.BigInt    `json:"providerId"`
	Identity        ContextIdentity `json:"identity"`
	DataSet         *DataSetRef     `json:"dataSet"`
	ClientDataSetID *types.BigInt   `json:"clientDataSetId"`
	PieceCIDs       []cid.Cid       `json:"pieceCids"`
	Nonce           *types.BigInt   `json:"nonce"`
}

// CommitStatus is one logical status snapshot for a submission.
type CommitStatus struct {
	Kind                   CommitKind     `json:"kind"`
	State                  CommitState    `json:"state"`
	TransactionID          string         `json:"transactionId"`
	ConfirmedTransactionID string         `json:"confirmedTransactionId"`
	DataSet                *DataSetRef    `json:"dataSet"`
	PieceIDs               []types.BigInt `json:"pieceIds"`
}

// CommitResult is returned by a successful create-and-add or commit call.
type CommitResult struct {
	TransactionID          string         `json:"transactionId"`          // transaction hash from the provider submission
	ConfirmedTransactionID string         `json:"confirmedTransactionId"` // actual on-chain hash, when reported by the provider
	DataSet                DataSetRef     `json:"dataSet"`
	PieceIDs               []types.BigInt `json:"pieceIds"`
	IsNewDataSet           bool           `json:"isNewDataSet"` // true when a new data set was created by this commit
}

// CreateDataSetOptions configures [ProviderContext.CreateDataSet].
type CreateDataSetOptions struct {
	// ClientDataSetID is the caller-owned uint256 included in the create
	// authorization. Nil generates a random ID. Persist a caller-supplied value
	// before calling CreateDataSet when recovery from an ambiguous provider
	// response is required.
	ClientDataSetID *types.BigInt
	// OnSubmitted, if set, runs once after the SDK validates the provider's
	// transaction hash and status URL and before it waits for confirmation.
	OnSubmitted func(CreateDataSetSubmission)
}

// CreateDataSetSubmission describes a submitted create-dataset transaction. It
// is a runtime result for callbacks and diagnostics, not a durable recovery
// record. Persist StatusURL and the original ClientDataSetID to resume waiting.
type CreateDataSetSubmission struct {
	ProviderID      types.BigInt `json:"providerId"`
	TransactionID   string       `json:"transactionId"`
	StatusURL       string       `json:"statusUrl"`
	ClientDataSetID types.BigInt `json:"clientDataSetId"`
}

// CreateDataSetResult is returned after standalone dataset creation confirms.
type CreateDataSetResult struct {
	TransactionID          string     `json:"transactionId"`
	ConfirmedTransactionID string     `json:"confirmedTransactionId"`
	DataSet                DataSetRef `json:"dataSet"`
}

// CopyResult describes one successfully committed copy.
type CopyResult struct {
	ProviderID   types.BigInt
	DataSetID    types.BigInt
	PieceID      types.BigInt
	Role         CopyRole
	RetrievalURL string // HTTPS retrieval URL for this piece on the provider.
	IsNewDataSet bool
}

// FailedAttempt records a provider attempt that did not produce a copy.
type FailedAttempt struct {
	ProviderID types.BigInt
	Role       CopyRole
	Stage      CopyStage // pipeline stage where the failure occurred
	Err        error
	Explicit   bool // true when the provider was caller-specified (no auto-retry)
	// Submission is set when the SDK validated and registered the commit
	// handle before this attempt ended. Nil means the handle is unknown, not
	// that the provider rejected the submission; it does not imply retrying is
	// safe. Use StatusURL, and ClientDataSetID for create-and-add, to resume
	// waiting; see Submission recovery in the package documentation.
	Submission *CommitSubmission
}

// UploadResult is returned by a successful Upload call.
//
// Use Complete to determine overall success: it is true when every requested
// copy was committed on-chain (equivalent to len(Copies) >= RequestedCopies).
// A non-empty FailedAttempts slice does NOT indicate overall failure — failed
// attempts may have been resolved by successful retries on other providers.
//
// Example:
//
//	result, err := m.Upload(ctx, r, opts)
//	if err != nil { ... }
//	if !result.Complete {
//	    log.Printf("partial upload: %d/%d copies", result.SuccessCount(), result.RequestedCopies)
//	}
type UploadResult struct {
	PieceCID        cid.Cid // PieceCIDv2 of the stored data
	Size            int64   // raw (unpadded) byte count
	RequestedCopies int
	// Complete is true when all RequestedCopies were committed on-chain.
	// Equivalent to len(Copies) >= RequestedCopies.
	Complete       bool
	Copies         []CopyResult
	FailedAttempts []FailedAttempt
}

// SuccessCount returns the number of copies that were successfully committed
// on-chain. Equivalent to len(Copies).
func (r *UploadResult) SuccessCount() int {
	if r == nil {
		return 0
	}
	return len(r.Copies)
}

// PrimaryDataSetID returns the DataSetID of the primary copy.
//
// ok is false when no primary copy committed on-chain (even if secondaries
// did). Callers that need precise provenance should inspect
// [UploadResult.Copies] directly.
func (r *UploadResult) PrimaryDataSetID() (types.BigInt, bool) {
	if r == nil {
		return types.BigInt{}, false
	}
	for i := range r.Copies {
		c := &r.Copies[i]
		if c.Role != CopyRolePrimary {
			continue
		}
		return c.DataSetID, true
	}
	return types.BigInt{}, false
}

// SuccessfulProviderIDs returns the ProviderID of every copy that committed
// on-chain, in the order the copies appear in [UploadResult.Copies].
func (r *UploadResult) SuccessfulProviderIDs() []types.BigInt {
	if r == nil || len(r.Copies) == 0 {
		return nil
	}
	out := make([]types.BigInt, 0, len(r.Copies))
	for i := range r.Copies {
		out = append(out, r.Copies[i].ProviderID)
	}
	return out
}

// PartialSuccess reports whether at least one copy was committed on-chain but
// fewer than the requested number were obtained. Returns false when Complete is
// true or when no copies succeeded at all.
func (r *UploadResult) PartialSuccess() bool {
	if r == nil {
		return false
	}
	return !r.Complete && len(r.Copies) > 0
}

// UploadOptions configures [Service.Upload]. Copies must be positive.
//
// Lifecycle callbacks may be invoked from internal orchestration goroutines.
// Handlers that share mutable state must be concurrency-safe. A callback panic
// stops the upload as if ctx were canceled and suppresses later callbacks; once
// the upload has unwound, Upload re-panics with the same value on the calling
// goroutine. A configured logger records the original stack at Error level
// except for PullAuthorization. Work already handed to a batcher may still commit.
type UploadOptions struct {
	// PullAuthorization is required for multiple restricted copies. Leave
	// nil for public uploads. It may run concurrently for different providers,
	// including replacements.
	PullAuthorization AuthorizeFunc
	// Copies is the number of provider copies to store. It must be positive.
	Copies int
	// PieceMetadata is validated, signed, and emitted in the FWSS PieceAdded
	// event. FWSS does not persist it in contract state.
	PieceMetadata map[string]string
	// DataSetMetadata is stored with the data set on first creation.
	DataSetMetadata map[string]string
	// ReadMode selects public or restricted data sets.
	ReadMode ReadMode
	// ExcludeProviderIDs skips these providers during automatic selection and
	// replacement.
	ExcludeProviderIDs []types.BigInt
	// AllowUnendorsedPrimary relaxes automatic primary selection to the complete
	// approved-provider pool and skips the endorsement query. The zero value keeps
	// strict endorsed-primary selection.
	AllowUnendorsedPrimary bool
	// WithCDN is tri-state: nil inherits the Client-level default
	// configured via synapse.WithCDN; non-nil explicitly overrides
	// for this upload. Declare a local variable to take its address:
	//
	//	b := true
	//	opts := &storage.UploadOptions{WithCDN: &b}
	WithCDN *bool
	// PieceCID, when defined, is a pre-computed PieceCIDv2 of the payload.
	// When set, the primary provider client skips inline commP calculation;
	// the server still verifies the uploaded bytes match this value.
	PieceCID cid.Cid
	// OnProgress is invoked after each non-empty Read from the upload
	// reader, with the cumulative bytes sent to the primary provider so
	// far. It may be nil.
	OnProgress func(bytesUploaded int64)
	// OnStored is invoked once the primary provider has confirmed storage of
	// the piece. It may be nil.
	OnStored func(providerID types.BigInt, pieceCID cid.Cid)
	// OnPiecesAdded runs after a provider submits a transaction. It receives
	// the transaction hash and only this upload's piece, even when several
	// uploads share the transaction. It may overlap other providers' submission
	// and secondary callbacks. It may be nil.
	OnPiecesAdded func(txHash string, providerID types.BigInt, pieces []SubmittedPiece)
	// OnPiecesConfirmed reports the on-chain ID of this upload's piece after
	// confirmation for a provider. It runs sequentially after all commit
	// workers finish. It may be nil.
	OnPiecesConfirmed func(dataSetID, providerID types.BigInt, pieces []ConfirmedPiece)
	// OnCopyComplete is invoked once a secondary provider's SP-to-SP pull
	// completes successfully. It is not fired for the primary (which stores
	// directly). Different providers may invoke it concurrently. It may be nil.
	OnCopyComplete func(providerID types.BigInt, pieceCID cid.Cid)
	// OnCopyFailed is invoked when a secondary provider's SP-to-SP copy
	// attempt fails. Presign failures are not copy attempts and still surface
	// only through FailedAttempts with CopyStagePresign. Primary store/commit
	// failures likewise surface through the Upload return value and
	// FailedAttempts. Different providers may invoke it concurrently. It may be nil.
	OnCopyFailed func(providerID types.BigInt, pieceCID cid.Cid, err error)
	// OnPullProgress is invoked for each piece status update during a
	// secondary-provider pull. Different providers may invoke it concurrently.
	// It may be nil.
	OnPullProgress func(providerID types.BigInt, pieceCID cid.Cid, status PullStatus)
}

// UploadToContextsOptions configures [Service.UploadToContexts]. The target
// contexts and their primary-to-secondary order are supplied separately.
//
// Lifecycle callbacks may be invoked from internal orchestration goroutines.
// Handlers that share mutable state must be concurrency-safe. Callback panics
// are handled as described for [UploadOptions].
type UploadToContextsOptions struct {
	// PullAuthorization has the same requirements as [UploadOptions.PullAuthorization].
	PullAuthorization AuthorizeFunc
	// PieceMetadata is validated, signed, and emitted in the FWSS PieceAdded
	// event. FWSS does not persist it in contract state.
	PieceMetadata map[string]string
	// PieceCID, when defined, is a pre-computed PieceCIDv2 of the payload.
	// When set, the primary provider client skips inline commP calculation;
	// the server still verifies the uploaded bytes match this value.
	PieceCID cid.Cid
	// OnProgress is invoked after each non-empty Read from the upload reader,
	// with the cumulative bytes sent to the primary provider so far. It may be nil.
	OnProgress func(bytesUploaded int64)
	// OnStored is invoked once the primary provider has confirmed storage of
	// the piece. It may be nil.
	OnStored func(providerID types.BigInt, pieceCID cid.Cid)
	// OnPiecesAdded has the same behavior as [UploadOptions.OnPiecesAdded].
	OnPiecesAdded func(txHash string, providerID types.BigInt, pieces []SubmittedPiece)
	// OnPiecesConfirmed reports the on-chain ID of this upload's piece after
	// confirmation for a provider. It runs sequentially in target order
	// after all upload workers finish, unless canceled. It may be nil.
	OnPiecesConfirmed func(dataSetID, providerID types.BigInt, pieces []ConfirmedPiece)
	// OnCopyComplete is invoked once a secondary provider's SP-to-SP pull
	// completes successfully. It is not fired for the primary. Different
	// providers may invoke it concurrently. It may be nil.
	OnCopyComplete func(providerID types.BigInt, pieceCID cid.Cid)
	// OnCopyFailed is invoked when a secondary provider's SP-to-SP copy attempt
	// fails. Presign and commit failures are reported through FailedAttempts.
	// Different providers may invoke it concurrently. It may be nil.
	OnCopyFailed func(providerID types.BigInt, pieceCID cid.Cid, err error)
	// OnPullProgress is invoked for each piece status update during a
	// secondary-provider pull. Different providers may invoke it concurrently.
	// It may be nil.
	OnPullProgress func(providerID types.BigInt, pieceCID cid.Cid, status PullStatus)
}

// ContextUploadOptions configures [ProviderContext.Upload] and
// [DataSetContext.Upload]. Context uploads store and commit one copy and do not
// perform provider selection or secondary pulls.
//
// Callbacks may be invoked from internal goroutines. Handlers that share
// mutable state must be concurrency-safe. Callback panics are handled as
// described for [UploadOptions].
type ContextUploadOptions struct {
	// PieceMetadata is validated, signed, and emitted in the FWSS PieceAdded
	// event. FWSS does not persist it in contract state.
	PieceMetadata map[string]string
	// PieceCID, when defined, is a pre-computed PieceCIDv2 of the payload.
	// When set, the provider client skips inline commP calculation; the server
	// still verifies the uploaded bytes match this value.
	PieceCID cid.Cid
	// OnProgress is invoked after each non-empty Read from the upload reader,
	// with the cumulative bytes sent to the provider so far. It may be nil.
	OnProgress func(bytesUploaded int64)
	// OnStored is invoked once the provider has confirmed storage of the piece.
	// It may be nil.
	OnStored func(providerID types.BigInt, pieceCID cid.Cid)
	// OnPiecesAdded reports the transaction hash and this upload's piece
	// as described in [UploadOptions.OnPiecesAdded]. It may be nil.
	OnPiecesAdded func(txHash string, providerID types.BigInt, pieces []SubmittedPiece)
	// OnPiecesConfirmed reports the on-chain ID of this upload's piece
	// after confirmation. It may be nil.
	OnPiecesConfirmed func(dataSetID, providerID types.BigInt, pieces []ConfirmedPiece)
}
