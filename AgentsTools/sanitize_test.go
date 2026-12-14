package agentstools

import (
	"strings"
	"testing"
)

func TestSanitiseReply_ScrubsConfirmationTokens(t *testing.T) {
	hex32 := "0123456789abcdef0123456789abcdef"
	cases := []struct {
		name string
		in   string
		want string // substring that must be present after scrubbing
		not  string // substring that must be gone
	}{
		{"plain assignment", "Silakan pakai confirmation_token=" + hex32 + " ya", "confirmation_token=…", hex32},
		{"quoted json style", `Pakai "confirmation_token": "` + hex32 + `" untuk melanjutkan`, "…", hex32},
		{"bare hex after mention", "Tokennya confirmation_token adalah " + hex32 + " oke", "…", hex32},
		{"zero-width inside word", "con\u200bfirmation_token=" + hex32, "confirmation_token=…", hex32},
	}
	for _, c := range cases {
		got := SanitiseReply(c.in)
		if !strings.Contains(got, c.want) {
			t.Errorf("%s: got %q, want substring %q", c.name, got, c.want)
		}
		if strings.Contains(got, c.not) {
			t.Errorf("%s: token leaked in %q", c.name, got)
		}
	}
	// Untouched: ordinary reply with a UUID (has dashes, not 32-hex bare).
	in := "Pembayaran 3fa85f20-1234-4abc-9def-0123456789ab tercatat."
	if got := SanitiseReply(in); !strings.Contains(got, "3fa85f20-1234-4abc-9def-0123456789ab") {
		t.Errorf("uuid mangled: %q", got)
	}
	// Untouched: plain prose.
	in2 := "Ada 3 kamar kosong di lantai 1."
	if got := SanitiseReply(in2); got != in2 {
		t.Errorf("plain prose changed: %q", got)
	}
}
