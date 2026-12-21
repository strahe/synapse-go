package uploadsize

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/strahe/synapse-go/chain"
	"github.com/strahe/synapse-go/piece"
)

// Remaining checks the remaining size without consuming r. Zero with no
// error means the size is unknown.
func Remaining(r io.Reader) (int64, error) {
	var size int64
	switch v := r.(type) {
	case *bytes.Reader:
		size = int64(v.Len())
	case *bytes.Buffer:
		size = int64(v.Len())
	case *strings.Reader:
		size = int64(v.Len())
	case *os.File:
		fi, err := v.Stat()
		if err != nil || !fi.Mode().IsRegular() {
			return 0, nil
		}
		cur, err := v.Seek(0, io.SeekCurrent)
		if err != nil || cur < 0 {
			return 0, nil
		}
		size = fi.Size() - cur
	default:
		return 0, nil
	}
	if size < chain.MinUploadSize {
		return 0, piece.ErrEmptyInput
	}
	if size > chain.MaxUploadSize {
		return 0, fmt.Errorf("payload size %d exceeds maximum %d bytes", size, uint64(chain.MaxUploadSize))
	}
	return size, nil
}
