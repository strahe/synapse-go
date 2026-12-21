package testutil

import (
	"testing"

	commcid "github.com/filecoin-project/go-fil-commcid"
	"github.com/ipfs/go-cid"
)

// PieceCIDv2WithRawSize returns a PieceCIDv2 for v1's root that encodes
// rawSize, including zero for invalid upload fixtures.
func PieceCIDv2WithRawSize(t testing.TB, v1 cid.Cid, rawSize uint64) cid.Cid {
	t.Helper()
	pieceCID, err := commcid.PieceCidV2FromV1(v1, rawSize)
	if err != nil {
		t.Fatalf("PieceCidV2FromV1(%d): %v", rawSize, err)
	}
	return pieceCID
}
