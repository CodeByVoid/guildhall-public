package recovery

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mattn/go-sqlite3"
	"github.com/oklog/ulid/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/hubstatus"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// Default timings and limits for WP-111 startup recovery and WP-514 UPS drain.
const (
	// DefaultReconnectWindow is the V5/V6 30 s startup grace window during which guild-buildd and
	// previously-online build nodes may reconnect and reclaim running non-signing build jobs
	// (Master Plan 11.4 step 4, WP-111).
	DefaultReconnectWindow = 30 * time.Second

	// DefaultAuditTailWindow is the number of trailing hash-chained audit rows verified during
	// Step 1 startup integrity checks.
	DefaultAuditTailWindow = 256

	// DefaultReconnectPollInterval is the fallback poll cadence when a ReconnectObserver does not
	// expose a notification channel.
	DefaultReconnectPollInterval = 50 * time.Millisecond

	// Canonical recovery and power-loss alert kinds (Dev Plan §3.14, internal/alerts catalogue).
	AlertKindWatchdogRestart      = "watchdog_restart"
	AlertKindHubRecovered         = "hub_recovered"
	AlertKindSigningCleanupFailed = "signing_cleanup_failed"
	AlertKindAuditVerifyFailed    = "audit_verify_failed"
	AlertKindUPSOnBattery         = "ups_on_battery"
	AlertKindUPSShutdownPending   = "ups_shutdown_pending"

	// Canonical alert severities matching internal/alerts.
	AlertSeverityInfo     = "info"
	AlertSeverityWarning  = "warning"
	AlertSeverityCritical = "critical"

	// Canonical end reasons (contracts/errors.md lower_snake, R1).
	EndReasonHubRestarted   = "hub_restarted"
	EndReasonPowerLossDrain = "power_loss_drain"

	// Canonical audit actions (Master Plan C23, Dev Plan §3.15).
	AuditActionHubRecovered  = "hub.recovered"
	AuditActionHubPowerDrain = "hub.power_drain"
)

// NewBootID generates a unique boot identifier for a guildd process lifetime (Master Plan 11.2/C18).
func NewBootID() string {
	return "boot_" + ulid.Make().String()
}

// ---------- Audit Port ----------

// AuditEvent is one hash-chained audit record emitted by recovery or UPS clean drain.
type AuditEvent struct {
	Actor   string
	Action  string
	Target  string
	Details map[string]any
}

// AuditSink records hash-chained audit entries without coupling recovery to concrete callers.
type AuditSink interface {
	Record(ctx context.Context, ev AuditEvent) error
}

// AuditSinkFunc adapts a function to AuditSink.
type AuditSinkFunc func(ctx context.Context, ev AuditEvent) error

// Record implements AuditSink.
func (f AuditSinkFunc) Record(ctx context.Context, ev AuditEvent) error {
	if f == nil {
		return nil
	}
	return f(ctx, ev)
}

type auditLogSink struct {
	log *audit.Log
}

// NewAuditLogSink adapts *audit.Log onto AuditSink.
func NewAuditLogSink(log *audit.Log) AuditSink {
	if log == nil {
		return nil
	}
	return auditLogSink{log: log}
}

func (a auditLogSink) Record(ctx context.Context, ev AuditEvent) error {
	actor := strings.TrimSpace(ev.Actor)
	if actor == "" {
		actor = "system"
	}
	_, err := a.log.Append(ctx, audit.Entry{
		Actor:   actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Details,
	})
	return err
}

// ---------- Alerts Port (NEVER writes directly to SQLite `alert` table!) ----------

// AlertOccurrence mirrors hubstatus.AlertOccurrence / internal/alerts.RaiseInput.
type AlertOccurrence = hubstatus.AlertOccurrence

// AlertRaiser raises alerts strictly through internal/alerts (WP-182 boundary rule).
type AlertRaiser interface {
	Raise(ctx context.Context, occ AlertOccurrence) error
}

// AlertClearer resolves alerts by dedupe key strictly through internal/alerts (resolved_by = system).
type AlertClearer interface {
	Clear(ctx context.Context, dedupeKey string) error
}

// AlertSink combines raising and clearing alerts via internal/alerts.
type AlertSink interface {
	AlertRaiser
	AlertClearer
}

// AlertRaiserFunc adapts a plain function to AlertRaiser.
type AlertRaiserFunc func(ctx context.Context, occ AlertOccurrence) error

// Raise implements AlertRaiser.
func (f AlertRaiserFunc) Raise(ctx context.Context, occ AlertOccurrence) error {
	if f == nil {
		return nil
	}
	return f(ctx, occ)
}

// AlertSinkFuncs adapts Raise and Clear callbacks onto AlertSink.
type AlertSinkFuncs struct {
	RaiseFn func(ctx context.Context, occ AlertOccurrence) error
	ClearFn func(ctx context.Context, dedupeKey string) error
}

// Raise implements AlertRaiser.
func (f AlertSinkFuncs) Raise(ctx context.Context, occ AlertOccurrence) error {
	if f.RaiseFn == nil {
		return nil
	}
	return f.RaiseFn(ctx, occ)
}

// Clear implements AlertClearer.
func (f AlertSinkFuncs) Clear(ctx context.Context, dedupeKey string) error {
	if f.ClearFn == nil {
		return nil
	}
	return f.ClearFn(ctx, dedupeKey)
}

// ---------- V5/V6 Build Runner & Build Node Reconnect Port (Step 4) ----------

// ReconnectState captures which build runners (guild-buildd) and build nodes have reconnected
// during the startup reconnect window and which running jobs they reclaimed.
type ReconnectState struct {
	// ReclaimedJobs maps job_id -> owner ("hub:<runner_id>" or "node:<node_id>").
	ReclaimedJobs map[string]string
	// ReconnectedNodes is the set of node_ids that completed handshake during the window.
	ReconnectedNodes map[string]bool
	// HubRunnerConnected reports whether guild-buildd connected during the window.
	HubRunnerConnected bool
}

// ReconnectObserver supplies live runner/node reconnect state to Step 4 of startup recovery.
type ReconnectObserver interface {
	Snapshot(ctx context.Context) (ReconnectState, error)
	// Updates returns an optional channel signalled whenever a runner or node connects or
	// reports a running job. Returning nil falls back to polling.
	Updates() <-chan struct{}
}

// ReconnectCoordinator is a thread-safe concrete ReconnectObserver that guild-buildd hello
// handlers and build-node NodeHello handlers update as peers reconnect during startup recovery.
type ReconnectCoordinator struct {
	mu               sync.RWMutex
	reclaimedJobs    map[string]string
	reconnectedNodes map[string]bool
	hubConnected     bool
	notify           chan struct{}
}

// NewReconnectCoordinator creates an empty ReconnectCoordinator.
func NewReconnectCoordinator() *ReconnectCoordinator {
	return &ReconnectCoordinator{
		reclaimedJobs:    make(map[string]string),
		reconnectedNodes: make(map[string]bool),
		notify:           make(chan struct{}, 1),
	}
}

// ReportHubRunner records that guild-buildd reconnected and optionally reclaimed runningJobID.
func (c *ReconnectCoordinator) ReportHubRunner(runnerID, runningJobID string) {
	c.mu.Lock()
	c.hubConnected = true
	if id := strings.TrimSpace(runningJobID); id != "" {
		owner := "hub"
		if rid := strings.TrimSpace(runnerID); rid != "" {
			owner = "hub:" + rid
		}
		c.reclaimedJobs[id] = owner
	}
	c.mu.Unlock()
	c.signal()
}

// ReportNode records that a build node reconnected and optionally reclaimed runningJobID.
func (c *ReconnectCoordinator) ReportNode(nodeID, runningJobID string) {
	nid := strings.TrimSpace(nodeID)
	c.mu.Lock()
	if nid != "" {
		c.reconnectedNodes[nid] = true
	}
	if id := strings.TrimSpace(runningJobID); id != "" && nid != "" {
		c.reclaimedJobs[id] = "node:" + nid
	}
	c.mu.Unlock()
	c.signal()
}

// Snapshot implements ReconnectObserver.
func (c *ReconnectCoordinator) Snapshot(_ context.Context) (ReconnectState, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	jobs := make(map[string]string, len(c.reclaimedJobs))
	for k, v := range c.reclaimedJobs {
		jobs[k] = v
	}
	nodes := make(map[string]bool, len(c.reconnectedNodes))
	for k, v := range c.reconnectedNodes {
		nodes[k] = v
	}
	return ReconnectState{
		ReclaimedJobs:      jobs,
		ReconnectedNodes:   nodes,
		HubRunnerConnected: c.hubConnected,
	}, nil
}

// Updates implements ReconnectObserver.
func (c *ReconnectCoordinator) Updates() <-chan struct{} {
	return c.notify
}

func (c *ReconnectCoordinator) signal() {
	select {
	case c.notify <- struct{}{}:
	default:
	}
}

// ---------- Signer Cleanup Port (Step 4b & WP-514 Drain) ----------

// SignerCleanupReport summarizes one `guild-signer cleanup --all-interrupted` execution.
type SignerCleanupReport struct {
	Invoked          bool     `json:"invoked"`
	CleanedJobs      []string `json:"cleaned_jobs"`
	OrphanRAMDisks   []string `json:"orphan_ramdisks"`
	RemovedKeychains int      `json:"removed_keychains"`
	IncompleteCount  int      `json:"incomplete_count"`
	Errors           []string `json:"errors,omitempty"`
}

// SignerCleaner invokes signing session teardown (`guild-signer cleanup --all-interrupted`),
// ensuring zero leftover ephemeral RAM disks and zero temporary keychains survive crash recovery
// or UPS clean drain.
type SignerCleaner interface {
	CleanupAllInterrupted(ctx context.Context) (SignerCleanupReport, error)
}

// SignerCleanerFunc adapts a function to SignerCleaner.
type SignerCleanerFunc func(ctx context.Context) (SignerCleanupReport, error)

// CleanupAllInterrupted implements SignerCleaner.
func (f SignerCleanerFunc) CleanupAllInterrupted(ctx context.Context) (SignerCleanupReport, error) {
	if f == nil {
		return SignerCleanupReport{}, nil
	}
	return f(ctx)
}

// CommandRunner executes an external command (injectable for cross-platform hermetic tests).
type CommandRunner func(ctx context.Context, name string, args ...string) (stdout, stderr []byte, err error)

// DefaultCommandRunner executes name with args via os/exec.
func DefaultCommandRunner(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	return outBuf.Bytes(), errBuf.Bytes(), err
}

// CLISignerCleaner invokes the `guild-signer cleanup --all-interrupted` binary (R2:
// `/opt/guildhall/bin/guild-signer` on production hubs, or a test binary/command runner).
type CLISignerCleaner struct {
	Binary        string // default "/opt/guildhall/bin/guild-signer"
	GuilddURL     string
	TokenFile     string
	RAMDiskRoot   string
	StateDir      string
	SignerdSocket string
	Exec          CommandRunner
}

type cliSignerRecoveryJSON struct {
	CleanedJobs []struct {
		JobID            string `json:"job_id"`
		KeychainDeleted  bool   `json:"keychain_deleted"`
		RAMDiskDetached  bool   `json:"ramdisk_detached"`
		CleanupCompleted bool   `json:"cleanup_completed"`
	} `json:"cleaned_jobs"`
	OrphanMounts    []string `json:"orphan_mounts"`
	IncompleteCount int      `json:"incomplete_count"`
	Errors          []string `json:"errors"`
}

// CleanupAllInterrupted runs `guild-signer cleanup --all-interrupted` and parses its JSON report.
func (c *CLISignerCleaner) CleanupAllInterrupted(ctx context.Context) (SignerCleanupReport, error) {
	bin := strings.TrimSpace(c.Binary)
	if bin == "" {
		bin = "/opt/guildhall/bin/guild-signer"
	}
	args := []string{"cleanup", "--all-interrupted"}
	if strings.TrimSpace(c.GuilddURL) != "" {
		args = append(args, "--guildd-url", strings.TrimSpace(c.GuilddURL))
	}
	if strings.TrimSpace(c.TokenFile) != "" {
		args = append(args, "--token-file", strings.TrimSpace(c.TokenFile))
	}
	if strings.TrimSpace(c.RAMDiskRoot) != "" {
		args = append(args, "--ramdisk-root", strings.TrimSpace(c.RAMDiskRoot))
	}
	if strings.TrimSpace(c.StateDir) != "" {
		args = append(args, "--state-dir", strings.TrimSpace(c.StateDir))
	}
	if strings.TrimSpace(c.SignerdSocket) != "" {
		args = append(args, "--signerd-socket", strings.TrimSpace(c.SignerdSocket))
	}
	run := c.Exec
	if run == nil {
		run = DefaultCommandRunner
	}
	stdout, stderr, err := run(ctx, bin, args...)
	rep := SignerCleanupReport{
		Invoked:        true,
		CleanedJobs:    []string{},
		OrphanRAMDisks: []string{},
	}
	if len(bytes.TrimSpace(stdout)) > 0 {
		var parsed cliSignerRecoveryJSON
		if jerr := json.Unmarshal(bytes.TrimSpace(stdout), &parsed); jerr == nil {
			for _, cj := range parsed.CleanedJobs {
				if cj.JobID != "" {
					rep.CleanedJobs = append(rep.CleanedJobs, cj.JobID)
				}
				if cj.KeychainDeleted {
					rep.RemovedKeychains++
				}
			}
			sort.Strings(rep.CleanedJobs)
			rep.OrphanRAMDisks = append(rep.OrphanRAMDisks, parsed.OrphanMounts...)
			sort.Strings(rep.OrphanRAMDisks)
			rep.IncompleteCount = parsed.IncompleteCount
			rep.Errors = append(rep.Errors, parsed.Errors...)
		}
	}
	if err != nil {
		msg := strings.TrimSpace(string(stderr))
		if msg == "" {
			msg = err.Error()
		}
		rep.Errors = append(rep.Errors, msg)
		if rep.IncompleteCount == 0 {
			rep.IncompleteCount = 1
		}
		return rep, fmt.Errorf("guild-signer cleanup --all-interrupted: %s: %w", msg, err)
	}
	return rep, nil
}

// ---------- Exclusive Window Restore Port (Step 4c) ----------

// WindowRestorer resets any held/active exclusive heavy-job window state back to normal profile
// caps cleanly after a crash (WP-111 step 2), without modifying the persisted admin setting.
type WindowRestorer interface {
	RestoreNormalCaps(ctx context.Context) error
}

// WindowRestorerFunc adapts a function to WindowRestorer.
type WindowRestorerFunc func(ctx context.Context) error

// RestoreNormalCaps implements WindowRestorer.
func (f WindowRestorerFunc) RestoreNormalCaps(ctx context.Context) error {
	if f == nil {
		return nil
	}
	return f(ctx)
}

// ---------- Outbox, Scheduler & Card Refresh Ports (Steps 5, 6, 7) ----------

// OutboxRecoverer transitions Executing side_effect rows to Uncertain without re-executing them.
// Callers using internal/outbox may either register outbox.Engine.RecoveryStep() directly or
// supply an OutboxRecoverer in Config.
type OutboxRecoverer interface {
	RecoverExecutingCount(ctx context.Context) (int, error)
}

// OutboxRecovererFunc adapts a function to OutboxRecoverer.
type OutboxRecovererFunc func(ctx context.Context) (int, error)

// RecoverExecutingCount implements OutboxRecoverer.
func (f OutboxRecovererFunc) RecoverExecutingCount(ctx context.Context) (int, error) {
	if f == nil {
		return 0, nil
	}
	return f(ctx)
}

// MissedScheduleReconciler reconciles missed scheduled jobs without running any of them late.
// Callers using internal/scheduler may either register scheduler.Scheduler.RecoveryStep() directly
// or supply a MissedScheduleReconciler in Config.
type MissedScheduleReconciler interface {
	SweepMissedCount(ctx context.Context) (int, error)
}

// MissedScheduleReconcilerFunc adapts a function to MissedScheduleReconciler.
type MissedScheduleReconcilerFunc func(ctx context.Context) (int, error)

// SweepMissedCount implements MissedScheduleReconciler.
func (f MissedScheduleReconcilerFunc) SweepMissedCount(ctx context.Context) (int, error) {
	if f == nil {
		return 0, nil
	}
	return f(ctx)
}

// CardRefresher implements Master Plan 11.3 "[DC] Card refresh exception": updating existing
// Feishu status cards of interrupted turns to show "Interrupted" without sending a new message.
type CardRefresher interface {
	RefreshInterruptedCard(ctx context.Context, threadID, turnID string, restartedAt time.Time) error
}

// CardRefresherFunc adapts a function to CardRefresher.
type CardRefresherFunc func(ctx context.Context, threadID, turnID string, restartedAt time.Time) error

// RefreshInterruptedCard implements CardRefresher.
func (f CardRefresherFunc) RefreshInterruptedCard(ctx context.Context, threadID, turnID string, restartedAt time.Time) error {
	if f == nil {
		return nil
	}
	return f(ctx, threadID, turnID, restartedAt)
}

// ---------- SQLite WAL Checkpoint Helper (WP-514 Clean Drain) ----------

// WALCheckpointResult captures the 3-tuple returned by SQLite `PRAGMA wal_checkpoint(TRUNCATE)`.
type WALCheckpointResult struct {
	Busy         int `json:"busy"`
	LogFrames    int `json:"log_frames"`
	Checkpointed int `json:"checkpointed"`
}

// WALCheckpointer flushes pending writes and executes PRAGMA wal_checkpoint(TRUNCATE).
type WALCheckpointer interface {
	CheckpointWAL(ctx context.Context, st *store.Store) (WALCheckpointResult, error)
}

// WALCheckpointerFunc adapts a function to WALCheckpointer.
type WALCheckpointerFunc func(ctx context.Context, st *store.Store) (WALCheckpointResult, error)

// CheckpointWAL implements WALCheckpointer.
func (f WALCheckpointerFunc) CheckpointWAL(ctx context.Context, st *store.Store) (WALCheckpointResult, error) {
	if f == nil {
		return WALCheckpointResult{}, nil
	}
	return f(ctx, st)
}

// CheckpointWAL drains the store writer queue via Ping and executes `PRAGMA wal_checkpoint(TRUNCATE)`
// on a standalone non-transactional SQLite connection to st.Path().
func CheckpointWAL(ctx context.Context, st *store.Store) (WALCheckpointResult, error) {
	if st == nil {
		return WALCheckpointResult{}, errors.New("recovery: store is required for WAL checkpoint")
	}
	// First flush every write already queued on the single writer goroutine.
	if err := st.Ping(ctx); err != nil {
		return WALCheckpointResult{}, fmt.Errorf("recovery: flush store writer before WAL checkpoint: %w", err)
	}
	dbPath := strings.TrimSpace(st.Path())
	if dbPath == "" {
		return WALCheckpointResult{}, errors.New("recovery: store path is empty")
	}
	// Open a short-lived non-transactional connection (PRAGMA wal_checkpoint cannot run inside a SQL tx).
	q := url.Values{"mode": {"rwc"}, "_busy_timeout": {"5000"}}
	dsn := (&url.URL{
		Scheme:   "file",
		Opaque:   (&url.URL{Path: dbPath}).EscapedPath(),
		RawQuery: q.Encode(),
	}).String()
	db := sql.OpenDB(walCheckpointConnector{drv: &sqlite3.SQLiteDriver{}, dsn: dsn})
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)

	var res WALCheckpointResult
	if err := db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&res.Busy, &res.LogFrames, &res.Checkpointed); err != nil {
		return res, fmt.Errorf("recovery: PRAGMA wal_checkpoint(TRUNCATE): %w", err)
	}
	return res, nil
}

type walCheckpointConnector struct {
	drv *sqlite3.SQLiteDriver
	dsn string
}

func (c walCheckpointConnector) Connect(context.Context) (driver.Conn, error) {
	return c.drv.Open(c.dsn)
}

func (c walCheckpointConnector) Driver() driver.Driver {
	return c.drv
}
