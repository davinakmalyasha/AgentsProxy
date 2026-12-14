package dblessingkost

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	agentstools "github.com/davinakmalyasha/agents-proxy/AgentsTools"
	"github.com/davinakmalyasha/agents-proxy/internal/features/shared/records"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func init() {
	agentstools.Register("dblessing", "list_open_complaints", listOpenComplaintsTool)
	agentstools.Register("dblessing", "reply_complaint", replyComplaintTool)
}

func listOpenComplaintsTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "list_open_complaints",
		Description: "Tiket komplain/maintenance yang masih terbuka (baru/ditugaskan/dikerjakan), " +
			"prioritas tertinggi dulu. Gunakan untuk briefing harian staff.",
		Parameters: json.RawMessage(`{"type":"object","properties":{"limit":{"type":"integer","minimum":1,"maximum":50}}}`),
		Roles:      map[string]bool{"pegawai": true, "client": false, "anon": false, "penyewa": false},
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				Limit *int `json:"limit"`
			}
			if len(args) > 0 {
				if err := json.Unmarshal(args, &p); err != nil {
					return "error: invalid arguments"
				}
			}
			limit := 20
			if p.Limit != nil {
				if *p.Limit < 1 || *p.Limit > 50 {
					return "error: limit must be 1..50"
				}
				limit = *p.Limit
			}
			var lines []string
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				rows, err := tx.Query(ctx, `
					SELECT t.id::text, t.type, t.title, t.priority, t.status, u.full_name, t.created_at::date::text
					  FROM dblessing_tickets t
					  JOIN dblessing_users u ON u.id = t.user_id AND u.tenant_id = t.tenant_id
					 WHERE t.tenant_id = $1 AND t.deleted_at IS NULL
					   AND t.status IN ('open','assigned','in_progress')
					 ORDER BY CASE t.priority WHEN 'urgent' THEN 0 WHEN 'high' THEN 1 WHEN 'normal' THEN 2 ELSE 3 END,
					          t.created_at ASC
					 LIMIT $2`, tenantID, limit)
				if err != nil {
					return err
				}
				defer rows.Close()
				for rows.Next() {
					var id, typ, title, prio, status, name, created string
					if err := rows.Scan(&id, &typ, &title, &prio, &status, &name, &created); err != nil {
						return err
					}
					lines = append(lines, fmt.Sprintf("[%s] %s · %s (%s) · %s · sejak %s", prio, typ, title, name, status, created))
				}
				return rows.Err()
			})
			if err != nil {
				slog.Error("list_open_complaints failed", "tenant", tenantID, "err", err)
				return "error: gagal mengambil data tiket"
			}
			if len(lines) == 0 {
				return "tidak ada tiket terbuka"
			}
			return strings.Join(lines, "\n")
		},
	}
}

// replyComplaintTool posts a PUBLIC reply to a ticket (staff tier).
// Internal notes are deliberately NOT exposed to the agent: staff
// write those from the dashboard, keeping the agent surface free of
// internal-only content by construction.
func replyComplaintTool(pool *pgxpool.Pool) agentstools.Tool {
	return agentstools.Tool{
		Name: "reply_complaint",
		Description: "Membalas tiket komplain/maintenance penghuni (balasan publik terlihat penghuni). " +
			"Gunakan setelah membaca tiketnya; konfirmasi isi dengan pengguna bila ragu.",
		Parameters: json.RawMessage(`{"type":"object","properties":{
			"ticket_id":{"type":"string","description":"UUID tiket"},
			"body":{"type":"string","description":"Isi balasan (maks 5000 karakter)"}
		},"required":["ticket_id","body"]}`),
		Mutating: true,
		Roles:    map[string]bool{"pegawai": true, "client": false, "anon": false, "penyewa": false},
		Run: func(ctx context.Context, tenantID string, args json.RawMessage) string {
			var p struct {
				TicketID string `json:"ticket_id"`
				Body     string `json:"body"`
			}
			if err := json.Unmarshal(args, &p); err != nil || p.TicketID == "" || strings.TrimSpace(p.Body) == "" {
				return "error: ticket_id and body required"
			}
			if len(p.Body) > 5000 {
				return "error: body too long"
			}
			var result string
			err := records.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
				var exists bool
				if err := tx.QueryRow(ctx, `
					SELECT EXISTS(SELECT 1 FROM dblessing_tickets
					 WHERE id = $1::uuid AND tenant_id = $2 AND deleted_at IS NULL)`,
					p.TicketID, tenantID).Scan(&exists); err != nil {
					return err
				}
				if !exists {
					return errStr("ticket not found")
				}
				var replyID string
				if err := tx.QueryRow(ctx, `
					INSERT INTO dblessing_ticket_replies (tenant_id, ticket_id, author_user_id, author_role, body, is_internal)
					VALUES ($1,$2::uuid,NULL,'agent',$3,false) RETURNING id::text`,
					tenantID, p.TicketID, strings.TrimSpace(p.Body)).Scan(&replyID); err != nil {
					return err
				}
				if err := writeAgentAudit(ctx, tx, tenantID, "ticket.reply_agent", "ticket", p.TicketID,
					map[string]any{"reply_id": replyID}); err != nil {
					return err
				}
				result = "balasan terkirim ke tiket " + p.TicketID
				return nil
			})
			if err != nil {
				if msg := errStrMsg(err); msg != "" {
					return "error: " + msg
				}
				slog.Error("reply_complaint failed", "tenant", tenantID, "err", err)
				return "error: gagal mengirim balasan"
			}
			return result
		},
	}
}
