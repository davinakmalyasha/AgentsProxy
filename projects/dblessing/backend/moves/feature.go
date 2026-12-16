// Package moves owns room-change requests: a penyewa asks to move,
// staff approve executes the change atomically — old lease ends the
// day before the new one starts, deposit balance carries over as
// ledger movements (never cash in code), room statuses flip, and
// the new lease snapshots the target type's current price.
package moves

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

	"github.com/davinakmalyasha/agents-proxy/internal/authapi"
	"github.com/davinakmalyasha/agents-proxy/internal/features"
	"github.com/davinakmalyasha/agents-proxy/internal/features/clientctx"
	"github.com/davinakmalyasha/agents-proxy/internal/features/shared/records"
	dblauth "github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/auth"
	dblshared "github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/shared"
)

const featureName = "moves"

var wib *time.Location

func init() {
	loc, err := time.LoadLocation("Asia/Jakarta")
	if err != nil {
		loc = time.FixedZone("WIB", 7*3600)
	}
	wib = loc
}

func todayWIB() time.Time {
	now := time.Now().In(wib)
	return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
}

func init() { Register() }

// Register registers the moves feature.
func Register() {
	features.RegisterProject("dblessing", "property", features.Feature{
		Name:          featureName,
		VerticalSlugs: []string{"property"},
		Routes:        routes,
	})
}

func routes(r chi.Router, deps features.BuilderDeps) {
	h := &handler{pool: deps.Pool, auth: deps.Auth}
	r.Post("/", h.create)
	r.Get("/", h.list)
	r.Get("/vacant-units", h.vacantUnits)
	r.Post("/{id}/approve", records.WithValidID(h.approve))
	r.Post("/{id}/reject", records.WithValidID(h.reject))
	r.Post("/{id}/cancel", records.WithValidID(h.cancel))
}

type handler struct {
	pool *pgxpool.Pool
	auth *authapi.Auth
}

type moveResp struct {
	ID               string  `json:"id"`
	UserID           string  `json:"user_id"`
	Email            string  `json:"email"`
	FromLeaseID      string  `json:"from_lease_id"`
	FromLabel        string  `json:"from_label"`
	ToRoomID         string  `json:"to_room_id"`
	ToLabel          string  `json:"to_label"`
	RequestedStart   string  `json:"requested_start"`
	PriceDiffIDR     int64   `json:"price_diff_idr"`
	Status           string  `json:"status"`
	Reason           string  `json:"reason"`
	DecisionNote     string  `json:"decision_note"`
	ResultingLeaseID *string `json:"resulting_lease_id"`
	CreatedAt        string  `json:"created_at"`
	UpdatedAt        string  `json:"updated_at"`
}

const moveCols = `m.id::text, m.user_id::text, u.email, m.from_lease_id::text,
	('Lt.' || fr.floor::text || ' · ' || fr.room_number) AS from_label,
	m.to_room_id::text,
	('Lt.' || tr.floor::text || ' · ' || tr.room_number) AS to_label,
	m.requested_start::text, m.price_diff_idr, m.status, m.reason, m.decision_note,
	m.resulting_lease_id::text, m.created_at, m.updated_at`

const moveJoin = `FROM dblessing_moves m
	JOIN dblessing_users u ON u.id = m.user_id AND u.tenant_id = m.tenant_id
	JOIN dblessing_rooms fr ON fr.id = m.from_room_id AND fr.tenant_id = m.tenant_id
	JOIN dblessing_rooms tr ON tr.id = m.to_room_id AND tr.tenant_id = m.tenant_id`

func scanMove(row interface{ Scan(dest ...any) error }) (moveResp, error) {
	var m moveResp
	var createdAt, updatedAt time.Time
	err := row.Scan(&m.ID, &m.UserID, &m.Email, &m.FromLeaseID, &m.FromLabel,
		&m.ToRoomID, &m.ToLabel, &m.RequestedStart, &m.PriceDiffIDR, &m.Status,
		&m.Reason, &m.DecisionNote, &m.ResultingLeaseID, &createdAt, &updatedAt)
	if err != nil {
		return m, err
	}
	m.CreatedAt = createdAt.UTC().Format(time.RFC3339)
	m.UpdatedAt = updatedAt.UTC().Format(time.RFC3339)
	return m, nil
}

type createReq struct {
	ToRoomID       string `json:"to_room_id"`
	RequestedStart string `json:"requested_start"`
	Reason         string `json:"reason"`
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
	if _, err := uuid.Parse(strings.TrimSpace(req.ToRoomID)); err != nil {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid to_room_id")
		return
	}
	start, err := time.Parse("2006-01-02", strings.TrimSpace(req.RequestedStart))
	if err != nil {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "requested_start must be YYYY-MM-DD")
		return
	}
	if len(req.Reason) > 2000 {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "reason too long")
		return
	}

	var out moveResp
	err = records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		var leaseID, roomID string
		var rent int64
		var leaseStart time.Time
		err := tx.QueryRow(r.Context(), `
			SELECT id::text, room_id::text, monthly_rent_idr, start_date
			  FROM dblessing_leases
			 WHERE tenant_id = $1 AND user_id = $2::uuid AND status = 'active' FOR UPDATE`,
			idn.TenantID(), idn.UserID).Scan(&leaseID, &roomID, &rent, &leaseStart)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNoActiveLease
		}
		if err != nil {
			return err
		}
		if !start.After(leaseStart) {
			return errValidation("requested_start harus setelah tanggal mulai sewa saat ini")
		}
		if start.Before(todayWIB()) {
			return errValidation("requested_start tidak boleh di masa lalu")
		}
		var openExists bool
		if err := tx.QueryRow(r.Context(), `
			SELECT EXISTS(SELECT 1 FROM dblessing_moves
			 WHERE tenant_id = $1 AND from_lease_id = $2::uuid AND status = 'requested')`,
			idn.TenantID(), leaseID).Scan(&openExists); err != nil {
			return err
		}
		if openExists {
			return errMoveAlreadyOpen
		}
		var roomStatus, typeStatus string
		var typePrice int64
		err = tx.QueryRow(r.Context(), `
			SELECT r.status, rt.status, rt.base_price_idr
			  FROM dblessing_rooms r
			  JOIN dblessing_room_types rt ON rt.id = r.room_type_id AND rt.tenant_id = r.tenant_id
			 WHERE r.id = $1::uuid AND r.tenant_id = $2 AND r.deleted_at IS NULL FOR UPDATE OF r`,
			req.ToRoomID, idn.TenantID()).Scan(&roomStatus, &typeStatus, &typePrice)
		if errors.Is(err, pgx.ErrNoRows) {
			return errValidation("to_room_id not found")
		}
		if err != nil {
			return err
		}
		if typeStatus != "active" {
			return errValidation("tipe kamar tujuan tidak aktif")
		}
		if strings.TrimSpace(req.ToRoomID) == roomID {
			return errValidation("kamar tujuan sama dengan kamar saat ini")
		}
		if roomStatus != "vacant" {
			return errRoomNotVacant
		}
		diff := typePrice - rent
		var moveID string
		if err := tx.QueryRow(r.Context(), `
			INSERT INTO dblessing_moves
			  (tenant_id, user_id, from_lease_id, from_room_id, to_room_id, requested_start, price_diff_idr, reason)
			VALUES ($1,$2::uuid,$3::uuid,$4::uuid,$5::uuid,$6::date,$7,$8)
			RETURNING id::text`,
			idn.TenantID(), idn.UserID, leaseID, roomID, req.ToRoomID,
			start.Format("2006-01-02"), diff, strings.TrimSpace(req.Reason),
		).Scan(&moveID); err != nil {
			return err
		}
		m, err := scanMove(tx.QueryRow(r.Context(),
			"SELECT "+moveCols+" "+moveJoin+" WHERE m.id = $1::uuid AND m.tenant_id = $2",
			moveID, idn.TenantID()))
		if err != nil {
			return err
		}
		out = m
		return dblshared.WriteAudit(r, tx, idn, "move.request", "move", moveID, nil, out)
	})
	if err != nil {
		writeMoveErr(w, err)
		return
	}
	records.WriteJSON(w, http.StatusCreated, out)
}

func (h *handler) list(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireIdentity(w, r)
	if idn == nil {
		return
	}
	if idn.Role != clientctx.RoleOwner && idn.Role != clientctx.RoleStaff && idn.Role != dblauth.RolePenyewa {
		dblshared.WriteJSONError(w, http.StatusForbidden, "forbidden for this role")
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
	where := "m.tenant_id = $1"
	args := []any{idn.TenantID()}
	idx := 2
	if idn.Role == dblauth.RolePenyewa {
		where += " AND m.user_id = $" + strconv.Itoa(idx) + "::uuid"
		args = append(args, idn.UserID)
		idx++
	}
	if st := strings.TrimSpace(r.URL.Query().Get("status")); st != "" {
		switch st {
		case "requested", "approved", "rejected", "executed", "cancelled":
			where += " AND m.status = $" + strconv.Itoa(idx)
			args = append(args, st)
			idx++
		default:
			dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid status filter")
			return
		}
	}
	countArgs := append([]any{}, args...)
	listSQL := "SELECT " + moveCols + " " + moveJoin + " WHERE " + where +
		" ORDER BY m.status = 'requested' DESC, m.created_at DESC, m.id DESC LIMIT $" + strconv.Itoa(idx) +
		" OFFSET $" + strconv.Itoa(idx+1)
	args = append(args, limit, offset)

	items := []moveResp{}
	var total int
	err = records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		if err := tx.QueryRow(r.Context(),
			"SELECT COUNT(*) "+moveJoin+" WHERE "+where, countArgs...).Scan(&total); err != nil {
			return err
		}
		rows, err := tx.Query(r.Context(), listSQL, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			m, err := scanMove(rows)
			if err != nil {
				return err
			}
			items = append(items, m)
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

// approve executes the move atomically. Lock order: move -> leases ->
// rooms (consistent with tenants/payments invoice-first habits; no
// other handler locks these in a conflicting order).
func (h *handler) approve(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireStaffSession(w, r)
	if idn == nil {
		return
	}
	// Executing a move signs a new lease at a new rent and moves
	// the deposit balance: same step-up discipline as lease
	// creation (recent password/MFA session + code when enrolled).
	var approveReq struct {
		MFACode *string `json:"mfa_code"`
	}
	if r.ContentLength > 0 && !dblshared.DecodeStrict(w, r, &approveReq) {
		return
	}
	code := ""
	if approveReq.MFACode != nil {
		code = *approveReq.MFACode
	}
	if !dblshared.RequireStepUp(h.auth, w, r, idn, code) {
		return
	}
	id := chi.URLParam(r, "id")
	var out moveResp
	var notifyUID, notifyTitle, notifyTag string
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		before, err := scanMove(tx.QueryRow(r.Context(),
			"SELECT "+moveCols+" "+moveJoin+" WHERE m.id = $1::uuid AND m.tenant_id = $2 FOR UPDATE OF m",
			id, idn.TenantID()))
		if err != nil {
			return err
		}
		if before.Status != "requested" {
			return errMoveNotRequested
		}
		// Lock from-lease and target room (in that order).
		var fromStatus string
		var fromStart time.Time
		if err := tx.QueryRow(r.Context(), `
			SELECT status, start_date FROM dblessing_leases
			 WHERE id = $1::uuid AND tenant_id = $2 FOR UPDATE`,
			before.FromLeaseID, idn.TenantID()).Scan(&fromStatus, &fromStart); err != nil {
			return err
		}
		if fromStatus != "active" {
			return errValidation("sewa asal sudah tidak aktif")
		}
		reqStart, err := time.Parse("2006-01-02", before.RequestedStart)
		if err != nil {
			return err
		}
		if !reqStart.After(fromStart) {
			return errValidation("tanggal pindah harus setelah sewa saat ini dimulai")
		}
		if reqStart.Before(todayWIB()) {
			return errValidation("tanggal mulai pindah sudah lewat — minta penghuni mengajukan tanggal baru")
		}
		var toStatus, typeStatus string
		var typePrice int64
		if err := tx.QueryRow(r.Context(), `
			SELECT r.status, rt.status, rt.base_price_idr
			  FROM dblessing_rooms r
			  JOIN dblessing_room_types rt ON rt.id = r.room_type_id AND rt.tenant_id = r.tenant_id
			 WHERE r.id = $1::uuid AND r.tenant_id = $2 FOR UPDATE OF r`,
			before.ToRoomID, idn.TenantID()).Scan(&toStatus, &typeStatus, &typePrice); err != nil {
			return err
		}
		if typeStatus != "active" {
			return errValidation("tipe kamar tujuan tidak aktif")
		}
		if toStatus != "vacant" {
			return errRoomNotVacant
		}
		// Deposit balance on the old lease.
		var balance int64
		if err := tx.QueryRow(r.Context(), `
			SELECT COALESCE(SUM(CASE kind
				WHEN 'collected' THEN amount_idr
				WHEN 'applied' THEN -amount_idr
				WHEN 'refunded' THEN -amount_idr
				WHEN 'forfeited' THEN -amount_idr
				ELSE 0 END), 0)
			  FROM dblessing_deposit_movements
			 WHERE tenant_id = $1 AND lease_id = $2::uuid`,
			idn.TenantID(), before.FromLeaseID).Scan(&balance); err != nil {
			return err
		}
		if balance < 0 {
			balance = 0
		}
		oldEnd := reqStart.AddDate(0, 0, -1).Format("2006-01-02")
		if _, err := tx.Exec(r.Context(), `
			UPDATE dblessing_leases
			   SET status = 'ended', end_date = $3::date, end_reason = 'Pindah kamar', updated_at = now()
			 WHERE id = $1::uuid AND tenant_id = $2`,
			before.FromLeaseID, idn.TenantID(), oldEnd); err != nil {
			return err
		}
		var newLeaseID string
		if err := tx.QueryRow(r.Context(), `
			INSERT INTO dblessing_leases
			  (tenant_id, user_id, room_id, start_date, monthly_rent_idr, deposit_idr, status)
			VALUES ($1,$2::uuid,$3::uuid,$4::date,$5,$6,'active')
			RETURNING id::text`,
			idn.TenantID(), before.UserID, before.ToRoomID,
			reqStart.Format("2006-01-02"), typePrice, balance,
		).Scan(&newLeaseID); err != nil {
			return err
		}
		if balance > 0 {
			if _, err := tx.Exec(r.Context(), `
				INSERT INTO dblessing_deposit_movements
				  (tenant_id, lease_id, user_id, kind, amount_idr, note, recorded_by)
				VALUES ($1,$2::uuid,$3::uuid,'applied',$4,'Deposit dipindahkan ke sewa baru',$5)`,
				idn.TenantID(), before.FromLeaseID, before.UserID, balance, idn.UserID); err != nil {
				return err
			}
			if _, err := tx.Exec(r.Context(), `
				INSERT INTO dblessing_deposit_movements
				  (tenant_id, lease_id, user_id, kind, amount_idr, note, recorded_by)
				VALUES ($1,$2::uuid,$3::uuid,'collected',$4,'Deposit bawaan pindah kamar',$5)`,
				idn.TenantID(), newLeaseID, before.UserID, balance, idn.UserID); err != nil {
				return err
			}
		}
		// From-room id is not in moveResp; resolve from the join row
		// via the lease's room.
		var fromRoomID string
		if err := tx.QueryRow(r.Context(), `
			SELECT room_id::text FROM dblessing_leases WHERE id = $1::uuid AND tenant_id = $2`,
			before.FromLeaseID, idn.TenantID()).Scan(&fromRoomID); err != nil {
			return err
		}
		if _, err := tx.Exec(r.Context(), `
			UPDATE dblessing_rooms SET status = 'vacant', updated_at = now()
			 WHERE id = $1::uuid AND tenant_id = $2`, fromRoomID, idn.TenantID()); err != nil {
			return err
		}
		if _, err := tx.Exec(r.Context(), `
			UPDATE dblessing_rooms SET status = 'occupied', updated_at = now()
			 WHERE id = $1::uuid AND tenant_id = $2`, before.ToRoomID, idn.TenantID()); err != nil {
			return err
		}
		if _, err := tx.Exec(r.Context(), `
			UPDATE dblessing_moves
			   SET status = 'executed', resulting_lease_id = $3::uuid, decided_by = $4, decided_at = now(), updated_at = now()
			 WHERE id = $1::uuid AND tenant_id = $2`,
			id, idn.TenantID(), newLeaseID, idn.UserID); err != nil {
			return err
		}
		after, err := scanMove(tx.QueryRow(r.Context(),
			"SELECT "+moveCols+" "+moveJoin+" WHERE m.id = $1::uuid AND m.tenant_id = $2",
			id, idn.TenantID()))
		if err != nil {
			return err
		}
		out = after
		notifyUID = before.UserID
		notifyTitle = "Permintaan pindah disetujui"
		notifyTag = "move:" + id + ":executed"
		if err := dblshared.InsertNotification(r.Context(), tx, idn.TenantID(), notifyUID, "move",
			notifyTitle,
			fmt.Sprintf("Pindah ke %s mulai %s sudah disetujui. Sewa baru aktif pada tanggal tersebut.", after.ToLabel, after.RequestedStart),
			"/penghuni/kamar", notifyTag); err != nil {
			return err
		}
		return dblshared.WriteAudit(r, tx, idn, "move.execute", "move", id, before, after)
	})
	if err != nil {
		writeMoveErr(w, err)
		return
	}
	if notifyUID != "" {
		dblshared.DispatchPush(r.Context(), h.pool, idn.TenantID(), []dblshared.PushJob{{
			UserID: notifyUID, Title: notifyTitle,
			Body: "Permintaan pindah Anda telah diproses. Buka portal untuk detail.",
			URL:  "/penghuni/kamar", Tag: notifyTag,
		}})
	}
	records.WriteJSON(w, http.StatusOK, out)
}

type decisionReq struct {
	Reason string `json:"reason"`
}

func (h *handler) reject(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireStaffSession(w, r)
	if idn == nil {
		return
	}
	id := chi.URLParam(r, "id")
	var req decisionReq
	if !dblshared.DecodeStrict(w, r, &req) {
		return
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" || len(reason) > 1000 {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "reason required (max 1000 chars)")
		return
	}
	out, job, err := h.decideMove(r, idn.TenantID(), id, idn, "rejected", reason)
	if err != nil {
		writeMoveErr(w, err)
		return
	}
	if job != nil {
		dblshared.DispatchPush(r.Context(), h.pool, idn.TenantID(), []dblshared.PushJob{*job})
	}
	records.WriteJSON(w, http.StatusOK, out)
}

func (h *handler) cancel(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireIdentity(w, r)
	if idn == nil {
		return
	}
	id := chi.URLParam(r, "id")
	var out moveResp
	var notifyUID, notifyTag string
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		before, err := scanMove(tx.QueryRow(r.Context(),
			"SELECT "+moveCols+" "+moveJoin+" WHERE m.id = $1::uuid AND m.tenant_id = $2 FOR UPDATE OF m",
			id, idn.TenantID()))
		if err != nil {
			return err
		}
		isStaff := idn.Role == clientctx.RoleOwner || idn.Role == clientctx.RoleStaff
		if before.UserID != idn.UserID && !isStaff {
			return pgx.ErrNoRows
		}
		if before.Status != "requested" {
			return errMoveNotRequested
		}
		if _, err := tx.Exec(r.Context(), `
			UPDATE dblessing_moves SET status = 'cancelled', decided_by = $3, decided_at = now(), updated_at = now()
			 WHERE id = $1::uuid AND tenant_id = $2`, id, idn.TenantID(), idn.UserID); err != nil {
			return err
		}
		after, err := scanMove(tx.QueryRow(r.Context(),
			"SELECT "+moveCols+" "+moveJoin+" WHERE m.id = $1::uuid AND m.tenant_id = $2",
			id, idn.TenantID()))
		if err != nil {
			return err
		}
		out = after
		if isStaff && idn.UserID != before.UserID {
			notifyUID = before.UserID
			notifyTag = "move:" + id + ":cancelled"
			if err := dblshared.InsertNotification(r.Context(), tx, idn.TenantID(), notifyUID, "move",
				"Permintaan pindah dibatalkan",
				fmt.Sprintf("Permintaan pindah ke %s dibatalkan oleh pengelola.", after.ToLabel),
				"/penghuni/kamar", notifyTag); err != nil {
				return err
			}
		}
		return dblshared.WriteAudit(r, tx, idn, "move.cancel", "move", id, before, after)
	})
	if err != nil {
		writeMoveErr(w, err)
		return
	}
	if notifyUID != "" {
		dblshared.DispatchPush(r.Context(), h.pool, idn.TenantID(), []dblshared.PushJob{{
			UserID: notifyUID, Title: "Permintaan pindah dibatalkan",
			Body: "Permintaan pindah Anda telah diproses. Buka portal untuk detail.",
			URL:  "/penghuni/kamar", Tag: notifyTag,
		}})
	}
	records.WriteJSON(w, http.StatusOK, out)
}

// decideMove applies a staff decision (reject) under the move row lock.
func (h *handler) decideMove(r *http.Request, tenantID, id string, idn *clientctx.Identity, status, reason string) (moveResp, *dblshared.PushJob, error) {
	var out moveResp
	var job *dblshared.PushJob
	err := records.WithTenantTx(r.Context(), h.pool, tenantID, func(tx pgx.Tx) error {
		before, err := scanMove(tx.QueryRow(r.Context(),
			"SELECT "+moveCols+" "+moveJoin+" WHERE m.id = $1::uuid AND m.tenant_id = $2 FOR UPDATE OF m",
			id, tenantID))
		if err != nil {
			return err
		}
		if before.Status != "requested" {
			return errMoveNotRequested
		}
		if _, err := tx.Exec(r.Context(), `
			UPDATE dblessing_moves
			   SET status = $3, decision_note = $4, decided_by = $5, decided_at = now(), updated_at = now()
			 WHERE id = $1::uuid AND tenant_id = $2`,
			id, tenantID, status, reason, idn.UserID); err != nil {
			return err
		}
		after, err := scanMove(tx.QueryRow(r.Context(),
			"SELECT "+moveCols+" "+moveJoin+" WHERE m.id = $1::uuid AND m.tenant_id = $2",
			id, tenantID))
		if err != nil {
			return err
		}
		out = after
		title := "Permintaan pindah ditolak"
		tag := "move:" + id + ":rejected"
		if err := dblshared.InsertNotification(r.Context(), tx, tenantID, before.UserID, "move",
			title,
			fmt.Sprintf("Permintaan pindah ke %s ditolak. Alasan: %s", after.ToLabel, reason),
			"/penghuni/kamar", tag); err != nil {
			return err
		}
		job = &dblshared.PushJob{
			UserID: before.UserID, Title: title,
			Body: "Permintaan pindah Anda telah diproses. Buka portal untuk detail.",
			URL:  "/penghuni/kamar", Tag: tag,
		}
		return dblshared.WriteAudit(r, tx, idn, "move.reject", "move", id, before, after)
	})
	return out, job, err
}

var (
	errNoActiveLease    = errors.New("no active lease")
	errRoomNotVacant    = errors.New("room not vacant")
	errMoveNotRequested = errors.New("move is not in requested status")
	errMoveAlreadyOpen  = errors.New("move already open for lease")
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

func writeMoveErr(w http.ResponseWriter, err error) {
	if msg := validationMsg(err); msg != "" {
		dblshared.WriteJSONError(w, http.StatusBadRequest, msg)
		return
	}
	switch {
	case errors.Is(err, errNoActiveLease):
		dblshared.WriteJSONError(w, http.StatusConflict, "tidak ada sewa aktif")
	case errors.Is(err, errRoomNotVacant):
		dblshared.WriteJSONError(w, http.StatusConflict, "kamar tujuan tidak kosong")
	case errors.Is(err, errMoveNotRequested):
		dblshared.WriteJSONError(w, http.StatusConflict, "permintaan pindah sudah diproses")
	case errors.Is(err, errMoveAlreadyOpen):
		dblshared.WriteJSONError(w, http.StatusConflict, "masih ada permintaan pindah yang terbuka untuk sewa ini")
	case errors.Is(err, pgx.ErrNoRows):
		dblshared.WriteJSONError(w, http.StatusNotFound, "not found")
	default:
		dblshared.WriteJSONError(w, http.StatusInternalServerError, "internal")
	}
}

// vacantUnits lists move targets for a penyewa session: vacant
// units with type + current price. Deliberately a minimal
// projection (no staff fields); the rooms feature itself stays
// staff/client-only.
func (h *handler) vacantUnits(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireIdentity(w, r)
	if idn == nil {
		return
	}
	if idn.Role != dblauth.RolePenyewa {
		dblshared.WriteJSONError(w, http.StatusForbidden, "penyewa session required")
		return
	}
	type vacantUnit struct {
		ID           string `json:"id"`
		RoomLabel    string `json:"room_label"`
		TypeName     string `json:"type_name"`
		BasePriceIDR int64  `json:"base_price_idr"`
		Floor        int    `json:"floor"`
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
	where := `r.tenant_id = $1 AND r.status = 'vacant' AND r.deleted_at IS NULL
	   AND rt.status = 'active' AND rt.deleted_at IS NULL`
	items := []vacantUnit{}
	var total int
	err = records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		if err := tx.QueryRow(r.Context(), `
			SELECT COUNT(*) FROM dblessing_rooms r
			  JOIN dblessing_room_types rt ON rt.id = r.room_type_id AND rt.tenant_id = r.tenant_id
			 WHERE `+where, idn.TenantID()).Scan(&total); err != nil {
			return err
		}
		rows, err := tx.Query(r.Context(), `
			SELECT r.id::text, ('Lt.' || r.floor::text || ' · ' || r.room_number),
			       rt.name, rt.base_price_idr, r.floor
			  FROM dblessing_rooms r
			  JOIN dblessing_room_types rt ON rt.id = r.room_type_id AND rt.tenant_id = r.tenant_id
			 WHERE `+where+`
			 ORDER BY r.floor, r.room_number, r.id LIMIT $2 OFFSET $3`,
			idn.TenantID(), limit, offset)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var u vacantUnit
			if err := rows.Scan(&u.ID, &u.RoomLabel, &u.TypeName, &u.BasePriceIDR, &u.Floor); err != nil {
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
