package stremio

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/pradumnk-mahanta/finrelay/src/store"
)

// ResolveDeliveryBaseURL chooses the base URL used to construct /proxy/... links in Proxied Mode:
// global Delivery URL setting > request Host / TLS scheme.
// Untrusted X-Forwarded-* headers are ignored; use ResolveDeliveryBaseURLTrusted to honor
// forwarded headers only from verified proxy CIDRs.
func ResolveDeliveryBaseURL(r *http.Request, user *store.User, globalDefault string) string {
	return ResolveDeliveryBaseURLTrusted(r, user, globalDefault, nil)
}

// ResolveDeliveryBaseURLTrusted behaves like ResolveDeliveryBaseURL, honoring sanitized
// X-Forwarded-Proto and X-Forwarded-Host headers only when isTrustedProxy(r.RemoteAddr) is true.
func ResolveDeliveryBaseURLTrusted(r *http.Request, _ *store.User, globalDefault string, isTrustedProxy func(addr string) bool) string {
	if strings.TrimSpace(globalDefault) != "" {
		return strings.TrimRight(strings.TrimSpace(globalDefault), "/")
	}

	scheme := "http"
	if r != nil && r.TLS != nil {
		scheme = "https"
	}
	trustForwarded := r != nil && isTrustedProxy != nil && isTrustedProxy(r.RemoteAddr)
	if trustForwarded {
		if fp := firstHeaderValue(r.Header.Get("X-Forwarded-Proto")); fp == "http" || fp == "https" {
			scheme = fp
		}
	}

	host := ""
	if r != nil {
		if trustForwarded {
			if fh := sanitizeHost(firstHeaderValue(r.Header.Get("X-Forwarded-Host"))); fh != "" {
				host = fh
			}
		}
		if host == "" {
			if rh := sanitizeHost(r.Host); rh != "" {
				host = rh
			}
		}
	}
	if host == "" {
		return ""
	}
	return scheme + "://" + host
}

// ResolveDirectJellyfinBaseURL returns the configured Jellyfin server URL used in Direct Mode.
func ResolveDirectJellyfinBaseURL(_ *store.User, srv *store.JellyfinServer) string {
	return strings.TrimRight(strings.TrimSpace(srv.URL), "/")
}

func firstHeaderValue(raw string) string {
	first, _, _ := strings.Cut(raw, ",")
	return strings.ToLower(strings.TrimSpace(first))
}

func sanitizeHost(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.ContainsAny(raw, "/\\@ \t\r\n?#") {
		return ""
	}
	return raw
}

func buildStreamURL(deliveryBase, jfDirectBase string, user *store.User, itemID, mediaSourceID, playSessionID string) string {
	if user.DeliveryMode == store.DeliveryModeDirect {
		q := url.Values{}
		q.Set("static", "true")
		q.Set("mediaSourceId", mediaSourceID)
		q.Set("api_key", user.JellyfinAccessToken)
		q.Set("DeviceId", user.JellyfinDeviceID)
		if playSessionID != "" {
			q.Set("PlaySessionId", playSessionID)
		}
		return fmt.Sprintf("%s/Videos/%s/stream?%s",
			jfDirectBase, url.PathEscape(itemID), q.Encode())
	}
	return fmt.Sprintf("%s/%s/proxy/stream/%s/%s",
		deliveryBase,
		url.PathEscape(user.ManifestToken),
		url.PathEscape(itemID),
		url.PathEscape(mediaSourceID),
	)
}

func buildSubtitleURL(deliveryBase, jfDirectBase string, user *store.User, itemID, mediaSourceID string, streamIndex int, ext string) string {
	if user.DeliveryMode == store.DeliveryModeDirect {
		q := url.Values{}
		q.Set("api_key", user.JellyfinAccessToken)
		return fmt.Sprintf("%s/Videos/%s/%s/Subtitles/%d/0/Stream.%s?%s",
			jfDirectBase,
			url.PathEscape(itemID),
			url.PathEscape(mediaSourceID),
			streamIndex,
			url.PathEscape(ext),
			q.Encode(),
		)
	}
	return fmt.Sprintf("%s/%s/proxy/subtitles/%s/%s/%d.%s",
		deliveryBase,
		url.PathEscape(user.ManifestToken),
		url.PathEscape(itemID),
		url.PathEscape(mediaSourceID),
		streamIndex,
		url.PathEscape(ext),
	)
}

func buildImageURL(deliveryBase, jfDirectBase string, user *store.User, itemID, imageType, tag string, maxWidth int) string {
	q := url.Values{}
	if tag != "" {
		q.Set("tag", tag)
	}
	if maxWidth > 0 {
		q.Set("maxWidth", strconv.Itoa(maxWidth))
	}
	suffix := ""
	if len(q) > 0 {
		suffix = "?" + q.Encode()
	}

	if user.DeliveryMode == store.DeliveryModeDirect {
		return fmt.Sprintf("%s/Items/%s/Images/%s%s",
			jfDirectBase, url.PathEscape(itemID), url.PathEscape(imageType), suffix)
	}
	return fmt.Sprintf("%s/%s/proxy/image/%s/%s%s",
		deliveryBase,
		url.PathEscape(user.ManifestToken),
		url.PathEscape(itemID),
		url.PathEscape(imageType),
		suffix,
	)
}
