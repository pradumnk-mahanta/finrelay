package resolver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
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
		// Simulate stock Jellyfin user permissions: Bob cannot see Alice's movie.
		if r.URL.Path == "/Users/u-bob/Items" {
			_ = json.NewEncoder(w).Encode(jellyfin.ItemsResponse{Items: []jellyfin.Item{}})
			return
		}
		if r.Header.Get("Authorization") == "" || r.URL.Path == "/Users/u-revoked/Items" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(jellyfin.ItemsResponse{
			TotalRecordCount: 2,
			Items: []jellyfin.Item{
				{ID: "jf-other", Name: "Other", ProviderIDs: map[string]string{"Imdb": "tt0000001"}},
				{ID: "jf-matrix", Name: "The Matrix", ProviderIDs: map[string]string{"Imdb": "tt0133093", "Tmdb": "603"}},
			},
		})
	}))
	defer mock.Close()

	srv := &store.JellyfinServer{ID: "srv-1", URL: mock.URL}
	alice := &store.User{
		ID: "alice", ServerID: "srv-1", DisplayName: "Alice",
		JellyfinUserID: "u-alice", JellyfinAccessToken: "tok-a", JellyfinDeviceID: "dev-a",
	}
	bob := &store.User{
		ID: "bob", ServerID: "srv-1", DisplayName: "Bob",
		JellyfinUserID: "u-bob", JellyfinAccessToken: "tok-b", JellyfinDeviceID: "dev-b",
	}

	var nowMu sync.Mutex
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	advanceNow := func(d time.Duration) {
		nowMu.Lock()
		now = now.Add(d)
		nowMu.Unlock()
	}
	res := New(jellyfin.NewClient("test", mock.Client()), 5*time.Minute)
	res.now = func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}

	// First resolve builds Alice's ProviderIds index; second lookup (and TMDb alias!) hits memory.
	id, _, err := res.Resolve(ctx, alice, srv, "movie", "tt0133093")
	if err != nil || id != "jf-matrix" {
		t.Fatalf("alice resolve #1 = (%q, %v)", id, err)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1", hits.Load())
	}
	id2, _, err := res.Resolve(ctx, alice, srv, "movie", "tmdb:603")
	if err != nil || id2 != "jf-matrix" || hits.Load() != 1 {
		t.Fatalf("expected index hit for alice tmdb:603, got (%q, %v, hits=%d)", id2, err, hits.Load())
	}

	// Nonexistent lookup within refresh grace does not re-scan Jellyfin.
	if _, _, err := res.Resolve(ctx, alice, srv, "movie", "tt9999999"); !errors.Is(err, ErrNotFound) || hits.Load() != 1 {
		t.Fatalf("expected negative index hit without re-scan, got (err=%v, hits=%d)", err, hits.Load())
	}

	// Bob must NOT receive Alice's cached resolution or index.
	if _, _, err := res.Resolve(ctx, bob, srv, "movie", "tt0133093"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bob resolve err = %v, want ErrNotFound", err)
	}

	// Advancing past TTL (5m) but within stale window (15m) serves stale immediately
	// and refreshes asynchronously in the background.
	idxKey := indexCacheKey{userID: alice.ID, serverID: srv.ID, itemType: "Movie"}
	res.mu.RLock()
	prevBuiltAt := res.indexes[idxKey].builtAt
	res.mu.RUnlock()

	advanceNow(6 * time.Minute)
	before := hits.Load()
	if _, _, err := res.Resolve(ctx, alice, srv, "movie", "tt0133093"); err != nil {
		t.Fatalf("alice resolve during SWR: %v", err)
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		res.mu.RLock()
		refreshed := res.indexes[idxKey].builtAt.After(prevBuiltAt)
		_, busy := res.inFlight[idxKey]
		res.mu.RUnlock()
		if hits.Load() >= before+1 && refreshed && !busy {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	res.mu.RLock()
	swrRefreshed := res.indexes[idxKey].builtAt.After(prevBuiltAt)
	_, swrBusy := res.inFlight[idxKey]
	res.mu.RUnlock()
	if hits.Load() != before+1 || !swrRefreshed || swrBusy {
		t.Fatalf("expected async SWR refresh completion after TTL expiry, got hits=%d want %d refreshed=%v busy=%v", hits.Load(), before+1, swrRefreshed, swrBusy)
	}

	// Advancing past stale TTL (15m) blocks and refreshes synchronously.
	advanceNow(16 * time.Minute)
	before = hits.Load()
	if _, _, err := res.Resolve(ctx, alice, srv, "movie", "tt0133093"); err != nil {
		t.Fatalf("alice resolve past stale TTL: %v", err)
	}
	if hits.Load() != before+1 {
		t.Fatalf("expected synchronous refresh past stale TTL, got hits=%d want %d", hits.Load(), before+1)
	}

	// InvalidateUser clears both resolved entries and provider index.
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

func TestResolverSingleflightAndInvalidateGeneration(t *testing.T) {
	var hits atomic.Int32
	scanStarted := make(chan struct{}, 2)
	var (
		releaseMu   sync.Mutex
		releaseScan = make(chan struct{})
	)
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		select {
		case scanStarted <- struct{}{}:
		default:
		}
		releaseMu.Lock()
		ch := releaseScan
		releaseMu.Unlock()
		<-ch
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(jellyfin.ItemsResponse{
			TotalRecordCount: 1,
			Items:            []jellyfin.Item{{ID: "jf-m1", Name: "M1", ProviderIDs: map[string]string{"Imdb": "tt1111111"}}},
		})
	}))
	defer mock.Close()

	srv := &store.JellyfinServer{ID: "srv-1", URL: mock.URL}
	alice := &store.User{ID: "alice", ServerID: "srv-1", JellyfinUserID: "u-alice", JellyfinAccessToken: "tok-a", JellyfinDeviceID: "dev-a"}
	res := New(jellyfin.NewClient("test", mock.Client()), 5*time.Minute)

	// Two concurrent cold resolves share a single upstream index scan even if waiter #1 cancels.
	ctx1, cancel1 := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	var err1, err2 error
	var id2 string
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _, err1 = res.Resolve(ctx1, alice, srv, "movie", "tt1111111")
	}()
	go func() {
		defer wg.Done()
		id2, _, err2 = res.Resolve(context.Background(), alice, srv, "movie", "tt1111111")
	}()

	<-scanStarted
	time.Sleep(25 * time.Millisecond)
	cancel1()
	releaseMu.Lock()
	ch1 := releaseScan
	releaseMu.Unlock()
	close(ch1)
	wg.Wait()

	if hits.Load() != 1 {
		t.Fatalf("expected singleflight to coalesce concurrent scans to 1 hit, got %d", hits.Load())
	}
	if err2 != nil || id2 != "jf-m1" {
		t.Fatalf("second waiter failed after first canceled: id=%q err=%v (err1=%v)", id2, err2, err1)
	}

	// InvalidateUser during an in-flight scan prevents stale results from repopulating cache.
	ch2 := make(chan struct{})
	releaseMu.Lock()
	releaseScan = ch2
	releaseMu.Unlock()
	res.InvalidateUser(alice.ID)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _, _ = res.Resolve(context.Background(), alice, srv, "movie", "tt1111111")
	}()
	<-scanStarted
	res.InvalidateUser(alice.ID)
	close(ch2)
	<-done

	res.mu.RLock()
	_, hasIdx := res.indexes[indexCacheKey{userID: alice.ID, serverID: srv.ID, itemType: "Movie"}]
	res.mu.RUnlock()
	if hasIdx {
		t.Fatalf("expected invalidated in-flight scan not to populate index cache")
	}
}
