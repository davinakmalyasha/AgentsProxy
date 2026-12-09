-- 121_agency_query_indexes.sql — indexes for the agency plane's actual
-- WHERE/ORDER BY patterns (portal lists, agent status filters, public
-- article ordering, milestone joins, outbox claim, audit lookups).
-- Additive only; IF NOT EXISTS so re-runs are no-ops.

CREATE INDEX IF NOT EXISTS idx_orders_user_created
  ON public.orders (user_id, created_at DESC) WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_orders_status_created
  ON public.orders (status, created_at DESC) WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_leads_status_created
  ON public.leads (status, created_at DESC) WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_articles_published_order
  ON public.articles (published_at DESC NULLS LAST, created_at DESC)
  WHERE is_published AND deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_projects_created
  ON public.projects (created_at DESC) WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_order_milestones_order_created
  ON public.order_milestones (order_id, created_at ASC);
CREATE INDEX IF NOT EXISTS idx_order_activities_order_created
  ON public.order_activities (order_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_client_requests_user_created
  ON public.client_requests (user_id, created_at DESC) WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_client_requests_status_created
  ON public.client_requests (status, created_at DESC) WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_audit_logs_action_created
  ON public.audit_logs (action, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_agent_events_pending_id
  ON public.agent_events (id) WHERE processed_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_order_notes_order_deleted_created
  ON public.order_notes (order_id, is_deleted, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_payments_order_status
  ON public.payments (order_id, payment_status);
