package stremio

// Manifest describes a per-user Stremio addon manifest returned at /{token}/manifest.json.
type Manifest struct {
	ID          string              `json:"id"`
	Version     string              `json:"version"`
	Name        string              `json:"name"`
	Description string              `json:"description"`
	Resources   []string            `json:"resources"`
	Types       []string            `json:"types"`
	IDPrefixes  []string            `json:"idPrefixes"`
	Catalogs    []CatalogDefinition `json:"catalogs"`
}

// CatalogDefinition defines a Stremio catalog row (or search-only entry).
type CatalogDefinition struct {
	Type  string         `json:"type"`
	ID    string         `json:"id"`
	Name  string         `json:"name"`
	Extra []CatalogExtra `json:"extra,omitempty"`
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
	URL           string              `json:"url"`
	BehaviorHints StreamBehaviorHints `json:"behaviorHints"`
}

// StreamBehaviorHints exposes filename, byte size, grouping, and web-readiness hints.
type StreamBehaviorHints struct {
	Filename    string `json:"filename,omitempty"`
	VideoSize   int64  `json:"videoSize,omitempty"`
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
