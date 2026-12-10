package http

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"finnri/internal/database"
	"finnri/internal/models"
)

// The money check runs on 10 Dec 2026 and looks at November.
var moneyCheckTestNow = time.Date(2026, time.December, 10, 10, 0, 0, 0, indiaLocation())

func pinMoneyCheckClock(t *testing.T) {
	t.Helper()
	previous := monthlyReviewNow
	monthlyReviewNow = func() time.Time { return moneyCheckTestNow }
	t.Cleanup(func() { monthlyReviewNow = previous })
}

func moneyCheckTestUser(t *testing.T) models.User {
	t.Helper()
	user := models.User{UUID: generateUUID(), Username: "mc_" + generateUUID()[:8]}
	if err := database.DB.Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	return user
}

func mcRupees(value float64) models.Money { return moneyFromRupees(value) }

// mcEntry saves an expense; tweak adjusts it first.
func mcEntry(t *testing.T, userID uint, date, title string, amount float64, tweak ...func(*models.Entry)) models.Entry {
	t.Helper()
	entry := models.Entry{
		UserID: userID, Title: title, Type: "expense", Amount: mcRupees(amount), Currency: "INR",
		Source: models.EntrySourceManual, Category: "Food", Date: date, Mode: "UPI",
	}
	for _, apply := range tweak {
		apply(&entry)
	}
	if err := database.DB.Create(&entry).Error; err != nil {
		t.Fatal(err)
	}
	return entry
}

func mcScope(t *testing.T, userID uint) moneyCheckScope {
	t.Helper()
	scope, err := newMoneyCheckScope(userID, "2026-11", indiaLocation(), moneyCheckTestNow)
	if err != nil {
		t.Fatal(err)
	}
	return scope
}

func mcFindings(t *testing.T, userID uint, check func(moneyCheckScope) ([]MoneyCheckFinding, error)) []MoneyCheckFinding {
	t.Helper()
	findings, err := check(mcScope(t, userID))
	if err != nil {
		t.Fatal(err)
	}
	return findings
}

func mcKeys(findings []MoneyCheckFinding) []string {
	keys := make([]string, 0, len(findings))
	for _, finding := range findings {
		keys = append(keys, finding.Key)
	}
	return keys
}

func withMerchant(merchant string) func(*models.Entry) {
	return func(entry *models.Entry) { entry.Merchant = merchant }
}

func withPurpose(purpose string) func(*models.Entry) {
	return func(entry *models.Entry) { entry.PurposeType = purpose }
}

func withCategory(category string) func(*models.Entry) {
	return func(entry *models.Entry) { entry.Category = category }
}

func TestMoneyCheckDuplicates(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, userID uint) []models.Entry
		want  int
	}{
		{"same day same amount", func(t *testing.T, u uint) []models.Entry {
			return []models.Entry{
				mcEntry(t, u, "2026-11-03", "Swiggy", 486, withMerchant("Swiggy")),
				mcEntry(t, u, "2026-11-03", "Dinner", 486, withMerchant("swiggy")),
			}
		}, 1},
		{"rounded to the rupee", func(t *testing.T, u uint) []models.Entry {
			return []models.Entry{mcEntry(t, u, "2026-11-03", "Groceries", 486.20), mcEntry(t, u, "2026-11-03", "Groceries", 486.40)}
		}, 1},
		{"under ₹100 is noise", func(t *testing.T, u uint) []models.Entry {
			return []models.Entry{mcEntry(t, u, "2026-11-03", "Chai", 80), mcEntry(t, u, "2026-11-03", "Chai", 80)}
		}, 0},
		{"back-to-back days, same merchant", func(t *testing.T, u uint) []models.Entry {
			return []models.Entry{
				mcEntry(t, u, "2026-11-03", "Zomato order", 350, withMerchant("Zomato")),
				mcEntry(t, u, "2026-11-04", "Lunch", 350, withMerchant("zomato")),
			}
		}, 1},
		{"back-to-back days, nothing in common", func(t *testing.T, u uint) []models.Entry {
			return []models.Entry{mcEntry(t, u, "2026-11-03", "Petrol", 350), mcEntry(t, u, "2026-11-04", "Gift", 350)}
		}, 0},
		{"card bill payments are not spending", func(t *testing.T, u uint) []models.Entry {
			return []models.Entry{
				mcEntry(t, u, "2026-11-03", "HDFC bill", 5000, withPurpose(cardPaymentPurposeType)),
				mcEntry(t, u, "2026-11-03", "HDFC bill", 5000, withPurpose(cardPaymentPurposeType)),
			}
		}, 0},
		{"goal set-asides are not spending", func(t *testing.T, u uint) []models.Entry {
			return []models.Entry{
				mcEntry(t, u, "2026-11-03", "Set aside", 2000, withPurpose(savingsPurposeType)),
				mcEntry(t, u, "2026-11-03", "Set aside", 2000, withPurpose(savingsPurposeType)),
			}
		}, 0},
		{"friend EMIs are not spending", func(t *testing.T, u uint) []models.Entry {
			return []models.Entry{
				mcEntry(t, u, "2026-11-03", "Phone EMI", 2500, withPurpose(friendEMIPurposeType)),
				mcEntry(t, u, "2026-11-03", "Phone EMI", 2500, withPurpose(friendEMIPurposeType)),
			}
		}, 0},
		{"a habit is not a double entry", func(t *testing.T, u uint) []models.Entry {
			return []models.Entry{
				mcEntry(t, u, "2026-11-05", "Canteen lunch", 120), mcEntry(t, u, "2026-11-06", "Canteen lunch", 120),
				mcEntry(t, u, "2026-11-07", "Canteen lunch", 120), mcEntry(t, u, "2026-11-07", "Canteen lunch", 120),
			}
		}, 0},
		{"two people paid the same on one day", func(t *testing.T, u uint) []models.Entry {
			return []models.Entry{mcEntry(t, u, "2026-11-01", "Maid", 2000), mcEntry(t, u, "2026-11-01", "Cook", 2000)}
		}, 0},
		{"another month is not this one", func(t *testing.T, u uint) []models.Entry {
			return []models.Entry{mcEntry(t, u, "2026-10-03", "A", 500), mcEntry(t, u, "2026-10-03", "B", 500)}
		}, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			useSmokeDatabase(t)
			user := moneyCheckTestUser(t)
			entries := tc.setup(t, user.ID)
			findings := mcFindings(t, user.ID, checkMoneyDuplicates)
			if len(findings) != tc.want {
				t.Fatalf("got %v, want %d", mcKeys(findings), tc.want)
			}
			if tc.want == 1 && tc.name == "same day same amount" {
				f := findings[0]
				if f.Key != fmt.Sprintf("dup:%d:%d", entries[0].ID, entries[1].ID) || f.Kind != moneyCheckKindDuplicate ||
					f.Title != "Swiggy ₹486 logged twice?" || f.Body != "Two expenses of ₹486 on 3 Nov." ||
					!strings.HasSuffix(f.Why, "Based on what you logged.") || f.Amount != 486 ||
					f.Action["type"] != "resolve_duplicate" || len(f.EntryIDs) != 2 {
					t.Fatalf("finding = %+v", f)
				}
			}
		})
	}
}

func TestMoneyCheckFees(t *testing.T) {
	cases := []struct {
		name    string
		setup   func(t *testing.T, userID uint)
		want    float64 // the month's finding amount; 0 = no finding
		wantYTD float64
		late    bool
	}{
		{"logged late fee", func(t *testing.T, u uint) {
			mcEntry(t, u, "2026-11-12", "Card late fee", 500)
		}, 500, 500, true},
		{"school fees, a doctor's fee and GST on a bill are spending, not fees", func(t *testing.T, u uint) {
			mcEntry(t, u, "2026-11-12", "School fees", 25000)
			mcEntry(t, u, "2026-11-13", "Doctor fee", 800)
			mcEntry(t, u, "2026-11-14", "Dinner", 2360, func(e *models.Entry) { e.Notes = "incl GST" })
		}, 0, 0, false},
		{"coffee is not a fee", func(t *testing.T, u uint) {
			mcEntry(t, u, "2026-11-12", "Coffee", 300)
			mcEntry(t, u, "2026-11-12", "Mobile recharge", 300)
			mcEntry(t, u, "2026-11-12", "Electricity charges", 1300)
		}, 0, 0, false},
		{"fee words in notes, convenience fee", func(t *testing.T, u uint) {
			mcEntry(t, u, "2026-11-12", "Movie tickets", 120, func(e *models.Entry) { e.Notes = "convenience fee" })
		}, 120, 120, false},
		{"imported statement interest line", func(t *testing.T, u uint) {
			mcEntry(t, u, "2026-11-20", "FINANCE CHARGES", 845, func(e *models.Entry) { e.Source = models.EntrySourceStatement })
		}, 845, 845, false},
		{"under ₹50 is noise but still counts for the year", func(t *testing.T, u uint) {
			mcEntry(t, u, "2026-11-12", "ATM fee", 21)
			mcEntry(t, u, "2026-03-12", "Penalty", 1000)
		}, 0, 1021, false},
		{"card EMI interest from the schedule", func(t *testing.T, u uint) {
			emi := mcEntry(t, u, "2026-11-05", "Phone", 5300, func(e *models.Entry) {
				e.Tag = emiInstallmentTag
				e.Notes = "EMI 1 of 12 · ₹5000 principal, ₹300 interest"
			})
			installment := models.CardEMIInstallment{PlanID: 1, UserID: u, AccountID: 1, Seq: 1, DueDate: "2026-11-05",
				Amount: mcRupees(5300), PrincipalPart: mcRupees(5000), InterestPart: mcRupees(300), Status: "billed", EntryID: &emi.ID}
			if err := database.DB.Create(&installment).Error; err != nil {
				t.Fatal(err)
			}
		}, 300, 300, false},
		{"loan processing fee in its start month", func(t *testing.T, u uint) {
			loan := models.Subscription{UserID: u, Name: "Car loan", Amount: mcRupees(12000), Kind: "loan",
				ProcessingFee: mcRupees(2500), StartDate: "2026-11-07", NextDueDate: "2026-12-07", Status: "active"}
			if err := database.DB.Create(&loan).Error; err != nil {
				t.Fatal(err)
			}
		}, 2500, 2500, false},
		{"card annual fee not waived", func(t *testing.T, u uint) {
			card := models.Account{UserID: u, Name: "HDFC Regalia", Type: "credit_card", AnnualFee: mcRupees(2500), FeeMonth: "November"}
			if err := database.DB.Create(&card).Error; err != nil {
				t.Fatal(err)
			}
		}, 2500, 2500, false},
		{"card annual fee waived by spend", func(t *testing.T, u uint) {
			card := models.Account{UserID: u, Name: "SBI SimplyClick", Type: "credit_card", AnnualFee: mcRupees(499),
				FeeMonth: "November", FeeWaiverSpend: mcRupees(1000)}
			if err := database.DB.Create(&card).Error; err != nil {
				t.Fatal(err)
			}
			mcEntry(t, u, "2026-06-10", "Shopping", 5000, func(e *models.Entry) { e.AccountID = &card.ID; e.Mode = "Card" })
		}, 0, 0, false},
		{"logged annual fee is not counted twice", func(t *testing.T, u uint) {
			card := models.Account{UserID: u, Name: "Axis", Type: "credit_card", AnnualFee: mcRupees(1000), FeeMonth: "November"}
			if err := database.DB.Create(&card).Error; err != nil {
				t.Fatal(err)
			}
			mcEntry(t, u, "2026-11-15", "Annual fee + GST", 1180, func(e *models.Entry) { e.AccountID = &card.ID })
		}, 1180, 1180, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			useSmokeDatabase(t)
			user := moneyCheckTestUser(t)
			tc.setup(t, user.ID)
			findings := mcFindings(t, user.ID, checkMoneyFees)
			if tc.want == 0 {
				if len(findings) != 0 {
					t.Fatalf("expected no fee finding, got %+v", findings)
				}
			} else {
				if len(findings) != 1 || findings[0].Amount != tc.want || findings[0].Key != "fee:2026-11" ||
					findings[0].Action["type"] != "review_entries" {
					t.Fatalf("got %+v, want ₹%v", findings, tc.want)
				}
				if got := strings.Contains(findings[0].Body, "late fee"); got != tc.late {
					t.Fatalf("late-fee tip = %v in %q", got, findings[0].Body)
				}
			}
			check, err := buildMoneyCheck(mcScope(t, user.ID))
			if err != nil {
				t.Fatal(err)
			}
			if check.FeesYTD != tc.wantYTD {
				t.Fatalf("fees_ytd = %v, want %v", check.FeesYTD, tc.wantYTD)
			}
		})
	}
}

func mcSubscriptionWithPayment(t *testing.T, userID uint, plan, logged float64, status string) models.Subscription {
	t.Helper()
	subscription := models.Subscription{UserID: userID, Name: "Netflix", Merchant: "Netflix", Category: "Entertainment",
		Amount: mcRupees(plan), NextDueDate: "2026-12-08", Status: "active", Kind: "subscription"}
	if err := database.DB.Create(&subscription).Error; err != nil {
		t.Fatal(err)
	}
	entry := mcEntry(t, userID, "2026-11-08", "Netflix", logged, withMerchant("Netflix"))
	occurrence := models.SubscriptionOccurrence{UserID: userID, SubscriptionID: subscription.ID, EntryID: entry.ID,
		DueDate: "2026-11-08", Status: status}
	if err := database.DB.Create(&occurrence).Error; err != nil {
		t.Fatal(err)
	}
	return subscription
}

func TestMoneyCheckPlanRises(t *testing.T) {
	cases := []struct {
		name   string
		plan   float64
		logged float64
		status string
		want   bool
	}{
		{"logged well above the plan", 499, 649, subscriptionOccurrenceConfirmed, true},
		{"5% and ₹10", 400, 421, subscriptionOccurrenceConfirmed, true},
		{"under 5%", 499, 515, subscriptionOccurrenceConfirmed, false},
		{"5% but under ₹10", 150, 159, subscriptionOccurrenceConfirmed, false},
		{"pending occurrences don't count", 499, 649, subscriptionOccurrencePending, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			useSmokeDatabase(t)
			user := moneyCheckTestUser(t)
			subscription := mcSubscriptionWithPayment(t, user.ID, tc.plan, tc.logged, tc.status)
			findings := mcFindings(t, user.ID, checkMoneyPlanRises)
			if (len(findings) == 1) != tc.want || len(findings) > 1 {
				t.Fatalf("got %+v", findings)
			}
			if !tc.want {
				return
			}
			f := findings[0]
			wantKey := fmt.Sprintf("price:sub:%d:%s", subscription.ID, keyRupees(mcRupees(tc.logged)))
			if f.Key != wantKey || f.Kind != moneyCheckKindPriceRise || f.Action["type"] != "update_plan" ||
				f.Action["subscription_id"] != subscription.ID || f.Action["new_amount"] != tc.logged || f.Action["old_amount"] != tc.plan {
				t.Fatalf("finding = %+v (want key %s)", f, wantKey)
			}
			if tc.logged == 649 && f.Title != "Netflix logged at ₹649, plan says ₹499" {
				t.Fatalf("title = %q", f.Title)
			}
		})
	}
}

func TestMoneyCheckPatternRises(t *testing.T) {
	history := func(t *testing.T, u uint, category string, amounts ...float64) []models.Entry {
		dates := []string{"2026-08-05", "2026-09-05", "2026-10-05", "2026-11-05"}
		entries := []models.Entry{}
		for index, amount := range amounts {
			entries = append(entries, mcEntry(t, u, dates[index], "Cult gym", amount, withMerchant("Cult"), withCategory(category)))
		}
		return entries
	}
	cases := []struct {
		name  string
		setup func(t *testing.T, u uint)
		want  string
	}{
		{"10% above the median", func(t *testing.T, u uint) { history(t, u, "Health", 1000, 1000, 1000, 1200) }, "price:rec:cult|health:1200"},
		{"a small move is not a rise", func(t *testing.T, u uint) { history(t, u, "Health", 1000, 1000, 1000, 1050) }, ""},
		{"Bills need 20%", func(t *testing.T, u uint) { history(t, u, "Bills", 1000, 1000, 1000, 1150) }, ""},
		{"Bills at 25%", func(t *testing.T, u uint) { history(t, u, "Bills", 1000, 1000, 1000, 1250) }, "price:rec:cult|bills:1250"},
		{"not logged this month", func(t *testing.T, u uint) { history(t, u, "Health", 1000, 1000, 1200) }, ""},
		{"a saved plan covers it (C3a's job)", func(t *testing.T, u uint) {
			history(t, u, "Health", 1000, 1000, 1000, 1200)
			if err := database.DB.Create(&models.Subscription{UserID: u, Name: "Cult", Merchant: "Cult", Amount: mcRupees(1000),
				NextDueDate: "2026-12-05", Status: "active"}).Error; err != nil {
				t.Fatal(err)
			}
		}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			useSmokeDatabase(t)
			user := moneyCheckTestUser(t)
			tc.setup(t, user.ID)
			findings := []MoneyCheckFinding{}
			for _, f := range mcFindings(t, user.ID, checkMoneyPatterns) {
				if f.Kind == moneyCheckKindPriceRise {
					findings = append(findings, f)
				}
			}
			if tc.want == "" {
				if len(findings) != 0 {
					t.Fatalf("expected none, got %v", mcKeys(findings))
				}
				return
			}
			if len(findings) != 1 || findings[0].Key != tc.want || findings[0].Action["type"] != "open_history" ||
				findings[0].Action["merchant"] != "Cult" {
				t.Fatalf("got %+v, want %s", findings, tc.want)
			}
		})
	}
}

func TestMoneyCheckMissingBills(t *testing.T) {
	broadband := func(t *testing.T, u uint, amount float64, dates ...string) {
		for _, date := range dates {
			mcEntry(t, u, date, "Airtel broadband", amount, withMerchant("Airtel"), withCategory("Bills"),
				func(e *models.Entry) { e.Mode = "Card" })
		}
	}
	cases := []struct {
		name  string
		setup func(t *testing.T, u uint)
		want  bool
	}{
		{"three months then nothing", func(t *testing.T, u uint) {
			broadband(t, u, 799, "2026-08-03", "2026-09-03", "2026-10-03")
		}, true},
		{"logged in the month", func(t *testing.T, u uint) {
			broadband(t, u, 799, "2026-08-03", "2026-09-03", "2026-10-03", "2026-11-04")
		}, false},
		{"logged late, in December", func(t *testing.T, u uint) {
			broadband(t, u, 799, "2026-08-03", "2026-09-03", "2026-10-03", "2026-12-02")
		}, false},
		{"only two past payments", func(t *testing.T, u uint) {
			broadband(t, u, 799, "2026-09-03", "2026-10-03")
		}, false},
		{"small amounts are noise", func(t *testing.T, u uint) {
			broadband(t, u, 60, "2026-08-03", "2026-09-03", "2026-10-03")
		}, false},
		{"the user said it is not recurring", func(t *testing.T, u uint) {
			broadband(t, u, 799, "2026-08-03", "2026-09-03", "2026-10-03")
			if err := database.DB.Create(&models.RecurringCandidateDecision{UserID: u, CandidateKey: "airtel|bills",
				Decision: recurringDecisionDismissed, LastReviewedAt: time.Now()}).Error; err != nil {
				t.Fatal(err)
			}
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			useSmokeDatabase(t)
			user := moneyCheckTestUser(t)
			tc.setup(t, user.ID)
			findings := []MoneyCheckFinding{}
			for _, f := range mcFindings(t, user.ID, checkMoneyPatterns) {
				if f.Kind == moneyCheckKindMissing {
					findings = append(findings, f)
				}
			}
			if (len(findings) == 1) != tc.want || len(findings) > 1 {
				t.Fatalf("got %+v", findings)
			}
			if !tc.want {
				return
			}
			f := findings[0]
			prefill, _ := f.Action["prefill"].(map[string]any)
			if f.Key != "missing:airtel|bills:2026-11" || f.Action["type"] != "log_missing" || prefill["amount"] != 799.0 ||
				prefill["category"] != "Bills" || prefill["mode"] != "Card" || prefill["merchant"] != "Airtel" ||
				prefill["title"] != "Airtel broadband" || prefill["account_id"] != nil || prefill["date"] == nil ||
				f.Title != "Airtel not logged in November?" {
				t.Fatalf("finding = %+v", f)
			}
		})
	}
}

func TestMoneyCheckRefunds(t *testing.T) {
	refund := func(expected, status string, amount float64) func(*models.Entry) {
		return func(e *models.Entry) {
			value := mcRupees(amount)
			e.RefundableAmount = &value
			e.RefundExpectedOn = &expected
			e.RefundStatus = &status
		}
	}
	cases := []struct {
		name  string
		tweak func(*models.Entry)
		want  bool
	}{
		{"overdue", refund("2026-11-20", refundStatusPending, 600), true},
		{"expected long ago still shows", refund("2026-09-01", refundStatusPending, 600), true},
		{"within the 3-day grace and after the month", refund("2026-12-08", refundStatusPending, 600), false},
		{"received", refund("2026-11-20", refundStatusReceived, 600), false},
		{"small", refund("2026-11-20", refundStatusPending, 30), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			useSmokeDatabase(t)
			user := moneyCheckTestUser(t)
			entry := mcEntry(t, user.ID, "2026-11-10", "Myntra return", 600, tc.tweak)
			findings := mcFindings(t, user.ID, checkMoneyRefunds)
			if (len(findings) == 1) != tc.want || len(findings) > 1 {
				t.Fatalf("got %+v", findings)
			}
			if tc.want && (findings[0].Key != fmt.Sprintf("refund:%d", entry.ID) || findings[0].Action["entry_id"] != entry.ID ||
				findings[0].Action["type"] != "open_entry") {
				t.Fatalf("finding = %+v", findings[0])
			}
		})
	}
}

func mcSplitBill(t *testing.T, userID, friendID uint, date string, share float64) models.SplitBill {
	t.Helper()
	bill := models.SplitBill{UserID: userID, Title: "Dinner at Toit", TotalAmount: mcRupees(share * 2), Date: date}
	if err := database.DB.Create(&bill).Error; err != nil {
		t.Fatal(err)
	}
	participant := models.SplitParticipant{UserID: userID, BillID: bill.ID, FriendID: friendID,
		ShareAmount: mcRupees(share), Direction: splitDirectionFriendOwesUser}
	if err := database.DB.Create(&participant).Error; err != nil {
		t.Fatal(err)
	}
	return bill
}

func TestMoneyCheckFriendsOwe(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, u, friend uint) uint // returns the expected bill id, 0 for none
	}{
		{"owed for over 30 days", func(t *testing.T, u, f uint) uint {
			return mcSplitBill(t, u, f, "2026-10-01", 500).ID
		}},
		{"too recent", func(t *testing.T, u, f uint) uint {
			mcSplitBill(t, u, f, "2026-11-25", 500)
			return 0
		}},
		{"under ₹200", func(t *testing.T, u, f uint) uint {
			mcSplitBill(t, u, f, "2026-10-01", 150)
			return 0
		}},
		{"the oldest bill still unpaid, after a part payment", func(t *testing.T, u, f uint) uint {
			mcSplitBill(t, u, f, "2026-08-01", 400)
			second := mcSplitBill(t, u, f, "2026-09-01", 400)
			mcSplitBill(t, u, f, "2026-11-20", 100)
			// Paid 400: the August bill is settled, September's is the oldest open.
			if err := database.DB.Create(&models.SplitSettlement{UserID: u, FriendID: f, Amount: mcRupees(400),
				Direction: settlementDirectionFriendPaidUser, Date: "2026-09-10"}).Error; err != nil {
				t.Fatal(err)
			}
			return second.ID
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			useSmokeDatabase(t)
			user := moneyCheckTestUser(t)
			friend := models.SplitFriend{UserID: user.ID, Name: "Rahul"}
			if err := database.DB.Create(&friend).Error; err != nil {
				t.Fatal(err)
			}
			billID := tc.setup(t, user.ID, friend.ID)
			findings := mcFindings(t, user.ID, checkMoneyOwed)
			if billID == 0 {
				if len(findings) != 0 {
					t.Fatalf("expected none, got %+v", findings)
				}
				return
			}
			if len(findings) != 1 || findings[0].Key != fmt.Sprintf("owed:%d:%d", friend.ID, billID) ||
				findings[0].Action["type"] != "remind_friend" || findings[0].Action["friend_id"] != friend.ID ||
				findings[0].Action["friend_name"] != "Rahul" || !strings.HasPrefix(findings[0].Title, "Rahul owes you ₹") {
				t.Fatalf("got %+v", findings)
			}
		})
	}
}

func TestMoneyCheckRankingCapsAtFiveAndTwoMissing(t *testing.T) {
	findings := []MoneyCheckFinding{}
	for index, amount := range []float64{100, 900, 800, 700, 600, 500, 400} {
		kind := moneyCheckKindDuplicate
		if index >= 1 && index <= 3 {
			kind = moneyCheckKindMissing
		}
		findings = append(findings, MoneyCheckFinding{Key: fmt.Sprintf("k%d", index), Kind: kind, Amount: amount})
	}
	ranked := rankMoneyCheckFindings(findings)
	if got := strings.Join(mcKeys(ranked), ","); got != "k1,k2,k4,k5,k6" {
		t.Fatalf("ranked = %s", got)
	}
}

func TestMoneyCheckEndpointAndDecisions(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	pinMoneyCheckClock(t)
	router := smokeRouter(t)
	user, token := createBillingTestUserSession(t)

	first := mcEntry(t, user.ID, "2026-11-03", "Swiggy", 486, withMerchant("Swiggy"))
	second := mcEntry(t, user.ID, "2026-11-03", "Swiggy", 486, withMerchant("Swiggy"))
	subscription := mcSubscriptionWithPayment(t, user.ID, 499, 649, subscriptionOccurrenceConfirmed)
	mcEntry(t, user.ID, "2026-11-12", "Late fee", 700)

	// Only closed months.
	for _, month := range []string{"2026-12", "2027-01", "nope"} {
		body := performJSONRequest[map[string]any](t, router, http.MethodGet, "/v1/money-check?month="+month, token, nil, http.StatusUnprocessableEntity)
		if body["error"] != "invalid_month" {
			t.Fatalf("%s: %v", month, body)
		}
	}

	check := performJSONRequest[MoneyCheckResponse](t, router, http.MethodGet, "/v1/money-check", token, nil, http.StatusOK)
	dupKey := fmt.Sprintf("dup:%d:%d", first.ID, second.ID)
	priceKey := fmt.Sprintf("price:sub:%d:649", subscription.ID)
	if check.Month != "2026-11" || check.Label != "November 2026" || len(check.Done) != 0 || len(check.Checked) != 7 ||
		strings.Join(mcKeys(check.Findings), ",") != "fee:2026-11,"+dupKey+","+priceKey || check.FeesYTD != 700 {
		t.Fatalf("check = %+v", check)
	}

	// Validation.
	for _, body := range []map[string]any{
		{"key": dupKey, "decision": "maybe"},
		{"key": "", "decision": "dismissed"},
		{"key": dupKey, "decision": "snoozed"},
		{"key": dupKey, "decision": "fixed", "apply": true},
		{"key": "anything:at-all", "decision": "dismissed"},
		{"key": "dupx:1:2", "decision": "dismissed"},
	} {
		performJSONRequest[map[string]any](t, router, http.MethodPost, "/v1/money-check/decisions", token, body, http.StatusUnprocessableEntity)
	}
	_, otherToken := createBillingTestUserSession(t)
	performJSONRequest[map[string]any](t, router, http.MethodPost, "/v1/money-check/decisions", otherToken,
		map[string]any{"key": priceKey, "decision": "fixed", "apply": true}, http.StatusNotFound)

	// "Delete one": fixed, then the entry goes; the snapshot keeps it in done.
	performJSONRequest[map[string]any](t, router, http.MethodPost, "/v1/money-check/decisions", token,
		map[string]any{"key": dupKey, "decision": "fixed"}, http.StatusOK)
	if err := database.DB.Delete(&models.Entry{}, second.ID).Error; err != nil {
		t.Fatal(err)
	}
	// "Update plan to ₹649".
	performJSONRequest[map[string]any](t, router, http.MethodPost, "/v1/money-check/decisions", token,
		map[string]any{"key": priceKey, "decision": "fixed", "apply": true}, http.StatusOK)
	var updated models.Subscription
	database.DB.First(&updated, subscription.ID)
	if updated.Amount != mcRupees(649) {
		t.Fatalf("plan amount = %v", updated.Amount)
	}
	// A snooze into the past is refused; one that has since ended puts the
	// finding back in the list.
	performJSONRequest[map[string]any](t, router, http.MethodPost, "/v1/money-check/decisions", token,
		map[string]any{"key": "fee:2026-11", "decision": "snoozed", "snooze_until": "2026-12-01"}, http.StatusUnprocessableEntity)
	performJSONRequest[map[string]any](t, router, http.MethodPost, "/v1/money-check/decisions", token,
		map[string]any{"key": "fee:2026-11", "decision": "snoozed", "snooze_until": "2027-01-01"}, http.StatusOK)
	database.DB.Model(&models.MoneyCheckDecision{}).Where("finding_key = ?", "fee:2026-11").Update("snooze_until", "2026-12-01")

	check = performJSONRequest[MoneyCheckResponse](t, router, http.MethodGet, "/v1/money-check?month=2026-11", token, nil, http.StatusOK)
	if strings.Join(mcKeys(check.Findings), ",") != "fee:2026-11" {
		t.Fatalf("findings = %v", mcKeys(check.Findings))
	}
	if len(check.Done) != 2 {
		t.Fatalf("done = %+v", check.Done)
	}
	for _, done := range check.Done {
		if done.Decision != "fixed" || (done.Key != dupKey && done.Key != priceKey) || done.Title == "" {
			t.Fatalf("done = %+v", done)
		}
	}

	// Snoozed into the future: done, as snoozed. Re-deciding is an upsert.
	for range 2 {
		performJSONRequest[map[string]any](t, router, http.MethodPost, "/v1/money-check/decisions", token,
			map[string]any{"key": "fee:2026-11", "decision": "snoozed", "snooze_until": "2026-12-31"}, http.StatusOK)
	}
	check = performJSONRequest[MoneyCheckResponse](t, router, http.MethodGet, "/v1/money-check", token, nil, http.StatusOK)
	if len(check.Findings) != 0 || len(check.Done) != 3 {
		t.Fatalf("check = %+v", check)
	}
	var rows int64
	database.DB.Model(&models.MoneyCheckDecision{}).Where("user_id = ?", user.ID).Count(&rows)
	if rows != 3 {
		t.Fatalf("decision rows = %d", rows)
	}

	// Another month shows none of this.
	october := performJSONRequest[MoneyCheckResponse](t, router, http.MethodGet, "/v1/money-check?month=2026-10", token, nil, http.StatusOK)
	if len(october.Findings) != 0 || len(october.Done) != 0 {
		t.Fatalf("october = %+v", october)
	}
}

func TestMonthlyReviewCopyMentionsMoneyCheck(t *testing.T) {
	review := MonthlyReviewResponse{Label: "November 2026", Summary: DashboardSummary{TotalSpent: 450, ExpenseCount: 1}}
	if _, body := monthlyReviewCopy(review); body != "₹450 across 1 transaction." {
		t.Fatalf("no findings, no clause: %q", body)
	}
	review.MoneyCheckOpen = 1
	if _, body := monthlyReviewCopy(review); body != "₹450 across 1 transaction. Your money check found 1 thing worth a look." {
		t.Fatalf("one: %q", body)
	}
	review.MoneyCheckOpen = 3
	review.Summary.TotalSetAside = 2000
	if _, body := monthlyReviewCopy(review); body != "₹450 across 1 transaction. You set aside ₹2,000 for your goals. Your money check found 3 things worth a look." {
		t.Fatalf("three: %q", body)
	}
}

func TestMonthlyReviewPushCountsOpenFindings(t *testing.T) {
	useSmokeDatabase(t)
	pinMoneyCheckClock(t)
	user := moneyCheckTestUser(t)
	for day := 1; day <= 6; day++ {
		mcEntry(t, user.ID, fmt.Sprintf("2026-11-%02d", day+10), fmt.Sprintf("Spend %d", day), float64(200+day*37))
	}
	mcEntry(t, user.ID, "2026-11-03", "Groceries", 486)
	mcEntry(t, user.ID, "2026-11-03", "Groceries", 486)
	dateRange, err := monthlyReviewRange("2026-11", indiaLocation())
	if err != nil {
		t.Fatal(err)
	}
	sent, err := sendMonthlyReview(user.ID, "2026-11", dateRange)
	if err != nil || !sent {
		t.Fatalf("sent = %v, %v", sent, err)
	}
	var notification models.Notification
	if err := database.DB.Where("user_id = ? AND type = ?", user.ID, monthlyReviewNotificationType).First(&notification).Error; err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(notification.Body, " Your money check found 1 thing worth a look.") {
		t.Fatalf("body = %q", notification.Body)
	}
}

func TestLoggedFeeWordsAreWholeWords(t *testing.T) {
	for text, want := range map[string]bool{
		"Coffee":              false,
		"Mobile recharge":     false,
		"Income tax":          false,
		"Late fee":            true,
		"Cheque bounce":       true,
		"Min balance penalty": true,
		"Loan interest":       false,
		"Zero interest EMI":   false,
		"Interest charged":    true,
		"Bounce scooter":      false,
		"GST":                 false,
		"School fees":         false,
		"Convenience fee":     true,
		"Fine dining":         false,
		"Traffic challan":     true,
	} {
		entry := models.Entry{Title: text}
		if got := isLoggedFeeEntry(entry); got != want {
			t.Errorf("%q: got %v, want %v", text, got, want)
		}
	}
}

// A salary that went up, a card bill, a loan EMI and an SIP are not prices.
func TestMoneyCheckPlanRisesSkipWhatIsNotAPrice(t *testing.T) {
	cases := []struct {
		name  string
		setup func(subscription *models.Subscription, entry *models.Entry)
	}{
		{"salary rise", func(s *models.Subscription, e *models.Entry) { s.Kind = recurringKindIncome; e.Type = "income" }},
		{"card bill payment", func(_ *models.Subscription, e *models.Entry) { e.PurposeType = cardPaymentPurposeType }},
		{"loan EMI prepayment", func(s *models.Subscription, _ *models.Entry) { s.Kind = recurringKindLoan }},
		{"SIP stepped up", func(s *models.Subscription, _ *models.Entry) { s.Kind = recurringKindInvestment }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			useSmokeDatabase(t)
			user := moneyCheckTestUser(t)
			subscription := mcSubscriptionWithPayment(t, user.ID, 80000, 85000, subscriptionOccurrenceConfirmed)
			var occurrence models.SubscriptionOccurrence
			database.DB.Where("subscription_id = ?", subscription.ID).First(&occurrence)
			var entry models.Entry
			database.DB.First(&entry, occurrence.EntryID)
			tc.setup(&subscription, &entry)
			database.DB.Save(&subscription)
			database.DB.Save(&entry)
			if findings := mcFindings(t, user.ID, checkMoneyPlanRises); len(findings) != 0 {
				t.Fatalf("flagged as a price rise: %+v", findings)
			}
		})
	}
}

func TestMoneyCheckDecisionsStopAtTheCeiling(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useSmokeDatabase(t)
	pinMoneyCheckClock(t)
	router := smokeRouter(t)
	user, token := createBillingTestUserSession(t)

	rows := make([]models.MoneyCheckDecision, 0, moneyCheckDecisionCeiling)
	for index := 0; index < moneyCheckDecisionCeiling; index++ {
		rows = append(rows, models.MoneyCheckDecision{
			UserID: user.ID, FindingKey: fmt.Sprintf("dup:%d:%d", index, index+1), Decision: "dismissed", DecidedAt: time.Now(),
		})
	}
	if err := database.DB.CreateInBatches(rows, 200).Error; err != nil {
		t.Fatal(err)
	}
	performJSONRequest[map[string]any](t, router, http.MethodPost, "/v1/money-check/decisions", token,
		map[string]any{"key": "dup:999999:1000000", "decision": "dismissed"}, http.StatusUnprocessableEntity)
	// Changing one already saved still works.
	performJSONRequest[map[string]any](t, router, http.MethodPost, "/v1/money-check/decisions", token,
		map[string]any{"key": "dup:0:1", "decision": "fixed"}, http.StatusOK)
}
