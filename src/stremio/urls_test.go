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
	req2.RemoteAddr = "172.18.0.10:54321"
	req2.Header.Set("X-Forwarded-Proto", "https, http")
	req2.Header.Set("X-Forwarded-Host", "media.example.com, proxy.local")
	// Without trusted proxy checker, X-Forwarded-* must be ignored (fail closed).
	if got := ResolveDeliveryBaseURL(req2, &store.User{}, ""); got != "http://internal:7000" {
		t.Errorf("untrusted forwarded headers should be ignored, got %q", got)
	}
	trustProxy := func(addr string) bool { return addr == "172.18.0.10:54321" }
	if got := ResolveDeliveryBaseURLTrusted(req2, &store.User{}, "", trustProxy); got != "https://media.example.com" {
		t.Errorf("trusted forwarded headers = %q", got)
	}

	// Hostile/malformed forwarded headers must be ignored even from a trusted proxy.
	bad := httptest.NewRequest(http.MethodGet, "/tok/manifest.json", nil)
	bad.Host = "safe:7000"
	bad.RemoteAddr = "172.18.0.10:54321"
	bad.Header.Set("X-Forwarded-Proto", "javascript")
	bad.Header.Set("X-Forwarded-Host", "evil.com@safe:7000")
	if got := ResolveDeliveryBaseURLTrusted(bad, &store.User{}, "", trustProxy); got != "http://safe:7000" {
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
	srv := &store.JellyfinServer{URL: "https://jf.example.com/"}
	if got := ResolveDirectJellyfinBaseURL(&store.User{}, srv); got != "https://jf.example.com" {
		t.Errorf("server URL = %q", got)
	}
	if got := ResolveDirectJellyfinBaseURL(&store.User{}, &store.JellyfinServer{URL: "http://jellyfin:8096/"}); got != "http://jellyfin:8096" {
		t.Errorf("http server URL = %q", got)
	}
	if got := ResolveDirectJellyfinBaseURL(&store.User{DirectJellyfinURLOverride: "https://override.example.com/"}, srv); got != "https://jf.example.com" {
		t.Errorf("expected per-user direct override ignored in favor of server URL, got %q", got)
	}
}
