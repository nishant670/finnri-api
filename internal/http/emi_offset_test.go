package http

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	"finnri/internal/config"
	"finnri/internal/database"
	"finnri/internal/models"
)

// The example the feature was planned around: Rahul's phone is on the owner's
// card at ₹5,000 a month (due the 10th), and the owner's watch is on Rahul's
// card at ₹1,500 a month (due the 12th).
type emiBothWaysFixture struct {
	emiPayerFixture
	phone, watch models.EMIPlanPayer
	watchPlan    models.CardEMIPlan
	agreement    models.EMIOffsetAgreement
	server       *Server
}

func newEMIBothWays(t *testing.T) emiBothWaysFixture {
	return newEMIBothWaysOn(t, func(t *testing.T) { useSmokeDatabase(t) }, "2026-08-10", "2026-08-12", 1500)
}

func newEMIBothWaysOn(t *testing.T, useDatabase func(*testing.T), phoneFrom, watchFrom string, watchMonthly int64) emiBothWaysFixture {
	t.Helper()
	f := emiBothWaysFixture{emiPayerFixture: newEMIPayerFixtureOn(t, useDatabase)}
	if phoneFrom != "2026-08-10" {
		if err := database.DB.Where("plan_id = ?", f.plan.ID).Delete(&models.CardEMIInstallment{}).Error; err != nil {
			t.Fatal(err)
		}
		f.plan = createNoCostEMIPlan(t, f.owner.ID, f.card, phoneFrom)
	}
	created := f.addPayer(t, nil)
	f.accept(t, created.Payer.ID)

	// Accepting gave Rahul a row for the owner; his plan names that one.
	var ownerRow models.SplitFriend
	if err := database.DB.Where("user_id = ? AND linked_user_id = ?", f.rahul.ID, f.owner.ID).First(&ownerRow).Error; err != nil {
		t.Fatal(err)
	}
	card := createTestCard(t, f.rahul.ID)
	f.watchPlan = createEMIPlanOf(t, f.rahul.ID, card, "Watch", watchMonthly*6, 6, watchFrom)
	plan := performJSONRequest[cardEMIPlanResponse](t, f.router, http.MethodPut,
		fmt.Sprintf("/v1/emi-plans/%d/payer", f.watchPlan.ID), f.rahulToken,
		map[string]any{"friend_id": ownerRow.ID}, http.StatusCreated)
	performJSONRequest[emiRequestView](t, f.router, http.MethodPost,
		fmt.Sprintf("/v1/split/emi-requests/%d/accept", plan.Payer.ID), f.ownerToken, nil, http.StatusOK)
	if err := database.DB.First(&f.phone, created.Payer.ID).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.DB.First(&f.watch, plan.Payer.ID).Error; err != nil {
		t.Fatal(err)
	}
	return f
}

func createEMIPlanOf(t *testing.T, userID uint, card models.Account, title string, principal int64, months int, first string) models.CardEMIPlan {
	t.Helper()
	calculation := buildEMICalculation(emiCalculationInput{PrincipalAmount: rupees(principal), TenureMonths: months, Currency: "INR"})
	plan := models.CardEMIPlan{
		UserID: userID, AccountID: card.ID, Title: title, Category: defaultCategory,
		Principal: rupees(principal), TenureMonths: months, MonthlyAmount: calculation.MonthlyEMI,
		Currency: "INR", PurchasedOn: "2026-07-10", FirstInstallment: first, Status: emiPlanActive,
	}
	if err := database.DB.Create(&plan).Error; err != nil {
		t.Fatal(err)
	}
	installments := buildInstallments(plan, calculation.Schedule)
	if err := database.DB.Create(&installments).Error; err != nil {
		t.Fatal(err)
	}
	return plan
}

func (f *emiBothWaysFixture) agree(t *testing.T) {
	t.Helper()
	low, high := emiOffsetPair(f.owner.ID, f.rahul.ID)
	f.agreement = models.EMIOffsetAgreement{
		LowUserID: low, HighUserID: high, RequestedBy: f.owner.ID,
		Status: models.EMIOffsetAccepted, RequestedAt: time.Now(),
	}
	if err := database.DB.Create(&f.agreement).Error; err != nil {
		t.Fatal(err)
	}
}

func (f emiBothWaysFixture) sweep(t *testing.T, day string) {
	t.Helper()
	if _, err := syncEMIPayers(emiTestTime(day, 11), true); err != nil {
		t.Fatal(err)
	}
}

func (f emiBothWaysFixture) billBoth(t *testing.T, day string) {
	t.Helper()
	for _, id := range []uint{f.owner.ID, f.rahul.ID} {
		if _, err := syncCardEMIInstallments(id, emiTestTime(day, 3)); err != nil {
			t.Fatal(err)
		}
	}
}

// net is what a person's Splits total says, across every friend row.
func net(t *testing.T, userID uint) models.Money {
	t.Helper()
	balances, err := buildSplitBalances(database.DB, userID)
	if err != nil {
		t.Fatal(err)
	}
	total := models.Money(0)
	for _, balance := range balances {
		total += balance.NetBalance
	}
	return total
}

// checkBalances is rule 5: the two people see the same number, and it is want.
func (f emiBothWaysFixture) checkBalances(t *testing.T, want models.Money) {
	t.Helper()
	if owner, rahul := net(t, f.owner.ID), net(t, f.rahul.ID); owner != want || rahul != -want {
		t.Fatalf("balances: owner %s, rahul %s; want %s and the opposite", owner, rahul, want)
	}
}

func (f emiBothWaysFixture) dues(t *testing.T, payer models.EMIPlanPayer) []emiPayerDueView {
	t.Helper()
	views, _, err := buildEMIDueViews(database.DB, payer, 12, payer.UserID, emiTestTime("2026-08-11", 11))
	if err != nil {
		t.Fatal(err)
	}
	return views
}

func liveOffsets(t *testing.T) int64 {
	t.Helper()
	return countRows(t, &models.EMIOffset{}, "undone_at IS NULL")
}

func liveHalves(t *testing.T) int64 {
	t.Helper()
	return countRows(t, &models.SplitSettlement{}, "emi_offset_id IS NOT NULL")
}

func TestBothWaysAdjustsBeforeTheFirstReminder(t *testing.T) {
	f := newEMIBothWays(t)
	f.giveRahulAPhone(t)
	f.agree(t)

	f.sweep(t, "2026-08-06")
	if liveOffsets(t) != 0 {
		t.Fatal("adjusted four days before the first pay-by date")
	}
	f.sweep(t, "2026-08-07")
	if liveOffsets(t) != 1 || liveHalves(t) != 2 {
		t.Fatalf("offsets %d, halves %d; want one adjustment of two halves", liveOffsets(t), liveHalves(t))
	}
	phone, watch := dueBySeq(t, f.dues(t, f.phone), 1), dueBySeq(t, f.dues(t, f.watch), 1)
	if phone.PaidAmount != rupees(1500) || len(phone.Adjustments) != 1 || phone.Adjustments[0].Title != "Watch" ||
		phone.Adjustments[0].Amount != rupees(1500) || !phone.Adjustments[0].CanUndo {
		t.Fatalf("phone month %#v", phone)
	}
	if watch.State != emiDuePaid || watch.Adjustments[0].Title != "iPhone 17" {
		t.Fatalf("watch month %#v", watch)
	}

	reminders := emiNotificationsOfType(t, f.rahul.ID, emiNotificationDueSoon)
	if len(reminders) != 1 || !strings.Contains(reminders[0].Body, "₹3,500") ||
		!strings.Contains(reminders[0].Body, "after ₹1,500 adjusted for Watch") || *reminders[0].Amount != rupees(3500) {
		t.Fatalf("rahul's reminder %#v", reminders)
	}
	if len(emiNotificationsOfType(t, f.rahul.ID, emiNotificationOffsetApplied)) != 0 {
		t.Fatal("rahul was told twice")
	}
	// The owner owes nothing: one quiet row, and never a reminder.
	if got := emiNotificationsOfType(t, f.owner.ID, emiNotificationOffsetApplied); len(got) != 1 ||
		got[0].Title != "₹1,500 for Watch adjusted against iPhone 17" {
		t.Fatalf("owner's row %#v", got)
	}

	f.checkBalances(t, 0)
	f.billBoth(t, "2026-08-12")
	f.checkBalances(t, rupees(3500))
	for _, day := range []string{"2026-08-07", "2026-08-09", "2026-08-12", "2026-08-20"} {
		f.sweep(t, day)
	}
	if liveOffsets(t) != 1 {
		t.Fatalf("%d adjustments for one month", liveOffsets(t))
	}
	for _, kind := range []string{emiNotificationDueSoon, emiNotificationDue, emiNotificationOverdue} {
		if got := emiNotificationsOfType(t, f.owner.ID, kind); len(got) != 0 {
			t.Fatalf("the owner was reminded about a closed month: %#v", got)
		}
		for _, reminder := range emiNotificationsOfType(t, f.rahul.ID, kind) {
			if strings.Contains(reminder.Body, "₹5,000") {
				t.Fatalf("reminder names the full amount: %s", reminder.Body)
			}
		}
	}
	f.checkBalances(t, rupees(3500))

	// Next month adjusts on its own.
	f.sweep(t, "2026-09-07")
	if liveOffsets(t) != 2 {
		t.Fatalf("%d adjustments after two months", liveOffsets(t))
	}
}

// The EMI due first being the smaller one must not let the bigger one's
// reminder out early, nor the other way round.
func TestBothWaysWatchDueFirst(t *testing.T) {
	f := newEMIBothWaysOn(t, func(t *testing.T) { useSmokeDatabase(t) }, "2026-08-10", "2026-08-02", 1500)
	f.agree(t)
	f.sweep(t, "2026-07-30")
	if liveOffsets(t) != 1 || len(emiNotifications(t, f.owner.ID, emiNotificationDueSoon)) != 0 {
		t.Fatal("the watch's reminder went out before the adjustment")
	}
}

// Adjusted before either card bills: neither group may read as a debt the
// other way, and each month nets only once its own bill is in.
func TestBothWaysBalancesWaitForTheBill(t *testing.T) {
	f := newEMIBothWays(t)
	f.agree(t)
	groups := func(want map[uint]models.Money) {
		t.Helper()
		for user, sign := range map[uint]models.Money{f.owner.ID: 1, f.rahul.ID: -1} {
			balances, err := buildSplitGroupBalances(database.DB, user)
			if err != nil {
				t.Fatal(err)
			}
			for groupID, amount := range want {
				got := models.Money(0)
				for _, value := range balances[groupID] {
					got += value
				}
				if got != amount*sign {
					t.Fatalf("user %d, group %d: %s, want %s", user, groupID, got, amount*sign)
				}
			}
		}
	}

	f.sweep(t, "2026-08-07")
	if liveOffsets(t) != 1 {
		t.Fatal("not adjusted")
	}
	groups(map[uint]models.Money{f.phone.GroupID: 0, f.watch.GroupID: 0})
	f.checkBalances(t, 0)

	// The phone bills on the 10th, the watch on the 12th.
	f.billBoth(t, "2026-08-10")
	groups(map[uint]models.Money{f.phone.GroupID: rupees(3500), f.watch.GroupID: 0})
	f.checkBalances(t, rupees(3500))
	f.billBoth(t, "2026-08-12")
	groups(map[uint]models.Money{f.phone.GroupID: rupees(3500), f.watch.GroupID: 0})
	f.checkBalances(t, rupees(3500))
}

func TestBothWaysAmounts(t *testing.T) {
	t.Run("equal", func(t *testing.T) {
		f := newEMIBothWaysOn(t, func(t *testing.T) { useSmokeDatabase(t) }, "2026-08-10", "2026-08-12", 5000)
		f.agree(t)
		f.sweep(t, "2026-08-08")
		f.billBoth(t, "2026-08-12")
		f.sweep(t, "2026-08-13")
		f.checkBalances(t, 0)
		if countRows(t, &models.EMIPayerReminder{}, "stage <> ?", models.EMIReminderNudgeSuggested) != 0 {
			t.Fatal("somebody was reminded about nothing")
		}
	})
	t.Run("the owner's is bigger", func(t *testing.T) {
		f := newEMIBothWaysOn(t, func(t *testing.T) { useSmokeDatabase(t) }, "2026-08-10", "2026-08-12", 7000)
		f.agree(t)
		f.sweep(t, "2026-08-09")
		f.checkBalances(t, 0)
		got := emiNotificationsOfType(t, f.owner.ID, emiNotificationDueSoon)
		if len(got) != 1 || *got[0].Amount != rupees(2000) || len(emiNotificationsOfType(t, f.rahul.ID, emiNotificationDueSoon)) != 0 {
			t.Fatalf("owner's reminder %#v", got)
		}
	})
	t.Run("different months stay apart", func(t *testing.T) {
		f := newEMIBothWaysOn(t, func(t *testing.T) { useSmokeDatabase(t) }, "2026-08-10", "2026-09-02", 1500)
		f.agree(t)
		f.sweep(t, "2026-08-10")
		if liveOffsets(t) != 0 {
			t.Fatal("adjusted across two calendar months")
		}
	})
	t.Run("paid in full or in part first", func(t *testing.T) {
		f := newEMIBothWays(t)
		f.agree(t)
		pay := func(amount int64) {
			performJSONRequest[map[string]any](t, f.router, http.MethodPost,
				fmt.Sprintf("/v1/emi-payer-dues/%d/paid", dueBySeq(t, f.dues(t, f.phone), 1).ID), f.rahulToken,
				map[string]any{"amount": rupees(amount), "date": "2026-08-01"}, http.StatusCreated)
		}
		pay(4000)
		f.sweep(t, "2026-08-08")
		// Only ₹1,000 was open on his side.
		if due := dueBySeq(t, f.dues(t, f.watch), 1); due.PaidAmount != rupees(1000) {
			t.Fatalf("watch month %#v", due)
		}
		if due := dueBySeq(t, f.dues(t, f.phone), 1); due.PaidAmount+due.PendingAmount != rupees(5000) {
			t.Fatalf("phone month %#v", due)
		}
		// Nothing left on his side: the rest of the watch is the owner's to pay.
		f.sweep(t, "2026-08-09")
		if liveOffsets(t) != 1 {
			t.Fatal("adjusted a month with nothing open")
		}
	})
	t.Run("an older month is unpaid", func(t *testing.T) {
		f := newEMIBothWaysOn(t, func(t *testing.T) { useSmokeDatabase(t) }, "2026-08-10", "2026-09-12", 1500)
		f.agree(t)
		f.billBoth(t, "2026-09-12")
		f.checkBalances(t, rupees(8500))
		f.sweep(t, "2026-09-12")
		f.checkBalances(t, rupees(8500))
		// Payments close the oldest month first, and so does this.
		if due := dueBySeq(t, f.dues(t, f.phone), 1); due.PaidAmount != rupees(1500) {
			t.Fatalf("august %#v", due)
		}
	})
}

func TestBothWaysTakingAMonthBack(t *testing.T) {
	half := func(t *testing.T, authorID uint) models.SplitSettlement {
		var settlement models.SplitSettlement
		if err := database.DB.Where("emi_offset_id IS NOT NULL AND user_id = ?", authorID).First(&settlement).Error; err != nil {
			t.Fatal(err)
		}
		return settlement
	}
	for name, undo := range map[string]func(t *testing.T, f emiBothWaysFixture){
		"undo": func(t *testing.T, f emiBothWaysFixture) {
			performJSONRequest[map[string]any](t, f.router, http.MethodPost,
				fmt.Sprintf("/v1/emi-adjustment-months/%d/undo", *half(t, f.owner.ID).EMIOffsetID), f.rahulToken, nil, http.StatusOK)
			performJSONRequest[map[string]any](t, f.router, http.MethodPost,
				"/v1/emi-adjustment-months/1/undo", f.ownerToken, nil, http.StatusConflict)
		},
		"delete one half": func(t *testing.T, f emiBothWaysFixture) {
			performJSONRequest[map[string]any](t, f.router, http.MethodDelete,
				fmt.Sprintf("/v1/split/settlements/%d", half(t, f.rahul.ID).ID), f.rahulToken, nil, http.StatusOK)
		},
		"dispute one half": func(t *testing.T, f emiBothWaysFixture) {
			performJSONRequest[map[string]any](t, f.router, http.MethodPost,
				fmt.Sprintf("/v1/split/settlements/%d/dispute", half(t, f.owner.ID).ID), f.rahulToken, nil, http.StatusOK)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newEMIBothWays(t)
			registerEMIAdjustRoutes(&f)
			f.agree(t)
			f.sweep(t, "2026-08-08")
			f.billBoth(t, "2026-08-12")
			f.checkBalances(t, rupees(3500))
			undo(t, f)
			if liveHalves(t) != 0 || liveOffsets(t) != 0 {
				t.Fatalf("halves %d, offsets %d left", liveHalves(t), liveOffsets(t))
			}
			f.checkBalances(t, rupees(3500))
			if dueBySeq(t, f.dues(t, f.watch), 1).PaidAmount != 0 || dueBySeq(t, f.dues(t, f.phone), 1).PaidAmount != 0 {
				t.Fatal("a month kept its half")
			}
			if len(emiNotificationsOfType(t, f.owner.ID, emiNotificationOffsetUndone)) != 1 {
				t.Fatal("the other person was not told")
			}
			// That month is left alone, and the card names the next one.
			views, err := buildEMIAdjustments(database.DB, f.owner.ID, emiTestTime("2026-08-13", 11))
			if err != nil || len(views) != 1 || views[0].Next == nil || views[0].Next.Month != "2026-09" {
				t.Fatalf("next month %#v, %v", views, err)
			}
			f.sweep(t, "2026-08-13")
			if liveOffsets(t) != 0 {
				t.Fatal("adjusted a month somebody had undone")
			}
			f.sweep(t, "2026-09-08")
			if liveOffsets(t) != 1 {
				t.Fatal("the next month was not adjusted")
			}
		})
	}
}

func testEMIAdjustConfig() *config.Config { return &config.Config{EMIAdjustEnabled: true} }

func registerEMIAdjustRoutes(f *emiBothWaysFixture) {
	f.server = &Server{cfg: testEMIAdjustConfig()}
	api := f.router.Group("/v1", AuthMiddleware())
	api.GET("/emi-adjustments", f.server.listEMIAdjustments)
	api.POST("/emi-adjustments", f.server.askEMIAdjustment)
	api.POST("/emi-adjustments/:id/accept", f.server.acceptEMIAdjustment)
	api.POST("/emi-adjustments/:id/decline", f.server.declineEMIAdjustment)
	api.POST("/emi-adjustments/:id/end", f.server.endEMIAdjustment)
	api.POST("/emi-adjustment-months/:id/undo", f.server.undoEMIAdjustmentMonth)
}

// An EMI going away undoes what was adjusted on months the card had not
// billed, on both sides. Billed months keep theirs.
func TestBothWaysAnEMIEnds(t *testing.T) {
	ends := map[string]func(t *testing.T, f emiBothWaysFixture){
		"plan deleted": func(t *testing.T, f emiBothWaysFixture) {
			performJSONRequest[map[string]any](t, f.router, http.MethodDelete,
				fmt.Sprintf("/v1/emi-plans/%d", f.plan.ID), f.ownerToken, nil, http.StatusOK)
		},
		"closed early": func(t *testing.T, f emiBothWaysFixture) {
			performJSONRequest[map[string]any](t, f.router, http.MethodPost,
				fmt.Sprintf("/v1/emi-plans/%d/foreclose", f.plan.ID), f.ownerToken, nil, http.StatusOK)
		},
		"asked for the rest": func(t *testing.T, f emiBothWaysFixture) {
			performJSONRequest[map[string]any](t, f.router, http.MethodPost,
				fmt.Sprintf("/v1/emi-plans/%d/foreclose", f.plan.ID), f.ownerToken,
				map[string]any{"friend_dues": "ask_now"}, http.StatusOK)
		},
		"payer removed": func(t *testing.T, f emiBothWaysFixture) {
			performJSONRequest[map[string]any](t, f.router, http.MethodDelete,
				fmt.Sprintf("/v1/emi-plans/%d/payer", f.plan.ID), f.ownerToken, nil, http.StatusOK)
		},
		"left the group": func(t *testing.T, f emiBothWaysFixture) {
			stopEMIPayerForLeavingMember(database.DB, f.phone.GroupID, f.rahul.ID)
		},
		"friend archived": func(t *testing.T, f emiBothWaysFixture) {
			if err := database.DB.Transaction(func(tx *gorm.DB) error {
				return endEMIPayersForArchivedFriend(tx, f.owner.ID, f.friend.ID)
			}); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, end := range ends {
		t.Run(name+", not billed", func(t *testing.T) {
			f := newEMIBothWays(t)
			f.agree(t)
			f.sweep(t, "2026-08-08")
			before := net(t, f.owner.ID)
			end(t, f)
			if liveHalves(t) != 0 || liveOffsets(t) != 0 {
				t.Fatalf("halves %d, offsets %d left", liveHalves(t), liveOffsets(t))
			}
			if name != "asked for the rest" {
				f.checkBalances(t, before)
			}
			if due := dueBySeq(t, f.dues(t, f.watch), 1); due.PaidAmount != 0 {
				t.Fatalf("the watch month still reads as adjusted: %#v", due)
			}
			if len(emiNotificationsOfType(t, f.owner.ID, emiNotificationOffsetUndone)) != 1 {
				t.Fatal("the owner was not told the watch is due in full again")
			}
			wantOn := name != "left the group" && name != "friend archived"
			if on := countRows(t, &models.EMIOffsetAgreement{}, "status = ?", models.EMIOffsetAccepted) == 1; on != wantOn {
				t.Fatalf("agreement on = %v, want %v", on, wantOn)
			}
		})
	}
	t.Run("plan deleted, billed", func(t *testing.T) {
		f := newEMIBothWays(t)
		f.agree(t)
		f.sweep(t, "2026-08-08")
		f.billBoth(t, "2026-08-12")
		ends["plan deleted"](t, f)
		if liveHalves(t) != 2 {
			t.Fatal("a billed month lost its adjustment")
		}
		// The phone's unpaid ₹3,500 is gone; the adjusted part stays, on both sides.
		f.checkBalances(t, 0)
	})
	t.Run("group deleted, billed", func(t *testing.T) {
		f := newEMIBothWays(t)
		f.agree(t)
		f.sweep(t, "2026-08-08")
		f.billBoth(t, "2026-08-12")
		performJSONRequest[map[string]any](t, f.router, http.MethodDelete,
			fmt.Sprintf("/v1/split/groups/%d", f.phone.GroupID), f.ownerToken, nil, http.StatusOK)
		// The phone's group took its half with it, so the watch is owed again.
		if liveHalves(t) != 0 {
			t.Fatal("half an adjustment outlived the other")
		}
		f.checkBalances(t, -rupees(1500))
	})
}

func TestBothWaysAccountDeleted(t *testing.T) {
	f := newEMIBothWays(t)
	f.agree(t)
	f.sweep(t, "2026-08-08")
	if err := database.DB.Transaction(func(tx *gorm.DB) error { return deleteEMIPayerDataForUser(tx, f.rahul.ID) }); err != nil {
		t.Fatal(err)
	}
	if liveHalves(t) != 0 || countRows(t, &models.EMIOffset{}, "1 = 1") != 0 || countRows(t, &models.EMIOffsetAgreement{}, "1 = 1") != 0 {
		t.Fatal("adjustments outlived the account")
	}
	if due := dueBySeq(t, f.dues(t, f.phone), 1); due.PaidAmount != 0 {
		t.Fatalf("a month not billed reads as paid by somebody who is gone: %#v", due)
	}
}

// If a pair cannot be adjusted, its reminders wait rather than ask for the
// full amount.
func TestBothWaysHoldsRemindersWhenItFails(t *testing.T) {
	f := newEMIBothWays(t)
	f.giveRahulAPhone(t)
	f.agree(t)
	if err := database.DB.Exec("DROP TABLE emi_offsets").Error; err != nil {
		t.Fatal(err)
	}
	f.sweep(t, "2026-08-08")
	if got := emiNotificationsOfType(t, f.rahul.ID, emiNotificationDueSoon); len(got) != 0 {
		t.Fatalf("reminded with the unadjusted amount: %s", got[0].Body)
	}
}

func TestBothWaysAskAndAnswer(t *testing.T) {
	// Handlers use the real clock, so these EMIs are ahead of it.
	month := time.Now().AddDate(0, 2, 0).Format("2006-01")
	f := newEMIBothWaysOn(t, func(t *testing.T) { useSmokeDatabase(t) }, month+"-10", month+"-12", 1500)
	registerEMIAdjustRoutes(&f)
	type listing struct {
		Adjustments []emiAdjustmentView `json:"adjustments"`
	}
	list := func(token string) emiAdjustmentView {
		t.Helper()
		got := performJSONRequest[listing](t, f.router, http.MethodGet, "/v1/emi-adjustments", token, nil, http.StatusOK)
		if len(got.Adjustments) != 1 {
			t.Fatalf("adjustments %#v", got)
		}
		return got.Adjustments[0]
	}
	ask := func(token string, friendID uint, status int) {
		t.Helper()
		performJSONRequest[map[string]any](t, f.router, http.MethodPost, "/v1/emi-adjustments", token,
			map[string]any{"friend_id": friendID}, status)
	}
	act := func(token, action string, id uint, status int) {
		t.Helper()
		performJSONRequest[map[string]any](t, f.router, http.MethodPost,
			fmt.Sprintf("/v1/emi-adjustments/%d/%s", id, action), token, nil, status)
	}

	offer := list(f.ownerToken)
	if offer.Status != emiAdjustAvailable || offer.FriendID != f.friend.ID || offer.Next == nil ||
		offer.Next.Net != rupees(3500) || offer.Next.NetPaidBy != "friend" || offer.Next.Adjusted != rupees(1500) ||
		offer.TheyPay[0].PlanID != f.plan.ID || offer.YouPay[0].PlanID != 0 {
		t.Fatalf("offer %#v next %#v", offer, offer.Next)
	}
	theirs := list(f.rahulToken)
	if theirs.Next.NetPaidBy != "you" {
		t.Fatalf("rahul's side %#v", theirs.Next)
	}

	ask(f.ownerToken, f.friend.ID, http.StatusOK)
	ask(f.ownerToken, f.friend.ID, http.StatusOK)
	requests := emiNotificationsOfType(t, f.rahul.ID, emiNotificationOffsetRequest)
	if len(requests) != 1 || !strings.Contains(requests[0].Body, "₹3,500 a month instead of ₹5,000") {
		t.Fatalf("requests %#v", requests)
	}
	asked, waiting := list(f.ownerToken), list(f.rahulToken)
	if asked.Status != emiAdjustAsked || waiting.Status != emiAdjustWaiting {
		t.Fatalf("%s / %s", asked.Status, waiting.Status)
	}
	act(f.ownerToken, "accept", asked.ID, http.StatusNotFound) // nobody answers themselves
	outsider, outsiderToken := createPaidBillingTestUserSession(t)
	_ = outsider
	act(outsiderToken, "accept", asked.ID, http.StatusNotFound)
	act(f.rahulToken, "decline", asked.ID, http.StatusOK)
	act(f.rahulToken, "accept", asked.ID, http.StatusConflict)
	if list(f.ownerToken).AskAgainOn == "" {
		t.Fatal("no wait after a no")
	}
	ask(f.ownerToken, f.friend.ID, http.StatusConflict)

	// The one who said no may change their mind; the other asking back is a yes.
	ask(f.rahulToken, theirs.FriendID, http.StatusOK)
	ask(f.ownerToken, f.friend.ID, http.StatusOK)
	if list(f.ownerToken).Status != emiAdjustOn || list(f.rahulToken).Status != emiAdjustOn {
		t.Fatal("not on")
	}
	act(f.rahulToken, "end", asked.ID, http.StatusOK)
	if len(emiNotificationsOfType(t, f.owner.ID, emiNotificationOffsetEnded)) != 1 || list(f.ownerToken).Status != emiAdjustAvailable {
		t.Fatal("ending it did not reach the owner")
	}

	// Switched off, nothing can be asked.
	f.server.cfg.EMIAdjustEnabled = false
	ask(f.ownerToken, f.friend.ID, http.StatusConflict)
	if got := performJSONRequest[listing](t, f.router, http.MethodGet, "/v1/emi-adjustments", f.ownerToken, nil, http.StatusOK); len(got.Adjustments) != 0 {
		t.Fatal("offered while switched off")
	}
}

// The feed says no money moved, and a real payment of the same amount is not
// taken for a duplicate of the adjustment.
func TestBothWaysIsNotAPayment(t *testing.T) {
	f := newEMIBothWays(t)
	f.agree(t)
	f.sweep(t, "2026-08-08")
	var half models.SplitSettlement
	if err := database.DB.Where("emi_offset_id IS NOT NULL AND user_id = ?", f.owner.ID).First(&half).Error; err != nil {
		t.Fatal(err)
	}
	match, err := findDuplicateSettlement(database.DB, f.rahul.ID, f.owner.ID,
		models.SplitSettlement{Amount: half.Amount, Direction: settlementDirectionUserPaidFriend}, time.Now())
	if err != nil || match != nil {
		t.Fatalf("match %#v, err %v", match, err)
	}
	if len(emiNotifications(t, f.rahul.ID, "split.settlement")) != 0 {
		t.Fatal("asked about money that never moved")
	}
}

// On real PostgreSQL (TEST_POSTGRES_DSN): the constraints apply, five sweeps
// at once write one adjustment, and it never takes an amount "I've paid" is
// taking at the same moment.
func TestPostgresBothWaysRaces(t *testing.T) {
	f := newEMIBothWaysOn(t, usePostgresEntryKeyDB, "2026-08-10", "2026-08-12", 1500)
	f.agree(t)
	due := dueBySeq(t, f.dues(t, f.phone), 1)
	var row models.EMIPayerDue
	if err := database.DB.First(&row, due.ID).Error; err != nil {
		t.Fatal(err)
	}
	var ownerRow models.SplitFriend
	if err := database.DB.Where("user_id = ? AND linked_user_id = ?", f.rahul.ID, f.owner.ID).First(&ownerRow).Error; err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			if err := applyEMIOffsetsFor(f.agreement, emiTestTime("2026-08-08", 11)); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Go(func() {
		if _, _, err := recordEMISettlement(f.rahul.ID, ownerRow.ID, f.phone, row, settlementDirectionUserPaidFriend,
			emiDuePayment{date: "2026-08-08"}); err != nil {
			t.Error(err)
		}
	})
	wg.Wait()
	after := dueBySeq(t, f.dues(t, f.phone), 1)
	if after.PaidAmount+after.PendingAmount != rupees(5000) || dueBySeq(t, f.dues(t, f.phone), 2).PaidAmount != 0 {
		t.Fatalf("the month was overpaid: %#v", after)
	}
	if offsets := liveOffsets(t); offsets > 1 || liveHalves(t) != offsets*2 {
		t.Fatalf("offsets %d, halves %d", offsets, liveHalves(t))
	}
	f.billBoth(t, "2026-08-12")
	// Whoever came first: adjusted and the rest paid, or all paid and the watch
	// still owed.
	f.checkBalances(t, -rupees(1500)+rupees(1500*liveOffsets(t)))

	// Deleting the account clears every row that names it, constraints on.
	if err := database.DB.Transaction(func(tx *gorm.DB) error { return deleteEMIPayerDataForUser(tx, f.rahul.ID) }); err != nil {
		t.Fatal(err)
	}
}
