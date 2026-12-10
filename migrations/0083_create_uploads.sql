-- One row per stored file: who uploaded it and how big it is. Used for the
-- per-account limit, to keep an unused file to its uploader, and to sweep files
-- nothing mentions; see internal/http/upload_records.go and upload_sweep.go.
--
-- AutoMigrate creates the table from models.Upload; this file documents it.
-- Files stored earlier are recorded by the server, not by this migration: the
-- migration step does not see the volume they are on.
CREATE TABLE IF NOT EXISTS uploads (
    name VARCHAR(64) PRIMARY KEY,
    user_id BIGINT,
    scope VARCHAR(16) NOT NULL DEFAULT '',
    size_bytes BIGINT NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL,
    referenced_at TIMESTAMPTZ,
    unreferenced_since TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_uploads_created_at ON uploads (created_at);
CREATE INDEX IF NOT EXISTS idx_uploads_user_created ON uploads (user_id, created_at);

-- For the LIKE '%name%' reference lookups.
CREATE EXTENSION IF NOT EXISTS pg_trgm;
CREATE INDEX IF NOT EXISTS idx_entries_attachment_trgm ON entries USING gin (attachment gin_trgm_ops);
CREATE INDEX IF NOT EXISTS idx_split_bills_attachment_trgm ON split_bills USING gin (attachment gin_trgm_ops);
CREATE INDEX IF NOT EXISTS idx_split_groups_photo_url_trgm ON split_groups USING gin (photo_url gin_trgm_ops);
CREATE INDEX IF NOT EXISTS idx_feedbacks_attachments_trgm ON feedbacks USING gin ((attachments::text) gin_trgm_ops);
