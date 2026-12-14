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
	TotalIDR      int64
	PaidAfterIDR  int64
	AmountIDR     int64
	Method        string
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
			records.WriteJSONError(w, http.StatusInternalServerError, "internal")
		}
	}()
	idn := records.RequireIdentity(w, r)
	if idn == nil {
		return
	}
	if idn.Role != clientctx.RoleOwner && idn.Role != clientctx.RoleStaff && idn.Role != dblauth.RolePenyewa {
		records.WriteJSONError(w, http.StatusForbidden, "forbidden for this role")
		return
	}
	id := chi.URLParam(r, "id")
	var data *receiptData
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		var status string
		var confirmedAt *time.Time
		var invoiceUserID, payerID string
		d := &receiptData{}
		err := tx.QueryRow(r.Context(), `
			SELECT p.id::text, p.invoice_id::text, p.amount_idr, p.method, p.status,
			       p.confirmed_at, i.room_label, i.period_start::text, i.period_end::text,
			       i.total_idr, i.paid_idr, i.user_id::text, COALESCE(p.payer_user_id::text,''),
			       u.full_name
			  FROM dblessing_payments p
			  JOIN dblessing_invoices i ON i.id = p.invoice_id AND i.tenant_id = p.tenant_id
			  JOIN dblessing_users u ON u.id = i.user_id AND u.tenant_id = i.tenant_id
			 WHERE p.id = $1::uuid AND p.tenant_id = $2`,
			id, idn.TenantID()).Scan(
			&d.PaymentID, &d.InvoiceID, &d.AmountIDR, &d.Method, &status,
			&confirmedAt, &d.RoomLabel, &d.PeriodStart, &d.PeriodEnd,
			&d.TotalIDR, &d.PaidAfterIDR, &invoiceUserID, &payerID, &d.TenantName)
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
		if confirmedAt != nil {
			d.ConfirmedAt = *confirmedAt
		}
		d.KosName = "D'Blessing Kost"
		_ = tx.QueryRow(r.Context(), `
			SELECT COALESCE(kos_name,''), COALESCE(address,''), COALESCE(whatsapp,'')
			  FROM dblessing_settings WHERE tenant_id = $1`, idn.TenantID()).
			Scan(&d.KosName, &d.KosAddress, &d.KosWhatsapp)
		if d.KosName == "" {
			d.KosName = "D'Blessing Kost"
		}
		rows, err := tx.Query(r.Context(), `
			SELECT label, amount_idr FROM dblessing_invoice_items
			 WHERE tenant_id = $1 AND invoice_id = $2::uuid ORDER BY id`,
			idn.TenantID(), d.InvoiceID)
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var it receiptItem
				if err := rows.Scan(&it.Label, &it.Amount); err == nil {
					d.Items = append(d.Items, it)
				}
			}
		}
		d.ReceiptNumber = receiptNumber(d)
		d.Filename = d.ReceiptNumber + ".pdf"
		data = d
		return nil
	})
	if err != nil {
		switch {
		case errors.Is(err, errReceiptNotConfirmed):
			records.WriteJSONError(w, http.StatusConflict, "receipt only for confirmed payments")
		case errors.Is(err, pgx.ErrNoRows):
			records.WriteJSONError(w, http.StatusNotFound, "not found")
		default:
			slog.Error("payments receipt load failed", "tenant", idn.TenantID(), "error", err)
			records.WriteJSONError(w, http.StatusInternalServerError, "internal")
		}
		return
	}
	pdfBytes, err := renderReceipt(data)
	if err != nil {
		slog.Error("payments receipt render failed", "error", err)
		records.WriteJSONError(w, http.StatusInternalServerError, "internal")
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
		{"Metode pembayaran", methodLabelID(d.Method)},
		{"Tanggal konfirmasi", confirmedWIB.Format("02 ") + idMonthName(confirmedWIB.Month()) + confirmedWIB.Format(" 2006, 15:04 WIB")},
		{"Status", "TERKONFIRMASI"},
	}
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
