// Package leads is D'Blessing's inquiry pipeline: landing/chatbot
// captures a prospective tenant's details, staff work them from new
// → contacted → visit → converted/lost.
//
// Creation is a business-data write (client token from the frontend
// server route, or a staff session) — never anonymous: the anonymous
// surface is the frontend's own /api/leads shim, which rate-limits
// and forwards with the server-held client token. Reads/patches are
// staff-session only (leads carry names + WhatsApp numbers).
package leads

import (
	"errors"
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

	"github.com/davinakmalyasha/agents-proxy/internal/features"
	"github.com/davinakmalyasha/agents-proxy/internal/features/clientctx"
	"github.com/davinakmalyasha/agents-proxy/internal/features/shared/records"
	dblauth "github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/auth"
	dblshared "github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/shared"
)

const featureName = "leads"

func init() { Register() }

// Register registers the leads feature.
func Register() {
	features.RegisterProject("dblessing", "property", features.Feature{
		Name:          featureName,
		VerticalSlugs: []string{"property"},
		Routes:        routes,
	})
}

func routes(r chi.Router, deps features.BuilderDeps) {
	h := &handler{pool: deps.Pool}
	r.Post("/", h.create)
	r.Get("/", h.list)
	r.Get("/{id}", records.WithValidID(h.getOne))
	r.Patch("/{id}", records.WithValidID(h.patch))
}

type handler struct {
	pool *pgxpool.Pool
}

type leadResp struct {
	ID              string  `json:"id"`
	Name            string  `json:"name"`
	WhatsApp        string  `json:"whatsapp"`
	Email           string  `json:"email"`
	RoomTypeID      *string `json:"room_type_id"`
	FloorPref       *int    `json:"floor_pref"`
	BudgetIDR       *int64  `json:"budget_idr"`
	MoveInDate      *string `json:"move_in_date"`
	Source          string  `json:"source"`
	UTMSource       string  `json:"utm_source"`
	UTMMedium       string  `json:"utm_medium"`
	UTMCampaign     string  `json:"utm_campaign"`
	Notes           string  `json:"notes"`
	Status          string  `json:"status"`
	ConvertedUserID *string `json:"converted_user_id"`
	CreatedAt       string  `json:"created_at"`
	UpdatedAt       string  `json:"updated_at"`
}

const leadCols = `id::text, name, whatsapp, email, room_type_id::text, floor_pref,
	budget_idr, move_in_date::text, source, utm_source, utm_medium,
	utm_campaign, notes, status, converted_user_id::text, created_at, updated_at`

func scanLead(row interface{ Scan(dest ...any) error }) (leadResp, error) {
	var l leadResp
	var createdAt, updatedAt time.Time
	err := row.Scan(&l.ID, &l.Name, &l.WhatsApp, &l.Email, &l.RoomTypeID,
		&l.FloorPref, &l.BudgetIDR, &l.MoveInDate, &l.Source, &l.UTMSource,
		&l.UTMMedium, &l.UTMCampaign, &l.Notes, &l.Status, &l.ConvertedUserID,
		&createdAt, &updatedAt)
	if err != nil {
		return l, err
	}
	l.CreatedAt = createdAt.UTC().Format(time.RFC3339)
	l.UpdatedAt = updatedAt.UTC().Format(time.RFC3339)
	return l, nil
}

// canonicalWhatsApp strips formatting to (+)digits, 8-15 digits.
func canonicalWhatsApp(s string) (string, bool) {
	s = strings.TrimSpace(s)
	plus := strings.HasPrefix(s, "+")
	var b strings.Builder
	for _, c := range s {
		switch {
		case c >= '0' && c <= '9':
			b.WriteRune(c)
		case c == ' ' || c == '-' || c == '.' || c == '(' || c == ')' || c == '+':
		default:
			return "", false
		}
	}
	digits := b.String()
	if len(digits) < 8 || len(digits) > 15 {
		return "", false
	}
	if plus {
		return "+" + digits, true
	}
	return digits, true
}

type createReq struct {
	Name        string `json:"name"`
	WhatsApp    string `json:"whatsapp"`
	Email       string `json:"email"`
	RoomTypeID  string `json:"room_type_id"`
	FloorPref   *int   `json:"floor_pref"`
	BudgetIDR   *int64 `json:"budget_idr"`
	MoveInDate  string `json:"move_in_date"`
	Source      string `json:"source"`
	UTMSource   string `json:"utm_source"`
	UTMMedium   string `json:"utm_medium"`
	UTMCampaign string `json:"utm_campaign"`
	Notes       string `json:"notes"`
	DedupeKey   string `json:"dedupe_key"`
}

func (h *handler) create(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireIdentity(w, r)
	if idn == nil {
		return
	}
	// Client token (landing server route) or staff session only. A
	// logged-in penyewa must not be able to inject rows into the lead
	// pipeline: the public form already posts through the frontend
	// route with the tenant's client token.
	switch idn.Role {
	case clientctx.RoleOwner, clientctx.RoleStaff, clientctx.RoleClient:
	default:
		dblshared.WriteJSONError(w, http.StatusForbidden, "forbidden for this role")
		return
	}
	var req createReq
	if !dblshared.DecodeStrict(w, r, &req) {
		return
	}
	name := strings.TrimSpace(req.Name)
	wa, ok := canonicalWhatsApp(req.WhatsApp)
	if name == "" || len(name) > 200 || !ok {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "name and valid whatsapp required")
		return
	}
	email := strings.ToLower(strings.TrimSpace(req.Email))
	if email != "" {
		addr, err := mail.ParseAddress(email)
		if err != nil || addr.Address != email || len(email) > 254 {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "email invalid")
			return
		}
	}
	if req.FloorPref != nil && *req.FloorPref < 1 {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "floor_pref must be >= 1")
		return
	}
	if req.BudgetIDR != nil && *req.BudgetIDR < 0 {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "budget_idr must be >= 0")
		return
	}
	var moveIn *string
	if strings.TrimSpace(req.MoveInDate) != "" {
		if _, err := time.Parse("2006-01-02", strings.TrimSpace(req.MoveInDate)); err != nil {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "move_in_date must be YYYY-MM-DD")
			return
		}
		v := strings.TrimSpace(req.MoveInDate)
		moveIn = &v
	}
	for _, f := range []struct {
		v   string
		max int
	}{
		{req.Source, 100}, {req.UTMSource, 200}, {req.UTMMedium, 200},
		{req.UTMCampaign, 200}, {req.Notes, 2000}, {req.DedupeKey, 128},
	} {
		if len(f.v) > f.max {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "field too long")
			return
		}
	}
	var roomTypeID *string
	if strings.TrimSpace(req.RoomTypeID) != "" {
		if _, err := uuid.Parse(strings.TrimSpace(req.RoomTypeID)); err != nil {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid room_type_id")
			return
		}
		v := strings.TrimSpace(req.RoomTypeID)
		roomTypeID = &v
	}

	var out leadResp
	statusCode := http.StatusCreated
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		if roomTypeID != nil {
			var exists bool
			if err := tx.QueryRow(r.Context(), `
				SELECT EXISTS(SELECT 1 FROM dblessing_room_types
				 WHERE id = $1::uuid AND tenant_id = $2 AND status = 'active' AND deleted_at IS NULL)`,
				*roomTypeID, idn.TenantID()).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return errRoomTypeNotFound
			}
		}
		row := tx.QueryRow(r.Context(), `
			INSERT INTO dblessing_leads
			  (tenant_id, name, whatsapp, email, room_type_id, floor_pref, budget_idr,
			   move_in_date, source, utm_source, utm_medium, utm_campaign, notes, dedupe_key)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)
			ON CONFLICT (tenant_id, dedupe_key) WHERE dedupe_key <> '' DO NOTHING
			RETURNING `+leadCols,
			idn.TenantID(), name, wa, email, roomTypeID, req.FloorPref, req.BudgetIDR,
			moveIn, strings.TrimSpace(req.Source), strings.TrimSpace(req.UTMSource),
			strings.TrimSpace(req.UTMMedium), strings.TrimSpace(req.UTMCampaign),
			strings.TrimSpace(req.Notes), strings.TrimSpace(req.DedupeKey))
		l, err := scanLead(row)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) && strings.TrimSpace(req.DedupeKey) != "" {
				// Lost the dedupe race (same submit retried): return
				// the existing lead instead of an error.
				statusCode = http.StatusOK
				existing, serr := scanLead(tx.QueryRow(r.Context(),
					"SELECT "+leadCols+" FROM dblessing_leads WHERE tenant_id = $1 AND dedupe_key = $2",
					idn.TenantID(), strings.TrimSpace(req.DedupeKey)))
				if serr != nil {
					return serr
				}
				out = existing
				return nil
			}
			return err
		}
		out = l
		return nil
	})
	if err != nil {
		if errors.Is(err, errRoomTypeNotFound) {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "room_type_id not found")
			return
		}
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23503" {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "room_type_id not found")
			return
		}
		dblshared.WriteJSONError(w, http.StatusInternalServerError, "internal")
		return
	}
	records.WriteJSON(w, statusCode, out)
}

var errRoomTypeNotFound = errors.New("room type not found")

var validLeadStatuses = map[string]bool{
	"new": true, "contacted": true, "visit": true, "converted": true, "lost": true,
}

func (h *handler) list(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireStaffSession(w, r)
	if idn == nil {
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
	where := "tenant_id = $1"
	args := []any{idn.TenantID()}
	idx := 2
	if st := strings.TrimSpace(r.URL.Query().Get("status")); st != "" {
		if !validLeadStatuses[st] {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid status filter")
			return
		}
		where += " AND status = $" + strconv.Itoa(idx)
		args = append(args, st)
		idx++
	}
	if q := strings.TrimSpace(r.URL.Query().Get("q")); q != "" {
		if len(q) > 200 {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "q too long")
			return
		}
		pat := "%" + strings.NewReplacer("\\", "\\\\", "%", "\\%", "_", "\\_").Replace(q) + "%"
		where += " AND (name ILIKE $" + strconv.Itoa(idx) + " ESCAPE '\\' OR whatsapp ILIKE $" + strconv.Itoa(idx) + " ESCAPE '\\')"
		args = append(args, pat)
		idx++
	}
	countArgs := append([]any{}, args...)
	listSQL := "SELECT " + leadCols + " FROM dblessing_leads WHERE " + where +
		" ORDER BY created_at DESC, id DESC LIMIT $" + strconv.Itoa(idx) +
		" OFFSET $" + strconv.Itoa(idx+1)
	args = append(args, limit, offset)

	items := []leadResp{}
	var total int
	err = records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		if err := tx.QueryRow(r.Context(),
			"SELECT COUNT(*) FROM dblessing_leads WHERE "+where, countArgs...).Scan(&total); err != nil {
			return err
		}
		rows, err := tx.Query(r.Context(), listSQL, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			l, err := scanLead(rows)
			if err != nil {
				return err
			}
			items = append(items, l)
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
	idn := dblshared.RequireStaffSession(w, r)
	if idn == nil {
		return
	}
	id := chi.URLParam(r, "id")
	var out leadResp
	err := records.WithTenantRead(r.Context(), h.pool, idn.TenantID(),
		"SELECT "+leadCols+" FROM dblessing_leads WHERE id = $1::uuid AND tenant_id = $2",
		[]any{id, idn.TenantID()},
		func(rows pgx.Rows) error {
			if !rows.Next() {
				if err := rows.Err(); err != nil {
					return err
				}
				return pgx.ErrNoRows
			}
			l, err := scanLead(rows)
			if err != nil {
				return err
			}
			out = l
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

type patchReq struct {
	Status          *string `json:"status"`
	Notes           *string `json:"notes"`
	RoomTypeID      *string `json:"room_type_id"`
	ConvertedUserID *string `json:"converted_user_id"`
}

func (h *handler) patch(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireStaffSession(w, r)
	if idn == nil {
		return
	}
	id := chi.URLParam(r, "id")
	var req patchReq
	if !dblshared.DecodeStrict(w, r, &req) {
		return
	}
	if req.Status != nil && !validLeadStatuses[*req.Status] {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid status")
		return
	}
	if req.Notes != nil && len(*req.Notes) > 2000 {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "notes too long")
		return
	}
	var out leadResp
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		before, err := scanLead(tx.QueryRow(r.Context(),
			"SELECT "+leadCols+" FROM dblessing_leads WHERE id = $1::uuid AND tenant_id = $2 FOR UPDATE",
			id, idn.TenantID()))
		if err != nil {
			return err
		}
		if req.RoomTypeID != nil && strings.TrimSpace(*req.RoomTypeID) != "" {
			var exists bool
			if err := tx.QueryRow(r.Context(), `
				SELECT EXISTS(SELECT 1 FROM dblessing_room_types
				 WHERE id = $1::uuid AND tenant_id = $2 AND deleted_at IS NULL)`,
				*req.RoomTypeID, idn.TenantID()).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return errRoomTypeNotFound
			}
		}
		if req.ConvertedUserID != nil && strings.TrimSpace(*req.ConvertedUserID) != "" {
			// Conversion target must be an existing penyewa of THIS tenant.
			var role string
			err := tx.QueryRow(r.Context(), `
				SELECT role FROM dblessing_users WHERE id = $1::uuid AND tenant_id = $2`,
				*req.ConvertedUserID, idn.TenantID()).Scan(&role)
			if errors.Is(err, pgx.ErrNoRows) {
				return errConvertedNotPenyewa
			}
			if err != nil {
				return err
			}
			if role != dblauth.RolePenyewa {
				return errConvertedNotPenyewa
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
		converting := req.ConvertedUserID != nil && strings.TrimSpace(*req.ConvertedUserID) != ""
		// A conversion always ends at status='converted'; adding the
		// client's status column too would assign it twice and
		// PostgreSQL rejects duplicate SET targets (clients such as
		// the dashboard form legitimately send both).
		if req.Status != nil && !converting {
			add("status", *req.Status)
		}
		if req.Notes != nil {
			add("notes", strings.TrimSpace(*req.Notes))
		}
		if req.RoomTypeID != nil {
			if strings.TrimSpace(*req.RoomTypeID) == "" {
				add("room_type_id", nil)
			} else {
				add("room_type_id", *req.RoomTypeID)
			}
		}
		if req.ConvertedUserID != nil {
			if strings.TrimSpace(*req.ConvertedUserID) == "" {
				add("converted_user_id", nil)
			} else {
				add("converted_user_id", *req.ConvertedUserID)
				// Converting implies the pipeline endpoint.
				sets = append(sets, "status = 'converted'")
			}
		}
		if len(sets) == 1 {
			return errNoFields
		}
		args = append(args, id, idn.TenantID())
		sql := "UPDATE dblessing_leads SET " + strings.Join(sets, ", ") +
			" WHERE id = $" + strconv.Itoa(idx) + "::uuid AND tenant_id = $" + strconv.Itoa(idx+1)
		if _, err := tx.Exec(r.Context(), sql, args...); err != nil {
			return err
		}
		after, err := scanLead(tx.QueryRow(r.Context(),
			"SELECT "+leadCols+" FROM dblessing_leads WHERE id = $1::uuid AND tenant_id = $2",
			id, idn.TenantID()))
		if err != nil {
			return err
		}
		out = after
		return dblshared.WriteAudit(r, tx, idn, "lead.update", "lead", id, before, after)
	})
	if err != nil {
		switch {
		case errors.Is(err, errRoomTypeNotFound):
			dblshared.WriteJSONError(w, http.StatusBadRequest, "room_type_id not found")
		case errors.Is(err, errConvertedNotPenyewa):
			dblshared.WriteJSONError(w, http.StatusBadRequest, "converted_user_id must be a penyewa of this kos")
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

var (
	errNoFields            = errors.New("leads: no fields to update")
	errConvertedNotPenyewa = errors.New("converted user is not a penyewa")
)
