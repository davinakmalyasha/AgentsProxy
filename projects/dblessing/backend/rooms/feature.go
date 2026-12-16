// Package rooms owns D'Blessing's physical inventory: room TYPES
// (catalog + current price) and room UNITS (floor + number + status).
//
// Pricing authority: dblessing_room_types.base_price_idr is the
// CURRENT price mirror; every change also appends a
// dblessing_room_price_history row (effective_from). Leases snapshot
// their rent at signing, so price edits never rewrite history.
// The public pricing feature reads the same mirror.
//
// Authorization: reads = staff session only (owner/pegawai; occupied
// room numbers are operational detail, never public and never exposed
// to client tokens). Type price edits + type/unit deletes = owner
// session + step-up. Unit create/patch = staff session.
package rooms

import (
	"encoding/json"
	"errors"
	"net/http"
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
	dblshared "github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/shared"
)

const featureName = "rooms"

func init() { Register() }

// Register registers the rooms feature.
func Register() {
	features.RegisterProject("dblessing", "property", features.Feature{
		Name:          featureName,
		VerticalSlugs: []string{"property"},
		Routes:        routes,
	})
}

func routes(r chi.Router, deps features.BuilderDeps) {
	h := &handler{pool: deps.Pool, auth: deps.Auth}
	r.Get("/types", h.listTypes)
	r.Post("/types", h.createType)
	r.Get("/types/{id}", records.WithValidID(h.getType))
	r.Patch("/types/{id}", records.WithValidID(h.patchType))
	r.Delete("/types/{id}", records.WithValidID(h.deleteType))
	r.Get("/units", h.listUnits)
	r.Post("/units", h.createUnit)
	r.Get("/units/{id}", records.WithValidID(h.getUnit))
	r.Patch("/units/{id}", records.WithValidID(h.patchUnit))
	r.Delete("/units/{id}", records.WithValidID(h.deleteUnit))
}

type handler struct {
	pool *pgxpool.Pool
	auth *authapi.Auth
}

// requireRead admits staff sessions only (owner/pegawai). Penyewa,
// client tokens and public identities are refused.
func requireRead(w http.ResponseWriter, r *http.Request) *clientctx.Identity {
	idn := dblshared.RequireIdentity(w, r)
	if idn == nil {
		return nil
	}
	switch idn.Role {
	case clientctx.RoleOwner, clientctx.RoleStaff:
		return idn
	default:
		dblshared.WriteJSONError(w, http.StatusForbidden, "forbidden for this role")
		return nil
	}
}

func requireStaff(w http.ResponseWriter, r *http.Request) *clientctx.Identity {
	return dblshared.RequireStaffSession(w, r)
}

func parseLimitOffset(w http.ResponseWriter, r *http.Request) (int, int, bool) {
	limit, err := records.ParseLimit(r)
	if err != nil {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid limit")
		return 0, 0, false
	}
	offset := 0
	if s := strings.TrimSpace(r.URL.Query().Get("offset")); s != "" {
		offset, err = strconv.Atoi(s)
		if err != nil || offset < 0 || offset > 1_000_000 {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid offset")
			return 0, 0, false
		}
	}
	return limit, offset, true
}

/* ------------------------------- types ------------------------------- */

type roomTypeResp struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Description  string   `json:"description"`
	BasePriceIDR int64    `json:"base_price_idr"`
	Capacity     int      `json:"capacity"`
	SizeM2       *float64 `json:"size_m2"`
	PhotoURL     string   `json:"photo_url"`
	Amenities    []string `json:"amenities"`
	Status       string   `json:"status"`
	SortOrder    int      `json:"sort_order"`
	CreatedAt    string   `json:"created_at"`
	UpdatedAt    string   `json:"updated_at"`
}

const typeCols = `id::text, name, description, base_price_idr, capacity,
	size_m2::float8, photo_url,
	COALESCE((SELECT jsonb_agg(value) FROM jsonb_array_elements_text(amenities) value), '[]'::jsonb),
	status, sort_order, created_at, updated_at`

func scanType(row interface{ Scan(dest ...any) error }) (roomTypeResp, error) {
	var t roomTypeResp
	var amenities []string
	var createdAt, updatedAt time.Time
	err := row.Scan(&t.ID, &t.Name, &t.Description, &t.BasePriceIDR, &t.Capacity,
		&t.SizeM2, &t.PhotoURL, &amenities, &t.Status, &t.SortOrder, &createdAt, &updatedAt)
	if err != nil {
		return t, err
	}
	t.Amenities = amenities
	t.CreatedAt = createdAt.UTC().Format(time.RFC3339)
	t.UpdatedAt = updatedAt.UTC().Format(time.RFC3339)
	return t, nil
}

func (h *handler) listTypes(w http.ResponseWriter, r *http.Request) {
	idn := requireRead(w, r)
	if idn == nil {
		return
	}
	limit, offset, ok := parseLimitOffset(w, r)
	if !ok {
		return
	}
	where := "tenant_id = $1 AND deleted_at IS NULL"
	args := []any{idn.TenantID()}
	idx := 2
	if st := strings.TrimSpace(r.URL.Query().Get("status")); st != "" {
		if st != "active" && st != "paused" {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid status filter")
			return
		}
		where += " AND status = $" + strconv.Itoa(idx)
		args = append(args, st)
		idx++
	}
	countArgs := append([]any{}, args...)
	listSQL := "SELECT " + typeCols + " FROM dblessing_room_types WHERE " + where +
		" ORDER BY sort_order, name, id LIMIT $" + strconv.Itoa(idx) + " OFFSET $" + strconv.Itoa(idx+1)
	args = append(args, limit, offset)

	items := []roomTypeResp{}
	var total int
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		if err := tx.QueryRow(r.Context(),
			"SELECT COUNT(*) FROM dblessing_room_types WHERE "+where, countArgs...).Scan(&total); err != nil {
			return err
		}
		rows, err := tx.Query(r.Context(), listSQL, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			t, err := scanType(rows)
			if err != nil {
				return err
			}
			items = append(items, t)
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

type typeReq struct {
	MFACode      *string  `json:"mfa_code"`
	Name         string   `json:"name"`
	Description  string   `json:"description"`
	BasePriceIDR *int64   `json:"base_price_idr"`
	Capacity     *int     `json:"capacity"`
	SizeM2       *float64 `json:"size_m2"`
	PhotoURL     string   `json:"photo_url"`
	Amenities    []string `json:"amenities"`
	Status       string   `json:"status"`
	SortOrder    *int     `json:"sort_order"`
}

func validateTypeFields(name string, price *int64, capacity *int, status string) string {
	if strings.TrimSpace(name) == "" {
		return "name required"
	}
	if len(name) > 200 {
		return "name too long"
	}
	if price != nil && *price < 0 {
		return "base_price_idr must be >= 0"
	}
	if capacity != nil && *capacity < 1 {
		return "capacity must be >= 1"
	}
	if status != "" && status != "active" && status != "paused" {
		return "invalid status"
	}
	return ""
}

func (h *handler) createType(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireStaffOwner(w, r)
	if idn == nil {
		return
	}
	var req typeReq
	if !dblshared.DecodeStrict(w, r, &req) {
		return
	}
	if req.BasePriceIDR == nil {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "base_price_idr required")
		return
	}
	if msg := validateTypeFields(req.Name, req.BasePriceIDR, req.Capacity, req.Status); msg != "" {
		dblshared.WriteJSONError(w, http.StatusBadRequest, msg)
		return
	}
	if req.SizeM2 != nil && *req.SizeM2 < 0 {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "size_m2 must be >= 0")
		return
	}
	if strings.TrimSpace(req.PhotoURL) != "" && !dblshared.ValidImageURL(strings.TrimSpace(req.PhotoURL)) {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "photo_url invalid")
		return
	}
	code := ""
	if req.MFACode != nil {
		code = *req.MFACode
	}
	if !dblshared.RequireStepUp(h.auth, w, r, idn, code) {
		return
	}
	status := req.Status
	if status == "" {
		status = "active"
	}
	capacity := 1
	if req.Capacity != nil {
		capacity = *req.Capacity
	}
	sortOrder := 0
	if req.SortOrder != nil {
		sortOrder = *req.SortOrder
	}
	amenitiesJSON, err := json.Marshal(req.Amenities)
	if err != nil || req.Amenities == nil {
		amenitiesJSON = []byte("[]")
	}
	var out roomTypeResp
	err = records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		var createdAt, updatedAt time.Time
		var amenities []string
		if err := tx.QueryRow(r.Context(), `
			INSERT INTO dblessing_room_types
			  (tenant_id, name, description, base_price_idr, capacity, size_m2, photo_url, amenities, status, sort_order)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8::jsonb,$9,$10)
			RETURNING id::text, name, description, base_price_idr, capacity, size_m2::float8, photo_url,
			          COALESCE((SELECT jsonb_agg(value) FROM jsonb_array_elements_text(amenities) value), '[]'::jsonb),
			          status, sort_order, created_at, updated_at`,
			idn.TenantID(), strings.TrimSpace(req.Name), strings.TrimSpace(req.Description),
			*req.BasePriceIDR, capacity, req.SizeM2, strings.TrimSpace(req.PhotoURL),
			amenitiesJSON, status, sortOrder,
		).Scan(&out.ID, &out.Name, &out.Description, &out.BasePriceIDR, &out.Capacity,
			&out.SizeM2, &out.PhotoURL, &amenities, &out.Status, &out.SortOrder, &createdAt, &updatedAt); err != nil {
			return err
		}
		out.Amenities = amenities
		out.CreatedAt = createdAt.UTC().Format(time.RFC3339)
		out.UpdatedAt = updatedAt.UTC().Format(time.RFC3339)
		if _, err := tx.Exec(r.Context(), `
			INSERT INTO dblessing_room_price_history (tenant_id, room_type_id, price_idr, effective_from, created_by)
			VALUES ($1,$2::uuid,$3,CURRENT_DATE,$4)`,
			idn.TenantID(), out.ID, *req.BasePriceIDR, idn.UserID); err != nil {
			return err
		}
		return dblshared.WriteAudit(r, tx, idn, "room_type.create", "room_type", out.ID, nil, out)
	})
	if err != nil {
		dblshared.WriteJSONError(w, http.StatusInternalServerError, "internal")
		return
	}
	records.WriteJSON(w, http.StatusCreated, out)
}

func (h *handler) getType(w http.ResponseWriter, r *http.Request) {
	idn := requireRead(w, r)
	if idn == nil {
		return
	}
	id := chi.URLParam(r, "id")
	var out roomTypeResp
	err := records.WithTenantRead(r.Context(), h.pool, idn.TenantID(),
		"SELECT "+typeCols+" FROM dblessing_room_types WHERE id = $1::uuid AND tenant_id = $2 AND deleted_at IS NULL",
		[]any{id, idn.TenantID()},
		func(rows pgx.Rows) error {
			if !rows.Next() {
				if err := rows.Err(); err != nil {
					return err
				}
				return pgx.ErrNoRows
			}
			t, err := scanType(rows)
			if err != nil {
				return err
			}
			out = t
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

type patchTypeReq struct {
	Name         *string  `json:"name"`
	Description  *string  `json:"description"`
	BasePriceIDR *int64   `json:"base_price_idr"`
	Capacity     *int     `json:"capacity"`
	SizeM2       *float64 `json:"size_m2"`
	PhotoURL     *string  `json:"photo_url"`
	Amenities    []string `json:"amenities"`
	Status       *string  `json:"status"`
	SortOrder    *int     `json:"sort_order"`
	// EffectiveFrom optionally backdates/dates the price-history row
	// (YYYY-MM-DD). Defaults to today.
	EffectiveFrom *string `json:"effective_from"`
	MFACode       *string `json:"mfa_code"`
}

func (h *handler) patchType(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireStaffOwner(w, r)
	if idn == nil {
		return
	}
	id := chi.URLParam(r, "id")
	var req patchTypeReq
	if !dblshared.DecodeStrict(w, r, &req) {
		return
	}
	code := ""
	if req.MFACode != nil {
		code = *req.MFACode
	}
	if !dblshared.RequireStepUp(h.auth, w, r, idn, code) {
		return
	}
	// Default effective date is the DB's CURRENT_DATE (same source as
	// createType's history row) — mixing Go UTC here made same-day
	// patches land on different rows depending on server timezone.
	var effectiveFrom *string
	if req.EffectiveFrom != nil && strings.TrimSpace(*req.EffectiveFrom) != "" {
		if _, err := time.Parse("2006-01-02", strings.TrimSpace(*req.EffectiveFrom)); err != nil {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "effective_from must be YYYY-MM-DD")
			return
		}
		v := strings.TrimSpace(*req.EffectiveFrom)
		effectiveFrom = &v
	}

	var out roomTypeResp
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		before, err := scanType(tx.QueryRow(r.Context(),
			"SELECT "+typeCols+" FROM dblessing_room_types WHERE id = $1::uuid AND tenant_id = $2 AND deleted_at IS NULL FOR UPDATE",
			id, idn.TenantID()))
		if err != nil {
			return err
		}
		sets := []string{"updated_at = now()"}
		args := []any{}
		idx := 1
		add := func(col string, v any) {
			sets = append(sets, col+" = $"+strconv.Itoa(idx))
			args = append(args, v)
			idx++
		}
		if req.Name != nil {
			if msg := validateTypeFields(*req.Name, nil, nil, ""); msg != "" {
				return errValidation(msg)
			}
			add("name", strings.TrimSpace(*req.Name))
		}
		if req.Description != nil {
			add("description", strings.TrimSpace(*req.Description))
		}
		if req.BasePriceIDR != nil {
			if *req.BasePriceIDR < 0 {
				return errValidation("base_price_idr must be >= 0")
			}
			add("base_price_idr", *req.BasePriceIDR)
		}
		if req.Capacity != nil {
			if *req.Capacity < 1 {
				return errValidation("capacity must be >= 1")
			}
			add("capacity", *req.Capacity)
		}
		if req.SizeM2 != nil {
			if *req.SizeM2 < 0 {
				return errValidation("size_m2 must be >= 0")
			}
			add("size_m2", *req.SizeM2)
		}
		if req.PhotoURL != nil {
			if strings.TrimSpace(*req.PhotoURL) != "" && !dblshared.ValidImageURL(strings.TrimSpace(*req.PhotoURL)) {
				return errValidation("photo_url invalid")
			}
			add("photo_url", strings.TrimSpace(*req.PhotoURL))
		}
		if req.Amenities != nil {
			b, err := json.Marshal(req.Amenities)
			if err != nil {
				return err
			}
			add("amenities", b)
		}
		if req.Status != nil {
			if *req.Status != "active" && *req.Status != "paused" {
				return errValidation("invalid status")
			}
			add("status", *req.Status)
		}
		if req.SortOrder != nil {
			add("sort_order", *req.SortOrder)
		}
		if len(sets) == 1 {
			return errNoFields
		}
		args = append(args, id, idn.TenantID())
		sql := "UPDATE dblessing_room_types SET " + strings.Join(sets, ", ") +
			" WHERE id = $" + strconv.Itoa(idx) + "::uuid AND tenant_id = $" + strconv.Itoa(idx+1) + " AND deleted_at IS NULL"
		if _, err := tx.Exec(r.Context(), sql, args...); err != nil {
			return err
		}
		if req.BasePriceIDR != nil && *req.BasePriceIDR != before.BasePriceIDR {
			if _, err := tx.Exec(r.Context(), `
				INSERT INTO dblessing_room_price_history (tenant_id, room_type_id, price_idr, effective_from, created_by)
				VALUES ($1,$2::uuid,$3,COALESCE($4::date, CURRENT_DATE),$5)
				ON CONFLICT (tenant_id, room_type_id, effective_from) DO UPDATE SET price_idr = EXCLUDED.price_idr, created_by = EXCLUDED.created_by`,
				idn.TenantID(), id, *req.BasePriceIDR, effectiveFrom, idn.UserID); err != nil {
				return err
			}
		}
		after, err := scanType(tx.QueryRow(r.Context(),
			"SELECT "+typeCols+" FROM dblessing_room_types WHERE id = $1::uuid AND tenant_id = $2 AND deleted_at IS NULL",
			id, idn.TenantID()))
		if err != nil {
			return err
		}
		out = after
		return dblshared.WriteAudit(r, tx, idn, "room_type.update", "room_type", id, before, after)
	})
	if err != nil {
		if msg := validationMsg(err); msg != "" {
			dblshared.WriteJSONError(w, http.StatusBadRequest, msg)
			return
		}
		switch {
		case errors.Is(err, errNoFields):
			dblshared.WriteJSONError(w, http.StatusBadRequest, "no fields to update")
		case errors.Is(err, pgx.ErrNoRows):
			dblshared.WriteJSONError(w, http.StatusNotFound, "not found")
		default:
			dblshared.WriteJSONError(w, http.StatusInternalServerError, "internal")
		}
		return
	}
	records.WriteJSON(w, http.StatusOK, out)
}

func (h *handler) deleteType(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireStaffOwner(w, r)
	if idn == nil {
		return
	}
	deleteCode := ""
	if r.ContentLength > 0 {
		var body struct {
			MFACode *string `json:"mfa_code"`
		}
		if dblshared.DecodeStrict(w, r, &body) && body.MFACode != nil {
			deleteCode = *body.MFACode
		}
	}
	if !dblshared.RequireStepUp(h.auth, w, r, idn, deleteCode) {
		return
	}
	id := chi.URLParam(r, "id")
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		before, err := scanType(tx.QueryRow(r.Context(),
			"SELECT "+typeCols+" FROM dblessing_room_types WHERE id = $1::uuid AND tenant_id = $2 AND deleted_at IS NULL FOR UPDATE",
			id, idn.TenantID()))
		if err != nil {
			return err
		}
		var units int
		if err := tx.QueryRow(r.Context(), `
			SELECT COUNT(*) FROM dblessing_rooms
			 WHERE tenant_id = $1 AND room_type_id = $2::uuid AND deleted_at IS NULL`,
			idn.TenantID(), id).Scan(&units); err != nil {
			return err
		}
		if units > 0 {
			return errTypeInUse
		}
		tag, err := tx.Exec(r.Context(), `
			UPDATE dblessing_room_types SET deleted_at = now(), deleted_by = $3, updated_at = now()
			 WHERE id = $1::uuid AND tenant_id = $2 AND deleted_at IS NULL`,
			id, idn.TenantID(), idn.UserID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return pgx.ErrNoRows
		}
		return dblshared.WriteAudit(r, tx, idn, "room_type.delete", "room_type", id, before, map[string]any{"deleted": true})
	})
	if err != nil {
		switch {
		case errors.Is(err, errTypeInUse):
			dblshared.WriteJSONError(w, http.StatusConflict, "tipe kamar masih dipakai unit — tidak bisa dihapus")
		case errors.Is(err, pgx.ErrNoRows):
			dblshared.WriteJSONError(w, http.StatusNotFound, "not found")
		default:
			dblshared.WriteJSONError(w, http.StatusInternalServerError, "internal")
		}
		return
	}
	records.WriteJSON(w, http.StatusOK, map[string]string{"id": id, "status": "deleted"})
}

/* ------------------------------- units ------------------------------- */

type roomUnitResp struct {
	ID         string `json:"id"`
	RoomTypeID string `json:"room_type_id"`
	TypeName   string `json:"type_name"`
	Floor      int    `json:"floor"`
	RoomNumber string `json:"room_number"`
	Status     string `json:"status"`
	PhotoURL   string `json:"photo_url"`
	Notes      string `json:"notes"`
	CreatedAt  string `json:"created_at"`
	UpdatedAt  string `json:"updated_at"`
}

const unitCols = `r.id::text, r.room_type_id::text, rt.name, r.floor, r.room_number,
	r.status, r.photo_url, r.notes, r.created_at, r.updated_at`

func scanUnit(row interface{ Scan(dest ...any) error }) (roomUnitResp, error) {
	var u roomUnitResp
	var createdAt, updatedAt time.Time
	err := row.Scan(&u.ID, &u.RoomTypeID, &u.TypeName, &u.Floor, &u.RoomNumber,
		&u.Status, &u.PhotoURL, &u.Notes, &createdAt, &updatedAt)
	if err != nil {
		return u, err
	}
	u.CreatedAt = createdAt.UTC().Format(time.RFC3339)
	u.UpdatedAt = updatedAt.UTC().Format(time.RFC3339)
	return u, nil
}

var validUnitStatuses = map[string]bool{
	"vacant": true, "occupied": true, "maintenance": true, "cleaning": true, "reserved": true,
}

// unitTransitions is the staff-patch state machine. occupied is only
// entered via a lease and only left via lease end — never by patch.
var unitTransitions = map[string][]string{
	"vacant":      {"maintenance", "cleaning", "reserved"},
	"reserved":    {"vacant", "maintenance"},
	"maintenance": {"vacant", "cleaning"},
	"cleaning":    {"vacant", "maintenance"},
	"occupied":    {},
}

func (h *handler) listUnits(w http.ResponseWriter, r *http.Request) {
	idn := requireRead(w, r)
	if idn == nil {
		return
	}
	limit, offset, ok := parseLimitOffset(w, r)
	if !ok {
		return
	}
	where := "r.tenant_id = $1 AND r.deleted_at IS NULL"
	args := []any{idn.TenantID()}
	idx := 2
	if s := strings.TrimSpace(r.URL.Query().Get("room_type_id")); s != "" {
		if _, err := uuid.Parse(s); err != nil {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid room_type_id")
			return
		}
		where += " AND r.room_type_id = $" + strconv.Itoa(idx) + "::uuid"
		args = append(args, s)
		idx++
	}
	if s := strings.TrimSpace(r.URL.Query().Get("floor")); s != "" {
		floor, err := strconv.Atoi(s)
		if err != nil || floor < 1 {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid floor")
			return
		}
		where += " AND r.floor = $" + strconv.Itoa(idx)
		args = append(args, floor)
		idx++
	}
	if st := strings.TrimSpace(r.URL.Query().Get("status")); st != "" {
		if !validUnitStatuses[st] {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid status filter")
			return
		}
		where += " AND r.status = $" + strconv.Itoa(idx)
		args = append(args, st)
		idx++
	}
	if q := strings.TrimSpace(r.URL.Query().Get("q")); q != "" {
		if len(q) > 100 {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "q too long")
			return
		}
		pat := "%" + strings.NewReplacer("\\", "\\\\", "%", "\\%", "_", "\\_").Replace(q) + "%"
		where += " AND r.room_number ILIKE $" + strconv.Itoa(idx) + " ESCAPE '\\'"
		args = append(args, pat)
		idx++
	}
	countArgs := append([]any{}, args...)
	listSQL := "SELECT " + unitCols + " FROM dblessing_rooms r JOIN dblessing_room_types rt ON rt.id = r.room_type_id AND rt.tenant_id = r.tenant_id WHERE " + where +
		" ORDER BY r.floor, r.room_number LIMIT $" + strconv.Itoa(idx) + " OFFSET $" + strconv.Itoa(idx+1)
	args = append(args, limit, offset)

	items := []roomUnitResp{}
	var total int
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		if err := tx.QueryRow(r.Context(),
			"SELECT COUNT(*) FROM dblessing_rooms r WHERE "+where, countArgs...).Scan(&total); err != nil {
			return err
		}
		rows, err := tx.Query(r.Context(), listSQL, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			u, err := scanUnit(rows)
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

type unitReq struct {
	RoomTypeID string `json:"room_type_id"`
	Floor      *int   `json:"floor"`
	RoomNumber string `json:"room_number"`
	PhotoURL   string `json:"photo_url"`
	Notes      string `json:"notes"`
}

func (h *handler) createUnit(w http.ResponseWriter, r *http.Request) {
	idn := requireStaff(w, r)
	if idn == nil {
		return
	}
	var req unitReq
	if !dblshared.DecodeStrict(w, r, &req) {
		return
	}
	if _, err := uuid.Parse(strings.TrimSpace(req.RoomTypeID)); err != nil {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid room_type_id")
		return
	}
	if req.Floor == nil || *req.Floor < 1 {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "floor must be >= 1")
		return
	}
	number := strings.TrimSpace(req.RoomNumber)
	if number == "" || len(number) > 32 {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "room_number required")
		return
	}
	if strings.TrimSpace(req.PhotoURL) != "" && !dblshared.ValidImageURL(strings.TrimSpace(req.PhotoURL)) {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "photo_url invalid")
		return
	}
	var out roomUnitResp
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		var exists bool
		if err := tx.QueryRow(r.Context(), `
			SELECT EXISTS(SELECT 1 FROM dblessing_room_types
			 WHERE id = $1::uuid AND tenant_id = $2 AND deleted_at IS NULL)`,
			req.RoomTypeID, idn.TenantID()).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return errTypeNotFound
		}
		var typeName string
		if err := tx.QueryRow(r.Context(),
			`SELECT name FROM dblessing_room_types WHERE id = $1::uuid AND tenant_id = $2`,
			req.RoomTypeID, idn.TenantID()).Scan(&typeName); err != nil {
			return err
		}
		var createdAt, updatedAt time.Time
		if err := tx.QueryRow(r.Context(), `
			INSERT INTO dblessing_rooms (tenant_id, room_type_id, floor, room_number, status, photo_url, notes)
			VALUES ($1,$2::uuid,$3,$4,'vacant',$5,$6)
			RETURNING id::text, room_type_id::text, $7, floor, room_number, status, photo_url, notes, created_at, updated_at`,
			idn.TenantID(), req.RoomTypeID, *req.Floor, number,
			strings.TrimSpace(req.PhotoURL), strings.TrimSpace(req.Notes), typeName,
		).Scan(&out.ID, &out.RoomTypeID, &out.TypeName, &out.Floor, &out.RoomNumber,
			&out.Status, &out.PhotoURL, &out.Notes, &createdAt, &updatedAt); err != nil {
			return err
		}
		out.CreatedAt = createdAt.UTC().Format(time.RFC3339)
		out.UpdatedAt = updatedAt.UTC().Format(time.RFC3339)
		return dblshared.WriteAudit(r, tx, idn, "room.create", "room", out.ID, nil, out)
	})
	if err != nil {
		var pgErr *pgconn.PgError
		switch {
		case errors.Is(err, errTypeNotFound):
			dblshared.WriteJSONError(w, http.StatusBadRequest, "room_type_id not found")
		case errors.As(err, &pgErr) && pgErr.Code == "23505":
			dblshared.WriteJSONError(w, http.StatusConflict, "nomor kamar sudah ada di lantai ini")
		default:
			dblshared.WriteJSONError(w, http.StatusInternalServerError, "internal")
		}
		return
	}
	records.WriteJSON(w, http.StatusCreated, out)
}

func (h *handler) getUnit(w http.ResponseWriter, r *http.Request) {
	idn := requireRead(w, r)
	if idn == nil {
		return
	}
	id := chi.URLParam(r, "id")
	var out roomUnitResp
	err := records.WithTenantRead(r.Context(), h.pool, idn.TenantID(),
		"SELECT "+unitCols+" FROM dblessing_rooms r JOIN dblessing_room_types rt ON rt.id = r.room_type_id AND rt.tenant_id = r.tenant_id WHERE r.id = $1::uuid AND r.tenant_id = $2 AND r.deleted_at IS NULL",
		[]any{id, idn.TenantID()},
		func(rows pgx.Rows) error {
			if !rows.Next() {
				if err := rows.Err(); err != nil {
					return err
				}
				return pgx.ErrNoRows
			}
			u, err := scanUnit(rows)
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

type patchUnitReq struct {
	RoomTypeID *string `json:"room_type_id"`
	Floor      *int    `json:"floor"`
	RoomNumber *string `json:"room_number"`
	Status     *string `json:"status"`
	PhotoURL   *string `json:"photo_url"`
	Notes      *string `json:"notes"`
}

func (h *handler) patchUnit(w http.ResponseWriter, r *http.Request) {
	idn := requireStaff(w, r)
	if idn == nil {
		return
	}
	id := chi.URLParam(r, "id")
	var req patchUnitReq
	if !dblshared.DecodeStrict(w, r, &req) {
		return
	}
	var out roomUnitResp
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		before, err := scanUnit(tx.QueryRow(r.Context(),
			"SELECT "+unitCols+" FROM dblessing_rooms r JOIN dblessing_room_types rt ON rt.id = r.room_type_id AND rt.tenant_id = r.tenant_id WHERE r.id = $1::uuid AND r.tenant_id = $2 AND r.deleted_at IS NULL FOR UPDATE OF r",
			id, idn.TenantID()))
		if err != nil {
			return err
		}
		if req.Status != nil {
			if !validUnitStatuses[*req.Status] {
				return errValidation("invalid status")
			}
			if *req.Status == "occupied" && before.Status != "occupied" {
				return errValidation("status occupied hanya lewat pembuatan sewa")
			}
			if *req.Status != before.Status {
				allowed := false
				for _, s := range unitTransitions[before.Status] {
					if s == *req.Status {
						allowed = true
					}
				}
				if !allowed {
					return errValidation("transisi status kamar tidak diizinkan: " + before.Status + " → " + *req.Status)
				}
			}
		}
		if req.Floor != nil && *req.Floor < 1 {
			return errValidation("floor must be >= 1")
		}
		if req.RoomNumber != nil && (strings.TrimSpace(*req.RoomNumber) == "" || len(*req.RoomNumber) > 32) {
			return errValidation("room_number invalid")
		}
		// Identity fields (type/floor/number) cannot change while a
		// lease is active: they feed invoice labels and availability
		// attribution for the running tenancy.
		identityChanged := (req.RoomTypeID != nil && strings.TrimSpace(*req.RoomTypeID) != before.RoomTypeID) ||
			(req.Floor != nil && *req.Floor != before.Floor) ||
			(req.RoomNumber != nil && strings.TrimSpace(*req.RoomNumber) != before.RoomNumber)
		if identityChanged {
			var occupied bool
			if err := tx.QueryRow(r.Context(), `
				SELECT EXISTS(SELECT 1 FROM dblessing_leases
				 WHERE tenant_id = $1 AND room_id = $2::uuid AND status = 'active')`,
				idn.TenantID(), id).Scan(&occupied); err != nil {
				return err
			}
			if occupied {
				return errValidation("kamar berpenghuni aktif — tipe/lantai/nomor tidak bisa diubah selama sewa aktif")
			}
		}
		if req.RoomTypeID != nil {
			if _, err := uuid.Parse(strings.TrimSpace(*req.RoomTypeID)); err != nil {
				return errValidation("invalid room_type_id")
			}
			var exists bool
			if err := tx.QueryRow(r.Context(), `
				SELECT EXISTS(SELECT 1 FROM dblessing_room_types
				 WHERE id = $1::uuid AND tenant_id = $2 AND deleted_at IS NULL)`,
				*req.RoomTypeID, idn.TenantID()).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return errTypeNotFound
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
		if req.RoomTypeID != nil {
			add("room_type_id", strings.TrimSpace(*req.RoomTypeID))
		}
		if req.Floor != nil {
			add("floor", *req.Floor)
		}
		if req.RoomNumber != nil {
			add("room_number", strings.TrimSpace(*req.RoomNumber))
		}
		if req.Status != nil {
			add("status", *req.Status)
		}
		if req.PhotoURL != nil {
			if strings.TrimSpace(*req.PhotoURL) != "" && !dblshared.ValidImageURL(strings.TrimSpace(*req.PhotoURL)) {
				return errValidation("photo_url invalid")
			}
			add("photo_url", strings.TrimSpace(*req.PhotoURL))
		}
		if req.Notes != nil {
			add("notes", strings.TrimSpace(*req.Notes))
		}
		if len(sets) == 1 {
			return errNoFields
		}
		args = append(args, id, idn.TenantID())
		sql := "UPDATE dblessing_rooms SET " + strings.Join(sets, ", ") +
			" WHERE id = $" + strconv.Itoa(idx) + "::uuid AND tenant_id = $" + strconv.Itoa(idx+1) + " AND deleted_at IS NULL"
		if _, err := tx.Exec(r.Context(), sql, args...); err != nil {
			return err
		}
		after, err := scanUnit(tx.QueryRow(r.Context(),
			"SELECT "+unitCols+" FROM dblessing_rooms r JOIN dblessing_room_types rt ON rt.id = r.room_type_id AND rt.tenant_id = r.tenant_id WHERE r.id = $1::uuid AND r.tenant_id = $2 AND r.deleted_at IS NULL",
			id, idn.TenantID()))
		if err != nil {
			return err
		}
		out = after
		return dblshared.WriteAudit(r, tx, idn, "room.update", "room", id, before, after)
	})
	if err != nil {
		if msg := validationMsg(err); msg != "" {
			dblshared.WriteJSONError(w, http.StatusBadRequest, msg)
			return
		}
		var pgErr *pgconn.PgError
		switch {
		case errors.Is(err, errTypeNotFound):
			dblshared.WriteJSONError(w, http.StatusBadRequest, "room_type_id not found")
		case errors.Is(err, errNoFields):
			dblshared.WriteJSONError(w, http.StatusBadRequest, "no fields to update")
		case errors.Is(err, pgx.ErrNoRows):
			dblshared.WriteJSONError(w, http.StatusNotFound, "not found")
		case errors.As(err, &pgErr) && pgErr.Code == "23505":
			dblshared.WriteJSONError(w, http.StatusConflict, "nomor kamar sudah ada di lantai ini")
		default:
			dblshared.WriteJSONError(w, http.StatusInternalServerError, "internal")
		}
		return
	}
	records.WriteJSON(w, http.StatusOK, out)
}

func (h *handler) deleteUnit(w http.ResponseWriter, r *http.Request) {
	// Owner + step-up, mirroring deleteType: removing a unit is a
	// structural catalog change, not a daily staff operation.
	idn := dblshared.RequireStaffOwner(w, r)
	if idn == nil {
		return
	}
	deleteCode := ""
	if r.ContentLength > 0 {
		var body struct {
			MFACode *string `json:"mfa_code"`
		}
		if dblshared.DecodeStrict(w, r, &body) && body.MFACode != nil {
			deleteCode = *body.MFACode
		}
	}
	if !dblshared.RequireStepUp(h.auth, w, r, idn, deleteCode) {
		return
	}
	id := chi.URLParam(r, "id")
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		before, err := scanUnit(tx.QueryRow(r.Context(),
			"SELECT "+unitCols+" FROM dblessing_rooms r JOIN dblessing_room_types rt ON rt.id = r.room_type_id AND rt.tenant_id = r.tenant_id WHERE r.id = $1::uuid AND r.tenant_id = $2 AND r.deleted_at IS NULL FOR UPDATE OF r",
			id, idn.TenantID()))
		if err != nil {
			return err
		}
		var activeLease bool
		if err := tx.QueryRow(r.Context(), `
			SELECT EXISTS(SELECT 1 FROM dblessing_leases
			 WHERE tenant_id = $1 AND room_id = $2::uuid AND status = 'active')`,
			idn.TenantID(), id).Scan(&activeLease); err != nil {
			return err
		}
		if activeLease {
			return errUnitInUse
		}
		tag, err := tx.Exec(r.Context(), `
			UPDATE dblessing_rooms SET deleted_at = now(), deleted_by = $3, updated_at = now()
			 WHERE id = $1::uuid AND tenant_id = $2 AND deleted_at IS NULL`,
			id, idn.TenantID(), idn.UserID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return pgx.ErrNoRows
		}
		return dblshared.WriteAudit(r, tx, idn, "room.delete", "room", id, before, map[string]any{"deleted": true})
	})
	if err != nil {
		switch {
		case errors.Is(err, errUnitInUse):
			dblshared.WriteJSONError(w, http.StatusConflict, "kamar masih ada penghuni aktif — tidak bisa dihapus")
		case errors.Is(err, pgx.ErrNoRows):
			dblshared.WriteJSONError(w, http.StatusNotFound, "not found")
		default:
			dblshared.WriteJSONError(w, http.StatusInternalServerError, "internal")
		}
		return
	}
	records.WriteJSON(w, http.StatusOK, map[string]string{"id": id, "status": "deleted"})
}

var (
	errNoFields     = errors.New("rooms: no fields to update")
	errTypeNotFound = errors.New("room type not found")
	errTypeInUse    = errors.New("room type still has units")
	errUnitInUse    = errors.New("room has active lease")
)

type validationError struct{ msg string }

func (e *validationError) Error() string { return e.msg }
func errValidation(msg string) error     { return &validationError{msg: msg} }
func validationMsg(err error) string {
	var ve *validationError
	if errors.As(err, &ve) {
		return ve.msg
	}
	return ""
}
