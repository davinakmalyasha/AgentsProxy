// Package projecthooks is the platform-owned seam for optional project
// side effects. A project package calls a hook; the composition root
// (cmd/server) installs the implementation once before serving.
//
// This exists so cmd/server never imports a project package directly. Adding
// a project remains a folder + generated imports, not a platform edit.
package projecthooks

import "context"

// BookingNotify is called after a booking is committed and confirmed. The
// tenant is explicit because the call happens outside the booking
// transaction. Implementations must detach from the request context
// (context.WithoutCancel + timeout) so a client disconnect cannot drop the
// notification.
var BookingNotify func(ctx context.Context, tenantID, to, text string)

// PushPayload is a Web Push notification for one recipient. URL is
// the in-app destination opened on tap; Tag collapses repeats.
type PushPayload struct {
	Title string
	Body  string
	URL   string
	Tag   string
}

// PushSender delivers a Web Push notification to all subscriptions
// registered for (tenantID, userRef) — userRef is the platform push
// identity (the session email recorded by POST /v1/push/subscriptions).
// Installed by the composition root when VAPID is configured; nil
// means push is disabled and callers must treat it as best-effort
// (inbox rows remain the source of truth). Implementations should
// be detached/bounded like BookingNotify.
var PushSender func(ctx context.Context, tenantID, userRef string, p PushPayload) error

// ReminderRunSummary is one reminder-generator run's outcome.
type ReminderRunSummary struct {
	Examined int
	Sent     int
	Skipped  int
	Failed   int
	Dead     int
}

// DblessingRunReminders runs the dblessing reminder generator for a
// tenant (ledger-claimed, safe to repeat). Installed by the
// reminders feature at router build time (it owns pool+mailer); the
// staff agent tool calls it, so chat-invoked runs share the exact
// engine as dashboard/manual and scheduled runs. Nil = unavailable.
var DblessingRunReminders func(ctx context.Context, tenantID string) (ReminderRunSummary, error)
