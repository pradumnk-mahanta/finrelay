package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/pradumnk-mahanta/finrelay/src/crypto"
)

// SeerrActionMode selects how missing-media request entries trigger in clients.
type SeerrActionMode string

const (
	SeerrActionModeMP4      SeerrActionMode = "mp4_action"
	SeerrActionModeExternal SeerrActionMode = "external_url"
)

func (m SeerrActionMode) Valid() bool {
	return m == SeerrActionModeMP4 || m == SeerrActionModeExternal
}

// SeerrTVScope controls whether clicking a missing episode requests that season or all seasons.
type SeerrTVScope string

const (
	SeerrTVScopeSeason SeerrTVScope = "season"
	SeerrTVScopeAll    SeerrTVScope = "all"
)

func (s SeerrTVScope) Valid() bool {
	return s == SeerrTVScopeSeason || s == SeerrTVScopeAll
}

// SeerrServer pairs a Seerr (Overseerr/Jellyseerr) instance with a Jellyfin server.
// API keys are encrypted at rest and excluded from JSON serialization and structured logs.
type SeerrServer struct {
	ID                 string          `json:"id"`
	JellyfinServerID   string          `json:"jellyfin_server_id"`
	Name               string          `json:"name"`
	URL                string          `json:"url"`
	APIKey             string          `json:"-"`
	HasAPIKey          bool            `json:"has_api_key"`
	TMDBAPIKey         string          `json:"-"`
	HasTMDBAPIKey      bool            `json:"has_tmdb_api_key"`
	Enabled            bool            `json:"enabled"`
	ActionMode         SeerrActionMode `json:"action_mode"`
	TVRequestScope     SeerrTVScope    `json:"tv_request_scope"`
	Request4K          bool            `json:"request_4k"`
	ShowExistingStatus bool            `json:"show_existing_status"`
	RateLimitPerHour   int             `json:"rate_limit_per_hour"`
	CreatedAt          time.Time       `json:"created_at"`
	UpdatedAt          time.Time       `json:"updated_at"`
}

// LogValue prevents accidental logging of Seerr or TMDb API keys.
func (s SeerrServer) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("id", s.ID),
		slog.String("jellyfin_server_id", s.JellyfinServerID),
		slog.String("name", s.Name),
		slog.String("url", s.URL),
		slog.Bool("enabled", s.Enabled),
		slog.String("action_mode", string(s.ActionMode)),
		slog.Bool("api_key_set", s.APIKey != ""),
		slog.Bool("tmdb_key_set", s.TMDBAPIKey != ""),
	)
}

// SeerrServerInput carries mutable configuration for a Seerr server pairing.
// Empty APIKey or TMDBAPIKey on update preserves the previously encrypted value.
type SeerrServerInput struct {
	JellyfinServerID   string
	Name               string
	URL                string
	APIKey             string
	TMDBAPIKey         string
	ClearTMDBAPIKey    bool
	Enabled            bool
	ActionMode         SeerrActionMode
	TVRequestScope     SeerrTVScope
	Request4K          bool
	ShowExistingStatus bool
	RateLimitPerHour   int
}

const seerrSelectColumns = `
	id, jellyfin_server_id, name, url, api_key_enc, tmdb_api_key_enc,
	enabled, action_mode, tv_request_scope, request_4k, show_existing_status,
	rate_limit_per_hour, created_at, updated_at
`

// UpsertSeerrServer validates, encrypts keys, and creates or updates the Seerr pairing for a Jellyfin server.
func (s *Store) UpsertSeerrServer(ctx context.Context, in SeerrServerInput) (*SeerrServer, error) {
	jfServerID := strings.TrimSpace(in.JellyfinServerID)
	if jfServerID == "" {
		return nil, errors.New("jellyfin_server_id must not be empty")
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = "Seerr"
	}
	serverURL, err := normalizeBaseURL(in.URL, true)
	if err != nil {
		return nil, fmt.Errorf("invalid seerr url: %w", err)
	}
	actionMode := in.ActionMode
	if actionMode == "" {
		actionMode = SeerrActionModeMP4
	}
	if !actionMode.Valid() {
		return nil, fmt.Errorf("invalid action_mode %q", actionMode)
	}
	tvScope := in.TVRequestScope
	if tvScope == "" {
		tvScope = SeerrTVScopeSeason
	}
	if !tvScope.Valid() {
		return nil, fmt.Errorf("invalid tv_request_scope %q", tvScope)
	}
	rateLimit := in.RateLimitPerHour
	if rateLimit == 0 {
		rateLimit = 10
	}
	if rateLimit < 1 || rateLimit > 120 {
		return nil, fmt.Errorf("rate_limit_per_hour must be between 1 and 120, got %d", rateLimit)
	}

	var existing *SeerrServer
	if cur, err := s.GetSeerrServerByJellyfinServerID(ctx, jfServerID); err == nil {
		existing = cur
	} else if !errors.Is(err, ErrNotFound) {
		return nil, err
	}

	apiKey := strings.TrimSpace(in.APIKey)
	if apiKey == "" && existing != nil {
		apiKey = existing.APIKey
	}
	if apiKey == "" {
		return nil, errors.New("seerr api_key must not be empty")
	}

	tmdbKey := strings.TrimSpace(in.TMDBAPIKey)
	if in.ClearTMDBAPIKey {
		tmdbKey = ""
	} else if tmdbKey == "" && existing != nil {
		tmdbKey = existing.TMDBAPIKey
	}

	apiKeyEnc, err := s.cipher.Encrypt(apiKey)
	if err != nil {
		return nil, fmt.Errorf("encrypt seerr api key: %w", err)
	}
	var tmdbKeyEnc any
	if tmdbKey != "" {
		enc, err := s.cipher.Encrypt(tmdbKey)
		if err != nil {
			return nil, fmt.Errorf("encrypt tmdb api key: %w", err)
		}
		tmdbKeyEnc = enc
	}

	nowStr := formatTime(time.Now().UTC())
	id := ""
	createdStr := nowStr
	if existing != nil {
		id = existing.ID
		createdStr = formatTime(existing.CreatedAt)
	} else {
		id, err = crypto.NewUUID()
		if err != nil {
			return nil, err
		}
	}

	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO seerr_servers (
			id, jellyfin_server_id, name, url, api_key_enc, tmdb_api_key_enc,
			enabled, action_mode, tv_request_scope, request_4k, show_existing_status,
			rate_limit_per_hour, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(jellyfin_server_id) DO UPDATE SET
			name = excluded.name,
			url = excluded.url,
			api_key_enc = excluded.api_key_enc,
			tmdb_api_key_enc = excluded.tmdb_api_key_enc,
			enabled = excluded.enabled,
			action_mode = excluded.action_mode,
			tv_request_scope = excluded.tv_request_scope,
			request_4k = excluded.request_4k,
			show_existing_status = excluded.show_existing_status,
			rate_limit_per_hour = excluded.rate_limit_per_hour,
			updated_at = excluded.updated_at`,
		id, jfServerID, name, serverURL, apiKeyEnc, tmdbKeyEnc,
		boolToInt(in.Enabled), string(actionMode), string(tvScope),
		boolToInt(in.Request4K), boolToInt(in.ShowExistingStatus),
		rateLimit, createdStr, nowStr,
	); err != nil {
		if isForeignKeyConstraintErr(err) {
			return nil, fmt.Errorf("jellyfin server %q not found: %w", jfServerID, ErrNotFound)
		}
		return nil, fmt.Errorf("upsert seerr server: %w", err)
	}

	return s.GetSeerrServerByJellyfinServerID(ctx, jfServerID)
}

// GetSeerrServerByJellyfinServerID returns the Seerr config paired with the given Jellyfin server.
func (s *Store) GetSeerrServerByJellyfinServerID(ctx context.Context, jfServerID string) (*SeerrServer, error) {
	return s.scanAndDecryptSeerrServer(s.db.QueryRowContext(ctx,
		`SELECT `+seerrSelectColumns+` FROM seerr_servers WHERE jellyfin_server_id = ?`, jfServerID,
	))
}

// ListSeerrServers returns all configured Seerr server pairings.
func (s *Store) ListSeerrServers(ctx context.Context) ([]SeerrServer, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+seerrSelectColumns+` FROM seerr_servers ORDER BY created_at ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("list seerr servers: %w", err)
	}
	defer rows.Close()

	var out []SeerrServer
	for rows.Next() {
		srv, err := s.scanAndDecryptSeerrServer(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *srv)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate seerr servers: %w", err)
	}
	return out, nil
}

// DeleteSeerrServerByJellyfinServerID removes the Seerr pairing for a Jellyfin server.
func (s *Store) DeleteSeerrServerByJellyfinServerID(ctx context.Context, jfServerID string) error {
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM seerr_servers WHERE jellyfin_server_id = ?`, jfServerID,
	)
	if err != nil {
		return fmt.Errorf("delete seerr server: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("delete seerr server rows: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateUserSeerrSettings updates a user's Seerr request opt-in flag and mapped Seerr numeric user ID
// while preserving the existing seerr_separate_manifest setting.
func (s *Store) UpdateUserSeerrSettings(ctx context.Context, userID string, enabled bool, seerrUserID *int) error {
	cur, err := s.GetUser(ctx, userID)
	if err != nil {
		return err
	}
	return s.UpdateUserSeerrOptions(ctx, userID, enabled, seerrUserID, cur.SeerrSeparateManifest)
}

// UpdateUserSeerrOptions updates a user's Seerr opt-in flag, mapped numeric user ID, and
// whether Seerr requests are isolated into a dedicated manifest token. When separateManifest
// is enabled and no Seerr manifest token exists yet, one is generated and encrypted atomically.
func (s *Store) UpdateUserSeerrOptions(ctx context.Context, userID string, enabled bool, seerrUserID *int, separateManifest bool) error {
	var uidVal any
	if seerrUserID != nil {
		if *seerrUserID <= 0 {
			return fmt.Errorf("seerr_user_id must be a positive integer, got %d", *seerrUserID)
		}
		uidVal = *seerrUserID
	}
	nowStr := formatTime(time.Now().UTC())
	if separateManifest {
		var existingHash sql.NullString
		err := s.db.QueryRowContext(ctx,
			`SELECT seerr_manifest_token_hash FROM users WHERE id = ?`, userID,
		).Scan(&existingHash)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("check existing seerr manifest token: %w", err)
		}
		if !existingHash.Valid || existingHash.String == "" {
			newToken, err := crypto.GenerateManifestToken()
			if err != nil {
				return err
			}
			enc, err := s.cipher.Encrypt(newToken)
			if err != nil {
				return fmt.Errorf("encrypt seerr manifest token: %w", err)
			}
			hash := crypto.HashToken(newToken)
			res, err := s.db.ExecContext(ctx,
				`UPDATE users SET seerr_enabled = ?, seerr_user_id = ?, seerr_separate_manifest = ?,
					seerr_manifest_token_enc = ?, seerr_manifest_token_hash = ?, updated_at = ?
				 WHERE id = ?`,
				boolToInt(enabled), uidVal, 1, enc, hash, nowStr, userID,
			)
			if err != nil {
				return fmt.Errorf("update user seerr options: %w", err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return fmt.Errorf("update user seerr options rows: %w", err)
			}
			if n == 0 {
				return ErrNotFound
			}
			return nil
		}
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE users SET seerr_enabled = ?, seerr_user_id = ?, seerr_separate_manifest = ?, updated_at = ? WHERE id = ?`,
		boolToInt(enabled), uidVal, boolToInt(separateManifest), nowStr, userID,
	)
	if err != nil {
		return fmt.Errorf("update user seerr settings: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("update user seerr settings rows: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// RotateUserSeerrManifestToken issues a fresh Seerr-only manifest token without affecting
// the user's Proxied or Direct FinRelay manifest tokens.
func (s *Store) RotateUserSeerrManifestToken(ctx context.Context, userID string) (string, error) {
	newToken, err := crypto.GenerateManifestToken()
	if err != nil {
		return "", err
	}
	enc, err := s.cipher.Encrypt(newToken)
	if err != nil {
		return "", fmt.Errorf("encrypt seerr manifest token: %w", err)
	}
	hash := crypto.HashToken(newToken)

	res, err := s.db.ExecContext(ctx,
		`UPDATE users SET seerr_manifest_token_enc = ?, seerr_manifest_token_hash = ?, updated_at = ? WHERE id = ?`,
		enc, hash, formatTime(time.Now().UTC()), userID,
	)
	if err != nil {
		return "", fmt.Errorf("rotate user seerr manifest token: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return "", fmt.Errorf("rotate user seerr manifest token rows: %w", err)
	}
	if n == 0 {
		return "", ErrNotFound
	}
	return newToken, nil
}

func (s *Store) scanAndDecryptSeerrServer(row rowScanner) (*SeerrServer, error) {
	var srv SeerrServer
	var apiKeyEnc string
	var tmdbEnc sql.NullString
	var enabled, request4K, showExisting int
	var actionMode, tvScope string
	var createdStr, updatedStr string

	err := row.Scan(
		&srv.ID, &srv.JellyfinServerID, &srv.Name, &srv.URL, &apiKeyEnc, &tmdbEnc,
		&enabled, &actionMode, &tvScope, &request4K, &showExisting,
		&srv.RateLimitPerHour, &createdStr, &updatedStr,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("scan seerr server: %w", err)
	}

	srv.Enabled = enabled == 1
	srv.ActionMode = SeerrActionMode(actionMode)
	srv.TVRequestScope = SeerrTVScope(tvScope)
	srv.Request4K = request4K == 1
	srv.ShowExistingStatus = showExisting == 1

	srv.APIKey, err = s.cipher.Decrypt(apiKeyEnc)
	if err != nil {
		return nil, fmt.Errorf("decrypt seerr api key for server %s: %w", srv.ID, err)
	}
	srv.HasAPIKey = srv.APIKey != ""

	if tmdbEnc.Valid && tmdbEnc.String != "" {
		srv.TMDBAPIKey, err = s.cipher.Decrypt(tmdbEnc.String)
		if err != nil {
			return nil, fmt.Errorf("decrypt tmdb api key for server %s: %w", srv.ID, err)
		}
		srv.HasTMDBAPIKey = srv.TMDBAPIKey != ""
	}

	if srv.CreatedAt, err = parseTime(createdStr); err != nil {
		return nil, fmt.Errorf("parse seerr created_at: %w", err)
	}
	if srv.UpdatedAt, err = parseTime(updatedStr); err != nil {
		return nil, fmt.Errorf("parse seerr updated_at: %w", err)
	}
	return &srv, nil
}
