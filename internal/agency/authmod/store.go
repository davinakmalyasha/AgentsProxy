package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	platformauth "github.com/davinakmalyasha/agents-proxy/internal/agency/auth"
)

// Store owns auth reads/writes.
type Store struct {
	pool *pgxpool.Pool
}

// NewStore builds an auth Store.
func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

func int64Ptr(n pgtype.Int8) *int64 {
	if !n.Valid {
		return nil
	}
	v := n.Int64
	return &v
}

func textPtr(t pgtype.Text) *string {
	if !t.Valid {
		return nil
	}
	v := t.String
	return &v
}

// User is the authenticated profile. PasswordLoginEnabled is deliberately
// not serialized: it is an authentication policy, not a public profile field.
type User struct {
	ID                   int64  `json:"id"`
	Username             string `json:"username"`
	Email                string `json:"email"`
	Role                 string `json:"role"`
	PasswordLoginEnabled bool   `json:"-"`
}

// LoginResult carries the user plus the session material.
type LoginResult struct {
	User         User
	TokenVersion int
}

// FindForLogin returns the user row for credential checking, or pgx.ErrNoRows.
func (s *Store) FindForLogin(ctx context.Context, email string) (User, string, int, *time.Time, error) {
	var (
		u       User
		hash    string
		version int
		deleted pgtype.Timestamptz
	)
	err := s.pool.QueryRow(ctx, `SELECT id, username, email, password_hash, role, token_version, deleted_at, password_login_enabled
		FROM users WHERE email = $1`, NormalizeEmail(email),
	).Scan(&u.ID, &u.Username, &u.Email, &hash, &u.Role, &version, &deleted, &u.PasswordLoginEnabled)
	if err != nil {
		return User{}, "", 0, nil, err
	}
	var deletedAt *time.Time
	if deleted.Valid {
		v := deleted.Time
		deletedAt = &v
	}
	return u, hash, version, deletedAt, nil
}

// FindForLoginIdentity resolves email or username to the credential row,
// or pgx.ErrNoRows. Emails match case-insensitively, usernames exactly.
func (s *Store) FindForLoginIdentity(ctx context.Context, identity string) (User, string, int, *time.Time, error) {
	identity = strings.TrimSpace(identity)
	if strings.Contains(identity, "@") {
		return s.FindForLogin(ctx, identity)
	}
	var (
		u       User
		hash    string
		version int
		deleted pgtype.Timestamptz
	)
	err := s.pool.QueryRow(ctx, `SELECT id, username, email, password_hash, role, token_version, deleted_at, password_login_enabled
		FROM users WHERE username = $1`, identity,
	).Scan(&u.ID, &u.Username, &u.Email, &hash, &u.Role, &version, &deleted, &u.PasswordLoginEnabled)
	if err != nil {
		return User{}, "", 0, nil, err
	}
	var deletedAt *time.Time
	if deleted.Valid {
		v := deleted.Time
		deletedAt = &v
	}
	return u, hash, version, deletedAt, nil
}

// BumpTokenVersion invalidates every session for the user.
func (s *Store) BumpTokenVersion(ctx context.Context, userID int64) error {
	_, err := s.pool.Exec(ctx, `UPDATE users SET token_version = token_version + 1 WHERE id = $1`, userID)
	return err
}

// GetProfile returns the public profile, or pgx.ErrNoRows.
func (s *Store) GetProfile(ctx context.Context, userID int64) (*User, error) {
	var u User
	err := s.pool.QueryRow(ctx, `SELECT id, username, email, role FROM users
		WHERE id = $1 AND deleted_at IS NULL`, userID).Scan(&u.ID, &u.Username, &u.Email, &u.Role)
	if err != nil {
		return nil, err
	}
	return &u, nil
}

// OTP policy: 6 digits, 10-minute life, 5 attempts, single use.
const (
	OTPLength      = 6
	OTPTTL         = 10 * time.Minute
	OTPMaxAttempts = 5
)

// HashOTPCode hashes a plaintext code for storage (SHA-256 hex).
func HashOTPCode(code string) string {
	sum := sha256.Sum256([]byte(code))
	return hex.EncodeToString(sum[:])
}

// HashSignupSecret hashes the opaque capability returned only to the browser
// that started a signup or OTP challenge. The database stores this hash, not
// the bearer value.
func HashSignupSecret(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// CreateLoginOTP stores a code hash and an opaque challenge hash, and
// invalidates older unused codes for the same user.
func (s *Store) CreateLoginOTP(ctx context.Context, userID int64, codeHash, challengeHash string, ttl time.Duration) error {
	_, err := s.pool.Exec(ctx, `UPDATE login_otps SET used_at = now()
		WHERE user_id = $1 AND used_at IS NULL`, userID)
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx, `INSERT INTO login_otps (user_id, code_hash, challenge_hash, expires_at)
		VALUES ($1, $2, $3, now() + ($4::text)::interval)`,
		userID, codeHash, challengeHash, ttl.String())
	return err
}

// VerifyLoginOTP checks the code for a user ID. Kept for callers that
// already have a verified user. The HTTP handler uses the challenge variant
// so an attacker cannot burn an OTP by guessing sequential user IDs.
func (s *Store) VerifyLoginOTP(ctx context.Context, userID int64, code string) (bool, bool, error) {
	_, ok, locked, err := s.verifyLoginOTP(ctx, "user_id", userID, code)
	return ok, locked, err
}

// VerifyLoginOTPByChallenge resolves the OTP by the opaque challenge issued
// after a correct password, never by a client-supplied user ID.
func (s *Store) VerifyLoginOTPByChallenge(ctx context.Context, challengeHash, code string) (int64, bool, bool, error) {
	return s.verifyLoginOTP(ctx, "challenge_hash", challengeHash, code)
}

func (s *Store) verifyLoginOTP(ctx context.Context, column string, value any, code string) (int64, bool, bool, error) {
	// column is a fixed internal token, never request input.
	var (
		id       int64
		userID   int64
		hash     string
		attempts int
		expiry   time.Time
		used     pgtype.Timestamptz
	)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, false, false, err
	}
	defer tx.Rollback(ctx)
	query := `SELECT id, user_id, code_hash, attempts, expires_at, used_at
		FROM login_otps WHERE ` + column + ` = $1 AND used_at IS NULL
		ORDER BY created_at DESC LIMIT 1 FOR UPDATE`
	if err := tx.QueryRow(ctx, query, value).Scan(&id, &userID, &hash, &attempts, &expiry, &used); err != nil {
		return 0, false, false, err
	}
	if used.Valid || time.Now().After(expiry) {
		return 0, false, false, nil
	}
	if attempts >= OTPMaxAttempts {
		return 0, false, true, nil
	}
	if subtle.ConstantTimeCompare([]byte(hash), []byte(HashOTPCode(code))) != 1 {
		if _, err := tx.Exec(ctx, `UPDATE login_otps SET attempts = attempts + 1 WHERE id = $1`, id); err != nil {
			return 0, false, false, err
		}
		if err := tx.Commit(ctx); err != nil {
			return 0, false, false, err
		}
		if attempts+1 >= OTPMaxAttempts {
			return 0, false, true, nil
		}
		return 0, false, false, nil
	}
	if _, err := tx.Exec(ctx, `UPDATE login_otps SET used_at = now(), attempts = attempts + 1 WHERE id = $1`, id); err != nil {
		return 0, false, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, false, false, err
	}
	return userID, true, false, nil
}

// FindByGoogleSub returns the user linked to a Google subject, or
// pgx.ErrNoRows.
func (s *Store) FindByGoogleSub(ctx context.Context, sub string) (User, int, error) {
	var (
		u       User
		version int
	)
	err := s.pool.QueryRow(ctx, `SELECT id, username, email, role, token_version
		FROM users WHERE google_sub = $1 AND deleted_at IS NULL`, sub,
	).Scan(&u.ID, &u.Username, &u.Email, &u.Role, &version)
	if err != nil {
		return User{}, 0, err
	}
	return u, version, nil
}

// LinkGoogleSub binds a Google subject to an existing user.
func (s *Store) LinkGoogleSub(ctx context.Context, userID int64, sub string) error {
	_, err := s.pool.Exec(ctx, `UPDATE users SET google_sub = $1 WHERE id = $2 AND deleted_at IS NULL`, sub, userID)
	return err
}

// FindByEmail returns the login row for a normalized email, or
// pgx.ErrNoRows. Used to link Google sign-ins to existing accounts.
func (s *Store) FindByEmail(ctx context.Context, email string) (User, int, error) {
	u, hash, version, deletedAt, err := s.FindForLogin(ctx, email)
	if err != nil {
		return User{}, 0, err
	}
	_ = hash
	if deletedAt != nil {
		return User{}, 0, pgx.ErrNoRows
	}
	return u, version, nil
}

// CreateClientUser inserts a JIT-provisioned CLIENT from Google sign-in.
// The password is an unusable placeholder: Google is the credential.
func (s *Store) CreateClientUser(ctx context.Context, username, email, sub string) (User, int, error) {
	// A Google-only account must not have a derivable password. The old code
	// stored bcrypt("unusable-"+username), and username is derived from the
	// Google display name/email. The placeholder is random and the
	// password-login route is disabled for this row.
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return User{}, 0, err
	}
	hash, err := platformauth.HashPassword(hex.EncodeToString(raw[:]))
	if err != nil {
		return User{}, 0, err
	}
	var (
		u       User
		version int
	)
	err = s.pool.QueryRow(ctx, `INSERT INTO users
		(username, email, password_hash, role, google_sub, password_login_enabled)
		VALUES ($1, $2, $3, 'CLIENT', $4, false)
		RETURNING id, username, email, role, token_version, password_login_enabled`,
		username, NormalizeEmail(email), hash, sub,
	).Scan(&u.ID, &u.Username, &u.Email, &u.Role, &version, &u.PasswordLoginEnabled)
	if err != nil {
		return User{}, 0, err
	}
	return u, version, nil
}

// UsernameTaken reports whether a username is already claimed.
func (s *Store) UsernameTaken(ctx context.Context, username string) (bool, error) {
	var n int
	err := s.pool.QueryRow(ctx, `SELECT count(*) FROM users WHERE username = $1`, username).Scan(&n)
	return n > 0, err
}

// SignupRequest is a pending email-verified client signup.
type SignupRequest struct {
	ID        int64
	Username  string
	Email     string
	ExpiresAt time.Time
	Attempts  int
}

// CreateSignup stores a new pending signup and returns its id. It is
// deliberately insert-only while an earlier signup for the same email is
// still pending: the old upsert let any anonymous caller replace a victim's
// pending password hash and verification code. Expired/consumed rows are
// removed first so a legitimate retry can proceed after the TTL.
func (s *Store) CreateSignup(ctx context.Context, username, email, passwordHash, codeHash, secretHash string, ttl time.Duration) (int64, error) {
	email = NormalizeEmail(email)
	var exists bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS(
		SELECT 1 FROM users WHERE email = $1 AND deleted_at IS NULL)`, email,
	).Scan(&exists); err != nil {
		return 0, err
	}
	if exists {
		return 0, errEmailTaken
	}
	_, _ = s.pool.Exec(ctx, `DELETE FROM signup_requests
		WHERE email = $1 AND (consumed_at IS NOT NULL OR expires_at < now())`, email)
	// Opportunistic hygiene: dropped-off pending signups are worthless.
	_, _ = s.pool.Exec(ctx, `DELETE FROM signup_requests
		WHERE created_at < now() - interval '24 hours'`)

	var id int64
	err := s.pool.QueryRow(ctx, `INSERT INTO signup_requests
		(username, email, password_hash, code_hash, secret_hash, expires_at)
		VALUES ($1,$2,$3,$4,$5, now() + ($6::text)::interval)
		ON CONFLICT (email) DO NOTHING
		RETURNING id`,
		strings.TrimSpace(username), email, passwordHash, codeHash, secretHash, ttl.String(),
	).Scan(&id)
	if err == pgx.ErrNoRows {
		return 0, errSignupPending
	}
	return id, err
}

// DeleteSignup removes a pending signup after a delivery failure so a
// transient mail outage does not squat the address for the full TTL.
func (s *Store) DeleteSignup(ctx context.Context, id int64) error {
	_, err := s.pool.Exec(ctx,
		`DELETE FROM signup_requests WHERE id = $1 AND consumed_at IS NULL`, id)
	return err
}

// VerifySignup checks a code and atomically creates the CLIENT. It returns
// (user, tokenVersion, ok, locked). A username race is resolved by trying
// deterministic suffixes inside the same transaction.
func (s *Store) VerifySignup(ctx context.Context, signupID int64, secret, code string) (User, int, bool, bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return User{}, 0, false, false, err
	}
	defer tx.Rollback(ctx)

	var (
		username     string
		email        string
		passwordHash string
		codeHash     string
		attempts     int
		expiry       time.Time
		consumed     pgtype.Timestamptz
	)
	err = tx.QueryRow(ctx, `SELECT username, email, password_hash, code_hash, attempts, expires_at, consumed_at
		FROM signup_requests WHERE id = $1 AND secret_hash = $2 FOR UPDATE`,
		signupID, HashSignupSecret(secret),
	).Scan(&username, &email, &passwordHash, &codeHash, &attempts, &expiry, &consumed)
	if err != nil {
		return User{}, 0, false, false, err
	}
	if consumed.Valid || time.Now().After(expiry) {
		return User{}, 0, false, false, nil
	}
	if attempts >= OTPMaxAttempts {
		return User{}, 0, false, true, nil
	}
	if subtle.ConstantTimeCompare([]byte(codeHash), []byte(HashOTPCode(code))) != 1 {
		if _, err := tx.Exec(ctx, `UPDATE signup_requests SET attempts = attempts + 1 WHERE id = $1`, signupID); err != nil {
			return User{}, 0, false, false, err
		}
		if err := tx.Commit(ctx); err != nil {
			return User{}, 0, false, false, err
		}
		if attempts+1 >= OTPMaxAttempts {
			return User{}, 0, false, true, nil
		}
		return User{}, 0, false, false, nil
	}

	// The email could have been claimed after registration (admin create,
	// another signup). Fail cleanly instead of relying on a raw 23505.
	var taken bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(
		SELECT 1 FROM users WHERE email = $1 AND deleted_at IS NULL)`, email,
	).Scan(&taken); err != nil {
		return User{}, 0, false, false, err
	}
	if taken {
		return User{}, 0, false, false, errEmailTaken
	}

	var (
		u       User
		version int
	)
	base := strings.TrimSpace(username)
	if base == "" {
		base = "client"
	}
	for i := 0; i < 50; i++ {
		candidate := base
		if i > 0 {
			candidate = fmt.Sprintf("%s%d", base, i+1)
		}
		err = tx.QueryRow(ctx, `INSERT INTO users
			(username, email, password_hash, role, password_login_enabled)
			VALUES ($1,$2,$3,'CLIENT',true)
			ON CONFLICT DO NOTHING
			RETURNING id, username, email, role, token_version, password_login_enabled`,
			candidate, email, passwordHash,
		).Scan(&u.ID, &u.Username, &u.Email, &u.Role, &version, &u.PasswordLoginEnabled)
		if err == nil {
			break
		}
		if err != pgx.ErrNoRows {
			return User{}, 0, false, false, err
		}
		// Username collision: try the next suffix.
	}
	if err != nil {
		return User{}, 0, false, false, fmt.Errorf("signup: no free username for %q", base)
	}

	if _, err := tx.Exec(ctx, `UPDATE signup_requests SET consumed_at = now(), attempts = attempts + 1
		WHERE id = $1`, signupID); err != nil {
		return User{}, 0, false, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return User{}, 0, false, false, err
	}
	return u, version, true, false, nil
}

// ResendSignup rotates the code for a pending signup and returns its email.
// It requires the original opaque secret and never resets the attempt count:
// resetting attempts allowed an anonymous caller to brute-force a 6-digit
// code indefinitely.
func (s *Store) ResendSignup(ctx context.Context, signupID int64, secret, codeHash string, ttl time.Duration) (string, error) {
	var email string
	err := s.pool.QueryRow(ctx, `UPDATE signup_requests
		SET code_hash = $1, expires_at = now() + ($4::text)::interval
		WHERE id = $2 AND secret_hash = $3 AND consumed_at IS NULL
		  AND expires_at > now()
		RETURNING email`,
		codeHash, signupID, HashSignupSecret(secret), ttl.String(),
	).Scan(&email)
	return email, err
}

// ChangePassword verifies the current password, sets the new hash, bumps the
// token version so other sessions die, and returns the new version. The read
// and write share one row-locked transaction: two concurrent requests cannot
// both validate the old password and then overwrite each other's new hash.
func (s *Store) ChangePassword(ctx context.Context, userID int64, currentPassword, newHash string) (int, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)

	var hash string
	if err := tx.QueryRow(ctx, `SELECT password_hash FROM users
		WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`, userID).Scan(&hash); err != nil {
		return 0, err
	}
	if !SecureCompare(currentPassword, hash) {
		return 0, errWrongPassword
	}
	var version int
	if err := tx.QueryRow(ctx, `UPDATE users
		SET password_hash = $1, password_login_enabled = true,
		    token_version = token_version + 1
		WHERE id = $2 AND password_hash = $3 RETURNING token_version`,
		newHash, userID, hash).Scan(&version); err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return version, nil
}

// PasswordResetTTL is the emailed reset-link lifetime.
const PasswordResetTTL = 30 * time.Minute

// HashResetToken hashes a plaintext reset token for storage.
func HashResetToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// CreatePasswordReset invalidates older unused resets for the user and
// stores a new token hash. Returns false when no active password-login
// account exists for the email (the caller answers identically either
// way — no account enumeration).
func (s *Store) CreatePasswordReset(ctx context.Context, email, tokenHash string, ttl time.Duration) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	var userID int64
	err = tx.QueryRow(ctx, `SELECT id FROM users
		WHERE email = $1 AND deleted_at IS NULL AND password_login_enabled`, NormalizeEmail(email),
	).Scan(&userID)
	if err == pgx.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE password_resets SET used_at = now()
		WHERE user_id = $1 AND used_at IS NULL`, userID); err != nil {
		return false, err
	}
	// Opportunistic hygiene: used/expired reset rows are worthless.
	// (The retention purge predates this table; keep the table small
	// at its only write site.)
	_, _ = tx.Exec(ctx, `DELETE FROM password_resets
		WHERE user_id = $1 AND (used_at IS NOT NULL OR expires_at < now())`, userID)
	if _, err := tx.Exec(ctx, `INSERT INTO password_resets (user_id, token_hash, expires_at)
		VALUES ($1, $2, now() + ($3::text)::interval)`, userID, tokenHash, ttl.String()); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}

// ResetPasswordByToken consumes a reset token and sets the new password in
// one transaction, bumping token_version so every existing session dies.
// Returns false for unknown/expired/used tokens.
func (s *Store) ResetPasswordByToken(ctx context.Context, tokenHash, newHash string) (int64, bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback(ctx)
	var (
		id     int64
		userID int64
		expiry time.Time
		usedAt pgtype.Timestamptz
	)
	err = tx.QueryRow(ctx, `SELECT id, user_id, expires_at, used_at FROM password_resets
		WHERE token_hash = $1 FOR UPDATE`, tokenHash,
	).Scan(&id, &userID, &expiry, &usedAt)
	if err != nil {
		if err == pgx.ErrNoRows {
			return 0, false, nil
		}
		return 0, false, err
	}
	if usedAt.Valid || time.Now().After(expiry) {
		return 0, false, nil
	}
	if _, err := tx.Exec(ctx, `UPDATE users SET password_hash = $1,
		password_login_enabled = true, token_version = token_version + 1
		WHERE id = $2 AND deleted_at IS NULL`, newHash, userID); err != nil {
		return 0, false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE password_resets SET used_at = now() WHERE id = $1`, id); err != nil {
		return 0, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, false, err
	}
	return userID, true, nil
}

// TokenVersion returns the current session version for re-issue.
func (s *Store) TokenVersion(ctx context.Context, userID int64) (int, error) {
	var v int
	err := s.pool.QueryRow(ctx, `SELECT token_version FROM users WHERE id = $1 AND deleted_at IS NULL`, userID).Scan(&v)
	return v, err
}

// errWrongPassword distinguishes bad credentials from missing rows.
var errWrongPassword = errSentinel("wrong password")

// errEmailTaken means an email already belongs to an active user.
var errEmailTaken = errSentinel("email already registered")

// errGoogleStaff means a verified Google email matches a staff account.
var errGoogleStaff = errSentinel("google: staff account must use password")

// errSignupPending means an unexpired signup already exists for this email.
// The caller must use the secret/code from that first request (or wait for
// expiry); a second anonymous request may not replace it.
var errSignupPending = errSentinel("signup already pending")

type errSentinel string

func (e errSentinel) Error() string { return string(e) }
