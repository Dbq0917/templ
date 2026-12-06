package pagearchive

import (
	"errors"
	"time"
)

// SchemaVersion is the on-disk format of the rebuilt two-layer archive.
// The previous generation stored every page in one monolithic file
// (LegacyFormatMagic); that format is only accepted by the importer.
const SchemaVersion = 2

// LegacyFormatMagic prefixes the early single-file archive that held all
// pages. The importer recognizes this marker together with a JSON array of
// page records.
const LegacyFormatMagic = "PAGEARCHIVE-LEGACY-V1\n"

const (
	// DefaultMaxEntries is the default ceiling on canonical archived pages.
	// Operators with a large article catalog should raise it explicitly; the
	// cap exists so the archive cannot grow without bound.
	DefaultMaxEntries = 10000

	// DefaultWorkers bounds concurrent preheat assembly so a batch cannot
	// saturate every CPU at once.
	DefaultWorkers = 4

	// maxWorkers keeps a misconfigured worker count from spawning an unbounded
	// pool.
	maxWorkers = 64
)

var (
	// ErrNotFound means no committed page exists for the requested address.
	ErrNotFound = errors.New("pagearchive: no archived page for URL")
	// ErrCorrupt means a committed record failed decoding or checksum
	// verification.
	ErrCorrupt = errors.New("pagearchive: archived page record is corrupt")
	// ErrInvalidURL means an article address is empty or not an absolute URL.
	ErrInvalidURL = errors.New("pagearchive: invalid article URL")
	// ErrInvalidPage means a rendered page is missing its address or body.
	ErrInvalidPage = errors.New("pagearchive: rendered page is incomplete")
	// ErrClosed means the Archive has been closed.
	ErrClosed = errors.New("pagearchive: archive is closed")
	// ErrRendererUnavailable means no RenderFunc was configured for a miss.
	ErrRendererUnavailable = errors.New("pagearchive: no renderer configured")
	// ErrLegacyFormat means an imported legacy archive cannot be decoded.
	ErrLegacyFormat = errors.New("pagearchive: unrecognized legacy archive format")
)

// ServeSource records which layer answered an Ensure call.
type ServeSource string

const (
	// ServeWarm means the page came from the in-memory warm cache.
	ServeWarm ServeSource = "warm"
	// ServeBase means the page came from the durable base archive.
	ServeBase ServeSource = "base"
	// ServeRendered means the page was assembled on this call and committed.
	ServeRendered ServeSource = "rendered"
	// ServeMerged means this machine assembled the page but the shared base
	// already held the same canonical copy, so the duplicate was merged.
	ServeMerged ServeSource = "merged"
)

// PublishOutcome describes what a commit did to the base archive.
type PublishOutcome string

const (
	// OutcomeNew is a brand new canonical page.
	OutcomeNew PublishOutcome = "new"
	// OutcomeUpdated is an existing URL whose content changed.
	OutcomeUpdated PublishOutcome = "updated"
	// OutcomeMerged is a duplicate of an already committed identical page.
	OutcomeMerged PublishOutcome = "merged"
)

// Page is one fully assembled article page handed to the archive. HTML must be
// the complete document, not a fragment.
type Page struct {
	// URL is the article address. It is normalized to the canonical archive key.
	URL string
	// Title is the article title used by indexes and the queue view.
	Title string
	// HTML is the complete full-page document.
	HTML string
	// RenderedAt is the assembly time; zero is filled with the commit time.
	RenderedAt time.Time
	// InstanceID identifies the machine that assembled the page.
	InstanceID string
}

// Snapshot is the durable record stored in the base layer. Every committed
// snapshot is complete and carries a checksum of its HTML body.
type Snapshot struct {
	SchemaVersion int       `json:"schema_version"`
	Key           string    `json:"key"`
	URL           string    `json:"url"`
	Title         string    `json:"title,omitempty"`
	HTML          string    `json:"html"`
	SHA256        string    `json:"sha256"`
	Bytes         int       `json:"bytes"`
	Complete      bool      `json:"complete"`
	ArrivalSeq    uint64    `json:"arrival_seq"`
	Revision      uint64    `json:"revision"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
	RenderedAt    time.Time `json:"rendered_at,omitempty"`
	InstanceID    string    `json:"instance_id,omitempty"`
}

// Clone returns an independent copy of the snapshot. The HTML string is
// immutable in practice, but the value struct is copied so callers cannot
// mutate stored metadata through a returned pointer.
func (s *Snapshot) Clone() *Snapshot {
	if s == nil {
		return nil
	}
	clone := *s
	return &clone
}

// IndexEntry is one canonical page in the persisted base index.
type IndexEntry struct {
	Key        string    `json:"key"`
	URL        string    `json:"url"`
	Title      string    `json:"title,omitempty"`
	File       string    `json:"file"`
	SHA256     string    `json:"sha256"`
	Bytes      int       `json:"bytes"`
	Seq        uint64    `json:"seq"`
	Revision   uint64    `json:"revision"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
	InstanceID string    `json:"instance_id,omitempty"`
}

// Index is the durable directory of canonical pages. Seq is a monotonic
// arrival order: smaller Seq means the page arrived earlier and is evicted
// first when the cap is reached.
type Index struct {
	SchemaVersion  int                    `json:"schema_version"`
	NextSeq        uint64                 `json:"next_seq"`
	Entries        map[string]*IndexEntry `json:"entries"`
	PublishedTotal int64                  `json:"published_total"`
	UpdatedTotal   int64                  `json:"updated_total"`
	MergedTotal    int64                  `json:"merged_total"`
	EvictedTotal   int64                  `json:"evicted_total"`
	UpdatedAt      time.Time              `json:"updated_at"`
}

// PublishResult reports a base-layer commit.
type PublishResult struct {
	Outcome  PublishOutcome
	Entry    *IndexEntry
	Snapshot *Snapshot
	Evicted  []*IndexEntry
}

// PruneReport describes one retention pass.
type PruneReport struct {
	Cap     int           `json:"cap"`
	Before  int           `json:"before"`
	After   int           `json:"after"`
	Removed []*IndexEntry `json:"removed"`
}

// ReconcileReport describes a startup/repair scan of the pages directory.
type ReconcileReport struct {
	Adopted  []string `json:"adopted"`
	Missing  []string `json:"missing"`
	Corrupt  []string `json:"corrupt"`
	TempLeft int      `json:"temp_left"`
}

// StoreStats is a point-in-time view of the durable base layer.
type StoreStats struct {
	Root           string    `json:"root"`
	Pages          int       `json:"pages"`
	Cap            int       `json:"cap"`
	NextSeq        uint64    `json:"next_seq"`
	PublishedTotal int64     `json:"published_total"`
	UpdatedTotal   int64     `json:"updated_total"`
	MergedTotal    int64     `json:"merged_total"`
	EvictedTotal   int64     `json:"evicted_total"`
	TempFiles      int       `json:"temp_files"`
	IndexUpdatedAt time.Time `json:"index_updated_at"`
}
