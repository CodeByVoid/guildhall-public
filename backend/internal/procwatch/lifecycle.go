package procwatch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/mempressure"
)

// Compile-time port assertions ensuring zero-glue wiring with mempressure and procwatch Watcher.
var (
	_ mempressure.IdleExecutorStopper = (*LifecycleManager)(nil)
	_ ExecutorSource                  = (*LifecycleManager)(nil)
)

// Sentinel errors returned by LifecycleManager.
var (
	ErrExecutorNotFound = errors.New("procwatch: executor not found")
	ErrExecutorBusy     = errors.New("procwatch: executor is busy running a turn")
	ErrNoResumeHook     = errors.New("procwatch: executor has no resume hook")
)

// ExecutorState describes the lifecycle state of a managed executor session.
type ExecutorState string

const (
	ExecutorStateRunning    ExecutorState = "running"
	ExecutorStateIdle       ExecutorState = "idle"
	ExecutorStateHibernated ExecutorState = "hibernated"
	ExecutorStateStopped    ExecutorState = "stopped"
)

// ResumeResult is returned by an executor's Resume hook when reviving a hibernated session
// via --resume (Claude Code), thread/resume (Codex), or backend reconnect (Hermes/ACP).
type ResumeResult struct {
	PID       int
	PGID      int
	SessionID string
	Slot      int
}

// ExecutorSpec registers one executor session with LifecycleManager.
type ExecutorSpec struct {
	ID        string // optional; auto-generated exec_<ulid> when empty
	Kind      string // claudecode | codex | hermes | acp (aliases normalized)
	Backend   string // display backend for AdminService.ListExecutors (e.g. "claude_code", "acp:gemini")
	Profile   string // coordinator | coder | reporter | executor
	OrgID     string
	ThreadID  string
	TurnID    string // non-empty => starts Running; empty => starts Idle
	SessionID string // preserved across hibernation for --resume / thread/resume
	PID       int
	PGID      int // defaults to PID when <= 0
	Slot      int
	RSSBytes  int64
	StartedAt time.Time
	IdleSince *time.Time

	// Lifecycle hooks (all optional; invoked outside internal mutex).
	Hibernate func(ctx context.Context) error
	Resume    func(ctx context.Context, sessionID string) (ResumeResult, error)
	Stop      func(ctx context.Context, reason string) error
}

// ExecutorSnapshot is an immutable point-in-time view of one managed executor session.
type ExecutorSnapshot struct {
	ID           string
	Kind         string
	Backend      string
	Profile      string
	OrgID        string
	ThreadID     string
	TurnID       string
	SessionID    string
	PID          int
	PGID         int
	Slot         int
	RSSBytes     int64
	StartedAt    time.Time
	LastActiveAt time.Time
	IdleSince    *time.Time
	State        ExecutorState
}

// InventorySnapshot is the live executor inventory exposed to P18, AdminService.GetHubStatus,
// and AdminService.ListExecutors (WP-130). All caps come strictly from limits.Caps.
type InventorySnapshot struct {
	Executors       []ExecutorSnapshot // live (running + idle) executors, sorted deterministically
	HermesLive      int
	HermesCap       int
	ExecutorsLive   int // total live coding executors (claudecode + codex + acp)
	ExecutorsCap    int
	ClaudeLive      int
	ClaudeCap       int
	CodexLive       int
	CodexCap        int
	ACPLive         int
	ACPCap          int
	BusyCount       int
	IdleCount       int
	HibernatedCount int
}

// LifecycleOptions configures LifecycleManager. All caps and idle timeouts come strictly from Caps.
type LifecycleOptions struct {
	Caps           limits.Caps
	ReaperInterval time.Duration // default DefaultReaperInterval (15 s)
	Adapters       []IdleAdapter
	Audit          AuditSink
	Metrics        Metrics
	Now            func() time.Time
	Logger         *slog.Logger
}

type managedExecutor struct {
	id           string
	kind         string
	backend      string
	profile      string
	orgID        string
	threadID     string
	turnID       string
	sessionID    string
	pid          int
	pgid         int
	slot         int
	rssBytes     int64
	startedAt    time.Time
	lastActiveAt time.Time
	idleSince    *time.Time
	state        ExecutorState
	inFlightOp   bool // true while Hibernate/Resume/Stop hook is executing unlocked

	hibernateFn func(ctx context.Context) error
	resumeFn    func(ctx context.Context, sessionID string) (ResumeResult, error)
	stopFn      func(ctx context.Context, reason string) error
}

// LifecycleManager tracks live and hibernated executor sessions across Claude Code, Codex, Hermes,
// and ACP, runs the profile-driven idle reaper (R19: 2/5/10 min coding, 2/10/15 min Codex,
// 5/15/15 min Hermes from limits.Caps), serves immediate StopIdleExecutors for memory guard Warn,
// and exposes live inventory snapshots for P18 / GetHubStatus / ListExecutors and procwatch.
type LifecycleManager struct {
	caps           limits.Caps
	reaperInterval time.Duration
	audit          AuditSink
	metrics        Metrics
	now            func() time.Time
	log            *slog.Logger

	mu        sync.Mutex
	executors map[string]*managedExecutor
	adapters  []IdleAdapter
}

// NewLifecycleManager constructs a LifecycleManager whose caps and idle timeouts come exclusively
// from opts.Caps (Master Plan R19, Part 21.5, Dev Plan §19.1 R19.3).
func NewLifecycleManager(opts LifecycleOptions) (*LifecycleManager, error) {
	if opts.Caps.Name() == "" {
		return nil, errors.New("procwatch: valid limits.Caps is required")
	}
	reaperInterval := opts.ReaperInterval
	if reaperInterval <= 0 {
		reaperInterval = DefaultReaperInterval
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
	return &LifecycleManager{
		caps:           opts.Caps,
		reaperInterval: reaperInterval,
		audit:          aud,
		metrics:        met,
		now:            nowFn,
		log:            logger,
		executors:      make(map[string]*managedExecutor),
		adapters:       append([]IdleAdapter(nil), opts.Adapters...),
	}, nil
}

// Caps returns the immutable hub profile limits.Caps governing this manager.
func (m *LifecycleManager) Caps() limits.Caps { return m.caps }

// RegisterAdapter attaches an IdleAdapter (such as *claudecode.Adapter, *codex.Adapter, or
// *hermes.Adapter) so ReapIdle and StopIdleExecutors coordinate adapter-managed pools too.
func (m *LifecycleManager) RegisterAdapter(a IdleAdapter) {
	if a == nil {
		return
	}
	m.mu.Lock()
	m.adapters = append(m.adapters, a)
	m.mu.Unlock()
}

// IdleTimeoutFor returns the profile-configured idle stop timeout for kind strictly from limits.Caps
// (Master Plan R19: Claude/ACP 2/5/10 min, Codex 2/10/15 min, Hermes 5/15/15 min).
func (m *LifecycleManager) IdleTimeoutFor(kind string) time.Duration {
	switch normalizeExecutorKind(kind) {
	case adapters.KindClaudeCode:
		return m.caps.ClaudeIdleStop()
	case adapters.KindACP:
		return m.caps.ACPIdleStop()
	case adapters.KindCodex:
		return m.caps.CodexIdleStop()
	case adapters.KindHermes:
		return m.caps.HermesIdleStop()
	default:
		return m.caps.ClaudeIdleStop()
	}
}

// Register adds or updates a live executor session in the lifecycle registry.
func (m *LifecycleManager) Register(spec ExecutorSpec) (ExecutorSnapshot, error) {
	kind := normalizeExecutorKind(spec.Kind)
	if kind == "" {
		return ExecutorSnapshot{}, errors.New("procwatch: executor kind is required")
	}
	now := m.now()
	id := strings.TrimSpace(spec.ID)
	if id == "" {
		id = "exec_" + ulid.Make().String()
	}
	backend := strings.TrimSpace(spec.Backend)
	if backend == "" {
		backend = displayBackendForKind(kind)
	}
	startedAt := spec.StartedAt
	if startedAt.IsZero() {
		startedAt = now
	}
	pgid := spec.PGID
	if pgid <= 0 && spec.PID > 0 {
		pgid = spec.PID
	}
	state := ExecutorStateIdle
	var idleSince *time.Time
	if strings.TrimSpace(spec.TurnID) != "" {
		state = ExecutorStateRunning
	} else {
		if spec.IdleSince != nil {
			t := *spec.IdleSince
			idleSince = &t
		} else {
			t := now
			idleSince = &t
		}
	}

	e := &managedExecutor{
		id:           id,
		kind:         kind,
		backend:      backend,
		profile:      strings.TrimSpace(spec.Profile),
		orgID:        strings.TrimSpace(spec.OrgID),
		threadID:     strings.TrimSpace(spec.ThreadID),
		turnID:       strings.TrimSpace(spec.TurnID),
		sessionID:    strings.TrimSpace(spec.SessionID),
		pid:          spec.PID,
		pgid:         pgid,
		slot:         spec.Slot,
		rssBytes:     spec.RSSBytes,
		startedAt:    startedAt,
		lastActiveAt: now,
		idleSince:    idleSince,
		state:        state,
		hibernateFn:  spec.Hibernate,
		resumeFn:     spec.Resume,
		stopFn:       spec.Stop,
	}

	m.mu.Lock()
	m.executors[id] = e
	snap := e.snapshot()
	m.mu.Unlock()
	return snap, nil
}

// Unregister removes an executor from the registry.
func (m *LifecycleManager) Unregister(id string) {
	m.mu.Lock()
	delete(m.executors, id)
	m.mu.Unlock()
}

// MarkBusy marks an existing live executor as actively running turnID so it cannot be reaped.
func (m *LifecycleManager) MarkBusy(id, turnID string) error {
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.executors[id]
	if !ok {
		return ErrExecutorNotFound
	}
	if e.state == ExecutorStateHibernated || e.state == ExecutorStateStopped {
		return fmt.Errorf("procwatch: executor %s is %s; resume before marking busy", id, e.state)
	}
	e.state = ExecutorStateRunning
	e.turnID = strings.TrimSpace(turnID)
	e.idleSince = nil
	e.lastActiveAt = now
	return nil
}

// MarkIdle marks an existing executor as idle starting at Now() so the idle reaper can hibernate
// it once IdleTimeoutFor(kind) elapses.
func (m *LifecycleManager) MarkIdle(id string) error {
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.executors[id]
	if !ok {
		return ErrExecutorNotFound
	}
	if e.state == ExecutorStateHibernated || e.state == ExecutorStateStopped {
		return nil
	}
	e.state = ExecutorStateIdle
	e.turnID = ""
	t := now
	e.idleSince = &t
	e.lastActiveAt = now
	return nil
}

// Touch refreshes an executor's last-active timestamp (and resets its idle timer if idle).
func (m *LifecycleManager) Touch(id string) error {
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.executors[id]
	if !ok {
		return ErrExecutorNotFound
	}
	e.lastActiveAt = now
	if e.state == ExecutorStateIdle {
		t := now
		e.idleSince = &t
	}
	return nil
}

// UpdateRSS updates the latest sampled resident memory footprint of an executor.
func (m *LifecycleManager) UpdateRSS(id string, rssBytes int64) {
	m.mu.Lock()
	if e, ok := m.executors[id]; ok && rssBytes >= 0 {
		e.rssBytes = rssBytes
	}
	m.mu.Unlock()
}

// Get returns the current snapshot for executor id.
func (m *LifecycleManager) Get(id string) (ExecutorSnapshot, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.executors[id]
	if !ok {
		return ExecutorSnapshot{}, false
	}
	return e.snapshot(), true
}

// Hibernate stops an idle executor process while preserving its SessionID so subsequent turns
// resume cleanly via --resume / thread/resume. Refuses while the executor is busy.
func (m *LifecycleManager) Hibernate(ctx context.Context, id, reason string) error {
	if reason == "" {
		reason = "hibernate"
	}
	m.mu.Lock()
	e, ok := m.executors[id]
	if !ok {
		m.mu.Unlock()
		return ErrExecutorNotFound
	}
	if e.state == ExecutorStateRunning || e.turnID != "" {
		m.mu.Unlock()
		return ErrExecutorBusy
	}
	if e.state == ExecutorStateHibernated || e.state == ExecutorStateStopped || e.inFlightOp {
		m.mu.Unlock()
		return nil
	}
	e.inFlightOp = true
	hibFn := e.hibernateFn
	stopFn := e.stopFn
	snap := e.snapshot()
	m.mu.Unlock()

	var hookErr error
	if hibFn != nil {
		hookErr = hibFn(ctx)
	} else if stopFn != nil {
		hookErr = stopFn(ctx, reason)
	}

	m.mu.Lock()
	e.inFlightOp = false
	if hookErr == nil {
		e.state = ExecutorStateHibernated
		e.pid = 0
		e.pgid = 0
		e.rssBytes = 0
		e.turnID = ""
		e.idleSince = nil
	}
	m.mu.Unlock()

	if hookErr != nil {
		return fmt.Errorf("procwatch: hibernate executor %s: %w", id, hookErr)
	}

	_ = m.audit.Record(ctx, AuditEvent{
		Action: AuditActionProcessStopped,
		Target: firstNonEmpty(snap.ThreadID, snap.ID),
		Details: map[string]any{
			"executor_id": snap.ID,
			"kind":        snap.Kind,
			"backend":     snap.Backend,
			"org_id":      snap.OrgID,
			"thread_id":   snap.ThreadID,
			"session_id":  snap.SessionID,
			"reason":      reason,
			"hibernated":  true,
		},
	})
	return nil
}

// Resume revives a hibernated executor session by invoking its Resume hook with the preserved
// SessionID (e.g. Claude Code --resume <session_id> or Codex thread/resume), updating its live
// PID/PGID and marking it Running (when turnID != "") or Idle.
func (m *LifecycleManager) Resume(ctx context.Context, id, turnID string) (ExecutorSnapshot, error) {
	m.mu.Lock()
	e, ok := m.executors[id]
	if !ok {
		m.mu.Unlock()
		return ExecutorSnapshot{}, ErrExecutorNotFound
	}
	if e.state == ExecutorStateRunning || e.state == ExecutorStateIdle {
		if strings.TrimSpace(turnID) != "" {
			e.state = ExecutorStateRunning
			e.turnID = strings.TrimSpace(turnID)
			e.idleSince = nil
			e.lastActiveAt = m.now()
		}
		snap := e.snapshot()
		m.mu.Unlock()
		return snap, nil
	}
	if e.inFlightOp {
		m.mu.Unlock()
		return ExecutorSnapshot{}, fmt.Errorf("procwatch: executor %s has an operation in flight", id)
	}
	if e.resumeFn == nil {
		m.mu.Unlock()
		return ExecutorSnapshot{}, ErrNoResumeHook
	}
	e.inFlightOp = true
	resumeFn := e.resumeFn
	sessionID := e.sessionID
	m.mu.Unlock()

	res, err := resumeFn(ctx, sessionID)
	now := m.now()

	m.mu.Lock()
	e.inFlightOp = false
	if err != nil {
		m.mu.Unlock()
		return ExecutorSnapshot{}, fmt.Errorf("procwatch: resume executor %s: %w", id, err)
	}
	e.pid = res.PID
	if res.PGID > 0 {
		e.pgid = res.PGID
	} else {
		e.pgid = res.PID
	}
	if strings.TrimSpace(res.SessionID) != "" {
		e.sessionID = strings.TrimSpace(res.SessionID)
	}
	if res.Slot > 0 {
		e.slot = res.Slot
	}
	e.startedAt = now
	e.lastActiveAt = now
	if strings.TrimSpace(turnID) != "" {
		e.state = ExecutorStateRunning
		e.turnID = strings.TrimSpace(turnID)
		e.idleSince = nil
	} else {
		e.state = ExecutorStateIdle
		e.turnID = ""
		t := now
		e.idleSince = &t
	}
	snap := e.snapshot()
	m.mu.Unlock()

	_ = m.audit.Record(ctx, AuditEvent{
		Action: AuditActionProcessStarted,
		Target: firstNonEmpty(snap.ThreadID, snap.ID),
		Details: map[string]any{
			"executor_id": snap.ID,
			"kind":        snap.Kind,
			"backend":     snap.Backend,
			"org_id":      snap.OrgID,
			"thread_id":   snap.ThreadID,
			"session_id":  snap.SessionID,
			"pid":         snap.PID,
			"resumed":     true,
		},
	})
	return snap, nil
}

// StopExecutor forcibly stops an executor (backing AdminService.StopExecutor) and audits the action.
func (m *LifecycleManager) StopExecutor(ctx context.Context, id, actor, reason string) error {
	if reason == "" {
		reason = "admin_stop"
	}
	m.mu.Lock()
	e, ok := m.executors[id]
	if !ok {
		m.mu.Unlock()
		return ErrExecutorNotFound
	}
	if e.state == ExecutorStateStopped || e.inFlightOp {
		m.mu.Unlock()
		return nil
	}
	e.inFlightOp = true
	stopFn := e.stopFn
	hibFn := e.hibernateFn
	snap := e.snapshot()
	m.mu.Unlock()

	var hookErr error
	if stopFn != nil {
		hookErr = stopFn(ctx, reason)
	} else if hibFn != nil {
		hookErr = hibFn(ctx)
	}

	m.mu.Lock()
	e.inFlightOp = false
	if hookErr == nil {
		e.state = ExecutorStateStopped
		e.pid = 0
		e.pgid = 0
		e.rssBytes = 0
		e.turnID = ""
		e.idleSince = nil
	}
	m.mu.Unlock()

	if hookErr != nil {
		return fmt.Errorf("procwatch: stop executor %s: %w", id, hookErr)
	}
	_ = m.audit.Record(ctx, AuditEvent{
		Actor:  actor,
		Action: AuditActionProcessStopped,
		Target: firstNonEmpty(snap.ThreadID, snap.ID),
		Details: map[string]any{
			"executor_id": snap.ID,
			"kind":        snap.Kind,
			"backend":     snap.Backend,
			"reason":      reason,
		},
	})
	return nil
}

// ReapIdle hibernates every tracked executor that has been idle for at least IdleTimeoutFor(kind)
// (derived strictly from limits.Caps: 2/5/10 min coding, 2/10/15 min Codex, 5/15/15 min Hermes)
// and invokes StopIdle on every registered IdleAdapter. Running/busy executors are NEVER touched.
func (m *LifecycleManager) ReapIdle(ctx context.Context) int {
	now := m.now()
	type victim struct {
		id string
	}
	var victims []victim
	var adaps []IdleAdapter

	m.mu.Lock()
	for _, e := range m.executors {
		if e.state != ExecutorStateIdle || e.turnID != "" || e.inFlightOp || e.idleSince == nil {
			continue
		}
		timeout := m.IdleTimeoutFor(e.kind)
		if timeout > 0 && now.Sub(*e.idleSince) >= timeout {
			victims = append(victims, victim{id: e.id})
		}
	}
	adaps = append(adaps, m.adapters...)
	m.mu.Unlock()

	stopped := 0
	for _, v := range victims {
		if err := m.Hibernate(ctx, v.id, "idle"); err != nil {
			if !errors.Is(err, ErrExecutorBusy) && !errors.Is(err, ErrExecutorNotFound) {
				m.log.Warn("procwatch: idle hibernate failed", "executor_id", v.id, "err", err)
			}
			continue
		}
		stopped++
	}
	for _, a := range adaps {
		timeout := m.IdleTimeoutFor(a.Kind())
		if timeout > 0 {
			stopped += a.StopIdle(ctx, timeout)
		}
	}
	return stopped
}

// StopIdleExecutors immediately hibernates/stops ALL currently idle executors (olderThan = 0)
// without touching any busy/running executor. Used by mempressure.ActionController on Warn/Critical
// and by the exclusive heavy-job window.
func (m *LifecycleManager) StopIdleExecutors(ctx context.Context) int {
	var ids []string
	var adaps []IdleAdapter

	m.mu.Lock()
	for _, e := range m.executors {
		if e.state == ExecutorStateIdle && e.turnID == "" && !e.inFlightOp {
			ids = append(ids, e.id)
		}
	}
	adaps = append(adaps, m.adapters...)
	m.mu.Unlock()

	stopped := 0
	for _, id := range ids {
		if err := m.Hibernate(ctx, id, "memory_guard"); err != nil {
			if !errors.Is(err, ErrExecutorBusy) && !errors.Is(err, ErrExecutorNotFound) {
				m.log.Warn("procwatch: memory_guard hibernate failed", "executor_id", id, "err", err)
			}
			continue
		}
		stopped++
	}
	for _, a := range adaps {
		stopped += a.StopIdle(ctx, 0)
	}
	return stopped
}

// RunReaper runs the background idle reaper loop on ReaperInterval until ctx is cancelled.
func (m *LifecycleManager) RunReaper(ctx context.Context) {
	ticker := time.NewTicker(m.reaperInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.ReapIdle(ctx)
		}
	}
}

// ActiveExecutors returns all live executors with a valid PID for process-tree monitoring.
func (m *LifecycleManager) ActiveExecutors() []TrackedExecutor {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]TrackedExecutor, 0, len(m.executors))
	for _, e := range m.executors {
		if (e.state != ExecutorStateRunning && e.state != ExecutorStateIdle) || e.pid <= 0 {
			continue
		}
		pgid := e.pgid
		if pgid <= 0 {
			pgid = e.pid
		}
		out = append(out, TrackedExecutor{
			ID:       e.id,
			Kind:     e.kind,
			Backend:  e.backend,
			ThreadID: e.threadID,
			TurnID:   e.turnID,
			PID:      e.pid,
			PGID:     pgid,
		})
	}
	slices.SortFunc(out, func(a, b TrackedExecutor) int {
		if c := strings.Compare(a.Kind, b.Kind); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

// Inventory returns a consistent live inventory snapshot for P18 and AdminService.GetHubStatus (WP-130).
func (m *LifecycleManager) Inventory() InventorySnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()

	inv := InventorySnapshot{
		HermesCap:    m.caps.HermesProcesses(),
		ExecutorsCap: m.caps.ExecutorProcessesTotal(),
		ClaudeCap:    m.caps.ClaudeProcesses(),
		CodexCap:     m.caps.CodexProcesses(),
		ACPCap:       m.caps.ACPProcesses(),
	}

	for _, e := range m.executors {
		switch e.state {
		case ExecutorStateHibernated:
			inv.HibernatedCount++
			continue
		case ExecutorStateStopped:
			continue
		case ExecutorStateRunning:
			inv.BusyCount++
		case ExecutorStateIdle:
			inv.IdleCount++
		}
		inv.Executors = append(inv.Executors, e.snapshot())
		switch e.kind {
		case adapters.KindHermes:
			inv.HermesLive++
		case adapters.KindClaudeCode:
			inv.ClaudeLive++
			inv.ExecutorsLive++
		case adapters.KindCodex:
			inv.CodexLive++
			inv.ExecutorsLive++
		case adapters.KindACP:
			inv.ACPLive++
			inv.ExecutorsLive++
		}
	}

	slices.SortFunc(inv.Executors, func(a, b ExecutorSnapshot) int {
		if c := strings.Compare(a.Kind, b.Kind); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return inv
}

// ProtoExecutors converts the current live executor inventory into protobuf v1.Executor messages
// for AdminService.ListExecutors (admin.proto).
func (m *LifecycleManager) ProtoExecutors() []*v1.Executor {
	inv := m.Inventory()
	out := make([]*v1.Executor, 0, len(inv.Executors))
	for _, e := range inv.Executors {
		pe := &v1.Executor{
			Id:        e.ID,
			Backend:   e.Backend,
			Profile:   e.Profile,
			Pid:       int32(e.PID),
			TurnId:    e.TurnID,
			ThreadId:  e.ThreadID,
			RssBytes:  e.RSSBytes,
			StartedAt: e.StartedAt.UTC().UnixMilli(),
			Slot:      int32(e.Slot),
		}
		if e.IdleSince != nil {
			pe.IdleSince = proto.Int64(e.IdleSince.UTC().UnixMilli())
		}
		out = append(out, pe)
	}
	return out
}

func (e *managedExecutor) snapshot() ExecutorSnapshot {
	snap := ExecutorSnapshot{
		ID:           e.id,
		Kind:         e.kind,
		Backend:      e.backend,
		Profile:      e.profile,
		OrgID:        e.orgID,
		ThreadID:     e.threadID,
		TurnID:       e.turnID,
		SessionID:    e.sessionID,
		PID:          e.pid,
		PGID:         e.pgid,
		Slot:         e.slot,
		RSSBytes:     e.rssBytes,
		StartedAt:    e.startedAt,
		LastActiveAt: e.lastActiveAt,
		State:        e.state,
	}
	if e.idleSince != nil {
		t := *e.idleSince
		snap.IdleSince = &t
	}
	return snap
}

func normalizeExecutorKind(raw string) string {
	k := strings.ToLower(strings.TrimSpace(raw))
	switch k {
	case adapters.KindClaudeCode, "claude_code", "claude":
		return adapters.KindClaudeCode
	case adapters.KindCodex, "codex_app_server":
		return adapters.KindCodex
	case adapters.KindHermes:
		return adapters.KindHermes
	case adapters.KindACP:
		return adapters.KindACP
	default:
		if strings.HasPrefix(k, "acp:") {
			return adapters.KindACP
		}
		if strings.HasPrefix(k, "hermes:") {
			return adapters.KindHermes
		}
		return k
	}
}

func displayBackendForKind(kind string) string {
	switch kind {
	case adapters.KindClaudeCode:
		return "claude_code"
	case adapters.KindCodex:
		return "codex"
	case adapters.KindHermes:
		return "hermes"
	case adapters.KindACP:
		return "acp"
	default:
		return kind
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
