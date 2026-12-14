package shared

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// InsertNotification writes one inbox row inside the caller's
// transaction (the pattern every notification writer uses: the row
// commits or rolls back with the business write). dedupe_key makes
// retries idempotent via the table's tenant/user/dedupe unique index.
// Pair with a post-commit DispatchPush for the lock-screen ping.
func InsertNotification(ctx context.Context, tx pgx.Tx, tenantID, userID, kind, title, body, link, dedupeKey string) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO dblessing_notifications
		  (tenant_id, user_id, kind, title, body, link, dedupe_key)
		VALUES ($1,$2::uuid,$3,$4,$5,$6,$7)
		ON CONFLICT (tenant_id, user_id, dedupe_key) WHERE dedupe_key <> '' DO NOTHING`,
		tenantID, userID, kind, title, body, link, dedupeKey)
	return err
}
