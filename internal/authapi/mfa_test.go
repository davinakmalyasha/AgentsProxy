package authapi

import (
	"bytes"
	"crypto/rand"
	"testing"
	"time"
)

func TestTOTPValidationAndReplayWindow(t *testing.T) {
	secret := make([]byte, 20)
	if _, err := rand.Read(secret); err != nil {
		t.Fatal(err)
	}
	step := time.Now().Unix() / totpPeriod
	code := totpCode(secret, step)
	if got, ok := validateTOTP(secret, code, 0); !ok || got != step {
		t.Fatalf("validate current = %d/%v want %d/true", got, ok, step)
	}
	if _, ok := validateTOTP(secret, code, step); ok {
		t.Fatal("replayed TOTP code was accepted")
	}
	if _, ok := validateTOTP(secret, "000000", 0); ok {
		t.Fatal("invalid code was accepted")
	}
}

func TestMFASecretEncryptionRoundTrip(t *testing.T) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	plain := make([]byte, mfaSecretSize)
	if _, err := rand.Read(plain); err != nil {
		t.Fatal(err)
	}
	sealed, err := encryptMFASecret(key, plain, "tenant-a", "user-a")
	if err != nil {
		t.Fatal(err)
	}
	if len(sealed) != mfaCiphertextSize {
		t.Fatalf("ciphertext length = %d, want %d", len(sealed), mfaCiphertextSize)
	}
	if bytes.Contains(sealed, plain) {
		t.Fatal("ciphertext contains plaintext")
	}
	got, err := decryptMFASecret(key, sealed, "tenant-a", "user-a")
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("decrypt = %q, %v", got, err)
	}
	if _, err := decryptMFASecret(make([]byte, 32), sealed, "tenant-a", "user-a"); err == nil {
		t.Fatal("wrong key decrypted ciphertext")
	}
	if _, err := decryptMFASecret(key, sealed, "tenant-b", "user-a"); err == nil {
		t.Fatal("ciphertext decrypted under another tenant AAD")
	}
	if _, err := decryptMFASecret(key, sealed, "tenant-a", "user-b"); err == nil {
		t.Fatal("ciphertext decrypted under another user AAD")
	}
	for _, n := range []int{0, 1, mfaCiphertextSize - 1, mfaCiphertextSize + 1} {
		bad := make([]byte, n)
		if _, err := decryptMFASecret(key, bad, "tenant-a", "user-a"); err == nil {
			t.Fatalf("ciphertext length %d was accepted", n)
		}
	}
	if _, err := encryptMFASecret(key, plain[:mfaSecretSize-1], "tenant-a", "user-a"); err == nil {
		t.Fatal("short TOTP secret was encrypted")
	}
}

func TestTOTPRejectsEmptySecret(t *testing.T) {
	step := time.Now().Unix() / totpPeriod
	emptyCode := totpCode(nil, step)
	if _, ok := validateTOTP(nil, emptyCode, 0); ok {
		t.Fatal("deterministic empty-key TOTP was accepted")
	}
	if _, ok := validateTOTP(make([]byte, mfaSecretSize), "12x456", 0); ok {
		t.Fatal("non-numeric TOTP code was accepted")
	}
}
