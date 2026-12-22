// Package pdp provides a Curio-compatible PDP provider HTTP client.
//
// Creating a data set, adding pieces and requesting a pull require signed
// extraData. Streaming a piece uses a separate upload session.
//
// Downloads and pulls from restricted sources require an HTTP Authorization
// header. The caller supplies an [AuthorizeFunc] and decides which providers
// are trusted. Authorized requests require HTTPS and never follow redirects.
// [PullRequest.ReadMode] controls version checks for the destination.
//
// # Retry policy
//
// Control-plane GET requests (getJSON and poll endpoints) retry on
// transient errors — HTTP 5xx (except 501), 429, connection resets,
// DNS temporaries, unexpected EOF, and request timeouts — with
// exponential backoff up to MaxRetries.
// Ping follows the same transient HTTP and transport retry policy, but succeeds
// only when a 2xx response body is at most 64 bytes and trims exactly to
// "curio-pdp". This identity response requires Curio v1.28.3 or later. Empty,
// oversized, or different complete successful bodies match
// ErrPingResponseMismatch and are not retried. Response-body read failures
// preserve their I/O and HTTP classifications and follow the transient retry
// policy.
//
// Streaming GET and PUT requests have no total HTTP timeout by default and
// use the caller's context to limit their lifetime. WithHTTPClient applies a
// custom client's timeout to control and streaming requests;
// WithStreamingHTTPClient overrides only streaming requests. Piece downloads
// and streaming uploads do not go through the automatic retry loop.
// A missing piece on download returns [ErrPieceNotFound]. For [HTTPError], use
// errors.AsType[*pdp.HTTPError] to inspect status code, response body, and
// Retry-After. See [HTTPError] for when the response body is available.
// Legacy providers reporting a full deletion queue additionally match
// ErrTooManyPiecesQueued; the wrapped *HTTPError remains available.
//
// POST and DELETE requests are executed exactly once unless an endpoint
// documents server-side idempotency. [Client.PullPieces] retries transient
// failures but returns an error matching [ErrPullQueueFull] for a full queue.
// [Client.WaitForPullComplete] waits before retrying unless
// [PullRequest.FailOnQueueFull] is set. For header reuse after acceptance,
// see [Client.WaitForPullCompleteWithAuthorization]. [Client.AddPieces] and
// [Client.CreateDataSetAndAddPieces] never follow redirects, even when the
// HTTP client supplied through [WithHTTPClient] allows them.
//
// # Add-pieces limits
//
// AddPieces, CreateDataSetAndAddPieces, and PullPieces reject requests whose
// encoded PDPVerifier.addPieces calldata exceeds MaxAddPiecesMessageSize
// (65,248 bytes). Metadata and signatures consume part of that budget. Existing
// legacy data sets also have an 80-piece limit, MaxLegacyAddPiecesBatchSize.
// Configure WithLegacyPieceStorageIDLimit with the chain's first compact data
// set ID. Zero (the standalone default) skips the legacy count check.
// [Client.PullPieces] also limits each request to [MaxPullPieces] distinct
// pieces on all data sets. Use [EstimateAddPiecesMessageSize] to size a batch.
// These methods do not split oversized requests.
//
// # Deletion requests
//
// SchedulePieceDeletions has no fixed piece-count limit. Contract, gas, and
// transaction-size limits still apply. Each request is sent once and is not
// split or retried. Piece IDs must be unique and within 0..math.MaxInt64;
// callers provide extraData signed for the complete ordered batch.
//
// # Status URLs
//
// Transaction status URLs must be absolute HTTP(S) URLs with the same scheme,
// hostname, and effective port as the client's service URL, and their final
// path segment must be a nonzero transaction hash. Status responses must report
// the same hash. The origin check is applied to every redirect. This pins
// recovery handles to their provider origin and transaction; it does not block
// private addresses or DNS rebinding.
//
// # Response size cap
//
// Control-plane JSON responses are capped at MaxControlResponseBytes
// (16 MiB). Anything larger is treated as a server bug or attack and
// fails the request. Streaming endpoints (piece download) are not
// subject to this cap.
//
// Endpoints covered:
//
//   - GET    /public/{pieceCid}                             (public download)
//   - GET    /download/{pieceCid}                           (restricted download)
//   - GET    /version                                       (restricted upload support)
//   - GET    /pdp/ping                                      (strict Curio identity)
//   - POST   /pdp/piece/uploads                           (create upload)
//   - PUT    /pdp/piece/uploads/{uploadUUID}               (upload bytes)
//   - POST   /pdp/piece/uploads/{uploadUUID}               (finalize upload)
//   - GET    /pdp/piece?pieceCid=...                       (find)
//   - POST   /pdp/piece/pull                              (pull pieces)
//   - POST   /pdp/data-sets                                (create)
//   - GET    /pdp/data-sets/created/{txHash}               (poll create)
//   - GET    /pdp/data-sets/{id}                           (read)
//   - POST   /pdp/data-sets/{id}/pieces                    (add pieces)
//   - GET    /pdp/data-sets/{id}/pieces/added/{txHash}     (poll add)
//   - DELETE /pdp/data-sets/{id}/pieces/{pieceId}          (schedule remove)
package pdp
