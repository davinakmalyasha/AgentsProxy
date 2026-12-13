// Package users implements D'Blessing account administration.
//
// The platform /v1/auth/register endpoint mints owner|pegawai accounts
// (MFA step-up when the owner has MFA). This feature owns the third
// role: penyewa (tenant-of-the-kos) accounts, which only an owner
// session may create or deactivate. Pegawai creation deliberately
// stays on the platform endpoint — asking for role=pegawai here is a
// 400, not a silent downgrade to penyewa.
//
// Every mutation writes a row to dblessing_audit_log in the same
// transaction, so "who created/deactivated this account" is never a
// matter of memory.
package users

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/davinakmalyasha/agents-proxy/internal/authapi"
	"github.com/davinakmalyasha/agents-proxy/internal/features"
	"github.com/davinakmalyasha/agents-proxy/internal/features/clientctx"
	"github.com/davinakmalyasha/agents-proxy/internal/features/shared/records"
	dblauth "github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/auth"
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
	h := &handler{pool: deps.Pool}
	r.Get("/", h.list)
	r.Post("/", h.create)
	r.Get("/{id}", records.WithValidID(h.getOne))
	r.Patch("/{id}", records.WithValidID(h.patch))
}

type handler struct {
	pool *pgxpool.Pool
}

type userResp struct {
	ID       string `json:"id"`
	Email    string `json:"email"`
	Role     string `json:"role"`
	FullName string `json:"full_name"`
	Phone    string `json:"phone"`
	IsActive bool   `json:"is_active"`
	// Password login can be disabled per account (Google-only penyewa);
	// surfaced so the dashboard can explain "login pakai Google".
	PasswordLoginEnabled  bool   `json:"password_login_enabled"`
	EmailRemindersEnabled bool   `json:"email_reminders_enabled"`
	HasGoogle             bool   `json:"has_google"`
	CreatedAt             string `json:"created_at"`
	UpdatedAt             string `json:"updated_at"`
}

// requireStaffSession admits a real owner or pegawai SESSION. Unlike
// centrum's business-data handlers, a client token is NOT admitted:
// this list is every account's email/phone, and an integration secret
// must not be able to enumerate or mutate identities. Penyewa sessions
// are rejected too — they never see other accounts.
func requireStaffSession(w http.ResponseWriter, r *http.Request) *clientctx.Identity {
	idn := records.RequireIdentity(w, r)
	if idn == nil {
		return nil
	}
	if idn.Role != clientctx.RoleOwner && idn.Role != clientctx.RoleStaff {
		records.WriteJSONError(w, http.StatusForbidden, "staff session required")
		return nil
	}
	return idn
}

type createReq struct {
	Email    string  `json:"email"`
	Password string  `json:"password"`
	Role     *string `json:"role"`
	FullName string  `json:"full_name"`
	Phone    string  `json:"phone"`
}

// create makes a penyewa account. Owner session only.
func (h *handler) create(w http.ResponseWriter, r *http.Request) {
	idn := records.RequireStaffOwner(w, r)
	if idn == nil {
		return
	}
	var req createReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		records.WriteJSONError(w, http.StatusBadRequest, "invalid json")
		return
	}
	if req.Role != nil && strings.TrimSpace(*req.Role) != dblauth.RolePenyewa {
		records.WriteJSONError(w, http.StatusBadRequest,
			"hanya role penyewa yang bisa dibuat di sini; pegawai dibuat lewat /v1/auth/register")
		return
	}
	email := strings.ToLower(strings.TrimSpace(req.Email))
	if !strings.Contains(email, "@") || len(email) > 254 {
		records.WriteJSONError(w, http.StatusBadRequest, "email invalid")
		return
	}
	if len(req.Password) < 8 {
		records.WriteJSONError(w, http.StatusBadRequest, "password must be at least 8 characters")
		return
	}
	if len(req.Password) > 72 {
		records.WriteJSONError(w, http.StatusBadRequest, "password must be at most 72 bytes")
		return
	}
	fullName := strings.TrimSpace(req.FullName)
	if fullName == "" {
		records.WriteJSONError(w, http.StatusBadRequest, "full_name required")
		return
	}
	hash, err := authapi.HashPassword(req.Password)
	if err != nil {
		records.WriteJSONError(w, http.StatusInternalServerError, "internal")
		return
	}
	var created userResp
	var createdAt, updatedAt time.Time
	err = records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		if err := tx.QueryRow(r.Context(), `
			INSERT INTO dblessing_users (tenant_id, email, password_hash, role, full_name, phone)
			VALUES ($1, $2, $3, $4, $5, $6)
			RETURNING id::text, email, role, full_name, COALESCE(phone, ''),
			          password_login_enabled, email_reminders_enabled,
			          (google_sub IS NOT NULL), created_at, updated_at`,
			idn.TenantID(), email, hash, dblauth.RolePenyewa, fullName,
			strings.TrimSpace(req.Phone),
		).Scan(&created.ID, &created.Email, &created.Role, &created.FullName,
			&created.Phone, &created.PasswordLoginEnabled,
			&created.EmailRemindersEnabled, &created.HasGoogle,
			&createdAt, &updatedAt); err != nil {
			return err
		}
		created.IsActive = true
		created.CreatedAt = createdAt.UTC().Format(time.RFC3339)
		created.UpdatedAt = updatedAt.UTC().Format(time.RFC3339)
		return nil
	})
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			records.WriteJSONError(w, http.StatusConflict, "email already registered")
			return
		}
		records.WriteJSONError(w, http.StatusInternalServerError, "internal")
		return
	}
	// Best-effort audit in its own transaction: the account exists even
	// if this write fails, and failing the request after commit would
	// mislead the owner into retrying (and hitting email-taken).
	_ = records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		auditTx(r, tx, idn, "user.create", created.ID, nil, created)
		return nil
	})
	records.WriteJSON(w, http.StatusCreated, created)
}

// auditTx writes one audit row. Callers inside a mutation transaction
// ignore the error only when the mutation is already committed
// (post-commit best-effort); in-transaction callers rely on Exec
// errors surfacing through the surrounding tx error handling.
func auditTx(r *http.Request, tx pgx.Tx, idn *clientctx.Identity, action, entityID string, before, after any) {
	beforeJSON, _ := json.Marshal(before)
	if before == nil {
		beforeJSON = []byte("{}")
	}
	afterJSON, _ := json.Marshal(after)
	if after == nil {
		afterJSON = []byte("{}")
	}
	ip := r.Header.Get("X-Forwarded-For")
	if i := strings.Index(ip, ","); i >= 0 {
		ip = strings.TrimSpace(ip[:i])
	}
	_, _ = tx.Exec(r.Context(), `
		INSERT INTO dblessing_audit_log
		  (tenant_id, actor_user_id, actor_role, action, entity_type, entity_id,
		   before_data, after_data, request_id, ip)
		VALUES ($1, $2, $3, $4, 'user', $5, $6::jsonb, $7::jsonb, $8, $9)`,
		idn.TenantID(), idn.UserID, idn.Role, action, entityID,
		beforeJSON, afterJSON, r.Header.Get("X-Request-Id"), ip)
}

const userCols = `id::text, email, role, full_name, COALESCE(phone, ''), is_active,
	password_login_enabled, email_reminders_enabled,
	(google_sub IS NOT NULL), created_at, updated_at`

func scanUser(row interface{ Scan(dest ...any) error }) (userResp, error) {
	var u userResp
	var createdAt, updatedAt time.Time
	err := row.Scan(&u.ID, &u.Email, &u.Role, &u.FullName, &u.Phone, &u.IsActive,
		&u.PasswordLoginEnabled, &u.EmailRemindersEnabled, &u.HasGoogle,
		&createdAt, &updatedAt)
	if err != nil {
		return u, err
	}
	u.CreatedAt = createdAt.UTC().Format(time.RFC3339)
	u.UpdatedAt = updatedAt.UTC().Format(time.RFC3339)
	return u, nil
}

func (h *handler) list(w http.ResponseWriter, r *http.Request) {
	idn := requireStaffSession(w, r)
	if idn == nil {
		return
	}
	limit, err := records.ParseLimit(r)
	if err != nil {
		records.WriteJSONError(w, http.StatusBadRequest, "invalid limit")
		return
	}
	offset := 0
	if s := strings.TrimSpace(r.URL.Query().Get("offset")); s != "" {
		offset, err = strconv.Atoi(s)
		if err != nil || offset < 0 {
			records.WriteJSONError(w, http.StatusBadRequest, "invalid offset")
			return
		}
	}
	role := strings.TrimSpace(r.URL.Query().Get("role"))
	if role != "" && role != clientctx.RoleOwner && role != clientctx.RoleStaff && role != dblauth.RolePenyewa {
		records.WriteJSONError(w, http.StatusBadRequest, "invalid role filter")
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))

	where := "tenant_id = $1"
	args := []any{idn.TenantID()}
	idx := 2
	if role != "" {
		where += " AND role = $" + strconv.Itoa(idx)
		args = append(args, role)
		idx++
	}
	if q != "" {
		where += " AND (email ILIKE $" + strconv.Itoa(idx) + " OR full_name ILIKE $" + strconv.Itoa(idx) + ")"
		args = append(args, "%"+q+"%")
		idx++
	}
	listSQL := "SELECT " + userCols + " FROM dblessing_users WHERE " + where +
		" ORDER BY created_at DESC, id DESC LIMIT $" + strconv.Itoa(idx) +
		" OFFSET $" + strconv.Itoa(idx+1)
	args = append(args, limit, offset)
	countSQL := "SELECT COUNT(*) FROM dblessing_users WHERE " + where

	items := []userResp{}
	var total int
	err = records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		if err := tx.QueryRow(r.Context(), countSQL, args[:idx-1]...).Scan(&total); err != nil {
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
		records.WriteJSONError(w, http.StatusInternalServerError, "internal")
		return
	}
	records.WriteJSON(w, http.StatusOK, map[string]any{
		"items": items, "total": total, "limit": limit, "offset": offset,
	})
}

func (h *handler) getOne(w http.ResponseWriter, r *http.Request) {
	idn := requireStaffSession(w, r)
	if idn == nil {
		return
	}
	id := chi.URLParam(r, "id")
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
		records.WriteJSONError(w, http.StatusNotFound, "not found")
		return
	}
	records.WriteJSON(w, http.StatusOK, out)
}

type patchReq struct {
	FullName              *string `json:"full_name"`
	Phone                 *string `json:"phone"`
	IsActive              *bool   `json:"is_active"`
	PasswordLoginEnabled  *bool   `json:"password_login_enabled"`
	EmailRemindersEnabled *bool   `json:"email_reminders_enabled"`
	Role                  *string `json:"role"`
}

// patch updates profile/activity fields. Owner session only. Role is
// immutable here, an owner cannot deactivate themselves, and the last
// active owner cannot be deactivated.
func (h *handler) patch(w http.ResponseWriter, r *http.Request) {
	idn := records.RequireStaffOwner(w, r)
	if idn == nil {
		return
	}
	id := chi.URLParam(r, "id")
	var req patchReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		records.WriteJSONError(w, http.StatusBadRequest, "invalid json")
		return
	}
	if req.Role != nil {
		records.WriteJSONError(w, http.StatusBadRequest, "role changes are not supported here")
		return
	}
	if req.IsActive != nil && !*req.IsActive {
		if id == idn.UserID {
			records.WriteJSONError(w, http.StatusBadRequest, "cannot deactivate your own account")
			return
		}
	}
	sets := []string{"updated_at = now()"}
	args := []any{}
	idx := 1
	add := func(expr string, v any) {
		sets = append(sets, expr+" = $"+strconv.Itoa(idx))
		args = append(args, v)
		idx++
	}
	if req.FullName != nil {
		if strings.TrimSpace(*req.FullName) == "" {
			records.WriteJSONError(w, http.StatusBadRequest, "full_name must not be empty")
			return
		}
		add("full_name", strings.TrimSpace(*req.FullName))
	}
	if req.Phone != nil {
		add("phone", strings.TrimSpace(*req.Phone))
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
		records.WriteJSONError(w, http.StatusBadRequest, "no fields to update")
		return
	}

	var before userResp
	var after userResp
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		row := tx.QueryRow(r.Context(),
			"SELECT "+userCols+" FROM dblessing_users WHERE id = $1::uuid AND tenant_id = $2 FOR UPDATE",
			id, idn.TenantID())
		u, err := scanUser(row)
		if err != nil {
			return err
		}
		before = u
		if req.IsActive != nil && !*req.IsActive && u.Role == clientctx.RoleOwner {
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
		auditTx(r, tx, idn, "user.update", id, before, after)
		return nil
	})
	if err != nil {
		switch {
		case errors.Is(err, errLastOwner):
			records.WriteJSONError(w, http.StatusBadRequest, "cannot deactivate the last active owner")
		case errors.Is(err, pgx.ErrNoRows):
			records.WriteJSONError(w, http.StatusNotFound, "not found")
		default:
			records.WriteJSONError(w, http.StatusInternalServerError, "internal")
		}
		return
	}
	records.WriteJSON(w, http.StatusOK, after)
}

var errLastOwner = errors.New("last active owner")
