-- Entries the server wrote onto an account without a payment mode get the
-- mode that account implies.
--
-- Card EMI instalments, statement-import lines, a statement's unitemized
-- remainder and the bank side of a card-bill payment were all created with
-- account_id set and mode left blank. The app then showed "Paid with: Not set"
-- beside the card, and its Edit form fell back to Cash (9 Dec 2026). The
-- builders now set the mode; this fills the rows written before that.
--
-- The mapping is models.AccountTypePaymentModes, the same one the HTTP layer
-- uses. An "other" account implies nothing, so its rows stay blank.
--
-- Applied once on boot by internal/database/schema.go
-- (backfillServerEntryModesStatement, guarded by schema_repairs); this file
-- records the change.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM schema_repairs WHERE name = '0088_backfill_server_entry_modes') THEN
        RETURN;
    END IF;
    UPDATE entries SET mode = CASE accounts.type
            WHEN 'bank' THEN 'Bank Account'
            WHEN 'cash' THEN 'Cash'
            WHEN 'credit_card' THEN 'Credit Card'
            WHEN 'debit_card' THEN 'Bank Account'
            WHEN 'upi' THEN 'UPI'
            WHEN 'wallet' THEN 'Wallets'
        END
        FROM accounts
        WHERE entries.account_id = accounts.id
            AND COALESCE(entries.mode, '') = ''
            AND accounts.type IN ('bank', 'cash', 'credit_card', 'debit_card', 'upi', 'wallet');
    INSERT INTO schema_repairs (name) VALUES ('0088_backfill_server_entry_modes');
END
$$;
