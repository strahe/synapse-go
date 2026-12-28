package storage

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	"github.com/ethereum/go-ethereum/common"

	"github.com/strahe/synapse-go/internal/idconv"
	"github.com/strahe/synapse-go/types"
)

// NewProviderContextOptions configures an explicitly identified provider
// context. WithCDN nil inherits the Service default.
type NewProviderContextOptions struct {
	DataSetMetadata map[string]string
	ReadMode        ReadMode
	WithCDN         *bool
}

// NewDataSetContextOptions configures an explicitly identified data-set
// context. ProviderID, when set, asserts the data set's provider.
type NewDataSetContextOptions struct {
	ProviderID *types.BigInt
	// WithCDN defaults to the client preference for public data sets.
	// Restricted data sets disable CDN and reject an explicit true.
	WithCDN *bool
}

// SelectProviderContextOptions configures selection of one healthy provider.
type SelectProviderContextOptions struct {
	ExcludeProviderIDs []types.BigInt
	DataSetMetadata    map[string]string
	ReadMode           ReadMode
	WithCDN            *bool
}

// SelectUploadContextsOptions configures selection of upload targets.
type SelectUploadContextsOptions struct {
	// Copies must be positive for automatic selection. With ProviderIDs, zero
	// infers the count and a positive value must match the distinct IDs.
	Copies int
	// ProviderIDs specifies all providers in order, primary first. The first
	// occurrence of each ID wins. IDs must be nonzero. A nonempty list is
	// incompatible with ExcludeProviderIDs and ignores AllowUnendorsedPrimary.
	ProviderIDs        []types.BigInt
	ExcludeProviderIDs []types.BigInt
	DataSetMetadata    map[string]string
	ReadMode           ReadMode
	// AllowUnendorsedPrimary lets automatic selection use the full approved
	// pool for the primary without an endorsement read. By default, automatic
	// selection requires an endorsed primary.
	AllowUnendorsedPrimary bool
	WithCDN                *bool
}

// UploadContextSelection contains the targets selected for one upload.
// Only automatic selection can return a partial result.
type UploadContextSelection struct {
	// Contexts contains unique targets in primary-to-secondary order.
	Contexts []StorageContext
	// RequestedCopies is the requested copy count. With ProviderIDs it is
	// the number of distinct IDs, even when Copies was omitted.
	RequestedCopies int
	// Complete reports whether Contexts contains exactly RequestedCopies targets.
	Complete bool
}

// NewProviderContext opens a registered provider without selecting it or
// checking its current approval, activity, or endpoint health.
func (s *Service) NewProviderContext(ctx context.Context, providerID types.BigInt, opts NewProviderContextOptions) (*ProviderContext, error) {
	const op = "storage.Service.NewProviderContext"
	providerID = copyBigInt(providerID)
	if err := s.checkInit(); err != nil {
		return nil, err
	}
	if providerID.IsZero() {
		return nil, fmt.Errorf("%s: %w: zero providerID", op, ErrInvalidArgument)
	}
	if s.contextResolver == nil {
		return nil, fmt.Errorf("%s: %w: context resolver not configured", op, ErrUninitialized)
	}
	resolved, err := s.resolveNewProviderContextOptions(opts)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	storageCtx, err := s.contextResolver.ResolveProviderContext(ctx, copyBigInt(providerID), resolved)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	if err := s.validateProviderContext(op, storageCtx, providerID); err != nil {
		return nil, err
	}
	return s.uploadProvider(storageCtx).withBindingOptions(op, resolved.ReadMode, opts.DataSetMetadata, opts.WithCDN == nil)
}

// A resolver may cache the original context or serve more than one service.
func (s *Service) uploadProvider(provider *ProviderContext) *ProviderContext {
	reader := s.dsReader
	if sameDataSetReader(reader, provider.core.dataSetReader) {
		reader = nil
	}
	if provider.core.targets == s.uploadTargets() && sameDataSetReader(reader, provider.core.serviceReader) {
		return provider
	}
	core := *provider.core
	core.targets = s.uploadTargets()
	core.serviceReader = reader
	core.uploadBatcher = s.uploadBatcher
	return &ProviderContext{core: &core}
}

// A factory may share a provider across calls. Keep explicit read and CDN
// constraints on the returned context for a later ForDataSet binding.
func (c *ProviderContext) withBindingOptions(op string, mode ReadMode, metadata map[string]string, inheritCDN bool) (*ProviderContext, error) {
	read, supplied := metadata[readMetadataKey]
	if supplied && mode == "" {
		parsed, err := parseReadMode(read)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", op, err)
		}
		mode = parsed
	}
	if err := validateTargetReadMode(op, c, mode); err != nil {
		return nil, err
	}
	_, marked := metadata[cdnMetadataKey]
	inherited := c.core.withCDN && inheritCDN && !marked
	explicit := c.core.readExplicit || mode != ""
	current, present := c.core.dataSetMetadata[readMetadataKey]
	restoreRead := supplied && (!present || current != read)
	if !restoreRead && c.core.cdnInherited == inherited && c.core.readExplicit == explicit {
		return c, nil
	}
	core := *c.core
	core.cdnInherited = inherited
	core.readExplicit = explicit
	if restoreRead {
		md := c.DataSetMetadata()
		if md == nil {
			md = make(map[string]string, 1)
		}
		md[readMetadataKey] = read
		normalized, _, err := normalizedDataSetMetadata(md, core.withCDN, core.readMode)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", op, err)
		}
		core.dataSetMetadata = normalized
	}
	return &ProviderContext{core: &core}, nil
}

// NewDataSetContext opens an existing data set owned by the Service payer.
// The data set may be terminated or otherwise not currently writable.
func (s *Service) NewDataSetContext(ctx context.Context, dataSetID types.BigInt, opts NewDataSetContextOptions) (*DataSetContext, error) {
	const op = "storage.Service.NewDataSetContext"
	dataSetID = copyBigInt(dataSetID)
	if err := s.checkInit(); err != nil {
		return nil, err
	}
	if dataSetID.IsZero() {
		return nil, fmt.Errorf("%s: %w: zero dataSetID", op, ErrInvalidArgument)
	}
	if opts.ProviderID != nil && opts.ProviderID.IsZero() {
		return nil, fmt.Errorf("%s: %w: zero providerID", op, ErrInvalidArgument)
	}
	if s.contextResolver == nil {
		return nil, fmt.Errorf("%s: %w: context resolver not configured", op, ErrUninitialized)
	}
	withCDN := resolveBoolDefault(opts.WithCDN, s.defaultWithCDN)
	storageCtx, err := s.contextResolver.ResolveDataSetContext(ctx, copyBigInt(dataSetID), cloneNewDataSetContextOptions(opts))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	if err := s.validateDataSetContext(op, storageCtx, dataSetID, opts.ProviderID); err != nil {
		return nil, err
	}
	target, err := storageCtx.resolveReadMode(ctx)
	if err != nil {
		return nil, err
	}
	if target.core.readMode == ReadRestricted {
		if opts.WithCDN != nil && withCDN {
			return nil, fmt.Errorf("%s: %w: restricted data sets cannot use CDN", op, ErrInvalidArgument)
		}
		return target, nil
	}
	if target.core.withCDN != withCDN {
		core := *target.core
		core.withCDN = withCDN
		target = &DataSetContext{core: &core, ref: target.ref}
	}
	return target, nil
}

// SelectProviderContext selects one approved, active, healthy provider without
// querying or reusing an existing data set.
func (s *Service) SelectProviderContext(ctx context.Context, opts SelectProviderContextOptions) (*ProviderContext, error) {
	const op = "storage.Service.SelectProviderContext"
	if err := s.checkInit(); err != nil {
		return nil, err
	}
	if s.contextSelector == nil {
		return nil, fmt.Errorf("%s: %w: context selector not configured", op, ErrUninitialized)
	}
	resolved, err := s.resolveSelectProviderContextOptions(opts)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	storageCtx, err := s.contextSelector.SelectProviderContext(ctx, resolved)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	if err := s.validateProviderContext(op, storageCtx, storageCtxID(storageCtx)); err != nil {
		return nil, err
	}
	if err := validateExcludedStorageContexts(op, []StorageContext{storageCtx}, resolved.ExcludeProviderIDs); err != nil {
		return nil, err
	}
	return s.uploadProvider(storageCtx).withBindingOptions(op, resolved.ReadMode, opts.DataSetMetadata, opts.WithCDN == nil)
}

// SelectUploadContexts selects targets for [Service.Prepare] and
// [Service.UploadToContexts]. With ProviderIDs, it returns all requested
// targets in order or an error. Automatic selection can return a partial
// result with [InsufficientUploadContextsError].
func (s *Service) SelectUploadContexts(ctx context.Context, opts SelectUploadContextsOptions) (*UploadContextSelection, error) {
	const op = "storage.Service.SelectUploadContexts"
	if err := s.checkInit(); err != nil {
		return nil, err
	}
	if s.contextSelector == nil {
		return nil, fmt.Errorf("%s: %w: context selector not configured", op, ErrUninitialized)
	}
	resolved, err := s.resolveSelectUploadContextsOptions(opts)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	selection, selectErr := s.contextSelector.SelectUploadContexts(ctx, resolved.clone())
	explicit := len(resolved.ProviderIDs) > 0
	if selectErr != nil && (explicit || isTargetCheckError(selectErr) || !errors.Is(selectErr, ErrInsufficientUploadContexts)) {
		return nil, fmt.Errorf("%s: %w", op, selectErr)
	}
	if err := s.validateUploadContextSelection(op, selection, resolved.Copies, selectErr); err != nil {
		return nil, err
	}
	if err := validateExcludedStorageContexts(op, selection.Contexts, resolved.ExcludeProviderIDs); err != nil {
		return nil, err
	}
	if err := resolved.checkProviderOrder(selection.Contexts); err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	result := *selection
	result.Contexts = make([]StorageContext, len(selection.Contexts))
	for i, target := range selection.Contexts {
		resolvedTarget, err := resolveTarget(ctx, target)
		if err != nil {
			return nil, fmt.Errorf("%s: contexts[%d]: %w", op, i, err)
		}
		if explicit {
			if err := resolved.checkExplicitTarget(resolvedTarget); err != nil {
				return nil, fmt.Errorf("%s: contexts[%d]: %w", op, i, err)
			}
		}
		if provider, ok := resolvedTarget.(*ProviderContext); ok {
			resolvedTarget, err = s.uploadProvider(provider).withBindingOptions(op, resolved.ReadMode, opts.DataSetMetadata, opts.WithCDN == nil)
		} else {
			err = validateTargetReadMode(op, resolvedTarget, resolved.ReadMode)
		}
		if err != nil {
			return nil, err
		}
		result.Contexts[i] = resolvedTarget
	}
	if selectErr != nil {
		return &result, fmt.Errorf("%s: %w", op, selectErr)
	}
	return &result, nil
}

func (opts SelectUploadContextsOptions) checkProviderOrder(targets []StorageContext) error {
	if len(opts.ProviderIDs) == 0 {
		return nil
	}
	if len(targets) != len(opts.ProviderIDs) {
		return fmt.Errorf("%w: missing requested providers", ErrInvalidArgument)
	}
	for i, id := range opts.ProviderIDs {
		if !targets[i].ProviderID().Equal(id) {
			return fmt.Errorf("%w: contexts[%d] provider %s, want %s", ErrInvalidArgument, i, targets[i].ProviderID(), id)
		}
	}
	return nil
}

func (opts SelectUploadContextsOptions) checkExplicitTarget(target StorageContext) error {
	if !metadataMatches(target.DataSetMetadata(), opts.DataSetMetadata) || target.CDNEnabled() != resolveBoolDefault(opts.WithCDN, false) {
		return fmt.Errorf("%w: target does not match requested data-set metadata or CDN setting", ErrInvalidArgument)
	}
	if ref, bound := target.DataSetRef(); bound {
		ds, ok := target.(*DataSetContext)
		if !ok {
			return fmt.Errorf("%w: unverified data-set context", ErrInvalidArgument)
		}
		return ds.core.checkBoundWrite(ref)
	}
	if target.GetProviderInfo().Payee == (common.Address{}) {
		return fmt.Errorf("%w: zero provider payee", ErrInvalidArgument)
	}
	return nil
}

func validateTargetReadMode(op string, target StorageContext, want ReadMode) error {
	got, err := readModeFromMetadata(target.DataSetMetadata())
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	return validateReadMode(op, got, want, target.CDNEnabled())
}

func validateReadMode(op string, got, want ReadMode, withCDN bool) error {
	if want == "" {
		want = ReadPublic
	}
	if got != want || (got == ReadRestricted && withCDN) {
		return fmt.Errorf("%s: %w: target does not match requested read mode", op, ErrInvalidArgument)
	}
	return nil
}

func (s *Service) resolveNewProviderContextOptions(opts NewProviderContextOptions) (NewProviderContextOptions, error) {
	withCDN := resolveBoolDefault(opts.WithCDN, s.defaultWithCDN)
	metadata := opts.DataSetMetadata
	if s.source != "" {
		metadata = s.withSourceMetadata(&UploadOptions{DataSetMetadata: metadata}).DataSetMetadata
	}
	metadata, mode, err := normalizedDataSetMetadata(metadata, withCDN, opts.ReadMode)
	if err != nil {
		return NewProviderContextOptions{}, err
	}
	if _, ok := metadata[readMetadataKey]; ok {
		opts.ReadMode = mode
	}
	return NewProviderContextOptions{
		DataSetMetadata: metadata,
		ReadMode:        opts.ReadMode,
		WithCDN:         &withCDN,
	}, nil
}

func (s *Service) resolveSelectProviderContextOptions(opts SelectProviderContextOptions) (SelectProviderContextOptions, error) {
	if err := validateNonZeroIDs("ExcludeProviderID", opts.ExcludeProviderIDs...); err != nil {
		return SelectProviderContextOptions{}, err
	}
	providerOpts, err := s.resolveNewProviderContextOptions(NewProviderContextOptions{
		DataSetMetadata: opts.DataSetMetadata,
		ReadMode:        opts.ReadMode,
		WithCDN:         opts.WithCDN,
	})
	if err != nil {
		return SelectProviderContextOptions{}, err
	}
	return SelectProviderContextOptions{
		ExcludeProviderIDs: cloneBigIntSlice(opts.ExcludeProviderIDs),
		DataSetMetadata:    providerOpts.DataSetMetadata,
		ReadMode:           providerOpts.ReadMode,
		WithCDN:            providerOpts.WithCDN,
	}, nil
}

func (opts SelectUploadContextsOptions) clone() SelectUploadContextsOptions {
	opts.ProviderIDs = cloneBigIntSlice(opts.ProviderIDs)
	opts.ExcludeProviderIDs = cloneBigIntSlice(opts.ExcludeProviderIDs)
	opts.DataSetMetadata = cloneStringMap(opts.DataSetMetadata)
	opts.WithCDN = copyBoolPtr(opts.WithCDN)
	return opts
}

func (opts *SelectUploadContextsOptions) normalizeProviders() error {
	if len(opts.ProviderIDs) == 0 {
		if opts.Copies <= 0 {
			return fmt.Errorf("%w: Copies must be greater than zero", ErrInvalidArgument)
		}
		return nil
	}
	if len(opts.ExcludeProviderIDs) != 0 {
		return fmt.Errorf("%w: ProviderIDs and ExcludeProviderIDs are mutually exclusive", ErrInvalidArgument)
	}
	if err := validateNonZeroIDs("providerID", opts.ProviderIDs...); err != nil {
		return err
	}
	opts.ProviderIDs = dedupeIDs(opts.ProviderIDs)
	if opts.Copies != 0 && opts.Copies != len(opts.ProviderIDs) {
		return fmt.Errorf("%w: Copies must match the number of distinct ProviderIDs", ErrInvalidArgument)
	}
	opts.Copies = len(opts.ProviderIDs)
	opts.AllowUnendorsedPrimary = false
	return nil
}

func (s *Service) resolveSelectUploadContextsOptions(opts SelectUploadContextsOptions) (SelectUploadContextsOptions, error) {
	if err := opts.normalizeProviders(); err != nil {
		return SelectUploadContextsOptions{}, err
	}
	providerOpts, err := s.resolveSelectProviderContextOptions(SelectProviderContextOptions{
		ExcludeProviderIDs: opts.ExcludeProviderIDs,
		DataSetMetadata:    opts.DataSetMetadata,
		ReadMode:           opts.ReadMode,
		WithCDN:            opts.WithCDN,
	})
	if err != nil {
		return SelectUploadContextsOptions{}, err
	}
	return SelectUploadContextsOptions{
		Copies:                 opts.Copies,
		ProviderIDs:            opts.ProviderIDs,
		ExcludeProviderIDs:     providerOpts.ExcludeProviderIDs,
		DataSetMetadata:        providerOpts.DataSetMetadata,
		ReadMode:               providerOpts.ReadMode,
		AllowUnendorsedPrimary: opts.AllowUnendorsedPrimary,
		WithCDN:                providerOpts.WithCDN,
	}, nil
}

func cloneNewDataSetContextOptions(opts NewDataSetContextOptions) NewDataSetContextOptions {
	return NewDataSetContextOptions{
		ProviderID: copyBigIntPtr(opts.ProviderID),
		WithCDN:    copyBoolPtr(opts.WithCDN),
	}
}

func resolveBoolDefault(value *bool, fallback bool) bool {
	if value == nil {
		return fallback
	}
	return *value
}

func boolPtr(value bool) *bool {
	out := value
	return &out
}

func copyBoolPtr(value *bool) *bool {
	if value == nil {
		return nil
	}
	return boolPtr(*value)
}

func (s *Service) validateProviderContext(op string, storageCtx *ProviderContext, providerID types.BigInt) error {
	if storageCtx == nil || storageCtx.core == nil {
		return fmt.Errorf("%s: %w: resolver returned nil provider context", op, ErrInvalidArgument)
	}
	if providerID.IsZero() || !storageCtx.ProviderID().Equal(providerID) {
		return fmt.Errorf("%s: %w: resolver returned providerID %s, want %s", op, ErrInvalidArgument, storageCtx.ProviderID().String(), providerID.String())
	}
	if _, bound := storageCtx.DataSetRef(); bound {
		return fmt.Errorf("%s: %w: resolver returned a bound provider context", op, ErrInvalidArgument)
	}
	return s.validateContextIdentity(op, storageCtx)
}

func (s *Service) validateDataSetContext(op string, storageCtx *DataSetContext, dataSetID types.BigInt, providerID *types.BigInt) error {
	if storageCtx == nil || storageCtx.core == nil {
		return fmt.Errorf("%s: %w: resolver returned nil data-set context", op, ErrInvalidArgument)
	}
	ref, bound := storageCtx.DataSetRef()
	if !bound || !ref.valid() || !ref.dataSetID.Equal(dataSetID) {
		return fmt.Errorf("%s: %w: resolver returned the wrong data-set target", op, ErrInvalidArgument)
	}
	if providerID != nil && !ref.providerID.Equal(*providerID) {
		return fmt.Errorf("%s: %w: data set providerID %s does not match requested providerID %s", op, ErrInvalidArgument, ref.providerID.String(), providerID.String())
	}
	if !storageCtx.ProviderID().Equal(ref.providerID) {
		return fmt.Errorf("%s: %w: context provider does not match data-set ref", op, ErrInvalidArgument)
	}
	return s.validateContextIdentity(op, storageCtx)
}

func (s *Service) validateContextIdentity(op string, storageCtx StorageContext) error {
	if isNilStorageContext(storageCtx) {
		return fmt.Errorf("%s: %w: nil storage context", op, ErrInvalidArgument)
	}
	if s.payerAddr == (common.Address{}) || !s.chainID.IsValid() || s.recordKeeper == (common.Address{}) {
		return fmt.Errorf("%s: %w: service identity is incomplete (payer, chain, and record keeper)", op, ErrInvalidArgument)
	}
	identity := storageCtx.ContextIdentity()
	if identity.Payer == s.payerAddr && identity.ChainID == s.chainID && identity.RecordKeeper == s.recordKeeper {
		return nil
	}
	return fmt.Errorf("%s: %w: context identity does not match service payer, chain, and record keeper", op, ErrInvalidArgument)
}

func (s *Service) validateUploadContextSelection(op string, selection *UploadContextSelection, requested int, selectionErr error) error {
	if selection == nil {
		return fmt.Errorf("%s: %w: selector returned nil selection", op, ErrInvalidArgument)
	}
	if selection.RequestedCopies != requested {
		return fmt.Errorf("%s: %w: selection requestedCopies %d, want %d", op, ErrInvalidArgument, selection.RequestedCopies, requested)
	}
	if err := s.validateStorageContexts(op, selection.Contexts); err != nil {
		return err
	}
	partial := errors.Is(selectionErr, ErrInsufficientUploadContexts)
	if partial {
		var insufficient *InsufficientUploadContextsError
		if !errors.As(selectionErr, &insufficient) || insufficient.Requested != requested || insufficient.Available != len(selection.Contexts) || len(selection.Contexts) == 0 || len(selection.Contexts) >= requested || selection.Complete {
			return fmt.Errorf("%s: %w: inconsistent partial selection", op, ErrInvalidArgument)
		}
		return nil
	}
	if !selection.Complete || len(selection.Contexts) != requested {
		return fmt.Errorf("%s: %w: inconsistent complete selection", op, ErrInvalidArgument)
	}
	return nil
}

func (s *Service) validateStorageContexts(op string, contexts []StorageContext) error {
	if len(contexts) == 0 {
		return fmt.Errorf("%s: %w: no storage contexts", op, ErrInvalidArgument)
	}
	seen := make(map[string]struct{}, len(contexts))
	for i, storageCtx := range contexts {
		if isNilStorageContext(storageCtx) {
			return fmt.Errorf("%s: %w: nil storage context at index %d", op, ErrInvalidArgument, i)
		}
		providerID := storageCtx.ProviderID()
		if providerID.IsZero() {
			return fmt.Errorf("%s: %w: zero providerID at index %d", op, ErrInvalidArgument, i)
		}
		key := idconv.Key(providerID)
		if _, exists := seen[key]; exists {
			return fmt.Errorf("%s: %w: duplicate providerID %s", op, ErrInvalidArgument, providerID.String())
		}
		seen[key] = struct{}{}
		if ref, bound := storageCtx.DataSetRef(); bound {
			if !ref.valid() || !ref.providerID.Equal(providerID) {
				return fmt.Errorf("%s: %w: invalid data-set ref at index %d", op, ErrInvalidArgument, i)
			}
		}
		if err := s.validateContextIdentity(op, storageCtx); err != nil {
			return err
		}
	}
	return nil
}

func isNilStorageContext(storageCtx StorageContext) bool {
	if storageCtx == nil {
		return true
	}
	switch c := storageCtx.(type) {
	case *ProviderContext:
		return c == nil || c.core == nil
	case *DataSetContext:
		return c == nil || c.core == nil
	}
	value := reflect.ValueOf(storageCtx)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return value.IsNil()
	default:
		return false
	}
}

func storageCtxID(storageCtx *ProviderContext) types.BigInt {
	if storageCtx == nil || storageCtx.core == nil {
		return types.BigInt{}
	}
	return storageCtx.ProviderID()
}

func validateNonZeroIDs(name string, ids ...types.BigInt) error {
	for _, id := range ids {
		if id.IsZero() {
			return fmt.Errorf("%w: zero %s", ErrInvalidArgument, name)
		}
	}
	return nil
}

func cloneBigIntSlice(ids []types.BigInt) []types.BigInt {
	if len(ids) == 0 {
		return nil
	}
	out := make([]types.BigInt, len(ids))
	for i, id := range ids {
		out[i] = copyBigInt(id)
	}
	return out
}

func validateExcludedStorageContexts(op string, contexts []StorageContext, excluded []types.BigInt) error {
	if len(excluded) == 0 {
		return nil
	}
	excludedSet := make(map[string]struct{}, len(excluded))
	for _, providerID := range excluded {
		excludedSet[idconv.Key(providerID)] = struct{}{}
	}
	for _, storageCtx := range contexts {
		if _, found := excludedSet[idconv.Key(storageCtx.ProviderID())]; found {
			return fmt.Errorf("%s: %w: selector returned excluded providerID %s", op, ErrInvalidArgument, storageCtx.ProviderID().String())
		}
	}
	return nil
}

func (s *Service) validateUploadReplacement(op string, replacement StorageContext, usedProviders map[string]types.BigInt, excluded []types.BigInt) error {
	if err := s.validateStorageContexts(op, []StorageContext{replacement}); err != nil {
		return err
	}
	if err := validateExcludedStorageContexts(op, []StorageContext{replacement}, excluded); err != nil {
		return err
	}
	id := replacement.ProviderID()
	if _, exists := usedProviders[idconv.Key(id)]; exists {
		return fmt.Errorf("%s: %w: duplicate providerID %s", op, ErrInvalidArgument, id.String())
	}
	return nil
}
