package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pradumnk-mahanta/finrelay/src/jellyfin"
	"github.com/pradumnk-mahanta/finrelay/src/playback"
	"github.com/pradumnk-mahanta/finrelay/src/store"
)

const (
	copyBufferSize    = 64 * 1024 // constant 64 KiB streaming buffer
	maxDrainBodyBytes = 4096
	maxIDLength       = 128
)

var copyBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, copyBufferSize)
		return &b
	},
}

func copyWithPool(dst io.Writer, src io.Reader) (int64, error) {
	bp := copyBufPool.Get().(*[]byte)
	defer copyBufPool.Put(bp)
	return io.CopyBuffer(dst, src, *bp)
}

func drainBody(body io.Reader) {
	if body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(body, maxDrainBodyBytes))
}

var allowedSubtitleExts = map[string]string{
	"srt": "application/x-subrip; charset=utf-8",
	"vtt": "text/vtt; charset=utf-8",
}

var allowedImageTypes = map[string]string{
	"primary":  "Primary",
	"backdrop": "Backdrop",
	"logo":     "Logo",
	"thumb":    "Thumb",
	"banner":   "Banner",
}

// Service implements zero-SSRF, constant-memory streaming proxies for video, subtitles, and images.
// Upstream URLs are built exclusively from the database-stored server base URL and allowlisted/validated segments.
type Service struct {
	version        string
	httpClient     *http.Client
	tracker        *playback.Tracker
	onUnauthorized func(ctx context.Context, userID string)
	logger         *slog.Logger
}

// NewService constructs a streaming proxy service.
// It configures a transport without a total request timeout so long video streams are not interrupted.
func NewService(
	version string,
	httpClient *http.Client,
	tracker *playback.Tracker,
	onUnauthorized func(ctx context.Context, userID string),
	logger *slog.Logger,
) *Service {
	if version == "" {
		version = "0.1.0-dev"
	}
	if httpClient == nil {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.ResponseHeaderTimeout = 30 * time.Second
		httpClient = &http.Client{
			Transport:     tr,
			CheckRedirect: jellyfin.SameOriginRedirectPolicy(5),
		}
	} else if httpClient.CheckRedirect == nil {
		cloned := *httpClient
		cloned.CheckRedirect = jellyfin.SameOriginRedirectPolicy(5)
		httpClient = &cloned
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{
		version:        version,
		httpClient:     httpClient,
		tracker:        tracker,
		onUnauthorized: onUnauthorized,
		logger:         logger,
	}
}

// ServeStream proxies GET|HEAD /{token}/proxy/stream/{itemId}/{mediaSourceId} with Range passthrough
// and playback session tracking (GET only).
func (s *Service) ServeStream(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer, itemID, mediaSourceID string) {
	if !isSafeID(itemID) || !isSafeID(mediaSourceID) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid stream identifier"})
		return
	}

	q := url.Values{}
	q.Set("static", "true")
	q.Set("mediaSourceId", mediaSourceID)
	upstreamURL := fmt.Sprintf("%s/Videos/%s/stream?%s",
		strings.TrimRight(srv.URL, "/"),
		url.PathEscape(itemID),
		q.Encode(),
	)

	req, err := http.NewRequestWithContext(r.Context(), r.Method, upstreamURL, nil)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to build upstream request"})
		return
	}
	s.setAuthHeader(req, user)
	for _, h := range []string{"Range", "If-Range", "If-Modified-Since", "If-None-Match"} {
		if v := r.Header.Get(h); v != "" {
			req.Header.Set(h, v)
		}
	}

	resp, err := s.httpClient.Do(req)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		s.logger.Warn("stream proxy upstream failed", "user_id", user.ID, "item_id", itemID, "error", err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "upstream jellyfin error"})
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized {
		drainBody(resp.Body)
		s.handleUnauthorized(r.Context(), user.ID)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "jellyfin authentication expired"})
		return
	}

	copyHeaders(w.Header(), resp.Header,
		"Content-Type",
		"Content-Length",
		"Content-Range",
		"Accept-Ranges",
		"ETag",
		"Last-Modified",
	)
	if w.Header().Get("Accept-Ranges") == "" && (resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent) {
		w.Header().Set("Accept-Ranges", "bytes")
	}
	w.WriteHeader(resp.StatusCode)

	if r.Method == http.MethodHead {
		return
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		drainBody(resp.Body)
		return
	}

	var handle *playback.Handle
	if s.tracker != nil {
		handle = s.tracker.BeginStream(playback.StreamTarget{
			User:          user,
			Server:        srv,
			ItemID:        itemID,
			MediaSourceID: mediaSourceID,
			RangeStart:    parseRangeStart(r.Header.Get("Range")),
		})
		defer handle.Close()
	}

	var dst io.Writer = w
	if handle != nil {
		dst = &countingWriter{w: w, onWrite: handle.AddBytes}
	}
	_, _ = copyWithPool(dst, resp.Body)
}

// ServeSubtitles proxies GET|HEAD /{token}/proxy/subtitles/{itemId}/{mediaSourceId}/{streamIndex}.{ext}.
func (s *Service) ServeSubtitles(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer, itemID, mediaSourceID, indexAndExt string) {
	if !isSafeID(itemID) || !isSafeID(mediaSourceID) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid subtitle identifier"})
		return
	}

	idxStr, ext, hasDot := strings.Cut(indexAndExt, ".")
	if !hasDot {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid subtitle track format"})
		return
	}
	ext = strings.ToLower(ext)
	contentType, allowed := allowedSubtitleExts[ext]
	if !allowed {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported subtitle format"})
		return
	}
	streamIndex, err := strconv.Atoi(idxStr)
	if err != nil || streamIndex < 0 || streamIndex > 9999 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid subtitle stream index"})
		return
	}

	upstreamURL := fmt.Sprintf("%s/Videos/%s/%s/Subtitles/%d/0/Stream.%s",
		strings.TrimRight(srv.URL, "/"),
		url.PathEscape(itemID),
		url.PathEscape(mediaSourceID),
		streamIndex,
		ext,
	)

	req, err := http.NewRequestWithContext(r.Context(), r.Method, upstreamURL, nil)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to build upstream request"})
		return
	}
	s.setAuthHeader(req, user)

	resp, err := s.httpClient.Do(req)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		s.logger.Warn("subtitle proxy upstream failed", "user_id", user.ID, "item_id", itemID, "error", err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "upstream jellyfin error"})
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized {
		drainBody(resp.Body)
		s.handleUnauthorized(r.Context(), user.ID)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "jellyfin authentication expired"})
		return
	}
	if resp.StatusCode >= 400 {
		drainBody(resp.Body)
		w.WriteHeader(resp.StatusCode)
		return
	}

	w.Header().Set("Content-Type", contentType)
	w.Header().Del("Content-Disposition")
	copyHeaders(w.Header(), resp.Header, "ETag", "Last-Modified", "Cache-Control", "Content-Length")
	w.WriteHeader(resp.StatusCode)

	if r.Method == http.MethodHead {
		return
	}
	_, _ = copyWithPool(w, resp.Body)
}

// ServeImage proxies GET|HEAD /{token}/proxy/image/{itemId}/{imageType}, stripping
// Content-Disposition: attachment so Stremio renders artwork inline.
func (s *Service) ServeImage(w http.ResponseWriter, r *http.Request, user *store.User, srv *store.JellyfinServer, itemID, imageType string) {
	if !isSafeID(itemID) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid image item identifier"})
		return
	}
	canonicalType, ok := allowedImageTypes[strings.ToLower(imageType)]
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported image type"})
		return
	}

	q := filterImageQuery(r.URL.Query())
	upstreamURL := fmt.Sprintf("%s/Items/%s/Images/%s",
		strings.TrimRight(srv.URL, "/"),
		url.PathEscape(itemID),
		canonicalType,
	)
	if len(q) > 0 {
		upstreamURL += "?" + q.Encode()
	}

	req, err := http.NewRequestWithContext(r.Context(), r.Method, upstreamURL, nil)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to build upstream request"})
		return
	}
	s.setAuthHeader(req, user)
	for _, h := range []string{"If-None-Match", "If-Modified-Since"} {
		if v := r.Header.Get(h); v != "" {
			req.Header.Set(h, v)
		}
	}

	resp, err := s.httpClient.Do(req)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		s.logger.Warn("image proxy upstream failed", "user_id", user.ID, "item_id", itemID, "error", err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "upstream jellyfin error"})
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized {
		drainBody(resp.Body)
		s.handleUnauthorized(r.Context(), user.ID)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "jellyfin authentication expired"})
		return
	}

	copyHeaders(w.Header(), resp.Header, "Content-Type", "ETag", "Last-Modified", "Content-Length", "Cache-Control")
	// Explicitly strip Content-Disposition so Stremio renders posters/backdrops inline.
	w.Header().Del("Content-Disposition")
	if w.Header().Get("Cache-Control") == "" && resp.StatusCode == http.StatusOK {
		w.Header().Set("Cache-Control", "public, max-age=86400")
	}
	w.WriteHeader(resp.StatusCode)

	if r.Method == http.MethodHead || resp.StatusCode == http.StatusNotModified {
		return
	}
	_, _ = copyWithPool(w, resp.Body)
}

func (s *Service) setAuthHeader(req *http.Request, user *store.User) {
	auth := jellyfin.BuildAuthHeader(
		s.version,
		user.JellyfinDeviceID,
		"FinRelay",
		user.JellyfinAccessToken,
	)
	req.Header.Set("Authorization", auth)
}

func (s *Service) handleUnauthorized(ctx context.Context, userID string) {
	if s.onUnauthorized != nil {
		s.onUnauthorized(ctx, userID)
	}
}

type countingWriter struct {
	w       io.Writer
	onWrite func(n int64)
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	if n > 0 && c.onWrite != nil {
		c.onWrite(int64(n))
	}
	return n, err
}

func isSafeID(s string) bool {
	if len(s) == 0 || len(s) > maxIDLength {
		return false
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if (ch >= 'a' && ch <= 'z') ||
			(ch >= 'A' && ch <= 'Z') ||
			(ch >= '0' && ch <= '9') ||
			ch == '-' || ch == '_' {
			continue
		}
		return false
	}
	return true
}

func filterImageQuery(in url.Values) url.Values {
	out := url.Values{}
	for _, key := range []string{"maxWidth", "maxHeight"} {
		if raw := strings.TrimSpace(in.Get(key)); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil && n >= 1 && n <= 4096 {
				out.Set(key, strconv.Itoa(n))
			}
		}
	}
	if raw := strings.TrimSpace(in.Get("quality")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 1 && n <= 100 {
			out.Set("quality", strconv.Itoa(n))
		}
	}
	if raw := strings.TrimSpace(in.Get("tag")); raw != "" && isSafeID(raw) {
		out.Set("tag", raw)
	}
	return out
}

func parseRangeStart(header string) int64 {
	header = strings.TrimSpace(header)
	if !strings.HasPrefix(strings.ToLower(header), "bytes=") {
		return 0
	}
	spec := strings.TrimSpace(header[len("bytes="):])
	first, _, _ := strings.Cut(spec, ",")
	startStr, _, _ := strings.Cut(strings.TrimSpace(first), "-")
	if startStr == "" {
		return 0
	}
	n, err := strconv.ParseInt(startStr, 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

func copyHeaders(dst, src http.Header, names ...string) {
	for _, name := range names {
		if v := src.Get(name); v != "" {
			dst.Set(name, v)
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
