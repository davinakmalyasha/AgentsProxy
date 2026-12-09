// Package agency is the DFD agency plane: public catalog, intake, human
// auth, client portal, back-office admin, machine agent API, and MCP tools.
//
// All routes are chi (no net/http ServeMux). The router is mounted by the
// root router at /api/v1; the agent sub-router is additionally mounted at
// /api/agent, and the MCP handler at /mcp.
package agency

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/redis/go-redis/v9"

	"github.com/davinakmalyasha/agents-proxy/internal/agency/admin"
	"github.com/davinakmalyasha/agents-proxy/internal/agency/agent"
	agencyauth "github.com/davinakmalyasha/agents-proxy/internal/agency/auth"
	authmod "github.com/davinakmalyasha/agents-proxy/internal/agency/authmod"
	"github.com/davinakmalyasha/agents-proxy/internal/agency/client"
	"github.com/davinakmalyasha/agents-proxy/internal/agency/content"
	"github.com/davinakmalyasha/agents-proxy/internal/agency/docs"
	"github.com/davinakmalyasha/agents-proxy/internal/agency/intake"
	"github.com/davinakmalyasha/agents-proxy/internal/agency/mcpserver"
	"github.com/davinakmalyasha/agents-proxy/internal/agency/misc"
	"github.com/davinakmalyasha/agents-proxy/internal/agency/notify"
	"github.com/davinakmalyasha/agents-proxy/internal/agency/ratelimit"
	"github.com/davinakmalyasha/agents-proxy/internal/agency/response"
	"github.com/davinakmalyasha/agents-proxy/internal/agency/revalidate"
	"github.com/davinakmalyasha/agents-proxy/internal/agency/telemetry"
	"github.com/davinakmalyasha/agents-proxy/internal/middleware"
)

// Notifier is the agency outbound transport (email via Resend; fails
// closed when unconfigured).
type Notifier = notify.Service

// Deps wires the agency plane. Pool is the agency_runtime pool: agency tables
// are deliberately not granted to app_runtime (migration 082), and agency
// authorization is JWT/bearer, never the proxy admin key.
type Deps struct {
	Pool         *pgxpool.Pool
	Redis        *redis.Client
	Logger       *slog.Logger
	Env          string
	JWTSecret    string
	JWTTTL       time.Duration
	SecureCookie bool
	FrontendURL  string
	// AllowOrigins/Origins/TrustedProxyMode let cookie-mutation origin checks
	// use the same multi-frontend policy as CORS.
	AllowOrigins     []string
	Origins          *middleware.DBResolver
	TrustedProxyMode string

	// GoogleClientID enables POST /auth/google; empty disables it (503).
	GoogleClientID string
	// ResendKey/ResendFrom enable email delivery (OTP, password reset,
	// portal events). Empty fails closed outside development.
	ResendKey  string
	ResendFrom string
	// SignupEnabled gates self-service CLIENT registration.
	SignupEnabled bool
	// MCPEmailDailyCap bounds email_send per API key per UTC day on
	// both the MCP tool and REST /agent/email/send (0 disables). The
	// config layer defaults MCP_EMAIL_DAILY_CAP to 100 (0 = disabled);
	// direct Deps constructors must set it explicitly.
	MCPEmailDailyCap int
	// DFDRevalidateURL/DFDRevalidateSecret enable on-demand busts of the
	// DFDWebsite frontend cache after content mutations (see
	// internal/agency/revalidate). Both must be set; either empty
	// disables revalidation (no-op).
	DFDRevalidateURL    string
	DFDRevalidateSecret string
	// TurnstileSecretKey enables Cloudflare Turnstile verification on
	// POST /leads; empty disables it (checks dark, other traps active).
	TurnstileSecretKey string

	SupabaseURL        string
	SupabaseServiceKey string
	SupabaseBucket     string
}

func (d Deps) logger() *slog.Logger {
	if d.Logger != nil {
		return d.Logger
	}
	return slog.Default()
}

// NewRouter builds the /api/v1 chi router.
func NewRouter(d Deps) chi.Router {
	r := chi.NewRouter()
	logger := d.logger()
	// The agency plane is outside the /v1 limiter. Without a top-level
	// bucket, every public catalog read (including view-count UPDATEs) and
	// every invalid bearer-key lookup is unbounded.
	r.Use(ratelimit.NewRateLimiter(d.Redis, 120, time.Minute, "agency-global").Limit)
	// Agency JSON handlers self-cap at 1 MiB; upload needs 6 MiB (5 MiB
	// file + multipart framing).
	r.Use(middleware.LimitJSONBody(6 << 20))
	notifier := notify.New(logger).WithResend(d.ResendKey, d.ResendFrom)
	revalidator := revalidate.New(d.DFDRevalidateURL, d.DFDRevalidateSecret)
	docsStore := docs.NewStore(d.Pool)

	// Public catalog reads. An optional session lets a signed-in
	// editor request drafts; the handler never requires it.
	contentH := content.NewHandler(content.NewStore(d.Pool), logger)
	contentH.RegisterRoutes(r.With(agencyauth.OptionalCookieAuth(d.JWTSecret, d.Pool)))

	cookieAuth := agencyauth.CookieAuth(d.JWTSecret, d.Pool, d.JWTTTL, d.SecureCookie)
	originAllowed := func(origin string) bool {
		// Wildcard "*" is a CORS-read convenience only: it must never
		// satisfy the cookie-mutation origin check (a compromised
		// sibling subdomain would otherwise pass SameOrigin).
		for _, allowed := range d.AllowOrigins {
			if allowed != "*" && allowed == origin {
				return true
			}
		}
		return d.Origins != nil && d.Origins.Allowed(origin)
	}
	sameOrigin := agencyauth.SameOriginWith(d.FrontendURL, d.TrustedProxyMode, originAllowed)
	cookieMutationAuth := func(next http.Handler) http.Handler {
		return sameOrigin(cookieAuth(next))
	}

	// Intake: public lead capture, authenticated web orders.
	intakeH := intake.NewHandler(intake.NewStore(d.Pool), d.Pool, logger).WithTurnstileSecret(d.TurnstileSecretKey)
	intakeH.RegisterRoutes(r, ratelimit.NewRateLimiter(d.Redis, 3, time.Hour, "intake"), cookieMutationAuth)

	// Human auth.
	authH := authmod.NewHandler(authmod.NewStore(d.Pool), d.Pool, logger, d.JWTSecret, d.JWTTTL, d.SecureCookie, d.Env, d.GoogleClientID, d.FrontendURL, notifier, d.SignupEnabled).
		WithSameOriginPolicy(d.TrustedProxyMode, originAllowed)
	r.Route("/auth", func(r chi.Router) {
		authH.RegisterRoutes(r, ratelimit.NewRateLimiter(d.Redis, 5, 15*time.Minute, "auth"))
	})
	superGuard := func(next http.Handler) http.Handler {
		return sameOrigin(cookieAuth(agencyauth.RequireRole("SUPERADMIN")(next)))
	}
	// Client portal: a real customer or a superadmin acting as support.
	// EDITOR is content-only and must never read client orders, invoices or
	// milestone decisions.
	clientGuard := func(next http.Handler) http.Handler {
		return sameOrigin(cookieAuth(agencyauth.RequireRole("CLIENT", "SUPERADMIN")(next)))
	}
	// EDITOR is a content manager only: articles, packages, projects, and
	// promos. Finance, hosting, settings, audit, webhooks, and client orders
	// remain SUPERADMIN-only.
	contentGuard := func(next http.Handler) http.Handler {
		return sameOrigin(cookieAuth(agencyauth.RequireRole("SUPERADMIN", "EDITOR")(next)))
	}

	// Back-office admin. The dashboard is an agency-wide financial
	// aggregate, so it must never be mounted with a broader guard.
	adminH := admin.NewHandler(admin.NewStore(d.Pool), docsStore, d.Pool, logger, d.FrontendURL).WithRevalidator(revalidator)
	adminH.RegisterRoutes(r, superGuard)
	adminH.RegisterCatalogRoutes(r, superGuard, contentGuard)

	// Shared telemetry: one code path, every project auto-discovered.
	// SUPERADMIN-only like the dashboard and audit surfaces.
	telemetry.NewHandler(d.Pool, d.Redis, logger).RegisterRoutes(r, superGuard)

	// Client portal.
	clientH := client.NewHandler(client.NewStore(d.Pool), docsStore, d.Pool, logger, notifier, d.FrontendURL)
	r.Route("/client", func(r chi.Router) {
		clientH.RegisterRoutes(r, clientGuard, superGuard)
	})

	// Machine agent API (bearer key, scope agent).
	r.Route("/agent", func(r chi.Router) {
		r.Use(agencyauth.APIKeyAuth(d.Pool, "agent"))
		agentH := agent.NewHandler(agent.NewStore(d.Pool), d.Pool, logger, notifier).WithEmailDailyCap(d.MCPEmailDailyCap).WithRevalidator(revalidator)
		agentH.RegisterRoutes(r)
		// comms:send checked against the already-authenticated actor —
		// no second key lookup per email request.
		r.With(requireCommsScope).
			Post("/email/send", http.HandlerFunc(agentH.EmailSend))
	})

	// Misc: media upload (SUPERADMIN/content).
	misc.NewHandler(logger, misc.Config{
		SupabaseURL:        d.SupabaseURL,
		SupabaseServiceKey: d.SupabaseServiceKey,
		SupabaseBucket:     d.SupabaseBucket,
	}).RegisterRoutes(r, superGuard, contentGuard)

	return r
}

// NewAgentRouter builds the bearer-guarded agent chi router for the legacy
// /api/agent/* alias (same handlers as /api/v1/agent/*).
func NewAgentRouter(d Deps) chi.Router {
	r := chi.NewRouter()
	logger := d.logger()
	r.Use(ratelimit.NewRateLimiter(d.Redis, 120, time.Minute, "agent-global").Limit)
	r.Use(middleware.LimitJSONBody(1 << 20))
	notifier := notify.New(logger).WithResend(d.ResendKey, d.ResendFrom)
	r.Use(agencyauth.APIKeyAuth(d.Pool, "agent"))
	agentH := agent.NewHandler(agent.NewStore(d.Pool), d.Pool, logger, notifier).WithEmailDailyCap(d.MCPEmailDailyCap).
		WithRevalidator(revalidate.New(d.DFDRevalidateURL, d.DFDRevalidateSecret))
	agentH.RegisterRoutes(r)
	r.With(requireCommsScope).
		Post("/email/send", http.HandlerFunc(agentH.EmailSend))
	return r
}

// requireCommsScope gates comms routes on the actor APIKeyAuth already
// resolved (one DB lookup per request, not two).
func requireCommsScope(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		actor, ok := agencyauth.ActorFrom(r.Context())
		if !ok || actor.Type != "agent" || !agencyauth.HasScope(actor.Scopes, "comms:send") {
			response.Forbidden(w, "Forbidden: api key missing scope comms:send")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// NewMCPHandler builds the MCP streamable-HTTP handler (bearer-guarded by
// the caller, scope agent).
func NewMCPHandler(d Deps) http.Handler {
	logger := d.logger()
	notifier := notify.New(logger).WithResend(d.ResendKey, d.ResendFrom)
	audit := func(ctx context.Context, apiKeyID, tool string, ok bool, detail string) {
		action := "mcp.tool_denied"
		if ok {
			action = "mcp.tool_ok"
		}
		details, _ := json.Marshal(map[string]string{"tool": tool, "outcome": detail})
		if _, err := d.Pool.Exec(ctx, `INSERT INTO audit_logs (actor_type, actor_id, action, target, details)
			VALUES ('AGENT', NULLIF($1,''), $2, $3, $4::jsonb)`, apiKeyID, action, tool, string(details)); err != nil {
			logger.WarnContext(ctx, "mcp audit write failed", "error", err, "tool", tool)
		}
	}
	return mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		return mcpserver.Build(mcpserver.Deps{
			Store:         agent.NewStore(d.Pool),
			Logger:        logger,
			Notifier:      notifier,
			Audit:         audit,
			Pool:          d.Pool,
			EmailDailyCap: d.MCPEmailDailyCap,
			Revalidator:   revalidate.New(d.DFDRevalidateURL, d.DFDRevalidateSecret),
		})
	}, &mcp.StreamableHTTPOptions{
		// Tools are request/response. Stateful sessions are retained in SDK
		// memory until a client sends DELETE, so a valid key could create
		// unbounded sessions.
		Stateless: true,
	})
}

// GuardAgent wraps h with the bearer-key agent-scope guard.
func GuardAgent(pool *pgxpool.Pool, h http.Handler) http.Handler {
	return agencyauth.APIKeyAuth(pool, "agent")(h)
}
