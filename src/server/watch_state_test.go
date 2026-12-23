package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pradumnk-mahanta/finrelay/src/jellyfin"
	"github.com/pradumnk-mahanta/finrelay/src/playback"
	"github.com/pradumnk-mahanta/finrelay/src/resolver"
	"github.com/pradumnk-mahanta/finrelay/src/store"
)

func TestWatchStatePushLifecycleDirectAndDedupe(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	type jfEvent struct {
		method string
		path   string
		report jellyfin.PlaybackReport
	}
	var (
		mu       sync.Mutex
		jfEvents []jfEvent
	)

	s3, e7 := 3, 7
	mockJF := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/Items"):
			includeType := r.URL.Query().Get("IncludeItemTypes")
			if includeType == "Series" {
				_ = json.NewEncoder(w).Encode(jellyfin.ItemsResponse{
					TotalRecordCount: 1,
					Items:            []jellyfin.Item{{ID: "jf-bb", Name: "Breaking Bad", ProviderIDs: map[string]string{"Imdb": "tt0903747", "Tvdb": "81189"}}},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(jellyfin.ItemsResponse{TotalRecordCount: 0, Items: []jellyfin.Item{}})
		case r.Method == http.MethodGet && r.URL.Path == "/Shows/jf-bb/Episodes":
			_ = json.NewEncoder(w).Encode(jellyfin.ItemsResponse{
				Items: []jellyfin.Item{{ID: "jf-bb-s3e7", Name: "One Minute", ParentIndexNumber: &s3, IndexNumber: &e7, RunTimeTicks: 2820 * 10_000_000}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/Users/u-direct/Items/jf-bb-s3e7":
			_ = json.NewEncoder(w).Encode(jellyfin.Item{ID: "jf-bb-s3e7", Name: "One Minute", RunTimeTicks: 2820 * 10_000_000})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/PlaybackInfo"):
			_ = json.NewEncoder(w).Encode(jellyfin.PlaybackInfo{PlaySessionID: "ps-direct"})
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/Sessions/Playing"):
			var rep jellyfin.PlaybackReport
			_ = json.NewDecoder(r.Body).Decode(&rep)
			mu.Lock()
			jfEvents = append(jfEvents, jfEvent{method: r.Method, path: r.URL.Path, report: rep})
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case (r.Method == http.MethodPost || r.Method == http.MethodDelete) && strings.Contains(r.URL.Path, "/PlayedItems/"):
			mu.Lock()
			jfEvents = append(jfEvents, jfEvent{method: r.Method, path: r.URL.Path})
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockJF.Close()

	srv, err := st.CreateServer(ctx, store.ServerInput{Name: "JellyFlix", InternalURL: mockJF.URL, IsDefault: true})
	if err != nil {
		t.Fatalf("CreateServer: %v", err)
	}
	user, err := st.CreateUser(ctx, store.CreateUserInput{
		ServerID: srv.ID, DisplayName: "Kutumb", JellyfinUsername: "kutumb",
		JellyfinUserID: "u-direct", JellyfinAccessToken: "direct-tok",
		DeliveryMode: store.DeliveryModeDirect, ShowCatalog: true, EnableSearch: true, EnableSubtitles: true, Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	jfClient := jellyfin.NewClient("0.1.0-test", mockJF.Client())
	res := resolver.New(jfClient, resolver.DefaultCacheTTL)
	tr := playback.NewTracker(jfClient, playback.Options{
		Heartbeat: func() time.Duration { return time.Second },
		StopGrace: func() time.Duration { return 30 * time.Second },
		Logger:    logger,
	})
	defer tr.Shutdown(ctx)

	mux := NewDeliveryMux(st, jfClient, res, tr, nil, logger, "0.1.0-test")

	postEvent := func(path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/"+user.ManifestToken+path, bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, req)
		return rr
	}

	// 1. Start event in Direct Mode using two-id-space (kitsu videoId + shared imdb ids map).
	startBody := `{"id":"ev-start-1","event":"start","scope":"episode","at":1757440000,"metaId":"tt0903747","videoId":"kitsu:42323:7","positionMs":60000,"durationMs":2820000,"season":3,"episode":7,"ids":{"imdb":"tt0903747","tvdb":"81189"}}`
	if rr := postEvent("/watch_state/push/series/kitsu%3A42323%3A7.json", startBody); rr.Code != http.StatusNoContent {
		t.Fatalf("start event = %d, want 204 body=%s", rr.Code, rr.Body.String())
	}

	// Wait for Jellyfin /Sessions/Playing.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(jfEvents)
		mu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Overview snapshot must show the Direct Mode watch_state session.
	active := tr.ListActiveSessions()
	if len(active) != 1 || active[0].DeliveryMode != "direct" || active[0].Source != "watch_state" || active[0].IsPaused || active[0].Title != "One Minute" {
		t.Fatalf("unexpected active direct session: %+v", active)
	}

	// 2. Duplicate start event ID is ignored (idempotent).
	if rr := postEvent("/watch_state/push/series/kitsu%3A42323%3A7.json", startBody); rr.Code != http.StatusNoContent {
		t.Fatalf("duplicate start = %d", rr.Code)
	}

	// 3. Pause event freezes position and marks session paused on Overview + sends Progress IsPaused=true.
	pauseBody := `{"id":"ev-pause-1","event":"pause","scope":"episode","metaId":"tt0903747","videoId":"tt0903747:3:7","positionMs":1410000,"durationMs":2820000,"season":3,"episode":7,"ids":{"imdb":"tt0903747"}}`
	if rr := postEvent("/watch_state/push/series/tt0903747%3A3%3A7.json", pauseBody); rr.Code != http.StatusNoContent {
		t.Fatalf("pause event = %d", rr.Code)
	}
	active = tr.ListActiveSessions()
	if len(active) != 1 || !active[0].IsPaused || active[0].ProgressPercent < 49.5 || active[0].ProgressPercent > 50.5 {
		t.Fatalf("expected paused ~50%% session, got %+v", active)
	}

	// 4. Stop with played=true removes session from Overview, reports Stopped, and marks played in Jellyfin.
	stopBody := `{"id":"ev-stop-1","event":"stop","scope":"episode","metaId":"tt0903747","videoId":"tt0903747:3:7","positionMs":2680000,"durationMs":2820000,"played":true,"season":3,"episode":7,"ids":{"imdb":"tt0903747"}}`
	if rr := postEvent("/watch_state/push/series/tt0903747%3A3%3A7.json", stopBody); rr.Code != http.StatusNoContent {
		t.Fatalf("stop event = %d", rr.Code)
	}
	if got := tr.ListActiveSessions(); len(got) != 0 {
		t.Fatalf("expected 0 active sessions after stop, got %+v", got)
	}

	// 5. Explicit played / unplayed marks.
	if rr := postEvent("/watch_state/push/series/tt0903747%3A3%3A7.json", `{"id":"ev-played-1","event":"played","scope":"episode","season":3,"episode":7,"ids":{"imdb":"tt0903747"}}`); rr.Code != http.StatusNoContent {
		t.Fatalf("played mark = %d", rr.Code)
	}
	if rr := postEvent("/watch_state/push/series/tt0903747%3A3%3A7.json", `{"id":"ev-unplayed-1","event":"unplayed","scope":"episode","season":3,"episode":7,"ids":{"imdb":"tt0903747"}}`); rr.Code != http.StatusNoContent {
		t.Fatalf("unplayed mark = %d", rr.Code)
	}

	// 6. Unknown non-Jellyfin item returns 204 so AIOStreams doesn't retry for 24h; bad JSON returns 400.
	if rr := postEvent("/watch_state/push/movie/tt9999999.json", `{"id":"ev-miss","event":"start","scope":"movie","ids":{"imdb":"tt9999999"}}`); rr.Code != http.StatusNoContent {
		t.Fatalf("non-JF item = %d, want 204", rr.Code)
	}
	if rr := postEvent("/watch_state/push/movie/tt0133093.json", `{not-json`); rr.Code != http.StatusBadRequest {
		t.Fatalf("malformed JSON = %d, want 400", rr.Code)
	}

	mu.Lock()
	defer mu.Unlock()
	var sawStart, sawPause, sawStop, sawMarkPlayed, sawUnplayed bool
	for _, ev := range jfEvents {
		switch {
		case ev.path == "/Sessions/Playing":
			sawStart = true
		case ev.path == "/Sessions/Playing/Progress" && ev.report.IsPaused:
			sawPause = true
		case ev.path == "/Sessions/Playing/Stopped":
			sawStop = true
		case ev.method == http.MethodPost && ev.path == "/Users/u-direct/PlayedItems/jf-bb-s3e7":
			sawMarkPlayed = true
		case ev.method == http.MethodDelete && ev.path == "/Users/u-direct/PlayedItems/jf-bb-s3e7":
			sawUnplayed = true
		}
	}
	if !sawStart || !sawPause || !sawStop || !sawMarkPlayed || !sawUnplayed {
		t.Fatalf("missing expected JF events: start=%v pause=%v stop=%v played=%v unplayed=%v all=%+v",
			sawStart, sawPause, sawStop, sawMarkPlayed, sawUnplayed, jfEvents)
	}
}
