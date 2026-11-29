package admin

import (
	"encoding/json"
	"testing"
	"time"
)

func TestHostingDatesAcceptDateOnlyAndRFC3339(t *testing.T) {
	tests := []struct {
		name       string
		payload    string
		wantStart  time.Time
		wantEnd    time.Time
		wantDomain *time.Time
	}{
		{
			name:      "browser date inputs",
			payload:   `{"domain":"acme.test","clientName":"Acme","hostingStartDate":"2026-01-15","hostingEndDate":"2027-01-15","domainEndDate":"2027-02-01"}`,
			wantStart: time.Date(2026, time.January, 15, 0, 0, 0, 0, time.UTC),
			wantEnd:   time.Date(2027, time.January, 15, 0, 0, 0, 0, time.UTC),
			wantDomain: func() *time.Time {
				v := time.Date(2027, time.February, 1, 0, 0, 0, 0, time.UTC)
				return &v
			}(),
		},
		{
			name:      "rfc3339 timestamps normalize to the calendar date",
			payload:   `{"domain":"acme.test","clientName":"Acme","hostingStartDate":"2026-01-15T18:45:00+07:00","hostingEndDate":"2027-01-15T00:00:00Z"}`,
			wantStart: time.Date(2026, time.January, 15, 0, 0, 0, 0, time.UTC),
			wantEnd:   time.Date(2027, time.January, 15, 0, 0, 0, 0, time.UTC),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var h Hosting
			if err := json.Unmarshal([]byte(tc.payload), &h); err != nil {
				t.Fatal(err)
			}
			if !h.HostingStartDate.Equal(tc.wantStart) {
				t.Errorf("start = %s, want %s", h.HostingStartDate, tc.wantStart)
			}
			if !h.HostingEndDate.Equal(tc.wantEnd) {
				t.Errorf("end = %s, want %s", h.HostingEndDate, tc.wantEnd)
			}
			if tc.wantDomain == nil {
				if h.DomainEndDate != nil {
					t.Errorf("domain end = %s, want nil", h.DomainEndDate)
				}
				return
			}
			if h.DomainEndDate == nil || !h.DomainEndDate.Equal(*tc.wantDomain) {
				t.Errorf("domain end = %v, want %s", h.DomainEndDate, *tc.wantDomain)
			}
		})
	}
}

func TestHostingDatesRejectInvalidValues(t *testing.T) {
	for _, payload := range []string{
		`{"hostingStartDate":"15/01/2026"}`,
		`{"hostingEndDate":123}`,
	} {
		var h Hosting
		if err := json.Unmarshal([]byte(payload), &h); err == nil {
			t.Fatalf("payload %s should fail", payload)
		}
	}
}

func TestNormalizeHostingDateFieldsForPartialUpdate(t *testing.T) {
	fields := map[string]any{
		"hostingStartDate": "2026-03-01",
		"hostingEndDate":   "2027-03-01T10:30:00Z",
		"domainEndDate":    "",
	}
	if err := normalizeHostingDateFields(fields); err != nil {
		t.Fatal(err)
	}
	start, ok := fields["hostingStartDate"].(time.Time)
	if !ok || !start.Equal(time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("start = %#v", fields["hostingStartDate"])
	}
	end, ok := fields["hostingEndDate"].(time.Time)
	if !ok || !end.Equal(time.Date(2027, time.March, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("end = %#v", fields["hostingEndDate"])
	}
	if fields["domainEndDate"] != nil {
		t.Fatalf("empty optional date should clear to nil, got %#v", fields["domainEndDate"])
	}
}
