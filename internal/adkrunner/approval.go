package adkrunner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

const approvalTTL = 5 * time.Minute

type approvalTurnKey struct{}

// approvalTurn is the authenticated caller identity captured by the runner.
// It is deliberately carried in context, not cached in the adapted tool:
// tool sets are shared per (tenant, role), while approvals are per user and
// ADK session.
type approvalTurn struct {
	pool      *pgxpool.Pool
	tenantID  string
	userID    string
	sessionID string
}

func withApprovalTurn(ctx context.Context, pool *pgxpool.Pool, tenantID, userID, sessionID string) context.Context {
	return context.WithValue(ctx, approvalTurnKey{}, approvalTurn{
		pool: pool, tenantID: tenantID, userID: userID, sessionID: sessionID,
	})
}

func approvalTurnFrom(ctx context.Context) (approvalTurn, bool) {
	v, ok := ctx.Value(approvalTurnKey{}).(approvalTurn)
	return v, ok && v.pool != nil && v.tenantID != "" && v.userID != "" && v.sessionID != ""
}

func hashApprovalArgs(args []byte) string {
	sum := sha256.Sum256(args)
	return hex.EncodeToString(sum[:])
}

func createApproval(ctx context.Context, turn approvalTurn, toolName string, args []byte) (string, error) {
	var id string
	err := turn.pool.QueryRow(ctx,
		`SELECT private.agent_approval_create($1,$2,$3,$4,$5::jsonb,$6,$7::interval)::text`,
		turn.tenantID, turn.userID, turn.sessionID, toolName,
		string(args), hashApprovalArgs(args), approvalTTL.String()).Scan(&id)
	if err != nil {
		return "", err
	}
	if _, err := uuid.Parse(id); err != nil {
		return "", fmt.Errorf("invalid approval id: %w", err)
	}
	return id, nil
}

func consumeApproval(ctx context.Context, turn approvalTurn, id, toolName string, args []byte) (string, error) {
	var status string
	err := turn.pool.QueryRow(ctx,
		`SELECT private.agent_approval_consume($1::uuid,$2,$3,$4,$5,$6)`,
		id, turn.tenantID, turn.userID, turn.sessionID,
		toolName, hashApprovalArgs(args)).Scan(&status)
	return status, err
}

// withApprovalID injects the consumed capability into the tool arguments.
// Money tools use it as their idempotency key; other tools ignore it.
func withApprovalID(args []byte, id string) ([]byte, error) {
	var m map[string]any
	if err := json.Unmarshal(args, &m); err != nil {
		return nil, err
	}
	if m == nil {
		m = map[string]any{}
	}
	m["approval_id"] = id
	return json.Marshal(m)
}
