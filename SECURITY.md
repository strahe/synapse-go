# Security policy

## Reporting a vulnerability

[Report vulnerabilities privately on GitHub](https://github.com/strahe/synapse-go/security/advisories/new).
Include the SDK version, network, affected API, impact, and a minimal
reproduction. Omit private keys, credentials, and signed authorizations.

## Review scope

Review `synapse.Client` and standalone packages against the
[threat model](docs/threat-model.md). For an opt-in or existing grant,
distinguish authorized use from a bypass or expansion of that authority.

## Security invariants

### Signing and payments

- Keep private keys out of requests, logs, and errors. Redact URL credentials
  in diagnostics.
- `synapse.New` must reject unsupported chains, `WithChain` mismatches, and
  unexpected addresses for pinned contracts.
- Bind EIP-712 signatures to the intended chain, verifying contract, and action.
- Preserve the requested session key, expiry, and permissions. A `nil`
  permission slice selects defaults. An explicit empty slice selects none.
- Permit deposits must credit the signer and name Filecoin Pay as spender.
- Enforce `uint256` bounds on amounts and allowances even with `WithSkipPrecheck`.
- `Prepare` only previews funding. `Execute` must honor the original deposit,
  FWSS approval decision, and maximum lockup period.
- Coordinate transaction nonces across a client's services and permit nonces
  by chain, token, and owner.
- Never automatically retry non-idempotent writes with unknown outcomes.

### Storage and retrieval

- Match upload contexts to the payer, chain, and record keeper. Batch only
  identical targets.
- Preserve the signed order of PieceCIDs, associated metadata, and piece IDs
  scheduled for removal.
- Client data set IDs and add-pieces nonces share a namespace per payer.
  Never reassign consumed values, even after deletion.
- By default, block private and reserved IPs at dial time for root-managed
  PDP requests, FilBeam requests, and URL downloads, including redirects.
- Cap PDP control responses. For data set creation and piece additions,
  keep status requests and redirects on the provider's origin. Match the
  original transaction hash to the status URL.
- Built-in `storage` downloads must verify the requested PieceCID at actual
  EOF and enforce the exact PieceCIDv2 raw size.

## Reportable findings

Trace the actor's input through a reachable SDK API to a failed control
and concrete harm. Identify any required privileges or non-default settings.

## Severity

Prioritize key exposure, unauthorized spending or delegation, destructive
storage changes, and silent corruption. Weigh required access, affected
accounts, duration, and reversibility. State uncertainty separately.
