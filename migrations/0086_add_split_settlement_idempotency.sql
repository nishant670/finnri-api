-- "Paid" and "received" on a friend's EMI write a split settlement. A part
-- payment leaves the month open, so a send repeated because its answer was
-- lost would write a second payment. It carries the same Idempotency-Key and
-- gets the first row back, not a copy.
-- internal/database/schema.go applies the same statements on boot.
ALTER TABLE split_settlements
    ADD COLUMN IF NOT EXISTS idempotency_key VARCHAR(128);

CREATE UNIQUE INDEX IF NOT EXISTS idx_split_settlements_user_idempotency
    ON split_settlements (user_id, idempotency_key)
    WHERE idempotency_key IS NOT NULL;
