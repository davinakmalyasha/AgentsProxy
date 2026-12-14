package adkrunner

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	agentstools "github.com/davinakmalyasha/agents-proxy/AgentsTools"
)

var tokenRe = regexp.MustCompile(`confirmation_token=([0-9a-f]{32})`)

func confirmCtx() context.Context {
	return agentstools.WithActor(context.Background(), "owner@a.test", "owner")
}

func normOf(t *testing.T, m map[string]any) string {
	t.Helper()
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestCheckConfirmation_TwoStepFlow(t *testing.T) {
	confirmer := newMemoryConfirmer()
	ctx := confirmCtx()
	args := map[string]any{"invoice_id": "inv-1", "amount_idr": float64(1500000)}

	// First call: no token → pending, does not proceed.
	proceed, result := checkConfirmation(ctx, confirmer, "dblessing", "record_rent_payment", args, normOf(t, args))
	if proceed {
		t.Fatalf("proceed=true on first call, result=%q", result)
	}
	m := tokenRe.FindStringSubmatch(result)
	if m == nil {
		t.Fatalf("no token in result %q", result)
	}
	token := m[1]

	// Replay with changed args + token → hash mismatch, no proceed.
	changed := map[string]any{"invoice_id": "inv-1", "amount_idr": float64(1), "confirmation_token": token}
	if proceed, res := checkConfirmation(ctx, confirmer, "dblessing", "record_rent_payment", changed, normOf(t, changed)); proceed {
		t.Fatalf("proceed with tampered args, result=%q", res)
	}

	// Fresh pending (tampered attempt consumed the token), correct replay → proceed.
	proceed, result = checkConfirmation(ctx, confirmer, "dblessing", "record_rent_payment", args, normOf(t, args))
	if proceed {
		t.Fatalf("proceed=true re-minting, result=%q", result)
	}
	token = tokenRe.FindStringSubmatch(result)[1]
	replay := map[string]any{"invoice_id": "inv-1", "amount_idr": float64(1500000), "confirmation_token": token}
	if proceed, res := checkConfirmation(ctx, confirmer, "dblessing", "record_rent_payment", replay, normOf(t, replay)); !proceed {
		t.Fatalf("correct replay refused: %q", res)
	}
	// Single-use: second replay of the same token fails.
	if proceed, _ := checkConfirmation(ctx, confirmer, "dblessing", "record_rent_payment", replay, normOf(t, replay)); proceed {
		t.Fatal("token replayed twice")
	}
	// Unknown token fails.
	bogus := map[string]any{"invoice_id": "inv-1", "amount_idr": float64(1500000), "confirmation_token": strings.Repeat("0123456789abcdef", 2)}
	if proceed, _ := checkConfirmation(ctx, confirmer, "dblessing", "record_rent_payment", bogus, normOf(t, bogus)); proceed {
		t.Fatal("bogus token accepted")
	}
	// Nil confirmer disables the gate (dev/test runners).
	if proceed, _ := checkConfirmation(ctx, nil, "dblessing", "record_rent_payment", args, normOf(t, args)); !proceed {
		t.Fatal("nil confirmer must not block")
	}
}
