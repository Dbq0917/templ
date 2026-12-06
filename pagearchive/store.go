package pagearchive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// StoreConfig configures the durable base archive layer.
type StoreConfig struct {
	// Root is the archive directory. All machines of one deployment should
	// mount the same shared directory (or use a shared filesystem) so their
	// commits converge on one base copy.
	Root string
	// MaxEntries is the ceiling on canonical pages. Zero or negative uses
	// DefaultMaxEntries. Once the count exceeds the ceiling, the oldest
	// arrivals are evicted first.
	MaxEntries int
	// Now overrides the clock (tests).
	Now func() time.Time
}

// BaseStore is layer two: the durable "base copy" (底本). It stores one
// complete, checksummed record per canonical article URL plus a persisted
// arrival-order index.
type BaseStore struct {
	root       string
	pagesDir   string
	indexPath  string
	lockPath   string
	maxEntries int
	now        func() time.Time
}

// NewBaseStore creates the archive layout and returns the store.
func NewBaseStore(cfg StoreConfig) (*BaseStore, error) {
	if strings.TrimSpace(cfg.Root) == "" {
		return nil, errors.New("pagearchive: store root is required")
	}
	root := cfg.Root
	if err := os.MkdirAll(filepath.Join(root, "pages"), 0o755); err != nil {
		return nil, fmt.Errorf("create archive root: %w", err)
	}
	maxEntries := cfg.MaxEntries
	if maxEntries <= 0 {
		maxEntries = DefaultMaxEntries
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &BaseStore{
		root:       root,
		pagesDir:   filepath.Join(root, "pages"),
		indexPath:  filepath.Join(root, "index.json"),
		lockPath:   filepath.Join(root, "archive.lock"),
		maxEntries: maxEntries,
		now:        now,
	}, nil
}

// Root returns the archive root directory.
func (s *BaseStore) Root() string { return s.root }

// MaxEntries returns the configured page ceiling.
func (s *BaseStore) MaxEntries() int { return s.maxEntries }

func (s *BaseStore) withLock(fn func() error) error {
	lock, err := acquireFileLock(s.lockPath)
	if err != nil {
		return err
	}
	defer func() { _ = lock.release() }()
	return fn()
}

func newIndex() *Index {
	return &Index{SchemaVersion: SchemaVersion, Entries: map[string]*IndexEntry{}}
}

func (s *BaseStore) loadIndexLocked() (*Index, error) {
	data, err := os.ReadFile(s.indexPath)
	if err != nil {
		if os.IsNotExist(err) {
			return newIndex(), nil
		}
		return nil, fmt.Errorf("read archive index: %w", err)
	}
	var idx Index
	if err := json.Unmarshal(data, &idx); err != nil {
		return nil, fmt.Errorf("%w: index.json: %v", ErrCorrupt, err)
	}
	if idx.Entries == nil {
		idx.Entries = map[string]*IndexEntry{}
	}
	if idx.SchemaVersion == 0 {
		idx.SchemaVersion = SchemaVersion
	}
	return &idx, nil
}

func (s *BaseStore) saveIndexLocked(idx *Index) error {
	idx.SchemaVersion = SchemaVersion
	idx.UpdatedAt = s.now()
	data, err := json.MarshalIndent(idx, "", "  ")
	if err != nil {
		return fmt.Errorf("encode index: %w", err)
	}
	return writeFileAtomic(s.indexPath, append(data, '\n'), 0o644)
}

// pruneLocked removes oldest entries until the index is at or under the cap.
// Callers must hold the archive lock.
func (s *BaseStore) pruneLocked(idx *Index) []*IndexEntry {
	if s.maxEntries <= 0 || len(idx.Entries) <= s.maxEntries {
		return nil
	}
	entries := make([]*IndexEntry, 0, len(idx.Entries))
	for _, entry := range idx.Entries {
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Seq != entries[j].Seq {
			return entries[i].Seq < entries[j].Seq
		}
		return entries[i].Key < entries[j].Key
	})
	removedCount := len(entries) - s.maxEntries
	removed := entries[:removedCount]
	for _, entry := range removed {
		if err := os.Remove(filepath.Join(s.root, entry.File)); err != nil && !os.IsNotExist(err) {
			// A leftover file is harmless: Reconcile adopts or ignores it.
			_ = err
		}
		delete(idx.Entries, entry.Key)
		idx.EvictedTotal++
	}
	return removed
}

// Publish assembles a snapshot from a rendered Page and commits it.
func (s *BaseStore) Publish(ctx context.Context, page Page) (*PublishResult, error) {
	snap := &Snapshot{
		URL:        page.URL,
		Title:      page.Title,
		HTML:       page.HTML,
		RenderedAt: page.RenderedAt,
		InstanceID: page.InstanceID,
		CreatedAt:  s.now(),
	}
	return s.CommitSnapshot(ctx, snap)
}

// CommitSnapshot validates and commits an already built snapshot. It is used
// by the normal render path and by the legacy importer (which preserves the
// original saved timestamps).
func (s *BaseStore) CommitSnapshot(ctx context.Context, snap *Snapshot) (*PublishResult, error) {
	if snap == nil {
		return nil, fmt.Errorf("%w: nil snapshot", ErrInvalidPage)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key, err := CanonicalURL(snap.URL)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(snap.HTML) == "" {
		return nil, fmt.Errorf("%w: empty HTML for %s", ErrInvalidPage, key)
	}

	snap.Key = key
	snap.URL = key
	snap.Complete = true
	snap.SchemaVersion = SchemaVersion
	snap.SHA256 = ChecksumHTML(snap.HTML)
	if snap.Bytes == 0 {
		snap.Bytes = len(snap.HTML)
	}
	now := s.now()
	if snap.CreatedAt.IsZero() {
		snap.CreatedAt = now
	}
	snap.UpdatedAt = now

	var result *PublishResult
	err = s.withLock(func() error {
		idx, err := s.loadIndexLocked()
		if err != nil {
			return err
		}
		existingEntry := idx.Entries[key]
		var existing *Snapshot
		if existingEntry != nil {
			if record, readErr := readSnapshotFile(filepath.Join(s.root, existingEntry.File)); readErr == nil {
				existing = record
			}
			// An unreadable existing record is replaced atomically by the new
			// commit; readers are protected by checksum validation meanwhile.
		}

		// Cross-machine / repeat consolidation: the same complete page is
		// already the canonical base copy, so the new assembly is merged and
		// no extra copy is written.
		if existing != nil && existing.SHA256 == snap.SHA256 {
			idx.MergedTotal++
			if err := s.saveIndexLocked(idx); err != nil {
				return err
			}
			result = &PublishResult{Outcome: OutcomeMerged, Entry: existingEntry, Snapshot: existing}
			return nil
		}

		var outcome PublishOutcome
		if existingEntry == nil {
			idx.NextSeq++
			snap.ArrivalSeq = idx.NextSeq
			snap.Revision = 1
			outcome = OutcomeNew
			idx.PublishedTotal++
		} else {
			snap.ArrivalSeq = existingEntry.Seq
			if existing != nil {
				snap.CreatedAt = existing.CreatedAt
				snap.Revision = existing.Revision + 1
				if snap.RenderedAt.IsZero() {
					snap.RenderedAt = existing.RenderedAt
				}
			} else {
				snap.CreatedAt = existingEntry.CreatedAt
				snap.Revision = existingEntry.Revision + 1
			}
			outcome = OutcomeUpdated
			idx.UpdatedTotal++
		}

		relativeFile := filepath.Join("pages", RecordFileName(key))
		absoluteFile := filepath.Join(s.root, relativeFile)
		data, err := marshalSnapshot(snap)
		if err != nil {
			return err
		}
		if err := writeFileAtomic(absoluteFile, data, 0o644); err != nil {
			return err
		}

		entry := &IndexEntry{
			Key:        key,
			URL:        key,
			Title:      snap.Title,
			File:       relativeFile,
			SHA256:     snap.SHA256,
			Bytes:      snap.Bytes,
			Seq:        snap.ArrivalSeq,
			Revision:   snap.Revision,
			CreatedAt:  snap.CreatedAt,
			UpdatedAt:  now,
			InstanceID: snap.InstanceID,
		}
		idx.Entries[key] = entry
		evicted := s.pruneLocked(idx)
		if err := s.saveIndexLocked(idx); err != nil {
			return err
		}
		result = &PublishResult{Outcome: outcome, Entry: entry, Snapshot: snap, Evicted: evicted}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// Load returns the committed complete page for rawURL. It reads the record
// file directly by deterministic key, so it never returns a temporary or
// half-written file and verifies the checksum before returning.
func (s *BaseStore) Load(ctx context.Context, rawURL string) (*Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key, err := CanonicalURL(rawURL)
	if err != nil {
		return nil, err
	}
	snap, err := readSnapshotFile(filepath.Join(s.pagesDir, RecordFileName(key)))
	if err != nil {
		return nil, err
	}
	return snap.Clone(), nil
}

// Has reports whether a committed page exists for rawURL.
func (s *BaseStore) Has(ctx context.Context, rawURL string) (bool, error) {
	_, err := s.Load(ctx, rawURL)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return false, err
}

// List returns all index entries ordered by arrival sequence (oldest first).
func (s *BaseStore) List(ctx context.Context) ([]*IndexEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var entries []*IndexEntry
	err := s.withLock(func() error {
		idx, err := s.loadIndexLocked()
		if err != nil {
			return err
		}
		entries = make([]*IndexEntry, 0, len(idx.Entries))
		for _, entry := range idx.Entries {
			copyEntry := *entry
			entries = append(entries, &copyEntry)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Seq != entries[j].Seq {
			return entries[i].Seq < entries[j].Seq
		}
		return entries[i].Key < entries[j].Key
	})
	return entries, nil
}

// Count returns the number of canonical pages in the index.
func (s *BaseStore) Count(ctx context.Context) (int, error) {
	var count int
	err := s.withLock(func() error {
		idx, err := s.loadIndexLocked()
		if err != nil {
			return err
		}
		count = len(idx.Entries)
		return nil
	})
	return count, err
}

// Delete removes the canonical page for rawURL. It is idempotent.
func (s *BaseStore) Delete(ctx context.Context, rawURL string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	key, err := CanonicalURL(rawURL)
	if err != nil {
		return false, err
	}
	deleted := false
	err = s.withLock(func() error {
		idx, err := s.loadIndexLocked()
		if err != nil {
			return err
		}
		entry, ok := idx.Entries[key]
		if !ok {
			return nil
		}
		if err := os.Remove(filepath.Join(s.root, entry.File)); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove page record: %w", err)
		}
		delete(idx.Entries, key)
		deleted = true
		return s.saveIndexLocked(idx)
	})
	return deleted, err
}

// Prune enforces MaxEntries now and returns the evicted oldest entries.
func (s *BaseStore) Prune(ctx context.Context) (*PruneReport, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var report *PruneReport
	err := s.withLock(func() error {
		idx, err := s.loadIndexLocked()
		if err != nil {
			return err
		}
		before := len(idx.Entries)
		removed := s.pruneLocked(idx)
		if len(removed) > 0 {
			if err := s.saveIndexLocked(idx); err != nil {
				return err
			}
		}
		report = &PruneReport{Cap: s.maxEntries, Before: before, After: len(idx.Entries), Removed: removed}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return report, nil
}

// isTempFileName reports whether name is a leftover atomic-write temporary
// file. Such files are never valid pages.
func isTempFileName(name string) bool {
	return strings.HasPrefix(name, ".tmp-") || strings.HasSuffix(name, ".tmp")
}

// SweepTemp removes leftover temporary files from interrupted writes. It
// returns the number of removed files.
func (s *BaseStore) SweepTemp(ctx context.Context) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	removed := 0
	err := filepath.WalkDir(s.root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if entry.IsDir() {
			return nil
		}
		if !isTempFileName(entry.Name()) {
			return nil
		}
		if err := os.Remove(path); err == nil {
			removed++
		}
		return nil
	})
	return removed, err
}

func (s *BaseStore) countTemp() int {
	count := 0
	_ = filepath.WalkDir(s.root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() {
			return nil
		}
		if isTempFileName(entry.Name()) {
			count++
		}
		return nil
	})
	return count
}

// Reconcile repairs the index after a crash or an out-of-band copy: complete
// orphan records are adopted, index entries whose files are gone are dropped,
// and corrupt records are reported and excluded from the index.
func (s *BaseStore) Reconcile(ctx context.Context) (*ReconcileReport, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	report := &ReconcileReport{TempLeft: s.countTemp()}
	err := s.withLock(func() error {
		idx, err := s.loadIndexLocked()
		if err != nil {
			return err
		}
		changed := false

		pageEntries, err := os.ReadDir(s.pagesDir)
		if err != nil {
			return fmt.Errorf("read pages directory: %w", err)
		}
		for _, dirEntry := range pageEntries {
			name := dirEntry.Name()
			if dirEntry.IsDir() || isTempFileName(name) || !strings.HasSuffix(name, ".json") {
				continue
			}
			relativeFile := filepath.Join("pages", name)
			snap, readErr := readSnapshotFile(filepath.Join(s.pagesDir, name))
			if readErr != nil {
				if errors.Is(readErr, ErrCorrupt) {
					report.Corrupt = append(report.Corrupt, name)
					// Drop any index pointer to a record that cannot be served.
					for key, entry := range idx.Entries {
						if entry.File == relativeFile {
							delete(idx.Entries, key)
							changed = true
						}
					}
				}
				continue
			}
			key := snap.Key
			if key == "" {
				if canonical, canonicalErr := CanonicalURL(snap.URL); canonicalErr == nil {
					key = canonical
				} else {
					continue
				}
			}
			if _, exists := idx.Entries[key]; exists {
				continue
			}
			seq := snap.ArrivalSeq
			if seq <= 0 || seq > idx.NextSeq {
				if seq <= 0 {
					idx.NextSeq++
					seq = idx.NextSeq
				} else {
					idx.NextSeq = seq
				}
			}
			idx.Entries[key] = &IndexEntry{
				Key:        key,
				URL:        snap.URL,
				Title:      snap.Title,
				File:       relativeFile,
				SHA256:     snap.SHA256,
				Bytes:      snap.Bytes,
				Seq:        seq,
				Revision:   snap.Revision,
				CreatedAt:  snap.CreatedAt,
				UpdatedAt:  snap.UpdatedAt,
				InstanceID: snap.InstanceID,
			}
			report.Adopted = append(report.Adopted, snap.URL)
			changed = true
		}

		for key, entry := range idx.Entries {
			if _, statErr := os.Stat(filepath.Join(s.root, entry.File)); statErr != nil {
				if os.IsNotExist(statErr) {
					delete(idx.Entries, key)
					report.Missing = append(report.Missing, entry.URL)
					changed = true
				}
			}
		}

		if changed {
			if err := s.saveIndexLocked(idx); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	report.TempLeft = s.countTemp()
	return report, nil
}

// Stats returns a point-in-time view of the base layer.
func (s *BaseStore) Stats(ctx context.Context) (*StoreStats, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	stats := &StoreStats{Root: s.root, Cap: s.maxEntries, TempFiles: s.countTemp()}
	err := s.withLock(func() error {
		idx, err := s.loadIndexLocked()
		if err != nil {
			return err
		}
		stats.Pages = len(idx.Entries)
		stats.NextSeq = idx.NextSeq
		stats.PublishedTotal = idx.PublishedTotal
		stats.UpdatedTotal = idx.UpdatedTotal
		stats.MergedTotal = idx.MergedTotal
		stats.EvictedTotal = idx.EvictedTotal
		stats.IndexUpdatedAt = idx.UpdatedAt
		return nil
	})
	if err != nil {
		return nil, err
	}
	return stats, nil
}
