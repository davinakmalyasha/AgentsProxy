// Package misc covers the auxiliary back-office endpoints: media upload.
package misc

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/davinakmalyasha/agents-proxy/internal/agency/response"
	"github.com/davinakmalyasha/agents-proxy/internal/httpx"
	"github.com/go-chi/chi/v5"
)

// Config carries the optional external integrations.
type Config struct {
	SupabaseURL        string
	SupabaseServiceKey string
	SupabaseBucket     string
}

// Handler serves misc routes.
type Handler struct {
	logger *slog.Logger
	cfg    Config
	client *http.Client
}

// NewHandler builds a misc handler.
func NewHandler(logger *slog.Logger, cfg Config) *Handler {
	return &Handler{
		logger: logger,
		cfg:    cfg,
		client: httpx.NewClient(30 * time.Second),
	}
}

// RegisterRoutes mounts misc chi routes (mounted under /api/v1).
func (h *Handler) RegisterRoutes(r chi.Router, superGuard, contentGuard func(http.Handler) http.Handler) {
	r.With(contentGuard).Post("/upload", h.upload)
}

// ---------------------------------------------------------------------------
// Upload (Supabase Storage, env-gated)
// ---------------------------------------------------------------------------

var allowedExt = map[string]bool{
	".jpg": true, ".jpeg": true, ".png": true, ".webp": true, ".gif": true,
}

// uploadTypeMatchesExt requires the sniffed content type to agree with
// the claimed extension family (GIF bytes named .png are rejected).
func uploadTypeMatchesExt(ext, ct string) bool {
	switch ext {
	case ".jpg", ".jpeg":
		return ct == "image/jpeg"
	case ".png":
		return ct == "image/png"
	case ".webp":
		return ct == "image/webp"
	case ".gif":
		return ct == "image/gif"
	}
	return false
}

func (h *Handler) upload(w http.ResponseWriter, r *http.Request) {
	if h.cfg.SupabaseURL == "" || h.cfg.SupabaseServiceKey == "" {
		response.Fail(w, http.StatusNotImplemented,
			"Media storage is not configured — set SUPABASE_URL and SUPABASE_STORAGE_KEY",
			"NOT_CONFIGURED")
		return
	}
	// ParseMultipartForm's argument is a memory threshold, not an overall
	// request cap; file parts spill to disk and an authenticated caller can
	// stream an unbounded body. Cap the wire before parsing.
	r.Body = http.MaxBytesReader(w, r.Body, 6<<20)
	if err := r.ParseMultipartForm(5 << 20); err != nil {
		response.BadRequest(w, "File too large (max 5MB) or invalid form")
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		response.BadRequest(w, "Field 'file' is required")
		return
	}
	defer file.Close()

	ext := strings.ToLower(filepath.Ext(header.Filename))
	if !allowedExt[ext] {
		response.ValidationError(w, "Only image files (jpg, jpeg, png, webp, gif) are allowed",
			map[string]string{"file": "invalid type"})
		return
	}
	data, err := io.ReadAll(io.LimitReader(file, 5<<20+1))
	if err != nil || len(data) == 0 || len(data) > 5<<20 {
		response.BadRequest(w, "File too large (max 5MB) or empty")
		return
	}
	ct := http.DetectContentType(data)
	if !strings.HasPrefix(ct, "image/") || !uploadTypeMatchesExt(ext, ct) {
		response.ValidationError(w, "File content does not match its extension", map[string]string{"file": "invalid content"})
		return
	}

	var key [8]byte
	if _, err := rand.Read(key[:]); err != nil {
		h.logger.ErrorContext(r.Context(), "rand failed", "error", err)
		response.Internal(w)
		return
	}
	objectKey := fmt.Sprintf("uploads/%d-%s%s", time.Now().Unix(), hex.EncodeToString(key[:]), ext)
	// Never write public media into REPORT_BUCKET: making that bucket
	// public to serve images would also expose financial report objects.
	bucket := strings.TrimSpace(os.Getenv("MEDIA_BUCKET"))
	if bucket == "" {
		bucket = "dfd-media"
	}
	putURL := strings.TrimSuffix(h.cfg.SupabaseURL, "/") + "/storage/v1/object/" + bucket + "/" + objectKey
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPut, putURL, bytes.NewReader(data))
	if err != nil {
		response.Internal(w)
		return
	}
	req.Header.Set("Authorization", "Bearer "+h.cfg.SupabaseServiceKey)
	req.Header.Set("apikey", h.cfg.SupabaseServiceKey)
	req.Header.Set("Content-Type", ct)
	resp, err := h.client.Do(req)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "supabase upload failed", "error", err)
		response.Fail(w, http.StatusBadGateway, "Storage upload failed", "UPLOAD_FAILED")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		h.logger.ErrorContext(r.Context(), "supabase upload rejected",
			"status", resp.StatusCode, "body", string(body))
		response.Fail(w, http.StatusBadGateway, "Storage upload failed", "UPLOAD_FAILED")
		return
	}
	publicURL := strings.TrimSuffix(h.cfg.SupabaseURL, "/") + "/storage/v1/object/public/" + bucket + "/" + objectKey
	response.Created(w, map[string]any{"url": publicURL}, "Upload successful")
}
