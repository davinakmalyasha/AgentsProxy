package authapi

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/davinakmalyasha/agents-proxy/internal/features/clientctx"
)

const (
	mfaChallengeTTL   = 5 * time.Minute
	mfaEnrollmentTTL  = 5 * time.Minute
	totpPeriod        = int64(30)
	totpDigits        = 6
	mfaSecretSize     = 20
	mfaCiphertextSize = 48 // 12-byte nonce + 20-byte secret + 16-byte GCM tag

	mfaPurposeEnroll = "enroll"
	mfaPurposeVerify = "verify"
)

var errInvalidMFAEnrollment = errors.New("invalid or expired MFA enrollment capability")

type mfaRecord struct {
	Secret         []byte
	RecoveryHashes []string
	Enabled        bool
	LastStep       int64
}

type mfaChallenge struct {
	TenantID string `json:"tenant_id"`
	UserID   string `json:"user_id"`
	Email    string `json:"email"`
}

type mfaEnrollmentCapability struct {
	TenantID string
	UserID   string
}

// ConfigureMFA installs the application-side AES key. The key never enters
// PostgreSQL; only AAD-bound ciphertext is stored.
func (a *Auth) ConfigureMFA(raw string, requireOwners bool) error {
	if strings.TrimSpace(raw) == "" {
		if requireOwners {
			return errors.New("MFA_ENCRYPTION_KEY is required")
		}
		a.mfaKey = nil
		a.requireOwnerMFA = false
		return nil
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(raw))
	if err != nil || len(key) != 32 {
		return errors.New("MFA_ENCRYPTION_KEY must be base64-encoded 32 bytes")
	}
	a.mfaKey = key
	a.requireOwnerMFA = requireOwners
	return nil
}

// mfaAAD is length-prefixed so tenant/user pairs cannot be made ambiguous.
func mfaAAD(tenantID, userID string) []byte {
	return []byte(fmt.Sprintf("agentsproxy:staff-mfa:v1:%d:%s:%d:%s",
		len(tenantID), tenantID, len(userID), userID))
}

func encryptMFASecret(key, plaintext []byte, tenantID, userID string) ([]byte, error) {
	if len(key) != 32 {
		return nil, errors.New("MFA_ENCRYPTION_KEY must be 32 bytes")
	}
	if len(plaintext) != mfaSecretSize {
		return nil, errors.New("MFA secret must be exactly 20 bytes")
	}
	if tenantID == "" || userID == "" {
		return nil, errors.New("MFA encryption requires tenant and user identity")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	sealed := gcm.Seal(nil, nonce, plaintext, mfaAAD(tenantID, userID))
	out := make([]byte, 0, len(nonce)+len(sealed))
	out = append(out, nonce...)
	out = append(out, sealed...)
	if len(out) != mfaCiphertextSize {
		return nil, errors.New("unexpected MFA ciphertext size")
	}
	return out, nil
}

func decryptMFASecret(key, ciphertext []byte, tenantID, userID string) ([]byte, error) {
	if len(key) != 32 {
		return nil, errors.New("MFA_ENCRYPTION_KEY must be 32 bytes")
	}
	if len(ciphertext) != mfaCiphertextSize {
		return nil, errors.New("MFA ciphertext must be exactly 48 bytes")
	}
	if tenantID == "" || userID == "" {
		return nil, errors.New("MFA decryption requires tenant and user identity")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce, sealed := ciphertext[:gcm.NonceSize()], ciphertext[gcm.NonceSize():]
	plaintext, err := gcm.Open(nil, nonce, sealed, mfaAAD(tenantID, userID))
	if err != nil {
		return nil, fmt.Errorf("MFA ciphertext authentication failed: %w", err)
	}
	if len(plaintext) != mfaSecretSize {
		return nil, errors.New("decrypted MFA secret must be exactly 20 bytes")
	}
	return plaintext, nil
}

func generateTOTPSecret() ([]byte, string, error) {
	raw := make([]byte, mfaSecretSize)
	if _, err := rand.Read(raw); err != nil {
		return nil, "", err
	}
	secret := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(raw)
	return raw, secret, nil
}

func totpCode(secret []byte, step int64) string {
	var counter [8]byte
	binary.BigEndian.PutUint64(counter[:], uint64(step))
	mac := hmac.New(sha1.New, secret)
	_, _ = mac.Write(counter[:])
	sum := mac.Sum(nil)
	offset := sum[len(sum)-1] & 0x0f
	value := (binary.BigEndian.Uint32(sum[offset:offset+4]) & 0x7fffffff) % 1000000
	return fmt.Sprintf("%0*d", totpDigits, value)
}

func validateTOTP(secret []byte, code string, lastStep int64) (int64, bool) {
	// Never let a missing/corrupt secret become the deterministic empty-key
	// TOTP accepted by HMAC. This is enforced again after decryption.
	if len(secret) != mfaSecretSize || len(code) != totpDigits {
		return 0, false
	}
	for _, c := range code {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	now := time.Now().Unix() / totpPeriod
	for _, delta := range []int64{-1, 0, 1} {
		step := now + delta
		if step <= lastStep {
			continue
		}
		candidate := totpCode(secret, step)
		if subtle.ConstantTimeCompare([]byte(candidate), []byte(code)) == 1 {
			return step, true
		}
	}
	return 0, false
}

func hashRecoveryCode(code string) string {
	sum := sha256.Sum256([]byte(code))
	return hex.EncodeToString(sum[:])
}

func generateRecoveryCodes() ([]string, []string, error) {
	plain := make([]string, 0, 8)
	hashes := make([]string, 0, 8)
	for i := 0; i < 8; i++ {
		raw := make([]byte, 8)
		if _, err := rand.Read(raw); err != nil {
			return nil, nil, err
		}
		code := hex.EncodeToString(raw)
		plain = append(plain, code[:4]+"-"+code[4:8]+"-"+code[8:12]+"-"+code[12:])
		hashes = append(hashes, hashRecoveryCode(code))
	}
	return plain, hashes, nil
}

func (a *Auth) loadMFA(ctx context.Context, tenantID, userID string) (mfaRecord, bool, error) {
	var rec mfaRecord
	var ciphertext []byte
	var hashes []byte
	var enabled pgtype.Timestamptz
	var lastStep pgtype.Int8
	err := a.authDB().QueryRow(ctx,
		`SELECT secret_ciphertext, recovery_hashes, enabled_at, last_used_step
		   FROM private.staff_mfa_get($1,$2)`, tenantID, userID).
		Scan(&ciphertext, &hashes, &enabled, &lastStep)
	if errors.Is(err, pgx.ErrNoRows) {
		return rec, false, nil
	}
	if err != nil {
		return rec, false, err
	}
	if len(a.mfaKey) != 32 {
		return rec, true, errors.New("MFA_ENCRYPTION_KEY is not configured")
	}
	if ciphertext != nil {
		if len(ciphertext) != mfaCiphertextSize {
			return rec, true, errors.New("MFA ciphertext must be exactly 48 bytes")
		}
		rec.Secret, err = decryptMFASecret(a.mfaKey, ciphertext, tenantID, userID)
		if err != nil {
			return rec, true, err
		}
	}
	if enabled.Valid && len(rec.Secret) != mfaSecretSize {
		return rec, true, errors.New("enabled MFA record has no valid secret")
	}
	if len(hashes) > 0 {
		if err := json.Unmarshal(hashes, &rec.RecoveryHashes); err != nil {
			return rec, false, err
		}
	}
	rec.Enabled = enabled.Valid
	if rec.Enabled && len(rec.Secret) == 0 {
		return rec, true, errors.New("enabled MFA record has no usable secret")
	}
	if lastStep.Valid {
		rec.LastStep = lastStep.Int64
	}
	return rec, true, nil
}

func (a *Auth) storeMFA(ctx context.Context, tenantID, userID string, secret []byte, hashes []string, enabled bool, step int64) error {
	if len(a.mfaKey) != 32 {
		return errors.New("MFA_ENCRYPTION_KEY is not configured")
	}
	ciphertext, err := encryptMFASecret(a.mfaKey, secret, tenantID, userID)
	if err != nil {
		return err
	}
	hashJSON, err := json.Marshal(hashes)
	if err != nil {
		return err
	}
	var stepArg any
	if step > 0 {
		stepArg = step
	}
	_, err = a.authDB().Exec(ctx,
		`SELECT private.staff_mfa_upsert($1,$2,$3,$4::jsonb,$5,$6)`,
		tenantID, userID, ciphertext, string(hashJSON), enabled, stepArg)
	return err
}

// VerifyMFACode is the exported step-up check for project endpoints
// that gate sensitive mutations (payment-instruction changes, account
// administration) behind a verified MFA code or recovery code. It
// returns (false, nil) when MFA is not enabled for the user — callers
// that require a code must check MFAEnabled first and treat
// enabled-but-unverifiable as a denial.
func (a *Auth) VerifyMFACode(ctx context.Context, tenantID, userID, code string) (bool, error) {
	if a == nil || a.authDB() == nil {
		return false, fmt.Errorf("authapi: auth service unavailable")
	}
	return a.verifyMFACode(ctx, tenantID, userID, code)
}

// ErrMFATooManyAttempts is returned by VerifyMFACode after repeated
// failures inside the throttle window. Callers should map it to 429.
var ErrMFATooManyAttempts = errors.New("authapi: too many MFA attempts")

const (
	mfaMaxStepUpFailures = 5
	mfaStepUpWindow      = 15 * 60 // seconds
)

// RecordStepUpFailure audits a failed step-up verification so code
// guessing against project step-up endpoints leaves a durable trail
// (the throttle counter alone is volatile).
func (a *Auth) RecordStepUpFailure(r *http.Request, tenantID, email string) {
	if a == nil {
		return
	}
	a.auditAuth(r, tenantID, email, "step_up", "invalid")
}

// MFAEnabled reports whether the user currently has MFA enabled.
func (a *Auth) MFAEnabled(ctx context.Context, tenantID, userID string) (bool, error) {
	if a == nil || a.authDB() == nil {
		return false, fmt.Errorf("authapi: auth service unavailable")
	}
	rec, found, err := a.loadMFA(ctx, tenantID, userID)
	if err != nil {
		return false, err
	}
	return found && rec.Enabled, nil
}

func (a *Auth) verifyMFACode(ctx context.Context, tenantID, userID, code string) (bool, error) {
	rec, found, err := a.loadMFA(ctx, tenantID, userID)
	if err != nil || !found || !rec.Enabled {
		return false, err
	}
	// Throttle: repeated failures lock step-up verification for the
	// window. Without this a hijacked first factor could script TOTP
	// guesses at router-ceiling speed indefinitely. Redis absence
	// skips counting (local dev); production always wires Redis.
	failKey := ""
	if a.RDB != nil {
		sum := sha256.Sum256([]byte(tenantID + "\x00" + userID))
		failKey = "auth:stepup-fail:" + hex.EncodeToString(sum[:])
		if n, err := a.RDB.Get(ctx, failKey).Int64(); err == nil && n >= mfaMaxStepUpFailures {
			return false, ErrMFATooManyAttempts
		}
	}
	recordFailure := func() {
		if failKey == "" {
			return
		}
		if n, err := a.RDB.Incr(ctx, failKey).Result(); err == nil && n == 1 {
			_ = a.RDB.Expire(ctx, failKey, mfaStepUpWindow*1000000000).Err()
		}
	}
	recordSuccess := func() {
		if failKey != "" {
			_ = a.RDB.Del(ctx, failKey).Err()
		}
	}
	code = strings.TrimSpace(code)
	compact := strings.ToLower(strings.ReplaceAll(code, "-", ""))
	if len(compact) == 16 {
		if _, err := hex.DecodeString(compact); err == nil {
			var ok bool
			err := a.authDB().QueryRow(ctx,
				`SELECT private.staff_mfa_consume_recovery($1,$2,$3)`,
				tenantID, userID, hashRecoveryCode(compact)).Scan(&ok)
			if err != nil {
				return false, err
			}
			if !ok {
				recordFailure()
				return false, nil
			}
			recordSuccess()
			return true, nil
		}
	}
	if len(code) != totpDigits {
		recordFailure()
		return false, nil
	}
	step, ok := validateTOTP(rec.Secret, code, rec.LastStep)
	if !ok {
		recordFailure()
		return false, nil
	}
	var consumed bool
	if err := a.authDB().QueryRow(ctx,
		`SELECT private.staff_mfa_consume_step($1,$2,$3)`,
		tenantID, userID, step).Scan(&consumed); err != nil {
		return false, err
	}
	if !consumed {
		recordFailure()
		return false, nil
	}
	recordSuccess()
	return true, nil
}

func mfaEnrollmentToken(r *http.Request) string {
	return strings.TrimSpace(r.Header.Get("X-MFA-Enrollment-Token"))
}

func (a *Auth) issueMFAEnrollmentCapability(ctx context.Context, tenantID, userID, purpose string) (string, error) {
	raw, hash, err := GenerateSessionToken()
	if err != nil {
		return "", err
	}
	if _, err := a.authDB().Exec(ctx,
		`SELECT private.staff_mfa_enrollment_create($1,$2,$3,$4,$5::interval)`,
		tenantID, userID, hash, purpose, mfaEnrollmentTTL.String()); err != nil {
		return "", err
	}
	return raw, nil
}

func (a *Auth) mfaEnrollmentContext(ctx context.Context, token, purpose string, consume bool) (mfaEnrollmentCapability, error) {
	var cap mfaEnrollmentCapability
	if len(token) != 64 {
		return cap, errInvalidMFAEnrollment
	}
	if _, err := hex.DecodeString(token); err != nil {
		return cap, errInvalidMFAEnrollment
	}
	fn := "private.staff_mfa_enrollment_get($1,$2)"
	if consume {
		fn = "private.staff_mfa_enrollment_consume($1,$2)"
	}
	err := a.authDB().QueryRow(ctx,
		`SELECT tenant_id, user_id FROM `+fn, HashToken(token), purpose).
		Scan(&cap.TenantID, &cap.UserID)
	if errors.Is(err, pgx.ErrNoRows) {
		return cap, errInvalidMFAEnrollment
	}
	if err != nil {
		return cap, err
	}
	return cap, nil
}

func mfaChallengeKey(hash string) string { return "mfa:challenge:" + hash }

func (a *Auth) createMFAChallenge(ctx context.Context, tenantID, userID, email string) (string, error) {
	if a.RDB == nil {
		return "", errors.New("MFA challenge cache unavailable")
	}
	raw, hash, err := GenerateSessionToken()
	if err != nil {
		return "", err
	}
	payload, _ := json.Marshal(mfaChallenge{TenantID: tenantID, UserID: userID, Email: email})
	if err := a.RDB.Set(ctx, mfaChallengeKey(hash), payload, mfaChallengeTTL).Err(); err != nil {
		return "", err
	}
	return raw, nil
}

func (a *Auth) consumeMFAChallenge(ctx context.Context, token string) (mfaChallenge, error) {
	var challenge mfaChallenge
	if a.RDB == nil {
		return challenge, errors.New("MFA challenge cache unavailable")
	}
	payload, err := a.RDB.GetDel(ctx, mfaChallengeKey(HashToken(token))).Bytes()
	if err != nil {
		return challenge, err
	}
	if err := json.Unmarshal(payload, &challenge); err != nil {
		return challenge, err
	}
	return challenge, nil
}

func (a *Auth) loginMFA(w http.ResponseWriter, r *http.Request) {
	var req struct {
		MFAToken string `json:"mfaToken"`
		Code     string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if strings.TrimSpace(req.MFAToken) == "" || strings.TrimSpace(req.Code) == "" {
		writeErr(w, http.StatusBadRequest, "mfaToken and code required")
		return
	}
	challenge, err := a.consumeMFAChallenge(r.Context(), strings.TrimSpace(req.MFAToken))
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "invalid or expired MFA challenge")
		return
	}
	ok, err := a.verifyMFACode(r.Context(), challenge.TenantID, challenge.UserID, req.Code)
	if errors.Is(err, ErrMFATooManyAttempts) {
		writeErr(w, http.StatusTooManyRequests, "too many attempts")
		return
	}
	if err != nil {
		slog.Error("mfa verify", "tenant", challenge.TenantID, "err", err)
		writeErr(w, http.StatusServiceUnavailable, "MFA unavailable")
		return
	}
	if !ok {
		a.auditAuth(r, challenge.TenantID, challenge.Email, "mfa", "mfa_invalid")
		writeErr(w, http.StatusUnauthorized, "invalid code")
		return
	}
	provider := a.providerFor(challenge.TenantID)
	if provider == nil {
		writeErr(w, http.StatusUnauthorized, "invalid credentials")
		return
	}
	u, err := provider.Profile(r.Context(), challenge.TenantID, challenge.UserID)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "invalid credentials")
		return
	}
	u.TenantID = challenge.TenantID
	raw, active, err := a.createStaffSessionWithMethod(r.Context(), challenge.TenantID, challenge.UserID, "mfa")
	if err != nil || !active {
		writeErr(w, http.StatusUnauthorized, "invalid credentials")
		return
	}
	a.auditAuth(r, challenge.TenantID, challenge.Email, "mfa", "success")
	writeJSON(w, http.StatusOK, map[string]any{"token": raw, "user": u})
}

func (a *Auth) mfaStatus(w http.ResponseWriter, r *http.Request) {
	u, ok := a.sessionUser(w, r)
	if !ok {
		return
	}
	rec, found, err := a.loadMFA(r.Context(), u.TenantID, u.ID)
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, "MFA unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled":                  found && rec.Enabled,
		"recovery_codes_remaining": len(rec.RecoveryHashes),
	})
}

// recentSessionUser is the step-up gate for MFA mutation and staff creation.
func (a *Auth) recentSessionUser(w http.ResponseWriter, r *http.Request) (*User, bool) {
	u, ok := a.sessionUser(w, r)
	if !ok {
		return nil, false
	}
	recent, err := a.sessionRecent(r.Context(), sessionToken(r))
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, "authentication unavailable")
		return nil, false
	}
	if !recent {
		a.auditAuth(r, u.TenantID, u.Email, "mfa", "step_up_required")
		writeErr(w, http.StatusUnauthorized, "recent authentication required")
		return nil, false
	}
	return u, true
}

func (a *Auth) mfaEnroll(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var u User
	var enrollment *mfaEnrollmentCapability
	if token := mfaEnrollmentToken(r); token != "" {
		cap, err := a.mfaEnrollmentContext(r.Context(), token, mfaPurposeEnroll, true)
		if err != nil {
			writeErr(w, http.StatusUnauthorized, "invalid or expired MFA enrollment capability")
			return
		}
		provider := a.providerFor(cap.TenantID)
		if provider == nil {
			writeErr(w, http.StatusUnauthorized, "invalid or expired MFA enrollment capability")
			return
		}
		profile, err := provider.Profile(r.Context(), cap.TenantID, cap.UserID)
		if err != nil {
			writeErr(w, http.StatusUnauthorized, "invalid or expired MFA enrollment capability")
			return
		}
		u = profile
		u.TenantID = cap.TenantID
		enrollment = &cap
	} else {
		sessionUser, ok := a.recentSessionUser(w, r)
		if !ok {
			return
		}
		u = *sessionUser
	}
	if len(a.mfaKey) != 32 {
		writeErr(w, http.StatusServiceUnavailable, "MFA_ENCRYPTION_KEY is not configured")
		return
	}
	rec, found, err := a.loadMFA(r.Context(), u.TenantID, u.ID)
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, "MFA unavailable")
		return
	}
	if found && rec.Enabled {
		writeErr(w, http.StatusConflict, "MFA is already enabled")
		return
	}
	secret, encoded, err := generateTOTPSecret()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "secret gen")
		return
	}
	codes, hashes, err := generateRecoveryCodes()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "recovery code gen")
		return
	}
	if err := a.storeMFA(r.Context(), u.TenantID, u.ID, secret, hashes, false, 0); err != nil {
		slog.Error("mfa enroll store", "tenant", u.TenantID, "err", err)
		writeErr(w, http.StatusInternalServerError, "MFA store failed")
		return
	}
	label := url.QueryEscape("AgentsProxy:" + u.Email)
	uri := "otpauth://totp/" + label + "?secret=" + encoded +
		"&issuer=AgentsProxy&algorithm=SHA1&digits=6&period=30"
	out := map[string]any{
		"secret":         encoded,
		"otpauth_uri":    uri,
		"recovery_codes": codes,
		"message":        "Scan the URI, then verify a code. Save the recovery codes now.",
	}
	if enrollment != nil {
		verifyToken, err := a.issueMFAEnrollmentCapability(r.Context(), u.TenantID, u.ID, mfaPurposeVerify)
		if err != nil {
			slog.Error("mfa verification capability create", "tenant", u.TenantID, "err", err)
			writeErr(w, http.StatusInternalServerError, "MFA enrollment verification unavailable")
			return
		}
		out["enrollmentToken"] = verifyToken
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *Auth) mfaVerifyEnrollment(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var u User
	if token := mfaEnrollmentToken(r); token != "" {
		// Consume before checking the code: even a failed attempt burns this
		// short-lived capability and prevents online TOTP guessing with a leak.
		cap, err := a.mfaEnrollmentContext(r.Context(), token, mfaPurposeVerify, true)
		if err != nil {
			writeErr(w, http.StatusUnauthorized, "invalid or expired MFA enrollment capability")
			return
		}
		provider := a.providerFor(cap.TenantID)
		if provider == nil {
			writeErr(w, http.StatusUnauthorized, "invalid or expired MFA enrollment capability")
			return
		}
		profile, err := provider.Profile(r.Context(), cap.TenantID, cap.UserID)
		if err != nil {
			writeErr(w, http.StatusUnauthorized, "invalid or expired MFA enrollment capability")
			return
		}
		u = profile
		u.TenantID = cap.TenantID
	} else {
		sessionUser, ok := a.recentSessionUser(w, r)
		if !ok {
			return
		}
		u = *sessionUser
	}
	var req struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	rec, found, err := a.loadMFA(r.Context(), u.TenantID, u.ID)
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, "MFA unavailable")
		return
	}
	if !found || rec.Enabled || len(rec.Secret) == 0 {
		writeErr(w, http.StatusConflict, "no pending MFA enrollment")
		return
	}
	step, valid := validateTOTP(rec.Secret, strings.TrimSpace(req.Code), rec.LastStep)
	if !valid {
		writeErr(w, http.StatusUnauthorized, "invalid code")
		return
	}
	if err := a.storeMFA(r.Context(), u.TenantID, u.ID, rec.Secret, rec.RecoveryHashes, true, step); err != nil {
		writeErr(w, http.StatusInternalServerError, "MFA store failed")
		return
	}
	if err := a.revokeUserSessions(r.Context(), u.TenantID, u.ID); err != nil {
		slog.Error("mfa session revoke", "tenant", u.TenantID, "err", err)
		writeErr(w, http.StatusInternalServerError, "MFA enabled but session invalidation failed; sign out and retry")
		return
	}
	a.auditAuth(r, u.TenantID, u.Email, "mfa", "mfa_enrolled")
	writeJSON(w, http.StatusOK, map[string]any{"enabled": true})
}

func (a *Auth) mfaRecoveryCodes(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	u, ok := a.recentSessionUser(w, r)
	if !ok {
		return
	}
	var req struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	ok, err := a.verifyMFACode(r.Context(), u.TenantID, u.ID, req.Code)
	if errors.Is(err, ErrMFATooManyAttempts) {
		writeErr(w, http.StatusTooManyRequests, "too many attempts")
		return
	}
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, "MFA unavailable")
		return
	}
	if !ok {
		writeErr(w, http.StatusUnauthorized, "invalid code")
		return
	}
	rec, _, err := a.loadMFA(r.Context(), u.TenantID, u.ID)
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, "MFA unavailable")
		return
	}
	codes, hashes, err := generateRecoveryCodes()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "recovery code gen")
		return
	}
	if err := a.storeMFA(r.Context(), u.TenantID, u.ID, rec.Secret, hashes, true, rec.LastStep); err != nil {
		writeErr(w, http.StatusInternalServerError, "MFA store failed")
		return
	}
	a.auditAuth(r, u.TenantID, u.Email, "mfa", "recovery_codes_regenerated")
	writeJSON(w, http.StatusOK, map[string]any{"recovery_codes": codes})
}

func (a *Auth) mfaDisable(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	u, ok := a.recentSessionUser(w, r)
	if !ok {
		return
	}
	if a.requireOwnerMFA && u.Role == clientctx.RoleOwner {
		writeErr(w, http.StatusConflict, "MFA is required for owner accounts")
		return
	}
	var req struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	ok, err := a.verifyMFACode(r.Context(), u.TenantID, u.ID, req.Code)
	if errors.Is(err, ErrMFATooManyAttempts) {
		writeErr(w, http.StatusTooManyRequests, "too many attempts")
		return
	}
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, "MFA unavailable")
		return
	}
	if !ok {
		writeErr(w, http.StatusUnauthorized, "invalid code")
		return
	}
	var disabled bool
	if err := a.authDB().QueryRow(r.Context(),
		`SELECT private.staff_mfa_disable($1,$2)`, u.TenantID, u.ID).Scan(&disabled); err != nil {
		writeErr(w, http.StatusInternalServerError, "MFA disable failed")
		return
	}
	if !disabled {
		writeErr(w, http.StatusConflict, "MFA is not enabled")
		return
	}
	if err := a.revokeUserSessions(r.Context(), u.TenantID, u.ID); err != nil {
		slog.Error("mfa disable session revoke", "tenant", u.TenantID, "err", err)
		writeErr(w, http.StatusInternalServerError, "MFA disabled but session invalidation failed; sign out")
		return
	}
	a.auditAuth(r, u.TenantID, u.Email, "mfa", "mfa_disabled")
	writeJSON(w, http.StatusOK, map[string]any{"enabled": false})
}

func (a *Auth) sessionUser(w http.ResponseWriter, r *http.Request) (*User, bool) {
	tok := sessionToken(r)
	if tok == "" {
		writeErr(w, http.StatusUnauthorized, "missing session token")
		return nil, false
	}
	u, err := a.UserByToken(r.Context(), tok)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "invalid or expired session")
		return nil, false
	}
	return u, true
}
