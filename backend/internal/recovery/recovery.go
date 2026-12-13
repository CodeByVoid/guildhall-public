package recovery

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/locks"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// ReasonHubRecovering is the canonical wire reason (contracts/errors.md: failed_precondition/hub_recovering).
const ReasonHubRecovering = "hub_recovering"

// ErrHubRecovering is returned by callers guarding listeners while start-up recovery is running.
var ErrHubRecovering = errors.New(ReasonHubRecovering)

// Master Plan 11.4 start-up recovery step numbers (1..9).
const (
	StepSQLiteIntegrity       = 1 // PRAGMA quick_check, WAL mode, and audit tail hash-chain check
	StepExpireBootLocks       = 2 // Expire all locks from previous boot IDs
	StepInterruptTurns        = 3 // Starting/Running/Steering turns -> Interrupted; kill stale executors
	StepBuildJobs             = 4 // Preparing/Running build jobs (30 s reconnect window), signer cleanup, window restore
	StepOutboxUncertain       = 5 // Executing side_effects -> Uncertain (never re-executed)
	StepHoldInterruptedQueues = 6 // Hold queues of interrupted threads, build Interrupted banners, refresh cards
	StepMissedSchedules       = 7 // Mark missed scheduled jobs (never run late)
	StepAuditAndAlert         = 8 // Post hub.recovered audit row + watchdog_restart / hub_recovered alert
	StepAcceptConnections     = 9 // Recovery complete; HTTP/WS listeners may open
)

// ProcessTerminator terminates lingering executor processes from a previous boot ID (Master Plan 11.4 step 3).
type ProcessTerminator interface {
	// Terminate stops pid from prevBootID if it is still alive. It reports whether a live process
	// was found and terminated; already-exited processes return (false, nil).
	Terminate(ctx context.Context, pid int, prevBootID string) (terminated bool, err error)
}

// InterruptedTurn records one turn moved to Interrupted during step 3.
type InterruptedTurn struct {
	TurnID        string
	ThreadID      string
	PreviousState string
	PreviousBoot  string
	ExecutorPID   int
	PIDTerminated bool
}

// StepResult records one executed recovery step.
type StepResult struct {
	Number   int
	Name     string
	Duration time.Duration
}

// Report summarizes one complete start-up recovery run (Master Plan 11.4 steps 1..9).
type Report struct {
	BootID                 string
	IntegrityOK            bool
	WALMode                string
	AuditTailOK            bool
	AuditHeadSeq           int64
	AuditTailChecked       int64
	ExpiredLocks           int
	InterruptedTurns       []InterruptedTurn
	TerminatedPIDs         []int
	ReclaimedJobs          []string
	InterruptedJobs        int
	InterruptedJobIDs      []string
	OfflineNodeIDs         []string
	SignerCleanup          *SignerCleanupReport
	WindowRestored         bool
	UncertainSideEffects   int
	HeldInterruptedThreads int
	HeldQueuedMessages     int
	UnheldQueuedMessages   int
	InterruptedBanners     []InterruptedBanner
	RefreshedCards         int
	MissedSchedules        int
	AuditRecorded          bool
	AlertRaised            string
	Steps                  []StepResult
	StartedAt              time.Time
	FinishedAt             time.Time
}

// State is passed to every recovery step in order. Steps update Report with their counts.
type State struct {
	BootID     string
	Store      *store.Store
	Locks      *locks.Manager
	Terminator ProcessTerminator
	Now        func() time.Time
	Logger     *slog.Logger
	Config     Config
	Report     Report
}

// Step is one numbered step in the Master Plan 11.4 sequence.
type Step struct {
	Number int
	Name   string
	Run    func(ctx context.Context, st *State) error
}

// Config configures a Runner for complete 9-step start-up recovery (WP-023 + WP-111).
type Config struct {
	BootID     string
	Store      *store.Store
	Locks      *locks.Manager
	Terminator ProcessTerminator // default OSProcessTerminator
	Now        func() time.Time  // default time.Now
	Logger     *slog.Logger      // default slog.Default()

	// Step 1: Audit hash-chain tail check configuration.
	AuditTailWindow    int  // default DefaultAuditTailWindow (256)
	SkipAuditTailCheck bool // default false (always verify tail when audit rows exist)

	// Step 4a: V5/V6 build runner & build node reconnect window (default DefaultReconnectWindow = 30 s).
	ReconnectWindow       time.Duration
	ReconnectPollInterval time.Duration // default DefaultReconnectPollInterval (50 ms)
	ReconnectObserver     ReconnectObserver

	// Step 4b: `guild-signer cleanup --all-interrupted` port.
	SignerCleaner            SignerCleaner
	FailOnSignerCleanupError bool

	// Step 4c: Restore held exclusive window caps back to normal profile caps cleanly.
	WindowRestorer WindowRestorer

	// Step 5: Outbox recovery port (optional; direct SQLite transition runs if omitted and Step 5 is not overridden).
	Outbox OutboxRecoverer

	// Step 6: Optional Feishu status card refresher (Master Plan 11.3 "[DC] Card refresh exception").
	CardRefresher      CardRefresher
	DisableCardRefresh bool

	// Step 7: Missed schedule reconciler (optional; callers may also Register(sched.RecoveryStep())).
	Scheduler MissedScheduleReconciler

	// Step 8: Audit and alert sinks (NEVER writes directly to `alert` table).
	Audit            AuditSink
	Alerts           AlertRaiser
	RaiseOnCleanBoot bool // when true, also raises info `hub_recovered` on clean boots with zero crashed items

	// Step 9: OnReady is invoked inside step 9 immediately after Recovering transitions to false.
	// Callers typically open HTTP/WS listeners here or right after Run returns.
	OnReady func(ctx context.Context, report Report) error
}

type registeredStep struct {
	step    Step
	builtin bool
}

// Runner executes all nine Master Plan 11.4 start-up recovery steps in strict order (1 through 9).
type Runner struct {
	cfg Config

	mu         sync.Mutex
	steps      map[int]registeredStep
	recovering atomic.Bool
}

// NewRunner builds a Runner pre-populated with all nine Master Plan 11.4 steps (1..9).
// Built-in extension slots (steps 4–8) can each be replaced once via Register (preserving full
// compatibility with outbox.Engine.RecoveryStep() and scheduler.Scheduler.RecoveryStep()).
// Recovering() returns true until Run completes step 9 without error.
func NewRunner(cfg Config) (*Runner, error) {
	if cfg.Store == nil {
		return nil, errors.New("recovery: store is required")
	}
	if cfg.Locks == nil {
		return nil, errors.New("recovery: locks manager is required")
	}
	if cfg.BootID == "" {
		cfg.BootID = cfg.Locks.BootID()
	}
	if cfg.BootID != cfg.Locks.BootID() {
		return nil, fmt.Errorf("recovery: boot ID %q does not match locks manager boot ID %q", cfg.BootID, cfg.Locks.BootID())
	}
	if cfg.Terminator == nil {
		cfg.Terminator = NewOSProcessTerminator(2 * time.Second)
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.AuditTailWindow <= 0 {
		cfg.AuditTailWindow = DefaultAuditTailWindow
	}
	if cfg.ReconnectWindow <= 0 {
		cfg.ReconnectWindow = DefaultReconnectWindow
	}
	if cfg.ReconnectPollInterval <= 0 {
		cfg.ReconnectPollInterval = DefaultReconnectPollInterval
	}

	r := &Runner{
		cfg:   cfg,
		steps: make(map[int]registeredStep, StepAcceptConnections),
	}
	r.recovering.Store(true)

	// Steps 1–3 and 9 are core structural steps; steps 4–8 are built-in WP-111 implementations
	// marked builtin=true so external packages (e.g. outbox, scheduler) may override their slot
	// via Register while bare NewRunner runs the full 9-step recovery out of the box.
	r.steps[StepSQLiteIntegrity] = registeredStep{
		step: Step{Number: StepSQLiteIntegrity, Name: "sqlite_integrity", Run: stepSQLiteIntegrity},
	}
	r.steps[StepExpireBootLocks] = registeredStep{
		step: Step{Number: StepExpireBootLocks, Name: "expire_boot_locks", Run: stepExpireBootLocks},
	}
	r.steps[StepInterruptTurns] = registeredStep{
		step: Step{Number: StepInterruptTurns, Name: "interrupt_live_turns", Run: stepInterruptTurns},
	}
	r.steps[StepBuildJobs] = registeredStep{
		step:    Step{Number: StepBuildJobs, Name: "build_jobs_signer_window", Run: stepBuildJobsAndCleanup},
		builtin: true,
	}
	r.steps[StepOutboxUncertain] = registeredStep{
		step:    Step{Number: StepOutboxUncertain, Name: "outbox_uncertain", Run: stepOutboxUncertain},
		builtin: true,
	}
	r.steps[StepHoldInterruptedQueues] = registeredStep{
		step:    Step{Number: StepHoldInterruptedQueues, Name: "hold_interrupted_queues", Run: stepHoldInterruptedQueues},
		builtin: true,
	}
	r.steps[StepMissedSchedules] = registeredStep{
		step:    Step{Number: StepMissedSchedules, Name: "missed_schedules", Run: stepMissedSchedules},
		builtin: true,
	}
	r.steps[StepAuditAndAlert] = registeredStep{
		step:    Step{Number: StepAuditAndAlert, Name: "audit_and_alert", Run: stepAuditAndAlert},
		builtin: true,
	}
	r.steps[StepAcceptConnections] = registeredStep{
		step: Step{Number: StepAcceptConnections, Name: "accept_connections", Run: r.stepAcceptConnections},
	}
	return r, nil
}

// Recovering reports whether start-up recovery has not yet completed step 9.
// HTTP/WS middleware checks this to reject requests with failed_precondition/hub_recovering.
func (r *Runner) Recovering() bool {
	return r.recovering.Load()
}

// Register installs a custom recovery step at a Master Plan 11.4 extension slot (steps 4–8).
// Built-in default steps in slots 4–8 may be replaced once; attempting to replace a core step
// (1–3, 9) or register the same extension slot twice returns an error.
func (r *Runner) Register(step Step) error {
	if step.Number < StepSQLiteIntegrity || step.Number > StepAcceptConnections {
		return fmt.Errorf("recovery: step number %d outside 1..9", step.Number)
	}
	if step.Name == "" || step.Run == nil {
		return fmt.Errorf("recovery: step %d requires a non-empty Name and Run function", step.Number)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if existing, exists := r.steps[step.Number]; exists && !existing.builtin {
		return fmt.Errorf("recovery: step %d already registered (%s)", step.Number, existing.step.Name)
	}
	r.steps[step.Number] = registeredStep{step: step, builtin: false}
	return nil
}

// RegisteredSteps returns the step numbers currently registered in ascending order (always 1..9).
func (r *Runner) RegisteredSteps() []int {
	r.mu.Lock()
	defer r.mu.Unlock()
	nums := make([]int, 0, len(r.steps))
	for n := range r.steps {
		nums = append(nums, n)
	}
	sort.Ints(nums)
	return nums
}

// Run executes all nine steps in strict Master Plan 11.4 order (1..9).
// If any step fails, Recovering() remains true and the error is returned.
func (r *Runner) Run(ctx context.Context) (Report, error) {
	r.mu.Lock()
	nums := make([]int, 0, len(r.steps))
	for n := range r.steps {
		nums = append(nums, n)
	}
	sort.Ints(nums)
	ordered := make([]Step, 0, len(nums))
	for _, n := range nums {
		ordered = append(ordered, r.steps[n].step)
	}
	r.mu.Unlock()

	r.recovering.Store(true)
	started := r.cfg.Now()
	st := &State{
		BootID:     r.cfg.BootID,
		Store:      r.cfg.Store,
		Locks:      r.cfg.Locks,
		Terminator: r.cfg.Terminator,
		Now:        r.cfg.Now,
		Logger:     r.cfg.Logger,
		Config:     r.cfg,
		Report: Report{
			BootID:             r.cfg.BootID,
			ReclaimedJobs:      []string{},
			InterruptedJobIDs:  []string{},
			OfflineNodeIDs:     []string{},
			InterruptedBanners: []InterruptedBanner{},
			StartedAt:          started,
		},
	}

	r.cfg.Logger.Info("recovery starting", "boot_id", r.cfg.BootID, "steps", nums)
	for _, step := range ordered {
		if err := ctx.Err(); err != nil {
			return st.Report, fmt.Errorf("recovery: cancelled before step %d (%s): %w", step.Number, step.Name, err)
		}
		t0 := r.cfg.Now()
		if err := step.Run(ctx, st); err != nil {
			r.cfg.Logger.Error("recovery step failed", "step", step.Number, "name", step.Name, "err", err)
			return st.Report, fmt.Errorf("recovery: step %d (%s): %w", step.Number, step.Name, err)
		}
		dur := r.cfg.Now().Sub(t0)
		st.Report.Steps = append(st.Report.Steps, StepResult{
			Number:   step.Number,
			Name:     step.Name,
			Duration: dur,
		})
	}
	st.Report.FinishedAt = r.cfg.Now()
	r.cfg.Logger.Info("recovery complete",
		"boot_id", r.cfg.BootID,
		"expired_locks", st.Report.ExpiredLocks,
		"interrupted_turns", len(st.Report.InterruptedTurns),
		"terminated_pids", len(st.Report.TerminatedPIDs),
		"reclaimed_jobs", len(st.Report.ReclaimedJobs),
		"interrupted_jobs", st.Report.InterruptedJobs,
		"uncertain_side_effects", st.Report.UncertainSideEffects,
		"missed_schedules", st.Report.MissedSchedules,
		"window_restored", st.Report.WindowRestored,
	)
	return st.Report, nil
}

// Run is a convenience entry point that constructs a default Runner (steps 1..9) and executes it.
func Run(ctx context.Context, cfg Config) (Report, error) {
	r, err := NewRunner(cfg)
	if err != nil {
		return Report{}, err
	}
	return r.Run(ctx)
}

// ---------- Step 1: SQLite Integrity, WAL & Audit Tail Check ----------

func stepSQLiteIntegrity(ctx context.Context, st *State) error {
	var (
		quickCheck  string
		journalMode string
	)
	err := st.Store.Tx(ctx, func(w *store.Writer) error {
		if err := w.QueryRowContext(ctx, "PRAGMA quick_check").Scan(&quickCheck); err != nil {
			return fmt.Errorf("PRAGMA quick_check: %w", err)
		}
		if err := w.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journalMode); err != nil {
			return fmt.Errorf("PRAGMA journal_mode: %w", err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if quickCheck != "ok" {
		return fmt.Errorf("PRAGMA quick_check returned %q, want ok", quickCheck)
	}
	st.Report.IntegrityOK = true
	st.Report.WALMode = strings.ToLower(strings.TrimSpace(journalMode))
	if st.Report.WALMode != "wal" {
		return fmt.Errorf("PRAGMA journal_mode returned %q, want wal", journalMode)
	}

	if st.Config.SkipAuditTailCheck {
		st.Report.AuditTailOK = true
		return nil
	}

	var maxSeq int64
	if err := st.Store.Read(ctx, func(rd *store.Reader) error {
		return rd.QueryRowContext(ctx, "SELECT COALESCE(MAX(seq), 0) FROM audit").Scan(&maxSeq)
	}); err != nil {
		return fmt.Errorf("query audit head seq: %w", err)
	}
	st.Report.AuditHeadSeq = maxSeq
	if maxSeq == 0 {
		st.Report.AuditTailOK = true
		return nil
	}

	window := int64(st.Config.AuditTailWindow)
	if window <= 0 {
		window = DefaultAuditTailWindow
	}
	fromSeq := maxSeq - window + 1
	if fromSeq < 1 {
		fromSeq = 1
	}
	rep, err := audit.VerifyRange(ctx, st.Store, fromSeq, maxSeq, audit.VerifyOptions{})
	if err == nil && (!rep.OK || rep.Mismatch != nil) {
		if rep.Mismatch != nil {
			err = &audit.MismatchError{Mismatch: *rep.Mismatch}
		} else {
			err = errors.New("audit hash chain verification returned OK=false")
		}
	}
	if err != nil {
		if st.Config.Alerts != nil {
			_ = st.Config.Alerts.Raise(ctx, AlertOccurrence{
				Kind:       AlertKindAuditVerifyFailed,
				Severity:   AlertSeverityCritical,
				Source:     "recovery",
				SubjectRef: st.BootID,
				DedupeKey:  AlertKindAuditVerifyFailed + ":" + st.BootID,
				Detail: map[string]any{
					"boot_id":  st.BootID,
					"from_seq": fromSeq,
					"to_seq":   maxSeq,
					"error":    err.Error(),
				},
			})
		}
		return fmt.Errorf("audit tail verification [%d..%d]: %w", fromSeq, maxSeq, err)
	}
	st.Report.AuditTailOK = true
	st.Report.AuditTailChecked = rep.Checked
	return nil
}

// ---------- Step 2: Expire Previous-Boot Locks ----------

func stepExpireBootLocks(ctx context.Context, st *State) error {
	n, err := st.Locks.ExpireBootLocks(ctx)
	if err != nil {
		return err
	}
	st.Report.ExpiredLocks = n
	return nil
}

// ---------- Step 3: Orphan Executor Termination & Interrupt Live Turns ----------

type threadInterruptedEvent struct {
	ThreadID  string   `json:"thread_id"`
	TurnID    string   `json:"turn_id,omitempty"`
	Reason    string   `json:"reason,omitempty"`
	Confirmed []string `json:"confirmed"`
	Uncertain []string `json:"uncertain"`
}

func stepInterruptTurns(ctx context.Context, st *State) error {
	var live []InterruptedTurn
	err := st.Store.Read(ctx, func(rd *store.Reader) error {
		rows, err := rd.QueryContext(ctx, `
			SELECT id, thread_id, state, boot_id, executor_pid
			FROM turn
			WHERE state IN ('Starting', 'Running', 'Steering')
			ORDER BY started_at, id`)
		if err != nil {
			return fmt.Errorf("query live turns: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var (
				t      InterruptedTurn
				bootID sql.NullString
				pid    sql.NullInt64
			)
			if err := rows.Scan(&t.TurnID, &t.ThreadID, &t.PreviousState, &bootID, &pid); err != nil {
				return fmt.Errorf("scan live turn: %w", err)
			}
			t.PreviousBoot = bootID.String
			if pid.Valid {
				t.ExecutorPID = int(pid.Int64)
			}
			live = append(live, t)
		}
		return rows.Err()
	})
	if err != nil {
		return err
	}
	if len(live) == 0 {
		return nil
	}

	// Terminate lingering executor processes outside any SQLite transaction (Dev Plan §16.3).
	seenPIDs := make(map[int]bool)
	for i := range live {
		pid := live[i].ExecutorPID
		if pid <= 0 || live[i].PreviousBoot == st.BootID || seenPIDs[pid] {
			continue
		}
		seenPIDs[pid] = true
		killed, err := st.Terminator.Terminate(ctx, pid, live[i].PreviousBoot)
		if err != nil {
			return fmt.Errorf("terminate stale executor pid %d (turn %s, boot %s): %w",
				pid, live[i].TurnID, live[i].PreviousBoot, err)
		}
		if killed {
			live[i].PIDTerminated = true
			st.Report.TerminatedPIDs = append(st.Report.TerminatedPIDs, pid)
		}
	}

	nowMs := st.Now().UTC().UnixMilli()
	err = st.Store.Tx(ctx, func(w *store.Writer) error {
		for _, t := range live {
			if _, err := w.ExecContext(ctx, `
				UPDATE turn
				SET state = 'Interrupted', ended_at = ?, end_reason = ?
				WHERE id = ? AND state IN ('Starting', 'Running', 'Steering')`,
				nowMs, EndReasonHubRestarted, t.TurnID); err != nil {
				return fmt.Errorf("mark turn %s interrupted: %w", t.TurnID, err)
			}
			if _, err := w.ExecContext(ctx, `
				UPDATE thread SET status = 'Interrupted', updated_at = ?
				WHERE id = ?`,
				nowMs, t.ThreadID); err != nil {
				return fmt.Errorf("mark thread %s interrupted: %w", t.ThreadID, err)
			}
			// Build deterministic Confirmed vs Uncertain lists (treating Executing as Uncertain
			// since Step 5 moves every Executing row to Uncertain before listeners open).
			banner, err := queryInterruptedBanner(ctx, w, t.ThreadID, t.TurnID, true)
			if err != nil {
				return err
			}
			payload, err := json.Marshal(threadInterruptedEvent{
				ThreadID:  t.ThreadID,
				TurnID:    t.TurnID,
				Reason:    EndReasonHubRestarted,
				Confirmed: banner.ConfirmedIDs,
				Uncertain: banner.UncertainIDs,
			})
			if err != nil {
				return fmt.Errorf("marshal thread.interrupted for %s: %w", t.ThreadID, err)
			}
			if _, err := w.AppendEvent(ctx, "thread:"+t.ThreadID, "thread.interrupted", payload); err != nil {
				return fmt.Errorf("append thread.interrupted for %s: %w", t.ThreadID, err)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	st.Report.InterruptedTurns = live
	return nil
}

// ---------- Step 4: Build Jobs (30 s Reconnect Window), Signer Cleanup & Window Restore ----------

type liveBuildJob struct {
	ID           string
	Kind         string
	State        string
	Route        string
	NodeID       string
	NeedsSigning bool
	LogBlob      string
}

func (j liveBuildJob) isNonReclaimableSigningOrUpload() bool {
	if j.NeedsSigning {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(j.Kind)) {
	case "upload", "signing_maintenance":
		return true
	default:
		return false
	}
}

type buildJobEndedEvent struct {
	JobID     string `json:"job_id"`
	State     string `json:"state"`
	EndReason string `json:"end_reason"`
	Summary   string `json:"summary"`
	LogBlob   string `json:"log_blob,omitempty"`
}

func stepBuildJobsAndCleanup(ctx context.Context, st *State) error {
	// 4a. Recover Preparing/Running build jobs with the V5/V6 30 s reconnect window.
	if err := recoverBuildJobs(ctx, st); err != nil {
		return err
	}
	// 4b. Run `guild-signer cleanup --all-interrupted` and reconcile signing_session rows.
	if err := recoverSignerSessions(ctx, st); err != nil {
		return err
	}
	// 4c. Restore held exclusive window state back to normal profile caps cleanly.
	if st.Config.WindowRestorer != nil {
		if err := st.Config.WindowRestorer.RestoreNormalCaps(ctx); err != nil {
			return fmt.Errorf("restore exclusive window normal caps: %w", err)
		}
		st.Report.WindowRestored = true
	}
	return nil
}

func recoverBuildJobs(ctx context.Context, st *State) error {
	var (
		liveJobs    []liveBuildJob
		onlineNodes []string
	)
	err := st.Store.Read(ctx, func(rd *store.Reader) error {
		rows, err := rd.QueryContext(ctx, `
			SELECT id, kind, state, COALESCE(route, ''), COALESCE(node_id, ''),
			       COALESCE(needs_signing, 0), COALESCE(log_blob, '')
			FROM build_job
			WHERE state IN ('Preparing', 'Running')
			ORDER BY enqueued_at ASC, id ASC`)
		if err != nil {
			return fmt.Errorf("query live build jobs: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var (
				j  liveBuildJob
				ns int
			)
			if err := rows.Scan(&j.ID, &j.Kind, &j.State, &j.Route, &j.NodeID, &ns, &j.LogBlob); err != nil {
				return fmt.Errorf("scan live build job: %w", err)
			}
			j.NeedsSigning = ns != 0
			liveJobs = append(liveJobs, j)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate live build jobs: %w", err)
		}
		_ = rows.Close()

		nrows, err := rd.QueryContext(ctx, `
			SELECT id FROM build_nodes
			WHERE state = 'online'
			ORDER BY id ASC`)
		if err != nil {
			return fmt.Errorf("query previously-online build nodes: %w", err)
		}
		defer func() { _ = nrows.Close() }()
		for nrows.Next() {
			var nid string
			if err := nrows.Scan(&nid); err != nil {
				return fmt.Errorf("scan build node: %w", err)
			}
			onlineNodes = append(onlineNodes, nid)
		}
		return nrows.Err()
	})
	if err != nil {
		return err
	}

	reclaimable := make(map[string]liveBuildJob)
	for _, j := range liveJobs {
		if !j.isNonReclaimableSigningOrUpload() {
			reclaimable[j.ID] = j
		}
	}

	var recState ReconnectState
	if st.Config.ReconnectObserver != nil && (len(reclaimable) > 0 || len(onlineNodes) > 0) {
		var rerr error
		recState, rerr = waitForReconnectWindow(ctx, st, reclaimable, onlineNodes)
		if rerr != nil {
			return rerr
		}
	}

	reclaimedSet := make(map[string]bool)
	var unclaimed []liveBuildJob
	for _, j := range liveJobs {
		if !j.isNonReclaimableSigningOrUpload() && isJobReclaimed(j, recState) {
			reclaimedSet[j.ID] = true
			st.Report.ReclaimedJobs = append(st.Report.ReclaimedJobs, j.ID)
			continue
		}
		unclaimed = append(unclaimed, j)
	}
	sort.Strings(st.Report.ReclaimedJobs)

	var offlineNodes []string
	for _, nid := range onlineNodes {
		if !recState.ReconnectedNodes[nid] {
			offlineNodes = append(offlineNodes, nid)
		}
	}
	sort.Strings(offlineNodes)

	if len(unclaimed) == 0 && len(offlineNodes) == 0 {
		return nil
	}

	nowMs := st.Now().UTC().UnixMilli()
	err = st.Store.Tx(ctx, func(w *store.Writer) error {
		for _, j := range unclaimed {
			summary := "hub restarted while build was running"
			if j.isNonReclaimableSigningOrUpload() {
				summary = "hub restarted; signing/upload job interrupted and will not re-run automatically"
			}
			if _, err := w.ExecContext(ctx, `
				UPDATE build_job
				SET state = 'Interrupted',
				    ended_at = ?,
				    end_reason = ?,
				    summary = CASE WHEN summary IS NULL OR summary = '' THEN ? ELSE summary END
				WHERE id = ? AND state IN ('Preparing', 'Running')`,
				nowMs, EndReasonHubRestarted, summary, j.ID); err != nil {
				return fmt.Errorf("mark build job %s interrupted: %w", j.ID, err)
			}
			payload, err := json.Marshal(buildJobEndedEvent{
				JobID:     j.ID,
				State:     "Interrupted",
				EndReason: EndReasonHubRestarted,
				Summary:   summary,
				LogBlob:   j.LogBlob,
			})
			if err != nil {
				return fmt.Errorf("marshal build.job.ended for %s: %w", j.ID, err)
			}
			if _, err := w.AppendEvent(ctx, "job:"+j.ID, "build.job.ended", payload); err != nil {
				return fmt.Errorf("append job build.job.ended for %s: %w", j.ID, err)
			}
			if _, err := w.AppendEvent(ctx, "buildq", "build.job.ended", payload); err != nil {
				return fmt.Errorf("append buildq build.job.ended for %s: %w", j.ID, err)
			}
		}

		for _, nid := range offlineNodes {
			if _, err := w.ExecContext(ctx, `
				UPDATE build_nodes
				SET state = 'offline', version_row = version_row + 1
				WHERE id = ? AND state = 'online'`, nid); err != nil {
				return fmt.Errorf("mark build node %s offline: %w", nid, err)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}

	st.Report.InterruptedJobs = len(unclaimed)
	for _, j := range unclaimed {
		st.Report.InterruptedJobIDs = append(st.Report.InterruptedJobIDs, j.ID)
	}
	sort.Strings(st.Report.InterruptedJobIDs)
	st.Report.OfflineNodeIDs = offlineNodes
	return nil
}

func isJobReclaimed(j liveBuildJob, state ReconnectState) bool {
	owner, ok := state.ReclaimedJobs[j.ID]
	if !ok || owner == "" {
		return false
	}
	if j.NodeID != "" {
		return owner == "node:"+j.NodeID
	}
	return owner == "hub" || strings.HasPrefix(owner, "hub:")
}

func allReclaimedAndReconnected(reclaimable map[string]liveBuildJob, onlineNodes []string, state ReconnectState) bool {
	for _, j := range reclaimable {
		if !isJobReclaimed(j, state) {
			return false
		}
	}
	for _, nid := range onlineNodes {
		if !state.ReconnectedNodes[nid] {
			return false
		}
	}
	return true
}

func waitForReconnectWindow(
	ctx context.Context,
	st *State,
	reclaimable map[string]liveBuildJob,
	onlineNodes []string,
) (ReconnectState, error) {
	obs := st.Config.ReconnectObserver
	snap, err := obs.Snapshot(ctx)
	if err != nil {
		return ReconnectState{}, fmt.Errorf("reconnect observer snapshot: %w", err)
	}
	if allReclaimedAndReconnected(reclaimable, onlineNodes, snap) {
		return snap, nil
	}

	window := st.Config.ReconnectWindow
	if window <= 0 {
		return snap, nil
	}
	timer := time.NewTimer(window)
	defer timer.Stop()

	updates := obs.Updates()
	var poll *time.Ticker
	var pollC <-chan time.Time
	if updates == nil {
		poll = time.NewTicker(st.Config.ReconnectPollInterval)
		defer poll.Stop()
		pollC = poll.C
	}

	for {
		select {
		case <-ctx.Done():
			return snap, ctx.Err()
		case <-timer.C:
			finalSnap, err := obs.Snapshot(ctx)
			if err != nil {
				return snap, fmt.Errorf("reconnect observer final snapshot: %w", err)
			}
			return finalSnap, nil
		case <-updates:
			cur, err := obs.Snapshot(ctx)
			if err != nil {
				return snap, fmt.Errorf("reconnect observer snapshot: %w", err)
			}
			snap = cur
			if allReclaimedAndReconnected(reclaimable, onlineNodes, snap) {
				return snap, nil
			}
		case <-pollC:
			cur, err := obs.Snapshot(ctx)
			if err != nil {
				return snap, fmt.Errorf("reconnect observer snapshot: %w", err)
			}
			snap = cur
			if allReclaimedAndReconnected(reclaimable, onlineNodes, snap) {
				return snap, nil
			}
		}
	}
}

func recoverSignerSessions(ctx context.Context, st *State) error {
	var openSessions []string
	if err := st.Store.Read(ctx, func(rd *store.Reader) error {
		rows, err := rd.QueryContext(ctx, `
			SELECT job_id FROM signing_session
			WHERE state IN ('open', 'ready')
			ORDER BY opened_at ASC, job_id ASC`)
		if err != nil {
			return fmt.Errorf("query open signing sessions: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var jid string
			if err := rows.Scan(&jid); err != nil {
				return fmt.Errorf("scan signing session: %w", err)
			}
			openSessions = append(openSessions, jid)
		}
		return rows.Err()
	}); err != nil {
		return err
	}

	if st.Config.SignerCleaner == nil {
		if len(openSessions) == 0 {
			return nil
		}
		nowMs := st.Now().UTC().UnixMilli()
		if err := st.Store.Tx(ctx, func(w *store.Writer) error {
			for _, jid := range openSessions {
				if _, err := w.ExecContext(ctx, `
					UPDATE signing_session SET state = 'cleanup_incomplete', closed_at = ?
					WHERE job_id = ? AND state IN ('open', 'ready')`, nowMs, jid); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
		if st.Config.Alerts != nil {
			_ = st.Config.Alerts.Raise(ctx, AlertOccurrence{
				Kind:       AlertKindSigningCleanupFailed,
				Severity:   AlertSeverityCritical,
				Source:     "signer",
				SubjectRef: st.BootID,
				DedupeKey:  AlertKindSigningCleanupFailed + ":" + st.BootID,
				Detail: map[string]any{
					"open_sessions": len(openSessions),
					"reason":        "signer cleaner not configured",
				},
			})
		}
		return nil
	}

	rep, cleanErr := st.Config.SignerCleaner.CleanupAllInterrupted(ctx)
	rep.Invoked = true
	if rep.CleanedJobs == nil {
		rep.CleanedJobs = []string{}
	}
	if rep.OrphanRAMDisks == nil {
		rep.OrphanRAMDisks = []string{}
	}
	st.Report.SignerCleanup = &rep

	cleanFailed := cleanErr != nil || rep.IncompleteCount > 0 || len(rep.Errors) > 0
	targetState := "cleaned"
	if cleanFailed {
		targetState = "cleanup_incomplete"
	}

	if len(openSessions) > 0 {
		nowMs := st.Now().UTC().UnixMilli()
		if err := st.Store.Tx(ctx, func(w *store.Writer) error {
			for _, jid := range openSessions {
				if _, err := w.ExecContext(ctx, `
					UPDATE signing_session SET state = ?, closed_at = ?
					WHERE job_id = ? AND state IN ('open', 'ready')`, targetState, nowMs, jid); err != nil {
					return fmt.Errorf("reconcile signing_session %s: %w", jid, err)
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}

	if cleanFailed {
		if st.Config.Alerts != nil {
			detail := map[string]any{
				"boot_id":          st.BootID,
				"incomplete_count": rep.IncompleteCount,
				"errors":           strings.Join(rep.Errors, "; "),
			}
			if cleanErr != nil {
				detail["error"] = cleanErr.Error()
			}
			_ = st.Config.Alerts.Raise(ctx, AlertOccurrence{
				Kind:       AlertKindSigningCleanupFailed,
				Severity:   AlertSeverityCritical,
				Source:     "signer",
				SubjectRef: st.BootID,
				DedupeKey:  AlertKindSigningCleanupFailed + ":" + st.BootID,
				Detail:     detail,
			})
		}
		if st.Config.FailOnSignerCleanupError {
			if cleanErr != nil {
				return fmt.Errorf("signer cleanup --all-interrupted: %w", cleanErr)
			}
			return fmt.Errorf("signer cleanup --all-interrupted incomplete (%d errors)", rep.IncompleteCount)
		}
	}
	return nil
}

// ---------- Step 5: Outbox Executing -> Uncertain (NEVER auto-replayed!) ----------

type sideEffectUncertainEvent struct {
	SideEffectID string `json:"side_effect_id"`
	ThreadID     string `json:"thread_id,omitempty"`
	Kind         string `json:"kind"`
	Target       string `json:"target"`
	State        string `json:"state"`
	Reason       string `json:"reason"`
}

func stepOutboxUncertain(ctx context.Context, st *State) error {
	if st.Config.Outbox != nil {
		n, err := st.Config.Outbox.RecoverExecutingCount(ctx)
		if err != nil {
			return err
		}
		st.Report.UncertainSideEffects = n
		return nil
	}
	n, err := transitionExecutingOutboxToUncertain(ctx, st.Store, st.Now().UTC(), "hub restarted while executing")
	if err != nil {
		return err
	}
	st.Report.UncertainSideEffects = n
	return nil
}

func transitionExecutingOutboxToUncertain(ctx context.Context, st *store.Store, now time.Time, reason string) (int, error) {
	type execRow struct {
		ID       string
		ThreadID string
		Kind     string
		Target   string
		Result   string
	}
	var transitioned int
	nowMs := now.UTC().UnixMilli()
	err := st.Tx(ctx, func(w *store.Writer) error {
		rows, err := w.QueryContext(ctx, `
			SELECT id, COALESCE(thread_id, ''), kind, target, COALESCE(result, '')
			FROM side_effect
			WHERE state = 'Executing'
			ORDER BY COALESCE(created_at, 0) ASC, id ASC`)
		if err != nil {
			return fmt.Errorf("query executing side_effects: %w", err)
		}
		defer func() { _ = rows.Close() }()

		var inFlight []execRow
		for rows.Next() {
			var r execRow
			if err := rows.Scan(&r.ID, &r.ThreadID, &r.Kind, &r.Target, &r.Result); err != nil {
				return fmt.Errorf("scan executing side_effect: %w", err)
			}
			inFlight = append(inFlight, r)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate executing side_effects: %w", err)
		}
		_ = rows.Close()

		for _, r := range inFlight {
			resultText := r.Result
			if resultText == "" {
				resultText = reason
			}
			if _, err := w.ExecContext(ctx, `
				UPDATE side_effect
				SET state = 'Uncertain', result = ?, updated_at = ?
				WHERE id = ? AND state = 'Executing'`,
				resultText, nowMs, r.ID); err != nil {
				return fmt.Errorf("mark side_effect %s uncertain: %w", r.ID, err)
			}
			if r.ThreadID != "" {
				payload, err := json.Marshal(sideEffectUncertainEvent{
					SideEffectID: r.ID,
					ThreadID:     r.ThreadID,
					Kind:         r.Kind,
					Target:       r.Target,
					State:        "Uncertain",
					Reason:       reason,
				})
				if err != nil {
					return fmt.Errorf("marshal side_effect.uncertain for %s: %w", r.ID, err)
				}
				if _, err := w.AppendEvent(ctx, "thread:"+r.ThreadID, "side_effect.uncertain", payload); err != nil {
					return fmt.Errorf("append side_effect.uncertain for %s: %w", r.ID, err)
				}
			}
			transitioned++
		}
		return nil
	})
	return transitioned, err
}

// ---------- Step 6: Hold Interrupted Queues & Build Deterministic Interrupted Banners ----------

func stepHoldInterruptedQueues(ctx context.Context, st *State) error {
	// Ensure every thread with an Interrupted latest turn has status = 'Interrupted' so relay
	// and turns.Scheduler strictly hold its queued messages until Continue or Restart.
	banners, err := BuildAllInterruptedBanners(ctx, st.Store)
	if err != nil {
		return err
	}
	st.Report.InterruptedBanners = banners
	st.Report.HeldInterruptedThreads = len(banners)

	var heldMsgs int
	for _, b := range banners {
		heldMsgs += b.HeldQueuedMessages
	}
	st.Report.HeldQueuedMessages = heldMsgs

	// Count queued messages on non-interrupted threads (left untouched to start normally).
	var unheldMsgs int
	if err := st.Store.Read(ctx, func(rd *store.Reader) error {
		return rd.QueryRowContext(ctx, `
			SELECT COUNT(*)
			FROM message m
			JOIN thread t ON t.id = m.thread_id
			WHERE LOWER(m.state) = 'queued'
			  AND LOWER(t.status) NOT IN ('interrupted', 'archived')`).Scan(&unheldMsgs)
	}); err != nil {
		return fmt.Errorf("count unheld queued messages: %w", err)
	}
	st.Report.UnheldQueuedMessages = unheldMsgs

	// Master Plan 11.3 "[DC] Card refresh exception": refresh Feishu status cards for newly
	// interrupted turns without sending any new message. Non-fatal if Feishu is unreachable.
	if st.Config.CardRefresher != nil && !st.Config.DisableCardRefresh {
		now := st.Now().UTC()
		for _, t := range st.Report.InterruptedTurns {
			if err := st.Config.CardRefresher.RefreshInterruptedCard(ctx, t.ThreadID, t.TurnID, now); err != nil {
				st.Logger.Warn("recovery: card refresh failed (non-fatal)",
					"thread_id", t.ThreadID, "turn_id", t.TurnID, "err", err)
				continue
			}
			st.Report.RefreshedCards++
		}
	}
	return nil
}

// ---------- Step 7: Missed Scheduled Jobs Reconciliation ----------

func stepMissedSchedules(ctx context.Context, st *State) error {
	if st.Config.Scheduler != nil {
		n, err := st.Config.Scheduler.SweepMissedCount(ctx)
		if err != nil {
			return err
		}
		st.Report.MissedSchedules = n
		return nil
	}
	// Read-only count of any missed schedule runs recorded in SQLite (never execute late).
	var missed int
	if err := st.Store.Read(ctx, func(rd *store.Reader) error {
		return rd.QueryRowContext(ctx, `SELECT COUNT(*) FROM schedule_run WHERE state = 'missed'`).Scan(&missed)
	}); err != nil {
		return fmt.Errorf("count missed schedules: %w", err)
	}
	st.Report.MissedSchedules = missed
	return nil
}

// ---------- Step 8: Hash-Chained Recovery Audit Record & Alert ----------

func stepAuditAndAlert(ctx context.Context, st *State) error {
	signerCleaned := 0
	signerIncomplete := 0
	if st.Report.SignerCleanup != nil {
		signerCleaned = len(st.Report.SignerCleanup.CleanedJobs)
		signerIncomplete = st.Report.SignerCleanup.IncompleteCount
	}

	details := map[string]any{
		"boot_id":                  st.BootID,
		"integrity_ok":             st.Report.IntegrityOK,
		"audit_tail_ok":            st.Report.AuditTailOK,
		"expired_locks":            st.Report.ExpiredLocks,
		"interrupted_turns":        len(st.Report.InterruptedTurns),
		"terminated_pids":          len(st.Report.TerminatedPIDs),
		"reclaimed_jobs":           len(st.Report.ReclaimedJobs),
		"interrupted_jobs":         st.Report.InterruptedJobs,
		"uncertain_side_effects":   st.Report.UncertainSideEffects,
		"held_interrupted_threads": st.Report.HeldInterruptedThreads,
		"held_queued_messages":     st.Report.HeldQueuedMessages,
		"unheld_queued_messages":   st.Report.UnheldQueuedMessages,
		"missed_schedules":         st.Report.MissedSchedules,
		"signer_cleaned_jobs":      signerCleaned,
		"signer_incomplete_count":  signerIncomplete,
		"window_restored":          st.Report.WindowRestored,
	}

	if st.Config.Audit != nil {
		if err := st.Config.Audit.Record(ctx, AuditEvent{
			Actor:   "system",
			Action:  AuditActionHubRecovered,
			Target:  st.BootID,
			Details: details,
		}); err != nil {
			return fmt.Errorf("record hub.recovered audit entry: %w", err)
		}
		st.Report.AuditRecorded = true
	}

	if st.Config.Alerts != nil {
		hadCrashedState := len(st.Report.InterruptedTurns) > 0 ||
			st.Report.InterruptedJobs > 0 ||
			st.Report.UncertainSideEffects > 0 ||
			st.Report.ExpiredLocks > 0 ||
			signerCleaned > 0 ||
			signerIncomplete > 0

		switch {
		case hadCrashedState:
			if err := st.Config.Alerts.Raise(ctx, AlertOccurrence{
				Kind:       AlertKindWatchdogRestart,
				Severity:   AlertSeverityWarning,
				Source:     "recovery",
				SubjectRef: st.BootID,
				DedupeKey:  AlertKindWatchdogRestart + ":" + st.BootID,
				Detail:     details,
			}); err != nil {
				return fmt.Errorf("raise watchdog_restart alert: %w", err)
			}
			st.Report.AlertRaised = AlertKindWatchdogRestart
		case st.Config.RaiseOnCleanBoot:
			if err := st.Config.Alerts.Raise(ctx, AlertOccurrence{
				Kind:       AlertKindHubRecovered,
				Severity:   AlertSeverityInfo,
				Source:     "recovery",
				SubjectRef: st.BootID,
				DedupeKey:  AlertKindHubRecovered + ":" + st.BootID,
				Detail:     details,
			}); err != nil {
				return fmt.Errorf("raise hub_recovered alert: %w", err)
			}
			st.Report.AlertRaised = AlertKindHubRecovered
		}
	}
	return nil
}

// ---------- Step 9: Mark Hub Ready & Open Listeners ----------

func (r *Runner) stepAcceptConnections(ctx context.Context, st *State) error {
	r.recovering.Store(false)
	if r.cfg.OnReady != nil {
		if err := r.cfg.OnReady(ctx, st.Report); err != nil {
			r.recovering.Store(true)
			return fmt.Errorf("on ready: %w", err)
		}
	}
	return nil
}
