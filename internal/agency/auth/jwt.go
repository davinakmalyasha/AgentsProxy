package auth

import (
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// Claims is the JWT payload for cookie sessions.
type Claims struct {
	UserID       int64  `json:"userId"`
	Role         string `json:"role"`
	TokenVersion int    `json:"tokenVersion"`
	// SessionStartedAt is immutable across sliding refreshes. IssuedAt is
	// necessarily reset when a token is re-signed, so it cannot enforce the
	// absolute session lifetime by itself.
	SessionStartedAt *jwt.NumericDate `json:"session_started_at,omitempty"`
	jwt.RegisteredClaims
}

// SignJWT issues a signed session token whose absolute lifetime starts now.
func SignJWT(secret string, ttl time.Duration, userID int64, role string, tokenVersion int) (string, error) {
	return SignJWTFrom(secret, ttl, userID, role, tokenVersion, time.Now())
}

// SignJWTFrom issues a refreshed token while preserving the original
// session start. The caller must pass the first issue time from the token
// being refreshed, not time.Now().
func SignJWTFrom(secret string, ttl time.Duration, userID int64, role string, tokenVersion int, startedAt time.Time) (string, error) {
	if len(secret) < 32 {
		return "", fmt.Errorf("auth: JWT secret must be at least 32 characters")
	}
	now := time.Now()
	if startedAt.IsZero() {
		startedAt = now
	}
	claims := Claims{
		UserID:           userID,
		Role:             role,
		TokenVersion:     tokenVersion,
		SessionStartedAt: jwt.NewNumericDate(startedAt),
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   fmt.Sprintf("%d", userID),
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(ttl)),
			Issuer:    "dfd-agency",
		},
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	signed, err := token.SignedString([]byte(secret))
	if err != nil {
		return "", fmt.Errorf("auth: sign token: %w", err)
	}
	return signed, nil
}

// SessionStart returns the immutable start of the session, falling back to
// IssuedAt for tokens minted before SessionStartedAt existed.
func (c *Claims) SessionStart() time.Time {
	if c == nil {
		return time.Time{}
	}
	if c.SessionStartedAt != nil {
		return c.SessionStartedAt.Time
	}
	if c.IssuedAt != nil {
		return c.IssuedAt.Time
	}
	return time.Time{}
}

// ParseJWT verifies a token and returns its claims.
func ParseJWT(secret, token string) (*Claims, error) {
	parsed, err := jwt.ParseWithClaims(token, &Claims{}, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("auth: unexpected signing method %v", t.Header["alg"])
		}
		return []byte(secret), nil
	},
		jwt.WithValidMethods([]string{"HS256"}),
		// SignJWT has always stamped this issuer; nothing verified it.
		// Enforcing it means another service that happens to share the
		// HMAC secret cannot mint tokens this plane accepts.
		jwt.WithIssuer("dfd-agency"),
		jwt.WithExpirationRequired(),
	)
	if err != nil {
		return nil, fmt.Errorf("auth: parse token: %w", err)
	}
	claims, ok := parsed.Claims.(*Claims)
	if !ok || !parsed.Valid {
		return nil, fmt.Errorf("auth: invalid token claims")
	}
	return claims, nil
}
