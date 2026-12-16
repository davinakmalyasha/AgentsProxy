// Package pricing is D'Blessing's PUBLIC room-type price list for
// the landing page and the anonymous chatbot tools.
//
// The feature NAME is the anon-minting segment: the platform only
// mints public identities for GET collections literally named
// availability|facilities|pricing, and the gate additionally
// requires PublicRead + entitlement. GET-only by construction —
// there is no write surface here at all; room-type CRUD lives in the
// staff-only rooms feature and this one only projects the public
// catalog.
package pricing

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/davinakmalyasha/agents-proxy/internal/features"
	"github.com/davinakmalyasha/agents-proxy/internal/features/shared/records"
	dblshared "github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/shared"
)

const featureName = "pricing"

func init() { Register() }

// Register registers the pricing feature.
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

type pricingItem struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Description  string   `json:"description"`
	BasePriceIDR int64    `json:"base_price_idr"`
	Capacity     int      `json:"capacity"`
	SizeM2       *float64 `json:"size_m2"`
	PhotoURL     string   `json:"photo_url"`
	Amenities    []string `json:"amenities"`
}

func (h *handler) list(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireIdentity(w, r)
	if idn == nil {
		return
	}
	items := []pricingItem{}
	var starting *int64
	err := records.WithTenantRead(r.Context(), h.pool, idn.TenantID(), `
		SELECT rt.id::text, rt.name, rt.description, rt.base_price_idr,
		       rt.capacity, rt.size_m2::float8, rt.photo_url,
		       COALESCE((SELECT jsonb_agg(value) FROM jsonb_array_elements_text(rt.amenities) value), '[]'::jsonb)
		  FROM dblessing_room_types rt
		 WHERE rt.tenant_id = $1 AND rt.status = 'active' AND rt.deleted_at IS NULL
		 ORDER BY rt.sort_order, rt.name`,
		[]any{idn.TenantID()},
		func(rows pgx.Rows) error {
			for rows.Next() {
				var it pricingItem
				var amenities []string
				if err := rows.Scan(&it.ID, &it.Name, &it.Description, &it.BasePriceIDR,
					&it.Capacity, &it.SizeM2, &it.PhotoURL, &amenities); err != nil {
					return err
				}
				it.Amenities = amenities
				if starting == nil || it.BasePriceIDR < *starting {
					v := it.BasePriceIDR
					starting = &v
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
		records.MarkPublicCache(w, 120, 300)
	}
	records.WriteJSON(w, http.StatusOK, map[string]any{
		"items":              items,
		"starting_price_idr": starting,
	})
}
