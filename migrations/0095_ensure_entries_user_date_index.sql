-- The pre-deploy binary replays this in internal/database/schema.go.
CREATE INDEX IF NOT EXISTS idx_entries_user_date ON entries (user_id, date DESC);
