//go:build cgo

package bls

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"testing"

	"github.com/filecoin-project/go-address"
	"github.com/filecoin-project/go-state-types/crypto"
	"github.com/strahe/synapse-go/signer"
	blst "github.com/supranational/blst/bindings/go"
)

func makeTestLotusExport(t *testing.T, keyType string, raw []byte) string {
	t.Helper()

	ki := lotusKeyInfo{Type: keyType, PrivateKey: raw}
	j, err := json.Marshal(ki)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	return hex.EncodeToString(j)
}

func TestSigner_Sign(t *testing.T) {
	var ikm [32]byte
	copy(ikm[:], []byte("test-bls-key-seed-for-unit-test!"))

	sk := blst.KeyGen(ikm[:])
	if sk == nil {
		t.Fatal("failed to generate BLS key")
	}
	raw := sk.Serialize()

	s, err := NewSigner(raw)
	if err != nil {
		t.Fatal(err)
	}

	if s.FilecoinAddress().Protocol() != address.BLS {
		t.Errorf("expected BLS address, got protocol %d", s.FilecoinAddress().Protocol())
	}

	msg := []byte("test message")
	sig, err := s.Sign(msg)
	if err != nil {
		t.Fatal(err)
	}
	if sig.Type != crypto.SigTypeBLS {
		t.Errorf("signature type = %d, want %d", sig.Type, crypto.SigTypeBLS)
	}
	if len(sig.Data) != 96 { // compressed G2 point
		t.Errorf("signature length = %d, want 96", len(sig.Data))
	}
}

func TestSigner_SignatureVerify(t *testing.T) {
	var ikm [32]byte
	copy(ikm[:], []byte("test-bls-key-seed-for-unit-test!"))
	sk := blst.KeyGen(ikm[:])
	raw := sk.Serialize()

	s, err := NewSigner(raw)
	if err != nil {
		t.Fatal(err)
	}

	msg := []byte("verify this BLS message")
	sig, err := s.Sign(msg)
	if err != nil {
		t.Fatal(err)
	}

	// Verify the signature using blst
	pk := new(blst.P1Affine).From(sk)
	sigPoint := new(blst.P2Affine).Uncompress(sig.Data)
	if sigPoint == nil {
		t.Fatal("failed to uncompress BLS signature")
	}
	if !sigPoint.Verify(true, pk, false, msg, []byte(dst)) {
		t.Error("BLS signature verification failed")
	}

	// Verify with wrong message should fail
	if sigPoint.Verify(true, pk, false, []byte("wrong message"), []byte(dst)) {
		t.Error("BLS signature should not verify with wrong message")
	}
}

func TestSigner_NotEVM(t *testing.T) {
	var ikm [32]byte
	copy(ikm[:], []byte("test-bls-key-seed-for-unit-test!"))
	sk := blst.KeyGen(ikm[:])
	raw := sk.Serialize()

	s, err := NewSigner(raw)
	if err != nil {
		t.Fatal(err)
	}

	_, ok := signer.AsEVM(s)
	if ok {
		t.Error("BLS signer should not satisfy EVMSigner")
	}
}

func TestNewSigner_InvalidKey(t *testing.T) {
	if _, err := NewSigner([]byte("too-short")); err == nil {
		t.Error("expected error for invalid BLS key")
	}
}

func TestFromLotusExport(t *testing.T) {
	var ikm [32]byte
	copy(ikm[:], []byte("test-bls-key-seed-for-unit-test!"))
	sk := blst.KeyGen(ikm[:])
	raw := sk.Serialize() // big-endian (blst native)

	// Simulate Lotus export: little-endian byte order
	lotusBytes := make([]byte, len(raw))
	for i, b := range raw {
		lotusBytes[len(lotusBytes)-1-i] = b
	}

	exported := makeTestLotusExport(t, "bls", lotusBytes)
	s, err := FromLotusExport(exported)
	if err != nil {
		t.Fatal(err)
	}

	if s.FilecoinAddress().Protocol() != address.BLS {
		t.Error("expected BLS signer")
	}

	// The derived address should match what we'd get from the original key
	directSigner, err := NewSigner(raw)
	if err != nil {
		t.Fatal(err)
	}
	if s.FilecoinAddress() != directSigner.FilecoinAddress() {
		t.Errorf("Lotus import address = %s, direct address = %s; should match",
			s.FilecoinAddress(), directSigner.FilecoinAddress())
	}
}

func TestFromLotusExport_RejectsOtherKeyTypes(t *testing.T) {
	// The bytes are a valid BLS scalar, so only the key type can reject them.
	key := bytes.Repeat([]byte{1}, 32)
	if _, err := NewSigner(key); err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	if _, err := FromLotusExport(makeTestLotusExport(t, "secp256k1", key)); err == nil {
		t.Error("expected error for secp256k1 key type")
	}
}
