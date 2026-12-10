-- Money check (B4a). What the user said about a finding: fixed, dismissed
-- ("Both are real", "Not this month") or snoozed until a day. One row per
-- user and finding key; a new problem gets a new key, so it comes back.
-- month and finding keep the finding as it was when decided, so the "Done
-- this month" list still shows it after the fix made it go away.
-- internal/database/schema.go applies the same statements on boot.
CREATE TABLE IF NOT EXISTS money_check_decisions (
	id BIGSERIAL PRIMARY KEY,
	user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	finding_key VARCHAR(255) NOT NULL,
	decision VARCHAR(16) NOT NULL,
	snooze_until DATE,
	month VARCHAR(7) NOT NULL DEFAULT '',
	finding JSONB,
	decided_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_money_check_decisions_user_key
	ON money_check_decisions (user_id, finding_key);
ALTER TABLE money_check_decisions DROP CONSTRAINT IF EXISTS money_check_decisions_decision_check;
ALTER TABLE money_check_decisions ADD CONSTRAINT money_check_decisions_decision_check
	CHECK (decision IN ('dismissed', 'fixed', 'snoozed'));
ALTER TABLE money_check_decisions DROP CONSTRAINT IF EXISTS money_check_decisions_snooze_check;
ALTER TABLE money_check_decisions ADD CONSTRAINT money_check_decisions_snooze_check
	CHECK (decision <> 'snoozed' OR snooze_until IS NOT NULL);
