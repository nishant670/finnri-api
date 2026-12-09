package http

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"finnri/internal/database"
	"finnri/internal/models"
)

// B5, splits as "get your money back" (finnri/docs/splits-money-back/
// PLAN_2026-12-09.md): UPI IDs for paying back, a private link to one
// friend's balance that works without an account, and the "I've paid" claim
// that link can send back.

const (
	// A link lasts 30 days (S2). Remind hands back the same link while it has
	// at least a week left, so a reminder never sends one about to die.
	splitShareLinkLifetime = 30 * 24 * time.Hour
	splitShareLinkReuseMin = 7 * 24 * time.Hour
	// The page lists recent shared expenses, not the whole history.
	splitShareItemLimit = 20

	splitShareStateOpen    = "open"
	splitShareStateSettled = "settled"

	splitPaymentClaimNotification = "split.payment_claim"
)

// upiIDPattern is the shape of a UPI ID (a VPA): a handle, "@", a bank or
// app suffix. Finnri never checks an ID with a bank; this only refuses what
// could not be one.
var upiIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{1,62}@[a-z][a-z0-9]{1,30}$`)

// normalizeUPIID trims and lower-cases a UPI ID. ok is false for anything
// that is not empty and not shaped like one; empty means "none".
func normalizeUPIID(raw string) (string, bool) {
	value := strings.ToLower(strings.TrimSpace(raw))
	if value == "" {
		return "", true
	}
	if len(value) > 64 || !upiIDPattern.MatchString(value) {
		return "", false
	}
	return value, true
}

// --- the user's own UPI ID --------------------------------------------------

func (s *Server) updateUserUPIID(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	var payload struct {
		UPIID string `json:"upi_id"`
	}
	if err := c.ShouldBindJSON(&payload); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
		return
	}
	upiID, ok := normalizeUPIID(payload.UPIID)
	if !ok {
		c.JSON(http.StatusUnprocessableEntity, gin.H{
			"error":  "invalid_upi_id",
			"fields": gin.H{"upi_id": "must look like name@bank"},
		})
		return
	}
	if err := database.DB.Model(&models.User{}).Where("id = ?", userID).Update("upi_id", upiID).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed_update_upi_id"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"upi_id": upiID})
}

// --- share links (owner side) -------------------------------------------------

type splitShareLinkResponse struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

func newSplitShareToken() (string, error) {
	buffer := make([]byte, 24)
	if _, err := rand.Read(buffer); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buffer), nil
}

func parseFriendIDParam(c *gin.Context) (uint, bool) {
	parsed, err := strconv.ParseUint(c.Param("id"), 10, 32)
	if err != nil || parsed == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "split_friend_not_found"})
		return 0, false
	}
	return uint(parsed), true
}

func (s *Server) createSplitShareLink(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	friendID, ok := parseFriendIDParam(c)
	if !ok {
		return
	}
	resolved, err := resolveMergedSplitFriendID(database.DB, userID, friendID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "split_friend_lookup_failed"})
		return
	}
	if owns, err := userOwnsActiveSplitFriend(userID, resolved); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "split_friend_lookup_failed"})
		return
	} else if !owns {
		c.JSON(http.StatusNotFound, gin.H{"error": "split_friend_not_found"})
		return
	}

	now := time.Now()
	var existing models.SplitShareLink
	err = database.DB.
		Where("user_id = ? AND friend_id = ? AND revoked_at IS NULL AND expires_at > ?", userID, resolved, now.Add(splitShareLinkReuseMin)).
		Order("expires_at desc").
		First(&existing).Error
	if err == nil {
		c.JSON(http.StatusOK, splitShareLinkResponse{Token: existing.Token, ExpiresAt: existing.ExpiresAt})
		return
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "split_share_link_lookup_failed"})
		return
	}

	token, err := newSplitShareToken()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "split_share_link_failed"})
		return
	}
	link := models.SplitShareLink{UserID: userID, FriendID: resolved, Token: token, ExpiresAt: now.Add(splitShareLinkLifetime)}
	if err := database.DB.Create(&link).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "split_share_link_failed"})
		return
	}
	c.JSON(http.StatusCreated, splitShareLinkResponse{Token: link.Token, ExpiresAt: link.ExpiresAt})
}

// revokeSplitShareLinks turns off every live link to one friend's balance.
func revokeSplitShareLinks(db *gorm.DB, userID, friendID uint, now time.Time) error {
	return db.Model(&models.SplitShareLink{}).
		Where("user_id = ? AND friend_id = ? AND revoked_at IS NULL", userID, friendID).
		Update("revoked_at", now).Error
}

func (s *Server) revokeSplitShareLink(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	friendID, ok := parseFriendIDParam(c)
	if !ok {
		return
	}
	resolved, err := resolveMergedSplitFriendID(database.DB, userID, friendID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "split_friend_lookup_failed"})
		return
	}
	if err := revokeSplitShareLinks(database.DB, userID, resolved, time.Now()); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "split_share_link_failed"})
		return
	}
	c.Status(http.StatusNoContent)
}

// --- the public page ---------------------------------------------------------

type splitShareItem struct {
	Title     string       `json:"title"`
	Date      string       `json:"date"`
	Share     models.Money `json:"share"`
	GroupName string       `json:"group_name,omitempty"`
}

// splitSharePageResponse is everything the page shows, and nothing more: the
// owner's first name, the friend's first name as the owner saved it, the
// amount, recent shared expenses between the two, and the owner's UPI ID for
// the Pay button. No ids, no other friends, no groups beyond a name.
type splitSharePageResponse struct {
	State        string           `json:"state"`
	OwnerName    string           `json:"owner_name"`
	FriendName   string           `json:"friend_name"`
	Amount       models.Money     `json:"amount"`
	Currency     string           `json:"currency"`
	UPIID        string           `json:"upi_id,omitempty"`
	Items        []splitShareItem `json:"items"`
	ClaimPending bool             `json:"claim_pending"`
	ExpiresAt    time.Time        `json:"expires_at"`
}

// firstName is the first word of a name, or "" for a generated username
// ("Guest_1a2b3c4d"), which would mean nothing to the friend.
func firstName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" || isGeneratedUsername(name) || strings.Contains(name, "@") {
		return ""
	}
	return strings.Fields(name)[0]
}

// loadSplitShareLink finds a link that still works. It answers the request
// itself when it does not: 404 for a token that never existed, 410 for one
// revoked, expired or pointing at a friend since removed.
func loadSplitShareLink(c *gin.Context) (models.SplitShareLink, models.SplitFriend, bool) {
	var link models.SplitShareLink
	token := strings.TrimSpace(c.Param("token"))
	if token == "" || len(token) > 64 {
		c.JSON(http.StatusNotFound, gin.H{"error": "share_link_not_found"})
		return link, models.SplitFriend{}, false
	}
	if err := database.DB.Where("token = ?", token).First(&link).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "share_link_not_found"})
		} else {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "share_link_lookup_failed"})
		}
		return link, models.SplitFriend{}, false
	}
	var friend models.SplitFriend
	err := database.DB.Where("id = ? AND user_id = ?", link.FriendID, link.UserID).First(&friend).Error
	if link.RevokedAt != nil || !time.Now().Before(link.ExpiresAt) || err != nil || friend.Archived {
		c.JSON(http.StatusGone, gin.H{"error": "share_link_expired"})
		return link, models.SplitFriend{}, false
	}
	return link, friend, true
}

// friendOwesOwner is what the friend owes the link's owner right now, from
// the same ledger every Splits screen reads. Zero or less means settled.
func friendOwesOwner(db *gorm.DB, ownerID, friendID uint) (models.Money, error) {
	balances, err := buildSplitBalances(db, ownerID)
	if err != nil {
		return 0, err
	}
	for _, balance := range balances {
		if balance.Friend.ID == friendID {
			return balance.NetBalance, nil
		}
	}
	return 0, nil
}

func recentSplitShareItems(db *gorm.DB, ownerID, friendID uint) ([]splitShareItem, error) {
	type row struct {
		Title       string
		Date        string
		ShareAmount models.Money
		GroupName   *string
	}
	var rows []row
	err := db.Model(&models.SplitParticipant{}).
		Select("split_bills.title AS title, split_bills.date AS date, split_participants.share_amount AS share_amount, split_groups.name AS group_name").
		Joins("JOIN split_bills ON split_bills.id = split_participants.bill_id").
		Joins("LEFT JOIN split_groups ON split_groups.id = split_bills.group_id").
		Where("split_participants.user_id = ? AND split_participants.friend_id = ?", ownerID, friendID).
		Where("split_participants.direction = ?", splitDirectionFriendOwesUser).
		Where("split_bills.group_id IS NULL OR (split_groups.id IS NOT NULL AND split_groups.archived = ?)", false).
		Order("split_bills.date desc, split_bills.id desc").
		Limit(splitShareItemLimit).
		Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	items := make([]splitShareItem, 0, len(rows))
	for _, r := range rows {
		item := splitShareItem{Title: r.Title, Date: r.Date, Share: r.ShareAmount}
		if r.GroupName != nil {
			item.GroupName = *r.GroupName
		}
		items = append(items, item)
	}
	return items, nil
}

func (s *Server) getSplitSharePage(c *gin.Context) {
	link, friend, ok := loadSplitShareLink(c)
	if !ok {
		return
	}
	var owner models.User
	if err := database.DB.First(&owner, link.UserID).Error; err != nil {
		c.JSON(http.StatusGone, gin.H{"error": "share_link_expired"})
		return
	}
	owed, err := friendOwesOwner(database.DB, link.UserID, friend.ID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "share_link_lookup_failed"})
		return
	}
	response := splitSharePageResponse{
		State:      splitShareStateOpen,
		OwnerName:  firstName(owner.Username),
		FriendName: firstName(friend.Name),
		Amount:     owed,
		Currency:   "INR",
		Items:      []splitShareItem{},
		ExpiresAt:  link.ExpiresAt,
	}
	if owed <= 0 {
		// Settled: the page says so, and the link stops working from here on.
		_ = revokeSplitShareLinks(database.DB, link.UserID, friend.ID, time.Now())
		response.State = splitShareStateSettled
		response.Amount = 0
		c.JSON(http.StatusOK, response)
		return
	}
	response.UPIID = owner.UPIID
	if response.Items, err = recentSplitShareItems(database.DB, link.UserID, friend.ID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "share_link_lookup_failed"})
		return
	}
	var pending int64
	database.DB.Model(&models.SplitPaymentClaim{}).
		Where("share_link_id = ? AND status = ?", link.ID, models.SplitPaymentClaimPending).
		Count(&pending)
	response.ClaimPending = pending > 0
	c.Header("Cache-Control", "no-store")
	c.Header("X-Robots-Tag", "noindex")
	c.JSON(http.StatusOK, response)
}

// claimSplitSharePayment is "I've paid" on the page. It writes a pending
// claim for the owner to record or dismiss; nothing moves until they do.
// A second tap while one is waiting answers with the same claim.
func (s *Server) claimSplitSharePayment(c *gin.Context) {
	link, friend, ok := loadSplitShareLink(c)
	if !ok {
		return
	}
	var payload struct {
		Amount *models.Money `json:"amount"`
	}
	if c.Request.ContentLength != 0 {
		if err := c.ShouldBindJSON(&payload); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_json"})
			return
		}
	}
	owed, err := friendOwesOwner(database.DB, link.UserID, friend.ID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "share_link_lookup_failed"})
		return
	}
	if owed <= 0 {
		c.JSON(http.StatusConflict, gin.H{"error": "share_already_settled"})
		return
	}
	amount := owed
	if payload.Amount != nil {
		if *payload.Amount <= 0 || *payload.Amount > owed {
			c.JSON(http.StatusUnprocessableEntity, gin.H{
				"error":  "invalid_amount",
				"fields": gin.H{"amount": "must be more than 0 and at most what is owed"},
			})
			return
		}
		amount = *payload.Amount
	}

	var existing models.SplitPaymentClaim
	if err := database.DB.Where("share_link_id = ? AND status = ?", link.ID, models.SplitPaymentClaimPending).
		First(&existing).Error; err == nil {
		c.JSON(http.StatusOK, gin.H{"status": existing.Status, "amount": existing.Amount})
		return
	}

	claim := models.SplitPaymentClaim{
		UserID:      link.UserID,
		FriendID:    friend.ID,
		ShareLinkID: link.ID,
		Amount:      amount,
		Status:      models.SplitPaymentClaimPending,
	}
	if err := database.DB.Create(&claim).Error; err != nil {
		// The partial unique index: a second tap raced the first.
		var raced models.SplitPaymentClaim
		if lookupErr := database.DB.Where("share_link_id = ? AND status = ?", link.ID, models.SplitPaymentClaimPending).
			First(&raced).Error; lookupErr == nil {
			c.JSON(http.StatusOK, gin.H{"status": raced.Status, "amount": raced.Amount})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed_create_payment_claim"})
		return
	}
	_ = createNotification(
		link.UserID,
		splitPaymentClaimNotification,
		fmt.Sprintf("%s says they paid you", friend.Name),
		fmt.Sprintf("%s says they paid you %s by UPI. Record it once you see the money.", friend.Name, rupeesForCopy(amount)),
		"/split/payment-claims",
	)
	c.JSON(http.StatusCreated, gin.H{"status": claim.Status, "amount": claim.Amount})
}

// --- claims (owner side) -------------------------------------------------------

func (s *Server) listSplitPaymentClaims(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	var claims []models.SplitPaymentClaim
	if err := database.DB.Where("user_id = ? AND status = ?", userID, models.SplitPaymentClaimPending).
		Order("created_at desc").Find(&claims).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed_list_payment_claims"})
		return
	}
	friendIDs := make([]uint, 0, len(claims))
	for _, claim := range claims {
		friendIDs = append(friendIDs, claim.FriendID)
	}
	friends := map[uint]models.SplitFriend{}
	if len(friendIDs) > 0 {
		var rows []models.SplitFriend
		database.DB.Where("id IN ? AND user_id = ?", friendIDs, userID).Find(&rows)
		for _, friend := range rows {
			friends[friend.ID] = friend
		}
	}
	for i := range claims {
		if friend, ok := friends[claims[i].FriendID]; ok {
			claims[i].Friend = &friend
		}
	}
	c.JSON(http.StatusOK, claims)
}

// decideSplitPaymentClaim loads the caller's pending claim, or answers the
// request itself.
func decideSplitPaymentClaim(c *gin.Context) (models.SplitPaymentClaim, bool) {
	userID := c.MustGet("userID").(uint)
	var claim models.SplitPaymentClaim
	parsed, err := strconv.ParseUint(c.Param("id"), 10, 32)
	if err != nil || parsed == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "payment_claim_not_found"})
		return claim, false
	}
	if err := database.DB.Where("id = ? AND user_id = ?", parsed, userID).First(&claim).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "payment_claim_not_found"})
		} else {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "payment_claim_lookup_failed"})
		}
		return claim, false
	}
	if claim.Status != models.SplitPaymentClaimPending {
		c.JSON(http.StatusConflict, gin.H{"error": "payment_claim_already_decided", "status": claim.Status})
		return claim, false
	}
	return claim, true
}

// recordSplitPaymentClaim turns a claim into a settlement: friend paid user,
// by UPI, confirmed (the friend said so themselves).
func (s *Server) recordSplitPaymentClaim(c *gin.Context) {
	claim, ok := decideSplitPaymentClaim(c)
	if !ok {
		return
	}
	now := time.Now()
	var settlement models.SplitSettlement
	err := database.DB.Transaction(func(tx *gorm.DB) error {
		counterpartyID, err := splitSettlementCounterparty(tx, claim.UserID, claim.FriendID)
		if err != nil {
			return err
		}
		settlement = models.SplitSettlement{
			UserID:             claim.UserID,
			FriendID:           claim.FriendID,
			Amount:             claim.Amount,
			Direction:          settlementDirectionFriendPaidUser,
			Date:               todayIn("Asia/Kolkata"),
			Notes:              "Paid by UPI (said on the Finnri link)",
			PaymentMode:        "upi",
			Status:             models.SplitSettlementConfirmed,
			CounterpartyUserID: counterpartyID,
			RespondedAt:        &now,
		}
		if err := tx.Create(&settlement).Error; err != nil {
			return err
		}
		// Guarded on status, so a double tap cannot record twice.
		result := tx.Model(&models.SplitPaymentClaim{}).
			Where("id = ? AND status = ?", claim.ID, models.SplitPaymentClaimPending).
			Updates(map[string]any{
				"status":        models.SplitPaymentClaimRecorded,
				"settlement_id": settlement.ID,
				"responded_at":  now,
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return errPaymentClaimDecided
		}
		return nil
	})
	if errors.Is(err, errPaymentClaimDecided) {
		c.JSON(http.StatusConflict, gin.H{"error": "payment_claim_already_decided"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed_record_payment_claim"})
		return
	}
	if owed, err := friendOwesOwner(database.DB, claim.UserID, claim.FriendID); err == nil && owed <= 0 {
		_ = revokeSplitShareLinks(database.DB, claim.UserID, claim.FriendID, now)
	}
	_ = database.DB.Preload("Friend").First(&settlement, settlement.ID).Error
	c.JSON(http.StatusCreated, settlement)
}

var errPaymentClaimDecided = errors.New("payment claim already decided")

func (s *Server) dismissSplitPaymentClaim(c *gin.Context) {
	claim, ok := decideSplitPaymentClaim(c)
	if !ok {
		return
	}
	now := time.Now()
	result := database.DB.Model(&models.SplitPaymentClaim{}).
		Where("id = ? AND status = ?", claim.ID, models.SplitPaymentClaimPending).
		Updates(map[string]any{"status": models.SplitPaymentClaimDismissed, "responded_at": now})
	if result.Error != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed_dismiss_payment_claim"})
		return
	}
	if result.RowsAffected == 0 {
		c.JSON(http.StatusConflict, gin.H{"error": "payment_claim_already_decided"})
		return
	}
	c.Status(http.StatusNoContent)
}
