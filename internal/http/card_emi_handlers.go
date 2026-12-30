package http

import (
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"finnri/internal/database"
	"finnri/internal/models"
)

// cardEMIPlanInput is what the bank quotes the user, plus what they were
// buying. Everything else — the schedule, the interest total, the per-month
// principal split — is derived by emi.go.
type cardEMIPlanInput struct {
	Title            string       `json:"title"`
	Merchant         string       `json:"merchant"`
	Category         string       `json:"category"`
	Principal        models.Money `json:"principal"`
	AnnualRatePct    float64      `json:"annual_rate_pct"`
	TenureMonths     int          `json:"tenure_months"`
	PurchasedOn      string       `json:"purchased_on"`
	FirstInstallment string       `json:"first_installment"`
	Notes            string       `json:"notes"`

	// SourceEntryID converts a purchase the user already logged. That entry is
	// removed, because a card bills instalments rather than the purchase —
	// see convertSourceEntry.
	SourceEntryID *uint `json:"source_entry_id"`

	emiLetterTerms
}

func (input cardEMIPlanInput) validate() map[string]string {
	fields := map[string]string{}

	if strings.TrimSpace(input.Title) == "" {
		fields["title"] = "is required"
	}
	if !input.Principal.IsPositive() {
		fields["principal"] = "must be positive"
	}
	if input.TenureMonths < 1 || input.TenureMonths > maxEMITenureMonths {
		fields["tenure_months"] = "must be between 1 and 360"
	}
	if input.AnnualRatePct < 0 || input.AnnualRatePct > maxEMIAnnualRatePercent {
		fields["annual_rate_pct"] = "must be between 0 and 100"
	}
	if _, err := parseStrictAPIDate(input.PurchasedOn); err != nil {
		fields["purchased_on"] = "must be a YYYY-MM-DD date"
	}
	if strings.TrimSpace(input.FirstInstallment) != "" {
		if _, err := parseStrictAPIDate(input.FirstInstallment); err != nil {
			fields["first_installment"] = "must be a YYYY-MM-DD date"
		}
	}

	input.emiLetterTerms.validate(input.TenureMonths, input.Principal, fields)
	return fields
}

// createCardEMIPlan converts a purchase to instalments.
func (s *Server) createCardEMIPlan(c *gin.Context) {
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

	var input cardEMIPlanInput
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
		return
	}
	if fields := input.validate(); len(fields) > 0 {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_emi_plan", "fields": fields})
		return
	}
	if !ensureAttachable(c, userID, "invalid_emi_plan", "letter_files", input.LetterFiles...) {
		return
	}
	if existing, err := planWithLetter(userID, accountID, input.LetterFiles); err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "emi_plan_lookup_failed"}, "emi_plan_lookup_failed", err)
		return
	} else if existing != 0 {
		c.Header("Idempotency-Replayed", "true")
		s.respondWithEMIPlan(c, userID, existing, http.StatusOK)
		return
	}
	if input.SourceEntryID != nil {
		// Converting deletes the purchase, so a convert sent again because its
		// answer was lost would find nothing and fail. It gets the plan the
		// first one made instead.
		var existing models.CardEMIPlan
		if err := database.DB.Select("id").
			Where("user_id = ? AND account_id = ? AND source_entry_id = ?", userID, accountID, *input.SourceEntryID).
			First(&existing).Error; err == nil {
			c.Header("Idempotency-Replayed", "true")
			s.respondWithEMIPlan(c, userID, existing.ID, http.StatusOK)
			return
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			fail(c, http.StatusInternalServerError, gin.H{"error": "emi_plan_lookup_failed"}, "emi_plan_lookup_failed", nil)
			return
		}
		var source models.Entry
		if err := database.DB.
			Where("id = ? AND user_id = ? AND account_id = ?", *input.SourceEntryID, userID, accountID).
			First(&source).Error; err != nil {
			c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_emi_plan", "fields": gin.H{
				"source_entry_id": "must be an entry on this credit card",
			}})
			return
		}
		if source.Amount != input.Principal {
			c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_emi_plan", "fields": gin.H{
				"principal": "must match the source entry amount",
			}})
			return
		}
	}

	purchasedOn, _ := parseStrictAPIDate(input.PurchasedOn)
	firstInstallment := strings.TrimSpace(input.FirstInstallment)
	if firstInstallment == "" {
		// Issuers bill the first instalment on the statement after the
		// purchase, so a month later is the honest default.
		firstInstallment = clampDayToMonth(
			purchasedOn.Year(), purchasedOn.Month()+1, purchasedOn.Day(),
		).Format(apiDateLayout)
	}

	if len(input.Schedule) > 0 {
		firstInstallment = input.Schedule[0].Date
	}

	// The schedule is emi.go's, not a second implementation of the same maths,
	// unless the bank's own came with the plan.
	calculation := buildEMICalculation(emiCalculationInput{
		PrincipalAmount:           input.Principal,
		AnnualInterestRatePercent: input.AnnualRatePct,
		TenureMonths:              input.TenureMonths,
		Currency:                  "INR",
	})

	plan := models.CardEMIPlan{
		UserID:           userID,
		AccountID:        accountID,
		Title:            strings.TrimSpace(input.Title),
		Merchant:         strings.TrimSpace(input.Merchant),
		Category:         emiEntryCategory(input.Category),
		Principal:        input.Principal,
		AnnualRatePct:    input.AnnualRatePct,
		TenureMonths:     input.TenureMonths,
		MonthlyAmount:    calculation.MonthlyEMI,
		TotalInterest:    calculation.TotalInterest,
		Currency:         "INR",
		PurchasedOn:      input.PurchasedOn,
		FirstInstallment: firstInstallment,
		Status:           emiPlanActive,
		SourceEntryID:    input.SourceEntryID,
		LetterFiles:      input.LetterFiles,
		Notes:            input.Notes,
	}
	if input.EMIAmount != nil {
		plan.MonthlyAmount = *input.EMIAmount
	}
	installments := input.emiLetterTerms.installments(plan, calculation.Schedule)
	plan.TotalInterest = 0
	for _, installment := range installments {
		plan.TotalInterest += installment.InterestPart
	}

	var sourceFiles []string
	if input.SourceEntryID != nil {
		sourceFiles = entryFiles(database.DB, userID, *input.SourceEntryID)
	}

	err := database.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&plan).Error; err != nil {
			return err
		}
		if len(installments) == 0 {
			return gorm.ErrInvalidData
		}
		for index := range installments {
			installments[index].PlanID = plan.ID
		}
		if err := tx.Create(&installments).Error; err != nil {
			return err
		}
		return convertSourceEntry(tx, userID, input.SourceEntryID)
	})
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_create_emi_plan"}, "failed_create_emi_plan", err)
		return
	}
	// The converted purchase is gone, and its receipt with it.
	deleteLocalUploadFiles(sourceFiles)

	// Bill anything already due — a plan added late should not sit there
	// pretending its first months have not happened.
	if _, err := syncCardEMIInstallments(userID, time.Now()); err != nil {
		log.Printf("card emi: could not bill due instalments for user %d: %v", userID, err)
	}

	s.respondWithEMIPlan(c, userID, plan.ID, http.StatusCreated)
}

// convertSourceEntry removes the original purchase.
//
// This looks destructive and is deliberate. A ₹60,000 purchase converted to
// EMI is never billed as ₹60,000 — the statement bills ₹5,000 a month, and the
// plan now generates exactly those entries. Leaving the original would
// double-count the spend, wreck the cycle's reconciliation against the bill,
// and overstate the month it was bought in by the full purchase price.
//
// Nothing is lost that the plan does not carry: its title, merchant and
// category came from this entry.
func convertSourceEntry(tx *gorm.DB, userID uint, entryID *uint) error {
	if entryID == nil {
		return nil
	}
	result := tx.Where("id = ? AND user_id = ?", *entryID, userID).
		Delete(&models.Entry{})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

// listCardEMIPlans returns a card's plans, newest first, each with progress.
func (s *Server) listCardEMIPlans(c *gin.Context) {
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

	var plans []models.CardEMIPlan
	if err := database.DB.
		Preload("Installments", func(db *gorm.DB) *gorm.DB { return db.Order("seq ASC") }).
		Where("user_id = ? AND account_id = ?", userID, accountID).
		Order("status ASC, purchased_on DESC").
		Find(&plans).Error; err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_emi_plans"}, "failed_list_emi_plans", err)
		return
	}

	responses := make([]cardEMIPlanResponse, 0, len(plans))
	for _, plan := range plans {
		response, err := s.emiPlanResponse(plan, false)
		if err != nil {
			fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_emi_plans"}, "failed_list_emi_plans", err)
			return
		}
		responses = append(responses, response)
	}
	c.JSON(http.StatusOK, responses)
}

// listEMIPlansWithPayer is every plan of the caller's that a friend is paying
// back, across all their cards, newest first. The Splits tab reads this one
// list instead of asking card by card.
func (s *Server) listEMIPlansWithPayer(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	var plans []models.CardEMIPlan
	err := database.DB.
		Preload("Installments", func(db *gorm.DB) *gorm.DB { return db.Order("seq ASC") }).
		Where("user_id = ? AND id IN (?)", userID,
			database.DB.Model(&models.EMIPlanPayer{}).Select("plan_id").Where("user_id = ?", userID)).
		Order("status ASC, purchased_on DESC, id DESC").
		Find(&plans).Error
	responses := make([]cardEMIPlanResponse, 0, len(plans))
	for index := 0; err == nil && index < len(plans); index++ {
		var response cardEMIPlanResponse
		if response, err = s.emiPlanResponse(plans[index], false); err == nil {
			responses = append(responses, response)
		}
	}
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_emi_plans"}, "failed_list_emi_plans", err)
		return
	}
	c.JSON(http.StatusOK, responses)
}

func (s *Server) getCardEMIPlan(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	planID, ok := parseIDParam(c, "id")
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	s.respondWithEMIPlan(c, userID, planID, http.StatusOK)
}

// forecloseCardEMIPlan pays a plan off early, releasing all remaining
// principal at once.
func (s *Server) forecloseCardEMIPlan(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	planID, ok := parseIDParam(c, "id")
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}

	var plan models.CardEMIPlan
	if err := database.DB.
		Where("id = ? AND user_id = ?", planID, userID).
		First(&plan).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "emi plan not found"})
		return
	}
	if plan.Status != emiPlanActive {
		c.JSON(http.StatusConflict, gin.H{"error": "emi_plan_not_active"})
		return
	}

	var input struct {
		// What a friend paying this plan back does about the months still to
		// come: "keep" or "ask_now". Left out by apps from before the choice.
		FriendDues string `json:"friend_dues"`
	}
	if c.Request.ContentLength != 0 {
		if err := c.ShouldBindJSON(&input); err != nil && !errors.Is(err, io.EOF) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
			return
		}
	}
	switch input.FriendDues {
	case "", emiForecloseKeepSchedule, emiForecloseAskForRest:
	default:
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_foreclosure", "fields": gin.H{
			"friend_dues": "must be keep or ask_now",
		}})
		return
	}

	now := time.Now()
	payer, rest, err := forecloseEMIPlan(&plan, input.FriendDues, now)
	if errors.Is(err, errEMIPlanNotActive) {
		c.JSON(http.StatusConflict, gin.H{"error": errEMIPlanNotActive.Error()})
		return
	}
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_foreclose_emi_plan"}, "failed_foreclose_emi_plan", err)
		return
	}
	if payer != nil && rest != nil {
		notifyEMIPayerAskedForRest(database.DB, *payer, plan, *rest, now)
		checkSplitGroupBalanceAlerts(database.DB, payer.GroupID)
	}
	s.respondWithEMIPlan(c, userID, plan.ID, http.StatusOK)
}

// deleteCardEMIPlan removes a plan added by mistake, along with the
// instalment entries it has already written. Entries the user made themselves
// are untouched — only ones this plan generated.
func (s *Server) deleteCardEMIPlan(c *gin.Context) {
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

	entryIDs := make([]uint, 0, len(plan.Installments))
	for _, installment := range plan.Installments {
		if installment.EntryID != nil {
			entryIDs = append(entryIDs, *installment.EntryID)
		}
	}

	files := append(entryFiles(database.DB, userID, entryIDs...), plan.LetterFiles...)

	payer, err := loadEMIPayerForPlan(database.DB, plan.ID)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_delete_emi_plan"}, "failed_delete_emi_plan", err)
		return
	}

	err = database.DB.Transaction(func(tx *gorm.DB) error {
		// A friend paying this plan back goes first: their dues point at the
		// instalments below. Months nobody has paid stop being owed; months
		// with money against them keep their bill, so the paid history stays
		// in the group.
		if payer != nil {
			if err := resolveEMIPayerNotifications(tx, *payer); err != nil {
				return err
			}
			if err := removeEMIPayerForDeletedPlan(tx, *payer); err != nil {
				return err
			}
		}
		if len(entryIDs) > 0 {
			if err := tx.Where("id IN ? AND user_id = ?", entryIDs, userID).
				Delete(&models.Entry{}).Error; err != nil {
				return err
			}
		}
		if err := tx.Where("plan_id = ?", plan.ID).
			Delete(&models.CardEMIInstallment{}).Error; err != nil {
			return err
		}
		return tx.Delete(&plan).Error
	})
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_delete_emi_plan"}, "failed_delete_emi_plan", err)
		return
	}
	deleteLocalUploadFiles(files)
	if payer != nil {
		if emiPayerBuildsDues(payer.Status) {
			notifyEMIPayerPlanDeleted(database.DB, *payer, plan)
		}
		checkSplitGroupBalanceAlerts(database.DB, payer.GroupID)
	}
	c.JSON(http.StatusOK, gin.H{"deleted": true})
}
