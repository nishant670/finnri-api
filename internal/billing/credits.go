package billing

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"finnri/internal/ai"
	"finnri/internal/models"
)

const (
	LoggedInFreeTrialCredits = 1000
	GuestTrialCredits        = 300
	LoggedInFreeDailyLimit   = 50
	GuestDailyLimit          = 50
	TrialDuration            = 30 * 24 * time.Hour
	AnonymousGuestRetention  = 90 * 24 * time.Hour
)

const (
	GrantSourceFreeTrial          = "free_trial"
	GrantSourceSubscriptionPeriod = "subscription_period"
	LedgerDirectionGrant          = "grant"
	LedgerDirectionDebit          = "debit"
	LedgerDirectionRefund         = "refund"
	LedgerDirectionExpiry         = "expiry"
	ReasonFreeTrial               = "free_trial_grant"
	ReasonGuestTrial              = "guest_trial_grant"
	ReasonSubscriptionPeriod      = "subscription_period_grant"
	ReasonGrantExpiry             = "credit_grant_expiry"
	ReasonSubscriptionRefunded    = "subscription_refund_revoked"
	ReasonReservationDebit        = "ai_credit_reservation"
	ReasonReservationRefund       = "ai_credit_refund"
	ReasonManualAdjustment        = "manual_credit_adjustment"
)

const DefaultCreditCostUSDMicros int64 = 100

const (
	UsageStatusReserved             = "reserved"
	UsageStatusSucceeded            = "succeeded"
	UsageStatusFailedBeforeProvider = "failed_before_provider"
	UsageStatusFailedAfterProvider  = "failed_after_provider"
	UsageStatusCancelled            = "cancelled"
)

// UsageIntentQuestion marks a parse that resolved to a ledger question (an
// Ask Finnri answer) rather than a draft. The action code, and so the price,
// stays whatever was reserved.
const UsageIntentQuestion = "question"

const (
	AllowanceAllowed             = "allowed"
	AllowanceSubjectRequired     = "subject_required"
	AllowanceFeatureLocked       = "feature_locked"
	AllowanceGuestNotAllowed     = "guest_not_allowed"
	AllowanceInsufficientCredits = "insufficient_ai_credits"
	AllowanceDailyLimitReached   = "daily_ai_limit_reached"
)

var ErrAllowanceDenied = errors.New("ai credit allowance denied")
var ErrInvalidCreditSubject = errors.New("invalid credit subject")

// ErrRequestReplayed means this idempotency key has already paid for a read.
// The caller must not call the provider: nothing was reserved for this one.
var ErrRequestReplayed = errors.New("ai request key already used")

// errCreditsRanShort means the grants held less than the debit needed.
var errCreditsRanShort = errors.New("insufficient credits while reserving")

// creditLockNamespace keys the per-subject advisory lock, apart from the
// checkout lock's namespace in internal/http.
const creditLockNamespace int32 = 0x46_4e_43 // "FNC"

type CreditService struct {
	db       *gorm.DB
	registry ai.ActionRegistry
	now      func() time.Time
}

func NewCreditService(db *gorm.DB) *CreditService {
	return &CreditService{db: db, registry: ai.DefaultActionRegistry(), now: func() time.Time { return time.Now().UTC() }}
}

func NewCreditServiceWithClock(db *gorm.DB, now func() time.Time) *CreditService {
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	return &CreditService{db: db, registry: ai.DefaultActionRegistry(), now: now}
}

type CreditSubject struct {
	UserID            *uint
	GuestDeviceIDHash string
}

func SubjectForUser(userID uint) CreditSubject {
	return CreditSubject{UserID: &userID}
}

func SubjectForGuestDeviceID(deviceID string) CreditSubject {
	return CreditSubject{GuestDeviceIDHash: HashUsageKey(deviceID)}
}

func SubjectForGuestHash(hash string) CreditSubject {
	return CreditSubject{GuestDeviceIDHash: strings.TrimSpace(hash)}
}

func (s CreditSubject) valid() bool {
	return (s.UserID != nil && *s.UserID != 0) || strings.TrimSpace(s.GuestDeviceIDHash) != ""
}

func (s CreditSubject) isGuest() bool {
	return s.UserID == nil && strings.TrimSpace(s.GuestDeviceIDHash) != ""
}

type AllowanceResult struct {
	Allowed               bool
	Reason                string
	Action                ai.Action
	RequiredCredits       int
	AvailableCredits      int
	DailyLimit            int
	UsedToday             int
	DailyRemaining        int
	PlanCode              string
	PaidPlanActive        bool
	CurrentSubscriptionID *uint
}

type ProviderUsage struct {
	Status                 string
	Provider               string
	Model                  string
	SecondaryProvider      string
	SecondaryModel         string
	FinalCredits           *int
	EstimatedCostUSDMicros *int64
	ActualCostUSDMicros    *int64
	PromptTokens           *int
	CompletionTokens       *int
	TotalTokens            *int
	AudioDurationMs        *int
	AudioBytes             *int64
	InputChars             *int
	ResponseBytes          *int
	ErrorCode              string
	Intent                 string
	ProviderStartedAt      *time.Time
	FinishedAt             *time.Time
}

type AnonymousGuestRetentionResult struct {
	CreditLedger       int64
	AIUsageEvents      int64
	AIUsageLimitEvents int64
	DailyCreditUsage   int64
	GuestUsageKeys     int64
	CreditGrants       int64
}

func HashUsageKey(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func (s *CreditService) CheckAllowance(subject CreditSubject, actionCode ai.ActionCode) (AllowanceResult, error) {
	var result AllowanceResult
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var err error
		result, err = s.checkAllowanceTx(tx, subject, actionCode)
		return err
	})
	return result, err
}

func (s *CreditService) ReserveCredits(subject CreditSubject, actionCode ai.ActionCode, idempotencyKey string) (models.AIUsageEvent, AllowanceResult, error) {
	var event models.AIUsageEvent
	var allowance AllowanceResult
	idempotencyKey = strings.TrimSpace(idempotencyKey)
	err := s.db.Transaction(func(tx *gorm.DB) error {
		if !subject.valid() {
			allowance = AllowanceResult{Allowed: false, Reason: AllowanceSubjectRequired}
			return ErrInvalidCreditSubject
		}
		if err := lockCreditSubject(tx, subject); err != nil {
			return err
		}

		// One key pays for one provider call. This used to answer "allowed" with
		// the earlier event, so the handler called the provider again while
		// nothing new was reserved and FinalizeUsage ignored the settled event:
		// one charge bought any number of reads, of any kind, with no credits
		// left. The earlier event's status makes no difference — no result is
		// stored to hand back.
		if idempotencyKey != "" {
			_, found, err := findUsageEventByIdempotency(tx, subject, idempotencyKey)
			if err != nil {
				return err
			}
			if found {
				return ErrRequestReplayed
			}
		}

		var err error
		allowance, err = s.checkAllowanceTx(tx, subject, actionCode)
		if err != nil {
			return err
		}
		if !allowance.Allowed {
			return ErrAllowanceDenied
		}

		now := s.now()
		requestID, err := generateRequestID()
		if err != nil {
			return err
		}
		action := allowance.Action
		event = models.AIUsageEvent{
			UserID:                 subject.UserID,
			GuestDeviceIDHash:      strings.TrimSpace(subject.GuestDeviceIDHash),
			RequestID:              requestID,
			IdempotencyKey:         idempotencyKey,
			ActionCode:             string(action.Code),
			InputKind:              string(action.InputKind),
			Status:                 UsageStatusReserved,
			EstimatedCredits:       allowance.RequiredCredits,
			ReservedCredits:        allowance.RequiredCredits,
			EstimatedCostUSDMicros: 0,
			StartedAt:              now,
		}
		if err := tx.Create(&event).Error; err != nil {
			return err
		}
		if err := debitAvailableGrants(tx, subject, allowance.RequiredCredits, ReasonReservationDebit, reservationLedgerKey(event.RequestID), &event.ID, now); err != nil {
			// Expiry, a refunded pass or a guest signing in can take credits
			// without this subject's lock. That is a refusal, not a fault.
			if errors.Is(err, errCreditsRanShort) {
				allowance.Allowed = false
				allowance.Reason = AllowanceInsufficientCredits
				return ErrAllowanceDenied
			}
			return err
		}
		return adjustDailyUsage(tx, subject, now, allowance.RequiredCredits)
	})
	if err != nil {
		// The subject lock makes two requests with one key take turns, so the
		// second finds the first's event above. This is the backstop for a
		// writer outside that lock: whether the unique index on the key or a
		// refusal stopped us, an event now holding the key makes it a repeat.
		if idempotencyKey != "" && !errors.Is(err, ErrRequestReplayed) && subject.valid() {
			if _, found, lookupErr := findUsageEventByIdempotency(s.db, subject, idempotencyKey); lookupErr == nil && found {
				return models.AIUsageEvent{}, AllowanceResult{}, ErrRequestReplayed
			}
		}
		if errors.Is(err, ErrAllowanceDenied) {
			// The balance read before a short debit is out of date.
			if allowance.Reason == AllowanceInsufficientCredits && allowance.AvailableCredits >= allowance.RequiredCredits {
				if available, lookupErr := availableCredits(s.db, subject, s.now()); lookupErr == nil {
					allowance.AvailableCredits = available
				}
			}
			s.recordAllowanceDenial(subject, allowance)
		}
		return models.AIUsageEvent{}, allowance, err
	}
	return event, allowance, nil
}

func (s *CreditService) FinalizeUsage(eventID uint, usage ProviderUsage) (models.AIUsageEvent, error) {
	var event models.AIUsageEvent
	err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := lockUsageEvent(tx, eventID, &event); err != nil {
			return err
		}
		if event.Status != UsageStatusReserved {
			return nil
		}

		action, err := s.registry.Require(ai.ActionCode(event.ActionCode))
		if err != nil {
			return err
		}
		subject := subjectFromEvent(event)
		finalCredits := event.ReservedCredits
		if usage.FinalCredits != nil {
			finalCredits = *usage.FinalCredits
		}
		if finalCredits < 0 {
			finalCredits = 0
		}
		if finalCredits > action.MaxCredits {
			finalCredits = action.MaxCredits
		}

		if finalCredits < event.ReservedCredits {
			refund := event.ReservedCredits - finalCredits
			if err := refundEventCredits(tx, event, refund, ReasonReservationRefund, s.now()); err != nil {
				return err
			}
			if err := adjustDailyUsage(tx, subject, event.StartedAt, -refund); err != nil {
				return err
			}
		} else if finalCredits > event.ReservedCredits {
			extra := finalCredits - event.ReservedCredits
			allowance, err := s.checkAllowanceTx(tx, subject, action.Code)
			if err != nil {
				return err
			}
			if allowance.AvailableCredits >= extra && allowance.DailyRemaining >= extra {
				if err := debitAvailableGrants(tx, subject, extra, ReasonReservationDebit, reservationLedgerKey(event.RequestID)+":final", &event.ID, s.now()); err != nil {
					return err
				}
				if err := adjustDailyUsage(tx, subject, event.StartedAt, extra); err != nil {
					return err
				}
			} else {
				finalCredits = event.ReservedCredits
			}
		}

		status := strings.TrimSpace(usage.Status)
		if status == "" {
			status = UsageStatusSucceeded
		}
		if status != UsageStatusSucceeded && status != UsageStatusFailedAfterProvider {
			return fmt.Errorf("invalid final usage status: %s", status)
		}

		finishedAt := s.now()
		if usage.FinishedAt != nil {
			finishedAt = usage.FinishedAt.UTC()
		}
		updates := map[string]any{
			"status":        status,
			"final_credits": finalCredits,
			"finished_at":   finishedAt,
		}
		copyUsageUpdates(updates, usage)
		if _, ok := updates["estimated_cost_usd_micros"]; !ok {
			estimated, err := estimateUsageCostUSDMicros(tx, event, usage, finalCredits)
			if err != nil {
				return err
			}
			updates["estimated_cost_usd_micros"] = estimated
		}
		if err := tx.Model(&event).Updates(updates).Error; err != nil {
			return err
		}
		return tx.First(&event, eventID).Error
	})
	if err == nil {
		logAIUsageEvent(event)
	}
	return event, err
}

func (s *CreditService) CancelReservation(eventID uint) (models.AIUsageEvent, error) {
	return s.CancelReservationWithStatus(eventID, UsageStatusCancelled)
}

func (s *CreditService) CancelReservationWithStatus(eventID uint, status string) (models.AIUsageEvent, error) {
	var event models.AIUsageEvent
	err := s.db.Transaction(func(tx *gorm.DB) error {
		if status != UsageStatusCancelled && status != UsageStatusFailedBeforeProvider {
			return fmt.Errorf("invalid cancellation status: %s", status)
		}
		if err := lockUsageEvent(tx, eventID, &event); err != nil {
			return err
		}
		if event.Status != UsageStatusReserved {
			return nil
		}
		if err := refundEventCredits(tx, event, event.ReservedCredits, ReasonReservationRefund, s.now()); err != nil {
			return err
		}
		if err := adjustDailyUsage(tx, subjectFromEvent(event), event.StartedAt, -event.ReservedCredits); err != nil {
			return err
		}
		finishedAt := s.now()
		if err := tx.Model(&event).Updates(map[string]any{
			"status":        status,
			"final_credits": 0,
			"finished_at":   finishedAt,
		}).Error; err != nil {
			return err
		}
		return tx.First(&event, eventID).Error
	})
	if err == nil {
		logAIUsageEvent(event)
	}
	return event, err
}

func (s *CreditService) GrantManualAdjustment(subject CreditSubject, credits int, reasonCode, idempotencyKey string, expiresAt *time.Time) (models.CreditGrant, bool, error) {
	if !subject.valid() {
		return models.CreditGrant{}, false, ErrInvalidCreditSubject
	}
	if credits <= 0 {
		return models.CreditGrant{}, false, fmt.Errorf("credits must be positive")
	}
	reasonCode = strings.TrimSpace(reasonCode)
	if reasonCode == "" {
		reasonCode = ReasonManualAdjustment
	}
	idempotencyKey = strings.TrimSpace(idempotencyKey)
	if idempotencyKey == "" {
		idempotencyKey = fmt.Sprintf("manual_adjustment:%d:%s", s.now().UnixNano(), reasonCode)
	}

	var grant models.CreditGrant
	created := false
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var ledger models.CreditLedger
		if err := tx.Where("idempotency_key = ? AND direction = ?", idempotencyKey, LedgerDirectionGrant).
			First(&ledger).Error; err == nil {
			if ledger.GrantID != nil {
				return tx.First(&grant, *ledger.GrantID).Error
			}
			return nil
		} else if err != gorm.ErrRecordNotFound {
			return err
		}

		now := s.now()
		grant = models.CreditGrant{
			UserID:            subject.UserID,
			GuestDeviceIDHash: strings.TrimSpace(subject.GuestDeviceIDHash),
			Source:            "manual_adjustment",
			CreditsGranted:    credits,
			CreditsRemaining:  credits,
			ValidFrom:         now,
			ExpiresAt:         expiresAt,
		}
		if err := tx.Create(&grant).Error; err != nil {
			return err
		}
		created = true
		return createGrantLedger(tx, grant, LedgerDirectionGrant, credits, reasonCode, idempotencyKey)
	})
	return grant, created, err
}

func (s *CreditService) EnsureLoggedInFreeTrialGrant(userID uint) (models.CreditGrant, bool, error) {
	if userID == 0 {
		return models.CreditGrant{}, false, fmt.Errorf("user id is required")
	}

	var grant models.CreditGrant
	created := false
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var err error
		grant, created, err = s.ensureLoggedInFreeTrialGrantTx(tx, userID)
		return err
	})
	if err != nil {
		if lookupErr := s.db.Where("user_id = ? AND source = ?", userID, GrantSourceFreeTrial).First(&grant).Error; lookupErr == nil {
			return grant, false, nil
		}
		return models.CreditGrant{}, false, err
	}

	return grant, created, nil
}

func (s *CreditService) EnsureLoggedInFreeTrialGrantTx(tx *gorm.DB, userID uint) (models.CreditGrant, bool, error) {
	if userID == 0 {
		return models.CreditGrant{}, false, fmt.Errorf("user id is required")
	}
	return s.ensureLoggedInFreeTrialGrantTx(tx, userID)
}

func (s *CreditService) ensureLoggedInFreeTrialGrantTx(tx *gorm.DB, userID uint) (models.CreditGrant, bool, error) {
	var grant models.CreditGrant
	if err := tx.Where("user_id = ? AND source = ?", userID, GrantSourceFreeTrial).
		First(&grant).Error; err == nil {
		return grant, false, nil
	} else if err != gorm.ErrRecordNotFound {
		return models.CreditGrant{}, false, err
	}

	now := s.now()
	expiresAt := now.Add(TrialDuration)
	grant = models.CreditGrant{
		UserID:           &userID,
		Source:           GrantSourceFreeTrial,
		CreditsGranted:   LoggedInFreeTrialCredits,
		CreditsRemaining: LoggedInFreeTrialCredits,
		ValidFrom:        now,
		ExpiresAt:        &expiresAt,
	}
	if err := tx.Create(&grant).Error; err != nil {
		return models.CreditGrant{}, false, err
	}
	if err := createGrantLedger(tx, grant, LedgerDirectionGrant, LoggedInFreeTrialCredits, ReasonFreeTrial, fmt.Sprintf("free_trial:user:%d", userID)); err != nil {
		return models.CreditGrant{}, false, err
	}
	return grant, true, nil
}

// GuestTrialsPerNetworkPerDay caps how many new guest installs on one network
// get the guest trial in a rolling day (SECA-2). The trial is per device id,
// and a device id is whatever the app sends, so without a cap anyone could
// mint new ids and collect 300 credits for each. A guest over the cap is
// still let in, with no trial: every free feature works, AI reads point them
// at signing in (which has its own trial, tied to a Google account), and the
// trial is granted on a later visit once their network is under the cap
// again. Zero turns the cap off.
//
// Negative means "not set here": the first use reads
// GUEST_TRIALS_PER_NETWORK_PER_DAY (0-1000, default 5). That is after main has
// loaded .env, which a package-level read would run before. Tests set it.
var GuestTrialsPerNetworkPerDay = -1

var guestTrialCapFromEnv sync.Once

func guestTrialsPerNetworkPerDay() int {
	guestTrialCapFromEnv.Do(func() {
		if GuestTrialsPerNetworkPerDay >= 0 {
			return
		}
		const fallback = 5
		GuestTrialsPerNetworkPerDay = fallback
		raw := strings.TrimSpace(os.Getenv("GUEST_TRIALS_PER_NETWORK_PER_DAY"))
		if raw == "" {
			return
		}
		value, err := strconv.Atoi(raw)
		if err != nil || value < 0 || value > 1000 {
			log.Printf("GUEST_TRIALS_PER_NETWORK_PER_DAY=%q is not a number from 0 to 1000; using %d", raw, fallback)
			return
		}
		GuestTrialsPerNetworkPerDay = value
	})
	return GuestTrialsPerNetworkPerDay
}

const guestTrialNetworkWindow = 24 * time.Hour

// GuestNetworkKey is the network a request came from, for counting guest
// trials: an IPv4 address as it is, an IPv6 address cut to its /64, the block
// a single home or phone is handed (one device can walk a whole /64).
func GuestNetworkKey(ip string) string {
	ip = strings.TrimSpace(ip)
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	addr = addr.Unmap()
	if addr.Is4() {
		return addr.String()
	}
	prefix, err := addr.Prefix(64)
	if err != nil {
		return ip
	}
	return prefix.String()
}

// guestTrialBlockMultiple is how many times the per-network cap one wider
// block may take: an IPv6 /48. A home fibre line is often handed a /56 and a
// cheap server a /48, and a /64 cap alone would let either walk its /64s.
const guestTrialBlockMultiple = 4

// GuestNetworkBlockKey is the wider block a network sits in, for the second
// cap: an IPv6 address cut to its /48. An IPv4 address is its own block.
func GuestNetworkBlockKey(ip string) string {
	ip = strings.TrimSpace(ip)
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	addr = addr.Unmap()
	if addr.Is4() {
		return addr.String()
	}
	prefix, err := addr.Prefix(48)
	if err != nil {
		return ip
	}
	return prefix.String()
}

// guestTrialNetworkFull says whether the network, or the block it sits in,
// has had its share of guest trials in the last day. It counts usage keys by
// when they were granted a trial, not grants: a guest can delete their
// account, which deletes their grants, and that must not hand the place back
// (deleteUserData keeps the hash-only key). On Postgres it holds a lock on
// the block until the transaction ends, so two installs arriving together
// can't both take the last place.
// Which cap refused a guest trial, for the guest_trial_capped log line.
const (
	guestTrialCapNetwork = "network"
	guestTrialCapBlock   = "block"
)

// guestTrialNetworkFull says which cap, if any, is full for this guest's
// network: "" (room), guestTrialCapNetwork or guestTrialCapBlock.
func guestTrialNetworkFull(tx *gorm.DB, networkHash, blockHash string, guestKeyID uint, now time.Time) (string, error) {
	limit := guestTrialsPerNetworkPerDay()
	if limit <= 0 || networkHash == "" {
		return "", nil
	}
	if blockHash == "" {
		blockHash = networkHash
	}
	if tx.Dialector.Name() == "postgres" {
		if err := tx.Exec("SELECT pg_advisory_xact_lock(?, hashtext(?))", creditLockNamespace, "guest_network:"+blockHash).Error; err != nil {
			return "", err
		}
	}
	since := now.Add(-guestTrialNetworkWindow)
	var onNetwork int64
	if err := tx.Model(&models.GuestUsageKey{}).
		Where("ip_hash = ? AND id <> ? AND trial_granted_at >= ?", networkHash, guestKeyID, since).
		Count(&onNetwork).Error; err != nil {
		return "", err
	}
	if onNetwork >= int64(limit) {
		return guestTrialCapNetwork, nil
	}
	if blockHash == networkHash {
		return "", nil
	}
	var inBlock int64
	if err := tx.Model(&models.GuestUsageKey{}).
		Where("block_hash = ? AND id <> ? AND trial_granted_at >= ?", blockHash, guestKeyID, since).
		Count(&inBlock).Error; err != nil {
		return "", err
	}
	if inBlock >= int64(limit*guestTrialBlockMultiple) {
		return guestTrialCapBlock, nil
	}
	return "", nil
}

func (s *CreditService) EnsureGuestTrialGrant(deviceID, ip string) (models.CreditGrant, bool, error) {
	return s.EnsureGuestTrialGrantForHash(HashUsageKey(deviceID), ip)
}

// guestTrialRetryEvery is how often a guest's status read may try the trial
// again while their network is full.
const guestTrialRetryEvery = 10 * time.Minute

// RetryGuestTrialGrant is the later try for a guest who got no trial because
// their network was full when they arrived. Only such a guest is tried: a
// device that ever had a trial (even one since used up, expired, purged or
// moved to an account) never gets a second, and one with no usage key yet is
// left to its next guest sign-in. At most once every ten minutes, so a status
// read is a single row read for everybody else.
func (s *CreditService) RetryGuestTrialGrant(deviceHash, ip string) (bool, error) {
	if deviceHash == "" {
		return false, nil
	}
	var guestKey models.GuestUsageKey
	result := s.db.Where("guest_device_id_hash = ?", deviceHash).Limit(1).Find(&guestKey)
	if result.Error != nil || result.RowsAffected == 0 {
		return false, result.Error
	}
	if guestKey.TrialGrantedAt != nil || guestKey.TrialGrantID != nil || s.now().Sub(guestKey.LastSeenAt) < guestTrialRetryEvery {
		return false, nil
	}
	_, created, err := s.EnsureGuestTrialGrantForHash(deviceHash, ip)
	return created, err
}

// EnsureGuestTrialGrantForHash is EnsureGuestTrialGrant for a device already
// hashed, as a guest's credit subject carries it.
func (s *CreditService) EnsureGuestTrialGrantForHash(deviceHash, ip string) (models.CreditGrant, bool, error) {
	if deviceHash == "" {
		return models.CreditGrant{}, false, nil
	}
	// The network, not the exact address: see GuestNetworkKey.
	ipHash := HashUsageKey(GuestNetworkKey(ip))
	blockHash := HashUsageKey(GuestNetworkBlockKey(ip))

	var grant models.CreditGrant
	created := false
	err := s.db.Transaction(func(tx *gorm.DB) error {
		now := s.now()
		var guestKey models.GuestUsageKey
		if err := tx.Where("guest_device_id_hash = ?", deviceHash).First(&guestKey).Error; err == nil {
			updates := map[string]any{"last_seen_at": now}
			// Once a trial is granted, the key stays on the network it was
			// granted on: that is what the cap counts. Moving it on a later
			// visit from another address would free the place it took.
			if ipHash != "" && guestKey.TrialGrantedAt == nil && guestKey.TrialGrantID == nil {
				updates["ip_hash"], updates["block_hash"] = ipHash, blockHash
				guestKey.IPHash, guestKey.BlockHash = ipHash, blockHash
			}
			if err := tx.Model(&guestKey).Updates(updates).Error; err != nil {
				return err
			}
		} else if err == gorm.ErrRecordNotFound {
			guestKey = models.GuestUsageKey{
				GuestDeviceIDHash: deviceHash,
				IPHash:            ipHash,
				BlockHash:         blockHash,
				FirstSeenAt:       now,
				LastSeenAt:        now,
			}
			if err := tx.Create(&guestKey).Error; err != nil {
				return err
			}
		} else {
			return err
		}

		if err := tx.Where("guest_device_id_hash = ? AND source = ?", deviceHash, GrantSourceFreeTrial).
			First(&grant).Error; err == nil {
			updates := map[string]any{}
			if guestKey.TrialGrantID == nil {
				updates["trial_grant_id"] = grant.ID
			}
			if guestKey.TrialGrantedAt == nil {
				updates["trial_granted_at"] = grant.ValidFrom
			}
			if len(updates) > 0 {
				if err := tx.Model(&guestKey).Updates(updates).Error; err != nil {
					return err
				}
			}
			return nil
		} else if err != gorm.ErrRecordNotFound {
			return err
		}

		// One trial per device: a key that had one (since used up, purged
		// with the guest's old usage, or moved to an account on sign-in)
		// doesn't get another.
		if guestKey.TrialGrantedAt != nil {
			grant = models.CreditGrant{}
			return nil
		}

		capped, err := guestTrialNetworkFull(tx, guestKey.IPHash, guestKey.BlockHash, guestKey.ID, now)
		if err != nil {
			return err
		}
		if capped != "" {
			// Counted in the logs so a carrier-wide cap (CGNAT, a shared
			// IPv6 /48) shows up after a marketing push. No address or
			// device id: only which cap, and the limit in force.
			logStructured("guest_trial_capped", map[string]any{
				"cap":   capped,
				"limit": guestTrialsPerNetworkPerDay(),
			})
			grant = models.CreditGrant{}
			return nil
		}

		expiresAt := now.Add(TrialDuration)
		grant = models.CreditGrant{
			GuestDeviceIDHash: deviceHash,
			Source:            GrantSourceFreeTrial,
			CreditsGranted:    GuestTrialCredits,
			CreditsRemaining:  GuestTrialCredits,
			ValidFrom:         now,
			ExpiresAt:         &expiresAt,
		}
		if err := tx.Create(&grant).Error; err != nil {
			return err
		}
		if err := tx.Model(&guestKey).Updates(map[string]any{"trial_grant_id": grant.ID, "trial_granted_at": now}).Error; err != nil {
			return err
		}
		created = true
		return createGrantLedger(tx, grant, LedgerDirectionGrant, GuestTrialCredits, ReasonGuestTrial, "free_trial:guest:"+deviceHash)
	})
	if err != nil {
		if lookupErr := s.db.Where("guest_device_id_hash = ? AND source = ?", deviceHash, GrantSourceFreeTrial).First(&grant).Error; lookupErr == nil {
			return grant, false, nil
		}
		return models.CreditGrant{}, false, err
	}

	return grant, created, nil
}

func (s *CreditService) PromoteGuestDeviceToUser(tx *gorm.DB, userID uint, deviceID string) error {
	if userID == 0 {
		return fmt.Errorf("user id is required")
	}
	deviceHash := HashUsageKey(deviceID)
	if deviceHash == "" {
		return nil
	}

	// Everything below moves what the guest owns, and writes balances worked out
	// from what it reads, so guest reads must wait. Only the guest's lock is
	// taken: the caller already holds the user's row, which a request holding
	// the account's lock may need.
	if err := lockCreditSubject(tx, SubjectForGuestHash(deviceHash)); err != nil {
		return err
	}

	// The row lock is for writers that skip the subject lock, such as expiry.
	var guestGrant models.CreditGrant
	if err := forUpdate(tx).Where("guest_device_id_hash = ? AND source = ?", deviceHash, GrantSourceFreeTrial).
		First(&guestGrant).Error; err == nil {
		usedCredits := guestGrant.CreditsGranted - guestGrant.CreditsRemaining
		if usedCredits < 0 {
			usedCredits = 0
		}
		targetGranted := guestGrant.CreditsGranted
		if targetGranted < LoggedInFreeTrialCredits {
			targetGranted = LoggedInFreeTrialCredits
		}
		targetRemaining := targetGranted - usedCredits
		if targetRemaining < 0 {
			targetRemaining = 0
		}
		topUpCredits := targetRemaining - guestGrant.CreditsRemaining
		expiresAt := s.now().Add(TrialDuration)
		updates := map[string]any{
			"user_id":              userID,
			"guest_device_id_hash": "",
			"credits_granted":      targetGranted,
			"credits_remaining":    targetRemaining,
			"expires_at":           expiresAt,
		}
		if err := tx.Model(&guestGrant).Updates(updates).Error; err != nil {
			return err
		}
		guestGrant.UserID = &userID
		guestGrant.GuestDeviceIDHash = ""
		guestGrant.CreditsGranted = targetGranted
		guestGrant.CreditsRemaining = targetRemaining
		guestGrant.ExpiresAt = &expiresAt
		if topUpCredits > 0 {
			if err := createGrantLedger(
				tx,
				guestGrant,
				LedgerDirectionGrant,
				topUpCredits,
				ReasonFreeTrial,
				fmt.Sprintf("free_trial:upgrade:user:%d:guest:%s", userID, deviceHash),
			); err != nil {
				return err
			}
		}
	} else if err != gorm.ErrRecordNotFound {
		return err
	}

	if err := tx.Model(&models.CreditGrant{}).
		Where("guest_device_id_hash = ?", deviceHash).
		Updates(map[string]any{"user_id": userID, "guest_device_id_hash": ""}).Error; err != nil {
		return err
	}
	if err := tx.Model(&models.CreditLedger{}).
		Where("guest_device_id_hash = ?", deviceHash).
		Updates(map[string]any{"user_id": userID, "guest_device_id_hash": ""}).Error; err != nil {
		return err
	}
	if err := tx.Model(&models.AIUsageEvent{}).
		Where("guest_device_id_hash = ?", deviceHash).
		Updates(map[string]any{"user_id": userID, "guest_device_id_hash": ""}).Error; err != nil {
		return err
	}
	if err := promoteGuestDailyUsageToUser(tx, userID, deviceHash); err != nil {
		return err
	}
	if err := tx.Model(&models.AIUsageLimitEvent{}).
		Where("guest_device_id_hash = ?", deviceHash).
		Updates(map[string]any{"user_id": userID, "guest_device_id_hash": ""}).Error; err != nil {
		return err
	}
	if err := tx.Model(&models.AIAbuseBlock{}).
		Where("guest_device_id_hash = ?", deviceHash).
		Updates(map[string]any{"user_id": userID, "guest_device_id_hash": ""}).Error; err != nil {
		return err
	}
	return nil
}

func promoteGuestDailyUsageToUser(tx *gorm.DB, userID uint, deviceHash string) error {
	var guestRows []models.DailyCreditUsage
	if err := forUpdate(tx).Where("guest_device_id_hash = ?", deviceHash).Order("usage_date").Find(&guestRows).Error; err != nil {
		return err
	}
	account := SubjectForUser(userID)
	for _, guestRow := range guestRows {
		// Added to the account's row by the same path a read uses, which also
		// copes with a read on the account's other phone creating that row at
		// this moment. Moving the guest's row instead would break the
		// account's one-row-a-day rule in that case.
		if err := addDailyUsageOn(tx, account, dailyUsageDate(guestRow.UsageDate), guestRow.CreditsUsed); err != nil {
			return err
		}
		if err := tx.Delete(&guestRow).Error; err != nil {
			return err
		}
	}
	return nil
}

// dailyUsageDate is a stored usage_date as YYYY-MM-DD, however the driver
// returned it.
func dailyUsageDate(stored string) string {
	if len(stored) > 10 {
		return stored[:10]
	}
	return stored
}

func (s *CreditService) GrantSubscriptionPeriod(subscription models.UserSubscription, credits int, validFrom, expiresAt time.Time) (models.CreditGrant, bool, error) {
	if subscription.ID == 0 {
		return models.CreditGrant{}, false, fmt.Errorf("subscription id is required")
	}
	if subscription.UserID == 0 {
		return models.CreditGrant{}, false, fmt.Errorf("subscription user id is required")
	}
	if credits <= 0 {
		return models.CreditGrant{}, false, fmt.Errorf("credits must be positive")
	}
	if !expiresAt.After(validFrom) {
		return models.CreditGrant{}, false, fmt.Errorf("subscription grant expiry must be after valid_from")
	}

	var grant models.CreditGrant
	created := false
	err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("subscription_id = ? AND valid_from = ? AND source = ?", subscription.ID, validFrom, GrantSourceSubscriptionPeriod).
			First(&grant).Error; err == nil {
			return nil
		} else if err != gorm.ErrRecordNotFound {
			return err
		}

		expiresAtCopy := expiresAt
		grant = models.CreditGrant{
			UserID:           &subscription.UserID,
			Source:           GrantSourceSubscriptionPeriod,
			CreditsGranted:   credits,
			CreditsRemaining: credits,
			ValidFrom:        validFrom,
			ExpiresAt:        &expiresAtCopy,
			SubscriptionID:   &subscription.ID,
		}
		if err := tx.Create(&grant).Error; err != nil {
			return err
		}
		created = true
		return createGrantLedger(tx, grant, LedgerDirectionGrant, credits, ReasonSubscriptionPeriod, fmt.Sprintf("subscription_period:%d:%s", subscription.ID, validFrom.UTC().Format(time.RFC3339)))
	})
	if err != nil {
		if lookupErr := s.db.Where("subscription_id = ? AND valid_from = ? AND source = ?", subscription.ID, validFrom, GrantSourceSubscriptionPeriod).
			First(&grant).Error; lookupErr == nil {
			return grant, false, nil
		}
		return models.CreditGrant{}, false, err
	}

	return grant, created, nil
}

// RevokeSubscriptionCreditsTx takes back what is left of a refunded pass.
//
// Ending the subscription alone was not enough: the period's grant has its own
// expiry, so its unspent credits stayed spendable after the money went back.
// The pass read "No active plan" with 3,525 credits still on it, while the
// daily cap had already fallen back to the free tier's 50 — "No AI credits
// left today · 3525 total credits left". Only the unspent remainder goes; what
// was used stays used (see applyRefund). A queued renewal on the same
// subscription is revoked with it. Safe to call twice.
//
// The caller must mark the payment refunded in the same transaction: that is
// what tells a read returned later not to give its credits back (see
// revokedGrantReason).
func RevokeSubscriptionCreditsTx(tx *gorm.DB, subscriptionID uint) (int, error) {
	grants := func() *gorm.DB {
		return tx.Where("subscription_id = ? AND source = ?", subscriptionID, GrantSourceSubscriptionPeriod)
	}
	return revokeGrantsTx(tx, grants, ReasonSubscriptionRefunded, "refund:grant:%d")
}

// revokeGrantsTx empties every grant the query selects and returns how many
// credits that took. Each balance is read under a row lock and written from
// that read, so a charge or a return made at the same moment is waited for,
// never skipped over.
//
// The owners' subject locks come first. A returned read locks its grants one at
// a time, in the reverse of the order used here, so without them the two could
// deadlock. This is the one place the subject lock is not the transaction's
// first: both callers already hold the payment or subscription row, which
// nothing holding a subject lock ever writes or locks.
func revokeGrantsTx(tx *gorm.DB, grantQuery func() *gorm.DB, reasonCode, keyFormat string) (int, error) {
	var userIDs []uint
	if err := grantQuery().Model(&models.CreditGrant{}).Where("user_id IS NOT NULL").
		Distinct("user_id").Order("user_id").Pluck("user_id", &userIDs).Error; err != nil {
		return 0, err
	}
	for _, userID := range userIDs {
		if err := lockCreditSubject(tx, SubjectForUser(userID)); err != nil {
			return 0, err
		}
	}

	// Empty grants are locked too: one may be about to get a read back from a
	// writer that skips the subject lock.
	var grants []models.CreditGrant
	if err := spendingOrder(forUpdate(grantQuery())).Find(&grants).Error; err != nil {
		return 0, err
	}
	revoked := 0
	for _, grant := range grants {
		remaining := grant.CreditsRemaining
		if remaining <= 0 {
			continue
		}
		if err := tx.Model(&models.CreditGrant{}).Where("id = ?", grant.ID).
			Update("credits_remaining", 0).Error; err != nil {
			return revoked, err
		}
		grant.CreditsRemaining = 0
		if err := createGrantLedger(tx, grant, LedgerDirectionExpiry, remaining, reasonCode, fmt.Sprintf(keyFormat, grant.ID)); err != nil {
			return revoked, err
		}
		revoked += remaining
	}
	return revoked, nil
}

// revokedGrantReason says why a grant's credits were taken back, or "" if they
// never were. It reads what the two revocations leave behind, because a grant
// that was already empty at the time gets no ledger row of its own: a refund
// leaves the payment refunded, a gift revoke leaves the gifted pass cancelled.
func revokedGrantReason(tx *gorm.DB, grant models.CreditGrant) (string, error) {
	if grant.SubscriptionID == nil {
		return "", nil
	}
	var gifts int64
	if err := tx.Model(&models.UserSubscription{}).
		Where("id = ? AND provider = ? AND status = ?", *grant.SubscriptionID, GiftPassProvider, "cancelled").
		Count(&gifts).Error; err != nil {
		return "", err
	}
	if gifts > 0 {
		return ReasonGiftPassRevoked, nil
	}
	if grant.Source != GrantSourceSubscriptionPeriod {
		return "", nil
	}
	var refunds int64
	if err := tx.Model(&models.Payment{}).
		Where("subscription_id = ? AND status = ?", *grant.SubscriptionID, models.PaymentStatusRefunded).
		Count(&refunds).Error; err != nil {
		return "", err
	}
	if refunds > 0 {
		return ReasonSubscriptionRefunded, nil
	}
	return "", nil
}

// ExpireCredits empties every grant past its end. Each grant is emptied in a
// transaction of its own, so the job never holds one grant while waiting for
// another: holding many, as one long transaction did, could deadlock with a
// refund or a pass revoke taking the same grants in another order. The grant
// is locked and read again first, so a charge or a return still open on it is
// waited for and whatever it leaves is taken.
func (s *CreditService) ExpireCredits() (int, error) {
	now := s.now()
	var due []uint
	if err := s.db.Model(&models.CreditGrant{}).
		Where("expires_at IS NOT NULL AND expires_at <= ? AND credits_remaining > 0", now).
		Order("id").Pluck("id", &due).Error; err != nil {
		return 0, err
	}
	expiredCount := 0
	var failed error
	for _, id := range due {
		expired := false
		err := s.db.Transaction(func(tx *gorm.DB) error {
			var grant models.CreditGrant
			err := forUpdate(tx).
				Where("id = ? AND expires_at IS NOT NULL AND expires_at <= ? AND credits_remaining > 0", id, now).
				First(&grant).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			remaining := grant.CreditsRemaining
			if err := tx.Model(&models.CreditGrant{}).Where("id = ?", grant.ID).
				Update("credits_remaining", 0).Error; err != nil {
				return err
			}
			grant.CreditsRemaining = 0
			if err := createGrantLedger(tx, grant, LedgerDirectionExpiry, remaining, ReasonGrantExpiry, fmt.Sprintf("expiry:grant:%d", grant.ID)); err != nil {
				return err
			}
			expired = true
			return nil
		})
		// One grant that cannot be expired must not hold up the rest.
		if err != nil {
			failed = errors.Join(failed, fmt.Errorf("grant %d: %w", id, err))
			continue
		}
		if expired {
			expiredCount++
		}
	}
	return expiredCount, failed
}

func (s *CreditService) PurgeAnonymousGuestUsage(retention time.Duration) (AnonymousGuestRetentionResult, error) {
	if retention <= 0 {
		return AnonymousGuestRetentionResult{}, fmt.Errorf("retention must be positive")
	}
	if _, err := ForgetGuestTrialNetworks(s.db, s.now()); err != nil {
		return AnonymousGuestRetentionResult{}, err
	}
	return s.PurgeAnonymousGuestUsageBefore(s.now().Add(-retention))
}

// ForgetGuestTrialNetworks blanks the network hashes of usage keys whose
// trial is older than the cap's window. The cap only counts the last day, and
// a granted key's network never changes again, so they serve nothing after
// it. An IPv4 address hashed without a salt is easy to reverse, so they
// aren't kept longer than they are needed, for anyone, including a guest
// who deleted their account. The trial itself (trial_granted_at) stays.
func ForgetGuestTrialNetworks(db *gorm.DB, now time.Time) (int64, error) {
	result := db.Model(&models.GuestUsageKey{}).
		Where("trial_granted_at < ? AND (ip_hash <> '' OR block_hash <> '')", now.Add(-guestTrialNetworkWindow)).
		Updates(map[string]any{"ip_hash": "", "block_hash": ""})
	return result.RowsAffected, result.Error
}

func (s *CreditService) PurgeAnonymousGuestUsageBefore(cutoff time.Time) (AnonymousGuestRetentionResult, error) {
	cutoff = cutoff.UTC()
	cutoffDate := cutoff.Format("2006-01-02")
	result := AnonymousGuestRetentionResult{}

	err := s.db.Transaction(func(tx *gorm.DB) error {
		var oldGuestHashes []string
		if err := tx.Model(&models.GuestUsageKey{}).
			Where("last_seen_at < ?", cutoff).
			Pluck("guest_device_id_hash", &oldGuestHashes).Error; err != nil {
			return err
		}

		guestLedger := tx.Where("user_id IS NULL AND guest_device_id_hash <> '' AND created_at < ?", cutoff)
		if len(oldGuestHashes) > 0 {
			guestLedger = guestLedger.Or("user_id IS NULL AND guest_device_id_hash IN ?", oldGuestHashes)
		}
		deleted, err := deleteRows(guestLedger, &models.CreditLedger{})
		if err != nil {
			return fmt.Errorf("purge anonymous guest credit ledger: %w", err)
		}
		result.CreditLedger = deleted

		guestUsage := tx.Where("user_id IS NULL AND guest_device_id_hash <> '' AND started_at < ?", cutoff)
		if len(oldGuestHashes) > 0 {
			guestUsage = guestUsage.Or("user_id IS NULL AND guest_device_id_hash IN ?", oldGuestHashes)
		}
		deleted, err = deleteRows(guestUsage, &models.AIUsageEvent{})
		if err != nil {
			return fmt.Errorf("purge anonymous guest ai usage events: %w", err)
		}
		result.AIUsageEvents = deleted

		guestLimitEvents := tx.Where("user_id IS NULL AND guest_device_id_hash <> '' AND created_at < ?", cutoff)
		if len(oldGuestHashes) > 0 {
			guestLimitEvents = guestLimitEvents.Or("user_id IS NULL AND guest_device_id_hash IN ?", oldGuestHashes)
		}
		deleted, err = deleteRows(guestLimitEvents, &models.AIUsageLimitEvent{})
		if err != nil {
			return fmt.Errorf("purge anonymous guest ai usage limit events: %w", err)
		}
		result.AIUsageLimitEvents = deleted

		guestDailyUsage := tx.Where("user_id IS NULL AND guest_device_id_hash <> '' AND usage_date < ?", cutoffDate)
		if len(oldGuestHashes) > 0 {
			guestDailyUsage = guestDailyUsage.Or("user_id IS NULL AND guest_device_id_hash IN ?", oldGuestHashes)
		}
		deleted, err = deleteRows(guestDailyUsage, &models.DailyCreditUsage{})
		if err != nil {
			return fmt.Errorf("purge anonymous guest daily usage: %w", err)
		}
		result.DailyCreditUsage = deleted

		guestKeys := tx.Where("last_seen_at < ?", cutoff)
		deleted, err = deleteRows(guestKeys, &models.GuestUsageKey{})
		if err != nil {
			return fmt.Errorf("purge anonymous guest usage keys: %w", err)
		}
		result.GuestUsageKeys = deleted

		guestGrants := tx.Where("user_id IS NULL AND guest_device_id_hash <> '' AND expires_at IS NOT NULL AND expires_at < ?", cutoff)
		if len(oldGuestHashes) > 0 {
			guestGrants = guestGrants.Or("user_id IS NULL AND guest_device_id_hash IN ?", oldGuestHashes)
		}
		deleted, err = deleteRows(guestGrants, &models.CreditGrant{})
		if err != nil {
			return fmt.Errorf("purge anonymous guest credit grants: %w", err)
		}
		result.CreditGrants = deleted

		return nil
	})
	return result, err
}

// lockCreditSubject makes one subject's credit changes take turns until the
// transaction ends. Reading the balance, the daily count or an event's status
// and then writing is only safe while this is held: row locks alone let a
// second request pass the daily limit on a count read before the first one
// finished.
//
// It must be the first lock the transaction takes, except as revokeGrantsTx
// explains. A transaction that takes two takes a guest's before an account's.
// Everything that holds it then locks rows in an order no other holder for that
// subject can cross, so two requests from one person cannot deadlock. SQLite,
// used only by tests, runs one transaction at a time and needs none.
func lockCreditSubject(tx *gorm.DB, subject CreditSubject) error {
	if tx.Dialector.Name() != "postgres" {
		return nil
	}
	return tx.Exec("SELECT pg_advisory_xact_lock(?, hashtext(?))", creditLockNamespace, creditLockKey(subject)).Error
}

func creditLockKey(subject CreditSubject) string {
	if subject.UserID != nil {
		return fmt.Sprintf("user:%d", *subject.UserID)
	}
	return "guest:" + strings.TrimSpace(subject.GuestDeviceIDHash)
}

// forUpdate locks the rows a query reads until the transaction ends. SQLite
// has no such clause, and needs none.
func forUpdate(tx *gorm.DB) *gorm.DB {
	if tx.Dialector.Name() == "sqlite" {
		return tx
	}
	return tx.Clauses(clause.Locking{Strength: "UPDATE"})
}

// spendingOrder is the order grants are spent in, and so the order every
// transaction that locks several of them takes them in.
func spendingOrder(query *gorm.DB) *gorm.DB {
	return query.
		Order("CASE WHEN expires_at IS NULL THEN 1 ELSE 0 END").
		Order("expires_at ASC").
		Order("valid_from ASC").
		Order("id ASC")
}

// lockUsageEvent locks the event's subject, then loads the event. The first
// read only finds whose it is: another settlement may finish while this one
// waits, so the status must come from the second. A guest signing in may also
// have moved the event to their account in between; the account's lock is then
// the one its other settlements take, so it is taken too. That happens once at
// most, as an account's events never move again.
func lockUsageEvent(tx *gorm.DB, eventID uint, event *models.AIUsageEvent) error {
	var owner models.AIUsageEvent
	if err := tx.Select("user_id", "guest_device_id_hash").First(&owner, eventID).Error; err != nil {
		return err
	}
	subject := subjectFromEvent(owner)
	for {
		if err := lockCreditSubject(tx, subject); err != nil {
			return err
		}
		*event = models.AIUsageEvent{}
		if err := tx.First(event, eventID).Error; err != nil {
			return err
		}
		current := subjectFromEvent(*event)
		if creditLockKey(current) == creditLockKey(subject) {
			return nil
		}
		subject = current
	}
}

// checkAllowanceTx only reads. A caller that goes on to debit must already
// hold lockCreditSubject, or the answer can be stale by the time it acts.
func (s *CreditService) checkAllowanceTx(tx *gorm.DB, subject CreditSubject, actionCode ai.ActionCode) (AllowanceResult, error) {
	if !subject.valid() {
		return AllowanceResult{Allowed: false, Reason: AllowanceSubjectRequired}, nil
	}
	action, err := s.registry.RequireImplemented(actionCode)
	if err != nil {
		return AllowanceResult{}, err
	}

	now := s.now()
	result := AllowanceResult{
		Action:          action,
		RequiredCredits: action.DefaultCredits,
		Reason:          AllowanceAllowed,
	}

	if subject.isGuest() && !action.GuestAllowed {
		result.Reason = AllowanceGuestNotAllowed
		return result, nil
	}

	plan, subscription, paidActive, err := activePlanForSubject(tx, subject, now)
	if err != nil {
		return AllowanceResult{}, err
	}
	result.PaidPlanActive = paidActive
	if paidActive {
		result.PlanCode = plan.Code
		result.CurrentSubscriptionID = &subscription.ID
	}
	if action.PaidPlanRequired && !paidActive {
		result.Reason = AllowanceFeatureLocked
		return result, nil
	}

	dailyLimit := dailyLimitForSubject(subject, plan, paidActive)
	usedToday, err := dailyCreditsUsed(tx, subject, now)
	if err != nil {
		return AllowanceResult{}, err
	}
	available, err := availableCredits(tx, subject, now)
	if err != nil {
		return AllowanceResult{}, err
	}

	result.DailyLimit = dailyLimit
	result.UsedToday = usedToday
	result.AvailableCredits = available
	result.DailyRemaining = dailyLimit - usedToday
	if result.DailyRemaining < 0 {
		result.DailyRemaining = 0
	}

	if dailyLimit > 0 && result.DailyRemaining < result.RequiredCredits {
		result.Reason = AllowanceDailyLimitReached
		return result, nil
	}
	if available < result.RequiredCredits {
		result.Reason = AllowanceInsufficientCredits
		return result, nil
	}

	result.Allowed = true
	return result, nil
}

func activePlanForSubject(tx *gorm.DB, subject CreditSubject, now time.Time) (models.Plan, models.UserSubscription, bool, error) {
	if subject.UserID == nil {
		return models.Plan{}, models.UserSubscription{}, false, nil
	}
	var subscription models.UserSubscription
	err := tx.Preload("Plan").
		Where(
			"user_id = ? AND status IN ? AND current_period_start <= ? AND current_period_end > ?",
			*subject.UserID,
			[]string{"trialing", "active"},
			now,
			now,
		).
		Order("current_period_end DESC").
		First(&subscription).Error
	if err == gorm.ErrRecordNotFound {
		return models.Plan{}, models.UserSubscription{}, false, nil
	}
	if err != nil {
		return models.Plan{}, models.UserSubscription{}, false, err
	}
	return subscription.Plan, subscription, true, nil
}

func dailyLimitForSubject(subject CreditSubject, plan models.Plan, paidActive bool) int {
	if paidActive && plan.DailyCreditLimit > 0 {
		return plan.DailyCreditLimit
	}
	if subject.isGuest() {
		return GuestDailyLimit
	}
	return LoggedInFreeDailyLimit
}

func availableCredits(tx *gorm.DB, subject CreditSubject, now time.Time) (int, error) {
	query := tx.Model(&models.CreditGrant{}).
		Where("valid_from <= ? AND (expires_at IS NULL OR expires_at > ?) AND credits_remaining > 0", now, now)
	query = scopeGrants(query, subject)

	var total int
	if err := query.Select("COALESCE(SUM(credits_remaining), 0)").Scan(&total).Error; err != nil {
		return 0, err
	}
	return total, nil
}

func dailyCreditsUsed(tx *gorm.DB, subject CreditSubject, now time.Time) (int, error) {
	var usage models.DailyCreditUsage
	query := tx.Where("usage_date = ?", now.Format("2006-01-02"))
	query = scopeDailyUsage(query, subject)
	if err := query.First(&usage).Error; err == nil {
		return usage.CreditsUsed, nil
	} else if err != gorm.ErrRecordNotFound {
		return 0, err
	}
	return 0, nil
}

func debitAvailableGrants(tx *gorm.DB, subject CreditSubject, credits int, reasonCode, idempotencyKey string, eventID *uint, now time.Time) error {
	if credits <= 0 {
		return nil
	}
	var grants []models.CreditGrant
	query := tx.Where("valid_from <= ? AND (expires_at IS NULL OR expires_at > ?) AND credits_remaining > 0", now, now)
	query = scopeGrants(query, subject)
	if err := spendingOrder(forUpdate(query)).Find(&grants).Error; err != nil {
		return err
	}

	remaining := credits
	for _, grant := range grants {
		if remaining <= 0 {
			break
		}
		take := grant.CreditsRemaining
		if take > remaining {
			take = remaining
		}
		result := tx.Model(&models.CreditGrant{}).
			Where("id = ? AND credits_remaining >= ?", grant.ID, take).
			Update("credits_remaining", gorm.Expr("credits_remaining - ?", take))
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return fmt.Errorf("%w: a grant balance changed during reservation", errCreditsRanShort)
		}
		balanceAfter := grant.CreditsRemaining - take
		if err := createLedger(tx, models.CreditLedger{
			UserID:            grant.UserID,
			GuestDeviceIDHash: grant.GuestDeviceIDHash,
			GrantID:           &grant.ID,
			Direction:         LedgerDirectionDebit,
			Credits:           take,
			BalanceAfter:      balanceAfter,
			ReasonCode:        reasonCode,
			IdempotencyKey:    idempotencyKey,
			AIUsageEventID:    eventID,
		}); err != nil {
			return err
		}
		remaining -= take
	}
	if remaining > 0 {
		return errCreditsRanShort
	}
	return nil
}

func refundEventCredits(tx *gorm.DB, event models.AIUsageEvent, credits int, reasonCode string, now time.Time) error {
	if credits <= 0 {
		return nil
	}
	var debits []models.CreditLedger
	if err := tx.Where("ai_usage_event_id = ? AND direction = ?", event.ID, LedgerDirectionDebit).
		Order("id DESC").
		Find(&debits).Error; err != nil {
		return err
	}
	remaining := credits
	for _, debit := range debits {
		if remaining <= 0 {
			break
		}
		refunded, err := refundedCreditsForDebit(tx, debit)
		if err != nil {
			return err
		}
		refundable := debit.Credits - refunded
		if refundable <= 0 {
			continue
		}
		refund := refundable
		if refund > remaining {
			refund = remaining
		}

		var grant models.CreditGrant
		if debit.GrantID == nil {
			return fmt.Errorf("debit ledger missing grant id")
		}
		// Locked, so that nothing changes the balance between this read and
		// the write below, including writers that skip the subject lock.
		if err := forUpdate(tx).First(&grant, *debit.GrantID).Error; err != nil {
			return err
		}
		newBalance := grant.CreditsRemaining + refund
		if newBalance > grant.CreditsGranted {
			newBalance = grant.CreditsGranted
			refund = newBalance - grant.CreditsRemaining
		}
		if refund <= 0 {
			continue
		}
		revokedReason, err := revokedGrantReason(tx, grant)
		if err != nil {
			return err
		}
		// An expired grant is closed the same way: the expiry job may already
		// have emptied it, and its one expiry row per grant cannot be written
		// a second time.
		if revokedReason == "" && grant.ExpiresAt != nil && !grant.ExpiresAt.After(now) {
			revokedReason = ReasonGrantExpiry
		}
		// A revoked or expired grant keeps its balance. The read is still
		// returned in the ledger, so it counts as not charged, and a second
		// row takes the credits straight back.
		balanceAfter := newBalance
		if revokedReason != "" {
			balanceAfter = grant.CreditsRemaining
		}
		if revokedReason == "" {
			if err := tx.Model(&models.CreditGrant{}).Where("id = ?", grant.ID).
				Update("credits_remaining", newBalance).Error; err != nil {
				return err
			}
		}
		if err := createLedger(tx, models.CreditLedger{
			UserID:            grant.UserID,
			GuestDeviceIDHash: grant.GuestDeviceIDHash,
			GrantID:           &grant.ID,
			Direction:         LedgerDirectionRefund,
			Credits:           refund,
			BalanceAfter:      balanceAfter,
			ReasonCode:        reasonCode,
			IdempotencyKey:    debit.IdempotencyKey + ":refund",
			AIUsageEventID:    &event.ID,
		}); err != nil {
			return err
		}
		if revokedReason != "" {
			if err := createLedger(tx, models.CreditLedger{
				UserID:            grant.UserID,
				GuestDeviceIDHash: grant.GuestDeviceIDHash,
				GrantID:           &grant.ID,
				Direction:         LedgerDirectionExpiry,
				Credits:           refund,
				BalanceAfter:      grant.CreditsRemaining,
				ReasonCode:        revokedReason,
				IdempotencyKey:    debit.IdempotencyKey + ":revoked",
				AIUsageEventID:    &event.ID,
			}); err != nil {
				return err
			}
		}
		remaining -= refund
	}
	if remaining > 0 {
		return fmt.Errorf("unable to refund all reserved credits")
	}
	return nil
}

func refundedCreditsForDebit(tx *gorm.DB, debit models.CreditLedger) (int, error) {
	if debit.GrantID == nil {
		return 0, nil
	}
	var total int
	err := tx.Model(&models.CreditLedger{}).
		Where(
			"ai_usage_event_id = ? AND grant_id = ? AND direction = ? AND idempotency_key = ?",
			debit.AIUsageEventID,
			*debit.GrantID,
			LedgerDirectionRefund,
			debit.IdempotencyKey+":refund",
		).
		Select("COALESCE(SUM(credits), 0)").
		Scan(&total).Error
	return total, err
}

// adjustDailyUsage adds delta to the subject's count for that day, never below
// zero. The database does the arithmetic, so no change is lost to another
// writer, and losing the race to create the day's row turns into an update.
func adjustDailyUsage(tx *gorm.DB, subject CreditSubject, at time.Time, delta int) error {
	return addDailyUsageOn(tx, subject, at.UTC().Format("2006-01-02"), delta)
}

// addDailyUsageOn adds delta to the subject's count for usageDate
// (YYYY-MM-DD), creating the row if there is none.
func addDailyUsageOn(tx *gorm.DB, subject CreditSubject, usageDate string, delta int) error {
	if delta == 0 {
		return nil
	}
	add := func() (int64, error) {
		query := tx.Model(&models.DailyCreditUsage{}).Where("usage_date = ?", usageDate)
		result := scopeDailyUsage(query, subject).Update(
			"credits_used",
			gorm.Expr("CASE WHEN credits_used + ? < 0 THEN 0 ELSE credits_used + ? END", delta, delta),
		)
		return result.RowsAffected, result.Error
	}
	if updated, err := add(); err != nil || updated > 0 {
		return err
	}
	usage := models.DailyCreditUsage{
		UserID:            subject.UserID,
		GuestDeviceIDHash: strings.TrimSpace(subject.GuestDeviceIDHash),
		UsageDate:         usageDate,
		CreditsUsed:       max(delta, 0),
	}
	created := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&usage)
	if created.Error != nil || created.RowsAffected > 0 {
		return created.Error
	}
	updated, err := add()
	if err == nil && updated == 0 {
		return fmt.Errorf("daily credit usage row could not be created or updated")
	}
	return err
}

func findUsageEventByIdempotency(tx *gorm.DB, subject CreditSubject, idempotencyKey string) (models.AIUsageEvent, bool, error) {
	var event models.AIUsageEvent
	query := tx.Where("idempotency_key = ?", idempotencyKey)
	query = scopeUsageEvents(query, subject)
	if err := query.First(&event).Error; err == nil {
		return event, true, nil
	} else if err != gorm.ErrRecordNotFound {
		return models.AIUsageEvent{}, false, err
	}
	return models.AIUsageEvent{}, false, nil
}

func scopeGrants(query *gorm.DB, subject CreditSubject) *gorm.DB {
	if subject.UserID != nil {
		return query.Where("user_id = ?", *subject.UserID)
	}
	return query.Where("guest_device_id_hash = ?", strings.TrimSpace(subject.GuestDeviceIDHash))
}

func scopeDailyUsage(query *gorm.DB, subject CreditSubject) *gorm.DB {
	if subject.UserID != nil {
		return query.Where("user_id = ?", *subject.UserID)
	}
	return query.Where("guest_device_id_hash = ?", strings.TrimSpace(subject.GuestDeviceIDHash))
}

func scopeUsageEvents(query *gorm.DB, subject CreditSubject) *gorm.DB {
	if subject.UserID != nil {
		return query.Where("user_id = ?", *subject.UserID)
	}
	return query.Where("guest_device_id_hash = ?", strings.TrimSpace(subject.GuestDeviceIDHash))
}

func subjectFromEvent(event models.AIUsageEvent) CreditSubject {
	return CreditSubject{UserID: event.UserID, GuestDeviceIDHash: event.GuestDeviceIDHash}
}

func generateRequestID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "ai_" + hex.EncodeToString(b[:]), nil
}

func reservationLedgerKey(requestID string) string {
	return "reservation:" + requestID
}

func copyUsageUpdates(updates map[string]any, usage ProviderUsage) {
	stringUpdates := map[string]string{
		"provider":           usage.Provider,
		"model":              usage.Model,
		"secondary_provider": usage.SecondaryProvider,
		"secondary_model":    usage.SecondaryModel,
		"error_code":         usage.ErrorCode,
		"intent":             usage.Intent,
	}
	for key, value := range stringUpdates {
		if strings.TrimSpace(value) != "" {
			updates[key] = strings.TrimSpace(value)
		}
	}
	if usage.EstimatedCostUSDMicros != nil {
		updates["estimated_cost_usd_micros"] = maxInt64(0, *usage.EstimatedCostUSDMicros)
	}
	if usage.ActualCostUSDMicros != nil {
		updates["actual_cost_usd_micros"] = maxInt64(0, *usage.ActualCostUSDMicros)
	}
	if usage.PromptTokens != nil {
		updates["prompt_tokens"] = maxInt(0, *usage.PromptTokens)
	}
	if usage.CompletionTokens != nil {
		updates["completion_tokens"] = maxInt(0, *usage.CompletionTokens)
	}
	if usage.TotalTokens != nil {
		updates["total_tokens"] = maxInt(0, *usage.TotalTokens)
	}
	if usage.AudioDurationMs != nil {
		updates["audio_duration_ms"] = maxInt(0, *usage.AudioDurationMs)
	}
	if usage.AudioBytes != nil {
		updates["audio_bytes"] = maxInt64(0, *usage.AudioBytes)
	}
	if usage.InputChars != nil {
		updates["input_chars"] = maxInt(0, *usage.InputChars)
	}
	if usage.ResponseBytes != nil {
		updates["response_bytes"] = maxInt(0, *usage.ResponseBytes)
	}
	if usage.ProviderStartedAt != nil {
		updates["provider_started_at"] = usage.ProviderStartedAt.UTC()
	}
}

func maxInt(minimum, value int) int {
	if value < minimum {
		return minimum
	}
	return value
}

func maxInt64(minimum, value int64) int64 {
	if value < minimum {
		return minimum
	}
	return value
}

func createGrantLedger(tx *gorm.DB, grant models.CreditGrant, direction string, credits int, reasonCode, idempotencyKey string) error {
	ledger := models.CreditLedger{
		UserID:            grant.UserID,
		GuestDeviceIDHash: grant.GuestDeviceIDHash,
		GrantID:           &grant.ID,
		Direction:         direction,
		Credits:           credits,
		BalanceAfter:      grant.CreditsRemaining,
		ReasonCode:        reasonCode,
		IdempotencyKey:    idempotencyKey,
	}
	if direction == LedgerDirectionExpiry {
		ledger.BalanceAfter = 0
	}
	return createLedger(tx, ledger)
}

func createLedger(tx *gorm.DB, ledger models.CreditLedger) error {
	if ledger.Credits <= 0 {
		return fmt.Errorf("ledger credits must be positive")
	}
	if ledger.BalanceAfter < 0 {
		return fmt.Errorf("ledger balance cannot be negative")
	}
	return tx.Create(&ledger).Error
}

func deleteRows(tx *gorm.DB, model any) (int64, error) {
	result := tx.Delete(model)
	if result.Error != nil {
		return 0, result.Error
	}
	return result.RowsAffected, nil
}

func (s *CreditService) recordAllowanceDenial(subject CreditSubject, allowance AllowanceResult) {
	if !subject.valid() {
		return
	}
	event := models.AIUsageLimitEvent{
		UserID:            subject.UserID,
		GuestDeviceIDHash: strings.TrimSpace(subject.GuestDeviceIDHash),
		ActionCode:        string(allowance.Action.Code),
		Reason:            allowance.Reason,
		RequiredCredits:   allowance.RequiredCredits,
		AvailableCredits:  allowance.AvailableCredits,
		DailyLimit:        allowance.DailyLimit,
		UsedToday:         allowance.UsedToday,
		DailyRemaining:    allowance.DailyRemaining,
		PlanCode:          allowance.PlanCode,
		CreatedAt:         s.now(),
	}
	if strings.TrimSpace(event.Reason) == "" {
		event.Reason = AllowanceSubjectRequired
	}
	if err := s.db.Create(&event).Error; err != nil {
		log.Printf("ai_usage_limit_record_failed reason=%s err=%v", event.Reason, err)
		return
	}
	logStructured("ai_usage_limit", map[string]any{
		"id":                   event.ID,
		"user_id":              event.UserID,
		"guest_device_id_hash": redactHash(event.GuestDeviceIDHash),
		"action_code":          event.ActionCode,
		"reason":               event.Reason,
		"required_credits":     event.RequiredCredits,
		"available_credits":    event.AvailableCredits,
		"daily_limit":          event.DailyLimit,
		"used_today":           event.UsedToday,
		"daily_remaining":      event.DailyRemaining,
		"plan_code":            event.PlanCode,
	})
}

func estimateUsageCostUSDMicros(tx *gorm.DB, event models.AIUsageEvent, usage ProviderUsage, finalCredits int) (int64, error) {
	total := int64(0)
	if usage.PromptTokens != nil || usage.CompletionTokens != nil {
		pricing, found, err := findModelPricing(tx, usage.Provider, usage.Model, "llm")
		if err != nil {
			return 0, err
		}
		if found {
			if usage.PromptTokens != nil {
				total += int64(maxInt(0, *usage.PromptTokens)) * pricing.InputTokenUSDMicros
			}
			if usage.CompletionTokens != nil {
				total += int64(maxInt(0, *usage.CompletionTokens)) * pricing.OutputTokenUSDMicros
			}
			total += pricing.RequestUSDMicros
		}
	}
	if usage.AudioDurationMs != nil {
		pricing, found, err := findModelPricing(tx, usage.SecondaryProvider, usage.SecondaryModel, "transcription")
		if err != nil {
			return 0, err
		}
		if found {
			minutes := float64(maxInt(0, *usage.AudioDurationMs)) / 60000
			total += int64(minutes * float64(pricing.AudioMinuteUSDMicros))
			total += pricing.RequestUSDMicros
		}
	}
	if total > 0 {
		return total, nil
	}

	creditCost := DefaultCreditCostUSDMicros
	pricing, found, err := findModelPricing(tx, "", "", "credit_fallback")
	if err != nil {
		return 0, err
	}
	if found && pricing.CreditUSDMicros > 0 {
		creditCost = pricing.CreditUSDMicros
	}
	if finalCredits <= 0 {
		finalCredits = event.ReservedCredits
	}
	return int64(maxInt(0, finalCredits)) * creditCost, nil
}

func findModelPricing(tx *gorm.DB, provider, model, operation string) (models.AIModelPricing, bool, error) {
	var pricing models.AIModelPricing
	query := tx.Where("operation = ? AND active = ?", operation, true)
	if strings.TrimSpace(provider) != "" {
		query = query.Where("provider = ?", strings.TrimSpace(provider))
	} else {
		query = query.Where("provider = ''")
	}
	if strings.TrimSpace(model) != "" {
		query = query.Where("model = ?", strings.TrimSpace(model))
	} else {
		query = query.Where("model = ''")
	}
	err := query.Order("updated_at DESC").First(&pricing).Error
	if err == nil {
		return pricing, true, nil
	}
	if err == gorm.ErrRecordNotFound {
		return models.AIModelPricing{}, false, nil
	}
	return models.AIModelPricing{}, false, err
}

func logAIUsageEvent(event models.AIUsageEvent) {
	logStructured("ai_usage_event", map[string]any{
		"id":                        event.ID,
		"request_id":                event.RequestID,
		"user_id":                   event.UserID,
		"guest_device_id_hash":      redactHash(event.GuestDeviceIDHash),
		"action_code":               event.ActionCode,
		"input_kind":                event.InputKind,
		"status":                    event.Status,
		"provider":                  event.Provider,
		"model":                     event.Model,
		"secondary_provider":        event.SecondaryProvider,
		"secondary_model":           event.SecondaryModel,
		"reserved_credits":          event.ReservedCredits,
		"final_credits":             event.FinalCredits,
		"estimated_cost_usd_micros": event.EstimatedCostUSDMicros,
		"actual_cost_usd_micros":    event.ActualCostUSDMicros,
		"prompt_tokens":             event.PromptTokens,
		"completion_tokens":         event.CompletionTokens,
		"total_tokens":              event.TotalTokens,
		"audio_duration_ms":         event.AudioDurationMs,
		"audio_bytes":               event.AudioBytes,
		"input_chars":               event.InputChars,
		"response_bytes":            event.ResponseBytes,
		"error_code":                event.ErrorCode,
		"intent":                    event.Intent,
		"started_at":                event.StartedAt,
		"finished_at":               event.FinishedAt,
	})
}

func logStructured(event string, fields map[string]any) {
	fields["event"] = event
	encoded, err := json.Marshal(fields)
	if err != nil {
		log.Printf("%s %+v", event, fields)
		return
	}
	log.Print(string(encoded))
}

func redactHash(value string) string {
	value = strings.TrimSpace(value)
	if len(value) <= 12 {
		return value
	}
	return value[:12]
}
