package seerr

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pradumnk-mahanta/finrelay/src/jellyfin"
	"github.com/pradumnk-mahanta/finrelay/src/resolver"
	"github.com/pradumnk-mahanta/finrelay/src/store"
)

const (
	DefaultTMDBBaseURL     = "https://api.themoviedb.org/3"
	DefaultCinemetaBaseURL = "https://v3-cinemeta.strem.io"
	tmdbPositiveTTL        = 24 * time.Hour
	tmdbNegativeTTL        = time.Hour
	maxTMDBCacheEntries    = 4096
)

// ErrTMDBNotFound indicates an external ID could not be verified to a numeric TMDb ID.
var ErrTMDBNotFound = errors.New("tmdb id not found")

type tmdbCacheEntry struct {
	tmdbID    int
	found     bool
	expiresAt time.Time
}

type tmdbFlight struct {
	done   chan struct{}
	tmdbID int
	err    error
}

// TMDBResolver converts external Stremio IDs (tmdb:, tt, tvdb:) to verified numeric TMDb IDs
// with TTL + negative caching and singleflight coalescing.
type TMDBResolver struct {
	seerrClient  *Client
	httpClient   *http.Client
	tmdbBase     string
	cinemetaBase string
	now          func() time.Time

	mu      sync.Mutex
	cache   map[string]tmdbCacheEntry
	flights map[string]*tmdbFlight
}

// NewTMDBResolver constructs a cached external-ID -> TMDb-ID resolver.
func NewTMDBResolver(seerrClient *Client, httpClient *http.Client, tmdbBase, cinemetaBase string) *TMDBResolver {
	if seerrClient == nil {
		seerrClient = NewClient(httpClient)
	}
	if httpClient == nil {
		httpClient = &http.Client{
			Timeout:       defaultHTTPTimeout,
			CheckRedirect: jellyfin.SameOriginRedirectPolicy(5),
		}
	} else if httpClient.CheckRedirect == nil {
		cloned := *httpClient
		cloned.CheckRedirect = jellyfin.SameOriginRedirectPolicy(5)
		httpClient = &cloned
	}
	if strings.TrimSpace(tmdbBase) == "" {
		tmdbBase = DefaultTMDBBaseURL
	}
	if strings.TrimSpace(cinemetaBase) == "" {
		cinemetaBase = DefaultCinemetaBaseURL
	}
	return &TMDBResolver{
		seerrClient:  seerrClient,
		httpClient:   httpClient,
		tmdbBase:     strings.TrimRight(strings.TrimSpace(tmdbBase), "/"),
		cinemetaBase: strings.TrimRight(strings.TrimSpace(cinemetaBase), "/"),
		now:          time.Now,
		cache:        make(map[string]tmdbCacheEntry),
		flights:      make(map[string]*tmdbFlight),
	}
}

// Resolve converts a parsed Stremio ID to a verified numeric TMDb ID.
// jf: IDs return ErrTMDBNotFound because items with jf: IDs already live in Jellyfin.
func (r *TMDBResolver) Resolve(ctx context.Context, srv *store.SeerrServer, seerrUserID int, mediaType string, parsed resolver.ParsedID) (int, error) {
	if parsed.Kind == resolver.KindJellyfin {
		return 0, ErrTMDBNotFound
	}
	if parsed.Kind == resolver.KindTMDb {
		id, err := strconv.Atoi(strings.TrimSpace(parsed.BaseID))
		if err != nil || id <= 0 {
			return 0, ErrTMDBNotFound
		}
		return id, nil
	}
	if parsed.Kind != resolver.KindIMDb && parsed.Kind != resolver.KindTVDb {
		return 0, ErrTMDBNotFound
	}
	if mediaType != "movie" && mediaType != "series" {
		return 0, ErrTMDBNotFound
	}

	hasTMDBKey := srv != nil && srv.TMDBAPIKey != ""
	cacheKey := fmt.Sprintf("%s:%s:%s:k%t", mediaType, parsed.Kind, strings.ToLower(parsed.BaseID), hasTMDBKey)
	now := r.now()

	r.mu.Lock()
	if ent, ok := r.cache[cacheKey]; ok && now.Before(ent.expiresAt) {
		r.mu.Unlock()
		if !ent.found {
			return 0, ErrTMDBNotFound
		}
		return ent.tmdbID, nil
	}
	if f, ok := r.flights[cacheKey]; ok {
		r.mu.Unlock()
		select {
		case <-f.done:
			return f.tmdbID, f.err
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	f := &tmdbFlight{done: make(chan struct{})}
	r.flights[cacheKey] = f
	r.mu.Unlock()

	lookupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	tmdbID, err := r.lookupUncached(lookupCtx, srv, seerrUserID, mediaType, parsed)
	cancel()

	f.tmdbID = tmdbID
	f.err = err

	r.mu.Lock()
	delete(r.flights, cacheKey)
	if len(r.cache) >= maxTMDBCacheEntries {
		clear(r.cache)
	}
	if err == nil && tmdbID > 0 {
		r.cache[cacheKey] = tmdbCacheEntry{tmdbID: tmdbID, found: true, expiresAt: r.now().Add(tmdbPositiveTTL)}
	} else if errors.Is(err, ErrTMDBNotFound) {
		r.cache[cacheKey] = tmdbCacheEntry{found: false, expiresAt: r.now().Add(tmdbNegativeTTL)}
	}
	r.mu.Unlock()
	close(f.done)

	return tmdbID, err
}

func (r *TMDBResolver) lookupUncached(ctx context.Context, srv *store.SeerrServer, seerrUserID int, mediaType string, parsed resolver.ParsedID) (int, error) {
	if srv != nil && srv.TMDBAPIKey != "" {
		id, err := r.findViaTMDB(ctx, srv.TMDBAPIKey, mediaType, parsed)
		if err == nil && id > 0 {
			return id, nil
		}
		if !errors.Is(err, ErrTMDBNotFound) {
			return 0, err
		}
		// Authoritative TMDb miss: do not fall through to heuristic search.
		return 0, ErrTMDBNotFound
	}
	if parsed.Kind != resolver.KindIMDb || srv == nil {
		return 0, ErrTMDBNotFound
	}
	return r.findViaCinemetaAndSeerr(ctx, srv, seerrUserID, mediaType, parsed.BaseID)
}

func (r *TMDBResolver) findViaTMDB(ctx context.Context, tmdbKey, mediaType string, parsed resolver.ParsedID) (int, error) {
	source := "imdb_id"
	if parsed.Kind == resolver.KindTVDb {
		source = "tvdb_id"
	}
	params := url.Values{}
	params.Set("external_source", source)
	useBearer := isLikelyTMDBBearer(tmdbKey)
	if !useBearer {
		params.Set("api_key", tmdbKey)
	}
	endpoint := fmt.Sprintf("%s/find/%s?%s", r.tmdbBase, url.PathEscape(parsed.BaseID), params.Encode())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, fmt.Errorf("build tmdb find request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if useBearer {
		req.Header.Set("Authorization", "Bearer "+tmdbKey)
	}

	resp, err := r.httpClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("tmdb find request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return 0, ErrTMDBNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return 0, fmt.Errorf("tmdb find failed with HTTP %d", resp.StatusCode)
	}

	var out struct {
		MovieResults []struct {
			ID int `json:"id"`
		} `json:"movie_results"`
		TVResults []struct {
			ID int `json:"id"`
		} `json:"tv_results"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxJSONBodyBytes)).Decode(&out); err != nil {
		return 0, fmt.Errorf("decode tmdb find response: %w", err)
	}
	if mediaType == "movie" && len(out.MovieResults) > 0 && out.MovieResults[0].ID > 0 {
		return out.MovieResults[0].ID, nil
	}
	if mediaType == "series" && len(out.TVResults) > 0 && out.TVResults[0].ID > 0 {
		return out.TVResults[0].ID, nil
	}
	return 0, ErrTMDBNotFound
}

func (r *TMDBResolver) findViaCinemetaAndSeerr(ctx context.Context, srv *store.SeerrServer, seerrUserID int, mediaType, imdbID string) (int, error) {
	endpoint := fmt.Sprintf("%s/meta/%s/%s.json", r.cinemetaBase, url.PathEscape(mediaType), url.PathEscape(imdbID))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, fmt.Errorf("build cinemeta request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := r.httpClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("cinemeta request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return 0, ErrTMDBNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return 0, fmt.Errorf("cinemeta lookup failed with HTTP %d", resp.StatusCode)
	}

	var metaResp struct {
		Meta struct {
			Name        string `json:"name"`
			Year        any    `json:"year"`
			ReleaseInfo string `json:"releaseInfo"`
		} `json:"meta"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxJSONBodyBytes)).Decode(&metaResp); err != nil {
		return 0, fmt.Errorf("decode cinemeta response: %w", err)
	}
	title := strings.TrimSpace(metaResp.Meta.Name)
	if title == "" {
		return 0, ErrTMDBNotFound
	}
	targetYear := parseMetaYear(metaResp.Meta.Year, metaResp.Meta.ReleaseInfo)

	results, err := r.seerrClient.Search(ctx, srv.URL, srv.APIKey, title)
	if err != nil {
		return 0, err
	}
	wantType := "movie"
	if mediaType == "series" {
		wantType = "tv"
	}

	// Verify candidates strictly by exact imdbId match via Seerr detail endpoint (fail closed).
	checked := 0
	for _, cand := range results {
		if checked >= 5 {
			break
		}
		if !strings.EqualFold(cand.MediaType, wantType) || cand.ID <= 0 {
			continue
		}
		if targetYear > 0 {
			if y := cand.Year(); y > 0 && absInt(y-targetYear) > 1 {
				continue
			}
		}
		checked++
		var detail *MediaDetail
		if wantType == "movie" {
			detail, err = r.seerrClient.GetMovie(ctx, srv.URL, srv.APIKey, seerrUserID, cand.ID)
		} else {
			detail, err = r.seerrClient.GetTV(ctx, srv.URL, srv.APIKey, seerrUserID, cand.ID)
		}
		if err != nil {
			continue
		}
		if detail.ExternalIDs != nil && strings.EqualFold(strings.TrimSpace(detail.ExternalIDs.IMDbID), imdbID) {
			return cand.ID, nil
		}
	}
	return 0, ErrTMDBNotFound
}

func isLikelyTMDBBearer(key string) bool {
	return strings.HasPrefix(key, "eyJ") || len(key) > 40
}

func parseMetaYear(yearField any, releaseInfo string) int {
	switch v := yearField.(type) {
	case float64:
		if v >= 1888 && v <= 2100 {
			return int(v)
		}
	case string:
		if len(v) >= 4 {
			if y, err := strconv.Atoi(v[:4]); err == nil && y >= 1888 && y <= 2100 {
				return y
			}
		}
	}
	if len(releaseInfo) >= 4 {
		if y, err := strconv.Atoi(releaseInfo[:4]); err == nil && y >= 1888 && y <= 2100 {
			return y
		}
	}
	return 0
}

func absInt(n int) int {
	if n < 0 {
		return -n
	}
	return n
}
