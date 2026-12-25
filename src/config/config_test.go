package config

import (
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadDefaults(t *testing.T) {
	cfg, err := Load(func(string) string { return "" })
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	if cfg.DeliveryPort != DefaultDeliveryPort {
		t.Errorf("DeliveryPort = %d, want %d", cfg.DeliveryPort, DefaultDeliveryPort)
	}
	if cfg.AdminPort != DefaultAdminPort {
		t.Errorf("AdminPort = %d, want %d", cfg.AdminPort, DefaultAdminPort)
	}
	if cfg.DataDir != filepath.Clean(DefaultDataDir) {
		t.Errorf("DataDir = %q, want %q", cfg.DataDir, filepath.Clean(DefaultDataDir))
	}
	if cfg.LogLevel != slog.LevelInfo {
		t.Errorf("LogLevel = %v, want %v", cfg.LogLevel, slog.LevelInfo)
	}
	if cfg.HasAdminBootstrap() {
		t.Errorf("HasAdminBootstrap() = true, want false")
	}
	if len(cfg.TrustedProxies) != 0 {
		t.Errorf("TrustedProxies = %v, want empty", cfg.TrustedProxies)
	}
	if cfg.IsTrustedProxy("127.0.0.1:12345") {
		t.Errorf("expected no trusted proxy by default")
	}
}

func TestLoadCustomValues(t *testing.T) {
	env := map[string]string{
		"FINRELAY_DELIVERY_PORT":   "8000",
		"FINRELAY_ADMIN_PORT":      "8001",
		"FINRELAY_DATA_DIR":        "./custom-data",
		"FINRELAY_SECRET_KEY":      "supersecretkeyvalue",
		"FINRELAY_LOG_LEVEL":       "DEBUG",
		"FINRELAY_ADMIN_USER":      "admin",
		"FINRELAY_ADMIN_PASSWORD":  "correct-horse-battery",
		"FINRELAY_TRUSTED_PROXIES": "127.0.0.1/32, 172.16.0.0/12, ::1",
	}
	cfg, err := Load(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	if !cfg.IsTrustedProxy("127.0.0.1:4444") || !cfg.IsTrustedProxy("172.18.0.5:8080") || !cfg.IsTrustedProxy("[::1]:9999") {
		t.Errorf("expected configured trusted proxies to match")
	}
	if !cfg.IsTrustedProxy("[::ffff:127.0.0.1]:9999") {
		t.Errorf("expected IPv4-mapped IPv6 loopback to match 127.0.0.1/32")
	}
	if cfg.IsTrustedProxy("203.0.113.10:1234") {
		t.Errorf("expected untrusted external IP to be rejected")
	}
	if cfg.DeliveryAddr() != ":8000" {
		t.Errorf("DeliveryAddr() = %q, want :8000", cfg.DeliveryAddr())
	}
	if cfg.AdminAddr() != ":8001" {
		t.Errorf("AdminAddr() = %q, want :8001", cfg.AdminAddr())
	}
	if cfg.LogLevel != slog.LevelDebug {
		t.Errorf("LogLevel = %v, want debug", cfg.LogLevel)
	}
	if !cfg.HasAdminBootstrap() {
		t.Errorf("HasAdminBootstrap() = false, want true")
	}
	if got := cfg.DBPath(); got != filepath.Join("custom-data", "finrelay.db") {
		t.Errorf("DBPath() = %q", got)
	}
	if got := cfg.MasterKeyPath(); got != filepath.Join("custom-data", "master.key") {
		t.Errorf("MasterKeyPath() = %q", got)
	}

	logged := cfg.LogValue().String()
	if strings.Contains(logged, "supersecretkeyvalue") || strings.Contains(logged, "correct-horse-battery") {
		t.Errorf("LogValue() leaked secrets: %s", logged)
	}
}

func TestLoadValidationErrors(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
	}{
		{
			name: "same ports rejected",
			env: map[string]string{
				"FINRELAY_DELIVERY_PORT": "7000",
				"FINRELAY_ADMIN_PORT":    "7000",
			},
		},
		{
			name: "non-numeric port",
			env: map[string]string{
				"FINRELAY_DELIVERY_PORT": "abc",
			},
		},
		{
			name: "out-of-range port",
			env: map[string]string{
				"FINRELAY_ADMIN_PORT": "70000",
			},
		},
		{
			name: "invalid log level",
			env: map[string]string{
				"FINRELAY_LOG_LEVEL": "verbose",
			},
		},
		{
			name: "invalid trusted proxy cidr",
			env: map[string]string{
				"FINRELAY_TRUSTED_PROXIES": "not-a-cidr",
			},
		},
		{
			name: "admin user without password",
			env: map[string]string{
				"FINRELAY_ADMIN_USER": "admin",
			},
		},
		{
			name: "admin password without user",
			env: map[string]string{
				"FINRELAY_ADMIN_PASSWORD": "strongpassword",
			},
		},
		{
			name: "short admin password",
			env: map[string]string{
				"FINRELAY_ADMIN_USER":     "admin",
				"FINRELAY_ADMIN_PASSWORD": "short",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Load(func(k string) string { return tc.env[k] }); err == nil {
				t.Fatalf("Load() expected error for %s, got nil", tc.name)
			}
		})
	}
}
