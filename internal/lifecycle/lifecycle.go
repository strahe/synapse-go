// Package lifecycle tracks whether a [synapse.Client] has been closed so
// that services derived from it can refuse new work with a clear error
// rather than making RPC calls on a closed ethclient.
//
// Lifecycle is shared between the root Client and all of its services:
// Client.Close marks the Lifecycle closed; each service's public methods
// fail fast with ErrClosed while still being safe for concurrent use.
package lifecycle

import (
	"context"
	"errors"
	"sync"
)

// ErrClosed is returned from any service method called after the owning
// Client's Close has executed.
var ErrClosed = errors.New("synapse: client closed")

// Lifecycle is safe for concurrent use. The zero value is a usable,
// unclosed lifecycle. A nil receiver is treated as a permanently-open
// lifecycle so services used without a root Client (e.g. in tests) skip
// the closed check entirely.
type Lifecycle struct {
	init   sync.Once
	ctx    context.Context
	cancel context.CancelFunc
}

// New returns a fresh, unclosed Lifecycle.
func New() *Lifecycle { return &Lifecycle{} }

// CloseContext is canceled when the owner closes this lifecycle.
func (l *Lifecycle) CloseContext() context.Context {
	if l == nil {
		return context.Background()
	}
	l.init.Do(func() { l.ctx, l.cancel = context.WithCancel(context.Background()) })
	return l.ctx
}

// CheckClosed returns ErrClosed after the owning client closes.
func (l *Lifecycle) CheckClosed() error {
	if l.IsClosed() {
		return ErrClosed
	}
	return nil
}

// IsClosed reports whether Close has been called.
func (l *Lifecycle) IsClosed() bool { return l.CloseContext().Err() != nil }

// Close marks the lifecycle closed. Idempotent and nil-safe.
func (l *Lifecycle) Close() {
	if l != nil {
		l.CloseContext()
		l.cancel()
	}
}
