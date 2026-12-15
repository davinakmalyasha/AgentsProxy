package agentstools

import "context"

// Turn-scoped execution context the platform threads into tool Run
// calls. The chat handler sets recency; the runner sets the actor.
// Tools read both through these helpers — the values are advisory
// for attribution and authoritative for the mutating gate below
// (enforced in adkrunner's tool wrapper, the execution boundary).

type actorCtxKey struct{}
type recentCtxKey struct{}
type confirmCtxKey struct{}

// WithActor attaches the inducing user's identity (session email +
// role) to the turn context for audit attribution in tools.
func WithActor(ctx context.Context, email, role string) context.Context {
	return context.WithValue(ctx, actorCtxKey{}, [2]string{email, role})
}

// ActorFromContext returns the inducing user identity, if set.
func ActorFromContext(ctx context.Context) (email, role string, ok bool) {
	v, ok := ctx.Value(actorCtxKey{}).([2]string)
	if !ok {
		return "", "", false
	}
	return v[0], v[1], true
}

// WithRecentSession records whether the inducing session is inside
// the platform recent-auth window (password/MFA method, last 15
// min). Stale sessions keep read tools but lose mutating ones —
// the chat equivalent of HTTP step-up for money actions.
func WithRecentSession(ctx context.Context, recent bool) context.Context {
	return context.WithValue(ctx, recentCtxKey{}, recent)
}

// RecentSessionFromContext reports the recency flag. Unset defaults
// to FALSE (fail-closed): a caller that never established a session
// boundary gets read-only tools. The staff chat handler always sets
// it explicitly (fail-closed on lookup error) and the anon chat
// path sets it false; direct runner tests that exercise mutating
// tools seed it true themselves.
func RecentSessionFromContext(ctx context.Context) bool {
	v, ok := ctx.Value(recentCtxKey{}).(bool)
	if !ok {
		return false
	}
	return v
}

// WithConfirmationRequired marks a turn as requiring two-step
// confirmation for mutating tools (set by the staff chat handler).
// Unset = not required (direct runner callers, tests, anon chat
// whose toolset contains no mutating tools anyway).
func WithConfirmationRequired(ctx context.Context, required bool) context.Context {
	return context.WithValue(ctx, confirmCtxKey{}, required)
}

// ConfirmationRequiredFromContext reports the two-step flag.
func ConfirmationRequiredFromContext(ctx context.Context) bool {
	v, ok := ctx.Value(confirmCtxKey{}).(bool)
	return ok && v
}
