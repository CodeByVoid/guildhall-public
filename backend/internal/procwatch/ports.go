package procwatch

import (
	"context"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
)

// Canonical procwatch actions, notice keys, end reasons, and defaults (Master Plan C14).
const (
	DefaultScanInterval        = 5 * time.Second
	DefaultSigningScanInterval = 2 * time.Second
	DefaultKillGrace           = 5 * time.Second
	DefaultReaperInterval      = 15 * time.Second
	DefaultStopTurnAfterKills  = 3

	// NoticeKeyKilled is posted to the owning thread when procwatch terminates an inline heavy tool.
	NoticeKeyKilled = "procwatch.killed"
	// NoticeKeyTurnStopped is posted when the repeat-kill rule stops a turn (Master Plan C14).
	NoticeKeyTurnStopped = "procwatch.turn_stopped"

	// EndReasonQueueBypass is the canonical lower_snake turn end reason on the 3rd kill (Master Plan C14).
	EndReasonQueueBypass = "queue_bypass"
	// SigningReasonExposureSuspected is raised when a foreign process opens a signing RAM disk (Master Plan C14).
	SigningReasonExposureSuspected = "signing_exposure_suspected"

	// Audit actions (Master Plan C14 Observability & C5).
	AuditActionKill             = "procwatch.kill"
	AuditActionTurnStopped      = "procwatch.turn_stopped"
	AuditActionSigningExposure  = "signing.exposure_suspected"
	AuditActionProcessStarted   = "backend.process_started"
	AuditActionProcessStopped   = "backend.process_stopped"
	AuditActionExecutorOverCap  = "executor.over_budget"
	CanonicalQueueNoticeMessage = "Builds run through the Guild Hall queue; use the command normally and it will be queued."

	// Dev Plan §19.4 ACP resident footprint warning threshold (0.6 GiB for 60 s; never killed).
	defaultACPOverBudgetBytes = 600 << 20
	defaultACPOverBudgetDwell = 60 * time.Second
	// Master Plan 21.4 lean OS diet check: Xcode.app open > 10 minutes.
	defaultXcodeOpenWarnAfter = 10 * time.Minute
)

// ProcessInfo represents one OS process returned by ProcessScanner.
type ProcessInfo struct {
	PID      int
	PPID     int
	PGID     int
	UID      int
	Comm     string        // executable basename or argv[0]
	ExecPath string        // full executable path when available
	Args     string        // full command line (argv[0] + arguments)
	RSSBytes int64         // resident memory in bytes
	Elapsed  time.Duration // elapsed runtime since process start
}

// ProcessScanner lists candidate OS processes (real Unix ps scanner or deterministic test fake).
type ProcessScanner interface {
	List(ctx context.Context) ([]ProcessInfo, error)
}

// ProcessScannerFunc adapts a function to ProcessScanner.
type ProcessScannerFunc func(ctx context.Context) ([]ProcessInfo, error)

// List calls f(ctx).
func (f ProcessScannerFunc) List(ctx context.Context) ([]ProcessInfo, error) {
	return f(ctx)
}

// ProcessKiller terminates an offending heavy tool process and its descendant subtree safely
// without ever signaling the owning executor process or guildd.
type ProcessKiller interface {
	KillTree(ctx context.Context, root ProcessInfo, subtree []ProcessInfo, execPGID int, grace time.Duration) ([]int, error)
}

// TrackedExecutor is the minimal live executor record consumed by Watcher to identify executor
// process trees (directly supplied by *LifecycleManager).
type TrackedExecutor struct {
	ID       string
	Kind     string // claudecode | codex | hermes | acp
	Backend  string
	ThreadID string
	TurnID   string
	PID      int
	PGID     int
}

// ExecutorSource returns currently live executor processes whose process trees are watched.
type ExecutorSource interface {
	ActiveExecutors() []TrackedExecutor
}

// ExecutorSourceFunc adapts a function to ExecutorSource.
type ExecutorSourceFunc func() []TrackedExecutor

// ActiveExecutors calls f().
func (f ExecutorSourceFunc) ActiveExecutors() []TrackedExecutor {
	return f()
}

// IdleAdapter is implemented directly by all Guild Hall backend adapters (*claudecode.Adapter,
// *codex.Adapter, *hermes.Adapter) so LifecycleManager can drive both tracked sessions and
// adapter-managed process pools uniformly.
type IdleAdapter interface {
	Kind() string
	StopIdle(ctx context.Context, olderThan time.Duration) int
}

// ThreadNotice is a system message posted to a thread when procwatch intervenes.
type ThreadNotice struct {
	ThreadID  string
	TurnID    string
	Key       string // NoticeKeyKilled | NoticeKeyTurnStopped
	Tool      string
	PID       int
	KillCount int
	Message   string
}

// ThreadNotifier delivers procwatch system messages into a thread timeline.
type ThreadNotifier interface {
	PostThreadNotice(ctx context.Context, notice ThreadNotice) error
}

// ThreadNotifierFunc adapts a function to ThreadNotifier.
type ThreadNotifierFunc func(ctx context.Context, notice ThreadNotice) error

// PostThreadNotice calls f(ctx, notice).
func (f ThreadNotifierFunc) PostThreadNotice(ctx context.Context, notice ThreadNotice) error {
	return f(ctx, notice)
}

// TurnStopper stops a turn when the repeat-kill limit (default 3) is reached (Master Plan C14).
type TurnStopper interface {
	StopTurn(ctx context.Context, threadID, turnID, endReason, message string) error
}

// TurnStopperFunc adapts a function to TurnStopper.
type TurnStopperFunc func(ctx context.Context, threadID, turnID, endReason, message string) error

// StopTurn calls f(ctx, threadID, turnID, endReason, message).
func (f TurnStopperFunc) StopTurn(ctx context.Context, threadID, turnID, endReason, message string) error {
	return f(ctx, threadID, turnID, endReason, message)
}

// LeadNotifier optionally notifies a thread's lead when a turn is stopped for repeated bypasses.
type LeadNotifier interface {
	NotifyLead(ctx context.Context, threadID, turnID, reason, message string) error
}

// AuditEvent is one procwatch / lifecycle audit record. Never contains secret values or sender PII.
type AuditEvent struct {
	Actor   string
	Action  string
	Target  string
	Details map[string]any
}

// AuditSink records procwatch and executor lifecycle audit entries.
type AuditSink interface {
	Record(ctx context.Context, ev AuditEvent) error
}

// AuditLogSink adapts *audit.Log onto AuditSink.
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

// Alert describes an operational alert raised through internal/alerts (Dev Plan §1 boundary:
// only internal/alerts creates alert rows).
type Alert struct {
	Kind      string
	Severity  string // "info" | "warning" | "critical"
	Subject   string
	DedupeKey string
	Detail    map[string]any
}

// AlertSink raises operational alerts from procwatch (e.g. signing exposure suspected).
type AlertSink interface {
	Raise(ctx context.Context, a Alert) error
}

// SigningOpener describes one process holding an open file descriptor on a signing RAM disk.
type SigningOpener struct {
	PID     int
	PGID    int
	Command string
	Path    string
}

// SigningOpenerScanner lists processes with open handles on a signing RAM disk mount path.
type SigningOpenerScanner interface {
	Openers(ctx context.Context, mountPath string) ([]SigningOpener, error)
}

// SigningAbortHandler aborts an active signing step when a foreign process accesses the RAM disk.
type SigningAbortHandler interface {
	AbortSigning(ctx context.Context, jobID, reason string, openers []SigningOpener) error
}
