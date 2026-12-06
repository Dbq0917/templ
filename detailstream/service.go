package detailstream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config configures a streaming detail-page service.
type Config struct {
	Blocks      []Block
	Store       Store
	Pool        *Pool
	PageTimeout time.Duration
	InstanceID  string
	Lifecycle   context.Context
	Now         func() time.Time
	Logger      *slog.Logger
}

// Service renders ordered blocks and owns checkpoint recovery and handles.
type Service struct {
	blocks      []Block
	store       Store
	pool        *Pool
	pageTimeout time.Duration
	instanceID  string
	lifecycle   context.Context
	now         func() time.Time
	logger      *slog.Logger
}

// New validates configuration and creates a Service.
func New(cfg Config) (*Service, error) {
	if cfg.Store == nil {
		return nil, errors.New("detailstream: store is required")
	}
	if len(cfg.Blocks) == 0 {
		return nil, errors.New("detailstream: at least one block is required")
	}
	seen := make(map[string]struct{}, len(cfg.Blocks))
	for index, block := range cfg.Blocks {
		if err := block.validate(); err != nil {
			return nil, fmt.Errorf("block %d: %w", index, err)
		}
		if _, exists := seen[block.ID]; exists {
			return nil, fmt.Errorf("detailstream: duplicate block ID %q", block.ID)
		}
		seen[block.ID] = struct{}{}
	}

	pageTimeout := cfg.PageTimeout
	if pageTimeout <= 0 {
		pageTimeout = DefaultPageTimeout
	}
	pool := cfg.Pool
	if pool == nil {
		pool = NewPool(DefaultMaxActive)
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	lifecycle := cfg.Lifecycle
	if lifecycle == nil {
		lifecycle = context.Background()
	}
	instanceID := strings.TrimSpace(cfg.InstanceID)
	if instanceID == "" {
		host, err := os.Hostname()
		if err != nil || strings.TrimSpace(host) == "" {
			host = "detailstream-instance"
		}
		instanceID = host + "-" + strconv.Itoa(os.Getpid())
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}

	return &Service{
		blocks:      cfg.Blocks,
		store:       cfg.Store,
		pool:        pool,
		pageTimeout: pageTimeout,
		instanceID:  instanceID,
		lifecycle:   lifecycle,
		now:         now,
		logger:      logger,
	}, nil
}

// RegisterRoutes registers the detail page routes on mux.
func (s *Service) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /products/{id}/checkpoint", s.handleCheckpoint)
	mux.HandleFunc("GET /products/{id}/stream", s.handleStream)
	mux.HandleFunc("GET /products/{id}", s.handleSnapshot)
}

// Handler returns an http.Handler with all detail-stream routes.
func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	s.RegisterRoutes(mux)
	return mux
}

func (s *Service) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":          "ok",
		"instance_id":     s.instanceID,
		"active_handles":  s.pool.Active(),
		"handle_capacity": s.pool.Capacity(),
		"block_count":     len(s.blocks),
	})
}

func (s *Service) handleCheckpoint(w http.ResponseWriter, r *http.Request) {
	productID, ok := productIDFromRequest(w, r)
	if !ok {
		return
	}
	cp, err := s.store.Load(r.Context(), productID)
	if errors.Is(err, ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"state": "not_found", "product_id": productID})
		return
	}
	if err != nil {
		s.logger.Error("load checkpoint failed", "product_id", productID, "error", err)
		http.Error(w, "detail checkpoint unavailable", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, cp)
}

func (s *Service) handleSnapshot(w http.ResponseWriter, r *http.Request) {
	productID, ok := productIDFromRequest(w, r)
	if !ok {
		return
	}
	cp, err := s.store.Load(r.Context(), productID)
	if errors.Is(err, ErrNotFound) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		if err := RenderLanding(w, productID); err != nil {
			s.logger.Warn("write landing page failed", "error", err)
		}
		return
	}
	if err != nil {
		s.logger.Error("load snapshot checkpoint failed", "product_id", productID, "error", err)
		http.Error(w, "detail checkpoint unavailable", http.StatusInternalServerError)
		return
	}

	if cp.State == StateRunning {
		cp.State = StateIncomplete
		cp.Reason = ReasonRestart
		if cp.Message == "" {
			cp.Message = "the previous instance exited before completing the page"
		}
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Detail-State", string(cp.State))
	w.WriteHeader(http.StatusOK)

	if cp.State == StateComplete && cp.CompleteHTML != "" {
		_, _ = io.WriteString(w, cp.CompleteHTML)
		return
	}
	if err := RenderPage(w, productID, cp); err != nil {
		s.logger.Warn("write snapshot page failed", "product_id", productID, "error", err)
	}
}

func (s *Service) handleStream(w http.ResponseWriter, r *http.Request) {
	s.stream(w, r)
}

func (s *Service) stream(w http.ResponseWriter, r *http.Request) {
	productID, ok := productIDFromRequest(w, r)
	if !ok {
		return
	}

	handle, err := s.pool.Acquire(r.Context())
	if err != nil {
		http.Error(w, "detail stream handle unavailable", http.StatusServiceUnavailable)
		return
	}
	defer handle.Release()

	ctx, cancel := context.WithTimeout(r.Context(), s.pageTimeout)
	defer cancel()
	rw := &streamResponseWriter{ResponseWriter: w, cancel: cancel}

	var cp *Checkpoint
	defer func() {
		if recovered := recover(); recovered != nil {
			s.logger.Error("detail stream panicked", "product_id", productID, "panic", recovered)
			if cp == nil {
				cp = s.newCheckpoint(productID)
			}
			s.abortStream(r, rw, ctx, cp, ReasonRenderError, fmt.Errorf("render panic: %v", recovered))
		}
	}()

	stored, err := s.store.Load(ctx, productID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		s.logger.Error("load stream checkpoint failed", "product_id", productID, "error", err)
		http.Error(rw, "detail checkpoint unavailable", http.StatusInternalServerError)
		return
	}
	if stored == nil {
		cp = s.newCheckpoint(productID)
	} else {
		cp = stored.Clone()
	}
	if cp.ProductID != productID || !s.checkpointMatches(cp) {
		cp = s.newCheckpoint(productID)
	}
	if r.URL.Query().Get("restart") == "1" {
		cp = s.newCheckpoint(productID)
	}

	if cp.State == StateComplete && cp.CompleteHTML != "" && r.URL.Query().Get("restart") != "1" {
		rw.Header().Set("Content-Type", "text/html; charset=utf-8")
		rw.Header().Set("X-Detail-State", string(StateComplete))
		rw.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(rw, cp.CompleteHTML)
		return
	}

	if cp.State == StateRunning {
		cp.State = StateIncomplete
		cp.Reason = ReasonRestart
	}
	cp.InstanceID = s.instanceID
	if deadline, hasDeadline := ctx.Deadline(); hasDeadline {
		cp.DeadlineAt = &deadline
	}
	if err := s.saveCheckpoint(ctx, cp); err != nil {
		s.logger.Error("save initial checkpoint failed", "product_id", productID, "error", err)
		http.Error(rw, "detail checkpoint save failed", http.StatusInternalServerError)
		return
	}

	headStarted := false
	if cp.NextIndex == 0 {
		block := s.blocks[0]
		html, err := s.renderBlock(ctx, block)
		if err != nil {
			s.abortStream(r, rw, ctx, cp, s.classifyReason(r, ctx, err), err)
			return
		}
		record := s.newBlockRecord(0, block, html)
		cp.Blocks = append(cp.Blocks, record)
		cp.NextIndex = 1
		cp.Revision++
		cp.State = StateRunning
		if err := s.saveCheckpoint(ctx, cp); err != nil {
			s.abortStream(r, rw, ctx, cp, ReasonStoreError, err)
			return
		}
		if err := s.startStream(rw, productID); err != nil {
			s.abortStream(r, rw, ctx, cp, ReasonDisconnect, err)
			return
		}
		headStarted = true
		if err := writeBlock(rw, record); err != nil {
			s.abortStream(r, rw, ctx, cp, ReasonDisconnect, err)
			return
		}
		flushResponse(rw)
	} else {
		if err := s.startStream(rw, productID); err != nil {
			s.abortStream(r, rw, ctx, cp, ReasonDisconnect, err)
			return
		}
		headStarted = true
		for _, record := range cp.Blocks {
			if err := writeBlock(rw, record); err != nil {
				s.abortStream(r, rw, ctx, cp, ReasonDisconnect, err)
				return
			}
			flushResponse(rw)
		}
	}

	for cp.NextIndex < len(s.blocks) {
		if err := ctx.Err(); err != nil {
			s.abortStream(r, rw, ctx, cp, s.classifyReason(r, ctx, err), err)
			return
		}

		index := cp.NextIndex
		block := s.blocks[index]
		html, err := s.renderBlock(ctx, block)
		if err != nil {
			s.abortStream(r, rw, ctx, cp, s.classifyReason(r, ctx, err), err)
			return
		}

		record := s.newBlockRecord(index, block, html)
		cp.Blocks = append(cp.Blocks, record)
		cp.NextIndex = index + 1
		cp.Revision++
		cp.State = StateRunning
		cp.Reason = ""
		if err := s.saveCheckpoint(ctx, cp); err != nil {
			s.abortStream(r, rw, ctx, cp, ReasonStoreError, err)
			return
		}

		if !headStarted {
			if err := s.startStream(rw, productID); err != nil {
				s.abortStream(r, rw, ctx, cp, ReasonDisconnect, err)
				return
			}
			headStarted = true
		}
		if err := writeBlock(rw, record); err != nil {
			s.abortStream(r, rw, ctx, cp, ReasonDisconnect, err)
			return
		}
		flushResponse(rw)
	}

	if err := ctx.Err(); err != nil {
		s.abortStream(r, rw, ctx, cp, s.classifyReason(r, ctx, err), err)
		return
	}

	cp.State = StateComplete
	cp.Reason = ""
	cp.Message = ""
	cp.DeadlineAt = nil
	completeHTML, err := RenderPageString(cp.ProductID, cp)
	if err != nil {
		s.abortStream(r, rw, ctx, cp, ReasonRenderError, err)
		return
	}
	cp.CompleteHTML = completeHTML
	cp.Revision++
	if err := s.saveDetached(r, cp); err != nil {
		s.abortStream(r, rw, ctx, cp, ReasonStoreError, err)
		return
	}

	if err := writeStatusPanel(rw, cp); err != nil {
		s.logger.Debug("write completion status failed", "product_id", productID, "error", err)
		return
	}
	if err := writePageFooter(rw); err != nil {
		s.logger.Debug("write page footer failed", "product_id", productID, "error", err)
		return
	}
	flushResponse(rw)
}

func (s *Service) startStream(w *streamResponseWriter, productID string) error {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("X-Detail-State", "streaming")
	w.WriteHeader(http.StatusOK)
	return writePageHead(w, productID)
}

func (s *Service) abortStream(r *http.Request, w *streamResponseWriter, ctx context.Context, cp *Checkpoint, reason Reason, cause error) {
	if cp == nil {
		cp = s.newCheckpoint("unknown")
	}
	if reason == "" {
		reason = s.classifyReason(r, ctx, cause)
	}
	if errors.Is(cause, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		reason = ReasonTimeout
	} else if s.lifecycle.Err() != nil {
		reason = ReasonRestart
	} else if errors.Is(cause, context.Canceled) || r.Context().Err() != nil {
		reason = ReasonDisconnect
	}

	cp.State = StateIncomplete
	cp.Reason = reason
	if cause != nil {
		cp.Message = cause.Error()
	}
	cp.UpdatedAt = s.now()

	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), checkpointPersistTimeout)
	defer cancel()
	if err := s.store.Save(persistCtx, cp); err != nil {
		s.logger.Error("persist incomplete checkpoint failed", "product_id", cp.ProductID, "error", err)
	}

	if !w.headerWritten {
		if reason != ReasonDisconnect {
			http.Error(w, "detail page rendering failed", http.StatusInternalServerError)
		}
		return
	}
	if err := writeStatusPanel(w, cp); err != nil {
		return
	}
	_ = writePageFooter(w)
	flushResponse(w)
}

func (s *Service) newCheckpoint(productID string) *Checkpoint {
	now := s.now()
	return &Checkpoint{
		SchemaVersion: SchemaVersion,
		ProductID:     productID,
		TotalBlocks:   len(s.blocks),
		NextIndex:     0,
		State:         StateRunning,
		Blocks:        []BlockRecord{},
		Revision:      1,
		InstanceID:    s.instanceID,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
}

func (s *Service) checkpointMatches(cp *Checkpoint) bool {
	if cp.SchemaVersion != SchemaVersion || cp.TotalBlocks != len(s.blocks) {
		return false
	}
	if cp.NextIndex < 0 || cp.NextIndex > len(s.blocks) || len(cp.Blocks) != cp.NextIndex {
		return false
	}
	for index, record := range cp.Blocks {
		block := s.blocks[index]
		if record.Index != index || record.ID != block.ID || record.Title != block.Title {
			return false
		}
	}
	return true
}

func (s *Service) renderBlock(ctx context.Context, block Block) (string, error) {
	var buffer bytes.Buffer
	if err := block.Component.Render(ctx, &buffer); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return buffer.String(), nil
}

func (s *Service) newBlockRecord(index int, block Block, html string) BlockRecord {
	return BlockRecord{
		Index:      index,
		ID:         block.ID,
		Title:      block.Title,
		HTML:       html,
		RenderedAt: s.now(),
	}
}

func (s *Service) saveCheckpoint(ctx context.Context, cp *Checkpoint) error {
	cp.UpdatedAt = s.now()
	return s.store.Save(ctx, cp)
}

func (s *Service) saveDetached(r *http.Request, cp *Checkpoint) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), checkpointPersistTimeout)
	defer cancel()
	return s.saveCheckpoint(ctx, cp)
}

func (s *Service) classifyReason(r *http.Request, ctx context.Context, err error) Reason {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return ReasonTimeout
	}
	if s.lifecycle.Err() != nil {
		return ReasonRestart
	}
	if errors.Is(err, context.Canceled) || r.Context().Err() != nil {
		return ReasonDisconnect
	}
	return ReasonRenderError
}

func productIDFromRequest(w http.ResponseWriter, r *http.Request) (string, bool) {
	productID := r.PathValue("id")
	if !ValidProductID(productID) {
		http.Error(w, "invalid product id", http.StatusBadRequest)
		return "", false
	}
	return productID, true
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

type streamResponseWriter struct {
	http.ResponseWriter
	cancel        context.CancelFunc
	headerWritten bool
}

func (w *streamResponseWriter) WriteHeader(statusCode int) {
	w.headerWritten = true
	w.ResponseWriter.WriteHeader(statusCode)
}

func (w *streamResponseWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	if err != nil && w.cancel != nil {
		w.cancel()
	}
	return n, err
}

func (w *streamResponseWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

type responseFlusher interface {
	Flush()
}

func flushResponse(w io.Writer) {
	if flusher, ok := w.(responseFlusher); ok {
		flusher.Flush()
	}
}
