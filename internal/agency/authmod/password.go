// Package auth implements human authentication: cookie login/logout/me,
// password change, email OTP second step, and Google sign-in.
package auth

import (
	"strings"

	"golang.org/x/crypto/bcrypt"

	platformauth "github.com/davinakmalyasha/agents-proxy/internal/agency/auth"
)

// NormalizeEmail lowercases and trims for case-insensitive uniqueness.
func NormalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

// dummyHash burns comparable time when the user does not exist, preventing
// user-enumeration via timing. Generate it at the same cost as real hashes:
// a fixed cost-12 hash made unknown users measurably slower than real ones.
var dummyHash = func() string {
	h, err := bcrypt.GenerateFromPassword([]byte("login-timing-equalizer-not-a-password"), bcrypt.DefaultCost)
	if err != nil {
		return ""
	}
	return string(h)
}()

// SecureCompare checks the password, or burns time and fails when hash is "".
func SecureCompare(password, hash string) bool {
	target := hash
	if target == "" {
		target = dummyHash
	}
	ok := bcrypt.CompareHashAndPassword([]byte(target), []byte(password)) == nil
	return ok && hash != ""
}

// ValidPassword delegates to the shared policy (agency/auth).
func ValidPassword(password string) bool { return platformauth.ValidPassword(password) }
