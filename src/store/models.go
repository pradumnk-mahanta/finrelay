package store

import (
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"
)

var (
	// ErrNotFound is returned when a requested record does not exist (or is disabled on token lookup).
	ErrNotFound = errors.New("record not found")
	// ErrConflict is returned on uniqueness or referential-integrity conflicts.
	ErrConflict = errors.New("record conflict")
)

// DeliveryMode controls whether media bytes pass through FinRelay or straight from Jellyfin.
type DeliveryMode string

const (
	DeliveryModeProxied DeliveryMode = "proxied"
	DeliveryModeDirect  DeliveryMode = "direct"
)

func (m DeliveryMode) Valid() bool {
	return m == DeliveryModeProxied || m == DeliveryModeDirect
}

// ManifestKind identifies which token scope matched an incoming delivery request.
type ManifestKind string

const (
	ManifestKindProxied ManifestKind = "proxied"
	ManifestKindDirect  ManifestKind = "direct"
	ManifestKindSeerr   ManifestKind = "seerr"
)

// AuthStatus represents the health of a user's stored Jellyfin access token.
type AuthStatus string

const (
	AuthStatusActive  AuthStatus = "active"
	AuthStatusExpired AuthStatus = "expired"
	AuthStatusError   AuthStatus = "error"
)

func (s AuthStatus) Valid() bool {
	return s == AuthStatusActive || s == AuthStatusExpired || s == AuthStatusError
}

// CatalogSort controls ordering for non-search Stremio catalog rows.
type CatalogSort string

const (
	CatalogSortDateCreated CatalogSort = "date_created"
	CatalogSortTitle       CatalogSort = "title"
	CatalogSortReleaseDate CatalogSort = "release_date"
)

func (c CatalogSort) Valid() bool {
	return c == CatalogSortDateCreated || c == CatalogSortTitle || c == CatalogSortReleaseDate
}

// AdminAccount represents an administrator allowed to access the Dashboard server.
type AdminAccount struct {
	ID           string    `json:"id"`
	Username     string    `json:"username"`
	PasswordHash string    `json:"-"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// AdminSession represents an active cookie-authenticated session on the Admin server.
type AdminSession struct {
	TokenHash string    `json:"-"`
	AdminID   string    `json:"admin_id"`
	ExpiresAt time.Time `json:"expires_at"`
	CreatedAt time.Time `json:"created_at"`
}

// JellyfinServer represents a configured upstream Jellyfin instance.
type JellyfinServer struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	URL       string    `json:"url"`
	IsDefault bool      `json:"is_default"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// User maps a FinRelay manifest token to an individual Jellyfin user account.
// Sensitive token fields are excluded from JSON encoding and structured logs.
type User struct {
	ID                        string       `json:"id"`
	ServerID                  string       `json:"server_id"`
	DisplayName               string       `json:"display_name"`
	JellyfinUsername          string       `json:"jellyfin_username"`
	JellyfinUserID            string       `json:"jellyfin_user_id"`
	JellyfinAccessToken       string       `json:"-"`
	JellyfinDeviceID          string       `json:"jellyfin_device_id"`
	AuthStatus                AuthStatus   `json:"auth_status"`
	ManifestToken             string       `json:"-"`
	ManifestTokenHash         string       `json:"-"`
	DirectManifestToken       string       `json:"-"`
	DirectManifestTokenHash   string       `json:"-"`
	DeliveryMode              DeliveryMode `json:"delivery_mode"`
	DeliveryBaseURLOverride   string       `json:"delivery_base_url_override,omitempty"`
	DirectJellyfinURLOverride string       `json:"direct_jellyfin_url_override,omitempty"`
	ShowCatalog               bool         `json:"show_catalog"`
	EnableSearch              bool         `json:"enable_search"`
	EnableSubtitles           bool         `json:"enable_subtitles"`
	EnableMeta                bool         `json:"enable_meta"`
	EnableImages              bool         `json:"enable_images"`
	AllowedLibraryIDs         []string     `json:"allowed_library_ids"`
	StreamNamePrefix          string       `json:"stream_name_prefix,omitempty"`
	Enabled                   bool         `json:"enabled"`
	SeerrEnabled              bool         `json:"seerr_enabled"`
	SeerrUserID               *int         `json:"seerr_user_id,omitempty"`
	SeerrSeparateManifest     bool         `json:"seerr_separate_manifest"`
	SeerrManifestToken        string       `json:"-"`
	SeerrManifestTokenHash    string       `json:"-"`
	LastSeenAt                *time.Time   `json:"last_seen_at,omitempty"`
	CreatedAt                 time.Time    `json:"created_at"`
	UpdatedAt                 time.Time    `json:"updated_at"`
}

// LogValue prevents accidental logging of JellyfinAccessToken or ManifestToken.
func (u User) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("id", u.ID),
		slog.String("server_id", u.ServerID),
		slog.String("display_name", u.DisplayName),
		slog.String("jellyfin_username", u.JellyfinUsername),
		slog.String("delivery_mode", string(u.DeliveryMode)),
		slog.String("auth_status", string(u.AuthStatus)),
		slog.Bool("enabled", u.Enabled),
	)
}

// AppSettings holds global runtime configuration persisted in app_settings.
type AppSettings struct {
	DefaultDeliveryMode     DeliveryMode `json:"default_delivery_mode"`
	DefaultDeliveryBaseURL  string       `json:"default_delivery_base_url"`
	CatalogSort             CatalogSort  `json:"catalog_sort"`
	PlaybackHeartbeatSecond int          `json:"playback_heartbeat_seconds"`
	PlaybackStopGraceSecond int          `json:"playback_stop_grace_seconds"`
	LogLevel                string       `json:"log_level"`
}

func formatTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

func parseTime(raw string) (time.Time, error) {
	return time.Parse(time.RFC3339Nano, raw)
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// NormalizeBaseURL validates and normalizes an http/https base URL, rejecting whitespace,
// embedded credentials, query parameters, and fragments.
func NormalizeBaseURL(raw string, required bool) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		if required {
			return "", errors.New("URL must not be empty")
		}
		return "", nil
	}
	if strings.ContainsAny(trimmed, "\r\n\t ") {
		return "", errors.New("URL must not contain whitespace or control characters")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid URL: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("URL scheme must be http or https, got %q", u.Scheme)
	}
	if u.Host == "" {
		return "", errors.New("URL must include a host")
	}
	if u.User != nil {
		return "", errors.New("URL must not contain embedded credentials")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("URL must not contain query parameters or fragments")
	}
	return strings.TrimRight(u.String(), "/"), nil
}

func normalizeBaseURL(raw string, required bool) (string, error) {
	return NormalizeBaseURL(raw, required)
}

func nullString(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return strings.TrimSpace(s)
}

func isUniqueConstraintErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed") || strings.Contains(msg, "PRIMARY KEY constraint failed")
}

func isForeignKeyConstraintErr(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "FOREIGN KEY constraint failed")
}
