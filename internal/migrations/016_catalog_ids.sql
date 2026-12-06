-- +goose Up
-- Language-independent catalogue identifiers used to match Arcod (Qobuz)
-- releases across scripts (ADR-0008). Nullable and filled lazily by the
-- downloader from the entity's provider, so existing rows need no backfill.
ALTER TABLE albums ADD COLUMN upc TEXT;
ALTER TABLE tracks ADD COLUMN isrc TEXT;

-- +goose Down
ALTER TABLE tracks DROP COLUMN isrc;
ALTER TABLE albums DROP COLUMN upc;
