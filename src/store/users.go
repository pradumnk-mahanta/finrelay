package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/pradumnk-mahanta/finrelay/src/crypto"
)

// DeviceIDForUser returns the stable Jellyfin DeviceId derived from a FinRelay user ID.
func DeviceIDForUser(userID string) string {
	return "finrelay-" + strings.TrimSpace(userID)
}

// CreateUserInput contains fields needed to register a FinRelay user mapped to a Jellyfin account.
// ID is optional; when empty, a fresh UUID is generated. The user's Jellyfin DeviceId is always
// derived from ID via DeviceIDForUser so onboarding auth and runtime requests stay consistent.
type CreateUserInput struct {
	ID                        string
	ServerID                  string
	DisplayName               string
	JellyfinUsername          string
	JellyfinUserID            string
	JellyfinAccessToken       string
	DeliveryMode              DeliveryMode
	DeliveryBaseURLOverride   string
	DirectJellyfinURLOverride string
	ShowCatalog               bool
	EnableSearch              bool
	EnableSubtitles           bool
	EnableMeta                *bool
	EnableImages              bool
	AllowedLibraryIDs         []string
	StreamNamePrefix          string
	Enabled                   bool
}

// UpdateUserInput contains mutable non-secret settings for an existing user.
type UpdateUserInput struct {
	DisplayName               string
	DeliveryMode              DeliveryMode
	DeliveryBaseURLOverride   string
	DirectJellyfinURLOverride string
	ShowCatalog               bool
	EnableSearch              bool
	EnableSubtitles           bool
	EnableMeta                *bool
	EnableImages              bool
	AllowedLibraryIDs         []string
	StreamNamePrefix          string
	Enabled                   bool
}

const userSelectColumns = `
	id, server_id, display_name, jellyfin_username, jellyfin_user_id,
	jellyfin_access_token_enc, jellyfin_device_id, auth_status,
	manifest_token_enc, manifest_token_hash,
	direct_manifest_token_enc, direct_manifest_token_hash,
	delivery_mode,
	delivery_base_url_override, direct_jellyfin_url_override,
	show_catalog, enable_search, enable_subtitles, enable_meta, enable_images,
	allowed_library_ids, stream_name_prefix, enabled,
	seerr_enabled, seerr_user_id, seerr_separate_manifest,
	seerr_manifest_token_enc, seerr_manifest_token_hash,
	last_seen_at, created_at, updated_at
`

// CreateUser encrypts per-user Jellyfin and manifest tokens and inserts the new user record.
func (s *Store) CreateUser(ctx context.Context, in CreateUserInput) (*User, error) {
	if strings.TrimSpace(in.ServerID) == "" {
		return nil, errors.New("server_id must not be empty")
	}
	displayName := strings.TrimSpace(in.DisplayName)
	if displayName == "" {
		return nil, errors.New("display_name must not be empty")
	}
	if strings.TrimSpace(in.JellyfinUsername) == "" || strings.TrimSpace(in.JellyfinUserID) == "" {
		return nil, errors.New("jellyfin_username and jellyfin_user_id must not be empty")
	}
	if in.JellyfinAccessToken == "" {
		return nil, errors.New("jellyfin_access_token must not be empty")
	}
	if in.DeliveryMode == "" {
		in.DeliveryMode = DeliveryModeProxied
	}
	if !in.DeliveryMode.Valid() {
		return nil, fmt.Errorf("invalid delivery_mode %q", in.DeliveryMode)
	}
	deliveryOverride, err := normalizeBaseURL(in.DeliveryBaseURLOverride, false)
	if err != nil {
		return nil, fmt.Errorf("invalid delivery_base_url_override: %w", err)
	}
	directOverride, err := normalizeBaseURL(in.DirectJellyfinURLOverride, false)
	if err != nil {
		return nil, fmt.Errorf("invalid direct_jellyfin_url_override: %w", err)
	}

	libs := in.AllowedLibraryIDs
	if libs == nil {
		libs = []string{}
	}
	libsJSON, err := json.Marshal(libs)
	if err != nil {
		return nil, fmt.Errorf("marshal allowed_library_ids: %w", err)
	}

	id := strings.TrimSpace(in.ID)
	if id == "" {
		var err error
		id, err = crypto.NewUUID()
		if err != nil {
			return nil, err
		}
	} else if strings.ContainsAny(id, " \t\r\n\"/\\") || strings.ContainsRune(id, 0) {
		return nil, errors.New("id contains invalid characters")
	}
	deviceID := DeviceIDForUser(id)

	manifestToken, err := crypto.GenerateManifestToken()
	if err != nil {
		return nil, err
	}
	manifestTokenHash := crypto.HashToken(manifestToken)

	directManifestToken, err := crypto.GenerateManifestToken()
	if err != nil {
		return nil, err
	}
	directManifestTokenHash := crypto.HashToken(directManifestToken)

	jfTokenEnc, err := s.cipher.Encrypt(in.JellyfinAccessToken)
	if err != nil {
		return nil, fmt.Errorf("encrypt jellyfin access token: %w", err)
	}
	manifestTokenEnc, err := s.cipher.Encrypt(manifestToken)
	if err != nil {
		return nil, fmt.Errorf("encrypt manifest token: %w", err)
	}
	directManifestTokenEnc, err := s.cipher.Encrypt(directManifestToken)
	if err != nil {
		return nil, fmt.Errorf("encrypt direct manifest token: %w", err)
	}

	enableMeta := true
	if in.EnableMeta != nil {
		enableMeta = *in.EnableMeta
	}

	now := time.Now().UTC()
	nowStr := formatTime(now)

	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO users (
			id, server_id, display_name, jellyfin_username, jellyfin_user_id,
			jellyfin_access_token_enc, jellyfin_device_id, auth_status,
			manifest_token_enc, manifest_token_hash,
			direct_manifest_token_enc, direct_manifest_token_hash,
			delivery_mode,
			delivery_base_url_override, direct_jellyfin_url_override,
			show_catalog, enable_search, enable_subtitles, enable_meta, enable_images,
			allowed_library_ids, stream_name_prefix, enabled,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, in.ServerID, displayName, strings.TrimSpace(in.JellyfinUsername), strings.TrimSpace(in.JellyfinUserID),
		jfTokenEnc, deviceID, string(AuthStatusActive),
		manifestTokenEnc, manifestTokenHash,
		directManifestTokenEnc, directManifestTokenHash,
		string(in.DeliveryMode),
		nullString(deliveryOverride), nullString(directOverride),
		boolToInt(in.ShowCatalog), boolToInt(in.EnableSearch), boolToInt(in.EnableSubtitles), boolToInt(enableMeta), boolToInt(in.EnableImages),
		string(libsJSON), nullString(in.StreamNamePrefix), boolToInt(in.Enabled),
		nowStr, nowStr,
	); err != nil {
		if isForeignKeyConstraintErr(err) {
			return nil, fmt.Errorf("server %q not found: %w", in.ServerID, ErrNotFound)
		}
		if isUniqueConstraintErr(err) {
			return nil, fmt.Errorf("user conflict: %w", ErrConflict)
		}
		return nil, fmt.Errorf("insert user: %w", err)
	}

	return &User{
		ID:                        id,
		ServerID:                  in.ServerID,
		DisplayName:               displayName,
		JellyfinUsername:          strings.TrimSpace(in.JellyfinUsername),
		JellyfinUserID:            strings.TrimSpace(in.JellyfinUserID),
		JellyfinAccessToken:       in.JellyfinAccessToken,
		JellyfinDeviceID:          deviceID,
		AuthStatus:                AuthStatusActive,
		ManifestToken:             manifestToken,
		ManifestTokenHash:         manifestTokenHash,
		DirectManifestToken:       directManifestToken,
		DirectManifestTokenHash:   directManifestTokenHash,
		DeliveryMode:              in.DeliveryMode,
		DeliveryBaseURLOverride:   deliveryOverride,
		DirectJellyfinURLOverride: directOverride,
		ShowCatalog:               in.ShowCatalog,
		EnableSearch:              in.EnableSearch,
		EnableSubtitles:           in.EnableSubtitles,
		EnableMeta:                enableMeta,
		EnableImages:              in.EnableImages,
		AllowedLibraryIDs:         append([]string{}, libs...),
		StreamNamePrefix:          strings.TrimSpace(in.StreamNamePrefix),
		Enabled:                   in.Enabled,
		CreatedAt:                 now,
		UpdatedAt:                 now,
	}, nil
}

// GetUser retrieves a user by ID with tokens decrypted.
func (s *Store) GetUser(ctx context.Context, id string) (*User, error) {
	return s.scanAndDecryptUser(s.db.QueryRowContext(ctx,
		`SELECT `+userSelectColumns+` FROM users WHERE id = ?`, id,
	))
}

// GetUserByManifestToken resolves an enabled user by raw primary or direct manifest token.
// Unknown or disabled tokens fail closed with ErrNotFound.
func (s *Store) GetUserByManifestToken(ctx context.Context, rawToken string) (*User, error) {
	u, _, _, err := s.ResolveManifestToken(ctx, rawToken)
	return u, err
}

// ResolveManifestToken resolves an enabled user by raw primary or direct manifest token and returns the
// delivery mode strictly bound to that token. viaDirectAlias is true only when matched
// against the optional secondary direct_manifest_token (never the primary token).
// Seerr-only manifest tokens fail closed with ErrNotFound here; use ResolveManifestTokenWithKind on
// routes that explicitly accept Seerr manifests.
func (s *Store) ResolveManifestToken(ctx context.Context, rawToken string) (*User, DeliveryMode, bool, error) {
	u, mode, kind, err := s.ResolveManifestTokenWithKind(ctx, rawToken)
	if err != nil {
		return nil, "", false, err
	}
	if kind == ManifestKindSeerr {
		return nil, "", false, ErrNotFound
	}
	return u, mode, kind == ManifestKindDirect, nil
}

// ResolveManifestTokenWithKind resolves an enabled user by raw primary (Proxied), secondary (Direct),
// or dedicated Seerr manifest token, returning its strictly bound delivery mode and token kind.
func (s *Store) ResolveManifestTokenWithKind(ctx context.Context, rawToken string) (*User, DeliveryMode, ManifestKind, error) {
	if rawToken == "" {
		return nil, "", "", ErrNotFound
	}
	hash := crypto.HashToken(rawToken)
	u, err := s.scanAndDecryptUser(s.db.QueryRowContext(ctx,
		`SELECT `+userSelectColumns+` FROM users WHERE manifest_token_hash = ? AND enabled = 1`, hash,
	))
	if err == nil {
		if !crypto.ConstantTimeEqualHash(u.ManifestTokenHash, hash) {
			return nil, "", "", ErrNotFound
		}
		// Primary manifest token is strictly bound to Proxied mode.
		return u, DeliveryModeProxied, ManifestKindProxied, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return nil, "", "", err
	}

	u, err = s.scanAndDecryptUser(s.db.QueryRowContext(ctx,
		`SELECT `+userSelectColumns+` FROM users WHERE direct_manifest_token_hash = ? AND enabled = 1`, hash,
	))
	if err == nil {
		if !crypto.ConstantTimeEqualHash(u.DirectManifestTokenHash, hash) {
			return nil, "", "", ErrNotFound
		}
		return u, DeliveryModeDirect, ManifestKindDirect, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return nil, "", "", err
	}

	u, err = s.scanAndDecryptUser(s.db.QueryRowContext(ctx,
		`SELECT `+userSelectColumns+` FROM users
		 WHERE seerr_manifest_token_hash = ? AND enabled = 1 AND seerr_enabled = 1 AND seerr_separate_manifest = 1`, hash,
	))
	if err != nil {
		return nil, "", "", err
	}
	if !crypto.ConstantTimeEqualHash(u.SeerrManifestTokenHash, hash) {
		return nil, "", "", ErrNotFound
	}
	return u, DeliveryModeProxied, ManifestKindSeerr, nil
}

// ListUsers returns all users ordered by creation time.
func (s *Store) ListUsers(ctx context.Context) ([]User, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+userSelectColumns+` FROM users ORDER BY created_at ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("list users: %w", err)
	}
	defer rows.Close()

	var users []User
	for rows.Next() {
		u, err := s.scanAndDecryptUser(rows)
		if err != nil {
			return nil, err
		}
		users = append(users, *u)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate users: %w", err)
	}
	return users, nil
}

// UpdateUser updates non-secret configuration fields for a user.
func (s *Store) UpdateUser(ctx context.Context, id string, in UpdateUserInput) (*User, error) {
	displayName := strings.TrimSpace(in.DisplayName)
	if displayName == "" {
		return nil, errors.New("display_name must not be empty")
	}
	if in.DeliveryMode == "" {
		in.DeliveryMode = DeliveryModeProxied
	}
	if !in.DeliveryMode.Valid() {
		return nil, fmt.Errorf("invalid delivery_mode %q", in.DeliveryMode)
	}
	deliveryOverride, err := normalizeBaseURL(in.DeliveryBaseURLOverride, false)
	if err != nil {
		return nil, fmt.Errorf("invalid delivery_base_url_override: %w", err)
	}
	directOverride, err := normalizeBaseURL(in.DirectJellyfinURLOverride, false)
	if err != nil {
		return nil, fmt.Errorf("invalid direct_jellyfin_url_override: %w", err)
	}
	libs := in.AllowedLibraryIDs
	if libs == nil {
		libs = []string{}
	}
	libsJSON, err := json.Marshal(libs)
	if err != nil {
		return nil, fmt.Errorf("marshal allowed_library_ids: %w", err)
	}

	var enableMeta int
	if in.EnableMeta != nil {
		enableMeta = boolToInt(*in.EnableMeta)
	} else {
		if err := s.db.QueryRowContext(ctx, `SELECT enable_meta FROM users WHERE id = ?`, id).Scan(&enableMeta); errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		} else if err != nil {
			return nil, fmt.Errorf("read current enable_meta: %w", err)
		}
	}

	res, err := s.db.ExecContext(ctx,
		`UPDATE users SET
			display_name = ?, delivery_mode = ?,
			delivery_base_url_override = ?, direct_jellyfin_url_override = ?,
			show_catalog = ?, enable_search = ?, enable_subtitles = ?, enable_meta = ?, enable_images = ?,
			allowed_library_ids = ?, stream_name_prefix = ?, enabled = ?,
			updated_at = ?
		 WHERE id = ?`,
		displayName, string(in.DeliveryMode),
		nullString(deliveryOverride), nullString(directOverride),
		boolToInt(in.ShowCatalog), boolToInt(in.EnableSearch), boolToInt(in.EnableSubtitles), enableMeta, boolToInt(in.EnableImages),
		string(libsJSON), nullString(in.StreamNamePrefix), boolToInt(in.Enabled),
		formatTime(time.Now().UTC()), id,
	)
	if err != nil {
		return nil, fmt.Errorf("update user: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("update user rows: %w", err)
	}
	if n == 0 {
		return nil, ErrNotFound
	}
	return s.GetUser(ctx, id)
}

// UpdateUserAuth replaces the user's encrypted Jellyfin AccessToken and sets auth_status.
func (s *Store) UpdateUserAuth(ctx context.Context, id, jfUsername, jfUserID, jfAccessToken string, status AuthStatus) error {
	if !status.Valid() {
		return fmt.Errorf("invalid auth_status %q", status)
	}
	if jfAccessToken == "" {
		return errors.New("jellyfin access token must not be empty")
	}
	enc, err := s.cipher.Encrypt(jfAccessToken)
	if err != nil {
		return fmt.Errorf("encrypt jellyfin access token: %w", err)
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE users SET
			jellyfin_username = ?, jellyfin_user_id = ?,
			jellyfin_access_token_enc = ?, auth_status = ?, updated_at = ?
		 WHERE id = ?`,
		strings.TrimSpace(jfUsername), strings.TrimSpace(jfUserID),
		enc, string(status), formatTime(time.Now().UTC()), id,
	)
	if err != nil {
		return fmt.Errorf("update user auth: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("update user auth rows: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetUserAuthStatus updates only the auth_status column (e.g., marking a revoked token expired).
func (s *Store) SetUserAuthStatus(ctx context.Context, id string, status AuthStatus) error {
	if !status.Valid() {
		return fmt.Errorf("invalid auth_status %q", status)
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE users SET auth_status = ?, updated_at = ? WHERE id = ?`,
		string(status), formatTime(time.Now().UTC()), id,
	)
	if err != nil {
		return fmt.Errorf("set user auth status: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("set user auth status rows: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// RotateUserManifestToken issues a fresh manifest token, immediately invalidating the old one.
func (s *Store) RotateUserManifestToken(ctx context.Context, id string) (string, error) {
	newToken, err := crypto.GenerateManifestToken()
	if err != nil {
		return "", err
	}
	enc, err := s.cipher.Encrypt(newToken)
	if err != nil {
		return "", fmt.Errorf("encrypt rotated manifest token: %w", err)
	}
	hash := crypto.HashToken(newToken)

	res, err := s.db.ExecContext(ctx,
		`UPDATE users SET manifest_token_enc = ?, manifest_token_hash = ?, updated_at = ? WHERE id = ?`,
		enc, hash, formatTime(time.Now().UTC()), id,
	)
	if err != nil {
		return "", fmt.Errorf("rotate user manifest token: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return "", fmt.Errorf("rotate user manifest token rows: %w", err)
	}
	if n == 0 {
		return "", ErrNotFound
	}
	return newToken, nil
}

// RotateUserDirectManifestToken rotates the user's independent Direct-mode manifest token.
// It never alters the primary Proxied manifest token.
func (s *Store) RotateUserDirectManifestToken(ctx context.Context, id string) (string, error) {
	newToken, err := crypto.GenerateManifestToken()
	if err != nil {
		return "", err
	}
	enc, err := s.cipher.Encrypt(newToken)
	if err != nil {
		return "", fmt.Errorf("encrypt direct manifest token: %w", err)
	}
	hash := crypto.HashToken(newToken)

	res, err := s.db.ExecContext(ctx,
		`UPDATE users SET direct_manifest_token_enc = ?, direct_manifest_token_hash = ?, updated_at = ? WHERE id = ?`,
		enc, hash, formatTime(time.Now().UTC()), id,
	)
	if err != nil {
		return "", fmt.Errorf("rotate user direct manifest token: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return "", fmt.Errorf("rotate user direct manifest token rows: %w", err)
	}
	if n == 0 {
		return "", ErrNotFound
	}
	return newToken, nil
}

// DisableUserDirectManifestToken revokes and removes the user's optional Direct-mode manifest token
// without affecting the primary manifest token.
func (s *Store) DisableUserDirectManifestToken(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE users SET direct_manifest_token_enc = NULL, direct_manifest_token_hash = NULL, updated_at = ? WHERE id = ?`,
		formatTime(time.Now().UTC()), id,
	)
	if err != nil {
		return fmt.Errorf("disable user direct manifest token: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("disable user direct manifest token rows: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ensureDirectManifestTokens runs a one-time startup backfill generating encrypted Direct
// manifest tokens for pre-existing rows created before dual manifest tokens (migration 004).
// Once completed, a sentinel is stored in app_settings so explicitly disabled Direct tokens
// remain disabled across restarts.
func (s *Store) ensureDirectManifestTokens(ctx context.Context) error {
	if val, err := s.GetSetting(ctx, SettingDirectTokensBackfilled); err == nil && val == "1" {
		return nil
	} else if err != nil && !errors.Is(err, ErrNotFound) {
		return fmt.Errorf("check direct token backfill sentinel: %w", err)
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT id FROM users WHERE direct_manifest_token_hash IS NULL OR direct_manifest_token_hash = '' OR direct_manifest_token_enc IS NULL OR direct_manifest_token_enc = ''`,
	)
	if err != nil {
		return fmt.Errorf("query users missing direct manifest token: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan user id: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate users missing direct manifest token: %w", err)
	}
	_ = rows.Close()

	for _, id := range ids {
		if _, err := s.RotateUserDirectManifestToken(ctx, id); err != nil {
			return fmt.Errorf("backfill direct token for user %s: %w", id, err)
		}
	}
	if err := s.SetSetting(ctx, SettingDirectTokensBackfilled, "1"); err != nil {
		return fmt.Errorf("persist direct token backfill sentinel: %w", err)
	}
	return nil
}

// TouchUserLastSeen records the timestamp of the user's most recent delivery activity.
func (s *Store) TouchUserLastSeen(ctx context.Context, id string, seenAt time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE users SET last_seen_at = ? WHERE id = ?`,
		formatTime(seenAt.UTC()), id,
	)
	if err != nil {
		return fmt.Errorf("touch user last_seen_at: %w", err)
	}
	return nil
}

// DeleteUser removes a user mapping permanently.
func (s *Store) DeleteUser(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM users WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete user: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("delete user rows: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) scanAndDecryptUser(row rowScanner) (*User, error) {
	var u User
	var jfTokenEnc, manifestTokenEnc string
	var directTokenEnc, directTokenHash sql.NullString
	var seerrTokenEnc, seerrTokenHash sql.NullString
	var authStatus, deliveryMode, libsJSON string
	var deliveryOverride, directOverride, streamPrefix, lastSeenStr sql.NullString
	var showCatalog, enableSearch, enableSubtitles, enableMeta, enableImages, enabled, seerrEnabled, seerrSeparateManifest int
	var seerrUserID sql.NullInt64
	var createdStr, updatedStr string

	err := row.Scan(
		&u.ID, &u.ServerID, &u.DisplayName, &u.JellyfinUsername, &u.JellyfinUserID,
		&jfTokenEnc, &u.JellyfinDeviceID, &authStatus,
		&manifestTokenEnc, &u.ManifestTokenHash,
		&directTokenEnc, &directTokenHash,
		&deliveryMode,
		&deliveryOverride, &directOverride,
		&showCatalog, &enableSearch, &enableSubtitles, &enableMeta, &enableImages,
		&libsJSON, &streamPrefix, &enabled,
		&seerrEnabled, &seerrUserID, &seerrSeparateManifest,
		&seerrTokenEnc, &seerrTokenHash,
		&lastSeenStr, &createdStr, &updatedStr,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("scan user: %w", err)
	}

	u.AuthStatus = AuthStatus(authStatus)
	u.DeliveryMode = DeliveryMode(deliveryMode)
	u.DeliveryBaseURLOverride = deliveryOverride.String
	u.DirectJellyfinURLOverride = directOverride.String
	u.ShowCatalog = showCatalog == 1
	u.EnableSearch = enableSearch == 1
	u.EnableSubtitles = enableSubtitles == 1
	u.EnableMeta = enableMeta == 1
	u.EnableImages = enableImages == 1
	u.StreamNamePrefix = streamPrefix.String
	u.Enabled = enabled == 1
	u.SeerrEnabled = seerrEnabled == 1
	u.SeerrSeparateManifest = seerrSeparateManifest == 1
	if seerrUserID.Valid && seerrUserID.Int64 > 0 {
		uid := int(seerrUserID.Int64)
		u.SeerrUserID = &uid
	}

	if err := json.Unmarshal([]byte(libsJSON), &u.AllowedLibraryIDs); err != nil {
		return nil, fmt.Errorf("unmarshal allowed_library_ids for user %s: %w", u.ID, err)
	}
	if u.AllowedLibraryIDs == nil {
		u.AllowedLibraryIDs = []string{}
	}

	u.JellyfinAccessToken, err = s.cipher.Decrypt(jfTokenEnc)
	if err != nil {
		return nil, fmt.Errorf("decrypt jellyfin access token for user %s: %w", u.ID, err)
	}
	u.ManifestToken, err = s.cipher.Decrypt(manifestTokenEnc)
	if err != nil {
		return nil, fmt.Errorf("decrypt manifest token for user %s: %w", u.ID, err)
	}
	if directTokenEnc.Valid && directTokenEnc.String != "" && directTokenHash.Valid && directTokenHash.String != "" {
		u.DirectManifestToken, err = s.cipher.Decrypt(directTokenEnc.String)
		if err != nil {
			return nil, fmt.Errorf("decrypt direct manifest token for user %s: %w", u.ID, err)
		}
		u.DirectManifestTokenHash = directTokenHash.String
	}
	if seerrTokenEnc.Valid && seerrTokenEnc.String != "" && seerrTokenHash.Valid && seerrTokenHash.String != "" {
		u.SeerrManifestToken, err = s.cipher.Decrypt(seerrTokenEnc.String)
		if err != nil {
			return nil, fmt.Errorf("decrypt seerr manifest token for user %s: %w", u.ID, err)
		}
		u.SeerrManifestTokenHash = seerrTokenHash.String
	}

	if lastSeenStr.Valid && lastSeenStr.String != "" {
		t, err := parseTime(lastSeenStr.String)
		if err != nil {
			return nil, fmt.Errorf("parse user last_seen_at: %w", err)
		}
		u.LastSeenAt = &t
	}
	if u.CreatedAt, err = parseTime(createdStr); err != nil {
		return nil, fmt.Errorf("parse user created_at: %w", err)
	}
	if u.UpdatedAt, err = parseTime(updatedStr); err != nil {
		return nil, fmt.Errorf("parse user updated_at: %w", err)
	}
	return &u, nil
}
