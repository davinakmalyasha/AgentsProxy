// Package facilities is D'Blessing's PUBLIC landing-content
// projection of dblessing_settings: brand copy, contact channels,
// photos, facilities list, and FAQ — explicitly EXCLUDING every
// payment-routing field (QRIS image, bank instructions) and policy
// fields (late fee, reminder toggles). Those stay staff-only in the
// settings feature; a public projection exists precisely so the
// anon surface can never leak them by accident.
//
// GET-only PublicRead; the feature name is the anon-minting segment.
package facilities

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/davinakmalyasha/agents-proxy/internal/features"
	"github.com/davinakmalyasha/agents-proxy/internal/features/shared/records"
	dblshared "github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/shared"
)

const featureName = "facilities"

func init() { Register() }

// Register registers the facilities feature.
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
	r.Get("/", h.get)
}

type handler struct {
	pool *pgxpool.Pool
}

// publicSettings is the ONLY shape the anon surface can emit. Adding
// a field here is a deliberate privacy decision — payment routing
// fields must never be added.
type publicSettings struct {
	KosName          string          `json:"kos_name"`
	Tagline          string          `json:"tagline"`
	Description      string          `json:"description"`
	Address          string          `json:"address"`
	MapsQuery        string          `json:"maps_query"`
	WhatsApp         string          `json:"whatsapp"`
	Email            string          `json:"email"`
	HeroImageURL     string          `json:"hero_image_url"`
	GalleryURLs      json.RawMessage `json:"gallery_urls"`
	HouseRules       string          `json:"house_rules"`
	FacilitiesPublic json.RawMessage `json:"facilities_public"`
	FAQ              json.RawMessage `json:"faq"`
}

func defaults(tenantID string) publicSettings {
	return publicSettings{
		KosName:          "D'Blessing Kost",
		GalleryURLs:      json.RawMessage("[]"),
		FacilitiesPublic: json.RawMessage("[]"),
		FAQ:              json.RawMessage("[]"),
	}
}

func (h *handler) get(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireIdentity(w, r)
	if idn == nil {
		return
	}
	out := defaults(idn.TenantID())
	err := records.WithTenantRead(r.Context(), h.pool, idn.TenantID(), `
		SELECT kos_name, tagline, description, address, maps_query,
		       whatsapp, email, hero_image_url, gallery_urls,
		       house_rules, facilities_public, faq
		  FROM dblessing_settings WHERE tenant_id = $1`,
		[]any{idn.TenantID()},
		func(rows pgx.Rows) error {
			if !rows.Next() {
				if err := rows.Err(); err != nil {
					return err
				}
				return pgx.ErrNoRows
			}
			return rows.Scan(&out.KosName, &out.Tagline, &out.Description,
				&out.Address, &out.MapsQuery, &out.WhatsApp, &out.Email,
				&out.HeroImageURL, &out.GalleryURLs, &out.HouseRules,
				&out.FacilitiesPublic, &out.FAQ)
		})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		dblshared.WriteJSONError(w, http.StatusInternalServerError, "internal")
		return
	}
	if idn.IsPublic() {
		records.MarkPublicCache(w, 120, 300)
	}
	records.WriteJSON(w, http.StatusOK, out)
}
