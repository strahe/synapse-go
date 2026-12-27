package storage

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/big"
	"net/url"
	"sort"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ipfs/go-cid"

	"github.com/strahe/synapse-go/chain"
	"github.com/strahe/synapse-go/internal/fwssauth"
	"github.com/strahe/synapse-go/internal/ifaceutil"
	ityped "github.com/strahe/synapse-go/internal/typeddata"
	"github.com/strahe/synapse-go/internal/uploadcheck"
	"github.com/strahe/synapse-go/internal/uploadsize"
	"github.com/strahe/synapse-go/pdp"
	"github.com/strahe/synapse-go/piece"
	"github.com/strahe/synapse-go/signer"
	"github.com/strahe/synapse-go/types"
)

var (
	mustABIArguments           = fwssauth.MustArguments
	createDataSetWithTermsArgs = fwssauth.CreateDataSetWithTerms
	createDataSetArgs          = fwssauth.CreateDataSet
	addPiecesArgs              = mustABIArguments("uint256", "string[][]", "string[][]", "bytes")
	createAndAddArgs           = fwssauth.CreateAndAdd
	bytesArgs                  = mustABIArguments("bytes")
)

var (
	randReader                   io.Reader = rand.Reader
	estimateAddPiecesMessageSize           = pdp.EstimateAddPiecesMessageSize
)

const (
	cdnMetadataKey         = "withCDN"
	maxMetadataKeyLength   = 32
	maxMetadataValueLength = 96
	maxDataSetMetadataKeys = 10
	maxPieceMetadataKeys   = 3
	secp256k1SignatureSize = 65
)

// pdpProviderClient is the provider HTTP API surface required by storage contexts.
type pdpProviderClient interface {
	CheckRestrictedSupport(context.Context) error
	UploadPieceStreaming(context.Context, io.Reader, pdp.UploadPieceStreamingOptions) (*pdp.UploadStreamingResult, error)
	DownloadPiece(context.Context, cid.Cid) (io.ReadCloser, int64, error)
	DownloadPieceWithAuthorization(context.Context, cid.Cid, AuthorizeFunc) (io.ReadCloser, int64, error)
	WaitForPieceParked(context.Context, cid.Cid, time.Duration) error
	PullPieces(context.Context, pdp.PullRequest) (*pdp.PullResult, error)
	PullPiecesWithAuthorization(context.Context, pdp.PullRequest, AuthorizeFunc) (*pdp.PullResult, error)
	WaitForPullComplete(context.Context, pdp.PullRequest, time.Duration, func(*pdp.PullResult)) (*pdp.PullResult, error)
	WaitForPullCompleteWithAuthorization(context.Context, pdp.PullRequest, time.Duration, func(*pdp.PullResult), AuthorizeFunc) (*pdp.PullResult, error)
	AddPieces(context.Context, types.BigInt, []pdp.AddPieceInput, []byte) (*pdp.AddPiecesResult, error)
	GetAddPiecesStatus(context.Context, string) (*pdp.AddPiecesStatus, error)
	WaitForPiecesAdded(context.Context, string, time.Duration) (*pdp.AddPiecesStatus, error)
	CreateDataSet(context.Context, common.Address, []byte) (*pdp.CreateDataSetResult, error)
	GetDataSetCreationStatus(context.Context, string) (*pdp.CreateDataSetStatus, error)
	WaitForDataSetCreated(context.Context, string, time.Duration) (*pdp.CreateDataSetStatus, error)
	CreateDataSetAndAddPieces(context.Context, common.Address, []pdp.AddPieceInput, []byte) (*pdp.CreateDataSetResult, error)
	GetCreateDataSetAndAddPiecesStatus(context.Context, string) (*pdp.CreateAndAddPiecesStatus, error)
	WaitForCreateDataSetAndAddPieces(context.Context, string, time.Duration) (*pdp.AddPiecesStatus, error)
	SchedulePieceDeletions(ctx context.Context, dataSetID types.BigInt, pieceIDs []types.BigInt, extraData []byte) (common.Hash, error)
	TerminateService(context.Context, pdp.TerminateServiceRequest) (*pdp.TerminateServiceResult, error)
	// Waiting errors return the last status read, if any.
	WaitForTerminateService(context.Context, types.BigInt, time.Duration, func(common.Hash), ...pdp.WaitForTerminateServiceOption) (*pdp.TerminateServiceStatus, error)
}

// Provider holds the on-chain identity of a storage provider.
type Provider struct {
	ID              types.BigInt   // provider ID from SPRegistry
	ServiceURL      string         // base URL of the provider's PDP HTTP API
	ServiceProvider common.Address // provider's EVM address
	Payee           common.Address // address that receives payments
}

// ContextOption configures provider and data-set contexts during construction.
// Nil options are ignored.
type ContextOption func(*contextCore)

// ProviderContext represents one provider without a bound data set.
// CreateAndAdd operations create a new data set, and Pull operations fetch
// pieces for a later create-and-add. It is safe for concurrent use; concurrent
// explicit create operations are independent. [ProviderContext.Upload]
// shares a data set across calls.
type ProviderContext struct {
	core *contextCore
}

// DataSetContext represents one immutable provider + data-set target. Commit
// and Pull operations always target Ref. It is safe for concurrent use.
type DataSetContext struct {
	core *contextCore
	ref  DataSetRef
}

// Each unbound batch uses one context to validate all of its pieces.
type uploadChecks struct {
	dataSetReader    FWSSDataSetReader
	serviceReader    FWSSDataSetReader // Set only for a distinct service reader.
	dataSetValidator DataSetValidator
}

// contextCore contains the immutable configuration shared by provider and
// data-set contexts. Mutable inputs are copied before a core is published.
type contextCore struct {
	legacyPieceStorageIDLimit    uint64
	legacyPieceStorageIDLimitSet bool
	provider                     Provider
	client                       pdpProviderClient
	signer                       signer.StorageSigner
	payer                        common.Address
	chainID                      types.ChainID
	recordKeeper                 common.Address
	withCDN                      bool
	cdnInherited                 bool
	cdnRetriever                 CDNRetriever
	logger                       *slog.Logger
	uploadBatcher                *UploadBatcher
	targets                      *uploadTargets

	dataSetMetadata map[string]string
	readMode        ReadMode
	readExplicit    bool
	binding         *dataSetBinding
	uploadCheck     *uploadcheck.Scope

	// Optional read/write collaborators used by lifecycle methods that read
	// PDP/FWSS state (GetScheduledRemovals, PieceStatus, DeletePiece by CID,
	// Upload or Commit to an existing data set, TerminateService).
	// All are nil by default; methods that require one return a descriptive
	// error when it is unset. High-level uploads and commits to existing
	// data sets require a dataSetReader.
	pdpCaller      PDPVerifierReader
	pdpConfig      PDPConfigReader
	fwssTerminator FWSSTerminator
	uploadChecks
	paymentReader PaymentStateReader
	epochReader   EpochReader
	paymentToken  common.Address

	// commitStatusRound bounds one provider status query or on-chain record read
	// when a commit can be confirmed from the record. Zero uses
	// commitStatusRoundTimeout.
	commitStatusRound time.Duration
}

// NewProviderContext creates an immutable context for the given provider and
// PDP client. CreateAndAdd creates a data set; Pull stages pieces for Commit.
// provider.ID and provider.ServiceURL are validated here; client must not be
// nil. storageSigner may be nil or typed-nil; signing prerequisites
// (such as a non-nil signer plus
// chain/payer/record-keeper options) are validated by the write paths that need
// them, e.g. PresignForCommit. [WithPayer] configures the payer independently
// from storageSigner.
func NewProviderContext(provider Provider, client *pdp.Client, storageSigner signer.StorageSigner, opts ...ContextOption) (*ProviderContext, error) {
	return newProviderContext(provider, client, storageSigner, opts...)
}

func newProviderContext(provider Provider, client pdpProviderClient, storageSigner signer.StorageSigner, opts ...ContextOption) (*ProviderContext, error) {
	client = ifaceutil.NormalizeNil(client)
	if provider.ID.IsZero() {
		return nil, fmt.Errorf("storage.NewProviderContext: %w: zero provider ID", ErrInvalidArgument)
	}
	if provider.ServiceURL == "" {
		return nil, fmt.Errorf("storage.NewProviderContext: %w: empty provider service URL", ErrInvalidArgument)
	}
	if client == nil {
		return nil, fmt.Errorf("storage.NewProviderContext: %w: nil PDP client", ErrInvalidArgument)
	}
	core := &contextCore{
		provider: Provider{
			ID:              copyBigInt(provider.ID),
			ServiceURL:      provider.ServiceURL,
			ServiceProvider: provider.ServiceProvider,
			Payee:           provider.Payee,
		},
		client: client,
		signer: normalizeOptional(storageSigner),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(core)
		}
	}
	_, present := core.dataSetMetadata[readMetadataKey]
	core.readExplicit = core.readMode != "" || present
	metadata, mode, err := normalizedDataSetMetadata(core.dataSetMetadata, core.withCDN, core.readMode)
	if err != nil {
		return nil, fmt.Errorf("storage.NewProviderContext: %w", err)
	}
	core.dataSetMetadata = metadata
	core.readMode = mode
	if !core.legacyPieceStorageIDLimitSet {
		if network, err := chain.FromID(int64(core.chainID)); err == nil {
			core.legacyPieceStorageIDLimit = network.LegacyPieceStorageIDLimit()
		}
	}
	if core.uploadBatcher != nil {
		core.targets = core.uploadBatcher.targets
	} else {
		core.targets = newUploadTargets(context.Background(), defaultSharedDataSetPollInterval, defaultSharedDataSetVisibleTimeout)
	}
	return &ProviderContext{core: core}, nil
}

// WithLegacyPieceStorageIDLimit overrides the first compact data set ID.
// Without this option, known ChainIDs supply their deployment's cutoff.
// Explicit zero skips legacy piece-count checks. The last option wins.
func WithLegacyPieceStorageIDLimit(limit uint64) ContextOption {
	return func(c *contextCore) {
		c.legacyPieceStorageIDLimit = limit
		c.legacyPieceStorageIDLimitSet = true
	}
}

func (c *ProviderContext) dataSetReader() FWSSDataSetReader { return c.core.dataSetReader }

func (c *DataSetContext) dataSetReader() FWSSDataSetReader { return c.core.dataSetReader }

func (c *ProviderContext) legacyPieceStorageLimit() uint64 { return c.core.legacyPieceStorageIDLimit }

func (c *DataSetContext) legacyPieceStorageLimit() uint64 { return c.core.legacyPieceStorageIDLimit }

// NewDataSetContext creates an immutable context bound to ref. storageSigner
// and [WithPayer] have the same independent signer and payer semantics as
// [NewProviderContext].
func NewDataSetContext(provider Provider, client *pdp.Client, storageSigner signer.StorageSigner, ref DataSetRef, opts ...ContextOption) (*DataSetContext, error) {
	return newDataSetContext(provider, client, storageSigner, ref, opts...)
}

func newDataSetContext(provider Provider, client pdpProviderClient, storageSigner signer.StorageSigner, ref DataSetRef, opts ...ContextOption) (*DataSetContext, error) {
	providerCtx, err := newProviderContext(provider, client, storageSigner, opts...)
	if err != nil {
		return nil, err
	}
	dataSetCtx, err := providerCtx.ForDataSet(ref)
	if err != nil {
		return nil, fmt.Errorf("storage.NewDataSetContext: %w", err)
	}
	return dataSetCtx, nil
}

// ForDataSet binds ref offline. Use [Service.NewDataSetContext] to open a
// verified source for [DataSetContext.PieceURL]. The receiver remains unbound.
func (c *ProviderContext) ForDataSet(ref DataSetRef) (*DataSetContext, error) {
	if c == nil || c.core == nil {
		return nil, fmt.Errorf("storage.ProviderContext.ForDataSet: %w: nil context", ErrInvalidArgument)
	}
	if !ref.valid() {
		return nil, fmt.Errorf("storage.ProviderContext.ForDataSet: %w: invalid data-set ref", ErrInvalidArgument)
	}
	if !ref.providerID.Equal(c.core.provider.ID) {
		return nil, fmt.Errorf(
			"storage.ProviderContext.ForDataSet: %w: data set providerID %s does not match context providerID %s",
			ErrInvalidArgument,
			ref.providerID.String(),
			c.core.provider.ID.String(),
		)
	}
	return &DataSetContext{core: c.core, ref: copyDataSetRef(ref)}, nil
}

// WithPayer sets the EVM address that pays for storage.
func WithPayer(payer common.Address) ContextOption {
	return func(c *contextCore) { c.payer = payer }
}

// WithChainID sets the EIP-155 chain ID used for EIP-712 domain separation.
func WithChainID(chainID types.ChainID) ContextOption {
	return func(c *contextCore) { c.chainID = chainID }
}

// WithRecordKeeper sets the FWSS contract address (record-keeper) used for
// EIP-712 signing and passed to the PDP provider for Pull and dataset creation.
func WithRecordKeeper(addr common.Address) ContextOption {
	return func(c *contextCore) { c.recordKeeper = addr }
}

// WithDataSetMetadata sets the key-value metadata stored with the data set on creation.
// The "withCDN" key is reserved. It is rejected when CDN is off and set to
// an empty string when CDN is on, regardless of option order.
func WithDataSetMetadata(metadata map[string]string) ContextOption {
	return func(c *contextCore) { c.dataSetMetadata = metadata }
}

// WithCDN enables CDN services for the data set and CDN-first downloads when
// a retriever is configured. When true, a "withCDN" metadata marker is added
// to the EIP-712 dataset-creation message; the contract activates CDN and
// applies its configured lockup upon seeing it.
func WithCDN(enabled bool) ContextOption {
	return func(c *contextCore) { c.withCDN = enabled }
}

// WithCDNRetriever injects the optional CDN retriever used by context downloads.
func WithCDNRetriever(r CDNRetriever) ContextOption {
	return func(c *contextCore) { c.cdnRetriever = normalizeOptional(r) }
}

// WithLogger sets the logger used for internal warnings.
func WithLogger(logger *slog.Logger) ContextOption {
	return func(c *contextCore) { c.logger = logger }
}

// WithUploadBatcher enables commit batching for high-level Upload calls made
// through the constructed context. Accepted work uses the batcher's lifecycle
// rather than the individual Upload context. The caller retains ownership of
// batcher.
func WithUploadBatcher(batcher *UploadBatcher) ContextOption {
	return func(c *contextCore) { c.uploadBatcher = batcher }
}

// WithPDPVerifierReader injects a reader for PDPVerifier contract state.
// Required by [DataSetContext.GetScheduledRemovals],
// [DataSetContext.PieceStatus], [DataSetContext.DeletePiece], and
// [DataSetContext.DeletePieces].
func WithPDPVerifierReader(r PDPVerifierReader) ContextOption {
	return func(c *contextCore) { c.pdpCaller = normalizeOptional(r) }
}

// WithPDPConfigReader injects an optional reader for FWSSView PDPConfig used
// to estimate the challenge window and proof deadline in [DataSetContext.PieceStatus].
func WithPDPConfigReader(r PDPConfigReader) ContextOption {
	return func(c *contextCore) { c.pdpConfig = normalizeOptional(r) }
}

// WithFWSSTerminator injects the direct transaction dependency used by
// [DataSetContext.TerminateService] when SkipProvider is enabled.
func WithFWSSTerminator(t FWSSTerminator) ContextOption {
	return func(c *contextCore) { c.fwssTerminator = normalizeOptional(t) }
}

// WithFWSSDataSetReader supplies the reader required for high-level uploads,
// [Service.Prepare] with contexts, commits to existing data sets and new
// [DataSetContext] termination requests. The reader must use the context's
// chain and record keeper. Unbound and offline-bound upload targets also
// require [DataSetSnapshotReader]. Termination checks use only
// [FWSSDataSetReader.GetDataSet].
//
// The reader also enables creation recovery and on-chain confirmation of
// SDK-signed commits. Use a deadline when waiting for those commits because
// provider status errors alone do not stop confirmation.
func WithFWSSDataSetReader(r FWSSDataSetReader) ContextOption {
	return func(c *contextCore) { c.dataSetReader = normalizeOptional(r) }
}

// WithDataSetValidator injects the validator used before uploading or
// committing pieces to an existing data set and before pricing a shared append.
func WithDataSetValidator(v DataSetValidator) ContextOption {
	return func(c *contextCore) { c.dataSetValidator = normalizeOptional(v) }
}

// WithPaymentStateReader injects payment readers for provider-relayed
// termination debt pre-checks.
func WithPaymentStateReader(pay PaymentStateReader, epochs EpochReader, token common.Address) ContextOption {
	return func(c *contextCore) {
		c.paymentReader = normalizeOptional(pay)
		c.epochReader = normalizeOptional(epochs)
		c.paymentToken = token
	}
}

// Store streams data to the provider and waits for it to be parked.
func (c *ProviderContext) Store(ctx context.Context, r io.Reader, opts *StoreOptions) (*StoreResult, error) {
	return c.core.store(ctx, "storage.ProviderContext.Store", r, opts)
}

// Store streams data to the provider and waits for it to be parked.
func (c *DataSetContext) Store(ctx context.Context, r io.Reader, opts *StoreOptions) (*StoreResult, error) {
	target, err := c.resolveTransfer(ctx)
	if err != nil {
		return nil, err
	}
	return target.core.store(ctx, "storage.DataSetContext.Store", r, opts)
}

// store streams data to the provider and waits for it to be parked.
// The reader is consumed in a single pass. opts may be nil.
func (c *contextCore) store(ctx context.Context, op string, r io.Reader, opts *StoreOptions) (*StoreResult, error) {
	if r == nil {
		return nil, fmt.Errorf("%s: %w: nil reader", op, ErrInvalidArgument)
	}
	if opts == nil {
		opts = &StoreOptions{}
	}
	size, err := uploadsize.Remaining(r)
	if err != nil {
		return nil, fmt.Errorf("%s: %w: %w", op, ErrInvalidArgument, err)
	}
	if opts.PieceCID.Defined() {
		info, err := piece.ParseV2(opts.PieceCID)
		if err != nil {
			return nil, fmt.Errorf("%s: invalid PieceCID: %w", op, err)
		}
		size = int64(info.RawSize)
	}
	res, err := c.client.UploadPieceStreaming(c.uploadCheck.Request(ctx), r, pdp.UploadPieceStreamingOptions{
		ReadMode:   pdp.ReadMode(c.readMode),
		Size:       size,
		PieceCID:   opts.PieceCID,
		OnProgress: opts.OnProgress,
	})
	if err != nil {
		return nil, fmt.Errorf("%s: upload: %w", op, err)
	}
	if !res.PieceCID.Defined() {
		return nil, errors.New(op + ": upload returned undefined PieceCIDv2")
	}
	if _, err := piece.ParseV2(res.PieceCID); err != nil {
		return nil, fmt.Errorf("%s: upload returned invalid PieceCIDv2: %w", op, err)
	}
	if err := c.client.WaitForPieceParked(ctx, res.PieceCID, 0); err != nil {
		return nil, fmt.Errorf("%s: wait for parked: %w", op, err)
	}
	return &StoreResult{PieceCID: res.PieceCID, Size: res.Size}, nil
}

// PresignForCommit signs a create-and-add payload for a new data set.
func (c *ProviderContext) PresignForCommit(ctx context.Context, pieces []PieceInput) ([]byte, error) {
	return c.presignForCommit(ctx, pieces, nil)
}

func (c *ProviderContext) presignForCommit(ctx context.Context, pieces []PieceInput, id *types.BigInt) ([]byte, error) {
	extra, _, err := c.core.presignForCommit(ctx, "storage.ProviderContext.PresignForCommit", nil, pieces, id)
	return extra, err
}

// PresignForCommit signs an add-pieces payload for the bound data set.
func (c *DataSetContext) PresignForCommit(ctx context.Context, pieces []PieceInput) ([]byte, error) {
	extraData, _, err := c.core.presignForCommit(ctx, "storage.DataSetContext.PresignForCommit", &c.ref, pieces, nil)
	return extraData, err
}

func (c *DataSetContext) presignForCommit(ctx context.Context, pieces []PieceInput, _ *types.BigInt) ([]byte, error) {
	return c.PresignForCommit(ctx, pieces)
}

func (c *contextCore) presignForCommit(
	ctx context.Context,
	op string,
	ref *DataSetRef,
	pieces []PieceInput,
	requestedClientDataSetID *types.BigInt,
) ([]byte, *types.BigInt, error) {
	return presignCommitAuthorization(ctx, op, commitAuthorization{
		identity:                  c.identity(),
		provider:                  c.providerInfo(),
		signer:                    c.signer,
		dataSetMetadata:           c.dataSetMetadata,
		legacyPieceStorageIDLimit: c.legacyPieceStorageIDLimit,
	}, ref, pieces, requestedClientDataSetID)
}

type commitAuthorization struct {
	legacyPieceStorageIDLimit uint64
	identity                  ContextIdentity
	provider                  Provider
	signer                    signer.StorageSigner
	dataSetMetadata           map[string]string
}

func presignCommitAuthorization(
	ctx context.Context,
	op string,
	auth commitAuthorization,
	ref *DataSetRef,
	pieces []PieceInput,
	requestedClientDataSetID *types.BigInt,
) ([]byte, *types.BigInt, error) {
	if err := validateLegacyAddPiecesBatch(op, ref, auth.legacyPieceStorageIDLimit, len(pieces)); err != nil {
		return nil, nil, err
	}
	pieceCIDs, err := validateCommitPieces(op, pieces)
	if err != nil {
		return nil, nil, err
	}
	if auth.signer == nil {
		return nil, nil, fmt.Errorf("%s: %w: nil signer", op, ErrInvalidArgument)
	}
	if !auth.identity.ChainID.IsValid() {
		return nil, nil, fmt.Errorf("%s: %w: invalid chainID", op, ErrInvalidArgument)
	}
	if auth.identity.RecordKeeper == (common.Address{}) {
		return nil, nil, fmt.Errorf("%s: %w: zero recordKeeper", op, ErrInvalidArgument)
	}
	if auth.identity.Payer == (common.Address{}) {
		return nil, nil, fmt.Errorf("%s: %w: zero payer", op, ErrInvalidArgument)
	}

	pieceMetadata := make([][]ityped.MetadataEntry, 0, len(pieces))
	for _, p := range pieces {
		meta, err := pieceMetadataEntries(p.PieceMetadata)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", op, err)
		}
		pieceMetadata = append(pieceMetadata, meta)
	}
	pieceMetadata = ityped.CompactPieceMetadata(pieceMetadata)
	if err := ctx.Err(); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", op, err)
	}

	domain := ityped.NewDomain(auth.identity.ChainID.BigInt(), auth.identity.RecordKeeper)
	signHash := func(hash []byte) ([]byte, error) { return auth.signer.SignHash(hash) }

	if ref != nil {
		if requestedClientDataSetID != nil {
			return nil, nil, fmt.Errorf("%s: %w: ClientDataSetID is only valid when creating a data set", op, ErrInvalidArgument)
		}
		if err := ctx.Err(); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", op, err)
		}
		nonce, err := randomUint256()
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", op, err)
		}
		unsignedExtraData, err := encodeAddPiecesExtraData(nonce, pieceMetadata, make([]byte, secp256k1SignatureSize))
		if err != nil {
			return nil, nil, err
		}
		if err := validateAddPiecesMessageSize(op, pieceCIDs, unsignedExtraData); err != nil {
			return nil, nil, err
		}
		sig, err := ityped.SignAddPieces(signHash, domain, ref.clientDataSetID.Big(), nonce, pieceCIDs, pieceMetadata)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: sign add pieces: %w", op, err)
		}
		extraData, err := encodeAddPiecesExtraData(nonce, pieceMetadata, signatureBytes(sig))
		if err != nil {
			return nil, nil, err
		}
		return extraData, nil, nil
	}

	clientDataSetID, err := clientDataSetIDOrRandom(requestedClientDataSetID)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", op, err)
	}
	dataSetMetadata, err := metadataEntries(auth.dataSetMetadata, maxDataSetMetadataKeys)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", op, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", op, err)
	}
	unsignedCreatePayload, err := encodeCreateDataSetExtraData(auth.identity.Payer, clientDataSetID.Big(), dataSetMetadata, make([]byte, secp256k1SignatureSize))
	if err != nil {
		return nil, nil, err
	}
	unsignedAddPayload, err := encodeAddPiecesExtraData(new(big.Int), pieceMetadata, make([]byte, secp256k1SignatureSize))
	if err != nil {
		return nil, nil, err
	}
	unsignedExtraData, err := encodeCreateAndAddExtraData(unsignedCreatePayload, unsignedAddPayload)
	if err != nil {
		return nil, nil, err
	}
	if err := validateAddPiecesMessageSize(op, pieceCIDs, unsignedExtraData); err != nil {
		return nil, nil, err
	}
	createSig, err := ityped.SignCreateDataSet(signHash, domain, clientDataSetID.Big(), auth.provider.Payee, dataSetMetadata)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: sign create dataset: %w", op, err)
	}
	nonce, err := randomUint256()
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", op, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", op, err)
	}
	addSig, err := ityped.SignAddPieces(signHash, domain, clientDataSetID.Big(), nonce, pieceCIDs, pieceMetadata)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: sign add pieces: %w", op, err)
	}
	createPayload, err := encodeCreateDataSetExtraData(auth.identity.Payer, clientDataSetID.Big(), dataSetMetadata, signatureBytes(createSig))
	if err != nil {
		return nil, nil, err
	}
	addPayload, err := encodeAddPiecesExtraData(nonce, pieceMetadata, signatureBytes(addSig))
	if err != nil {
		return nil, nil, err
	}
	extraData, err := encodeCreateAndAddExtraData(createPayload, addPayload)
	if err != nil {
		return nil, nil, err
	}
	return extraData, copyBigIntPtr(&clientDataSetID), nil
}

// Pull asks this provider to fetch pieces for a new data set and repeats the
// request until the pull ends, so it also resumes a pull started by
// [ProviderContext.SubmitPull]. While the provider's pull queue is full, it
// waits for the provider's Retry-After and tries again. It succeeds only when
// every requested piece completes. On [pdp.ErrPullFailed], check for a
// non-nil result before inspecting the reported piece statuses.
func (c *ProviderContext) Pull(ctx context.Context, req PullRequest) (*PullResult, error) {
	return c.pull(ctx, req, false)
}

func (c *ProviderContext) pull(ctx context.Context, req PullRequest, failWhenQueueFull bool) (*PullResult, error) {
	return c.core.pull(ctx, "storage.ProviderContext.Pull", nil, req, failWhenQueueFull)
}

// SubmitPull makes one pull request for a new data set and returns the
// provider's current status without waiting for the pull to finish. When the
// provider's pull queue is full, the error matches [pdp.ErrPullQueueFull]
// without retrying; read the delay with errors.AsType[*pdp.HTTPError] and
// resend the same request after RetryAfter. Other transient provider errors
// are retried. Resending the original request reports the existing pull's
// progress, because providers identify a pull by its ExtraData. A valid
// failed status is returned without an error. See [pdp.Client.PullPieces]
// for terminal responses missing requested pieces.
// ExtraData must authorize a create-and-add with default storage terms and
// the context's CDN setting and read mode. [ProviderContext.PresignForCommit]
// produces such an authorization.
// Pull and SubmitPull can use it without a local signer or payer. After every
// piece completes, pass the same ExtraData to [ProviderContext.SubmitCreateAndAdd]
// to create the data set.
func (c *ProviderContext) SubmitPull(ctx context.Context, req PullRequest) (*PullResult, error) {
	if c == nil || c.core == nil {
		return nil, fmt.Errorf("storage.ProviderContext.SubmitPull: %w: nil context", ErrInvalidArgument)
	}
	return c.core.submitPull(ctx, "storage.ProviderContext.SubmitPull", nil, req)
}

// Pull asks this provider to fetch pieces for the bound data set and repeats
// the request until the pull ends, so it also resumes a pull started by
// [DataSetContext.SubmitPull]. While the provider's pull queue is full, it
// waits for the provider's Retry-After and tries again. It succeeds only when
// every requested piece completes. On [pdp.ErrPullFailed], check for a
// non-nil result before inspecting the reported piece statuses.
func (c *DataSetContext) Pull(ctx context.Context, req PullRequest) (*PullResult, error) {
	return c.pull(ctx, req, false)
}

func (c *DataSetContext) pull(ctx context.Context, req PullRequest, failWhenQueueFull bool) (*PullResult, error) {
	target, err := c.resolveTransfer(ctx)
	if err != nil {
		return nil, err
	}
	return target.core.pull(ctx, "storage.DataSetContext.Pull", &c.ref, req, failWhenQueueFull)
}

// SubmitPull makes one pull request for the bound data set and returns the
// provider's current status without waiting for the pull to finish. When the
// provider's pull queue is full, the error matches [pdp.ErrPullQueueFull]
// without retrying; read the delay with errors.AsType[*pdp.HTTPError] and
// resend the same request after RetryAfter. Other transient provider errors
// are retried. Resending the original request reports the existing pull's
// progress, because providers identify a pull by its ExtraData. A valid
// failed status is returned without an error. See [pdp.Client.PullPieces]
// for terminal responses missing requested pieces.
// ExtraData is required; after every piece completes, the same ExtraData can
// authorize [DataSetContext.SubmitCommit].
func (c *DataSetContext) SubmitPull(ctx context.Context, req PullRequest) (*PullResult, error) {
	if c == nil || c.core == nil {
		return nil, fmt.Errorf("storage.DataSetContext.SubmitPull: %w: nil context", ErrInvalidArgument)
	}
	target, err := c.resolveTransfer(ctx)
	if err != nil {
		return nil, err
	}
	return target.core.submitPull(ctx, "storage.DataSetContext.SubmitPull", &c.ref, req)
}

// pull waits for req to end. With failWhenQueueFull, a provider whose pull
// queue is full fails the pull instead, so Upload can try another provider.
func (c *contextCore) pull(ctx context.Context, op string, ref *DataSetRef, req PullRequest, failWhenQueueFull bool) (*PullResult, error) {
	ctx, _, delivery := uploadcheck.SplitPull(ctx)
	pdpReq, err := c.buildPullRequest(op, ref, req)
	if err != nil {
		return nil, err
	}
	pdpReq.FailOnQueueFull = failWhenQueueFull
	// A malformed status cannot be reported, so stop polling rather than
	// waiting for the pull to end.
	waitCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var statusErr error
	onStatus := func(snapshot *pdp.PullResult) {
		if statusErr != nil {
			return
		}
		out, err := pullResultFromPDP(snapshot, nil)
		if err != nil {
			statusErr = err
			cancel()
			return
		}
		reportPullProgress(req.OnProgress, out)
	}
	var res *pdp.PullResult
	waitCtx = c.uploadCheck.PullRequest(waitCtx, delivery)
	if pdpReq.AuthorizationRequired {
		res, err = c.client.WaitForPullCompleteWithAuthorization(waitCtx, pdpReq, 0, onStatus, req.PullAuthorization)
	} else {
		res, err = c.client.WaitForPullComplete(waitCtx, pdpReq, 0, onStatus)
	}
	if statusErr != nil {
		return nil, fmt.Errorf("%s: %w", op, statusErr)
	}
	out, err := pullResultFromPDP(res, err)
	if err != nil {
		return out, fmt.Errorf("%s: %w", op, err)
	}
	if err := requireCompletePieces(req.Pieces, out); err != nil {
		return out, fmt.Errorf("%s: %w", op, err)
	}
	return out, nil
}

func (c *contextCore) submitPull(ctx context.Context, op string, ref *DataSetRef, req PullRequest) (*PullResult, error) {
	pdpReq, err := c.buildPullRequest(op, ref, req)
	if err != nil {
		return nil, err
	}
	var res *pdp.PullResult
	ctx = c.uploadCheck.Request(ctx)
	if pdpReq.AuthorizationRequired {
		res, err = c.client.PullPiecesWithAuthorization(ctx, pdpReq, req.PullAuthorization)
	} else {
		res, err = c.client.PullPieces(ctx, pdpReq)
	}
	out, err := pullResultFromPDP(res, err)
	if err != nil {
		return out, fmt.Errorf("%s: %w", op, err)
	}
	reportPullProgress(req.OnProgress, out)
	return out, nil
}

// buildPullRequest validates req and resolves its source URLs.
func (c *contextCore) buildPullRequest(op string, ref *DataSetRef, req PullRequest) (pdp.PullRequest, error) {
	if c.readMode == ReadPublic && req.PullAuthorization != nil {
		return pdp.PullRequest{}, fmt.Errorf("%s: %w: authorized sources require a restricted destination", op, ErrAuthorization)
	}
	if len(req.Pieces) == 0 {
		return pdp.PullRequest{}, fmt.Errorf("%s: %w: no pieces provided", op, ErrInvalidArgument)
	}
	if err := validateLegacyAddPiecesBatch(op, ref, c.legacyPieceStorageIDLimit, len(req.Pieces)); err != nil {
		return pdp.PullRequest{}, err
	}
	if req.From == nil {
		return pdp.PullRequest{}, fmt.Errorf("%s: %w: nil source resolver", op, ErrInvalidArgument)
	}
	if len(req.ExtraData) == 0 {
		return pdp.PullRequest{}, fmt.Errorf("%s: %w: empty extraData", op, ErrInvalidArgument)
	}
	if len(req.Pieces) > pdp.MaxPullPieces {
		distinct := make(map[cid.Cid]struct{}, pdp.MaxPullPieces)
		for _, pc := range req.Pieces {
			distinct[pc] = struct{}{}
			if len(distinct) > pdp.MaxPullPieces {
				return pdp.PullRequest{}, fmt.Errorf("%s: %w: %w: max %d distinct pieces", op, ErrInvalidArgument, pdp.ErrTooManyPieces, pdp.MaxPullPieces)
			}
		}
	}
	if err := validateAddPiecesMessageSize(op, req.Pieces, req.ExtraData); err != nil {
		return pdp.PullRequest{}, err
	}
	pdpReq := pdp.PullRequest{
		ReadMode:              pdp.ReadMode(c.readMode),
		AuthorizationRequired: req.PullAuthorization != nil,
		ExtraData:             append([]byte(nil), req.ExtraData...),
		RecordKeeper:          c.recordKeeper,
	}
	if ref != nil {
		id := copyBigInt(ref.dataSetID)
		pdpReq.DataSetID = &id
	} else if _, err := decodeCreateAndAddAuthorization(op, pdpReq.ExtraData, c.withCDN, c.readMode); err != nil {
		return pdp.PullRequest{}, err
	}

	for i, pieceCID := range req.Pieces {
		if !pieceCID.Defined() {
			return pdp.PullRequest{}, fmt.Errorf("%s: %w: undefined pieceCID", op, ErrInvalidArgument)
		}
		if err := validateUploadPieceCID(op, i, pieceCID); err != nil {
			return pdp.PullRequest{}, err
		}
		sourceURL := req.From(pieceCID)
		if sourceURL == "" {
			return pdp.PullRequest{}, fmt.Errorf("%s: %w: empty source URL", op, ErrInvalidArgument)
		}
		pdpReq.Pieces = append(pdpReq.Pieces, pdp.PullPieceInput{
			PieceCID:  pieceCID,
			SourceURL: sourceURL,
		})
	}
	return pdpReq, nil
}

// pullResultFromPDP preserves partial results on pull failure.
func pullResultFromPDP(res *pdp.PullResult, pullErr error) (*PullResult, error) {
	if pullErr != nil && (res == nil || !errors.Is(pullErr, pdp.ErrPullFailed)) {
		return nil, pullErr
	}
	out := &PullResult{Status: PullStatus(res.Status)}
	for _, pieceStatus := range res.Pieces {
		pieceCID, err := cid.Parse(pieceStatus.PieceCID)
		if err != nil {
			return nil, fmt.Errorf("provider returned invalid piece CID %q: %w", pieceStatus.PieceCID, err)
		}
		out.Pieces = append(out.Pieces, PullPieceResult{
			PieceCID: pieceCID,
			Status:   PullStatus(pieceStatus.Status),
		})
	}
	return out, pullErr
}

func reportPullProgress(onProgress func(cid.Cid, PullStatus), res *PullResult) {
	if onProgress == nil {
		return
	}
	for _, piece := range res.Pieces {
		onProgress(piece.PieceCID, piece.Status)
	}
}

// requireCompletePieces fails unless the provider reports every requested piece
// as complete. A provider may report several entries for one piece; any
// complete entry counts.
func requireCompletePieces(requested []cid.Cid, res *PullResult) error {
	statuses := make(map[cid.Cid]PullStatus, len(res.Pieces))
	for _, piece := range res.Pieces {
		if statuses[piece.PieceCID] != PullStatusComplete {
			statuses[piece.PieceCID] = piece.Status
		}
	}
	for _, pieceCID := range requested {
		switch status, ok := statuses[pieceCID]; {
		case !ok:
			return fmt.Errorf("%w: provider reported no status for piece %s", pdp.ErrPullFailed, pieceCID)
		case status != PullStatusComplete:
			return fmt.Errorf("%w: piece %s is %s", pdp.ErrPullFailed, pieceCID, status)
		}
	}
	return nil
}

// CreateAndAdd creates a data set, adds pieces, and waits for confirmation.
// Set a deadline on ctx. See Submission recovery in the package documentation
// for batch confirmation and [CommitRecoveryError].
func (c *ProviderContext) CreateAndAdd(ctx context.Context, req CreateAndAddRequest) (*CommitResult, error) {
	submission, err := c.SubmitCreateAndAdd(ctx, req)
	if err != nil {
		return nil, err
	}
	return c.waitForSubmission(ctx, *submission, len(req.ExtraData) == 0)
}

// Commit adds pieces to the bound data set and waits for confirmation.
// Set a deadline on ctx. See Submission recovery in the package documentation
// for batch confirmation and [CommitRecoveryError].
func (c *DataSetContext) Commit(ctx context.Context, req CommitRequest) (*CommitResult, error) {
	submission, err := c.SubmitCommit(ctx, req)
	if err != nil {
		return nil, err
	}
	return c.waitForSubmission(ctx, *submission, len(req.ExtraData) == 0)
}

func (c *contextCore) validateWritableDataSet(ctx context.Context, op string, ref *DataSetRef) error {
	if ref == nil {
		return nil
	}
	if err := c.checkBoundWrite(*ref); err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	err := checkUploadDataSet(ctx, c.dataSetReader, c.expectedPayer(), *ref, c.binding.shared)
	if c.binding.shared {
		err = c.checkSharedRecord(ctx, *ref, err)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	return c.validateDataSet(ctx, op, ref)
}

func (c *contextCore) validateDataSet(ctx context.Context, op string, ref *DataSetRef) error {
	if c.dataSetValidator != nil {
		if err := c.dataSetValidator.ValidateDataSet(ctx, ref.dataSetID); err != nil {
			return fmt.Errorf("%s: validate data set %s: %w", op, ref.dataSetID.String(), err)
		}
	}
	return nil
}

// PieceURL returns the HTTPS retrieval URL for the given piece CID on this provider.
func (c *ProviderContext) PieceURL(pieceCID cid.Cid) string {
	return c.core.pieceURLFor(pieceCID)
}

// PieceURL returns the provider retrieval URL without a chain lookup.
// A manually bound context without a confirmed read policy returns an empty
// string. Use [Service.NewDataSetContext] to resolve the policy on open.
func (c *DataSetContext) PieceURL(pieceCID cid.Cid) string {
	if c.core.binding == nil {
		return ""
	}
	return c.core.pieceURLFor(pieceCID)
}

// ProviderID returns the provider's numeric ID.
func (c *ProviderContext) ProviderID() types.BigInt {
	if c == nil || c.core == nil {
		return types.BigInt{}
	}
	return copyBigInt(c.core.provider.ID)
}

// ProviderID returns the provider's numeric ID.
func (c *DataSetContext) ProviderID() types.BigInt {
	if c == nil || c.core == nil {
		return types.BigInt{}
	}
	return copyBigInt(c.core.provider.ID)
}

// ContextIdentity returns the immutable payer, chain, and record keeper.
func (c *ProviderContext) ContextIdentity() ContextIdentity {
	if c == nil || c.core == nil {
		return ContextIdentity{}
	}
	return c.core.identity()
}

// ContextIdentity returns the immutable payer, chain, and record keeper.
func (c *DataSetContext) ContextIdentity() ContextIdentity {
	if c == nil || c.core == nil {
		return ContextIdentity{}
	}
	return c.core.identity()
}

func (c *contextCore) identity() ContextIdentity {
	return ContextIdentity{Payer: c.payer, ChainID: c.chainID, RecordKeeper: c.recordKeeper}
}

// GetProviderInfo returns a copy of the provider configuration.
func (c *ProviderContext) GetProviderInfo() Provider {
	return c.core.providerInfo()
}

// GetProviderInfo returns a copy of the provider configuration.
func (c *DataSetContext) GetProviderInfo() Provider {
	return c.core.providerInfo()
}

func (c *contextCore) providerInfo() Provider {
	return Provider{
		ID:              copyBigInt(c.provider.ID),
		ServiceURL:      c.provider.ServiceURL,
		ServiceProvider: c.provider.ServiceProvider,
		Payee:           c.provider.Payee,
	}
}

// ServiceURL returns the base URL of the provider's PDP HTTP API.
func (c *ProviderContext) ServiceURL() string {
	return c.core.provider.ServiceURL
}

// ServiceURL returns the base URL of the provider's PDP HTTP API.
func (c *DataSetContext) ServiceURL() string {
	return c.core.provider.ServiceURL
}

// DataSetRef reports that a ProviderContext is not bound to a data set.
func (c *ProviderContext) DataSetRef() (DataSetRef, bool) {
	return DataSetRef{}, false
}

// DataSetRef returns the immutable target of this context.
func (c *DataSetContext) DataSetRef() (DataSetRef, bool) {
	return copyDataSetRef(c.ref), true
}

// DataSetMetadata returns an independent copy of the metadata associated with
// this context's data-set selection or creation target.
func (c *ProviderContext) DataSetMetadata() map[string]string {
	if c == nil || c.core == nil {
		return nil
	}
	return cloneStringMap(c.core.dataSetMetadata)
}

// DataSetMetadata returns an independent copy of the metadata associated with
// this context's data-set selection or creation target.
func (c *DataSetContext) DataSetMetadata() map[string]string {
	if c == nil || c.core == nil {
		return nil
	}
	return cloneStringMap(c.core.dataSetMetadata)
}

// DataSetID returns the immutable on-chain data-set ID.
func (c *DataSetContext) DataSetID() types.BigInt {
	return c.ref.DataSetID()
}

// ClientDataSetID returns the immutable client-chosen data-set ID.
func (c *DataSetContext) ClientDataSetID() types.BigInt {
	return c.ref.ClientDataSetID()
}

// CDNEnabled reports whether CDN services are enabled for this context.
func (c *ProviderContext) CDNEnabled() bool {
	return c.core.withCDN
}

// CDNEnabled reports whether CDN services are enabled for this context.
func (c *DataSetContext) CDNEnabled() bool {
	return c.core.withCDN
}

func (c *contextCore) pieceURLFor(pieceCID cid.Cid) string {
	base, err := url.Parse(c.provider.ServiceURL)
	if err != nil {
		return ""
	}
	route := "public"
	if c.readMode == ReadRestricted {
		route = "download"
	}
	return base.JoinPath(route, pieceCID.String()).String()
}

// signHashFunc returns a closure that signs a 32-byte hash using c.signer.
func (c *contextCore) signHashFunc() func([]byte) ([]byte, error) {
	return func(hash []byte) ([]byte, error) {
		return c.signer.SignHash(hash)
	}
}

func pieceMetadataEntries(metadata map[string]string) ([]ityped.MetadataEntry, error) {
	return metadataEntries(metadata, maxPieceMetadataKeys)
}

func metadataEntries(metadata map[string]string, maxKeys int) ([]ityped.MetadataEntry, error) {
	if len(metadata) > maxKeys {
		return nil, fmt.Errorf("storage: metadata exceeds maximum key count %d", maxKeys)
	}
	keys := make([]string, 0, len(metadata))
	for k, v := range metadata {
		if len(k) > maxMetadataKeyLength {
			return nil, fmt.Errorf("storage: metadata key %q exceeds max length %d", k, maxMetadataKeyLength)
		}
		if len(v) > maxMetadataValueLength {
			return nil, fmt.Errorf("storage: metadata value for %q exceeds max length %d", k, maxMetadataValueLength)
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]ityped.MetadataEntry, 0, len(keys))
	for _, k := range keys {
		out = append(out, ityped.MetadataEntry{Key: k, Value: metadata[k]})
	}
	return out, nil
}

func isLegacyDataSet(id types.BigInt, limit uint64) bool {
	return limit != 0 && id.Cmp(types.NewBigInt(limit)) < 0
}

func exceedsLegacyBatchLimit(ref *DataSetRef, limit uint64, count int) bool {
	return count > pdp.MaxLegacyAddPiecesBatchSize && ref != nil && isLegacyDataSet(ref.dataSetID, limit)
}

func validateLegacyAddPiecesBatch(op string, ref *DataSetRef, limit uint64, count int) error {
	if exceedsLegacyBatchLimit(ref, limit, count) {
		return fmt.Errorf("%s: %w: %w: got %d, max %d", op, ErrInvalidArgument, pdp.ErrTooManyPieces, count, pdp.MaxLegacyAddPiecesBatchSize)
	}
	return nil
}

func validateAddPiecesMessageSize(op string, pieceCIDs []cid.Cid, extraData []byte) error {
	pieces := make([]pdp.AddPieceInput, len(pieceCIDs))
	for i, pieceCID := range pieceCIDs {
		pieces[i] = pdp.AddPieceInput{PieceCID: pieceCID}
	}
	size, err := estimateAddPiecesMessageSize(pieces, extraData)
	if err != nil {
		return fmt.Errorf("%s: %w: %w", op, ErrInvalidArgument, err)
	}
	if size > pdp.MaxAddPiecesMessageSize {
		return fmt.Errorf("%s: %w: %w", op, ErrInvalidArgument, &pdp.AddPiecesMessageTooLargeError{
			Size: size,
			Max:  pdp.MaxAddPiecesMessageSize,
		})
	}
	return nil
}

func encodeCreateDataSetExtraData(payer common.Address, clientDataSetID *big.Int, metadata []ityped.MetadataEntry, signature []byte) ([]byte, error) {
	keys := make([]string, 0, len(metadata))
	values := make([]string, 0, len(metadata))
	for _, m := range metadata {
		keys = append(keys, m.Key)
		values = append(values, m.Value)
	}
	out, err := createDataSetArgs.Pack(payer, clientDataSetID, keys, values, signature)
	if err != nil {
		return nil, fmt.Errorf("storage: encode create dataset extraData: %w", err)
	}
	return out, nil
}

func encodeAddPiecesExtraData(nonce *big.Int, metadata [][]ityped.MetadataEntry, signature []byte) ([]byte, error) {
	keys := make([][]string, len(metadata))
	values := make([][]string, len(metadata))
	for i, pieceMetadata := range metadata {
		keys[i] = make([]string, len(pieceMetadata))
		values[i] = make([]string, len(pieceMetadata))
		for j, m := range pieceMetadata {
			keys[i][j] = m.Key
			values[i][j] = m.Value
		}
	}
	out, err := addPiecesArgs.Pack(nonce, keys, values, signature)
	if err != nil {
		return nil, fmt.Errorf("storage: encode add pieces extraData: %w", err)
	}
	return out, nil
}

func encodeCreateAndAddExtraData(createPayload, addPayload []byte) ([]byte, error) {
	out, err := createAndAddArgs.Pack(createPayload, addPayload)
	if err != nil {
		return nil, fmt.Errorf("storage: encode create+add extraData: %w", err)
	}
	return out, nil
}

func signatureBytes(sig *ityped.Signature) []byte {
	if sig == nil {
		return nil
	}
	out := make([]byte, secp256k1SignatureSize)
	copy(out[:32], sig.R[:])
	copy(out[32:64], sig.S[:])
	out[64] = sig.V
	return out
}

func randomUint256() (*big.Int, error) {
	var buf [32]byte
	if _, err := io.ReadFull(randReader, buf[:]); err != nil {
		return nil, fmt.Errorf("read random uint256: %w", err)
	}
	return new(big.Int).SetBytes(buf[:]), nil
}

func randomClientDataSetID() (types.BigInt, error) {
	v, err := randomUint256()
	if err != nil {
		return types.BigInt{}, fmt.Errorf("read random clientDataSetID: %w", err)
	}
	id, err := types.BigIntFromBig(v)
	if err != nil {
		return types.BigInt{}, fmt.Errorf("read random clientDataSetID: %w", err)
	}
	return id, nil
}

func clientDataSetIDOrRandom(requested *types.BigInt) (types.BigInt, error) {
	if requested != nil {
		return requested.Copy(), nil
	}
	return randomClientDataSetID()
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	maps.Copy(out, in)
	return out
}

func copyDataSetRef(ref DataSetRef) DataSetRef {
	return DataSetRef{
		providerID:      copyBigInt(ref.providerID),
		dataSetID:       copyBigInt(ref.dataSetID),
		clientDataSetID: copyBigInt(ref.clientDataSetID),
	}
}
