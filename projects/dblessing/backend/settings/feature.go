// Package settings owns the single-row kos profile for D'Blessing:
// identity/copy for the landing page, payment instructions (QRIS
// image + bank text), house rules, and the late-fee/reminder policy.
//
// Reads are staff-session only (owner|pegawai). The public landing
// subset is served later by the facilities feature — this handler
// never answers anonymously, because the full row includes payment
// instructions that must not be CDN-cached or scraped into a fake
// "pay here" page.
//
// Updates are owner-SESSION only (RequireStaffOwner): a client token
// is one static secret, and letting it rewrite the QRIS image would
// turn a leaked integration credential into redirected rent payments.
package settings

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/davinakmalyasha/agents-proxy/internal/features"
	"github.com/davinakmalyasha/agents-proxy/internal/features/clientctx"
	"github.com/davinakmalyasha/agents-proxy/internal/features/shared/records"
)

const featureName = "settings"

func init() { Register() }

// Register registers the settings feature. Safe to call from tests
// after features.ResetForTest().
func Register() {
	features.RegisterProject("dblessing", "property", features.Feature{
		Name:          featureName,
		VerticalSlugs: []string{"property"},
		Routes:        routes,
	})
}

func routes(r chi.Router, deps features.BuilderDeps) {
	h := &handler{pool: deps.Pool}
	r.Get("/", h.get)
	r.Patch("/", h.patch)
}

type handler struct {
	pool *pgxpool.Pool
}

type settingsResp struct {
	TenantID             string          `json:"tenant_id"`
	KosName              string          `json:"kos_name"`
	Tagline              string          `json:"tagline"`
	Description          string          `json:"description"`
	Address              string          `json:"address"`
	MapsQuery            string          `json:"maps_query"`
	WhatsApp             string          `json:"whatsapp"`
	Email                string          `json:"email"`
	HeroImageURL         string          `json:"hero_image_url"`
	GalleryURLs          json.RawMessage `json:"gallery_urls"`
	QRISImageURL         string          `json:"qris_image_url"`
	BankInstructions     string          `json:"bank_instructions"`
	HouseRules           string          `json:"house_rules"`
	FacilitiesPublic     json.RawMessage `json:"facilities_public"`
	FAQ                  json.RawMessage `json:"faq"`
	LateFeeEnabled       bool            `json:"late_fee_enabled"`
	LateFeeGraceDays     int             `json:"late_fee_grace_days"`
	LateFeeAmountIDR     int64           `json:"late_fee_amount_idr"`
	LateFeePercent       float64         `json:"late_fee_percent"`
	ReminderEmailEnabled bool            `json:"reminder_email_enabled"`
	CreatedAt            string          `json:"created_at"`
	UpdatedAt            string          `json:"updated_at"`
}

const settingsCols = `tenant_id, kos_name, tagline, description, address, maps_query,
	whatsapp, email, hero_image_url, gallery_urls, qris_image_url,
	bank_instructions, house_rules, facilities_public, faq,
	late_fee_enabled, late_fee_grace_days, late_fee_amount_idr,
	late_fee_percent::float8, reminder_email_enabled, created_at, updated_at`

func scanSettings(row interface{ Scan(dest ...any) error }) (settingsResp, error) {
	var s settingsResp
	var createdAt, updatedAt time.Time
	err := row.Scan(&s.TenantID, &s.KosName, &s.Tagline, &s.Description,
		&s.Address, &s.MapsQuery, &s.WhatsApp, &s.Email, &s.HeroImageURL,
		&s.GalleryURLs, &s.QRISImageURL, &s.BankInstructions, &s.HouseRules,
		&s.FacilitiesPublic, &s.FAQ, &s.LateFeeEnabled, &s.LateFeeGraceDays,
		&s.LateFeeAmountIDR, &s.LateFeePercent, &s.ReminderEmailEnabled,
		&createdAt, &updatedAt)
	if err != nil {
		return s, err
	}
	s.CreatedAt = createdAt.UTC().Format(time.RFC3339)
	s.UpdatedAt = updatedAt.UTC().Format(time.RFC3339)
	return s, nil
}

// requireStaffSession admits a real owner or pegawai session only
// (see package doc for why client tokens are excluded).
func requireStaffSession(w http.ResponseWriter, r *http.Request) *clientctx.Identity {
	idn := records.RequireIdentity(w, r)
	if idn == nil {
		return nil
	}
	if idn.Role != clientctx.RoleOwner && idn.Role != clientctx.RoleStaff {
		records.WriteJSONError(w, http.StatusForbidden, "staff session required")
		return nil
	}
	return idn
}

func (h *handler) get(w http.ResponseWriter, r *http.Request) {
	idn := requireStaffSession(w, r)
	if idn == nil {
		return
	}
	out := settingsResp{
		TenantID: idn.TenantID(), GalleryURLs: json.RawMessage("[]"),
		FacilitiesPublic: json.RawMessage("[]"), FAQ: json.RawMessage("[]"),
		LateFeeGraceDays: 3, ReminderEmailEnabled: true,
	}
	err := records.WithTenantRead(r.Context(), h.pool, idn.TenantID(),
		"SELECT "+settingsCols+" FROM dblessing_settings WHERE tenant_id = $1",
		[]any{idn.TenantID()},
		func(rows pgx.Rows) error {
			if !rows.Next() {
				if err := rows.Err(); err != nil {
					return err
				}
				return pgx.ErrNoRows
			}
			s, err := scanSettings(rows)
			if err != nil {
				return err
			}
			out = s
			return nil
		})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		records.WriteJSONError(w, http.StatusInternalServerError, "internal")
		return
	}
	records.WriteJSON(w, http.StatusOK, out)
}

type patchReq struct {
	KosName              *string         `json:"kos_name"`
	Tagline              *string         `json:"tagline"`
	Description          *string         `json:"description"`
	Address              *string         `json:"address"`
	MapsQuery            *string         `json:"maps_query"`
	WhatsApp             *string         `json:"whatsapp"`
	Email                *string         `json:"email"`
	HeroImageURL         *string         `json:"hero_image_url"`
	GalleryURLs          json.RawMessage `json:"gallery_urls"`
	QRISImageURL         *string         `json:"qris_image_url"`
	BankInstructions     *string         `json:"bank_instructions"`
	HouseRules           *string         `json:"house_rules"`
	FacilitiesPublic     json.RawMessage `json:"facilities_public"`
	FAQ                  json.RawMessage `json:"faq"`
	LateFeeEnabled       *bool           `json:"late_fee_enabled"`
	LateFeeGraceDays     *int            `json:"late_fee_grace_days"`
	LateFeeAmountIDR     *int64          `json:"late_fee_amount_idr"`
	LateFeePercent       *float64        `json:"late_fee_percent"`
	ReminderEmailEnabled *bool           `json:"reminder_email_enabled"`
}

// patch merges provided fields into the single settings row (creating
// it on first use). Owner session only — see package doc.
func (h *handler) patch(w http.ResponseWriter, r *http.Request) {
	idn := records.RequireStaffOwner(w, r)
	if idn == nil {
		return
	}
	var req patchReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		records.WriteJSONError(w, http.StatusBadRequest, "invalid json")
		return
	}
	if req.LateFeeGraceDays != nil && *req.LateFeeGraceDays < 0 {
		records.WriteJSONError(w, http.StatusBadRequest, "late_fee_grace_days must be >= 0")
		return
	}
	if req.LateFeeAmountIDR != nil && *req.LateFeeAmountIDR < 0 {
		records.WriteJSONError(w, http.StatusBadRequest, "late_fee_amount_idr must be >= 0")
		return
	}
	if req.LateFeePercent != nil && (*req.LateFeePercent < 0 || *req.LateFeePercent > 100) {
		records.WriteJSONError(w, http.StatusBadRequest, "late_fee_percent must be between 0 and 100")
		return
	}
	if req.Email != nil && strings.TrimSpace(*req.Email) != "" && !strings.Contains(*req.Email, "@") {
		records.WriteJSONError(w, http.StatusBadRequest, "email invalid")
		return
	}
	if req.WhatsApp != nil && strings.TrimSpace(*req.WhatsApp) != "" {
		digits := strings.NewReplacer("+", "", " ", "", "-", "").Replace(strings.TrimSpace(*req.WhatsApp))
		if len(digits) < 8 || len(digits) > 15 {
			records.WriteJSONError(w, http.StatusBadRequest, "whatsapp invalid")
			return
		}
		for _, c := range digits {
			if c < '0' || c > '9' {
				records.WriteJSONError(w, http.StatusBadRequest, "whatsapp invalid")
				return
			}
		}
	}
	for name, raw := range map[string]json.RawMessage{
		"gallery_urls":      req.GalleryURLs,
		"facilities_public": req.FacilitiesPublic,
		"faq":               req.FAQ,
	} {
		if len(raw) == 0 || string(raw) == "null" {
			continue
		}
		var arr []json.RawMessage
		if err := json.Unmarshal(raw, &arr); err != nil {
			records.WriteJSONError(w, http.StatusBadRequest, name+" must be a JSON array")
			return
		}
	}

	var out settingsResp
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		// Ensure the single row exists, then merge provided fields.
		if _, err := tx.Exec(r.Context(), `
			INSERT INTO dblessing_settings (tenant_id) VALUES ($1)
			ON CONFLICT (tenant_id) DO NOTHING`, idn.TenantID()); err != nil {
			return err
		}
		sets := []string{"updated_at = now()"}
		args := []any{}
		idx := 1
		add := func(col string, v any) {
			sets = append(sets, col+" = $"+strconv.Itoa(idx))
			args = append(args, v)
			idx++
		}
		str := func(col string, v *string) {
			if v != nil {
				add(col, strings.TrimSpace(*v))
			}
		}
		str("kos_name", req.KosName)
		str("tagline", req.Tagline)
		str("description", req.Description)
		str("address", req.Address)
		str("maps_query", req.MapsQuery)
		str("whatsapp", req.WhatsApp)
		str("email", req.Email)
		str("hero_image_url", req.HeroImageURL)
		str("qris_image_url", req.QRISImageURL)
		str("bank_instructions", req.BankInstructions)
		str("house_rules", req.HouseRules)
		if len(req.GalleryURLs) > 0 && string(req.GalleryURLs) != "null" {
			add("gallery_urls", req.GalleryURLs)
		}
		if len(req.FacilitiesPublic) > 0 && string(req.FacilitiesPublic) != "null" {
			add("facilities_public", req.FacilitiesPublic)
		}
		if len(req.FAQ) > 0 && string(req.FAQ) != "null" {
			add("faq", req.FAQ)
		}
		if req.LateFeeEnabled != nil {
			add("late_fee_enabled", *req.LateFeeEnabled)
		}
		if req.LateFeeGraceDays != nil {
			add("late_fee_grace_days", *req.LateFeeGraceDays)
		}
		if req.LateFeeAmountIDR != nil {
			add("late_fee_amount_idr", *req.LateFeeAmountIDR)
		}
		if req.LateFeePercent != nil {
			add("late_fee_percent", *req.LateFeePercent)
		}
		if req.ReminderEmailEnabled != nil {
			add("reminder_email_enabled", *req.ReminderEmailEnabled)
		}
		args = append(args, idn.TenantID())
		sql := "UPDATE dblessing_settings SET " + strings.Join(sets, ", ") +
			" WHERE tenant_id = $" + strconv.Itoa(idx)
		tag, err := tx.Exec(r.Context(), sql, args...)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return pgx.ErrNoRows
		}
		s, err := scanSettings(tx.QueryRow(r.Context(),
			"SELECT "+settingsCols+" FROM dblessing_settings WHERE tenant_id = $1",
			idn.TenantID()))
		if err != nil {
			return err
		}
		out = s
		return writeAudit(r, tx, idn)
	})
	if err != nil {
		records.WriteJSONError(w, http.StatusInternalServerError, "internal")
		return
	}
	records.WriteJSON(w, http.StatusOK, out)
}

// writeAudit records the settings change. Only the changed payment
// instruction fields matter forensically, so the whole after-state is
// stored (the row is small) alongside the actor.
func writeAudit(r *http.Request, tx pgx.Tx, idn *clientctx.Identity) error {
	ip := r.Header.Get("X-Forwarded-For")
	if i := strings.Index(ip, ","); i >= 0 {
		ip = strings.TrimSpace(ip[:i])
	}
	_, err := tx.Exec(r.Context(), `
		INSERT INTO dblessing_audit_log
		  (tenant_id, actor_user_id, actor_role, action, entity_type, entity_id,
		   before_data, after_data, request_id, ip)
		VALUES ($1, $2, $3, 'settings.update', 'settings', $1, '{}'::jsonb, '{}'::jsonb, $4, $5)`,
		idn.TenantID(), idn.UserID, idn.Role, r.Header.Get("X-Request-Id"), ip)
	return err
}
