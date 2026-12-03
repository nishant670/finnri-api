-- Friend's EMI: a friend pays back an EMI that runs on the user's card.
--
-- emi_plan_payers    who pays a plan back, on what terms, and whether they
--                    agreed. One per plan.
-- emi_payer_dues     the friend's month-by-month schedule. A row exists from
--                    the day the payer is added; split_bill_id is filled when
--                    the card bills that instalment and the amount becomes
--                    money the friend owes in the plan's split group.
-- emi_payer_reminders one row per reminder stage per due. The unique index is
--                    what makes the minute ticker safe to re-run, like
--                    0053's annual-fee reminder.
--
-- 0083 is taken by the unmerged uploads branch (fix/uploads-quota-sweep-0083).
-- internal/database/schema.go applies the same statements on boot.
CREATE TABLE IF NOT EXISTS emi_plan_payers (
    id BIGSERIAL PRIMARY KEY,
    plan_id BIGINT NOT NULL REFERENCES card_emi_plans(id) ON DELETE CASCADE,
    user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    friend_id BIGINT NOT NULL REFERENCES split_friends(id) ON DELETE CASCADE,
    group_id BIGINT NOT NULL REFERENCES split_groups(id) ON DELETE CASCADE,
    counterparty_user_id BIGINT REFERENCES users(id) ON DELETE SET NULL,
    monthly_amount NUMERIC(19,2) NOT NULL,
    first_month_extra NUMERIC(19,2) NOT NULL DEFAULT 0,
    pay_by_day INTEGER NOT NULL,
    status VARCHAR(16) NOT NULL DEFAULT 'pending',
    requested_at TIMESTAMPTZ,
    request_reminded_at TIMESTAMPTZ,
    responded_at TIMESTAMPTZ,
    reminders_muted BOOLEAN NOT NULL DEFAULT FALSE,
    last_viewed_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_emi_plan_payers_plan
    ON emi_plan_payers (plan_id);
CREATE INDEX IF NOT EXISTS idx_emi_plan_payers_user
    ON emi_plan_payers (user_id);
CREATE INDEX IF NOT EXISTS idx_emi_plan_payers_counterparty
    ON emi_plan_payers (counterparty_user_id);
CREATE INDEX IF NOT EXISTS idx_emi_plan_payers_group
    ON emi_plan_payers (group_id);
CREATE INDEX IF NOT EXISTS idx_emi_plan_payers_friend
    ON emi_plan_payers (friend_id);

ALTER TABLE emi_plan_payers DROP CONSTRAINT IF EXISTS emi_plan_payers_status_check;
ALTER TABLE emi_plan_payers ADD CONSTRAINT emi_plan_payers_status_check
    CHECK (status IN ('pending', 'accepted', 'declined', 'stopped', 'ended'));
ALTER TABLE emi_plan_payers DROP CONSTRAINT IF EXISTS emi_plan_payers_terms_check;
ALTER TABLE emi_plan_payers ADD CONSTRAINT emi_plan_payers_terms_check
    CHECK (monthly_amount > 0 AND first_month_extra >= 0 AND pay_by_day BETWEEN 1 AND 31);

CREATE TABLE IF NOT EXISTS emi_payer_dues (
    id BIGSERIAL PRIMARY KEY,
    payer_id BIGINT NOT NULL REFERENCES emi_plan_payers(id) ON DELETE CASCADE,
    installment_id BIGINT NOT NULL REFERENCES card_emi_installments(id) ON DELETE CASCADE,
    seq INTEGER NOT NULL,
    pay_by DATE NOT NULL,
    amount NUMERIC(19,2) NOT NULL,
    split_bill_id BIGINT REFERENCES split_bills(id) ON DELETE SET NULL,
    nudged_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_emi_payer_dues_installment
    ON emi_payer_dues (installment_id);
CREATE INDEX IF NOT EXISTS idx_emi_payer_dues_payer
    ON emi_payer_dues (payer_id, seq);
CREATE INDEX IF NOT EXISTS idx_emi_payer_dues_bill
    ON emi_payer_dues (split_bill_id);

ALTER TABLE emi_payer_dues DROP CONSTRAINT IF EXISTS emi_payer_dues_amount_check;
ALTER TABLE emi_payer_dues ADD CONSTRAINT emi_payer_dues_amount_check
    CHECK (amount > 0);

CREATE TABLE IF NOT EXISTS emi_payer_reminders (
    id BIGSERIAL PRIMARY KEY,
    due_id BIGINT NOT NULL REFERENCES emi_payer_dues(id) ON DELETE CASCADE,
    stage VARCHAR(24) NOT NULL,
    notification_id BIGINT REFERENCES notifications(id) ON DELETE SET NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_emi_payer_reminder_once
    ON emi_payer_reminders (due_id, stage);
CREATE INDEX IF NOT EXISTS idx_emi_payer_reminders_notification
    ON emi_payer_reminders (notification_id);

ALTER TABLE emi_payer_reminders DROP CONSTRAINT IF EXISTS emi_payer_reminders_stage_check;
ALTER TABLE emi_payer_reminders ADD CONSTRAINT emi_payer_reminders_stage_check
    CHECK (stage IN ('due_soon', 'due', 'overdue_1', 'overdue_2', 'overdue_3', 'overdue_4', 'overdue_5', 'nudge_suggested'));
