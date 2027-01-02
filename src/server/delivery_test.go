package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/pradumnk-mahanta/finrelay/src/jellyfin"
	"github.com/pradumnk-mahanta/finrelay/src/resolver"
	"github.com/pradumnk-mahanta/finrelay/src/store"
	"github.com/pradumnk-mahanta/finrelay/src/stremio"
)

func TestDeliveryStremioMultiUserIsolation(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	var playingCalls atomic.Int32
	var aliceAuthCalls atomic.Int32
	var bobAuthCalls atomic.Int32

	season1, ep1 := 1, 1
	mockJF := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/Sessions/Playing") {
			playingCalls.Add(1)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if strings.Contains(auth, `Token="revoked-tok"`) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if strings.Contains(auth, `Token="alice-jf-token"`) {
			aliceAuthCalls.Add(1)
		} else if strings.Contains(auth, `Token="bob-jf-token"`) {
			bobAuthCalls.Add(1)
		} else {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/Views"):
			if strings.Contains(r.URL.Path, "/u-alice/") {
				_ = json.NewEncoder(w).Encode(jellyfin.ItemsResponse{
					Items: []jellyfin.Item{
						{ID: "lib-movies", Name: "Movies", CollectionType: "movies"},
						{ID: "lib-shows", Name: "TV Shows", CollectionType: "tvshows"},
						{ID: "lib-music", Name: "Music", CollectionType: "music"},
					},
				})
			} else {
				_ = json.NewEncoder(w).Encode(jellyfin.ItemsResponse{
					Items: []jellyfin.Item{
						{ID: "lib-kids", Name: "Kids", CollectionType: "movies"},
					},
				})
			}
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/Items"):
			search := r.URL.Query().Get("SearchTerm")
			includeType := r.URL.Query().Get("IncludeItemTypes")
			isAlice := strings.Contains(r.URL.Path, "/u-alice/")
			switch {
			case isAlice && search == "Jack & Jill":
				_ = json.NewEncoder(w).Encode(jellyfin.ItemsResponse{
					Items: []jellyfin.Item{{ID: "jf-jj", Name: "Jack & Jill", ProductionYear: 2011}},
				})
			case includeType == "Series":
				_ = json.NewEncoder(w).Encode(jellyfin.ItemsResponse{
					TotalRecordCount: 1,
					Items:            []jellyfin.Item{{ID: "jf-bb", Name: "Breaking Bad", ProviderIDs: map[string]string{"Tvdb": "81189", "Imdb": "tt0903747"}}},
				})
			case isAlice:
				_ = json.NewEncoder(w).Encode(jellyfin.ItemsResponse{
					TotalRecordCount: 1,
					Items: []jellyfin.Item{{
						ID:                "jf-matrix",
						Name:              "The Matrix",
						ProductionYear:    1999,
						Overview:          "Simulation thriller",
						Genres:            []string{"Sci-Fi"},
						CommunityRating:   8.7,
						ProviderIDs:       map[string]string{"Imdb": "tt0133093", "Tmdb": "603"},
						ImageTags:         map[string]string{"Primary": "img-tag-1"},
						BackdropImageTags: []string{"bd-tag-1"},
					}},
				})
			default:
				_ = json.NewEncoder(w).Encode(jellyfin.ItemsResponse{
					TotalRecordCount: 1,
					Items: []jellyfin.Item{{
						ID: "jf-toy", Name: "Toy Story", ProductionYear: 1995,
						ProviderIDs: map[string]string{"Imdb": "tt0114709"},
						ImageTags:   map[string]string{"Primary": "toy-tag"},
					}},
				})
			}
		case r.Method == http.MethodGet && r.URL.Path == "/Users/u-alice/Items/jf-matrix":
			_ = json.NewEncoder(w).Encode(jellyfin.Item{
				ID: "jf-matrix", Name: "The Matrix", ProductionYear: 1999,
				PremiereDate: "1999-03-31T00:00:00Z", RunTimeTicks: 8160 * 10_000_000,
				ImageTags: map[string]string{"Primary": "img-tag-1"},
				People:    []jellyfin.Person{{Name: "Keanu Reeves", Type: "Actor"}, {Name: "Wachowskis", Type: "Director"}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/Users/u-alice/Items/jf-bb":
			_ = json.NewEncoder(w).Encode(jellyfin.Item{
				ID: "jf-bb", Name: "Breaking Bad", ProductionYear: 2008,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/Shows/jf-bb/Episodes":
			_ = json.NewEncoder(w).Encode(jellyfin.ItemsResponse{
				Items: []jellyfin.Item{{
					ID: "jf-bb-s1e1", Name: "Pilot", ParentIndexNumber: &season1, IndexNumber: &ep1,
					Overview: "Walter starts cooking", PremiereDate: "2008-01-20",
					ImageTags: map[string]string{"Primary": "ep1-tag"},
				}},
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/PlaybackInfo"):
			_ = json.NewEncoder(w).Encode(jellyfin.PlaybackInfo{
				PlaySessionID: "ps-xyz",
				MediaSources: []jellyfin.MediaSource{
					{
						ID: "ms-4k", Path: "/media/movies/The.Matrix.1999.2160p.DV.mkv",
						Container: "mkv", Size: 40_000_000_000, Bitrate: 48_000_000, RunTimeTicks: 8160 * 10_000_000,
						MediaStreams: []jellyfin.MediaStream{
							{Index: 0, Type: "Video", Codec: "hevc", Width: 3840, Height: 1600, BitDepth: 10, VideoRangeType: "DOVI"},
							{Index: 1, Type: "Audio", Codec: "truehd", Profile: "Dolby TrueHD + Dolby Atmos", Channels: 8, Language: "eng"},
							{Index: 2, Type: "Subtitle", Codec: "subrip", Language: "en", IsForced: true},
							{Index: 3, Type: "Subtitle", Codec: "webvtt", DisplayLanguage: "Spanish", IsHearingImpair: true},
							{Index: 4, Type: "Subtitle", Codec: "pgssub", Language: "fre"}, // image sub filtered out
						},
					},
					{
						ID: "ms-1080p", Path: "/media/movies/The.Matrix.1999.1080p.mp4",
						Container: "mp4", Size: 6_000_000_000, Bitrate: 7_500_000,
						MediaStreams: []jellyfin.MediaStream{
							{Index: 0, Type: "Video", Codec: "h264", Width: 1920, Height: 1080},
							{Index: 1, Type: "Audio", Codec: "aac", Channels: 2, Language: "eng"},
						},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockJF.Close()

	srv, err := st.CreateServer(ctx, store.ServerInput{
		Name:      "Home",
		URL:       mockJF.URL,
		IsDefault: true,
	})
	if err != nil {
		t.Fatalf("CreateServer: %v", err)
	}

	alice, err := st.CreateUser(ctx, store.CreateUserInput{
		ServerID: srv.ID, DisplayName: "Alice", JellyfinUsername: "alice",
		JellyfinUserID: "u-alice", JellyfinAccessToken: "alice-jf-token",
		DeliveryMode: store.DeliveryModeProxied, ShowCatalog: true,
		EnableSearch: true, EnableSubtitles: true, EnableImages: true, AllowedLibraryIDs: []string{"lib-movies"},
		Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateUser alice: %v", err)
	}
	bob, err := st.CreateUser(ctx, store.CreateUserInput{
		ServerID: srv.ID, DisplayName: "Bob", JellyfinUsername: "bob",
		JellyfinUserID: "u-bob", JellyfinAccessToken: "bob-jf-token",
		DeliveryMode: store.DeliveryModeDirect, ShowCatalog: false,
		EnableSearch: true, EnableSubtitles: false, EnableImages: true, AllowedLibraryIDs: []string{"lib-kids"},
		StreamNamePrefix: "BobJF", Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateUser bob: %v", err)
	}

	jfClient := jellyfin.NewClient("0.1.0-test", mockJF.Client())
	res := resolver.New(jfClient, resolver.DefaultCacheTTL)
	mux := NewDeliveryMux(st, jfClient, res, nil, nil, logger, "0.1.0-test")

	// 1. Dynamic manifests format addon name as "FinRelay · <ServerName>".
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+alice.ManifestToken+"/manifest.json", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("alice manifest = %d", rec.Code)
	}
	var aliceManifest stremio.Manifest
	if err := json.Unmarshal(rec.Body.Bytes(), &aliceManifest); err != nil {
		t.Fatalf("decode alice manifest: %v", err)
	}
	if aliceManifest.Name != "FinRelay · Home" || aliceManifest.Logo != stremio.DefaultLogoURL ||
		len(aliceManifest.Catalogs) != 2 ||
		aliceManifest.Catalogs[0].ID != "finrelay-lib-lib-movies" || aliceManifest.Catalogs[0].Name != "Movies" ||
		aliceManifest.Catalogs[1].ID != "finrelay-lib-lib-shows" || aliceManifest.Catalogs[1].Name != "TV Shows" ||
		aliceManifest.Catalogs[0].Extra[0].IsRequired {
		t.Fatalf("unexpected alice manifest: %+v", aliceManifest)
	}
	foundMetaObj := false
	for _, rEntry := range aliceManifest.Resources {
		if str, ok := rEntry.(string); ok && str == "meta" {
			t.Fatalf("expected meta resource scoped as object with jf: idPrefix, got plain string: %+v", aliceManifest.Resources)
		}
		if obj, ok := rEntry.(map[string]any); ok && obj["name"] == "meta" {
			foundMetaObj = true
			rawPrefixes, _ := obj["idPrefixes"].([]any)
			if len(rawPrefixes) != 1 || rawPrefixes[0] != "jf:" {
				t.Fatalf("expected meta idPrefixes [\"jf:\"], got %+v", obj["idPrefixes"])
			}
		}
	}
	if !foundMetaObj {
		t.Fatalf("expected meta resource object on alice manifest, got %+v", aliceManifest.Resources)
	}

	// Verify public /logo.png returns a valid PNG for GET and empty body for HEAD, plus HTTPS forwarded logo URL.
	logoRec := httptest.NewRecorder()
	mux.ServeHTTP(logoRec, httptest.NewRequest(http.MethodGet, "/logo.png", nil))
	if logoRec.Code != http.StatusOK || logoRec.Header().Get("Content-Type") != "image/png" ||
		!bytes.HasPrefix(logoRec.Body.Bytes(), []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}) {
		t.Fatalf("GET /logo.png = (code=%d, ct=%q, len=%d)", logoRec.Code, logoRec.Header().Get("Content-Type"), logoRec.Body.Len())
	}
	logoHead := httptest.NewRecorder()
	mux.ServeHTTP(logoHead, httptest.NewRequest(http.MethodHead, "/logo.png", nil))
	if logoHead.Code != http.StatusOK || logoHead.Body.Len() != 0 {
		t.Fatalf("HEAD /logo.png = (code=%d, len=%d)", logoHead.Code, logoHead.Body.Len())
	}
	httpsManifestReq := httptest.NewRequest(http.MethodGet, "/"+alice.ManifestToken+"/manifest.json", nil)
	httpsManifestReq.RemoteAddr = "172.18.0.5:4444"
	httpsManifestReq.Header.Set("X-Forwarded-Proto", "https")
	httpsManifestReq.Header.Set("X-Forwarded-Host", "finrelay.example.com")
	// Untrusted proxy headers must be ignored (falls back to DefaultLogoURL).
	untrustedRec := httptest.NewRecorder()
	mux.ServeHTTP(untrustedRec, httpsManifestReq)
	var untrustedManifest stremio.Manifest
	_ = json.Unmarshal(untrustedRec.Body.Bytes(), &untrustedManifest)
	if untrustedManifest.Logo != stremio.DefaultLogoURL {
		t.Fatalf("expected untrusted X-Forwarded-* ignored (fallback logo), got %q", untrustedManifest.Logo)
	}
	// Trusted proxy headers yield the forwarded HTTPS logo URL.
	trustedMux := NewDeliveryMuxWithOptions(st, jfClient, res, nil, nil, nil, func(addr string) bool {
		return addr == "172.18.0.5:4444"
	}, logger, "0.1.0-test")
	httpsRec := httptest.NewRecorder()
	trustedMux.ServeHTTP(httpsRec, httpsManifestReq)
	var httpsManifest stremio.Manifest
	_ = json.Unmarshal(httpsRec.Body.Bytes(), &httpsManifest)
	if httpsManifest.Logo != "https://finrelay.example.com/logo.png" {
		t.Fatalf("expected forwarded HTTPS logo URL from trusted proxy, got %q", httpsManifest.Logo)
	}

	if aliceManifest.Catalogs[0].ShowInHome != nil {
		t.Fatalf("alice catalog should omit showInHome when ShowCatalog=true, got %v", *aliceManifest.Catalogs[0].ShowInHome)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+bob.ManifestToken+"/manifest.json", nil))
	var bobManifest stremio.Manifest
	_ = json.Unmarshal(rec.Body.Bytes(), &bobManifest)
	if bobManifest.Name != "FinRelay · Home" || bobManifest.ID == aliceManifest.ID ||
		len(bobManifest.Catalogs) != 1 || bobManifest.Catalogs[0].ID != "finrelay-lib-lib-kids" ||
		!bobManifest.Catalogs[0].Extra[0].IsRequired ||
		bobManifest.Catalogs[0].ShowInHome == nil || *bobManifest.Catalogs[0].ShowInHome {
		t.Fatalf("bob manifest should expose only Kids library with search isRequired=true and showInHome=false: %+v", bobManifest)
	}
	if !strings.Contains(rec.Body.String(), `"showInHome":false`) {
		t.Fatalf("expected explicit showInHome:false in bob manifest JSON, got %s", rec.Body.String())
	}
	if aliceManifest.WatchState == nil || aliceManifest.WatchState.Version != 2 || aliceManifest.WatchState.Push == nil {
		t.Fatalf("expected watchState v2 push declared on manifest: %+v", aliceManifest)
	}
	for _, rEntry := range bobManifest.Resources {
		if str, ok := rEntry.(string); ok && str == "subtitles" {
			t.Fatalf("bob manifest should omit subtitles resource")
		}
	}
	// When both ShowCatalog and EnableSearch are false, manifest omits "catalog" resource and emits catalogs: [].
	stremioSvcNoCat := stremio.NewService(jfClient, res, "0.1.0-test", nil, nil)
	noCatUser := *bob
	noCatUser.ShowCatalog = false
	noCatUser.EnableSearch = false
	noCatManifest := stremioSvcNoCat.BuildManifest(&noCatUser, srv, nil)
	if len(noCatManifest.Catalogs) != 0 {
		t.Fatalf("expected empty catalogs when ShowCatalog=false and EnableSearch=false, got %+v", noCatManifest.Catalogs)
	}
	for _, rEntry := range noCatManifest.Resources {
		if str, ok := rEntry.(string); ok && str == "catalog" {
			t.Fatalf("expected catalog resource omitted when ShowCatalog=false and EnableSearch=false")
		}
	}
	noCatJSON, _ := json.Marshal(noCatManifest)
	if !strings.Contains(string(noCatJSON), `"catalogs":[]`) {
		t.Fatalf("expected JSON catalogs:[] when disabled, got %s", noCatJSON)
	}

	// 2. Catalog isolation (per-library catalog ID) + encoded '&' search + proxied vs direct image URLs.
	req := httptest.NewRequest(http.MethodGet, "/"+alice.ManifestToken+"/catalog/movie/finrelay-lib-lib-movies.json", nil)
	req.Host = "finrelay.internal:7000"
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("alice catalog = %d", rec.Code)
	}
	var cat stremio.CatalogResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &cat)
	if len(cat.Metas) != 1 || cat.Metas[0].Name != "The Matrix" || cat.Metas[0].ID != "tt0133093" {
		t.Fatalf("unexpected alice catalog: %+v", cat)
	}
	if !strings.HasPrefix(cat.Metas[0].Poster, "http://finrelay.internal:7000/"+alice.ManifestToken+"/proxy/image/jf-matrix/Primary") {
		t.Fatalf("expected proxied poster URL, got %q", cat.Metas[0].Poster)
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+alice.ManifestToken+"/catalog/movie/finrelay-movies/search=Jack+%26+Jill.json", nil))
	var searchCat stremio.CatalogResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &searchCat)
	if len(searchCat.Metas) != 1 || searchCat.Metas[0].ID != "jf:jf-jj" {
		t.Fatalf("encoded '&' search failed: %+v", searchCat)
	}

	// Bob has ShowCatalog=false: empty home catalog, non-empty search with direct Jellyfin image URL on Manifest Direct.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+bob.DirectManifestToken+"/catalog/movie/finrelay-movies.json", nil))
	_ = json.Unmarshal(rec.Body.Bytes(), &searchCat)
	if len(searchCat.Metas) != 0 {
		t.Fatalf("bob home catalog should be empty: %+v", searchCat)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+bob.DirectManifestToken+"/catalog/movie/finrelay-movies/search=toy.json", nil))
	_ = json.Unmarshal(rec.Body.Bytes(), &searchCat)
	if len(searchCat.Metas) != 1 || !strings.HasPrefix(searchCat.Metas[0].Poster, mockJF.URL+"/Items/jf-toy/Images/Primary") {
		t.Fatalf("bob search expected direct JF image URL: %+v", searchCat)
	}

	// 3. Meta for movie (jf:) and series (tt -> episodes).
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+alice.ManifestToken+"/meta/movie/jf:jf-matrix.json", nil))
	var metaResp stremio.MetaResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &metaResp)
	if rec.Code != http.StatusOK || metaResp.Meta == nil || metaResp.Meta.Runtime != "136 min" || len(metaResp.Meta.Cast) != 1 {
		t.Fatalf("alice movie meta mismatch: code=%d meta=%+v", rec.Code, metaResp.Meta)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+alice.ManifestToken+"/meta/series/tt0903747.json", nil))
	_ = json.Unmarshal(rec.Body.Bytes(), &metaResp)
	if rec.Code != http.StatusOK || metaResp.Meta == nil || metaResp.Meta.ID != "tt0903747" || len(metaResp.Meta.Videos) != 1 || metaResp.Meta.Videos[0].ID != "tt0903747:1:1" {
		t.Fatalf("alice series meta mismatch: code=%d meta=%+v", rec.Code, metaResp.Meta)
	}

	// 4. Streams: all MediaSources, Proxied secret-free vs Direct per-user token, %3A encoding, trusted X-Forwarded-*.
	streamReq := httptest.NewRequest(http.MethodGet, "/"+alice.ManifestToken+"/stream/movie/tmdb%3A603.json", nil)
	streamReq.RemoteAddr = "172.18.0.5:4444"
	streamReq.Header.Set("X-Forwarded-Proto", "https")
	streamReq.Header.Set("X-Forwarded-Host", "finrelay.example.com")
	rec = httptest.NewRecorder()
	trustedMux.ServeHTTP(rec, streamReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("alice stream = %d", rec.Code)
	}
	bodyStr := rec.Body.String()
	if strings.Contains(bodyStr, "alice-jf-token") || strings.Contains(bodyStr, mockJF.URL) {
		t.Fatalf("PROXIED MODE LEAKED JELLYFIN URL OR TOKEN: %s", bodyStr)
	}
	var aliceStreams stremio.StreamResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &aliceStreams)
	if len(aliceStreams.Streams) != 2 {
		t.Fatalf("expected both MediaSources, got %d", len(aliceStreams.Streams))
	}
	if !strings.HasPrefix(aliceStreams.Streams[0].URL, "https://finrelay.example.com/"+alice.ManifestToken+"/proxy/stream/jf-matrix/ms-4k") {
		t.Fatalf("unexpected proxied stream URL: %s", aliceStreams.Streams[0].URL)
	}
	if aliceStreams.Streams[0].BehaviorHints.Filename != "The.Matrix.1999.2160p.DV.mkv" ||
		aliceStreams.Streams[0].BehaviorHints.VideoSize != 40_000_000_000 ||
		aliceStreams.Streams[0].BehaviorHints.Duration != 8160 ||
		!strings.Contains(aliceStreams.Streams[0].BehaviorHints.FolderName, "HEVC.10bit.TrueHD.Atmos.7.1") ||
		!strings.Contains(aliceStreams.Streams[0].Description, "🇬🇧 English") ||
		strings.Contains(aliceStreams.Streams[0].Description, "🇪🇸 Spanish") || // subtitle-only language must NOT carry a flag
		!strings.Contains(aliceStreams.Streams[0].Description, "Subs: English, Spanish") ||
		!aliceStreams.Streams[0].BehaviorHints.NotWebReady ||
		aliceStreams.Streams[1].BehaviorHints.NotWebReady {
		t.Fatalf("unexpected stream hints/desc: %+v", aliceStreams.Streams)
	}

	// Direct mode stream for Bob via Manifest Direct and TVDb episode ID (%3A encoded).
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+bob.DirectManifestToken+"/stream/series/tvdb%3A81189%3A1%3A1.json", nil))
	var bobStreams stremio.StreamResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &bobStreams)
	if len(bobStreams.Streams) != 2 {
		t.Fatalf("expected 2 direct streams for bob, got %d", len(bobStreams.Streams))
	}
	u := bobStreams.Streams[0].URL
	if !strings.HasPrefix(u, mockJF.URL+"/Videos/jf-bb-s1e1/stream?") ||
		!strings.Contains(u, "api_key=bob-jf-token") ||
		!strings.Contains(u, "DeviceId="+bob.JellyfinDeviceID) ||
		!strings.Contains(u, "PlaySessionId=ps-xyz") ||
		strings.Contains(u, "alice-jf-token") {
		t.Fatalf("unexpected bob direct stream URL: %s", u)
	}
	if !strings.HasPrefix(bobStreams.Streams[0].Name, "BobJF\n2160p DV") {
		t.Fatalf("unexpected bob stream name: %q", bobStreams.Streams[0].Name)
	}
	if !strings.Contains(bobStreams.Streams[0].BehaviorHints.BingeGroup, "-81189-") {
		t.Fatalf("expected series base ID in bingeGroup: %q", bobStreams.Streams[0].BehaviorHints.BingeGroup)
	}

	// Unknown ID returns empty streams list cleanly.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+alice.ManifestToken+"/stream/movie/kitsu:999.json", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"streams":[]`) {
		t.Fatalf("unsupported ID stream = (%d, %s)", rec.Code, rec.Body.String())
	}

	// 5. Subtitles: Alice gets text subs (forced/sdh preserved, pgssub dropped); Bob gets empty.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+alice.ManifestToken+"/subtitles/movie/tt0133093.json", nil))
	var aliceSubs stremio.SubtitlesResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &aliceSubs)
	if len(aliceSubs.Subtitles) != 2 ||
		aliceSubs.Subtitles[0].Lang != "eng" || !strings.Contains(aliceSubs.Subtitles[0].ID, "forced") ||
		!strings.HasSuffix(aliceSubs.Subtitles[0].URL, "/proxy/subtitles/jf-matrix/ms-4k/2.srt") ||
		aliceSubs.Subtitles[1].Lang != "spa" || !strings.Contains(aliceSubs.Subtitles[1].ID, "sdh") ||
		!strings.HasSuffix(aliceSubs.Subtitles[1].URL, "/proxy/subtitles/jf-matrix/ms-4k/3.vtt") {
		t.Fatalf("unexpected alice subtitles: %+v", aliceSubs.Subtitles)
	}
	if strings.Contains(rec.Body.String(), "alice-jf-token") {
		t.Fatalf("proxied subtitles leaked Jellyfin token")
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+bob.ManifestToken+"/subtitles/movie/tt0133093.json", nil))
	var bobSubs stremio.SubtitlesResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &bobSubs)
	if len(bobSubs.Subtitles) != 0 {
		t.Fatalf("bob subtitles should be empty when disabled: %+v", bobSubs.Subtitles)
	}

	// 5b. Disabling EnableImages omits poster/background/logo/thumbnail and returns 404 on /proxy/image.
	if _, err := st.UpdateUser(ctx, alice.ID, store.UpdateUserInput{
		DisplayName: alice.DisplayName, DeliveryMode: alice.DeliveryMode,
		ShowCatalog: true, EnableSearch: true, EnableSubtitles: true, EnableImages: false, Enabled: true,
	}); err != nil {
		t.Fatalf("disable images: %v", err)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+alice.ManifestToken+"/catalog/movie/finrelay-lib-lib-movies.json", nil))
	var noImgCat stremio.CatalogResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &noImgCat)
	if len(noImgCat.Metas) != 1 || noImgCat.Metas[0].Poster != "" || noImgCat.Metas[0].Background != "" || noImgCat.Metas[0].Logo != "" {
		t.Fatalf("expected images omitted when EnableImages=false: %+v", noImgCat.Metas)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+alice.ManifestToken+"/meta/series/tt0903747.json", nil))
	var noImgMeta stremio.MetaResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &noImgMeta)
	if noImgMeta.Meta == nil || noImgMeta.Meta.Poster != "" || len(noImgMeta.Meta.Videos) != 1 || noImgMeta.Meta.Videos[0].Thumbnail != "" {
		t.Fatalf("expected meta & video thumbnails omitted when EnableImages=false: %+v", noImgMeta.Meta)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+alice.ManifestToken+"/proxy/image/jf-matrix/Primary", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on /proxy/image when EnableImages=false, got %d", rec.Code)
	}

	// 5c. Disabling EnableMeta omits "meta" resource, returns 404 on /meta and /proxy/image,
	// and strips description/genres/releaseInfo/imdbRating/images from catalog previews.
	metaFalse := false
	if _, err := st.UpdateUser(ctx, alice.ID, store.UpdateUserInput{
		DisplayName: alice.DisplayName, DeliveryMode: alice.DeliveryMode,
		ShowCatalog: true, EnableSearch: true, EnableSubtitles: true, EnableMeta: &metaFalse, EnableImages: true, Enabled: true,
	}); err != nil {
		t.Fatalf("disable meta: %v", err)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+alice.ManifestToken+"/manifest.json", nil))
	var noMetaManifest stremio.Manifest
	_ = json.Unmarshal(rec.Body.Bytes(), &noMetaManifest)
	for _, rEntry := range noMetaManifest.Resources {
		if str, ok := rEntry.(string); ok && str == "meta" {
			t.Fatalf("expected meta resource omitted when EnableMeta=false: %+v", noMetaManifest.Resources)
		}
		if obj, ok := rEntry.(map[string]any); ok && obj["name"] == "meta" {
			t.Fatalf("expected meta resource object omitted when EnableMeta=false: %+v", noMetaManifest.Resources)
		}
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+alice.ManifestToken+"/meta/series/tt0903747.json", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on /meta when EnableMeta=false, got %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+alice.ManifestToken+"/catalog/movie/finrelay-lib-lib-movies.json", nil))
	var noMetaCat stremio.CatalogResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &noMetaCat)
	if len(noMetaCat.Metas) != 1 {
		t.Fatalf("expected 1 catalog preview when EnableMeta=false, got %+v", noMetaCat.Metas)
	}
	mp := noMetaCat.Metas[0]
	if mp.ID == "" || mp.Type != "movie" || mp.Name == "" ||
		mp.Description != "" || len(mp.Genres) != 0 || mp.ReleaseInfo != "" || mp.IMDbRating != "" ||
		mp.Poster != "" || mp.Background != "" || mp.Logo != "" {
		t.Fatalf("expected minimal catalog preview when EnableMeta=false, got %+v", mp)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+alice.ManifestToken+"/proxy/image/jf-matrix/Primary", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on /proxy/image when EnableMeta=false, got %d", rec.Code)
	}
	metaTrue := true
	if _, err := st.UpdateUser(ctx, alice.ID, store.UpdateUserInput{
		DisplayName: alice.DisplayName, DeliveryMode: alice.DeliveryMode,
		ShowCatalog: true, EnableSearch: true, EnableSubtitles: true, EnableMeta: &metaTrue, EnableImages: true, Enabled: true,
	}); err != nil {
		t.Fatalf("re-enable meta: %v", err)
	}

	// 6. Token rotation immediately invalidates old manifest URL.
	oldAliceToken := alice.ManifestToken
	newAliceToken, err := st.RotateUserManifestToken(ctx, alice.ID)
	if err != nil {
		t.Fatalf("RotateUserManifestToken: %v", err)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+oldAliceToken+"/manifest.json", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("rotated old token = %d, want 404", rec.Code)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+newAliceToken+"/manifest.json", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("rotated new token = %d, want 200", rec.Code)
	}

	// 6b. Dual manifest tokens: primary Proxied token cannot downgrade via ?mode=direct,
	// and secondary Direct token emits Direct URLs while rejecting /proxy/* routes.
	aliceDirectToken, err := st.RotateUserDirectManifestToken(ctx, alice.ID)
	if err != nil {
		t.Fatalf("RotateUserDirectManifestToken: %v", err)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+newAliceToken+"/stream/movie/jf:jf-matrix.json?mode=direct", nil))
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "alice-jf-token") || !strings.Contains(rec.Body.String(), "/proxy/stream/jf-matrix/") {
		t.Fatalf("primary proxied token must ignore ?mode=direct: (%d, %s)", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+aliceDirectToken+"/manifest.json", nil))
	var directManifest stremio.Manifest
	if err := json.Unmarshal(rec.Body.Bytes(), &directManifest); err != nil {
		t.Fatalf("decode direct alias manifest: %v", err)
	}
	if directManifest.ID != aliceManifest.ID+".direct" || directManifest.Name != "FinRelay · Home (Direct)" {
		t.Fatalf("unexpected direct alias manifest identity: %+v", directManifest)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+aliceDirectToken+"/stream/movie/jf:jf-matrix.json", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), mockJF.URL+"/Videos/jf-matrix/stream?") || !strings.Contains(rec.Body.String(), "api_key=alice-jf-token") {
		t.Fatalf("direct alias token should emit Direct stream URLs: (%d, %s)", rec.Code, rec.Body.String())
	}
	for _, proxyPath := range []string{"/proxy/stream/jf-matrix/ms-4k", "/proxy/subtitles/jf-matrix/ms-4k/2.srt", "/proxy/image/jf-matrix/Primary"} {
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+aliceDirectToken+proxyPath, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("direct alias token %s = %d, want 404", proxyPath, rec.Code)
		}
	}
	if err := st.DisableUserDirectManifestToken(ctx, alice.ID); err != nil {
		t.Fatalf("DisableUserDirectManifestToken: %v", err)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+aliceDirectToken+"/manifest.json", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("disabled direct alias token = %d, want 404", rec.Code)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+newAliceToken+"/manifest.json", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("primary token should stay valid after disabling direct token, got %d", rec.Code)
	}

	// 7. Jellyfin 401 marks user expired and fails closed without retrying Jellyfin.
	if err := st.UpdateUserAuth(ctx, alice.ID, "alice", "u-alice", "revoked-tok", store.AuthStatusActive); err != nil {
		t.Fatalf("UpdateUserAuth revoked: %v", err)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+newAliceToken+"/stream/movie/jf:jf-matrix.json", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked JF token stream = %d, want 401", rec.Code)
	}
	reloaded, _ := st.GetUser(ctx, alice.ID)
	if reloaded.AuthStatus != store.AuthStatusExpired {
		t.Fatalf("expected user auth_status=expired, got %s", reloaded.AuthStatus)
	}
	beforeAliceCalls := aliceAuthCalls.Load()
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+newAliceToken+"/manifest.json", nil))
	if rec.Code != http.StatusUnauthorized || aliceAuthCalls.Load() != beforeAliceCalls {
		t.Fatalf("expired user should fail closed with 401 without calling JF")
	}

	// Guardrail #5: ZERO false playback sessions reported from Stremio handlers.
	if playingCalls.Load() != 0 {
		t.Fatalf("FALSE PLAYBACK LOGGING: /Sessions/Playing called %d times!", playingCalls.Load())
	}
	if bobAuthCalls.Load() == 0 {
		t.Fatalf("expected Bob requests to authenticate with Bob's token")
	}
}

func TestCatalogSortSubtitlesGetItemAndPreferredIDValidation(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	var (
		lastSortBy    string
		lastSortOrder string
		playbackCalls atomic.Int32
	)
	mockJF := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/Items"):
			lastSortBy = r.URL.Query().Get("SortBy")
			lastSortOrder = r.URL.Query().Get("SortOrder")
			_ = json.NewEncoder(w).Encode(jellyfin.ItemsResponse{
				Items: []jellyfin.Item{
					{ID: "bad-ids", Name: "Malformed IDs", ProviderIDs: map[string]string{"Imdb": "0133093", "Tmdb": "notanumber"}},
					{ID: "good-id", Name: "Good", ProviderIDs: map[string]string{"Imdb": "TT0133093"}},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/Users/u1/Items/item-subs":
			_ = json.NewEncoder(w).Encode(jellyfin.Item{
				ID: "item-subs", Name: "Sub Test",
				MediaSources: []jellyfin.MediaSource{{
					ID: "ms1", Container: "mkv",
					MediaStreams: []jellyfin.MediaStream{
						{Index: 2, Type: "Subtitle", Codec: "ass", Language: "jpn"},
						{Index: 3, Type: "Subtitle", Codec: "sub", Language: "eng"},
					},
				}},
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/PlaybackInfo"):
			playbackCalls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockJF.Close()

	srv, err := st.CreateServer(ctx, store.ServerInput{Name: "Home", URL: mockJF.URL, IsDefault: true})
	if err != nil {
		t.Fatalf("CreateServer: %v", err)
	}
	user, err := st.CreateUser(ctx, store.CreateUserInput{
		ServerID: srv.ID, DisplayName: "Alice", JellyfinUsername: "alice",
		JellyfinUserID: "u1", JellyfinAccessToken: "tok", ShowCatalog: true,
		EnableSearch: true, EnableSubtitles: true, EnableImages: true, Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	mux := NewDeliveryMux(st, jellyfin.NewClient("test", mockJF.Client()), nil, nil, nil, logger, "test")

	// Default catalog sort is DateCreated Descending; malformed provider IDs fall back to jf:.
	catRec := httptest.NewRecorder()
	mux.ServeHTTP(catRec, httptest.NewRequest(http.MethodGet, "/"+user.ManifestToken+"/catalog/movie/finrelay-movies.json", nil))
	if catRec.Code != http.StatusOK || lastSortBy != "DateCreated" || lastSortOrder != "Descending" {
		t.Fatalf("default catalog sort = (%d, %q, %q), want (200, DateCreated, Descending)", catRec.Code, lastSortBy, lastSortOrder)
	}
	var catResp stremio.CatalogResponse
	_ = json.Unmarshal(catRec.Body.Bytes(), &catResp)
	if len(catResp.Metas) != 2 || catResp.Metas[0].ID != "jf:bad-ids" || catResp.Metas[1].ID != "tt0133093" {
		t.Fatalf("unexpected preferredStremioID results: %+v", catResp.Metas)
	}

	// Search queries stay sorted by SortName Ascending.
	searchRec := httptest.NewRecorder()
	mux.ServeHTTP(searchRec, httptest.NewRequest(http.MethodGet, "/"+user.ManifestToken+"/catalog/movie/finrelay-movies/search=good.json", nil))
	if searchRec.Code != http.StatusOK || lastSortBy != "SortName" || lastSortOrder != "Ascending" {
		t.Fatalf("search catalog sort = (%d, %q, %q), want (200, SortName, Ascending)", searchRec.Code, lastSortBy, lastSortOrder)
	}

	// Updating CatalogSort to release_date applies PremiereDate Descending on non-search rows.
	if err := st.SetSetting(ctx, store.SettingCatalogSort, string(store.CatalogSortReleaseDate)); err != nil {
		t.Fatalf("SetSetting catalog_sort: %v", err)
	}
	relRec := httptest.NewRecorder()
	mux.ServeHTTP(relRec, httptest.NewRequest(http.MethodGet, "/"+user.ManifestToken+"/catalog/movie/finrelay-movies.json", nil))
	if relRec.Code != http.StatusOK || lastSortBy != "PremiereDate" || lastSortOrder != "Descending" {
		t.Fatalf("release_date catalog sort = (%d, %q, %q), want (200, PremiereDate, Descending)", relRec.Code, lastSortBy, lastSortOrder)
	}

	// /subtitles uses GetItem MediaSources without calling PlaybackInfo, keeps ass, drops sub.
	subRec := httptest.NewRecorder()
	mux.ServeHTTP(subRec, httptest.NewRequest(http.MethodGet, "/"+user.ManifestToken+"/subtitles/movie/jf:item-subs.json", nil))
	if subRec.Code != http.StatusOK || playbackCalls.Load() != 0 {
		t.Fatalf("subtitles = (%d, body=%s, playbackCalls=%d)", subRec.Code, subRec.Body.String(), playbackCalls.Load())
	}
	var subResp stremio.SubtitlesResponse
	_ = json.Unmarshal(subRec.Body.Bytes(), &subResp)
	if len(subResp.Subtitles) != 1 || subResp.Subtitles[0].Lang != "jpn" {
		t.Fatalf("expected only jpn ass subtitle (sub dropped), got %+v", subResp.Subtitles)
	}
}

func TestDeliveryMetaNotFoundDebugLog(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	mockJF := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/Items") {
			_ = json.NewEncoder(w).Encode(jellyfin.ItemsResponse{TotalRecordCount: 0, Items: []jellyfin.Item{}})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer mockJF.Close()

	srv, err := st.CreateServer(ctx, store.ServerInput{Name: "Home", URL: mockJF.URL, IsDefault: true})
	if err != nil {
		t.Fatalf("CreateServer: %v", err)
	}
	user, err := st.CreateUser(ctx, store.CreateUserInput{
		ServerID: srv.ID, DisplayName: "Carol", JellyfinUsername: "carol",
		JellyfinUserID: "u-carol", JellyfinAccessToken: "secret-jf-token",
		DeliveryMode: store.DeliveryModeProxied, ShowCatalog: true,
		EnableSearch: true, EnableSubtitles: true, EnableImages: true, Enabled: true,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	jfClient := jellyfin.NewClient("0.1.0-test", mockJF.Client())
	res := resolver.New(jfClient, resolver.DefaultCacheTTL)
	mux := NewDeliveryMux(st, jfClient, res, nil, nil, logger, "0.1.0-test")

	cases := []struct {
		path   string
		reason string
	}{
		{"/meta/movie/tt9999999.json", "not_found"},
		{"/meta/movie/kitsu:123.json", "unsupported_id"},
		{"/meta/movie/jf:missing.json", "jellyfin_not_found"},
		{"/meta/other/tt9999999.json", "unsupported_type"},
	}
	for _, tc := range cases {
		logBuf.Reset()
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+user.ManifestToken+tc.path, nil))
		if rec.Code != http.StatusNotFound || strings.TrimSpace(rec.Body.String()) != `{"meta":null}` {
			t.Fatalf("GET %s = (%d, %q), want (404, {\"meta\":null})", tc.path, rec.Code, rec.Body.String())
		}
		out := logBuf.String()
		if !strings.Contains(out, `"msg":"meta not found"`) || !strings.Contains(out, `"reason":"`+tc.reason+`"`) {
			t.Fatalf("GET %s missing expected debug log for reason %q: %s", tc.path, tc.reason, out)
		}
		if strings.Contains(out, user.ManifestToken) || strings.Contains(out, "secret-jf-token") {
			t.Fatalf("GET %s leaked secret in debug log: %s", tc.path, out)
		}
	}

	metaFalse := false
	if _, err := st.UpdateUser(ctx, user.ID, store.UpdateUserInput{
		DisplayName: user.DisplayName, DeliveryMode: user.DeliveryMode,
		ShowCatalog: true, EnableSearch: true, EnableSubtitles: true,
		EnableMeta: &metaFalse, EnableImages: true, Enabled: true,
	}); err != nil {
		t.Fatalf("disable meta: %v", err)
	}
	logBuf.Reset()
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+user.ManifestToken+"/meta/movie/jf:missing.json", nil))
	if rec.Code != http.StatusNotFound || strings.TrimSpace(rec.Body.String()) != `{"meta":null}` {
		t.Fatalf("meta disabled GET = (%d, %q)", rec.Code, rec.Body.String())
	}
	out := logBuf.String()
	if !strings.Contains(out, `"reason":"meta_disabled"`) {
		t.Fatalf("expected meta_disabled debug log, got: %s", out)
	}
	if strings.Contains(out, user.ManifestToken) || strings.Contains(out, "secret-jf-token") {
		t.Fatalf("meta disabled leaked secret in debug log: %s", out)
	}
}
