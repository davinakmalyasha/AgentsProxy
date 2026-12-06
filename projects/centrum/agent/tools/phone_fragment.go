package centrumbadminton

import "strings"

// phoneCore reduces a user-typed Indonesian phone fragment to its
// significant digits for substring matching. A trigger normalizes
// stored phones to +62… form (0812… → +62812…), so a naive ILIKE
// '%0812%' never matches what was actually saved. Stripping the
// leading 62/0 country/trunk prefix from both sides makes
// "0812000111", "+62812000111" and "812000111" all search as
// "812000111" against the digits-only stored value.
func phoneCore(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	d := b.String()
	d = strings.TrimPrefix(d, "62")
	d = strings.TrimPrefix(d, "0")
	return d
}

// phoneDigitsSQL matches a stored phone by digit core. The argument is
// a phoneCore() fragment.
const phoneDigitsSQL = "regexp_replace(%s, '[^0-9]', '', 'g') LIKE '%%' || %s || '%%'"
