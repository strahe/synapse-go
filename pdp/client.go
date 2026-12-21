package pdp

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/net/http2"

	"github.com/strahe/synapse-go/internal/redact"
)

// DefaultUserAgent is set on every outgoing request unless overridden.
const DefaultUserAgent = "synapse-go/pdp"

// DefaultHTTPTimeout applies to control requests. Streaming requests have no
// total HTTP timeout by default and can be bounded by the caller's context.
const DefaultHTTPTimeout = 30 * time.Second

// DefaultMaxRetries is the number of retries attempted for transient failures
// (5xx, 429, network errors) when no explicit value is set.
const DefaultMaxRetries = 3

// MaxControlResponseBytes caps the size of control-plane JSON response bodies
// read fully into memory. PDP provider control-plane endpoints return small JSON
// documents (dataset status, piece IDs, etc.); anything larger indicates a
// buggy or hostile server and should not be allowed to exhaust client memory.
// Streaming endpoints (piece download) bypass this limit.
const MaxControlResponseBytes = 16 << 20 // 16 MiB

// Client is a thin HTTP client for a single PDP provider service URL.
// Safe for concurrent use.
type Client struct {
	legacyPieceStorageIDLimit uint64
	baseURL                   *url.URL
	httpClient                *http.Client
	streamingHTTPClient       *http.Client
	userAgent                 string
	logger                    *slog.Logger
	maxRetries                int                                        // 0 = disabled; set to DefaultMaxRetries in New()
	retryDelayFn              func(err error, attempt int) time.Duration // nil = httpRetryDelay
	pullQueueFullDelayFn      func(err error) time.Duration              // nil = pullQueueFullDelay
	versionCheck              chan struct{}                              // serializes restricted-version probes and guards restrictedOK
	restrictedOK              bool
}

// Option configures a Client. Nil options are ignored.
type Option func(*Client)

// WithLegacyPieceStorageIDLimit sets the first compact data set ID for this
// deployment. Zero (the default) skips the legacy piece-count check.
func WithLegacyPieceStorageIDLimit(limit uint64) Option {
	return func(c *Client) { c.legacyPieceStorageIDLimit = limit }
}

// WithHTTPClient supplies the client for control and streaming requests.
// Its Timeout applies to the entire request, including reading the response body.
// A later WithStreamingHTTPClient option can override only streaming requests.
// A nil client is ignored.
func WithHTTPClient(h *http.Client) Option {
	return func(c *Client) {
		if h != nil {
			c.httpClient = h
			c.streamingHTTPClient = h
		}
	}
}

// WithStreamingHTTPClient supplies the client for streaming GET and PUT requests.
// Its Timeout and the caller's context both bound the request lifetime.
// A nil client is ignored.
func WithStreamingHTTPClient(h *http.Client) Option {
	return func(c *Client) {
		if h != nil {
			c.streamingHTTPClient = h
		}
	}
}

// WithUserAgent sets the User-Agent header on every request.
func WithUserAgent(ua string) Option {
	return func(c *Client) {
		if ua != "" {
			c.userAgent = ua
		}
	}
}

// WithMaxRetries sets the maximum number of retry attempts for transient
// failures (5xx, 429, network errors). A value of 0 disables retries.
// Negative values are treated as 0. Defaults to DefaultMaxRetries (3).
func WithMaxRetries(n int) Option {
	return func(c *Client) {
		if n < 0 {
			n = 0
		}
		c.maxRetries = n
	}
}

// WithLogger attaches a structured logger. A nil logger disables logging.
func WithLogger(l *slog.Logger) Option {
	return func(c *Client) { c.logger = l }
}

// New constructs a Client pointing at the given service URL (e.g.
// https://pdp.example.com).
func New(serviceURL string, opts ...Option) (*Client, error) {
	if serviceURL == "" {
		return nil, errors.New("pdp.New: empty serviceURL")
	}
	u, err := url.Parse(serviceURL)
	if err != nil {
		return nil, fmt.Errorf("pdp.New: parse serviceURL: %w", redact.URLError(err))
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("pdp.New: unsupported scheme %q", u.Scheme)
	}
	// Ensure path ends with "/" so relative resolutions append cleanly.
	if !strings.HasSuffix(u.Path, "/") {
		u.Path += "/"
	}
	c := &Client{
		baseURL:             u,
		httpClient:          &http.Client{Transport: http.DefaultTransport, Timeout: DefaultHTTPTimeout},
		streamingHTTPClient: &http.Client{Transport: http.DefaultTransport},
		userAgent:           DefaultUserAgent,
		maxRetries:          DefaultMaxRetries,
		versionCheck:        make(chan struct{}, 1),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c, nil
}

// BaseURL returns a copy of the configured base URL.
func (c *Client) BaseURL() *url.URL {
	u := *c.baseURL
	return &u
}

// resolve joins ref against the base URL. ref is interpreted as a path
// relative to /pdp/... (no leading slash expected).
func (c *Client) resolve(ref string) (*url.URL, error) {
	r, err := url.Parse(ref)
	if err != nil {
		return nil, err
	}
	return c.baseURL.ResolveReference(r), nil
}

func withoutRedirects(client *http.Client) *http.Client {
	clone := *client
	clone.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &clone
}

// do executes the HTTP request, checks for protocol-level success, and
// returns the response body for the caller to decode. Non-2xx responses
// are returned as *HTTPError. The body is always drained and closed.
func (c *Client) do(req *http.Request, expectStatuses ...int) (*http.Response, []byte, error) {
	return c.doWithClient(c.httpClient, req, expectStatuses...)
}

func (c *Client) doWithClient(client *http.Client, req *http.Request, expectStatuses ...int) (*http.Response, []byte, error) {
	if c.userAgent != "" {
		req.Header.Set("User-Agent", c.userAgent)
	}
	if c.logger != nil {
		c.logger.Debug("pdp request", "method", req.Method, "url", redact.URL(req.URL))
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("pdp: %s %s: %w", req.Method, req.URL.Path, requestError(req, err))
	}
	defer func() { _ = resp.Body.Close() }()

	// Cap response body size to protect against unbounded or hostile responses.
	// Read MaxControlResponseBytes+1 so we can detect overflow distinctly from
	// an exactly-sized reply.
	limited := io.LimitReader(resp.Body, MaxControlResponseBytes+1)
	body, readErr := io.ReadAll(limited)
	if readErr != nil {
		return resp, nil, fmt.Errorf("pdp: read body: %w", requestError(req, readErr))
	}
	if int64(len(body)) > MaxControlResponseBytes {
		return resp, nil, fmt.Errorf("pdp: %s %s: response body exceeds %d bytes (MaxControlResponseBytes)", req.Method, req.URL.Path, MaxControlResponseBytes)
	}

	if len(expectStatuses) == 0 {
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return resp, body, newHTTPError(req, resp, body)
		}
		return resp, body, nil
	}
	if slices.Contains(expectStatuses, resp.StatusCode) {
		return resp, body, nil
	}
	return resp, body, newHTTPError(req, resp, body)
}

// isRetryable reports whether the error warrants a retry attempt.
//
// Non-retryable (permanent):
//   - caller context cancellation or deadline
//   - HTTP 4xx except 429
//   - HTTP 501 Not Implemented
//   - TLS alert errors (bad cert, expired cert, protocol violations)
//   - ErrPullQueueFull, which the caller schedules from Retry-After
//
// Retryable (transient):
//   - HTTP 5xx (except 501) and 429
//   - Connection-level failures: ECONNREFUSED, ECONNRESET, EPIPE
//   - Transient DNS errors (IsTemporary || IsTimeout)
//   - I/O cut short: io.ErrUnexpectedEOF
//   - url.Error with Timeout() == true
//
// Unknown error types are NOT retried. Older releases retried optimistically,
// but that masked permanent misconfigurations (bad URL, invalid signer).
// Callers that need broader retries should do so at the business layer.
func isRetryable(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if ctx.Err() != nil || errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, ErrPingResponseMismatch) || errors.Is(err, ErrPullQueueFull) {
		return false
	}
	if httpErr, ok := errors.AsType[*HTTPError](err); ok {
		if httpErr.StatusCode == http.StatusTooManyRequests {
			return true
		}
		return httpErr.StatusCode >= 500 && httpErr.StatusCode != http.StatusNotImplemented
	}
	// TLS handshake rejections are permanent — bad/expired cert, protocol
	// mismatch. Check before url.Error since these wrap tls.AlertError inside
	// net.OpError inside url.Error.
	if _, ok := errors.AsType[tls.AlertError](err); ok {
		return false
	}
	// http.Client and transport timeouts surface as url.Error. The caller's
	// context was checked above, so these are safe to retry for idempotent calls.
	if urlErr, ok := errors.AsType[*url.Error](err); ok && urlErr.Timeout() {
		return true
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	// Connection-level failures are transient.
	if errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) {
		return true
	}
	// Server cut the stream mid-response; worth retrying an idempotent call.
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	// HTTP/2: retry on GOAWAY and stream-level recoverable errors.
	if _, ok := errors.AsType[http2.GoAwayError](err); ok { //nolint:staticcheck // Go 1.26 x/net/http2 transports still return this error.
		return true
	}
	if streamErr, ok := errors.AsType[http2.StreamError](err); ok {
		switch streamErr.Code {
		case http2.ErrCodeRefusedStream, http2.ErrCodeCancel:
			return true
		}
	}
	// DNS: retry only explicitly temporary or timeout failures.
	if dnsErr, ok := errors.AsType[*net.DNSError](err); ok {
		return dnsErr.IsTemporary || dnsErr.IsTimeout
	}
	// Unknown error type: do not retry. Safer than optimistic retry.
	return false
}

// httpRetryDelay returns the delay to wait before the next retry attempt.
// For responses with a Retry-After header (429, 503) the server's value takes
// precedence, capped at maxRetryDelay. Otherwise an exponential backoff
// (1s, 2s, 4s … capped at maxRetryDelay) is used.
func httpRetryDelay(err error, attempt int) time.Duration {
	const maxRetryDelay = 30 * time.Second
	if httpErr, ok := errors.AsType[*HTTPError](err); ok && httpErr.RetryAfter > 0 {
		if httpErr.RetryAfter > maxRetryDelay {
			return maxRetryDelay
		}
		return httpErr.RetryAfter
	}
	const maxShift = 5 // caps at 32s before the maxRetryDelay clamp
	if attempt > maxShift {
		attempt = maxShift
	}
	d := min(time.Duration(1<<uint(attempt))*time.Second, maxRetryDelay)
	return d
}

// doRetryable calls makeReq to build a fresh request for each attempt and
// executes it with c.do. Transient errors (5xx, 429, network) are retried up
// to c.maxRetries times with exponential back-off (or Retry-After delay for
// 429). Non-retryable errors (4xx except 429, context errors) are returned
// immediately.
//
// Only safe for GET/HEAD or other idempotent operations. POST/DELETE that
// mutate server state must not be retried here — see postJSON/deleteJSON.
// Long-running and streaming calls should use c.do directly.
func (c *Client) doRetryable(ctx context.Context, makeReq func() (*http.Request, error), expectStatuses ...int) (*http.Response, []byte, error) {
	return c.doRetryableWithClient(ctx, c.httpClient, makeReq, expectStatuses...)
}

func (c *Client) doRetryableWithClient(ctx context.Context, client *http.Client, makeReq func() (*http.Request, error), expectStatuses ...int) (*http.Response, []byte, error) {
	return c.doRetryableWithExecutor(ctx, makeReq, func(req *http.Request) (*http.Response, []byte, error) {
		return c.doWithClient(client, req, expectStatuses...)
	})
}

func (c *Client) doRetryableWithExecutor(
	ctx context.Context,
	makeReq func() (*http.Request, error),
	execute func(*http.Request) (*http.Response, []byte, error),
) (*http.Response, []byte, error) {
	maxRetries := max(c.maxRetries, 0)
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		req, err := makeReq()
		if err != nil {
			return nil, nil, err
		}
		resp, body, err := execute(req)
		if err == nil {
			return resp, body, nil
		}
		if !isRetryable(ctx, err) || attempt == maxRetries {
			return resp, body, err
		}
		if c.logger != nil {
			c.logger.Debug("pdp retry", "attempt", attempt+1, "maxRetries", maxRetries, "error", err)
		}
		delayFn := c.retryDelayFn
		if delayFn == nil {
			delayFn = httpRetryDelay
		}
		delay := delayFn(err, attempt)
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-time.After(delay):
		}
	}
	// Defensive: the loop's `attempt == maxRetries` branch always returns on
	// the last iteration, and the `maxRetries < 0 → 0` guard ensures the
	// loop runs at least once. Returning a sentinel error here keeps the
	// function total without using panic in library code.
	return nil, nil, fmt.Errorf("pdp: doRetryable: retry loop exited without result")
}

// postJSON builds a POST request with a JSON-encoded body and executes it
// exactly once. POST is not idempotent in general (a transient failure after
// the server has processed the request may cause duplicate submissions), so
// callers that need retry behavior must implement it at the business layer
// with appropriate deduplication.
func (c *Client) postJSON(ctx context.Context, path string, payload any, expect ...int) (*http.Response, []byte, error) {
	req, err := c.newPostJSONRequest(ctx, path, payload)
	if err != nil {
		return nil, nil, err
	}
	return c.do(req, expect...)
}

func (c *Client) newPostJSONRequest(ctx context.Context, path string, payload any) (*http.Request, error) {
	u, err := c.resolve(path)
	if err != nil {
		return nil, fmt.Errorf("pdp: resolve %s: %w", path, err)
	}
	buf, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("pdp: marshal %s: %w", path, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(buf))
	if err != nil {
		return nil, fmt.Errorf("pdp: build POST %s: %w", path, err)
	}
	req.Header.Set("Content-Type", "application/json")
	return req, nil
}

// getJSON performs GET and decodes the JSON response into dst (may be nil
// to ignore the body).
func (c *Client) getJSON(ctx context.Context, path string, dst any) error {
	u, err := c.resolve(path)
	if err != nil {
		return fmt.Errorf("pdp: resolve %s: %w", path, err)
	}
	_, body, err := c.doRetryable(ctx, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, fmt.Errorf("pdp: build GET %s: %w", path, err)
		}
		req.Header.Set("Accept", "application/json")
		return req, nil
	})
	if err != nil {
		return err
	}
	if dst == nil {
		return nil
	}
	if err := json.Unmarshal(body, dst); err != nil {
		return fmt.Errorf("pdp: decode %s: %w", path, boundedJSONError(err))
	}
	return nil
}

// deleteJSON performs DELETE with an optional JSON body and decodes the
// response into dst. Executes exactly once. DELETE is not idempotent here
// for retry purposes because callers (e.g. dataset/piece removal) may depend
// on distinguishing "already gone" from "just removed" via HTTP status.
// Business-layer retry is the caller's responsibility.
func (c *Client) deleteJSON(ctx context.Context, path string, payload, dst any) error {
	u, err := c.resolve(path)
	if err != nil {
		return fmt.Errorf("pdp: resolve %s: %w", path, err)
	}
	var buf []byte
	if payload != nil {
		var err error
		buf, err = json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("pdp: marshal %s: %w", path, err)
		}
	}
	var body io.Reader
	if buf != nil {
		body = bytes.NewReader(buf)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, u.String(), body)
	if err != nil {
		return fmt.Errorf("pdp: build DELETE %s: %w", path, err)
	}
	if buf != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	_, respBody, err := c.do(req)
	if err != nil {
		return err
	}
	if dst == nil {
		return nil
	}
	if err := json.Unmarshal(respBody, dst); err != nil {
		return fmt.Errorf("pdp: decode %s: %w", path, boundedJSONError(err))
	}
	return nil
}
