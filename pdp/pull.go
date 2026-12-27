package pdp

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ipfs/go-cid"

	"github.com/strahe/synapse-go/internal/uploadcheck"
	"github.com/strahe/synapse-go/piece"
	"github.com/strahe/synapse-go/types"
)

// PullStatus mirrors the status values used by the PDP pull endpoint.
type PullStatus string

const (
	PullStatusPending    PullStatus = "pending"
	PullStatusInProgress PullStatus = "inProgress"
	PullStatusRetrying   PullStatus = "retrying"
	PullStatusComplete   PullStatus = "complete"
	PullStatusFailed     PullStatus = "failed"
)

// MaxPullPieces limits the number of distinct (PieceCIDv1, raw size) pairs
// in a single pull request.
const MaxPullPieces = 108

// ErrPullFailed reports an incomplete terminal result from [Client.PullPieces]
// or an overall "failed" status from [Client.WaitForPullComplete].
var ErrPullFailed = errors.New("pdp: pull failed")

// PullPieceInput is one entry in a pull request.
type PullPieceInput struct {
	// PieceCID is the piece to pull: a PieceCIDv2 whose raw size is between
	// chain.MinUploadSize and chain.MaxUploadSize.
	PieceCID cid.Cid
	// SourceURL is the retrieval URL on the source SP. An authorized pull
	// requires an HTTPS /download/{pieceCid} URL for every piece.
	SourceURL string
}

// PullRequest describes a pull from one or more sources. To resume a saved
// request, decode it into a fresh PullRequest and use a client bound to the
// original provider. Keep the same ExtraData, piece CIDs and source URLs.
type PullRequest struct {
	// RecordKeeper is the record-keeper contract address (e.g. FWSS). The
	// pull request body always carries it, even when reusing an existing dataset.
	RecordKeeper common.Address
	// ExtraData is caller-provided EIP-712 signed data encoded as the provider expects.
	ExtraData []byte
	// DataSetID is the target dataset. Nil means create a new dataset.
	DataSetID *types.BigInt
	// Pieces are the pieces to pull with their source URLs.
	Pieces []PullPieceInput
	// ReadMode declares the destination's policy for local validation only.
	// The zero value uses recognized FWSS creation metadata when available.
	// Otherwise the policy stays unknown and the client skips the version
	// check. Set it explicitly for an existing restricted data set.
	ReadMode ReadMode `json:",omitempty"`
	// FailOnQueueFull makes WaitForPullComplete return ErrPullQueueFull
	// immediately instead of waiting for the provider's retry delay.
	FailOnQueueFull bool `json:",omitempty"`
	// AuthorizationRequired must be set before saving a request for restricted
	// sources. Use [Client.PullPiecesWithAuthorization] or
	// [Client.WaitForPullCompleteWithAuthorization] for these requests.
	// Leave false for public sources, even for a restricted destination.
	AuthorizationRequired bool `json:",omitempty"`
}

// PullPieceStatus is the per-piece status returned by POST /pdp/piece/pull.
type PullPieceStatus struct {
	PieceCID string     `json:"pieceCid"`
	Status   PullStatus `json:"status"`
}

// PullResult is what the server returns from POST /pdp/piece/pull.
type PullResult struct {
	Status PullStatus        `json:"status"`
	Pieces []PullPieceStatus `json:"pieces"`
}

// pullPiecesWire is the JSON body sent to POST /pdp/piece/pull.
type pullPiecesWire struct {
	ExtraData    string              `json:"extraData"`
	RecordKeeper string              `json:"recordKeeper,omitempty"`
	DataSetID    *json.Number        `json:"dataSetId,omitempty"`
	Pieces       []pullPieceWireItem `json:"pieces"`
}

type pullPieceWireItem struct {
	PieceCid  string `json:"pieceCid"`
	SourceURL string `json:"sourceUrl"`
}

// PullPieces calls POST /pdp/piece/pull to request that this SP pull the
// given pieces from public source URLs. It returns [ErrAuthorization] if
// [PullRequest.AuthorizationRequired] is set.
//
// Repeating an accepted request with the same ExtraData returns its status.
// Transient failures are retried. When the provider's pull queue is full,
// the error matches ErrPullQueueFull and is returned without retrying.
// Send the same request again after the wrapped *HTTPError's RetryAfter.
//
// Requests exceeding MaxPullPieces or MaxAddPiecesMessageSize are rejected
// before submission. Legacy data sets also have a MaxLegacyAddPiecesBatchSize
// count limit when WithLegacyPieceStorageIDLimit configures their cutoff.
//
// Invalid or unrequested entries cause [ErrInvalidStatus] with a nil result.
// If the entries are valid but a terminal response omits a requested piece,
// the error matches both [ErrInvalidStatus] and [ErrPullFailed]. The result
// retains the reported entries and is nil when there are none.
func (c *Client) PullPieces(ctx context.Context, req PullRequest) (*PullResult, error) {
	return c.pullPieces(ctx, req, nil)
}

// PullPiecesWithAuthorization is [Client.PullPieces] for restricted sources.
// It returns [ErrAuthorization] if [PullRequest.AuthorizationRequired] is
// false or authorize is nil. Before each attempt, authorize must approve
// the receiving endpoint and all sources with one header. A new header
// cannot replace the grant stored for an accepted pull.
func (c *Client) PullPiecesWithAuthorization(ctx context.Context, req PullRequest, authorize AuthorizeFunc) (*PullResult, error) {
	if authorize == nil {
		return nil, ErrAuthorization
	}
	return c.pullPieces(ctx, req, authorize)
}

func (c *Client) pullPieces(ctx context.Context, req PullRequest, authorize AuthorizeFunc) (*PullResult, error) {
	ctx, check, delivery := uploadcheck.SplitPull(ctx)
	pull, err := c.preparePull(ctx, check, req, authorize)
	if err != nil {
		return nil, err
	}
	pull.delivery = delivery
	return c.postPull(ctx, pull)
}

// A wait may outlive the caller's initial authorization. Freeze the body and
// its corresponding sources together and retain acceptance only in this wait.
type pullOperation struct {
	body       []byte
	requested  map[cid.Cid]bool
	authorize  AuthorizeFunc
	restricted bool
	pieces     []PullPieceInput
	accepted   string
	delivery   *uploadcheck.Pull
}

func (r PullRequest) targetReadMode() (ReadMode, error) {
	mode := r.ReadMode
	if mode != "" && mode != ReadPublic && mode != ReadRestricted {
		return "", fmt.Errorf("%w: invalid destination read mode", ErrAuthorization)
	}
	if r.DataSetID == nil {
		signed, err := creationReadMode(r.ExtraData, mode == "" && !r.AuthorizationRequired)
		if err != nil {
			return "", err
		}
		if signed != "" {
			if mode != "" && mode != signed {
				return "", fmt.Errorf("%w: destination read mode conflicts with extraData", ErrAuthorization)
			}
			mode = signed
		}
	}
	if mode == ReadPublic && r.AuthorizationRequired {
		return "", fmt.Errorf("%w: authorized sources require a restricted destination", ErrAuthorization)
	}
	return mode, nil
}

func (c *Client) preparePull(ctx context.Context, check *uploadcheck.Scope, req PullRequest, authorize AuthorizeFunc) (*pullOperation, error) {
	if req.AuthorizationRequired != (authorize != nil) {
		return nil, ErrAuthorization
	}
	if err := c.validateLegacyAddPiecesBatch("pdp.PullPieces", req.DataSetID, len(req.Pieces)); err != nil {
		return nil, err
	}
	if err := validateAddPiecesBatch("pdp.PullPieces", len(req.Pieces)); err != nil {
		return nil, err
	}
	if len(req.ExtraData) == 0 {
		return nil, errors.New("pdp.PullPieces: empty extraData")
	}

	if req.RecordKeeper == (common.Address{}) {
		return nil, errors.New("pdp.PullPieces: recordKeeper is required")
	}

	mode, err := req.targetReadMode()
	if err != nil {
		return nil, fmt.Errorf("pdp.PullPieces: %w", err)
	}
	wire := pullPiecesWire{
		ExtraData:    "0x" + hex.EncodeToString(req.ExtraData),
		RecordKeeper: req.RecordKeeper.Hex(),
		Pieces:       make([]pullPieceWireItem, 0, len(req.Pieces)),
	}
	addPieces := make([]AddPieceInput, 0, len(req.Pieces))

	if req.DataSetID != nil {
		if req.DataSetID.IsZero() {
			return nil, errors.New("pdp.PullPieces: zero dataSetID")
		}
		ds := json.Number(req.DataSetID.String())
		wire.DataSetID = &ds
	}

	// A validated PieceCIDv2 identifies both the commitment and its raw size.
	requested := make(map[cid.Cid]bool, min(len(req.Pieces), MaxPullPieces))
	for i, p := range req.Pieces {
		if _, err := uploadPieceSize("pdp.PullPieces", i, p.PieceCID); err != nil {
			return nil, err
		}
		requested[p.PieceCID] = false
		if len(requested) > MaxPullPieces {
			return nil, fmt.Errorf("pdp.PullPieces: %w: max %d distinct pieces", ErrTooManyPieces, MaxPullPieces)
		}
		if p.SourceURL == "" {
			return nil, errors.New("pdp.PullPieces: empty sourceURL in input")
		}
		if req.AuthorizationRequired {
			if err := ValidateRestrictedURL(p.SourceURL, p.PieceCID); err != nil {
				return nil, fmt.Errorf("pdp.PullPieces: invalid source for piece %d: %w", i, err)
			}
		} else if mode != "" {
			u, err := url.Parse(p.SourceURL)
			if err != nil || u.User != nil || (mode == ReadRestricted && (u.Scheme != "https" || u.Hostname() == "")) {
				return nil, fmt.Errorf("pdp.PullPieces: invalid source for piece %d: %w", i, ErrAuthorization)
			}
		}
		wire.Pieces = append(wire.Pieces, pullPieceWireItem{
			PieceCid:  p.PieceCID.String(),
			SourceURL: p.SourceURL,
		})
		addPieces = append(addPieces, AddPieceInput{PieceCID: p.PieceCID})
	}
	if err := validateAddPiecesMessageSize("pdp.PullPieces", addPieces, req.ExtraData); err != nil {
		return nil, err
	}

	body, err := json.Marshal(wire)
	if err != nil {
		return nil, fmt.Errorf("pdp.PullPieces: marshal: %w", err)
	}
	pull := &pullOperation{body: body, requested: requested, authorize: authorize, restricted: mode == ReadRestricted}
	if req.AuthorizationRequired {
		if !secureEndpoint(c.baseURL) {
			return nil, ErrAuthorization
		}
		pull.pieces = slices.Clone(req.Pieces)
	}
	if pull.restricted {
		if err := c.requireRestrictedSupport(ctx, check); err != nil {
			return nil, err
		}
	}
	return pull, nil
}

func parsePullResult(body []byte, requested map[cid.Cid]bool) (*PullResult, error) {
	const op = "pdp.PullPieces"
	var result PullResult
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("%s: %w: decode response: %w", op, ErrInvalidStatus, boundedJSONError(err))
	}
	priority := []PullStatus{PullStatusFailed, PullStatusComplete, PullStatusPending, PullStatusInProgress, PullStatusRetrying}
	overall := slices.Index(priority, result.Status)
	if overall < 0 {
		return nil, invalidStatusf(op, `unknown overall status "%s"`, providerErrorText(string(result.Status)))
	}
	terminal := result.Status == PullStatusComplete || result.Status == PullStatusFailed
	if len(result.Pieces) == 0 {
		switch {
		case terminal:
			return nil, fmt.Errorf("%s: %w: %w: no piece statuses", op, ErrInvalidStatus, ErrPullFailed)
		case result.Status == PullStatusPending:
			return &result, nil
		default:
			return nil, invalidStatusf(op, "no piece statuses for %q", result.Status)
		}
	}

	missing := len(requested)
	highest := -1
	for i, item := range result.Pieces {
		rank := slices.Index(priority, item.Status)
		if rank < 0 {
			return nil, invalidStatusf(op, `piece %d has unknown status "%s"`, i, providerErrorText(string(item.Status)))
		}
		pieceCID, err := cid.Parse(item.PieceCID)
		if err != nil {
			return nil, fmt.Errorf("%s: %w: piece %d CID: %w", op, ErrInvalidStatus, i, err)
		}
		if _, err := piece.ParseV2(pieceCID); err != nil {
			return nil, fmt.Errorf("%s: %w: piece %d CID: %w", op, ErrInvalidStatus, i, err)
		}
		reported, ok := requested[pieceCID]
		if !ok {
			return nil, invalidStatusf(op, "piece %d was not requested", i)
		}
		if !reported {
			requested[pieceCID] = true
			missing--
		}
		highest = max(highest, rank)
	}

	if missing > 0 {
		if terminal {
			return &result, fmt.Errorf("%s: %w: %w: missing requested piece", op, ErrInvalidStatus, ErrPullFailed)
		}
		// An unreported piece can raise the overall priority.
		if overall > highest {
			return &result, nil
		}
	}
	if overall != highest {
		return nil, invalidStatusf(op, "overall status %q does not match piece statuses (%q)", result.Status, priority[highest])
	}
	return &result, nil
}

// postPull sends one pull request and retries transient failures. A full pull
// queue is returned at once as ErrPullQueueFull so the caller decides when to
// send it again.
func (c *Client) postPull(ctx context.Context, pull *pullOperation) (*PullResult, error) {
	const path = "pdp/piece/pull"
	u, err := c.resolve(path)
	if err != nil {
		return nil, fmt.Errorf("pdp: resolve %s: %w", path, err)
	}
	client := c.httpClient
	if pull.restricted || pull.authorize != nil {
		client = withoutRedirects(client)
	}
	_, body, err := c.doRetryableWithExecutor(ctx, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(pull.body))
		if err != nil {
			return nil, fmt.Errorf("pdp: build POST %s: %w", path, err)
		}
		req.Header.Set("Content-Type", "application/json")
		if pull.authorize != nil {
			header := pull.accepted
			if header == "" {
				header, err = pull.authorize.header(req, AuthorizePull, pull.pieces)
				if err != nil {
					return nil, err
				}
			}
			req.Header.Set("Authorization", header)
		}
		return req, nil
	}, func(req *http.Request) (*http.Response, []byte, error) {
		accepted := []int{http.StatusOK, http.StatusCreated, http.StatusAccepted}
		pull.delivery.Sending()
		resp, body, err := c.doWithClient(client, req, accepted...)
		if resp != nil && slices.Contains(accepted, resp.StatusCode) {
			pull.accepted = req.Header.Get("Authorization")
		}
		if err != nil && resp != nil && resp.StatusCode == http.StatusTooManyRequests {
			// The status and Retry-After arrive before the body, so a body
			// read failure still reports a full queue.
			if _, ok := errors.AsType[*HTTPError](err); !ok {
				err = errors.Join(newHTTPError(req, resp, body), err)
			}
			err = fmt.Errorf("pdp.PullPieces: %w: %w", ErrPullQueueFull, err)
		}
		return resp, body, err
	})
	if err != nil {
		return nil, err
	}
	result, err := parsePullResult(body, maps.Clone(pull.requested))
	if err != nil && pull.authorize != nil {
		// A malformed response may echo the credential in any field.
		if errors.Is(err, ErrPullFailed) {
			return result, fmt.Errorf("pdp.PullPieces: %w: %w", ErrInvalidStatus, ErrPullFailed)
		}
		return nil, ErrInvalidStatus
	}
	return result, err
}

const (
	// defaultPullQueueFullDelay applies when a full pull queue gives no
	// usable Retry-After.
	defaultPullQueueFullDelay = time.Minute
	// minPullQueueFullDelay is the shortest Retry-After honored, so a malformed
	// header cannot turn the wait into back-to-back requests.
	minPullQueueFullDelay = time.Second
	// maxPullQueueFullDelay bounds the provider's Retry-After so one response
	// cannot stall a wait that has no deadline.
	maxPullQueueFullDelay = 5 * time.Minute
)

// pullQueueFullDelay returns how long to wait before resending a pull that the
// provider declined because its queue was full.
func pullQueueFullDelay(err error) time.Duration {
	httpErr, ok := errors.AsType[*HTTPError](err)
	if !ok || httpErr.RetryAfter < minPullQueueFullDelay {
		return defaultPullQueueFullDelay
	}
	return min(httpErr.RetryAfter, maxPullQueueFullDelay)
}

// WaitForPullComplete polls [Client.PullPieces] until the overall pull status is
// "complete" or "failed". A valid failed status returns the result and
// [ErrPullFailed]. Check for a non-nil result before inspecting individual
// statuses when [Client.PullPieces] reports missing pieces.
// When the provider's pull queue is full, it waits for Retry-After (one
// minute when absent or under a second, at most five minutes) and sends
// the request again until ctx ends, unless FailOnQueueFull is set.
// An overall "complete" result can contain failed pieces when another piece
// completed; callers requiring every piece must inspect the per-piece statuses.
//
// onStatus is invoked after each valid poll (may be nil). A zero pollInterval
// defaults to 4 seconds.
func (c *Client) WaitForPullComplete(
	ctx context.Context,
	req PullRequest,
	pollInterval time.Duration,
	onStatus func(*PullResult),
) (*PullResult, error) {
	return c.waitForPullComplete(ctx, req, pollInterval, onStatus, nil)
}

// WaitForPullCompleteWithAuthorization is [Client.WaitForPullComplete] for
// restricted sources. It uses the same authorization requirements as
// [Client.PullPiecesWithAuthorization]. Each attempt before acceptance calls
// authorize again. Subsequent polls in the same wait reuse the accepted header.
func (c *Client) WaitForPullCompleteWithAuthorization(
	ctx context.Context,
	req PullRequest,
	pollInterval time.Duration,
	onStatus func(*PullResult),
	authorize AuthorizeFunc,
) (*PullResult, error) {
	if authorize == nil {
		return nil, ErrAuthorization
	}
	return c.waitForPullComplete(ctx, req, pollInterval, onStatus, authorize)
}

func (c *Client) waitForPullComplete(
	ctx context.Context,
	req PullRequest,
	pollInterval time.Duration,
	onStatus func(*PullResult),
	authorize AuthorizeFunc,
) (*PullResult, error) {
	ctx, check, delivery := uploadcheck.SplitPull(ctx)
	pull, err := c.preparePull(ctx, check, req, authorize)
	if err != nil {
		return nil, err
	}
	pull.delivery = delivery
	if pollInterval <= 0 {
		pollInterval = 4 * time.Second
	}

	for {
		res, err := c.postPull(ctx, pull)
		if errors.Is(err, ErrPullQueueFull) && !req.FailOnQueueFull && !errors.Is(err, ErrAuthorization) {
			delayFn := c.pullQueueFullDelayFn
			if delayFn == nil {
				delayFn = pullQueueFullDelay
			}
			delay := delayFn(err)
			if c.logger != nil {
				c.logger.Debug("pdp pull queue full", "wait", delay)
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(delay):
			}
			continue
		}
		if err != nil {
			return res, err
		}

		if onStatus != nil {
			onStatus(res)
		}

		switch res.Status {
		case PullStatusComplete:
			return res, nil
		case PullStatusFailed:
			return res, ErrPullFailed
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}
