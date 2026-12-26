package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

const (
	// DefaultNuvioAPIBaseURL is the default upstream Nuvio Supabase API origin.
	DefaultNuvioAPIBaseURL = "https://api.nuvio.tv"
	MinSyncPollSeconds     = 30
	MaxSyncPollSeconds     = 3600
	DefaultSyncPollSeconds = 60
)

// SyncProvider identifies an external watch-state sync provider.
type SyncProvider string

const (
	SyncProviderNuvio SyncProvider = "nuvio"
)

func (p SyncProvider) Valid() bool {
	return p == SyncProviderNuvio
}

// SyncDirection controls which direction watch state propagates.
type SyncDirection string

const (
	SyncDirectionNuvioToJellyfin SyncDirection = "nuvio_to_jellyfin"
	SyncDirectionJellyfinToNuvio SyncDirection = "jellyfin_to_nuvio"
	SyncDirectionBidirectional   SyncDirection = "bidirectional"
)

func (d SyncDirection) Valid() bool {
	return d == SyncDirectionNuvioToJellyfin || d == SyncDirectionJellyfinToNuvio || d == SyncDirectionBidirectional
}

// SyncStatus records the outcome of the most recent sync run.
type SyncStatus string

const (
	SyncStatusOK      SyncStatus = "ok"
	SyncStatusPartial SyncStatus = "partial"
	SyncStatusError   SyncStatus = "error"
)

func (s SyncStatus) Valid() bool {
	return s == SyncStatusOK || s == SyncStatusPartial || s == SyncStatusError
}

// SyncSource records which side last authored a state entry for echo suppression.
type SyncSource string

const (
	SyncSourceNuvio    SyncSource = "nuvio"
	SyncSourceJellyfin SyncSource = "jellyfin"
	SyncSourceBaseline SyncSource = "baseline"
)

func (s SyncSource) Valid() bool {
	return s == SyncSourceNuvio || s == SyncSourceJellyfin || s == SyncSourceBaseline
}

// UserSyncConfig stores per-user external watch-state sync configuration and encrypted tokens.
// Sensitive token and key fields are excluded from JSON output and structured logs.
type UserSyncConfig struct {
	UserID              string        `json:"user_id"`
	Provider            SyncProvider  `json:"provider"`
	Enabled             bool          `json:"enabled"`
	Direction           SyncDirection `json:"direction"`
	APIBaseURL          string        `json:"api_base_url"`
	AnonKey             string        `json:"-"`
	HasAnonKey          bool          `json:"has_anon_key"`
	AccountEmail        string        `json:"account_email"`
	ProfileIndex        int           `json:"profile_index"`
	ProfileName         string        `json:"profile_name"`
	AccessToken         string        `json:"-"`
	RefreshToken        string        `json:"-"`
	TokenExpiresAt      *time.Time    `json:"token_expires_at,omitempty"`
	AuthStatus          AuthStatus    `json:"auth_status"`
	PollIntervalSeconds int           `json:"poll_interval_seconds"`
	LastSyncAt          *time.Time    `json:"last_sync_at,omitempty"`
	LastSyncStatus      *SyncStatus   `json:"last_sync_status,omitempty"`
	LastSyncError       string        `json:"last_sync_error,omitempty"`
	LastPulledCount     int           `json:"last_pulled_count"`
	LastPushedCount     int           `json:"last_pushed_count"`
	LastSkippedCount    int           `json:"last_skipped_count"`
	CreatedAt           time.Time     `json:"created_at"`
	UpdatedAt           time.Time     `json:"updated_at"`
}

// LogValue prevents accidental logging of Nuvio access/refresh tokens or Supabase anon keys.
func (c UserSyncConfig) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("user_id", c.UserID),
		slog.String("provider", string(c.Provider)),
		slog.Bool("enabled", c.Enabled),
		slog.String("direction", string(c.Direction)),
		slog.Int("profile_index", c.ProfileIndex),
		slog.String("auth_status", string(c.AuthStatus)),
		slog.Bool("access_token_set", c.AccessToken != ""),
		slog.Bool("refresh_token_set", c.RefreshToken != ""),
		slog.Bool("anon_key_set", c.AnonKey != ""),
	)
}

// UserSyncConfigInput carries mutable fields for creating or updating a user's sync config.
// When AccessToken or RefreshToken is empty on update, existing encrypted tokens are preserved.
type UserSyncConfigInput struct {
	UserID              string
	Provider            SyncProvider
	Enabled             bool
	Direction           SyncDirection
	APIBaseURL          string
	AnonKey             string
	ClearAnonKey        bool
	AccountEmail        string
	ProfileIndex        int
	ProfileName         string
	AccessToken         string
	RefreshToken        string
	TokenExpiresAt      *time.Time
	AuthStatus          AuthStatus
	PollIntervalSeconds int
}

// UserSyncState records the last synchronized watch state for a single item key per user.
type UserSyncState struct {
	UserID           string     `json:"user_id"`
	ItemKey          string     `json:"item_key"`
	JellyfinItemID   string     `json:"jellyfin_item_id"`
	Played           bool       `json:"played"`
	PositionMs       int64      `json:"position_ms"`
	DurationMs       int64      `json:"duration_ms"`
	LastSource       SyncSource `json:"last_source"`
	LastUpdatedMs    int64      `json:"last_updated_ms"`
	NuvioProgressKey string     `json:"nuvio_progress_key"`
	UpdatedAt        time.Time  `json:"updated_at"`
}

const syncConfigSelectColumns = `
	user_id, provider, enabled, direction, api_base_url, anon_key_enc,
	account_email, profile_index, profile_name,
	access_token_enc, refresh_token_enc, token_expires_at,
	auth_status, poll_interval_seconds,
	last_sync_at, last_sync_status, last_sync_error,
	last_pulled_count, last_pushed_count, last_skipped_count,
	created_at, updated_at
`

// UpsertUserSyncConfig validates, encrypts credentials, and creates or updates a user's sync config.
func (s *Store) UpsertUserSyncConfig(ctx context.Context, in UserSyncConfigInput) (*UserSyncConfig, error) {
	userID := strings.TrimSpace(in.UserID)
	if userID == "" {
		return nil, errors.New("user_id must not be empty")
	}
	if in.Provider == "" {
		in.Provider = SyncProviderNuvio
	}
	if !in.Provider.Valid() {
		return nil, fmt.Errorf("invalid sync provider %q", in.Provider)
	}
	if in.Direction == "" {
		in.Direction = SyncDirectionNuvioToJellyfin
	}
	if !in.Direction.Valid() {
		return nil, fmt.Errorf("invalid sync direction %q", in.Direction)
	}
	rawBase := strings.TrimSpace(in.APIBaseURL)
	if rawBase == "" {
		rawBase = DefaultNuvioAPIBaseURL
	}
	apiBaseURL, err := normalizeBaseURL(rawBase, true)
	if err != nil {
		return nil, fmt.Errorf("invalid api_base_url: %w", err)
	}
	if in.ProfileIndex < 1 || in.ProfileIndex > 6 {
		return nil, fmt.Errorf("profile_index must be between 1 and 6, got %d", in.ProfileIndex)
	}
	pollSec := in.PollIntervalSeconds
	if pollSec == 0 {
		pollSec = DefaultSyncPollSeconds
	}
	if pollSec < MinSyncPollSeconds || pollSec > MaxSyncPollSeconds {
		return nil, fmt.Errorf("poll_interval_seconds must be between %d and %d, got %d", MinSyncPollSeconds, MaxSyncPollSeconds, pollSec)
	}
	authStatus := in.AuthStatus
	if authStatus == "" {
		authStatus = AuthStatusActive
	}
	if !authStatus.Valid() {
		return nil, fmt.Errorf("invalid auth_status %q", authStatus)
	}

	var existing *UserSyncConfig
	if cur, err := s.GetUserSyncConfig(ctx, userID); err == nil {
		existing = cur
	} else if !errors.Is(err, ErrNotFound) {
		return nil, err
	}

	anonKey := strings.TrimSpace(in.AnonKey)
	if in.ClearAnonKey {
		anonKey = ""
	} else if anonKey == "" && existing != nil {
		anonKey = existing.AnonKey
	}

	accessToken := in.AccessToken
	if accessToken == "" && existing != nil {
		accessToken = existing.AccessToken
	}
	refreshToken := in.RefreshToken
	if refreshToken == "" && existing != nil {
		refreshToken = existing.RefreshToken
	}
	expiresAt := in.TokenExpiresAt
	if in.AccessToken == "" && in.RefreshToken == "" && expiresAt == nil && existing != nil {
		expiresAt = existing.TokenExpiresAt
	}
	email := strings.TrimSpace(in.AccountEmail)
	if email == "" && existing != nil {
		email = existing.AccountEmail
	}
	profileName := strings.TrimSpace(in.ProfileName)
	if profileName == "" && existing != nil && existing.ProfileIndex == in.ProfileIndex {
		profileName = existing.ProfileName
	}

	var anonEnc, accessEnc, refreshEnc any
	if anonKey != "" {
		enc, err := s.cipher.Encrypt(anonKey)
		if err != nil {
			return nil, fmt.Errorf("encrypt sync anon key: %w", err)
		}
		anonEnc = enc
	}
	if accessToken != "" {
		enc, err := s.cipher.Encrypt(accessToken)
		if err != nil {
			return nil, fmt.Errorf("encrypt sync access token: %w", err)
		}
		accessEnc = enc
	}
	if refreshToken != "" {
		enc, err := s.cipher.Encrypt(refreshToken)
		if err != nil {
			return nil, fmt.Errorf("encrypt sync refresh token: %w", err)
		}
		refreshEnc = enc
	}

	var expiresStr any
	if expiresAt != nil && !expiresAt.IsZero() {
		expiresStr = formatTime(expiresAt.UTC())
	}

	nowStr := formatTime(time.Now().UTC())
	createdStr := nowStr
	if existing != nil {
		createdStr = formatTime(existing.CreatedAt)
	}

	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO user_sync_configs (
			user_id, provider, enabled, direction, api_base_url, anon_key_enc,
			account_email, profile_index, profile_name,
			access_token_enc, refresh_token_enc, token_expires_at,
			auth_status, poll_interval_seconds,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(user_id) DO UPDATE SET
			provider = excluded.provider,
			enabled = excluded.enabled,
			direction = excluded.direction,
			api_base_url = excluded.api_base_url,
			anon_key_enc = excluded.anon_key_enc,
			account_email = excluded.account_email,
			profile_index = excluded.profile_index,
			profile_name = excluded.profile_name,
			access_token_enc = excluded.access_token_enc,
			refresh_token_enc = excluded.refresh_token_enc,
			token_expires_at = excluded.token_expires_at,
			auth_status = excluded.auth_status,
			poll_interval_seconds = excluded.poll_interval_seconds,
			updated_at = excluded.updated_at`,
		userID, string(in.Provider), boolToInt(in.Enabled), string(in.Direction), apiBaseURL, anonEnc,
		email, in.ProfileIndex, profileName,
		accessEnc, refreshEnc, expiresStr,
		string(authStatus), pollSec,
		createdStr, nowStr,
	); err != nil {
		if isForeignKeyConstraintErr(err) {
			return nil, fmt.Errorf("user %q not found: %w", userID, ErrNotFound)
		}
		return nil, fmt.Errorf("upsert user sync config: %w", err)
	}

	return s.GetUserSyncConfig(ctx, userID)
}

// GetUserSyncConfig returns a user's watch-state sync config with encrypted fields decrypted.
func (s *Store) GetUserSyncConfig(ctx context.Context, userID string) (*UserSyncConfig, error) {
	return s.scanAndDecryptSyncConfig(s.db.QueryRowContext(ctx,
		`SELECT `+syncConfigSelectColumns+` FROM user_sync_configs WHERE user_id = ?`, userID,
	))
}

// ListEnabledSyncConfigs returns all enabled sync configs belonging to enabled FinRelay users.
func (s *Store) ListEnabledSyncConfigs(ctx context.Context) ([]UserSyncConfig, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT c.user_id, c.provider, c.enabled, c.direction, c.api_base_url, c.anon_key_enc,
			c.account_email, c.profile_index, c.profile_name,
			c.access_token_enc, c.refresh_token_enc, c.token_expires_at,
			c.auth_status, c.poll_interval_seconds,
			c.last_sync_at, c.last_sync_status, c.last_sync_error,
			c.last_pulled_count, c.last_pushed_count, c.last_skipped_count,
			c.created_at, c.updated_at
		 FROM user_sync_configs c
		 JOIN users u ON u.id = c.user_id
		 WHERE c.enabled = 1 AND u.enabled = 1
		 ORDER BY c.user_id ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("list enabled sync configs: %w", err)
	}
	defer rows.Close()

	var out []UserSyncConfig
	for rows.Next() {
		cfg, err := s.scanAndDecryptSyncConfig(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *cfg)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate enabled sync configs: %w", err)
	}
	return out, nil
}

// UpdateUserSyncTokens atomically replaces rotated access and refresh tokens after a token refresh.
func (s *Store) UpdateUserSyncTokens(ctx context.Context, userID, accessToken, refreshToken string, expiresAt *time.Time, status AuthStatus) error {
	if !status.Valid() {
		return fmt.Errorf("invalid auth_status %q", status)
	}
	if accessToken == "" || refreshToken == "" {
		return errors.New("access_token and refresh_token must not be empty")
	}
	accessEnc, err := s.cipher.Encrypt(accessToken)
	if err != nil {
		return fmt.Errorf("encrypt rotated access token: %w", err)
	}
	refreshEnc, err := s.cipher.Encrypt(refreshToken)
	if err != nil {
		return fmt.Errorf("encrypt rotated refresh token: %w", err)
	}
	var expiresStr any
	if expiresAt != nil && !expiresAt.IsZero() {
		expiresStr = formatTime(expiresAt.UTC())
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE user_sync_configs
		 SET access_token_enc = ?, refresh_token_enc = ?, token_expires_at = ?, auth_status = ?, updated_at = ?
		 WHERE user_id = ?`,
		accessEnc, refreshEnc, expiresStr, string(status), formatTime(time.Now().UTC()), userID,
	)
	if err != nil {
		return fmt.Errorf("update user sync tokens: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("update user sync tokens rows: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateUserSyncAuthStatus updates only auth_status on a user's sync config.
func (s *Store) UpdateUserSyncAuthStatus(ctx context.Context, userID string, status AuthStatus) error {
	if !status.Valid() {
		return fmt.Errorf("invalid auth_status %q", status)
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE user_sync_configs SET auth_status = ?, updated_at = ? WHERE user_id = ?`,
		string(status), formatTime(time.Now().UTC()), userID,
	)
	if err != nil {
		return fmt.Errorf("update user sync auth status: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("update user sync auth status rows: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateUserSyncResult records the timestamp, status, sanitized error, and item counts of a sync pass.
func (s *Store) UpdateUserSyncResult(ctx context.Context, userID string, status SyncStatus, errMsg string, pulled, pushed, skipped int, syncedAt time.Time) error {
	if !status.Valid() {
		return fmt.Errorf("invalid sync status %q", status)
	}
	errMsg = strings.TrimSpace(errMsg)
	if len(errMsg) > 512 {
		errMsg = errMsg[:512]
	}
	var errVal any
	if errMsg != "" {
		errVal = errMsg
	}
	nowStr := formatTime(syncedAt.UTC())
	res, err := s.db.ExecContext(ctx,
		`UPDATE user_sync_configs
		 SET last_sync_at = ?, last_sync_status = ?, last_sync_error = ?,
		     last_pulled_count = ?, last_pushed_count = ?, last_skipped_count = ?, updated_at = ?
		 WHERE user_id = ?`,
		nowStr, string(status), errVal, pulled, pushed, skipped, nowStr, userID,
	)
	if err != nil {
		return fmt.Errorf("update user sync result: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("update user sync result rows: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteUserSyncConfig disconnects watch-state sync for a user, deleting both config and cursor state.
func (s *Store) DeleteUserSyncConfig(ctx context.Context, userID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin delete user sync tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `DELETE FROM user_sync_state WHERE user_id = ?`, userID); err != nil {
		return fmt.Errorf("delete user sync state: %w", err)
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM user_sync_configs WHERE user_id = ?`, userID)
	if err != nil {
		return fmt.Errorf("delete user sync config: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("delete user sync config rows: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return tx.Commit()
}

// ListUserSyncStates returns the entire persisted echo-suppression ledger for a user keyed by item_key.
func (s *Store) ListUserSyncStates(ctx context.Context, userID string) (map[string]UserSyncState, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT user_id, item_key, jellyfin_item_id, played, position_ms, duration_ms,
		        last_source, last_updated_ms, nuvio_progress_key, updated_at
		 FROM user_sync_state
		 WHERE user_id = ?`,
		userID,
	)
	if err != nil {
		return nil, fmt.Errorf("list user sync states: %w", err)
	}
	defer rows.Close()

	out := make(map[string]UserSyncState)
	for rows.Next() {
		var st UserSyncState
		var played int
		var source, updatedStr string
		if err := rows.Scan(
			&st.UserID, &st.ItemKey, &st.JellyfinItemID, &played,
			&st.PositionMs, &st.DurationMs, &source, &st.LastUpdatedMs,
			&st.NuvioProgressKey, &updatedStr,
		); err != nil {
			return nil, fmt.Errorf("scan user sync state: %w", err)
		}
		st.Played = played == 1
		st.LastSource = SyncSource(source)
		if t, err := parseTime(updatedStr); err == nil {
			st.UpdatedAt = t
		}
		out[st.ItemKey] = st
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate user sync states: %w", err)
	}
	return out, nil
}

// UpsertUserSyncStates batch-upserts ledger rows inside a single transaction.
func (s *Store) UpsertUserSyncStates(ctx context.Context, userID string, states []UserSyncState) error {
	if len(states) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin upsert sync states tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareContext(ctx,
		`INSERT INTO user_sync_state (
			user_id, item_key, jellyfin_item_id, played, position_ms, duration_ms,
			last_source, last_updated_ms, nuvio_progress_key, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(user_id, item_key) DO UPDATE SET
			jellyfin_item_id = excluded.jellyfin_item_id,
			played = excluded.played,
			position_ms = excluded.position_ms,
			duration_ms = excluded.duration_ms,
			last_source = excluded.last_source,
			last_updated_ms = excluded.last_updated_ms,
			nuvio_progress_key = excluded.nuvio_progress_key,
			updated_at = excluded.updated_at`,
	)
	if err != nil {
		return fmt.Errorf("prepare upsert sync state: %w", err)
	}
	defer stmt.Close()

	nowStr := formatTime(time.Now().UTC())
	for _, st := range states {
		if !st.LastSource.Valid() {
			return fmt.Errorf("invalid sync source %q", st.LastSource)
		}
		if _, err := stmt.ExecContext(ctx,
			userID, st.ItemKey, st.JellyfinItemID, boolToInt(st.Played),
			st.PositionMs, st.DurationMs, string(st.LastSource), st.LastUpdatedMs,
			st.NuvioProgressKey, nowStr,
		); err != nil {
			return fmt.Errorf("upsert sync state %q: %w", st.ItemKey, err)
		}
	}
	return tx.Commit()
}

// DeleteUserSyncState removes a single ledger row for a user.
func (s *Store) DeleteUserSyncState(ctx context.Context, userID, itemKey string) error {
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM user_sync_state WHERE user_id = ? AND item_key = ?`,
		userID, itemKey,
	)
	if err != nil {
		return fmt.Errorf("delete user sync state: %w", err)
	}
	return nil
}

func (s *Store) scanAndDecryptSyncConfig(row rowScanner) (*UserSyncConfig, error) {
	var c UserSyncConfig
	var provider, direction, authStatus string
	var enabled int
	var anonEnc, accessEnc, refreshEnc, expiresStr, lastSyncStr, lastStatusStr, lastErrStr sql.NullString
	var createdStr, updatedStr string

	err := row.Scan(
		&c.UserID, &provider, &enabled, &direction, &c.APIBaseURL, &anonEnc,
		&c.AccountEmail, &c.ProfileIndex, &c.ProfileName,
		&accessEnc, &refreshEnc, &expiresStr,
		&authStatus, &c.PollIntervalSeconds,
		&lastSyncStr, &lastStatusStr, &lastErrStr,
		&c.LastPulledCount, &c.LastPushedCount, &c.LastSkippedCount,
		&createdStr, &updatedStr,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("scan user sync config: %w", err)
	}

	c.Provider = SyncProvider(provider)
	c.Enabled = enabled == 1
	c.Direction = SyncDirection(direction)
	c.AuthStatus = AuthStatus(authStatus)
	c.LastSyncError = lastErrStr.String

	if anonEnc.Valid && anonEnc.String != "" {
		val, err := s.cipher.Decrypt(anonEnc.String)
		if err != nil {
			return nil, fmt.Errorf("decrypt sync anon key for user %s: %w", c.UserID, err)
		}
		c.AnonKey = val
		c.HasAnonKey = val != ""
	}
	if accessEnc.Valid && accessEnc.String != "" {
		val, err := s.cipher.Decrypt(accessEnc.String)
		if err != nil {
			return nil, fmt.Errorf("decrypt sync access token for user %s: %w", c.UserID, err)
		}
		c.AccessToken = val
	}
	if refreshEnc.Valid && refreshEnc.String != "" {
		val, err := s.cipher.Decrypt(refreshEnc.String)
		if err != nil {
			return nil, fmt.Errorf("decrypt sync refresh token for user %s: %w", c.UserID, err)
		}
		c.RefreshToken = val
	}
	if expiresStr.Valid && expiresStr.String != "" {
		t, err := parseTime(expiresStr.String)
		if err != nil {
			return nil, fmt.Errorf("parse sync token_expires_at: %w", err)
		}
		c.TokenExpiresAt = &t
	}
	if lastSyncStr.Valid && lastSyncStr.String != "" {
		t, err := parseTime(lastSyncStr.String)
		if err != nil {
			return nil, fmt.Errorf("parse sync last_sync_at: %w", err)
		}
		c.LastSyncAt = &t
	}
	if lastStatusStr.Valid && lastStatusStr.String != "" {
		st := SyncStatus(lastStatusStr.String)
		c.LastSyncStatus = &st
	}
	if c.CreatedAt, err = parseTime(createdStr); err != nil {
		return nil, fmt.Errorf("parse sync created_at: %w", err)
	}
	if c.UpdatedAt, err = parseTime(updatedStr); err != nil {
		return nil, fmt.Errorf("parse sync updated_at: %w", err)
	}
	return &c, nil
}
