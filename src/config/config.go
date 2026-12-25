package config

import (
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	DefaultDeliveryPort = 7000
	DefaultAdminPort    = 7001
	DefaultDataDir      = "/data"
	DefaultLogLevel     = slog.LevelInfo
	MinAdminPasswordLen = 8
)

// Config holds server-level configuration loaded from FINRELAY_* environment variables.
// Dynamic runtime settings (Jellyfin servers, users, tokens, delivery modes) live in SQLite.
type Config struct {
	DeliveryPort   int
	AdminPort      int
	DataDir        string
	SecretKey      string
	LogLevel       slog.Level
	AdminUser      string
	AdminPassword  string
	TrustedProxies []netip.Prefix
}

// DeliveryAddr returns the listen address for the Delivery HTTP server.
func (c *Config) DeliveryAddr() string {
	return fmt.Sprintf(":%d", c.DeliveryPort)
}

// AdminAddr returns the listen address for the Admin HTTP server.
func (c *Config) AdminAddr() string {
	return fmt.Sprintf(":%d", c.AdminPort)
}

// DBPath returns the SQLite database file path inside DataDir.
func (c *Config) DBPath() string {
	return filepath.Join(c.DataDir, "finrelay.db")
}

// MasterKeyPath returns the auto-generated master key file path inside DataDir.
func (c *Config) MasterKeyPath() string {
	return filepath.Join(c.DataDir, "master.key")
}

// HasAdminBootstrap reports whether initial admin credentials were supplied via env.
func (c *Config) HasAdminBootstrap() bool {
	return c.AdminUser != "" && c.AdminPassword != ""
}

// LogValue prevents accidental logging of SecretKey or AdminPassword.
func (c Config) LogValue() slog.Value {
	return slog.GroupValue(
		slog.Int("delivery_port", c.DeliveryPort),
		slog.Int("admin_port", c.AdminPort),
		slog.String("data_dir", c.DataDir),
		slog.String("log_level", c.LogLevel.String()),
		slog.Bool("secret_key_set", c.SecretKey != ""),
		slog.Bool("admin_bootstrap_set", c.HasAdminBootstrap()),
		slog.Int("trusted_proxies_count", len(c.TrustedProxies)),
	)
}

// IsTrustedProxy reports whether remoteAddr (host:port or bare IP) falls inside any
// configured FINRELAY_TRUSTED_PROXIES prefix.
func (c *Config) IsTrustedProxy(remoteAddr string) bool {
	if c == nil || len(c.TrustedProxies) == 0 {
		return false
	}
	return IsTrustedProxyAddr(remoteAddr, c.TrustedProxies)
}

// IsTrustedProxyAddr reports whether addr (host:port or bare IP) matches any prefix in trusted.
func IsTrustedProxyAddr(addr string, trusted []netip.Prefix) bool {
	if len(trusted) == 0 {
		return false
	}
	host := strings.TrimSpace(addr)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	ip = ip.Unmap()
	for _, prefix := range trusted {
		if prefix.Contains(ip) {
			return true
		}
	}
	return false
}

// LoadFromEnv loads and validates configuration from the process environment.
func LoadFromEnv() (*Config, error) {
	return Load(os.Getenv)
}

// Load parses and validates configuration using the supplied getenv lookup function.
func Load(getenv func(string) string) (*Config, error) {
	deliveryPort, err := parsePort("FINRELAY_DELIVERY_PORT", getenv("FINRELAY_DELIVERY_PORT"), DefaultDeliveryPort)
	if err != nil {
		return nil, err
	}

	adminPort, err := parsePort("FINRELAY_ADMIN_PORT", getenv("FINRELAY_ADMIN_PORT"), DefaultAdminPort)
	if err != nil {
		return nil, err
	}

	if deliveryPort == adminPort {
		return nil, fmt.Errorf("FINRELAY_DELIVERY_PORT and FINRELAY_ADMIN_PORT must differ (both are %d)", deliveryPort)
	}

	dataDir := strings.TrimSpace(getenv("FINRELAY_DATA_DIR"))
	if dataDir == "" {
		dataDir = DefaultDataDir
	}

	logLevel, err := parseLogLevel(getenv("FINRELAY_LOG_LEVEL"))
	if err != nil {
		return nil, err
	}

	adminUser := strings.TrimSpace(getenv("FINRELAY_ADMIN_USER"))
	adminPassword := getenv("FINRELAY_ADMIN_PASSWORD")
	if (adminUser == "") != (adminPassword == "") {
		return nil, fmt.Errorf("FINRELAY_ADMIN_USER and FINRELAY_ADMIN_PASSWORD must both be set or both be empty")
	}
	if adminPassword != "" && len(adminPassword) < MinAdminPasswordLen {
		return nil, fmt.Errorf("FINRELAY_ADMIN_PASSWORD must be at least %d characters", MinAdminPasswordLen)
	}

	trustedProxies, err := parseTrustedProxies(getenv("FINRELAY_TRUSTED_PROXIES"))
	if err != nil {
		return nil, err
	}

	return &Config{
		DeliveryPort:   deliveryPort,
		AdminPort:      adminPort,
		DataDir:        filepath.Clean(dataDir),
		SecretKey:      strings.TrimSpace(getenv("FINRELAY_SECRET_KEY")),
		LogLevel:       logLevel,
		AdminUser:      adminUser,
		AdminPassword:  adminPassword,
		TrustedProxies: trustedProxies,
	}, nil
}

func parseTrustedProxies(raw string) ([]netip.Prefix, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	parts := strings.Split(raw, ",")
	out := make([]netip.Prefix, 0, len(parts))
	for _, p := range parts {
		entry := strings.TrimSpace(p)
		if entry == "" {
			continue
		}
		if strings.Contains(entry, "/") {
			pfx, err := netip.ParsePrefix(entry)
			if err != nil {
				return nil, fmt.Errorf("FINRELAY_TRUSTED_PROXIES contains invalid CIDR %q: %w", entry, err)
			}
			out = append(out, pfx.Masked())
			continue
		}
		ip, err := netip.ParseAddr(entry)
		if err != nil {
			return nil, fmt.Errorf("FINRELAY_TRUSTED_PROXIES contains invalid IP %q: %w", entry, err)
		}
		ip = ip.Unmap()
		out = append(out, netip.PrefixFrom(ip, ip.BitLen()))
	}
	return out, nil
}

func parsePort(name, raw string, fallback int) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fallback, nil
	}
	p, err := strconv.Atoi(raw)
	if err != nil || p < 1 || p > 65535 {
		return 0, fmt.Errorf("%s must be a valid TCP port (1-65535), got %q", name, raw)
	}
	return p, nil
}

func parseLogLevel(raw string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "info":
		return slog.LevelInfo, nil
	case "debug":
		return slog.LevelDebug, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return 0, fmt.Errorf("FINRELAY_LOG_LEVEL must be one of debug, info, warn, error; got %q", raw)
	}
}
