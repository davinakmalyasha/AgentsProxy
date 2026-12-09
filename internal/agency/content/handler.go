package content

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	platformauth "github.com/davinakmalyasha/agents-proxy/internal/agency/auth"
	"github.com/davinakmalyasha/agents-proxy/internal/agency/response"
)

// Handler serves public catalog reads.
type Handler struct {
	store  *Store
	logger *slog.Logger
}

// NewHandler builds a content handler.
func NewHandler(store *Store, logger *slog.Logger) *Handler {
	return &Handler{store: store, logger: logger}
}

// RegisterRoutes mounts public chi routes (mounted under /api/v1).
func (h *Handler) RegisterRoutes(r chi.Router) {
	r.Get("/packages", h.listPackages)
	r.Get("/packages/{slug}", h.getPackage)
	r.Get("/projects", h.listProjects)
	r.Get("/projects/{slug}", h.getProject)
	r.Get("/articles", h.listArticles)
	r.Get("/articles/{slug}", h.getArticle)
	r.Get("/promos/active", h.getActivePromo)
	r.Get("/settings", h.getSettings)
}

// canSeeDrafts allows an editor/superadmin session to include hidden
// rows. The route is public, so the flag is ignored for anonymous
// callers; previously ?includeInactive=true leaked drafts and hidden
// pricing to anyone.
func canSeeDrafts(r *http.Request) bool {
	actor, ok := platformauth.ActorFrom(r.Context())
	if !ok || actor.Type != "user" {
		return false
	}
	return actor.Role == "SUPERADMIN" || actor.Role == "EDITOR"
}

// publicCache marks an anonymous public-catalog response as briefly
// cacheable by browsers/CDNs. Draft variants and view-bumping detail
// routes never call this — they keep the private/no-store default.
func publicCache(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "public, max-age=30, s-maxage=60, stale-while-revalidate=60")
}

func (h *Handler) listPackages(w http.ResponseWriter, r *http.Request) {
	includeInactive := canSeeDrafts(r) && r.URL.Query().Get("includeInactive") == "true"
	packages, err := h.store.ListPackages(r.Context(),
		includeInactive,
		r.URL.Query().Get("hasDiscount") == "true")
	if err != nil {
		writeErr(w, h.logger, err)
		return
	}
	if !includeInactive {
		publicCache(w)
	}
	response.OK(w, packages, "Packages retrieved")
}

func (h *Handler) getPackage(w http.ResponseWriter, r *http.Request) {
	pkg, err := h.store.GetPackageBySlug(r.Context(), strings.TrimSpace(r.PathValue("slug")))
	if err != nil {
		writeErr(w, h.logger, err)
		return
	}
	publicCache(w)
	response.OK(w, pkg, "Package retrieved")
}

func (h *Handler) listProjects(w http.ResponseWriter, r *http.Request) {
	limit, offset := pagination(r)
	projects, err := h.store.ListProjects(r.Context(), limit, offset)
	if err != nil {
		writeErr(w, h.logger, err)
		return
	}
	publicCache(w)
	response.OK(w, projects, "Projects retrieved")
}

func (h *Handler) getProject(w http.ResponseWriter, r *http.Request) {
	project, err := h.store.GetProjectBySlug(r.Context(), strings.TrimSpace(r.PathValue("slug")))
	if err != nil {
		writeErr(w, h.logger, err)
		return
	}
	response.OK(w, project, "Project retrieved")
}

func (h *Handler) listArticles(w http.ResponseWriter, r *http.Request) {
	limit, offset := pagination(r)
	includeUnpublished := canSeeDrafts(r) && r.URL.Query().Get("includeUnpublished") == "true"
	articles, err := h.store.ListPublishedArticles(r.Context(),
		includeUnpublished, limit, offset)
	if err != nil {
		writeErr(w, h.logger, err)
		return
	}
	if !includeUnpublished {
		publicCache(w)
	}
	response.OK(w, articles, "Articles retrieved")
}

func (h *Handler) getArticle(w http.ResponseWriter, r *http.Request) {
	article, err := h.store.GetArticleBySlug(r.Context(), strings.TrimSpace(r.PathValue("slug")))
	if err != nil {
		writeErr(w, h.logger, err)
		return
	}
	response.OK(w, article, "Article retrieved")
}

func (h *Handler) getActivePromo(w http.ResponseWriter, r *http.Request) {
	promo, err := h.store.GetActivePromo(r.Context())
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			publicCache(w)
			response.OK(w, nil, "No active promo")
			return
		}
		writeErr(w, h.logger, err)
		return
	}
	publicCache(w)
	response.OK(w, promo, "Promo retrieved")
}

func (h *Handler) getSettings(w http.ResponseWriter, r *http.Request) {
	settings, err := h.store.GetSettings(r.Context())
	if err != nil {
		writeErr(w, h.logger, err)
		return
	}
	// Deliberately NOT public-cached: settings carry the contact identity
	// (WhatsApp/email) and change rarely but matter when they do. The
	// response.JSON private/no-store default applies.
	response.OK(w, settings, "Settings retrieved successfully")
}

func pagination(r *http.Request) (limit, offset int) {
	limit = 50
	offset = 0
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			limit = v
		}
	}
	if limit > 200 {
		limit = 200
	}
	if raw := r.URL.Query().Get("offset"); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 && v <= 1_000_000 {
			offset = v
		}
	}
	if raw := r.URL.Query().Get("page"); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 1 && v <= 1_000_000 {
			offset = (v - 1) * limit
		}
	}
	return limit, offset
}

func writeErr(w http.ResponseWriter, logger *slog.Logger, err error) {
	if errors.Is(err, pgx.ErrNoRows) {
		response.NotFound(w, "Resource not found")
		return
	}
	logger.Error("content store error", "error", err)
	response.Internal(w)
}
