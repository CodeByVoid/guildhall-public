package codex

import (
	"context"
	"io"
	"log/slog"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

// AuditEvent describes one adapter audit record (Master Plan C5: backend.process_started,
// backend.process_stopped, tool.call). Details must never contain secret values.
type AuditEvent struct {
	Actor   string
	Action  string
	Target  string
	Details map[string]any
}

// AuditSink records adapter lifecycle and tool-call audit entries.
type AuditSink interface {
	Record(ctx context.Context, ev AuditEvent) error
}

// AuditLogSink adapts *audit.Log to AuditSink.
func AuditLogSink(log *audit.Log) AuditSink {
	if log == nil {
		return nopAuditSink{}
	}
	return auditLogAdapter{log: log}
}

type auditLogAdapter struct {
	log *audit.Log
}

func (a auditLogAdapter) Record(ctx context.Context, ev AuditEvent) error {
	actor := ev.Actor
	if actor == "" {
		actor = "guildhall-hub"
	}
	_, err := a.log.Append(ctx, audit.Entry{
		Actor:   actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Details,
	})
	return err
}

type nopAuditSink struct{}

func (nopAuditSink) Record(context.Context, AuditEvent) error { return nil }

// Alert describes an operational alert raised by the Codex adapter
// (Master Plan C5: backend_start_failed, provider_login_expired, deduplicated per account).
type Alert struct {
	Kind      string // "backend_start_failed" | "provider_login_expired"
	Severity  string // "info" | "warning" | "critical"
	Subject   string
	DedupeKey string
	Detail    map[string]any
}

// AlertSink raises operational alerts without writing directly to the alert SQLite table
// (Dev Plan §1: only internal/alerts creates alert rows).
type AlertSink interface {
	Raise(ctx context.Context, a Alert) error
}

type nopAlertSink struct{}

func (nopAlertSink) Raise(context.Context, Alert) error { return nil }

// ApprovalRequest describes an inbound Codex app-server approval request
// (`item/commandExecution/requestApproval`, `item/fileChange/requestApproval`,
// `execCommandApproval`, or `applyPatchApproval`).
// By design (Dev Plan §0.2 item 5), it contains ZERO sender identity fields.
type ApprovalRequest struct {
	RequestID       string
	Method          string
	TurnID          string
	ThreadID        string
	CodexThreadID   string
	ProjectID       string
	OrgID           string
	WorkDir         string
	ItemID          string
	Kind            string // "command" | "file_change"
	Command         string
	Cwd             string
	Paths           []string
	Reason          string
	RawParams       map[string]any
	RedLineCategory string
	RedLineRuleID   string
}

// ApprovalDecision is the policy outcome sent back to `codex app-server`.
type ApprovalDecision struct {
	Allowed     bool
	Reason      string
	RoutedToMCP bool
}

// ApprovalBridge delegates red-line or out-of-worktree Codex approval requests to Guild Hall's
// MCP `guildhall.request_approval` tool using strictly the opaque per-turn MCPToken.
type ApprovalBridge interface {
	RequestApproval(ctx context.Context, mcpToken secrets.Secret, req ApprovalRequest) (ApprovalDecision, error)
}

// ApprovalPolicy evaluates inbound Codex app-server approval requests (Master Plan C5.3:
// auto-approve inside thread worktree, deny elsewhere, route red lines to MCP approval).
type ApprovalPolicy interface {
	Evaluate(ctx context.Context, mcpToken secrets.Secret, req ApprovalRequest) (ApprovalDecision, error)
}

// ProcessStartSpec holds the launch specification for one per-org `codex app-server` subprocess.
// Organization credentials live exclusively in Secrets and are never logged or persisted.
// Per-turn MCP tokens are NEVER placed in the org process env (Master Plan C5.3).
type ProcessStartSpec struct {
	OrgID     string
	ConfigDir string            // per-org CODEX_HOME (mode 0700)
	HomeDir   string            // dedicated per-org HOME (mode 0700)
	Args      []string          // default ["app-server"]
	Env       map[string]string // non-secret env vars only
	Secrets   *secrets.Secrets  // org provider credentials only; never logged
}

// LogValue emits safe non-secret metadata to slog, always redacting Secrets.
func (s ProcessStartSpec) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("org_id", s.OrgID),
		slog.String("config_dir", s.ConfigDir),
		slog.String("home_dir", s.HomeDir),
		slog.String("secrets", secrets.Redacted),
	)
}

// Process represents one running per-org `codex app-server` subprocess exposing stdio JSON-RPC pipes.
type Process interface {
	PID() int
	Stdin() io.WriteCloser
	Stdout() io.ReadCloser
	Stderr() io.ReadCloser // optional; may return nil
	Kill(ctx context.Context) error
	Wait() error
}

// ProcessLauncher abstracts spawning per-org `codex app-server` processes so production runs
// real `codex app-server` in an isolated Unix process group (ExecLauncher) while tests can run
// `testkit.FakeCodex` or recorded JSON-RPC fixtures.
type ProcessLauncher interface {
	Start(ctx context.Context, spec ProcessStartSpec) (Process, error)
}
