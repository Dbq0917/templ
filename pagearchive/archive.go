package pagearchive

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// RenderFunc assembles one complete full-page document for rawURL. It must
// respect ctx and return a deterministic body for the same article when the
// two machines render the same page, so cross-machine commits can be merged
// by checksum.
type RenderFunc func(ctx context.Context, rawURL string) (Page, error)

// Config configures the rebuilt two-layer archive.
type Config struct {
	// Root is the shared base-archive directory (layer two).
	Root string
	// Renderer assembles a page on a cache miss. nil is allowed for a
	// store-only/import deployment; Ensure then fails with
	// ErrRendererUnavailable on a miss.
	Renderer RenderFunc
	// InstanceID identifies this machine in records and logs. It defaults to
	// hostname-pid.
	InstanceID string
	// Workers bounds concurrent queue processing. Defaults to DefaultWorkers.
	Workers int
	// MaxEntries is the base-layer page ceiling (default DefaultMaxEntries).
	MaxEntries int
	// Now overrides the clock (tests).
	Now func() time.Time
	// Logger defaults to slog.Default.
	Logger *slog.Logger
}

// Archive is the two-layer facade: layer one is the arrival-ordered WarmQueue
// plus WarmCache; layer two is the durable BaseStore.
type Archive struct {
	store  *BaseStore
	queue  *Queue
	warm   *WarmCache
	render RenderFunc
	logger *slog.Logger

	instanceID string
	workers    int
	now        func() time.Time

	inflight sync.Map // canonical key -> *renderCall

	bgCtx     context.Context
	bgCancel  context.CancelFunc
	workerWG  sync.WaitGroup
	startOnce sync.Once
	closed    atomic.Bool

	renderCalls   atomic.Int64
	warmHits      atomic.Int64
	baseHits      atomic.Int64
	renderedPages atomic.Int64
	mergedPages   atomic.Int64
	failedPages   atomic.Int64
}

type renderCall struct {
	done     chan struct{}
	snapshot *Snapshot
	source   ServeSource
	err      error
}

// New builds the archive, creates the base layout and performs crash recovery
// (sweep interrupted temp files, reconcile the index, enforce the cap).
func New(cfg Config) (*Archive, error) {
	if cfg.Root == "" {
		return nil, errors.New("pagearchive: config Root is required")
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	store, err := NewBaseStore(StoreConfig{Root: cfg.Root, MaxEntries: cfg.MaxEntries, Now: now})
	if err != nil {
		return nil, err
	}
	workers := cfg.Workers
	if workers <= 0 {
		workers = DefaultWorkers
	}
	if workers > maxWorkers {
		workers = maxWorkers
	}
	instanceID := cfg.InstanceID
	if instanceID == "" {
		host, hostErr := os.Hostname()
		if hostErr != nil || host == "" {
			host = "pagearchive-instance"
		}
		instanceID = host + "-" + strconv.Itoa(os.Getpid())
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	bgCtx, cancel := context.WithCancel(context.Background())
	a := &Archive{
		store:      store,
		queue:      NewQueue(),
		warm:       NewWarmCache(),
		render:     cfg.Renderer,
		logger:     logger,
		instanceID: instanceID,
		workers:    workers,
		now:        now,
		bgCtx:      bgCtx,
		bgCancel:   cancel,
	}

	if removed, sweepErr := store.SweepTemp(bgCtx); sweepErr != nil {
		logger.Warn("sweep temporary page files failed", "error", sweepErr)
	} else if removed > 0 {
		logger.Info("removed leftover temporary files from interrupted writes", "count", removed)
	}
	if report, reconcileErr := store.Reconcile(bgCtx); reconcileErr != nil {
		logger.Warn("reconcile base index failed", "error", reconcileErr)
	} else if len(report.Adopted)+len(report.Missing)+len(report.Corrupt) > 0 {
		logger.Info("reconciled base archive index",
			"adopted", len(report.Adopted), "missing", len(report.Missing), "corrupt", len(report.Corrupt))
	}
	if _, pruneErr := store.Prune(bgCtx); pruneErr != nil {
		logger.Warn("startup retention prune failed", "error", pruneErr)
	}
	return a, nil
}

// Store exposes the durable base layer.
func (a *Archive) Store() *BaseStore { return a.store }

// Queue exposes the layer-one arrival-ordered queue.
func (a *Archive) Queue() *Queue { return a.queue }

// Warm exposes the layer-one ready cache.
func (a *Archive) Warm() *WarmCache { return a.warm }

// InstanceID returns this machine's identifier.
func (a *Archive) InstanceID() string { return a.instanceID }

// Ensure returns a complete page for rawURL following the two-layer read path:
// warm cache -> durable base archive -> coalesced render and atomic commit.
// A cold start after restart hits the base layer and does not render.
func (a *Archive) Ensure(ctx context.Context, rawURL string) (*Snapshot, ServeSource, error) {
	if a.closed.Load() {
		return nil, "", ErrClosed
	}
	key, err := CanonicalURL(rawURL)
	if err != nil {
		return nil, "", err
	}

	if entry, ok := a.warm.Get(key); ok {
		a.warmHits.Add(1)
		if entry.Snapshot != nil {
			return entry.Snapshot.Clone(), ServeWarm, nil
		}
		snap := &Snapshot{
			SchemaVersion: SchemaVersion,
			Key:           entry.Key,
			URL:           entry.URL,
			Title:         entry.Title,
			HTML:          entry.HTML,
			SHA256:        ChecksumHTML(entry.HTML),
			Complete:      true,
			ArrivalSeq:    entry.Seq,
		}
		return snap, ServeWarm, nil
	}

	// Layer two: the durable base copy survives restarts and is shared by
	// every machine mounting the same root.
	base, err := a.store.Load(ctx, rawURL)
	if err == nil {
		a.baseHits.Add(1)
		a.warm.Put(base, ServeBase)
		return base.Clone(), ServeBase, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return nil, "", err
	}

	if a.render == nil {
		return nil, "", ErrRendererUnavailable
	}

	// Coalesce concurrent misses for the same URL inside this process. The
	// cross-machine equivalent happens in BaseStore.CommitSnapshot via the
	// shared lock and checksum merge.
	call := &renderCall{done: make(chan struct{})}
	actual, loaded := a.inflight.LoadOrStore(key, call)
	if loaded {
		leaderCall := actual.(*renderCall)
		select {
		case <-leaderCall.done:
			return leaderCall.snapshot.Clone(), leaderCall.source, leaderCall.err
		case <-ctx.Done():
			return nil, "", ctx.Err()
		}
	}
	defer a.inflight.Delete(key)

	a.renderCalls.Add(1)
	page, renderErr := a.render(ctx, rawURL)
	if renderErr != nil {
		call.err = renderErr
		close(call.done)
		a.failedPages.Add(1)
		return nil, "", renderErr
	}
	if strings.TrimSpace(page.URL) == "" {
		page.URL = rawURL
	}
	if page.InstanceID == "" {
		page.InstanceID = a.instanceID
	}
	publishResult, publishErr := a.store.Publish(ctx, page)
	if publishErr != nil {
		call.err = publishErr
		close(call.done)
		a.failedPages.Add(1)
		return nil, "", publishErr
	}

	var source ServeSource
	switch publishResult.Outcome {
	case OutcomeMerged:
		source = ServeMerged
		a.mergedPages.Add(1)
	default:
		source = ServeRendered
		a.renderedPages.Add(1)
	}
	a.warm.Put(publishResult.Snapshot, source)
	for _, evicted := range publishResult.Evicted {
		a.warm.Remove(evicted.Key)
	}
	call.snapshot = publishResult.Snapshot
	call.source = source
	close(call.done)
	return publishResult.Snapshot.Clone(), source, nil
}

// runJob executes one queue job through Ensure and records its terminal state.
func (a *Archive) runJob(ctx context.Context, job *Job) {
	snapshot, source, err := a.Ensure(ctx, job.URL)
	if err != nil {
		a.queue.Finish(job, "", err)
		a.logger.Warn("preheat job failed", "url", job.URL, "error", err)
		return
	}
	job.Key = snapshot.Key
	a.queue.Finish(job, source, nil)
}

// workerLoop drains the arrival-ordered queue with bounded concurrency.
func (a *Archive) workerLoop() {
	defer a.workerWG.Done()
	for {
		select {
		case <-a.bgCtx.Done():
			return
		default:
		}
		job := a.queue.Pop()
		if job == nil {
			select {
			case <-a.bgCtx.Done():
				return
			case <-time.After(10 * time.Millisecond):
			}
			continue
		}
		a.runJob(a.bgCtx, job)
	}
}

// Start launches the bounded background workers that drain Enqueued jobs. It
// is idempotent.
func (a *Archive) Start() error {
	if a.closed.Load() {
		return ErrClosed
	}
	a.startOnce.Do(func() {
		a.workerWG.Add(a.workers)
		for i := 0; i < a.workers; i++ {
			go a.workerLoop()
		}
		a.logger.Info("pagearchive workers started", "instance", a.instanceID, "workers", a.workers)
	})
	return nil
}

// Enqueue adds URLs to the layer-one arrival-ordered queue. Call Start (or
// Preheat, which starts workers) to process them.
func (a *Archive) Enqueue(urls ...string) []*Job {
	return a.queue.EnqueueBatch(urls)
}

// Preheat enqueues a batch in arrival order, ensures workers are running and
// waits for the batch to finish. Individual failures are recorded on their
// jobs and do not stop the rest of the batch.
func (a *Archive) Preheat(ctx context.Context, urls []string) (*PreheatReport, error) {
	if a.closed.Load() {
		return nil, ErrClosed
	}
	if err := a.Start(); err != nil {
		return nil, err
	}
	jobs := a.queue.EnqueueBatch(urls)
	report := &PreheatReport{Items: make([]PreheatItem, 0, len(jobs))}
	for _, job := range jobs {
		select {
		case <-job.Done():
		case <-ctx.Done():
			report.Canceled = true
			return report, ctx.Err()
		}
		view := job.view()
		item := PreheatItem{
			Seq:     view.Seq,
			URL:     view.URL,
			Key:     view.Key,
			Status:  view.Status,
			Outcome: ServeSource(view.Outcome),
			Error:   view.Error,
		}
		report.Items = append(report.Items, item)
		if view.Status == JobFailed {
			report.Failed++
		} else {
			report.Succeeded++
		}
	}
	return report, nil
}

// WaitIdle waits for the queue to drain.
func (a *Archive) WaitIdle(ctx context.Context) error {
	return a.queue.WaitIdle(ctx)
}

// ImportLegacyFile imports an early monolithic archive into the base layer.
func (a *Archive) ImportLegacyFile(ctx context.Context, path string) (*ImportReport, error) {
	return a.store.ImportLegacyFile(ctx, path)
}

// Prune runs base-layer retention and drops evicted pages from the warm cache
// so both layers agree on the retained set.
func (a *Archive) Prune(ctx context.Context) (*PruneReport, error) {
	report, err := a.store.Prune(ctx)
	if err != nil {
		return nil, err
	}
	for _, entry := range report.Removed {
		a.warm.Remove(entry.Key)
	}
	return report, nil
}

// Close stops background workers and releases resources.
func (a *Archive) Close() error {
	if !a.closed.CompareAndSwap(false, true) {
		return nil
	}
	a.bgCancel()
	a.workerWG.Wait()
	return nil
}

// ArchiveStats is a point-in-time view across both layers.
type ArchiveStats struct {
	InstanceID    string      `json:"instance_id"`
	Workers       int         `json:"workers"`
	QueuePending  int         `json:"queue_pending"`
	QueueRunning  int         `json:"queue_running"`
	QueueDone     int         `json:"queue_done"`
	QueueFailed   int         `json:"queue_failed"`
	WarmEntries   int         `json:"warm_entries"`
	RenderCalls   int64       `json:"render_calls"`
	WarmHits      int64       `json:"warm_hits"`
	BaseHits      int64       `json:"base_hits"`
	RenderedPages int64       `json:"rendered_pages"`
	MergedPages   int64       `json:"merged_pages"`
	FailedPages   int64       `json:"failed_pages"`
	Base          *StoreStats `json:"base,omitempty"`
	GoMaxProcs    int         `json:"go_max_procs"`
}

// Stats collects counters from both layers.
func (a *Archive) Stats(ctx context.Context) ArchiveStats {
	pending, running, done, failed := a.queue.Counts()
	stats := ArchiveStats{
		InstanceID:    a.instanceID,
		Workers:       a.workers,
		QueuePending:  pending,
		QueueRunning:  running,
		QueueDone:     done,
		QueueFailed:   failed,
		WarmEntries:   a.warm.Len(),
		RenderCalls:   a.renderCalls.Load(),
		WarmHits:      a.warmHits.Load(),
		BaseHits:      a.baseHits.Load(),
		RenderedPages: a.renderedPages.Load(),
		MergedPages:   a.mergedPages.Load(),
		FailedPages:   a.failedPages.Load(),
		GoMaxProcs:    runtime.GOMAXPROCS(0),
	}
	if baseStats, err := a.store.Stats(ctx); err == nil {
		stats.Base = baseStats
	}
	return stats
}

// PreheatItem is the per-URL result of a Preheat call.
type PreheatItem struct {
	Seq     int64       `json:"seq"`
	URL     string      `json:"url"`
	Key     string      `json:"key,omitempty"`
	Status  JobStatus   `json:"status"`
	Outcome ServeSource `json:"outcome,omitempty"`
	Error   string      `json:"error,omitempty"`
}

// PreheatReport summarizes a batch warm-up.
type PreheatReport struct {
	Items     []PreheatItem `json:"items"`
	Succeeded int           `json:"succeeded"`
	Failed    int           `json:"failed"`
	Canceled  bool          `json:"canceled,omitempty"`
}
