// Package uploadcheck carries a provider check between the storage and PDP
// layers of a single transfer.
package uploadcheck

import (
	"context"
	"net/url"
	"sync/atomic"
)

// Scope belongs to a private copy of one upload target.
type Scope struct {
	checked atomic.Pointer[url.URL]
}

type request struct {
	context.Context
	scope *Scope
}

// Request wraps only the immediate call into PDP. Split removes the wrapper
// before any application code, including the HTTP transport, receives ctx.
func (s *Scope) Request(ctx context.Context) context.Context {
	if s == nil {
		return ctx
	}
	return request{ctx, s}
}

func Split(ctx context.Context) (context.Context, *Scope) {
	if r, ok := ctx.(request); ok {
		return r.Context, r.scope
	}
	return ctx, nil
}

// Check uses the client's private endpoint pointer. Two clients for the
// same address may use different transports.
func (s *Scope) Check(ctx context.Context, endpoint *url.URL, probe func(context.Context) error) error {
	if s != nil && s.checked.Load() == endpoint {
		return ctx.Err()
	}
	if err := probe(ctx); err != nil {
		return err
	}
	if s != nil {
		s.checked.Store(endpoint)
	}
	return ctx.Err()
}
