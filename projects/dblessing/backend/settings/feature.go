// Package settings owns the single-row kos profile for D'Blessing:
// identity/copy for the landing page, payment instructions (QRIS
// image + bank text), house rules, and the late-fee/reminder policy.
//
// Authorization tiers (deliberate):
//   - Reads: real owner or pegawai SESSION only. Never anonymous
//     (full row includes payment instructions), never client token.
//   - Cosmetic edits (name, tagline, address, hero/gallery, house
//     rules, facilities/FAQ copy): owner or pegawai session.
//   - Payment instructions + late-fee policy (QRIS image, bank text,
//     WhatsApp, email, late-fee fields): owner session AND step-up
//     (recent authentication, plus a verified MFA code when the owner
//     has MFA enabled). A client token can never reach this handler,
//     and a stolen-but-stale owner session cannot swap where rent
//     money goes.
//
// Every successful patch writes a dblessing_audit_log row with the
// full before/after settings in the same transaction.
package settings

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/mail"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/davinakmalyasha/agents-proxy/internal/authapi"
	"github.com/davinakmalyasha/agents-proxy/internal/features"
	"github.com/davinakmalyasha/agents-proxy/internal/features/clientctx"
	"github.com/davinakmalyasha/agents-proxy/internal/features/shared/records"
	dblshared "github.com/davinakmalyasha/agents-proxy/projects/dblessing/backend/shared"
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
	h := &handler{pool: deps.Pool, auth: deps.Auth}
	r.Get("/", h.get)
	r.Patch("/", h.patch)
}

type handler struct {
	pool *pgxpool.Pool
	auth *authapi.Auth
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

func (h *handler) get(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireStaffSession(w, r)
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
	// MFACode is the step-up code (required only when the caller's MFA
	// is enabled). Never stored.
	MFACode *string `json:"mfa_code"`
}

// paymentFieldsPresent reports whether the patch touches rent-money
// routing or fee policy (owner+step-up tier).
func (p *patchReq) paymentFieldsPresent() bool {
	return p.QRISImageURL != nil || p.BankInstructions != nil ||
		p.WhatsApp != nil || p.Email != nil ||
		p.LateFeeEnabled != nil || p.LateFeeGraceDays != nil ||
		p.LateFeeAmountIDR != nil || p.LateFeePercent != nil ||
		p.ReminderEmailEnabled != nil
}

// validatePatch checks values before any DB work. Returns a client
// error string or "".
func validatePatch(req *patchReq) string {
	if req.LateFeeGraceDays != nil && *req.LateFeeGraceDays < 0 {
		return "late_fee_grace_days must be >= 0"
	}
	if req.LateFeeAmountIDR != nil && *req.LateFeeAmountIDR < 0 {
		return "late_fee_amount_idr must be >= 0"
	}
	if req.LateFeePercent != nil && (*req.LateFeePercent < 0 || *req.LateFeePercent > 100) {
		return "late_fee_percent must be between 0 and 100"
	}
	if req.Email != nil && strings.TrimSpace(*req.Email) != "" {
		addr, err := mail.ParseAddress(strings.TrimSpace(*req.Email))
		if err != nil || addr.Address != strings.TrimSpace(*req.Email) || len(addr.Address) > 254 {
			return "email invalid"
		}
	}
	if req.WhatsApp != nil && strings.TrimSpace(*req.WhatsApp) != "" {
		if _, ok := canonicalWhatsApp(*req.WhatsApp); !ok {
			return "whatsapp invalid"
		}
	}
	for _, u := range []struct {
		name string
		v    *string
	}{
		{"hero_image_url", req.HeroImageURL}, {"qris_image_url", req.QRISImageURL},
	} {
		if u.v != nil && strings.TrimSpace(*u.v) != "" && !validImageURL(strings.TrimSpace(*u.v)) {
			return u.name + " must be an https URL or site-relative path"
		}
	}
	caps := []struct {
		name string
		v    *string
		max  int
	}{
		{"kos_name", req.KosName, 200}, {"tagline", req.Tagline, 300},
		{"address", req.Address, 500}, {"maps_query", req.MapsQuery, 500},
		{"description", req.Description, 5000}, {"house_rules", req.HouseRules, 10000},
		{"bank_instructions", req.BankInstructions, 2000},
	}
	for _, c := range caps {
		if c.v != nil && len(*c.v) > c.max {
			return c.name + " too long"
		}
	}
	if len(req.GalleryURLs) > 0 && string(req.GalleryURLs) != "null" {
		var arr []string
		if err := json.Unmarshal(req.GalleryURLs, &arr); err != nil {
			return "gallery_urls must be an array of strings"
		}
		for _, s := range arr {
			if len(s) > 1000 {
				return "gallery_urls entries too long"
			}
			if strings.TrimSpace(s) != "" && !validImageURL(strings.TrimSpace(s)) {
				return "gallery_urls entries must be https or site-relative URLs"
			}
		}
	}
	if len(req.FAQ) > 0 && string(req.FAQ) != "null" {
		var arr []map[string]any
		if err := json.Unmarshal(req.FAQ, &arr); err != nil {
			return "faq must be an array of {question, answer} objects"
		}
		for _, item := range arr {
			q, qok := item["question"].(string)
			a, aok := item["answer"].(string)
			if !qok || !aok || len(q) > 500 || len(a) > 5000 {
				return "faq entries must have question and answer strings"
			}
		}
	}
	if len(req.FacilitiesPublic) > 0 && string(req.FacilitiesPublic) != "null" {
		var arr []json.RawMessage
		if err := json.Unmarshal(req.FacilitiesPublic, &arr); err != nil {
			return "facilities_public must be a JSON array"
		}
	}
	return ""
}

// canonicalWhatsApp strips formatting and returns +digits form.
func canonicalWhatsApp(s string) (string, bool) {
	s = strings.TrimSpace(s)
	plus := strings.HasPrefix(s, "+")
	var b strings.Builder
	for _, c := range s {
		switch {
		case c >= '0' && c <= '9':
			b.WriteRune(c)
		case c == ' ' || c == '-' || c == '.' || c == '(' || c == ')' || c == '+':
		default:
			return "", false
		}
	}
	digits := b.String()
	if len(digits) < 8 || len(digits) > 15 {
		return "", false
	}
	if plus {
		return "+" + digits, true
	}
	return digits, true
}

func validImageURL(s string) bool {
	if strings.HasPrefix(s, "/") && !strings.HasPrefix(s, "//") {
		return true
	}
	u, err := url.Parse(s)
	return err == nil && u.Scheme == "https" && u.Host != ""
}

// patch merges provided fields. Tiers: pegawai may patch cosmetic
// fields only; payment/policy fields require owner + step-up.
func (h *handler) patch(w http.ResponseWriter, r *http.Request) {
	idn := dblshared.RequireStaffSession(w, r)
	if idn == nil {
		return
	}
	var req patchReq
	if !dblshared.DecodeStrict(w, r, &req) {
		return
	}
	if msg := validatePatch(&req); msg != "" {
		records.WriteJSONError(w, http.StatusBadRequest, msg)
		return
	}
	isOwner := idn.Role == clientctx.RoleOwner
	if !isOwner && req.paymentFieldsPresent() {
		records.WriteJSONError(w, http.StatusForbidden, "payment instructions and fee policy are owner only")
		return
	}
	// Owner patches always step up; pegawai cosmetic patches skip it
	// (no money routing changes). Even an owner cosmetic patch steps
	// up — one rule, no tier confusion.
	if isOwner {
		code := ""
		if req.MFACode != nil {
			code = *req.MFACode
		}
		if !dblshared.RequireStepUp(h.auth, w, r, idn, code) {
			return
		}
	}

	var out settingsResp
	err := records.WithTenantTx(r.Context(), h.pool, idn.TenantID(), func(tx pgx.Tx) error {
		if _, err := tx.Exec(r.Context(), `
			INSERT INTO dblessing_settings (tenant_id) VALUES ($1)
			ON CONFLICT (tenant_id) DO NOTHING`, idn.TenantID()); err != nil {
			return err
		}
		before, err := scanSettings(tx.QueryRow(r.Context(),
			"SELECT "+settingsCols+" FROM dblessing_settings WHERE tenant_id = $1 FOR UPDATE",
			idn.TenantID()))
		if err != nil {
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
		if req.WhatsApp != nil {
			if canon, ok := canonicalWhatsApp(*req.WhatsApp); ok {
				add("whatsapp", canon)
			} else {
				add("whatsapp", strings.TrimSpace(*req.WhatsApp))
			}
		}
		if req.Email != nil {
			add("email", strings.ToLower(strings.TrimSpace(*req.Email)))
		}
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
		if len(sets) == 1 {
			return errNoFields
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
		after, err := scanSettings(tx.QueryRow(r.Context(),
			"SELECT "+settingsCols+" FROM dblessing_settings WHERE tenant_id = $1",
			idn.TenantID()))
		if err != nil {
			return err
		}
		out = after
		return dblshared.WriteAudit(r, tx, idn, "settings.update", "settings", idn.TenantID(), before, after)
	})
	if err != nil {
		if errors.Is(err, errNoFields) {
			records.WriteJSONError(w, http.StatusBadRequest, "no fields to update")
			return
		}
		records.WriteJSONError(w, http.StatusInternalServerError, "internal")
		return
	}
	records.WriteJSON(w, http.StatusOK, out)
}

var errNoFields = errors.New("settings: no fields to update")
