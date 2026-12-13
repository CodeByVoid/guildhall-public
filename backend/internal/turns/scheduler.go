package turns

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/disk"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/locks"
	"github.com/CodeByVoid/guildhall/backend/internal/mempressure"
	"github.com/CodeByVoid/guildhall/backend/internal/relay"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// Compile-time interface assertions: *Scheduler plugs directly into internal/relay with zero glue.
var (
	_ relay.TurnScheduler       = (*Scheduler)(nil)
	_ relay.ActiveTurnInspector = (*Scheduler)(nil)
)

// waitEntry represents one thread turn or non-thread run waiting for admission.
type waitEntry struct {
	key         string // "thread:<id>" or "run:<id>"
	isRun       bool
	threadID    string
	runID       string
	runReq      *RunRequest
	runDone     chan RunOutcome
	priority    PriorityClass
	backend     string
	profile     string
	projectID   string
	orgID       string
	initiatorID string
	writesTree  bool
	isReporter  bool
	conflict    string
	enqueuedAt  time.Time
	orderSeq    uint64

	// Last emitted waiting state for deduplicating `turn.waiting` events.
	emitted        bool
	lastReason     string
	lastNAhead     int
	lastEtaAt      *int64
	lastWinStart   string
	lastWinEnd     string
	lastWinStartAt *int64
	lastWinEndAt   *int64
	lastStartedBy  string
	lastActionKey  string
	lastExpectedS  *int64
}

type waitingEmit struct {
	threadID string
	detail   *v1.TurnWaiting
	summary  WaitingTurnSummary
}

// activeTurn tracks one live turn or run from reservation through terminal persistence.
type activeTurn struct {
	turnID      string
	runID       string
	isRun       bool
	threadID    string
	projectID   string
	orgID       string
	initiatorID string
	backend     string
	profile     string
	model       string
	effort      string
	accountID   string
	startedAt   time.Time
	grant       slotGrant
	runDone     chan RunOutcome

	// Wait-metric tracking for C4 `guildhall_turn_wait_seconds` and `guildhall_turn_wait_eta_error_seconds`.
	waitedReason string
	waitedSince  time.Time
	shownEtaAt   *int64

	// Mutable fields protected by at.mu (always acquired AFTER s.mu if nested, or standalone).
	mu             sync.Mutex
	state          State
	cosenderIDs    []string
	mergedSeqs     []int64
	handle         adapters.TurnHandle
	hasHandle      bool
	adapter        adapters.Adapter
	token          secrets.Secret
	lockResource   string
	fencingToken   int64
	lockHeld       bool
	stopRequested  bool
	stopReason     string
	stoppedBy      string
	forcedEndState State
	cancelCtx      context.CancelFunc
}

func (a *activeTurn) snapshotState() (State, []string, adapters.TurnHandle, bool, adapters.Adapter) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.state, slices.Clone(a.cosenderIDs), a.handle, a.hasHandle, a.adapter
}

// Scheduler coordinates per-thread turn execution, profile-capped slot pools, priority admission,
// branch locks, inactivity/duration guards, per-turn MCP tokens, V6 nullable budgets, and the
// exclusive-window / memory-guard coding-turn pause gate (Master Plan Part 20 C4, WP-102).
type Scheduler struct {
	cfg    Config
	deps   Deps
	clock  Clock
	log    *slog.Logger
	m      Metrics
	tokens *TokenStore

	baseCtx    context.Context
	baseCancel context.CancelFunc
	wg         sync.WaitGroup

	// admitMu serializes admission passes so turn.waiting and turn.started events never interleave out of order.
	// Lock order invariant: admitMu -> mu (NEVER mu -> admitMu). mu is NEVER held across DB/adapter/lock I/O.
	admitMu sync.Mutex

	mu               sync.Mutex
	closed           bool
	pools            *slotPools
	eta              *etaTracker
	nextOrderSeq     uint64
	waitQueue        []*waitEntry
	waitByKey        map[string]*waitEntry
	runningByThread  map[string]*activeTurn
	runningByTurn    map[string]*activeTurn
	runningByRun     map[string]*activeTurn
	resumeNotes      map[string]string // threadID -> operator Continue note (PII-free)
	codingPause      CodingPauseState
	memLevel         mempressure.Level
	memExpectedSec   int64
	memCritStart     time.Time
	diskLevel        disk.Level
	diskUsedPct      int
	killSwitchScopes map[string]bool // "all" or projectID -> active
	batchClaimer     BatchClaimer

	wakeCh  chan struct{}
	started atomic.Bool
}

// New constructs a turn Scheduler configured strictly by cfg.Caps (`limits.Caps`).
func New(cfg Config, deps Deps) (*Scheduler, error) {
	if deps.Store == nil {
		return nil, errors.New("turns: store is required")
	}
	cfg = cfg.withDefaults()

	clk := deps.Clock
	if clk == nil {
		clk = realClock{now: deps.Now}
	}
	logger := deps.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	metricsRec := deps.Metrics
	if metricsRec == nil {
		metricsRec = nopMetrics{}
	}
	perms := deps.Permissions
	if perms == nil && deps.Policy != nil {
		perms = PolicyPermissionResolver{Engine: deps.Policy}
	}

	baseCtx, baseCancel := context.WithCancel(context.Background())
	pools := newSlotPools(cfg.Caps, cfg.MemberTurnsPerInitiator)
	pools.recordMetrics(metricsRec)

	s := &Scheduler{
		cfg:              cfg,
		deps:             deps,
		clock:            clk,
		log:              logger,
		m:                metricsRec,
		tokens:           NewTokenStore(perms, deps.Audit, clk),
		baseCtx:          baseCtx,
		baseCancel:       baseCancel,
		pools:            pools,
		eta:              newETATracker(DefaultETASampleWindow, DefaultETAMinSamples),
		waitByKey:        make(map[string]*waitEntry),
		runningByThread:  make(map[string]*activeTurn),
		runningByTurn:    make(map[string]*activeTurn),
		runningByRun:     make(map[string]*activeTurn),
		resumeNotes:      make(map[string]string),
		killSwitchScopes: make(map[string]bool),
		batchClaimer:     deps.BatchClaimer,
		wakeCh:           make(chan struct{}, 1),
	}
	return s, nil
}

// Start launches the background periodic admission loop (Master Plan C4 `turns.admission_tick` = 1 s).
// Safe to call once; Offer/StartRun/guard updates also drive admission synchronously even before Start.
func (s *Scheduler) Start(ctx context.Context) {
	if !s.started.CompareAndSwap(false, true) {
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		ticker := time.NewTicker(s.cfg.AdmissionTick)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-s.baseCtx.Done():
				return
			case <-s.wakeCh:
				s.runAdmissionPass(s.baseCtx)
			case <-ticker.C:
				s.runAdmissionPass(s.baseCtx)
			}
		}
	}()
}

// Close stops admission, interrupts all active turns cleanly, revokes all MCP tokens, and waits
// for all turn supervisor goroutines to finish or ctx to expire.
func (s *Scheduler) Close(ctx context.Context) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	activeList := make([]*activeTurn, 0, len(s.runningByTurn)+len(s.runningByRun))
	for _, at := range s.runningByTurn {
		activeList = append(activeList, at)
	}
	for _, at := range s.runningByRun {
		activeList = append(activeList, at)
	}
	// Fail any queued non-thread runs cleanly so callers awaiting RunHandle.Done never hang.
	var pendingRuns []*waitEntry
	for _, w := range s.waitQueue {
		if w.isRun && w.runDone != nil {
			pendingRuns = append(pendingRuns, w)
		}
	}
	s.waitQueue = nil
	s.waitByKey = make(map[string]*waitEntry)
	s.mu.Unlock()

	for _, w := range pendingRuns {
		select {
		case w.runDone <- RunOutcome{RunID: w.runID, State: StateStopped, EndReason: EndReasonHubShutdown, Err: ErrSchedulerClosed}:
		default:
		}
		close(w.runDone)
	}

	for _, at := range activeList {
		s.requestStopTurn(ctx, at, StateStopped, EndReasonHubShutdown, "system")
	}

	s.baseCancel()

	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// SetBatchClaimer injects or replaces the BatchClaimer (for circular relay <-> turns wiring).
func (s *Scheduler) SetBatchClaimer(c BatchClaimer) {
	s.mu.Lock()
	s.batchClaimer = c
	s.mu.Unlock()
}

// Caps returns the immutable limits.Caps governing this scheduler.
func (s *Scheduler) Caps() limits.Caps { return s.cfg.Caps }

// TokenStore returns the underlying per-turn MCP TokenStore.
func (s *Scheduler) TokenStore() *TokenStore { return s.tokens }

// VerifyTurnToken verifies a 32-byte per-turn MCP bearer token (WP-105 MCP server).
func (s *Scheduler) VerifyTurnToken(ctx context.Context, rawToken string) (TurnTokenBinding, error) {
	return s.tokens.VerifyTurnToken(ctx, rawToken)
}

// BuildqTurnVerifier returns a buildq.TurnTokenVerifier backed by this scheduler's active turn
// tokens for WP-022 `guild-shim` authentication.
func (s *Scheduler) BuildqTurnVerifier() buildq.TurnTokenVerifier {
	return BuildqTurnVerifier{Tokens: s.tokens}
}

// ---------- relay.TurnScheduler & relay.ActiveTurnInspector ----------

// Offer implements relay.TurnScheduler.Offer. It notifies the scheduler that threadID has queued
// messages ready for admission, runs an immediate admission pass, and returns whether a turn started
// or the current waiting reason.
func (s *Scheduler) Offer(ctx context.Context, req relay.OfferRequest) (relay.OfferResult, error) {
	threadID := strings.TrimSpace(req.ThreadID)
	if threadID == "" {
		return relay.OfferResult{}, errInvalidArg("thread_id is required")
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return relay.OfferResult{}, ErrSchedulerClosed
	}
	if _, live := s.runningByThread[threadID]; live {
		s.mu.Unlock()
		return relay.OfferResult{Started: false}, nil
	}
	s.mu.Unlock()

	tr, found, err := s.loadThread(ctx, threadID)
	if err != nil {
		return relay.OfferResult{}, err
	}
	if !found {
		return relay.OfferResult{}, ErrThreadNotFound
	}
	stLower := strings.ToLower(strings.TrimSpace(tr.status))
	if stLower == "interrupted" {
		return relay.OfferResult{Started: false, WaitingReason: WaitReasonInterrupted}, nil
	}
	if stLower == "archived" {
		return relay.OfferResult{Started: false}, nil
	}

	head, hasQueued, err := s.loadHeadQueuedMessage(ctx, threadID)
	if err != nil {
		return relay.OfferResult{}, err
	}
	if !hasQueued || head.redLine {
		return relay.OfferResult{Started: false}, nil
	}

	backend, profile := s.resolveCandidateBackend(ctx, tr)
	priority := PriorityMember
	isReporter := false
	if backend == adapters.KindHermes && profile == "reporter" {
		priority = PriorityReporter
		isReporter = true
	}

	enqueuedAt := s.clock.Now().UTC()
	if head.createdAt > 0 {
		headTime := time.UnixMilli(head.createdAt).UTC()
		if !headTime.After(enqueuedAt) {
			enqueuedAt = headTime
		}
	}

	key := "thread:" + threadID
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return relay.OfferResult{}, ErrSchedulerClosed
	}
	if _, live := s.runningByThread[threadID]; live {
		s.mu.Unlock()
		return relay.OfferResult{Started: false}, nil
	}
	if existing, ok := s.waitByKey[key]; ok {
		existing.backend = backend
		existing.profile = profile
		existing.priority = priority
		existing.isReporter = isReporter
		existing.initiatorID = head.senderID
		existing.writesTree = tr.isCodeThread() || isCodingTurn(backend, profile)
		if req.ConflictHint != "" {
			existing.conflict = req.ConflictHint
		}
	} else {
		s.nextOrderSeq++
		entry := &waitEntry{
			key:         key,
			threadID:    threadID,
			priority:    priority,
			backend:     backend,
			profile:     profile,
			projectID:   tr.projectID,
			orgID:       firstNonEmpty(tr.orgID, s.cfg.DefaultOrgID),
			initiatorID: head.senderID,
			writesTree:  tr.isCodeThread() || isCodingTurn(backend, profile),
			isReporter:  isReporter,
			conflict:    req.ConflictHint,
			enqueuedAt:  enqueuedAt,
			orderSeq:    s.nextOrderSeq,
		}
		s.waitQueue = append(s.waitQueue, entry)
		s.waitByKey[key] = entry
	}
	s.mu.Unlock()

	s.runAdmissionPass(ctx)

	s.mu.Lock()
	defer s.mu.Unlock()
	if at, live := s.runningByThread[threadID]; live {
		return relay.OfferResult{Started: true, TurnID: at.turnID}, nil
	}
	if w, waiting := s.waitByKey[key]; waiting {
		return relay.OfferResult{Started: false, WaitingReason: w.lastReason}, nil
	}
	return relay.OfferResult{Started: false}, nil
}

// Steer implements relay.TurnScheduler.Steer. It narrows the running turn's MCP token with
// msg.SenderID immediately (if different from initiator) and forwards ONLY msg.Text to the
// backend adapter (NEVER sender identity, Dev Plan §0.2 item 5).
func (s *Scheduler) Steer(ctx context.Context, threadID string, msg relay.SteerMessage) error {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return errInvalidArg("thread_id is required")
	}

	s.mu.Lock()
	at, ok := s.runningByThread[threadID]
	s.mu.Unlock()
	if !ok {
		return relay.ErrSteerUnsupported
	}

	state, _, handle, hasHandle, adp := at.snapshotState()
	if !hasHandle || adp == nil || (state != StateRunning && state != StateSteering) {
		return relay.ErrSteerUnsupported
	}
	if !adp.Capabilities().Steer {
		return relay.ErrSteerUnsupported
	}

	// Narrow the per-turn MCP token immediately when a co-sender joins via steer (Master Plan C6).
	if msg.SenderID != "" && msg.SenderID != at.initiatorID {
		if _, err := s.tokens.NarrowCosender(ctx, at.turnID, msg.SenderID); err != nil {
			s.log.Warn("turns: narrow cosender token failed", "turn_id", at.turnID, "err", err)
			return relay.ErrSteerUnsupported
		}
		at.mu.Lock()
		if !slices.Contains(at.cosenderIDs, msg.SenderID) {
			at.cosenderIDs = append(at.cosenderIDs, msg.SenderID)
		}
		at.mu.Unlock()
	}

	// Deliver strictly prompt text — zero sender identity (§0.2 item 5).
	if err := adp.Steer(ctx, handle, msg.Text); err != nil {
		if errors.Is(err, adapters.ErrSteerUnsupported) {
			return relay.ErrSteerUnsupported
		}
		var ae *adapters.Error
		if errors.As(err, &ae) && ae.Reason == "thread_busy_for_steer" {
			return relay.ErrSteerUnsupported
		}
		return err
	}

	at.mu.Lock()
	if at.state == StateRunning {
		at.state = StateSteering
	}
	cosenders := slices.Clone(at.cosenderIDs)
	at.mu.Unlock()

	_ = s.deps.Store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			UPDATE turn SET state = 'Steering', cosender_ids = ?
			WHERE id = ? AND state IN ('Running', 'Steering')`,
			encodeCosenderIDs(cosenders), at.turnID)
		return err
	})
	return nil
}

// Stop implements relay.TurnScheduler.Stop. It interrupts the running turn cleanly, cancels
// its pending build jobs, and revokes its per-turn MCP token.
func (s *Scheduler) Stop(ctx context.Context, threadID, turnID, byMemberID string) error {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return errInvalidArg("thread_id is required")
	}

	s.mu.Lock()
	at, ok := s.runningByThread[threadID]
	s.mu.Unlock()
	if !ok {
		return nil
	}
	if turnID != "" && at.turnID != turnID {
		return ErrTurnNotFound
	}
	s.requestStopTurn(ctx, at, StateStopped, EndReasonStoppedByUser, firstNonEmpty(byMemberID, "system"))
	return nil
}

// Resume implements relay.TurnScheduler.Resume for interrupted threads (Continue or Restart).
func (s *Scheduler) Resume(ctx context.Context, threadID string, mode relay.ResumeMode, byMemberID, note string) (string, error) {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return "", errInvalidArg("thread_id is required")
	}

	// Ensure thread is no longer stuck in Interrupted if Resume was called directly.
	nowMs := s.clock.Now().UTC().UnixMilli()
	if err := s.deps.Store.Tx(ctx, func(w *store.Writer) error {
		if mode == relay.ResumeRestart {
			_, err := w.ExecContext(ctx, `
				UPDATE thread
				SET status = CASE WHEN LOWER(status) = 'interrupted' THEN 'idle' ELSE status END,
				    executor_session = NULL,
				    updated_at = ?
				WHERE id = ?`, nowMs, threadID)
			return err
		}
		_, err := w.ExecContext(ctx, `
			UPDATE thread
			SET status = CASE WHEN LOWER(status) = 'interrupted' THEN 'idle' ELSE status END,
			    updated_at = ?
			WHERE id = ?`, nowMs, threadID)
		return err
	}); err != nil {
		return "", fmt.Errorf("turns: resume thread %s: %w", threadID, err)
	}

	trimmedNote := strings.TrimSpace(note)
	if mode == relay.ResumeContinue && trimmedNote != "" {
		s.mu.Lock()
		s.resumeNotes[threadID] = trimmedNote
		s.mu.Unlock()
	} else {
		s.mu.Lock()
		delete(s.resumeNotes, threadID)
		s.mu.Unlock()
	}

	res, err := s.Offer(ctx, relay.OfferRequest{ThreadID: threadID})
	if err != nil {
		return "", err
	}
	return res.TurnID, nil
}

// ActiveTurn implements relay.ActiveTurnInspector.
func (s *Scheduler) ActiveTurn(_ context.Context, threadID string) (relay.ActiveTurnInfo, bool, error) {
	s.mu.Lock()
	at, ok := s.runningByThread[strings.TrimSpace(threadID)]
	s.mu.Unlock()
	if !ok {
		return relay.ActiveTurnInfo{}, false, nil
	}
	st, cosenders, _, _, _ := at.snapshotState()
	return relay.ActiveTurnInfo{
		TurnID:      at.turnID,
		ThreadID:    at.threadID,
		InitiatorID: at.initiatorID,
		CosenderIDs: cosenders,
		State:       string(st),
	}, true, nil
}

// ---------- Non-Thread Runs (Reporter & Automation, Master Plan C4) ----------

// StartRun submits a reporter or automation Hermes run through the scheduler's strict priority
// queue and profile caps (Master Plan C4 `StartRun`).
// Invariant: a reporter run NEVER starts while any member turn is waiting.
func (s *Scheduler) StartRun(ctx context.Context, req RunRequest) (RunHandle, error) {
	if req.Kind != RunKindReporter && req.Kind != RunKindAutomation {
		return RunHandle{}, errInvalidArg("run kind must be report or automation")
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return RunHandle{}, ErrSchedulerClosed
	}
	runID := newRunID()
	profile := strings.TrimSpace(req.Profile)
	priority := PriorityAutomation
	isReporter := false
	if req.Kind == RunKindReporter {
		priority = PriorityReporter
		isReporter = true
		if profile == "" {
			profile = "reporter"
		}
	} else if profile == "" {
		profile = "coordinator"
	}
	reqCopy := req
	reqCopy.Profile = profile
	if reqCopy.OrgID == "" {
		reqCopy.OrgID = s.cfg.DefaultOrgID
	}
	if reqCopy.InitiatorID == "" {
		reqCopy.InitiatorID = "system"
	}

	doneCh := make(chan RunOutcome, 1)
	s.nextOrderSeq++
	key := "run:" + runID
	entry := &waitEntry{
		key:         key,
		isRun:       true,
		runID:       runID,
		runReq:      &reqCopy,
		runDone:     doneCh,
		priority:    priority,
		backend:     adapters.KindHermes,
		profile:     profile,
		projectID:   reqCopy.ProjectID,
		orgID:       reqCopy.OrgID,
		initiatorID: reqCopy.InitiatorID,
		writesTree:  false,
		isReporter:  isReporter,
		enqueuedAt:  s.clock.Now().UTC(),
		orderSeq:    s.nextOrderSeq,
	}
	s.waitQueue = append(s.waitQueue, entry)
	s.waitByKey[key] = entry
	s.mu.Unlock()

	s.runAdmissionPass(ctx)

	s.mu.Lock()
	defer s.mu.Unlock()
	if _, running := s.runningByRun[runID]; running {
		return RunHandle{RunID: runID, Started: true, Done: doneCh}, nil
	}
	if w, waiting := s.waitByKey[key]; waiting {
		return RunHandle{
			RunID:         runID,
			Started:       false,
			WaitingReason: w.lastReason,
			NAhead:        w.lastNAhead,
			Done:          doneCh,
		}, nil
	}
	return RunHandle{RunID: runID, Started: true, Done: doneCh}, nil
}

// ---------- Deactivation Hook (V6-3) ----------

// StopAllFor stops every running turn initiated by memberID (Master Plan C4 V6-3 `DeactivateMember`),
// immediately revokes their per-turn MCP tokens, cancels their pending build jobs, and removes
// their waiting queue entries.
func (s *Scheduler) StopAllFor(ctx context.Context, memberID, reason string) (int, error) {
	memberID = strings.TrimSpace(memberID)
	if memberID == "" {
		return 0, errInvalidArg("member_id is required")
	}
	if strings.TrimSpace(reason) == "" {
		reason = EndReasonMemberDeactivated
	}

	// Revoke tokens immediately so no further MCP calls succeed.
	s.tokens.RevokeAllForMember(memberID, reason)

	s.mu.Lock()
	var targets []*activeTurn
	for _, at := range s.runningByTurn {
		if at.initiatorID == memberID {
			targets = append(targets, at)
		}
	}
	for _, at := range s.runningByRun {
		if at.initiatorID == memberID {
			targets = append(targets, at)
		}
	}
	// Drop any waiting candidates initiated by this member.
	kept := s.waitQueue[:0]
	var droppedRuns []*waitEntry
	for _, w := range s.waitQueue {
		if w.initiatorID == memberID {
			delete(s.waitByKey, w.key)
			if w.isRun && w.runDone != nil {
				droppedRuns = append(droppedRuns, w)
			}
			continue
		}
		kept = append(kept, w)
	}
	s.waitQueue = kept
	s.mu.Unlock()

	for _, w := range droppedRuns {
		select {
		case w.runDone <- RunOutcome{RunID: w.runID, State: StateStopped, EndReason: reason}:
		default:
		}
		close(w.runDone)
	}

	for _, at := range targets {
		s.requestStopTurn(ctx, at, StateStopped, reason, "system")
	}
	s.wakeAdmission()
	return len(targets), nil
}

// ---------- Exclusive Window & Guard Controls ----------

// SetCodingTurnsPaused pauses or resumes starting NEW coding turns (used by the exclusive window
// WP-114 and memory guard critical `mempressure`).
//
// Invariants (R13, R14, R37):
//   - NEVER kills already-running coding turns.
//   - Allows chat/ask turns (Hermes coordinator) to keep starting and running.
//   - Emits `turn.waiting` carrying the configured `windowStart` and `windowEnd` (never hardcoded).
func (s *Scheduler) SetCodingTurnsPaused(paused bool, reason, windowStart, windowEnd string) {
	s.setCodingPauseInternal(context.Background(), paused, reason, WindowInfo{
		Start: windowStart,
		End:   windowEnd,
	})
}

// EnterExclusiveWindow pauses new coding turns and reporter runs with full exclusive-window
// metadata (including manual "Run heavy jobs now" attribution) without killing running turns (R14).
func (s *Scheduler) EnterExclusiveWindow(ctx context.Context, info WindowInfo) {
	s.setCodingPauseInternal(ctx, true, WaitReasonExclusiveWindow, info)
	if s.deps.HermesWindow != nil {
		s.deps.HermesWindow.SetExclusiveWindow(ctx, true)
	}
	trigger := "scheduled"
	if info.Manual {
		trigger = "manual"
	}
	s.auditStandalone(ctx, firstNonEmpty(info.StartedByName, "system"), "window.entered", "hub", map[string]any{
		"trigger":      trigger,
		"window_start": info.Start,
		"window_end":   info.End,
		"started_by":   info.StartedByName,
	})
}

// LeaveExclusiveWindow restores normal admission after the exclusive window ends (R14) and wakes
// all waiting coding turns and reporter runs immediately.
func (s *Scheduler) LeaveExclusiveWindow(ctx context.Context) {
	if s.deps.HermesWindow != nil {
		s.deps.HermesWindow.SetExclusiveWindow(ctx, false)
	}
	s.setCodingPauseInternal(ctx, false, "", WindowInfo{})
	s.auditStandalone(ctx, "system", "window.left", "hub", nil)
}

func (s *Scheduler) setCodingPauseInternal(ctx context.Context, paused bool, reason string, info WindowInfo) {
	now := s.clock.Now()
	s.mu.Lock()
	if paused {
		r := strings.TrimSpace(reason)
		if r == "" {
			r = WaitReasonExclusiveWindow
		}
		startAt, endAt := resolveWindowTimestamps(now, s.cfg.Location, info.Start, info.End, info.StartAt, info.EndAt)
		s.codingPause = CodingPauseState{
			Paused:        true,
			Reason:        r,
			WindowStart:   strings.TrimSpace(info.Start),
			WindowEnd:     strings.TrimSpace(info.End),
			WindowStartAt: startAt,
			WindowEndAt:   endAt,
			Manual:        info.Manual,
			StartedByName: strings.TrimSpace(info.StartedByName),
			StartedAt:     cloneInt64Ptr(info.StartedAt),
		}
		s.m.SetWindowActive(r == WaitReasonExclusiveWindow)
	} else {
		s.codingPause = CodingPauseState{}
		s.m.SetWindowActive(false)
	}
	s.mu.Unlock()

	// Re-evaluate queued candidates immediately so unpaused coding turns start right away
	// and newly paused waiting turns emit updated `turn.waiting` events.
	s.runAdmissionPass(ctx)
}

// CodingTurnsPaused returns the current coding-turns pause gate state.
func (s *Scheduler) CodingTurnsPaused() CodingPauseState {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := s.codingPause
	cp.WindowStartAt = cloneInt64Ptr(cp.WindowStartAt)
	cp.WindowEndAt = cloneInt64Ptr(cp.WindowEndAt)
	cp.StartedAt = cloneInt64Ptr(cp.StartedAt)
	return cp
}

// RunningCodingTurns returns the count of currently executing coding turns (WP-114 drain status).
func (s *Scheduler) RunningCodingTurns() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pools.runningCoding
}

// WindowDrained reports whether all coding turns and reporter runs have finished so the exclusive
// window can transition from `draining` to `open` (Dev Plan §19.8 step 6).
func (s *Scheduler) WindowDrained() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pools.runningCoding == 0 && s.pools.reporterRunsUsed == 0
}

// SetMemoryGuard updates the memory guard level reactively (Master Plan 5.3, Dev Plan §19.5).
// Warn pauses new reporter starts; Critical pauses ALL new turns without killing running turns.
func (s *Scheduler) SetMemoryGuard(level mempressure.Level, expectedDurationSec int64) {
	now := s.clock.Now()
	s.mu.Lock()
	prev := s.memLevel
	if prev < mempressure.LevelCritical && level >= mempressure.LevelCritical {
		s.memCritStart = now
	} else if prev >= mempressure.LevelCritical && level < mempressure.LevelCritical && !s.memCritStart.IsZero() {
		s.eta.recordMemoryEpisode(now.Sub(s.memCritStart))
		s.memCritStart = time.Time{}
	}
	s.memLevel = level
	if expectedDurationSec > 0 {
		s.memExpectedSec = expectedDurationSec
	}
	s.mu.Unlock()
	s.runAdmissionPass(context.Background())
}

// SetDiskGuard updates the disk guard level reactively (Master Plan 12.6).
// Level3 (>=90%) pauses worktree-writing turns; LevelStop (>=95%) pauses all new turns.
func (s *Scheduler) SetDiskGuard(level disk.Level, usedPct int) {
	s.mu.Lock()
	s.diskLevel = level
	s.diskUsedPct = usedPct
	s.mu.Unlock()
	s.runAdmissionPass(context.Background())
}

// SetKillSwitch toggles the unattended-run kill switch for scope ("all" or projectID).
// When turned on, tokens of running automation runs in scope are revoked immediately and those
// runs are stopped with `end_reason: kill_switch` (Master Plan C6).
func (s *Scheduler) SetKillSwitch(ctx context.Context, scope string, active bool) int {
	scope = strings.TrimSpace(scope)
	if scope == "" {
		scope = "all"
	}
	s.mu.Lock()
	if active {
		s.killSwitchScopes[scope] = true
	} else {
		delete(s.killSwitchScopes, scope)
	}
	var toStop []*activeTurn
	if active {
		for _, at := range s.runningByRun {
			if at.profile == "reporter" {
				continue
			}
			if scope == "all" || at.projectID == scope {
				toStop = append(toStop, at)
			}
		}
	}
	s.mu.Unlock()

	if active {
		for _, at := range toStop {
			s.tokens.Revoke(at.runID, EndReasonKillSwitch)
			s.requestStopTurn(ctx, at, StateStopped, EndReasonKillSwitch, "system")
		}
	}
	s.runAdmissionPass(ctx)
	return len(toStop)
}

// RecordTurnDuration records a completed turn duration sample for R48 ETA estimation.
func (s *Scheduler) RecordTurnDuration(backend string, d time.Duration) {
	s.mu.Lock()
	s.eta.recordTurnDuration(backend, d)
	s.mu.Unlock()
}

// RecordMemoryEpisode records a critical memory-guard episode duration sample for R48 feedback.
func (s *Scheduler) RecordMemoryEpisode(d time.Duration) {
	s.mu.Lock()
	s.eta.recordMemoryEpisode(d)
	s.mu.Unlock()
}

// WaitingTurnsForMember returns waiting thread turns initiated by memberID (feeds HubStatus `affects_me`).
func (s *Scheduler) WaitingTurnsForMember(memberID string) []WaitingTurnSummary {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []WaitingTurnSummary
	for _, w := range s.waitQueue {
		if w.isRun || w.initiatorID != memberID {
			continue
		}
		out = append(out, w.summary())
	}
	return out
}

// Stats returns a consistent operational snapshot of pools, waiting queue, and active turns.
func (s *Scheduler) Stats() SchedulerStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	waiting := make([]WaitingTurnSummary, 0, len(s.waitQueue))
	for _, w := range s.waitQueue {
		waiting = append(waiting, w.summary())
	}
	runningIDs := make([]string, 0, len(s.runningByTurn)+len(s.runningByRun))
	for id := range s.runningByTurn {
		runningIDs = append(runningIDs, id)
	}
	for id := range s.runningByRun {
		runningIDs = append(runningIDs, id)
	}
	slices.Sort(runningIDs)
	cp := s.codingPause
	cp.WindowStartAt = cloneInt64Ptr(cp.WindowStartAt)
	cp.WindowEndAt = cloneInt64Ptr(cp.WindowEndAt)
	cp.StartedAt = cloneInt64Ptr(cp.StartedAt)
	return SchedulerStats{
		Profile:     string(s.cfg.Caps.Name()),
		Pools:       s.pools.snapshot(),
		CodingPause: cp,
		Waiting:     waiting,
		RunningIDs:  runningIDs,
	}
}

func (w *waitEntry) summary() WaitingTurnSummary {
	return WaitingTurnSummary{
		ThreadID:      w.threadID,
		InitiatorID:   w.initiatorID,
		Priority:      w.priority,
		Backend:       w.backend,
		Profile:       w.profile,
		Reason:        w.lastReason,
		NAhead:        w.lastNAhead,
		EtaAt:         cloneInt64Ptr(w.lastEtaAt),
		WindowStart:   w.lastWinStart,
		WindowEnd:     w.lastWinEnd,
		WindowStartAt: cloneInt64Ptr(w.lastWinStartAt),
		WindowEndAt:   cloneInt64Ptr(w.lastWinEndAt),
		ActionKey:     w.lastActionKey,
		EnqueuedAt:    w.enqueuedAt,
	}
}

// ---------- Admission Loop (Priority + Profile Caps + Guards) ----------

func (s *Scheduler) wakeAdmission() {
	select {
	case s.wakeCh <- struct{}{}:
	default:
	}
}

type admittedCandidate struct {
	entry   *waitEntry
	at      *activeTurn
	runCtx  context.Context
	resNote string
}

// runAdmissionPass evaluates the priority-ordered wait queue against guards and profile caps,
// starts every eligible candidate, and emits deduplicated `turn.waiting` events for waiters.
func (s *Scheduler) runAdmissionPass(ctx context.Context) {
	s.admitMu.Lock()
	defer s.admitMu.Unlock()

	if ctx == nil {
		ctx = s.baseCtx
	}

	// Read external guard ports outside s.mu to avoid lock contention with monitor goroutines.
	var extMem *mempressure.Status
	if s.deps.MemoryGuard != nil {
		st := s.deps.MemoryGuard.Status()
		extMem = &st
	}
	var extDisk *disk.Status
	if s.deps.DiskGuard != nil {
		st := s.deps.DiskGuard.Status()
		extDisk = &st
	}

	now := s.clock.Now()

	var (
		admitted []admittedCandidate
		emits    []waitingEmit
	)

	s.mu.Lock()
	if s.closed || len(s.waitQueue) == 0 {
		s.updateWaitingMetricsLocked()
		s.mu.Unlock()
		return
	}

	// Strict priority ordering: PriorityMember (0) < PriorityAutomation (1) < PriorityReporter (2),
	// then FIFO by arrival timestamp, then insertion sequence (Master Plan 5.3, C4).
	slices.SortFunc(s.waitQueue, func(a, b *waitEntry) int {
		if a.priority != b.priority {
			if a.priority < b.priority {
				return -1
			}
			return 1
		}
		if !a.enqueuedAt.Equal(b.enqueuedAt) {
			if a.enqueuedAt.Before(b.enqueuedAt) {
				return -1
			}
			return 1
		}
		if a.orderSeq < b.orderSeq {
			return -1
		}
		if a.orderSeq > b.orderSeq {
			return 1
		}
		return 0
	})

	memLevel, memExpectedSec := s.effectiveMemGuardLocked(extMem)
	diskLevel := s.effectiveDiskGuardLocked(extDisk)

	remaining := make([]*waitEntry, 0, len(s.waitQueue))
	hasWaitingMember := false
	slotAheadCount := 0

	for _, w := range s.waitQueue {
		// One active turn per thread (Caps.TurnsPerThread() == 1).
		if !w.isRun {
			if _, live := s.runningByThread[w.threadID]; live {
				remaining = append(remaining, w)
				continue
			}
		}

		// Evaluate admission guards in Master Plan C4 order.
		blockedReason, actionKey, detail := s.checkGuardsLocked(w, now, memLevel, memExpectedSec, diskLevel, hasWaitingMember)
		if blockedReason != "" {
			if w.priority == PriorityMember {
				hasWaitingMember = true
			}
			if blockedReason == WaitReasonAgentSlot {
				slotAheadCount++
				ahead := int32(slotAheadCount) //nolint:gosec // bounded queue size
				detail.NAhead = proto.Int32(ahead)
				if etaMs, ok := s.estimateCandidateETALocked(now, w, slotAheadCount); ok {
					detail.EtaAt = proto.Int64(etaMs)
				}
			}
			remaining = append(remaining, w)
			if emit, changed := s.recordWaitStateLocked(w, blockedReason, actionKey, detail); changed && !w.isRun {
				emits = append(emits, emit)
			}
			continue
		}

		// Try atomic all-or-nothing pool reservation from limits.Caps.
		grant, ok, poolReason, poolDetail := s.pools.tryAcquire(slotRequest{
			priority:    w.priority,
			backend:     w.backend,
			profile:     w.profile,
			initiatorID: w.initiatorID,
			isReporter:  w.isReporter,
		})
		if !ok {
			if w.priority == PriorityMember {
				hasWaitingMember = true
			}
			slotAheadCount++
			ahead := int32(slotAheadCount) //nolint:gosec // bounded queue size
			ak := ActionKeyAgentSlot
			if strings.HasPrefix(poolDetail, "shared_slot:") {
				ak = ActionKeySharedSlot
			}
			det := &v1.TurnWaitingDetail{
				NAhead:    proto.Int32(ahead),
				ActionKey: ak,
			}
			if etaMs, hasETA := s.estimateCandidateETALocked(now, w, slotAheadCount); hasETA {
				det.EtaAt = proto.Int64(etaMs)
			}
			remaining = append(remaining, w)
			if emit, changed := s.recordWaitStateLocked(w, poolReason, ak, det); changed && !w.isRun {
				emits = append(emits, emit)
			}
			continue
		}

		// Admitted! Reserve active slot placeholder immediately under s.mu.
		delete(s.waitByKey, w.key)
		runCtx, cancel := context.WithCancel(s.baseCtx)
		at := &activeTurn{
			isRun:        w.isRun,
			threadID:     w.threadID,
			projectID:    w.projectID,
			orgID:        w.orgID,
			initiatorID:  w.initiatorID,
			backend:      w.backend,
			profile:      w.profile,
			startedAt:    now.UTC(),
			grant:        grant,
			runDone:      w.runDone,
			waitedReason: w.lastReason,
			waitedSince:  w.enqueuedAt,
			shownEtaAt:   cloneInt64Ptr(w.lastEtaAt),
			state:        StateStarting,
			cancelCtx:    cancel,
		}
		var resNote string
		if w.isRun {
			at.runID = w.runID
			s.runningByRun[w.runID] = at
		} else {
			at.turnID = newTurnID()
			s.runningByThread[w.threadID] = at
			s.runningByTurn[at.turnID] = at
			if note, hasNote := s.resumeNotes[w.threadID]; hasNote {
				resNote = note
				delete(s.resumeNotes, w.threadID)
			}
		}

		if w.emitted && w.lastReason != "" {
			s.m.ObserveTurnWait(w.lastReason, now.Sub(w.enqueuedAt))
			if w.lastEtaAt != nil {
				errSec := float64(now.UTC().UnixMilli()-*w.lastEtaAt) / 1000.0
				s.m.ObserveWaitETAError(w.lastReason, errSec)
			}
		}

		admitted = append(admitted, admittedCandidate{
			entry:   w,
			at:      at,
			runCtx:  runCtx,
			resNote: resNote,
		})
	}

	s.waitQueue = remaining
	s.pools.recordMetrics(s.m)
	s.updateWaitingMetricsLocked()
	s.mu.Unlock()

	// Persist `turn.waiting` events outside s.mu.
	for _, em := range emits {
		s.persistTurnWaiting(ctx, em)
	}

	// Claim batches, insert `turn`/`run` rows, and launch supervisors outside s.mu.
	recheckNeeded := false
	for _, cand := range admitted {
		if cand.entry.isRun {
			s.wg.Add(1)
			go func(c admittedCandidate) {
				defer s.wg.Done()
				s.superviseRun(c.runCtx, c.at, *c.entry.runReq)
			}(cand)
			continue
		}

		started := s.prepareAndLaunchThreadTurn(ctx, cand)
		if !started {
			recheckNeeded = true
		}
	}

	if recheckNeeded {
		s.wakeAdmission()
	}
}

func (s *Scheduler) effectiveMemGuardLocked(ext *mempressure.Status) (mempressure.Level, int64) {
	lvl := s.memLevel
	exp := s.memExpectedSec
	if ext != nil && ext.Level > lvl {
		lvl = ext.Level
	}
	if med, ok := s.eta.memoryExpectedSeconds(); ok {
		exp = med
	} else if exp == 0 && ext != nil && ext.TypicalClearSec > 0 {
		exp = ext.TypicalClearSec
	}
	return lvl, exp
}

func (s *Scheduler) effectiveDiskGuardLocked(ext *disk.Status) disk.Level {
	lvl := s.diskLevel
	if ext != nil && ext.Level > lvl {
		lvl = ext.Level
	}
	return lvl
}

// checkGuardsLocked evaluates admission guards in Master Plan C4 priority order.
func (s *Scheduler) checkGuardsLocked(
	w *waitEntry,
	now time.Time,
	memLevel mempressure.Level,
	memExpectedSec int64,
	diskLevel disk.Level,
	hasWaitingMember bool,
) (reason, actionKey string, detail *v1.TurnWaitingDetail) {
	// 1. Kill switch for unattended automation runs (Master Plan C4 #2).
	if w.priority == PriorityAutomation {
		if s.isKillSwitchActiveLocked(w.projectID) {
			return WaitReasonKillSwitch, ActionKeyKillSwitch, &v1.TurnWaitingDetail{
				ActionKey: ActionKeyKillSwitch,
			}
		}
	}

	// 2. Memory guard (Master Plan 5.3, C4 #3):
	//   - Critical pauses ALL new turns (running turns continue untouched).
	//   - Warn pauses new reporter runs (member turns keep starting).
	if memLevel >= mempressure.LevelCritical || (w.isReporter && memLevel >= mempressure.LevelWarn) {
		det := &v1.TurnWaitingDetail{ActionKey: ActionKeyMemory}
		if memExpectedSec > 0 {
			det.ExpectedDurationS = proto.Int64(memExpectedSec)
		}
		return WaitReasonMemoryGuard, ActionKeyMemory, det
	}

	// 3. Disk guard (Master Plan 12.6, C4 #4):
	//   - >= 95% (LevelStop): pauses ALL turns.
	//   - >= 90% (Level3): pauses worktree-writing turns; chat continues.
	if diskLevel >= disk.LevelStop || (diskLevel >= disk.Level3 && w.writesTree) {
		return WaitReasonDiskGuard, ActionKeyDisk, &v1.TurnWaitingDetail{
			ActionKey: ActionKeyDisk,
		}
	}

	// 4. Coding-turns pause gate (WP-114 exclusive window & memory guard critical coding gate, R13/R14):
	//   - Pauses coding turns (`claudecode`, `codex`, `acp`, Hermes `coder`) and reporter runs
	//     when reason is `exclusive_window`.
	//   - NEVER pauses chat/ask turns (`hermes` `coordinator`) and NEVER kills already-running turns!
	if s.codingPause.Paused {
		pauseThis := isCodingTurn(w.backend, w.profile) ||
			(w.isReporter && s.codingPause.Reason == WaitReasonExclusiveWindow)
		if pauseThis {
			r := s.codingPause.Reason
			if r == "" {
				r = WaitReasonExclusiveWindow
			}
			ak := ActionKeyHeavyWindow
			if r == WaitReasonMemoryGuard {
				ak = ActionKeyMemory
			} else if s.codingPause.Manual {
				ak = ActionKeyHeavyWindowManual
			}
			det := &v1.TurnWaitingDetail{
				ActionKey:     ak,
				StartedByName: s.codingPause.StartedByName,
			}
			if r == WaitReasonExclusiveWindow {
				startAt, endAt := resolveWindowTimestamps(
					now, s.cfg.Location,
					s.codingPause.WindowStart, s.codingPause.WindowEnd,
					s.codingPause.WindowStartAt, s.codingPause.WindowEndAt,
				)
				det.WindowStartAt = startAt
				det.WindowEndAt = endAt
				if endAt != nil {
					det.EtaAt = cloneInt64Ptr(endAt)
				}
			} else if r == WaitReasonMemoryGuard && memExpectedSec > 0 {
				det.ExpectedDurationS = proto.Int64(memExpectedSec)
			}
			return r, ak, det
		}
	}

	// 5. Strict member-over-reporter priority invariant (Master Plan 5.3, WP-102 Acceptance 2):
	// A reporter run NEVER starts while ANY member turn is waiting!
	if w.isReporter && hasWaitingMember {
		return WaitReasonAgentSlot, ActionKeyAgentSlot, &v1.TurnWaitingDetail{
			ActionKey: ActionKeyAgentSlot,
		}
	}

	return "", "", nil
}

func (s *Scheduler) isKillSwitchActiveLocked(projectID string) bool {
	if s.killSwitchScopes["all"] {
		return true
	}
	if projectID != "" && s.killSwitchScopes[projectID] {
		return true
	}
	if s.deps.KillSwitch != nil && s.deps.KillSwitch(s.baseCtx, projectID) {
		return true
	}
	return false
}

func (s *Scheduler) estimateCandidateETALocked(now time.Time, w *waitEntry, nAhead int) (int64, bool) {
	capN := s.pools.capacityFor(w.backend, w.isReporter)
	var starts []time.Time
	for _, at := range s.runningByTurn {
		if w.backend == "" || at.backend == w.backend || at.grant.agentTurn {
			starts = append(starts, at.startedAt)
		}
	}
	for _, at := range s.runningByRun {
		if w.isReporter && at.grant.reporterRun {
			starts = append(starts, at.startedAt)
		} else if !w.isReporter && at.grant.agentTurn {
			starts = append(starts, at.startedAt)
		}
	}
	return s.eta.estimateAgentSlotETA(now, w.backend, nAhead, capN, starts)
}

func (s *Scheduler) recordWaitStateLocked(w *waitEntry, reason, actionKey string, det *v1.TurnWaitingDetail) (waitingEmit, bool) {
	var nAhead int
	if det != nil && det.NAhead != nil {
		nAhead = int(*det.NAhead)
	}
	var etaPtr, winStartAt, winEndAt, expS *int64
	var startedBy string
	if det != nil {
		etaPtr = cloneInt64Ptr(det.EtaAt)
		winStartAt = cloneInt64Ptr(det.WindowStartAt)
		winEndAt = cloneInt64Ptr(det.WindowEndAt)
		expS = cloneInt64Ptr(det.ExpectedDurationS)
		startedBy = det.StartedByName
	}
	var winStart, winEnd string
	if reason == WaitReasonExclusiveWindow && s.codingPause.Paused {
		winStart = s.codingPause.WindowStart
		winEnd = s.codingPause.WindowEnd
	}

	changed := !w.emitted ||
		w.lastReason != reason ||
		w.lastNAhead != nAhead ||
		w.lastActionKey != actionKey ||
		w.lastWinStart != winStart ||
		w.lastWinEnd != winEnd ||
		w.lastStartedBy != startedBy ||
		!int64PtrEqual(w.lastWinStartAt, winStartAt) ||
		!int64PtrEqual(w.lastWinEndAt, winEndAt) ||
		!int64PtrEqual(w.lastExpectedS, expS) ||
		etaSignificantlyChanged(w.lastEtaAt, etaPtr)

	w.emitted = true
	w.lastReason = reason
	w.lastNAhead = nAhead
	w.lastEtaAt = etaPtr
	w.lastWinStart = winStart
	w.lastWinEnd = winEnd
	w.lastWinStartAt = winStartAt
	w.lastWinEndAt = winEndAt
	w.lastStartedBy = startedBy
	w.lastActionKey = actionKey
	w.lastExpectedS = expS

	if !changed {
		return waitingEmit{}, false
	}

	tw := &v1.TurnWaiting{
		Reason: reason,
		Detail: det,
	}
	return waitingEmit{
		threadID: w.threadID,
		detail:   tw,
		summary:  w.summary(),
	}, true
}

func (s *Scheduler) updateWaitingMetricsLocked() {
	counts := map[string]int{
		WaitReasonAgentSlot:       0,
		WaitReasonExclusiveWindow: 0,
		WaitReasonMemoryGuard:     0,
		WaitReasonLockHeld:        0,
		WaitReasonDiskGuard:       0,
		WaitReasonKillSwitch:      0,
	}
	for _, w := range s.waitQueue {
		if w.lastReason != "" {
			counts[w.lastReason]++
		}
	}
	for r, n := range counts {
		s.m.SetTurnsWaiting(r, n)
	}
}

func (s *Scheduler) persistTurnWaiting(ctx context.Context, em waitingEmit) {
	if em.threadID == "" || em.detail == nil {
		return
	}
	topic := "thread:" + em.threadID
	nowMs := s.clock.Now().UTC().UnixMilli()
	if err := s.deps.Store.Tx(ctx, func(w *store.Writer) error {
		evSeq, err := appendTypedEventTx(ctx, w, topic, "turn.waiting", em.detail)
		if err != nil {
			return err
		}
		_, err = w.ExecContext(ctx, `
			UPDATE thread SET status = 'waiting', last_seq = ?, updated_at = ?
			WHERE id = ? AND LOWER(status) NOT IN ('interrupted', 'archived')`,
			evSeq, nowMs, em.threadID)
		return err
	}); err != nil {
		s.log.Warn("turns: persist turn.waiting failed", "thread_id", em.threadID, "reason", em.detail.GetReason(), "err", err)
	}
	if s.deps.OnTurnWaiting != nil {
		s.deps.OnTurnWaiting(em.threadID, em.summary)
	}
}

func (s *Scheduler) prepareAndLaunchThreadTurn(ctx context.Context, cand admittedCandidate) bool {
	at := cand.at
	threadID := at.threadID
	nowMs := at.startedAt.UnixMilli()

	// Load thread metadata fresh.
	tr, found, err := s.loadThread(ctx, threadID)
	if err != nil || !found {
		s.releaseUnusedReservation(at)
		return false
	}

	// Atomically claim the queued message batch and insert the Starting turn row in one writer Tx.
	// Races with WithdrawQueuedMessage serialize on SQLite's single writer so strictly one wins.
	var (
		batch   relay.TurnBatch
		claimed bool
	)
	s.mu.Lock()
	claimer := s.batchClaimer
	s.mu.Unlock()

	err = s.deps.Store.Tx(ctx, func(w *store.Writer) error {
		var cerr error
		if claimer != nil {
			batch, claimed, cerr = claimer.ClaimQueuedBatch(ctx, w, threadID, at.turnID)
		} else {
			batch, claimed, cerr = s.claimQueuedBatchSQL(ctx, w, threadID, at.turnID)
		}
		if cerr != nil {
			return cerr
		}
		if !claimed {
			// Queued message was withdrawn or thread became interrupted before admission claimed it.
			_, _ = w.ExecContext(ctx, `
				UPDATE thread SET status = 'idle', updated_at = ?
				WHERE id = ? AND LOWER(status) = 'waiting'`, nowMs, threadID)
			return nil
		}

		// Insert turn row with Title Case 'Starting' so 0002_v5's partial unique index `turn_live`
		// and `internal/recovery` step 3 protect it at the SQLite level.
		if _, err := w.ExecContext(ctx, `
			INSERT INTO turn (
				id, thread_id, initiator_id, cosender_ids, state,
				backend, profile, model, effort, provider_account_id,
				boot_id, executor_pid, started_at, tokens_in, tokens_out, cost_micro
			) VALUES (?, ?, ?, '[]', 'Starting', ?, ?, ?, ?, '', ?, 0, ?, 0, 0, 0)`,
			at.turnID, threadID, batch.InitiatorID,
			at.backend, at.profile, s.cfg.DefaultModel, "",
			s.cfg.BootID, nowMs); err != nil {
			return fmt.Errorf("turns: insert starting turn %s: %w", at.turnID, err)
		}
		return nil
	})
	if err != nil {
		s.log.Error("turns: claim & insert turn failed", "thread_id", threadID, "turn_id", at.turnID, "err", err)
		s.releaseUnusedReservation(at)
		return false
	}
	if !claimed {
		s.releaseUnusedReservation(at)
		return false
	}

	at.mu.Lock()
	at.initiatorID = batch.InitiatorID
	at.mergedSeqs = slices.Clone(batch.MergedMessageSeqs)
	at.mu.Unlock()

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.superviseThreadTurn(cand.runCtx, at, tr, batch, cand.entry.conflict, cand.resNote)
	}()
	return true
}

func (s *Scheduler) releaseUnusedReservation(at *activeTurn) {
	if at.cancelCtx != nil {
		at.cancelCtx()
	}
	s.mu.Lock()
	if cur, ok := s.runningByThread[at.threadID]; ok && cur == at {
		delete(s.runningByThread, at.threadID)
	}
	delete(s.runningByTurn, at.turnID)
	s.pools.release(at.grant)
	s.pools.recordMetrics(s.m)
	s.mu.Unlock()
}

func (s *Scheduler) requestStopTurn(ctx context.Context, at *activeTurn, targetState State, reason, by string) {
	if at == nil {
		return
	}
	at.mu.Lock()
	if !at.stopRequested {
		at.stopRequested = true
		at.stopReason = reason
		at.stoppedBy = by
		at.forcedEndState = targetState
	}
	handle := at.handle
	hasHandle := at.hasHandle
	adp := at.adapter
	cancel := at.cancelCtx
	turnID := at.turnID
	if turnID == "" {
		turnID = at.runID
	}
	at.mu.Unlock()

	// Revoke MCP token immediately on stop/deactivation/kill_switch.
	s.tokens.Revoke(turnID, reason)

	// Cancel pending build jobs for this turn (Master Plan C4).
	if s.deps.BuildQueue != nil && at.turnID != "" {
		if err := s.deps.BuildQueue.CancelTurnJobs(ctx, at.turnID); err != nil {
			s.log.Warn("turns: cancel turn build jobs failed", "turn_id", at.turnID, "err", err)
		}
	}

	if hasHandle && adp != nil {
		intCtx, intCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		if err := adp.Interrupt(intCtx, handle); err != nil && !errors.Is(err, adapters.ErrTurnNotFound) {
			s.log.Warn("turns: adapter interrupt failed", "turn_id", turnID, "err", err)
		}
		intCancel()
	}
	if cancel != nil {
		cancel()
	}
}

func (s *Scheduler) loadThread(ctx context.Context, threadID string) (threadRecord, bool, error) {
	var (
		tr    threadRecord
		found bool
	)
	err := s.deps.Store.Read(ctx, func(r *store.Reader) error {
		var qerr error
		tr, found, qerr = queryThreadRecord(ctx, r, threadID)
		return qerr
	})
	return tr, found, err
}

func (s *Scheduler) loadHeadQueuedMessage(ctx context.Context, threadID string) (queuedMessageMeta, bool, error) {
	var (
		head  queuedMessageMeta
		found bool
	)
	err := s.deps.Store.Read(ctx, func(r *store.Reader) error {
		var qerr error
		head, found, qerr = queryHeadQueuedMessage(ctx, r, threadID)
		return qerr
	})
	return head, found, err
}

func (s *Scheduler) resolveCandidateBackend(_ context.Context, tr threadRecord) (backend, profile string) {
	return normalizeBackendAndProfile(tr.backendOverride, tr.defaultBackend)
}

func int64PtrEqual(a, b *int64) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func etaSignificantlyChanged(prev, next *int64) bool {
	if prev == nil && next == nil {
		return false
	}
	if prev == nil || next == nil {
		return true
	}
	diff := *prev - *next
	if diff < 0 {
		diff = -diff
	}
	return diff >= 1000 // >= 1 second change
}

// Helper for SQL NULL checks reused in supervisor.
func queryThreadStatus(ctx context.Context, st *store.Store, threadID string) (string, error) {
	var status sql.NullString
	err := st.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `SELECT status FROM thread WHERE id = ?`, threadID).Scan(&status)
	})
	if err != nil {
		return "", err
	}
	return status.String, nil
}

// AcquireBranchLockForTurn exposes the active lock resource and fencing token of a running turn
// (useful for WP-105 MCP git/outbox verification and tests).
func (s *Scheduler) TurnLockInfo(turnID string) (resource string, fencingToken int64, held bool) {
	s.mu.Lock()
	at, ok := s.runningByTurn[turnID]
	s.mu.Unlock()
	if !ok {
		return "", 0, false
	}
	at.mu.Lock()
	defer at.mu.Unlock()
	return at.lockResource, at.fencingToken, at.lockHeld
}

// VerifyFencingToken checks the active turn's fencing token against locks.Manager.
func (s *Scheduler) VerifyFencingToken(ctx context.Context, resource string, token int64) error {
	if s.deps.Locks == nil {
		return nil
	}
	return s.deps.Locks.Check(ctx, resource, token)
}

// ForceReleaseLockHelper exposes lock release error check for diagnostics (never bypasses locks.Manager).
var _ = locks.DefaultHeartbeat
