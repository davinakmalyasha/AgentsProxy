// Package telemetry is the single shared telemetry surface for every project.
//
// Design (deliberate, optimized):
//   - One code path lives here. Projects never implement telemetry; they
//     appear automatically because every project owns a `project_%` schema
//     with a tenant_records table (see projects/README.md). The overview
//     discovers schemas at query time — adding projects/<slug>/ + provisioning
//     the client is all it takes for a new card to show up.
//   - 30-day graphs read source history directly (orders/leads/audit_logs all
//     carry created_at), so they work from day one with no backfill job.
//     telemetry_daily accumulates going forward for latency + cheap reads.
//   - Every classified request also lands in the per-project request log:
//     a live in-process tail plus durable 5xx samples in telemetry_events.
//     Page views never reach the backend — visitor analytics belong to Vercel
//     Analytics / the visit beacon, not here.
//   - Everything is best-effort per project: one unreadable schema reports
//     "degraded" on its own card and never fails the whole overview.
package telemetry

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/davinakmalyasha/agents-proxy/internal/slo"
)

var schemaRe = regexp.MustCompile(`^project_[a-z0-9_]{1,55}$`)

// Store owns telemetry reads. Pool is the agency_runtime pool: agency tables
// are not granted to app_runtime (migration 082), and project-schema reads
// use the SELECT-only grants from migration 115.
type Store struct {
	pool *pgxpool.Pool
	rdb  *redis.Client
}

// NewStore builds a telemetry Store. rdb may be nil (Redis health then
// reports false and /telemetry/slo returns 503 instead of failing).
func NewStore(pool *pgxpool.Pool, rdb *redis.Client) *Store {
	return &Store{pool: pool, rdb: rdb}
}

// Health is the process liveness the cards depend on.
type Health struct {
	DB    bool `json:"db"`
	Redis bool `json:"redis"`
}

// HostingStats mirrors the agency hosting pipeline counts.
type HostingStats struct {
	Active       int64 `json:"active"`
	ExpiringSoon int64 `json:"expiringSoon"`
	Expired      int64 `json:"expired"`
	Total        int64 `json:"total"`
}

// ProjectMetrics holds one card's numbers. Pointer fields mean "no data"
// (table missing or unreadable) as opposed to zero.
type ProjectMetrics struct {
	Orders         *int64        `json:"orders,omitempty"`
	Leads          *int64        `json:"leads,omitempty"`
	RevenuePaid    *float64      `json:"revenuePaid,omitempty"`
	RevenuePending *float64      `json:"revenuePending,omitempty"`
	Portfolio      *int64        `json:"portfolio,omitempty"`
	Articles       *int64        `json:"articles,omitempty"`
	Hosting        *HostingStats `json:"hosting,omitempty"`
	Audit24h       *int64        `json:"audit24h,omitempty"`
	Audit30d       *int64        `json:"audit30d,omitempty"`
	Records        *int64        `json:"records,omitempty"`
	Note           string        `json:"note,omitempty"`
}

// ProjectCard is one row of the overview grid.
type ProjectCard struct {
	Slug    string         `json:"slug"`
	Display string         `json:"display"`
	Kind    string         `json:"kind"`   // "agency" | "proxy"
	Status  string         `json:"status"` // "ok" | "degraded"
	Metrics ProjectMetrics `json:"metrics"`
}

// Overview is GET /telemetry/overview.
type Overview struct {
	GeneratedAt string        `json:"generatedAt"`
	Health      Health        `json:"health"`
	Projects    []ProjectCard `json:"projects"`
}

// DayPoint is one gap-filled day of the 30-day graphs. Requests/Errors are
// backend API traffic from telemetry_daily (accumulating from this release);
// the rest is business history, available from day one.
type DayPoint struct {
	Day         string  `json:"day"`
	Orders      int64   `json:"orders"`
	Leads       int64   `json:"leads"`
	RevenuePaid float64 `json:"revenuePaid"`
	Audit       int64   `json:"audit"`
	Records     *int64  `json:"records,omitempty"`
	Requests    int64   `json:"requests"`
	Errors      int64   `json:"errors"`
}

// RequestSample is one row of the per-project request log.
type RequestSample struct {
	At         time.Time `json:"at"`
	Project    string    `json:"project"`
	Method     string    `json:"method"`
	Path       string    `json:"path"`
	Status     int       `json:"status"`
	DurationMs int64     `json:"durationMs"`
	RequestID  string    `json:"requestId,omitempty"`
	Source     string    `json:"source"`
}

// Detail is GET /telemetry/projects/{slug}?days=30.
type Detail struct {
	Slug        string     `json:"slug"`
	Display     string     `json:"display"`
	Kind        string     `json:"kind"`
	Days        int        `json:"days"`
	GeneratedAt string     `json:"generatedAt"`
	Series      []DayPoint `json:"series"`
	Note        string     `json:"note,omitempty"`
}

func validDays(n int) int {
	if n < 7 {
		return 7
	}
	if n > 90 {
		return 90
	}
	return n
}

func quoteIdent(s string) string {
	return pgx.Identifier{s}.Sanitize()
}

// Ping checks DB + Redis without failing on either.
func (s *Store) Ping(ctx context.Context) Health {
	h := Health{}
	if s.pool != nil {
		ctx2, cancel := context.WithTimeout(ctx, 2*time.Second)
		h.DB = s.pool.Ping(ctx2) == nil
		cancel()
	}
	if s.rdb != nil {
		ctx2, cancel := context.WithTimeout(ctx, 2*time.Second)
		h.Redis = s.rdb.Ping(ctx2).Err() == nil
		cancel()
	}
	return h
}

// Overview builds every project card. Never fails closed on a single
// project's probe: the card goes degraded with a note.
func (s *Store) Overview(ctx context.Context) (*Overview, error) {
	ov := &Overview{GeneratedAt: time.Now().UTC().Format(time.RFC3339), Health: s.Ping(ctx)}

	// DFD agency itself is always first.
	agency := ProjectCard{Slug: "dfd-agency", Display: "DFD Agency", Kind: "agency", Status: "ok"}
	if err := s.fillAgency(ctx, &agency.Metrics); err != nil {
		agency.Status = "degraded"
		agency.Metrics.Note = "agency metrics unavailable"
	}
	ov.Projects = append(ov.Projects, agency)

	for _, schema := range s.projectSchemas(ctx) {
		slug := schema[len("project_"):]
		card := ProjectCard{Slug: slug, Display: displayFor(slug), Kind: "proxy", Status: "ok"}
		if err := s.fillProxy(ctx, schema, &card.Metrics); err != nil {
			card.Status = "degraded"
			card.Metrics.Note = "schema unreadable"
		}
		ov.Projects = append(ov.Projects, card)
	}
	return ov, nil
}

func displayFor(slug string) string {
	switch slug {
	case "centrum":
		return "Centrum Badminton Arena"
	default:
		if slug == "" {
			return "Unknown project"
		}
		out := make([]byte, 0, len(slug))
		upper := true
		for i := 0; i < len(slug); i++ {
			c := slug[i]
			if c == '_' || c == '-' {
				out = append(out, ' ')
				upper = true
				continue
			}
			if upper && c >= 'a' && c <= 'z' {
				c -= 'a' - 'A'
			}
			upper = false
			out = append(out, c)
		}
		return string(out)
	}
}

// projectSchemas discovers proxy projects: every project_% schema.
func (s *Store) projectSchemas(ctx context.Context) []string {
	if s.pool == nil {
		return nil
	}
	rows, err := s.pool.Query(ctx, `SELECT schema_name FROM information_schema.schemata
		WHERE schema_name LIKE 'project\_%' ESCAPE '\' ORDER BY schema_name`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			continue
		}
		if schemaRe.MatchString(name) {
			out = append(out, name)
		}
	}
	return out
}

func (s *Store) fillAgency(ctx context.Context, m *ProjectMetrics) error {
	if s.pool == nil {
		return fmt.Errorf("no pool")
	}
	var orders, leads, portfolio, articles int64
	if err := s.pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM leads WHERE deleted_at IS NULL),
		(SELECT count(*) FROM orders WHERE deleted_at IS NULL),
		(SELECT count(*) FROM projects WHERE deleted_at IS NULL),
		(SELECT count(*) FROM articles WHERE deleted_at IS NULL)`).Scan(
		&leads, &orders, &portfolio, &articles); err != nil {
		return err
	}
	var paid, pending float64
	if err := s.pool.QueryRow(ctx, `SELECT
		COALESCE(SUM(CASE WHEN p.payment_status = 'PAID' THEN o.total_amount ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN p.payment_status <> 'PAID' THEN o.total_amount ELSE 0 END), 0)
		FROM orders o LEFT JOIN payments p ON p.order_id = o.id AND p.payment_status = 'PAID'
		WHERE o.deleted_at IS NULL`).Scan(&paid, &pending); err != nil {
		return err
	}
	hs := HostingStats{}
	if err := s.pool.QueryRow(ctx, `SELECT
		count(*) FILTER (WHERE status = 'ACTIVE'),
		count(*) FILTER (WHERE status = 'EXPIRING_SOON'),
		count(*) FILTER (WHERE status = 'EXPIRED'),
		count(*)
		FROM hosting WHERE deleted_at IS NULL`).Scan(
		&hs.Active, &hs.ExpiringSoon, &hs.Expired, &hs.Total); err != nil {
		return err
	}
	var a24, a30 int64
	if err := s.pool.QueryRow(ctx, `SELECT
		count(*) FILTER (WHERE created_at >= now() - interval '24 hours'),
		count(*) FILTER (WHERE created_at >= now() - interval '30 days')
		FROM audit_logs`).Scan(&a24, &a30); err != nil {
		return err
	}
	m.Orders = &orders
	m.Leads = &leads
	m.Portfolio = &portfolio
	m.Articles = &articles
	m.RevenuePaid = &paid
	m.RevenuePending = &pending
	m.Hosting = &hs
	m.Audit24h = &a24
	m.Audit30d = &a30
	return nil
}

// fillProxy probes one project schema read-only. Missing tables are "no
// data", not errors: the card stays ok with fewer numbers.
func (s *Store) fillProxy(ctx context.Context, schema string, m *ProjectMetrics) error {
	if s.pool == nil {
		return fmt.Errorf("no pool")
	}
	tn := quoteIdent(schema) + "." + quoteIdent("tenant_records")
	var records int64
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM `+tn).Scan(&records); err != nil {
		return err
	}
	m.Records = &records
	// Best-effort extras: only Centrum-shaped tables today; a future project
	// with different tables still gets its records card.
	for _, tbl := range []string{"sports_bookings", "sports_payments"} {
		_ = tbl
	}
	return nil
}

// Detail returns gap-filled daily series for days (7-90, default 30).
func (s *Store) Detail(ctx context.Context, slug string, days int) (*Detail, error) {
	days = validDays(days)
	d := &Detail{Slug: slug, Days: days, GeneratedAt: time.Now().UTC().Format(time.RFC3339)}
	if slug == "" {
		return nil, fmt.Errorf("empty slug")
	}
	if slug == "dfd-agency" || slug == "agency" {
		d.Display, d.Kind = "DFD Agency", "agency"
		series, err := s.agencySeries(ctx, days)
		if err != nil {
			return nil, err
		}
		d.Series = series
		s.upsertDaily(ctx, "dfd-agency", series)
		return d, nil
	}
	schema := "project_" + slug
	if !schemaRe.MatchString(schema) {
		return nil, fmt.Errorf("unknown project")
	}
	d.Display, d.Kind = displayFor(slug), "proxy"
	series, err := s.proxySeries(ctx, schema, days)
	if err != nil {
		d.Note = "schema unreadable — showing empty series"
		series = emptySeries(days)
	}
	d.Series = series
	s.upsertDaily(ctx, slug, series)
	return d, nil
}

func emptySeries(days int) []DayPoint {
	out := make([]DayPoint, 0, days)
	for i := days - 1; i >= 0; i-- {
		out = append(out, DayPoint{Day: time.Now().UTC().AddDate(0, 0, -i).Format("2006-01-02")})
	}
	return out
}

// agencySeries gap-fills with generate_series so charts never break on quiet days.
// Requests/errors come from telemetry_daily (API traffic, accumulating from
// the per-project release forward); older days read 0, honestly.
func (s *Store) agencySeries(ctx context.Context, days int) ([]DayPoint, error) {
	// One grouped range scan per source (no ::date casts, so created_at
	// indexes apply) LEFT JOINed onto the gap-filled day spine.
	rows, err := s.pool.Query(ctx, `WITH days AS (
			SELECT generate_series(
				date_trunc('day', now() - (($1 || ' days')::interval))::date,
				date_trunc('day', now())::date, '1 day')::date AS day
		), ord AS (
			SELECT date_trunc('day', created_at)::date AS day, count(*) AS n,
				COALESCE(SUM(total_amount) FILTER (WHERE EXISTS (
					SELECT 1 FROM payments p WHERE p.order_id = orders.id AND p.payment_status = 'PAID')), 0) AS rev
			FROM orders WHERE deleted_at IS NULL
			AND created_at >= date_trunc('day', now() - (($1 || ' days')::interval))
			GROUP BY 1
		), ld AS (
			SELECT date_trunc('day', created_at)::date AS day, count(*) AS n
			FROM leads WHERE deleted_at IS NULL
			AND created_at >= date_trunc('day', now() - (($1 || ' days')::interval))
			GROUP BY 1
		), au AS (
			SELECT date_trunc('day', created_at)::date AS day, count(*) AS n
			FROM audit_logs
			WHERE created_at >= date_trunc('day', now() - (($1 || ' days')::interval))
			GROUP BY 1
		)
		SELECT d.day,
			COALESCE(o.n, 0), COALESCE(l.n, 0), COALESCE(o.rev, 0), COALESCE(a.n, 0),
			COALESCE(t.requests, 0), COALESCE(t.errors, 0)
		FROM days d
		LEFT JOIN ord o ON o.day = d.day
		LEFT JOIN ld l ON l.day = d.day
		LEFT JOIN au a ON a.day = d.day
		LEFT JOIN public.telemetry_daily t ON t.project_slug = 'dfd-agency' AND t.day = d.day
		ORDER BY d.day`, fmt.Sprintf("%d", days-1))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DayPoint{}
	for rows.Next() {
		var p DayPoint
		var day time.Time
		if err := rows.Scan(&day, &p.Orders, &p.Leads, &p.RevenuePaid, &p.Audit, &p.Requests, &p.Errors); err != nil {
			return nil, err
		}
		p.Day = day.Format("2006-01-02")
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) proxySeries(ctx context.Context, schema string, days int) ([]DayPoint, error) {
	tn := quoteIdent(schema) + "." + quoteIdent("tenant_records")
	slug := schema[len("project_"):]
	rows, err := s.pool.Query(ctx, `WITH days AS (
			SELECT generate_series(
				date_trunc('day', now() - (($1 || ' days')::interval))::date,
				date_trunc('day', now())::date, '1 day')::date AS day
		), rec AS (
			SELECT date_trunc('day', created_at)::date AS day, count(*) AS n
			FROM `+tn+`
			WHERE created_at >= date_trunc('day', now() - (($1 || ' days')::interval))
			GROUP BY 1
		)
		SELECT d.day, COALESCE(r.n, 0),
			COALESCE(td.requests, 0), COALESCE(td.errors, 0)
		FROM days d
		LEFT JOIN rec r ON r.day = d.day
		LEFT JOIN public.telemetry_daily td ON td.project_slug = $2 AND td.day = d.day
		ORDER BY d.day`, fmt.Sprintf("%d", days-1), slug)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DayPoint{}
	for rows.Next() {
		var p DayPoint
		var day time.Time
		var n int64
		if err := rows.Scan(&day, &n, &p.Requests, &p.Errors); err != nil {
			return nil, err
		}
		p.Day = day.Format("2006-01-02")
		p.Records = &n
		out = append(out, p)
	}
	return out, rows.Err()
}

// upsertDaily caches today's business counts so telemetry_daily accumulates
// from first use. Latency percentiles stay NULL until per-request agency
// latency collection lands. Best-effort: never fails the read path.
func (s *Store) upsertDaily(ctx context.Context, slug string, series []DayPoint) {
	if s.pool == nil || len(series) == 0 {
		return
	}
	today := series[len(series)-1]
	ctx2, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var rec int64
	if today.Records != nil {
		rec = *today.Records
	}
	_, _ = s.pool.Exec(ctx2, `INSERT INTO public.telemetry_daily
		(project_slug, day, orders_count, leads_count, revenue_paid, audit_count, updated_at)
		VALUES ($1, CURRENT_DATE, $2, $3, $4, $5, now())
		ON CONFLICT (project_slug, day) DO UPDATE SET
			orders_count = EXCLUDED.orders_count, leads_count = EXCLUDED.leads_count,
			revenue_paid = EXCLUDED.revenue_paid, audit_count = EXCLUDED.audit_count,
			updated_at = now()`,
		slug, today.Orders, today.Leads, today.RevenuePaid, today.Audit+rec)
}

// RecentRequests merges the live in-process tail (any status, this instance
// only) with durable 5xx samples from telemetry_events (all instances,
// 90 days), newest first, capped at limit (5-200).
func (s *Store) RecentRequests(ctx context.Context, slug string, limit int) ([]RequestSample, error) {
	if limit < 5 {
		limit = 5
	}
	if limit > 200 {
		limit = 200
	}
	out := []RequestSample{}
	for _, live := range slo.RecentSamples(slug, limit) {
		out = append(out, RequestSample{
			At: live.At, Project: live.Project, Method: live.Method,
			Path: live.Path, Status: live.Status, DurationMs: live.DurationMs,
			RequestID: live.RequestID, Source: "live",
		})
	}
	if s.pool != nil {
		rows, err := s.pool.Query(ctx, `SELECT created_at, method, path, status,
			duration_ms, request_id FROM public.telemetry_events
			WHERE project_slug = $1 ORDER BY created_at DESC LIMIT $2`, slug, limit)
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var p RequestSample
				var rid *string
				var at time.Time
				if err := rows.Scan(&at, &p.Method, &p.Path, &p.Status, &p.DurationMs, &rid); err != nil {
					break
				}
				p.At = at
				p.Project = slug
				p.Source = "stored"
				if rid != nil {
					p.RequestID = *rid
				}
				out = append(out, p)
			}
			_ = rows.Err()
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At.After(out[j].At) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
