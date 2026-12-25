package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/pradumnk-mahanta/finrelay/src/config"
	"github.com/pradumnk-mahanta/finrelay/src/crypto"
	"github.com/pradumnk-mahanta/finrelay/src/jellyfin"
	"github.com/pradumnk-mahanta/finrelay/src/playback"
	"github.com/pradumnk-mahanta/finrelay/src/proxy"
	"github.com/pradumnk-mahanta/finrelay/src/resolver"
	"github.com/pradumnk-mahanta/finrelay/src/store"
	"github.com/pradumnk-mahanta/finrelay/src/stremio"
	"github.com/pradumnk-mahanta/finrelay/src/web"
)

// NewDeliveryServer builds the isolated Delivery HTTP server serving only Stremio protocol
// routes, AIOStreams watch_state push routes, zero-SSRF proxy routes, and /health.
// Admin UI/API handlers must never be registered here.
func NewDeliveryServer(
	cfg *config.Config,
	st *store.Store,
	jf *jellyfin.Client,
	res *resolver.Resolver,
	tracker *playback.Tracker,
	proxySvc *proxy.Service,
	cache *DeliveryCache,
	logger *slog.Logger,
	version string,
) *http.Server {
	mux := NewDeliveryMuxWithOptions(st, jf, res, tracker, proxySvc, cache, cfg.IsTrustedProxy, logger, version)
	return &http.Server{
		Addr:              cfg.DeliveryAddr(),
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		// WriteTimeout is intentionally omitted so long-running media proxy streams are not cut off.
	}
}

// NewDeliveryMux creates the Delivery HTTP handler mux with no cache or trusted proxies.
func NewDeliveryMux(
	st *store.Store,
	jf *jellyfin.Client,
	res *resolver.Resolver,
	tracker *playback.Tracker,
	proxySvc *proxy.Service,
	logger *slog.Logger,
	version string,
) http.Handler {
	return NewDeliveryMuxWithOptions(st, jf, res, tracker, proxySvc, nil, nil, logger, version)
}

// NewDeliveryMuxWithOptions creates the Delivery HTTP handler mux with optional hot-path caching
// and trusted proxy CIDR verification for X-Forwarded-* headers.
func NewDeliveryMuxWithOptions(
	st *store.Store,
	jf *jellyfin.Client,
	res *resolver.Resolver,
	tracker *playback.Tracker,
	proxySvc *proxy.Service,
	cache *DeliveryCache,
	isTrustedProxy func(addr string) bool,
	logger *slog.Logger,
	version string,
) http.Handler {
	if logger == nil {
		logger = slog.Default()
	}
	if jf == nil {
		jf = jellyfin.NewClient(version, nil)
	}
	if res == nil {
		res = resolver.New(jf, resolver.DefaultCacheTTL)
	}
	onUnauthorized := func(ctx context.Context, userID string) {
		cache.InvalidateUser(userID)
		res.InvalidateUser(userID)
		if err := st.SetUserAuthStatus(ctx, userID, store.AuthStatusExpired); err != nil {
			logger.Warn("mark user auth status expired", "user_id", userID, "error", err)
			return
		}
		logger.Warn("jellyfin rejected user token; marked expired", "user_id", userID)
	}
	if proxySvc == nil {
		proxySvc = proxy.NewService(version, nil, nil, onUnauthorized, logger)
	}

	stremioSvc := stremio.NewService(
		jf,
		res,
		version,
		func(ctx context.Context) string {
			return cache.GetDeliveryBaseURL(ctx, st)
		},
		onUnauthorized,
	)
	stremioSvc.SetCatalogSort(func(ctx context.Context) store.CatalogSort {
		return cache.GetCatalogSort(ctx, st)
	})
	if isTrustedProxy != nil {
		stremioSvc.SetTrustedProxyChecker(isTrustedProxy)
	}
	if tracker != nil {
		stremioSvc.SetTracker(tracker)
	}

	resolveAndServe := func(requireProxied bool, handler func(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			token := r.PathValue("token")
			user, effectiveMode, viaDirectAlias, err := cache.ResolveManifestToken(r.Context(), st, token)
			if errors.Is(err, store.ErrNotFound) {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
				return
			}
			if err != nil {
				logger.Error("lookup manifest token", "error", err)
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
				return
			}
			if user.AuthStatus == store.AuthStatusExpired {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "jellyfin authentication expired"})
				return
			}
			// Keep secondary Direct tokens strictly scoped away from /proxy/* endpoints
			// independent of URL path formatting.
			if requireProxied && (viaDirectAlias || effectiveMode != store.DeliveryModeProxied) {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
				return
			}
			srv, err := cache.GetServer(r.Context(), st, user.ServerID)
			if err != nil {
				logger.Error("lookup jellyfin server for user", "user_id", user.ID, "server_id", user.ServerID, "error", err)
				writeJSON(w, http.StatusBadGateway, map[string]string{"error": "jellyfin server unavailable"})
				return
			}
			if cache != nil {
				cache.TouchLastSeenAsync(st, user.ID, user.LastSeenAt)
			} else if user.LastSeenAt == nil || time.Since(*user.LastSeenAt) > time.Minute {
				if err := st.TouchUserLastSeen(r.Context(), user.ID, time.Now().UTC()); err != nil {
					logger.Warn("touch user last_seen_at", "user_id", user.ID, "error", err)
				}
			}
			reqUser := *user
			reqUser.DeliveryMode = effectiveMode
			handler(w, r, &reqUser, srv)
		}
	}
	withUser := func(handler func(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer)) http.HandlerFunc {
		return resolveAndServe(false, handler)
	}
	withProxiedUser := func(handler func(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer)) http.HandlerFunc {
		return resolveAndServe(true, handler)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", handleHealth(st, version))
	mux.HandleFunc("GET /logo.png", handleLogo(logger))

	mux.HandleFunc("GET /{token}/manifest.json", withUser(func(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer) {
		stremioSvc.ServeManifest(w, r, user, srv)
	}))

	mux.HandleFunc("GET /{token}/catalog/{type}/{id}", withUser(func(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer) {
		catalogID, ok := stripJSONSuffix(r.PathValue("id"))
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		stremioSvc.ServeCatalog(w, r, user, srv, r.PathValue("type"), catalogID, "")
	}))

	mux.HandleFunc("GET /{token}/catalog/{type}/{id}/{extra}", withUser(func(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer) {
		rawExtra, ok := rawLastSegmentJSON(r)
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		stremioSvc.ServeCatalog(w, r, user, srv, r.PathValue("type"), r.PathValue("id"), rawExtra)
	}))

	mux.HandleFunc("GET /{token}/meta/{type}/{id}", withUser(func(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer) {
		mediaID, ok := stripJSONSuffix(r.PathValue("id"))
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		stremioSvc.ServeMeta(w, r, user, srv, r.PathValue("type"), mediaID)
	}))

	mux.HandleFunc("GET /{token}/stream/{type}/{id}", withUser(func(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer) {
		mediaID, ok := stripJSONSuffix(r.PathValue("id"))
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		stremioSvc.ServeStream(w, r, user, srv, r.PathValue("type"), mediaID)
	}))

	mux.HandleFunc("GET /{token}/subtitles/{type}/{id}", withUser(func(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer) {
		mediaID, ok := stripJSONSuffix(r.PathValue("id"))
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		stremioSvc.ServeSubtitles(w, r, user, srv, r.PathValue("type"), mediaID)
	}))

	// AIOStreams Watch State v2 push endpoint (works for both Direct and Proxied users).
	mux.HandleFunc("POST /{token}/watch_state/push/{type}/{id}", withUser(func(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer) {
		mediaID, ok := stripJSONSuffix(r.PathValue("id"))
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		stremioSvc.ServeWatchStatePush(w, r, user, srv, r.PathValue("type"), mediaID)
	}))

	// Zero-SSRF proxy routes (GET/HEAD handled automatically by Go's ServeMux for "GET").
	mux.HandleFunc("GET /{token}/proxy/stream/{itemId}/{mediaSourceId}", withProxiedUser(func(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer) {
		proxySvc.ServeStream(w, r, user, srv, r.PathValue("itemId"), r.PathValue("mediaSourceId"))
	}))
	mux.HandleFunc("GET /{token}/proxy/subtitles/{itemId}/{mediaSourceId}/{indexAndExt}", withProxiedUser(func(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer) {
		proxySvc.ServeSubtitles(w, r, user, srv, r.PathValue("itemId"), r.PathValue("mediaSourceId"), r.PathValue("indexAndExt"))
	}))
	mux.HandleFunc("GET /{token}/proxy/image/{itemId}/{imageType}", withProxiedUser(func(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer) {
		if !user.EnableImages {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "image delivery disabled"})
			return
		}
		proxySvc.ServeImage(w, r, user, srv, r.PathValue("itemId"), r.PathValue("imageType"))
	}))

	return requestLogger(logger, "delivery", redactDeliveryPath, withCORS(mux))
}

func stripJSONSuffix(val string) (string, bool) {
	if !strings.HasSuffix(val, ".json") {
		return "", false
	}
	trimmed := strings.TrimSuffix(val, ".json")
	if trimmed == "" {
		return "", false
	}
	return trimmed, true
}

// rawLastSegmentJSON extracts the final segment from r.URL.EscapedPath() before url.ParseQuery
// runs, preserving encoded '&' or '+' inside Stremio catalog search strings.
func rawLastSegmentJSON(r *http.Request) (string, bool) {
	escaped := r.URL.EscapedPath()
	idx := strings.LastIndex(escaped, "/")
	if idx < 0 || idx+1 >= len(escaped) {
		return "", false
	}
	return stripJSONSuffix(escaped[idx+1:])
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

func handleLogo(logger *slog.Logger) http.HandlerFunc {
	logo, err := web.LogoPNG()
	if err != nil {
		logger.Error("load embedded logo.png", "error", err)
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if len(logo) == 0 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(logo)
	}
}

func withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, POST, OPTIONS")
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
	if path == "/health" || path == "/" || path == "/logo.png" {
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
