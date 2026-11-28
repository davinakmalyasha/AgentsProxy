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
)

const (
	mfaChallengeTTL = 5 * time.Minute
	totpPeriod      = int64(30)
	totpDigits      = 6
)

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

// ConfigureMFA installs the application-side AES key. The key never enters
// PostgreSQL; only ciphertext is stored.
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

func encryptMFASecret(key, plaintext []byte) ([]byte, error) {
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
	return gcm.Seal(nonce, nonce, plaintext, nil), nil
}

func decryptMFASecret(key, ciphertext []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(ciphertext) < gcm.NonceSize() {
		return nil, errors.New("short mfa ciphertext")
	}
	nonce, sealed := ciphertext[:gcm.NonceSize()], ciphertext[gcm.NonceSize():]
	return gcm.Open(nil, nonce, sealed, nil)
}

func generateTOTPSecret() ([]byte, string, error) {
	raw := make([]byte, 20)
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
	err := a.Pool.QueryRow(ctx,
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
	if len(ciphertext) > 0 {
		rec.Secret, err = decryptMFASecret(a.mfaKey, ciphertext)
		if err != nil {
			return rec, false, err
		}
	}
	if len(hashes) > 0 {
		if err := json.Unmarshal(hashes, &rec.RecoveryHashes); err != nil {
			return rec, false, err
		}
	}
	rec.Enabled = enabled.Valid
	if lastStep.Valid {
		rec.LastStep = lastStep.Int64
	}
	return rec, true, nil
}

func (a *Auth) storeMFA(ctx context.Context, tenantID, userID string, secret []byte, hashes []string, enabled bool, step int64) error {
	ciphertext, err := encryptMFASecret(a.mfaKey, secret)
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
	_, err = a.Pool.Exec(ctx,
		`SELECT private.staff_mfa_upsert($1,$2,$3,$4::jsonb,$5,$6)`,
		tenantID, userID, ciphertext, string(hashJSON), enabled, stepArg)
	return err
}

func (a *Auth) verifyMFACode(ctx context.Context, tenantID, userID, code string) (bool, error) {
	rec, found, err := a.loadMFA(ctx, tenantID, userID)
	if err != nil || !found || !rec.Enabled {
		return false, err
	}
	code = strings.TrimSpace(code)
	compact := strings.ReplaceAll(code, "-", "")
	if len(compact) == 16 {
		if _, err := hex.DecodeString(compact); err == nil {
			var ok bool
			err := a.Pool.QueryRow(ctx,
				`SELECT private.staff_mfa_consume_recovery($1,$2,$3)`,
				tenantID, userID, hashRecoveryCode(compact)).Scan(&ok)
			return ok, err
		}
	}
	if len(code) != totpDigits {
		return false, nil
	}
	step, ok := validateTOTP(rec.Secret, code, rec.LastStep)
	if !ok {
		return false, nil
	}
	var consumed bool
	if err := a.Pool.QueryRow(ctx,
		`SELECT private.staff_mfa_consume_step($1,$2,$3)`,
		tenantID, userID, step).Scan(&consumed); err != nil {
		return false, err
	}
	return consumed, nil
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
	if err != nil {
		slog.Error("mfa verify", "tenant", challenge.TenantID, "err", err)
		writeErr(w, http.StatusServiceUnavailable, "MFA unavailable")
		return
	}
	if !ok {
		a.auditLogin(r, challenge.TenantID, challenge.Email, "mfa_invalid")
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
	raw, active, err := a.createStaffSession(r.Context(), challenge.TenantID, challenge.UserID)
	if err != nil || !active {
		writeErr(w, http.StatusUnauthorized, "invalid credentials")
		return
	}
	a.auditLogin(r, challenge.TenantID, challenge.Email, "success")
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

func (a *Auth) mfaEnroll(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	u, ok := a.sessionUser(w, r)
	if !ok {
		return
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
	writeJSON(w, http.StatusOK, map[string]any{
		"secret":         encoded,
		"otpauth_uri":    uri,
		"recovery_codes": codes,
		"message":        "Scan the URI, then verify a code. Save the recovery codes now.",
	})
}

func (a *Auth) mfaVerifyEnrollment(w http.ResponseWriter, r *http.Request) {
	u, ok := a.sessionUser(w, r)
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
	rec, found, err := a.loadMFA(r.Context(), u.TenantID, u.ID)
	if err != nil || !found || rec.Enabled || len(rec.Secret) == 0 {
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
	writeJSON(w, http.StatusOK, map[string]any{"enabled": true})
}

func (a *Auth) mfaRecoveryCodes(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	u, ok := a.sessionUser(w, r)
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
	if err != nil || !ok {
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
	writeJSON(w, http.StatusOK, map[string]any{"recovery_codes": codes})
}

func (a *Auth) mfaDisable(w http.ResponseWriter, r *http.Request) {
	u, ok := a.sessionUser(w, r)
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
	if err != nil || !ok {
		writeErr(w, http.StatusUnauthorized, "invalid code")
		return
	}
	if _, err := a.Pool.Exec(r.Context(),
		`SELECT private.staff_mfa_disable($1,$2)`, u.TenantID, u.ID); err != nil {
		writeErr(w, http.StatusInternalServerError, "MFA disable failed")
		return
	}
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
