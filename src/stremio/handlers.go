package stremio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/pradumnk-mahanta/finrelay/src/jellyfin"
	"github.com/pradumnk-mahanta/finrelay/src/playback"
	"github.com/pradumnk-mahanta/finrelay/src/resolver"
	"github.com/pradumnk-mahanta/finrelay/src/store"
)

const (
	CatalogMoviesID      = "finrelay-movies"
	CatalogSeriesID      = "finrelay-series"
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
	version            string
	globalDeliveryBase func(ctx context.Context) string
	onUnauthorized     OnUnauthorizedFunc
}

// SetTracker attaches a playback Tracker used to ingest AIOStreams watch_state v2 push events.
func (s *Service) SetTracker(tr *playback.Tracker) {
	s.tracker = tr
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
// The addon name displays only the Jellyfin server name (falling back to stream prefix / "FinRelay").
func (s *Service) BuildManifest(user *store.User, srv *store.JellyfinServer) Manifest {
	addonName := manifestAddonName(user, srv)
	resources := make([]any, 0, 5)
	catalogs := make([]CatalogDefinition, 0, 2)

	if user.ShowCatalog || user.EnableSearch {
		resources = append(resources, "catalog")
		var extra []CatalogExtra
		if user.EnableSearch {
			extra = append(extra, CatalogExtra{
				Name:       "search",
				IsRequired: !user.ShowCatalog,
			})
		}
		extra = append(extra, CatalogExtra{Name: "skip"})
		catalogs = append(catalogs,
			CatalogDefinition{Type: "movie", ID: CatalogMoviesID, Name: addonName + " Movies", Extra: extra},
			CatalogDefinition{Type: "series", ID: CatalogSeriesID, Name: addonName + " Series", Extra: extra},
		)
	}

	resources = append(resources, "meta", "stream")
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
		Resources:   resources,
		Types:       []string{"movie", "series"},
		IDPrefixes:  []string{"jf:", "tt", "tmdb:", "tvdb:"},
		Catalogs:    catalogs,
		WatchState: &WatchStateManifest{
			Version: 2,
			Push: &WatchStatePushManifest{
				Events: []string{"start", "pause", "stop", "played", "unplayed"},
			},
		},
	}
}

// ServeManifest writes /{token}/manifest.json.
func (s *Service) ServeManifest(w http.ResponseWriter, user *store.User, srv *store.JellyfinServer) {
	writeJSON(w, http.StatusOK, s.BuildManifest(user, srv))
}

// ServeCatalog handles /{token}/catalog/{type}/{id}.json and /{extra}.json.
func (s *Service) ServeCatalog(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer, mediaType, catalogID, extraRaw string) {
	jfType, ok := mapCatalogType(mediaType, catalogID)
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
	resp, err := s.jf.GetItems(r.Context(), srv.InternalURL, creds, jellyfin.ItemsQuery{
		IncludeItemTypes: []string{jfType},
		SearchTerm:       searchTerm,
		StartIndex:       skip,
		Limit:            catalogPageSize,
	})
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
	if mediaType != "movie" && mediaType != "series" {
		writeJSON(w, http.StatusNotFound, MetaResponse{Meta: nil})
		return
	}

	itemID, _, err := s.resolver.Resolve(r.Context(), user, srv, mediaType, rawID)
	if err != nil {
		if errors.Is(err, resolver.ErrNotFound) || errors.Is(err, resolver.ErrUnsupportedID) {
			writeJSON(w, http.StatusNotFound, MetaResponse{Meta: nil})
			return
		}
		s.handleUpstreamError(r.Context(), w, user, err, MetaResponse{Meta: nil})
		return
	}

	creds := credsForUser(user)
	item, err := s.jf.GetItem(r.Context(), srv.InternalURL, creds, itemID)
	if err != nil {
		if errors.Is(err, jellyfin.ErrNotFound) {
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
		episodes, err := s.jf.GetEpisodes(r.Context(), srv.InternalURL, creds, item.ID, nil)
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
			v := Video{
				ID:       "jf:" + ep.ID,
				Title:    ep.Name,
				Season:   season,
				Episode:  episode,
				Overview: ep.Overview,
				Released: formatReleased(ep.PremiereDate),
			}
			if tag := ep.ImageTags["Primary"]; tag != "" {
				v.Thumbnail = buildImageURL(deliveryBase, jfDirectBase, user, ep.ID, "Primary", tag, 640)
			}
			meta.Videos = append(meta.Videos, v)
		}
	}

	writeJSON(w, http.StatusOK, MetaResponse{Meta: &meta})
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
		if errors.Is(err, resolver.ErrNotFound) || errors.Is(err, resolver.ErrUnsupportedID) {
			writeJSON(w, http.StatusOK, StreamResponse{Streams: []Stream{}})
			return
		}
		s.handleUpstreamError(r.Context(), w, user, err, StreamResponse{Streams: []Stream{}})
		return
	}

	creds := credsForUser(user)
	info, err := s.jf.GetPlaybackInfo(r.Context(), srv.InternalURL, creds, itemID)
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
				VideoSize:   parsedMedia.Size,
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
	info, err := s.jf.GetPlaybackInfo(r.Context(), srv.InternalURL, creds, itemID)
	if err != nil {
		if errors.Is(err, jellyfin.ErrNotFound) {
			writeJSON(w, http.StatusOK, SubtitlesResponse{Subtitles: []Subtitle{}})
			return
		}
		s.handleUpstreamError(r.Context(), w, user, err, SubtitlesResponse{Subtitles: []Subtitle{}})
		return
	}

	deliveryBase, jfDirectBase := s.baseURLs(r, user, srv)
	subs := make([]Subtitle, 0)
	for _, ms := range info.MediaSources {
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
		err = s.jf.MarkItemPlayed(r.Context(), srv.InternalURL, creds, itemID)
	case "unplayed":
		err = s.jf.MarkItemUnplayed(r.Context(), srv.InternalURL, creds, itemID)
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

func (s *Service) baseURLs(r *http.Request, user *store.User, srv *store.JellyfinServer) (string, string) {
	globalDefault := ""
	if s.globalDeliveryBase != nil {
		globalDefault = s.globalDeliveryBase(r.Context())
	}
	return ResolveDeliveryBaseURL(r, user, globalDefault), ResolveDirectJellyfinBaseURL(user, srv)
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

func mapCatalogType(mediaType, catalogID string) (string, bool) {
	switch mediaType {
	case "movie":
		if catalogID == CatalogMoviesID {
			return "Movie", true
		}
	case "series":
		if catalogID == CatalogSeriesID {
			return "Series", true
		}
	}
	return "", false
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

func mapMetaPreview(item jellyfin.Item, mediaType, deliveryBase, jfDirectBase string, user *store.User) MetaPreview {
	mp := MetaPreview{
		ID:          "jf:" + item.ID,
		Type:        mediaType,
		Name:        item.Name,
		PosterShape: "poster",
		Description: item.Overview,
		Genres:      item.Genres,
	}
	if item.ProductionYear > 0 {
		mp.ReleaseInfo = strconv.Itoa(item.ProductionYear)
	}
	if item.CommunityRating > 0 {
		mp.IMDbRating = fmt.Sprintf("%.1f", item.CommunityRating)
	}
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
	return mp
}

func mapMetaDetail(item jellyfin.Item, mediaType, deliveryBase, jfDirectBase string, user *store.User) MetaDetail {
	md := MetaDetail{
		ID:          "jf:" + item.ID,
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

	videoParts := make([]string, 0, 4)
	if info.Resolution != "" {
		videoParts = append(videoParts, info.Resolution)
	}
	if info.VideoCodec != "" {
		videoParts = append(videoParts, info.VideoCodec)
	}
	if info.HDR != "" {
		videoParts = append(videoParts, info.HDR)
	}
	if info.Container != "" {
		videoParts = append(videoParts, info.Container)
	}
	if len(videoParts) > 0 {
		lines = append(lines, "Video: "+strings.Join(videoParts, " | "))
	}

	if info.AudioSummary != "" || len(info.AudioLanguages) > 0 {
		audioLine := "Audio: " + info.AudioSummary
		if info.AudioSummary == "" {
			audioLine = "Audio:"
		}
		if len(info.AudioLanguages) > 0 {
			audioLine += " [" + strings.Join(info.AudioLanguages, ", ") + "]"
		}
		lines = append(lines, strings.TrimSpace(audioLine))
	}

	if len(info.SubtitleLanguages) > 0 {
		lines = append(lines, "Subs: ["+strings.Join(info.SubtitleLanguages, ", ")+"]")
	}

	metaParts := make([]string, 0, 3)
	if s := jellyfin.FormatBytes(info.Size); s != "" {
		metaParts = append(metaParts, s)
	}
	if b := jellyfin.FormatBitrate(info.Bitrate); b != "" {
		metaParts = append(metaParts, b)
	}
	metaParts = append(metaParts, modeLabel)
	lines = append(lines, strings.Join(metaParts, " • "))

	return strings.Join(lines, "\n")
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

func manifestAddonName(user *store.User, srv *store.JellyfinServer) string {
	if srv != nil {
		if name := strings.TrimSpace(srv.Name); name != "" {
			return name
		}
	}
	return userPrefix(user)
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
	_ = json.NewEncoder(w).Encode(payload)
}
