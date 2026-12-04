// Package contracts contains go:generate directives for regenerating
// smart contract bindings from ABI JSON files using abigen.
//
// To regenerate all bindings:
//
//	go generate ./internal/contracts/...
//
// Prerequisites:
//   - abigen at the go-ethereum version in go.mod:
//     go install github.com/ethereum/go-ethereum/cmd/abigen@$(go list -m -f '{{.Version}}' github.com/ethereum/go-ethereum)
//   - ABI JSON files in each sub-package
package contracts
