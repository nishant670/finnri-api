package http

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"finnri/internal/database"
	"finnri/internal/models"
)

// How adjusting stands between the reader and one friend.
const (
	emiAdjustAvailable = "available" // both have an EMI on the other's card; nobody has asked
	emiAdjustAsked     = "asked"     // the reader asked, no answer yet
	emiAdjustWaiting   = "waiting"   // the friend asked; the reader answers
	emiAdjustOn        = "on"
)

// emiAdjustmentEMI is one EMI between the two people.
type emiAdjustmentEMI struct {
	// The payer row: the id of the EMI request screen, for the one who pays.
	RequestID uint `json:"request_id"`
	// Only on the reader's own card's EMIs.
	PlanID        uint         `json:"plan_id,omitempty"`
	Title         string       `json:"title"`
	MonthlyAmount models.Money `json:"monthly_amount"`
	MonthsLeft    int          `json:"months_left"`
}

// emiAdjustmentMonth is the next month both people have something open in.
type emiAdjustmentMonth struct {
	Month string `json:"month"` // YYYY-MM
	// What is open each way before adjusting, and the difference.
	TheyPay  models.Money `json:"they_pay"`
	YouPay   models.Money `json:"you_pay"`
	Adjusted models.Money `json:"adjusted"`
	Net      models.Money `json:"net"`
	// Who pays Net: "friend", "you", or "" when the two are equal.
	NetPaidBy string `json:"net_paid_by"`
}

type emiAdjustmentView struct {
	// Zero until somebody asks.
	ID         uint   `json:"id"`
	Status     string `json:"status"`
	FriendID   uint   `json:"friend_id"`
	FriendName string `json:"friend_name"`
	// Set while the reader has to wait after a "no": the first day they may
	// ask again.
	AskAgainOn string              `json:"ask_again_on,omitempty"`
	TheyPay    []emiAdjustmentEMI  `json:"they_pay"`
	YouPay     []emiAdjustmentEMI  `json:"you_pay"`
	Next       *emiAdjustmentMonth `json:"next,omitempty"`
}

func summariseEMIOffsetSide(dues []emiOffsetDue, readerOwnsPlans bool) []emiAdjustmentEMI {
	emis := []emiAdjustmentEMI{}
	index := map[uint]int{}
	for _, item := range dues {
		at, seen := index[item.payer.ID]
		if !seen {
			at = len(emis)
			index[item.payer.ID] = at
			emi := emiAdjustmentEMI{
				RequestID: item.payer.ID, Title: strings.TrimSpace(item.plan.Title),
				MonthlyAmount: item.payer.MonthlyAmount,
			}
			if readerOwnsPlans {
				emi.PlanID = item.plan.ID
			}
			emis = append(emis, emi)
		}
		emis[at].MonthsLeft++
	}
	return emis
}

// nextEMIAdjustmentMonth is the first month that would be adjusted. A month
// somebody undid by hand is passed over, as planEMIOffsets does.
func nextEMIAdjustmentMonth(theyPay, youPay []emiOffsetDue, undone map[uint]bool) *emiAdjustmentMonth {
	theirs, yours := emiOffsetByMonth(theyPay), emiOffsetByMonth(youPay)
	next := ""
	for month := range theirs {
		if len(yours[month]) > 0 && (next == "" || month < next) &&
			!anyEMIOffsetUndone(undone, theirs[month], yours[month]) {
			next = month
		}
	}
	if next == "" {
		return nil
	}
	view := emiAdjustmentMonth{Month: next}
	for _, item := range theirs[next] {
		view.TheyPay += item.open
	}
	for _, item := range yours[next] {
		view.YouPay += item.open
	}
	view.Adjusted = min(view.TheyPay, view.YouPay)
	switch {
	case view.TheyPay > view.YouPay:
		view.Net, view.NetPaidBy = view.TheyPay-view.YouPay, "friend"
	case view.YouPay > view.TheyPay:
		view.Net, view.NetPaidBy = view.YouPay-view.TheyPay, "you"
	}
	return &view
}

// buildEMIAdjustments is every person the reader could adjust EMIs with, or
// already does.
func buildEMIAdjustments(db *gorm.DB, readerID uint, now time.Time) ([]emiAdjustmentView, error) {
	var payers []models.EMIPlanPayer
	if err := db.Where("status = ? AND counterparty_user_id IS NOT NULL", models.EMIPayerAccepted).
		Where("user_id = ? OR counterparty_user_id = ?", readerID, readerID).
		Find(&payers).Error; err != nil {
		return nil, err
	}
	var agreements []models.EMIOffsetAgreement
	if err := db.Where("low_user_id = ? OR high_user_id = ?", readerID, readerID).
		Find(&agreements).Error; err != nil {
		return nil, err
	}
	byPerson := map[uint]models.EMIOffsetAgreement{}
	people := map[uint]bool{}
	for _, agreement := range agreements {
		byPerson[agreement.Other(readerID)] = agreement
	}
	for _, payer := range payers {
		if payer.UserID == readerID {
			people[*payer.CounterpartyUserID] = true
		} else {
			people[payer.UserID] = true
		}
	}
	ids := make([]uint, 0, len(people))
	for id := range people {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

	views := []emiAdjustmentView{}
	for _, otherID := range ids {
		theyPay, err := openEMIDuesBetween(db, otherID, readerID)
		if err != nil {
			return nil, err
		}
		youPay, err := openEMIDuesBetween(db, readerID, otherID)
		if err != nil {
			return nil, err
		}
		agreement := byPerson[otherID]
		view := emiAdjustmentView{ID: agreement.ID, Status: emiAdjustAvailable}
		switch agreement.Status {
		case models.EMIOffsetAccepted:
			view.Status = emiAdjustOn
		case models.EMIOffsetPending:
			view.Status = emiAdjustWaiting
			if agreement.RequestedBy == readerID {
				view.Status = emiAdjustAsked
			}
		default:
			if len(theyPay) == 0 || len(youPay) == 0 {
				continue
			}
			view.AskAgainOn = emiOffsetAskAgainOn(agreement, readerID, now)
		}
		if len(theyPay)+len(youPay) == 0 {
			continue
		}
		friend, err := emiOffsetFriendRow(db, readerID, otherID)
		if err != nil {
			return nil, err
		}
		view.FriendID = friend.ID
		view.FriendName = emiOffsetPersonName(db, readerID, otherID)
		view.TheyPay = summariseEMIOffsetSide(theyPay, true)
		view.YouPay = summariseEMIOffsetSide(youPay, false)
		undone, err := loadUndoneEMIOffsetDues(db, agreement.ID)
		if err != nil {
			return nil, err
		}
		view.Next = nextEMIAdjustmentMonth(theyPay, youPay, undone)
		views = append(views, view)
	}
	return views, nil
}

// emiOffsetAskAgainOn is the day somebody told no may ask again, or "" when
// they need not wait. The person who said no can ask any time.
func emiOffsetAskAgainOn(agreement models.EMIOffsetAgreement, askerID uint, now time.Time) string {
	if agreement.Status != models.EMIOffsetDeclined || agreement.RequestedBy != askerID || agreement.RespondedAt == nil {
		return ""
	}
	until := agreement.RespondedAt.Add(emiOffsetAskAgainAfter)
	if !now.Before(until) {
		return ""
	}
	return indiaToday(until)
}

func (s *Server) respondWithEMIAdjustments(c *gin.Context, status int) {
	userID := c.MustGet("userID").(uint)
	views, err := buildEMIAdjustments(database.DB, userID, time.Now())
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_emi_adjustments"}, "failed_list_emi_adjustments", err)
		return
	}
	if !s.cfg.EMIAdjustEnabled {
		// Switched off: nothing new is offered, but what is on can be ended.
		kept := []emiAdjustmentView{}
		for _, view := range views {
			if view.Status == emiAdjustOn {
				kept = append(kept, view)
			}
		}
		views = kept
	}
	c.JSON(status, gin.H{"adjustments": views})
}

func (s *Server) listEMIAdjustments(c *gin.Context) {
	s.respondWithEMIAdjustments(c, http.StatusOK)
}

// refuseEMIAdjustWhenOff answers a request that would start adjusting while
// the switch is off.
func (s *Server) refuseEMIAdjustWhenOff(c *gin.Context) bool {
	if s.cfg.EMIAdjustEnabled {
		return false
	}
	c.JSON(http.StatusConflict, gin.H{
		"error":   "emi_adjustment_off",
		"message": "Adjusting EMIs is not available yet.",
	})
	return true
}

var (
	errEMIAdjustUnavailable = errors.New("emi_adjustment_not_available")
	errEMIAdjustTooSoon     = errors.New("emi_adjustment_asked_recently")
	errEMIAdjustAnswered    = errors.New("emi_adjustment_already_answered")
)

// askEMIAdjustment asks a friend to adjust the two people's EMIs each month.
// If the friend has already asked, this is the yes.
func (s *Server) askEMIAdjustment(c *gin.Context) {
	if s.refuseEMIAdjustWhenOff(c) {
		return
	}
	userID := c.MustGet("userID").(uint)
	var input struct {
		FriendID uint `json:"friend_id"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
		return
	}
	friendID, err := resolveMergedSplitFriendID(database.DB, userID, input.FriendID)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "split_friend_lookup_failed"}, "split_friend_lookup_failed", err)
		return
	}
	var friend models.SplitFriend
	if err := database.DB.Where("id = ? AND user_id = ? AND archived = ?", friendID, userID, false).
		First(&friend).Error; err != nil || friend.LinkedUserID == nil || *friend.LinkedUserID == userID {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_emi_adjustment", "fields": gin.H{
			"friend_id": "must be a friend on Finnri",
		}})
		return
	}
	otherID := *friend.LinkedUserID
	now := time.Now()

	theyPay, err := openEMIDuesBetween(database.DB, otherID, userID)
	var youPay []emiOffsetDue
	if err == nil {
		youPay, err = openEMIDuesBetween(database.DB, userID, otherID)
	}
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_ask_emi_adjustment"}, "failed_ask_emi_adjustment", err)
		return
	}
	if len(theyPay) == 0 || len(youPay) == 0 {
		respondEMIAdjustError(c, errEMIAdjustUnavailable)
		return
	}

	low, high := emiOffsetPair(userID, otherID)
	var agreement models.EMIOffsetAgreement
	asked, accepted := false, false
	err = database.DB.Transaction(func(tx *gorm.DB) error {
		asked, accepted = false, false
		fresh := models.EMIOffsetAgreement{
			LowUserID: low, HighUserID: high, RequestedBy: userID,
			Status: models.EMIOffsetPending, RequestedAt: now,
		}
		result := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&fresh)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected > 0 {
			agreement, asked = fresh, true
			return nil
		}
		if err := tx.Where("low_user_id = ? AND high_user_id = ?", low, high).First(&agreement).Error; err != nil {
			return err
		}
		switch agreement.Status {
		case models.EMIOffsetAccepted:
			return nil
		case models.EMIOffsetPending:
			if agreement.RequestedBy == userID {
				return nil
			}
			accepted = true
			return answerEMIOffsetAgreement(tx, &agreement, models.EMIOffsetAccepted, now)
		}
		if emiOffsetAskAgainOn(agreement, userID, now) != "" {
			return errEMIAdjustTooSoon
		}
		// Guarded on what was read, so two asks at once make one request.
		again := tx.Model(&models.EMIOffsetAgreement{}).
			Where("id = ? AND status = ?", agreement.ID, agreement.Status).
			Updates(map[string]any{
				"status": models.EMIOffsetPending, "requested_by": userID, "requested_at": now,
				"responded_at": nil, "ended_at": nil,
			})
		asked = again.RowsAffected > 0
		return again.Error
	})
	if err != nil {
		respondEMIAdjustError(c, err)
		return
	}
	switch {
	case accepted:
		s.emiAdjustmentAccepted(agreement, userID, now)
	case asked:
		undone, err := loadUndoneEMIOffsetDues(database.DB, agreement.ID)
		if err != nil {
			log.Printf("emi offset agreement %d: could not read undone months: %v", agreement.ID, err)
		}
		notifyEMIAdjustmentAsked(agreement.ID, otherID, userID, nextEMIAdjustmentMonth(youPay, theyPay, undone))
	}
	s.respondWithEMIAdjustments(c, http.StatusOK)
}

// notifyEMIAdjustmentAsked says what it would mean for the person asked. next
// is told from their side.
func notifyEMIAdjustmentAsked(agreementID, askedID, askerID uint, next *emiAdjustmentMonth) {
	name := emiOffsetPersonName(database.DB, askedID, askerID)
	body := "You each pay an EMI on the other's card. Adjust them each month, so only the difference is due?"
	if next != nil {
		switch next.NetPaidBy {
		case "you":
			body = fmt.Sprintf("You would pay %s %s a month instead of %s, and they would pay you nothing.",
				name, rupeesForCopy(next.Net), rupeesForCopy(next.YouPay))
		case "friend":
			body = fmt.Sprintf("%s would pay you %s a month instead of %s, and you would pay nothing.",
				name, rupeesForCopy(next.Net), rupeesForCopy(next.TheyPay))
		default:
			body = fmt.Sprintf("Both come to %s, so neither of you would pay the other.", rupeesForCopy(next.Adjusted))
		}
	}
	notifyEMIOffset(database.DB, askedID, emiNotificationOffsetRequest,
		fmt.Sprintf("Adjust your EMIs with %s?", name), body, emiOffsetActionURL(agreementID))
}

// answerEMIOffsetAgreement is the person who was asked saying yes or no.
// Status-guarded, so two taps cannot both answer.
func answerEMIOffsetAgreement(tx *gorm.DB, agreement *models.EMIOffsetAgreement, status string, now time.Time) error {
	result := tx.Model(&models.EMIOffsetAgreement{}).
		Where("id = ? AND status = ?", agreement.ID, models.EMIOffsetPending).
		Updates(map[string]any{"status": status, "responded_at": now})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return errEMIAdjustAnswered
	}
	agreement.Status, agreement.RespondedAt = status, &now
	return resolveNotificationsChecked(tx.
		Where("type = ? AND action_url = ?", emiNotificationOffsetRequest, emiOffsetActionURL(agreement.ID)))
}

// emiAdjustmentAccepted tells the asker, and adjusts a month that is already
// close enough at once, so the screen shows it without waiting for the sweep.
func (s *Server) emiAdjustmentAccepted(agreement models.EMIOffsetAgreement, by uint, now time.Time) {
	other := agreement.Other(by)
	name := emiOffsetPersonName(database.DB, other, by)
	notifyEMIOffset(database.DB, other, emiNotificationOffsetAccepted,
		fmt.Sprintf("%s agreed to adjust your EMIs", name),
		"Each month only the difference is due. Either of you can turn it off.",
		emiOffsetActionURL(agreement.ID))
	// The sweep retries whatever fails here.
	_ = applyEMIOffsetsFor(agreement, now)
}

// loadOwnEMIOffsetAgreement is an agreement the caller is one half of.
func loadOwnEMIOffsetAgreement(c *gin.Context) (models.EMIOffsetAgreement, uint, bool) {
	userID := c.MustGet("userID").(uint)
	id, ok := parseIDParam(c, "id")
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return models.EMIOffsetAgreement{}, userID, false
	}
	var agreement models.EMIOffsetAgreement
	if err := database.DB.First(&agreement, id).Error; err != nil || !agreement.Includes(userID) {
		c.JSON(http.StatusNotFound, gin.H{"error": errEMIOffsetNotFound.Error()})
		return agreement, userID, false
	}
	return agreement, userID, true
}

func (s *Server) acceptEMIAdjustment(c *gin.Context)  { s.answerEMIAdjustment(c, true) }
func (s *Server) declineEMIAdjustment(c *gin.Context) { s.answerEMIAdjustment(c, false) }

func (s *Server) answerEMIAdjustment(c *gin.Context, yes bool) {
	if yes && s.refuseEMIAdjustWhenOff(c) {
		return
	}
	agreement, userID, ok := loadOwnEMIOffsetAgreement(c)
	if !ok {
		return
	}
	if agreement.RequestedBy == userID {
		// Nobody answers their own request.
		c.JSON(http.StatusNotFound, gin.H{"error": errEMIOffsetNotFound.Error()})
		return
	}
	status := models.EMIOffsetDeclined
	if yes {
		status = models.EMIOffsetAccepted
	}
	now := time.Now()
	if err := database.DB.Transaction(func(tx *gorm.DB) error {
		return answerEMIOffsetAgreement(tx, &agreement, status, now)
	}); err != nil {
		respondEMIAdjustError(c, err)
		return
	}
	if yes {
		s.emiAdjustmentAccepted(agreement, userID, now)
	} else {
		other := agreement.Other(userID)
		notifyEMIOffset(database.DB, other, emiNotificationOffsetDeclined,
			fmt.Sprintf("%s would rather not adjust EMIs", emiOffsetPersonName(database.DB, other, userID)),
			"Both EMIs carry on as they are, each in full.", emiOffsetActionURL(agreement.ID))
	}
	s.respondWithEMIAdjustments(c, http.StatusOK)
}

// endEMIAdjustment turns it off, or takes back a request nobody has answered.
// Months already adjusted stay as they are.
func (s *Server) endEMIAdjustment(c *gin.Context) {
	agreement, userID, ok := loadOwnEMIOffsetAgreement(c)
	if !ok {
		return
	}
	other := agreement.Other(userID)
	ended, changed := models.EMIOffsetAgreement{}, false
	if err := database.DB.Transaction(func(tx *gorm.DB) error {
		var err error
		ended, changed, err = endEMIOffsetAgreement(tx, userID, other)
		return err
	}); err != nil {
		respondEMIAdjustError(c, err)
		return
	}
	if changed && ended.Status == models.EMIOffsetAccepted {
		notifyEMIOffset(database.DB, other, emiNotificationOffsetEnded,
			fmt.Sprintf("%s stopped adjusting your EMIs", emiOffsetPersonName(database.DB, other, userID)),
			"Each EMI is due in full from the next month. Months already adjusted stay as they are.",
			emiOffsetActionURL(agreement.ID))
	}
	s.respondWithEMIAdjustments(c, http.StatusOK)
}

// undoEMIAdjustmentMonth undoes one adjustment, from either side.
func (s *Server) undoEMIAdjustmentMonth(c *gin.Context) {
	id, ok := parseIDParam(c, "id")
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid id"})
		return
	}
	respondEMIOffsetUndone(c, id, c.MustGet("userID").(uint))
}

// respondEMIOffsetUndone undoes an adjustment and answers the request.
func respondEMIOffsetUndone(c *gin.Context, offsetID, userID uint) {
	if err := undoEMIOffsetByPerson(offsetID, userID, time.Now()); err != nil {
		respondEMIAdjustError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func respondEMIAdjustError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, errEMIOffsetNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
	case errors.Is(err, errEMIOffsetUndone), errors.Is(err, errEMIAdjustAnswered):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
	case errors.Is(err, errEMIAdjustUnavailable):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error(),
			"message": "You both need an accepted EMI with months left on the other's card."})
	case errors.Is(err, errEMIAdjustTooSoon):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error(),
			"message": "They said no recently. You can ask again after 30 days."})
	default:
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_emi_adjustment"}, "failed_emi_adjustment", err)
	}
}
