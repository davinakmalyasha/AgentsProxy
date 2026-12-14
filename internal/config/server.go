package config

import (
	"fmt"
	"net/url"
	"os"
	"strings"
)

// ValidateServerSecrets is the server-only hardening pass. cmd/migrate and
// cmd/provision intentionally use a dummy ADMIN_API_KEY/LLM_API_KEY; they
// must not be forced to invent real secrets. cmd/server calls this before it
// opens a pool or starts the router.
func (c *Config) ValidateServerSecrets() error {
	key := strings.TrimSpace(c.AdminAPIKey)
	if len(key) < 32 {
		return fmt.Errorf("ADMIN_API_KEY must be at least 32 characters; got %d", len(key))
	}
	// Placeholder checks are a deployment gate: a local .env may use an
	// obviously fake key, but staging/production may not. (A typo'd ENV
	// cannot reach this branch: config.Load validates the enum first.)
	if !strings.EqualFold(c.Env, "development") {
		upper := strings.ToUpper(key)
		// Test/bench/migrate fixtures are 32+ characters and used to pass
		// this check, so `ENV=production` could boot with a key committed
		// in the repository. Match the whole family, not four exact words.
		for _, placeholder := range []string{
			"REPLACE_ME", "CHANGE_ME", "MIGRATE-UNUSED", "TEST-ADMIN",
			"BENCH-", "DEPLOY-", "MIGRATE-", "TEST-KEY", "DEV-MOCK",
			"LOCAL-ADMIN", "EXAMPLE", "PLACEHOLDER", "CHANGEME", "REPLACE_WITH", "REPLACE-ME",
		} {
			if strings.Contains(upper, placeholder) {
				return fmt.Errorf("ADMIN_API_KEY still contains the placeholder %q", placeholder)
			}
		}
	}
	if c.AgencyJWTSecret != "" && len(c.AgencyJWTSecret) < 32 {
		return fmt.Errorf("JWT_SECRET must be at least 32 characters")
	}
	if c.AgencyJWTSecret != "" && !strings.EqualFold(c.Env, "development") {
		ju := strings.ToUpper(c.AgencyJWTSecret)
		for _, placeholder := range []string{"REPLACE_ME", "CHANGE_ME", "DEV-", "TEST-", "EXAMPLE", "PLACEHOLDER"} {
			if strings.Contains(ju, placeholder) {
				return fmt.Errorf("JWT_SECRET still contains the placeholder %q", placeholder)
			}
		}
	}
	if !strings.EqualFold(c.Env, "development") {
		lu := strings.ToUpper(c.LLMAPIKey)
		for _, placeholder := range []string{"REPLACE_WITH", "REPLACE_ME", "CHANGE_ME", "EXAMPLE"} {
			if strings.Contains(lu, placeholder) {
				return fmt.Errorf("LLM_API_KEY still contains the placeholder %q", placeholder)
			}
		}
	}
	if c.ReportWorkerToken != "" && len(c.ReportWorkerToken) < 32 {
		return fmt.Errorf("REPORT_WORKER_TOKEN must be at least 32 characters when set")
	}
	if c.ScheduledWorkerToken != "" && len(c.ScheduledWorkerToken) < 32 {
		return fmt.Errorf("SCHEDULED_WORKER_TOKEN must be at least 32 characters when set")
	}
	if c.ScheduledWorkerToken != "" && !strings.EqualFold(c.Env, "development") {
		su := strings.ToUpper(c.ScheduledWorkerToken)
		for _, placeholder := range []string{"REPLACE_ME", "CHANGE_ME", "DEV-", "TEST-", "EXAMPLE", "PLACEHOLDER"} {
			if strings.Contains(su, placeholder) {
				return fmt.Errorf("SCHEDULED_WORKER_TOKEN still contains the placeholder %q", placeholder)
			}
		}
	}
	if c.SupabaseStorageKey != "" && len(c.SupabaseStorageKey) < 32 {
		return fmt.Errorf("SUPABASE_STORAGE_KEY looks too short to be a service key")
	}
	// Rotating one secret must not rotate the others by accident. Reusing
	// the admin key as the JWT secret would let a leaked admin credential
	// mint agency sessions, and vice versa.
	secrets := []struct {
		name  string
		value string
	}{
		{"ADMIN_API_KEY", c.AdminAPIKey},
		{"JWT_SECRET", c.AgencyJWTSecret},
		{"MFA_ENCRYPTION_KEY", c.MFAEncryptionKey},
		{"REPORT_WORKER_TOKEN", c.ReportWorkerToken},
		{"SCHEDULED_WORKER_TOKEN", c.ScheduledWorkerToken},
		{"LLM_API_KEY", c.LLMAPIKey},
		{"SUPABASE_STORAGE_KEY", c.SupabaseStorageKey},
		{"RESEND_API_KEY", c.ResendAPIKey},
	}
	for i := 0; i < len(secrets); i++ {
		if strings.TrimSpace(secrets[i].value) == "" {
			continue
		}
		for j := i + 1; j < len(secrets); j++ {
			if strings.TrimSpace(secrets[j].value) == "" {
				continue
			}
			if strings.TrimSpace(secrets[i].value) == strings.TrimSpace(secrets[j].value) {
				return fmt.Errorf("%s and %s must not share the same secret", secrets[i].name, secrets[j].name)
			}
		}
	}
	if c.Env == "production" {
		if c.RateLimitPerMinute <= 0 {
			return fmt.Errorf("RATE_LIMIT_PER_MINUTE must be > 0 in production")
		}
		if c.AgentRateLimitPerMinute <= 0 {
			return fmt.Errorf("AGENT_RATE_LIMIT_PER_MINUTE must be > 0 in production")
		}
		for _, origin := range c.AllowOrigins {
			if !strings.EqualFold(origin, "") {
				if err := requireHTTPSURL("ALLOW_ORIGINS", origin); err != nil {
					return err
				}
			}
		}
		if err := requireHTTPSURL("LLM_BASE_URL", c.LLMBaseURL); err != nil {
			return err
		}
		if c.SupabaseURL != "" {
			if err := requireHTTPSURL("SUPABASE_URL", c.SupabaseURL); err != nil {
				return err
			}
		}
		if c.SentryDSN != "" {
			if err := requireHTTPSURL("SENTRY_DSN", c.SentryDSN); err != nil {
				return err
			}
		}
		if err := requireHTTPSURL("FRONTEND_URL", c.AgencyFrontend); err != nil {
			return err
		}
	}

	vercel := strings.TrimSpace(os.Getenv("VERCEL"))
	vercelEnv := strings.ToLower(strings.TrimSpace(os.Getenv("VERCEL_ENV")))
	if c.Env != "development" && vercel != "" && vercelEnv == "" {
		return fmt.Errorf("VERCEL is set without VERCEL_ENV; refusing to trust X-Forwarded-For from an unverifiable edge")
	}
	if c.AllowInsecureDB && c.Env != "development" && !isLocalCompose(c) {
		return fmt.Errorf("ALLOW_INSECURE_DB is for the local docker-compose stack only; staging/production must use TLS database DSNs")
	}
	if c.AllowInsecureRedis && c.Env != "development" && !isLocalCompose(c) {
		return fmt.Errorf("ALLOW_INSECURE_REDIS is for the local docker-compose stack only; staging/production must use rediss://")
	}
	if c.Env == "production" && vercel == "" && len(c.TrustedProxyCIDRs) == 0 {
		return fmt.Errorf("production behind a proxy requires TRUSTED_PROXY_CIDRs (or VERCEL=1); otherwise every client shares one rate-limit bucket and X-Forwarded-For is ignored")
	}

	switch vercelEnv {
	case "production", "preview":
		if c.BackgroundTickers {
			return fmt.Errorf("BACKGROUND_TICKERS must be false on Vercel; the process does not live between requests")
		}
		if !c.DBSimpleProtocol {
			return fmt.Errorf("DB_USE_SIMPLE_PROTOCOL must be true on Vercel's Supavisor 6543 pooler")
		}
		if c.DBPoolMin != 0 {
			return fmt.Errorf("DB_POOL_MIN must be 0 on Vercel; got %d", c.DBPoolMin)
		}
		if c.DBPoolMax > 5 {
			return fmt.Errorf("DB_POOL_MAX must be <= 5 on Vercel; got %d", c.DBPoolMax)
		}
	}
	return nil
}

func requireHTTPSURL(name, raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Hostname() == "" {
		return fmt.Errorf("%s must be an absolute HTTPS URL", name)
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return fmt.Errorf("%s must use https:// (got %q)", name, u.Scheme)
	}
	return nil
}
