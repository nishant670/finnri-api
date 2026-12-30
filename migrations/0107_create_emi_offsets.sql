-- EMIs both ways: two friends each pay an EMI on the other's card, and each
-- month the smaller amount is set against the bigger one, so only the
-- difference is due (docs/friend-emi/PLAN_ADJUST_BOTH_WAYS_2026-12-26.md).
--
-- emi_offset_agreements: the two people, who asked, and whether it is on. The
--   lower user id always comes first, so a pair has one row.
-- emi_offsets: one adjustment between one month of each person's EMI.
-- split_settlements.emi_offset_id: marks the two payment records an adjustment
--   writes, one in each EMI's group. No money moved for these.
--
-- internal/database/schema.go runs the same statements on every deploy.
CREATE TABLE IF NOT EXISTS emi_offset_agreements (
	id BIGSERIAL PRIMARY KEY,
	low_user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	high_user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	requested_by BIGINT NOT NULL,
	status VARCHAR(16) NOT NULL DEFAULT 'pending',
	requested_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	responded_at TIMESTAMPTZ,
	ended_at TIMESTAMPTZ,
	created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_emi_offset_agreements_pair
	ON emi_offset_agreements (low_user_id, high_user_id);
CREATE INDEX IF NOT EXISTS idx_emi_offset_agreements_high_user
	ON emi_offset_agreements (high_user_id);
ALTER TABLE emi_offset_agreements
	DROP CONSTRAINT IF EXISTS emi_offset_agreements_status_check;
ALTER TABLE emi_offset_agreements
	ADD CONSTRAINT emi_offset_agreements_status_check
	CHECK (status IN ('pending', 'accepted', 'declined', 'ended'));
ALTER TABLE emi_offset_agreements
	DROP CONSTRAINT IF EXISTS emi_offset_agreements_pair_check;
ALTER TABLE emi_offset_agreements
	ADD CONSTRAINT emi_offset_agreements_pair_check
	CHECK (low_user_id < high_user_id AND requested_by IN (low_user_id, high_user_id));
CREATE TABLE IF NOT EXISTS emi_offsets (
	id BIGSERIAL PRIMARY KEY,
	agreement_id BIGINT NOT NULL REFERENCES emi_offset_agreements(id) ON DELETE CASCADE,
	low_due_id BIGINT REFERENCES emi_payer_dues(id) ON DELETE SET NULL,
	high_due_id BIGINT REFERENCES emi_payer_dues(id) ON DELETE SET NULL,
	low_title VARCHAR(120) NOT NULL DEFAULT '',
	high_title VARCHAR(120) NOT NULL DEFAULT '',
	amount NUMERIC(19,2) NOT NULL,
	undone_at TIMESTAMPTZ,
	undone_by BIGINT REFERENCES users(id) ON DELETE SET NULL,
	created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_emi_offsets_dues
	ON emi_offsets (low_due_id, high_due_id);
CREATE INDEX IF NOT EXISTS idx_emi_offsets_high_due
	ON emi_offsets (high_due_id);
CREATE INDEX IF NOT EXISTS idx_emi_offsets_agreement
	ON emi_offsets (agreement_id);
ALTER TABLE emi_offsets
	DROP CONSTRAINT IF EXISTS emi_offsets_amount_check;
ALTER TABLE emi_offsets
	ADD CONSTRAINT emi_offsets_amount_check CHECK (amount > 0);
ALTER TABLE split_settlements ADD COLUMN IF NOT EXISTS emi_offset_id BIGINT;
ALTER TABLE split_settlements
	DROP CONSTRAINT IF EXISTS split_settlements_emi_offset_fkey;
ALTER TABLE split_settlements
	ADD CONSTRAINT split_settlements_emi_offset_fkey
	FOREIGN KEY (emi_offset_id) REFERENCES emi_offsets(id) ON DELETE SET NULL;
CREATE INDEX IF NOT EXISTS idx_split_settlements_emi_offset
	ON split_settlements (emi_offset_id) WHERE emi_offset_id IS NOT NULL;
