package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/pradumnk-mahanta/finrelay/src/crypto"
	_ "modernc.org/sqlite"
)

// Store provides SQLite-backed persistence for FinRelay with AES-256-GCM field encryption.
type Store struct {
	db     *sql.DB
	cipher *crypto.Cipher
}

// Open initializes the SQLite database at dbPath, enables WAL mode and foreign keys,
// and applies any pending embedded schema migrations.
func Open(ctx context.Context, dbPath string, cipher *crypto.Cipher) (*Store, error) {
	if cipher == nil {
		return nil, errors.New("cipher must not be nil")
	}
	if dbPath == "" {
		return nil, errors.New("database path must not be empty")
	}

	if dbPath != ":memory:" {
		dir := filepath.Dir(dbPath)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("create database directory %s: %w", dir, err)
		}
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("open sqlite database: %w", err)
	}
	// Single connection keeps SQLite writes serialized cleanly without SQLITE_BUSY contention.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	cleanup := func() { _ = db.Close() }

	pragmas := []string{
		"PRAGMA foreign_keys = ON",
		"PRAGMA busy_timeout = 5000",
		"PRAGMA journal_mode = WAL",
		"PRAGMA synchronous = NORMAL",
	}
	for _, pragma := range pragmas {
		if _, err := db.ExecContext(ctx, pragma); err != nil {
			cleanup()
			return nil, fmt.Errorf("configure sqlite (%s): %w", pragma, err)
		}
	}

	var fkEnabled int
	if err := db.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&fkEnabled); err != nil || fkEnabled != 1 {
		cleanup()
		return nil, fmt.Errorf("verify foreign_keys enabled: enabled=%d err=%w", fkEnabled, err)
	}

	if err := runMigrations(ctx, db); err != nil {
		cleanup()
		return nil, fmt.Errorf("run database migrations: %w", err)
	}

	if dbPath != ":memory:" && runtime.GOOS != "windows" {
		_ = os.Chmod(dbPath, 0o600)
	}

	st := &Store{db: db, cipher: cipher}
	if err := st.ensureDirectManifestTokens(ctx); err != nil {
		cleanup()
		return nil, fmt.Errorf("backfill direct manifest tokens: %w", err)
	}

	return st, nil
}

// Close closes the underlying SQLite connection.
func (s *Store) Close() error {
	return s.db.Close()
}

// Ping verifies database connectivity.
func (s *Store) Ping(ctx context.Context) error {
	pingCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return s.db.PingContext(pingCtx)
}
