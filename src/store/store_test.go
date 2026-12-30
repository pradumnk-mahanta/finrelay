package store

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pradumnk-mahanta/finrelay/src/crypto"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	key := make([]byte, crypto.KeySize)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		t.Fatalf("generate test key: %v", err)
	}
	cipher, err := crypto.NewCipher(key)
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}
	dbPath := filepath.Join(t.TempDir(), "finrelay.db")
	st, err := Open(context.Background(), dbPath, cipher)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		_ = st.Close()
	})
	return st
}

func TestMigrationsIdempotent(t *testing.T) {
	ctx := context.Background()
	key := make([]byte, crypto.KeySize)
	cipher, _ := crypto.NewCipher(key)
	dbPath := filepath.Join(t.TempDir(), "finrelay.db")

	st1, err := Open(ctx, dbPath, cipher)
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}
	if err := st1.Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	_ = st1.Close()

	st2, err := Open(ctx, dbPath, cipher)
	if err != nil {
		t.Fatalf("second Open (idempotent migrations): %v", err)
	}
	defer st2.Close()

	var count int
	if err := st2.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations`).Scan(&count); err != nil {
		t.Fatalf("query schema_migrations: %v", err)
	}
	if count != 8 {
		t.Fatalf("schema_migrations count = %d, want 8", count)
	}

	// Verify upgrading a v2 database with internal_url/public_url preserves existing server rows.
	upgradePath := filepath.Join(t.TempDir(), "upgrade.db")
	stUp1, err := Open(ctx, upgradePath, cipher)
	if err != nil {
		t.Fatalf("open upgrade db: %v", err)
	}
	if _, err := stUp1.db.ExecContext(ctx, `
		DROP INDEX IF EXISTS idx_jellyfin_servers_single_default;
		DROP TABLE jellyfin_servers;
		CREATE TABLE jellyfin_servers (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			internal_url TEXT NOT NULL,
			public_url TEXT,
			is_default INTEGER NOT NULL DEFAULT 0 CHECK (is_default IN (0, 1)),
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL
		);
		INSERT INTO jellyfin_servers (id, name, internal_url, public_url, is_default, created_at, updated_at)
		VALUES ('srv-old', 'LegacyJF', 'http://192.168.1.5:8096', 'https://jf.legacy.example', 1, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z');
		DELETE FROM schema_migrations WHERE version = '003_single_server_url.sql';
	`); err != nil {
		t.Fatalf("seed legacy schema: %v", err)
	}
	_ = stUp1.Close()

	stUp2, err := Open(ctx, upgradePath, cipher)
	if err != nil {
		t.Fatalf("reopen upgraded db: %v", err)
	}
	defer stUp2.Close()
	gotSrv, err := stUp2.GetServer(ctx, "srv-old")
	if err != nil {
		t.Fatalf("GetServer after upgrade: %v", err)
	}
	if gotSrv.Name != "LegacyJF" || gotSrv.URL != "http://192.168.1.5:8096" || !gotSrv.IsDefault {
		t.Fatalf("unexpected upgraded server row: %+v", gotSrv)
	}
}

func TestAdminAccountsAndSessions(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	count, err := st.CountAdminAccounts(ctx)
	if err != nil || count != 0 {
		t.Fatalf("CountAdminAccounts = (%d, %v), want (0, nil)", count, err)
	}

	hash, err := crypto.HashPassword("admin-pass-123")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	acc, err := st.CreateAdminAccount(ctx, "admin", hash)
	if err != nil {
		t.Fatalf("CreateAdminAccount: %v", err)
	}

	// Duplicate username must fail with ErrConflict.
	if _, err := st.CreateAdminAccount(ctx, "admin", hash); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate CreateAdminAccount err = %v, want ErrConflict", err)
	}

	got, err := st.GetAdminAccountByUsername(ctx, "admin")
	if err != nil || got.ID != acc.ID {
		t.Fatalf("GetAdminAccountByUsername = (%v, %v)", got, err)
	}

	rawTok, err := crypto.GenerateSessionToken()
	if err != nil {
		t.Fatalf("GenerateSessionToken: %v", err)
	}
	if _, err := st.CreateAdminSession(ctx, acc.ID, rawTok, time.Now().UTC().Add(time.Hour)); err != nil {
		t.Fatalf("CreateAdminSession: %v", err)
	}

	// Raw token must never be stored in SQLite.
	var storedHash string
	if err := st.db.QueryRowContext(ctx, `SELECT token_hash FROM admin_sessions`).Scan(&storedHash); err != nil {
		t.Fatalf("query token_hash: %v", err)
	}
	if storedHash == rawTok || storedHash != crypto.HashToken(rawTok) {
		t.Fatalf("unexpected stored session token_hash")
	}

	sess, err := st.GetAdminSession(ctx, rawTok)
	if err != nil || sess.AdminID != acc.ID {
		t.Fatalf("GetAdminSession = (%v, %v)", sess, err)
	}

	// Expired session fails closed and is deleted.
	expTok, _ := crypto.GenerateSessionToken()
	if _, err := st.CreateAdminSession(ctx, acc.ID, expTok, time.Now().UTC().Add(-time.Minute)); err != nil {
		t.Fatalf("CreateAdminSession expired: %v", err)
	}
	if _, err := st.GetAdminSession(ctx, expTok); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired GetAdminSession err = %v, want ErrNotFound", err)
	}

	if err := st.DeleteAdminSession(ctx, rawTok); err != nil {
		t.Fatalf("DeleteAdminSession: %v", err)
	}
	if _, err := st.GetAdminSession(ctx, rawTok); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted GetAdminSession err = %v, want ErrNotFound", err)
	}
}

func TestServersCRUDAndDefaultConstraint(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	// Invalid URLs rejected.
	for _, badURL := range []string{"", "ftp://jf:8096", "http://user:pass@jf:8096", "http://jf:8096?x=1"} {
		if _, err := st.CreateServer(ctx, ServerInput{Name: "Bad", URL: badURL}); err == nil {
			t.Fatalf("expected error for bad url %q", badURL)
		}
	}

	s1, err := st.CreateServer(ctx, ServerInput{
		Name:      "Primary",
		URL:       "http://jellyfin:8096/",
		IsDefault: true,
	})
	if err != nil {
		t.Fatalf("CreateServer s1: %v", err)
	}
	if s1.URL != "http://jellyfin:8096" {
		t.Fatalf("URL not normalized: %+v", s1)
	}

	s2, err := st.CreateServer(ctx, ServerInput{
		Name:      "Backup",
		URL:       "https://jf.example.com/",
		IsDefault: true,
	})
	if err != nil {
		t.Fatalf("CreateServer s2: %v", err)
	}
	if s2.URL != "https://jf.example.com" {
		t.Fatalf("HTTPS URL not normalized: %+v", s2)
	}

	def, err := st.GetDefaultServer(ctx)
	if err != nil || def.ID != s2.ID {
		t.Fatalf("GetDefaultServer = (%+v, %v), want %s", def, err, s2.ID)
	}

	// Attaching a user prevents deleting s2 (FK RESTRICT).
	if _, err := st.CreateUser(ctx, CreateUserInput{
		ServerID:            s2.ID,
		DisplayName:         "Alice",
		JellyfinUsername:    "alice",
		JellyfinUserID:      "jf-alice",
		JellyfinAccessToken: "secret-alice-token",
		DeliveryMode:        DeliveryModeProxied,
		ShowCatalog:         true,
		EnableSearch:        true,
		EnableSubtitles:     true,
		Enabled:             true,
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if err := st.DeleteServer(ctx, s2.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("DeleteServer with users err = %v, want ErrConflict", err)
	}
	if err := st.DeleteServer(ctx, s1.ID); err != nil {
		t.Fatalf("DeleteServer unused s1: %v", err)
	}
}

func TestUsersEncryptionIsolationAndTokenRotation(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	srv, err := st.CreateServer(ctx, ServerInput{
		Name:      "Home",
		URL:       "http://jellyfin:8096",
		IsDefault: true,
	})
	if err != nil {
		t.Fatalf("CreateServer: %v", err)
	}

	alice, err := st.CreateUser(ctx, CreateUserInput{
		ServerID:            srv.ID,
		DisplayName:         "Alice",
		JellyfinUsername:    "alice",
		JellyfinUserID:      "jf-alice",
		JellyfinAccessToken: "jf-secret-token-alice",
		DeliveryMode:        DeliveryModeProxied,
		ShowCatalog:         true,
		EnableSearch:        true,
		EnableSubtitles:     true,
		EnableImages:        true,
		AllowedLibraryIDs:   []string{"lib-movies"},
		Enabled:             true,
	})
	if err != nil {
		t.Fatalf("CreateUser alice: %v", err)
	}
	bob, err := st.CreateUser(ctx, CreateUserInput{
		ServerID:            srv.ID,
		DisplayName:         "Bob",
		JellyfinUsername:    "bob",
		JellyfinUserID:      "jf-bob",
		JellyfinAccessToken: "jf-secret-token-bob",
		DeliveryMode:        DeliveryModeDirect,
		ShowCatalog:         false,
		EnableSearch:        true,
		EnableSubtitles:     false,
		Enabled:             true,
	})
	if err != nil {
		t.Fatalf("CreateUser bob: %v", err)
	}

	if alice.JellyfinDeviceID == bob.JellyfinDeviceID {
		t.Fatalf("users must have unique DeviceIDs")
	}
	if !alice.EnableMeta || !bob.EnableMeta {
		t.Fatalf("expected EnableMeta to default to true: alice=%v bob=%v", alice.EnableMeta, bob.EnableMeta)
	}
	metaFalse := false
	if updated, err := st.UpdateUser(ctx, alice.ID, UpdateUserInput{
		DisplayName: alice.DisplayName, DeliveryMode: alice.DeliveryMode,
		ShowCatalog: alice.ShowCatalog, EnableSearch: alice.EnableSearch, EnableSubtitles: alice.EnableSubtitles,
		EnableMeta: &metaFalse, EnableImages: alice.EnableImages, AllowedLibraryIDs: alice.AllowedLibraryIDs, Enabled: alice.Enabled,
	}); err != nil || updated.EnableMeta {
		t.Fatalf("expected EnableMeta=false after explicit update: updated=%+v err=%v", updated, err)
	}
	if preserved, err := st.UpdateUser(ctx, alice.ID, UpdateUserInput{
		DisplayName: alice.DisplayName, DeliveryMode: alice.DeliveryMode,
		ShowCatalog: alice.ShowCatalog, EnableSearch: alice.EnableSearch, EnableSubtitles: alice.EnableSubtitles,
		EnableImages: alice.EnableImages, AllowedLibraryIDs: alice.AllowedLibraryIDs, Enabled: alice.Enabled,
	}); err != nil || preserved.EnableMeta {
		t.Fatalf("expected nil EnableMeta to preserve false: preserved=%+v err=%v", preserved, err)
	}
	metaTrue := true
	if restored, err := st.UpdateUser(ctx, alice.ID, UpdateUserInput{
		DisplayName: alice.DisplayName, DeliveryMode: alice.DeliveryMode,
		ShowCatalog: alice.ShowCatalog, EnableSearch: alice.EnableSearch, EnableSubtitles: alice.EnableSubtitles,
		EnableMeta: &metaTrue, EnableImages: alice.EnableImages, AllowedLibraryIDs: alice.AllowedLibraryIDs, Enabled: alice.Enabled,
	}); err != nil || !restored.EnableMeta {
		t.Fatalf("expected EnableMeta=true after restoring: restored=%+v err=%v", restored, err)
	}

	// Verify encryption at rest directly in SQLite.
	var rawJFEnc, rawManifestEnc, rawManifestHash string
	if err := st.db.QueryRowContext(ctx,
		`SELECT jellyfin_access_token_enc, manifest_token_enc, manifest_token_hash FROM users WHERE id = ?`,
		alice.ID,
	).Scan(&rawJFEnc, &rawManifestEnc, &rawManifestHash); err != nil {
		t.Fatalf("inspect raw user row: %v", err)
	}
	if strings.Contains(rawJFEnc, alice.JellyfinAccessToken) {
		t.Fatalf("jellyfin_access_token stored in plaintext")
	}
	if strings.Contains(rawManifestEnc, alice.ManifestToken) {
		t.Fatalf("manifest_token stored in plaintext")
	}
	if rawManifestHash != crypto.HashToken(alice.ManifestToken) {
		t.Fatalf("manifest_token_hash mismatch")
	}

	// Multi-user isolation via manifest token lookup.
	resolvedAlice, err := st.GetUserByManifestToken(ctx, alice.ManifestToken)
	if err != nil || resolvedAlice.ID != alice.ID || resolvedAlice.JellyfinAccessToken != "jf-secret-token-alice" {
		t.Fatalf("resolvedAlice mismatch: %+v, err=%v", resolvedAlice, err)
	}
	resolvedBob, err := st.GetUserByManifestToken(ctx, bob.ManifestToken)
	if err != nil || resolvedBob.ID != bob.ID || resolvedBob.JellyfinAccessToken != "jf-secret-token-bob" {
		t.Fatalf("resolvedBob mismatch: %+v, err=%v", resolvedBob, err)
	}
	if _, err := st.GetUserByManifestToken(ctx, "unknown-token"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown token err = %v, want ErrNotFound", err)
	}

	// LogValue must never leak tokens.
	logged := resolvedAlice.LogValue().String()
	if strings.Contains(logged, alice.JellyfinAccessToken) || strings.Contains(logged, alice.ManifestToken) {
		t.Fatalf("User.LogValue leaked secrets: %s", logged)
	}

	// Token rotation must invalidate old token immediately.
	oldToken := alice.ManifestToken
	newToken, err := st.RotateUserManifestToken(ctx, alice.ID)
	if err != nil {
		t.Fatalf("RotateUserManifestToken: %v", err)
	}
	if newToken == oldToken {
		t.Fatalf("rotated token matched old token")
	}
	if _, err := st.GetUserByManifestToken(ctx, oldToken); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old token should be invalid after rotation, got err=%v", err)
	}
	if u, err := st.GetUserByManifestToken(ctx, newToken); err != nil || u.ID != alice.ID {
		t.Fatalf("new token should resolve alice, got (%v, %v)", u, err)
	}

	// Secondary Direct manifest token resolves independently with DeliveryModeDirect.
	directToken, err := st.RotateUserDirectManifestToken(ctx, alice.ID)
	if err != nil {
		t.Fatalf("RotateUserDirectManifestToken: %v", err)
	}
	if directToken == newToken {
		t.Fatalf("direct token must differ from primary token")
	}
	if u, mode, viaDirect, err := st.ResolveManifestToken(ctx, newToken); err != nil || u.ID != alice.ID || mode != DeliveryModeProxied || viaDirect {
		t.Fatalf("primary ResolveManifestToken = (%v, %s, %v, %v)", u, mode, viaDirect, err)
	}
	if u, mode, viaDirect, err := st.ResolveManifestToken(ctx, directToken); err != nil || u.ID != alice.ID || mode != DeliveryModeDirect || !viaDirect {
		t.Fatalf("direct ResolveManifestToken = (%v, %s, %v, %v)", u, mode, viaDirect, err)
	}
	if err := st.DisableUserDirectManifestToken(ctx, alice.ID); err != nil {
		t.Fatalf("DisableUserDirectManifestToken: %v", err)
	}
	if _, _, _, err := st.ResolveManifestToken(ctx, directToken); !errors.Is(err, ErrNotFound) {
		t.Fatalf("disabled direct token should fail closed, got %v", err)
	}
	if _, _, _, err := st.ResolveManifestToken(ctx, newToken); err != nil {
		t.Fatalf("primary token must remain valid after disabling direct token: %v", err)
	}
	directToken, err = st.RotateUserDirectManifestToken(ctx, alice.ID)
	if err != nil {
		t.Fatalf("re-enable direct token: %v", err)
	}

	// Disabling a user must fail closed on both primary and direct manifest tokens.
	if _, err := st.UpdateUser(ctx, alice.ID, UpdateUserInput{
		DisplayName:     "Alice Updated",
		DeliveryMode:    DeliveryModeProxied,
		ShowCatalog:     true,
		EnableSearch:    true,
		EnableSubtitles: true,
		Enabled:         false,
	}); err != nil {
		t.Fatalf("UpdateUser disable: %v", err)
	}
	if _, err := st.GetUserByManifestToken(ctx, newToken); !errors.Is(err, ErrNotFound) {
		t.Fatalf("disabled user token should fail closed, got err=%v", err)
	}
	if _, err := st.GetUserByManifestToken(ctx, directToken); !errors.Is(err, ErrNotFound) {
		t.Fatalf("disabled user direct token should fail closed, got err=%v", err)
	}

	// Explicit user ID drives DeviceID consistently; empty ID auto-generates one.
	customUser, err := st.CreateUser(ctx, CreateUserInput{
		ID:                  "11111111-2222-3333-4444-555555555555",
		ServerID:            srv.ID,
		DisplayName:         "Custom",
		JellyfinUsername:    "custom",
		JellyfinUserID:      "jf-custom",
		JellyfinAccessToken: "jf-secret-token-custom",
		Enabled:             true,
	})
	if err != nil {
		t.Fatalf("CreateUser custom ID: %v", err)
	}
	if customUser.ID != "11111111-2222-3333-4444-555555555555" || customUser.JellyfinDeviceID != "finrelay-11111111-2222-3333-4444-555555555555" {
		t.Fatalf("unexpected custom ID/DeviceID: %+v", customUser)
	}
	if _, err := st.CreateUser(ctx, CreateUserInput{
		ID:                  "bad id/slash",
		ServerID:            srv.ID,
		DisplayName:         "Bad",
		JellyfinUsername:    "bad",
		JellyfinUserID:      "jf-bad",
		JellyfinAccessToken: "tok",
		Enabled:             true,
	}); err == nil {
		t.Fatalf("expected error for invalid explicit user ID")
	}

	// CreateFirstAdminAccount rejects a second admin atomically.
	hash, _ := crypto.HashPassword("pw-strong-123")
	firstAdmin, err := st.CreateFirstAdminAccount(ctx, "first-admin", hash)
	if err != nil {
		t.Fatalf("CreateFirstAdminAccount: %v", err)
	}
	if _, err := st.CreateFirstAdminAccount(ctx, "second-admin", hash); !errors.Is(err, ErrConflict) {
		t.Fatalf("second CreateFirstAdminAccount err = %v, want ErrConflict", err)
	}
	if _, err := st.CreateAdminSession(ctx, firstAdmin.ID, "sess-a", time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("CreateAdminSession: %v", err)
	}
	if err := st.DeleteAdminSessionsByAdminID(ctx, firstAdmin.ID); err != nil {
		t.Fatalf("DeleteAdminSessionsByAdminID: %v", err)
	}
	if _, err := st.GetAdminSession(ctx, "sess-a"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected session deleted by DeleteAdminSessionsByAdminID, got %v", err)
	}

	// Once migration_004 backfill sentinel is set, explicitly disabled Direct tokens stay disabled across restarts.
	if err := st.DisableUserDirectManifestToken(ctx, bob.ID); err != nil {
		t.Fatalf("clear bob direct token: %v", err)
	}
	if err := st.ensureDirectManifestTokens(ctx); err != nil {
		t.Fatalf("ensureDirectManifestTokens with sentinel: %v", err)
	}
	bobStillDisabled, err := st.GetUser(ctx, bob.ID)
	if err != nil || bobStillDisabled.DirectManifestToken != "" {
		t.Fatalf("expected bob direct token to remain disabled after restart backfill check, got %q (err=%v)", bobStillDisabled.DirectManifestToken, err)
	}

	// Clearing the sentinel simulates upgrading a legacy pre-004 DB: backfill runs once and re-sets sentinel.
	if _, err := st.db.ExecContext(ctx, `DELETE FROM app_settings WHERE key = ?`, SettingDirectTokensBackfilled); err != nil {
		t.Fatalf("clear backfill sentinel: %v", err)
	}
	if err := st.ensureDirectManifestTokens(ctx); err != nil {
		t.Fatalf("ensureDirectManifestTokens legacy upgrade: %v", err)
	}
	bobBackfilled, err := st.GetUser(ctx, bob.ID)
	if err != nil || bobBackfilled.DirectManifestToken == "" || bobBackfilled.DirectManifestToken == bobBackfilled.ManifestToken {
		t.Fatalf("expected backfilled direct manifest token on bob, got %+v (err=%v)", bobBackfilled, err)
	}
	if val, err := st.GetSetting(ctx, SettingDirectTokensBackfilled); err != nil || val != "1" {
		t.Fatalf("expected backfill sentinel=1, got (%q, %v)", val, err)
	}

	// Auth status transition and re-auth token update.
	if err := st.SetUserAuthStatus(ctx, alice.ID, AuthStatusExpired); err != nil {
		t.Fatalf("SetUserAuthStatus: %v", err)
	}
	if err := st.UpdateUserAuth(ctx, alice.ID, "alice", "jf-alice", "jf-new-token-alice", AuthStatusActive); err != nil {
		t.Fatalf("UpdateUserAuth: %v", err)
	}
	reloaded, err := st.GetUser(ctx, alice.ID)
	if err != nil || reloaded.AuthStatus != AuthStatusActive || reloaded.JellyfinAccessToken != "jf-new-token-alice" {
		t.Fatalf("reloaded user mismatch: %+v, err=%v", reloaded, err)
	}
}

func TestAppSettings(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	defaults, err := st.GetAppSettings(ctx)
	if err != nil {
		t.Fatalf("GetAppSettings defaults: %v", err)
	}
	if defaults.DefaultDeliveryMode != DeliveryModeProxied || defaults.CatalogSort != CatalogSortDateCreated || defaults.PlaybackHeartbeatSecond != 10 || defaults.PlaybackStopGraceSecond != 30 {
		t.Fatalf("unexpected defaults: %+v", defaults)
	}

	err = st.UpdateAppSettings(ctx, AppSettings{
		DefaultDeliveryMode:     DeliveryModeDirect,
		DefaultDeliveryBaseURL:  "https://finrelay.example.com/",
		CatalogSort:             CatalogSortReleaseDate,
		PlaybackHeartbeatSecond: 15,
		PlaybackStopGraceSecond: 45,
		LogLevel:                "DEBUG",
	})
	if err != nil {
		t.Fatalf("UpdateAppSettings: %v", err)
	}

	updated, err := st.GetAppSettings(ctx)
	if err != nil {
		t.Fatalf("GetAppSettings updated: %v", err)
	}
	if updated.DefaultDeliveryMode != DeliveryModeDirect ||
		updated.DefaultDeliveryBaseURL != "https://finrelay.example.com" ||
		updated.CatalogSort != CatalogSortReleaseDate ||
		updated.PlaybackHeartbeatSecond != 15 ||
		updated.PlaybackStopGraceSecond != 45 ||
		updated.LogLevel != "debug" {
		t.Fatalf("unexpected updated settings: %+v", updated)
	}

	if err := st.UpdateAppSettings(ctx, AppSettings{
		DefaultDeliveryMode:     DeliveryModeProxied,
		CatalogSort:             "random",
		PlaybackHeartbeatSecond: 10,
		PlaybackStopGraceSecond: 30,
	}); err == nil {
		t.Fatalf("expected validation error for invalid catalog_sort")
	}

	if err := st.UpdateAppSettings(ctx, AppSettings{
		DefaultDeliveryMode:     "invalid",
		PlaybackHeartbeatSecond: 10,
		PlaybackStopGraceSecond: 30,
	}); err == nil {
		t.Fatalf("expected validation error for invalid delivery mode")
	}
}
