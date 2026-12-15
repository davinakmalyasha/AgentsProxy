// DONE: PRD 7 (env config + redaction) / STANDARDS A, D
package config

import (
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"net"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

type Config struct {
	Port        string
	Env         string
	DatabaseURL string
	// PlatformDatabaseURL is the admin REST/worker credential
	// (platform_admin). It is never app_runtime and never a superuser.
	// In development it defaults to DATABASE_ADMIN_URL/DATABASE_URL.
	PlatformDatabaseURL string
	// AgencyDatabaseURL is the DFD agency-plane credential
	// (agency_runtime). Agency tables are not granted to app_runtime.
	AgencyDatabaseURL string
	// AuthDatabaseURL is the dedicated staff-auth/MFA credential
	// (auth_runtime). Tenant SQL running as app_runtime must never be able
	// to invoke MFA mutation definers directly.
	AuthDatabaseURL string
	// DatabaseAdminURL is only used by cmd/migrate, cmd/provision, and
	// the optional boot migration step. cmd/server never serves traffic
	// on it.
	DatabaseAdminURL string
	// ExpectedDBRef pins this process to one Supabase project. Supabase
	// pooler usernames carry the ref ("app_runtime.<ref>"); direct hosts
	// carry it too. An empty value disables the guard (local development).
	ExpectedDBRef string
	RedisURL      string
	LLMBaseURL    string
	LLMAPIKey     string
	LLMModel      string
	// LLMFallbackModel, when set and different from LLMModel, is the
	// failover model for agent turns (ADK FallbackModel on 429/5xx
	// before first yield). Empty disables failover.
	LLMFallbackModel string
	// LLMMaxCallsPerTurn bounds model calls per agent invocation
	// (ADK RunConfig.MaxLLMCalls). 0 = runner default (20).
	LLMMaxCallsPerTurn int
	AdminAPIKey        string
	// MFAEncryptionKey is a base64-encoded 32-byte AES key used to encrypt
	// staff TOTP secrets before they reach Postgres.
	MFAEncryptionKey string
	// RequireOwnerMFA is the post-enrollment enforcement switch. Enable it
	// only after every owner has enrolled; unenrolled owners would otherwise
	// be unable to reach the enrollment endpoints.
	RequireOwnerMFA bool
	// ReportWorkerToken authenticates the pg_cron report worker
	// (migration 064). Empty disables the internal build endpoint.
	ReportWorkerToken string
	// ScheduledWorkerToken authenticates pg_cron scheduled-job ticks
	// (POST /v1/internal/scheduled/{slug}/{name}). Empty disables the
	// scheduled surface entirely (503). Must differ from every other
	// secret (enforced at boot) — a leaked report token must not gain
	// scheduled-job reach.
	ScheduledWorkerToken string
	MaxTokensPerReq      int
	RateLimitPerMinute   int
	AllowOrigins         []string
	// TrustedProxyCIDRs gates X-Forwarded-For/X-Real-IP trust. Moved
	// here from a direct os.Getenv in clientip.go so the value is
	// validated once, visible in cfg.String, and impossible to miss
	// on Vercel (where every client buckets as one IP without it).
	TrustedProxyCIDRs []string
	// TrustedProxyMode is "overwrite" (proxy owns the leftmost XFF entry)
	// or "append" (walk right-to-left past trusted proxies). Required
	// outside development; Vercel defaults to overwrite.
	TrustedProxyMode string
	// LLM per-million-token prices (USD): the estimate reported to
	// every tenant. A provider swap changes the price; a recompile
	// must not be required to keep billing honest.
	CostInPerMtok  float64
	CostOutPerMtok float64
	// Daily LLM-call money caps per role: the guard on the single
	// shared LLM_API_KEY. Tunable per deploy without recompiling.
	CapCallsClient   int
	CapCallsStaff    int
	CapCallsOwner    int
	RPDCallsClient   int
	RPDCallsStaff    int
	RPDCallsOwner    int
	SentryDSN        string
	SentryEnv        string
	SentryRelease    string
	TracesSampleRate float64
	DBPoolMin        int
	DBPoolMax        int
	DBSimpleProtocol bool
	// Admin pool (migrations + admin endpoints + workers) talks to the
	// DIRECT 5432 connection in session mode, where Supabase caps sessions
	// (pool_size 15 on small projects). It must park almost nothing: boot
	// migrates, then only admin/worker traffic uses it. Min 0 parks zero
	// idle sessions; Max 3 bounds concurrent admin users + one worker.
	DBAdminPoolMin int
	DBAdminPoolMax int
	// Agent-chat per-IP sub-limit (router hardcodes 20/min today).
	AgentRateLimitPerMinute int
	// Staff-login brute-force controls. The rate counts every attempt for
	// one tenant/email; the lockout counts failed password checks inside
	// LoginLockoutMinutes. Both live in Redis and fail open on a cache
	// outage so a Redis incident cannot lock every operator out.
	LoginRateLimitPerMinute int
	LoginLockoutFailures    int
	LoginLockoutMinutes     int
	// Durable report storage (Supabase Storage). Empty URL/key keeps the
	// local-disk backend (dev/tests). Bucket must exist; objects are
	// private and app-proxied, never public.
	SupabaseURL        string
	SupabaseStorageKey string
	ReportBucket       string
	ReportMaxBytes     int
	// PWA Web Push (VAPID) for reminder delivery. Empty keys keep the
	// scheduler in preserve mode (nil sender): rows accumulate as
	// pending, nothing dead-letters. Set all three to go live.
	VAPIDPublicKey  string
	VAPIDPrivateKey string
	VAPIDSubject    string
	// BackgroundTickers runs this process's own background loops: the
	// 60s reminder ticker and the notify drain loop. Both mean the same
	// thing - "am I a long-lived process that can own background work?"
	//
	// true  = long-running hosts (Laragon, VPS, Railway). The process
	//         stays alive between ticks, so the loops actually run.
	// false = serverless (Vercel), where the function is destroyed
	//         between requests. The loops would never tick, so
	//         Supabase owns delivery instead: a pg_cron job calls the
	//         deliver-reminders Edge Function and a Database Webhook on
	//         notify_jobs INSERT handles notifications.
	//
	// Both drivers claim rows atomically (migration 030) so they can
	// never double-send; only one should be active per environment.
	// Leaving it true on serverless is not a correctness bug, but it
	// spends Active CPU on loops that can never fire.
	BackgroundTickers bool
	// RunMigrations applies embedded migrations at boot. It defaults to
	// true only for ENV=development; staging and production default to
	// false and run `cmd/migrate` as a deploy step. Vercel preview and
	// production may never set it true.
	RunMigrations bool
	// AllowRemoteDB is the explicit staging-only opt-in for a database
	// that is not on localhost. Development refuses remote databases
	// outright so a leftover production DSN can never be used by a
	// laptop boot.
	AllowRemoteDB bool
	// AllowInsecureDB is only for the loopback-bound docker-compose stack.
	// Vercel and reachable deployments must keep database TLS mandatory.
	AllowInsecureDB bool
	// AllowInsecureRedis is the docker-compose escape hatch for the
	// loopback-only local stack (plain redis:// on a private network).
	// It never applies to a remote cache by default; production uses
	// rediss:// with a password.
	AllowInsecureRedis bool
	// Agency plane (DFD ops: catalog, intake, portal, admin, agent API).
	// JWT_SECRET enables /api/v1/* + /api/agent/* + /mcp; empty disables
	// the plane (those routes answer 503) so existing proxy-only deploys
	// keep booting unchanged.
	AgencyJWTSecret string
	AgencyJWTTTL    time.Duration
	AgencyFrontend  string
	// PublicAPIHost is the canonical host used for direct-origin HTTPS
	// redirects. It must be configured explicitly in production.
	PublicAPIHost string
	// Google OAuth client ID (aud) for agency "Continue with Google".
	// Empty disables POST /api/v1/auth/google (503).
	GoogleClientID string
	// FrontendURL is the public app base for project-feature email
	// CTA links (dblessing reminders). Resolved by
	// projectFrontendURL: DBLESSING_FRONTEND_URL wins, FRONTEND_URL
	// is the legacy fallback, and a production loopback value is
	// dropped (empty = omit links, never fake them). It is NOT the
	// agency frontend - that is AgencyFrontend above.
	FrontendURL string
	// D'Blessing Google OAuth client ID (aud), bound to the dblessing
	// tenant specifically so agency and kos audiences never collapse
	// into one shared credential. Optional; empty = default ID only.
	DblessingGoogleClientID string
	// Resend email is the agency's only automated channel (OTP, password
	// reset, portal events). Empty fails closed outside development.
	ResendAPIKey string
	EmailFrom    string
	// Telegram agency alerts (worker jobs). Empty disables posting;
	// failures are logged honestly.
	TelegramBotToken string
	TelegramChatID   string
	// SignupEnabled gates self-service CLIENT registration. It defaults
	// to true in development and false in production: production must not
	// accept signups until EMAIL_FROM is on a Resend-verified domain (the
	// sandbox sender can only deliver to the Resend account owner).
	SignupEnabled bool
	// MCPEmailDailyCap bounds email_send (MCP tool + REST
	// /agent/email/send) per API key per UTC day. Default 100;
	// MCP_EMAIL_DAILY_CAP=0 disables the cap (tracked explicitly so
	// production boot can warn). An unparseable/negative value falls
	// back to the default and sets MCPEmailDailyCapInvalid for the
	// boot warning — a failed-closed default, unlike the strict
	// numeric knobs, because 100 is already the safe bound and a typo
	// here must not take the whole server down.
	MCPEmailDailyCap             int
	MCPEmailDailyCapExplicitZero bool
	MCPEmailDailyCapInvalid      bool
	// DFDRevalidateURL/DFDRevalidateSecret enable on-demand busts of the
	// DFDWebsite (Next.js) frontend cache after agency content mutations:
	// POST {DFDRevalidateURL}/api/revalidate with Bearer
	// DFDRevalidateSecret (must match the frontend's REVALIDATE_SECRET).
	// URL is a bare origin (scheme + host, no path). Both halves must be
	// set; exactly one set disables the client and warns loudly at
	// production/staging boot.
	DFDRevalidateURL    string
	DFDRevalidateSecret string
	// TurnstileSecretKey is the Cloudflare Turnstile server secret for
	// POST /leads (pairs with the frontend NEXT_PUBLIC_TURNSTILE_SITE_KEY).
	// Empty disables Turnstile verification (dark) while the honeypot,
	// min-time trap and lead idempotency stay active; staging/production
	// boot warns when it is unset.
	TurnstileSecretKey string
}

func Load() (*Config, error) {
	env := normalizeEnv(getenv("ENV", "development"))
	if err := validateEnv(env); err != nil {
		return nil, err
	}
	if err := validateDeployTarget(env); err != nil {
		return nil, err
	}
	frontendDefault := "https://dfdagency.vercel.app"
	if env != "production" {
		frontendDefault = "http://localhost:3000"
	}
	c := &Config{
		Port:                    getenv("PORT", "8080"),
		Env:                     env,
		DatabaseURL:             os.Getenv("DATABASE_URL"),
		PlatformDatabaseURL:     strings.TrimSpace(os.Getenv("PLATFORM_DATABASE_URL")),
		AgencyDatabaseURL:       strings.TrimSpace(os.Getenv("AGENCY_DATABASE_URL")),
		AuthDatabaseURL:         strings.TrimSpace(os.Getenv("AUTH_DATABASE_URL")),
		DatabaseAdminURL:        os.Getenv("DATABASE_ADMIN_URL"),
		ExpectedDBRef:           strings.TrimSpace(os.Getenv("EXPECTED_DB_REF")),
		RedisURL:                getenv("REDIS_URL", "localhost:6379"),
		LLMBaseURL:              getenv("LLM_BASE_URL", "https://opencode.ai/inference/go/openai/v1"),
		LLMAPIKey:               os.Getenv("LLM_API_KEY"),
		LLMModel:                getenv("LLM_MODEL", "hy4-flash"),
		LLMFallbackModel:        strings.TrimSpace(os.Getenv("LLM_FALLBACK_MODEL")),
		AdminAPIKey:             os.Getenv("ADMIN_API_KEY"),
		MFAEncryptionKey:        strings.TrimSpace(os.Getenv("MFA_ENCRYPTION_KEY")),
		ReportWorkerToken:       os.Getenv("REPORT_WORKER_TOKEN"),
		ScheduledWorkerToken:    strings.TrimSpace(os.Getenv("SCHEDULED_WORKER_TOKEN")),
		AllowOrigins:            splitCSV(getenv("ALLOW_ORIGINS", "*")),
		TrustedProxyCIDRs:       splitCSV(getenv("TRUSTED_PROXY_CIDRS", "")),
		TrustedProxyMode:        strings.ToLower(strings.TrimSpace(os.Getenv("TRUSTED_PROXY_MODE"))),
		SentryDSN:               os.Getenv("SENTRY_DSN"),
		SentryEnv:               getenv("SENTRY_ENV", ""),
		SentryRelease:           getenv("SENTRY_RELEASE", ""),
		SupabaseURL:             strings.TrimRight(getenv("SUPABASE_URL", ""), "/"),
		SupabaseStorageKey:      os.Getenv("SUPABASE_STORAGE_KEY"),
		ReportBucket:            getenv("REPORT_BUCKET", "reports"),
		AgencyJWTSecret:         os.Getenv("JWT_SECRET"),
		AgencyFrontend:          frontendURL(env, frontendDefault),
		PublicAPIHost:           strings.TrimSpace(os.Getenv("PUBLIC_API_HOST")),
		GoogleClientID:          strings.TrimSpace(os.Getenv("GOOGLE_CLIENT_ID")),
		DblessingGoogleClientID: strings.TrimSpace(os.Getenv("DBLESSING_GOOGLE_CLIENT_ID")),
		FrontendURL:             projectFrontendURL(env),
		ResendAPIKey:            os.Getenv("RESEND_API_KEY"),
		EmailFrom:               getenv("EMAIL_FROM", "DFD Agency <hello@dfdagency.com>"),
		TelegramBotToken:        strings.TrimSpace(os.Getenv("TELEGRAM_BOT_TOKEN")),
		TelegramChatID:          strings.TrimSpace(os.Getenv("TELEGRAM_CHAT_ID")),
		VAPIDPublicKey:          os.Getenv("VAPID_PUBLIC_KEY"),
		VAPIDPrivateKey:         os.Getenv("VAPID_PRIVATE_KEY"),
		VAPIDSubject:            getenv("VAPID_SUBJECT", "mailto:admin@localhost"),
		DFDRevalidateURL:        strings.TrimRight(strings.TrimSpace(os.Getenv("DFD_REVALIDATE_URL")), "/"),
		DFDRevalidateSecret:     strings.TrimSpace(os.Getenv("DFD_REVALIDATE_SECRET")),
		TurnstileSecretKey:      strings.TrimSpace(os.Getenv("TURNSTILE_SECRET_KEY")),
	}
	// Numeric knobs are strict: a typo or a negative value is a boot
	// error, never a silent fallback to a different limit. A silent
	// fallback made RATE_LIMIT_PER_MINUTE=-1 behave as 60 and made an
	// intended kill switch impossible to express.
	ints := []struct {
		name string
		dst  *int
		def  int
		zero bool // true when 0 is a valid value
	}{
		{"MAX_TOKENS_PER_REQUEST", &c.MaxTokensPerReq, 2048, false},
		{"LLM_MAX_CALLS_PER_TURN", &c.LLMMaxCallsPerTurn, 0, true},
		{"RATE_LIMIT_PER_MINUTE", &c.RateLimitPerMinute, 60, true},
		{"CAP_CALLS_CLIENT", &c.CapCallsClient, 20, false},
		{"CAP_CALLS_PEGAWAI", &c.CapCallsStaff, 80, false},
		{"CAP_CALLS_OWNER", &c.CapCallsOwner, 150, false},
		{"RPD_CALLS_CLIENT", &c.RPDCallsClient, 30, false},
		{"RPD_CALLS_PEGAWAI", &c.RPDCallsStaff, 80, false},
		{"RPD_CALLS_OWNER", &c.RPDCallsOwner, 150, false},
		{"DB_POOL_MIN", &c.DBPoolMin, 2, true},
		{"DB_POOL_MAX", &c.DBPoolMax, 20, false},
		{"DB_ADMIN_POOL_MIN", &c.DBAdminPoolMin, 0, true},
		{"DB_ADMIN_POOL_MAX", &c.DBAdminPoolMax, 3, false},
		{"AGENT_RATE_LIMIT_PER_MINUTE", &c.AgentRateLimitPerMinute, 20, true},
		{"LOGIN_RATE_LIMIT_PER_MINUTE", &c.LoginRateLimitPerMinute, 10, false},
		{"LOGIN_LOCKOUT_FAILURES", &c.LoginLockoutFailures, 5, false},
		{"LOGIN_LOCKOUT_MINUTES", &c.LoginLockoutMinutes, 15, false},
		{"REPORT_MAX_BYTES", &c.ReportMaxBytes, 15000000, false},
	}
	for _, f := range ints {
		n, err := getenvIntStrict(f.name, f.def, f.zero)
		if err != nil {
			return nil, err
		}
		*f.dst = n
	}
	var err error
	if c.CostInPerMtok, err = getenvFloatUnbounded("LLM_COST_IN_PER_MTOK", 0.07); err != nil {
		return nil, err
	}
	if c.CostOutPerMtok, err = getenvFloatUnbounded("LLM_COST_OUT_PER_MTOK", 0.28); err != nil {
		return nil, err
	}
	if c.TracesSampleRate, err = getenvFloat("TRACES_SAMPLE_RATE", 0.1); err != nil {
		return nil, err
	}
	if c.DBPoolMin > c.DBPoolMax {
		return nil, fmt.Errorf("DB_POOL_MIN (%d) must not exceed DB_POOL_MAX (%d)", c.DBPoolMin, c.DBPoolMax)
	}
	if c.DBPoolMax > 100 {
		return nil, fmt.Errorf("DB_POOL_MAX must be <= 100; got %d", c.DBPoolMax)
	}
	if c.DBAdminPoolMin > c.DBAdminPoolMax {
		return nil, fmt.Errorf("DB_ADMIN_POOL_MIN (%d) must not exceed DB_ADMIN_POOL_MAX (%d)", c.DBAdminPoolMin, c.DBAdminPoolMax)
	}
	if c.DBAdminPoolMax > 20 {
		return nil, fmt.Errorf("DB_ADMIN_POOL_MAX must be <= 20; got %d", c.DBAdminPoolMax)
	}
	if c.MaxTokensPerReq > 32768 {
		return nil, fmt.Errorf("MAX_TOKENS_PER_REQUEST must be <= 32768; got %d", c.MaxTokensPerReq)
	}
	if c.ReportMaxBytes > 100<<20 {
		return nil, fmt.Errorf("REPORT_MAX_BYTES must be <= 100 MiB; got %d", c.ReportMaxBytes)
	}
	jwtHours, err := getenvIntStrict("JWT_TTL_HOURS", 24, false)
	if err != nil {
		return nil, err
	}
	if jwtHours < 1 || jwtHours > 2160 {
		return nil, fmt.Errorf("JWT_TTL_HOURS must be 1-2160 (90 days max); got %d", jwtHours)
	}
	c.AgencyJWTTTL = time.Duration(jwtHours) * time.Hour
	// Strict booleans: an unrecognised value is a boot error, not a
	// silent default. BACKGROUND_TICKERS=off used to leave the loops ON
	// (only the literal "false" disabled them), burning Active CPU on
	// serverless while the operator believed they were off.
	if c.BackgroundTickers, err = getenvBool("BACKGROUND_TICKERS", true); err != nil {
		return nil, err
	}
	// Boot migrations are a local-development convenience, not a
	// production behaviour. Staging and production default to false and
	// run `cmd/migrate` as a deploy step. Vercel preview/production may
	// never opt back in: a preview deployment must not apply DDL.
	defaultRunMigrations := c.Env == "development"
	if c.RunMigrations, err = getenvBool("RUN_MIGRATIONS", defaultRunMigrations); err != nil {
		return nil, err
	}
	if err := validateVercelMigrations(c); err != nil {
		return nil, err
	}
	if c.AllowRemoteDB, err = getenvBool("ALLOW_REMOTE_DB", false); err != nil {
		return nil, err
	}
	if c.AllowInsecureDB, err = getenvBool("ALLOW_INSECURE_DB", false); err != nil {
		return nil, err
	}
	if c.AllowInsecureRedis, err = getenvBool("ALLOW_INSECURE_REDIS", false); err != nil {
		return nil, err
	}
	if c.SignupEnabled, err = getenvBool("SIGNUP_ENABLED", !strings.EqualFold(c.Env, "production")); err != nil {
		return nil, err
	}
	if c.RequireOwnerMFA, err = getenvBool("REQUIRE_OWNER_MFA", false); err != nil {
		return nil, err
	}
	// MCP_EMAIL_DAILY_CAP: default 100, 0 disables, invalid falls back
	// to the default (see field doc for why this one is not strict).
	c.MCPEmailDailyCap = 100
	if raw, present := os.LookupEnv("MCP_EMAIL_DAILY_CAP"); present {
		if v, perr := strconv.Atoi(strings.TrimSpace(raw)); perr != nil || v < 0 {
			c.MCPEmailDailyCapInvalid = true
		} else {
			c.MCPEmailDailyCap = v
			c.MCPEmailDailyCapExplicitZero = v == 0
		}
	}
	if c.DBSimpleProtocol, err = getenvBool("DB_USE_SIMPLE_PROTOCOL", false); err != nil {
		return nil, err
	}
	if c.DatabaseURL == "" {
		return nil, errors.New("DATABASE_URL is required")
	}
	// Development may double the runtime/admin credentials for a local
	// stack. Staging and production must provision platform_admin and
	// agency_runtime explicitly: silently reusing DATABASE_URL would put
	// the admin surface (or the agency plane) back on app_runtime, and
	// reusing DATABASE_ADMIN_URL would put a superuser back in the server.
	if c.Env == "development" {
		if c.PlatformDatabaseURL == "" {
			c.PlatformDatabaseURL = c.DatabaseAdminURL
			if c.PlatformDatabaseURL == "" {
				c.PlatformDatabaseURL = c.DatabaseURL
			}
		}
		if c.AgencyDatabaseURL == "" {
			c.AgencyDatabaseURL = c.DatabaseURL
		}
		if c.AuthDatabaseURL == "" {
			// Local development may use the admin DSN for auth because the
			// dedicated auth_runtime role is created by migration 107. It is
			// never served in staging/production.
			c.AuthDatabaseURL = c.DatabaseAdminURL
			if c.AuthDatabaseURL == "" {
				c.AuthDatabaseURL = c.DatabaseURL
			}
		}
	}
	if c.PlatformDatabaseURL == "" {
		return nil, errors.New("PLATFORM_DATABASE_URL is required outside development (role platform_admin)")
	}
	if c.AgencyDatabaseURL == "" {
		return nil, errors.New("AGENCY_DATABASE_URL is required outside development (role agency_runtime)")
	}
	if c.AuthDatabaseURL == "" {
		return nil, errors.New("AUTH_DATABASE_URL is required outside development (role auth_runtime)")
	}
	if c.MFAEncryptionKey != "" {
		key, err := base64.StdEncoding.DecodeString(c.MFAEncryptionKey)
		if err != nil || len(key) != 32 {
			return nil, errors.New("MFA_ENCRYPTION_KEY must be base64-encoded 32 bytes")
		}
	}
	if c.RequireOwnerMFA && c.MFAEncryptionKey == "" && c.Env != "development" {
		return nil, errors.New("MFA_ENCRYPTION_KEY is required when REQUIRE_OWNER_MFA=true")
	}
	if c.LLMAPIKey == "" {
		return nil, errors.New("LLM_API_KEY is required")
	}
	if c.AdminAPIKey == "" {
		return nil, errors.New("ADMIN_API_KEY is required")
	}
	if err := validateDatabaseTargets(c); err != nil {
		return nil, err
	}
	if err := validateRuntimeRole(c); err != nil {
		return nil, err
	}
	if err := validateRedisTarget(c); err != nil {
		return nil, err
	}
	if err := validateTrustedProxies(c.TrustedProxyCIDRs); err != nil {
		return nil, err
	}
	if c.TrustedProxyMode == "" && c.Env == "development" {
		c.TrustedProxyMode = "overwrite"
	}
	if c.TrustedProxyMode == "" && strings.TrimSpace(os.Getenv("VERCEL")) == "1" {
		c.TrustedProxyMode = "overwrite"
	}
	if c.TrustedProxyMode != "overwrite" && c.TrustedProxyMode != "append" {
		return nil, errors.New("TRUSTED_PROXY_MODE must be overwrite or append outside development")
	}
	if c.Env != "development" && len(strings.TrimSpace(c.LLMAPIKey)) < 20 {
		return nil, errors.New("LLM_API_KEY must be at least 20 characters outside development")
	}
	if c.PublicAPIHost == "" && c.Env == "production" {
		c.PublicAPIHost = "agents-proxy-nine.vercel.app"
	}
	if c.PublicAPIHost != "" {
		u, err := url.Parse("https://" + c.PublicAPIHost)
		if err != nil || u.Host != c.PublicAPIHost || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
			return nil, errors.New("PUBLIC_API_HOST must be a bare canonical hostname (optional port, no scheme/path)")
		}
	}
	if c.DFDRevalidateURL != "" {
		u, err := url.Parse(c.DFDRevalidateURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
			return nil, errors.New("DFD_REVALIDATE_URL must be a bare origin (scheme + host, no path/query), e.g. https://dfdagency.vercel.app")
		}
	}
	if c.AgencyJWTSecret != "" && len(c.AgencyJWTSecret) < 32 {
		return nil, errors.New("JWT_SECRET must be at least 32 characters when set")
	}
	// ENV=production tightens CORS: a wildcard origin in production is
	// a quota-burn hole (any site can call the public endpoints), so it
	// fails boot instead of serving. Documented in .env.example.
	if strings.EqualFold(c.Env, "production") {
		for _, o := range c.AllowOrigins {
			if o == "*" {
				return nil, errors.New("ALLOW_ORIGINS must not contain '*' when ENV=production")
			}
		}
	}
	return c, nil
}

// SecureCookies reports whether session cookies must carry the Secure flag.
// Production and staging are HTTPS by definition; a Vercel preview is HTTPS
// even when its ENV label is development. Only a process explicitly labelled
// development and not running on Vercel may use plain HTTP.
func (c *Config) SecureCookies() bool {
	if c == nil {
		return false
	}
	return c.Env != "development" || strings.TrimSpace(os.Getenv("VERCEL")) != ""
}

// normalizeEnv makes ENV forgiving about case and stray whitespace while
// still rejecting unknown values. "prod" is not production; it is a typo.
func normalizeEnv(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

func validateEnv(env string) error {
	switch env {
	case "development", "staging", "production":
		return nil
	default:
		return fmt.Errorf("ENV must be development, staging, or production; got %q", env)
	}
}

// validateDeployTarget keeps Vercel's own target and ENV from drifting
// apart. A preview build that claims to be production used to receive the
// production database and a boot-time migration default; that combination
// is exactly what this rejects before any connection is opened.
func validateDeployTarget(env string) error {
	switch normalizeEnv(os.Getenv("VERCEL_ENV")) {
	case "":
		return nil
	case "production":
		if env != "production" {
			return fmt.Errorf("VERCEL_ENV=production requires ENV=production, got %q", env)
		}
	case "preview":
		if env == "production" {
			return errors.New("VERCEL_ENV=preview must not use ENV=production; remove production environment variables from Preview")
		}
	}
	return nil
}

// validateVercelMigrations makes boot-time DDL impossible on Vercel. A
// preview must never migrate a database, and production migrations are a
// separate approved deploy step (db-migrate workflow).
func validateVercelMigrations(c *Config) error {
	if !c.RunMigrations {
		return nil
	}
	switch normalizeEnv(os.Getenv("VERCEL_ENV")) {
	case "production", "preview":
		return fmt.Errorf("RUN_MIGRATIONS must be false on Vercel (%s); run the db-migrate workflow instead", normalizeEnv(os.Getenv("VERCEL_ENV")))
	}
	return nil
}

// validateDatabaseTargets enforces the environment boundary on database
// hosts. Development is local-only, full stop. Staging may reach its own
// remote database, but only with an explicit ALLOW_REMOTE_DB=true. A
// production DSN on a laptop is the exact failure this catches.
func isLocalCompose(c *Config) bool {
	return c != nil && c.Env == "staging" && strings.EqualFold(strings.TrimSpace(os.Getenv("LOCAL_COMPOSE")), "true") && strings.TrimSpace(os.Getenv("VERCEL")) == ""
}

func validateDatabaseTargets(c *Config) error {
	if c.AllowInsecureDB && c.Env != "development" && !isLocalCompose(c) {
		return errors.New("ALLOW_INSECURE_DB is for the local docker-compose stack only; staging/production must use TLS database DSNs")
	}
	// DATABASE_ADMIN_URL is a deploy-step credential now. The server only
	// requires it when it is about to apply migrations itself.
	if c.Env != "development" && c.RunMigrations && strings.TrimSpace(c.DatabaseAdminURL) == "" {
		return errors.New("DATABASE_ADMIN_URL is required when RUN_MIGRATIONS=true outside development")
	}
	if c.Env != "development" {
		for _, target := range []struct {
			name string
			dsn  string
		}{
			{"DATABASE_URL", c.DatabaseURL},
			{"PLATFORM_DATABASE_URL", c.PlatformDatabaseURL},
			{"AGENCY_DATABASE_URL", c.AgencyDatabaseURL},
			{"AUTH_DATABASE_URL", c.AuthDatabaseURL},
			{"DATABASE_ADMIN_URL", c.DatabaseAdminURL},
		} {
			host, ok := dsnHost(target.dsn)
			if ok && !isLoopbackHost(host) && c.Env == "production" {
				if !c.AllowInsecureDB {
					if err := requireDatabaseTLS(target.name, target.dsn); err != nil {
						return err
					}
				}
				continue
			}
			if ok && !isLoopbackHost(host) && c.Env == "staging" && !c.AllowRemoteDB {
				return fmt.Errorf("%s points at remote host %q while ENV=staging without ALLOW_REMOTE_DB=true", target.name, host)
			}
			if ok && !isLoopbackHost(host) && c.Env == "staging" {
				if !c.AllowInsecureDB {
					if err := requireDatabaseTLS(target.name, target.dsn); err != nil {
						return err
					}
				}
			}
		}
	} else {
		for _, target := range []struct {
			name string
			dsn  string
		}{
			{"DATABASE_URL", c.DatabaseURL},
			{"PLATFORM_DATABASE_URL", c.PlatformDatabaseURL},
			{"AGENCY_DATABASE_URL", c.AgencyDatabaseURL},
			{"AUTH_DATABASE_URL", c.AuthDatabaseURL},
			{"DATABASE_ADMIN_URL", c.DatabaseAdminURL},
		} {
			if target.dsn == "" {
				continue
			}
			host, ok := dsnHost(target.dsn)
			if !ok {
				// Let pgx report a malformed DSN at connect time; the
				// guard is about reachable remote hosts, not URL lint.
				continue
			}
			if isLoopbackHost(host) {
				continue
			}
			if c.Env == "staging" && c.AllowRemoteDB {
				continue
			}
			return fmt.Errorf("%s points at remote host %q while ENV=%s; local development must use localhost, and only staging may opt in with ALLOW_REMOTE_DB=true", target.name, host, c.Env)
		}
	}
	if isLocalCompose(c) {
		for _, target := range []struct {
			name string
			dsn  string
		}{
			{"DATABASE_URL", c.DatabaseURL},
			{"PLATFORM_DATABASE_URL", c.PlatformDatabaseURL},
			{"AGENCY_DATABASE_URL", c.AgencyDatabaseURL},
			{"AUTH_DATABASE_URL", c.AuthDatabaseURL},
			{"DATABASE_ADMIN_URL", c.DatabaseAdminURL},
		} {
			if target.dsn == "" {
				continue
			}
			host, ok := dsnHost(target.dsn)
			if !ok || (host != "postgres" && !isLoopbackHost(host)) {
				return fmt.Errorf("%s: LOCAL_COMPOSE permits only the postgres service or loopback, got %q", target.name, host)
			}
		}
	}
	// A remote staging/production database without a project-ref pin is the
	// copied-DSN failure this guard exists to stop. Loopback test targets
	// may omit it; a real deployment may not.
	if c.Env != "development" && strings.TrimSpace(c.ExpectedDBRef) == "" {
		for _, dsn := range []string{
			c.DatabaseURL, c.PlatformDatabaseURL, c.AgencyDatabaseURL,
			c.AuthDatabaseURL, c.DatabaseAdminURL,
		} {
			if dsn == "" {
				continue
			}
			host, ok := dsnHost(dsn)
			if ok && !isLoopbackHost(host) {
				return errors.New("EXPECTED_DB_REF is required for a remote staging or production database")
			}
		}
	}
	return validateExpectedDBRef(c)
}

func requireDatabaseTLS(name, dsn string) error {
	raw := strings.TrimSpace(dsn)
	if _, err := pgx.ParseConfig(raw); err != nil {
		return fmt.Errorf("%s: cannot parse database DSN: %w", name, err)
	}
	mode := ""
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil {
			return fmt.Errorf("%s: cannot parse database URL: %w", name, err)
		}
		mode = strings.ToLower(u.Query().Get("sslmode"))
	} else {
		for _, field := range strings.Fields(raw) {
			key, value, ok := strings.Cut(field, "=")
			if ok && strings.EqualFold(key, "sslmode") {
				mode = strings.ToLower(strings.Trim(value, "'\""))
				break
			}
		}
	}
	switch mode {
	case "require", "verify-ca", "verify-full":
		return nil
	default:
		return fmt.Errorf("%s must set sslmode=require (or verify-full) for a remote database", name)
	}
}

// validateExpectedDBRef makes the environment boundary identity-based, not
// just host-based. Staging and production use different Supabase projects,
// but both are remote; a copied DSN would otherwise boot happily. The ref is
// validated from the pooler username ("role.<ref>") or a direct host
// ("db.<ref>.supabase.co"). Empty disables the check.
func validateExpectedDBRef(c *Config) error {
	ref := strings.TrimSpace(c.ExpectedDBRef)
	if ref == "" {
		return nil
	}
	for _, target := range []struct {
		name string
		dsn  string
	}{
		{"DATABASE_URL", c.DatabaseURL},
		{"PLATFORM_DATABASE_URL", c.PlatformDatabaseURL},
		{"AGENCY_DATABASE_URL", c.AgencyDatabaseURL},
		{"AUTH_DATABASE_URL", c.AuthDatabaseURL},
		{"DATABASE_ADMIN_URL", c.DatabaseAdminURL},
	} {
		if target.dsn == "" {
			continue
		}
		if host, ok := dsnHost(target.dsn); ok && isLoopbackHost(host) {
			continue
		}
		ok, err := dsnMatchesRef(target.dsn, ref)
		if err != nil {
			return fmt.Errorf("%s: cannot verify EXPECTED_DB_REF: %w", target.name, err)
		}
		if !ok {
			return fmt.Errorf("%s does not belong to EXPECTED_DB_REF; refusing to use another environment's database", target.name)
		}
	}
	return nil
}

func dsnMatchesRef(dsn, ref string) (bool, error) {
	cfg, err := pgx.ParseConfig(strings.TrimSpace(dsn))
	if err != nil {
		return false, err
	}
	user := strings.ToLower(cfg.User)
	if user == ref || strings.HasSuffix(user, "."+ref) {
		return true, nil
	}
	host := strings.ToLower(cfg.Host)
	if host == ref || strings.HasPrefix(host, ref+".") || strings.Contains(host, "."+ref+".") {
		return true, nil
	}
	return false, nil
}

func dsnHost(dsn string) (string, bool) {
	if strings.TrimSpace(dsn) == "" {
		return "", false
	}
	cfg, err := pgx.ParseConfig(strings.TrimSpace(dsn))
	if err != nil || strings.TrimSpace(cfg.Host) == "" {
		return "", false
	}
	return strings.ToLower(cfg.Host), true
}

func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// frontendURL never lets a leftover localhost value reach a production
// deployment (invoice/welcome links and portal emails would point nowhere).
func frontendURL(env, def string) string {
	v := strings.TrimRight(getenv("FRONTEND_URL", def), "/")
	if strings.EqualFold(env, "production") && strings.Contains(strings.ToLower(v), "localhost") {
		return def
	}
	return v
}

// projectFrontendURL resolves the public base for project-feature
// email CTAs. DBLESSING_FRONTEND_URL wins when set (one backend may
// front several project frontends beside the agency one);
// FRONTEND_URL remains the fallback for single-frontend deploys.
// There is NO localhost default: empty simply omits CTA links. In
// production a loopback value is dropped to empty - a copied
// localhost env must never reach tenant inboxes.
func projectFrontendURL(env string) string {
	v := strings.TrimRight(strings.TrimSpace(os.Getenv("DBLESSING_FRONTEND_URL")), "/")
	if v == "" {
		v = strings.TrimRight(strings.TrimSpace(os.Getenv("FRONTEND_URL")), "/")
	}
	if strings.EqualFold(env, "production") && v != "" {
		if u, err := url.Parse(v); err == nil && isLoopbackHost(u.Hostname()) {
			return ""
		}
		if strings.Contains(strings.ToLower(v), "localhost") {
			return ""
		}
	}
	return v
}

func getenv(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

// getenvIntStrict parses an integer knob. Empty means def. Anything
// unparsable, negative, or (when zeroAllowed is false) zero is a boot
// error: a typo must never silently become a different limit, and a
// negative rate limit must never disable a money guard by accident.
func getenvIntStrict(k string, def int, zeroAllowed bool) (int, error) {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("invalid integer for %s: %q", k, v)
	}
	if n < 0 || (!zeroAllowed && n == 0) {
		if zeroAllowed {
			return 0, fmt.Errorf("%s must be >= 0; got %d", k, n)
		}
		return 0, fmt.Errorf("%s must be > 0; got %d", k, n)
	}
	return n, nil
}

// validateRuntimeRole rejects a runtime DSN whose role can bypass RLS.
// The runtime pool is the RLS boundary: if DATABASE_URL is the superuser
// (or a role Supabase treats as one), every tenant policy is decorative.
// The admin pool is the only place a superuser DSN is legal.
func validateRuntimeRole(c *Config) error {
	if c.Env == "development" {
		return nil
	}
	targets := []struct {
		name string
		dsn  string
		want string
	}{
		{"DATABASE_URL", c.DatabaseURL, "app_runtime"},
		{"PLATFORM_DATABASE_URL", c.PlatformDatabaseURL, "platform_admin"},
		{"AGENCY_DATABASE_URL", c.AgencyDatabaseURL, "agency_runtime"},
		{"AUTH_DATABASE_URL", c.AuthDatabaseURL, "auth_runtime"},
	}
	for _, target := range targets {
		if target.dsn == "" {
			continue
		}
		cfg, err := pgx.ParseConfig(strings.TrimSpace(target.dsn))
		if err != nil {
			return fmt.Errorf("%s: invalid database DSN: %w", target.name, err)
		}
		user := strings.ToLower(strings.TrimSpace(cfg.User))
		// Supabase pooler usernames are "role.<project-ref>"; the role is
		// the part before the first dot.
		if i := strings.IndexByte(user, '.'); i > 0 {
			user = user[:i]
		}
		if user != target.want {
			return fmt.Errorf("%s must use role %q, got %q", target.name, target.want, user)
		}
	}
	return nil
}

// validateRedisTarget keeps cache traffic (token hashes, entitlements,
// quota counters) off plaintext links outside development. Upstash and
// every managed Redis offer TLS; a copied redis:// URL is a silent
// downgrade, not a convenience.
// validateTrustedProxies rejects malformed or dangerously broad proxy
// ranges. A bare address is a single host; a /0 trust would let every caller
// choose its own rate-limit bucket.
func validateTrustedProxies(cidrs []string) error {
	for _, raw := range cidrs {
		part := strings.TrimSpace(raw)
		if part == "" {
			continue
		}
		if !strings.Contains(part, "/") {
			if _, err := netip.ParseAddr(part); err != nil {
				return fmt.Errorf("invalid TRUSTED_PROXY_CIDRS entry %q", part)
			}
			continue
		}
		p, err := netip.ParsePrefix(part)
		if err != nil {
			return fmt.Errorf("invalid TRUSTED_PROXY_CIDRS entry %q: %w", part, err)
		}
		if p.Bits() == 0 {
			return fmt.Errorf("TRUSTED_PROXY_CIDRS entry %q trusts every address", part)
		}
	}
	return nil
}

func validateRedisTarget(c *Config) error {
	raw := strings.TrimSpace(c.RedisURL)
	if raw == "" {
		return nil
	}
	addr := raw
	if !strings.Contains(addr, "://") {
		addr = "redis://" + addr
	}
	u, err := url.Parse(addr)
	if err != nil {
		// Let the Redis client report malformed URLs consistently.
		return nil
	}
	if c.Env == "development" {
		return nil
	}
	if c.AllowInsecureRedis {
		if !isLocalCompose(c) {
			return errors.New("ALLOW_INSECURE_REDIS is for the local docker-compose stack only; staging/production must use rediss://")
		}
		host := strings.ToLower(u.Hostname())
		if host != "redis" && !isLoopbackHost(host) {
			return errors.New("LOCAL_COMPOSE Redis must use the redis service or loopback")
		}
		return nil
	}
	if u.Scheme != "rediss" {
		return fmt.Errorf("REDIS_URL must use rediss:// outside development; got scheme %q", u.Scheme)
	}
	if u.User == nil {
		return errors.New("REDIS_URL must carry a password outside development")
	}
	if pw, ok := u.User.Password(); !ok || pw == "" {
		return errors.New("REDIS_URL must carry a password outside development")
	}
	if isLoopbackHost(strings.ToLower(u.Hostname())) {
		return errors.New("REDIS_URL must not point at localhost outside development")
	}
	return nil
}

// getenvBool parses a boolean knob strictly. Empty means def; recognised
// true/false spellings (case-insensitive, with common synonyms) apply;
// anything else is an error so a typo can never silently enable
// background CPU burn or silently disable a protocol flag.
func getenvBool(k string, def bool) (bool, error) {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(k)))
	if v == "" {
		return def, nil
	}
	switch v {
	case "1", "true", "yes", "y", "on", "enable", "enabled":
		return true, nil
	case "0", "false", "no", "n", "off", "disable", "disabled":
		return false, nil
	default:
		return def, fmt.Errorf("invalid boolean for %s: %q", k, strings.TrimSpace(os.Getenv(k)))
	}
}

func getenvFloat(k string, def float64) (float64, error) {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		return def, nil
	}
	f, err := strconv.ParseFloat(v, 64)
	// Exactly 0 is valid (disables sampling); NaN/Inf never are.
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f > 1 {
		return 0, fmt.Errorf("%s must be a finite number between 0 and 1; got %q", k, v)
	}
	return f, nil
}

// getenvFloatUnbounded parses a finite non-negative float with no upper
// bound (prices, timeouts-as-seconds). Invalid values fail boot.
func getenvFloatUnbounded(k string, def float64) (float64, error) {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		return def, nil
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 {
		return 0, fmt.Errorf("%s must be a finite non-negative number; got %q", k, v)
	}
	return f, nil
}

func splitCSV(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// String redacts secrets for safe logging.
func (c *Config) String() string {
	return fmt.Sprintf(
		"Config{port=%s env=%s db=%s platform=%s agency=%s auth=%s db_admin=%s redis=%s llm_base=%s llm_model=%s admin_key=%s mfa_key=%t require_owner_mfa=%t report_worker_key=%s scheduled_worker_key=%s max_tokens=%d rate_limit=%d login_rate=%d login_lockout=%d/%dm mcp_email_daily_cap=%d origins=%v proxies=%v mode=%s sentry=%s sentry_env=%s sentry_release=%s traces=%.2f pool_min=%d pool_max=%d simple_proto=%t reports=%s/%s max_report_bytes=%d vapid=%t BACKGROUND_TICKERS=%t RUN_MIGRATIONS=%t ALLOW_REMOTE_DB=%t ALLOW_INSECURE_DB=%t agency=%t frontend=%s public_api=%s dfd_revalidate_url=%s dfd_revalidate_token=%t turnstile=%t}",
		c.Port, c.Env, redactDSN(c.DatabaseURL), redactDSN(c.PlatformDatabaseURL), redactDSN(c.AgencyDatabaseURL), redactDSN(c.AuthDatabaseURL), redactDSN(c.DatabaseAdminURL), redactDSN(c.RedisURL), redactDSN(c.LLMBaseURL), c.LLMModel,
		redact(c.AdminAPIKey), c.MFAEncryptionKey != "", c.RequireOwnerMFA,
		redact(c.ReportWorkerToken), redact(c.ScheduledWorkerToken), c.MaxTokensPerReq, c.RateLimitPerMinute,
		c.LoginRateLimitPerMinute, c.LoginLockoutFailures, c.LoginLockoutMinutes, c.MCPEmailDailyCap, c.AllowOrigins, c.TrustedProxyCIDRs, c.TrustedProxyMode,
		redactDSN(c.SentryDSN), c.SentryEnv, c.SentryRelease, c.TracesSampleRate,
		c.DBPoolMin, c.DBPoolMax, c.DBSimpleProtocol, reportBackend(c), c.ReportBucket, c.ReportMaxBytes, c.VAPIDPrivateKey != "", c.BackgroundTickers, c.RunMigrations,
		c.AllowRemoteDB, c.AllowInsecureDB, c.AgencyJWTSecret != "", c.AgencyFrontend, c.PublicAPIHost,
		c.DFDRevalidateURL, c.DFDRevalidateSecret != "", c.TurnstileSecretKey != "",
	)
}

// reportBackend names the report backend without leaking the key.
func reportBackend(c *Config) string {
	if c.SupabaseURL != "" && c.SupabaseStorageKey != "" {
		return "supabase"
	}
	return "local"
}

// redact never reveals any part of a secret. A 4-character prefix is
// still 4 characters of a high-value key, and it is enough to confirm a
// guess during an offline search.
func redact(s string) string {
	if s == "" {
		return ""
	}
	return "***"
}

func redactDSN(dsn string) string {
	if dsn == "" {
		return ""
	}
	if strings.Contains(dsn, "://") {
		u, err := url.Parse(strings.TrimSpace(dsn))
		if err != nil {
			return "***"
		}
		// Drop userinfo and every password-bearing query field. Returning
		// the raw URL when userinfo is absent used to leak ?password=...
		// and Sentry-style secret query parameters.
		u.User = nil
		q := u.Query()
		for key := range q {
			lower := strings.ToLower(key)
			if strings.Contains(lower, "password") || strings.Contains(lower, "passwd") ||
				lower == "pass" || lower == "pwd" || strings.Contains(lower, "secret") ||
				strings.Contains(lower, "token") || strings.Contains(lower, "key") {
				q.Del(key)
			}
		}
		u.RawQuery = q.Encode()
		return u.String()
	}
	cfg, err := pgx.ParseConfig(strings.TrimSpace(dsn))
	if err != nil {
		return "***"
	}
	tls := "disable"
	if cfg.TLSConfig != nil {
		tls = "require"
	}
	return fmt.Sprintf("host=%s user=%s dbname=%s sslmode=%s", cfg.Host, cfg.User, cfg.Database, tls)
}
