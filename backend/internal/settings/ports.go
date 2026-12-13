package settings

import (
	"context"
	"log/slog"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// AuditEvent is one audit record produced by internal/settings.
// Secret values never appear in Details.
type AuditEvent struct {
	Actor   string
	Action  string
	Target  string
	Details map[string]any
}

// TxAuditSink appends an audit record atomically inside the store write transaction that
// modifies `hub_setting` or `member` (Master Plan C11, Dev Plan §3.13).
type TxAuditSink interface {
	AppendTx(ctx context.Context, w *store.Writer, ev AuditEvent) error
}

// AuditLogAdapter adapts *audit.Log onto TxAuditSink.
type AuditLogAdapter struct {
	log *audit.Log
}

// NewAuditLogAdapter wraps log so internal/settings writes hash-chained audit rows atomically.
func NewAuditLogAdapter(log *audit.Log) TxAuditSink {
	if log == nil {
		return nil
	}
	return &AuditLogAdapter{log: log}
}

// AppendTx implements TxAuditSink.
func (a *AuditLogAdapter) AppendTx(ctx context.Context, w *store.Writer, ev AuditEvent) error {
	_, err := a.log.AppendTx(ctx, w, audit.Entry{
		Actor:   ev.Actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Details,
	})
	return err
}

// Publisher broadcasts stream events (e.g. `setting.changed`, `window.changed`, `policy.updated`,
// `signing.windows_provider_changed`) on topic `hub` or `me:<member_id>`.
// *stream.Hub implements this interface directly.
type Publisher interface {
	Publish(ctx context.Context, topic, event string, payload any) error
}

// RoleResolver loads the active V6-1 roles held by a member at hub scope (`all`).
type RoleResolver interface {
	RolesOf(ctx context.Context, memberID string) ([]identity.RoleGrant, error)
}

// TokenVerifier verifies a Bearer access token for Connect RPC handlers.
// *identity.Service implements this interface directly.
type TokenVerifier interface {
	VerifyAccessToken(ctx context.Context, rawToken string) (identity.Session, error)
}

// PlayAccountChecker reports whether the hub has a confirmed Google Play developer account
// (Dev Plan §3.13 `distribution.android.play_internal`, R44).
// When nil in Options, Registry checks table `developer_account` in SQLite.
type PlayAccountChecker func(ctx context.Context) (bool, error)

// WindowsPFXChecker validates that a tested local PFX exists when selecting `local_pfx`
// (Dev Plan §3.13 `signing.windows.provider`). Optional; when nil, `local_pfx` is allowed.
type WindowsPFXChecker func(ctx context.Context) error

// CloudRunnerChecker reports whether any cloud runner is currently enabled (for derived read-only
// `buildq.cloud.enabled`, Dev Plan §3.13, R42). When nil, Registry checks table `cloud_runner`.
type CloudRunnerChecker func(ctx context.Context) (bool, error)

// WindowChangeListener is invoked after `buildq.exclusive_window` commits so scheduler/buildq can
// recompute derived schedules immediately (R12, R37).
type WindowChangeListener func(ctx context.Context, win ExclusiveWindow, derived map[string]string)

// Options configures a settings Registry.
type Options struct {
	Audit            TxAuditSink
	AuditLog         *audit.Log // convenience: automatically wrapped with NewAuditLogAdapter if Audit is nil
	Publisher        Publisher
	Roles            RoleResolver
	Verifier         TokenVerifier
	PlayAccountCheck PlayAccountChecker
	WindowsPFXCheck  WindowsPFXChecker
	CloudRunnerCheck CloudRunnerChecker
	OnWindowChanged  WindowChangeListener
	RequireConfirm   bool // when true, Set rejects unconfirmed disabling of crash reports / active time
	Now              func() time.Time
	Logger           *slog.Logger
}
