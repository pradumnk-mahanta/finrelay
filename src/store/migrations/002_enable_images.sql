ALTER TABLE users
    ADD COLUMN enable_images INTEGER NOT NULL DEFAULT 1 CHECK (enable_images IN (0, 1));
