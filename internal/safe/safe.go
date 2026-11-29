// Package safe runs background work with a panic boundary. An HTTP
// handler already has middleware.Recovery; a background goroutine does
// not, so one poison row or malformed config could take down the whole
// process and every tenant with it.
package safe

import (
	"context"
	"log/slog"
	"runtime/debug"

	"github.com/davinakmalyasha/agents-proxy/internal/sentry"
)

// Run executes fn and converts a panic into a logged error. The process
// stays up; the next tick can retry.
func Run(name string, fn func()) {
	defer func() {
		if p := recover(); p != nil {
			slog.Error("background panic recovered", "task", name, "panic", p, "stack", string(debug.Stack()))
			if sentry.Enabled() {
				sentry.RecoverWith(context.Background(), p)
			}
		}
	}()
	fn()
}
