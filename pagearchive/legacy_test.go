package pagearchive

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDecodeLegacyMagicArray(t *testing.T) {
	data := LegacyFormatMagic + `[
  {"url":"https://a.test/1","title":"一","html":"<html>1</html>","saved_at":"2025-01-02T03:04:05Z","machine":"m1"},
  {"url":"https://a.test/2","name":"二","content":"<html>2</html>","savedAt":"2025-02-02 03:04:05"}
]`
	pages, report, err := DecodeLegacy(strings.NewReader(data))
	if err != nil {
		t.Fatalf("DecodeLegacy: %v", err)
	}
	if report.Format != "legacy-v1" || report.Truncated {
		t.Fatalf("report = %+v", report)
	}
	if len(pages) != 2 {
		t.Fatalf("pages = %d, want 2", len(pages))
	}
	if pages[0].URL != "https://a.test/1" || pages[0].Title != "一" || pages[0].InstanceID != "m1" {
		t.Fatalf("page0 fields wrong: %+v", pages[0])
	}
	if pages[0].SavedAt.IsZero() {
		t.Fatal("saved_at not parsed")
	}
	if pages[1].Title != "二" || pages[1].HTML != "<html>2</html>" {
		t.Fatalf("alias fields not decoded: %+v", pages[1])
	}
	if pages[1].SavedAt.IsZero() {
		t.Fatal("savedAt custom layout not parsed")
	}
}

func TestDecodeLegacyTruncatedArraySalvagesCompletePrefix(t *testing.T) {
	// The old single-file writer was killed while appending the third record.
	data := LegacyFormatMagic + `[
  {"url":"https://a.test/1","html":"<html>1</html>"},
  {"url":"https://a.test/2","html":"<html>2</html>"},
  {"url":"https://a.test/3","html":"<html>3`
	pages, report, err := DecodeLegacy(strings.NewReader(data))
	if err != nil {
		t.Fatalf("truncated decode should salvage, got error: %v", err)
	}
	if !report.Truncated {
		t.Fatal("expected Truncated=true")
	}
	if len(pages) != 2 || pages[0].URL != "https://a.test/1" || pages[1].URL != "https://a.test/2" {
		t.Fatalf("salvaged pages = %+v", pages)
	}
}

func TestDecodeLegacyEnvelopeAndJSONL(t *testing.T) {
	envelope := `{"format":"pagearchive-legacy","pages":[
		{"url":"https://e.test/1","html":"<p>e1</p>"},
		{"url":"https://e.test/2","html":"<p>e2</p>"}
	]}`
	pages, report, err := DecodeLegacy(strings.NewReader(envelope))
	if err != nil || len(pages) != 2 {
		t.Fatalf("envelope decode pages=%d err=%v report=%+v", len(pages), err, report)
	}

	jsonl := "{\"url\":\"https://j.test/1\",\"html\":\"<p>j1</p>\"}\n{\"url\":\"https://j.test/2\",\"html\":\"<p>j2</p>\"}\n"
	pages, report, err = DecodeLegacy(strings.NewReader(jsonl))
	if err != nil || len(pages) != 2 || report.Format != "jsonl" {
		t.Fatalf("jsonl decode pages=%d err=%v report=%+v", len(pages), err, report)
	}
}

func TestDecodeLegacyEmptyAndGarbage(t *testing.T) {
	if _, _, err := DecodeLegacy(strings.NewReader("   \n ")); err == nil {
		t.Fatal("empty archive should error")
	}
	if _, _, err := DecodeLegacy(strings.NewReader("this is not an archive")); err == nil {
		t.Fatal("garbage archive should error")
	}
}

func TestImportLegacyFixtureIntoStore(t *testing.T) {
	store := newTestStore(t, 0)
	report, err := store.ImportLegacyFile(context.Background(), "testdata/legacy-v1.archive")
	if err != nil {
		t.Fatalf("ImportLegacyFile: %v", err)
	}
	if report.Total != 4 {
		t.Fatalf("Total = %d, want 4 (warnings=%v)", report.Total, report.Warnings)
	}
	if report.New != 4 || report.Skipped != 0 {
		t.Fatalf("import report = %+v", report)
	}
	for _, url := range []string{
		"https://news.example.com/articles/legacy-1",
		"https://news.example.com/articles/legacy-2",
		"https://news.example.com/articles/legacy-3?utm_source=old",
		"https://news.example.com/articles/legacy-4",
	} {
		snap, err := store.Load(context.Background(), url)
		if err != nil {
			t.Fatalf("imported page %s not loadable: %v", url, err)
		}
		if !strings.Contains(snap.HTML, "完整页面") && !strings.Contains(snap.HTML, "旧记录") && !strings.Contains(snap.HTML, "查询串") && !strings.Contains(snap.HTML, "第四篇") {
			t.Fatalf("imported body for %s unexpected: %.80s", url, snap.HTML)
		}
	}
	// Legacy timestamps are preserved as creation order.
	entries, _ := store.List(context.Background())
	if len(entries) != 4 || entries[0].Seq != 1 || entries[0].CreatedAt.Year() != 2025 {
		t.Fatalf("import order/timestamps wrong: %+v", entries)
	}

	// Re-import is idempotent: every identical record merges.
	again, err := store.ImportLegacyFile(context.Background(), "testdata/legacy-v1.archive")
	if err != nil {
		t.Fatalf("re-import: %v", err)
	}
	if again.New != 0 || again.Merged != 4 {
		t.Fatalf("re-import report = %+v, want 0 new / 4 merged", again)
	}
	count, _ := store.Count(context.Background())
	if count != 4 {
		t.Fatalf("count after re-import = %d, want 4", count)
	}
}

func TestImportLegacySkipsBadRecordsAndContinues(t *testing.T) {
	store := newTestStore(t, 0)
	data := LegacyFormatMagic + `[
  {"url":"https://ok.test/1","html":"<html>ok1</html>"},
  {"url":"","html":"<html>no url</html>"},
  {"url":"https://ok.test/2","html":""},
  {"url":"not-an-absolute-url","html":"<html>bad</html>"},
  {"url":"https://ok.test/3","html":"<html>ok3</html>"}
]`
	report, err := store.ImportLegacy(context.Background(), strings.NewReader(data), "inline")
	if err != nil {
		t.Fatalf("ImportLegacy: %v", err)
	}
	if report.New != 2 || report.Skipped != 3 || len(report.Errors) != 3 {
		t.Fatalf("report = %+v", report)
	}
	if _, err := store.Load(context.Background(), "https://ok.test/1"); err != nil {
		t.Fatalf("good record 1 missing: %v", err)
	}
	if _, err := store.Load(context.Background(), "https://ok.test/3"); err != nil {
		t.Fatalf("good record 3 missing: %v", err)
	}
}

func TestImportLegacyTruncatedFileImportsPrefix(t *testing.T) {
	store := newTestStore(t, 0)
	data := LegacyFormatMagic + `[
  {"url":"https://t.test/1","html":"<html>1</html>"},
  {"url":"https://t.test/2","html":"<html>2`
	report, err := store.ImportLegacy(context.Background(), strings.NewReader(data), "truncated")
	if err != nil {
		t.Fatalf("import truncated: %v", err)
	}
	if !report.Truncated || report.New != 1 {
		t.Fatalf("report = %+v, want truncated with 1 imported", report)
	}
}

func TestLegacyFixtureFileExists(t *testing.T) {
	path := filepath.Join("testdata", "legacy-v1.archive")
	info, err := os.Stat(path)
	if err != nil || info.Size() == 0 {
		t.Fatalf("legacy fixture missing: %v", err)
	}
}
