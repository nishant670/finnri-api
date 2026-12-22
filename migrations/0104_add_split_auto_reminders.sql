-- SPL-AUTOREMIND: friendly, automatic reminders for money a friend owes on
-- splits. After a balance of ₹100+ has waited 7, 14 and 28 days, Finnri
-- reminds a friend who is on Finnri, or nudges the owner to send one to a
-- friend who is not. Then it stops for that balance.
--
-- split_reminder_cycles: one per (owner, friend) while ₹100+ is owed; deleted
--   (with its sends) when the balance drops under ₹100.
-- split_reminder_sends: one per stage of a cycle, under a unique index, so the
--   job sends each stage once however often it runs. A stage that came due
--   while it couldn't go out is recorded as 'skipped' (never sent later).
-- split_reminder_optouts: a friend saying "don't remind me about money I owe
--   this person". The owner is not told.
-- split_friends.auto_remind_off: the owner turning reminders off for a friend.
--
-- Numbered 0104: 0103 is the highest on testing/receipts-and-statements.
-- internal/database/schema.go runs the same statements on every deploy.
ALTER TABLE split_friends ADD COLUMN IF NOT EXISTS auto_remind_off BOOLEAN NOT NULL DEFAULT FALSE;

CREATE TABLE IF NOT EXISTS split_reminder_cycles (
	id BIGSERIAL PRIMARY KEY,
	user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	friend_id BIGINT NOT NULL REFERENCES split_friends(id) ON DELETE CASCADE,
	owed_since DATE NOT NULL,
	manual_reminded_at TIMESTAMPTZ,
	created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_split_reminder_cycle_pair
	ON split_reminder_cycles (user_id, friend_id);

CREATE TABLE IF NOT EXISTS split_reminder_sends (
	id BIGSERIAL PRIMARY KEY,
	cycle_id BIGINT NOT NULL REFERENCES split_reminder_cycles(id) ON DELETE CASCADE,
	stage VARCHAR(16) NOT NULL,
	channel VARCHAR(16) NOT NULL,
	notification_id BIGINT REFERENCES notifications(id) ON DELETE SET NULL,
	created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_split_reminder_send_once
	ON split_reminder_sends (cycle_id, stage);
CREATE INDEX IF NOT EXISTS idx_split_reminder_sends_notification
	ON split_reminder_sends (notification_id);
ALTER TABLE split_reminder_sends DROP CONSTRAINT IF EXISTS split_reminder_sends_stage_check;
ALTER TABLE split_reminder_sends ADD CONSTRAINT split_reminder_sends_stage_check
	CHECK (stage IN ('day_7', 'day_14', 'day_28'));
ALTER TABLE split_reminder_sends DROP CONSTRAINT IF EXISTS split_reminder_sends_channel_check;
ALTER TABLE split_reminder_sends ADD CONSTRAINT split_reminder_sends_channel_check
	CHECK (channel IN ('friend', 'owner', 'manual', 'skipped'));

CREATE TABLE IF NOT EXISTS split_reminder_optouts (
	id BIGSERIAL PRIMARY KEY,
	user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	from_user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_split_reminder_optout_pair
	ON split_reminder_optouts (user_id, from_user_id);
