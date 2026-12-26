CREATE TABLE user_sync_configs (
    user_id               TEXT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    provider              TEXT NOT NULL CHECK (provider IN ('nuvio')),
    enabled               INTEGER NOT NULL DEFAULT 0 CHECK (enabled IN (0, 1)),
    direction             TEXT NOT NULL DEFAULT 'nuvio_to_jellyfin'
                          CHECK (direction IN ('nuvio_to_jellyfin', 'jellyfin_to_nuvio', 'bidirectional')),
    api_base_url          TEXT NOT NULL DEFAULT 'https://api.nuvio.tv',
    anon_key_enc          TEXT,
    account_email         TEXT NOT NULL DEFAULT '',
    profile_index         INTEGER NOT NULL DEFAULT 1 CHECK (profile_index BETWEEN 1 AND 6),
    profile_name          TEXT NOT NULL DEFAULT '',
    access_token_enc      TEXT,
    refresh_token_enc     TEXT,
    token_expires_at      TEXT,
    auth_status           TEXT NOT NULL DEFAULT 'active' CHECK (auth_status IN ('active', 'expired', 'error')),
    poll_interval_seconds INTEGER NOT NULL DEFAULT 60 CHECK (poll_interval_seconds BETWEEN 30 AND 3600),
    last_sync_at          TEXT,
    last_sync_status      TEXT CHECK (last_sync_status IS NULL OR last_sync_status IN ('ok', 'partial', 'error')),
    last_sync_error       TEXT,
    last_pulled_count     INTEGER NOT NULL DEFAULT 0,
    last_pushed_count     INTEGER NOT NULL DEFAULT 0,
    last_skipped_count    INTEGER NOT NULL DEFAULT 0,
    created_at            TEXT NOT NULL,
    updated_at            TEXT NOT NULL
);

CREATE TABLE user_sync_state (
    user_id            TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    item_key           TEXT NOT NULL,
    jellyfin_item_id   TEXT NOT NULL DEFAULT '',
    played             INTEGER NOT NULL DEFAULT 0 CHECK (played IN (0, 1)),
    position_ms        INTEGER NOT NULL DEFAULT 0,
    duration_ms        INTEGER NOT NULL DEFAULT 0,
    last_source        TEXT NOT NULL CHECK (last_source IN ('nuvio', 'jellyfin', 'baseline')),
    last_updated_ms    INTEGER NOT NULL DEFAULT 0,
    nuvio_progress_key TEXT NOT NULL DEFAULT '',
    updated_at         TEXT NOT NULL,
    PRIMARY KEY (user_id, item_key)
);

CREATE INDEX idx_user_sync_state_user_id ON user_sync_state(user_id);
