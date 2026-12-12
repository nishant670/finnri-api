-- Investment and loan fields (Money tab audit I1, I2, N1).
--
-- Numbered 0100: 0098 is the account-link migration on the branch this one is
-- stacked on (finnri-api#154) and 0099 is transfers (finnri-api#165).
--
-- Investments: invested_before (+ invested_before_on) is what went in before
-- Finnri tracked it; "invested so far" becomes that plus the payments
-- confirmed since, instead of amount × scheduled dates. expected_return_pct
-- feeds an estimate the app labels as one; null means not given.
-- invest_until is the last month the user means to pay in ('' = no end).
--
-- Loans: outstanding_amount (+ outstanding_on) is what the lender's app shows
-- as left to repay. outstanding_paid_base remembers instalments_paid at that
-- moment; every EMI counted after it comes off the figure.
--
-- unlogged_paid / unlogged_payments: investment payments marked paid without being written to the
-- transactions. They count towards "invested so far" like logged ones.
--
-- No backfill. internal/database/schema.go runs the same statements on boot.
ALTER TABLE subscriptions ADD COLUMN IF NOT EXISTS invested_before NUMERIC(19,2) NOT NULL DEFAULT 0;
ALTER TABLE subscriptions ADD COLUMN IF NOT EXISTS invested_before_on VARCHAR(10) NOT NULL DEFAULT '';
ALTER TABLE subscriptions ADD COLUMN IF NOT EXISTS expected_return_pct DOUBLE PRECISION;
ALTER TABLE subscriptions ADD COLUMN IF NOT EXISTS invest_until VARCHAR(10) NOT NULL DEFAULT '';
ALTER TABLE subscriptions ADD COLUMN IF NOT EXISTS outstanding_amount NUMERIC(19,2);
ALTER TABLE subscriptions ADD COLUMN IF NOT EXISTS outstanding_on VARCHAR(10) NOT NULL DEFAULT '';
ALTER TABLE subscriptions ADD COLUMN IF NOT EXISTS outstanding_paid_base INTEGER NOT NULL DEFAULT 0;
ALTER TABLE subscriptions ADD COLUMN IF NOT EXISTS unlogged_paid NUMERIC(19,2) NOT NULL DEFAULT 0;
ALTER TABLE subscriptions ADD COLUMN IF NOT EXISTS unlogged_payments INTEGER NOT NULL DEFAULT 0;
ALTER TABLE subscriptions DROP CONSTRAINT IF EXISTS subscriptions_invested_before_check;
ALTER TABLE subscriptions ADD CONSTRAINT subscriptions_invested_before_check CHECK (invested_before >= 0);
ALTER TABLE subscriptions DROP CONSTRAINT IF EXISTS subscriptions_expected_return_check;
ALTER TABLE subscriptions ADD CONSTRAINT subscriptions_expected_return_check
    CHECK (expected_return_pct IS NULL OR (expected_return_pct >= 0 AND expected_return_pct <= 50));
ALTER TABLE subscriptions DROP CONSTRAINT IF EXISTS subscriptions_outstanding_amount_check;
ALTER TABLE subscriptions ADD CONSTRAINT subscriptions_outstanding_amount_check
    CHECK (outstanding_amount IS NULL OR outstanding_amount >= 0);
