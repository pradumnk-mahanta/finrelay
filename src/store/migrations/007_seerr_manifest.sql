ALTER TABLE users ADD COLUMN seerr_separate_manifest INTEGER NOT NULL DEFAULT 0 CHECK (seerr_separate_manifest IN (0, 1));
ALTER TABLE users ADD COLUMN seerr_manifest_token_enc TEXT;
ALTER TABLE users ADD COLUMN seerr_manifest_token_hash TEXT;

CREATE UNIQUE INDEX idx_users_seerr_manifest_token_hash
    ON users (seerr_manifest_token_hash)
    WHERE seerr_manifest_token_hash IS NOT NULL;
