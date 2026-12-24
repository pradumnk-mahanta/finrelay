ALTER TABLE users ADD COLUMN direct_manifest_token_enc TEXT;
ALTER TABLE users ADD COLUMN direct_manifest_token_hash TEXT;

CREATE UNIQUE INDEX idx_users_direct_manifest_token_hash
    ON users (direct_manifest_token_hash)
    WHERE direct_manifest_token_hash IS NOT NULL;
