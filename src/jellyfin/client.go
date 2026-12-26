package jellyfin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	defaultHTTPTimeout = 20 * time.Second
	maxJSONBodyBytes   = 16 << 20 // 16 MiB safeguard for JSON metadata responses
	maxSafeRedirects   = 5
	itemFieldsList     = "Overview,Genres,ProviderIds,ProductionYear,PremiereDate,DateCreated,CommunityRating,RunTimeTicks,ImageTags,BackdropImageTags,ParentLogoImageTag,ChildCount,MediaSources,SortName"
	itemFieldsDetail   = "Overview,Genres,ProviderIds,ProductionYear,PremiereDate,DateCreated,CommunityRating,RunTimeTicks,People,ImageTags,BackdropImageTags,ParentLogoImageTag,MediaSources,Path,SeriesId,SeriesName,ParentIndexNumber,IndexNumber"
	episodeFields      = "Overview,PremiereDate,ProductionYear,RunTimeTicks,ProviderIds,ImageTags,ParentIndexNumber,IndexNumber,SeriesId,SeriesName"
	providerIndexPage  = 500
	providerIndexMaxPg = 100
)

// SameOriginRedirectPolicy returns an http.Client CheckRedirect function that allows up to
// maxRedirects redirects only within the same host and forbids https -> http downgrades.
func SameOriginRedirectPolicy(maxRedirects int) func(req *http.Request, via []*http.Request) error {
	if maxRedirects <= 0 {
		maxRedirects = maxSafeRedirects
	}
	return func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxRedirects {
			return fmt.Errorf("stopped after %d redirects", maxRedirects)
		}
		orig := via[0].URL
		if !strings.EqualFold(req.URL.Host, orig.Host) {
			return fmt.Errorf("blocked cross-host redirect to %q", req.URL.Host)
		}
		if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
			return fmt.Errorf("blocked redirect to unsupported scheme %q", req.URL.Scheme)
		}
		if orig.Scheme == "https" && req.URL.Scheme != "https" {
			return errors.New("blocked https to http redirect downgrade")
		}
		return nil
	}
}

// Client communicates with upstream Jellyfin servers using strictly per-user credentials.
type Client struct {
	version    string
	httpClient *http.Client
}

// NewClient constructs a Jellyfin HTTP client. If httpClient is nil, a sensible timeout default is used.
// Caller-supplied clients are shallow-copied when adding the default redirect policy so caller state is never mutated.
func NewClient(version string, httpClient *http.Client) *Client {
	if version == "" {
		version = "0.1.0-dev"
	}
	if httpClient == nil {
		httpClient = &http.Client{
			Timeout:       defaultHTTPTimeout,
			CheckRedirect: SameOriginRedirectPolicy(maxSafeRedirects),
		}
	} else if httpClient.CheckRedirect == nil {
		cloned := *httpClient
		cloned.CheckRedirect = SameOriginRedirectPolicy(maxSafeRedirects)
		httpClient = &cloned
	}
	return &Client{
		version:    sanitizeHeaderValue(version),
		httpClient: httpClient,
	}
}

// BuildAuthHeader constructs a Jellyfin MediaBrowser Authorization header.
// When accessToken is empty (e.g., during AuthenticateByName), Token is omitted.
func BuildAuthHeader(version, deviceID, deviceName, accessToken string) string {
	if deviceName == "" {
		deviceName = "FinRelay"
	}
	parts := []string{
		fmt.Sprintf(`Client="FinRelay"`),
		fmt.Sprintf(`Device="%s"`, sanitizeHeaderValue(deviceName)),
		fmt.Sprintf(`DeviceId="%s"`, sanitizeHeaderValue(deviceID)),
		fmt.Sprintf(`Version="%s"`, sanitizeHeaderValue(version)),
	}
	if accessToken != "" {
		parts = append(parts, fmt.Sprintf(`Token="%s"`, sanitizeHeaderValue(accessToken)))
	}
	return "MediaBrowser " + strings.Join(parts, ", ")
}

func sanitizeHeaderValue(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == '"' || r == '\r' || r == '\n' || r == 0 {
			continue
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

// GetPublicSystemInfo verifies connectivity to a Jellyfin server without authentication.
func (c *Client) GetPublicSystemInfo(ctx context.Context, baseURL string) (*PublicSystemInfo, error) {
	endpoint, err := joinURL(baseURL, "/System/Info/Public", nil)
	if err != nil {
		return nil, err
	}
	var out PublicSystemInfo
	if err := c.doJSON(ctx, http.MethodGet, endpoint, "", nil, "GetPublicSystemInfo", &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// AuthenticateByName authenticates an individual Jellyfin user and returns their AccessToken and UserId.
// The password is sent only in the request body and never persisted or logged.
func (c *Client) AuthenticateByName(ctx context.Context, baseURL, deviceID, deviceName, username, password string) (*AuthResult, error) {
	if strings.TrimSpace(deviceID) == "" {
		return nil, errors.New("deviceID must not be empty")
	}
	if strings.TrimSpace(username) == "" || password == "" {
		return nil, errors.New("username and password must not be empty")
	}
	endpoint, err := joinURL(baseURL, "/Users/AuthenticateByName", nil)
	if err != nil {
		return nil, err
	}

	payload := struct {
		Username string `json:"Username"`
		Pw       string `json:"Pw"`
	}{
		Username: username,
		Pw:       password,
	}
	authHeader := BuildAuthHeader(c.version, deviceID, deviceName, "")

	var resp authResponsePayload
	if err := c.doJSON(ctx, http.MethodPost, endpoint, authHeader, payload, "AuthenticateByName", &resp); err != nil {
		return nil, err
	}
	if resp.AccessToken == "" || resp.User.ID == "" {
		return nil, errors.New("jellyfin AuthenticateByName returned incomplete credentials")
	}
	name := resp.User.Name
	if name == "" {
		name = username
	}
	serverID := resp.ServerID
	if serverID == "" {
		serverID = resp.User.ServerID
	}
	return &AuthResult{
		AccessToken: resp.AccessToken,
		UserID:      resp.User.ID,
		Username:    name,
		ServerID:    serverID,
	}, nil
}

// GetUserViews lists the libraries visible to the given Jellyfin user.
func (c *Client) GetUserViews(ctx context.Context, baseURL string, creds Creds) ([]Item, error) {
	if err := validateCreds(creds); err != nil {
		return nil, err
	}
	userSeg, err := escapePathSegment(creds.UserID)
	if err != nil {
		return nil, fmt.Errorf("invalid user id: %w", err)
	}
	endpoint, err := joinURL(baseURL, "/Users/"+userSeg+"/Views", nil)
	if err != nil {
		return nil, err
	}
	var resp ItemsResponse
	if err := c.doJSON(ctx, http.MethodGet, endpoint, c.userAuthHeader(creds), nil, "GetUserViews", &resp); err != nil {
		return nil, err
	}
	return resp.Items, nil
}

// GetItems lists or searches items visible to the user, scoping strictly to ParentIDs when provided.
func (c *Client) GetItems(ctx context.Context, baseURL string, creds Creds, q ItemsQuery) (*ItemsResponse, error) {
	if err := validateCreds(creds); err != nil {
		return nil, err
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 100
	}
	startIndex := q.StartIndex
	if startIndex < 0 {
		startIndex = 0
	}

	// Jellyfin accepts only a single ParentId per request; fan out and merge when multiple libraries are allowed.
	if len(q.ParentIDs) > 1 {
		return c.getItemsAcrossParents(ctx, baseURL, creds, q, startIndex, limit)
	}

	var parentID string
	if len(q.ParentIDs) == 1 {
		parentID = q.ParentIDs[0]
	}
	return c.getItemsSingle(ctx, baseURL, creds, q, parentID, startIndex, limit)
}

func (c *Client) getItemsAcrossParents(ctx context.Context, baseURL string, creds Creds, q ItemsQuery, startIndex, limit int) (*ItemsResponse, error) {
	fetchLimit := startIndex + limit
	seen := make(map[string]struct{})
	var merged []Item
	for _, parentID := range q.ParentIDs {
		resp, err := c.getItemsSingle(ctx, baseURL, creds, q, parentID, 0, fetchLimit)
		if err != nil {
			return nil, err
		}
		for _, item := range resp.Items {
			if _, ok := seen[item.ID]; ok {
				continue
			}
			seen[item.ID] = struct{}{}
			merged = append(merged, item)
		}
	}

	desc := strings.EqualFold(strings.TrimSpace(q.SortOrder), "Descending")
	sortBy := strings.TrimSpace(q.SortBy)
	sort.Slice(merged, func(i, j int) bool {
		var cmp int
		switch {
		case strings.EqualFold(sortBy, "DateCreated"):
			cmp = strings.Compare(merged[i].DateCreated, merged[j].DateCreated)
		case strings.EqualFold(sortBy, "PremiereDate"):
			cmp = strings.Compare(merged[i].PremiereDate, merged[j].PremiereDate)
		default:
			a, b := merged[i].SortName, merged[j].SortName
			if a == "" {
				a = merged[i].Name
			}
			if b == "" {
				b = merged[j].Name
			}
			cmp = strings.Compare(strings.ToLower(a), strings.ToLower(b))
		}
		if desc {
			return cmp > 0
		}
		return cmp < 0
	})

	total := len(merged)
	if startIndex >= total {
		return &ItemsResponse{Items: []Item{}, TotalRecordCount: total}, nil
	}
	end := startIndex + limit
	if end > total {
		end = total
	}
	return &ItemsResponse{Items: merged[startIndex:end], TotalRecordCount: total}, nil
}

func (c *Client) getItemsSingle(ctx context.Context, baseURL string, creds Creds, q ItemsQuery, parentID string, startIndex, limit int) (*ItemsResponse, error) {
	userSeg, err := escapePathSegment(creds.UserID)
	if err != nil {
		return nil, fmt.Errorf("invalid user id: %w", err)
	}
	params := url.Values{}
	params.Set("Recursive", "true")
	params.Set("Fields", itemFieldsList)
	params.Set("StartIndex", strconv.Itoa(startIndex))
	params.Set("Limit", strconv.Itoa(limit))
	if len(q.IncludeItemTypes) > 0 {
		params.Set("IncludeItemTypes", strings.Join(q.IncludeItemTypes, ","))
	}
	if parentID != "" {
		params.Set("ParentId", parentID)
	}
	if term := strings.TrimSpace(q.SearchTerm); term != "" {
		params.Set("SearchTerm", term)
	}
	if pid := strings.TrimSpace(q.AnyProviderID); pid != "" {
		params.Set("AnyProviderIdEquals", pid)
	}
	sortBy := q.SortBy
	if sortBy == "" {
		sortBy = "SortName"
	}
	sortOrder := q.SortOrder
	if sortOrder == "" {
		sortOrder = "Ascending"
	}
	params.Set("SortBy", sortBy)
	params.Set("SortOrder", sortOrder)

	endpoint, err := joinURL(baseURL, "/Users/"+userSeg+"/Items", params)
	if err != nil {
		return nil, err
	}
	var resp ItemsResponse
	if err := c.doJSON(ctx, http.MethodGet, endpoint, c.userAuthHeader(creds), nil, "GetItems", &resp); err != nil {
		return nil, err
	}
	if resp.Items == nil {
		resp.Items = []Item{}
	}
	return &resp, nil
}

// GetItem fetches detailed metadata for a single Jellyfin item.
func (c *Client) GetItem(ctx context.Context, baseURL string, creds Creds, itemID string) (*Item, error) {
	if err := validateCreds(creds); err != nil {
		return nil, err
	}
	userSeg, err := escapePathSegment(creds.UserID)
	if err != nil {
		return nil, fmt.Errorf("invalid user id: %w", err)
	}
	itemSeg, err := escapePathSegment(itemID)
	if err != nil {
		return nil, fmt.Errorf("invalid item id: %w", err)
	}
	params := url.Values{}
	params.Set("Fields", itemFieldsDetail)
	endpoint, err := joinURL(baseURL, "/Users/"+userSeg+"/Items/"+itemSeg, params)
	if err != nil {
		return nil, err
	}
	var item Item
	if err := c.doJSON(ctx, http.MethodGet, endpoint, c.userAuthHeader(creds), nil, "GetItem", &item); err != nil {
		return nil, err
	}
	return &item, nil
}

// GetEpisodes lists episodes for a series (optionally scoped to a single season number).
func (c *Client) GetEpisodes(ctx context.Context, baseURL string, creds Creds, seriesID string, season *int) ([]Item, error) {
	if err := validateCreds(creds); err != nil {
		return nil, err
	}
	seriesSeg, err := escapePathSegment(seriesID)
	if err != nil {
		return nil, fmt.Errorf("invalid series id: %w", err)
	}
	params := url.Values{}
	params.Set("UserId", creds.UserID)
	params.Set("Fields", episodeFields)
	if season != nil {
		params.Set("Season", strconv.Itoa(*season))
	}
	endpoint, err := joinURL(baseURL, "/Shows/"+seriesSeg+"/Episodes", params)
	if err != nil {
		return nil, err
	}
	var resp ItemsResponse
	if err := c.doJSON(ctx, http.MethodGet, endpoint, c.userAuthHeader(creds), nil, "GetEpisodes", &resp); err != nil {
		return nil, err
	}
	if resp.Items == nil {
		return []Item{}, nil
	}
	return resp.Items, nil
}

// GetProviderIDIndex scans items visible under the user's Jellyfin permissions using only
// Fields=ProviderIds and returns a map of "<provider>:<lowercase-value>" -> Jellyfin item ID.
// Stock Jellyfin ignores Emby's AnyProviderIdEquals filter on /Items, so this index provides
// reliable IMDb/TMDb/TVDb resolution across all Jellyfin versions.
func (c *Client) GetProviderIDIndex(ctx context.Context, baseURL string, creds Creds, itemType string) (map[string]string, error) {
	if err := validateCreds(creds); err != nil {
		return nil, err
	}
	userSeg, err := escapePathSegment(creds.UserID)
	if err != nil {
		return nil, fmt.Errorf("invalid user id: %w", err)
	}
	if itemType == "" {
		itemType = "Movie"
	}

	index := make(map[string]string)
	startIndex := 0
	for page := 0; page < providerIndexMaxPg; page++ {
		params := url.Values{}
		params.Set("Recursive", "true")
		params.Set("IncludeItemTypes", itemType)
		params.Set("Fields", "ProviderIds")
		params.Set("StartIndex", strconv.Itoa(startIndex))
		params.Set("Limit", strconv.Itoa(providerIndexPage))

		endpoint, err := joinURL(baseURL, "/Users/"+userSeg+"/Items", params)
		if err != nil {
			return nil, err
		}
		var resp ItemsResponse
		if err := c.doJSON(ctx, http.MethodGet, endpoint, c.userAuthHeader(creds), nil, "GetProviderIDIndex", &resp); err != nil {
			return nil, err
		}
		for _, item := range resp.Items {
			for _, provider := range []string{"imdb", "tmdb", "tvdb"} {
				if val := strings.ToLower(item.ProviderID(provider)); val != "" {
					key := provider + ":" + val
					if _, exists := index[key]; !exists {
						index[key] = item.ID
					}
				}
			}
		}

		if len(resp.Items) == 0 {
			break
		}
		startIndex += len(resp.Items)
		if resp.TotalRecordCount > 0 {
			if startIndex >= resp.TotalRecordCount {
				break
			}
		} else if len(resp.Items) < providerIndexPage {
			break
		}
	}

	return index, nil
}

// FindItemByProviderID resolves an external ID (imdb, tmdb, tvdb) to a Jellyfin movie,
// series, or specific episode, strictly verifying ProviderIds and Season/Episode numbers.
// Tries AnyProviderIdEquals first (for compatible servers/plugins) and falls back to a
// lightweight paginated Fields=ProviderIds scan because stock Jellyfin ignores that filter.
func (c *Client) FindItemByProviderID(
	ctx context.Context,
	baseURL string,
	creds Creds,
	provider string,
	value string,
	itemType string,
	season *int,
	episode *int,
) (*Item, error) {
	provider = strings.ToLower(strings.TrimSpace(provider))
	value = strings.TrimSpace(value)
	if provider == "" || value == "" {
		return nil, ErrNotFound
	}
	if itemType == "" {
		if season != nil || episode != nil {
			itemType = "Series"
		} else {
			itemType = "Movie"
		}
	}

	// Fast path for servers/plugins that honor AnyProviderIdEquals.
	queries := []string{provider + "." + value, value}
	var matchedID string
	for _, anyID := range queries {
		resp, err := c.GetItems(ctx, baseURL, creds, ItemsQuery{
			IncludeItemTypes: []string{itemType},
			AnyProviderID:    anyID,
			Limit:            25,
		})
		if err != nil {
			return nil, err
		}
		for i := range resp.Items {
			cand := resp.Items[i]
			if strings.EqualFold(cand.ProviderID(provider), value) {
				matchedID = cand.ID
				if season == nil || episode == nil {
					return &cand, nil
				}
				break
			}
		}
		if matchedID != "" {
			break
		}
	}

	// Fallback for stock Jellyfin (which ignores AnyProviderIdEquals and returns unfiltered items).
	if matchedID == "" {
		idx, err := c.GetProviderIDIndex(ctx, baseURL, creds, itemType)
		if err != nil {
			return nil, err
		}
		id, ok := idx[provider+":"+strings.ToLower(value)]
		if !ok {
			return nil, ErrNotFound
		}
		matchedID = id
	}

	if season != nil && episode != nil {
		episodes, err := c.GetEpisodes(ctx, baseURL, creds, matchedID, season)
		if err != nil {
			return nil, err
		}
		for i := range episodes {
			ep := episodes[i]
			if ep.ParentIndexNumber != nil && *ep.ParentIndexNumber == *season &&
				ep.IndexNumber != nil && *ep.IndexNumber == *episode {
				return &ep, nil
			}
		}
		return nil, ErrNotFound
	}

	return c.GetItem(ctx, baseURL, creds, matchedID)
}

// GetPlaybackInfo fetches all MediaSources and a PlaySessionId for an item without starting playback.
func (c *Client) GetPlaybackInfo(ctx context.Context, baseURL string, creds Creds, itemID string) (*PlaybackInfo, error) {
	if err := validateCreds(creds); err != nil {
		return nil, err
	}
	itemSeg, err := escapePathSegment(itemID)
	if err != nil {
		return nil, fmt.Errorf("invalid item id: %w", err)
	}
	params := url.Values{}
	params.Set("UserId", creds.UserID)
	endpoint, err := joinURL(baseURL, "/Items/"+itemSeg+"/PlaybackInfo", params)
	if err != nil {
		return nil, err
	}

	reqBody := struct {
		UserID             string `json:"UserId"`
		AutoOpenLiveStream bool   `json:"AutoOpenLiveStream"`
	}{
		UserID:             creds.UserID,
		AutoOpenLiveStream: false,
	}

	var info PlaybackInfo
	if err := c.doJSON(ctx, http.MethodPost, endpoint, c.userAuthHeader(creds), reqBody, "GetPlaybackInfo", &info); err != nil {
		return nil, err
	}
	return &info, nil
}

// ReportPlaybackStart notifies Jellyfin that playback has begun (must only be called from media streaming paths).
func (c *Client) ReportPlaybackStart(ctx context.Context, baseURL string, creds Creds, report PlaybackReport) error {
	return c.postPlaybackEvent(ctx, baseURL, creds, "/Sessions/Playing", report, "ReportPlaybackStart")
}

// ReportPlaybackProgress sends a heartbeat update for an active playback session.
func (c *Client) ReportPlaybackProgress(ctx context.Context, baseURL string, creds Creds, report PlaybackReport) error {
	return c.postPlaybackEvent(ctx, baseURL, creds, "/Sessions/Playing/Progress", report, "ReportPlaybackProgress")
}

// ReportPlaybackStopped notifies Jellyfin that playback has stopped.
func (c *Client) ReportPlaybackStopped(ctx context.Context, baseURL string, creds Creds, report PlaybackReport) error {
	return c.postPlaybackEvent(ctx, baseURL, creds, "/Sessions/Playing/Stopped", report, "ReportPlaybackStopped")
}

// MarkItemPlayed marks an item as watched for the given Jellyfin user.
func (c *Client) MarkItemPlayed(ctx context.Context, baseURL string, creds Creds, itemID string) error {
	return c.setItemPlayedState(ctx, baseURL, creds, itemID, http.MethodPost, "MarkItemPlayed")
}

// MarkItemUnplayed clears the watched mark on an item for the given Jellyfin user.
func (c *Client) MarkItemUnplayed(ctx context.Context, baseURL string, creds Creds, itemID string) error {
	return c.setItemPlayedState(ctx, baseURL, creds, itemID, http.MethodDelete, "MarkItemUnplayed")
}

// GetUserWatchState fetches paginated movies and episodes with UserData plus a series ID -> ProviderIds map
// strictly under the given user's Jellyfin credentials. Never calls /Sessions/Playing.
func (c *Client) GetUserWatchState(ctx context.Context, baseURL string, creds Creds) ([]Item, map[string]map[string]string, error) {
	if err := validateCreds(creds); err != nil {
		return nil, nil, err
	}
	userSeg, err := escapePathSegment(creds.UserID)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid user id: %w", err)
	}

	seriesProviders := make(map[string]map[string]string)
	startIndex := 0
	for page := 0; page < providerIndexMaxPg; page++ {
		params := url.Values{}
		params.Set("Recursive", "true")
		params.Set("IncludeItemTypes", "Series")
		params.Set("Fields", "ProviderIds")
		params.Set("StartIndex", strconv.Itoa(startIndex))
		params.Set("Limit", strconv.Itoa(providerIndexPage))
		endpoint, err := joinURL(baseURL, "/Users/"+userSeg+"/Items", params)
		if err != nil {
			return nil, nil, err
		}
		var resp ItemsResponse
		if err := c.doJSON(ctx, http.MethodGet, endpoint, c.userAuthHeader(creds), nil, "GetUserWatchStateSeries", &resp); err != nil {
			return nil, nil, err
		}
		for _, s := range resp.Items {
			if len(s.ProviderIDs) > 0 {
				seriesProviders[s.ID] = s.ProviderIDs
			}
		}
		if len(resp.Items) == 0 {
			break
		}
		startIndex += len(resp.Items)
		if resp.TotalRecordCount > 0 {
			if startIndex >= resp.TotalRecordCount {
				break
			}
		} else if len(resp.Items) < providerIndexPage {
			break
		}
	}

	var items []Item
	startIndex = 0
	for page := 0; page < providerIndexMaxPg; page++ {
		params := url.Values{}
		params.Set("Recursive", "true")
		params.Set("IncludeItemTypes", "Movie,Episode")
		params.Set("Fields", "ProviderIds,UserData,RunTimeTicks,ParentIndexNumber,IndexNumber,SeriesId,SeriesName")
		params.Set("StartIndex", strconv.Itoa(startIndex))
		params.Set("Limit", strconv.Itoa(providerIndexPage))
		endpoint, err := joinURL(baseURL, "/Users/"+userSeg+"/Items", params)
		if err != nil {
			return nil, nil, err
		}
		var resp ItemsResponse
		if err := c.doJSON(ctx, http.MethodGet, endpoint, c.userAuthHeader(creds), nil, "GetUserWatchState", &resp); err != nil {
			return nil, nil, err
		}
		items = append(items, resp.Items...)
		if len(resp.Items) == 0 {
			break
		}
		startIndex += len(resp.Items)
		if resp.TotalRecordCount > 0 {
			if startIndex >= resp.TotalRecordCount {
				break
			}
		} else if len(resp.Items) < providerIndexPage {
			break
		}
	}

	return items, seriesProviders, nil
}

// UpdateItemUserData updates persisted watched/resume state on an item without triggering live playback reporting.
func (c *Client) UpdateItemUserData(ctx context.Context, baseURL string, creds Creds, itemID string, update UserDataUpdate) error {
	if err := validateCreds(creds); err != nil {
		return err
	}
	userSeg, err := escapePathSegment(creds.UserID)
	if err != nil {
		return fmt.Errorf("invalid user id: %w", err)
	}
	itemSeg, err := escapePathSegment(itemID)
	if err != nil {
		return fmt.Errorf("invalid item id: %w", err)
	}
	endpoint, err := joinURL(baseURL, "/Users/"+userSeg+"/Items/"+itemSeg+"/UserData", nil)
	if err != nil {
		return err
	}
	return c.doJSON(ctx, http.MethodPost, endpoint, c.userAuthHeader(creds), update, "UpdateItemUserData", nil)
}

func (c *Client) setItemPlayedState(ctx context.Context, baseURL string, creds Creds, itemID, method, op string) error {
	if err := validateCreds(creds); err != nil {
		return err
	}
	userSeg, err := escapePathSegment(creds.UserID)
	if err != nil {
		return fmt.Errorf("invalid user id: %w", err)
	}
	itemSeg, err := escapePathSegment(itemID)
	if err != nil {
		return fmt.Errorf("invalid item id: %w", err)
	}
	endpoint, err := joinURL(baseURL, "/Users/"+userSeg+"/PlayedItems/"+itemSeg, nil)
	if err != nil {
		return err
	}
	return c.doJSON(ctx, method, endpoint, c.userAuthHeader(creds), nil, op, nil)
}

func (c *Client) postPlaybackEvent(ctx context.Context, baseURL string, creds Creds, route string, report PlaybackReport, op string) error {
	if err := validateCreds(creds); err != nil {
		return err
	}
	if _, err := escapePathSegment(report.ItemID); err != nil {
		return fmt.Errorf("invalid item id: %w", err)
	}
	endpoint, err := joinURL(baseURL, route, nil)
	if err != nil {
		return err
	}
	return c.doJSON(ctx, http.MethodPost, endpoint, c.userAuthHeader(creds), report, op, nil)
}

func (c *Client) userAuthHeader(creds Creds) string {
	return BuildAuthHeader(c.version, creds.DeviceID, creds.DeviceName, creds.AccessToken)
}

func (c *Client) doJSON(ctx context.Context, method, endpoint, authHeader string, body any, op string, out any) error {
	var bodyReader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encode %s request: %w", op, err)
		}
		bodyReader = bytes.NewReader(encoded)
	}

	req, err := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
	if err != nil {
		return fmt.Errorf("build %s request: %w", op, err)
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("jellyfin %s request failed: %w", op, err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusUnauthorized:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return ErrUnauthorized
	case http.StatusNotFound:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return ErrNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return &APIError{StatusCode: resp.StatusCode, Operation: op}
	}

	if out == nil || resp.StatusCode == http.StatusNoContent {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil
	}

	limited := io.LimitReader(resp.Body, maxJSONBodyBytes)
	if err := json.NewDecoder(limited).Decode(out); err != nil {
		return fmt.Errorf("decode jellyfin %s response: %w", op, err)
	}
	return nil
}

func validateCreds(creds Creds) error {
	if strings.TrimSpace(creds.UserID) == "" || creds.AccessToken == "" || strings.TrimSpace(creds.DeviceID) == "" {
		return errors.New("incomplete per-user jellyfin credentials")
	}
	return nil
}

func joinURL(baseURL, route string, params url.Values) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return "", errors.New("jellyfin base URL must not be empty")
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("invalid jellyfin base URL")
	}
	full := base + route
	if len(params) > 0 {
		full += "?" + params.Encode()
	}
	return full, nil
}

func escapePathSegment(seg string) (string, error) {
	seg = strings.TrimSpace(seg)
	if seg == "" || seg == "." || seg == ".." || strings.ContainsAny(seg, `/\`) || strings.ContainsRune(seg, 0) {
		return "", errors.New("unsafe path segment")
	}
	return url.PathEscape(seg), nil
}
