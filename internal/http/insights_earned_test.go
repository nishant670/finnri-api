package http

import (
	"fmt"
	"testing"
	"time"

	"finnri/internal/database"
	"finnri/internal/models"
)

// Refunds received and card-statement credits are stored as income, so a
// month with no salary and one ₹300 cashback used to read as "income logged"
// on Home's "Kept so far". TotalEarned leaves them out; TotalIncome keeps them.
func TestDashboardTotalEarnedLeavesOutRefundsAndStatementCredits(t *testing.T) {
	type row struct {
		entryType, amount, category, source string
	}
	cases := []struct {
		name       string
		rows       []row
		wantIncome float64
		wantEarned float64
		wantSpent  float64
	}{
		{
			name:       "salary only",
			rows:       []row{{"income", "50000", "Salary", "manual"}, {"expense", "20000", "Rent", "manual"}},
			wantIncome: 50000, wantEarned: 50000, wantSpent: 20000,
		},
		{
			name:       "statement cashback with no salary",
			rows:       []row{{"income", "300", "Other", models.EntrySourceStatement}, {"expense", "20000", "Rent", "manual"}},
			wantIncome: 300, wantEarned: 0, wantSpent: 20000,
		},
		{
			name:       "refund received with no salary",
			rows:       []row{{"income", "1200", "Refund", "manual"}, {"expense", "5000", "Shopping", "manual"}},
			wantIncome: 1200, wantEarned: 0, wantSpent: 5000,
		},
		{
			name:       "refund category matched case-insensitively",
			rows:       []row{{"income", "400", " refund ", "text"}},
			wantIncome: 400, wantEarned: 0,
		},
		{
			name: "salary plus refund plus cashback",
			rows: []row{
				{"income", "60000", "Salary", "recurring"},
				{"income", "1200", "Refund", "manual"},
				{"income", "300", "Other", models.EntrySourceStatement},
				{"income", "2000", "Freelance", "voice"},
			},
			wantIncome: 63500, wantEarned: 62000,
		},
		{
			name:       "statement expenses do not touch earned",
			rows:       []row{{"expense", "900", "Bills", models.EntrySourceStatement}, {"income", "10000", "Salary", "manual"}},
			wantIncome: 10000, wantEarned: 10000, wantSpent: 900,
		},
		{
			name:      "no income at all",
			rows:      []row{{"expense", "700", "Food", "manual"}},
			wantSpent: 700,
		},
	}

	location := time.FixedZone("IST", 5*60*60+30*60)
	dateRange := dashboardRange{
		Start:         time.Date(2026, 7, 1, 0, 0, 0, 0, location),
		End:           time.Date(2026, 7, 31, 0, 0, 0, 0, location),
		PreviousStart: time.Date(2026, 5, 31, 0, 0, 0, 0, location),
		PreviousEnd:   time.Date(2026, 6, 30, 0, 0, 0, 0, location),
		Days:          31,
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			useSmokeDatabase(t)
			name := fmt.Sprintf("earned-user-%d", i)
			user := models.User{UUID: name, Username: name, IsGuest: true}
			if err := database.DB.Create(&user).Error; err != nil {
				t.Fatalf("failed to create user: %v", err)
			}
			cash := models.Account{UserID: user.ID, Type: "cash", Name: "Cash", IsDefault: true}
			if err := database.DB.Create(&cash).Error; err != nil {
				t.Fatalf("failed to create account: %v", err)
			}
			entries := make([]models.Entry, 0, len(tc.rows))
			for _, r := range tc.rows {
				entry := dbDashboardEntry(user.ID, cash.ID, "2026-07-10", r.entryType, r.amount, r.category, "", "Cash", "2026-07-10T09:00:00Z")
				entry.Source = r.source
				entries = append(entries, entry)
			}
			if len(entries) > 0 {
				if err := database.DB.Create(&entries).Error; err != nil {
					t.Fatalf("failed to create entries: %v", err)
				}
			}
			fromDB, err := buildDashboardFromDB(user.ID, dateRange)
			if err != nil {
				t.Fatalf("failed to build DB dashboard: %v", err)
			}
			for path, dashboard := range map[string]DashboardResponse{"db": fromDB, "memory": buildDashboard(entries, dateRange)} {
				summary := dashboard.Summary
				if summary.TotalIncome != tc.wantIncome || summary.TotalEarned != tc.wantEarned || summary.TotalSpent != tc.wantSpent {
					t.Fatalf("%s: income/earned/spent = %v/%v/%v, want %v/%v/%v", path,
						summary.TotalIncome, summary.TotalEarned, summary.TotalSpent,
						tc.wantIncome, tc.wantEarned, tc.wantSpent)
				}
			}
		})
	}
}
