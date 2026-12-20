# Getting Started

This guide covers common tasks with the root `synapse.Client`. Full behavior
contracts, standalone service wiring, and edge cases are in the
[API reference](https://pkg.go.dev/github.com/strahe/synapse-go).

## Install

```bash
go get github.com/strahe/synapse-go
```

Requires Go 1.26.9+.

## Client

Create a client with a private key, RPC endpoint, and source name.

```go
client, err := synapse.New(ctx,
    synapse.WithPrivateKeyHex("0x..."),
    synapse.WithRPCURL("https://api.calibration.node.glif.io/rpc/v1"),
    synapse.WithSource("my-app"),
)
if err != nil {
    return err
}
defer client.Close()
```

Load the key from your config or secret manager; never hardcode production
keys. Mainnet and Calibration are detected from the RPC endpoint. Pass
`WithChain` to require a matching network. `WithSource` namespaces the data
sets your application creates.

Other common options:

- `WithCDN`: default CDN setting for new uploads.
- `WithUploadBatching` / `WithoutUploadBatching`: see
  [Commit Batching](#commit-batching).
- `WithStorageSigner`: sign storage requests with a delegated
  `signer.StorageSigner`, such as a KMS or remote signer.
- `WithAllowPrivateNetworks(true)`: allow provider, FilBeam, and URL requests
  to private or reserved addresses. They are rejected by default with an error
  matching `synapse.ErrPrivateNetwork`; enable this only for trusted
  infrastructure.

With `WithStorageSigner`, authorize the signer's address with
`client.SessionKey().Login(...)` before the first storage write. The root
private key still pays and signs payment, approval, and direct termination
transactions. The signer receives only a 32-byte digest, so use a dedicated key
and do not expose its signing endpoint as a general signing service.

## Upload And Download

`Storage().Upload` selects providers, stores the primary copy, has secondary
providers pull it, and commits each copy on-chain. Payloads must be between 127
bytes and `chain.MaxUploadSize` (63.5 GiB raw, 64 GiB padded).
Providers may impose a smaller size limit. Use a streaming reader and allow
enough time in the context for large transfers.

```go
withCDN := true

result, err := client.Storage().Upload(ctx, file, &storage.UploadOptions{
    Copies:  2,
    WithCDN: &withCDN,
    DataSetMetadata: map[string]string{
        "app": "my-app",
    },
    PieceMetadata: map[string]string{
        "name": "payload.bin",
    },
})
if err != nil {
    return err
}

if !result.Complete {
    log.Printf("partial upload: %d/%d copies", result.SuccessCount(), result.RequestedCopies)
}

fmt.Println("piece:", result.PieceCID)
for _, copy := range result.Copies {
    fmt.Println("provider:", copy.ProviderID, "dataset:", copy.DataSetID, "piece id:", copy.PieceID)
    fmt.Println("retrieve:", copy.RetrievalURL)
}
```

`Upload` succeeds when at least one copy is confirmed; check `Complete` to see
whether every requested copy succeeded.

Upload uses an existing data set when its `DataSetMetadata` matches exactly;
otherwise it creates one, which costs a creation fee and a lifecycle reserve.
Keep metadata values stable so uploads share data sets. `PieceMetadata` is
emitted in the FWSS `PieceAdded` event and is not stored in contract state.
See [`UploadOptions`](https://pkg.go.dev/github.com/strahe/synapse-go/storage#UploadOptions)
for exclusions and progress callbacks.

Callbacks for different providers may run concurrently; synchronize shared state.

By default the primary copy goes to an endorsed provider. If none is available,
`Upload` returns an error matching `storage.ErrNoEndorsedProvider`. Set
`AllowUnendorsedPrimary: true` to choose the primary from all approved
providers.

Download with a retrieval URL from the upload result:

```go
reader, err := client.Storage().Download(ctx, result.PieceCID, &storage.DownloadOptions{
    URL: result.Copies[0].RetrievalURL,
})
if err != nil {
    return err
}
defer reader.Close()

data, err := io.ReadAll(reader)
if err != nil {
    return err
}
fmt.Println("downloaded bytes:", len(data))
```

The reader verifies the PieceCID when it reaches EOF, so always check the final
`Read` or `io.ReadAll` error. For large pieces, stream the reader to a file.

To download from one of your data sets, set `DataSetID` instead of `URL`. If
the data set has CDN enabled, the SDK tries CDN first, which works even when
its provider is no longer active. Otherwise it downloads from the provider if
the provider is still active:

```go
dataSetID := result.Copies[0].DataSetID
reader, err := client.Storage().Download(ctx, result.PieceCID, &storage.DownloadOptions{
    DataSetID: &dataSetID,
})
```

### Commit Batching

The root client batches commits from concurrent uploads to the same target.
A batch is ready for submission when no other upload to that target is in
progress and 3 seconds pass without a new piece. Change this with
`WithUploadBatching`:

```go
client, err := synapse.New(ctx,
    synapse.WithPrivateKeyHex("0x..."),
    synapse.WithRPCURL("https://api.calibration.node.glif.io/rpc/v1"),
    synapse.WithUploadBatching(
        storage.WithUploadIdleWait(time.Second),
        storage.WithUploadMaxWait(15*time.Second),
    ),
)
```

Batch formation has no maximum wait by default; `WithUploadMaxWait` limits it.
Pass `storage.WithoutUploadIdleWait()` and
`storage.WithUploadMaxWait(0)` to queue each piece immediately, or use
`synapse.WithoutUploadBatching()` to commit each upload on its own.

After each successful provider submission, confirmation has a five-minute limit.
Pass `storage.WithUploadCommitTimeout(...)` or
`storage.WithoutUploadCommitTimeout()` through `WithUploadBatching` to change or
disable it. An `*storage.UploadCommitTimeoutError` matches
`context.DeadlineExceeded` and retains `Submission`; the SDK does not resubmit.
Use that handle to continue with `DataSetContext.WaitForCommit` or
`ProviderContext.WaitForCreateAndAdd`; see [Recovering Submissions](#recovering-submissions).

Once a piece joins a batch, canceling its `Upload` context stops only that
call's wait; the piece may still be committed. Check provider or chain state
before retrying a canceled or timed-out upload.

`Close` aborts pending batches. Call `client.Storage().Flush(ctx)` first to
submit and confirm them.

## Funding Preflight

`Prepare` checks whether the account has enough USDFC deposit and FWSS
approval, and returns a transaction that adds what is missing. To make the
estimate match the upload, select targets first and pass the same contexts to
`Prepare` and `UploadToContexts`:

```go
selection, err := client.Storage().SelectUploadContexts(ctx,
    storage.SelectUploadContextsOptions{
        Copies:          2,
        DataSetMetadata: map[string]string{"app": "my-app"},
    },
)
if err != nil && !errors.Is(err, storage.ErrInsufficientUploadContexts) {
    return err
}

prep, err := client.Storage().Prepare(ctx, &storage.PrepareOptions{
    PieceSizes: []uint64{uint64(payloadSize)},
    Contexts:   selection.Contexts,
})
if err != nil {
    return err
}
if prep.Transaction != nil {
    if _, err := prep.Transaction.Execute(ctx, payments.WithWait(10*time.Minute)); err != nil {
        return err
    }
}

result, err := client.Storage().UploadToContexts(ctx, file, selection.Contexts, nil)
```

When fewer providers are available than requested, selection returns the
available contexts together with `storage.ErrInsufficientUploadContexts`; you
can continue with them or stop. `UploadToContexts` never replaces a failed
provider.

List each piece's raw size in `PieceSizes`. See
[funding estimates](https://pkg.go.dev/github.com/strahe/synapse-go/costs#hdr-Funding_estimates)
for how `DepositNeeded` is calculated. For read-only estimates, use
`CalculateMultiContextCosts` or `GetStorageInfo`.

`Payments().Fund` combines deposit and approval into one smart call. Its
errors before it signs prove that no transaction was broadcast; a
`*payments.BroadcastError` wraps a send failure after signing and retains the
signed transaction. `Fund` sends at most one transaction, whichever branch it
takes, and `FundSync` adds a receipt wait. `Payments().Fund` returns an error
matching `payments.ErrNothingToFund` when approval already covers WarmStorage
and the requested amount is zero.

## Payments And Rails

`Payments()` reads and moves the USDFC balance backing your storage. Start with
`AccountSummary`, which reports `Funds`, `AvailableFunds`, `Debt`, and lockup
for the configured token in one snapshot:

```go
summary, err := client.Payments().AccountSummary(ctx, client.Payments().Account())
if err != nil {
    return err
}
fmt.Println("available:", summary.AvailableFunds, "locked:", summary.TotalLockup,
    "runway epochs:", summary.RunwayInEpochs)
```

Only `AvailableFunds` can be withdrawn. Deposits and active rails lock the
rest: `TotalFixedLockup` is fixed lockup from payer rails, and
`TotalRateBasedLockup` is the per-epoch lockup that grows while uploads run.
Withdraw with `Payments().Withdraw`, which pre-checks `AvailableFunds` and
fails with `payments.ErrInsufficientBalance` before signing when the amount is
too high. A withdrawal while rails are still active can succeed up to the
available amount, but the account then has less runway.

```go
usdfc := client.ResolvedAddresses().USDFC

_, err = client.Payments().Withdraw(ctx, usdfc, summary.AvailableFunds,
    payments.WithWait(time.Minute))
if err != nil {
    return err
}
```

Rails are created by uploads and end with the data set. List the rails charging
your account with `GetRailsAsPayer`, which returns the `RailID` used by the
settlement calls:

```go
page, err := client.Payments().GetRailsAsPayer(ctx, client.Payments().Account(), usdfc,
    types.ListOptions{Limit: 100})
if err != nil {
    return err
}
railID := page.Rails[0].RailID
```

`Storage().TerminateService` terminates the FWSS-managed rails for a data set;
a relayed termination requires the account to be fully settled first and
returns `storage.TerminateServiceDebtError` with the shortfall when it is not.
After termination the rail end epoch is set and no new charges accrue, but the
locked amount stays in `TotalFixedLockup` until it is settled. Settle the
outstanding amount with `Payments().Settle` for an active or terminated rail,
or `Payments().SettleTerminatedRail`, which pays through the rail end epoch
without validation and is payer-only. Preview a settlement with
`Payments().GetSettlementAmounts` before broadcasting it.

```go
res, err := client.Payments().GetSettlementAmounts(ctx, railID, nil)
if err != nil {
    return err
}
fmt.Println("settles now:", res.TotalSettledAmount, "net to payee:", res.TotalNetPayeeAmount)

if _, err := client.Payments().SettleTerminatedRail(ctx, railID,
    payments.WithWait(time.Minute)); err != nil {
    return err
}
```

A settlement that reverts returns `payments.ErrTxFailed`; the rail stays
outstanding and locked funds are not freed, so read `AccountSummary` again
before retrying. Revoke the storage operator approval with
`Payments().RevokeService`, which sets `approved=false` and zero allowances.
Revoking stops new lockup but does not settle or terminate existing rails;
existing rails keep charging until they end. A revoked or expired approval
makes the next upload fail during its funding preflight.

## Contexts And Data Sets

Use a context when you need a specific target:

- `ProviderContext`: one provider, no data set. `CreateDataSet` and
  `CreateAndAdd` create a new data set.
- `DataSetContext`: one existing data set. `Upload` and `Commit` add pieces to
  it.

```go
dataSetCtx, err := client.Storage().NewDataSetContext(ctx, dataSetID, storage.NewDataSetContextOptions{})
if err != nil {
    return err
}

result, err := dataSetCtx.Upload(ctx, file, &storage.ContextUploadOptions{
    PieceMetadata: map[string]string{"name": "payload.bin"},
})
```

`NewDataSetContext` opens only data sets owned by your account. Use
`NewProviderContext` to open a provider by ID, or `SelectProviderContext` to
pick a healthy approved one. Contexts never change target; use
`providerCtx.ForDataSet(ref)` to get a `DataSetContext` for a created data set.

Low-level `CreateAndAdd`, `Commit`, and `Pull` requests are sent as one
request and are not split. A request must fit 65,248 bytes of encoded
calldata, including metadata and signatures; otherwise it fails with
`pdp.ErrAddPiecesMessageTooLarge`. Data sets created before compact piece
storage also accept at most 80 pieces per request. On all data sets, a
`Pull` request can include at most 108 distinct pieces. Both count limits
return `pdp.ErrTooManyPieces`. High-level `Upload` sizes batches for you.

### Recovering Submissions

To resume confirmation after a restart, submit and wait in separate steps and
persist the submission's identifiers in between:

```go
submitted, err := providerCtx.SubmitCreateAndAdd(ctx, storage.CreateAndAddRequest{
    Pieces: pieces,
})
if err != nil {
    return err
}
// Persist submitted.ProviderID, submitted.StatusURL, *submitted.ClientDataSetID,
// *submitted.Nonce, and len(submitted.PieceCIDs) before waiting.
result, err := providerCtx.WaitForCreateAndAdd(ctx, submitted.StatusURL, *submitted.ClientDataSetID,
    storage.WithCommitNonce(*submitted.Nonce, len(submitted.PieceCIDs)))
```

After a restart, open the provider with `NewProviderContext` and call
`WaitForCreateAndAdd` with the saved values. For an existing data set, use
`DataSetContext.SubmitCommit` and `WaitForCommit` and save the data set ID,
status URL, nonce and piece count. Give `ctx` a deadline. Multi-piece
submissions with `WithCommitNonce` wait for a matching on-chain record.

For a failed upload, check `FailedAttempt.Submission` for the provider handle.
If the first response was lost, look for `*storage.CommitRecoveryError` in
`FailedAttempt.Err` or the direct submission error. See
[submission recovery](https://pkg.go.dev/github.com/strahe/synapse-go/storage#hdr-Submission_recovery)
for how to check the original batch before retrying.

## Discovery And Lifecycle

- `FindDataSets`: list data sets owned by your account or another payer.
- `GetStorageInfo`: providers, pricing, limits, and allowances.
- `DataSetContext.DeletePiecesByID`: schedule removal by on-chain piece ID.
  `DeletePieces` looks pieces up by CID; prefer IDs, because repeated uploads
  can share a CID.
- `TerminateService`: end storage service for a data set.

A deletion request is sent as one transaction and is not split or retried.
Removal is scheduled; pieces are removed later in the proof lifecycle. Treat
deletion and termination as destructive operations in your application.

### Terminating A Service

Termination is relayed by the provider by default and requires your payment
account to be fully settled. To submit from your own wallet without the
provider, set `SkipProvider`:

```go
termination, err := client.Storage().TerminateService(ctx, dataSetID, &storage.TerminateServiceOptions{
    SkipProvider:      true,
    DirectWaitTimeout: 3 * time.Minute,
})
if err != nil {
    return err
}
fmt.Println("service ends at epoch:", termination.EndEpoch)
```

Relayed termination is immediate; direct termination keeps service and payments
active until `EndEpoch`. Neither deletes data.
[storage.TerminateServiceError](https://pkg.go.dev/github.com/strahe/synapse-go/storage#TerminateServiceError)
reports:

- `TerminateServiceStagePrepare`: nothing submitted. Fix the cause before retrying.
- `types.ErrTxFailed`: direct execution failed; inspect data-set state before retrying.
- `pdp.WaitForTerminateServiceNotFoundError` or
  `pdp.WaitForTerminateServiceRejectedError` on a relayed termination: the
  provider no longer holds the request. If `client.WarmStorage().GetDataSet`
  still reports a zero `PDPEndEpoch`, call `TerminateService` again or set
  `SkipProvider`.
- Other errors may have unknown outcomes. Resume `Submission` with
  `WaitForTerminateService` instead of submitting again.

See
[service termination](https://pkg.go.dev/github.com/strahe/synapse-go/storage#hdr-Service_termination)
for details.

## Services

`synapse.Client` exposes these service entry points:

| Service | Use it for |
|---------|------------|
| `Storage()` | Upload, download, prepare, contexts, data sets |
| `Payments()` | USDFC balances, account summary, deposits, withdrawals, approvals, rails, settlement |
| `Costs()` | Upload cost, lockup, and deposit estimates |
| `WarmStorage()` | FWSS data set metadata, pricing, approved-provider discovery, termination |
| `SPRegistry()` | Provider discovery and PDP capability lookup |
| `FilBeam()` | CDN quota and data set usage |
| `SessionKey()` | Delegated session key authorization |

To calculate a PieceCID locally, use `piece.Calculate(file)`.

## Runnable Examples

The programs under [examples](../examples/) cover upload, download, provider
discovery, data set listing, and local PieceCID inspection. CLI example
variables are listed in [examples/README.md](../examples/README.md).
