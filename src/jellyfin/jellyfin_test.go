package jellyfin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestBuildAuthHeaderSanitizesValues(t *testing.T) {
	h := BuildAuthHeader("1.0\r\n", "dev\"1", "Alice\nPhone", "tok\"en")
	if strings.ContainsAny(h, "\r\n") {
		t.Fatalf("header contained CRLF: %q", h)
	}
	if !strings.Contains(h, `Client="FinRelay"`) ||
		!strings.Contains(h, `Device="AlicePhone"`) ||
		!strings.Contains(h, `DeviceId="dev1"`) ||
		!strings.Contains(h, `Token="token"`) {
		t.Fatalf("unexpected header: %s", h)
	}

	noTok := BuildAuthHeader("1.0", "dev1", "FinRelay", "")
	if strings.Contains(noTok, "Token=") {
		t.Fatalf("expected Token omitted when empty: %s", noTok)
	}
}

func TestCredsAndAuthResultRedactSecrets(t *testing.T) {
	c := Creds{UserID: "u1", AccessToken: "super-secret-jf-token", DeviceID: "dev1"}
	if strings.Contains(c.LogValue().String(), c.AccessToken) {
		t.Fatalf("Creds.LogValue leaked AccessToken")
	}
	a := AuthResult{UserID: "u1", AccessToken: "super-secret-jf-token", Username: "alice"}
	if strings.Contains(a.LogValue().String(), a.AccessToken) {
		t.Fatalf("AuthResult.LogValue leaked AccessToken")
	}
}

func TestClientAgainstMockJellyfin(t *testing.T) {
	ctx := context.Background()
	var (
		mu             sync.Mutex
		lastAuthHeader string
		playbackEvents []string
		playbackAuto   *bool
	)

	s1, e1 := 1, 1
	s1b, e2 := 1, 2
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		lastAuthHeader = r.Header.Get("Authorization")
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/System/Info/Public":
			_ = json.NewEncoder(w).Encode(PublicSystemInfo{
				ID: "srv-1", ServerName: "Home JF", Version: "10.10.3",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			if strings.Contains(r.Header.Get("Authorization"), "Token=") {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["Username"] != "alice" || body["Pw"] != "pw123" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "tok-alice",
				"ServerId":    "srv-1",
				"User":        map[string]any{"Id": "u-alice", "Name": "alice"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/Users/u-alice/Views":
			if !strings.Contains(r.Header.Get("Authorization"), `Token="tok-alice"`) {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(ItemsResponse{
				Items: []Item{{ID: "lib-1", Name: "Movies", CollectionType: "movies"}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/Users/u-alice/Items":
			if !strings.Contains(r.Header.Get("Authorization"), `Token="tok-alice"`) {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			pid := r.URL.Query().Get("AnyProviderIdEquals")
			parent := r.URL.Query().Get("ParentId")
			switch {
			case pid == "imdb.tt0133093":
				// Return a mismatched item alongside the true match to test strict verification.
				_ = json.NewEncoder(w).Encode(ItemsResponse{
					Items: []Item{
						{ID: "wrong-item", Name: "Wrong", ProviderIDs: map[string]string{"Imdb": "tt9999999"}},
						{ID: "matrix-id", Name: "The Matrix", ProviderIDs: map[string]string{"Imdb": "tt0133093"}},
					},
				})
			case pid == "imdb.tt9000001":
				// Force bare fallback by returning empty on prefixed query.
				_ = json.NewEncoder(w).Encode(ItemsResponse{Items: []Item{}})
			case pid == "tt9000001":
				_ = json.NewEncoder(w).Encode(ItemsResponse{
					Items: []Item{{ID: "fallback-id", Name: "Fallback Movie", ProviderIDs: map[string]string{"imdb": "tt9000001"}}},
				})
			case pid == "tmdb.603":
				_ = json.NewEncoder(w).Encode(ItemsResponse{
					Items: []Item{{ID: "matrix-id", Name: "The Matrix", ProviderIDs: map[string]string{"Tmdb": "603"}}},
				})
			case pid == "tvdb.81189":
				_ = json.NewEncoder(w).Encode(ItemsResponse{
					Items: []Item{{ID: "bb-series", Name: "Breaking Bad", ProviderIDs: map[string]string{"Tvdb": "81189"}}},
				})
			case parent == "lib-1":
				_ = json.NewEncoder(w).Encode(ItemsResponse{
					Items: []Item{
						{ID: "m2", Name: "Zeta", SortName: "Zeta"},
						{ID: "m1", Name: "Alpha", SortName: "Alpha"},
					},
				})
			case parent == "lib-2":
				_ = json.NewEncoder(w).Encode(ItemsResponse{
					Items: []Item{
						{ID: "m1", Name: "Alpha", SortName: "Alpha"}, // duplicate to test dedupe
						{ID: "m3", Name: "Beta", SortName: "Beta"},
					},
				})
			default:
				_ = json.NewEncoder(w).Encode(ItemsResponse{Items: []Item{}})
			}
		case r.Method == http.MethodGet && r.URL.Path == "/Users/u-alice/Items/matrix-id":
			_ = json.NewEncoder(w).Encode(Item{ID: "matrix-id", Name: "The Matrix", ProductionYear: 1999})
		case r.Method == http.MethodGet && r.URL.Path == "/Users/u-alice/Items/err500":
			w.WriteHeader(http.StatusInternalServerError)
		case r.Method == http.MethodGet && r.URL.Path == "/Shows/bb-series/Episodes":
			_ = json.NewEncoder(w).Encode(ItemsResponse{
				Items: []Item{
					{ID: "bb-s1e1", Name: "Pilot", ParentIndexNumber: &s1, IndexNumber: &e1},
					{ID: "bb-s1e2", Name: "Cat's in the Bag...", ParentIndexNumber: &s1b, IndexNumber: &e2},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/Items/matrix-id/PlaybackInfo":
			var body struct {
				AutoOpenLiveStream bool `json:"AutoOpenLiveStream"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			v := body.AutoOpenLiveStream
			playbackAuto = &v
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(PlaybackInfo{
				PlaySessionID: "ps-123",
				MediaSources: []MediaSource{
					{ID: "ms-4k", Container: "mkv", Size: 1000},
					{ID: "ms-1080p", Container: "mp4", Size: 500},
				},
			})
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/Sessions/Playing"):
			mu.Lock()
			playbackEvents = append(playbackEvents, r.URL.Path)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mock.Close()

	client := NewClient("0.1.0-test", mock.Client())

	info, err := client.GetPublicSystemInfo(ctx, mock.URL)
	if err != nil || info.ServerName != "Home JF" {
		t.Fatalf("GetPublicSystemInfo = (%+v, %v)", info, err)
	}

	auth, err := client.AuthenticateByName(ctx, mock.URL, "finrelay-u1", "FinRelay", "alice", "pw123")
	if err != nil || auth.AccessToken != "tok-alice" || auth.UserID != "u-alice" {
		t.Fatalf("AuthenticateByName = (%+v, %v)", auth, err)
	}

	creds := Creds{UserID: auth.UserID, AccessToken: auth.AccessToken, DeviceID: "finrelay-u1", DeviceName: "FinRelay"}

	// Wrong token returns ErrUnauthorized.
	badCreds := creds
	badCreds.AccessToken = "revoked"
	if _, err := client.GetUserViews(ctx, mock.URL, badCreds); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("revoked token err = %v, want ErrUnauthorized", err)
	}

	views, err := client.GetUserViews(ctx, mock.URL, creds)
	if err != nil || len(views) != 1 || views[0].ID != "lib-1" {
		t.Fatalf("GetUserViews = (%+v, %v)", views, err)
	}

	// Multi-library merge, dedupe, sort, and pagination.
	merged, err := client.GetItems(ctx, mock.URL, creds, ItemsQuery{
		IncludeItemTypes: []string{"Movie"},
		ParentIDs:        []string{"lib-1", "lib-2"},
		StartIndex:       1,
		Limit:            2,
	})
	if err != nil || len(merged.Items) != 2 || merged.Items[0].ID != "m3" || merged.Items[1].ID != "m2" {
		t.Fatalf("merged GetItems = (%+v, %v), want [m3, m2]", merged, err)
	}

	// Provider ID strict matching + fallback + episode lookup.
	it, err := client.FindItemByProviderID(ctx, mock.URL, creds, "imdb", "tt0133093", "Movie", nil, nil)
	if err != nil || it.ID != "matrix-id" {
		t.Fatalf("imdb match = (%+v, %v)", it, err)
	}
	fb, err := client.FindItemByProviderID(ctx, mock.URL, creds, "imdb", "tt9000001", "Movie", nil, nil)
	if err != nil || fb.ID != "fallback-id" {
		t.Fatalf("imdb fallback = (%+v, %v)", fb, err)
	}
	tm, err := client.FindItemByProviderID(ctx, mock.URL, creds, "tmdb", "603", "Movie", nil, nil)
	if err != nil || tm.ID != "matrix-id" {
		t.Fatalf("tmdb match = (%+v, %v)", tm, err)
	}
	ep, err := client.FindItemByProviderID(ctx, mock.URL, creds, "tvdb", "81189", "Series", &s1b, &e2)
	if err != nil || ep.ID != "bb-s1e2" {
		t.Fatalf("tvdb episode match = (%+v, %v)", ep, err)
	}
	missingEp := 99
	if _, err := client.FindItemByProviderID(ctx, mock.URL, creds, "tvdb", "81189", "Series", &s1, &missingEp); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing episode err = %v, want ErrNotFound", err)
	}

	// GetItem + path traversal guard + 500 error.
	item, err := client.GetItem(ctx, mock.URL, creds, "matrix-id")
	if err != nil || item.ProductionYear != 1999 {
		t.Fatalf("GetItem = (%+v, %v)", item, err)
	}
	if _, err := client.GetItem(ctx, mock.URL, creds, "../secret"); err == nil {
		t.Fatalf("expected path traversal rejection")
	}
	var apiErr *APIError
	if _, err := client.GetItem(ctx, mock.URL, creds, "err500"); !errors.As(err, &apiErr) || apiErr.StatusCode != 500 {
		t.Fatalf("err500 = %v, want APIError(500)", err)
	}

	// PlaybackInfo sends AutoOpenLiveStream: false and returns all MediaSources.
	pb, err := client.GetPlaybackInfo(ctx, mock.URL, creds, "matrix-id")
	if err != nil || len(pb.MediaSources) != 2 || pb.PlaySessionID != "ps-123" {
		t.Fatalf("GetPlaybackInfo = (%+v, %v)", pb, err)
	}
	if playbackAuto == nil || *playbackAuto {
		t.Fatalf("expected AutoOpenLiveStream=false")
	}

	// Playback reporting endpoints.
	rep := PlaybackReport{ItemID: "matrix-id", MediaSourceID: "ms-4k", PlaySessionID: "ps-123", PlayMethod: "DirectStream"}
	if err := client.ReportPlaybackStart(ctx, mock.URL, creds, rep); err != nil {
		t.Fatalf("ReportPlaybackStart: %v", err)
	}
	if err := client.ReportPlaybackProgress(ctx, mock.URL, creds, rep); err != nil {
		t.Fatalf("ReportPlaybackProgress: %v", err)
	}
	if err := client.ReportPlaybackStopped(ctx, mock.URL, creds, rep); err != nil {
		t.Fatalf("ReportPlaybackStopped: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(playbackEvents) != 3 {
		t.Fatalf("playbackEvents = %v, want 3 events", playbackEvents)
	}
	if !strings.Contains(lastAuthHeader, `DeviceId="finrelay-u1"`) {
		t.Fatalf("unexpected auth header: %s", lastAuthHeader)
	}
}

func TestFindItemFallbackWhenAnyProviderIdEqualsIgnored(t *testing.T) {
	ctx := context.Background()
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/Users/u1/Items":
			// Simulate stock Jellyfin ignoring AnyProviderIdEquals and returning unfiltered pages.
			start := r.URL.Query().Get("StartIndex")
			if start == "500" {
				_ = json.NewEncoder(w).Encode(ItemsResponse{
					TotalRecordCount: 501,
					Items: []Item{{
						ID:          "target-movie",
						Name:        "Target Movie",
						ProviderIDs: map[string]string{"Imdb": "tt39139925"},
					}},
				})
				return
			}
			// Page 1 returns 500 unrelated items when called with Limit=500, or 1 unrelated item for Limit=25.
			if r.URL.Query().Get("Limit") == "25" {
				_ = json.NewEncoder(w).Encode(ItemsResponse{
					TotalRecordCount: 501,
					Items:            []Item{{ID: "unrelated-1", Name: "Unrelated", ProviderIDs: map[string]string{"Imdb": "tt0000001"}}},
				})
				return
			}
			page1 := make([]Item, 500)
			for i := range page1 {
				page1[i] = Item{ID: "u-item", ProviderIDs: map[string]string{"Imdb": "tt0000001"}}
			}
			_ = json.NewEncoder(w).Encode(ItemsResponse{TotalRecordCount: 501, Items: page1})
		case r.Method == http.MethodGet && r.URL.Path == "/Users/u1/Items/target-movie":
			_ = json.NewEncoder(w).Encode(Item{
				ID:          "target-movie",
				Name:        "Target Movie",
				ProviderIDs: map[string]string{"Imdb": "tt39139925"},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mock.Close()

	client := NewClient("test", mock.Client())
	creds := Creds{UserID: "u1", AccessToken: "tok1", DeviceID: "dev1"}
	got, err := client.FindItemByProviderID(ctx, mock.URL, creds, "imdb", "tt39139925", "Movie", nil, nil)
	if err != nil || got.ID != "target-movie" {
		t.Fatalf("FindItemByProviderID stock JF fallback = (%+v, %v), want target-movie", got, err)
	}
}

func TestParseMediaSourceAndLanguages(t *testing.T) {
	ms := MediaSource{
		ID:           "ms1",
		Path:         `D:\Media\Movies\The.Matrix.1999.2160p.DV.HDR10.mkv`,
		Container:    "mkv",
		Size:         42_949_672_960,
		Bitrate:      52_500_000,
		RunTimeTicks: 8160 * 10_000_000,
		MediaStreams: []MediaStream{
			{Type: "Video", Codec: "hevc", Width: 3840, Height: 1600, BitDepth: 10, VideoRangeType: "DOVIWithHDR10", DvProfile: 7},
			{Type: "Audio", Codec: "truehd", Profile: "Dolby TrueHD + Dolby Atmos", Channels: 8, Language: "eng"},
			{Type: "Audio", Codec: "ac3", Channels: 6, Language: "es-MX"},
			{Type: "Subtitle", Codec: "subrip", Language: "en"},
			{Type: "Subtitle", Codec: "hdmv_pgs_subtitle", Language: "fre"}, // unsupported image sub
			{Type: "Subtitle", Codec: "webvtt", Title: "Spanish (SDH)"},
		},
	}

	info := ParseMediaSource(ms, "Fallback")
	if info.Filename != "The.Matrix.1999.2160p.DV.HDR10.mkv" {
		t.Errorf("Filename = %q", info.Filename)
	}
	if info.Resolution != "2160p" || info.VideoCodec != "HEVC" || info.BitDepth != 10 || info.HDR != "DV HDR10" || info.DurationSeconds != 8160 {
		t.Errorf("unexpected video info: %+v", info)
	}
	if info.AudioSummary != "TrueHD Atmos 7.1" {
		t.Errorf("AudioSummary = %q", info.AudioSummary)
	}
	if got := FormatDuration(info.DurationSeconds); got != "2h 16m" {
		t.Errorf("FormatDuration = %q, want 2h 16m", got)
	}
	if got := FormatLanguageLabel("eng"); got != "🇬🇧 English" {
		t.Errorf("FormatLanguageLabel(eng) = %q", got)
	}
	if got := FormatLanguageLabel("tam"); got != "Tamil" {
		t.Errorf("FormatLanguageLabel(tam) = %q, want unflagged Tamil", got)
	}
	if info.IsWebReady {
		t.Errorf("MKV should not be marked web-ready")
	}
	if strings.Join(info.AudioLanguages, ",") != "eng,spa" {
		t.Errorf("AudioLanguages = %v", info.AudioLanguages)
	}
	if strings.Join(info.SubtitleLanguages, ",") != "eng,spa" {
		t.Errorf("SubtitleLanguages = %v", info.SubtitleLanguages)
	}
	if got := FormatBytes(info.Size); got != "40.00 GB" {
		t.Errorf("FormatBytes = %q", got)
	}
	if got := FormatBitrate(info.Bitrate); got != "52.5 Mbps" {
		t.Errorf("FormatBitrate = %q", got)
	}

	if ext, ok := NormalizeSubtitleCodec("webvtt"); !ok || ext != "vtt" {
		t.Errorf("webvtt => (%q, %v)", ext, ok)
	}
	if ext, ok := NormalizeSubtitleCodec("ass"); !ok || ext != "srt" {
		t.Errorf("ass => (%q, %v)", ext, ok)
	}
	if ext, ok := NormalizeSubtitleCodec("mov_text"); !ok || ext != "srt" {
		t.Errorf("mov_text => (%q, %v)", ext, ok)
	}
	if _, ok := NormalizeSubtitleCodec("sub"); ok {
		t.Errorf("sub (ambiguous VobSub) should be rejected")
	}
	if _, ok := NormalizeSubtitleCodec("pgssub"); ok {
		t.Errorf("pgssub should be rejected")
	}
	if _, ok := NormalizeSubtitleCodec("dvdsub"); ok {
		t.Errorf("dvdsub should be rejected")
	}
	if got := NormalizeLangISO6392("", "fr-CA"); got != "fre" {
		t.Errorf("fr-CA => %q, want fre", got)
	}
	if got := NormalizeLangISO6392("", "", "Unknown Track"); got != "und" {
		t.Errorf("unknown => %q, want und", got)
	}
}

func TestParseMediaSourceSkipsCoverArtAndPrefersDefaultAudio(t *testing.T) {
	ms := MediaSource{
		Path:      "/anime/Show.S01E01.mkv",
		Container: "mkv",
		MediaStreams: []MediaStream{
			{Index: 0, Type: "Video", Codec: "mjpeg", Width: 600, Height: 900},
			{Index: 1, Type: "Video", Codec: "hevc", Width: 1920, Height: 1080, BitDepth: 10},
			{Index: 2, Type: "Audio", Codec: "aac", Channels: 2, Language: "eng", IsDefault: false},
			{Index: 3, Type: "Audio", Codec: "flac", Channels: 6, Language: "jpn", IsDefault: true},
			{Index: 4, Type: "Subtitle", Codec: "sub", Language: "eng"},
			{Index: 5, Type: "Subtitle", Codec: "ass", Language: "eng"},
		},
	}
	info := ParseMediaSource(ms, "fallback")
	if info.VideoCodec != "HEVC" || info.Resolution != "1080p" || info.BitDepth != 10 {
		t.Fatalf("expected cover art skipped, got video=%+v", info)
	}
	if info.AudioCodecTag != "FLAC" || info.AudioChannels != "5.1" {
		t.Fatalf("expected default audio selected, got audio=(%s, %s)", info.AudioCodecTag, info.AudioChannels)
	}
	if strings.Join(info.AudioLanguages, ",") != "eng,jpn" {
		t.Fatalf("expected all audio languages preserved, got %v", info.AudioLanguages)
	}
	if strings.Join(info.SubtitleLanguages, ",") != "eng" {
		t.Fatalf("expected ass subtitle kept and sub dropped, got %v", info.SubtitleLanguages)
	}
}

func TestSameOriginRedirectPolicy(t *testing.T) {
	policy := SameOriginRedirectPolicy(2)
	orig, _ := http.NewRequest(http.MethodGet, "https://jf.example.com/Videos/1/stream", nil)

	sameHost, _ := http.NewRequest(http.MethodGet, "https://jf.example.com/jellyfin/Videos/1/stream", nil)
	if err := policy(sameHost, []*http.Request{orig}); err != nil {
		t.Fatalf("same-host https redirect rejected: %v", err)
	}

	crossHost, _ := http.NewRequest(http.MethodGet, "http://169.254.169.254/latest/meta-data", nil)
	if err := policy(crossHost, []*http.Request{orig}); err == nil {
		t.Fatalf("expected cross-host redirect blocked")
	}

	downgrade, _ := http.NewRequest(http.MethodGet, "http://jf.example.com/Videos/1/stream", nil)
	if err := policy(downgrade, []*http.Request{orig}); err == nil {
		t.Fatalf("expected https->http downgrade blocked")
	}

	if err := policy(sameHost, []*http.Request{orig, sameHost}); err == nil {
		t.Fatalf("expected redirect limit enforced")
	}
}
