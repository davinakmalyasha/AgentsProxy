package records

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
)

// ListLimitBounds is the default/max row cap for list endpoints that
// return unbounded per-tenant tables. Custom sports handlers should
// apply ParseLimit + a SQL LIMIT so one tenant's history can't be
// materialized in a single response.
const (
	defaultListLimit = 200
	maxListLimit     = 2000
)

// ErrInvalidLimit is returned by ParseLimit for a non-numeric or <1
// value so callers can answer 400 instead of silently serving an
// empty page for ?limit=0 / ?limit=-5.
var ErrInvalidLimit = errors.New("invalid limit")

// ParseLimit reads ?limit and clamps it to [1, maxListLimit].
// Returns (limit, error) where a non-empty, non-numeric, or <1 value
// is a 400 (like the payments/kantin handlers already do).
func ParseLimit(r *http.Request) (int, error) {
	s := strings.TrimSpace(r.URL.Query().Get("limit"))
	if s == "" {
		return defaultListLimit, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 {
		return 0, ErrInvalidLimit
	}
	if n > maxListLimit {
		n = maxListLimit
	}
	return n, nil
}
