package pdp

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/strahe/synapse-go/piece"
)

type uploadReadFunc func([]byte) (int, error)

func (f uploadReadFunc) Read(p []byte) (int, error) { return f(p) }

func TestUploadPieceStreamingRejectsConflictingSizesBeforeSession(t *testing.T) {
	pc := testPieceInfoV2(t).CIDv2
	c, _ := newTestClient(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("unexpected upload session")
	}))
	for _, tc := range []struct {
		name string
		src  io.Reader
		opts UploadPieceStreamingOptions
	}{
		{"detected and declared", strings.NewReader("abc"), UploadPieceStreamingOptions{Size: 2}},
		{"detected and CID", strings.NewReader("abc"), UploadPieceStreamingOptions{PieceCID: pc}},
		{"declared and CID", struct{ io.Reader }{strings.NewReader("abc")}, UploadPieceStreamingOptions{Size: 3, PieceCID: pc}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if result, err := c.UploadPieceStreaming(t.Context(), tc.src, tc.opts); err == nil || result != nil {
				t.Fatalf("result=%v err=%v", result, err)
			}
		})
	}
}

func TestUploadPieceStreamingRequiresCompleteSource(t *testing.T) {
	pc := testPieceInfoV2(t).CIDv2
	sourceErr := errors.New("source failed")
	for _, tc := range []struct {
		name string
		opts UploadPieceStreamingOptions
		size int
		last error
		want error
	}{
		{"no read", UploadPieceStreamingOptions{}, 0, nil, io.ErrUnexpectedEOF},
		{"empty stream", UploadPieceStreamingOptions{}, 0, io.EOF, piece.ErrEmptyInput},
		{"prefix", UploadPieceStreamingOptions{}, 254, nil, io.ErrUnexpectedEOF},
		{"exact with separate EOF", UploadPieceStreamingOptions{Size: 512}, 512, nil, nil},
		{"CID without EOF", UploadPieceStreamingOptions{PieceCID: pc}, 512, nil, io.ErrUnexpectedEOF},
		{"short", UploadPieceStreamingOptions{Size: 512}, 254, io.EOF, io.ErrUnexpectedEOF},
		{"short CID", UploadPieceStreamingOptions{PieceCID: pc}, 254, io.EOF, io.ErrUnexpectedEOF},
		{"read failure", UploadPieceStreamingOptions{Size: 512}, 512, sourceErr, sourceErr},
		{"failure beyond declared size", UploadPieceStreamingOptions{Size: 254}, 512, sourceErr, sourceErr},
		{"failure alongside EOF", UploadPieceStreamingOptions{}, 512, errors.Join(sourceErr, io.EOF), sourceErr},
		{"CID read failure", UploadPieceStreamingOptions{PieceCID: pc}, 512, sourceErr, sourceErr},
		{"final data with EOF", UploadPieceStreamingOptions{Size: 512}, 512, io.EOF, nil},
		{"CID with EOF", UploadPieceStreamingOptions{PieceCID: pc}, 512, io.EOF, nil},
	} {
		for _, mode := range []ReadMode{ReadPublic, ReadRestricted} {
			t.Run(string(mode)+"/"+tc.name, func(t *testing.T) {
				finalized := false
				transport := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
					if r.Body != nil {
						defer func() { _ = r.Body.Close() }()
					}
					resp := &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}
					switch {
					case r.URL.Path == "/version":
						resp.StatusCode = http.StatusOK
						resp.Body = io.NopCloser(strings.NewReader("1.29.5"))
					case r.URL.Path == "/pdp/piece/uploads":
						resp.StatusCode = http.StatusCreated
						resp.Header = http.Header{"Location": {"/pdp/piece/uploads/id"}}
					case r.Method == http.MethodPut:
						if tc.size > 0 || tc.last != nil {
							_, _ = r.Body.Read(make([]byte, 512))
						}
					default:
						finalized = true
					}
					return resp, nil
				})
				c, err := New("https://provider.example", WithHTTPClient(&http.Client{Transport: transport}))
				if err != nil {
					t.Fatal(err)
				}
				read := false
				src := uploadReadFunc(func(p []byte) (int, error) {
					if read {
						return 0, io.EOF
					}
					read = true
					return copy(p, bytes.Repeat([]byte{0xab}, tc.size)), tc.last
				})
				opts := tc.opts
				opts.ReadMode = mode
				result, err := c.UploadPieceStreaming(t.Context(), src, opts)
				if !errors.Is(err, tc.want) || finalized != (tc.want == nil) || (result != nil) != finalized {
					t.Fatalf("result=%v err=%v finalized=%v, want %v", result, err, finalized, tc.want)
				}
				if result != nil && (result.Size != 512 || result.PieceCID != pc) {
					t.Fatalf("unexpected upload: %+v", result)
				}
			})
		}
	}
}

func TestUploadReaderRejectsBytesBeyondKnownLength(t *testing.T) {
	var progress int64
	body := &countingReader{r: strings.NewReader("abc"), expected: 2, onProgress: func(n int64) { progress = n }}
	_, err := io.ReadAll(body)
	if err == nil || !strings.Contains(err.Error(), "expected size 2") || !errors.Is(body.finish(nil), err) || progress != 0 {
		t.Fatalf("read error=%v progress=%d, want size mismatch without progress", err, progress)
	}
}

func TestUploadReaderChecksTailBeforeAcceptingLastBlock(t *testing.T) {
	sourceErr := errors.New("tail failed")
	for _, tc := range []struct {
		name string
		tail io.Reader
		want error
	}{
		{"extra byte", strings.NewReader("!"), nil},
		{"extra byte with EOF", uploadReadFunc(func(p []byte) (int, error) { return copy(p, "!"), io.EOF }), nil},
		{"extra byte with error", uploadReadFunc(func(p []byte) (int, error) { return copy(p, "!"), sourceErr }), sourceErr},
		{"read failure", &errReader{err: sourceErr}, sourceErr},
		{"failure alongside EOF", &errReader{err: errors.Join(io.EOF, sourceErr)}, sourceErr},
		{"no progress", uploadReadFunc(func([]byte) (int, error) { return 0, nil }), io.ErrNoProgress},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := &countingReader{
				r: io.MultiReader(strings.NewReader("ab"), tc.tail), expected: 2,
				probeCtx: t.Context(), hasher: piece.NewWriter(),
				onProgress: func(int64) { t.Error("reported progress for rejected bytes") },
			}
			n, err := body.Read(make([]byte, 2))
			if n != 0 || err == nil || body.hasher.Written() != 0 || !errors.Is(body.finish(nil), err) {
				t.Fatalf("read=%d err=%v hashed=%d", n, err, body.hasher.Written())
			}
			if tc.want == nil {
				if !strings.Contains(err.Error(), "expected size 2") {
					t.Fatalf("want size mismatch, got %v", err)
				}
			} else if !errors.Is(err, tc.want) {
				t.Fatalf("err=%v want %v", err, tc.want)
			}
		})
	}
}

func TestUploadKnownLengthCancelBlockedEOF(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout time.Duration
		want    error
	}{
		{"cancel", 0, context.Canceled},
		{"client timeout", 250 * time.Millisecond, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, _ := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/pdp/piece/uploads":
					w.Header().Set("Location", "/pdp/piece/uploads/id")
					w.WriteHeader(http.StatusCreated)
				case r.Method == http.MethodPut:
					_, _ = io.Copy(io.Discard, r.Body)
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Error("unexpected finalize after cancellation")
				}
			}))
			client.streamingHTTPClient.Timeout = tc.timeout
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			started, release := make(chan struct{}), make(chan struct{})
			defer close(release)
			src := io.MultiReader(strings.NewReader("ab"), uploadReadFunc(func([]byte) (int, error) {
				close(started)
				<-release
				return 0, io.EOF
			}))
			done := make(chan error, 1)
			go func() {
				_, err := client.UploadPieceStreaming(ctx, src, UploadPieceStreamingOptions{
					Size: 2, OnProgress: func(int64) { t.Error("reported progress before EOF") },
				})
				done <- err
			}()
			select {
			case <-started:
			case err := <-done:
				t.Fatalf("returned before EOF probe: %v", err)
			case <-time.After(3 * time.Second):
				t.Fatal("EOF probe did not start")
			}
			if tc.timeout == 0 {
				cancel()
			}
			select {
			case err := <-done:
				if !errors.Is(err, tc.want) {
					t.Fatalf("got %v, want %v", err, tc.want)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("upload waited for blocked source after cancellation")
			}
		})
	}
}

func TestUploadKnownLengthDelayedEOF(t *testing.T) {
	payload := bytes.Repeat([]byte{0x75}, 64<<10)
	for _, tc := range []struct {
		name             string
		closeConn, http2 bool
	}{
		{name: "HTTP/1.1 close", closeConn: true},
		{name: "HTTP/1.1 keep-alive"},
		{name: "HTTP/2", http2: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var eof atomic.Bool
			var finalizes atomic.Int32
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/pdp/piece/uploads":
					w.Header().Set("Location", "/pdp/piece/uploads/id")
					w.WriteHeader(http.StatusCreated)
				case r.Method == http.MethodPut:
					if tc.closeConn {
						w.Header().Set("Connection", "close")
					}
					got, err := io.ReadAll(r.Body)
					if err != nil || !bytes.Equal(got, payload) || r.ContentLength != int64(len(payload)) || (r.ProtoMajor == 2) != tc.http2 {
						t.Errorf("PUT %s: got %d bytes, length=%d err=%v", r.Proto, len(got), r.ContentLength, err)
					}
					if !eof.Load() {
						t.Error("last byte reached the server before source EOF")
					}
					w.WriteHeader(http.StatusNoContent)
				default:
					finalizes.Add(1)
					w.WriteHeader(http.StatusNoContent)
				}
			}))
			srv.EnableHTTP2 = tc.http2
			srv.StartTLS()
			defer srv.Close()
			client, err := New(srv.URL, WithHTTPClient(srv.Client()))
			if err != nil {
				t.Fatal(err)
			}
			src := io.MultiReader(bytes.NewReader(payload), uploadReadFunc(func([]byte) (int, error) {
				time.Sleep(150 * time.Millisecond)
				eof.Store(true)
				return 0, io.EOF
			}))
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			got, err := client.UploadPieceStreaming(ctx, src, UploadPieceStreamingOptions{Size: int64(len(payload))})
			if err != nil || got == nil || got.Size != int64(len(payload)) || finalizes.Load() != 1 {
				t.Fatalf("upload=%v err=%v finalizes=%d", got, err, finalizes.Load())
			}
		})
	}
}

func TestUploadReaderIgnoresLateRead(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var progress int64
	body := &countingReader{
		r: io.MultiReader(bytes.NewReader(make([]byte, 254)), uploadReadFunc(func(p []byte) (int, error) {
			close(started)
			<-release
			return len(p), io.EOF
		})),
		hasher:     piece.NewWriter(),
		onProgress: func(n int64) { progress = n },
	}
	buf := make([]byte, 254)
	if n, err := body.Read(buf); n != 254 || err != nil {
		t.Fatalf("first read: %d, %v", n, err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := body.Read(buf)
		done <- err
	}()
	<-started
	err := body.finish(nil)
	close(release)
	if late := <-done; !errors.Is(late, io.ErrClosedPipe) || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("late read=%v finish=%v", late, err)
	}
	if body.n != 254 || body.hasher.Written() != 254 || progress != 254 {
		t.Fatalf("read=%d hashed=%d progress=%d", body.n, body.hasher.Written(), progress)
	}
}

func TestUploadPieceStreamingEarlyResponse(t *testing.T) {
	for _, protocol := range []string{"HTTP/1.1", "HTTP/2.0"} {
		t.Run(protocol, func(t *testing.T) {
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/pdp/piece/uploads":
					w.Header().Set("Location", "/pdp/piece/uploads/id")
					w.WriteHeader(http.StatusCreated)
				case r.Method == http.MethodPut:
					if r.Proto != protocol {
						t.Errorf("got %s, want %s", r.Proto, protocol)
					}
					if r.ProtoMajor == 1 {
						w.Header().Set("Connection", "close")
						if err := http.NewResponseController(w).EnableFullDuplex(); err != nil {
							t.Error(err)
						}
					}
					if _, err := io.CopyN(io.Discard, r.Body, 254); err != nil {
						t.Error(err)
					}
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Error("unexpected finalize")
				}
			}))
			srv.EnableHTTP2 = protocol == "HTTP/2.0"
			srv.StartTLS()
			defer srv.Close()
			c, err := New(srv.URL, WithHTTPClient(srv.Client()))
			if err != nil {
				t.Fatal(err)
			}
			tail, writer := io.Pipe()
			defer func() { _ = writer.Close() }()
			src := io.MultiReader(bytes.NewReader(make([]byte, 254)), tail)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			result, err := c.UploadPieceStreaming(ctx, src, UploadPieceStreamingOptions{})
			if result != nil || !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("result=%v err=%v, want incomplete upload", result, err)
			}
		})
	}
}
