package claudecode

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

// Alert describes an operational alert raised by the Claude Code adapter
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

// PermissionRequest describes a runtime tool-permission request received from Claude Code
// (either via stream-json control_request `can_use_tool` or permission_request).
// By design (Dev Plan §0.2 item 5), it contains ZERO sender identity fields.
type PermissionRequest struct {
	RequestID       string
	TurnID          string
	ThreadID        string
	ProjectID       string
	OrgID           string
	WorkDir         string
	ToolName        string
	Input           map[string]any
	RedLineCategory string // non-empty when red-line classifier matched
	RedLineRuleID   string
}

// PermissionDecision is the outcome returned by PermissionPolicy or ApprovalBridge.
type PermissionDecision struct {
	Allowed      bool
	Reason       string
	UpdatedInput map[string]any
	RoutedToMCP  bool
}

// ApprovalBridge bridges non-allowlisted or red-line permission requests to Guild Hall's MCP
// `guildhall.request_approval` tool (Master Plan C5.2, Dev Plan §3.4).
// The bridge MUST resolve initiator/co-sender permissions solely from the opaque per-turn MCPToken
// (never from prompt text or readable tool arguments, Dev Plan §0.2 item 5).
type ApprovalBridge interface {
	RequestApproval(ctx context.Context, mcpToken secrets.Secret, req PermissionRequest) (PermissionDecision, error)
}

// PermissionPolicy evaluates whether a Claude Code tool call is allowed by worktree allow-rules,
// denied outright, or routed through ApprovalBridge.
type PermissionPolicy interface {
	Evaluate(ctx context.Context, mcpToken secrets.Secret, req PermissionRequest) (PermissionDecision, error)
}

// ProcessStartSpec holds the launch specification for one Claude Code subprocess.
// Credentials live exclusively in Secrets and are never logged, formatted, or persisted to disk.
type ProcessStartSpec struct {
	ThreadID             string
	OrgID                string
	SessionID            string // non-empty when resuming (`--resume <id>`)
	Model                string
	Effort               string
	WorkDir              string
	ConfigDir            string // per-org CLAUDE_CONFIG_DIR (mode 0700)
	HomeDir              string // dedicated per-org HOME (mode 0700)
	MCPConfigPath        string // per-turn run/turns/<turn>/mcp.json (mode 0600)
	SystemPromptPath     string // per-turn run/turns/<turn>/system-prompt.md (mode 0600)
	PermissionMode       string
	PermissionPromptTool string
	Args                 []string          // full CLI arguments passed to `claude`
	Env                  map[string]string // non-secret env vars only
	Secrets              *secrets.Secrets  // redacted secret env vars; never logged
}

// LogValue emits safe non-secret metadata to slog, always redacting Secrets.
func (s ProcessStartSpec) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("thread_id", s.ThreadID),
		slog.String("org_id", s.OrgID),
		slog.String("session_id", s.SessionID),
		slog.String("model", s.Model),
		slog.String("work_dir", s.WorkDir),
		slog.String("config_dir", s.ConfigDir),
		slog.String("home_dir", s.HomeDir),
		slog.String("permission_mode", s.PermissionMode),
		slog.String("secrets", secrets.Redacted),
	)
}

// Process represents one running Claude Code subprocess exposing line-oriented stdio pipes and
// process-group lifecycle controls.
type Process interface {
	PID() int
	Stdin() io.WriteCloser
	Stdout() io.ReadCloser
	Stderr() io.ReadCloser // optional; may return nil
	Interrupt() error      // sends SIGINT to the process group
	Kill(ctx context.Context) error
	Wait() error
}

// ProcessLauncher abstracts spawning Claude Code subprocesses so production runs real `claude`
// inside an isolated Unix process group (ExecLauncher) while tests can run recorded-session fakes.
type ProcessLauncher interface {
	Start(ctx context.Context, spec ProcessStartSpec) (Process, error)
}
