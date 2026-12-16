package invoices

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jung-kurt/gofpdf"

	"github.com/davinakmalyasha/agents-proxy/internal/features/shared/records"
	"github.com/davinakmalyasha/agents-proxy/internal/safefile"
	dblshared "github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/shared"
)

// Whole-invoice PDF (M8): the TAGIHAN document, mirroring the payment
// receipt renderer (on-demand, session-authorized, no storage).
// Staff see any invoice; penyewa only their own (404 otherwise).

func (h *handler) invoicePDF(w http.ResponseWriter, r *http.Request) {
	defer func() {
		if rec := recover(); rec != nil {
			slog.Error("invoices pdf: render panic", "error", rec)
			dblshared.WriteJSONError(w, http.StatusInternalServerError, "internal")
		}
	}()
	idn := h.requireRead(w, r)
	if idn == nil {
		return
	}
	id := chi.URLParam(r, "id")
	var inv *invoiceResp
	var kosName, kosAddress, kosWhatsapp string
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		got, err := scanInvoice(tx.QueryRow(r.Context(),
			"SELECT "+invoiceCols+" "+invoiceJoin+" WHERE i.id = $1::uuid AND i.tenant_id = $2",
			id, idn.TenantID()))
		if err != nil {
			return err
		}
		if idn.Role == "penyewa" && got.UserID != idn.UserID {
			return pgx.ErrNoRows
		}
		rows, err := tx.Query(r.Context(), `
			SELECT label, amount_idr FROM dblessing_invoice_items
			 WHERE tenant_id = $1 AND invoice_id = $2::uuid ORDER BY created_at, id LIMIT 200`,
			idn.TenantID(), id)
		if err != nil {
			return err
		}
		defer rows.Close()
		got.Items = []invoiceItem{}
		for rows.Next() {
			var it invoiceItem
			if err := rows.Scan(&it.Label, &it.AmountIDR); err != nil {
				return err
			}
			got.Items = append(got.Items, it)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		kosName = "D'Blessing Kost"
		if err := tx.QueryRow(r.Context(), `
			SELECT COALESCE(kos_name,''), COALESCE(address,''), COALESCE(whatsapp,'')
			  FROM dblessing_settings WHERE tenant_id = $1`, idn.TenantID()).
			Scan(&kosName, &kosAddress, &kosWhatsapp); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if kosName == "" {
			kosName = "D'Blessing Kost"
		}
		inv = &got
		return nil
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			dblshared.WriteJSONError(w, http.StatusNotFound, "not found")
			return
		}
		slog.Error("invoices pdf load failed", "tenant", idn.TenantID(), "error", err)
		dblshared.WriteJSONError(w, http.StatusInternalServerError, "internal")
		return
	}
	pdfBytes, err := renderInvoicePDF(inv, kosName, kosAddress, kosWhatsapp)
	if err != nil {
		slog.Error("invoices pdf render failed", "error", err)
		dblshared.WriteJSONError(w, http.StatusInternalServerError, "internal")
		return
	}
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Disposition", safefile.Attachment(invoiceDocNumber(inv)+".pdf"))
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(pdfBytes)
}

func invoiceDocNumber(inv *invoiceResp) string {
	ym := "000000"
	if len(inv.PeriodStart) >= 7 {
		ym = inv.PeriodStart[:4] + inv.PeriodStart[5:7]
	}
	s := ""
	for _, c := range inv.ID {
		if c == '-' {
			continue
		}
		s += string(c)
		if len(s) == 8 {
			break
		}
	}
	return "TGH-" + ym + "-" + strings.ToUpper(s)
}

func invoiceStatusLabelID(s string) string {
	switch s {
	case "paid":
		return "Lunas"
	case "partial":
		return "Sebagian terbayar"
	case "void":
		return "Dibatalkan"
	default:
		return "Belum bayar"
	}
}

// idrDotsInvoice formats integer rupiah with Indonesian separators.
func idrDotsInvoice(v int64) string {
	s := strconv.FormatInt(v, 10)
	neg := strings.HasPrefix(s, "-")
	if neg {
		s = s[1:]
	}
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte('.')
		}
		b.WriteByte(byte(c))
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}

// sanitizeWinAnsiInvoice folds characters outside cp1252 to safe
// substitutes (mirrors payments/receipt.go).
func sanitizeWinAnsiInvoice(s string) string {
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

func renderInvoicePDF(inv *invoiceResp, kosName, kosAddress, kosWhatsapp string) ([]byte, error) {
	pdf := gofpdf.New("P", "mm", "A4", "")
	pdf.SetMargins(20, 20, 20)
	pdf.AddPage()
	pdf.SetFont("Helvetica", "B", 18)
	pdf.CellFormat(0, 10, sanitizeWinAnsiInvoice(kosName), "", 1, "L", false, 0, "")
	pdf.SetFont("Helvetica", "", 10)
	if kosAddress != "" {
		pdf.CellFormat(0, 6, sanitizeWinAnsiInvoice(kosAddress), "", 1, "L", false, 0, "")
	}
	if kosWhatsapp != "" {
		pdf.CellFormat(0, 6, "WhatsApp: "+sanitizeWinAnsiInvoice(kosWhatsapp), "", 1, "L", false, 0, "")
	}
	pdf.Ln(4)
	pdf.Line(20, pdf.GetY(), 190, pdf.GetY())
	pdf.Ln(6)

	pdf.SetFont("Helvetica", "B", 16)
	pdf.CellFormat(0, 9, "TAGIHAN SEWA", "", 1, "C", false, 0, "")
	pdf.SetFont("Helvetica", "", 10)
	pdf.CellFormat(0, 6, "Nomor: "+invoiceDocNumber(inv), "", 1, "C", false, 0, "")
	pdf.Ln(4)

	rows := [][2]string{
		{"Ditagihkan kepada", inv.FullName},
		{"Kamar", inv.RoomLabel},
		{"Periode sewa", inv.PeriodStart + " s.d. " + inv.PeriodEnd},
		{"Jatuh tempo", inv.DueDate},
		{"Status pembayaran", invoiceStatusLabelID(inv.PaymentStatus)},
	}
	if inv.PaymentStatus == "void" && inv.VoidReason != "" {
		rows = append(rows, [2]string{"Alasan pembatalan", inv.VoidReason})
	}
	for _, row := range rows {
		pdf.SetFont("Helvetica", "B", 10)
		pdf.CellFormat(55, 7, sanitizeWinAnsiInvoice(row[0])+":", "", 0, "L", false, 0, "")
		pdf.SetFont("Helvetica", "", 10)
		pdf.CellFormat(0, 7, sanitizeWinAnsiInvoice(row[1]), "", 1, "L", false, 0, "")
	}
	pdf.Ln(4)

	if len(inv.Items) > 0 {
		pdf.SetFont("Helvetica", "B", 12)
		pdf.CellFormat(0, 7, "Rincian tagihan", "", 1, "L", false, 0, "")
		pdf.SetFont("Helvetica", "", 10)
		for _, it := range inv.Items {
			pdf.CellFormat(130, 6, sanitizeWinAnsiInvoice(it.Label), "", 0, "L", false, 0, "")
			pdf.CellFormat(0, 6, "Rp"+idrDotsInvoice(it.AmountIDR), "", 1, "R", false, 0, "")
		}
		pdf.Ln(3)
	}

	pdf.SetFont("Helvetica", "B", 12)
	pdf.CellFormat(0, 8, fmt.Sprintf("Total tagihan: Rp%s", idrDotsInvoice(inv.TotalIDR)), "", 1, "L", false, 0, "")
	pdf.SetFont("Helvetica", "", 10)
	pdf.CellFormat(0, 6, fmt.Sprintf("Terbayar: Rp%s    Sisa: Rp%s",
		idrDotsInvoice(inv.PaidIDR), idrDotsInvoice(inv.RemainingIDR)), "", 1, "L", false, 0, "")
	pdf.Ln(10)
	pdf.SetFont("Helvetica", "I", 9)
	footerAction := "Bayar tepat nominal sisa tagihan, lalu kirimkan bukti transfer Anda melalui portal penghuni."
	switch inv.PaymentStatus {
	case "void":
		footerAction = "Tagihan ini sudah dibatalkan — tidak perlu dibayar."
	case "paid":
		footerAction = "Tagihan ini sudah lunas — tidak ada sisa yang harus dibayar."
	}
	pdf.MultiCell(0, 5, sanitizeWinAnsiInvoice(fmt.Sprintf(
		"Dokumen elektronik ini sah tanpa tanda tangan. ID tagihan: %s. %s",
		inv.ID, footerAction)), "", "L", false)

	var buf bytes.Buffer
	if err := pdf.Output(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
