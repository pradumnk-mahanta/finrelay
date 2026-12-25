package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/pradumnk-mahanta/finrelay/src/crypto"
)

// CountAdminAccounts returns the number of configured admin accounts.
func (s *Store) CountAdminAccounts(ctx context.Context) (int, error) {
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM admin_accounts`).Scan(&count); err != nil {
		return 0, fmt.Errorf("count admin accounts: %w", err)
	}
	return count, nil
}

// CreateFirstAdminAccount atomically creates the initial admin account only when no
// admin account exists yet. If an admin already exists, it returns ErrConflict.
func (s *Store) CreateFirstAdminAccount(ctx context.Context, username, passwordHash string) (*AdminAccount, error) {
	username = strings.TrimSpace(username)
	if username == "" {
		return nil, errors.New("admin username must not be empty")
	}
	if passwordHash == "" {
		return nil, errors.New("admin password hash must not be empty")
	}

	id, err := crypto.NewUUID()
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	nowStr := formatTime(now)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin create first admin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM admin_accounts`).Scan(&count); err != nil {
		return nil, fmt.Errorf("count admin accounts: %w", err)
	}
	if count > 0 {
		return nil, fmt.Errorf("admin account already configured: %w", ErrConflict)
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO admin_accounts (id, username, password_hash, created_at, updated_at) VALUES (?, ?, ?, ?, ?)`,
		id, username, passwordHash, nowStr, nowStr,
	); err != nil {
		if isUniqueConstraintErr(err) {
			return nil, fmt.Errorf("admin username %q already exists: %w", username, ErrConflict)
		}
		return nil, fmt.Errorf("create first admin account: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit create first admin tx: %w", err)
	}

	return &AdminAccount{
		ID:           id,
		Username:     username,
		PasswordHash: passwordHash,
		CreatedAt:    now,
		UpdatedAt:    now,
	}, nil
}

// CreateAdminAccount inserts a new admin account with a pre-hashed argon2id password hash.
func (s *Store) CreateAdminAccount(ctx context.Context, username, passwordHash string) (*AdminAccount, error) {
	username = strings.TrimSpace(username)
	if username == "" {
		return nil, errors.New("admin username must not be empty")
	}
	if passwordHash == "" {
		return nil, errors.New("admin password hash must not be empty")
	}

	id, err := crypto.NewUUID()
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	nowStr := formatTime(now)

	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO admin_accounts (id, username, password_hash, created_at, updated_at) VALUES (?, ?, ?, ?, ?)`,
		id, username, passwordHash, nowStr, nowStr,
	); err != nil {
		if isUniqueConstraintErr(err) {
			return nil, fmt.Errorf("admin username %q already exists: %w", username, ErrConflict)
		}
		return nil, fmt.Errorf("create admin account: %w", err)
	}

	return &AdminAccount{
		ID:           id,
		Username:     username,
		PasswordHash: passwordHash,
		CreatedAt:    now,
		UpdatedAt:    now,
	}, nil
}

// GetAdminAccountByUsername retrieves an admin account by username.
func (s *Store) GetAdminAccountByUsername(ctx context.Context, username string) (*AdminAccount, error) {
	return s.getAdminAccount(ctx, `SELECT id, username, password_hash, created_at, updated_at FROM admin_accounts WHERE username = ?`, strings.TrimSpace(username))
}

// GetAdminAccountByID retrieves an admin account by ID.
func (s *Store) GetAdminAccountByID(ctx context.Context, id string) (*AdminAccount, error) {
	return s.getAdminAccount(ctx, `SELECT id, username, password_hash, created_at, updated_at FROM admin_accounts WHERE id = ?`, id)
}

func (s *Store) getAdminAccount(ctx context.Context, query, arg string) (*AdminAccount, error) {
	var a AdminAccount
	var createdStr, updatedStr string
	err := s.db.QueryRowContext(ctx, query, arg).Scan(&a.ID, &a.Username, &a.PasswordHash, &createdStr, &updatedStr)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get admin account: %w", err)
	}
	if a.CreatedAt, err = parseTime(createdStr); err != nil {
		return nil, fmt.Errorf("parse admin created_at: %w", err)
	}
	if a.UpdatedAt, err = parseTime(updatedStr); err != nil {
		return nil, fmt.Errorf("parse admin updated_at: %w", err)
	}
	return &a, nil
}

// UpdateAdminPassword replaces the password hash of an existing admin account.
func (s *Store) UpdateAdminPassword(ctx context.Context, id, passwordHash string) error {
	if passwordHash == "" {
		return errors.New("admin password hash must not be empty")
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE admin_accounts SET password_hash = ?, updated_at = ? WHERE id = ?`,
		passwordHash, formatTime(time.Now().UTC()), id,
	)
	if err != nil {
		return fmt.Errorf("update admin password: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("update admin password rows: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// CreateAdminSession stores only the SHA-256 hash of a session token.
func (s *Store) CreateAdminSession(ctx context.Context, adminID, rawToken string, expiresAt time.Time) (*AdminSession, error) {
	if rawToken == "" {
		return nil, errors.New("session token must not be empty")
	}
	now := time.Now().UTC()
	exp := expiresAt.UTC()
	hash := crypto.HashToken(rawToken)

	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO admin_sessions (token_hash, admin_id, expires_at, created_at) VALUES (?, ?, ?, ?)`,
		hash, adminID, formatTime(exp), formatTime(now),
	); err != nil {
		return nil, fmt.Errorf("create admin session: %w", err)
	}

	return &AdminSession{
		TokenHash: hash,
		AdminID:   adminID,
		ExpiresAt: exp,
		CreatedAt: now,
	}, nil
}

// GetAdminSession looks up a non-expired session by raw session token.
func (s *Store) GetAdminSession(ctx context.Context, rawToken string) (*AdminSession, error) {
	if rawToken == "" {
		return nil, ErrNotFound
	}
	hash := crypto.HashToken(rawToken)

	var sess AdminSession
	var expStr, createdStr string
	err := s.db.QueryRowContext(ctx,
		`SELECT token_hash, admin_id, expires_at, created_at FROM admin_sessions WHERE token_hash = ?`,
		hash,
	).Scan(&sess.TokenHash, &sess.AdminID, &expStr, &createdStr)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get admin session: %w", err)
	}
	if !crypto.ConstantTimeEqualHash(sess.TokenHash, hash) {
		return nil, ErrNotFound
	}
	if sess.ExpiresAt, err = parseTime(expStr); err != nil {
		return nil, fmt.Errorf("parse session expires_at: %w", err)
	}
	if sess.CreatedAt, err = parseTime(createdStr); err != nil {
		return nil, fmt.Errorf("parse session created_at: %w", err)
	}
	if time.Now().UTC().After(sess.ExpiresAt) {
		_ = s.DeleteAdminSession(ctx, rawToken)
		return nil, ErrNotFound
	}
	return &sess, nil
}

// DeleteAdminSession removes a session matching rawToken.
func (s *Store) DeleteAdminSession(ctx context.Context, rawToken string) error {
	if rawToken == "" {
		return nil
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM admin_sessions WHERE token_hash = ?`, crypto.HashToken(rawToken)); err != nil {
		return fmt.Errorf("delete admin session: %w", err)
	}
	return nil
}

// DeleteAdminSessionsByAdminID revokes all active sessions belonging to adminID.
func (s *Store) DeleteAdminSessionsByAdminID(ctx context.Context, adminID string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM admin_sessions WHERE admin_id = ?`, adminID); err != nil {
		return fmt.Errorf("delete admin sessions: %w", err)
	}
	return nil
}

// DeleteExpiredAdminSessions purges expired admin sessions.
func (s *Store) DeleteExpiredAdminSessions(ctx context.Context, now time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM admin_sessions WHERE expires_at <= ?`, formatTime(now.UTC()))
	if err != nil {
		return 0, fmt.Errorf("delete expired admin sessions: %w", err)
	}
	return res.RowsAffected()
}
