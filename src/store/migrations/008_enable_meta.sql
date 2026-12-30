ALTER TABLE users
    ADD COLUMN enable_meta INTEGER NOT NULL DEFAULT 1 CHECK (enable_meta IN (0, 1));
