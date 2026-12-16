package payments

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jung-kurt/gofpdf"

	"github.com/davinakmalyasha/agents-proxy/internal/features/shared/records"
	"github.com/davinakmalyasha/agents-proxy/internal/safefile"
	dblshared "github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/shared"

	clientctx "github.com/davinakmalyasha/agents-proxy/internal/features/clientctx"
	dblauth "github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/auth"
)

// Payment receipts (M6): server-rendered PDF, generated on demand and
// streamed (mirrors the agency docs pattern in internal/agency/docs).
// No storage, no expiring capability links — the session is the auth,
// re-downloadable for years. Only CONFIRMED payments mint a receipt;
// pending/declined/voided get an honest 409.

type receiptData struct {
	PaymentID     string
	InvoiceID     string
	TenantName    string
	RoomLabel     string
	PeriodStart   string
	PeriodEnd     string
	DueDate       string
	TotalIDR      int64
	PaidAfterIDR  int64
	AmountIDR     int64
	Method        string
	Reference     string
	ConfirmedBy   string
	ConfirmedAt   time.Time
	KosName       string
	KosAddress    string
	KosWhatsapp   string
	Items         []receiptItem
	ReceiptNumber string
	Filename      string
}

type receiptItem struct {
	Label  string
	Amount int64
}

var wibLoc *time.Location

func init() {
	loc, err := time.LoadLocation("Asia/Jakarta")
	if err != nil {
		loc = time.FixedZone("WIB", 7*3600)
	}
	wibLoc = loc
}

// receipt serves GET /payments/{id}/receipt. Roles: owner/staff any
// payment in tenant; penyewa only their own (payer or invoice owner).
func (h *handler) receipt(w http.ResponseWriter, r *http.Request) {
	defer func() {
		if rec := recover(); rec != nil {
			slog.Error("payments receipt: render panic", "error", rec)
			dblshared.WriteJSONError(w, http.StatusInternalServerError, "internal")
		}
	}()
	idn := dblshared.RequireIdentity(w, r)
	if idn == nil {
		return
	}
	if idn.Role != clientctx.RoleOwner && idn.Role != clientctx.RoleStaff && idn.Role != dblauth.RolePenyewa {
		dblshared.WriteJSONError(w, http.StatusForbidden, "forbidden for this role")
		return
	}
	id := chi.URLParam(r, "id")
	var data *receiptData
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		var status string
		var confirmedAt *time.Time
		var invoiceUserID, payerID string
		d := &receiptData{}
		var createdAt time.Time
		var paidAfterSnap *int64
		err := tx.QueryRow(r.Context(), `
			SELECT p.id::text, p.invoice_id::text, p.amount_idr, p.method, p.status,
			       p.confirmed_at, p.created_at, p.reference, p.paid_after_idr, i.room_label,
			       i.period_start::text, i.period_end::text, i.due_date::text,
			       i.total_idr, i.user_id::text, COALESCE(p.payer_user_id::text,''),
			       u.full_name, COALESCE(cu.full_name,'')
			  FROM dblessing_payments p
			  JOIN dblessing_invoices i ON i.id = p.invoice_id AND i.tenant_id = p.tenant_id
			  JOIN dblessing_users u ON u.id = i.user_id AND u.tenant_id = i.tenant_id
			  LEFT JOIN dblessing_users cu ON cu.id::text = p.confirmed_by AND cu.tenant_id = p.tenant_id
			 WHERE p.id = $1::uuid AND p.tenant_id = $2`,
			id, idn.TenantID()).Scan(
			&d.PaymentID, &d.InvoiceID, &d.AmountIDR, &d.Method, &status,
			&confirmedAt, &createdAt, &d.Reference, &paidAfterSnap, &d.RoomLabel, &d.PeriodStart, &d.PeriodEnd,
			&d.DueDate, &d.TotalIDR, &invoiceUserID, &payerID, &d.TenantName, &d.ConfirmedBy)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return pgx.ErrNoRows
			}
			return err
		}
		// Penyewa ownership: their claim, or a staff-recorded payment
		// on their invoice. Anything else is a plain 404 (no oracle).
		if idn.Role == dblauth.RolePenyewa && invoiceUserID != idn.UserID && payerID != idn.UserID {
			return pgx.ErrNoRows
		}
		if status != "confirmed" {
			return errReceiptNotConfirmed
		}
		if confirmedAt == nil {
			// Confirmed without a timestamp is a data inconsistency:
			// fail loudly instead of rendering a year-0001 receipt.
			return fmt.Errorf("confirmed payment %s missing confirmed_at", d.PaymentID)
		}
		d.ConfirmedAt = *confirmedAt
		// Paid-after-THIS-payment: the confirmation-time snapshot
		// (paid_after_idr, migration 0003) when present; legacy rows
		// fall back to the cumulative confirmed sum up to this
		// payment. Either way re-downloads never rewrite history
		// when later payments happen.
		if paidAfterSnap != nil {
			d.PaidAfterIDR = *paidAfterSnap
		} else if err := tx.QueryRow(r.Context(), `
			SELECT COALESCE(SUM(amount_idr),0) FROM dblessing_payments
			 WHERE tenant_id = $1 AND invoice_id = $2::uuid AND status = 'confirmed'
			   AND (confirmed_at, created_at, id) <= ($3, $4, $5::uuid)`,
			idn.TenantID(), d.InvoiceID, d.ConfirmedAt, createdAt, d.PaymentID).
			Scan(&d.PaidAfterIDR); err != nil {
			return err
		}
		d.KosName = "D'Blessing Kost"
		if err := tx.QueryRow(r.Context(), `
			SELECT COALESCE(kos_name,''), COALESCE(address,''), COALESCE(whatsapp,'')
			  FROM dblessing_settings WHERE tenant_id = $1`, idn.TenantID()).
			Scan(&d.KosName, &d.KosAddress, &d.KosWhatsapp); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			// Settings are branding, but a failed read must not mint
			// an officially-numbered receipt with silently wrong data.
			return err
		}
		if d.KosName == "" {
			d.KosName = "D'Blessing Kost"
		}
		rows, err := tx.Query(r.Context(), `
			SELECT label, amount_idr FROM dblessing_invoice_items
			 WHERE tenant_id = $1 AND invoice_id = $2::uuid ORDER BY id LIMIT 200`,
			idn.TenantID(), d.InvoiceID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var it receiptItem
			if err := rows.Scan(&it.Label, &it.Amount); err != nil {
				return err
			}
			d.Items = append(d.Items, it)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		d.ReceiptNumber = receiptNumber(d)
		d.Filename = d.ReceiptNumber + ".pdf"
		data = d
		return nil
	})
	if err != nil {
		switch {
		case errors.Is(err, errReceiptNotConfirmed):
			dblshared.WriteJSONError(w, http.StatusConflict, "receipt only for confirmed payments")
		case errors.Is(err, pgx.ErrNoRows):
			dblshared.WriteJSONError(w, http.StatusNotFound, "not found")
		default:
			slog.Error("payments receipt load failed", "tenant", idn.TenantID(), "error", err)
			dblshared.WriteJSONError(w, http.StatusInternalServerError, "internal")
		}
		return
	}
	pdfBytes, err := renderReceipt(data)
	if err != nil {
		slog.Error("payments receipt render failed", "error", err)
		dblshared.WriteJSONError(w, http.StatusInternalServerError, "internal")
		return
	}
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Disposition", safefile.Attachment(data.Filename))
	w.Header().Set("Referrer-Policy", "no-referrer")
	// Receipts carry tenant names: never shared-cache.
	w.Header().Set("Cache-Control", "private, no-store")
	// No Content-Length: global gzip middleware owns framing.
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(pdfBytes)
}

var errReceiptNotConfirmed = errors.New("receipt only for confirmed payments")

func receiptNumber(d *receiptData) string {
	ym := "000000"
	if len(d.PeriodStart) >= 7 {
		ym = d.PeriodStart[:4] + d.PeriodStart[5:7]
	}
	return "KWB-" + ym + "-" + first8Upper(d.PaymentID)
}

func first8Upper(id string) string {
	s := ""
	for _, r := range id {
		if r == '-' {
			continue
		}
		s += string(r)
		if len(s) == 8 {
			break
		}
	}
	return strings.ToUpper(s)
}

// idrDots formats integer rupiah with Indonesian thousand separators.
func idrDots(v int64) string {
	sign := ""
	if v < 0 {
		sign = "-"
		v = -v
	}
	digits := strconv.FormatInt(v, 10)
	var b strings.Builder
	b.WriteString(sign)
	for i, c := range digits {
		if i > 0 && (len(digits)-i)%3 == 0 {
			b.WriteByte('.')
		}
		b.WriteRune(c)
	}
	return b.String()
}

func methodLabelID(m string) string {
	switch m {
	case "cash":
		return "Tunai"
	case "qris":
		return "QRIS"
	case "transfer":
		return "Transfer bank"
	default:
		return "Lainnya"
	}
}

// sanitizeWinAnsi folds characters outside cp1252 (gofpdf core fonts)
// to safe substitutes so names/settings never render as garbage boxes.
func sanitizeWinAnsi(s string) string {
	r := strings.NewReplacer(
		"✓", "", "✔", "", "✗", "", "★", "", "’", "'", "‘", "'",
		"“", "\"", "”", "\"", "–", "-", "—", "-", "…", "...",
	)
	s = r.Replace(s)
	var b strings.Builder
	for _, c := range s {
		if c < 0x20 {
			continue
		}
		if c > 0xFF {
			b.WriteByte('-')
			continue
		}
		b.WriteRune(c)
	}
	return b.String()
}

func idMonthName(m time.Month) string {
	names := [12]string{"Januari", "Februari", "Maret", "April", "Mei", "Juni", "Juli", "Agustus", "September", "Oktober", "November", "Desember"}
	return names[m-1]
}

var idUnits = []string{"", "Satu", "Dua", "Tiga", "Empat", "Lima", "Enam", "Tujuh", "Delapan", "Sembilan"}

// terbilangID spells an integer amount in Indonesian words
// (Title Case), e.g. 1500000 -> "Satu Juta Lima Ratus Ribu".
func terbilangID(v int64) string {
	if v == 0 {
		return "Nol"
	}
	if v < 0 {
		return "Minus " + terbilangID(-v)
	}
	words := spellBelow1000Groups(v)
	if len(words) == 0 {
		return "Nol"
	}
	return strings.Join(words, " ")
}

func spellBelow1000Groups(v int64) []string {
	scales := []struct {
		value int64
		name  string
	}{
		{1_000_000_000_000_000_000, "Quintiliun"},
		{1_000_000_000_000_000, "Quadriliun"},
		{1_000_000_000_000, "Triliun"},
		{1_000_000_000, "Miliar"},
		{1_000_000, "Juta"},
		{1_000, "Ribu"},
	}
	var out []string
	for _, sc := range scales {
		if v >= sc.value {
			n := v / sc.value
			if sc.value == 1_000 && n == 1 {
				out = append(out, "Seribu")
			} else {
				out = append(out, spellBelow1000(n)...)
				out = append(out, sc.name)
			}
			v %= sc.value
		}
	}
	out = append(out, spellBelow1000(v)...)
	return out
}

func spellBelow1000(n int64) []string {
	if n >= 1000 {
		// Defensive: group callers pass n < 1000 by construction
		// (scales step by 1000). Never index idUnits out of range.
		return spellBelow1000Groups(n)
	}
	var out []string
	if n >= 100 {
		h := n / 100
		if h == 1 {
			out = append(out, "Seratus")
		} else {
			out = append(out, idUnits[h], "Ratus")
		}
		n %= 100
	}
	if n >= 20 {
		out = append(out, idUnits[n/10], "Puluh")
		n %= 10
	} else if n >= 12 {
		extra := []string{"Dua Belas", "Tiga Belas", "Empat Belas", "Lima Belas", "Enam Belas", "Tujuh Belas", "Delapan Belas", "Sembilan Belas"}
		out = append(out, extra[n-12])
		n = 0
	} else if n == 11 {
		out = append(out, "Sebelas")
		n = 0
	} else if n == 10 {
		out = append(out, "Sepuluh")
		n = 0
	}
	if n > 0 {
		out = append(out, idUnits[n])
	}
	return out
}

func renderReceipt(d *receiptData) ([]byte, error) {
	pdf := gofpdf.New("P", "mm", "A4", "")
	pdf.SetMargins(20, 20, 20)
	pdf.AddPage()
	pdf.SetFont("Helvetica", "B", 18)
	pdf.CellFormat(0, 10, sanitizeWinAnsi(d.KosName), "", 1, "L", false, 0, "")
	pdf.SetFont("Helvetica", "", 10)
	if d.KosAddress != "" {
		pdf.CellFormat(0, 6, sanitizeWinAnsi(d.KosAddress), "", 1, "L", false, 0, "")
	}
	if d.KosWhatsapp != "" {
		pdf.CellFormat(0, 6, "WhatsApp: "+sanitizeWinAnsi(d.KosWhatsapp), "", 1, "L", false, 0, "")
	}
	pdf.Ln(4)
	pdf.Line(20, pdf.GetY(), 190, pdf.GetY())
	pdf.Ln(6)

	pdf.SetFont("Helvetica", "B", 16)
	pdf.CellFormat(0, 9, "KWITANSI PEMBAYARAN SEWA", "", 1, "C", false, 0, "")
	pdf.SetFont("Helvetica", "", 10)
	pdf.CellFormat(0, 6, "Nomor: "+d.ReceiptNumber, "", 1, "C", false, 0, "")
	pdf.Ln(4)

	confirmedWIB := d.ConfirmedAt.In(wibLoc)
	rows := [][2]string{
		{"Diterima dari", d.TenantName},
		{"Kamar", d.RoomLabel},
		{"Periode sewa", d.PeriodStart + " s.d. " + d.PeriodEnd},
		{"Jatuh tempo", d.DueDate},
		{"Metode pembayaran", methodLabelID(d.Method)},
	}
	if d.Reference != "" {
		rows = append(rows, [2]string{"Referensi", d.Reference})
	}
	if d.ConfirmedBy != "" {
		rows = append(rows, [2]string{"Dikonfirmasi oleh", d.ConfirmedBy})
	}
	rows = append(rows,
		[2]string{"Tanggal konfirmasi", confirmedWIB.Format("02 ") + idMonthName(confirmedWIB.Month()) + confirmedWIB.Format(" 2006, 15:04 WIB")},
		[2]string{"Status", "TERKONFIRMASI"},
	)
	for _, row := range rows {
		pdf.SetFont("Helvetica", "B", 10)
		pdf.CellFormat(55, 7, sanitizeWinAnsi(row[0])+":", "", 0, "L", false, 0, "")
		pdf.SetFont("Helvetica", "", 10)
		pdf.CellFormat(0, 7, sanitizeWinAnsi(row[1]), "", 1, "L", false, 0, "")
	}
	pdf.Ln(4)

	if len(d.Items) > 0 {
		pdf.SetFont("Helvetica", "B", 12)
		pdf.CellFormat(0, 7, "Rincian tagihan", "", 1, "L", false, 0, "")
		pdf.SetFont("Helvetica", "", 10)
		for _, it := range d.Items {
			pdf.CellFormat(130, 6, sanitizeWinAnsi(it.Label), "", 0, "L", false, 0, "")
			pdf.CellFormat(0, 6, "Rp"+idrDots(it.Amount), "", 1, "R", false, 0, "")
		}
		pdf.Ln(3)
	}

	pdf.SetFont("Helvetica", "B", 14)
	pdf.CellFormat(0, 9, fmt.Sprintf("Jumlah dibayar: Rp%s", idrDots(d.AmountIDR)), "", 1, "L", false, 0, "")
	pdf.SetFont("Helvetica", "", 10)
	pdf.CellFormat(0, 6, fmt.Sprintf("Total tagihan: Rp%s    Sisa setelah pembayaran ini: Rp%s",
		idrDots(d.TotalIDR), idrDots(d.TotalIDR-d.PaidAfterIDR)), "", 1, "L", false, 0, "")
	pdf.CellFormat(0, 6, "Terbilang: # "+terbilangID(d.AmountIDR)+" Rupiah #", "", 1, "L", false, 0, "")
	pdf.Ln(10)
	pdf.SetFont("Helvetica", "I", 9)
	pdf.MultiCell(0, 5, sanitizeWinAnsi(fmt.Sprintf(
		"Dokumen elektronik ini sah tanpa tanda tangan. ID pembayaran: %s. Simpan kwitansi ini sebagai bukti pembayaran sewa %s periode %s s.d. %s.",
		d.PaymentID, d.KosName, d.PeriodStart, d.PeriodEnd)), "", "L", false)

	var buf bytes.Buffer
	if err := pdf.Output(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
