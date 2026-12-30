package http

import (
	"context"
	"errors"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"finnri/internal/ai"
	"finnri/internal/billing"
	"finnri/internal/database"
	"finnri/internal/models"
)

// emiLetterReadResponse is a letter, and what Finnri already has that it is
// about.
type emiLetterReadResponse struct {
	emiLetterReading
	// The user's card with these last four digits.
	AccountID *uint `json:"account_id"`
	// A purchase already logged on that card for this amount. The EMI replaces
	// it, or the money would count twice.
	SourceEntry *emiLetterEntry `json:"source_entry"`
	// An EMI already in Finnri that this letter looks to be about.
	ExistingPlan *emiLetterPlan `json:"existing_plan"`

	CreditsCharged        *int `json:"credits_charged,omitempty"`
	CreditsRemainingToday *int `json:"credits_remaining_today,omitempty"`
	CreditsRemainingTotal *int `json:"credits_remaining_total,omitempty"`
}

type emiLetterEntry struct {
	ID       uint         `json:"id"`
	Title    string       `json:"title"`
	Merchant string       `json:"merchant"`
	Category string       `json:"category"`
	Date     string       `json:"date"`
	Amount   models.Money `json:"amount"`
}

type emiLetterPlan struct {
	ID        uint         `json:"id"`
	AccountID uint         `json:"account_id"`
	Title     string       `json:"title"`
	Principal models.Money `json:"principal"`
	HasLetter bool         `json:"has_letter"`
}

// readEMILetter reads a bank's EMI letter, PDF or screenshots, and says what
// plan it describes. It saves nothing, and a file that turns out not to be
// about an EMI costs nothing.
func (s *Server) readEMILetter(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	if s.rejectIfAIParseDisabled(c) || s.rejectIfProviderCircuitOpen(c) {
		return
	}
	reader, ok := s.parser.(ai.EMILetterReader)
	action, err := ai.DefaultActionRegistry().RequireImplemented(ai.ActionEMILetterRead)
	if !ok || err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "emi_letter_reader_unavailable"})
		return
	}
	if _, err := c.MultipartForm(); err != nil {
		if requestBodyTooLarge(err) {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "request_body_too_large"})
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": "file_required"})
		return
	}

	var text string
	var images []ai.StatementImage
	if _, fileErr := c.FormFile("file"); fileErr == nil {
		if text, ok = readEMILetterPDF(c); !ok {
			return
		}
	} else if images, ok = readStatementScreenshotForm(c, action.InputLimits.MaxFileBytes); !ok {
		return
	}
	defer func() {
		for index := range images {
			clear(images[index].Data)
			images[index].Data = nil
		}
	}()

	subject, ok := parseCreditSubject(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid_credit_subject"})
		return
	}
	if s.rejectIfAIAbuseBlocked(c, subject) || s.rejectIfAIFailureCooldown(c, subject) {
		return
	}
	creditService := billing.NewCreditService(database.DB)
	usageEvent, allowance, err := creditService.ReserveCredits(subject, action.Code, parseIdempotencyHeader(c))
	if err != nil {
		writeCreditReservationError(c, allowance, err)
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), aiReadBudget(s.cfg.ReqTimeoutSec))
	defer cancel()
	today := s.statementToday().Format(apiDateLayout)
	var raw []byte
	var usage ai.Usage
	if len(images) > 0 {
		raw, usage, err = reader.ReadEMILetterImages(ctx, images, today)
	} else {
		raw, usage, err = reader.ReadEMILetterText(ctx, text, today)
	}
	if err != nil {
		s.recordAIProviderFailure()
		log.Printf("emi letter read failed: %v", err)
		_, _ = creditService.FinalizeUsage(usageEvent.ID, billing.ProviderUsage{
			Status: billing.UsageStatusFailedAfterProvider, ErrorCode: "emi_letter_read_failed", FinalCredits: statementReadNoCharge(),
		})
		c.JSON(http.StatusBadGateway, gin.H{"error": "emi_letter_read_failed"})
		return
	}

	responseBytes := len(raw)
	facts, decodeErr := decodeEMILetter(raw)
	reading, found := interpretEMILetter(facts, text)
	if decodeErr != nil || !found {
		_, _ = creditService.FinalizeUsage(usageEvent.ID, withStatementTokens(billing.ProviderUsage{
			Status: billing.UsageStatusFailedAfterProvider, ErrorCode: "not_an_emi_letter", FinalCredits: statementReadNoCharge(), ResponseBytes: &responseBytes,
		}, usage, s.cfg.OpenAILlmModel))
		c.JSON(http.StatusUnprocessableEntity, gin.H{
			"error":   "not_an_emi_letter",
			"message": "Finnri couldn't find an EMI in this file. Try the letter or screen that shows the amount and the months.",
		})
		return
	}

	response := emiLetterReadResponse{emiLetterReading: reading}
	if err := response.match(userID); err != nil {
		_, _ = creditService.FinalizeUsage(usageEvent.ID, withStatementTokens(billing.ProviderUsage{
			Status: billing.UsageStatusFailedAfterProvider, ErrorCode: "emi_letter_match_failed", FinalCredits: statementReadNoCharge(), ResponseBytes: &responseBytes,
		}, usage, s.cfg.OpenAILlmModel))
		fail(c, http.StatusInternalServerError, gin.H{"error": "emi_letter_match_failed"}, "emi_letter_match_failed", err)
		return
	}
	credits, err := s.finalizeParseSuccess(creditService, usageEvent.ID, subject, action.Code, len(text), responseBytes, 0, usage)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "credit_finalization_failed"}, "credit_finalization_failed", err)
		return
	}
	var diff statementDiff
	setStatementDiffCredits(&diff, credits)
	response.CreditsCharged = diff.CreditsCharged
	response.CreditsRemainingToday = diff.CreditsRemainingToday
	response.CreditsRemainingTotal = diff.CreditsRemainingTotal
	c.JSON(http.StatusOK, response)
}

// readEMILetterPDF is the letter's text, with card numbers masked and the
// password used once and dropped, exactly as a statement's is.
func readEMILetterPDF(c *gin.Context) (string, bool) {
	file, _ := c.FormFile("file")
	opened, err := file.Open()
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "file_unreadable"})
		return "", false
	}
	defer opened.Close()
	data, err := readUploadedPDF(opened)
	if err != nil {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_statement_pdf"})
		return "", false
	}
	text, err := extractStatementText(data, c.PostForm("password"))
	switch {
	case errors.Is(err, errStatementPasswordRequired):
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "statement_password_required"})
		return "", false
	case errors.Is(err, errStatementPasswordWrong):
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "statement_password_incorrect"})
		return "", false
	case err != nil || strings.TrimSpace(text) == "":
		// A scan has no text of its own; its screenshots can still be read.
		c.JSON(http.StatusUnprocessableEntity, gin.H{
			"error":   "statement_unreadable",
			"message": "This PDF has no text to read. Add screenshots of it instead.",
		})
		return "", false
	}
	return text, true
}

// match finds the card, the EMI and the purchase a letter is about.
func (response *emiLetterReadResponse) match(userID uint) error {
	var cards []models.Account
	if err := database.DB.Where("user_id = ?", userID).Find(&cards).Error; err != nil {
		return err
	}
	cards = slices.DeleteFunc(cards, func(card models.Account) bool {
		return normalizeAccountType(card.Type) != "credit_card"
	})
	if response.CardLast4 != "" {
		var matching []models.Account
		for _, card := range cards {
			if card.Last4 == response.CardLast4 {
				matching = append(matching, card)
			}
		}
		if len(matching) == 1 {
			response.AccountID = &matching[0].ID
		}
	}

	if response.Principal > 0 && response.TenureMonths > 0 {
		var plans []models.CardEMIPlan
		query := database.DB.Where("user_id = ? AND status = ? AND tenure_months = ?", userID, emiPlanActive, response.TenureMonths)
		if response.AccountID != nil {
			query = query.Where("account_id = ?", *response.AccountID)
		}
		if err := query.Order("id DESC").Find(&plans).Error; err != nil {
			return err
		}
		// Typed by hand, the amount is often the price in round figures.
		best := response.Principal / 50
		for _, plan := range plans {
			if off := absMoney(plan.Principal - response.Principal); off <= best &&
				(response.ExistingPlan == nil || off < best) {
				best = off
				response.ExistingPlan = &emiLetterPlan{
					ID: plan.ID, AccountID: plan.AccountID, Title: plan.Title,
					Principal: plan.Principal, HasLetter: len(plan.LetterFiles) > 0,
				}
			}
		}
	}

	if response.AccountID != nil && response.Principal > 0 && response.ExistingPlan == nil {
		query := database.DB.Where("user_id = ? AND account_id = ? AND type = ? AND amount = ? AND tag <> ?",
			userID, *response.AccountID, "expense", response.Principal, emiInstallmentTag)
		if first, err := parseStrictAPIDate(response.FirstInstallment); err == nil {
			query = query.Where("date BETWEEN ? AND ?",
				first.AddDate(0, 0, -120).Format(apiDateLayout), first.Format(apiDateLayout))
		}
		var entries []models.Entry
		if err := query.Order("date DESC, id DESC").Limit(1).Find(&entries).Error; err != nil {
			return err
		}
		if len(entries) > 0 {
			entry := entries[0]
			response.SourceEntry = &emiLetterEntry{
				ID: entry.ID, Title: entry.Title, Merchant: entry.Merchant,
				Category: entry.Category, Date: dateOnly(entry.Date), Amount: entry.Amount,
			}
		}
	}
	return nil
}

// planWithLetter is the plan these files already belong to, so a save sent
// again because its answer was lost does not make a second EMI.
func planWithLetter(userID, accountID uint, files []string) (uint, error) {
	if len(files) == 0 {
		return 0, nil
	}
	var plans []models.CardEMIPlan
	if err := database.DB.Select("id", "letter_files").
		Where("user_id = ? AND account_id = ?", userID, accountID).Find(&plans).Error; err != nil {
		return 0, err
	}
	for _, plan := range plans {
		if slices.Contains(plan.LetterFiles, files[0]) {
			return plan.ID, nil
		}
	}
	return 0, nil
}

// emiPlanLetterInput puts a letter on a plan that is already there.
type emiPlanLetterInput struct {
	emiLetterTerms
	// Also bring the months the card has not billed yet in line with the
	// letter. False only keeps the file.
	UpdateMonths     bool         `json:"update_months"`
	Principal        models.Money `json:"principal"`
	AnnualRatePct    float64      `json:"annual_rate_pct"`
	FirstInstallment string       `json:"first_installment"`
}

var errEMILetterMismatch = errors.New("emi_letter_mismatch")

// addEMIPlanLetter keeps the bank's letter with an EMI added by hand and, when
// asked, corrects its months. Months the card has billed stay as they are:
// their entries, and what a friend owes for them, are already real.
func (s *Server) addEMIPlanLetter(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	planID, ok := parseIDParam(c, "id")
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	plan, err := loadEMIPlanWithInstallments(userID, planID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "emi plan not found"})
		return
	}
	var input emiPlanLetterInput
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
		return
	}
	fields := map[string]string{}
	if input.UpdateMonths {
		if !input.Principal.IsPositive() {
			fields["principal"] = "must be positive"
		}
		if input.AnnualRatePct < 0 || input.AnnualRatePct > maxEMIAnnualRatePercent {
			fields["annual_rate_pct"] = "must be between 0 and 100"
		}
		if _, err := parseStrictAPIDate(input.FirstInstallment); err != nil && len(input.Schedule) == 0 {
			fields["first_installment"] = "must be a YYYY-MM-DD date"
		}
		input.emiLetterTerms.validate(plan.TenureMonths, input.Principal, fields)
	} else {
		input.emiLetterTerms = emiLetterTerms{LetterFiles: input.LetterFiles}
		input.emiLetterTerms.validate(plan.TenureMonths, plan.Principal, fields)
		if len(input.LetterFiles) == 0 {
			fields["letter_files"] = "is required"
		}
	}
	if len(fields) > 0 {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_emi_plan", "fields": fields})
		return
	}
	if !ensureAttachable(c, userID, "invalid_emi_plan", "letter_files", input.LetterFiles...) {
		return
	}

	replaced := append([]string(nil), plan.LetterFiles...)
	var payer *models.EMIPlanPayer
	var before, after []models.EMIPayerDue
	var monthlyBefore models.Money
	err = database.DB.Transaction(func(tx *gorm.DB) error {
		changes := map[string]any{}
		if len(input.LetterFiles) > 0 {
			changes["letter_files"] = input.LetterFiles
		}
		if input.UpdateMonths {
			oldMonthly := plan.MonthlyAmount
			if err := applyEMILetterMonths(tx, &plan, input, changes); err != nil {
				return err
			}
			if payer, err = loadEMIPayerForPlan(tx, plan.ID); err != nil {
				return err
			}
			if payer != nil && !emiPayerBuildsDues(payer.Status) {
				payer = nil
			}
			if payer != nil {
				monthlyBefore = payer.MonthlyAmount
				if payer.Status == models.EMIPayerAccepted {
					if before, err = loadUnbilledEMIPayerDues(tx, payer.ID); err != nil {
						return err
					}
				}
				// A friend who was paying the whole EMI still does. One paying
				// an amount somebody chose keeps that amount.
				if payer.FollowCard || payer.MonthlyAmount == oldMonthly {
					payer.FollowCard, payer.MonthlyAmount = true, plan.MonthlyAmount
					if input.FeeWithGST > 0 {
						payer.FirstMonthExtra = 0 // the letter's first month has the fee
					}
					if err := tx.Model(&models.EMIPlanPayer{}).Where("id = ?", payer.ID).
						Updates(map[string]any{
							"follow_card": true, "monthly_amount": payer.MonthlyAmount,
							"first_month_extra": payer.FirstMonthExtra,
						}).Error; err != nil {
						return err
					}
				}
				if err := syncEMIPayerDues(tx, plan, *payer, false); err != nil {
					return err
				}
				if before != nil {
					if after, err = loadUnbilledEMIPayerDues(tx, payer.ID); err != nil {
						return err
					}
				}
			}
		}
		if len(changes) == 0 {
			return nil
		}
		return tx.Model(&models.CardEMIPlan{}).Where("id = ?", plan.ID).Updates(changes).Error
	})
	if errors.Is(err, errEMILetterMismatch) {
		c.JSON(http.StatusConflict, gin.H{
			"error":   errEMILetterMismatch.Error(),
			"message": "This letter doesn't fit this EMI. Check the number of months, or add it as a new EMI.",
		})
		return
	}
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_save_emi_letter"}, "failed_save_emi_letter", err)
		return
	}
	if len(input.LetterFiles) > 0 {
		deleteLocalUploadFiles(slices.DeleteFunc(replaced, func(value string) bool {
			return slices.Contains(input.LetterFiles, value)
		}))
	}
	if payer != nil {
		if change, changed := emiTermsChange(before, after); changed {
			change.monthlyBefore, change.monthlyAfter = monthlyBefore, payer.MonthlyAmount
			notifyEMIPayerTermsChanged(database.DB, *payer, plan, change, time.Now())
		}
	}
	if _, err := syncCardEMIInstallments(userID, time.Now()); err != nil {
		log.Printf("card emi: could not bill due instalments for user %d: %v", userID, err)
	}
	s.respondWithEMIPlan(c, userID, plan.ID, http.StatusOK)
}

// applyEMILetterMonths rewrites the months not billed yet from the letter, and
// adds the plan's own new figures to changes. plan comes back as it will stand.
func applyEMILetterMonths(tx *gorm.DB, plan *models.CardEMIPlan, input emiPlanLetterInput, changes map[string]any) error {
	// Locked, so the billing sweep cannot bill a month while it is rewritten.
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("plan_id = ?", plan.ID).
		Order("seq ASC").Find(&plan.Installments).Error; err != nil {
		return err
	}
	first := input.FirstInstallment
	if len(input.Schedule) > 0 {
		first = input.Schedule[0].Date
	}
	calculation := buildEMICalculation(emiCalculationInput{
		PrincipalAmount: input.Principal, AnnualInterestRatePercent: input.AnnualRatePct,
		TenureMonths: plan.TenureMonths, Currency: "INR",
	})
	shape := *plan
	shape.FirstInstallment = first
	letter := input.emiLetterTerms.installments(shape, calculation.Schedule)
	if plan.Status != emiPlanActive || len(letter) != len(plan.Installments) {
		return errEMILetterMismatch
	}

	totalInterest := models.Money(0)
	for index := range plan.Installments {
		current, wanted := &plan.Installments[index], letter[index]
		if current.Status == emiInstallmentScheduled {
			current.DueDate, current.Amount = wanted.DueDate, wanted.Amount
			current.PrincipalPart, current.InterestPart, current.ChargesPart = wanted.PrincipalPart, wanted.InterestPart, wanted.ChargesPart
			if err := tx.Model(&models.CardEMIInstallment{}).Where("id = ?", current.ID).
				Updates(map[string]any{
					"due_date": current.DueDate, "amount": current.Amount, "principal_part": current.PrincipalPart,
					"interest_part": current.InterestPart, "charges_part": current.ChargesPart,
				}).Error; err != nil {
				return err
			}
		}
		totalInterest += current.InterestPart
	}
	plan.Principal, plan.AnnualRatePct, plan.TotalInterest = input.Principal, input.AnnualRatePct, totalInterest
	plan.MonthlyAmount = calculation.MonthlyEMI
	if input.EMIAmount != nil {
		plan.MonthlyAmount = *input.EMIAmount
	}
	changes["principal"], changes["annual_rate_pct"] = plan.Principal, plan.AnnualRatePct
	changes["total_interest"], changes["monthly_amount"] = plan.TotalInterest, plan.MonthlyAmount
	// The first month keeps its date once it has been billed.
	if plan.Installments[0].Status == emiInstallmentScheduled {
		plan.FirstInstallment = first
		changes["first_installment"] = first
	}
	return nil
}
