package safefile

import (
	"strings"
	"testing"
)

func TestSanitize(t *testing.T) {
	cases := map[string]string{
		`report.xlsx`:        "report.xlsx",
		`../../etc/passwd`:   "passwd",
		`a"b;c.xlsx`:         "a_b_c.xlsx",
		"line\r\nbreak.xlsx": "line__break.xlsx",
		`..`:                 "download",
		``:                   "download",
		`INV-ABC 123.pdf`:    "INV-ABC 123.pdf",
		`ét é.xlsx`:          "_t _.xlsx",
	}
	for in, want := range cases {
		if got := Sanitize(in); got != want {
			t.Errorf("Sanitize(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAttachmentHasBothForms(t *testing.T) {
	v := Attachment(`a"b.xlsx`)
	if strings.Contains(v, `"a"b.xlsx"`) {
		t.Fatalf("quote not neutralised: %s", v)
	}
	if !strings.Contains(v, `filename="a_b.xlsx"`) {
		t.Fatalf("missing quoted form: %s", v)
	}
	if !strings.Contains(v, `filename*=UTF-8''a_b.xlsx`) {
		t.Fatalf("missing RFC 5987 form: %s", v)
	}
}
