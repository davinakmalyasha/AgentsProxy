package config

import (
	"os"
	"strings"
	"testing"
)

func TestLoad_MissingRequired(t *testing.T) {
	t.Setenv("DATABASE_URL", "")
	t.Setenv("LLM_API_KEY", "")
	t.Setenv("ADMIN_API_KEY", "")
	if _, err := Load(); err == nil {
		t.Fatal("expected error when required vars missing")
	}
}

func TestLoad_Defaults(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://u@localhost/d")
	t.Setenv("LLM_API_KEY", "sk-test")
	t.Setenv("ADMIN_API_KEY", "admin-secret")
	t.Setenv("PORT", "")
	t.Setenv("REDIS_URL", "")
	t.Setenv("MAX_TOKENS_PER_REQUEST", "")
	t.Setenv("RATE_LIMIT_PER_MINUTE", "")
	t.Setenv("ALLOW_ORIGINS", "")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.Port != "8080" {
		t.Errorf("Port default: %s", c.Port)
	}
	if c.RedisURL != "localhost:6379" {
		t.Errorf("RedisURL default: %s", c.RedisURL)
	}
	if c.MaxTokensPerReq != 2048 {
		t.Errorf("MaxTokens default: %d", c.MaxTokensPerReq)
	}
	if c.RateLimitPerMinute != 60 {
		t.Errorf("RateLimit default: %d", c.RateLimitPerMinute)
	}
	if len(c.AllowOrigins) != 1 || c.AllowOrigins[0] != "*" {
		t.Errorf("AllowOrigins default: %v", c.AllowOrigins)
	}
}

func TestLoad_MCPEmailDailyCap(t *testing.T) {
	load := func(t *testing.T) *Config {
		t.Helper()
		t.Setenv("DATABASE_URL", "postgres://u@localhost/d")
		t.Setenv("LLM_API_KEY", "x")
		t.Setenv("ADMIN_API_KEY", "x")
		c, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	t.Run("explicit zero disables and is tracked", func(t *testing.T) {
		t.Setenv("MCP_EMAIL_DAILY_CAP", "0")
		c := load(t)
		if c.MCPEmailDailyCap != 0 || !c.MCPEmailDailyCapExplicitZero || c.MCPEmailDailyCapInvalid {
			t.Errorf("cap=%d explicitZero=%v invalid=%v want 0/true/false", c.MCPEmailDailyCap, c.MCPEmailDailyCapExplicitZero, c.MCPEmailDailyCapInvalid)
		}
	})
	t.Run("positive value", func(t *testing.T) {
		t.Setenv("MCP_EMAIL_DAILY_CAP", "7")
		c := load(t)
		if c.MCPEmailDailyCap != 7 || c.MCPEmailDailyCapExplicitZero || c.MCPEmailDailyCapInvalid {
			t.Errorf("cap=%d explicitZero=%v invalid=%v want 7/false/false", c.MCPEmailDailyCap, c.MCPEmailDailyCapExplicitZero, c.MCPEmailDailyCapInvalid)
		}
	})
	t.Run("invalid falls back to default 100", func(t *testing.T) {
		t.Setenv("MCP_EMAIL_DAILY_CAP", "bogus")
		c := load(t)
		if c.MCPEmailDailyCap != 100 || !c.MCPEmailDailyCapInvalid || c.MCPEmailDailyCapExplicitZero {
			t.Errorf("cap=%d explicitZero=%v invalid=%v want 100/false/true", c.MCPEmailDailyCap, c.MCPEmailDailyCapExplicitZero, c.MCPEmailDailyCapInvalid)
		}
	})
	t.Run("negative falls back to default 100", func(t *testing.T) {
		t.Setenv("MCP_EMAIL_DAILY_CAP", "-3")
		c := load(t)
		if c.MCPEmailDailyCap != 100 || !c.MCPEmailDailyCapInvalid {
			t.Errorf("cap=%d invalid=%v want 100/true", c.MCPEmailDailyCap, c.MCPEmailDailyCapInvalid)
		}
	})
	t.Run("unset defaults to 100 without warnings", func(t *testing.T) {
		if orig, had := os.LookupEnv("MCP_EMAIL_DAILY_CAP"); had {
			if err := os.Unsetenv("MCP_EMAIL_DAILY_CAP"); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Setenv("MCP_EMAIL_DAILY_CAP", orig) })
		}
		c := load(t)
		if c.MCPEmailDailyCap != 100 || c.MCPEmailDailyCapExplicitZero || c.MCPEmailDailyCapInvalid {
			t.Errorf("cap=%d explicitZero=%v invalid=%v want 100/false/false", c.MCPEmailDailyCap, c.MCPEmailDailyCapExplicitZero, c.MCPEmailDailyCapInvalid)
		}
	})
}

func TestLoad_DFDRevalidate(t *testing.T) {
	t.Run("both set, trailing slash stripped", func(t *testing.T) {
		baseEnv(t)
		t.Setenv("DFD_REVALIDATE_URL", "https://dfdagency.vercel.app/")
		t.Setenv("DFD_REVALIDATE_SECRET", "test-revalidate-secret")
		c, err := Load()
		if err != nil {
			t.Fatalf("load: %v", err)
		}
		if c.DFDRevalidateURL != "https://dfdagency.vercel.app" || c.DFDRevalidateSecret != "test-revalidate-secret" {
			t.Errorf("url=%q secret-set=%t, want trimmed origin + secret", c.DFDRevalidateURL, c.DFDRevalidateSecret != "")
		}
		if s := c.String(); strings.Contains(s, "test-revalidate-secret") {
			t.Errorf("config String leaked the revalidate secret: %s", s)
		}
	})
	t.Run("half set still loads (boot warning is main.go's job)", func(t *testing.T) {
		baseEnv(t)
		t.Setenv("DFD_REVALIDATE_URL", "https://dfdagency.vercel.app")
		t.Setenv("DFD_REVALIDATE_SECRET", "")
		c, err := Load()
		if err != nil {
			t.Fatalf("load: %v", err)
		}
		if c.DFDRevalidateURL == "" || c.DFDRevalidateSecret != "" {
			t.Errorf("url=%q secret=%q, want url set only", c.DFDRevalidateURL, c.DFDRevalidateSecret)
		}
	})
	t.Run("unset defaults to disabled", func(t *testing.T) {
		baseEnv(t)
		t.Setenv("DFD_REVALIDATE_URL", "")
		t.Setenv("DFD_REVALIDATE_SECRET", "")
		c, err := Load()
		if err != nil {
			t.Fatalf("load: %v", err)
		}
		if c.DFDRevalidateURL != "" || c.DFDRevalidateSecret != "" {
			t.Errorf("url=%q secret-set=%t, want both empty", c.DFDRevalidateURL, c.DFDRevalidateSecret != "")
		}
	})
	t.Run("path-bearing URL is a boot error", func(t *testing.T) {
		baseEnv(t)
		t.Setenv("DFD_REVALIDATE_URL", "https://dfdagency.vercel.app/some/path")
		t.Setenv("DFD_REVALIDATE_SECRET", "x")
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "DFD_REVALIDATE_URL") {
			t.Fatalf("expected DFD_REVALIDATE_URL error, got %v", err)
		}
	})
}

func TestLoad_TurnstileSecret(t *testing.T) {
	t.Run("set, trimmed, and redacted in String", func(t *testing.T) {
		baseEnv(t)
		t.Setenv("TURNSTILE_SECRET_KEY", "  test-turnstile-secret  ")
		c, err := Load()
		if err != nil {
			t.Fatalf("load: %v", err)
		}
		if c.TurnstileSecretKey != "test-turnstile-secret" {
			t.Fatalf("secret=%q want trimmed value", c.TurnstileSecretKey)
		}
		if s := c.String(); strings.Contains(s, "test-turnstile-secret") {
			t.Errorf("config String leaked the Turnstile secret: %s", s)
		}
	})
	t.Run("unset defaults to disabled", func(t *testing.T) {
		baseEnv(t)
		t.Setenv("TURNSTILE_SECRET_KEY", "")
		c, err := Load()
		if err != nil {
			t.Fatalf("load: %v", err)
		}
		if c.TurnstileSecretKey != "" {
			t.Fatalf("secret=%q want empty (checks dark)", c.TurnstileSecretKey)
		}
	})
}

func TestLoad_ParseOrigins(t *testing.T) {
	t.Setenv("DATABASE_URL", "x")
	t.Setenv("LLM_API_KEY", "x")
	t.Setenv("ADMIN_API_KEY", "x")
	t.Setenv("ALLOW_ORIGINS", "https://a.my.id, https://b.my.id ,")
	c, _ := Load()
	if len(c.AllowOrigins) != 2 || c.AllowOrigins[0] != "https://a.my.id" || c.AllowOrigins[1] != "https://b.my.id" {
		t.Errorf("AllowOrigins parse: %v", c.AllowOrigins)
	}
}

func TestString_RedactsSecrets(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://user:pass@localhost:5432/db")
	t.Setenv("LLM_API_KEY", "sk-test")
	t.Setenv("ADMIN_API_KEY", "supersecret12345")
	t.Setenv("SENTRY_DSN", "https://abc123@sentry.io/456")
	t.Setenv("REDIS_URL", "rediss://default:redispass@redis-host.upstash.io:6379")
	c, _ := Load()
	s := c.String()
	if strings.Contains(s, "supersecret12345") {
		t.Errorf("admin key leaked: %s", s)
	}
	if strings.Contains(s, "pass@localhost") {
		t.Errorf("db password leaked: %s", s)
	}
	if strings.Contains(s, "abc123") {
		t.Errorf("sentry DSN leaked: %s", s)
	}
	if strings.Contains(s, "redispass") {
		t.Errorf("redis password leaked: %s", s)
	}
	if !strings.Contains(s, "redis-host.upstash.io:6379") {
		t.Errorf("redis host should stay visible: %s", s)
	}
}

func TestLoad_SentryDefaults(t *testing.T) {
	t.Setenv("DATABASE_URL", "x")
	t.Setenv("LLM_API_KEY", "x")
	t.Setenv("ADMIN_API_KEY", "x")
	t.Setenv("SENTRY_DSN", "")
	t.Setenv("SENTRY_ENV", "")
	t.Setenv("SENTRY_RELEASE", "")
	t.Setenv("TRACES_SAMPLE_RATE", "")
	c, _ := Load()
	if c.SentryDSN != "" {
		t.Errorf("SentryDSN default = %q", c.SentryDSN)
	}
	if c.TracesSampleRate != 0.1 {
		t.Errorf("TracesSampleRate default = %f", c.TracesSampleRate)
	}
}

func TestLoad_TracesSampleRateParse(t *testing.T) {
	t.Setenv("DATABASE_URL", "x")
	t.Setenv("LLM_API_KEY", "x")
	t.Setenv("ADMIN_API_KEY", "x")
	t.Setenv("TRACES_SAMPLE_RATE", "0.5")
	c, _ := Load()
	if c.TracesSampleRate != 0.5 {
		t.Errorf("TracesSampleRate = %f want 0.5", c.TracesSampleRate)
	}
}

func TestLoad_ScalingKnobDefaults(t *testing.T) {
	t.Setenv("DATABASE_URL", "x")
	t.Setenv("LLM_API_KEY", "x")
	t.Setenv("ADMIN_API_KEY", "x")
	t.Setenv("AGENT_RATE_LIMIT_PER_MINUTE", "")
	c, _ := Load()
	if c.AgentRateLimitPerMinute != 20 {
		t.Errorf("AgentRateLimit default = %d want 20", c.AgentRateLimitPerMinute)
	}
	if !c.BackgroundTickers {
		t.Error("BackgroundTickers default should be true (long-running hosts own delivery)")
	}
}

func TestLoad_ScalingKnobOverrides(t *testing.T) {
	t.Setenv("DATABASE_URL", "x")
	t.Setenv("LLM_API_KEY", "x")
	t.Setenv("ADMIN_API_KEY", "x")
	t.Setenv("AGENT_RATE_LIMIT_PER_MINUTE", "40")
	t.Setenv("BACKGROUND_TICKERS", "false")
	c, _ := Load()
	if c.AgentRateLimitPerMinute != 40 {
		t.Errorf("AgentRateLimit = %d want 40", c.AgentRateLimitPerMinute)
	}
	if c.BackgroundTickers {
		t.Error("BACKGROUND_TICKERS=false should disable the ticker (serverless)")
	}
}

func TestLoad_BackgroundTickersSpellings(t *testing.T) {
	for _, v := range []string{"off", "0", "no", "disabled", "OFF", "False"} {
		t.Setenv("DATABASE_URL", "x")
		t.Setenv("LLM_API_KEY", "x")
		t.Setenv("ADMIN_API_KEY", "x")
		t.Setenv("BACKGROUND_TICKERS", v)
		c, err := Load()
		if err != nil {
			t.Fatalf("BACKGROUND_TICKERS=%q: unexpected error: %v", v, err)
		}
		if c.BackgroundTickers {
			t.Errorf("BACKGROUND_TICKERS=%q should disable tickers", v)
		}
	}
}

func TestLoad_BackgroundTickersGarbageErrors(t *testing.T) {
	t.Setenv("DATABASE_URL", "x")
	t.Setenv("LLM_API_KEY", "x")
	t.Setenv("ADMIN_API_KEY", "x")
	t.Setenv("BACKGROUND_TICKERS", "maybe")
	if _, err := Load(); err == nil {
		t.Error("expected error for unrecognised BACKGROUND_TICKERS value")
	}
}

func TestLoad_ZeroRateLimitDisables(t *testing.T) {
	t.Setenv("DATABASE_URL", "x")
	t.Setenv("LLM_API_KEY", "x")
	t.Setenv("ADMIN_API_KEY", "x")
	t.Setenv("RATE_LIMIT_PER_MINUTE", "0")
	t.Setenv("AGENT_RATE_LIMIT_PER_MINUTE", "0")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.RateLimitPerMinute != 0 {
		t.Errorf("RateLimit = %d want 0 (disabled)", c.RateLimitPerMinute)
	}
	if c.AgentRateLimitPerMinute != 0 {
		t.Errorf("AgentRateLimit = %d want 0 (disabled)", c.AgentRateLimitPerMinute)
	}
}

func TestLoad_ZeroTracesDisables(t *testing.T) {
	t.Setenv("DATABASE_URL", "x")
	t.Setenv("LLM_API_KEY", "x")
	t.Setenv("ADMIN_API_KEY", "x")
	t.Setenv("TRACES_SAMPLE_RATE", "0")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.TracesSampleRate != 0 {
		t.Errorf("TracesSampleRate = %f want 0 (disabled)", c.TracesSampleRate)
	}
}

func TestLoad_PoolSizesStayPositive(t *testing.T) {
	t.Setenv("DATABASE_URL", "x")
	t.Setenv("LLM_API_KEY", "x")
	t.Setenv("ADMIN_API_KEY", "x")

	// A zero/negative pool size is a configuration bug, not a request
	// for the default: a silent fallback made a typo look healthy.
	t.Setenv("DB_POOL_MAX", "0")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "DB_POOL_MAX") {
		t.Fatalf("DB_POOL_MAX=0 must be a boot error, got %v", err)
	}
	t.Setenv("DB_POOL_MAX", "-1")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "DB_POOL_MAX") {
		t.Fatalf("DB_POOL_MAX=-1 must be a boot error, got %v", err)
	}

	t.Setenv("DB_POOL_MAX", "")
	t.Setenv("REPORT_MAX_BYTES", "")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.DBPoolMax != 20 {
		t.Errorf("DBPoolMax = %d want default 20", c.DBPoolMax)
	}
	if c.ReportMaxBytes != 15000000 {
		t.Errorf("ReportMaxBytes = %d want default 15000000", c.ReportMaxBytes)
	}
}

func TestProjectFrontendURLPrecedenceAndProductionGuard(t *testing.T) {
	// DBLESSING_FRONTEND_URL wins over FRONTEND_URL.
	t.Setenv("DBLESSING_FRONTEND_URL", "https://kos.example.id/")
	t.Setenv("FRONTEND_URL", "https://agency.example.id")
	if got := projectFrontendURL("production"); got != "https://kos.example.id" {
		t.Fatalf("dblessing override = %q, want trimmed override", got)
	}
	// Fallback to FRONTEND_URL when the override is unset.
	t.Setenv("DBLESSING_FRONTEND_URL", "")
	if got := projectFrontendURL("production"); got != "https://agency.example.id" {
		t.Fatalf("fallback = %q, want FRONTEND_URL", got)
	}
	// Production loopback (from either var) is dropped, never sent.
	t.Setenv("DBLESSING_FRONTEND_URL", "http://localhost:3000")
	if got := projectFrontendURL("production"); got != "" {
		t.Fatalf("production localhost override = %q, want empty", got)
	}
	t.Setenv("DBLESSING_FRONTEND_URL", "")
	t.Setenv("FRONTEND_URL", "http://127.0.0.1:3000")
	if got := projectFrontendURL("production"); got != "" {
		t.Fatalf("production loopback fallback = %q, want empty", got)
	}
	// Development keeps loopback (local stacks) and unset stays empty.
	if got := projectFrontendURL("development"); got != "http://127.0.0.1:3000" {
		t.Fatalf("development loopback = %q, want kept", got)
	}
	t.Setenv("FRONTEND_URL", "")
	if got := projectFrontendURL("production"); got != "" {
		t.Fatalf("unset = %q, want empty (no localhost default)", got)
	}
}

func TestFrontendURLProductionIgnoresLocalhost(t *testing.T) {
	t.Setenv("FRONTEND_URL", "http://localhost:3000")
	if got := frontendURL("production", "https://dfdagency.vercel.app"); got != "https://dfdagency.vercel.app" {
		t.Fatalf("production frontend = %q, want public URL", got)
	}
	if got := frontendURL("development", "http://localhost:3000"); got != "http://localhost:3000" {
		t.Fatalf("development frontend = %q, want localhost", got)
	}
}

func TestLoad_ProductionRejectsWildcardCORS(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://u@localhost/d")
	t.Setenv("DATABASE_ADMIN_URL", "postgres://u@localhost/d")
	t.Setenv("LLM_API_KEY", "x")
	t.Setenv("ADMIN_API_KEY", "x")
	t.Setenv("ENV", "production")
	t.Setenv("ALLOW_ORIGINS", "*")
	if _, err := Load(); err == nil {
		t.Error("expected error for wildcard CORS in production")
	}
}

func TestLoad_NonProductionAllowsWildcardCORS(t *testing.T) {
	t.Setenv("DATABASE_URL", "x")
	t.Setenv("LLM_API_KEY", "x")
	t.Setenv("ADMIN_API_KEY", "x")
	t.Setenv("ENV", "development")
	t.Setenv("ALLOW_ORIGINS", "*")
	c, err := Load()
	if err != nil {
		t.Fatalf("dev wildcard CORS must load: %v", err)
	}
	if len(c.AllowOrigins) != 1 || c.AllowOrigins[0] != "*" {
		t.Errorf("AllowOrigins = %v", c.AllowOrigins)
	}
}

func TestLoad_TrustedProxiesParsed(t *testing.T) {
	t.Setenv("DATABASE_URL", "x")
	t.Setenv("LLM_API_KEY", "x")
	t.Setenv("ADMIN_API_KEY", "x")
	t.Setenv("TRUSTED_PROXY_CIDRS", "10.0.0.0/8, 1.2.3.4")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(c.TrustedProxyCIDRs) != 2 {
		t.Errorf("TrustedProxyCIDRs = %v", c.TrustedProxyCIDRs)
	}
}

// baseEnv is the neutral local-development configuration the guard tests
// start from. Every test overrides only the knob it is about.
func baseEnv(t *testing.T) {
	t.Helper()
	t.Setenv("ENV", "development")
	t.Setenv("VERCEL_ENV", "")
	t.Setenv("DATABASE_URL", "postgres://app_runtime@localhost:5432/db")
	t.Setenv("PLATFORM_DATABASE_URL", "postgres://platform_admin@localhost:5432/db")
	t.Setenv("AGENCY_DATABASE_URL", "postgres://agency_runtime@localhost:5432/db")
	t.Setenv("AUTH_DATABASE_URL", "postgres://auth_runtime@localhost:5432/db")
	t.Setenv("DATABASE_ADMIN_URL", "")
	t.Setenv("LLM_API_KEY", "xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx")
	t.Setenv("ADMIN_API_KEY", "x")
	// Non-development deployments require TLS cache traffic; tests that
	// flip ENV inherit a valid URL and override it only when testing the
	// downgrade guard itself.
	t.Setenv("REDIS_URL", "rediss://default:redispass@redis.example.com:6379")
	t.Setenv("RUN_MIGRATIONS", "")
	t.Setenv("ALLOW_REMOTE_DB", "")
	t.Setenv("ALLOW_ORIGINS", "*")
	t.Setenv("TRUSTED_PROXY_MODE", "overwrite")
}

func TestLoad_RejectsInvalidProxyMode(t *testing.T) {
	baseEnv(t)
	t.Setenv("ENV", "staging")
	t.Setenv("TRUSTED_PROXY_MODE", "guess")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "TRUSTED_PROXY_MODE") {
		t.Fatalf("expected proxy mode error, got %v", err)
	}
}

func TestLoad_RejectsInvalidENV(t *testing.T) {
	baseEnv(t)
	t.Setenv("ENV", "prod")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "ENV must be") {
		t.Fatalf("expected ENV enum error, got %v", err)
	}
}

func TestLoad_RejectsRemoteDatabaseInDevelopment(t *testing.T) {
	baseEnv(t)
	t.Setenv("DATABASE_URL", "postgres://app_runtime.example@db.example.com:5432/db?sslmode=require")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "remote host") {
		t.Fatalf("expected remote DB error, got %v", err)
	}
}

func TestLoad_RejectsRemoteAdminDatabaseInDevelopment(t *testing.T) {
	baseEnv(t)
	t.Setenv("DATABASE_ADMIN_URL", "postgres://u@db.example.com:5432/db")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "remote host") {
		t.Fatalf("expected remote admin DB error, got %v", err)
	}
}

func TestLoad_DevelopmentCannotOptIntoRemoteDB(t *testing.T) {
	baseEnv(t)
	t.Setenv("DATABASE_URL", "postgres://app_runtime.example@db.example.com:5432/db?sslmode=require")
	t.Setenv("ALLOW_REMOTE_DB", "true")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "remote host") {
		t.Fatalf("ALLOW_REMOTE_DB must not unlock development, got %v", err)
	}
}

func TestLoad_StagingRemoteNeedsExplicitOptIn(t *testing.T) {
	baseEnv(t)
	t.Setenv("ENV", "staging")
	t.Setenv("DATABASE_URL", "postgres://app_runtime.example@db.example.com:5432/db?sslmode=require")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "ALLOW_REMOTE_DB") {
		t.Fatalf("staging without opt-in must fail, got %v", err)
	}

	t.Setenv("ALLOW_REMOTE_DB", "true")
	t.Setenv("EXPECTED_DB_REF", "example")
	c, err := Load()
	if err != nil {
		t.Fatalf("staging with opt-in should load: %v", err)
	}
	if c.Env != "staging" || !c.AllowRemoteDB {
		t.Fatalf("env=%q allowRemoteDB=%t", c.Env, c.AllowRemoteDB)
	}
}

func TestLoad_ProductionRequiresDatabaseTLS(t *testing.T) {
	baseEnv(t)
	t.Setenv("ENV", "production")
	t.Setenv("ALLOW_ORIGINS", "https://dfdagency.vercel.app")
	t.Setenv("EXPECTED_DB_REF", "example")
	for name, role := range map[string]string{
		"DATABASE_URL": "app_runtime", "PLATFORM_DATABASE_URL": "platform_admin",
		"AGENCY_DATABASE_URL": "agency_runtime", "AUTH_DATABASE_URL": "auth_runtime",
	} {
		t.Setenv(name, "postgres://"+role+".example@db.example.com:5432/db")
	}
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "sslmode=require") {
		t.Fatalf("expected database TLS error, got %v", err)
	}
	t.Setenv("ALLOW_INSECURE_DB", "true")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "ALLOW_INSECURE_DB") {
		t.Fatalf("production must reject the local insecure-db opt-in, got %v", err)
	}
	t.Setenv("ALLOW_INSECURE_DB", "false")
	for name, role := range map[string]string{
		"DATABASE_URL": "app_runtime", "PLATFORM_DATABASE_URL": "platform_admin",
		"AGENCY_DATABASE_URL": "agency_runtime", "AUTH_DATABASE_URL": "auth_runtime",
	} {
		t.Setenv(name, "postgres://"+role+".example@db.example.com:5432/db?sslmode=require")
	}
	if _, err := Load(); err != nil {
		t.Fatalf("TLS-enabled production config should load: %v", err)
	}
}

func TestLoad_ProductionAdminURLOnlyForBootMigrations(t *testing.T) {
	baseEnv(t)
	t.Setenv("ENV", "production")
	t.Setenv("ALLOW_ORIGINS", "https://dfdagency.vercel.app")
	// The server no longer serves on the admin DSN, so it is not required
	// when migrations are a separate deploy step.
	if _, err := Load(); err != nil {
		t.Fatalf("production without ADMIN URL should load when RUN_MIGRATIONS=false: %v", err)
	}

	t.Setenv("RUN_MIGRATIONS", "true")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "DATABASE_ADMIN_URL") {
		t.Fatalf("expected admin URL requirement for boot migrations, got %v", err)
	}

	t.Setenv("DATABASE_ADMIN_URL", "postgres://u@localhost:5432/db")
	if _, err := Load(); err != nil {
		t.Fatalf("production with admin URL should load: %v", err)
	}
}

func TestLoad_ExpectedDBRefRejectsAnotherEnvironment(t *testing.T) {
	baseEnv(t)
	t.Setenv("ENV", "staging")
	t.Setenv("ALLOW_REMOTE_DB", "true")
	t.Setenv("DATABASE_URL", "postgres://app_runtime.stagingref@aws-0-ap-southeast-1.pooler.supabase.com:6543/postgres?sslmode=require")
	t.Setenv("DATABASE_ADMIN_URL", "postgres://postgres.stagingref@aws-0-ap-southeast-1.pooler.supabase.com:5432/postgres?sslmode=require")
	t.Setenv("EXPECTED_DB_REF", "prodref")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "EXPECTED_DB_REF") {
		t.Fatalf("expected DB identity mismatch, got %v", err)
	}

	t.Setenv("EXPECTED_DB_REF", "stagingref")
	if _, err := Load(); err != nil {
		t.Fatalf("matching staging ref should load: %v", err)
	}
}

func TestLoad_AuthDatabaseRefMustMatch(t *testing.T) {
	baseEnv(t)
	t.Setenv("ENV", "staging")
	t.Setenv("ALLOW_REMOTE_DB", "true")
	t.Setenv("EXPECTED_DB_REF", "prodref")
	t.Setenv("AUTH_DATABASE_URL", "postgres://auth_runtime.otherref@pooler.example.com:6543/postgres?sslmode=require")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "AUTH_DATABASE_URL") {
		t.Fatalf("mismatched auth project ref must fail boot: %v", err)
	}
}

func TestDSNHostEmptyIsNotRemote(t *testing.T) {
	if host, ok := dsnHost(""); ok || host != "" {
		t.Fatalf("empty DSN resolved to host=%q ok=%v; it must be treated as unset", host, ok)
	}
	if host, ok := dsnHost("   "); ok || host != "" {
		t.Fatalf("blank DSN resolved to host=%q ok=%v; it must be treated as unset", host, ok)
	}
}

func TestDSNMatchesRef(t *testing.T) {
	cases := []struct {
		dsn  string
		ref  string
		want bool
	}{
		{"postgres://app_runtime.abc@aws-0-ap-southeast-1.pooler.supabase.com:6543/postgres", "abc", true},
		{"postgres://postgres.abc@aws-0-ap-southeast-1.pooler.supabase.com:5432/postgres", "abc", true},
		{"postgres://postgres@db.abc.supabase.co:5432/postgres", "abc", true},
		{"postgres://app_runtime.xyz@aws-0-ap-southeast-1.pooler.supabase.com:6543/postgres", "abc", false},
		{"postgres://postgres@evilabc.example.com:5432/postgres", "abc", false},
	}
	for _, tc := range cases {
		got, err := dsnMatchesRef(tc.dsn, tc.ref)
		if err != nil || got != tc.want {
			t.Errorf("dsnMatchesRef(%q, %q) = %t, %v; want %t", tc.dsn, tc.ref, got, err, tc.want)
		}
	}
}

func TestLoad_RunMigrationsDefaults(t *testing.T) {
	t.Run("development", func(t *testing.T) {
		baseEnv(t)
		c, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if !c.RunMigrations {
			t.Fatal("development should default RUN_MIGRATIONS=true")
		}
	})
	t.Run("staging", func(t *testing.T) {
		baseEnv(t)
		t.Setenv("ENV", "staging")
		c, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if c.RunMigrations {
			t.Fatal("staging should default RUN_MIGRATIONS=false")
		}
	})
	t.Run("production", func(t *testing.T) {
		baseEnv(t)
		t.Setenv("ENV", "production")
		t.Setenv("DATABASE_ADMIN_URL", "postgres://u@localhost:5432/db")
		t.Setenv("ALLOW_ORIGINS", "https://dfdagency.vercel.app")
		c, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if c.RunMigrations {
			t.Fatal("production should default RUN_MIGRATIONS=false")
		}
	})
}

func TestLoad_RejectsBootMigrationsOnVercel(t *testing.T) {
	for _, vercelEnv := range []string{"preview", "production"} {
		t.Run(vercelEnv, func(t *testing.T) {
			baseEnv(t)
			t.Setenv("VERCEL_ENV", vercelEnv)
			if vercelEnv == "production" {
				t.Setenv("ENV", "production")
				t.Setenv("DATABASE_ADMIN_URL", "postgres://u@localhost:5432/db")
				t.Setenv("ALLOW_ORIGINS", "https://dfdagency.vercel.app")
			} else {
				t.Setenv("ENV", "staging")
			}
			t.Setenv("RUN_MIGRATIONS", "true")
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), "RUN_MIGRATIONS must be false on Vercel") {
				t.Fatalf("expected Vercel migration error, got %v", err)
			}
		})
	}
}

func TestLoad_VercelPreviewMustNotBeProduction(t *testing.T) {
	baseEnv(t)
	t.Setenv("VERCEL_ENV", "preview")
	t.Setenv("ENV", "production")
	t.Setenv("DATABASE_ADMIN_URL", "postgres://u@localhost:5432/db")
	t.Setenv("ALLOW_ORIGINS", "https://dfdagency.vercel.app")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "VERCEL_ENV=preview") {
		t.Fatalf("expected preview/production mismatch, got %v", err)
	}
}

func TestLoad_VercelProductionMustBeProduction(t *testing.T) {
	baseEnv(t)
	t.Setenv("VERCEL_ENV", "production")
	t.Setenv("ENV", "development")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "requires ENV=production") {
		t.Fatalf("expected Vercel production mismatch, got %v", err)
	}
}

func TestLoad_StagingPreviewLoadsWithoutMigrations(t *testing.T) {
	baseEnv(t)
	t.Setenv("VERCEL_ENV", "preview")
	t.Setenv("ENV", "staging")
	t.Setenv("RUN_MIGRATIONS", "false")
	c, err := Load()
	if err != nil {
		t.Fatalf("staging preview should load: %v", err)
	}
	if c.RunMigrations {
		t.Fatal("staging preview must not run migrations")
	}
}

func TestLoad_KeywordDSNEnforcesRemoteTLS(t *testing.T) {
	baseEnv(t)
	t.Setenv("ENV", "production")
	t.Setenv("ALLOW_ORIGINS", "https://dfdagency.vercel.app")
	t.Setenv("EXPECTED_DB_REF", "example")
	t.Setenv("DATABASE_URL", "host=db.example.com user=app_runtime.example password='secret with spaces' sslmode=disable")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "sslmode=require") {
		t.Fatalf("keyword DSN must not bypass TLS policy: %v", err)
	}
	t.Setenv("DATABASE_URL", "host=db.example.com user=app_runtime.example password='secret with spaces' sslmode=require")
	if _, err := Load(); err != nil {
		t.Fatalf("TLS keyword DSN should load: %v", err)
	}
}

func TestLoad_RequiresExactServingRoles(t *testing.T) {
	baseEnv(t)
	t.Setenv("ENV", "production")
	t.Setenv("ALLOW_ORIGINS", "https://dfdagency.vercel.app")
	t.Setenv("AUTH_DATABASE_URL", "postgres://app_runtime@localhost:5432/db")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "AUTH_DATABASE_URL must use role \"auth_runtime\"") {
		t.Fatalf("wrong auth role must fail boot: %v", err)
	}
}

func TestLoad_AuthDatabaseURLRequiredOutsideDevelopment(t *testing.T) {
	baseEnv(t)
	t.Setenv("ENV", "production")
	t.Setenv("ALLOW_ORIGINS", "https://dfdagency.vercel.app")
	t.Setenv("AUTH_DATABASE_URL", "")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "AUTH_DATABASE_URL") {
		t.Fatalf("missing auth DSN must fail outside development: %v", err)
	}
}

func TestLoad_InvalidFloatErrors(t *testing.T) {
	baseEnv(t)
	t.Setenv("TRACES_SAMPLE_RATE", "oops")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "TRACES_SAMPLE_RATE") {
		t.Fatalf("invalid sample rate must fail boot: %v", err)
	}
	t.Setenv("TRACES_SAMPLE_RATE", "0.2")
	t.Setenv("LLM_COST_IN_PER_MTOK", "NaN")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "LLM_COST_IN_PER_MTOK") {
		t.Fatalf("NaN price must fail boot: %v", err)
	}
}

func TestRedactDSNKeywordQuotedPassword(t *testing.T) {
	got := redactDSN("host=localhost user=app_runtime password='secret with spaces' dbname=agents")
	if strings.Contains(got, "secret") || strings.Contains(got, "with spaces") {
		t.Fatalf("keyword password leaked: %s", got)
	}
	if !strings.Contains(got, "host=localhost") || !strings.Contains(got, "user=app_runtime") {
		t.Fatalf("useful non-secret fields missing: %s", got)
	}
}
