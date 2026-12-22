package storage

import "github.com/strahe/synapse-go/pdp"

// AuthorizeFunc returns a complete Authorization header for the specified request.
// Check the endpoint and every source before granting access.
type AuthorizeFunc = pdp.AuthorizeFunc

// AuthorizationRequest identifies the destination and pieces for one request.
type AuthorizationRequest = pdp.AuthorizationRequest

// AuthorizationOperation distinguishes direct reads from provider-to-provider pulls.
type AuthorizationOperation = pdp.AuthorizationOperation

const (
	AuthorizeDownload = pdp.AuthorizeDownload
	AuthorizePull     = pdp.AuthorizePull
)

// ErrAuthorization matches local authorization failures, including callback
// refusals. HTTP 401 and 403 from authorized PDP requests return a
// [pdp.HTTPError]. Ordinary direct URL downloads return a [DownloadError].
var ErrAuthorization = pdp.ErrAuthorization
