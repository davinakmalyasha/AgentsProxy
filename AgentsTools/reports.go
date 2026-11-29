// Chat-generated Excel revenue reports (owner-only).
//
// Flow: owner asks in the app → export_report_excel Tool builds a .xlsx
// under durable report storage → mints a 32-byte download token in Redis
// (10 min one-time TTL, tenant-scoped) → returns an
// "XLSX:/v1/reports/{token}.xlsx" marker the LLM presents as a link.
//
// DONE: WS2 (xlsx via chat)
package agentstools

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/xuri/excelize/v2"

	"github.com/davinakmalyasha/agents-proxy/internal/features/shared/records"
)

// ReportRDB stores download tokens. Set once in main.go wiring;
// nil in tests (Tool then reports unavailable).
var ReportRDB *redis.Client

const (
	reportTTL            = 10 * time.Minute
	reportTokenPrefix    = "rpt:"
	reportLoadMaxRetries = 2
	reportRetryTTL       = 2 * time.Minute
	MaxReportDays        = 370
)

// ReportsDir is where chat-generated .xlsx files live, tenant
// subdirectories beneath it. Exported so the download sweeper cleans
// the same directory the tools write: one path, two users. A var (not
// const) so tests can point the local backend at a temp dir;
// production never sets it.
var ReportsDir = "data/reports"

var (
	hexTokenRe = regexp.MustCompile(`^[0-9a-f]{64}$`)
	tenantRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	DateRe     = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
)

// reportTicket binds a download token to one tenant + one object key.
type reportTicket struct {
	Tenant      string `json:"tenant"`
	File        string `json:"file"` // opaque object key in the active ReportStorage
	JTI         string `json:"jti"`  // token hash; stable revocation/audit identity
	FailedLoads int    `json:"failedLoads,omitempty"`
}

var (
	// ErrReportTicketUnavailable means the capability is unknown, expired, or already consumed.
	ErrReportTicketUnavailable = errors.New("report ticket expired, unknown, or already used")
	// ErrReportTicketStore means Redis could not validate the capability.
	ErrReportTicketStore = errors.New("report ticket store unavailable")
	// ErrReportLoadFailed means storage could not return the claimed report.
	ErrReportLoadFailed = errors.New("report load failed")
)

type reportLoadError struct {
	cause     error
	retryable bool
}

func (e *reportLoadError) Error() string { return e.cause.Error() }
func (e *reportLoadError) Unwrap() error { return e.cause }
func (e *reportLoadError) Is(target error) bool {
	return target == ErrReportLoadFailed
}

// ReportLoadRetryable reports whether the same ticket was safely restored and
// may be retried. A false result means the caller must request a fresh link.
func ReportLoadRetryable(err error) bool {
	var loadErr *reportLoadError
	return errors.As(err, &loadErr) && loadErr.retryable
}

type takenReportTicket struct {
	raw string
	ttl time.Duration
}

type reportTicketStore interface {
	Take(context.Context, string) (takenReportTicket, error)
	Peek(context.Context, string) (string, error)
	Restore(context.Context, string, []byte, time.Duration) (bool, error)
}

type redisReportTicketStore struct{ client *redis.Client }

var takeReportTicketScript = redis.NewScript(`
local value = redis.call('GET', KEYS[1])
if not value then
  return nil
end
local ttl = redis.call('PTTL', KEYS[1])
redis.call('DEL', KEYS[1])
return {value, ttl}
`)

func (s redisReportTicketStore) Take(ctx context.Context, key string) (takenReportTicket, error) {
	value, err := takeReportTicketScript.Run(ctx, s.client, []string{key}).Result()
	if errors.Is(err, redis.Nil) {
		return takenReportTicket{}, ErrReportTicketUnavailable
	}
	if err != nil {
		return takenReportTicket{}, fmt.Errorf("%w: %w", ErrReportTicketStore, err)
	}
	parts, ok := value.([]any)
	if !ok || len(parts) != 2 {
		return takenReportTicket{}, fmt.Errorf("%w: invalid atomic take response", ErrReportTicketStore)
	}
	raw, ok := parts[0].(string)
	if !ok {
		return takenReportTicket{}, fmt.Errorf("%w: invalid ticket payload", ErrReportTicketStore)
	}
	ttlMillis, ok := parts[1].(int64)
	if !ok {
		return takenReportTicket{}, fmt.Errorf("%w: invalid ticket ttl", ErrReportTicketStore)
	}
	return takenReportTicket{raw: raw, ttl: time.Duration(ttlMillis) * time.Millisecond}, nil
}

func (s redisReportTicketStore) Peek(ctx context.Context, key string) (string, error) {
	raw, err := s.client.Get(ctx, key).Result()
	if errors.Is(err, redis.Nil) {
		return "", ErrReportTicketUnavailable
	}
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrReportTicketStore, err)
	}
	return raw, nil
}

func (s redisReportTicketStore) Restore(ctx context.Context, key string, raw []byte, ttl time.Duration) (bool, error) {
	ok, err := s.client.SetNX(ctx, key, raw, ttl).Result()
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrReportTicketStore, err)
	}
	return ok, nil
}

func activeReportTicketStore() reportTicketStore {
	if ReportRDB == nil {
		return nil
	}
	return redisReportTicketStore{client: ReportRDB}
}

// ---- marker (agent reply â†” channels) ----

// XLSXMarkerPrefix starts the download-marker line the Tool emits.
const XLSXMarkerPrefix = "XLSX:"

// ParseXLSXMarker extracts the download path from an agent reply.
// Returns ("", reply) when the reply carries no marker.
func ParseXLSXMarker(reply string) (path, rest string) {
	rest = reply
	for _, line := range strings.Split(reply, "\n") {
		if p, ok := strings.CutPrefix(strings.TrimSpace(line), XLSXMarkerPrefix); ok && strings.HasPrefix(p, "/v1/reports/") {
			return strings.TrimSpace(p), strings.TrimSpace(strings.Replace(reply, line, "", 1))
		}
	}
	return "", reply
}

func lookupTicket(ctx context.Context, token string) (reportTicket, error) {
	t, _, err := takeTicket(ctx, token, activeReportTicketStore())
	return t, err
}

func takeTicket(ctx context.Context, token string, store reportTicketStore) (reportTicket, time.Duration, error) {
	var t reportTicket
	token = strings.TrimSuffix(token, ".xlsx")
	if !hexTokenRe.MatchString(token) {
		return t, 0, fmt.Errorf("bad token")
	}
	if store == nil {
		return t, 0, fmt.Errorf("%w: Redis is not configured", ErrReportTicketStore)
	}
	rctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	taken, err := store.Take(rctx, reportTokenPrefix+token)
	if err != nil {
		return t, 0, err
	}
	if err := json.Unmarshal([]byte(taken.raw), &t); err != nil {
		return t, 0, fmt.Errorf("bad ticket")
	}
	if !tenantRe.MatchString(t.Tenant) || t.File == "" || t.JTI != reportTokenHash(token) ||
		t.FailedLoads < 0 || t.FailedLoads > reportLoadMaxRetries {
		return t, 0, fmt.Errorf("bad ticket")
	}
	return t, taken.ttl, nil
}

func peekTicket(ctx context.Context, token string) (reportTicket, error) {
	var t reportTicket
	token = strings.TrimSuffix(token, ".xlsx")
	if !hexTokenRe.MatchString(token) {
		return t, fmt.Errorf("bad token")
	}
	store := activeReportTicketStore()
	if store == nil {
		return t, fmt.Errorf("%w: Redis is not configured", ErrReportTicketStore)
	}
	rctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	raw, err := store.Peek(rctx, reportTokenPrefix+token)
	if err != nil {
		return t, err
	}
	if err := json.Unmarshal([]byte(raw), &t); err != nil {
		return t, fmt.Errorf("bad ticket")
	}
	if !tenantRe.MatchString(t.Tenant) || t.File == "" || t.JTI != reportTokenHash(token) ||
		t.FailedLoads < 0 || t.FailedLoads > reportLoadMaxRetries {
		return t, fmt.Errorf("bad ticket")
	}
	return t, nil
}

// LoadReport validates and consumes a token, returning the download filename
// and bytes. A transient load failure restores the ticket for a bounded retry.
func LoadReport(ctx context.Context, token string) (filename string, data []byte, err error) {
	_, filename, data, err = resolveTicket(ctx, token, activeReportTicketStore())
	return filename, data, err
}

// ReportTenant validates a token without loading or consuming it. Callers
// that need the payload must use ResolveTicket, which owns the one-time claim.
func ReportTenant(ctx context.Context, token string) (string, error) {
	t, err := peekTicket(ctx, token)
	if err != nil {
		return "", err
	}
	return t.Tenant, nil
}

// ResolveTicket atomically claims a token once and returns the tenant plus
// the download payload. Concurrent claimants cannot both win. If storage
// fails, the ticket is restored with NX for at most two retries and at most
// two minutes, never beyond the TTL that remained when it was claimed.
func ResolveTicket(ctx context.Context, token string) (tenant, filename string, data []byte, err error) {
	return resolveTicket(ctx, token, activeReportTicketStore())
}

func resolveTicket(ctx context.Context, token string, store reportTicketStore) (tenant, filename string, data []byte, err error) {
	t, remaining, err := takeTicket(ctx, token, store)
	if err != nil {
		return "", "", nil, err
	}
	// Never trust the ticket blindly: the store confines keys to its own
	// tenant/object layout.
	lctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	filename, data, err = ReportStorage.Load(lctx, t.Tenant, t.File)
	if err != nil {
		retryable := restoreFailedTicket(ctx, token, store, t, remaining)
		return "", "", nil, &reportLoadError{cause: err, retryable: retryable}
	}
	return t.Tenant, filename, data, nil
}

func restoreFailedTicket(ctx context.Context, token string, store reportTicketStore, t reportTicket, remaining time.Duration) bool {
	if store == nil || t.FailedLoads >= reportLoadMaxRetries || remaining <= 0 {
		return false
	}
	ttl := remaining
	if ttl > reportRetryTTL {
		ttl = reportRetryTTL
	}
	t.FailedLoads++
	raw, err := json.Marshal(t)
	if err != nil {
		return false
	}
	// A client disconnect must not destroy an otherwise valid download.
	// Keep request values but detach cancellation for this short Redis write.
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	ok, err := store.Restore(rctx, reportTokenPrefix+strings.TrimSuffix(token, ".xlsx"), raw, ttl)
	return err == nil && ok
}

// ---- Tool ----

type dayRow struct {
	Date     string
	Cash     float64
	Qris     float64
	Bookings int
}

type expenseRow struct {
	Date     string
	Category string
	Note     string
	Amount   float64
}

type kantinDay struct {
	Date  string
	Omzet float64
	Modal float64
	Qty   int64
}

type topRow struct {
	Name string
	Qty  int64
}

type reportData struct {
	Days        []dayRow
	Expenses    []expenseRow
	KantinDays  []kantinDay
	KantinTop   []topRow
	Cash        float64
	Qris        float64
	Bookings    int
	ExpensesTot float64
	KantinOmzet float64
	KantinModal float64
}

// ErrReportTooLarge rejects an export whose detail rows exceed the
// memory budget. Callers surface it to the user/model; a truncated
// workbook would silently understate the tenant's own numbers.
var ErrReportTooLarge = errors.New("report range contains too many rows; narrow the dates")

// maxReportExpenses bounds the detail sheet. Daily aggregates are
// already bounded by the 370-day range; only the expense detail is
// row-per-record.
const maxReportExpenses = 50_000

func FetchReportData(ctx context.Context, pool *pgxpool.Pool, tenantID, from, to string) (reportData, error) {
	var d reportData
	// Build into a local and assign once at the end: WithTenantTx
	// retries the closure on deadlock, and accumulating (+=) into the
	// outer struct would double-count every total on a retry.
	err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
		var local reportData
		// A 370-day export legitimately outlives the pool-wide
		// statement_timeout: raise it for this transaction only.
		if _, err := tx.Exec(ctx, `SET LOCAL statement_timeout = '120s'`); err != nil {
			return err
		}
		// Lapangan income per day (WIB calendar day, same convention as laporan page).
		r, err := tx.Query(ctx,
			`SELECT (paid_at AT TIME ZONE 'Asia/Jakarta')::date AS d,
			        COALESCE(SUM(amount) FILTER (WHERE method='cash'),0),
			        COALESCE(SUM(amount) FILTER (WHERE method='qris'),0),
			        COUNT(*)
			   FROM sports_payments
			  WHERE tenant_id=$1 AND deleted_at IS NULL AND (paid_at AT TIME ZONE 'Asia/Jakarta')::date >= $2::date
			    AND (paid_at AT TIME ZONE 'Asia/Jakarta')::date < $3::date
			  GROUP BY 1 ORDER BY 1`,
			tenantID, from, to)
		if err != nil {
			return err
		}
		for r.Next() {
			var row dayRow
			var dt time.Time
			if err := r.Scan(&dt, &row.Cash, &row.Qris, &row.Bookings); err != nil {
				r.Close()
				return err
			}
			row.Date = dt.Format("2006-01-02")
			local.Days = append(local.Days, row)
			local.Cash += row.Cash
			local.Qris += row.Qris
			local.Bookings += row.Bookings
		}
		r.Close()
		if err := r.Err(); err != nil {
			return err
		}
		// Expenses detail. Count first: a tenant with a million rows in
		// the range would otherwise be loaded into the function's heap
		// (and, on serverless, OOM every tenant sharing the instance).
		var expenseCount int
		if err := tx.QueryRow(ctx,
			`SELECT count(*) FROM sports_expenses
			  WHERE tenant_id=$1 AND deleted_at IS NULL AND spent_at >= $2::date AND spent_at < $3::date`,
			tenantID, from, to).Scan(&expenseCount); err != nil {
			return err
		}
		if expenseCount > maxReportExpenses {
			return ErrReportTooLarge
		}
		r, err = tx.Query(ctx,
			`SELECT spent_at, category, note, amount FROM sports_expenses
			  WHERE tenant_id=$1 AND deleted_at IS NULL AND spent_at >= $2::date AND spent_at < $3::date
			  ORDER BY spent_at LIMIT $4`,
			tenantID, from, to, maxReportExpenses+1)
		if err != nil {
			return err
		}
		for r.Next() {
			var row expenseRow
			var dt time.Time
			if err := r.Scan(&dt, &row.Category, &row.Note, &row.Amount); err != nil {
				r.Close()
				return err
			}
			row.Date = dt.Format("2006-01-02")
			local.Expenses = append(local.Expenses, row)
			local.ExpensesTot += row.Amount
		}
		r.Close()
		if err := r.Err(); err != nil {
			return err
		}
		// Kantin per day (correct COGS from sale_items, unlike the UI's 0).
		r, err = tx.Query(ctx,
			`SELECT (s.created_at AT TIME ZONE 'Asia/Jakarta')::date AS d,
			        COALESCE(SUM(i.unit_price*i.qty),0),
			        COALESCE(SUM(i.unit_cost*i.qty),0),
			        COALESCE(SUM(i.qty),0)
			   FROM sports_kantin_sale_items i
			   JOIN sports_kantin_sales s ON s.id = i.sale_id
			  WHERE i.tenant_id=$1 AND s.voided_at IS NULL
			    AND (s.created_at AT TIME ZONE 'Asia/Jakarta')::date >= $2::date
			    AND (s.created_at AT TIME ZONE 'Asia/Jakarta')::date < $3::date
			  GROUP BY 1 ORDER BY 1`,
			tenantID, from, to)
		if err != nil {
			return err
		}
		for r.Next() {
			var row kantinDay
			var dt time.Time
			if err := r.Scan(&dt, &row.Omzet, &row.Modal, &row.Qty); err != nil {
				r.Close()
				return err
			}
			row.Date = dt.Format("2006-01-02")
			local.KantinDays = append(local.KantinDays, row)
			local.KantinOmzet += row.Omzet
			local.KantinModal += row.Modal
		}
		r.Close()
		if err := r.Err(); err != nil {
			return err
		}
		// Kantin top products.
		r, err = tx.Query(ctx,
			`SELECT i.product_name, SUM(i.qty) FROM sports_kantin_sale_items i
			   JOIN sports_kantin_sales s ON s.id = i.sale_id
			  WHERE i.tenant_id=$1 AND s.voided_at IS NULL
			    AND (s.created_at AT TIME ZONE 'Asia/Jakarta')::date >= $2::date
			    AND (s.created_at AT TIME ZONE 'Asia/Jakarta')::date < $3::date
			  GROUP BY 1 ORDER BY 2 DESC LIMIT 10`,
			tenantID, from, to)
		if err != nil {
			return err
		}
		for r.Next() {
			var row topRow
			if err := r.Scan(&row.Name, &row.Qty); err != nil {
				r.Close()
				return err
			}
			local.KantinTop = append(local.KantinTop, row)
		}
		r.Close()
		if err := r.Err(); err != nil {
			return err
		}
		d = local
		return nil
	})
	return d, err
}

// ---- workbook ----

func Idr(v float64) string {
	neg := v < 0
	if neg {
		v = -v
	}
	// Single pass, no Sprintf, no intermediate string: append the
	// digits reversed with separators, then reverse in place.
	var buf []byte
	// Clamp before the int64 cast: a numeric SUM above ~9.2e18 wraps to
	// a negative amount and renders a plausible-looking wrong total.
	if v > 9e15 {
		v = 9e15
	}
	n := int64(v + 0.5)
	if n == 0 {
		buf = append(buf, '0')
	}
	digits := 0
	for n > 0 {
		if digits > 0 && digits%3 == 0 {
			buf = append(buf, '.')
		}
		buf = append(buf, byte('0'+n%10))
		n /= 10
		digits++
	}
	if neg {
		buf = append(buf, '-')
	}
	for i, j := 0, len(buf)-1; i < j; i, j = i+1, j-1 {
		buf[i], buf[j] = buf[j], buf[i]
	}
	return string(buf)
}

// rp renders an IDR amount with the sign in front: -Rp4.405.000, Rp95.000.
func Rp(v float64) string {
	if v < 0 {
		return "-Rp" + Idr(-v)
	}
	return "Rp" + Idr(v)
}

// safeCell neutralizes spreadsheet-formula injection: user-controlled
// text starting with =,+,-,@ (after whitespace) is prefixed with a
// literal quote so Excel/Sheets render it as text, never execute it.
func safeCell(s string) string {
	t := strings.TrimLeft(s, " \t\r\n")
	if t == "" {
		return s
	}
	switch t[0] {
	case '=', '+', '-', '@', '|', '%':
		return "'" + s
	}
	return s
}

func headerStyle(f *excelize.File) int {
	id, _ := f.NewStyle(&excelize.Style{
		Font: &excelize.Font{Bold: true, Color: "FFFFFF"},
		Fill: excelize.Fill{Type: "pattern", Color: []string{"1E3A5F"}, Pattern: 1},
	})
	return id
}

func moneyStyle(f *excelize.File) int {
	id, _ := f.NewStyle(&excelize.Style{NumFmt: 3}) // #,##0
	return id
}

func BuildReportWorkbook(d reportData, tenant, from, to string) (*excelize.File, error) {
	f := excelize.NewFile()
	hs, ms := headerStyle(f), moneyStyle(f)

	// --- Ringkasan ---
	sum := "Ringkasan"
	if err := f.SetSheetName("Sheet1", sum); err != nil {
		return nil, err
	}
	net := d.Cash + d.Qris + d.KantinOmzet - d.ExpensesTot
	rows := [][]any{
		{"Centrum Badminton â€” Laporan " + from + " s/d " + to},
		{"Tenant", tenant},
		{},
		{"Keterangan", "Jumlah (Rp)"},
		{"Pemasukan lapangan (tunai)", d.Cash},
		{"Pemasukan lapangan (QRIS)", d.Qris},
		{"Omzet kantin", d.KantinOmzet},
		{"Total pemasukan", d.Cash + d.Qris + d.KantinOmzet},
		{"Total pengeluaran", d.ExpensesTot},
		{"LABA BERSIH", net},
		{},
		{"Booking (terbayar/aktif)", d.Bookings},
		{"Modal kantin (COGS)", d.KantinModal},
		{"Laba kotor kantin", d.KantinOmzet - d.KantinModal},
	}
	for i, r := range rows {
		for j, v := range r {
			cell, _ := excelize.CoordinatesToCellName(j+1, i+1)
			if err := f.SetCellValue(sum, cell, v); err != nil {
				return nil, err
			}
		}
	}
	f.SetCellStyle(sum, "B5", "B10", ms)
	f.SetCellStyle(sum, "A4", "B4", hs)
	f.SetColWidth(sum, "A", "A", 30)
	f.SetColWidth(sum, "B", "B", 22)

	// --- Lapangan ---
	lap := "Lapangan"
	if _, err := f.NewSheet(lap); err != nil {
		return nil, err
	}
	lhead := []string{"Tanggal", "Tunai (Rp)", "QRIS (Rp)", "Total (Rp)", "Booking"}
	for j, h := range lhead {
		cell, _ := excelize.CoordinatesToCellName(j+1, 1)
		f.SetCellValue(lap, cell, h)
	}
	for i, r := range d.Days {
		n := i + 2
		vals := []any{r.Date, r.Cash, r.Qris, r.Cash + r.Qris, r.Bookings}
		for j, v := range vals {
			cell, _ := excelize.CoordinatesToCellName(j+1, n)
			f.SetCellValue(lap, cell, v)
		}
	}
	totalRow := len(d.Days) + 2
	f.SetCellValue(lap, fmt.Sprintf("A%d", totalRow), "TOTAL")
	f.SetCellValue(lap, fmt.Sprintf("B%d", totalRow), d.Cash)
	f.SetCellValue(lap, fmt.Sprintf("C%d", totalRow), d.Qris)
	f.SetCellValue(lap, fmt.Sprintf("D%d", totalRow), d.Cash+d.Qris)
	f.SetCellValue(lap, fmt.Sprintf("E%d", totalRow), d.Bookings)
	f.SetCellStyle(lap, "A1", "E1", hs)
	if totalRow >= 2 {
		f.SetCellStyle(lap, "B2", fmt.Sprintf("D%d", totalRow), ms)
	}
	f.SetColWidth(lap, "A", "A", 14)
	f.SetColWidth(lap, "B", "D", 18)
	f.SetColWidth(lap, "E", "E", 10)

	// --- Kantin ---
	kan := "Kantin"
	if _, err := f.NewSheet(kan); err != nil {
		return nil, err
	}
	khead := []string{"Tanggal", "Omzet (Rp)", "Modal (Rp)", "Laba (Rp)", "Item"}
	for j, h := range khead {
		cell, _ := excelize.CoordinatesToCellName(j+1, 1)
		f.SetCellValue(kan, cell, h)
	}
	for i, r := range d.KantinDays {
		n := i + 2
		vals := []any{r.Date, r.Omzet, r.Modal, r.Omzet - r.Modal, r.Qty}
		for j, v := range vals {
			cell, _ := excelize.CoordinatesToCellName(j+1, n)
			f.SetCellValue(kan, cell, v)
		}
	}
	f.SetCellStyle(kan, "A1", "E1", hs)
	lastK := len(d.KantinDays) + 1
	if lastK >= 2 {
		f.SetCellStyle(kan, "B2", fmt.Sprintf("D%d", lastK), ms)
	}
	topStart := lastK + 2
	f.SetCellValue(kan, fmt.Sprintf("A%d", topStart), "Top produk")
	f.SetCellValue(kan, fmt.Sprintf("B%d", topStart), "Qty")
	f.SetCellStyle(kan, fmt.Sprintf("A%d", topStart), fmt.Sprintf("B%d", topStart), hs)
	for i, t := range d.KantinTop {
		_ = f.SetCellStr(kan, fmt.Sprintf("A%d", topStart+1+i), safeCell(t.Name))
		_ = f.SetCellValue(kan, fmt.Sprintf("B%d", topStart+1+i), t.Qty)
	}
	f.SetColWidth(kan, "A", "A", 16)
	f.SetColWidth(kan, "B", "D", 16)
	f.SetColWidth(kan, "E", "E", 10)

	// --- Pengeluaran ---
	exp := "Pengeluaran"
	if _, err := f.NewSheet(exp); err != nil {
		return nil, err
	}
	ehead := []string{"Tanggal", "Kategori", "Keterangan", "Jumlah (Rp)"}
	for j, h := range ehead {
		cell, _ := excelize.CoordinatesToCellName(j+1, 1)
		f.SetCellValue(exp, cell, h)
	}
	for i, r := range d.Expenses {
		n := i + 2
		vals := []any{r.Date, safeCell(r.Category), safeCell(r.Note), r.Amount}
		for j, v := range vals {
			cell, _ := excelize.CoordinatesToCellName(j+1, n)
			if s, ok := v.(string); ok {
				_ = f.SetCellStr(exp, cell, s)
			} else {
				_ = f.SetCellValue(exp, cell, v)
			}
		}
	}
	etot := len(d.Expenses) + 2
	f.SetCellValue(exp, fmt.Sprintf("A%d", etot), "TOTAL")
	f.SetCellValue(exp, fmt.Sprintf("D%d", etot), d.ExpensesTot)
	f.SetCellStyle(exp, "A1", "D1", hs)
	if etot >= 2 {
		f.SetCellStyle(exp, "D2", fmt.Sprintf("D%d", etot), ms)
	}
	f.SetColWidth(exp, "A", "A", 14)
	f.SetColWidth(exp, "B", "B", 16)
	f.SetColWidth(exp, "C", "C", 32)
	f.SetColWidth(exp, "D", "D", 16)

	if idx, err := f.GetSheetIndex(sum); err == nil {
		f.SetActiveSheet(idx)
	}
	return f, nil
}

// ---- storage + tokens ----

func SafeTenant(tenant string) string {
	t := strings.ToLower(strings.TrimSpace(tenant))
	if !tenantRe.MatchString(t) {
		return "unknown"
	}
	return t
}

// ReportFilename builds the server-side download filename. Random suffix
// avoids collisions; it is not auth (the ticket is).
func ReportFilename(from, to, typ string) (string, error) {
	if !DateRe.MatchString(from) || !DateRe.MatchString(to) {
		return "", fmt.Errorf("from/to must be YYYY-MM-DD")
	}
	var rb [16]byte
	if _, err := rand.Read(rb[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("laporan-%s_%s-%s-%s.xlsx", from, to, typ, hex.EncodeToString(rb[:])), nil
}

// WriteWorkbook serializes a workbook to bytes for the storage backend.
func WriteWorkbook(f *excelize.File) ([]byte, error) {
	var buf bytes.Buffer
	if _, err := f.WriteTo(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// SaveReport persists report bytes through the active ReportStorage
// backend and returns the opaque object key for the ticket.
func SaveReport(ctx context.Context, tenant, name string, data []byte) (string, error) {
	if len(data) == 0 {
		return "", fmt.Errorf("empty report")
	}
	if len(data) > ReportMaxBytes {
		return "", fmt.Errorf("report too large (%d bytes, max %d)", len(data), ReportMaxBytes)
	}
	return ReportStorage.Save(ctx, tenant, name, data)
}

func reportTokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// MintReportToken binds an object key to a download token: Redis holds the
// hot ticket (10 min one-time TTL), Postgres holds the manifest row the sweeper
// uses to reclaim the object. On manifest failure the ticket is revoked. The
// object is retained because this function also rotates links to a shared
// object; deleting it on a transient DB error would break other valid links.
//
// The manifest write goes through private.mint_report (migration 053):
// report_objects is FORCE RLS on app.tenant_id, which the runtime pool
// never sets, so a direct INSERT fails 42501 on every export.
func MintReportToken(ctx context.Context, pool *pgxpool.Pool, tenant, objectKey string, size int) (string, error) {
	return MintReportTokenUntil(ctx, pool, tenant, objectKey, size, time.Now().Add(reportTTL))
}

// MintReportTokenUntil mints a download ticket whose manifest lives until the
// owning capability expires. Deferred report jobs use their absolute job
// expiry so the background sweeper cannot delete the object after the shorter
// ticket TTL.
func MintReportTokenUntil(ctx context.Context, pool *pgxpool.Pool, tenant, objectKey string, size int, expiresAt time.Time) (string, error) {
	if ReportRDB == nil {
		return "", fmt.Errorf("report store unavailable (Redis)")
	}
	if pool == nil {
		return "", fmt.Errorf("report store unavailable (database)")
	}
	var rb [32]byte
	if _, err := rand.Read(rb[:]); err != nil {
		return "", err
	}
	token := hex.EncodeToString(rb[:])
	t := reportTicket{Tenant: SafeTenant(tenant), File: objectKey, JTI: reportTokenHash(token)}
	b, _ := json.Marshal(t)
	rctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := ReportRDB.Set(rctx, reportTokenPrefix+token, string(b), reportTTL).Err(); err != nil {
		return "", err
	}
	ttlSecs := int(time.Until(expiresAt).Seconds())
	if ttlSecs < 60 {
		ttlSecs = 60
	}
	var minted bool
	if err := pool.QueryRow(ctx,
		`SELECT private.mint_report($1,$2,$3,$4,$5)`,
		reportTokenHash(token), SafeTenant(tenant), objectKey, size, ttlSecs).Scan(&minted); err != nil {
		_ = ReportRDB.Del(rctx, reportTokenPrefix+token).Err()
		// Do NOT delete the object here. Mint is also called on repeat
		// downloads (deferred job links) and a transient DB failure must
		// not destroy a file other valid links still reference. An
		// object whose very first mint failed may be left behind; the
		// 10-minute re-mint path (066 upsert) and the storage backstop
		// make that far cheaper than a broken download.
		return "", err
	}
	return token, nil
}

// MintReportObject records the storage object's owning lifetime without
// creating a Redis download ticket. Deferred report jobs call this at build
// completion so every object has a manifest even if nobody clicks the link.
func MintReportObject(ctx context.Context, pool *pgxpool.Pool, tenant, objectKey string, size int, ttl time.Duration) error {
	if pool == nil {
		return fmt.Errorf("report store unavailable (database)")
	}
	if ttl < time.Minute {
		ttl = time.Minute
	}
	owner := reportTokenHash("report-object:" + SafeTenant(tenant) + ":" + objectKey)
	var minted bool
	if err := pool.QueryRow(ctx,
		`SELECT private.mint_report($1,$2,$3,$4,$5)`,
		owner, SafeTenant(tenant), objectKey, size, int(ttl.Seconds())).Scan(&minted); err != nil {
		return err
	}
	return nil
}

// PurgeExpiredReports deletes expired manifest rows and their objects.
// Idempotent: safe for concurrent sweepers and for either backend.
//
// Both statements go through definer functions (migration 053): the
// manifest is FORCE RLS, so direct SELECT/DELETE on the runtime pool
// match zero rows — a silent storage leak. Deletes are one batched
// call, not one round trip per row.
func PurgeExpiredReports(ctx context.Context, pool *pgxpool.Pool) (int, error) {
	if pool == nil {
		return 0, nil
	}
	rows, err := pool.Query(ctx,
		`SELECT token_hash, tenant_id, object_key FROM private.expired_reports($1)`, 100)
	if err != nil {
		return 0, err
	}
	batch := make([]expiredReport, 0, 100)
	for rows.Next() {
		var e expiredReport
		if err := rows.Scan(&e.hash, &e.tenant, &e.key); err != nil {
			rows.Close()
			return 0, err
		}
		batch = append(batch, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	hashes, deleteErr := deleteExpiredReportBatch(ctx, batch)
	n := 0
	if len(hashes) > 0 {
		if err := pool.QueryRow(ctx,
			`SELECT private.delete_reports($1::text[])`, hashes).Scan(&n); err != nil {
			return 0, errors.Join(deleteErr, err)
		}
	}
	return n, deleteErr
}

type expiredReport struct {
	hash   string
	tenant string
	key    string
}

// deleteExpiredReportBatch serializes storage calls and returns only the
// manifest hashes whose objects were deleted (or were already absent). A
// failed delete keeps its manifest for the next sweep instead of orphaning
// the object while making the database claim it was reclaimed.
func deleteExpiredReportBatch(ctx context.Context, batch []expiredReport) ([]string, error) {
	hashes := make([]string, 0, len(batch))
	var errs []error
	for _, e := range batch {
		deleteCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := ReportStorage.Delete(deleteCtx, e.tenant, e.key)
		cancel()
		if err != nil {
			errs = append(errs, fmt.Errorf("delete report object %s: %w", e.hash, err))
			continue
		}
		hashes = append(hashes, e.hash)
	}
	return hashes, errors.Join(errs...)
}
