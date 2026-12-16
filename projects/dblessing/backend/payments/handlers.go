package payments

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/davinakmalyasha/agents-proxy/internal/features/shared/records"
	dblauth "github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/auth"
	dblshared "github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/shared"
)

// staffRecord confirms a payment immediately (cash handed over the
// desk, QRIS verified on the spot). Staff session only.
func (h *handler) staffRecord(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireStaffSession(w, r)
	if idn == nil {
		return
	}
	var req recordReq
	if !dblshared.DecodeStrict(w, r, &req) {
		return
	}
	if msg := validateRecordReq(&req); msg != "" {
		dblshared.WriteJSONError(w, http.StatusBadRequest, msg)
		return
	}
	var proofID *string
	if strings.TrimSpace(req.ProofDocumentID) != "" {
		v := strings.TrimSpace(req.ProofDocumentID)
		proofID = &v
	}
	var out paymentResp
	deduped := false
	var notifyUID, notifyTitle, notifyBody, notifyTag string
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		total, paid, status, invUser, err := lockInvoiceForPayment(r.Context(), tx, idn.TenantID(), req.InvoiceID)
		if err != nil {
			return err
		}
		if status == "void" {
			return errInvoiceVoid
		}
		// Dedupe BEFORE the remaining-balance guard: retrying a
		// successful FULL payment must return the original record,
		// not "exceeds remaining Rp0" (same ordering fix as the
		// agent record_rent_payment tool).
		if key := strings.TrimSpace(req.IdempotencyKey); key != "" {
			existing, derr := scanPayment(tx.QueryRow(r.Context(), `
				SELECT `+paymentCols+` `+paymentJoin+`
				 WHERE p.tenant_id = $1 AND p.idempotency_key = $2 LIMIT 1`,
				idn.TenantID(), key))
			if derr == nil {
				if existing.InvoiceID != req.InvoiceID || existing.AmountIDR != req.AmountIDR || existing.Status != "confirmed" {
					return errIdempotencyMismatch
				}
				out = existing
				deduped = true
				return nil
			} else if !errors.Is(derr, pgx.ErrNoRows) {
				return derr
			}
		}
		if proofID != nil {
			// Same document discipline as claims: the proof must be
			// a payment_proof owned by the invoice tenant or by the
			// recording staff member. Desk uploads with no invoice
			// are owned by the uploading staff member and may be
			// attached by ANY active staff/owner of the same tenant
			// (hand-off between shifts).
			var docKind, uploadedBy string
			var docOwner *string
			err := tx.QueryRow(r.Context(), `
				SELECT kind, owner_user_id::text, uploaded_by FROM dblessing_documents
				 WHERE id = $1::uuid AND tenant_id = $2 AND deleted_at IS NULL`,
				*proofID, idn.TenantID()).Scan(&docKind, &docOwner, &uploadedBy)
			if errors.Is(err, pgx.ErrNoRows) {
				return errProofNotOwned
			}
			if err != nil {
				return err
			}
			allowed := docKind == "payment_proof" && docOwner != nil &&
				(*docOwner == invUser || *docOwner == idn.UserID)
			if docKind == "payment_proof" && !allowed {
				if _, perr := uuid.Parse(uploadedBy); perr == nil {
					var staffUpload bool
					if qerr := tx.QueryRow(r.Context(), `
						SELECT EXISTS(SELECT 1 FROM dblessing_users
						 WHERE id = $1::uuid AND tenant_id = $2
						   AND role IN ('owner','pegawai') AND is_active)`,
						uploadedBy, idn.TenantID()).Scan(&staffUpload); qerr != nil {
						return qerr
					}
					allowed = staffUpload
				}
			}
			if !allowed {
				return errProofNotOwned
			}
		}
		if req.AmountIDR > total-paid {
			return errExceedsRemaining
		}
		p, wasDeduped, err := insertPayment(tx, r, idn, idn.TenantID(), &req, "confirmed", nil, proofID, paid)
		if err != nil {
			return err
		}
		out = p
		deduped = wasDeduped
		if !wasDeduped {
			if _, err := tx.Exec(r.Context(), `
				UPDATE dblessing_invoices SET paid_idr = paid_idr + $3, updated_at = now()
				 WHERE id = $1::uuid AND tenant_id = $2`, req.InvoiceID, idn.TenantID(), req.AmountIDR); err != nil {
				return err
			}
			notifyUID = invUser
			notifyTitle = "Pembayaran tercatat"
			notifyBody = fmt.Sprintf("Pembayaran Rp%s untuk %s periode %s telah dikonfirmasi. Terima kasih!", idrDots(p.AmountIDR), p.RoomLabel, p.PeriodStart)
			notifyTag = "payment:" + p.ID + ":recorded"
			if err := dblshared.InsertNotification(r.Context(), tx, idn.TenantID(), notifyUID, "payment",
				notifyTitle, notifyBody, "/penghuni/pembayaran", notifyTag); err != nil {
				return err
			}
			return dblshared.WriteAudit(r, tx, idn, "payment.record", "payment", out.ID, nil, out)
		}
		return nil
	})
	if err != nil {
		writePaymentErr(w, err)
		return
	}
	if notifyUID != "" {
		dblshared.DispatchPush(r.Context(), h.pool, idn.TenantID(), []dblshared.PushJob{{
			UserID: notifyUID, Title: notifyTitle,
			Body: "Pembayaran Anda telah dikonfirmasi. Buka portal untuk detail.",
			URL:  "/penghuni/pembayaran", Tag: notifyTag,
		}})
	}
	code := http.StatusCreated
	if deduped {
		code = http.StatusOK
	}
	records.WriteJSON(w, code, out)
}

var errProofNotOwned = errors.New("proof document not owned by payer")

// claim submits a tenant payment claim (pending + proof). Pending
// claims do not reduce the balance until staff approve.
func (h *handler) claim(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireIdentity(w, r)
	if idn == nil {
		return
	}
	if idn.Role != dblauth.RolePenyewa {
		dblshared.WriteJSONError(w, http.StatusForbidden, "penyewa session required")
		return
	}
	var req recordReq
	if !dblshared.DecodeStrict(w, r, &req) {
		return
	}
	if msg := validateRecordReq(&req); msg != "" {
		dblshared.WriteJSONError(w, http.StatusBadRequest, msg)
		return
	}
	if strings.TrimSpace(req.ProofDocumentID) == "" {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "proof_document_id required for claims")
		return
	}
	proofID := strings.TrimSpace(req.ProofDocumentID)
	var out paymentResp
	deduped := false
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		total, paid, status, invUser, err := lockInvoiceForPayment(r.Context(), tx, idn.TenantID(), req.InvoiceID)
		if err != nil {
			return err
		}
		if invUser != idn.UserID {
			return errInvoiceNotFound
		}
		if status == "void" {
			return errInvoiceVoid
		}
		// Balance guard runs AFTER insertPayment's dedupe (below):
		// a retry of a successful FULL claim must return the
		// original pending record, not 400. Returning the error
		// still rolls the TX back, discarding the fresh insert.
		var docOwner *string
		var docKind string
		err = tx.QueryRow(r.Context(), `
			SELECT kind, owner_user_id::text FROM dblessing_documents
			 WHERE id = $1::uuid AND tenant_id = $2 AND deleted_at IS NULL`,
			proofID, idn.TenantID()).Scan(&docKind, &docOwner)
		if errors.Is(err, pgx.ErrNoRows) {
			return errProofNotOwned
		}
		if err != nil {
			return err
		}
		if docKind != "payment_proof" || docOwner == nil || *docOwner != idn.UserID {
			return errProofNotOwned
		}
		pid := proofID
		payer := idn.UserID
		p, wasDeduped, err := insertPayment(tx, r, idn, idn.TenantID(), &req, "pending", &payer, &pid, 0)
		if err != nil {
			return err
		}
		if !wasDeduped && req.AmountIDR > total-paid {
			return errExceedsRemaining
		}
		out = p
		deduped = wasDeduped
		if !wasDeduped {
			return dblshared.WriteAudit(r, tx, idn, "payment.claim", "payment", out.ID, nil, out)
		}
		return nil
	})
	if err != nil {
		writePaymentErr(w, err)
		return
	}
	code := http.StatusCreated
	if deduped {
		code = http.StatusOK
	}
	records.WriteJSON(w, code, out)
}

// approve confirms a pending claim. Outstanding is RECHECKED under
// lock: another confirmed payment may have taken the balance.
func (h *handler) approve(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireStaffSession(w, r)
	if idn == nil {
		return
	}
	id := chi.URLParam(r, "id")
	var out paymentResp
	var notifyUID, notifyTag string
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		var invoiceID string
		var amount int64
		err := tx.QueryRow(r.Context(), `
			SELECT invoice_id::text, amount_idr FROM dblessing_payments
			 WHERE id = $1::uuid AND tenant_id = $2`, id, idn.TenantID()).Scan(&invoiceID, &amount)
		if errors.Is(err, pgx.ErrNoRows) {
			return pgx.ErrNoRows
		}
		if err != nil {
			return err
		}
		total, paid, invStatus, invUser, err := lockInvoiceForPayment(r.Context(), tx, idn.TenantID(), invoiceID)
		if err != nil {
			return err
		}
		if invStatus == "void" {
			return errInvoiceVoid
		}
		before, err := scanPayment(tx.QueryRow(r.Context(),
			"SELECT "+paymentCols+" "+paymentJoin+" WHERE p.id = $1::uuid AND p.tenant_id = $2 FOR UPDATE OF p",
			id, idn.TenantID()))
		if err != nil {
			return err
		}
		// Money math uses the LOCKED payment row, not the unlocked
		// first read (which only located the invoice).
		amount = before.AmountIDR
		invoiceID = before.InvoiceID
		if before.Status != "pending" {
			return errPaymentNotPending
		}
		if amount > total-paid {
			return errExceedsRemaining
		}
		if _, err := tx.Exec(r.Context(), `
			UPDATE dblessing_payments
			   SET status = 'confirmed', confirmed_by = $3, confirmed_at = now(), updated_at = now(),
			       paid_after_idr = $4
			 WHERE id = $1::uuid AND tenant_id = $2`, id, idn.TenantID(), idn.UserID, paid+amount); err != nil {
			return err
		}
		if _, err := tx.Exec(r.Context(), `
			UPDATE dblessing_invoices SET paid_idr = paid_idr + $3, updated_at = now()
			 WHERE id = $1::uuid AND tenant_id = $2`, invoiceID, idn.TenantID(), amount); err != nil {
			return err
		}
		after, err := scanPayment(tx.QueryRow(r.Context(),
			"SELECT "+paymentCols+" "+paymentJoin+" WHERE p.id = $1::uuid AND p.tenant_id = $2",
			id, idn.TenantID()))
		if err != nil {
			return err
		}
		out = after
		notifyUID = invUser
		if before.PayerUserID != nil && *before.PayerUserID != "" {
			notifyUID = *before.PayerUserID
		}
		notifyTag = "payment:" + id + ":approved"
		notifyBody := fmt.Sprintf("Pembayaran Rp%s untuk %s periode %s telah dikonfirmasi. Terima kasih!", idrDots(amount), after.RoomLabel, after.PeriodStart)
		if err := dblshared.InsertNotification(r.Context(), tx, idn.TenantID(), notifyUID, "payment",
			"Pembayaran dikonfirmasi", notifyBody, "/penghuni/pembayaran", notifyTag); err != nil {
			return err
		}
		return dblshared.WriteAudit(r, tx, idn, "payment.approve", "payment", id, before, after)
	})
	if err != nil {
		writePaymentErr(w, err)
		return
	}
	if notifyUID != "" {
		dblshared.DispatchPush(r.Context(), h.pool, idn.TenantID(), []dblshared.PushJob{{
			UserID: notifyUID, Title: "Pembayaran dikonfirmasi",
			Body: "Pembayaran Anda telah dikonfirmasi. Buka portal untuk detail.",
			URL:  "/penghuni/pembayaran", Tag: notifyTag,
		}})
	}
	records.WriteJSON(w, http.StatusOK, out)
}

type declineReq struct {
	Reason string `json:"reason"`
}

func (h *handler) decline(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireStaffSession(w, r)
	if idn == nil {
		return
	}
	id := chi.URLParam(r, "id")
	var req declineReq
	if !dblshared.DecodeStrict(w, r, &req) {
		return
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" || len(reason) > 1000 {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "reason required (max 1000 chars)")
		return
	}
	var out paymentResp
	var notifyUID, notifyTag string
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		before, err := scanPayment(tx.QueryRow(r.Context(),
			"SELECT "+paymentCols+" "+paymentJoin+" WHERE p.id = $1::uuid AND p.tenant_id = $2 FOR UPDATE OF p",
			id, idn.TenantID()))
		if err != nil {
			return err
		}
		if before.Status != "pending" {
			return errPaymentNotPending
		}
		if before.PayerUserID != nil && *before.PayerUserID != "" {
			notifyUID = *before.PayerUserID
			notifyTag = "payment:" + id + ":declined"
			body := fmt.Sprintf("Klaim pembayaran Rp%s untuk %s ditolak: %s. Hubungi pengelola bila ada pertanyaan.", idrDots(before.AmountIDR), before.RoomLabel, reason)
			if err := dblshared.InsertNotification(r.Context(), tx, idn.TenantID(), notifyUID, "payment",
				"Klaim pembayaran ditolak", body, "/penghuni/pembayaran", notifyTag); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(r.Context(), `
			UPDATE dblessing_payments
			   SET status = 'declined', declined_reason = $3, confirmed_by = $4, updated_at = now()
			 WHERE id = $1::uuid AND tenant_id = $2`, id, idn.TenantID(), reason, idn.UserID); err != nil {
			return err
		}
		after, err := scanPayment(tx.QueryRow(r.Context(),
			"SELECT "+paymentCols+" "+paymentJoin+" WHERE p.id = $1::uuid AND p.tenant_id = $2",
			id, idn.TenantID()))
		if err != nil {
			return err
		}
		out = after
		return dblshared.WriteAudit(r, tx, idn, "payment.decline", "payment", id, before, after)
	})
	if err != nil {
		writePaymentErr(w, err)
		return
	}
	if notifyUID != "" {
		dblshared.DispatchPush(r.Context(), h.pool, idn.TenantID(), []dblshared.PushJob{{
			UserID: notifyUID, Title: "Klaim pembayaran ditolak",
			Body: "Klaim pembayaran Anda ditolak. Buka portal untuk detail.",
			URL:  "/penghuni/pembayaran", Tag: notifyTag,
		}})
	}
	records.WriteJSON(w, http.StatusOK, out)
}

type voidReq struct {
	Reason  string  `json:"reason"`
	MFACode *string `json:"mfa_code"`
}

// voidPayment reverses a CONFIRMED payment (owner + step-up). The
// invoice paid total decrements in the same transaction.
func (h *handler) voidPayment(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireStaffOwner(w, r)
	if idn == nil {
		return
	}
	id := chi.URLParam(r, "id")
	var req voidReq
	if r.ContentLength > 0 {
		if !dblshared.DecodeStrict(w, r, &req) {
			return
		}
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "reason required for void")
		return
	}
	code := ""
	if req.MFACode != nil {
		code = *req.MFACode
	}
	if !dblshared.RequireStepUp(h.auth, w, r, idn, code) {
		return
	}
	var out paymentResp
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		var invoiceID string
		var amount int64
		err := tx.QueryRow(r.Context(), `
			SELECT invoice_id::text, amount_idr FROM dblessing_payments
			 WHERE id = $1::uuid AND tenant_id = $2`, id, idn.TenantID()).Scan(&invoiceID, &amount)
		if errors.Is(err, pgx.ErrNoRows) {
			return pgx.ErrNoRows
		}
		if err != nil {
			return err
		}
		_, paid, _, _, err := lockInvoiceForPayment(r.Context(), tx, idn.TenantID(), invoiceID)
		if err != nil {
			return err
		}
		before, err := scanPayment(tx.QueryRow(r.Context(),
			"SELECT "+paymentCols+" "+paymentJoin+" WHERE p.id = $1::uuid AND p.tenant_id = $2 FOR UPDATE OF p",
			id, idn.TenantID()))
		if err != nil {
			return err
		}
		if before.Status != "confirmed" {
			return errPaymentNotConfirmed
		}
		// Money math uses the LOCKED payment row (amounts are
		// immutable today, but mirror approve's discipline so the
		// invariant does not depend on that accident).
		amount = before.AmountIDR
		if paid < amount {
			return errInconsistentPaid
		}
		if _, err := tx.Exec(r.Context(), `
			UPDATE dblessing_payments SET status = 'voided', void_reason = $3, updated_at = now()
			 WHERE id = $1::uuid AND tenant_id = $2`, id, idn.TenantID(), reason); err != nil {
			return err
		}
		if _, err := tx.Exec(r.Context(), `
			UPDATE dblessing_invoices SET paid_idr = paid_idr - $3, updated_at = now()
			 WHERE id = $1::uuid AND tenant_id = $2`, invoiceID, idn.TenantID(), amount); err != nil {
			return err
		}
		after, err := scanPayment(tx.QueryRow(r.Context(),
			"SELECT "+paymentCols+" "+paymentJoin+" WHERE p.id = $1::uuid AND p.tenant_id = $2",
			id, idn.TenantID()))
		if err != nil {
			return err
		}
		out = after
		return dblshared.WriteAudit(r, tx, idn, "payment.void", "payment", id, before, map[string]any{"payment": after, "reason": reason})
	})
	if err != nil {
		writePaymentErr(w, err)
		return
	}
	records.WriteJSON(w, http.StatusOK, out)
}

var (
	errPaymentNotPending   = errors.New("payment is not pending")
	errPaymentNotConfirmed = errors.New("payment is not confirmed")
	errInconsistentPaid    = errors.New("invoice paid total is inconsistent")
)

func writePaymentErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errInvoiceNotFound):
		dblshared.WriteJSONError(w, http.StatusNotFound, "not found")
	case errors.Is(err, pgx.ErrNoRows):
		dblshared.WriteJSONError(w, http.StatusNotFound, "not found")
	case errors.Is(err, errInvoiceVoid):
		dblshared.WriteJSONError(w, http.StatusConflict, "invoice is void")
	case errors.Is(err, errExceedsRemaining):
		dblshared.WriteJSONError(w, http.StatusBadRequest, "amount exceeds remaining balance")
	case errors.Is(err, errIdempotencyMismatch):
		dblshared.WriteJSONError(w, http.StatusConflict, "idempotency key already used for a different payment")
	case errors.Is(err, errProofNotOwned):
		dblshared.WriteJSONError(w, http.StatusBadRequest, "proof_document_id invalid")
	case errors.Is(err, errPaymentNotPending):
		dblshared.WriteJSONError(w, http.StatusConflict, "payment is not pending")
	case errors.Is(err, errPaymentNotConfirmed):
		dblshared.WriteJSONError(w, http.StatusConflict, "payment is not confirmed")
	case errors.Is(err, errInconsistentPaid):
		dblshared.WriteJSONError(w, http.StatusConflict, "invoice paid total is inconsistent")
	default:
		if msg := validationMsg(err); msg != "" {
			dblshared.WriteJSONError(w, http.StatusBadRequest, msg)
			return
		}
		dblshared.WriteJSONError(w, http.StatusInternalServerError, "internal")
	}
}
