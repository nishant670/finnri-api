-- Marking a refund received flipped refund_status and recorded nothing else.
-- Receiving it now writes an income entry for the money, links the two, notes
-- when it was settled, and keeps how a shared refund cut a split's shares so
-- an undo can put them back.
-- internal/database/schema.go applies the same statements on boot.
ALTER TABLE entries
    ADD COLUMN IF NOT EXISTS refund_resolved_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS refund_entry_id BIGINT,
    ADD COLUMN IF NOT EXISTS refund_of_entry_id BIGINT,
    ADD COLUMN IF NOT EXISTS refund_split JSONB;

-- Either side can be deleted on its own: the expense loses the link to money
-- that came back, or the refund entry loses the expense it refunded. The app
-- reopens the expense before deleting its refund entry.
ALTER TABLE entries DROP CONSTRAINT IF EXISTS fk_entries_refund_entry;
ALTER TABLE entries ADD CONSTRAINT fk_entries_refund_entry
    FOREIGN KEY (refund_entry_id) REFERENCES entries(id) ON DELETE SET NULL;
ALTER TABLE entries DROP CONSTRAINT IF EXISTS fk_entries_refund_of_entry;
ALTER TABLE entries ADD CONSTRAINT fk_entries_refund_of_entry
    FOREIGN KEY (refund_of_entry_id) REFERENCES entries(id) ON DELETE SET NULL;

CREATE INDEX IF NOT EXISTS idx_entries_refund_entry_id
    ON entries (refund_entry_id) WHERE refund_entry_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_entries_refund_of_entry_id
    ON entries (refund_of_entry_id) WHERE refund_of_entry_id IS NOT NULL;

-- Refunds already settled say when as best we know: the last time the row
-- changed.
UPDATE entries
    SET refund_resolved_at = updated_at
    WHERE refund_status IN ('received', 'written_off') AND refund_resolved_at IS NULL;
