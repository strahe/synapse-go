package storage

import (
	"context"
	"fmt"
	"strings"

	"github.com/ethereum/go-ethereum/common"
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

// WithReadMode sets the read mode for a new data set. A conflicting read
// metadata value is invalid. Existing data sets use their on-chain mode.
func WithReadMode(mode ReadMode) ContextOption {
	return func(c *contextCore) { c.readMode = mode }
}

func parseReadMode(raw string) (ReadMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(ReadPublic):
		return ReadPublic, nil
	case string(ReadRestricted):
		return ReadRestricted, nil
	default:
		return "", fmt.Errorf("%w: read must be public or restricted", ErrInvalidArgument)
	}
}

func readModeFromMetadata(metadata map[string]string) (ReadMode, error) {
	return parseReadMode(metadata[readMetadataKey])
}

func normalizedDataSetMetadata(metadata map[string]string, withCDN bool, mode ReadMode) (map[string]string, error) {
	if mode != "" && mode != ReadPublic && mode != ReadRestricted {
		return nil, fmt.Errorf("%w: invalid ReadMode", ErrInvalidArgument)
	}
	value, present := metadata[readMetadataKey]
	parsed, err := parseReadMode(value)
	if err != nil {
		return nil, err
	}
	if present && mode != "" && mode != parsed {
		return nil, fmt.Errorf("%w: ReadMode conflicts with read metadata", ErrInvalidArgument)
	}
	if _, exists := metadata[cdnMetadataKey]; exists && !withCDN {
		return nil, fmt.Errorf("%w: withCDN metadata requires CDN to be enabled", ErrInvalidArgument)
	}
	restricted := mode == ReadRestricted || parsed == ReadRestricted
	if restricted && withCDN {
		return nil, fmt.Errorf("%w: restricted data sets cannot use CDN", ErrInvalidArgument)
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
		return nil, fmt.Errorf("%w: too many data set metadata keys", ErrInvalidArgument)
	}
	return out, nil
}

// DataSetSnapshotReader returns the record and metadata from one chain state.
// A missing data set must return an error. A nil metadata map is not a snapshot.
type DataSetSnapshotReader interface {
	GetDataSetWithMetadata(context.Context, types.BigInt) (*warmstorage.DataSetInfo, map[string]string, error)
}

func readDataSetSnapshot(ctx context.Context, reader any, id types.BigInt) (*warmstorage.DataSetInfo, map[string]string, error) {
	r, ok := reader.(DataSetSnapshotReader)
	if !ok || normalizeOptional(r) == nil {
		return nil, nil, fmt.Errorf("%w: a DataSetSnapshotReader is required for data set %s", ErrUninitialized, id)
	}
	info, md, err := r.GetDataSetWithMetadata(ctx, id)
	if err != nil {
		return nil, nil, fmt.Errorf("read data set %s: %w", id, err)
	}
	if info == nil || !info.DataSetID.Equal(id) || md == nil {
		return nil, nil, fmt.Errorf("%w: incomplete snapshot for data set %s", ErrDataSetUnavailable, id)
	}
	return info, md, nil
}

func (c *ProviderContext) bindSnapshot(ref DataSetRef, metadata map[string]string) (*DataSetContext, error) {
	target, err := c.ForDataSet(ref)
	if err != nil {
		return nil, err
	}
	mode, err := readModeFromMetadata(metadata)
	if err != nil {
		return nil, err
	}
	if c.core.readExplicit && c.core.readMode != mode {
		return nil, fmt.Errorf("%w: read mode does not match data set %s", ErrInvalidArgument, ref.dataSetID)
	}
	if _, cdn := metadata[cdnMetadataKey]; mode == ReadRestricted && (cdn || c.core.withCDN) {
		return nil, fmt.Errorf("%w: restricted data sets cannot use CDN", ErrInvalidArgument)
	}
	core := *c.core
	core.readMode = mode
	core.dataSetMetadata = cloneStringMap(metadata)
	target.core = &core
	core.readConfirmed = true
	return target, nil
}

func (c *DataSetContext) resolveReadMode(ctx context.Context) (*DataSetContext, error) {
	if c == nil || c.core == nil {
		return nil, fmt.Errorf("%w: nil data set context", ErrInvalidArgument)
	}
	if c.core.readConfirmed {
		return c, nil
	}
	info, md, err := readDataSetSnapshot(ctx, c.core.dataSetReader, c.ref.dataSetID)
	if err != nil {
		return nil, err
	}
	return c.bindReadMode(info, md)
}

func (c *DataSetContext) bindReadMode(info *warmstorage.DataSetInfo, md map[string]string) (*DataSetContext, error) {
	payer := c.core.payer
	if payer == (common.Address{}) {
		payer = info.Payer
	}
	if err := validateDataSetIdentity(info, payer, c.ref.providerID, &c.ref.clientDataSetID); err != nil {
		return nil, err
	}
	return (&ProviderContext{core: c.core}).bindSnapshot(c.ref, md)
}

func resolveTarget(ctx context.Context, target StorageContext) (StorageContext, error) {
	if bound, ok := target.(*DataSetContext); ok {
		return bound.resolveReadMode(ctx)
	}
	return target, nil
}

func (c *contextCore) checkUploadSupport(ctx context.Context) error {
	if c.readMode == ReadRestricted {
		return c.client.CheckRestrictedSupport(ctx)
	}
	return nil
}

func (c *ProviderContext) checkUploadSupport(ctx context.Context) error {
	return c.core.checkUploadSupport(ctx)
}

func (c *DataSetContext) checkUploadSupport(ctx context.Context) error {
	return c.core.checkUploadSupport(ctx)
}

func resolveUploadTargets(ctx context.Context, op string, targets []StorageContext, want ReadMode) error {
	for i, target := range targets {
		resolved, err := resolveTarget(ctx, target)
		if err != nil {
			return fmt.Errorf("%s: target %d: %w", op, i, err)
		}
		if want == "" {
			want, err = readModeFromMetadata(resolved.DataSetMetadata())
			if err != nil {
				return err
			}
		}
		if err := validateTargetReadMode(op, resolved, want); err != nil {
			return err
		}
		targets[i] = resolved
	}
	if want == ReadRestricted {
		for i, target := range targets {
			if err := target.checkUploadSupport(ctx); err != nil {
				return fmt.Errorf("%s: target %d: %w", op, i, err)
			}
		}
	}
	return nil
}

func resolveSharedTarget(ctx context.Context, parent uploadBatchUnboundTarget, ref DataSetRef) (StorageContext, error) {
	target, err := parent.forDataSet(ref)
	if err != nil {
		return nil, err
	}
	target, err = resolveTarget(ctx, target)
	if err != nil {
		return nil, err
	}
	if !metadataMatches(parent.DataSetMetadata(), target.DataSetMetadata()) {
		return nil, fmt.Errorf("%w: shared data set metadata does not match the upload target", ErrDataSetCorrelationConflict)
	}
	return target, nil
}
