package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"syscall"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/rpc"

	iabi "github.com/strahe/synapse-go/internal/abi"
	"github.com/strahe/synapse-go/internal/fwssauth"
	"github.com/strahe/synapse-go/internal/txutil"
	"github.com/strahe/synapse-go/internal/uploadcheck"
	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

// ReadMode specifies who can retrieve a piece. The zero value inherits the
// data set's read metadata, defaulting to public for new data sets.
type ReadMode string

const (
	ReadPublic      ReadMode = "public"
	ReadRestricted  ReadMode = "restricted"
	readMetadataKey          = "read"
)

// WithReadMode sets the read mode for new data sets. An explicit mode must
// match any "read" metadata and the on-chain policy of a bound data set.
func WithReadMode(mode ReadMode) ContextOption {
	return func(c *contextCore) { c.readMode = mode }
}

func parseReadMode(raw string) (ReadMode, error) {
	mode, err := fwssauth.ParseReadMode(raw)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidArgument, err)
	}
	return ReadMode(mode), nil
}

func readModeFromMetadata(metadata map[string]string) (ReadMode, error) {
	return parseReadMode(metadata[readMetadataKey])
}

func normalizedDataSetMetadata(metadata map[string]string, withCDN bool, mode ReadMode) (map[string]string, ReadMode, error) {
	if mode != "" && mode != ReadPublic && mode != ReadRestricted {
		return nil, "", fmt.Errorf("%w: invalid ReadMode", ErrInvalidArgument)
	}
	value, present := metadata[readMetadataKey]
	parsed, err := parseReadMode(value)
	if err != nil {
		return nil, "", err
	}
	if mode == "" {
		mode = parsed
	} else if present && mode != parsed {
		return nil, "", fmt.Errorf("%w: ReadMode conflicts with read metadata", ErrInvalidArgument)
	}
	if _, exists := metadata[cdnMetadataKey]; exists && !withCDN {
		return nil, "", fmt.Errorf("%w: withCDN metadata requires CDN to be enabled", ErrInvalidArgument)
	}
	restricted := mode == ReadRestricted
	if restricted && withCDN {
		return nil, "", fmt.Errorf("%w: restricted data sets cannot use CDN", ErrInvalidArgument)
	}
	out := cloneStringMap(metadata)
	if (withCDN || restricted) && out == nil {
		out = make(map[string]string, 1)
	}
	if withCDN {
		out[cdnMetadataKey] = ""
	}
	if restricted && !present {
		out[readMetadataKey] = string(ReadRestricted)
	}
	if len(out) > maxDataSetMetadataKeys {
		return nil, "", fmt.Errorf("%w: too many data set metadata keys", ErrInvalidArgument)
	}
	return out, mode, nil
}

// DataSetSnapshotReader returns the record and metadata from one chain state.
// A missing data set must return an error. A nil metadata map is not a snapshot.
type DataSetSnapshotReader interface {
	GetDataSetWithMetadata(context.Context, types.BigInt) (*warmstorage.DataSetInfo, map[string]string, error)
}

// A failed data set check must not be mistaken for provider unavailability.
// Keep the original cause for errors.Is and the candidate ID for FailedAttempts.
type targetCheckError struct {
	providerID types.BigInt
	cause      error
	retryable  bool
}

func (e *targetCheckError) Error() string { return e.cause.Error() }
func (e *targetCheckError) Unwrap() error { return e.cause }

func (ref DataSetRef) conflict(err error) error {
	return &targetCheckError{providerID: ref.ProviderID(), cause: err}
}

func isTargetCheckError(err error) bool {
	_, ok := errors.AsType[*targetCheckError](err)
	return ok
}

var errMissingSnapshotReader = &targetCheckError{
	cause: fmt.Errorf("%w: a DataSetSnapshotReader is required", ErrUninitialized),
}

func readDataSetSnapshot(ctx context.Context, reader any, id types.BigInt) (*warmstorage.DataSetInfo, map[string]string, error) {
	info, md, err := fetchDataSetSnapshot(ctx, reader, id)
	if err == nil && !info.DataSetID.Equal(id) {
		return nil, nil, &targetCheckError{cause: fmt.Errorf("%w: incomplete snapshot for data set %s", ErrDataSetUnavailable, id)}
	}
	return info, md, err
}

func fetchDataSetSnapshot(ctx context.Context, reader any, id types.BigInt) (*warmstorage.DataSetInfo, map[string]string, error) {
	r, ok := reader.(DataSetSnapshotReader)
	if !ok || normalizeOptional(r) == nil {
		return nil, nil, fmt.Errorf("%w for data set %s", errMissingSnapshotReader, id)
	}
	info, md, err := r.GetDataSetWithMetadata(ctx, id)
	if err != nil {
		return nil, nil, fmt.Errorf("read data set %s: %w", id, err)
	}
	if info == nil || md == nil {
		return nil, nil, &targetCheckError{cause: fmt.Errorf("%w: incomplete snapshot for data set %s", ErrDataSetUnavailable, id)}
	}
	return info, md, nil
}

// A binding retains ownership independently of local signing authority.
// A negative write decision survives opening the data set for reads.
type dataSetBinding struct {
	payer       common.Address
	shared      bool
	endEpoch    types.Epoch
	unsupported bool
}

func (c *contextCore) expectedPayer() common.Address {
	if c.binding != nil {
		return c.binding.payer
	}
	return c.payer
}

func (c *contextCore) checkBoundWrite(ref DataSetRef) error {
	if c.binding == nil {
		return fmt.Errorf("%w: unconfirmed data set %s", ErrUninitialized, ref.dataSetID)
	}
	return ref.checkWriteTerms(c.binding.endEpoch, !c.binding.unsupported)
}

func (c *ProviderContext) bindSnapshot(ref DataSetRef, metadata map[string]string, binding dataSetBinding) (*DataSetContext, error) {
	target, err := c.ForDataSet(ref)
	if err != nil {
		return nil, err
	}
	if c.core.payer != (common.Address{}) && c.core.payer != binding.payer {
		return nil, fmt.Errorf("%w: payer does not match data set %s", ErrInvalidArgument, ref.dataSetID)
	}
	mode, err := readModeFromMetadata(metadata)
	if err != nil {
		return nil, err
	}
	if c.core.readExplicit && c.core.readMode != mode {
		return nil, fmt.Errorf("%w: read mode does not match data set %s", ErrInvalidArgument, ref.dataSetID)
	}
	if _, cdn := metadata[cdnMetadataKey]; mode == ReadRestricted && (cdn || c.core.withCDN && !c.core.cdnInherited) {
		return nil, fmt.Errorf("%w: restricted data sets cannot use CDN", ErrInvalidArgument)
	}
	core := *c.core
	core.withCDN = mode == ReadPublic && core.withCDN
	core.readMode = mode
	core.dataSetMetadata = cloneStringMap(metadata)
	target.core = &core
	core.binding = &binding
	return target, nil
}

func (c *DataSetContext) resolveReadMode(ctx context.Context) (*DataSetContext, error) {
	if c == nil || c.core == nil {
		return nil, fmt.Errorf("%w: nil data set context", ErrInvalidArgument)
	}
	if c.core.binding != nil {
		return c, nil
	}
	info, md, err := readDataSetSnapshot(ctx, c.core.dataSetReader, c.ref.dataSetID)
	if err != nil {
		return nil, err
	}
	return c.bindReadMode(info, md)
}

// Only an SDK-verified record can retire a shared target. A reader error
// alone cannot establish ownership or identify the original client ID.
type verifiedTerminationError struct {
	*DataSetPDPPaymentTerminatedError
	ref DataSetRef
}

func (e *verifiedTerminationError) Unwrap() error { return e.DataSetPDPPaymentTerminatedError }

func (ref DataSetRef) checkWriteTerms(end types.Epoch, defaultTerms bool) error {
	err := validateUploadTerms(ref.dataSetID, end, defaultTerms)
	if err == nil {
		return nil
	}
	if ended, ok := errors.AsType[*DataSetPDPPaymentTerminatedError](err); ok {
		err = &verifiedTerminationError{DataSetPDPPaymentTerminatedError: ended, ref: ref}
	}
	return ref.conflict(err)
}

func (ref DataSetRef) readUploadSnapshot(ctx context.Context, reader any, payer common.Address, shared bool) (*warmstorage.DataSetInfo, map[string]string, error) {
	info, md, err := fetchDataSetSnapshot(ctx, reader, ref.dataSetID)
	if err != nil {
		if shared && errors.Is(err, iabi.ErrUnexpectedDataSetID) {
			err = fmt.Errorf("%w: %w", ErrDataSetCorrelationConflict, err)
		}
		return nil, nil, ref.uploadReadError(ctx, err)
	}
	if err := ref.verifyUploadRecord(info, payer, shared); err != nil {
		return nil, nil, err
	}
	return info, md, nil
}

func (ref DataSetRef) uploadReadError(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if errors.Is(err, warmstorage.ErrNotFound) || errors.Is(err, ErrDataSetUnavailable) ||
		errors.Is(err, ErrDataSetCorrelationConflict) || errors.Is(err, iabi.ErrInconsistentSnapshot) {
		return ref.conflict(err)
	}
	return err
}

// A shared ID can be retired only if the independent service reader
// agrees that the same data set has terminated.
func (c *contextCore) checkSharedRecord(ctx context.Context, ref DataSetRef, local error) error {
	if c.serviceReader == nil || (local != nil && !terminatedSharedDataSet(ref, local)) {
		return local
	}
	other := checkUploadDataSet(ctx, c.serviceReader, c.expectedPayer(), ref, true)
	if other != nil && !terminatedSharedDataSet(ref, other) {
		return other
	}
	if (local == nil) != (other == nil) {
		// Report the public reason without granting permission to retire the ID.
		ended, _ := errors.AsType[*DataSetPDPPaymentTerminatedError](errors.Join(local, other))
		return ref.conflict(fmt.Errorf("%w: readers disagree on termination: %w", ErrDataSetCorrelationConflict, ended))
	}
	return local
}

func (ref DataSetRef) verifyUploadRecord(info *warmstorage.DataSetInfo, payer common.Address, shared bool) error {
	if err := ref.checkIdentity(info, payer, shared); err != nil {
		return ref.conflict(fmt.Errorf("validate data set %s: %w", ref.dataSetID, err))
	}
	return ref.checkWriteTerms(info.PDPEndEpoch, info.HasDefaultStorageTerms())
}

func (c *DataSetContext) resolveTransfer(ctx context.Context) (*DataSetContext, error) {
	if c == nil || c.core == nil {
		return nil, fmt.Errorf("%w: nil data set context", ErrInvalidArgument)
	}
	if c.core.binding != nil {
		if err := c.core.checkBoundWrite(c.ref); err != nil {
			return nil, err
		}
		return c, nil
	}
	return c.bindTransfer(ctx, false)
}

func (c *DataSetContext) readTransferRecord(ctx context.Context, shared bool) (*warmstorage.DataSetInfo, map[string]string, error) {
	info, md, err := c.ref.readUploadSnapshot(ctx, c.core.dataSetReader, c.core.payer, shared)
	if shared {
		err = c.core.checkSharedRecord(ctx, c.ref, err)
	}
	return info, md, err
}

func (c *DataSetContext) bindTransfer(ctx context.Context, shared bool) (*DataSetContext, error) {
	info, md, err := c.readTransferRecord(ctx, shared)
	if err != nil {
		return nil, err
	}
	target, err := (&ProviderContext{core: c.core}).bindSnapshot(c.ref, md, dataSetBinding{payer: info.Payer, shared: shared})
	if err != nil {
		return nil, c.ref.conflict(err)
	}
	return target, nil
}

func (ref DataSetRef) validateIdentity(info *warmstorage.DataSetInfo, payer common.Address) error {
	return ref.checkIdentity(info, payer, false)
}

func (ref DataSetRef) checkIdentity(info *warmstorage.DataSetInfo, payer common.Address, shared bool) error {
	if err := checkRecordID(info, ref.dataSetID, shared); err != nil {
		return err
	}
	if payer == (common.Address{}) {
		payer = info.Payer
	}
	return validateDataSetIdentity(info, payer, ref.providerID, &ref.clientDataSetID, shared)
}

func (c *DataSetContext) bindReadMode(info *warmstorage.DataSetInfo, md map[string]string) (*DataSetContext, error) {
	if err := c.ref.validateIdentity(info, c.core.expectedPayer()); err != nil {
		return nil, err
	}
	return (&ProviderContext{core: c.core}).bindSnapshot(c.ref, md, dataSetBinding{
		payer: info.Payer, endEpoch: info.PDPEndEpoch, unsupported: !info.HasDefaultStorageTerms(),
	})
}

func resolveTarget(ctx context.Context, target StorageContext) (StorageContext, error) {
	if bound, ok := target.(*DataSetContext); ok {
		return bound.resolveReadMode(ctx)
	}
	return target, nil
}

func (c *contextCore) forUpload() *contextCore {
	if c.readMode != ReadRestricted || c.uploadCheck != nil {
		return c
	}
	core := *c
	core.uploadCheck = new(uploadcheck.Scope)
	return &core
}

// Keep the check on the pipeline's private target, never on a caller's context.
func uploadTarget(target StorageContext) StorageContext {
	switch t := target.(type) {
	case *ProviderContext:
		if core := t.core.forUpload(); core != t.core {
			return &ProviderContext{core: core}
		}
	case *DataSetContext:
		if core := t.core.forUpload(); core != t.core {
			return &DataSetContext{core: core, ref: t.ref}
		}
	}
	return target
}

func (c *contextCore) checkUploadSupport(ctx context.Context) error {
	if c.readMode == ReadRestricted {
		return c.client.CheckRestrictedSupport(c.uploadCheck.Request(ctx))
	}
	return nil
}

func (c *ProviderContext) checkUploadSupport(ctx context.Context) error {
	return c.core.checkUploadSupport(ctx)
}

func (c *DataSetContext) checkUploadSupport(ctx context.Context) error {
	return c.core.checkUploadSupport(ctx)
}

func resolveTargetModes(ctx context.Context, op string, targets []StorageContext, want ReadMode) (ReadMode, error) {
	for i, target := range targets {
		resolved, err := resolveTarget(ctx, target)
		if err != nil {
			return "", fmt.Errorf("%s: target %d: %w", op, i, err)
		}
		mode, err := readModeFromMetadata(resolved.DataSetMetadata())
		if err != nil {
			return "", fmt.Errorf("%s: target %d: %w", op, i, err)
		}
		if want == "" {
			want = mode
		}
		if err := validateReadMode(op, mode, want, resolved.CDNEnabled()); err != nil {
			if ref, bound := resolved.DataSetRef(); bound {
				return "", ref.conflict(err)
			}
			return "", err
		}
		targets[i] = resolved
	}
	return want, nil
}

func validatePullAuthorization(mode ReadMode, copies int, authorize AuthorizeFunc) error {
	if mode == ReadRestricted && copies > 1 && authorize == nil {
		return fmt.Errorf("%w: restricted copies need PullAuthorization", ErrAuthorization)
	}
	if mode != ReadRestricted && authorize != nil {
		return fmt.Errorf("%w: public upload cannot use PullAuthorization", ErrAuthorization)
	}
	return nil
}

func resolveSharedTarget(ctx context.Context, parent unboundUploadTarget, ref DataSetRef) (StorageContext, error) {
	target, err := parent.forDataSet(ref)
	if err != nil {
		return nil, err
	}
	if ds, ok := target.(*DataSetContext); ok {
		target, err = ds.bindTransfer(ctx, true)
	} else {
		err = checkUploadDataSet(ctx, target.dataSetReader(), parent.ContextIdentity().Payer, ref, true)
	}
	if err != nil {
		return nil, err
	}
	if !metadataMatches(parent.DataSetMetadata(), target.DataSetMetadata()) {
		return nil, ref.conflict(fmt.Errorf("%w: shared data set metadata does not match the upload target", ErrDataSetCorrelationConflict))
	}
	if err := validateSharedAppend(ctx, target); err != nil {
		return nil, err
	}
	return target, nil
}

func validateSharedAppend(ctx context.Context, target StorageContext) error {
	ds, ok := target.(*DataSetContext)
	if !ok {
		return nil
	}
	err := ds.core.validateDataSet(ctx, "validate shared upload target", &ds.ref)
	if err == nil || validatorTransportFailure(err) {
		return err
	}
	return ds.ref.conflict(err)
}

// Replacing a provider can incur a charge. A validator's message or a
// transport error joined with a rejection cannot authorize that change.
func validatorTransportFailure(err error) bool {
	var joined interface{ Unwrap() []error }
	if errors.As(err, &joined) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if httpErr, ok := errors.AsType[rpc.HTTPError](err); ok {
		return txutil.IsRetryableHTTPStatus(httpErr.StatusCode)
	}
	if httpErr, ok := errors.AsType[*rpc.HTTPError](err); ok && httpErr != nil {
		return txutil.IsRetryableHTTPStatus(httpErr.StatusCode)
	}
	if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
		return true
	}
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EPIPE)
}
