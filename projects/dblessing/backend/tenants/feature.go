// Package tenants owns occupancy: leases (the money-relevant
// contract between a penyewa and a room) and tenant profiles
// (emergency contact / KTP reference per penyewa account).
//
// Lease rules enforced here AND by the schema:
//   - one ACTIVE lease per room and per penyewa (partial uniques),
//   - rent + deposit snapshotted at signing (later price edits
//     never rewrite a lease),
//   - room status mirrors lease state (vacant ↔ occupied) inside
//     the same transaction,
//   - ending a lease optionally records the deposit refund as a
//     ledger movement.
package tenants

import (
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

const featureName = "tenants"

func init() { Register() }

// Register registers the tenants feature.
func Register() {
	features.RegisterProject("dblessing", "property", features.Feature{
		Name:          featureName,
		VerticalSlugs: []string{"property"},
		Routes:        routes,
	})
}

func routes(r chi.Router, deps features.BuilderDeps) {
	h := &handler{pool: deps.Pool, auth: deps.Auth}
	r.Post("/leases", h.createLease)
	r.Get("/leases", h.listLeases)
	r.Get("/leases/{id}", records.WithValidID(h.getLease))
	r.Patch("/leases/{id}", records.WithValidID(h.patchLease))
	r.Get("/directory", h.directory)
	r.Get("/leases/mine", h.myLease)
	r.Get("/profiles/{userId}", h.getProfile)
	r.Patch("/profiles/{userId}", h.patchProfile)
}

type handler struct {
	pool *pgxpool.Pool
	auth *authapi.Auth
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

/* ------------------------------- leases ------------------------------- */

type leaseResp struct {
	ID             string  `json:"id"`
	UserID         string  `json:"user_id"`
	Email          string  `json:"email"`
	FullName       string  `json:"full_name"`
	RoomID         string  `json:"room_id"`
	RoomTypeID     string  `json:"room_type_id"`
	RoomTypeName   string  `json:"room_type_name"`
	RoomLabel      string  `json:"room_label"`
	StartDate      string  `json:"start_date"`
	EndDate        *string `json:"end_date"`
	MonthlyRentIDR int64   `json:"monthly_rent_idr"`
	DepositIDR     int64   `json:"deposit_idr"`
	Status         string  `json:"status"`
	EndReason      string  `json:"end_reason"`
	CreatedAt      string  `json:"created_at"`
	UpdatedAt      string  `json:"updated_at"`
}

const leaseCols = `l.id::text, l.user_id::text, u.email, u.full_name,
	l.room_id::text, r.room_type_id::text, rt.name,
	('Lt.' || r.floor::text || ' · ' || r.room_number) AS room_label,
	l.start_date::text, l.end_date::text, l.monthly_rent_idr, l.deposit_idr,
	l.status, l.end_reason, l.created_at, l.updated_at`

const leaseJoin = `FROM dblessing_leases l
	JOIN dblessing_users u ON u.id = l.user_id AND u.tenant_id = l.tenant_id
	JOIN dblessing_rooms r ON r.id = l.room_id AND r.tenant_id = l.tenant_id
	JOIN dblessing_room_types rt ON rt.id = r.room_type_id AND rt.tenant_id = l.tenant_id`

func scanLease(row interface{ Scan(dest ...any) error }) (leaseResp, error) {
	var l leaseResp
	var createdAt, updatedAt time.Time
	err := row.Scan(&l.ID, &l.UserID, &l.Email, &l.FullName, &l.RoomID,
		&l.RoomTypeID, &l.RoomTypeName, &l.RoomLabel, &l.StartDate, &l.EndDate,
		&l.MonthlyRentIDR, &l.DepositIDR, &l.Status, &l.EndReason, &createdAt, &updatedAt)
	if err != nil {
		return l, err
	}
	l.CreatedAt = createdAt.UTC().Format(time.RFC3339)
	l.UpdatedAt = updatedAt.UTC().Format(time.RFC3339)
	return l, nil
}

type createLeaseReq struct {
	UserID         string  `json:"user_id"`
	RoomID         string  `json:"room_id"`
	StartDate      string  `json:"start_date"`
	EndDate        string  `json:"end_date"`
	MonthlyRentIDR *int64  `json:"monthly_rent_idr"`
	DepositIDR     *int64  `json:"deposit_idr"`
	MFACode        *string `json:"mfa_code"`
}

func (h *handler) createLease(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireStaffSession(w, r)
	if idn == nil {
		return
	}
	var req createLeaseReq
	if !dblshared.DecodeStrict(w, r, &req) {
		return
	}
	if _, err := uuid.Parse(strings.TrimSpace(req.UserID)); err != nil {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid user_id")
		return
	}
	if _, err := uuid.Parse(strings.TrimSpace(req.RoomID)); err != nil {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid room_id")
		return
	}
	start, err := time.Parse("2006-01-02", strings.TrimSpace(req.StartDate))
	if err != nil {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "start_date must be YYYY-MM-DD")
		return
	}
	var end *string
	if strings.TrimSpace(req.EndDate) != "" {
		endDate, err := time.Parse("2006-01-02", strings.TrimSpace(req.EndDate))
		if err != nil || endDate.Before(start) {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "end_date must be YYYY-MM-DD on/after start_date")
			return
		}
		v := strings.TrimSpace(req.EndDate)
		end = &v
	}
	if req.MonthlyRentIDR != nil && *req.MonthlyRentIDR < 0 {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "monthly_rent_idr must be >= 0")
		return
	}
	if req.DepositIDR != nil && *req.DepositIDR < 0 {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "deposit_idr must be >= 0")
		return
	}
	// Lease creation commits rent+deposit money terms: step-up
	// (recent session, MFA code when enrolled), mirroring voids.
	{
		code := ""
		if req.MFACode != nil {
			code = *req.MFACode
		}
		if !dblshared.RequireStepUp(h.auth, w, r, idn, code) {
			return
		}
	}

	var out leaseResp
	err = records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		// Penyewa must exist, be active, and actually be a penyewa.
		var role string
		var active bool
		err := tx.QueryRow(r.Context(), `
			SELECT role, is_active FROM dblessing_users
			 WHERE id = $1::uuid AND tenant_id = $2 FOR UPDATE`,
			req.UserID, idn.TenantID()).Scan(&role, &active)
		if errors.Is(err, pgx.ErrNoRows) {
			return errUserNotFound
		}
		if err != nil {
			return err
		}
		if role != "penyewa" || !active {
			return errUserNotPenyewa
		}
		// Room must exist, be vacant, and belong to an active type.
		var roomStatus, typeStatus string
		var typePrice int64
		err = tx.QueryRow(r.Context(), `
			SELECT r.status, rt.status, rt.base_price_idr
			  FROM dblessing_rooms r
			  JOIN dblessing_room_types rt ON rt.id = r.room_type_id AND rt.tenant_id = r.tenant_id
			 WHERE r.id = $1::uuid AND r.tenant_id = $2 AND r.deleted_at IS NULL FOR UPDATE OF r`,
			req.RoomID, idn.TenantID()).Scan(&roomStatus, &typeStatus, &typePrice)
		if errors.Is(err, pgx.ErrNoRows) {
			return errRoomNotFound
		}
		if err != nil {
			return err
		}
		if typeStatus != "active" {
			return errValidation("tipe kamar tidak aktif")
		}
		if roomStatus != "vacant" {
			return errRoomNotVacant
		}
		rent := typePrice
		if req.MonthlyRentIDR != nil {
			rent = *req.MonthlyRentIDR
		}
		deposit := int64(0)
		if req.DepositIDR != nil {
			deposit = *req.DepositIDR
		}
		var leaseID string
		if err := tx.QueryRow(r.Context(), `
			INSERT INTO dblessing_leases
			  (tenant_id, user_id, room_id, start_date, end_date, monthly_rent_idr, deposit_idr, status)
			VALUES ($1,$2::uuid,$3::uuid,$4::date,$5::date,$6,$7,'active')
			RETURNING id::text`,
			idn.TenantID(), req.UserID, req.RoomID, start.Format("2006-01-02"), end, rent, deposit,
		).Scan(&leaseID); err != nil {
			return err
		}
		if _, err := tx.Exec(r.Context(), `
			UPDATE dblessing_rooms SET status = 'occupied', updated_at = now()
			 WHERE id = $1::uuid AND tenant_id = $2`, req.RoomID, idn.TenantID()); err != nil {
			return err
		}
		// Profile row exists from lease day one (emergency contact
		// filled later by staff).
		if _, err := tx.Exec(r.Context(), `
			INSERT INTO dblessing_tenant_profiles (tenant_id, user_id) VALUES ($1,$2::uuid)
			ON CONFLICT (tenant_id, user_id) DO NOTHING`,
			idn.TenantID(), req.UserID); err != nil {
			return err
		}
		if deposit > 0 {
			if _, err := tx.Exec(r.Context(), `
				INSERT INTO dblessing_deposit_movements
				  (tenant_id, lease_id, user_id, kind, amount_idr, note, recorded_by)
				VALUES ($1,$2::uuid,$3::uuid,'collected',$4,'Deposit awal sewa',$5)`,
				idn.TenantID(), leaseID, req.UserID, deposit, idn.UserID); err != nil {
				return err
			}
		}
		l, err := scanLease(tx.QueryRow(r.Context(),
			"SELECT "+leaseCols+" "+leaseJoin+" WHERE l.id = $1::uuid AND l.tenant_id = $2",
			leaseID, idn.TenantID()))
		if err != nil {
			return err
		}
		out = l
		return dblshared.WriteAudit(r, tx, idn, "lease.create", "lease", leaseID, nil, out)
	})
	if err != nil {
		var pgErr *pgconn.PgError
		switch {
		case errors.Is(err, errUserNotFound):
			dblshared.WriteJSONError(w, http.StatusBadRequest, "user_id not found")
		case errors.Is(err, errUserNotPenyewa):
			dblshared.WriteJSONError(w, http.StatusBadRequest, "user bukan penghuni aktif")
		case errors.Is(err, errRoomNotFound):
			dblshared.WriteJSONError(w, http.StatusBadRequest, "room_id not found")
		case errors.Is(err, errRoomNotVacant):
			dblshared.WriteJSONError(w, http.StatusConflict, "kamar tidak kosong")
		case errors.As(err, &pgErr) && pgErr.Code == "23505":
			dblshared.WriteJSONError(w, http.StatusConflict, "penghuni atau kamar sudah punya sewa aktif")
		default:
			if msg := validationMsg(err); msg != "" {
				dblshared.WriteJSONError(w, http.StatusBadRequest, msg)
				return
			}
			dblshared.WriteJSONError(w, http.StatusInternalServerError, "internal")
		}
		return
	}
	records.WriteJSON(w, http.StatusCreated, out)
}

func (h *handler) listLeases(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireStaffSession(w, r)
	if idn == nil {
		return
	}
	limit, offset, ok := parseLimitOffset(w, r)
	if !ok {
		return
	}
	where := "l.tenant_id = $1"
	args := []any{idn.TenantID()}
	idx := 2
	if st := strings.TrimSpace(r.URL.Query().Get("status")); st != "" {
		if st != "active" && st != "ended" && st != "terminated" {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid status filter")
			return
		}
		where += " AND l.status = $" + strconv.Itoa(idx)
		args = append(args, st)
		idx++
	}
	if s := strings.TrimSpace(r.URL.Query().Get("user_id")); s != "" {
		if _, err := uuid.Parse(s); err != nil {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid user_id")
			return
		}
		where += " AND l.user_id = $" + strconv.Itoa(idx) + "::uuid"
		args = append(args, s)
		idx++
	}
	if s := strings.TrimSpace(r.URL.Query().Get("room_id")); s != "" {
		if _, err := uuid.Parse(s); err != nil {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid room_id")
			return
		}
		where += " AND l.room_id = $" + strconv.Itoa(idx) + "::uuid"
		args = append(args, s)
		idx++
	}
	if q := strings.TrimSpace(r.URL.Query().Get("q")); q != "" {
		if len(q) > 200 {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "q too long")
			return
		}
		pat := "%" + strings.NewReplacer("\\", "\\\\", "%", "\\%", "_", "\\_").Replace(q) + "%"
		where += " AND (u.email ILIKE $" + strconv.Itoa(idx) + " ESCAPE '\\' OR u.full_name ILIKE $" + strconv.Itoa(idx) + " ESCAPE '\\' OR r.room_number ILIKE $" + strconv.Itoa(idx) + " ESCAPE '\\')"
		args = append(args, pat)
		idx++
	}
	countArgs := append([]any{}, args...)
	listSQL := "SELECT " + leaseCols + " " + leaseJoin + " WHERE " + where +
		" ORDER BY l.status = 'active' DESC, l.start_date DESC, l.id DESC LIMIT $" + strconv.Itoa(idx) +
		" OFFSET $" + strconv.Itoa(idx+1)
	args = append(args, limit, offset)

	items := []leaseResp{}
	var total int
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		if err := tx.QueryRow(r.Context(),
			"SELECT COUNT(*) "+leaseJoin+" WHERE "+where, countArgs...).Scan(&total); err != nil {
			return err
		}
		rows, err := tx.Query(r.Context(), listSQL, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			l, err := scanLease(rows)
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

func (h *handler) getLease(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireIdentity(w, r)
	if idn == nil {
		return
	}
	// Role gate before any DB read: a 403 must not depend on
	// whether the lease exists in this tenant (existence oracle).
	if idn.Role != clientctx.RoleOwner && idn.Role != clientctx.RoleStaff && idn.Role != "penyewa" {
		dblshared.WriteJSONError(w, http.StatusForbidden, "forbidden for this role")
		return
	}
	id := chi.URLParam(r, "id")
	var out leaseResp
	err := records.WithTenantRead(r.Context(), h.pool, idn.TenantID(),
		"SELECT "+leaseCols+" "+leaseJoin+" WHERE l.id = $1::uuid AND l.tenant_id = $2",
		[]any{id, idn.TenantID()},
		func(rows pgx.Rows) error {
			if !rows.Next() {
				if err := rows.Err(); err != nil {
					return err
				}
				return pgx.ErrNoRows
			}
			l, err := scanLease(rows)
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
	// Penyewa may read only their own lease.
	if idn.Role == "penyewa" && out.UserID != idn.UserID {
		dblshared.WriteJSONError(w, http.StatusNotFound, "not found")
		return
	}
	records.WriteJSON(w, http.StatusOK, out)
}

type patchLeaseReq struct {
	Status           *string `json:"status"`
	EndDate          *string `json:"end_date"`
	EndReason        *string `json:"end_reason"`
	DepositRefundIDR *int64  `json:"deposit_refund_idr"`
	MFACode          *string `json:"mfa_code"`
}

func (h *handler) patchLease(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireStaffSession(w, r)
	if idn == nil {
		return
	}
	id := chi.URLParam(r, "id")
	var req patchLeaseReq
	if !dblshared.DecodeStrict(w, r, &req) {
		return
	}
	if req.Status != nil && *req.Status != "ended" && *req.Status != "terminated" && *req.Status != "active" {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid status (use ended/terminated to close a lease)")
		return
	}
	if req.DepositRefundIDR != nil && *req.DepositRefundIDR < 0 {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "deposit_refund_idr must be >= 0")
		return
	}
	// A deposit refund is money OUT the door: it may only ride a
	// closing patch (status ended/terminated) - anywhere else it
	// would be silently dropped by the TX below - and only an
	// owner may execute it (pegawai tier is for recording, like
	// payment void / invoice generate).
	if req.DepositRefundIDR != nil && *req.DepositRefundIDR > 0 {
		closingNow := req.Status != nil && (*req.Status == "ended" || *req.Status == "terminated")
		if !closingNow {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "deposit_refund_idr hanya boleh saat menutup sewa (status ended/terminated)")
			return
		}
		if idn.Role != clientctx.RoleOwner {
			dblshared.WriteJSONError(w, http.StatusForbidden, "pengembalian deposit hanya owner")
			return
		}
	}
	if req.EndDate != nil && strings.TrimSpace(*req.EndDate) != "" {
		if _, err := time.Parse("2006-01-02", strings.TrimSpace(*req.EndDate)); err != nil {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "end_date must be YYYY-MM-DD")
			return
		}
	}
	// Closing a lease (and any deposit refund) is a money-closing
	// mutation: step-up, mirroring payment void.
	closingReq := req.Status != nil && (*req.Status == "ended" || *req.Status == "terminated")
	if closingReq || (req.DepositRefundIDR != nil && *req.DepositRefundIDR > 0) {
		code := ""
		if req.MFACode != nil {
			code = *req.MFACode
		}
		if !dblshared.RequireStepUp(h.auth, w, r, idn, code) {
			return
		}
	}

	var out leaseResp
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		before, err := scanLease(tx.QueryRow(r.Context(),
			"SELECT "+leaseCols+" "+leaseJoin+" WHERE l.id = $1::uuid AND l.tenant_id = $2 FOR UPDATE OF l",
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
		closing := req.Status != nil && (*req.Status == "ended" || *req.Status == "terminated")
		if closing && before.Status != "active" {
			return errConflict("sewa sudah ditutup")
		}
		if req.Status != nil {
			if *req.Status == "active" && before.Status != "active" {
				return errConflict("sewa yang sudah ditutup tidak bisa diaktifkan lagi")
			}
			add("status", *req.Status)
		}
		if req.EndDate != nil {
			trimmed := strings.TrimSpace(*req.EndDate)
			if trimmed == "" {
				// Explicit empty clears the end date (NULL) instead
				// of sending "" to a date cast (was a 500).
				add("end_date", nil)
			} else {
				endParsed, _ := time.Parse("2006-01-02", trimmed)
				startParsed, _ := time.Parse("2006-01-02", before.StartDate)
				if endParsed.Before(startParsed) {
					return errValidation("end_date tidak boleh sebelum tanggal mulai sewa")
				}
				add("end_date", trimmed)
			}
		}
		if req.EndReason != nil {
			add("end_reason", strings.TrimSpace(*req.EndReason))
		}
		if len(sets) == 1 {
			return errNoFields
		}
		args = append(args, id, idn.TenantID())
		sql := "UPDATE dblessing_leases SET " + strings.Join(sets, ", ") +
			" WHERE id = $" + strconv.Itoa(idx) + "::uuid AND tenant_id = $" + strconv.Itoa(idx+1)
		if _, err := tx.Exec(r.Context(), sql, args...); err != nil {
			return err
		}
		if closing {
			if _, err := tx.Exec(r.Context(), `
				UPDATE dblessing_rooms SET status = 'vacant', updated_at = now()
				 WHERE id = $1::uuid AND tenant_id = $2 AND status = 'occupied'`,
				before.RoomID, idn.TenantID()); err != nil {
				return err
			}
			if req.DepositRefundIDR != nil && *req.DepositRefundIDR > 0 {
				// Refund is capped at the computed deposit balance
				// (collected - applied - refunded - forfeited):
				// books cannot refund money never collected.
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
					idn.TenantID(), before.ID).Scan(&balance); err != nil {
					return err
				}
				if *req.DepositRefundIDR > balance {
					return errValidation("deposit_refund_idr melebihi saldo deposit")
				}
				if _, err := tx.Exec(r.Context(), `
					INSERT INTO dblessing_deposit_movements
					  (tenant_id, lease_id, user_id, kind, amount_idr, note, recorded_by)
					VALUES ($1,$2::uuid,$3::uuid,'refunded',$4,'Pengembalian deposit saat tutup sewa',$5)`,
					idn.TenantID(), before.ID, before.UserID, *req.DepositRefundIDR, idn.UserID); err != nil {
					return err
				}
			}
		}
		after, err := scanLease(tx.QueryRow(r.Context(),
			"SELECT "+leaseCols+" "+leaseJoin+" WHERE l.id = $1::uuid AND l.tenant_id = $2",
			id, idn.TenantID()))
		if err != nil {
			return err
		}
		out = after
		return dblshared.WriteAudit(r, tx, idn, "lease.update", "lease", id, before, after)
	})
	if err != nil {
		if msg := conflictMsg(err); msg != "" {
			dblshared.WriteJSONError(w, http.StatusConflict, msg)
			return
		}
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

/* ------------------------------ directory ------------------------------ */

type directoryItem struct {
	UserID         string  `json:"user_id"`
	Email          string  `json:"email"`
	FullName       string  `json:"full_name"`
	Phone          string  `json:"phone"`
	IsActive       bool    `json:"is_active"`
	LeaseID        *string `json:"lease_id"`
	RoomLabel      *string `json:"room_label"`
	MonthlyRentIDR *int64  `json:"monthly_rent_idr"`
}

func (h *handler) directory(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireStaffSession(w, r)
	if idn == nil {
		return
	}
	limit, offset, ok := parseLimitOffset(w, r)
	if !ok {
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	where := "u.tenant_id = $1 AND u.role = 'penyewa'"
	args := []any{idn.TenantID()}
	idx := 2
	if q != "" {
		if len(q) > 200 {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "q too long")
			return
		}
		pat := "%" + strings.NewReplacer("\\", "\\\\", "%", "\\%", "_", "\\_").Replace(q) + "%"
		where += " AND (u.email ILIKE $" + strconv.Itoa(idx) + " ESCAPE '\\' OR u.full_name ILIKE $" + strconv.Itoa(idx) + " ESCAPE '\\')"
		args = append(args, pat)
		idx++
	}
	countArgs := append([]any{}, args...)
	listSQL := `SELECT u.id::text, u.email, u.full_name, COALESCE(u.phone,''), u.is_active,
		l.id::text, ('Lt.' || r.floor::text || ' · ' || r.room_number), l.monthly_rent_idr
		FROM dblessing_users u
		LEFT JOIN dblessing_leases l ON l.user_id = u.id AND l.tenant_id = u.tenant_id AND l.status = 'active'
		LEFT JOIN dblessing_rooms r ON r.id = l.room_id AND r.tenant_id = l.tenant_id
		WHERE ` + where + ` ORDER BY u.full_name, u.email, u.id LIMIT $` + strconv.Itoa(idx) + ` OFFSET $` + strconv.Itoa(idx+1)
	args = append(args, limit, offset)

	items := []directoryItem{}
	var total int
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		if err := tx.QueryRow(r.Context(),
			"SELECT COUNT(*) FROM dblessing_users u WHERE "+where, countArgs...).Scan(&total); err != nil {
			return err
		}
		rows, err := tx.Query(r.Context(), listSQL, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var it directoryItem
			if err := rows.Scan(&it.UserID, &it.Email, &it.FullName, &it.Phone, &it.IsActive,
				&it.LeaseID, &it.RoomLabel, &it.MonthlyRentIDR); err != nil {
				return err
			}
			items = append(items, it)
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

/* ------------------------------ profiles ------------------------------ */

type profileResp struct {
	UserID         string `json:"user_id"`
	Email          string `json:"email"`
	FullName       string `json:"full_name"`
	EmergencyName  string `json:"emergency_name"`
	EmergencyPhone string `json:"emergency_phone"`
	KTPLast4       string `json:"ktp_last4"`
	OriginAddress  string `json:"origin_address"`
	Notes          string `json:"notes"`
	UpdatedAt      string `json:"updated_at"`
}

// Profile reads mask the KTP number to its last 4 digits: staff need
// to recognize/confirm the document, full numbers stay in the DB
// only and never leave the API.
const profileSelect = `u.id::text, u.email, u.full_name,
	COALESCE(p.emergency_name,''), COALESCE(p.emergency_phone,''),
	COALESCE(p.ktp_number,''),
	COALESCE(p.origin_address,''), COALESCE(p.notes,''), p.updated_at`

func scanProfile(row interface{ Scan(dest ...any) error }) (profileResp, error) {
	var pr profileResp
	var ktp string
	var updatedAt *time.Time
	err := row.Scan(&pr.UserID, &pr.Email, &pr.FullName, &pr.EmergencyName,
		&pr.EmergencyPhone, &ktp, &pr.OriginAddress, &pr.Notes, &updatedAt)
	if err != nil {
		return pr, err
	}
	if len(ktp) >= 4 {
		pr.KTPLast4 = ktp[len(ktp)-4:]
	} else if ktp != "" {
		pr.KTPLast4 = "••••"
	}
	if updatedAt != nil {
		pr.UpdatedAt = updatedAt.UTC().Format(time.RFC3339)
	}
	return pr, nil
}

func (h *handler) getProfile(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireStaffSession(w, r)
	if idn == nil {
		return
	}
	userID := chi.URLParam(r, "userId")
	if _, err := uuid.Parse(userID); err != nil {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid user id")
		return
	}
	q := `SELECT ` + profileSelect + `
		FROM dblessing_users u
		LEFT JOIN dblessing_tenant_profiles p ON p.user_id = u.id AND p.tenant_id = u.tenant_id
		WHERE u.id = $1::uuid AND u.tenant_id = $2 AND u.role = 'penyewa'`
	var out profileResp
	err := records.WithTenantRead(r.Context(), h.pool, idn.TenantID(), q,
		[]any{userID, idn.TenantID()},
		func(rows pgx.Rows) error {
			if !rows.Next() {
				if err := rows.Err(); err != nil {
					return err
				}
				return pgx.ErrNoRows
			}
			pr, err := scanProfile(rows)
			if err != nil {
				return err
			}
			out = pr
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

type patchProfileReq struct {
	EmergencyName  *string `json:"emergency_name"`
	EmergencyPhone *string `json:"emergency_phone"`
	KTPNumber      *string `json:"ktp_number"`
	OriginAddress  *string `json:"origin_address"`
	Notes          *string `json:"notes"`
}

func (h *handler) patchProfile(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireStaffSession(w, r)
	if idn == nil {
		return
	}
	userID := chi.URLParam(r, "userId")
	if _, err := uuid.Parse(userID); err != nil {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid user id")
		return
	}
	var req patchProfileReq
	if !dblshared.DecodeStrict(w, r, &req) {
		return
	}
	for _, f := range []struct {
		v   *string
		max int
	}{{req.EmergencyName, 200}, {req.EmergencyPhone, 32}, {req.KTPNumber, 64}, {req.OriginAddress, 500}, {req.Notes, 2000}} {
		if f.v != nil && len(*f.v) > f.max {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "field too long")
			return
		}
	}
	var out profileResp
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		var role string
		err := tx.QueryRow(r.Context(),
			`SELECT role FROM dblessing_users WHERE id = $1::uuid AND tenant_id = $2 FOR UPDATE`,
			userID, idn.TenantID()).Scan(&role)
		if errors.Is(err, pgx.ErrNoRows) {
			return pgx.ErrNoRows
		}
		if err != nil {
			return err
		}
		if role != "penyewa" {
			return pgx.ErrNoRows
		}
		if _, err := tx.Exec(r.Context(), `
			INSERT INTO dblessing_tenant_profiles (tenant_id, user_id) VALUES ($1,$2::uuid)
			ON CONFLICT (tenant_id, user_id) DO NOTHING`,
			idn.TenantID(), userID); err != nil {
			return err
		}
		before, err := scanProfile(tx.QueryRow(r.Context(),
			"SELECT "+profileSelect+` FROM dblessing_users u
			  JOIN dblessing_tenant_profiles p ON p.user_id = u.id AND p.tenant_id = u.tenant_id
			 WHERE u.id = $1::uuid AND u.tenant_id = $2 FOR UPDATE OF p`,
			userID, idn.TenantID()))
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
		if req.EmergencyName != nil {
			add("emergency_name", strings.TrimSpace(*req.EmergencyName))
		}
		if req.EmergencyPhone != nil {
			add("emergency_phone", strings.TrimSpace(*req.EmergencyPhone))
		}
		if req.KTPNumber != nil {
			add("ktp_number", strings.TrimSpace(*req.KTPNumber))
		}
		if req.OriginAddress != nil {
			add("origin_address", strings.TrimSpace(*req.OriginAddress))
		}
		if req.Notes != nil {
			add("notes", strings.TrimSpace(*req.Notes))
		}
		if len(sets) == 1 {
			return errNoFields
		}
		args = append(args, userID, idn.TenantID())
		sql := "UPDATE dblessing_tenant_profiles SET " + strings.Join(sets, ", ") +
			" WHERE user_id = $" + strconv.Itoa(idx) + "::uuid AND tenant_id = $" + strconv.Itoa(idx+1)
		if _, err := tx.Exec(r.Context(), sql, args...); err != nil {
			return err
		}
		after, err := scanProfile(tx.QueryRow(r.Context(),
			"SELECT "+profileSelect+` FROM dblessing_users u
			  JOIN dblessing_tenant_profiles p ON p.user_id = u.id AND p.tenant_id = u.tenant_id
			 WHERE u.id = $1::uuid AND u.tenant_id = $2`,
			userID, idn.TenantID()))
		if err != nil {
			return err
		}
		out = after
		return dblshared.WriteAudit(r, tx, idn, "tenant_profile.update", "user", userID, before, after)
	})
	if err != nil {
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

var (
	errNoFields       = errors.New("tenants: no fields to update")
	errUserNotFound   = errors.New("user not found")
	errUserNotPenyewa = errors.New("user is not an active penyewa")
	errRoomNotFound   = errors.New("room not found")
	errRoomNotVacant  = errors.New("room not vacant")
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

// conflictError marks state conflicts (already closed) mapped to
// 409 rather than 400.
type conflictError struct{ msg string }

func (e *conflictError) Error() string { return e.msg }
func errConflict(msg string) error     { return &conflictError{msg: msg} }
func conflictMsg(err error) string {
	var ce *conflictError
	if errors.As(err, &ce) {
		return ce.msg
	}
	return ""
}

// myLease returns the caller's active lease (penyewa portal).
// A 200 with lease=null is a normal state (no active lease), not
// an error — the portal renders the empty state honestly.
func (h *handler) myLease(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireIdentity(w, r)
	if idn == nil {
		return
	}
	if idn.Role != "penyewa" {
		dblshared.WriteJSONError(w, http.StatusForbidden, "penyewa session required")
		return
	}
	var out *leaseResp
	err := records.WithTenantRead(r.Context(), h.pool, idn.TenantID(),
		"SELECT "+leaseCols+" "+leaseJoin+" WHERE l.tenant_id = $1 AND l.user_id = $2::uuid AND l.status = 'active'",
		[]any{idn.TenantID(), idn.UserID},
		func(rows pgx.Rows) error {
			if !rows.Next() {
				if err := rows.Err(); err != nil {
					return err
				}
				return pgx.ErrNoRows
			}
			l, err := scanLease(rows)
			if err != nil {
				return err
			}
			out = &l
			return nil
		})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		dblshared.WriteJSONError(w, http.StatusInternalServerError, "internal")
		return
	}
	records.WriteJSON(w, http.StatusOK, map[string]any{"lease": out})
}
