package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/pradumnk-mahanta/finrelay/src/config"
	"github.com/pradumnk-mahanta/finrelay/src/jellyfin"
	"github.com/pradumnk-mahanta/finrelay/src/resolver"
	"github.com/pradumnk-mahanta/finrelay/src/store"
)

func TestAdminDashboardAuthCSRFAndWorkflows(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	var logLevel slog.LevelVar
	logLevel.Set(slog.LevelInfo)

	var (
		authMu         sync.Mutex
		lastAuthHeader string
	)
	mockJF := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/System/Info/Public":
			_ = json.NewEncoder(w).Encode(jellyfin.PublicSystemInfo{ID: "srv-1", ServerName: "MockJF", Version: "10.10.3"})
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			authMu.Lock()
			lastAuthHeader = r.Header.Get("Authorization")
			authMu.Unlock()
			var body struct {
				Username string `json:"Username"`
				Pw       string `json:"Pw"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.Username != "alice" || body.Pw != "jf-secret-pw" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "jf-alice-secret-token",
				"ServerId":    "srv-1",
				"User":        map[string]any{"Id": "jf-u-alice", "Name": "alice"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/Users/jf-u-alice/Views":
			_ = json.NewEncoder(w).Encode(jellyfin.ItemsResponse{
				Items: []jellyfin.Item{{ID: "lib-movies", Name: "Movies", CollectionType: "movies"}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/Users/jf-u-alice/Items":
			_ = json.NewEncoder(w).Encode(jellyfin.ItemsResponse{
				Items: []jellyfin.Item{{ID: "m1", Name: "The Matrix", ProviderIDs: map[string]string{"Imdb": "tt0133093"}}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/Items/m1/PlaybackInfo":
			_ = json.NewEncoder(w).Encode(jellyfin.PlaybackInfo{
				PlaySessionID: "ps-1",
				MediaSources: []jellyfin.MediaSource{{
					ID: "ms1", Path: "/movies/The.Matrix.2160p.mkv", Container: "mkv", Size: 20_000_000_000,
					MediaStreams: []jellyfin.MediaStream{
						{Index: 0, Type: "Video", Codec: "hevc", Width: 3840, Height: 2160},
						{Index: 1, Type: "Subtitle", Codec: "srt", Language: "eng"},
					},
				}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockJF.Close()

	cfg := &config.Config{
		DeliveryPort:   7000,
		AdminPort:      7001,
		TrustedProxies: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")},
	}
	jfClient := jellyfin.NewClient("0.1.0-test", mockJF.Client())
	res := resolver.New(jfClient, resolver.DefaultCacheTTL)
	dCache := NewDeliveryCache(DefaultDeliveryCacheTTL, logger)
	t.Cleanup(dCache.Wait)

	deliveryMux := NewDeliveryMuxWithOptions(st, jfClient, res, nil, nil, dCache, cfg.IsTrustedProxy, logger, "0.1.0-test")
	adminMux, err := NewAdminMux(AdminDeps{
		Config:        cfg,
		Store:         st,
		Jellyfin:      jfClient,
		Resolver:      res,
		DeliveryCache: dCache,
		LogLevel:      &logLevel,
		Logger:        logger,
		Version:       "0.1.0-test",
	})
	if err != nil {
		t.Fatalf("NewAdminMux: %v", err)
	}

	// 1. Unauthenticated API calls fail closed with 401.
	rec := httptest.NewRecorder()
	adminMux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/users", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth GET /api/users = %d, want 401", rec.Code)
	}
	if rec.Header().Get("X-Frame-Options") != "DENY" || rec.Header().Get("Content-Security-Policy") == "" {
		t.Fatalf("expected security headers on admin responses")
	}

	// 2. First-run setup creates admin account and sets HttpOnly SameSite=Lax cookie.
	form := url.Values{
		"username":         {"admin"},
		"password":         {"strong-admin-pass"},
		"confirm_password": {"strong-admin-pass"},
	}
	setupReq := httptest.NewRequest(http.MethodPost, "/setup", strings.NewReader(form.Encode()))
	setupReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	setupRec := httptest.NewRecorder()
	adminMux.ServeHTTP(setupRec, setupReq)
	if setupRec.Code != http.StatusSeeOther || setupRec.Header().Get("Location") != "/" {
		t.Fatalf("POST /setup = (%d, %q)", setupRec.Code, setupRec.Header().Get("Location"))
	}
	cookies := setupRec.Result().Cookies()
	if len(cookies) == 0 || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteLaxMode {
		t.Fatalf("unexpected session cookie: %+v", cookies)
	}

	// Second /setup attempt must redirect to /login.
	rec = httptest.NewRecorder()
	adminMux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/setup", nil))
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
		t.Fatalf("GET /setup after init = (%d, %q)", rec.Code, rec.Header().Get("Location"))
	}

	// 3. Login via JSON API returns CSRF token; state-changing calls without CSRF fail with 403.
	loginReq := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"username":"admin","password":"strong-admin-pass"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginRec := httptest.NewRecorder()
	adminMux.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("POST /api/auth/login = %d body=%s", loginRec.Code, loginRec.Body.String())
	}
	var loginPayload struct {
		Username  string `json:"username"`
		CSRFToken string `json:"csrf_token"`
	}
	_ = json.Unmarshal(loginRec.Body.Bytes(), &loginPayload)
	sessionCookie := loginRec.Result().Cookies()[0]

	apiDo := func(method, path, body string, withCSRF bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
		req.Host = "localhost:7001"
		req.AddCookie(sessionCookie)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if withCSRF {
			req.Header.Set("X-CSRF-Token", loginPayload.CSRFToken)
		}
		rr := httptest.NewRecorder()
		adminMux.ServeHTTP(rr, req)
		return rr
	}

	if rr := apiDo(http.MethodPost, "/api/servers", `{"name":"x","url":"`+mockJF.URL+`"}`, false); rr.Code != http.StatusForbidden {
		t.Fatalf("missing CSRF = %d, want 403", rr.Code)
	}

	// Authenticated /api/status now exposes counts.
	statusRec := apiDo(http.MethodGet, "/api/status", "", false)
	if statusRec.Code != http.StatusOK || !strings.Contains(statusRec.Body.String(), `"servers":0`) {
		t.Fatalf("auth /api/status = (%d, %s)", statusRec.Code, statusRec.Body.String())
	}

	// 4. Server create + test connection.
	srvRec := apiDo(http.MethodPost, "/api/servers", `{"name":"Home","url":"`+mockJF.URL+`","is_default":true}`, true)
	if srvRec.Code != http.StatusCreated {
		t.Fatalf("create server = (%d, %s)", srvRec.Code, srvRec.Body.String())
	}
	var createdSrv store.JellyfinServer
	_ = json.Unmarshal(srvRec.Body.Bytes(), &createdSrv)

	testRec := apiDo(http.MethodPost, "/api/servers/"+createdSrv.ID+"/test", "", true)
	if testRec.Code != http.StatusOK || !strings.Contains(testRec.Body.String(), `"server_name":"MockJF"`) {
		t.Fatalf("test server = (%d, %s)", testRec.Code, testRec.Body.String())
	}
	badTestRec := apiDo(http.MethodPost, "/api/servers/test", `{"url":"http://user:pass@127.0.0.1:8096/?foo=bar"}`, true)
	if badTestRec.Code != http.StatusBadRequest {
		t.Fatalf("test server invalid URL = (%d, %s), want 400", badTestRec.Code, badTestRec.Body.String())
	}

	// 5. User creation authenticates against Jellyfin without leaking password/AccessToken
	//    and reuses the exact persisted DeviceId on both API and HTML form onboarding.
	userRec := apiDo(http.MethodPost, "/api/users",
		`{"server_id":"`+createdSrv.ID+`","display_name":"Alice","jellyfin_username":"alice","jellyfin_password":"jf-secret-pw"}`,
		true,
	)
	if userRec.Code != http.StatusCreated {
		t.Fatalf("create user = (%d, %s)", userRec.Code, userRec.Body.String())
	}
	if strings.Contains(userRec.Body.String(), "jf-secret-pw") || strings.Contains(userRec.Body.String(), "jf-alice-secret-token") {
		t.Fatalf("user creation response leaked secrets: %s", userRec.Body.String())
	}
	if strings.Contains(userRec.Body.String(), `"delivery_mode"`) {
		t.Fatalf("legacy delivery_mode should be omitted from user DTO: %s", userRec.Body.String())
	}
	var userDTO adminUserDTO
	_ = json.Unmarshal(userRec.Body.Bytes(), &userDTO)
	authMu.Lock()
	apiAuthHeader := lastAuthHeader
	authMu.Unlock()
	if want := `DeviceId="` + userDTO.JellyfinDeviceID + `"`; !strings.Contains(apiAuthHeader, want) || userDTO.JellyfinDeviceID != "finrelay-"+userDTO.ID {
		t.Fatalf("API onboarding DeviceId mismatch: header=%q persisted=%q id=%q", apiAuthHeader, userDTO.JellyfinDeviceID, userDTO.ID)
	}
	expectedDefaultBase := "http://" + net.JoinHostPort(defaultDeliveryHost(), strconv.Itoa(7000)) + "/"
	if !strings.HasPrefix(userDTO.ManifestURL, expectedDefaultBase) {
		t.Fatalf("unexpected default manifest URL: %s (want prefix %s)", userDTO.ManifestURL, expectedDefaultBase)
	}

	// Verify HTML form onboarding also sends the exact persisted DeviceId.
	userForm := url.Values{
		"csrf_token":        {loginPayload.CSRFToken},
		"server_id":         {createdSrv.ID},
		"display_name":      {"AliceForm"},
		"jellyfin_username": {"alice"},
		"jellyfin_password": {"jf-secret-pw"},
		"show_catalog":      {"on"},
		"enable_search":     {"on"},
		"enable_subtitles":  {"on"},
		"enable_meta":       {"on"},
	}
	formReq := httptest.NewRequest(http.MethodPost, "/users", strings.NewReader(userForm.Encode()))
	formReq.Host = "localhost:7001"
	formReq.AddCookie(sessionCookie)
	formReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	formRec := httptest.NewRecorder()
	adminMux.ServeHTTP(formRec, formReq)
	if formRec.Code != http.StatusSeeOther || formRec.Header().Get("Location") != "/users?msg=user_created" {
		t.Fatalf("POST /users = (%d, %q)", formRec.Code, formRec.Header().Get("Location"))
	}
	allUsers, _ := st.ListUsers(ctx)
	var formUser store.User
	for _, candidate := range allUsers {
		if candidate.DisplayName == "AliceForm" {
			formUser = candidate
		}
	}
	authMu.Lock()
	formAuthHeader := lastAuthHeader
	authMu.Unlock()
	if formUser.ID == "" || !strings.Contains(formAuthHeader, `DeviceId="`+formUser.JellyfinDeviceID+`"`) || formUser.JellyfinDeviceID != "finrelay-"+formUser.ID {
		t.Fatalf("form onboarding DeviceId mismatch: header=%q persisted=%q id=%q", formAuthHeader, formUser.JellyfinDeviceID, formUser.ID)
	}
	if !formUser.EnableMeta || !formUser.EnableImages {
		t.Fatalf("expected enable_meta form toggle to enable both EnableMeta and EnableImages: %+v", formUser)
	}
	_ = st.DeleteUser(ctx, formUser.ID)

	// 6. Library override route removed; built-in lookup tester rewrites host port to delivery :7000.
	libRec := apiDo(http.MethodGet, "/api/users/"+userDTO.ID+"/libraries", "", false)
	if libRec.Code != http.StatusNotFound {
		t.Fatalf("removed libraries endpoint = (%d, %s), want 404", libRec.Code, libRec.Body.String())
	}
	lookupRec := apiDo(http.MethodPost, "/api/users/"+userDTO.ID+"/lookup", `{"id":"tt0133093","type":"movie"}`, true)
	if lookupRec.Code != http.StatusOK ||
		!strings.Contains(lookupRec.Body.String(), "The.Matrix.2160p.mkv") ||
		!strings.Contains(lookupRec.Body.String(), "localhost:7000/") ||
		strings.Contains(lookupRec.Body.String(), "jf-alice-secret-token") {
		t.Fatalf("lookup = (%d, %s)", lookupRec.Code, lookupRec.Body.String())
	}

	// 7. Token rotation immediately invalidates old Delivery manifest URL even when cached.
	uBefore, _ := st.GetUser(ctx, userDTO.ID)
	oldToken := uBefore.ManifestToken
	dWarm := httptest.NewRecorder()
	deliveryMux.ServeHTTP(dWarm, httptest.NewRequest(http.MethodGet, "/"+oldToken+"/manifest.json", nil))
	if dWarm.Code != http.StatusOK {
		t.Fatalf("warm old token on delivery = %d, want 200", dWarm.Code)
	}
	rotRec := apiDo(http.MethodPost, "/api/users/"+userDTO.ID+"/rotate-token", "", true)
	if rotRec.Code != http.StatusOK {
		t.Fatalf("rotate token = (%d, %s)", rotRec.Code, rotRec.Body.String())
	}
	uAfter, _ := st.GetUser(ctx, userDTO.ID)
	dOld := httptest.NewRecorder()
	deliveryMux.ServeHTTP(dOld, httptest.NewRequest(http.MethodGet, "/"+oldToken+"/manifest.json", nil))
	if dOld.Code != http.StatusNotFound {
		t.Fatalf("old token on delivery = %d, want 404", dOld.Code)
	}
	dNew := httptest.NewRecorder()
	deliveryMux.ServeHTTP(dNew, httptest.NewRequest(http.MethodGet, "/"+uAfter.ManifestToken+"/manifest.json", nil))
	if dNew.Code != http.StatusOK {
		t.Fatalf("new token on delivery = %d, want 200", dNew.Code)
	}

	// 7b. Optional Direct manifest token enables, renders, and disables independently.
	dirRec := apiDo(http.MethodPost, "/api/users/"+userDTO.ID+"/direct-token", "", true)
	if dirRec.Code != http.StatusOK {
		t.Fatalf("enable direct token = (%d, %s)", dirRec.Code, dirRec.Body.String())
	}
	var dirDTO adminUserDTO
	_ = json.Unmarshal(dirRec.Body.Bytes(), &dirDTO)
	if dirDTO.DirectManifestURL == "" || dirDTO.DirectManifestURL == dirDTO.ManifestURL {
		t.Fatalf("expected distinct direct_manifest_url, got %+v", dirDTO)
	}
	uWithDir, _ := st.GetUser(ctx, userDTO.ID)
	dAlias := httptest.NewRecorder()
	deliveryMux.ServeHTTP(dAlias, httptest.NewRequest(http.MethodGet, "/"+uWithDir.DirectManifestToken+"/manifest.json", nil))
	if dAlias.Code != http.StatusOK {
		t.Fatalf("direct alias manifest = %d, want 200", dAlias.Code)
	}
	dirDel := apiDo(http.MethodDelete, "/api/users/"+userDTO.ID+"/direct-token", "", true)
	if dirDel.Code != http.StatusOK {
		t.Fatalf("disable direct token = (%d, %s)", dirDel.Code, dirDel.Body.String())
	}
	if userDTO.DirectManifestURL == "" || userDTO.DirectManifestURL == userDTO.ManifestURL {
		t.Fatalf("expected both distinct manifest_url and direct_manifest_url on create: %+v", userDTO)
	}
	dAliasGone := httptest.NewRecorder()
	deliveryMux.ServeHTTP(dAliasGone, httptest.NewRequest(http.MethodGet, "/"+uWithDir.DirectManifestToken+"/manifest.json", nil))
	if dAliasGone.Code != http.StatusNotFound {
		t.Fatalf("disabled direct alias manifest = %d, want 404", dAliasGone.Code)
	}

	// 8. Re-authenticate + Global settings update live log level.
	reauthRec := apiDo(http.MethodPost, "/api/users/"+userDTO.ID+"/reauth", `{"jellyfin_username":"alice","jellyfin_password":"jf-secret-pw"}`, true)
	if reauthRec.Code != http.StatusOK {
		t.Fatalf("reauth = (%d, %s)", reauthRec.Code, reauthRec.Body.String())
	}
	setRec := apiDo(http.MethodPut, "/api/settings",
		`{"default_delivery_base_url":"https://fr.example.com","catalog_sort":"title","playback_heartbeat_seconds":15,"playback_stop_grace_seconds":20,"log_level":"debug"}`,
		true,
	)
	if setRec.Code != http.StatusOK || logLevel.Level() != slog.LevelDebug || !strings.Contains(setRec.Body.String(), `"catalog_sort":"title"`) {
		t.Fatalf("settings = (%d, %s), logLevel=%v", setRec.Code, setRec.Body.String(), logLevel.Level())
	}

	// 9. Authenticated HTML pages render cleanly without removed fields.
	for _, page := range []string{"/", "/servers", "/users", "/users/" + userDTO.ID + "/edit", "/settings"} {
		req := httptest.NewRequest(http.MethodGet, page, nil)
		req.AddCookie(sessionCookie)
		rr := httptest.NewRecorder()
		adminMux.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Errorf("GET %s = %d, want 200", page, rr.Code)
		}
		body := rr.Body.String()
		for _, forbidden := range []string{"allowed_library_ids", "delivery_base_url_override", "direct_jellyfin_url_override", "Use FINRELAY_LOG_LEVEL env", "internal_url", "public_url", "default_delivery_mode", `name="delivery_mode"`} {
			if strings.Contains(body, forbidden) {
				t.Errorf("GET %s should not contain %q", page, forbidden)
			}
		}
		if page == "/servers" && (!strings.Contains(body, "Server Name") || !strings.Contains(body, "Server URL")) {
			t.Errorf("GET /servers missing Server Name / Server URL labels")
		}
		if page == "/users" && !strings.Contains(body, "Manifest Proxied") {
			t.Errorf("GET /users missing Manifest Proxied label")
		}
		if strings.HasSuffix(page, "/edit") && (!strings.Contains(body, "Manifest Proxied") || !strings.Contains(body, "Manifest Direct")) {
			t.Errorf("GET %s missing Manifest Proxied / Manifest Direct labels", page)
		}
		if page == "/users" && strings.Contains(body, `id="direct-manifest-`+userDTO.ID+`"`) {
			t.Errorf("GET /users should hide empty Manifest Direct input box when disabled")
		}
		if strings.HasSuffix(page, "/edit") && !strings.Contains(body, "Generate Direct Token") {
			t.Errorf("GET %s missing Generate Direct Token button when disabled", page)
		}
		if (page == "/users" || strings.HasSuffix(page, "/edit")) && !strings.Contains(body, "SSL certificate") {
			t.Errorf("GET %s missing SSL certificate info for images", page)
		}
		if page == "/settings" && (strings.Contains(body, "Public Delivery URL") || !strings.Contains(body, "Delivery URL") || !strings.Contains(body, "Log Level") || !strings.Contains(body, "Catalog Sort") || !strings.Contains(body, "Change Admin Password")) {
			t.Errorf("GET /settings missing expected labels")
		}
	}

	// Verify users.html shows Manifest Direct and user_edit.html shows Disable Direct Token when active.
	_ = apiDo(http.MethodPost, "/api/users/"+userDTO.ID+"/direct-token", "", true)
	usersEnabledReq := httptest.NewRequest(http.MethodGet, "/users", nil)
	usersEnabledReq.AddCookie(sessionCookie)
	usersEnabledRec := httptest.NewRecorder()
	adminMux.ServeHTTP(usersEnabledRec, usersEnabledReq)
	if !strings.Contains(usersEnabledRec.Body.String(), "Manifest Direct") || !strings.Contains(usersEnabledRec.Body.String(), `id="direct-manifest-`+userDTO.ID+`"`) {
		t.Errorf("GET /users missing Manifest Direct box when enabled")
	}
	editReq := httptest.NewRequest(http.MethodGet, "/users/"+userDTO.ID+"/edit", nil)
	editReq.AddCookie(sessionCookie)
	editRec := httptest.NewRecorder()
	adminMux.ServeHTTP(editRec, editReq)
	if !strings.Contains(editRec.Body.String(), "Disable Direct Token") {
		t.Errorf("GET user edit page missing Disable Direct Token button when enabled")
	}

	// Verify Manifest URL reflects Delivery URL once configured in settings.
	updatedUserRec := apiDo(http.MethodGet, "/api/users/"+userDTO.ID, "", false)
	var updatedDTO adminUserDTO
	_ = json.Unmarshal(updatedUserRec.Body.Bytes(), &updatedDTO)
	if !strings.HasPrefix(updatedDTO.ManifestURL, "https://fr.example.com/") {
		t.Fatalf("expected ManifestURL using Delivery URL, got %q", updatedDTO.ManifestURL)
	}

	// 10. Change Admin Password validates current password, revokes prior session, and issues a fresh one.
	wrongPW := apiDo(http.MethodPost, "/api/auth/password", `{"current_password":"wrong","new_password":"brand-new-password","confirm_password":"brand-new-password"}`, true)
	if wrongPW.Code != http.StatusUnauthorized {
		t.Fatalf("wrong current password = %d, want 401", wrongPW.Code)
	}
	okPW := apiDo(http.MethodPost, "/api/auth/password", `{"current_password":"strong-admin-pass","new_password":"brand-new-password","confirm_password":"brand-new-password"}`, true)
	if okPW.Code != http.StatusOK {
		t.Fatalf("change password = (%d, %s)", okPW.Code, okPW.Body.String())
	}
	if oldSessRec := apiDo(http.MethodGet, "/api/users", "", false); oldSessRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected old session revoked after password change, got %d", oldSessRec.Code)
	}
	newSessCookies := okPW.Result().Cookies()
	if len(newSessCookies) == 0 {
		t.Fatalf("expected fresh session cookie after password change")
	}
	newSessReq := httptest.NewRequest(http.MethodGet, "/api/users", nil)
	newSessReq.AddCookie(newSessCookies[0])
	newSessRec := httptest.NewRecorder()
	adminMux.ServeHTTP(newSessRec, newSessReq)
	if newSessRec.Code != http.StatusOK {
		t.Fatalf("expected new session valid after password change, got %d", newSessRec.Code)
	}

	// 11. Trusted proxy clientIP walks X-Forwarded-For right-to-left (prevents leftmost spoofing).
	xffReq := httptest.NewRequest(http.MethodPost, "/api/auth/login", nil)
	xffReq.RemoteAddr = "10.0.0.5:4321"
	xffReq.Header.Set("X-Forwarded-For", "1.2.3.4, 203.0.113.9, 10.0.0.2")
	if got := clientIP(xffReq, cfg.IsTrustedProxy); got != "203.0.113.9" {
		t.Fatalf("clientIP right-to-left = %q, want 203.0.113.9", got)
	}
	untrustedReq := httptest.NewRequest(http.MethodPost, "/api/auth/login", nil)
	untrustedReq.RemoteAddr = "198.51.100.7:4321"
	untrustedReq.Header.Set("X-Forwarded-For", "203.0.113.9")
	if got := clientIP(untrustedReq, cfg.IsTrustedProxy); got != "198.51.100.7" {
		t.Fatalf("clientIP untrusted remote = %q, want 198.51.100.7", got)
	}

	// 12. Rate limiter returns 429 after repeated failed login attempts.
	var lastCode int
	for i := 0; i < adminAuthRateLimit+2; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"username":"admin","password":"wrong"}`))
		req.RemoteAddr = "192.0.2.55:12345"
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		adminMux.ServeHTTP(rr, req)
		lastCode = rr.Code
	}
	if lastCode != http.StatusTooManyRequests {
		t.Fatalf("expected 429 after rate limit exceeded, got %d", lastCode)
	}
}
