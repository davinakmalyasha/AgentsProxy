// Package cameras is D'Blessing's CCTV registry: which cameras
// exist, where, and whether staff verified them recently. This app
// never streams video — footage stays in the vendor DVR/NVR app;
// the registry links tickets to the evidence location ("Lobby Lt.1,
// cek DVR ±21:30") and surfaces offline cameras on the staff home.
//
// Staff-session only, end to end.
package cameras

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
	"github.com/davinakmalyasha/agents-proxy/internal/features/shared/records"
	dblshared "github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/shared"
)

const featureName = "cameras"

func init() { Register() }

// Register registers the cameras feature.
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
	r.Post("/{id}/checks", records.WithValidID(h.check))
	r.Get("/{id}/checks", records.WithValidID(h.listChecks))
}

type handler struct {
	pool *pgxpool.Pool
}

type cameraResp struct {
	ID            string  `json:"id"`
	Label         string  `json:"label"`
	Floor         int     `json:"floor"`
	Position      string  `json:"position"`
	Vendor        string  `json:"vendor"`
	Status        string  `json:"status"`
	Notes         string  `json:"notes"`
	LastCheckedAt *string `json:"last_checked_at"`
	LastCheckedBy string  `json:"last_checked_by"`
	CreatedAt     string  `json:"created_at"`
	UpdatedAt     string  `json:"updated_at"`
}

const cameraCols = `id::text, label, floor, position, vendor, status, notes,
	last_checked_at, last_checked_by, created_at, updated_at`

func scanCamera(row interface{ Scan(dest ...any) error }) (cameraResp, error) {
	var c cameraResp
	var lastChecked *time.Time
	var createdAt, updatedAt time.Time
	err := row.Scan(&c.ID, &c.Label, &c.Floor, &c.Position, &c.Vendor, &c.Status,
		&c.Notes, &lastChecked, &c.LastCheckedBy, &createdAt, &updatedAt)
	if err != nil {
		return c, err
	}
	if lastChecked != nil {
		s := lastChecked.UTC().Format(time.RFC3339)
		c.LastCheckedAt = &s
	}
	c.CreatedAt = createdAt.UTC().Format(time.RFC3339)
	c.UpdatedAt = updatedAt.UTC().Format(time.RFC3339)
	return c, nil
}

var validCameraStatuses = map[string]bool{
	"online": true, "offline": true, "maintenance": true, "unknown": true,
}

type cameraReq struct {
	Label    string `json:"label"`
	Floor    *int   `json:"floor"`
	Position string `json:"position"`
	Vendor   string `json:"vendor"`
	Status   string `json:"status"`
	Notes    string `json:"notes"`
}

func (h *handler) create(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireStaffSession(w, r)
	if idn == nil {
		return
	}
	var req cameraReq
	if !dblshared.DecodeStrict(w, r, &req) {
		return
	}
	label := strings.TrimSpace(req.Label)
	if label == "" || len(label) > 200 {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "label required")
		return
	}
	if req.Floor == nil || *req.Floor < 1 {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "floor must be >= 1")
		return
	}
	status := strings.TrimSpace(req.Status)
	if status == "" {
		status = "unknown"
	}
	if !validCameraStatuses[status] {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid status")
		return
	}
	var out cameraResp
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		c, err := scanCamera(tx.QueryRow(r.Context(), `
			INSERT INTO dblessing_cameras (tenant_id, label, floor, position, vendor, status, notes)
			VALUES ($1,$2,$3,$4,$5,$6,$7) RETURNING `+cameraCols,
			idn.TenantID(), label, *req.Floor, strings.TrimSpace(req.Position),
			strings.TrimSpace(req.Vendor), status, strings.TrimSpace(req.Notes)))
		if err != nil {
			return err
		}
		out = c
		return dblshared.WriteAudit(r, tx, idn, "camera.create", "camera", out.ID, nil, out)
	})
	if err != nil {
		dblshared.WriteJSONError(w, http.StatusInternalServerError, "internal")
		return
	}
	records.WriteJSON(w, http.StatusCreated, out)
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
	where := "tenant_id = $1 AND deleted_at IS NULL"
	args := []any{idn.TenantID()}
	idx := 2
	if st := strings.TrimSpace(r.URL.Query().Get("status")); st != "" {
		if !validCameraStatuses[st] {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid status filter")
			return
		}
		where += " AND status = $" + strconv.Itoa(idx)
		args = append(args, st)
		idx++
	}
	if s := strings.TrimSpace(r.URL.Query().Get("floor")); s != "" {
		floor, err := strconv.Atoi(s)
		if err != nil || floor < 1 {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid floor")
			return
		}
		where += " AND floor = $" + strconv.Itoa(idx)
		args = append(args, floor)
		idx++
	}
	countArgs := append([]any{}, args...)
	listSQL := "SELECT " + cameraCols + " FROM dblessing_cameras WHERE " + where +
		" ORDER BY floor, label, id LIMIT $" + strconv.Itoa(idx) + " OFFSET $" + strconv.Itoa(idx+1)
	args = append(args, limit, offset)

	items := []cameraResp{}
	var total int
	err = records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		if err := tx.QueryRow(r.Context(),
			"SELECT COUNT(*) FROM dblessing_cameras WHERE "+where, countArgs...).Scan(&total); err != nil {
			return err
		}
		rows, err := tx.Query(r.Context(), listSQL, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			c, err := scanCamera(rows)
			if err != nil {
				return err
			}
			items = append(items, c)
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
	var out cameraResp
	err := records.WithTenantRead(r.Context(), h.pool, idn.TenantID(),
		"SELECT "+cameraCols+" FROM dblessing_cameras WHERE id = $1::uuid AND tenant_id = $2 AND deleted_at IS NULL",
		[]any{id, idn.TenantID()},
		func(rows pgx.Rows) error {
			if !rows.Next() {
				if err := rows.Err(); err != nil {
					return err
				}
				return pgx.ErrNoRows
			}
			c, err := scanCamera(rows)
			if err != nil {
				return err
			}
			out = c
			return nil
		})
	if err != nil {
		writeCameraErr(w, err)
		return
	}
	records.WriteJSON(w, http.StatusOK, out)
}

type patchReq struct {
	Label    *string `json:"label"`
	Floor    *int    `json:"floor"`
	Position *string `json:"position"`
	Vendor   *string `json:"vendor"`
	Status   *string `json:"status"`
	Notes    *string `json:"notes"`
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
	var out cameraResp
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		before, err := scanCamera(tx.QueryRow(r.Context(),
			"SELECT "+cameraCols+" FROM dblessing_cameras WHERE id = $1::uuid AND tenant_id = $2 AND deleted_at IS NULL FOR UPDATE",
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
		if req.Label != nil {
			if strings.TrimSpace(*req.Label) == "" || len(*req.Label) > 200 {
				return errValidation("label invalid")
			}
			add("label", strings.TrimSpace(*req.Label))
		}
		if req.Floor != nil {
			if *req.Floor < 1 {
				return errValidation("floor must be >= 1")
			}
			add("floor", *req.Floor)
		}
		if req.Position != nil {
			add("position", strings.TrimSpace(*req.Position))
		}
		if req.Vendor != nil {
			add("vendor", strings.TrimSpace(*req.Vendor))
		}
		if req.Status != nil {
			if !validCameraStatuses[*req.Status] {
				return errValidation("invalid status")
			}
			add("status", *req.Status)
		}
		if req.Notes != nil {
			add("notes", strings.TrimSpace(*req.Notes))
		}
		if len(sets) == 1 {
			return errNoFields
		}
		args = append(args, id, idn.TenantID())
		sql := "UPDATE dblessing_cameras SET " + strings.Join(sets, ", ") +
			" WHERE id = $" + strconv.Itoa(idx) + "::uuid AND tenant_id = $" + strconv.Itoa(idx+1)
		if _, err := tx.Exec(r.Context(), sql, args...); err != nil {
			return err
		}
		after, err := scanCamera(tx.QueryRow(r.Context(),
			"SELECT "+cameraCols+" FROM dblessing_cameras WHERE id = $1::uuid AND tenant_id = $2 AND deleted_at IS NULL",
			id, idn.TenantID()))
		if err != nil {
			return err
		}
		out = after
		return dblshared.WriteAudit(r, tx, idn, "camera.update", "camera", id, before, after)
	})
	if err != nil {
		writeCameraErr(w, err)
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
		before, err := scanCamera(tx.QueryRow(r.Context(),
			"SELECT "+cameraCols+" FROM dblessing_cameras WHERE id = $1::uuid AND tenant_id = $2 AND deleted_at IS NULL FOR UPDATE",
			id, idn.TenantID()))
		if err != nil {
			return err
		}
		tag, err := tx.Exec(r.Context(), `
			UPDATE dblessing_cameras SET deleted_at = now(), deleted_by = $3, updated_at = now()
			 WHERE id = $1::uuid AND tenant_id = $2 AND deleted_at IS NULL`,
			id, idn.TenantID(), idn.UserID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return pgx.ErrNoRows
		}
		return dblshared.WriteAudit(r, tx, idn, "camera.delete", "camera", id, before, map[string]any{"deleted": true})
	})
	if err != nil {
		writeCameraErr(w, err)
		return
	}
	records.WriteJSON(w, http.StatusOK, map[string]string{"id": id, "status": "deleted"})
}

type checkReq struct {
	Status string `json:"status"`
	Note   string `json:"note"`
}

type checkResp struct {
	ID        string      `json:"id"`
	CameraID  string      `json:"camera_id"`
	Status    string      `json:"status"`
	Note      string      `json:"note"`
	CheckedBy string      `json:"checked_by"`
	CreatedAt string      `json:"created_at"`
	Camera    *cameraResp `json:"camera,omitempty"`
}

// check records a health verification AND updates the camera's
// cached status/last-checked fields atomically.
func (h *handler) check(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireStaffSession(w, r)
	if idn == nil {
		return
	}
	id := chi.URLParam(r, "id")
	var req checkReq
	if !dblshared.DecodeStrict(w, r, &req) {
		return
	}
	status := strings.TrimSpace(req.Status)
	if status != "online" && status != "offline" && status != "maintenance" {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "status must be online/offline/maintenance")
		return
	}
	if len(req.Note) > 2000 {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "note too long")
		return
	}
	var out checkResp
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		before, err := scanCamera(tx.QueryRow(r.Context(),
			"SELECT "+cameraCols+" FROM dblessing_cameras WHERE id = $1::uuid AND tenant_id = $2 AND deleted_at IS NULL FOR UPDATE",
			id, idn.TenantID()))
		if err != nil {
			return err
		}
		var checkID string
		var createdAt time.Time
		if err := tx.QueryRow(r.Context(), `
			INSERT INTO dblessing_camera_checks (tenant_id, camera_id, status, note, checked_by)
			VALUES ($1,$2::uuid,$3,$4,$5) RETURNING id::text, created_at`,
			idn.TenantID(), id, status, strings.TrimSpace(req.Note), idn.UserID,
		).Scan(&checkID, &createdAt); err != nil {
			return err
		}
		if _, err := tx.Exec(r.Context(), `
			UPDATE dblessing_cameras
			   SET status = $3, last_checked_at = now(), last_checked_by = $4, updated_at = now()
			 WHERE id = $1::uuid AND tenant_id = $2`,
			id, idn.TenantID(), status, idn.UserID); err != nil {
			return err
		}
		after, err := scanCamera(tx.QueryRow(r.Context(),
			"SELECT "+cameraCols+" FROM dblessing_cameras WHERE id = $1::uuid AND tenant_id = $2 AND deleted_at IS NULL",
			id, idn.TenantID()))
		if err != nil {
			return err
		}
		out = checkResp{
			ID: checkID, CameraID: id, Status: status,
			Note: strings.TrimSpace(req.Note), CheckedBy: idn.UserID,
			CreatedAt: createdAt.UTC().Format(time.RFC3339), Camera: &after,
		}
		return dblshared.WriteAudit(r, tx, idn, "camera.check", "camera", id, before, after)
	})
	if err != nil {
		writeCameraErr(w, err)
		return
	}
	records.WriteJSON(w, http.StatusCreated, out)
}

func (h *handler) listChecks(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireStaffSession(w, r)
	if idn == nil {
		return
	}
	id := chi.URLParam(r, "id")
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
	items := []checkResp{}
	var total int
	err = records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		if err := tx.QueryRow(r.Context(), `
			SELECT COUNT(*) FROM dblessing_camera_checks c
			  JOIN dblessing_cameras cam ON cam.id = c.camera_id AND cam.tenant_id = c.tenant_id
			 WHERE c.tenant_id = $1 AND c.camera_id = $2::uuid AND cam.deleted_at IS NULL`,
			idn.TenantID(), id).Scan(&total); err != nil {
			return err
		}
		rows, err := tx.Query(r.Context(), `
			SELECT c.id::text, c.camera_id::text, c.status, c.note, c.checked_by, c.created_at
			  FROM dblessing_camera_checks c
			  JOIN dblessing_cameras cam ON cam.id = c.camera_id AND cam.tenant_id = c.tenant_id
			 WHERE c.tenant_id = $1 AND c.camera_id = $2::uuid AND cam.deleted_at IS NULL
			 ORDER BY c.created_at DESC, c.id DESC LIMIT $3 OFFSET $4`,
			idn.TenantID(), id, limit, offset)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var c checkResp
			var createdAt time.Time
			if err := rows.Scan(&c.ID, &c.CameraID, &c.Status, &c.Note, &c.CheckedBy, &createdAt); err != nil {
				return err
			}
			c.CreatedAt = createdAt.UTC().Format(time.RFC3339)
			items = append(items, c)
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

var errNoFields = errors.New("cameras: no fields to update")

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

func writeCameraErr(w http.ResponseWriter, err error) {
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
