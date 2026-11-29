// DONE: PRD 6.3 (RequireAdmin middleware) / STANDARDS A, D
package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"net/http"
	"strings"

	"github.com/davinakmalyasha/agents-proxy/internal/requestip"
)

type adminActorKey struct{}

// AdminActor returns the audit-safe identity that RequireAdmin attached to
// the request. It is an ADMIN_API_KEY fingerprint, never the key itself.
// Empty means the request did not pass the admin gate.
func AdminActor(ctx context.Context) string {
	actor, _ := ctx.Value(adminActorKey{}).(string)
	return actor
}

// adminFingerprint is stable for one configured key and reveals nothing
// useful about it: 128 bits of SHA-256. The old 48-bit prefix was short
// enough to be a searchable verifier for a low-entropy key; 128 bits is
// not. It distinguishes keys across rotations without putting the secret
// in a database or log line.
func adminFingerprint(key string) string {
	sum := sha256.Sum256([]byte(key))
	return "admin-key:" + hex.EncodeToString(sum[:16])
}

// hashKey normalises a secret to a fixed-length digest before a
// constant-time comparison, so the comparison cannot leak the expected
// secret's length.
func hashKey(s string) string {
	sum := sha256.Sum256([]byte(s))
	return string(sum[:])
}

// auditAdminDenied records a failed admin authentication. The admin gate
// runs before AdminAudit, so without this line brute force against the
// single admin key is completely invisible.
func auditAdminDenied(r *http.Request, presented string) {
	attrs := []any{
		"remote_addr", requestip.ClientIP(r),
		"path", r.URL.Path,
	}
	if presented != "" {
		sum := sha256.Sum256([]byte(presented))
		attrs = append(attrs, "presented", "admin-key:"+hex.EncodeToString(sum[:8]))
	}
	slog.Warn("admin auth denied", attrs...)
}

// RequireAdmin validates Authorization: Bearer <ADMIN_API_KEY>.
// On miss, writes 401 and aborts.
func RequireAdmin(adminKey string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if adminKey == "" {
				http.Error(w, `{"error":"admin surface disabled"}`, http.StatusServiceUnavailable)
				return
			}
			h := r.Header.Get("Authorization")
			if !strings.HasPrefix(h, "Bearer ") {
				auditAdminDenied(r, "")
				http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
			got := strings.TrimPrefix(h, "Bearer ")
			// Hash both sides first: subtle.ConstantTimeCompare leaks the
			// length of the expected key on a mismatch, and the admin key
			// is a long-lived singleton.
			if !Equal(hashKey(got), hashKey(adminKey)) {
				auditAdminDenied(r, got)
				http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
			ctx := context.WithValue(r.Context(), adminActorKey{}, adminFingerprint(adminKey))
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}
