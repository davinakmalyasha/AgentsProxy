// DONE: PRD 5 (Redis INCR+EXPIRE 60s) / STANDARDS D, E
package middleware

import (
	"container/list"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/davinakmalyasha/agents-proxy/internal/redisx"
	"github.com/davinakmalyasha/agents-proxy/internal/requestip"
)

// Rate limiting comes in two halves, and the split is the whole point:
//
//   - RateLimit (this file's exported middleware) runs BEFORE auth,
//     because auth needs a live Redis and a database round trip. At that
//     point no credential has been verified, so the only thing it can
//     safely key on is the caller's IP.
//   - RateLimitClient / AllowClient run AFTER the identity middleware
//     has resolved a client, and key on the verified client id.
//
// Why the pre-auth limiter must not hash a credential header: doing so
// let any caller mint a fresh bucket per request
// (`curl -H "X-Client-Token: $RANDOM"`), because the bucket name is
// derived from a value the caller chose and nothing had validated it.
// That defeats the limit on every route, including /v1/chat and the
// agent tools whose cost cap fails open on a Redis error.
//
// Per-account isolation is not lost by keying on IP first — AllowClient
// restores it once the identity is known.
//
// NOTE: nested RateLimit middlewares share ONE bucket key, so a chat
// POST counted twice and landing polls ate the chat quota (first
// message OK, follow-ups 429 → hardcoded fallback). Use RateLimitScope
// for nested groups so each group gets its own bucket.
func RateLimit(rdb *redis.Client, perMinute int) func(http.Handler) http.Handler {
	return RateLimitScope(rdb, perMinute, "global")
}

// RateLimitScope is RateLimit with an isolated bucket namespace per scope.
func RateLimitScope(rdb *redis.Client, perMinute int, scope string) func(http.Handler) http.Handler {
	return rateLimitBy(rdb, perMinute, scope, rateKey)
}

// RateLimitClient is the per-credential half. Mount it after the
// identity middleware (records.WithIdentity / WithClientAuth), which is
// what populates CtxClientID. Accounts behind one NAT stop sharing a
// bucket, and rotating IPs no longer multiplies an authenticated
// caller's budget.
//
// It is deliberately a NO-OP when no verified client identity is in the
// context. The pre-auth RateLimit already bounds that caller by IP; the
// old IP fallback here opened a second, independent bucket with the same
// limit and key, which cost one extra Redis round trip per public request
// while enforcing exactly the same cap. Keep this limiter for its
// distinct purpose: per-account isolation after identity is known.
func RateLimitClient(rdb *redis.Client, perMinute int, scope string) func(http.Handler) http.Handler {
	return rateLimitBy(rdb, perMinute, scope, verifiedClientKey)
}

func rateLimitBy(rdb *redis.Client, perMinute int, scope string, keyFn func(*http.Request) string) func(http.Handler) http.Handler {
	if perMinute <= 0 || rdb == nil {
		return func(next http.Handler) http.Handler { return next }
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := keyFn(r)
			if key == "" {
				// No verified identity: the route's pre-auth limiter is the
				// bound. An empty key would otherwise become a shared bucket
				// every anonymous caller drains.
				next.ServeHTTP(w, r)
				return
			}
			ok, retryAfter := Allow(r.Context(), rdb, perMinute, scope, key)
			if !ok {
				w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":"rate limit exceeded"}`))
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// Allow consumes one unit from the caller's bucket in scope and reports
// whether it was within budget, plus the seconds to advertise in
// Retry-After. Split out from the middleware so a handler that resolves
// identity inline (/v1/chat reads the token from the request body) can
// apply the same per-account limit without going through middleware.
//
// A Redis error degrades to a per-process bucket with the same limit
// instead of failing fully open. The old policy let an attacker who
// degraded Redis disable every throttle at once (login lockout included)
// while the money caps kept denying — the worst of both worlds. A local
// bucket still bounds one instance; cross-instance totals stay
// approximate during an outage, which is documented and strictly better
// than unlimited.
func Allow(ctx context.Context, rdb *redis.Client, perMinute int, scope, key string) (ok bool, retryAfter int) {
	if perMinute <= 0 || rdb == nil {
		return true, 0
	}
	now := time.Now().UTC()
	bucket := now.Format("200601021504") // YYYYMMDDHHmm
	redisKey := fmt.Sprintf("rl:%s:%s:%s", scope, key, bucket)

	n, err := redisx.IncrExpireRun(ctx, rdb, redisKey, 65*time.Second)
	if err != nil {
		slog.Warn("rate limit redis unavailable, using process-local bucket", "scope", scope, "err", err)
		if !localAllow(scope, key, perMinute) {
			return false, 60 - now.Second()
		}
		return true, 0
	}
	if int(n) > perMinute {
		return false, 60 - now.Second()
	}
	return true, 0
}

// localAllow is the outage fallback. One fixed-window counter per
// (scope, key) with a one-minute reset, swept opportunistically. The map
// is capped with an LRU eviction so a spoofed-key flood cannot turn the
// fallback itself into a memory DoS or reset every active counter at once.
const (
	localBucketMax = 100_000
	localBucketTTL = time.Minute
)

type localBucket struct {
	count int
	reset time.Time
	elem  *list.Element
}

var (
	localMu      sync.Mutex
	localBuckets = map[string]*localBucket{}
	localOrder   list.List // front = most recently used
	localSwept   time.Time
)

// AllowLocal applies the process-local fallback bucket directly. Auth
// paths (staff login) use it when Redis is unavailable so a cache outage
// does not disable credential-stuffing protection entirely.
func AllowLocal(scope, key string, perMinute int) bool {
	if perMinute <= 0 {
		return true
	}
	return localAllow(scope, key, perMinute)
}

func localAllow(scope, key string, perMinute int) bool {
	now := time.Now()
	localMu.Lock()
	defer localMu.Unlock()
	if now.Sub(localSwept) > localBucketTTL {
		for k, b := range localBuckets {
			if now.After(b.reset) {
				localOrder.Remove(b.elem)
				delete(localBuckets, k)
			}
		}
		localSwept = now
	}
	k := scope + "\x00" + key
	b := localBuckets[k]
	if b == nil || now.After(b.reset) {
		if b != nil {
			localOrder.Remove(b.elem)
			delete(localBuckets, k)
		}
		if len(localBuckets) >= localBucketMax {
			oldest := localOrder.Back()
			if oldest != nil {
				localOrder.Remove(oldest)
				delete(localBuckets, oldest.Value.(string))
			}
		}
		b = &localBucket{reset: now.Add(localBucketTTL)}
		b.elem = localOrder.PushFront(k)
		localBuckets[k] = b
	} else {
		localOrder.MoveToFront(b.elem)
	}
	b.count++
	return b.count <= perMinute
}

// AllowClient is Allow for a caller whose identity is already resolved.
func AllowClient(ctx context.Context, rdb *redis.Client, perMinute int, scope, clientID string) (bool, int) {
	if clientID == "" {
		return true, 0
	}
	return Allow(ctx, rdb, perMinute, scope, "c:"+clientID)
}

// rateKey is the PRE-auth bucket key: IP only, by design. See the
// file comment for why a credential header is not acceptable here.
func rateKey(r *http.Request) string {
	if cid, ok := r.Context().Value(CtxClientID).(string); ok && cid != "" {
		return "c:" + cid
	}
	return "ip:" + remoteIP(r)
}

// verifiedClientKey is the POST-auth bucket key: verified client id only.
// An empty result means "no per-account budget to apply"; the route's
// pre-auth IP limiter still applies. Never fall back to IP here — that
// duplicate bucket was one extra Redis round trip for the same cap.
func verifiedClientKey(r *http.Request) string {
	if cid, ok := r.Context().Value(CtxClientID).(string); ok && cid != "" {
		return "c:" + cid
	}
	return ""
}

// remoteIP uses the one shared trust boundary. A direct caller cannot
// choose its bucket with X-Forwarded-For; a configured proxy or Vercel can
// pass the real client through. Keeping this identical to the memory/audit
// paths is the point.
func remoteIP(r *http.Request) string {
	// Bucket IPv6 callers by /64: a single host routinely controls a
	// whole /64 and could otherwise mint a fresh bucket per source address.
	return requestip.RateKey(requestip.ClientIP(r))
}
