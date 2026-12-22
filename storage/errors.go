package storage

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ipfs/go-cid"

	"github.com/strahe/synapse-go/internal/lifecycle"
	"github.com/strahe/synapse-go/internal/safehttp"
	"github.com/strahe/synapse-go/pdp"
	"github.com/strahe/synapse-go/spregistry"
	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

// ErrUninitialized is returned when a method is invoked on a zero-value
// Service (one that was not constructed via [New]).
var ErrUninitialized = errors.New("storage: service not initialized; use storage.New")

// ErrClosed is returned when a method is called after the owning Client
// has been closed. It aliases the shared closed-client sentinel.
var ErrClosed = lifecycle.ErrClosed

// ErrInvalidArgument is returned, wrapped via fmt.Errorf with %w, when a
// caller passes an argument that violates a precondition (nil pointer,
// zero ID, empty required URL, undefined pieceCID, etc.). Match with
// errors.Is(err, storage.ErrInvalidArgument).
//
// Business / server-invariant errors (no approved providers, duplicate
// dataset IDs, server returned zero dataSetID, etc.) are intentionally
// left as plain errors so that errors.Is against ErrInvalidArgument
// only matches genuine caller-supplied validation failures.
var ErrInvalidArgument = errors.New("storage: invalid argument")

// ErrNoHealthyProviders indicates no eligible provider passed the required
// provider checks, including version checks for restricted uploads.
var ErrNoHealthyProviders = errors.New("storage: no healthy providers")

// ErrEndorsementsNotConfigured is returned when endorsed-primary selection is
// required but the resolver has no EndorsedProviderSource. It aliases the
// spregistry sentinel so callers can match either package's error.
var ErrEndorsementsNotConfigured = spregistry.ErrEndorsementsNotConfigured

// ErrNoEndorsedProvider is returned when no endorsed provider is both approved,
// active, and healthy for the requested automatic upload selection.
var ErrNoEndorsedProvider = errors.New("storage: no eligible endorsed provider")

// ErrUploadTargetPending indicates that a shared target is being created,
// is not yet visible, or changed during pricing. Wait for it to become
// visible and retry the original preparation or upload preflight.
var ErrUploadTargetPending = errors.New("storage: shared upload target is pending")

// ErrUnsupportedStorageTerms matches data sets with unknown or non-default storage terms.
var ErrUnsupportedStorageTerms = warmstorage.ErrUnsupportedStorageTerms

// ErrDataSetUnavailable is returned when a data set does not exist or is no
// longer live. It aliases the canonical warmstorage sentinel.
var ErrDataSetUnavailable = warmstorage.ErrDataSetUnavailable

// ErrDataSetCorrelationConflict is a convenience re-export of
// [warmstorage.ErrDataSetCorrelationConflict]. Both values match
// interchangeably with errors.Is.
var ErrDataSetCorrelationConflict = warmstorage.ErrDataSetCorrelationConflict

// ErrInsufficientUploadContexts is matched by
// [InsufficientUploadContextsError] when selection found at least one, but
// fewer than the requested number of upload targets.
var ErrInsufficientUploadContexts = errors.New("storage: insufficient upload contexts")

// InsufficientUploadContextsError reports a usable partial selection.
type InsufficientUploadContextsError struct {
	// Requested is the copy count requested from the selector.
	Requested int
	// Available is the number of usable contexts returned with the error.
	Available int
}

func (e *InsufficientUploadContextsError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("%s: requested %d, available %d", ErrInsufficientUploadContexts, e.Requested, e.Available)
}

// Is makes InsufficientUploadContextsError match ErrInsufficientUploadContexts.
func (e *InsufficientUploadContextsError) Is(target error) bool {
	return target == ErrInsufficientUploadContexts
}

// ErrPrivateNetwork is returned by URL-based downloads and manager-level
// provider PDP requests when the built-in HTTP client resolves the target to a
// loopback / link-local / RFC1918 / ULA / multicast / unspecified address and
// the Service was constructed without Options.AllowPrivateNetworks. It prevents
// SDK callers from being used as SSRF egress against internal networks.
var ErrPrivateNetwork = safehttp.ErrPrivateNetwork

// ErrUnsupportedScheme indicates a URL passed to [Service.Download] with
// a scheme other than HTTP or HTTPS.
var ErrUnsupportedScheme = errors.New("storage: unsupported URL scheme")

// ErrMaxBytesExceeded is returned when a download exceeds its byte limit.
// PieceCIDv2 downloads are bounded by their raw payload size. For URL downloads,
// a positive Options.DownloadMaxBytes can impose a smaller limit; PieceCIDv1
// URL downloads use only that configured limit. The error is returned before
// streaming when Content-Length exceeds the limit, or from Read.
var ErrMaxBytesExceeded = errors.New("storage: download exceeded MaxBytes")

// DataSetPDPPaymentTerminatedError is returned when an existing data set's
// PDP payment rail has an end epoch, so the data set cannot accept writes.
type DataSetPDPPaymentTerminatedError struct {
	DataSetID   types.BigInt
	PDPEndEpoch types.Epoch
}

func (e *DataSetPDPPaymentTerminatedError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("storage: data set %s cannot accept uploads: has PDP payment rail end epoch %d", e.DataSetID.String(), e.PDPEndEpoch)
}

// TerminateServiceDebtError is returned before provider-relayed termination
// when the payer account already has debt.
type TerminateServiceDebtError struct {
	Shortfall *big.Int
}

// TerminateServiceError preserves the last known termination facts on failure.
// Prepare failures have no Submission. Submit and wait failures retain a
// recovery handle when available. Receipt is a confirmed direct receipt whose
// transaction failed or lacked a matching termination event.
type TerminateServiceError struct {
	Stage      TerminateServiceStage
	Submission *TerminateServiceSubmission
	Receipt    *ethtypes.Receipt
	Cause      error
}

func (e *TerminateServiceError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("storage: service termination %s: %v", e.Stage, e.Cause)
}

// Unwrap preserves the underlying submission or observation error.
func (e *TerminateServiceError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

func (e *TerminateServiceDebtError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Shortfall == nil {
		return "storage: terminate service requires settling existing payment debt"
	}
	return fmt.Sprintf("storage: terminate service requires settling existing payment debt: shortfall %s", e.Shortfall.String())
}

// StoreError is returned when the primary store operation fails. When the SDK
// constructs it, Endpoint is redacted: userinfo is stripped and sensitive
// query parameter values are masked as "***", so the value is safe to log.
type StoreError struct {
	ProviderID types.BigInt
	Endpoint   string
	Cause      error
}

func (e *StoreError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Cause == nil {
		return fmt.Sprintf("storage.StoreError: provider %s (%s)", e.ProviderID.String(), e.Endpoint)
	}
	return fmt.Sprintf("storage.StoreError: provider %s (%s): %v", e.ProviderID.String(), e.Endpoint, e.Cause)
}

func (e *StoreError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// CommitError is returned when no copy was committed on-chain. The piece may
// still be stored on providers, and a commit transaction may still confirm.
// FailedAttempts records failed attempts and any retained submission handles;
// see [FailedAttempt.Submission] for recovery limits. ProviderID, Endpoint, and
// Cause describe the primary provider. When the SDK constructs it, Endpoint is
// redacted in the same way as [StoreError.Endpoint].
type CommitError struct {
	ProviderID types.BigInt
	Endpoint   string
	Cause      error
	// PieceCID and Size identify the stored piece.
	PieceCID cid.Cid
	Size     int64
	// FailedAttempts lists every failed attempt, as UploadResult.FailedAttempts
	// would have.
	FailedAttempts []FailedAttempt
}

// CommitRejectedError reports a valid terminal rejection with the provider and
// final status needed for diagnostics.
type CommitRejectedError struct {
	ProviderID types.BigInt
	Status     CommitStatus
}

// UploadCommitTimeoutError reports an upload whose provider submission was not
// confirmed within the batcher's confirmation deadline. The transaction may
// still confirm. Submission retains the handle for WaitForCommit or
// WaitForCreateAndAdd, which take [WithCommitNonce] with its Nonce and the
// length of its PieceCIDs; see [FailedAttempt.Submission] for recovery limits.
type UploadCommitTimeoutError struct {
	Submission CommitSubmission
	// LastStatusError reports the latest provider or batch verification
	// query failure, if any. A query cut short by the deadline can preserve
	// the preceding failure.
	LastStatusError error
}

func (e *UploadCommitTimeoutError) Error() string {
	if e == nil {
		return "<nil>"
	}
	msg := fmt.Sprintf("storage: commit confirmation timed out for provider %s", e.Submission.ProviderID.String())
	if e.LastStatusError != nil {
		msg += fmt.Sprintf("; last status error: %v", e.LastStatusError)
	}
	return msg
}

// Unwrap makes UploadCommitTimeoutError match [context.DeadlineExceeded].
func (e *UploadCommitTimeoutError) Unwrap() error {
	if e == nil {
		return nil
	}
	return context.DeadlineExceeded
}

func (e *CommitRejectedError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf(
		"storage: %s commit %s for provider %s was rejected",
		e.Status.Kind,
		e.Status.TransactionID,
		e.ProviderID.String(),
	)
}

// Unwrap makes CommitRejectedError match [pdp.ErrTxRejected].
func (e *CommitRejectedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return pdp.ErrTxRejected
}

func (e *CommitError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Cause == nil {
		return fmt.Sprintf("storage.CommitError: provider %s (%s)", e.ProviderID.String(), e.Endpoint)
	}
	return fmt.Sprintf("storage.CommitError: provider %s (%s): %v", e.ProviderID.String(), e.Endpoint, e.Cause)
}

func (e *CommitError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// DownloadError reports direct URL failures from [Service.Download], including
// HTTP 401 and 403. URL and the URL in any wrapped *url.Error are redacted like
// [StoreError.Endpoint], preserving the path.
// [Service.DownloadWithAuthorization] reports [pdp.ErrPieceNotFound] for HTTP
// 404 and [pdp.HTTPError] for other non-success responses from a direct URL.
type DownloadError struct {
	URL        string
	StatusCode int   // zero when the failure occurred before receiving a response
	Cause      error // non-nil when the failure has an underlying error (e.g. a network or transport-level error)
}

func (e *DownloadError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Cause != nil && e.StatusCode != 0 {
		return fmt.Sprintf("storage.DownloadError: GET %s: status %d: %v", e.URL, e.StatusCode, e.Cause)
	}
	if e.StatusCode != 0 {
		return fmt.Sprintf("storage.DownloadError: GET %s: status %d", e.URL, e.StatusCode)
	}
	if e.Cause != nil {
		return fmt.Sprintf("storage.DownloadError: GET %s: %v", e.URL, e.Cause)
	}
	return fmt.Sprintf("storage.DownloadError: GET %s", e.URL)
}

func (e *DownloadError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// CIDMismatchError is returned when the piece CID computed from the downloaded
// bytes does not match the expected CID. Use errors.AsType to retrieve the computed
// and expected CIDs for diagnostic purposes.
type CIDMismatchError struct {
	Expected   cid.Cid
	ComputedV1 cid.Cid
	ComputedV2 cid.Cid
}

func (e *CIDMismatchError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("storage.CIDMismatchError: pieceCID mismatch (computed v1=%s v2=%s, want %s)",
		e.ComputedV1, e.ComputedV2, e.Expected)
}
