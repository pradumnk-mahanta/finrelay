CREATE TABLE seerr_servers (
    id                   TEXT PRIMARY KEY,
    jellyfin_server_id   TEXT NOT NULL UNIQUE REFERENCES jellyfin_servers(id) ON DELETE CASCADE,
    name                 TEXT NOT NULL DEFAULT 'Seerr',
    url                  TEXT NOT NULL,
    api_key_enc          TEXT NOT NULL,
    tmdb_api_key_enc     TEXT,
    enabled              INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
    action_mode          TEXT NOT NULL DEFAULT 'mp4_action'
                         CHECK (action_mode IN ('mp4_action', 'external_url')),
    tv_request_scope     TEXT NOT NULL DEFAULT 'season'
                         CHECK (tv_request_scope IN ('season', 'all')),
    request_4k           INTEGER NOT NULL DEFAULT 0 CHECK (request_4k IN (0, 1)),
    show_existing_status INTEGER NOT NULL DEFAULT 1 CHECK (show_existing_status IN (0, 1)),
    rate_limit_per_hour  INTEGER NOT NULL DEFAULT 10 CHECK (rate_limit_per_hour BETWEEN 1 AND 120),
    created_at           TEXT NOT NULL,
    updated_at           TEXT NOT NULL
);

ALTER TABLE users ADD COLUMN seerr_enabled INTEGER NOT NULL DEFAULT 0 CHECK (seerr_enabled IN (0, 1));
ALTER TABLE users ADD COLUMN seerr_user_id INTEGER;
