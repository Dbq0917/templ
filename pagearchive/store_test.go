package pagearchive

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func newTestStore(t *testing.T, maxEntries int) *BaseStore {
	t.Helper()
	store, err := NewBaseStore(StoreConfig{Root: t.TempDir(), MaxEntries: maxEntries})
	if err != nil {
		t.Fatalf("NewBaseStore: %v", err)
	}
	return store
}

func testPage(url, html string) Page {
	return Page{URL: url, Title: "文章 " + url, HTML: html}
}

func mustPublish(t *testing.T, store *BaseStore, page Page) *PublishResult {
	t.Helper()
	result, err := store.Publish(context.Background(), page)
	if err != nil {
		t.Fatalf("Publish %s: %v", page.URL, err)
	}
	return result
}

func pageHTML(id string) string {
	return "<!doctype html><html><body><article data-id=\"" + id + "\"><h1>" + id + "</h1><p>完整正文 " + id + "</p></article></body></html>"
}

func TestStorePublishLoadRoundTrip(t *testing.T) {
	store := newTestStore(t, 0)
	url := "https://news.example.com/a/1"
	html := pageHTML("a1")
	result := mustPublish(t, store, testPage(url, html))
	if result.Outcome != OutcomeNew {
		t.Fatalf("outcome = %s, want new", result.Outcome)
	}
	if result.Snapshot.SHA256 != ChecksumHTML(html) {
		t.Fatal("checksum not computed")
	}
	if result.Entry.Seq != 1 || result.Entry.Revision != 1 {
		t.Fatalf("entry seq/revision = %d/%d", result.Entry.Seq, result.Entry.Revision)
	}
	// A trailing empty query normalizes to the same canonical key.
	if _, err := store.Load(context.Background(), url+"?"); err != nil {
		t.Fatalf("Load with trailing empty query: %v", err)
	}
	loaded, err := store.Load(context.Background(), url)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded.HTML != html {
		t.Fatal("loaded HTML differs")
	}
	if !loaded.Complete || loaded.SchemaVersion != SchemaVersion {
		t.Fatalf("record not a complete v2 snapshot: complete=%v version=%d", loaded.Complete, loaded.SchemaVersion)
	}
	if has, err := store.Has(context.Background(), url); err != nil || !has {
		t.Fatalf("Has = %v, %v", has, err)
	}
}

func TestStoreLoadMissingReturnsNotFound(t *testing.T) {
	store := newTestStore(t, 0)
	_, err := store.Load(context.Background(), "https://x.test/missing")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestStoreTempFilesAreNeverServedAndSwept(t *testing.T) {
	store := newTestStore(t, 0)
	url := "https://x.test/partial"
	mustPublish(t, store, testPage(url, pageHTML("partial")))

	// Simulate a process killed mid-write: a leftover temp file with a half
	// document sits next to the committed record.
	tempPath := filepath.Join(store.pagesDir, ".tmp-killed-123456")
	if err := os.WriteFile(tempPath, []byte(`{"schema_version":2,"html":"<html>half`), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.Load(context.Background(), url)
	if err != nil {
		t.Fatalf("committed page must still load: %v", err)
	}
	if !strings.Contains(loaded.HTML, "完整正文 partial") {
		t.Fatal("served content is not the committed complete page")
	}
	removed, err := store.SweepTemp(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if removed != 1 {
		t.Fatalf("SweepTemp removed = %d, want 1", removed)
	}
	if _, err := os.Stat(tempPath); !os.IsNotExist(err) {
		t.Fatal("temp file was not removed")
	}
}

func TestStoreLoadRejectsTamperedRecord(t *testing.T) {
	store := newTestStore(t, 0)
	url := "https://x.test/tamper"
	result := mustPublish(t, store, testPage(url, pageHTML("tamper")))
	recordPath := filepath.Join(store.root, result.Entry.File)
	if err := os.WriteFile(recordPath, []byte(`{"schema_version":2,"complete":true,"html":"<html>changed","sha256":"deadbeef"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := store.Load(context.Background(), url)
	if !errors.Is(err, ErrCorrupt) {
		t.Fatalf("tampered load err = %v, want ErrCorrupt", err)
	}
}

func TestStoreRestartReloadsFromDisk(t *testing.T) {
	root := t.TempDir()
	first, err := NewBaseStore(StoreConfig{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		mustPublish(t, first, testPage("https://x.test/r/"+strconv.Itoa(i), pageHTML("r"+strconv.Itoa(i))))
	}
	second, err := NewBaseStore(StoreConfig{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	count, err := second.Count(context.Background())
	if err != nil || count != 3 {
		t.Fatalf("after restart count = %d, err=%v", count, err)
	}
	for i := 1; i <= 3; i++ {
		id := strconv.Itoa(i)
		if _, err := second.Load(context.Background(), "https://x.test/r/"+id); err != nil {
			t.Fatalf("reload r%s: %v", id, err)
		}
	}
	entries, err := second.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 3 || entries[0].Seq != 1 || entries[2].Seq != 3 {
		t.Fatalf("list order wrong: %+v", entries)
	}
}

func TestStoreTwoMachinesSamePageMergesToOneCopy(t *testing.T) {
	root := t.TempDir()
	machineA, err := NewBaseStore(StoreConfig{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	machineB, err := NewBaseStore(StoreConfig{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	url := "https://content.example/articles/same"
	html := pageHTML("same")

	first := mustPublish(t, machineA, Page{URL: url, HTML: html, InstanceID: "machine-a"})
	if first.Outcome != OutcomeNew {
		t.Fatalf("machine A outcome = %s", first.Outcome)
	}
	second := mustPublish(t, machineB, Page{URL: url, HTML: html, InstanceID: "machine-b"})
	if second.Outcome != OutcomeMerged {
		t.Fatalf("machine B outcome = %s, want merged", second.Outcome)
	}
	if second.Snapshot.InstanceID != "machine-a" {
		t.Fatalf("merged canonical copy must keep the first committed record, got instance %q", second.Snapshot.InstanceID)
	}
	count, _ := machineB.Count(context.Background())
	if count != 1 {
		t.Fatalf("canonical pages = %d, want exactly 1 after consolidation", count)
	}
	stats, _ := machineB.Stats(context.Background())
	if stats.MergedTotal != 1 {
		t.Fatalf("MergedTotal = %d, want 1", stats.MergedTotal)
	}

	// Changed content for the same address becomes a new revision, still one file.
	updated := mustPublish(t, machineB, Page{URL: url, HTML: pageHTML("same-v2"), InstanceID: "machine-b"})
	if updated.Outcome != OutcomeUpdated || updated.Entry.Revision != 2 {
		t.Fatalf("update outcome=%s revision=%d", updated.Outcome, updated.Entry.Revision)
	}
	count, _ = machineA.Count(context.Background())
	if count != 1 {
		t.Fatalf("after update count = %d, want 1", count)
	}
}

func TestStoreConcurrentDistinctAndDuplicateCommits(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()

	// 40 distinct pages committed from separate store handles (like processes).
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			store, err := NewBaseStore(StoreConfig{Root: root})
			if err != nil {
				t.Errorf("new store: %v", err)
				return
			}
			id := strconv.Itoa(i)
			if _, err := store.Publish(ctx, testPage("https://x.test/concurrent/"+id, pageHTML("c"+id))); err != nil {
				t.Errorf("publish distinct %s: %v", id, err)
			}
		}(i)
	}
	wg.Wait()

	// 20 machines assemble the identical page at the same time.
	const duplicateURL = "https://x.test/concurrent-dup"
	duplicateHTML := pageHTML("dup")
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			store, err := NewBaseStore(StoreConfig{Root: root})
			if err != nil {
				t.Errorf("new store: %v", err)
				return
			}
			res, err := store.Publish(ctx, Page{URL: duplicateURL, HTML: duplicateHTML, InstanceID: "m" + strconv.Itoa(i)})
			if err != nil {
				t.Errorf("dup publish: %v", err)
				return
			}
			if res.Outcome == OutcomeNew && i != 0 {
				// Any single winner is fine; the invariant is one record.
			}
		}(i)
	}
	wg.Wait()

	verifier, err := NewBaseStore(StoreConfig{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	count, err := verifier.Count(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if count != 41 {
		t.Fatalf("count = %d, want 41 (40 distinct + 1 consolidated duplicate)", count)
	}
	if _, err := verifier.Load(ctx, duplicateURL); err != nil {
		t.Fatalf("duplicate canonical page missing: %v", err)
	}
	stats, err := verifier.Stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if stats.MergedTotal != 19 {
		t.Fatalf("MergedTotal = %d, want 19 (20 concurrent identical commits, one winner)", stats.MergedTotal)
	}
}

func TestStoreCapEvictsOldestArrivals(t *testing.T) {
	store := newTestStore(t, 3)
	var lastResult *PublishResult
	for i := 1; i <= 5; i++ {
		id := strconv.Itoa(i)
		lastResult = mustPublish(t, store, testPage("https://x.test/cap/"+id, pageHTML("cap"+id)))
	}
	if len(lastResult.Evicted) != 1 {
		t.Fatalf("last publish evicted %d, want 1", len(lastResult.Evicted))
	}
	entries, err := store.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	gotURLs := make([]string, 0, len(entries))
	for _, entry := range entries {
		gotURLs = append(gotURLs, entry.URL)
	}
	wantURLs := []string{
		"https://x.test/cap/3",
		"https://x.test/cap/4",
		"https://x.test/cap/5",
	}
	if strings.Join(gotURLs, ",") != strings.Join(wantURLs, ",") {
		t.Fatalf("remaining after cap = %v, want %v (oldest evicted)", gotURLs, wantURLs)
	}
	if _, err := store.Load(context.Background(), "https://x.test/cap/1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("evicted page 1 load err = %v, want ErrNotFound", err)
	}
	if _, err := store.Load(context.Background(), "https://x.test/cap/5"); err != nil {
		t.Fatalf("newest page must remain: %v", err)
	}
	stats, _ := store.Stats(context.Background())
	if stats.EvictedTotal != 2 {
		t.Fatalf("EvictedTotal = %d, want 2", stats.EvictedTotal)
	}
	report, err := store.Prune(context.Background())
	if err != nil || report.After != 3 || len(report.Removed) != 0 {
		t.Fatalf("idempotent Prune report = %+v err=%v", report, err)
	}
}

func TestStoreDelete(t *testing.T) {
	store := newTestStore(t, 0)
	url := "https://x.test/delete-me"
	mustPublish(t, store, testPage(url, pageHTML("d")))
	deleted, err := store.Delete(context.Background(), url)
	if err != nil || !deleted {
		t.Fatalf("Delete = %v, %v", deleted, err)
	}
	if _, err := store.Load(context.Background(), url); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after delete load err = %v", err)
	}
	deleted, err = store.Delete(context.Background(), url)
	if err != nil || deleted {
		t.Fatalf("second Delete = %v, %v (idempotent)", deleted, err)
	}
}

func TestStoreReconcileAdoptsOrphansDropsMissingAndFlagsCorrupt(t *testing.T) {
	store := newTestStore(t, 0)
	ctx := context.Background()
	liveURL := "https://x.test/reconcile-live"
	live := mustPublish(t, store, testPage(liveURL, pageHTML("live")))

	// Index points at a record whose file vanished (crash after index write?).
	if err := os.Remove(filepath.Join(store.root, live.Entry.File)); err != nil {
		t.Fatal(err)
	}

	// A complete record exists on disk but was never indexed (crash between
	// record rename and index rename).
	orphanKey := MustCanonicalURL("https://x.test/reconcile-orphan")
	orphanSnap := &Snapshot{
		SchemaVersion: SchemaVersion, Key: orphanKey, URL: orphanKey,
		HTML: pageHTML("orphan"), SHA256: ChecksumHTML(pageHTML("orphan")),
		Complete: true, ArrivalSeq: 77, Revision: 1, CreatedAt: store.now(), UpdatedAt: store.now(),
	}
	orphanData, err := marshalSnapshot(orphanSnap)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(filepath.Join(store.pagesDir, RecordFileName(orphanKey)), orphanData, 0o644); err != nil {
		t.Fatal(err)
	}

	// A corrupt final record.
	corruptPath := filepath.Join(store.pagesDir, "p-corrupt.json")
	if err := os.WriteFile(corruptPath, []byte("{broken json"), 0o644); err != nil {
		t.Fatal(err)
	}

	report, err := store.Reconcile(ctx)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(report.Adopted) != 1 || report.Adopted[0] != orphanKey {
		t.Fatalf("Adopted = %v, want orphan URL", report.Adopted)
	}
	if len(report.Missing) != 1 || report.Missing[0] != liveURL {
		t.Fatalf("Missing = %v, want live URL", report.Missing)
	}
	if len(report.Corrupt) != 1 {
		t.Fatalf("Corrupt = %v", report.Corrupt)
	}
	entries, _ := store.List(ctx)
	if len(entries) != 1 || entries[0].URL != orphanKey {
		t.Fatalf("after reconcile entries = %+v, want only orphan", entries)
	}
	if _, err := store.Load(ctx, orphanKey); err != nil {
		t.Fatalf("adopted orphan not loadable: %v", err)
	}
}
