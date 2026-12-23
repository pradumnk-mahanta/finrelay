package server

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/pradumnk-mahanta/finrelay/internal/config"
	"github.com/pradumnk-mahanta/finrelay/internal/crypto"
	"github.com/pradumnk-mahanta/finrelay/internal/store"
)

// NewDeliveryServer builds the isolated Delivery HTTP server serving only Stremio protocol
// routes, proxy routes, and /health. Admin UI/API handlers must never be registered here.
func NewDeliveryServer(cfg *config.Config, st *store.Store, logger *slog.Logger, version string) *http.Server {
	mux := NewDeliveryMux(st, logger, version)
	return &http.Server{
		Addr:              cfg.DeliveryAddr(),
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		// WriteTimeout is intentionally omitted so long-running media proxy streams are not cut off.
	}
}

// NewDeliveryMux creates the Delivery HTTP handler mux.
func NewDeliveryMux(st *store.Store, logger *slog.Logger, version string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", handleHealth(st, version))
	return requestLogger(logger, "delivery", redactDeliveryPath, withCORS(mux))
}

func handleHealth(st *store.Store, version string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		dbStatus := "ok"
		status := http.StatusOK
		overall := "ok"
		if err := st.Ping(r.Context()); err != nil {
			dbStatus = "error"
			overall = "degraded"
			status = http.StatusServiceUnavailable
		}
		writeJSON(w, status, map[string]string{
			"status":  overall,
			"version": version,
			"db":      dbStatus,
		})
	}
}

func withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Range, If-Range, If-None-Match, If-Modified-Since")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// redactDeliveryPath replaces the first path segment on non-/health routes so per-user
// manifest tokens are never written to logs.
func redactDeliveryPath(path string) string {
	if path == "/health" || path == "/" {
		return path
	}
	trimmed := strings.TrimPrefix(path, "/")
	seg, rest, hasRest := strings.Cut(trimmed, "/")
	redacted := crypto.RedactToken(seg)
	if !hasRest {
		return "/" + redacted
	}
	return "/" + redacted + "/" + rest
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}

func requestLogger(logger *slog.Logger, surface string, sanitizePath func(string) string, next http.Handler) http.Handler {
	if logger == nil {
		logger = slog.Default()
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		reqID := newRequestID()
		w.Header().Set("X-Request-Id", reqID)

		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)

		path := r.URL.Path
		if sanitizePath != nil {
			path = sanitizePath(path)
		}
		logger.Debug("http request",
			"surface", surface,
			"request_id", reqID,
			"method", r.Method,
			"path", path,
			"status", rec.status,
			"duration_ms", time.Since(start).Milliseconds(),
		)
	})
}

func newRequestID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "unknown"
	}
	return hex.EncodeToString(b[:])
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
