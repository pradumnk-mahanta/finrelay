package seerr

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/pradumnk-mahanta/finrelay/src/jellyfin"
)

const (
	defaultHTTPTimeout    = 15 * time.Second
	maxJSONBodyBytes      = 8 << 20 // 8 MiB safeguard
	maxSafeErrorMsgLength = 200

	// MediaInfo status codes returned by Seerr (Overseerr/Jellyseerr).
	MediaStatusUnknown    = 1
	MediaStatusPending    = 2
	MediaStatusProcessing = 3
	MediaStatusPartial    = 4
	MediaStatusAvailable  = 5
	MediaStatusDeleted    = 6
)

var (
	// ErrUnauthorized indicates Seerr rejected X-Api-Key (HTTP 401).
	ErrUnauthorized = errors.New("seerr unauthorized")
	// ErrForbidden indicates the mapped Seerr user lacks permission or exceeded quota (HTTP 403).
	ErrForbidden = errors.New("seerr forbidden or quota exceeded")
	// ErrNotFound indicates the requested item or user was not found in Seerr (HTTP 404).
	ErrNotFound = errors.New("seerr resource not found")
	// ErrConflict indicates Seerr already has a matching request (HTTP 409).
	ErrConflict = errors.New("seerr request already exists")
)

// APIError wraps a non-2xx Seerr response without exposing API keys.
type APIError struct {
	StatusCode int
	Operation  string
	Message    string
}

func (e *APIError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("seerr %s failed with HTTP %d: %s", e.Operation, e.StatusCode, e.Message)
	}
	return fmt.Sprintf("seerr %s failed with HTTP %d", e.Operation, e.StatusCode)
}

// StatusInfo models GET /api/v1/status.
type StatusInfo struct {
	Version string `json:"version"`
}

// SeerrUser models GET /api/v1/user/jellyfin/{jellyfinUserId}.
type SeerrUser struct {
	ID               int    `json:"id"`
	Email            string `json:"email"`
	DisplayName      string `json:"displayName"`
	JellyfinUsername string `json:"jellyfinUsername"`
	JellyfinUserID   string `json:"jellyfinUserId"`
}

// SeasonInfo models per-season availability inside mediaInfo.seasons.
type SeasonInfo struct {
	SeasonNumber int `json:"seasonNumber"`
	Status       int `json:"status"`
	Status4K     int `json:"status4k"`
}

// MediaInfo models availability metadata on Seerr movie/tv responses.
type MediaInfo struct {
	ID       int          `json:"id"`
	Status   int          `json:"status"`
	Status4K int          `json:"status4k"`
	Seasons  []SeasonInfo `json:"seasons"`
}

// ExternalIDs holds IMDb/TVDb cross-references returned by Seerr detail endpoints.
type ExternalIDs struct {
	IMDbID string `json:"imdbId"`
	TVDbID int    `json:"tvdbId"`
}

// MediaDetail models GET /api/v1/movie/{tmdbId} and GET /api/v1/tv/{tmdbId}.
type MediaDetail struct {
	ID               int          `json:"id"`
	Title            string       `json:"title"`
	Name             string       `json:"name"`
	ReleaseDate      string       `json:"releaseDate"`
	FirstAirDate     string       `json:"firstAirDate"`
	NumberOfSeasons  int          `json:"numberOfSeasons"`
	ExternalIDs      *ExternalIDs `json:"externalIds"`
	MediaInfo        *MediaInfo   `json:"mediaInfo"`
}

// DisplayTitle returns the movie title or TV series name.
func (m MediaDetail) DisplayTitle() string {
	if strings.TrimSpace(m.Title) != "" {
		return strings.TrimSpace(m.Title)
	}
	return strings.TrimSpace(m.Name)
}

// SearchResult models a candidate item from GET /api/v1/search.
type SearchResult struct {
	ID           int    `json:"id"`
	MediaType    string `json:"mediaType"`
	Title        string `json:"title"`
	Name         string `json:"name"`
	ReleaseDate  string `json:"releaseDate"`
	FirstAirDate string `json:"firstAirDate"`
}

// Year returns the 4-digit release or first-air year, or 0 if unavailable.
func (r SearchResult) Year() int {
	raw := r.ReleaseDate
	if raw == "" {
		raw = r.FirstAirDate
	}
	if len(raw) >= 4 {
		if y, err := strconv.Atoi(raw[:4]); err == nil {
			return y
		}
	}
	return 0
}

// CreateRequestInput describes a per-user media request sent to POST /api/v1/request.
// serverId, profileId, rootFolder, and languageProfileId are intentionally omitted so Seerr
// applies its own default Radarr/Sonarr configuration.
type CreateRequestInput struct {
	MediaType string `json:"mediaType"` // "movie" or "tv"
	MediaID   int    `json:"mediaId"`
	Seasons   any    `json:"seasons,omitempty"` // []int or "all" for TV
	Is4K      bool   `json:"is4k"`
	UserID    int    `json:"userId"`
}

// RequestResponse models the subset of POST /api/v1/request returned on 201 Created.
type RequestResponse struct {
	ID     int `json:"id"`
	Status int `json:"status"`
}

// Client communicates with Seerr (Overseerr/Jellyseerr) using an encrypted API key plus
// strictly per-user X-Api-User attribution on user-scoped calls.
type Client struct {
	httpClient *http.Client
}

// NewClient constructs a Seerr HTTP client with same-origin redirect protection.
func NewClient(httpClient *http.Client) *Client {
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
	return &Client{httpClient: httpClient}
}

// GetStatus verifies reachability and API version via GET /api/v1/status.
func (c *Client) GetStatus(ctx context.Context, baseURL, apiKey string) (*StatusInfo, error) {
	endpoint, err := joinURL(baseURL, "/api/v1/status", nil)
	if err != nil {
		return nil, err
	}
	var out StatusInfo
	if err := c.doJSON(ctx, http.MethodGet, endpoint, apiKey, 0, nil, "GetStatus", &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetUserByJellyfinID auto-discovers a Seerr user's numeric ID from their Jellyfin user ID.
func (c *Client) GetUserByJellyfinID(ctx context.Context, baseURL, apiKey, jellyfinUserID string) (*SeerrUser, error) {
	jfSeg := strings.TrimSpace(jellyfinUserID)
	if jfSeg == "" || strings.ContainsAny(jfSeg, `/\`) || jfSeg == "." || jfSeg == ".." {
		return nil, errors.New("invalid jellyfin user id")
	}
	endpoint, err := joinURL(baseURL, "/api/v1/user/jellyfin/"+url.PathEscape(jfSeg), nil)
	if err != nil {
		return nil, err
	}
	var out SeerrUser
	if err := c.doJSON(ctx, http.MethodGet, endpoint, apiKey, 0, nil, "GetUserByJellyfinID", &out); err != nil {
		return nil, err
	}
	if out.ID <= 0 {
		return nil, ErrNotFound
	}
	return &out, nil
}

// GetMovie fetches movie metadata, external IDs, and mediaInfo status from Seerr.
func (c *Client) GetMovie(ctx context.Context, baseURL, apiKey string, seerrUserID, tmdbID int) (*MediaDetail, error) {
	if tmdbID <= 0 {
		return nil, errors.New("tmdbID must be positive")
	}
	endpoint, err := joinURL(baseURL, "/api/v1/movie/"+strconv.Itoa(tmdbID), nil)
	if err != nil {
		return nil, err
	}
	var out MediaDetail
	if err := c.doJSON(ctx, http.MethodGet, endpoint, apiKey, seerrUserID, nil, "GetMovie", &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetTV fetches TV series metadata, external IDs, and per-season mediaInfo status from Seerr.
func (c *Client) GetTV(ctx context.Context, baseURL, apiKey string, seerrUserID, tmdbID int) (*MediaDetail, error) {
	if tmdbID <= 0 {
		return nil, errors.New("tmdbID must be positive")
	}
	endpoint, err := joinURL(baseURL, "/api/v1/tv/"+strconv.Itoa(tmdbID), nil)
	if err != nil {
		return nil, err
	}
	var out MediaDetail
	if err := c.doJSON(ctx, http.MethodGet, endpoint, apiKey, seerrUserID, nil, "GetTV", &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Search queries Seerr's search endpoint (used only for verified zero-key IMDb->TMDb fallback).
func (c *Client) Search(ctx context.Context, baseURL, apiKey, query string) ([]SearchResult, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return []SearchResult{}, nil
	}
	params := url.Values{}
	params.Set("query", query)
	params.Set("page", "1")
	endpoint, err := joinURL(baseURL, "/api/v1/search", params)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Results []SearchResult `json:"results"`
	}
	if err := c.doJSON(ctx, http.MethodGet, endpoint, apiKey, 0, nil, "Search", &resp); err != nil {
		return nil, err
	}
	if resp.Results == nil {
		return []SearchResult{}, nil
	}
	return resp.Results, nil
}

// CreateRequest submits a media request strictly attributed to seerrUserID (both X-Api-User
// header and body userId). Never falls back to admin/owner user 1.
func (c *Client) CreateRequest(ctx context.Context, baseURL, apiKey string, seerrUserID int, req CreateRequestInput) (*RequestResponse, error) {
	if seerrUserID <= 0 {
		return nil, errors.New("seerr user ID is required for request attribution")
	}
	if req.MediaID <= 0 {
		return nil, errors.New("mediaId must be positive")
	}
	if req.MediaType != "movie" && req.MediaType != "tv" {
		return nil, fmt.Errorf("invalid mediaType %q", req.MediaType)
	}
	req.UserID = seerrUserID
	endpoint, err := joinURL(baseURL, "/api/v1/request", nil)
	if err != nil {
		return nil, err
	}
	var out RequestResponse
	if err := c.doJSON(ctx, http.MethodPost, endpoint, apiKey, seerrUserID, req, "CreateRequest", &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) doJSON(ctx context.Context, method, endpoint, apiKey string, seerrUserID int, body any, op string, out any) error {
	if strings.TrimSpace(apiKey) == "" {
		return errors.New("seerr api key must not be empty")
	}
	var bodyReader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encode seerr %s request: %w", op, err)
		}
		bodyReader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
	if err != nil {
		return fmt.Errorf("build seerr %s request: %w", op, err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Api-Key", apiKey)
	if seerrUserID > 0 {
		req.Header.Set("X-Api-User", strconv.Itoa(seerrUserID))
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("seerr %s request failed: %w", op, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		rawErr, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		msg := extractErrorMessage(rawErr)
		switch resp.StatusCode {
		case http.StatusUnauthorized:
			return ErrUnauthorized
		case http.StatusForbidden:
			return ErrForbidden
		case http.StatusNotFound:
			return ErrNotFound
		case http.StatusConflict:
			return ErrConflict
		default:
			return &APIError{StatusCode: resp.StatusCode, Operation: op, Message: msg}
		}
	}

	if out == nil || resp.StatusCode == http.StatusNoContent {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil
	}
	limited := io.LimitReader(resp.Body, maxJSONBodyBytes)
	if err := json.NewDecoder(limited).Decode(out); err != nil {
		return fmt.Errorf("decode seerr %s response: %w", op, err)
	}
	return nil
}

func extractErrorMessage(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	var obj struct {
		Message string `json:"message"`
		Error   string `json:"error"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return ""
	}
	msg := obj.Message
	if msg == "" {
		msg = obj.Error
	}
	msg = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(msg, "\r", " "), "\n", " "))
	if len(msg) > maxSafeErrorMsgLength {
		msg = msg[:maxSafeErrorMsgLength]
	}
	return msg
}

func joinURL(baseURL, route string, params url.Values) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return "", errors.New("seerr base URL must not be empty")
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", errors.New("invalid seerr base URL")
	}
	full := base + route
	if len(params) > 0 {
		full += "?" + params.Encode()
	}
	return full, nil
}
