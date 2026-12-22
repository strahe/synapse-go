// Package piece provides PieceCID utilities for Filecoin content addressing.
//
// This is a leaf package. It provides Filecoin-specific piece commitment (commp)
// calculation, CID format conversion, merkle root extraction, and padded size
// helpers.
//
// # CID formats
//
// PieceCIDv1 (codec=0xf101, multihash=sha2-256-trunc254-padded) is the
// traditional Filecoin piece commitment. It does not encode the original raw size.
//
// PieceCIDv2 (codec=0x55, multihash=fr32-sha256-trunc254-padbintree, per
// FRC-0069) encodes the original raw byte count inside its multihash digest.
// Storage operations and PDPVerifier piece lookups use this format.
//
// # PieceInfo
//
// [Calculate] and [CalculateFromBytes] return a [PieceInfo] value that holds
// both CID formats together with the exact raw byte count (RawSize). Storage
// consumers can rely on PieceInfo directly without maintaining separate v1 /
// rawSize fields.
//
// The smallest piece holds 1 to 127 raw bytes in 128 padded bytes.
//
// # Other utilities
//
//   - [Validate] checks that a CID is a valid v1 piece commitment.
//   - [ExtractRoot] extracts the 32-byte merkle root from a v1 CID.
//   - [ParseV2] decodes a PieceCIDv2 back into a PieceInfo.
//   - [PieceInfoFromV1] reconstructs a PieceInfo from a stored v1 CID and raw size.
//   - [PaddedSize] computes the smallest power-of-two padded piece size for a
//     given raw byte count.
package piece
