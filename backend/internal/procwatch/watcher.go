package procwatch

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
)

// KillRecord records one heavy build tool intervention performed by Watcher.
type KillRecord struct {
	Tool        string
	PID         int
	PGID        int
	KilledPIDs  []int
	ExecutorID  string
	ExecutorPID int
	ThreadID    string
	TurnID      string
	KillCount   int
	TurnStopped bool
	Command     string
	At          time.Time
}

// SigningExposure records an unauthorized opener detected on a signing RAM disk (Master Plan C14).
type SigningExposure struct {
	JobID      string
	MountPath  string
	SignerPGID int
	Openers    []SigningOpener
	At         time.Time
}

// ScanResult summarizes one process-tree scan pass.
type ScanResult struct {
	ProcessesScanned int
	Kills            []KillRecord
	XcodeOpenWarning bool
	Duration         time.Duration
}

// WatcherOptions configures a procwatch Watcher (Master Plan 12.2, Part 20 C14).
type WatcherOptions struct {
	Caps                limits.Caps
	Executors           ExecutorSource       // active executor root PIDs (*LifecycleManager satisfies directly)
	Lifecycle           *LifecycleManager    // optional: updates live RSS on tracked executors
	BuilddPIDs          func() []int         // optional: explicit guild-buildd PIDs (in addition to name detection)
	ShimsDir            string               // $GH/shims dir whose binaries are exempt as guild-shim
	InlineAllow         []string             // lead build.yml inline_allow exemptions
	Scanner             ProcessScanner       // default SystemProcessScanner(-1)
	Killer              ProcessKiller        // default SystemProcessKiller()
	SigningScanner      SigningOpenerScanner // default SystemSigningOpenerScanner()
	SigningAbort        SigningAbortHandler
	Notifier            ThreadNotifier
	TurnStopper         TurnStopper
	LeadNotifier        LeadNotifier
	Audit               AuditSink
	Alerts              AlertSink
	Metrics             Metrics
	ScanInterval        time.Duration // default 5 s (Master Plan C14)
	SigningScanInterval time.Duration // default 2 s (Master Plan C14)
	KillGrace           time.Duration // default 5 s (Master Plan C14)
	StopTurnAfterKills  int           // default 3 (Master Plan C14)
	Now                 func() time.Time
	Logger              *slog.Logger
}

type signingWatch struct {
	jobID      string
	mountPath  string
	signerPGID int
	aborted    bool
}

// Watcher scans active executor process trees every 5 s (Master Plan 12.2, Part 20 C14),
// kills heavy build tools spawned outside guild-buildd / guild-shim, posts thread notices,
// audits and counts kills per turn (stopping the turn on the 3rd kill with `queue_bypass`),
// monitors signing RAM disks every 2 s, and tracks lean Xcode.app / ACP footprint warnings.
type Watcher struct {
	caps                limits.Caps
	executors           ExecutorSource
	lifecycle           *LifecycleManager
	builddPIDs          func() []int
	shimsDir            string
	inlineAllow         []string
	scanner             ProcessScanner
	killer              ProcessKiller
	signingScanner      SigningOpenerScanner
	signingAbort        SigningAbortHandler
	notifier            ThreadNotifier
	turnStopper         TurnStopper
	leadNotifier        LeadNotifier
	audit               AuditSink
	alerts              AlertSink
	metrics             Metrics
	scanInterval        time.Duration
	signingScanInterval time.Duration
	killGrace           time.Duration
	stopTurnAfterKills  int
	now                 func() time.Time
	log                 *slog.Logger

	mu                 sync.Mutex
	killsByTurn        map[string]int
	stoppedTurns       map[string]bool
	recentlyKilledPIDs map[int]time.Time
	signingWatches     map[string]*signingWatch
	acpOverBudgetSince map[string]time.Time
	acpOverWarned      map[string]bool
	xcodeOpenWarning   bool
}

// NewWatcher constructs a procwatch Watcher with safe defaults matching Master Plan C14.
func NewWatcher(opts WatcherOptions) *Watcher {
	scanner := opts.Scanner
	if scanner == nil {
		scanner = SystemProcessScanner(-1)
	}
	killer := opts.Killer
	if killer == nil {
		killer = SystemProcessKiller()
	}
	sigScanner := opts.SigningScanner
	if sigScanner == nil {
		sigScanner = SystemSigningOpenerScanner()
	}
	scanInterval := opts.ScanInterval
	if scanInterval <= 0 {
		scanInterval = DefaultScanInterval
	}
	sigInterval := opts.SigningScanInterval
	if sigInterval <= 0 {
		sigInterval = DefaultSigningScanInterval
	}
	killGrace := opts.KillGrace
	if killGrace <= 0 {
		killGrace = DefaultKillGrace
	}
	stopAfter := opts.StopTurnAfterKills
	if stopAfter <= 0 {
		stopAfter = DefaultStopTurnAfterKills
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	aud := opts.Audit
	if aud == nil {
		aud = nopAuditSink{}
	}
	met := opts.Metrics
	if met == nil {
		met = NopMetrics{}
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	execSrc := opts.Executors
	if execSrc == nil && opts.Lifecycle != nil {
		execSrc = opts.Lifecycle
	}
	return &Watcher{
		caps:                opts.Caps,
		executors:           execSrc,
		lifecycle:           opts.Lifecycle,
		builddPIDs:          opts.BuilddPIDs,
		shimsDir:            strings.TrimSpace(opts.ShimsDir),
		inlineAllow:         append([]string(nil), opts.InlineAllow...),
		scanner:             scanner,
		killer:              killer,
		signingScanner:      sigScanner,
		signingAbort:        opts.SigningAbort,
		notifier:            opts.Notifier,
		turnStopper:         opts.TurnStopper,
		leadNotifier:        opts.LeadNotifier,
		audit:               aud,
		alerts:              opts.Alerts,
		metrics:             met,
		scanInterval:        scanInterval,
		signingScanInterval: sigInterval,
		killGrace:           killGrace,
		stopTurnAfterKills:  stopAfter,
		now:                 nowFn,
		log:                 logger,
		killsByTurn:         make(map[string]int),
		stoppedTurns:        make(map[string]bool),
		recentlyKilledPIDs:  make(map[int]time.Time),
		signingWatches:      make(map[string]*signingWatch),
		acpOverBudgetSince:  make(map[string]time.Time),
		acpOverWarned:       make(map[string]bool),
	}
}

// Run executes ScanOnce every ScanInterval (5 s) and ScanSigningVolumes every SigningScanInterval
// (2 s, when any signing RAM disk watch is active) until ctx is cancelled.
func (w *Watcher) Run(ctx context.Context) {
	if _, err := w.ScanOnce(ctx); err != nil && ctx.Err() == nil {
		w.log.Warn("procwatch: initial scan failed", "err", err)
	}
	scanTicker := time.NewTicker(w.scanInterval)
	defer scanTicker.Stop()

	sigTicker := time.NewTicker(w.signingScanInterval)
	defer sigTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-scanTicker.C:
			if _, err := w.ScanOnce(ctx); err != nil && ctx.Err() == nil {
				w.log.Warn("procwatch: scan failed", "err", err)
			}
		case <-sigTicker.C:
			if w.hasSigningWatches() {
				if _, err := w.ScanSigningVolumes(ctx); err != nil && ctx.Err() == nil {
					w.log.Warn("procwatch: signing volume scan failed", "err", err)
				}
			}
		}
	}
}

// ClearTurn resets per-turn kill counters once a turn ends.
func (w *Watcher) ClearTurn(turnID string) {
	if strings.TrimSpace(turnID) == "" {
		return
	}
	w.mu.Lock()
	delete(w.killsByTurn, turnID)
	delete(w.stoppedTurns, turnID)
	w.mu.Unlock()
}

// KillCountForTurn returns how many offending heavy tools have been killed during turnID.
func (w *Watcher) KillCountForTurn(turnID string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.killsByTurn[turnID]
}

// XcodeOpenWarning reports whether interactive Xcode.app has been running > 10 minutes on a lean
// hub (Master Plan 21.4 lean OS diet check for P18).
func (w *Watcher) XcodeOpenWarning() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.xcodeOpenWarning
}

// WatchSigningVolume registers a signing RAM disk mount path and signer PGID for 2 s exposure
// monitoring (Master Plan C14).
func (w *Watcher) WatchSigningVolume(jobID, mountPath string, signerPGID int) {
	jobID = strings.TrimSpace(jobID)
	mountPath = strings.TrimSpace(mountPath)
	if jobID == "" || mountPath == "" {
		return
	}
	w.mu.Lock()
	w.signingWatches[jobID] = &signingWatch{
		jobID:      jobID,
		mountPath:  mountPath,
		signerPGID: signerPGID,
	}
	w.mu.Unlock()
}

// UnwatchSigningVolume removes a signing RAM disk watch when the signing step finishes.
func (w *Watcher) UnwatchSigningVolume(jobID string) {
	w.mu.Lock()
	delete(w.signingWatches, strings.TrimSpace(jobID))
	w.mu.Unlock()
}

func (w *Watcher) hasSigningWatches() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.signingWatches) > 0
}

// ScanOnce lists OS processes, identifies heavy build tools running as descendants of active
// executors outside guild-buildd/guild-shim, kills each offending subtree, posts thread notices,
// audits, updates Prometheus metrics, and enforces the 3-kill repeat rule.
func (w *Watcher) ScanOnce(ctx context.Context) (ScanResult, error) {
	start := time.Now()
	defer func() {
		w.metrics.ObserveScanDuration(time.Since(start))
	}()

	procs, err := w.scanner.List(ctx)
	if err != nil {
		return ScanResult{}, err
	}
	now := w.now()
	res := ScanResult{ProcessesScanned: len(procs)}

	byPID := make(map[int]ProcessInfo, len(procs))
	childrenByPPID := make(map[int][]int, len(procs))
	for _, p := range procs {
		byPID[p.PID] = p
		childrenByPPID[p.PPID] = append(childrenByPPID[p.PPID], p.PID)
	}

	// Build protected PID set: PID 1, guildd itself, all ancestors of guildd, plus guild-buildd.
	protected := make(map[int]bool)
	protected[1] = true
	selfPID := os.Getpid()
	selfPGID := currentProcessPGID()
	cur := selfPID
	for cur > 1 && !protected[cur] {
		protected[cur] = true
		if p, ok := byPID[cur]; ok {
			cur = p.PPID
		} else {
			break
		}
	}

	builddPIDSet := make(map[int]bool)
	if w.builddPIDs != nil {
		for _, pid := range w.builddPIDs() {
			if pid > 0 {
				builddPIDSet[pid] = true
			}
		}
	}

	// Check lean Xcode.app OS diet warning (Master Plan 21.4).
	xcodeWarn := false
	if w.caps.Name() == limits.Lean {
		for _, p := range procs {
			if IsXcodeApp(p) && p.Elapsed > defaultXcodeOpenWarnAfter {
				xcodeWarn = true
				break
			}
		}
	}
	w.mu.Lock()
	w.xcodeOpenWarning = xcodeWarn
	w.pruneRecentlyKilledLocked(now)
	w.mu.Unlock()
	res.XcodeOpenWarning = xcodeWarn

	if w.executors == nil {
		res.Duration = time.Since(start)
		return res, nil
	}
	activeExecs := w.executors.ActiveExecutors()
	if len(activeExecs) == 0 {
		res.Duration = time.Since(start)
		return res, nil
	}

	execByPID := make(map[int]TrackedExecutor, len(activeExecs))
	execByPGID := make(map[int]TrackedExecutor, len(activeExecs))
	for _, ex := range activeExecs {
		if ex.PID > 0 {
			execByPID[ex.PID] = ex
		}
		if ex.PGID > 1 && ex.PGID != selfPGID {
			execByPGID[ex.PGID] = ex
		}
		// Refresh live RSS on LifecycleManager & check Dev Plan §19.4 ACP soft footprint budget.
		if proc, ok := byPID[ex.PID]; ok {
			if w.lifecycle != nil {
				w.lifecycle.UpdateRSS(ex.ID, proc.RSSBytes)
			}
			w.checkACPOverBudget(ctx, ex, proc.RSSBytes, now)
		}
	}

	// Precompute clang/clang++ sibling counts by parent PID (Master Plan C14: > 4 siblings).
	clangSiblingsByPPID := make(map[int]int)
	for _, p := range procs {
		if isClangProcess(p) {
			clangSiblingsByPPID[p.PPID]++
		}
	}

	type candidate struct {
		proc ProcessInfo
		tool string
		exec TrackedExecutor
	}
	candidates := make(map[int]candidate)

	for _, p := range procs {
		if p.PID <= 1 || protected[p.PID] {
			continue
		}
		// Never kill an active executor root process itself.
		if _, isExecRoot := execByPID[p.PID]; isExecRoot {
			continue
		}
		// Never kill guild-buildd, guild-shim, or guild-signer themselves.
		if IsExemptAncestor(p, w.shimsDir, builddPIDSet) {
			continue
		}
		if w.wasRecentlyKilled(p.PID) {
			continue
		}

		matchedExec, exempt := findOwningExecutor(p, byPID, execByPID, execByPGID, selfPGID, w.shimsDir, builddPIDSet)
		if exempt || matchedExec == nil {
			continue
		}

		tool, heavy := ClassifyHeavyTool(p, ClassifyOptions{
			ShimsDir:          w.shimsDir,
			InlineAllow:       w.inlineAllow,
			ClangSiblingCount: clangSiblingsByPPID[p.PPID],
		})
		if !heavy {
			continue
		}
		candidates[p.PID] = candidate{
			proc: p,
			tool: tool,
			exec: *matchedExec,
		}
	}

	// Keep only topmost offending heavy tool roots (if heavy tool A spawned heavy tool B,
	// killing A's subtree kills B as well and counts as 1 kill, not 2).
	var roots []candidate
	for _, c := range candidates {
		if hasCandidateAncestor(c.proc, byPID, candidates) {
			continue
		}
		roots = append(roots, c)
	}
	slices.SortFunc(roots, func(a, b candidate) int {
		return a.proc.PID - b.proc.PID
	})

	for _, c := range roots {
		subtree := collectSubtree(c.proc.PID, byPID, childrenByPPID, protected, execByPID, w.shimsDir, builddPIDSet)
		killedPIDs, kerr := w.killer.KillTree(ctx, c.proc, subtree, c.exec.PGID, w.killGrace)
		if kerr != nil {
			w.log.Error("procwatch: kill heavy tool failed",
				"tool", c.tool, "pid", c.proc.PID, "executor_id", c.exec.ID, "err", kerr)
		}
		if len(killedPIDs) == 0 {
			killedPIDs = []int{c.proc.PID}
		}

		turnKey := firstNonEmpty(c.exec.TurnID, c.exec.ThreadID, c.exec.ID)
		w.mu.Lock()
		for _, pid := range killedPIDs {
			w.recentlyKilledPIDs[pid] = now
		}
		w.killsByTurn[turnKey]++
		killCount := w.killsByTurn[turnKey]
		shouldStopTurn := killCount >= w.stopTurnAfterKills && !w.stoppedTurns[turnKey]
		if shouldStopTurn {
			w.stoppedTurns[turnKey] = true
		}
		w.mu.Unlock()

		w.metrics.IncKill(c.tool)

		noticeMsg := fmt.Sprintf("%s (stopped %s, PID %d, outside guild-buildd)",
			CanonicalQueueNoticeMessage, c.tool, c.proc.PID)
		if w.notifier != nil {
			if err := w.notifier.PostThreadNotice(ctx, ThreadNotice{
				ThreadID:  c.exec.ThreadID,
				TurnID:    c.exec.TurnID,
				Key:       NoticeKeyKilled,
				Tool:      c.tool,
				PID:       c.proc.PID,
				KillCount: killCount,
				Message:   noticeMsg,
			}); err != nil {
				w.log.Warn("procwatch: post thread notice failed",
					"thread_id", c.exec.ThreadID, "tool", c.tool, "err", err)
			}
		}

		_ = w.audit.Record(ctx, AuditEvent{
			Action: AuditActionKill,
			Target: firstNonEmpty(c.exec.ThreadID, c.exec.ID),
			Details: map[string]any{
				"tool":          c.tool,
				"pid":           c.proc.PID,
				"pgid":          c.proc.PGID,
				"killed_pids":   killedPIDs,
				"executor_id":   c.exec.ID,
				"executor_kind": c.exec.Kind,
				"executor_pid":  c.exec.PID,
				"thread_id":     c.exec.ThreadID,
				"turn_id":       c.exec.TurnID,
				"kill_count":    killCount,
			},
		})

		if shouldStopTurn {
			w.handleRepeatTurnStop(ctx, c.exec, c.tool, killCount)
		}

		res.Kills = append(res.Kills, KillRecord{
			Tool:        c.tool,
			PID:         c.proc.PID,
			PGID:        c.proc.PGID,
			KilledPIDs:  killedPIDs,
			ExecutorID:  c.exec.ID,
			ExecutorPID: c.exec.PID,
			ThreadID:    c.exec.ThreadID,
			TurnID:      c.exec.TurnID,
			KillCount:   killCount,
			TurnStopped: shouldStopTurn,
			Command:     c.proc.Comm,
			At:          now,
		})
	}

	res.Duration = time.Since(start)
	return res, nil
}

func (w *Watcher) handleRepeatTurnStop(ctx context.Context, ex TrackedExecutor, tool string, killCount int) {
	const stopMsg = "Agent kept running builds outside the queue"
	w.metrics.IncTurnStopped()
	if w.turnStopper != nil {
		if err := w.turnStopper.StopTurn(ctx, ex.ThreadID, ex.TurnID, EndReasonQueueBypass, stopMsg); err != nil {
			w.log.Error("procwatch: stop turn after repeat kills failed",
				"thread_id", ex.ThreadID, "turn_id", ex.TurnID, "err", err)
		}
	}
	if w.notifier != nil {
		_ = w.notifier.PostThreadNotice(ctx, ThreadNotice{
			ThreadID:  ex.ThreadID,
			TurnID:    ex.TurnID,
			Key:       NoticeKeyTurnStopped,
			Tool:      tool,
			KillCount: killCount,
			Message:   stopMsg,
		})
	}
	if w.leadNotifier != nil {
		_ = w.leadNotifier.NotifyLead(ctx, ex.ThreadID, ex.TurnID, EndReasonQueueBypass, stopMsg)
	}
	_ = w.audit.Record(ctx, AuditEvent{
		Action: AuditActionTurnStopped,
		Target: firstNonEmpty(ex.TurnID, ex.ThreadID, ex.ID),
		Details: map[string]any{
			"thread_id":  ex.ThreadID,
			"turn_id":    ex.TurnID,
			"end_reason": EndReasonQueueBypass,
			"tool":       tool,
			"kill_count": killCount,
		},
	})
}

func (w *Watcher) checkACPOverBudget(ctx context.Context, ex TrackedExecutor, rssBytes int64, now time.Time) {
	if ex.Kind != adapters.KindACP {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if rssBytes <= defaultACPOverBudgetBytes {
		delete(w.acpOverBudgetSince, ex.ID)
		delete(w.acpOverWarned, ex.ID)
		return
	}
	since, ok := w.acpOverBudgetSince[ex.ID]
	if !ok {
		w.acpOverBudgetSince[ex.ID] = now
		return
	}
	if !w.acpOverWarned[ex.ID] && now.Sub(since) >= defaultACPOverBudgetDwell {
		w.acpOverWarned[ex.ID] = true
		w.metrics.IncOverBudget(adapters.KindACP)
		// Dev Plan §19.4: warn and record metric; NEVER kill an ACP executor for this.
		_ = w.audit.Record(ctx, AuditEvent{
			Action: AuditActionExecutorOverCap,
			Target: firstNonEmpty(ex.ThreadID, ex.ID),
			Details: map[string]any{
				"executor_id": ex.ID,
				"backend":     ex.Backend,
				"rss_bytes":   rssBytes,
				"budget_mib":  defaultACPOverBudgetBytes >> 20,
			},
		})
	}
}

// ScanSigningVolumes checks all active signing RAM disks for any foreign process holding an open
// handle outside the signer's process group (Master Plan C14).
func (w *Watcher) ScanSigningVolumes(ctx context.Context) ([]SigningExposure, error) {
	w.mu.Lock()
	watches := make([]*signingWatch, 0, len(w.signingWatches))
	for _, sw := range w.signingWatches {
		if !sw.aborted {
			cp := *sw
			watches = append(watches, &cp)
		}
	}
	w.mu.Unlock()

	if len(watches) == 0 {
		return nil, nil
	}

	selfPID := os.Getpid()
	now := w.now()
	var exposures []SigningExposure

	for _, sw := range watches {
		openers, err := w.signingScanner.Openers(ctx, sw.mountPath)
		if err != nil {
			w.log.Warn("procwatch: signing volume probe failed", "job_id", sw.jobID, "err", err)
			continue
		}
		var foreign []SigningOpener
		for _, op := range openers {
			if op.PID <= 0 || op.PID == selfPID {
				continue
			}
			if sw.signerPGID > 0 && op.PGID == sw.signerPGID {
				continue
			}
			foreign = append(foreign, op)
		}
		if len(foreign) == 0 {
			continue
		}

		w.mu.Lock()
		if cur, ok := w.signingWatches[sw.jobID]; ok {
			cur.aborted = true
		}
		w.mu.Unlock()

		exp := SigningExposure{
			JobID:      sw.jobID,
			MountPath:  sw.mountPath,
			SignerPGID: sw.signerPGID,
			Openers:    foreign,
			At:         now,
		}
		exposures = append(exposures, exp)

		if w.signingAbort != nil {
			if err := w.signingAbort.AbortSigning(ctx, sw.jobID, SigningReasonExposureSuspected, foreign); err != nil {
				w.log.Error("procwatch: abort signing on exposure failed", "job_id", sw.jobID, "err", err)
			}
		}
		foreignPIDs := make([]int, 0, len(foreign))
		for _, op := range foreign {
			foreignPIDs = append(foreignPIDs, op.PID)
		}
		_ = w.audit.Record(ctx, AuditEvent{
			Action: AuditActionSigningExposure,
			Target: sw.jobID,
			Details: map[string]any{
				"job_id":       sw.jobID,
				"mount_path":   sw.mountPath,
				"signer_pgid":  sw.signerPGID,
				"foreign_pids": foreignPIDs,
			},
		})
		if w.alerts != nil {
			_ = w.alerts.Raise(ctx, Alert{
				Kind:      SigningReasonExposureSuspected,
				Severity:  "critical",
				Subject:   sw.jobID,
				DedupeKey: SigningReasonExposureSuspected + ":" + sw.jobID,
				Detail: map[string]any{
					"job_id":       sw.jobID,
					"mount_path":   sw.mountPath,
					"foreign_pids": foreignPIDs,
				},
			})
		}
	}
	return exposures, nil
}

func (w *Watcher) wasRecentlyKilled(pid int) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	_, ok := w.recentlyKilledPIDs[pid]
	return ok
}

func (w *Watcher) pruneRecentlyKilledLocked(now time.Time) {
	for pid, at := range w.recentlyKilledPIDs {
		if now.Sub(at) > 30*time.Second {
			delete(w.recentlyKilledPIDs, pid)
		}
	}
}

func findOwningExecutor(
	p ProcessInfo,
	byPID map[int]ProcessInfo,
	execByPID map[int]TrackedExecutor,
	execByPGID map[int]TrackedExecutor,
	selfPGID int,
	shimsDir string,
	builddPIDs map[int]bool,
) (matched *TrackedExecutor, exempt bool) {
	visited := make(map[int]bool, 16)
	cur := p.PPID
	for depth := 0; depth < 256 && cur > 1; depth++ {
		if visited[cur] {
			break
		}
		visited[cur] = true

		if builddPIDs[cur] {
			return nil, true
		}
		if anc, ok := byPID[cur]; ok {
			if IsExemptAncestor(anc, shimsDir, builddPIDs) {
				return nil, true
			}
		}
		if ex, ok := execByPID[cur]; ok {
			cp := ex
			return &cp, false
		}
		anc, ok := byPID[cur]
		if !ok {
			break
		}
		cur = anc.PPID
	}

	// Reparented orphan fallback: if an offending child detached from its shell and reparented
	// to PID 1 while still carrying an active executor's dedicated PGID, attribute it to that executor.
	if p.PGID > 1 && p.PGID != selfPGID {
		if ex, ok := execByPGID[p.PGID]; ok && p.PID != ex.PID {
			cp := ex
			return &cp, false
		}
	}
	return nil, false
}

func hasCandidateAncestor[T any](p ProcessInfo, byPID map[int]ProcessInfo, candidates map[int]T) bool {
	visited := make(map[int]bool, 16)
	cur := p.PPID
	for depth := 0; depth < 256 && cur > 1; depth++ {
		if visited[cur] {
			break
		}
		visited[cur] = true
		if _, ok := candidates[cur]; ok {
			return true
		}
		anc, ok := byPID[cur]
		if !ok {
			break
		}
		cur = anc.PPID
	}
	return false
}

func collectSubtree(
	rootPID int,
	byPID map[int]ProcessInfo,
	childrenByPPID map[int][]int,
	protected map[int]bool,
	execByPID map[int]TrackedExecutor,
	shimsDir string,
	builddPIDs map[int]bool,
) []ProcessInfo {
	var out []ProcessInfo
	seen := map[int]bool{rootPID: true}
	queue := []int{rootPID}
	for len(queue) > 0 {
		pid := queue[0]
		queue = queue[1:]
		if p, ok := byPID[pid]; ok {
			out = append(out, p)
		}
		for _, ch := range childrenByPPID[pid] {
			if seen[ch] || protected[ch] {
				continue
			}
			if _, isExec := execByPID[ch]; isExec {
				continue
			}
			if cp, ok := byPID[ch]; ok && IsExemptAncestor(cp, shimsDir, builddPIDs) {
				continue
			}
			seen[ch] = true
			queue = append(queue, ch)
		}
	}
	return out
}
