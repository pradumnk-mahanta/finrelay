package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	SettingDefaultDeliveryMode      = "default_delivery_mode"
	SettingDefaultDeliveryBaseURL   = "default_delivery_base_url"
	SettingCatalogSort              = "catalog_sort"
	SettingPlaybackHeartbeatSecond  = "playback_heartbeat_seconds"
	SettingPlaybackStopGraceSecond  = "playback_stop_grace_seconds"
	SettingLogLevel                 = "log_level"
	SettingDirectTokensBackfilled   = "migration_004_direct_tokens_backfilled"
)

// GetSetting fetches a raw setting value by key.
func (s *Store) GetSetting(ctx context.Context, key string) (string, error) {
	var val string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM app_settings WHERE key = ?`, key).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("get setting %q: %w", key, err)
	}
	return val, nil
}

// SetSetting upserts a single key-value entry in app_settings.
func (s *Store) SetSetting(ctx context.Context, key, value string) error {
	if strings.TrimSpace(key) == "" {
		return errors.New("setting key must not be empty")
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO app_settings (key, value, updated_at) VALUES (?, ?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		key, value, formatTime(time.Now().UTC()),
	)
	if err != nil {
		return fmt.Errorf("set setting %q: %w", key, err)
	}
	return nil
}

// ListSettings returns all key-value pairs stored in app_settings.
func (s *Store) ListSettings(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT key, value FROM app_settings`)
	if err != nil {
		return nil, fmt.Errorf("list settings: %w", err)
	}
	defer rows.Close()

	out := make(map[string]string)
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, fmt.Errorf("scan setting: %w", err)
		}
		out[k] = v
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate settings: %w", err)
	}
	return out, nil
}

// GetAppSettings loads typed global settings with sensible defaults.
func (s *Store) GetAppSettings(ctx context.Context) (AppSettings, error) {
	raw, err := s.ListSettings(ctx)
	if err != nil {
		return AppSettings{}, err
	}

	settings := AppSettings{
		DefaultDeliveryMode:     DeliveryModeProxied,
		CatalogSort:             CatalogSortDateCreated,
		PlaybackHeartbeatSecond: 10,
		PlaybackStopGraceSecond: 30,
		LogLevel:                "info",
	}
	if v := DeliveryMode(raw[SettingDefaultDeliveryMode]); v.Valid() {
		settings.DefaultDeliveryMode = v
	}
	settings.DefaultDeliveryBaseURL = raw[SettingDefaultDeliveryBaseURL]
	if cs := CatalogSort(strings.ToLower(strings.TrimSpace(raw[SettingCatalogSort]))); cs.Valid() {
		settings.CatalogSort = cs
	}
	if n, err := strconv.Atoi(raw[SettingPlaybackHeartbeatSecond]); err == nil && n > 0 {
		settings.PlaybackHeartbeatSecond = n
	}
	if n, err := strconv.Atoi(raw[SettingPlaybackStopGraceSecond]); err == nil && n >= 0 {
		settings.PlaybackStopGraceSecond = n
	}
	if lv := strings.ToLower(strings.TrimSpace(raw[SettingLogLevel])); lv != "" {
		settings.LogLevel = lv
	}
	return settings, nil
}

// UpdateAppSettings validates and persists all global settings atomically.
func (s *Store) UpdateAppSettings(ctx context.Context, in AppSettings) error {
	if !in.DefaultDeliveryMode.Valid() {
		return fmt.Errorf("invalid default_delivery_mode %q", in.DefaultDeliveryMode)
	}
	baseURL, err := normalizeBaseURL(in.DefaultDeliveryBaseURL, false)
	if err != nil {
		return fmt.Errorf("invalid default_delivery_base_url: %w", err)
	}
	catalogSort := CatalogSort(strings.ToLower(strings.TrimSpace(string(in.CatalogSort))))
	if catalogSort == "" {
		catalogSort = CatalogSortDateCreated
	}
	if !catalogSort.Valid() {
		return fmt.Errorf("invalid catalog_sort %q", in.CatalogSort)
	}
	if in.PlaybackHeartbeatSecond < 1 || in.PlaybackHeartbeatSecond > 300 {
		return fmt.Errorf("playback_heartbeat_seconds must be between 1 and 300, got %d", in.PlaybackHeartbeatSecond)
	}
	if in.PlaybackStopGraceSecond < 0 || in.PlaybackStopGraceSecond > 600 {
		return fmt.Errorf("playback_stop_grace_seconds must be between 0 and 600, got %d", in.PlaybackStopGraceSecond)
	}
	logLevel := strings.ToLower(strings.TrimSpace(in.LogLevel))
	if logLevel == "" {
		logLevel = "info"
	}
	switch logLevel {
	case "debug", "info", "warn", "error":
	default:
		return fmt.Errorf("invalid log_level %q", in.LogLevel)
	}

	nowStr := formatTime(time.Now().UTC())
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin update settings tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	pairs := map[string]string{
		SettingDefaultDeliveryMode:     string(in.DefaultDeliveryMode),
		SettingDefaultDeliveryBaseURL:  baseURL,
		SettingCatalogSort:             string(catalogSort),
		SettingPlaybackHeartbeatSecond: strconv.Itoa(in.PlaybackHeartbeatSecond),
		SettingPlaybackStopGraceSecond: strconv.Itoa(in.PlaybackStopGraceSecond),
		SettingLogLevel:                logLevel,
	}
	for k, v := range pairs {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO app_settings (key, value, updated_at) VALUES (?, ?, ?)
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
			k, v, nowStr,
		); err != nil {
			return fmt.Errorf("update setting %q: %w", k, err)
		}
	}
	return tx.Commit()
}
