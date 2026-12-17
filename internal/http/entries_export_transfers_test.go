package http

import (
	"encoding/csv"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func exportCSVRows(t *testing.T, router *gin.Engine, token, query string) ([]string, [][]string) {
	t.Helper()
	response := performRawRequest(t, router, http.MethodGet, "/v1/entries/export?format=csv"+query, token, nil)
	if response.Code != http.StatusOK {
		t.Fatalf("export status = %d, body = %s", response.Code, response.Body.String())
	}
	rows, err := csv.NewReader(strings.NewReader(response.Body.String())).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	return rows[0], rows[1:]
}

func csvColumn(header []string, name string) int {
	for index, column := range header {
		if column == name {
			return index
		}
	}
	return -1
}

// BUG-5: transfers moved account balances but never reached the CSV, so the
// file didn't add up to the balances the app shows.
func TestExportCSVCarriesTransfersSoBalancesAddUp(t *testing.T) {
	useSmokeDatabase(t)
	checkExportCarriesTransfers(t)
}

// Postgres: transfers.date is a DATE there, compared and ordered as one.
func TestPostgresExportCSVCarriesTransfers(t *testing.T) {
	usePostgresEntryKeyDB(t)
	checkExportCarriesTransfers(t)
}

func checkExportCarriesTransfers(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := smokeRouter(t)
	_, token := createBillingTestUserSession(t)

	bank := createTestAccount(t, router, token, map[string]any{
		"type": "bank", "name": "ICICI Bank", "last4": "8992", "current_balance": 50000,
	})
	wallet := createTestAccount(t, router, token, map[string]any{
		"type": "wallet", "name": "Paytm", "current_balance": 500,
	})
	createExportEntry(t, router, token, bank.ID, map[string]any{
		"title": "Salary", "type": "income", "amount": 40000, "currency": "INR",
		"source": "manual", "mode": "Bank Account", "category": "Salary", "date": "2026-12-01",
	})
	createExportEntry(t, router, token, wallet.ID, map[string]any{
		"title": "Groceries", "type": "expense", "amount": 1250, "currency": "INR",
		"source": "manual", "mode": "UPI", "category": "Groceries", "date": "2026-12-03",
	})
	createExportEntry(t, router, token, bank.ID, map[string]any{
		"title": "Rent", "type": "expense", "amount": 15000, "currency": "INR",
		"source": "manual", "mode": "Bank Account", "category": "Rent", "date": "2026-12-05",
	})
	decodeTransfer(t, transferRequest(t, router, http.MethodPost, "/v1/transfers", token, "x-1", map[string]any{
		"from_account_id": bank.ID, "to_account_id": wallet.ID, "amount": 2000, "date": "2026-12-02", "note": "Top up",
	}), http.StatusCreated)
	decodeTransfer(t, transferRequest(t, router, http.MethodPost, "/v1/transfers", token, "x-2", map[string]any{
		"from_account_id": wallet.ID, "to_account_id": bank.ID, "amount": 300.5, "date": "2026-12-06",
	}), http.StatusCreated)

	header, rows := exportCSVRows(t, router, token, "")
	if len(rows) != 3+4 {
		t.Fatalf("want 3 entries and 4 transfer legs, got %d rows: %v", len(rows), rows)
	}
	typeAt, amountAt, accountAt, dateAt := csvColumn(header, "type"), csvColumn(header, "amount"), csvColumn(header, "account_id"), csvColumn(header, "date")

	// Opening balance plus the CSV's rows, per account, is the balance the
	// app shows.
	net := map[string]float64{}
	for _, row := range rows {
		amount, err := strconv.ParseFloat(row[amountAt], 64)
		if err != nil {
			t.Fatalf("amount %q: %v", row[amountAt], err)
		}
		switch row[typeAt] {
		case "income", "transfer_in":
			net[row[accountAt]] += amount
		case "expense", "transfer_out":
			net[row[accountAt]] -= amount
		default:
			t.Fatalf("unexpected type %q", row[typeAt])
		}
	}
	for _, check := range []struct {
		id      uint
		opening float64
	}{{bank.ID, 50000}, {wallet.ID, 500}} {
		wantRunningBalance(t, listedAccount(t, router, token, check.id), check.opening+net[fmt.Sprint(check.id)])
	}

	// Newest first, each leg beside its day.
	for index := 1; index < len(rows); index++ {
		if rows[index-1][dateAt] < rows[index][dateAt] {
			t.Fatalf("rows out of order at %d: %v", index, rows)
		}
	}
	var out []string
	for _, row := range rows {
		if row[typeAt] == "transfer_out" && row[dateAt] == "2026-12-02" {
			out = row
		}
	}
	if out == nil {
		t.Fatalf("no transfer_out leg for 2 Dec: %v", rows)
	}
	assertCSVValue(t, header, out, "title", "Transfer to Paytm")
	assertCSVValue(t, header, out, "account_name", "ICICI Bank")
	assertCSVValue(t, header, out, "amount", "2000.00")
	assertCSVValue(t, header, out, "category", "Transfer")
	assertCSVValue(t, header, out, "notes", "Top up")
	assertCSVValue(t, header, out, "currency", "INR")

	// One account: only the legs that touch it.
	_, rows = exportCSVRows(t, router, token, fmt.Sprintf("&account_id=%d", wallet.ID))
	legs := 0
	for _, row := range rows {
		if row[accountAt] != fmt.Sprint(wallet.ID) {
			t.Fatalf("row for another account: %v", row)
		}
		if strings.HasPrefix(row[typeAt], "transfer_") {
			legs++
		}
	}
	if legs != 2 {
		t.Fatalf("wallet export has %d transfer legs, want 2: %v", legs, rows)
	}

	// Dates bound transfers too.
	_, rows = exportCSVRows(t, router, token, "&start_date=2026-12-04&end_date=2026-12-31")
	for _, row := range rows {
		if row[typeAt] == "transfer_out" && row[dateAt] == "2026-12-02" {
			t.Fatalf("a transfer outside the dates was exported: %v", rows)
		}
	}
	if len(rows) != 1+2 {
		t.Fatalf("want rent and the 6 Dec transfer's two legs, got %v", rows)
	}

	// A slice of spending or income leaves transfers out.
	for _, query := range []string{"&type=expense", "&category=Rent", "&q=rent", "&min_amount=1"} {
		_, rows = exportCSVRows(t, router, token, query)
		for _, row := range rows {
			if strings.HasPrefix(row[typeAt], "transfer_") {
				t.Fatalf("%s exported a transfer: %v", query, rows)
			}
		}
	}
	// "All" types is no filter.
	if _, rows = exportCSVRows(t, router, token, "&type=all"); len(rows) != 7 {
		t.Fatalf("type=all exported %d rows, want 7", len(rows))
	}
}
