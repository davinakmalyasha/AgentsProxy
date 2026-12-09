package intake

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/davinakmalyasha/agents-proxy/internal/agency/jsonarg"
)

// Store owns intake writes.
type Store struct {
	pool interface {
		Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
		QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
		Begin(ctx context.Context) (pgx.Tx, error)
	}
}

// NewStore builds an intake Store. The pool is the pgx pool; the narrow
// interface keeps the store testable.
func NewStore(pool interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Begin(ctx context.Context) (pgx.Tx, error)
},
) *Store {
	return &Store{pool: pool}
}

// ErrLeadIdempotencyConflict is returned when an idempotency key is
// reused with a different payload than the lead it first created.
var ErrLeadIdempotencyConflict = errors.New("lead idempotency key reused with different payload")

// Lead is a created inquiry.
type Lead struct {
	ID           int64     `json:"id"`
	Name         string    `json:"name"`
	Whatsapp     string    `json:"whatsapp"`
	BusinessName *string   `json:"businessName"`
	Message      *string   `json:"message"`
	Status       string    `json:"status"`
	CreatedAt    time.Time `json:"createdAt"`
	IsDuplicate  bool      `json:"isDuplicate,omitempty"`
}

// CreatedOrder is the order intake result.
type CreatedOrder struct {
	ID          string    `json:"id"`
	TotalAmount float64   `json:"totalAmount"`
	Status      string    `json:"status"`
	LeadID      int64     `json:"leadId"`
	PackageID   int64     `json:"packageId"`
	CreatedAt   time.Time `json:"createdAt"`
	IsDuplicate bool      `json:"isDuplicate,omitempty"`
}

// leadKeyHash hashes a caller idempotency key for storage. The raw key
// is never persisted (same discipline as emailledger.KeyHash).
func leadKeyHash(idempotencyKey string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(idempotencyKey)))
	return hex.EncodeToString(sum[:])
}

// leadPayloadHash fingerprints a lead submission: trimmed
// name/whatsapp/business/message, NUL-separated so field boundaries
// cannot collide (same scheme as emailledger.PayloadHash).
func leadPayloadHash(req CreateLeadRequest) string {
	joined := strings.Join([]string{
		strings.TrimSpace(req.Name),
		strings.TrimSpace(req.Whatsapp),
		strings.TrimSpace(derefString(req.BusinessName)),
		strings.TrimSpace(derefString(req.Message)),
	}, "\x00")
	sum := sha256.Sum256([]byte(joined))
	return hex.EncodeToString(sum[:])
}

func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// CreateLead inserts a public inquiry. With an idempotency key it runs
// in one transaction under an advisory lock on the key hash (mirroring
// CreateOrder): a replay with the same payload returns the existing lead
// marked IsDuplicate, a replay with a different payload fails with
// ErrLeadIdempotencyConflict, and a first submission inserts storing
// both hashes. Without a key it is the legacy plain insert.
func (s *Store) CreateLead(ctx context.Context, req CreateLeadRequest, idempotencyKey string) (*Lead, error) {
	name := strings.TrimSpace(req.Name)
	whatsapp := strings.TrimSpace(req.Whatsapp)
	if strings.TrimSpace(idempotencyKey) == "" {
		var (
			l   Lead
			biz pgtype.Text
			msg pgtype.Text
		)
		err := s.pool.QueryRow(ctx, `INSERT INTO leads (name, whatsapp, business_name, message)
			VALUES ($1,$2,$3,$4) RETURNING id, name, whatsapp, business_name, message, status, created_at`,
			name, whatsapp, req.BusinessName, req.Message,
		).Scan(&l.ID, &l.Name, &l.Whatsapp, &biz, &msg, &l.Status, &l.CreatedAt)
		if err != nil {
			return nil, err
		}
		l.BusinessName = textPtr(biz)
		l.Message = textPtr(msg)
		return &l, nil
	}

	keyHash := leadKeyHash(idempotencyKey)
	payloadHash := leadPayloadHash(req)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, keyHash); err != nil {
		return nil, err
	}
	var (
		existing Lead
		biz, msg pgtype.Text
		stored   pgtype.Text
	)
	err = tx.QueryRow(ctx, `SELECT id, name, whatsapp, business_name, message, status, created_at, payload_hash
		FROM leads WHERE idempotency_key_hash = $1`, keyHash,
	).Scan(&existing.ID, &existing.Name, &existing.Whatsapp, &biz, &msg, &existing.Status, &existing.CreatedAt, &stored)
	if err == nil {
		if !stored.Valid || stored.String != payloadHash {
			return nil, ErrLeadIdempotencyConflict
		}
		existing.BusinessName = textPtr(biz)
		existing.Message = textPtr(msg)
		existing.IsDuplicate = true
		return &existing, nil
	}
	if err != pgx.ErrNoRows {
		return nil, err
	}
	var (
		l  Lead
		lb pgtype.Text
		lm pgtype.Text
	)
	err = tx.QueryRow(ctx, `INSERT INTO leads (name, whatsapp, business_name, message, idempotency_key_hash, payload_hash)
		VALUES ($1,$2,$3,$4,$5,$6) RETURNING id, name, whatsapp, business_name, message, status, created_at`,
		name, whatsapp, req.BusinessName, req.Message, keyHash, payloadHash,
	).Scan(&l.ID, &l.Name, &l.Whatsapp, &lb, &lm, &l.Status, &l.CreatedAt)
	if err != nil {
		return nil, err
	}
	l.BusinessName = textPtr(lb)
	l.Message = textPtr(lm)
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &l, nil
}

// CreateOrder runs the full intake transaction: idempotency check, lead
// find-or-create, package pricing, order + UNPAID payment rows, and an
// ORDER_CREATED activity. It mirrors the original Express semantics exactly.
func (s *Store) CreateOrder(ctx context.Context, req CreateOrderRequest, idempotencyKey string, userID *int64) (*CreatedOrder, error) {
	// Normalize the optional owner once: pgx cannot encode *int64 params
	// (neither nil nor set) for the explicitly-cast slots below. Plain
	// nil/int64 works for $n::bigint; the advisory lock's $2::text slot
	// needs a real string because int64 has no text encode plan.
	var uid any
	uidText := "guest"
	if userID != nil {
		uid = *userID
		uidText = strconv.FormatInt(*userID, 10)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	// 1. Idempotency: return the existing order untouched.
	//
	// The key is scoped to the authenticated user. A global key lookup
	// let anyone who guessed or observed a key receive another user's
	// order and (worse) attach it to their own account via the old
	// COALESCE(user_id) claim. Same-user retries still match; another
	// user's key is simply a new order.
	if idempotencyKey != "" {
		// Serialize retries for the same user/key. The database unique index
		// is user-scoped; without this lock two concurrent first requests can
		// both miss and one would surface a unique violation.
		if _, err := tx.Exec(ctx,
			`SELECT pg_advisory_xact_lock(hashtextextended(COALESCE($2::text,'guest') || E'\\0' || $1, 0))`,
			idempotencyKey, uidText); err != nil {
			return nil, err
		}
		var existing CreatedOrder
		var amount pgtype.Numeric
		err := tx.QueryRow(ctx, `SELECT id, total_amount, status, lead_id, package_id, created_at
			FROM orders
			WHERE idempotency_key = $1
			  AND ($2::bigint IS NULL OR user_id = $2)`,
			idempotencyKey, uid,
		).Scan(&existing.ID, &amount, &existing.Status, &existing.LeadID, &existing.PackageID, &existing.CreatedAt)
		if err == nil {
			existing.TotalAmount = numericFloat(amount)
			existing.IsDuplicate = true
			return &existing, nil
		}
		if err != pgx.ErrNoRows {
			return nil, err
		}
	}

	// 2. Find-or-create lead by WhatsApp. An existing lead is shared CRM
	// state: a new order must never rewrite its name/business or claim it for
	// the caller. The old unconditional UPDATE plus linkUserLead let anyone
	// who knew a customer's phone number attach themselves to the lead and
	// inherit that customer's historical orders.
	whatsapp := strings.TrimSpace(req.Whatsapp)
	var leadID int64
	err = tx.QueryRow(ctx, `SELECT id FROM leads WHERE whatsapp = $1 AND deleted_at IS NULL`, whatsapp).Scan(&leadID)
	if err == pgx.ErrNoRows {
		err = tx.QueryRow(ctx, `INSERT INTO leads (name, whatsapp, business_name)
			VALUES ($1,$2,$3) RETURNING id`,
			strings.TrimSpace(req.Name), whatsapp, req.BusinessName).Scan(&leadID)
		if err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}

	// 3. Package pricing: discount wins when present.
	var (
		price    pgtype.Numeric
		discount pgtype.Numeric
	)
	if err := tx.QueryRow(ctx, `SELECT price, discount_price FROM packages
		WHERE id = $1 AND deleted_at IS NULL AND is_active = TRUE`, req.PackageID).Scan(&price, &discount); err != nil {
		return nil, err
	}
	total := numericFloat(price)
	if d := numericFloatPtr(discount); d != nil {
		total = *d
	}

	// 4. Order + UNPAID payment. Brief is pre-validated by validateBrief;
	// both go through text so the pooler never sees bytea for jsonb.
	brief, err := jsonarg.Text("briefData", req.BriefData, `{}`)
	if err != nil {
		return nil, err
	}
	var created CreatedOrder
	var amount pgtype.Numeric
	idem := nullIfEmpty(idempotencyKey)
	err = tx.QueryRow(ctx, `INSERT INTO orders
		(lead_id, package_id, total_amount, brief_data, agreed_to_terms_at, status, idempotency_key, user_id)
		VALUES ($1,$2,$3,$4,now(),'PENDING_PAYMENT',$5,$6)
		RETURNING id, total_amount, status, lead_id, package_id, created_at`,
		leadID, req.PackageID, total, brief, idem, uid,
	).Scan(&created.ID, &amount, &created.Status, &created.LeadID, &created.PackageID, &created.CreatedAt)
	if err != nil {
		return nil, err
	}
	created.TotalAmount = numericFloat(amount)

	if _, err := tx.Exec(ctx, `INSERT INTO payments (order_id, payment_method, payment_status)
		VALUES ($1,'MANUAL','UNPAID')`, created.ID); err != nil {
		return nil, err
	}

	meta, _ := json.Marshal(map[string]any{"packageId": req.PackageID, "totalAmount": total})
	if _, err := tx.Exec(ctx, `INSERT INTO order_activities (order_id, type, message, meta)
		VALUES ($1,'ORDER_CREATED',$2,$3)`, created.ID,
		"New order placed", string(meta)); err != nil {
		return nil, err
	}

	// orders.user_id is the only ownership link. Do not attach the caller to
	// a shared lead: that is an unverified claim and grants access to every
	// order already attached to the same phone number.

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &created, nil
}
