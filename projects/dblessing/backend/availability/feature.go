// Package availability is D'Blessing's PUBLIC vacancy surface:
// per-type, per-floor room counts for the landing page and the
// anonymous chatbot tool. GET-only PublicRead like pricing (the
// feature name is the anon-minting segment).
//
// Counts only — never room numbers of OCCUPIED rooms, never tenant
// data. Vacant room numbers per floor are operational detail the
// landing does not need; staff views come with the rooms feature.
package availability

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/davinakmalyasha/agents-proxy/internal/features"
	"github.com/davinakmalyasha/agents-proxy/internal/features/shared/records"
	dblshared "github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/shared"
)

const featureName = "availability"

func init() { Register() }

// Register registers the availability feature.
func Register() {
	features.RegisterProject("dblessing", "property", features.Feature{
		Name:          featureName,
		VerticalSlugs: []string{"property"},
		Routes:        routes,
		PublicRead:    true,
	})
}

func routes(r chi.Router, deps features.BuilderDeps) {
	h := &handler{pool: deps.Pool}
	r.Get("/", h.list)
}

type handler struct {
	pool *pgxpool.Pool
}

type floorCount struct {
	Floor    int `json:"floor"`
	Vacant   int `json:"vacant"`
	Occupied int `json:"occupied"`
	Other    int `json:"other_status"`
	Total    int `json:"total"`
}

type availabilityItem struct {
	RoomTypeID string       `json:"room_type_id"`
	Name       string       `json:"name"`
	Floors     []floorCount `json:"floors"`
}

func (h *handler) list(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireIdentity(w, r)
	if idn == nil {
		return
	}
	args := []any{idn.TenantID()}
	where := "rt.tenant_id = $1 AND rt.status = 'active' AND rt.deleted_at IS NULL"
	idx := 2
	if s := strings.TrimSpace(r.URL.Query().Get("room_type_id")); s != "" {
		if _, err := uuid.Parse(s); err != nil {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid room_type_id")
			return
		}
		where += " AND rt.id = $" + strconv.Itoa(idx) + "::uuid"
		args = append(args, s)
		idx++
	}
	roomWhere := "r.tenant_id = rt.tenant_id AND r.room_type_id = rt.id AND r.deleted_at IS NULL"
	if s := strings.TrimSpace(r.URL.Query().Get("floor")); s != "" {
		floor, err := strconv.Atoi(s)
		if err != nil || floor < 1 {
			dblshared.WriteJSONError(w, http.StatusBadRequest, "invalid floor")
			return
		}
		roomWhere += " AND r.floor = $" + strconv.Itoa(idx)
		args = append(args, floor)
		idx++
	}
	q := `
		SELECT rt.id::text, rt.name,
		       COALESCE(jsonb_agg(
		         jsonb_build_object(
		           'floor', f.floor,
		           'vacant', f.vacant,
		           'occupied', f.occupied,
		           'other_status', f.other_status,
		           'total', f.total
		         ) ORDER BY f.floor), '[]'::jsonb) AS floors
		  FROM dblessing_room_types rt
		  LEFT JOIN LATERAL (
		    SELECT r.floor AS floor,
		           COUNT(*) FILTER (WHERE r.status = 'vacant') AS vacant,
		           COUNT(*) FILTER (WHERE r.status = 'occupied') AS occupied,
		           COUNT(*) FILTER (WHERE r.status NOT IN ('vacant', 'occupied')) AS other_status,
		           COUNT(*) AS total
		      FROM dblessing_rooms r
		     WHERE ` + roomWhere + `
		     GROUP BY r.floor
		  ) f ON true
		 WHERE ` + where + `
		 GROUP BY rt.id, rt.name, rt.sort_order
		 ORDER BY rt.sort_order, rt.name`

	items := []availabilityItem{}
	err := records.WithTenantRead(r.Context(), h.pool, idn.TenantID(), q, args,
		func(rows pgx.Rows) error {
			for rows.Next() {
				var it availabilityItem
				if err := rows.Scan(&it.RoomTypeID, &it.Name, &it.Floors); err != nil {
					return err
				}
				if it.Floors == nil {
					it.Floors = []floorCount{}
				}
				items = append(items, it)
			}
			return rows.Err()
		})
	if err != nil {
		dblshared.WriteJSONError(w, http.StatusInternalServerError, "internal")
		return
	}
	if idn.IsPublic() {
		records.MarkPublicCache(w, 60, 180)
	}
	records.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
}
