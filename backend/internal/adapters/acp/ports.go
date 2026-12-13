package acp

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

// Alert describes an operational alert raised by the ACP adapter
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

// PermissionOption describes one selectable outcome offered in ACP `session/request_permission`.
type PermissionOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name,omitempty"`
	Kind     string `json:"kind,omitempty"` // allow_once | allow_always | reject_once | reject_always
}

// PermissionRequest describes an inbound ACP `session/request_permission` request.
// By design (Dev Plan §0.2 item 5), it contains ZERO sender identity fields.
type PermissionRequest struct {
	RequestID       string
	TurnID          string
	ThreadID        string
	SessionID       string
	ProjectID       string
	OrgID           string
	WorkDir         string
	ToolCallID      string
	ToolName        string
	Title           string
	Kind            string // read | edit | delete | move | search | execute | think | fetch | other
	Command         string
	Cwd             string
	Paths           []string
	RawInput        map[string]any
	Options         []PermissionOption
	RedLineCategory string
	RedLineRuleID   string
}

// PermissionDecision is the policy outcome sent back to the ACP agent.
type PermissionDecision struct {
	Allowed     bool
	Cancelled   bool
	OptionID    string
	Reason      string
	RoutedToMCP bool
}

// ApprovalBridge delegates red-line or out-of-worktree ACP permission requests to Guild Hall's
// MCP `guildhall.request_approval` tool using strictly the opaque per-turn MCPToken.
type ApprovalBridge interface {
	RequestApproval(ctx context.Context, mcpToken secrets.Secret, req PermissionRequest) (PermissionDecision, error)
}

// PermissionPolicy evaluates inbound ACP `session/request_permission` requests (Master Plan C5.4:
// allow worktree-scoped operations, hard-deny git push/secrets/SSH/.git/hooks, route red lines and
// out-of-worktree accesses through ApprovalBridge).
type PermissionPolicy interface {
	Evaluate(ctx context.Context, mcpToken secrets.Secret, req PermissionRequest) (PermissionDecision, error)
}

// TermsCheckGate enforces the Q22 pre-launch vendor terms check for provider accounts (Master Plan
// 10.5, WP-303: Antigravity runs only after RecordTermsCheck passes for that provider account).
type TermsCheckGate interface {
	VerifyTermsChecked(ctx context.Context, accountID string) error
}

// ProcessStartSpec holds the launch specification for one session-scoped ACP agent subprocess.
// Credentials live exclusively inside Secrets and are never logged or persisted.
type ProcessStartSpec struct {
	ThreadID  string
	OrgID     string
	WorkDir   string
	ConfigDir string            // per-org $GH/providers/<org>/acp (mode 0700)
	HomeDir   string            // dedicated per-org HOME (mode 0700)
	Binary    string            // e.g. "agy", "opencode", "goose"
	Args      []string          // e.g. ["acp"]
	Env       map[string]string // non-secret env vars only (PATH with shims first, proxy, etc.)
	Secrets   *secrets.Secrets  // provider credentials & opaque turn token; never logged
}

// LogValue emits safe non-secret metadata to slog, always redacting Secrets.
func (s ProcessStartSpec) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("thread_id", s.ThreadID),
		slog.String("org_id", s.OrgID),
		slog.String("binary", s.Binary),
		slog.String("config_dir", s.ConfigDir),
		slog.String("home_dir", s.HomeDir),
		slog.String("secrets", secrets.Redacted),
	)
}

// Process represents one running ACP subprocess exposing stdio JSON-RPC pipes.
type Process interface {
	PID() int
	Stdin() io.WriteCloser
	Stdout() io.ReadCloser
	Stderr() io.ReadCloser // optional; may return nil
	Kill(ctx context.Context) error
	Wait() error
}

// ProcessLauncher abstracts spawning ACP subprocesses so production runs real ACP agents in an
// isolated Unix process group (ExecLauncher) while tests can run testkit.FakeACP or recorded
// JSON-RPC fixtures.
type ProcessLauncher interface {
	Start(ctx context.Context, spec ProcessStartSpec) (Process, error)
}
