# Threat model for synapse-go

[`synapse.Client`](https://pkg.go.dev/github.com/strahe/synapse-go#Client)
manages storage and payments on Filecoin Mainnet and Calibration. Assets at
risk include signing keys, FIL, USDFC, stored data, and the host network.

## Trust boundaries

- The application controls wallet access and which user inputs reach the SDK.
  `WithSource` guides data set reuse. `NewDataSetContext` checks payer
  ownership regardless of source.
- The client trusts its RPC endpoint for chain state and receipts, Filecoin Pay
  for spending limits, and the Filecoin Warm Storage Service (FWSS) for
  storage authorization.
- Even approved or endorsed providers control their endpoints and responses.

## Spending and delegation

`PrepareOptions.Costs` bypasses recalculation. Executing a plan based on
untrusted estimates risks excessive deposits or unwanted approvals.
[`Fund`](../payments/fund.go) can grant FWSS maximum rate and lockup
allowances even with an explicit zero deposit.

`WithStorageSigner` affects only storage authorizations. The root account
remains the payer and transaction signer. A remote signer cannot infer the
operation from the digest alone. A compromised session key with
[default permissions](../sessionkey/permissions.go) can authorize billable
storage, schedule removals, and terminate service while its grant is active.

## Upload and replication

Providers can read unencrypted uploads. A precomputed PieceCIDv2 leaves
payload verification to the primary provider. Secondary providers pull
from the primary and receive authorization to commit. FWSS stores data set
metadata on chain and publishes piece metadata in `PieceAdded` events.

`Upload` can succeed with one confirmed copy. `UploadResult.Complete` can
overstate replication if [commit confirmation](../storage/context_commit.go)
relies on a false provider response without an independent chain read.
Batched pieces can still incur charges after cancellation.

## Network access and retrieval

Untrusted URLs and redirects can target internal services.
`WithAllowPrivateNetworks(true)` disables the root client's
[IP filter](../internal/safehttp/). Callers supplying a custom client
through `WithHTTPClient` are responsible for IP filtering.

`storage` can stream corrupt bytes before reporting a mismatch. Callers
need a trusted PieceCID and must check the final read error. Standalone
`pdp` and `filbeam` clients use their own transports and return raw streams.
