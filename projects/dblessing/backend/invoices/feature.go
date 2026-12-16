// Package invoices owns monthly billing for D'Blessing leases.
//
// Generation is bulk and idempotent: one POST creates the period's
// invoices for every overlapping active lease, SKIPPING periods that
// already have a live invoice (partial unique index), and reports
// generated/skipped honestly. Rent is pro-rated by day when a lease
// starts or ends mid-period. Invoices are immutable once issued
// (void + regenerate is the correction path; paid invoices cannot
// be voided).
//
// Payment status is DERIVED (unpaid/partial/paid) from paid_idr vs
// total_idr at read time — only the payments feature mutates paid.
package invoices

import (
	"errors"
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
	dblshared "github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/shared"
)

const featureName = "invoices"

func init() { Register() }

// Register registers the invoices feature.
func Register() {
	features.RegisterProject("dblessing", "property", features.Feature{
		Name:          featureName,
		VerticalSlugs: []string{"property"},
		Routes:        routes,
	})
}

func routes(r chi.Router, deps features.BuilderDeps) {
	h := &handler{pool: deps.Pool, auth: deps.Auth}
	r.Post("/generate", h.generate)
	r.Get("/payment-instructions", h.paymentInstructions)
	r.Get("/summary", h.summary)
	r.Get("/", h.list)
	r.Get("/{id}", records.WithValidID(h.getOne))
	r.Get("/{id}/pdf", records.WithValidID(h.invoicePDF))
	r.Patch("/{id}", records.WithValidID(h.patch))
}

type handler struct {
	pool *pgxpool.Pool
	auth *authapi.Auth
}

type invoiceResp struct {
	ID            string        `json:"id"`
	LeaseID       string        `json:"lease_id"`
	UserID        string        `json:"user_id"`
	Email         string        `json:"email"`
	FullName      string        `json:"full_name"`
	RoomLabel     string        `json:"room_label"`
	PeriodStart   string        `json:"period_start"`
	PeriodEnd     string        `json:"period_end"`
	DueDate       string        `json:"due_date"`
	TotalIDR      int64         `json:"total_idr"`
	PaidIDR       int64         `json:"paid_idr"`
	RemainingIDR  int64         `json:"remaining_idr"`
	PaymentStatus string        `json:"payment_status"`
	Status        string        `json:"status"`
	VoidReason    string        `json:"void_reason"`
	Items         []invoiceItem `json:"items,omitempty"`
	CreatedAt     string        `json:"created_at"`
	UpdatedAt     string        `json:"updated_at"`
}

type invoiceItem struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	Label     string `json:"label"`
	AmountIDR int64  `json:"amount_idr"`
}

const invoiceCols = `i.id::text, i.lease_id::text, i.user_id::text, u.email, u.full_name,
	i.room_label, i.period_start::text, i.period_end::text, i.due_date::text,
	i.total_idr, i.paid_idr,
	CASE WHEN i.status = 'void' THEN 'void'
	     WHEN i.paid_idr >= i.total_idr AND i.total_idr > 0 THEN 'paid'
	     WHEN i.paid_idr > 0 THEN 'partial'
	     ELSE 'unpaid' END AS payment_status,
	i.status, i.void_reason, i.created_at, i.updated_at`

const invoiceJoin = `FROM dblessing_invoices i
	JOIN dblessing_users u ON u.id = i.user_id AND u.tenant_id = i.tenant_id`

func scanInvoice(row interface{ Scan(dest ...any) error }) (invoiceResp, error) {
	var inv invoiceResp
	var createdAt, updatedAt time.Time
	err := row.Scan(&inv.ID, &inv.LeaseID, &inv.UserID, &inv.Email, &inv.FullName,
		&inv.RoomLabel, &inv.PeriodStart, &inv.PeriodEnd, &inv.DueDate,
		&inv.TotalIDR, &inv.PaidIDR, &inv.PaymentStatus, &inv.Status,
		&inv.VoidReason, &createdAt, &updatedAt)
	if err != nil {
		return inv, err
	}
	inv.RemainingIDR = inv.TotalIDR - inv.PaidIDR
	if inv.RemainingIDR < 0 {
		inv.RemainingIDR = 0
	}
	inv.CreatedAt = createdAt.UTC().Format(time.RFC3339)
	inv.UpdatedAt = updatedAt.UTC().Format(time.RFC3339)
	return inv, nil
}

func (h *handler) requireRead(w http.ResponseWriter, r *http.Request) *clientctx.Identity {
	idn := dblshared.RequireIdentity(w, r)
	if idn == nil {
		return nil
	}
	switch idn.Role {
	case clientctx.RoleOwner, clientctx.RoleStaff, "penyewa":
		return idn
	default:
		dblshared.WriteJSONError(w, http.StatusForbidden, "forbidden for this role")
		return nil
	}
}

type generateReq struct {
	PeriodStart       string  `json:"period_start"`
	PeriodEnd         string  `json:"period_end"`
	DueDateOffsetDays *int    `json:"due_date_offset_days"`
	MFACode           *string `json:"mfa_code"`
}

// generate creates one invoice per overlapping active lease for the
// period. Owner session + step-up: bulk money creation.
func (h *handler) generate(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireStaffOwner(w, r)
	if idn == nil {
		return
	}
	var req generateReq
	if !dblshared.DecodeStrict(w, r, &req) {
		return
	}
	periodStart, err := time.Parse("2006-01-02", strings.TrimSpace(req.PeriodStart))
	if err != nil {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "period_start must be YYYY-MM-DD")
		return
	}
	periodEnd, err := time.Parse("2006-01-02", strings.TrimSpace(req.PeriodEnd))
	if err != nil || periodEnd.Before(periodStart) {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "period_end must be YYYY-MM-DD on/after period_start")
		return
	}
	offset := 0
	if req.DueDateOffsetDays != nil {
		if *req.DueDateOffsetDays < 0 || *req.DueDateOffsetDays > 28 {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "due_date_offset_days must be 0..28")
			return
		}
		offset = *req.DueDateOffsetDays
	}
	// Step-up needs the platform Auth; routes() stores it via deps.
	if !dblshared.RequireStepUp(h.auth, w, r, idn, strPtr(req.MFACode)) {
		return
	}
	dueDate := periodStart.AddDate(0, 0, offset)
	periodDays := int(periodEnd.Sub(periodStart).Hours()/24) + 1
	// Monthly generation only: the pro-rata formula divides by the
	// period length, so an absurd range yields nonsense amounts.
	// Mirrors the agent tool cap (maxGeneratePeriodDays).
	if periodDays > 62 {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "period too long (max 62 days)")
		return
	}

	type leaseRow struct {
		leaseID, userID, label string
		start, end             time.Time
		hasEnd                 bool
		rent                   int64
	}
	var leases []leaseRow
	generated, skipped := 0, 0
	var generatedIDs []string
	err = records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		// Reset inside the closure: a deadlock retry re-runs it.
		generated, skipped = 0, 0
		generatedIDs = nil
		leases = nil
		rows, err := tx.Query(r.Context(), `
			SELECT l.id::text, l.user_id::text, l.start_date, l.end_date, l.monthly_rent_idr,
			       ('Lt.' || r.floor::text || ' · ' || r.room_number)
			  FROM dblessing_leases l
			  JOIN dblessing_rooms r ON r.id = l.room_id AND r.tenant_id = l.tenant_id
			 WHERE l.tenant_id = $1 AND l.status = 'active'
			   AND l.start_date <= $3::date AND (l.end_date IS NULL OR l.end_date >= $2::date)
			 ORDER BY l.id`, idn.TenantID(), periodStart.Format("2006-01-02"), periodEnd.Format("2006-01-02"))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var lr leaseRow
			var endPtr *time.Time
			if err := rows.Scan(&lr.leaseID, &lr.userID, &lr.start, &endPtr, &lr.rent, &lr.label); err != nil {
				return err
			}
			if endPtr != nil {
				lr.end = *endPtr
				lr.hasEnd = true
			}
			leases = append(leases, lr)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, lr := range leases {
			overlapStart := lr.start
			if periodStart.After(overlapStart) {
				overlapStart = periodStart
			}
			overlapEnd := periodEnd
			if lr.hasEnd && lr.end.Before(overlapEnd) {
				overlapEnd = lr.end
			}
			days := int(overlapEnd.Sub(overlapStart).Hours()/24) + 1
			if days <= 0 || lr.rent <= 0 {
				// Rp0-rent leases would insert a 0-amount rent item
				// and trip the amount<>'0 CHECK, aborting the whole
				// batch — skip them explicitly instead.
				skipped++
				continue
			}
			// Pro-rata with half-up rounding in integer rupiah.
			amount := (lr.rent*int64(days)*2 + int64(periodDays)) / (2 * int64(periodDays))
			label := lr.label
			var invID string
			err := tx.QueryRow(r.Context(), `
				INSERT INTO dblessing_invoices
				  (tenant_id, lease_id, user_id, room_label, period_start, period_end, due_date, total_idr, generated_by)
				VALUES ($1,$2::uuid,$3::uuid,$4,$5::date,$6::date,$7::date,$8,$9)
				ON CONFLICT (tenant_id, lease_id, period_start) WHERE status = 'issued' DO NOTHING
				RETURNING id::text`,
				idn.TenantID(), lr.leaseID, lr.userID, label,
				periodStart.Format("2006-01-02"), periodEnd.Format("2006-01-02"),
				dueDate.Format("2006-01-02"), amount, idn.UserID).Scan(&invID)
			if errors.Is(err, pgx.ErrNoRows) {
				skipped++
				continue
			}
			if err != nil {
				return err
			}
			if _, err := tx.Exec(r.Context(), `
				INSERT INTO dblessing_invoice_items (tenant_id, invoice_id, kind, label, amount_idr)
				VALUES ($1,$2::uuid,'rent',$3,$4)`,
				idn.TenantID(), invID, "Sewa "+label, amount); err != nil {
				return err
			}
			generated++
			generatedIDs = append(generatedIDs, invID)
		}
		return dblshared.WriteAudit(r, tx, idn, "invoice.generate", "invoice_batch", periodStart.Format("2006-01-02"),
			nil, map[string]any{"generated": generated, "skipped": skipped, "ids": generatedIDs})
	})
	if err != nil {
		dblshared.WriteJSONError(w, http.StatusInternalServerError, "internal")
		return
	}
	records.WriteJSON(w, http.StatusOK, map[string]any{
		"generated": generated, "skipped": skipped, "invoice_ids": generatedIDs,
	})
}

func strPtr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func (h *handler) list(w http.ResponseWriter, r *http.Request) {
	idn := h.requireRead(w, r)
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
	where := "i.tenant_id = $1"
	args := []any{idn.TenantID()}
	idx := 2
	// Penyewa sees only own invoices, forced.
	if idn.Role == "penyewa" {
		where += " AND i.user_id = $" + strconv.Itoa(idx) + "::uuid"
		args = append(args, idn.UserID)
		idx++
	}
	if s := strings.TrimSpace(r.URL.Query().Get("user_id")); s != "" && idn.Role != "penyewa" {
		if _, err := uuid.Parse(s); err != nil {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid user_id")
			return
		}
		where += " AND i.user_id = $" + strconv.Itoa(idx) + "::uuid"
		args = append(args, s)
		idx++
	}
	if s := strings.TrimSpace(r.URL.Query().Get("lease_id")); s != "" && idn.Role != "penyewa" {
		if _, err := uuid.Parse(s); err != nil {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid lease_id")
			return
		}
		where += " AND i.lease_id = $" + strconv.Itoa(idx) + "::uuid"
		args = append(args, s)
		idx++
	}
	if st := strings.TrimSpace(r.URL.Query().Get("status")); st != "" {
		switch st {
		case "void":
			where += " AND i.status = 'void'"
		case "issued":
			where += " AND i.status = 'issued'"
		case "paid":
			where += " AND i.status = 'issued' AND i.total_idr > 0 AND i.paid_idr >= i.total_idr"
		case "partial":
			where += " AND i.status = 'issued' AND i.paid_idr > 0 AND i.paid_idr < i.total_idr"
		case "unpaid":
			where += " AND i.status = 'issued' AND i.paid_idr = 0"
		case "overdue":
			where += " AND i.status = 'issued' AND i.paid_idr < i.total_idr AND i.due_date < CURRENT_DATE"
		default:
			dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid status filter")
			return
		}
	}
	if q := strings.TrimSpace(r.URL.Query().Get("q")); q != "" && idn.Role != "penyewa" {
		if len(q) > 200 {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "q too long")
			return
		}
		pat := "%" + strings.NewReplacer("\\", "\\\\", "%", "\\%", "_", "\\_").Replace(q) + "%"
		where += " AND (u.email ILIKE $" + strconv.Itoa(idx) + " ESCAPE '\\' OR u.full_name ILIKE $" + strconv.Itoa(idx) + " ESCAPE '\\' OR i.room_label ILIKE $" + strconv.Itoa(idx) + " ESCAPE '\\')"
		args = append(args, pat)
		idx++
	}
	countArgs := append([]any{}, args...)
	listSQL := "SELECT " + invoiceCols + " " + invoiceJoin + " WHERE " + where +
		" ORDER BY i.due_date ASC, i.created_at DESC, i.id DESC LIMIT $" + strconv.Itoa(idx) +
		" OFFSET $" + strconv.Itoa(idx+1)
	args = append(args, limit, offset)

	items := []invoiceResp{}
	var total int
	err = records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		if err := tx.QueryRow(r.Context(),
			"SELECT COUNT(*) "+invoiceJoin+" WHERE "+where, countArgs...).Scan(&total); err != nil {
			return err
		}
		rows, err := tx.Query(r.Context(), listSQL, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			inv, err := scanInvoice(rows)
			if err != nil {
				return err
			}
			items = append(items, inv)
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
	idn := h.requireRead(w, r)
	if idn == nil {
		return
	}
	id := chi.URLParam(r, "id")
	var out invoiceResp
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		inv, err := scanInvoice(tx.QueryRow(r.Context(),
			"SELECT "+invoiceCols+" "+invoiceJoin+" WHERE i.id = $1::uuid AND i.tenant_id = $2",
			id, idn.TenantID()))
		if err != nil {
			return err
		}
		if idn.Role == "penyewa" && inv.UserID != idn.UserID {
			return pgx.ErrNoRows
		}
		rows, err := tx.Query(r.Context(), `
			SELECT id::text, kind, label, amount_idr FROM dblessing_invoice_items
			 WHERE tenant_id = $1 AND invoice_id = $2::uuid ORDER BY created_at, id`,
			idn.TenantID(), id)
		if err != nil {
			return err
		}
		defer rows.Close()
		items := []invoiceItem{}
		for rows.Next() {
			var it invoiceItem
			if err := rows.Scan(&it.ID, &it.Kind, &it.Label, &it.AmountIDR); err != nil {
				return err
			}
			items = append(items, it)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		inv.Items = items
		out = inv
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
	Status     *string `json:"status"`
	VoidReason *string `json:"void_reason"`
	DueDate    *string `json:"due_date"`
	MFACode    *string `json:"mfa_code"`
}

// patch: owner+step-up may void an UNPAID invoice (with reason) or
// move its due date. Paid invoices cannot be voided here — payment
// corrections go through payments void.
func (h *handler) patch(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireStaffOwner(w, r)
	if idn == nil {
		return
	}
	id := chi.URLParam(r, "id")
	var req patchReq
	if !dblshared.DecodeStrict(w, r, &req) {
		return
	}
	if !dblshared.RequireStepUp(h.auth, w, r, idn, strPtr(req.MFACode)) {
		return
	}
	var out invoiceResp
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		before, err := scanInvoice(tx.QueryRow(r.Context(),
			"SELECT "+invoiceCols+" "+invoiceJoin+" WHERE i.id = $1::uuid AND i.tenant_id = $2 FOR UPDATE OF i",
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
		if req.Status != nil {
			if *req.Status != "void" {
				return errValidation("status hanya bisa diubah ke void")
			}
			if before.Status == "void" {
				return errConflict("invoice sudah void")
			}
			if before.PaidIDR > 0 {
				return errConflict("invoice yang sudah dibayar tidak bisa divoid — koreksi lewat void pembayaran")
			}
			reason := ""
			if req.VoidReason != nil {
				reason = strings.TrimSpace(*req.VoidReason)
			}
			if reason == "" {
				return errValidation("void_reason wajib diisi")
			}
			add("status", "void")
			add("void_reason", reason)
		}
		if req.DueDate != nil {
			if _, err := time.Parse("2006-01-02", strings.TrimSpace(*req.DueDate)); err != nil {
				return errValidation("due_date must be YYYY-MM-DD")
			}
			if before.Status == "void" {
				return errConflict("invoice void tidak bisa diubah")
			}
			add("due_date", strings.TrimSpace(*req.DueDate))
		}
		if len(sets) == 1 {
			return errNoFields
		}
		args = append(args, id, idn.TenantID())
		sql := "UPDATE dblessing_invoices SET " + strings.Join(sets, ", ") +
			" WHERE id = $" + strconv.Itoa(idx) + "::uuid AND tenant_id = $" + strconv.Itoa(idx+1)
		if _, err := tx.Exec(r.Context(), sql, args...); err != nil {
			return err
		}
		after, err := scanInvoice(tx.QueryRow(r.Context(),
			"SELECT "+invoiceCols+" "+invoiceJoin+" WHERE i.id = $1::uuid AND i.tenant_id = $2",
			id, idn.TenantID()))
		if err != nil {
			return err
		}
		out = after
		return dblshared.WriteAudit(r, tx, idn, "invoice.update", "invoice", id, before, after)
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

var errNoFields = errors.New("invoices: no fields to update")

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

// conflictError marks state conflicts (already-void, already-paid)
// mapped to 409 rather than 400: the request was well-formed, the
// resource state refuses it.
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

// paymentInstructions serves the penyewa-facing payment channels
// (QRIS image + bank text + manager WhatsApp) from settings. The
// public facilities projection deliberately excludes these; a
// logged-in penyewa needs them to pay. Penyewa session only.
func (h *handler) paymentInstructions(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireIdentity(w, r)
	if idn == nil {
		return
	}
	if idn.Role != "penyewa" {
		dblshared.WriteJSONError(w, http.StatusForbidden, "penyewa session required")
		return
	}
	out := map[string]any{
		"qris_image_url":    "",
		"bank_instructions": "",
		"whatsapp":          "",
	}
	err := records.WithTenantRead(r.Context(), h.pool, idn.TenantID(), `
		SELECT qris_image_url, bank_instructions, whatsapp
		  FROM dblessing_settings WHERE tenant_id = $1`,
		[]any{idn.TenantID()},
		func(rows pgx.Rows) error {
			if !rows.Next() {
				if err := rows.Err(); err != nil {
					return err
				}
				return pgx.ErrNoRows
			}
			var qris, bank, wa string
			if err := rows.Scan(&qris, &bank, &wa); err != nil {
				return err
			}
			out["qris_image_url"] = qris
			out["bank_instructions"] = bank
			out["whatsapp"] = wa
			return nil
		})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		dblshared.WriteJSONError(w, http.StatusInternalServerError, "internal")
		return
	}
	records.WriteJSON(w, http.StatusOK, out)
}

// summary returns the penyewa's exact outstanding position across
// ALL open invoices (issued with a balance), plus the nearest due
// invoice - the tenant portal home must never sum a capped first
// page and understate what is owed.
func (h *handler) summary(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireIdentity(w, r)
	if idn == nil {
		return
	}
	if idn.Role != "penyewa" {
		dblshared.WriteJSONError(w, http.StatusForbidden, "penyewa session required")
		return
	}
	var outstandingIDR int64
	var outstandingCount int
	var nearestRoom, nearestPeriod, nearestDue *string
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		if err := tx.QueryRow(r.Context(), `
			SELECT COUNT(*), COALESCE(SUM(total_idr - paid_idr), 0)
			  FROM dblessing_invoices
			 WHERE tenant_id = $1 AND user_id = $2::uuid AND status = 'issued' AND paid_idr < total_idr`,
			idn.TenantID(), idn.UserID).Scan(&outstandingCount, &outstandingIDR); err != nil {
			return err
		}
		if outstandingCount == 0 {
			return nil
		}
		var room, period, due string
		if err := tx.QueryRow(r.Context(), `
			SELECT room_label, period_start::text, due_date::text
			  FROM dblessing_invoices
			 WHERE tenant_id = $1 AND user_id = $2::uuid AND status = 'issued' AND paid_idr < total_idr
			 ORDER BY due_date, id LIMIT 1`,
			idn.TenantID(), idn.UserID).Scan(&room, &period, &due); err != nil {
			return err
		}
		nearestRoom, nearestPeriod, nearestDue = &room, &period, &due
		return nil
	})
	if err != nil {
		dblshared.WriteJSONError(w, http.StatusInternalServerError, "internal")
		return
	}
	var nearest any
	if nearestRoom != nil {
		nearest = map[string]any{
			"room_label": *nearestRoom, "period_start": *nearestPeriod, "due_date": *nearestDue,
		}
	}
	records.WriteJSON(w, http.StatusOK, map[string]any{
		"outstanding_idr": outstandingIDR, "outstanding_count": outstandingCount, "nearest": nearest,
	})
}
