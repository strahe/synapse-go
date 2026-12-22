package piece

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"testing"

	"github.com/filecoin-project/go-commp-utils/v2/writer"
	commcid "github.com/filecoin-project/go-fil-commcid"
)

func TestWriterValueComparison(t *testing.T) {
	a, b := NewWriter(), NewWriter()
	if *a == (Writer{}) || *a == *b {
		t.Fatal("initialized writers must be distinct from the zero value and each other")
	}
}

func TestWriterMatchesParallelWriter(t *testing.T) {
	sizes := []int{1, 127, 1024, smallPieceLimit - 1, smallPieceLimit, smallPieceLimit + 1, 16 << 20}
	for _, size := range sizes {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			data := make([]byte, size)
			rng := rand.New(rand.NewSource(int64(size)))
			if _, err := rng.Read(data); err != nil {
				t.Fatalf("rng: %v", err)
			}

			var reference writer.Writer
			if _, err := reference.Write(data); err != nil {
				t.Fatal(err)
			}
			sum, err := reference.Sum()
			if err != nil {
				t.Fatal(err)
			}
			v2, err := commcid.PieceCidV2FromV1(sum.PieceCID, uint64(size))
			if err != nil {
				t.Fatal(err)
			}
			want := PieceInfo{CIDv1: sum.PieceCID, CIDv2: v2, RawSize: uint64(size)}
			for _, src := range []io.Reader{bytes.NewReader(data), struct{ io.Reader }{bytes.NewReader(data)}} {
				w := NewWriter()
				if _, err := io.Copy(w, src); err != nil {
					t.Fatal(err)
				}
				if w.Written() != int64(size) || (w.large != nil) != (size > smallPieceLimit) {
					t.Fatalf("%T: written=%d parallel=%v", src, w.Written(), w.large != nil)
				}
				if got, err := w.Sum(); err != nil || got != want {
					t.Fatalf("%T: got %+v, %v, want %+v", src, got, err, want)
				}
			}
		})
	}
}

func TestWriterZeroPayloadVectors(t *testing.T) {
	for size, want := range map[int]string{
		127: "bafkzcibcaabdomn3tgwgrh3g532zopskstnbrd2n3sxfqbze7rxt7vqn7veigmy",
		128: "bafkzcibcpybwiktap34inmaex4wbs6cghlq5i2j2yd2bb2zndn5ep7ralzphkdy",
	} {
		info, err := CalculateFromBytes(make([]byte, size))
		if err != nil || info.CIDv2.String() != want {
			t.Errorf("%d bytes: got %s, %v, want %s", size, info.CIDv2, err, want)
		}
	}
}

func TestWriter_MultipleWrites_EqualsSingle(t *testing.T) {
	data := bytes.Repeat([]byte("abcdefgh"), 2048) // 16 KiB

	single := NewWriter()
	if _, err := single.Write(data); err != nil {
		t.Fatalf("single write: %v", err)
	}
	infoSingle, err := single.Sum()
	if err != nil {
		t.Fatalf("single Sum: %v", err)
	}

	chunked := NewWriter()
	for i := 0; i < len(data); i += 337 {
		end := i + 337
		if end > len(data) {
			end = len(data)
		}
		if _, err := chunked.Write(data[i:end]); err != nil {
			t.Fatalf("chunked write: %v", err)
		}
	}
	infoChunked, err := chunked.Sum()
	if err != nil {
		t.Fatalf("chunked Sum: %v", err)
	}

	if infoSingle != infoChunked {
		t.Errorf("chunked != single: %+v vs %+v", infoChunked, infoSingle)
	}
}

func TestWriter_EmptySumReturnsErrEmptyInput(t *testing.T) {
	w := NewWriter()
	_, err := w.Sum()
	if !errors.Is(err, ErrEmptyInput) {
		t.Errorf("expected ErrEmptyInput, got %v", err)
	}
}

func TestWriter_WriteAfterSum_Errors(t *testing.T) {
	w := NewWriter()
	if _, err := w.Write([]byte("hello world")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := w.Sum(); err != nil {
		t.Fatalf("sum: %v", err)
	}
	if _, err := w.Write([]byte("x")); err == nil {
		t.Error("expected error on Write after Sum")
	}
	if _, err := w.Sum(); err == nil {
		t.Error("expected error on Sum called twice")
	}
}

func TestWriter_Written(t *testing.T) {
	w := NewWriter()
	if w.Written() != 0 {
		t.Errorf("initial Written: got %d want 0", w.Written())
	}
	data := []byte("hello, world!")
	if _, err := w.Write(data); err != nil {
		t.Fatalf("write: %v", err)
	}
	if got := w.Written(); got != int64(len(data)) {
		t.Errorf("Written: got %d want %d", got, len(data))
	}
}
