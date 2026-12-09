//go:build cgo

package bls

import (
	"crypto/rand"
	"testing"

	blst "github.com/supranational/blst/bindings/go"
)

var benchMsg = []byte("benchmark message for signing hot path")

func BenchmarkSign(b *testing.B) {
	var ikm [32]byte
	if _, err := rand.Read(ikm[:]); err != nil {
		b.Fatal(err)
	}
	sk := blst.KeyGen(ikm[:])
	if sk == nil {
		b.Fatal("failed to generate BLS key")
	}
	raw := sk.Serialize()
	s, err := NewSigner(raw)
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
