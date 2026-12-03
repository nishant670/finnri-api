-- People can ask the team for free AI credits (how many, and why). An admin
-- gifts them or declines with a fixed reply. One pending request per person.
-- 0083 is taken by the unmerged uploads branch (fix/uploads-quota-sweep-0083).
-- internal/database/schema.go applies the same statements on boot.
CREATE TABLE IF NOT EXISTS credit_requests (
    id BIGSERIAL PRIMARY KEY,
    user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    credits INTEGER NOT NULL,
    reason TEXT NOT NULL,
    status VARCHAR(16) NOT NULL DEFAULT 'pending',
    credits_granted INTEGER NOT NULL DEFAULT 0,
    reply TEXT NOT NULL DEFAULT '',
    grant_expires_at TIMESTAMPTZ,
    decided_by_admin_id BIGINT,
    decided_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_credit_requests_user_created
    ON credit_requests (user_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_credit_requests_status_created
    ON credit_requests (status, created_at DESC);
CREATE UNIQUE INDEX IF NOT EXISTS idx_credit_requests_one_pending
    ON credit_requests (user_id) WHERE status = 'pending';

ALTER TABLE credit_requests DROP CONSTRAINT IF EXISTS credit_requests_status_check;
ALTER TABLE credit_requests ADD CONSTRAINT credit_requests_status_check
    CHECK (status IN ('pending', 'approved', 'declined', 'cancelled'));
ALTER TABLE credit_requests DROP CONSTRAINT IF EXISTS credit_requests_credits_check;
ALTER TABLE credit_requests ADD CONSTRAINT credit_requests_credits_check
    CHECK (credits > 0 AND credits_granted >= 0);
