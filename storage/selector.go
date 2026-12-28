package storage

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"golang.org/x/sync/errgroup"

	"github.com/strahe/synapse-go/internal/contracts/pdpverifier"
	"github.com/strahe/synapse-go/internal/idconv"
	"github.com/strahe/synapse-go/internal/redact"
	"github.com/strahe/synapse-go/internal/retry"
	"github.com/strahe/synapse-go/internal/txutil"
	"github.com/strahe/synapse-go/pdp"
	"github.com/strahe/synapse-go/spregistry"
	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

// selectorListPageSize mirrors warmstorage's IterateAll* page size so resolver
// scans remain explicit after ListOptions started rejecting Limit==0.
const selectorListPageSize = 100

const selectorRetryInitialDelay = 200 * time.Millisecond

const providerPingTimeout = 8 * time.Second

const providerPingConcurrency = 16

const resolveConcurrency = 10

type autoSelectCandidate struct {
	resolvedUploadContext
	probed   bool
	probeErr error
}

type providerProbeState uint8

const (
	providerProbePending providerProbeState = iota
	providerProbeHealthy
	providerProbeUnhealthy
	providerProbeSelectionError
)

type providerProbeResult struct {
	index int
	err   error
}

// Each provider has one candidate per selection. The primary and secondary
// phases run sequentially, so the second can reuse completed probes.
func (c *autoSelectCandidate) probe(ctx context.Context, r *ServiceResolver) error {
	if c.probed {
		return c.probeErr
	}
	pingCtx, cancelPing := context.WithTimeout(ctx, providerPingTimeout)
	err := r.providerPing(pingCtx, c.Provider.ServiceURL)
	cancelPing()
	if err == nil && c.checkedContext != nil && c.DataSet != nil {
		err = r.confirmSelection(ctx, c.resolvedUploadContext)
	}
	if err == nil && c.checkedContext != nil {
		versionCtx, cancelVersion := context.WithTimeout(ctx, providerPingTimeout)
		err = c.checkedContext.checkUploadSupport(versionCtx)
		cancelVersion()
	}
	// Discard a speculative result canceled by the primary selection.
	if ctx.Err() == nil {
		c.probed, c.probeErr = true, err
	}
	return err
}

// PDPProviderSource provides registry data to ServiceResolver. The root Client
// supplies spregistry.Service.
type PDPProviderSource interface {
	GetPDPProvider(context.Context, types.BigInt) (*spregistry.PDPProvider, error)
	SelectActivePDPProviders(context.Context, spregistry.ProviderFilter) ([]spregistry.PDPProvider, error)
}

// EndorsedProviderSource supplies the ordered provider IDs eligible to act as
// automatic upload primaries. The root Client supplies spregistry.Service.
// Implementations must be safe for concurrent
// use. A nil slice with a nil error is an empty endorsement set; query and
// decoding errors must be returned without being converted to an empty set.
type EndorsedProviderSource interface {
	GetEndorsedProviderIDs(context.Context) ([]types.BigInt, error)
}

// DataSetCatalog provides data-set records to ServiceResolver. Opening or
// reusing an existing data set also requires [DataSetSnapshotReader].
// The root Client supplies [warmstorage.Service] for both.
type DataSetCatalog interface {
	GetApprovedProviderIDs(context.Context, types.ListOptions) ([]types.BigInt, error)
	GetClientDataSets(context.Context, common.Address, types.ListOptions) ([]*warmstorage.DataSetInfo, error)
	GetDataSet(context.Context, types.BigInt) (*warmstorage.DataSetInfo, error)
	GetAllDataSetMetadata(context.Context, types.BigInt) (map[string]string, error)
}

type dataSetActivityReader interface {
	HasActivePieces(context.Context, types.BigInt) (bool, error)
}

type pdpVerifierAddressReader interface {
	PDPVerifierAddress() common.Address
}

// resolvedUploadContext is the pre-selection result for one provider copy.
type resolvedUploadContext struct {
	Provider        Provider
	DataSet         *DataSetRef       // nil when a new data set will be created
	DataSetMetadata map[string]string // metadata carried into the new data set if created
	checkedContext  *ProviderContext
}

// ContextFactoryOptions configures construction of one provider context.
type ContextFactoryOptions struct {
	// LegacyPieceStorageIDLimit is the first compact data set ID; zero is unknown.
	LegacyPieceStorageIDLimit uint64
	DataSetMetadata           map[string]string
	ReadMode                  ReadMode
	WithCDN                   bool
}

// ContextFactory builds an unbound immutable provider context.
type ContextFactory func(Provider, ContextFactoryOptions) (*ProviderContext, error)

// ServiceResolverOptions configures a ServiceResolver.
type ServiceResolverOptions struct {
	// LegacyPieceStorageIDLimit enables compact-first reuse for this deployment.
	// Zero preserves the existing layout-independent selection order.
	LegacyPieceStorageIDLimit uint64
	// Payer is the EVM address assigned to contexts created by this resolver.
	// Set it to the paying account, not a delegated Storage signer address.
	Payer      common.Address
	SPRegistry PDPProviderSource
	// Endorsements is required only when automatic upload selection uses its
	// default endorsed-primary policy. It may be nil when callers always set
	// AllowUnendorsedPrimary or use explicit provider contexts.
	Endorsements EndorsedProviderSource
	WarmStorage  DataSetCatalog
	// CDNRetriever retrieves pieces for Payer without requiring an active
	// provider. nil limits data-set downloads to active providers.
	CDNRetriever     CDNRetriever
	DataSetValidator DataSetValidator
	DataSetDetails   DataSetDetailsCatalog
	// ProviderPing checks one automatically selected provider endpoint. The
	// resolver may call it concurrently for up to 16 candidates per selection;
	// concurrent selections have independent limits. Each call receives a
	// context whose deadline is no later than eight seconds; a shorter parent
	// deadline takes precedence. Implementations must be safe for concurrent use
	// and honor the context. nil uses [pdp.Client.Ping] with up to two retries for
	// transient failures.
	ProviderPing func(context.Context, string) error
	// NewContext builds contexts for selected providers. Restricted selection
	// checks candidate versions through their own PDP clients. With ProviderIDs,
	// the factory must preserve the registered provider and PDP endpoint,
	// and any configured payer must match Payer.
	NewContext ContextFactory
}

// ServiceResolver opens explicit targets and selects providers and data sets
// for uploads. With a known cutoff, compact matches precede legacy matches.
// Within each layout, active pieces precede empty matches when the catalog
// reports activity. Automatic selection keeps provider order within each
// layout group. Explicit selection keeps the caller's provider order.
type ServiceResolver struct {
	legacyPieceStorageIDLimit uint64
	payer                     common.Address
	spRegistry                PDPProviderSource
	endorsements              EndorsedProviderSource
	warmStorage               DataSetCatalog
	cdnRetriever              CDNRetriever
	dataSetActivity           dataSetActivityReader
	dataSetValidator          DataSetValidator
	dataSetDetails            DataSetDetailsCatalog
	providerPing              func(context.Context, string) error
	newContext                ContextFactory
	uploading                 bool
}

// Only automatic selection is part of an ongoing upload. Standalone selection
// returns reusable contexts that must recheck the provider on each upload.
func resolverForUpload(resolver UploadResolver) UploadResolver {
	if r, ok := resolver.(*ServiceResolver); ok {
		copy := *r
		copy.uploading = true
		return &copy
	}
	return resolver
}

var (
	_ PDPProviderSource        = (*spregistry.Service)(nil)
	_ EndorsedProviderSource   = (*spregistry.Service)(nil)
	_ DataSetCatalog           = (*warmstorage.Service)(nil)
	_ dataSetActivityReader    = (*warmstorage.Service)(nil)
	_ pdpVerifierAddressReader = (*warmstorage.Service)(nil)
	_ DataSetValidator         = (*warmstorage.Service)(nil)
	_ DataSetDetailsCatalog    = (*warmstorage.Service)(nil)
	_ UploadResolver           = (*ServiceResolver)(nil)
	_ ContextResolver          = (*ServiceResolver)(nil)
	_ ContextSelector          = (*ServiceResolver)(nil)
	_ ProviderResolver         = (*ServiceResolver)(nil)
)

// NewServiceResolver constructs a ServiceResolver. Payer, SPRegistry,
// WarmStorage, and NewContext are required. DataSetValidator, DataSetDetails,
// and active-piece reads are auto-detected from WarmStorage when available.
// For explicit providers, a matching data set from the basic catalog requires
// a DataSetValidator. ProviderPing is optional and defaults to a PDP
// ping with up to two retries for transient failures.
func NewServiceResolver(opts ServiceResolverOptions) (*ServiceResolver, error) {
	if opts.Payer == (common.Address{}) {
		return nil, fmt.Errorf("storage.NewServiceResolver: %w: zero payer", ErrInvalidArgument)
	}
	if opts.SPRegistry == nil {
		return nil, fmt.Errorf("storage.NewServiceResolver: %w: nil SPRegistry", ErrInvalidArgument)
	}
	if opts.WarmStorage == nil {
		return nil, fmt.Errorf("storage.NewServiceResolver: %w: nil WarmStorage", ErrInvalidArgument)
	}
	if opts.NewContext == nil {
		return nil, fmt.Errorf("storage.NewServiceResolver: %w: nil NewContext", ErrInvalidArgument)
	}
	validator := normalizeOptional(opts.DataSetValidator)
	if validator == nil {
		validator, _ = opts.WarmStorage.(DataSetValidator)
	}
	details := normalizeOptional(opts.DataSetDetails)
	if details == nil {
		details, _ = opts.WarmStorage.(DataSetDetailsCatalog)
	}
	activity, _ := opts.WarmStorage.(dataSetActivityReader)
	if addresses, ok := opts.WarmStorage.(pdpVerifierAddressReader); ok {
		addresses = normalizeOptional(addresses)
		if addresses != nil && addresses.PDPVerifierAddress() == (common.Address{}) {
			activity = nil
		}
	}
	providerPing := opts.ProviderPing
	if providerPing == nil {
		providerPing = defaultProviderPing
	}
	return &ServiceResolver{
		legacyPieceStorageIDLimit: opts.LegacyPieceStorageIDLimit,
		payer:                     opts.Payer,
		spRegistry:                opts.SPRegistry,
		endorsements:              normalizeOptional(opts.Endorsements),
		warmStorage:               opts.WarmStorage,
		cdnRetriever:              normalizeOptional(opts.CDNRetriever),
		dataSetActivity:           activity,
		dataSetValidator:          normalizeOptional(validator),
		dataSetDetails:            normalizeOptional(details),
		providerPing:              providerPing,
		newContext:                opts.NewContext,
	}, nil
}

func defaultProviderPing(ctx context.Context, serviceURL string) error {
	client, err := pdp.New(serviceURL, pdp.WithMaxRetries(2))
	if err != nil {
		return err
	}
	return client.Ping(ctx)
}

// ResolveProvider resolves one PDP provider by ID.
func (r *ServiceResolver) ResolveProvider(ctx context.Context, providerID types.BigInt) (Provider, error) {
	if providerID.IsZero() {
		return Provider{}, fmt.Errorf("storage.ServiceResolver.ResolveProvider: %w: zero providerID", ErrInvalidArgument)
	}
	provider, err := r.spRegistry.GetPDPProvider(ctx, providerID)
	if err != nil {
		return Provider{}, fmt.Errorf("storage.ServiceResolver.ResolveProvider: %w", err)
	}
	if provider == nil {
		return Provider{}, fmt.Errorf("storage.ServiceResolver.ResolveProvider: nil provider")
	}
	return buildProvider(*provider), nil
}

// ResolveProviderContext opens a registered provider without selection checks.
func (r *ServiceResolver) ResolveProviderContext(ctx context.Context, providerID types.BigInt, opts NewProviderContextOptions) (*ProviderContext, error) {
	const op = "storage.ServiceResolver.ResolveProviderContext"
	providerID = copyBigInt(providerID)
	withCDN := resolveBoolDefault(opts.WithCDN, false)
	metadata, _, err := normalizedDataSetMetadata(opts.DataSetMetadata, withCDN, opts.ReadMode)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	provider, err := r.ResolveProvider(ctx, providerID)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	return r.buildProviderContext(op, provider, ContextFactoryOptions{
		DataSetMetadata: metadata,
		ReadMode:        opts.ReadMode,
		WithCDN:         withCDN,
	})
}

// ResolveDataSetContext opens an existing payer-owned data set without
// requiring it to be writable.
func (r *ServiceResolver) ResolveDataSetContext(ctx context.Context, dataSetID types.BigInt, opts NewDataSetContextOptions) (*DataSetContext, error) {
	const op = "storage.ServiceResolver.ResolveDataSetContext"
	dataSetID = copyBigInt(dataSetID)
	opts = cloneNewDataSetContextOptions(opts)
	if dataSetID.IsZero() {
		return nil, fmt.Errorf("%s: %w: zero dataSetID", op, ErrInvalidArgument)
	}
	dataSet, metadata, err := readDataSetSnapshot(ctx, r.warmStorage, dataSetID)
	if err != nil {
		return nil, fmt.Errorf("%s: get data set %s: %w", op, dataSetID.String(), err)
	}
	if dataSet.Payer != r.payer {
		return nil, fmt.Errorf("%s: %w: data set %s is not owned by payer %s", op, ErrInvalidArgument, dataSetID.String(), r.payer.Hex())
	}
	if dataSet.ProviderID.IsZero() {
		return nil, fmt.Errorf("%s: %w: data set has zero providerID", op, ErrInvalidArgument)
	}
	if opts.ProviderID != nil && !dataSet.ProviderID.Equal(*opts.ProviderID) {
		return nil, fmt.Errorf("%s: %w: data set providerID %s does not match requested providerID %s", op, ErrInvalidArgument, dataSet.ProviderID.String(), opts.ProviderID.String())
	}
	provider, err := r.ResolveProvider(ctx, dataSet.ProviderID)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	withCDN := resolveBoolDefault(opts.WithCDN, false)
	providerCtx, err := r.providerContextFromFactory(op, provider, ContextFactoryOptions{WithCDN: withCDN})
	if err != nil {
		return nil, err
	}
	ref, err := NewDataSetRef(dataSet.ProviderID, dataSetID, dataSet.ClientDataSetID)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	target, err := (&DataSetContext{core: providerCtx.core, ref: ref}).bindReadMode(dataSet, metadata)
	if err != nil {
		return nil, err
	}
	if withCDN && target.core.readMode == ReadRestricted {
		return nil, fmt.Errorf("%s: %w: restricted data sets cannot use CDN", op, ErrInvalidArgument)
	}
	return target, nil
}

// SelectProviderContext selects one approved, active, healthy provider and
// returns it without a data-set binding.
func (r *ServiceResolver) SelectProviderContext(ctx context.Context, opts SelectProviderContextOptions) (*ProviderContext, error) {
	const op = "storage.ServiceResolver.SelectProviderContext"
	opts = SelectProviderContextOptions{
		ExcludeProviderIDs: cloneBigIntSlice(opts.ExcludeProviderIDs),
		DataSetMetadata:    cloneStringMap(opts.DataSetMetadata),
		ReadMode:           opts.ReadMode,
		WithCDN:            copyBoolPtr(opts.WithCDN),
	}
	selections, err := r.selectWithRetry(ctx, SelectUploadContextsOptions{
		Copies:                 1,
		ExcludeProviderIDs:     cloneBigIntSlice(opts.ExcludeProviderIDs),
		DataSetMetadata:        cloneStringMap(opts.DataSetMetadata),
		ReadMode:               opts.ReadMode,
		AllowUnendorsedPrimary: true,
		WithCDN:                copyBoolPtr(opts.WithCDN),
	}, false)
	if err != nil {
		return nil, err
	}
	if len(selections) == 0 {
		return nil, errors.New(op + ": no provider selected")
	}
	if selections[0].checkedContext != nil {
		return selections[0].checkedContext, nil
	}
	return r.buildProviderContext(op, selections[0].Provider, ContextFactoryOptions{
		DataSetMetadata: cloneStringMap(selections[0].DataSetMetadata),
		ReadMode:        opts.ReadMode,
		WithCDN:         resolveBoolDefault(opts.WithCDN, false),
	})
}

// SelectUploadContexts reuses writable data sets with default storage terms.
// ProviderIDs fixes the provider order and bypasses automatic approval,
// endorsement and ping checks. Restricted targets still require a compatible
// provider version.
func (r *ServiceResolver) SelectUploadContexts(ctx context.Context, opts SelectUploadContextsOptions) (*UploadContextSelection, error) {
	const op = "storage.ServiceResolver.SelectUploadContexts"
	opts = opts.clone()
	if err := opts.normalizeProviders(); err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	if len(opts.ProviderIDs) > 0 {
		metadata, mode, err := normalizedDataSetMetadata(opts.DataSetMetadata, resolveBoolDefault(opts.WithCDN, false), opts.ReadMode)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", op, err)
		}
		opts.DataSetMetadata = metadata
		if _, specified := metadata[readMetadataKey]; specified {
			opts.ReadMode = mode
		}
	}
	selections, err := r.selectWithRetry(ctx, opts, true)
	if err != nil {
		return nil, err
	}
	contexts, err := r.buildStorageContexts(op, selections, opts)
	if err != nil {
		return nil, err
	}
	if len(opts.ProviderIDs) > 0 {
		for i, target := range contexts {
			if err := opts.checkExplicitTarget(target); err != nil {
				return nil, fmt.Errorf("%s: contexts[%d]: %w", op, i, err)
			}
			if opts.ReadMode == ReadRestricted {
				versionCtx, cancel := context.WithTimeout(ctx, providerPingTimeout)
				err := target.checkUploadSupport(versionCtx)
				cancel()
				if err != nil {
					return nil, fmt.Errorf("%s: provider %s: %w", op, target.ProviderID(), err)
				}
			}
		}
	}
	result := &UploadContextSelection{
		Contexts:        contexts,
		RequestedCopies: opts.Copies,
		Complete:        len(contexts) == opts.Copies,
	}
	if !result.Complete {
		return result, &InsufficientUploadContextsError{Requested: opts.Copies, Available: len(contexts)}
	}
	return result, nil
}

// ResolveUploadContexts returns the selected contexts, including partial
// selections in automatic mode.
func (r *ServiceResolver) ResolveUploadContexts(ctx context.Context, opts SelectUploadContextsOptions) ([]StorageContext, error) {
	selection, err := r.SelectUploadContexts(ctx, opts)
	if err != nil && (selection == nil || !errors.Is(err, ErrInsufficientUploadContexts)) {
		return nil, err
	}
	return selection.Contexts, nil
}

// SelectReplacement selects one writable provider from the complete approved
// pool. Endorsement is not required, but endorsed providers remain eligible.
// ExcludeProviderIDs must include all providers already attempted by the upload.
func (r *ServiceResolver) SelectReplacement(ctx context.Context, opts SelectProviderContextOptions) (StorageContext, error) {
	const op = "storage.ServiceResolver.SelectReplacement"
	selectionOpts := SelectUploadContextsOptions{
		Copies:                 1,
		ExcludeProviderIDs:     cloneBigIntSlice(opts.ExcludeProviderIDs),
		DataSetMetadata:        cloneStringMap(opts.DataSetMetadata),
		ReadMode:               opts.ReadMode,
		AllowUnendorsedPrimary: true,
		WithCDN:                copyBoolPtr(opts.WithCDN),
	}
	selections, err := r.selectWithRetry(ctx, selectionOpts, true)
	if err != nil {
		return nil, err
	}
	if len(selections) == 0 {
		return nil, errors.New(op + ": no remaining providers")
	}
	contexts, err := r.buildStorageContexts(op, selections[:1], selectionOpts)
	if err != nil {
		return nil, err
	}
	return contexts[0], nil
}

func (r *ServiceResolver) selectWithRetry(ctx context.Context, opts SelectUploadContextsOptions, reuseDataSets bool) ([]resolvedUploadContext, error) {
	return retry.Do(ctx, func(ctx context.Context) ([]resolvedUploadContext, error) {
		var selections []resolvedUploadContext
		var err error
		if len(opts.ProviderIDs) > 0 {
			selections, err = r.selectExplicit(ctx, opts)
		} else {
			selections, err = r.autoSelect(ctx, opts, reuseDataSets)
		}
		if err != nil {
			return nil, err
		}
		for _, target := range selections {
			// Restricted candidates already confirmed their snapshot before /version.
			if target.DataSet == nil || target.checkedContext != nil {
				continue
			}
			if err := r.confirmSelection(ctx, target); err != nil {
				return nil, fmt.Errorf("storage.ServiceResolver: confirm data set %s: %w", target.DataSet.dataSetID.String(), err)
			}
		}
		return selections, nil
	},
		retry.WithMaxRetries(3),
		retry.WithInitialDelay(selectorRetryInitialDelay),
		retry.WithMaxDelay(2*time.Second),
		retry.WithRetryIf(func(err error) bool {
			if check, ok := errors.AsType[*targetCheckError](err); ok {
				return check.retryable
			}
			return txutil.IsRetryableRPCError(err)
		}),
	)
}

// Discovery can span blocks. Confirm the selected record and metadata together.
func (r *ServiceResolver) confirmSelection(ctx context.Context, target resolvedUploadContext) error {
	ref := target.DataSet
	_, metadata, err := ref.readUploadSnapshot(ctx, r.warmStorage, r.payer, false)
	if err != nil {
		return &targetCheckError{
			providerID: ref.ProviderID(),
			cause:      err,
			retryable:  !isTargetCheckError(err) && txutil.IsRetryableRPCError(err),
		}
	}
	if !metadataMatches(metadata, target.DataSetMetadata) {
		return ref.conflict(fmt.Errorf("%w: data set metadata changed during selection", ErrInvalidArgument))
	}
	return nil
}

func (r *ServiceResolver) buildProviderContext(op string, provider Provider, opts ContextFactoryOptions) (*ProviderContext, error) {
	providerCtx, err := r.providerContextFromFactory(op, provider, opts)
	if err != nil {
		return nil, err
	}
	inheritCDN := providerCtx.core.cdnInherited && !opts.WithCDN
	return providerCtx.withBindingOptions(op, opts.ReadMode, opts.DataSetMetadata, inheritCDN)
}

func (r *ServiceResolver) providerContextFromFactory(op string, provider Provider, opts ContextFactoryOptions) (*ProviderContext, error) {
	providerCtx, err := r.newContext(provider, ContextFactoryOptions{
		LegacyPieceStorageIDLimit: r.legacyPieceStorageIDLimit,
		DataSetMetadata:           cloneStringMap(opts.DataSetMetadata),
		ReadMode:                  opts.ReadMode,
		WithCDN:                   opts.WithCDN,
	})
	if err != nil {
		return nil, fmt.Errorf("%s: build context for provider %s: %w", op, provider.ID.String(), err)
	}
	if providerCtx == nil || providerCtx.core == nil {
		return nil, fmt.Errorf("%s: %w: factory returned nil provider context", op, ErrInvalidArgument)
	}
	if !providerCtx.ProviderID().Equal(provider.ID) {
		return nil, fmt.Errorf("%s: %w: factory returned providerID %s, want %s", op, ErrInvalidArgument, providerCtx.ProviderID().String(), provider.ID.String())
	}
	if _, bound := providerCtx.DataSetRef(); bound {
		return nil, fmt.Errorf("%s: %w: factory returned bound context", op, ErrInvalidArgument)
	}
	return providerCtx, nil
}

func (r *ServiceResolver) checkExplicitProvider(target *ProviderContext, registered Provider) error {
	if payer := target.core.payer; payer != (common.Address{}) && payer != r.payer {
		return fmt.Errorf("%w: factory payer does not match resolver payer", ErrInvalidArgument)
	}
	got := target.core.provider
	if got.ServiceURL != registered.ServiceURL || got.ServiceProvider != registered.ServiceProvider || got.Payee != registered.Payee {
		return fmt.Errorf("%w: factory provider does not match registration", ErrInvalidArgument)
	}
	if client, ok := target.core.client.(*pdp.Client); ok {
		base, err := url.Parse(registered.ServiceURL)
		if err != nil {
			return fmt.Errorf("%w: invalid registered service URL", ErrInvalidArgument)
		}
		if !strings.HasSuffix(base.Path, "/") {
			base.Path += "/"
		}
		if endpoint := client.BaseURL(); endpoint == nil || endpoint.String() != base.String() {
			return fmt.Errorf("%w: PDP client endpoint does not match registration", ErrInvalidArgument)
		}
	}
	return nil
}

func (r *ServiceResolver) buildStorageContexts(op string, selections []resolvedUploadContext, opts SelectUploadContextsOptions) ([]StorageContext, error) {
	contexts := make([]StorageContext, 0, len(selections))
	for _, selection := range selections {
		providerCtx := selection.checkedContext
		if providerCtx == nil {
			var err error
			providerCtx, err = r.buildProviderContext(op, selection.Provider, ContextFactoryOptions{
				DataSetMetadata: selection.DataSetMetadata,
				ReadMode:        opts.ReadMode,
				WithCDN:         resolveBoolDefault(opts.WithCDN, false),
			})
			if err != nil {
				return nil, err
			}
		}
		if len(opts.ProviderIDs) > 0 {
			if err := r.checkExplicitProvider(providerCtx, selection.Provider); err != nil {
				return nil, fmt.Errorf("%s: provider %s: %w", op, selection.Provider.ID, err)
			}
		}
		if selection.DataSet == nil {
			contexts = append(contexts, providerCtx)
			continue
		}
		dataSetCtx, err := providerCtx.bindSnapshot(*selection.DataSet, selection.DataSetMetadata, dataSetBinding{payer: r.payer})
		if err != nil {
			return nil, fmt.Errorf("%s: bind data set: %w", op, selection.DataSet.conflict(err))
		}
		contexts = append(contexts, dataSetCtx)
	}
	return contexts, nil
}

func (r *ServiceResolver) selectExplicit(ctx context.Context, opts SelectUploadContextsOptions) ([]resolvedUploadContext, error) {
	const op = "storage.ServiceResolver.SelectUploadContexts"
	providers := make([]spregistry.PDPProvider, 0, len(opts.ProviderIDs))
	requested := make(map[string]struct{}, len(opts.ProviderIDs))
	for _, id := range opts.ProviderIDs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		provider, err := r.spRegistry.GetPDPProvider(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("%s: get provider %s: %w", op, id, err)
		}
		if provider == nil || !provider.Info.ID.Equal(id) {
			return nil, fmt.Errorf("%s: %w: expected provider %s", op, ErrInvalidArgument, id)
		}
		if provider.Info.ServiceProvider == (common.Address{}) || !provider.Info.IsActive ||
			provider.Product.ProductType != spregistry.ProductTypePDP || !provider.Product.IsActive ||
			len(provider.Product.CapabilityKeys) == 0 || provider.Offering.ServiceURL == "" {
			return nil, fmt.Errorf("%s: provider %s has no active PDP offering: %w", op, id, spregistry.ErrNotFound)
		}
		requested[idconv.Key(id)] = struct{}{}
		providers = append(providers, *provider)
	}
	dataSets, err := r.listUploadDataSets(ctx, requested, true)
	if err != nil {
		return nil, err
	}
	selections := make([]resolvedUploadContext, 0, len(providers))
	for _, provider := range providers {
		selection, err := r.matchUploadTarget(ctx, provider, dataSets, opts.DataSetMetadata)
		if err != nil {
			return nil, err
		}
		selections = append(selections, selection)
	}
	return selections, nil
}

// All providers in a selection attempt use the same payer catalog.
type uploadDataSets struct {
	detailed map[string][]*warmstorage.EnhancedDataSetInfo
	basic    []*warmstorage.DataSetInfo
	explicit bool
}

func (r *ServiceResolver) listUploadDataSets(ctx context.Context, providers map[string]struct{}, explicit bool) (uploadDataSets, error) {
	const op = "storage.ServiceResolver.SelectUploadContexts"
	sets := uploadDataSets{explicit: explicit}
	if r.dataSetDetails != nil {
		details, err := r.dataSetDetails.GetClientDataSetsWithDetails(ctx, r.payer, true)
		if err != nil && !canFallBackToBasicCatalog(err, explicit) {
			if ctxErr := ctx.Err(); ctxErr != nil {
				err = ctxErr
			}
			return sets, fmt.Errorf("%s: get client data set details: %w", op, err)
		}
		if err == nil && (explicit || len(details) > 0) {
			sets.detailed = detailedCandidateProviders(details, providers)
			return sets, nil
		}
	}
	basic, err := r.getAllClientDataSets(ctx)
	if err != nil {
		return sets, fmt.Errorf("%s: get client data sets: %w", op, err)
	}
	sets.basic = basic
	return sets, nil
}

func canFallBackToBasicCatalog(err error, explicit bool) bool {
	if explicit {
		return onlyLookupErrors(err, warmstorage.ErrPDPVerifierNotConfigured, ErrDataSetUnavailable)
	}
	return errors.Is(err, warmstorage.ErrPDPVerifierNotConfigured) || errors.Is(err, ErrDataSetUnavailable)
}

func (r *ServiceResolver) matchUploadTarget(ctx context.Context, provider spregistry.PDPProvider, sets uploadDataSets, requested map[string]string) (resolvedUploadContext, error) {
	id := provider.Info.ID
	var dataSetID, clientID *types.BigInt
	var metadata map[string]string
	var err error
	if detailed := sets.detailed[idconv.Key(id)]; len(detailed) > 0 {
		dataSetID, clientID, metadata, err = selectMatchingDetailedDataSet(id, detailed, requested, r.legacyPieceStorageIDLimit, sets.explicit)
	} else if len(sets.basic) > 0 {
		dataSetID, clientID, metadata, err = r.selectMatchingDataSet(ctx, id, sets.basic, requested, sets.explicit)
	}
	if err != nil {
		return resolvedUploadContext{}, err
	}
	if dataSetID == nil {
		metadata = requested
	}
	selection, err := buildResolvedUploadContext(provider, dataSetID, clientID, metadata)
	if err != nil {
		return resolvedUploadContext{}, fmt.Errorf("storage.ServiceResolver.ResolveUploadContexts: provider %s: %w", id, err)
	}
	return selection, nil
}

func (r *ServiceResolver) autoSelect(ctx context.Context, opts SelectUploadContextsOptions, reuseDataSets bool) ([]resolvedUploadContext, error) {
	count := opts.Copies
	if count <= 0 {
		return nil, fmt.Errorf("storage.ServiceResolver.SelectUploadContexts: %w: Copies must be greater than zero", ErrInvalidArgument)
	}
	requestedMetadata, mode, err := normalizedDataSetMetadata(opts.DataSetMetadata, resolveBoolDefault(opts.WithCDN, false), opts.ReadMode)
	if err != nil {
		return nil, err
	}
	requireEndorsedPrimary := !opts.AllowUnendorsedPrimary
	var endorsedSet map[string]struct{}
	if requireEndorsedPrimary {
		if r.endorsements == nil {
			return nil, fmt.Errorf("storage.ServiceResolver.ResolveUploadContexts: %w", ErrEndorsementsNotConfigured)
		}
		endorsedIDs, err := r.endorsements.GetEndorsedProviderIDs(ctx)
		if err != nil {
			return nil, fmt.Errorf("storage.ServiceResolver.ResolveUploadContexts: get endorsed providers: %w", err)
		}
		if len(endorsedIDs) == 0 {
			return nil, fmt.Errorf("storage.ServiceResolver.ResolveUploadContexts: %w: endorsement set is empty", ErrNoEndorsedProvider)
		}
		endorsedSet = make(map[string]struct{}, len(endorsedIDs))
		for _, id := range endorsedIDs {
			endorsedSet[idconv.Key(id)] = struct{}{}
		}
	}
	approvedIDs, err := r.getAllApprovedProviderIDs(ctx)
	if err != nil {
		return nil, fmt.Errorf("storage.ServiceResolver.ResolveUploadContexts: get approved providers: %w", err)
	}
	if len(approvedIDs) == 0 {
		if requireEndorsedPrimary {
			return nil, fmt.Errorf("storage.ServiceResolver.ResolveUploadContexts: %w: no approved providers", ErrNoEndorsedProvider)
		}
		return nil, errors.New("storage.ServiceResolver.ResolveUploadContexts: no approved providers")
	}
	excludeIDs := cloneBigIntSlice(opts.ExcludeProviderIDs)
	providers, err := r.spRegistry.SelectActivePDPProviders(ctx, spregistry.ProviderFilter{ExcludeIDs: excludeIDs})
	if err != nil {
		return nil, fmt.Errorf("storage.ServiceResolver.ResolveUploadContexts: select active PDP providers: %w", err)
	}
	approvedSet := make(map[string]struct{}, len(approvedIDs))
	for _, id := range approvedIDs {
		approvedSet[idconv.Key(id)] = struct{}{}
	}

	var dataSets uploadDataSets
	if reuseDataSets {
		dataSets, err = r.listUploadDataSets(ctx, selectableProviderSet(providers, approvedSet), false)
		if err != nil {
			return nil, err
		}
	}
	withDataSet := make([]*autoSelectCandidate, 0, min(count, len(providers)))
	withLegacyDataSet := make([]*autoSelectCandidate, 0, min(count, len(providers)))
	withoutDataSet := make([]*autoSelectCandidate, 0, min(count, len(providers)))
	seenProviderIDs := make(map[string]struct{}, min(count, len(providers)))
	for i := range providers {
		provider := &providers[i]
		providerKey := idconv.Key(provider.Info.ID)
		if _, ok := approvedSet[providerKey]; !ok {
			continue
		}
		if _, ok := seenProviderIDs[providerKey]; ok {
			continue
		}
		seenProviderIDs[providerKey] = struct{}{}

		selection, err := r.matchUploadTarget(ctx, *provider, dataSets, requestedMetadata)
		if err != nil {
			return nil, err
		}
		candidate := &autoSelectCandidate{resolvedUploadContext: selection}
		if selection.DataSet != nil {
			if isLegacyDataSet(selection.DataSet.dataSetID, r.legacyPieceStorageIDLimit) {
				withLegacyDataSet = append(withLegacyDataSet, candidate)
			} else {
				withDataSet = append(withDataSet, candidate)
			}
		} else {
			withoutDataSet = append(withoutDataSet, candidate)
		}
	}
	candidates := slices.Concat(withDataSet, withLegacyDataSet, withoutDataSet)
	if !requireEndorsedPrimary {
		return r.selectHealthyCandidates(ctx, candidates, count, ErrNoHealthyProviders, mode)
	}

	primaryCandidates := make([]*autoSelectCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		if _, ok := endorsedSet[idconv.Key(candidate.Provider.ID)]; ok {
			primaryCandidates = append(primaryCandidates, candidate)
		}
	}
	primary, err := r.selectHealthyCandidates(ctx, primaryCandidates, 1, ErrNoEndorsedProvider, mode)
	if err != nil {
		return nil, err
	}
	if count == 1 {
		return primary, nil
	}

	primaryKey := idconv.Key(primary[0].Provider.ID)
	secondaryCandidates := make([]*autoSelectCandidate, 0, len(candidates)-1)
	for _, candidate := range candidates {
		if idconv.Key(candidate.Provider.ID) != primaryKey {
			secondaryCandidates = append(secondaryCandidates, candidate)
		}
	}
	if len(secondaryCandidates) == 0 {
		return primary, nil
	}
	secondaries, err := r.selectHealthyCandidates(ctx, secondaryCandidates, count-1, ErrNoHealthyProviders, mode)
	if err != nil {
		if !isTargetCheckError(err) && errors.Is(err, ErrNoHealthyProviders) {
			return primary, nil
		}
		return nil, err
	}
	return append(primary, secondaries...), nil
}

func (r *ServiceResolver) selectHealthyCandidates(
	ctx context.Context,
	candidates []*autoSelectCandidate,
	count int,
	noHealthyError error,
	mode ReadMode,
) ([]resolvedUploadContext, error) {
	if len(candidates) == 0 {
		if errors.Is(noHealthyError, ErrNoEndorsedProvider) {
			return nil, fmt.Errorf("storage.ServiceResolver.ResolveUploadContexts: %w: no eligible providers", noHealthyError)
		}
		return nil, errors.New("storage.ServiceResolver.ResolveUploadContexts: no eligible providers")
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("storage.ServiceResolver.ResolveUploadContexts: health-check providers: %w", err)
	}

	probeCtx, cancelProbes := context.WithCancel(ctx)
	defer cancelProbes()
	states := make([]providerProbeState, len(candidates))
	probeErrors := make([]error, len(candidates))
	results := make(chan providerProbeResult, min(providerPingConcurrency, len(candidates)))
	probeCancels := make([]context.CancelFunc, len(candidates))
	nextIndex := 0
	inFlight := 0
	probeLimit := len(candidates)
	stopping := false
	selectionDetermined := false

	startProbes := func() {
		for !stopping && inFlight < providerPingConcurrency && nextIndex < probeLimit {
			index := nextIndex
			nextIndex++
			inFlight++
			candidateCtx, cancel := context.WithCancel(probeCtx)
			probeCancels[index] = cancel
			candidate := candidates[index]
			if mode == ReadRestricted && candidate.checkedContext == nil && !candidate.probed {
				// Keep factory calls serial and retain the client that passed /version.
				candidate.checkedContext, candidate.probeErr = r.buildProviderContext("storage.ServiceResolver", candidate.Provider, ContextFactoryOptions{
					DataSetMetadata: candidate.DataSetMetadata,
					ReadMode:        mode,
				})
				candidate.probed = candidate.probeErr != nil
				if r.uploading && candidate.probeErr == nil {
					candidate.checkedContext = &ProviderContext{core: candidate.checkedContext.core.forUpload()}
				}
			}
			go func() {
				err := candidate.probe(candidateCtx, r)
				cancel()
				results <- providerProbeResult{index: index, err: err}
			}()
		}
	}
	cancelProbesFrom := func(index int) {
		for i := index; i < nextIndex; i++ {
			if probeCancels[i] != nil {
				probeCancels[i]()
			}
		}
	}

	startProbes()
	for inFlight > 0 {
		result := <-results
		inFlight--
		probeCancels[result.index] = nil
		if !stopping {
			if ctxErr := ctx.Err(); ctxErr != nil {
				stopping = true
				cancelProbes()
			} else if result.index < probeLimit {
				if result.err == nil {
					states[result.index] = providerProbeHealthy
				} else {
					states[result.index] = providerProbeUnhealthy
					if isTargetCheckError(result.err) {
						states[result.index] = providerProbeSelectionError
					}
					probeErrors[result.index] = fmt.Errorf(
						"provider %s (%s): %w",
						candidates[result.index].Provider.ID.String(),
						redact.URLString(candidates[result.index].Provider.ServiceURL),
						result.err,
					)
				}
				frontier, ready := providerSelectionProgress(states, count)
				if frontier >= 0 && frontier+1 < probeLimit {
					// This prefix either supplies enough targets or determines the error.
					probeLimit = frontier + 1
					cancelProbesFrom(probeLimit)
				}
				if ready {
					selectionDetermined = true
					stopping = true
					cancelProbes()
				}
			}
		}
		startProbes()
	}

	if err := ctx.Err(); err != nil && !selectionDetermined {
		return nil, fmt.Errorf("storage.ServiceResolver.ResolveUploadContexts: health-check providers: %w", err)
	}
	selected := make([]resolvedUploadContext, 0, min(count, len(candidates)))
	failedProviderIDs := make([]types.BigInt, 0, min(count, len(candidates)))
	for i, state := range states {
		switch state {
		case providerProbeHealthy:
			selected = append(selected, candidates[i].resolvedUploadContext)
			if len(selected) == count {
				return selected, nil
			}
		case providerProbeSelectionError:
			return nil, probeErrors[i]
		case providerProbeUnhealthy:
			failedProviderIDs = append(failedProviderIDs, candidates[i].Provider.ID)
		}
	}

	if len(selected) == 0 {
		if len(failedProviderIDs) == 0 {
			if noHealthyError != nil {
				return nil, fmt.Errorf("storage.ServiceResolver.ResolveUploadContexts: %w: no eligible providers", noHealthyError)
			}
			return nil, errors.New("storage.ServiceResolver.ResolveUploadContexts: no remaining providers")
		}
		failures := make([]error, 0, len(failedProviderIDs)+1)
		failures = append(failures, fmt.Errorf("%w (provider IDs: %s)", noHealthyError, formatProviderIDs(failedProviderIDs)))
		for _, err := range probeErrors {
			if err != nil {
				failures = append(failures, err)
			}
		}
		return nil, fmt.Errorf("storage.ServiceResolver.ResolveUploadContexts: health-check providers: %w", errors.Join(failures...))
	}
	return selected, nil
}

func providerSelectionProgress(states []providerProbeState, count int) (frontier int, ready bool) {
	healthy := 0
	pending := 0
	for i, state := range states {
		if state == providerProbeSelectionError {
			return i, healthy+pending < count
		}
		if state == providerProbePending {
			pending++
		}
		if state == providerProbeHealthy {
			healthy++
			if healthy == count {
				return i, pending == 0
			}
		}
	}
	return -1, false
}

func formatProviderIDs(ids []types.BigInt) string {
	values := make([]string, len(ids))
	for i, id := range ids {
		values[i] = id.String()
	}
	return strings.Join(values, ", ")
}

func (r *ServiceResolver) getAllClientDataSets(ctx context.Context) ([]*warmstorage.DataSetInfo, error) {
	var (
		offset uint64
		all    []*warmstorage.DataSetInfo
	)
	for {
		page, err := r.warmStorage.GetClientDataSets(ctx, r.payer, types.ListOptions{
			Offset: offset,
			Limit:  selectorListPageSize,
		})
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		if uint64(len(page)) < selectorListPageSize {
			return all, nil
		}
		offset += uint64(len(page))
	}
}

func (r *ServiceResolver) getAllApprovedProviderIDs(ctx context.Context) ([]types.BigInt, error) {
	var (
		offset uint64
		all    []types.BigInt
	)
	for {
		page, err := r.warmStorage.GetApprovedProviderIDs(ctx, types.ListOptions{
			Offset: offset,
			Limit:  selectorListPageSize,
		})
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		if uint64(len(page)) < selectorListPageSize {
			return all, nil
		}
		offset += uint64(len(page))
	}
}

func (r *ServiceResolver) selectMatchingDataSet(ctx context.Context, providerID types.BigInt, dataSets []*warmstorage.DataSetInfo, requestedMetadata map[string]string, explicit bool) (*types.BigInt, *types.BigInt, map[string]string, error) {
	matching := make([]*warmstorage.DataSetInfo, 0, len(dataSets))
	for _, dataSet := range dataSets {
		if dataSet == nil || !dataSet.ProviderID.Equal(providerID) || dataSet.PDPEndEpoch != 0 {
			continue
		}
		// An explicit target with unknown terms needs a metadata check
		// before deciding whether the missing terms matter.
		if !dataSet.HasDefaultStorageTerms() && (!explicit || dataSet.StorageTermsID != nil) {
			continue
		}
		if dataSet.DataSetID.IsZero() {
			if explicit {
				return nil, nil, nil, fmt.Errorf("%w: zero data set ID for provider %s", ErrDataSetCorrelationConflict, providerID)
			}
			continue
		}
		matching = append(matching, dataSet)
	}
	slices.SortFunc(matching, func(a, b *warmstorage.DataSetInfo) int {
		if aLegacy, bLegacy := isLegacyDataSet(a.DataSetID, r.legacyPieceStorageIDLimit), isLegacyDataSet(b.DataSetID, r.legacyPieceStorageIDLimit); aLegacy != bLegacy {
			if aLegacy {
				return 1
			}
			return -1
		}
		return a.DataSetID.Cmp(b.DataSetID)
	})
	if len(matching) == 0 {
		return nil, nil, cloneStringMap(requestedMetadata), nil
	}
	selectTier := func(tier []*warmstorage.DataSetInfo) (*types.BigInt, *types.BigInt, map[string]string, error) {
		if r.dataSetActivity == nil {
			return r.selectFirstMatchingDataSet(ctx, tier, requestedMetadata, explicit)
		}
		return r.selectPreferredMatchingDataSet(ctx, tier, requestedMetadata, explicit)
	}
	if r.legacyPieceStorageIDLimit != 0 {
		legacyStart := len(matching)
		for i, dataSet := range matching {
			if isLegacyDataSet(dataSet.DataSetID, r.legacyPieceStorageIDLimit) {
				legacyStart = i
				break
			}
		}
		if legacyStart > 0 {
			id, clientID, metadata, err := selectTier(matching[:legacyStart])
			if err != nil || id != nil {
				return id, clientID, metadata, err
			}
		}
		matching = matching[legacyStart:]
	}
	if len(matching) == 0 {
		return nil, nil, cloneStringMap(requestedMetadata), nil
	}
	return selectTier(matching)
}

func (r *ServiceResolver) selectFirstMatchingDataSet(ctx context.Context, matching []*warmstorage.DataSetInfo, requestedMetadata map[string]string, explicit bool) (*types.BigInt, *types.BigInt, map[string]string, error) {
	for _, dataSet := range matching {
		metadata, err := r.warmStorage.GetAllDataSetMetadata(ctx, dataSet.DataSetID)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("storage.ServiceResolver.ResolveUploadContexts: get data set metadata %s: %w", dataSet.DataSetID.String(), err)
		}
		if metadataMatches(metadata, requestedMetadata) {
			ok, err := r.dataSetAcceptsUpload(ctx, dataSet, explicit)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("storage.ServiceResolver.ResolveUploadContexts: validate data set %s: %w", dataSet.DataSetID.String(), err)
			}
			if !ok {
				continue
			}
			dsID := dataSet.DataSetID
			return &dsID, copyClientDataSetIDPtr(dataSet.ClientDataSetID), metadata, nil
		}
	}

	return nil, nil, cloneStringMap(requestedMetadata), nil
}

type evaluatedDataSet struct {
	dataSet  *warmstorage.DataSetInfo
	metadata map[string]string
}

func (r *ServiceResolver) selectPreferredMatchingDataSet(ctx context.Context, matching []*warmstorage.DataSetInfo, requestedMetadata map[string]string, explicit bool) (*types.BigInt, *types.BigInt, map[string]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, err
	}

	results := make([]*evaluatedDataSet, len(matching))
	firstMatch := len(matching)
	bestNonEmpty := len(matching)
	var mu sync.Mutex

	err := runResolveWindow(
		ctx,
		len(matching),
		func(index int) bool {
			mu.Lock()
			defer mu.Unlock()
			return index <= bestNonEmpty
		},
		func(groupCtx context.Context, index int) error {
			dataSet := matching[index]
			mu.Lock()
			if index > bestNonEmpty {
				mu.Unlock()
				return nil
			}
			mu.Unlock()

			metadata, err := r.warmStorage.GetAllDataSetMetadata(groupCtx, dataSet.DataSetID)
			if err != nil {
				return fmt.Errorf("storage.ServiceResolver.ResolveUploadContexts: get data set metadata %s: %w", dataSet.DataSetID.String(), err)
			}
			if !metadataMatches(metadata, requestedMetadata) {
				return nil
			}

			mu.Lock()
			if index > bestNonEmpty {
				mu.Unlock()
				return nil
			}
			mu.Unlock()

			ok, err := r.dataSetAcceptsUpload(groupCtx, dataSet, explicit)
			if err != nil {
				return fmt.Errorf("storage.ServiceResolver.ResolveUploadContexts: validate data set %s: %w", dataSet.DataSetID.String(), err)
			}
			if !ok {
				return nil
			}

			mu.Lock()
			if index < firstMatch {
				firstMatch = index
			}
			if index > bestNonEmpty {
				mu.Unlock()
				return nil
			}
			mu.Unlock()

			hasPieces, err := r.dataSetActivity.HasActivePieces(groupCtx, dataSet.DataSetID)
			if err != nil {
				return fmt.Errorf("storage.ServiceResolver.ResolveUploadContexts: check active pieces for data set %s: %w", dataSet.DataSetID.String(), err)
			}

			mu.Lock()
			results[index] = &evaluatedDataSet{dataSet: dataSet, metadata: metadata}
			if hasPieces && index < bestNonEmpty {
				bestNonEmpty = index
			}
			mu.Unlock()
			return nil
		},
	)
	if err != nil {
		return nil, nil, nil, err
	}

	selected := firstMatch
	if bestNonEmpty < len(matching) {
		selected = bestNonEmpty
	}
	if selected == len(matching) {
		return nil, nil, cloneStringMap(requestedMetadata), nil
	}
	result := results[selected]
	if result == nil {
		return nil, nil, nil, fmt.Errorf("storage.ServiceResolver.ResolveUploadContexts: selected data set index %d was not evaluated", selected)
	}
	dsID := result.dataSet.DataSetID
	return &dsID, copyClientDataSetIDPtr(result.dataSet.ClientDataSetID), result.metadata, nil
}

// runResolveWindow keeps a sliding set of evaluations in flight and consults
// shouldStart after every completion before filling the newly available slot.
func runResolveWindow(ctx context.Context, count int, shouldStart func(int) bool, evaluate func(context.Context, int) error) error {
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(resolveConcurrency)
	completed := make(chan struct{}, resolveConcurrency)
	nextIndex := 0
	inFlight := 0
	failed := false
	var mu sync.Mutex

	for nextIndex < count || inFlight > 0 {
		for inFlight < resolveConcurrency && nextIndex < count {
			mu.Lock()
			stop := failed
			mu.Unlock()
			if stop || groupCtx.Err() != nil || !shouldStart(nextIndex) {
				break
			}

			index := nextIndex
			nextIndex++
			inFlight++
			group.Go(func() error {
				err := evaluate(groupCtx, index)
				if err != nil {
					mu.Lock()
					failed = true
					mu.Unlock()
				}
				completed <- struct{}{}
				return err
			})
		}

		if inFlight == 0 {
			break
		}
		<-completed
		inFlight--

		mu.Lock()
		stop := failed
		mu.Unlock()
		if stop || groupCtx.Err() != nil {
			break
		}
	}

	if err := group.Wait(); err != nil {
		return err
	}
	return ctx.Err()
}

func selectableProviderSet(providers []spregistry.PDPProvider, approvedSet map[string]struct{}) map[string]struct{} {
	out := make(map[string]struct{}, min(len(providers), len(approvedSet)))
	for _, provider := range providers {
		key := idconv.Key(provider.Info.ID)
		if _, ok := approvedSet[key]; !ok {
			continue
		}
		out[key] = struct{}{}
	}
	return out
}

func detailedCandidateProviders(dataSets []*warmstorage.EnhancedDataSetInfo, selectableProviders map[string]struct{}) map[string][]*warmstorage.EnhancedDataSetInfo {
	out := make(map[string][]*warmstorage.EnhancedDataSetInfo, min(len(dataSets), len(selectableProviders)))
	for _, dataSet := range dataSets {
		if dataSet == nil {
			continue
		}
		if dataSet.ProviderID.IsZero() {
			continue
		}
		key := idconv.Key(dataSet.ProviderID)
		if _, ok := selectableProviders[key]; !ok {
			continue
		}
		out[key] = append(out[key], dataSet)
	}
	return out
}

func selectMatchingDetailedDataSet(providerID types.BigInt, dataSets []*warmstorage.EnhancedDataSetInfo, requestedMetadata map[string]string, legacyLimit uint64, explicit bool) (*types.BigInt, *types.BigInt, map[string]string, error) {
	var best *warmstorage.EnhancedDataSetInfo
	var bestHasPieces bool
	for _, dataSet := range dataSets {
		if dataSet == nil || !dataSet.ProviderID.Equal(providerID) {
			continue
		}
		if dataSet.PDPEndEpoch != 0 || !dataSet.IsLive || !dataSet.IsManaged {
			continue
		}
		if !metadataMatches(dataSet.Metadata, requestedMetadata) {
			continue
		}
		if explicit && dataSet.StorageTermsID == nil {
			return nil, nil, nil, fmt.Errorf("data set %s: %w", dataSet.DataSetID, ErrUnsupportedStorageTerms)
		}
		if !dataSet.HasDefaultStorageTerms() {
			continue
		}
		if dataSet.DataSetID.IsZero() {
			if explicit {
				return nil, nil, nil, fmt.Errorf("%w: zero data set ID for provider %s", ErrDataSetCorrelationConflict, providerID)
			}
			continue
		}
		if explicit && !dataSet.PDPVerifierDataSetID.IsZero() && !dataSet.PDPVerifierDataSetID.Equal(dataSet.DataSetID) {
			return nil, nil, nil, fmt.Errorf("data set %s: %w", dataSet.DataSetID, ErrDataSetCorrelationConflict)
		}
		hasPieces := dataSet.HasActivePieces
		if best != nil {
			candidateLegacy, bestLegacy := isLegacyDataSet(dataSet.DataSetID, legacyLimit), isLegacyDataSet(best.DataSetID, legacyLimit)
			if candidateLegacy && !bestLegacy {
				continue
			}
			if !candidateLegacy && bestLegacy {
				best = nil
			}
		}
		if best == nil ||
			(hasPieces && !bestHasPieces) ||
			(hasPieces == bestHasPieces && dataSet.DataSetID.Cmp(best.DataSetID) < 0) {
			best = dataSet
			bestHasPieces = hasPieces
		}
	}
	if best == nil {
		return nil, nil, nil, nil
	}
	return copyBigIntPtr(&best.DataSetID), copyClientDataSetIDPtr(best.ClientDataSetID), best.Metadata, nil
}

func (r *ServiceResolver) dataSetAcceptsUpload(ctx context.Context, dataSet *warmstorage.DataSetInfo, explicit bool) (bool, error) {
	if explicit && dataSet.StorageTermsID == nil {
		return false, ErrUnsupportedStorageTerms
	}
	dataSetID := dataSet.DataSetID
	if r.dataSetValidator == nil {
		if explicit {
			return false, fmt.Errorf("%w: missing data set validator", ErrUninitialized)
		}
		return false, nil
	}
	if err := r.dataSetValidator.ValidateDataSet(ctx, dataSetID); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return false, ctxErr
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return false, err
		}
		if !explicit && errors.Is(err, warmstorage.ErrPDPVerifierNotConfigured) {
			return false, nil
		}
		_, unmanaged := errors.AsType[*warmstorage.DataSetNotManagedError](err)
		if (unmanaged || errors.Is(err, ErrDataSetUnavailable)) && (!explicit || onlyDataSetRejections(err)) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// WarmStorage joins a not-live error with its original PDP revert. An
// independent failure in the same error tree leaves writability unknown.
func onlyDataSetRejections(err error) bool {
	var joined interface{ Unwrap() []error }
	if errors.As(err, &joined) {
		causes := joined.Unwrap()
		for _, cause := range causes {
			if !onlyDataSetRejections(cause) {
				return false
			}
		}
		return len(causes) > 0
	}
	_, unmanaged := errors.AsType[*warmstorage.DataSetNotManagedError](err)
	return unmanaged || errors.Is(err, ErrDataSetUnavailable) || pdpverifier.IsDataSetUnavailable(err)
}

func buildResolvedUploadContext(provider spregistry.PDPProvider, dataSetID, clientDataSetID *types.BigInt, metadata map[string]string) (resolvedUploadContext, error) {
	selection := resolvedUploadContext{
		Provider:        buildProvider(provider),
		DataSetMetadata: cloneStringMap(metadata),
	}
	if dataSetID == nil {
		if clientDataSetID != nil {
			return resolvedUploadContext{}, fmt.Errorf("%w: clientDataSetID without dataSetID", ErrInvalidArgument)
		}
		return selection, nil
	}
	if clientDataSetID == nil {
		return resolvedUploadContext{}, fmt.Errorf("%w: missing clientDataSetID for dataSetID %s", ErrInvalidArgument, dataSetID.String())
	}
	ref, err := NewDataSetRef(provider.Info.ID, *dataSetID, *clientDataSetID)
	if err != nil {
		return resolvedUploadContext{}, err
	}
	selection.DataSet = &ref
	return selection, nil
}

func buildProvider(provider spregistry.PDPProvider) Provider {
	return Provider{
		ID:              copyBigInt(provider.Info.ID),
		ServiceURL:      provider.Offering.ServiceURL,
		ServiceProvider: provider.Info.ServiceProvider,
		Payee:           provider.Info.Payee,
	}
}

func metadataMatches(dataSetMetadata, requestedMetadata map[string]string) bool {
	return maps.Equal(dataSetMetadata, requestedMetadata)
}

func dedupeIDs(values []types.BigInt) []types.BigInt {
	if len(values) == 0 {
		return nil
	}
	out := make([]types.BigInt, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		key := idconv.Key(value)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, value)
	}
	return out
}

func copyBigInt(v types.BigInt) types.BigInt {
	return v.Copy()
}

func copyBigIntPtr(v *types.BigInt) *types.BigInt {
	if v == nil {
		return nil
	}
	cp := copyBigInt(*v)
	return &cp
}

func copyClientDataSetID(v types.BigInt) types.BigInt {
	return copyBigInt(v)
}

func copyClientDataSetIDPtr(v types.BigInt) *types.BigInt {
	cp := copyClientDataSetID(v)
	return &cp
}
