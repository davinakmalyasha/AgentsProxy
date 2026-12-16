// Package complaints owns D'Blessing tickets: tenant complaints and
// maintenance requests in one workflow (type distinguishes them).
//
// Visibility: staff (owner/pegawai sessions) see all tickets and may
// post internal notes; penyewa see only their own tickets and never
// internal replies. Status machine is staff-driven; a penyewa may
// only close their own resolved ticket (confirmation).
package complaints

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/davinakmalyasha/agents-proxy/internal/features"
	"github.com/davinakmalyasha/agents-proxy/internal/features/clientctx"
	"github.com/davinakmalyasha/agents-proxy/internal/features/shared/records"
	dblauth "github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/auth"
	dblshared "github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/shared"
)

const featureName = "complaints"

func init() { Register() }

// Register registers the complaints feature.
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
	r.Post("/{id}/replies", records.WithValidID(h.reply))
}

type handler struct {
	pool *pgxpool.Pool
}

type ticketResp struct {
	ID              string      `json:"id"`
	UserID          string      `json:"user_id"`
	Email           string      `json:"email"`
	FullName        string      `json:"full_name"`
	Type            string      `json:"type"`
	Category        string      `json:"category"`
	Title           string      `json:"title"`
	Body            string      `json:"body"`
	Priority        string      `json:"priority"`
	Status          string      `json:"status"`
	AssignedTo      *string     `json:"assigned_to"`
	AssignedName    string      `json:"assigned_name,omitempty"`
	CameraID        *string     `json:"camera_id"`
	CameraLabel     string      `json:"camera_label,omitempty"`
	PhotoDocumentID *string     `json:"photo_document_id"`
	ResolutionNote  string      `json:"resolution_note"`
	ResolvedAt      *string     `json:"resolved_at"`
	Replies         []replyResp `json:"replies,omitempty"`
	CreatedAt       string      `json:"created_at"`
	UpdatedAt       string      `json:"updated_at"`
}

type replyResp struct {
	ID         string `json:"id"`
	AuthorID   string `json:"author_user_id"`
	AuthorRole string `json:"author_role"`
	Body       string `json:"body"`
	IsInternal bool   `json:"is_internal"`
	CreatedAt  string `json:"created_at"`
}

const ticketCols = `t.id::text, t.user_id::text, u.email, u.full_name, t.type, t.category,
	t.title, t.body, t.priority, t.status, t.assigned_to::text,
	COALESCE(au.full_name,''), t.camera_id::text, COALESCE(c.label,''),
	t.photo_document_id::text, t.resolution_note, t.resolved_at, t.created_at, t.updated_at`

const ticketJoin = `FROM dblessing_tickets t
	JOIN dblessing_users u ON u.id = t.user_id AND u.tenant_id = t.tenant_id
	LEFT JOIN dblessing_users au ON au.id = t.assigned_to AND au.tenant_id = t.tenant_id
	LEFT JOIN dblessing_cameras c ON c.id = t.camera_id AND c.tenant_id = t.tenant_id`

func scanTicket(row interface{ Scan(dest ...any) error }) (ticketResp, error) {
	var t ticketResp
	var resolvedAt *time.Time
	var createdAt, updatedAt time.Time
	err := row.Scan(&t.ID, &t.UserID, &t.Email, &t.FullName, &t.Type, &t.Category,
		&t.Title, &t.Body, &t.Priority, &t.Status, &t.AssignedTo, &t.AssignedName,
		&t.CameraID, &t.CameraLabel, &t.PhotoDocumentID, &t.ResolutionNote,
		&resolvedAt, &createdAt, &updatedAt)
	if err != nil {
		return t, err
	}
	if resolvedAt != nil {
		s := resolvedAt.UTC().Format(time.RFC3339)
		t.ResolvedAt = &s
	}
	t.CreatedAt = createdAt.UTC().Format(time.RFC3339)
	t.UpdatedAt = updatedAt.UTC().Format(time.RFC3339)
	return t, nil
}

func isStaff(idn *clientctx.Identity) bool {
	return idn.Role == clientctx.RoleOwner || idn.Role == clientctx.RoleStaff
}

// requireTenantOrStaff admits penyewa + staff sessions for scoped reads.
func requireTenantOrStaff(w http.ResponseWriter, r *http.Request) *clientctx.Identity {
	idn := dblshared.RequireIdentity(w, r)
	if idn == nil {
		return nil
	}
	if isStaff(idn) || idn.Role == dblauth.RolePenyewa {
		return idn
	}
	dblshared.WriteJSONError(w, http.StatusForbidden, "forbidden for this role")
	return nil
}

var validPriorities = map[string]bool{"low": true, "normal": true, "high": true, "urgent": true}
var validStatuses = map[string]bool{
	"open": true, "assigned": true, "in_progress": true, "resolved": true, "closed": true, "rejected": true,
}

var statusLabels = map[string]string{
	"open": "Baru", "assigned": "Ditugaskan", "in_progress": "Diproses",
	"resolved": "Selesai", "closed": "Ditutup", "rejected": "Ditolak",
}

// statusTransitions is the staff-driven state machine. Same-status
// is always allowed (forms resend the current status alongside
// other fields). Terminal-ish states (resolved/closed/rejected)
// reopen only to open; a penyewa may additionally close their own
// resolved ticket (handled by the role gate in patch, not here).
var statusTransitions = map[string]map[string]bool{
	"open":        {"assigned": true, "in_progress": true, "resolved": true, "closed": true, "rejected": true},
	"assigned":    {"open": true, "in_progress": true, "resolved": true, "closed": true, "rejected": true},
	"in_progress": {"open": true, "assigned": true, "resolved": true, "closed": true, "rejected": true},
	"resolved":    {"open": true, "closed": true},
	"closed":      {"open": true},
	"rejected":    {"open": true},
}

func snippet140(s string) string {
	if r := []rune(s); len(r) > 140 {
		return string(r[:140])
	}
	return s
}

type createReq struct {
	Type            string `json:"type"`
	Category        string `json:"category"`
	Title           string `json:"title"`
	Body            string `json:"body"`
	Priority        string `json:"priority"`
	CameraID        string `json:"camera_id"`
	PhotoDocumentID string `json:"photo_document_id"`
}

func (h *handler) create(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireIdentity(w, r)
	if idn == nil {
		return
	}
	if idn.Role != dblauth.RolePenyewa {
		dblshared.WriteJSONError(w, http.StatusForbidden, "penyewa session required")
		return
	}
	var req createReq
	if !dblshared.DecodeStrict(w, r, &req) {
		return
	}
	typ := strings.TrimSpace(req.Type)
	if typ != "complaint" && typ != "maintenance" {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "type must be complaint or maintenance")
		return
	}
	title := strings.TrimSpace(req.Title)
	if title == "" || len(title) > 300 || len(req.Body) > 5000 || len(req.Category) > 100 {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "title/body/category invalid")
		return
	}
	priority := strings.TrimSpace(req.Priority)
	if priority == "" {
		priority = "normal"
	}
	if !validPriorities[priority] {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid priority")
		return
	}
	var cameraID, photoID *string
	if strings.TrimSpace(req.CameraID) != "" {
		if _, err := uuid.Parse(strings.TrimSpace(req.CameraID)); err != nil {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid camera_id")
			return
		}
		v := strings.TrimSpace(req.CameraID)
		cameraID = &v
	}
	if strings.TrimSpace(req.PhotoDocumentID) != "" {
		if _, err := uuid.Parse(strings.TrimSpace(req.PhotoDocumentID)); err != nil {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid photo_document_id")
			return
		}
		v := strings.TrimSpace(req.PhotoDocumentID)
		photoID = &v
	}

	var out ticketResp
	var notifyStaff []string
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		if cameraID != nil {
			var exists bool
			if err := tx.QueryRow(r.Context(), `
				SELECT EXISTS(SELECT 1 FROM dblessing_cameras
				 WHERE id = $1::uuid AND tenant_id = $2 AND deleted_at IS NULL)`,
				*cameraID, idn.TenantID()).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return errValidation("camera_id tidak ditemukan")
			}
		}
		if photoID != nil {
			var owner *string
			if err := tx.QueryRow(r.Context(), `
				SELECT owner_user_id::text FROM dblessing_documents
				 WHERE id = $1::uuid AND tenant_id = $2 AND deleted_at IS NULL`,
				*photoID, idn.TenantID()).Scan(&owner); err != nil {
				return errValidation("photo_document_id tidak ditemukan")
			}
			if owner == nil || *owner != idn.UserID {
				return errValidation("photo_document_id bukan milik Anda")
			}
		}
		var tid string
		if err := tx.QueryRow(r.Context(), `
			INSERT INTO dblessing_tickets
			  (tenant_id, user_id, type, category, title, body, priority, camera_id, photo_document_id)
			VALUES ($1,$2::uuid,$3,$4,$5,$6,$7,$8,$9) RETURNING id::text`,
			idn.TenantID(), idn.UserID, typ, strings.TrimSpace(req.Category), title,
			strings.TrimSpace(req.Body), priority, cameraID, photoID).Scan(&tid); err != nil {
			return err
		}
		t, err := scanTicket(tx.QueryRow(r.Context(),
			"SELECT "+ticketCols+" "+ticketJoin+" WHERE t.id = $1::uuid AND t.tenant_id = $2",
			tid, idn.TenantID()))
		if err != nil {
			return err
		}
		out = t
		// Ping every active staff inbox: urgent tickets must not
		// sit unseen until someone opens the list page.
		rows, err := tx.Query(r.Context(), `
			SELECT id::text FROM dblessing_users
			 WHERE tenant_id = $1 AND role IN ('owner','pegawai') AND is_active ORDER BY id`,
			idn.TenantID())
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var uid string
			if err := rows.Scan(&uid); err != nil {
				return err
			}
			notifyStaff = append(notifyStaff, uid)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		kindLabel := "Komplain baru"
		if typ == "maintenance" {
			kindLabel = "Permintaan perbaikan baru"
		}
		if len(notifyStaff) > 0 {
			// One set-based insert instead of a round trip per staff
			// row (same rows as the recipient SELECT above).
			if _, err := tx.Exec(r.Context(), `
				INSERT INTO dblessing_notifications
				  (tenant_id, user_id, kind, title, body, link, dedupe_key)
				SELECT $1, id, 'ticket', $2, $3, $4, $5
				  FROM dblessing_users
				 WHERE tenant_id = $1 AND role IN ('owner','pegawai') AND is_active
				ON CONFLICT (tenant_id, user_id, dedupe_key) WHERE dedupe_key <> '' DO NOTHING`,
				idn.TenantID(), kindLabel+": "+title, snippet140(strings.TrimSpace(req.Body)),
				"/app/komplain?ticket="+tid, "ticket-created:"+tid); err != nil {
				return err
			}
		}
		return dblshared.WriteAudit(r, tx, idn, "ticket.create", "ticket", tid, nil, out)
	})
	if err != nil {
		if msg := validationMsg(err); msg != "" {
			dblshared.WriteJSONError(w, http.StatusBadRequest, msg)
			return
		}
		dblshared.WriteJSONError(w, http.StatusInternalServerError, "internal")
		return
	}
	if len(notifyStaff) > 0 {
		jobs := make([]dblshared.PushJob, 0, len(notifyStaff))
		for _, uid := range notifyStaff {
			jobs = append(jobs, dblshared.PushJob{
				UserID: uid, Title: "Tiket baru masuk",
				Body: "Ada komplain/perbaikan baru. Buka dashboard untuk detail.",
				URL:  "/app/komplain", Tag: "ticket-created:" + out.ID,
			})
		}
		dblshared.DispatchPush(r.Context(), h.pool, idn.TenantID(), jobs)
	}
	records.WriteJSON(w, http.StatusCreated, out)
}

func (h *handler) list(w http.ResponseWriter, r *http.Request) {
	idn := requireTenantOrStaff(w, r)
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
	where := "t.tenant_id = $1 AND t.deleted_at IS NULL"
	args := []any{idn.TenantID()}
	idx := 2
	if !isStaff(idn) {
		where += " AND t.user_id = $" + strconv.Itoa(idx) + "::uuid"
		args = append(args, idn.UserID)
		idx++
	}
	if st := strings.TrimSpace(r.URL.Query().Get("status")); st != "" {
		if !validStatuses[st] {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid status filter")
			return
		}
		where += " AND t.status = $" + strconv.Itoa(idx)
		args = append(args, st)
		idx++
	}
	if tp := strings.TrimSpace(r.URL.Query().Get("type")); tp != "" {
		if tp != "complaint" && tp != "maintenance" {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid type filter")
			return
		}
		where += " AND t.type = $" + strconv.Itoa(idx)
		args = append(args, tp)
		idx++
	}
	if q := strings.TrimSpace(r.URL.Query().Get("q")); q != "" {
		if len(q) > 200 {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "q too long")
			return
		}
		pat := "%" + strings.NewReplacer("\\", "\\\\", "%", "\\%", "_", "\\_").Replace(q) + "%"
		where += " AND (t.title ILIKE $" + strconv.Itoa(idx) + " ESCAPE '\\' OR t.body ILIKE $" + strconv.Itoa(idx) + " ESCAPE '\\')"
		args = append(args, pat)
		idx++
	}
	countArgs := append([]any{}, args...)
	listSQL := "SELECT " + ticketCols + " " + ticketJoin + " WHERE " + where +
		" ORDER BY CASE t.priority WHEN 'urgent' THEN 0 WHEN 'high' THEN 1 WHEN 'normal' THEN 2 ELSE 3 END, t.created_at DESC, t.id DESC LIMIT $" + strconv.Itoa(idx) +
		" OFFSET $" + strconv.Itoa(idx+1)
	args = append(args, limit, offset)

	items := []ticketResp{}
	var total int
	err = records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		if err := tx.QueryRow(r.Context(),
			"SELECT COUNT(*) "+ticketJoin+" WHERE "+where, countArgs...).Scan(&total); err != nil {
			return err
		}
		rows, err := tx.Query(r.Context(), listSQL, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			t, err := scanTicket(rows)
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

func (h *handler) loadTicket(tx pgx.Tx, r *http.Request, tenantID, id string, forUpdate bool) (ticketResp, error) {
	q := "SELECT " + ticketCols + " " + ticketJoin + " WHERE t.id = $1::uuid AND t.tenant_id = $2 AND t.deleted_at IS NULL"
	if forUpdate {
		q += " FOR UPDATE OF t"
	}
	return scanTicket(tx.QueryRow(r.Context(), q, id, tenantID))
}

func (h *handler) getOne(w http.ResponseWriter, r *http.Request) {
	idn := requireTenantOrStaff(w, r)
	if idn == nil {
		return
	}
	id := chi.URLParam(r, "id")
	var out ticketResp
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		t, err := h.loadTicket(tx, r, idn.TenantID(), id, false)
		if err != nil {
			return err
		}
		if !isStaff(idn) && t.UserID != idn.UserID {
			return pgx.ErrNoRows
		}
		rows, err := tx.Query(r.Context(), `
			SELECT id::text, COALESCE(author_user_id::text,''), author_role, body, is_internal, created_at
			  FROM dblessing_ticket_replies
			 WHERE tenant_id = $1 AND ticket_id = $2::uuid
			   AND ($3 OR NOT is_internal)
			 ORDER BY created_at, id LIMIT 500`,
			idn.TenantID(), id, isStaff(idn))
		if err != nil {
			return err
		}
		defer rows.Close()
		replies := []replyResp{}
		for rows.Next() {
			var rp replyResp
			var createdAt time.Time
			if err := rows.Scan(&rp.ID, &rp.AuthorID, &rp.AuthorRole, &rp.Body, &rp.IsInternal, &createdAt); err != nil {
				return err
			}
			rp.CreatedAt = createdAt.UTC().Format(time.RFC3339)
			replies = append(replies, rp)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		t.Replies = replies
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

type patchReq struct {
	Status         *string `json:"status"`
	Priority       *string `json:"priority"`
	Category       *string `json:"category"`
	AssignedTo     *string `json:"assigned_to"`
	ResolutionNote *string `json:"resolution_note"`
}

func (h *handler) patch(w http.ResponseWriter, r *http.Request) {
	idn := requireTenantOrStaff(w, r)
	if idn == nil {
		return
	}
	id := chi.URLParam(r, "id")
	var req patchReq
	if !dblshared.DecodeStrict(w, r, &req) {
		return
	}
	staff := isStaff(idn)
	if !staff {
		// Penyewa may only confirm-close their own resolved ticket.
		if req.Priority != nil || req.Category != nil || req.AssignedTo != nil || req.ResolutionNote != nil ||
			req.Status == nil || *req.Status != "closed" {
			dblshared.WriteJSONError(w, http.StatusForbidden, "penyewa hanya bisa menutup tiket yang sudah selesai")
			return
		}
	}
	var out ticketResp
	var notifyOwnerID, notifyStatus string
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		before, err := h.loadTicket(tx, r, idn.TenantID(), id, true)
		if err != nil {
			return err
		}
		if !staff && before.UserID != idn.UserID {
			return pgx.ErrNoRows
		}
		if !staff && before.Status != "resolved" {
			return errValidation("tiket hanya bisa ditutup setelah selesai dikerjakan")
		}
		sets := []string{"updated_at = now()"}
		args := []any{}
		idx := 1
		add := func(col string, v any) {
			sets = append(sets, col+" = $"+strconv.Itoa(idx))
			args = append(args, v)
			idx++
		}
		if req.Status != nil {
			if !validStatuses[*req.Status] {
				return errValidation("invalid status")
			}
			if staff && *req.Status != before.Status && !statusTransitions[before.Status][*req.Status] {
				return errValidation("transisi status tidak diizinkan: " + before.Status + " → " + *req.Status)
			}
			add("status", *req.Status)
			if staff && *req.Status == "resolved" && before.Status != "resolved" {
				sets = append(sets, "resolved_at = now()")
			}
			if staff && before.Status == "resolved" && *req.Status != "resolved" {
				// Reopen clears the resolution stamp.
				sets = append(sets, "resolved_at = NULL")
			}
		}
		if req.Priority != nil {
			if !validPriorities[*req.Priority] {
				return errValidation("invalid priority")
			}
			add("priority", *req.Priority)
		}
		if req.Category != nil {
			add("category", strings.TrimSpace(*req.Category))
		}
		if req.AssignedTo != nil {
			v := strings.TrimSpace(*req.AssignedTo)
			if v == "" {
				add("assigned_to", nil)
			} else {
				if _, err := uuid.Parse(v); err != nil {
					return errValidation("invalid assigned_to")
				}
				var role string
				var active bool
				err := tx.QueryRow(r.Context(),
					`SELECT role, is_active FROM dblessing_users WHERE id = $1::uuid AND tenant_id = $2`,
					v, idn.TenantID()).Scan(&role, &active)
				if errors.Is(err, pgx.ErrNoRows) {
					return errValidation("assigned_to tidak ditemukan")
				}
				if err != nil {
					return err
				}
				if !active || (role != clientctx.RoleOwner && role != clientctx.RoleStaff) {
					return errValidation("assigned_to harus staff aktif")
				}
				add("assigned_to", v)
			}
		}
		if req.ResolutionNote != nil {
			add("resolution_note", strings.TrimSpace(*req.ResolutionNote))
		}
		if len(sets) == 1 {
			return errNoFields
		}
		args = append(args, id, idn.TenantID())
		sql := "UPDATE dblessing_tickets SET " + strings.Join(sets, ", ") +
			" WHERE id = $" + strconv.Itoa(idx) + "::uuid AND tenant_id = $" + strconv.Itoa(idx+1)
		if _, err := tx.Exec(r.Context(), sql, args...); err != nil {
			return err
		}
		after, err := h.loadTicket(tx, r, idn.TenantID(), id, false)
		if err != nil {
			return err
		}
		out = after
		if staff && req.Status != nil && *req.Status != before.Status {
			label := statusLabels[*req.Status]
			if err := dblshared.InsertNotification(r.Context(), tx, idn.TenantID(), before.UserID, "ticket_status",
				"Status komplain diperbarui: "+label,
				fmt.Sprintf("%s — status sekarang: %s", before.Title, label),
				"/penghuni/komplain", "ticket-status:"+id+":"+after.UpdatedAt); err != nil {
				return err
			}
			notifyOwnerID = before.UserID
			notifyStatus = *req.Status
		}
		return dblshared.WriteAudit(r, tx, idn, "ticket.update", "ticket", id, before, after)
	})
	if err != nil {
		writeTicketErr(w, err)
		return
	}
	if notifyOwnerID != "" {
		dblshared.DispatchPush(r.Context(), h.pool, idn.TenantID(), []dblshared.PushJob{{
			UserID: notifyOwnerID, Title: "Status komplain diperbarui",
			Body: "Status komplain Anda berubah. Buka portal untuk detail.",
			URL:  "/penghuni/komplain", Tag: "ticket-status:" + id + ":" + notifyStatus,
		}})
	}
	records.WriteJSON(w, http.StatusOK, out)
}

type replyReq struct {
	Body       string `json:"body"`
	IsInternal *bool  `json:"is_internal"`
}

func (h *handler) reply(w http.ResponseWriter, r *http.Request) {
	idn := requireTenantOrStaff(w, r)
	if idn == nil {
		return
	}
	id := chi.URLParam(r, "id")
	var req replyReq
	if !dblshared.DecodeStrict(w, r, &req) {
		return
	}
	body := strings.TrimSpace(req.Body)
	if body == "" || len(body) > 5000 {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "body required (max 5000 chars)")
		return
	}
	internal := req.IsInternal != nil && *req.IsInternal
	if internal && !isStaff(idn) {
		dblshared.WriteJSONError(w, http.StatusForbidden, "internal notes are staff only")
		return
	}
	var out ticketResp
	var notifyOwnerID, notifyReplyID string
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		before, err := h.loadTicket(tx, r, idn.TenantID(), id, true)
		if err != nil {
			return err
		}
		if !isStaff(idn) && before.UserID != idn.UserID {
			return pgx.ErrNoRows
		}
		if before.Status == "closed" || before.Status == "rejected" {
			return errValidation("tiket sudah ditutup — balasan tidak bisa ditambahkan")
		}
		var replyID string
		if err := tx.QueryRow(r.Context(), `
			INSERT INTO dblessing_ticket_replies (tenant_id, ticket_id, author_user_id, author_role, body, is_internal)
			VALUES ($1,$2::uuid,$3::uuid,$4,$5,$6) RETURNING id::text`,
			idn.TenantID(), id, idn.UserID, idn.Role, body, internal).Scan(&replyID); err != nil {
			return err
		}
		// A public staff reply notifies the ticket owner in their
		// portal inbox (agent reply_complaint does the same). Penyewa
		// self-replies and internal notes never notify.
		if !internal && isStaff(idn) && before.UserID != idn.UserID {
			snippet := body
			if r := []rune(snippet); len(r) > 140 {
				snippet = string(r[:140])
			}
			if _, err := tx.Exec(r.Context(), `
				INSERT INTO dblessing_notifications
				  (tenant_id, user_id, kind, title, body, link, dedupe_key)
				VALUES ($1,$2::uuid,'ticket_reply','Balasan untuk komplain Anda',$3,'/penghuni/komplain',$4)
				ON CONFLICT (tenant_id, user_id, dedupe_key) WHERE dedupe_key <> '' DO NOTHING`,
				idn.TenantID(), before.UserID, snippet, "ticket-reply:"+replyID); err != nil {
				return err
			}
			notifyOwnerID, notifyReplyID = before.UserID, replyID
		}
		// Penyewa reply on a closed/rejected ticket reopens nothing;
		// staff reply on open ticket auto-assigns visibility only.
		after, err := h.loadTicket(tx, r, idn.TenantID(), id, false)
		if err != nil {
			return err
		}
		out = after
		return dblshared.WriteAudit(r, tx, idn, "ticket.reply", "ticket", id, before, map[string]any{"reply_id": replyID, "is_internal": internal})
	})
	if err != nil {
		writeTicketErr(w, err)
		return
	}
	// Post-commit best-effort Web Push to the ticket owner. The
	// lock-screen body is deliberately generic — complaint content
	// (the snippet) belongs inside the portal, not on the lock screen.
	if notifyOwnerID != "" {
		dblshared.DispatchPush(r.Context(), h.pool, idn.TenantID(), []dblshared.PushJob{{
			UserID: notifyOwnerID,
			Title:  "Balasan untuk komplain Anda",
			Body:   "Ada balasan baru untuk komplain Anda. Buka portal untuk membacanya.",
			URL:    "/penghuni/komplain",
			Tag:    "ticket-reply:" + notifyReplyID,
		}})
	}
	records.WriteJSON(w, http.StatusCreated, out)
}

var errNoFields = errors.New("complaints: no fields to update")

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

func writeTicketErr(w http.ResponseWriter, err error) {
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
