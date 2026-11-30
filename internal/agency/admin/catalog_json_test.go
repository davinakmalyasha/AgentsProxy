package admin

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/davinakmalyasha/agents-proxy/internal/agency/jsonarg"
)

// Regression: passing raw bytes for jsonb columns 500'd in production
// ("invalid input syntax for type json") because the pooler rejects
// bytea-typed params. Every jsonb write now goes through validated text;
// garbage becomes a 422 naming the field.
func TestCreatePackageRejectsInvalidJSON(t *testing.T) {
	pool, ctx := adminTestDB(t)
	store := NewStore(pool)
	_, err := store.CreatePackage(ctx, ManagePackage{
		Name: "REPRO", Slug: "repro-bad-json", Price: 1,
		Features: json.RawMessage(`not json`), IsActive: true,
	})
	var bad *jsonarg.InvalidError
	if !errors.As(err, &bad) || bad.Field != "features" {
		t.Fatalf("want InvalidError{features}, got %v", err)
	}
}

func TestCreateProjectRejectsInvalidJSON(t *testing.T) {
	pool, ctx := adminTestDB(t)
	store := NewStore(pool)
	_, err := store.CreateProject(ctx, ManageProject{
		Title: "REPRO", Slug: "repro-bad-json", ClientName: "x",
		Description: "x", Duration: "x",
		TechStack:   json.RawMessage(`{oops`),
	})
	var bad *jsonarg.InvalidError
	if !errors.As(err, &bad) || bad.Field != "techStack" {
		t.Fatalf("want InvalidError{techStack}, got %v", err)
	}
}

func TestCreateArticleRejectsInvalidJSON(t *testing.T) {
	pool, ctx := adminTestDB(t)
	store := NewStore(pool)
	_, err := store.CreateArticle(ctx, ManageArticle{
		Title: "REPRO", Slug: "repro-bad-json", Content: "x",
		Tags: json.RawMessage(`[`),
	}, nil)
	var bad *jsonarg.InvalidError
	if !errors.As(err, &bad) || bad.Field != "tags" {
		t.Fatalf("want InvalidError{tags}, got %v", err)
	}
}
