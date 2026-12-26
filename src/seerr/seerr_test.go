package seerr

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/pradumnk-mahanta/finrelay/src/crypto"
	"github.com/pradumnk-mahanta/finrelay/src/resolver"
	"github.com/pradumnk-mahanta/finrelay/src/store"
)

func TestStatusClipsValidFaststartMP4(t *testing.T) {
	for _, out := range []RequestOutcome{OutcomeRequested, OutcomeAlreadyRequested, OutcomeFailed} {
		data := StatusClipBytes(out)
		if len(data) < 1024 {
			t.Fatalf("%s clip unexpectedly small: %d bytes", out, len(data))
		}
		// Walk top-level boxes verifying ftyp -> moov -> mdat (faststart).
		var types []string
		var off int
		for off+8 <= len(data) {
			size := int(binary.BigEndian.Uint32(data[off : off+4]))
			typ := string(data[off+4 : off+8])
			if size < 8 || off+size > len(data) {
				t.Fatalf("%s invalid top-level box %q size=%d off=%d total=%d", out, typ, size, off, len(data))
			}
			types = append(types, typ)
			off += size
		}
		if off != len(data) {
			t.Fatalf("%s trailing bytes: off=%d total=%d", out, off, len(data))
		}
		if strings.Join(types, ",") != "ftyp,moov,mdat" {
			t.Fatalf("%s expected ftyp,moov,mdat box order, got %v", out, types)
		}
		if !bytes.Contains(data, []byte("avc1")) || !bytes.Contains(data, []byte("avcC")) {
			t.Fatalf("%s missing avc1/avcC boxes", out)
		}
	}
}

func TestSeerrClientHeadersDefaultsAndErrors(t *testing.T) {
	var seenKey, seenUser string
	var seenBody map[string]any
	var conflict atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenKey = r.Header.Get("X-Api-Key")
		seenUser = r.Header.Get("X-Api-User")
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/status":
			_ = json.NewEncoder(w).Encode(StatusInfo{Version: "2.5.0"})
		case r.URL.Path == "/api/v1/user/jellyfin/jf-u1":
			_ = json.NewEncoder(w).Encode(SeerrUser{ID: 42, DisplayName: "Alice"})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/request":
			_ = json.NewDecoder(r.Body).Decode(&seenBody)
			if conflict.Load() {
				w.WriteHeader(http.StatusConflict)
				return
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(RequestResponse{ID: 99, Status: MediaStatusPending})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := NewClient(srv.Client())
	ctx := context.Background()

	status, err := c.GetStatus(ctx, srv.URL, "k1")
	if err != nil || status.Version != "2.5.0" || seenKey != "k1" {
		t.Fatalf("GetStatus: %+v err=%v", status, err)
	}
	su, err := c.GetUserByJellyfinID(ctx, srv.URL, "k1", "jf-u1")
	if err != nil || su.ID != 42 {
		t.Fatalf("GetUserByJellyfinID: %+v err=%v", su, err)
	}

	// Refuse attribution fallback when seerrUserID <= 0.
	if _, err := c.CreateRequest(ctx, srv.URL, "k1", 0, CreateRequestInput{MediaType: "movie", MediaID: 603}); err == nil {
		t.Fatal("expected error when seerrUserID == 0")
	}

	if _, err := c.CreateRequest(ctx, srv.URL, "k1", 42, CreateRequestInput{MediaType: "movie", MediaID: 603}); err != nil {
		t.Fatalf("CreateRequest: %v", err)
	}
	if seenUser != "42" || seenBody["userId"] != float64(42) {
		t.Fatalf("expected X-Api-User=42 and userId=42, got header=%q body=%+v", seenUser, seenBody)
	}
	for _, forbidden := range []string{"serverId", "profileId", "rootFolder", "languageProfileId"} {
		if _, exists := seenBody[forbidden]; exists {
			t.Fatalf("request must omit %q to respect Seerr defaults", forbidden)
		}
	}

	conflict.Store(true)
	_, err = c.CreateRequest(ctx, srv.URL, "k1", 42, CreateRequestInput{MediaType: "movie", MediaID: 603})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict, got %v", err)
	}
}

func TestTMDBResolverVerifiedFallbackAndServiceConcurrency(t *testing.T) {
	var createCalls atomic.Int32
	var movieStatus atomic.Int32
	movieStatus.Store(MediaStatusUnknown)

	seerrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/search":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{"id": 111, "mediaType": "movie", "title": "Wrong Movie", "releaseDate": "1999-01-01"},
					{"id": 603, "mediaType": "movie", "title": "The Matrix", "releaseDate": "1999-03-30"},
				},
			})
		case "/api/v1/movie/111":
			_ = json.NewEncoder(w).Encode(MediaDetail{
				ID: 111, Title: "Wrong Movie",
				ExternalIDs: &ExternalIDs{IMDbID: "tt9999999"},
			})
		case "/api/v1/movie/603":
			_ = json.NewEncoder(w).Encode(MediaDetail{
				ID: 603, Title: "The Matrix",
				ExternalIDs: &ExternalIDs{IMDbID: "tt0133093"},
				MediaInfo:   &MediaInfo{Status: int(movieStatus.Load())},
			})
		case "/api/v1/request":
			createCalls.Add(1)
			movieStatus.Store(MediaStatusPending)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(RequestResponse{ID: 1, Status: MediaStatusPending})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer seerrSrv.Close()

	cinemetaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "tt0133093") {
			_ = json.NewEncoder(w).Encode(map[string]any{"meta": map[string]any{"name": "The Matrix", "year": "1999"}})
			return
		}
		// Unmatched IMDb must fail closed.
		_ = json.NewEncoder(w).Encode(map[string]any{"meta": map[string]any{"name": "The Matrix", "year": "1999"}})
	}))
	defer cinemetaSrv.Close()

	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer eyJ-fake-v4-token-value-12345" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"movie_results": []map[string]any{{"id": 603}}})
	}))
	defer tmdbSrv.Close()

	cipher, _ := crypto.LoadOrCreateMasterKey("", filepath.Join(t.TempDir(), "master.key"))
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "finrelay.db"), cipher)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	jfSrv, _ := st.CreateServer(context.Background(), store.ServerInput{Name: "JF", URL: "http://jf:8096", IsDefault: true})
	user, _ := st.CreateUser(context.Background(), store.CreateUserInput{
		ServerID: jfSrv.ID, DisplayName: "Alice", JellyfinUsername: "alice",
		JellyfinUserID: "jf-a", JellyfinAccessToken: "tok", Enabled: true,
	})
	suID := 5
	_ = st.UpdateUserSeerrSettings(context.Background(), user.ID, true, &suID)
	user.SeerrEnabled = true
	user.SeerrUserID = &suID

	seerrDB, err := st.UpsertSeerrServer(context.Background(), store.SeerrServerInput{
		JellyfinServerID: jfSrv.ID, Name: "Seerr", URL: seerrSrv.URL,
		APIKey: "seerr-key", Enabled: true, ActionMode: store.SeerrActionModeMP4,
		TVRequestScope: store.SeerrTVScopeSeason, ShowExistingStatus: true, RateLimitPerHour: 1,
	})
	if err != nil {
		t.Fatalf("UpsertSeerrServer: %v", err)
	}

	client := NewClient(seerrSrv.Client())
	tmdbRes := NewTMDBResolver(client, cinemetaSrv.Client(), tmdbSrv.URL, cinemetaSrv.URL)

	// Verified fallback matches 603 (skipping mismatched 111).
	p1, _ := resolver.ParseID("tt0133093")
	id, err := tmdbRes.Resolve(context.Background(), seerrDB, suID, "movie", p1)
	if err != nil || id != 603 {
		t.Fatalf("expected verified fallback 603, got id=%d err=%v", id, err)
	}

	// Mismatched IMDb fails closed!
	pMiss, _ := resolver.ParseID("tt0000001")
	if _, err := tmdbRes.Resolve(context.Background(), seerrDB, suID, "movie", pMiss); !errors.Is(err, ErrTMDBNotFound) {
		t.Fatalf("expected ErrTMDBNotFound on mismatch, got %v", err)
	}

	// TMDb v4 bearer lookup works.
	seerrWithKey := *seerrDB
	seerrWithKey.TMDBAPIKey = "eyJ-fake-v4-token-value-12345"
	p2, _ := resolver.ParseID("tt1234567")
	id, err = tmdbRes.Resolve(context.Background(), &seerrWithKey, suID, "movie", p2)
	if err != nil || id != 603 {
		t.Fatalf("expected TMDb bearer lookup 603, got id=%d err=%v", id, err)
	}

	// Concurrent SubmitRequest triggers EXACTLY ONE POST /api/v1/request and returns same outcome.
	svc := NewService(st, client, tmdbRes, nil)
	var wg sync.WaitGroup
	outcomes := make([]RequestOutcome, 5)
	for i := range outcomes {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			outcomes[idx], _, _ = svc.SubmitRequest(context.Background(), user, jfSrv, "movie", 603, nil)
		}(i)
	}
	wg.Wait()
	if createCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 CreateRequest across 5 concurrent callers, got %d", createCalls.Load())
	}
	for i, o := range outcomes {
		if o != OutcomeRequested {
			t.Fatalf("caller %d expected OutcomeRequested (consistent for split Range reads), got %s", i, o)
		}
	}

	// Second distinct movie exceeds RateLimitPerHour=1.
	movieStatus.Store(MediaStatusUnknown)
	if out, _, err := svc.SubmitRequest(context.Background(), user, jfSrv, "movie", 999, nil); out != OutcomeFailed || err == nil {
		t.Fatalf("expected rate limit failure on second movie, got out=%s err=%v", out, err)
	}
}

func TestSeerrTVPerSeasonAnd4KAvailabilityAndForbidden(t *testing.T) {
	srv := &store.SeerrServer{
		Name:               "Seerr",
		TVRequestScope:     store.SeerrTVScopeSeason,
		ShowExistingStatus: true,
	}
	// Season 1 is PENDING (top-level status=2), Season 2 is unrequested -> Season 2 MUST be requestable!
	detail := &MediaDetail{
		ID:   1396,
		Name: "Breaking Bad",
		MediaInfo: &MediaInfo{
			Status:   MediaStatusPending,
			Status4K: MediaStatusUnknown,
			Seasons: []SeasonInfo{
				{SeasonNumber: 1, Status: MediaStatusPending, Status4K: MediaStatusUnknown},
			},
		},
	}
	s1, s2 := 1, 2
	av1 := evaluateAvailability(srv, detail, "series", 1396, &s1)
	if av1.CanRequest || av1.Status != MediaStatusPending {
		t.Fatalf("season 1 expected Pending / !CanRequest, got %+v", av1)
	}
	av2 := evaluateAvailability(srv, detail, "series", 1396, &s2)
	if !av2.CanRequest || av2.ActionLabel != "Request S02" {
		t.Fatalf("season 2 expected requestable even when S01 is Pending, got %+v", av2)
	}

	// Request4K reads status4k instead of non-4K status.
	srv4K := *srv
	srv4K.Request4K = true
	movieDetail := &MediaDetail{
		ID:    603,
		Title: "The Matrix",
		MediaInfo: &MediaInfo{
			Status:   MediaStatusAvailable,
			Status4K: MediaStatusUnknown,
		},
	}
	av4K := evaluateAvailability(&srv4K, movieDetail, "movie", 603, nil)
	if !av4K.CanRequest {
		t.Fatalf("expected 4K movie requestable when only non-4K is available, got %+v", av4K)
	}

	// 403 Forbidden from Seerr maps to ErrForbidden.
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": "quota exceeded"})
	}))
	defer mock.Close()
	c := NewClient(mock.Client())
	if _, err := c.CreateRequest(context.Background(), mock.URL, "k", 5, CreateRequestInput{MediaType: "movie", MediaID: 603}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden on 403, got %v", err)
	}
}
