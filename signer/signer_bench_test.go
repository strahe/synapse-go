package signer

import (
	"crypto/rand"
	"testing"

	ethcrypto "github.com/ethereum/go-ethereum/crypto"
)

var benchMsg = []byte("benchmark message for signing hot path")

func BenchmarkSecp256k1Sign(b *testing.B) {
	key, err := ethcrypto.GenerateKey()
	if err != nil {
		b.Fatal(err)
	}
	s, err := NewSecp256k1Signer(key)
	if err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for range b.N {
		if _, err := s.Sign(benchMsg); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSecp256k1SignHash(b *testing.B) {
	key, err := ethcrypto.GenerateKey()
	if err != nil {
		b.Fatal(err)
	}
	s, err := NewSecp256k1Signer(key)
	if err != nil {
		b.Fatal(err)
	}
	var hash [32]byte
	if _, err := rand.Read(hash[:]); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for range b.N {
		if _, err := s.SignHash(hash[:]); err != nil {
			b.Fatal(err)
		}
	}
}
