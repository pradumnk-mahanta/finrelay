package server

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/pradumnk-mahanta/finrelay/src/config"
	"github.com/pradumnk-mahanta/finrelay/src/crypto"
	"github.com/pradumnk-mahanta/finrelay/src/jellyfin"
	"github.com/pradumnk-mahanta/finrelay/src/playback"
	"github.com/pradumnk-mahanta/finrelay/src/store"
)

type pageData struct {
	Title        string
	Nav          string
	Version      string
	AdminUser    string
	CSRFToken    string
	Flash        string
	Error        string
	DeliveryPort        int
	DefaultDeliveryHost string
	AdminPort           int

	// Overview
	DBStatus    string
	ServerCount int
	UserCount   int
	Sessions    []playback.ActiveSessionSnapshot

	// Auth pages
	IsSetup bool

	// Servers
	Servers []store.JellyfinServer

	// Users
	Users         []adminUserDTO
	EditUser      *adminUserDTO
	DefaultMode   store.DeliveryMode
	GlobalBaseURL string

	// Settings
	Settings store.AppSettings

	// Error page
	ErrorCode    int
	ErrorHeading string
	ErrorMessage string
}

var flashMessages = map[string]string{
	"server_saved":   "Jellyfin server saved.",
	"server_deleted": "Jellyfin server deleted.",
	"user_created":   "User authenticated and manifest URL created.",
	"user_saved":     "User settings saved.",
	"token_rotated":         "Proxied manifest token rotated. The previous URL is now invalid.",
	"direct_token_rotated":  "Direct manifest token rotated. The previous URL is now invalid.",
	"direct_token_disabled": "Direct manifest URL disabled. It now returns 404.",
	"user_reauthed":  "Jellyfin credentials refreshed.",
	"user_deleted":   "User deleted.",
	"settings_saved": "Global settings saved.",
	"password_saved": "Admin password updated. Other sessions have been signed out.",
}

var errorMessages = map[string]string{
	"invalid_login":        "Invalid username or password.",
	"setup_invalid":        "Username is required and password must be at least 8 characters.",
	"setup_mismatch":       "Passwords do not match.",
	"server_invalid":       "Please provide a valid server name and http/https URL.",
	"server_has_users":     "Cannot delete a server that still has users assigned to it.",
	"user_auth_failed":     "Jellyfin rejected those credentials. Check the username and password.",
	"user_jf_unreachable":  "Could not reach the selected Jellyfin server.",
	"user_invalid":         "Invalid user details or URL override.",
	"settings_invalid":     "Invalid settings values. Please check URLs and numeric bounds.",
	"password_wrong":       "Current password is incorrect.",
	"password_invalid":     "New password must be at least 8 characters.",
	"password_mismatch":    "New passwords do not match.",
}

func (a *adminApp) basePageData(r *http.Request, title, nav string) pageData {
	d := pageData{
		Title:        title,
		Nav:          nav,
		Version:      a.version,
		CSRFToken:    currentCSRFFromCtx(r.Context()),
		Flash:        flashMessages[r.URL.Query().Get("msg")],
		Error:        errorMessages[r.URL.Query().Get("err")],
		DeliveryPort:        a.deliveryPort(),
		DefaultDeliveryHost: defaultDeliveryHost(),
		AdminPort:           a.adminPort(),
	}
	if acc := currentAdminFromCtx(r.Context()); acc != nil {
		d.AdminUser = acc.Username
	}
	return d
}

func (a *adminApp) renderPage(w http.ResponseWriter, status int, name string, data pageData) {
	tmpl, ok := a.pages[name]
	if !ok {
		a.logger.Error("missing dashboard template", "template", name)
		http.Error(w, "template error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := tmpl.ExecuteTemplate(w, "layout.html", data); err != nil {
		a.logger.Error("render template", "template", name, "error", err)
	}
}

func (a *adminApp) renderError(w http.ResponseWriter, r *http.Request, code int, heading, msg string) {
	d := a.basePageData(r, heading, "")
	d.ErrorCode = code
	d.ErrorHeading = heading
	d.ErrorMessage = msg
	a.renderPage(w, code, "error.html", d)
}

func (a *adminApp) handleSetupPage(w http.ResponseWriter, r *http.Request) {
	count, err := a.st.CountAdminAccounts(r.Context())
	if err == nil && count > 0 {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	d := a.basePageData(r, "First-Run Setup", "")
	d.IsSetup = true
	a.renderPage(w, http.StatusOK, "auth.html", d)
}

func (a *adminApp) handleSetupSubmit(w http.ResponseWriter, r *http.Request) {
	if !sameOriginIfPresent(r) {
		a.renderError(w, r, http.StatusForbidden, "Forbidden", "Cross-origin setup request rejected.")
		return
	}
	if !a.checkAuthRateLimit(w, r, false) {
		return
	}
	count, err := a.st.CountAdminAccounts(r.Context())
	if err != nil {
		a.renderError(w, r, http.StatusInternalServerError, "Database Error", "Could not check admin setup status.")
		return
	}
	if count > 0 {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}

	_ = r.ParseForm()
	username := strings.TrimSpace(r.PostFormValue("username"))
	password := r.PostFormValue("password")
	confirm := r.PostFormValue("confirm_password")
	if username == "" || len(password) < config.MinAdminPasswordLen {
		http.Redirect(w, r, "/setup?err=setup_invalid", http.StatusSeeOther)
		return
	}
	if password != confirm {
		http.Redirect(w, r, "/setup?err=setup_mismatch", http.StatusSeeOther)
		return
	}

	hash, err := crypto.HashPassword(password)
	if err != nil {
		a.renderError(w, r, http.StatusInternalServerError, "Error", "Failed to hash admin password.")
		return
	}
	acc, err := a.st.CreateFirstAdminAccount(r.Context(), username, hash)
	if err != nil {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	if _, err := a.issueSessionCookie(w, r, acc.ID); err != nil {
		a.renderError(w, r, http.StatusInternalServerError, "Session Error", "Failed to create login session.")
		return
	}
	a.logger.Info("completed first-run admin setup", "username", acc.Username)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (a *adminApp) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	count, err := a.st.CountAdminAccounts(r.Context())
	if err == nil && count == 0 {
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
		return
	}
	if _, _, ok := a.currentSession(r); ok {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	d := a.basePageData(r, "Sign In", "")
	a.renderPage(w, http.StatusOK, "auth.html", d)
}

func (a *adminApp) handleLoginSubmit(w http.ResponseWriter, r *http.Request) {
	if !sameOriginIfPresent(r) {
		a.renderError(w, r, http.StatusForbidden, "Forbidden", "Cross-origin login request rejected.")
		return
	}
	if !a.checkAuthRateLimit(w, r, false) {
		return
	}
	_ = r.ParseForm()
	username := strings.TrimSpace(r.PostFormValue("username"))
	password := r.PostFormValue("password")

	acc, err := a.st.GetAdminAccountByUsername(r.Context(), username)
	if err != nil {
		http.Redirect(w, r, "/login?err=invalid_login", http.StatusSeeOther)
		return
	}
	ok, err := crypto.VerifyPassword(password, acc.PasswordHash)
	if err != nil || !ok {
		http.Redirect(w, r, "/login?err=invalid_login", http.StatusSeeOther)
		return
	}
	if _, err := a.issueSessionCookie(w, r, acc.ID); err != nil {
		a.renderError(w, r, http.StatusInternalServerError, "Session Error", "Failed to create login session.")
		return
	}
	a.logger.Info("admin logged in", "username", acc.Username)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (a *adminApp) handleLogoutSubmit(w http.ResponseWriter, r *http.Request) {
	if tok := currentSessionTokenFromCtx(r.Context()); tok != "" {
		_ = a.st.DeleteAdminSession(r.Context(), tok)
	}
	a.clearSessionCookie(w, r)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (a *adminApp) handleOverviewPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	d := a.basePageData(r, "Overview", "overview")
	d.DBStatus = "ok"
	if err := a.st.Ping(ctx); err != nil {
		d.DBStatus = "error"
	}
	if servers, err := a.st.ListServers(ctx); err == nil {
		d.ServerCount = len(servers)
		d.Servers = servers
	}
	if users, err := a.st.ListUsers(ctx); err == nil {
		d.UserCount = len(users)
	}
	d.Sessions = a.activeSessions()
	a.renderPage(w, http.StatusOK, "overview.html", d)
}

func (a *adminApp) handleServersPage(w http.ResponseWriter, r *http.Request) {
	d := a.basePageData(r, "Jellyfin Servers", "servers")
	if servers, err := a.st.ListServers(r.Context()); err == nil {
		d.Servers = servers
	}
	a.renderPage(w, http.StatusOK, "servers.html", d)
}

func (a *adminApp) handleServerFormCreate(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	_, err := a.st.CreateServer(r.Context(), store.ServerInput{
		Name:      r.PostFormValue("name"),
		URL:       r.PostFormValue("url"),
		IsDefault: r.PostFormValue("is_default") == "on",
	})
	if err != nil {
		http.Redirect(w, r, "/servers?err=server_invalid", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/servers?msg=server_saved", http.StatusSeeOther)
}

func (a *adminApp) handleServerFormUpdate(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	id := r.PathValue("id")
	_, err := a.st.UpdateServer(r.Context(), id, store.ServerInput{
		Name:      r.PostFormValue("name"),
		URL:       r.PostFormValue("url"),
		IsDefault: r.PostFormValue("is_default") == "on",
	})
	if err != nil {
		http.Redirect(w, r, "/servers?err=server_invalid", http.StatusSeeOther)
		return
	}
	a.deliveryCache.InvalidateServer(id)
	http.Redirect(w, r, "/servers?msg=server_saved", http.StatusSeeOther)
}

func (a *adminApp) handleServerFormDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	err := a.st.DeleteServer(r.Context(), id)
	if isDuplicateOrConflict(err) {
		http.Redirect(w, r, "/servers?err=server_has_users", http.StatusSeeOther)
		return
	}
	if err != nil {
		http.Redirect(w, r, "/servers?err=server_invalid", http.StatusSeeOther)
		return
	}
	a.deliveryCache.InvalidateServer(id)
	http.Redirect(w, r, "/servers?msg=server_deleted", http.StatusSeeOther)
}

func (a *adminApp) handleUsersPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	d := a.basePageData(r, "Users & Manifests", "users")
	if servers, err := a.st.ListServers(ctx); err == nil {
		d.Servers = servers
	}
	settings, _ := a.st.GetAppSettings(ctx)
	d.DefaultMode = settings.DefaultDeliveryMode
	d.GlobalBaseURL = settings.DefaultDeliveryBaseURL

	srvNames := a.serverNameMap(ctx)
	if users, err := a.st.ListUsers(ctx); err == nil {
		d.Users = make([]adminUserDTO, 0, len(users))
		for _, u := range users {
			d.Users = append(d.Users, a.toUserDTO(u, srvNames[u.ServerID], d.GlobalBaseURL))
		}
	}
	a.renderPage(w, http.StatusOK, "users.html", d)
}

func (a *adminApp) handleUserFormCreate(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	ctx := r.Context()
	srv, err := a.st.GetServer(ctx, r.PostFormValue("server_id"))
	if err != nil {
		http.Redirect(w, r, "/users?err=user_jf_unreachable", http.StatusSeeOther)
		return
	}

	jfUser := strings.TrimSpace(r.PostFormValue("jellyfin_username"))
	jfPass := r.PostFormValue("jellyfin_password")
	displayName := strings.TrimSpace(r.PostFormValue("display_name"))
	if displayName == "" {
		displayName = jfUser
	}
	userID, err := crypto.NewUUID()
	if err != nil {
		http.Redirect(w, r, "/users?err=user_invalid", http.StatusSeeOther)
		return
	}

	auth, err := a.jf.AuthenticateByName(ctx, srv.URL, store.DeviceIDForUser(userID), "FinRelay", jfUser, jfPass)
	jfPass = ""
	if err != nil {
		if errors.Is(err, jellyfin.ErrUnauthorized) {
			http.Redirect(w, r, "/users?err=user_auth_failed", http.StatusSeeOther)
			return
		}
		http.Redirect(w, r, "/users?err=user_jf_unreachable", http.StatusSeeOther)
		return
	}

	_, err = a.st.CreateUser(ctx, store.CreateUserInput{
		ID:                  userID,
		ServerID:            srv.ID,
		DisplayName:         displayName,
		JellyfinUsername:    auth.Username,
		JellyfinUserID:      auth.UserID,
		JellyfinAccessToken: auth.AccessToken,
		DeliveryMode:        store.DeliveryModeProxied,
		ShowCatalog:         r.PostFormValue("show_catalog") == "on",
		EnableSearch:        r.PostFormValue("enable_search") == "on",
		EnableSubtitles:     r.PostFormValue("enable_subtitles") == "on",
		EnableImages:        r.PostFormValue("enable_images") == "on",
		StreamNamePrefix:    r.PostFormValue("stream_name_prefix"),
		Enabled:             true,
	})
	if err != nil {
		http.Redirect(w, r, "/users?err=user_invalid", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/users?msg=user_created", http.StatusSeeOther)
}

func (a *adminApp) handleUserEditPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	u, err := a.st.GetUser(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		a.renderError(w, r, http.StatusNotFound, "User Not Found", "That FinRelay user mapping does not exist.")
		return
	}
	if err != nil {
		a.renderError(w, r, http.StatusInternalServerError, "Error", "Failed to load user details.")
		return
	}

	srvNames := a.serverNameMap(ctx)
	globalBase, _ := a.st.GetSetting(ctx, store.SettingDefaultDeliveryBaseURL)
	dto := a.toUserDTO(*u, srvNames[u.ServerID], globalBase)

	d := a.basePageData(r, "Edit "+u.DisplayName, "users")
	d.EditUser = &dto

	a.renderPage(w, http.StatusOK, "user_edit.html", d)
}

func (a *adminApp) handleUserFormUpdate(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	id := r.PathValue("id")
	_, err := a.st.UpdateUser(r.Context(), id, store.UpdateUserInput{
		DisplayName:               r.PostFormValue("display_name"),
		DeliveryMode:              store.DeliveryModeProxied,
		DeliveryBaseURLOverride:   "",
		DirectJellyfinURLOverride: "",
		ShowCatalog:               r.PostFormValue("show_catalog") == "on",
		EnableSearch:              r.PostFormValue("enable_search") == "on",
		EnableSubtitles:           r.PostFormValue("enable_subtitles") == "on",
		EnableImages:              r.PostFormValue("enable_images") == "on",
		AllowedLibraryIDs:         []string{},
		StreamNamePrefix:          r.PostFormValue("stream_name_prefix"),
		Enabled:                   r.PostFormValue("enabled") == "on",
	})
	if err != nil {
		http.Redirect(w, r, "/users/"+id+"/edit?err=user_invalid", http.StatusSeeOther)
		return
	}
	a.deliveryCache.InvalidateUser(id)
	a.res.InvalidateUser(id)
	if r.PostFormValue("enabled") != "on" {
		a.stopUserPlayback(r.Context(), id)
	}
	http.Redirect(w, r, "/users/"+id+"/edit?msg=user_saved", http.StatusSeeOther)
}

func (a *adminApp) handleUserFormRotate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := a.st.RotateUserManifestToken(r.Context(), id); err != nil {
		http.Redirect(w, r, "/users?err=user_invalid", http.StatusSeeOther)
		return
	}
	a.deliveryCache.InvalidateUser(id)
	a.res.InvalidateUser(id)
	a.stopUserPlayback(r.Context(), id)
	http.Redirect(w, r, "/users/"+id+"/edit?msg=token_rotated", http.StatusSeeOther)
}

func (a *adminApp) handleUserFormDirectRotate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := a.st.RotateUserDirectManifestToken(r.Context(), id); err != nil {
		http.Redirect(w, r, "/users?err=user_invalid", http.StatusSeeOther)
		return
	}
	a.deliveryCache.InvalidateUser(id)
	a.res.InvalidateUser(id)
	http.Redirect(w, r, "/users/"+id+"/edit?msg=direct_token_rotated", http.StatusSeeOther)
}

func (a *adminApp) handleUserFormDirectDisable(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := a.st.DisableUserDirectManifestToken(r.Context(), id); err != nil {
		http.Redirect(w, r, "/users?err=user_invalid", http.StatusSeeOther)
		return
	}
	a.deliveryCache.InvalidateUser(id)
	a.res.InvalidateUser(id)
	http.Redirect(w, r, "/users/"+id+"/edit?msg=direct_token_disabled", http.StatusSeeOther)
}

func (a *adminApp) handleUserFormReauth(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	ctx := r.Context()
	id := r.PathValue("id")
	u, err := a.st.GetUser(ctx, id)
	if err != nil {
		http.Redirect(w, r, "/users?err=user_invalid", http.StatusSeeOther)
		return
	}
	srv, err := a.st.GetServer(ctx, u.ServerID)
	if err != nil {
		http.Redirect(w, r, "/users/"+id+"/edit?err=user_jf_unreachable", http.StatusSeeOther)
		return
	}
	username := strings.TrimSpace(r.PostFormValue("jellyfin_username"))
	if username == "" {
		username = u.JellyfinUsername
	}
	password := r.PostFormValue("jellyfin_password")
	auth, err := a.jf.AuthenticateByName(ctx, srv.URL, u.JellyfinDeviceID, "FinRelay", username, password)
	password = ""
	if err != nil {
		if errors.Is(err, jellyfin.ErrUnauthorized) {
			http.Redirect(w, r, "/users/"+id+"/edit?err=user_auth_failed", http.StatusSeeOther)
			return
		}
		http.Redirect(w, r, "/users/"+id+"/edit?err=user_jf_unreachable", http.StatusSeeOther)
		return
	}
	if err := a.st.UpdateUserAuth(ctx, id, auth.Username, auth.UserID, auth.AccessToken, store.AuthStatusActive); err != nil {
		http.Redirect(w, r, "/users/"+id+"/edit?err=user_invalid", http.StatusSeeOther)
		return
	}
	a.deliveryCache.InvalidateUser(id)
	a.res.InvalidateUser(id)
	http.Redirect(w, r, "/users/"+id+"/edit?msg=user_reauthed", http.StatusSeeOther)
}

func (a *adminApp) handleUserFormDelete(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	if err := a.st.DeleteUser(ctx, id); err != nil {
		http.Redirect(w, r, "/users?err=user_invalid", http.StatusSeeOther)
		return
	}
	a.deliveryCache.InvalidateUser(id)
	a.res.InvalidateUser(id)
	a.stopUserPlayback(ctx, id)
	http.Redirect(w, r, "/users?msg=user_deleted", http.StatusSeeOther)
}

func (a *adminApp) handleSettingsPage(w http.ResponseWriter, r *http.Request) {
	d := a.basePageData(r, "Global Settings", "settings")
	settings, err := a.st.GetAppSettings(r.Context())
	if err == nil {
		d.Settings = settings
	}
	a.renderPage(w, http.StatusOK, "settings.html", d)
}

func (a *adminApp) handleSettingsFormSubmit(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	hb, err1 := strconv.Atoi(r.PostFormValue("playback_heartbeat_seconds"))
	grace, err2 := strconv.Atoi(r.PostFormValue("playback_stop_grace_seconds"))
	if err1 != nil || err2 != nil {
		http.Redirect(w, r, "/settings?err=settings_invalid", http.StatusSeeOther)
		return
	}
	in := store.AppSettings{
		DefaultDeliveryMode:     store.DeliveryModeProxied,
		DefaultDeliveryBaseURL:  r.PostFormValue("default_delivery_base_url"),
		CatalogSort:             store.CatalogSort(strings.ToLower(strings.TrimSpace(r.PostFormValue("catalog_sort")))),
		PlaybackHeartbeatSecond: hb,
		PlaybackStopGraceSecond: grace,
		LogLevel:                r.PostFormValue("log_level"),
	}
	if err := a.st.UpdateAppSettings(r.Context(), in); err != nil {
		http.Redirect(w, r, "/settings?err=settings_invalid", http.StatusSeeOther)
		return
	}
	a.deliveryCache.InvalidateSettings()
	a.applyLogLevel(in.LogLevel)
	http.Redirect(w, r, "/settings?msg=settings_saved", http.StatusSeeOther)
}

func (a *adminApp) handleSettingsPasswordSubmit(w http.ResponseWriter, r *http.Request) {
	if !a.checkAuthRateLimit(w, r, false) {
		return
	}
	_ = r.ParseForm()
	current := r.PostFormValue("current_password")
	next := r.PostFormValue("new_password")
	confirm := r.PostFormValue("confirm_password")
	if len(next) < config.MinAdminPasswordLen {
		http.Redirect(w, r, "/settings?err=password_invalid", http.StatusSeeOther)
		return
	}
	if next != confirm {
		http.Redirect(w, r, "/settings?err=password_mismatch", http.StatusSeeOther)
		return
	}
	admin := currentAdminFromCtx(r.Context())
	if admin == nil {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	ok, err := crypto.VerifyPassword(current, admin.PasswordHash)
	if err != nil || !ok {
		http.Redirect(w, r, "/settings?err=password_wrong", http.StatusSeeOther)
		return
	}
	hash, err := crypto.HashPassword(next)
	if err != nil {
		a.renderError(w, r, http.StatusInternalServerError, "Error", "Failed to hash new password.")
		return
	}
	ctx := r.Context()
	if err := a.st.UpdateAdminPassword(ctx, admin.ID, hash); err != nil {
		a.renderError(w, r, http.StatusInternalServerError, "Error", "Failed to update admin password.")
		return
	}
	if err := a.st.DeleteAdminSessionsByAdminID(ctx, admin.ID); err != nil {
		a.renderError(w, r, http.StatusInternalServerError, "Error", "Failed to clear old sessions.")
		return
	}
	if _, err := a.issueSessionCookie(w, r, admin.ID); err != nil {
		a.renderError(w, r, http.StatusInternalServerError, "Session Error", "Failed to create new session.")
		return
	}
	a.logger.Info("changed admin password", "admin_id", admin.ID)
	http.Redirect(w, r, "/settings?msg=password_saved", http.StatusSeeOther)
}
