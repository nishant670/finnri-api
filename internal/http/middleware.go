package http

import (
	"context"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"finnri/internal/config"
	"finnri/internal/database"
	"finnri/internal/models"
)

// lastActiveWriteInterval bounds how often a request refreshes users.last_active_at.
const lastActiveWriteInterval = 5 * time.Minute

// AuthMiddleware authenticates with the default session lifetimes. Tests and
// anything built without a config use it; the server uses the configured one.
func AuthMiddleware() gin.HandlerFunc {
	return AuthMiddlewareWithConfig(nil)
}

func AuthMiddlewareWithConfig(cfg *config.Config) gin.HandlerFunc {
	ttl := sessionTTLForConfig(cfg)
	maxLifetime := sessionMaxLifetimeForConfig(cfg)
	return func(c *gin.Context) {
		authHeader := c.GetHeader("Authorization")
		if authHeader == "" {
			c.AbortWithStatusJSON(401, gin.H{"error": "authorization_header_missing"})
			return
		}

		parts := strings.Split(authHeader, " ")
		if len(parts) != 2 || parts[0] != "Bearer" {
			c.AbortWithStatusJSON(401, gin.H{"error": "authorization_header_invalid"})
			return
		}

		token := strings.TrimSpace(parts[1])
		if token == "" {
			c.AbortWithStatusJSON(401, gin.H{"error": "invalid_token"})
			return
		}

		var session models.AuthSession
		if err := database.DB.Preload("User").
			Where("token_hash = ? AND revoked_at IS NULL AND expires_at > ?", hashSessionToken(token), time.Now().UTC()).
			Limit(1).
			Find(&session).Error; err != nil {
			c.Abort()
			fail(c, http.StatusInternalServerError, gin.H{"error": "auth_session_lookup_failed"}, "auth_session_lookup_failed", err)
			return
		}
		if session.ID == 0 {
			c.AbortWithStatusJSON(401, gin.H{"error": "invalid_or_expired_session"})
			return
		}
		user := session.User
		if user.ID == 0 {
			c.AbortWithStatusJSON(401, gin.H{"error": "invalid_session_user"})
			return
		}
		// Store user in context
		c.Set("user", &user)
		c.Set("userID", user.ID)
		c.Set("authSessionID", session.ID)
		// Admin-console sessions are deliberately short and never renew.
		if session.Kind != adminSessionKind {
			if renewed, ok := renewedSessionExpiry(session.CreatedAt, session.ExpiresAt, time.Now().UTC(), ttl, maxLifetime); ok {
				// Guarded on the expiry it read, so two requests racing here
				// write once, and a session revoked in between stays revoked.
				_ = database.DB.Model(&models.AuthSession{}).
					Where("id = ? AND revoked_at IS NULL AND expires_at = ?", session.ID, session.ExpiresAt).
					UpdateColumn("expires_at", renewed).Error
			}
		}
		// Coarse enough for "last active" on the admin console, and it keeps the
		// hottest path in the product from issuing a row update on every single
		// authenticated request.
		now := time.Now().UTC()
		if user.LastActiveAt == nil || now.Sub(*user.LastActiveAt) >= lastActiveWriteInterval {
			_ = database.DB.Model(&models.User{}).Where("id = ?", user.ID).UpdateColumn("last_active_at", now).Error
			user.LastActiveAt = &now
		}
		recordUserClient(c, &user)

		c.Next()
	}
}

type tokenBucket struct {
	tokens float64
	last   time.Time
}

type memoryRateLimiter struct {
	mu         sync.Mutex
	rps        float64
	burst      int
	buckets    map[string]*tokenBucket
	now        func() time.Time
	maxBuckets int
	staleAfter time.Duration
	lastSweep  time.Time
}

func newMemoryRateLimiter(rps float64, burst int) *memoryRateLimiter {
	refillWindow := time.Duration(float64(time.Second) * float64(burst) / math.Max(rps, 0.001))
	staleAfter := 10 * refillWindow
	if staleAfter < 10*time.Minute {
		staleAfter = 10 * time.Minute
	}
	return &memoryRateLimiter{
		rps:        rps,
		burst:      burst,
		buckets:    make(map[string]*tokenBucket),
		now:        time.Now,
		maxBuckets: 10_000,
		staleAfter: staleAfter,
	}
}

func (l *memoryRateLimiter) allow(key string) (bool, int) {
	if l.rps <= 0 || l.burst <= 0 {
		return true, 0
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	l.evictStale(now)
	bucket, ok := l.buckets[key]
	if !ok {
		if len(l.buckets) >= l.maxBuckets {
			l.evictOldest()
		}
		l.buckets[key] = &tokenBucket{tokens: float64(l.burst - 1), last: now}
		return true, 0
	}

	elapsed := now.Sub(bucket.last).Seconds()
	if elapsed > 0 {
		bucket.tokens = math.Min(float64(l.burst), bucket.tokens+elapsed*l.rps)
		bucket.last = now
	}

	if bucket.tokens >= 1 {
		bucket.tokens--
		return true, 0
	}

	retryAfter := int(math.Ceil((1 - bucket.tokens) / l.rps))
	if retryAfter < 1 {
		retryAfter = 1
	}
	return false, retryAfter
}

func (l *memoryRateLimiter) evictStale(now time.Time) {
	if !l.lastSweep.IsZero() && now.Sub(l.lastSweep) < time.Minute {
		return
	}
	for key, bucket := range l.buckets {
		if now.Sub(bucket.last) > l.staleAfter {
			delete(l.buckets, key)
		}
	}
	l.lastSweep = now
}

func (l *memoryRateLimiter) evictOldest() {
	var oldestKey string
	var oldestTime time.Time
	for key, bucket := range l.buckets {
		if oldestKey == "" || bucket.last.Before(oldestTime) {
			oldestKey = key
			oldestTime = bucket.last
		}
	}
	if oldestKey != "" {
		delete(l.buckets, oldestKey)
	}
}

// clientIPContextKey holds the address every per-client decision keys on: the
// rate-limit buckets, the guest trial grant, and the hashed IP in the admin
// audit log.
const clientIPContextKey = "clientIP"

// resolveClientIP settles the caller's address once per request.
//
// gin.Context.ClientIP() answers this correctly only where it can recognise the
// proxy in front of it, which means knowing that proxy's address range.
// Railway's edge does not connect from the private ranges TRUSTED_PROXIES
// defaults to, and its address is neither stable nor documented, so ClientIP()
// resolved to a value that differed from one request to the next. Every request
// therefore opened its own rate-limit bucket and nothing was ever limited: 120
// concurrent requests against production on 2026-09-10 drew zero 429s with the
// limits set to 5 rps and a burst of 10.
//
// Counting hops from the right of X-Forwarded-For needs no knowledge of the
// proxy at all. The last entry is the one the immediate proxy appended, and it
// is the only entry a caller cannot choose - anything a caller sends itself
// arrives to the left of it. TRUSTED_PROXY_HOPS is how many proxies stand
// between the client and this process: 1 behind Railway, and 0 for a process
// exposed directly to the internet, where the header must not be believed at
// all and Gin's own answer is the honest one.
func resolveClientIP(cfg *config.Config) gin.HandlerFunc {
	hops := cfg.TrustedProxyHops
	return func(c *gin.Context) {
		c.Set(clientIPContextKey, clientIPFromHops(c, hops))
		c.Next()
	}
}

// clientIPFromHops takes the hops'th entry counting back from the end of
// X-Forwarded-For, and falls back to Gin whenever the header cannot supply one:
// no header at all, a chain shorter than hops claims, or an empty entry. A
// wrong hops count fails loudly rather than silently - too many and every
// caller shares one bucket, which shows up immediately as blanket 429s.
func clientIPFromHops(c *gin.Context, hops int) string {
	if hops <= 0 {
		return c.ClientIP()
	}
	forwarded := c.GetHeader("X-Forwarded-For")
	if forwarded == "" {
		return c.ClientIP()
	}
	parts := strings.Split(forwarded, ",")
	index := len(parts) - hops
	if index < 0 || index >= len(parts) {
		return c.ClientIP()
	}
	if ip := strings.TrimSpace(parts[index]); ip != "" {
		return ip
	}
	return c.ClientIP()
}

// requestClientIP reads what resolveClientIP settled. Handlers reached without
// that middleware - every test that builds a bare context - still get Gin's
// answer rather than an empty key that would pool them all together.
func requestClientIP(c *gin.Context) string {
	if value, ok := c.Get(clientIPContextKey); ok {
		if ip, ok := value.(string); ok && ip != "" {
			return ip
		}
	}
	return c.ClientIP()
}

func rateLimit(cfg *config.Config, scope string) gin.HandlerFunc {
	return rateLimitAt(cfg.RateLimitRPS, cfg.RateLimitBurst, scope)
}

// The admin console fetches five or six endpoints per page, and behind the web
// BFF every admin shares one source IP. The product-wide 5 rps / burst 10 turned
// an ordinary page load into partial failures with a "rate_limited" banner.
func adminRateLimit(cfg *config.Config) gin.HandlerFunc {
	return rateLimitAt(cfg.AdminRateLimitRPS, cfg.AdminRateLimitBurst, "admin")
}

func webhookRateLimit(cfg *config.Config) gin.HandlerFunc {
	return rateLimitAt(cfg.WebhookRateLimitRPS, cfg.WebhookRateLimitBurst, "billing-webhook")
}

// userRateLimit counts by account. It must run after AuthMiddleware; a request
// that somehow reaches it without a user falls back to the address so it is
// still counted rather than waved through.
func userRateLimit(rps float64, burst int, scope string) gin.HandlerFunc {
	limiter := newMemoryRateLimiter(rps, burst)
	return func(c *gin.Context) {
		key := scope + ":ip:" + requestClientIP(c)
		if value, ok := c.Get("userID"); ok {
			if userID, ok := value.(uint); ok && userID != 0 {
				key = scope + ":user:" + strconv.FormatUint(uint64(userID), 10)
			}
		}
		ok, retryAfter := limiter.allow(key)
		if !ok {
			c.Header("Retry-After", strconv.Itoa(retryAfter))
			c.AbortWithStatusJSON(429, gin.H{"error": "rate_limited"})
			return
		}
		c.Next()
	}
}

// maxAuthenticatedJSONBytes bounds every signed-in request that is not a file
// upload. Nothing the clients send comes near it — the largest is a statement
// import of a few hundred lines — and without it a signed-in caller could post
// a body of any size to any route and have it read into memory.
const maxAuthenticatedJSONBytes = 1 << 20

// uploadBodyRoutes are the routes that carry files and set their own, larger
// limit with uploadRequestLimits. They are skipped here because limits nest:
// the smaller reader would win and every upload would fail at 1 MB.
// TestUploadBodyRoutesAreRegistered keeps this list honest.
var uploadBodyRoutes = map[string]bool{
	"/v1/parse":                        true,
	"/v1/parse/receipt":                true,
	"/v1/upload":                       true,
	"/v1/accounts/:id/statements/read": true,
	"/v1/statements/:id/upload":        true,
	"/v1/statements/:id/screenshots":   true,
}

func authenticatedBodyLimit() gin.HandlerFunc {
	limit := requestLimits(maxAuthenticatedJSONBytes, 0)
	return func(c *gin.Context) {
		if uploadBodyRoutes[c.FullPath()] {
			c.Next()
			return
		}
		limit(c)
	}
}

func rateLimitAt(rps float64, burst int, scope string) gin.HandlerFunc {
	limiter := newMemoryRateLimiter(rps, burst)
	return func(c *gin.Context) {
		key := scope + ":" + requestClientIP(c)
		ok, retryAfter := limiter.allow(key)
		if !ok {
			c.Header("Retry-After", strconv.Itoa(retryAfter))
			c.AbortWithStatusJSON(429, gin.H{"error": "rate_limited"})
			return
		}
		c.Next()
	}
}

func requestLimits(maxBytes int64, timeoutSec int) gin.HandlerFunc {
	return requestLimitsFor(maxBytes, time.Duration(timeoutSec)*time.Second)
}

// requestLimitsFor caps the body at maxBytes and the whole request at timeout
// (none when timeout <= 0). The deadline is the parent of every context the
// handler derives, so a handler can narrow it but never extend it: a route
// that needs longer must get it here, where the route is registered.
func requestLimitsFor(maxBytes int64, timeout time.Duration) gin.HandlerFunc {
	return func(c *gin.Context) {
		if maxBytes > 0 && c.Request.ContentLength > maxBytes {
			c.AbortWithStatusJSON(http.StatusRequestEntityTooLarge, gin.H{"error": "request_body_too_large"})
			return
		}
		if maxBytes > 0 && c.Request.Body != nil {
			c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBytes)
		}

		if timeout > 0 {
			ctx, cancel := context.WithTimeout(c.Request.Context(), timeout)
			defer cancel()
			c.Request = c.Request.WithContext(ctx)
		}

		c.Next()
	}
}

func jsonRequestLimits(cfg *config.Config) gin.HandlerFunc {
	return requestLimits(cfg.MaxJSONKB*1024, cfg.ReqTimeoutSec)
}

func uploadRequestLimits(cfg *config.Config) gin.HandlerFunc {
	return requestLimits(cfg.MaxUploadMB*1024*1024, cfg.ReqTimeoutSec)
}

// aiReadInputAllowance is what an AI read route allows on top of the read
// itself: receiving the upload, reserving credits, and writing the answer. The
// app waits the same (finnri-app lib/api-retry.ts): 45 s for a 30 s read and
// 90 s for a 75 s multi-row read, so the server's read deadline, not this
// ceiling, is what ends a slow read, and it ends before the app gives up.
const aiReadInputAllowance = 15 * time.Second

// aiReadBudget is a read's own deadline in seconds as the handlers apply it:
// REQUEST_TIMEOUT_SECONDS, or 30 when that is unset.
func aiReadBudget(seconds int) time.Duration {
	if seconds <= 0 {
		seconds = 30
	}
	return time.Duration(seconds) * time.Second
}

// parseReadBudget is the longest read POST /v1/parse may run: a multi=1 read
// gets REQUEST_TIMEOUT_SECONDS_BATCH. handleParse narrows single reads back to
// REQUEST_TIMEOUT_SECONDS itself; the form field that says which one it is
// cannot be read before the handler parses the body.
func parseReadBudget(cfg *config.Config) time.Duration {
	budget := aiReadBudget(cfg.ReqTimeoutSec)
	if batch := time.Duration(cfg.ReqTimeoutSecBatch) * time.Second; batch > budget {
		budget = batch
	}
	return budget
}

// aiReadUploadLimits is uploadRequestLimits for a route that runs a paid AI
// read with the given budget. Before API-8 these routes took the plain 30 s
// ceiling, which started with the request: it cut every multi=1 read at 30 s,
// and an upload's own time came out of the read's 30 s.
func aiReadUploadLimits(cfg *config.Config, budget time.Duration) gin.HandlerFunc {
	return requestLimitsFor(cfg.MaxUploadMB*1024*1024, budget+aiReadInputAllowance)
}

// aiReadJSONLimits is jsonRequestLimits for a JSON route that runs an AI read.
func aiReadJSONLimits(cfg *config.Config, budget time.Duration) gin.HandlerFunc {
	return requestLimitsFor(cfg.MaxJSONKB*1024, budget+aiReadInputAllowance)
}

func requestBodyTooLarge(err error) bool {
	var maxBytesErr *http.MaxBytesError
	return errors.As(err, &maxBytesErr)
}
