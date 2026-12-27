package config

import (
	"log"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	UploadSweepOff    = "off"
	UploadSweepReport = "report"
	UploadSweepDelete = "delete"
)

type Config struct {
	Port               string
	AllowOrigins       string
	AuthBearer         string
	AuthSessionTTLDays int
	// AuthSessionMaxDays caps how long a session can be kept alive by use.
	// Renewal slides the expiry forward; this is the wall it cannot pass.
	AuthSessionMaxDays int
	// GuestSecretRequired ends the migration window for guest sign-in. While
	// false, an app that predates guest secrets can still open a guest by
	// device id alone (only one that has no secret yet) and can still upgrade a
	// guest without presenting its session. Turn it on once those app versions
	// are gone.
	GuestSecretRequired bool
	TZDefault           string
	// FirstWeekSince is when the first-week ritual (B3) starts: only accounts
	// created at or after it get it (W4). Zero (FIRST_WEEK_SINCE unset or
	// unreadable) turns the ritual off.
	FirstWeekSince time.Time
	// EMIAdjustEnabled turns on setting two friends' EMIs against each other
	// (EMIs both ways). Off, nobody can ask and no month is adjusted; what was
	// already adjusted stays and can still be undone.
	EMIAdjustEnabled bool
	OpenAIKey        string
	OpenAIBaseURL    string
	OpenAILlmModel   string
	OpenAIWhisper    string
	// OpenAIVisionModel reads bill and receipt photos. It is separate from
	// OpenAILlmModel because reading a photographed bill is the one job where
	// the small text model falls short: gpt-4o-mini took the amount from an
	// unrelated card slip lying on the bill, at full confidence.
	OpenAIVisionModel string
	// OpenAIVisionReasoningEffort is sent only when OPENAI_VISION_MODEL names a
	// reasoning model (gpt-5 or o-series); the default model ignores it.
	OpenAIVisionReasoningEffort string
	OpenAIMaxTokens             int
	// OpenAIMaxTokensBatch is the output budget for a multi=1 parse: up to
	// ten full drafts (P103, P116) need about 2,500 tokens.
	OpenAIMaxTokensBatch     int
	OpenAIStatementMaxTokens int
	ReqTimeoutSec            int
	// ReqTimeoutSecBatch replaces ReqTimeoutSec for a multi=1 parse: ten
	// drafts take the model far longer to write than one (P103).
	ReqTimeoutSecBatch int
	RateLimitRPS       float64
	RateLimitBurst     int
	// The per-user limits apply to signed-in routes and key on the account,
	// not the address: carrier NAT puts many phones behind one IP, and one
	// account can also arrive from several.
	UserRateLimitRPS     float64
	UserRateLimitBurst   int
	UploadRateLimitRPS   float64
	UploadRateLimitBurst int
	MaxJSONKB            int64
	MaxUploadMB          int64
	// Per-account limits on stored files. Zero means no limit.
	UploadQuotaMB         int64
	UploadQuotaFiles      int64
	UploadDailyQuotaMB    int64
	UploadDailyQuotaFiles int64
	// UploadSweepMode is off, report or delete. Anything else is report: a
	// file is only ever removed when the setting says delete.
	UploadSweepMode      string
	UploadSweepGraceDays int
	// UploadSweepMaxDeletes is the most files a deleting sweep sets aside in any
	// 24 hours, however many times the server restarts in them.
	UploadSweepMaxDeletes int
	// UploadSweepMaxSharePercent stops a deleting sweep that finds more than
	// this share of the recorded files unused: that many at once is more likely
	// a database that has lost its records than a volume full of rubbish.
	UploadSweepMaxSharePercent int
	MaxTranscriptChars         int
	// MaxTranscriptCharsBatch replaces MaxTranscriptChars for multi=1
	// requests: a spoken day of ten items runs to 800–1,500 characters.
	MaxTranscriptCharsBatch int
	AIParseDisabled         bool
	// LaunchOfferStartsAt switches the launch offer on. Unset means no offer:
	// the API is shared with builds already in testing, so the offer starts
	// when someone sets this, never merely because the code was deployed.
	LaunchOfferStartsAt   string
	AIUnpaidMaxVoiceBytes int64
	// AIVoiceRequireVerified refuses a voice upload whose length can't be
	// checked against its audio. Off, such an upload is read as before and
	// logged, so real phones can be seen to pass before anything is refused.
	AIVoiceRequireVerified          bool
	AIFailedParseCooldownThreshold  int
	AIFailedParseCooldownWindowMin  int
	AIFailedParseCooldownMinutes    int
	AIProviderFailureThreshold      int
	AIProviderCircuitBreakerSeconds int
	OTPDebugResponse                bool
	OTPDevCode                      string
	OTPExpiresMinutes               int
	AuthOTPEnabled                  bool
	OTPPhoneChannelEnabled          bool
	OTPResendCooldownSeconds        int
	EmailProvider                   string
	EmailFromAddress                string
	EmailFromName                   string
	SMTPHost                        string
	SMTPPort                        int
	SMTPUsername                    string
	SMTPPassword                    string
	SMTPTLSMode                     string
	ResendAPIKey                    string
	ResendBaseURL                   string
	EmailSendTimeoutSeconds         int
	ClaimTokenMinutes               int
	GoogleClientIDs                 []string
	AIDailyCostAlertUSDMicros       int64
	AIAbuseDailyCreditsThreshold    int
	AIFreeCostPerUserAlertUSDMicros int64
	MaintenanceJobsEnabled          bool
	MaintenanceIntervalHours        int
	AnonymousGuestRetentionDays     int
	// WebProxySecret lets finnri.app's server-side proxy, which every web
	// request reaches the API through, say which browser address it is
	// relaying (X-Finnri-Client-IP, trusted only with X-Finnri-Proxy-Secret
	// equal to this). Used only to count guest trials per network. Empty: the
	// headers are ignored.
	WebProxySecret        string
	TrustedProxies        []string
	TrustedProxyHops      int
	AdminBootstrapUserIDs []uint
	AdminStaticToken      string
	AdminRateLimitRPS     float64
	AdminRateLimitBurst   int
	WebhookRateLimitRPS   float64
	WebhookRateLimitBurst int
	AdminAuditSalt        string
	USDINRRate            float64
	RazorpayKeyID         string
	RazorpayKeySecret     string
	RazorpayWebhookSecret string
	RazorpayBaseURL       string
	WebBaseURL            string
}

func getenv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// webBaseURL is the one web origin the pay page and invite links live on, or
// "" when WEB_BASE_URL is not one.
//
// Staging was given a list — "https://finnri.app,https://staging.finnri.app",
// the shape ALLOW_ORIGINS takes — and every checkout opened
// "https://finnri.app,https://staging.finnri.app/pay?order=…", which a browser
// reads as the host "finnri.app,https" and cannot find. An empty value makes
// the app say checkout is not ready instead of opening a dead page, and the
// log says why at boot.
func webBaseURL(raw string) string {
	value := strings.TrimRight(strings.TrimSpace(raw), "/")
	if value == "" {
		return ""
	}
	parsed, err := url.Parse(value)
	if err != nil || strings.ContainsAny(value, ", ") ||
		(parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" ||
		parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		log.Printf("WEB_BASE_URL %q is not a single origin like https://finnri.app; "+
			"checkout and invite links stay off until it is", raw)
		return ""
	}
	return value
}

// uploadSweepMode reads UPLOAD_SWEEP_MODE.
func uploadSweepMode(value string) string {
	switch mode := strings.ToLower(strings.TrimSpace(value)); mode {
	case UploadSweepOff, UploadSweepDelete:
		return mode
	default:
		return UploadSweepReport
	}
}

func atoi(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if i, err := strconv.Atoi(v); err == nil {
			return i
		}
	}
	return def
}

func boundedInt(key string, def, min, max int) int {
	value := atoi(key, def)
	if value < min || value > max {
		return def
	}
	return value
}

func atoi64(key string, def int64) int64 {
	if v := os.Getenv(key); v != "" {
		if i, err := strconv.ParseInt(v, 10, 64); err == nil {
			return i
		}
	}
	return def
}

func atof(key string, def float64) float64 {
	if v := os.Getenv(key); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	}
	return def
}

func atob(key string, def bool) bool {
	if v := os.Getenv(key); v != "" {
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "1", "true", "yes", "y", "on":
			return true
		case "0", "false", "no", "n", "off":
			return false
		}
	}
	return def
}

func csv(key string) []string {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	values := make([]string, 0, len(parts))
	for _, part := range parts {
		if value := strings.TrimSpace(part); value != "" {
			values = append(values, value)
		}
	}
	return values
}

func csvUint(key string) []uint {
	values := csv(key)
	result := make([]uint, 0, len(values))
	for _, value := range values {
		parsed, err := strconv.ParseUint(value, 10, 64)
		if err == nil && parsed > 0 {
			result = append(result, uint(parsed))
		}
	}
	return result
}

func Load() *Config {
	return &Config{
		Port:                            getenv("PORT", "8080"),
		AllowOrigins:                    getenv("ALLOW_ORIGINS", ""),
		AuthBearer:                      getenv("AUTH_BEARER", ""),
		AuthSessionTTLDays:              boundedInt("AUTH_SESSION_TTL_DAYS", 7, 1, 30),
		WebProxySecret:                  strings.TrimSpace(os.Getenv("WEB_PROXY_SECRET")),
		AuthSessionMaxDays:              boundedInt("AUTH_SESSION_MAX_DAYS", 180, 7, 365),
		GuestSecretRequired:             atob("AUTH_GUEST_SECRET_REQUIRED", false),
		TZDefault:                       getenv("TZ_DEFAULT", "Asia/Kolkata"),
		FirstWeekSince:                  firstWeekSince(getenv("FIRST_WEEK_SINCE", "")),
		EMIAdjustEnabled:                atob("EMI_ADJUST_ENABLED", false),
		OpenAIKey:                       getenv("OPENAI_API_KEY", ""),
		OpenAIBaseURL:                   getenv("OPENAI_BASE_URL", "https://api.openai.com/v1"),
		OpenAILlmModel:                  getenv("OPENAI_LLM_MODEL", "gpt-4o-mini"),
		OpenAIWhisper:                   getenv("OPENAI_WHISPER_MODEL", "gpt-4o-mini-transcribe"),
		OpenAIVisionModel:               getenv("OPENAI_VISION_MODEL", "gpt-4.1-mini"),
		OpenAIVisionReasoningEffort:     getenv("OPENAI_VISION_REASONING_EFFORT", "low"),
		OpenAIMaxTokens:                 atoi("OPENAI_MAX_OUTPUT_TOKENS", 600),
		OpenAIMaxTokensBatch:            atoi("OPENAI_MAX_OUTPUT_TOKENS_BATCH", 4000),
		OpenAIStatementMaxTokens:        atoi("OPENAI_STATEMENT_MAX_OUTPUT_TOKENS", 4000),
		ReqTimeoutSec:                   atoi("REQUEST_TIMEOUT_SECONDS", 30),
		ReqTimeoutSecBatch:              atoi("REQUEST_TIMEOUT_SECONDS_BATCH", 75),
		RateLimitRPS:                    atof("RATE_LIMIT_RPS", 5),
		RateLimitBurst:                  atoi("RATE_LIMIT_BURST", 10),
		UserRateLimitRPS:                atof("USER_RATE_LIMIT_RPS", 20),
		UserRateLimitBurst:              atoi("USER_RATE_LIMIT_BURST", 60),
		UploadRateLimitRPS:              atof("UPLOAD_RATE_LIMIT_RPS", 0.5),
		UploadRateLimitBurst:            atoi("UPLOAD_RATE_LIMIT_BURST", 12),
		MaxJSONKB:                       int64(atoi("MAX_JSON_KB", 64)),
		MaxUploadMB:                     int64(atoi("MAX_UPLOAD_MB", 15)),
		UploadQuotaMB:                   atoi64("UPLOAD_QUOTA_MB", 500),
		UploadQuotaFiles:                atoi64("UPLOAD_QUOTA_FILES", 2000),
		UploadDailyQuotaMB:              atoi64("UPLOAD_DAILY_QUOTA_MB", 150),
		UploadDailyQuotaFiles:           atoi64("UPLOAD_DAILY_QUOTA_FILES", 100),
		UploadSweepMode:                 uploadSweepMode(getenv("UPLOAD_SWEEP_MODE", "")),
		UploadSweepGraceDays:            atoi("UPLOAD_SWEEP_GRACE_DAYS", 30),
		UploadSweepMaxDeletes:           atoi("UPLOAD_SWEEP_MAX_DELETES", 100),
		UploadSweepMaxSharePercent:      atoi("UPLOAD_SWEEP_MAX_SHARE_PERCENT", 20),
		MaxTranscriptChars:              atoi("MAX_TRANSCRIPT_CHARS", 1000),
		MaxTranscriptCharsBatch:         atoi("MAX_TRANSCRIPT_CHARS_BATCH", 3000),
		AIParseDisabled:                 atob("AI_PARSE_DISABLED", false),
		LaunchOfferStartsAt:             getenv("LAUNCH_OFFER_STARTS_AT", ""),
		AIUnpaidMaxVoiceBytes:           int64(atoi("AI_UNPAID_MAX_VOICE_BYTES", 512*1024)),
		AIVoiceRequireVerified:          atob("AI_VOICE_REQUIRE_VERIFIED", false),
		AIFailedParseCooldownThreshold:  atoi("AI_FAILED_PARSE_COOLDOWN_THRESHOLD", 5),
		AIFailedParseCooldownWindowMin:  atoi("AI_FAILED_PARSE_COOLDOWN_WINDOW_MINUTES", 15),
		AIFailedParseCooldownMinutes:    atoi("AI_FAILED_PARSE_COOLDOWN_MINUTES", 10),
		AIProviderFailureThreshold:      atoi("AI_PROVIDER_FAILURE_THRESHOLD", 5),
		AIProviderCircuitBreakerSeconds: atoi("AI_PROVIDER_CIRCUIT_BREAKER_SECONDS", 120),
		OTPDebugResponse:                atob("OTP_DEBUG_RESPONSE", false),
		OTPDevCode:                      getenv("OTP_DEV_CODE", ""),
		OTPExpiresMinutes:               atoi("OTP_EXPIRES_MINUTES", 10),
		// OTP sign-in is off for launch: Google and guest are the two doors in,
		// and email-plus-SMS OTP ships as one piece later. Off also means the
		// dev-code path cannot be reached at all, so a stray
		// OTP_DEBUG_RESPONSE=true in a deployed environment is inert rather
		// than an account-takeover.
		AuthOTPEnabled: atob("AUTH_OTP_ENABLED", false),
		// India SMS needs DLT template registration and a provider
		// relationship; until one exists, phone OTP is off and the app is told
		// so plainly rather than being handed a code nothing will deliver.
		OTPPhoneChannelEnabled:          atob("OTP_PHONE_CHANNEL_ENABLED", false),
		OTPResendCooldownSeconds:        atoi("OTP_RESEND_COOLDOWN_SECONDS", 60),
		EmailProvider:                   getenv("EMAIL_PROVIDER", ""),
		EmailFromAddress:                getenv("EMAIL_FROM_ADDRESS", ""),
		EmailFromName:                   getenv("EMAIL_FROM_NAME", "Finnri"),
		SMTPHost:                        getenv("SMTP_HOST", ""),
		SMTPPort:                        atoi("SMTP_PORT", 587),
		SMTPUsername:                    getenv("SMTP_USERNAME", ""),
		SMTPPassword:                    getenv("SMTP_PASSWORD", ""),
		SMTPTLSMode:                     getenv("SMTP_TLS_MODE", "starttls"),
		ResendAPIKey:                    getenv("RESEND_API_KEY", ""),
		ResendBaseURL:                   getenv("RESEND_BASE_URL", ""),
		EmailSendTimeoutSeconds:         atoi("EMAIL_SEND_TIMEOUT_SECONDS", 15),
		ClaimTokenMinutes:               atoi("CLAIM_TOKEN_EXPIRES_MINUTES", 15),
		GoogleClientIDs:                 csv("GOOGLE_CLIENT_IDS"),
		AIDailyCostAlertUSDMicros:       atoi64("AI_DAILY_COST_ALERT_USD_MICROS", 0),
		AIAbuseDailyCreditsThreshold:    atoi("AI_ABUSE_DAILY_CREDITS_THRESHOLD", 500),
		AIFreeCostPerUserAlertUSDMicros: atoi64("AI_FREE_COST_PER_USER_ALERT_USD_MICROS", 100000),
		MaintenanceJobsEnabled:          atob("MAINTENANCE_JOBS_ENABLED", true),
		MaintenanceIntervalHours:        atoi("MAINTENANCE_INTERVAL_HOURS", 24),
		AnonymousGuestRetentionDays:     atoi("ANONYMOUS_GUEST_RETENTION_DAYS", 90),
		TrustedProxies:                  trustedProxies(),
		TrustedProxyHops:                atoi("TRUSTED_PROXY_HOPS", 1),
		AdminBootstrapUserIDs:           csvUint("ADMIN_BOOTSTRAP_USER_IDS"),
		AdminStaticToken:                getenv("ADMIN_STATIC_TOKEN", ""),
		AdminRateLimitRPS:               atof("ADMIN_RATE_LIMIT_RPS", 30),
		AdminRateLimitBurst:             atoi("ADMIN_RATE_LIMIT_BURST", 60),
		WebhookRateLimitRPS:             atof("WEBHOOK_RATE_LIMIT_RPS", 50),
		WebhookRateLimitBurst:           atoi("WEBHOOK_RATE_LIMIT_BURST", 100),
		AdminAuditSalt:                  getenv("ADMIN_AUDIT_SALT", ""),
		USDINRRate:                      atof("USD_INR_RATE", 88),
		// Checkout stays dark until all three are present. Holding the API
		// keys without the webhook secret would advertise a checkout whose
		// payments could never be confirmed.
		RazorpayKeyID:         getenv("RAZORPAY_KEY_ID", ""),
		RazorpayKeySecret:     getenv("RAZORPAY_KEY_SECRET", ""),
		RazorpayWebhookSecret: getenv("RAZORPAY_WEBHOOK_SECRET", ""),
		RazorpayBaseURL:       getenv("RAZORPAY_BASE_URL", ""),
		WebBaseURL:            webBaseURL(getenv("WEB_BASE_URL", "")),
	}
}

// defaultTrustedProxies covers the private ranges a managed platform's edge
// proxy talks to the container from (Railway, Fly, Render, or nginx on the same
// host). Trusting only these means X-Forwarded-For entries a client injects sit
// to the left of the address the edge appended, so ClientIP still resolves to
// the real caller.
var defaultTrustedProxies = []string{
	"127.0.0.1/32",
	"10.0.0.0/8",
	"172.16.0.0/12",
	"192.168.0.0/16",
	"::1/128",
	"fc00::/7",
}

// DefaultTrustedProxies returns a copy of the private-range default.
func DefaultTrustedProxies() []string {
	out := make([]string, len(defaultTrustedProxies))
	copy(out, defaultTrustedProxies)
	return out
}

// trustedProxies reads TRUSTED_PROXIES. Empty uses the private-range default.
// "none" trusts nothing, which is correct when the process is exposed directly
// to the internet with no proxy in front.
func trustedProxies() []string {
	raw := strings.TrimSpace(os.Getenv("TRUSTED_PROXIES"))
	if raw == "" {
		return defaultTrustedProxies
	}
	if strings.EqualFold(raw, "none") {
		return nil
	}
	return csv("TRUSTED_PROXIES")
}

func ResolveBackendPath(rel string) string {
	candidates := []string{
		rel,
		filepath.Join("finnri-api", rel),
	}

	if _, file, _, ok := runtime.Caller(0); ok && filepath.IsAbs(file) {
		candidates = append(candidates, filepath.Join(filepath.Dir(file), "..", "..", rel))
	}

	if cwd, err := os.Getwd(); err == nil {
		for dir := cwd; ; dir = filepath.Dir(dir) {
			if filepath.Base(dir) == "finnri-api" {
				candidates = append(candidates, filepath.Join(dir, rel))
			}
			candidates = append(candidates, filepath.Join(dir, "finnri-api", rel))
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
		}
	}

	for _, candidate := range candidates {
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	return rel
}

// firstWeekSince reads FIRST_WEEK_SINCE (RFC 3339, e.g. 2026-12-15T00:00:00+05:30).
func firstWeekSince(value string) time.Time {
	if strings.TrimSpace(value) == "" {
		return time.Time{}
	}
	parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(value))
	if err != nil {
		log.Printf("[WARN] FIRST_WEEK_SINCE %q is not RFC 3339 (e.g. 2026-12-15T00:00:00+05:30); the first-week ritual is off", value)
		return time.Time{}
	}
	return parsed
}
