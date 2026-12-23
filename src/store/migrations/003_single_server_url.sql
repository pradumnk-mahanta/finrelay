ALTER TABLE jellyfin_servers RENAME COLUMN internal_url TO url;
ALTER TABLE jellyfin_servers DROP COLUMN public_url;
