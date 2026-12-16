// Package announcements is D'Blessing's staff-published notice
// board. Penyewa see published, unexpired posts for everyone or
// their own floor; staff see everything (including scheduled and
// expired posts) so they can manage the board.
package announcements

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/davinakmalyasha/agents-proxy/internal/features"
	"github.com/davinakmalyasha/agents-proxy/internal/features/clientctx"
	"github.com/davinakmalyasha/agents-proxy/internal/features/shared/records"
	dblshared "github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/shared"
)

const featureName = "announcements"

func init() { Register() }

// Register registers the announcements feature.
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
	r.Delete("/{id}", records.WithValidID(h.del))
}

type handler struct {
	pool *pgxpool.Pool
}

type announcementResp struct {
	ID          string  `json:"id"`
	Title       string  `json:"title"`
	Body        string  `json:"body"`
	Pinned      bool    `json:"pinned"`
	Audience    string  `json:"audience"`
	Floor       *int    `json:"floor"`
	PublishedAt string  `json:"published_at"`
	ExpiresAt   *string `json:"expires_at"`
	CreatedAt   string  `json:"created_at"`
	UpdatedAt   string  `json:"updated_at"`
}

const annCols = `id::text, title, body, pinned, audience, floor,
	published_at, expires_at, created_at, updated_at`

func scanAnn(row interface{ Scan(dest ...any) error }) (announcementResp, error) {
	var a announcementResp
	var publishedAt time.Time
	var expiresAt *time.Time
	var createdAt, updatedAt time.Time
	err := row.Scan(&a.ID, &a.Title, &a.Body, &a.Pinned, &a.Audience, &a.Floor,
		&publishedAt, &expiresAt, &createdAt, &updatedAt)
	if err != nil {
		return a, err
	}
	a.PublishedAt = publishedAt.UTC().Format(time.RFC3339)
	if expiresAt != nil {
		s := expiresAt.UTC().Format(time.RFC3339)
		a.ExpiresAt = &s
	}
	a.CreatedAt = createdAt.UTC().Format(time.RFC3339)
	a.UpdatedAt = updatedAt.UTC().Format(time.RFC3339)
	return a, nil
}

func isStaff(idn *clientctx.Identity) bool {
	return idn.Role == clientctx.RoleOwner || idn.Role == clientctx.RoleStaff
}

// visibleWhere restricts penyewa reads to published, unexpired,
// audience-matching posts. Floor matching needs the caller's lease
// floor, resolved as a subquery (NULL when no active lease).
func visibleWhere(idn *clientctx.Identity) (string, []any) {
	if isStaff(idn) {
		return "tenant_id = $1", []any{idn.TenantID()}
	}
	return `(tenant_id = $1 AND published_at <= now()
		AND (expires_at IS NULL OR expires_at > now())
		AND (audience = 'all' OR floor = (
			SELECT r.floor FROM dblessing_leases l
			JOIN dblessing_rooms r ON r.id = l.room_id AND r.tenant_id = l.tenant_id
			WHERE l.tenant_id = $1 AND l.user_id = $2::uuid AND l.status = 'active' LIMIT 1)))`,
		[]any{idn.TenantID(), idn.UserID}
}

type annReq struct {
	Title       string  `json:"title"`
	Body        string  `json:"body"`
	Pinned      *bool   `json:"pinned"`
	Audience    string  `json:"audience"`
	Floor       *int    `json:"floor"`
	PublishedAt string  `json:"published_at"`
	ExpiresAt   *string `json:"expires_at"`
}

func validateAnn(title, audience string, floor *int) string {
	if strings.TrimSpace(title) == "" || len(title) > 300 {
		return "title required (max 300 chars)"
	}
	if audience != "all" && audience != "floor" {
		return "audience must be all or floor"
	}
	if audience == "floor" && (floor == nil || *floor < 1) {
		return "floor required when audience=floor"
	}
	return ""
}

func (h *handler) create(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireStaffSession(w, r)
	if idn == nil {
		return
	}
	var req annReq
	if !dblshared.DecodeStrict(w, r, &req) {
		return
	}
	if len(req.Body) > 10000 {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "body too long")
		return
	}
	audience := strings.TrimSpace(req.Audience)
	if audience == "" {
		audience = "all"
	}
	if msg := validateAnn(req.Title, audience, req.Floor); msg != "" {
		dblshared.WriteJSONError(w, http.StatusBadRequest, msg)
		return
	}
	publishedAt := time.Now().UTC()
	if strings.TrimSpace(req.PublishedAt) != "" {
		t, err := time.Parse(time.RFC3339, strings.TrimSpace(req.PublishedAt))
		if err != nil {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "published_at must be RFC3339")
			return
		}
		publishedAt = t
	}
	var expiresAt *time.Time
	if req.ExpiresAt != nil && strings.TrimSpace(*req.ExpiresAt) != "" {
		t, err := time.Parse(time.RFC3339, strings.TrimSpace(*req.ExpiresAt))
		if err != nil {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "expires_at must be RFC3339")
			return
		}
		expiresAt = &t
	}
	if expiresAt != nil && !expiresAt.After(publishedAt) {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "expires_at harus setelah published_at")
		return
	}
	pinned := req.Pinned != nil && *req.Pinned
	// A notice that is live the moment it is created notifies the
	// matching residents: one inbox row per active penyewa (audience
	// all, or with an active lease on the target floor) plus a
	// best-effort push after commit. Future-dated (scheduled) notices
	// simply appear on the board when due and do not queue a ping.
	now := time.Now()
	live := !publishedAt.After(now) && (expiresAt == nil || expiresAt.After(now))
	var out announcementResp
	var pushJobs []dblshared.PushJob
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		pushJobs = nil // deadlock retry re-runs the closure
		var createdAt, updatedAt time.Time
		var pub time.Time
		var exp *time.Time
		if err := tx.QueryRow(r.Context(), `
			INSERT INTO dblessing_announcements
			  (tenant_id, title, body, pinned, audience, floor, published_at, expires_at, created_by)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
			RETURNING id::text, title, body, pinned, audience, floor, published_at, expires_at, created_at, updated_at`,
			idn.TenantID(), strings.TrimSpace(req.Title), strings.TrimSpace(req.Body),
			pinned, audience, req.Floor, publishedAt, expiresAt, idn.UserID,
		).Scan(&out.ID, &out.Title, &out.Body, &out.Pinned, &out.Audience, &out.Floor,
			&pub, &exp, &createdAt, &updatedAt); err != nil {
			return err
		}
		out.PublishedAt = pub.UTC().Format(time.RFC3339)
		if exp != nil {
			s := exp.UTC().Format(time.RFC3339)
			out.ExpiresAt = &s
		}
		out.CreatedAt = createdAt.UTC().Format(time.RFC3339)
		out.UpdatedAt = updatedAt.UTC().Format(time.RFC3339)
		if live {
			// audience=all reaches every active penyewa (leased or not,
			// matching visibleWhere); floor targeting needs an active
			// lease on that floor, hence the LEFT JOINs + predicate.
			rows, err := tx.Query(r.Context(), `
				SELECT DISTINCT u.id::text
				  FROM dblessing_users u
				  LEFT JOIN dblessing_leases l ON l.user_id = u.id AND l.tenant_id = u.tenant_id AND l.status = 'active'
				  LEFT JOIN dblessing_rooms r ON r.id = l.room_id AND r.tenant_id = l.tenant_id
				 WHERE u.tenant_id = $1 AND u.role = 'penyewa' AND u.is_active
				   AND ($2 = 'all' OR r.floor = $3)
				 ORDER BY 1`, idn.TenantID(), audience, req.Floor)
			if err != nil {
				return err
			}
			var uids []string
			for rows.Next() {
				var uid string
				if err := rows.Scan(&uid); err != nil {
					rows.Close()
					return err
				}
				uids = append(uids, uid)
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return err
			}
			rows.Close()
			notifTitle := "Pengumuman: " + truncateRunes(out.Title, 120)
			notifBody := truncateRunes(strings.TrimSpace(out.Body), 240)
			if notifBody == "" {
				notifBody = "Buka portal untuk membaca pengumuman."
			}
			pushTitle := truncateRunes(out.Title, 80)
			for _, uid := range uids {
				dedupe := "announcement:" + out.ID + ":inbox"
				if err := dblshared.InsertNotification(r.Context(), tx, idn.TenantID(), uid,
					"announcement", notifTitle, notifBody, "/penghuni/pengumuman", dedupe); err != nil {
					return err
				}
				pushJobs = append(pushJobs, dblshared.PushJob{
					UserID: uid, Title: pushTitle, Body: notifBody,
					URL: "/penghuni/pengumuman", Tag: dedupe,
				})
			}
		}
		return dblshared.WriteAudit(r, tx, idn, "announcement.create", "announcement", out.ID, nil, out)
	})
	if err != nil {
		dblshared.WriteJSONError(w, http.StatusInternalServerError, "internal")
		return
	}
	if len(pushJobs) > 0 {
		dblshared.DispatchPush(r.Context(), h.pool, idn.TenantID(), pushJobs)
	}
	records.WriteJSON(w, http.StatusCreated, out)
}

// truncateRunes bounds a string to max runes without splitting a
// multi-byte character (notification/push payloads stay small).
func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

func (h *handler) list(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireIdentity(w, r)
	if idn == nil {
		return
	}
	if !isStaff(idn) && idn.Role != "penyewa" {
		dblshared.WriteJSONError(w, http.StatusForbidden, "forbidden for this role")
		return
	}
	where, args := visibleWhere(idn)
	idx := len(args) + 1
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
	where += " AND deleted_at IS NULL"
	if q := strings.TrimSpace(r.URL.Query().Get("q")); q != "" {
		if len(q) > 200 {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "q too long")
			return
		}
		pat := "%" + strings.NewReplacer("\\", "\\\\", "%", "\\%", "_", "\\_").Replace(q) + "%"
		where += " AND (title ILIKE $" + strconv.Itoa(idx) + " ESCAPE '\\' OR body ILIKE $" + strconv.Itoa(idx) + " ESCAPE '\\')"
		args = append(args, pat)
		idx++
	}
	countArgs := append([]any{}, args...)
	listSQL := "SELECT " + annCols + " FROM dblessing_announcements WHERE " + where +
		" ORDER BY pinned DESC, published_at DESC, id DESC LIMIT $" + strconv.Itoa(idx) +
		" OFFSET $" + strconv.Itoa(idx+1)
	args = append(args, limit, offset)

	items := []announcementResp{}
	var total int
	err = records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		if err := tx.QueryRow(r.Context(),
			"SELECT COUNT(*) FROM dblessing_announcements WHERE "+where, countArgs...).Scan(&total); err != nil {
			return err
		}
		rows, err := tx.Query(r.Context(), listSQL, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			a, err := scanAnn(rows)
			if err != nil {
				return err
			}
			items = append(items, a)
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
	if !isStaff(idn) && idn.Role != "penyewa" {
		dblshared.WriteJSONError(w, http.StatusForbidden, "forbidden for this role")
		return
	}
	id := chi.URLParam(r, "id")
	where, args := visibleWhere(idn)
	args = append(args, id)
	q := "SELECT " + annCols + " FROM dblessing_announcements WHERE " + where +
		" AND id = $" + strconv.Itoa(len(args)) + "::uuid AND deleted_at IS NULL"
	var out announcementResp
	err := records.WithTenantRead(r.Context(), h.pool, idn.TenantID(), q, args,
		func(rows pgx.Rows) error {
			if !rows.Next() {
				if err := rows.Err(); err != nil {
					return err
				}
				return pgx.ErrNoRows
			}
			a, err := scanAnn(rows)
			if err != nil {
				return err
			}
			out = a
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
	Title       *string `json:"title"`
	Body        *string `json:"body"`
	Pinned      *bool   `json:"pinned"`
	Audience    *string `json:"audience"`
	Floor       *int    `json:"floor"`
	PublishedAt *string `json:"published_at"`
	ExpiresAt   *string `json:"expires_at"`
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
	var out announcementResp
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		before, err := scanAnn(tx.QueryRow(r.Context(),
			"SELECT "+annCols+" FROM dblessing_announcements WHERE id = $1::uuid AND tenant_id = $2 AND deleted_at IS NULL FOR UPDATE",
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
		if req.Title != nil {
			if strings.TrimSpace(*req.Title) == "" || len(*req.Title) > 300 {
				return errValidation("title invalid")
			}
			add("title", strings.TrimSpace(*req.Title))
		}
		if req.Body != nil {
			if len(*req.Body) > 10000 {
				return errValidation("body too long")
			}
			add("body", strings.TrimSpace(*req.Body))
		}
		if req.Pinned != nil {
			add("pinned", *req.Pinned)
		}
		newAudience := before.Audience
		if req.Audience != nil {
			newAudience = strings.TrimSpace(*req.Audience)
			if newAudience != "all" && newAudience != "floor" {
				return errValidation("audience must be all or floor")
			}
			add("audience", newAudience)
		}
		newFloor := before.Floor
		if req.Floor != nil {
			newFloor = req.Floor
			add("floor", *req.Floor)
		}
		if newAudience == "floor" && (newFloor == nil || *newFloor < 1) {
			return errValidation("floor required when audience=floor")
		}
		if req.PublishedAt != nil {
			t, err := time.Parse(time.RFC3339, strings.TrimSpace(*req.PublishedAt))
			if err != nil {
				return errValidation("published_at must be RFC3339")
			}
			add("published_at", t)
		}
		if req.ExpiresAt != nil {
			if strings.TrimSpace(*req.ExpiresAt) == "" {
				add("expires_at", nil)
			} else {
				t, err := time.Parse(time.RFC3339, strings.TrimSpace(*req.ExpiresAt))
				if err != nil {
					return errValidation("expires_at must be RFC3339")
				}
				add("expires_at", t)
			}
		}
		effExpires := before.ExpiresAt
		if req.ExpiresAt != nil {
			if strings.TrimSpace(*req.ExpiresAt) == "" {
				effExpires = nil
			} else {
				effExpires = req.ExpiresAt
			}
		}
		effPublished := before.PublishedAt
		if req.PublishedAt != nil {
			effPublished = strings.TrimSpace(*req.PublishedAt)
		}
		if effExpires != nil && strings.TrimSpace(*effExpires) != "" {
			expT, e1 := time.Parse(time.RFC3339, strings.TrimSpace(*effExpires))
			pubT, e2 := time.Parse(time.RFC3339, effPublished)
			if e1 == nil && e2 == nil && !expT.After(pubT) {
				return errValidation("expires_at harus setelah published_at")
			}
		}
		if len(sets) == 1 {
			return errNoFields
		}
		args = append(args, id, idn.TenantID())
		sql := "UPDATE dblessing_announcements SET " + strings.Join(sets, ", ") +
			" WHERE id = $" + strconv.Itoa(idx) + "::uuid AND tenant_id = $" + strconv.Itoa(idx+1)
		if _, err := tx.Exec(r.Context(), sql, args...); err != nil {
			return err
		}
		after, err := scanAnn(tx.QueryRow(r.Context(),
			"SELECT "+annCols+" FROM dblessing_announcements WHERE id = $1::uuid AND tenant_id = $2 AND deleted_at IS NULL",
			id, idn.TenantID()))
		if err != nil {
			return err
		}
		out = after
		return dblshared.WriteAudit(r, tx, idn, "announcement.update", "announcement", id, before, after)
	})
	if err != nil {
		writeAnnErr(w, err)
		return
	}
	records.WriteJSON(w, http.StatusOK, out)
}

func (h *handler) del(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireStaffSession(w, r)
	if idn == nil {
		return
	}
	id := chi.URLParam(r, "id")
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		before, err := scanAnn(tx.QueryRow(r.Context(),
			"SELECT "+annCols+" FROM dblessing_announcements WHERE id = $1::uuid AND tenant_id = $2 AND deleted_at IS NULL FOR UPDATE",
			id, idn.TenantID()))
		if err != nil {
			return err
		}
		tag, err := tx.Exec(r.Context(), `
			UPDATE dblessing_announcements SET deleted_at = now(), deleted_by = $3, updated_at = now()
			 WHERE id = $1::uuid AND tenant_id = $2 AND deleted_at IS NULL`,
			id, idn.TenantID(), idn.UserID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return pgx.ErrNoRows
		}
		return dblshared.WriteAudit(r, tx, idn, "announcement.delete", "announcement", id, before, map[string]any{"deleted": true})
	})
	if err != nil {
		writeAnnErr(w, err)
		return
	}
	records.WriteJSON(w, http.StatusOK, map[string]string{"id": id, "status": "deleted"})
}

var errNoFields = errors.New("announcements: no fields to update")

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

func writeAnnErr(w http.ResponseWriter, err error) {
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
}
