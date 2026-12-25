package resolver

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pradumnk-mahanta/finrelay/src/jellyfin"
	"github.com/pradumnk-mahanta/finrelay/src/store"
)

const (
	DefaultCacheTTL   = 5 * time.Minute
	staleTTLFactor    = 3
	indexScanTimeout  = 60 * time.Second
	indexRefreshGrace = 30 * time.Second
	maxCacheEntries   = 4096
)

var (
	// ErrUnsupportedID is returned for Stremio IDs outside jf:, tt, tmdb:, and tvdb:.
	ErrUnsupportedID = errors.New("unsupported media ID format")
	// ErrNotFound indicates the ID could not be resolved to an accessible Jellyfin item.
	ErrNotFound = errors.New("media ID not found")
)

// IDKind classifies a parsed Stremio item ID.
type IDKind string

const (
	KindJellyfin IDKind = "jf"
	KindIMDb     IDKind = "imdb"
	KindTMDb     IDKind = "tmdb"
	KindTVDb     IDKind = "tvdb"
)

// ParsedID represents a validated Stremio ID with optional season/episode coordinates.
type ParsedID struct {
	Raw     string
	Kind    IDKind
	BaseID  string
	Season  *int
	Episode *int
}

// ParseID parses jf:, tt, tmdb:, and tvdb: IDs (including :season:episode variants).
func ParseID(raw string) (ParsedID, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ParsedID{}, ErrUnsupportedID
	}

	if strings.HasPrefix(raw, "jf:") {
		id := strings.TrimPrefix(raw, "jf:")
		if id == "" || id == "." || id == ".." || strings.ContainsAny(id, `/\`) || strings.ContainsRune(id, 0) {
			return ParsedID{}, fmt.Errorf("%w: invalid jellyfin item id", ErrUnsupportedID)
		}
		return ParsedID{
			Raw:    raw,
			Kind:   KindJellyfin,
			BaseID: id,
		}, nil
	}

	if strings.HasPrefix(raw, "tt") {
		parts := strings.Split(raw, ":")
		if len(parts) != 1 && len(parts) != 3 {
			return ParsedID{}, fmt.Errorf("%w: malformed imdb id", ErrUnsupportedID)
		}
		digits := strings.TrimPrefix(parts[0], "tt")
		if digits == "" || !isAllDigits(digits) {
			return ParsedID{}, fmt.Errorf("%w: malformed imdb id", ErrUnsupportedID)
		}
		p := ParsedID{
			Raw:    raw,
			Kind:   KindIMDb,
			BaseID: strings.ToLower(parts[0]),
		}
		if len(parts) == 3 {
			season, episode, err := parseSeasonEpisode(parts[1], parts[2])
			if err != nil {
				return ParsedID{}, err
			}
			p.Season = &season
			p.Episode = &episode
		}
		return p, nil
	}

	for _, prefix := range []struct {
		tag  string
		kind IDKind
	}{
		{"tmdb:", KindTMDb},
		{"tvdb:", KindTVDb},
	} {
		if !strings.HasPrefix(raw, prefix.tag) {
			continue
		}
		rest := strings.TrimPrefix(raw, prefix.tag)
		parts := strings.Split(rest, ":")
		if len(parts) != 1 && len(parts) != 3 {
			return ParsedID{}, fmt.Errorf("%w: malformed %s id", ErrUnsupportedID, prefix.kind)
		}
		if parts[0] == "" || !isAllDigits(parts[0]) {
			return ParsedID{}, fmt.Errorf("%w: malformed %s id", ErrUnsupportedID, prefix.kind)
		}
		p := ParsedID{
			Raw:    raw,
			Kind:   prefix.kind,
			BaseID: parts[0],
		}
		if len(parts) == 3 {
			season, episode, err := parseSeasonEpisode(parts[1], parts[2])
			if err != nil {
				return ParsedID{}, err
			}
			p.Season = &season
			p.Episode = &episode
		}
		return p, nil
	}

	return ParsedID{}, ErrUnsupportedID
}

func parseSeasonEpisode(sRaw, eRaw string) (int, int, error) {
	season, err := strconv.Atoi(sRaw)
	if err != nil || season < 0 {
		return 0, 0, fmt.Errorf("%w: invalid season number", ErrUnsupportedID)
	}
	episode, err := strconv.Atoi(eRaw)
	if err != nil || episode < 0 {
		return 0, 0, fmt.Errorf("%w: invalid episode number", ErrUnsupportedID)
	}
	return season, episode, nil
}

func isAllDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

type cacheKey struct {
	userID   string
	serverID string
	rawID    string
	itemType string
}

type cacheEntry struct {
	itemID    string
	expiresAt time.Time
}

type indexCacheKey struct {
	userID   string
	serverID string
	itemType string
}

type indexCacheEntry struct {
	ids        map[string]string
	builtAt    time.Time
	expiresAt  time.Time
	staleUntil time.Time
}

type indexFlight struct {
	done chan struct{}
	ids  map[string]string
	err  error
}

// Resolver maps Stremio IDs to Jellyfin item IDs with a per-user short-TTL cache
// and per-user ProviderIds index (since stock Jellyfin ignores AnyProviderIdEquals).
// Concurrent index scans for the same (user, server, type) are coalesced and expired
// entries serve stale-while-revalidate up to 3× TTL.
type Resolver struct {
	jf       *jellyfin.Client
	ttl      time.Duration
	staleTTL time.Duration
	now      func() time.Time

	mu       sync.RWMutex
	cache    map[cacheKey]cacheEntry
	indexes  map[indexCacheKey]indexCacheEntry
	inFlight map[indexCacheKey]*indexFlight
	userGen  map[string]uint64
}

// New constructs a Resolver backed by the given Jellyfin client and cache TTL.
func New(jf *jellyfin.Client, ttl time.Duration) *Resolver {
	if ttl <= 0 {
		ttl = DefaultCacheTTL
	}
	return &Resolver{
		jf:       jf,
		ttl:      ttl,
		staleTTL: ttl * staleTTLFactor,
		now:      time.Now,
		cache:    make(map[cacheKey]cacheEntry),
		indexes:  make(map[indexCacheKey]indexCacheEntry),
		inFlight: make(map[indexCacheKey]*indexFlight),
		userGen:  make(map[string]uint64),
	}
}

// Resolve resolves a Stremio media ID into a Jellyfin item ID scoped strictly to the given user's
// Jellyfin server permissions. mediaType should be "movie" or "series".
func (r *Resolver) Resolve(ctx context.Context, user *store.User, srv *store.JellyfinServer, mediaType, rawID string) (string, ParsedID, error) {
	parsed, err := ParseID(rawID)
	if err != nil {
		return "", ParsedID{}, err
	}
	if parsed.Kind == KindJellyfin {
		return parsed.BaseID, parsed, nil
	}

	jfType := "Movie"
	if strings.EqualFold(mediaType, "series") || parsed.Season != nil || parsed.Episode != nil {
		jfType = "Series"
	}

	key := cacheKey{
		userID:   user.ID,
		serverID: srv.ID,
		rawID:    parsed.Raw,
		itemType: jfType,
	}
	if itemID, ok := r.getCached(key); ok {
		return itemID, parsed, nil
	}

	creds := jellyfin.Creds{
		UserID:      user.JellyfinUserID,
		AccessToken: user.JellyfinAccessToken,
		DeviceID:    user.JellyfinDeviceID,
		DeviceName:  "FinRelay",
	}

	lookupKey := string(parsed.Kind) + ":" + strings.ToLower(parsed.BaseID)
	baseItemID, err := r.lookupBaseItemID(ctx, srv.URL, creds, user.ID, srv.ID, jfType, lookupKey)
	if err != nil {
		return "", parsed, err
	}

	resolvedID := baseItemID
	if parsed.Season != nil && parsed.Episode != nil {
		episodes, err := r.jf.GetEpisodes(ctx, srv.URL, creds, baseItemID, parsed.Season)
		if err != nil {
			if errors.Is(err, jellyfin.ErrNotFound) {
				return "", parsed, ErrNotFound
			}
			return "", parsed, err
		}
		found := false
		for _, ep := range episodes {
			if ep.ParentIndexNumber != nil && *ep.ParentIndexNumber == *parsed.Season &&
				ep.IndexNumber != nil && *ep.IndexNumber == *parsed.Episode {
				resolvedID = ep.ID
				found = true
				break
			}
		}
		if !found {
			return "", parsed, ErrNotFound
		}
	}

	r.setCached(key, resolvedID)
	return resolvedID, parsed, nil
}

func (r *Resolver) lookupBaseItemID(
	ctx context.Context,
	baseURL string,
	creds jellyfin.Creds,
	userID, serverID, jfType, lookupKey string,
) (string, error) {
	idxKey := indexCacheKey{userID: userID, serverID: serverID, itemType: jfType}
	now := r.now()

	r.mu.RLock()
	entry, hasIdx := r.indexes[idxKey]
	r.mu.RUnlock()

	if hasIdx && now.Before(entry.staleUntil) {
		isStale := !now.Before(entry.expiresAt)
		if isStale {
			r.refreshIndexAsync(idxKey, baseURL, creds)
		}
		if id, ok := entry.ids[lookupKey]; ok {
			return id, nil
		}
		// While stale-while-revalidate is active, avoid stalling callers on misses.
		if isStale || now.Sub(entry.builtAt) < indexRefreshGrace {
			return "", ErrNotFound
		}
	}

	ids, err := r.loadIndexShared(ctx, idxKey, baseURL, creds)
	if err != nil {
		if errors.Is(err, jellyfin.ErrNotFound) {
			return "", ErrNotFound
		}
		return "", err
	}

	id, ok := ids[lookupKey]
	if !ok {
		return "", ErrNotFound
	}
	return id, nil
}

func (r *Resolver) loadIndexShared(ctx context.Context, idxKey indexCacheKey, baseURL string, creds jellyfin.Creds) (map[string]string, error) {
	r.mu.Lock()
	if fl, ok := r.inFlight[idxKey]; ok {
		r.mu.Unlock()
		select {
		case <-fl.done:
			return fl.ids, fl.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	fl := &indexFlight{done: make(chan struct{})}
	r.inFlight[idxKey] = fl
	startGen := r.userGen[idxKey.userID]
	r.mu.Unlock()

	// Detach from the initiating client's cancellation so concurrent waiters aren't aborted.
	scanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), indexScanTimeout)
	defer cancel()

	ids, err := r.jf.GetProviderIDIndex(scanCtx, baseURL, creds, idxKey.itemType)

	r.mu.Lock()
	if err == nil && r.userGen[idxKey.userID] == startGen {
		now := r.now()
		r.indexes[idxKey] = indexCacheEntry{
			ids:        ids,
			builtAt:    now,
			expiresAt:  now.Add(r.ttl),
			staleUntil: now.Add(r.staleTTL),
		}
	}
	fl.ids = ids
	fl.err = err
	delete(r.inFlight, idxKey)
	close(fl.done)
	r.mu.Unlock()

	return ids, err
}

func (r *Resolver) refreshIndexAsync(idxKey indexCacheKey, baseURL string, creds jellyfin.Creds) {
	r.mu.Lock()
	if _, busy := r.inFlight[idxKey]; busy {
		r.mu.Unlock()
		return
	}
	fl := &indexFlight{done: make(chan struct{})}
	r.inFlight[idxKey] = fl
	startGen := r.userGen[idxKey.userID]
	r.mu.Unlock()

	go func() {
		scanCtx, cancel := context.WithTimeout(context.Background(), indexScanTimeout)
		defer cancel()

		ids, err := r.jf.GetProviderIDIndex(scanCtx, baseURL, creds, idxKey.itemType)

		r.mu.Lock()
		if err == nil && r.userGen[idxKey.userID] == startGen {
			now := r.now()
			r.indexes[idxKey] = indexCacheEntry{
				ids:        ids,
				builtAt:    now,
				expiresAt:  now.Add(r.ttl),
				staleUntil: now.Add(r.staleTTL),
			}
		}
		fl.ids = ids
		fl.err = err
		delete(r.inFlight, idxKey)
		close(fl.done)
		r.mu.Unlock()
	}()
}

// InvalidateUser removes all cached ID resolutions and provider indexes belonging to userID.
func (r *Resolver) InvalidateUser(userID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.userGen[userID]++
	for k := range r.cache {
		if k.userID == userID {
			delete(r.cache, k)
		}
	}
	for k := range r.indexes {
		if k.userID == userID {
			delete(r.indexes, k)
		}
	}
}

func (r *Resolver) getCached(key cacheKey) (string, bool) {
	now := r.now()
	r.mu.RLock()
	entry, ok := r.cache[key]
	r.mu.RUnlock()
	if !ok {
		return "", false
	}
	if !now.Before(entry.expiresAt) {
		r.mu.Lock()
		delete(r.cache, key)
		r.mu.Unlock()
		return "", false
	}
	return entry.itemID, true
}

func (r *Resolver) setCached(key cacheKey, itemID string) {
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.cache) >= maxCacheEntries {
		for k, v := range r.cache {
			if !now.Before(v.expiresAt) {
				delete(r.cache, k)
			}
		}
		if len(r.cache) >= maxCacheEntries {
			// Clear oldest map arbitrarily to guarantee bounded memory under pathological load.
			clear(r.cache)
		}
	}
	r.cache[key] = cacheEntry{
		itemID:    itemID,
		expiresAt: now.Add(r.ttl),
	}
}
