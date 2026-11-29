// Package toolctx carries per-call runtime capabilities that must never be
// exposed to a model as business arguments.
package toolctx

import "context"

type approvalKey struct{}

// WithApprovalID attaches the consumed approval UUID to a tool call.
func WithApprovalID(ctx context.Context, id string) context.Context {
	if ctx == nil || id == "" {
		return ctx
	}
	return context.WithValue(ctx, approvalKey{}, id)
}

// ApprovalID returns the consumed approval UUID, or "".
func ApprovalID(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(approvalKey{}).(string)
	return id
}

// IsApprovalKey lets a custom agent.Context wrapper delegate the capability
// key without importing the concrete key type.
func IsApprovalKey(key any) bool {
	_, ok := key.(approvalKey)
	return ok
}
