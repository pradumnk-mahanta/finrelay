package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/pradumnk-mahanta/finrelay/src/config"
	"github.com/pradumnk-mahanta/finrelay/src/crypto"
	"github.com/pradumnk-mahanta/finrelay/src/jellyfin"
	"github.com/pradumnk-mahanta/finrelay/src/playback"
	"github.com/pradumnk-mahanta/finrelay/src/proxy"
	"github.com/pradumnk-mahanta/finrelay/src/resolver"
	"github.com/pradumnk-mahanta/finrelay/src/seerr"
	"github.com/pradumnk-mahanta/finrelay/src/store"
	"github.com/pradumnk-mahanta/finrelay/src/stremio"
	"github.com/pradumnk-mahanta/finrelay/src/web"
)

// DeliveryDeps carries dependencies for the isolated Delivery HTTP server.
type DeliveryDeps struct {
	Config         *config.Config
	Store          *store.Store
	Jellyfin       *jellyfin.Client
	Resolver       *resolver.Resolver
	Tracker        *playback.Tracker
	Proxy          *proxy.Service
	Seerr          *seerr.Service
	Cache          *DeliveryCache
	IsTrustedProxy func(addr string) bool
	Logger         *slog.Logger
	Version        string
}

// NewDeliveryServer builds the isolated Delivery HTTP server serving only Stremio protocol
// routes, AIOStreams watch_state push/pull routes, zero-SSRF proxy routes, Seerr actions, and /health.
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
	return NewDeliveryServerWithDeps(DeliveryDeps{
		Config:         cfg,
		Store:          st,
		Jellyfin:       jf,
		Resolver:       res,
		Tracker:        tracker,
		Proxy:          proxySvc,
		Cache:          cache,
		IsTrustedProxy: cfg.IsTrustedProxy,
		Logger:         logger,
		Version:        version,
	})
}

// NewDeliveryServerWithDeps builds the isolated Delivery HTTP server from DeliveryDeps.
func NewDeliveryServerWithDeps(deps DeliveryDeps) *http.Server {
	if deps.IsTrustedProxy == nil && deps.Config != nil {
		deps.IsTrustedProxy = deps.Config.IsTrustedProxy
	}
	mux := NewDeliveryMuxWithDeps(deps)
	return &http.Server{
		Addr:              deps.Config.DeliveryAddr(),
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
	return NewDeliveryMuxWithDeps(DeliveryDeps{
		Store:          st,
		Jellyfin:       jf,
		Resolver:       res,
		Tracker:        tracker,
		Proxy:          proxySvc,
		Cache:          cache,
		IsTrustedProxy: isTrustedProxy,
		Logger:         logger,
		Version:        version,
	})
}

// NewDeliveryMuxWithDeps creates the Delivery HTTP handler mux from DeliveryDeps.
func NewDeliveryMuxWithDeps(deps DeliveryDeps) http.Handler {
	st := deps.Store
	jf := deps.Jellyfin
	res := deps.Resolver
	tracker := deps.Tracker
	proxySvc := deps.Proxy
	seerrSvc := deps.Seerr
	cache := deps.Cache
	isTrustedProxy := deps.IsTrustedProxy
	logger := deps.Logger
	version := deps.Version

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
	stremioSvc.SetLogger(logger)
	stremioSvc.SetCatalogSort(func(ctx context.Context) store.CatalogSort {
		return cache.GetCatalogSort(ctx, st)
	})
	if isTrustedProxy != nil {
		stremioSvc.SetTrustedProxyChecker(isTrustedProxy)
	}
	if tracker != nil {
		stremioSvc.SetTracker(tracker)
	}
	if seerrSvc != nil {
		stremioSvc.SetSeerr(seerrSvc)
	}

	resolveAndServe := func(allow func(kind store.ManifestKind, mode store.DeliveryMode, user *store.User) bool, handler func(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer, kind store.ManifestKind)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			token := r.PathValue("token")
			user, effectiveMode, kind, err := cache.ResolveManifestTokenWithKind(r.Context(), st, token)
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
			if allow != nil && !allow(kind, effectiveMode, user) {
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
			handler(w, r, &reqUser, srv, kind)
		}
	}
	// Primary/Direct FinRelay tokens only (blocks Seerr tokens from catalog/meta/subtitles/watch_state).
	withUser := func(handler func(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer)) http.HandlerFunc {
		return resolveAndServe(
			func(kind store.ManifestKind, _ store.DeliveryMode, _ *store.User) bool {
				return kind == store.ManifestKindProxied || kind == store.ManifestKindDirect
			},
			func(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer, _ store.ManifestKind) {
				handler(w, r, user, srv)
			},
		)
	}
	// Keep secondary Direct and Seerr tokens strictly scoped away from /proxy/* endpoints.
	withProxiedUser := func(handler func(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer)) http.HandlerFunc {
		return resolveAndServe(
			func(kind store.ManifestKind, mode store.DeliveryMode, _ *store.User) bool {
				return kind == store.ManifestKindProxied && mode == store.DeliveryModeProxied
			},
			func(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer, _ store.ManifestKind) {
				handler(w, r, user, srv)
			},
		)
	}
	// Endpoints shared between FinRelay manifests and the optional Seerr-only manifest.
	withManifestUser := func(handler func(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer, kind store.ManifestKind)) http.HandlerFunc {
		return resolveAndServe(nil, handler)
	}
	// When separate Seerr manifest is enabled, Seerr action URLs only accept the Seerr token.
	// When disabled, FinRelay Proxied/Direct tokens serve Seerr actions (Seerr tokens fail closed).
	withSeerrActionUser := func(handler func(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer)) http.HandlerFunc {
		return resolveAndServe(
			func(kind store.ManifestKind, _ store.DeliveryMode, user *store.User) bool {
				if user.SeerrSeparateManifest {
					return kind == store.ManifestKindSeerr
				}
				return kind == store.ManifestKindProxied || kind == store.ManifestKindDirect
			},
			func(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer, _ store.ManifestKind) {
				handler(w, r, user, srv)
			},
		)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", handleHealth(st, version))
	mux.HandleFunc("GET /logo.png", handleLogo(logger))
	mux.HandleFunc("GET /seerr/confirm.css", handleSeerrConfirmCSS)

	mux.HandleFunc("GET /{token}/manifest.json", withManifestUser(func(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer, kind store.ManifestKind) {
		if kind == store.ManifestKindSeerr {
			stremioSvc.ServeSeerrManifest(w, r, user, srv)
			return
		}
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

	mux.HandleFunc("GET /{token}/stream/{type}/{id}", withManifestUser(func(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer, kind store.ManifestKind) {
		mediaID, ok := stripJSONSuffix(r.PathValue("id"))
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		if kind == store.ManifestKindSeerr {
			stremioSvc.ServeSeerrStream(w, r, user, srv, r.PathValue("type"), mediaID)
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

	// AIOStreams Watch State v2 push & pull endpoints (works for both Direct and Proxied users).
	mux.HandleFunc("POST /{token}/watch_state/push/{type}/{id}", withUser(func(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer) {
		mediaID, ok := stripJSONSuffix(r.PathValue("id"))
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		stremioSvc.ServeWatchStatePush(w, r, user, srv, r.PathValue("type"), mediaID)
	}))
	mux.HandleFunc("GET /{token}/watch_state/pull.json", withUser(func(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer) {
		stremioSvc.ServeWatchStatePull(w, r, user, srv)
	}))

	// Seerr missing-media action routes (token-scoped, zero SSRF, zero false playback logging).
	mux.HandleFunc("GET /{token}/seerr/request/{type}/{tmdbId}", withSeerrActionUser(func(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer) {
		rawTMDB, ok := stripMP4Suffix(r.PathValue("tmdbId"))
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		handleSeerrMP4Action(w, r, seerrSvc, user, srv, r.PathValue("type"), rawTMDB, "")
	}))
	mux.HandleFunc("GET /{token}/seerr/request/{type}/{tmdbId}/{season}", withSeerrActionUser(func(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer) {
		rawSeason, ok := stripMP4Suffix(r.PathValue("season"))
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		handleSeerrMP4Action(w, r, seerrSvc, user, srv, r.PathValue("type"), r.PathValue("tmdbId"), rawSeason)
	}))
	mux.HandleFunc("GET /{token}/seerr/confirm/{type}/{tmdbId}", withSeerrActionUser(func(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer) {
		handleSeerrConfirmPage(w, r, st, seerrSvc, user, srv, r.PathValue("type"), r.PathValue("tmdbId"), "")
	}))
	mux.HandleFunc("POST /{token}/seerr/confirm/{type}/{tmdbId}", withSeerrActionUser(func(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer) {
		handleSeerrConfirmSubmit(w, r, seerrSvc, user, srv, r.PathValue("type"), r.PathValue("tmdbId"), "")
	}))
	mux.HandleFunc("GET /{token}/seerr/confirm/{type}/{tmdbId}/{season}", withSeerrActionUser(func(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer) {
		handleSeerrConfirmPage(w, r, st, seerrSvc, user, srv, r.PathValue("type"), r.PathValue("tmdbId"), r.PathValue("season"))
	}))
	mux.HandleFunc("POST /{token}/seerr/confirm/{type}/{tmdbId}/{season}", withSeerrActionUser(func(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer) {
		handleSeerrConfirmSubmit(w, r, seerrSvc, user, srv, r.PathValue("type"), r.PathValue("tmdbId"), r.PathValue("season"))
	}))

	// Zero-SSRF proxy routes (GET/HEAD handled automatically by Go's ServeMux for "GET").
	mux.HandleFunc("GET /{token}/proxy/stream/{itemId}/{mediaSourceId}", withProxiedUser(func(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer) {
		proxySvc.ServeStream(w, r, user, srv, r.PathValue("itemId"), r.PathValue("mediaSourceId"))
	}))
	mux.HandleFunc("GET /{token}/proxy/subtitles/{itemId}/{mediaSourceId}/{indexAndExt}", withProxiedUser(func(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer) {
		proxySvc.ServeSubtitles(w, r, user, srv, r.PathValue("itemId"), r.PathValue("mediaSourceId"), r.PathValue("indexAndExt"))
	}))
	mux.HandleFunc("GET /{token}/proxy/image/{itemId}/{imageType}", withProxiedUser(func(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer) {
		if !user.EnableMeta || !user.EnableImages {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "metadata and image delivery disabled"})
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

func stripMP4Suffix(val string) (string, bool) {
	if !strings.HasSuffix(val, ".mp4") {
		return "", false
	}
	trimmed := strings.TrimSuffix(val, ".mp4")
	if trimmed == "" {
		return "", false
	}
	return trimmed, true
}

func parseSeerrTarget(mediaType, rawTMDB, rawSeason string) (tmdbID int, season *int, ok bool) {
	if mediaType != "movie" && mediaType != "series" {
		return 0, nil, false
	}
	id, err := strconv.Atoi(rawTMDB)
	if err != nil || id <= 0 {
		return 0, nil, false
	}
	if rawSeason != "" {
		if mediaType != "series" {
			return 0, nil, false
		}
		s, err := strconv.Atoi(rawSeason)
		if err != nil || s < 0 || s > 999 {
			return 0, nil, false
		}
		season = &s
	}
	return id, season, true
}

func handleSeerrMP4Action(w http.ResponseWriter, r *http.Request, seerrSvc *seerr.Service, user *store.User, srv *store.JellyfinServer, mediaType, rawTMDB, rawSeason string) {
	w.Header().Set("Cache-Control", "no-store")
	if seerrSvc == nil || !user.SeerrEnabled || user.SeerrUserID == nil || *user.SeerrUserID <= 0 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "seerr requests disabled"})
		return
	}
	tmdbID, season, ok := parseSeerrTarget(mediaType, rawTMDB, rawSeason)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid seerr target"})
		return
	}

	outcome := seerr.OutcomeRequested
	// HEAD probes must NEVER submit a Seerr request.
	if r.Method != http.MethodHead {
		outcome, _, _ = seerrSvc.SubmitRequest(r.Context(), user, srv, mediaType, tmdbID, season)
	}
	clip := seerr.StatusClipBytes(outcome)
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Accept-Ranges", "bytes")
	http.ServeContent(w, r, string(outcome)+".mp4", time.Time{}, bytes.NewReader(clip))
}

const seerrConfirmCSS = `body{margin:0;background:#0d1017;color:#eef1f7;font-family:system-ui,-apple-system,sans-serif;display:flex;align-items:center;justify-content:center;min-height:100vh;padding:1rem}.card{background:#161b26;border:1px solid #2a3246;border-radius:12px;padding:1.5rem;max-width:440px;width:100%}h1{margin:0 0 .5rem;font-size:1.3rem}p{color:#9aa4b8;margin:.5rem 0 1rem;line-height:1.5}.btn{display:inline-block;background:#6c8cff;color:#0b1020;border:none;border-radius:8px;padding:.65rem 1.2rem;font-size:.95rem;font-weight:600;cursor:pointer}.ok{color:#6ee7b7}.err{color:#fca5a5}.info{color:#93c5fd}`

func handleSeerrConfirmCSS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write([]byte(seerrConfirmCSS))
}

var seerrConfirmTmpl = template.Must(template.New("confirm").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>{{.Heading}} — FinRelay</title>
<link rel="stylesheet" href="/seerr/confirm.css">
</head>
<body>
<div class="card">
<h1>{{.Heading}}</h1>
<p class="{{.Tone}}">{{.Message}}</p>
{{if .CanSubmit}}
<form method="post" action="{{.ActionURL}}">
<input type="hidden" name="csrf_token" value="{{.CSRFToken}}">
<button type="submit" class="btn">{{.ButtonLabel}}</button>
</form>
{{end}}
</div>
</body>
</html>`))

func seerrConfirmCSRF(rawToken, mediaType string, tmdbID int, rawSeason string) string {
	return crypto.HashToken(fmt.Sprintf("%s:seerr-confirm:%s:%d:%s", rawToken, mediaType, tmdbID, rawSeason))
}

func renderSeerrConfirm(w http.ResponseWriter, status int, heading, message, tone, actionURL, csrfToken, buttonLabel string, canSubmit bool) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; form-action 'self'; frame-ancestors 'none'")
	w.WriteHeader(status)
	_ = seerrConfirmTmpl.Execute(w, map[string]any{
		"Heading":     heading,
		"Message":     message,
		"Tone":        tone,
		"ActionURL":   actionURL,
		"CSRFToken":   csrfToken,
		"ButtonLabel": buttonLabel,
		"CanSubmit":   canSubmit,
	})
}

func handleSeerrConfirmPage(w http.ResponseWriter, r *http.Request, st *store.Store, seerrSvc *seerr.Service, user *store.User, srv *store.JellyfinServer, mediaType, rawTMDB, rawSeason string) {
	if seerrSvc == nil || !user.SeerrEnabled || user.SeerrUserID == nil || *user.SeerrUserID <= 0 {
		renderSeerrConfirm(w, http.StatusNotFound, "Unavailable", "Seerr requests are not enabled for this user.", "err", "", "", "", false)
		return
	}
	tmdbID, season, ok := parseSeerrTarget(mediaType, rawTMDB, rawSeason)
	if !ok {
		renderSeerrConfirm(w, http.StatusBadRequest, "Invalid Target", "The requested media identifier is invalid.", "err", "", "", "", false)
		return
	}
	seerrSrv, err := st.GetSeerrServerByJellyfinServerID(r.Context(), srv.ID)
	if err != nil || !seerrSrv.Enabled {
		renderSeerrConfirm(w, http.StatusNotFound, "Unavailable", "Seerr is not configured for this server.", "err", "", "", "", false)
		return
	}
	avail, err := seerrSvc.CheckAvailability(r.Context(), seerrSrv, *user.SeerrUserID, mediaType, tmdbID, season)
	if err != nil {
		renderSeerrConfirm(w, http.StatusBadGateway, "Seerr Unreachable", "Could not check availability on Seerr right now.", "err", "", "", "", false)
		return
	}
	heading := avail.Title
	if heading == "" {
		heading = avail.ActionLabel
	}
	csrf := seerrConfirmCSRF(r.PathValue("token"), mediaType, tmdbID, rawSeason)
	tone := "info"
	if avail.CanRequest {
		tone = ""
	}
	renderSeerrConfirm(w, http.StatusOK, heading, avail.StatusLabel, tone, r.URL.Path, csrf, avail.ActionLabel, avail.CanRequest)
}

func handleSeerrConfirmSubmit(w http.ResponseWriter, r *http.Request, seerrSvc *seerr.Service, user *store.User, srv *store.JellyfinServer, mediaType, rawTMDB, rawSeason string) {
	if seerrSvc == nil || !user.SeerrEnabled || user.SeerrUserID == nil || *user.SeerrUserID <= 0 {
		renderSeerrConfirm(w, http.StatusNotFound, "Unavailable", "Seerr requests are not enabled for this user.", "err", "", "", "", false)
		return
	}
	if !sameOriginIfPresent(r) {
		renderSeerrConfirm(w, http.StatusForbidden, "Forbidden", "Cross-origin request rejected.", "err", "", "", "", false)
		return
	}
	tmdbID, season, ok := parseSeerrTarget(mediaType, rawTMDB, rawSeason)
	if !ok {
		renderSeerrConfirm(w, http.StatusBadRequest, "Invalid Target", "The requested media identifier is invalid.", "err", "", "", "", false)
		return
	}
	_ = r.ParseForm()
	expected := seerrConfirmCSRF(r.PathValue("token"), mediaType, tmdbID, rawSeason)
	provided := strings.TrimSpace(r.PostFormValue("csrf_token"))
	if provided == "" || !crypto.ConstantTimeEqualHash(crypto.HashToken(provided), crypto.HashToken(expected)) {
		renderSeerrConfirm(w, http.StatusForbidden, "Invalid Request", "Confirmation token missing or invalid. Please reload and try again.", "err", "", "", "", false)
		return
	}
	outcome, msg, _ := seerrSvc.SubmitRequest(r.Context(), user, srv, mediaType, tmdbID, season)
	switch outcome {
	case seerr.OutcomeRequested:
		renderSeerrConfirm(w, http.StatusOK, "Requested on Seerr", msg, "ok", "", "", "", false)
	case seerr.OutcomeAlreadyRequested:
		renderSeerrConfirm(w, http.StatusOK, "Already Requested", msg, "info", "", "", "", false)
	default:
		renderSeerrConfirm(w, http.StatusBadGateway, "Request Failed", msg, "err", "", "", "", false)
	}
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
	if path == "/health" || path == "/" || path == "/logo.png" || path == "/seerr/confirm.css" {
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
