package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/yaswanthvuppala/url-shortener/internal/cache"
	"github.com/yaswanthvuppala/url-shortener/internal/models"
)

// URLRepository defines the storage operations required by Handler.
type URLRepository interface {
	CreateURL(ctx context.Context, shortCode, longURL string) error
	GetByShortCode(ctx context.Context, shortCode string) (*models.URLMapping, error)
	IncrementClicks(ctx context.Context, shortCode string) error
	BatchIncrementClicks(ctx context.Context, deltas map[string]int64) error
	ShortCodeExists(ctx context.Context, shortCode string) (bool, error)
}

// Handler contains all HTTP handler dependencies.
type Handler struct {
	repo          URLRepository
	cache         cache.Cacher
	baseURL       string
	staticFS      fs.FS
	sfGroup       singleflight.Group
	clickMu       sync.Mutex
	pendingClicks map[string]int64
	flushMu       sync.Mutex
}

// NewHandler creates a new Handler instance.
func NewHandler(repo URLRepository, c cache.Cacher, baseURL string, staticFS fs.FS) *Handler {
	return &Handler{
		repo:          repo,
		cache:         c,
		baseURL:       strings.TrimRight(baseURL, "/"),
		staticFS:      staticFS,
		pendingClicks: make(map[string]int64),
	}
}

// Routes constructs and registers all application routes using Go 1.22+ ServeMux.
func (h *Handler) Routes() *http.ServeMux {
	mux := http.NewServeMux()

	// Web UI
	mux.HandleFunc("GET /{$}", h.ServeRoot)

	// Utility & Documentation
	mux.HandleFunc("GET /health", h.HealthCheck)
	mux.HandleFunc("GET /docs", h.ServeDocs)

	// API Endpoints
	mux.HandleFunc("POST /shorten", h.ShortenURL)
	mux.HandleFunc("GET /analytics/{short_code}", h.GetAnalytics)
	mux.HandleFunc("GET /{short_code}", h.RedirectToLongURL)

	return mux
}

// ServeRoot serves the embedded static index.html file.
func (h *Handler) ServeRoot(w http.ResponseWriter, r *http.Request) {
	if h.staticFS == nil {
		RespondError(w, http.StatusNotFound, "Static assets not available")
		return
	}

	data, err := fs.ReadFile(h.staticFS, "index.html")
	if err != nil {
		log.Printf("Failed reading embedded index.html: %v", err)
		RespondError(w, http.StatusNotFound, "Frontend index.html not found")
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// HealthCheck returns a basic JSON status for container health monitors.
func (h *Handler) HealthCheck(w http.ResponseWriter, r *http.Request) {
	RespondJSON(w, http.StatusOK, map[string]string{
		"status": "healthy",
	})
}

// ServeDocs provides an overview of available endpoints for developers.
func (h *Handler) ServeDocs(w http.ResponseWriter, r *http.Request) {
	RespondJSON(w, http.StatusOK, map[string]any{
		"title":       "URL Shortener API",
		"description": "Standard Go URL Shortener Service (CGO-free)",
		"endpoints": []map[string]string{
			{"method": "GET", "path": "/", "description": "Web Interface"},
			{"method": "POST", "path": "/shorten", "description": "Create shortened URL"},
			{"method": "GET", "path": "/{short_code}", "description": "307 redirect to target URL"},
			{"method": "GET", "path": "/analytics/{short_code}", "description": "Get analytics and click counts"},
			{"method": "GET", "path": "/health", "description": "Health status probe"},
		},
	})
}

// ShortenURL handles creating a shortened URL.
func (h *Handler) ShortenURL(w http.ResponseWriter, r *http.Request) {
	var req models.ShortenRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		RespondError(w, http.StatusBadRequest, "Invalid JSON request body")
		return
	}

	validatedURL, err := ValidateURL(req.LongURL)
	if err != nil {
		RespondError(w, http.StatusBadRequest, err.Error())
		return
	}

	ctx := r.Context()
	var shortCode string
	var created bool

	// Retry loop for collisions (up to 10 attempts)
	for attempt := 0; attempt < 10; attempt++ {
		code, genErr := GenerateShortCode(6)
		if genErr != nil {
			log.Printf("Error generating short code: %v", genErr)
			continue
		}

		exists, existErr := h.repo.ShortCodeExists(ctx, code)
		if existErr != nil {
			log.Printf("Error checking short code existence: %v", existErr)
			continue
		}
		if exists {
			continue // collision, retry
		}

		if insErr := h.repo.CreateURL(ctx, code, validatedURL.String()); insErr != nil {
			log.Printf("Insert conflict for code %s: %v", code, insErr)
			continue
		}

		shortCode = code
		created = true
		break
	}

	if !created {
		RespondError(w, http.StatusInternalServerError, "Could not generate unique short code")
		return
	}

	// Write-through cache with 24-hour TTL (86400s)
	if h.cache != nil {
		h.cache.Set(ctx, shortCode, validatedURL.String(), 24*time.Hour)
	}

	shortURL := fmt.Sprintf("%s/%s", h.baseURL, shortCode)
	RespondJSON(w, http.StatusCreated, models.ShortenResponse{
		ShortURL: shortURL,
	})
}

// RedirectToLongURL handles resolving the short code and redirecting to the target URL.
func (h *Handler) RedirectToLongURL(w http.ResponseWriter, r *http.Request) {
	shortCode := strings.TrimSpace(r.PathValue("short_code"))
	if shortCode == "" {
		RespondError(w, http.StatusNotFound, "Short URL not found")
		return
	}

	ctx := r.Context()

	// 1. Try cache lookup first (Cache Hit)
	if h.cache != nil {
		if cachedURL, hit := h.cache.Get(ctx, shortCode); hit && cachedURL != "" {
			h.recordClick(shortCode)
			http.Redirect(w, r, cachedURL, http.StatusTemporaryRedirect)
			return
		}
	}

	// 2. Cache Miss: Deduplicate DB lookup + cache fill using singleflight
	lookupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()

	val, err, _ := h.sfGroup.Do(shortCode, func() (any, error) {
		if h.cache != nil {
			if cachedURL, hit := h.cache.Get(lookupCtx, shortCode); hit && cachedURL != "" {
				return cachedURL, nil
			}
		}

		mapping, dbErr := h.repo.GetByShortCode(lookupCtx, shortCode)
		if dbErr != nil {
			return "", dbErr
		}

		if h.cache != nil {
			h.cache.Set(lookupCtx, shortCode, mapping.LongURL, 24*time.Hour)
		}
		return mapping.LongURL, nil
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			RespondError(w, http.StatusNotFound, "Short URL not found")
			return
		}
		log.Printf("Database lookup error for %s: %v", shortCode, err)
		RespondError(w, http.StatusInternalServerError, "Internal database error")
		return
	}

	longURL, _ := val.(string)
	h.recordClick(shortCode)

	// 307 Temporary Redirect
	http.Redirect(w, r, longURL, http.StatusTemporaryRedirect)
}

// GetAnalytics returns click counts (persisted DB + unflushed Redis/buffer deltas) and creation timestamp.
func (h *Handler) GetAnalytics(w http.ResponseWriter, r *http.Request) {
	shortCode := strings.TrimSpace(r.PathValue("short_code"))
	if shortCode == "" {
		RespondError(w, http.StatusNotFound, "Short URL not found")
		return
	}

	ctx := r.Context()
	mapping, err := h.repo.GetByShortCode(ctx, shortCode)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			RespondError(w, http.StatusNotFound, "Short URL not found")
			return
		}
		log.Printf("Analytics DB error for %s: %v", shortCode, err)
		RespondError(w, http.StatusInternalServerError, "Internal database error")
		return
	}

	totalClicks := mapping.Clicks + h.pendingClickCount(ctx, shortCode)

	RespondJSON(w, http.StatusOK, models.AnalyticsResponse{
		ShortCode: mapping.ShortCode,
		LongURL:   mapping.LongURL,
		Clicks:    totalClicks,
		CreatedAt: mapping.CreatedAt,
	})
}

func (h *Handler) recordClick(shortCode string) {
	h.clickMu.Lock()
	h.pendingClicks[shortCode]++
	h.clickMu.Unlock()
}

func (h *Handler) pendingClickCount(ctx context.Context, shortCode string) int64 {
	h.clickMu.Lock()
	localDelta := h.pendingClicks[shortCode]
	h.clickMu.Unlock()

	var redisDelta int64
	if h.cache != nil {
		redisDelta = h.cache.GetClickDelta(ctx, shortCode)
	}
	return localDelta + redisDelta
}

func (h *Handler) swapPendingClicks() map[string]int64 {
	h.clickMu.Lock()
	defer h.clickMu.Unlock()
	if len(h.pendingClicks) == 0 {
		return nil
	}
	batch := h.pendingClicks
	h.pendingClicks = make(map[string]int64)
	return batch
}

func (h *Handler) requeueClicks(batch map[string]int64) {
	if len(batch) == 0 {
		return
	}
	h.clickMu.Lock()
	for code, delta := range batch {
		if delta > 0 {
			h.pendingClicks[code] += delta
		}
	}
	h.clickMu.Unlock()
}

// flushLocalToCache pipelines locally buffered clicks to Redis, or directly to DB if Redis is unavailable.
func (h *Handler) flushLocalToCache(ctx context.Context) error {
	batch := h.swapPendingClicks()
	if len(batch) == 0 {
		return nil
	}

	if h.cache != nil {
		if err := h.cache.IncrClicksBatch(ctx, batch); err == nil {
			return nil
		}
	}

	if err := h.repo.BatchIncrementClicks(ctx, batch); err != nil {
		h.requeueClicks(batch)
		return err
	}
	return nil
}

// FlushClicks flushes buffered clicks to Redis and drains all Redis click deltas into the database.
func (h *Handler) FlushClicks(ctx context.Context) error {
	h.flushMu.Lock()
	defer h.flushMu.Unlock()

	if err := h.flushLocalToCache(ctx); err != nil {
		return err
	}

	if h.cache == nil {
		return nil
	}

	deltas, err := h.cache.DrainClickDeltas(ctx)
	if err != nil {
		return err
	}
	if len(deltas) == 0 {
		return nil
	}

	if err := h.repo.BatchIncrementClicks(ctx, deltas); err != nil {
		// Requeue locally so clicks are preserved for the next flush attempt
		h.requeueClicks(deltas)
		return err
	}
	return nil
}

// StartClickFlusher runs periodic background click batching (to Redis every 50ms)
// and drains Redis deltas into the database every dbFlushInterval until ctx is canceled.
func (h *Handler) StartClickFlusher(ctx context.Context, dbFlushInterval time.Duration) {
	if dbFlushInterval <= 0 {
		dbFlushInterval = 5 * time.Second
	}

	redisTicker := time.NewTicker(50 * time.Millisecond)
	dbTicker := time.NewTicker(dbFlushInterval)
	defer redisTicker.Stop()
	defer dbTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-redisTicker.C:
			flushCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			if err := h.flushLocalToCache(flushCtx); err != nil {
				log.Printf("Warning: click cache batch flush error: %v", err)
			}
			cancel()
		case <-dbTicker.C:
			flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			if err := h.FlushClicks(flushCtx); err != nil {
				log.Printf("Warning: click DB batch flush error: %v", err)
			}
			cancel()
		}
	}
}
