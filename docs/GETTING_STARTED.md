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
providers pull it, and commits each copy on-chain. Payloads must be between 1
byte and `chain.MaxUploadSize` (63.5 GiB raw, 64 GiB padded).
Providers may impose stricter size limits. Use a streaming reader and allow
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

### Restricted Access

New data sets default to public access. For restricted uploads, set
`ReadMode: storage.ReadRestricted` and disable CDN. The SDK checks for
Curio 1.29.5 or later on each restricted upload target. When opening an
existing data set, it reads the access policy from the chain. Opening a
restricted data set ignores the client's CDN default. Explicitly enabling
CDN for it returns an error.

Prepare the encrypted CAR before uploading it. With go-keysmith, use the
group key's `DataSetMetadata()` and set `metadata["foc/enc"] = "1"` for
the encrypted CAR. Pass the resulting map as `DataSetMetadata`.

For multiple copies, set `PullAuthorization` on the upload options. For
restricted downloads by URL, data set ID, or context, set
`AuthorizationRequired` when creating the options and pass an
[AuthorizeFunc](https://pkg.go.dev/github.com/strahe/synapse-go/storage#AuthorizeFunc)
to `DownloadWithAuthorization`.

```go
opts := &storage.DownloadOptions{
    URL: result.Copies[0].RetrievalURL,
    AuthorizationRequired: true,
}
reader, err := client.Storage().DownloadWithAuthorization(ctx, result.PieceCID, opts, authorize)
```

Check the operation, destination, every source URL and PieceCID before
returning the full authorization header. Read to EOF to verify the stored
bytes before decrypting them. The [go-keysmith example](../interop/transfer_test.go)
uses a grant for a single PieceCID.

For a manual [Pull](https://pkg.go.dev/github.com/strahe/synapse-go/storage#PullRequest),
provide a grant only when the source requires one. A public HTTPS source
can supply encrypted bytes to a restricted destination. An authorized
source requires a restricted destination.

### Commit Batching

The root client batches commits from concurrent uploads to the same target.
Once all transfers tracked by a window finish, the batch waits 3 seconds
without a new piece before submission. Transfers for the same target can
share this wait even when their pieces need separate batches. Set the delay with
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
if err != nil {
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
    tx, err := prep.Transaction.Execute(ctx, payments.WithWait(10*time.Minute))
    if err != nil {
        if tx != nil {
            log.Printf("funding transaction: %s", tx.Hash)
        } else if send, ok := errors.AsType[*payments.BroadcastError](err); ok {
            log.Printf("funding transaction: %s", send.Transaction.Hash())
        }
        return err
    }
}

result, err := client.Storage().UploadToContexts(ctx, file, selection.Contexts, nil)
if err != nil {
    return err
}
if !result.Complete {
    for _, attempt := range result.FailedAttempts {
        fmt.Println("provider:", attempt.ProviderID, "failed at:", attempt.Stage)
    }
}
```

To choose provider 58 as the primary and 12 as the secondary, replace the
selection step above with the following call.

```go
selection, err := client.Storage().SelectUploadContexts(ctx,
    storage.SelectUploadContextsOptions{
        ProviderIDs:     []types.BigInt{types.NewBigInt(58), types.NewBigInt(12)},
        DataSetMetadata: map[string]string{"app": "my-app"},
    },
)
if err != nil {
    return err
}
```

The SDK infers the copy count and keeps the first occurrence of each ID.
Selection skips approval, endorsement and ping checks. It fails if any
requested provider is ineligible. After a restart, use the same account,
provider IDs and metadata to select matching writable data sets once they
are visible on chain.

If you accept fewer targets after automatic selection returns
`storage.ErrInsufficientUploadContexts`, `UploadToContexts` counts only those
targets toward `Complete`. It never replaces a failed provider. Keep confirmed
copies and [check failed attempts](#recovering-submissions) before retrying.

If sending fails or the receipt wait times out, save the transaction hash
when available. Use
[`WaitForTransaction`](https://pkg.go.dev/github.com/strahe/synapse-go/payments#Service.WaitForTransaction)
with a fresh context to check the outcome before funding again.

List each piece's raw size in `PieceSizes`. See
[funding estimates](https://pkg.go.dev/github.com/strahe/synapse-go/costs#hdr-Funding_estimates)
for how `DepositNeeded` is calculated. For read-only estimates, use
`CalculateMultiContextCosts` or `GetStorageInfo`.

## Payments And Rails

Check the signing account's USDFC balance and list its payment rails.
[`AccountSummary`](https://pkg.go.dev/github.com/strahe/synapse-go/payments#AccountSummary)
includes fixed lockup for terminated rails until final settlement.

```go
pay := client.Payments()
token := client.ResolvedAddresses().USDFC
summary, err := pay.AccountSummary(ctx, pay.Account())
if err != nil {
    return err
}
fmt.Println("available:", summary.AvailableFunds, "locked:", summary.TotalLockup)
fmt.Println("lockup per epoch:", summary.LockupRatePerEpoch)
for rail, err := range pay.IterateAllRailsAsPayer(ctx, pay.Account(), token) {
    if err != nil {
        return err
    }
    fmt.Println("rail:", rail.RailID, "terminated:", rail.IsTerminated)
}
```

Choose a withdrawal `amount` (`*big.Int` in USDFC base units) up to
`AvailableFunds`. Withdrawing can reduce your runway on active rails.
By default, `Withdraw` rechecks the available balance before signing.

```go
withdrawal, err := pay.Withdraw(ctx, token, amount)
if err != nil {
    return err
}
fmt.Println("withdrawal transaction:", withdrawal.Hash)
```

Choose a `railID` (`types.BigInt`) from the list to preview settlement.
Use the same positive cutoff epoch for the preview and the transaction.

```go
untilEpoch := summary.CurrentEpoch
preview, err := pay.GetSettlementAmounts(ctx, railID, untilEpoch)
if err != nil {
    return err
}
fmt.Println("total:", preview.TotalSettledAmount, "net to payee:", preview.TotalNetPayeeAmount)
```

Review the amounts before calling `Settle`. The final amounts can change
if the rail's state changes.

```go
settlement, err := pay.Settle(ctx, railID, untilEpoch)
if err != nil {
    return err
}
fmt.Println("settlement transaction:", settlement.Hash)
```

Both writes return after broadcast. See [Funding Preflight](#funding-preflight)
for tracking a transaction by hash.

[`SettleTerminatedRail`](https://pkg.go.dev/github.com/strahe/synapse-go/payments#Service.SettleTerminatedRail)
bypasses validation and pays in full, so the preview above does not apply.
Only the payer can use it, strictly after the rail's end epoch.

[`RevokeService`](https://pkg.go.dev/github.com/strahe/synapse-go/payments#Service.RevokeService)
clears the operator's approval and allowances. It does not settle existing
rails or [terminate storage](#terminating-a-service).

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
pick a healthy approved one.

After creation, `providerCtx.ForDataSet(ref)` binds the IDs offline.
To use the data set as a copy source, open it with `NewDataSetContext`
and set `NewDataSetContextOptions.ProviderID` to the expected provider ID.
Check the returned reference with `DataSetRef.Equal` before calling
[PieceURL](https://pkg.go.dev/github.com/strahe/synapse-go/storage#DataSetContext.PieceURL).
If the data set is not yet visible, retry opening it. A completed upload
also provides a `RetrievalURL` for each successful copy.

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

For partial uploads, check `result.FailedAttempts` even when `err == nil`.
For a `*storage.CommitError`, check its `FailedAttempts`.
If the outcome is unknown, resume waiting with `FailedAttempt.Submission`
when available. For a lost response, look for `*storage.CommitRecoveryError`
in `FailedAttempt.Err` or the direct submission error. See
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
- If the outcome is unknown, pass the retained `Submission` to
  `WaitForTerminateService` with a fresh context before considering a retry.

See [service termination](https://pkg.go.dev/github.com/strahe/synapse-go/storage#hdr-Service_termination)
for timeouts and missing relay status.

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
