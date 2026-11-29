package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
)

// APIKeyPrefix is the human-readable prefix on every generated agent key.
const APIKeyPrefix = "dfd_agent_"

// APIKey is a newly generated key: the plaintext is shown once, the hash is
// what gets stored.
type APIKey struct {
	Plaintext string
	Prefix    string
	Hash      string
}

// GenerateAPIKey creates a cryptographically random agent API key.
func GenerateAPIKey() (APIKey, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return APIKey{}, fmt.Errorf("auth: generate api key: %w", err)
	}
	plain := APIKeyPrefix + hex.EncodeToString(raw[:])
	return APIKey{
		Plaintext: plain,
		Prefix:    plain[:len(APIKeyPrefix)+8],
		Hash:      HashAPIKey(plain),
	}, nil
}

// HashAPIKey returns the hex SHA-256 digest stored in the database.
func HashAPIKey(plaintext string) string {
	sum := sha256.Sum256([]byte(plaintext))
	return hex.EncodeToString(sum[:])
}

// NormalizeAPIKey trims whitespace and rejects keys without the DFD prefix.
func NormalizeAPIKey(raw string) (string, error) {
	plain := strings.TrimSpace(raw)
	if plain == "" {
		return "", fmt.Errorf("auth: empty api key")
	}
	if !strings.HasPrefix(plain, APIKeyPrefix) {
		return "", fmt.Errorf("auth: api key has invalid prefix")
	}
	return plain, nil
}

// HasScope reports whether the scope set contains the required scope.
// Wildcards are intentionally not honoured: a key must be granted the exact
// capability its route requires.
func HasScope(scopes []string, required string) bool {
	for _, s := range scopes {
		if strings.TrimSpace(s) == required {
			return true
		}
	}
	return false
}

// HasScopeForMethod preserves the legacy "agent" scope while allowing
// read/write keys to use the narrower agent:read / agent:write grants.
func HasScopeForMethod(scopes []string, required, method string) bool {
	if HasScope(scopes, required) {
		return true
	}
	if required != "agent" {
		return false
	}
	if method == http.MethodGet || method == http.MethodHead {
		return HasScope(scopes, "agent:read")
	}
	return HasScope(scopes, "agent:write")
}

// HasAgentToolScopes checks an explicit per-tool capability list. The legacy
// "agent" grant stands in for agent:read/agent:write for compatibility, but
// never for a separate capability such as comms:send.
func HasAgentToolScopes(scopes, required []string) bool {
	for _, scope := range required {
		scope = strings.TrimSpace(scope)
		if strings.HasPrefix(scope, "agent:") {
			if !HasScope(scopes, "agent") && !HasScope(scopes, scope) {
				return false
			}
			continue
		}
		if !HasScope(scopes, scope) {
			return false
		}
	}
	return true
}
