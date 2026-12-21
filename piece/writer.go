package piece

import (
	"errors"
	"fmt"
	"io"

	"github.com/filecoin-project/go-commp-utils/v2/writer"
)

// Writer is a streaming PieceCID calculator. Data written to a Writer is
// hashed incrementally; call Sum once after the final Write to obtain the
// fully-populated PieceInfo.
//
// A Writer is not safe for concurrent use. Do not reuse a Writer after Sum
// has been called.
//
// Typical use is wrapping an upload body with io.TeeReader so the data is
// hashed in the same pass that sends it to the network:
//
//	w := piece.NewWriter()
//	body := io.TeeReader(src, w)
//	// ... stream body to HTTP PUT ...
//	info, err := w.Sum()
type Writer struct {
	w       *writer.Writer
	written int64
	done    bool
}

// NewWriter returns a new, ready-to-use streaming PieceCID calculator.
func NewWriter() *Writer {
	return &Writer{w: &writer.Writer{}}
}

// Write implements io.Writer. It is an error to Write after Sum has been called.
func (pw *Writer) Write(p []byte) (int, error) {
	if pw.done {
		return 0, errors.New("piece.Writer: Write after Sum")
	}
	n, err := pw.w.Write(p)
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

	result, err := pw.w.Sum()
	if err != nil {
		return PieceInfo{}, fmt.Errorf("piece.Writer.Sum: %w", err)
	}

	return PieceInfoFromV1(result.PieceCID, uint64(result.PayloadSize))
}

// ensure Writer satisfies io.Writer.
var _ io.Writer = (*Writer)(nil)
