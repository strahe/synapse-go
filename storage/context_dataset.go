package storage

import (
	"context"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"

	"github.com/strahe/synapse-go/internal/fwssrecovery"
	ityped "github.com/strahe/synapse-go/internal/typeddata"
	"github.com/strahe/synapse-go/pdp"
	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

// CreateDataSet creates an empty data set for this provider. The receiver
// remains unbound; use [ProviderContext.ForDataSet] with the returned ref to
// obtain a DataSetContext.
//
// Argument validation and signing happen before the create request is sent.
// A lost or invalid response (including [pdp.ErrLocationHeader]) can leave
// the outcome unknown even if OnSubmitted never ran. If you supplied a
// ClientDataSetID, use [ProviderContext.FindDataSetByClientDataSetID] to
// check for the data set. A missing record does not make a retry safe.
// If confirmation times out, resume with [ProviderContext.WaitForDataSetCreated]
// using the status URL and client data-set ID saved by OnSubmitted.
func (c *ProviderContext) CreateDataSet(ctx context.Context, opts *CreateDataSetOptions) (*CreateDataSetResult, error) {
	var clientDataSetID *types.BigInt
	if opts != nil {
		clientDataSetID = opts.ClientDataSetID
	}
	submission, err := c.submitCreateDataSet(ctx, clientDataSetID)
	if err != nil {
		return nil, err
	}
	if opts != nil && opts.OnSubmitted != nil {
		opts.OnSubmitted(copyCreateDataSetSubmission(submission))
	}
	return c.waitForDataSetCreated(
		ctx,
		"storage.ProviderContext.CreateDataSet",
		submission.StatusURL,
		submission.ClientDataSetID,
	)
}

// WaitForDataSetCreated waits for a previously submitted create-dataset status
// URL. ClientDataSetID must be the value used for the original submission; zero
// is valid only when that original value was zero. The receiver remains unbound.
func (c *ProviderContext) WaitForDataSetCreated(
	ctx context.Context,
	statusURL string,
	clientDataSetID types.BigInt,
) (*CreateDataSetResult, error) {
	if c == nil || c.core == nil {
		return nil, fmt.Errorf("storage.ProviderContext.WaitForDataSetCreated: %w: nil context", ErrInvalidArgument)
	}
	return c.waitForDataSetCreated(
		ctx,
		"storage.ProviderContext.WaitForDataSetCreated",
		statusURL,
		clientDataSetID,
	)
}

// FindDataSetByClientDataSetID checks whether a data set created with the
// caller-owned clientDataSetID is visible on-chain for this provider. A false
// found value means no matching data set is visible yet; it does not mean the
// provider rejected the request. Callers choose their own polling policy.
//
// Persist clientDataSetID together with [ProviderContext.ProviderID] and
// [ProviderContext.ContextIdentity] before submitting the create request, then
// recreate the same context before using this method after a restart. A found
// create-and-add data set does not prove that its pieces were added.
func (c *ProviderContext) FindDataSetByClientDataSetID(
	ctx context.Context,
	clientDataSetID types.BigInt,
) (DataSetRef, bool, error) {
	ref, info, err := c.lookupDataSetByClientDataSetID(ctx, clientDataSetID)
	if errors.Is(err, errInconsistentDataSetLookup) {
		return DataSetRef{}, false, nil
	}
	return ref, info != nil, err
}

// An inconsistent result is inconclusive for polling, but cannot authorize a new upload.
var (
	errInconsistentDataSetLookup = fmt.Errorf("%w: inconsistent data-set lookup result", ErrDataSetCorrelationConflict)
	errUnstableDataSetMapping    = fmt.Errorf("%w: %w", errInconsistentDataSetLookup, fwssrecovery.ErrMappingChanged)
)

// A joined lookup error is conclusive only if every cause belongs to the
// same protocol outcome. A transport failure cannot prove absence.
func onlyLookupErrors(err error, allowed ...error) bool {
	for next := errors.Unwrap(err); next != nil; next = errors.Unwrap(err) {
		err = next
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		causes := joined.Unwrap()
		for _, cause := range causes {
			if !onlyLookupErrors(cause, allowed...) {
				return false
			}
		}
		return len(causes) > 0
	}
	for _, target := range allowed {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

func consumedClientDataSetID(err error, payer common.Address, id types.BigInt) bool {
	// A joined error may contain evidence for another lookup.
	var joined interface{ Unwrap() []error }
	if errors.As(err, &joined) {
		return false
	}
	consumed, ok := errors.AsType[*fwssrecovery.ConsumedClientDataSetIDError](err)
	return ok && consumed != nil && consumed.Payer == payer && consumed.ID.Equal(id) && errors.Is(consumed.Err, ErrDataSetCorrelationConflict)
}

// Retrying the original ID and replacing a consumed ID require different
// evidence. An independent reader must agree before either is allowed.
func (c *ProviderContext) confirmDataSetAbsence(ctx context.Context, id types.BigInt, consumed bool) error {
	reader := c.core.serviceReader
	if reader == nil {
		return nil
	}
	info, err := c.readDataSetMapping(ctx, reader, id)
	otherConsumed := consumedClientDataSetID(err, c.core.payer, id)
	if err != nil && !otherConsumed {
		return fmt.Errorf("confirm client data set ID %s: %w", id, err)
	}
	if info != nil || consumed != otherConsumed {
		return errInconsistentDataSetLookup
	}
	return nil
}

// Only an unambiguous not-found response permits reuse of the original ID.
func (c *ProviderContext) readDataSetMapping(ctx context.Context, reader FWSSDataSetReader, id types.BigInt) (*warmstorage.DataSetInfo, error) {
	info, err := reader.FindDataSetByClientDataSetID(ctx, c.core.payer, id)
	if err == nil {
		if info == nil {
			return nil, c.confirmRecoveryCorrelation(ctx, reader, id, nil, "reader returned no data-set record")
		}
		return info, nil
	}
	if info != nil && consumedClientDataSetID(err, c.core.payer, id) {
		return nil, errInconsistentDataSetLookup
	}
	if !errors.Is(err, warmstorage.ErrNotFound) || !onlyLookupErrors(err, warmstorage.ErrNotFound, fwssrecovery.ErrMappingChanged) {
		return nil, err
	}
	if info != nil {
		return nil, errInconsistentDataSetLookup
	}
	if errors.Is(err, fwssrecovery.ErrMappingChanged) {
		return nil, errUnstableDataSetMapping
	}
	return nil, nil
}

func (c *ProviderContext) lookupDataSetByClientDataSetID(
	ctx context.Context,
	clientDataSetID types.BigInt,
) (DataSetRef, *warmstorage.DataSetInfo, error) {
	const op = "storage.ProviderContext.FindDataSetByClientDataSetID"
	if c == nil || c.core == nil {
		return DataSetRef{}, nil, fmt.Errorf("%s: %w: nil context", op, ErrInvalidArgument)
	}
	if !identityComplete(c.core.identity()) {
		return DataSetRef{}, nil, fmt.Errorf("%s: %w: incomplete context identity", op, ErrInvalidArgument)
	}
	if c.core.dataSetReader == nil {
		return DataSetRef{}, nil, fmt.Errorf("%s: %w: no FWSSDataSetReader configured", op, ErrUninitialized)
	}
	if err := ctx.Err(); err != nil {
		return DataSetRef{}, nil, fmt.Errorf("%s: %w", op, err)
	}

	reader := c.core.dataSetReader
	info, err := c.readDataSetMapping(ctx, reader, clientDataSetID)
	if err != nil {
		return DataSetRef{}, nil, fmt.Errorf("%s: %w", op, err)
	}
	if info == nil {
		return DataSetRef{}, nil, nil
	}
	if mismatch := c.core.dataSetIdentityMismatch(info, clientDataSetID); mismatch != "" {
		err := c.confirmRecoveryCorrelation(ctx, reader, clientDataSetID, info, mismatch)
		return DataSetRef{}, nil, fmt.Errorf("%s: %w", op, err)
	}

	ref, err := NewDataSetRef(c.core.provider.ID, info.DataSetID, clientDataSetID)
	if err != nil {
		return DataSetRef{}, nil, fmt.Errorf("%s: %w: invalid recovered data set", op, ErrDataSetCorrelationConflict)
	}
	return ref, info, nil
}

// dataSetIdentityMismatch describes how a data-set record differs from the
// identity this context would create with clientDataSetID. It returns "" when
// the record matches. The record keeps the worker that created the data set,
// which the provider may have replaced since, so the provider ID alone
// identifies the provider.
func (c *contextCore) dataSetIdentityMismatch(info *warmstorage.DataSetInfo, clientDataSetID types.BigInt) string {
	switch {
	case info.DataSetID.IsZero():
		return "record returned zero dataSetID"
	case info.Payer != c.payer:
		return fmt.Sprintf("record payer %s does not match context payer %s", info.Payer.Hex(), c.payer.Hex())
	case !info.ClientDataSetID.Equal(clientDataSetID):
		return fmt.Sprintf(
			"record clientDataSetID %s does not match requested ID %s",
			info.ClientDataSetID.String(),
			clientDataSetID.String(),
		)
	case !info.ProviderID.Equal(c.provider.ID):
		return fmt.Sprintf(
			"record providerID %s does not match context providerID %s",
			info.ProviderID.String(),
			c.provider.ID.String(),
		)
	}
	return ""
}

func (c *ProviderContext) confirmRecoveryCorrelation(
	ctx context.Context,
	reader FWSSDataSetReader,
	clientDataSetID types.BigInt,
	first *warmstorage.DataSetInfo,
	detail string,
) error {
	current, err := reader.FindDataSetByClientDataSetID(ctx, c.core.payer, clientDataSetID)
	if err != nil {
		if onlyLookupErrors(err, warmstorage.ErrNotFound, fwssrecovery.ErrMappingChanged) ||
			consumedClientDataSetID(err, c.core.payer, clientDataSetID) {
			return errInconsistentDataSetLookup
		}
		return fmt.Errorf("confirm correlation: %w", err)
	}
	if !sameRecoveryCorrelation(first, current) {
		return errInconsistentDataSetLookup
	}
	return fmt.Errorf("%w: %s", ErrDataSetCorrelationConflict, detail)
}

func sameRecoveryCorrelation(left, right *warmstorage.DataSetInfo) bool {
	if left == nil || right == nil {
		return left == right
	}
	return left.DataSetID.Equal(right.DataSetID) &&
		left.Payer == right.Payer &&
		left.ClientDataSetID.Equal(right.ClientDataSetID) &&
		left.ProviderID.Equal(right.ProviderID)
}

func (c *ProviderContext) submitCreateDataSet(ctx context.Context, requestedClientDataSetID *types.BigInt) (CreateDataSetSubmission, error) {
	const op = "storage.ProviderContext.CreateDataSet"
	core := c.core.forUpload()
	if err := core.checkUploadSupport(ctx); err != nil {
		return CreateDataSetSubmission{}, err
	}
	extraData, clientDataSetID, err := c.signCreateDataSet(ctx, op, requestedClientDataSetID)
	if err != nil {
		return CreateDataSetSubmission{}, err
	}
	created, err := core.client.CreateDataSet(core.uploadCheck.Request(ctx), c.core.recordKeeper, extraData)
	if err != nil {
		return CreateDataSetSubmission{}, fmt.Errorf("%s: create dataset: %w", op, err)
	}
	if created == nil {
		return CreateDataSetSubmission{}, errors.New(op + ": create dataset returned nil result")
	}
	if created.TxHash == (common.Hash{}) {
		return CreateDataSetSubmission{}, errors.New(op + ": create dataset returned zero transactionID")
	}
	if created.StatusURL == "" {
		return CreateDataSetSubmission{}, errors.New(op + ": create dataset returned empty statusURL")
	}
	if err := validateProviderStatusURL(c.core.provider.ServiceURL, created.StatusURL); err != nil {
		return CreateDataSetSubmission{}, fmt.Errorf("%s: %w", op, err)
	}
	return CreateDataSetSubmission{
		ProviderID:      copyBigInt(c.core.provider.ID),
		TransactionID:   created.TxHash.Hex(),
		StatusURL:       created.StatusURL,
		ClientDataSetID: copyBigInt(clientDataSetID),
	}, nil
}

func (c *ProviderContext) signCreateDataSet(ctx context.Context, op string, requestedClientDataSetID *types.BigInt) ([]byte, types.BigInt, error) {
	if c.core.signer == nil {
		return nil, types.BigInt{}, fmt.Errorf("%s: %w: nil signer", op, ErrInvalidArgument)
	}
	if !c.core.chainID.IsValid() {
		return nil, types.BigInt{}, fmt.Errorf("%s: %w: invalid chainID", op, ErrInvalidArgument)
	}
	if c.core.recordKeeper == (common.Address{}) {
		return nil, types.BigInt{}, fmt.Errorf("%s: %w: zero recordKeeper", op, ErrInvalidArgument)
	}
	if c.core.payer == (common.Address{}) {
		return nil, types.BigInt{}, fmt.Errorf("%s: %w: zero payer", op, ErrInvalidArgument)
	}

	clientDataSetID, err := clientDataSetIDOrRandom(requestedClientDataSetID)
	if err != nil {
		return nil, types.BigInt{}, fmt.Errorf("%s: %w", op, err)
	}
	dataSetMetadata, err := metadataEntries(c.core.dataSetMetadata, maxDataSetMetadataKeys)
	if err != nil {
		return nil, types.BigInt{}, fmt.Errorf("%s: %w", op, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, types.BigInt{}, fmt.Errorf("%s: %w", op, err)
	}
	domain := ityped.NewDomain(c.core.chainID.BigInt(), c.core.recordKeeper)
	createSig, err := ityped.SignCreateDataSet(
		c.core.signHashFunc(),
		domain,
		clientDataSetID.Big(),
		c.core.provider.Payee,
		dataSetMetadata,
	)
	if err != nil {
		return nil, types.BigInt{}, fmt.Errorf("%s: sign create dataset: %w", op, err)
	}
	extraData, err := encodeCreateDataSetExtraData(c.core.payer, clientDataSetID.Big(), dataSetMetadata, signatureBytes(createSig))
	if err != nil {
		return nil, types.BigInt{}, err
	}
	return extraData, clientDataSetID, nil
}

func (c *ProviderContext) waitForDataSetCreated(
	ctx context.Context,
	op string,
	statusURL string,
	clientDataSetID types.BigInt,
) (*CreateDataSetResult, error) {
	if err := validateRecoveryStatusURL(op, c.core.provider.ServiceURL, statusURL); err != nil {
		return nil, err
	}

	status, err := c.core.client.WaitForDataSetCreated(ctx, statusURL, 0)
	if err != nil {
		return nil, wrapRecoveryStatusError(op, "wait dataset created", err)
	}
	if status == nil {
		return nil, errors.New(op + ": wait dataset created returned nil status")
	}
	if status.DataSetID == nil || status.DataSetID.IsZero() {
		return nil, errors.New(op + ": server returned zero dataSetID")
	}
	if status.CreateMessageHash == (common.Hash{}) {
		return nil, fmt.Errorf("%s: %w: server returned zero transactionID", op, pdp.ErrInvalidStatus)
	}

	ref, err := NewDataSetRef(c.core.provider.ID, *status.DataSetID, clientDataSetID)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	return &CreateDataSetResult{
		TransactionID:          status.CreateMessageHash.Hex(),
		ConfirmedTransactionID: optionalHashString(status.ConfirmedTxHash),
		DataSet:                ref,
	}, nil
}

func copyCreateDataSetSubmission(in CreateDataSetSubmission) CreateDataSetSubmission {
	out := in
	out.ProviderID = copyBigInt(in.ProviderID)
	out.ClientDataSetID = copyBigInt(in.ClientDataSetID)
	return out
}
