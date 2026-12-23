package stremio

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/pradumnk-mahanta/finrelay/src/store"
)

func TestResolveDeliveryBaseURLPrecedenceAndSanitization(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/tok/manifest.json", nil)
	req.Host = "finrelay:7000"

	if got := ResolveDeliveryBaseURL(req, &store.User{}, ""); got != "http://finrelay:7000" {
		t.Errorf("request host fallback = %q", got)
	}

	req.TLS = &tls.ConnectionState{}
	if got := ResolveDeliveryBaseURL(req, &store.User{}, ""); got != "https://finrelay:7000" {
		t.Errorf("TLS fallback = %q", got)
	}

	req2 := httptest.NewRequest(http.MethodGet, "/tok/manifest.json", nil)
	req2.Host = "internal:7000"
	req2.Header.Set("X-Forwarded-Proto", "https, http")
	req2.Header.Set("X-Forwarded-Host", "media.example.com, proxy.local")
	if got := ResolveDeliveryBaseURL(req2, &store.User{}, ""); got != "https://media.example.com" {
		t.Errorf("forwarded headers = %q", got)
	}

	// Hostile/malformed forwarded headers must be ignored.
	bad := httptest.NewRequest(http.MethodGet, "/tok/manifest.json", nil)
	bad.Host = "safe:7000"
	bad.Header.Set("X-Forwarded-Proto", "javascript")
	bad.Header.Set("X-Forwarded-Host", "evil.com@safe:7000")
	if got := ResolveDeliveryBaseURL(bad, &store.User{}, ""); got != "http://safe:7000" {
		t.Errorf("malformed headers not ignored: %q", got)
	}

	// Global default overrides request headers; per-user overrides are ignored.
	if got := ResolveDeliveryBaseURL(req2, &store.User{}, "https://global.example.com/"); got != "https://global.example.com" {
		t.Errorf("global default = %q", got)
	}
	u := &store.User{DeliveryBaseURLOverride: "https://user.example.com/"}
	if got := ResolveDeliveryBaseURL(req2, u, "https://global.example.com/"); got != "https://global.example.com" {
		t.Errorf("expected per-user override ignored in favor of global default, got %q", got)
	}
}

func TestResolveDirectJellyfinBaseURLPrecedence(t *testing.T) {
	srv := &store.JellyfinServer{InternalURL: "http://jellyfin:8096", PublicURL: "https://jf.example.com/"}
	if got := ResolveDirectJellyfinBaseURL(&store.User{}, srv); got != "https://jf.example.com" {
		t.Errorf("public URL = %q", got)
	}
	if got := ResolveDirectJellyfinBaseURL(&store.User{}, &store.JellyfinServer{InternalURL: "http://jellyfin:8096/"}); got != "http://jellyfin:8096" {
		t.Errorf("internal fallback = %q", got)
	}
	if got := ResolveDirectJellyfinBaseURL(&store.User{DirectJellyfinURLOverride: "https://override.example.com/"}, srv); got != "https://jf.example.com" {
		t.Errorf("expected per-user direct override ignored in favor of server PublicURL, got %q", got)
	}
}
