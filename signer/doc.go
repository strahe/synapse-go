// Package signer provides signing abstractions for Filecoin and Ethereum
// transactions.
//
// This is a leaf package. It defines separate capabilities for native
// Filecoin messages, Ethereum transactions, and Storage EIP-712
// authorizations:
//
//   - [Signer] signs native Filecoin messages.
//   - [EVMSigner] signs Ethereum transactions.
//   - [HashSigner] signs pre-computed 32-byte digests.
//   - [StorageSigner] combines an EVM address with HashSigner without requiring
//     native message or transaction signing.
//
// The package provides one concrete implementation, [Secp256k1Signer]: a
// dual-protocol signer using a single secp256k1 key for both Filecoin
// (blake2b) and Ethereum (keccak256) signing. Package signer/bls provides a
// Filecoin-only BLS signer and requires cgo.
//
// Consumers should accept the interface types; this package returns concrete
// types per Go convention.
//
// # External transaction signers
//
// Standalone contract services accept custom [EVMSigner] implementations.
// [EVMSigner.Transactor] must return non-nil options with a non-nil signing
// function and From equal to EVMAddress. Invalid options abort the write before
// nonce acquisition or broadcast. Services copy the options, including mutable
// fields; implementations may return a shared read-only template. Services set
// Context, Nonce, and Value for each operation. Implementations must synchronize
// their own mutable state and signing functions for concurrent calls.
// Services construct the transaction with NoSend enabled, then broadcast it
// themselves. NoSend in signer-provided options does not disable submission.
//
// # Raw hash signing
//
// HashSigner and StorageSigner are extension points for KMS/HSM-backed keys,
// remote signers, and decorators. A HashSigner receives only a digest, so it
// cannot reconstruct or validate the original EIP-712 domain and message.
// Implementations should use a dedicated authorization key and restrict access
// to trusted callers. Do not expose HashSigner as a general-purpose signing
// oracle.
package signer
