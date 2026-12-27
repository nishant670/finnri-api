package database

import (
	"strings"
	"testing"

	"finnri/internal/models"
)

func TestRuntimeSchemaIncludesDataIntegrityConstraints(t *testing.T) {
	joined := strings.Join(append(runtimeSchemaStatements(), uploadLookupIndexStatements()...), "\n")
	required := []string{
		"entries_amount_positive_check",
		"entries_type_check",
		"entries_source_check",
		"accounts_type_check",
		"accounts_credit_limit_non_negative_check",
		"pg_constraint",
		"to_regclass('accounts_user_id_id_unique') IS NULL",
		"fk_entries_owned_account",
		"FOREIGN KEY (user_id, account_id) REFERENCES accounts(user_id, id)",
		"split_bills_total_amount_positive_check",
		"split_participants_direction_check",
		"split_settlements_direction_check",
		"CREATE TABLE IF NOT EXISTS split_groups",
		"idx_split_group_members_unique",
		"INSERT INTO accounts",
		"SET source = 'manual'",
		"CREATE TABLE IF NOT EXISTS plans",
		"CREATE TABLE IF NOT EXISTS credit_grants",
		"CREATE TABLE IF NOT EXISTS ai_usage_events",
		"CREATE TABLE IF NOT EXISTS credit_ledger",
		"CREATE TABLE IF NOT EXISTS daily_credit_usage",
		"CREATE TABLE IF NOT EXISTS guest_usage_keys",
		"CREATE TABLE IF NOT EXISTS lifetime_quote_requests",
		"CREATE TABLE IF NOT EXISTS ai_usage_limit_events",
		"CREATE TABLE IF NOT EXISTS ai_model_pricings",
		"CREATE TABLE IF NOT EXISTS ai_abuse_blocks",
		"credit_grants_amount_check",
		"credits_remaining >= 0",
		"idx_credit_grants_once_user_free_trial",
		"idx_credit_grants_once_guest_free_trial",
		"idx_credit_grants_subscription_period",
		"idx_ai_usage_events_user_idempotency",
		"idx_credit_ledger_grant_idempotency",
		"idx_daily_credit_usage_user_date",
		"ai_usage_events_status_check",
		"ai_usage_events_intent_check",
		"lifetime_quote_requests_status_check",
		"ai_usage_limit_events_reason_check",
		"ai_model_pricings_operation_check",
		"ai_abuse_blocks_scope_check",
		"idx_uploads_user_created",
		"CREATE EXTENSION IF NOT EXISTS pg_trgm",
		"idx_entries_attachment_trgm",
		"idx_split_bills_attachment_trgm",
		"idx_split_groups_photo_url_trgm",
		"idx_feedbacks_attachments_trgm",
		"idx_card_emi_plans_letter_files_trgm",
		"CREATE TABLE IF NOT EXISTS card_products",
		"card_products_tone_check",
		"card_products_orientation_check",
		"card_products_fees_non_negative_check",
		"fk_accounts_card_product",
		"REFERENCES card_products(id) ON DELETE SET NULL",
		"accounts_card_product_check",
		"accounts_card_network_check",
		"fk_budgets_goal",
		"FOREIGN KEY (goal_id) REFERENCES goals(id) ON DELETE SET NULL",
		"budgets_pledge_amount_check",
		"budgets_pledge_baseline_check",
	}
	for _, fragment := range required {
		if !strings.Contains(joined, fragment) {
			t.Fatalf("runtime schema is missing %q", fragment)
		}
	}

	// The inverse of the old rule. An entry with no account is legitimate —
	// capture is never blocked on account setup — so the runtime schema must
	// drop the constraint on databases that predate the change, and must not
	// backfill unlinked rows onto the default account, which would erase the
	// state the "Unlinked" affordance and the review queue are built on.
	if strings.Contains(joined, "ALTER COLUMN account_id SET NOT NULL") {
		t.Fatal("runtime schema must not force entries.account_id to be non-null")
	}
	if strings.Contains(joined, "AND entries.account_id IS NULL") {
		t.Fatal("runtime schema must not backfill deliberately unlinked entries")
	}
	if !strings.Contains(joined, "ALTER COLUMN account_id DROP NOT NULL") {
		t.Fatal("runtime schema must drop a legacy entries.account_id NOT NULL constraint")
	}
}

func TestEntryDateMigrationAuditsMalformedLegacyValues(t *testing.T) {
	joined := strings.Join(preAutoMigrateStatements(), "\n")
	for _, required := range []string{
		"entry_date_migration_rejects",
		"original_date",
		"AT TIME ZONE 'Asia/Kolkata'",
		"ALTER COLUMN date TYPE DATE",
		"USING BTRIM(date)::DATE",
		"ALTER COLUMN date SET NOT NULL",
	} {
		if !strings.Contains(joined, required) {
			t.Fatalf("entry date migration missing %q", required)
		}
	}
}

func TestLegacyConstraintRenameIsSafeOnFreshAndExistingDatabases(t *testing.T) {
	joined := strings.Join(legacyConstraintRenames(), "\n")
	for _, required := range []string{
		"RENAME CONSTRAINT plans_code_key TO uni_plans_code",
		"c.conname = 'plans_code_key'",
		"c.conname = 'uni_plans_code'",
		"AND NOT EXISTS",
		"JOIN pg_class",
	} {
		if !strings.Contains(joined, required) {
			t.Fatalf("legacy constraint rename missing %q", required)
		}
	}
	if strings.Contains(joined, "::regclass") {
		t.Fatal("legacy constraint rename must not cast a possibly missing table to regclass")
	}
}

// The CHECK is built from models.EntrySources, which lists every source the
// server writes as well as the ones clients send. Missing 'recurring' and
// 'statement' made every autopay entry and statement import fail.
func TestEntrySourceCheckAllowsEverySourceTheServerWrites(t *testing.T) {
	joined := strings.Join(runtimeSchemaStatements(), "\n")
	want := "CHECK (source IN ('manual', 'text', 'voice', 'receipt', 'recurring', 'statement'))"
	if !strings.Contains(joined, want) {
		t.Fatalf("entries_source_check must read %q", want)
	}
}

// The handler tests run on SQLite, which applies none of these checks, so the
// lists the handlers accept are pinned here against what Postgres enforces.
func TestAppReleaseChecksAllowEveryValueTheEditorSends(t *testing.T) {
	joined := strings.Join(runtimeSchemaStatements(), "\n")
	for _, want := range []string{
		"CHECK (platform IN ('android', 'ios'))",
		"CHECK (status IN ('draft', 'published'))",
		"CHECK (kind IN ('new', 'ui', 'fix', 'improved'))",
		"REFERENCES app_releases(id) ON DELETE CASCADE",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("runtime schema must contain %q", want)
		}
	}
}

// The friend's-EMI tables exist only through these statements (the models are
// not in AutoMigrate), and their CHECKs are built from the lists the handlers
// and the reminder job write. Pinned here because SQLite applies none of it.
func TestEMIPayerSchemaMatchesWhatTheServerWrites(t *testing.T) {
	joined := strings.Join(runtimeSchemaStatements(), "\n")
	for _, want := range []string{
		"CREATE TABLE IF NOT EXISTS emi_plan_payers",
		"CREATE TABLE IF NOT EXISTS emi_payer_dues",
		"CREATE TABLE IF NOT EXISTS emi_payer_reminders",
		"CHECK (status IN ('pending', 'accepted', 'declined', 'stopped', 'ended'))",
		"CHECK (stage IN ('due_soon', 'due', 'overdue_1', 'overdue_2', 'overdue_3', 'overdue_4', 'overdue_5', 'nudge_suggested'))",
		"idx_emi_plan_payers_plan",
		"idx_emi_payer_dues_installment",
		// A month that outlives its instalment (0106).
		"ALTER TABLE emi_payer_dues ALTER COLUMN installment_id DROP NOT NULL",
		"ALTER TABLE emi_payer_dues ADD COLUMN IF NOT EXISTS bill_on DATE",
		"ALTER TABLE emi_payer_dues ADD COLUMN IF NOT EXISTS last_seq INTEGER",
		"ON emi_payer_reminders (due_id, stage)",
		"REFERENCES emi_payer_dues(id) ON DELETE CASCADE",
		"REFERENCES notifications(id) ON DELETE SET NULL",
		// An EMI from the bank's letter (0108).
		"ADD COLUMN IF NOT EXISTS charges_part NUMERIC(19,2) NOT NULL DEFAULT 0",
		"ADD COLUMN IF NOT EXISTS letter_files JSONB NOT NULL DEFAULT '[]'::jsonb",
		"ADD COLUMN IF NOT EXISTS follow_card BOOLEAN NOT NULL DEFAULT FALSE",
		// EMIs both ways (0107).
		"CREATE TABLE IF NOT EXISTS emi_offset_agreements",
		"CREATE TABLE IF NOT EXISTS emi_offsets",
		"CHECK (status IN ('pending', 'accepted', 'declined', 'ended'))",
		"ON emi_offsets (low_due_id, high_due_id)",
		"ALTER TABLE split_settlements ADD COLUMN IF NOT EXISTS emi_offset_id BIGINT",
		"REFERENCES emi_offsets(id) ON DELETE SET NULL",
		// A retried "paid" / "received" is caught by this index.
		"ADD COLUMN IF NOT EXISTS idempotency_key VARCHAR(128)",
		"ON split_settlements (user_id, idempotency_key)",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("runtime schema must contain %q", want)
		}
	}
}

// SPL-AUTOREMIND's tables exist only through these statements, and their
// CHECKs are built from the lists the reminder job writes. SQLite applies none
// of it, so the statements themselves are pinned.
func TestSplitReminderSchemaMatchesWhatTheServerWrites(t *testing.T) {
	joined := strings.Join(runtimeSchemaStatements(), "\n")
	for _, want := range []string{
		"ALTER TABLE split_friends ADD COLUMN IF NOT EXISTS auto_remind_off BOOLEAN NOT NULL DEFAULT FALSE",
		"CREATE TABLE IF NOT EXISTS split_reminder_cycles",
		"CREATE TABLE IF NOT EXISTS split_reminder_sends",
		"CREATE TABLE IF NOT EXISTS split_reminder_optouts",
		"ON split_reminder_cycles (user_id, friend_id)",
		"ON split_reminder_sends (cycle_id, stage)",
		"ON split_reminder_optouts (user_id, from_user_id)",
		"REFERENCES split_reminder_cycles(id) ON DELETE CASCADE",
		"CHECK (stage IN ('day_7', 'day_14', 'day_28'))",
		"CHECK (channel IN ('friend', 'owner', 'manual', 'skipped'))",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("runtime schema must contain %q", want)
		}
	}
}

// AutoMigrate creates payments with GORM's NO ACTION foreign keys, which made
// deleting anyone who had ever paid fail. The runtime statements must replace
// them so the payment is kept and only loses the link to the deleted user.
func TestPaymentForeignKeysLetTheUserGo(t *testing.T) {
	joined := strings.Join(runtimeSchemaStatements(), "\n")
	for _, want := range []string{
		"ALTER TABLE payments ALTER COLUMN user_id DROP NOT NULL",
		"ALTER TABLE payments DROP CONSTRAINT IF EXISTS fk_payments_user",
		"FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE SET NULL",
		"ALTER TABLE payments DROP CONSTRAINT IF EXISTS fk_payments_subscription",
		"FOREIGN KEY (subscription_id) REFERENCES user_subscriptions(id) ON DELETE SET NULL",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("runtime schema must include %q", want)
		}
	}
}

// Server-written entries on an account take the account's mode (0088): every
// type the HTTP layer maps is in the backfill, and it runs once.
func TestRuntimeSchemaBackfillsServerEntryModes(t *testing.T) {
	joined := strings.Join(runtimeSchemaStatements(), "\n")
	wants := []string{
		"UPDATE entries SET mode = CASE accounts.type",
		"COALESCE(entries.mode, '') = ''",
		"WHERE name = '0088_backfill_server_entry_modes'",
		"INSERT INTO schema_repairs (name) VALUES ('0088_backfill_server_entry_modes')",
	}
	for accountType, mode := range models.AccountTypePaymentModes {
		wants = append(wants, "WHEN '"+accountType+"' THEN '"+mode+"'")
	}
	for _, want := range wants {
		if !strings.Contains(joined, want) {
			t.Fatalf("runtime schema is missing %q", want)
		}
	}
	if strings.Contains(backfillServerEntryModesStatement(), "'other'") {
		t.Fatal("an \"other\" account implies no mode and must not be backfilled")
	}
}

// The link from a debit card or UPI account to its bank account: the foreign
// key must unlink on delete (GORM's own would block it), and the CHECK is
// built from the list the handlers validate against. Pinned here because
// SQLite applies none of it.
func TestAccountLinkSchemaMatchesWhatTheServerWrites(t *testing.T) {
	joined := strings.Join(runtimeSchemaStatements(), "\n")
	for _, want := range []string{
		"ADD COLUMN IF NOT EXISTS linked_account_id BIGINT",
		"FOREIGN KEY (linked_account_id) REFERENCES accounts(id) ON DELETE SET NULL",
		"OR (type IN ('debit_card', 'upi') AND linked_account_id <> id))",
		"ON accounts (linked_account_id) WHERE linked_account_id IS NOT NULL",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("runtime schema must contain %q", want)
		}
	}
}

// Built together, the trigram indexes held a lock on every table they cover
// until the last was done. Each has to be a statement of its own, and none may
// ride along with the extension, whose failure is swallowed.
func TestUploadLookupIndexesAreBuiltOneStatementAtATime(t *testing.T) {
	statements := uploadLookupIndexStatements()
	if len(statements) != 5 {
		t.Fatalf("%d index statements, want one per table", len(statements))
	}
	for _, statement := range statements {
		if strings.Count(statement, "CREATE INDEX") != 1 || strings.Contains(statement, ";") {
			t.Errorf("not a single index statement:\n%s", statement)
		}
	}
	for _, statement := range runtimeSchemaStatements() {
		if strings.Contains(statement, "pg_trgm") && strings.Contains(statement, "CREATE INDEX") {
			t.Errorf("an index is built in the same statement as the extension:\n%s", statement)
		}
		if strings.Contains(statement, "gin_trgm_ops") {
			t.Errorf("a trigram index runs whether or not the extension exists:\n%s", statement)
		}
	}
}

// Migration 0105: a split invite link from before links expired gets 72 hours
// from the deploy, and one that already has an expiry is never moved.
func TestRuntimeSchemaExpiresOlderSplitInviteLinks(t *testing.T) {
	joined := strings.Join(strings.Fields(strings.Join(runtimeSchemaStatements(), "\n")), " ")
	if want := "UPDATE split_group_invites SET expires_at = NOW() + INTERVAL '72 hours' WHERE expires_at IS NULL"; !strings.Contains(joined, want) {
		t.Fatalf("runtime schema must contain %q", want)
	}
}
