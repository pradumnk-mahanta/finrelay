package server

import (
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/pradumnk-mahanta/finrelay/internal/config"
	"github.com/pradumnk-mahanta/finrelay/internal/crypto"
	"github.com/pradumnk-mahanta/finrelay/internal/store"
	"github.com/pradumnk-mahanta/finrelay/internal/web"
)

// NewAdminServer builds the isolated Admin Dashboard HTTP server serving only Dashboard UI
// and /api/* routes. Stremio delivery and proxy streaming routes must never be registered here.
func NewAdminServer(cfg *config.Config, st *store.Store, logger *slog.Logger, version string) (*http.Server, error) {
	mux, err := NewAdminMux(cfg, st, logger, version)
	if err != nil {
		return nil, err
	}
	return &http.Server{
		Addr:              cfg.AdminAddr(),
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}, nil
}

// NewAdminMux creates the Admin Dashboard HTTP handler mux.
func NewAdminMux(cfg *config.Config, st *store.Store, logger *slog.Logger, version string) (http.Handler, error) {
	tmpl, err := web.ParseTemplates()
	if err != nil {
		return nil, fmt.Errorf("parse dashboard templates: %w", err)
	}
	staticFS, err := web.StaticFS()
	if err != nil {
		return nil, fmt.Errorf("load static assets: %w", err)
	}

	mux := http.NewServeMux()
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(staticFS))))
	mux.HandleFunc("GET /api/status", handleAdminStatus(st, version))
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		view := collectAdminStatus(r, cfg, st, version)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err := tmpl.ExecuteTemplate(w, "index.html", view); err != nil {
			logger.Error("render dashboard template", "error", err)
		}
	})

	return requestLogger(logger, "admin", redactAdminPath, mux), nil
}

// redactAdminPath prevents accidental leakage if a user mistakenly pastes a per-user
// delivery manifest URL onto the Admin port.
func redactAdminPath(path string) string {
	if path == "/" || path == "/health" || path == "/favicon.ico" ||
		strings.HasPrefix(path, "/api/") || strings.HasPrefix(path, "/static/") {
		return path
	}
	trimmed := strings.TrimPrefix(path, "/")
	seg, rest, hasRest := strings.Cut(trimmed, "/")
	redacted := crypto.RedactToken(seg)
	if !hasRest {
		return "/" + redacted
	}
	return "/" + redacted + "/" + rest
}

type adminStatusView struct {
	Status           string `json:"status"`
	Version          string `json:"version"`
	DBStatus         string `json:"db"`
	DeliveryPort     int    `json:"delivery_port,omitempty"`
	AdminPort        int    `json:"admin_port,omitempty"`
	AdminInitialized bool   `json:"admin_initialized"`
	ServerCount      int    `json:"servers"`
	UserCount        int    `json:"users"`
}

func collectAdminStatus(r *http.Request, cfg *config.Config, st *store.Store, version string) adminStatusView {
	ctx := r.Context()
	view := adminStatusView{
		Status:   "ok",
		Version:  version,
		DBStatus: "ok",
	}
	if cfg != nil {
		view.DeliveryPort = cfg.DeliveryPort
		view.AdminPort = cfg.AdminPort
	}
	if err := st.Ping(ctx); err != nil {
		view.Status = "degraded"
		view.DBStatus = "error"
		return view
	}
	if n, err := st.CountAdminAccounts(ctx); err == nil {
		view.AdminInitialized = n > 0
	}
	if servers, err := st.ListServers(ctx); err == nil {
		view.ServerCount = len(servers)
	}
	if users, err := st.ListUsers(ctx); err == nil {
		view.UserCount = len(users)
	}
	return view
}

func handleAdminStatus(st *store.Store, version string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		view := collectAdminStatus(r, nil, st, version)
		code := http.StatusOK
		if view.DBStatus != "ok" {
			code = http.StatusServiceUnavailable
		}
		writeJSON(w, code, view)
	}
}
