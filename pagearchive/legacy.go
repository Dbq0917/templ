package pagearchive

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

// LegacyPage is one article record decoded from the early monolithic archive.
type LegacyPage struct {
	URL        string
	Title      string
	HTML       string
	SavedAt    time.Time
	InstanceID string
}

// LegacyDecodeReport describes what the legacy decoder recovered.
type LegacyDecodeReport struct {
	Format    string
	Records   int
	Truncated bool
	Warnings  []string
}

// ImportError describes one legacy record that could not be imported.
type ImportError struct {
	Index  int    `json:"index"`
	URL    string `json:"url,omitempty"`
	Reason string `json:"reason"`
}

// ImportReport summarizes a legacy archive import.
type ImportReport struct {
	Source    string        `json:"source"`
	Format    string        `json:"format"`
	Total     int           `json:"total"`
	New       int           `json:"new"`
	Updated   int           `json:"updated"`
	Merged    int           `json:"merged"`
	Skipped   int           `json:"skipped"`
	Evicted   int           `json:"evicted"`
	Truncated bool          `json:"truncated"`
	Warnings  []string      `json:"warnings,omitempty"`
	Errors    []ImportError `json:"errors,omitempty"`
	URLs      []string      `json:"urls,omitempty"`
}

var legacyTimeLayouts = []string{
	time.RFC3339Nano,
	time.RFC3339,
	"2006-01-02 15:04:05",
	time.RFC1123,
	time.RFC1123Z,
	"2006-01-02",
}

func firstJSONString(m map[string]json.RawMessage, keys ...string) string {
	for _, key := range keys {
		raw, ok := m[key]
		if !ok {
			continue
		}
		var value string
		if err := json.Unmarshal(raw, &value); err == nil && strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func parseLegacyTime(value string) (time.Time, bool) {
	value = strings.TrimSpace(value)
	for _, layout := range legacyTimeLayouts {
		if parsed, err := time.Parse(layout, value); err == nil {
			return parsed, true
		}
	}
	return time.Time{}, false
}

// decodeLegacyRecord decodes one legacy page object, tolerating the field
// aliases used by the early archive writer.
func decodeLegacyRecord(raw json.RawMessage) (LegacyPage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return LegacyPage{}, err
	}
	page := LegacyPage{
		URL:        firstJSONString(fields, "url", "URL", "address", "link", "href", "canonical"),
		Title:      firstJSONString(fields, "title", "name", "subject", "article_title"),
		HTML:       firstJSONString(fields, "html", "content", "body", "page", "html_content", "full_html", "document"),
		InstanceID: firstJSONString(fields, "machine", "instance", "instance_id", "host", "node", "producer"),
	}
	for _, key := range []string{"saved_at", "savedAt", "saved_time", "save_time", "time", "date", "created_at", "createdAt", "published_at"} {
		rawTime, ok := fields[key]
		if !ok {
			continue
		}
		var text string
		if err := json.Unmarshal(rawTime, &text); err == nil {
			if parsed, ok := parseLegacyTime(text); ok {
				page.SavedAt = parsed
				break
			}
		}
	}
	return page, nil
}

// decodeArrayElements streams a JSON array of raw elements. When the archive
// was truncated mid-array (the old process was killed while writing the
// single file), every complete element before the break is returned and
// truncated is reported.
func decodeArrayElements(data []byte) ([]json.RawMessage, bool) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	first, err := decoder.Token()
	if err != nil {
		return nil, false
	}
	delim, ok := first.(json.Delim)
	if !ok || delim != '[' {
		return nil, false
	}
	var elements []json.RawMessage
	truncated := false
	for decoder.More() {
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			truncated = true
			break
		}
		elements = append(elements, raw)
	}
	if !truncated {
		if _, err := decoder.Token(); err != nil {
			truncated = true
		}
	}
	return elements, truncated
}

func decodeEnvelopeElements(data []byte) ([]json.RawMessage, bool) {
	var envelope struct {
		Pages   []json.RawMessage `json:"pages"`
		Records []json.RawMessage `json:"records"`
		Items   []json.RawMessage `json:"items"`
		Entries []json.RawMessage `json:"entries"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return nil, false
	}
	for _, candidates := range [][]json.RawMessage{envelope.Pages, envelope.Records, envelope.Items, envelope.Entries} {
		if len(candidates) > 0 {
			return candidates, true
		}
	}
	return nil, false
}

func decodeJSONLLines(data []byte) []json.RawMessage {
	var elements []json.RawMessage
	for _, line := range bytes.Split(data, []byte{'\n'}) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		elements = append(elements, append(json.RawMessage(nil), line...))
	}
	return elements
}

// DecodeLegacy reads an early monolithic archive. It accepts the documented
// magic-prefixed JSON array (LegacyFormatMagic), a bare JSON array, an object
// envelope with a pages/records/items/entries array, a single record object,
// and JSON Lines. A truncated array yields its complete prefix.
func DecodeLegacy(reader io.Reader) ([]LegacyPage, *LegacyDecodeReport, error) {
	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, nil, fmt.Errorf("read legacy archive: %w", err)
	}
	payload := data
	format := "json-array"
	if bytes.HasPrefix(payload, []byte(LegacyFormatMagic)) {
		payload = payload[len(LegacyFormatMagic):]
		format = "legacy-v1"
	} else if bytes.HasPrefix(bytes.TrimLeft(payload, whitespaceCutset), []byte("PAGEARCHIVE-LEGACY-V1")) {
		// Tolerate leading whitespace / CRLF before the marker.
		trimmedLeft := bytes.TrimLeft(payload, whitespaceCutset)
		rest := trimmedLeft[len("PAGEARCHIVE-LEGACY-V1"):]
		rest = bytes.TrimPrefix(rest, []byte("\r\n"))
		rest = bytes.TrimPrefix(rest, []byte("\n"))
		payload = rest
		format = "legacy-v1"
	}
	trimmed := bytes.TrimSpace(payload)
	report := &LegacyDecodeReport{Format: format}
	if len(trimmed) == 0 {
		return nil, report, fmt.Errorf("%w: archive is empty", ErrLegacyFormat)
	}

	var rawElements []json.RawMessage
	switch trimmed[0] {
	case '[':
		rawElements, report.Truncated = decodeArrayElements(trimmed)
	case '{':
		if elements, ok := decodeEnvelopeElements(trimmed); ok {
			rawElements = elements
			format += "-envelope"
			report.Format = format
		} else if _, recordErr := decodeLegacyRecord(trimmed); recordErr == nil {
			rawElements = []json.RawMessage{append(json.RawMessage(nil), trimmed...)}
			format += "-single"
			report.Format = format
		} else {
			rawElements = decodeJSONLLines(trimmed)
			format = "jsonl"
			report.Format = format
		}
	default:
		return nil, report, fmt.Errorf("%w: unexpected leading byte %q", ErrLegacyFormat, trimmed[0])
	}
	report.Records = len(rawElements)

	pages := make([]LegacyPage, 0, len(rawElements))
	for index, raw := range rawElements {
		page, decodeErr := decodeLegacyRecord(raw)
		if decodeErr != nil {
			report.Warnings = append(report.Warnings, fmt.Sprintf("record %d is not a JSON object: %v", index, decodeErr))
			continue
		}
		pages = append(pages, page)
	}
	return pages, report, nil
}

const whitespaceCutset = " \t\r\n"

// ImportLegacy decodes an early single-file archive and imports its pages into
// the new two-layer store. Valid records are committed through the same
// atomic, lock-protected, deduplicating path as live renders; records that are
// missing an address or body are skipped and reported individually. The import
// is idempotent: importing the same file again merges every identical page.
func (s *BaseStore) ImportLegacy(ctx context.Context, reader io.Reader, source string) (*ImportReport, error) {
	pages, decodeReport, err := DecodeLegacy(reader)
	if err != nil {
		return nil, err
	}
	report := &ImportReport{
		Source:    source,
		Format:    decodeReport.Format,
		Total:     decodeReport.Records,
		Truncated: decodeReport.Truncated,
		Warnings:  append([]string(nil), decodeReport.Warnings...),
	}
	for index, page := range pages {
		if _, canonicalErr := CanonicalURL(page.URL); canonicalErr != nil || strings.TrimSpace(page.HTML) == "" {
			report.Skipped++
			reason := "missing url or html"
			if canonicalErr != nil {
				reason = canonicalErr.Error()
			}
			report.Errors = append(report.Errors, ImportError{Index: index, URL: page.URL, Reason: reason})
			continue
		}
		snapshot := &Snapshot{
			URL:        page.URL,
			Title:      page.Title,
			HTML:       page.HTML,
			InstanceID: page.InstanceID,
		}
		if !page.SavedAt.IsZero() {
			snapshot.CreatedAt = page.SavedAt
		}
		result, commitErr := s.CommitSnapshot(ctx, snapshot)
		if commitErr != nil {
			report.Skipped++
			report.Errors = append(report.Errors, ImportError{Index: index, URL: page.URL, Reason: commitErr.Error()})
			continue
		}
		report.URLs = append(report.URLs, result.Entry.URL)
		switch result.Outcome {
		case OutcomeNew:
			report.New++
		case OutcomeUpdated:
			report.Updated++
		case OutcomeMerged:
			report.Merged++
		}
		report.Evicted += len(result.Evicted)
	}
	return report, nil
}

// ImportLegacyFile opens and imports a legacy archive file.
func (s *BaseStore) ImportLegacyFile(ctx context.Context, path string) (*ImportReport, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open legacy archive %s: %w", path, err)
	}
	defer func() { _ = file.Close() }()
	return s.ImportLegacy(ctx, file, path)
}
