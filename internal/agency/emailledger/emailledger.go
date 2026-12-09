// Package emailledger is the idempotency ledger and daily-cap counter
// behind email_send, shared by the MCP email_send tool and REST
// POST /agent/email/send so both surfaces dedupe and count identically.
//
// Protocol per send:
//  1. Reserve (one DB transaction, advisory-locked): either the caller
//     owns a fresh/reclaimed pending row, the send already happened
//     (duplicate), the key was used for a different payload (conflict),
//     an identical send is in flight (in-progress), or the per-key daily
//     cap is reached.
//  2. Deliver via the Notifier OUTSIDE that transaction (never hold the
//     lock across a network call).
//  3. Mark the row sent/failed. Failed rows never block a retry.
//
// Rows live in mcp_email_sends (migration 122). The Notifier interface
// returns only an error, so no provider message id exists to store;
// message_id stays NULL rather than inventing one.
package emailledger

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Status values stored in mcp_email_sends.status.
const (
	StatusPending = "pending"
	StatusSent    = "sent"
	StatusFailed  = "failed"
)

// Pending reservation window: a pending row younger than this is assumed
// to belong to a live sender; older means the sender died mid-flight
// (crash/disconnect after reserving) and the row may be reclaimed.
const pendingWindow = 2 * time.Minute

// Idempotency-key length bounds (after trimming): long enough to be
// unguessable per operation, short enough to stay a sane header/field.
const (
	MinIdempotencyKeyLen = 8
	MaxIdempotencyKeyLen = 128
)

// Outcome is the Reserve decision.
type Outcome int

const (
	// OutcomeReserved: caller owns the pending row (ID set) and must send.
	OutcomeReserved Outcome = iota
	// OutcomeDuplicate: key+payload already sent; do not send again.
	OutcomeDuplicate
	// OutcomeConflict: key already used (sent, or live pending) with a
	// different payload.
	OutcomeConflict
	// OutcomeInProgress: identical send reserved <2min ago, still pending.
	OutcomeInProgress
	// OutcomeCapExceeded: sent count for this key today reached DailyCap.
	OutcomeCapExceeded
)

func (o Outcome) String() string {
	switch o {
	case OutcomeReserved:
		return "reserved"
	case OutcomeDuplicate:
		return "duplicate"
	case OutcomeConflict:
		return "conflict"
	case OutcomeInProgress:
		return "in_progress"
	case OutcomeCapExceeded:
		return "cap_exceeded"
	default:
		return fmt.Sprintf("Outcome(%d)", int(o))
	}
}

// Request is one reserve attempt. KeyHash is sha256(idempotency key) for
// keyed sends, or a server-generated random hash for legacy no-key sends
// (see RandomKeyHash) so every send still gets a unique ledger row.
type Request struct {
	APIKeyID    string
	KeyHash     string
	PayloadHash string
	Recipient   string
	// DailyCap is the per-API-key sent-per-UTC-day budget: >0 caps,
	// 0 disables (the config layer defaults MCP_EMAIL_DAILY_CAP to 100).
	DailyCap int
}

// Reservation is the Reserve decision. ID is valid for Reserved (and
// Duplicate); Recipient is the stored recipient for Duplicate so a replay
// echoes the original address even if the retry differed in case.
type Reservation struct {
	Outcome   Outcome
	ID        int64
	Recipient string
}

// Ledger reserves sends and records their outcome.
type Ledger interface {
	Reserve(ctx context.Context, req Request) (Reservation, error)
	// Mark records the final status ("sent" or "failed") of a reserved row.
	Mark(ctx context.Context, id int64, status string) error
}

// PayloadHash fingerprints a send: recipient trimmed+lowercased, subject
// and html trimmed, NUL-separated so field boundaries cannot collide.
func PayloadHash(to, subject, html string) string {
	h := sha256.New()
	h.Write([]byte(strings.ToLower(strings.TrimSpace(to))))
	h.Write([]byte{0})
	h.Write([]byte(strings.TrimSpace(subject)))
	h.Write([]byte{0})
	h.Write([]byte(strings.TrimSpace(html)))
	return hex.EncodeToString(h.Sum(nil))
}

// KeyHash hashes a caller idempotency key for storage. The raw key is
// never persisted.
func KeyHash(idempotencyKey string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(idempotencyKey)))
	return hex.EncodeToString(sum[:])
}

// RandomKeyHash returns a unique ledger key for a no-key (legacy) send.
func RandomKeyHash() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("emailledger: random key hash: %w", err)
	}
	return hex.EncodeToString(raw[:]), nil
}

// ValidIdempotencyKey reports whether key (trimmed) is within bounds.
func ValidIdempotencyKey(key string) bool {
	n := len(strings.TrimSpace(key))
	return n >= MinIdempotencyKeyLen && n <= MaxIdempotencyKeyLen
}

// utcDayStart is the start of t's UTC day (cap counting is per UTC day).
func utcDayStart(t time.Time) time.Time {
	u := t.UTC()
	return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
}

// PG is the Postgres-backed Ledger over the agency_runtime pool.
type PG struct {
	Pool *pgxpool.Pool
}

// Reserve implements Ledger. The whole decision — existing-row check,
// cap count, insert/reclaim — runs in one transaction under advisory
// locks so concurrent retries cannot double-send or slip past the cap.
func (p *PG) Reserve(ctx context.Context, req Request) (Reservation, error) {
	if p == nil || p.Pool == nil {
		return Reservation{}, errors.New("emailledger: pool is nil")
	}
	if req.KeyHash == "" || req.PayloadHash == "" || req.Recipient == "" {
		return Reservation{}, errors.New("emailledger: key hash, payload hash and recipient are required")
	}
	tx, err := p.Pool.Begin(ctx)
	if err != nil {
		return Reservation{}, fmt.Errorf("emailledger: begin: %w", err)
	}
	defer tx.Rollback(ctx) // no-op after Commit

	// Serialize first per API key, then per (api key, idempotency key).
	// The pair lock is the idempotency serialization; the per-key lock
	// makes the cap count exact when one key sends under many different
	// idempotency keys concurrently. Acquisition order is fixed here, so
	// the pair of locks cannot deadlock against each other. Both are
	// transaction-scoped, which keeps them safe on txn-mode poolers.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, req.APIKeyID); err != nil {
		return Reservation{}, fmt.Errorf("emailledger: lock api key: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtext($1), hashtext($2))`, req.APIKeyID, req.KeyHash); err != nil {
		return Reservation{}, fmt.Errorf("emailledger: lock idempotency key: %w", err)
	}

	var (
		id        int64
		payload   string
		recipient string
		status    string
		ageSecs   float64
	)
	err = tx.QueryRow(ctx,
		`SELECT id, payload_hash, recipient, status,
		        EXTRACT(EPOCH FROM (now() - created_at))
		   FROM mcp_email_sends
		  WHERE api_key_id = $1 AND key_hash = $2 FOR UPDATE`,
		req.APIKeyID, req.KeyHash).Scan(&id, &payload, &recipient, &status, &ageSecs)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return Reservation{}, fmt.Errorf("emailledger: lookup: %w", err)
	}
	if err == nil {
		switch {
		case status == StatusSent:
			if payload == req.PayloadHash {
				// Terminal success already recorded: replay is free
				// (no resend, no cap consumption).
				return Reservation{Outcome: OutcomeDuplicate, ID: id, Recipient: recipient}, nil
			}
			return Reservation{Outcome: OutcomeConflict, ID: id}, nil
		case status == StatusPending && ageSecs < pendingWindow.Seconds():
			if payload != req.PayloadHash {
				return Reservation{Outcome: OutcomeConflict, ID: id}, nil
			}
			return Reservation{Outcome: OutcomeInProgress, ID: id}, nil
		}
		// Failed, or stale pending: reclaimable. A reclaim is a real
		// send, so it must pass the cap check before it reserves.
		exceeded, err := capExceeded(ctx, tx, req)
		if err != nil {
			return Reservation{}, err
		}
		if exceeded {
			return Reservation{Outcome: OutcomeCapExceeded, ID: id}, nil
		}
		if _, err := tx.Exec(ctx,
			`UPDATE mcp_email_sends
			    SET payload_hash = $2, recipient = $3, status = 'pending',
			        message_id = NULL, created_at = now(), updated_at = now()
			  WHERE id = $1`,
			id, req.PayloadHash, req.Recipient); err != nil {
			return Reservation{}, fmt.Errorf("emailledger: reclaim: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return Reservation{}, fmt.Errorf("emailledger: commit reclaim: %w", err)
		}
		return Reservation{Outcome: OutcomeReserved, ID: id, Recipient: req.Recipient}, nil
	}

	// No existing row: cap-check, then insert the pending reservation.
	exceeded, err := capExceeded(ctx, tx, req)
	if err != nil {
		return Reservation{}, err
	}
	if exceeded {
		return Reservation{Outcome: OutcomeCapExceeded}, nil
	}
	var newID int64
	if err := tx.QueryRow(ctx,
		`INSERT INTO mcp_email_sends (api_key_id, key_hash, payload_hash, recipient, status)
		 VALUES ($1, $2, $3, $4, 'pending') RETURNING id`,
		req.APIKeyID, req.KeyHash, req.PayloadHash, req.Recipient).Scan(&newID); err != nil {
		return Reservation{}, fmt.Errorf("emailledger: insert pending: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return Reservation{}, fmt.Errorf("emailledger: commit reserve: %w", err)
	}
	return Reservation{Outcome: OutcomeReserved, ID: newID, Recipient: req.Recipient}, nil
}

func capExceeded(ctx context.Context, tx pgx.Tx, req Request) (bool, error) {
	if req.DailyCap <= 0 {
		return false, nil
	}
	var sent int64
	if err := tx.QueryRow(ctx,
		`SELECT count(*) FROM mcp_email_sends
		  WHERE api_key_id = $1 AND status = 'sent' AND created_at >= $2`,
		req.APIKeyID, utcDayStart(time.Now())).Scan(&sent); err != nil {
		return false, fmt.Errorf("emailledger: count sent today: %w", err)
	}
	return sent >= int64(req.DailyCap), nil
}

// Mark records the outcome of a reservation. message_id is left NULL:
// the agency Notifier exposes no provider message id (see package doc).
func (p *PG) Mark(ctx context.Context, id int64, status string) error {
	if p == nil || p.Pool == nil {
		return errors.New("emailledger: pool is nil")
	}
	if status != StatusSent && status != StatusFailed {
		return fmt.Errorf("emailledger: invalid mark status %q", status)
	}
	if _, err := p.Pool.Exec(ctx,
		`UPDATE mcp_email_sends SET status = $2, updated_at = now() WHERE id = $1`,
		id, status); err != nil {
		return fmt.Errorf("emailledger: mark %s: %w", status, err)
	}
	return nil
}
