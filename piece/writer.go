package piece

import (
	"errors"
	"fmt"
	"io"

	"github.com/filecoin-project/go-commp-utils/v2/writer"
	commcid "github.com/filecoin-project/go-fil-commcid"
	commp "github.com/filecoin-project/go-fil-commp-hashhash"
	"github.com/ipfs/go-cid"
)

const smallPieceLimit = 1 << 20

// Writer is a streaming PieceCID calculator. Call Sum once after the final
// Write to obtain the fully-populated PieceInfo.
//
// A Writer is not safe for concurrent use. Do not reuse a Writer after Sum
// has been called.
type Writer struct {
	*writerState
	written int64
	done    bool
}

type writerState struct {
	buf   []byte
	large *writer.Writer
}

// NewWriter returns a new, ready-to-use streaming PieceCID calculator.
func NewWriter() *Writer {
	return &Writer{writerState: new(writerState)}
}

// Write implements io.Writer. It is an error to Write after Sum has been called.
func (pw *Writer) Write(p []byte) (int, error) {
	if pw.done {
		return 0, errors.New("piece.Writer: Write after Sum")
	}
	if pw.writerState == nil {
		pw.writerState = new(writerState)
	}
	if pw.large == nil && len(p) <= smallPieceLimit-len(pw.buf) {
		if needed := len(pw.buf) + len(p); needed > cap(pw.buf) {
			capacity := min(smallPieceLimit, max(needed, 2*cap(pw.buf)))
			buf := make([]byte, len(pw.buf), capacity)
			copy(buf, pw.buf)
			pw.buf = buf
		}
		pw.buf = append(pw.buf, p...)
		pw.written += int64(len(p))
		return len(p), nil
	}
	if pw.large == nil {
		large := new(writer.Writer)
		if len(pw.buf) > 0 {
			if _, err := large.Write(pw.buf); err != nil {
				return 0, err
			}
			pw.buf = nil
		}
		pw.large = large
	}
	n, err := pw.large.Write(p)
	pw.written += int64(n)
	return n, err
}

// Written returns the number of bytes written so far.
func (pw *Writer) Written() int64 { return pw.written }

// Sum finalizes the piece commitment and returns the corresponding
// PieceInfo. It may only be called once; subsequent calls return an error.
// Returns ErrEmptyInput if no bytes were written.
func (pw *Writer) Sum() (PieceInfo, error) {
	if pw.done {
		return PieceInfo{}, errors.New("piece.Writer: Sum called more than once")
	}
	pw.done = true

	if pw.written == 0 {
		return PieceInfo{}, fmt.Errorf("piece.Writer.Sum: %w", ErrEmptyInput)
	}

	v1, err := pw.commitment()
	pw.buf = nil
	pw.large = nil
	if err != nil {
		return PieceInfo{}, fmt.Errorf("piece.Writer.Sum: %w", err)
	}
	return PieceInfoFromV1(v1, uint64(pw.written))
}

func (pw *Writer) commitment() (cid.Cid, error) {
	if pw.large != nil {
		result, err := pw.large.Sum()
		return result.PieceCID, err
	}
	var calc commp.Calc
	defer calc.Reset()
	if _, err := calc.Write(pw.buf); err != nil {
		return cid.Undef, err
	}
	root, _, err := calc.Digest()
	if err != nil {
		return cid.Undef, err
	}
	return commcid.DataCommitmentV1ToCID(root)
}

// ensure Writer satisfies io.Writer.
var _ io.Writer = (*Writer)(nil)
