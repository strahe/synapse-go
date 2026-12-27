// Package uploadcheck carries per-transfer state between storage and PDP.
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
	pull  *Pull
}

// Request wraps only the immediate call into PDP. Split removes the wrapper
// before any application code, including the HTTP transport, receives ctx.
func (s *Scope) Request(ctx context.Context) context.Context {
	if s == nil {
		return ctx
	}
	if r, ok := ctx.(request); ok {
		r.scope = s
		return r
	}
	return request{Context: ctx, scope: s}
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

// Pull records one synchronous call, including all its retries and polls.
type Pull struct {
	onSend   func()
	observed bool
	sent     bool
}

func TrackPull(ctx context.Context, onSend func()) (context.Context, *Pull) {
	ctx, scope := Split(ctx)
	p := &Pull{onSend: onSend}
	return request{ctx, scope, p}, p
}

// PullRequest hands tracking to the next layer. A client that does not
// acknowledge it cannot establish that a failed pull was never sent.
func (s *Scope) PullRequest(ctx context.Context, p *Pull) context.Context {
	if p == nil {
		return s.Request(ctx)
	}
	p.observed = false
	return request{ctx, s, p}
}

func SplitPull(ctx context.Context) (context.Context, *Scope, *Pull) {
	r, ok := ctx.(request)
	if !ok {
		return ctx, nil, nil
	}
	if r.pull != nil {
		r.pull.observed = true
	}
	return r.Context, r.scope, r.pull
}

func (p *Pull) Sending() {
	if p == nil || p.sent {
		return
	}
	p.sent = true
	if p.onSend != nil {
		p.onSend()
	}
}

// Finish reports whether the authorization may have reached the provider.
// A client without request tracking cannot rule out delivery.
func (p *Pull) Finish() bool {
	if p == nil {
		return false
	}
	if !p.observed {
		p.Sending()
	}
	return p.sent
}
