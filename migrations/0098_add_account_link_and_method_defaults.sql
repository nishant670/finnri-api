-- Linked ways to pay, and one default per payment method.
--
-- Numbered 0098: 0092–0097 landed on testing first (savings goals, money check,
-- budget pledges, entries index, money write claims, product installs).
--
-- linked_account_id: the bank account a debit card or UPI account pays from.
-- Before this every account was its own pot. A user's ICICI bank account and
-- its debit card each carried the same balance and Money added them together
-- (device report, 2 Dec 2026). A linked account holds no balance of its own;
-- its entries keep its own id and the bank account's running balance counts
-- them (internal/http/account_link.go). Nothing is linked by this migration:
-- the user says which account a card or UPI pays from.
--
-- ON DELETE SET NULL: deleting the bank account leaves its debit card and UPI
-- standing alone rather than blocking the delete. The CHECK keeps the link to
-- the two types that can have one and off the account itself.
--
-- is_default is unchanged in shape but now means "default for its payment
-- method", so a default bank account and a default card can both be set. No
-- backfill: each user's single old default stays the default of its method.
--
-- internal/database/schema.go runs the same statements on every migrate.
ALTER TABLE accounts
    ADD COLUMN IF NOT EXISTS linked_account_id BIGINT;

CREATE INDEX IF NOT EXISTS idx_accounts_linked_account_id
    ON accounts (linked_account_id) WHERE linked_account_id IS NOT NULL;

ALTER TABLE accounts DROP CONSTRAINT IF EXISTS fk_accounts_linked_account;
ALTER TABLE accounts ADD CONSTRAINT fk_accounts_linked_account
    FOREIGN KEY (linked_account_id) REFERENCES accounts(id) ON DELETE SET NULL;

ALTER TABLE accounts DROP CONSTRAINT IF EXISTS accounts_linked_account_check;
ALTER TABLE accounts ADD CONSTRAINT accounts_linked_account_check
    CHECK (linked_account_id IS NULL
        OR (type IN ('debit_card', 'upi') AND linked_account_id <> id));
