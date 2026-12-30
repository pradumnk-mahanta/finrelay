package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/pradumnk-mahanta/finrelay/src/config"
	"github.com/pradumnk-mahanta/finrelay/src/crypto"
	"github.com/pradumnk-mahanta/finrelay/src/jellyfin"
	"github.com/pradumnk-mahanta/finrelay/src/nuvio"
	"github.com/pradumnk-mahanta/finrelay/src/playback"
	"github.com/pradumnk-mahanta/finrelay/src/resolver"
	"github.com/pradumnk-mahanta/finrelay/src/seerr"
	"github.com/pradumnk-mahanta/finrelay/src/store"
	"github.com/pradumnk-mahanta/finrelay/src/stremio"
	"github.com/pradumnk-mahanta/finrelay/src/syncer"
	"github.com/pradumnk-mahanta/finrelay/src/web"
)

const (
	adminSessionCookieName = "finrelay_admin_session"
	adminSessionTTL        = 24 * time.Hour
	adminAuthRateLimit     = 10
	adminAuthRateWindow    = time.Minute
)

// AdminDeps carries dependencies for the isolated Admin Dashboard server.
type AdminDeps struct {
	Config        *config.Config
	Store         *store.Store
	Jellyfin      *jellyfin.Client
	Resolver      *resolver.Resolver
	Tracker       *playback.Tracker
	DeliveryCache *DeliveryCache
	Nuvio         *nuvio.Client
	Syncer        *syncer.Engine
	SeerrClient   *seerr.Client
	SeerrService  *seerr.Service
	LogLevel      *slog.LevelVar
	Logger        *slog.Logger
	Version       string
}

type adminApp struct {
	cfg           *config.Config
	st            *store.Store
	jf            *jellyfin.Client
	res           *resolver.Resolver
	tracker       *playback.Tracker
	deliveryCache *DeliveryCache
	nuvioClient   *nuvio.Client
	syncer        *syncer.Engine
	seerrClient   *seerr.Client
	seerrSvc      *seerr.Service
	stremioSvc    *stremio.Service
	logLevel      *slog.LevelVar
	logger        *slog.Logger
	version       string
	pages         map[string]*template.Template
	limiter       *rateLimiter
}

type adminContextKey string

const (
	ctxKeyAdminAccount adminContextKey = "admin_account"
	ctxKeySessionToken adminContextKey = "admin_session_token"
	ctxKeyCSRFToken    adminContextKey = "admin_csrf_token"
)

// NewAdminServer builds the isolated Admin Dashboard HTTP server serving only Dashboard UI
// and /api/* routes. Stremio delivery and proxy streaming routes must never be registered here.
func NewAdminServer(deps AdminDeps) (*http.Server, error) {
	mux, err := NewAdminMux(deps)
	if err != nil {
		return nil, err
	}
	return &http.Server{
		Addr:              deps.Config.AdminAddr(),
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}, nil
}

// NewAdminMux creates the Admin Dashboard HTTP handler mux.
func NewAdminMux(deps AdminDeps) (http.Handler, error) {
	if deps.Logger == nil {
		deps.Logger = slog.Default()
	}
	if deps.Version == "" {
		deps.Version = "0.1.0-dev"
	}
	if deps.Jellyfin == nil {
		deps.Jellyfin = jellyfin.NewClient(deps.Version, nil)
	}
	if deps.Resolver == nil {
		deps.Resolver = resolver.New(deps.Jellyfin, resolver.DefaultCacheTTL)
	}
	if deps.Nuvio == nil {
		deps.Nuvio = nuvio.NewClient(nil)
	}
	if deps.SeerrClient == nil {
		deps.SeerrClient = seerr.NewClient(nil)
	}

	pages, err := web.ParsePageTemplates()
	if err != nil {
		return nil, fmt.Errorf("parse dashboard templates: %w", err)
	}
	staticFS, err := web.StaticFS()
	if err != nil {
		return nil, fmt.Errorf("load static assets: %w", err)
	}

	app := &adminApp{
		cfg:           deps.Config,
		st:            deps.Store,
		jf:            deps.Jellyfin,
		res:           deps.Resolver,
		tracker:       deps.Tracker,
		deliveryCache: deps.DeliveryCache,
		nuvioClient:   deps.Nuvio,
		syncer:        deps.Syncer,
		seerrClient:   deps.SeerrClient,
		seerrSvc:      deps.SeerrService,
		logLevel:      deps.LogLevel,
		logger:        deps.Logger,
		version:       deps.Version,
		pages:         pages,
		limiter:       newRateLimiter(adminAuthRateLimit, adminAuthRateWindow),
	}
	app.stremioSvc = stremio.NewService(
		app.jf,
		app.res,
		app.version,
		func(ctx context.Context) string {
			v, err := app.st.GetSetting(ctx, store.SettingDefaultDeliveryBaseURL)
			if err != nil {
				return ""
			}
			return v
		},
		func(ctx context.Context, userID string) {
			app.deliveryCache.InvalidateUser(userID)
			app.res.InvalidateUser(userID)
			_ = app.st.SetUserAuthStatus(ctx, userID, store.AuthStatusExpired)
		},
	)
	app.stremioSvc.SetTrustedProxyChecker(app.isTrustedProxy)
	if app.seerrSvc != nil {
		app.stremioSvc.SetSeerr(app.seerrSvc)
	}

	mux := http.NewServeMux()
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(staticFS))))

	// Unauthenticated endpoints
	mux.HandleFunc("GET /api/status", app.handleAPIStatus)
	mux.HandleFunc("POST /api/auth/login", app.handleAPILogin)
	mux.HandleFunc("GET /setup", app.handleSetupPage)
	mux.HandleFunc("POST /setup", app.handleSetupSubmit)
	mux.HandleFunc("GET /login", app.handleLoginPage)
	mux.HandleFunc("POST /login", app.handleLoginSubmit)

	// Authenticated API endpoints
	mux.HandleFunc("POST /api/auth/logout", app.requireAuth(true, app.handleAPILogout))
	mux.HandleFunc("POST /api/auth/password", app.requireAuth(true, app.handleAPIChangePassword))
	mux.HandleFunc("GET /api/sessions", app.requireAuth(true, app.handleAPISessions))

	mux.HandleFunc("GET /api/servers", app.requireAuth(true, app.handleAPIServersList))
	mux.HandleFunc("POST /api/servers", app.requireAuth(true, app.handleAPIServerCreate))
	mux.HandleFunc("POST /api/servers/test", app.requireAuth(true, app.handleAPIServerTestURL))
	mux.HandleFunc("PUT /api/servers/{id}", app.requireAuth(true, app.handleAPIServerUpdate))
	mux.HandleFunc("DELETE /api/servers/{id}", app.requireAuth(true, app.handleAPIServerDelete))
	mux.HandleFunc("POST /api/servers/{id}/test", app.requireAuth(true, app.handleAPIServerTestID))
	mux.HandleFunc("GET /api/servers/{id}/seerr", app.requireAuth(true, app.handleAPISeerrGet))
	mux.HandleFunc("PUT /api/servers/{id}/seerr", app.requireAuth(true, app.handleAPISeerrPut))
	mux.HandleFunc("DELETE /api/servers/{id}/seerr", app.requireAuth(true, app.handleAPISeerrDelete))
	mux.HandleFunc("POST /api/servers/{id}/seerr/test", app.requireAuth(true, app.handleAPISeerrTest))

	mux.HandleFunc("GET /api/users", app.requireAuth(true, app.handleAPIUsersList))
	mux.HandleFunc("POST /api/users", app.requireAuth(true, app.handleAPIUserCreate))
	mux.HandleFunc("GET /api/users/{id}", app.requireAuth(true, app.handleAPIUserGet))
	mux.HandleFunc("PUT /api/users/{id}", app.requireAuth(true, app.handleAPIUserUpdate))
	mux.HandleFunc("DELETE /api/users/{id}", app.requireAuth(true, app.handleAPIUserDelete))
	mux.HandleFunc("POST /api/users/{id}/rotate-token", app.requireAuth(true, app.handleAPIUserRotateToken))
	mux.HandleFunc("POST /api/users/{id}/direct-token", app.requireAuth(true, app.handleAPIUserDirectTokenRotate))
	mux.HandleFunc("DELETE /api/users/{id}/direct-token", app.requireAuth(true, app.handleAPIUserDirectTokenDisable))
	mux.HandleFunc("POST /api/users/{id}/reauth", app.requireAuth(true, app.handleAPIUserReauth))
	mux.HandleFunc("POST /api/users/{id}/lookup", app.requireAuth(true, app.handleAPIUserLookup))
	mux.HandleFunc("POST /api/users/{id}/seerr/detect-user", app.requireAuth(true, app.handleAPIUserSeerrDetect))
	mux.HandleFunc("PUT /api/users/{id}/seerr", app.requireAuth(true, app.handleAPIUserSeerrUpdate))
	mux.HandleFunc("POST /api/users/{id}/seerr-token", app.requireAuth(true, app.handleAPIUserSeerrTokenRotate))
	mux.HandleFunc("POST /api/users/{id}/sync/nuvio/profiles", app.requireAuth(true, app.handleAPIUserSyncNuvioProfiles))
	mux.HandleFunc("GET /api/users/{id}/sync", app.requireAuth(true, app.handleAPIUserSyncGet))
	mux.HandleFunc("PUT /api/users/{id}/sync", app.requireAuth(true, app.handleAPIUserSyncPut))
	mux.HandleFunc("POST /api/users/{id}/sync/run", app.requireAuth(true, app.handleAPIUserSyncRun))
	mux.HandleFunc("DELETE /api/users/{id}/sync", app.requireAuth(true, app.handleAPIUserSyncDelete))

	mux.HandleFunc("GET /api/settings", app.requireAuth(true, app.handleAPISettingsGet))
	mux.HandleFunc("PUT /api/settings", app.requireAuth(true, app.handleAPISettingsUpdate))

	// Authenticated UI pages & form actions
	mux.HandleFunc("POST /logout", app.requireAuth(false, app.handleLogoutSubmit))
	mux.HandleFunc("GET /{$}", app.requireAuth(false, app.handleOverviewPage))

	mux.HandleFunc("GET /servers", app.requireAuth(false, app.handleServersPage))
	mux.HandleFunc("POST /servers", app.requireAuth(false, app.handleServerFormCreate))
	mux.HandleFunc("POST /servers/{id}/update", app.requireAuth(false, app.handleServerFormUpdate))
	mux.HandleFunc("POST /servers/{id}/delete", app.requireAuth(false, app.handleServerFormDelete))
	mux.HandleFunc("POST /servers/{id}/seerr", app.requireAuth(false, app.handleServerSeerrFormSubmit))
	mux.HandleFunc("POST /servers/{id}/seerr/delete", app.requireAuth(false, app.handleServerSeerrFormDelete))

	mux.HandleFunc("GET /users", app.requireAuth(false, app.handleUsersPage))
	mux.HandleFunc("POST /users", app.requireAuth(false, app.handleUserFormCreate))
	mux.HandleFunc("GET /users/{id}/edit", app.requireAuth(false, app.handleUserEditPage))
	mux.HandleFunc("POST /users/{id}/update", app.requireAuth(false, app.handleUserFormUpdate))
	mux.HandleFunc("POST /users/{id}/rotate-token", app.requireAuth(false, app.handleUserFormRotate))
	mux.HandleFunc("POST /users/{id}/direct-token/rotate", app.requireAuth(false, app.handleUserFormDirectRotate))
	mux.HandleFunc("POST /users/{id}/direct-token/disable", app.requireAuth(false, app.handleUserFormDirectDisable))
	mux.HandleFunc("POST /users/{id}/reauth", app.requireAuth(false, app.handleUserFormReauth))
	mux.HandleFunc("POST /users/{id}/delete", app.requireAuth(false, app.handleUserFormDelete))
	mux.HandleFunc("POST /users/{id}/seerr", app.requireAuth(false, app.handleUserSeerrFormSubmit))
	mux.HandleFunc("POST /users/{id}/seerr-token/rotate", app.requireAuth(false, app.handleUserFormSeerrRotate))
	mux.HandleFunc("POST /users/{id}/sync", app.requireAuth(false, app.handleUserSyncFormSubmit))
	mux.HandleFunc("POST /users/{id}/sync/run", app.requireAuth(false, app.handleUserSyncFormRun))
	mux.HandleFunc("POST /users/{id}/sync/delete", app.requireAuth(false, app.handleUserSyncFormDelete))

	mux.HandleFunc("GET /settings", app.requireAuth(false, app.handleSettingsPage))
	mux.HandleFunc("POST /settings", app.requireAuth(false, app.handleSettingsFormSubmit))
	mux.HandleFunc("POST /settings/password", app.requireAuth(false, app.handleSettingsPasswordSubmit))

	// Styled 404 fallback on unknown HTML/API routes.
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		app.renderError(w, r, http.StatusNotFound, "Page Not Found", "The requested dashboard page does not exist.")
	})

	return requestLogger(deps.Logger, "admin", redactAdminPath, adminSecurityHeaders(mux)), nil
}

func adminSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "same-origin")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self'; script-src 'self'; img-src 'self' data:; form-action 'self'; frame-ancestors 'none'")
		next.ServeHTTP(w, r)
	})
}

func (a *adminApp) requireAuth(isAPI bool, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		admin, rawToken, ok := a.currentSession(r)
		if !ok {
			if isAPI {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "authentication required"})
				return
			}
			count, err := a.st.CountAdminAccounts(r.Context())
			if err == nil && count == 0 {
				http.Redirect(w, r, "/setup", http.StatusSeeOther)
				return
			}
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}

		csrf := csrfForSession(rawToken)
		if isStateChanging(r.Method) {
			if !a.verifyCSRF(r, csrf) {
				if isAPI {
					writeJSON(w, http.StatusForbidden, map[string]string{"error": "invalid or missing CSRF token"})
					return
				}
				a.renderError(w, r, http.StatusForbidden, "Invalid Request", "Your CSRF token is missing or invalid. Please reload the page and try again.")
				return
			}
		}

		ctx := context.WithValue(r.Context(), ctxKeyAdminAccount, admin)
		ctx = context.WithValue(ctx, ctxKeySessionToken, rawToken)
		ctx = context.WithValue(ctx, ctxKeyCSRFToken, csrf)
		next(w, r.WithContext(ctx))
	}
}

func (a *adminApp) currentSession(r *http.Request) (*store.AdminAccount, string, bool) {
	cookie, err := r.Cookie(adminSessionCookieName)
	if err != nil || cookie.Value == "" {
		return nil, "", false
	}
	sess, err := a.st.GetAdminSession(r.Context(), cookie.Value)
	if err != nil {
		return nil, "", false
	}
	admin, err := a.st.GetAdminAccountByID(r.Context(), sess.AdminID)
	if err != nil {
		return nil, "", false
	}
	return admin, cookie.Value, true
}

func (a *adminApp) verifyCSRF(r *http.Request, expected string) bool {
	if !sameOriginIfPresent(r) {
		return false
	}
	provided := strings.TrimSpace(r.Header.Get("X-CSRF-Token"))
	if provided == "" && strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		_ = r.ParseForm()
		provided = strings.TrimSpace(r.PostFormValue("csrf_token"))
	}
	if provided == "" {
		return false
	}
	return crypto.ConstantTimeEqualHash(crypto.HashToken(provided), crypto.HashToken(expected))
}

func sameOriginIfPresent(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

func csrfForSession(rawSessionToken string) string {
	return crypto.HashToken(rawSessionToken + ":finrelay-csrf")
}

func isStateChanging(method string) bool {
	return method == http.MethodPost || method == http.MethodPut || method == http.MethodPatch || method == http.MethodDelete
}

func (a *adminApp) issueSessionCookie(w http.ResponseWriter, r *http.Request, adminID string) (string, error) {
	_, _ = a.st.DeleteExpiredAdminSessions(r.Context(), time.Now().UTC())
	rawToken, err := crypto.GenerateSessionToken()
	if err != nil {
		return "", err
	}
	expiresAt := time.Now().UTC().Add(adminSessionTTL)
	if _, err := a.st.CreateAdminSession(r.Context(), adminID, rawToken, expiresAt); err != nil {
		return "", err
	}
	http.SetCookie(w, &http.Cookie{
		Name:     adminSessionCookieName,
		Value:    rawToken,
		Path:     "/",
		Expires:  expiresAt,
		MaxAge:   int(adminSessionTTL.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   a.isHTTPSRequest(r),
	})
	return rawToken, nil
}

func (a *adminApp) clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     adminSessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   a.isHTTPSRequest(r),
	})
}

func (a *adminApp) isTrustedProxy(addr string) bool {
	return a.cfg != nil && a.cfg.IsTrustedProxy(addr)
}

func (a *adminApp) isHTTPSRequest(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	if !a.isTrustedProxy(r.RemoteAddr) {
		return false
	}
	first, _, _ := strings.Cut(r.Header.Get("X-Forwarded-Proto"), ",")
	return strings.EqualFold(strings.TrimSpace(first), "https")
}

func (a *adminApp) checkAuthRateLimit(w http.ResponseWriter, r *http.Request, isAPI bool) bool {
	if a.limiter.allow(clientIP(r, a.isTrustedProxy)) {
		return true
	}
	w.Header().Set("Retry-After", "60")
	if isAPI {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many authentication attempts; try again later"})
		return false
	}
	a.renderError(w, r, http.StatusTooManyRequests, "Too Many Attempts", "Too many authentication attempts from your IP. Please wait a minute and try again.")
	return false
}

func (a *adminApp) applyLogLevel(level string) {
	if a.logLevel == nil {
		return
	}
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug":
		a.logLevel.Set(slog.LevelDebug)
	case "info", "":
		a.logLevel.Set(slog.LevelInfo)
	case "warn", "warning":
		a.logLevel.Set(slog.LevelWarn)
	case "error":
		a.logLevel.Set(slog.LevelError)
	}
}

func (a *adminApp) deliveryPort() int {
	if a.cfg != nil && a.cfg.DeliveryPort > 0 {
		return a.cfg.DeliveryPort
	}
	return config.DefaultDeliveryPort
}

func (a *adminApp) adminPort() int {
	if a.cfg != nil && a.cfg.AdminPort > 0 {
		return a.cfg.AdminPort
	}
	return config.DefaultAdminPort
}

func (a *adminApp) stopUserPlayback(ctx context.Context, userID string) {
	if a.tracker == nil {
		return
	}
	a.tracker.StopUser(ctx, userID)
}

func (a *adminApp) activeSessions() []playback.ActiveSessionSnapshot {
	if a.tracker == nil {
		return []playback.ActiveSessionSnapshot{}
	}
	return a.tracker.ListActiveSessions()
}

type adminUserDTO struct {
	ID                    string           `json:"id"`
	ServerID              string           `json:"server_id"`
	ServerName            string           `json:"server_name,omitempty"`
	DisplayName           string           `json:"display_name"`
	JellyfinUsername      string           `json:"jellyfin_username"`
	JellyfinUserID        string           `json:"jellyfin_user_id"`
	JellyfinDeviceID      string           `json:"jellyfin_device_id"`
	AuthStatus            store.AuthStatus `json:"auth_status"`
	ShowCatalog           bool             `json:"show_catalog"`
	EnableSearch          bool             `json:"enable_search"`
	EnableSubtitles       bool             `json:"enable_subtitles"`
	EnableMeta            bool             `json:"enable_meta"`
	EnableImages          bool             `json:"enable_images"`
	StreamNamePrefix      string           `json:"stream_name_prefix,omitempty"`
	Enabled               bool             `json:"enabled"`
	SeerrEnabled          bool             `json:"seerr_enabled"`
	SeerrUserID           *int             `json:"seerr_user_id,omitempty"`
	SeerrSeparateManifest bool             `json:"seerr_separate_manifest"`
	LastSeenAt            *time.Time       `json:"last_seen_at,omitempty"`
	ManifestURL           string           `json:"manifest_url"`
	DirectManifestURL     string           `json:"direct_manifest_url,omitempty"`
	SeerrManifestURL      string           `json:"seerr_manifest_url,omitempty"`
}

func defaultDeliveryHost() string {
	if h, err := os.Hostname(); err == nil {
		h = strings.TrimSpace(h)
		if h != "" && !strings.ContainsAny(h, "/\\@ \t\r\n?#") {
			return h
		}
	}
	return "127.0.0.1"
}

func (a *adminApp) toUserDTO(u store.User, srvName string, globalDeliveryBase string) adminUserDTO {
	base := strings.TrimRight(strings.TrimSpace(globalDeliveryBase), "/")
	if base == "" {
		base = "http://" + net.JoinHostPort(defaultDeliveryHost(), strconv.Itoa(a.deliveryPort()))
	}
	manifestURL := fmt.Sprintf("%s/%s/manifest.json", base, u.ManifestToken)
	directManifestURL := ""
	if u.DirectManifestToken != "" {
		directManifestURL = fmt.Sprintf("%s/%s/manifest.json", base, u.DirectManifestToken)
	}
	seerrManifestURL := ""
	if u.SeerrEnabled && u.SeerrSeparateManifest && u.SeerrManifestToken != "" {
		seerrManifestURL = fmt.Sprintf("%s/%s/manifest.json", base, u.SeerrManifestToken)
	}
	return adminUserDTO{
		ID:                    u.ID,
		ServerID:              u.ServerID,
		ServerName:            srvName,
		DisplayName:           u.DisplayName,
		JellyfinUsername:      u.JellyfinUsername,
		JellyfinUserID:        u.JellyfinUserID,
		JellyfinDeviceID:      u.JellyfinDeviceID,
		AuthStatus:            u.AuthStatus,
		ShowCatalog:           u.ShowCatalog,
		EnableSearch:          u.EnableSearch,
		EnableSubtitles:       u.EnableSubtitles,
		EnableMeta:            u.EnableMeta,
		EnableImages:          u.EnableImages,
		StreamNamePrefix:      u.StreamNamePrefix,
		Enabled:               u.Enabled,
		SeerrEnabled:          u.SeerrEnabled,
		SeerrUserID:           u.SeerrUserID,
		SeerrSeparateManifest: u.SeerrSeparateManifest,
		LastSeenAt:            u.LastSeenAt,
		ManifestURL:           manifestURL,
		DirectManifestURL:     directManifestURL,
		SeerrManifestURL:      seerrManifestURL,
	}
}

func (a *adminApp) serverNameMap(ctx context.Context) map[string]string {
	servers, err := a.st.ListServers(ctx)
	if err != nil {
		return map[string]string{}
	}
	out := make(map[string]string, len(servers))
	for _, s := range servers {
		out[s.ID] = s.Name
	}
	return out
}

func decodeJSONBody(r *http.Request, dst any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	return dec.Decode(dst)
}

func credsForUser(u *store.User) jellyfin.Creds {
	return jellyfin.Creds{
		UserID:      u.JellyfinUserID,
		AccessToken: u.JellyfinAccessToken,
		DeviceID:    u.JellyfinDeviceID,
		DeviceName:  "FinRelay",
	}
}

// redactAdminPath prevents accidental leakage if a user mistakenly pastes a per-user
// delivery manifest URL onto the Admin port.
func redactAdminPath(path string) string {
	if path == "/" || path == "/health" || path == "/favicon.ico" ||
		path == "/setup" || path == "/login" || path == "/logout" ||
		path == "/servers" || path == "/users" || path == "/settings" ||
		strings.HasPrefix(path, "/servers/") ||
		strings.HasPrefix(path, "/users/") ||
		strings.HasPrefix(path, "/api/") ||
		strings.HasPrefix(path, "/static/") {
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

func currentAdminFromCtx(ctx context.Context) *store.AdminAccount {
	a, _ := ctx.Value(ctxKeyAdminAccount).(*store.AdminAccount)
	return a
}

func currentCSRFFromCtx(ctx context.Context) string {
	c, _ := ctx.Value(ctxKeyCSRFToken).(string)
	return c
}

func currentSessionTokenFromCtx(ctx context.Context) string {
	t, _ := ctx.Value(ctxKeySessionToken).(string)
	return t
}

func isDuplicateOrConflict(err error) bool {
	return errors.Is(err, store.ErrConflict)
}
