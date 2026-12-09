-- B5, splits as "get your money back": UPI IDs for paying back, private
-- share links to one friend's balance, and "I've paid" claims from them.
-- internal/database/schema.go applies the same statements on boot.
ALTER TABLE users ADD COLUMN IF NOT EXISTS upi_id VARCHAR(64) NOT NULL DEFAULT '';
ALTER TABLE split_friends ADD COLUMN IF NOT EXISTS upi_id VARCHAR(64) NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS split_share_links (
    id BIGSERIAL PRIMARY KEY,
    user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    friend_id BIGINT NOT NULL REFERENCES split_friends(id) ON DELETE CASCADE,
    token VARCHAR(64) NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL,
    revoked_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_split_share_links_token ON split_share_links (token);
CREATE INDEX IF NOT EXISTS idx_split_share_links_user_friend ON split_share_links (user_id, friend_id);

CREATE TABLE IF NOT EXISTS split_payment_claims (
    id BIGSERIAL PRIMARY KEY,
    user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    friend_id BIGINT NOT NULL REFERENCES split_friends(id) ON DELETE CASCADE,
    share_link_id BIGINT NOT NULL REFERENCES split_share_links(id) ON DELETE CASCADE,
    amount NUMERIC(19,2) NOT NULL,
    status VARCHAR(16) NOT NULL DEFAULT 'pending',
    settlement_id BIGINT,
    responded_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_split_payment_claims_user_status ON split_payment_claims (user_id, status);
CREATE UNIQUE INDEX IF NOT EXISTS idx_split_payment_claims_one_pending_friend
    ON split_payment_claims (user_id, friend_id) WHERE status = 'pending';

ALTER TABLE split_payment_claims DROP CONSTRAINT IF EXISTS split_payment_claims_status_check;
ALTER TABLE split_payment_claims ADD CONSTRAINT split_payment_claims_status_check
    CHECK (status IN ('pending', 'recorded', 'dismissed'));
ALTER TABLE split_payment_claims DROP CONSTRAINT IF EXISTS split_payment_claims_amount_check;
ALTER TABLE split_payment_claims ADD CONSTRAINT split_payment_claims_amount_check CHECK (amount > 0);
