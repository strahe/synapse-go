package storage

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"reflect"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ipfs/go-cid"

	"github.com/strahe/synapse-go/internal/idconv"
	"github.com/strahe/synapse-go/internal/ifaceutil"
	"github.com/strahe/synapse-go/internal/safehttp"
	"github.com/strahe/synapse-go/pdp"
	"github.com/strahe/synapse-go/signer"
	"github.com/strahe/synapse-go/types"
	"github.com/strahe/synapse-go/warmstorage"
)

const maxSecondaryAttemptsDefault = 5

const commitConcurrencyDefault = 4

const pullConcurrencyDefault = 4

// defaultDownloadTimeout is applied to the Service's HTTP client for
// URL-based downloads.  It is long enough for multi-GiB files transferred
// over a typical storage network while preventing indefinite hangs.
const defaultDownloadTimeout = 24 * time.Hour

// storageContextOps seals StorageContext and defines its internal orchestration.
type storageContextOps interface {
	checkUploadSupport(context.Context) error
	dataSetReader() FWSSDataSetReader
	legacyPieceStorageLimit() uint64
	presignForCommit(context.Context, []PieceInput, *types.BigInt) ([]byte, error)
	pull(ctx context.Context, req PullRequest, failWhenQueueFull bool) (*PullResult, error)
	submitCommit(context.Context, commitRequest) (*CommitSubmission, error)
	waitForCommit(context.Context, CommitSubmission) (*CommitResult, error)
	canCheckCommitRecord() bool
}

// StorageContext is a sealed immutable upload target implemented by
// [ProviderContext] and [DataSetContext]. Callers may inspect and pass
// SDK-created values but cannot implement the interface.
type StorageContext interface {
	storageContextOps
	ContextIdentity() ContextIdentity
	ProviderID() types.BigInt
	GetProviderInfo() Provider
	DataSetRef() (DataSetRef, bool)
	// DataSetMetadata returns an independent copy of the target metadata.
	DataSetMetadata() map[string]string
	ServiceURL() string
	CDNEnabled() bool
	PieceURL(cid.Cid) string
	Store(context.Context, io.Reader, *StoreOptions) (*StoreResult, error)
	Download(context.Context, cid.Cid) (io.ReadCloser, error)
}

var (
	_ StorageContext = (*ProviderContext)(nil)
	_ StorageContext = (*DataSetContext)(nil)
)

// UploadResolver selects provider contexts for upload operations and provides
// replacement candidates when a secondary provider fails. Implementations
// must be safe for concurrent use by independent
// uploads. Each call receives an independently owned options value, including
// its slice, map, and pointer fields, which the implementation may read,
// modify, or retain without sharing state with the upload pipeline or caller.
type UploadResolver interface {
	// ResolveUploadContexts selects the initial targets for one automatic upload.
	ResolveUploadContexts(context.Context, SelectUploadContextsOptions) ([]StorageContext, error)
	// SelectReplacement selects one replacement target. ExcludeProviderIDs is the
	// deduplicated union of caller exclusions and every provider already selected
	// or attempted by the upload.
	SelectReplacement(context.Context, SelectProviderContextOptions) (StorageContext, error)
}

// ContextResolver opens explicitly identified provider and data-set targets.
type ContextResolver interface {
	ResolveProviderContext(context.Context, types.BigInt, NewProviderContextOptions) (*ProviderContext, error)
	ResolveDataSetContext(context.Context, types.BigInt, NewDataSetContextOptions) (*DataSetContext, error)
}

// ContextSelector chooses targets for new uploads. Returned contexts
// must use the Service payer, chain ID, and record keeper, must honor requested
// provider exclusions, and must not contain duplicate providers.
//
// With ProviderIDs, SelectUploadContexts must verify that each provider
// and its PDP product are active and that each reused data set is live,
// writable and managed by the configured FWSS contract. For restricted
// access, verify each provider's version before returning the selection.
//
// SelectUploadContexts must set RequestedCopies to opts.Copies. A complete
// selection contains exactly that many contexts and sets Complete to true. A
// selection with ProviderIDs must match the provider order, full data-set
// metadata and CDN setting. Only automatic selection may return a partial
// result. It contains at least one but fewer than opts.Copies contexts, sets
// Complete to false and returns an [InsufficientUploadContextsError] whose
// Requested and Available fields match the selection.
type ContextSelector interface {
	SelectProviderContext(context.Context, SelectProviderContextOptions) (*ProviderContext, error)
	SelectUploadContexts(context.Context, SelectUploadContextsOptions) (*UploadContextSelection, error)
}

// Service orchestrates multi-copy uploads and downloads.
// Create with New; configure via the [Options] struct.
type Service struct {
	resolver             UploadResolver
	contextResolver      ContextResolver
	contextSelector      ContextSelector
	dataSetDownloader    DataSetDownloader
	httpClient           *http.Client
	providerHTTPClient   *http.Client
	source               string
	defaultWithCDN       bool
	maxSecondaryAttempts int
	pullConcurrency      int
	commitConcurrency    int
	uploadBatcher        *UploadBatcher
	directTargets        *uploadTargets
	downloadMaxBytes     int64
	logger               *slog.Logger
	lifecycle            interface{ CheckClosed() error }

	// Manager-level collaborators (all optional). When unset, the
	// corresponding public method returns a descriptive error.
	finder            DataSetFinder
	info              StorageInfoReader
	terminator        FWSSTerminator
	costCalc          MultiCostCalculator
	funder            PaymentsFunder
	dataSetCostReader DataSetCostReader
	dsReader          FWSSDataSetReader
	providers         ProviderResolver
	payments          PaymentStateReader
	epochs            EpochReader
	signer            signer.StorageSigner
	chainID           types.ChainID
	recordKeeper      common.Address
	paymentToken      common.Address

	// payerAddr is the default payer used by manager-level
	// helpers when the caller does not explicitly supply one. Zero
	// address is allowed (callers must pass an address explicitly).
	payerAddr common.Address
}

// Options configures a Service. Unset fields fall back to sensible defaults.
type Options struct {
	// Resolver selects provider contexts for Upload and supplies replacement
	// candidates when a secondary provider fails. A nil resolver is allowed
	// so the Service can still serve DownloadFromContext / download-by-URL
	// calls; Upload then returns a clean validation error.
	Resolver UploadResolver

	// ContextResolver opens explicitly identified storage targets. When nil and
	// Resolver also implements ContextResolver, New reuses Resolver.
	ContextResolver ContextResolver

	// ContextSelector selects providers and upload targets. When nil and
	// Resolver also implements ContextSelector, New reuses Resolver.
	ContextSelector ContextSelector

	// DataSetDownloader backs downloads identified by data set ID. The root
	// Client supplies ServiceResolver; nil disables this download mode.
	DataSetDownloader DataSetDownloader

	// HTTPClient is used for URL-based downloads and manager-level provider PDP
	// control requests. nil installs clients sharing a safe transport: downloads
	// use a 24-hour timeout for large transfers, while PDP control requests use
	// [pdp.DefaultHTTPTimeout]. The default transport disables environment-variable
	// proxies to avoid proxy-assisted SSRF bypass. When set, the SDK's built-in
	// SSRF protection is bypassed. The caller supplies equivalent safeguards
	// and timeouts. Authorized URL downloads disable redirects on a copy of
	// the client. AllowPrivateNetworks has no effect with a custom client.
	HTTPClient *http.Client

	// Source is the application identifier for dataset namespace isolation.
	// Datasets with different Source values are treated as separate
	// namespaces; reuse only occurs within the same Source.
	Source string

	// DefaultWithCDN is the Client-level CDN default applied when an
	// UploadOptions.WithCDN or context-selection WithCDN field is nil.
	// Ignored for existing restricted data sets or an explicit override.
	DefaultWithCDN bool

	// MaxSecondaryAttempts caps the number of provider candidates tried for
	// each secondary copy slot before giving up. Values <= 0 select the
	// default of 5.
	MaxSecondaryAttempts int

	// PullConcurrency caps concurrent secondary presign/pull/replacement
	// workflows within one upload. Values <= 0 select the default of 4.
	// A value of 1 serializes secondary pulls but still overlaps them with commits.
	PullConcurrency int

	// CommitConcurrency caps concurrent direct commits, including confirmation
	// waits, within one upload. Values <= 0 select the default of 4.
	// With UploadBatcher, the coordinator controls submission concurrency instead.
	CommitConcurrency int

	// AllowPrivateNetworks disables the default SSRF protection applied to
	// URL-based Service.Download calls and manager-level provider PDP requests.
	// When false (the default), the built-in HTTP transport refuses to dial local,
	// private, multicast, unspecified, or otherwise reserved address ranges and
	// returns ErrPrivateNetwork. Set to true only for trusted private download or
	// provider infrastructure. Ignored when HTTPClient is set.
	AllowPrivateNetworks bool

	// DownloadMaxBytes caps the number of bytes a single URL-based
	// Service.Download will return. Zero (the default) adds no configured cap;
	// PieceCIDv2 always caps downloads at its raw payload size. Negative values
	// are invalid. Exceeding the effective limit returns
	// ErrMaxBytesExceeded either eagerly (via Content-Length) or at the terminal
	// Read of the returned reader.
	DownloadMaxBytes int64

	// Logger receives internal warnings. nil disables logging.
	Logger *slog.Logger

	// Lifecycle is checked before service operations that can touch configured
	// backends. Any error returned by CheckClosed is returned without touching
	// those backends. The root synapse Client injects a shared checker whose
	// closed error matches ErrClosed. Nil is allowed for standalone use. A
	// typed-nil value is treated as nil.
	Lifecycle interface{ CheckClosed() error }

	// DataSetFinder backs Service.FindDataSets. Optional; when nil the
	// method returns an ErrUninitialized-wrapped error.
	DataSetFinder DataSetFinder

	// StorageInfoReader backs Service.GetStorageInfo. Optional.
	StorageInfoReader StorageInfoReader

	// DataSetTerminator backs Service.TerminateService with SkipProvider enabled.
	// Optional; the root SDK client assembles the built-in WarmStorage adapter.
	DataSetTerminator FWSSTerminator

	// CostCalculator backs Service.CalculateMultiContextCosts and the
	// cost estimation inside Prepare. Optional; the root SDK client supplies
	// the built-in costs.Service.
	CostCalculator MultiCostCalculator

	// PaymentsFunder backs PrepareTransaction.Execute. Optional.
	PaymentsFunder PaymentsFunder

	// DataSetCostReader, RecordKeeper and PaymentToken are required to price
	// existing data sets by ID. New data sets and explicit state need no reader.
	DataSetCostReader DataSetCostReader

	// FWSSDataSetReader checks existing data sets before uploads and reads
	// data-set state for termination. Custom context resolvers must also
	// supply each upload context with [WithFWSSDataSetReader].
	FWSSDataSetReader FWSSDataSetReader

	// ProviderResolver resolves provider endpoints for manager-level
	// provider-relayed termination. Optional.
	ProviderResolver ProviderResolver

	// PaymentStateReader and EpochReader back the provider-relayed termination
	// debt pre-check. Optional.
	PaymentStateReader PaymentStateReader
	EpochReader        EpochReader
	PaymentToken       common.Address

	// Signer signs EIP-712 authorizations for manager-level provider-relayed
	// termination. It may differ from PayerAddress when the payer has authorized
	// a delegated signer. It is independent from the signer attached to contexts
	// returned by Resolver. A typed-nil value is treated as nil.
	Signer       signer.StorageSigner
	ChainID      types.ChainID
	RecordKeeper common.Address

	// PayerAddress is the payer/client identity used by manager-level helpers
	// and validated against every StorageContext. It may differ from Signer.
	// When zero, New derives it from a non-nil Signer. Set it explicitly when a
	// delegated Signer authorizes operations for a different payer.
	PayerAddress common.Address

	// UploadBatcher batches commits made by high-level Upload and
	// UploadToContexts calls. Accepted work uses the batcher's lifecycle rather
	// than the individual Upload context. The caller retains ownership and must
	// close the batcher separately.
	UploadBatcher *UploadBatcher
}

// New creates a Service from the given Options.
func New(opts Options) (*Service, error) {
	if opts.DownloadMaxBytes < 0 {
		return nil, fmt.Errorf("storage.New: %w: DownloadMaxBytes must be >= 0", ErrInvalidArgument)
	}
	providerHTTPClient := opts.HTTPClient
	if opts.HTTPClient == nil {
		opts.HTTPClient = safehttp.NewClient(defaultDownloadTimeout, opts.AllowPrivateNetworks)
		providerClient := *opts.HTTPClient
		providerClient.Timeout = pdp.DefaultHTTPTimeout
		providerHTTPClient = &providerClient
	}
	if opts.MaxSecondaryAttempts <= 0 {
		opts.MaxSecondaryAttempts = maxSecondaryAttemptsDefault
	}
	if opts.CommitConcurrency <= 0 {
		opts.CommitConcurrency = commitConcurrencyDefault
	}
	if opts.PullConcurrency <= 0 {
		opts.PullConcurrency = pullConcurrencyDefault
	}
	storageSigner := ifaceutil.NormalizeNil(opts.Signer)
	payerAddr := opts.PayerAddress
	if payerAddr == (common.Address{}) && storageSigner != nil {
		payerAddr = storageSigner.EVMAddress()
	}
	resolver := normalizeOptional(opts.Resolver)
	contextResolver := normalizeOptional(opts.ContextResolver)
	if contextResolver == nil {
		if inherited, ok := resolver.(ContextResolver); ok {
			contextResolver = inherited
		}
	}
	contextSelector := normalizeOptional(opts.ContextSelector)
	if contextSelector == nil {
		if inherited, ok := resolver.(ContextSelector); ok {
			contextSelector = inherited
		}
	}
	providers := normalizeOptional(opts.ProviderResolver)
	if providers == nil {
		if inherited, ok := contextResolver.(ProviderResolver); ok {
			providers = inherited
		}
	}
	var direct *uploadTargets
	if opts.UploadBatcher == nil {
		lifetime := context.Background()
		if owner, ok := ifaceutil.NormalizeNil(opts.Lifecycle).(interface{ CloseContext() context.Context }); ok {
			lifetime = owner.CloseContext()
		}
		direct = newUploadTargets(lifetime, defaultSharedDataSetPollInterval, defaultSharedDataSetVisibleTimeout)
	}
	return &Service{
		directTargets:        direct,
		resolver:             resolver,
		contextResolver:      contextResolver,
		contextSelector:      contextSelector,
		dataSetDownloader:    normalizeOptional(opts.DataSetDownloader),
		httpClient:           opts.HTTPClient,
		providerHTTPClient:   providerHTTPClient,
		source:               opts.Source,
		defaultWithCDN:       opts.DefaultWithCDN,
		maxSecondaryAttempts: opts.MaxSecondaryAttempts,
		pullConcurrency:      opts.PullConcurrency,
		commitConcurrency:    opts.CommitConcurrency,
		uploadBatcher:        opts.UploadBatcher,
		downloadMaxBytes:     opts.DownloadMaxBytes,
		logger:               opts.Logger,
		lifecycle:            ifaceutil.NormalizeNil(opts.Lifecycle),
		finder:               normalizeOptional(opts.DataSetFinder),
		info:                 normalizeOptional(opts.StorageInfoReader),
		terminator:           normalizeOptional(opts.DataSetTerminator),
		costCalc:             normalizeOptional(opts.CostCalculator),
		funder:               normalizeOptional(opts.PaymentsFunder),
		dataSetCostReader:    normalizeOptional(opts.DataSetCostReader),
		dsReader:             normalizeOptional(opts.FWSSDataSetReader),
		providers:            providers,
		payments:             normalizeOptional(opts.PaymentStateReader),
		epochs:               normalizeOptional(opts.EpochReader),
		signer:               storageSigner,
		chainID:              opts.ChainID,
		recordKeeper:         opts.RecordKeeper,
		paymentToken:         opts.PaymentToken,
		payerAddr:            payerAddr,
	}, nil
}

func (s *Service) uploadTargets() *uploadTargets {
	if s.uploadBatcher != nil {
		return s.uploadBatcher.targets
	}
	return s.directTargets
}

func (s *Service) reserveUpload() (*uploadReservation, error) {
	if s.uploadBatcher == nil {
		return nil, nil
	}
	return s.uploadBatcher.reserve()
}

// Flush waits for uploads started before this call to reach the batcher,
// submits their windows, and waits for final confirmations. Later compatible
// uploads may join those windows and are not guaranteed to be included or
// excluded. Canceling ctx stops only this wait. It is a no-op when batching is
// not configured.
func (s *Service) Flush(ctx context.Context) error {
	if err := s.checkInit(); err != nil {
		return err
	}
	if s.uploadBatcher == nil {
		return nil
	}
	return s.uploadBatcher.Flush(ctx)
}

// Upload automatically selects targets and runs the multi-copy upload pipeline
// streaming from r in a single pass. opts must be non-nil. Returns UploadResult whose
// Complete field indicates whether all requested copies were committed
// on-chain.
//
// The reader is consumed once by the primary provider; secondary copies
// are populated via server-to-server Pulls. On success the reader is
// fully drained; on error it may be only partially consumed.
//
// Timeouts and cancellation: before batching accepts a piece, ctx controls
// resolution, presign, Store, Pull, and validation. After acceptance, ctx
// stops this caller's wait and later callbacks, but the batcher continues the
// commit on its own lifecycle context. A context error therefore does not
// prove that no transaction will be submitted. Without batching, ctx controls
// the commit wait. Set a deadline because temporary status query failures can
// prolong the wait. The Service itself imposes no upload deadline.
// Its built-in 24-hour HTTP timeout affects only URL-based downloads; Upload,
// Pull, and Commit use the StorageContext implementation's HTTP client.
func (s *Service) Upload(ctx context.Context, r io.Reader, opts *UploadOptions) (*UploadResult, error) {
	const op = "storage.Service.Upload"
	if err := s.checkInit(); err != nil {
		return nil, err
	}
	if opts == nil {
		return nil, fmt.Errorf("%s: %w: options must not be nil", op, ErrInvalidArgument)
	}
	if opts.Copies <= 0 {
		return nil, fmt.Errorf("%s: %w: Copies must be greater than zero", op, ErrInvalidArgument)
	}
	if err := validateNonZeroIDs("ExcludeProviderID", opts.ExcludeProviderIDs...); err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	if s.resolver == nil {
		return nil, fmt.Errorf("%s: %w: upload resolver not configured", op, ErrUninitialized)
	}
	reservation, err := s.reserveUpload()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	if reservation != nil {
		defer reservation.release()
		var releaseContext func()
		ctx, releaseContext = s.uploadBatcher.bindContext(ctx)
		defer releaseContext()
	}
	opts = cloneUploadOptions(opts)
	if s.source != "" {
		opts = s.withSourceMetadata(opts)
	}
	opts = s.resolveWithCDN(opts)
	opts.DataSetMetadata, opts.ReadMode, err = normalizedDataSetMetadata(opts.DataSetMetadata, *opts.WithCDN, opts.ReadMode)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	if err := validatePullAuthorization(opts.ReadMode, opts.Copies, opts.PullAuthorization); err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	contexts, err := resolverForUpload(s.resolver).ResolveUploadContexts(ctx, selectUploadContextsOptionsFromUpload(opts))
	if err != nil {
		return nil, fmt.Errorf("%s: resolve contexts: %w", op, uploadBatchContextError(ctx, err))
	}
	if err := s.validateStorageContexts(op, contexts); err != nil {
		return nil, err
	}
	if len(contexts) > opts.Copies {
		return nil, fmt.Errorf("%s: %w: resolver returned %d contexts for %d copies", op, ErrInvalidArgument, len(contexts), opts.Copies)
	}
	if err := validateExcludedStorageContexts(op, contexts, opts.ExcludeProviderIDs); err != nil {
		return nil, err
	}
	contexts = append([]StorageContext(nil), contexts...)
	if _, err := s.resolveUploadTargets(ctx, op, contexts, opts.ReadMode); err != nil {
		return nil, uploadBatchContextError(ctx, err)
	}
	if err := s.validateUploadContextsWritable(ctx, contexts); err != nil {
		return nil, fmt.Errorf("%s: %w", op, uploadBatchContextError(ctx, err))
	}
	if r == nil {
		return nil, fmt.Errorf("%s: %w: nil reader", op, ErrInvalidArgument)
	}
	return s.uploadWithContexts(ctx, op, r, contexts, opts, opts.Copies, true, reservation)
}

// UploadToContexts uploads to the exact contexts supplied by the caller. The
// first context is primary; later contexts receive provider-to-provider pulls.
// Multiple restricted targets require opts.PullAuthorization. Otherwise
// opts may be nil. When batching is configured, cancellation follows the
// ownership-transfer contract documented by [Service.Upload].
// Each unbound target reuses its writable data set across calls to this
// service, with or without batching.
// For a bound primary, the configured [DataSetValidator] runs before the
// first read from r and again before commit.
// Standalone targets need [WithFWSSDataSetReader] configured on the context.
func (s *Service) UploadToContexts(ctx context.Context, r io.Reader, contexts []StorageContext, opts *UploadToContextsOptions) (*UploadResult, error) {
	const op = "storage.Service.UploadToContexts"
	if err := s.checkInit(); err != nil {
		return nil, err
	}
	reservation, err := s.reserveUpload()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	if reservation != nil {
		defer reservation.release()
		var releaseContext func()
		ctx, releaseContext = s.uploadBatcher.bindContext(ctx)
		defer releaseContext()
	}
	contexts = append([]StorageContext(nil), contexts...)
	if err := s.validateStorageContexts(op, contexts); err != nil {
		return nil, err
	}
	mode, err := s.resolveUploadTargets(ctx, op, contexts, "")
	if err != nil {
		return nil, uploadBatchContextError(ctx, err)
	}
	var authorize AuthorizeFunc
	if opts != nil {
		authorize = opts.PullAuthorization
	}
	if err := validatePullAuthorization(mode, len(contexts), authorize); err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	if err := s.validateUploadContextsWritable(ctx, contexts); err != nil {
		return nil, fmt.Errorf("%s: %w", op, uploadBatchContextError(ctx, err))
	}
	if r == nil {
		return nil, fmt.Errorf("%s: %w: nil reader", op, ErrInvalidArgument)
	}
	if primary, ok := contexts[0].(*DataSetContext); ok {
		if err := primary.core.validateDataSet(ctx, op, &primary.ref); err != nil {
			return nil, uploadBatchContextError(ctx, err)
		}
	}
	return s.uploadWithContexts(ctx, op, r, contexts, uploadOptionsFromUploadToContexts(opts), len(contexts), false, reservation)
}

func (s *Service) validateUploadContextsWritable(ctx context.Context, contexts []StorageContext) error {
	for i, target := range contexts {
		target = uploadTarget(target)
		contexts[i] = target
		if err := target.checkUploadSupport(ctx); err != nil {
			return fmt.Errorf("target %d: %w", i, err)
		}
		if _, bound := target.DataSetRef(); !bound {
			if provider, ok := target.(*ProviderContext); ok {
				target = s.uploadProvider(provider)
			}
			var err error
			contexts[i], err = s.uploadTargets().checkSharedUpload(ctx, target)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// A fresh snapshot already includes this reader's writable record.
func resolveUploadTarget(ctx context.Context, target StorageContext, payer common.Address) (StorageContext, error) {
	ref, bound := target.DataSetRef()
	if !bound {
		return target, nil
	}
	if ds, ok := target.(*DataSetContext); ok {
		resolved, err := ds.resolveTransfer(ctx)
		if err != nil {
			return nil, err
		}
		if ds.core.binding == nil {
			return resolved, nil
		}
	}
	if err := checkUploadDataSet(ctx, target.dataSetReader(), payer, ref, false); err != nil {
		return nil, err
	}
	return target, nil
}

// resolveUploadTargets works on the operation's copy of the target slice.
func (s *Service) resolveUploadTargets(ctx context.Context, op string, contexts []StorageContext, want ReadMode) (ReadMode, error) {
	for i, target := range contexts {
		if err := checkUploadReader(target); err != nil {
			return "", fmt.Errorf("%s: target %d: %w", op, i, err)
		}
		resolved, err := resolveUploadTarget(ctx, target, s.payerAddr)
		if err != nil {
			return "", fmt.Errorf("%s: target %d: %w", op, i, err)
		}
		contexts[i] = resolved
		ref, bound := resolved.DataSetRef()
		if !bound || s.dsReader == nil || sameDataSetReader(resolved.dataSetReader(), s.dsReader) {
			continue
		}
		if err := checkUploadDataSet(ctx, s.dsReader, s.payerAddr, ref, false); err != nil {
			return "", fmt.Errorf("%s: target %d: %w", op, i, err)
		}
	}
	return resolveTargetModes(ctx, op, contexts, want)
}

func sameDataSetReader(a, b FWSSDataSetReader) bool {
	return (a == nil || reflect.ValueOf(a).Comparable()) && a == b
}

func checkUploadDataSet(ctx context.Context, reader FWSSDataSetReader, payer common.Address, ref DataSetRef, shared bool) error {
	id := ref.dataSetID
	if reader == nil {
		return fmt.Errorf("%w: no FWSSDataSetReader for data set %s", ErrUninitialized, id)
	}
	info, err := reader.GetDataSet(ctx, id)
	if err != nil {
		return fmt.Errorf("validate data set %s: %w", id, ref.uploadReadError(ctx, err))
	}
	return ref.verifyUploadRecord(info, payer, shared)
}

func checkRecordID(info *warmstorage.DataSetInfo, id types.BigInt, shared bool) error {
	if info != nil && info.DataSetID.Equal(id) {
		return nil
	}
	if shared && info != nil && !info.DataSetID.IsZero() {
		return fmt.Errorf("%w: got data set %s, expected %s", ErrDataSetCorrelationConflict, info.DataSetID, id)
	}
	return fmt.Errorf("%w: no matching record for data set %s", ErrDataSetUnavailable, id)
}

func validateUploadTerms(id types.BigInt, end types.Epoch, defaultTerms bool) error {
	if err := validateDataSetAcceptsUploads(id, end); err != nil {
		return err
	}
	if !defaultTerms {
		return fmt.Errorf("data set %s: %w", id, ErrUnsupportedStorageTerms)
	}
	return nil
}

func cloneMetadata(opts *UploadOptions) map[string]string {
	if opts == nil || len(opts.PieceMetadata) == 0 {
		return nil
	}
	out := make(map[string]string, len(opts.PieceMetadata))
	maps.Copy(out, opts.PieceMetadata)
	return out
}

// withSourceMetadata returns a shallow clone of opts with the manager-level
// "source" key injected into DataSetMetadata, unless the caller already set it.
func (s *Service) withSourceMetadata(opts *UploadOptions) *UploadOptions {
	if opts == nil {
		return &UploadOptions{
			DataSetMetadata: map[string]string{"source": s.source},
		}
	}
	if _, ok := opts.DataSetMetadata["source"]; ok {
		return opts // caller override wins
	}
	cloned := *opts
	cloned.DataSetMetadata = make(map[string]string, len(opts.DataSetMetadata)+1)
	maps.Copy(cloned.DataSetMetadata, opts.DataSetMetadata)
	cloned.DataSetMetadata["source"] = s.source
	return &cloned
}

// resolveWithCDN returns a shallow clone of opts with WithCDN resolved to a
// non-nil *bool: caller-provided value wins, otherwise the manager-level
// [Options.DefaultWithCDN] default is used. A nil opts is lifted to an empty
// UploadOptions so downstream code can assume opts != nil when CDN is
// relevant.
func (s *Service) resolveWithCDN(opts *UploadOptions) *UploadOptions {
	if opts == nil {
		b := s.defaultWithCDN
		return &UploadOptions{WithCDN: &b}
	}
	if opts.WithCDN != nil {
		return opts
	}
	cloned := *opts
	b := s.defaultWithCDN
	cloned.WithCDN = &b
	return &cloned
}

func cloneUploadOptions(opts *UploadOptions) *UploadOptions {
	if opts == nil {
		return nil
	}
	out := *opts
	out.PieceMetadata = cloneStringMap(opts.PieceMetadata)
	out.DataSetMetadata = cloneStringMap(opts.DataSetMetadata)
	out.ExcludeProviderIDs = cloneBigIntSlice(opts.ExcludeProviderIDs)
	out.WithCDN = copyBoolPtr(opts.WithCDN)
	return &out
}

func uploadOptionsFromUploadToContexts(opts *UploadToContextsOptions) *UploadOptions {
	if opts == nil {
		return nil
	}
	return &UploadOptions{
		PieceMetadata:     cloneStringMap(opts.PieceMetadata),
		PieceCID:          opts.PieceCID,
		OnProgress:        opts.OnProgress,
		OnStored:          opts.OnStored,
		OnPiecesAdded:     opts.OnPiecesAdded,
		OnPiecesConfirmed: opts.OnPiecesConfirmed,
		PullAuthorization: opts.PullAuthorization,
		OnCopyComplete:    opts.OnCopyComplete,
		OnCopyFailed:      opts.OnCopyFailed,
		OnPullProgress:    opts.OnPullProgress,
	}
}

func uploadOptionsFromContext(opts *ContextUploadOptions) *UploadOptions {
	if opts == nil {
		return nil
	}
	return &UploadOptions{
		PieceMetadata:     cloneStringMap(opts.PieceMetadata),
		PieceCID:          opts.PieceCID,
		OnProgress:        opts.OnProgress,
		OnStored:          opts.OnStored,
		OnPiecesAdded:     opts.OnPiecesAdded,
		OnPiecesConfirmed: opts.OnPiecesConfirmed,
	}
}

func selectUploadContextsOptionsFromUpload(opts *UploadOptions) SelectUploadContextsOptions {
	if opts == nil {
		return SelectUploadContextsOptions{}
	}
	return SelectUploadContextsOptions{
		Copies:                 opts.Copies,
		ReadMode:               opts.ReadMode,
		ExcludeProviderIDs:     cloneBigIntSlice(opts.ExcludeProviderIDs),
		DataSetMetadata:        cloneStringMap(opts.DataSetMetadata),
		AllowUnendorsedPrimary: opts.AllowUnendorsedPrimary,
		WithCDN:                copyBoolPtr(opts.WithCDN),
	}
}

func selectProviderContextOptionsForReplacement(opts *UploadOptions, usedProviders map[string]types.BigInt) SelectProviderContextOptions {
	excluded := make([]types.BigInt, 0, len(usedProviders))
	var metadata map[string]string
	var withCDN *bool
	var mode ReadMode
	if opts != nil {
		mode = opts.ReadMode
		excluded = dedupeIDs(cloneBigIntSlice(opts.ExcludeProviderIDs))
		metadata = cloneStringMap(opts.DataSetMetadata)
		withCDN = copyBoolPtr(opts.WithCDN)
	}
	seen := make(map[string]struct{}, len(excluded)+len(usedProviders))
	for _, id := range excluded {
		seen[idconv.Key(id)] = struct{}{}
	}
	for _, id := range usedProviders {
		key := idconv.Key(id)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		excluded = append(excluded, copyBigInt(id))
	}
	return SelectProviderContextOptions{
		ExcludeProviderIDs: excluded,
		ReadMode:           mode,
		DataSetMetadata:    metadata,
		WithCDN:            withCDN,
	}
}

func validateDataSetAcceptsUploads(dataSetID types.BigInt, pdpEndEpoch types.Epoch) error {
	if pdpEndEpoch == 0 {
		return nil
	}
	return &DataSetPDPPaymentTerminatedError{
		DataSetID:   dataSetID.Copy(),
		PDPEndEpoch: pdpEndEpoch,
	}
}

func validateConfirmedPieceIDs(ids []types.BigInt, want int) error {
	if len(ids) != want {
		return fmt.Errorf("commit result missing confirmed identifiers: got %d pieceIDs want %d", len(ids), want)
	}
	return nil
}
