package billing

// Taking a pass's credits back, and signing a guest in, both rewrite grants
// that an AI read may be changing at that moment. These need a real PostgreSQL
// too; see credits_postgres_test.go for how to run them.

import (
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"finnri/internal/ai"
	"finnri/internal/models"
)

// testPass is a bought or gifted pass, with what ends it.
type testPass struct {
	kind         string // "refund" or "gift"
	subscription models.UserSubscription
	payment      models.Payment
}

var passKinds = []string{"refund", "gift"}

func postgresTestPass(t *testing.T, db *gorm.DB, userID uint, kind string) testPass {
	t.Helper()
	var plan models.Plan
	if err := db.Order("id").First(&plan).Error; err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	pass := testPass{kind: kind, subscription: models.UserSubscription{
		UserID: userID, PlanID: plan.ID, Status: "active", Provider: "razorpay",
		CurrentPeriodStart: now.Add(-time.Hour), CurrentPeriodEnd: now.Add(30 * 24 * time.Hour),
	}}
	if kind == "gift" {
		pass.subscription.Provider = "gift"
	}
	if err := db.Omit("User", "Plan").Create(&pass.subscription).Error; err != nil {
		t.Fatal(err)
	}
	if kind == "refund" {
		pass.payment = models.Payment{
			UserID: &userID, PlanID: plan.ID, Provider: "razorpay",
			ProviderOrderID: fmt.Sprintf("order_%d", pass.subscription.ID), Status: models.PaymentStatusCaptured,
			AmountMinor: 14900, Currency: "INR", SubscriptionID: &pass.subscription.ID,
		}
		if err := db.Create(&pass.payment).Error; err != nil {
			t.Fatal(err)
		}
	}
	return pass
}

func postgresPassGrant(t *testing.T, db *gorm.DB, pass testPass, credits int, expiresIn time.Duration) models.CreditGrant {
	t.Helper()
	now := time.Now().UTC()
	expiresAt := now.Add(expiresIn)
	grant := models.CreditGrant{
		UserID: &pass.subscription.UserID, Source: GrantSourceSubscriptionPeriod,
		CreditsGranted: credits, CreditsRemaining: credits,
		// valid_from is part of the key that stops a period being granted twice.
		ValidFrom: now.Add(-time.Hour - time.Duration(credits)*time.Millisecond),
		ExpiresAt: &expiresAt, SubscriptionID: &pass.subscription.ID,
	}
	if err := db.Create(&grant).Error; err != nil {
		t.Fatal(err)
	}
	return grant
}

// end does what the refund webhook, or the admin's gift revoke, does in one
// transaction: mark the money or the pass gone, then take the credits.
func (pass testPass) end(db *gorm.DB) (int, error) {
	revoked := 0
	err := db.Transaction(func(tx *gorm.DB) error {
		if pass.kind == "refund" {
			if err := tx.Model(&models.Payment{}).Where("id = ?", pass.payment.ID).
				Update("status", models.PaymentStatusRefunded).Error; err != nil {
				return err
			}
		}
		if err := tx.Model(&models.UserSubscription{}).Where("id = ?", pass.subscription.ID).
			Update("status", "cancelled").Error; err != nil {
			return err
		}
		var err error
		if pass.kind == "gift" {
			revoked, err = RevokeGiftedPassCreditsTx(tx, pass.subscription.ID)
		} else {
			revoked, err = RevokeSubscriptionCreditsTx(tx, pass.subscription.ID)
		}
		return err
	})
	return revoked, err
}

// ledgerMismatches lists the grants whose ledger rows do not add up to their
// balance, or whose last row states a different one. The grants these tests
// make by hand have no opening row, so the sum starts from what was granted.
func ledgerMismatches(t *testing.T, db *gorm.DB, grants ...models.CreditGrant) []string {
	t.Helper()
	var mismatches []string
	for _, grant := range grants {
		var current models.CreditGrant
		if err := db.First(&current, grant.ID).Error; err != nil {
			t.Fatal(err)
		}
		var rows []models.CreditLedger
		if err := db.Where("grant_id = ?", grant.ID).Order("id").Find(&rows).Error; err != nil {
			t.Fatal(err)
		}
		balance := grant.CreditsGranted
		for _, row := range rows {
			switch row.Direction {
			case LedgerDirectionDebit, LedgerDirectionExpiry:
				balance -= row.Credits
			case LedgerDirectionRefund:
				balance += row.Credits
			}
		}
		if balance != current.CreditsRemaining {
			mismatches = append(mismatches, fmt.Sprintf("grant %d: ledger says %d, grant says %d", grant.ID, balance, current.CreditsRemaining))
		}
		if len(rows) > 0 && rows[len(rows)-1].BalanceAfter != current.CreditsRemaining {
			mismatches = append(mismatches, fmt.Sprintf("grant %d: last ledger row says %d, grant says %d",
				grant.ID, rows[len(rows)-1].BalanceAfter, current.CreditsRemaining))
		}
	}
	return mismatches
}

func grantBalance(t *testing.T, db *gorm.DB, id uint) int {
	t.Helper()
	var grant models.CreditGrant
	if err := db.First(&grant, id).Error; err != nil {
		t.Fatal(err)
	}
	return grant.CreditsRemaining
}

// A revoke that starts while another write to the grant is still open must
// take what that write leaves, not skip the grant. The second case is a grant
// that looks empty until the open write, a returned read, commits.
func TestPostgresRevokeTakesWhatAnOpenWriteLeaves(t *testing.T) {
	db := setupPostgresCreditDB(t)

	cases := []struct {
		name        string
		start       int
		change      int
		wantRevoked int
	}{
		{"a read is being charged", 3500, -5, 3495},
		{"a read is being returned to an emptied grant", 0, 5, 5},
	}
	for _, kind := range passKinds {
		for i, tc := range cases {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				user := postgresTestUser(t, db, fmt.Sprintf("open_%s_%d", kind, i))
				pass := postgresTestPass(t, db, user.ID, kind)
				grant := postgresPassGrant(t, db, pass, 3500, 24*time.Hour)
				if err := db.Model(&grant).Update("credits_remaining", tc.start).Error; err != nil {
					t.Fatal(err)
				}

				writer := db.Begin()
				defer writer.Rollback()
				if err := writer.Model(&models.CreditGrant{}).Where("id = ?", grant.ID).
					Update("credits_remaining", gorm.Expr("credits_remaining + ?", tc.change)).Error; err != nil {
					t.Fatal(err)
				}

				var revoked int
				done := make(chan error, 1)
				go func() {
					var err error
					revoked, err = pass.end(db)
					done <- err
				}()
				finished := waitForBlockedBackendOr(t, db, done)
				if err := writer.Commit().Error; err != nil {
					t.Fatal(err)
				}
				if err := <-finished; err != nil {
					t.Fatal(err)
				}

				if balance := grantBalance(t, db, grant.ID); balance != 0 || revoked != tc.wantRevoked {
					t.Fatalf("expected %d revoked and nothing left, got %d revoked and %d left", tc.wantRevoked, revoked, balance)
				}
				var row models.CreditLedger
				if err := db.Where("grant_id = ? AND direction = ?", grant.ID, LedgerDirectionExpiry).First(&row).Error; err != nil {
					t.Fatal(err)
				}
				if row.Credits != tc.wantRevoked || row.BalanceAfter != 0 {
					t.Fatalf("expected a ledger row for %d leaving 0, got %d leaving %d", tc.wantRevoked, row.Credits, row.BalanceAfter)
				}
			})
		}
	}
}

// waitForBlockedBackendOr waits until a query is blocked on a lock, or until
// the call under test returns without ever blocking. The channel it returns
// still delivers that call's result.
func waitForBlockedBackendOr(t *testing.T, db *gorm.DB, done chan error) chan error {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			replay := make(chan error, 1)
			replay <- err
			return replay
		default:
		}
		if blockedBackends(t, db) > 0 {
			return done
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("nothing waited on a lock")
	return nil
}

func blockedBackends(t *testing.T, db *gorm.DB) int64 {
	t.Helper()
	var blocked int64
	if err := db.Raw("SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'").
		Scan(&blocked).Error; err != nil {
		t.Fatal(err)
	}
	return blocked
}

// A pass ends while its owner is cancelling one read and starting another. The
// read being cancelled took from both of the pass's grants, so the refund and
// the revoke each need both rows: neither may deadlock, and nothing may be
// left to spend.
func TestPostgresRevokeDuringReadTrafficLeavesNothing(t *testing.T) {
	db := setupPostgresCreditDB(t)
	service := NewCreditService(db)

	for _, kind := range passKinds {
		t.Run(kind, func(t *testing.T) {
			const rounds = 150
			leaked, failed, inconsistent := 0, 0, 0
			var firstErr error
			var firstMismatch string
			for round := range rounds {
				user := postgresTestUser(t, db, fmt.Sprintf("traffic_%s_%d", kind, round))
				pass := postgresTestPass(t, db, user.ID, kind)
				sooner := postgresPassGrant(t, db, pass, 3, 24*time.Hour)
				later := postgresPassGrant(t, db, pass, 3500, 48*time.Hour)
				subject := SubjectForUser(user.ID)
				open, _, err := service.ReserveCredits(subject, ai.ActionTransactionParseText, "")
				if err != nil {
					t.Fatal(err)
				}

				errs := together(
					func() error { _, err := pass.end(db); return err },
					func() error { _, err := service.CancelReservation(open.ID); return err },
					func() error {
						_, _, err := service.ReserveCredits(subject, ai.ActionTransactionParseText, "")
						if errors.Is(err, ErrAllowanceDenied) {
							return nil
						}
						return err
					},
				)
				if err := errors.Join(errs...); err != nil {
					failed++
					if firstErr == nil {
						firstErr = err
					}
					continue
				}
				if grantBalance(t, db, sooner.ID)+grantBalance(t, db, later.ID) != 0 {
					leaked++
				}
				totals := postgresTotals(t, db, subject)
				mismatches := ledgerMismatches(t, db, sooner, later)
				if totals.ledger != totals.charged || totals.daily != totals.charged || len(mismatches) > 0 {
					inconsistent++
					if firstMismatch == "" {
						firstMismatch = fmt.Sprintf("%+v %v", totals, mismatches)
					}
				}
			}
			if leaked > 0 || failed > 0 || inconsistent > 0 {
				t.Errorf("of %d rounds: credits left spendable in %d, a request failed in %d (first: %v), records disagree in %d %s",
					rounds, leaked, failed, firstErr, inconsistent, firstMismatch)
			}
		})
	}
}

// The same two, in the one order that deadlocks without the subject lock: the
// revoke is waiting for the first grant when the cancel, which returns to the
// second grant before the first, arrives.
func TestPostgresRevokeAndCancelAcrossGrantsTakeTurns(t *testing.T) {
	db := setupPostgresCreditDB(t)
	service := NewCreditService(db)

	for _, kind := range passKinds {
		t.Run(kind, func(t *testing.T) {
			user := postgresTestUser(t, db, "turns_"+kind)
			pass := postgresTestPass(t, db, user.ID, kind)
			sooner := postgresPassGrant(t, db, pass, 3, 24*time.Hour)
			later := postgresPassGrant(t, db, pass, 3500, 48*time.Hour)
			open, _, err := service.ReserveCredits(SubjectForUser(user.ID), ai.ActionTransactionParseText, "")
			if err != nil {
				t.Fatal(err)
			}

			blocker := db.Begin()
			defer blocker.Rollback()
			if err := blocker.Exec("SELECT id FROM credit_grants WHERE id = ? FOR UPDATE", sooner.ID).Error; err != nil {
				t.Fatal(err)
			}
			revoked := make(chan error, 1)
			go func() { _, err := pass.end(db); revoked <- err }()
			waitForBlockedBackends(t, db, 1)
			cancelled := make(chan error, 1)
			go func() { _, err := service.CancelReservation(open.ID); cancelled <- err }()
			waitForBlockedBackends(t, db, 2)
			if err := blocker.Commit().Error; err != nil {
				t.Fatal(err)
			}

			if err := errors.Join(<-revoked, <-cancelled); err != nil {
				t.Fatal(err)
			}
			if left := grantBalance(t, db, sooner.ID) + grantBalance(t, db, later.ID); left != 0 {
				t.Fatalf("expected nothing left to spend, got %d", left)
			}
			if mismatches := ledgerMismatches(t, db, sooner, later); len(mismatches) > 0 {
				t.Fatal(strings.Join(mismatches, "; "))
			}
		})
	}
}

func waitForBlockedBackends(t *testing.T, db *gorm.DB, want int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for blockedBackends(t, db) < want {
		if time.Now().After(deadline) {
			t.Fatalf("expected %d queries waiting on a lock", want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A read that is returned after its pass ended is no longer charged, but its
// credits must not become spendable again.
func TestPostgresRefundAfterRevokeStaysRevoked(t *testing.T) {
	db := setupPostgresCreditDB(t)
	service := NewCreditService(db)
	zero := 0

	returns := []struct {
		name string
		give func(eventID uint) error
	}{
		{"cancel", func(id uint) error { _, err := service.CancelReservation(id); return err }},
		{"free failed read", func(id uint) error {
			_, err := service.FinalizeUsage(id, ProviderUsage{Status: UsageStatusFailedAfterProvider, FinalCredits: &zero})
			return err
		}},
	}
	passes := []struct {
		name    string
		kind    string
		credits int
		// A refund only moves an active subscription to cancelled.
		subscriptionStatus string
		reason             string
	}{
		{"refunded", "refund", 3500, "cancelled", ReasonSubscriptionRefunded},
		{"refunded with nothing left", "refund", 5, "cancelled", ReasonSubscriptionRefunded},
		{"refunded after it lapsed", "refund", 3500, "expired", ReasonSubscriptionRefunded},
		{"gift revoked", "gift", 3500, "cancelled", ReasonGiftPassRevoked},
		{"gift revoked with nothing left", "gift", 5, "cancelled", ReasonGiftPassRevoked},
	}
	for i, tp := range passes {
		for j, tc := range returns {
			t.Run(tp.name+"/"+tc.name, func(t *testing.T) {
				user := postgresTestUser(t, db, fmt.Sprintf("after_%d_%d", i, j))
				pass := postgresTestPass(t, db, user.ID, tp.kind)
				grant := postgresPassGrant(t, db, pass, tp.credits, 24*time.Hour)
				subject := SubjectForUser(user.ID)
				open, _, err := service.ReserveCredits(subject, ai.ActionTransactionParseText, "")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := pass.end(db); err != nil {
					t.Fatal(err)
				}
				if err := db.Model(&models.UserSubscription{}).Where("id = ?", pass.subscription.ID).
					Update("status", tp.subscriptionStatus).Error; err != nil {
					t.Fatal(err)
				}

				if err := tc.give(open.ID); err != nil {
					t.Fatal(err)
				}

				available, err := availableCredits(db, subject, time.Now().UTC())
				if err != nil {
					t.Fatal(err)
				}
				if balance := grantBalance(t, db, grant.ID); balance != 0 || available != 0 {
					t.Fatalf("expected nothing spendable, got balance %d, available %d", balance, available)
				}
				if totals := postgresTotals(t, db, subject); totals.ledger != 0 || totals.charged != 0 || totals.daily != 0 {
					t.Fatalf("expected the read to cost nothing, got %+v", totals)
				}
				if mismatches := ledgerMismatches(t, db, grant); len(mismatches) > 0 {
					t.Fatal(strings.Join(mismatches, "; "))
				}
				var taken models.CreditLedger
				if err := db.Where("grant_id = ? AND direction = ? AND ai_usage_event_id = ?", grant.ID, LedgerDirectionExpiry, open.ID).
					First(&taken).Error; err != nil {
					t.Fatalf("expected a ledger row taking the returned credits back: %v", err)
				}
				if taken.Credits != 5 || taken.ReasonCode != tp.reason {
					t.Fatalf("expected 5 taken back as %s, got %d as %s", tp.reason, taken.Credits, taken.ReasonCode)
				}
				// The return's own row states the balance the grant really has:
				// its credits never reached it.
				var returned models.CreditLedger
				if err := db.Where("grant_id = ? AND direction = ? AND ai_usage_event_id = ?", grant.ID, LedgerDirectionRefund, open.ID).
					First(&returned).Error; err != nil {
					t.Fatal(err)
				}
				if returned.BalanceAfter != 0 {
					t.Fatalf("expected the return's ledger row to state 0, got %d", returned.BalanceAfter)
				}
				// Revoking again finds nothing and must not collide with the rows above.
				if again, err := pass.end(db); err != nil || again != 0 {
					t.Fatalf("second revoke: %d, %v", again, err)
				}
			})
		}
	}

	// Part of the money back leaves the pass running, so a return still counts.
	t.Run("partial refund", func(t *testing.T) {
		user := postgresTestUser(t, db, "partial_refund")
		pass := postgresTestPass(t, db, user.ID, "refund")
		grant := postgresPassGrant(t, db, pass, 3500, 24*time.Hour)
		open, _, err := service.ReserveCredits(SubjectForUser(user.ID), ai.ActionTransactionParseText, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&pass.payment).Update("amount_refunded_minor", 5000).Error; err != nil {
			t.Fatal(err)
		}
		if _, err := service.CancelReservation(open.ID); err != nil {
			t.Fatal(err)
		}
		if balance := grantBalance(t, db, grant.ID); balance != 3500 {
			t.Fatalf("expected the read back on a running pass, got %d", balance)
		}
	})
}

func postgresGuest(t *testing.T, service *CreditService, deviceID string) (CreditSubject, models.CreditGrant) {
	t.Helper()
	grant, _, err := service.EnsureGuestTrialGrant(deviceID, "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	return SubjectForGuestDeviceID(deviceID), grant
}

func promote(db *gorm.DB, service *CreditService, userID uint, deviceID string) error {
	return db.Transaction(func(tx *gorm.DB) error {
		return service.PromoteGuestDeviceToUser(tx, userID, deviceID)
	})
}

// A write to the guest's trial that is still open when sign-in starts must
// survive it.
func TestPostgresSignInKeepsAnOpenChargeToTheGuestTrial(t *testing.T) {
	db := setupPostgresCreditDB(t)
	service := NewCreditService(db)
	user := postgresTestUser(t, db, "sign_in_open")
	_, grant := postgresGuest(t, service, "sign-in-open")

	writer := db.Begin()
	defer writer.Rollback()
	if err := writer.Model(&models.CreditGrant{}).Where("id = ?", grant.ID).
		Update("credits_remaining", gorm.Expr("credits_remaining - ?", 5)).Error; err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- promote(db, service, user.ID, "sign-in-open") }()
	finished := waitForBlockedBackendOr(t, db, done)
	if err := writer.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if err := <-finished; err != nil {
		t.Fatal(err)
	}

	if balance := grantBalance(t, db, grant.ID); balance != LoggedInFreeTrialCredits-5 {
		t.Fatalf("expected the charge to survive sign-in and leave %d, got %d", LoggedInFreeTrialCredits-5, balance)
	}
}

// Sign-in adds the guest's count for the day to the user's. A change to either
// row that is still open when it starts must be in the total.
func TestPostgresSignInKeepsOpenChangesToTheDailyCount(t *testing.T) {
	db := setupPostgresCreditDB(t)
	service := NewCreditService(db)
	now := time.Now().UTC()

	for _, side := range []string{"guest", "user"} {
		t.Run(side+" row", func(t *testing.T) {
			deviceID := "daily-sign-in-" + side
			user := postgresTestUser(t, db, "daily_sign_in_"+side)
			guest := SubjectForGuestDeviceID(deviceID)
			account := SubjectForUser(user.ID)
			for subject, used := range map[*CreditSubject]int{&guest: 5, &account: 10} {
				if err := adjustDailyUsage(db, *subject, now, used); err != nil {
					t.Fatal(err)
				}
			}
			changed := guest
			if side == "user" {
				changed = account
			}

			writer := db.Begin()
			defer writer.Rollback()
			if err := adjustDailyUsage(writer, changed, now, 5); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- promote(db, service, user.ID, deviceID) }()
			finished := waitForBlockedBackendOr(t, db, done)
			if err := writer.Commit().Error; err != nil {
				t.Fatal(err)
			}
			if err := <-finished; err != nil {
				t.Fatal(err)
			}

			if used := postgresTotals(t, db, account).daily; used != 20 {
				t.Fatalf("expected 20 used today after sign-in, got %d", used)
			}
		})
	}
}

// A guest read part way through its charge during sign-in is in
// TestPostgresSignInWaitsForAGuestReadBeingCharged (credits_followup_postgres_test.go).

// A settlement that looked up its read before sign-in moved it must still take
// turns with the account's settlements: otherwise two of them settle one read,
// and the one that answered the user is overwritten by a free cancel.
func TestPostgresSettlementFollowsAReadThroughSignIn(t *testing.T) {
	db := setupPostgresCreditDB(t)
	service := NewCreditService(db)
	user := postgresTestUser(t, db, "moved_read")
	guest, grant := postgresGuest(t, service, "moved-read")
	open, _, err := service.ReserveCredits(guest, ai.ActionTransactionParseText, "")
	if err != nil {
		t.Fatal(err)
	}

	// Holds the first settlement between finding the owner and locking it.
	var armed atomic.Bool
	reached, release := make(chan struct{}), make(chan struct{})
	if err := db.Callback().Raw().Before("gorm:raw").Register("test:pause_before_lock", func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), "pg_advisory_xact_lock") && armed.CompareAndSwap(true, false) {
			close(reached)
			<-release
		}
	}); err != nil {
		t.Fatal(err)
	}

	armed.Store(true)
	var answered models.AIUsageEvent
	answer := make(chan error, 1)
	go func() {
		var err error
		answered, err = service.FinalizeUsage(open.ID, ProviderUsage{Status: UsageStatusSucceeded})
		answer <- err
	}()
	select {
	case <-reached:
	case <-time.After(5 * time.Second):
		t.Fatal("the settlement never asked for a lock")
	}

	if err := promote(db, service, user.ID, "moved-read"); err != nil {
		t.Fatal(err)
	}

	// Stops the cancel after it has seen the read as unsettled.
	blocker := db.Begin()
	defer blocker.Rollback()
	if err := blocker.Exec("SELECT id FROM credit_grants WHERE id = ? FOR UPDATE", grant.ID).Error; err != nil {
		t.Fatal(err)
	}
	cancelled := make(chan error, 1)
	go func() {
		_, err := service.CancelReservation(open.ID)
		cancelled <- err
	}()
	waitForBlockedBackend(t, db)
	close(release)

	// The answer now either finishes beside the cancel or waits behind it.
	var answerErr error
	answerDone := false
	deadline := time.Now().Add(5 * time.Second)
	for !answerDone && blockedBackends(t, db) < 2 {
		select {
		case answerErr = <-answer:
			answerDone = true
		case <-time.After(10 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatal("the answer neither finished nor waited")
		}
	}
	if err := blocker.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if !answerDone {
		answerErr = <-answer
	}
	if err := errors.Join(answerErr, <-cancelled); err != nil {
		t.Fatal(err)
	}

	var stored models.AIUsageEvent
	if err := db.First(&stored, open.ID).Error; err != nil {
		t.Fatal(err)
	}
	if answered.Status != stored.Status {
		t.Fatalf("the read was settled twice: the answer was told %q, the record says %q (charged %d)",
			answered.Status, stored.Status, stored.FinalCredits)
	}
	totals := postgresTotals(t, db, SubjectForUser(user.ID))
	if totals.spent != totals.charged || totals.ledger != totals.charged || totals.daily != totals.charged {
		t.Fatalf("balance, ledger, daily count and event disagree: %+v", totals)
	}
}
