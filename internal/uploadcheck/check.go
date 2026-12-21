// Package uploadcheck shares successful provider checks within one upload.
package uploadcheck

import (
	"context"
	"net/url"
	"sync"
)

type contextKey struct{}

type checks struct {
	mu sync.Mutex
	ok map[*url.URL]bool
}

// Begin creates a fresh scope even when the caller reuses a context.
func Begin(ctx context.Context) (context.Context, func()) {
	c := &checks{ok: make(map[*url.URL]bool)}
	return context.WithValue(ctx, contextKey{}, c), func() {
		c.mu.Lock()
		c.ok = nil
		c.mu.Unlock()
	}
}

// Check keys results by the client's private endpoint pointer. Two clients
// for the same URL may use different transports.
func Check(ctx context.Context, endpoint *url.URL, probe func(context.Context) error) error {
	c, _ := ctx.Value(contextKey{}).(*checks)
	if c == nil {
		return probe(ctx)
	}
	c.mu.Lock()
	ok := c.ok[endpoint]
	c.mu.Unlock()
	if ok {
		return ctx.Err()
	}
	if err := probe(ctx); err != nil {
		return err
	}
	c.mu.Lock()
	if c.ok != nil {
		c.ok[endpoint] = true
	}
	c.mu.Unlock()
	return ctx.Err()
}
