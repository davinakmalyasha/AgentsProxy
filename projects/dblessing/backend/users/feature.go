// Package users implements D'Blessing account administration.
//
// The platform /v1/auth/register endpoint mints owner|pegawai accounts
// (MFA step-up when the owner has MFA). This feature owns the third
// role — penyewa (kos tenants) — plus the ongoing administration
// lifecycle the platform endpoint does not cover:
//
//   - Create penyewa: owner session + step-up only. Pegawai creation
//     deliberately stays on /v1/auth/register (asking for it here is a
//     400). Owner-chosen initial passwords set must_change_password.
//   - Directory: owners see everyone; pegawai see only themselves
//     (centrum precedent — no email/phone enumeration by staff
//     sessions); penyewa cannot list at all but may read their own
//     projection.
//   - Patch tiers: owner may change profile/email/password/activity
//     (step-up required, audited, sessions revoked where the change
//     is a security remediation); pegawai may patch their own
//     name/phone/password; penyewa may patch their own phone and
//     email-reminder opt-in. Role is immutable through this API.
//
// Every mutation writes a dblessing_audit_log row in the SAME
// transaction; an audit failure rolls the mutation back.
package users

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/mail"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/davinakmalyasha/agents-proxy/internal/authapi"
	"github.com/davinakmalyasha/agents-proxy/internal/features"
	"github.com/davinakmalyasha/agents-proxy/internal/features/clientctx"
	"github.com/davinakmalyasha/agents-proxy/internal/features/shared/records"
	dblauth "github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/auth"
	dblshared "github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/shared"
)

const featureName = "users"

func init() { Register() }

// Register registers the users feature. Safe to call from tests after
// features.ResetForTest().
func Register() {
	features.RegisterProject("dblessing", "property", features.Feature{
		Name:          featureName,
		VerticalSlugs: []string{"property"},
		Routes:        routes,
	})
}

func routes(r chi.Router, deps features.BuilderDeps) {
	h := &handler{pool: deps.Pool, auth: deps.Auth}
	r.Get("/", h.list)
	r.Post("/", h.create)
	r.Get("/{id}", records.WithValidID(h.getOne))
	r.Patch("/{id}", records.WithValidID(h.patch))
}

type handler struct {
	pool *pgxpool.Pool
	auth *authapi.Auth
}

type userResp struct {
	ID                    string `json:"id"`
	Email                 string `json:"email"`
	Role                  string `json:"role"`
	FullName              string `json:"full_name"`
	Phone                 string `json:"phone"`
	IsActive              bool   `json:"is_active"`
	PasswordLoginEnabled  bool   `json:"password_login_enabled"`
	EmailRemindersEnabled bool   `json:"email_reminders_enabled"`
	MustChangePassword    bool   `json:"must_change_password"`
	HasGoogle             bool   `json:"has_google"`
	CreatedAt             string `json:"created_at"`
	UpdatedAt             string `json:"updated_at"`
}

const userCols = `id::text, email, role, full_name, COALESCE(phone, ''), is_active,
	password_login_enabled, email_reminders_enabled, must_change_password,
	(google_sub IS NOT NULL), created_at, updated_at`

func scanUser(row interface{ Scan(dest ...any) error }) (userResp, error) {
	var u userResp
	var createdAt, updatedAt time.Time
	err := row.Scan(&u.ID, &u.Email, &u.Role, &u.FullName, &u.Phone, &u.IsActive,
		&u.PasswordLoginEnabled, &u.EmailRemindersEnabled, &u.MustChangePassword,
		&u.HasGoogle, &createdAt, &updatedAt)
	if err != nil {
		return u, err
	}
	u.CreatedAt = createdAt.UTC().Format(time.RFC3339)
	u.UpdatedAt = updatedAt.UTC().Format(time.RFC3339)
	return u, nil
}

// normalizeEmail lowercases and shape-validates an address. The
// parsed address must equal the trimmed input (bare addr-spec only;
// display-name forms are rejected).
func normalizeEmail(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if len(s) > 254 {
		return "", false
	}
	addr, err := mail.ParseAddress(s)
	if err != nil || addr.Address != s {
		return "", false
	}
	return strings.ToLower(s), true
}

func validPassword(pw string) bool {
	return len(pw) >= 8 && len(pw) <= 72
}

type createReq struct {
	Email    string  `json:"email"`
	Password string  `json:"password"`
	Role     *string `json:"role"`
	FullName string  `json:"full_name"`
	Phone    string  `json:"phone"`
	MFACode  *string `json:"mfa_code"`
}

// create makes a penyewa account. Owner session + step-up only.
func (h *handler) create(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireStaffOwner(w, r)
	if idn == nil {
		return
	}
	var req createReq
	if !dblshared.DecodeStrict(w, r, &req) {
		return
	}
	if req.Role != nil && strings.ToLower(strings.TrimSpace(*req.Role)) != dblauth.RolePenyewa {
		dblshared.WriteJSONError(w, http.StatusBadRequest,
			"only penyewa accounts can be created here; pegawai goes through /v1/auth/register")
		return
	}
	email, ok := normalizeEmail(req.Email)
	if !ok {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "email invalid")
		return
	}
	// Empty password = Google-only account: created with a NULL hash
	// and password login disabled; the penyewa links Google by
	// verified email at first sign-in (ResolveGoogleUser). There is
	// intentionally no way for the owner to know a password for it.
	googleOnly := req.Password == ""
	if !googleOnly && !validPassword(req.Password) {
		if len(req.Password) < 8 {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "password must be at least 8 characters")
		} else {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "password must be at most 72 bytes")
		}
		return
	}
	fullName := strings.TrimSpace(req.FullName)
	if fullName == "" || len(fullName) > 200 {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "full_name required")
		return
	}
	phone := strings.TrimSpace(req.Phone)
	if len(phone) > 32 {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "phone too long")
		return
	}
	code := ""
	if req.MFACode != nil {
		code = *req.MFACode
	}
	if !dblshared.RequireStepUp(h.auth, w, r, idn, code) {
		return
	}
	var hash any
	if !googleOnly {
		h, err := authapi.HashPassword(req.Password)
		if err != nil {
			dblshared.WriteJSONError(w, http.StatusInternalServerError, "internal")
			return
		}
		hash = h
	}
	var created userResp
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		var createdAt, updatedAt time.Time
		if err := tx.QueryRow(r.Context(), `
			INSERT INTO dblessing_users
			  (tenant_id, email, password_hash, password_login_enabled, role, full_name, phone, must_change_password)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
			RETURNING id::text, email, role, full_name, COALESCE(phone, ''),
			          password_login_enabled, email_reminders_enabled,
			          must_change_password, false, created_at, updated_at`,
			idn.TenantID(), email, hash, !googleOnly, dblauth.RolePenyewa, fullName, phone, !googleOnly,
		).Scan(&created.ID, &created.Email, &created.Role, &created.FullName,
			&created.Phone, &created.PasswordLoginEnabled,
			&created.EmailRemindersEnabled, &created.MustChangePassword,
			&created.HasGoogle, &createdAt, &updatedAt); err != nil {
			return err
		}
		created.IsActive = true
		created.CreatedAt = createdAt.UTC().Format(time.RFC3339)
		created.UpdatedAt = updatedAt.UTC().Format(time.RFC3339)
		return dblshared.WriteAudit(r, tx, idn, "user.create", "user", created.ID, nil, created)
	})
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			dblshared.WriteJSONError(w, http.StatusConflict, "email already registered")
			return
		}
		dblshared.WriteJSONError(w, http.StatusInternalServerError, "internal")
		return
	}
	records.WriteJSON(w, http.StatusCreated, created)
}

// escapeLike escapes ILIKE wildcards in a user search term.
func escapeLike(s string) string {
	r := strings.NewReplacer("\\", "\\\\", "%", "\\%", "_", "\\_")
	return "%" + r.Replace(s) + "%"
}

func (h *handler) list(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireIdentity(w, r)
	if idn == nil {
		return
	}
	isOwner := idn.Role == clientctx.RoleOwner
	if idn.Role != clientctx.RoleOwner && idn.Role != clientctx.RoleStaff {
		dblshared.WriteJSONError(w, http.StatusForbidden, "staff session required")
		return
	}
	limit, err := records.ParseLimit(r)
	if err != nil {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid limit")
		return
	}
	offset := 0
	if s := strings.TrimSpace(r.URL.Query().Get("offset")); s != "" {
		offset, err = strconv.Atoi(s)
		if err != nil || offset < 0 || offset > 1_000_000 {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid offset")
			return
		}
	}
	role := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("role")))
	if role != "" && role != clientctx.RoleOwner && role != clientctx.RoleStaff && role != dblauth.RolePenyewa {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid role filter")
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if len(q) > 200 {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "q too long")
		return
	}

	// Pegawai see only themselves (centrum precedent): the directory
	// is an owner tool, staff sessions must not enumerate emails.
	where := "tenant_id = $1"
	args := []any{idn.TenantID()}
	idx := 2
	if !isOwner {
		where += " AND id = $" + strconv.Itoa(idx) + "::uuid"
		args = append(args, idn.UserID)
		idx++
	}
	if role != "" {
		where += " AND role = $" + strconv.Itoa(idx)
		args = append(args, role)
		idx++
	}
	if q != "" {
		where += " AND (email ILIKE $" + strconv.Itoa(idx) + " ESCAPE '\\' OR full_name ILIKE $" + strconv.Itoa(idx) + " ESCAPE '\\')"
		args = append(args, escapeLike(q))
		idx++
	}
	listSQL := "SELECT " + userCols + " FROM dblessing_users WHERE " + where +
		" ORDER BY created_at DESC, id DESC LIMIT $" + strconv.Itoa(idx) +
		" OFFSET $" + strconv.Itoa(idx+1)
	countArgs := append([]any{}, args...)
	args = append(args, limit, offset)
	countSQL := "SELECT COUNT(*) FROM dblessing_users WHERE " + where

	items := []userResp{}
	var total int
	err = records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		if err := tx.QueryRow(r.Context(), countSQL, countArgs...).Scan(&total); err != nil {
			return err
		}
		rows, err := tx.Query(r.Context(), listSQL, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			u, err := scanUser(rows)
			if err != nil {
				return err
			}
			items = append(items, u)
		}
		return rows.Err()
	})
	if err != nil {
		dblshared.WriteJSONError(w, http.StatusInternalServerError, "internal")
		return
	}
	records.WriteJSON(w, http.StatusOK, map[string]any{
		"items": items, "total": total, "limit": limit, "offset": offset, "has_more": offset+len(items) < total,
	})
}

func (h *handler) getOne(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireIdentity(w, r)
	if idn == nil {
		return
	}
	if idn.Role != clientctx.RoleOwner && idn.Role != clientctx.RoleStaff && idn.Role != dblauth.RolePenyewa {
		dblshared.WriteJSONError(w, http.StatusForbidden, "staff session required")
		return
	}
	id := chi.URLParam(r, "id")
	// Non-owners may read only themselves; anything else is a uniform
	// 404 so existence of other accounts is not leaked.
	if idn.Role != clientctx.RoleOwner {
		if !sameUUID(id, idn.UserID) {
			dblshared.WriteJSONError(w, http.StatusNotFound, "not found")
			return
		}
	}
	var out userResp
	err := records.WithTenantRead(r.Context(), h.pool, idn.TenantID(),
		"SELECT "+userCols+" FROM dblessing_users WHERE id = $1::uuid AND tenant_id = $2",
		[]any{id, idn.TenantID()},
		func(rows pgx.Rows) error {
			if !rows.Next() {
				if err := rows.Err(); err != nil {
					return err
				}
				return pgx.ErrNoRows
			}
			u, err := scanUser(rows)
			if err != nil {
				return err
			}
			out = u
			return nil
		})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			dblshared.WriteJSONError(w, http.StatusNotFound, "not found")
			return
		}
		dblshared.WriteJSONError(w, http.StatusInternalServerError, "internal")
		return
	}
	records.WriteJSON(w, http.StatusOK, out)
}

func sameUUID(a, b string) bool {
	ua, err1 := uuid.Parse(strings.TrimSpace(a))
	ub, err2 := uuid.Parse(strings.TrimSpace(b))
	return err1 == nil && err2 == nil && ua == ub
}

type patchReq struct {
	FullName              *string `json:"full_name"`
	Phone                 *string `json:"phone"`
	Email                 *string `json:"email"`
	Password              *string `json:"password"`
	IsActive              *bool   `json:"is_active"`
	PasswordLoginEnabled  *bool   `json:"password_login_enabled"`
	EmailRemindersEnabled *bool   `json:"email_reminders_enabled"`
	Role                  *string `json:"role"`
	MFACode               *string `json:"mfa_code"`
	// CurrentPassword is required whenever a user rotates their OWN
	// password (any role; see patch doc). Owner resets of other
	// accounts do not send it.
	CurrentPassword *string `json:"current_password"`
	// UnlinkGoogle (owner only) clears google_sub and revokes
	// sessions — the remediation for a wrongly linked identity.
	UnlinkGoogle *bool `json:"unlink_google"`
}

var (
	errLastOwner               = errors.New("last active owner")
	errLastPasswordOwner       = errors.New("last password-capable owner")
	errFieldNotAllowed         = errors.New("field not allowed for role")
	errCurrentPasswordRequired = errors.New("current password required or invalid")
)

// patch applies the tiered field allowlists from the package doc.
// Owner: step-up always. Pegawai self-service (name/phone/password):
// step-up when the password changes. Penyewa self-service
// (phone/reminders): no step-up (nothing security-critical changes).
func (h *handler) patch(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireIdentity(w, r)
	if idn == nil {
		return
	}
	if idn.Role != clientctx.RoleOwner && idn.Role != clientctx.RoleStaff && idn.Role != dblauth.RolePenyewa {
		dblshared.WriteJSONError(w, http.StatusForbidden, "staff session required")
		return
	}
	id := chi.URLParam(r, "id")
	isOwner := idn.Role == clientctx.RoleOwner
	isSelf := sameUUID(id, idn.UserID)
	if !isOwner && !isSelf {
		dblshared.WriteJSONError(w, http.StatusForbidden, "can only modify your own account")
		return
	}

	var req patchReq
	if !dblshared.DecodeStrict(w, r, &req) {
		return
	}
	if req.Role != nil {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "role changes are not supported here")
		return
	}
	// Tier allowlists (presence-based: sending a forbidden field at
	// all is refused, even with its current value).
	if !isOwner {
		if req.Email != nil || req.IsActive != nil || req.PasswordLoginEnabled != nil || req.UnlinkGoogle != nil {
			dblshared.WriteJSONError(w, http.StatusForbidden, "field not allowed for your role")
			return
		}
		if idn.Role == dblauth.RolePenyewa && req.FullName != nil {
			dblshared.WriteJSONError(w, http.StatusForbidden, "field not allowed for your role")
			return
		}
		// Penyewa password rotation is handled inside the tx: with
		// an existing password it requires the current password
		// (forced-rotation and voluntary paths alike); a Google-only
		// penyewa with no password yet takes the initial-set path.
	}
	if req.FullName != nil && (strings.TrimSpace(*req.FullName) == "" || len(*req.FullName) > 200) {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "full_name invalid")
		return
	}
	if req.Phone != nil && len(*req.Phone) > 32 {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "phone too long")
		return
	}
	var newEmail string
	if req.Email != nil {
		e, ok := normalizeEmail(*req.Email)
		if !ok {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "email invalid")
			return
		}
		newEmail = e
	}
	if req.Password != nil && !validPassword(*req.Password) {
		if len(*req.Password) < 8 {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "password must be at least 8 characters")
		} else {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "password must be at most 72 bytes")
		}
		return
	}
	if req.IsActive != nil && !*req.IsActive && isSelf {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "cannot deactivate your own account")
		return
	}
	if req.PasswordLoginEnabled != nil && !*req.PasswordLoginEnabled && isSelf {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "cannot disable password login on your own account")
		return
	}
	// Step-up: owner always; non-owner when rotating a password -
	// except the Google-only penyewa initial-set. Such an account
	// has no password to prove knowledge of, and a Google-direct
	// session can never satisfy the password/MFA recency window,
	// so without this narrow skip it could never set a password.
	// The skip requires: penyewa role, self, password field set,
	// and a pre-read confirming no password hash exists yet. The
	// TX below re-checks authoritatively (a hash that appeared in
	// the meantime still demands the current password), so a lost
	// race cannot weaken the gate.
	initialSet := false
	if !isOwner && idn.Role == dblauth.RolePenyewa && isSelf && req.Password != nil {
		var hasHash bool
		err := records.WithTenantRead(r.Context(), h.pool, idn.TenantID(),
			`SELECT password_hash IS NOT NULL FROM dblessing_users WHERE id = $1::uuid AND tenant_id = $2`,
			[]any{id, idn.TenantID()},
			func(rows pgx.Rows) error {
				if !rows.Next() {
					return rows.Err()
				}
				return rows.Scan(&hasHash)
			})
		initialSet = err == nil && !hasHash
	}
	if isOwner || (req.Password != nil && !initialSet) {
		code := ""
		if req.MFACode != nil {
			code = *req.MFACode
		}
		if !dblshared.RequireStepUp(h.auth, w, r, idn, code) {
			return
		}
	}

	var newHash string
	if req.Password != nil {
		var err error
		newHash, err = authapi.HashPassword(*req.Password)
		if err != nil {
			dblshared.WriteJSONError(w, http.StatusInternalServerError, "internal")
			return
		}
	}

	var before userResp
	var after userResp
	revokeSessions := false
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		var u userResp
		var hasPasswordHash bool
		row := tx.QueryRow(r.Context(),
			"SELECT "+userCols+", (password_hash IS NOT NULL) FROM dblessing_users WHERE id = $1::uuid AND tenant_id = $2 FOR UPDATE",
			id, idn.TenantID())
		// scanUser reads 12 cols; the 13th (hasPasswordHash) is read
		// by the wrapper below via a second scan into the same row
		// is not possible — fold it into userResp through a shim.
		u, hasPasswordHash, err := scanUserPlus(row)
		if err != nil {
			return err
		}
		before = u

		if req.Password != nil && isSelf {
			// Self-service rotation (any role, penyewa included)
			// must prove knowledge of the CURRENT password when one
			// exists - a stolen session inside the step-up window
			// must not silently take over the account; the portal
			// "Ubah Sandi" page is the voluntary path, the
			// must-change flag only forces it. An account with NO
			// password yet (Google-only penyewa) takes the
			// initial-set branch: no current password exists to
			// prove (handler step-up skip + this re-check are the
			// gate). Owners resetting SOMEONE ELSE's password skip
			// this entirely (their own step-up covers it).
			var storedHash *string
			if err := tx.QueryRow(r.Context(),
				`SELECT password_hash FROM dblessing_users WHERE id = $1::uuid AND tenant_id = $2`,
				id, idn.TenantID()).Scan(&storedHash); err != nil {
				return err
			}
			if storedHash != nil {
				if req.CurrentPassword == nil || *req.CurrentPassword == "" ||
					!authapi.VerifyPassword(*storedHash, *req.CurrentPassword) {
					return errCurrentPasswordRequired
				}
			}
		}

		if req.IsActive != nil && !*req.IsActive && u.Role == clientctx.RoleOwner {
			// Lock active owner rows, then count — parallel
			// deactivations of two owners cannot both pass.
			if err := lockActiveOwners(r.Context(), tx, idn.TenantID()); err != nil {
				return err
			}
			var owners int
			if err := tx.QueryRow(r.Context(), `
				SELECT COUNT(*) FROM dblessing_users
				 WHERE tenant_id = $1 AND role = 'owner' AND is_active`, idn.TenantID()).Scan(&owners); err != nil {
				return err
			}
			if owners <= 1 {
				return errLastOwner
			}
		}
		if req.PasswordLoginEnabled != nil && !*req.PasswordLoginEnabled &&
			u.Role == clientctx.RoleOwner && u.IsActive && hasPasswordHash && u.PasswordLoginEnabled {
			if err := lockActiveOwners(r.Context(), tx, idn.TenantID()); err != nil {
				return err
			}
			var capable int
			if err := tx.QueryRow(r.Context(), `
				SELECT COUNT(*) FROM dblessing_users
				 WHERE tenant_id = $1 AND role = 'owner' AND is_active
				   AND password_hash IS NOT NULL AND password_login_enabled`, idn.TenantID()).Scan(&capable); err != nil {
				return err
			}
			if capable <= 1 {
				return errLastPasswordOwner
			}
		}

		sets := []string{"updated_at = now()"}
		args := []any{}
		idx := 1
		add := func(col string, v any) {
			sets = append(sets, col+" = $"+strconv.Itoa(idx))
			args = append(args, v)
			idx++
		}
		if req.FullName != nil {
			add("full_name", strings.TrimSpace(*req.FullName))
		}
		if req.Phone != nil {
			add("phone", strings.TrimSpace(*req.Phone))
		}
		emailChanged := req.Email != nil && newEmail != before.Email
		if req.Email != nil {
			add("email", newEmail)
			if emailChanged {
				// A corrected email must not keep following the old
				// Google identity: unlink + revoke (below). Without
				// this, sub-first resolution would keep honoring the
				// previous mailbox holder forever.
				add("google_sub", nil)
			}
		}
		if req.UnlinkGoogle != nil && *req.UnlinkGoogle {
			add("google_sub", nil)
		}
		if req.Password != nil {
			add("password_hash", newHash)
			add("password_login_enabled", true)
			// Owner-chosen passwords must be rotated by the account
			// holder; self-chosen ones need not.
			add("must_change_password", !isSelf)
		}
		if req.IsActive != nil {
			add("is_active", *req.IsActive)
		}
		if req.PasswordLoginEnabled != nil {
			add("password_login_enabled", *req.PasswordLoginEnabled)
		}
		if req.EmailRemindersEnabled != nil {
			add("email_reminders_enabled", *req.EmailRemindersEnabled)
		}
		if len(sets) == 1 {
			return errNoFields
		}
		args = append(args, id, idn.TenantID())
		sql := "UPDATE dblessing_users SET " + strings.Join(sets, ", ") +
			" WHERE id = $" + strconv.Itoa(idx) + "::uuid AND tenant_id = $" + strconv.Itoa(idx+1)
		if _, err := tx.Exec(r.Context(), sql, args...); err != nil {
			return err
		}
		u2, err := scanUser(tx.QueryRow(r.Context(),
			"SELECT "+userCols+" FROM dblessing_users WHERE id = $1::uuid AND tenant_id = $2",
			id, idn.TenantID()))
		if err != nil {
			return err
		}
		after = u2
		// Security remediations revoke live sessions post-commit:
		// password rotation by someone else, deactivation, or
		// password-login disable.
		if (req.Password != nil && !isSelf) ||
			(req.IsActive != nil && !*req.IsActive && before.IsActive) ||
			(req.PasswordLoginEnabled != nil && !*req.PasswordLoginEnabled && before.PasswordLoginEnabled) ||
			emailChanged ||
			(req.UnlinkGoogle != nil && *req.UnlinkGoogle) {
			revokeSessions = true
		}
		return dblshared.WriteAudit(r, tx, idn, "user.update", "user", id, before, after)
	})
	if err != nil {
		var pgErr *pgconn.PgError
		switch {
		case errors.Is(err, errLastOwner):
			dblshared.WriteJSONError(w, http.StatusBadRequest, "cannot deactivate the last active owner")
		case errors.Is(err, errLastPasswordOwner):
			dblshared.WriteJSONError(w, http.StatusBadRequest, "cannot disable password login on the last password-capable owner")
		case errors.Is(err, errFieldNotAllowed):
			dblshared.WriteJSONError(w, http.StatusForbidden, "field not allowed for your role")
		case errors.Is(err, errCurrentPasswordRequired):
			dblshared.WriteJSONError(w, http.StatusBadRequest, "current password required or invalid")
		case errors.Is(err, errNoFields):
			dblshared.WriteJSONError(w, http.StatusBadRequest, "no fields to update")
		case errors.Is(err, pgx.ErrNoRows):
			dblshared.WriteJSONError(w, http.StatusNotFound, "not found")
		case errors.As(err, &pgErr) && pgErr.Code == "23505":
			dblshared.WriteJSONError(w, http.StatusConflict, "email already registered")
		default:
			dblshared.WriteJSONError(w, http.StatusInternalServerError, "internal")
		}
		return
	}
	if revokeSessions {
		// Fail LOUD on revocation failure: the mutation committed,
		// but reporting success while possibly-live stolen sessions
		// survive would silently defeat the remediation. The audit
		// row exists either way; the owner retries the toggle.
		revokeErr := errors.New("auth service unavailable")
		if h.auth != nil {
			revokeErr = h.auth.RevokeUserSessions(r.Context(), idn.TenantID(), id)
		}
		if revokeErr != nil {
			slog.Error("users: revoke sessions failed", "tenant", idn.TenantID(), "user", id, "err", revokeErr)
			dblshared.WriteJSONError(w, http.StatusInternalServerError, "updated but session revocation failed; retry the change")
			return
		}
	}
	records.WriteJSON(w, http.StatusOK, after)
}

var errNoFields = errors.New("users: no fields to update")

// scanUserPlus scans userCols plus one trailing boolean
// (password_hash IS NOT NULL) used by the password-login guard.
func scanUserPlus(row interface{ Scan(dest ...any) error }) (userResp, bool, error) {
	var u userResp
	var hasPwHash bool
	var createdAt, updatedAt time.Time
	err := row.Scan(&u.ID, &u.Email, &u.Role, &u.FullName, &u.Phone, &u.IsActive,
		&u.PasswordLoginEnabled, &u.EmailRemindersEnabled, &u.MustChangePassword,
		&u.HasGoogle, &createdAt, &updatedAt, &hasPwHash)
	if err != nil {
		return u, false, err
	}
	u.CreatedAt = createdAt.UTC().Format(time.RFC3339)
	u.UpdatedAt = updatedAt.UTC().Format(time.RFC3339)
	return u, hasPwHash, nil
}

// lockActiveOwners serializes owner-count guards within the tx.
func lockActiveOwners(ctx context.Context, tx pgx.Tx, tenantID string) error {
	rows, err := tx.Query(ctx, `
		SELECT id FROM dblessing_users
		 WHERE tenant_id = $1 AND role = 'owner' AND is_active
		 ORDER BY id FOR UPDATE`, tenantID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
	}
	return rows.Err()
}
