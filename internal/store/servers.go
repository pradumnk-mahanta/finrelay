package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/pradumnk-mahanta/finrelay/internal/crypto"
)

// ServerInput contains fields used when creating or updating a Jellyfin server.
type ServerInput struct {
	Name        string
	InternalURL string
	PublicURL   string
	IsDefault   bool
}

// CreateServer adds a new Jellyfin server configuration.
func (s *Store) CreateServer(ctx context.Context, in ServerInput) (*JellyfinServer, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, errors.New("server name must not be empty")
	}
	internalURL, err := normalizeBaseURL(in.InternalURL, true)
	if err != nil {
		return nil, fmt.Errorf("invalid internal_url: %w", err)
	}
	publicURL, err := normalizeBaseURL(in.PublicURL, false)
	if err != nil {
		return nil, fmt.Errorf("invalid public_url: %w", err)
	}

	id, err := crypto.NewUUID()
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	nowStr := formatTime(now)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin create server tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if in.IsDefault {
		if _, err := tx.ExecContext(ctx, `UPDATE jellyfin_servers SET is_default = 0 WHERE is_default = 1`); err != nil {
			return nil, fmt.Errorf("clear default server: %w", err)
		}
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO jellyfin_servers (id, name, internal_url, public_url, is_default, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		id, name, internalURL, nullString(publicURL), boolToInt(in.IsDefault), nowStr, nowStr,
	); err != nil {
		return nil, fmt.Errorf("insert jellyfin server: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit create server tx: %w", err)
	}

	return &JellyfinServer{
		ID:          id,
		Name:        name,
		InternalURL: internalURL,
		PublicURL:   publicURL,
		IsDefault:   in.IsDefault,
		CreatedAt:   now,
		UpdatedAt:   now,
	}, nil
}

// GetServer retrieves a Jellyfin server by ID.
func (s *Store) GetServer(ctx context.Context, id string) (*JellyfinServer, error) {
	return scanServer(s.db.QueryRowContext(ctx,
		`SELECT id, name, internal_url, public_url, is_default, created_at, updated_at FROM jellyfin_servers WHERE id = ?`,
		id,
	))
}

// GetDefaultServer retrieves the server marked as default.
func (s *Store) GetDefaultServer(ctx context.Context) (*JellyfinServer, error) {
	return scanServer(s.db.QueryRowContext(ctx,
		`SELECT id, name, internal_url, public_url, is_default, created_at, updated_at FROM jellyfin_servers WHERE is_default = 1`,
	))
}

// ListServers returns all configured Jellyfin servers ordered by default flag then creation time.
func (s *Store) ListServers(ctx context.Context) ([]JellyfinServer, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, name, internal_url, public_url, is_default, created_at, updated_at
		 FROM jellyfin_servers
		 ORDER BY is_default DESC, created_at ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("list jellyfin servers: %w", err)
	}
	defer rows.Close()

	var servers []JellyfinServer
	for rows.Next() {
		srv, err := scanServer(rows)
		if err != nil {
			return nil, err
		}
		servers = append(servers, *srv)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate jellyfin servers: %w", err)
	}
	return servers, nil
}

// UpdateServer updates an existing Jellyfin server configuration.
func (s *Store) UpdateServer(ctx context.Context, id string, in ServerInput) (*JellyfinServer, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, errors.New("server name must not be empty")
	}
	internalURL, err := normalizeBaseURL(in.InternalURL, true)
	if err != nil {
		return nil, fmt.Errorf("invalid internal_url: %w", err)
	}
	publicURL, err := normalizeBaseURL(in.PublicURL, false)
	if err != nil {
		return nil, fmt.Errorf("invalid public_url: %w", err)
	}

	now := time.Now().UTC()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin update server tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if in.IsDefault {
		if _, err := tx.ExecContext(ctx, `UPDATE jellyfin_servers SET is_default = 0 WHERE is_default = 1 AND id != ?`, id); err != nil {
			return nil, fmt.Errorf("clear default server: %w", err)
		}
	}

	res, err := tx.ExecContext(ctx,
		`UPDATE jellyfin_servers
		 SET name = ?, internal_url = ?, public_url = ?, is_default = ?, updated_at = ?
		 WHERE id = ?`,
		name, internalURL, nullString(publicURL), boolToInt(in.IsDefault), formatTime(now), id,
	)
	if err != nil {
		return nil, fmt.Errorf("update jellyfin server: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("update jellyfin server rows: %w", err)
	}
	if n == 0 {
		return nil, ErrNotFound
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit update server tx: %w", err)
	}

	return s.GetServer(ctx, id)
}

// DeleteServer removes a Jellyfin server if no users reference it.
func (s *Store) DeleteServer(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM jellyfin_servers WHERE id = ?`, id)
	if err != nil {
		if isForeignKeyConstraintErr(err) {
			return fmt.Errorf("server still has assigned users: %w", ErrConflict)
		}
		return fmt.Errorf("delete jellyfin server: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("delete jellyfin server rows: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanServer(row rowScanner) (*JellyfinServer, error) {
	var srv JellyfinServer
	var publicURL sql.NullString
	var isDefault int
	var createdStr, updatedStr string

	err := row.Scan(&srv.ID, &srv.Name, &srv.InternalURL, &publicURL, &isDefault, &createdStr, &updatedStr)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("scan jellyfin server: %w", err)
	}
	srv.PublicURL = publicURL.String
	srv.IsDefault = isDefault == 1
	if srv.CreatedAt, err = parseTime(createdStr); err != nil {
		return nil, fmt.Errorf("parse server created_at: %w", err)
	}
	if srv.UpdatedAt, err = parseTime(updatedStr); err != nil {
		return nil, fmt.Errorf("parse server updated_at: %w", err)
	}
	return &srv, nil
}
