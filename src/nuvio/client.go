package nuvio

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
	// DefaultBaseURL is the official Nuvio Supabase API origin.
	DefaultBaseURL = "https://api.nuvio.tv"
	// DefaultAnonKey is Nuvio's public client publishable key required by Supabase's Kong
	// gateway on api.nuvio.tv. Custom self-hosted URLs must supply their own anon key.
	DefaultAnonKey = "sb_publishable_1Clq8rlTVACkdcZuqr6_AD__xUUC_EN"

	defaultHTTPTimeout    = 20 * time.Second
	maxJSONBodyBytes      = 16 << 20 // 16 MiB safeguard
	defaultWatchedPageSz  = 200
	maxWatchedPages       = 100
	DefaultProgressLimit  = 500
	maxSafeErrorMsgLength = 200
)

var (
	// ErrUnauthorized indicates Nuvio rejected the user's credentials, access token, or refresh token.
	ErrUnauthorized = errors.New("nuvio unauthorized")
	// ErrInvalidAPIKey indicates Supabase's gateway rejected a missing or invalid apikey header.
	ErrInvalidAPIKey = errors.New("nuvio rejected supabase api key")
	// ErrRefreshTokenUsed indicates a single-use rotating refresh token was already consumed.
	ErrRefreshTokenUsed = errors.New("nuvio refresh token already used")
)

// APIError wraps a non-2xx HTTP response from Nuvio's Supabase backend without leaking tokens or passwords.
type APIError struct {
	StatusCode int
	Operation  string
	Message    string
	err        error
}

func (e *APIError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("nuvio %s failed with HTTP %d: %s", e.Operation, e.StatusCode, e.Message)
	}
	return fmt.Sprintf("nuvio %s failed with HTTP %d", e.Operation, e.StatusCode)
}

func (e *APIError) Unwrap() error {
	return e.err
}

// TokenResult holds tokens returned by Supabase password or refresh-token grants.
type TokenResult struct {
	AccessToken  string
	RefreshToken string
	ExpiresAt    time.Time
	Email        string
}

// Profile represents a Nuvio account profile slot (1-6).
type Profile struct {
	ID           string `json:"id"`
	UserID       string `json:"user_id"`
	ProfileIndex int    `json:"profile_index"`
	Name         string `json:"name"`
}

// WatchedItem represents a movie or episode row from sync_pull_watched_items.
type WatchedItem struct {
	ContentID   string `json:"content_id"`
	ContentType string `json:"content_type"`
	Season      *int   `json:"season,omitempty"`
	Episode     *int   `json:"episode,omitempty"`
	WatchedAt   int64  `json:"watched_at"`
}

// WatchedKey identifies a watched row for sync_delete_watched_items.
type WatchedKey struct {
	ContentID   string `json:"content_id"`
	ContentType string `json:"content_type"`
	Season      *int   `json:"season,omitempty"`
	Episode     *int   `json:"episode,omitempty"`
}

// WatchProgress represents a resume-position row from sync_pull_watch_progress.
type WatchProgress struct {
	ProgressKey string `json:"progress_key,omitempty"`
	ContentID   string `json:"content_id"`
	ContentType string `json:"content_type"`
	Season      *int   `json:"season,omitempty"`
	Episode     *int   `json:"episode,omitempty"`
	Position    int64  `json:"position"`
	Duration    int64  `json:"duration"`
	LastWatched int64  `json:"last_watched"`
}

// Client communicates with Nuvio's unofficial Supabase Auth + PostgREST RPC endpoints.
type Client struct {
	httpClient *http.Client
	now        func() time.Time
}

// NewClient constructs a Nuvio HTTP client with same-origin redirect protection.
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
	return &Client{
		httpClient: httpClient,
		now:        time.Now,
	}
}

// SignIn exchanges email and password for Supabase access and single-use refresh tokens.
// Passwords are sent only in the request body and never persisted or logged.
func (c *Client) SignIn(ctx context.Context, baseURL, anonKey, email, password string) (*TokenResult, error) {
	email = strings.TrimSpace(email)
	if email == "" || password == "" {
		return nil, errors.New("email and password must not be empty")
	}
	endpoint, err := joinURL(baseURL, "/auth/v1/token", url.Values{"grant_type": {"password"}})
	if err != nil {
		return nil, err
	}
	payload := struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}{
		Email:    email,
		Password: password,
	}
	return c.doTokenRequest(ctx, endpoint, anonKey, payload, "SignIn")
}

// Refresh rotates a single-use Supabase refresh token into a fresh access/refresh token pair.
func (c *Client) Refresh(ctx context.Context, baseURL, anonKey, refreshToken string) (*TokenResult, error) {
	if refreshToken == "" {
		return nil, ErrUnauthorized
	}
	endpoint, err := joinURL(baseURL, "/auth/v1/token", url.Values{"grant_type": {"refresh_token"}})
	if err != nil {
		return nil, err
	}
	payload := struct {
		RefreshToken string `json:"refresh_token"`
	}{
		RefreshToken: refreshToken,
	}
	return c.doTokenRequest(ctx, endpoint, anonKey, payload, "Refresh")
}

func (c *Client) doTokenRequest(ctx context.Context, endpoint, anonKey string, payload any, op string) (*TokenResult, error) {
	var resp struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
		ExpiresAt    int64  `json:"expires_at"`
		User         struct {
			Email string `json:"email"`
		} `json:"user"`
	}
	if err := c.doJSON(ctx, http.MethodPost, endpoint, anonKey, "", payload, op, &resp); err != nil {
		return nil, err
	}
	if resp.AccessToken == "" || resp.RefreshToken == "" {
		return nil, fmt.Errorf("nuvio %s returned incomplete tokens", op)
	}
	var expiresAt time.Time
	if resp.ExpiresAt > 0 {
		expiresAt = time.Unix(resp.ExpiresAt, 0).UTC()
	} else if resp.ExpiresIn > 0 {
		expiresAt = c.now().UTC().Add(time.Duration(resp.ExpiresIn) * time.Second)
	} else {
		expiresAt = c.now().UTC().Add(time.Hour)
	}
	return &TokenResult{
		AccessToken:  resp.AccessToken,
		RefreshToken: resp.RefreshToken,
		ExpiresAt:    expiresAt,
		Email:        resp.User.Email,
	}, nil
}

// PullProfiles retrieves the profiles (1-6) belonging to the authenticated Nuvio account.
func (c *Client) PullProfiles(ctx context.Context, baseURL, anonKey, accessToken string) ([]Profile, error) {
	endpoint, err := joinURL(baseURL, "/rest/v1/rpc/sync_pull_profiles", nil)
	if err != nil {
		return nil, err
	}
	var out []Profile
	if err := c.doJSON(ctx, http.MethodPost, endpoint, anonKey, accessToken, map[string]any{}, "PullProfiles", &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = []Profile{}
	}
	return out, nil
}

// PullWatchedItems paginates sync_pull_watched_items to exhaustion for the given profile index.
func (c *Client) PullWatchedItems(ctx context.Context, baseURL, anonKey, accessToken string, profileID int) ([]WatchedItem, error) {
	endpoint, err := joinURL(baseURL, "/rest/v1/rpc/sync_pull_watched_items", nil)
	if err != nil {
		return nil, err
	}
	var all []WatchedItem
	for page := 1; page <= maxWatchedPages; page++ {
		body := struct {
			ProfileID int `json:"p_profile_id"`
			Page      int `json:"p_page"`
			PageSize  int `json:"p_page_size"`
		}{
			ProfileID: profileID,
			Page:      page,
			PageSize:  defaultWatchedPageSz,
		}
		var rawRows []rawWatchedItem
		if err := c.doJSON(ctx, http.MethodPost, endpoint, anonKey, accessToken, body, "PullWatchedItems", &rawRows); err != nil {
			return nil, err
		}
		for _, r := range rawRows {
			all = append(all, r.normalize())
		}
		if len(rawRows) < defaultWatchedPageSz {
			break
		}
	}
	return all, nil
}

// PullWatchProgress calls sync_pull_watch_progress without p_offset (which returns 404 on PostgREST).
func (c *Client) PullWatchProgress(ctx context.Context, baseURL, anonKey, accessToken string, profileID, limit int) ([]WatchProgress, error) {
	if limit <= 0 {
		limit = DefaultProgressLimit
	}
	endpoint, err := joinURL(baseURL, "/rest/v1/rpc/sync_pull_watch_progress", nil)
	if err != nil {
		return nil, err
	}
	body := struct {
		ProfileID int `json:"p_profile_id"`
		Limit     int `json:"p_limit"`
	}{
		ProfileID: profileID,
		Limit:     limit,
	}
	var rawRows []rawWatchProgress
	if err := c.doJSON(ctx, http.MethodPost, endpoint, anonKey, accessToken, body, "PullWatchProgress", &rawRows); err != nil {
		return nil, err
	}
	out := make([]WatchProgress, 0, len(rawRows))
	for _, r := range rawRows {
		out = append(out, r.normalize())
	}
	return out, nil
}

// PushWatchedItems upserts watched movie/episode records into the user's Nuvio profile.
func (c *Client) PushWatchedItems(ctx context.Context, baseURL, anonKey, accessToken string, profileID int, items []WatchedItem) error {
	if len(items) == 0 {
		return nil
	}
	endpoint, err := joinURL(baseURL, "/rest/v1/rpc/sync_push_watched_items", nil)
	if err != nil {
		return err
	}
	body := struct {
		ProfileID int           `json:"p_profile_id"`
		Items     []WatchedItem `json:"p_items"`
	}{
		ProfileID: profileID,
		Items:     items,
	}
	return c.doJSON(ctx, http.MethodPost, endpoint, anonKey, accessToken, body, "PushWatchedItems", nil)
}

// DeleteWatchedItems removes specific watched entries from the user's Nuvio profile.
func (c *Client) DeleteWatchedItems(ctx context.Context, baseURL, anonKey, accessToken string, profileID int, keys []WatchedKey) error {
	if len(keys) == 0 {
		return nil
	}
	endpoint, err := joinURL(baseURL, "/rest/v1/rpc/sync_delete_watched_items", nil)
	if err != nil {
		return err
	}
	body := struct {
		ProfileID int          `json:"p_profile_id"`
		Keys      []WatchedKey `json:"p_keys"`
	}{
		ProfileID: profileID,
		Keys:      keys,
	}
	return c.doJSON(ctx, http.MethodPost, endpoint, anonKey, accessToken, body, "DeleteWatchedItems", nil)
}

// PushWatchProgress upserts resume-position entries into the user's Nuvio profile.
func (c *Client) PushWatchProgress(ctx context.Context, baseURL, anonKey, accessToken string, profileID int, entries []WatchProgress) error {
	if len(entries) == 0 {
		return nil
	}
	endpoint, err := joinURL(baseURL, "/rest/v1/rpc/sync_push_watch_progress", nil)
	if err != nil {
		return err
	}
	body := struct {
		ProfileID int             `json:"p_profile_id"`
		Entries   []WatchProgress `json:"p_entries"`
	}{
		ProfileID: profileID,
		Entries:   entries,
	}
	return c.doJSON(ctx, http.MethodPost, endpoint, anonKey, accessToken, body, "PushWatchProgress", nil)
}

// DeleteWatchProgress clears a single resume-position row by progress_key.
func (c *Client) DeleteWatchProgress(ctx context.Context, baseURL, anonKey, accessToken string, profileID int, progressKey string) error {
	progressKey = strings.TrimSpace(progressKey)
	if progressKey == "" {
		return nil
	}
	endpoint, err := joinURL(baseURL, "/rest/v1/rpc/sync_delete_watch_progress", nil)
	if err != nil {
		return err
	}
	body := struct {
		ProfileID   int    `json:"p_profile_id"`
		ProgressKey string `json:"p_progress_key"`
	}{
		ProfileID:   profileID,
		ProgressKey: progressKey,
	}
	return c.doJSON(ctx, http.MethodPost, endpoint, anonKey, accessToken, body, "DeleteWatchProgress", nil)
}

func (c *Client) doJSON(ctx context.Context, method, endpoint, anonKey, accessToken string, body any, op string, out any) error {
	var bodyReader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encode nuvio %s request: %w", op, err)
		}
		bodyReader = bytes.NewReader(encoded)
	}

	req, err := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
	if err != nil {
		return fmt.Errorf("build nuvio %s request: %w", op, err)
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if effKey := effectiveAnonKey(endpoint, anonKey); effKey != "" {
		req.Header.Set("apikey", effKey)
	}
	if accessToken != "" {
		req.Header.Set("Authorization", "Bearer "+accessToken)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("nuvio %s request failed: %w", op, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		rawErr, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		code, msg := parseErrorPayload(rawErr)
		codeLow := strings.ToLower(code)
		msgLow := strings.ToLower(msg)
		if isAPIKeyError(resp.StatusCode, resp.Header.Get("WWW-Authenticate"), msgLow) {
			return &APIError{
				StatusCode: resp.StatusCode,
				Operation:  op,
				Message:    sanitizeErrorMessage(msg),
				err:        ErrInvalidAPIKey,
			}
		}
		if codeLow == "refresh_token_already_used" || strings.Contains(msgLow, "refresh_token_already_used") || strings.Contains(msgLow, "already used") {
			return ErrRefreshTokenUsed
		}
		if resp.StatusCode == http.StatusUnauthorized ||
			codeLow == "invalid_grant" ||
			codeLow == "invalid_credentials" ||
			codeLow == "refresh_token_not_found" ||
			strings.Contains(msgLow, "invalid login credentials") ||
			strings.Contains(msgLow, "invalid refresh token") {
			return ErrUnauthorized
		}
		return &APIError{
			StatusCode: resp.StatusCode,
			Operation:  op,
			Message:    sanitizeErrorMessage(msg),
		}
	}

	if out == nil || resp.StatusCode == http.StatusNoContent {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil
	}
	limited := io.LimitReader(resp.Body, maxJSONBodyBytes)
	if err := json.NewDecoder(limited).Decode(out); err != nil {
		return fmt.Errorf("decode nuvio %s response: %w", op, err)
	}
	return nil
}

func parseErrorPayload(raw []byte) (string, string) {
	if len(raw) == 0 {
		return "", ""
	}
	var obj struct {
		ErrorCode string `json:"error_code"`
		Error     string `json:"error"`
		Message   string `json:"message"`
		Msg       string `json:"msg"`
		Desc      string `json:"error_description"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return "", ""
	}
	code := obj.ErrorCode
	if code == "" {
		code = obj.Error
	}
	msg := obj.Message
	if msg == "" {
		msg = obj.Msg
	}
	if msg == "" {
		msg = obj.Desc
	}
	return code, msg
}

func sanitizeErrorMessage(msg string) string {
	msg = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(msg, "\r", " "), "\n", " "))
	if len(msg) > maxSafeErrorMsgLength {
		msg = msg[:maxSafeErrorMsgLength]
	}
	return msg
}

func effectiveAnonKey(endpoint, anonKey string) string {
	if trimmed := strings.TrimSpace(anonKey); trimmed != "" {
		return trimmed
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return ""
	}
	if strings.EqualFold(u.Scheme, "https") && strings.EqualFold(u.Hostname(), "api.nuvio.tv") && (u.Port() == "" || u.Port() == "443") {
		return DefaultAnonKey
	}
	return ""
}

func isAPIKeyError(statusCode int, wwwAuth, msgLow string) bool {
	if strings.Contains(msgLow, "no api key") || strings.Contains(msgLow, "invalid api key") {
		return true
	}
	// Kong responds to missing/invalid apikey headers with 401 and "WWW-Authenticate: Key".
	if statusCode == http.StatusUnauthorized {
		auth := strings.ToLower(strings.TrimSpace(wwwAuth))
		return auth == "key" || strings.HasPrefix(auth, "key ") || strings.HasPrefix(auth, "key,")
	}
	return false
}

func joinURL(baseURL, route string, params url.Values) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return "", errors.New("nuvio base URL must not be empty")
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", errors.New("invalid nuvio base URL")
	}
	full := base + route
	if len(params) > 0 {
		full += "?" + params.Encode()
	}
	return full, nil
}

type rawWatchedItem struct {
	ContentID   string `json:"content_id"`
	ContentType string `json:"content_type"`
	Season      *int   `json:"season"`
	Episode     *int   `json:"episode"`
	WatchedAt   any    `json:"watched_at"`
}

func (r rawWatchedItem) normalize() WatchedItem {
	return WatchedItem{
		ContentID:   strings.TrimSpace(r.ContentID),
		ContentType: strings.ToLower(strings.TrimSpace(r.ContentType)),
		Season:      r.Season,
		Episode:     r.Episode,
		WatchedAt:   parseFlexibleTimestampMs(r.WatchedAt),
	}
}

type rawWatchProgress struct {
	ProgressKey string `json:"progress_key"`
	ContentID   string `json:"content_id"`
	ContentType string `json:"content_type"`
	Season      *int   `json:"season"`
	Episode     *int   `json:"episode"`
	Position    int64  `json:"position"`
	Duration    int64  `json:"duration"`
	LastWatched any    `json:"last_watched"`
}

func (r rawWatchProgress) normalize() WatchProgress {
	return WatchProgress{
		ProgressKey: strings.TrimSpace(r.ProgressKey),
		ContentID:   strings.TrimSpace(r.ContentID),
		ContentType: strings.ToLower(strings.TrimSpace(r.ContentType)),
		Season:      r.Season,
		Episode:     r.Episode,
		Position:    r.Position,
		Duration:    r.Duration,
		LastWatched: parseFlexibleTimestampMs(r.LastWatched),
	}
}

func parseFlexibleTimestampMs(val any) int64 {
	switch v := val.(type) {
	case float64:
		n := int64(v)
		// Treat values smaller than 1e11 as epoch seconds.
		if n > 0 && n < 100_000_000_000 {
			return n * 1000
		}
		return n
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return 0
		}
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			return t.UTC().UnixMilli()
		}
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			return t.UTC().UnixMilli()
		}
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			if n > 0 && n < 100_000_000_000 {
				return n * 1000
			}
			return n
		}
	}
	return 0
}
