package playback

import (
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
	"github.com/pradumnk-mahanta/finrelay/src/store"
)

type recordedEvent struct {
	Path   string
	Report jellyfin.PlaybackReport
}

func newMockPlaybackJF(t *testing.T, revokeToken string) (*httptest.Server, *[]recordedEvent, *sync.Mutex) {
	t.Helper()
	var (
		mu     sync.Mutex
		events []recordedEvent
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if revokeToken != "" && strings.Contains(r.Header.Get("Authorization"), `Token="`+revokeToken+`"`) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/Users/"):
			itemID := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			_ = json.NewEncoder(w).Encode(jellyfin.Item{
				ID: itemID, Name: "Test Movie " + itemID, RunTimeTicks: 1000 * 10_000_000,
				MediaSources: []jellyfin.MediaSource{{ID: "ms1", Size: 10000, RunTimeTicks: 1000 * 10_000_000}},
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/PlaybackInfo"):
			_ = json.NewEncoder(w).Encode(jellyfin.PlaybackInfo{
				PlaySessionID: "ps-1",
				MediaSources:  []jellyfin.MediaSource{{ID: "ms1", Size: 10000, RunTimeTicks: 1000 * 10_000_000}},
			})
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/Sessions/Playing"):
			var rep jellyfin.PlaybackReport
			_ = json.NewDecoder(r.Body).Decode(&rep)
			mu.Lock()
			events = append(events, recordedEvent{Path: r.URL.Path, Report: rep})
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &events, &mu
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool, desc string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", desc)
}

func TestTrackerCoalescesRangesGraceAndSwitch(t *testing.T) {
	mock, events, mu := newMockPlaybackJF(t, "")
	jf := jellyfin.NewClient("test", mock.Client())
	tr := NewTracker(jf, Options{
		ActivationBytes: 1024,
		ActivationDelay: 5 * time.Second,
		Heartbeat:       func() time.Duration { return 40 * time.Millisecond },
		StopGrace:       func() time.Duration { return 120 * time.Millisecond },
		Logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	defer tr.Shutdown(context.Background())

	user := &store.User{
		ID: "u1", DisplayName: "Alice",
		JellyfinUserID: "jf-u1", JellyfinAccessToken: "tok1", JellyfinDeviceID: "dev1",
	}
	srv := &store.JellyfinServer{ID: "s1", URL: mock.URL}

	// Tiny probe below threshold must NOT start playback.
	probe := tr.BeginStream(StreamTarget{User: user, Server: srv, ItemID: "item1", MediaSourceID: "ms1", RangeStart: 0})
	probe.AddBytes(128)
	probe.Close()
	time.Sleep(40 * time.Millisecond)
	mu.Lock()
	if len(*events) != 0 {
		mu.Unlock()
		t.Fatalf("tiny probe should not report playback, got %+v", *events)
	}
	mu.Unlock()

	// Real Range request #1 crosses threshold and activates session.
	h1 := tr.BeginStream(StreamTarget{User: user, Server: srv, ItemID: "item1", MediaSourceID: "ms1", RangeStart: 0})
	h1.AddBytes(2048)

	waitFor(t, time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(*events) >= 1 && (*events)[0].Path == "/Sessions/Playing"
	}, "initial Playing report")

	// Wait for at least one Progress heartbeat.
	waitFor(t, time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, e := range *events {
			if e.Path == "/Sessions/Playing/Progress" {
				return true
			}
		}
		return false
	}, "Progress heartbeat")

	// Close h1 (enters grace window) and quickly reconnect with h2 — must keep ONE session alive.
	h1.Close()
	active := tr.ListActiveSessions()
	if len(active) != 1 || !active[0].InGraceWindow {
		t.Fatalf("expected 1 session in grace window, got %+v", active)
	}
	h2 := tr.BeginStream(StreamTarget{User: user, Server: srv, ItemID: "item1", MediaSourceID: "ms1", RangeStart: 4000})
	h2.AddBytes(1000)
	time.Sleep(160 * time.Millisecond) // longer than grace period, but h2 is open!

	mu.Lock()
	starts, stops := 0, 0
	for _, e := range *events {
		if e.Path == "/Sessions/Playing" {
			starts++
		}
		if e.Path == "/Sessions/Playing/Stopped" {
			stops++
		}
	}
	mu.Unlock()
	if starts != 1 || stops != 0 {
		t.Fatalf("expected coalesced single session (starts=1, stops=0), got starts=%d stops=%d", starts, stops)
	}

	// Switching to a different item immediately stops item1 and starts item2.
	h2.Close()
	h3 := tr.BeginStream(StreamTarget{User: user, Server: srv, ItemID: "item2", MediaSourceID: "ms1", RangeStart: 0})
	h3.AddBytes(2048)

	waitFor(t, time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		var stoppedItem1, startedItem2 bool
		for _, e := range *events {
			if e.Path == "/Sessions/Playing/Stopped" && e.Report.ItemID == "item1" {
				stoppedItem1 = true
			}
			if e.Path == "/Sessions/Playing" && e.Report.ItemID == "item2" {
				startedItem2 = true
			}
		}
		return stoppedItem1 && startedItem2
	}, "item1 Stopped and item2 Playing on switch")

	// Closing h3 lets grace expire and emits Stopped for item2.
	h3.Close()
	waitFor(t, time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, e := range *events {
			if e.Path == "/Sessions/Playing/Stopped" && e.Report.ItemID == "item2" {
				return true
			}
		}
		return false
	}, "item2 Stopped after grace expiry")
}

func TestTrackerShutdownAndUnauthorized(t *testing.T) {
	mock, events, mu := newMockPlaybackJF(t, "revoked")
	jf := jellyfin.NewClient("test", mock.Client())

	var unauthUser string
	var unauthMu sync.Mutex
	tr := NewTracker(jf, Options{
		ActivationBytes: 100,
		Heartbeat:       func() time.Duration { return time.Second },
		StopGrace:       func() time.Duration { return time.Minute },
		OnUnauthorized: func(_ context.Context, userID string) {
			unauthMu.Lock()
			unauthUser = userID
			unauthMu.Unlock()
		},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	srv := &store.JellyfinServer{ID: "s1", URL: mock.URL}
	uOK := &store.User{ID: "u-ok", DisplayName: "OK", JellyfinUserID: "jf-ok", JellyfinAccessToken: "valid", JellyfinDeviceID: "d1"}
	uBad := &store.User{ID: "u-bad", DisplayName: "Bad", JellyfinUserID: "jf-bad", JellyfinAccessToken: "revoked", JellyfinDeviceID: "d2"}

	hBad := tr.BeginStream(StreamTarget{User: uBad, Server: srv, ItemID: "i1", MediaSourceID: "ms1"})
	hBad.AddBytes(512)
	hBad.Close()
	waitFor(t, time.Second, func() bool {
		unauthMu.Lock()
		defer unauthMu.Unlock()
		return unauthUser == "u-bad"
	}, "onUnauthorized callback")

	hOK := tr.BeginStream(StreamTarget{User: uOK, Server: srv, ItemID: "i1", MediaSourceID: "ms1"})
	hOK.AddBytes(512)
	waitFor(t, time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(*events) >= 1
	}, "u-ok Playing")

	// Shutdown must flush Stopped even though stop grace is 1 minute.
	tr.Shutdown(context.Background())
	mu.Lock()
	defer mu.Unlock()
	foundStop := false
	for _, e := range *events {
		if e.Path == "/Sessions/Playing/Stopped" && e.Report.ItemID == "i1" {
			foundStop = true
		}
	}
	if !foundStop {
		t.Fatalf("expected Shutdown to flush Stopped report, got %+v", *events)
	}
}

func TestTrackerTailProbeWatchStateCollisionFastStopAndStopUser(t *testing.T) {
	mock, events, mu := newMockPlaybackJF(t, "")
	jf := jellyfin.NewClient("test", mock.Client())
	tr := NewTracker(jf, Options{
		ActivationBytes: 100,
		Heartbeat:       func() time.Duration { return 5 * time.Second },
		StopGrace:       func() time.Duration { return 30 * time.Second },
		Logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	defer tr.Shutdown(context.Background())

	srv := &store.JellyfinServer{ID: "s1", URL: mock.URL}
	user := &store.User{
		ID: "u-race", DisplayName: "Race",
		JellyfinUserID: "jf-race", JellyfinAccessToken: "tok", JellyfinDeviceID: "d-race",
		DeliveryMode: store.DeliveryModeProxied,
	}

	// 1. Tail probe (>= 90% of totalBytes, < 2 MiB) must NOT jump progress to ~100%.
	h1 := tr.BeginStream(StreamTarget{User: user, Server: srv, ItemID: "i-tail", MediaSourceID: "ms1", RangeStart: 0})
	h1.AddBytes(500)
	waitFor(t, time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(*events) >= 1 && (*events)[0].Path == "/Sessions/Playing"
	}, "i-tail Playing")

	tail := tr.BeginStream(StreamTarget{User: user, Server: srv, ItemID: "i-tail", MediaSourceID: "ms1", RangeStart: 9500})
	tail.AddBytes(200)
	tail.Close()
	snap := tr.ListActiveSessions()
	if len(snap) != 1 || snap[0].ProgressPercent > 50 {
		t.Fatalf("tail probe jumped progress erroneously: %+v", snap)
	}

	// StopUser immediately clears active session and emits Stopped.
	tr.StopUser(context.Background(), user.ID)
	h1.Close()
	if got := tr.ListActiveSessions(); len(got) != 0 {
		t.Fatalf("expected StopUser to clear session, got %+v", got)
	}
	// Calling StopUser when idle is a no-op.
	tr.StopUser(context.Background(), user.ID)

	// 2. watch_state start followed by Proxied stream adopts MediaSourceID without stopping or overwriting position.
	posMs := int64(300_000) // 30% of 1000s
	durMs := int64(1_000_000)
	if err := tr.ReportExternalEvent(context.Background(), ExternalPlaybackEvent{
		EventID: "ws-start-adopt", Event: "start", User: user, Server: srv, ItemID: "i-adopt",
		PositionMs: &posMs, DurationMs: &durMs,
	}); err != nil {
		t.Fatalf("ReportExternalEvent start: %v", err)
	}
	waitFor(t, time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, e := range *events {
			if e.Path == "/Sessions/Playing" && e.Report.ItemID == "i-adopt" {
				return true
			}
		}
		return false
	}, "i-adopt Playing")

	mu.Lock()
	startsBefore := 0
	for _, e := range *events {
		if e.Path == "/Sessions/Playing" && e.Report.ItemID == "i-adopt" {
			startsBefore++
		}
	}
	mu.Unlock()

	hAdopt := tr.BeginStream(StreamTarget{User: user, Server: srv, ItemID: "i-adopt", MediaSourceID: "ms1", RangeStart: 9000})
	hAdopt.AddBytes(500)
	hAdopt.Close()

	active := tr.ListActiveSessions()
	if len(active) != 1 || active[0].MediaSourceID != "ms1" || active[0].Source != "watch_state" {
		t.Fatalf("expected watch_state session to adopt ms1 without collision, got %+v", active)
	}
	if active[0].ProgressPercent < 29 || active[0].ProgressPercent > 35 {
		t.Fatalf("expected exact watch_state progress preserved (~30%%), got %.2f%%", active[0].ProgressPercent)
	}
	mu.Lock()
	startsAfter := 0
	for _, e := range *events {
		if e.Path == "/Sessions/Playing" && e.Report.ItemID == "i-adopt" {
			startsAfter++
		}
	}
	mu.Unlock()
	if startsAfter != startsBefore {
		t.Fatalf("expected no duplicate Playing report on watch_state->proxy adoption (%d vs %d)", startsAfter, startsBefore)
	}

	// 3. Fast start -> stop never sends Stopped before Playing.
	fastUser := &store.User{
		ID: "u-fast", DisplayName: "Fast",
		JellyfinUserID: "jf-fast", JellyfinAccessToken: "tok", JellyfinDeviceID: "d-fast",
	}
	mu.Lock()
	*events = nil
	mu.Unlock()

	_ = tr.ReportExternalEvent(context.Background(), ExternalPlaybackEvent{
		EventID: "fast-start", Event: "start", User: fastUser, Server: srv, ItemID: "i-fast", PositionMs: &posMs, DurationMs: &durMs,
	})
	_ = tr.ReportExternalEvent(context.Background(), ExternalPlaybackEvent{
		EventID: "fast-stop", Event: "stop", User: fastUser, Server: srv, ItemID: "i-fast", PositionMs: &posMs, DurationMs: &durMs,
	})
	time.Sleep(80 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	stopIdx, startIdx := -1, -1
	for i, e := range *events {
		if e.Report.ItemID != "i-fast" {
			continue
		}
		if e.Path == "/Sessions/Playing/Stopped" && stopIdx == -1 {
			stopIdx = i
		}
		if e.Path == "/Sessions/Playing" && startIdx == -1 {
			startIdx = i
		}
	}
	if startIdx != -1 && stopIdx != -1 && stopIdx < startIdx {
		t.Fatalf("Stopped arrived before Playing: %+v", *events)
	}
}
