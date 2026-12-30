package seerr

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pradumnk-mahanta/finrelay/src/resolver"
	"github.com/pradumnk-mahanta/finrelay/src/store"
)

const (
	statusCacheTTL     = 60 * time.Second
	itemCooldownWindow = 60 * time.Second
	rateLimitWindow    = time.Hour
	maxStatusCacheSize = 4096
)

// RequestOutcome represents the result of submitting a missing-media request to Seerr.
type RequestOutcome string

const (
	OutcomeRequested        RequestOutcome = "requested"
	OutcomeAlreadyRequested RequestOutcome = "already_requested"
	OutcomeFailed           RequestOutcome = "failed"
)

// StreamEntry is a Seerr-backed Stremio stream entry emitted only on resolver.ErrNotFound.
type StreamEntry struct {
	Name        string
	Description string
	URL         string
	ExternalURL string
}

// MediaAvailability describes the state shown on the confirm page or stream entry.
type MediaAvailability struct {
	TMDBID      int
	Title       string
	MediaType   string // "movie" or "series"
	Season      *int
	Scope       store.SeerrTVScope
	Status      int // MediaStatus* constant
	CanRequest  bool
	StatusLabel string
	ActionLabel string
	Request4K   bool
	SeerrName   string
}

type cachedDetail struct {
	detail    *MediaDetail
	expiresAt time.Time
}

type cooldownEntry struct {
	outcome   RequestOutcome
	message   string
	expiresAt time.Time
}

// Service coordinates Seerr availability lookups, safe idempotent click-to-request submission,
// per-user hourly rate limiting, and status MP4 clip serving.
// Listing streams never submits requests; only explicit action execution calls CreateRequest.
type Service struct {
	st     *store.Store
	client *Client
	tmdb   *TMDBResolver
	logger *slog.Logger
	now    func() time.Time

	mu           sync.Mutex
	detailCache  map[string]cachedDetail
	itemLocks    map[string]*sync.Mutex
	cooldowns    map[string]cooldownEntry
	userRequests map[string][]time.Time
}

// NewService constructs a Seerr integration service.
func NewService(st *store.Store, client *Client, tmdb *TMDBResolver, logger *slog.Logger) *Service {
	if client == nil {
		client = NewClient(nil)
	}
	if tmdb == nil {
		tmdb = NewTMDBResolver(client, nil, "", "")
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{
		st:           st,
		client:       client,
		tmdb:         tmdb,
		logger:       logger,
		now:          time.Now,
		detailCache:  make(map[string]cachedDetail),
		itemLocks:    make(map[string]*sync.Mutex),
		cooldowns:    make(map[string]cooldownEntry),
		userRequests: make(map[string][]time.Time),
	}
}

// GetServer returns the Seerr server pairing configured for a Jellyfin server ID.
func (s *Service) GetServer(ctx context.Context, jfServerID string) (*store.SeerrServer, error) {
	if s == nil || s.st == nil {
		return nil, store.ErrNotFound
	}
	return s.st.GetSeerrServerByJellyfinServerID(ctx, jfServerID)
}

// BuildMissingStream checks whether a missing Jellyfin title can be requested in Seerr and returns
// a Stremio stream entry (or nil if Seerr is disabled/unmapped/unresolvable).
// Never calls POST /api/v1/request.
func (s *Service) BuildMissingStream(ctx context.Context, user *store.User, srv *store.JellyfinServer, deliveryBase, mediaType, rawID string) *StreamEntry {
	return s.BuildMissingStreamWithToken(ctx, user, srv, deliveryBase, "", mediaType, rawID)
}

// BuildMissingStreamWithToken works like BuildMissingStream, embedding actionToken in returned
// Seerr request/confirm URLs when non-empty so Seerr-only manifests never leak FinRelay tokens.
func (s *Service) BuildMissingStreamWithToken(ctx context.Context, user *store.User, srv *store.JellyfinServer, deliveryBase, actionToken, mediaType, rawID string) *StreamEntry {
	if s == nil || user == nil || srv == nil || !user.SeerrEnabled || user.SeerrUserID == nil || *user.SeerrUserID <= 0 {
		return nil
	}
	if mediaType != "movie" && mediaType != "series" {
		return nil
	}
	seerrSrv, err := s.st.GetSeerrServerByJellyfinServerID(ctx, srv.ID)
	if err != nil || !seerrSrv.Enabled {
		return nil
	}
	parsed, err := resolver.ParseID(rawID)
	if err != nil || parsed.Kind == resolver.KindJellyfin {
		return nil
	}
	if mediaType == "series" && seerrSrv.TVRequestScope == store.SeerrTVScopeSeason && parsed.Season == nil {
		return nil
	}

	tmdbID, err := s.tmdb.Resolve(ctx, seerrSrv, *user.SeerrUserID, mediaType, parsed)
	if err != nil || tmdbID <= 0 {
		return nil
	}

	avail, err := s.CheckAvailability(ctx, seerrSrv, *user.SeerrUserID, mediaType, tmdbID, parsed.Season)
	if err != nil {
		s.logger.Debug("seerr availability lookup failed", "user_id", user.ID, "tmdb_id", tmdbID, "error", err)
		return nil
	}
	if !avail.CanRequest && !seerrSrv.ShowExistingStatus {
		return nil
	}

	name := seerrSrv.Name + "\n" + avail.ActionLabel
	descLines := []string{}
	if avail.Title != "" {
		descLines = append(descLines, avail.Title)
	}
	descLines = append(descLines, avail.StatusLabel)
	if seerrSrv.Request4K && avail.CanRequest {
		descLines = append(descLines, "4K default enabled")
	}

	entry := &StreamEntry{
		Name:        name,
		Description: strings.Join(descLines, "\n"),
	}

	// Choose the token that matches the active manifest without leaking Seerr URL/API key
	// or cross-leaking FinRelay's Proxied/Direct tokens into a dedicated Seerr manifest.
	tok := actionToken
	if tok == "" {
		tok = user.ManifestToken
		if user.DeliveryMode == store.DeliveryModeDirect && user.DirectManifestToken != "" {
			tok = user.DirectManifestToken
		}
	}

	seasonPath := ""
	if mediaType == "series" && seerrSrv.TVRequestScope == store.SeerrTVScopeSeason && parsed.Season != nil {
		seasonPath = "/" + strconv.Itoa(*parsed.Season)
	}

	if seerrSrv.ActionMode == store.SeerrActionModeExternal {
		entry.ExternalURL = fmt.Sprintf("%s/%s/seerr/confirm/%s/%d%s",
			strings.TrimRight(deliveryBase, "/"),
			url.PathEscape(tok),
			mediaType,
			tmdbID,
			seasonPath,
		)
	} else {
		entry.URL = fmt.Sprintf("%s/%s/seerr/request/%s/%d%s.mp4",
			strings.TrimRight(deliveryBase, "/"),
			url.PathEscape(tok),
			mediaType,
			tmdbID,
			seasonPath,
		)
	}
	return entry
}

// CheckAvailability loads movie/TV availability status from Seerr (short TTL cached).
func (s *Service) CheckAvailability(ctx context.Context, seerrSrv *store.SeerrServer, seerrUserID int, mediaType string, tmdbID int, season *int) (*MediaAvailability, error) {
	detail, err := s.getDetailCached(ctx, seerrSrv, seerrUserID, mediaType, tmdbID, false)
	if err != nil {
		return nil, err
	}
	return evaluateAvailability(seerrSrv, detail, mediaType, tmdbID, season), nil
}

// SubmitRequest safely submits a missing-media request for user with per-item deduplication,
// live status re-checking, cooldowns, and per-user hourly rate limiting.
func (s *Service) SubmitRequest(ctx context.Context, user *store.User, srv *store.JellyfinServer, mediaType string, tmdbID int, season *int) (RequestOutcome, string, error) {
	if s == nil || user == nil || srv == nil || !user.SeerrEnabled || user.SeerrUserID == nil || *user.SeerrUserID <= 0 {
		return OutcomeFailed, "Seerr requests are not enabled for this user.", errors.New("seerr disabled for user")
	}
	if (mediaType != "movie" && mediaType != "series") || tmdbID <= 0 {
		return OutcomeFailed, "Invalid media target.", errors.New("invalid media target")
	}
	seerrSrv, err := s.st.GetSeerrServerByJellyfinServerID(ctx, srv.ID)
	if err != nil || !seerrSrv.Enabled {
		return OutcomeFailed, "Seerr is not configured or enabled for this server.", errors.New("seerr server unavailable")
	}

	seasonKey := "all"
	if mediaType == "series" && seerrSrv.TVRequestScope == store.SeerrTVScopeSeason {
		if season == nil || *season < 0 || *season > 999 {
			return OutcomeFailed, "Missing or invalid season number.", errors.New("invalid season")
		}
		seasonKey = strconv.Itoa(*season)
	}
	lockKey := fmt.Sprintf("%s:%s:%d:%s", user.ID, mediaType, tmdbID, seasonKey)

	mu := s.itemLock(lockKey)
	mu.Lock()
	defer mu.Unlock()

	now := s.now()
	s.mu.Lock()
	if ent, ok := s.cooldowns[lockKey]; ok && now.Before(ent.expiresAt) {
		s.mu.Unlock()
		return ent.outcome, ent.message, nil
	}
	s.mu.Unlock()

	// Always re-check live status from Seerr before sending POST /api/v1/request.
	detail, err := s.getDetailCached(ctx, seerrSrv, *user.SeerrUserID, mediaType, tmdbID, true)
	if err != nil {
		s.logger.Warn("seerr live status check failed", "user_id", user.ID, "tmdb_id", tmdbID, "error", err)
		return OutcomeFailed, "Could not reach Seerr.", err
	}
	avail := evaluateAvailability(seerrSrv, detail, mediaType, tmdbID, season)
	if !avail.CanRequest {
		s.setCooldown(lockKey, OutcomeAlreadyRequested, avail.StatusLabel, now.Add(itemCooldownWindow))
		return OutcomeAlreadyRequested, avail.StatusLabel, nil
	}

	if !s.allowUserRequest(user.ID, seerrSrv.RateLimitPerHour, now) {
		return OutcomeFailed, fmt.Sprintf("Hourly request limit (%d/hour) reached.", seerrSrv.RateLimitPerHour), errors.New("seerr rate limit exceeded")
	}

	reqBody := CreateRequestInput{
		MediaID: tmdbID,
		Is4K:    seerrSrv.Request4K,
		UserID:  *user.SeerrUserID,
	}
	if mediaType == "movie" {
		reqBody.MediaType = "movie"
	} else {
		reqBody.MediaType = "tv"
		if seerrSrv.TVRequestScope == store.SeerrTVScopeAll {
			reqBody.Seasons = "all"
		} else {
			reqBody.Seasons = []int{*season}
		}
	}

	_, err = s.client.CreateRequest(ctx, seerrSrv.URL, seerrSrv.APIKey, *user.SeerrUserID, reqBody)
	if errors.Is(err, ErrConflict) {
		s.invalidateDetail(seerrSrv.ID, mediaType, tmdbID)
		s.setCooldown(lockKey, OutcomeAlreadyRequested, "Already requested on Seerr.", now.Add(itemCooldownWindow))
		return OutcomeAlreadyRequested, "Already requested on Seerr.", nil
	}
	if errors.Is(err, ErrForbidden) {
		s.logger.Warn("seerr rejected request (forbidden/quota)", "user_id", user.ID, "seerr_user_id", *user.SeerrUserID, "tmdb_id", tmdbID)
		return OutcomeFailed, "Request denied by Seerr permissions or quota.", err
	}
	if err != nil {
		s.logger.Warn("seerr create request failed", "user_id", user.ID, "seerr_user_id", *user.SeerrUserID, "tmdb_id", tmdbID, "error", err)
		return OutcomeFailed, "Failed to submit request to Seerr.", err
	}

	s.invalidateDetail(seerrSrv.ID, mediaType, tmdbID)
	// Return the same OutcomeRequested clip across split Range reads of this click.
	s.setCooldown(lockKey, OutcomeRequested, "Submitted request to Seerr.", now.Add(itemCooldownWindow))
	s.logger.Info("submitted seerr request", "user_id", user.ID, "seerr_user_id", *user.SeerrUserID, "media_type", mediaType, "tmdb_id", tmdbID, "season", seasonKey)
	return OutcomeRequested, "Submitted request to Seerr.", nil
}

func (s *Service) getDetailCached(ctx context.Context, srv *store.SeerrServer, seerrUserID int, mediaType string, tmdbID int, bypass bool) (*MediaDetail, error) {
	key := fmt.Sprintf("%s:%s:%d", srv.ID, mediaType, tmdbID)
	now := s.now()
	if !bypass {
		s.mu.Lock()
		if ent, ok := s.detailCache[key]; ok && now.Before(ent.expiresAt) {
			d := ent.detail
			s.mu.Unlock()
			return d, nil
		}
		s.mu.Unlock()
	}

	var detail *MediaDetail
	var err error
	if mediaType == "movie" {
		detail, err = s.client.GetMovie(ctx, srv.URL, srv.APIKey, seerrUserID, tmdbID)
	} else {
		detail, err = s.client.GetTV(ctx, srv.URL, srv.APIKey, seerrUserID, tmdbID)
	}
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	if len(s.detailCache) >= maxStatusCacheSize {
		clear(s.detailCache)
	}
	s.detailCache[key] = cachedDetail{detail: detail, expiresAt: now.Add(statusCacheTTL)}
	s.mu.Unlock()
	return detail, nil
}

func (s *Service) invalidateDetail(seerrServerID, mediaType string, tmdbID int) {
	key := fmt.Sprintf("%s:%s:%d", seerrServerID, mediaType, tmdbID)
	s.mu.Lock()
	delete(s.detailCache, key)
	s.mu.Unlock()
}

func (s *Service) itemLock(key string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.itemLocks[key]
	if !ok {
		m = &sync.Mutex{}
		s.itemLocks[key] = m
	}
	return m
}

func (s *Service) setCooldown(key string, outcome RequestOutcome, message string, until time.Time) {
	s.mu.Lock()
	if len(s.cooldowns) >= maxStatusCacheSize {
		now := s.now()
		for k, ent := range s.cooldowns {
			if !now.Before(ent.expiresAt) {
				delete(s.cooldowns, k)
			}
		}
	}
	s.cooldowns[key] = cooldownEntry{outcome: outcome, message: message, expiresAt: until}
	s.mu.Unlock()
}

func (s *Service) allowUserRequest(userID string, limit int, now time.Time) bool {
	if limit <= 0 {
		limit = 10
	}
	cutoff := now.Add(-rateLimitWindow)
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := s.userRequests[userID]
	kept := prev[:0]
	for _, ts := range prev {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	if len(kept) >= limit {
		s.userRequests[userID] = kept
		return false
	}
	kept = append(kept, now)
	s.userRequests[userID] = kept
	return true
}

func evaluateAvailability(srv *store.SeerrServer, detail *MediaDetail, mediaType string, tmdbID int, season *int) *MediaAvailability {
	av := &MediaAvailability{
		TMDBID:    tmdbID,
		Title:     detail.DisplayTitle(),
		MediaType: mediaType,
		Season:    season,
		Scope:     srv.TVRequestScope,
		Status:    MediaStatusUnknown,
		Request4K: srv.Request4K,
		SeerrName: srv.Name,
	}
	if detail.MediaInfo != nil {
		topStatus := detail.MediaInfo.Status
		if srv.Request4K {
			topStatus = detail.MediaInfo.Status4K
		}
		if topStatus > 0 {
			av.Status = topStatus
		}
	}

	// For TV per-season requests, inspect mediaInfo.seasons whenever present so a pending,
	// processing, or partially available Season 1 never blocks requesting another season.
	if mediaType == "series" && srv.TVRequestScope == store.SeerrTVScopeSeason && season != nil && detail.MediaInfo != nil && len(detail.MediaInfo.Seasons) > 0 {
		av.Status = MediaStatusUnknown
		for _, sn := range detail.MediaInfo.Seasons {
			if sn.SeasonNumber == *season {
				snStatus := sn.Status
				if srv.Request4K {
					snStatus = sn.Status4K
				}
				if snStatus > 0 {
					av.Status = snStatus
				}
				break
			}
		}
	}

	target := "Movie"
	if mediaType == "series" {
		if srv.TVRequestScope == store.SeerrTVScopeSeason && season != nil {
			target = fmt.Sprintf("S%02d", *season)
		} else {
			target = "Series"
		}
	}

	switch av.Status {
	case MediaStatusUnknown, MediaStatusDeleted:
		av.CanRequest = true
		av.ActionLabel = "Request " + target
		av.StatusLabel = fmt.Sprintf("Not in Jellyfin — click to request %s on %s.", target, srv.Name)
	case MediaStatusPending:
		av.CanRequest = false
		av.ActionLabel = "Pending Approval"
		av.StatusLabel = fmt.Sprintf("%s is already requested on %s (pending approval).", target, srv.Name)
	case MediaStatusProcessing:
		av.CanRequest = false
		av.ActionLabel = "Requested / Processing"
		av.StatusLabel = fmt.Sprintf("%s is already requested on %s (processing).", target, srv.Name)
	case MediaStatusPartial:
		av.CanRequest = false
		av.ActionLabel = "Partially Available"
		av.StatusLabel = fmt.Sprintf("%s is partially available on %s.", target, srv.Name)
	case MediaStatusAvailable:
		av.CanRequest = false
		av.ActionLabel = "Available (Scan Pending)"
		av.StatusLabel = fmt.Sprintf("%s is marked available in %s (pending Jellyfin scan).", target, srv.Name)
	default:
		av.CanRequest = true
		av.ActionLabel = "Request " + target
		av.StatusLabel = fmt.Sprintf("Not in Jellyfin — click to request %s on %s.", target, srv.Name)
	}
	return av
}
