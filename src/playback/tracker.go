package playback

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/pradumnk-mahanta/finrelay/src/jellyfin"
	"github.com/pradumnk-mahanta/finrelay/src/store"
)

const (
	DefaultActivationBytes = 256 * 1024 // 256 KiB skips small player header/moov probes
	DefaultActivationDelay = 2 * time.Second
	DefaultHeartbeat       = 10 * time.Second
	DefaultStopGrace       = 30 * time.Second
	minOffsetUpdateBytes   = 64 * 1024
	tailProbeFraction      = 0.90
	tailProbeMaxBytes      = 2 * 1024 * 1024
	maxDedupeEntries       = 2048
	dedupeTTL              = 24 * time.Hour
	externalSessionMaxIdle = 4 * time.Hour
	ticksPerMillisecond    = 10_000
)

// Options tunes playback activation, heartbeat, and grace-window timings.
type Options struct {
	ActivationBytes int64
	ActivationDelay time.Duration
	Heartbeat       func() time.Duration
	StopGrace       func() time.Duration
	OnUnauthorized  func(ctx context.Context, userID string)
	Logger          *slog.Logger
	Now             func() time.Time
}

// StreamTarget identifies a single proxied video stream being consumed by a user.
type StreamTarget struct {
	User          *store.User
	Server        *store.JellyfinServer
	ItemID        string
	MediaSourceID string
	RangeStart    int64
}

// ActiveSessionSnapshot is a secret-free view of an active playback session for the Admin UI.
type ActiveSessionSnapshot struct {
	UserID            string    `json:"user_id"`
	DisplayName       string    `json:"display_name"`
	ItemID            string    `json:"item_id"`
	Title             string    `json:"title"`
	MediaSourceID     string    `json:"media_source_id"`
	DeliveryMode      string    `json:"delivery_mode"`
	Source            string    `json:"source"`
	PositionTicks     int64     `json:"position_ticks"`
	RunTimeTicks      int64     `json:"runtime_ticks"`
	ProgressPercent   float64   `json:"progress_percent"`
	StartedAt         time.Time `json:"started_at"`
	ElapsedSeconds    int64     `json:"elapsed_seconds"`
	ActiveConnections int       `json:"active_connections"`
	InGraceWindow     bool      `json:"in_grace_window"`
	IsPaused          bool      `json:"is_paused"`
}

// ExternalPlaybackEvent carries an AIOStreams watch_state v2 transition (start, pause, stop).
type ExternalPlaybackEvent struct {
	EventID    string
	Event      string // "start", "pause", "stop"
	User       *store.User
	Server     *store.JellyfinServer
	ItemID     string
	PositionMs *int64
	DurationMs *int64
	Played     bool
}

// Tracker coordinates proxied and watch_state playback sessions per user, coalescing concurrent
// Range requests and external transitions into a single Jellyfin Playing / Progress / Stopped lifecycle.
type Tracker struct {
	jf              *jellyfin.Client
	activationBytes int64
	activationDelay time.Duration
	heartbeatFn     func() time.Duration
	stopGraceFn     func() time.Duration
	onUnauthorized  func(ctx context.Context, userID string)
	logger          *slog.Logger
	nowFn           func() time.Time

	mu          sync.Mutex
	sessions    map[string]*session  // keyed by userID (one active session per user)
	seenEvents  map[string]time.Time // keyed by userID + "\x00" + eventID for idempotency
	closed      bool
	wg          sync.WaitGroup
	rootCtx     context.Context
	cancelRoot  context.CancelFunc
}

type session struct {
	userID           string
	displayName      string
	serverURL        string
	deliveryMode     string
	creds            jellyfin.Creds
	itemID           string
	mediaSourceID    string
	title            string
	playSessionID    string
	totalBytes       int64
	runTimeTicks     int64
	externallyDriven bool
	isPaused         bool
	lastEventAt      time.Time

	startedAt     time.Time
	lastProgress  time.Time
	lastPosTicks  int64
	bytesSent     int64
	activeConns   int
	pendingConns  int
	activated      bool
	stopped        bool
	startAttempted bool
	startDone      chan struct{}
	startDoneOnce  sync.Once
	stopGraceEnd   time.Time
	graceTimer     *time.Timer
	heartbeatStop  chan struct{}
	startOnce      sync.Once
}

func (s *session) markStartDone() {
	if s.startDone == nil {
		return
	}
	s.startDoneOnce.Do(func() {
		close(s.startDone)
	})
}

// NewTracker constructs a playback session coordinator.
func NewTracker(jf *jellyfin.Client, opts Options) *Tracker {
	if opts.ActivationBytes <= 0 {
		opts.ActivationBytes = DefaultActivationBytes
	}
	if opts.ActivationDelay <= 0 {
		opts.ActivationDelay = DefaultActivationDelay
	}
	if opts.Heartbeat == nil {
		opts.Heartbeat = func() time.Duration { return DefaultHeartbeat }
	}
	if opts.StopGrace == nil {
		opts.StopGrace = func() time.Duration { return DefaultStopGrace }
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}

	rootCtx, cancel := context.WithCancel(context.Background())
	return &Tracker{
		jf:              jf,
		activationBytes: opts.ActivationBytes,
		activationDelay: opts.ActivationDelay,
		heartbeatFn:     opts.Heartbeat,
		stopGraceFn:     opts.StopGrace,
		onUnauthorized:  opts.OnUnauthorized,
		logger:          opts.Logger,
		nowFn:           opts.Now,
		sessions:        make(map[string]*session),
		seenEvents:      make(map[string]time.Time),
		rootCtx:         rootCtx,
		cancelRoot:      cancel,
	}
}

// ClaimEventID records a watch_state idempotency ID scoped per user.
// Returns false if the event ID was already processed within dedupeTTL.
func (t *Tracker) ClaimEventID(userID, eventID string) bool {
	if eventID == "" {
		return true
	}
	key := userID + "\x00" + eventID
	now := t.nowFn()
	t.mu.Lock()
	defer t.mu.Unlock()

	if exp, exists := t.seenEvents[key]; exists && now.Before(exp) {
		return false
	}
	if len(t.seenEvents) >= maxDedupeEntries {
		for k, exp := range t.seenEvents {
			if !now.Before(exp) {
				delete(t.seenEvents, k)
			}
		}
		if len(t.seenEvents) >= maxDedupeEntries {
			clear(t.seenEvents)
		}
	}
	t.seenEvents[key] = now.Add(dedupeTTL)
	return true
}

// ReleaseEventID removes a previously claimed idempotency key so a transient 5xx failure
// can be cleanly retried by AIOStreams.
func (t *Tracker) ReleaseEventID(userID, eventID string) {
	if eventID == "" {
		return
	}
	key := userID + "\x00" + eventID
	t.mu.Lock()
	delete(t.seenEvents, key)
	t.mu.Unlock()
}

// ReportExternalEvent handles AIOStreams watch_state v2 playback transitions (start, pause, stop)
// for both Direct and Proxied delivery modes. When a Proxied session is already active for the same
// item, it upgrades that session in place with exact player timestamps to avoid double-reporting Playing.
func (t *Tracker) ReportExternalEvent(ctx context.Context, ev ExternalPlaybackEvent) error {
	now := t.nowFn()
	creds := jellyfin.Creds{
		UserID:      ev.User.JellyfinUserID,
		AccessToken: ev.User.JellyfinAccessToken,
		DeviceID:    ev.User.JellyfinDeviceID,
		DeviceName:  "FinRelay",
	}

	switch ev.Event {
	case "start", "pause":
		paused := ev.Event == "pause"
		var (
			needStart  bool
			prevToStop *session
			targetSess *session
		)

		t.mu.Lock()
		if t.closed {
			t.mu.Unlock()
			return nil
		}

		cur := t.sessions[ev.User.ID]
		if cur != nil && !cur.stopped && cur.itemID == ev.ItemID {
			targetSess = cur
			if cur.graceTimer != nil {
				cur.graceTimer.Stop()
				cur.graceTimer = nil
				cur.stopGraceEnd = time.Time{}
			}
			targetSess.creds = creds
			targetSess.serverURL = ev.Server.URL
			targetSess.deliveryMode = string(ev.User.DeliveryMode)
			targetSess.externallyDriven = true
			targetSess.isPaused = paused
			targetSess.lastEventAt = now
			if ev.DurationMs != nil && *ev.DurationMs > 0 {
				targetSess.runTimeTicks = *ev.DurationMs * ticksPerMillisecond
			}
			if ev.PositionMs != nil && *ev.PositionMs >= 0 {
				targetSess.lastPosTicks = clampTicks(*ev.PositionMs*ticksPerMillisecond, targetSess.runTimeTicks)
				targetSess.lastProgress = now
			}
			if !targetSess.activated {
				targetSess.activated = true
				targetSess.startedAt = now
				needStart = true
			}
		} else {
			if cur != nil && !cur.stopped {
				if cur.activated {
					prevToStop = cur
				}
				cur.stopped = true
				if cur.graceTimer != nil {
					cur.graceTimer.Stop()
					cur.graceTimer = nil
				}
				closeHeartbeatLocked(cur)
			}
			var runTicks, posTicks int64
			if ev.DurationMs != nil && *ev.DurationMs > 0 {
				runTicks = *ev.DurationMs * ticksPerMillisecond
			}
			if ev.PositionMs != nil && *ev.PositionMs >= 0 {
				posTicks = clampTicks(*ev.PositionMs*ticksPerMillisecond, runTicks)
			}
			targetSess = &session{
				userID:           ev.User.ID,
				displayName:      ev.User.DisplayName,
				serverURL:        ev.Server.URL,
				deliveryMode:     string(ev.User.DeliveryMode),
				creds:            creds,
				itemID:           ev.ItemID,
				title:            ev.ItemID,
				runTimeTicks:     runTicks,
				externallyDriven: true,
				isPaused:         paused,
				lastEventAt:      now,
				startedAt:        now,
				lastProgress:     now,
				lastPosTicks:     posTicks,
				activated:        true,
				startDone:        make(chan struct{}),
				heartbeatStop:    make(chan struct{}),
			}
			t.sessions[ev.User.ID] = targetSess
			needStart = true
		}
		t.mu.Unlock()

		if prevToStop != nil {
			t.sendStop(ctx, prevToStop, false)
		}
		if needStart {
			targetSess.startOnce.Do(func() {
				t.wg.Add(1)
				go func() {
					defer t.wg.Done()
					t.activateAndLoop(targetSess)
				}()
			})
			return nil
		}
		// Existing session updated in place: wait for any in-flight start, then push Progress.
		t.waitForStart(ctx, targetSess)
		serverURL, targetCreds := t.sessionTarget(targetSess)
		prog := t.snapshotReport(targetSess)
		if err := t.jf.ReportPlaybackProgress(ctx, serverURL, targetCreds, prog); err != nil {
			if errors.Is(err, jellyfin.ErrUnauthorized) {
				t.handleUnauthorized(ctx, targetSess)
				return err
			}
			return err
		}
		return nil

	case "stop":
		var stoppedSess *session
		t.mu.Lock()
		cur := t.sessions[ev.User.ID]
		if cur != nil && !cur.stopped && cur.itemID == ev.ItemID {
			stoppedSess = cur
			cur.stopped = true
			if cur.graceTimer != nil {
				cur.graceTimer.Stop()
				cur.graceTimer = nil
			}
			closeHeartbeatLocked(cur)
			if ev.DurationMs != nil && *ev.DurationMs > 0 {
				cur.runTimeTicks = *ev.DurationMs * ticksPerMillisecond
			}
			if ev.PositionMs != nil && *ev.PositionMs >= 0 {
				cur.lastPosTicks = clampTicks(*ev.PositionMs*ticksPerMillisecond, cur.runTimeTicks)
				cur.lastProgress = now
			}
			cur.isPaused = true
			delete(t.sessions, ev.User.ID)
		}
		t.mu.Unlock()

		var posTicks int64
		var playSessionID, mediaSourceID string
		if stoppedSess != nil {
			stopCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			t.waitForStart(stopCtx, stoppedSess)
			cancel()
			rep := t.snapshotReport(stoppedSess)
			posTicks = rep.PositionTicks
			playSessionID = rep.PlaySessionID
			mediaSourceID = rep.MediaSourceID
		} else if ev.PositionMs != nil && *ev.PositionMs >= 0 {
			posTicks = *ev.PositionMs * ticksPerMillisecond
			if ev.DurationMs != nil && *ev.DurationMs > 0 {
				posTicks = clampTicks(posTicks, *ev.DurationMs*ticksPerMillisecond)
			}
		}

		stopErr := t.jf.ReportPlaybackStopped(ctx, ev.Server.URL, creds, jellyfin.PlaybackReport{
			ItemID:        ev.ItemID,
			MediaSourceID: mediaSourceID,
			PlaySessionID: playSessionID,
			PlayMethod:    "DirectStream",
			CanSeek:       true,
			PositionTicks: posTicks,
			IsPaused:      true,
		})
		if errors.Is(stopErr, jellyfin.ErrUnauthorized) {
			if t.onUnauthorized != nil {
				t.onUnauthorized(ctx, ev.User.ID)
			}
			return stopErr
		}
		if stopErr != nil {
			t.logger.Warn("report watch_state stop failed", "user_id", ev.User.ID, "item_id", ev.ItemID, "error", stopErr)
		} else {
			t.logger.Info("playback session stopped", "user_id", ev.User.ID, "item_id", ev.ItemID, "source", "watch_state", "position_ticks", posTicks)
		}

		if ev.Played {
			if err := t.jf.MarkItemPlayed(ctx, ev.Server.URL, creds, ev.ItemID); err != nil {
				if errors.Is(err, jellyfin.ErrUnauthorized) && t.onUnauthorized != nil {
					t.onUnauthorized(ctx, ev.User.ID)
				}
				return err
			}
		}
		return stopErr

	default:
		return nil
	}
}

func clampTicks(pos, maxTicks int64) int64 {
	if pos < 0 {
		return 0
	}
	if maxTicks > 0 && pos > maxTicks {
		return maxTicks
	}
	return pos
}

// Handle represents a single active HTTP GET stream request attached to a user's session.
type Handle struct {
	tracker    *Tracker
	sess       *session
	rangeStart int64
	openedAt   time.Time
	bytesRead  int64
	closed     bool
	mu         sync.Mutex
}

// BeginStream attaches a proxied GET video stream request. It does NOT report Playing until
// the request transfers ActivationBytes or remains open for ActivationDelay.
func (t *Tracker) BeginStream(target StreamTarget) *Handle {
	now := t.nowFn()
	creds := jellyfin.Creds{
		UserID:      target.User.JellyfinUserID,
		AccessToken: target.User.JellyfinAccessToken,
		DeviceID:    target.User.JellyfinDeviceID,
		DeviceName:  "FinRelay",
	}

	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return &Handle{}
	}

	existing := t.sessions[target.User.ID]
	var sess *session
	if existing != nil && !existing.stopped &&
		existing.itemID == target.ItemID &&
		(existing.mediaSourceID == target.MediaSourceID || existing.mediaSourceID == "") {
		sess = existing
		if sess.mediaSourceID == "" {
			sess.mediaSourceID = target.MediaSourceID
		}
		sess.creds = creds
		sess.serverURL = target.Server.URL
		if sess.graceTimer != nil {
			sess.graceTimer.Stop()
			sess.graceTimer = nil
			sess.stopGraceEnd = time.Time{}
		}
		if sess.activated {
			sess.activeConns++
		} else {
			sess.pendingConns++
		}
	} else {
		sess = &session{
			userID:        target.User.ID,
			displayName:   target.User.DisplayName,
			serverURL:     target.Server.URL,
			deliveryMode:  string(target.User.DeliveryMode),
			creds:         creds,
			itemID:        target.ItemID,
			mediaSourceID: target.MediaSourceID,
			title:         target.ItemID,
			startedAt:     now,
			lastProgress:  now,
			lastEventAt:   now,
			pendingConns:  1,
			startDone:     make(chan struct{}),
			heartbeatStop: make(chan struct{}),
		}
		// Keep previous activated session alive only until this new request actually activates
		// (so a tiny probe for another title won't prematurely stop real playback!).
		if existing == nil || !existing.activated {
			t.sessions[target.User.ID] = sess
		}
	}
	t.mu.Unlock()

	return &Handle{
		tracker:    t,
		sess:       sess,
		rangeStart: max(0, target.RangeStart),
		openedAt:   now,
	}
}

// AddBytes records bytes copied to the client for this HTTP request and activates the session
// once the threshold (bytes or sustained duration) is crossed.
func (h *Handle) AddBytes(n int64) {
	if h == nil || h.tracker == nil || h.sess == nil || n <= 0 {
		return
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.bytesRead += n
	totalRead := h.bytesRead
	rangeStart := h.rangeStart
	elapsed := h.tracker.nowFn().Sub(h.openedAt)
	h.mu.Unlock()

	shouldActivate := totalRead >= h.tracker.activationBytes || elapsed >= h.tracker.activationDelay
	h.tracker.recordProgress(h.sess, rangeStart, rangeStart+totalRead, totalRead, shouldActivate)
}

// Close detaches this HTTP request from its playback session and starts the grace-window timer
// when no active connections remain.
func (h *Handle) Close() {
	if h == nil || h.tracker == nil || h.sess == nil {
		return
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	h.mu.Unlock()

	h.tracker.detach(h.sess)
}

func (t *Tracker) recordProgress(sess *session, rangeStart, endByte, reqBytes int64, activate bool) {
	var (
		needStart  bool
		prevToStop *session
	)

	t.mu.Lock()
	if t.closed || sess.stopped {
		t.mu.Unlock()
		return
	}

	isTailProbe := sess.totalBytes > 0 &&
		rangeStart >= int64(float64(sess.totalBytes)*tailProbeFraction) &&
		reqBytes < tailProbeMaxBytes

	if activate && !sess.activated && !isTailProbe {
		sess.activated = true
		if sess.pendingConns > 0 {
			sess.pendingConns--
		}
		sess.activeConns++
		sess.startedAt = t.nowFn()
		sess.lastProgress = sess.startedAt
		needStart = true

		if cur := t.sessions[sess.userID]; cur != nil && cur != sess {
			prevToStop = cur
			cur.stopped = true
			if cur.graceTimer != nil {
				cur.graceTimer.Stop()
				cur.graceTimer = nil
			}
			closeHeartbeatLocked(cur)
		}
		t.sessions[sess.userID] = sess
	}

	minOffset := min(int64(minOffsetUpdateBytes), t.activationBytes)
	if sess.activated && reqBytes >= minOffset {
		sess.bytesSent += reqBytes
		// Never overwrite exact watch_state timestamps or jump to ~100% on EOF container probes.
		if !sess.externallyDriven && !isTailProbe && sess.totalBytes > 0 && sess.runTimeTicks > 0 {
			now := t.nowFn()
			pos := int64(float64(endByte) / float64(sess.totalBytes) * float64(sess.runTimeTicks))
			if pos < 0 {
				pos = 0
			}
			if pos > sess.runTimeTicks {
				pos = sess.runTimeTicks
			}
			sess.lastPosTicks = pos
			sess.lastProgress = now
		}
	}
	t.mu.Unlock()

	if prevToStop != nil {
		t.sendStop(t.rootCtx, prevToStop, false)
	}
	if needStart {
		sess.startOnce.Do(func() {
			t.wg.Add(1)
			go func() {
				defer t.wg.Done()
				t.activateAndLoop(sess)
			}()
		})
	}
}

func (t *Tracker) detach(sess *session) {
	t.mu.Lock()
	if t.closed || sess.stopped {
		t.mu.Unlock()
		return
	}

	if !sess.activated {
		if sess.pendingConns > 0 {
			sess.pendingConns--
		}
		if sess.pendingConns == 0 && t.sessions[sess.userID] == sess {
			delete(t.sessions, sess.userID)
		}
		t.mu.Unlock()
		return
	}

	if sess.activeConns > 0 {
		sess.activeConns--
	}
	if sess.activeConns > 0 {
		t.mu.Unlock()
		return
	}
	// When AIOStreams watch_state is driving this session, do not kill it on proxy socket churn.
	if sess.externallyDriven {
		t.mu.Unlock()
		return
	}

	grace := t.stopGraceFn()
	if grace <= 0 {
		sess.stopped = true
		closeHeartbeatLocked(sess)
		if t.sessions[sess.userID] == sess {
			delete(t.sessions, sess.userID)
		}
		t.mu.Unlock()
		t.sendStop(t.rootCtx, sess, false)
		return
	}

	sess.stopGraceEnd = t.nowFn().Add(grace)
	if sess.graceTimer != nil {
		sess.graceTimer.Stop()
	}
	sess.graceTimer = time.AfterFunc(grace, func() {
		t.expireGrace(sess)
	})
	t.mu.Unlock()
}

func (t *Tracker) expireGrace(sess *session) {
	t.mu.Lock()
	if t.closed || sess.stopped || sess.activeConns > 0 {
		t.mu.Unlock()
		return
	}
	sess.stopped = true
	sess.graceTimer = nil
	closeHeartbeatLocked(sess)
	if t.sessions[sess.userID] == sess {
		delete(t.sessions, sess.userID)
	}
	t.mu.Unlock()

	t.sendStop(t.rootCtx, sess, false)
}

func (t *Tracker) activateAndLoop(sess *session) {
	defer sess.markStartDone()

	ctx := t.rootCtx
	if ctx.Err() != nil {
		return
	}

	t.mu.Lock()
	if sess.stopped {
		t.mu.Unlock()
		return
	}
	serverURL, creds := sess.serverURL, sess.creds
	t.mu.Unlock()

	// Fetch title, duration, file size, and PlaySessionId using the user's own Jellyfin credentials.
	if item, err := t.jf.GetItem(ctx, serverURL, creds, sess.itemID); err == nil {
		t.mu.Lock()
		if item.Name != "" {
			sess.title = item.Name
		}
		if item.RunTimeTicks > 0 {
			sess.runTimeTicks = item.RunTimeTicks
		}
		applyMediaSourceMetaLocked(sess, item.MediaSources)
		t.mu.Unlock()
	} else if errors.Is(err, jellyfin.ErrUnauthorized) {
		t.handleUnauthorized(ctx, sess)
		return
	}

	serverURL, creds = t.sessionTarget(sess)
	if info, err := t.jf.GetPlaybackInfo(ctx, serverURL, creds, sess.itemID); err == nil {
		t.mu.Lock()
		sess.playSessionID = info.PlaySessionID
		applyMediaSourceMetaLocked(sess, info.MediaSources)
		t.mu.Unlock()
	} else if errors.Is(err, jellyfin.ErrUnauthorized) {
		t.handleUnauthorized(ctx, sess)
		return
	}

	t.mu.Lock()
	if sess.stopped || ctx.Err() != nil {
		t.mu.Unlock()
		return
	}
	sess.startAttempted = true
	serverURL, creds = sess.serverURL, sess.creds
	t.mu.Unlock()

	report := t.snapshotReport(sess)
	t.logger.Info("playback session started", "user_id", sess.userID, "item_id", sess.itemID, "media_source_id", report.MediaSourceID)
	if err := t.jf.ReportPlaybackStart(ctx, serverURL, creds, report); err != nil {
		sess.markStartDone()
		if errors.Is(err, jellyfin.ErrUnauthorized) {
			t.handleUnauthorized(ctx, sess)
			return
		}
		if ctx.Err() == nil {
			t.logger.Warn("report playback start failed", "user_id", sess.userID, "item_id", sess.itemID, "error", err)
		}
	} else {
		sess.markStartDone()
	}

	t.mu.Lock()
	alreadyStopped := sess.stopped
	t.mu.Unlock()
	if alreadyStopped {
		return
	}

	for {
		interval := t.heartbeatFn()
		if interval <= 0 {
			interval = DefaultHeartbeat
		}
		timer := time.NewTimer(interval)
		select {
		case <-sess.heartbeatStop:
			timer.Stop()
			return
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			t.mu.Lock()
			stopped := sess.stopped
			extIdleExpired := sess.externallyDriven && !sess.lastEventAt.IsZero() && t.nowFn().Sub(sess.lastEventAt) > externalSessionMaxIdle
			if extIdleExpired && !stopped {
				sess.stopped = true
				closeHeartbeatLocked(sess)
				if t.sessions[sess.userID] == sess {
					delete(t.sessions, sess.userID)
				}
			}
			serverURL, creds := sess.serverURL, sess.creds
			t.mu.Unlock()
			if stopped {
				return
			}
			if extIdleExpired {
				t.sendStop(ctx, sess, false)
				return
			}
			prog := t.snapshotReport(sess)
			if err := t.jf.ReportPlaybackProgress(ctx, serverURL, creds, prog); err != nil {
				if errors.Is(err, jellyfin.ErrUnauthorized) {
					t.handleUnauthorized(ctx, sess)
					return
				}
				if ctx.Err() == nil {
					t.logger.Warn("report playback progress failed", "user_id", sess.userID, "item_id", sess.itemID, "error", err)
				}
			}
		}
	}
}

func applyMediaSourceMetaLocked(sess *session, sources []jellyfin.MediaSource) {
	if len(sources) == 0 {
		return
	}
	if sess.mediaSourceID == "" {
		// Only infer metadata when there is a single unambiguous source.
		if len(sources) == 1 {
			if sources[0].Size > 0 {
				sess.totalBytes = sources[0].Size
			}
			if sources[0].RunTimeTicks > 0 {
				sess.runTimeTicks = sources[0].RunTimeTicks
			}
		}
		return
	}
	for _, ms := range sources {
		if ms.ID == sess.mediaSourceID {
			if ms.Size > 0 {
				sess.totalBytes = ms.Size
			}
			if ms.RunTimeTicks > 0 {
				sess.runTimeTicks = ms.RunTimeTicks
			}
			return
		}
	}
}

func (t *Tracker) waitForStart(ctx context.Context, sess *session) {
	if sess == nil || sess.startDone == nil {
		return
	}
	select {
	case <-sess.startDone:
	case <-ctx.Done():
	}
}

func (t *Tracker) handleUnauthorized(ctx context.Context, sess *session) {
	t.mu.Lock()
	sess.stopped = true
	if sess.graceTimer != nil {
		sess.graceTimer.Stop()
		sess.graceTimer = nil
	}
	closeHeartbeatLocked(sess)
	if t.sessions[sess.userID] == sess {
		delete(t.sessions, sess.userID)
	}
	t.mu.Unlock()

	if t.onUnauthorized != nil {
		t.onUnauthorized(ctx, sess.userID)
	}
}

func (t *Tracker) sendStop(ctx context.Context, sess *session, force bool) {
	stopCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	t.waitForStart(stopCtx, sess)

	t.mu.Lock()
	attempted := sess.startAttempted
	serverURL, creds := sess.serverURL, sess.creds
	t.mu.Unlock()
	if !attempted && !force {
		return
	}

	report := t.snapshotReport(sess)
	if err := t.jf.ReportPlaybackStopped(stopCtx, serverURL, creds, report); err != nil {
		if errors.Is(err, jellyfin.ErrUnauthorized) && t.onUnauthorized != nil {
			t.onUnauthorized(stopCtx, sess.userID)
			return
		}
		t.logger.Warn("report playback stopped failed", "user_id", sess.userID, "item_id", sess.itemID, "error", err)
		return
	}
	t.logger.Info("playback session stopped", "user_id", sess.userID, "item_id", sess.itemID, "position_ticks", report.PositionTicks)
}

// IsItemActive reports whether userID currently has an active, non-stopped playback session
// (proxied or watch_state) for itemID so background syncers defer overwriting resume ticks.
func (t *Tracker) IsItemActive(userID, itemID string) bool {
	if t == nil || userID == "" || itemID == "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	cur := t.sessions[userID]
	return cur != nil && !cur.stopped && cur.activated && cur.itemID == itemID
}

// StopUser immediately stops any active playback session belonging to userID (used on user
// deletion, disabling, or Proxied manifest token rotation). Safe to call when no session is active.
func (t *Tracker) StopUser(ctx context.Context, userID string) {
	t.mu.Lock()
	cur := t.sessions[userID]
	if cur == nil || cur.stopped {
		t.mu.Unlock()
		return
	}
	cur.stopped = true
	if cur.graceTimer != nil {
		cur.graceTimer.Stop()
		cur.graceTimer = nil
	}
	closeHeartbeatLocked(cur)
	delete(t.sessions, userID)
	activated := cur.activated
	t.mu.Unlock()

	if activated {
		t.sendStop(ctx, cur, false)
	}
}

func (t *Tracker) sessionTarget(sess *session) (string, jellyfin.Creds) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return sess.serverURL, sess.creds
}

func (t *Tracker) snapshotReport(sess *session) jellyfin.PlaybackReport {
	now := t.nowFn()
	t.mu.Lock()
	defer t.mu.Unlock()
	pos := estimatedPositionLocked(sess, now)
	paused := sess.activeConns == 0
	if sess.externallyDriven {
		paused = sess.isPaused
	}
	return jellyfin.PlaybackReport{
		ItemID:        sess.itemID,
		MediaSourceID: sess.mediaSourceID,
		PlaySessionID: sess.playSessionID,
		PlayMethod:    "DirectStream",
		CanSeek:       true,
		PositionTicks: pos,
		IsPaused:      paused,
	}
}

func estimatedPositionLocked(sess *session, now time.Time) int64 {
	pos := sess.lastPosTicks
	advancing := sess.activeConns > 0
	if sess.externallyDriven {
		advancing = !sess.isPaused
	}
	if advancing && !sess.lastProgress.IsZero() && now.After(sess.lastProgress) {
		pos += now.Sub(sess.lastProgress).Nanoseconds() / 100 // 1 tick = 100ns
	}
	if pos < 0 {
		pos = 0
	}
	if sess.runTimeTicks > 0 && pos > sess.runTimeTicks {
		pos = sess.runTimeTicks
	}
	return pos
}

func closeHeartbeatLocked(sess *session) {
	if sess.heartbeatStop == nil {
		return
	}
	select {
	case <-sess.heartbeatStop:
	default:
		close(sess.heartbeatStop)
	}
}

// ListActiveSessions returns snapshots of all activated playback sessions (for the Admin UI).
func (t *Tracker) ListActiveSessions() []ActiveSessionSnapshot {
	now := t.nowFn()
	t.mu.Lock()
	defer t.mu.Unlock()

	out := make([]ActiveSessionSnapshot, 0, len(t.sessions))
	for _, sess := range t.sessions {
		if !sess.activated || sess.stopped {
			continue
		}
		pos := estimatedPositionLocked(sess, now)
		pct := 0.0
		if sess.runTimeTicks > 0 {
			pct = float64(pos) / float64(sess.runTimeTicks) * 100.0
			if pct > 100 {
				pct = 100
			}
		}
		elapsed := int64(now.Sub(sess.startedAt).Seconds())
		if elapsed < 0 {
			elapsed = 0
		}
		mode := sess.deliveryMode
		if mode == "" {
			mode = string(store.DeliveryModeProxied)
		}
		source := "proxy"
		isPaused := sess.activeConns == 0
		if sess.externallyDriven {
			source = "watch_state"
			isPaused = sess.isPaused
		}
		out = append(out, ActiveSessionSnapshot{
			UserID:            sess.userID,
			DisplayName:       sess.displayName,
			ItemID:            sess.itemID,
			Title:             sess.title,
			MediaSourceID:     sess.mediaSourceID,
			DeliveryMode:      mode,
			Source:            source,
			PositionTicks:     pos,
			RunTimeTicks:      sess.runTimeTicks,
			ProgressPercent:   pct,
			StartedAt:         sess.startedAt,
			ElapsedSeconds:    elapsed,
			ActiveConnections: sess.activeConns,
			InGraceWindow:     !sess.externallyDriven && sess.activeConns == 0 && !sess.stopGraceEnd.IsZero(),
			IsPaused:          isPaused,
		})
	}

	sort.Slice(out, func(i, j int) bool {
		return out[i].StartedAt.Before(out[j].StartedAt)
	})
	return out
}

// Shutdown flushes Stopped notifications for all active sessions and stops background goroutines.
func (t *Tracker) Shutdown(ctx context.Context) {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return
	}
	t.closed = true
	var toStop []*session
	for id, sess := range t.sessions {
		if sess.graceTimer != nil {
			sess.graceTimer.Stop()
			sess.graceTimer = nil
		}
		closeHeartbeatLocked(sess)
		if sess.activated && !sess.stopped {
			sess.stopped = true
			toStop = append(toStop, sess)
		}
		delete(t.sessions, id)
	}
	t.mu.Unlock()

	t.cancelRoot()

	done := make(chan struct{})
	go func() {
		t.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}

	for _, sess := range toStop {
		t.sendStop(ctx, sess, false)
	}
}
