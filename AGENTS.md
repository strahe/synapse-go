# AGENTS.md

synapse-go is the Go SDK for Filecoin Onchain Cloud.

Read [the architecture guide](docs/ARCHITECTURE.md) before designing,
implementing or reviewing changes.

## Commands

- `make check`: build, vet, lint and unit tests. Run it before calling a change done.
- `make fmt`: formats Go files with the lint configuration.
- Integration tests and the other targets are in the `Makefile`. Integration tests send real transactions and need a funded wallet in `.env` (variables in `internal/integrationtest/keys.go`). Run them through the Makefile targets, not `go test -tags=integration ./...`: packages that send transactions share that wallet and must run one at a time.

## Tests

Use the standard `testing` package only; don't add assertion libraries.

## Docs

Write `README.md` and `docs/GETTING_STARTED.md` for users of the root
`synapse.Client`. Link to godoc for full API contracts.

## Commits

Follow [Conventional Commits](https://www.conventionalcommits.org/en/v1.0.0/).
