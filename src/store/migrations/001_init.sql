CREATE TABLE admin_accounts (
    id TEXT PRIMARY KEY,
    username TEXT NOT NULL UNIQUE,
    password_hash TEXT NOT NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE TABLE admin_sessions (
    token_hash TEXT PRIMARY KEY,
    admin_id TEXT NOT NULL REFERENCES admin_accounts(id) ON DELETE CASCADE,
    expires_at TEXT NOT NULL,
    created_at TEXT NOT NULL
);

CREATE INDEX idx_admin_sessions_admin_id ON admin_sessions (admin_id);
CREATE INDEX idx_admin_sessions_expires_at ON admin_sessions (expires_at);

CREATE TABLE jellyfin_servers (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    internal_url TEXT NOT NULL,
    public_url TEXT,
    is_default INTEGER NOT NULL DEFAULT 0 CHECK (is_default IN (0, 1)),
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE UNIQUE INDEX idx_jellyfin_servers_single_default
    ON jellyfin_servers (is_default)
    WHERE is_default = 1;

CREATE TABLE users (
    id TEXT PRIMARY KEY,
    server_id TEXT NOT NULL REFERENCES jellyfin_servers(id) ON DELETE RESTRICT,
    display_name TEXT NOT NULL,
    jellyfin_username TEXT NOT NULL,
    jellyfin_user_id TEXT NOT NULL,
    jellyfin_access_token_enc TEXT NOT NULL,
    jellyfin_device_id TEXT NOT NULL UNIQUE,
    auth_status TEXT NOT NULL DEFAULT 'active' CHECK (auth_status IN ('active', 'expired', 'error')),
    manifest_token_enc TEXT NOT NULL,
    manifest_token_hash TEXT NOT NULL UNIQUE,
    delivery_mode TEXT NOT NULL DEFAULT 'proxied' CHECK (delivery_mode IN ('proxied', 'direct')),
    delivery_base_url_override TEXT,
    direct_jellyfin_url_override TEXT,
    show_catalog INTEGER NOT NULL DEFAULT 1 CHECK (show_catalog IN (0, 1)),
    enable_search INTEGER NOT NULL DEFAULT 1 CHECK (enable_search IN (0, 1)),
    enable_subtitles INTEGER NOT NULL DEFAULT 1 CHECK (enable_subtitles IN (0, 1)),
    allowed_library_ids TEXT NOT NULL DEFAULT '[]',
    stream_name_prefix TEXT,
    enabled INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
    last_seen_at TEXT,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE INDEX idx_users_server_id ON users (server_id);

CREATE TABLE app_settings (
    key TEXT PRIMARY KEY,
    value TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

INSERT OR IGNORE INTO app_settings (key, value, updated_at) VALUES
    ('default_delivery_mode', 'proxied', strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    ('default_delivery_base_url', '', strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    ('playback_heartbeat_seconds', '10', strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    ('playback_stop_grace_seconds', '30', strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    ('log_level', 'info', strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
