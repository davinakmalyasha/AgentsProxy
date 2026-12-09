package revalidate

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type recordedRequest struct {
	method string
	path   string
	auth   string
	ctype  string
	tags   []string
}

// recordingServer answers like the frontend endpoint and captures every
// request. status is the HTTP status to answer with.
func recordingServer(t *testing.T, status int) (*httptest.Server, *[]recordedRequest) {
	t.Helper()
	var mu sync.Mutex
	var got []recordedRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var payload requestBody
		_ = json.Unmarshal(body, &payload)
		mu.Lock()
		got = append(got, recordedRequest{
			method: r.Method, path: r.URL.Path,
			auth: r.Header.Get("Authorization"), ctype: r.Header.Get("Content-Type"),
			tags: payload.Tags,
		})
		mu.Unlock()
		if status != http.StatusOK {
			w.WriteHeader(status)
			_, _ = w.Write([]byte("frontend-body-must-not-leak"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"revalidated":true}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &got
}

func TestNewDisabledWhenHalfConfigured(t *testing.T) {
	if New("", "secret") != nil || New("https://example.com", "") != nil || New("", "") != nil {
		t.Fatal("New must return nil when either half is empty")
	}
	if New("https://example.com/", "secret") == nil {
		t.Fatal("New with both halves set must return a client")
	}
	var nilClient *Client
	if nilClient.Enabled() {
		t.Error("nil client must report disabled")
	}
	if err := nilClient.Invalidate(context.Background(), "public-projects"); err != nil {
		t.Errorf("nil client Invalidate = %v, want nil (no-op)", err)
	}
	// Bust on a nil/disabled client must be a silent no-op, not a panic.
	Bust(context.Background(), nil, nil, "public-projects")
	Bust(nil, nilClient, nil, "")
}

func TestInvalidatePostsTagsWithAuth(t *testing.T) {
	srv, got := recordingServer(t, http.StatusOK)
	c := New(srv.URL+"/", "s3cr3t")
	if c == nil || !c.Enabled() {
		t.Fatal("expected enabled client")
	}
	err := c.Invalidate(context.Background(),
		" public-projects ", "", "public-projects", "public-project-foo", "public-project-foo")
	if err != nil {
		t.Fatalf("Invalidate: %v", err)
	}
	if len(*got) != 1 {
		t.Fatalf("requests = %d, want 1", len(*got))
	}
	req := (*got)[0]
	if req.method != http.MethodPost || req.path != "/api/revalidate" {
		t.Errorf("request = %s %s, want POST /api/revalidate", req.method, req.path)
	}
	if req.auth != "Bearer s3cr3t" {
		t.Errorf("authorization = %q, want Bearer s3cr3t", req.auth)
	}
	if req.ctype != "application/json" {
		t.Errorf("content-type = %q, want application/json", req.ctype)
	}
	want := []string{"public-projects", "public-project-foo"}
	if strings.Join(req.tags, ",") != strings.Join(want, ",") {
		t.Errorf("tags = %v, want %v (deduped, trimmed, empties dropped)", req.tags, want)
	}
}

func TestInvalidateEmptyTagsMakesNoRequest(t *testing.T) {
	srv, got := recordingServer(t, http.StatusOK)
	c := New(srv.URL, "s3cr3t")
	if err := c.Invalidate(context.Background()); err != nil {
		t.Fatalf("Invalidate(): %v", err)
	}
	if err := c.Invalidate(context.Background(), "", "  "); err != nil {
		t.Fatalf("Invalidate(empty tags): %v", err)
	}
	if len(*got) != 0 {
		t.Errorf("requests = %d, want 0", len(*got))
	}
}

func TestInvalidateNon2xxErrorsWithStatusOnly(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusServiceUnavailable} {
		srv, _ := recordingServer(t, status)
		c := New(srv.URL, "wrong")
		err := c.Invalidate(context.Background(), "public-projects")
		if err == nil {
			t.Fatalf("status %d: expected error", status)
		}
		if !strings.Contains(err.Error(), fmt.Sprint(status)) {
			t.Errorf("status %d: error %q must carry the status", status, err)
		}
		if strings.Contains(err.Error(), "must-not-leak") {
			t.Errorf("status %d: error leaked the response body: %q", status, err)
		}
	}
}

func TestInvalidateChunksOver50Tags(t *testing.T) {
	srv, got := recordingServer(t, http.StatusOK)
	c := New(srv.URL, "s3cr3t")
	tags := make([]string, 0, 120)
	for i := range 120 {
		tags = append(tags, fmt.Sprintf("public-project-p%d", i))
	}
	if err := c.Invalidate(context.Background(), tags...); err != nil {
		t.Fatalf("Invalidate: %v", err)
	}
	if len(*got) != 3 {
		t.Fatalf("requests = %d, want 3 chunks (50/50/20)", len(*got))
	}
	wantSizes := []int{50, 50, 20}
	seen := 0
	for i, req := range *got {
		if len(req.tags) != wantSizes[i] {
			t.Errorf("chunk %d size = %d, want %d", i, len(req.tags), wantSizes[i])
		}
		seen += len(req.tags)
	}
	if seen != 120 {
		t.Errorf("total tags sent = %d, want 120", seen)
	}
	if (*got)[2].tags[0] != "public-project-p100" {
		t.Errorf("last chunk starts at %q, want public-project-p100", (*got)[2].tags[0])
	}
}

func TestBustSurvivesCancelledContext(t *testing.T) {
	// The whole point of Bust: a client disconnect (cancelled request
	// ctx) right after the mutation committed must not lose the bust.
	srv, got := recordingServer(t, http.StatusOK)
	c := New(srv.URL, "s3cr3t")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	Bust(ctx, c, nil, TagProjects, ProjectTag("foo"))
	if len(*got) != 1 {
		t.Fatalf("requests = %d, want 1 despite cancelled caller ctx", len(*got))
	}
	if strings.Join((*got)[0].tags, ",") != "public-projects,public-project-foo" {
		t.Errorf("tags = %v", (*got)[0].tags)
	}
}

func TestSlugTagHelpers(t *testing.T) {
	if ProjectTag("foo") != "public-project-foo" || ArticleTag("bar") != "public-article-bar" {
		t.Error("slug helpers must prefix the slug")
	}
	if ProjectTag("") != "" || ArticleTag("  ") != "" {
		t.Error("empty slug must yield an empty tag (dropped by dedupe)")
	}
}
