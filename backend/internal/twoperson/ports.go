package twoperson

import (
	"context"

	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// AuditSink records audit entries for two-person request, approval, refusal, decline,
// cancellation, expiry, and solo execution (Master Plan 8.7 & C11, WP-180).
type AuditSink interface {
	Record(ctx context.Context, ev AuditEvent) error
}

// TxAuditSink is an optional extension of AuditSink allowing atomic recording inside the
// same SQLite writer transaction as two_person_request state changes (ADR 0045).
type TxAuditSink interface {
	AuditSink
	RecordTx(ctx context.Context, w *store.Writer, ev AuditEvent) error
}

// AuditEvent is one audit record produced by twoperson. Secret values never appear in Detail.
type AuditEvent struct {
	Action string
	Actor  string
	Target string
	Detail map[string]any
}

// Notifier delivers Feishu cards and notices for two-person requests and solo-mode delays
// (R30, Master Plan 8.7 & C7, WP-180 steps 4–5).
type Notifier interface {
	// NotifyTwoPersonRequested sends a Feishu card to every eligible second person.
	NotifyTwoPersonRequested(ctx context.Context, req Request, eligibleMemberIDs []string) error
	// NotifySoloStarted sends an immediate Feishu notice when a 10-minute solo delay begins.
	NotifySoloStarted(ctx context.Context, req Request) error
	// NotifySoloExecuted sends a Feishu notice when a solo-delayed action executes after 10 minutes.
	NotifySoloExecuted(ctx context.Context, req Request) error
	// NotifyTwoPersonResolved sends a Feishu notice when a request is approved, declined, cancelled, or expired.
	NotifyTwoPersonResolved(ctx context.Context, req Request, outcome string) error
}

// Publisher optionally publishes stream events if not relying solely on store.Writer.AppendEvent.
type Publisher interface {
	Publish(ctx context.Context, topic, event string, payload any) error
}

// ActionExecutor executes the underlying mutation when a two-person request is confirmed by a
// second person OR matures after the 10-minute solo delay (Master Plan C7).
//
// ExecuteTx runs inside the SAME SQLite writer transaction as the two_person_request transition.
// The optional afterCommit callback runs strictly after the SQLite transaction commits (used to
// bump in-memory caches, reauthorize sockets, or enqueue out-of-band notifications).
type ActionExecutor interface {
	ExecuteTx(ctx context.Context, w *store.Writer, req Request) (result string, afterCommit func(context.Context), err error)
}

// ActionExecutorFunc adapts a function onto ActionExecutor.
type ActionExecutorFunc func(ctx context.Context, w *store.Writer, req Request) (string, func(context.Context), error)

func (f ActionExecutorFunc) ExecuteTx(ctx context.Context, w *store.Writer, req Request) (string, func(context.Context), error) {
	return f(ctx, w, req)
}

type nopAuditSink struct{}

func (nopAuditSink) Record(context.Context, AuditEvent) error { return nil }

type nopNotifier struct{}

func (nopNotifier) NotifyTwoPersonRequested(context.Context, Request, []string) error { return nil }
func (nopNotifier) NotifySoloStarted(context.Context, Request) error                  { return nil }
func (nopNotifier) NotifySoloExecuted(context.Context, Request) error                 { return nil }
func (nopNotifier) NotifyTwoPersonResolved(context.Context, Request, string) error    { return nil }

type nopPublisher struct{}

func (nopPublisher) Publish(context.Context, string, string, any) error { return nil }
