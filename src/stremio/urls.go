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
// per-user override > global default setting > sanitized X-Forwarded-* / request Host headers.
func ResolveDeliveryBaseURL(r *http.Request, user *store.User, globalDefault string) string {
	if user != nil && strings.TrimSpace(user.DeliveryBaseURLOverride) != "" {
		return strings.TrimRight(strings.TrimSpace(user.DeliveryBaseURLOverride), "/")
	}
	if strings.TrimSpace(globalDefault) != "" {
		return strings.TrimRight(strings.TrimSpace(globalDefault), "/")
	}

	scheme := "http"
	if r != nil && r.TLS != nil {
		scheme = "https"
	}
	if r != nil {
		if fp := firstHeaderValue(r.Header.Get("X-Forwarded-Proto")); fp == "http" || fp == "https" {
			scheme = fp
		}
	}

	host := ""
	if r != nil {
		if fh := sanitizeHost(firstHeaderValue(r.Header.Get("X-Forwarded-Host"))); fh != "" {
			host = fh
		} else if rh := sanitizeHost(r.Host); rh != "" {
			host = rh
		}
	}
	if host == "" {
		return ""
	}
	return scheme + "://" + host
}

// ResolveDirectJellyfinBaseURL chooses the Jellyfin base URL handed to clients in Direct Mode:
// per-user override > server PublicURL > server InternalURL.
func ResolveDirectJellyfinBaseURL(user *store.User, srv *store.JellyfinServer) string {
	if user != nil && strings.TrimSpace(user.DirectJellyfinURLOverride) != "" {
		return strings.TrimRight(strings.TrimSpace(user.DirectJellyfinURLOverride), "/")
	}
	if strings.TrimSpace(srv.PublicURL) != "" {
		return strings.TrimRight(strings.TrimSpace(srv.PublicURL), "/")
	}
	return strings.TrimRight(strings.TrimSpace(srv.InternalURL), "/")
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
