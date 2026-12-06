package detailstream

import (
	"context"
	"sync"
)

// MemoryStore keeps checkpoints in one process. It is useful for tests and
// single-instance deployments.
type MemoryStore struct {
	mu          sync.RWMutex
	checkpoints map[string]*Checkpoint
	closed      bool
}

// NewMemoryStore creates an empty in-memory store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{checkpoints: make(map[string]*Checkpoint)}
}

// Load returns a clone of the stored checkpoint.
func (s *MemoryStore) Load(_ context.Context, productID string) (*Checkpoint, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return nil, ErrStoreClosed
	}
	cp, ok := s.checkpoints[productID]
	if !ok {
		return nil, ErrNotFound
	}
	return cp.Clone(), nil
}

// Save stores a clone of checkpoint.
func (s *MemoryStore) Save(_ context.Context, checkpoint *Checkpoint) error {
	if checkpoint == nil {
		return ErrInvalidProductID
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrStoreClosed
	}
	s.checkpoints[checkpoint.ProductID] = checkpoint.Clone()
	return nil
}

// Close marks the store closed.
func (s *MemoryStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return nil
}
