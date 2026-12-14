package adkrunner

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	agentstools "github.com/davinakmalyasha/agents-proxy/AgentsTools"
)

// Two-step confirmation for mutating agent tools (staff chat).
//
// A mutating call without a valid confirmation token does NOT
// execute: the wrapper stores a pending action keyed by a random
// token (bound to tenant + inducing user + exact tool args hash)
// and returns CONFIRMATION_REQUIRED instructions. The model must
// present the action to the user; only a LATER turn that replays
// the same args plus the token executes it. This makes
// indirect prompt injection (instructions hidden in ticket titles,
// tenant names, chat history) insufficient on its own: the attacker
// cannot mint a token, and changing any argument invalidates it.
//
// Tokens live 5 minutes, single-use (deleted on take, match or not).

const pendingConfirmTTL = 5 * time.Minute

type pendingConfirmer interface {
	Store(ctx context.Context, key, argsHash string) error
	// Take atomically reads and deletes the pending entry.
	Take(ctx context.Context, key string) (argsHash string, ok bool, err error)
}

type redisConfirmer struct{ rdb *redis.Client }

func (c *redisConfirmer) Store(ctx context.Context, key, argsHash string) error {
	return c.rdb.Set(ctx, key, argsHash, pendingConfirmTTL).Err()
}

func (c *redisConfirmer) Take(ctx context.Context, key string) (string, bool, error) {
	v, err := c.rdb.GetDel(ctx, key).Result()
	if err == redis.Nil {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return v, true, nil
}

// memoryConfirmer is the in-process store for tests and Redis-less
// boots (single-instance only — production always wires Redis).
type memoryConfirmer struct {
	mu      sync.Mutex
	entries map[string]memoryEntry
}

type memoryEntry struct {
	hash    string
	expires time.Time
}

func newMemoryConfirmer() *memoryConfirmer {
	return &memoryConfirmer{entries: map[string]memoryEntry{}}
}

func (c *memoryConfirmer) Store(_ context.Context, key, argsHash string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[key] = memoryEntry{hash: argsHash, expires: time.Now().Add(pendingConfirmTTL)}
	return nil
}

func (c *memoryConfirmer) Take(_ context.Context, key string) (string, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok {
		return "", false, nil
	}
	delete(c.entries, key)
	if time.Now().After(e.expires) {
		return "", false, nil
	}
	return e.hash, true, nil
}

func confirmKey(tenantID, userEmail, token string) string {
	return fmt.Sprintf("agent:confirm:%s:%s:%s", tenantID, userEmail, token)
}

// argsHashOf hashes the normalised args JSON with the
// confirmation_token field removed (map marshal sorts keys, so the
// hash is stable across model formatting differences... as long as
// the model replays the same values, which NormaliseArguments
// already canonicalises).
func argsHashOf(norm string) string {
	var m map[string]any
	if err := json.Unmarshal([]byte(norm), &m); err != nil {
		return ""
	}
	delete(m, "confirmation_token")
	b, err := json.Marshal(m)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func newConfirmToken() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// checkConfirmation decides whether a mutating call may execute.
// Returns (proceed, resultText): when proceed is false, resultText
// is the user-visible tool result the model must relay.
func checkConfirmation(
	ctx context.Context,
	confirmer pendingConfirmer,
	tenantID, toolName string,
	args map[string]any,
	norm string,
) (bool, string) {
	if confirmer == nil {
		return true, ""
	}
	email, _, _ := agentstools.ActorFromContext(ctx)
	keyBase := tenantID + ":" + email + ":"
	hash := argsHashOf(norm)
	if hash == "" {
		return false, "Error: argumen tidak dapat diverifikasi untuk konfirmasi. Panggil ulang alat ini."
	}
	token, _ := args["confirmation_token"].(string)
	if token != "" {
		stored, ok, err := confirmer.Take(ctx, confirmKey(tenantID, email, token))
		if err != nil {
			return false, "Error: verifikasi konfirmasi gagal (" + err.Error() + "). Coba lagi."
		}
		if !ok {
			return false, "Error: token konfirmasi sudah kedaluwarsa atau tidak dikenal. Mintalah pengguna mengonfirmasi ulang dari awal, lalu panggil alat ini lagi tanpa token untuk membuat token baru."
		}
		if stored != hash {
			return false, "Error: argumen berubah sejak token dibuat — konfirmasi dibatalkan. Tunjukkan ringkasan terbaru kepada pengguna dan minta konfirmasi ulang."
		}
		return true, ""
	}
	fresh, err := newConfirmToken()
	if err != nil {
		return false, "Error: tidak dapat membuat token konfirmasi (" + err.Error() + ")."
	}
	if err := confirmer.Store(ctx, confirmKey(tenantID, email, fresh), hash); err != nil {
		return false, "Error: tidak dapat membuat token konfirmasi (" + err.Error() + ")."
	}
	_ = keyBase
	return false, fmt.Sprintf(
		"CONFIRMATION_REQUIRED untuk alat %s. Tindakan ini BELUM dijalankan. "+
			"Sampaikan ringkasan tindakan (apa, nominal/objek, akibatnya) kepada pengguna dan minta persetujuan eksplisit. "+
			"Setelah pengguna menyetujui pada giliran berikutnya, panggil kembali alat %s dengan argumen yang sama persis dan confirmation_token=%s. "+
			"Jangan pernah mengarang token; token hanya berlaku ±5 menit dan sekali pakai.",
		toolName, toolName, fresh)
}
