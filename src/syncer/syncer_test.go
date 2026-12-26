package syncer

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pradumnk-mahanta/finrelay/src/crypto"
	"github.com/pradumnk-mahanta/finrelay/src/jellyfin"
	"github.com/pradumnk-mahanta/finrelay/src/nuvio"
	"github.com/pradumnk-mahanta/finrelay/src/store"
)

type fakeActiveChecker struct {
	mu     sync.Mutex
	active map[string]bool
}

func (f *fakeActiveChecker) IsItemActive(userID, itemID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.active[userID+":"+itemID]
}

func setupSyncTestEnv(t *testing.T, jfHandler, nvHandler http.HandlerFunc, direction store.SyncDirection) (*store.Store, *store.User, *crypto.Cipher, string, *Engine, *fakeActiveChecker) {
	t.Helper()
	jfSrv := httptest.NewServer(jfHandler)
	t.Cleanup(jfSrv.Close)
	nvSrv := httptest.NewServer(nvHandler)
	t.Cleanup(nvSrv.Close)

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "finrelay.db")
	cipher, err := crypto.LoadOrCreateMasterKey("", filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("LoadOrCreateMasterKey: %v", err)
	}
	st, err := store.Open(context.Background(), dbPath, cipher)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	srv, err := st.CreateServer(context.Background(), store.ServerInput{Name: "JF", URL: jfSrv.URL, IsDefault: true})
	if err != nil {
		t.Fatalf("CreateServer: %v", err)
	}
	user, err := st.CreateUser(context.Background(), store.CreateUserInput{
		ServerID:            srv.ID,
		DisplayName:         "Alice",
		JellyfinUsername:    "alice",
		JellyfinUserID:      "jf-alice",
		JellyfinAccessToken: "jf-tok",
		Enabled:             true,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	exp := time.Now().UTC().Add(2 * time.Minute) // inside 5m proactive refresh window
	if _, err := st.UpsertUserSyncConfig(context.Background(), store.UserSyncConfigInput{
		UserID:              user.ID,
		Provider:            store.SyncProviderNuvio,
		Enabled:             true,
		Direction:           direction,
		APIBaseURL:          nvSrv.URL,
		AccountEmail:        "alice@example.com",
		ProfileIndex:        1,
		AccessToken:         "old-access",
		RefreshToken:        "old-refresh",
		TokenExpiresAt:      &exp,
		PollIntervalSeconds: 60,
	}); err != nil {
		t.Fatalf("UpsertUserSyncConfig: %v", err)
	}

	active := &fakeActiveChecker{active: make(map[string]bool)}
	jfClient := jellyfin.NewClient("0.1.0", jfSrv.Client())
	nvClient := nuvio.NewClient(nvSrv.Client())
	eng := NewEngine(st, jfClient, nvClient, Options{
		ActivePlayback: active,
	})
	return st, user, cipher, dbPath, eng, active
}

func TestSyncerBaselineEchoSuppressionThresholdsAndRefreshPersistence(t *testing.T) {
	var (
		mu             sync.Mutex
		refreshCount   atomic.Int32
		jfUpdates      = make(map[string]jellyfin.UserDataUpdate)
		failProgPull   atomic.Bool
		nvWatchedPushed []nuvio.WatchedItem
		nvProgPushed    []nuvio.WatchProgress
	)

	// Stateful mock data so the second pass verifies true echo suppression.
	jfItems := map[string]*jellyfin.Item{
		"jf-m1": {
			ID: "jf-m1", Type: "Movie", ProviderIDs: map[string]string{"Imdb": "tt0133093"},
			RunTimeTicks: 6000 * 10_000_000, UserData: &jellyfin.UserData{Played: false},
		},
		"jf-m2": {
			ID: "jf-m2", Type: "Movie", ProviderIDs: map[string]string{"Imdb": "tt0111161"},
			RunTimeTicks: 6000 * 10_000_000,
			// 20% watched on JF, completely absent from Nuvio -> unknown-title progress push MUST be skipped.
			UserData: &jellyfin.UserData{Played: false, PlaybackPositionTicks: 1200 * 10_000_000},
		},
		"jf-m3": {
			ID: "jf-m3", Type: "Movie", ProviderIDs: map[string]string{"Imdb": "tt0468569"},
			RunTimeTicks: 6000 * 10_000_000,
			UserData:     &jellyfin.UserData{Played: true, LastPlayedDate: "2026-01-01T10:00:00Z"},
		},
		"jf-m4": {
			ID: "jf-m4", Type: "Movie", ProviderIDs: map[string]string{"Imdb": "tt0120737"},
			RunTimeTicks: 6000 * 10_000_000, UserData: &jellyfin.UserData{Played: false},
		},
	}
	nvWatched := []map[string]any{
		{"content_id": "tt0133093", "content_type": "movie", "watched_at": 1700000000000},
		// sport & show-level series must be skipped
		{"content_id": "tt9999999", "content_type": "sport", "watched_at": 1700000000000},
		{"content_id": "tt0903747", "content_type": "series", "watched_at": 1700000000000},
	}
	nvProgress := []map[string]any{
		// 95% complete -> treated as watched!
		{"progress_key": "tt0120737", "content_id": "tt0120737", "content_type": "movie", "position": 5700000, "duration": 6000000, "last_watched": 1700000000000},
		// 2% probe for a separate title -> ignored!
		{"progress_key": "probe", "content_id": "tt0109830", "content_type": "movie", "position": 60000, "duration": 6000000, "last_watched": 1700000000000},
	}

	jfHandler := func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/Sessions/Playing" {
			t.Fatal("syncer must never call /Sessions/Playing")
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/Users/jf-alice/Items" && r.URL.Query().Get("IncludeItemTypes") == "Series":
			_ = json.NewEncoder(w).Encode(jellyfin.ItemsResponse{Items: []jellyfin.Item{}, TotalRecordCount: 0})
		case r.URL.Path == "/Users/jf-alice/Items" && r.URL.Query().Get("IncludeItemTypes") == "Movie,Episode":
			mu.Lock()
			list := make([]jellyfin.Item, 0, len(jfItems))
			for _, it := range jfItems {
				list = append(list, *it)
			}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(jellyfin.ItemsResponse{Items: list, TotalRecordCount: len(list)})
		case r.Method == http.MethodPost && len(r.URL.Path) > len("/Users/jf-alice/Items/"):
			var upd jellyfin.UserDataUpdate
			_ = json.NewDecoder(r.Body).Decode(&upd)
			id := r.URL.Path[len("/Users/jf-alice/Items/"):]
			id = id[:len(id)-len("/UserData")]
			mu.Lock()
			jfUpdates[id] = upd
			if it, ok := jfItems[id]; ok {
				if upd.Played != nil {
					it.UserData.Played = *upd.Played
				}
				if upd.PlaybackPositionTicks != nil {
					it.UserData.PlaybackPositionTicks = *upd.PlaybackPositionTicks
				}
			}
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		}
	}

	nvHandler := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/auth/v1/token":
			refreshCount.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "new-access",
				"refresh_token": "new-refresh",
				"expires_in":    3600,
			})
		case "/rest/v1/rpc/sync_pull_watched_items":
			mu.Lock()
			cp := append([]map[string]any(nil), nvWatched...)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(cp)
		case "/rest/v1/rpc/sync_pull_watch_progress":
			if failProgPull.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			mu.Lock()
			cp := append([]map[string]any(nil), nvProgress...)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(cp)
		case "/rest/v1/rpc/sync_push_watched_items":
			var body struct {
				Items []nuvio.WatchedItem `json:"p_items"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			nvWatchedPushed = append(nvWatchedPushed, body.Items...)
			for _, it := range body.Items {
				nvWatched = append(nvWatched, map[string]any{
					"content_id": it.ContentID, "content_type": it.ContentType, "watched_at": it.WatchedAt,
				})
			}
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case "/rest/v1/rpc/sync_push_watch_progress":
			var body struct {
				Entries []nuvio.WatchProgress `json:"p_entries"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			nvProgPushed = append(nvProgPushed, body.Entries...)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}

	_, user, cipher, dbPath, eng, _ := setupSyncTestEnv(t, jfHandler, nvHandler, store.SyncDirectionBidirectional)

	// Partial read failure aborts cleanly without mutating Jellyfin or state.
	failProgPull.Store(true)
	if sum, err := eng.SyncUserNow(context.Background(), user.ID); err == nil || sum.Status != store.SyncStatusError {
		t.Fatalf("expected error on partial read failure, got sum=%+v err=%v", sum, err)
	}
	if len(jfUpdates) != 0 {
		t.Fatalf("partial read failure must not push updates")
	}
	// Rotated tokens were still persisted before the read failure.
	reopened, err := store.Open(context.Background(), dbPath, cipher)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer reopened.Close()
	reloadedCfg, err := reopened.GetUserSyncConfig(context.Background(), user.ID)
	if err != nil || reloadedCfg.RefreshToken != "new-refresh" || reloadedCfg.AccessToken != "new-access" {
		t.Fatalf("rotated tokens did not persist across reopen: %+v err=%v", reloadedCfg, err)
	}

	// First real sync: baseline merge (m1 & m4 pulled to JF; m3 pushed to Nuvio; m2 progress skipped).
	failProgPull.Store(false)
	sum, err := eng.SyncUserNow(context.Background(), user.ID)
	if err != nil {
		t.Fatalf("SyncUserNow: %v", err)
	}
	if sum.Pulled != 2 || sum.Pushed != 1 || sum.Skipped != 3 {
		t.Fatalf("expected pulled=2 pushed=1 skipped=3 (sport + show + unknown progress m2), got %+v", sum)
	}
	if len(nvProgPushed) != 0 {
		t.Fatalf("unknown-title progress m2 must be skipped, got pushed=%+v", nvProgPushed)
	}
	if jfUpdates["jf-m1"].Played == nil || !*jfUpdates["jf-m1"].Played {
		t.Fatalf("expected jf-m1 marked played")
	}
	if jfUpdates["jf-m4"].Played == nil || !*jfUpdates["jf-m4"].Played {
		t.Fatalf("expected jf-m4 (>=90%%) marked played")
	}
	if refreshCount.Load() != 1 {
		t.Fatalf("expected exactly 1 proactive refresh, got %d", refreshCount.Load())
	}

	// Second run with same states: echo suppression produces 0 pulls and 0 pushes!
	mu.Lock()
	jfUpdates = make(map[string]jellyfin.UserDataUpdate)
	nvWatchedPushed = nil
	nvProgPushed = nil
	mu.Unlock()
	sum2, err := eng.SyncUserNow(context.Background(), user.ID)
	if err != nil {
		t.Fatalf("second SyncUserNow: %v", err)
	}
	if sum2.Pulled != 0 || sum2.Pushed != 0 {
		t.Fatalf("expected echo-suppressed 0 pulled / 0 pushed, got %+v", sum2)
	}
}

func TestSyncerDefersActivePlaybackAndHandlesExpiredTokens(t *testing.T) {
	var jfUpdated atomic.Bool
	var nvStatus atomic.Int32
	nvStatus.Store(http.StatusOK)

	jfHandler := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/Users/jf-alice/Items" && r.URL.Query().Get("IncludeItemTypes") == "Series":
			_ = json.NewEncoder(w).Encode(jellyfin.ItemsResponse{Items: []jellyfin.Item{}, TotalRecordCount: 0})
		case r.URL.Path == "/Users/jf-alice/Items" && r.URL.Query().Get("IncludeItemTypes") == "Movie,Episode":
			_ = json.NewEncoder(w).Encode(jellyfin.ItemsResponse{
				Items: []jellyfin.Item{{
					ID:           "jf-active",
					Type:         "Movie",
					ProviderIDs:  map[string]string{"Imdb": "tt0133093"},
					RunTimeTicks: 6000 * 10_000_000,
					UserData:     &jellyfin.UserData{Played: false},
				}},
				TotalRecordCount: 1,
			})
		case r.Method == http.MethodPost:
			jfUpdated.Store(true)
			w.WriteHeader(http.StatusOK)
		}
	}

	nvHandler := func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/auth/v1/token" {
			if nvStatus.Load() == http.StatusUnauthorized {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]string{"error_code": "refresh_token_already_used"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "tok-ok",
				"refresh_token": "ref-ok",
				"expires_in":    3600,
			})
			return
		}
		if r.URL.Path == "/rest/v1/rpc/sync_pull_watched_items" {
			_ = json.NewEncoder(w).Encode([]map[string]any{})
			return
		}
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"progress_key": "tt0133093", "content_id": "tt0133093", "content_type": "movie", "position": 1800000, "duration": 6000000, "last_watched": 1700000000000},
		})
	}

	st, user, _, _, eng, active := setupSyncTestEnv(t, jfHandler, nvHandler, store.SyncDirectionNuvioToJellyfin)
	active.active[user.ID+":jf-active"] = true

	sum, err := eng.SyncUserNow(context.Background(), user.ID)
	if err != nil {
		t.Fatalf("SyncUserNow: %v", err)
	}
	if jfUpdated.Load() || sum.Skipped == 0 {
		t.Fatalf("expected active item progress deferred, updated=%v sum=%+v", jfUpdated.Load(), sum)
	}

	// Expire refresh token -> marks config expired.
	nvStatus.Store(http.StatusUnauthorized)
	if _, err := eng.EnsureAccessToken(context.Background(), &store.UserSyncConfig{UserID: user.ID}, true); err == nil {
		t.Fatal("expected refresh failure")
	}
	cfg, _ := st.GetUserSyncConfig(context.Background(), user.ID)
	if cfg.AuthStatus != store.AuthStatusExpired {
		t.Fatalf("expected auth_status expired, got %s", cfg.AuthStatus)
	}
}

func TestSyncerOneWayBaselinePreservesTargetHistoryAcrossRuns(t *testing.T) {
	t.Run("nuvio_to_jellyfin preserves pre-existing Jellyfin watched items on Run 2", func(t *testing.T) {
		var mu sync.Mutex
		jfItems := map[string]*jellyfin.Item{
			// Pre-existing Jellyfin watched movie absent from Nuvio -> MUST stay watched!
			"jf-only": {
				ID: "jf-only", Type: "Movie", ProviderIDs: map[string]string{"Imdb": "tt0111161"},
				RunTimeTicks: 6000 * 10_000_000, UserData: &jellyfin.UserData{Played: true, LastPlayedDate: "2026-01-01T00:00:00Z"},
			},
			// Pre-existing Jellyfin watched movie with partial progress on Nuvio -> MUST stay watched!
			"jf-watched-nv-prog": {
				ID: "jf-watched-nv-prog", Type: "Movie", ProviderIDs: map[string]string{"Imdb": "tt0468569"},
				RunTimeTicks: 6000 * 10_000_000, UserData: &jellyfin.UserData{Played: true, LastPlayedDate: "2026-01-02T00:00:00Z"},
			},
			// Unwatched in Jellyfin, watched in Nuvio -> pulled on Run 1, no-op on Run 2.
			"jf-pull": {
				ID: "jf-pull", Type: "Movie", ProviderIDs: map[string]string{"Imdb": "tt0133093"},
				RunTimeTicks: 6000 * 10_000_000, UserData: &jellyfin.UserData{Played: false},
			},
		}
		var jfUpdates []string
		jfHandler := func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Query().Get("IncludeItemTypes") == "Series":
				_ = json.NewEncoder(w).Encode(jellyfin.ItemsResponse{})
			case r.URL.Query().Get("IncludeItemTypes") == "Movie,Episode":
				mu.Lock()
				list := make([]jellyfin.Item, 0, len(jfItems))
				for _, it := range jfItems {
					list = append(list, *it)
				}
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(jellyfin.ItemsResponse{Items: list, TotalRecordCount: len(list)})
			case r.Method == http.MethodPost:
				var upd jellyfin.UserDataUpdate
				_ = json.NewDecoder(r.Body).Decode(&upd)
				id := r.URL.Path[len("/Users/jf-alice/Items/"):]
				id = id[:len(id)-len("/UserData")]
				mu.Lock()
				jfUpdates = append(jfUpdates, id)
				if it, ok := jfItems[id]; ok {
					if upd.Played != nil {
						it.UserData.Played = *upd.Played
					}
					if upd.PlaybackPositionTicks != nil {
						it.UserData.PlaybackPositionTicks = *upd.PlaybackPositionTicks
					}
				}
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
			}
		}
		nvHandler := func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/auth/v1/token":
				_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "a1", "refresh_token": "r1", "expires_in": 3600})
			case "/rest/v1/rpc/sync_pull_watched_items":
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"content_id": "tt0133093", "content_type": "movie", "watched_at": 1700000000000},
				})
			case "/rest/v1/rpc/sync_pull_watch_progress":
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"progress_key": "tt0468569", "content_id": "tt0468569", "content_type": "movie", "position": 1200000, "duration": 6000000, "last_watched": 1700000000000},
				})
			default:
				t.Fatalf("unexpected write to Nuvio in nuvio_to_jellyfin mode: %s", r.URL.Path)
			}
		}

		_, user, _, _, eng, _ := setupSyncTestEnv(t, jfHandler, nvHandler, store.SyncDirectionNuvioToJellyfin)
		sum1, err := eng.SyncUserNow(context.Background(), user.ID)
		if err != nil || sum1.Pulled != 1 || sum1.Pushed != 0 {
			t.Fatalf("run 1: sum=%+v err=%v", sum1, err)
		}
		mu.Lock()
		jfUpdates = nil
		mu.Unlock()

		// Run 2 must NOT unwatch jf-only or overwrite jf-watched-nv-prog!
		sum2, err := eng.SyncUserNow(context.Background(), user.ID)
		if err != nil || sum2.Pulled != 0 || sum2.Pushed != 0 || len(jfUpdates) != 0 {
			t.Fatalf("run 2 must be a no-op, got sum=%+v updates=%v err=%v", sum2, jfUpdates, err)
		}
		if !jfItems["jf-only"].UserData.Played || !jfItems["jf-watched-nv-prog"].UserData.Played {
			t.Fatalf("pre-existing Jellyfin watched items were unwatched!")
		}
	})

	t.Run("jellyfin_to_nuvio preserves pre-existing Nuvio watched items on Run 2", func(t *testing.T) {
		var mu sync.Mutex
		var nvDeleted atomic.Int32
		nvWatched := []map[string]any{
			{"content_id": "tt0111161", "content_type": "movie", "watched_at": 1700000000000},
		}
		jfItems := []jellyfin.Item{
			{
				ID: "jf-unwatched", Type: "Movie", ProviderIDs: map[string]string{"Imdb": "tt0111161"},
				RunTimeTicks: 6000 * 10_000_000, UserData: &jellyfin.UserData{Played: false},
			},
			{
				ID: "jf-watched", Type: "Movie", ProviderIDs: map[string]string{"Imdb": "tt0133093"},
				RunTimeTicks: 6000 * 10_000_000, UserData: &jellyfin.UserData{Played: true, LastPlayedDate: "2026-01-01T00:00:00Z"},
			},
		}
		jfHandler := func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Query().Get("IncludeItemTypes") == "Series":
				_ = json.NewEncoder(w).Encode(jellyfin.ItemsResponse{})
			case r.URL.Query().Get("IncludeItemTypes") == "Movie,Episode":
				_ = json.NewEncoder(w).Encode(jellyfin.ItemsResponse{Items: jfItems, TotalRecordCount: len(jfItems)})
			default:
				t.Fatalf("unexpected write to Jellyfin in jellyfin_to_nuvio mode: %s", r.URL.Path)
			}
		}
		nvHandler := func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/auth/v1/token":
				_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "a1", "refresh_token": "r1", "expires_in": 3600})
			case "/rest/v1/rpc/sync_pull_watched_items":
				mu.Lock()
				cp := append([]map[string]any(nil), nvWatched...)
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(cp)
			case "/rest/v1/rpc/sync_pull_watch_progress":
				_ = json.NewEncoder(w).Encode([]map[string]any{})
			case "/rest/v1/rpc/sync_push_watched_items":
				var body struct {
					Items []nuvio.WatchedItem `json:"p_items"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				mu.Lock()
				for _, it := range body.Items {
					nvWatched = append(nvWatched, map[string]any{"content_id": it.ContentID, "content_type": it.ContentType, "watched_at": it.WatchedAt})
				}
				mu.Unlock()
				w.WriteHeader(http.StatusNoContent)
			case "/rest/v1/rpc/sync_delete_watched_items":
				nvDeleted.Add(1)
				w.WriteHeader(http.StatusNoContent)
			}
		}

		_, user, _, _, eng, _ := setupSyncTestEnv(t, jfHandler, nvHandler, store.SyncDirectionJellyfinToNuvio)
		sum1, err := eng.SyncUserNow(context.Background(), user.ID)
		if err != nil || sum1.Pushed != 1 || sum1.Pulled != 0 {
			t.Fatalf("run 1: sum=%+v err=%v", sum1, err)
		}
		sum2, err := eng.SyncUserNow(context.Background(), user.ID)
		if err != nil || sum2.Pushed != 0 || sum2.Pulled != 0 || nvDeleted.Load() != 0 {
			t.Fatalf("run 2 must preserve Nuvio watched items: sum=%+v deleted=%d err=%v", sum2, nvDeleted.Load(), err)
		}
	})

	t.Run("bidirectional newly added Jellyfin item pulls Nuvio watched instead of deleting it", func(t *testing.T) {
		var mu sync.Mutex
		var nvDeleted atomic.Int32
		jfItems := []jellyfin.Item{
			{
				ID: "jf-existing", Type: "Movie", ProviderIDs: map[string]string{"Imdb": "tt0133093"},
				RunTimeTicks: 6000 * 10_000_000, UserData: &jellyfin.UserData{Played: true, LastPlayedDate: "2026-01-01T00:00:00Z"},
			},
		}
		jfPulledNew := false
		jfHandler := func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Query().Get("IncludeItemTypes") == "Series":
				_ = json.NewEncoder(w).Encode(jellyfin.ItemsResponse{})
			case r.URL.Query().Get("IncludeItemTypes") == "Movie,Episode":
				mu.Lock()
				cp := append([]jellyfin.Item(nil), jfItems...)
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(jellyfin.ItemsResponse{Items: cp, TotalRecordCount: len(cp)})
			case r.Method == http.MethodPost:
				var upd jellyfin.UserDataUpdate
				_ = json.NewDecoder(r.Body).Decode(&upd)
				if upd.Played != nil && *upd.Played {
					mu.Lock()
					jfPulledNew = true
					mu.Unlock()
				}
				w.WriteHeader(http.StatusOK)
			}
		}
		nvHandler := func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/auth/v1/token":
				_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "a1", "refresh_token": "r1", "expires_in": 3600})
			case "/rest/v1/rpc/sync_pull_watched_items":
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"content_id": "tt0133093", "content_type": "movie", "watched_at": 1700000000000},
					{"content_id": "tt0111161", "content_type": "movie", "watched_at": 1700000000000},
				})
			case "/rest/v1/rpc/sync_pull_watch_progress":
				_ = json.NewEncoder(w).Encode([]map[string]any{})
			case "/rest/v1/rpc/sync_delete_watched_items":
				nvDeleted.Add(1)
				w.WriteHeader(http.StatusNoContent)
			default:
				w.WriteHeader(http.StatusNoContent)
			}
		}

		_, user, _, _, eng, _ := setupSyncTestEnv(t, jfHandler, nvHandler, store.SyncDirectionBidirectional)
		if _, err := eng.SyncUserNow(context.Background(), user.ID); err != nil {
			t.Fatalf("run 1: %v", err)
		}
		// Now tt0111161 is added to Jellyfin (unwatched).
		mu.Lock()
		jfItems = append(jfItems, jellyfin.Item{
			ID: "jf-newly-added", Type: "Movie", ProviderIDs: map[string]string{"Imdb": "tt0111161"},
			RunTimeTicks: 6000 * 10_000_000, UserData: &jellyfin.UserData{Played: false},
		})
		mu.Unlock()

		sum2, err := eng.SyncUserNow(context.Background(), user.ID)
		if err != nil || !jfPulledNew || nvDeleted.Load() != 0 || sum2.Pulled != 1 {
			t.Fatalf("expected newly-added JF item to receive Nuvio watched state (pulled=%v deleted=%d sum=%+v err=%v)", jfPulledNew, nvDeleted.Load(), sum2, err)
		}
	})
}

func TestSyncerDefersActiveRewatchAndInvokesJellyfinUnauthorizedHook(t *testing.T) {
	var jf401 atomic.Bool
	var unauthUserID string
	var unauthMu sync.Mutex

	jfSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if jf401.Load() {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Query().Get("IncludeItemTypes") == "Series":
			_ = json.NewEncoder(w).Encode(jellyfin.ItemsResponse{})
		case r.URL.Query().Get("IncludeItemTypes") == "Movie,Episode":
			_ = json.NewEncoder(w).Encode(jellyfin.ItemsResponse{
				Items: []jellyfin.Item{{
					ID: "jf-rewatch", Type: "Movie", ProviderIDs: map[string]string{"Imdb": "tt0133093"},
					RunTimeTicks: 6000 * 10_000_000, UserData: &jellyfin.UserData{Played: true},
				}},
				TotalRecordCount: 1,
			})
		case r.Method == http.MethodPost:
			t.Fatal("active rewatch item must not have UserData overwritten")
		}
	}))
	defer jfSrv.Close()

	nvSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/auth/v1/token":
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "a1", "refresh_token": "r1", "expires_in": 3600})
		case "/rest/v1/rpc/sync_pull_watched_items":
			_ = json.NewEncoder(w).Encode([]map[string]any{})
		case "/rest/v1/rpc/sync_pull_watch_progress":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"progress_key": "tt0133093", "content_id": "tt0133093", "content_type": "movie", "position": 1800000, "duration": 6000000, "last_watched": 1700000000000},
			})
		}
	}))
	defer nvSrv.Close()

	dir := t.TempDir()
	cipher, _ := crypto.LoadOrCreateMasterKey("", filepath.Join(dir, "master.key"))
	st, _ := store.Open(context.Background(), filepath.Join(dir, "finrelay.db"), cipher)
	defer st.Close()

	srv, _ := st.CreateServer(context.Background(), store.ServerInput{Name: "JF", URL: jfSrv.URL, IsDefault: true})
	user, _ := st.CreateUser(context.Background(), store.CreateUserInput{
		ServerID: srv.ID, DisplayName: "Alice", JellyfinUsername: "alice",
		JellyfinUserID: "jf-alice", JellyfinAccessToken: "jf-tok", Enabled: true,
	})
	exp := time.Now().UTC().Add(time.Hour)
	_, _ = st.UpsertUserSyncConfig(context.Background(), store.UserSyncConfigInput{
		UserID: user.ID, Provider: store.SyncProviderNuvio, Enabled: true,
		Direction: store.SyncDirectionNuvioToJellyfin, APIBaseURL: nvSrv.URL,
		AccountEmail: "alice@example.com", ProfileIndex: 1,
		AccessToken: "a1", RefreshToken: "r1", TokenExpiresAt: &exp, PollIntervalSeconds: 60,
	})
	// Seed prior ledger state so steady-state Nuvio progress triggers a JF update if not deferred.
	_ = st.UpsertUserSyncStates(context.Background(), user.ID, []store.UserSyncState{{
		ItemKey: "movie:tt0133093", JellyfinItemID: "jf-rewatch", Played: true, LastSource: store.SyncSourceNuvio, LastUpdatedMs: 1600000000000,
	}})

	active := &fakeActiveChecker{active: map[string]bool{user.ID + ":jf-rewatch": true}}
	eng := NewEngine(st, jellyfin.NewClient("0.1.0", jfSrv.Client()), nuvio.NewClient(nvSrv.Client()), Options{
		ActivePlayback: active,
		OnJellyfinUnauthorized: func(_ context.Context, uid string) {
			unauthMu.Lock()
			unauthUserID = uid
			unauthMu.Unlock()
		},
	})

	sum, err := eng.SyncUserNow(context.Background(), user.ID)
	if err != nil || sum.Skipped == 0 || sum.Pulled != 0 {
		t.Fatalf("expected active rewatch deferred, got sum=%+v err=%v", sum, err)
	}

	// Jellyfin 401 invokes onJFUnauth callback.
	jf401.Store(true)
	if _, err := eng.SyncUserNow(context.Background(), user.ID); err == nil {
		t.Fatal("expected error on Jellyfin 401")
	}
	unauthMu.Lock()
	gotUID := unauthUserID
	unauthMu.Unlock()
	if gotUID != user.ID {
		t.Fatalf("expected OnJellyfinUnauthorized called with %q, got %q", user.ID, gotUID)
	}
}
