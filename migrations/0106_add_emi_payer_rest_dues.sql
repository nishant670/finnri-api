-- Friend's EMI, closing the card plan early (decision D6 in
-- docs/friend-emi/PLAN_2026-12-02.md).
--
-- Closing the plan deletes its instalments still to come, and a friend's month
-- used to go with its instalment. The owner now chooses: keep the friend's
-- monthly schedule, or ask for the rest at once. Either way the month has to
-- stand without an instalment.
--
-- emi_payer_dues.installment_id: null once the card no longer bills the month.
-- emi_payer_dues.bill_on: for such a month, the day it becomes money owed.
-- emi_payer_dues.last_seq: "ask for the rest" is one amount covering months
--   seq to last_seq. Null for an ordinary month.
--
-- Numbered 0106: 0105 is taken by the split invite expiry (finnri-api#191).
-- internal/database/schema.go runs the same statements on every deploy.
ALTER TABLE emi_payer_dues ALTER COLUMN installment_id DROP NOT NULL;
ALTER TABLE emi_payer_dues ADD COLUMN IF NOT EXISTS bill_on DATE;
ALTER TABLE emi_payer_dues ADD COLUMN IF NOT EXISTS last_seq INTEGER;
