package stremio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/pradumnk-mahanta/finrelay/src/crypto"
	"github.com/pradumnk-mahanta/finrelay/src/jellyfin"
	"github.com/pradumnk-mahanta/finrelay/src/playback"
	"github.com/pradumnk-mahanta/finrelay/src/resolver"
	"github.com/pradumnk-mahanta/finrelay/src/seerr"
	"github.com/pradumnk-mahanta/finrelay/src/store"
)

const (
	CatalogMoviesID      = "finrelay-movies"
	CatalogSeriesID      = "finrelay-series"
	CatalogLibraryPrefix = "finrelay-lib-"
	DefaultLogoURL       = "https://raw.githubusercontent.com/pradumnk-mahanta/finrelay/main/src/web/static/logo.png"
	catalogPageSize      = 100
	maxWatchStateBodyLen = 256 << 10
)

// OnUnauthorizedFunc is invoked when Jellyfin rejects a user's AccessToken (HTTP 401).
type OnUnauthorizedFunc func(ctx context.Context, userID string)

// Service implements Stremio addon HTTP JSON handlers directly on net/http (no third-party SDK).
type Service struct {
	jf                 *jellyfin.Client
	resolver           *resolver.Resolver
	tracker            *playback.Tracker
	seerr              *seerr.Service
	logger             *slog.Logger
	version            string
	globalDeliveryBase func(ctx context.Context) string
	catalogSort        func(ctx context.Context) store.CatalogSort
	isTrustedProxy     func(addr string) bool
	onUnauthorized     OnUnauthorizedFunc
}

// SetLogger attaches a structured logger for debug diagnostics (e.g. meta 404 misses).
func (s *Service) SetLogger(logger *slog.Logger) {
	s.logger = logger
}

// SetTracker attaches a playback Tracker used to ingest AIOStreams watch_state v2 push events.
func (s *Service) SetTracker(tr *playback.Tracker) {
	s.tracker = tr
}

// SetSeerr attaches an optional Seerr service invoked only on resolver.ErrNotFound in ServeStream.
func (s *Service) SetSeerr(svc *seerr.Service) {
	s.seerr = svc
}

// SetCatalogSort configures the lookup returning the active non-search catalog sort mode.
func (s *Service) SetCatalogSort(fn func(ctx context.Context) store.CatalogSort) {
	s.catalogSort = fn
}

// SetTrustedProxyChecker configures which RemoteAddr values may supply X-Forwarded-* headers.
func (s *Service) SetTrustedProxyChecker(fn func(addr string) bool) {
	s.isTrustedProxy = fn
}

// NewService constructs a Stremio protocol handler service.
func NewService(
	jf *jellyfin.Client,
	res *resolver.Resolver,
	version string,
	globalDeliveryBase func(ctx context.Context) string,
	onUnauthorized OnUnauthorizedFunc,
) *Service {
	if version == "" {
		version = "0.1.0-dev"
	}
	return &Service{
		jf:                 jf,
		resolver:           res,
		version:            version,
		globalDeliveryBase: globalDeliveryBase,
		onUnauthorized:     onUnauthorized,
	}
}

// BuildManifest produces a user-tailored Stremio addon manifest.
// The addon name displays "FinRelay · <ServerName>" (falling back to "FinRelay").
// Each accessible Jellyfin movie/tvshows library view becomes its own catalog.
func (s *Service) BuildManifest(user *store.User, srv *store.JellyfinServer, views []jellyfin.Item) Manifest {
	addonName := manifestAddonName(srv)
	resources := make([]any, 0, 5)
	catalogs := make([]CatalogDefinition, 0, len(views))

	if user.ShowCatalog || user.EnableSearch {
		resources = append(resources, "catalog")
		var showInHome *bool
		if !user.ShowCatalog {
			// Some clients (e.g., Nuvio TV via AIOStreams) ignore extra[].isRequired and still
			// render search-only catalogs on Home unless showInHome is explicitly false.
			f := false
			showInHome = &f
		}
		var extra []CatalogExtra
		if user.EnableSearch {
			extra = append(extra, CatalogExtra{
				Name:       "search",
				IsRequired: !user.ShowCatalog,
			})
		}
		extra = append(extra, CatalogExtra{Name: "skip"})

		for _, v := range views {
			mediaType, ok := mapViewCollectionType(v.CollectionType)
			if !ok || strings.TrimSpace(v.ID) == "" || strings.TrimSpace(v.Name) == "" {
				continue
			}
			catalogs = append(catalogs, CatalogDefinition{
				Type:       mediaType,
				ID:         CatalogLibraryPrefix + v.ID,
				Name:       v.Name,
				ShowInHome: showInHome,
				Extra:      extra,
			})
		}

		// Fallback if Jellyfin views could not be loaded or none matched standard movie/tvshows types.
		if len(catalogs) == 0 {
			catalogs = append(catalogs,
				CatalogDefinition{Type: "movie", ID: CatalogMoviesID, Name: addonName + " Movies", ShowInHome: showInHome, Extra: extra},
				CatalogDefinition{Type: "series", ID: CatalogSeriesID, Name: addonName + " Series", ShowInHome: showInHome, Extra: extra},
			)
		}
	}

	if user.EnableMeta {
		// Scope meta to native Jellyfin IDs so aggregators like AIOStreams do not call FinRelay
		// for external tt/tmdb:/tvdb: titles missing from Jellyfin and log 404 warnings.
		// The /meta/{type}/{id}.json route itself still resolves all prefixes for direct callers.
		resources = append(resources, ManifestResource{
			Name:       "meta",
			Types:      []string{"movie", "series"},
			IDPrefixes: []string{"jf:"},
		})
	}
	resources = append(resources, "stream")
	if user.EnableSubtitles {
		resources = append(resources, "subtitles")
	}
	resources = append(resources, ManifestResource{
		Name:       "watch_state",
		Types:      []string{"movie", "series"},
		IDPrefixes: []string{"jf:", "tt", "tmdb:", "tvdb:"},
	})

	return Manifest{
		ID:          "org.finrelay.user." + shortID(user.ID),
		Version:     s.version,
		Name:        addonName,
		Description: "Jellyfin library bridge powered by FinRelay.",
		Logo:        DefaultLogoURL,
		Resources:   resources,
		Types:       []string{"movie", "series"},
		IDPrefixes:  []string{"jf:", "tt", "tmdb:", "tvdb:"},
		Catalogs:    catalogs,
		WatchState: &WatchStateManifest{
			Version: 2,
			Push: &WatchStatePushManifest{
				Events: []string{"start", "pause", "stop", "played", "unplayed"},
			},
			Pull: &WatchStatePullManifest{
				Scopes: []string{"watched", "progress"},
			},
		},
	}
}

// ServeManifest writes /{token}/manifest.json using the user's accessible Jellyfin libraries.
func (s *Service) ServeManifest(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer) {
	var views []jellyfin.Item
	if (user.ShowCatalog || user.EnableSearch) && srv != nil && s.jf != nil {
		fetched, err := s.jf.GetUserViews(r.Context(), srv.URL, credsForUser(user))
		if errors.Is(err, jellyfin.ErrUnauthorized) {
			if s.onUnauthorized != nil {
				s.onUnauthorized(r.Context(), user.ID)
			}
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "jellyfin authentication expired"})
			return
		}
		if err == nil {
			views = fetched
		}
	}
	manifest := s.BuildManifest(user, srv, views)
	// Distinguish the secondary Direct manifest so AIOStreams/Stremio can install both side by side.
	if user.DirectManifestTokenHash != "" {
		if rawToken := r.PathValue("token"); rawToken != "" && crypto.ConstantTimeEqualHash(user.DirectManifestTokenHash, crypto.HashToken(rawToken)) {
			manifest.ID += ".direct"
			manifest.Name += " (Direct)"
		}
	}
	if deliveryBase, _ := s.baseURLs(r, user, srv); strings.HasPrefix(strings.ToLower(deliveryBase), "https://") {
		manifest.Logo = deliveryBase + "/logo.png"
	}
	writeJSON(w, http.StatusOK, manifest)
}

// BuildSeerrManifest produces a stream-only Stremio manifest scoped strictly to Seerr
// missing-media requests (no catalog, meta, subtitles, watch_state, or jf: IDs).
func (s *Service) BuildSeerrManifest(user *store.User, seerrSrv *store.SeerrServer) Manifest {
	seerrName := "Seerr"
	if seerrSrv != nil && strings.TrimSpace(seerrSrv.Name) != "" {
		seerrName = strings.TrimSpace(seerrSrv.Name)
	}
	return Manifest{
		ID:          "org.finrelay.user." + shortID(user.ID) + ".seerr",
		Version:     s.version,
		Name:        "FinRelay · " + seerrName + " (Requests)",
		Description: fmt.Sprintf("Missing-media request integration for %s, powered by FinRelay.", seerrName),
		Logo:        DefaultLogoURL,
		Resources:   []any{"stream"},
		Types:       []string{"movie", "series"},
		IDPrefixes:  []string{"tt", "tmdb:", "tvdb:"},
		Catalogs:    []CatalogDefinition{},
	}
}

// ServeSeerrManifest writes /{seerrToken}/manifest.json for users with separate Seerr manifest enabled.
func (s *Service) ServeSeerrManifest(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer) {
	if s.seerr == nil || srv == nil || !user.SeerrEnabled || !user.SeerrSeparateManifest {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	seerrSrv, err := s.seerr.GetServer(r.Context(), srv.ID)
	if err != nil || !seerrSrv.Enabled {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	manifest := s.BuildSeerrManifest(user, seerrSrv)
	if deliveryBase, _ := s.baseURLs(r, user, srv); strings.HasPrefix(strings.ToLower(deliveryBase), "https://") {
		manifest.Logo = deliveryBase + "/logo.png"
	}
	writeJSON(w, http.StatusOK, manifest)
}

// ServeCatalog handles /{token}/catalog/{type}/{id}.json and /{extra}.json.
func (s *Service) ServeCatalog(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer, mediaType, catalogID, extraRaw string) {
	jfType, parentID, ok := mapCatalogTarget(mediaType, catalogID)
	if !ok {
		writeJSON(w, http.StatusNotFound, CatalogResponse{Metas: []MetaPreview{}})
		return
	}

	searchTerm, skip := parseCatalogExtra(extraRaw)
	if searchTerm != "" && !user.EnableSearch {
		writeJSON(w, http.StatusOK, CatalogResponse{Metas: []MetaPreview{}})
		return
	}
	if searchTerm == "" && !user.ShowCatalog {
		writeJSON(w, http.StatusOK, CatalogResponse{Metas: []MetaPreview{}})
		return
	}

	creds := credsForUser(user)
	sortBy, sortOrder := s.resolveCatalogSort(r.Context(), searchTerm)
	q := jellyfin.ItemsQuery{
		IncludeItemTypes: []string{jfType},
		SearchTerm:       searchTerm,
		StartIndex:       skip,
		Limit:            catalogPageSize,
		SortBy:           sortBy,
		SortOrder:        sortOrder,
	}
	if parentID != "" {
		q.ParentIDs = []string{parentID}
	}
	resp, err := s.jf.GetItems(r.Context(), srv.URL, creds, q)
	if err != nil {
		s.handleUpstreamError(r.Context(), w, user, err, CatalogResponse{Metas: []MetaPreview{}})
		return
	}

	deliveryBase, jfDirectBase := s.baseURLs(r, user, srv)
	metas := make([]MetaPreview, 0, len(resp.Items))
	for _, item := range resp.Items {
		metas = append(metas, mapMetaPreview(item, mediaType, deliveryBase, jfDirectBase, user))
	}
	writeJSON(w, http.StatusOK, CatalogResponse{Metas: metas})
}

// ServeMeta handles /{token}/meta/{type}/{id}.json.
func (s *Service) ServeMeta(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer, mediaType, rawID string) {
	if !user.EnableMeta {
		s.logMetaMiss(user, mediaType, rawID, "meta_disabled")
		writeJSON(w, http.StatusNotFound, MetaResponse{Meta: nil})
		return
	}
	if mediaType != "movie" && mediaType != "series" {
		s.logMetaMiss(user, mediaType, rawID, "unsupported_type")
		writeJSON(w, http.StatusNotFound, MetaResponse{Meta: nil})
		return
	}

	itemID, _, err := s.resolver.Resolve(r.Context(), user, srv, mediaType, rawID)
	if err != nil {
		if errors.Is(err, resolver.ErrNotFound) || errors.Is(err, resolver.ErrUnsupportedID) {
			reason := "not_found"
			if errors.Is(err, resolver.ErrUnsupportedID) {
				reason = "unsupported_id"
			}
			s.logMetaMiss(user, mediaType, rawID, reason)
			writeJSON(w, http.StatusNotFound, MetaResponse{Meta: nil})
			return
		}
		s.handleUpstreamError(r.Context(), w, user, err, MetaResponse{Meta: nil})
		return
	}

	creds := credsForUser(user)
	item, err := s.jf.GetItem(r.Context(), srv.URL, creds, itemID)
	if err != nil {
		if errors.Is(err, jellyfin.ErrNotFound) {
			s.logMetaMiss(user, mediaType, rawID, "jellyfin_not_found")
			writeJSON(w, http.StatusNotFound, MetaResponse{Meta: nil})
			return
		}
		s.handleUpstreamError(r.Context(), w, user, err, MetaResponse{Meta: nil})
		return
	}

	deliveryBase, jfDirectBase := s.baseURLs(r, user, srv)
	meta := mapMetaDetail(*item, mediaType, deliveryBase, jfDirectBase, user)
	if !strings.HasPrefix(rawID, "jf:") {
		meta.ID = rawID
	}

	if mediaType == "series" {
		episodes, err := s.jf.GetEpisodes(r.Context(), srv.URL, creds, item.ID, nil)
		if err != nil {
			s.handleUpstreamError(r.Context(), w, user, err, MetaResponse{Meta: nil})
			return
		}
		meta.Videos = make([]Video, 0, len(episodes))
		for _, ep := range episodes {
			season, episode := 0, 0
			if ep.ParentIndexNumber != nil {
				season = *ep.ParentIndexNumber
			}
			if ep.IndexNumber != nil {
				episode = *ep.IndexNumber
			}
			videoID := "jf:" + ep.ID
			if !strings.HasPrefix(meta.ID, "jf:") {
				videoID = fmt.Sprintf("%s:%d:%d", meta.ID, season, episode)
			}
			v := Video{
				ID:       videoID,
				Title:    ep.Name,
				Season:   season,
				Episode:  episode,
				Overview: ep.Overview,
				Released: formatReleased(ep.PremiereDate),
			}
			if user.EnableImages {
				if tag := ep.ImageTags["Primary"]; tag != "" {
					v.Thumbnail = buildImageURL(deliveryBase, jfDirectBase, user, ep.ID, "Primary", tag, 640)
				}
			}
			meta.Videos = append(meta.Videos, v)
		}
	}

	writeJSON(w, http.StatusOK, MetaResponse{Meta: &meta})
}

// ServeSeerrStream handles /{seerrToken}/stream/{type}/{id}.json for dedicated Seerr-only manifests.
// Never returns playable Jellyfin streams and never submits Seerr requests or playback reports.
func (s *Service) ServeSeerrStream(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer, mediaType, rawID string) {
	if s.seerr == nil || srv == nil || !user.SeerrEnabled || !user.SeerrSeparateManifest {
		writeJSON(w, http.StatusOK, StreamResponse{Streams: []Stream{}})
		return
	}
	if mediaType != "movie" && mediaType != "series" {
		writeJSON(w, http.StatusOK, StreamResponse{Streams: []Stream{}})
		return
	}

	_, _, err := s.resolver.Resolve(r.Context(), user, srv, mediaType, rawID)
	if err == nil {
		// Title is already available in Jellyfin; do not emit playback URLs or request entries.
		writeJSON(w, http.StatusOK, StreamResponse{Streams: []Stream{}})
		return
	}
	if errors.Is(err, resolver.ErrNotFound) {
		deliveryBase, _ := s.baseURLs(r, user, srv)
		if entry := s.seerr.BuildMissingStreamWithToken(r.Context(), user, srv, deliveryBase, user.SeerrManifestToken, mediaType, rawID); entry != nil {
			writeJSON(w, http.StatusOK, StreamResponse{Streams: []Stream{{
				Name:          entry.Name,
				Description:   entry.Description,
				URL:           entry.URL,
				ExternalURL:   entry.ExternalURL,
				BehaviorHints: StreamBehaviorHints{},
			}}})
			return
		}
		writeJSON(w, http.StatusOK, StreamResponse{Streams: []Stream{}})
		return
	}
	if errors.Is(err, resolver.ErrUnsupportedID) {
		writeJSON(w, http.StatusOK, StreamResponse{Streams: []Stream{}})
		return
	}
	s.handleUpstreamError(r.Context(), w, user, err, StreamResponse{Streams: []Stream{}})
}

// ServeStream handles /{token}/stream/{type}/{id}.json.
// Never reports POST /Sessions/Playing here — listing streams is not playback.
func (s *Service) ServeStream(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer, mediaType, rawID string) {
	if mediaType != "movie" && mediaType != "series" {
		writeJSON(w, http.StatusOK, StreamResponse{Streams: []Stream{}})
		return
	}

	itemID, parsed, err := s.resolver.Resolve(r.Context(), user, srv, mediaType, rawID)
	if err != nil {
		if errors.Is(err, resolver.ErrNotFound) {
			if s.seerr != nil && !user.SeerrSeparateManifest {
				deliveryBase, _ := s.baseURLs(r, user, srv)
				if entry := s.seerr.BuildMissingStream(r.Context(), user, srv, deliveryBase, mediaType, rawID); entry != nil {
					writeJSON(w, http.StatusOK, StreamResponse{Streams: []Stream{{
						Name:          entry.Name,
						Description:   entry.Description,
						URL:           entry.URL,
						ExternalURL:   entry.ExternalURL,
						BehaviorHints: StreamBehaviorHints{},
					}}})
					return
				}
			}
			writeJSON(w, http.StatusOK, StreamResponse{Streams: []Stream{}})
			return
		}
		if errors.Is(err, resolver.ErrUnsupportedID) {
			writeJSON(w, http.StatusOK, StreamResponse{Streams: []Stream{}})
			return
		}
		s.handleUpstreamError(r.Context(), w, user, err, StreamResponse{Streams: []Stream{}})
		return
	}

	creds := credsForUser(user)
	info, err := s.jf.GetPlaybackInfo(r.Context(), srv.URL, creds, itemID)
	if err != nil {
		if errors.Is(err, jellyfin.ErrNotFound) {
			writeJSON(w, http.StatusOK, StreamResponse{Streams: []Stream{}})
			return
		}
		s.handleUpstreamError(r.Context(), w, user, err, StreamResponse{Streams: []Stream{}})
		return
	}

	deliveryBase, jfDirectBase := s.baseURLs(r, user, srv)
	prefix := userPrefix(user)
	modeLabel := "Proxied"
	if user.DeliveryMode == store.DeliveryModeDirect {
		modeLabel = "Direct"
	}

	groupKey := itemID
	if parsed.Kind != resolver.KindJellyfin && parsed.Season != nil {
		groupKey = parsed.BaseID
	}

	streams := make([]Stream, 0, len(info.MediaSources))
	for _, ms := range info.MediaSources {
		msID := ms.ID
		if msID == "" {
			msID = itemID
		}
		parsedMedia := jellyfin.ParseMediaSource(ms, ms.Name)

		streams = append(streams, Stream{
			Name:        formatStreamName(prefix, parsedMedia),
			Description: formatStreamDescription(parsedMedia, modeLabel),
			URL:         buildStreamURL(deliveryBase, jfDirectBase, user, itemID, msID, info.PlaySessionID),
			BehaviorHints: StreamBehaviorHints{
				Filename:    parsedMedia.Filename,
				FolderName:  buildAIOStreamsFolderName(parsedMedia),
				VideoSize:   parsedMedia.Size,
				Duration:    parsedMedia.DurationSeconds,
				BingeGroup:  buildBingeGroup(user.ID, groupKey, parsedMedia),
				NotWebReady: !parsedMedia.IsWebReady,
			},
		})
	}

	writeJSON(w, http.StatusOK, StreamResponse{Streams: streams})
}

// ServeSubtitles handles /{token}/subtitles/{type}/{id}.json.
func (s *Service) ServeSubtitles(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer, mediaType, rawID string) {
	if !user.EnableSubtitles || (mediaType != "movie" && mediaType != "series") {
		writeJSON(w, http.StatusOK, SubtitlesResponse{Subtitles: []Subtitle{}})
		return
	}

	itemID, _, err := s.resolver.Resolve(r.Context(), user, srv, mediaType, rawID)
	if err != nil {
		if errors.Is(err, resolver.ErrNotFound) || errors.Is(err, resolver.ErrUnsupportedID) {
			writeJSON(w, http.StatusOK, SubtitlesResponse{Subtitles: []Subtitle{}})
			return
		}
		s.handleUpstreamError(r.Context(), w, user, err, SubtitlesResponse{Subtitles: []Subtitle{}})
		return
	}

	creds := credsForUser(user)
	// Prefer GetItem (which includes MediaSources) to avoid allocating unused PlaySessionIds.
	// Fall back to GetPlaybackInfo only when GetItem omits MediaSources.
	var mediaSources []jellyfin.MediaSource
	if item, err := s.jf.GetItem(r.Context(), srv.URL, creds, itemID); err == nil {
		mediaSources = item.MediaSources
	} else if errors.Is(err, jellyfin.ErrNotFound) {
		writeJSON(w, http.StatusOK, SubtitlesResponse{Subtitles: []Subtitle{}})
		return
	} else {
		s.handleUpstreamError(r.Context(), w, user, err, SubtitlesResponse{Subtitles: []Subtitle{}})
		return
	}
	if len(mediaSources) == 0 {
		info, err := s.jf.GetPlaybackInfo(r.Context(), srv.URL, creds, itemID)
		if err != nil {
			if errors.Is(err, jellyfin.ErrNotFound) {
				writeJSON(w, http.StatusOK, SubtitlesResponse{Subtitles: []Subtitle{}})
				return
			}
			s.handleUpstreamError(r.Context(), w, user, err, SubtitlesResponse{Subtitles: []Subtitle{}})
			return
		}
		mediaSources = info.MediaSources
	}

	deliveryBase, jfDirectBase := s.baseURLs(r, user, srv)
	subs := make([]Subtitle, 0)
	for _, ms := range mediaSources {
		msID := ms.ID
		if msID == "" {
			msID = itemID
		}
		msShort := shortID(msID)
		for _, stream := range ms.MediaStreams {
			if !strings.EqualFold(stream.Type, "Subtitle") {
				continue
			}
			ext, ok := jellyfin.NormalizeSubtitleCodec(stream.Codec)
			if !ok {
				continue
			}
			lang := jellyfin.NormalizeLangISO6392(stream.Language, stream.DisplayLanguage, stream.Title)
			id := fmt.Sprintf("jf-%s-%d-%s", msShort, stream.Index, lang)
			if stream.IsForced {
				id += "-forced"
			}
			if stream.IsHearingImpair {
				id += "-sdh"
			}
			subs = append(subs, Subtitle{
				ID:   id,
				URL:  buildSubtitleURL(deliveryBase, jfDirectBase, user, itemID, msID, stream.Index, ext),
				Lang: lang,
			})
		}
	}

	writeJSON(w, http.StatusOK, SubtitlesResponse{Subtitles: subs})
}

// ServeWatchStatePush handles AIOStreams Watch State v2 push events at
// POST /{token}/watch_state/push/{type}/{id}.json for both Direct and Proxied users.
func (s *Service) ServeWatchStatePush(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer, mediaType, rawPathID string) {
	if mediaType != "movie" && mediaType != "series" {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	var ev WatchStatePushEvent
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxWatchStateBodyLen))
	if err := dec.Decode(&ev); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid watch_state payload"})
		return
	}

	eventName := strings.ToLower(strings.TrimSpace(ev.Event))
	switch eventName {
	case "start", "pause", "stop", "played", "unplayed":
	default:
		w.WriteHeader(http.StatusNoContent)
		return
	}

	scope := strings.ToLower(strings.TrimSpace(ev.Scope))
	if scope == "season" || scope == "series" {
		// Bulk marks are not declared; acknowledge cleanly so AIOStreams does not retry forever.
		w.WriteHeader(http.StatusNoContent)
		return
	}

	if s.tracker != nil && !s.tracker.ClaimEventID(user.ID, ev.ID) {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	releaseDedupe := func() {
		if s.tracker != nil {
			s.tracker.ReleaseEventID(user.ID, ev.ID)
		}
	}

	itemID, err := s.resolveWatchStateItem(r.Context(), user, srv, mediaType, rawPathID, ev)
	if err != nil {
		if errors.Is(err, resolver.ErrNotFound) || errors.Is(err, resolver.ErrUnsupportedID) {
			// Returning 204 prevents AIOStreams from retrying non-Jellyfin (e.g. Debrid) playback for 24h.
			w.WriteHeader(http.StatusNoContent)
			return
		}
		releaseDedupe()
		if errors.Is(err, jellyfin.ErrUnauthorized) {
			if s.onUnauthorized != nil {
				s.onUnauthorized(r.Context(), user.ID)
			}
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "jellyfin authentication expired"})
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "upstream jellyfin error"})
		return
	}

	creds := credsForUser(user)
	switch eventName {
	case "start", "pause", "stop":
		if s.tracker == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		err = s.tracker.ReportExternalEvent(r.Context(), playback.ExternalPlaybackEvent{
			EventID:    ev.ID,
			Event:      eventName,
			User:       user,
			Server:     srv,
			ItemID:     itemID,
			PositionMs: ev.PositionMs,
			DurationMs: ev.DurationMs,
			Played:     ev.Played,
		})
	case "played":
		err = s.jf.MarkItemPlayed(r.Context(), srv.URL, creds, itemID)
	case "unplayed":
		err = s.jf.MarkItemUnplayed(r.Context(), srv.URL, creds, itemID)
	}

	if err != nil {
		if errors.Is(err, jellyfin.ErrNotFound) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		releaseDedupe()
		if errors.Is(err, jellyfin.ErrUnauthorized) {
			if s.onUnauthorized != nil {
				s.onUnauthorized(r.Context(), user.ID)
			}
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "jellyfin authentication expired"})
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "upstream jellyfin error"})
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// ServeWatchStatePull exposes Jellyfin watched items and Continue Watching progress back to
// AIOStreams via GET /{token}/watch_state/pull.json without calling /Sessions/Playing.
func (s *Service) ServeWatchStatePull(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer) {
	sinceRaw := strings.TrimSpace(r.URL.Query().Get("since"))
	var sinceTime time.Time
	hasSince := false
	if sinceRaw != "" {
		if t, err := time.Parse(time.RFC3339Nano, sinceRaw); err == nil {
			sinceTime = t.UTC()
			hasSince = true
		} else if t, err := time.Parse(time.RFC3339, sinceRaw); err == nil {
			sinceTime = t.UTC()
			hasSince = true
		} else if ms, err := strconv.ParseInt(sinceRaw, 10, 64); err == nil && ms > 0 {
			if ms < 100_000_000_000 {
				ms *= 1000
			}
			sinceTime = time.UnixMilli(ms).UTC()
			hasSince = true
		}
	}

	creds := credsForUser(user)
	items, seriesProviders, err := s.jf.GetUserWatchState(r.Context(), srv.URL, creds)
	if err != nil {
		s.handleUpstreamError(r.Context(), w, user, err, WatchStatePullResponse{Entries: []WatchStatePullEntry{}})
		return
	}

	var maxUpdated time.Time
	entries := make([]WatchStatePullEntry, 0)
	seriesMap := make(map[string]map[int][]WatchStatePullEpisode)
	seriesUpdated := make(map[string]time.Time)

	for _, item := range items {
		if item.UserData == nil {
			continue
		}
		played := item.UserData.Played
		progMs := item.UserData.PlaybackPositionTicks / 10_000
		durMs := item.RunTimeTicks / 10_000
		if !played && progMs <= 0 {
			continue
		}
		var itemUpdated time.Time
		if item.UserData.LastPlayedDate != "" {
			if t, err := time.Parse(time.RFC3339Nano, item.UserData.LastPlayedDate); err == nil {
				itemUpdated = t.UTC()
			} else if t, err := time.Parse(time.RFC3339, item.UserData.LastPlayedDate); err == nil {
				itemUpdated = t.UTC()
			}
		}
		if hasSince && (itemUpdated.IsZero() || !itemUpdated.After(sinceTime)) {
			continue
		}
		if itemUpdated.After(maxUpdated) {
			maxUpdated = itemUpdated
		}
		updatedStr := ""
		if !itemUpdated.IsZero() {
			updatedStr = itemUpdated.Format(time.RFC3339)
		}

		switch {
		case strings.EqualFold(item.Type, "Movie"):
			id := preferredStremioID(item)
			entry := WatchStatePullEntry{
				ID:        id,
				Type:      "movie",
				Watched:   played,
				UpdatedAt: updatedStr,
			}
			if !played && progMs > 0 {
				entry.Progress = progMs
				if durMs > 0 {
					entry.Duration = durMs
				}
			}
			entries = append(entries, entry)
		case strings.EqualFold(item.Type, "Episode"):
			if item.ParentIndexNumber == nil || item.IndexNumber == nil {
				continue
			}
			showID := "jf:" + item.SeriesID
			if providers := seriesProviders[item.SeriesID]; len(providers) > 0 {
				showID = preferredStremioID(jellyfin.Item{ID: item.SeriesID, ProviderIDs: providers})
			}
			season := *item.ParentIndexNumber
			ep := WatchStatePullEpisode{
				Episode:   *item.IndexNumber,
				Watched:   played,
				UpdatedAt: updatedStr,
			}
			if !played && progMs > 0 {
				ep.Progress = progMs
				if durMs > 0 {
					ep.Duration = durMs
				}
			}
			if seriesMap[showID] == nil {
				seriesMap[showID] = make(map[int][]WatchStatePullEpisode)
			}
			seriesMap[showID][season] = append(seriesMap[showID][season], ep)
			if itemUpdated.After(seriesUpdated[showID]) {
				seriesUpdated[showID] = itemUpdated
			}
		}
	}

	for showID, seasons := range seriesMap {
		seasonList := make([]WatchStatePullSeason, 0, len(seasons))
		for sNum, eps := range seasons {
			sort.Slice(eps, func(i, j int) bool { return eps[i].Episode < eps[j].Episode })
			seasonList = append(seasonList, WatchStatePullSeason{
				Season:   sNum,
				Episodes: eps,
			})
		}
		sort.Slice(seasonList, func(i, j int) bool { return seasonList[i].Season < seasonList[j].Season })
		updatedStr := ""
		if t := seriesUpdated[showID]; !t.IsZero() {
			updatedStr = t.Format(time.RFC3339)
		}
		entries = append(entries, WatchStatePullEntry{
			ID:        showID,
			Type:      "series",
			UpdatedAt: updatedStr,
			Seasons:   seasonList,
		})
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Type != entries[j].Type {
			return entries[i].Type < entries[j].Type
		}
		return entries[i].ID < entries[j].ID
	})

	nextSince := sinceRaw
	if !maxUpdated.IsZero() {
		nextSince = maxUpdated.Format(time.RFC3339Nano)
	} else if nextSince == "" {
		nextSince = time.Now().UTC().Format(time.RFC3339Nano)
	}
	writeJSON(w, http.StatusOK, WatchStatePullResponse{
		Entries:   entries,
		HasMore:   false,
		NextSince: nextSince,
	})
}

func (s *Service) resolveWatchStateItem(
	ctx context.Context,
	user *store.User,
	srv *store.JellyfinServer,
	mediaType, rawPathID string,
	ev WatchStatePushEvent,
) (string, error) {
	candidates := buildWatchStateCandidates(mediaType, rawPathID, ev)
	if len(candidates) == 0 {
		return "", resolver.ErrUnsupportedID
	}

	var lastErr error
	for _, cand := range candidates {
		itemID, _, err := s.resolver.Resolve(ctx, user, srv, mediaType, cand)
		if err == nil {
			return itemID, nil
		}
		if errors.Is(err, resolver.ErrNotFound) || errors.Is(err, resolver.ErrUnsupportedID) {
			lastErr = err
			continue
		}
		return "", err
	}
	if lastErr != nil {
		return "", lastErr
	}
	return "", resolver.ErrNotFound
}

func buildWatchStateCandidates(mediaType, rawPathID string, ev WatchStatePushEvent) []string {
	var out []string
	seen := make(map[string]struct{})
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}

	// Native Jellyfin video IDs resolve immediately without any provider ID scan.
	if strings.HasPrefix(ev.VideoID, "jf:") {
		add(ev.VideoID)
	}
	if strings.HasPrefix(rawPathID, "jf:") {
		add(rawPathID)
	}

	seSuffix := ""
	if mediaType == "series" && ev.Season != nil && ev.Episode != nil {
		seSuffix = fmt.Sprintf(":%d:%d", *ev.Season, *ev.Episode)
	}

	// Prefer shared ids map to handle AIOStreams' two-id-space case (e.g. Kitsu videoId with IMDb metaId).
	for _, provider := range []struct {
		key    string
		prefix string
	}{
		{"imdb", ""},
		{"tmdb", "tmdb:"},
		{"tvdb", "tvdb:"},
	} {
		val := ""
		for k, v := range ev.IDs {
			if strings.EqualFold(k, provider.key) {
				val = strings.TrimSpace(v)
				break
			}
		}
		if val == "" {
			continue
		}
		base := val
		if provider.prefix != "" && !strings.HasPrefix(strings.ToLower(base), provider.prefix) {
			base = provider.prefix + base
		}
		add(base + seSuffix)
	}

	add(ev.VideoID)
	add(rawPathID)
	if ev.MetaID != "" {
		add(ev.MetaID + seSuffix)
	}
	return out
}

func (s *Service) resolveCatalogSort(ctx context.Context, searchTerm string) (string, string) {
	if strings.TrimSpace(searchTerm) != "" {
		return "SortName", "Ascending"
	}
	mode := store.CatalogSortDateCreated
	if s.catalogSort != nil {
		if m := s.catalogSort(ctx); m.Valid() {
			mode = m
		}
	}
	switch mode {
	case store.CatalogSortTitle:
		return "SortName", "Ascending"
	case store.CatalogSortReleaseDate:
		return "PremiereDate", "Descending"
	default:
		return "DateCreated", "Descending"
	}
}

func (s *Service) baseURLs(r *http.Request, user *store.User, srv *store.JellyfinServer) (string, string) {
	globalDefault := ""
	if s.globalDeliveryBase != nil {
		globalDefault = s.globalDeliveryBase(r.Context())
	}
	return ResolveDeliveryBaseURLTrusted(r, user, globalDefault, s.isTrustedProxy), ResolveDirectJellyfinBaseURL(user, srv)
}

func (s *Service) logMetaMiss(user *store.User, mediaType, rawID, reason string) {
	if s.logger == nil {
		return
	}
	userID := ""
	if user != nil {
		userID = user.ID
	}
	s.logger.Debug("meta not found",
		"user_id", userID,
		"type", mediaType,
		"id", rawID,
		"reason", reason,
	)
}

func (s *Service) handleUpstreamError(ctx context.Context, w http.ResponseWriter, user *store.User, err error, _ any) {
	if errors.Is(err, jellyfin.ErrUnauthorized) {
		if s.onUnauthorized != nil {
			s.onUnauthorized(ctx, user.ID)
		}
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "jellyfin authentication expired"})
		return
	}
	writeJSON(w, http.StatusBadGateway, map[string]string{"error": "upstream jellyfin error"})
}

func mapViewCollectionType(collectionType string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(collectionType)) {
	case "movies":
		return "movie", true
	case "tvshows":
		return "series", true
	default:
		return "", false
	}
}

func mapCatalogTarget(mediaType, catalogID string) (string, string, bool) {
	var jfType string
	switch mediaType {
	case "movie":
		jfType = "Movie"
	case "series":
		jfType = "Series"
	default:
		return "", "", false
	}
	if strings.HasPrefix(catalogID, CatalogLibraryPrefix) {
		libID := strings.TrimPrefix(catalogID, CatalogLibraryPrefix)
		if libID != "" && !strings.ContainsAny(libID, `/\`) && libID != "." && libID != ".." {
			return jfType, libID, true
		}
		return "", "", false
	}
	if mediaType == "movie" && catalogID == CatalogMoviesID {
		return jfType, "", true
	}
	if mediaType == "series" && catalogID == CatalogSeriesID {
		return jfType, "", true
	}
	return "", "", false
}

func parseCatalogExtra(raw string) (string, int) {
	if strings.TrimSpace(raw) == "" {
		return "", 0
	}
	vals, err := url.ParseQuery(raw)
	if err != nil {
		return "", 0
	}
	search := strings.TrimSpace(vals.Get("search"))
	skip := 0
	if n, err := strconv.Atoi(vals.Get("skip")); err == nil && n > 0 {
		skip = n
	}
	return search, skip
}

func preferredStremioID(item jellyfin.Item) string {
	for _, candidate := range []string{
		strings.ToLower(item.ProviderID("imdb")),
		prefixIfNonEmpty("tmdb:", item.ProviderID("tmdb")),
		prefixIfNonEmpty("tvdb:", item.ProviderID("tvdb")),
	} {
		if candidate == "" {
			continue
		}
		if p, err := resolver.ParseID(candidate); err == nil && p.Season == nil && p.Episode == nil {
			if p.Kind == resolver.KindIMDb {
				return p.BaseID
			}
			return candidate
		}
	}
	return "jf:" + item.ID
}

func prefixIfNonEmpty(prefix, val string) string {
	if val == "" {
		return ""
	}
	return prefix + val
}

func mapMetaPreview(item jellyfin.Item, mediaType, deliveryBase, jfDirectBase string, user *store.User) MetaPreview {
	mp := MetaPreview{
		ID:          preferredStremioID(item),
		Type:        mediaType,
		Name:        item.Name,
		PosterShape: "poster",
	}
	if !user.EnableMeta {
		return mp
	}
	mp.Description = item.Overview
	mp.Genres = item.Genres
	if item.ProductionYear > 0 {
		mp.ReleaseInfo = strconv.Itoa(item.ProductionYear)
	}
	if item.CommunityRating > 0 {
		mp.IMDbRating = fmt.Sprintf("%.1f", item.CommunityRating)
	}
	if user.EnableImages {
		if tag := item.ImageTags["Primary"]; tag != "" {
			mp.Poster = buildImageURL(deliveryBase, jfDirectBase, user, item.ID, "Primary", tag, 400)
		}
		if tag := item.ImageTags["Logo"]; tag != "" {
			mp.Logo = buildImageURL(deliveryBase, jfDirectBase, user, item.ID, "Logo", tag, 600)
		} else if item.ParentLogoImageTag != "" {
			mp.Logo = buildImageURL(deliveryBase, jfDirectBase, user, item.ID, "Logo", item.ParentLogoImageTag, 600)
		}
		if len(item.BackdropImageTags) > 0 {
			mp.Background = buildImageURL(deliveryBase, jfDirectBase, user, item.ID, "Backdrop", item.BackdropImageTags[0], 1280)
		}
	}
	return mp
}

func mapMetaDetail(item jellyfin.Item, mediaType, deliveryBase, jfDirectBase string, user *store.User) MetaDetail {
	md := MetaDetail{
		ID:          preferredStremioID(item),
		Type:        mediaType,
		Name:        item.Name,
		PosterShape: "poster",
		Description: item.Overview,
		Genres:      item.Genres,
		Released:    formatReleased(item.PremiereDate),
	}
	if item.ProductionYear > 0 {
		md.ReleaseInfo = strconv.Itoa(item.ProductionYear)
	}
	if item.CommunityRating > 0 {
		md.IMDbRating = fmt.Sprintf("%.1f", item.CommunityRating)
	}
	if item.RunTimeTicks > 0 {
		minutes := item.RunTimeTicks / (10_000_000 * 60)
		if minutes > 0 {
			md.Runtime = fmt.Sprintf("%d min", minutes)
		}
	}
	if user.EnableImages {
		if tag := item.ImageTags["Primary"]; tag != "" {
			md.Poster = buildImageURL(deliveryBase, jfDirectBase, user, item.ID, "Primary", tag, 600)
		}
		if tag := item.ImageTags["Logo"]; tag != "" {
			md.Logo = buildImageURL(deliveryBase, jfDirectBase, user, item.ID, "Logo", tag, 800)
		} else if item.ParentLogoImageTag != "" {
			md.Logo = buildImageURL(deliveryBase, jfDirectBase, user, item.ID, "Logo", item.ParentLogoImageTag, 800)
		}
		if len(item.BackdropImageTags) > 0 {
			md.Background = buildImageURL(deliveryBase, jfDirectBase, user, item.ID, "Backdrop", item.BackdropImageTags[0], 1920)
		}
	}
	for _, p := range item.People {
		switch strings.ToLower(p.Type) {
		case "actor":
			if len(md.Cast) < 12 && p.Name != "" {
				md.Cast = append(md.Cast, p.Name)
			}
		case "director":
			if p.Name != "" {
				md.Director = append(md.Director, p.Name)
			}
		case "writer":
			if p.Name != "" {
				md.Writer = append(md.Writer, p.Name)
			}
		}
	}
	return md
}

func formatReleased(premiereDate string) string {
	premiereDate = strings.TrimSpace(premiereDate)
	if premiereDate == "" {
		return ""
	}
	if t, err := time.Parse(time.RFC3339Nano, premiereDate); err == nil {
		return t.UTC().Format(time.RFC3339)
	}
	if t, err := time.Parse("2006-01-02", premiereDate); err == nil {
		return t.UTC().Format(time.RFC3339)
	}
	return premiereDate
}

func formatStreamName(prefix string, info jellyfin.MediaInfo) string {
	badgeParts := make([]string, 0, 2)
	if info.Resolution != "" {
		badgeParts = append(badgeParts, info.Resolution)
	}
	if info.HDR != "" {
		badgeParts = append(badgeParts, info.HDR)
	}
	if len(badgeParts) == 0 {
		if info.Container != "" {
			return prefix + "\n" + info.Container
		}
		return prefix
	}
	return prefix + "\n" + strings.Join(badgeParts, " ")
}

func formatStreamDescription(info jellyfin.MediaInfo, modeLabel string) string {
	lines := make([]string, 0, 5)
	if info.Filename != "" {
		lines = append(lines, info.Filename)
	}

	techParts := make([]string, 0, 6)
	if info.Resolution != "" {
		techParts = append(techParts, info.Resolution)
	}
	if info.VideoCodec != "" {
		techParts = append(techParts, info.VideoCodec)
	}
	if info.BitDepth > 0 {
		techParts = append(techParts, fmt.Sprintf("%dbit", info.BitDepth))
	}
	if info.HDR != "" {
		techParts = append(techParts, info.HDR)
	}
	if info.AudioSummary != "" {
		techParts = append(techParts, info.AudioSummary)
	}
	if info.Container != "" {
		techParts = append(techParts, info.Container)
	}
	if len(techParts) > 0 {
		lines = append(lines, strings.Join(techParts, " • "))
	}

	// Emit flag emojis + English names on the audio line so AIOStreams' StreamParser extracts
	// languages natively without accidentally treating subtitle-only languages as audio.
	if len(info.AudioLanguages) > 0 {
		labels := make([]string, 0, len(info.AudioLanguages))
		for _, code := range info.AudioLanguages {
			labels = append(labels, jellyfin.FormatLanguageLabel(code))
		}
		lines = append(lines, strings.Join(labels, " • "))
	}

	if len(info.SubtitleLanguages) > 0 {
		names := make([]string, 0, len(info.SubtitleLanguages))
		for _, code := range info.SubtitleLanguages {
			names = append(names, jellyfin.LanguageDisplayName(code))
		}
		lines = append(lines, "Subs: "+strings.Join(names, ", "))
	}

	metaParts := make([]string, 0, 4)
	if s := jellyfin.FormatBytes(info.Size); s != "" {
		metaParts = append(metaParts, "📦 "+s)
	}
	if b := jellyfin.FormatBitrate(info.Bitrate); b != "" {
		metaParts = append(metaParts, b)
	}
	if d := jellyfin.FormatDuration(info.DurationSeconds); d != "" {
		metaParts = append(metaParts, d)
	}
	metaParts = append(metaParts, modeLabel)
	lines = append(lines, strings.Join(metaParts, " • "))

	return strings.Join(lines, "\n")
}

// buildAIOStreamsFolderName appends probed Jellyfin technical tags to the filename stem
// (without modifying behaviorHints.filename) so AIOStreams' FileParser populates resolution,
// encode, visualTags, audioTags, and audioChannels even when the file on disk is cleanly named.
func buildAIOStreamsFolderName(info jellyfin.MediaInfo) string {
	stem := info.Filename
	if dot := strings.LastIndex(stem, "."); dot > 0 {
		stem = stem[:dot]
	}
	stem = strings.TrimSpace(stem)
	if stem == "" {
		return ""
	}
	lowerFile := strings.ToLower(info.Filename)

	var tags []string
	addIfMissing := func(token string, aliases ...string) {
		if token == "" {
			return
		}
		checks := append([]string{strings.ToLower(token)}, aliases...)
		for _, alias := range checks {
			if alias != "" && strings.Contains(lowerFile, alias) {
				return
			}
		}
		tags = append(tags, token)
	}

	addIfMissing(info.Resolution)
	switch info.VideoCodec {
	case "HEVC":
		addIfMissing("HEVC", "h265", "h.265", "x265")
	case "H.264":
		addIfMissing("H.264", "h264", "avc", "x264")
	default:
		addIfMissing(info.VideoCodec)
	}
	if info.BitDepth > 0 {
		addIfMissing(fmt.Sprintf("%dbit", info.BitDepth), fmt.Sprintf("%d-bit", info.BitDepth))
	}
	for _, tok := range strings.Fields(info.HDR) {
		if tok == "DV" {
			addIfMissing("DV", "dovi", "dolby vision")
		} else {
			addIfMissing(tok)
		}
	}
	if info.AudioCodecTag != "" {
		switch info.AudioCodecTag {
		case "TrueHD Atmos":
			addIfMissing("TrueHD", "truehd")
			addIfMissing("Atmos")
		case "EAC3 Atmos":
			addIfMissing("DDP", "eac3", "dd+")
			addIfMissing("Atmos")
		case "EAC3":
			addIfMissing("DDP", "eac3", "dd+")
		case "DTS-HD MA":
			addIfMissing("DTS-HD.MA", "dts-hd ma", "dtshd")
		case "DTS:X":
			addIfMissing("DTS-X", "dts:x", "dtsx")
		default:
			addIfMissing(strings.ReplaceAll(info.AudioCodecTag, " ", "."))
		}
	}
	addIfMissing(info.AudioChannels)
	if len(tags) == 0 {
		return ""
	}
	return strings.Join(append([]string{stem}, tags...), ".")
}

func buildBingeGroup(userID, groupKey string, info jellyfin.MediaInfo) string {
	quality := strings.ToLower(info.Resolution)
	if quality == "" {
		quality = "direct"
	}
	if info.HDR != "" {
		hdrSlug := strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(info.HDR, " ", "-"), "+", "plus"))
		quality += "-" + hdrSlug
	}
	return fmt.Sprintf("finrelay-%s-%s-%s", shortID(userID), groupKey, quality)
}

func manifestAddonName(srv *store.JellyfinServer) string {
	if srv != nil {
		if name := strings.TrimSpace(srv.Name); name != "" {
			return "FinRelay · " + name
		}
	}
	return "FinRelay"
}

func userPrefix(user *store.User) string {
	if p := strings.TrimSpace(user.StreamNamePrefix); p != "" {
		return p
	}
	return "FinRelay"
}

func credsForUser(user *store.User) jellyfin.Creds {
	return jellyfin.Creds{
		UserID:      user.JellyfinUserID,
		AccessToken: user.JellyfinAccessToken,
		DeviceID:    user.JellyfinDeviceID,
		DeviceName:  "FinRelay",
	}
}

func shortID(id string) string {
	clean := strings.ReplaceAll(id, "-", "")
	if len(clean) > 8 {
		return clean[:8]
	}
	return clean
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(payload)
}
