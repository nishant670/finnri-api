package http

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"finnri/internal/database"
	"finnri/internal/models"
)

// cardPaymentPurposeType marks both the bank-side debit of a card payment and
// anything else that settles a card rather than buying something.
//
// It exists because a card payment is not spending: the spending already
// happened, transaction by transaction, when the card was used. Counting the
// settlement again would double every rupee that passes through a credit
// card. insights.go excludes this purpose from income and expense totals for
// exactly that reason; per-account balances still count it, because the money
// really did leave the bank account.
const cardPaymentPurposeType = "card_payment"

// cardStatementResponse is a statement with everything a screen needs to
// render it without doing arithmetic — the same contract accountSummary sets.
type cardStatementResponse struct {
	models.CardStatement
	RemainingDue   models.Money                  `json:"remaining_due"`
	IsOverdue      bool                          `json:"is_overdue"`
	DaysToDue      int                           `json:"days_to_due"`
	Reconciliation statementReconciliation       `json:"reconciliation"`
	Payments       []models.CardStatementPayment `json:"payments"`
	// ImportedCount is how many transactions came from reading this
	// statement, so the delete prompt can offer to remove them.
	ImportedCount int64 `json:"imported_count"`
}

// --- routing helpers -------------------------------------------------------

// loadUserCard fetches an account and confirms it is a credit card belonging
// to the caller. Statements are meaningless on any other account type.
func loadUserCard(userID uint, accountID uint) (models.Account, error) {
	var account models.Account
	if err := database.DB.
		Where("id = ? AND user_id = ?", accountID, userID).
		First(&account).Error; err != nil {
		return account, err
	}
	if normalizeAccountType(account.Type) != "credit_card" {
		return account, gorm.ErrRecordNotFound
	}
	return account, nil
}

func parseIDParam(c *gin.Context, name string) (uint, bool) {
	id, err := strconv.ParseUint(c.Param(name), 10, 32)
	if err != nil || id == 0 {
		return 0, false
	}
	return uint(id), true
}

// --- handlers --------------------------------------------------------------

// listCardStatements is the account's billing history, newest first.
func (s *Server) listCardStatements(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	accountID, ok := parseIDParam(c, "id")
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	if _, err := loadUserCard(userID, accountID); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "card not found"})
		return
	}

	var statements []models.CardStatement
	if err := database.DB.
		Where("user_id = ? AND account_id = ?", userID, accountID).
		Order("statement_date DESC").
		Find(&statements).Error; err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_statements"}, "failed_list_statements", err)
		return
	}

	today := truncateDate(time.Now()).Format(apiDateLayout)
	responses := make([]cardStatementResponse, 0, len(statements))
	for index := range statements {
		// The history list does not reconcile every row: it is a read of many
		// statements and reconciling writes. Detail reconciles.
		responses = append(responses, cardStatementResponse{
			CardStatement: statements[index],
			RemainingDue:  remainingDue(statements[index]),
			IsOverdue:     statementIsOverdue(statements[index], today),
			DaysToDue:     daysBetween(today, statements[index].DueDate),
			Payments:      []models.CardStatementPayment{},
		})
	}
	c.JSON(http.StatusOK, responses)
}

// saveCardStatement creates or updates the bill for one statement date.
//
// Upsert rather than plain insert: (user, account, statement_date) is the
// natural key, so re-submitting the same month corrects it instead of
// creating a second bill. That is also what makes statement parsing safe to
// re-run later without producing duplicates.
func (s *Server) saveCardStatement(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	accountID, ok := parseIDParam(c, "id")
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	account, err := loadUserCard(userID, accountID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "card not found"})
		return
	}

	var input cardStatementInput
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
		return
	}
	if fields := input.validate(); len(fields) > 0 {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_statement", "fields": fields})
		return
	}

	statementDate, _ := parseStrictAPIDate(input.StatementDate)

	dueDate := input.DueDate
	if dueDate == "" {
		dueDate = dueDateFor(statementDate, effectiveDueDay(account, statementDate)).Format(apiDateLayout)
	}

	var statement models.CardStatement
	err = database.DB.
		Where("user_id = ? AND account_id = ? AND statement_date = ?", userID, accountID, input.StatementDate).
		First(&statement).Error
	created := err != nil
	if created {
		// The reminder job opened this cycle's draft on the card's usual day,
		// and the bank dated the bill a few days off it. That draft is this
		// bill: price it rather than leave a phantom unpaid one beside it.
		draft, draftErr := statementInSameCycle(userID, accountID, statementDate, true)
		if draftErr != nil {
			fail(c, http.StatusInternalServerError, gin.H{"error": "failed_save_statement"}, "failed_save_statement", draftErr)
			return
		}
		if draft.ID != 0 {
			statement = draft
		}
	}

	cycleStart, cycleEnd, err := cardStatementCycle(userID, accountID, statement.ID, statementDate, account.StatementDay)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_save_statement"}, "failed_save_statement", err)
		return
	}

	statement.UserID = userID
	statement.AccountID = accountID
	statement.StatementDate = input.StatementDate
	statement.CycleStart = cycleStart.Format(apiDateLayout)
	if input.CycleStart != "" {
		// The period the bank printed beats any window Finnri can derive.
		statement.CycleStart = input.CycleStart
	}
	statement.CycleEnd = cycleEnd.Format(apiDateLayout)
	statement.DueDate = dueDate
	statement.TotalDue = input.TotalDue
	statement.MinimumDue = input.MinimumDue
	statement.Currency = normalizedStatementCurrency(input.Currency)
	statement.Source = normalizedStatementSource(input.Source)
	statement.Notes = input.Notes

	// Submitting an amount is what turns a draft into a real bill. Everything
	// downstream — reconciliation, reminders, the limit calculation — keys off
	// a statement no longer being a draft.
	if statement.Status == "" || statement.Status == statementStatusDraft {
		statement.Status = statementStatusUnpaid
	}
	statement.Status = deriveStatementStatus(statement.Status, statement.TotalDue, statement.PaidAmount)

	if err := database.DB.Save(&statement).Error; err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_save_statement"}, "failed_save_statement", err)
		return
	}

	// The first bill a card ever receives is the only evidence we have of when
	// it bills. Remember it so future cycles and reminders are right without
	// asking again.
	if account.StatementDay == 0 {
		if err := database.DB.Model(&account).
			Update("statement_day", statementDate.Day()).Error; err != nil {
			// Not fatal: the statement is saved and correct either way.
			log.Printf("card statement: could not infer statement_day for account %d: %v", account.ID, err)
		}
	}
	retileNextStatement(account, statement.ID, statement.StatementDate)

	// The bill amount the "statement is out" prompt asked for is in (P49),
	// and a statement saved already paid needs no due reminder either.
	resolveNotifications(database.DB.
		Where("user_id = ? AND type = ? AND action_url = ?", account.UserID, "card_statement.statement_expected", fmt.Sprintf("/accounts/%d", account.ID)))
	if statement.Status == statementStatusPaid {
		resolveCardBillReminders(account.UserID, statement.ID)
	}

	respondWithSavedStatement(c, &statement, created, suggestStatementDay(account, statement))
}

// getCardStatement returns one statement, its payments, and a freshly
// computed reconciliation.
func (s *Server) getCardStatement(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	statementID, ok := parseIDParam(c, "id")
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}

	var statement models.CardStatement
	if err := database.DB.
		Where("id = ? AND user_id = ?", statementID, userID).
		First(&statement).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "statement not found"})
		return
	}

	respondWithStatement(c, &statement, false)
}

// deleteCardStatement removes a bill and everything that exists only because
// of it: the bucket entry, its payments and the bank entries they wrote, and
// its reminders. EMI instalments it covered go back to being owed. The card's
// next statement is re-tiled, because its cycle may have started from this one.
//
// Transactions in the cycle are the user's own record and stay. Rows this
// statement imported stay too, unless `remove_imported=true`: after a bad read
// those rows are exactly what the user wants gone.
func (s *Server) deleteCardStatement(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	statementID, ok := parseIDParam(c, "id")
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}

	var statement models.CardStatement
	if err := database.DB.
		Where("id = ? AND user_id = ?", statementID, userID).
		First(&statement).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "statement not found"})
		return
	}
	account, err := loadUserCard(userID, statement.AccountID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "card not found"})
		return
	}
	removeImported := c.Query("remove_imported") == "true"

	removed := int64(0)
	removedAttachments := []string{}
	err = database.DB.Transaction(func(tx *gorm.DB) error {
		// A paid bill released the limit its EMI instalments held, the ones
		// billed before it existed and so never linked to it included.
		released := tx.Model(&models.CardEMIInstallment{}).
			Where("user_id = ? AND account_id = ? AND status = ?", userID, statement.AccountID, emiInstallmentPaid)
		if statement.Status == statementStatusPaid {
			released = released.Where("statement_id = ? OR (statement_id IS NULL AND due_date BETWEEN ? AND ?)",
				statement.ID, statement.CycleStart, statement.CycleEnd)
		} else {
			released = released.Where("statement_id = ?", statement.ID)
		}
		if err := released.Update("status", emiInstallmentBilled).Error; err != nil {
			return err
		}
		if err := tx.Model(&models.CardEMIInstallment{}).
			Where("user_id = ? AND statement_id = ?", userID, statement.ID).
			Update("statement_id", nil).Error; err != nil {
			return err
		}
		var payments []models.CardStatementPayment
		if err := tx.Where("statement_id = ? AND user_id = ?", statement.ID, userID).Find(&payments).Error; err != nil {
			return err
		}
		if err := tx.Where("statement_id = ? AND user_id = ?", statement.ID, userID).
			Delete(&models.CardStatementPayment{}).Error; err != nil {
			return err
		}
		for _, payment := range payments {
			if payment.BankEntryID == nil {
				continue
			}
			removedAttachments = append(removedAttachments, entryFiles(tx, userID, *payment.BankEntryID)...)
			if err := tx.Where("id = ? AND user_id = ?", *payment.BankEntryID, userID).
				Delete(&models.Entry{}).Error; err != nil {
				return err
			}
		}
		// While the reminder rows still say which notifications are this bill's.
		resolveCardBillRemindersIn(tx, userID, statement.ID)
		if err := tx.Where("statement_id = ? AND user_id = ?", statement.ID, userID).
			Delete(&models.CardStatementReminder{}).Error; err != nil {
			return err
		}
		if removeImported {
			var imported []models.Entry
			if err := tx.Where("user_id = ? AND source = ? AND idempotency_key LIKE ?",
				userID, models.EntrySourceStatement, statementImportKeyPrefix(statement.ID)+"%").
				Find(&imported).Error; err != nil {
				return err
			}
			for _, entry := range imported {
				removedAttachments = append(removedAttachments, entryFiles(tx, userID, entry.ID)...)
				if err := deleteEntryDependents(tx, userID, entry.ID); err != nil {
					return err
				}
				result := tx.Where("id = ? AND user_id = ?", entry.ID, userID).Delete(&models.Entry{})
				if result.Error != nil {
					return result.Error
				}
				removed += result.RowsAffected
			}
		}
		bucket := statement.UnitemizedEntryID
		if bucket != nil {
			if err := tx.Model(&statement).Update("unitemized_entry_id", nil).Error; err != nil {
				return err
			}
		}
		if err := tx.Delete(&statement).Error; err != nil {
			return err
		}
		if bucket != nil {
			removedAttachments = append(removedAttachments, entryFiles(tx, userID, *bucket)...)
			return tx.Where("id = ? AND user_id = ?", *bucket, userID).Delete(&models.Entry{}).Error
		}
		return nil
	})
	if err != nil {
		log.Printf("card statement: could not delete statement %d: %v", statement.ID, err)
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_delete_statement"}, "failed_delete_statement", err)
		return
	}

	// Removed only if no other record still names them.
	deleteLocalUploadFiles(removedAttachments)
	retileNextStatement(account, statement.ID, statement.StatementDate)
	c.JSON(http.StatusOK, gin.H{"deleted": true, "removed_transactions": removed})
}

// countStatementImports is how many transactions a statement's import created.
func countStatementImports(db *gorm.DB, userID, statementID uint) (int64, error) {
	var count int64
	err := db.Model(&models.Entry{}).
		Where("user_id = ? AND source = ? AND idempotency_key LIKE ?",
			userID, models.EntrySourceStatement, statementImportKeyPrefix(statementID)+"%").
		Count(&count).Error
	return count, err
}

// recordCardStatementPayment logs a payment the user made in their bank's
// app. Partial payments are simply repeated calls.
func (s *Server) recordCardStatementPayment(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	statementID, ok := parseIDParam(c, "id")
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}

	var statement models.CardStatement
	if err := database.DB.
		Where("id = ? AND user_id = ?", statementID, userID).
		First(&statement).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "statement not found"})
		return
	}
	if statement.Status == statementStatusDraft {
		c.JSON(http.StatusConflict, gin.H{"error": "statement_amount_missing"})
		return
	}

	var input cardStatementPaymentInput
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
		return
	}
	if fields := input.validate(); len(fields) > 0 {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_payment", "fields": fields})
		return
	}

	key, ok := moneyWriteKey(c, "invalid_payment")
	if !ok {
		return
	}
	const operation = "card_statement_payment"
	replayed := false
	var response cardStatementResponse
	var files []string
	err := database.DB.Transaction(func(tx *gorm.DB) error {
		if err := lockCardPaymentStatement(tx, statementID, userID, &statement); err != nil {
			return err
		}
		if statement.Status == statementStatusDraft {
			return errPaymentStatementDraft
		}
		request := struct {
			StatementID uint
			Input       cardStatementPaymentInput
		}{statementID, input}
		previousID, err := claimMoneyWrite(tx, userID, operation, key, request)
		if err != nil {
			return err
		}
		if previousID != 0 {
			var previous models.CardStatementPayment
			err := tx.Where("id = ? AND user_id = ? AND statement_id = ?", previousID, userID, statementID).
				First(&previous).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return errMoneyKeyDeleted
			}
			replayed = true
			if err != nil {
				return err
			}
		} else {
			payment, err := createCardStatementPayment(tx, &statement, input)
			if err != nil {
				return err
			}
			if err := recordMoneyWriteResult(tx, userID, operation, key, payment.ID); err != nil {
				return err
			}
		}
		response, err = buildStatementResponseOn(tx, &statement, &files)
		return err
	})
	if err != nil {
		switch {
		case respondMoneyKeyError(c, err), respondStatementResponseError(c, err):
		case errors.Is(err, errPaymentStatementMissing):
			c.JSON(http.StatusNotFound, gin.H{"error": "statement not found"})
		case errors.Is(err, errPaymentStatementDraft):
			c.JSON(http.StatusConflict, gin.H{"error": "statement_amount_missing"})
		case errors.Is(err, errPaymentSourceMissing), errors.Is(err, errPaymentSourceSameCard):
			c.JSON(http.StatusUnprocessableEntity, gin.H{
				"error": "invalid_payment", "fields": gin.H{"from_account_id": err.Error()},
			})
		default:
			fail(c, http.StatusInternalServerError, gin.H{"error": "failed_record_payment"}, "failed_record_payment", err)
		}
		return
	}
	// Paid in full: its due and overdue reminders are done (P49).
	if !replayed && statement.Status == statementStatusPaid {
		resolveCardBillReminders(statement.UserID, statement.ID)
	}
	deleteLocalUploadFiles(files)
	c.JSON(moneyWriteStatus(c, replayed), response)
}

var (
	errPaymentStatementMissing = errors.New("statement not found")
	errPaymentStatementDraft   = errors.New("statement_amount_missing")
	errPaymentSourceMissing    = errors.New("account not found")
	errPaymentSourceSameCard   = errors.New("cannot be the card being paid")
	errCardPaymentMissing      = errors.New("payment not found")
)

func lockCardPaymentStatement(tx *gorm.DB, statementID, userID uint, statement *models.CardStatement) error {
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("id = ? AND user_id = ?", statementID, userID).First(statement).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return errPaymentStatementMissing
	}
	return err
}

func createCardStatementPayment(tx *gorm.DB, statement *models.CardStatement, input cardStatementPaymentInput) (models.CardStatementPayment, error) {
	paidOn := input.PaidOn
	if paidOn == "" {
		paidOn = truncateDate(time.Now()).Format(apiDateLayout)
	}
	if input.FromAccountID != nil && *input.FromAccountID == statement.AccountID {
		return models.CardStatementPayment{}, errPaymentSourceSameCard
	}

	payment := models.CardStatementPayment{
		UserID:        statement.UserID,
		StatementID:   statement.ID,
		AccountID:     statement.AccountID,
		FromAccountID: input.FromAccountID,
		Amount:        input.Amount,
		PaidOn:        paidOn,
		Method:        input.Method,
		Note:          input.Note,
	}

	// Only write a bank debit when the user says where the money came from.
	if input.FromAccountID != nil {
		var source models.Account
		if err := tx.Where("id = ? AND user_id = ?", *input.FromAccountID, statement.UserID).
			First(&source).Error; err != nil {
			return models.CardStatementPayment{}, errPaymentSourceMissing
		}
		entry := newCardPaymentEntry(statement.UserID, input.FromAccountID, accountTypeMode(source.Type), input.Amount, statement.Currency, paidOn, input.Note)
		if err := tx.Create(&entry).Error; err != nil {
			return models.CardStatementPayment{}, err
		}
		payment.BankEntryID = &entry.ID
	}
	if err := tx.Create(&payment).Error; err != nil {
		return models.CardStatementPayment{}, err
	}
	return payment, refreshStatementPaidAmountOn(tx, statement)
}

// newCardPaymentEntry is the money leaving the account a card bill was paid
// from. It is filed as a card payment, never as spending: the card's own
// spends are already in the ledger one by one, and counting the bill that
// sums them would count them twice. Every spending rollup leaves it out (see
// notCardPaymentClause); it is there so that account's balance stays right.
func newCardPaymentEntry(userID uint, fromAccountID *uint, mode string, amount models.Money, currency, paidOn, note string) models.Entry {
	return models.Entry{
		Title:       "Credit card payment",
		Type:        "expense",
		Amount:      amount,
		Currency:    currency,
		Source:      "manual",
		Category:    defaultCategory,
		Tag:         unitemizedTag,
		PurposeType: cardPaymentPurposeType,
		Notes:       note,
		Date:        paidOn,
		Mode:        mode,
		AccountID:   fromAccountID,
		UserID:      userID,
	}
}

// deleteCardStatementPayment reverses a logged payment, including the bank
// entry it created.
func (s *Server) deleteCardStatementPayment(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	statementID, ok := parseIDParam(c, "id")
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	paymentID, ok := parseIDParam(c, "paymentId")
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}

	var statement models.CardStatement
	var files []string
	var response cardStatementResponse
	if err := database.DB.Transaction(func(tx *gorm.DB) error {
		if err := lockCardPaymentStatement(tx, statementID, userID, &statement); err != nil {
			return err
		}
		var payment models.CardStatementPayment
		err := tx.Where("id = ? AND user_id = ? AND statement_id = ?", paymentID, userID, statementID).
			First(&payment).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return errCardPaymentMissing
		}
		if err != nil {
			return err
		}
		if err := tx.Delete(&payment).Error; err != nil {
			return err
		}
		if payment.BankEntryID != nil {
			files = entryFiles(tx, userID, *payment.BankEntryID)
			if err := tx.Where("id = ? AND user_id = ?", *payment.BankEntryID, userID).
				Delete(&models.Entry{}).Error; err != nil {
				return err
			}
		}
		if err := refreshStatementPaidAmountOn(tx, &statement); err != nil {
			return err
		}
		response, err = buildStatementResponseOn(tx, &statement, &files)
		return err
	}); err != nil {
		if errors.Is(err, errPaymentStatementMissing) || errors.Is(err, errCardPaymentMissing) {
			c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
			return
		}
		if !respondStatementResponseError(c, err) {
			fail(c, http.StatusInternalServerError, gin.H{"error": "failed_delete_payment"}, "failed_delete_payment", err)
		}
		return
	}

	deleteLocalUploadFiles(files)
	c.JSON(http.StatusOK, response)
}

func (s *Server) listUpcomingStatements(c *gin.Context) {
	userID := c.MustGet("userID").(uint)

	var statements []models.CardStatement
	if err := database.DB.
		Where("user_id = ? AND status IN ?", userID,
			[]string{statementStatusUnpaid, statementStatusPartial}).
		Order("due_date ASC").
		Find(&statements).Error; err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_statements"}, "failed_list_statements", err)
		return
	}

	today := truncateDate(time.Now()).Format(apiDateLayout)
	responses := make([]cardStatementResponse, 0, len(statements))
	for index := range statements {
		responses = append(responses, cardStatementResponse{
			CardStatement: statements[index],
			RemainingDue:  remainingDue(statements[index]),
			IsOverdue:     statementIsOverdue(statements[index], today),
			DaysToDue:     daysBetween(today, statements[index].DueDate),
			Payments:      []models.CardStatementPayment{},
		})
	}
	c.JSON(http.StatusOK, responses)
}

// --- shared plumbing -------------------------------------------------------

// refreshStatementPaidAmount recomputes the cached paid total from the
// payment rows and re-derives status from it. The rows are the record; this
// keeps the cache from ever disagreeing with them.
func refreshStatementPaidAmount(statement *models.CardStatement) error {
	return refreshStatementPaidAmountOn(database.DB, statement)
}

func refreshStatementPaidAmountOn(db *gorm.DB, statement *models.CardStatement) error {
	var total models.Money
	if err := db.Model(&models.CardStatementPayment{}).
		Select("COALESCE(SUM(amount), 0)").
		Where("statement_id = ? AND user_id = ?", statement.ID, statement.UserID).
		Scan(&total).Error; err != nil {
		return err
	}

	statement.PaidAmount = total
	statement.Status = deriveStatementStatus(statement.Status, statement.TotalDue, total)

	if err := db.Model(statement).
		Updates(map[string]any{
			"paid_amount": statement.PaidAmount,
			"status":      statement.Status,
		}).Error; err != nil {
		return err
	}

	// Settling a bill releases the principal of every EMI instalment it
	// covered, which is the moment that headroom comes back on the card.
	// Removing a payment puts it back, so a deleted payment cannot leave the
	// limit permanently freed for instalments that are owed again.
	if statement.Status == statementStatusPaid {
		return releaseEMIPrincipalForStatement(db, statement)
	}
	return reblockEMIPrincipalForStatement(db, statement)
}

// respondWithStatement reconciles, loads payments and writes the response.
func respondWithStatement(c *gin.Context, statement *models.CardStatement, created bool) {
	response, ok := buildStatementResponse(c, statement)
	if !ok {
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	c.JSON(status, response)
}

// buildStatementResponse reconciles and loads payments. On failure it has
// already written the error and returns false.
func buildStatementResponse(c *gin.Context, statement *models.CardStatement) (cardStatementResponse, bool) {
	var files []string
	response, err := buildStatementResponseOn(database.DB, statement, &files)
	if err != nil {
		respondStatementResponseError(c, err)
		return cardStatementResponse{}, false
	}
	deleteLocalUploadFiles(files)
	return response, true
}

type statementResponseError struct {
	code string
	err  error
}

func (e statementResponseError) Error() string { return e.code }
func (e statementResponseError) Unwrap() error { return e.err }

func respondStatementResponseError(c *gin.Context, err error) bool {
	var responseErr statementResponseError
	if !errors.As(err, &responseErr) {
		return false
	}
	fail(c, http.StatusInternalServerError, gin.H{"error": responseErr.code}, responseErr.code, responseErr.err)
	return true
}

func buildStatementResponseOn(db *gorm.DB, statement *models.CardStatement, files *[]string) (cardStatementResponse, error) {
	reconciliation, err := reconcileStatementOn(db, statement, files)
	if err != nil {
		return cardStatementResponse{}, statementResponseError{"failed_reconcile_statement", err}
	}

	var payments []models.CardStatementPayment
	if err := db.
		Where("statement_id = ? AND user_id = ?", statement.ID, statement.UserID).
		Order("paid_on DESC, id DESC").
		Find(&payments).Error; err != nil {
		return cardStatementResponse{}, statementResponseError{"failed_load_payments", err}
	}
	if payments == nil {
		payments = []models.CardStatementPayment{}
	}

	imported, err := countStatementImports(db, statement.UserID, statement.ID)
	if err != nil {
		return cardStatementResponse{}, statementResponseError{"failed_load_statement", err}
	}

	today := truncateDate(time.Now()).Format(apiDateLayout)
	return cardStatementResponse{
		ImportedCount:  imported,
		CardStatement:  *statement,
		RemainingDue:   remainingDue(*statement),
		IsOverdue:      statementIsOverdue(*statement, today),
		DaysToDue:      daysBetween(today, statement.DueDate),
		Reconciliation: reconciliation,
		Payments:       payments,
	}, nil
}

// effectiveDueDay falls back to the statement day when the card has no due
// day set, which at least keeps the derived date inside the right month.
func effectiveDueDay(account models.Account, statementDate time.Time) int {
	if account.DueDay >= 1 && account.DueDay <= 31 {
		return account.DueDay
	}
	return effectiveStatementDay(account.StatementDay, statementDate)
}

// daysBetween counts whole days from `from` to `to`. Negative once the later
// date is in the past, which is what lets a screen say "3 days ago".
func daysBetween(from, to string) int {
	start, err := parseAPIDate(from)
	if err != nil {
		return 0
	}
	end, err := parseAPIDate(to)
	if err != nil {
		return 0
	}
	return int(end.Sub(start).Hours() / 24)
}
