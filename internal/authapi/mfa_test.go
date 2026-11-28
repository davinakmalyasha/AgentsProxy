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
	plain := []byte("test totp secret")
	sealed, err := encryptMFASecret(key, plain)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(sealed, plain) {
		t.Fatal("ciphertext contains plaintext")
	}
	got, err := decryptMFASecret(key, sealed)
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("decrypt = %q, %v", got, err)
	}
	if _, err := decryptMFASecret(make([]byte, 32), sealed); err == nil {
		t.Fatal("wrong key decrypted ciphertext")
	}
}
