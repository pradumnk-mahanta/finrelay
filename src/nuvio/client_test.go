package nuvio

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func TestNuvioAuthAndRefresh(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/auth/v1/token" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		if r.Header.Get("apikey") != "pub-key" {
			t.Fatalf("expected apikey header, got %q", r.Header.Get("apikey"))
		}
		switch r.URL.Query().Get("grant_type") {
		case "password":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "acc-1",
				"refresh_token": "ref-1",
				"expires_in":    3600,
				"user":          map[string]string{"email": "user@example.com"},
			})
		case "refresh_token":
			var body struct {
				RefreshToken string `json:"refresh_token"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.RefreshToken == "used-ref" {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]string{
					"error_code": "refresh_token_already_used",
					"msg":        "Invalid Refresh Token: Already Used",
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "acc-2",
				"refresh_token": "ref-2",
				"expires_in":    3600,
			})
		}
	}))
	defer srv.Close()

	c := NewClient(srv.Client())
	res, err := c.SignIn(context.Background(), srv.URL, "pub-key", "user@example.com", "secret-pw")
	if err != nil {
		t.Fatalf("SignIn: %v", err)
	}
	if res.AccessToken != "acc-1" || res.RefreshToken != "ref-1" {
		t.Fatalf("unexpected tokens: %+v", res)
	}

	ref, err := c.Refresh(context.Background(), srv.URL, "pub-key", "ref-1")
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if ref.AccessToken != "acc-2" || ref.RefreshToken != "ref-2" {
		t.Fatalf("unexpected rotated tokens: %+v", ref)
	}

	_, err = c.Refresh(context.Background(), srv.URL, "pub-key", "used-ref")
	if !errors.Is(err, ErrRefreshTokenUsed) {
		t.Fatalf("expected ErrRefreshTokenUsed, got %v", err)
	}
}

func TestNuvioRPCContracts(t *testing.T) {
	var sawDeleteProgressKey string
	var sawProgressNoOffset bool
	var watchedPages int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer acc-token" {
			t.Fatalf("missing bearer token on %s: %q", r.URL.Path, got)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/rest/v1/rpc/sync_pull_profiles":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": "p1", "profile_index": 1, "name": "Main"},
				{"id": "p2", "profile_index": 2, "name": "Kids"},
			})
		case "/rest/v1/rpc/sync_pull_watched_items":
			var body struct {
				ProfileID int `json:"p_profile_id"`
				Page      int `json:"p_page"`
				PageSize  int `json:"p_page_size"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			watchedPages++
			if body.Page == 1 {
				items := make([]map[string]any, body.PageSize)
				for i := range items {
					items[i] = map[string]any{
						"content_id":   "tt" + strconv.Itoa(1000000+i),
						"content_type": "movie",
						"watched_at":   1700000000000,
					}
				}
				_ = json.NewEncoder(w).Encode(items)
				return
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"content_id": "tt0133093", "content_type": "movie", "watched_at": "2026-01-01T12:00:00Z"},
			})
		case "/rest/v1/rpc/sync_pull_watch_progress":
			var raw map[string]any
			_ = json.NewDecoder(r.Body).Decode(&raw)
			if _, hasOffset := raw["p_offset"]; hasOffset {
				t.Fatalf("sync_pull_watch_progress must NOT send p_offset")
			}
			sawProgressNoOffset = true
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"progress_key": "tt0903747_s1e1",
					"content_id":   "tt0903747",
					"content_type": "series",
					"season":       1,
					"episode":      1,
					"position":     600000,
					"duration":     3000000,
					"last_watched": 1700000001000,
				},
			})
		case "/rest/v1/rpc/sync_delete_watch_progress":
			var body struct {
				ProfileID   int    `json:"p_profile_id"`
				ProgressKey string `json:"p_progress_key"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			sawDeleteProgressKey = body.ProgressKey
			w.WriteHeader(http.StatusNoContent)
		case "/rest/v1/rpc/sync_push_watched_items", "/rest/v1/rpc/sync_delete_watched_items", "/rest/v1/rpc/sync_push_watch_progress":
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatalf("unexpected RPC path: %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	c := NewClient(srv.Client())
	ctx := context.Background()

	profiles, err := c.PullProfiles(ctx, srv.URL, "", "acc-token")
	if err != nil || len(profiles) != 2 {
		t.Fatalf("PullProfiles: len=%d err=%v", len(profiles), err)
	}

	watched, err := c.PullWatchedItems(ctx, srv.URL, "", "acc-token", 1)
	if err != nil {
		t.Fatalf("PullWatchedItems: %v", err)
	}
	if watchedPages != 2 || len(watched) != defaultWatchedPageSz+1 {
		t.Fatalf("expected 2 pages and %d watched items, got pages=%d len=%d", defaultWatchedPageSz+1, watchedPages, len(watched))
	}

	prog, err := c.PullWatchProgress(ctx, srv.URL, "", "acc-token", 1, 100)
	if err != nil || !sawProgressNoOffset || len(prog) != 1 || prog[0].ProgressKey != "tt0903747_s1e1" {
		t.Fatalf("PullWatchProgress: noOffset=%v prog=%+v err=%v", sawProgressNoOffset, prog, err)
	}

	if err := c.DeleteWatchProgress(ctx, srv.URL, "", "acc-token", 1, "tt0903747_s1e1"); err != nil {
		t.Fatalf("DeleteWatchProgress: %v", err)
	}
	if sawDeleteProgressKey != "tt0903747_s1e1" {
		t.Fatalf("expected progress_key tt0903747_s1e1, got %q", sawDeleteProgressKey)
	}
}

func TestNuvioBlocksCrossHostRedirect(t *testing.T) {
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("cross-host redirect should have been blocked")
	}))
	defer evil.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, evil.URL+"/steal", http.StatusFound)
	}))
	defer srv.Close()

	c := NewClient(srv.Client())
	_, err := c.PullProfiles(context.Background(), srv.URL, "", "acc-token")
	if err == nil || !strings.Contains(err.Error(), "cross-host") {
		t.Fatalf("expected cross-host redirect error, got %v", err)
	}
}

func TestNuvioMapsSupabase400InvalidGrantToUnauthorized(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		switch r.URL.Query().Get("grant_type") {
		case "password":
			_ = json.NewEncoder(w).Encode(map[string]string{
				"error":             "invalid_grant",
				"error_description": "Invalid login credentials",
			})
		case "refresh_token":
			_ = json.NewEncoder(w).Encode(map[string]string{
				"error":             "invalid_grant",
				"error_description": "Invalid Refresh Token: Refresh Token Not Found",
			})
		}
	}))
	defer srv.Close()

	c := NewClient(srv.Client())
	if _, err := c.SignIn(context.Background(), srv.URL, "", "a@b.com", "wrong"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized on 400 invalid_grant login, got %v", err)
	}
	if _, err := c.Refresh(context.Background(), srv.URL, "", "missing-ref"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized on 400 invalid_grant refresh, got %v", err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestNuvioEffectiveAnonKeyDefaultAndIsolation(t *testing.T) {
	tests := []struct {
		name     string
		endpoint string
		anonKey  string
		want     string
	}{
		{"official default", "https://api.nuvio.tv/auth/v1/token?grant_type=password", "", DefaultAnonKey},
		{"official port 443 mixed case", "https://API.NUVIO.TV:443/rest/v1/rpc/sync_pull_profiles", "", DefaultAnonKey},
		{"explicit override", "https://api.nuvio.tv/auth/v1/token", "custom-key", "custom-key"},
		{"self-hosted custom key", "https://supabase.example.com/auth/v1/token", "self-key", "self-key"},
		{"self-hosted blank", "https://supabase.example.com/auth/v1/token", "", ""},
		{"lookalike host blank", "https://api.nuvio.tv.evil.com/auth/v1/token", "", ""},
		{"plaintext http blank", "http://api.nuvio.tv/auth/v1/token", "", ""},
		{"custom port blank", "https://api.nuvio.tv:8443/auth/v1/token", "", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := effectiveAnonKey(tc.endpoint, tc.anonKey); got != tc.want {
				t.Fatalf("effectiveAnonKey(%q, %q) = %q, want %q", tc.endpoint, tc.anonKey, got, tc.want)
			}
		})
	}

	var gotOfficialKey, gotSelfHostedKey string
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Hostname() == "api.nuvio.tv" {
			gotOfficialKey = r.Header.Get("apikey")
		} else {
			gotSelfHostedKey = r.Header.Get("apikey")
		}
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		_, _ = rec.WriteString(`{"access_token":"a","refresh_token":"r","expires_in":3600}`)
		return rec.Result(), nil
	})
	c := NewClient(&http.Client{Transport: rt})
	if _, err := c.SignIn(context.Background(), DefaultBaseURL, "", "u@example.com", "pw"); err != nil {
		t.Fatalf("SignIn official: %v", err)
	}
	if _, err := c.SignIn(context.Background(), "https://selfhosted.example.com", "", "u@example.com", "pw"); err != nil {
		t.Fatalf("SignIn selfhosted: %v", err)
	}
	if gotOfficialKey != DefaultAnonKey {
		t.Fatalf("expected default apikey on %s, got %q", DefaultBaseURL, gotOfficialKey)
	}
	if gotSelfHostedKey != "" {
		t.Fatalf("expected empty apikey on self-hosted URL, got %q", gotSelfHostedKey)
	}
}

func TestNuvioMapsAPIKeyErrorsSeparatelyFromCredentials(t *testing.T) {
	tests := []struct {
		name      string
		status    int
		wwwAuth   string
		body      map[string]any
		wantErr   error
		notWant   error
	}{
		{
			name:    "kong missing apikey",
			status:  http.StatusUnauthorized,
			wwwAuth: "Key",
			body:    map[string]any{"message": "No API key found in request"},
			wantErr: ErrInvalidAPIKey,
			notWant: ErrUnauthorized,
		},
		{
			name:    "kong rejected apikey",
			status:  http.StatusUnauthorized,
			wwwAuth: "Key",
			body:    map[string]any{"message": "Unauthorized"},
			wantErr: ErrInvalidAPIKey,
			notWant: ErrUnauthorized,
		},
		{
			name:    "invalid api key message without header",
			status:  http.StatusUnauthorized,
			body:    map[string]any{"message": "Invalid API key"},
			wantErr: ErrInvalidAPIKey,
			notWant: ErrUnauthorized,
		},
		{
			name:    "bearer jwt expired remains unauthorized",
			status:  http.StatusUnauthorized,
			wwwAuth: "Bearer",
			body:    map[string]any{"message": "JWT expired"},
			wantErr: ErrUnauthorized,
			notWant: ErrInvalidAPIKey,
		},
		{
			name:    "gotrue invalid_credentials remains unauthorized",
			status:  http.StatusBadRequest,
			body:    map[string]any{"code": 400, "error_code": "invalid_credentials", "msg": "Invalid login credentials"},
			wantErr: ErrUnauthorized,
			notWant: ErrInvalidAPIKey,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.wwwAuth != "" {
					w.Header().Set("WWW-Authenticate", tc.wwwAuth)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_ = json.NewEncoder(w).Encode(tc.body)
			}))
			defer srv.Close()

			c := NewClient(srv.Client())
			_, err := c.SignIn(context.Background(), srv.URL, "", "u@example.com", "pw")
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("expected %v, got %v", tc.wantErr, err)
			}
			if errors.Is(err, tc.notWant) {
				t.Fatalf("did not expect %v, got %v", tc.notWant, err)
			}
		})
	}
}
