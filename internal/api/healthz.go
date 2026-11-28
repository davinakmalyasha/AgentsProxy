// DONE: PRD 6.4 / STANDARDS H (ping DB+Redis, 500 if down)
package api

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

// Healthz is unauthenticated by necessity (probes). It is also the most
// expensive cheap endpoint: each call used to hold one DB connection,
// one Redis round trip, and two goroutines for up to two seconds. On a
// serverless pool of two connections, a probe flood starved tenants.
//
// The snapshot is now shared: at most one probe per interval, cached for
// every concurrent caller. Public output carries liveness only — pool
// occupancy and fence counts moved out of the unauthenticated surface.
type Healthz struct {
	DB    *pgxpool.Pool
	RDB   *redis.Client
	Build string

	mu       sync.Mutex
	probedAt time.Time
	cached   healthzResponse
	status   int
}

const healthzCacheFor = 2 * time.Second

type healthzResponse struct {
	Status  string `json:"status"`
	Version string `json:"version"`
	DB      bool   `json:"db"`
	Redis   bool   `json:"redis"`
}

func (h *Healthz) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	resp, status := h.snapshot(r.Context())
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(resp)
}

func (h *Healthz) snapshot(ctx context.Context) (healthzResponse, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.probedAt.IsZero() && time.Since(h.probedAt) < healthzCacheFor {
		return h.cached, h.status
	}

	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	resp := healthzResponse{Status: "ok", Version: h.Build}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		resp.DB = h.DB.Ping(ctx) == nil
	}()
	go func() {
		defer wg.Done()
		resp.Redis = h.RDB.Ping(ctx).Err() == nil
	}()
	wg.Wait()
	status := http.StatusOK
	if !resp.DB || !resp.Redis {
		resp.Status = "degraded"
		status = http.StatusInternalServerError
	}
	h.cached = resp
	h.status = status
	h.probedAt = time.Now()
	return resp, status
}
