package dblessingkost

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Shared helpers for dblessing agent tools. Tools run without a
// human session identity (Run receives tenantID only), so audit
// rows carry actor_user_id='agent' with the tool name in the
// action — distinguishable from dashboard actions in the log.

func timeNowUTC() time.Time { return time.Now().UTC() }

func errorsAs23505(pgErr *pgconn.PgError, err error) bool {
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func errorsAsStrErr(err error) (strErr, bool) {
	var target strErr
	if errors.As(err, &target) {
		return target, true
	}
	return "", false
}

// writeAgentAudit appends one audit row for a tool mutation. The
// caller runs inside a tenant TX, so a failed audit rolls the
// mutation back with it (fail-closed forensics, same rule as the
// HTTP features).
func writeAgentAudit(ctx context.Context, tx pgx.Tx, tenantID, action, entityType, entityID string, after any) error {
	afterJSON, err := json.Marshal(after)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO dblessing_audit_log
		  (tenant_id, actor_user_id, actor_role, action, entity_type, entity_id, after_data)
		VALUES ($1, 'agent', 'agent', $2, $3, $4, $5::jsonb)`,
		tenantID, action, entityType, entityID, afterJSON)
	return err
}
