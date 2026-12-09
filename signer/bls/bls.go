//go:build cgo

// Package bls provides a BLS12-381 signer for native Filecoin messages. It
// requires cgo.
package bls

import (
	"fmt"

	"github.com/filecoin-project/go-address"
	"github.com/filecoin-project/go-state-types/crypto"
	"github.com/strahe/synapse-go/signer"
	blst "github.com/supranational/blst/bindings/go"
)

const dst = "BLS_SIG_BLS12381G2_XMD:SHA-256_SSWU_RO_NUL_"

// Signer implements [signer.Signer] backed by a BLS12-381 private key.
// BLS keys can only sign Filecoin messages; EVM operations are not supported.
type Signer struct {
	sk      *blst.SecretKey
	filAddr address.Address
}

var _ signer.Signer = (*Signer)(nil)

// NewSigner creates a Filecoin-only signer from raw BLS secret key bytes
// in big-endian order (the native blst serialization format, as produced by
// blst.SecretKey.Serialize). For Lotus-exported keys (little-endian), use
// [FromLotusExport] which handles the byte-order conversion automatically.
func NewSigner(raw []byte) (*Signer, error) {
	sk := new(blst.SecretKey).Deserialize(raw)
	if sk == nil {
		return nil, fmt.Errorf("bls: invalid secret key")
	}

	pk := new(blst.P1Affine).From(sk).Compress()
	filAddr, err := address.NewBLSAddress(pk)
	if err != nil {
		return nil, fmt.Errorf("bls: deriving address: %w", err)
	}

	return &Signer{
		sk:      sk,
		filAddr: filAddr,
	}, nil
}

// FilecoinAddress returns the Filecoin BLS protocol address.
func (s *Signer) FilecoinAddress() address.Address { return s.filAddr }

// Sign produces a BLS signature over the raw message bytes.
// Unlike secp256k1, BLS signing does not pre-hash the message.
func (s *Signer) Sign(msg []byte) (*crypto.Signature, error) {
	sig := new(blst.P2Affine).Sign(s.sk, msg, []byte(dst))
	return &crypto.Signature{
		Type: crypto.SigTypeBLS,
		Data: sig.Compress(),
	}, nil
}
