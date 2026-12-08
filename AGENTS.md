# AGENTS.md

synapse-go is the Go SDK for Filecoin Onchain Cloud (FOC): it stores data with PDP storage providers, pays for storage through Filecoin Pay, and calls the FWSS, SP Registry and SessionKey contracts.

Most callers start from the root client. `synapse.New` connects to the chain, resolves the contract addresses and builds every service (`client.Storage()`, `client.Payments()`, ...) with one shared signer, nonce manager and HTTP client. `storage` runs multi-copy uploads: store the data with one provider, have the others pull it, then commit it on chain.

## Commands

- `make check`: build, vet, lint and unit tests. Run it before calling a change done.
- `make fmt`: formats Go files with the lint configuration.
- Integration tests and the other targets are in the `Makefile`. Integration tests send real transactions and need a funded wallet in `.env` (variables in `internal/integrationtest/keys.go`). Run them through the Makefile targets, not `go test -tags=integration ./...`: packages that send transactions share that wallet and must run one at a time.

## Package layering

A package imports only from lower-numbered layers, never from its own layer or a higher one:

1. `chain`, `signer`, `piece`
2. `types`, `signer/bls`
3. `payments`, `warmstorage`, `spregistry`, `sessionkey`, `filbeam`, `pdp`
4. `costs`
5. `storage`
6. root `synapse`

Small interfaces such as `Backend` and `NonceManager` are defined in each package that uses them, on purpose. Don't merge them into a shared package or move them to `types`.

## Tests

Use the standard `testing` package only; don't add assertion libraries.

## Docs

`README.md` and `docs/` are for users of the root `synapse.Client`. Full behavior contracts live in godoc; user docs link to them.

## Commits

Follow [Conventional Commits](https://www.conventionalcommits.org/en/v1.0.0/).
