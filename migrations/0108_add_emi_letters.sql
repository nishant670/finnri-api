-- An EMI created from the bank's own letter.
--
-- card_emi_installments.charges_part: GST on the month's interest, and on the
--   first month the processing fee with its GST. Included in amount. It never
--   releases limit: only principal_part does.
-- card_emi_plans.letter_files: the letter itself, kept for the owner's record.
-- emi_plan_payers.follow_card: the friend pays what the card bills each month,
--   rather than the same amount every month.
--
-- internal/database/schema.go runs the same statements on every deploy.
ALTER TABLE card_emi_installments
	ADD COLUMN IF NOT EXISTS charges_part NUMERIC(19,2) NOT NULL DEFAULT 0;
ALTER TABLE card_emi_plans
	ADD COLUMN IF NOT EXISTS letter_files JSONB NOT NULL DEFAULT '[]'::jsonb;
ALTER TABLE emi_plan_payers
	ADD COLUMN IF NOT EXISTS follow_card BOOLEAN NOT NULL DEFAULT FALSE;
CREATE INDEX IF NOT EXISTS idx_card_emi_plans_letter_files_trgm
	ON card_emi_plans USING gin ((letter_files::text) gin_trgm_ops);
