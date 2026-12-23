package server

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pradumnk-mahanta/finrelay/internal/config"
	"github.com/pradumnk-mahanta/finrelay/internal/crypto"
	"github.com/pradumnk-mahanta/finrelay/internal/store"
)

func newTestStore(t *testing.T) *store.Store {
	t.Helper()
	key := make([]byte, crypto.KeySize)
	cipher, err := crypto.NewCipher(key)
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "test.db"), cipher)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestDualPortIsolation(t *testing.T) {
	st := newTestStore(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := &config.Config{DeliveryPort: 7000, AdminPort: 7001}

	deliveryMux := NewDeliveryMux(st, logger, "0.1.0-test")
	adminMux, err := NewAdminMux(cfg, st, logger, "0.1.0-test")
	if err != nil {
		t.Fatalf("NewAdminMux: %v", err)
	}

	// Delivery serves /health with CORS headers and JSON body.
	rec := httptest.NewRecorder()
	deliveryMux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("delivery GET /health = %d, want 200", rec.Code)
	}
	if rec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("expected CORS header on delivery server")
	}
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode /health: %v", err)
	}
	if body["status"] != "ok" || body["version"] != "0.1.0-test" || body["db"] != "ok" {
		t.Fatalf("unexpected /health payload: %+v", body)
	}

	// Admin routes must not be reachable on the delivery server.
	for _, path := range []string{"/", "/api/status", "/static/style.css"} {
		rec = httptest.NewRecorder()
		deliveryMux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("delivery GET %s = %d, want 404", path, rec.Code)
		}
	}

	// Admin serves dashboard HTML, static CSS, and /api/status.
	rec = httptest.NewRecorder()
	adminMux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Finrelay") {
		t.Fatalf("admin GET / = %d, body len %d", rec.Code, rec.Body.Len())
	}

	rec = httptest.NewRecorder()
	adminMux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/static/style.css", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("admin GET /static/style.css = %d, want 200", rec.Code)
	}

	rec = httptest.NewRecorder()
	adminMux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("admin GET /api/status = %d, want 200", rec.Code)
	}

	// Delivery routes must not be reachable on the admin server.
	for _, path := range []string{"/health", "/sometoken/manifest.json", "/sometoken/proxy/stream/item1/ms1"} {
		rec = httptest.NewRecorder()
		adminMux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("admin GET %s = %d, want 404", path, rec.Code)
		}
	}
}

func TestRedactDeliveryPath(t *testing.T) {
	token := "abcdefghijklmnopqrstuvwxyz0123456789"
	if got := redactDeliveryPath("/health"); got != "/health" {
		t.Errorf("redactDeliveryPath(/health) = %q", got)
	}
	got := redactDeliveryPath("/" + token + "/manifest.json")
	if strings.Contains(got, token) {
		t.Fatalf("redactDeliveryPath leaked manifest token: %q", got)
	}
	if !strings.HasSuffix(got, "/manifest.json") {
		t.Fatalf("expected resource suffix preserved, got %q", got)
	}
}

func TestRedactAdminPath(t *testing.T) {
	token := "abcdefghijklmnopqrstuvwxyz0123456789"
	for _, safe := range []string{"/", "/api/status", "/static/style.css", "/health"} {
		if got := redactAdminPath(safe); got != safe {
			t.Errorf("redactAdminPath(%q) = %q, want unchanged", safe, got)
		}
	}
	got := redactAdminPath("/" + token + "/manifest.json")
	if strings.Contains(got, token) {
		t.Fatalf("redactAdminPath leaked manifest token: %q", got)
	}
	if !strings.HasSuffix(got, "/manifest.json") {
		t.Fatalf("expected resource suffix preserved, got %q", got)
	}
}
