package records

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func limitReq(query string) *http.Request {
	return httptest.NewRequest(http.MethodGet, "/list"+query, nil)
}

// ParseLimit must reject ?limit=0 and negative limits with an error
// (callers map it to 400) instead of returning (0, nil) — which used
// to turn an invalid request into a 200 empty page.
func TestParseLimit(t *testing.T) {
	cases := []struct {
		query   string
		want    int
		wantErr bool
	}{
		{"", 200, false},
		{"?limit=", 200, false},
		{"?limit=1", 1, false},
		{"?limit=50", 50, false},
		{"?limit=2000", 2000, false},
		{"?limit=5000", 2000, false}, // clamped
		{"?limit=1%20", 1, false},    // trimmed
		{"?limit=0", 0, true},
		{"?limit=-5", 0, true},
		{"?limit=abc", 0, true},
		{"?limit=1.5", 0, true},
	}
	for _, tc := range cases {
		got, err := ParseLimit(limitReq(tc.query))
		if tc.wantErr {
			if err == nil {
				t.Errorf("%q: got limit=%d err=nil, want error", tc.query, got)
			} else if !errors.Is(err, ErrInvalidLimit) {
				t.Errorf("%q: err=%v, want ErrInvalidLimit", tc.query, err)
			}
			if got != 0 {
				t.Errorf("%q: got limit=%d on error, want 0", tc.query, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q: unexpected err=%v", tc.query, err)
		}
		if got != tc.want {
			t.Errorf("%q: got %d, want %d", tc.query, got, tc.want)
		}
	}
}
