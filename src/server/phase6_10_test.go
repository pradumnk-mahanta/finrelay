package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/pradumnk-mahanta/finrelay/src/config"
	"github.com/pradumnk-mahanta/finrelay/src/crypto"
	"github.com/pradumnk-mahanta/finrelay/src/jellyfin"
	"github.com/pradumnk-mahanta/finrelay/src/nuvio"
	"github.com/pradumnk-mahanta/finrelay/src/resolver"
	"github.com/pradumnk-mahanta/finrelay/src/seerr"
	"github.com/pradumnk-mahanta/finrelay/src/store"
	"github.com/pradumnk-mahanta/finrelay/src/stremio"
)

func TestDeliveryWatchStatePullAndSeerrActions(t *testing.T) {
	var (
		jfPlayingCalled atomic.Bool
		seerrReqCount   atomic.Int32
		lastSeerrUser   string
		seerrMu         sync.Mutex
	)

	jfMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/Sessions/Playing" {
			jfPlayingCalled.Store(true)
			t.Fatal("must never call /Sessions/Playing")
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/Users/jf-a/Items" && r.URL.Query().Get("IncludeItemTypes") == "Series":
			_ = json.NewEncoder(w).Encode(jellyfin.ItemsResponse{Items: []jellyfin.Item{}, TotalRecordCount: 0})
		case r.URL.Path == "/Users/jf-a/Items" && r.URL.Query().Get("IncludeItemTypes") == "Movie,Episode":
			_ = json.NewEncoder(w).Encode(jellyfin.ItemsResponse{
				Items: []jellyfin.Item{
					{
						ID:           "m1",
						Type:         "Movie",
						ProviderIDs:  map[string]string{"Imdb": "tt0133093"},
						RunTimeTicks: 6000 * 10_000_000,
						UserData:     &jellyfin.UserData{Played: true, LastPlayedDate: "2026-06-01T12:00:00Z"},
					},
					{
						ID:           "m2",
						Type:         "Movie",
						ProviderIDs:  map[string]string{"Imdb": "tt0111161"},
						RunTimeTicks: 6000 * 10_000_000,
						UserData:     &jellyfin.UserData{Played: false, PlaybackPositionTicks: 600 * 10_000_000, LastPlayedDate: "2026-05-01T12:00:00Z"},
					},
				},
				TotalRecordCount: 2,
			})
		default:
			// Empty provider index -> missing movie triggers Seerr entry.
			_ = json.NewEncoder(w).Encode(jellyfin.ItemsResponse{Items: []jellyfin.Item{}, TotalRecordCount: 0})
		}
	}))
	defer jfMock.Close()

	seerrMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/movie/999":
			_ = json.NewEncoder(w).Encode(seerr.MediaDetail{ID: 999, Title: "Missing Movie", MediaInfo: &seerr.MediaInfo{Status: seerr.MediaStatusUnknown}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/request":
			seerrMu.Lock()
			lastSeerrUser = r.Header.Get("X-Api-User")
			seerrMu.Unlock()
			seerrReqCount.Add(1)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(seerr.RequestResponse{ID: 1, Status: seerr.MediaStatusPending})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer seerrMock.Close()

	cipher, _ := crypto.LoadOrCreateMasterKey("", filepath.Join(t.TempDir(), "master.key"))
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "finrelay.db"), cipher)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	srv, _ := st.CreateServer(context.Background(), store.ServerInput{Name: "Home", URL: jfMock.URL, IsDefault: true})
	userA, _ := st.CreateUser(context.Background(), store.CreateUserInput{
		ServerID: srv.ID, DisplayName: "Alice", JellyfinUsername: "alice",
		JellyfinUserID: "jf-a", JellyfinAccessToken: "tok-a", Enabled: true,
	})
	userB, _ := st.CreateUser(context.Background(), store.CreateUserInput{
		ServerID: srv.ID, DisplayName: "Bob", JellyfinUsername: "bob",
		JellyfinUserID: "jf-b", JellyfinAccessToken: "tok-b", Enabled: true,
	})
	uidA := 11
	_ = st.UpdateUserSeerrSettings(context.Background(), userA.ID, true, &uidA)
	_, err = st.UpsertSeerrServer(context.Background(), store.SeerrServerInput{
		JellyfinServerID: srv.ID, Name: "Seerr", URL: seerrMock.URL, APIKey: "sk",
		Enabled: true, ActionMode: store.SeerrActionModeMP4, TVRequestScope: store.SeerrTVScopeSeason,
		ShowExistingStatus: true, RateLimitPerHour: 10,
	})
	if err != nil {
		t.Fatalf("UpsertSeerrServer: %v", err)
	}

	jfClient := jellyfin.NewClient("0.1.0", jfMock.Client())
	res := resolver.New(jfClient, resolver.DefaultCacheTTL)
	seerrClient := seerr.NewClient(seerrMock.Client())
	seerrSvc := seerr.NewService(st, seerrClient, seerr.NewTMDBResolver(seerrClient, nil, "", ""), nil)

	mux := NewDeliveryMuxWithDeps(DeliveryDeps{
		Store:    st,
		Jellyfin: jfClient,
		Resolver: res,
		Seerr:    seerrSvc,
		Version:  "0.1.0",
	})

	// 1. watch_state/pull.json returns both items initially, and only m1 with ?since=.
	req := httptest.NewRequest(http.MethodGet, "/"+userA.ManifestToken+"/watch_state/pull.json", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("watch_state/pull status=%d body=%s", rec.Code, rec.Body.String())
	}
	var pullResp stremio.WatchStatePullResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &pullResp); err != nil {
		t.Fatalf("decode pull response: %v", err)
	}
	if len(pullResp.Entries) != 2 {
		t.Fatalf("expected 2 entries, got %+v", pullResp)
	}

	reqSince := httptest.NewRequest(http.MethodGet, "/"+userA.ManifestToken+"/watch_state/pull.json?since=2026-05-15T00:00:00Z", nil)
	recSince := httptest.NewRecorder()
	mux.ServeHTTP(recSince, reqSince)
	var pullSince stremio.WatchStatePullResponse
	_ = json.Unmarshal(recSince.Body.Bytes(), &pullSince)
	if len(pullSince.Entries) != 1 || pullSince.Entries[0].ID != "tt0133093" {
		t.Fatalf("expected only tt0133093 after since, got %+v", pullSince.Entries)
	}

	// 2. ServeStream emits Seerr action entry on ErrNotFound without calling POST /api/v1/request.
	sReq := httptest.NewRequest(http.MethodGet, "/"+userA.ManifestToken+"/stream/movie/tmdb:999.json", nil)
	sReq.Host = "finrelay:7000"
	sRec := httptest.NewRecorder()
	mux.ServeHTTP(sRec, sReq)
	if sRec.Code != http.StatusOK || seerrReqCount.Load() != 0 {
		t.Fatalf("ServeStream must not trigger request: code=%d reqs=%d", sRec.Code, seerrReqCount.Load())
	}
	if !strings.Contains(sRec.Body.String(), "/seerr/request/movie/999.mp4") || strings.Contains(sRec.Body.String(), "sk") {
		t.Fatalf("unexpected stream body: %s", sRec.Body.String())
	}

	// Disabled userB gets empty streams and 404 on action route.
	bReq := httptest.NewRequest(http.MethodGet, "/"+userB.ManifestToken+"/seerr/request/movie/999.mp4", nil)
	bRec := httptest.NewRecorder()
	mux.ServeHTTP(bRec, bReq)
	if bRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for disabled user B, got %d", bRec.Code)
	}

	// Invalid ID returns 400.
	badReq := httptest.NewRequest(http.MethodGet, "/"+userA.ManifestToken+"/seerr/request/movie/notanumber.mp4", nil)
	badRec := httptest.NewRecorder()
	mux.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid tmdbId, got %d", badRec.Code)
	}

	// 3. HEAD never submits a Seerr request.
	hReq := httptest.NewRequest(http.MethodHead, "/"+userA.ManifestToken+"/seerr/request/movie/999.mp4", nil)
	hRec := httptest.NewRecorder()
	mux.ServeHTTP(hRec, hReq)
	if hRec.Code != http.StatusOK || seerrReqCount.Load() != 0 || hRec.Header().Get("Content-Type") != "video/mp4" {
		t.Fatalf("HEAD must not submit request: code=%d ct=%q reqs=%d", hRec.Code, hRec.Header().Get("Content-Type"), seerrReqCount.Load())
	}

	// 4. Range GETs submit exactly ONE Seerr request attributed to userA (X-Api-User: 11).
	r1 := httptest.NewRequest(http.MethodGet, "/"+userA.ManifestToken+"/seerr/request/movie/999.mp4", nil)
	r1.Header.Set("Range", "bytes=0-1023")
	rec1 := httptest.NewRecorder()
	mux.ServeHTTP(rec1, r1)
	r2 := httptest.NewRequest(http.MethodGet, "/"+userA.ManifestToken+"/seerr/request/movie/999.mp4", nil)
	r2.Header.Set("Range", "bytes=1024-2047")
	rec2 := httptest.NewRecorder()
	mux.ServeHTTP(rec2, r2)
	if rec1.Code != http.StatusPartialContent || rec2.Code != http.StatusPartialContent {
		t.Fatalf("expected 206 partial content on Range requests, got %d and %d", rec1.Code, rec2.Code)
	}
	if seerrReqCount.Load() != 1 || lastSeerrUser != "11" {
		t.Fatalf("expected exactly 1 request attributed to user 11, got count=%d user=%q", seerrReqCount.Load(), lastSeerrUser)
	}
	if jfPlayingCalled.Load() {
		t.Fatal("Jellyfin /Sessions/Playing was unexpectedly called")
	}

	// 5. External confirm page enforces CSRF on POST.
	cGet := httptest.NewRequest(http.MethodGet, "/"+userA.ManifestToken+"/seerr/confirm/movie/999", nil)
	cGetRec := httptest.NewRecorder()
	mux.ServeHTTP(cGetRec, cGet)
	if cGetRec.Code != http.StatusOK || !strings.Contains(cGetRec.Body.String(), "Missing Movie") {
		t.Fatalf("confirm GET failed: code=%d body=%s", cGetRec.Code, cGetRec.Body.String())
	}
	cBad := httptest.NewRequest(http.MethodPost, "/"+userA.ManifestToken+"/seerr/confirm/movie/999", strings.NewReader("csrf_token=wrong"))
	cBad.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	cBadRec := httptest.NewRecorder()
	mux.ServeHTTP(cBadRec, cBad)
	if cBadRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on bad confirm CSRF, got %d", cBadRec.Code)
	}

	// 6. Delivery server must reject Admin Seerr/Nuvio routes.
	for _, p := range []string{"/api/servers/" + srv.ID + "/seerr", "/api/users/" + userA.ID + "/sync"} {
		admReq := httptest.NewRequest(http.MethodGet, p, nil)
		admRec := httptest.NewRecorder()
		mux.ServeHTTP(admRec, admReq)
		if admRec.Code != http.StatusNotFound {
			t.Fatalf("delivery server exposed admin path %s (code %d)", p, admRec.Code)
		}
	}
}

func TestAdminSeerrAndNuvioAPIsProtectSecretsAndCSRF(t *testing.T) {
	nvMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/auth/v1/token":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "nv-acc-secret",
				"refresh_token": "nv-ref-secret",
				"expires_in":    3600,
			})
		case "/rest/v1/rpc/sync_pull_profiles":
			_ = json.NewEncoder(w).Encode([]nuvio.Profile{{ID: "p1", ProfileIndex: 1, Name: "Main"}})
		}
	}))
	defer nvMock.Close()

	seerrMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/status":
			_ = json.NewEncoder(w).Encode(seerr.StatusInfo{Version: "2.5.0"})
		case "/api/v1/user/jellyfin/jf-a":
			_ = json.NewEncoder(w).Encode(seerr.SeerrUser{ID: 7, DisplayName: "Alice"})
		}
	}))
	defer seerrMock.Close()

	cipher, _ := crypto.LoadOrCreateMasterKey("", filepath.Join(t.TempDir(), "master.key"))
	st, _ := store.Open(context.Background(), filepath.Join(t.TempDir(), "finrelay.db"), cipher)
	defer st.Close()

	hash, _ := crypto.HashPassword("adminpass123")
	_, _ = st.CreateFirstAdminAccount(context.Background(), "admin", hash)
	srv, _ := st.CreateServer(context.Background(), store.ServerInput{Name: "Home", URL: "http://jf:8096", IsDefault: true})
	user, _ := st.CreateUser(context.Background(), store.CreateUserInput{
		ServerID: srv.ID, DisplayName: "Alice", JellyfinUsername: "alice",
		JellyfinUserID: "jf-a", JellyfinAccessToken: "jf-tok", Enabled: true,
	})

	cfg := &config.Config{DeliveryPort: 7000, AdminPort: 7001}
	mux, err := NewAdminMux(AdminDeps{
		Config:      cfg,
		Store:       st,
		Nuvio:       nuvio.NewClient(nvMock.Client()),
		SeerrClient: seerr.NewClient(seerrMock.Client()),
		Version:     "0.1.0",
	})
	if err != nil {
		t.Fatalf("NewAdminMux: %v", err)
	}

	// Sign in to obtain session cookie + CSRF token.
	loginReq := httptest.NewRequest(http.MethodPost, "/api/auth/login", bytes.NewReader([]byte(`{"username":"admin","password":"adminpass123"}`)))
	loginReq.Header.Set("Content-Type", "application/json")
	loginRec := httptest.NewRecorder()
	mux.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("login failed: %d %s", loginRec.Code, loginRec.Body.String())
	}
	var loginBody struct {
		CSRFToken string `json:"csrf_token"`
	}
	_ = json.Unmarshal(loginRec.Body.Bytes(), &loginBody)
	cookies := loginRec.Result().Cookies()

	doAuth := func(method, path, body, csrf string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if csrf != "" {
			req.Header.Set("X-CSRF-Token", csrf)
		}
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// Missing CSRF rejected.
	if rec := doAuth(http.MethodPut, "/api/servers/"+srv.ID+"/seerr", `{"url":"`+seerrMock.URL+`","api_key":"seerr-secret"}`, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 without CSRF, got %d", rec.Code)
	}

	// Save Seerr config & assert zero secret leakage.
	rec := doAuth(http.MethodPut, "/api/servers/"+srv.ID+"/seerr", `{"name":"Seerr","url":"`+seerrMock.URL+`","api_key":"seerr-secret","tmdb_api_key":"tmdb-secret","enabled":true,"action_mode":"mp4_action","tv_request_scope":"season","rate_limit_per_hour":10}`, loginBody.CSRFToken)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "seerr-secret") || strings.Contains(rec.Body.String(), "tmdb-secret") {
		t.Fatalf("unexpected seerr save response: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// Auto-detect Seerr user.
	rec = doAuth(http.MethodPost, "/api/users/"+user.ID+"/seerr/detect-user", "", loginBody.CSRFToken)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"seerr_user_id":7`) {
		t.Fatalf("unexpected detect response: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// Connect Nuvio sync & assert zero token/password leakage.
	rec = doAuth(http.MethodPut, "/api/users/"+user.ID+"/sync", `{"enabled":true,"direction":"nuvio_to_jellyfin","api_base_url":"`+nvMock.URL+`","anon_key":"anon-secret","email":"a@b.com","password":"nv-password","profile_index":1,"poll_interval_seconds":60}`, loginBody.CSRFToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected sync save response: code=%d body=%s", rec.Code, rec.Body.String())
	}
	for _, secret := range []string{"nv-acc-secret", "nv-ref-secret", "anon-secret", "nv-password"} {
		if strings.Contains(rec.Body.String(), secret) {
			t.Fatalf("nuvio secret %q leaked in API response", secret)
		}
	}

	// Ensure user_edit.html and servers.html render cleanly without errors or secret leakage.
	for _, p := range []string{"/servers", "/users/" + user.ID + "/edit"} {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		for _, c := range cookies {
			req.AddCookie(c)
		}
		pageRec := httptest.NewRecorder()
		mux.ServeHTTP(pageRec, req)
		if pageRec.Code != http.StatusOK {
			t.Fatalf("render %s failed: %d", p, pageRec.Code)
		}
		for _, secret := range []string{"seerr-secret", "tmdb-secret", "nv-acc-secret", "nv-ref-secret", "anon-secret"} {
			if strings.Contains(pageRec.Body.String(), secret) {
				t.Fatalf("secret %q leaked in HTML page %s", secret, p)
			}
		}
	}

	// Test Seerr connection works even with chunked body (ContentLength == -1).
	chunkedReq := httptest.NewRequest(http.MethodPost, "/api/servers/"+srv.ID+"/seerr/test", strings.NewReader(`{"url":"`+seerrMock.URL+`","api_key":"seerr-secret"}`))
	chunkedReq.ContentLength = -1
	chunkedReq.Header.Set("Content-Type", "application/json")
	chunkedReq.Header.Set("X-CSRF-Token", loginBody.CSRFToken)
	for _, c := range cookies {
		chunkedReq.AddCookie(c)
	}
	chunkedRec := httptest.NewRecorder()
	mux.ServeHTTP(chunkedRec, chunkedReq)
	if chunkedRec.Code != http.StatusOK || !strings.Contains(chunkedRec.Body.String(), `"version":"2.5.0"`) {
		t.Fatalf("chunked seerr test failed: code=%d body=%s", chunkedRec.Code, chunkedRec.Body.String())
	}
	_ = url.Values{}
}

func TestWatchStatePullSubsecondSinceAndMultiUserSeerrConfirm(t *testing.T) {
	var mu sync.Mutex
	var reqUsers []string

	jfMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("IncludeItemTypes") == "Movie,Episode" {
			_ = json.NewEncoder(w).Encode(jellyfin.ItemsResponse{
				Items: []jellyfin.Item{{
					ID:           "m1",
					Type:         "Movie",
					ProviderIDs:  map[string]string{"Imdb": "tt0133093"},
					RunTimeTicks: 6000 * 10_000_000,
					UserData:     &jellyfin.UserData{Played: true, LastPlayedDate: "2026-06-01T12:00:00.5000000Z"},
				}},
				TotalRecordCount: 1,
			})
			return
		}
		_ = json.NewEncoder(w).Encode(jellyfin.ItemsResponse{})
	}))
	defer jfMock.Close()

	seerrMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/movie/888":
			_ = json.NewEncoder(w).Encode(seerr.MediaDetail{ID: 888, Title: "Dune", MediaInfo: &seerr.MediaInfo{Status: seerr.MediaStatusUnknown}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/request":
			mu.Lock()
			reqUsers = append(reqUsers, r.Header.Get("X-Api-User"))
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(seerr.RequestResponse{ID: 1, Status: seerr.MediaStatusPending})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer seerrMock.Close()

	cipher, _ := crypto.LoadOrCreateMasterKey("", filepath.Join(t.TempDir(), "master.key"))
	st, _ := store.Open(context.Background(), filepath.Join(t.TempDir(), "finrelay.db"), cipher)
	defer st.Close()

	srv, _ := st.CreateServer(context.Background(), store.ServerInput{Name: "Home", URL: jfMock.URL, IsDefault: true})
	userA, _ := st.CreateUser(context.Background(), store.CreateUserInput{
		ServerID: srv.ID, DisplayName: "Alice", JellyfinUsername: "alice",
		JellyfinUserID: "jf-a", JellyfinAccessToken: "tok-a", Enabled: true,
	})
	userB, _ := st.CreateUser(context.Background(), store.CreateUserInput{
		ServerID: srv.ID, DisplayName: "Bob", JellyfinUsername: "bob",
		JellyfinUserID: "jf-b", JellyfinAccessToken: "tok-b", Enabled: true,
	})
	uidA, uidB := 11, 22
	_ = st.UpdateUserSeerrSettings(context.Background(), userA.ID, true, &uidA)
	_ = st.UpdateUserSeerrSettings(context.Background(), userB.ID, true, &uidB)
	_, _ = st.UpsertSeerrServer(context.Background(), store.SeerrServerInput{
		JellyfinServerID: srv.ID, Name: "Seerr", URL: seerrMock.URL, APIKey: "sk",
		Enabled: true, ActionMode: store.SeerrActionModeExternal, TVRequestScope: store.SeerrTVScopeSeason,
		ShowExistingStatus: true, RateLimitPerHour: 10,
	})

	jfClient := jellyfin.NewClient("0.1.0", jfMock.Client())
	seerrClient := seerr.NewClient(seerrMock.Client())
	seerrSvc := seerr.NewService(st, seerrClient, seerr.NewTMDBResolver(seerrClient, nil, "", ""), nil)
	mux := NewDeliveryMuxWithDeps(DeliveryDeps{
		Store: st, Jellyfin: jfClient, Resolver: resolver.New(jfClient, resolver.DefaultCacheTTL),
		Seerr: seerrSvc, Version: "0.1.0",
	})

	// 1. Sub-second LastPlayedDate must NOT re-emit on the next ?since=nextSince poll.
	rec1 := httptest.NewRecorder()
	mux.ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, "/"+userA.ManifestToken+"/watch_state/pull.json", nil))
	var pull1 stremio.WatchStatePullResponse
	_ = json.Unmarshal(rec1.Body.Bytes(), &pull1)
	if len(pull1.Entries) != 1 || pull1.NextSince == "" {
		t.Fatalf("initial pull failed: %+v", pull1)
	}
	rec2 := httptest.NewRecorder()
	mux.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/"+userA.ManifestToken+"/watch_state/pull.json?since="+url.QueryEscape(pull1.NextSince), nil))
	var pull2 stremio.WatchStatePullResponse
	_ = json.Unmarshal(rec2.Body.Bytes(), &pull2)
	if len(pull2.Entries) != 0 {
		t.Fatalf("expected 0 entries on incremental poll with sub-second nextSince=%q, got %+v", pull1.NextSince, pull2.Entries)
	}

	// 2. Multi-user Seerr confirm POST attributes strictly to each user's seerr_user_id.
	for _, tc := range []struct {
		token string
		want  string
	}{
		{userA.ManifestToken, "11"},
		{userB.ManifestToken, "22"},
	} {
		getRec := httptest.NewRecorder()
		mux.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/"+tc.token+"/seerr/confirm/movie/888", nil))
		body := getRec.Body.String()
		marker := `name="csrf_token" value="`
		idx := strings.Index(body, marker)
		if idx < 0 {
			t.Fatalf("missing csrf_token in confirm page: %s", body)
		}
		rest := body[idx+len(marker):]
		csrf := rest[:strings.Index(rest, `"`)]

		form := url.Values{"csrf_token": {csrf}}.Encode()
		postReq := httptest.NewRequest(http.MethodPost, "/"+tc.token+"/seerr/confirm/movie/888", strings.NewReader(form))
		postReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		postRec := httptest.NewRecorder()
		mux.ServeHTTP(postRec, postReq)
		if postRec.Code != http.StatusOK || !strings.Contains(postRec.Body.String(), "Requested on Seerr") {
			t.Fatalf("confirm POST failed for user %s: code=%d body=%s", tc.want, postRec.Code, postRec.Body.String())
		}
	}

	mu.Lock()
	gotUsers := strings.Join(reqUsers, ",")
	mu.Unlock()
	if gotUsers != "11,22" {
		t.Fatalf("expected per-user Seerr attribution 11,22, got %q", gotUsers)
	}
}

func TestAdminNuvioInvalidAPIKeySurfacesSpecificError(t *testing.T) {
	nvMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", "Key")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": "No API key found in request"})
	}))
	defer nvMock.Close()

	cipher, _ := crypto.LoadOrCreateMasterKey("", filepath.Join(t.TempDir(), "master.key"))
	st, _ := store.Open(context.Background(), filepath.Join(t.TempDir(), "finrelay.db"), cipher)
	defer st.Close()

	hash, _ := crypto.HashPassword("adminpass123")
	_, _ = st.CreateFirstAdminAccount(context.Background(), "admin", hash)
	srv, _ := st.CreateServer(context.Background(), store.ServerInput{Name: "Home", URL: "http://jf:8096", IsDefault: true})
	user, _ := st.CreateUser(context.Background(), store.CreateUserInput{
		ServerID: srv.ID, DisplayName: "Alice", JellyfinUsername: "alice",
		JellyfinUserID: "jf-a", JellyfinAccessToken: "jf-tok", Enabled: true,
	})

	cfg := &config.Config{DeliveryPort: 7000, AdminPort: 7001}
	mux, err := NewAdminMux(AdminDeps{
		Config:  cfg,
		Store:   st,
		Nuvio:   nuvio.NewClient(nvMock.Client()),
		Version: "0.1.0",
	})
	if err != nil {
		t.Fatalf("NewAdminMux: %v", err)
	}

	loginReq := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"username":"admin","password":"adminpass123"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginRec := httptest.NewRecorder()
	mux.ServeHTTP(loginRec, loginReq)
	var loginBody struct {
		CSRFToken string `json:"csrf_token"`
	}
	_ = json.Unmarshal(loginRec.Body.Bytes(), &loginBody)
	cookies := loginRec.Result().Cookies()

	doJSON := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", loginBody.CSRFToken)
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	profilesPayload := `{"email":"a@b.com","password":"pw","api_base_url":"` + nvMock.URL + `"}`
	profRec := doJSON(http.MethodPost, "/api/users/"+user.ID+"/sync/nuvio/profiles", profilesPayload)
	if profRec.Code != http.StatusBadGateway || !strings.Contains(profRec.Body.String(), "supabase api key") {
		t.Fatalf("profiles: want 502 supabase api key error, got %d %s", profRec.Code, profRec.Body.String())
	}
	syncPayload := `{"email":"a@b.com","password":"pw","api_base_url":"` + nvMock.URL + `","profile_index":1,"poll_interval_seconds":60,"direction":"nuvio_to_jellyfin","enabled":true}`
	putRec := doJSON(http.MethodPut, "/api/users/"+user.ID+"/sync", syncPayload)
	if putRec.Code != http.StatusBadGateway || !strings.Contains(putRec.Body.String(), "supabase api key") {
		t.Fatalf("sync put: want 502 supabase api key error, got %d %s", putRec.Code, putRec.Body.String())
	}

	form := url.Values{
		"csrf_token":            {loginBody.CSRFToken},
		"email":                 {"a@b.com"},
		"password":              {"pw"},
		"api_base_url":          {nvMock.URL},
		"profile_index":         {"1"},
		"poll_interval_seconds": {"60"},
		"direction":             {"nuvio_to_jellyfin"},
		"enabled":               {"on"},
	}.Encode()
	formReq := httptest.NewRequest(http.MethodPost, "/users/"+user.ID+"/sync", strings.NewReader(form))
	formReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for _, c := range cookies {
		formReq.AddCookie(c)
	}
	formRec := httptest.NewRecorder()
	mux.ServeHTTP(formRec, formReq)
	if formRec.Code != http.StatusSeeOther || !strings.Contains(formRec.Header().Get("Location"), "err=sync_api_key_invalid") {
		t.Fatalf("form sync: want redirect with err=sync_api_key_invalid, got %d %q", formRec.Code, formRec.Header().Get("Location"))
	}
}

func TestSeparateSeerrManifestIsolationAndAdminAPI(t *testing.T) {
	var requestedUsers []string
	var mu sync.Mutex

	jfMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/Items") {
			_ = json.NewEncoder(w).Encode(jellyfin.ItemsResponse{
				Items: []jellyfin.Item{
					{ID: "jf-existing", Name: "Present Movie", Type: "Movie", ProviderIDs: map[string]string{"Imdb": "tt1111111"}},
				},
				TotalRecordCount: 1,
			})
			return
		}
		if strings.HasSuffix(r.URL.Path, "/PlaybackInfo") {
			_ = json.NewEncoder(w).Encode(jellyfin.PlaybackInfo{
				PlaySessionID: "ps-1",
				MediaSources:  []jellyfin.MediaSource{{ID: "ms-1", Name: "Present.Movie.1080p.mkv", Container: "mkv", Size: 1024}},
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer jfMock.Close()

	seerrMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/search":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []seerr.SearchResult{{ID: 777, MediaType: "movie", Title: "Missing Movie"}},
			})
		case r.URL.Path == "/api/v1/movie/777":
			_ = json.NewEncoder(w).Encode(seerr.MediaDetail{
				ID:          777,
				Title:       "Missing Movie",
				ExternalIDs: &seerr.ExternalIDs{IMDbID: "tt9999999"},
				MediaInfo:   &seerr.MediaInfo{Status: seerr.MediaStatusUnknown},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/request":
			mu.Lock()
			requestedUsers = append(requestedUsers, r.Header.Get("X-Api-User"))
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(seerr.RequestResponse{ID: 1, Status: seerr.MediaStatusPending})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer seerrMock.Close()

	cipher, _ := crypto.LoadOrCreateMasterKey("", filepath.Join(t.TempDir(), "master.key"))
	st, _ := store.Open(context.Background(), filepath.Join(t.TempDir(), "finrelay.db"), cipher)
	defer st.Close()

	hash, _ := crypto.HashPassword("adminpass123")
	_, _ = st.CreateFirstAdminAccount(context.Background(), "admin", hash)
	srv, _ := st.CreateServer(context.Background(), store.ServerInput{Name: "Home", URL: jfMock.URL, IsDefault: true})
	user, _ := st.CreateUser(context.Background(), store.CreateUserInput{
		ServerID: srv.ID, DisplayName: "Alice", JellyfinUsername: "alice",
		JellyfinUserID: "jf-a", JellyfinAccessToken: "tok-a", Enabled: true,
	})
	_, _ = st.UpsertSeerrServer(context.Background(), store.SeerrServerInput{
		JellyfinServerID: srv.ID, Name: "Jellyseerr", URL: seerrMock.URL, APIKey: "sk",
		Enabled: true, ActionMode: store.SeerrActionModeMP4, TVRequestScope: store.SeerrTVScopeSeason,
		ShowExistingStatus: true, RateLimitPerHour: 10,
	})

	jfClient := jellyfin.NewClient("0.1.0", jfMock.Client())
	res := resolver.New(jfClient, resolver.DefaultCacheTTL)
	cache := NewDeliveryCache(DefaultDeliveryCacheTTL, nil)
	seerrClient := seerr.NewClient(seerrMock.Client())
	seerrSvc := seerr.NewService(st, seerrClient, seerr.NewTMDBResolver(seerrClient, nil, "", ""), nil)

	deliveryMux := NewDeliveryMuxWithDeps(DeliveryDeps{
		Store: st, Jellyfin: jfClient, Resolver: res, Seerr: seerrSvc, Cache: cache, Version: "0.1.0",
	})
	adminMux, err := NewAdminMux(AdminDeps{
		Config: &config.Config{DeliveryPort: 7000, AdminPort: 7001},
		Store:  st, Jellyfin: jfClient, Resolver: res, DeliveryCache: cache, SeerrClient: seerrClient, SeerrService: seerrSvc, Version: "0.1.0",
	})
	if err != nil {
		t.Fatalf("NewAdminMux: %v", err)
	}

	loginReq := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"username":"admin","password":"adminpass123"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginRec := httptest.NewRecorder()
	adminMux.ServeHTTP(loginRec, loginReq)
	var loginBody struct {
		CSRFToken string `json:"csrf_token"`
	}
	_ = json.Unmarshal(loginRec.Body.Bytes(), &loginBody)
	cookies := loginRec.Result().Cookies()

	doAdmin := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("X-CSRF-Token", loginBody.CSRFToken)
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		adminMux.ServeHTTP(rec, req)
		return rec
	}

	// Default (seerr_separate_manifest=false): FinRelay manifest emits Seerr stream.
	rec := doAdmin(http.MethodPut, "/api/users/"+user.ID+"/seerr", `{"seerr_enabled":true,"seerr_user_id":42,"seerr_separate_manifest":false}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("put seerr combined failed: %d %s", rec.Code, rec.Body.String())
	}
	combRec := httptest.NewRecorder()
	deliveryMux.ServeHTTP(combRec, httptest.NewRequest(http.MethodGet, "/"+user.ManifestToken+"/stream/movie/tmdb:777.json", nil))
	var combStreams stremio.StreamResponse
	_ = json.Unmarshal(combRec.Body.Bytes(), &combStreams)
	if len(combStreams.Streams) != 1 || !strings.Contains(combStreams.Streams[0].URL, "/"+user.ManifestToken+"/seerr/request/movie/777.mp4") {
		t.Fatalf("expected Seerr stream in FinRelay manifest when combined, got %+v", combStreams.Streams)
	}

	// Enable separate Seerr manifest via Admin API.
	sepRec := doAdmin(http.MethodPut, "/api/users/"+user.ID+"/seerr", `{"seerr_enabled":true,"seerr_user_id":42,"seerr_separate_manifest":true}`)
	if sepRec.Code != http.StatusOK {
		t.Fatalf("put seerr separate failed: %d %s", sepRec.Code, sepRec.Body.String())
	}
	var dto adminUserDTO
	_ = json.Unmarshal(sepRec.Body.Bytes(), &dto)
	if !dto.SeerrSeparateManifest || dto.SeerrManifestURL == "" {
		t.Fatalf("expected seerr_manifest_url populated, got %+v", dto)
	}
	reloaded, _ := st.GetUser(context.Background(), user.ID)
	seerrTok := reloaded.SeerrManifestToken

	// UI pages display Manifest Seerr.
	for _, p := range []string{"/users", "/users/" + user.ID + "/edit"} {
		pageRec := doAdmin(http.MethodGet, p, "")
		if pageRec.Code != http.StatusOK || !strings.Contains(pageRec.Body.String(), "Manifest Seerr") || !strings.Contains(pageRec.Body.String(), seerrTok) {
			t.Fatalf("expected %s to render Manifest Seerr URL, code=%d", p, pageRec.Code)
		}
	}

	// Seerr manifest is stream-only with external ID prefixes only.
	manRec := httptest.NewRecorder()
	deliveryMux.ServeHTTP(manRec, httptest.NewRequest(http.MethodGet, "/"+seerrTok+"/manifest.json", nil))
	if manRec.Code != http.StatusOK {
		t.Fatalf("seerr manifest status = %d %s", manRec.Code, manRec.Body.String())
	}
	var man stremio.Manifest
	_ = json.Unmarshal(manRec.Body.Bytes(), &man)
	if !strings.HasSuffix(man.ID, ".seerr") || !strings.Contains(man.Name, "Jellyseerr") || man.WatchState != nil {
		t.Fatalf("unexpected seerr manifest identity/watchState: %+v", man)
	}
	if len(man.Resources) != 1 || man.Resources[0] != "stream" {
		t.Fatalf("expected stream-only resource, got %+v", man.Resources)
	}
	if strings.Join(man.IDPrefixes, ",") != "tt,tmdb:,tvdb:" {
		t.Fatalf("unexpected seerr idPrefixes: %+v", man.IDPrefixes)
	}

	// FinRelay Proxied & Direct manifests stop emitting Seerr entries.
	for _, tok := range []string{user.ManifestToken, user.DirectManifestToken} {
		sRec := httptest.NewRecorder()
		deliveryMux.ServeHTTP(sRec, httptest.NewRequest(http.MethodGet, "/"+tok+"/stream/movie/tmdb:777.json", nil))
		var sr stremio.StreamResponse
		_ = json.Unmarshal(sRec.Body.Bytes(), &sr)
		if len(sr.Streams) != 0 {
			t.Fatalf("expected no Seerr stream on FinRelay token when separate manifest enabled, got %+v", sr.Streams)
		}
	}

	// Seerr manifest returns empty streams for titles already present in Jellyfin.
	existRec := httptest.NewRecorder()
	deliveryMux.ServeHTTP(existRec, httptest.NewRequest(http.MethodGet, "/"+seerrTok+"/stream/movie/tt1111111.json", nil))
	var existSR stremio.StreamResponse
	_ = json.Unmarshal(existRec.Body.Bytes(), &existSR)
	if len(existSR.Streams) != 0 {
		t.Fatalf("expected empty streams on Seerr manifest for existing Jellyfin movie, got %+v", existSR.Streams)
	}

	// Seerr manifest returns missing-media request URL scoped to seerrTok (never FinRelay token).
	missRec := httptest.NewRecorder()
	deliveryMux.ServeHTTP(missRec, httptest.NewRequest(http.MethodGet, "/"+seerrTok+"/stream/movie/tmdb:777.json", nil))
	var missSR stremio.StreamResponse
	_ = json.Unmarshal(missRec.Body.Bytes(), &missSR)
	if len(missSR.Streams) != 1 || !strings.Contains(missSR.Streams[0].URL, "/"+seerrTok+"/seerr/request/movie/777.mp4") {
		t.Fatalf("expected Seerr stream scoped to seerrTok, got %+v", missSR.Streams)
	}
	if strings.Contains(missSR.Streams[0].URL, user.ManifestToken) || strings.Contains(missSR.Streams[0].URL, user.DirectManifestToken) {
		t.Fatalf("Seerr stream leaked FinRelay manifest token: %q", missSR.Streams[0].URL)
	}

	// Seerr token is blocked (404) from non-Seerr routes.
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/" + seerrTok + "/catalog/movie/finrelay-movies.json"},
		{http.MethodGet, "/" + seerrTok + "/meta/movie/tt1111111.json"},
		{http.MethodGet, "/" + seerrTok + "/subtitles/movie/tt1111111.json"},
		{http.MethodGet, "/" + seerrTok + "/watch_state/pull.json"},
		{http.MethodPost, "/" + seerrTok + "/watch_state/push/movie/tt1111111.json"},
		{http.MethodGet, "/" + seerrTok + "/proxy/stream/jf-existing/ms-1"},
	} {
		bRec := httptest.NewRecorder()
		deliveryMux.ServeHTTP(bRec, httptest.NewRequest(tc.method, tc.path, nil))
		if bRec.Code != http.StatusNotFound {
			t.Fatalf("expected 404 for Seerr token on %s %s, got %d", tc.method, tc.path, bRec.Code)
		}
	}

	// FinRelay Proxied & Direct tokens are blocked (404) from Seerr actions while separate manifest is enabled.
	for _, tok := range []string{user.ManifestToken, user.DirectManifestToken} {
		for _, p := range []string{"/" + tok + "/seerr/request/movie/777.mp4", "/" + tok + "/seerr/confirm/movie/777"} {
			bRec := httptest.NewRecorder()
			deliveryMux.ServeHTTP(bRec, httptest.NewRequest(http.MethodGet, p, nil))
			if bRec.Code != http.StatusNotFound {
				t.Fatalf("expected 404 for FinRelay token on %s, got %d", p, bRec.Code)
			}
		}
	}

	// Clicking Seerr MP4 action via seerrTok submits attributed to seerr_user_id 42.
	actRec := httptest.NewRecorder()
	deliveryMux.ServeHTTP(actRec, httptest.NewRequest(http.MethodGet, "/"+seerrTok+"/seerr/request/movie/777.mp4", nil))
	if actRec.Code != http.StatusOK || actRec.Header().Get("Content-Type") != "video/mp4" {
		t.Fatalf("seerr action via seerrTok failed: %d ct=%q", actRec.Code, actRec.Header().Get("Content-Type"))
	}
	mu.Lock()
	gotUsers := strings.Join(requestedUsers, ",")
	mu.Unlock()
	if gotUsers != "42" {
		t.Fatalf("expected X-Api-User=42, got %q", gotUsers)
	}

	// Rotate Seerr token: old token returns 404 immediately, new token returns 200, Proxied remains 200.
	rotRec := doAdmin(http.MethodPost, "/api/users/"+user.ID+"/seerr-token", "")
	if rotRec.Code != http.StatusOK {
		t.Fatalf("rotate seerr token failed: %d %s", rotRec.Code, rotRec.Body.String())
	}
	reloaded, _ = st.GetUser(context.Background(), user.ID)
	oldCheck := httptest.NewRecorder()
	deliveryMux.ServeHTTP(oldCheck, httptest.NewRequest(http.MethodGet, "/"+seerrTok+"/manifest.json", nil))
	if oldCheck.Code != http.StatusNotFound {
		t.Fatalf("expected old Seerr token 404 after rotate, got %d", oldCheck.Code)
	}
	newCheck := httptest.NewRecorder()
	deliveryMux.ServeHTTP(newCheck, httptest.NewRequest(http.MethodGet, "/"+reloaded.SeerrManifestToken+"/manifest.json", nil))
	if newCheck.Code != http.StatusOK {
		t.Fatalf("expected new Seerr token 200 after rotate, got %d", newCheck.Code)
	}
	proxCheck := httptest.NewRecorder()
	deliveryMux.ServeHTTP(proxCheck, httptest.NewRequest(http.MethodGet, "/"+user.ManifestToken+"/manifest.json", nil))
	if proxCheck.Code != http.StatusOK {
		t.Fatalf("expected Proxied token unaffected after Seerr rotate, got %d", proxCheck.Code)
	}
}
