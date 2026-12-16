// Package payments owns rent money movement for D'Blessing.
//
// Invariants (the whole feature exists to keep these):
//   - Only CONFIRMED payments increment invoices.paid_idr, always
//     inside the same transaction as the payment row, under the
//     invoice row lock, never beyond the remaining balance.
//   - Tenant claims are PENDING with proof; staff approve (recheck
//     remaining under lock) or decline with a reason. Staff cash
//     records are confirmed immediately.
//   - Idempotency keys make retried submits safe (unique partial
//     index + dedupe readback).
//   - Corrections are voids (owner + step-up), never edits/deletes:
//     a voided confirmed payment decrements paid_idr in the same TX.
//
// Proof files live in a PRIVATE storage bucket; downloads stream
// through this handler after role/ownership checks. Storage is
// unconfigured until SUPABASE_URL + SUPABASE_STORAGE_KEY are set —
// uploads then fail 503 honestly instead of pretending.
package payments

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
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
	dblauth "github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/auth"
	dblshared "github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/shared"
)

const featureName = "payments"

func init() { Register() }

// Register registers the payments feature.
func Register() {
	features.RegisterProject("dblessing", "property", features.Feature{
		Name:          featureName,
		VerticalSlugs: []string{"property"},
		Routes:        routes,
	})
}

func routes(r chi.Router, deps features.BuilderDeps) {
	h := &handler{pool: deps.Pool, auth: deps.Auth}
	r.Post("/proofs", h.uploadProof)
	r.Get("/proofs/{id}", records.WithValidID(h.downloadProof))
	r.Get("/{id}/receipt", records.WithValidID(h.receipt))
	r.Get("/", h.list)
	r.Post("/staff", h.staffRecord)
	r.Post("/claims", h.claim)
	r.Post("/{id}/approve", records.WithValidID(h.approve))
	r.Post("/{id}/decline", records.WithValidID(h.decline))
	r.Post("/{id}/void", records.WithValidID(h.voidPayment))
}

type handler struct {
	pool *pgxpool.Pool
	auth *authapi.Auth
}

/* ------------------------- proof storage ------------------------- */

// ProofStorage abstracts the private proof bucket. Tests substitute
// an in-memory fake via the package var below.
type ProofStorage interface {
	Configured() bool
	Put(ctx context.Context, path, contentType string, data []byte) error
	Get(ctx context.Context, path string) ([]byte, string, error)
	Delete(ctx context.Context, path string) error
}

var errProofNotFound = errors.New("proof not found")
var errStorageUnavailable = errors.New("proof storage unavailable")

type unconfiguredStorage struct{}

func (unconfiguredStorage) Configured() bool { return false }
func (unconfiguredStorage) Put(context.Context, string, string, []byte) error {
	return errStorageUnavailable
}
func (unconfiguredStorage) Get(context.Context, string) ([]byte, string, error) {
	return nil, "", errStorageUnavailable
}
func (unconfiguredStorage) Delete(context.Context, string) error {
	return errStorageUnavailable
}

type supabaseStorage struct {
	baseURL string
	key     string
	bucket  string
	client  *http.Client
}

func (s *supabaseStorage) Configured() bool { return s.baseURL != "" && s.key != "" }

func (s *supabaseStorage) url(path string) string {
	return strings.TrimRight(s.baseURL, "/") + "/storage/v1/object/" + s.bucket + "/" + path
}

func (s *supabaseStorage) Put(ctx context.Context, path, contentType string, data []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, s.url(path), bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("apikey", s.key)
	req.Header.Set("Authorization", "Bearer "+s.key)
	req.Header.Set("Content-Type", contentType)
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("storage put status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

func (s *supabaseStorage) Delete(ctx context.Context, path string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, s.url(path), nil)
	if err != nil {
		return err
	}
	req.Header.Set("apikey", s.key)
	req.Header.Set("Authorization", "Bearer "+s.key)
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil // already gone: cleanup is idempotent
	}
	if resp.StatusCode >= 300 {
		return fmt.Errorf("storage delete status %d", resp.StatusCode)
	}
	return nil
}

func (s *supabaseStorage) Get(ctx context.Context, path string) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.url(path), nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("apikey", s.key)
	req.Header.Set("Authorization", "Bearer "+s.key)
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, "", errProofNotFound
	}
	if resp.StatusCode >= 300 {
		return nil, "", fmt.Errorf("storage get status %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 11<<20))
	if err != nil {
		return nil, "", err
	}
	return data, resp.Header.Get("Content-Type"), nil
}

var (
	proofStorageOnce sync.Once
	proofStorageInst ProofStorage
	// proofStorageOverride lets same-package tests inject a fake.
	proofStorageOverride ProofStorage
)

func storage() ProofStorage {
	if proofStorageOverride != nil {
		return proofStorageOverride
	}
	proofStorageOnce.Do(func() {
		base := strings.TrimSpace(os.Getenv("SUPABASE_URL"))
		key := strings.TrimSpace(os.Getenv("SUPABASE_STORAGE_KEY"))
		bucket := strings.TrimSpace(os.Getenv("PROOFS_BUCKET"))
		if bucket == "" {
			bucket = "dblessing-proofs"
		}
		if base == "" || key == "" {
			proofStorageInst = unconfiguredStorage{}
			return
		}
		proofStorageInst = &supabaseStorage{
			baseURL: base, key: key, bucket: bucket,
			client: &http.Client{Timeout: 30 * time.Second},
		}
	})
	return proofStorageInst
}

/* --------------------------- proof files --------------------------- */

const maxProofBytes = 5 << 20

var proofExtByType = map[string]string{
	"image/jpeg":      ".jpg",
	"image/png":       ".png",
	"image/webp":      ".webp",
	"application/pdf": ".pdf",
}

type documentResp struct {
	ID               string `json:"id"`
	Kind             string `json:"kind"`
	ContentType      string `json:"content_type"`
	SizeBytes        int64  `json:"size_bytes"`
	OriginalFilename string `json:"original_filename"`
	CreatedAt        string `json:"created_at"`
}

func (h *handler) uploadProof(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireIdentity(w, r)
	if idn == nil {
		return
	}
	if idn.Role != clientctx.RoleOwner && idn.Role != clientctx.RoleStaff && idn.Role != dblauth.RolePenyewa {
		dblshared.WriteJSONError(w, http.StatusForbidden, "forbidden for this role")
		return
	}
	store := storage()
	if !store.Configured() {
		dblshared.WriteJSONError(w, http.StatusServiceUnavailable, "bukti pembayaran belum dikonfigurasi")
		return
	}
	if err := r.ParseMultipartForm(maxProofBytes + (1 << 20)); err != nil {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid multipart form")
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "file field required")
		return
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxProofBytes+1))
	if err != nil {
		dblshared.WriteJSONError(w, http.StatusInternalServerError, "internal")
		return
	}
	if len(data) == 0 {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "file empty")
		return
	}
	if int64(len(data)) > maxProofBytes {
		dblshared.WriteJSONError(w, http.StatusRequestEntityTooLarge, "file too large (max 5MB)")
		return
	}
	sniffLen := min(len(data), 512)
	contentType := http.DetectContentType(data[:sniffLen])
	ext, ok := proofExtByType[contentType]
	if !ok {
		dblshared.WriteJSONError(w, http.StatusBadRequest, "tipe file tidak didukung (jpg/png/webp/pdf)")
		return
	}
	invoiceID := strings.TrimSpace(r.FormValue("invoice_id"))
	// Ownership is validated BEFORE storage.Put: uploading against a
	// foreign/nonexistent invoice must not orphan objects in the
	// private bucket. (The insert TX below re-checks under lock.)
	var ownerUserID, leaseID *string
	if invoiceID != "" {
		if _, err := uuid.Parse(invoiceID); err != nil {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid invoice_id")
			return
		}
		var invUser, invLease string
		found := false
		err := records.WithTenantRead(r.Context(), h.pool, idn.TenantID(), `
			SELECT user_id::text, lease_id::text FROM dblessing_invoices
			 WHERE id = $1::uuid AND tenant_id = $2`,
			[]any{invoiceID, idn.TenantID()},
			func(rows pgx.Rows) error {
				if !rows.Next() {
					return rows.Err()
				}
				found = true
				return rows.Scan(&invUser, &invLease)
			})
		if err != nil {
			dblshared.WriteJSONError(w, http.StatusInternalServerError, "internal")
			return
		}
		if !found {
			dblshared.WriteJSONError(w, http.StatusNotFound, "invoice not found")
			return
		}
		if idn.Role == dblauth.RolePenyewa && invUser != idn.UserID {
			dblshared.WriteJSONError(w, http.StatusNotFound, "invoice not found")
			return
		}
		ownerUserID, leaseID = &invUser, &invLease
	} else {
		// No invoice attached: the uploader owns the document. For a
		// penyewa that is themselves; for staff it is the staff member
		// so a desk photo can still be attached to a later payment
		// (without this, a staff upload with no invoice_id was
		// permanently unusable because ownership checks require a
		// non-null owner).
		ownerUserID = &idn.UserID
	}
	filename := "proof" + ext
	if header != nil && header.Filename != "" {
		base := header.Filename
		if i := strings.LastIndexAny(base, "/\\"); i >= 0 {
			base = base[i+1:]
		}
		if len(base) > 200 {
			base = base[:200]
		}
		if base != "" {
			filename = base
		}
	}
	storagePath := fmt.Sprintf("%s/%s/%s%s", idn.TenantID(), idn.UserID, uuid.NewString(), ext)
	if err := store.Put(r.Context(), storagePath, contentType, data); err != nil {
		dblshared.WriteJSONError(w, http.StatusBadGateway, "storage unavailable")
		return
	}
	bucket := ""
	if ss, ok := store.(*supabaseStorage); ok {
		bucket = ss.bucket
	}
	var out documentResp
	err = records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		var createdAt time.Time
		if err := tx.QueryRow(r.Context(), `
			INSERT INTO dblessing_documents
			  (tenant_id, owner_user_id, lease_id, kind, storage_path, storage_bucket,
			   original_filename, content_type, size_bytes, uploaded_by)
			VALUES ($1,$2,$3,'payment_proof',$4,$5,$6,$7,$8,$9)
			RETURNING id::text, created_at`,
			idn.TenantID(), ownerUserID, leaseID, storagePath, bucket, filename,
			contentType, int64(len(data)), idn.UserID,
		).Scan(&out.ID, &createdAt); err != nil {
			return err
		}
		out.Kind = "payment_proof"
		out.ContentType = contentType
		out.SizeBytes = int64(len(data))
		out.OriginalFilename = filename
		out.CreatedAt = createdAt.UTC().Format(time.RFC3339)
		return dblshared.WriteAudit(r, tx, idn, "payment.proof_upload", "document", out.ID, nil, out)
	})
	if err != nil {
		// The storage object was already written: remove it so a
		// failed insert never orphans bytes in the private bucket.
		if derr := store.Delete(r.Context(), storagePath); derr != nil {
			slog.Warn("proof orphan cleanup failed", "tenant", idn.TenantID(), "path", storagePath, "err", derr)
		}
		if msg := validationMsg(err); msg != "" {
			dblshared.WriteJSONError(w, http.StatusBadRequest, msg)
			return
		}
		if errors.Is(err, errInvoiceNotFound) {
			dblshared.WriteJSONError(w, http.StatusNotFound, "invoice not found")
			return
		}
		dblshared.WriteJSONError(w, http.StatusInternalServerError, "internal")
		return
	}
	records.WriteJSON(w, http.StatusCreated, out)
}

func (h *handler) downloadProof(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireIdentity(w, r)
	if idn == nil {
		return
	}
	if idn.Role != clientctx.RoleOwner && idn.Role != clientctx.RoleStaff && idn.Role != dblauth.RolePenyewa {
		dblshared.WriteJSONError(w, http.StatusForbidden, "forbidden for this role")
		return
	}
	store := storage()
	if !store.Configured() {
		dblshared.WriteJSONError(w, http.StatusServiceUnavailable, "bukti pembayaran belum dikonfigurasi")
		return
	}
	id := chi.URLParam(r, "id")
	var path, contentType, filename string
	var ownerID *string
	err := records.WithTenantRead(r.Context(), h.pool, idn.TenantID(), `
		SELECT storage_path, content_type, original_filename, owner_user_id::text
		  FROM dblessing_documents
		 WHERE id = $1::uuid AND tenant_id = $2 AND kind = 'payment_proof' AND deleted_at IS NULL`,
		[]any{id, idn.TenantID()},
		func(rows pgx.Rows) error {
			if !rows.Next() {
				if err := rows.Err(); err != nil {
					return err
				}
				return pgx.ErrNoRows
			}
			return rows.Scan(&path, &contentType, &filename, &ownerID)
		})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			dblshared.WriteJSONError(w, http.StatusNotFound, "not found")
			return
		}
		slog.Error("proof lookup failed", "tenant", idn.TenantID(), "err", err)
		dblshared.WriteJSONError(w, http.StatusInternalServerError, "internal")
		return
	}
	if idn.Role == dblauth.RolePenyewa && (ownerID == nil || *ownerID != idn.UserID) {
		dblshared.WriteJSONError(w, http.StatusNotFound, "not found")
		return
	}
	data, ct, err := store.Get(r.Context(), path)
	if errors.Is(err, errProofNotFound) {
		dblshared.WriteJSONError(w, http.StatusNotFound, "not found")
		return
	}
	if err != nil {
		dblshared.WriteJSONError(w, http.StatusBadGateway, "storage unavailable")
		return
	}
	if ct == "" {
		ct = contentType
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Disposition", fmt.Sprintf("inline; filename=%q", filename))
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

/* ----------------------------- payments ----------------------------- */

type paymentResp struct {
	ID              string  `json:"id"`
	InvoiceID       string  `json:"invoice_id"`
	RoomLabel       string  `json:"room_label"`
	PeriodStart     string  `json:"period_start"`
	PayerUserID     *string `json:"payer_user_id"`
	PayerEmail      string  `json:"payer_email,omitempty"`
	AmountIDR       int64   `json:"amount_idr"`
	Method          string  `json:"method"`
	Status          string  `json:"status"`
	ProofDocumentID *string `json:"proof_document_id"`
	Reference       string  `json:"reference"`
	Note            string  `json:"note"`
	RecordedBy      string  `json:"recorded_by"`
	ConfirmedBy     string  `json:"confirmed_by"`
	ConfirmedAt     *string `json:"confirmed_at"`
	DeclinedReason  string  `json:"declined_reason"`
	VoidReason      string  `json:"void_reason"`
	CreatedAt       string  `json:"created_at"`
}

const paymentCols = `p.id::text, p.invoice_id::text, i.room_label, i.period_start::text,
	COALESCE(p.payer_user_id::text, '') , COALESCE(pu.email,''),
	p.amount_idr, p.method, p.status, p.proof_document_id::text, p.reference, p.note,
	p.recorded_by, p.confirmed_by, p.confirmed_at, p.declined_reason, p.created_at, p.void_reason`

const paymentJoin = `FROM dblessing_payments p
	JOIN dblessing_invoices i ON i.id = p.invoice_id AND i.tenant_id = p.tenant_id
	LEFT JOIN dblessing_users pu ON pu.id = p.payer_user_id AND pu.tenant_id = p.tenant_id`

func scanPayment(row interface{ Scan(dest ...any) error }) (paymentResp, error) {
	var p paymentResp
	var payerID string
	var confirmedAt *time.Time
	var createdAt time.Time
	err := row.Scan(&p.ID, &p.InvoiceID, &p.RoomLabel, &p.PeriodStart, &payerID,
		&p.PayerEmail, &p.AmountIDR, &p.Method, &p.Status, &p.ProofDocumentID,
		&p.Reference, &p.Note, &p.RecordedBy, &p.ConfirmedBy, &confirmedAt,
		&p.DeclinedReason, &createdAt, &p.VoidReason)
	if err != nil {
		return p, err
	}
	if payerID != "" {
		p.PayerUserID = &payerID
	}
	if confirmedAt != nil {
		s := confirmedAt.UTC().Format(time.RFC3339)
		p.ConfirmedAt = &s
	}
	p.CreatedAt = createdAt.UTC().Format(time.RFC3339)
	return p, nil
}

var validMethods = map[string]bool{"cash": true, "qris": true, "transfer": true, "other": true}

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
	where := "p.tenant_id = $1"
	args := []any{idn.TenantID()}
	idx := 2
	if idn.Role == dblauth.RolePenyewa {
		// Own claims (payer = self) AND staff-recorded payments on
		// own invoices (payer = nil): cash handed over the desk must
		// show in the tenant history. The i join is already in
		// paymentJoin, tenant-scoped by its ON clause.
		where += " AND (p.payer_user_id = $" + strconv.Itoa(idx) + "::uuid OR i.user_id = $" + strconv.Itoa(idx) + "::uuid)"
		args = append(args, idn.UserID)
		idx++
	}
	if s := strings.TrimSpace(r.URL.Query().Get("invoice_id")); s != "" {
		if _, err := uuid.Parse(s); err != nil {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid invoice_id")
			return
		}
		where += " AND p.invoice_id = $" + strconv.Itoa(idx) + "::uuid"
		args = append(args, s)
		idx++
	}
	if st := strings.TrimSpace(r.URL.Query().Get("status")); st != "" {
		switch st {
		case "pending", "confirmed", "declined", "voided":
			where += " AND p.status = $" + strconv.Itoa(idx)
			args = append(args, st)
			idx++
		default:
			dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid status filter")
			return
		}
	}
	if mth := strings.TrimSpace(r.URL.Query().Get("method")); mth != "" {
		if !validMethods[mth] {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid method filter")
			return
		}
		where += " AND p.method = $" + strconv.Itoa(idx)
		args = append(args, mth)
		idx++
	}
	// Created-at range in inclusive WIB days (YYYY-MM-DD): from >=
	// 00:00 WIB that day, to < 00:00 WIB the following day. Used by the
	// staff Excel export and period reports.
	if s := strings.TrimSpace(r.URL.Query().Get("from")); s != "" {
		d, perr := time.ParseInLocation("2006-01-02", s, wibLoc)
		if perr != nil {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid from date")
			return
		}
		where += " AND p.created_at >= $" + strconv.Itoa(idx)
		args = append(args, d.UTC())
		idx++
	}
	if s := strings.TrimSpace(r.URL.Query().Get("to")); s != "" {
		d, perr := time.ParseInLocation("2006-01-02", s, wibLoc)
		if perr != nil {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid to date")
			return
		}
		where += " AND p.created_at < $" + strconv.Itoa(idx)
		args = append(args, d.AddDate(0, 0, 1).UTC())
		idx++
	}
	countArgs := append([]any{}, args...)
	listSQL := "SELECT " + paymentCols + " " + paymentJoin + " WHERE " + where +
		" ORDER BY p.created_at DESC, p.id DESC LIMIT $" + strconv.Itoa(idx) + " OFFSET $" + strconv.Itoa(idx+1)
	args = append(args, limit, offset)

	items := []paymentResp{}
	var total int
	err = records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		if err := tx.QueryRow(r.Context(),
			"SELECT COUNT(*) "+paymentJoin+" WHERE "+where, countArgs...).Scan(&total); err != nil {
			return err
		}
		rows, err := tx.Query(r.Context(), listSQL, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			p, err := scanPayment(rows)
			if err != nil {
				return err
			}
			items = append(items, p)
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

type recordReq struct {
	InvoiceID       string `json:"invoice_id"`
	AmountIDR       int64  `json:"amount_idr"`
	Method          string `json:"method"`
	Reference       string `json:"reference"`
	Note            string `json:"note"`
	IdempotencyKey  string `json:"idempotency_key"`
	ProofDocumentID string `json:"proof_document_id"`
}

func validateRecordReq(req *recordReq) string {
	if _, err := uuid.Parse(strings.TrimSpace(req.InvoiceID)); err != nil {
		return "invalid invoice_id"
	}
	if req.AmountIDR <= 0 {
		return "amount_idr must be > 0"
	}
	if req.AmountIDR > 999_999_999_999_999 {
		return "amount_idr terlalu besar"
	}
	m := strings.TrimSpace(req.Method)
	if m == "" {
		m = "other"
	}
	if !validMethods[m] {
		return "invalid method"
	}
	req.Method = m
	// Every money write must carry a client-supplied idempotency key:
	// a retried submit (double tap, network retry, back+resubmit) can
	// then only ever resolve to the original payment, never a second
	// one. This matches the agent tool, which has always required it.
	// Length-only rule, matching the agent record_rent_payment tool: any
	// previously stored key must stay replayable (dedupe resolves it).
	key := strings.TrimSpace(req.IdempotencyKey)
	if key == "" {
		return "idempotency_key required"
	}
	if len(key) > 128 {
		return "idempotency_key invalid"
	}
	req.IdempotencyKey = key
	if len(req.Reference) > 500 || len(req.Note) > 2000 {
		return "field too long"
	}
	if strings.TrimSpace(req.ProofDocumentID) != "" {
		if _, err := uuid.Parse(strings.TrimSpace(req.ProofDocumentID)); err != nil {
			return "invalid proof_document_id"
		}
	}
	return ""
}

// insertPaymentWithIdempotency inserts a payment and returns
// (payment, deduped, err). Caller holds the invoice row lock.
// paidBefore is the invoice paid total under the caller's row lock
// (0 for pending claims); confirmed inserts snapshot
// paid_after_idr = paidBefore + amount for receipt immutability.
func insertPayment(tx pgx.Tx, r *http.Request, idn *clientctx.Identity, tenantID string, req *recordReq, status string, payerID *string, proofID *string, paidBefore int64) (paymentResp, bool, error) {
	key := strings.TrimSpace(req.IdempotencyKey)
	if key != "" {
		existing, err := scanPayment(tx.QueryRow(r.Context(), `
			SELECT `+paymentCols+` `+paymentJoin+`
			 WHERE p.tenant_id = $1 AND p.idempotency_key = $2 LIMIT 1`, tenantID, key))
		if err == nil {
			// A key hit is only the same payment when invoice,
			// amount AND target status all match. Anything else is
			// key reuse — fail loudly instead of fake-succeeding.
			if existing.InvoiceID != req.InvoiceID || existing.AmountIDR != req.AmountIDR || existing.Status != status {
				return paymentResp{}, false, errIdempotencyMismatch
			}
			return existing, true, nil
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return paymentResp{}, false, err
		}
	}
	var confirmedAt *time.Time
	confirmedBy := "" // column is NOT NULL DEFAULT ''; '' = undecided
	var paidAfter *int64
	if status == "confirmed" {
		now := time.Now().UTC()
		confirmedAt = &now
		confirmedBy = idn.UserID
		v := paidBefore + req.AmountIDR
		paidAfter = &v
	}
	var newID string
	err := tx.QueryRow(r.Context(), `
		INSERT INTO dblessing_payments
		  (tenant_id, invoice_id, payer_user_id, amount_idr, method, status,
		   proof_document_id, reference, note, recorded_by, confirmed_by, confirmed_at, idempotency_key, paid_after_idr)
		VALUES ($1,$2::uuid,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)
		RETURNING id::text`,
		tenantID, req.InvoiceID, payerID, req.AmountIDR, req.Method, status,
		proofID, strings.TrimSpace(req.Reference), strings.TrimSpace(req.Note),
		idn.UserID, confirmedBy, confirmedAt, keyOrNil(key), paidAfter,
	).Scan(&newID)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" && key != "" {
			existing, serr := scanPayment(tx.QueryRow(r.Context(), `
				SELECT `+paymentCols+` `+paymentJoin+`
				 WHERE p.tenant_id = $1 AND p.idempotency_key = $2 LIMIT 1`, tenantID, key))
			if serr == nil {
				if existing.InvoiceID != req.InvoiceID || existing.AmountIDR != req.AmountIDR || existing.Status != status {
					return paymentResp{}, false, errIdempotencyMismatch
				}
				return existing, true, nil
			}
		}
		return paymentResp{}, false, err
	}
	full, err := scanPayment(tx.QueryRow(r.Context(),
		"SELECT "+paymentCols+" "+paymentJoin+" WHERE p.id = $1::uuid AND p.tenant_id = $2",
		newID, tenantID))
	if err != nil {
		return paymentResp{}, false, err
	}
	return full, false, nil
}

func keyOrNil(k string) any {
	if k == "" {
		return nil
	}
	return k
}

var (
	errInvoiceNotFound     = errors.New("invoice not found")
	errInvoiceVoid         = errors.New("invoice is void")
	errExceedsRemaining    = errors.New("amount exceeds remaining balance")
	errNoFields            = errors.New("payments: no fields to update")
	errIdempotencyMismatch = errors.New("idempotency key already used for a different payment")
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

// lockInvoiceForPayment locks the invoice row and returns its
// totals. Caller must be in a tenant TX.
func lockInvoiceForPayment(ctx context.Context, tx pgx.Tx, tenantID, invoiceID string) (total, paid int64, status, userID string, err error) {
	err = tx.QueryRow(ctx, `
		SELECT total_idr, paid_idr, status, user_id::text FROM dblessing_invoices
		 WHERE id = $1::uuid AND tenant_id = $2 FOR UPDATE`,
		invoiceID, tenantID).Scan(&total, &paid, &status, &userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, 0, "", "", errInvoiceNotFound
	}
	return total, paid, status, userID, err
}
