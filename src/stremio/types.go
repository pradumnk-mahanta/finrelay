package stremio

// Manifest describes a per-user Stremio addon manifest returned at /{token}/manifest.json.
type Manifest struct {
	ID          string              `json:"id"`
	Version     string              `json:"version"`
	Name        string              `json:"name"`
	Description string              `json:"description"`
	Logo        string              `json:"logo,omitempty"`
	Resources   []any               `json:"resources"`
	Types       []string            `json:"types"`
	IDPrefixes  []string            `json:"idPrefixes"`
	Catalogs    []CatalogDefinition `json:"catalogs"`
	WatchState  *WatchStateManifest `json:"watchState,omitempty"`
}

// ManifestResource represents a resource object declaration in manifest.json (used for meta and watch_state).
type ManifestResource struct {
	Name       string   `json:"name"`
	Types      []string `json:"types"`
	IDPrefixes []string `json:"idPrefixes"`
}

// WatchStateManifest advertises AIOStreams Watch State v2 push and pull support.
type WatchStateManifest struct {
	Version int                     `json:"version"`
	Push    *WatchStatePushManifest `json:"push,omitempty"`
	Pull    *WatchStatePullManifest `json:"pull,omitempty"`
}

// WatchStatePullManifest declares that FinRelay supports AIOStreams watch_state v2 pull.
type WatchStatePullManifest struct {
	Scopes []string `json:"scopes,omitempty"`
}

// WatchStatePullResponse models the response for GET /{token}/watch_state/pull.json.
type WatchStatePullResponse struct {
	Entries   []WatchStatePullEntry `json:"entries"`
	HasMore   bool                  `json:"hasMore"`
	NextSince string                `json:"nextSince,omitempty"`
}

// WatchStatePullEntry represents a movie or series watch-state snapshot returned to AIOStreams.
type WatchStatePullEntry struct {
	ID        string                 `json:"id"`
	Type      string                 `json:"type"`
	Watched   bool                   `json:"watched,omitempty"`
	Progress  int64                  `json:"progress,omitempty"`
	Duration  int64                  `json:"duration,omitempty"`
	UpdatedAt string                 `json:"updatedAt,omitempty"`
	Seasons   []WatchStatePullSeason `json:"seasons,omitempty"`
}

// WatchStatePullSeason groups episode watch states inside a series entry.
type WatchStatePullSeason struct {
	Season   int                     `json:"season"`
	Episodes []WatchStatePullEpisode `json:"episodes"`
}

// WatchStatePullEpisode represents one episode's watched flag and resume position (ms).
type WatchStatePullEpisode struct {
	Episode   int    `json:"episode"`
	Watched   bool   `json:"watched,omitempty"`
	Progress  int64  `json:"progress,omitempty"`
	Duration  int64  `json:"duration,omitempty"`
	UpdatedAt string `json:"updatedAt,omitempty"`
}

// WatchStatePushManifest declares which transition events FinRelay receives from AIOStreams.
type WatchStatePushManifest struct {
	Events []string `json:"events"`
	Bulk   bool     `json:"bulk,omitempty"`
}

// WatchStatePushEvent models the payload sent to POST /{token}/watch_state/push/{type}/{id}.json.
type WatchStatePushEvent struct {
	ID         string            `json:"id"`
	Event      string            `json:"event"`
	Scope      string            `json:"scope"`
	At         int64             `json:"at"`
	MetaID     string            `json:"metaId"`
	VideoID    string            `json:"videoId"`
	PositionMs *int64            `json:"positionMs"`
	DurationMs *int64            `json:"durationMs"`
	Played     bool              `json:"played"`
	Season     *int              `json:"season"`
	Episode    *int              `json:"episode"`
	IDs        map[string]string `json:"ids"`
}

// CatalogDefinition defines a Stremio catalog row (or search-only entry).
type CatalogDefinition struct {
	Type       string         `json:"type"`
	ID         string         `json:"id"`
	Name       string         `json:"name"`
	ShowInHome *bool          `json:"showInHome,omitempty"`
	Extra      []CatalogExtra `json:"extra,omitempty"`
}

// CatalogExtra describes supported extra arguments on a catalog endpoint.
type CatalogExtra struct {
	Name       string `json:"name"`
	IsRequired bool   `json:"isRequired,omitempty"`
}

// CatalogResponse wraps Stremio catalog results.
type CatalogResponse struct {
	Metas []MetaPreview `json:"metas"`
}

// MetaPreview models an item preview inside a Stremio catalog response.
type MetaPreview struct {
	ID          string   `json:"id"`
	Type        string   `json:"type"`
	Name        string   `json:"name"`
	Poster      string   `json:"poster,omitempty"`
	PosterShape string   `json:"posterShape,omitempty"`
	Logo        string   `json:"logo,omitempty"`
	Background  string   `json:"background,omitempty"`
	Description string   `json:"description,omitempty"`
	ReleaseInfo string   `json:"releaseInfo,omitempty"`
	Genres      []string `json:"genres,omitempty"`
	IMDbRating  string   `json:"imdbRating,omitempty"`
}

// MetaResponse wraps a single Stremio metadata detail object.
type MetaResponse struct {
	Meta *MetaDetail `json:"meta"`
}

// MetaDetail models full item metadata returned by /meta/{type}/{id}.json.
type MetaDetail struct {
	ID          string   `json:"id"`
	Type        string   `json:"type"`
	Name        string   `json:"name"`
	Poster      string   `json:"poster,omitempty"`
	PosterShape string   `json:"posterShape,omitempty"`
	Background  string   `json:"background,omitempty"`
	Logo        string   `json:"logo,omitempty"`
	Description string   `json:"description,omitempty"`
	ReleaseInfo string   `json:"releaseInfo,omitempty"`
	Released    string   `json:"released,omitempty"`
	Runtime     string   `json:"runtime,omitempty"`
	Genres      []string `json:"genres,omitempty"`
	IMDbRating  string   `json:"imdbRating,omitempty"`
	Cast        []string `json:"cast,omitempty"`
	Director    []string `json:"director,omitempty"`
	Writer      []string `json:"writer,omitempty"`
	Videos      []Video  `json:"videos,omitempty"`
}

// Video represents a single episode entry inside a series MetaDetail.
type Video struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Season    int    `json:"season"`
	Episode   int    `json:"episode"`
	Overview  string `json:"overview,omitempty"`
	Released  string `json:"released,omitempty"`
	Thumbnail string `json:"thumbnail,omitempty"`
}

// StreamResponse wraps Stremio stream results.
type StreamResponse struct {
	Streams []Stream `json:"streams"`
}

// Stream represents one playable stream source formatted deterministically for AIOStreams.
type Stream struct {
	Name          string              `json:"name"`
	Description   string              `json:"description"`
	URL           string              `json:"url,omitempty"`
	ExternalURL   string              `json:"externalUrl,omitempty"`
	BehaviorHints StreamBehaviorHints `json:"behaviorHints"`
}

// StreamBehaviorHints exposes filename, byte size, duration, grouping, and web-readiness hints.
// folderName carries probed Jellyfin tags so AIOStreams' FileParser populates resolution,
// encode, visualTags, audioTags, and audioChannels even when the file on disk is cleanly named.
type StreamBehaviorHints struct {
	Filename    string `json:"filename,omitempty"`
	FolderName  string `json:"folderName,omitempty"`
	VideoSize   int64  `json:"videoSize,omitempty"`
	Duration    int64  `json:"duration,omitempty"`
	BingeGroup  string `json:"bingeGroup,omitempty"`
	NotWebReady bool   `json:"notWebReady,omitempty"`
}

// SubtitlesResponse wraps Stremio subtitle tracks.
type SubtitlesResponse struct {
	Subtitles []Subtitle `json:"subtitles"`
}

// Subtitle represents a single external or embedded text subtitle track.
type Subtitle struct {
	ID   string `json:"id"`
	URL  string `json:"url"`
	Lang string `json:"lang"`
}
