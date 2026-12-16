// DONE: PRD 7 (server hardening + graceful shutdown) / STANDARDS A, B, D, H (slog, recovery, Sentry env-gated init, version ldflags)
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	_ "net/http/pprof"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/davinakmalyasha/agents-proxy/AgentsTools"
	"github.com/davinakmalyasha/agents-proxy/internal/adkrunner"
	agencynotify "github.com/davinakmalyasha/agents-proxy/internal/agency/notify"
	agencyworker "github.com/davinakmalyasha/agents-proxy/internal/agency/worker"
	"github.com/davinakmalyasha/agents-proxy/internal/agentconfig"
	"github.com/davinakmalyasha/agents-proxy/internal/api"
	"github.com/davinakmalyasha/agents-proxy/internal/authapi"
	"github.com/davinakmalyasha/agents-proxy/internal/cache"
	"github.com/davinakmalyasha/agents-proxy/internal/config"
	"github.com/davinakmalyasha/agents-proxy/internal/db"
	"github.com/davinakmalyasha/agents-proxy/internal/features"
	"github.com/davinakmalyasha/agents-proxy/internal/httpx"
	"github.com/davinakmalyasha/agents-proxy/internal/llm"
	"github.com/davinakmalyasha/agents-proxy/internal/middleware"
	"github.com/davinakmalyasha/agents-proxy/internal/notify"
	// Phase 3 shared features: each registers itself in init().
	_ "github.com/davinakmalyasha/agents-proxy/internal/platformfeatures"
	"github.com/davinakmalyasha/agents-proxy/internal/projecthooks"
	_ "github.com/davinakmalyasha/agents-proxy/internal/projectsgen"
	"github.com/davinakmalyasha/agents-proxy/internal/redisx"
	"github.com/davinakmalyasha/agents-proxy/internal/reminder"
	"github.com/davinakmalyasha/agents-proxy/internal/requestip"
	"github.com/davinakmalyasha/agents-proxy/internal/safe"
	"github.com/davinakmalyasha/agents-proxy/internal/sentry"
	"github.com/davinakmalyasha/agents-proxy/internal/slo"
	"github.com/davinakmalyasha/agents-proxy/internal/tenanthealth"
	"github.com/davinakmalyasha/agents-proxy/internal/usage"
	"golang.org/x/sync/errgroup"
)

//go:generate go run ../../cmd/genprojects
func main() {
	// Healthcheck probe for container orchestration (docker-compose
	// healthcheck, k8s): exits 0 when /healthz answers 200, 1
	// otherwise. Without this the compose healthcheck boots a whole
	// second server that binds :8080 and hangs until timeout.
	if len(os.Args) > 1 && os.Args[1] == "--healthcheck" {
		os.Exit(healthcheck())
	}
	bootStart := time.Now()
	phase := func(name string, start time.Time) {
		slog.Info("boot phase", "phase", name, "duration_ms", time.Since(start).Milliseconds())
	}
	cfgStart := time.Now()
	cfg, err := config.Load()
	if err != nil {
		slog.Error("config load", "err", err)
		os.Exit(1)
	}
	if err := cfg.ValidateServerSecrets(); err != nil {
		slog.Error("config load", "err", err)
		os.Exit(1)
	}

	// Sentry after config: a single source for DSN/env/release/rate.
	// config.Load cannot fail on a missing DSN (empty disables), so the
	// old direct os.Getenv reads were pure duplication.
	release := cfg.SentryRelease
	if release == "" {
		release = Version
	}
	sentry.Init(sentry.Options{
		DSN:              cfg.SentryDSN,
		Environment:      cfg.SentryEnv,
		Release:          release,
		TracesSampleRate: cfg.TracesSampleRate,
		ServerName:       "agents-proxy",
	})
	defer sentry.Flush(2 * time.Second)

	// slog JSON handler with secret redaction. Uses the same sensitive-key
	// list as the Sentry scrubber so the two can never drift apart.
	redact := func(_ []string, a slog.Attr) slog.Attr {
		if sentry.IsSensitive(a.Key) {
			return slog.String(a.Key, "[REDACTED]")
		}
		return a
	}
	inner := slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo, ReplaceAttr: redact})
	slog.SetDefault(slog.New(sentry.NewSlogHandler(inner)))

	// Boot-success line (postmortem 2026-10-14): the Oct 10 CORS outage was
	// diagnosed from this file's absence in the logs. One redacted summary
	// prints every boot so a misconfiguration is visible from the first
	// screen; Config.String masks keys and DSN credentials.
	slog.Info("config loaded", "summary", cfg.String())
	if cfg.MCPEmailDailyCapInvalid {
		slog.Warn("MCP_EMAIL_DAILY_CAP invalid; using default 100")
	}
	if cfg.Env == "production" && cfg.MCPEmailDailyCapExplicitZero {
		slog.Warn("MCP_EMAIL_DAILY_CAP=0: daily email cap disabled in production")
	}
	if (cfg.Env == "production" || cfg.Env == "staging") && ((cfg.DFDRevalidateURL == "") != (cfg.DFDRevalidateSecret == "")) {
		slog.Warn("DFD revalidation half-configured: DFD_REVALIDATE_URL and DFD_REVALIDATE_SECRET must both be set (frontend cache busts disabled until then)",
			"url_present", cfg.DFDRevalidateURL != "", "token_present", cfg.DFDRevalidateSecret != "")
	}
	if (cfg.Env == "production" || cfg.Env == "staging") && cfg.TurnstileSecretKey == "" {
		slog.Warn("TURNSTILE_SECRET_KEY unset: Turnstile verification disabled on POST /leads (honeypot, min-time and idempotency checks still active)",
			"turnstile_present", false)
	}
	phase("config", cfgStart)

	bootCtx, bootCancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer bootCancel()

	// Runtime pool connects with the (potentially non-superuser)
	// app_runtime role. In production this DSN points at the
	// Supabase Supavisor 6543 pooler with simple protocol; the
	// admin DSN points at 5432 direct for DDL.
	poolStart := time.Now()
	pool, err := db.NewPoolWithOptions(bootCtx, cfg.DatabaseURL, db.NewPoolOptions{
		MinConns:          cfg.DBPoolMin,
		MaxConns:          cfg.DBPoolMax,
		UseSimpleProtocol: cfg.DBSimpleProtocol,
		ApplicationName:   "agentsproxy/" + cfg.Env,
	})
	if err != nil {
		slog.Error("db connect", "err", err)
		os.Exit(1)
	}
	defer pool.Close()
	phase("db_pool", poolStart)
	slog.Info("db connected")

	// Migrations are a deploy step, never a serving path. When boot
	// migrations are enabled (local/long-lived hosts), open the admin DSN
	// for exactly the migration call and close it before the router is
	// built. cmd/server never serves a request on DATABASE_ADMIN_URL.
	if cfg.RunMigrations {
		adminDSN := cfg.DatabaseAdminURL
		if adminDSN == "" {
			adminDSN = cfg.DatabaseURL
		}
		adminStart := time.Now()
		adminPool, err := db.NewPoolWithOptions(bootCtx, adminDSN, db.NewPoolOptions{
			MinConns:        cfg.DBAdminPoolMin,
			MaxConns:        cfg.DBAdminPoolMax,
			MaxConnIdleTime: time.Minute,
			ApplicationName: "agentsproxy/" + cfg.Env + "-migrate",
		})
		if err != nil {
			slog.Error("db admin connect", "err", err)
			os.Exit(1)
		}
		// Boot migrations are expand-only. Contract migrations require an
		// explicit post-deploy operator step after old instances drain.
		if err := db.MigrateAllPhase(bootCtx, adminPool, db.MigrationPhaseExpand); err != nil {
			adminPool.Close()
			slog.Error("migrate", "err", err)
			os.Exit(1)
		}
		adminPool.Close()
		phase("migrations", adminStart)
		slog.Info("migrations applied")
	} else {
		slog.Info("migrations skipped (RUN_MIGRATIONS=false; run as a deploy step)")
	}

	// platform_admin serves /v1/admin, tenant health, the report worker
	// RPCs and maintenance. It is NOBYPASSRLS: it cannot read tenant
	// tables it has no policy for, and it is not the migration credential.
	platformStart := time.Now()
	platformPool, err := db.NewPoolWithOptions(bootCtx, cfg.PlatformDatabaseURL, db.NewPoolOptions{
		MinConns:          cfg.DBAdminPoolMin,
		MaxConns:          cfg.DBAdminPoolMax,
		MaxConnIdleTime:   time.Minute,
		UseSimpleProtocol: cfg.DBSimpleProtocol,
		ApplicationName:   "agentsproxy/" + cfg.Env + "-platform",
	})
	if err != nil {
		slog.Error("db platform connect", "err", err)
		os.Exit(1)
	}
	defer platformPool.Close()
	phase("platform_pool", platformStart)

	// agency_runtime owns the DFD agency tables and nothing else. 082
	// revoked those grants from app_runtime deliberately; this pool is the
	// only place the agency plane runs SQL.
	agencyStart := time.Now()
	agencyPool, err := db.NewPoolWithOptions(bootCtx, cfg.AgencyDatabaseURL, db.NewPoolOptions{
		MinConns:          cfg.DBPoolMin,
		MaxConns:          cfg.DBPoolMax,
		UseSimpleProtocol: cfg.DBSimpleProtocol,
		ApplicationName:   "agentsproxy/" + cfg.Env + "-agency",
	})
	if err != nil {
		slog.Error("db agency connect", "err", err)
		os.Exit(1)
	}
	defer agencyPool.Close()
	phase("agency_pool", agencyStart)

	// auth_runtime is intentionally separate from app_runtime: tenant SQL
	// must never be able to invoke MFA mutation definers for arbitrary users.
	authStart := time.Now()
	authPool, err := db.NewPoolWithOptions(bootCtx, cfg.AuthDatabaseURL, db.NewPoolOptions{
		MinConns:          cfg.DBPoolMin,
		MaxConns:          cfg.DBPoolMax,
		UseSimpleProtocol: cfg.DBSimpleProtocol,
		ApplicationName:   "agentsproxy/" + cfg.Env + "-auth",
	})
	if err != nil {
		slog.Error("db auth connect", "err", err)
		os.Exit(1)
	}
	defer authPool.Close()
	phase("auth_pool", authStart)

	// Production must not run tenant traffic as a role that can bypass
	// RLS. This runs after migrations (so a virgin self-hosted database
	// has the roles) but before Redis, the router, or any request.
	if cfg.Env == "production" || cfg.Env == "staging" {
		for _, p := range []struct {
			name string
			pool *pgxpool.Pool
			want string
		}{
			{"DATABASE_URL", pool, "app_runtime"},
			{"PLATFORM_DATABASE_URL", platformPool, "platform_admin"},
			{"AGENCY_DATABASE_URL", agencyPool, "agency_runtime"},
			{"AUTH_DATABASE_URL", authPool, "auth_runtime"},
		} {
			role, err := db.VerifyExactRole(bootCtx, p.pool, p.want)
			if err != nil {
				slog.Error("runtime role check", "dsn", p.name, "err", err)
				os.Exit(1)
			}
			slog.Info("runtime role verified", "dsn", p.name, "role", role)
		}
	}

	rdb, err := redisx.NewClient(bootCtx, cfg.RedisURL)
	if err != nil {
		slog.Error("redis connect", "err", err)
		os.Exit(1)
	}
	defer rdb.Close()
	// Traffic-derived SLO histograms: in-process buckets, one EVAL per
	// class per 5-minute interval. Flush before the Redis client closes on
	// shutdown; the periodic path runs from the logging middleware.
	slo.Configure(rdb, "slo")
	slo.ConfigureDB(pool) // durable per-project rollups + 5xx samples (best-effort)
	defer slo.Flush()
	slog.Info("redis connected")
	agentstools.ReportRDB = rdb // download tokens for chat-generated .xlsx reports
	agentstools.CapRDB = rdb    // per-tenant daily cost cap
	agentstools.CapCallsClient = cfg.CapCallsClient
	agentstools.CapCallsStaff = cfg.CapCallsStaff
	agentstools.CapCallsOwner = cfg.CapCallsOwner
	agentstools.RPDCallsClient = cfg.RPDCallsClient
	agentstools.RPDCallsStaff = cfg.RPDCallsStaff
	agentstools.RPDCallsOwner = cfg.RPDCallsOwner
	usage.CostInPerMtok = cfg.CostInPerMtok
	usage.CostOutPerMtok = cfg.CostOutPerMtok
	agentstools.ReportMaxBytes = cfg.ReportMaxBytes
	agentstools.ConfigureSupabaseReportStore(cfg.SupabaseURL, cfg.SupabaseStorageKey, cfg.ReportBucket)

	cli := &cache.Client{DB: pool, RDB: rdb}
	llmCli := llm.New(cfg.LLMBaseURL, cfg.LLMAPIKey, cfg.LLMModel, cfg.MaxTokensPerReq)

	// Trust boundary for forwarding headers, from config (not a hidden
	// os.Getenv): on Vercel this must list the egress ranges or every
	// client buckets as one IP.
	requestip.ConfigureTrustedProxiesWithMode(cfg.TrustedProxyCIDRs, cfg.TrustedProxyMode)

	// Per-tenant agent configuration, collected not thrown: each tenant
	// validates independently. A bad tenant is quarantined (fenced with
	// an honest 503) while healthy tenants serve. Only zero healthy
	// tenants -- or a load failure -- is fatal for everyone.
	//
	// Fatal is still the point for shared mistakes: a config that cannot
	// even be listed means no tenant can be evaluated, and the deploy
	// must fail loudly rather than serve an empty world.
	manifestStart := time.Now()
	projectCfgs, badProjects := agentconfig.LoadCollect()
	phase("manifest", manifestStart)
	for slug, err := range features.ValidateProjectDeclarations(projectCfgs) {
		badProjects[slug] = err
		delete(projectCfgs, slug)
	}
	// A compiled project feature without a project.json has no schema,
	// migration ledger, or REST manifest. It must not be mounted from the
	// registry alone; that was a test-only fallback leaking into production.
	for _, slug := range features.UnmanifestedProjects(projectCfgs, badProjects) {
		slog.Error("project features registered without project.json; refusing boot", "project", slug)
		os.Exit(1)
	}
	toolsStart := time.Now()
	projects, badTenants, err := agentstools.LoadProjectsSnapshot(projectCfgs, badProjects, agentstools.AllTools(pool))
	if err != nil {
		slog.Error("agent project config unloadable", "err", err)
		os.Exit(1)
	}
	phase("tools_snapshot", toolsStart)
	if len(projects) == 0 {
		slog.Error("agent project config: zero healthy tenants")
		os.Exit(1)
	}

	// Independent boot DB reads run in parallel: origins registry,
	// entitlement audit, and ADK session-table check each cost one
	// pooler round trip, and sequential boot paid them back-to-back on
	// every cold start. errgroup preserves fail-closed semantics: any
	// failure logs and exits, same as the old sequential code.
	parallelStart := time.Now()
	bootGroup, _ := errgroup.WithContext(bootCtx)
	var origins *middleware.DBResolver
	var entitlementBad map[string]string
	bootGroup.Go(func() error {
		start := time.Now()
		resolver, err := middleware.NewDBResolver(bootCtx, pool)
		if err != nil {
			return fmt.Errorf("origins load: %w", err)
		}
		origins = resolver
		phase("origins", start)
		return nil
	})
	bootGroup.Go(func() error {
		start := time.Now()
		bad, err := features.AuditProjectEntitlements(bootCtx, platformPool, projects, badTenants)
		if err != nil {
			return fmt.Errorf("tenant entitlement audit: %w", err)
		}
		entitlementBad = bad
		phase("entitlement", start)
		return nil
	})
	bootGroup.Go(func() error {
		start := time.Now()
		if err := adkrunner.VerifySessionTables(bootCtx, pool); err != nil {
			return fmt.Errorf("adk session tables: %w", err)
		}
		phase("adk_session_tables", start)
		return nil
	})
	if err := bootGroup.Wait(); err != nil {
		slog.Error("parallel boot checks failed", "err", err)
		os.Exit(1)
	}
	phase("boot_parallel", parallelStart)
	ex, su := origins.Counts()
	slog.Info("origins loaded", "exact", ex, "suffix", su)
	if cfg.BackgroundTickers {
		// Background context, NOT bootCtx (30s timeout): the loop must
		// outlive boot. Read-only refresher; dies with the process.
		origins.Start(context.Background(), time.Minute)
	}
	fences := make(map[string]string, len(badTenants)+len(entitlementBad))
	for slug, reason := range badTenants {
		fences[slug] = "boot: " + reason
	}
	for slug, reason := range entitlementBad {
		if _, already := fences[slug]; already {
			continue
		}
		fences[slug] = "boot: entitlement: " + reason
	}
	for slug, reason := range fences {
		tenanthealth.Quarantine(slug, reason)
		slog.Warn("tenant quarantined at boot", "tenant", slug, "reason", reason)
	}
	// Quarantine is durable (tenant_quarantine) so the Supabase driver
	// honors it too. Boot-derived fences are reconciled, not accumulated: a
	// tenant whose data was repaired is released on the next deploy, while
	// rows written by an operator or a reload failure stay visible.
	reconcileQuarantine(bootCtx, pool, fences)
	names := make([]string, 0, len(projects))
	for slug, p := range projects {
		names = append(names, slug+" ("+p.Display+")")
	}
	sort.Strings(names)
	slog.Info("agent projects loaded", "count", len(projects), "projects", names)

	// ADK agent loop (cutover from internal/agent's hand-rolled loop):
	// conversation sessions live on Postgres (migration 041), one
	// llmagent per (tenant, role) built per call from the tenant's four
	// folders. Table presence was verified in the parallel boot group
	// above; same fail-loud philosophy as LoadProjects.
	sessSvc, err := adkrunner.NewSessionService(pool)
	if err != nil {
		slog.Error("adk session service", "err", err)
		os.Exit(1)
	}
	adkRunner, err := adkrunner.New(adkrunner.Config{
		Pool:          pool,
		RDB:           rdb,
		Projects:      projects,
		BaseURL:       cfg.LLMBaseURL,
		APIKey:        cfg.LLMAPIKey,
		Model:         cfg.LLMModel,
		FallbackModel: cfg.LLMFallbackModel,
		MaxLLMCalls:   cfg.LLMMaxCallsPerTurn,
		MaxTokens:     cfg.MaxTokensPerReq,
		Sessions:      sessSvc,
	})
	if err != nil {
		slog.Error("adk runner", "err", err)
		os.Exit(1)
	}
	defer adkRunner.Close()
	slog.Info("adk runner ready", "model", cfg.LLMModel)

	// Notification queue (sports booking notifications). Durable in
	// notify_jobs (migration 029) rather than an in-process channel, so
	// a job survives a serverless invocation being destroyed
	// mid-request.
	//
	// Enqueue/drain run through delivery_worker definers (migration 101),
	// so the queue no longer needs the admin pool: notify_jobs stays
	// FORCE RLS and app_runtime holds no table grant.
	notifyQ := notify.New(pool)
	if cfg.BackgroundTickers {
		// No automated WhatsApp/email sender is wired for the sports
		// queue: NoopSender fails closed so jobs stay visible instead
		// of being deleted as if delivered. Wire a real Sender here
		// when a provider exists.
		notifyQ.Start(notify.NoopSender{})
	} else {
		slog.Info("notify drain disabled; notify_jobs accumulate until a real Sender is wired (see ops/RUNBOOK-delivery.md)")
	}
	defer notifyQ.Stop()
	projecthooks.BookingNotify = func(ctx context.Context, tenantID, to, text string) {
		// Detached: the booking already committed, so a client disconnect
		// must not drop the notification. Bounded so a hung DB cannot
		// hold this goroutine forever.
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		// Never let a queue hiccup fail the booking.
		if err := notifyQ.Enqueue(dctx, tenantID, to, text); err != nil {
			slog.Warn("notify enqueue", "tenant", tenantID, "to", notify.MaskRecipient(to), "err", err)
		}
	}

	// Reminder scheduler (admin pool so it can see all tenants' due
	// reminders; per-row completion UPDATEs are RLS-scoped).
	//
	// Push sender is live only with VAPID keys configured; without them
	// the scheduler preserves due rows instead of dead-lettering them.
	// Rows for recipients with no subscribed devices are likewise held
	// (no attempts burned), so going live before any device subscribes
	// is safe. BACKGROUND_TICKERS=false on serverless: the function is
	// destroyed between requests so the 60s ticker would never tick.
	var reminderSend reminder.SendFunc
	if cfg.VAPIDPublicKey != "" && cfg.VAPIDPrivateKey != "" {
		pushSender := &reminder.PushSender{
			Pool: pool, VAPIDPublic: cfg.VAPIDPublicKey,
			VAPIDPrivate: cfg.VAPIDPrivateKey, Subject: cfg.VAPIDSubject,
		}
		reminderSend = pushSender.Send
		// Project features (dblessing inbox notifications) dispatch
		// Web Push through the same sender via this hook. Best-effort:
		// nil hook or send errors never fail the business write.
		projecthooks.PushSender = func(ctx context.Context, tenantID, userRef string, p projecthooks.PushPayload) error {
			return pushSender.SendPush(ctx, tenantID, userRef, reminder.PushPayload{
				Title: p.Title, Body: p.Body, URL: p.URL, Tag: p.Tag,
			})
		}
	} else {
		slog.Info("reminder push sender disabled (no VAPID keys); preserving pending rows")
	}
	remSched := reminder.New(pool, reminderSend)
	if cfg.BackgroundTickers {
		remSched.Start()
	} else {
		slog.Info("reminder ticker disabled on serverless")
	}
	defer remSched.Stop()

	// Agency plane worker (hosting-expiry nudges, testimonial follow-ups,
	// stale-milestone flags, agent-event webhook dispatch). Same gate as
	// every other background loop: long-lived hosts own it, serverless
	// leaves it to pg_cron. Disabled entirely without JWT_SECRET.
	if cfg.AgencyJWTSecret != "" && cfg.BackgroundTickers {
		agencyNotify := agencynotify.New(slog.Default()).WithResend(cfg.ResendAPIKey, cfg.EmailFrom)
		agencyTelegram := agencynotify.NewTelegram(slog.Default(), cfg.TelegramBotToken, cfg.TelegramChatID)
		agencyWorker := agencyworker.New(slog.Default(), agencyPool, agencyNotify, agencyTelegram)
		agencyCtx, agencyCancel := context.WithCancel(context.Background())
		defer agencyCancel()
		go agencyWorker.Run(agencyCtx)
	} else {
		slog.Info("agency worker disabled (JWT_SECRET unset or BACKGROUND_TICKERS=false)")
	}

	authH := authapi.New(pool, rdb, authPool)
	// Google sign-in: GOOGLE_CLIENT_ID is the default audience;
	// DBLESSING_GOOGLE_CLIENT_ID binds the dblessing tenant to its
	// own audience so agency and kos tokens can never cross planes.
	// When DBLESSING_GOOGLE_CLIENT_ID is empty, dblessing sign-in
	// falls back to GOOGLE_CLIENT_ID (never a boot error); if that is
	// also empty, Google login is simply unavailable (password-only).
	// See RUNBOOK §14 - do not ship prod relying on the fallback.
	googleClients := map[string]string{}
	if cfg.DblessingGoogleClientID != "" {
		googleClients["dblessing"] = cfg.DblessingGoogleClientID
	}
	authH.ConfigureGoogleClients(googleClients, cfg.GoogleClientID, nil)
	authH.LoginRatePerMinute = cfg.LoginRateLimitPerMinute
	authH.LoginLockoutFailures = cfg.LoginLockoutFailures
	authH.LoginLockout = time.Duration(cfg.LoginLockoutMinutes) * time.Minute
	if err := authH.ConfigureMFA(cfg.MFAEncryptionKey, cfg.RequireOwnerMFA); err != nil {
		slog.Error("mfa config", "err", err)
		os.Exit(1)
	}

	// Project-feature mailer (reminder emails). Unconfigured
	// (no Resend key/from) = features record skipped_not_configured.
	projectMailer := notify.NewResendMailer(cfg.ResendAPIKey, cfg.EmailFrom)

	router := api.NewRouter(api.Deps{
		Cfg:            cfg,
		Mailer:         projectMailer,
		FrontendURL:    cfg.FrontendURL,
		Pool:           pool,
		Redis:          rdb,
		Cache:          cli,
		LLM:            llmCli,
		ADK:            adkRunner,
		Auth:           authH,
		Version:        Version,
		PlatformPool:   platformPool,
		AgencyPool:     agencyPool,
		Origins:        origins,
		ProjectConfigs: projectCfgs,
		BadProjects:    badProjects,
	})

	// Background reclaim for chat-generated .xlsx (not on the
	// download request path). Manifest-driven purge handles durable
	// storage; the legacy local walk covers pre-manifest dev files.
	// Gated like every other background loop: on serverless the
	// function is destroyed between requests, so an ungated sweeper
	// would fire once per cold start and never again.
	reportStop := make(chan struct{})
	if cfg.BackgroundTickers {
		reportsSweeper := &api.Reports{Pool: pool}
		go reportsSweeper.StartSweeper(reportStop)
	} else {
		slog.Info("report sweeper disabled; Supabase owns reclaim")
	}

	// Retention janitor. The actual deletes live in
	// private.maintenance_tick_v2() (migrations 101/110), owned by
	// maintenance_owner: platform_admin can run the fixed-cutoff purge but
	// cannot DELETE audit history directly. Hourly, best-effort. The same
	// gate as every loop: without it the janitor fires once per cold start
	// on serverless and then never ticks (pg_cron owns retention there).
	janitorStop := make(chan struct{})
	if cfg.BackgroundTickers {
		go func() {
			t := time.NewTicker(time.Hour)
			defer t.Stop()
			runJanitor := func() {
				cctx, ccancel := context.WithTimeout(context.Background(), 60*time.Second)
				defer ccancel()
				if _, err := platformPool.Exec(cctx, `SELECT private.maintenance_tick_v2()`); err != nil {
					slog.Warn("janitor maintenance tick", "err", err)
				}
				if _, err := platformPool.Exec(cctx, `SELECT private.agent_approval_retention()`); err != nil {
					slog.Warn("janitor approval retention", "err", err)
				}
			}
			safe.Run("janitor", runJanitor)
			for {
				select {
				case <-janitorStop:
					return
				case <-t.C:
					safe.Run("janitor", runJanitor)
				}
			}
		}()
	} else {
		slog.Info("retention janitor disabled; pg_cron owns retention")
	}

	// Local benchmark profiling only. Keep this restricted to an explicit
	// development process: staging is reachable and a heap profile contains
	// tokens, request bodies and tenant data.
	if addr := os.Getenv("PPROF_ADDR"); addr != "" && cfg.Env == "development" {
		// A heap profile contains tokens and request bodies. Even in
		// development, bind it to loopback unless the operator opted into
		// a reachable address with PPROF_ALLOW_REMOTE=1.
		if !strings.HasPrefix(addr, "127.0.0.1:") && !strings.HasPrefix(addr, "localhost:") &&
			!strings.HasPrefix(addr, "[::1]:") && os.Getenv("PPROF_ALLOW_REMOTE") != "1" {
			slog.Warn("pprof address is not loopback; refusing to expose profiles", "addr", addr)
		} else {
			go func() {
				slog.Info("pprof listening", "addr", addr)
				if err := http.ListenAndServe(addr, nil); err != nil && err != http.ErrServerClosed {
					slog.Error("pprof listen", "err", err)
				}
			}()
		}
	}

	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           router,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		// WriteTimeout covers the slowest response path. An agent turn
		// (adkrunner.TurnTimeout) fits with slack; the deferred report
		// worker is the real bound: pg_cron posts with a 150s budget and
		// Build runs synchronously for up to 150s. At 90s the server
		// killed every large report mid-flight and pg_net retried it.
		// 160s is the worker budget plus flush slack.
		WriteTimeout: 160 * time.Second,
		IdleTimeout:  60 * time.Second,
		// 16KB rejects junk headers early; the largest legitimate
		// header here is a session token. ErrorLog routes net/http
		// internal errors through slog instead of the stdlib logger,
		// so accept failures land structured in the log drain.
		MaxHeaderBytes: 16 << 10,
		ErrorLog:       slog.NewLogLogger(slog.Default().Handler(), slog.LevelWarn),
		// TLSConfig left nil for plain HTTP local; PQC default in 1.27 only applies to TLS.
	}

	// Graceful shutdown.
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		slog.Info("listening", "addr", srv.Addr, "env", cfg.Env, "model", cfg.LLMModel,
			"boot_ms", time.Since(bootStart).Milliseconds())
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("listen", "err", err)
			os.Exit(1)
		}
	}()

	sig := <-stop
	slog.Info("shutdown signal", "sig", sig.String())
	close(reportStop)
	close(janitorStop)
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		slog.Error("shutdown", "err", err)
	}
	// Give Sentry a final chance to flush queued events.
	sentry.Flush(2 * time.Second)
	slog.Info("bye")
}

// reconcileQuarantine syncs the in-memory registry with the durable
// tenant_quarantine table through one runtime-pool RPC (migration 091):
//   - rows fenced at this boot are written, so the Supabase driver honors
//     them and a restart does not silently unfence;
//   - stale boot/reload-derived rows are deleted when the current manifest
//     and entitlement are healthy, so a fixed tenant is not fenced forever;
//   - all remaining rows (operator fences, other processes) are loaded into
//     this process's registry.
//
// A boot failure here is fatal: silent divergence between the registry and
// the table would fence tenants for one driver but not the other.
//
// Using the runtime pool means a serverless cold start never opens the
// direct-5432 admin pool just to reconcile fences; that pool stays lazy
// unless an admin request or a long-lived-host worker actually needs it.
func reconcileQuarantine(ctx context.Context, pool *pgxpool.Pool, fences map[string]string) {
	if fences == nil {
		fences = map[string]string{}
	}
	payload, err := json.Marshal(fences)
	if err != nil {
		slog.Error("quarantine payload marshal failed", "err", err)
		os.Exit(1)
	}
	rows, err := pool.Query(ctx,
		`SELECT tenant_id, reason FROM private.sync_tenant_quarantine($1::jsonb)`,
		string(payload))
	if err != nil {
		slog.Error("quarantine sync failed", "err", err)
		os.Exit(1)
	}
	defer rows.Close()
	for rows.Next() {
		var slug, reason string
		if err := rows.Scan(&slug, &reason); err != nil {
			slog.Error("quarantine scan failed", "err", err)
			os.Exit(1)
		}
		if _, have := fences[slug]; !have {
			slog.Warn("tenant quarantined by previous state or operator", "tenant", slug, "reason", reason)
		}
		tenanthealth.Quarantine(slug, reason)
	}
	if err := rows.Err(); err != nil {
		slog.Error("quarantine rows failed", "err", err)
		os.Exit(1)
	}
}

// healthcheck probes the local /healthz endpoint for container
// orchestration. Port follows PORT (default 8080).
func healthcheck() int {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	client := httpx.NewClient(5 * time.Second)
	resp, err := client.Get("http://127.0.0.1:" + port + "/healthz")
	if err != nil {
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}
