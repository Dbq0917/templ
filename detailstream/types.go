package detailstream

import (
	"context"
	"errors"
	"io"
	"time"
	"unicode"

	"github.com/a-h/templ"
)

const (
	// SchemaVersion is the checkpoint format understood by this package.
	SchemaVersion = 1

	// DefaultPageTimeout bounds one complete render attempt.
	DefaultPageTimeout = 10 * time.Second

	// DefaultMaxActive limits concurrent streaming render handles.
	DefaultMaxActive = 8

	// checkpointPersistTimeout bounds the final checkpoint write after a request
	// context has already been canceled.
	checkpointPersistTimeout = 2 * time.Second
)

// State describes the durable conclusion for a product page.
type State string

const (
	// StateRunning means an attempt has created a checkpoint and may still be active.
	StateRunning State = "running"
	// StateComplete means every block and the final page document are durable.
	StateComplete State = "complete"
	// StateIncomplete means the latest attempt stopped before a complete page.
	StateIncomplete State = "incomplete"
)

// Reason explains why a checkpoint is incomplete.
type Reason string

const (
	ReasonDisconnect  Reason = "disconnect"
	ReasonTimeout     Reason = "timeout"
	ReasonRenderError Reason = "render_error"
	ReasonRestart     Reason = "restart"
	ReasonStoreError  Reason = "store_error"
)

var (
	// ErrNotFound indicates that no checkpoint exists for the product.
	ErrNotFound = errors.New("detailstream: checkpoint not found")
	// ErrCorruptCheckpoint indicates that a persisted checkpoint cannot be decoded.
	ErrCorruptCheckpoint = errors.New("detailstream: corrupt checkpoint")
	// ErrStoreClosed indicates that the store has been closed.
	ErrStoreClosed = errors.New("detailstream: store is closed")
	// ErrInvalidProductID indicates that a product identifier contains unsafe characters.
	ErrInvalidProductID = errors.New("detailstream: invalid product identifier")
)

// Block is one independently rendered page section.
type Block struct {
	ID        string
	Title     string
	Component templ.Component
}

// NewBlock creates a Block from a render function.
func NewBlock(id, title string, render func(context.Context, io.Writer) error) Block {
	return Block{
		ID:        id,
		Title:     title,
		Component: templ.ComponentFunc(render),
	}
}

func (b Block) validate() error {
	if b.ID == "" {
		return errors.New("detailstream: block ID is required")
	}
	if b.Title == "" {
		return errors.New("detailstream: block title is required")
	}
	if b.Component == nil {
		return errors.New("detailstream: block component is required")
	}
	return nil
}

// BlockRecord is the durable output of one completed block.
type BlockRecord struct {
	Index      int       `json:"index"`
	ID         string    `json:"id"`
	Title      string    `json:"title"`
	HTML       string    `json:"html"`
	RenderedAt time.Time `json:"rendered_at"`
}

// Checkpoint is the shared conclusion for one product page.
type Checkpoint struct {
	SchemaVersion int           `json:"schema_version"`
	ProductID     string        `json:"product_id"`
	TotalBlocks   int           `json:"total_blocks"`
	NextIndex     int           `json:"next_index"`
	State         State         `json:"state"`
	Reason        Reason        `json:"reason,omitempty"`
	Blocks        []BlockRecord `json:"blocks"`
	Revision      uint64        `json:"revision"`
	InstanceID    string        `json:"instance_id"`
	CreatedAt     time.Time     `json:"created_at"`
	UpdatedAt     time.Time     `json:"updated_at"`
	DeadlineAt    *time.Time    `json:"deadline_at,omitempty"`
	CompleteHTML  string        `json:"complete_html,omitempty"`
	Message       string        `json:"message,omitempty"`
}

// Clone returns an independent copy of the checkpoint.
func (c *Checkpoint) Clone() *Checkpoint {
	if c == nil {
		return nil
	}
	clone := *c
	clone.Blocks = append([]BlockRecord(nil), c.Blocks...)
	if c.DeadlineAt != nil {
		deadline := *c.DeadlineAt
		clone.DeadlineAt = &deadline
	}
	return &clone
}

// CompletedBlocks returns the number of durable blocks.
func (c *Checkpoint) CompletedBlocks() int {
	if c == nil {
		return 0
	}
	return len(c.Blocks)
}

// ValidProductID reports whether id is safe to use in a path and file name.
func ValidProductID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for _, r := range id {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '.' || r == '_' || r == '-' {
			continue
		}
		return false
	}
	return true
}

// Store persists checkpoints shared by all service instances.
type Store interface {
	Load(ctx context.Context, productID string) (*Checkpoint, error)
	Save(ctx context.Context, checkpoint *Checkpoint) error
}
