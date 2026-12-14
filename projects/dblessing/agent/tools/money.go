package dblessingkost

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	agentstools "github.com/davinakmalyasha/agents-proxy/AgentsTools"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// formatIDR renders rupiah Indonesian-style: Rp1.500.000.
func formatIDR(v int64) string {
	sign := ""
	if v < 0 {
		sign = "-"
		v = -v
	}
	digits := strconv.FormatInt(v, 10)
	var b strings.Builder
	b.WriteString(sign)
	b.WriteString("Rp")
	for i, c := range digits {
		if i > 0 && (len(digits)-i)%3 == 0 {
			b.WriteByte('.')
		}
		b.WriteRune(c)
	}
	return b.String()
}

// validUUIDStr reports whether s parses as a UUID. Tools validate
// model-supplied IDs up front so malformed input fails with a clear
// message instead of a Postgres cast error.
func validUUIDStr(s string) bool {
	_, err := uuid.Parse(s)
	return err == nil
}

// methodLabelID is the Indonesian label echoed in success strings so
// staff see the method that was actually recorded.
func methodLabelID(m string) string {
	switch m {
	case "cash":
		return "tunai"
	case "qris":
		return "QRIS"
	case "transfer":
		return "transfer bank"
	default:
		return "lainnya"
	}
}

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
	// Attribute the inducing human when the runner threaded one
	// (session email + role): distinguish owner-vs-pegawai chat
	// actions in forensics while keeping actor_user_id='agent' as
	// the channel marker.
	if email, role, ok := agentstools.ActorFromContext(ctx); ok {
		if m, isMap := after.(map[string]any); isMap {
			cp := make(map[string]any, len(m)+2)
			for k, v := range m {
				cp[k] = v
			}
			cp["actor_email"] = email
			cp["actor_role"] = role
			after = cp
		}
	}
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
