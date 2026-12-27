// Package storage provides provider selection, immutable storage targets, and
// single- or multi-copy upload orchestration.
//
// # Contexts
//
// [ProviderContext] identifies one provider but no data set. Its CreateAndAdd
// operations create a new data set, and its Pull operations fetch pieces for a
// later create-and-add. [DataSetContext] identifies one provider and one
// existing data set; its Commit and Pull operations always use that data set.
// Neither type changes target after construction.
//
// Both types expose provider-scoped operations such as Store and Download.
// Restricted downloads require an authorization for the selected provider.
// Data-set inspection, single or batch deletion, and termination methods
// are available only on DataSetContext,
// while standalone data-set creation and recovery are available only on
// ProviderContext.
//
// Use [Service.NewProviderContext] or [Service.NewDataSetContext] when the
// target ID is already known. Use [Service.SelectProviderContext] to choose one
// healthy provider without looking up data sets. Use
// [Service.SelectUploadContexts] when preparing a new upload; it may reuse
// writable data sets whose metadata matches. On known deployments, compact
// matches take precedence over legacy matches, including empty compact data
// sets. Within each layout, active pieces take precedence when activity is
// available, then the lowest ID.
// Explicitly bound targets and already shared data sets keep their identity.
//
// [DataSetRef] is the persistent target reference shared by creation results,
// DataSetContext, and [ProviderContext.ForDataSet]. Construct it with
// [NewDataSetRef]; its zero value is invalid.
//
// [DataSetDetails] exposes its base data-set fields directly. Reading a
// promoted field from a zero DataSetDetails does not panic; each field retains
// its ordinary zero value, including nil pointer and map fields. Check
// DataSetID and ProviderID when a complete identity is required.
//
// Persistent data-set references, context identities, and commit status and
// result values use strict lowerCamel JSON field names. Alternate
// capitalization, unknown or duplicate fields, and incomplete objects are
// rejected. Submission values are runtime results, not persistence schemas.
//
// # Data set access
//
// [ReadMode] selects the read policy for new data sets. The zero value
// inherits the "read" metadata, defaulting to public. An explicit public
// mode adds no metadata key. Conflicting modes and restricted data sets
// with CDN enabled are invalid.
//
// Existing data sets take their policy from the record and metadata at
// the same chain state. [Service.NewDataSetContext] resolves them on open.
// [ProviderContext.ForDataSet] is offline. Before a transfer, a manually bound
// context requires a [DataSetSnapshotReader] supplied via [WithFWSSDataSetReader].
// Missing or inconsistent records fail before transferring data.
//
// Restricted writes require HTTPS and Curio 1.29.5 or later. All copies
// must use the same mode. For multiple restricted copies, supply
// PullAuthorization on [UploadOptions] or [UploadToContextsOptions]. Each
// secondary pulls one piece. Attempts before acceptance and replacement
// providers request fresh authorization. Polls within the same accepted
// pull reuse its header. A callback refusal stops replacement for that copy.
//
// A direct [PullRequest] checks Curio's version only for a restricted
// destination. Public sources need no header, even for such a destination.
// Restricted sources require a restricted destination. Supply
// [PullRequest.PullAuthorization] to return one header covering every piece.
// Only the application can grant access to a wider scope. Downloads return
// the stored bytes for the caller to verify and decrypt.
//
// # Upload targets
//
// High-level uploads and [Service.Prepare] with contexts require a
// [FWSSDataSetReader] on each target. Unbound and offline-bound contexts
// also require [DataSetSnapshotReader]. The root client supplies both.
// Standalone callers use [WithFWSSDataSetReader] on the context.
//
// A service and the contexts it creates reuse a writable data set for the
// same provider, service URL, payee, CDN setting and data-set metadata.
// PieceMetadata may vary. Reuse applies with or without batching and leaves
// the original [ProviderContext] unbound. [ProviderContext.CreateAndAdd]
// creates an independent data set.
//
// A manually constructed context uses its own state for direct Upload calls.
// Passing it to [Service.UploadToContexts] uses the receiving service's state.
// Services and contexts using the same [UploadBatcher] share its state.
//
// While one upload creates the data set, other uploads can wait and
// [Service.Prepare] returns [ErrUploadTargetPending]. After an uncertain
// creation or an interrupted pull that may have delivered a create
// authorization, the SDK checks the original client data-set ID on chain.
// Reusing that ID guards against a second creation. Finding the data set
// does not confirm which pieces were added. See Submission recovery.
//
// # Upload batching
//
// The root synapse Client enables commit batching for high-level Upload calls
// by default. Compatible uploads share a three-second idle wait.
// A slow transfer, including a copy waiting for a busy provider to accept
// its pull, can delay submission indefinitely. At most four batches are
// signed and submitted at once.
// Confirmation waits do not consume that limit. Configure the root coordinator
// with [synapse.WithUploadBatching], or disable it with
// [synapse.WithoutUploadBatching].
//
// [WithUploadIdleWait] changes the three-second delay. [WithUploadMaxWait]
// ends batch formation at most that long after its first piece is ready. The
// batch then queues for submission; signing, provider requests, and confirmation
// are outside this limit. [WithoutUploadIdleWait] with a zero
// [WithUploadMaxWait] queues every piece immediately. With both timers disabled,
// a batch is submitted only by [Service.Flush], the 80-piece legacy limit, a
// candidate exceeding the message size limit, or a repeated piece CID.
//
// Compatible uploads share a window only when their immutable target matches.
// Existing data sets match by provider, complete DataSetRef, and exact service
// URL. New data sets also require the same payee, CDN setting, and data-set
// metadata, readers and validators. Different layout cutoffs or preflight
// evidence require separate windows.
// Unbound targets reserve creation space in every window so a terminated shared
// data set can be replaced without exceeding the message-size limit.
//
// Direct add/pull requests to legacy data sets accept at most 80 pieces.
// Pull requests also have a [pdp.MaxPullPieces] limit on distinct pieces
// for all data sets. Every add or pull request must fit
// [pdp.MaxAddPiecesMessageSize], including signatures and metadata. Low-level
// methods return errors rather than splitting requests. The root client sets
// the deployment cutoff automatically. Standalone contexts derive it from
// [WithChainID]; [WithLegacyPieceStorageIDLimit] overrides it, including zero
// to skip legacy checks. Standalone resolvers use
// [ServiceResolverOptions.LegacyPieceStorageIDLimit] and forward it through
// [ContextFactoryOptions.LegacyPieceStorageIDLimit] to the caller's factory.
//
// Store, Pull, target resolution, and coordinator admission use the caller
// context. Successful admission transfers ownership of the piece to the
// coordinator. Later caller cancellation stops that caller's wait and
// suppresses later callbacks, but the coordinator continues signing,
// submission, and confirmation. An Upload context error therefore does not
// prove that the accepted piece will not commit; reconcile external state
// before retrying. A terminal result already published when cancellation races
// takes precedence over the context error.
//
// Each successful provider submission has a five-minute confirmation deadline.
// [WithUploadCommitTimeout] changes this limit; [WithoutUploadCommitTimeout]
// disables it. Batch formation, queueing, signing, submission, Store, and Pull
// are outside this deadline. [UploadCommitTimeoutError] retains the submission
// handle for continued confirmation with [DataSetContext.WaitForCommit] or
// [ProviderContext.WaitForCreateAndAdd]. A timeout does not cancel the transaction.
//
// [Service.Flush] waits for uploads that began before the call to reach the
// coordinator, submits their corresponding windows, and waits for final
// confirmations. A later compatible upload may join one of those windows, so
// later uploads are neither guaranteed to be included nor excluded. A waiter
// that receives a terminal result consumes that piece's failure, so a later
// Flush does not report it again. Flush still reports failures that no waiter
// observed. Canceling the Flush context stops only that wait and does not
// discard those unobserved failures. A completed Flush publishes terminal
// results before returning. The root [synapse.Client.Close] closes its
// coordinator without flushing, so call Service.Flush first when a graceful
// drain is required. Close cannot retract a provider submission that already
// succeeded.
//
// Standalone users can construct [UploadBatcher] with [NewUploadBatcher] and
// inject it through [Options.UploadBatcher] or [WithUploadBatcher]. The caller
// owns an injected coordinator and must flush or close it. Without a
// coordinator, standalone services and contexts commit each copy separately.
//
// During a multi-copy Service upload, the primary and every secondary
// participate in batching. Replicas from one Upload call are not guaranteed to
// share a transaction. Low-level Store, Pull, and commit lifecycle methods keep
// their direct behavior; only high-level Upload methods use the coordinator.
//
// The Go API intentionally uses an explicitly owned coordinator, functional
// options, context-aware Flush, and immutable context injection rather than
// copying the upstream TypeScript SDK's configuration and lifecycle shape.
//
// # Signing and payer identity
//
// Storage authorization uses the [signer.StorageSigner] capability: an EVM
// address plus 32-byte hash signing. Context constructors accept a nil or
// typed-nil signer so read-only contexts remain usable; operations that require
// a signature then return [ErrInvalidArgument]. [WithPayer] configures the
// paying account independently from the signer.
//
// Standalone [Service] configuration has two additional payer inputs.
// [Options.PayerAddress] applies to manager-level helpers and defaults to the
// configured signer address only when left zero. Set it explicitly when a
// delegated signer acts for another payer. [ServiceResolverOptions.Payer]
// independently determines the payer assigned to contexts created by that
// resolver. The root synapse Client keeps both values on the root account when
// [synapse.WithStorageSigner] configures a delegated signer.
//
// # Downloads and deletion
//
// Service.Download accepts exactly one of DownloadOptions.Context, URL, or
// DataSetID. Downloading by data set ID reads its ownership and CDN metadata.
// CDN-enabled data sets can be read even when their provider is inactive;
// provider fallback and writable contexts still require an active PDP product.
// Data-set and context downloads require PieceCIDv2. All download paths enforce
// its raw size and verify integrity at the response's actual EOF. Always check
// the final Read or io.ReadAll error; closing early skips verification.
//
// The root Client configures the data-set download path automatically.
// Standalone services set Options.DataSetDownloader to their ServiceResolver
// and provide ServiceResolverOptions.CDNRetriever for the resolver's Payer.
//
// DataSetContext.PieceStatus, DeletePiece, and DeletePieces require PieceCIDv2;
// other CIDs return [ErrInvalidArgument]. DeletePieces deduplicates complete
// PieceCIDv2 values, including their raw sizes.
// DataSetContext.DeletePieces and DeletePiecesByID have no fixed count limit.
// They submit one deletion request without splitting or retrying; contract,
// gas, and transaction limits still apply. Deletion schedules removal rather
// than immediately erasing the pieces.
//
// # Provider selection
//
// Automatic upload selection requires an endorsed primary by default. The
// primary is selected from providers that are endorsed, FWSS-approved,
// registry-active, and healthy. Secondary copies use the complete approved,
// active, healthy pool after excluding the primary. Set
// [UploadOptions.AllowUnendorsedPrimary] or
// [SelectUploadContextsOptions.AllowUnendorsedPrimary] to true to use the
// complete approved pool for the primary and skip the endorsement query.
// [Service.SelectProviderContext], explicit provider or data-set contexts, and
// replacement selection do not query endorsements.
//
// For automatic selection, standalone [ServiceResolver] users configure
// [ServiceResolverOptions.Endorsements] or set AllowUnendorsedPrimary.
// Otherwise selection returns [ErrEndorsementsNotConfigured]. A nil list
// without an error is an empty endorsement set. Query errors propagate.
//
// To choose all providers in order, pass [SelectUploadContextsOptions.ProviderIDs]
// to [Service.SelectUploadContexts]. The resolver checks registration, active
// PDP service and restricted access support without approval, endorsement or
// ping checks. Each provider reuses a matching writable data set when one is
// visible on chain. Selection fails as a group if a target cannot be verified.
//
// # Upload flow
//
// [Service.Upload] automatically selects targets and performs store, pull, and
// commit. Copies must be explicitly positive. If fewer targets are available,
// the upload continues with those targets and reports the requested and actual
// copy counts through [UploadResult]. Configure this path with [UploadOptions].
// Primary commits overlap secondary pulls; each ready secondary enters commit
// independently. [Options.PullConcurrency] limits secondary copy workflows per
// upload. Root clients configure it with [synapse.WithUploadPullConcurrency].
// [Options.CommitConcurrency] limits direct commits through confirmation;
// batched submissions use the coordinator's own limit and waiting policy.
//
// Secondary callbacks and OnPiecesAdded may overlap across providers. Callbacks
// must synchronize shared application state and return promptly. No global
// callback order is guaranteed. OnPiecesConfirmed remains sequential, in target
// order, after all upload workers finish, and is suppressed after cancellation.
// After primary storage succeeds, cancellation preserves confirmed copies.
// With at least one confirmed copy, it returns an UploadResult and nil error;
// check UploadResult.Complete. With none confirmed, it returns a CommitError.
// See [UploadOptions] for callback panic handling.
//
// For an exact preflight and upload, use the same context instances throughout:
//
//  1. Call [Service.SelectUploadContexts]. Automatic selection may return a
//     partial result with [InsufficientUploadContextsError].
//  2. Pass the selected contexts to [Service.Prepare].
//  3. Execute the returned [PrepareTransaction], if any.
//  4. Pass the same contexts, in the desired primary-to-secondary order, to
//     [Service.UploadToContexts].
//
// Cost estimates use [costs.MultiContextCosts].
// [Service.CalculateMultiContextCosts] returns the estimate directly;
// [Service.Prepare] includes it in [PrepareResult.Costs]. To use a precomputed
// estimate, set [PrepareOptions.Costs] without any other preparation options.
// Otherwise, supply each piece's raw payload size in [PrepareOptions.PieceSizes].
// Every size must be between chain.MinUploadSize and chain.MaxUploadSize. The
// same plan applies to each context; piece count is derived from the list.
// Existing contexts, and [ContextCostRef] values that carry only a data set
// ID, are priced using the data set, leaf count and payment rail at a
// common block. The root client supplies [Options.PaymentToken] and
// [Options.RecordKeeper]. It supplies [Options.DataSetCostReader] when the
// resolved PDPVerifier address is nonzero. New targets, refs with explicit
// state and precomputed costs do not require this reader.
// Appends require known default USDFC terms.
//
// UploadToContexts does not select replacements. The first context stores the
// reader; later contexts pull from it, waiting while a provider's pull queue is
// full. Configure this path with [UploadToContextsOptions]. Service.Upload
// retains automatic replacement for failed secondary copies and replaces a
// provider whose pull queue is full without waiting. Direct
// [ProviderContext.Upload] and [DataSetContext.Upload] calls store one copy and
// accept [ContextUploadOptions].
// [StorageContext] is the sealed, ordered mixed-target view used by selection,
// preparation, and UploadToContexts; commit lifecycle methods remain on the
// concrete context whose target determines their meaning.
//
// Contexts carry an immutable [ContextIdentity] containing payer, chain, and
// record-keeper identities. Service validates this identity before cost
// calculation or upload work, preventing contexts from another account or
// chain from being used accidentally.
//
// # Submission recovery
//
// When creation must remain recoverable even if the provider receives the
// request but its HTTP response is lost, choose and persist a client data-set
// ID before submitting. Persist the provider ID and context identity beside
// it, then rebuild the same ProviderContext before looking up the result:
//
//	clientDataSetID := types.NewBigInt(123)
//	providerID := providerContext.ProviderID()
//	identity := providerContext.ContextIdentity()
//	// Persist clientDataSetID, providerID, and identity before this call.
//	_, err := providerContext.CreateDataSet(ctx, &CreateDataSetOptions{
//		ClientDataSetID: &clientDataSetID,
//	})
//	// After an ambiguous error, rebuild the same provider context and poll:
//	ref, found, err := freshProviderContext.FindDataSetByClientDataSetID(ctx, clientDataSetID)
//
// A create-and-add request uses [CreateAndAddRequest.ClientDataSetID] in the same
// way. Persist the operation kind and piece CIDs as application state too,
// because finding the data set does not prove that its pieces were added.
// A false found result means the matching data set is not visible in the
// current chain state; it is not evidence that the provider rejected the
// request. Applications own polling and deadline policy.
//
// A nil ClientDataSetID generates a random ID. For create-and-add,
// [CommitRecoveryError.ClientDataSetID] can return the generated ID even
// when the provider handle is lost. For standalone CreateDataSet, supply and
// persist the ID before submitting if you need to recover without a handle.
// Client data-set IDs and add-pieces nonces share a payer-scoped on-chain
// namespace. Never reuse a consumed value, including after data-set deletion.
// The ID is a correlation key, not an HTTP idempotency key; create POSTs are
// sent once and are not automatically retried.
//
// [ProviderContext.CreateDataSet] leaves its receiver unbound. When
// confirmation must survive a restart, persist StatusURL and ClientDataSetID
// from the [CreateDataSetSubmission] received through
// [CreateDataSetOptions.OnSubmitted]. A fresh ProviderContext for the same
// provider can pass those values to [ProviderContext.WaitForDataSetCreated].
// Pass the returned DataSetRef to [ProviderContext.ForDataSet] to obtain a
// DataSetContext. Waiting does not require an FWSS reader.
//
// [ProviderContext.CreateAndAdd] and [DataSetContext.Commit] are convenience
// methods that submit once and wait for confirmation. Their OnSubmitted
// callback receives an independent runtime [CommitSubmission] after the
// provider handle is validated and before confirmation starts. For
// create-and-add, persist StatusURL and the original ClientDataSetID. For
// add-pieces, persist StatusURL with the target DataSetRef.
// For explicit recovery control, prefer SubmitCreateAndAdd followed by
// WaitForCreateAndAdd on ProviderContext, or SubmitCommit followed by
// WaitForCommit on DataSetContext.
//
// FWSS records the data set and next piece ID for each add-pieces nonce.
// With an [FWSSDataSetReader] and a payer, Upload, CreateAndAdd and Commit
// check that record for SDK-signed batches of two or more pieces. A successful
// provider response must agree with the record on the data set and every ID
// in submission order. A conflict fails the entire batch with
// [ErrDataSetCorrelationConflict]. Malformed batch responses fail with
// [pdp.ErrInvalidStatus]. A single piece can confirm on provider success alone.
// Caller-supplied ExtraData uses only provider status because the caller may
// have signed another submission with the same nonce.
//
// A matching record can also confirm an SDK-signed submission when the
// provider rejects it or cannot report its status. If the provider reports
// pending, a single check returns pending. A wait keeps polling for the
// confirmed transaction hash. On cancellation or timeout, a still-valid
// match can yield success if no provider confirmation awaits verification.
// A chain-only result has no ConfirmedTransactionID. Set a deadline on waits.
//
// To resume chain verification for an SDK-signed submission, persist
// [CommitSubmission.Nonce] and the full length of its PieceCIDs. Pass both
// with [WithCommitNonce] to WaitForCreateAndAdd, WaitForCommit,
// GetCreateAndAddStatus, or GetCommitStatus.
// [warmstorage.Service.FindAddedPiecesByNonce] reads the same record directly.
//
// GetCreateAndAddStatus and GetCommitStatus perform one logical status check
// and return [CommitStatePending], [CommitStateConfirmed], or
// [CommitStateRejected]. A rejected status carries no error, even if the
// record could not be read. WaitForCreateAndAdd and WaitForCommit report
// that terminal state as [CommitRejectedError]. When a provider reports
// success for a batch that needs chain verification, the check returns
// [CommitStatePending] without piece IDs if the record is not yet visible,
// or the query error if the read fails.
//
// A failed upload carries its validated submission handle in
// [UploadResult.FailedAttempts] or [CommitError.FailedAttempts] when the SDK
// registered it before the attempt ended. To resume create-and-add, call
// [Service.NewProviderContext] with the original ProviderID. For add-pieces,
// call [Service.NewDataSetContext] with the original DataSet. Pass
// [WithCommitNonce] to the wait method to retain batch verification.
//
// If the submission response was lost, check the returned error or
// [FailedAttempt.Err] for a [CommitRecoveryError]. For SDK-signed requests,
// call [warmstorage.Service.FindAddedPiecesByNonce] with the original payer,
// nonce and the length of the entire PieceCIDs slice, including other uploads
// in the same batch. For caller-supplied ExtraData, use this mapping only if
// you can verify that the nonce was signed exclusively for this request.
// Verify the target data set before pairing IDs with CIDs by index. For
// creation, check the payer, provider and ClientDataSetID.
// Cancellation or Close before the batch starts submitting can leave no
// snapshot. Neither a missing snapshot nor an absent record makes a retry safe.
//
// For service termination, persist the [TerminateServiceSubmission] returned by
// SubmitTerminateService or carried by [TerminateServiceError], along with the
// required confirmation policy. To resume after a restart, rebuild a Service
// or DataSetContext on the same chain with the same record keeper.
//
// Pulls have no status URL. [ProviderContext.SubmitPull] and
// [DataSetContext.SubmitPull] return the current status, including a valid
// failed status, without waiting. A full queue returns an error matching
// [pdp.ErrPullQueueFull]. Retry after the wrapped [pdp.HTTPError]'s RetryAfter.
// Pull waits for that delay itself and requires every piece to complete.
// For terminal responses missing pieces, see [pdp.Client.PullPieces].
//
// To resume, send the original piece CIDs and ExtraData to the same
// provider. Set [PullRequest.From] to return the original source URLs and
// supply [PullRequest.PullAuthorization] again for restricted sources.
// Curio returns the status of an existing pull and keeps the grant it
// accepted. If that grant expires and the pull fails, starting a new pull
// requires new ExtraData.
//
// Providers retain pull records for a limited time. Commit promptly after all
// pieces complete using the same ExtraData. For a ProviderContext, pass it to
// SubmitCreateAndAdd to create one data set per authorization.
//
// # Service termination
//
// [Service.SubmitTerminateService] and [DataSetContext.SubmitTerminateService]
// submit once without waiting. Their WaitForTerminateService methods only read
// status; TerminateService combines submission and waiting. By default the
// provider relays an immediate termination requiring full payment-account
// settlement. There is no automatic fallback to direct submission. Set
// [TerminateServiceOptions.SkipProvider] to submit through FWSS without provider
// cooperation; service and payments continue until EndEpoch. Neither path waits
// until EndEpoch or deletes the remaining data-set state.
//
// Before each new termination, [DataSetContext] reads the current FWSS record
// and checks the payer, provider ID, data set ID and client data set ID.
// Standalone contexts need [WithFWSSDataSetReader] and an expected payer.
// Set [WithPayer] when constructing a context for offline binding or
// provider-relayed termination, even if the resolver has a payer.
// If verification fails, the call returns a Prepare error before signing or
// submitting. [DataSetContext.WaitForTerminateService] resumes an existing
// submission without this check.
//
// [TerminateServiceError] reports where the call failed:
//
//   - Prepare: this invocation sent no termination authorization or transaction.
//     Fix the cause and submit again.
//   - [types.ErrTxFailed] reports failed direct execution after the requested
//     confirmations. Inspect the data-set state before another attempt.
//   - A missing relay status matches [pdp.WaitForTerminateServiceNotFoundError]
//     if no hash is known, or [pdp.WaitForTerminateServiceRejectedError] if a
//     hash was observed. If the provider reported a request already in progress
//     (Queued), the not-found error also matches [pdp.TerminateServicePendingError].
//     Check [warmstorage.Service.GetDataSet] for a zero PDPEndEpoch before
//     submitting again or setting SkipProvider.
//   - Other submit or wait errors, including timeouts and cancellation, can
//     leave the outcome unknown. Resume with [Service.WaitForTerminateService]
//     using a fresh context and the retained Submission.
//
// Accepted means the provider or node acknowledged the request. If the last
// relay status contains either transaction hash, both hash fields in Submission
// come from that status. Otherwise they keep their initial values.
//
// OnSubmitted receives the same submission after provider acceptance or direct
// broadcast, before waiting; it does not indicate confirmation. When a configured
// FWSS reader reports a nonzero PDPEndEpoch after a provider error, waiting
// succeeds even if the relay itself failed. A missing data set does not prove
// termination.
//
// After an uncertain direct broadcast, do not send another direct transaction:
// resume the submission or track the transaction retained by
// [types.BroadcastError]. A zero PDPEndEpoch does not show that the earlier
// transaction was dropped. A callback cannot close a crash between sending and
// saving the submission.
//
// # Downloads
//
// Context downloads use the PDP and optional CDN clients attached to that
// context. They enforce the exact raw payload size encoded in PieceCIDv2 and
// return [ErrMaxBytesExceeded] if a response is larger. URL-based
// [Service.Download] uses the Service HTTP client. Its default client rejects
// private and reserved network destinations; configure
// [Options.AllowPrivateNetworks] only for trusted private infrastructure.
// URL downloads enforce the raw size in PieceCIDv2; [Options.DownloadMaxBytes]
// can impose a smaller limit. PieceCIDv1 URL downloads use only that configured
// limit.
//
// # Custom storage components
//
// [StorageContext] is sealed and implemented only by [ProviderContext] and
// [DataSetContext]. Custom resolvers may return those built-in contexts but
// cannot provide their own implementation. Callers may implement
// [UploadResolver], [ContextResolver], and [ContextSelector] to choose and
// return these contexts. [DownloadContext] and [CDNRetriever] accept custom
// piece retrieval implementations.
//
// A custom ContextSelector must return contexts matching the Service identity
// and requested exclusions. Complete selections contain exactly the requested
// number of unique providers. Partial selections contain at least one target
// and return [InsufficientUploadContextsError] with counts matching the result.
//
// [costs.MultiContextCosts]: https://pkg.go.dev/github.com/strahe/synapse-go/costs#MultiContextCosts
// [signer.StorageSigner]: https://pkg.go.dev/github.com/strahe/synapse-go/signer#StorageSigner
// [synapse.WithStorageSigner]: https://pkg.go.dev/github.com/strahe/synapse-go#WithStorageSigner
// [synapse.WithUploadBatching]: https://pkg.go.dev/github.com/strahe/synapse-go#WithUploadBatching
// [synapse.WithoutUploadBatching]: https://pkg.go.dev/github.com/strahe/synapse-go#WithoutUploadBatching
// [synapse.WithUploadPullConcurrency]: https://pkg.go.dev/github.com/strahe/synapse-go#WithUploadPullConcurrency
package storage
