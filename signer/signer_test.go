package signer

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	ethcrypto "github.com/ethereum/go-ethereum/crypto"
	"github.com/filecoin-project/go-address"
	"github.com/filecoin-project/go-state-types/crypto"
	blake2b "github.com/minio/blake2b-simd"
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

//nolint:staticcheck // tests intentionally mutate secp256k1 D to verify defensive copies.
func testSecp256k1Scalar(key *ecdsa.PrivateKey) *big.Int {
	return key.D
}

func testSecp256k1Key(t *testing.T, scalar *big.Int) *ecdsa.PrivateKey {
	t.Helper()
	var raw [32]byte
	scalar.FillBytes(raw[:])
	key, err := ethcrypto.ToECDSA(raw[:])
	if err != nil {
		t.Fatal(err)
	}
	return key
}

type unsupportedSecp256k1Curve struct {
	elliptic.Curve
}

func TestSecp256k1Signer_DualProtocol(t *testing.T) {
	key, err := ethcrypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}

	s, err := NewSecp256k1Signer(key)
	if err != nil {
		t.Fatal(err)
	}

	// Filecoin address should be secp256k1 protocol
	if s.FilecoinAddress().Protocol() != address.SECP256K1 {
		t.Errorf("expected secp256k1 address, got protocol %d", s.FilecoinAddress().Protocol())
	}

	// EVM address should match go-ethereum derivation
	expectedEth := ethcrypto.PubkeyToAddress(key.PublicKey)
	if s.EVMAddress() != expectedEth {
		t.Errorf("EVMAddress() = %s, want %s", s.EVMAddress(), expectedEth)
	}

	// Sign a Filecoin message
	msg := []byte("test message")
	sig, err := s.Sign(msg)
	if err != nil {
		t.Fatal(err)
	}
	if sig.Type != crypto.SigTypeSecp256k1 {
		t.Errorf("signature type = %d, want %d", sig.Type, crypto.SigTypeSecp256k1)
	}
	if len(sig.Data) != 65 {
		t.Errorf("signature length = %d, want 65", len(sig.Data))
	}

	// Create an EVM transactor
	opts, err := s.Transactor(big.NewInt(314159))
	if err != nil {
		t.Fatal(err)
	}
	if opts.From != expectedEth {
		t.Errorf("Transactor.From = %s, want %s", opts.From, expectedEth)
	}
}

func TestSecp256k1Signer_SignatureRecovery(t *testing.T) {
	key, err := ethcrypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewSecp256k1Signer(key)
	if err != nil {
		t.Fatal(err)
	}

	msg := []byte("verify me")
	sig, err := s.Sign(msg)
	if err != nil {
		t.Fatal(err)
	}

	// Recover the public key from the Filecoin signature.
	// Filecoin uses blake2b-256 hash, signature is R|S|V (65 bytes).
	hash := blake2b.Sum256(msg)
	expectedSig, err := ethcrypto.Sign(hash[:], key)
	if err != nil {
		t.Fatalf("crypto.Sign: %v", err)
	}
	if hex.EncodeToString(sig.Data) != hex.EncodeToString(expectedSig) {
		t.Fatalf("signature mismatch: got %x want %x", sig.Data, expectedSig)
	}

	recovered, err := ethcrypto.SigToPub(hash[:], sig.Data)
	if err != nil {
		t.Fatalf("SigToPub: %v", err)
	}

	// Recovered public key should derive the same Filecoin address
	recoveredAddr, err := address.NewSecp256k1Address(ethcrypto.FromECDSAPub(recovered))
	if err != nil {
		t.Fatal(err)
	}
	if recoveredAddr != s.FilecoinAddress() {
		t.Errorf("recovered address = %s, want %s", recoveredAddr, s.FilecoinAddress())
	}
}

func TestSecp256k1Signer_FromBytes(t *testing.T) {
	key, err := ethcrypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	raw := ethcrypto.FromECDSA(key)

	s, err := NewSecp256k1SignerFromBytes(raw)
	if err != nil {
		t.Fatal(err)
	}

	expectedEth := ethcrypto.PubkeyToAddress(key.PublicKey)
	if s.EVMAddress() != expectedEth {
		t.Errorf("EVMAddress() = %s, want %s", s.EVMAddress(), expectedEth)
	}
}

func TestSecp256k1Signer_PadsShortKeys(t *testing.T) {
	var raw [32]byte
	raw[31] = 1
	s1, err := NewSecp256k1SignerFromBytes(raw[:])
	if err != nil {
		t.Fatal(err)
	}
	s2, err := NewSecp256k1SignerFromBytes([]byte{1})
	if err != nil {
		t.Fatal(err)
	}
	if s1.EVMAddress() != s2.EVMAddress() {
		t.Errorf("EVM addresses differ: %s vs %s", s1.EVMAddress(), s2.EVMAddress())
	}
	if s1.FilecoinAddress() != s2.FilecoinAddress() {
		t.Errorf("Filecoin addresses differ: %s vs %s", s1.FilecoinAddress(), s2.FilecoinAddress())
	}
}

func TestSecp256k1Signer_ScalarBoundaries(t *testing.T) {
	for _, scalar := range []*big.Int{
		big.NewInt(1),
		new(big.Int).Sub(ethcrypto.S256().Params().N, big.NewInt(1)),
	} {
		t.Run(scalar.Text(16), func(t *testing.T) {
			key := testSecp256k1Key(t, scalar)
			got, err := NewSecp256k1Signer(key)
			if err != nil {
				t.Fatal(err)
			}
			expected := ethcrypto.PubkeyToAddress(key.PublicKey)
			if got.EVMAddress() != expected {
				t.Fatalf("EVMAddress=%s, want %s", got.EVMAddress(), expected)
			}
			hash := ethcrypto.Keccak256([]byte("scalar boundary"))
			signature, err := got.SignHash(hash)
			if err != nil {
				t.Fatal(err)
			}
			recovered, err := ethcrypto.SigToPub(hash, signature)
			if err != nil {
				t.Fatal(err)
			}
			if address := ethcrypto.PubkeyToAddress(*recovered); address != expected {
				t.Fatalf("signature recovered address=%s, want %s", address, expected)
			}
		})
	}
}

func TestSecp256k1Signer_InvalidInputs(t *testing.T) {
	curve := ethcrypto.S256()
	var nilCurve *unsupportedSecp256k1Curve
	other := testSecp256k1Key(t, big.NewInt(2))
	tests := []struct {
		name   string
		mutate func(*ecdsa.PrivateKey) *ecdsa.PrivateKey
	}{
		{"nil key", func(*ecdsa.PrivateKey) *ecdsa.PrivateKey { return nil }},
		{"nil scalar", func(key *ecdsa.PrivateKey) *ecdsa.PrivateKey { return &ecdsa.PrivateKey{PublicKey: key.PublicKey} }},
		{"negative scalar", func(key *ecdsa.PrivateKey) *ecdsa.PrivateKey { testSecp256k1Scalar(key).SetInt64(-1); return key }},
		{"zero scalar", func(key *ecdsa.PrivateKey) *ecdsa.PrivateKey { testSecp256k1Scalar(key).SetInt64(0); return key }},
		{"scalar at order", func(key *ecdsa.PrivateKey) *ecdsa.PrivateKey {
			testSecp256k1Scalar(key).Set(curve.Params().N)
			return key
		}},
		{"scalar above order", func(key *ecdsa.PrivateKey) *ecdsa.PrivateKey {
			testSecp256k1Scalar(key).Add(curve.Params().N, big.NewInt(1))
			return key
		}},
		{"oversized scalar", func(key *ecdsa.PrivateKey) *ecdsa.PrivateKey {
			testSecp256k1Scalar(key).Lsh(big.NewInt(1), 256)
			return key
		}},
		{"nil curve", func(key *ecdsa.PrivateKey) *ecdsa.PrivateKey { key.Curve = nil; return key }},
		{"typed nil curve", func(key *ecdsa.PrivateKey) *ecdsa.PrivateKey { key.Curve = nilCurve; return key }},
		{"wrong curve", func(key *ecdsa.PrivateKey) *ecdsa.PrivateKey { key.Curve = elliptic.P256(); return key }},
		{"wrapped curve", func(key *ecdsa.PrivateKey) *ecdsa.PrivateKey {
			key.Curve = &unsupportedSecp256k1Curve{Curve: curve}
			return key
		}},
		{"unusable curve methods", func(key *ecdsa.PrivateKey) *ecdsa.PrivateKey { key.Curve = &unsupportedSecp256k1Curve{}; return key }},
		{"nil X", func(key *ecdsa.PrivateKey) *ecdsa.PrivateKey { key.X = nil; return key }},
		{"nil Y", func(key *ecdsa.PrivateKey) *ecdsa.PrivateKey { key.Y = nil; return key }},
		{"negative X", func(key *ecdsa.PrivateKey) *ecdsa.PrivateKey { key.X.SetInt64(-1); return key }},
		{"negative Y", func(key *ecdsa.PrivateKey) *ecdsa.PrivateKey { key.Y.SetInt64(-1); return key }},
		{"X at field prime", func(key *ecdsa.PrivateKey) *ecdsa.PrivateKey { key.X.Set(curve.Params().P); return key }},
		{"Y above field prime", func(key *ecdsa.PrivateKey) *ecdsa.PrivateKey { key.Y.Add(curve.Params().P, big.NewInt(1)); return key }},
		{"point at infinity", func(key *ecdsa.PrivateKey) *ecdsa.PrivateKey { key.X.SetInt64(0); key.Y.SetInt64(0); return key }},
		{"off curve point", func(key *ecdsa.PrivateKey) *ecdsa.PrivateKey { key.X.SetInt64(1); key.Y.SetInt64(1); return key }},
		{"mismatched public key", func(key *ecdsa.PrivateKey) *ecdsa.PrivateKey { key.X.Set(other.X); key.Y.Set(other.Y); return key }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			key := tt.mutate(testSecp256k1Key(t, big.NewInt(1)))
			got, err := NewSecp256k1Signer(key)
			if err == nil || got != nil {
				t.Fatalf("NewSecp256k1Signer returned signer=%v err=%v, want nil signer and error", got != nil, err)
			}
		})
	}
	for _, tt := range []struct {
		name string
		raw  []byte
	}{
		{"nil", nil},
		{"empty", []byte{}},
		{"too long", make([]byte, 33)},
		{"zero", make([]byte, 32)},
		{"at order", curve.Params().N.FillBytes(make([]byte, 32))},
	} {
		t.Run("bytes/"+tt.name, func(t *testing.T) {
			got, err := NewSecp256k1SignerFromBytes(tt.raw)
			if err == nil || got != nil {
				t.Fatalf("NewSecp256k1SignerFromBytes returned signer=%v err=%v, want nil signer and error", got != nil, err)
			}
		})
	}
}

func TestFromLotusExport_Secp256k1(t *testing.T) {
	key, err := ethcrypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	exported := makeTestLotusExport(t, "secp256k1", ethcrypto.FromECDSA(key))

	s, err := FromLotusExport(exported)
	if err != nil {
		t.Fatal(err)
	}

	if s.FilecoinAddress().Protocol() != address.SECP256K1 {
		t.Error("expected secp256k1 signer")
	}

	evm, ok := AsEVM(s)
	if !ok {
		t.Fatal("secp256k1 signer should satisfy EVMSigner")
	}

	expectedEth := ethcrypto.PubkeyToAddress(key.PublicKey)
	if evm.EVMAddress() != expectedEth {
		t.Errorf("EVMAddress() = %s, want %s", evm.EVMAddress(), expectedEth)
	}
}

func TestFromLotusExport_UnsupportedType(t *testing.T) {
	// The bytes are a valid BLS key, so only the key type can reject them.
	key := bytes.Repeat([]byte{1}, 32)
	for _, keyType := range []string{"ed25519", "bls"} {
		exported := makeTestLotusExport(t, keyType, key)
		if _, err := FromLotusExport(exported); err == nil {
			t.Errorf("expected error for %s key type", keyType)
		}
	}
}

func TestFromLotusExport_InvalidHex(t *testing.T) {
	_, err := FromLotusExport("not-valid-hex!")
	if err == nil {
		t.Error("expected error for invalid hex")
	}
}

func TestFromLotusExport_InvalidJSON(t *testing.T) {
	exported := hex.EncodeToString([]byte("not json"))
	_, err := FromLotusExport(exported)
	if err == nil {
		t.Error("expected error for invalid JSON")
	}
}

func TestAsEVM_Secp256k1(t *testing.T) {
	key, err := ethcrypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewSecp256k1Signer(key)
	if err != nil {
		t.Fatal(err)
	}

	evm, ok := AsEVM(s)
	if !ok {
		t.Fatal("secp256k1 signer should be EVMSigner")
	}
	if evm.EVMAddress() == (common.Address{}) {
		t.Error("EVMAddress should not be zero")
	}
}

// ---------------------------------------------------------------------------
// SignHash tests
// ---------------------------------------------------------------------------

func TestSignHash_ValidHash(t *testing.T) {
	key, err := ethcrypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewSecp256k1Signer(key)
	if err != nil {
		t.Fatal(err)
	}

	hash := ethcrypto.Keccak256([]byte("test data"))
	sig, err := s.SignHash(hash)
	if err != nil {
		t.Fatal(err)
	}
	if len(sig) != 65 {
		t.Errorf("signature length = %d, want 65", len(sig))
	}

	// Verify recovery matches the signer's address.
	recovered, err := ethcrypto.SigToPub(hash, sig)
	if err != nil {
		t.Fatal(err)
	}
	recoveredAddr := ethcrypto.PubkeyToAddress(*recovered)
	if recoveredAddr != s.EVMAddress() {
		t.Errorf("recovered %s, want %s", recoveredAddr, s.EVMAddress())
	}
}

func TestSignHash_WrongLength(t *testing.T) {
	key, err := ethcrypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewSecp256k1Signer(key)
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		hash []byte
	}{
		{"31 bytes", make([]byte, 31)},
		{"33 bytes", make([]byte, 33)},
		{"empty", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := s.SignHash(tt.hash)
			if err == nil {
				t.Error("expected error for wrong hash length")
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Key-lifecycle is now the caller's responsibility; SDK no longer offers Zero.
// ---------------------------------------------------------------------------

func TestNewSecp256k1Signer_DeepCopiesKey(t *testing.T) {
	other := testSecp256k1Key(t, big.NewInt(2))
	tests := []struct {
		name   string
		mutate func(*ecdsa.PrivateKey)
	}{
		{"scalar cleared", func(key *ecdsa.PrivateKey) { testSecp256k1Scalar(key).SetInt64(0) }},
		{"public point changed", func(key *ecdsa.PrivateKey) { key.X.Set(other.X); key.Y.Set(other.Y) }},
		{"whole key cleared", func(key *ecdsa.PrivateKey) {
			testSecp256k1Scalar(key).SetInt64(0)
			key.X.SetInt64(0)
			key.Y.SetInt64(0)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			key := testSecp256k1Key(t, big.NewInt(1))
			expectedEVM := ethcrypto.PubkeyToAddress(key.PublicKey)
			expectedFilecoin, err := address.NewSecp256k1Address(ethcrypto.FromECDSAPub(&key.PublicKey))
			if err != nil {
				t.Fatal(err)
			}
			s, err := NewSecp256k1Signer(key)
			if err != nil {
				t.Fatal(err)
			}
			chainID := big.NewInt(314159)
			before, err := s.Transactor(chainID)
			if err != nil {
				t.Fatal(err)
			}
			tt.mutate(key)
			if s.EVMAddress() != expectedEVM || s.FilecoinAddress() != expectedFilecoin {
				t.Fatal("signer address changed after caller key mutation")
			}

			msg := []byte("owned signing key")
			filecoinHash := blake2b.Sum256(msg)
			filecoinSignature, err := s.Sign(msg)
			if err != nil {
				t.Fatalf("Sign: %v", err)
			}
			recovered, err := ethcrypto.SigToPub(filecoinHash[:], filecoinSignature.Data)
			if err != nil {
				t.Fatal(err)
			}
			filecoinAddress, err := address.NewSecp256k1Address(ethcrypto.FromECDSAPub(recovered))
			if err != nil || filecoinAddress != expectedFilecoin {
				t.Fatalf("Filecoin signature recovered address=%s err=%v, want %s", filecoinAddress, err, expectedFilecoin)
			}
			hash := ethcrypto.Keccak256(msg)
			signature, err := s.SignHash(hash)
			if err != nil {
				t.Fatalf("SignHash: %v", err)
			}
			recovered, err = ethcrypto.SigToPub(hash, signature)
			if err != nil {
				t.Fatal(err)
			}
			if got := ethcrypto.PubkeyToAddress(*recovered); got != expectedEVM {
				t.Fatalf("hash signature recovered address=%s, want %s", got, expectedEVM)
			}

			after, err := s.Transactor(chainID)
			if err != nil {
				t.Fatalf("Transactor after caller key mutation: %v", err)
			}
			tx := ethtypes.NewTx(&ethtypes.LegacyTx{Nonce: 1, GasPrice: big.NewInt(1), Gas: 21000})
			for _, opts := range []*bind.TransactOpts{before, after} {
				if opts.From != expectedEVM {
					t.Fatalf("Transactor.From=%s, want %s", opts.From, expectedEVM)
				}
				signed, err := opts.Signer(opts.From, tx)
				if err != nil {
					t.Fatal(err)
				}
				sender, err := ethtypes.Sender(ethtypes.LatestSignerForChainID(chainID), signed)
				if err != nil || sender != expectedEVM {
					t.Fatalf("transaction sender=%s err=%v, want %s", sender, err, expectedEVM)
				}
			}
		})
	}
}
