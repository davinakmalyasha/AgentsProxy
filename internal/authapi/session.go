package authapi

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/bcrypt"

	"github.com/davinakmalyasha/agents-proxy/internal/auth"
)

// SessionTTL is how long a login lasts before re-auth.
// Staff sessions live 7 days. The old 30-day duration meant a stolen
// bearer token stayed valid for a month with no rotation; seven days
// bounds the exposure while keeping weekly re-auth tolerable.
const SessionTTL = 7 * 24 * time.Hour

// recentAuthTTL bounds password/MFA-authenticated sessions that may perform
// MFA recovery/disable or create staff accounts without logging in again.
const recentAuthTTL = 15 * time.Minute

// HashPassword bcrypt-hashes a password (cost 10 default).
func HashPassword(pw string) (string, error) {
	b, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.DefaultCost)
	return string(b), err
}

// VerifyPassword checks a password against a bcrypt hash.
func VerifyPassword(hash, pw string) bool {
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(pw)) == nil
}

// GenerateSessionToken returns (raw, sha256Hex(raw)) like client tokens.
// Both token kinds use the same platform primitive; only their storage and
// lifetime differ.
func GenerateSessionToken() (string, string, error) {
	return auth.GenerateToken()
}

// HashToken sha256-hashes a session token for lookup.
func HashToken(token string) string {
	return auth.HashToken(token)
}

// providerFor returns the project provider that serves this tenant. A tenant
// without a provider cannot log in; callers turn that into invalid
// credentials rather than revealing whether the tenant exists.
func (a *Auth) providerFor(tenantID string) Provider {
	if a == nil || len(a.Providers) == 0 {
		return nil
	}
	return a.Providers[strings.ToLower(strings.TrimSpace(tenantID))]
}

// RegisterProvider overrides the provider for one tenant. Production builds
// the map from project init registrations; tests use this to bind a fixture
// provider to a cloned tenant without inventing a project folder.
func (a *Auth) RegisterProvider(tenantID string, p Provider) {
	tenantID = strings.ToLower(strings.TrimSpace(tenantID))
	if tenantID == "" || p == nil {
		return
	}
	if a.Providers == nil {
		a.Providers = map[string]Provider{}
	}
	a.Providers[tenantID] = p
}

// RegisterUser creates a staff user for a tenant through its provider. It is
// the shared path for the owner-session /register endpoint and the admin
// bootstrap endpoint; the caller is responsible for authorization.
func (a *Auth) RegisterUser(ctx context.Context, tenantID string, in RegisterInput) (User, error) {
	p := a.providerFor(tenantID)
	if p == nil {
		return User{}, ErrInvalidCredentials
	}
	u, err := p.Register(ctx, tenantID, in)
	if err != nil {
		return User{}, err
	}
	u.TenantID = tenantID
	return u, nil
}

// UserByToken resolves a session token to a user, checking expiry and asking
// the tenant's project provider for the live profile. A missing user,
// inactive user, unknown tenant, paused tenant, or missing provider all become
// pgx.ErrNoRows so the caller's existing 401/public-read fallback stays
// intact.
//
// Migration 090 resolves the session, its clients row, and the once-a-minute
// last_seen_at touch in one statement. The project provider then reads only
// its own user table through the schema that statement just validated. Role
// and is_active are still live on every request: there is deliberately no
// cached profile here.
func (a *Auth) UserByToken(ctx context.Context, tok string) (*User, error) {
	hash := HashToken(tok)

	var userID, tenantID, clientID, schema, status, vertical string
	var features []string
	err := a.authDB().QueryRow(ctx,
		`SELECT user_id::text, tenant_id, client_id::text, db_schema, status, vertical, features
		   FROM private.staff_session_resolve_v2($1)`, hash).
		Scan(&userID, &tenantID, &clientID, &schema, &status, &vertical, &features)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, pgx.ErrNoRows
	}
	if err != nil {
		return nil, err
	}
	if status != "active" {
		return nil, pgx.ErrNoRows
	}

	p := a.providerFor(tenantID)
	if p == nil {
		return nil, pgx.ErrNoRows
	}
	var u User
	if sap, ok := p.(SchemaAwareProvider); ok && schema != "" {
		u, err = sap.ProfileInSchema(ctx, tenantID, userID, schema)
	} else {
		u, err = p.Profile(ctx, tenantID, userID)
	}
	if errors.Is(err, ErrInvalidCredentials) {
		return nil, pgx.ErrNoRows
	}
	if err != nil {
		return nil, err
	}
	u.TenantID = tenantID
	u.ClientID = clientID
	u.DBSchema = schema
	u.Vertical = vertical
	u.Features = features
	return &u, nil
}

// sessionRecent proves the session was created by a recent password/MFA
// authentication. last_seen_at is intentionally irrelevant: ordinary requests
// refresh it and must not turn a stolen old session into a step-up credential.
// SessionRecent exposes the recent-auth check to step-up-sensitive
// endpoints without exposing the session hash or allowing callers to
// bypass it.
func (a *Auth) SessionRecent(ctx context.Context, token string) (bool, error) {
	return a.sessionRecent(ctx, token)
}

// RevokeUserSessions terminates every live session for one user.
// Exported for step-up-sensitive admin actions (password reset,
// password-login disable, deactivation) where killing outstanding
// tokens is part of the remediation, not an optional cleanup.
func (a *Auth) RevokeUserSessions(ctx context.Context, tenantID, userID string) error {
	if a == nil || a.authDB() == nil {
		return errors.New("authapi: auth service unavailable")
	}
	return a.revokeUserSessions(ctx, tenantID, userID)
}

func (a *Auth) sessionRecent(ctx context.Context, token string) (bool, error) {
	if a == nil || a.authDB() == nil || strings.TrimSpace(token) == "" {
		return false, nil
	}
	var recent bool
	err := a.authDB().QueryRow(ctx,
		`SELECT private.staff_session_recent($1, $2::interval)`,
		HashToken(token), recentAuthTTL.String()).Scan(&recent)
	return recent, err
}
