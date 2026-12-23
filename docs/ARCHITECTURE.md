# Architecture

synapse-go stores and retrieves data on Filecoin Onchain Cloud and pays
providers through Filecoin Pay. Use [`synapse.New`](../synapse.go) to
[assemble the services](../services.go) or use them independently.

## Packages

Each package below may import others on this list only from lower-numbered layers.

```text
6  synapse       network detection, contract addresses and shared resources
5  storage       target selection, uploads, retrieval and recovery
4  costs         offline fee calculations and estimates using chain state
3  payments      USDFC balances, deposits, withdrawals, approvals and rails
3  warmstorage   FWSS data sets, pricing, approved providers and termination
3  spregistry    provider discovery, registration and product management
3  sessionkey    delegated permissions for FWSS EIP-712 operations
3  pdp           Curio-compatible storage provider HTTP client
3  filbeam       CDN retrieval, egress quotas and usage statistics
2  types         shared domain values and errors
2  signer/bls    optional BLS signer for native Filecoin messages (requires cgo)
1  chain         networks, contract addresses, epochs and token units
1  signer        signing interfaces and the secp256k1 signer
1  piece         PieceCID v1/v2 calculation, parsing and validation
```

## Upload flow

1. `Upload` selects providers and data sets. It can replace a failed secondary
   provider. `UploadToContexts` keeps the caller's targets and their order.
2. The SDK streams the piece to the primary provider. Secondary providers
   pull it from the primary. These pulls can overlap the primary commit.
3. The SDK queues each copy for commit as it becomes ready. The
   [batcher](../storage/upload_batcher.go) can combine compatible uploads
   into one on-chain transaction.
4. [The upload pipeline](../storage/service_upload.go) returns confirmed
   copies and failed attempts. One confirmed copy suffices for a nil error.
   Check `UploadResult.Complete` for full replication.

To check funding first, pass the same contexts from `SelectUploadContexts`
to [`Prepare`](../storage/prepare.go) and `UploadToContexts`. `Prepare` uses
`costs` to estimate the shortfall. The caller decides whether to execute
the proposed funding step through `payments` before uploading.

## Design rules

- **Compatibility.** Follow deployed contracts and provider protocols. Use
  TypeScript SDK workflows and behavior as a reference. Design Go APIs independently.
- **Services.** Each service owns validation, authorization and errors.
  The root client or application assembling services coordinates shared state
  such as transaction nonces. [Delegating storage signing](threat-model.md#spending-and-delegation)
  leaves the root account as payer and transaction signer.
- **Reuse.** Call the owning package when layering permits. Extract shared
  internals only for a concrete reuse or dependency need. Use
  [adapters](../internal/adapters) to translate calls or combine services.
- **Interfaces.** Pass SDK clients such as `*pdp.Client` directly by default.
  Define a small public interface in the consuming package only when callers
  need their own implementation. Keep each package's `Backend` and
  `NonceManager` separate, even when their methods match.
- **Automation.** High-level methods automate only delegated choices. Respect
  targets, access restrictions and spending limits even during fallback.
  Low-level methods handle protocol details such as bounded read retries
  but stop at the requested step. `Store` never commits a piece.
- **Estimates.** Pricing and upload resolve targets the same way. The batcher
  can reuse a data set without changing the original context. Precomputed
  costs bypass target resolution in `Prepare`. Funding must honor the deposit,
  approval decision and lockup period fixed by `Prepare`. Estimates neither
  reserve targets nor cap future charges.
- **Partial success.** Preserve completed results and distinguish partial
  success from full success and failure. Document error semantics per method.
- **Recovery.** Distinguish unsent writes, unknown outcomes and confirmed
  failures. Preserve available hashes, submission records and correlation IDs.
  Retry an uncertain write automatically only if the protocol prevents
  duplicate effects. Document [what to save and when](../storage/doc.go#L276)
  and the limits of recovery.
