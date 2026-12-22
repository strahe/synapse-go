package pdp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/strahe/synapse-go/internal/redact"
	"github.com/strahe/synapse-go/internal/uploadcheck"
)

// ErrRestrictedUnsupported indicates an invalid restricted endpoint or an
// unsupported version response. HTTP failures retain their HTTPError.
var ErrRestrictedUnsupported = errors.New("pdp: restricted uploads require HTTPS and Curio 1.29.5 or later")

const maxVersionResponseBytes = 64

// Curio appends the network and a git build identifier with an ISO timestamp.
var curioVersion = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:\+[a-zA-Z0-9_.:-]+)*$`)

func supportsRestricted(version string) bool {
	matches := curioVersion.FindStringSubmatch(version)
	if matches == nil {
		return false
	}
	var parts [3]uint64
	for i := range parts {
		n, err := strconv.ParseUint(matches[i+1], 10, 32)
		if err != nil {
			return false
		}
		parts[i] = n
	}
	return slices.Compare(parts[:], []uint64{1, 29, 5}) >= 0
}

// CheckRestrictedSupport checks for Curio 1.29.5 or later over HTTPS.
// A successful check may be reused during the same upload.
func (c *Client) CheckRestrictedSupport(ctx context.Context) error {
	return c.requireRestrictedSupport(uploadcheck.Split(ctx))
}

func (c *Client) requireRestrictedSupport(ctx context.Context, check *uploadcheck.Scope) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !secureEndpoint(c.baseURL) {
		return ErrRestrictedUnsupported
	}
	return check.Check(ctx, c.baseURL, c.checkRestrictedSupport)
}

func (c *Client) checkRestrictedSupport(ctx context.Context) error {
	u, err := c.resolve("version")
	if err != nil {
		return err
	}
	client := withoutRedirects(c.httpClient)
	_, body, err := c.doRetryableWithExecutor(ctx, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", c.userAgent)
		return req, nil
	}, func(req *http.Request) (*http.Response, []byte, error) {
		resp, err := client.Do(req)
		if err != nil {
			return nil, nil, redact.URLError(err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			return resp, nil, newHTTPError(req, resp, nil)
		}
		b, err := io.ReadAll(io.LimitReader(resp.Body, maxVersionResponseBytes+1))
		return resp, b, err
	})
	if err != nil {
		return fmt.Errorf("pdp: get provider version: %w", err)
	}
	if len(body) > maxVersionResponseBytes || !supportsRestricted(strings.TrimSpace(string(body))) {
		return ErrRestrictedUnsupported
	}
	return ctx.Err()
}
