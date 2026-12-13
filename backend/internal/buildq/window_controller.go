package buildq

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/mempressure"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
)

// Compile-time interface assertions for WP-114.
var (
	_ WindowController = (*ExclusiveWindowController)(nil)
)

// SetWindowController attaches a live WindowController (WP-114) to Queue in a race-free manner.
func (q *Queue) SetWindowController(ctrl WindowController) {
	if q == nil {
		return
	}
	q.mu.Lock()
	q.windowCtrl = ctrl
	q.mu.Unlock()
}

func (q *Queue) setWindowNotify(fn func(context.Context)) {
	if q == nil {
		return
	}
	q.mu.Lock()
	q.windowNotify = fn
	q.mu.Unlock()
}

func (q *Queue) notifyWindow(ctx context.Context) {
	if q == nil {
		return
	}
	q.mu.Lock()
	fn := q.windowNotify
	q.mu.Unlock()
	if fn != nil {
		fn(ctx)
	}
}

type windowQueueInfo struct {
	queuedWindowHeavy int32
	queuedProjects    []string
	hubRunningHeavy   bool
	hubRunningJobID   string
}

func (q *Queue) windowQueueSnapshot() windowQueueInfo {
	if q == nil {
		return windowQueueInfo{}
	}
	q.mu.Lock()
	defer q.mu.Unlock()

	var info windowQueueInfo
	seenProj := make(map[string]bool)
	for _, j := range q.active {
		if j == nil {
			continue
		}
		if j.State == StateQueued && j.Route == RouteWindow && j.ResourceClass == ClassHeavy && !j.NodeRequired {
			info.queuedWindowHeavy++
			if j.ProjectID != "" && !seenProj[j.ProjectID] {
				seenProj[j.ProjectID] = true
				info.queuedProjects = append(info.queuedProjects, j.ProjectID)
			}
		}
		if j.ID == q.runningHubJobID && (j.State == StatePreparing || j.State == StateRunning) {
			if j.ResourceClass == ClassHeavy || j.Route == RouteWindow {
				info.hubRunningHeavy = true
				info.hubRunningJobID = j.ID
			}
		}
	}
	return info
}

// notifyWindowWaiters pushes a live JobUpdate to all subscribers of currently queued window-routed
// jobs so dynamic wait strings and ETAs refresh immediately (< 2 s) on `window.changed`.
func (q *Queue) notifyWindowWaiters() {
	if q == nil {
		return
	}
	q.mu.Lock()
	var targets []*Job
	for _, j := range q.active {
		if j != nil && j.State == StateQueued && j.Route == RouteWindow && !j.NodeRequired {
			targets = append(targets, cloneJob(j))
		}
	}
	q.mu.Unlock()

	for _, j := range targets {
		q.notifyJob(j.ID, JobUpdate{
			Type:       "position",
			JobID:      j.ID,
			State:      j.State,
			Position:   j.Position,
			EtaAt:      cloneInt64(j.EtaAt),
			Route:      j.Route,
			RouteLabel: j.RouteLabel,
			WaitReason: j.WaitReason,
		})
	}
}

// ExclusiveWindowController manages the 8 GB baseline exclusive heavy-job window lifecycle
// (WP-114; Master Plan Part 21.10, R12, R13, R14, R37, R48; Dev Plan §3.13, §4.9, §19.8, §19.18).
//
// Invariants:
//   - Reads `buildq.exclusive_window` through internal/settings and reloads live on `window.changed`
//     without restarting guildd.
//   - Effectively active ONLY on `lean` when no heavy-capable build node is online and no enabled
//     cloud runner exists; otherwise preserves the DB setting and reports `not_needed_now`.
//   - Enforces heavy-job budget (4.5 GiB on lean) and simulator cap (1 on lean) strictly from
//     limits.Caps (never raised above profile caps).
//   - Never lets `node_required` heavy jobs enter the window queue or run on the hub.
//   - Never kills already-running coding turns or heavy jobs; keeps Hermes coordinator chat turns
//     running/streaming while pausing coding-executor turns and reporters.
type ExclusiveWindowController struct {
	cfg           WindowControllerConfig
	caps          limits.Caps
	loc           *time.Location
	queue         *Queue
	store         *store.Store
	settingsPort  WindowSettingsReader
	turns         TurnWindowController
	executors     ExecutorWindowController
	reporters     ReporterWindowController
	hermes        HermesWindowCapController
	nodes         NodeDirectory
	cloud         CloudRunnerDirectory
	memGuard      WindowMemoryGuard
	cleanupHook   CleanupPriorityHook
	capsObserver  WindowCapsObserver
	pub           WindowEventPublisher
	audit         AuditSink
	roles         RoleChecker
	onWindowEvent func(WindowEvent)
	now           func() time.Time
	log           *slog.Logger

	// Lock hierarchy: evalMu serializes state transitions (never held across WindowState reads);
	// mu protects snapshot/read state only so Queue.Reconcile -> WindowState() never deadlocks.
	evalMu sync.Mutex
	mu     sync.RWMutex

	// Protected by evalMu (internal state machine):
	phase            WindowPhase
	runKind          WindowActiveReason // scheduled | manual while draining/open/closing
	runStartAt       time.Time
	runEndAt         time.Time
	drainStartedAt   time.Time
	manualInfo       *ManualWindowInfo
	manualReason     string
	manualClient     string
	manualDevice     string
	manualIdempKey   string
	manualIdempRes   *RunHeavyJobsNowResult
	memNormalSince   time.Time
	lastSetting      settings.ExclusiveWindow
	lastSettingVer   int64
	lastCleanupSlots *CleanupPassSlots
	lastCleanupSent  map[string]string // pass key -> YYYY-MM-DD:HH:MM dedupe
	lastEmittedKey   string
	emittedOnce      bool
	capsAppliedOpen  bool

	// Protected by mu (fast read-only snapshots):
	snapshot WindowSnapshot

	// Background loop wake channel & re-entry guard for internal cleanup job submission.
	wakeCh           chan struct{}
	inInternalSubmit atomic.Bool
}

// NewExclusiveWindowController constructs and initializes an ExclusiveWindowController.
// When deps.Queue is provided, the controller automatically attaches itself as the Queue's live
// WindowController and registers its queue-change notification hook.
func NewExclusiveWindowController(ctx context.Context, cfg WindowControllerConfig, deps WindowControllerDeps) (*ExclusiveWindowController, error) {
	caps := cfg.Caps
	if caps.Name() == "" {
		if deps.Queue != nil {
			caps = deps.Queue.cfg.Caps
		} else {
			caps = limits.For(limits.Lean, limits.DiskNormal)
		}
	}
	if caps.BuildJobsOnHub() != 1 {
		return nil, fmt.Errorf("buildq: BuildJobsOnHub cap is %d, must be 1 (R27)", caps.BuildJobsOnHub())
	}

	loc := cfg.Location
	if loc == nil {
		loc = time.Local
	}

	manualMax := cfg.ManualMaxDuration
	if manualMax <= 0 || manualMax > DefaultManualWindowMaxDuration {
		// Caps/limits may only be lowered, never raised above the 60-minute R14 maximum.
		manualMax = DefaultManualWindowMaxDuration
	}
	cfg.ManualMaxDuration = manualMax

	memHold := cfg.MemoryNormalHold
	if memHold == 0 {
		memHold = DefaultWindowMemoryNormalHold
	} else if memHold < 0 {
		memHold = 0
	}
	cfg.MemoryNormalHold = memHold

	if cfg.PollInterval <= 0 {
		cfg.PollInterval = DefaultWindowPollInterval
	}

	// Enforce limits.Caps ceiling on optional lowering overrides (AGENTS.md §3).
	if cfg.MaxHeavyBudgetBytes > 0 && caps.WindowHeavyBudgetBytes() > 0 && cfg.MaxHeavyBudgetBytes > caps.WindowHeavyBudgetBytes() {
		cfg.MaxHeavyBudgetBytes = caps.WindowHeavyBudgetBytes()
	}
	if cfg.MaxSimulators > 0 && cfg.MaxSimulators > caps.SimulatorsInWindow() {
		cfg.MaxSimulators = caps.SimulatorsInWindow()
	}

	nowFn := deps.Now
	if nowFn == nil {
		if deps.Queue != nil && deps.Queue.now != nil {
			nowFn = deps.Queue.now
		} else {
			nowFn = time.Now
		}
	}
	logger := deps.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	st := deps.Store
	if st == nil && deps.Queue != nil {
		st = deps.Queue.store
	}
	nodes := deps.Nodes
	if nodes == nil && deps.Queue != nil {
		nodes = deps.Queue.nodesDir
	}
	cloud := deps.Cloud
	if cloud == nil && deps.Queue != nil {
		cloud = deps.Queue.cloudDir
	}
	roles := deps.Roles
	if roles == nil && deps.Queue != nil {
		roles = deps.Queue.roles
	}
	aud := deps.Audit
	if aud == nil && deps.AuditLog != nil {
		aud = AuditLogAdapter{Log: deps.AuditLog}
	}
	if aud == nil && deps.Queue != nil {
		aud = deps.Queue.audit
	}
	settingsPort := deps.Settings
	if settingsPort == nil && deps.Registry != nil {
		settingsPort = SettingsRegistryWindowReader{Registry: deps.Registry}
	}

	c := &ExclusiveWindowController{
		cfg:             cfg,
		caps:            caps,
		loc:             loc,
		queue:           deps.Queue,
		store:           st,
		settingsPort:    settingsPort,
		turns:           deps.Turns,
		executors:       deps.Executors,
		reporters:       deps.Reporters,
		hermes:          deps.Hermes,
		nodes:           nodes,
		cloud:           cloud,
		memGuard:        deps.MemoryGuard,
		cleanupHook:     deps.CleanupHook,
		capsObserver:    deps.CapsObserver,
		pub:             deps.Publisher,
		audit:           aud,
		roles:           roles,
		onWindowEvent:   deps.OnWindowEvent,
		now:             nowFn,
		log:             logger,
		phase:           WindowPhaseClosed,
		lastSetting:     settings.DefaultExclusiveWindow(),
		lastCleanupSent: make(map[string]string),
		wakeCh:          make(chan struct{}, 1),
	}

	// If memory guard is already normal at startup, seed memNormalSince so a healthy hub does not
	// pay an artificial initial hold delay on its first window entry.
	if c.memGuard != nil && c.memGuard.Level() == mempressure.LevelNormal {
		c.memNormalSince = c.now().In(c.loc).Add(-c.cfg.MemoryNormalHold)
	}

	if c.queue != nil {
		c.queue.SetWindowController(c)
		c.queue.setWindowNotify(c.onQueueChanged)
	}

	if err := c.Evaluate(ctx); err != nil {
		return nil, err
	}
	return c, nil
}

// WindowState implements buildq.WindowController. Lock-free with respect to evalMu so Queue can
// safely query WindowState inside Queue.Reconcile without deadlock.
func (c *ExclusiveWindowController) WindowState() WindowState {
	c.mu.RLock()
	snap := c.snapshot
	c.mu.RUnlock()
	return snap.ToWindowState()
}

// Snapshot returns the full immutable point-in-time WindowSnapshot for P18, HubStatus, and tests.
func (c *ExclusiveWindowController) Snapshot() WindowSnapshot {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return cloneWindowSnapshot(c.snapshot)
}

// WindowStatusProto returns the canonical protobuf *v1.WindowStatus for HubStatus / P18.
func (c *ExclusiveWindowController) WindowStatusProto() *v1.WindowStatus {
	return c.Snapshot().ToProto()
}

// CurrentExecutionCaps returns the active hub execution caps (4.5 GiB heavy budget + 1 simulator
// + 1 Hermes live process when open on lean; normal profile caps when closed).
func (c *ExclusiveWindowController) CurrentExecutionCaps() WindowExecutionCaps {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.snapshot.ExecutionCaps
}

// CleanupSlots returns the current derived R12 clean-up and restore-drill schedule clock times.
func (c *ExclusiveWindowController) CleanupSlots() CleanupPassSlots {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.snapshot.CleanupSlots
}

// JobWaitText renders the dynamic localized wait string for job j against the live window setting.
func (c *ExclusiveWindowController) JobWaitText(j *Job, locale string) string {
	return RenderJobWaitText(j, c.WindowState(), locale)
}

// TurnWaitText renders the dynamic localized `turn.wait.heavyWindow` string against the live window.
func (c *ExclusiveWindowController) TurnWaitText(locale string) string {
	return RenderTurnWaitHeavyWindow(c.WindowState(), c.now(), locale)
}

// ManualStartedByText renders the dynamic localized `window.manual.startedBy` string when a manual
// window is active (empty string otherwise).
func (c *ExclusiveWindowController) ManualStartedByText(locale string) string {
	return RenderManualStartedBy(c.WindowState(), c.loc, locale)
}

// Run executes the live background reconciliation loop until ctx is cancelled, polling on
// PollInterval (default 500 ms) and reacting immediately to wake signals from `window.changed`,
// queue changes, and `RunHeavyJobsNow`.
func (c *ExclusiveWindowController) Run(ctx context.Context) {
	ticker := time.NewTicker(c.cfg.PollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-c.wakeCh:
			if err := c.Evaluate(ctx); err != nil && !errors.Is(err, context.Canceled) {
				c.log.Warn("buildq: window evaluate on wake failed", "err", err)
			}
		case <-ticker.C:
			if err := c.Evaluate(ctx); err != nil && !errors.Is(err, context.Canceled) {
				c.log.Warn("buildq: window periodic evaluate failed", "err", err)
			}
		}
	}
}

func (c *ExclusiveWindowController) signalWake() {
	select {
	case c.wakeCh <- struct{}{}:
	default:
	}
}

// OnWindowChanged implements settings.WindowChangeListener (`func(ctx, ExclusiveWindow, map[string]string)`)
// so `internal/settings` triggers an immediate live reload without restarting guildd (< 2 s).
func (c *ExclusiveWindowController) OnWindowChanged(ctx context.Context, win settings.ExclusiveWindow, _ map[string]string) {
	c.evalMu.Lock()
	var err error
	if c.settingsPort == nil {
		err = c.evaluateLocked(ctx, cloneExclusiveWindow(win), c.lastSettingVer+1, true)
	} else {
		cfg, ver := c.readSettingLocked(ctx)
		err = c.evaluateLocked(ctx, cfg, ver, true)
	}
	c.evalMu.Unlock()
	if err != nil {
		c.log.Warn("buildq: live window reload failed", "err", err)
	}
	c.signalWake()
}

// HandleWindowChangedEvent reloads the exclusive window controller upon receiving a stream
// `window.changed` event (`*v1.WindowChanged`) without restarting guildd.
func (c *ExclusiveWindowController) HandleWindowChangedEvent(ctx context.Context, ev *v1.WindowChanged) error {
	c.evalMu.Lock()
	var err error
	if ev != nil && ev.GetSetting() != nil && c.settingsPort == nil {
		s := ev.GetSetting()
		win := settings.ExclusiveWindow{
			Enabled: s.GetEnabled(),
			Start:   s.GetStart(),
			End:     s.GetEnd(),
			Days:    append([]string(nil), s.GetDays()...),
			TZ:      s.GetTz(),
		}
		ver := ev.GetVersion()
		if ver <= c.lastSettingVer {
			ver = c.lastSettingVer + 1
		}
		err = c.evaluateLocked(ctx, win, ver, true)
	} else {
		cfg, ver := c.readSettingLocked(ctx)
		err = c.evaluateLocked(ctx, cfg, ver, true)
	}
	c.evalMu.Unlock()
	c.signalWake()
	return err
}

// NotifyStateChanged forces an immediate evaluation after external turn/executor/memory/node state
// changes (for example when a draining coding turn completes or memory pressure returns to normal).
func (c *ExclusiveWindowController) NotifyStateChanged(ctx context.Context) error {
	err := c.Evaluate(ctx)
	c.signalWake()
	return err
}

// OnClusterChanged re-evaluates active-eligibility and queue routing immediately after a build
// node comes online/offline or a cloud runner is enabled/disabled (R37, Dev Plan §4.9).
func (c *ExclusiveWindowController) OnClusterChanged(ctx context.Context) error {
	err := c.Evaluate(ctx)
	c.signalWake()
	return err
}

func (c *ExclusiveWindowController) onQueueChanged(ctx context.Context) {
	if c.inInternalSubmit.Load() {
		return
	}
	if err := c.Evaluate(ctx); err != nil && !errors.Is(err, context.Canceled) {
		c.log.Warn("buildq: window evaluate on queue change failed", "err", err)
	}
	c.signalWake()
}

// RunHeavyJobsNow implements AdminService.RunHeavyJobsNow (R14, R36, R48, Dev Plan §19.8, WP-114).
// Authorized for `lead` (of any project), `dept_lead`, `admin`, or `super_admin`.
// Starts an immediate on-demand exclusive window that ends when the heavy queue empties or after
// at most 60 minutes, recording `started_by` and `started_at`, auditing `window.manual_started`,
// pausing coding turns (while keeping Hermes chat streaming), and emitting `hub.window`.
func (c *ExclusiveWindowController) RunHeavyJobsNow(ctx context.Context, in RunHeavyJobsNowInput) (RunHeavyJobsNowResult, error) {
	c.evalMu.Lock()
	defer c.evalMu.Unlock()

	if in.IdempotencyKey != "" && c.manualIdempKey == in.IdempotencyKey && c.manualIdempRes != nil {
		return *c.manualIdempRes, nil
	}

	now := c.now().In(c.loc)
	nowMs := now.UTC().UnixMilli()

	// Refresh live cluster & queue state before checking roles and preconditions.
	qInfo := c.queue.windowQueueSnapshot()
	if err := c.authorizeRunHeavyJobsNow(ctx, in, qInfo.queuedProjects); err != nil {
		return RunHeavyJobsNowResult{}, err
	}

	if !c.caps.RouteHeavyOffHub() {
		return RunHeavyJobsNowResult{}, ErrWindowNotNeeded
	}

	cfg, ver := c.readSettingLocked(ctx)
	loc := resolveWindowLocation(cfg.TZ, c.loc)
	hasHeavyNode, hasCloudRunner := c.inspectHeavyBuilders(ctx, nowMs)

	if qInfo.queuedWindowHeavy == 0 {
		if hasHeavyNode || hasCloudRunner {
			return RunHeavyJobsNowResult{}, ErrWindowNotNeeded
		}
		return RunHeavyJobsNowResult{}, ErrNoHeavyJobs
	}

	if c.phase != WindowPhaseClosed {
		return RunHeavyJobsNowResult{}, ErrWindowAlreadyActive
	}

	actorID := strings.TrimSpace(in.ActorID)
	if actorID == "" {
		actorID = "system"
	}
	actorName := strings.TrimSpace(in.ActorName)
	if actorName == "" {
		actorName = actorID
	}

	endsAt := now.Add(c.cfg.ManualMaxDuration)
	endsAtMs := endsAt.UTC().UnixMilli()
	endClock := endsAt.In(loc).Format("15:04")

	// Audit `window.manual_started` (Dev Plan §3.15, WP-114).
	if err := c.recordAudit(ctx, AuditEvent{
		Actor:  actorID,
		Action: AuditActionWindowManualStarted,
		Target: "hub",
		Details: map[string]any{
			"by":           actorID,
			"by_name":      actorName,
			"at":           nowMs,
			"ends_by":      endsAtMs,
			"end":          endClock,
			"reason":       strings.TrimSpace(in.Reason),
			"client":       strings.TrimSpace(in.Client),
			"device":       strings.TrimSpace(in.Device),
			"queued_heavy": qInfo.queuedWindowHeavy,
		},
	}); err != nil {
		return RunHeavyJobsNowResult{}, fmt.Errorf("buildq: audit window.manual_started: %w", err)
	}

	// Transition closed -> draining (manual).
	c.phase = WindowPhaseDraining
	c.runKind = WindowReasonManual
	c.runStartAt = now
	c.runEndAt = endsAt
	c.drainStartedAt = now
	c.manualInfo = &ManualWindowInfo{
		By:     actorID,
		ByName: actorName,
		At:     nowMs,
	}
	c.manualReason = strings.TrimSpace(in.Reason)
	c.manualClient = strings.TrimSpace(in.Client)
	c.manualDevice = strings.TrimSpace(in.Device)

	// Enter draining: pause coding turns (keep Hermes chat streaming), stop idle executors, pause reporters.
	c.enterDrainingEffects(ctx, WindowTurnInfo{
		Start:         cfg.Start,
		End:           endClock,
		StartAt:       &nowMs,
		EndAt:         &endsAtMs,
		Manual:        true,
		StartedBy:     actorID,
		StartedByName: actorName,
		StartedAt:     &nowMs,
	})

	// Evaluate immediately so an already-drained hub transitions straight to `open` and wakes runners.
	if err := c.evaluateLocked(ctx, cfg, ver, true); err != nil {
		return RunHeavyJobsNowResult{}, err
	}

	res := RunHeavyJobsNowResult{
		Window: c.Snapshot(),
		EndsBy: endsAtMs,
	}
	if in.IdempotencyKey != "" {
		c.manualIdempKey = in.IdempotencyKey
		cp := res
		c.manualIdempRes = &cp
	}
	return res, nil
}

// HandleRunHeavyJobsNow adapts a protobuf AdminService.RunHeavyJobsNowRequest onto RunHeavyJobsNow.
func (c *ExclusiveWindowController) HandleRunHeavyJobsNow(ctx context.Context, req *v1.RunHeavyJobsNowRequest) (*v1.RunHeavyJobsNowResponse, error) {
	actorID := "system"
	actorName := "system"
	if sess, ok := identity.SessionFromContext(ctx); ok && sess.MemberID != "" {
		actorID = sess.MemberID
		actorName = sess.MemberID
	}
	res, err := c.RunHeavyJobsNow(ctx, RunHeavyJobsNowInput{
		ActorID:        actorID,
		ActorName:      actorName,
		Reason:         req.GetReason(),
		IdempotencyKey: req.GetIdempotencyKey(),
	})
	if err != nil {
		return nil, err
	}
	return res.ToProto(), nil
}

func (c *ExclusiveWindowController) authorizeRunHeavyJobsNow(ctx context.Context, in RunHeavyJobsNowInput, queuedProjects []string) error {
	if c.roles == nil {
		return nil
	}
	actorID := strings.TrimSpace(in.ActorID)
	if actorID == "" {
		return ErrUnauthenticated
	}
	allowedRoles := []identity.Role{
		identity.RoleSuperAdmin,
		identity.RoleAdmin,
		identity.RoleDeptLead,
		identity.RoleLead,
	}
	scopes := []string{identity.ScopeAll}
	if s := strings.TrimSpace(in.Scope); s != "" && s != identity.ScopeAll {
		scopes = append(scopes, s)
	}
	for _, prj := range queuedProjects {
		if prj != "" {
			scopes = append(scopes, "project:"+prj)
		}
	}
	for _, sc := range scopes {
		for _, role := range allowedRoles {
			ok, err := c.roles.HasRole(ctx, actorID, role, sc)
			if err != nil {
				return fmt.Errorf("buildq: check role %s on %s: %w", role, sc, err)
			}
			if ok {
				return nil
			}
		}
	}
	return ErrPermission
}

// Evaluate reads the live `buildq.exclusive_window` setting, cluster nodes/cloud runners, queue
// state, drain status, and memory guard level, advances the window state machine, publishes
// `hub.window` events on changes, and reconciles Queue routing/ETAs.
func (c *ExclusiveWindowController) Evaluate(ctx context.Context) error {
	c.evalMu.Lock()
	defer c.evalMu.Unlock()

	cfg, ver := c.readSettingLocked(ctx)
	return c.evaluateLocked(ctx, cfg, ver, false)
}

func (c *ExclusiveWindowController) readSettingLocked(ctx context.Context) (settings.ExclusiveWindow, int64) {
	if c.settingsPort == nil {
		return cloneExclusiveWindow(c.lastSetting), c.lastSettingVer
	}
	cfg, ver, err := c.settingsPort.ReadExclusiveWindow(ctx)
	if err != nil {
		c.log.Warn("buildq: read buildq.exclusive_window failed; keeping previous value", "err", err)
		return cloneExclusiveWindow(c.lastSetting), c.lastSettingVer
	}
	return cfg, ver
}

func (c *ExclusiveWindowController) evaluateLocked(ctx context.Context, cfg settings.ExclusiveWindow, ver int64, forceSync bool) error {
	now := c.now().In(c.loc)
	nowMs := now.UTC().UnixMilli()
	loc := resolveWindowLocation(cfg.TZ, c.loc)
	nowLoc := now.In(loc)

	settingChanged := !reflect.DeepEqual(cfg, c.lastSetting) || ver != c.lastSettingVer
	c.lastSetting = cloneExclusiveWindow(cfg)
	c.lastSettingVer = ver

	// 1. Recompute R12 derived clean-up and restore-drill schedule slots and notify CleanupHook.
	slots := deriveCleanupPassSlots(cfg)
	if c.lastCleanupSlots == nil || *c.lastCleanupSlots != slots {
		cp := slots
		c.lastCleanupSlots = &cp
		if c.cleanupHook != nil {
			c.cleanupHook.OnCleanupScheduleUpdated(ctx, slots)
		}
	}

	// 2. Inspect cluster eligibility (R37: lean + enabled + no online heavy node + no enabled cloud runner).
	isLean := c.caps.RouteHeavyOffHub()
	hasHeavyNode, hasCloudRunner := c.inspectHeavyBuilders(ctx, nowMs)
	eligibleForAuto := isLean && cfg.Enabled && !hasHeavyNode && !hasCloudRunner

	// 3. Inspect queue & memory guard state.
	qInfo := c.queue.windowQueueSnapshot()
	memLevel, memNormalReady := c.sampleMemoryGuardLocked(now)

	// 4. Compute current and next wall-clock window occurrences in hub local timezone.
	inScheduled, curStart, curEnd := currentWindowOccurrence(cfg, nowLoc, loc)
	nextStart, nextEnd, hasNext := nextWindowOccurrence(cfg, nowLoc, loc)
	if inScheduled {
		nextStart, nextEnd, hasNext = curStart, curEnd, true
	}

	// 5. Advance lifecycle state machine: closed -> draining -> open -> closing -> closed.
	switch c.phase {
	case WindowPhaseClosed:
		if eligibleForAuto && inScheduled && qInfo.queuedWindowHeavy > 0 && memLevel < mempressure.LevelCritical {
			c.phase = WindowPhaseDraining
			c.runKind = WindowReasonScheduled
			c.runStartAt = curStart
			c.runEndAt = curEnd
			c.drainStartedAt = now
			c.manualInfo = nil
			c.manualReason = ""
			c.manualClient = ""
			c.manualDevice = ""

			sMs := curStart.UTC().UnixMilli()
			eMs := curEnd.UTC().UnixMilli()
			c.enterDrainingEffects(ctx, WindowTurnInfo{
				Start:   cfg.Start,
				End:     cfg.End,
				StartAt: &sMs,
				EndAt:   &eMs,
				Manual:  false,
			})
		}
	}

	if c.phase == WindowPhaseDraining {
		abortDrain := false
		abortReason := ""
		if c.runKind == WindowReasonManual {
			switch {
			case qInfo.queuedWindowHeavy == 0:
				abortDrain, abortReason = true, "queue_empty"
			case nowMs >= c.runEndAt.UTC().UnixMilli():
				abortDrain, abortReason = true, "manual_timeout"
			case memLevel >= mempressure.LevelCritical:
				abortDrain, abortReason = true, "memory_guard_critical"
			}
		} else {
			// If setting changed while draining and still contains now, refresh End for waiting coding turns.
			if settingChanged && eligibleForAuto && inScheduled {
				c.runEndAt = curEnd
				sMs := curStart.UTC().UnixMilli()
				eMs := curEnd.UTC().UnixMilli()
				if c.turns != nil {
					c.turns.EnterExclusiveWindow(ctx, WindowTurnInfo{
						Start:   cfg.Start,
						End:     cfg.End,
						StartAt: &sMs,
						EndAt:   &eMs,
						Manual:  false,
					})
				}
			}
			switch {
			case !eligibleForAuto:
				abortDrain, abortReason = true, "window_ineligible"
			case !inScheduled || nowMs >= c.runEndAt.UTC().UnixMilli():
				abortDrain, abortReason = true, "window_ended"
			case qInfo.queuedWindowHeavy == 0:
				abortDrain, abortReason = true, "queue_empty"
			case memLevel >= mempressure.LevelCritical:
				abortDrain, abortReason = true, "memory_guard_critical"
			}
		}

		if abortDrain {
			c.finishLeaveLocked(ctx, abortReason, now)
		} else {
			if c.executors != nil {
				c.executors.StopIdleExecutors(ctx)
			}
			if c.isDrained() && memNormalReady {
				c.phase = WindowPhaseOpen
				openCaps := c.executionCaps(true)
				c.capsAppliedOpen = true
				if c.capsObserver != nil {
					c.capsObserver.ApplyWindowCaps(ctx, openCaps)
				}
				actor := "system"
				details := map[string]any{
					"trigger":            string(c.runKind),
					"start":              cfg.Start,
					"end":                c.effectiveEndClockLocked(cfg, loc),
					"heavy_budget_bytes": openCaps.HeavyBudgetBytes,
					"max_simulators":     openCaps.MaxSimulators,
					"hermes_cap":         openCaps.HermesProcessesCap,
				}
				if c.manualInfo != nil {
					actor = c.manualInfo.By
					details["started_by"] = c.manualInfo.By
					details["started_by_name"] = c.manualInfo.ByName
					details["started_at"] = c.manualInfo.At
				}
				if err := c.recordAudit(ctx, AuditEvent{
					Actor:   actor,
					Action:  AuditActionWindowEntered,
					Target:  "hub",
					Details: details,
				}); err != nil {
					c.log.Warn("buildq: audit hub.window_entered failed", "err", err)
				}
			}
		}
	}

	switch c.phase {
	case WindowPhaseOpen:
		// Refresh scheduled end if an admin changed the window setting while open (and now is still inside).
		if c.runKind == WindowReasonScheduled && settingChanged && eligibleForAuto && inScheduled {
			c.runEndAt = curEnd
			sMs := curStart.UTC().UnixMilli()
			eMs := curEnd.UTC().UnixMilli()
			if c.turns != nil {
				c.turns.EnterExclusiveWindow(ctx, WindowTurnInfo{
					Start:   cfg.Start,
					End:     cfg.End,
					StartAt: &sMs,
					EndAt:   &eMs,
					Manual:  false,
				})
			}
		}

		// Preserve priority for R12 derived clean-up passes inside an open window.
		c.maybeEnqueueDueCleanupPassLocked(ctx, nowLoc, slots)

		// Re-read queue snapshot after any cleanup enqueue.
		qInfo = c.queue.windowQueueSnapshot()

		shouldClose := false
		closeReason := ""
		switch {
		case memLevel >= mempressure.LevelCritical:
			shouldClose, closeReason = true, "memory_guard_critical"
		case c.runKind == WindowReasonManual:
			if nowMs >= c.runEndAt.UTC().UnixMilli() {
				shouldClose, closeReason = true, "manual_timeout"
			} else if qInfo.queuedWindowHeavy == 0 && !qInfo.hubRunningHeavy {
				shouldClose, closeReason = true, "queue_empty"
			}
		default: // scheduled
			switch {
			case !eligibleForAuto:
				shouldClose, closeReason = true, "window_ineligible"
			case !inScheduled || nowMs >= c.runEndAt.UTC().UnixMilli():
				shouldClose, closeReason = true, "window_ended"
			case qInfo.queuedWindowHeavy == 0 && !qInfo.hubRunningHeavy:
				shouldClose, closeReason = true, "queue_empty"
			}
		}

		if shouldClose {
			c.phase = WindowPhaseClosing
			if !qInfo.hubRunningHeavy {
				c.finishLeaveLocked(ctx, closeReason, now)
			}
		}
	case WindowPhaseClosing:
		if !qInfo.hubRunningHeavy {
			c.finishLeaveLocked(ctx, "running_job_finished", now)
		}
	}

	// 6. Build and store immutable snapshot under c.mu.
	snap := c.buildSnapshotLocked(cfg, ver, slots, loc, now, eligibleForAuto, qInfo, nextStart, nextEnd, hasNext)
	c.mu.Lock()
	c.snapshot = snap
	c.mu.Unlock()

	// 7. Emit `hub.window` event and sync Queue on any observable transition or setting reload.
	emitKey := snapshotEmitKey(snap)
	changed := !c.emittedOnce || emitKey != c.lastEmittedKey
	if changed || settingChanged || forceSync {
		c.emittedOnce = true
		c.lastEmittedKey = emitKey

		if changed || settingChanged {
			if err := c.publishHubWindow(ctx, snap, nowMs); err != nil {
				c.log.Warn("buildq: publish hub.window failed", "err", err)
			}
		}
		if c.queue != nil {
			if err := c.queue.SetWindowState(ctx, snap.ToWindowState()); err != nil {
				return fmt.Errorf("buildq: sync queue window state: %w", err)
			}
			if settingChanged {
				// Push immediate live notification to queued window-routed jobs even when EtaAt is nil
				// (< 3 samples) so client/shim wait strings refresh well within < 2 s.
				c.queue.notifyWindowWaiters()
			}
		}
	}

	return nil
}

func (c *ExclusiveWindowController) enterDrainingEffects(ctx context.Context, info WindowTurnInfo) {
	// 1. Pause starts of coding-executor turns (Claude Code, Codex, ACP) while keeping Hermes chat running.
	if c.turns != nil {
		c.turns.EnterExclusiveWindow(ctx, info)
	}
	// 2. Drop live Hermes processes to 1 while coordinator chat keeps streaming.
	if c.hermes != nil {
		c.hermes.SetExclusiveWindow(ctx, true)
	}
	// 3. Stop idle executors immediately without touching running turns.
	if c.executors != nil {
		c.executors.StopIdleExecutors(ctx)
	}
	// 4. Pause reporter runs.
	if c.reporters != nil {
		c.reporters.PauseReporters(ctx, WaitReasonHeavyWindow)
	}
}

func (c *ExclusiveWindowController) finishLeaveLocked(ctx context.Context, reason string, now time.Time) {
	prevKind := c.runKind
	var durMs int64
	if !c.runStartAt.IsZero() {
		durMs = now.Sub(c.runStartAt).Milliseconds()
	}

	c.phase = WindowPhaseClosed
	c.runKind = ""
	c.runStartAt = time.Time{}
	c.runEndAt = time.Time{}
	c.drainStartedAt = time.Time{}
	c.manualInfo = nil
	c.manualReason = ""
	c.manualClient = ""
	c.manualDevice = ""

	// Restore normal profile caps.
	if c.capsAppliedOpen {
		c.capsAppliedOpen = false
		if c.capsObserver != nil {
			c.capsObserver.ApplyWindowCaps(ctx, c.executionCaps(false))
		}
	}
	if c.hermes != nil {
		c.hermes.SetExclusiveWindow(ctx, false)
	}
	if c.reporters != nil {
		c.reporters.ResumeReporters(ctx)
	}
	if c.turns != nil {
		c.turns.LeaveExclusiveWindow(ctx)
	}

	if err := c.recordAudit(ctx, AuditEvent{
		Actor:  "system",
		Action: AuditActionWindowLeft,
		Target: "hub",
		Details: map[string]any{
			"reason":      reason,
			"trigger":     string(prevKind),
			"duration_ms": durMs,
		},
	}); err != nil {
		c.log.Warn("buildq: audit hub.window_left failed", "err", err)
	}
}

func (c *ExclusiveWindowController) isDrained() bool {
	if c.turns != nil {
		if !c.turns.WindowDrained() || c.turns.RunningCodingTurns() > 0 {
			return false
		}
	}
	if c.executors != nil && c.executors.LiveCodingExecutors() > 0 {
		return false
	}
	if c.reporters != nil && c.reporters.ActiveReporterRuns() > 0 {
		return false
	}
	return true
}

func (c *ExclusiveWindowController) sampleMemoryGuardLocked(now time.Time) (mempressure.Level, bool) {
	if c.memGuard == nil {
		return mempressure.LevelNormal, true
	}
	lvl := c.memGuard.Level()
	if lvl == mempressure.LevelNormal {
		if c.memNormalSince.IsZero() {
			c.memNormalSince = now
		}
		return lvl, now.Sub(c.memNormalSince) >= c.cfg.MemoryNormalHold
	}
	c.memNormalSince = time.Time{}
	return lvl, false
}

func (c *ExclusiveWindowController) inspectHeavyBuilders(ctx context.Context, nowMs int64) (hasHeavyNode, hasCloudRunner bool) {
	if c.nodes != nil {
		if list, err := c.nodes.ListNodes(ctx); err == nil {
			for _, n := range list {
				if IsHeavyCapableNode(n) {
					hasHeavyNode = true
					break
				}
			}
		} else {
			c.log.Warn("buildq: window list nodes failed", "err", err)
		}
	}
	if c.cloud != nil {
		if list, err := c.cloud.ListCloudRunners(ctx); err == nil {
			for _, r := range list {
				if r.IsDispatchable(nowMs) {
					hasCloudRunner = true
					break
				}
			}
		} else {
			c.log.Warn("buildq: window list cloud runners failed", "err", err)
		}
	}
	return hasHeavyNode, hasCloudRunner
}

// IsHeavyCapableNode reports whether n is an online, assignable build node advertising heavy
// capabilities (`sim:*`, `android-emulator*`, `heavy`, or KindUITest) per R37 & Master Plan 21.10.
func IsHeavyCapableNode(n NodeInfo) bool {
	if !n.IsAssignable() {
		return false
	}
	for _, k := range n.Kinds {
		if NormalizeKind(k) == KindUITest {
			return true
		}
	}
	for _, capStr := range n.Capabilities {
		low := strings.ToLower(strings.TrimSpace(capStr))
		if strings.HasPrefix(low, "sim:") || strings.HasPrefix(low, "android-emulator") || low == "heavy" {
			return true
		}
	}
	for _, lbl := range n.Labels {
		low := strings.ToLower(strings.TrimSpace(lbl))
		if strings.HasPrefix(low, "sim:") || strings.HasPrefix(low, "android-emulator") || low == "heavy" {
			return true
		}
	}
	return false
}

func (c *ExclusiveWindowController) executionCaps(open bool) WindowExecutionCaps {
	if open {
		budget := c.caps.WindowHeavyBudgetBytes()
		if budget == 0 {
			budget = c.caps.BuildSlotBytes()
		}
		if c.cfg.MaxHeavyBudgetBytes > 0 && c.cfg.MaxHeavyBudgetBytes < budget {
			budget = c.cfg.MaxHeavyBudgetBytes
		}
		sims := c.caps.SimulatorsInWindow()
		if c.cfg.MaxSimulators > 0 && c.cfg.MaxSimulators < sims {
			sims = c.cfg.MaxSimulators
		}
		hermesCap := c.caps.HermesProcessesInWindow()
		if hermesCap <= 0 {
			hermesCap = c.caps.HermesProcesses()
		}
		return WindowExecutionCaps{
			WindowOpen:         true,
			HeavyBudgetBytes:   budget,
			MaxSimulators:      sims,
			EmulatorAllowed:    c.caps.EmulatorOnHub(),
			HermesProcessesCap: hermesCap,
			MaxConcurrentJobs:  c.caps.BuildJobsOnHub(),
		}
	}
	return WindowExecutionCaps{
		WindowOpen:         false,
		HeavyBudgetBytes:   c.caps.BuildSlotBytes(),
		MaxSimulators:      c.caps.SimulatorsOnHub(),
		EmulatorAllowed:    c.caps.EmulatorOnHub(),
		HermesProcessesCap: c.caps.HermesProcesses(),
		MaxConcurrentJobs:  c.caps.BuildJobsOnHub(),
	}
}

func (c *ExclusiveWindowController) maybeEnqueueDueCleanupPassLocked(ctx context.Context, nowLoc time.Time, slots CleanupPassSlots) {
	if c.cleanupHook == nil || c.queue == nil {
		return
	}
	spec, ok := c.cleanupHook.DueCleanupPass(ctx, nowLoc, slots)
	if !ok || spec == nil {
		return
	}
	dedupeKey := nowLoc.Format("2006-01-02:15:04")
	passName := spec.Title
	if passName == "" {
		passName = spec.Cmd
	}
	if c.lastCleanupSent[passName] == dedupeKey {
		return
	}
	cp := *spec
	cp.Kind = KindMaintenance
	cp.Priority = PriorityMaintenance
	if cp.InitiatorID == "" {
		cp.InitiatorID = "system"
	}

	c.inInternalSubmit.Store(true)
	_, err := c.queue.Submit(ctx, cp)
	c.inInternalSubmit.Store(false)
	if err != nil {
		c.log.Warn("buildq: enqueue priority cleanup pass failed", "pass", passName, "err", err)
		return
	}
	c.lastCleanupSent[passName] = dedupeKey
}

func (c *ExclusiveWindowController) effectiveEndClockLocked(cfg settings.ExclusiveWindow, loc *time.Location) string {
	if c.manualInfo != nil && !c.runEndAt.IsZero() {
		return c.runEndAt.In(loc).Format("15:04")
	}
	return cfg.End
}

func (c *ExclusiveWindowController) buildSnapshotLocked(
	cfg settings.ExclusiveWindow,
	ver int64,
	slots CleanupPassSlots,
	loc *time.Location,
	now time.Time,
	eligibleForAuto bool,
	qInfo windowQueueInfo,
	nextStart time.Time,
	nextEnd time.Time,
	hasNext bool,
) WindowSnapshot {
	isManual := c.manualInfo != nil && c.phase != WindowPhaseClosed
	isActivePhase := c.phase == WindowPhaseOpen || c.phase == WindowPhaseClosing
	isDraining := c.phase == WindowPhaseDraining
	isPaused := isDraining || isActivePhase

	var activeReason WindowActiveReason
	var protoState v1.WindowState
	var displayStatus string
	var effective bool

	switch {
	case isManual:
		activeReason = WindowReasonManual
		effective = true
		if isDraining {
			protoState = v1.WindowState_WINDOW_STATE_DRAINING
		} else {
			protoState = v1.WindowState_WINDOW_STATE_ACTIVE
		}
	case isDraining:
		activeReason = WindowReasonScheduled
		effective = true
		protoState = v1.WindowState_WINDOW_STATE_DRAINING
	case isActivePhase:
		activeReason = WindowReasonScheduled
		effective = true
		protoState = v1.WindowState_WINDOW_STATE_ACTIVE
	case !cfg.Enabled:
		activeReason = WindowReasonDisabled
		effective = false
		protoState = v1.WindowState_WINDOW_STATE_DISABLED
		displayStatus = "Off"
	case !eligibleForAuto:
		activeReason = WindowReasonNotNeededNow
		effective = false
		protoState = v1.WindowState_WINDOW_STATE_NOT_NEEDED
		displayStatus = RenderWindowNotNeeded(LocaleEN)
	default:
		activeReason = WindowReasonScheduled
		effective = true
		protoState = v1.WindowState_WINDOW_STATE_SCHEDULED
	}

	effEnd := c.effectiveEndClockLocked(cfg, loc)

	var nextStartAt, nextEndAt, endsAt *int64
	if isPaused && !c.runStartAt.IsZero() && !c.runEndAt.IsZero() {
		s := c.runStartAt.UTC().UnixMilli()
		e := c.runEndAt.UTC().UnixMilli()
		nextStartAt = &s
		nextEndAt = &e
		endsAt = &e
	} else if effective && hasNext {
		s := nextStart.UTC().UnixMilli()
		e := nextEnd.UTC().UnixMilli()
		nextStartAt = &s
		nextEndAt = &e
	}

	var runningCoding int
	if c.turns != nil {
		runningCoding = c.turns.RunningCodingTurns()
	}
	var drainElapsedMs int64
	if isDraining && !c.drainStartedAt.IsZero() {
		drainElapsedMs = now.Sub(c.drainStartedAt).Milliseconds()
		if drainElapsedMs < 0 {
			drainElapsedMs = 0
		}
	}

	snap := WindowSnapshot{
		Phase:                 c.phase,
		ProtoState:            protoState,
		ActiveReason:          activeReason,
		DisplayStatus:         displayStatus,
		Enabled:               cfg.Enabled,
		Effective:             effective,
		Active:                isActivePhase,
		AcceptingNewHeavyJobs: c.phase == WindowPhaseOpen,
		Draining:              isDraining,
		CodingTurnsPaused:     isPaused,
		Manual:                isManual,
		Start:                 cfg.Start,
		End:                   effEnd,
		ConfiguredEnd:         cfg.End,
		Days:                  append([]string(nil), cfg.Days...),
		TZ:                    cfg.TZ,
		Reason:                c.manualReason,
		EndsAt:                endsAt,
		NextStartAt:           nextStartAt,
		NextEndAt:             nextEndAt,
		HeavyJobsWaiting:      qInfo.queuedWindowHeavy,
		RunningCodingTurns:    runningCoding,
		DrainElapsedMs:        drainElapsedMs,
		ConfigVersion:         ver,
		ExecutionCaps:         c.executionCaps(isActivePhase),
		CleanupSlots:          slots,
	}
	if isManual && c.manualInfo != nil {
		at := c.manualInfo.At
		snap.StartedBy = c.manualInfo.By
		snap.StartedByName = c.manualInfo.ByName
		snap.StartedAt = &at
	}
	return snap
}

func (c *ExclusiveWindowController) publishHubWindow(ctx context.Context, snap WindowSnapshot, nowMs int64) error {
	protoPayload := snap.ToHubWindowPayload()

	var pubErr error
	if c.pub != nil {
		pubErr = c.pub.Publish(ctx, TopicHub, EventHubWindow, protoPayload)
	} else if c.store != nil {
		raw, err := stream.EncodePayload(EventHubWindow, protoPayload, "")
		if err != nil {
			pubErr = fmt.Errorf("buildq: encode hub.window: %w", err)
		} else {
			pubErr = c.store.Tx(ctx, func(w *store.Writer) error {
				_, err := w.AppendEvent(ctx, TopicHub, EventHubWindow, raw)
				return err
			})
		}
	}

	if c.onWindowEvent != nil {
		c.onWindowEvent(WindowEvent{
			State:              windowStateString(snap.ProtoState),
			Phase:              snap.Phase,
			ActiveReason:       snap.ActiveReason,
			DisplayStatus:      snap.DisplayStatus,
			Enabled:            snap.Enabled,
			Effective:          snap.Effective,
			Active:             snap.Active,
			Draining:           snap.Draining,
			Manual:             snap.Manual,
			Start:              snap.Start,
			End:                snap.End,
			StartedBy:          snap.StartedBy,
			StartedByName:      snap.StartedByName,
			StartedAt:          cloneInt64(snap.StartedAt),
			Reason:             snap.Reason,
			EndsAt:             cloneInt64(snap.EndsAt),
			NextStartAt:        cloneInt64(snap.NextStartAt),
			NextEndAt:          cloneInt64(snap.NextEndAt),
			HeavyJobsWaiting:   snap.HeavyJobsWaiting,
			RunningCodingTurns: snap.RunningCodingTurns,
			ConfigVersion:      snap.ConfigVersion,
			ExecutionCaps:      snap.ExecutionCaps,
			CleanupSlots:       snap.CleanupSlots,
			At:                 nowMs,
		})
	}
	return pubErr
}

func (c *ExclusiveWindowController) recordAudit(ctx context.Context, ev AuditEvent) error {
	if c.audit == nil {
		return nil
	}
	if c.store == nil {
		return c.audit.RecordTx(ctx, nil, ev)
	}
	return c.store.Tx(ctx, func(w *store.Writer) error {
		return c.audit.RecordTx(ctx, w, ev)
	})
}

// ---------- Schedule & Derived Cleanup Time Math ----------

// DeriveCleanupPassSlots computes the R12 window-relative clean-up and restore-drill slots from
// cfg via settings.DeriveWindowTimes (start+1h30m, start+2h30m, end+30m when enabled; 02:30/03:30/
// 05:30 when disabled).
func DeriveCleanupPassSlots(cfg settings.ExclusiveWindow) CleanupPassSlots {
	return deriveCleanupPassSlots(cfg)
}

func deriveCleanupPassSlots(cfg settings.ExclusiveWindow) CleanupPassSlots {
	derived := settings.DeriveWindowTimes(cfg)
	return CleanupPassSlots{
		NightlyCleanup: derived[settings.DerivedJobCleanupNightly],
		SundayCleanup:  derived[settings.DerivedJobCleanupSunday],
		RestoreDrill:   derived[settings.DerivedJobRestoreDrill],
		WindowEnabled:  cfg.Enabled,
		WindowStart:    cfg.Start,
		WindowEnd:      cfg.End,
	}
}

func resolveWindowLocation(tz string, hubLocal *time.Location) *time.Location {
	if hubLocal == nil {
		hubLocal = time.Local
	}
	t := strings.TrimSpace(tz)
	if t == "" || t == "hub_local" {
		return hubLocal
	}
	if loaded, err := time.LoadLocation(t); err == nil {
		return loaded
	}
	return hubLocal
}

func parseWindowClock(raw string) (hour, min int, ok bool) {
	parts := strings.Split(strings.TrimSpace(raw), ":")
	if len(parts) != 2 || len(parts[0]) != 2 || len(parts[1]) != 2 {
		return 0, 0, false
	}
	h, errH := strconv.Atoi(parts[0])
	m, errM := strconv.Atoi(parts[1])
	if errH != nil || errM != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, 0, false
	}
	return h, m, true
}

func parseWindowWeekdays(days []string) map[time.Weekday]bool {
	out := make(map[time.Weekday]bool, len(days))
	for _, raw := range days {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "mon", "monday":
			out[time.Monday] = true
		case "tue", "tuesday":
			out[time.Tuesday] = true
		case "wed", "wednesday":
			out[time.Wednesday] = true
		case "thu", "thursday":
			out[time.Thursday] = true
		case "fri", "friday":
			out[time.Friday] = true
		case "sat", "saturday":
			out[time.Saturday] = true
		case "sun", "sunday":
			out[time.Sunday] = true
		}
	}
	return out
}

func windowOccurrenceOnDay(day time.Time, startH, startM, endH, endM int, crossesMidnight bool, loc *time.Location) (startAt, endAt time.Time) {
	y, m, d := day.In(loc).Date()
	startAt = time.Date(y, m, d, startH, startM, 0, 0, loc)
	endDay := d
	if crossesMidnight {
		endDay = d + 1
	}
	endAt = time.Date(y, m, endDay, endH, endM, 0, 0, loc)
	return startAt, endAt
}

// currentWindowOccurrence reports whether nowLoc falls inside [start, end) of any configured
// exclusive window occurrence (handling midnight-crossing windows anchored to their start day).
func currentWindowOccurrence(cfg settings.ExclusiveWindow, nowLoc time.Time, loc *time.Location) (inWindow bool, startAt, endAt time.Time) {
	if !cfg.Enabled {
		return false, time.Time{}, time.Time{}
	}
	startH, startM, okS := parseWindowClock(cfg.Start)
	endH, endM, okE := parseWindowClock(cfg.End)
	if !okS || !okE {
		return false, time.Time{}, time.Time{}
	}
	startMin := startH*60 + startM
	endMin := endH*60 + endM
	if startMin == endMin {
		return false, time.Time{}, time.Time{}
	}
	days := parseWindowWeekdays(cfg.Days)
	if len(days) == 0 {
		return false, time.Time{}, time.Time{}
	}
	crossesMidnight := endMin < startMin

	if crossesMidnight {
		yesterday := nowLoc.AddDate(0, 0, -1)
		if days[yesterday.Weekday()] {
			ys, ye := windowOccurrenceOnDay(yesterday, startH, startM, endH, endM, true, loc)
			if !nowLoc.Before(ys) && nowLoc.Before(ye) {
				return true, ys, ye
			}
		}
	}
	if days[nowLoc.Weekday()] {
		ts, te := windowOccurrenceOnDay(nowLoc, startH, startM, endH, endM, crossesMidnight, loc)
		if !nowLoc.Before(ts) && nowLoc.Before(te) {
			return true, ts, te
		}
	}
	return false, time.Time{}, time.Time{}
}

// nextWindowOccurrence returns the next upcoming exclusive window [start, end) strictly after nowLoc.
func nextWindowOccurrence(cfg settings.ExclusiveWindow, nowLoc time.Time, loc *time.Location) (startAt, endAt time.Time, ok bool) {
	if !cfg.Enabled {
		return time.Time{}, time.Time{}, false
	}
	startH, startM, okS := parseWindowClock(cfg.Start)
	endH, endM, okE := parseWindowClock(cfg.End)
	if !okS || !okE {
		return time.Time{}, time.Time{}, false
	}
	startMin := startH*60 + startM
	endMin := endH*60 + endM
	if startMin == endMin {
		return time.Time{}, time.Time{}, false
	}
	days := parseWindowWeekdays(cfg.Days)
	if len(days) == 0 {
		return time.Time{}, time.Time{}, false
	}
	crossesMidnight := endMin < startMin

	for offset := 0; offset <= 8; offset++ {
		day := nowLoc.AddDate(0, 0, offset)
		if !days[day.Weekday()] {
			continue
		}
		s, e := windowOccurrenceOnDay(day, startH, startM, endH, endM, crossesMidnight, loc)
		if s.After(nowLoc) {
			return s, e, true
		}
	}
	return time.Time{}, time.Time{}, false
}

func cloneExclusiveWindow(w settings.ExclusiveWindow) settings.ExclusiveWindow {
	cp := w
	if w.Days != nil {
		cp.Days = append([]string(nil), w.Days...)
	}
	return cp
}

func cloneWindowSnapshot(s WindowSnapshot) WindowSnapshot {
	cp := s
	if s.Days != nil {
		cp.Days = append([]string(nil), s.Days...)
	}
	cp.StartedAt = cloneInt64(s.StartedAt)
	cp.EndsAt = cloneInt64(s.EndsAt)
	cp.NextStartAt = cloneInt64(s.NextStartAt)
	cp.NextEndAt = cloneInt64(s.NextEndAt)
	return cp
}

func windowStateString(s v1.WindowState) string {
	switch s {
	case v1.WindowState_WINDOW_STATE_NOT_NEEDED:
		return "not_needed_now"
	case v1.WindowState_WINDOW_STATE_DISABLED:
		return "disabled"
	case v1.WindowState_WINDOW_STATE_IDLE:
		return "idle"
	case v1.WindowState_WINDOW_STATE_SCHEDULED:
		return "scheduled"
	case v1.WindowState_WINDOW_STATE_DRAINING:
		return "draining"
	case v1.WindowState_WINDOW_STATE_ACTIVE:
		return "active"
	default:
		return "unspecified"
	}
}

func snapshotEmitKey(s WindowSnapshot) string {
	var ns, ne, sa int64
	if s.NextStartAt != nil {
		ns = *s.NextStartAt
	}
	if s.NextEndAt != nil {
		ne = *s.NextEndAt
	}
	if s.StartedAt != nil {
		sa = *s.StartedAt
	}
	return fmt.Sprintf("%s|%d|%s|%t|%t|%t|%t|%t|%s|%s|%s|%s|%d|%d|%d|%d|%d",
		s.Phase,
		int32(s.ProtoState),
		s.ActiveReason,
		s.Enabled,
		s.Effective,
		s.Active,
		s.Draining,
		s.Manual,
		s.Start,
		s.End,
		strings.Join(s.Days, ","),
		s.StartedBy,
		sa,
		ns,
		ne,
		s.HeavyJobsWaiting,
		s.ConfigVersion,
	)
}
