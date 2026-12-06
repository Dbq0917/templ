package detailstream

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// FileStore persists one JSON checkpoint per product in a shared directory.
//
// Writes use a temporary file and atomic rename, so another instance never
// observes a partially written checkpoint. Multiple local processes can share
// the same directory to demonstrate or run a small multi-instance deployment.
// For separate machines, implement Store over Redis, PostgreSQL, or another
// shared database.
type FileStore struct {
	dir string
}

// NewFileStore creates dir and returns a file-backed store.
func NewFileStore(dir string) (*FileStore, error) {
	if dir == "" {
		return nil, fmt.Errorf("detailstream: store directory is required")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create checkpoint directory: %w", err)
	}
	return &FileStore{dir: dir}, nil
}

// Dir returns the checkpoint directory.
func (s *FileStore) Dir() string {
	return s.dir
}

func (s *FileStore) path(productID string) string {
	return filepath.Join(s.dir, checkpointFileName(productID)+".json")
}

func checkpointFileName(productID string) string {
	if ValidProductID(productID) {
		return productID
	}
	sum := sha256.Sum256([]byte(productID))
	return "product-" + hex.EncodeToString(sum[:])
}

// Load reads the checkpoint for productID.
func (s *FileStore) Load(ctx context.Context, productID string) (*Checkpoint, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(s.path(productID))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("read checkpoint: %w", err)
	}
	var cp Checkpoint
	if err := json.Unmarshal(data, &cp); err != nil {
		return nil, fmt.Errorf("%w for %q: %v", ErrCorruptCheckpoint, productID, err)
	}
	return cp.Clone(), nil
}

// Save atomically replaces the checkpoint for productID.
func (s *FileStore) Save(ctx context.Context, checkpoint *Checkpoint) error {
	if checkpoint == nil || !ValidProductID(checkpoint.ProductID) {
		return ErrInvalidProductID
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return fmt.Errorf("create checkpoint directory: %w", err)
	}

	data, err := json.MarshalIndent(checkpoint, "", "  ")
	if err != nil {
		return fmt.Errorf("encode checkpoint: %w", err)
	}

	tmp, err := os.CreateTemp(s.dir, ".checkpoint-*.tmp")
	if err != nil {
		return fmt.Errorf("create temporary checkpoint: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("set checkpoint permissions: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write checkpoint: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync checkpoint: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close checkpoint: %w", err)
	}
	if err := os.Rename(tmpName, s.path(checkpoint.ProductID)); err != nil {
		return fmt.Errorf("replace checkpoint: %w", err)
	}
	cleanup = false
	return nil
}
