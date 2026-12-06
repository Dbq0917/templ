package pagearchive

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// RegisterRoutes mounts the archive HTTP API on mux:
//
//	GET  /healthz   - liveness and instance identity
//	GET  /stats     - counters and base-layer statistics
//	GET  /queue     - arrival-ordered queue and warm cache view
//	GET  /page?url= - serve one complete archived page (renders on miss)
//	POST /preheat   - enqueue a batch as {"urls":[...]} (or form urls=)
//	POST /import    - import a legacy monolithic archive body
//	GET  /          - small status/usage page
func (a *Archive) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /healthz", a.handleHealth)
	mux.HandleFunc("GET /stats", a.handleStats)
	mux.HandleFunc("GET /queue", a.handleQueue)
	mux.HandleFunc("GET /page", a.handlePage)
	mux.HandleFunc("POST /preheat", a.handlePreheat)
	mux.HandleFunc("POST /import", a.handleImport)
	mux.HandleFunc("GET /", a.handleIndex)
}

// Handler returns an http.Handler with all archive routes registered.
func (a *Archive) Handler() http.Handler {
	mux := http.NewServeMux()
	a.RegisterRoutes(mux)
	return mux
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	_ = encoder.Encode(value)
}

func writeErrorJSON(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

func (a *Archive) handleHealth(w http.ResponseWriter, _ *http.Request) {
	pending, running, done, failed := a.queue.Counts()
	writeJSON(w, http.StatusOK, map[string]any{
		"status":        "ok",
		"instance_id":   a.instanceID,
		"workers":       a.workers,
		"queue_pending": pending,
		"queue_running": running,
		"queue_done":    done,
		"queue_failed":  failed,
		"warm_entries":  a.warm.Len(),
		"closed":        a.closed.Load(),
	})
}

func (a *Archive) handleStats(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, a.Stats(r.Context()))
}

func (a *Archive) handleQueue(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"arrival_order": a.queue.Order(),
		"jobs":          a.queue.Snapshot(),
		"warm_order":    a.warm.Order(),
		"warm":          a.warm.Snapshot(),
	})
}

func (a *Archive) handlePage(w http.ResponseWriter, r *http.Request) {
	rawURL := strings.TrimSpace(r.URL.Query().Get("url"))
	if rawURL == "" {
		writeErrorJSON(w, http.StatusBadRequest, "missing required query parameter: url")
		return
	}
	snapshot, source, err := a.Ensure(r.Context(), rawURL)
	if err != nil {
		switch {
		case errors.Is(err, ErrInvalidURL):
			writeErrorJSON(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, ErrRendererUnavailable):
			writeErrorJSON(w, http.StatusServiceUnavailable, err.Error())
		case errors.Is(err, ErrClosed):
			writeErrorJSON(w, http.StatusServiceUnavailable, err.Error())
		default:
			a.logger.Error("serve archived page failed", "url", rawURL, "error", err)
			writeErrorJSON(w, http.StatusInternalServerError, "failed to prepare archived page")
		}
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Page-Archive", "pagearchive")
	w.Header().Set("X-Page-Source", string(source))
	w.Header().Set("X-Page-Key", snapshot.Key)
	w.Header().Set("X-Arrival-Seq", strconv.FormatUint(snapshot.ArrivalSeq, 10))
	w.Header().Set("X-Page-Revision", strconv.FormatUint(snapshot.Revision, 10))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(snapshot.HTML))
}

type preheatRequest struct {
	URLs []string `json:"urls"`
	Wait bool     `json:"wait"`
}

func (a *Archive) handlePreheat(w http.ResponseWriter, r *http.Request) {
	var urls []string
	wait := r.URL.Query().Get("wait") == "1" || r.URL.Query().Get("wait") == "true"

	contentType := r.Header.Get("Content-Type")
	if strings.Contains(contentType, "application/json") {
		body, err := readLimited(r)
		if err != nil {
			writeErrorJSON(w, http.StatusRequestEntityTooLarge, err.Error())
			return
		}
		var request preheatRequest
		if err := json.Unmarshal(body, &request); err == nil && len(request.URLs) > 0 {
			urls = request.URLs
			wait = wait || request.Wait
		} else {
			var plain []string
			if err := json.Unmarshal(body, &plain); err == nil {
				urls = plain
			}
		}
	} else {
		if err := r.ParseForm(); err == nil {
			urls = append(urls, r.Form["urls"]...)
		}
	}
	urls = normalizeURLList(urls)
	if len(urls) == 0 {
		writeErrorJSON(w, http.StatusBadRequest, "provide at least one url via JSON {\"urls\":[...]} or form field urls")
		return
	}

	if wait {
		report, err := a.Preheat(r.Context(), urls)
		if err != nil {
			writeErrorJSON(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, report)
		return
	}
	if err := a.Start(); err != nil {
		writeErrorJSON(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	jobs := a.Enqueue(urls...)
	views := make([]JobView, 0, len(jobs))
	for _, job := range jobs {
		views = append(views, job.view())
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"enqueued":      views,
		"arrival_order": a.queue.Order(),
		"status_url":    "/queue",
	})
}

func (a *Archive) handleImport(w http.ResponseWriter, r *http.Request) {
	report, err := a.store.ImportLegacy(r.Context(), r.Body, "http-upload")
	if err != nil {
		if errors.Is(err, ErrLegacyFormat) {
			writeErrorJSON(w, http.StatusBadRequest, err.Error())
			return
		}
		a.logger.Error("legacy import failed", "error", err)
		writeErrorJSON(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, report)
}

func (a *Archive) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(indexPageHTML(a.instanceID)))
}

func normalizeURLList(input []string) []string {
	out := make([]string, 0, len(input))
	seen := map[string]struct{}{}
	for _, raw := range input {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if _, ok := seen[raw]; ok {
			continue
		}
		seen[raw] = struct{}{}
		out = append(out, raw)
	}
	return out
}

func readLimited(r *http.Request) ([]byte, error) {
	// Legacy import/preheat bodies are bounded to 64 MiB for the HTTP API.
	const maxBody = 64 << 20
	return io.ReadAll(io.LimitReader(r.Body, maxBody))
}
