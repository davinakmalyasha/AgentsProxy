package shared

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

var codeRe = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// TestErrorCatalog_Shape pins the catalog's invariants: stable
// snake_case codes, non-empty Indonesian text, no blank entries.
func TestErrorCatalog_Shape(t *testing.T) {
	for key, e := range errorCatalog {
		if key == "" {
			t.Fatal("empty catalog key")
		}
		if !codeRe.MatchString(e.code) {
			t.Errorf("key %q: code %q is not snake_case", key, e.code)
		}
		if strings.TrimSpace(e.text) == "" {
			t.Errorf("key %q: empty message", key)
		}
		if e.text == key {
			t.Errorf("key %q: message equals key (untranslated?)", key)
		}
	}
}

// TestErrorCatalog_Complete walks every non-test Go file in the
// dblessing backend and asserts each error key handed to the writer
// (directly, via errValidation/errConflict, or returned from a
// validate* helper) is catalogued. Without this, an English string
// could silently reach a tenant again.
func TestErrorCatalog_Complete(t *testing.T) {
	backendDir, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	keys := map[string]string{} // key -> file:line

	files, err := filepath.Glob(filepath.Join(backendDir, "*", "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		record := func(lit *ast.BasicLit) {
			if lit == nil || lit.Kind != token.STRING {
				return
			}
			s, err := strconv.Unquote(lit.Value)
			if err == nil {
				keys[s] = fset.Position(lit.Pos()).String()
			}
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.CallExpr:
				switch fn := x.Fun.(type) {
				case *ast.SelectorExpr:
					if fn.Sel.Name == "WriteJSONError" && len(x.Args) == 3 {
						if lit, ok := x.Args[2].(*ast.BasicLit); ok {
							record(lit)
						}
					}
				case *ast.Ident:
					// Package-local calls in shared.go pass the key as
					// the LAST argument (WriteJSONError(w, status, key));
					// errValidation/errConflict take it first.
					switch fn.Name {
					case "WriteJSONError":
						if len(x.Args) >= 1 {
							if lit, ok := x.Args[len(x.Args)-1].(*ast.BasicLit); ok {
								record(lit)
							}
						}
					case "errValidation", "errConflict":
						if len(x.Args) >= 1 {
							if lit, ok := x.Args[0].(*ast.BasicLit); ok {
								record(lit)
							}
						}
					}
				}
			case *ast.FuncDecl:
				// validate* helpers return user-facing error keys;
				// collect their literal returns ("" = no error).
				if x.Name == nil || !strings.HasPrefix(x.Name.Name, "validate") || x.Body == nil {
					return true
				}
				ast.Inspect(x.Body, func(m ast.Node) bool {
					ret, ok := m.(*ast.ReturnStmt)
					if !ok {
						return true
					}
					for _, r := range ret.Results {
						if bl, ok := r.(*ast.BasicLit); ok && bl.Kind == token.STRING {
							if s, err := strconv.Unquote(bl.Value); err == nil && s != "" {
								keys[s] = fset.Position(bl.Pos()).String()
							}
						}
					}
					return false
				})
			}
			return true
		})
	}

	if len(keys) < 100 {
		t.Fatalf("scanned only %d keys — walker likely broke", len(keys))
	}
	// Package-local shared.go keys must be seen too (regression guard:
	// the walker used to read Args[0] — the ResponseWriter — for
	// ident WriteJSONError calls and silently skipped them all).
	for _, k := range []string{"password change required", "staff session required", "recent authentication required", "invalid json"} {
		if _, ok := keys[k]; !ok {
			t.Errorf("walker missed package-local key %q", k)
		}
	}
	for key, pos := range keys {
		if _, ok := lookupError(key); !ok {
			t.Errorf("uncatalogued error key %q at %s", key, pos)
		}
	}

	// Keys built dynamically by validatePatch (field name + suffix).
	for _, k := range []string{
		"hero_image_url_invalid", "qris_image_url_invalid",
		"kos_name_too_long", "tagline_too_long", "address_too_long",
		"maps_query_too_long", "description_too_long", "house_rules_too_long",
		"bank_instructions_too_long",
	} {
		if _, ok := lookupError(k); !ok {
			t.Errorf("dynamic catalog key %q missing", k)
		}
	}
	// Parameterised status-transition keys.
	for _, k := range []string{
		prefixTicketTransition + "open → resolved",
		prefixRoomTransition + "vacant → maintenance",
	} {
		if _, ok := lookupError(k); !ok {
			t.Errorf("parameterised key %q not resolvable", k)
		}
	}
}

// TestWriteJSONError_Envelope pins the wire shape: Indonesian prose
// under `error` (platform-compatible) plus the machine `code`, and the
// pass-through + HTTP status for an unknown key.
func TestWriteJSONError_Envelope(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteJSONError(rec, http.StatusConflict, "email already registered")
	if rec.Code != http.StatusConflict {
		t.Fatalf("status=%d want 409", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("content-type=%q", ct)
	}
	var body ErrorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v (%s)", err, rec.Body.String())
	}
	if body.Code != "email_taken" {
		t.Fatalf("code=%q want email_taken", body.Code)
	}
	if body.Error != "Email sudah terdaftar. Gunakan email lain." {
		t.Fatalf("error=%q", body.Error)
	}
	// Unknown key is passed through verbatim so a missed catalog entry
	// is visible instead of silently swallowed.
	rec = httptest.NewRecorder()
	WriteJSONError(rec, http.StatusBadRequest, "brand new key")
	body = ErrorBody{}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Error != "brand new key" || body.Code != "error" {
		t.Fatalf("fallback body=%+v", body)
	}
}
