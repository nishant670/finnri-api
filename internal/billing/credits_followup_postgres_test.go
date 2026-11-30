package billing

// Follow-ups from the review of the pass-revoke fix: sign-in meeting a new
// daily row, the expiry job meeting other lockers, and a read returned to an
// expired grant. These need a real PostgreSQL; see credits_postgres_test.go.

import (
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"finnri/internal/ai"
	"finnri/internal/models"
)

// The account has no row for today when sign-in looks, but a read on the
// account's other phone is creating one. Sign-in must add the guest's count to
// it, not fail on the account's one-row-a-day rule.
func TestPostgresSignInMergesADailyRowCreatedMeanwhile(t *testing.T) {
	db := setupPostgresCreditDB(t)
	service := NewCreditService(db)
	now := time.Now().UTC()
	user := postgresTestUser(t, db, "daily_row_meanwhile")
	guest := SubjectForGuestDeviceID("daily-row-meanwhile")
	account := SubjectForUser(user.ID)
	if err := adjustDailyUsage(db, guest, now, 5); err != nil {
		t.Fatal(err)
	}

	writer := db.Begin()
	defer writer.Rollback()
	if err := adjustDailyUsage(writer, account, now, 7); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- promote(db, service, user.ID, "daily-row-meanwhile") }()
	finished := waitForBlockedBackendOr(t, db, done)
	if err := writer.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if err := <-finished; err != nil {
		t.Fatalf("sign-in failed: %v", err)
	}

	if used := postgresTotals(t, db, account).daily; used != 12 {
		t.Fatalf("expected 12 used today after sign-in, got %d", used)
	}
	if left := postgresTotals(t, db, guest).daily; left != 0 {
		t.Fatalf("expected nothing left on the guest, got %d", left)
	}
}

// A guest read that has locked the trial and is part way through charging it
// when the guest signs in. Sign-in must wait for it, so that the charge, its
// ledger row and its daily count all end up on the account.
func TestPostgresSignInWaitsForAGuestReadBeingCharged(t *testing.T) {
	db := setupPostgresCreditDB(t)
	service := NewCreditService(db)
	user := postgresTestUser(t, db, "sign_in_mid_read")
	guest, _ := postgresGuest(t, service, "sign-in-mid-read")
	account := SubjectForUser(user.ID)
	if err := adjustDailyUsage(db, account, time.Now().UTC(), 10); err != nil {
		t.Fatal(err)
	}

	// Holds the read just after it has locked the grants it is about to charge.
	var armed atomic.Bool
	reached, release := make(chan struct{}), make(chan struct{})
	if err := db.Callback().Query().After("gorm:query").Register("test:pause_mid_charge", func(tx *gorm.DB) {
		sql := tx.Statement.SQL.String()
		if strings.Contains(sql, "credit_grants") && strings.Contains(sql, "FOR UPDATE") && armed.CompareAndSwap(true, false) {
			close(reached)
			<-release
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Query().Remove("test:pause_mid_charge") })

	armed.Store(true)
	read := make(chan error, 1)
	go func() {
		_, _, err := service.ReserveCredits(guest, ai.ActionTransactionParseText, "")
		read <- err
	}()
	select {
	case <-reached:
	case <-time.After(5 * time.Second):
		t.Fatal("the read never locked its grants")
	}

	signedIn := make(chan error, 1)
	go func() { signedIn <- promote(db, service, user.ID, "sign-in-mid-read") }()
	waitForBlockedBackend(t, db)
	close(release)
	if err := errors.Join(<-read, <-signedIn); err != nil {
		t.Fatal(err)
	}

	totals := postgresTotals(t, db, account)
	if totals.charged != 5 || totals.spent != 5 || totals.ledger != 5 || totals.daily != 15 {
		t.Fatalf("expected one 5-credit read on the account (daily 15 with the 10 already there), got %+v", totals)
	}
	if left := postgresTotals(t, db, guest); left.daily != 0 || left.charged != 0 {
		t.Fatalf("expected nothing left on the guest, got %+v", left)
	}
}

func expiredGrant(t *testing.T, db *gorm.DB, userID uint, credits int, expiredFor time.Duration) models.CreditGrant {
	t.Helper()
	now := time.Now().UTC()
	expiresAt := now.Add(-expiredFor)
	grant := models.CreditGrant{
		UserID: &userID, Source: GrantSourceSubscriptionPeriod,
		CreditsGranted: credits, CreditsRemaining: credits,
		ValidFrom: now.Add(-30*24*time.Hour - time.Duration(credits)*time.Millisecond),
		ExpiresAt: &expiresAt,
	}
	if err := db.Create(&grant).Error; err != nil {
		t.Fatal(err)
	}
	return grant
}

// The expiry job holds at most one grant at a time. Here another transaction
// holds the later of two expired grants and, once the job is waiting for it,
// asks for the earlier one. Holding both, as one long transaction did, is a
// deadlock that Postgres ends by failing one side.
func TestPostgresExpiryNeverHoldsTwoGrants(t *testing.T) {
	db := setupPostgresCreditDB(t)
	service := NewCreditService(db)
	user := postgresTestUser(t, db, "expiry_two_grants")
	first := expiredGrant(t, db, user.ID, 30, 2*time.Hour)
	second := expiredGrant(t, db, user.ID, 40, time.Hour)

	other := db.Begin()
	defer other.Rollback()
	if err := other.Exec("SELECT id FROM credit_grants WHERE id = ? FOR UPDATE", second.ID).Error; err != nil {
		t.Fatal(err)
	}
	expired := make(chan error, 1)
	go func() {
		_, err := service.ExpireCredits()
		expired <- err
	}()
	waitForBlockedBackend(t, db)
	if err := other.Exec("SET LOCAL lock_timeout = '3s'").Error; err != nil {
		t.Fatal(err)
	}
	if err := other.Exec("SELECT id FROM credit_grants WHERE id = ? FOR UPDATE", first.ID).Error; err != nil {
		t.Fatalf("the other transaction could not have the first grant: %v", err)
	}
	if err := other.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if err := <-expired; err != nil {
		t.Fatalf("expiry failed: %v", err)
	}
	for _, grant := range []models.CreditGrant{first, second} {
		if balance := grantBalance(t, db, grant.ID); balance != 0 {
			t.Fatalf("grant %d: expected nothing left after expiry, got %d", grant.ID, balance)
		}
	}
}

// A charge still open on an expired grant when the job runs: the job takes
// whatever the charge leaves, rather than skipping the grant.
func TestPostgresExpiryTakesWhatAnOpenWriteLeaves(t *testing.T) {
	db := setupPostgresCreditDB(t)
	service := NewCreditService(db)
	user := postgresTestUser(t, db, "expiry_open_write")
	grant := expiredGrant(t, db, user.ID, 50, time.Hour)

	writer := db.Begin()
	defer writer.Rollback()
	if err := writer.Model(&models.CreditGrant{}).Where("id = ?", grant.ID).
		Update("credits_remaining", gorm.Expr("credits_remaining - ?", 5)).Error; err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := service.ExpireCredits()
		done <- err
	}()
	finished := waitForBlockedBackendOr(t, db, done)
	if err := writer.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	if balance := grantBalance(t, db, grant.ID); balance != 0 {
		t.Fatalf("expected the job to take the 45 left, got %d left", balance)
	}
}

// A read reserved before its grant expired and returned after the expiry job
// ran: the credits are not spendable (the grant has expired), and the next
// run must not fail on them.
func TestPostgresReadReturnedToAnExpiredGrant(t *testing.T) {
	db := setupPostgresCreditDB(t)
	service := NewCreditService(db)
	user := postgresTestUser(t, db, "returned_to_expired")
	subject := SubjectForUser(user.ID)
	now := time.Now().UTC()
	expiresAt := now.Add(time.Hour)
	grant := models.CreditGrant{
		UserID: &user.ID, Source: GrantSourceSubscriptionPeriod,
		CreditsGranted: 60, CreditsRemaining: 60,
		ValidFrom: now.Add(-time.Hour), ExpiresAt: &expiresAt,
	}
	if err := db.Create(&grant).Error; err != nil {
		t.Fatal(err)
	}
	open, _, err := service.ReserveCredits(subject, ai.ActionTransactionParseText, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&models.CreditGrant{}).Where("id = ?", grant.ID).
		Update("expires_at", now.Add(-time.Minute)).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := service.ExpireCredits(); err != nil {
		t.Fatal(err)
	}
	if _, err := service.CancelReservation(open.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.ExpireCredits(); err != nil {
		t.Fatalf("the next expiry run failed: %v", err)
	}
	if balance := grantBalance(t, db, grant.ID); balance != 0 {
		t.Fatalf("expected nothing left on the expired grant, got %d", balance)
	}
	if totals := postgresTotals(t, db, subject); totals.ledger != 0 || totals.charged != 0 {
		t.Fatalf("expected the read to cost nothing, got %+v", totals)
	}
	if mismatches := ledgerMismatches(t, db, grant); len(mismatches) > 0 {
		t.Fatal(strings.Join(mismatches, "; "))
	}
}
