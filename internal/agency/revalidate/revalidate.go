// Package revalidate busts the DFDWebsite (Next.js) frontend cache after
// agency content mutations: POST {origin}/api/revalidate with
// {"tags":[...]} and the shared Bearer secret.
package revalidate

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/davinakmalyasha/agents-proxy/internal/httpx"
)

// Frontend cache tags (DFDWebsite next/cache tags). List tags bust every
// cached list page; per-slug tags bust the detail page for that slug.
const (
	TagProjects = "public-projects"
	TagArticles = "public-articles"
	TagPackages = "public-packages"
	TagPromo    = "public-promo"
	TagSettings = "public-settings"
)

// ProjectTag is the detail tag for a project slug ("" for an empty slug,
// which dedupe drops).
func ProjectTag(slug string) string {
	if slug = strings.TrimSpace(slug); slug == "" {
		return ""
	}
	return "public-project-" + slug
}

// ArticleTag is the detail tag for an article slug ("" for an empty slug,
// which dedupe drops).
func ArticleTag(slug string) string {
	if slug = strings.TrimSpace(slug); slug == "" {
		return ""
	}
	return "public-article-" + slug
}

const (
	// maxTagsPerRequest is the frontend endpoint's tag cap (1..50).
	maxTagsPerRequest = 50
	requestTimeout    = 5 * time.Second
)

// Client calls the frontend revalidation endpoint. The zero value and a
// nil *Client are both safe disabled no-ops: Invalidate returns nil.
type Client struct {
	baseURL    string
	secret     string
	httpClient *http.Client
}

// New builds a Client for a bare frontend origin (scheme + host, no path;
// a trailing slash is tolerated). It returns nil when either half is
// empty — revalidation is disabled unless BOTH are configured.
func New(baseURL, secret string) *Client {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	secret = strings.TrimSpace(secret)
	if baseURL == "" || secret == "" {
		return nil
	}
	return &Client{baseURL: baseURL, secret: secret, httpClient: httpx.NewClient(requestTimeout)}
}

// Enabled reports whether the client will actually POST.
func (c *Client) Enabled() bool {
	return c != nil && c.baseURL != "" && c.secret != ""
}

type requestBody struct {
	Tags []string `json:"tags"`
}

// Invalidate busts the given tags (deduped, empties dropped, chunked at
// 50), respecting ctx. A non-2xx response is an error carrying only the
// status — the response body is never surfaced (or logged) beyond that.
func (c *Client) Invalidate(ctx context.Context, tags ...string) error {
	if !c.Enabled() {
		return nil
	}
	cleaned := dedupe(tags)
	if len(cleaned) == 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	hc := c.httpClient
	if hc == nil {
		hc = httpx.NewClient(requestTimeout)
	}
	for start := 0; start < len(cleaned); start += maxTagsPerRequest {
		end := min(start+maxTagsPerRequest, len(cleaned))
		if err := c.post(ctx, hc, cleaned[start:end]); err != nil {
			return err
		}
	}
	return nil
}

func (c *Client) post(ctx context.Context, hc *http.Client, tags []string) error {
	payload, err := json.Marshal(requestBody{Tags: tags})
	if err != nil {
		return fmt.Errorf("revalidate: marshal tags: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/api/revalidate", bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("revalidate: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.secret)
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("revalidate: POST /api/revalidate: %w", err)
	}
	// Drain a bounded amount so the connection can be reused; the body
	// itself is never included in errors or logs.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("revalidate: unexpected status %d", resp.StatusCode)
	}
	return nil
}

// Bust invalidates tags synchronously with a detached 5s context and
// logs (never returns) failures. Call sites MUST stay synchronous and
// post-commit: on Vercel serverless the function may freeze the moment
// the response is sent, so a fire-and-forget goroutine can lose the
// bust, while context.WithoutCancel means a client disconnect right
// after the mutation commits cannot cancel it either. A failed bust
// never fails the mutation that already committed.
func Bust(ctx context.Context, c *Client, logger *slog.Logger, tags ...string) {
	if c == nil || !c.Enabled() {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if logger == nil {
		logger = slog.Default()
	}
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), requestTimeout)
	defer cancel()
	if err := c.Invalidate(dctx, tags...); err != nil {
		logger.WarnContext(dctx, "frontend cache revalidation failed", "error", err, "tags", tags)
	}
}

func dedupe(tags []string) []string {
	seen := make(map[string]struct{}, len(tags))
	out := make([]string, 0, len(tags))
	for _, tag := range tags {
		if tag = strings.TrimSpace(tag); tag == "" {
			continue
		}
		if _, dup := seen[tag]; dup {
			continue
		}
		seen[tag] = struct{}{}
		out = append(out, tag)
	}
	return out
}
