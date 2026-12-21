package pdp

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/strahe/synapse-go/internal/redact"
	"github.com/strahe/synapse-go/types"
)

const (
	// maxErrorDetailBytes limits provider text before escaping.
	maxErrorDetailBytes     = 4 << 10
	maxJSONNumberErrorBytes = 32
)

func providerErrorText(value string) string {
	end := min(len(value), maxErrorDetailBytes)
	quoted := strconv.Quote(value[:end])
	text := quoted[1 : len(quoted)-1]
	if end < len(value) {
		text += fmt.Sprintf("... (%d bytes omitted)", len(value)-end)
	}
	return text
}

type displayError struct {
	cause   error
	message string
}

func (e *displayError) Error() string {
	return e.message
}

func (e *displayError) Unwrap() error {
	return e.cause
}

func boundedJSONError(err error) error {
	typeErr, ok := errors.AsType[*json.UnmarshalTypeError](err)
	if ok {
		number, isNumber := strings.CutPrefix(typeErr.Value, "number ")
		if isNumber && len(number) > maxJSONNumberErrorBytes {
			display := *typeErr
			display.Value = fmt.Sprintf("number %s... (%d bytes omitted)", number[:maxJSONNumberErrorBytes], len(number)-maxJSONNumberErrorBytes)
			return &displayError{cause: err, message: display.Error()}
		}
	}
	message := err.Error()
	if len(message) > maxErrorDetailBytes {
		return &displayError{cause: err, message: providerErrorText(message)}
	}
	return err
}

// A transport error can include a provider response or the request headers.
// Preserve retry classifications without displaying those details.
func requestError(req *http.Request, err error) error {
	err = redact.URLError(err)
	if req.Header.Get("Authorization") != "" {
		return &displayError{cause: err, message: "authorized request failed"}
	}
	return err
}

// HTTPError wraps a non-success response from the PDP provider API.
// Use errors.AsType[*pdp.HTTPError] to read StatusCode, Body, and RetryAfter
// from wrapped errors.
// Body retains the response text with surrounding whitespace removed,
// except that requests carrying an authorization omit the response text.
// Error displays at most its first 4 KiB, with control characters escaped.
//
// The URL field is always pre-redacted: userinfo is stripped and the values
// of sensitive query parameters such as token, signature, or api_key are
// masked as "***". This removes the footgun where a caller logs `%+v` or JSON
// marshals the struct and leaks credentials. The pre-redacted form is
// sufficient for debugging — path, scheme, host and non-sensitive query
// values are preserved.
type HTTPError struct {
	Method     string
	URL        string
	StatusCode int
	Body       string
	// RetryAfter is the server-requested wait duration from the Retry-After
	// header. Non-zero on HTTP 429 (Too Many Requests) and 503 (Service
	// Unavailable) responses when the server provides the header. Delays too
	// long for time.Duration are clamped to the longest whole-second duration.
	RetryAfter time.Duration
}

func newHTTPError(req *http.Request, resp *http.Response, body []byte) *HTTPError {
	if req.Header.Get("Authorization") != "" {
		body = nil
	}
	e := &HTTPError{
		Method:     req.Method,
		URL:        redact.URL(req.URL),
		StatusCode: resp.StatusCode,
		Body:       strings.TrimSpace(string(body)),
	}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable {
		e.RetryAfter = parseRetryAfter(resp.Header.Get("Retry-After"))
	}
	return e
}

// maxRetryAfterSeconds is the longest whole-second delay time.Duration holds.
const maxRetryAfterSeconds = math.MaxInt64 / int64(time.Second)

// parseRetryAfter parses a Retry-After header value. It accepts both
// delay-seconds (e.g. "30") and HTTP-date formats.
func parseRetryAfter(v string) time.Duration {
	if v == "" {
		return 0
	}
	// Numeric: delay in seconds. A delay too long to represent still means a
	// long wait, so clamp it instead of letting the conversion wrap around.
	if n, err := strconv.ParseInt(v, 10, 64); err == nil || errors.Is(err, strconv.ErrRange) {
		if n <= 0 {
			return 0
		}
		return time.Duration(min(n, maxRetryAfterSeconds)) * time.Second
	}
	// HTTP-date format.
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

// Error implements the error interface using the pre-redacted URL.
func (e *HTTPError) Error() string {
	if e.Body == "" {
		return fmt.Sprintf("pdp: %s %s: HTTP %d", e.Method, e.URL, e.StatusCode)
	}
	return fmt.Sprintf("pdp: %s %s: HTTP %d: %s", e.Method, e.URL, e.StatusCode, providerErrorText(e.Body))
}

// ErrLocationHeader is returned when the server responds successfully but
// the expected Location header is missing or malformed.
var ErrLocationHeader = errors.New("pdp: missing or invalid Location header")

// ErrPieceNotFound is returned when GET /pdp/piece returns 404.
var ErrPieceNotFound = errors.New("pdp: piece not found")

// ErrPieceProcessing is returned when GET /pdp/piece returns 202, meaning
// the piece is known but not yet parked and queryable.
var ErrPieceProcessing = errors.New("pdp: piece still processing")

// ErrTooManyPieces is returned when a piece batch exceeds the corresponding
// add, pull, or delete request limit.
var ErrTooManyPieces = errors.New("pdp: too many pieces")

// ErrAddPiecesMessageTooLarge is matched when the encoded
// PDPVerifier.addPieces calldata exceeds [MaxAddPiecesMessageSize].
var ErrAddPiecesMessageTooLarge = errors.New("pdp: add-pieces message too large")

// AddPiecesMessageTooLargeError reports the encoded calldata size and limit.
type AddPiecesMessageTooLargeError struct {
	Size int
	Max  int
}

func (e *AddPiecesMessageTooLargeError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("%s: got %d bytes, max %d", ErrAddPiecesMessageTooLarge, e.Size, e.Max)
}

// Is makes AddPiecesMessageTooLargeError match ErrAddPiecesMessageTooLarge.
func (e *AddPiecesMessageTooLargeError) Is(target error) bool {
	return target == ErrAddPiecesMessageTooLarge
}

// ErrTooManyPiecesQueued is returned when a provider cannot schedule more
// piece deletions until its on-chain removal queue has been processed.
var ErrTooManyPiecesQueued = errors.New("pdp: piece deletion queue is full; retry after the next proving period")

// ErrPullQueueFull is returned when a provider declines a new pull because its
// pull queue is full. The provider records nothing, so the same request can be
// sent again later; the wrapped *HTTPError carries any Retry-After delay.
var ErrPullQueueFull = errors.New("pdp: provider pull queue is full; retry later")

// ErrTxRejected is returned when an on-chain operation posted by the SP was
// rejected, failed, or removed from the canonical chain by a reorganization.
var ErrTxRejected = errors.New("pdp: transaction rejected")

// ErrInvalidStatus is returned when a provider status response is unknown,
// incomplete, or internally inconsistent.
var ErrInvalidStatus = errors.New("pdp: invalid status response")

// ErrInvalidStatusURL is returned when a provider status URL is malformed or
// does not identify a transaction status resource.
var ErrInvalidStatusURL = errors.New("pdp: invalid status URL")

// ErrPingResponseMismatch is returned when /pdp/ping responds successfully
// but its bounded response body is not the Curio PDP identity token.
var ErrPingResponseMismatch = errors.New("pdp: ping response mismatch")

// ErrStatusURLOrigin is returned when a provider status URL does not use the
// same origin as the PDP client, or redirects to another origin.
var ErrStatusURLOrigin = errors.New("pdp: status URL origin mismatch")

// ServiceAlreadyTerminatedError is returned when the provider reports the
// service is already terminated on chain.
type ServiceAlreadyTerminatedError struct {
	ServiceTerminationEpoch types.Epoch
	Message                 string
}

func (e *ServiceAlreadyTerminatedError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("pdp: service already terminated at epoch %d: %s", e.ServiceTerminationEpoch, providerErrorText(e.Message))
	}
	return fmt.Sprintf("pdp: service already terminated at epoch %d", e.ServiceTerminationEpoch)
}

// TerminateServicePendingError is returned when a termination request is
// already queued.
type TerminateServicePendingError struct {
	Message string
}

func (e *TerminateServicePendingError) Error() string {
	if e.Message != "" {
		return "pdp: terminate service already pending: " + providerErrorText(e.Message)
	}
	return "pdp: terminate service already pending"
}

// TerminateServiceNotSupportedError is returned when the provider does not
// support provider-relayed termination.
type TerminateServiceNotSupportedError struct {
	Body string
}

func (e *TerminateServiceNotSupportedError) Error() string {
	if e.Body != "" {
		return "pdp: terminate service not supported: " + providerErrorText(e.Body)
	}
	return "pdp: terminate service not supported"
}

// WaitForTerminateServiceNotFoundError is returned when no provider
// termination request is visible before a tx hash is observed.
type WaitForTerminateServiceNotFoundError struct{}

func (e *WaitForTerminateServiceNotFoundError) Error() string {
	return "pdp: terminate service status not found"
}

// WaitForTerminateServiceRejectedError is returned when a provider tx hash
// was observed and the status later disappears.
type WaitForTerminateServiceRejectedError struct {
	TxHash common.Hash
}

func (e *WaitForTerminateServiceRejectedError) Error() string {
	return "pdp: terminate service transaction rejected: " + e.TxHash.Hex()
}
