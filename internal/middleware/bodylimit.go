// DONE: perf (bounded JSON bodies) / STANDARDS A, D
package middleware

import (
	"net/http"
	"strings"
)

// MaxProjectJSONBody caps project/vertical JSON writes. Valid payloads are
// KBs (booking create, facility patch); 1 MiB is generous and prevents a
// single huge body from OOMing a free-plan instance. Larger surfaces
// (report .xlsx downloads are GETs, agency uploads live outside this
// router) are unaffected. Handlers keep their own json.Decode errors as
// 400; oversize bodies surface as 400 on the next Decode, not a hang.
const MaxProjectJSONBody = 1 << 20 // 1 MiB

// UploadPathCaps grants a larger body cap to specific upload routes
// whose handlers enforce their own (tighter) per-file limits. The
// dblessing proof upload accepts 5 MiB files (multipart overhead
// on top), so the 1 MiB JSON cap must not apply to it - otherwise
// every typical phone photo dies as a misleading 400. Keyed by URL
// path suffix so the same exemption works at every router layer
// that re-wraps the body limit (/v1, project, vertical).
var UploadPathCaps = map[string]int64{
	"/payments/proofs": 8 << 20,
}

// LimitJSONBody bounds POST/PATCH/PUT/DELETE bodies. GET/HEAD pass
// through untouched. Wrapping twice (e.g. chat's own MaxBytesReader)
// is harmless: the inner limit still enforces on Decode.
func LimitJSONBody(maxBytes int64) func(http.Handler) http.Handler {
	return LimitJSONBodyForPaths(maxBytes, UploadPathCaps)
}

// LimitJSONBodyForPaths is LimitJSONBody with per-path-suffix caps:
// a request whose URL path ends in a mapped suffix gets that cap
// instead of maxBytes (e.g. multipart proof uploads). Only larger
// suffix caps ever raise the limit; the default stays the bound.
func LimitJSONBodyForPaths(maxBytes int64, suffixCaps map[string]int64) func(http.Handler) http.Handler {
	if maxBytes <= 0 {
		maxBytes = MaxProjectJSONBody
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodPost, http.MethodPatch, http.MethodPut, http.MethodDelete:
				cap := maxBytes
				for suffix, c := range suffixCaps {
					if c > cap && strings.HasSuffix(r.URL.Path, suffix) {
						cap = c
					}
				}
				r.Body = http.MaxBytesReader(w, r.Body, cap)
			}
			next.ServeHTTP(w, r)
		})
	}
}
