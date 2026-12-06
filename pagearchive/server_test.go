package pagearchive

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
)

func newTestServer(t *testing.T) (*Archive, *httptest.Server) {
	t.Helper()
	renderer := newCountingRenderer(nil, nil)
	archive := newTestArchive(t, t.TempDir(), "http-a", renderer.Render, 2)
	server := httptest.NewServer(archive.Handler())
	t.Cleanup(server.Close)
	return archive, server
}

func TestHTTPPageEndpointServesAndReportsSource(t *testing.T) {
	_, server := newTestServer(t)
	pageURL := "https://content.example/articles/http-1"

	resp, err := http.Get(server.URL + "/page?url=" + url.QueryEscape(pageURL))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d body=%s", resp.StatusCode, body)
	}
	if got := resp.Header.Get("X-Page-Source"); got != string(ServeRendered) {
		t.Fatalf("first X-Page-Source = %q, want rendered", got)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "complete page for "+pageURL) {
		t.Fatal("response body is not the rendered full page")
	}

	resp2, err := http.Get(server.URL + "/page?url=" + url.QueryEscape(pageURL))
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if got := resp2.Header.Get("X-Page-Source"); got != string(ServeWarm) {
		t.Fatalf("second X-Page-Source = %q, want warm", got)
	}
}

func TestHTTPPageEndpointRejectsMissingURL(t *testing.T) {
	_, server := newTestServer(t)
	resp, err := http.Get(server.URL + "/page")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
}

func TestHTTPPreheatJSONWaitAndQueueView(t *testing.T) {
	archive, server := newTestServer(t)
	payload := `{"urls":["https://x.test/h/2","https://x.test/h/3","https://x.test/h/2"],"wait":true}`
	resp, err := http.Post(server.URL+"/preheat", "application/json", strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("preheat status = %d body=%s", resp.StatusCode, body)
	}
	var report PreheatReport
	if err := json.NewDecoder(resp.Body).Decode(&report); err != nil {
		t.Fatal(err)
	}
	// Duplicate URL in the same batch is coalesced: two unique URLs succeed.
	if report.Succeeded != 2 || report.Failed != 0 {
		t.Fatalf("preheat report = %+v", report)
	}

	queueResp, err := http.Get(server.URL + "/queue")
	if err != nil {
		t.Fatal(err)
	}
	defer queueResp.Body.Close()
	var queueView struct {
		ArrivalOrder []string  `json:"arrival_order"`
		Jobs         []JobView `json:"jobs"`
	}
	if err := json.NewDecoder(queueResp.Body).Decode(&queueView); err != nil {
		t.Fatal(err)
	}
	if len(queueView.ArrivalOrder) != 2 {
		t.Fatalf("arrival order = %v, want 2 unique coalesced URLs", queueView.ArrivalOrder)
	}

	statsResp, err := http.Get(server.URL + "/stats")
	if err != nil {
		t.Fatal(err)
	}
	defer statsResp.Body.Close()
	var stats ArchiveStats
	if err := json.NewDecoder(statsResp.Body).Decode(&stats); err != nil {
		t.Fatal(err)
	}
	if stats.Base == nil || stats.Base.Pages != 2 {
		t.Fatalf("stats base = %+v", stats.Base)
	}
	_ = archive
}

func TestHTTPPreheatAsyncReturns202(t *testing.T) {
	_, server := newTestServer(t)
	payload := `{"urls":["https://x.test/async/1","https://x.test/async/2"]}`
	resp, err := http.Post(server.URL+"/preheat", "application/json", strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("async preheat status = %d body=%s", resp.StatusCode, body)
	}
}

func TestHTTPImportLegacyUpload(t *testing.T) {
	_, server := newTestServer(t)
	fixture, err := os.ReadFile("testdata/legacy-v1.archive")
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Post(server.URL+"/import", "application/octet-stream", bytes.NewReader(fixture))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("import status = %d body=%s", resp.StatusCode, body)
	}
	var report ImportReport
	if err := json.NewDecoder(resp.Body).Decode(&report); err != nil {
		t.Fatal(err)
	}
	if report.New != 4 {
		t.Fatalf("import report = %+v", report)
	}

	// Imported page is served from the base layer.
	pageResp, err := http.Get(server.URL + "/page?url=" + url.QueryEscape("https://news.example.com/articles/legacy-1"))
	if err != nil {
		t.Fatal(err)
	}
	defer pageResp.Body.Close()
	if pageResp.StatusCode != http.StatusOK {
		t.Fatalf("imported page status = %d", pageResp.StatusCode)
	}
	if got := pageResp.Header.Get("X-Page-Source"); got != string(ServeBase) {
		t.Fatalf("imported page source = %q, want base", got)
	}
}

func TestHTTPHealthAndIndex(t *testing.T) {
	_, server := newTestServer(t)
	resp, err := http.Get(server.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("health status = %d", resp.StatusCode)
	}
	var health map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&health); err != nil {
		t.Fatal(err)
	}
	if health["status"] != "ok" || health["instance_id"] != "http-a" {
		t.Fatalf("health body = %v", health)
	}

	indexResp, err := http.Get(server.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer indexResp.Body.Close()
	if indexResp.StatusCode != http.StatusOK {
		t.Fatalf("index status = %d", indexResp.StatusCode)
	}
	indexBody, _ := io.ReadAll(indexResp.Body)
	if !strings.Contains(string(indexBody), "pagearchive") {
		t.Fatal("index page missing product name")
	}

	notFound, err := http.Get(server.URL + "/no-such-route")
	if err != nil {
		t.Fatal(err)
	}
	defer notFound.Body.Close()
	if notFound.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown route status = %d, want 404", notFound.StatusCode)
	}
}
