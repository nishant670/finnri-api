package database

import (
	"log"
	"sort"
	"strings"

	"finnri/internal/models"
	"gorm.io/gorm"
)

// Migrate is the sole production schema-change path. It is invoked by the
// dedicated migrate binary during Railway's pre-deploy phase; the server boot
// path must remain read-only with respect to schema. AutoMigrate establishes
// the model-backed baseline (including fresh databases), then the explicit SQL
// below applies constraints, indexes, backfills, and tables GORM cannot express.
// Any error aborts the deployment before traffic moves to the new release.
func Migrate() error {
	return withMigrationLock(DB, migrate)
}

func migrate(db *gorm.DB) error {
	if err := reconcileLegacyConstraints(db); err != nil {
		return err
	}
	// Data-shape migrations that GORM cannot safely infer run before model
	// reconciliation. In particular, AutoMigrate must never get the first try
	// at casting legacy free-form text into a date column.
	for _, statement := range preAutoMigrateStatements() {
		if err := db.Exec(statement).Error; err != nil {
			return err
		}
	}
	if err := db.AutoMigrate(
		&models.User{},
		&models.AuthSession{},
		&models.AuthVerification{},
		&models.AdminUser{},
		&models.AdminAuditLog{},
		&models.AdminDailyMetric{},
		&models.UserClient{},
		&models.EntryKeyClaim{},
		&models.Account{},
		&models.Entry{},
		&models.QuickPrompt{},
		&models.Notification{},
		&models.Feedback{},
		&models.Budget{},
		&models.BudgetAlert{},
		&models.MonthlyReview{},
		&models.Subscription{},
		&models.SubscriptionReminder{},
		&models.SubscriptionOccurrence{},
		&models.CardStatement{},
		&models.CardStatementPayment{},
		&models.CardStatementReminder{},
		&models.CardEMIPlan{},
		&models.CardEMIInstallment{},
		&models.PushDevice{},
		&models.SplitFriend{},
		&models.SplitGroup{},
		&models.SplitGroupMember{},
		&models.SplitBill{},
		&models.SplitParticipant{},
		&models.SplitSettlement{},
		&models.SplitFriendMerge{},
		&models.Payment{},
		&models.PaymentRefund{},
		&models.PaymentWebhookEvent{},
		&models.ProductEvent{},
		&models.Upload{},
	); err != nil {
		return err
	}
	if err := ensureRuntimeSchema(db); err != nil {
		return err
	}
	// Data, not schema, but it needs the table above and must reach every
	// environment with the release that reads it.
	return SeedCardProducts(db)
}

func preAutoMigrateStatements() []string {
	return []string{
		// Preserve every malformed legacy value before replacing it. Valid ISO
		// dates retain their exact calendar day; anything else falls back to the
		// row's Asia/Kolkata creation date, which is deterministic and auditable.
		// The block is a no-op for fresh databases and after the column is DATE.
		`DO $$
		DECLARE
			entry_row RECORD;
			parsed_date DATE;
		BEGIN
			IF NOT EXISTS (
				SELECT 1 FROM information_schema.columns
				WHERE table_schema = 'public' AND table_name = 'entries'
					AND column_name = 'date' AND data_type <> 'date'
			) THEN
				RETURN;
			END IF;

			CREATE TABLE IF NOT EXISTS entry_date_migration_rejects (
				entry_id BIGINT PRIMARY KEY,
				original_date TEXT,
				replacement_date DATE NOT NULL,
				migrated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
			);

			FOR entry_row IN SELECT id, date, created_at FROM entries LOOP
				BEGIN
					parsed_date := BTRIM(entry_row.date)::DATE;
					IF TO_CHAR(parsed_date, 'YYYY-MM-DD') <> BTRIM(entry_row.date) THEN
						RAISE EXCEPTION 'entry date is not canonical ISO';
					END IF;
				EXCEPTION WHEN OTHERS THEN
					parsed_date := (entry_row.created_at AT TIME ZONE 'Asia/Kolkata')::DATE;
					INSERT INTO entry_date_migration_rejects
						(entry_id, original_date, replacement_date)
					VALUES (entry_row.id, entry_row.date, parsed_date)
					ON CONFLICT (entry_id) DO NOTHING;
					UPDATE entries SET date = TO_CHAR(parsed_date, 'YYYY-MM-DD')
					WHERE id = entry_row.id;
				END;
			END LOOP;

			ALTER TABLE entries
				ALTER COLUMN date TYPE DATE USING BTRIM(date)::DATE,
				ALTER COLUMN date SET NOT NULL;
		END
		$$`,
	}
}

// reconcileLegacyConstraints is compatibility work inside the one explicit
// migration path, not a boot-time safety net. Older databases may have the
// Postgres-generated plans_code_key name while GORM expects uni_plans_code;
// carrying the existing constraint across prevents AutoMigrate from trying to
// drop a name that never existed. Once every deployed database has crossed this
// migration, this shim can be removed without changing the server boot path.
func reconcileLegacyConstraints(db *gorm.DB) error {
	for _, statement := range legacyConstraintRenames() {
		if err := db.Exec(statement).Error; err != nil {
			return err
		}
	}
	return nil
}

func renameUniqueConstraint(table, from, to string) string {
	constraintExists := func(name string) string {
		return `EXISTS (
				SELECT 1
				FROM pg_constraint c
				JOIN pg_class t ON t.oid = c.conrelid
				JOIN pg_namespace n ON n.oid = t.relnamespace
				WHERE n.nspname = 'public'
					AND t.relname = '` + table + `'
					AND c.conname = '` + name + `'
			)`
	}
	return `DO $$
	BEGIN
		IF ` + constraintExists(from) + ` AND NOT ` + constraintExists(to) + ` THEN
			ALTER TABLE ` + table + ` RENAME CONSTRAINT ` + from + ` TO ` + to + `;
		END IF;
	END
	$$`
}

func legacyConstraintRenames() []string {
	return []string{
		renameUniqueConstraint("plans", "plans_code_key", "uni_plans_code"),
	}
}

// entrySourceList is models.EntrySources as a SQL list: ('manual', 'text', …).
func entrySourceList() string {
	return sqlList(models.EntrySources)
}

// sqlList quotes a list of allowed values for an IN (…) check.
func sqlList(values []string) string {
	quoted := make([]string, len(values))
	for index, value := range values {
		quoted[index] = "'" + value + "'"
	}
	return "(" + strings.Join(quoted, ", ") + ")"
}

// backfillServerEntryModesStatement is migration 0088, built from
// models.AccountTypePaymentModes so the backfill and the HTTP layer agree.
func backfillServerEntryModesStatement() string {
	types := make([]string, 0, len(models.AccountTypePaymentModes))
	for accountType := range models.AccountTypePaymentModes {
		types = append(types, accountType)
	}
	sort.Strings(types)
	var cases strings.Builder
	for _, accountType := range types {
		cases.WriteString("\n\t\t\t\t\tWHEN '" + accountType + "' THEN '" +
			models.AccountTypePaymentModes[accountType] + "'")
	}
	return `DO $$
		BEGIN
			IF EXISTS (SELECT 1 FROM schema_repairs WHERE name = '0088_backfill_server_entry_modes') THEN
				RETURN;
			END IF;
			UPDATE entries SET mode = CASE accounts.type` + cases.String() + `
				END
				FROM accounts
				WHERE entries.account_id = accounts.id
					AND COALESCE(entries.mode, '') = ''
					AND accounts.type IN ` + sqlList(types) + `;
			INSERT INTO schema_repairs (name) VALUES ('0088_backfill_server_entry_modes');
		END
		$$`
}

func ensureRuntimeSchema(db *gorm.DB) error {
	for _, statement := range runtimeSchemaStatements() {
		if err := db.Exec(statement).Error; err != nil {
			return err
		}
	}
	return ensureUploadLookupIndexes()
}

func runtimeSchemaStatements() []string {
	return append(coreSchemaStatements(), uploadSchemaStatements()...)
}

// uploadSchemaStatements: see migrations/0083_create_uploads.sql and
// 0092_add_upload_sweep_quarantine.sql. AutoMigrate creates the uploads table
// and its created_at index from the model.
func uploadSchemaStatements() []string {
	return []string{
		`CREATE INDEX IF NOT EXISTS idx_uploads_user_created
			ON uploads (user_id, created_at)`,
		`ALTER TABLE uploads ADD COLUMN IF NOT EXISTS trashed_at TIMESTAMPTZ`,
		`ALTER TABLE uploads ADD COLUMN IF NOT EXISTS sweep_verdict VARCHAR(16) NOT NULL DEFAULT ''`,
		`ALTER TABLE uploads ADD COLUMN IF NOT EXISTS sweep_checked_at TIMESTAMPTZ`,
		// On its own, and allowed to fail: the indexes below are only for speed,
		// so a database that will not give the extension still deploys.
		// ensureUploadLookupIndexes says so in the log; pgx drops the warning.
		`DO $$
		BEGIN
			CREATE EXTENSION IF NOT EXISTS pg_trgm;
		EXCEPTION WHEN OTHERS THEN
			RAISE WARNING 'pg_trgm unavailable (%); upload lookups stay unindexed', SQLERRM;
		END
		$$`,
	}
}

// uploadLookupIndexStatements are the trigram indexes that make "which record
// names this file" an index lookup; the queries use LIKE '%name%', which an
// ordinary index cannot serve.
//
// One statement each, run one at a time. Together in one block they held SHARE
// locks on all four tables until the last index was built, on every deploy;
// apart, each table is locked only for its own index.
func uploadLookupIndexStatements() []string {
	return []string{
		`CREATE INDEX IF NOT EXISTS idx_entries_attachment_trgm
			ON entries USING gin (attachment gin_trgm_ops)`,
		`CREATE INDEX IF NOT EXISTS idx_split_bills_attachment_trgm
			ON split_bills USING gin (attachment gin_trgm_ops)`,
		`CREATE INDEX IF NOT EXISTS idx_split_groups_photo_url_trgm
			ON split_groups USING gin (photo_url gin_trgm_ops)`,
		`CREATE INDEX IF NOT EXISTS idx_feedbacks_attachments_trgm
			ON feedbacks USING gin ((attachments::text) gin_trgm_ops)`,
		`CREATE INDEX IF NOT EXISTS idx_card_emi_plans_letter_files_trgm
			ON card_emi_plans USING gin ((letter_files::text) gin_trgm_ops)`,
	}
}

// ensureUploadLookupIndexes builds those indexes when the database has pg_trgm
// and says so in the deploy log when it does not.
func ensureUploadLookupIndexes() error {
	var available bool
	if err := DB.Raw(`SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'pg_trgm')`).
		Scan(&available).Error; err != nil {
		return err
	}
	if !available {
		log.Printf("pg_trgm_unavailable: the extension could not be created, so upload reference lookups " +
			"are unindexed (slower, still correct). Nothing else depends on it.")
		return nil
	}
	for _, statement := range uploadLookupIndexStatements() {
		if err := DB.Exec(statement).Error; err != nil {
			return err
		}
	}
	return nil
}

func coreSchemaStatements() []string {
	return []string{
		// Must run before any composite FK that references accounts(user_id, id):
		// Postgres requires the unique constraint to exist first.
		`DO $$
		BEGIN
			IF NOT EXISTS (
				SELECT 1
				FROM pg_constraint
				WHERE conrelid = 'accounts'::regclass
					AND conname = 'accounts_user_id_id_unique'
			) AND to_regclass('accounts_user_id_id_unique') IS NULL THEN
				ALTER TABLE accounts
					ADD CONSTRAINT accounts_user_id_id_unique UNIQUE (user_id, id);
			END IF;
		EXCEPTION
			WHEN duplicate_object OR duplicate_table THEN NULL;
		END
		$$`,
		`ALTER TABLE users
			ADD COLUMN IF NOT EXISTS failed_login_attempts INTEGER NOT NULL DEFAULT 0,
			ADD COLUMN IF NOT EXISTS login_locked_until TIMESTAMPTZ,
			ADD COLUMN IF NOT EXISTS google_subject VARCHAR(255),
			ADD COLUMN IF NOT EXISTS converted_at TIMESTAMPTZ,
			ADD COLUMN IF NOT EXISTS last_active_at TIMESTAMPTZ`,
		`ALTER TABLE auth_sessions
			ADD COLUMN IF NOT EXISTS kind VARCHAR(16) NOT NULL DEFAULT 'user'`,
		`CREATE INDEX IF NOT EXISTS idx_auth_sessions_kind ON auth_sessions (kind)`,
		`CREATE INDEX IF NOT EXISTS idx_users_last_active_at ON users (last_active_at)`,
		`CREATE INDEX IF NOT EXISTS idx_users_converted_at ON users (converted_at)`,
		`CREATE TABLE IF NOT EXISTS admin_users (
			id BIGSERIAL PRIMARY KEY,
			user_id BIGINT NOT NULL UNIQUE REFERENCES users(id) ON DELETE CASCADE,
			role VARCHAR(24) NOT NULL DEFAULT 'viewer',
			disabled_at TIMESTAMPTZ,
			created_by VARCHAR(120) NOT NULL DEFAULT '',
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_admin_users_role
			ON admin_users (role) WHERE disabled_at IS NULL`,
		`ALTER TABLE admin_users DROP CONSTRAINT IF EXISTS admin_users_role_check`,
		`ALTER TABLE admin_users ADD CONSTRAINT admin_users_role_check
			CHECK (role IN ('viewer', 'support', 'owner'))`,
		`CREATE TABLE IF NOT EXISTS admin_audit_log (
			id BIGSERIAL PRIMARY KEY,
			admin_user_id BIGINT REFERENCES users(id) ON DELETE CASCADE,
			actor VARCHAR(40) NOT NULL DEFAULT 'admin_user',
			action VARCHAR(80) NOT NULL,
			subject_type VARCHAR(40) NOT NULL DEFAULT '',
			subject_id VARCHAR(120) NOT NULL DEFAULT '',
			payload JSONB NOT NULL DEFAULT '{}'::jsonb,
			ip_hash CHAR(64) NOT NULL DEFAULT '',
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`ALTER TABLE admin_audit_log
			ALTER COLUMN admin_user_id DROP NOT NULL`,
		`ALTER TABLE admin_audit_log
			ADD COLUMN IF NOT EXISTS actor VARCHAR(40) NOT NULL DEFAULT 'admin_user'`,
		`CREATE INDEX IF NOT EXISTS idx_admin_audit_log_actor ON admin_audit_log (actor)`,
		`CREATE INDEX IF NOT EXISTS idx_admin_audit_log_created ON admin_audit_log (created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_admin_audit_log_admin ON admin_audit_log (admin_user_id, created_at DESC)`,
		`DROP INDEX IF EXISTS idx_users_device_id`,
		`CREATE INDEX IF NOT EXISTS idx_users_device_id
			ON users (device_id)
			WHERE device_id IS NOT NULL`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_users_guest_device_id
			ON users (device_id)
			WHERE device_id IS NOT NULL AND is_guest = TRUE`,
		// See migrations/0074_add_guest_secret_hash.sql. AutoMigrate adds the
		// column; one secret opens one guest, so the hash is unique where set.
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_users_guest_secret_hash
			ON users (guest_secret_hash)
			WHERE guest_secret_hash <> ''`,
		`CREATE INDEX IF NOT EXISTS idx_users_login_locked_until
			ON users (login_locked_until)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_users_google_subject
			ON users (google_subject)
			WHERE google_subject IS NOT NULL`,
		`CREATE INDEX IF NOT EXISTS idx_notifications_user_read_created
			ON notifications (user_id, read_at, created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_notifications_user_created
			ON notifications (user_id, created_at DESC)`,
		`CREATE TABLE IF NOT EXISTS feedback (
			id BIGSERIAL PRIMARY KEY,
			user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			type VARCHAR(32) NOT NULL,
			area VARCHAR(64) NOT NULL DEFAULT '',
			title VARCHAR(140) NOT NULL,
			message TEXT NOT NULL,
			impact VARCHAR(32) NOT NULL DEFAULT 'nice_to_have',
			status VARCHAR(32) NOT NULL DEFAULT 'new',
			admin_notes TEXT NOT NULL DEFAULT '',
			resolved_by BIGINT REFERENCES users(id) ON DELETE SET NULL,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`ALTER TABLE feedback
			ADD COLUMN IF NOT EXISTS admin_notes TEXT NOT NULL DEFAULT '',
			ADD COLUMN IF NOT EXISTS resolved_by BIGINT REFERENCES users(id) ON DELETE SET NULL`,
		// P59: the app and phone a report came from (migration 0069). The
		// live table is GORM's `feedbacks`, as in migration 0058.
		`ALTER TABLE feedbacks
			ADD COLUMN IF NOT EXISTS app_version VARCHAR(40) NOT NULL DEFAULT '',
			ADD COLUMN IF NOT EXISTS device VARCHAR(120) NOT NULL DEFAULT '',
			ADD COLUMN IF NOT EXISTS os_version VARCHAR(40) NOT NULL DEFAULT '',
			ADD COLUMN IF NOT EXISTS screen VARCHAR(80) NOT NULL DEFAULT ''`,
		`CREATE INDEX IF NOT EXISTS idx_feedback_user_created
			ON feedback (user_id, created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_feedback_status_created
			ON feedback (status, created_at DESC)`,
		`ALTER TABLE feedback
			DROP CONSTRAINT IF EXISTS feedback_type_check`,
		`ALTER TABLE feedback
			ADD CONSTRAINT feedback_type_check
			CHECK (type IN ('bug', 'idea', 'improvement', 'feature_request', 'other'))`,
		`ALTER TABLE feedback
			DROP CONSTRAINT IF EXISTS feedback_impact_check`,
		`ALTER TABLE feedback
			ADD CONSTRAINT feedback_impact_check
			CHECK (impact IN ('critical', 'high', 'medium', 'nice_to_have'))`,
		`ALTER TABLE feedback
			DROP CONSTRAINT IF EXISTS feedback_status_check`,
		`UPDATE feedback SET status = 'triaged' WHERE status = 'reviewing'`,
		`UPDATE feedback SET status = 'declined' WHERE status = 'closed'`,
		`ALTER TABLE feedback
			ADD CONSTRAINT feedback_status_check
			CHECK (status IN ('new', 'triaged', 'planned', 'shipped', 'declined'))`,
		`CREATE TABLE IF NOT EXISTS budgets (
			id BIGSERIAL PRIMARY KEY,
			user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			name VARCHAR(120) NOT NULL,
			period VARCHAR(16) NOT NULL DEFAULT 'monthly',
			category VARCHAR(80) NOT NULL DEFAULT '',
			limit_amount NUMERIC(19,2) NOT NULL,
			currency CHAR(3) NOT NULL DEFAULT 'INR',
			alert_threshold_percent INTEGER NOT NULL DEFAULT 80,
			active BOOLEAN NOT NULL DEFAULT TRUE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_budgets_user_active
			ON budgets (user_id, active, period)`,
		`CREATE INDEX IF NOT EXISTS idx_budgets_user_category
			ON budgets (user_id, category)`,
		`ALTER TABLE budgets
			DROP CONSTRAINT IF EXISTS budgets_period_check`,
		`ALTER TABLE budgets
			ADD CONSTRAINT budgets_period_check CHECK (period = 'monthly')`,
		`ALTER TABLE budgets
			DROP CONSTRAINT IF EXISTS budgets_limit_amount_positive_check`,
		`ALTER TABLE budgets
			ADD CONSTRAINT budgets_limit_amount_positive_check CHECK (limit_amount > 0)`,
		`ALTER TABLE budgets
			DROP CONSTRAINT IF EXISTS budgets_currency_check`,
		`ALTER TABLE budgets
			ADD CONSTRAINT budgets_currency_check CHECK (currency = 'INR')`,
		`ALTER TABLE budgets
			DROP CONSTRAINT IF EXISTS budgets_alert_threshold_percent_check`,
		`ALTER TABLE budgets
			ADD CONSTRAINT budgets_alert_threshold_percent_check
			CHECK (alert_threshold_percent BETWEEN 1 AND 100)`,
		`CREATE TABLE IF NOT EXISTS budget_alerts (
			id BIGSERIAL PRIMARY KEY,
			user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			budget_id BIGINT NOT NULL REFERENCES budgets(id) ON DELETE CASCADE,
			period_start DATE NOT NULL,
			kind VARCHAR(24) NOT NULL,
			spend_amount NUMERIC(19,2) NOT NULL,
			limit_amount NUMERIC(19,2) NOT NULL,
			notification_id BIGINT REFERENCES notifications(id) ON DELETE SET NULL,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_budget_alert_once_period
			ON budget_alerts (user_id, budget_id, period_start, kind)`,
		`CREATE INDEX IF NOT EXISTS idx_budget_alerts_user_budget
			ON budget_alerts (user_id, budget_id)`,
		`ALTER TABLE budget_alerts
			DROP CONSTRAINT IF EXISTS budget_alerts_kind_check`,
		`ALTER TABLE budget_alerts
			ADD CONSTRAINT budget_alerts_kind_check CHECK (kind IN ('warning', 'exceeded'))`,
		`ALTER TABLE budget_alerts
			DROP CONSTRAINT IF EXISTS budget_alerts_spend_amount_non_negative_check`,
		`ALTER TABLE budget_alerts
			ADD CONSTRAINT budget_alerts_spend_amount_non_negative_check CHECK (spend_amount >= 0)`,
		`ALTER TABLE budget_alerts
			DROP CONSTRAINT IF EXISTS budget_alerts_limit_amount_positive_check`,
		`ALTER TABLE budget_alerts
			ADD CONSTRAINT budget_alerts_limit_amount_positive_check CHECK (limit_amount > 0)`,
		`CREATE TABLE IF NOT EXISTS subscriptions (
			id BIGSERIAL PRIMARY KEY,
			user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			account_id BIGINT,
			name VARCHAR(120) NOT NULL,
			merchant VARCHAR(120) NOT NULL DEFAULT '',
			category VARCHAR(80) NOT NULL DEFAULT '',
			amount NUMERIC(19,2) NOT NULL,
			currency CHAR(3) NOT NULL DEFAULT 'INR',
			billing_interval VARCHAR(16) NOT NULL DEFAULT 'monthly',
			next_due_date DATE NOT NULL,
			last_charged_date VARCHAR(10) NOT NULL DEFAULT '',
			status VARCHAR(16) NOT NULL DEFAULT 'active',
			reminder_days INTEGER NOT NULL DEFAULT 3,
			cancel_before_due BOOLEAN NOT NULL DEFAULT FALSE,
			notes TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_subscriptions_user_status_due
			ON subscriptions (user_id, status, next_due_date)`,
		`CREATE INDEX IF NOT EXISTS idx_subscriptions_user_merchant
			ON subscriptions (user_id, merchant)`,
		`CREATE INDEX IF NOT EXISTS idx_subscriptions_user_category
			ON subscriptions (user_id, category)`,
		`ALTER TABLE subscriptions
			ADD COLUMN IF NOT EXISTS cancel_before_due BOOLEAN NOT NULL DEFAULT FALSE`,
		`ALTER TABLE subscriptions
			ADD COLUMN IF NOT EXISTS cancel_on_date VARCHAR(10) NOT NULL DEFAULT '',
			ADD COLUMN IF NOT EXISTS autopay BOOLEAN NOT NULL DEFAULT FALSE,
			ADD COLUMN IF NOT EXISTS payment_mode VARCHAR(24) NOT NULL DEFAULT 'Cash',
			ADD COLUMN IF NOT EXISTS transaction_tag VARCHAR(40) NOT NULL DEFAULT 'Subscription',
			ADD COLUMN IF NOT EXISTS purpose_type VARCHAR(40) NOT NULL DEFAULT 'normal_spend'`,
		`CREATE INDEX IF NOT EXISTS idx_subscriptions_autopay_due
			ON subscriptions (status, autopay, next_due_date)`,
		// See migrations/0082_add_subscription_idempotency.sql: a create that
		// was sent again, because its answer was lost, finds the first one.
		`ALTER TABLE subscriptions
			ADD COLUMN IF NOT EXISTS idempotency_key VARCHAR(128)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_subscriptions_user_idempotency
			ON subscriptions (user_id, idempotency_key)
			WHERE idempotency_key IS NOT NULL`,
		`ALTER TABLE subscriptions
			DROP CONSTRAINT IF EXISTS subscriptions_amount_positive_check`,
		`ALTER TABLE subscriptions
			ADD CONSTRAINT subscriptions_amount_positive_check CHECK (amount > 0)`,
		`ALTER TABLE subscriptions
			DROP CONSTRAINT IF EXISTS subscriptions_currency_check`,
		`ALTER TABLE subscriptions
			ADD CONSTRAINT subscriptions_currency_check CHECK (currency = 'INR')`,
		`ALTER TABLE subscriptions
			DROP CONSTRAINT IF EXISTS subscriptions_billing_interval_check`,
		`ALTER TABLE subscriptions
			ADD CONSTRAINT subscriptions_billing_interval_check
			CHECK (billing_interval IN ('daily', 'business_daily', 'weekly', 'biweekly', 'monthly', 'quarterly', 'yearly'))`,
		`ALTER TABLE subscriptions
			DROP CONSTRAINT IF EXISTS subscriptions_status_check`,
		`ALTER TABLE subscriptions
			ADD CONSTRAINT subscriptions_status_check CHECK (status IN ('active', 'paused', 'cancelled'))`,
		// See migrations/0054_recurring_kinds.sql. The backfill is idempotent:
		// it only touches rows still filed as plain subscriptions.
		`ALTER TABLE subscriptions
			ADD COLUMN IF NOT EXISTS kind VARCHAR(16) NOT NULL DEFAULT 'subscription',
			ADD COLUMN IF NOT EXISTS loan_type VARCHAR(24),
			ADD COLUMN IF NOT EXISTS lender VARCHAR(120),
			ADD COLUMN IF NOT EXISTS principal NUMERIC(19,2) NOT NULL DEFAULT 0,
			ADD COLUMN IF NOT EXISTS annual_rate_pct DOUBLE PRECISION NOT NULL DEFAULT 0,
			ADD COLUMN IF NOT EXISTS processing_fee NUMERIC(19,2) NOT NULL DEFAULT 0,
			ADD COLUMN IF NOT EXISTS foreclosure_charge_pct DOUBLE PRECISION NOT NULL DEFAULT 0,
			ADD COLUMN IF NOT EXISTS start_date VARCHAR(10),
			ADD COLUMN IF NOT EXISTS platform VARCHAR(120),
			ADD COLUMN IF NOT EXISTS step_up_pct DOUBLE PRECISION NOT NULL DEFAULT 0`,
		`UPDATE subscriptions SET kind = 'loan'
			WHERE kind = 'subscription' AND (transaction_tag = 'EMI' OR total_instalments > 0)`,
		`UPDATE subscriptions SET kind = 'investment'
			WHERE kind = 'subscription' AND (transaction_tag = 'Investment' OR purpose_type = 'investment')`,
		`CREATE INDEX IF NOT EXISTS idx_subscriptions_kind ON subscriptions (kind)`,
		`ALTER TABLE subscriptions DROP CONSTRAINT IF EXISTS subscriptions_kind_check`,
		`ALTER TABLE subscriptions
			ADD CONSTRAINT subscriptions_kind_check
			CHECK (kind IN ('subscription', 'loan', 'investment', 'bill', 'income'))`,
		// 'income' from migrations/0078_recurring_income_kind.sql.
		// See migrations/0066_add_wallet_balance_and_pay_later.sql.
		`ALTER TABLE accounts
			ADD COLUMN IF NOT EXISTS balance_tracked BOOLEAN NOT NULL DEFAULT FALSE,
			ADD COLUMN IF NOT EXISTS credit_kind VARCHAR(16) NOT NULL DEFAULT ''`,
		// Every balance entered before the flag existed was a real one.
		`UPDATE accounts SET balance_tracked = TRUE
			WHERE balance_tracked = FALSE AND balance <> 0 AND type <> 'credit_card'`,
		`ALTER TABLE accounts DROP CONSTRAINT IF EXISTS accounts_credit_kind_check`,
		`ALTER TABLE accounts ADD CONSTRAINT accounts_credit_kind_check
			CHECK (credit_kind IN ('', 'pay_later') AND (credit_kind = '' OR type = 'credit_card'))`,
		// See migrations/0052_add_card_annual_fee.sql.
		`ALTER TABLE accounts
			ADD COLUMN IF NOT EXISTS annual_fee NUMERIC(19,2) NOT NULL DEFAULT 0,
			ADD COLUMN IF NOT EXISTS fee_waiver_spend NUMERIC(19,2) NOT NULL DEFAULT 0`,
		`ALTER TABLE accounts
			DROP CONSTRAINT IF EXISTS accounts_annual_fee_non_negative_check`,
		`ALTER TABLE accounts
			ADD CONSTRAINT accounts_annual_fee_non_negative_check
			CHECK (annual_fee >= 0 AND fee_waiver_spend >= 0)`,
		// See migrations/0050_add_subscription_instalments.sql.
		`ALTER TABLE subscriptions
			ADD COLUMN IF NOT EXISTS total_instalments INTEGER NOT NULL DEFAULT 0,
			ADD COLUMN IF NOT EXISTS instalments_paid INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE subscriptions
			DROP CONSTRAINT IF EXISTS subscriptions_instalments_check`,
		`ALTER TABLE subscriptions
			ADD CONSTRAINT subscriptions_instalments_check
			CHECK (total_instalments BETWEEN 0 AND 600 AND instalments_paid >= 0
				AND (total_instalments = 0 OR instalments_paid <= total_instalments))`,
		`ALTER TABLE subscriptions
			DROP CONSTRAINT IF EXISTS subscriptions_reminder_days_check`,
		`ALTER TABLE subscriptions
			ADD CONSTRAINT subscriptions_reminder_days_check CHECK (reminder_days BETWEEN 0 AND 30)`,
		`ALTER TABLE subscriptions
			DROP CONSTRAINT IF EXISTS fk_subscriptions_owned_account`,
		`ALTER TABLE subscriptions
			ADD CONSTRAINT fk_subscriptions_owned_account
			FOREIGN KEY (user_id, account_id) REFERENCES accounts(user_id, id)`,
		`CREATE TABLE IF NOT EXISTS subscription_reminders (
			id BIGSERIAL PRIMARY KEY,
			user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			subscription_id BIGINT NOT NULL REFERENCES subscriptions(id) ON DELETE CASCADE,
			due_date DATE NOT NULL,
			kind VARCHAR(24) NOT NULL,
			notification_id BIGINT REFERENCES notifications(id) ON DELETE SET NULL,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_subscription_reminder_once_due
			ON subscription_reminders (user_id, subscription_id, due_date, kind)`,
		`CREATE INDEX IF NOT EXISTS idx_subscription_reminders_user_subscription
			ON subscription_reminders (user_id, subscription_id)`,
		`ALTER TABLE subscription_reminders
			DROP CONSTRAINT IF EXISTS subscription_reminders_kind_check`,
		`ALTER TABLE subscription_reminders
			ADD CONSTRAINT subscription_reminders_kind_check CHECK (kind IN ('due', 'overdue', 'cancel'))`,
		`CREATE TABLE IF NOT EXISTS subscription_occurrences (
			id BIGSERIAL PRIMARY KEY,
			user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			subscription_id BIGINT NOT NULL REFERENCES subscriptions(id) ON DELETE CASCADE,
			entry_id BIGINT NOT NULL REFERENCES entries(id) ON DELETE CASCADE,
			due_date DATE NOT NULL,
			status VARCHAR(16) NOT NULL DEFAULT 'pending',
			confirmed_at TIMESTAMPTZ,
			reverted_at TIMESTAMPTZ,
			notification_id BIGINT REFERENCES notifications(id) ON DELETE SET NULL,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_subscription_occurrence_once
			ON subscription_occurrences (user_id, subscription_id, due_date)`,
		`CREATE INDEX IF NOT EXISTS idx_subscription_occurrences_user_status
			ON subscription_occurrences (user_id, status, created_at DESC)`,
		`ALTER TABLE subscription_occurrences
			DROP CONSTRAINT IF EXISTS subscription_occurrences_status_check`,
		`ALTER TABLE subscription_occurrences
			ADD CONSTRAINT subscription_occurrences_status_check
			CHECK (status IN ('pending', 'confirmed', 'reverted'))`,
		`CREATE TABLE IF NOT EXISTS recurring_candidate_decisions (
			id BIGSERIAL PRIMARY KEY,
			user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			candidate_key VARCHAR(180) NOT NULL,
			merchant VARCHAR(120) NOT NULL DEFAULT '',
			category VARCHAR(80) NOT NULL DEFAULT '',
			decision VARCHAR(24) NOT NULL,
			snoozed_until DATE,
			last_reviewed_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_recurring_decision_user_key
			ON recurring_candidate_decisions (user_id, candidate_key)`,
		`CREATE INDEX IF NOT EXISTS idx_recurring_decision_user_decision
			ON recurring_candidate_decisions (user_id, decision)`,
		`ALTER TABLE recurring_candidate_decisions
			DROP CONSTRAINT IF EXISTS recurring_candidate_decisions_decision_check`,
		`ALTER TABLE recurring_candidate_decisions
			ADD CONSTRAINT recurring_candidate_decisions_decision_check
			CHECK (decision IN ('dismissed', 'snoozed', 'tracked'))`,
		// See migrations/0059_user_categories.sql.
		`CREATE TABLE IF NOT EXISTS user_categories (
			id BIGSERIAL PRIMARY KEY,
			user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			type VARCHAR(10) NOT NULL,
			name VARCHAR(40) NOT NULL,
			name_key VARCHAR(80) NOT NULL,
			removed BOOLEAN NOT NULL DEFAULT FALSE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_user_categories_user_type_key
			ON user_categories (user_id, type, name_key)`,
		`ALTER TABLE user_categories
			DROP CONSTRAINT IF EXISTS user_categories_type_check`,
		`ALTER TABLE user_categories
			ADD CONSTRAINT user_categories_type_check
			CHECK (type IN ('expense', 'income'))`,
		// See migrations/0071_create_account_rules.sql.
		`CREATE TABLE IF NOT EXISTS account_rules (
			id BIGSERIAL PRIMARY KEY,
			user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			account_id BIGINT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
			phrase VARCHAR(40) NOT NULL,
			phrase_key VARCHAR(40) NOT NULL,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_account_rules_user_phrase
			ON account_rules (user_id, phrase_key)`,
		`CREATE INDEX IF NOT EXISTS idx_account_rules_account
			ON account_rules (account_id)`,
		// See migrations/0076_create_card_products.sql. The catalogue of real
		// cards; Migrate seeds the launch rows after these statements.
		`CREATE TABLE IF NOT EXISTS card_products (
			id VARCHAR(64) PRIMARY KEY,
			issuer_id VARCHAR(64) NOT NULL,
			name VARCHAR(80) NOT NULL,
			tone VARCHAR(8) NOT NULL,
			drawing VARCHAR(32) NOT NULL,
			orientation VARCHAR(10) NOT NULL DEFAULT 'landscape',
			art_idea VARCHAR(120) NOT NULL DEFAULT '',
			art_drawn_as VARCHAR(120) NOT NULL DEFAULT '',
			art_reviewed BOOLEAN NOT NULL DEFAULT FALSE,
			joining_fee NUMERIC(19,2),
			annual_fee NUMERIC(19,2),
			fee_waiver_spend NUMERIC(19,2),
			source_urls TEXT NOT NULL DEFAULT '[]',
			last_verified_at TIMESTAMPTZ,
			sort_order INTEGER NOT NULL DEFAULT 0,
			hidden BOOLEAN NOT NULL DEFAULT FALSE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_card_products_issuer_id
			ON card_products (issuer_id, sort_order)`,
		`ALTER TABLE card_products DROP CONSTRAINT IF EXISTS card_products_tone_check`,
		`ALTER TABLE card_products ADD CONSTRAINT card_products_tone_check
			CHECK (tone IN ` + sqlList(models.CardTones) + `)`,
		`ALTER TABLE card_products DROP CONSTRAINT IF EXISTS card_products_orientation_check`,
		`ALTER TABLE card_products ADD CONSTRAINT card_products_orientation_check
			CHECK (orientation IN ` + sqlList(models.CardOrientations) + `)`,
		`ALTER TABLE card_products DROP CONSTRAINT IF EXISTS card_products_fees_non_negative_check`,
		`ALTER TABLE card_products ADD CONSTRAINT card_products_fees_non_negative_check
			CHECK ((joining_fee IS NULL OR joining_fee >= 0)
				AND (annual_fee IS NULL OR annual_fee >= 0)
				AND (fee_waiver_spend IS NULL OR fee_waiver_spend >= 0))`,
		// AutoMigrate adds both account columns from the model; the foreign key
		// is made here so deleting a product clears the link instead of being
		// blocked by GORM's NO ACTION (see migrations/0076).
		`ALTER TABLE accounts
			ADD COLUMN IF NOT EXISTS card_product_id VARCHAR(64),
			ADD COLUMN IF NOT EXISTS card_network VARCHAR(16) NOT NULL DEFAULT ''`,
		`CREATE INDEX IF NOT EXISTS idx_accounts_card_product_id
			ON accounts (card_product_id) WHERE card_product_id IS NOT NULL`,
		`ALTER TABLE accounts DROP CONSTRAINT IF EXISTS fk_accounts_card_product`,
		`ALTER TABLE accounts ADD CONSTRAINT fk_accounts_card_product
			FOREIGN KEY (card_product_id) REFERENCES card_products(id) ON DELETE SET NULL`,
		`ALTER TABLE accounts DROP CONSTRAINT IF EXISTS accounts_card_product_check`,
		`ALTER TABLE accounts ADD CONSTRAINT accounts_card_product_check
			CHECK ((card_product_id IS NULL AND card_network = '') OR type = 'credit_card')`,
		`ALTER TABLE accounts DROP CONSTRAINT IF EXISTS accounts_card_network_check`,
		`ALTER TABLE accounts ADD CONSTRAINT accounts_card_network_check
			CHECK (card_network IN ` + sqlList(append([]string{""}, models.CardNetworks...)) + `)`,
		// See migrations/0098_add_account_link_and_method_defaults.sql.
		// AutoMigrate adds the column from the model; the foreign key is made
		// here so deleting a bank account unlinks its debit card and UPI
		// instead of being blocked by GORM's NO ACTION.
		`ALTER TABLE accounts
			ADD COLUMN IF NOT EXISTS linked_account_id BIGINT`,
		`CREATE INDEX IF NOT EXISTS idx_accounts_linked_account_id
			ON accounts (linked_account_id) WHERE linked_account_id IS NOT NULL`,
		`ALTER TABLE accounts DROP CONSTRAINT IF EXISTS fk_accounts_linked_account`,
		`ALTER TABLE accounts ADD CONSTRAINT fk_accounts_linked_account
			FOREIGN KEY (linked_account_id) REFERENCES accounts(id) ON DELETE SET NULL`,
		`ALTER TABLE accounts DROP CONSTRAINT IF EXISTS accounts_linked_account_check`,
		`ALTER TABLE accounts ADD CONSTRAINT accounts_linked_account_check
			CHECK (linked_account_id IS NULL
				OR (type IN ` + sqlList(models.LinkableAccountTypes) + ` AND linked_account_id <> id))`,
		// See migrations/0064_create_events.sql. AutoMigrate adds
		// entries.event_id; the table and the foreign key are created here, and
		// the key is replaced rather than trusted, because a GORM-made one would
		// be NO ACTION and block deleting an event.
		`CREATE TABLE IF NOT EXISTS events (
			id BIGSERIAL PRIMARY KEY,
			user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			name VARCHAR(60) NOT NULL,
			emoji VARCHAR(16) NOT NULL DEFAULT '',
			start_date DATE,
			end_date DATE,
			budget NUMERIC(19,2),
			notes TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_events_user_id ON events (user_id)`,
		`ALTER TABLE events DROP CONSTRAINT IF EXISTS events_dates_check`,
		`ALTER TABLE events ADD CONSTRAINT events_dates_check
			CHECK (start_date IS NULL OR end_date IS NULL OR start_date <= end_date)`,
		`ALTER TABLE events DROP CONSTRAINT IF EXISTS events_budget_check`,
		`ALTER TABLE events ADD CONSTRAINT events_budget_check
			CHECK (budget IS NULL OR budget > 0)`,
		`ALTER TABLE entries ADD COLUMN IF NOT EXISTS event_id BIGINT`,
		`CREATE INDEX IF NOT EXISTS idx_entries_user_date ON entries (user_id, date DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_entries_event_id
			ON entries (event_id) WHERE event_id IS NOT NULL`,
		`ALTER TABLE entries DROP CONSTRAINT IF EXISTS fk_entries_event`,
		`ALTER TABLE entries ADD CONSTRAINT fk_entries_event
			FOREIGN KEY (event_id) REFERENCES events(id) ON DELETE SET NULL`,
		// See migrations/0065_create_app_releases.sql. Created here rather than
		// by AutoMigrate so the items' foreign key cascades.
		`CREATE TABLE IF NOT EXISTS app_releases (
			id BIGSERIAL PRIMARY KEY,
			platform VARCHAR(10) NOT NULL,
			version_code INTEGER NOT NULL,
			version_name VARCHAR(20) NOT NULL,
			headline VARCHAR(140) NOT NULL,
			status VARCHAR(12) NOT NULL DEFAULT 'draft',
			min_supported BOOLEAN NOT NULL DEFAULT FALSE,
			published_at TIMESTAMPTZ,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_app_releases_platform_version
			ON app_releases (platform, version_code)`,
		`ALTER TABLE app_releases DROP CONSTRAINT IF EXISTS app_releases_platform_check`,
		`ALTER TABLE app_releases ADD CONSTRAINT app_releases_platform_check
			CHECK (platform IN ` + sqlList(models.AppPlatforms) + `)`,
		`ALTER TABLE app_releases DROP CONSTRAINT IF EXISTS app_releases_status_check`,
		`ALTER TABLE app_releases ADD CONSTRAINT app_releases_status_check
			CHECK (status IN ` + sqlList(models.AppReleaseStatuses) + `)`,
		`ALTER TABLE app_releases DROP CONSTRAINT IF EXISTS app_releases_version_code_check`,
		`ALTER TABLE app_releases ADD CONSTRAINT app_releases_version_code_check
			CHECK (version_code > 0)`,
		`CREATE TABLE IF NOT EXISTS app_release_items (
			id BIGSERIAL PRIMARY KEY,
			release_id BIGINT NOT NULL REFERENCES app_releases(id) ON DELETE CASCADE,
			position INTEGER NOT NULL DEFAULT 0,
			kind VARCHAR(12) NOT NULL,
			title VARCHAR(80) NOT NULL,
			body VARCHAR(400) NOT NULL DEFAULT '',
			problem VARCHAR(300) NOT NULL DEFAULT '',
			fix VARCHAR(300) NOT NULL DEFAULT '',
			deep_link VARCHAR(200) NOT NULL DEFAULT ''
		)`,
		// See migrations/0072_drop_app_release_images.sql: notes are text, and
		// each build draws its own previews.
		`ALTER TABLE app_release_items DROP COLUMN IF EXISTS image`,
		`ALTER TABLE app_release_items DROP COLUMN IF EXISTS before_image`,
		`ALTER TABLE app_release_items DROP COLUMN IF EXISTS after_image`,
		`CREATE INDEX IF NOT EXISTS idx_app_release_items_release_id
			ON app_release_items (release_id, position)`,
		`ALTER TABLE app_release_items DROP CONSTRAINT IF EXISTS app_release_items_kind_check`,
		`ALTER TABLE app_release_items ADD CONSTRAINT app_release_items_kind_check
			CHECK (kind IN ` + sqlList(models.AppReleaseItemKinds) + `)`,
		`CREATE TABLE IF NOT EXISTS push_devices (
			id BIGSERIAL PRIMARY KEY,
			user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			token VARCHAR(255) NOT NULL UNIQUE,
			platform VARCHAR(16) NOT NULL,
			active BOOLEAN NOT NULL DEFAULT TRUE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_push_devices_user_active
			ON push_devices (user_id, active)`,
		`CREATE TABLE IF NOT EXISTS plans (
			id BIGSERIAL PRIMARY KEY,
			code VARCHAR(64) NOT NULL UNIQUE,
			name VARCHAR(120) NOT NULL,
			billing_interval VARCHAR(24) NOT NULL,
			price_minor BIGINT NOT NULL DEFAULT 0,
			list_price_minor BIGINT NOT NULL DEFAULT 0,
			currency CHAR(3) NOT NULL DEFAULT 'INR',
			included_credits INTEGER NOT NULL DEFAULT 0,
			daily_credit_limit INTEGER NOT NULL DEFAULT 0,
			is_public BOOLEAN NOT NULL DEFAULT FALSE,
			requires_login BOOLEAN NOT NULL DEFAULT TRUE,
			requires_prior_paid_months INTEGER NOT NULL DEFAULT 0,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`ALTER TABLE plans ADD COLUMN IF NOT EXISTS list_price_minor BIGINT NOT NULL DEFAULT 0`,
		`ALTER TABLE plans
			DROP CONSTRAINT IF EXISTS plans_billing_interval_check`,
		`ALTER TABLE plans
			ADD CONSTRAINT plans_billing_interval_check
			CHECK (billing_interval IN ('weekly', 'monthly', 'quarterly', 'yearly', 'lifetime_quote'))`,
		`ALTER TABLE plans
			DROP CONSTRAINT IF EXISTS plans_price_minor_non_negative_check`,
		`ALTER TABLE plans
			ADD CONSTRAINT plans_price_minor_non_negative_check CHECK (price_minor >= 0)`,
		`ALTER TABLE plans DROP CONSTRAINT IF EXISTS plans_list_price_minor_non_negative_check`,
		`ALTER TABLE plans ADD CONSTRAINT plans_list_price_minor_non_negative_check CHECK (list_price_minor >= 0)`,
		`INSERT INTO plans (code, name, billing_interval, price_minor, list_price_minor, currency, included_credits, daily_credit_limit, is_public, requires_login, requires_prior_paid_months)
			VALUES
			('weekly_pass', 'Weekly Pass', 'weekly', 7900, 19900, 'INR', 800, 200, TRUE, TRUE, 0),
			('monthly', 'Monthly', 'monthly', 14900, 49900, 'INR', 3600, 250, TRUE, TRUE, 0),
			('quarterly', 'Quarterly', 'quarterly', 32900, 129900, 'INR', 11000, 300, TRUE, TRUE, 0),
			('yearly', 'Yearly', 'yearly', 79900, 399900, 'INR', 48000, 350, TRUE, TRUE, 0),
			('lifetime_quote', 'Lifetime Quote', 'lifetime_quote', 499900, 1999900, 'INR', 5000, 500, TRUE, TRUE, 3)
			ON CONFLICT (code) DO UPDATE SET
				name = EXCLUDED.name,
				billing_interval = EXCLUDED.billing_interval,
				price_minor = CASE WHEN plans.price_minor = 0 THEN EXCLUDED.price_minor ELSE plans.price_minor END,
				list_price_minor = CASE WHEN plans.list_price_minor = 0 THEN EXCLUDED.list_price_minor ELSE plans.list_price_minor END,
				included_credits = CASE WHEN plans.included_credits IN (0, 700, 3000, 10000, 45000) THEN EXCLUDED.included_credits ELSE plans.included_credits END,
				daily_credit_limit = CASE WHEN plans.daily_credit_limit IN (0, 150, 200, 250, 300) THEN EXCLUDED.daily_credit_limit ELSE plans.daily_credit_limit END,
				is_public = TRUE,
				updated_at = NOW()`,
		`CREATE TABLE IF NOT EXISTS admin_daily_metrics (
			id BIGSERIAL PRIMARY KEY,
			metric_date DATE NOT NULL UNIQUE,
			active_users INTEGER NOT NULL DEFAULT 0,
			ai_events INTEGER NOT NULL DEFAULT 0,
			ai_credits INTEGER NOT NULL DEFAULT 0,
			ai_cost_usd_micros BIGINT NOT NULL DEFAULT 0,
			successful_ai_events INTEGER NOT NULL DEFAULT 0,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`ALTER TABLE plans
			DROP CONSTRAINT IF EXISTS plans_currency_check`,
		`ALTER TABLE plans
			ADD CONSTRAINT plans_currency_check CHECK (currency = 'INR')`,
		`ALTER TABLE plans
			DROP CONSTRAINT IF EXISTS plans_credit_limits_non_negative_check`,
		`ALTER TABLE plans
			ADD CONSTRAINT plans_credit_limits_non_negative_check
			CHECK (included_credits >= 0 AND daily_credit_limit >= 0 AND requires_prior_paid_months >= 0)`,
		`CREATE TABLE IF NOT EXISTS user_subscriptions (
			id BIGSERIAL PRIMARY KEY,
			user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			plan_id BIGINT NOT NULL REFERENCES plans(id),
			status VARCHAR(24) NOT NULL,
			current_period_start TIMESTAMPTZ NOT NULL,
			current_period_end TIMESTAMPTZ NOT NULL,
			provider VARCHAR(40) NOT NULL DEFAULT '',
			provider_customer_id VARCHAR(120) NOT NULL DEFAULT '',
			provider_subscription_id VARCHAR(120) NOT NULL DEFAULT '',
			cancel_at_period_end BOOLEAN NOT NULL DEFAULT FALSE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_user_subscriptions_user_status_period
			ON user_subscriptions (user_id, status, current_period_end DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_user_subscriptions_plan
			ON user_subscriptions (plan_id)`,
		`CREATE INDEX IF NOT EXISTS idx_user_subscriptions_provider_customer
			ON user_subscriptions (provider, provider_customer_id)
			WHERE provider_customer_id <> ''`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_user_subscriptions_provider_subscription
			ON user_subscriptions (provider, provider_subscription_id)
			WHERE provider_subscription_id <> ''`,
		`ALTER TABLE user_subscriptions
			DROP CONSTRAINT IF EXISTS user_subscriptions_status_check`,
		`ALTER TABLE user_subscriptions
			ADD CONSTRAINT user_subscriptions_status_check
			CHECK (status IN ('trialing', 'active', 'past_due', 'cancelled', 'expired'))`,
		`ALTER TABLE user_subscriptions
			DROP CONSTRAINT IF EXISTS user_subscriptions_period_check`,
		`ALTER TABLE user_subscriptions
			ADD CONSTRAINT user_subscriptions_period_check CHECK (current_period_end > current_period_start)`,
		// Payments and the webhook ledger. A signed, deduplicated webhook is the
		// only thing permitted to move a subscription to active or write a
		// credit grant, so these two tables are the whole trust boundary
		// between Razorpay and the ledger.
		`CREATE TABLE IF NOT EXISTS payments (
			id BIGSERIAL PRIMARY KEY,
			user_id BIGINT REFERENCES users(id) ON DELETE SET NULL,
			plan_id BIGINT NOT NULL REFERENCES plans(id),
			provider VARCHAR(40) NOT NULL,
			provider_order_id VARCHAR(120) NOT NULL UNIQUE,
			provider_payment_id VARCHAR(120) NOT NULL DEFAULT '',
			status VARCHAR(24) NOT NULL,
			amount_minor BIGINT NOT NULL,
			amount_refunded_minor BIGINT NOT NULL DEFAULT 0,
			currency CHAR(3) NOT NULL DEFAULT 'INR',
			method VARCHAR(40) NOT NULL DEFAULT '',
			receipt VARCHAR(64) NOT NULL DEFAULT '',
			failure_reason VARCHAR(255) NOT NULL DEFAULT '',
			subscription_id BIGINT REFERENCES user_subscriptions(id) ON DELETE SET NULL,
			captured_at TIMESTAMPTZ,
			refunded_at TIMESTAMPTZ,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_payments_user_created ON payments (user_id, created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_payments_status ON payments (status)`,
		// See migrations/0055_payment_promotions.sql.
		`ALTER TABLE payments
			ADD COLUMN IF NOT EXISTS promotion_code VARCHAR(40) NOT NULL DEFAULT '',
			ADD COLUMN IF NOT EXISTS original_amount_minor BIGINT NOT NULL DEFAULT 0`,
		`CREATE INDEX IF NOT EXISTS idx_payments_promotion
			ON payments (promotion_code, status) WHERE promotion_code <> ''`,
		`CREATE INDEX IF NOT EXISTS idx_payments_provider_payment
			ON payments (provider, provider_payment_id) WHERE provider_payment_id <> ''`,
		`ALTER TABLE payments DROP CONSTRAINT IF EXISTS payments_status_check`,
		`ALTER TABLE payments ADD CONSTRAINT payments_status_check
			CHECK (status IN ('created', 'captured', 'failed', 'refunded'))`,
		`ALTER TABLE payments DROP CONSTRAINT IF EXISTS payments_amount_check`,
		// A captured payment can be refunded in part, but never for more than
		// was taken - that would be money invented by an arithmetic slip.
		`ALTER TABLE payments ADD CONSTRAINT payments_amount_check
			CHECK (amount_minor > 0 AND amount_refunded_minor >= 0 AND amount_refunded_minor <= amount_minor)`,
		// A deleted account keeps its payments as the financial record, with
		// user_id cleared. AutoMigrate creates this table, so the live foreign
		// keys are GORM's NO ACTION ones, not the CREATE TABLE above; until they
		// are replaced, deleting anyone who ever paid fails. See
		// migrations/0063_keep_payments_of_deleted_users.sql.
		`ALTER TABLE payments ALTER COLUMN user_id DROP NOT NULL`,
		`ALTER TABLE payments DROP CONSTRAINT IF EXISTS fk_payments_user`,
		`ALTER TABLE payments DROP CONSTRAINT IF EXISTS payments_user_id_fkey`,
		`ALTER TABLE payments ADD CONSTRAINT fk_payments_user
			FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE SET NULL`,
		`ALTER TABLE payments DROP CONSTRAINT IF EXISTS fk_payments_subscription`,
		`ALTER TABLE payments DROP CONSTRAINT IF EXISTS payments_subscription_id_fkey`,
		`ALTER TABLE payments ADD CONSTRAINT fk_payments_subscription
			FOREIGN KEY (subscription_id) REFERENCES user_subscriptions(id) ON DELETE SET NULL`,
		`CREATE TABLE IF NOT EXISTS payment_webhook_events (
			id BIGSERIAL PRIMARY KEY,
			provider VARCHAR(40) NOT NULL,
			event_id VARCHAR(160) NOT NULL,
			event_type VARCHAR(80) NOT NULL DEFAULT '',
			payload_hash CHAR(64) NOT NULL DEFAULT '',
			status VARCHAR(24) NOT NULL,
			detail VARCHAR(255) NOT NULL DEFAULT '',
			processed_at TIMESTAMPTZ,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		// The unique key is the replay guard. Inserting it before the event is
		// handled means a concurrent redelivery loses the insert and returns
		// without granting anything a second time.
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_payment_webhook_events_identity
			ON payment_webhook_events (provider, event_id)`,
		`CREATE INDEX IF NOT EXISTS idx_payment_webhook_events_status_created
			ON payment_webhook_events (status, created_at DESC)`,
		`CREATE TABLE IF NOT EXISTS credit_grants (
			id BIGSERIAL PRIMARY KEY,
			user_id BIGINT REFERENCES users(id) ON DELETE CASCADE,
			guest_device_id_hash CHAR(64) NOT NULL DEFAULT '',
			source VARCHAR(40) NOT NULL,
			credits_granted INTEGER NOT NULL,
			credits_remaining INTEGER NOT NULL,
			valid_from TIMESTAMPTZ NOT NULL,
			expires_at TIMESTAMPTZ,
			subscription_id BIGINT REFERENCES user_subscriptions(id) ON DELETE SET NULL,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_credit_grants_user_available
			ON credit_grants (user_id, expires_at, valid_from)
			WHERE user_id IS NOT NULL AND credits_remaining > 0`,
		`CREATE INDEX IF NOT EXISTS idx_credit_grants_guest_available
			ON credit_grants (guest_device_id_hash, expires_at, valid_from)
			WHERE guest_device_id_hash <> '' AND credits_remaining > 0`,
		`CREATE INDEX IF NOT EXISTS idx_credit_grants_subscription
			ON credit_grants (subscription_id)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_credit_grants_once_user_free_trial
			ON credit_grants (user_id, source)
			WHERE user_id IS NOT NULL AND source = 'free_trial'`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_credit_grants_once_guest_free_trial
			ON credit_grants (guest_device_id_hash, source)
			WHERE guest_device_id_hash <> '' AND source = 'free_trial'`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_credit_grants_subscription_period
			ON credit_grants (subscription_id, valid_from, source)
			WHERE subscription_id IS NOT NULL AND source = 'subscription_period'`,
		`ALTER TABLE credit_grants
			DROP CONSTRAINT IF EXISTS credit_grants_identity_check`,
		`ALTER TABLE credit_grants
			ADD CONSTRAINT credit_grants_identity_check
			CHECK (user_id IS NOT NULL OR guest_device_id_hash <> '')`,
		`ALTER TABLE credit_grants
			DROP CONSTRAINT IF EXISTS credit_grants_source_check`,
		`ALTER TABLE credit_grants
			ADD CONSTRAINT credit_grants_source_check
			CHECK (source IN ('free_trial', 'subscription_period', 'manual_adjustment', 'refund', 'promo', 'lifetime_quote'))`,
		`ALTER TABLE credit_grants
			DROP CONSTRAINT IF EXISTS credit_grants_amount_check`,
		`ALTER TABLE credit_grants
			ADD CONSTRAINT credit_grants_amount_check
			CHECK (credits_granted > 0 AND credits_remaining >= 0 AND credits_remaining <= credits_granted)`,
		`ALTER TABLE credit_grants
			DROP CONSTRAINT IF EXISTS credit_grants_expiry_check`,
		`ALTER TABLE credit_grants
			ADD CONSTRAINT credit_grants_expiry_check
			CHECK (expires_at IS NULL OR expires_at > valid_from)`,
		`CREATE TABLE IF NOT EXISTS ai_usage_events (
			id BIGSERIAL PRIMARY KEY,
			user_id BIGINT REFERENCES users(id) ON DELETE CASCADE,
			guest_device_id_hash CHAR(64) NOT NULL DEFAULT '',
			session_id VARCHAR(120) NOT NULL DEFAULT '',
			request_id VARCHAR(120) NOT NULL UNIQUE,
			idempotency_key VARCHAR(120) NOT NULL DEFAULT '',
			action_code VARCHAR(80) NOT NULL,
			input_kind VARCHAR(20) NOT NULL,
			status VARCHAR(32) NOT NULL,
			provider VARCHAR(40) NOT NULL DEFAULT '',
			model VARCHAR(80) NOT NULL DEFAULT '',
			secondary_provider VARCHAR(40) NOT NULL DEFAULT '',
			secondary_model VARCHAR(80) NOT NULL DEFAULT '',
			estimated_credits INTEGER NOT NULL,
			reserved_credits INTEGER NOT NULL DEFAULT 0,
			final_credits INTEGER NOT NULL DEFAULT 0,
			estimated_cost_usd_micros BIGINT NOT NULL DEFAULT 0,
			actual_cost_usd_micros BIGINT,
			prompt_tokens INTEGER,
			completion_tokens INTEGER,
			total_tokens INTEGER,
			audio_duration_ms INTEGER,
			audio_bytes BIGINT,
			input_chars INTEGER,
			response_bytes INTEGER,
			error_code VARCHAR(80) NOT NULL DEFAULT '',
			intent VARCHAR(16) NOT NULL DEFAULT '',
			started_at TIMESTAMPTZ NOT NULL,
			provider_started_at TIMESTAMPTZ,
			finished_at TIMESTAMPTZ,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		// P57: the entry an AI read made (migration 0069). No foreign key.
		`ALTER TABLE ai_usage_events
			ADD COLUMN IF NOT EXISTS entry_id BIGINT`,
		`CREATE INDEX IF NOT EXISTS idx_ai_usage_events_entry
			ON ai_usage_events (entry_id)
			WHERE entry_id IS NOT NULL`,
		// P95: bill reads of one multi-bill scan (migration 0077).
		`ALTER TABLE ai_usage_events
			ADD COLUMN IF NOT EXISTS batch_id VARCHAR(64) NOT NULL DEFAULT ''`,
		`CREATE INDEX IF NOT EXISTS idx_ai_usage_events_batch
			ON ai_usage_events (batch_id)
			WHERE batch_id <> ''`,
		`CREATE INDEX IF NOT EXISTS idx_ai_usage_events_user_started
			ON ai_usage_events (user_id, started_at DESC)
			WHERE user_id IS NOT NULL`,
		`CREATE INDEX IF NOT EXISTS idx_ai_usage_events_guest_started
			ON ai_usage_events (guest_device_id_hash, started_at DESC)
			WHERE guest_device_id_hash <> ''`,
		`CREATE INDEX IF NOT EXISTS idx_ai_usage_events_action_status
			ON ai_usage_events (action_code, status, started_at DESC)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_ai_usage_events_user_idempotency
			ON ai_usage_events (user_id, idempotency_key)
			WHERE user_id IS NOT NULL AND idempotency_key <> ''`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_ai_usage_events_guest_idempotency
			ON ai_usage_events (guest_device_id_hash, idempotency_key)
			WHERE guest_device_id_hash <> '' AND idempotency_key <> ''`,
		`ALTER TABLE ai_usage_events
			DROP CONSTRAINT IF EXISTS ai_usage_events_identity_check`,
		`ALTER TABLE ai_usage_events
			ADD CONSTRAINT ai_usage_events_identity_check
			CHECK (user_id IS NOT NULL OR guest_device_id_hash <> '')`,
		`ALTER TABLE ai_usage_events
			DROP CONSTRAINT IF EXISTS ai_usage_events_input_kind_check`,
		`ALTER TABLE ai_usage_events
			ADD CONSTRAINT ai_usage_events_input_kind_check
			CHECK (input_kind IN ('text', 'voice', 'image', 'file', 'chat'))`,
		`ALTER TABLE ai_usage_events
			DROP CONSTRAINT IF EXISTS ai_usage_events_status_check`,
		`ALTER TABLE ai_usage_events
			ADD CONSTRAINT ai_usage_events_status_check
			CHECK (status IN ('reserved', 'succeeded', 'failed_before_provider', 'failed_after_provider', 'refunded', 'cancelled'))`,
		`ALTER TABLE ai_usage_events
			DROP CONSTRAINT IF EXISTS ai_usage_events_credit_non_negative_check`,
		`ALTER TABLE ai_usage_events
			ADD CONSTRAINT ai_usage_events_credit_non_negative_check
			CHECK (estimated_credits >= 0 AND reserved_credits >= 0 AND final_credits >= 0)`,
		`ALTER TABLE ai_usage_events
			DROP CONSTRAINT IF EXISTS ai_usage_events_cost_non_negative_check`,
		`ALTER TABLE ai_usage_events
			ADD CONSTRAINT ai_usage_events_cost_non_negative_check
			CHECK (estimated_cost_usd_micros >= 0 AND (actual_cost_usd_micros IS NULL OR actual_cost_usd_micros >= 0))`,
		`ALTER TABLE ai_usage_events
			DROP CONSTRAINT IF EXISTS ai_usage_events_usage_non_negative_check`,
		`ALTER TABLE ai_usage_events
			ADD CONSTRAINT ai_usage_events_usage_non_negative_check
			CHECK (
				(prompt_tokens IS NULL OR prompt_tokens >= 0)
				AND (completion_tokens IS NULL OR completion_tokens >= 0)
				AND (total_tokens IS NULL OR total_tokens >= 0)
				AND (audio_duration_ms IS NULL OR audio_duration_ms >= 0)
				AND (audio_bytes IS NULL OR audio_bytes >= 0)
				AND (input_chars IS NULL OR input_chars >= 0)
				AND (response_bytes IS NULL OR response_bytes >= 0)
			)`,
		// migrations/0061: what a parse turned out to be, so the usage list
		// can show an Ask Finnri question as one. Empty for everything else.
		`ALTER TABLE ai_usage_events
			ADD COLUMN IF NOT EXISTS intent VARCHAR(16) NOT NULL DEFAULT ''`,
		`ALTER TABLE ai_usage_events
			DROP CONSTRAINT IF EXISTS ai_usage_events_intent_check`,
		`ALTER TABLE ai_usage_events
			ADD CONSTRAINT ai_usage_events_intent_check
			CHECK (intent IN ('', 'question'))`,
		`CREATE TABLE IF NOT EXISTS credit_ledger (
			id BIGSERIAL PRIMARY KEY,
			user_id BIGINT REFERENCES users(id) ON DELETE CASCADE,
			guest_device_id_hash CHAR(64) NOT NULL DEFAULT '',
			grant_id BIGINT REFERENCES credit_grants(id) ON DELETE SET NULL,
			direction VARCHAR(20) NOT NULL,
			credits INTEGER NOT NULL,
			balance_after INTEGER NOT NULL,
			reason_code VARCHAR(64) NOT NULL,
			idempotency_key VARCHAR(120) NOT NULL DEFAULT '',
			ai_usage_event_id BIGINT REFERENCES ai_usage_events(id) ON DELETE SET NULL,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_credit_ledger_user_created
			ON credit_ledger (user_id, created_at DESC)
			WHERE user_id IS NOT NULL`,
		`CREATE INDEX IF NOT EXISTS idx_credit_ledger_guest_created
			ON credit_ledger (guest_device_id_hash, created_at DESC)
			WHERE guest_device_id_hash <> ''`,
		`CREATE INDEX IF NOT EXISTS idx_credit_ledger_grant
			ON credit_ledger (grant_id)`,
		`CREATE INDEX IF NOT EXISTS idx_credit_ledger_ai_usage_event
			ON credit_ledger (ai_usage_event_id)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_credit_ledger_grant_idempotency
			ON credit_ledger (grant_id, idempotency_key, direction)
			WHERE grant_id IS NOT NULL AND idempotency_key <> ''`,
		`ALTER TABLE credit_ledger
			DROP CONSTRAINT IF EXISTS credit_ledger_identity_check`,
		`ALTER TABLE credit_ledger
			ADD CONSTRAINT credit_ledger_identity_check
			CHECK (user_id IS NOT NULL OR guest_device_id_hash <> '')`,
		`ALTER TABLE credit_ledger
			DROP CONSTRAINT IF EXISTS credit_ledger_direction_check`,
		`ALTER TABLE credit_ledger
			ADD CONSTRAINT credit_ledger_direction_check
			CHECK (direction IN ('grant', 'debit', 'refund', 'adjustment', 'expiry'))`,
		`ALTER TABLE credit_ledger
			DROP CONSTRAINT IF EXISTS credit_ledger_amount_check`,
		`ALTER TABLE credit_ledger
			ADD CONSTRAINT credit_ledger_amount_check
			CHECK (credits > 0 AND balance_after >= 0)`,
		`CREATE TABLE IF NOT EXISTS daily_credit_usage (
			id BIGSERIAL PRIMARY KEY,
			user_id BIGINT REFERENCES users(id) ON DELETE CASCADE,
			guest_device_id_hash CHAR(64) NOT NULL DEFAULT '',
			usage_date DATE NOT NULL,
			credits_used INTEGER NOT NULL DEFAULT 0,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_daily_credit_usage_user_date
			ON daily_credit_usage (user_id, usage_date)
			WHERE user_id IS NOT NULL`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_daily_credit_usage_guest_date
			ON daily_credit_usage (guest_device_id_hash, usage_date)
			WHERE guest_device_id_hash <> ''`,
		`ALTER TABLE daily_credit_usage
			DROP CONSTRAINT IF EXISTS daily_credit_usage_identity_check`,
		`ALTER TABLE daily_credit_usage
			ADD CONSTRAINT daily_credit_usage_identity_check
			CHECK (user_id IS NOT NULL OR guest_device_id_hash <> '')`,
		`ALTER TABLE daily_credit_usage
			DROP CONSTRAINT IF EXISTS daily_credit_usage_amount_check`,
		`ALTER TABLE daily_credit_usage
			ADD CONSTRAINT daily_credit_usage_amount_check CHECK (credits_used >= 0)`,
		`CREATE TABLE IF NOT EXISTS guest_usage_keys (
			id BIGSERIAL PRIMARY KEY,
			guest_device_id_hash CHAR(64) NOT NULL UNIQUE,
			ip_hash CHAR(64) NOT NULL,
			first_seen_at TIMESTAMPTZ NOT NULL,
			last_seen_at TIMESTAMPTZ NOT NULL,
			trial_grant_id BIGINT REFERENCES credit_grants(id) ON DELETE SET NULL,
			abuse_score INTEGER NOT NULL DEFAULT 0,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_guest_usage_keys_ip_hash
			ON guest_usage_keys (ip_hash)`,
		`CREATE INDEX IF NOT EXISTS idx_guest_usage_keys_last_seen
			ON guest_usage_keys (last_seen_at DESC)`,
		`ALTER TABLE guest_usage_keys
			DROP CONSTRAINT IF EXISTS guest_usage_keys_abuse_score_check`,
		`ALTER TABLE guest_usage_keys
			ADD CONSTRAINT guest_usage_keys_abuse_score_check CHECK (abuse_score >= 0)`,
		`ALTER TABLE guest_usage_keys
			DROP CONSTRAINT IF EXISTS guest_usage_keys_seen_order_check`,
		`ALTER TABLE guest_usage_keys
			ADD CONSTRAINT guest_usage_keys_seen_order_check CHECK (last_seen_at >= first_seen_at)`,
		// The guest trial cap (migration 0103): a device's trial outlives its
		// grant, and the network's wider block is kept for a second cap. Every
		// key from before 0103 had a trial (there was no cap); an empty
		// block_hash marks those, and the backfill touches nothing after.
		`ALTER TABLE guest_usage_keys ADD COLUMN IF NOT EXISTS trial_granted_at TIMESTAMPTZ`,
		`ALTER TABLE guest_usage_keys ADD COLUMN IF NOT EXISTS block_hash VARCHAR(64) NOT NULL DEFAULT ''`,
		`UPDATE guest_usage_keys SET trial_granted_at = first_seen_at
			WHERE trial_granted_at IS NULL AND block_hash = ''`,
		`CREATE INDEX IF NOT EXISTS idx_guest_usage_keys_ip_trial
			ON guest_usage_keys (ip_hash, trial_granted_at)`,
		`CREATE INDEX IF NOT EXISTS idx_guest_usage_keys_block_trial
			ON guest_usage_keys (block_hash, trial_granted_at)`,
		`CREATE TABLE IF NOT EXISTS lifetime_quote_requests (
			id BIGSERIAL PRIMARY KEY,
			user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			status VARCHAR(24) NOT NULL DEFAULT 'requested',
			paid_months_completed INTEGER NOT NULL DEFAULT 0,
			usage_window_start TIMESTAMPTZ NOT NULL,
			usage_window_end TIMESTAMPTZ NOT NULL,
			usage_event_count INTEGER NOT NULL DEFAULT 0,
			credits_used INTEGER NOT NULL DEFAULT 0,
			average_monthly_credits INTEGER NOT NULL DEFAULT 0,
			estimated_cost_usd_micros BIGINT NOT NULL DEFAULT 0,
			average_monthly_cost_usd_micros BIGINT NOT NULL DEFAULT 0,
			notes TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_lifetime_quote_requests_user_created
			ON lifetime_quote_requests (user_id, created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_lifetime_quote_requests_status_created
			ON lifetime_quote_requests (status, created_at DESC)`,
		`ALTER TABLE lifetime_quote_requests
			DROP CONSTRAINT IF EXISTS lifetime_quote_requests_status_check`,
		`ALTER TABLE lifetime_quote_requests
			ADD CONSTRAINT lifetime_quote_requests_status_check
			CHECK (status IN ('requested', 'reviewed', 'quoted', 'declined', 'cancelled'))`,
		`ALTER TABLE lifetime_quote_requests
			DROP CONSTRAINT IF EXISTS lifetime_quote_requests_non_negative_check`,
		`ALTER TABLE lifetime_quote_requests
			ADD CONSTRAINT lifetime_quote_requests_non_negative_check
			CHECK (
				paid_months_completed >= 0
				AND usage_event_count >= 0
				AND credits_used >= 0
				AND average_monthly_credits >= 0
				AND estimated_cost_usd_micros >= 0
				AND average_monthly_cost_usd_micros >= 0
			)`,
		`ALTER TABLE lifetime_quote_requests
			DROP CONSTRAINT IF EXISTS lifetime_quote_requests_window_check`,
		`ALTER TABLE lifetime_quote_requests
			ADD CONSTRAINT lifetime_quote_requests_window_check CHECK (usage_window_end > usage_window_start)`,
		// See migrations/0084_create_credit_requests.sql.
		`CREATE TABLE IF NOT EXISTS credit_requests (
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
		)`,
		`CREATE INDEX IF NOT EXISTS idx_credit_requests_user_created
			ON credit_requests (user_id, created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_credit_requests_status_created
			ON credit_requests (status, created_at DESC)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_credit_requests_one_pending
			ON credit_requests (user_id) WHERE status = 'pending'`,
		`ALTER TABLE credit_requests
			DROP CONSTRAINT IF EXISTS credit_requests_status_check`,
		`ALTER TABLE credit_requests
			ADD CONSTRAINT credit_requests_status_check
			CHECK (status IN ` + sqlList(models.CreditRequestStatuses) + `)`,
		`ALTER TABLE credit_requests
			DROP CONSTRAINT IF EXISTS credit_requests_credits_check`,
		`ALTER TABLE credit_requests
			ADD CONSTRAINT credit_requests_credits_check CHECK (credits > 0 AND credits_granted >= 0)`,
		// See migrations/0090_add_first_week.sql (B3).
		`ALTER TABLE users ADD COLUMN IF NOT EXISTS first_week_off BOOLEAN NOT NULL DEFAULT FALSE`,
		`CREATE TABLE IF NOT EXISTS first_week_steps (
			id BIGSERIAL PRIMARY KEY,
			user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			step VARCHAR(8) NOT NULL,
			kind VARCHAR(16) NOT NULL DEFAULT '',
			title TEXT NOT NULL DEFAULT '',
			body TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_first_week_steps_user_step ON first_week_steps (user_id, step)`,
		`ALTER TABLE first_week_steps DROP CONSTRAINT IF EXISTS first_week_steps_step_check`,
		`ALTER TABLE first_week_steps ADD CONSTRAINT first_week_steps_step_check
			CHECK (step IN ` + sqlList(models.FirstWeekSteps) + `)`,
		// See migrations/0089_add_split_money_back.sql (B5).
		`ALTER TABLE users ADD COLUMN IF NOT EXISTS upi_id VARCHAR(64) NOT NULL DEFAULT ''`,
		`ALTER TABLE split_friends ADD COLUMN IF NOT EXISTS upi_id VARCHAR(64) NOT NULL DEFAULT ''`,
		// See migrations/0102_add_user_display_name.sql (BUG-2).
		`ALTER TABLE users ADD COLUMN IF NOT EXISTS display_name VARCHAR(64) NOT NULL DEFAULT ''`,
		`CREATE TABLE IF NOT EXISTS split_share_links (
			id BIGSERIAL PRIMARY KEY,
			user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			friend_id BIGINT NOT NULL REFERENCES split_friends(id) ON DELETE CASCADE,
			token VARCHAR(64) NOT NULL,
			expires_at TIMESTAMPTZ NOT NULL,
			revoked_at TIMESTAMPTZ,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_split_share_links_token ON split_share_links (token)`,
		`CREATE INDEX IF NOT EXISTS idx_split_share_links_user_friend ON split_share_links (user_id, friend_id)`,
		`CREATE TABLE IF NOT EXISTS split_payment_claims (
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
		)`,
		`CREATE INDEX IF NOT EXISTS idx_split_payment_claims_user_status ON split_payment_claims (user_id, status)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_split_payment_claims_one_pending_friend
			ON split_payment_claims (user_id, friend_id) WHERE status = 'pending'`,
		`ALTER TABLE split_payment_claims
			DROP CONSTRAINT IF EXISTS split_payment_claims_status_check`,
		`ALTER TABLE split_payment_claims
			ADD CONSTRAINT split_payment_claims_status_check
			CHECK (status IN ` + sqlList(models.SplitPaymentClaimStatuses) + `)`,
		`ALTER TABLE split_payment_claims
			DROP CONSTRAINT IF EXISTS split_payment_claims_amount_check`,
		`ALTER TABLE split_payment_claims
			ADD CONSTRAINT split_payment_claims_amount_check CHECK (amount > 0)`,
		// See migrations/0091_add_split_bill_split_with_group.sql.
		`ALTER TABLE split_bills ADD COLUMN IF NOT EXISTS split_with_group BOOLEAN NOT NULL DEFAULT FALSE`,
		// See migrations/0092_add_savings_goals.sql. The table and the keys
		// pointing at it are created here, not by AutoMigrate, so deleting a
		// goal sets entries.goal_id and subscriptions.goal_id to NULL rather
		// than being blocked by a NO ACTION key.
		`CREATE TABLE IF NOT EXISTS goals (
			id BIGSERIAL PRIMARY KEY,
			user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			name VARCHAR(60) NOT NULL,
			emoji VARCHAR(16) NOT NULL DEFAULT '',
			kind VARCHAR(16) NOT NULL DEFAULT 'other',
			target_amount NUMERIC(19,2) NOT NULL,
			target_date DATE,
			monthly_amount NUMERIC(19,2),
			starting_amount NUMERIC(19,2) NOT NULL DEFAULT 0,
			status VARCHAR(16) NOT NULL DEFAULT 'active',
			pinned BOOLEAN NOT NULL DEFAULT FALSE,
			achieved_at TIMESTAMPTZ,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_goals_user_id ON goals (user_id)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_goals_one_pinned_per_user ON goals (user_id) WHERE pinned`,
		`ALTER TABLE goals DROP CONSTRAINT IF EXISTS goals_kind_check`,
		`ALTER TABLE goals ADD CONSTRAINT goals_kind_check
			CHECK (kind IN ` + sqlList(models.GoalKinds) + `)`,
		`ALTER TABLE goals DROP CONSTRAINT IF EXISTS goals_status_check`,
		`ALTER TABLE goals ADD CONSTRAINT goals_status_check
			CHECK (status IN ` + sqlList(models.GoalStatuses) + `)`,
		`ALTER TABLE goals DROP CONSTRAINT IF EXISTS goals_amounts_check`,
		`ALTER TABLE goals ADD CONSTRAINT goals_amounts_check
			CHECK (target_amount > 0 AND starting_amount >= 0 AND (monthly_amount IS NULL OR monthly_amount > 0))`,
		`ALTER TABLE goals DROP CONSTRAINT IF EXISTS goals_plan_check`,
		`ALTER TABLE goals ADD CONSTRAINT goals_plan_check
			CHECK (target_date IS NOT NULL OR monthly_amount IS NOT NULL)`,
		`ALTER TABLE entries ADD COLUMN IF NOT EXISTS goal_id BIGINT`,
		`CREATE INDEX IF NOT EXISTS idx_entries_goal_id ON entries (goal_id) WHERE goal_id IS NOT NULL`,
		`ALTER TABLE entries DROP CONSTRAINT IF EXISTS fk_entries_goal`,
		`ALTER TABLE entries ADD CONSTRAINT fk_entries_goal
			FOREIGN KEY (goal_id) REFERENCES goals(id) ON DELETE SET NULL`,
		`ALTER TABLE subscriptions ADD COLUMN IF NOT EXISTS goal_id BIGINT`,
		`CREATE INDEX IF NOT EXISTS idx_subscriptions_goal_id ON subscriptions (goal_id) WHERE goal_id IS NOT NULL`,
		`ALTER TABLE subscriptions DROP CONSTRAINT IF EXISTS fk_subscriptions_goal`,
		`ALTER TABLE subscriptions ADD CONSTRAINT fk_subscriptions_goal
			FOREIGN KEY (goal_id) REFERENCES goals(id) ON DELETE SET NULL`,
		// See migrations/0093_add_money_check_decisions.sql. Created here, not
		// by AutoMigrate, so the user key cascades instead of being NO ACTION.
		`CREATE TABLE IF NOT EXISTS money_check_decisions (
			id BIGSERIAL PRIMARY KEY,
			user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			finding_key VARCHAR(255) NOT NULL,
			decision VARCHAR(16) NOT NULL,
			snooze_until DATE,
			month VARCHAR(7) NOT NULL DEFAULT '',
			finding JSONB,
			decided_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_money_check_decisions_user_key
			ON money_check_decisions (user_id, finding_key)`,
		`ALTER TABLE money_check_decisions DROP CONSTRAINT IF EXISTS money_check_decisions_decision_check`,
		`ALTER TABLE money_check_decisions ADD CONSTRAINT money_check_decisions_decision_check
			CHECK (decision IN ` + sqlList(models.MoneyCheckDecisions) + `)`,
		`ALTER TABLE money_check_decisions DROP CONSTRAINT IF EXISTS money_check_decisions_snooze_check`,
		`ALTER TABLE money_check_decisions ADD CONSTRAINT money_check_decisions_snooze_check
			CHECK (decision <> 'snoozed' OR snooze_until IS NOT NULL)`,
		// See migrations/0094_add_budget_goal_pledges.sql. AutoMigrate adds
		// the columns from the model; the key is made here so deleting a goal
		// clears budgets.goal_id instead of being blocked by NO ACTION.
		`ALTER TABLE budgets ADD COLUMN IF NOT EXISTS goal_id BIGINT`,
		`ALTER TABLE budgets ADD COLUMN IF NOT EXISTS pledge_amount NUMERIC(19,2)`,
		`ALTER TABLE budgets ADD COLUMN IF NOT EXISTS pledge_baseline NUMERIC(19,2)`,
		`ALTER TABLE budgets ADD COLUMN IF NOT EXISTS pledged_at TIMESTAMPTZ`,
		`CREATE INDEX IF NOT EXISTS idx_budgets_goal_id ON budgets (goal_id) WHERE goal_id IS NOT NULL`,
		`ALTER TABLE budgets DROP CONSTRAINT IF EXISTS fk_budgets_goal`,
		`ALTER TABLE budgets ADD CONSTRAINT fk_budgets_goal
			FOREIGN KEY (goal_id) REFERENCES goals(id) ON DELETE SET NULL`,
		`ALTER TABLE budgets DROP CONSTRAINT IF EXISTS budgets_pledge_amount_check`,
		`ALTER TABLE budgets ADD CONSTRAINT budgets_pledge_amount_check
			CHECK (pledge_amount IS NULL OR pledge_amount > 0)`,
		`ALTER TABLE budgets DROP CONSTRAINT IF EXISTS budgets_pledge_baseline_check`,
		`ALTER TABLE budgets ADD CONSTRAINT budgets_pledge_baseline_check
			CHECK (pledge_baseline IS NULL OR pledge_baseline > 0)`,
		// See migrations/0099_add_transfers.sql. The table and its keys are
		// made here, not by AutoMigrate: deleting the user cascades, an
		// account with transfers cannot be deleted (RESTRICT), and the CHECKs
		// keep a transfer positive and between two accounts.
		`CREATE TABLE IF NOT EXISTS transfers (
			id BIGSERIAL PRIMARY KEY,
			user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			from_account_id BIGINT NOT NULL,
			to_account_id BIGINT NOT NULL,
			amount NUMERIC(19,2) NOT NULL,
			date DATE NOT NULL,
			note VARCHAR(200) NOT NULL DEFAULT '',
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_transfers_user_date ON transfers (user_id, date DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_transfers_from_account_id ON transfers (from_account_id)`,
		`CREATE INDEX IF NOT EXISTS idx_transfers_to_account_id ON transfers (to_account_id)`,
		`ALTER TABLE transfers DROP CONSTRAINT IF EXISTS fk_transfers_from_account`,
		`ALTER TABLE transfers ADD CONSTRAINT fk_transfers_from_account
			FOREIGN KEY (from_account_id) REFERENCES accounts(id) ON DELETE RESTRICT`,
		`ALTER TABLE transfers DROP CONSTRAINT IF EXISTS fk_transfers_to_account`,
		`ALTER TABLE transfers ADD CONSTRAINT fk_transfers_to_account
			FOREIGN KEY (to_account_id) REFERENCES accounts(id) ON DELETE RESTRICT`,
		`ALTER TABLE transfers DROP CONSTRAINT IF EXISTS transfers_amount_check`,
		`ALTER TABLE transfers ADD CONSTRAINT transfers_amount_check CHECK (amount > 0)`,
		`ALTER TABLE transfers DROP CONSTRAINT IF EXISTS transfers_ends_check`,
		`ALTER TABLE transfers ADD CONSTRAINT transfers_ends_check CHECK (from_account_id <> to_account_id)`,
		// See migrations/0100_add_investment_and_loan_fields.sql. AutoMigrate
		// adds the columns from the model; these keep them on a database that
		// was migrated by SQL alone, and apply the CHECKs.
		`ALTER TABLE subscriptions ADD COLUMN IF NOT EXISTS invested_before NUMERIC(19,2) NOT NULL DEFAULT 0`,
		`ALTER TABLE subscriptions ADD COLUMN IF NOT EXISTS invested_before_on VARCHAR(10) NOT NULL DEFAULT ''`,
		`ALTER TABLE subscriptions ADD COLUMN IF NOT EXISTS expected_return_pct DOUBLE PRECISION`,
		`ALTER TABLE subscriptions ADD COLUMN IF NOT EXISTS invest_until VARCHAR(10) NOT NULL DEFAULT ''`,
		`ALTER TABLE subscriptions ADD COLUMN IF NOT EXISTS outstanding_amount NUMERIC(19,2)`,
		`ALTER TABLE subscriptions ADD COLUMN IF NOT EXISTS outstanding_on VARCHAR(10) NOT NULL DEFAULT ''`,
		`ALTER TABLE subscriptions ADD COLUMN IF NOT EXISTS outstanding_paid_base INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE subscriptions ADD COLUMN IF NOT EXISTS unlogged_paid NUMERIC(19,2) NOT NULL DEFAULT 0`,
		`ALTER TABLE subscriptions ADD COLUMN IF NOT EXISTS unlogged_payments INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE subscriptions DROP CONSTRAINT IF EXISTS subscriptions_invested_before_check`,
		`ALTER TABLE subscriptions ADD CONSTRAINT subscriptions_invested_before_check CHECK (invested_before >= 0)`,
		`ALTER TABLE subscriptions DROP CONSTRAINT IF EXISTS subscriptions_expected_return_check`,
		`ALTER TABLE subscriptions ADD CONSTRAINT subscriptions_expected_return_check
			CHECK (expected_return_pct IS NULL OR (expected_return_pct >= 0 AND expected_return_pct <= 50))`,
		`ALTER TABLE subscriptions DROP CONSTRAINT IF EXISTS subscriptions_outstanding_amount_check`,
		`ALTER TABLE subscriptions ADD CONSTRAINT subscriptions_outstanding_amount_check
			CHECK (outstanding_amount IS NULL OR outstanding_amount >= 0)`,
		`CREATE TABLE IF NOT EXISTS ai_usage_limit_events (
			id BIGSERIAL PRIMARY KEY,
			user_id BIGINT REFERENCES users(id) ON DELETE CASCADE,
			guest_device_id_hash CHAR(64) NOT NULL DEFAULT '',
			action_code VARCHAR(80) NOT NULL,
			reason VARCHAR(64) NOT NULL,
			required_credits INTEGER NOT NULL DEFAULT 0,
			available_credits INTEGER NOT NULL DEFAULT 0,
			daily_limit INTEGER NOT NULL DEFAULT 0,
			used_today INTEGER NOT NULL DEFAULT 0,
			daily_remaining INTEGER NOT NULL DEFAULT 0,
			plan_code VARCHAR(64) NOT NULL DEFAULT '',
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_ai_usage_limit_events_user_created
			ON ai_usage_limit_events (user_id, created_at DESC)
			WHERE user_id IS NOT NULL`,
		`CREATE INDEX IF NOT EXISTS idx_ai_usage_limit_events_guest_created
			ON ai_usage_limit_events (guest_device_id_hash, created_at DESC)
			WHERE guest_device_id_hash <> ''`,
		`CREATE INDEX IF NOT EXISTS idx_ai_usage_limit_events_reason_created
			ON ai_usage_limit_events (reason, created_at DESC)`,
		`ALTER TABLE ai_usage_limit_events
			DROP CONSTRAINT IF EXISTS ai_usage_limit_events_identity_check`,
		`ALTER TABLE ai_usage_limit_events
			ADD CONSTRAINT ai_usage_limit_events_identity_check
			CHECK (user_id IS NOT NULL OR guest_device_id_hash <> '')`,
		`ALTER TABLE ai_usage_limit_events
			DROP CONSTRAINT IF EXISTS ai_usage_limit_events_reason_check`,
		`ALTER TABLE ai_usage_limit_events
			ADD CONSTRAINT ai_usage_limit_events_reason_check
			CHECK (reason IN ('insufficient_ai_credits', 'daily_ai_limit_reached', 'feature_locked', 'guest_not_allowed', 'subject_required'))`,
		`ALTER TABLE ai_usage_limit_events
			DROP CONSTRAINT IF EXISTS ai_usage_limit_events_non_negative_check`,
		`ALTER TABLE ai_usage_limit_events
			ADD CONSTRAINT ai_usage_limit_events_non_negative_check
			CHECK (
				required_credits >= 0
				AND available_credits >= 0
				AND daily_limit >= 0
				AND used_today >= 0
				AND daily_remaining >= 0
			)`,
		`CREATE TABLE IF NOT EXISTS ai_model_pricings (
			id BIGSERIAL PRIMARY KEY,
			provider VARCHAR(40) NOT NULL,
			model VARCHAR(80) NOT NULL,
			operation VARCHAR(32) NOT NULL,
			input_token_usd_micros BIGINT NOT NULL DEFAULT 0,
			output_token_usd_micros BIGINT NOT NULL DEFAULT 0,
			audio_minute_usd_micros BIGINT NOT NULL DEFAULT 0,
			request_usd_micros BIGINT NOT NULL DEFAULT 0,
			credit_usd_micros BIGINT NOT NULL DEFAULT 100,
			active BOOLEAN NOT NULL DEFAULT TRUE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_ai_model_pricings_provider_model_operation
			ON ai_model_pricings (provider, model, operation)`,
		`CREATE INDEX IF NOT EXISTS idx_ai_model_pricings_active
			ON ai_model_pricings (active, provider, model)`,
		`ALTER TABLE ai_model_pricings
			DROP CONSTRAINT IF EXISTS ai_model_pricings_operation_check`,
		`ALTER TABLE ai_model_pricings
			ADD CONSTRAINT ai_model_pricings_operation_check
			CHECK (operation IN ('llm', 'transcription', 'credit_fallback'))`,
		`ALTER TABLE ai_model_pricings
			DROP CONSTRAINT IF EXISTS ai_model_pricings_non_negative_check`,
		`ALTER TABLE ai_model_pricings
			ADD CONSTRAINT ai_model_pricings_non_negative_check
			CHECK (
				input_token_usd_micros >= 0
				AND output_token_usd_micros >= 0
				AND audio_minute_usd_micros >= 0
				AND request_usd_micros >= 0
				AND credit_usd_micros >= 0
			)`,
		`CREATE TABLE IF NOT EXISTS ai_abuse_blocks (
			id BIGSERIAL PRIMARY KEY,
			user_id BIGINT REFERENCES users(id) ON DELETE CASCADE,
			guest_device_id_hash CHAR(64) NOT NULL DEFAULT '',
			scope VARCHAR(32) NOT NULL DEFAULT 'ai_parse',
			reason_code VARCHAR(80) NOT NULL,
			notes TEXT NOT NULL DEFAULT '',
			active BOOLEAN NOT NULL DEFAULT TRUE,
			expires_at TIMESTAMPTZ,
			created_by VARCHAR(120) NOT NULL DEFAULT '',
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_ai_abuse_blocks_user_active
			ON ai_abuse_blocks (user_id, active, expires_at)
			WHERE user_id IS NOT NULL`,
		`CREATE INDEX IF NOT EXISTS idx_ai_abuse_blocks_guest_active
			ON ai_abuse_blocks (guest_device_id_hash, active, expires_at)
			WHERE guest_device_id_hash <> ''`,
		`CREATE INDEX IF NOT EXISTS idx_ai_abuse_blocks_scope_active
			ON ai_abuse_blocks (scope, active, created_at DESC)`,
		`ALTER TABLE ai_abuse_blocks
			DROP CONSTRAINT IF EXISTS ai_abuse_blocks_identity_check`,
		`ALTER TABLE ai_abuse_blocks
			ADD CONSTRAINT ai_abuse_blocks_identity_check
			CHECK (user_id IS NOT NULL OR guest_device_id_hash <> '')`,
		`ALTER TABLE ai_abuse_blocks
			DROP CONSTRAINT IF EXISTS ai_abuse_blocks_scope_check`,
		`ALTER TABLE ai_abuse_blocks
			ADD CONSTRAINT ai_abuse_blocks_scope_check
			CHECK (scope IN ('ai_parse', 'all_ai'))`,
		`UPDATE accounts
			SET type = 'credit_card'
			WHERE LOWER(type) = 'credit'`,
		`UPDATE accounts
			SET type = 'debit_card'
			WHERE LOWER(type) = 'debit'`,
		`UPDATE accounts
			SET type = 'wallet'
			WHERE LOWER(type) = 'wallets'`,
		`ALTER TABLE accounts
			ALTER COLUMN credit_limit TYPE NUMERIC(19,2) USING ROUND(credit_limit::numeric, 2),
			ALTER COLUMN credit_limit SET DEFAULT 0,
			ALTER COLUMN credit_limit SET NOT NULL,
			ALTER COLUMN balance TYPE NUMERIC(19,2) USING ROUND(balance::numeric, 2),
			ALTER COLUMN balance SET DEFAULT 0,
			ALTER COLUMN balance SET NOT NULL`,
		`INSERT INTO accounts (user_id, type, name, color, is_default, created_at, updated_at)
			SELECT users.id, 'cash', 'Cash', '#2ECC71', true, NOW(), NOW()
			FROM users
			WHERE NOT EXISTS (
				SELECT 1 FROM accounts WHERE accounts.user_id = users.id
			)`,
		`UPDATE entries
			SET source = 'manual'
			WHERE source IS NULL OR TRIM(source) = ''`,
		// An entry may have no account. Capture must never be blocked on setting
		// one up, so `account_id` is nullable and an unlinked row is surfaced as
		// a review item instead (see `dashboardReviewItems`). This DROPs rather
		// than merely omitting the constraint, because databases created before
		// the rule changed still carry it. The backfill that used to sit above
		// this statement was removed with it: silently attaching the default
		// account would erase exactly the "unlinked" state the app now relies on.
		`ALTER TABLE entries
			ALTER COLUMN account_id DROP NOT NULL,
			ALTER COLUMN amount SET NOT NULL,
			ALTER COLUMN source SET DEFAULT 'manual',
			ALTER COLUMN source SET NOT NULL`,
		`ALTER TABLE entries
			ADD COLUMN IF NOT EXISTS refundable_amount NUMERIC(19,2),
			ADD COLUMN IF NOT EXISTS refund_expected_on TEXT,
			ADD COLUMN IF NOT EXISTS refund_reminder_at TIMESTAMPTZ,
			ADD COLUMN IF NOT EXISTS refund_status VARCHAR(16)`,
		`ALTER TABLE entries
			DROP CONSTRAINT IF EXISTS entries_refundable_amount_check`,
		`ALTER TABLE entries
			ADD CONSTRAINT entries_refundable_amount_check
			CHECK (refundable_amount IS NULL OR (refundable_amount > 0 AND refundable_amount <= amount))`,
		`ALTER TABLE entries
			DROP CONSTRAINT IF EXISTS entries_refund_status_check`,
		`ALTER TABLE entries
			ADD CONSTRAINT entries_refund_status_check
			CHECK (refund_status IS NULL OR refund_status IN ('pending', 'received', 'written_off'))`,
		`ALTER TABLE entries
			DROP CONSTRAINT IF EXISTS entries_refund_tracking_check`,
		`ALTER TABLE entries
			ADD CONSTRAINT entries_refund_tracking_check
			CHECK (
				(refundable_amount IS NULL AND refund_expected_on IS NULL AND refund_reminder_at IS NULL AND refund_status IS NULL)
				OR
				(refundable_amount IS NOT NULL AND refund_expected_on IS NOT NULL AND refund_status IS NOT NULL)
			)`,
		`DO $$
		BEGIN
			IF EXISTS (
				SELECT 1 FROM information_schema.columns
				WHERE table_name = 'entries'
				  AND column_name = 'refund_expected_on'
				  AND data_type = 'date'
			) THEN
				ALTER TABLE entries
					ALTER COLUMN refund_expected_on TYPE TEXT
					USING to_char(refund_expected_on, 'YYYY-MM-DD');
			END IF;
		END $$`,
		`CREATE INDEX IF NOT EXISTS idx_entries_pending_refunds
			ON entries (refund_expected_on, refund_reminder_at)
			WHERE refund_status = 'pending'`,
		// See migrations/0053_unique_annual_fee_reminder.sql.
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_notifications_annual_fee_unique
			ON notifications (user_id, type, action_url)
			WHERE type = 'card.annual_fee'`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_notifications_refund_due_unique
			ON notifications (user_id, type, action_url)
			WHERE type = 'refund.due'`,
		// See migrations/0087_add_entry_refund_receipts.sql. AutoMigrate adds
		// the columns; the keys are replaced rather than trusted, because a
		// GORM-made one would be NO ACTION and block deleting either entry.
		`ALTER TABLE entries
			ADD COLUMN IF NOT EXISTS refund_resolved_at TIMESTAMPTZ,
			ADD COLUMN IF NOT EXISTS refund_entry_id BIGINT,
			ADD COLUMN IF NOT EXISTS refund_of_entry_id BIGINT,
			ADD COLUMN IF NOT EXISTS refund_split JSONB`,
		`ALTER TABLE entries DROP CONSTRAINT IF EXISTS fk_entries_refund_entry`,
		`ALTER TABLE entries ADD CONSTRAINT fk_entries_refund_entry
			FOREIGN KEY (refund_entry_id) REFERENCES entries(id) ON DELETE SET NULL`,
		`ALTER TABLE entries DROP CONSTRAINT IF EXISTS fk_entries_refund_of_entry`,
		`ALTER TABLE entries ADD CONSTRAINT fk_entries_refund_of_entry
			FOREIGN KEY (refund_of_entry_id) REFERENCES entries(id) ON DELETE SET NULL`,
		`CREATE INDEX IF NOT EXISTS idx_entries_refund_entry_id
			ON entries (refund_entry_id) WHERE refund_entry_id IS NOT NULL`,
		`CREATE INDEX IF NOT EXISTS idx_entries_refund_of_entry_id
			ON entries (refund_of_entry_id) WHERE refund_of_entry_id IS NOT NULL`,
		`UPDATE entries
			SET refund_resolved_at = updated_at
			WHERE refund_status IN ('received', 'written_off') AND refund_resolved_at IS NULL`,
		`UPDATE entries
			SET type = LOWER(type)
			WHERE LOWER(type) IN ('expense', 'income')`,
		`UPDATE entries
			SET source = LOWER(source)
			WHERE LOWER(source) IN ` + entrySourceList(),
		`ALTER TABLE accounts
			DROP CONSTRAINT IF EXISTS accounts_type_check`,
		`ALTER TABLE accounts
			ADD CONSTRAINT accounts_type_check
			CHECK (type IN ('cash', 'upi', 'bank', 'credit_card', 'debit_card', 'wallet', 'other'))`,
		`ALTER TABLE accounts
			DROP CONSTRAINT IF EXISTS accounts_credit_limit_non_negative_check`,
		`ALTER TABLE accounts
			ADD CONSTRAINT accounts_credit_limit_non_negative_check CHECK (credit_limit >= 0)`,
		`ALTER TABLE entries
			DROP CONSTRAINT IF EXISTS entries_amount_positive_check`,
		`ALTER TABLE entries
			ADD CONSTRAINT entries_amount_positive_check CHECK (amount > 0)`,
		`ALTER TABLE entries
			DROP CONSTRAINT IF EXISTS entries_type_check`,
		`ALTER TABLE entries
			ADD CONSTRAINT entries_type_check CHECK (type IN ('expense', 'income'))`,
		`ALTER TABLE entries
			DROP CONSTRAINT IF EXISTS entries_source_check`,
		`ALTER TABLE entries
			ADD CONSTRAINT entries_source_check CHECK (source IN ` + entrySourceList() + `)`, // See migrations/0051 and 0060.
		`ALTER TABLE entries
			DROP CONSTRAINT IF EXISTS fk_entries_owned_account`,
		`ALTER TABLE entries
			ADD CONSTRAINT fk_entries_owned_account
			FOREIGN KEY (user_id, account_id) REFERENCES accounts(user_id, id)`,
		// See migrations/0056_quick_prompt_details.sql.
		`ALTER TABLE quick_prompts
			ADD COLUMN IF NOT EXISTS type VARCHAR(10) NOT NULL DEFAULT 'expense',
			ADD COLUMN IF NOT EXISTS account_id BIGINT,
			ADD COLUMN IF NOT EXISTS merchant TEXT NOT NULL DEFAULT '',
			ADD COLUMN IF NOT EXISTS tag TEXT NOT NULL DEFAULT '',
			ADD COLUMN IF NOT EXISTS notes TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE quick_prompts DROP CONSTRAINT IF EXISTS quick_prompts_type_check`,
		`ALTER TABLE quick_prompts
			ADD CONSTRAINT quick_prompts_type_check CHECK (type IN ('expense', 'income'))`,
		`ALTER TABLE quick_prompts DROP CONSTRAINT IF EXISTS fk_quick_prompts_account`,
		`ALTER TABLE quick_prompts
			ADD CONSTRAINT fk_quick_prompts_account
			FOREIGN KEY (account_id) REFERENCES accounts(id) ON DELETE SET NULL`,
		`CREATE INDEX IF NOT EXISTS idx_quick_prompts_account_id ON quick_prompts (account_id)`,
		`CREATE INDEX IF NOT EXISTS idx_split_friends_user_archived
			ON split_friends (user_id, archived, name)`,
		`ALTER TABLE split_bills
			ADD COLUMN IF NOT EXISTS group_id BIGINT`,
		`CREATE TABLE IF NOT EXISTS split_groups (
			id BIGSERIAL PRIMARY KEY,
			user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			name TEXT NOT NULL,
			archived BOOLEAN NOT NULL DEFAULT FALSE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE TABLE IF NOT EXISTS split_group_members (
			id BIGSERIAL PRIMARY KEY,
			user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			group_id BIGINT NOT NULL REFERENCES split_groups(id) ON DELETE CASCADE,
			friend_id BIGINT NOT NULL REFERENCES split_friends(id) ON DELETE CASCADE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_split_groups_user_archived
			ON split_groups (user_id, archived, name)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_split_group_members_unique
			ON split_group_members (user_id, group_id, friend_id)`,
		`CREATE TABLE IF NOT EXISTS split_group_invites (
			id BIGSERIAL PRIMARY KEY,
			user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			group_id BIGINT NOT NULL REFERENCES split_groups(id) ON DELETE CASCADE,
			token TEXT NOT NULL UNIQUE,
			status VARCHAR(16) NOT NULL DEFAULT 'active',
			expires_at TIMESTAMPTZ,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`ALTER TABLE split_group_invites
			DROP CONSTRAINT IF EXISTS split_group_invites_status_check`,
		`ALTER TABLE split_group_invites
			ADD CONSTRAINT split_group_invites_status_check CHECK (status IN ('active', 'revoked'))`,
		`CREATE INDEX IF NOT EXISTS idx_split_group_invites_group_active
			ON split_group_invites (user_id, group_id, status, created_at DESC)`,
		// See migrations/0105_expire_split_group_invites.sql. Only a link from
		// before links expired has none, so this finds nothing after the first
		// deploy, bar one written by the old server while the new one started.
		`UPDATE split_group_invites
			SET expires_at = NOW() + INTERVAL '72 hours'
			WHERE expires_at IS NULL`,
		`CREATE TABLE IF NOT EXISTS split_group_direct_invites (
			id BIGSERIAL PRIMARY KEY,
			user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			group_id BIGINT NOT NULL REFERENCES split_groups(id) ON DELETE CASCADE,
			invite_id BIGINT NOT NULL REFERENCES split_group_invites(id) ON DELETE CASCADE,
			target_email VARCHAR(254) NOT NULL DEFAULT '',
			target_phone VARCHAR(32) NOT NULL DEFAULT '',
			invited_user_id BIGINT REFERENCES users(id) ON DELETE SET NULL,
			status VARCHAR(16) NOT NULL DEFAULT 'pending',
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`ALTER TABLE split_group_direct_invites
			DROP CONSTRAINT IF EXISTS split_group_direct_invites_target_check`,
		`ALTER TABLE split_group_direct_invites
			ADD CONSTRAINT split_group_direct_invites_target_check CHECK (target_email <> '' OR target_phone <> '')`,
		`ALTER TABLE split_group_direct_invites
			DROP CONSTRAINT IF EXISTS split_group_direct_invites_status_check`,
		`ALTER TABLE split_group_direct_invites
			ADD CONSTRAINT split_group_direct_invites_status_check CHECK (status IN ('pending', 'accepted', 'revoked'))`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_split_group_direct_invites_email_unique
			ON split_group_direct_invites (group_id, LOWER(target_email))
			WHERE target_email <> '' AND status = 'pending'`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_split_group_direct_invites_phone_unique
			ON split_group_direct_invites (group_id, target_phone)
			WHERE target_phone <> '' AND status = 'pending'`,
		`CREATE INDEX IF NOT EXISTS idx_split_group_direct_invites_invited_user
			ON split_group_direct_invites (invited_user_id, status, created_at DESC)`,
		`ALTER TABLE split_group_direct_invites
			ADD COLUMN IF NOT EXISTS friend_id BIGINT REFERENCES split_friends(id) ON DELETE SET NULL`,
		`CREATE INDEX IF NOT EXISTS idx_split_group_direct_invites_friend
			ON split_group_direct_invites (friend_id)
			WHERE friend_id IS NOT NULL`,
		`CREATE TABLE IF NOT EXISTS split_group_user_members (
			id BIGSERIAL PRIMARY KEY,
			group_id BIGINT NOT NULL REFERENCES split_groups(id) ON DELETE CASCADE,
			user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			role VARCHAR(16) NOT NULL DEFAULT 'member',
			status VARCHAR(16) NOT NULL DEFAULT 'active',
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`ALTER TABLE split_group_user_members
			DROP CONSTRAINT IF EXISTS split_group_user_members_role_check`,
		`ALTER TABLE split_group_user_members
			ADD CONSTRAINT split_group_user_members_role_check CHECK (role IN ('member'))`,
		`ALTER TABLE split_group_user_members
			DROP CONSTRAINT IF EXISTS split_group_user_members_status_check`,
		`ALTER TABLE split_group_user_members
			ADD CONSTRAINT split_group_user_members_status_check CHECK (status IN ('active', 'removed'))`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_split_group_user_members_unique
			ON split_group_user_members (group_id, user_id)`,
		`CREATE INDEX IF NOT EXISTS idx_split_group_user_members_user_active
			ON split_group_user_members (user_id, status, group_id)`,
		`CREATE TABLE IF NOT EXISTS split_group_member_links (
			id BIGSERIAL PRIMARY KEY,
			group_id BIGINT NOT NULL REFERENCES split_groups(id) ON DELETE CASCADE,
			slot VARCHAR(32) NOT NULL,
			user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			friend_id BIGINT NOT NULL REFERENCES split_friends(id) ON DELETE CASCADE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_split_group_member_links_unique
			ON split_group_member_links (group_id, slot, user_id)`,
		`CREATE INDEX IF NOT EXISTS idx_split_group_member_links_friend
			ON split_group_member_links (user_id, friend_id)`,
		`ALTER TABLE split_friends
			ADD COLUMN IF NOT EXISTS linked_user_id BIGINT REFERENCES users(id) ON DELETE SET NULL`,
		`ALTER TABLE users
			ADD COLUMN IF NOT EXISTS phone_normalized VARCHAR(10) NOT NULL DEFAULT ''`,
		`ALTER TABLE split_friends
			ADD COLUMN IF NOT EXISTS phone_normalized VARCHAR(10) NOT NULL DEFAULT ''`,
		`ALTER TABLE split_group_direct_invites
			ADD COLUMN IF NOT EXISTS target_phone_normalized VARCHAR(10) NOT NULL DEFAULT ''`,
		`UPDATE users
			SET phone_normalized = RIGHT(REGEXP_REPLACE(phone, '[^0-9]', '', 'g'), 10)
			WHERE phone IS NOT NULL AND LENGTH(REGEXP_REPLACE(phone, '[^0-9]', '', 'g')) >= 10`,
		`UPDATE split_friends
			SET phone_normalized = RIGHT(REGEXP_REPLACE(phone, '[^0-9]', '', 'g'), 10)
			WHERE phone <> '' AND LENGTH(REGEXP_REPLACE(phone, '[^0-9]', '', 'g')) >= 10`,
		`UPDATE split_group_direct_invites
			SET target_phone_normalized = RIGHT(REGEXP_REPLACE(target_phone, '[^0-9]', '', 'g'), 10)
			WHERE target_phone <> '' AND LENGTH(REGEXP_REPLACE(target_phone, '[^0-9]', '', 'g')) >= 10`,
		`CREATE INDEX IF NOT EXISTS idx_users_phone_normalized
			ON users (phone_normalized) WHERE phone_normalized <> ''`,
		`CREATE INDEX IF NOT EXISTS idx_split_friends_phone_normalized
			ON split_friends (phone_normalized) WHERE phone_normalized <> ''`,
		`CREATE INDEX IF NOT EXISTS idx_split_group_direct_invites_phone_normalized
			ON split_group_direct_invites (target_phone_normalized) WHERE target_phone_normalized <> ''`,
		`CREATE INDEX IF NOT EXISTS idx_split_friends_linked_user
			ON split_friends (linked_user_id)
			WHERE linked_user_id IS NOT NULL`,
		// Backfill the friend-to-user link for groups that were shared before
		// the column existed. Matching on a verified email or phone is the same
		// rule invite acceptance already uses to decide which friend row stands
		// for an arriving user.
		`UPDATE split_friends
			SET linked_user_id = users.id
			FROM users
			WHERE split_friends.linked_user_id IS NULL
				AND (
					(split_friends.email <> '' AND LOWER(split_friends.email) = LOWER(users.email))
					OR (split_friends.phone_normalized <> '' AND split_friends.phone_normalized = users.phone_normalized)
				)`,
		`ALTER TABLE split_groups
			ADD COLUMN IF NOT EXISTS kind VARCHAR(16) NOT NULL DEFAULT 'other'`,
		`ALTER TABLE split_groups
			ADD COLUMN IF NOT EXISTS default_split TEXT`,
		`ALTER TABLE split_groups
			DROP CONSTRAINT IF EXISTS split_groups_kind_check`,
		`ALTER TABLE split_groups
			ADD CONSTRAINT split_groups_kind_check CHECK (kind IN ('trip', 'home', 'couple', 'other'))`,
		`CREATE INDEX IF NOT EXISTS idx_split_bills_user_date
			ON split_bills (user_id, date DESC, created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_split_participants_user_friend
			ON split_participants (user_id, friend_id)`,
		`CREATE INDEX IF NOT EXISTS idx_split_settlements_user_friend
			ON split_settlements (user_id, friend_id, date DESC)`,
		`ALTER TABLE split_bills
			DROP CONSTRAINT IF EXISTS split_bills_total_amount_positive_check`,
		`ALTER TABLE split_bills
			ADD CONSTRAINT split_bills_total_amount_positive_check CHECK (total_amount > 0)`,
		`ALTER TABLE split_bills
			DROP CONSTRAINT IF EXISTS split_bills_currency_check`,
		`ALTER TABLE split_bills
			ADD CONSTRAINT split_bills_currency_check CHECK (currency = 'INR')`,
		`ALTER TABLE split_participants
			DROP CONSTRAINT IF EXISTS split_participants_share_amount_positive_check`,
		`ALTER TABLE split_participants
			ADD CONSTRAINT split_participants_share_amount_positive_check CHECK (share_amount > 0)`,
		`ALTER TABLE split_participants
			DROP CONSTRAINT IF EXISTS split_participants_direction_check`,
		`ALTER TABLE split_participants
			ADD CONSTRAINT split_participants_direction_check
			CHECK (direction IN ('friend_owes_user', 'user_owes_friend'))`,
		`ALTER TABLE split_settlements
			DROP CONSTRAINT IF EXISTS split_settlements_amount_positive_check`,
		`ALTER TABLE split_settlements
			ADD CONSTRAINT split_settlements_amount_positive_check CHECK (amount > 0)`,
		`ALTER TABLE split_settlements
			DROP CONSTRAINT IF EXISTS split_settlements_direction_check`,
		`ALTER TABLE split_settlements
			ADD CONSTRAINT split_settlements_direction_check
			CHECK (direction IN ('friend_paid_user', 'user_paid_friend'))`,
		// --- Split ledger integrity. See migrations/0043_repair_split_ledger.sql
		// for the full account of what these repair and why.
		//
		// The structural half runs every boot, because every statement in it is a
		// no-op once it has been applied. The repair half below does not: it
		// deletes rows, and this function runs on every start.
		`ALTER TABLE split_groups
			ADD COLUMN IF NOT EXISTS photo_url TEXT NOT NULL DEFAULT ''`,
		// An "other" group's own name and icon (migration 0067).
		`ALTER TABLE split_groups
			ADD COLUMN IF NOT EXISTS kind_label VARCHAR(32) NOT NULL DEFAULT ''`,
		`ALTER TABLE split_groups
			ADD COLUMN IF NOT EXISTS kind_icon VARCHAR(48) NOT NULL DEFAULT ''`,
		// Group balance alerts (migration 0068).
		`ALTER TABLE split_groups
			ADD COLUMN IF NOT EXISTS balance_alert_amount NUMERIC(19,2) NOT NULL DEFAULT 0`,
		`ALTER TABLE split_groups
			DROP CONSTRAINT IF EXISTS split_groups_balance_alert_amount_check`,
		`ALTER TABLE split_groups
			ADD CONSTRAINT split_groups_balance_alert_amount_check CHECK (balance_alert_amount >= 0)`,
		`CREATE TABLE IF NOT EXISTS split_group_balance_alerts (
			id BIGSERIAL PRIMARY KEY,
			group_id BIGINT NOT NULL REFERENCES split_groups(id) ON DELETE CASCADE,
			user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			friend_id BIGINT NOT NULL REFERENCES split_friends(id) ON DELETE CASCADE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_split_group_balance_alert_pair
			ON split_group_balance_alerts (group_id, user_id, friend_id)`,
		`ALTER TABLE split_settlements
			ADD COLUMN IF NOT EXISTS group_id BIGINT REFERENCES split_groups(id) ON DELETE CASCADE`,
		`CREATE INDEX IF NOT EXISTS idx_split_settlements_group
			ON split_settlements (group_id) WHERE group_id IS NOT NULL`,
		// A settlement's second side. See
		// migrations/0048_add_split_settlement_confirmation.sql for why the
		// default is 'confirmed' rather than 'pending'.
		`ALTER TABLE split_settlements
			ADD COLUMN IF NOT EXISTS status VARCHAR(16) NOT NULL DEFAULT 'confirmed'`,
		`ALTER TABLE split_settlements
			ADD COLUMN IF NOT EXISTS counterparty_user_id BIGINT REFERENCES users(id) ON DELETE SET NULL`,
		`ALTER TABLE split_settlements
			ADD COLUMN IF NOT EXISTS responded_at TIMESTAMPTZ`,
		`ALTER TABLE split_settlements
			DROP CONSTRAINT IF EXISTS split_settlements_status_check`,
		`ALTER TABLE split_settlements
			ADD CONSTRAINT split_settlements_status_check
			CHECK (status IN ('pending', 'confirmed', 'denied'))`,
		`CREATE INDEX IF NOT EXISTS idx_split_settlements_counterparty_status
			ON split_settlements (counterparty_user_id, status)
			WHERE counterparty_user_id IS NOT NULL`,
		// See migrations/0086_add_split_settlement_idempotency.sql: a "paid" or
		// "received" on a friend's EMI sent again finds the first settlement.
		`ALTER TABLE split_settlements
			ADD COLUMN IF NOT EXISTS idempotency_key VARCHAR(128)`,
		`CREATE TABLE IF NOT EXISTS money_write_claims (
    user_id BIGINT NOT NULL REFERENCES users(id),
    operation VARCHAR(32) NOT NULL,
    key VARCHAR(128) NOT NULL,
    digest CHAR(64) NOT NULL,
    resource_id BIGINT NOT NULL DEFAULT 0,
    PRIMARY KEY (user_id, operation, key)
)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_split_settlements_user_idempotency
			ON split_settlements (user_id, idempotency_key)
			WHERE idempotency_key IS NOT NULL`,
		// See migrations/0101_add_split_settlement_deleted_at.sql: a payment
		// record its author took back.
		`ALTER TABLE split_settlements
			ADD COLUMN IF NOT EXISTS deleted_at TIMESTAMPTZ`,
		// See migrations/0058_feedback_attachments.sql.
		`ALTER TABLE feedbacks
			ADD COLUMN IF NOT EXISTS attachments JSONB NOT NULL DEFAULT '[]'::jsonb`,
		// See migrations/0057_settlement_payment_mode.sql.
		`ALTER TABLE split_settlements
			ADD COLUMN IF NOT EXISTS payment_mode VARCHAR(24) NOT NULL DEFAULT ''`,
		`ALTER TABLE split_settlements
			DROP CONSTRAINT IF EXISTS split_settlements_payment_mode_check`,
		`ALTER TABLE split_settlements
			ADD CONSTRAINT split_settlements_payment_mode_check
			CHECK (payment_mode IN ('', 'cash', 'upi', 'bank_transfer', 'card', 'wallet', 'other'))`,
		`CREATE TABLE IF NOT EXISTS split_friend_merges (
			id BIGSERIAL PRIMARY KEY,
			user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			from_friend_id BIGINT NOT NULL REFERENCES split_friends(id) ON DELETE CASCADE,
			to_friend_id BIGINT NOT NULL REFERENCES split_friends(id) ON DELETE CASCADE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS idx_split_friend_merges_target
			ON split_friend_merges (user_id, to_friend_id)`,
		// A row can only be merged away once. Stated as its own index rather
		// than an inline UNIQUE on the column: an inline one becomes a
		// *constraint* named by Postgres, AutoMigrate looks for a GORM-named
		// one, and finding neither it tries to drop the name it expected and
		// fails the boot outright. An index the model does not declare is a
		// thing AutoMigrate has no opinion about.
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_split_friend_merges_source
			ON split_friend_merges (from_friend_id)`,
		// Participants are now a bill's rows in the schema, not just by
		// convention. Applied after the repair below has cleared the ones that
		// already have no bill, since the constraint cannot be added over them.
		`DELETE FROM split_participants
			WHERE NOT EXISTS (
				SELECT 1 FROM split_bills WHERE split_bills.id = split_participants.bill_id
			)`,
		`ALTER TABLE split_participants
			DROP CONSTRAINT IF EXISTS fk_split_participants_bill`,
		`ALTER TABLE split_participants
			ADD CONSTRAINT fk_split_participants_bill
			FOREIGN KEY (bill_id) REFERENCES split_bills(id) ON DELETE CASCADE`,

		// A ledger for one-time repairs, so a destructive fix can ship in this
		// function without running again on the next start.
		`CREATE TABLE IF NOT EXISTS product_installs (
    id VARCHAR(36) PRIMARY KEY,
    opened_at TIMESTAMPTZ,
    onboarding_completed_at TIMESTAMPTZ,
    signed_in_at TIMESTAMPTZ,
    utm_source VARCHAR(32) NOT NULL DEFAULT '',
    utm_medium VARCHAR(32) NOT NULL DEFAULT '',
    utm_campaign VARCHAR(32) NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
)`,
		`CREATE INDEX IF NOT EXISTS idx_product_installs_opened_at ON product_installs (opened_at)`,
		`CREATE INDEX IF NOT EXISTS idx_product_installs_created_at ON product_installs (created_at)`,
		`CREATE TABLE IF NOT EXISTS schema_repairs (
			name TEXT PRIMARY KEY,
			applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		// The one-time half. Every statement here deletes or rewrites rows that
		// predate the fixes above, and none of them should be applied to data
		// written afterwards:
		//
		//   - Bills stranded on an archived group. Deleting a group already takes
		//     the owner's own bills; a group shared with another member kept
		//     theirs, on a group no screen will open.
		//   - Settlements for a friend with no expense history at all. A
		//     settlement means "this much of what we owed each other is paid", so
		//     with nothing on either side it cannot describe a debt — only invent
		//     one. Re-running this on live data would silently delete a legitimate
		//     settlement recorded before the first expense, which is exactly why
		//     it is guarded.
		//   - Backfilling the group a legacy settlement belongs to, where the
		//     friend shares exactly one group with the user and there is no other
		//     ledger it could have settled.
		`DO $$
		BEGIN
			IF EXISTS (SELECT 1 FROM schema_repairs WHERE name = '0043_repair_split_ledger') THEN
				RETURN;
			END IF;

			DELETE FROM split_participants
			WHERE bill_id IN (
				SELECT b.id FROM split_bills b
				LEFT JOIN split_groups g ON g.id = b.group_id
				WHERE b.group_id IS NOT NULL AND (g.id IS NULL OR g.archived)
			);

			DELETE FROM split_bills b USING split_groups g
			WHERE b.group_id = g.id AND g.archived;

			DELETE FROM split_bills
			WHERE group_id IS NOT NULL
				AND NOT EXISTS (SELECT 1 FROM split_groups g WHERE g.id = split_bills.group_id);

			DELETE FROM split_settlements s
			WHERE s.group_id IS NULL
				AND NOT EXISTS (
					SELECT 1 FROM split_participants p
					WHERE p.user_id = s.user_id AND p.friend_id = s.friend_id
				);

			UPDATE split_settlements s
			SET group_id = single.group_id
			FROM (
				SELECT m.user_id, m.friend_id, MIN(m.group_id) AS group_id
				FROM split_group_members m
				JOIN split_groups g ON g.id = m.group_id AND NOT g.archived
				GROUP BY m.user_id, m.friend_id
				HAVING COUNT(DISTINCT m.group_id) = 1
			) AS single
			WHERE s.group_id IS NULL
				AND s.user_id = single.user_id
				AND s.friend_id = single.friend_id;

			INSERT INTO schema_repairs (name) VALUES ('0043_repair_split_ledger');
		END
		$$`,
		// AutoMigrate adds the shared detail columns. Backfill linked bills once;
		// later deployments must not overwrite explicit edits or cleared fields.
		// See migrations/0049_add_split_transaction_details.sql.
		`DO $$
		BEGIN
			IF EXISTS (SELECT 1 FROM schema_repairs WHERE name = '0049_add_split_transaction_details') THEN
				RETURN;
			END IF;
			UPDATE split_bills AS bill SET
				mode = COALESCE(entry.mode, ''), category = COALESCE(entry.category, ''),
				merchant = COALESCE(entry.merchant, ''), tag = COALESCE(entry.tag, ''),
				time = COALESCE(entry.time, ''), attachment = COALESCE(entry.attachment, '')
			FROM entries AS entry WHERE bill.entry_id = entry.id AND bill.user_id = entry.user_id;
			INSERT INTO schema_repairs (name) VALUES ('0049_add_split_transaction_details');
		END
		$$`,
		// A full refund used to end the pass but leave its unspent credits
		// spendable. applyRefund now revokes them; this takes back what earlier
		// refunds left behind, once. See migrations/0062_revoke_refunded_pass_credits.sql.
		`DO $$
		BEGIN
			IF EXISTS (SELECT 1 FROM schema_repairs WHERE name = '0062_revoke_refunded_pass_credits') THEN
				RETURN;
			END IF;
			WITH targets AS (
				SELECT grant_row.id, grant_row.user_id, grant_row.guest_device_id_hash, grant_row.credits_remaining
				FROM credit_grants AS grant_row
				WHERE grant_row.source = 'subscription_period'
					AND grant_row.credits_remaining > 0
					AND EXISTS (
						SELECT 1 FROM payments AS payment
						WHERE payment.subscription_id = grant_row.subscription_id
							AND payment.status = 'refunded'
					)
				FOR UPDATE
			), cleared AS (
				UPDATE credit_grants AS grant_row
				SET credits_remaining = 0, updated_at = NOW()
				FROM targets
				WHERE grant_row.id = targets.id
				RETURNING grant_row.id
			)
			INSERT INTO credit_ledger
				(user_id, guest_device_id_hash, grant_id, direction, credits, balance_after,
				 reason_code, idempotency_key, created_at)
			SELECT targets.user_id, targets.guest_device_id_hash, targets.id, 'expiry',
				targets.credits_remaining, 0, 'subscription_refund_revoked',
				'refund:grant:' || targets.id, NOW()
			FROM targets JOIN cleared ON cleared.id = targets.id
			ON CONFLICT DO NOTHING;
			INSERT INTO schema_repairs (name) VALUES ('0062_revoke_refunded_pass_credits');
		END
		$$`,
		// The monthly review's once-per-month guarantee lives in this index
		// rather than in the job that writes through it.
		`CREATE TABLE IF NOT EXISTS monthly_reviews (
			id BIGSERIAL PRIMARY KEY,
			user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			month CHAR(7) NOT NULL,
			total_spent NUMERIC(19,2) NOT NULL DEFAULT 0,
			transaction_count INTEGER NOT NULL DEFAULT 0,
			notification_id BIGINT REFERENCES notifications(id) ON DELETE SET NULL,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_monthly_review_once
			ON monthly_reviews (user_id, month)`,
		`CREATE INDEX IF NOT EXISTS idx_monthly_reviews_notification
			ON monthly_reviews (notification_id)`,
		// Credit card statements. AutoMigrate creates the columns; the
		// constraints and partial indexes below are the parts it cannot
		// express, and the unique index is what makes statement parsing
		// re-runnable without producing duplicate bills.
		`ALTER TABLE accounts
			ADD COLUMN IF NOT EXISTS statement_day INTEGER NOT NULL DEFAULT 0,
			ADD COLUMN IF NOT EXISTS reminder_days_before INTEGER NOT NULL DEFAULT 3,
			ADD COLUMN IF NOT EXISTS reminder_enabled BOOLEAN NOT NULL DEFAULT TRUE,
			ADD COLUMN IF NOT EXISTS card_ledger_reset_at TIMESTAMPTZ,
			ADD COLUMN IF NOT EXISTS card_ledger_reset_entry_id BIGINT,
			ADD COLUMN IF NOT EXISTS autopay_enabled BOOLEAN NOT NULL DEFAULT FALSE`,
		`ALTER TABLE accounts
			ADD COLUMN IF NOT EXISTS provider_id VARCHAR(64) NOT NULL DEFAULT '',
			ADD COLUMN IF NOT EXISTS last4 VARCHAR(4) NOT NULL DEFAULT '',
			ADD COLUMN IF NOT EXISTS upi_handle VARCHAR(120) NOT NULL DEFAULT '',
			ADD COLUMN IF NOT EXISTS wallet_nickname VARCHAR(120) NOT NULL DEFAULT '',
			ADD COLUMN IF NOT EXISTS account_nickname VARCHAR(120) NOT NULL DEFAULT ''`,
		`CREATE INDEX IF NOT EXISTS idx_accounts_provider_id ON accounts (provider_id)`,
		`UPDATE accounts
			SET last4 = identifier
			WHERE type IN ('bank', 'credit_card', 'debit_card')
				AND last4 = '' AND identifier ~ '^[0-9]{4}$'`,
		`UPDATE accounts
			SET upi_handle = identifier
			WHERE type = 'upi' AND upi_handle = '' AND identifier <> ''`,
		`UPDATE accounts
			SET wallet_nickname = identifier
			WHERE type = 'wallet' AND wallet_nickname = '' AND identifier <> ''`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_card_statement_once
			ON card_statements (user_id, account_id, statement_date)`,
		`CREATE INDEX IF NOT EXISTS idx_card_statements_account_date
			ON card_statements (account_id, statement_date DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_card_statements_due
			ON card_statements (due_date)
			WHERE status <> 'paid'`,
		`ALTER TABLE card_statements
			DROP CONSTRAINT IF EXISTS card_statements_amounts_non_negative`,
		`ALTER TABLE card_statements
			ADD CONSTRAINT card_statements_amounts_non_negative
			CHECK (total_due >= 0 AND minimum_due >= 0 AND paid_amount >= 0)`,
		`ALTER TABLE card_statements
			DROP CONSTRAINT IF EXISTS card_statements_cycle_ordered`,
		`ALTER TABLE card_statements
			ADD CONSTRAINT card_statements_cycle_ordered
			CHECK (cycle_end >= cycle_start AND due_date > statement_date)`,
		`ALTER TABLE card_statements
			DROP CONSTRAINT IF EXISTS card_statements_status_check`,
		`ALTER TABLE card_statements
			ADD CONSTRAINT card_statements_status_check
			CHECK (status IN ('draft', 'unpaid', 'partial', 'paid'))`,
		`CREATE INDEX IF NOT EXISTS idx_card_statement_payments_statement
			ON card_statement_payments (statement_id, paid_on DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_card_statement_payments_user
			ON card_statement_payments (user_id, paid_on DESC)`,
		`ALTER TABLE card_statement_payments
			DROP CONSTRAINT IF EXISTS card_statement_payments_amount_positive`,
		`ALTER TABLE card_statement_payments
			ADD CONSTRAINT card_statement_payments_amount_positive CHECK (amount > 0)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_card_statement_reminder_once
			ON card_statement_reminders (user_id, statement_id, kind)`,
		// Card EMI plans. The instalment status vocabulary is what stops the
		// same principal reducing the limit twice — see the migration.
		`CREATE INDEX IF NOT EXISTS idx_card_emi_plans_account
			ON card_emi_plans (account_id, status)`,
		`CREATE INDEX IF NOT EXISTS idx_card_emi_plans_user
			ON card_emi_plans (user_id, status)`,
		`ALTER TABLE card_emi_plans
			DROP CONSTRAINT IF EXISTS card_emi_plans_status_check`,
		`ALTER TABLE card_emi_plans
			ADD CONSTRAINT card_emi_plans_status_check
			CHECK (status IN ('active', 'closed', 'foreclosed'))`,
		`ALTER TABLE card_emi_plans
			DROP CONSTRAINT IF EXISTS card_emi_plans_principal_positive`,
		`ALTER TABLE card_emi_plans
			ADD CONSTRAINT card_emi_plans_principal_positive CHECK (principal > 0)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_card_emi_installment_once
			ON card_emi_installments (plan_id, seq)`,
		`CREATE INDEX IF NOT EXISTS idx_card_emi_installments_blocked
			ON card_emi_installments (account_id, status)`,
		`CREATE INDEX IF NOT EXISTS idx_card_emi_installments_due
			ON card_emi_installments (due_date)
			WHERE status = 'scheduled'`,
		`ALTER TABLE card_emi_installments
			DROP CONSTRAINT IF EXISTS card_emi_installments_status_check`,
		`ALTER TABLE card_emi_installments
			ADD CONSTRAINT card_emi_installments_status_check
			CHECK (status IN ('scheduled', 'billed', 'paid'))`,
		// Friend's EMI: see migrations/0085_create_emi_plan_payers.sql. The
		// models are deliberately not in AutoMigrate, so these foreign keys
		// are the only ones and they cascade as written.
		`CREATE TABLE IF NOT EXISTS emi_plan_payers (
			id BIGSERIAL PRIMARY KEY,
			plan_id BIGINT NOT NULL REFERENCES card_emi_plans(id) ON DELETE CASCADE,
			user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			friend_id BIGINT NOT NULL REFERENCES split_friends(id) ON DELETE CASCADE,
			group_id BIGINT NOT NULL REFERENCES split_groups(id) ON DELETE CASCADE,
			counterparty_user_id BIGINT REFERENCES users(id) ON DELETE SET NULL,
			monthly_amount NUMERIC(19,2) NOT NULL,
			first_month_extra NUMERIC(19,2) NOT NULL DEFAULT 0,
			pay_by_day INTEGER NOT NULL,
			status VARCHAR(16) NOT NULL DEFAULT 'pending',
			requested_at TIMESTAMPTZ,
			request_reminded_at TIMESTAMPTZ,
			responded_at TIMESTAMPTZ,
			reminders_muted BOOLEAN NOT NULL DEFAULT FALSE,
			last_viewed_at TIMESTAMPTZ,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_emi_plan_payers_plan
			ON emi_plan_payers (plan_id)`,
		`CREATE INDEX IF NOT EXISTS idx_emi_plan_payers_user
			ON emi_plan_payers (user_id)`,
		`CREATE INDEX IF NOT EXISTS idx_emi_plan_payers_counterparty
			ON emi_plan_payers (counterparty_user_id)`,
		`CREATE INDEX IF NOT EXISTS idx_emi_plan_payers_group
			ON emi_plan_payers (group_id)`,
		`CREATE INDEX IF NOT EXISTS idx_emi_plan_payers_friend
			ON emi_plan_payers (friend_id)`,
		`ALTER TABLE emi_plan_payers
			DROP CONSTRAINT IF EXISTS emi_plan_payers_status_check`,
		`ALTER TABLE emi_plan_payers
			ADD CONSTRAINT emi_plan_payers_status_check
			CHECK (status IN ` + sqlList(models.EMIPayerStatuses) + `)`,
		`ALTER TABLE emi_plan_payers
			DROP CONSTRAINT IF EXISTS emi_plan_payers_terms_check`,
		`ALTER TABLE emi_plan_payers
			ADD CONSTRAINT emi_plan_payers_terms_check
			CHECK (monthly_amount > 0 AND first_month_extra >= 0 AND pay_by_day BETWEEN 1 AND 31)`,
		`CREATE TABLE IF NOT EXISTS emi_payer_dues (
			id BIGSERIAL PRIMARY KEY,
			payer_id BIGINT NOT NULL REFERENCES emi_plan_payers(id) ON DELETE CASCADE,
			installment_id BIGINT NOT NULL REFERENCES card_emi_installments(id) ON DELETE CASCADE,
			seq INTEGER NOT NULL,
			pay_by DATE NOT NULL,
			amount NUMERIC(19,2) NOT NULL,
			split_bill_id BIGINT REFERENCES split_bills(id) ON DELETE SET NULL,
			nudged_at TIMESTAMPTZ,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_emi_payer_dues_installment
			ON emi_payer_dues (installment_id)`,
		`CREATE INDEX IF NOT EXISTS idx_emi_payer_dues_payer
			ON emi_payer_dues (payer_id, seq)`,
		`CREATE INDEX IF NOT EXISTS idx_emi_payer_dues_bill
			ON emi_payer_dues (split_bill_id)`,
		// See migrations/0106_add_emi_payer_rest_dues.sql.
		`ALTER TABLE emi_payer_dues ALTER COLUMN installment_id DROP NOT NULL`,
		`ALTER TABLE emi_payer_dues ADD COLUMN IF NOT EXISTS bill_on DATE`,
		`ALTER TABLE emi_payer_dues ADD COLUMN IF NOT EXISTS last_seq INTEGER`,
		`ALTER TABLE emi_payer_dues
			DROP CONSTRAINT IF EXISTS emi_payer_dues_amount_check`,
		`ALTER TABLE emi_payer_dues
			ADD CONSTRAINT emi_payer_dues_amount_check CHECK (amount > 0)`,
		`CREATE TABLE IF NOT EXISTS emi_payer_reminders (
			id BIGSERIAL PRIMARY KEY,
			due_id BIGINT NOT NULL REFERENCES emi_payer_dues(id) ON DELETE CASCADE,
			stage VARCHAR(24) NOT NULL,
			notification_id BIGINT REFERENCES notifications(id) ON DELETE SET NULL,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_emi_payer_reminder_once
			ON emi_payer_reminders (due_id, stage)`,
		`CREATE INDEX IF NOT EXISTS idx_emi_payer_reminders_notification
			ON emi_payer_reminders (notification_id)`,
		`ALTER TABLE emi_payer_reminders
			DROP CONSTRAINT IF EXISTS emi_payer_reminders_stage_check`,
		`ALTER TABLE emi_payer_reminders
			ADD CONSTRAINT emi_payer_reminders_stage_check
			CHECK (stage IN ` + sqlList(models.EMIPayerReminderStages) + `)`,
		// EMIs both ways: see migrations/0107_create_emi_offsets.sql.
		`CREATE TABLE IF NOT EXISTS emi_offset_agreements (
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
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_emi_offset_agreements_pair
			ON emi_offset_agreements (low_user_id, high_user_id)`,
		`CREATE INDEX IF NOT EXISTS idx_emi_offset_agreements_high_user
			ON emi_offset_agreements (high_user_id)`,
		`ALTER TABLE emi_offset_agreements
			DROP CONSTRAINT IF EXISTS emi_offset_agreements_status_check`,
		`ALTER TABLE emi_offset_agreements
			ADD CONSTRAINT emi_offset_agreements_status_check
			CHECK (status IN ` + sqlList(models.EMIOffsetAgreementStatuses) + `)`,
		`ALTER TABLE emi_offset_agreements
			DROP CONSTRAINT IF EXISTS emi_offset_agreements_pair_check`,
		`ALTER TABLE emi_offset_agreements
			ADD CONSTRAINT emi_offset_agreements_pair_check
			CHECK (low_user_id < high_user_id AND requested_by IN (low_user_id, high_user_id))`,
		`CREATE TABLE IF NOT EXISTS emi_offsets (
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
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_emi_offsets_dues
			ON emi_offsets (low_due_id, high_due_id)`,
		`CREATE INDEX IF NOT EXISTS idx_emi_offsets_high_due
			ON emi_offsets (high_due_id)`,
		`CREATE INDEX IF NOT EXISTS idx_emi_offsets_agreement
			ON emi_offsets (agreement_id)`,
		`ALTER TABLE emi_offsets
			DROP CONSTRAINT IF EXISTS emi_offsets_amount_check`,
		`ALTER TABLE emi_offsets
			ADD CONSTRAINT emi_offsets_amount_check CHECK (amount > 0)`,
		`ALTER TABLE split_settlements ADD COLUMN IF NOT EXISTS emi_offset_id BIGINT`,
		`ALTER TABLE split_settlements
			DROP CONSTRAINT IF EXISTS split_settlements_emi_offset_fkey`,
		`ALTER TABLE split_settlements
			ADD CONSTRAINT split_settlements_emi_offset_fkey
			FOREIGN KEY (emi_offset_id) REFERENCES emi_offsets(id) ON DELETE SET NULL`,
		`CREATE INDEX IF NOT EXISTS idx_split_settlements_emi_offset
			ON split_settlements (emi_offset_id) WHERE emi_offset_id IS NOT NULL`,
		// An EMI from the bank's letter: see migrations/0108_add_emi_letters.sql.
		`ALTER TABLE card_emi_installments
			ADD COLUMN IF NOT EXISTS charges_part NUMERIC(19,2) NOT NULL DEFAULT 0`,
		`ALTER TABLE card_emi_plans
			ADD COLUMN IF NOT EXISTS letter_files JSONB NOT NULL DEFAULT '[]'::jsonb`,
		`ALTER TABLE emi_plan_payers
			ADD COLUMN IF NOT EXISTS follow_card BOOLEAN NOT NULL DEFAULT FALSE`,
		// See migrations/0104_add_split_auto_reminders.sql (SPL-AUTOREMIND).
		`ALTER TABLE split_friends ADD COLUMN IF NOT EXISTS auto_remind_off BOOLEAN NOT NULL DEFAULT FALSE`,
		`CREATE TABLE IF NOT EXISTS split_reminder_cycles (
			id BIGSERIAL PRIMARY KEY,
			user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			friend_id BIGINT NOT NULL REFERENCES split_friends(id) ON DELETE CASCADE,
			owed_since DATE NOT NULL,
			manual_reminded_at TIMESTAMPTZ,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_split_reminder_cycle_pair
			ON split_reminder_cycles (user_id, friend_id)`,
		`CREATE TABLE IF NOT EXISTS split_reminder_sends (
			id BIGSERIAL PRIMARY KEY,
			cycle_id BIGINT NOT NULL REFERENCES split_reminder_cycles(id) ON DELETE CASCADE,
			stage VARCHAR(16) NOT NULL,
			channel VARCHAR(16) NOT NULL,
			notification_id BIGINT REFERENCES notifications(id) ON DELETE SET NULL,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_split_reminder_send_once
			ON split_reminder_sends (cycle_id, stage)`,
		`CREATE INDEX IF NOT EXISTS idx_split_reminder_sends_notification
			ON split_reminder_sends (notification_id)`,
		`ALTER TABLE split_reminder_sends
			DROP CONSTRAINT IF EXISTS split_reminder_sends_stage_check`,
		`ALTER TABLE split_reminder_sends
			ADD CONSTRAINT split_reminder_sends_stage_check
			CHECK (stage IN ` + sqlList(models.SplitReminderStages) + `)`,
		`ALTER TABLE split_reminder_sends
			DROP CONSTRAINT IF EXISTS split_reminder_sends_channel_check`,
		`ALTER TABLE split_reminder_sends
			ADD CONSTRAINT split_reminder_sends_channel_check
			CHECK (channel IN ` + sqlList(models.SplitReminderChannels) + `)`,
		`CREATE TABLE IF NOT EXISTS split_reminder_optouts (
			id BIGSERIAL PRIMARY KEY,
			user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			from_user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_split_reminder_optout_pair
			ON split_reminder_optouts (user_id, from_user_id)`,
		// See migrations/0073_resolve_answered_autopay_notifications.sql.
		// Confirm and Fix it used to mark an autopay notification read but not
		// resolved, so answered ones stayed in Needs you. Idempotent.
		`UPDATE notifications SET
			resolved_at = COALESCE(o.confirmed_at, o.reverted_at, NOW()),
			read_at = COALESCE(notifications.read_at, o.confirmed_at, o.reverted_at, NOW())
			FROM subscription_occurrences o
			WHERE notifications.resolved_at IS NULL
				AND notifications.user_id = o.user_id
				AND o.status IN ('confirmed', 'reverted')
				AND (notifications.id = o.notification_id
					OR notifications.action_url = '/subscription-occurrences/' || o.id)`,
		// See migrations/0088_backfill_server_entry_modes.sql. Entries the server
		// wrote onto an account (card EMIs, statement lines, card-bill payments)
		// had no mode; they take the one their account implies. Once only: a
		// builder that forgets the mode again should show up, not be quietly
		// filled on the next deploy.
		backfillServerEntryModesStatement(),
		// See migrations/0079_tag_test_users.sql. Accounts that are not real
		// customers stay usable but drop out of the admin console's numbers.
		`ALTER TABLE users
			ADD COLUMN IF NOT EXISTS is_test BOOLEAN NOT NULL DEFAULT FALSE,
			ADD COLUMN IF NOT EXISTS test_reason VARCHAR(16) NOT NULL DEFAULT '',
			ADD COLUMN IF NOT EXISTS test_marked_at TIMESTAMPTZ`,
		`CREATE INDEX IF NOT EXISTS idx_users_is_test ON users (is_test)`,
		`ALTER TABLE users DROP CONSTRAINT IF EXISTS users_test_reason_check`,
		`ALTER TABLE users
			ADD CONSTRAINT users_test_reason_check
			CHECK ((is_test AND test_reason IN ` + sqlList(models.UserTestReasons) + `) OR (NOT is_test AND test_reason = ''))`,
		// The one-time half: production's accounts from before the flag existed,
		// found on 2026-11-19. test_lab rows are guests that appeared within 14
		// hours of a production build upload and never returned past that day;
		// internal rows are the owner's secondary accounts (the owner's main
		// account stays real) and guests from before the first Play build or
		// from the owner's own reinstall bursts.
		// Each row matches on id AND its creation second, so on any database
		// other than production (staging, a fresh one) nothing matches. Guarded
		// so an admin who later un-flags an account is not overruled on deploy.
		`DO $$
		BEGIN
			IF EXISTS (SELECT 1 FROM schema_repairs WHERE name = '0079_tag_test_users') THEN
				RETURN;
			END IF;
			UPDATE users SET is_test = TRUE, test_reason = tagged.reason, test_marked_at = NOW()
			FROM (VALUES
				(2, TIMESTAMPTZ '2026-08-15 22:50:05+00', 'internal'),
				(3, TIMESTAMPTZ '2026-08-16 06:02:47+00', 'internal'),
				(4, TIMESTAMPTZ '2026-08-16 22:16:08+00', 'internal'),
				(6, TIMESTAMPTZ '2026-08-18 12:16:08+00', 'internal'),
				(8, TIMESTAMPTZ '2026-08-18 20:02:10+00', 'internal'),
				(9, TIMESTAMPTZ '2026-08-18 22:07:11+00', 'internal'),
				(10, TIMESTAMPTZ '2026-08-19 13:53:17+00', 'internal'),
				(11, TIMESTAMPTZ '2026-08-20 10:23:33+00', 'internal'),
				(13, TIMESTAMPTZ '2026-08-24 08:57:36+00', 'internal'),
				(14, TIMESTAMPTZ '2026-08-29 10:52:52+00', 'internal'),
				(15, TIMESTAMPTZ '2026-08-29 12:32:28+00', 'internal'),
				(16, TIMESTAMPTZ '2026-08-31 09:16:00+00', 'internal'),
				(17, TIMESTAMPTZ '2026-08-31 19:57:19+00', 'internal'),
				(18, TIMESTAMPTZ '2026-09-02 17:11:39+00', 'internal'),
				(19, TIMESTAMPTZ '2026-09-02 17:12:21+00', 'internal'),
				(20, TIMESTAMPTZ '2026-09-04 18:28:40+00', 'internal'),
				(21, TIMESTAMPTZ '2026-09-09 16:22:44+00', 'internal'),
				(22, TIMESTAMPTZ '2026-09-11 10:21:02+00', 'internal'),
				(23, TIMESTAMPTZ '2026-09-12 04:56:55+00', 'test_lab'),
				(24, TIMESTAMPTZ '2026-09-12 04:58:58+00', 'test_lab'),
				(25, TIMESTAMPTZ '2026-09-12 05:00:58+00', 'test_lab'),
				(26, TIMESTAMPTZ '2026-09-12 05:22:49+00', 'test_lab'),
				(29, TIMESTAMPTZ '2026-09-19 08:12:11+00', 'internal'),
				(31, TIMESTAMPTZ '2026-09-21 07:25:51+00', 'internal'),
				(32, TIMESTAMPTZ '2026-09-21 07:25:58+00', 'internal'),
				(33, TIMESTAMPTZ '2026-09-21 07:29:18+00', 'internal'),
				(34, TIMESTAMPTZ '2026-09-21 07:55:05+00', 'test_lab'),
				(35, TIMESTAMPTZ '2026-09-21 10:18:48+00', 'test_lab'),
				(36, TIMESTAMPTZ '2026-09-21 11:01:13+00', 'test_lab'),
				(37, TIMESTAMPTZ '2026-09-21 11:02:13+00', 'test_lab'),
				(38, TIMESTAMPTZ '2026-09-21 11:05:21+00', 'test_lab'),
				(39, TIMESTAMPTZ '2026-09-21 11:33:57+00', 'test_lab'),
				(41, TIMESTAMPTZ '2026-09-26 02:49:31+00', 'internal'),
				(42, TIMESTAMPTZ '2026-09-26 02:55:33+00', 'internal'),
				(43, TIMESTAMPTZ '2026-09-26 03:17:24+00', 'internal'),
				(44, TIMESTAMPTZ '2026-10-03 10:30:58+00', 'test_lab'),
				(45, TIMESTAMPTZ '2026-10-03 10:32:31+00', 'test_lab'),
				(46, TIMESTAMPTZ '2026-10-03 10:38:01+00', 'test_lab'),
				(47, TIMESTAMPTZ '2026-10-03 11:06:56+00', 'test_lab'),
				(49, TIMESTAMPTZ '2026-10-19 08:41:08+00', 'test_lab'),
				(50, TIMESTAMPTZ '2026-10-19 08:46:49+00', 'test_lab'),
				(51, TIMESTAMPTZ '2026-10-19 08:51:46+00', 'test_lab'),
				(52, TIMESTAMPTZ '2026-10-19 10:31:28+00', 'test_lab'),
				(53, TIMESTAMPTZ '2026-10-19 10:58:57+00', 'test_lab'),
				(54, TIMESTAMPTZ '2026-10-21 16:04:08+00', 'internal'),
				(55, TIMESTAMPTZ '2026-10-21 16:23:58+00', 'test_lab'),
				(56, TIMESTAMPTZ '2026-10-21 16:24:11+00', 'test_lab'),
				(57, TIMESTAMPTZ '2026-10-21 17:14:38+00', 'test_lab'),
				(58, TIMESTAMPTZ '2026-10-21 19:23:18+00', 'internal'),
				(60, TIMESTAMPTZ '2026-10-23 14:13:01+00', 'test_lab'),
				(61, TIMESTAMPTZ '2026-10-23 14:47:09+00', 'test_lab'),
				(65, TIMESTAMPTZ '2026-10-23 16:39:44+00', 'test_lab'),
				(66, TIMESTAMPTZ '2026-10-26 18:00:46+00', 'test_lab'),
				(67, TIMESTAMPTZ '2026-10-26 18:01:32+00', 'test_lab'),
				(68, TIMESTAMPTZ '2026-10-26 18:35:51+00', 'test_lab'),
				(69, TIMESTAMPTZ '2026-10-26 20:38:59+00', 'test_lab'),
				(76, TIMESTAMPTZ '2026-11-05 04:20:07+00', 'test_lab'),
				(77, TIMESTAMPTZ '2026-11-05 04:52:17+00', 'test_lab'),
				(78, TIMESTAMPTZ '2026-11-05 05:31:41+00', 'test_lab'),
				(79, TIMESTAMPTZ '2026-11-05 12:29:51+00', 'test_lab'),
				(81, TIMESTAMPTZ '2026-11-10 02:01:53+00', 'test_lab'),
				(82, TIMESTAMPTZ '2026-11-10 02:49:16+00', 'test_lab'),
				(83, TIMESTAMPTZ '2026-11-10 02:50:49+00', 'test_lab'),
				(90, TIMESTAMPTZ '2026-11-18 03:59:41+00', 'test_lab'),
				(91, TIMESTAMPTZ '2026-11-18 04:00:26+00', 'test_lab'),
				(92, TIMESTAMPTZ '2026-11-18 04:34:09+00', 'test_lab'),
				(93, TIMESTAMPTZ '2026-11-18 04:34:29+00', 'test_lab')
			) AS tagged(id, created_second, reason)
			WHERE users.id = tagged.id
				AND date_trunc('second', users.created_at) = tagged.created_second
				AND NOT users.is_test;
			INSERT INTO schema_repairs (name) VALUES ('0079_tag_test_users');
		END
		$$`,
	}
}
