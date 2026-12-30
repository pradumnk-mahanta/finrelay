package server

import (
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/pradumnk-mahanta/finrelay/src/nuvio"
	"github.com/pradumnk-mahanta/finrelay/src/seerr"
	"github.com/pradumnk-mahanta/finrelay/src/store"
)

// --- Phase 6C: Nuvio Watch-State Sync Admin API ---

func (a *adminApp) handleAPIUserSyncNuvioProfiles(w http.ResponseWriter, r *http.Request) {
	if !a.checkAuthRateLimit(w, r, true) {
		return
	}
	userID := r.PathValue("id")
	if _, err := a.st.GetUser(r.Context(), userID); errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "user not found"})
		return
	} else if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to load user"})
		return
	}

	var req struct {
		Email      string `json:"email"`
		Password   string `json:"password"`
		APIBaseURL string `json:"api_base_url"`
		AnonKey    string `json:"anon_key"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	rawBase := strings.TrimSpace(req.APIBaseURL)
	if rawBase == "" {
		rawBase = store.DefaultNuvioAPIBaseURL
	}
	apiBaseURL, err := store.NormalizeBaseURL(rawBase, true)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	anonKey := strings.TrimSpace(req.AnonKey)
	if anonKey == "" {
		if existing, err := a.st.GetUserSyncConfig(r.Context(), userID); err == nil {
			anonKey = existing.AnonKey
		}
	}

	tok, err := a.nuvioClient.SignIn(r.Context(), apiBaseURL, anonKey, req.Email, req.Password)
	// Discard plaintext password immediately.
	req.Password = ""
	if err != nil {
		if errors.Is(err, nuvio.ErrInvalidAPIKey) {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": "nuvio rejected the supabase api key"})
			return
		}
		if errors.Is(err, nuvio.ErrUnauthorized) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "nuvio rejected email or password"})
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "failed to reach nuvio auth"})
		return
	}

	profiles, err := a.nuvioClient.PullProfiles(r.Context(), apiBaseURL, anonKey, tok.AccessToken)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "failed to fetch nuvio profiles"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"profiles": profiles})
}

func (a *adminApp) handleAPIUserSyncGet(w http.ResponseWriter, r *http.Request) {
	cfg, err := a.st.GetUserSyncConfig(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusOK, map[string]any{"configured": false})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to load sync config"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"configured": true, "sync": cfg})
}

func (a *adminApp) handleAPIUserSyncPut(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID := r.PathValue("id")
	if _, err := a.st.GetUser(ctx, userID); errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "user not found"})
		return
	} else if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to load user"})
		return
	}

	var req struct {
		Enabled             bool   `json:"enabled"`
		Direction           string `json:"direction"`
		APIBaseURL          string `json:"api_base_url"`
		AnonKey             string `json:"anon_key"`
		ClearAnonKey        bool   `json:"clear_anon_key"`
		Email               string `json:"email"`
		Password            string `json:"password"`
		ProfileIndex        int    `json:"profile_index"`
		ProfileName         string `json:"profile_name"`
		PollIntervalSeconds int    `json:"poll_interval_seconds"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}

	if req.Password != "" && !a.checkAuthRateLimit(w, r, true) {
		return
	}

	existing, _ := a.st.GetUserSyncConfig(ctx, userID)
	rawBase := strings.TrimSpace(req.APIBaseURL)
	if rawBase == "" {
		if existing != nil && existing.APIBaseURL != "" {
			rawBase = existing.APIBaseURL
		} else {
			rawBase = store.DefaultNuvioAPIBaseURL
		}
	}
	apiBaseURL, err := store.NormalizeBaseURL(rawBase, true)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	anonKey := strings.TrimSpace(req.AnonKey)
	if !req.ClearAnonKey && anonKey == "" && existing != nil {
		anonKey = existing.AnonKey
	}

	in := store.UserSyncConfigInput{
		UserID:              userID,
		Provider:            store.SyncProviderNuvio,
		Enabled:             req.Enabled,
		Direction:           store.SyncDirection(strings.TrimSpace(req.Direction)),
		APIBaseURL:          apiBaseURL,
		AnonKey:             req.AnonKey,
		ClearAnonKey:        req.ClearAnonKey,
		AccountEmail:        strings.TrimSpace(req.Email),
		ProfileIndex:        req.ProfileIndex,
		ProfileName:         strings.TrimSpace(req.ProfileName),
		PollIntervalSeconds: req.PollIntervalSeconds,
		AuthStatus:          store.AuthStatusActive,
	}
	if in.ProfileIndex == 0 {
		in.ProfileIndex = 1
	}
	if existing != nil && req.Password == "" {
		in.AuthStatus = existing.AuthStatus
	}

	if req.Password != "" {
		email := strings.TrimSpace(req.Email)
		if email == "" && existing != nil {
			email = existing.AccountEmail
		}
		tok, err := a.nuvioClient.SignIn(ctx, apiBaseURL, anonKey, email, req.Password)
		req.Password = ""
		if err != nil {
			if errors.Is(err, nuvio.ErrInvalidAPIKey) {
				writeJSON(w, http.StatusBadGateway, map[string]string{"error": "nuvio rejected the supabase api key"})
				return
			}
			if errors.Is(err, nuvio.ErrUnauthorized) {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "nuvio rejected email or password"})
				return
			}
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": "failed to authenticate with nuvio"})
			return
		}
		in.AccountEmail = email
		in.AccessToken = tok.AccessToken
		in.RefreshToken = tok.RefreshToken
		in.TokenExpiresAt = &tok.ExpiresAt
		in.AuthStatus = store.AuthStatusActive
		if in.ProfileName == "" {
			if profiles, err := a.nuvioClient.PullProfiles(ctx, apiBaseURL, anonKey, tok.AccessToken); err == nil {
				for _, p := range profiles {
					if p.ProfileIndex == in.ProfileIndex {
						in.ProfileName = p.Name
						break
					}
				}
			}
		}
	} else if existing == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "password is required to connect nuvio"})
		return
	}

	saved, err := a.st.UpsertUserSyncConfig(ctx, in)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if a.syncer != nil {
		a.syncer.NotifyConfigChanged(userID)
	}
	a.logger.Info("updated user nuvio sync config", "user_id", userID, "enabled", saved.Enabled, "direction", saved.Direction)
	writeJSON(w, http.StatusOK, map[string]any{"configured": true, "sync": saved})
}

func (a *adminApp) handleAPIUserSyncRun(w http.ResponseWriter, r *http.Request) {
	if a.syncer == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "sync engine unavailable"})
		return
	}
	sum, err := a.syncer.SyncUserNow(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "sync is not configured for this user"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusBadGateway, sum)
		return
	}
	writeJSON(w, http.StatusOK, sum)
}

func (a *adminApp) handleAPIUserSyncDelete(w http.ResponseWriter, r *http.Request) {
	userID := r.PathValue("id")
	if err := a.st.DeleteUserSyncConfig(r.Context(), userID); errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "sync config not found"})
		return
	} else if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to delete sync config"})
		return
	}
	if a.syncer != nil {
		a.syncer.NotifyConfigChanged(userID)
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

// --- Phase 10C: Seerr Admin API ---

func (a *adminApp) handleAPISeerrGet(w http.ResponseWriter, r *http.Request) {
	srv, err := a.st.GetSeerrServerByJellyfinServerID(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusOK, map[string]any{"configured": false})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to load seerr config"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"configured": true, "seerr": srv})
}

func (a *adminApp) handleAPISeerrPut(w http.ResponseWriter, r *http.Request) {
	jfServerID := r.PathValue("id")
	var req struct {
		Name               string `json:"name"`
		URL                string `json:"url"`
		APIKey             string `json:"api_key"`
		TMDBAPIKey         string `json:"tmdb_api_key"`
		ClearTMDBAPIKey    bool   `json:"clear_tmdb_api_key"`
		Enabled            *bool  `json:"enabled"`
		ActionMode         string `json:"action_mode"`
		TVRequestScope     string `json:"tv_request_scope"`
		Request4K          bool   `json:"request_4k"`
		ShowExistingStatus *bool  `json:"show_existing_status"`
		RateLimitPerHour   int    `json:"rate_limit_per_hour"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	showExisting := true
	if req.ShowExistingStatus != nil {
		showExisting = *req.ShowExistingStatus
	}
	saved, err := a.st.UpsertSeerrServer(r.Context(), store.SeerrServerInput{
		JellyfinServerID:   jfServerID,
		Name:               req.Name,
		URL:                req.URL,
		APIKey:             req.APIKey,
		TMDBAPIKey:         req.TMDBAPIKey,
		ClearTMDBAPIKey:    req.ClearTMDBAPIKey,
		Enabled:            enabled,
		ActionMode:         store.SeerrActionMode(strings.TrimSpace(req.ActionMode)),
		TVRequestScope:     store.SeerrTVScope(strings.TrimSpace(req.TVRequestScope)),
		Request4K:          req.Request4K,
		ShowExistingStatus: showExisting,
		RateLimitPerHour:   req.RateLimitPerHour,
	})
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "jellyfin server not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"configured": true, "seerr": saved})
}

func (a *adminApp) handleAPISeerrDelete(w http.ResponseWriter, r *http.Request) {
	if err := a.st.DeleteSeerrServerByJellyfinServerID(r.Context(), r.PathValue("id")); errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "seerr config not found"})
		return
	} else if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to delete seerr config"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

func (a *adminApp) handleAPISeerrTest(w http.ResponseWriter, r *http.Request) {
	jfServerID := r.PathValue("id")
	var req struct {
		URL    string `json:"url"`
		APIKey string `json:"api_key"`
	}
	if r.Body != nil {
		if err := decodeJSONBody(r, &req); err != nil && !errors.Is(err, io.EOF) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid request body"})
			return
		}
	}
	existing, _ := a.st.GetSeerrServerByJellyfinServerID(r.Context(), jfServerID)
	rawURL := strings.TrimSpace(req.URL)
	if rawURL == "" && existing != nil {
		rawURL = existing.URL
	}
	normURL, err := store.NormalizeBaseURL(rawURL, true)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	apiKey := strings.TrimSpace(req.APIKey)
	if apiKey == "" && existing != nil {
		apiKey = existing.APIKey
	}
	if apiKey == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "seerr api key is required"})
		return
	}
	info, err := a.seerrClient.GetStatus(r.Context(), normURL, apiKey)
	if err != nil {
		if errors.Is(err, seerr.ErrUnauthorized) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "seerr rejected api key"})
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "version": info.Version})
}

func (a *adminApp) handleAPIUserSeerrDetect(w http.ResponseWriter, r *http.Request) {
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
	seerrSrv, err := a.st.GetSeerrServerByJellyfinServerID(ctx, u.ServerID)
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "seerr is not configured for this user's jellyfin server"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "failed to load seerr config"})
		return
	}
	su, err := a.seerrClient.GetUserByJellyfinID(ctx, seerrSrv.URL, seerrSrv.APIKey, u.JellyfinUserID)
	if err != nil {
		if errors.Is(err, seerr.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "no matching seerr user found for this jellyfin account"})
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"seerr_user_id": su.ID,
		"display_name":  su.DisplayName,
		"email":         su.Email,
	})
}

func (a *adminApp) handleAPIUserSeerrUpdate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID := r.PathValue("id")
	var req struct {
		SeerrEnabled          bool  `json:"seerr_enabled"`
		SeerrUserID           *int  `json:"seerr_user_id"`
		SeerrSeparateManifest *bool `json:"seerr_separate_manifest"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	var err error
	if req.SeerrSeparateManifest != nil {
		err = a.st.UpdateUserSeerrOptions(ctx, userID, req.SeerrEnabled, req.SeerrUserID, *req.SeerrSeparateManifest)
	} else {
		err = a.st.UpdateUserSeerrSettings(ctx, userID, req.SeerrEnabled, req.SeerrUserID)
	}
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "user not found"})
		return
	} else if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	a.deliveryCache.InvalidateUser(userID)
	u, err := a.st.GetUser(ctx, userID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to reload user"})
		return
	}
	srvNames := a.serverNameMap(ctx)
	globalBase, _ := a.st.GetSetting(ctx, store.SettingDefaultDeliveryBaseURL)
	writeJSON(w, http.StatusOK, a.toUserDTO(*u, srvNames[u.ServerID], globalBase))
}

func (a *adminApp) handleAPIUserSeerrTokenRotate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	if _, err := a.st.RotateUserSeerrManifestToken(ctx, id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "user not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to rotate seerr token"})
		return
	}
	a.deliveryCache.InvalidateUser(id)
	u, err := a.st.GetUser(ctx, id)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to reload user"})
		return
	}
	srvNames := a.serverNameMap(ctx)
	globalBase, _ := a.st.GetSetting(ctx, store.SettingDefaultDeliveryBaseURL)
	writeJSON(w, http.StatusOK, a.toUserDTO(*u, srvNames[u.ServerID], globalBase))
}
