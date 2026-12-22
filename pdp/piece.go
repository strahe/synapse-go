package pdp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/strahe/synapse-go/chain"
	"github.com/strahe/synapse-go/internal/uploadcheck"
	"github.com/strahe/synapse-go/internal/uploadsize"
	"github.com/strahe/synapse-go/piece"
)

// UploadPieceStreamingOptions configures a single streaming upload.
type UploadPieceStreamingOptions struct {
	// ReadMode defaults to ReadPublic. ReadRestricted requires a provider
	// that passes CheckRestrictedSupport before the reader is consumed.
	ReadMode ReadMode
	// Size is the payload byte count. When > 0 it is used to set the
	// Content-Length request header. When 0 the request is sent with
	// Transfer-Encoding: chunked.
	Size int64
	// PieceCID, when defined, is a pre-computed PieceCIDv2 of the payload.
	// If set, the client skips local hashing. The provider verifies the
	// uploaded bytes against this value during finalization.
	PieceCID cid.Cid
	// OnProgress reports the cumulative number of bytes the SDK has
	// accepted for upload. This optional callback can run on the HTTP
	// transport goroutine. A panic aborts the upload and is re-raised on
	// the calling goroutine with the same value. A configured logger records
	// the original stack at Error level.
	OnProgress func(bytesUploaded int64)
}

// UploadStreamingResult is returned by UploadPieceStreaming on success.
type UploadStreamingResult struct {
	// PieceCID is the supplied or locally computed PieceCIDv2.
	PieceCID cid.Cid
	// Size is the total byte count consumed from the data reader.
	Size int64
}

// UploadPieceStreaming reads data once using the CommP-last protocol.
// Finalization requires source EOF and a matching byte count for every
// known length, including the raw size encoded in a supplied PieceCID.
//
// Protocol:
//
//  1. POST /pdp/piece/uploads         — create upload session, get UUID
//  2. PUT  /pdp/piece/uploads/{uuid}  — stream the body
//  3. POST /pdp/piece/uploads/{uuid}  — finalize with the PieceCID;
//     server validates that the uploaded bytes hash to the same value
//
// The default streaming HTTP client has no total timeout. A context deadline
// or a custom HTTP client's Timeout can bound the PUT. Session creation and
// finalization use the control HTTP client.
func (c *Client) UploadPieceStreaming(
	ctx context.Context,
	data io.Reader,
	opts UploadPieceStreamingOptions,
) (*UploadStreamingResult, error) {
	if data == nil {
		return nil, errors.New("pdp.UploadPieceStreaming: nil data reader")
	}
	expected, err := expectedUploadSize(data, opts)
	if err != nil {
		return nil, err
	}

	ctx, check := uploadcheck.Split(ctx)
	control, stream := c.httpClient, c.streamingHTTPClient
	switch opts.ReadMode {
	case "", ReadPublic:
		opts.ReadMode = ReadPublic
	case ReadRestricted:
		if err := c.requireRestrictedSupport(ctx, check); err != nil {
			return nil, err
		}
		control, stream = withoutRedirects(control), withoutRedirects(stream)
	default:
		return nil, errors.New("pdp.UploadPieceStreaming: invalid read mode")
	}

	// Step 1: create upload session.
	createURL, err := c.resolve("pdp/piece/uploads")
	if err != nil {
		return nil, err
	}
	createReq, err := http.NewRequestWithContext(ctx, http.MethodPost, createURL.String(), nil)
	if err != nil {
		return nil, err
	}
	createResp, createBody, err := c.doWithClient(control, createReq, http.StatusCreated)
	if err != nil {
		return nil, err
	}
	loc := createResp.Header.Get("Location")
	uploadUUID := lastPathSegment(loc)
	if loc == "" || uploadUUID == "" {
		return nil, fmt.Errorf(`%w: Location="%s" body="%s"`, ErrLocationHeader, providerErrorText(loc), providerErrorText(string(createBody)))
	}

	// Step 2: stream the body.
	body := &countingReader{r: data, expected: expected, onProgress: opts.OnProgress}
	if !opts.PieceCID.Defined() {
		body.hasher = piece.NewWriter()
	}

	putURL, err := c.resolve(path.Join("pdp/piece/uploads", uploadUUID))
	if err != nil {
		return nil, err
	}
	putReq, err := http.NewRequestWithContext(ctx, http.MethodPut, putURL.String(), body)
	if err != nil {
		return nil, err
	}
	putReq.Header.Set("Content-Type", "application/octet-stream")
	if opts.Size > 0 {
		putReq.ContentLength = opts.Size
		if stream.Timeout > 0 {
			body.probeCtx, body.stopProbe = context.WithTimeout(ctx, stream.Timeout)
		} else {
			body.probeCtx, body.stopProbe = context.WithCancel(ctx)
		}
		defer body.stopProbe()
	}
	_, _, putErr := c.doWithClient(stream, putReq, http.StatusNoContent)
	err = body.finish(putErr)
	if progressPanic := body.panicked; progressPanic != nil {
		if c.logger != nil {
			c.logger.Error("pdp.UploadPieceStreaming: callback panicked",
				"callback", "OnProgress", "panic", fmt.Sprint(progressPanic.value), "stack", string(progressPanic.stack))
		}
		panic(progressPanic.value) //nolint:forbidigo // re-raise the caller's own callback panic on its goroutine
	}
	if err != nil {
		return nil, fmt.Errorf("pdp.UploadPieceStreaming: PUT: %w", err)
	}
	// Note: if the PUT fails, the upload session is left on the server.
	// The provider has no HTTP DELETE endpoint for sessions; orphaned sessions are
	// cleaned up by the server's background maintenance tasks.

	// Step 3: finalize with the PieceCID.
	pieceCID := opts.PieceCID
	if body.hasher != nil {
		info, err := body.hasher.Sum()
		if err != nil {
			return nil, fmt.Errorf("pdp.UploadPieceStreaming: compute piece: %w", err)
		}
		pieceCID = info.CIDv2
	}

	finalizeURL, err := c.resolve(path.Join("pdp/piece/uploads", uploadUUID))
	if err != nil {
		return nil, err
	}
	finalizeReq, err := buildJSONRequest(ctx, http.MethodPost, finalizeURL.String(), struct {
		PieceCID string   `json:"pieceCid"`
		Read     ReadMode `json:"read"`
	}{PieceCID: pieceCID.String(), Read: opts.ReadMode})
	if err != nil {
		return nil, err
	}
	if _, _, err := c.doWithClient(control, finalizeReq, http.StatusOK, http.StatusNoContent); err != nil {
		return nil, fmt.Errorf("pdp.UploadPieceStreaming: finalize: %w", err)
	}

	return &UploadStreamingResult{PieceCID: pieceCID, Size: body.n}, nil
}

func expectedUploadSize(data io.Reader, opts UploadPieceStreamingOptions) (int64, error) {
	const op = "pdp.UploadPieceStreaming"
	if opts.Size > chain.MaxUploadSize {
		return 0, fmt.Errorf("%s: payload size %d exceeds maximum %d bytes", op, opts.Size, uint64(chain.MaxUploadSize))
	}
	size, err := uploadsize.Remaining(data)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", op, err)
	}
	if opts.Size > 0 {
		if size > 0 && size != opts.Size {
			return 0, fmt.Errorf("%s: input size %d differs from declared size %d", op, size, opts.Size)
		}
		size = opts.Size
	}
	if opts.PieceCID.Defined() {
		rawSize, err := uploadPieceSize(op, 0, opts.PieceCID)
		if err != nil {
			return 0, err
		}
		if size > 0 && size != rawSize {
			return 0, fmt.Errorf("%s: payload size %d differs from PieceCID raw size %d", op, size, rawSize)
		}
		size = rawSize
	}
	return size, nil
}

// errProgressCallbackPanicked aborts the request body after OnProgress panics.
var errProgressCallbackPanicked = errors.New("pdp.UploadPieceStreaming: OnProgress panicked")

// callbackPanic is a recovered callback panic and the stack where it occurred.
type callbackPanic struct {
	value any
	stack []byte
}

// The transport may still be reading when the PUT returns. finish freezes
// the count, hash and callback state without waiting for a blocked source.
type countingReader struct {
	r          io.Reader
	expected   int64
	hasher     *piece.Writer
	onProgress func(int64)
	probeCtx   context.Context
	stopProbe  context.CancelFunc

	mu       sync.Mutex
	n        int64
	readErr  error
	finished bool
	panicked *callbackPanic
}

func (cr *countingReader) Close() error {
	if cr.stopProbe != nil {
		cr.stopProbe()
	}
	return nil
}

func (cr *countingReader) Read(p []byte) (int, error) {
	cr.mu.Lock()
	if cr.finished {
		cr.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	if err := cr.readErr; err != nil {
		cr.mu.Unlock()
		return 0, err
	}
	cr.mu.Unlock()

	n, err := cr.r.Read(p)
	cr.mu.Lock()
	defer cr.mu.Unlock()
	if cr.finished {
		return 0, io.ErrClosedPipe
	}
	if n < 0 || n > len(p) {
		cr.readErr = fmt.Errorf("invalid upload read count %d for %d-byte buffer", n, len(p))
		return 0, cr.readErr
	}
	cr.readErr = err
	if n == 0 {
		return 0, err
	}
	limit := cr.expected
	if limit == 0 {
		limit = chain.MaxUploadSize
	}
	if int64(n) > limit-cr.n {
		cr.readErr = withUploadReadError(excessUploadSize(limit), err)
		return 0, cr.readErr
	}
	// HTTP/1.1 can deliver a response as soon as the last declared byte is sent.
	if cr.probeCtx != nil && err == nil && int64(n) == cr.expected-cr.n {
		cr.mu.Unlock()
		err = probeUploadEOF(cr.probeCtx, cr.r, cr.expected)
		cr.mu.Lock()
		if cr.finished {
			return 0, io.ErrClosedPipe
		}
		cr.readErr = err
		if err != io.EOF { //nolint:errorlint // A wrapped EOF is a source failure.
			return 0, err
		}
	}
	if cr.hasher != nil {
		if _, writeErr := cr.hasher.Write(p[:n]); writeErr != nil {
			cr.readErr = withUploadReadError(writeErr, err)
			return 0, cr.readErr
		}
	}
	cr.n += int64(n)
	if cr.onProgress != nil && !cr.reportProgress() {
		cr.readErr = errProgressCallbackPanicked
		return 0, cr.readErr
	}
	return n, err
}

func excessUploadSize(expected int64) error {
	if expected == chain.MaxUploadSize {
		return fmt.Errorf("payload exceeds maximum size %d bytes", expected)
	}
	return fmt.Errorf("payload exceeds expected size %d bytes", expected)
}

// A blocked probe may outlive the PUT. It uses a private buffer and never
// closes the caller's reader.
func probeUploadEOF(ctx context.Context, src io.Reader, expected int64) error {
	result := make(chan error, 1)
	go func() {
		var extra [1]byte
		for range 100 {
			if ctx.Err() != nil {
				return
			}
			n, err := src.Read(extra[:])
			if n != 0 {
				result <- withUploadReadError(excessUploadSize(expected), err)
				return
			}
			if err != nil {
				result <- err
				return
			}
		}
		result <- io.ErrNoProgress
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-result:
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
}

// reportProgress calls onProgress with cr.mu held and reports false if it
// panicked.
func (cr *countingReader) reportProgress() (ok bool) {
	defer func() {
		if recovered := recover(); recovered != nil {
			cr.panicked = &callbackPanic{value: recovered, stack: debug.Stack()}
			ok = false
		}
	}()
	cr.onProgress(cr.n)
	return true
}

func withUploadReadError(err, readErr error) error {
	if readErr == nil || readErr == io.EOF || errors.Is(err, readErr) { //nolint:errorlint // Only a bare EOF signals a complete source.
		return err
	}
	return errors.Join(err, readErr)
}

func (cr *countingReader) finish(putErr error) error {
	cr.mu.Lock()
	defer cr.mu.Unlock()
	cr.finished = true
	if err := withUploadReadError(putErr, cr.readErr); err != nil {
		return err
	}
	switch {
	case cr.readErr == nil:
		return fmt.Errorf("upload ended before source EOF after %d bytes: %w", cr.n, io.ErrUnexpectedEOF)
	case cr.n == 0:
		return piece.ErrEmptyInput
	case cr.expected > 0 && cr.n != cr.expected:
		return fmt.Errorf("read %d bytes, expected %d: %w", cr.n, cr.expected, io.ErrUnexpectedEOF)
	default:
		return nil
	}
}

// FindPieceResult mirrors the JSON body of GET /pdp/piece?pieceCid=...
type FindPieceResult struct {
	PieceCID string `json:"pieceCid"`
}

// FindPiece calls GET /pdp/piece?pieceCid=.... It returns ErrPieceNotFound
// for HTTP 404 and ErrPieceProcessing for HTTP 202 while the SP is still
// parking the piece.
func (c *Client) FindPiece(ctx context.Context, pieceCID cid.Cid) (*FindPieceResult, error) {
	if err := validatePieceCIDV2("pdp.FindPiece", pieceCID); err != nil {
		return nil, err
	}
	u, err := c.resolve("pdp/piece")
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("pieceCid", pieceCID.String())
	u.RawQuery = q.Encode()

	resp, body, err := c.doRetryable(ctx, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/json")
		return req, nil
	}, http.StatusOK, http.StatusNotFound, http.StatusAccepted)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrPieceNotFound
	}
	if resp.StatusCode == http.StatusAccepted {
		return nil, ErrPieceProcessing
	}
	var out FindPieceResult
	if err := jsonUnmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("pdp.FindPiece: %w: decode response: %w", ErrInvalidStatus, err)
	}
	foundCID, err := cid.Parse(out.PieceCID)
	if err != nil {
		return nil, fmt.Errorf("pdp.FindPiece: %w: response CID: %w", ErrInvalidStatus, err)
	}
	if _, err := piece.ParseV2(foundCID); err != nil {
		return nil, fmt.Errorf("pdp.FindPiece: %w: response CID: %w", ErrInvalidStatus, err)
	}
	if !foundCID.Equals(pieceCID) {
		return nil, invalidStatusf("pdp.FindPiece", "response CID %s does not match requested CID %s", foundCID, pieceCID)
	}
	return &out, nil
}

// WaitForPieceParked polls FindPiece until the piece is found or the
// context is cancelled / timeout is reached. A zero pollInterval defaults
// to one second.
func (c *Client) WaitForPieceParked(ctx context.Context, pieceCID cid.Cid, pollInterval time.Duration) error {
	if err := validatePieceCIDV2("pdp.WaitForPieceParked", pieceCID); err != nil {
		return err
	}
	if pollInterval <= 0 {
		pollInterval = time.Second
	}
	for {
		if _, err := c.FindPiece(ctx, pieceCID); err == nil {
			return nil
		} else if !errors.Is(err, ErrPieceNotFound) && !errors.Is(err, ErrPieceProcessing) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

func validatePieceCIDV2(op string, pieceCID cid.Cid) error {
	if !pieceCID.Defined() {
		return fmt.Errorf("%s: undefined pieceCID", op)
	}
	if _, err := piece.ParseV2(pieceCID); err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	return nil
}

// lastPathSegment returns the last non-empty path segment of a URL or
// path-like string. Returns "" if none is found.
func lastPathSegment(s string) string {
	s = strings.TrimRight(s, "/")
	if s == "" {
		return ""
	}
	if u, err := url.Parse(s); err == nil && u.Path != "" {
		s = strings.TrimRight(u.Path, "/")
	}
	idx := strings.LastIndex(s, "/")
	if idx < 0 {
		return s
	}
	return s[idx+1:]
}
