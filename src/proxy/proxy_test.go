package proxy

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pradumnk-mahanta/finrelay/src/jellyfin"
	"github.com/pradumnk-mahanta/finrelay/src/playback"
	"github.com/pradumnk-mahanta/finrelay/src/store"
)

func TestProxyRangeHeadErrorsAndCancellation(t *testing.T) {
	payload := bytes.Repeat([]byte("0123456789ABCDEF"), 256) // 4096 bytes
	var upstreamCanceled atomic.Bool
	var unauthCalled atomic.Bool

	mockJF := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.Header.Get("Authorization"), `Token="revoked"`) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/Videos/item-1/stream":
			if r.URL.Query().Get("static") != "true" || r.URL.Query().Get("mediaSourceId") != "ms-1" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "video/x-matroska")
			http.ServeContent(w, r, "movie.mkv", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), bytes.NewReader(payload))
		case "/Videos/item-hang/stream":
			w.Header().Set("Content-Type", "video/mp4")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("chunk"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			<-r.Context().Done()
			upstreamCanceled.Store(true)
		case "/Videos/item-500/stream":
			w.WriteHeader(http.StatusInternalServerError)
		case "/Videos/item-1/ms-1/Subtitles/2/0/Stream.srt":
			w.Header().Set("Content-Disposition", `attachment; filename="sub.srt"`)
			_, _ = w.Write([]byte("1\n00:00:00,000 --> 00:00:02,000\nHello\n"))
		case "/Items/item-1/Images/Primary":
			if r.URL.Query().Get("evil") != "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("Content-Disposition", `attachment; filename="poster.jpg"`)
			w.Header().Set("ETag", `"etag-1"`)
			_, _ = w.Write([]byte("JPEGDATA"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockJF.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tr := playback.NewTracker(jellyfin.NewClient("test", mockJF.Client()), playback.Options{
		ActivationBytes: 1024,
		StopGrace:       func() time.Duration { return 50 * time.Millisecond },
		Logger:          logger,
	})
	defer tr.Shutdown(context.Background())

	svc := NewService("test", mockJF.Client(), tr, func(context.Context, string) {
		unauthCalled.Store(true)
	}, logger)

	srv := &store.JellyfinServer{ID: "s1", URL: mockJF.URL}
	user := &store.User{ID: "u1", DisplayName: "Alice", JellyfinUserID: "jf-u1", JellyfinAccessToken: "tok1", JellyfinDeviceID: "dev1"}

	// 1. Range 206 passthrough.
	req := httptest.NewRequest(http.MethodGet, "/t/proxy/stream/item-1/ms-1", nil)
	req.Header.Set("Range", "bytes=100-199")
	rec := httptest.NewRecorder()
	svc.ServeStream(rec, req, user, srv, "item-1", "ms-1")
	if rec.Code != http.StatusPartialContent || rec.Body.Len() != 100 || !bytes.Equal(rec.Body.Bytes(), payload[100:200]) {
		t.Fatalf("Range 206 = (code=%d, len=%d, range=%q)", rec.Code, rec.Body.Len(), rec.Header().Get("Content-Range"))
	}

	// 2. HEAD request returns headers with empty body and does not trigger playback.
	headReq := httptest.NewRequest(http.MethodHead, "/t/proxy/stream/item-1/ms-1", nil)
	headRec := httptest.NewRecorder()
	svc.ServeStream(headRec, headReq, user, srv, "item-1", "ms-1")
	if headRec.Code != http.StatusOK || headRec.Body.Len() != 0 || headRec.Header().Get("Accept-Ranges") != "bytes" {
		t.Fatalf("HEAD = (code=%d, len=%d, accept-ranges=%q)", headRec.Code, headRec.Body.Len(), headRec.Header().Get("Accept-Ranges"))
	}

	// 3. Upstream 404, 500, and 401.
	for _, tc := range []struct {
		item string
		tok  string
		want int
	}{
		{"item-404", "tok1", http.StatusNotFound},
		{"item-500", "tok1", http.StatusInternalServerError},
		{"item-1", "revoked", http.StatusUnauthorized},
	} {
		u := *user
		u.JellyfinAccessToken = tc.tok
		rr := httptest.NewRecorder()
		svc.ServeStream(rr, httptest.NewRequest(http.MethodGet, "/t/proxy/stream/"+tc.item+"/ms-1", nil), &u, srv, tc.item, "ms-1")
		if rr.Code != tc.want {
			t.Errorf("upstream %s => %d, want %d", tc.item, rr.Code, tc.want)
		}
	}
	if !unauthCalled.Load() {
		t.Errorf("expected onUnauthorized on upstream 401")
	}

	// 4. Mid-stream client cancellation cancels upstream request immediately.
	ctx, cancel := context.WithCancel(context.Background())
	hangReq := httptest.NewRequest(http.MethodGet, "/t/proxy/stream/item-hang/ms-1", nil).WithContext(ctx)
	go func() {
		time.Sleep(40 * time.Millisecond)
		cancel()
	}()
	svc.ServeStream(httptest.NewRecorder(), hangReq, user, srv, "item-hang", "ms-1")
	deadline := time.Now().Add(time.Second)
	for !upstreamCanceled.Load() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !upstreamCanceled.Load() {
		t.Fatalf("expected upstream request context cancellation on client disconnect")
	}

	// 5. Subtitle proxy allowlist, MIME type, and Content-Disposition stripping.
	subRec := httptest.NewRecorder()
	svc.ServeSubtitles(subRec, httptest.NewRequest(http.MethodGet, "/t/proxy/subtitles/item-1/ms-1/2.srt", nil), user, srv, "item-1", "ms-1", "2.srt")
	if subRec.Code != http.StatusOK || !strings.HasPrefix(subRec.Header().Get("Content-Type"), "application/x-subrip") || subRec.Header().Get("Content-Disposition") != "" {
		t.Fatalf("subtitle proxy = (code=%d, ct=%q, cd=%q)", subRec.Code, subRec.Header().Get("Content-Type"), subRec.Header().Get("Content-Disposition"))
	}
	badSub := httptest.NewRecorder()
	svc.ServeSubtitles(badSub, httptest.NewRequest(http.MethodGet, "/t/proxy/subtitles/item-1/ms-1/2.exe", nil), user, srv, "item-1", "ms-1", "2.exe")
	if badSub.Code != http.StatusBadRequest {
		t.Fatalf("disallowed subtitle ext => %d, want 400", badSub.Code)
	}

	// 6. Image proxy strips Content-Disposition, sets Cache-Control, and drops unsafe query params.
	imgRec := httptest.NewRecorder()
	svc.ServeImage(imgRec, httptest.NewRequest(http.MethodGet, "/t/proxy/image/item-1/Primary?maxWidth=400&tag=abc&evil=http://169.254.169.254", nil), user, srv, "item-1", "Primary")
	if imgRec.Code != http.StatusOK ||
		imgRec.Header().Get("Content-Disposition") != "" ||
		imgRec.Header().Get("Content-Type") != "image/jpeg" ||
		imgRec.Header().Get("Cache-Control") == "" ||
		imgRec.Body.String() != "JPEGDATA" {
		t.Fatalf("image proxy mismatch: code=%d headers=%v body=%q", imgRec.Code, imgRec.Header(), imgRec.Body.String())
	}

	// 7. Zero-SSRF identifier & allowlist validation.
	for _, bad := range []struct {
		call func(*httptest.ResponseRecorder)
	}{
		{func(rr *httptest.ResponseRecorder) {
			svc.ServeStream(rr, httptest.NewRequest(http.MethodGet, "/", nil), user, srv, "../evil", "ms-1")
		}},
		{func(rr *httptest.ResponseRecorder) {
			svc.ServeStream(rr, httptest.NewRequest(http.MethodGet, "/", nil), user, srv, "item-1", "http://evil")
		}},
		{func(rr *httptest.ResponseRecorder) {
			svc.ServeImage(rr, httptest.NewRequest(http.MethodGet, "/", nil), user, srv, "item-1", "ArbitraryType")
		}},
		{func(rr *httptest.ResponseRecorder) {
			svc.ServeImage(rr, httptest.NewRequest(http.MethodGet, "/", nil), user, srv, "item/1", "Primary")
		}},
	} {
		rr := httptest.NewRecorder()
		bad.call(rr)
		if rr.Code != http.StatusBadRequest {
			t.Errorf("expected 400 on unsafe identifier, got %d", rr.Code)
		}
	}

	// 8. Cross-host redirect must be blocked (SSRF guard).
	evilTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("INTERNAL_SECRET"))
	}))
	defer evilTarget.Close()
	redirJF := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, evilTarget.URL+"/secret", http.StatusFound)
	}))
	defer redirJF.Close()
	redirSvc := NewService("test", redirJF.Client(), nil, nil, logger)
	redirRec := httptest.NewRecorder()
	redirSvc.ServeStream(redirRec, httptest.NewRequest(http.MethodGet, "/t/proxy/stream/item-1/ms-1", nil), user, &store.JellyfinServer{ID: "s2", URL: redirJF.URL}, "item-1", "ms-1")
	if redirRec.Code != http.StatusBadGateway || strings.Contains(redirRec.Body.String(), "INTERNAL_SECRET") {
		t.Fatalf("expected cross-host redirect blocked with 502, got (%d, %q)", redirRec.Code, redirRec.Body.String())
	}
}
