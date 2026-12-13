// Package auth is D'Blessing Kost's identity provider.
//
// The platform owns the session directory and token primitives
// (internal/authapi). This package owns D'Blessing's user table
// (dblessing_users) and its login/profile/register rules.
// Authenticate/Profile/Register run inside tenantdb.WithActiveTx;
// ProfileInSchema (the per-request fast path, schema supplied by the
// session resolver) uses tenantdb.WithTxSchema. Either way RLS
// enforces the tenant boundary and a cloned test schema works exactly
// like project_dblessing.
//
// Roles: owner | pegawai | penyewa. The platform /v1/auth/register
// endpoint only mints owner|pegawai (with MFA step-up); penyewa
// accounts are created by the project's own users feature (owner-only)
// or by accepting an invitation — never by self-registration.
package auth

import (
	"context"
	"errors"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/davinakmalyasha/agents-proxy/internal/authapi"
	"github.com/davinakmalyasha/agents-proxy/internal/features/clientctx"
	"github.com/davinakmalyasha/agents-proxy/internal/tenantdb"
)

// RolePenyewa is the tenant role. The platform vocabulary only knows
// owner|pegawai|client|public; penyewa sessions authenticate through
// this provider like any staff session, and project features must
// explicitly reject this role anywhere staff-only data is served.
const RolePenyewa = "penyewa"

func init() { authapi.RegisterProvider("dblessing", New) }

// Provider implements authapi.Provider for D'Blessing.
type Provider struct {
	Pool *pgxpool.Pool
}

// New builds the D'Blessing provider bound to the shared runtime pool.
func New(pool *pgxpool.Pool) authapi.Provider {
	return &Provider{Pool: pool}
}

// dummyBcryptHash keeps password-login timing uniform for accounts
// that have no usable bcrypt hash (Google-only rows store NULL). An
// empty hash would fail the platform comparison instantly, letting an
// unauthenticated caller enumerate which emails are Google-only by
// sampling login latency. Generated once; never a real credential.
var (
	dummyHashOnce sync.Once
	dummyHash     string
)

func dummyBcryptHash() string {
	dummyHashOnce.Do(func() {
		h, err := authapi.HashPassword("dblessing-login-timing-dummy")
		if err == nil {
			dummyHash = h
		}
	})
	return dummyHash
}

// Authenticate reads the credential row for one tenant/email. The platform
// compares the password; this method only owns the lookup. Google-only
// accounts (NULL password_hash) and password-disabled accounts come back
// Active=false; accounts without a valid bcrypt hash get the dummy hash
// substituted so the platform comparison burns the same CPU as a real
// wrong-password attempt and answers with the uniform error.
func (p *Provider) Authenticate(ctx context.Context, tenantID, email string) (authapi.Credentials, error) {
	var c authapi.Credentials
	email = strings.ToLower(strings.TrimSpace(email))
	err := tenantdb.WithActiveTx(ctx, p.Pool, tenantID, func(tx pgx.Tx) error {
		var canPassword bool
		if err := tx.QueryRow(ctx, `
			SELECT id::text, email, COALESCE(password_hash, ''), role, full_name,
			       COALESCE(phone, ''), is_active,
			       (password_hash IS NOT NULL AND password_login_enabled)
			  FROM dblessing_users
			 WHERE tenant_id = $1 AND email = $2`,
			tenantID, email,
		).Scan(&c.User.ID, &c.User.Email, &c.PasswordHash,
			&c.User.Role, &c.User.FullName, &c.User.Phone, &c.Active, &canPassword); err != nil {
			return err
		}
		c.Active = c.Active && canPassword
		if !strings.HasPrefix(c.PasswordHash, "$2") {
			c.PasswordHash = dummyBcryptHash()
		}
		return tx.QueryRow(ctx,
			`SELECT id::text, db_schema, vertical, features
			   FROM private.tenant_lookup($1)`, tenantID).
			Scan(&c.User.ClientID, &c.User.DBSchema, &c.User.Vertical,
				&c.User.Features)
	})
	if errors.Is(err, pgx.ErrNoRows) ||
		errors.Is(err, tenantdb.ErrUnknownTenant) ||
		errors.Is(err, tenantdb.ErrInactiveTenant) {
		return c, authapi.ErrInvalidCredentials
	}
	if err != nil {
		return c, err
	}
	c.User.TenantID = tenantID
	return c, nil
}

// Profile returns the safe public projection for a live user. A deleted or
// deactivated user invalidates the session immediately.
func (p *Provider) Profile(ctx context.Context, tenantID, userID string) (authapi.User, error) {
	var u authapi.User
	err := tenantdb.WithActiveTx(ctx, p.Pool, tenantID, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			SELECT id::text, email, role, full_name, COALESCE(phone, '')
			  FROM dblessing_users
			 WHERE id = $1::uuid AND tenant_id = $2 AND is_active`,
			userID, tenantID,
		).Scan(&u.ID, &u.Email, &u.Role, &u.FullName, &u.Phone); err != nil {
			return err
		}
		return tx.QueryRow(ctx,
			`SELECT id::text, db_schema, vertical, features
			   FROM private.tenant_lookup($1)`, tenantID).
			Scan(&u.ClientID, &u.DBSchema, &u.Vertical, &u.Features)
	})
	if errors.Is(err, pgx.ErrNoRows) ||
		errors.Is(err, tenantdb.ErrUnknownTenant) ||
		errors.Is(err, tenantdb.ErrInactiveTenant) {
		return u, authapi.ErrInvalidCredentials
	}
	if err != nil {
		return u, err
	}
	u.TenantID = tenantID
	return u, nil
}

// ProfileInSchema is the fast path used by the platform session resolver:
// the session statement already returned the tenant's schema and status, so
// only the project user row is read. A deactivated/deleted user still
// invalidates the session immediately.
func (p *Provider) ProfileInSchema(ctx context.Context, tenantID, userID, schema string) (authapi.User, error) {
	var u authapi.User
	err := tenantdb.WithTxSchema(ctx, p.Pool, tenantID, schema, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT id::text, email, role, full_name, COALESCE(phone, '')
			  FROM dblessing_users
			 WHERE id = $1::uuid AND tenant_id = $2 AND is_active`,
			userID, tenantID,
		).Scan(&u.ID, &u.Email, &u.Role, &u.FullName, &u.Phone)
	})
	if errors.Is(err, pgx.ErrNoRows) ||
		errors.Is(err, tenantdb.ErrUnknownTenant) ||
		errors.Is(err, tenantdb.ErrInactiveTenant) {
		return u, authapi.ErrInvalidCredentials
	}
	if err != nil {
		return u, err
	}
	u.TenantID = tenantID
	return u, nil
}

// Register creates a user row for the tenant. The platform has already
// checked the caller's owner session, normalized the email, and hashed the
// password. Role backstop mirrors centrum: owner|pegawai ONLY. Penyewa
// rows are created solely by the project's users feature (its own
// INSERT with role hardcoded), never through this generic path — a
// future caller forwarding request input can therefore never mint a
// penyewa (or escalate roles) unchecked.
func (p *Provider) Register(ctx context.Context, tenantID string, in authapi.RegisterInput) (authapi.User, error) {
	role := strings.ToLower(strings.TrimSpace(in.Role))
	if role != clientctx.RoleOwner && role != clientctx.RoleStaff {
		return authapi.User{}, authapi.ErrInvalidRole
	}
	var u authapi.User
	email := strings.ToLower(strings.TrimSpace(in.Email))
	err := tenantdb.WithActiveTx(ctx, p.Pool, tenantID, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			INSERT INTO dblessing_users (tenant_id, email, password_hash, role, full_name, phone)
			VALUES ($1, $2, $3, $4, $5, $6)
			RETURNING id::text, email, role, full_name, COALESCE(phone, '')`,
			tenantID, email, in.PasswordHash, role,
			strings.TrimSpace(in.FullName), strings.TrimSpace(in.Phone),
		).Scan(&u.ID, &u.Email, &u.Role, &u.FullName, &u.Phone); err != nil {
			return err
		}
		return tx.QueryRow(ctx,
			`SELECT id::text, db_schema, vertical, features
			   FROM private.tenant_lookup($1)`, tenantID).
			Scan(&u.ClientID, &u.DBSchema, &u.Vertical, &u.Features)
	})
	if isUniqueViolation(err) {
		return authapi.User{}, authapi.ErrEmailTaken
	}
	if errors.Is(err, tenantdb.ErrUnknownTenant) ||
		errors.Is(err, tenantdb.ErrInactiveTenant) {
		return authapi.User{}, authapi.ErrInvalidCredentials
	}
	if err != nil {
		return authapi.User{}, err
	}
	u.TenantID = tenantID
	return u, nil
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// ResolveGoogleUser implements authapi.GoogleProvider. Resolution
// order (NO just-in-time creation — accounts are pre-created by the
// owner through the users feature or invitations):
//
//  1. By google_sub: a linked, active account returns its profile.
//  2. By verified email: an active account with no sub yet gets the
//     sub linked in the same transaction (audited), then returns.
//  3. Anything else — unknown email, inactive account, sub conflict,
//     cross-tenant — is ErrInvalidCredentials (uniform).
func (p *Provider) ResolveGoogleUser(ctx context.Context, tenantID, googleSub, email string) (authapi.User, error) {
	var u authapi.User
	email = strings.ToLower(strings.TrimSpace(email))
	err := tenantdb.WithActiveTx(ctx, p.Pool, tenantID, func(tx pgx.Tx) error {
		// 1) By subject.
		err := tx.QueryRow(ctx, `
			SELECT id::text, email, role, full_name, COALESCE(phone, '')
			  FROM dblessing_users
			 WHERE tenant_id = $1 AND google_sub = $2 AND is_active`,
			tenantID, googleSub,
		).Scan(&u.ID, &u.Email, &u.Role, &u.FullName, &u.Phone)
		if err == nil {
			return p.fillTenantProjection(ctx, tx, tenantID, &u)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		// 2) By verified email, link if unlinked.
		var id, existingSub string
		var active bool
		err = tx.QueryRow(ctx, `
			SELECT id::text, COALESCE(google_sub, ''), is_active
			  FROM dblessing_users
			 WHERE tenant_id = $1 AND email = $2`,
			tenantID, email,
		).Scan(&id, &existingSub, &active)
		if errors.Is(err, pgx.ErrNoRows) {
			return authapi.ErrInvalidCredentials
		}
		if err != nil {
			return err
		}
		if !active || (existingSub != "" && existingSub != googleSub) {
			return authapi.ErrInvalidCredentials
		}
		if existingSub == "" {
			tag, err := tx.Exec(ctx, `
				UPDATE dblessing_users
				   SET google_sub = $3, updated_at = now()
				 WHERE tenant_id = $1 AND id = $2::uuid AND google_sub IS NULL`,
				tenantID, id, googleSub)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				// Lost a concurrent link race — fail closed.
				return authapi.ErrInvalidCredentials
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO dblessing_audit_log
				  (tenant_id, actor_user_id, actor_role, action, entity_type, entity_id,
				   before_data, after_data)
				VALUES ($1, $2::uuid, 'system', 'auth.google_link', 'user', $2,
				        '{"has_google":false}'::jsonb, '{"has_google":true}'::jsonb)`,
				tenantID, id); err != nil {
				return err
			}
		}
		if err := tx.QueryRow(ctx, `
			SELECT id::text, email, role, full_name, COALESCE(phone, '')
			  FROM dblessing_users
			 WHERE id = $1::uuid AND tenant_id = $2 AND is_active`,
			id, tenantID,
		).Scan(&u.ID, &u.Email, &u.Role, &u.FullName, &u.Phone); err != nil {
			return err
		}
		return p.fillTenantProjection(ctx, tx, tenantID, &u)
	})
	if errors.Is(err, authapi.ErrInvalidCredentials) ||
		errors.Is(err, pgx.ErrNoRows) ||
		errors.Is(err, tenantdb.ErrUnknownTenant) ||
		errors.Is(err, tenantdb.ErrInactiveTenant) {
		return authapi.User{}, authapi.ErrInvalidCredentials
	}
	if err != nil {
		return u, err
	}
	u.TenantID = tenantID
	return u, nil
}

// fillTenantProjection loads the live tenant entitlement fields the
// same way Profile does, inside the caller's transaction.
func (p *Provider) fillTenantProjection(ctx context.Context, tx pgx.Tx, tenantID string, u *authapi.User) error {
	return tx.QueryRow(ctx,
		`SELECT id::text, db_schema, vertical, features
		   FROM private.tenant_lookup($1)`, tenantID).
		Scan(&u.ClientID, &u.DBSchema, &u.Vertical, &u.Features)
}
