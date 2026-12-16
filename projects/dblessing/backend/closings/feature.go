// Package closings is the pegawai daily cash reconciliation:
// expected cash is computed server-side from confirmed cash
// payments for the WIB day, counted cash is entered by staff, and
// the difference is stored (never hand-waved). One closing per
// tenant per day — a second submitter updates only their own row
// while it is still theirs, owners may correct any.
package closings

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/davinakmalyasha/agents-proxy/internal/features"
	"github.com/davinakmalyasha/agents-proxy/internal/features/clientctx"
	"github.com/davinakmalyasha/agents-proxy/internal/features/shared/records"
	dblshared "github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/shared"
)

const featureName = "closings"

var wib *time.Location

func init() {
	loc, err := time.LoadLocation("Asia/Jakarta")
	if err != nil {
		loc = time.FixedZone("WIB", 7*3600)
	}
	wib = loc
}

func todayWIBDate() string {
	return time.Now().In(wib).Format("2006-01-02")
}

// expectedCash sums confirmed cash payments for one WIB day. The
// stored expected on a closing is the snapshot at submission time;
// a correction (patch) recomputes it, and GET /expected previews
// the live figure before staff count the drawer.
func expectedCash(ctx context.Context, tx pgx.Tx, tenantID, date string) (int64, error) {
	// Sargable WIB day range: confirmed_at >= 00:00 WIB and < next
	// 00:00 WIB, so the partial confirmed-cash index covers the sum.
	// (The old AT TIME ZONE cast on the column forced a scan.)
	day, err := time.ParseInLocation("2006-01-02", date, wib)
	if err != nil {
		return 0, err
	}
	start := day.UTC()
	end := day.AddDate(0, 0, 1).UTC()
	var expected int64
	err = tx.QueryRow(ctx, `
		SELECT COALESCE(SUM(amount_idr),0) FROM dblessing_payments
		 WHERE tenant_id = $1 AND status = 'confirmed' AND method = 'cash'
		   AND confirmed_at >= $2 AND confirmed_at < $3`,
		tenantID, start, end).Scan(&expected)
	return expected, err
}

func init() { Register() }

// Register registers the closings feature.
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
	r.Get("/expected", h.expected)
	r.Patch("/{id}", records.WithValidID(h.patch))
}

type handler struct {
	pool *pgxpool.Pool
}

type closingResp struct {
	ID              string `json:"id"`
	ClosingDate     string `json:"closing_date"`
	ExpectedCashIDR int64  `json:"expected_cash_idr"`
	CountedCashIDR  int64  `json:"counted_cash_idr"`
	DifferenceIDR   int64  `json:"difference_idr"`
	Note            string `json:"note"`
	SubmittedBy     string `json:"submitted_by"`
	CreatedAt       string `json:"created_at"`
	UpdatedAt       string `json:"updated_at"`
}

const closingCols = `id::text, closing_date::text, expected_cash_idr, counted_cash_idr,
	difference_idr, note, submitted_by, created_at, updated_at`

func scanClosing(row interface{ Scan(dest ...any) error }) (closingResp, error) {
	var c closingResp
	var createdAt, updatedAt time.Time
	err := row.Scan(&c.ID, &c.ClosingDate, &c.ExpectedCashIDR, &c.CountedCashIDR,
		&c.DifferenceIDR, &c.Note, &c.SubmittedBy, &createdAt, &updatedAt)
	if err != nil {
		return c, err
	}
	c.CreatedAt = createdAt.UTC().Format(time.RFC3339)
	c.UpdatedAt = updatedAt.UTC().Format(time.RFC3339)
	return c, nil
}

type createReq struct {
	ClosingDate    string `json:"closing_date"`
	CountedCashIDR int64  `json:"counted_cash_idr"`
	Note           string `json:"note"`
}

func (h *handler) create(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireStaffSession(w, r)
	if idn == nil {
		return
	}
	var req createReq
	if !dblshared.DecodeStrict(w, r, &req) {
		return
	}
	date := strings.TrimSpace(req.ClosingDate)
	if _, err := time.Parse("2006-01-02", date); err != nil {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "closing_date must be YYYY-MM-DD")
		return
	}
	if date > todayWIBDate() {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "closing_date tidak boleh di masa depan")
		return
	}
	if req.CountedCashIDR < 0 || len(req.Note) > 2000 {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "counted_cash_idr/note invalid")
		return
	}
	var out closingResp
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		expected, err := expectedCash(r.Context(), tx, idn.TenantID(), date)
		if err != nil {
			return err
		}
		c, err := scanClosing(tx.QueryRow(r.Context(), `
			INSERT INTO dblessing_daily_closings
			  (tenant_id, closing_date, expected_cash_idr, counted_cash_idr, difference_idr, note, submitted_by)
			VALUES ($1,$2::date,$3,$4,$5,$6,$7) RETURNING `+closingCols,
			idn.TenantID(), date, expected, req.CountedCashIDR,
			req.CountedCashIDR-expected, strings.TrimSpace(req.Note), idn.UserID))
		if err != nil {
			return err
		}
		out = c
		return dblshared.WriteAudit(r, tx, idn, "closing.create", "closing", out.ID, nil, out)
	})
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			dblshared.WriteJSONError(w, http.StatusConflict, "closing for this date already exists")
			return
		}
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
	where := "tenant_id = $1"
	args := []any{idn.TenantID()}
	idx := 2
	if s := strings.TrimSpace(r.URL.Query().Get("from")); s != "" {
		if _, err := time.Parse("2006-01-02", s); err != nil {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid from date")
			return
		}
		where += " AND closing_date >= $" + strconv.Itoa(idx) + "::date"
		args = append(args, s)
		idx++
	}
	if s := strings.TrimSpace(r.URL.Query().Get("to")); s != "" {
		if _, err := time.Parse("2006-01-02", s); err != nil {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid to date")
			return
		}
		where += " AND closing_date <= $" + strconv.Itoa(idx) + "::date"
		args = append(args, s)
		idx++
	}
	countArgs := append([]any{}, args...)
	listSQL := "SELECT " + closingCols + " FROM dblessing_daily_closings WHERE " + where +
		" ORDER BY closing_date DESC LIMIT $" + strconv.Itoa(idx) + " OFFSET $" + strconv.Itoa(idx+1)
	args = append(args, limit, offset)

	items := []closingResp{}
	var total int
	err = records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		if err := tx.QueryRow(r.Context(),
			"SELECT COUNT(*) FROM dblessing_daily_closings WHERE "+where, countArgs...).Scan(&total); err != nil {
			return err
		}
		rows, err := tx.Query(r.Context(), listSQL, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			c, err := scanClosing(rows)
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

type patchReq struct {
	CountedCashIDR *int64  `json:"counted_cash_idr"`
	Note           *string `json:"note"`
}

// patch updates counted cash/note. The submitter or an owner may
// edit; expected is recomputed server-side (payments may have been
// voided/recorded after the original closing).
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
	if req.CountedCashIDR != nil && *req.CountedCashIDR < 0 {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "counted_cash_idr must be >= 0")
		return
	}
	if req.Note != nil && len(*req.Note) > 2000 {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "note too long")
		return
	}
	var out closingResp
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		before, err := scanClosing(tx.QueryRow(r.Context(),
			"SELECT "+closingCols+" FROM dblessing_daily_closings WHERE id = $1::uuid AND tenant_id = $2 FOR UPDATE",
			id, idn.TenantID()))
		if err != nil {
			return err
		}
		if before.SubmittedBy != idn.UserID && idn.Role != clientctx.RoleOwner {
			return errNotSubmitter
		}
		expected, err := expectedCash(r.Context(), tx, idn.TenantID(), before.ClosingDate)
		if err != nil {
			return err
		}
		counted := before.CountedCashIDR
		if req.CountedCashIDR != nil {
			counted = *req.CountedCashIDR
		}
		note := before.Note
		if req.Note != nil {
			note = strings.TrimSpace(*req.Note)
		}
		if req.CountedCashIDR == nil && req.Note == nil {
			return errNoFields
		}
		if _, err := tx.Exec(r.Context(), `
			UPDATE dblessing_daily_closings
			   SET expected_cash_idr = $3, counted_cash_idr = $4, difference_idr = $5, note = $6, updated_at = now()
			 WHERE id = $1::uuid AND tenant_id = $2`,
			id, idn.TenantID(), expected, counted, counted-expected, note); err != nil {
			return err
		}
		after, err := scanClosing(tx.QueryRow(r.Context(),
			"SELECT "+closingCols+" FROM dblessing_daily_closings WHERE id = $1::uuid AND tenant_id = $2",
			id, idn.TenantID()))
		if err != nil {
			return err
		}
		out = after
		return dblshared.WriteAudit(r, tx, idn, "closing.update", "closing", id, before, after)
	})
	if err != nil {
		switch {
		case errors.Is(err, errNotSubmitter):
			dblshared.WriteJSONError(w, http.StatusForbidden, "only the submitter or an owner may edit this closing")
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
	errNoFields     = errors.New("closings: no fields to update")
	errNotSubmitter = errors.New("not the submitter")
)

// expected previews the server-side expected-cash figure for a WIB
// day (staff). The penutupan form shows expected vs counted vs
// difference in its confirm dialog before anything is saved.
func (h *handler) expected(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireStaffSession(w, r)
	if idn == nil {
		return
	}
	date := strings.TrimSpace(r.URL.Query().Get("date"))
	if _, err := time.Parse("2006-01-02", date); err != nil {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "closing_date must be YYYY-MM-DD")
		return
	}
	if date > todayWIBDate() {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "closing_date tidak boleh di masa depan")
		return
	}
	var expected int64
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		var err error
		expected, err = expectedCash(r.Context(), tx, idn.TenantID(), date)
		return err
	})
	if err != nil {
		dblshared.WriteJSONError(w, http.StatusInternalServerError, "internal")
		return
	}
	records.WriteJSON(w, http.StatusOK, map[string]any{
		"closing_date": date, "expected_cash_idr": expected,
	})
}
