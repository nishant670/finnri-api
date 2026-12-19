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
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_update_upi_id"}, "failed_update_upi_id", err)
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
		fail(c, http.StatusInternalServerError, gin.H{"error": "split_friend_lookup_failed"}, "split_friend_lookup_failed", err)
		return
	}
	if owns, err := userOwnsActiveSplitFriend(userID, resolved); err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "split_friend_lookup_failed"}, "split_friend_lookup_failed", err)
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
		// The app asks for the link when the user taps Remind.
		markSplitManualRemind(database.DB, userID, resolved, now)
		c.JSON(http.StatusOK, splitShareLinkResponse{Token: existing.Token, ExpiresAt: existing.ExpiresAt})
		return
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		fail(c, http.StatusInternalServerError, gin.H{"error": "split_share_link_lookup_failed"}, "split_share_link_lookup_failed", nil)
		return
	}

	token, err := newSplitShareToken()
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "split_share_link_failed"}, "split_share_link_failed", err)
		return
	}
	link := models.SplitShareLink{UserID: userID, FriendID: resolved, Token: token, ExpiresAt: now.Add(splitShareLinkLifetime)}
	// One live link per friend: an older one (under a week left) is turned off,
	// so a friend can't hold two links and claim the same money on each.
	err = database.DB.Transaction(func(tx *gorm.DB) error {
		if err := revokeSplitShareLinks(tx, userID, resolved, now); err != nil {
			return err
		}
		return tx.Create(&link).Error
	})
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "split_share_link_failed"}, "split_share_link_failed", err)
		return
	}
	markSplitManualRemind(database.DB, userID, resolved, now)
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
		fail(c, http.StatusInternalServerError, gin.H{"error": "split_friend_lookup_failed"}, "split_friend_lookup_failed", err)
		return
	}
	if err := revokeSplitShareLinks(database.DB, userID, resolved, time.Now()); err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "split_share_link_failed"}, "split_share_link_failed", err)
		return
	}
	c.Status(http.StatusNoContent)
}

// --- the public page ---------------------------------------------------------

const (
	// "I've paid" taps a friend can send per day. Each one notifies the owner,
	// so claim → dismiss → claim must not become a way to spam them.
	splitShareClaimsPerDay = 3
	// Per link, not per address: the web page reaches the API through
	// finnri.app's own server, so every visitor shares its address. A token is
	// 192 random bits, so limiting each one is what stops a single link being
	// hammered, and guessing other tokens is not a thing to rate-limit.
	splitShareTokenRPS   = 2
	splitShareTokenBurst = 10
	// Per address, on top: high enough for everyone reaching the page through
	// finnri.app's server, low enough to stop token spraying.
	splitShareAddressRPS   = 30
	splitShareAddressBurst = 120
)

// splitShareTokenRateLimit limits requests per share token.
func splitShareTokenRateLimit() gin.HandlerFunc {
	limiter := newMemoryRateLimiter(splitShareTokenRPS, splitShareTokenBurst)
	return func(c *gin.Context) {
		ok, retryAfter := limiter.allow("split-share:" + c.Param("token"))
		if !ok {
			c.Header("Retry-After", strconv.Itoa(retryAfter))
			c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{"error": "rate_limited"})
			return
		}
		c.Next()
	}
}

// splitShareHeaders: nothing about a balance is cached or indexed, whatever
// the answer.
func splitShareHeaders(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Header("X-Robots-Tag", "noindex, nofollow")
}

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

// splitShareView is a link that can still be read, with the friend it points
// at today (after any merge) and what that friend owes now.
type splitShareView struct {
	link   models.SplitShareLink
	friend models.SplitFriend
	owed   models.Money
}

// loadSplitShareLink answers the request itself when the link can't be read:
// 404 for a token that never existed; 410 for one past its expiry, whose
// friend is gone, or that was turned off while money is still owed. A link
// turned off because the balance was settled still reads, as "settled".
func loadSplitShareLink(c *gin.Context) (splitShareView, bool) {
	var view splitShareView
	token := strings.TrimSpace(c.Param("token"))
	if token == "" || len(token) > 64 {
		c.JSON(http.StatusNotFound, gin.H{"error": "share_link_not_found"})
		return view, false
	}
	if err := database.DB.Where("token = ?", token).First(&view.link).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "share_link_not_found"})
		} else {
			fail(c, http.StatusInternalServerError, gin.H{"error": "share_link_lookup_failed"}, "share_link_lookup_failed", err)
		}
		return view, false
	}
	gone := func() (splitShareView, bool) {
		c.JSON(http.StatusGone, gin.H{"error": "share_link_expired"})
		return view, false
	}
	if !time.Now().Before(view.link.ExpiresAt) {
		return gone()
	}
	// A friend merged into another since the link was sent: follow the merge,
	// so the link keeps working for the same person.
	friendID, err := resolveMergedSplitFriendID(database.DB, view.link.UserID, view.link.FriendID)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "share_link_lookup_failed"}, "share_link_lookup_failed", err)
		return view, false
	}
	if err := database.DB.Where("id = ? AND user_id = ?", friendID, view.link.UserID).First(&view.friend).Error; err != nil || view.friend.Archived {
		return gone()
	}
	if view.owed, err = friendOwesOwner(database.DB, view.link.UserID, view.friend.ID); err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "share_link_lookup_failed"}, "share_link_lookup_failed", err)
		return view, false
	}
	if view.link.RevokedAt != nil && view.owed > 0 {
		return gone()
	}
	return view, true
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

func pendingSplitPaymentClaim(db *gorm.DB, ownerID, friendID uint) (models.SplitPaymentClaim, bool) {
	var claim models.SplitPaymentClaim
	err := db.Where("user_id = ? AND friend_id = ? AND status = ?", ownerID, friendID, models.SplitPaymentClaimPending).
		First(&claim).Error
	return claim, err == nil
}

func (s *Server) getSplitSharePage(c *gin.Context) {
	splitShareHeaders(c)
	view, ok := loadSplitShareLink(c)
	if !ok {
		return
	}
	var owner models.User
	if err := database.DB.First(&owner, view.link.UserID).Error; err != nil {
		c.JSON(http.StatusGone, gin.H{"error": "share_link_expired"})
		return
	}
	response := splitSharePageResponse{
		State:      splitShareStateOpen,
		OwnerName:  firstName(owner.ShownName()),
		FriendName: firstName(view.friend.Name),
		Amount:     view.owed,
		Currency:   "INR",
		Items:      []splitShareItem{},
		ExpiresAt:  view.link.ExpiresAt,
	}
	if view.owed <= 0 {
		// Settled: the page says so (and keeps saying so), with nothing to pay
		// and no list. The link can't be used to pay or claim again.
		if view.link.RevokedAt == nil {
			_ = revokeSplitShareLinks(database.DB, view.link.UserID, view.friend.ID, time.Now())
		}
		response.State = splitShareStateSettled
		response.Amount = 0
		c.JSON(http.StatusOK, response)
		return
	}
	response.UPIID = owner.UPIID
	var err error
	if response.Items, err = recentSplitShareItems(database.DB, view.link.UserID, view.friend.ID); err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "share_link_lookup_failed"}, "share_link_lookup_failed", err)
		return
	}
	_, response.ClaimPending = pendingSplitPaymentClaim(database.DB, view.link.UserID, view.friend.ID)
	c.JSON(http.StatusOK, response)
}

// claimSplitSharePayment is "I've paid" on the page. It writes a pending
// claim for the owner to record or dismiss; nothing moves until they do.
// One claim waits per friend (across all their links); a second tap answers
// with it, and at most three a day reach the owner.
func (s *Server) claimSplitSharePayment(c *gin.Context) {
	splitShareHeaders(c)
	view, ok := loadSplitShareLink(c)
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
	if view.owed <= 0 {
		c.JSON(http.StatusConflict, gin.H{"error": "share_already_settled"})
		return
	}
	amount := view.owed
	if payload.Amount != nil {
		if *payload.Amount <= 0 || *payload.Amount > view.owed {
			c.JSON(http.StatusUnprocessableEntity, gin.H{
				"error":  "invalid_amount",
				"fields": gin.H{"amount": "must be more than 0 and at most what is owed"},
			})
			return
		}
		amount = *payload.Amount
	}

	if existing, found := pendingSplitPaymentClaim(database.DB, view.link.UserID, view.friend.ID); found {
		c.JSON(http.StatusOK, gin.H{"status": existing.Status, "amount": existing.Amount})
		return
	}
	var today int64
	database.DB.Model(&models.SplitPaymentClaim{}).
		Where("user_id = ? AND friend_id = ? AND created_at > ?", view.link.UserID, view.friend.ID, time.Now().Add(-24*time.Hour)).
		Count(&today)
	if today >= splitShareClaimsPerDay {
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "too_many_claims"})
		return
	}

	claim := models.SplitPaymentClaim{
		UserID:      view.link.UserID,
		FriendID:    view.friend.ID,
		ShareLinkID: view.link.ID,
		Amount:      amount,
		Status:      models.SplitPaymentClaimPending,
	}
	if err := database.DB.Create(&claim).Error; err != nil {
		// The partial unique index: a second tap raced the first.
		if raced, found := pendingSplitPaymentClaim(database.DB, view.link.UserID, view.friend.ID); found {
			c.JSON(http.StatusOK, gin.H{"status": raced.Status, "amount": raced.Amount})
			return
		}
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_create_payment_claim"}, "failed_create_payment_claim", err)
		return
	}
	_ = createNotification(
		view.link.UserID,
		splitPaymentClaimNotification,
		fmt.Sprintf("%s says they paid you", view.friend.Name),
		fmt.Sprintf("%s says they paid you %s by UPI. Record it once you see the money.", view.friend.Name, rupeesForCopy(amount)),
		"/split/payment-claims",
	)
	// "I've paid" holds the friendly reminders until the owner answers it.
	refreshSplitRemindersForFriendRow(database.DB, view.friend.ID)
	c.JSON(http.StatusCreated, gin.H{"status": claim.Status, "amount": claim.Amount})
}

// --- claims (owner side) -------------------------------------------------------

func (s *Server) listSplitPaymentClaims(c *gin.Context) {
	userID := c.MustGet("userID").(uint)
	var claims []models.SplitPaymentClaim
	if err := database.DB.Where("user_id = ? AND status = ?", userID, models.SplitPaymentClaimPending).
		Order("created_at desc").Find(&claims).Error; err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_list_payment_claims"}, "failed_list_payment_claims", err)
		return
	}
	for i := range claims {
		// Named as the friend is today, after any merge.
		friendID, err := resolveMergedSplitFriendID(database.DB, userID, claims[i].FriendID)
		if err != nil {
			continue
		}
		var friend models.SplitFriend
		if database.DB.Where("id = ? AND user_id = ?", friendID, userID).First(&friend).Error == nil {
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
			fail(c, http.StatusInternalServerError, gin.H{"error": "payment_claim_lookup_failed"}, "payment_claim_lookup_failed", err)
		}
		return claim, false
	}
	if claim.Status != models.SplitPaymentClaimPending {
		c.JSON(http.StatusConflict, gin.H{"error": "payment_claim_already_decided", "status": claim.Status})
		return claim, false
	}
	return claim, true
}

var (
	errPaymentClaimDecided    = errors.New("payment claim already decided")
	errPaymentClaimNothingDue = errors.New("nothing is owed any more")
)

// recordSplitPaymentClaim turns a claim into a settlement: friend paid user,
// by UPI, confirmed (the friend said so themselves). It never records more
// than is owed at that moment: a payment logged by hand since the claim, or a
// merge, can have made the claim bigger than the balance.
func (s *Server) recordSplitPaymentClaim(c *gin.Context) {
	claim, ok := decideSplitPaymentClaim(c)
	if !ok {
		return
	}
	friendID, err := resolveMergedSplitFriendID(database.DB, claim.UserID, claim.FriendID)
	if err != nil {
		fail(c, http.StatusInternalServerError, gin.H{"error": "split_friend_lookup_failed"}, "split_friend_lookup_failed", err)
		return
	}
	if owns, err := userOwnsActiveSplitFriend(claim.UserID, friendID); err != nil || !owns {
		// The friend was removed: nothing to record against, so the claim
		// stops waiting instead of coming back on every refresh.
		database.DB.Model(&models.SplitPaymentClaim{}).
			Where("id = ? AND status = ?", claim.ID, models.SplitPaymentClaimPending).
			Updates(map[string]any{"status": models.SplitPaymentClaimDismissed, "responded_at": time.Now()})
		c.JSON(http.StatusConflict, gin.H{"error": "payment_claim_friend_gone"})
		return
	}
	now := time.Now()
	var settlement models.SplitSettlement
	err = database.DB.Transaction(func(tx *gorm.DB) error {
		owed, err := friendOwesOwner(tx, claim.UserID, friendID)
		if err != nil {
			return err
		}
		if owed <= 0 {
			return errPaymentClaimNothingDue
		}
		amount := claim.Amount
		if amount > owed {
			amount = owed
		}
		counterpartyID, err := splitSettlementCounterparty(tx, claim.UserID, friendID)
		if err != nil {
			return err
		}
		settlement = models.SplitSettlement{
			UserID:             claim.UserID,
			FriendID:           friendID,
			Amount:             amount,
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
		// It carries no group, but it paid off shares in the groups the two
		// share; those stop following their rosters.
		if err := freezeSharedSplitsForSettlement(tx, settlement); err != nil {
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
	switch {
	case errors.Is(err, errPaymentClaimDecided):
		c.JSON(http.StatusConflict, gin.H{"error": "payment_claim_already_decided"})
		return
	case errors.Is(err, errPaymentClaimNothingDue):
		// Paid some other way since: the claim has nothing left to record.
		database.DB.Model(&models.SplitPaymentClaim{}).
			Where("id = ? AND status = ?", claim.ID, models.SplitPaymentClaimPending).
			Updates(map[string]any{"status": models.SplitPaymentClaimDismissed, "responded_at": now})
		c.JSON(http.StatusConflict, gin.H{"error": "payment_claim_nothing_owed"})
		return
	case err != nil:
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_record_payment_claim"}, "failed_record_payment_claim", nil)
		return
	}
	if owed, err := friendOwesOwner(database.DB, claim.UserID, friendID); err == nil && owed <= 0 {
		_ = revokeSplitShareLinks(database.DB, claim.UserID, friendID, now)
	}
	_ = database.DB.Preload("Friend").First(&settlement, settlement.ID).Error
	refreshSplitRemindersForFriendRow(database.DB, friendID)
	c.JSON(http.StatusCreated, settlement)
}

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
		fail(c, http.StatusInternalServerError, gin.H{"error": "failed_dismiss_payment_claim"}, "failed_dismiss_payment_claim", nil)
		return
	}
	if result.RowsAffected == 0 {
		c.JSON(http.StatusConflict, gin.H{"error": "payment_claim_already_decided"})
		return
	}
	c.Status(http.StatusNoContent)
}

// mergeSplitShareRows moves a merged-away friend's share links and claims to
// the friend that absorbed them (B5). The friend keeps one live link (the
// newest) and at most one waiting claim: a second waiting claim for the same
// money is dismissed, not added, so it can't be recorded twice.
func mergeSplitShareRows(tx *gorm.DB, ownerID, loserID, survivorID uint) error {
	if err := tx.Model(&models.SplitShareLink{}).
		Where("user_id = ? AND friend_id = ?", ownerID, loserID).
		Update("friend_id", survivorID).Error; err != nil {
		return err
	}
	var live []models.SplitShareLink
	if err := tx.Where("user_id = ? AND friend_id = ? AND revoked_at IS NULL", ownerID, survivorID).
		Order("expires_at desc").Find(&live).Error; err != nil {
		return err
	}
	if len(live) > 1 {
		stale := make([]uint, 0, len(live)-1)
		for _, link := range live[1:] {
			stale = append(stale, link.ID)
		}
		if err := tx.Model(&models.SplitShareLink{}).Where("id IN ?", stale).Update("revoked_at", time.Now()).Error; err != nil {
			return err
		}
	}

	now := time.Now()
	if _, survivorWaiting := pendingSplitPaymentClaim(tx, ownerID, survivorID); survivorWaiting {
		if err := tx.Model(&models.SplitPaymentClaim{}).
			Where("user_id = ? AND friend_id = ? AND status = ?", ownerID, loserID, models.SplitPaymentClaimPending).
			Updates(map[string]any{"status": models.SplitPaymentClaimDismissed, "responded_at": now}).Error; err != nil {
			return err
		}
	}
	return tx.Model(&models.SplitPaymentClaim{}).
		Where("user_id = ? AND friend_id = ?", ownerID, loserID).
		Update("friend_id", survivorID).Error
}
