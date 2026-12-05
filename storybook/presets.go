package storybook

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/natefinch/atomic"
)

// PresetQueryParam is the control query parameter that selects a saved preset
// when requesting a component preview. It is consumed by the preview wiring
// and never passed to the component constructor as an argument.
const PresetQueryParam = "preset"

const (
	presetFormatName    = "templ-storybook-presets"
	presetSchemaVersion = 2
	presetFileExt       = ".json"
	presetMaxBodyBytes  = 1 << 20
)

var (
	// ErrPresetNotFound is returned when a component has no preset with the
	// requested name.
	ErrPresetNotFound = errors.New("storybook: preset not found")
	// ErrPresetConflict is wrapped by ConflictError when an optimistic
	// revision check fails because another tab or process saved first.
	ErrPresetConflict = errors.New("storybook: preset revision conflict")
)

// Preset is one named, versioned set of component arguments. The Revision is
// the optimistic-concurrency token: a tab that loaded revision N can only
// save against N, and a stale write is rejected with a ConflictError.
type Preset struct {
	Name      string         `json:"name"`
	Revision  int64          `json:"revision"`
	Args      map[string]any `json:"args"`
	CreatedAt time.Time      `json:"createdAt"`
	UpdatedAt time.Time      `json:"updatedAt"`
}

// PresetDocument is the per-component file on disk. Each registered component
// gets its own document, so parameter sets can never be mixed between
// components by the storage layer.
type PresetDocument struct {
	Format        string    `json:"format"`
	SchemaVersion int       `json:"schemaVersion"`
	Component     string    `json:"component"`
	UpdatedAt     time.Time `json:"updatedAt"`
	Presets       []Preset  `json:"presets"`
}

// PresetInput is the user-supplied content of a preset create/update.
type PresetInput struct {
	Name string         `json:"name"`
	Args map[string]any `json:"args"`
}

// ConflictError reports a lost update. The current preset is carried back so
// the competing tab can show the collision and reload the latest values
// instead of silently overwriting them.
type ConflictError struct {
	Component string
	Name      string
	Expected  int64
	Current   Preset
}

func (e *ConflictError) Error() string {
	return fmt.Sprintf(
		"storybook: conflict saving preset %q for component %q: expected revision %d, current revision %d",
		e.Name, e.Component, e.Expected, e.Current.Revision,
	)
}

// Unwrap exposes ErrPresetConflict for errors.Is checks.
func (e *ConflictError) Unwrap() error { return ErrPresetConflict }

// PresetStore persists named parameter sets. The same store instance backs
// the preset management HTTP endpoints and the preset-aware preview path, so
// the place parameters are saved is exactly the place preview reads them
// from. Implementations must be safe for concurrent use.
type PresetStore interface {
	ListPresets(ctx context.Context, component string) ([]Preset, error)
	GetPreset(ctx context.Context, component, name string) (Preset, error)
	SavePreset(ctx context.Context, component string, input PresetInput, expectedRevision *int64) (Preset, error)
	DeletePreset(ctx context.Context, component, name string, expectedRevision *int64) error
}

// FilePresetStore stores one JSON document per component in Dir. Every
// read-modify-write takes the process-wide lock and re-reads the file from
// disk first, so writes from another server process (for example a restart
// on a different port) are not clobbered. Writes go through a temp file and
// atomic rename, so readers never observe a half-written document.
type FilePresetStore struct {
	dir string
	mu  sync.Mutex
	now func() time.Time
}

// NewFilePresetStore creates a file-backed store rooted at dir. The directory
// is created lazily on the first write.
func NewFilePresetStore(dir string) *FilePresetStore {
	return &FilePresetStore{dir: dir, now: time.Now}
}

// Dir returns the directory the store writes its per-component files into.
func (s *FilePresetStore) Dir() string { return s.dir }

func (s *FilePresetStore) currentTime() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// WithPresetDir configures the Storybook server to persist presets in dir.
// The directory is independent of the HTTP listen address, so restarting the
// service on another port keeps every saved preset.
func WithPresetDir(dir string) StorybookConfig {
	return func(sb *Storybook) {
		sb.Presets = NewFilePresetStore(dir)
	}
}

// WithPresetStore injects a custom PresetStore, for example an in-memory
// implementation used by tests or a remote-backed store.
func WithPresetStore(store PresetStore) StorybookConfig {
	return func(sb *Storybook) {
		sb.Presets = store
	}
}

// PresetPrefix returns the route prefix for preset management endpoints,
// honouring the Storybook RoutePrefix.
func (sh *Storybook) PresetPrefix() string {
	return path.Join(sh.RoutePrefix, "/storybook_presets")
}

func routeHasPrefix(requestPath, prefix string) bool {
	return requestPath == prefix || strings.HasPrefix(requestPath, prefix+"/")
}

// presetFilePath maps a component name to its data file. Component names are
// registered by the embedding application and may contain characters that are
// unsafe in file names; the mapping keeps readable characters and hashes the
// rest so the result always stays inside the store directory.
func (s *FilePresetStore) presetFilePath(component string) (string, error) {
	if strings.TrimSpace(component) == "" {
		return "", errors.New("storybook: component name is empty")
	}
	fileName := sanitizeComponentFileName(component) + presetFileExt
	target := filepath.Join(s.dir, fileName)
	rel, err := filepath.Rel(s.dir, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("storybook: invalid component name %q", component)
	}
	return target, nil
}

func sanitizeComponentFileName(component string) string {
	var b strings.Builder
	changed := false
	for _, r := range component {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
			changed = true
		}
	}
	name := b.String()
	if name == "" || name == "." || name == ".." {
		name = "component"
		changed = true
	}
	if changed || len(name) > 100 {
		sum := sha256.Sum256([]byte(component))
		if len(name) > 80 {
			name = name[:80]
		}
		return name + "-" + hex.EncodeToString(sum[:6])
	}
	return name
}

func newPresetDocument(component string) *PresetDocument {
	return &PresetDocument{
		Format:        presetFormatName,
		SchemaVersion: presetSchemaVersion,
		Component:     component,
		Presets:       []Preset{},
	}
}

func (doc *PresetDocument) touch(component string, now time.Time) {
	doc.Format = presetFormatName
	doc.SchemaVersion = presetSchemaVersion
	doc.Component = component
	doc.UpdatedAt = now
	if doc.Presets == nil {
		doc.Presets = []Preset{}
	}
	sort.SliceStable(doc.Presets, func(i, j int) bool {
		return doc.Presets[i].Name < doc.Presets[j].Name
	})
}

func (s *FilePresetStore) readDocument(component string) (*PresetDocument, string, error) {
	target, err := s.presetFilePath(component)
	if err != nil {
		return nil, "", err
	}
	data, err := os.ReadFile(target)
	if errors.Is(err, os.ErrNotExist) {
		return newPresetDocument(component), target, nil
	}
	if err != nil {
		return nil, target, fmt.Errorf("read presets for component %q: %w", component, err)
	}
	doc, err := decodePresetDocument(data, component)
	if err != nil {
		return nil, target, fmt.Errorf("parse preset file %s: %w", target, err)
	}
	return doc, target, nil
}

func (s *FilePresetStore) writeDocument(target string, doc *PresetDocument) error {
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return fmt.Errorf("create preset directory %q: %w", s.dir, err)
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return fmt.Errorf("encode presets: %w", err)
	}
	data = append(data, '\n')
	if err := atomic.WriteFile(target, bytes.NewReader(data)); err != nil {
		return fmt.Errorf("write preset file %q: %w", target, err)
	}
	return nil
}

// ListPresets returns all presets saved for a component, sorted by name.
// A component with no preset file returns an empty slice, not an error.
func (s *FilePresetStore) ListPresets(_ context.Context, component string) ([]Preset, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, _, err := s.readDocument(component)
	if err != nil {
		return nil, err
	}
	out := make([]Preset, len(doc.Presets))
	copy(out, doc.Presets)
	return out, nil
}

// GetPreset returns one preset by name.
func (s *FilePresetStore) GetPreset(_ context.Context, component, name string) (Preset, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, _, err := s.readDocument(component)
	if err != nil {
		return Preset{}, err
	}
	for _, preset := range doc.Presets {
		if preset.Name == name {
			return preset, nil
		}
	}
	return Preset{}, fmt.Errorf("%w: %q for component %q", ErrPresetNotFound, name, component)
}

// SavePreset creates the named preset (revision 1) or updates it. When
// expectedRevision is non-nil, the stored revision must match or the call
// fails with *ConflictError and leaves the file untouched.
func (s *FilePresetStore) SavePreset(_ context.Context, component string, input PresetInput, expectedRevision *int64) (Preset, error) {
	name := strings.TrimSpace(input.Name)
	if name == "" {
		return Preset{}, errors.New("storybook: preset name is required")
	}
	args := make(map[string]any, len(input.Args))
	for key, value := range input.Args {
		args[key] = value
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	doc, target, err := s.readDocument(component)
	if err != nil {
		return Preset{}, err
	}
	now := s.currentTime()

	for i := range doc.Presets {
		if doc.Presets[i].Name != name {
			continue
		}
		current := doc.Presets[i]
		if expectedRevision != nil && *expectedRevision != current.Revision {
			return Preset{}, &ConflictError{Component: component, Name: name, Expected: *expectedRevision, Current: current}
		}
		current.Args = args
		current.Revision++
		current.UpdatedAt = now
		if current.CreatedAt.IsZero() {
			current.CreatedAt = now
		}
		doc.Presets[i] = current
		doc.touch(component, now)
		if err := s.writeDocument(target, doc); err != nil {
			return Preset{}, err
		}
		return current, nil
	}

	if expectedRevision != nil && *expectedRevision != 0 {
		return Preset{}, &ConflictError{Component: component, Name: name, Expected: *expectedRevision, Current: Preset{Name: name}}
	}
	preset := Preset{
		Name:      name,
		Revision:  1,
		Args:      args,
		CreatedAt: now,
		UpdatedAt: now,
	}
	doc.Presets = append(doc.Presets, preset)
	doc.touch(component, now)
	if err := s.writeDocument(target, doc); err != nil {
		return Preset{}, err
	}
	return preset, nil
}

// DeletePreset removes a named preset. The revision check behaves like
// SavePreset; deleting a missing preset returns ErrPresetNotFound.
func (s *FilePresetStore) DeletePreset(_ context.Context, component, name string, expectedRevision *int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, target, err := s.readDocument(component)
	if err != nil {
		return err
	}
	index := -1
	for i := range doc.Presets {
		if doc.Presets[i].Name == name {
			index = i
			break
		}
	}
	if index < 0 {
		return fmt.Errorf("%w: %q for component %q", ErrPresetNotFound, name, component)
	}
	current := doc.Presets[index]
	if expectedRevision != nil && *expectedRevision != current.Revision {
		return &ConflictError{Component: component, Name: name, Expected: *expectedRevision, Current: current}
	}
	doc.Presets = append(doc.Presets[:index], doc.Presets[index+1:]...)
	doc.touch(component, s.currentTime())
	return s.writeDocument(target, doc)
}

// decodePresetDocument reads every on-disk preset shape the tool has used.
// The current shape is a versioned document with a "presets" array. Older
// files used a "presets" object keyed by name (whose values were either the
// raw argument map or a legacy preset wrapper), a bare name-to-args map, or a
// bare preset array. All of them decode into the current model; legacy
// presets receive revision 1 and are upgraded to the current format on the
// next write.
func decodePresetDocument(data []byte, component string) (*PresetDocument, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return newPresetDocument(component), nil
	}
	if trimmed[0] == '[' {
		var presets []Preset
		if err := json.Unmarshal(trimmed, &presets); err != nil {
			return nil, err
		}
		doc := newPresetDocument(component)
		doc.Presets = normalizePresets(presets)
		return doc, nil
	}

	var head struct {
		Format        string          `json:"format"`
		Version       int             `json:"version"`
		SchemaVersion int             `json:"schemaVersion"`
		Component     string          `json:"component"`
		UpdatedAt     time.Time       `json:"updatedAt"`
		Presets       json.RawMessage `json:"presets"`
	}
	if err := json.Unmarshal(trimmed, &head); err != nil {
		return nil, err
	}
	doc := newPresetDocument(component)
	if head.Format != "" {
		doc.Format = head.Format
	}
	switch {
	case head.SchemaVersion > 0:
		doc.SchemaVersion = head.SchemaVersion
	case head.Version > 0:
		doc.SchemaVersion = head.Version
	}
	if !head.UpdatedAt.IsZero() {
		doc.UpdatedAt = head.UpdatedAt
	}

	if len(head.Presets) > 0 {
		raw := bytes.TrimSpace(head.Presets)
		switch {
		case len(raw) > 0 && raw[0] == '[':
			var presets []Preset
			if err := json.Unmarshal(raw, &presets); err != nil {
				return nil, err
			}
			doc.Presets = normalizePresets(presets)
			return doc, nil
		case len(raw) > 0 && raw[0] == '{':
			legacy, err := decodeLegacyPresetMap(raw)
			if err != nil {
				return nil, err
			}
			doc.Presets = legacy
			sort.SliceStable(doc.Presets, func(i, j int) bool { return doc.Presets[i].Name < doc.Presets[j].Name })
			return doc, nil
		}
	}

	// Bare document: { "PresetName": { "arg": "value" } }.
	var bare map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &bare); err != nil {
		return nil, err
	}
	allObjects := len(bare) > 0
	for _, raw := range bare {
		item := bytes.TrimSpace(raw)
		if len(item) == 0 || item[0] != '{' {
			allObjects = false
			break
		}
	}
	if allObjects {
		presets, err := decodeLegacyPresetMap(trimmed)
		if err != nil {
			return nil, err
		}
		doc.Presets = presets
		sort.SliceStable(doc.Presets, func(i, j int) bool { return doc.Presets[i].Name < doc.Presets[j].Name })
	}
	return doc, nil
}

func decodeLegacyPresetMap(raw json.RawMessage) ([]Preset, error) {
	var byName map[string]json.RawMessage
	if err := json.Unmarshal(raw, &byName); err != nil {
		return nil, err
	}
	presets := make([]Preset, 0, len(byName))
	for name, item := range byName {
		preset, err := decodeLegacyPreset(name, item)
		if err != nil {
			return nil, err
		}
		presets = append(presets, preset)
	}
	return presets, nil
}

func decodeLegacyPreset(name string, raw json.RawMessage) (Preset, error) {
	var preset Preset
	if err := json.Unmarshal(raw, &preset); err == nil && preset.Args != nil {
		if preset.Name == "" {
			preset.Name = name
		}
		if preset.Revision == 0 {
			preset.Revision = 1
		}
		return preset, nil
	}
	var args map[string]any
	if err := json.Unmarshal(raw, &args); err != nil {
		return Preset{}, err
	}
	return Preset{Name: name, Revision: 1, Args: args}, nil
}

func normalizePresets(presets []Preset) []Preset {
	for i := range presets {
		if presets[i].Revision == 0 {
			presets[i].Revision = 1
		}
		if presets[i].Args == nil {
			presets[i].Args = map[string]any{}
		}
	}
	return presets
}

// ParamSchema is the ordered set of arguments a component accepts. It is the
// bridge between saved preset values and the Arg.Get query parsing used by the
// preview handler: presets are encoded to url.Values and then parsed by the
// exact same Arg.Get functions as address-bar query strings.
type ParamSchema struct {
	args   []Arg
	byName map[string]Arg
	order  []string
}

// NewParamSchema builds a schema from the component's Arg definitions.
func NewParamSchema(args []Arg) *ParamSchema {
	schema := &ParamSchema{
		args:   append([]Arg(nil), args...),
		byName: map[string]Arg{},
		order:  []string{},
	}
	for _, arg := range args {
		if arg.Name == "" {
			continue
		}
		schema.order = append(schema.order, arg.Name)
		schema.byName[arg.Name] = arg
	}
	return schema
}

// Names returns the declared argument names in declaration order.
func (s *ParamSchema) Names() []string {
	return append([]string(nil), s.order...)
}

// UnknownKeys returns query keys that are not declared component arguments.
// The preset control parameter is always ignored.
func (s *ParamSchema) UnknownKeys(query url.Values) []string {
	unknown := []string{}
	for key := range query {
		if key == PresetQueryParam {
			continue
		}
		if _, ok := s.byName[key]; !ok {
			unknown = append(unknown, key)
		}
	}
	sort.Strings(unknown)
	return unknown
}

// ValidateArgs rejects preset bodies that carry parameters the component does
// not declare, which is the server-side guard against saving a parameter set
// meant for another component.
func (s *ParamSchema) ValidateArgs(args map[string]any) error {
	unknown := []string{}
	for key := range args {
		if _, ok := s.byName[key]; !ok {
			unknown = append(unknown, key)
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	sort.Strings(unknown)
	return fmt.Errorf("unknown parameter(s) %s for this component; accepted parameters: %s",
		strings.Join(unknown, ", "), strings.Join(s.order, ", "))
}

// QueryForPreset renders the complete argument query for a preset: every
// declared argument is present, taking the saved value when the preset has
// one and the Arg default otherwise. Building the whole set in one step is
// what makes a preset switch atomic from the component's point of view.
func (s *ParamSchema) QueryForPreset(preset Preset) url.Values {
	query := url.Values{}
	for _, arg := range s.args {
		value := arg.Value
		if saved, ok := preset.Args[arg.Name]; ok {
			value = saved
		}
		query.Set(arg.Name, EncodeArgValue(arg, value))
	}
	return query
}

// PresetQuery encodes a preset without a schema using generic scalar/JSON
// encoding. It is only used when a handler was registered without Arg
// metadata.
func PresetQuery(preset Preset) url.Values {
	query := url.Values{}
	for name, value := range preset.Args {
		query.Set(name, EncodeGenericValue(value))
	}
	return query
}

// EncodeArgValue converts a typed preset value back into the query-string
// form expected by the Arg's Get function. Each built-in Arg constructor
// registers a matching encoder; custom Args fall back to generic encoding.
func EncodeArgValue(arg Arg, value any) string {
	if arg.encode != nil {
		return arg.encode(value)
	}
	return EncodeGenericValue(value)
}

// EncodeGenericValue encodes a JSON-decoded or Go-native value as a query
// parameter string that the built-in Arg.Get parsers understand.
func EncodeGenericValue(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return v
	case bool:
		return strconv.FormatBool(v)
	case int:
		return strconv.Itoa(v)
	case int8:
		return strconv.FormatInt(int64(v), 10)
	case int16:
		return strconv.FormatInt(int64(v), 10)
	case int32:
		return strconv.FormatInt(int64(v), 10)
	case int64:
		return strconv.FormatInt(v, 10)
	case uint:
		return strconv.FormatUint(uint64(v), 10)
	case uint64:
		return strconv.FormatUint(v, 10)
	case float32:
		return strconv.FormatFloat(float64(v), 'g', -1, 32)
	case float64:
		if v == math.Trunc(v) && !math.IsInf(v, 0) {
			return strconv.FormatInt(int64(v), 10)
		}
		return strconv.FormatFloat(v, 'g', -1, 64)
	case json.Number:
		return v.String()
	default:
		data, err := json.Marshal(v)
		if err != nil {
			return fmt.Sprint(v)
		}
		return string(data)
	}
}

type savePresetRequest struct {
	Name             string         `json:"name"`
	Args             map[string]any `json:"args"`
	ExpectedRevision *int64         `json:"expectedRevision"`
}

func (sh *Storybook) presetsHandler(w http.ResponseWriter, r *http.Request) {
	prefix := sh.PresetPrefix()
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, prefix), "/")
	var segments []string
	if rest != "" {
		segments = strings.Split(rest, "/")
	}
	for i, segment := range segments {
		if decoded, err := url.PathUnescape(segment); err == nil {
			segments[i] = decoded
		}
	}

	switch {
	case len(segments) == 0:
		sh.handlePresetCollection(w, r)
	case len(segments) == 1:
		component := segments[0]
		if _, ok := sh.Handlers[component]; !ok {
			writePresetJSONError(w, http.StatusNotFound, fmt.Sprintf("component %q is not registered", component))
			return
		}
		sh.handleComponentPresets(w, r, component)
	case len(segments) == 2:
		component, name := segments[0], segments[1]
		if _, ok := sh.Handlers[component]; !ok {
			writePresetJSONError(w, http.StatusNotFound, fmt.Sprintf("component %q is not registered", component))
			return
		}
		sh.handleNamedPreset(w, r, component, name)
	default:
		writePresetJSONError(w, http.StatusNotFound, "unknown presets route")
	}
}

func (sh *Storybook) handlePresetCollection(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writePresetJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if sh.Presets == nil {
		writePresetJSONError(w, http.StatusInternalServerError, "preset store is not configured")
		return
	}
	names := make([]string, 0, len(sh.Handlers))
	for name := range sh.Handlers {
		names = append(names, name)
	}
	sort.Strings(names)
	type componentPresets struct {
		Component string   `json:"component"`
		Presets   []Preset `json:"presets"`
	}
	components := make([]componentPresets, 0, len(names))
	for _, name := range names {
		presets, err := sh.Presets.ListPresets(r.Context(), name)
		if err != nil {
			sh.Log.Error("failed to list presets", slog.String("component", name), slog.Any("error", err))
			writePresetJSONError(w, http.StatusInternalServerError, fmt.Sprintf("failed to list presets for %q: %v", name, err))
			return
		}
		components = append(components, componentPresets{Component: name, Presets: presets})
	}
	writePresetJSON(w, http.StatusOK, map[string]any{"components": components})
}

func (sh *Storybook) handleComponentPresets(w http.ResponseWriter, r *http.Request, component string) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writePresetJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if sh.Presets == nil {
		writePresetJSONError(w, http.StatusInternalServerError, "preset store is not configured")
		return
	}
	presets, err := sh.Presets.ListPresets(r.Context(), component)
	if err != nil {
		sh.Log.Error("failed to list presets", slog.String("component", component), slog.Any("error", err))
		writePresetJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writePresetJSON(w, http.StatusOK, map[string]any{"component": component, "presets": presets})
}

func (sh *Storybook) handleNamedPreset(w http.ResponseWriter, r *http.Request, component, name string) {
	switch r.Method {
	case http.MethodGet:
		if sh.Presets == nil {
			writePresetJSONError(w, http.StatusInternalServerError, "preset store is not configured")
			return
		}
		preset, err := sh.Presets.GetPreset(r.Context(), component, name)
		if errors.Is(err, ErrPresetNotFound) {
			writePresetJSONError(w, http.StatusNotFound, err.Error())
			return
		}
		if err != nil {
			sh.Log.Error("failed to get preset", slog.String("component", component), slog.String("preset", name), slog.Any("error", err))
			writePresetJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writePresetJSON(w, http.StatusOK, preset)

	case http.MethodPut, http.MethodPost:
		sh.savePreset(w, r, component, name)

	case http.MethodDelete:
		sh.deletePreset(w, r, component, name)

	default:
		w.Header().Set("Allow", "GET, PUT, POST, DELETE")
		writePresetJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (sh *Storybook) savePreset(w http.ResponseWriter, r *http.Request, component, name string) {
	if sh.Presets == nil {
		writePresetJSONError(w, http.StatusInternalServerError, "preset store is not configured")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, presetMaxBodyBytes)
	var request savePresetRequest
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(&request); err != nil {
		writePresetJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON body: %v", err))
		return
	}
	if request.Args == nil {
		writePresetJSONError(w, http.StatusBadRequest, "request body must contain an \"args\" object")
		return
	}
	if schema := sh.schemas[component]; schema != nil {
		if err := schema.ValidateArgs(request.Args); err != nil {
			writePresetJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	expected := request.ExpectedRevision
	if expected == nil {
		expected = parseRevisionHeader(r.Header.Get("If-Match"))
	}
	preset, err := sh.Presets.SavePreset(r.Context(), component, PresetInput{Name: name, Args: request.Args}, expected)
	if err != nil {
		var conflict *ConflictError
		if errors.As(err, &conflict) {
			writePresetConflict(w, conflict)
			return
		}
		sh.Log.Error("failed to save preset", slog.String("component", component), slog.String("preset", name), slog.Any("error", err))
		writePresetJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	status := http.StatusOK
	if preset.Revision == 1 {
		status = http.StatusCreated
	}
	writePresetJSON(w, status, preset)
}

func (sh *Storybook) deletePreset(w http.ResponseWriter, r *http.Request, component, name string) {
	if sh.Presets == nil {
		writePresetJSONError(w, http.StatusInternalServerError, "preset store is not configured")
		return
	}
	var expected *int64
	if raw := r.URL.Query().Get("expectedRevision"); raw != "" {
		if revision, err := strconv.ParseInt(raw, 10, 64); err == nil {
			expected = &revision
		}
	}
	if expected == nil {
		expected = parseRevisionHeader(r.Header.Get("If-Match"))
	}
	err := sh.Presets.DeletePreset(r.Context(), component, name, expected)
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, ErrPresetNotFound):
		writePresetJSONError(w, http.StatusNotFound, err.Error())
	default:
		var conflict *ConflictError
		if errors.As(err, &conflict) {
			writePresetConflict(w, conflict)
			return
		}
		sh.Log.Error("failed to delete preset", slog.String("component", component), slog.String("preset", name), slog.Any("error", err))
		writePresetJSONError(w, http.StatusInternalServerError, err.Error())
	}
}

func parseRevisionHeader(value string) *int64 {
	value = strings.TrimSpace(value)
	value = strings.TrimPrefix(value, "W/")
	value = strings.Trim(value, `"`)
	if value == "" || value == "*" {
		return nil
	}
	revision, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return nil
	}
	return &revision
}

func writePresetJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writePresetJSONError(w http.ResponseWriter, status int, message string) {
	writePresetJSON(w, status, map[string]any{"error": message})
}

func writePresetConflict(w http.ResponseWriter, conflict *ConflictError) {
	writePresetJSON(w, http.StatusConflict, map[string]any{
		"error":            conflict.Error(),
		"conflict":         true,
		"component":        conflict.Component,
		"preset":           conflict.Name,
		"expectedRevision": conflict.Expected,
		"current":          conflict.Current,
	})
}

// previewGuardWriter tracks whether the response head has already been sent so
// a panic while invoking the component can still be turned into a clear error
// instead of a blank/closed connection.
type previewGuardWriter struct {
	http.ResponseWriter
	wroteHeader bool
}

func (w *previewGuardWriter) WriteHeader(status int) {
	w.wroteHeader = true
	w.ResponseWriter.WriteHeader(status)
}

func (w *previewGuardWriter) Write(data []byte) (int, error) {
	if !w.wroteHeader {
		w.wroteHeader = true
	}
	return w.ResponseWriter.Write(data)
}

// dispatchPreview validates the incoming parameters and wires the preset
// store into the existing NewHandler query parsing path. The registered
// handler is unchanged: preset values are encoded to url.Values and the
// request query is rewritten, so saved parameters go through exactly the
// same Arg.Get coercion as parameters typed into the address bar.
func (sh *Storybook) dispatchPreview(w http.ResponseWriter, r *http.Request, component string, handler http.Handler) {
	query := r.URL.Query()
	schema := sh.schemas[component]
	presetName := strings.TrimSpace(query.Get(PresetQueryParam))

	if presetName != "" {
		if sh.Presets == nil {
			writePreviewError(w, http.StatusInternalServerError, component, "preset store is not configured", schema)
			return
		}
		preset, err := sh.Presets.GetPreset(r.Context(), component, presetName)
		if errors.Is(err, ErrPresetNotFound) {
			writePreviewError(w, http.StatusNotFound, component,
				fmt.Sprintf("preset %q is not saved for component %q. A parameter string copied from another component cannot be applied here; choose a preset of this component or fix the query parameters.", presetName, component),
				schema)
			return
		}
		if err != nil {
			sh.Log.Error("failed to load preset for preview", slog.String("component", component), slog.String("preset", presetName), slog.Any("error", err))
			writePreviewError(w, http.StatusInternalServerError, component, fmt.Sprintf("failed to load preset %q: %v", presetName, err), schema)
			return
		}
		var effective url.Values
		if schema != nil {
			effective = schema.QueryForPreset(preset)
		} else {
			effective = PresetQuery(preset)
		}
		r = r.Clone(r.Context())
		r.URL.RawQuery = effective.Encode()
	} else if schema != nil {
		if unknown := schema.UnknownKeys(query); len(unknown) > 0 {
			writePreviewError(w, http.StatusBadRequest, component,
				fmt.Sprintf("the query contains unknown parameter(s) %s for component %q. Pasting a parameter string from another component would render an empty page, so the preview is rejected here. Accepted parameters: %s.",
					strings.Join(unknown, ", "), component, strings.Join(schema.Names(), ", ")),
				schema)
			return
		}
	}

	guard := &previewGuardWriter{ResponseWriter: w}
	defer func() {
		if recovered := recover(); recovered != nil {
			sh.Log.Error("preview rendering panicked",
				slog.String("component", component),
				slog.Any("panic", recovered))
			if !guard.wroteHeader {
				writePreviewError(guard, http.StatusBadRequest, component,
					fmt.Sprintf("the supplied parameters cannot be rendered by component %q: %v", component, recovered),
					schema)
			}
		}
	}()
	handler.ServeHTTP(guard, r)
}

// writePreviewError renders a small HTML error page. The preview response is
// injected into the Storybook canvas as HTML, so a readable error page keeps
// the preview from appearing blank when parameters are wrong or foreign.
func writePreviewError(w http.ResponseWriter, status int, component, message string, schema *ParamSchema) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	var accepted string
	if schema != nil && len(schema.Names()) > 0 {
		accepted = "<p>Accepted parameters: <code>" + html.EscapeString(strings.Join(schema.Names(), ", ")) + "</code></p>"
	}
	fmt.Fprintf(w, `<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><title>Preview error: %s</title>
<style>body{font:14px/1.6 system-ui,sans-serif;margin:2rem;color:#1f2937}code{background:#f3f4f6;padding:.1rem .35rem;border-radius:4px}h1{font-size:1.1rem} .box{border:1px solid #fca5a5;background:#fef2f2;padding:1rem 1.25rem;border-radius:8px;max-width:42rem}</style>
</head>
<body><div class="box">
<h1>Component preview failed for <code>%s</code></h1>
<p>%s</p>
%s
</div></body></html>`,
		html.EscapeString(component),
		html.EscapeString(component),
		html.EscapeString(message),
		accepted,
	)
}
