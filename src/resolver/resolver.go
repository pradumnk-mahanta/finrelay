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
	DefaultCacheTTL = 5 * time.Minute
	maxCacheEntries = 4096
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

// Resolver maps Stremio IDs to Jellyfin item IDs with a per-user short-TTL cache.
type Resolver struct {
	jf  *jellyfin.Client
	ttl time.Duration
	now func() time.Time

	mu    sync.RWMutex
	cache map[cacheKey]cacheEntry
}

// New constructs a Resolver backed by the given Jellyfin client and cache TTL.
func New(jf *jellyfin.Client, ttl time.Duration) *Resolver {
	if ttl <= 0 {
		ttl = DefaultCacheTTL
	}
	return &Resolver{
		jf:    jf,
		ttl:   ttl,
		now:   time.Now,
		cache: make(map[cacheKey]cacheEntry),
	}
}

// Resolve resolves a Stremio media ID into a Jellyfin item ID scoped strictly to the given user.
// mediaType should be "movie" or "series".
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
		DeviceName:  "Finrelay (" + user.DisplayName + ")",
	}
	item, err := r.jf.FindItemByProviderID(
		ctx,
		srv.InternalURL,
		creds,
		string(parsed.Kind),
		parsed.BaseID,
		jfType,
		parsed.Season,
		parsed.Episode,
		user.AllowedLibraryIDs,
	)
	if err != nil {
		if errors.Is(err, jellyfin.ErrNotFound) {
			return "", parsed, ErrNotFound
		}
		return "", parsed, err
	}

	r.setCached(key, item.ID)
	return item.ID, parsed, nil
}

// InvalidateUser removes all cached ID resolutions belonging to userID.
func (r *Resolver) InvalidateUser(userID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for k := range r.cache {
		if k.userID == userID {
			delete(r.cache, k)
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
