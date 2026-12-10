package http

import (
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"finnri/internal/database"
	"finnri/internal/models"
)

/*
 * Transfers between the user's own accounts (Money tab audit A3, decision 6).
 *
 * A transfer lowers one account's balance and raises another's by the same
 * amount. It lives in its own table, never in entries, so nothing that adds
 * up spending or income can count it. The only readers are the account
 * balance helpers below (loadTransferTotals for the running balance,
 * transferNetFor for the opening worked back from today's balance).
 *
 * Ends must hold money: a credit card or pay-later line is refused (a card
 * bill stays a card_payment entry), and so is a debit card or UPI account
 * linked to a bank (it holds nothing; move the bank's money instead).
 */

const (
	maxTransferNoteLength = 200
	// ₹100 crore: well past anything a person moves between their own
	// accounts, and far inside NUMERIC(19,2).
	maxTransferRupees      = 1_000_000_000
	defaultTransferListMax = 100
	maxTransferListMax     = 500
	transferCreateOp       = "transfer_create"
)

var errTransferNotFound = errors.New("transfer not found")

type transferInput struct {
	FromAccountID uint         `json:"from_account_id"`
	ToAccountID   uint         `json:"to_account_id"`
	Amount        models.Money `json:"amount"`
	Date          string       `json:"date"`
	Note          string       `json:"note"`
}

// transferEndProblem says why an account cannot be a transfer end, or "".
func transferEndProblem(account models.Account, accounts map[uint]models.Account) string {
	if normalizeAccountType(account.Type) == "credit_card" {
		if account.CreditKind == "pay_later" {
			return "is a pay later line; record what you repay as a payment, not a transfer"
		}
		return "is a credit card; pay its bill with Pay bill, not a transfer"
	}
	if account.LinkedAccountID != nil {
		if bank, ok := accounts[*account.LinkedAccountID]; ok {
			return "pays from " + bank.Name + "; move money from " + bank.Name + " instead"
		}
		return "pays from a bank account; move money from that account instead"
	}
	return ""
}

// normalize cleans the input and checks it against the user's accounts. The
// stored transfer, when editing, lets an end that has since been linked stay
// as it was: refusing would make an old transfer impossible to fix.
func (input *transferInput) normalize(tx *gorm.DB, userID uint, stored *models.Transfer) (map[string]string, error) {
	fields := map[string]string{}
	maxAmount := models.Money(maxTransferRupees * 100)
	switch {
	case !input.Amount.IsPositive():
		fields["amount"] = "must be greater than zero"
	case input.Amount > maxAmount:
		fields["amount"] = "is too large"
	}
	input.Date = strings.TrimSpace(input.Date)
	if _, err := parseStrictAPIDate(input.Date); err != nil {
		fields["date"] = "must be a date like 2026-12-11"
	}
	input.Note = strings.Join(strings.Fields(input.Note), " ")
	if utf8.RuneCountInString(input.Note) > maxTransferNoteLength {
		fields["note"] = "must be at most 200 characters"
	}

	var owned []models.Account
	if err := tx.Where("user_id = ?", userID).Find(&owned).Error; err != nil {
		return nil, err
	}
	accounts := make(map[uint]models.Account, len(owned))
	for _, account := range owned {
		accounts[account.ID] = account
	}
	checkEnd := func(field string, id uint, storedID uint) {
		if id == 0 {
			fields[field] = "is required"
			return
		}
		account, ok := accounts[id]
		if !ok {
			fields[field] = "is not one of your accounts"
			return
		}
		if stored != nil && id == storedID {
			return
		}
		if problem := transferEndProblem(account, accounts); problem != "" {
			fields[field] = problem
		}
	}
	var storedFrom, storedTo uint
	if stored != nil {
		storedFrom, storedTo = stored.FromAccountID, stored.ToAccountID
	}
	checkEnd("from_account_id", input.FromAccountID, storedFrom)
	checkEnd("to_account_id", input.ToAccountID, storedTo)
	if input.FromAccountID != 0 && input.FromAccountID == input.ToAccountID {
		fields["to_account_id"] = "must be a different account"
	}
	return fields, nil
}

func (input transferInput) apply(transfer *models.Transfer) {
	transfer.FromAccountID = input.FromAccountID
	transfer.ToAccountID = input.ToAccountID
	transfer.Amount = input.Amount
	transfer.Date = input.Date
	transfer.Note = input.Note
}

func transferIDParam(c *gin.Context) (uint, bool) {
	id, err := strconv.ParseUint(c.Param("id"), 10, 32)
	if err != nil || id == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return 0, false
	}
	return uint(id), true
}

// listTransfers returns the user's transfers, newest first. account_id keeps
// those that move money into or out of that account (and any debit card or
// UPI account linked to it); from and to bound the dates.
func (s *Server) listTransfers(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	query := database.DB.Where("user_id = ?", userID)
	if raw := strings.TrimSpace(c.Query("account_id")); raw != "" {
		accountID, err := strconv.ParseUint(raw, 10, 32)
		if err != nil || accountID == 0 {
			c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_query", "fields": gin.H{"account_id": "must be an account id"}})
			return
		}
		members, err := linkedAccountIDs(database.DB, userID, uint(accountID))
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed_list_transfers"})
			return
		}
		members = append(members, uint(accountID))
		query = query.Where("(from_account_id IN ? OR to_account_id IN ?)", members, members)
	}
	for _, bound := range []struct{ param, clause string }{{"from", "date >= ?"}, {"to", "date <= ?"}} {
		if raw := strings.TrimSpace(c.Query(bound.param)); raw != "" {
			if _, err := parseStrictAPIDate(raw); err != nil {
				c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_query", "fields": gin.H{bound.param: "must be a date like 2026-12-11"}})
				return
			}
			query = query.Where(bound.clause, raw)
		}
	}
	limit := defaultTransferListMax
	if raw := strings.TrimSpace(c.Query("limit")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 {
			c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_query", "fields": gin.H{"limit": "must be a positive number"}})
			return
		}
		limit = min(parsed, maxTransferListMax)
	}
	transfers := []models.Transfer{}
	if err := query.Order("date desc, id desc").Limit(limit).Find(&transfers).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed_list_transfers"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"transfers": transfers})
}

func (s *Server) getTransfer(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	id, ok := transferIDParam(c)
	if !ok {
		return
	}
	var transfer models.Transfer
	if err := database.DB.Where("id = ? AND user_id = ?", id, userID).First(&transfer).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "transfer not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed_load_transfer"})
		return
	}
	c.JSON(http.StatusOK, transfer)
}

// createTransfer records one. An Idempotency-Key makes a retried send return
// the transfer it already made instead of moving the money twice.
func (s *Server) createTransfer(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	var input transferInput
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
		return
	}
	key, ok := moneyWriteKey(c, "invalid_transfer")
	if !ok {
		return
	}
	var transfer models.Transfer
	var fields map[string]string
	replayed := false
	err := database.DB.Transaction(func(tx *gorm.DB) error {
		var err error
		fields, err = input.normalize(tx, userID, nil)
		if err != nil || len(fields) > 0 {
			return err
		}
		previousID, err := claimMoneyWrite(tx, userID, transferCreateOp, key, input)
		if err != nil {
			return err
		}
		if previousID != 0 {
			err := tx.Where("id = ? AND user_id = ?", previousID, userID).First(&transfer).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return errMoneyKeyDeleted
			}
			replayed = true
			return err
		}
		transfer = models.Transfer{UserID: userID}
		input.apply(&transfer)
		if err := tx.Create(&transfer).Error; err != nil {
			return err
		}
		return recordMoneyWriteResult(tx, userID, transferCreateOp, key, transfer.ID)
	})
	if len(fields) > 0 {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_transfer", "fields": fields})
		return
	}
	if err != nil {
		if !respondMoneyKeyError(c, err) {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed_create_transfer"})
		}
		return
	}
	status := http.StatusCreated
	if replayed {
		status = http.StatusOK
	}
	// Read back so the date comes out YYYY-MM-DD on both dialects.
	if err := database.DB.First(&transfer, transfer.ID).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed_load_transfer"})
		return
	}
	c.JSON(status, transfer)
}

// updateTransfer replaces every field. Both balances follow, because they are
// worked out from the transfers that exist, not stored.
func (s *Server) updateTransfer(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	id, ok := transferIDParam(c)
	if !ok {
		return
	}
	var input transferInput
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
		return
	}
	var transfer models.Transfer
	var fields map[string]string
	err := database.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("id = ? AND user_id = ?", id, userID).First(&transfer).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return errTransferNotFound
			}
			return err
		}
		var err error
		fields, err = input.normalize(tx, userID, &transfer)
		if err != nil || len(fields) > 0 {
			return err
		}
		input.apply(&transfer)
		return tx.Save(&transfer).Error
	})
	if len(fields) > 0 {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_transfer", "fields": fields})
		return
	}
	if errors.Is(err, errTransferNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": "transfer not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed_update_transfer"})
		return
	}
	if err := database.DB.First(&transfer, transfer.ID).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed_load_transfer"})
		return
	}
	c.JSON(http.StatusOK, transfer)
}

func (s *Server) deleteTransfer(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	id, ok := transferIDParam(c)
	if !ok {
		return
	}
	result := database.DB.Where("id = ? AND user_id = ?", id, userID).Delete(&models.Transfer{})
	if result.Error != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed_delete_transfer"})
		return
	}
	if result.RowsAffected == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "transfer not found"})
		return
	}
	c.Status(http.StatusNoContent)
}

// ---------------------------------------------------------------------------
// Balances

type transferFlow struct {
	In  float64
	Out float64
}

// loadTransferTotals is, for every account the user has moved money into or
// out of, the lifetime amounts in and out. Two grouped sums, so it runs the
// same on SQLite.
func loadTransferTotals(tx *gorm.DB, userID uint) (map[uint]transferFlow, error) {
	var rows []struct {
		AccountID uint
		Total     float64
	}
	flows := map[uint]transferFlow{}
	for _, side := range []string{"to_account_id", "from_account_id"} {
		rows = rows[:0]
		if err := tx.Model(&models.Transfer{}).
			Select(side+" AS account_id, COALESCE(SUM(amount), 0) AS total").
			Where("user_id = ?", userID).
			Group(side).
			Scan(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			flow := flows[row.AccountID]
			if side == "to_account_id" {
				flow.In += row.Total
			} else {
				flow.Out += row.Total
			}
			flows[row.AccountID] = flow
		}
	}
	return flows, nil
}

// transferNetFor is money transferred into a set of accounts less money
// transferred out of them, in paise. A transfer between two of them nets to
// nothing.
func transferNetFor(tx *gorm.DB, userID uint, accountIDs []uint) (models.Money, error) {
	if len(accountIDs) == 0 {
		return 0, nil
	}
	var totals struct {
		In  float64
		Out float64
	}
	if err := tx.Model(&models.Transfer{}).
		Select(`COALESCE(SUM(CASE WHEN to_account_id IN ? THEN amount ELSE 0 END), 0) AS "in",
			COALESCE(SUM(CASE WHEN from_account_id IN ? THEN amount ELSE 0 END), 0) AS "out"`, accountIDs, accountIDs).
		Where("user_id = ? AND (to_account_id IN ? OR from_account_id IN ?)", userID, accountIDs, accountIDs).
		Scan(&totals).Error; err != nil {
		return 0, err
	}
	return models.Money(math.Round((totals.In - totals.Out) * 100)), nil
}

// accountTransferCount is how many transfers touch an account; an account
// with any cannot be deleted, as one with entries cannot.
func accountTransferCount(tx *gorm.DB, userID, accountID uint) (int64, error) {
	var count int64
	err := tx.Model(&models.Transfer{}).
		Where("user_id = ? AND (from_account_id = ? OR to_account_id = ?)", userID, accountID, accountID).
		Count(&count).Error
	return count, err
}
