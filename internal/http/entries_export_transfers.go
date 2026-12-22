package http

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"finnri/internal/database"
	"finnri/internal/models"
)

// transferExportLeg is one side of a transfer as a CSV row: money out of the
// account it came from, or into the account it went to. A transfer is two
// legs, so summing the amount column per account (in minus out) moves each
// account's balance exactly as the app does.
type transferExportLeg struct {
	transfer    models.Transfer
	out         bool
	accountID   uint
	accountName string
	otherName   string
}

// Filters a transfer cannot match. With any of them set the export is a
// slice of spending or income (a category, a mode, a search, an amount
// range, an event, a goal, a tag) and transfers are left out, as they are
// from every total. Dates and one account apply to transfers as to entries.
var transferExcludingExportFilters = []string{
	"category", "uncategorised", "mode", "event_id", "goal_id",
	"min_amount", "max_amount", "tag", "q",
}

func exportIncludesTransfers(values url.Values) bool {
	if kind := strings.TrimSpace(values.Get("type")); kind != "" && !strings.EqualFold(kind, "all") {
		return false
	}
	for _, key := range transferExcludingExportFilters {
		if strings.TrimSpace(values.Get(key)) != "" {
			return false
		}
	}
	return true
}

// transferExportLegs loads the legs the export's filters cover, newest first.
// The filters have already been checked by filteredEntriesQuery, so a value
// that is present here is well formed.
func transferExportLegs(userID uint, values url.Values) ([]transferExportLeg, error) {
	if !exportIncludesTransfers(values) {
		return nil, nil
	}
	query := database.DB.Where("user_id = ?", userID)
	var accountFilter uint
	if raw := strings.TrimSpace(values.Get("account_id")); raw != "" {
		parsed, err := strconv.ParseUint(raw, 10, 32)
		if err != nil {
			return nil, nil
		}
		accountFilter = uint(parsed)
		query = query.Where("from_account_id = ? OR to_account_id = ?", accountFilter, accountFilter)
	}
	if start := strings.TrimSpace(values.Get("start_date")); start != "" {
		query = query.Where("date >= ?", start)
	}
	if end := strings.TrimSpace(values.Get("end_date")); end != "" {
		query = query.Where("date <= ?", end)
	}
	var transfers []models.Transfer
	if err := query.Order("date desc, created_at desc, id desc").Find(&transfers).Error; err != nil {
		return nil, err
	}
	if len(transfers) == 0 {
		return nil, nil
	}

	ids := []uint{}
	for _, transfer := range transfers {
		ids = append(ids, transfer.FromAccountID, transfer.ToAccountID)
	}
	var accounts []models.Account
	if err := database.DB.Where("user_id = ? AND id IN ?", userID, ids).Find(&accounts).Error; err != nil {
		return nil, err
	}
	byID := make(map[uint]models.Account, len(accounts))
	for _, account := range accounts {
		byID[account.ID] = account
	}
	name := func(id uint) string { return strings.TrimSpace(byID[id].Name) }

	legs := make([]transferExportLeg, 0, len(transfers)*2)
	for _, transfer := range transfers {
		// Out first: read top to bottom, the money leaves before it lands.
		if accountFilter == 0 || accountFilter == transfer.FromAccountID {
			legs = append(legs, transferExportLeg{
				transfer: transfer, out: true,
				accountID: transfer.FromAccountID, accountName: name(transfer.FromAccountID),
				otherName: name(transfer.ToAccountID),
			})
		}
		if accountFilter == 0 || accountFilter == transfer.ToAccountID {
			legs = append(legs, transferExportLeg{
				transfer: transfer, out: false,
				accountID: transfer.ToAccountID, accountName: name(transfer.ToAccountID),
				otherName: name(transfer.FromAccountID),
			})
		}
	}
	return legs, nil
}

// legSortsBefore says whether a leg goes above an entry in a newest-first
// list: a later day, or the same day and made later.
func legSortsBefore(leg transferExportLeg, date string, createdAt time.Time) bool {
	legDate := models.CalendarDay(leg.transfer.Date)
	entryDate := models.CalendarDay(date)
	if legDate != entryDate {
		return legDate > entryDate
	}
	return leg.transfer.CreatedAt.After(createdAt)
}

func (leg transferExportLeg) row() []string {
	kind, title := "transfer_in", "Transfer from "+leg.otherName
	if leg.out {
		kind, title = "transfer_out", "Transfer to "+leg.otherName
	}
	transfer := leg.transfer
	return []string{
		fmt.Sprintf("transfer-%d", transfer.ID),
		models.CalendarDay(transfer.Date),
		"",
		kind,
		transfer.Amount.String(),
		// Accounts and transfers carry no currency: Finnri is rupees only.
		"INR",
		strings.TrimSpace(title),
		"Transfer",
		"",
		fmt.Sprintf("%d", leg.accountID),
		leg.accountName,
		"",
		"transfer",
		transfer.Note,
		"",
		transfer.CreatedAt.UTC().Format("2006-01-02T15:04:05Z07:00"),
		transfer.UpdatedAt.UTC().Format("2006-01-02T15:04:05Z07:00"),
		"",
	}
}
