// Package safefile builds Content-Disposition values from names that may
// contain caller-controlled bytes. Header splitting via CRLF is the
// classic download-response bug; quoting and percent-encoding both forms
// closes it for every proxy in front of us.
package safefile

import (
	"fmt"
	"net/url"
	"strings"
)

// Sanitize keeps only a conservative ASCII subset, strips any directory
// component, and bounds the result. Empty input becomes "download".
func Sanitize(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	if i := strings.LastIndexByte(name, '/'); i >= 0 {
		name = name[i+1:]
	}
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z',
			r >= 'A' && r <= 'Z',
			r >= '0' && r <= '9',
			r == '-', r == '_', r == '.', r == ' ':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := strings.TrimSpace(b.String())
	out = strings.Trim(out, ".")
	if out == "" {
		return "download"
	}
	if len(out) > 120 {
		// Preserve a short extension where possible.
		ext := ""
		if i := strings.LastIndexByte(out, '.'); i > 0 && len(out)-i <= 10 {
			ext = out[i:]
		}
		keep := 120 - len(ext)
		if keep < 1 {
			keep = 1
			ext = ""
		}
		out = out[:keep] + ext
	}
	return out
}

// Attachment returns a complete, quoted Content-Disposition value with
// an RFC 5987 fallback for non-ASCII names.
func Attachment(name string) string {
	clean := Sanitize(name)
	return fmt.Sprintf(`attachment; filename="%s"; filename*=UTF-8''%s`,
		clean, url.PathEscape(clean))
}
