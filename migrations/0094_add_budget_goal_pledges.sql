-- Goal pledges (B4b). "Pledge ₹X a month" turns a category budget into a
-- pledge for a savings goal: the budget's limit is the category's usual
-- (pledge_baseline, the median of three closed months) less the pledge.
-- Deleting the goal keeps the budget and only clears the link.
-- pledged_at is when the pledge was made, so money it frees is only counted
-- from that month on.
-- internal/database/schema.go applies the same statements on boot.
ALTER TABLE budgets ADD COLUMN IF NOT EXISTS goal_id BIGINT;
ALTER TABLE budgets ADD COLUMN IF NOT EXISTS pledge_amount NUMERIC(19,2);
ALTER TABLE budgets ADD COLUMN IF NOT EXISTS pledge_baseline NUMERIC(19,2);
ALTER TABLE budgets ADD COLUMN IF NOT EXISTS pledged_at TIMESTAMPTZ;
CREATE INDEX IF NOT EXISTS idx_budgets_goal_id ON budgets (goal_id) WHERE goal_id IS NOT NULL;
ALTER TABLE budgets DROP CONSTRAINT IF EXISTS fk_budgets_goal;
ALTER TABLE budgets ADD CONSTRAINT fk_budgets_goal
	FOREIGN KEY (goal_id) REFERENCES goals(id) ON DELETE SET NULL;
ALTER TABLE budgets DROP CONSTRAINT IF EXISTS budgets_pledge_amount_check;
ALTER TABLE budgets ADD CONSTRAINT budgets_pledge_amount_check
	CHECK (pledge_amount IS NULL OR pledge_amount > 0);
ALTER TABLE budgets DROP CONSTRAINT IF EXISTS budgets_pledge_baseline_check;
ALTER TABLE budgets ADD CONSTRAINT budgets_pledge_baseline_check
	CHECK (pledge_baseline IS NULL OR pledge_baseline > 0);
