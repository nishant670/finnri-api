-- Savings goals (B2). A goal is a target the user saves towards; progress is
-- money they log as set aside (entries with purpose_type 'savings' and the
-- goal) and instalments of an investment linked to it.
-- internal/database/schema.go applies the same statements on boot.
CREATE TABLE IF NOT EXISTS goals (
	id BIGSERIAL PRIMARY KEY,
	user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	name VARCHAR(60) NOT NULL,
	emoji VARCHAR(16) NOT NULL DEFAULT '',
	kind VARCHAR(16) NOT NULL DEFAULT 'other',
	target_amount NUMERIC(19,2) NOT NULL,
	target_date DATE,
	monthly_amount NUMERIC(19,2),
	starting_amount NUMERIC(19,2) NOT NULL DEFAULT 0,
	status VARCHAR(16) NOT NULL DEFAULT 'active',
	pinned BOOLEAN NOT NULL DEFAULT FALSE,
	achieved_at TIMESTAMPTZ,
	created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_goals_user_id ON goals (user_id);
CREATE UNIQUE INDEX IF NOT EXISTS idx_goals_one_pinned_per_user ON goals (user_id) WHERE pinned;
ALTER TABLE goals DROP CONSTRAINT IF EXISTS goals_kind_check;
ALTER TABLE goals ADD CONSTRAINT goals_kind_check
	CHECK (kind IN ('trip', 'emergency', 'gadget', 'vehicle', 'home', 'education', 'wedding', 'other'));
ALTER TABLE goals DROP CONSTRAINT IF EXISTS goals_status_check;
ALTER TABLE goals ADD CONSTRAINT goals_status_check
	CHECK (status IN ('active', 'paused', 'achieved', 'archived'));
ALTER TABLE goals DROP CONSTRAINT IF EXISTS goals_amounts_check;
ALTER TABLE goals ADD CONSTRAINT goals_amounts_check
	CHECK (target_amount > 0 AND starting_amount >= 0 AND (monthly_amount IS NULL OR monthly_amount > 0));
ALTER TABLE goals DROP CONSTRAINT IF EXISTS goals_plan_check;
ALTER TABLE goals ADD CONSTRAINT goals_plan_check
	CHECK (target_date IS NOT NULL OR monthly_amount IS NOT NULL);

ALTER TABLE entries ADD COLUMN IF NOT EXISTS goal_id BIGINT;
CREATE INDEX IF NOT EXISTS idx_entries_goal_id ON entries (goal_id) WHERE goal_id IS NOT NULL;
ALTER TABLE entries DROP CONSTRAINT IF EXISTS fk_entries_goal;
ALTER TABLE entries ADD CONSTRAINT fk_entries_goal
	FOREIGN KEY (goal_id) REFERENCES goals(id) ON DELETE SET NULL;

ALTER TABLE subscriptions ADD COLUMN IF NOT EXISTS goal_id BIGINT;
CREATE INDEX IF NOT EXISTS idx_subscriptions_goal_id ON subscriptions (goal_id) WHERE goal_id IS NOT NULL;
ALTER TABLE subscriptions DROP CONSTRAINT IF EXISTS fk_subscriptions_goal;
ALTER TABLE subscriptions ADD CONSTRAINT fk_subscriptions_goal
	FOREIGN KEY (goal_id) REFERENCES goals(id) ON DELETE SET NULL;
