package pagearchive

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"reflect"
	"strconv"
	"sync"
	"testing"
	"time"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func newTestArchive(t *testing.T, root, instance string, render RenderFunc, workers int) *Archive {
	t.Helper()
	archive, err := New(Config{
		Root:       root,
		Renderer:   render,
		InstanceID: instance,
		Workers:    workers,
		Logger:     testLogger(),
	})
	if err != nil {
		t.Fatalf("New archive: %v", err)
	}
	t.Cleanup(func() { _ = archive.Close() })
	return archive
}

func deterministicHTML(rawURL string) string {
	return "<!doctype html><html><body><article data-url=\"" + rawURL + "\"><p>complete page for " + rawURL + "</p></article></body></html>"
}

type countingRenderer struct {
	mu       sync.Mutex
	calls    []string
	barrier  *sync.WaitGroup
	block    chan struct{}
	failURLs map[string]bool
	htmlFn   func(string) string
}

func newCountingRenderer(htmlFn func(string) string, barrier *sync.WaitGroup) *countingRenderer {
	if htmlFn == nil {
		htmlFn = deterministicHTML
	}
	return &countingRenderer{htmlFn: htmlFn, barrier: barrier, failURLs: map[string]bool{}}
}

func (r *countingRenderer) Render(ctx context.Context, rawURL string) (Page, error) {
	r.mu.Lock()
	r.calls = append(r.calls, rawURL)
	shouldFail := r.failURLs[rawURL]
	block := r.block
	r.mu.Unlock()

	if r.barrier != nil {
		r.barrier.Done()
		r.barrier.Wait()
	}
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return Page{}, ctx.Err()
		}
	}
	if shouldFail {
		return Page{}, errors.New("render boom for " + rawURL)
	}
	return Page{URL: rawURL, Title: "文章 " + rawURL, HTML: r.htmlFn(rawURL)}, nil
}

func (r *countingRenderer) CallCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

func (r *countingRenderer) CallURLs() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.calls...)
}

func waitForCallCount(t *testing.T, r *countingRenderer, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if r.CallCount() >= want {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("renderer call count = %d, want %d", r.CallCount(), want)
}

func TestEnsureReadPathWarmBaseRendered(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()
	url := "https://content.example/articles/1001"

	rendererA := newCountingRenderer(nil, nil)
	archiveA := newTestArchive(t, root, "machine-a", rendererA.Render, 2)

	snap, source, err := archiveA.Ensure(ctx, url)
	if err != nil {
		t.Fatalf("first Ensure: %v", err)
	}
	if source != ServeRendered {
		t.Fatalf("first source = %s, want rendered", source)
	}
	if rendererA.CallCount() != 1 {
		t.Fatalf("render calls = %d, want 1", rendererA.CallCount())
	}

	_, source, err = archiveA.Ensure(ctx, url)
	if err != nil {
		t.Fatalf("second Ensure: %v", err)
	}
	if source != ServeWarm {
		t.Fatalf("second source = %s, want warm", source)
	}
	if rendererA.CallCount() != 1 {
		t.Fatalf("warm hit must not re-render, calls = %d", rendererA.CallCount())
	}

	// Cold start: a brand new Archive on the same root has empty warm memory
	// but the durable base copy must answer without assembly.
	rendererB := newCountingRenderer(nil, nil)
	archiveB := newTestArchive(t, root, "machine-b", rendererB.Render, 2)
	coldSnap, source, err := archiveB.Ensure(ctx, url)
	if err != nil {
		t.Fatalf("cold Ensure: %v", err)
	}
	if source != ServeBase {
		t.Fatalf("cold source = %s, want base", source)
	}
	if rendererB.CallCount() != 0 {
		t.Fatalf("cold start must not re-assemble, render calls = %d", rendererB.CallCount())
	}
	if coldSnap.HTML != snap.HTML {
		t.Fatal("cold base page differs from the archived page")
	}
}

func TestEnsureCoalescesConcurrentSameURLInProcess(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()
	url := "https://content.example/articles/hot-one"
	renderer := newCountingRenderer(nil, nil)
	renderer.block = make(chan struct{})
	archive := newTestArchive(t, root, "machine-a", renderer.Render, 2)

	const goroutines = 12
	start := make(chan struct{})
	var wg sync.WaitGroup
	sources := make(chan ServeSource, goroutines)
	errs := make(chan error, goroutines)
	bodies := make(chan string, goroutines)
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			snap, source, err := archive.Ensure(ctx, url)
			sources <- source
			errs <- err
			if snap != nil {
				bodies <- snap.HTML
			}
		}()
	}
	close(start)
	waitForCallCount(t, renderer, 1)
	close(renderer.block)
	wg.Wait()
	close(sources)
	close(errs)
	close(bodies)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Ensure error: %v", err)
		}
	}
	if renderer.CallCount() != 1 {
		t.Fatalf("same-URL concurrent renders = %d, want exactly 1 (singleflight)", renderer.CallCount())
	}
	wantBody := deterministicHTML(url)
	for body := range bodies {
		if body != wantBody {
			t.Fatal("all coalesced callers must receive the same page body")
		}
	}
	for source := range sources {
		// Callers parked on the in-flight call receive "rendered"; callers
		// scheduled after the leader committed may read warm/base. All are
		// valid; the render-once invariant above is the coalescing guarantee.
		switch source {
		case ServeRendered, ServeWarm, ServeBase:
		default:
			t.Fatalf("unexpected source %s", source)
		}
	}
}

func TestTwoMachinesConcurrentAssemblyIsConsolidated(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()
	url := "https://content.example/articles/two-machines"

	barrier := &sync.WaitGroup{}
	barrier.Add(2)
	rendererA := newCountingRenderer(nil, barrier)
	rendererB := newCountingRenderer(nil, barrier)
	archiveA := newTestArchive(t, root, "machine-a", rendererA.Render, 2)
	archiveB := newTestArchive(t, root, "machine-b", rendererB.Render, 2)

	var wg sync.WaitGroup
	var snapA, snapB *Snapshot
	var sourceA, sourceB ServeSource
	var errA, errB error
	wg.Add(2)
	go func() {
		defer wg.Done()
		snapA, sourceA, errA = archiveA.Ensure(ctx, url)
	}()
	go func() {
		defer wg.Done()
		snapB, sourceB, errB = archiveB.Ensure(ctx, url)
	}()
	wg.Wait()

	if errA != nil || errB != nil {
		t.Fatalf("Ensure errors: A=%v B=%v", errA, errB)
	}
	if rendererA.CallCount() != 1 || rendererB.CallCount() != 1 {
		t.Fatalf("each machine assembles once: A=%d B=%d", rendererA.CallCount(), rendererB.CallCount())
	}
	if snapA.HTML != snapB.HTML {
		t.Fatal("both machines must converge on the same page body")
	}
	count, err := archiveA.Store().Count(ctx)
	if err != nil || count != 1 {
		t.Fatalf("canonical count = %d, err=%v; want one consolidated copy", count, err)
	}
	stats, err := archiveA.Store().Stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if stats.MergedTotal != 1 {
		t.Fatalf("MergedTotal = %d, want 1", stats.MergedTotal)
	}
	sourceSet := map[ServeSource]int{sourceA: 0, sourceB: 0}
	sourceSet[sourceA]++
	sourceSet[sourceB]++
	if sourceSet[ServeRendered] != 1 || sourceSet[ServeMerged] != 1 {
		t.Fatalf("sources A=%s B=%s; want one rendered and one merged", sourceA, sourceB)
	}
}

func TestPreheatProcessesBatchInArrivalOrder(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()
	renderer := newCountingRenderer(nil, nil)
	renderer.mu.Lock()
	renderer.htmlFn = func(rawURL string) string {
		time.Sleep(time.Millisecond)
		return deterministicHTML(rawURL)
	}
	renderer.mu.Unlock()
	archive := newTestArchive(t, root, "order-a", renderer.Render, 1)

	urls := []string{
		"https://x.test/order/1",
		"https://x.test/order/2",
		"https://x.test/order/3",
		"https://x.test/order/4",
		"https://x.test/order/5",
	}
	report, err := archive.Preheat(ctx, urls)
	if err != nil {
		t.Fatalf("Preheat: %v", err)
	}
	if report.Succeeded != 5 || report.Failed != 0 || len(report.Items) != 5 {
		t.Fatalf("report = %+v", report)
	}
	if got := renderer.CallURLs(); !reflect.DeepEqual(got, urls) {
		t.Fatalf("render order = %v, want arrival order %v", got, urls)
	}
	if got := archive.Queue().Order(); !reflect.DeepEqual(got, urls) {
		t.Fatalf("queue order = %v, want %v", got, urls)
	}
	count, _ := archive.Store().Count(ctx)
	if count != 5 {
		t.Fatalf("store count = %d, want 5", count)
	}
}

func TestPreheatFailureIsolatedToBadURL(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()
	renderer := newCountingRenderer(nil, nil)
	renderer.failURLs["https://x.test/bad"] = true
	archive := newTestArchive(t, root, "fail-a", renderer.Render, 2)

	urls := []string{"https://x.test/ok-1", "https://x.test/bad", "https://x.test/ok-2"}
	report, err := archive.Preheat(ctx, urls)
	if err != nil {
		t.Fatalf("Preheat should collect job failures, not return error: %v", err)
	}
	if report.Succeeded != 2 || report.Failed != 1 {
		t.Fatalf("report = %+v", report)
	}
	var failedItem *PreheatItem
	for i := range report.Items {
		if report.Items[i].Status == JobFailed {
			failedItem = &report.Items[i]
		}
	}
	if failedItem == nil || failedItem.Error == "" {
		t.Fatalf("expected failed item with error: %+v", report.Items)
	}
	count, _ := archive.Store().Count(ctx)
	if count != 2 {
		t.Fatalf("only good pages archived, count = %d", count)
	}
}

func TestArchiveCapEvictsOldestAfterPreheat(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()
	renderer := newCountingRenderer(nil, nil)
	archive, err := New(Config{
		Root: root, Renderer: renderer.Render, InstanceID: "cap-a",
		Workers: 1, MaxEntries: 3, Logger: testLogger(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = archive.Close() })

	urls := []string{
		"https://x.test/cap/1",
		"https://x.test/cap/2",
		"https://x.test/cap/3",
		"https://x.test/cap/4",
		"https://x.test/cap/5",
		"https://x.test/cap/6",
	}
	if _, err := archive.Preheat(ctx, urls); err != nil {
		t.Fatal(err)
	}
	count, _ := archive.Store().Count(ctx)
	if count != 3 {
		t.Fatalf("count after cap = %d, want 3", count)
	}
	entries, _ := archive.Store().List(ctx)
	got := []string{entries[0].URL, entries[1].URL, entries[2].URL}
	want := []string{"https://x.test/cap/4", "https://x.test/cap/5", "https://x.test/cap/6"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("remaining = %v, want oldest evicted leaving %v", got, want)
	}
	stats := archive.Stats(ctx)
	if stats.Base == nil || stats.Base.EvictedTotal != 3 {
		t.Fatalf("stats = %+v, want 3 evictions", stats)
	}
	if warmLen := archive.Warm().Len(); warmLen != 3 {
		t.Fatalf("warm entries after retention = %d, want 3 (evicted pages must leave the warm layer)", warmLen)
	}
	if warmOrder := archive.Warm().Order(); !reflect.DeepEqual(warmOrder, want) {
		t.Fatalf("warm order = %v, want surviving arrival order %v", warmOrder, want)
	}
}

func TestArchivePruneRemovesEvictedFromWarm(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()
	renderer := newCountingRenderer(nil, nil)
	archive := newTestArchive(t, root, "prune-a", renderer.Render, 1)
	for i := 1; i <= 4; i++ {
		if _, _, err := archive.Ensure(ctx, "https://x.test/prune/"+strconv.Itoa(i)); err != nil {
			t.Fatal(err)
		}
	}
	if archive.Warm().Len() != 4 {
		t.Fatalf("warm len before prune = %d", archive.Warm().Len())
	}
	// Tighten the cap by constructing a fresh store with a smaller ceiling on
	// the same root, then prune through the archive facade.
	smallStore, err := NewBaseStore(StoreConfig{Root: root, MaxEntries: 2})
	if err != nil {
		t.Fatal(err)
	}
	archive.store = smallStore
	report, err := archive.Prune(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if report.After != 2 || len(report.Removed) != 2 {
		t.Fatalf("prune report = %+v", report)
	}
	if archive.Warm().Len() != 2 {
		t.Fatalf("warm len after prune = %d, want 2", archive.Warm().Len())
	}
}

func TestArchiveImportLegacyThenServeFromBase(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()
	renderer := newCountingRenderer(nil, nil)
	archive := newTestArchive(t, root, "import-a", renderer.Render, 1)

	report, err := archive.ImportLegacyFile(ctx, "testdata/legacy-v1.archive")
	if err != nil {
		t.Fatalf("ImportLegacyFile: %v", err)
	}
	if report.New != 4 {
		t.Fatalf("import report = %+v", report)
	}
	url := "https://news.example.com/articles/legacy-1"
	_, source, err := archive.Ensure(ctx, url)
	if err != nil {
		t.Fatalf("Ensure imported page: %v", err)
	}
	if source != ServeBase {
		t.Fatalf("imported page source = %s, want base", source)
	}
	if renderer.CallCount() != 0 {
		t.Fatalf("imported page must not be rendered, calls = %d", renderer.CallCount())
	}
}

func TestEnsureWithoutRendererOnMissReturnsError(t *testing.T) {
	root := t.TempDir()
	archive, err := New(Config{Root: root, InstanceID: "store-only", Logger: testLogger()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = archive.Close() })
	_, _, err = archive.Ensure(context.Background(), "https://x.test/missing")
	if !errors.Is(err, ErrRendererUnavailable) {
		t.Fatalf("err = %v, want ErrRendererUnavailable", err)
	}
}

func TestArchiveCloseStopsWorkers(t *testing.T) {
	root := t.TempDir()
	archive := newTestArchive(t, root, "close-a", newCountingRenderer(nil, nil).Render, 2)
	if err := archive.Start(); err != nil {
		t.Fatal(err)
	}
	if err := archive.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := archive.Close(); err != nil {
		t.Fatalf("double Close should be idempotent: %v", err)
	}
	if _, _, err := archive.Ensure(context.Background(), "https://x.test/after-close"); !errors.Is(err, ErrClosed) {
		t.Fatalf("Ensure after Close err = %v, want ErrClosed", err)
	}
}
