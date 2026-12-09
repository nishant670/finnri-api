-- B3, the first-week ritual: one row per user per step (day1, day3, day7),
-- the claim on its push; and the Profile switch that turns it off.
-- internal/database/schema.go applies the same statements on boot.
ALTER TABLE users ADD COLUMN IF NOT EXISTS first_week_off BOOLEAN NOT NULL DEFAULT FALSE;

CREATE TABLE IF NOT EXISTS first_week_steps (
    id BIGSERIAL PRIMARY KEY,
    user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    step VARCHAR(8) NOT NULL,
    kind VARCHAR(16) NOT NULL DEFAULT '',
    title TEXT NOT NULL DEFAULT '',
    body TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_first_week_steps_user_step ON first_week_steps (user_id, step);

ALTER TABLE first_week_steps DROP CONSTRAINT IF EXISTS first_week_steps_step_check;
ALTER TABLE first_week_steps ADD CONSTRAINT first_week_steps_step_check
    CHECK (step IN ('day1', 'day3', 'day7'));
