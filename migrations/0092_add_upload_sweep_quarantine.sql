-- The upload sweep stops deleting outright. A file it would have removed is
-- moved to uploads/.trash and the row keeps trashed_at; the file is unlinked 30
-- days later, and a sweep that finds it named again in that time puts it back.
-- trashed_at is also what the cap on removals per 24 hours counts, so the cap
-- holds across restarts.
--
-- sweep_verdict is what the last sweep found for the file, in report mode too:
-- in_use, recent (unused but inside the grace period) or unused. The full list
-- a report run found can then be read from the table instead of the log:
--   SELECT name, user_id, size_bytes, created_at FROM uploads
--   WHERE sweep_verdict = 'unused' ORDER BY created_at;
--
-- AutoMigrate adds the same columns from models.Upload, and
-- internal/database/schema.go applies these statements on every deploy.
ALTER TABLE uploads ADD COLUMN IF NOT EXISTS trashed_at TIMESTAMPTZ;
ALTER TABLE uploads ADD COLUMN IF NOT EXISTS sweep_verdict VARCHAR(16) NOT NULL DEFAULT '';
ALTER TABLE uploads ADD COLUMN IF NOT EXISTS sweep_checked_at TIMESTAMPTZ;
