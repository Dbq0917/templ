package storybook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/a-h/templ"
	"github.com/google/go-cmp/cmp"
)

type previewOptions struct {
	Theme string
	Size  int
}

func testButtonComponent(label string, count int, enabled bool) templ.Component {
	return templ.ComponentFunc(func(ctx context.Context, w io.Writer) error {
		_, err := fmt.Fprintf(w, "BUTTON label=%q count=%d enabled=%t", label, count, enabled)
		return err
	})
}

func testCardComponent(title string) templ.Component {
	return templ.ComponentFunc(func(ctx context.Context, w io.Writer) error {
		_, err := fmt.Fprintf(w, "CARD title=%q", title)
		return err
	})
}

func testOptionsComponent(options previewOptions) templ.Component {
	return templ.ComponentFunc(func(ctx context.Context, w io.Writer) error {
		_, err := fmt.Fprintf(w, "OPTIONS theme=%s size=%d", options.Theme, options.Size)
		return err
	})
}

func registerTestComponents(sb *Storybook) {
	sb.AddComponent("Button", testButtonComponent,
		TextArg("label", "Default"),
		IntArg("count", 1, IntArgConf{}),
		BooleanArg("enabled", true),
	)
	sb.AddComponent("Card", testCardComponent,
		TextArg("title", "Card"),
	)
	sb.AddComponent("Options", testOptionsComponent,
		ObjectArg("options", previewOptions{Theme: "light", Size: 1}, &previewOptions{}),
	)
}

func newTestStorybook(t *testing.T) (*Storybook, string) {
	t.Helper()
	dir := t.TempDir()
	sb := New(WithPresetDir(dir))
	registerTestComponents(sb)
	return sb, dir
}

func serveRequest(t *testing.T, sb *Storybook, method, target string, payload any, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var body io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal request payload: %v", err)
		}
		body = bytes.NewReader(data)
	}
	req := httptest.NewRequest(method, target, body)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	rec := httptest.NewRecorder()
	sb.ServeHTTP(rec, req)
	return rec
}

func decodeResponseBody(t *testing.T, rec *httptest.ResponseRecorder, dst any) {
	t.Helper()
	if err := json.Unmarshal(rec.Body.Bytes(), dst); err != nil {
		t.Fatalf("decode JSON response (status %d, body %q): %v", rec.Code, rec.Body.String(), err)
	}
}

func assertStatus(t *testing.T, rec *httptest.ResponseRecorder, want int) {
	t.Helper()
	if rec.Code != want {
		t.Fatalf("status = %d, want %d; response body: %s", rec.Code, want, rec.Body.String())
	}
}

func buttonArgs(label string, count int, enabled bool) map[string]any {
	return map[string]any{"label": label, "count": count, "enabled": enabled}
}

func TestPresetHTTP_CreateListGetAndPerComponentFiles(t *testing.T) {
	sb, dir := newTestStorybook(t)

	rec := serveRequest(t, sb, http.MethodPut, "/storybook_presets/Button/Primary",
		map[string]any{"args": buttonArgs("Primary", 3, true)}, nil)
	assertStatus(t, rec, http.StatusCreated)
	var primary Preset
	decodeResponseBody(t, rec, &primary)
	if primary.Name != "Primary" || primary.Revision != 1 {
		t.Fatalf("unexpected saved preset: %+v", primary)
	}
	if primary.Args["label"] != "Primary" || primary.Args["count"] != float64(3) || primary.Args["enabled"] != true {
		t.Fatalf("saved args mismatch: %#v", primary.Args)
	}

	rec = serveRequest(t, sb, http.MethodPut, "/storybook_presets/Button/Compact",
		map[string]any{"args": buttonArgs("Compact", 1, false)}, nil)
	assertStatus(t, rec, http.StatusCreated)

	rec = serveRequest(t, sb, http.MethodGet, "/storybook_presets/Button", nil, nil)
	assertStatus(t, rec, http.StatusOK)
	var listResponse struct {
		Component string   `json:"component"`
		Presets   []Preset `json:"presets"`
	}
	decodeResponseBody(t, rec, &listResponse)
	if listResponse.Component != "Button" || len(listResponse.Presets) != 2 {
		t.Fatalf("unexpected list response: %+v", listResponse)
	}
	if listResponse.Presets[0].Name != "Compact" || listResponse.Presets[1].Name != "Primary" {
		t.Fatalf("presets should be sorted by name, got %q, %q", listResponse.Presets[0].Name, listResponse.Presets[1].Name)
	}

	rec = serveRequest(t, sb, http.MethodGet, "/storybook_presets/Button/Primary", nil, nil)
	assertStatus(t, rec, http.StatusOK)
	var fetched Preset
	decodeResponseBody(t, rec, &fetched)
	if fetched.Revision != 1 || fetched.Args["label"] != "Primary" {
		t.Fatalf("get preset mismatch: %+v", fetched)
	}

	// One file per component; untouched components have no file.
	if _, err := os.Stat(filepath.Join(dir, "Button.json")); err != nil {
		t.Fatalf("expected per-component file Button.json: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "Card.json")); !os.IsNotExist(err) {
		t.Fatalf("Card.json should not exist before a Card preset is saved, stat err=%v", err)
	}

	// The collection route summarises every registered component.
	rec = serveRequest(t, sb, http.MethodGet, "/storybook_presets", nil, nil)
	assertStatus(t, rec, http.StatusOK)
	var collection struct {
		Components []struct {
			Component string   `json:"component"`
			Presets   []Preset `json:"presets"`
		} `json:"components"`
	}
	decodeResponseBody(t, rec, &collection)
	counts := map[string]int{}
	for _, component := range collection.Components {
		counts[component.Component] = len(component.Presets)
	}
	if counts["Button"] != 2 || counts["Card"] != 0 || counts["Options"] != 0 {
		t.Fatalf("unexpected collection counts: %#v", counts)
	}
}

func TestPresetRestart_ReadsFilesBackOverHTTPOnNewPort(t *testing.T) {
	dir := t.TempDir()

	sb1 := New(WithPresetDir(dir))
	registerTestComponents(sb1)
	server1 := httptest.NewServer(sb1)

	putJSON := func(url string, payload map[string]any) {
		t.Helper()
		data, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequest(http.MethodPut, url, bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("PUT %s: %v", url, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			body, _ := io.ReadAll(resp.Body)
			t.Fatalf("PUT %s status=%d body=%s", url, resp.StatusCode, body)
		}
	}

	putJSON(server1.URL+"/storybook_presets/Button/Primary",
		map[string]any{"args": buttonArgs("Restarted", 9, true)})
	putJSON(server1.URL+"/storybook_presets/Card/Plain",
		map[string]any{"args": map[string]any{"title": "Persisted Card"}})
	server1.Close()

	// Restart the service from the same data directory on a fresh random
	// port, exactly like changing the listen address.
	sb2 := New(WithPresetDir(dir))
	registerTestComponents(sb2)
	server2 := httptest.NewServer(sb2)
	defer server2.Close()

	resp, err := http.Get(server2.URL + "/storybook_presets/Button/Primary")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("after restart get preset status=%d body=%s", resp.StatusCode, body)
	}
	var preset Preset
	if err := json.NewDecoder(resp.Body).Decode(&preset); err != nil {
		t.Fatal(err)
	}
	if preset.Revision != 1 || preset.Args["label"] != "Restarted" {
		t.Fatalf("preset not read back after restart: %+v", preset)
	}

	resp, err = http.Get(server2.URL + "/storybook_preview/Button?preset=Primary")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `label="Restarted" count=9 enabled=true`) {
		t.Fatalf("preview after restart status=%d body=%s", resp.StatusCode, body)
	}

	resp, err = http.Get(server2.URL + "/storybook_preview/Card?preset=Plain")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ = io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `title="Persisted Card"`) {
		t.Fatalf("card preview after restart status=%d body=%s", resp.StatusCode, body)
	}
}

func TestPresetConflict_TwoTabsStaleSaveRejected(t *testing.T) {
	sb, _ := newTestStorybook(t)

	rec := serveRequest(t, sb, http.MethodPut, "/storybook_presets/Button/Primary",
		map[string]any{"args": buttonArgs("A", 1, true)}, nil)
	assertStatus(t, rec, http.StatusCreated)

	// Two tabs both load revision 1.
	loadRevision := func() int64 {
		t.Helper()
		rec := serveRequest(t, sb, http.MethodGet, "/storybook_presets/Button/Primary", nil, nil)
		assertStatus(t, rec, http.StatusOK)
		var preset Preset
		decodeResponseBody(t, rec, &preset)
		return preset.Revision
	}
	if rev := loadRevision(); rev != 1 {
		t.Fatalf("initial revision = %d, want 1", rev)
	}

	// Tab A saves first against revision 1.
	rec = serveRequest(t, sb, http.MethodPut, "/storybook_presets/Button/Primary",
		map[string]any{"args": buttonArgs("A2", 2, true), "expectedRevision": 1}, nil)
	assertStatus(t, rec, http.StatusOK)
	var savedA Preset
	decodeResponseBody(t, rec, &savedA)
	if savedA.Revision != 2 {
		t.Fatalf("tab A revision = %d, want 2", savedA.Revision)
	}

	// Tab B still holds revision 1 and must hit a collision, not overwrite.
	rec = serveRequest(t, sb, http.MethodPut, "/storybook_presets/Button/Primary",
		map[string]any{"args": buttonArgs("B", 3, false), "expectedRevision": 1}, nil)
	assertStatus(t, rec, http.StatusConflict)
	var conflictBody map[string]any
	decodeResponseBody(t, rec, &conflictBody)
	if conflictBody["conflict"] != true {
		t.Fatalf("conflict response missing conflict flag: %#v", conflictBody)
	}
	current, ok := conflictBody["current"].(map[string]any)
	if !ok || int64(current["revision"].(float64)) != 2 || current["args"].(map[string]any)["label"] != "A2" {
		t.Fatalf("conflict must return current revision 2 / A2 values, got %#v", conflictBody["current"])
	}

	// The stale write must not have landed.
	rec = serveRequest(t, sb, http.MethodGet, "/storybook_presets/Button/Primary", nil, nil)
	assertStatus(t, rec, http.StatusOK)
	var afterConflict Preset
	decodeResponseBody(t, rec, &afterConflict)
	if afterConflict.Args["label"] != "A2" || afterConflict.Revision != 2 {
		t.Fatalf("stale tab overwrote the preset: %+v", afterConflict)
	}

	// Tab B reloads the current revision and saves successfully.
	rec = serveRequest(t, sb, http.MethodPut, "/storybook_presets/Button/Primary",
		map[string]any{"args": buttonArgs("B2", 4, false), "expectedRevision": 2}, nil)
	assertStatus(t, rec, http.StatusOK)
	var savedB Preset
	decodeResponseBody(t, rec, &savedB)
	if savedB.Revision != 3 || savedB.Args["label"] != "B2" {
		t.Fatalf("retry after conflict mismatch: %+v", savedB)
	}

	// The same optimistic check guards deletes via If-Match.
	rec = serveRequest(t, sb, http.MethodDelete, "/storybook_presets/Button/Primary", nil,
		map[string]string{"If-Match": `"1"`})
	assertStatus(t, rec, http.StatusConflict)

	rec = serveRequest(t, sb, http.MethodDelete, "/storybook_presets/Button/Primary", nil,
		map[string]string{"If-Match": "3"})
	assertStatus(t, rec, http.StatusNoContent)

	rec = serveRequest(t, sb, http.MethodGet, "/storybook_presets/Button/Primary", nil, nil)
	assertStatus(t, rec, http.StatusNotFound)
}

func TestFilePresetStore_CrossInstanceConflictViaDisk(t *testing.T) {
	dir := t.TempDir()
	store1 := NewFilePresetStore(dir)
	store2 := NewFilePresetStore(dir)
	ctx := context.Background()

	first, err := store1.SavePreset(ctx, "Button", PresetInput{Name: "P", Args: map[string]any{"label": "one"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	seenByOther, err := store2.GetPreset(ctx, "Button", "P")
	if err != nil {
		t.Fatal(err)
	}
	if seenByOther.Revision != first.Revision {
		t.Fatalf("second store saw revision %d, want %d", seenByOther.Revision, first.Revision)
	}

	if _, err := store1.SavePreset(ctx, "Button", PresetInput{Name: "P", Args: map[string]any{"label": "two"}}, &first.Revision); err != nil {
		t.Fatal(err)
	}
	_, err = store2.SavePreset(ctx, "Button", PresetInput{Name: "P", Args: map[string]any{"label": "stale"}}, &seenByOther.Revision)
	var conflict *ConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("expected *ConflictError, got %T: %v", err, err)
	}
	if !errors.Is(err, ErrPresetConflict) {
		t.Fatalf("conflict error must wrap ErrPresetConflict: %v", err)
	}
	if conflict.Current.Args["label"] != "two" {
		t.Fatalf("conflict current must be the disk version, got %+v", conflict.Current)
	}
}

func TestPresetSwitch_AppliesOneCompleteSnapshot(t *testing.T) {
	sb, _ := newTestStorybook(t)

	rec := serveRequest(t, sb, http.MethodPut, "/storybook_presets/Button/A",
		map[string]any{"args": buttonArgs("AAA", 11, false)}, nil)
	assertStatus(t, rec, http.StatusCreated)
	rec = serveRequest(t, sb, http.MethodPut, "/storybook_presets/Button/B",
		map[string]any{"args": buttonArgs("BBB", 22, true)}, nil)
	assertStatus(t, rec, http.StatusCreated)

	cases := []struct {
		name       string
		wantRender string
		absent     string
	}{
		{"A", `label="AAA" count=11 enabled=false`, `label="BBB"`},
		{"B", `label="BBB" count=22 enabled=true`, `label="AAA"`},
	}
	for _, tc := range cases {
		rec := serveRequest(t, sb, http.MethodGet, "/storybook_preview/Button?preset="+tc.name, nil, nil)
		assertStatus(t, rec, http.StatusOK)
		body := rec.Body.String()
		if !strings.Contains(body, tc.wantRender) {
			t.Errorf("preset %s render missing %q; body=%s", tc.name, tc.wantRender, body)
		}
		if strings.Contains(body, tc.absent) {
			t.Errorf("preset %s switch leaked values from the other preset; body=%s", tc.name, body)
		}
	}
}

func TestPresetSwitch_ConcurrentReadsAlwaysConsistent(t *testing.T) {
	sb, _ := newTestStorybook(t)
	serveRequest(t, sb, http.MethodPut, "/storybook_presets/Button/A",
		map[string]any{"args": buttonArgs("AAA", 11, false)}, nil)
	serveRequest(t, sb, http.MethodPut, "/storybook_presets/Button/B",
		map[string]any{"args": buttonArgs("BBB", 22, true)}, nil)

	var wg sync.WaitGroup
	for goroutine := 0; goroutine < 16; goroutine++ {
		wg.Add(1)
		go func(goroutine int) {
			defer wg.Done()
			name := "A"
			if goroutine%2 == 0 {
				name = "B"
			}
			req := httptest.NewRequest(http.MethodGet, "/storybook_preview/Button?preset="+name, nil)
			rec := httptest.NewRecorder()
			sb.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Errorf("preset %s status=%d body=%s", name, rec.Code, rec.Body.String())
				return
			}
			body := rec.Body.String()
			hasA := strings.Contains(body, `label="AAA" count=11 enabled=false`)
			hasB := strings.Contains(body, `label="BBB" count=22 enabled=true`)
			if hasA == hasB {
				t.Errorf("concurrent switch returned a half-new/half-old or unknown snapshot for %s: %s", name, body)
			}
		}(goroutine)
	}
	wg.Wait()
}

func TestPreview_ForeignAndMalformedParametersReturnErrorNotBlank(t *testing.T) {
	sb, _ := newTestStorybook(t)

	// A Button parameter string pasted onto the Card component.
	rec := serveRequest(t, sb, http.MethodGet, "/storybook_preview/Card?title=Hi&label=stolen", nil, nil)
	assertStatus(t, rec, http.StatusBadRequest)
	body := rec.Body.String()
	if !strings.Contains(body, "unknown parameter") || !strings.Contains(body, "label") {
		t.Fatalf("foreign parameter error should name the unknown key; body=%s", body)
	}
	if rec.Body.Len() < 200 {
		t.Fatalf("error response looks blank or too short: %q", body)
	}
	if contentType := rec.Header().Get("Content-Type"); !strings.Contains(contentType, "text/html") {
		t.Fatalf("preview error should be HTML for the canvas, got Content-Type %q", contentType)
	}

	// All foreign keys are reported.
	rec = serveRequest(t, sb, http.MethodGet, "/storybook_preview/Card?label=X&count=1&enabled=true", nil, nil)
	assertStatus(t, rec, http.StatusBadRequest)
	for _, key := range []string{"label", "count", "enabled"} {
		if !strings.Contains(rec.Body.String(), key) {
			t.Fatalf("error page should mention unknown key %q; body=%s", key, rec.Body.String())
		}
	}

	// A matching parameter string still renders.
	rec = serveRequest(t, sb, http.MethodGet, "/storybook_preview/Button?label=Ok&count=2&enabled=true", nil, nil)
	assertStatus(t, rec, http.StatusOK)
	if !strings.Contains(rec.Body.String(), `label="Ok" count=2 enabled=true`) {
		t.Fatalf("valid query did not render expected output: %s", rec.Body.String())
	}

	// Unknown component keeps the existing 404 behaviour.
	rec = serveRequest(t, sb, http.MethodGet, "/storybook_preview/Unknown", nil, nil)
	assertStatus(t, rec, http.StatusNotFound)

	// A preset name that does not belong to this component's store gives a
	// clear 404 page instead of an empty render.
	rec = serveRequest(t, sb, http.MethodGet, "/storybook_preview/Button?preset=Ghost", nil, nil)
	assertStatus(t, rec, http.StatusNotFound)
	if !strings.Contains(rec.Body.String(), "Ghost") {
		t.Fatalf("missing preset error should name Ghost: %s", rec.Body.String())
	}

	// Malformed object JSON used to make reflection panic and the connection
	// close with an empty response; the preview guard now returns an error.
	rec = serveRequest(t, sb, http.MethodGet, "/storybook_preview/Options?options=%7Bbad", nil, nil)
	assertStatus(t, rec, http.StatusBadRequest)
	if rec.Body.Len() == 0 {
		t.Fatal("malformed object parameters produced a blank response")
	}

	// The server keeps serving valid requests after the bad one.
	rec = serveRequest(t, sb, http.MethodGet,
		"/storybook_preview/Options?options=%7B%22Theme%22%3A%22dark%22%2C%22Size%22%3A4%7D", nil, nil)
	assertStatus(t, rec, http.StatusOK)
	if !strings.Contains(rec.Body.String(), "OPTIONS theme=dark size=4") {
		t.Fatalf("valid object query did not render: %s", rec.Body.String())
	}

	// Object-typed preset values round-trip through the same query parser.
	rec = serveRequest(t, sb, http.MethodPut, "/storybook_presets/Options/Deep",
		map[string]any{"args": map[string]any{"options": map[string]any{"Theme": "night", "Size": 42}}}, nil)
	assertStatus(t, rec, http.StatusCreated)
	rec = serveRequest(t, sb, http.MethodGet, "/storybook_preview/Options?preset=Deep", nil, nil)
	assertStatus(t, rec, http.StatusOK)
	if !strings.Contains(rec.Body.String(), "OPTIONS theme=night size=42") {
		t.Fatalf("object preset did not apply through query path: %s", rec.Body.String())
	}
}

func TestPresetAPI_ValidationAndRouting(t *testing.T) {
	sb, _ := newTestStorybook(t)

	rec := serveRequest(t, sb, http.MethodPut, "/storybook_presets/Button/Bad",
		map[string]any{"args": map[string]any{"label": "x", "bogus": 1}}, nil)
	assertStatus(t, rec, http.StatusBadRequest)
	if !strings.Contains(rec.Body.String(), "unknown parameter") {
		t.Fatalf("expected validation error, got %s", rec.Body.String())
	}

	rec = serveRequest(t, sb, http.MethodPut, "/storybook_presets/Ghost/P",
		map[string]any{"args": map[string]any{}}, nil)
	assertStatus(t, rec, http.StatusNotFound)

	rec = serveRequest(t, sb, http.MethodGet, "/storybook_presets/Ghost", nil, nil)
	assertStatus(t, rec, http.StatusNotFound)

	rec = serveRequest(t, sb, http.MethodPut, "/storybook_presets/Button/P",
		map[string]any{"notArgs": true}, nil)
	assertStatus(t, rec, http.StatusBadRequest)

	rec = serveRequest(t, sb, http.MethodDelete, "/storybook_presets/Button", nil, nil)
	assertStatus(t, rec, http.StatusMethodNotAllowed)

	rec = serveRequest(t, sb, http.MethodGet, "/storybook_presets/Button/P/extra", nil, nil)
	assertStatus(t, rec, http.StatusNotFound)

	// A custom RoutePrefix is honoured by both preset and preview routes.
	sb.RoutePrefix = "/prod"
	rec = serveRequest(t, sb, http.MethodPut, "/prod/storybook_presets/Card/Keep",
		map[string]any{"args": map[string]any{"title": "Prefixed"}}, nil)
	assertStatus(t, rec, http.StatusCreated)
	rec = serveRequest(t, sb, http.MethodGet, "/prod/storybook_preview/Card?preset=Keep", nil, nil)
	assertStatus(t, rec, http.StatusOK)
	if !strings.Contains(rec.Body.String(), `title="Prefixed"`) {
		t.Fatalf("prefixed preview did not apply preset: %s", rec.Body.String())
	}
}

func TestLegacyPresetFiles_ReadAndUpgraded(t *testing.T) {
	dir := t.TempDir()

	legacyButton := `{
  "format": "templ-storybook-presets",
  "version": 1,
  "component": "Button",
  "presets": {
    "OldPrimary": { "label": "Legacy", "count": 5, "enabled": true }
  }
}`
	if err := os.WriteFile(filepath.Join(dir, "Button.json"), []byte(legacyButton), 0o644); err != nil {
		t.Fatal(err)
	}
	bareCard := `{ "Bare": { "title": "Bare Title" } }`
	if err := os.WriteFile(filepath.Join(dir, "Card.json"), []byte(bareCard), 0o644); err != nil {
		t.Fatal(err)
	}

	sb := New(WithPresetDir(dir))
	registerTestComponents(sb)

	rec := serveRequest(t, sb, http.MethodGet, "/storybook_presets/Button", nil, nil)
	assertStatus(t, rec, http.StatusOK)
	var listResponse struct {
		Presets []Preset `json:"presets"`
	}
	decodeResponseBody(t, rec, &listResponse)
	if len(listResponse.Presets) != 1 {
		t.Fatalf("legacy map presets not read: %+v", listResponse.Presets)
	}
	legacy := listResponse.Presets[0]
	if legacy.Name != "OldPrimary" || legacy.Revision != 1 {
		t.Fatalf("legacy preset identity/revision mismatch: %+v", legacy)
	}
	if legacy.Args["label"] != "Legacy" || legacy.Args["count"] != float64(5) || legacy.Args["enabled"] != true {
		t.Fatalf("legacy args mismatch: %#v", legacy.Args)
	}

	// Legacy data flows through the same preview parameter path.
	rec = serveRequest(t, sb, http.MethodGet, "/storybook_preview/Button?preset=OldPrimary", nil, nil)
	assertStatus(t, rec, http.StatusOK)
	if !strings.Contains(rec.Body.String(), `label="Legacy" count=5 enabled=true`) {
		t.Fatalf("legacy preset did not render: %s", rec.Body.String())
	}
	rec = serveRequest(t, sb, http.MethodGet, "/storybook_preview/Card?preset=Bare", nil, nil)
	assertStatus(t, rec, http.StatusOK)
	if !strings.Contains(rec.Body.String(), `title="Bare Title"`) {
		t.Fatalf("bare-map preset did not render: %s", rec.Body.String())
	}

	// Saving against the loaded legacy revision rewrites the file in the
	// current array format with bumped revision.
	rec = serveRequest(t, sb, http.MethodPut, "/storybook_presets/Button/OldPrimary",
		map[string]any{"args": buttonArgs("Upgraded", 6, false), "expectedRevision": 1}, nil)
	assertStatus(t, rec, http.StatusOK)
	var updated Preset
	decodeResponseBody(t, rec, &updated)
	if updated.Revision != 2 {
		t.Fatalf("upgraded revision = %d, want 2", updated.Revision)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "Button.json"))
	if err != nil {
		t.Fatal(err)
	}
	var document PresetDocument
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatalf("rewritten file is not a valid current document: %v\n%s", err, raw)
	}
	if document.SchemaVersion != presetSchemaVersion {
		t.Fatalf("schema version = %d, want %d", document.SchemaVersion, presetSchemaVersion)
	}
	if len(document.Presets) != 1 || document.Presets[0].Revision != 2 || document.Presets[0].Args["label"] != "Upgraded" {
		t.Fatalf("upgraded document mismatch: %+v", document.Presets)
	}
	if !strings.Contains(string(raw), `"presets": [`) {
		t.Fatalf("presets were not rewritten as an array: %s", raw)
	}
}

func TestDecodePresetDocument_LegacyShapes(t *testing.T) {
	cases := []struct {
		name string
		data string
		want []Preset
	}{
		{
			name: "current versioned array",
			data: `{"schemaVersion":2,"component":"Button","presets":[{"name":"A","revision":3,"args":{"label":"x"}}]}`,
			want: []Preset{{Name: "A", Revision: 3, Args: map[string]any{"label": "x"}}},
		},
		{
			name: "legacy object map of raw args",
			data: `{"version":1,"presets":{"A":{"label":"y"}}}`,
			want: []Preset{{Name: "A", Revision: 1, Args: map[string]any{"label": "y"}}},
		},
		{
			name: "legacy object map of preset wrappers",
			data: `{"presets":{"A":{"revision":2,"args":{"label":"z"}}}}`,
			want: []Preset{{Name: "A", Revision: 2, Args: map[string]any{"label": "z"}}},
		},
		{
			name: "bare name to args map",
			data: `{"A":{"label":"b"}}`,
			want: []Preset{{Name: "A", Revision: 1, Args: map[string]any{"label": "b"}}},
		},
		{
			name: "bare preset array",
			data: `[{"name":"A","args":{"label":"c"}}]`,
			want: []Preset{{Name: "A", Revision: 1, Args: map[string]any{"label": "c"}}},
		},
		{
			name: "empty document",
			data: `{}`,
			want: []Preset{},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := decodePresetDocument([]byte(tc.data), "Button")
			if err != nil {
				t.Fatalf("decode error: %v", err)
			}
			if diff := cmp.Diff(tc.want, doc.Presets); diff != "" {
				t.Fatalf("decoded presets mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestFilePresetStore_ConcurrentUpsertsDoNotCorrupt(t *testing.T) {
	store := NewFilePresetStore(t.TempDir())
	ctx := context.Background()

	var wg sync.WaitGroup
	for goroutine := 0; goroutine < 16; goroutine++ {
		wg.Add(1)
		go func(goroutine int) {
			defer wg.Done()
			for iteration := 0; iteration < 20; iteration++ {
				_, err := store.SavePreset(ctx, "Button", PresetInput{
					Name: "Race",
					Args: map[string]any{"goroutine": goroutine, "iteration": iteration},
				}, nil)
				if err != nil {
					t.Errorf("concurrent save failed: %v", err)
					return
				}
			}
		}(goroutine)
	}
	wg.Wait()

	presets, err := store.ListPresets(ctx, "Button")
	if err != nil {
		t.Fatal(err)
	}
	if len(presets) != 1 {
		t.Fatalf("expected exactly one Race preset, got %d: %+v", len(presets), presets)
	}
	if presets[0].Revision != 320 {
		t.Fatalf("revision = %d, want 320 (16 goroutines * 20 saves)", presets[0].Revision)
	}
}
