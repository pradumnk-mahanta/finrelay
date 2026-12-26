package syncer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pradumnk-mahanta/finrelay/src/jellyfin"
	"github.com/pradumnk-mahanta/finrelay/src/nuvio"
	"github.com/pradumnk-mahanta/finrelay/src/store"
)

const (
	ticksPerMillisecond   = 10_000
	refreshSafetyWindow   = 5 * time.Minute
	watchedThresholdRatio = 0.90
	minProgressRatio      = 0.05
	minProgressMs         = int64(30_000)
	positionEchoTolerance = int64(5_000)
	schedulerTick         = time.Second
	maxBackoff            = 30 * time.Minute
)

var bareIMDbRe = regexp.MustCompile(`^tt\d{5,12}$`)

// ActivePlaybackChecker reports whether a user currently has an active playback session
// (proxied or watch_state) for a Jellyfin item so background syncs defer overwriting ticks.
type ActivePlaybackChecker interface {
	IsItemActive(userID, jellyfinItemID string) bool
}

// Options configures the watch-state sync engine.
type Options struct {
	ActivePlayback         ActivePlaybackChecker
	OnJellyfinUnauthorized func(ctx context.Context, userID string)
	Logger                 *slog.Logger
	Now                    func() time.Time
	TickInterval           time.Duration
}

// Summary reports counts and status from one per-user reconciliation pass.
type Summary struct {
	Status  store.SyncStatus `json:"status"`
	Pulled  int              `json:"pulled"`
	Pushed  int              `json:"pushed"`
	Skipped int              `json:"skipped"`
	Error   string           `json:"error,omitempty"`
}

// Engine schedules and executes per-user watch-state sync between Nuvio and Jellyfin.
// It never calls Jellyfin /Sessions/Playing — only persisted UserData updates.
type Engine struct {
	st             *store.Store
	jf             *jellyfin.Client
	nv             *nuvio.Client
	activePlayback ActivePlaybackChecker
	onJFUnauth     func(ctx context.Context, userID string)
	logger         *slog.Logger
	now            func() time.Time
	tickInterval   time.Duration

	mu          sync.Mutex
	userLocks   map[string]*sync.Mutex
	tokenLocks  map[string]*sync.Mutex
	inFlight    map[string]bool
	sched       map[string]schedState
	started     bool
	stopped     bool
	stopCh      chan struct{}
	cancelRoot  context.CancelFunc
	rootCtx     context.Context
	wg          sync.WaitGroup
}

type schedState struct {
	nextRun  time.Time
	failures int
}

// NewEngine constructs a watch-state sync engine.
func NewEngine(st *store.Store, jf *jellyfin.Client, nv *nuvio.Client, opts Options) *Engine {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.TickInterval <= 0 {
		opts.TickInterval = schedulerTick
	}
	if nv == nil {
		nv = nuvio.NewClient(nil)
	}
	rootCtx, cancel := context.WithCancel(context.Background())
	return &Engine{
		st:             st,
		jf:             jf,
		nv:             nv,
		activePlayback: opts.ActivePlayback,
		onJFUnauth:     opts.OnJellyfinUnauthorized,
		logger:         opts.Logger,
		now:            opts.Now,
		tickInterval:   opts.TickInterval,
		userLocks:      make(map[string]*sync.Mutex),
		tokenLocks:     make(map[string]*sync.Mutex),
		inFlight:       make(map[string]bool),
		sched:          make(map[string]schedState),
		stopCh:         make(chan struct{}),
		rootCtx:        rootCtx,
		cancelRoot:     cancel,
	}
}

// Start launches the background polling loop. Safe to call once.
func (e *Engine) Start() {
	e.mu.Lock()
	if e.started || e.stopped {
		e.mu.Unlock()
		return
	}
	e.started = true
	e.mu.Unlock()

	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		e.loop()
	}()
}

// Stop cancels all running sync passes and waits for background goroutines to exit.
func (e *Engine) Stop() {
	e.mu.Lock()
	if e.stopped {
		e.mu.Unlock()
		return
	}
	e.stopped = true
	close(e.stopCh)
	e.mu.Unlock()

	e.cancelRoot()
	e.wg.Wait()
}

// NotifyConfigChanged clears any scheduled backoff for userID so updates take effect promptly.
func (e *Engine) NotifyConfigChanged(userID string) {
	e.mu.Lock()
	delete(e.sched, userID)
	e.mu.Unlock()
}

func (e *Engine) loop() {
	ticker := time.NewTicker(e.tickInterval)
	defer ticker.Stop()

	for {
		select {
		case <-e.stopCh:
			return
		case <-ticker.C:
			e.dispatchDue()
		}
	}
}

func (e *Engine) dispatchDue() {
	if e.rootCtx.Err() != nil {
		return
	}
	configs, err := e.st.ListEnabledSyncConfigs(e.rootCtx)
	if err != nil {
		if e.rootCtx.Err() == nil {
			e.logger.Warn("syncer list enabled configs failed", "error", err)
		}
		return
	}
	now := e.now()
	for _, cfg := range configs {
		if cfg.AuthStatus != store.AuthStatusActive || cfg.RefreshToken == "" {
			continue
		}
		e.mu.Lock()
		if e.stopped || e.inFlight[cfg.UserID] {
			e.mu.Unlock()
			continue
		}
		st, exists := e.sched[cfg.UserID]
		if exists && now.Before(st.nextRun) {
			e.mu.Unlock()
			continue
		}
		e.inFlight[cfg.UserID] = true
		e.mu.Unlock()

		uid := cfg.UserID
		interval := time.Duration(cfg.PollIntervalSeconds) * time.Second
		if interval <= 0 {
			interval = time.Duration(store.DefaultSyncPollSeconds) * time.Second
		}
		e.wg.Add(1)
		go func() {
			defer e.wg.Done()
			defer func() {
				e.mu.Lock()
				delete(e.inFlight, uid)
				e.mu.Unlock()
			}()
			sum, err := e.SyncUserNow(e.rootCtx, uid)
			e.mu.Lock()
			cur := e.sched[uid]
			if err != nil || sum.Status == store.SyncStatusError {
				cur.failures++
				backoff := expBackoff(interval, cur.failures)
				cur.nextRun = e.now().Add(backoff)
			} else {
				cur.failures = 0
				jitter := time.Duration(rand.Int64N(max(1, int64(interval/10))))
				cur.nextRun = e.now().Add(interval + jitter)
			}
			e.sched[uid] = cur
			e.mu.Unlock()
		}()
	}
}

func expBackoff(base time.Duration, failures int) time.Duration {
	if base <= 0 {
		base = time.Minute
	}
	mult := 1
	for i := 1; i < failures && mult < 32; i++ {
		mult *= 2
	}
	d := base * time.Duration(mult)
	if d > maxBackoff {
		return maxBackoff
	}
	return d
}

func (e *Engine) lockFor(m map[string]*sync.Mutex, userID string) *sync.Mutex {
	e.mu.Lock()
	defer e.mu.Unlock()
	l, ok := m[userID]
	if !ok {
		l = &sync.Mutex{}
		m[userID] = l
	}
	return l
}

// EnsureAccessToken returns a valid Nuvio access token, proactively refreshing single-use
// rotating refresh tokens inside a per-user mutex and persisting the rotated pair before unlock.
func (e *Engine) EnsureAccessToken(ctx context.Context, cfg *store.UserSyncConfig, forceRefresh bool) (string, error) {
	tokMu := e.lockFor(e.tokenLocks, cfg.UserID)
	tokMu.Lock()
	defer tokMu.Unlock()

	latest, err := e.st.GetUserSyncConfig(ctx, cfg.UserID)
	if err != nil {
		return "", err
	}
	now := e.now().UTC()
	needsRefresh := forceRefresh ||
		latest.AccessToken == "" ||
		latest.TokenExpiresAt == nil ||
		!now.Before(latest.TokenExpiresAt.Add(-refreshSafetyWindow))

	if !needsRefresh {
		cfg.AccessToken = latest.AccessToken
		cfg.RefreshToken = latest.RefreshToken
		cfg.TokenExpiresAt = latest.TokenExpiresAt
		return latest.AccessToken, nil
	}

	if latest.RefreshToken == "" {
		_ = e.st.UpdateUserSyncAuthStatus(ctx, cfg.UserID, store.AuthStatusExpired)
		return "", nuvio.ErrUnauthorized
	}

	res, err := e.nv.Refresh(ctx, latest.APIBaseURL, latest.AnonKey, latest.RefreshToken)
	if err != nil {
		if errors.Is(err, nuvio.ErrRefreshTokenUsed) || errors.Is(err, nuvio.ErrUnauthorized) {
			if serr := e.st.UpdateUserSyncAuthStatus(ctx, cfg.UserID, store.AuthStatusExpired); serr != nil {
				e.logger.Warn("mark sync auth expired", "user_id", cfg.UserID, "error", serr)
			}
		}
		return "", err
	}

	if err := e.st.UpdateUserSyncTokens(ctx, cfg.UserID, res.AccessToken, res.RefreshToken, &res.ExpiresAt, store.AuthStatusActive); err != nil {
		return "", fmt.Errorf("persist rotated nuvio tokens: %w", err)
	}
	cfg.AccessToken = res.AccessToken
	cfg.RefreshToken = res.RefreshToken
	cfg.TokenExpiresAt = &res.ExpiresAt
	cfg.AuthStatus = store.AuthStatusActive
	return res.AccessToken, nil
}

// SyncUserNow runs one non-overlapping watch-state reconciliation pass for userID.
func (e *Engine) SyncUserNow(ctx context.Context, userID string) (Summary, error) {
	uMu := e.lockFor(e.userLocks, userID)
	uMu.Lock()
	defer uMu.Unlock()

	now := e.now().UTC()
	recordErr := func(err error) (Summary, error) {
		msg := sanitizeSyncError(err)
		if uerr := e.st.UpdateUserSyncResult(ctx, userID, store.SyncStatusError, msg, 0, 0, 0, now); uerr != nil && !errors.Is(uerr, store.ErrNotFound) {
			e.logger.Warn("persist sync error result", "user_id", userID, "error", uerr)
		}
		return Summary{Status: store.SyncStatusError, Error: msg}, err
	}

	cfg, err := e.st.GetUserSyncConfig(ctx, userID)
	if err != nil {
		return Summary{Status: store.SyncStatusError, Error: sanitizeSyncError(err)}, err
	}
	if cfg.AuthStatus == store.AuthStatusExpired {
		return Summary{Status: store.SyncStatusError, Error: "nuvio authentication expired"}, nuvio.ErrUnauthorized
	}

	user, err := e.st.GetUser(ctx, userID)
	if err != nil {
		return recordErr(err)
	}
	if !user.Enabled {
		return Summary{Status: store.SyncStatusError, Error: "user disabled"}, errors.New("user disabled")
	}
	if user.AuthStatus == store.AuthStatusExpired {
		return recordErr(jellyfin.ErrUnauthorized)
	}
	srv, err := e.st.GetServer(ctx, user.ServerID)
	if err != nil {
		return recordErr(err)
	}

	accessToken, err := e.EnsureAccessToken(ctx, cfg, false)
	if err != nil {
		return recordErr(err)
	}

	// Pull ALL Nuvio data first (abort cleanly on any error — partial-read safety).
	nvWatched, nvProgress, err := e.pullAllNuvio(ctx, cfg, accessToken)
	if errors.Is(err, nuvio.ErrUnauthorized) {
		accessToken, err = e.EnsureAccessToken(ctx, cfg, true)
		if err != nil {
			return recordErr(err)
		}
		nvWatched, nvProgress, err = e.pullAllNuvio(ctx, cfg, accessToken)
	}
	if err != nil {
		return recordErr(err)
	}

	// Pull ALL Jellyfin watch state next (abort cleanly on any error).
	jfCreds := jellyfin.Creds{
		UserID:      user.JellyfinUserID,
		AccessToken: user.JellyfinAccessToken,
		DeviceID:    user.JellyfinDeviceID,
		DeviceName:  "FinRelay",
	}
	jfItems, seriesProviders, err := e.jf.GetUserWatchState(ctx, srv.URL, jfCreds)
	if err != nil {
		if errors.Is(err, jellyfin.ErrUnauthorized) && e.onJFUnauth != nil {
			e.onJFUnauth(ctx, user.ID)
		}
		return recordErr(err)
	}

	prevStates, err := e.st.ListUserSyncStates(ctx, userID)
	if err != nil {
		return recordErr(err)
	}

	plan := buildReconcilePlan(cfg.Direction, prevStates, nvWatched, nvProgress, jfItems, seriesProviders, now.UnixMilli())

	var (
		pulled  int
		pushed  int
		skipped = plan.skipped
		partial bool
		lastErr string
	)

	// Keep track of ledger states to persist.
	nextStates := plan.baselineUpdates

	// Apply Nuvio -> Jellyfin updates.
	for _, op := range plan.jfUpdates {
		if e.activePlayback != nil && e.activePlayback.IsItemActive(userID, op.jfItemID) {
			// Defer all UserData mutations while a live playback session is active on Jellyfin.
			skipped++
			continue
		}
		err := e.jf.UpdateItemUserData(ctx, srv.URL, jfCreds, op.jfItemID, op.update)
		if err != nil {
			if errors.Is(err, jellyfin.ErrUnauthorized) {
				if e.onJFUnauth != nil {
					e.onJFUnauth(ctx, user.ID)
				}
				return recordErr(err)
			}
			partial = true
			lastErr = sanitizeSyncError(err)
			e.logger.Warn("syncer update jellyfin userdata failed", "user_id", userID, "item_id", op.jfItemID, "error", err)
			continue
		}
		pulled++
		nextStates[op.state.ItemKey] = op.state
	}

	// Apply Jellyfin -> Nuvio watched upserts.
	if len(plan.nvWatchedPush) > 0 {
		if err := e.nv.PushWatchedItems(ctx, cfg.APIBaseURL, cfg.AnonKey, accessToken, cfg.ProfileIndex, plan.nvWatchedPush); err != nil {
			if errors.Is(err, nuvio.ErrUnauthorized) {
				_ = e.st.UpdateUserSyncAuthStatus(ctx, userID, store.AuthStatusExpired)
				return recordErr(err)
			}
			partial = true
			lastErr = sanitizeSyncError(err)
			e.logger.Warn("syncer push nuvio watched failed", "user_id", userID, "error", err)
		} else {
			pushed += len(plan.nvWatchedPush)
			for _, st := range plan.nvWatchedStates {
				nextStates[st.ItemKey] = st
			}
		}
	}

	// Apply Jellyfin -> Nuvio watched deletes (only on explicit steady-state unwatch transitions).
	if len(plan.nvWatchedDelete) > 0 {
		if err := e.nv.DeleteWatchedItems(ctx, cfg.APIBaseURL, cfg.AnonKey, accessToken, cfg.ProfileIndex, plan.nvWatchedDelete); err != nil {
			if errors.Is(err, nuvio.ErrUnauthorized) {
				_ = e.st.UpdateUserSyncAuthStatus(ctx, userID, store.AuthStatusExpired)
				return recordErr(err)
			}
			partial = true
			lastErr = sanitizeSyncError(err)
			e.logger.Warn("syncer delete nuvio watched failed", "user_id", userID, "error", err)
		} else {
			pushed += len(plan.nvWatchedDelete)
			for _, st := range plan.nvUnwatchStates {
				nextStates[st.ItemKey] = st
			}
		}
	}

	// Apply Jellyfin -> Nuvio progress upserts.
	if len(plan.nvProgressPush) > 0 {
		if err := e.nv.PushWatchProgress(ctx, cfg.APIBaseURL, cfg.AnonKey, accessToken, cfg.ProfileIndex, plan.nvProgressPush); err != nil {
			if errors.Is(err, nuvio.ErrUnauthorized) {
				_ = e.st.UpdateUserSyncAuthStatus(ctx, userID, store.AuthStatusExpired)
				return recordErr(err)
			}
			partial = true
			lastErr = sanitizeSyncError(err)
			e.logger.Warn("syncer push nuvio progress failed", "user_id", userID, "error", err)
		} else {
			pushed += len(plan.nvProgressPush)
			for _, st := range plan.nvProgressStates {
				nextStates[st.ItemKey] = st
			}
		}
	}

	// Clear completed progress entries on Nuvio by progress_key.
	for _, key := range plan.nvProgressDelete {
		if err := e.nv.DeleteWatchProgress(ctx, cfg.APIBaseURL, cfg.AnonKey, accessToken, cfg.ProfileIndex, key); err != nil {
			if errors.Is(err, nuvio.ErrUnauthorized) {
				_ = e.st.UpdateUserSyncAuthStatus(ctx, userID, store.AuthStatusExpired)
				return recordErr(err)
			}
			partial = true
			lastErr = sanitizeSyncError(err)
			e.logger.Warn("syncer delete nuvio progress failed", "user_id", userID, "error", err)
		}
	}

	if len(nextStates) > 0 {
		batch := make([]store.UserSyncState, 0, len(nextStates))
		for _, st := range nextStates {
			batch = append(batch, st)
		}
		if err := e.st.UpsertUserSyncStates(ctx, userID, batch); err != nil {
			return recordErr(err)
		}
	}

	status := store.SyncStatusOK
	if partial {
		status = store.SyncStatusPartial
	}
	if err := e.st.UpdateUserSyncResult(ctx, userID, status, lastErr, pulled, pushed, skipped, now); err != nil {
		e.logger.Warn("persist sync result", "user_id", userID, "error", err)
	}
	return Summary{
		Status:  status,
		Pulled:  pulled,
		Pushed:  pushed,
		Skipped: skipped,
		Error:   lastErr,
	}, nil
}

func (e *Engine) pullAllNuvio(ctx context.Context, cfg *store.UserSyncConfig, accessToken string) ([]nuvio.WatchedItem, []nuvio.WatchProgress, error) {
	watched, err := e.nv.PullWatchedItems(ctx, cfg.APIBaseURL, cfg.AnonKey, accessToken, cfg.ProfileIndex)
	if err != nil {
		return nil, nil, err
	}
	progress, err := e.nv.PullWatchProgress(ctx, cfg.APIBaseURL, cfg.AnonKey, accessToken, cfg.ProfileIndex, nuvio.DefaultProgressLimit)
	if err != nil {
		return nil, nil, err
	}
	return watched, progress, nil
}

type itemState struct {
	itemKey     string
	imdbID      string
	contentType string // "movie" or "series"
	season      *int
	episode     *int
	jfItemID    string
	played      bool
	positionMs  int64
	durationMs  int64
	updatedMs   int64
	progressKey string
}

type jfUpdateOp struct {
	jfItemID string
	update   jellyfin.UserDataUpdate
	state    store.UserSyncState
}

type reconcilePlan struct {
	baselineUpdates  map[string]store.UserSyncState
	jfUpdates        []jfUpdateOp
	nvWatchedPush    []nuvio.WatchedItem
	nvWatchedStates  []store.UserSyncState
	nvWatchedDelete  []nuvio.WatchedKey
	nvUnwatchStates  []store.UserSyncState
	nvProgressPush   []nuvio.WatchProgress
	nvProgressStates []store.UserSyncState
	nvProgressDelete []string
	skipped          int
}

func buildReconcilePlan(
	direction store.SyncDirection,
	prev map[string]store.UserSyncState,
	nvWatched []nuvio.WatchedItem,
	nvProgress []nuvio.WatchProgress,
	jfItems []jellyfin.Item,
	seriesProviders map[string]map[string]string,
	nowMs int64,
) reconcilePlan {
	plan := reconcilePlan{
		baselineUpdates: make(map[string]store.UserSyncState),
	}
	isBaseline := len(prev) == 0
	allowPull := direction == store.SyncDirectionNuvioToJellyfin || direction == store.SyncDirectionBidirectional
	allowPush := direction == store.SyncDirectionJellyfinToNuvio || direction == store.SyncDirectionBidirectional

	nvMap := make(map[string]*itemState)
	nvKnownTitles := make(map[string]bool)

	for _, w := range nvWatched {
		key, imdb, ctype, ok := parseIMDbKey(w.ContentType, w.ContentID, w.Season, w.Episode)
		if !ok {
			plan.skipped++
			continue
		}
		nvKnownTitles[imdb] = true
		nvMap[key] = &itemState{
			itemKey:     key,
			imdbID:      imdb,
			contentType: ctype,
			season:      copyIntPtr(w.Season),
			episode:     copyIntPtr(w.Episode),
			played:      true,
			positionMs:  0,
			updatedMs:   w.WatchedAt,
		}
	}

	for _, p := range nvProgress {
		key, imdb, ctype, ok := parseIMDbKey(p.ContentType, p.ContentID, p.Season, p.Episode)
		if !ok {
			plan.skipped++
			continue
		}
		nvKnownTitles[imdb] = true
		played, posMs := normalizeProgress(false, p.Position, p.Duration)
		cur, exists := nvMap[key]
		if !exists {
			cur = &itemState{
				itemKey:     key,
				imdbID:      imdb,
				contentType: ctype,
				season:      copyIntPtr(p.Season),
				episode:     copyIntPtr(p.Episode),
			}
			nvMap[key] = cur
		}
		if p.ProgressKey != "" {
			cur.progressKey = p.ProgressKey
		}
		if p.Duration > 0 {
			cur.durationMs = p.Duration
		}
		if played {
			cur.played = true
			cur.positionMs = 0
			if p.LastWatched > cur.updatedMs {
				cur.updatedMs = p.LastWatched
			}
		} else if !cur.played && posMs > 0 {
			cur.positionMs = posMs
			if p.LastWatched > cur.updatedMs {
				cur.updatedMs = p.LastWatched
			}
		}
	}

	jfMap := make(map[string]*itemState)
	for _, item := range jfItems {
		key, imdb, ctype, season, episode, ok := jellyfinItemKey(item, seriesProviders)
		if !ok {
			plan.skipped++
			continue
		}
		var played bool
		var posMs, durMs, updatedMs int64
		if item.RunTimeTicks > 0 {
			durMs = item.RunTimeTicks / ticksPerMillisecond
		}
		if item.UserData != nil {
			played = item.UserData.Played
			posMs = item.UserData.PlaybackPositionTicks / ticksPerMillisecond
			updatedMs = parseJellyfinDateMs(item.UserData.LastPlayedDate)
		}
		played, posMs = normalizeProgress(played, posMs, durMs)
		jfMap[key] = &itemState{
			itemKey:     key,
			imdbID:      imdb,
			contentType: ctype,
			season:      season,
			episode:     episode,
			jfItemID:    item.ID,
			played:      played,
			positionMs:  posMs,
			durationMs:  durMs,
			updatedMs:   updatedMs,
		}
	}

	allKeys := make(map[string]struct{}, len(nvMap)+len(jfMap)+len(prev))
	for k := range nvMap {
		allKeys[k] = struct{}{}
	}
	for k := range jfMap {
		allKeys[k] = struct{}{}
	}
	for k := range prev {
		allKeys[k] = struct{}{}
	}

	for key := range allKeys {
		nv, hasNV := nvMap[key]
		jf, hasJF := jfMap[key]
		pr, hasPrev := prev[key]

		if !hasNV && !hasJF {
			continue
		}
		// Only rows that have some non-empty watch/progress state or prior ledger entry matter.
		nvActive := hasNV && (nv.played || nv.positionMs > 0)
		jfActive := hasJF && (jf.played || jf.positionMs > 0)
		if !nvActive && !jfActive && !hasPrev {
			continue
		}

		// First-run baseline: non-destructive merge.
		// In one-way modes, only ledger items held by the authoritative source side so
		// pre-existing target-only watched history is never mistaken for a deletion on Run #2.
		if isBaseline {
			jfItemID := ""
			if hasJF {
				jfItemID = jf.jfItemID
			}
			progKey := ""
			if hasNV {
				progKey = nv.progressKey
			}
			if allowPull && !allowPush {
				if !nvActive {
					continue
				}
				if hasJF {
					if jf.played && !nv.played {
						// Preserve Jellyfin's watched status while recording Nuvio's state so Run #2 is a no-op.
						plan.baselineUpdates[key] = toLedgerState(key, jfItemID, nv, progKey, store.SyncSourceBaseline, nowMs)
					} else if !statesClose(nv, jf) {
						plan.jfUpdates = append(plan.jfUpdates, makeJFUpdate(jf, nv, progKey, store.SyncSourceNuvio, nowMs))
					} else {
						plan.baselineUpdates[key] = toLedgerState(key, jfItemID, nv, progKey, store.SyncSourceBaseline, nowMs)
					}
				} else {
					plan.baselineUpdates[key] = toLedgerState(key, "", nv, progKey, store.SyncSourceBaseline, nowMs)
				}
				continue
			}
			if allowPush && !allowPull {
				if !jfActive {
					continue
				}
				if nvActive && nv.played && !jf.played {
					// Preserve Nuvio's watched status while recording Jellyfin's state so Run #2 is a no-op.
					plan.baselineUpdates[key] = toLedgerState(key, jfItemID, jf, progKey, store.SyncSourceBaseline, nowMs)
				} else if nvActive && statesClose(nv, jf) {
					plan.baselineUpdates[key] = toLedgerState(key, jfItemID, jf, progKey, store.SyncSourceBaseline, nowMs)
				} else if jf.played {
					plan.nvWatchedPush = append(plan.nvWatchedPush, toNuvioWatched(jf, nowMs))
					if progKey != "" {
						plan.nvProgressDelete = append(plan.nvProgressDelete, progKey)
					}
					plan.nvWatchedStates = append(plan.nvWatchedStates, toLedgerState(key, jfItemID, jf, "", store.SyncSourceJellyfin, nowMs))
				} else if nvKnownTitles[jf.imdbID] {
					plan.nvProgressPush = append(plan.nvProgressPush, toNuvioProgress(jf, progKey, nowMs))
					plan.nvProgressStates = append(plan.nvProgressStates, toLedgerState(key, jfItemID, jf, progKey, store.SyncSourceJellyfin, nowMs))
				} else {
					plan.skipped++
					plan.baselineUpdates[key] = toLedgerState(key, jfItemID, jf, "", store.SyncSourceJellyfin, nowMs)
				}
				continue
			}

			// Bidirectional baseline: union of watched, newest wins for progress.
			if nvActive && !jfActive {
				if hasJF {
					plan.jfUpdates = append(plan.jfUpdates, makeJFUpdate(jf, nv, progKey, store.SyncSourceNuvio, nowMs))
				} else {
					plan.baselineUpdates[key] = toLedgerState(key, "", nv, progKey, store.SyncSourceBaseline, nowMs)
				}
				continue
			}
			if jfActive && !nvActive {
				if jf.played {
					plan.nvWatchedPush = append(plan.nvWatchedPush, toNuvioWatched(jf, nowMs))
					plan.nvWatchedStates = append(plan.nvWatchedStates, toLedgerState(key, jfItemID, jf, progKey, store.SyncSourceJellyfin, nowMs))
					continue
				}
				if nvKnownTitles[jf.imdbID] {
					plan.nvProgressPush = append(plan.nvProgressPush, toNuvioProgress(jf, progKey, nowMs))
					plan.nvProgressStates = append(plan.nvProgressStates, toLedgerState(key, jfItemID, jf, progKey, store.SyncSourceJellyfin, nowMs))
					continue
				}
				plan.skipped++
				// Record with SyncSourceJellyfin (Played=false, NuvioProgressKey="") so Run #2
				// does not misinterpret Nuvio's absence as a clear of Jellyfin progress.
				plan.baselineUpdates[key] = toLedgerState(key, jfItemID, jf, "", store.SyncSourceJellyfin, nowMs)
				continue
			}
			if nvActive && jfActive {
				if nv.played && !jf.played {
					if hasJF {
						plan.jfUpdates = append(plan.jfUpdates, makeJFUpdate(jf, nv, progKey, store.SyncSourceNuvio, nowMs))
					} else {
						plan.baselineUpdates[key] = toLedgerState(key, "", nv, progKey, store.SyncSourceBaseline, nowMs)
					}
				} else if jf.played && !nv.played {
					plan.nvWatchedPush = append(plan.nvWatchedPush, toNuvioWatched(jf, nowMs))
					if progKey != "" {
						plan.nvProgressDelete = append(plan.nvProgressDelete, progKey)
					}
					plan.nvWatchedStates = append(plan.nvWatchedStates, toLedgerState(key, jfItemID, jf, "", store.SyncSourceJellyfin, nowMs))
				} else if !nv.played && !jf.played && !statesClose(nv, jf) {
					if nv.updatedMs >= jf.updatedMs {
						if hasJF {
							plan.jfUpdates = append(plan.jfUpdates, makeJFUpdate(jf, nv, progKey, store.SyncSourceNuvio, nowMs))
						} else {
							plan.baselineUpdates[key] = toLedgerState(key, "", nv, progKey, store.SyncSourceBaseline, nowMs)
						}
					} else {
						if nvKnownTitles[jf.imdbID] {
							plan.nvProgressPush = append(plan.nvProgressPush, toNuvioProgress(jf, progKey, nowMs))
							plan.nvProgressStates = append(plan.nvProgressStates, toLedgerState(key, jfItemID, jf, progKey, store.SyncSourceJellyfin, nowMs))
						} else {
							plan.skipped++
							plan.baselineUpdates[key] = toLedgerState(key, jfItemID, jf, "", store.SyncSourceJellyfin, nowMs)
						}
					}
				} else {
					winner := jf
					if nv.updatedMs > jf.updatedMs {
						winner = nv
					}
					plan.baselineUpdates[key] = toLedgerState(key, jfItemID, winner, progKey, store.SyncSourceBaseline, nowMs)
				}
			}
			continue
		}

		// Steady-state delta sync with echo suppression against user_sync_state.
		nvPlayed, nvPos := false, int64(0)
		var nvUpdated int64
		progKey := pr.NuvioProgressKey
		if hasNV {
			nvPlayed, nvPos = nv.played, nv.positionMs
			nvUpdated = nv.updatedMs
			if nv.progressKey != "" {
				progKey = nv.progressKey
			}
		}
		jfPlayed, jfPos := false, int64(0)
		var jfUpdated int64
		jfItemID := pr.JellyfinItemID
		if hasJF {
			jfPlayed, jfPos = jf.played, jf.positionMs
			jfUpdated = jf.updatedMs
			jfItemID = jf.jfItemID
		}

		// When a title previously only existed on Nuvio (JellyfinItemID was empty in the ledger)
		// and has now been added to Jellyfin, never treat Jellyfin's initial unwatched state as
		// an explicit unwatch that would delete Nuvio's watched history.
		if hasPrev && pr.JellyfinItemID == "" && hasJF {
			if nvActive && !jfActive {
				if allowPull {
					plan.jfUpdates = append(plan.jfUpdates, makeJFUpdate(jf, nv, progKey, store.SyncSourceNuvio, nowMs))
				}
				continue
			}
			if !nvActive && !jfActive {
				plan.baselineUpdates[key] = toLedgerState(key, jfItemID, jf, "", store.SyncSourceBaseline, nowMs)
				continue
			}
		}

		// Only treat absence from Nuvio as a deletion/clear when Nuvio previously held that item
		// (watched, had a progress_key, or was the last source). Unpushed Jellyfin-only progress on
		// titles absent from Nuvio must never be wiped as a false Nuvio clear.
		nvPreviouslyHeld := hasPrev && (pr.Played || pr.NuvioProgressKey != "" || pr.LastSource == store.SyncSourceNuvio)
		nvChanged := hasPrev && (nvPlayed != pr.Played || absDiff(nvPos, pr.PositionMs) > positionEchoTolerance)
		if hasPrev && !hasNV && !nvPreviouslyHeld {
			nvChanged = false
		}
		if !hasPrev {
			nvChanged = nvActive
		}
		jfChanged := hasPrev && hasJF && pr.JellyfinItemID != "" && (jfPlayed != pr.Played || absDiff(jfPos, pr.PositionMs) > positionEchoTolerance)
		if !hasPrev {
			jfChanged = jfActive
		}

		// Decide winning direction.
		pickNuvio := false
		pickJF := false
		if allowPull && !allowPush {
			pickNuvio = nvChanged
		} else if allowPush && !allowPull {
			pickJF = jfChanged
		} else {
			if !nvChanged && !jfChanged {
				continue
			}
			if nvChanged && !jfChanged {
				pickNuvio = true
			} else if jfChanged && !nvChanged {
				pickJF = true
			} else {
				// Both changed since last sync: newest timestamp wins.
				if nvUpdated >= jfUpdated {
					pickNuvio = true
				} else {
					pickJF = true
				}
			}
		}
		if !pickNuvio && !pickJF {
			continue
		}

		if pickNuvio && allowPull && hasJF {
			src := nv
			if src == nil {
				src = &itemState{
					itemKey:    key,
					imdbID:     jf.imdbID,
					jfItemID:   jf.jfItemID,
					played:     false,
					positionMs: 0,
					durationMs: jf.durationMs,
					updatedMs:  nowMs,
				}
			}
			plan.jfUpdates = append(plan.jfUpdates, makeJFUpdate(jf, src, progKey, store.SyncSourceNuvio, nowMs))
		} else if pickJF && allowPush && hasJF {
			if jf.played {
				plan.nvWatchedPush = append(plan.nvWatchedPush, toNuvioWatched(jf, nowMs))
				if progKey != "" {
					plan.nvProgressDelete = append(plan.nvProgressDelete, progKey)
				}
				plan.nvWatchedStates = append(plan.nvWatchedStates, toLedgerState(key, jfItemID, jf, "", store.SyncSourceJellyfin, nowMs))
			} else if jf.positionMs > 0 {
				if nvKnownTitles[jf.imdbID] {
					plan.nvProgressPush = append(plan.nvProgressPush, toNuvioProgress(jf, progKey, nowMs))
					plan.nvProgressStates = append(plan.nvProgressStates, toLedgerState(key, jfItemID, jf, progKey, store.SyncSourceJellyfin, nowMs))
				} else {
					plan.skipped++
					plan.baselineUpdates[key] = toLedgerState(key, jfItemID, jf, "", store.SyncSourceJellyfin, nowMs)
				}
			} else if hasPrev && pr.Played {
				plan.nvWatchedDelete = append(plan.nvWatchedDelete, toNuvioWatchedKey(jf))
				plan.nvUnwatchStates = append(plan.nvUnwatchStates, toLedgerState(key, jfItemID, jf, progKey, store.SyncSourceJellyfin, nowMs))
			} else if hasPrev && pr.PositionMs > 0 && progKey != "" {
				plan.nvProgressDelete = append(plan.nvProgressDelete, progKey)
				plan.baselineUpdates[key] = toLedgerState(key, jfItemID, jf, "", store.SyncSourceJellyfin, nowMs)
			}
		}
	}

	return plan
}

func makeJFUpdate(jf, src *itemState, progKey string, source store.SyncSource, nowMs int64) jfUpdateOp {
	played := src.played
	var posTicks int64
	if !played && src.positionMs > 0 {
		posTicks = src.positionMs * ticksPerMillisecond
		if jf.durationMs > 0 && posTicks > jf.durationMs*ticksPerMillisecond {
			posTicks = jf.durationMs * ticksPerMillisecond
		}
	}
	update := jellyfin.UserDataUpdate{
		Played:                &played,
		PlaybackPositionTicks: &posTicks,
	}
	tsMs := src.updatedMs
	if tsMs <= 0 {
		tsMs = nowMs
	}
	if played {
		dateStr := time.UnixMilli(tsMs).UTC().Format(time.RFC3339)
		update.LastPlayedDate = &dateStr
	}
	st := store.UserSyncState{
		ItemKey:          jf.itemKey,
		JellyfinItemID:   jf.jfItemID,
		Played:           played,
		PositionMs:       posTicks / ticksPerMillisecond,
		DurationMs:       jf.durationMs,
		LastSource:       source,
		LastUpdatedMs:    tsMs,
		NuvioProgressKey: progKey,
	}
	return jfUpdateOp{
		jfItemID: jf.jfItemID,
		update:   update,
		state:    st,
	}
}

func toLedgerState(key, jfItemID string, st *itemState, progKey string, src store.SyncSource, nowMs int64) store.UserSyncState {
	ts := st.updatedMs
	if ts <= 0 {
		ts = nowMs
	}
	return store.UserSyncState{
		ItemKey:          key,
		JellyfinItemID:   jfItemID,
		Played:           st.played,
		PositionMs:       st.positionMs,
		DurationMs:       st.durationMs,
		LastSource:       src,
		LastUpdatedMs:    ts,
		NuvioProgressKey: progKey,
	}
}

func toNuvioWatched(st *itemState, nowMs int64) nuvio.WatchedItem {
	ts := st.updatedMs
	if ts <= 0 {
		ts = nowMs
	}
	return nuvio.WatchedItem{
		ContentID:   st.imdbID,
		ContentType: st.contentType,
		Season:      copyIntPtr(st.season),
		Episode:     copyIntPtr(st.episode),
		WatchedAt:   ts,
	}
}

func toNuvioWatchedKey(st *itemState) nuvio.WatchedKey {
	return nuvio.WatchedKey{
		ContentID:   st.imdbID,
		ContentType: st.contentType,
		Season:      copyIntPtr(st.season),
		Episode:     copyIntPtr(st.episode),
	}
}

func toNuvioProgress(st *itemState, progKey string, nowMs int64) nuvio.WatchProgress {
	ts := st.updatedMs
	if ts <= 0 {
		ts = nowMs
	}
	return nuvio.WatchProgress{
		ProgressKey: progKey,
		ContentID:   st.imdbID,
		ContentType: st.contentType,
		Season:      copyIntPtr(st.season),
		Episode:     copyIntPtr(st.episode),
		Position:    st.positionMs,
		Duration:    st.durationMs,
		LastWatched: ts,
	}
}

func parseIMDbKey(contentType, contentID string, season, episode *int) (itemKey, imdb, normType string, ok bool) {
	normType = strings.ToLower(strings.TrimSpace(contentType))
	switch normType {
	case "movie":
	case "series", "episode":
		normType = "series"
	default:
		return "", "", "", false
	}

	raw := strings.ToLower(strings.TrimSpace(contentID))
	if parts := strings.Split(raw, ":"); len(parts) == 3 && normType == "series" {
		raw = parts[0]
		if season == nil {
			if s, err := strconv.Atoi(parts[1]); err == nil && s >= 0 {
				season = &s
			}
		}
		if episode == nil {
			if ep, err := strconv.Atoi(parts[2]); err == nil && ep >= 0 {
				episode = &ep
			}
		}
	}
	if !bareIMDbRe.MatchString(raw) {
		return "", "", "", false
	}
	if normType == "movie" {
		return "movie:" + raw, raw, "movie", true
	}
	if season == nil || episode == nil || *season < 0 || *episode < 0 {
		return "", "", "", false
	}
	return fmt.Sprintf("ep:%s:%d:%d", raw, *season, *episode), raw, "series", true
}

func jellyfinItemKey(item jellyfin.Item, seriesProviders map[string]map[string]string) (key, imdb, ctype string, season, episode *int, ok bool) {
	switch {
	case strings.EqualFold(item.Type, "Movie"):
		imdb = strings.ToLower(strings.TrimSpace(item.ProviderID("imdb")))
		if !bareIMDbRe.MatchString(imdb) {
			return "", "", "", nil, nil, false
		}
		return "movie:" + imdb, imdb, "movie", nil, nil, true
	case strings.EqualFold(item.Type, "Episode"):
		if item.ParentIndexNumber == nil || item.IndexNumber == nil || *item.ParentIndexNumber < 0 || *item.IndexNumber < 0 {
			return "", "", "", nil, nil, false
		}
		providers := seriesProviders[item.SeriesID]
		for k, v := range providers {
			if strings.EqualFold(k, "imdb") {
				imdb = strings.ToLower(strings.TrimSpace(v))
				break
			}
		}
		if !bareIMDbRe.MatchString(imdb) {
			return "", "", "", nil, nil, false
		}
		s := *item.ParentIndexNumber
		ep := *item.IndexNumber
		return fmt.Sprintf("ep:%s:%d:%d", imdb, s, ep), imdb, "series", &s, &ep, true
	default:
		return "", "", "", nil, nil, false
	}
}

func normalizeProgress(played bool, positionMs, durationMs int64) (bool, int64) {
	if played {
		return true, 0
	}
	if positionMs <= 0 {
		return false, 0
	}
	if durationMs > 0 {
		ratio := float64(positionMs) / float64(durationMs)
		if ratio >= watchedThresholdRatio || positionMs >= durationMs {
			return true, 0
		}
		if ratio < minProgressRatio || positionMs < minProgressMs {
			return false, 0
		}
		return false, positionMs
	}
	if positionMs < minProgressMs {
		return false, 0
	}
	return false, positionMs
}

func statesClose(a, b *itemState) bool {
	return a.played == b.played && absDiff(a.positionMs, b.positionMs) <= positionEchoTolerance
}

func absDiff(a, b int64) int64 {
	if a > b {
		return a - b
	}
	return b - a
}

func copyIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func parseJellyfinDateMs(raw string) int64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t.UTC().UnixMilli()
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC().UnixMilli()
	}
	return 0
}

func sanitizeSyncError(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	msg = strings.ReplaceAll(msg, "\r", " ")
	msg = strings.ReplaceAll(msg, "\n", " ")
	if len(msg) > 256 {
		msg = msg[:256]
	}
	return msg
}
