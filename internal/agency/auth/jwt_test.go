package auth

import (
	"strings"
	"testing"
	"time"
)

func TestSignJWTFromPreservesAbsoluteSessionStart(t *testing.T) {
	secret := strings.Repeat("s", 32)
	started := time.Now().Add(-91 * 24 * time.Hour)

	token, err := SignJWTFrom(secret, 24*time.Hour, 42, "CLIENT", 3, started)
	if err != nil {
		t.Fatal(err)
	}
	claims, err := ParseJWT(secret, token)
	if err != nil {
		t.Fatal(err)
	}
	if claims.SessionStart().Sub(started).Abs() > time.Second {
		t.Fatalf("session start = %v, want %v", claims.SessionStart(), started)
	}
	if !sessionExpired(claims) {
		t.Fatal("a token older than the 90-day absolute cap was accepted")
	}
}

func TestSignJWTStartsNewSession(t *testing.T) {
	secret := strings.Repeat("s", 32)
	token, err := SignJWT(secret, 24*time.Hour, 42, "CLIENT", 3)
	if err != nil {
		t.Fatal(err)
	}
	claims, err := ParseJWT(secret, token)
	if err != nil {
		t.Fatal(err)
	}
	if sessionExpired(claims) {
		t.Fatal("fresh token was treated as expired")
	}
	if time.Since(claims.SessionStart()) > time.Minute {
		t.Fatalf("session start was not set at issue: %v", claims.SessionStart())
	}
}
