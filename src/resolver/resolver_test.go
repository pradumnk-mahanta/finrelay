package resolver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pradumnk-mahanta/finrelay/src/jellyfin"
	"github.com/pradumnk-mahanta/finrelay/src/store"
)

func TestParseID(t *testing.T) {
	valid := []struct {
		raw    string
		kind   IDKind
		base   string
		season int
		ep     int
		hasSE  bool
	}{
		{"jf:abc123", KindJellyfin, "abc123", 0, 0, false},
		{"tt0133093", KindIMDb, "tt0133093", 0, 0, false},
		{"tt0903747:1:2", KindIMDb, "tt0903747", 1, 2, true},
		{"tt0903747:0:1", KindIMDb, "tt0903747", 0, 1, true},
		{"tmdb:603", KindTMDb, "603", 0, 0, false},
		{"tmdb:1396:2:3", KindTMDb, "1396", 2, 3, true},
		{"tvdb:81189", KindTVDb, "81189", 0, 0, false},
		{"tvdb:81189:5:16", KindTVDb, "81189", 5, 16, true},
	}
	for _, tc := range valid {
		got, err := ParseID(tc.raw)
		if err != nil {
			t.Errorf("ParseID(%q) unexpected error: %v", tc.raw, err)
			continue
		}
		if got.Kind != tc.kind || got.BaseID != tc.base {
			t.Errorf("ParseID(%q) = (%s, %s), want (%s, %s)", tc.raw, got.Kind, got.BaseID, tc.kind, tc.base)
		}
		if tc.hasSE {
			if got.Season == nil || got.Episode == nil || *got.Season != tc.season || *got.Episode != tc.ep {
				t.Errorf("ParseID(%q) S:E mismatch: %+v", tc.raw, got)
			}
		} else if got.Season != nil || got.Episode != nil {
			t.Errorf("ParseID(%q) unexpected S:E: %+v", tc.raw, got)
		}
	}

	invalid := []string{
		"",
		"jf:",
		"jf:../bad",
		"tt",
		"ttabc",
		"tt0133093:1",
		"tt0133093:-1:1",
		"tmdb:notnum",
		"tvdb:123:a:b",
		"kitsu:123",
	}
	for _, raw := range invalid {
		if _, err := ParseID(raw); !errors.Is(err, ErrUnsupportedID) {
			t.Errorf("ParseID(%q) err = %v, want ErrUnsupportedID", raw, err)
		}
	}
}

func TestResolverCachingIsolationAndExpiry(t *testing.T) {
	ctx := context.Background()
	var hits atomic.Int32
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("ParentId") == "lib-bob" {
			_ = json.NewEncoder(w).Encode(jellyfin.ItemsResponse{Items: []jellyfin.Item{}})
			return
		}
		if r.Header.Get("Authorization") == "" || r.URL.Path == "/Users/u-revoked/Items" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(jellyfin.ItemsResponse{
			Items: []jellyfin.Item{{ID: "jf-matrix", Name: "The Matrix", ProviderIDs: map[string]string{"Imdb": "tt0133093"}}},
		})
	}))
	defer mock.Close()

	srv := &store.JellyfinServer{ID: "srv-1", InternalURL: mock.URL}
	alice := &store.User{
		ID: "alice", ServerID: "srv-1", DisplayName: "Alice",
		JellyfinUserID: "u-alice", JellyfinAccessToken: "tok-a", JellyfinDeviceID: "dev-a",
		AllowedLibraryIDs: []string{"lib-alice"},
	}
	bob := &store.User{
		ID: "bob", ServerID: "srv-1", DisplayName: "Bob",
		JellyfinUserID: "u-bob", JellyfinAccessToken: "tok-b", JellyfinDeviceID: "dev-b",
		AllowedLibraryIDs: []string{"lib-bob"},
	}

	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	res := New(jellyfin.NewClient("test", mock.Client()), 5*time.Minute)
	res.now = func() time.Time { return now }

	// First resolve hits Jellyfin; second resolve hits cache.
	id, _, err := res.Resolve(ctx, alice, srv, "movie", "tt0133093")
	if err != nil || id != "jf-matrix" {
		t.Fatalf("alice resolve #1 = (%q, %v)", id, err)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1", hits.Load())
	}
	id2, _, err := res.Resolve(ctx, alice, srv, "movie", "tt0133093")
	if err != nil || id2 != "jf-matrix" || hits.Load() != 1 {
		t.Fatalf("expected cache hit for alice, got (%q, %v, hits=%d)", id2, err, hits.Load())
	}

	// Bob must NOT receive Alice's cached resolution.
	if _, _, err := res.Resolve(ctx, bob, srv, "movie", "tt0133093"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bob resolve err = %v, want ErrNotFound", err)
	}

	// Advancing past TTL triggers re-lookup.
	now = now.Add(6 * time.Minute)
	before := hits.Load()
	if _, _, err := res.Resolve(ctx, alice, srv, "movie", "tt0133093"); err != nil {
		t.Fatalf("alice resolve after expiry: %v", err)
	}
	if hits.Load() != before+1 {
		t.Fatalf("expected cache miss after TTL expiry")
	}

	// InvalidateUser forces immediate re-lookup.
	before = hits.Load()
	res.InvalidateUser(alice.ID)
	if _, _, err := res.Resolve(ctx, alice, srv, "movie", "tt0133093"); err != nil {
		t.Fatalf("alice resolve after invalidate: %v", err)
	}
	if hits.Load() != before+1 {
		t.Fatalf("expected cache miss after InvalidateUser")
	}

	// jf: direct ID bypasses Jellyfin lookup.
	before = hits.Load()
	directID, _, err := res.Resolve(ctx, alice, srv, "movie", "jf:item-direct")
	if err != nil || directID != "item-direct" || hits.Load() != before {
		t.Fatalf("jf: direct = (%q, %v, hits=%d)", directID, err, hits.Load())
	}

	// 401 Unauthorized is propagated and not cached.
	revoked := &store.User{
		ID: "rev", ServerID: "srv-1", JellyfinUserID: "u-revoked",
		JellyfinAccessToken: "tok-bad", JellyfinDeviceID: "dev-r",
	}
	if _, _, err := res.Resolve(ctx, revoked, srv, "movie", "tt0133093"); !errors.Is(err, jellyfin.ErrUnauthorized) {
		t.Fatalf("revoked err = %v, want ErrUnauthorized", err)
	}
}
