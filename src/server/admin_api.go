package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"

	"github.com/pradumnk-mahanta/finrelay/src/crypto"
	"github.com/pradumnk-mahanta/finrelay/src/jellyfin"
	"github.com/pradumnk-mahanta/finrelay/src/store"
)

func (a *adminApp) handleAPIStatus(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	dbStatus := "ok"
	overall := "ok"
	code := http.StatusOK
	if err := a.st.Ping(ctx); err != nil {
		dbStatus = "error"
		overall = "degraded"
		code = http.StatusServiceUnavailable
	}
	adminInitialized := false
	if dbStatus == "ok" {
		if n, err := a.st.CountAdminAccounts(ctx); err == nil {
			adminInitialized = n > 0
		}
	}

	payload := map[string]any{
		"status":            overall,
		"version":           a.version,
		"db":                dbStatus,
		"admin_initialized": adminInitialized,
	}

	// Only expose counts and session metrics to authenticated admins.
	if _, _, authed := a.currentSession(r); authed && dbStatus == "ok" {
		if servers, err := a.st.ListServers(ctx); err == nil {
			payload["servers"] = len(servers)
		}
		if users, err := a.st.ListUsers(ctx); err == nil {
			payload["users"] = len(users)
		}
		payload["active_sessions"] = len(a.activeSessions())
	}
	writeJSON(w, code, payload)
}

func (a *adminApp) handleAPILogin(w http.ResponseWriter, r *http.Request) {
	if !sameOriginIfPresent(r) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "cross-origin login rejected"})
		return
	}
	if !a.checkAuthRateLimit(w, r, true) {
		return
	}

	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}

	acc, err := a.st.GetAdminAccountByUsername(r.Context(), req.Username)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid credentials"})
		return
	}
	ok, err := crypto.VerifyPassword(req.Password, acc.PasswordHash)
	if err != nil || !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid credentials"})
		return
	}

	rawToken, err := a.issueSessionCookie(w, r, acc.ID)
	if err != nil {
		a.logger.Error("issue admin session", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to create session"})
		return
	}
	a.logger.Info("admin logged in", "username", acc.Username)
	writeJSON(w, http.StatusOK, map[string]any{
		"username":   acc.Username,
		"csrf_token": csrfForSession(rawToken),
	})
}

func (a *adminApp) handleAPILogout(w http.ResponseWriter, r *http.Request) {
	if tok := currentSessionTokenFromCtx(r.Context()); tok != "" {
		_ = a.st.DeleteAdminSession(r.Context(), tok)
	}
	clearSessionCookie(w, r)
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (a *adminApp) handleAPISessions(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"sessions": a.activeSessions(),
	})
}

func (a *adminApp) handleAPIServersList(w http.ResponseWriter, r *http.Request) {
	servers, err := a.st.ListServers(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to list servers"})
		return
	}
	if servers == nil {
		servers = []store.JellyfinServer{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"servers": servers})
}

func (a *adminApp) handleAPIServerCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name        string `json:"name"`
		InternalURL string `json:"internal_url"`
		PublicURL   string `json:"public_url"`
		IsDefault   bool   `json:"is_default"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	srv, err := a.st.CreateServer(r.Context(), store.ServerInput{
		Name:        req.Name,
		InternalURL: req.InternalURL,
		PublicURL:   req.PublicURL,
		IsDefault:   req.IsDefault,
	})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, srv)
}

func (a *adminApp) handleAPIServerUpdate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Name        string `json:"name"`
		InternalURL string `json:"internal_url"`
		PublicURL   string `json:"public_url"`
		IsDefault   bool   `json:"is_default"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	srv, err := a.st.UpdateServer(r.Context(), id, store.ServerInput{
		Name:        req.Name,
		InternalURL: req.InternalURL,
		PublicURL:   req.PublicURL,
		IsDefault:   req.IsDefault,
	})
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "server not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, srv)
}

func (a *adminApp) handleAPIServerDelete(w http.ResponseWriter, r *http.Request) {
	err := a.st.DeleteServer(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "server not found"})
		return
	}
	if isDuplicateOrConflict(err) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "cannot delete server with assigned users"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to delete server"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

func (a *adminApp) handleAPIServerTestID(w http.ResponseWriter, r *http.Request) {
	srv, err := a.st.GetServer(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "server not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to load server"})
		return
	}
	info, err := a.jf.GetPublicSystemInfo(r.Context(), srv.InternalURL)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"server_name": info.ServerName,
		"version":     info.Version,
		"server_id":   info.ID,
	})
}

func (a *adminApp) handleAPIServerTestURL(w http.ResponseWriter, r *http.Request) {
	var req struct {
		InternalURL string `json:"internal_url"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	info, err := a.jf.GetPublicSystemInfo(r.Context(), strings.TrimRight(strings.TrimSpace(req.InternalURL), "/"))
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"server_name": info.ServerName,
		"version":     info.Version,
		"server_id":   info.ID,
	})
}

func (a *adminApp) handleAPIUsersList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	users, err := a.st.ListUsers(ctx)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to list users"})
		return
	}
	srvNames := a.serverNameMap(ctx)
	globalBase, _ := a.st.GetSetting(ctx, store.SettingDefaultDeliveryBaseURL)

	out := make([]adminUserDTO, 0, len(users))
	for _, u := range users {
		out = append(out, a.toUserDTO(u, srvNames[u.ServerID], globalBase))
	}
	writeJSON(w, http.StatusOK, map[string]any{"users": out})
}

func (a *adminApp) handleAPIUserGet(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u, err := a.st.GetUser(ctx, r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "user not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to load user"})
		return
	}
	srvNames := a.serverNameMap(ctx)
	globalBase, _ := a.st.GetSetting(ctx, store.SettingDefaultDeliveryBaseURL)
	writeJSON(w, http.StatusOK, a.toUserDTO(*u, srvNames[u.ServerID], globalBase))
}

func (a *adminApp) handleAPIUserCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ServerID                  string             `json:"server_id"`
		DisplayName               string             `json:"display_name"`
		JellyfinUsername          string             `json:"jellyfin_username"`
		JellyfinPassword          string             `json:"jellyfin_password"`
		DeliveryMode              store.DeliveryMode `json:"delivery_mode"`
		DeliveryBaseURLOverride   string             `json:"delivery_base_url_override"`
		DirectJellyfinURLOverride string             `json:"direct_jellyfin_url_override"`
		ShowCatalog               *bool              `json:"show_catalog"`
		EnableSearch              *bool              `json:"enable_search"`
		EnableSubtitles           *bool              `json:"enable_subtitles"`
		AllowedLibraryIDs         []string           `json:"allowed_library_ids"`
		StreamNamePrefix          string             `json:"stream_name_prefix"`
		Enabled                   *bool              `json:"enabled"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}

	ctx := r.Context()
	srv, err := a.st.GetServer(ctx, req.ServerID)
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "selected jellyfin server not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to load jellyfin server"})
		return
	}

	deviceID, err := crypto.NewUUID()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to generate device id"})
		return
	}
	deviceID = "finrelay-auth-" + deviceID
	displayName := strings.TrimSpace(req.DisplayName)
	if displayName == "" {
		displayName = strings.TrimSpace(req.JellyfinUsername)
	}

	auth, err := a.jf.AuthenticateByName(ctx, srv.InternalURL, deviceID, "Finrelay ("+displayName+")", req.JellyfinUsername, req.JellyfinPassword)
	// Discard plaintext password immediately.
	req.JellyfinPassword = ""
	if err != nil {
		if errors.Is(err, jellyfin.ErrUnauthorized) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "jellyfin rejected username or password"})
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "failed to authenticate with jellyfin"})
		return
	}

	settings, _ := a.st.GetAppSettings(ctx)
	mode := req.DeliveryMode
	if mode == "" {
		mode = settings.DefaultDeliveryMode
		if mode == "" {
			mode = store.DeliveryModeProxied
		}
	}

	showCatalog, enableSearch, enableSubs, enabled := true, true, true, true
	if req.ShowCatalog != nil {
		showCatalog = *req.ShowCatalog
	}
	if req.EnableSearch != nil {
		enableSearch = *req.EnableSearch
	}
	if req.EnableSubtitles != nil {
		enableSubs = *req.EnableSubtitles
	}
	if req.Enabled != nil {
		enabled = *req.Enabled
	}

	u, err := a.st.CreateUser(ctx, store.CreateUserInput{
		ServerID:                  srv.ID,
		DisplayName:               displayName,
		JellyfinUsername:          auth.Username,
		JellyfinUserID:            auth.UserID,
		JellyfinAccessToken:       auth.AccessToken,
		DeliveryMode:              mode,
		DeliveryBaseURLOverride:   req.DeliveryBaseURLOverride,
		DirectJellyfinURLOverride: req.DirectJellyfinURLOverride,
		ShowCatalog:               showCatalog,
		EnableSearch:              enableSearch,
		EnableSubtitles:           enableSubs,
		AllowedLibraryIDs:         req.AllowedLibraryIDs,
		StreamNamePrefix:          req.StreamNamePrefix,
		Enabled:                   enabled,
	})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	globalBase := settings.DefaultDeliveryBaseURL
	a.logger.Info("created user mapping", "user_id", u.ID, "server_id", srv.ID, "delivery_mode", u.DeliveryMode)
	writeJSON(w, http.StatusCreated, a.toUserDTO(*u, srv.Name, globalBase))
}

func (a *adminApp) handleAPIUserUpdate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		DisplayName               string             `json:"display_name"`
		DeliveryMode              store.DeliveryMode `json:"delivery_mode"`
		DeliveryBaseURLOverride   string             `json:"delivery_base_url_override"`
		DirectJellyfinURLOverride string             `json:"direct_jellyfin_url_override"`
		ShowCatalog               bool               `json:"show_catalog"`
		EnableSearch              bool               `json:"enable_search"`
		EnableSubtitles           bool               `json:"enable_subtitles"`
		AllowedLibraryIDs         []string           `json:"allowed_library_ids"`
		StreamNamePrefix          string             `json:"stream_name_prefix"`
		Enabled                   bool               `json:"enabled"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	ctx := r.Context()
	u, err := a.st.UpdateUser(ctx, id, store.UpdateUserInput{
		DisplayName:               req.DisplayName,
		DeliveryMode:              req.DeliveryMode,
		DeliveryBaseURLOverride:   req.DeliveryBaseURLOverride,
		DirectJellyfinURLOverride: req.DirectJellyfinURLOverride,
		ShowCatalog:               req.ShowCatalog,
		EnableSearch:              req.EnableSearch,
		EnableSubtitles:           req.EnableSubtitles,
		AllowedLibraryIDs:         req.AllowedLibraryIDs,
		StreamNamePrefix:          req.StreamNamePrefix,
		Enabled:                   req.Enabled,
	})
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "user not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	a.res.InvalidateUser(id)
	srvNames := a.serverNameMap(ctx)
	globalBase, _ := a.st.GetSetting(ctx, store.SettingDefaultDeliveryBaseURL)
	writeJSON(w, http.StatusOK, a.toUserDTO(*u, srvNames[u.ServerID], globalBase))
}

func (a *adminApp) handleAPIUserDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	err := a.st.DeleteUser(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "user not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to delete user"})
		return
	}
	a.res.InvalidateUser(id)
	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

func (a *adminApp) handleAPIUserRotateToken(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	if _, err := a.st.RotateUserManifestToken(ctx, id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "user not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to rotate token"})
		return
	}
	a.res.InvalidateUser(id)
	u, err := a.st.GetUser(ctx, id)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to reload user"})
		return
	}
	srvNames := a.serverNameMap(ctx)
	globalBase, _ := a.st.GetSetting(ctx, store.SettingDefaultDeliveryBaseURL)
	a.logger.Info("rotated user manifest token", "user_id", id)
	writeJSON(w, http.StatusOK, a.toUserDTO(*u, srvNames[u.ServerID], globalBase))
}

func (a *adminApp) handleAPIUserReauth(w http.ResponseWriter, r *http.Request) {
	var req struct {
		JellyfinUsername string `json:"jellyfin_username"`
		JellyfinPassword string `json:"jellyfin_password"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}

	ctx := r.Context()
	id := r.PathValue("id")
	u, err := a.st.GetUser(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "user not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to load user"})
		return
	}
	srv, err := a.st.GetServer(ctx, u.ServerID)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "jellyfin server unavailable"})
		return
	}
	username := strings.TrimSpace(req.JellyfinUsername)
	if username == "" {
		username = u.JellyfinUsername
	}

	auth, err := a.jf.AuthenticateByName(ctx, srv.InternalURL, u.JellyfinDeviceID, "Finrelay ("+u.DisplayName+")", username, req.JellyfinPassword)
	req.JellyfinPassword = ""
	if err != nil {
		if errors.Is(err, jellyfin.ErrUnauthorized) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "jellyfin rejected username or password"})
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "failed to authenticate with jellyfin"})
		return
	}

	if err := a.st.UpdateUserAuth(ctx, id, auth.Username, auth.UserID, auth.AccessToken, store.AuthStatusActive); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to update user credentials"})
		return
	}
	a.res.InvalidateUser(id)
	a.logger.Info("re-authenticated jellyfin user", "user_id", id)
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "auth_status": string(store.AuthStatusActive)})
}

func (a *adminApp) handleAPIUserLibraries(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u, err := a.st.GetUser(ctx, r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "user not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to load user"})
		return
	}
	srv, err := a.st.GetServer(ctx, u.ServerID)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "jellyfin server unavailable"})
		return
	}

	views, err := a.jf.GetUserViews(ctx, srv.InternalURL, credsForUser(u))
	if errors.Is(err, jellyfin.ErrUnauthorized) {
		_ = a.st.SetUserAuthStatus(ctx, u.ID, store.AuthStatusExpired)
		a.res.InvalidateUser(u.ID)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "jellyfin authentication expired"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "failed to fetch jellyfin libraries"})
		return
	}

	type libView struct {
		ID             string `json:"id"`
		Name           string `json:"name"`
		CollectionType string `json:"collection_type"`
	}
	libs := make([]libView, 0, len(views))
	for _, v := range views {
		libs = append(libs, libView{
			ID:             v.ID,
			Name:           v.Name,
			CollectionType: v.CollectionType,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"libraries": libs})
}

func (a *adminApp) handleAPIUserLookup(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	rawID := strings.TrimSpace(req.ID)
	if rawID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "id is required"})
		return
	}
	mediaType := strings.ToLower(strings.TrimSpace(req.Type))
	if mediaType == "" {
		if strings.Count(rawID, ":") >= 2 && (strings.HasPrefix(rawID, "tt") || strings.HasPrefix(rawID, "tmdb:") || strings.HasPrefix(rawID, "tvdb:")) {
			mediaType = "series"
		} else {
			mediaType = "movie"
		}
	}

	ctx := r.Context()
	u, err := a.st.GetUser(ctx, r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "user not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to load user"})
		return
	}
	srv, err := a.st.GetServer(ctx, u.ServerID)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "jellyfin server unavailable"})
		return
	}

	// Clone request targeting the Delivery port so fallback base URLs reflect :7000 instead of :7001.
	lookupReq := r.Clone(ctx)
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil && h != "" {
		host = net.JoinHostPort(h, fmt.Sprintf("%d", a.deliveryPort()))
	} else if host != "" {
		host = net.JoinHostPort(host, fmt.Sprintf("%d", a.deliveryPort()))
	} else {
		host = fmt.Sprintf("finrelay:%d", a.deliveryPort())
	}
	lookupReq.Host = host

	// Capture exact Stremio JSON output from the shared handlers without duplicating formatting logic.
	streamRec := httptest.NewRecorder()
	a.stremioSvc.ServeStream(streamRec, lookupReq, u, srv, mediaType, rawID)
	if streamRec.Code == http.StatusUnauthorized {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "jellyfin authentication expired"})
		return
	}

	subsRec := httptest.NewRecorder()
	a.stremioSvc.ServeSubtitles(subsRec, lookupReq, u, srv, mediaType, rawID)

	writeJSON(w, http.StatusOK, map[string]any{
		"type":      mediaType,
		"id":        rawID,
		"streams":   json.RawMessage(strings.TrimSpace(streamRec.Body.String())),
		"subtitles": json.RawMessage(strings.TrimSpace(subsRec.Body.String())),
	})
}

func (a *adminApp) handleAPISettingsGet(w http.ResponseWriter, r *http.Request) {
	settings, err := a.st.GetAppSettings(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to load settings"})
		return
	}
	writeJSON(w, http.StatusOK, settings)
}

func (a *adminApp) handleAPISettingsUpdate(w http.ResponseWriter, r *http.Request) {
	var in store.AppSettings
	if err := decodeJSONBody(r, &in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	if err := a.st.UpdateAppSettings(r.Context(), in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	a.applyLogLevel(in.LogLevel)
	updated, err := a.st.GetAppSettings(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to reload settings"})
		return
	}
	writeJSON(w, http.StatusOK, updated)
}
