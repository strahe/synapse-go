package pdp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/ipfs/go-cid"

	"github.com/strahe/synapse-go/internal/redact"
)

// DownloadPiece calls GET /public/{pieceCid} and returns a streaming
// io.ReadCloser plus the Content-Length (-1 when unknown). The caller must
// close the reader when done.
//
// Downloads have no total HTTP timeout by default. A custom streaming client's
// Timeout and the caller's context both bound the download lifetime.
func (c *Client) DownloadPiece(ctx context.Context, pieceCID cid.Cid) (io.ReadCloser, int64, error) {
	if err := validatePieceCIDV2("pdp.DownloadPiece", pieceCID); err != nil {
		return nil, 0, err
	}

	u, err := c.resolve("public/" + pieceCID.String())
	if err != nil {
		return nil, 0, fmt.Errorf("pdp.DownloadPiece: resolve: %w", err)
	}
	return c.downloadPiece(ctx, u.String(), pieceCID, nil)
}

// DownloadPieceWithAuthorization retrieves a restricted piece from this
// provider's /download endpoint. The caller must close the returned reader.
func (c *Client) DownloadPieceWithAuthorization(ctx context.Context, pieceCID cid.Cid, authorize AuthorizeFunc) (io.ReadCloser, int64, error) {
	u, err := c.resolve("download/" + pieceCID.String())
	if err != nil {
		return nil, 0, fmt.Errorf("pdp.DownloadPieceWithAuthorization: resolve: %w", err)
	}
	return c.downloadRestricted(ctx, u.String(), pieceCID, authorize)
}

// DownloadPieceWithAuthorization fetches a restricted piece at an explicit
// provider URL. It never follows redirects. The caller must verify the stream
// against pieceCID and close it; the length is -1 if unknown.
func DownloadPieceWithAuthorization(ctx context.Context, client *http.Client, rawURL string, pieceCID cid.Cid, authorize AuthorizeFunc) (io.ReadCloser, int64, error) {
	if client == nil {
		return nil, 0, errors.New("pdp.DownloadPieceWithAuthorization: nil HTTP client")
	}
	c := Client{streamingHTTPClient: client, userAgent: DefaultUserAgent}
	return c.downloadRestricted(ctx, rawURL, pieceCID, authorize)
}

func (c *Client) downloadRestricted(ctx context.Context, rawURL string, pieceCID cid.Cid, authorize AuthorizeFunc) (io.ReadCloser, int64, error) {
	if authorize == nil {
		return nil, 0, ErrAuthorization
	}
	if err := ValidateRestrictedURL(rawURL, pieceCID); err != nil {
		return nil, 0, err
	}
	return c.downloadPiece(ctx, rawURL, pieceCID, authorize)
}

func (c *Client) downloadPiece(ctx context.Context, rawURL string, pieceCID cid.Cid, authorize AuthorizeFunc) (io.ReadCloser, int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("pdp.DownloadPiece: build request: %w", redact.URLError(err))
	}
	client := c.streamingHTTPClient
	if authorize != nil {
		header, err := authorize.header(req, AuthorizeDownload, []PullPieceInput{{PieceCID: pieceCID, SourceURL: req.URL.String()}})
		if err != nil {
			return nil, 0, err
		}
		req.Header.Set("Authorization", header)
		client = withoutRedirects(client)
	}

	if c.userAgent != "" {
		req.Header.Set("User-Agent", c.userAgent)
	}
	if c.logger != nil {
		c.logger.Debug("pdp request", "method", req.Method, "url", redact.URL(req.URL))
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("pdp: GET %s: %w", req.URL.Path, requestError(req, err))
	}

	if resp.StatusCode == http.StatusNotFound {
		_ = resp.Body.Close()
		return nil, 0, ErrPieceNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		_ = resp.Body.Close()
		return nil, 0, newHTTPError(req, resp, body)
	}

	return resp.Body, resp.ContentLength, nil
}
