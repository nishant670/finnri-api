-- Transfers between the user's own accounts (Money tab audit A3, decision 6).
--
-- Numbered 0099: 0098 is the account-link migration on the branch this one
-- is stacked on (finnri-api#154).
--
-- A transfer lowers one account's balance and raises another's by the same
-- amount. It is its own table, not an entry, so no spending or income total
-- can ever count it, and app builds that predate it never receive one.
-- Only account balances read it (internal/http/transfers.go).
--
-- Deleting the user cascades. The account keys are ON DELETE RESTRICT: the API
-- refuses to delete an account that has transfers (as it does one with
-- entries), and the key makes that hold even for a transfer saved between the
-- check and the delete. Account deletion for a whole user deletes transfers
-- first (deleteUserData).
--
-- internal/database/schema.go runs the same statements on every migrate.
CREATE TABLE IF NOT EXISTS transfers (
    id BIGSERIAL PRIMARY KEY,
    user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    from_account_id BIGINT NOT NULL,
    to_account_id BIGINT NOT NULL,
    amount NUMERIC(19,2) NOT NULL,
    date DATE NOT NULL,
    note VARCHAR(200) NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_transfers_user_date ON transfers (user_id, date DESC);
CREATE INDEX IF NOT EXISTS idx_transfers_from_account_id ON transfers (from_account_id);
CREATE INDEX IF NOT EXISTS idx_transfers_to_account_id ON transfers (to_account_id);
ALTER TABLE transfers DROP CONSTRAINT IF EXISTS fk_transfers_from_account;
ALTER TABLE transfers ADD CONSTRAINT fk_transfers_from_account
    FOREIGN KEY (from_account_id) REFERENCES accounts(id) ON DELETE RESTRICT;
ALTER TABLE transfers DROP CONSTRAINT IF EXISTS fk_transfers_to_account;
ALTER TABLE transfers ADD CONSTRAINT fk_transfers_to_account
    FOREIGN KEY (to_account_id) REFERENCES accounts(id) ON DELETE RESTRICT;
ALTER TABLE transfers DROP CONSTRAINT IF EXISTS transfers_amount_check;
ALTER TABLE transfers ADD CONSTRAINT transfers_amount_check CHECK (amount > 0);
ALTER TABLE transfers DROP CONSTRAINT IF EXISTS transfers_ends_check;
ALTER TABLE transfers ADD CONSTRAINT transfers_ends_check CHECK (from_account_id <> to_account_id);
