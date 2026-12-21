package pdp

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"

	"github.com/ipfs/go-cid"
	"golang.org/x/net/http/httpguts"
)

// ReadMode selects the provider's retrieval policy for a stored piece.
type ReadMode string

const (
	ReadPublic     ReadMode = "public"
	ReadRestricted ReadMode = "restricted"
)

// AuthorizationOperation identifies the request receiving an authorization.
type AuthorizationOperation string

const (
	AuthorizeDownload AuthorizationOperation = "download"
	AuthorizePull     AuthorizationOperation = "pull"
)

// AuthorizationRequest describes one HTTP request. Endpoint receives the
// header; for a pull, the provider also forwards it to every source. Pieces
// is an independent copy in request order, with one entry for a download.
type AuthorizationRequest struct {
	Operation AuthorizationOperation
	Endpoint  string
	Pieces    []PullPieceInput
}

// AuthorizeFunc returns the entire Authorization header value, or an error
// to decline the request. Check both the endpoint and all sources before
// granting access. A scope grant covers every piece in the grant's scope.
type AuthorizeFunc func(context.Context, AuthorizationRequest) (string, error)

// ErrAuthorization indicates a local authorization failure, including a
// callback refusal, invalid header or invalid destination. Use errors.Is
// to check a callback error without displaying its text. A provider's
// HTTP 401 or 403 response returns an [HTTPError].
var ErrAuthorization = errors.New("pdp: authorization failed")

type authorizationError struct{ cause error }

func (e *authorizationError) Error() string { return ErrAuthorization.Error() }

func (e *authorizationError) Is(target error) bool {
	return target == ErrAuthorization || errors.Is(e.cause, target)
}

func (auth AuthorizeFunc) header(req *http.Request, op AuthorizationOperation, pieces []PullPieceInput) (string, error) {
	if auth == nil || !secureEndpoint(req.URL) {
		return "", ErrAuthorization
	}
	ctx := req.Context()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	value, err := auth(ctx, AuthorizationRequest{Operation: op, Endpoint: req.URL.String(), Pieces: slices.Clone(pieces)})
	if err != nil {
		return "", &authorizationError{cause: err}
	}
	if value == "" || strings.TrimSpace(value) != value || !httpguts.ValidHeaderFieldValue(value) {
		return "", ErrAuthorization
	}
	return value, ctx.Err()
}

func secureEndpoint(u *url.URL) bool {
	return u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.Fragment == "" && u.RawQuery == "" && !u.ForceQuery
}

// ValidateRestrictedURL checks an HTTPS provider /download/{cid} URL for
// the given PieceCIDv2, without user info, query, or fragment. The caller
// still decides whether to trust the host.
func ValidateRestrictedURL(raw string, pieceCID cid.Cid) error {
	if err := validatePieceCIDV2("pdp.ValidateRestrictedURL", pieceCID); err != nil {
		return err
	}
	u, err := url.Parse(raw)
	if err != nil || !secureEndpoint(u) || u.RawPath != "" || strings.ContainsAny(raw, "\\#") ||
		u.Path != path.Clean(u.Path) || !strings.HasSuffix(u.Path, "/download/"+pieceCID.String()) {
		return ErrAuthorization
	}
	return nil
}
