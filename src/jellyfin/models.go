package jellyfin

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"
)

var (
	// ErrUnauthorized indicates Jellyfin rejected the user's AccessToken (HTTP 401).
	ErrUnauthorized = errors.New("jellyfin unauthorized")
	// ErrNotFound indicates the requested item or provider match was not found.
	ErrNotFound = errors.New("jellyfin item not found")
)

// APIError wraps a non-2xx HTTP response from Jellyfin without exposing credentials.
type APIError struct {
	StatusCode int
	Operation  string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("jellyfin %s failed with HTTP %d", e.Operation, e.StatusCode)
}

// Creds carries the per-user Jellyfin authentication context for a single FinRelay user.
// Never use a shared/global Jellyfin API key here.
type Creds struct {
	UserID      string
	AccessToken string
	DeviceID    string
	DeviceName  string
}

// LogValue prevents accidental logging of a user's Jellyfin AccessToken.
func (c Creds) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("user_id", c.UserID),
		slog.String("device_id", c.DeviceID),
		slog.String("device_name", c.DeviceName),
		slog.Bool("token_set", c.AccessToken != ""),
	)
}

// PublicSystemInfo represents Jellyfin's unauthenticated /System/Info/Public payload.
type PublicSystemInfo struct {
	ID           string `json:"Id"`
	ServerName   string `json:"ServerName"`
	Version      string `json:"Version"`
	ProductName  string `json:"ProductName"`
	LocalAddress string `json:"LocalAddress"`
}

// AuthResult represents the session returned by POST /Users/AuthenticateByName.
type AuthResult struct {
	AccessToken string
	UserID      string
	Username    string
	ServerID    string
}

// LogValue prevents accidental logging of AccessToken returned during login.
func (a AuthResult) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("user_id", a.UserID),
		slog.String("username", a.Username),
		slog.String("server_id", a.ServerID),
	)
}

type authUserPayload struct {
	ID       string `json:"Id"`
	Name     string `json:"Name"`
	ServerID string `json:"ServerId"`
}

type authResponsePayload struct {
	AccessToken string          `json:"AccessToken"`
	ServerID    string          `json:"ServerId"`
	User        authUserPayload `json:"User"`
}

// ItemsQuery describes parameters for listing or searching items via /Users/{id}/Items.
type ItemsQuery struct {
	IncludeItemTypes []string
	ParentIDs        []string
	SearchTerm       string
	AnyProviderID    string
	StartIndex       int
	Limit            int
	SortBy           string
	SortOrder        string
}

// ItemsResponse wraps Jellyfin's list response.
type ItemsResponse struct {
	Items            []Item `json:"Items"`
	TotalRecordCount int    `json:"TotalRecordCount"`
}

// Item models a Jellyfin library view, movie, series, or episode.
type Item struct {
	ID                 string            `json:"Id"`
	Name               string            `json:"Name"`
	SortName           string            `json:"SortName"`
	Type               string            `json:"Type"`
	CollectionType     string            `json:"CollectionType"`
	Overview           string            `json:"Overview"`
	Genres             []string          `json:"Genres"`
	ProductionYear     int               `json:"ProductionYear"`
	PremiereDate       string            `json:"PremiereDate"`
	DateCreated        string            `json:"DateCreated"`
	CommunityRating    float64           `json:"CommunityRating"`
	RunTimeTicks       int64             `json:"RunTimeTicks"`
	ProviderIDs        map[string]string `json:"ProviderIds"`
	ImageTags          map[string]string `json:"ImageTags"`
	BackdropImageTags  []string          `json:"BackdropImageTags"`
	ParentLogoImageTag string            `json:"ParentLogoImageTag"`
	SeriesID           string            `json:"SeriesId"`
	SeriesName         string            `json:"SeriesName"`
	ParentIndexNumber  *int              `json:"ParentIndexNumber"`
	IndexNumber        *int              `json:"IndexNumber"`
	ChildCount         int               `json:"ChildCount"`
	Path               string            `json:"Path"`
	People             []Person          `json:"People"`
	MediaSources       []MediaSource     `json:"MediaSources"`
	UserData           *UserData         `json:"UserData,omitempty"`
}

// UserData models Jellyfin per-user playback progress and watched state returned when Fields includes UserData.
type UserData struct {
	PlaybackPositionTicks int64   `json:"PlaybackPositionTicks"`
	Played                bool    `json:"Played"`
	LastPlayedDate        string  `json:"LastPlayedDate,omitempty"`
	PlayedPercentage      float64 `json:"PlayedPercentage,omitempty"`
}

// UserDataUpdate updates persisted Jellyfin watch state via POST /Users/{userId}/Items/{itemId}/UserData
// without emitting a live /Sessions/Playing event.
type UserDataUpdate struct {
	Played                *bool   `json:"Played,omitempty"`
	PlaybackPositionTicks *int64  `json:"PlaybackPositionTicks,omitempty"`
	LastPlayedDate        *string `json:"LastPlayedDate,omitempty"`
}

// ProviderID looks up a provider ID key case-insensitively (e.g., "imdb", "tmdb", "tvdb").
func (i Item) ProviderID(key string) string {
	for k, v := range i.ProviderIDs {
		if strings.EqualFold(k, key) {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// Person represents cast/crew metadata attached to a Jellyfin item.
type Person struct {
	Name string `json:"Name"`
	Role string `json:"Role"`
	Type string `json:"Type"`
}

// PlaybackInfo models the response from POST /Items/{itemId}/PlaybackInfo.
type PlaybackInfo struct {
	PlaySessionID string        `json:"PlaySessionId"`
	MediaSources  []MediaSource `json:"MediaSources"`
}

// MediaSource represents a playable version of a Jellyfin item.
type MediaSource struct {
	ID           string        `json:"Id"`
	Name         string        `json:"Name"`
	Path         string        `json:"Path"`
	Container    string        `json:"Container"`
	Size         int64         `json:"Size"`
	Bitrate      int64         `json:"Bitrate"`
	RunTimeTicks int64         `json:"RunTimeTicks"`
	MediaStreams []MediaStream `json:"MediaStreams"`
}

// MediaStream represents an individual video, audio, or subtitle stream in a MediaSource.
type MediaStream struct {
	Index           int    `json:"Index"`
	Type            string `json:"Type"`
	Codec           string `json:"Codec"`
	Language        string `json:"Language"`
	DisplayLanguage string `json:"DisplayLanguage"`
	DisplayTitle    string `json:"DisplayTitle"`
	Title           string `json:"Title"`
	Profile         string `json:"Profile"`
	Width           int    `json:"Width"`
	Height          int    `json:"Height"`
	BitDepth        int    `json:"BitDepth"`
	Channels        int    `json:"Channels"`
	ChannelLayout   string `json:"ChannelLayout"`
	BitRate         int64  `json:"BitRate"`
	VideoRange      string `json:"VideoRange"`
	VideoRangeType  string `json:"VideoRangeType"`
	VideoDoViTitle  string `json:"VideoDoViTitle"`
	DvProfile       int    `json:"DvProfile"`
	ColorTransfer   string `json:"ColorTransfer"`
	IsDefault       bool   `json:"IsDefault"`
	IsForced        bool   `json:"IsForced"`
	IsExternal      bool   `json:"IsExternal"`
	IsTextSubtitle  bool   `json:"IsTextSubtitleStream"`
	IsHearingImpair bool   `json:"IsHearingImpaired"`
}

// PlaybackReport models payloads for /Sessions/Playing, /Progress, and /Stopped.
type PlaybackReport struct {
	ItemID        string `json:"ItemId"`
	MediaSourceID string `json:"MediaSourceId,omitempty"`
	PlaySessionID string `json:"PlaySessionId,omitempty"`
	PlayMethod    string `json:"PlayMethod,omitempty"`
	CanSeek       bool   `json:"CanSeek,omitempty"`
	PositionTicks int64  `json:"PositionTicks"`
	IsPaused      bool   `json:"IsPaused,omitempty"`
}
