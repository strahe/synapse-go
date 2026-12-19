package storage

import (
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/ipfs/go-cid"

	"github.com/strahe/synapse-go/pdp"
	"github.com/strahe/synapse-go/types"
)

// CommitRecoveryError retains a commit attempt when submission or confirmation
// is uncertain. The provider may have accepted the request even if Submission
// is nil. See Submission recovery in the package documentation.
type CommitRecoveryError struct {
	attempt CommitSubmission
	cause   error
}

func newCommitRecoveryError(attempt CommitSubmission, cause error) *CommitRecoveryError {
	return &CommitRecoveryError{attempt: copyCommitSubmission(attempt), cause: cause}
}

func commitSubmissionError(attempt CommitSubmission, err error) error {
	if errors.Is(err, pdp.ErrTxRejected) || errors.Is(err, pdp.ErrTooManyPieces) || errors.Is(err, pdp.ErrAddPiecesMessageTooLarge) {
		return err
	}
	if response, ok := errors.AsType[*pdp.HTTPError](err); ok &&
		response.StatusCode >= 400 && response.StatusCode < 500 && response.StatusCode != http.StatusRequestTimeout {
		return err
	}
	return newCommitRecoveryError(attempt, err)
}

func (e *CommitRecoveryError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("storage: unconfirmed commit for provider %s: %v", e.attempt.ProviderID, e.cause)
}

func (e *CommitRecoveryError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

// Kind reports whether the request creates a data set or appends to one.
func (e *CommitRecoveryError) Kind() CommitKind { return e.attempt.Kind }

// Identity returns the submitting context's identity.
func (e *CommitRecoveryError) Identity() ContextIdentity { return e.attempt.Identity }

// ProviderID returns the target provider ID.
func (e *CommitRecoveryError) ProviderID() types.BigInt { return e.attempt.ProviderID.Copy() }

// DataSet returns the append target, or nil for create-and-add.
func (e *CommitRecoveryError) DataSet() *DataSetRef { return copyDataSetRefPtr(e.attempt.DataSet) }

// ClientDataSetID returns the create-and-add client ID, or nil for an append.
func (e *CommitRecoveryError) ClientDataSetID() *types.BigInt {
	return copyBigIntPtr(e.attempt.ClientDataSetID)
}

// Nonce returns the add-pieces nonce, or nil for undecodable caller-supplied ExtraData.
func (e *CommitRecoveryError) Nonce() *types.BigInt { return copyBigIntPtr(e.attempt.Nonce) }

// PieceCIDs returns the entire batch in submission order.
func (e *CommitRecoveryError) PieceCIDs() []cid.Cid { return slices.Clone(e.attempt.PieceCIDs) }

// Submission returns a copy of the validated provider handle, if available.
func (e *CommitRecoveryError) Submission() *CommitSubmission {
	if e.attempt.StatusURL == "" {
		return nil
	}
	s := copyCommitSubmission(e.attempt)
	return &s
}
