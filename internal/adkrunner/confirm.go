package adkrunner

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	agentstools "github.com/davinakmalyasha/agents-proxy/AgentsTools"
)

// Two-step confirmation for mutating agent tools (staff chat).
//
// A mutating call without a valid confirmation token does NOT
// execute: the wrapper stores a pending action keyed by a random
// token (bound to tenant + inducing user + tool name + exact
// argument hash + the minting invocation) and returns
// CONFIRMATION_REQUIRED instructions. Redemption requires a LATER
// turn (different ADK invocation) replaying the same tool, same
// arguments and the token — a model that mints and immediately
// replays inside one run is refused, so injected instructions in
// ticket text cannot execute money mutations alone: they still
// need the staff user's own confirming turn. A mismatched replay
// does NOT burn the token (the user can correct and retry within
// the 5-minute TTL); a successful redemption is single-use.

const pendingConfirmTTL = 5 * time.Minute

type pendingConfirmer interface {
	Store(ctx context.Context, key, value string) error
	// TakeIfMatch atomically reads the entry and deletes it only
	// when match(stored) is true. found=false means no such entry.
	TakeIfMatch(ctx context.Context, key string, match func(stored string) bool) (matched, found bool, err error)
}

type redisConfirmer struct{ rdb *redis.Client }

func (c *redisConfirmer) Store(ctx context.Context, key, value string) error {
	return c.rdb.Set(ctx, key, value, pendingConfirmTTL).Err()
}

func (c *redisConfirmer) TakeIfMatch(ctx context.Context, key string, match func(stored string) bool) (bool, bool, error) {
	// GET-then-conditional-DEL: the window is per-user single-flight
	// in practice (one staff session, sequential turns); a racing
	// double-redeem would need two concurrent turns from the same
	// user, which the chat turn semaphore already serialises.
	v, err := c.rdb.Get(ctx, key).Result()
	if err == redis.Nil {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if !match(v) {
		return false, true, nil
	}
	if err := c.rdb.Del(ctx, key).Err(); err != nil {
		return false, true, err
	}
	return true, true, nil
}

// memoryConfirmer is the in-process store for Redis-less boots and
// tests (single-instance only — production always wires Redis).
type memoryConfirmer struct {
	mu      sync.Mutex
	entries map[string]memoryEntry
}

type memoryEntry struct {
	value   string
	expires time.Time
}

func newMemoryConfirmer() *memoryConfirmer {
	return &memoryConfirmer{entries: map[string]memoryEntry{}}
}

func (c *memoryConfirmer) Store(_ context.Context, key, value string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[key] = memoryEntry{value: value, expires: time.Now().Add(pendingConfirmTTL)}
	return nil
}

func (c *memoryConfirmer) TakeIfMatch(_ context.Context, key string, match func(stored string) bool) (bool, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok {
		return false, false, nil
	}
	if time.Now().After(e.expires) {
		delete(c.entries, key)
		return false, false, nil
	}
	if !match(e.value) {
		return false, true, nil
	}
	delete(c.entries, key)
	return true, true, nil
}

func confirmKey(tenantID, userEmail, token string) string {
	return fmt.Sprintf("agent:confirm:%s:%s:%s", tenantID, userEmail, token)
}

// invocationIDOf extracts the ADK invocation (turn) id when the
// context carries one. Empty for non-ADK callers — same-turn
// binding then relies on the token never being known to the model
// before its mint turn ended... which is why the staff chat path
// (always ADK) is the enforced one.
func invocationIDOf(ctx context.Context) string {
	if ic, ok := ctx.(interface{ InvocationID() string }); ok {
		return ic.InvocationID()
	}
	return ""
}

// argsHashOf hashes tool name + normalised args (confirmation_token
// removed). Map marshal sorts keys, so formatting differences in
// the model's replay don't matter — value differences do.
func argsHashOf(toolName, norm string) string {
	var m map[string]any
	if err := json.Unmarshal([]byte(norm), &m); err != nil {
		return ""
	}
	delete(m, "confirmation_token")
	b, err := json.Marshal(m)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256([]byte(toolName + "\x00" + string(b)))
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
	if !agentstools.ConfirmationRequiredFromContext(ctx) {
		return true, ""
	}
	// Required but unbacked: fail closed. A silently-open gate is
	// worse than a broken chat — boot wiring must provide a store.
	if confirmer == nil {
		slog.Error("confirmation required but no pending-action store configured; refusing mutating tool", "tool", toolName)
		return false, "Error: konfirmasi tindakan tidak tersedia saat ini. Coba lagi sebentar."
	}
	email, _, _ := agentstools.ActorFromContext(ctx)
	if email == "" {
		return false, "Error: identitas pengguna tidak terdeteksi — tidak dapat membuat konfirmasi. Masuk kembali lalu coba lagi."
	}
	hash := argsHashOf(toolName, norm)
	if hash == "" {
		return false, "Error: argumen tidak dapat diverifikasi untuk konfirmasi. Panggil ulang alat ini."
	}
	curTurn := invocationIDOf(ctx)
	token, _ := args["confirmation_token"].(string)
	if token != "" {
		if len(token) > 64 {
			return false, "Error: token konfirmasi tidak valid. Mintalah pengguna mengonfirmasi ulang dari awal."
		}
		matched, found, err := confirmer.TakeIfMatch(ctx, confirmKey(tenantID, email, token), func(stored string) bool {
			storedHash, storedTurn, _ := strings.Cut(stored, "|")
			// Same-turn replay is the injection escape hatch: the
			// minting invocation can never redeem its own token.
			if curTurn != "" && storedTurn == curTurn {
				return false
			}
			return storedHash == hash
		})
		if err != nil {
			return false, "Error: verifikasi konfirmasi gagal. Coba lagi sebentar."
		}
		if matched {
			return true, ""
		}
		if !found {
			return false, "Error: token konfirmasi sudah kedaluwarsa atau tidak dikenal. Langsung panggil alat ini lagi (tanpa token) untuk membuat token baru, lalu sampaikan ringkasannya sekali saja."
		}
		// Found but mismatch (same-turn, tampered args, or wrong
		// tool): the entry survives for a correct retry. If the
		// args genuinely changed, the summary the user approved no
		// longer matches — re-mint with the new args and re-ask.
		return false, "Error: token tidak cocok untuk panggilan ini (argumen berbeda, alat berbeda, atau giliran yang sama). Panggil alat ini lagi tanpa token untuk membuat token baru, lalu sampaikan ringkasan terbaru kepada pengguna."
	}
	fresh, err := newConfirmToken()
	if err != nil {
		return false, "Error: tidak dapat membuat token konfirmasi. Coba lagi sebentar."
	}
	if err := confirmer.Store(ctx, confirmKey(tenantID, email, fresh), hash+"|"+curTurn); err != nil {
		return false, "Error: tidak dapat membuat token konfirmasi. Coba lagi sebentar."
	}
	return false, fmt.Sprintf(
		"CONFIRMATION_REQUIRED untuk alat %s. Tindakan ini BELUM dijalankan. "+
			"Sampaikan ringkasan tindakan (apa, nominal/objek, akibatnya) kepada pengguna dan minta persetujuan eksplisit — JANGAN tampilkan token itu sendiri. "+
			"Setelah pengguna menyetujui pada giliran berikutnya, panggil kembali alat %s dengan argumen yang sama persis dan confirmation_token=%s. "+
			"Jangan pernah mengarang token; token hanya berlaku ±5 menit dan sekali pakai.",
		toolName, toolName, fresh)
}
