package detailstream

import (
	"context"
	"sync"
)

// Pool limits the number of active streaming render handles.
type Pool struct {
	slots chan struct{}
}

// NewPool creates a pool with capacity max. A non-positive value uses
// DefaultMaxActive.
func NewPool(max int) *Pool {
	if max <= 0 {
		max = DefaultMaxActive
	}
	return &Pool{slots: make(chan struct{}, max)}
}

// Acquire waits for a render handle or until ctx is canceled.
func (p *Pool) Acquire(ctx context.Context) (*Handle, error) {
	if p == nil {
		p = NewPool(DefaultMaxActive)
	}
	select {
	case p.slots <- struct{}{}:
		return &Handle{pool: p}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Active returns the number of currently held handles.
func (p *Pool) Active() int {
	if p == nil {
		return 0
	}
	return len(p.slots)
}

// Capacity returns the maximum number of handles.
func (p *Pool) Capacity() int {
	if p == nil {
		return DefaultMaxActive
	}
	return cap(p.slots)
}

// Handle is a leased render slot. Release is safe to call more than once.
type Handle struct {
	pool *Pool
	once sync.Once
}

// Release returns the handle to the pool.
func (h *Handle) Release() {
	if h == nil || h.pool == nil {
		return
	}
	h.once.Do(func() {
		<-h.pool.slots
	})
}
