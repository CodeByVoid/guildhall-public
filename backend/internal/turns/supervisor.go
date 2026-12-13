package turns

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/locks"
	"github.com/CodeByVoid/guildhall/backend/internal/providers"
	"github.com/CodeByVoid/guildhall/backend/internal/relay"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// superviseThreadTurn owns the complete lifecycle of one admitted thread turn:
// provider resolution -> MCP token issuance -> branch lock (eager or lazy) + 15 s heartbeat ->
// adapter EnsureSession/StartTurn -> `turn.started` -> event pump + V6 nullable budget checks +
// 10 min inactivity guard + 6 h max duration -> `turn.ended` -> lock release + token revoke +
// slot release + next queued turn admission.
func (s *Scheduler) superviseThreadTurn(
	runCtx context.Context,
	at *activeTurn,
	tr threadRecord,
	batch relay.TurnBatch,
	offerConflictHint string,
	resumeNote string,
) {
	topic := "thread:" + tr.id
	startedMs := at.startedAt.UnixMilli()

	// Ensure resources (lock, heartbeat, token, pool slot, metrics, next admission) ALWAYS release.
	var (
		hbCancel     context.CancelFunc
		hbWG         sync.WaitGroup
		lockMu       sync.Mutex
		lockHeld     bool
		lockResource string
		fencingTok   int64
		lockLostCh   = make(chan error, 1)
	)

	stopHeartbeat := func() {
		if hbCancel != nil {
			hbCancel()
			hbWG.Wait()
			hbCancel = nil
		}
	}

	releaseLock := func() {
		stopHeartbeat()
		lockMu.Lock()
		held := lockHeld
		res := lockResource
		tok := fencingTok
		lockHeld = false
		lockMu.Unlock()

		at.mu.Lock()
		at.lockHeld = false
		at.mu.Unlock()

		if !held || s.deps.Locks == nil {
			return
		}
		relCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.deps.Locks.Release(relCtx, res, tok); err != nil && !errors.Is(err, locks.ErrStaleFencingToken) {
			s.log.Warn("turns: release branch lock failed", "turn_id", at.turnID, "resource", res, "err", err)
		}
		s.appendThreadEvent(context.Background(), tr.id, "lock.released", &v1.LockPayload{
			Resource:     res,
			HolderTurnId: at.turnID,
			FencingToken: tok,
		})
	}

	acquireLock := func(ctx context.Context) error {
		if s.deps.Locks == nil || !tr.isCodeThread() {
			return nil
		}
		lockMu.Lock()
		if lockHeld {
			lockMu.Unlock()
			return nil
		}
		lockMu.Unlock()

		res := locks.BranchResource(tr.repositoryID, tr.branch)
		tok, err := s.deps.Locks.WaitAcquire(ctx, res, locks.Holder{TurnID: at.turnID}, func(held locks.HeldError) {
			s.appendThreadEvent(context.Background(), tr.id, "lock.waiting", &v1.LockPayload{
				Resource:      res,
				HolderTurnId:  held.HolderTurnID,
				FencingToken:  held.FencingToken,
				WaitingTurnId: at.turnID,
			})
			s.appendTurnWaitingInTurn(context.Background(), tr.id, at.turnID, WaitReasonLockHeld, &v1.TurnWaitingDetail{
				LockResource: res,
				ActionKey:    ActionKeyBranchLock,
			})
		})
		if err != nil {
			return err
		}

		lockMu.Lock()
		lockHeld = true
		lockResource = res
		fencingTok = tok
		lockMu.Unlock()

		// Arm the first 15 s heartbeat timer synchronously BEFORE publishing lockHeld=true so
		// the lease is protected immediately and callers observing TurnLockInfo never race with
		// heartbeat startup (Master Plan 11.2, C4).
		hbInterval := s.cfg.LockHeartbeatInterval
		if hbInterval <= 0 {
			hbInterval = s.deps.Locks.HeartbeatInterval()
		}
		var hctx context.Context
		hctx, hbCancel = context.WithCancel(context.Background())
		tickCh := make(chan struct{}, 1)
		firstCancel := s.clock.AfterFunc(hbInterval, func() {
			select {
			case tickCh <- struct{}{}:
			default:
			}
		})
		hbWG.Add(1)
		go func(resource string, token int64, interval time.Duration) {
			defer hbWG.Done()
			s.runLockHeartbeat(hctx, resource, token, interval, tickCh, firstCancel, func(lerr error) {
				select {
				case lockLostCh <- lerr:
				default:
				}
			})
		}(res, tok, hbInterval)

		s.appendThreadEvent(context.Background(), tr.id, "lock.acquired", &v1.LockPayload{
			Resource:     res,
			HolderTurnId: at.turnID,
			FencingToken: tok,
		})

		at.mu.Lock()
		at.lockResource = res
		at.fencingToken = tok
		at.lockHeld = true
		at.mu.Unlock()
		return nil
	}

	finalState := StateFailed
	defer func() {
		releaseLock()
		s.tokens.Revoke(at.turnID, "turn_ended")

		dur := s.clock.Now().Sub(at.startedAt)
		if finalState == StateCompleted {
			s.mu.Lock()
			s.eta.recordTurnDuration(at.backend, dur)
			s.mu.Unlock()
		}
		s.m.ObserveTurnDuration(at.backend, strings.ToLower(string(finalState)), dur)

		// Release slot reservation and active turn references.
		s.mu.Lock()
		if cur, ok := s.runningByThread[tr.id]; ok && cur == at {
			delete(s.runningByThread, tr.id)
		}
		delete(s.runningByTurn, at.turnID)
		s.pools.release(at.grant)
		s.pools.recordMetrics(s.m)
		closed := s.closed
		s.mu.Unlock()

		if at.cancelCtx != nil {
			at.cancelCtx()
		}

		if !closed {
			// On normal completion, auto-offer next queued message in the same thread if one exists.
			if finalState == StateCompleted {
				if head, hasQ, qerr := s.loadHeadQueuedMessage(context.Background(), tr.id); qerr == nil && hasQ && !head.redLine {
					if st, serr := queryThreadStatus(context.Background(), s.deps.Store, tr.id); serr == nil && strings.ToLower(st) != "interrupted" && strings.ToLower(st) != "archived" {
						_, _ = s.Offer(context.Background(), relay.OfferRequest{ThreadID: tr.id})
						return
					}
				}
			}
			// Trigger admission pass immediately so the next waiting thread starts right away!
			s.runAdmissionPass(context.Background())
		}
	}()

	// Check if stopped before we even began setup.
	if st, reason, stopped := checkStopRequested(at); stopped {
		finalState = st
		s.persistTurnEnded(context.Background(), topic, tr.id, at, st, reason, 0, 0, 0)
		return
	}

	// 1. Resolve provider binding & credentials (ZERO sender identity, §0.2 item 5).
	backend := at.backend
	profile := at.profile
	model := s.cfg.DefaultModel
	effort := ""
	orgID := firstNonEmpty(tr.orgID, s.cfg.DefaultOrgID)
	var creds adapters.ProviderCreds
	if s.deps.Providers != nil {
		role := profile
		if isCodingExecutor(backend) {
			role = backend
		}
		resolved, rerr := s.deps.Providers.Resolve(runCtx, tr.projectID, tr.id, role)
		if rerr == nil {
			if resolved.Backend != "" {
				backend = resolved.Backend
			}
			if resolved.Profile != "" {
				profile = resolved.Profile
			}
			if resolved.Model != "" {
				model = resolved.Model
			}
			effort = resolved.Effort
			if resolved.OrgID != "" {
				orgID = resolved.OrgID
			}
			creds = resolved.Creds
			at.accountID = firstNonEmpty(resolved.AccountID, creds.AccountID)
		} else if !errors.Is(rerr, providers.ErrNotFound) {
			// Surface hard provider errors (budget_cap, quota, terms_check_missing, secrets_locked).
			endReason := mapProviderResolveError(rerr)
			endSt := StateFailed
			if endReason == EndReasonBudgetCap {
				endSt = StateStopped
			}
			finalState = endSt
			s.persistTurnEnded(context.Background(), topic, tr.id, at, endSt, endReason, 0, 0, 0)
			return
		}
	}
	at.model = model
	at.effort = effort
	at.orgID = orgID

	// 2. Admission-time nullable budget check (R50): check ONLY when HasAnyCap returns true!
	scopes := tr.budgetScopes(batch.InitiatorID)
	if exceeded, berr := s.checkBudgetIfCapped(runCtx, BudgetCheckRequest{
		Scopes:    scopes,
		TurnID:    at.turnID,
		ThreadID:  tr.id,
		AccountID: at.accountID,
	}); berr != nil {
		s.log.Warn("turns: admission budget check error", "turn_id", at.turnID, "err", berr)
	} else if exceeded {
		finalState = StateStopped
		s.persistTurnEnded(context.Background(), topic, tr.id, at, StateStopped, EndReasonBudgetCap, 0, 0, 0)
		return
	}

	// 3. Look up registered backend adapter.
	if s.deps.Adapters == nil {
		finalState = StateFailed
		s.persistTurnEnded(context.Background(), topic, tr.id, at, StateFailed, EndReasonBackendDown, 0, 0, 0)
		return
	}
	adp, ok := s.deps.Adapters.Get(backend)
	if !ok || adp == nil {
		finalState = StateFailed
		s.persistTurnEnded(context.Background(), topic, tr.id, at, StateFailed, EndReasonBackendDown, 0, 0, 0)
		return
	}

	// 4. Issue 32-byte cryptographically random per-turn MCP token bound to initiator's permissions.
	mcpToken, _, err := s.tokens.Issue(runCtx, IssueTokenRequest{
		TurnID:       at.turnID,
		ThreadID:     tr.id,
		ProjectID:    tr.projectID,
		OrgID:        orgID,
		InitiatorID:  batch.InitiatorID,
		Profile:      profile,
		Backend:      backend,
		RepositoryID: tr.repositoryID,
		Branch:       tr.branch,
		WorkDir:      tr.worktreePath,
	})
	if err != nil {
		finalState = StateStopped
		reason := EndReasonMemberDeactivated
		if !errors.Is(err, ErrTokenRevoked) {
			finalState = StateFailed
			reason = EndReasonBackendError
		}
		s.persistTurnEnded(context.Background(), topic, tr.id, at, finalState, reason, 0, 0, 0)
		return
	}
	at.mu.Lock()
	at.token = mcpToken
	at.adapter = adp
	at.mu.Unlock()

	// 5. Phase 1 default: acquire branch lock eagerly at turn start for code threads (Dev Plan §3.4).
	// When LazyBranchLock is enabled, acquisition defers until the first WriteIntent adapter event.
	if !s.cfg.LazyBranchLock && tr.isCodeThread() {
		if err := acquireLock(runCtx); err != nil {
			if st, reason, stopped := checkStopRequested(at); stopped {
				finalState = st
				s.persistTurnEnded(context.Background(), topic, tr.id, at, st, reason, 0, 0, 0)
				return
			}
			finalState = StateFailed
			s.persistTurnEnded(context.Background(), topic, tr.id, at, StateFailed, EndReasonLockLost, 0, 0, 0)
			return
		}
	}

	// 6. Ensure backend session & start turn (ZERO sender identity in SessionSpec or TurnInput, §0.2 item 5!).
	sessRef, err := adp.EnsureSession(runCtx, adapters.SessionSpec{
		ThreadID:          tr.id,
		ProjectID:         tr.projectID,
		OrgID:             orgID,
		Role:              profile,
		Profile:           profile,
		Model:             model,
		Effort:            effort,
		ProviderAccount:   creds,
		WorkDir:           tr.worktreePath,
		MCPURL:            s.cfg.MCPURL,
		MCPToken:          mcpToken,
		ExistingSessionID: tr.executorSession,
	})
	if err != nil {
		if st, reason, stopped := checkStopRequested(at); stopped {
			finalState = st
			s.persistTurnEnded(context.Background(), topic, tr.id, at, st, reason, 0, 0, 0)
			return
		}
		finalState = StateFailed
		s.persistTurnEnded(context.Background(), topic, tr.id, at, StateFailed, mapAdapterError(err), 0, 0, 0)
		return
	}

	systemContext := buildSystemContext(firstNonEmpty(batch.ConflictHint, offerConflictHint), resumeNote)
	handle, err := adp.StartTurn(runCtx, sessRef, adapters.TurnInput{
		TurnID:        at.turnID,
		Text:          batch.CombinedText,
		Attachments:   attachmentsToAdapterRefs(batch.Attachments),
		SystemContext: systemContext,
		MCPURL:        s.cfg.MCPURL,
		MCPToken:      mcpToken,
		Model:         model,
		Effort:        effort,
	})
	if err != nil {
		if st, reason, stopped := checkStopRequested(at); stopped {
			finalState = st
			s.persistTurnEnded(context.Background(), topic, tr.id, at, st, reason, 0, 0, 0)
			return
		}
		finalState = StateFailed
		s.persistTurnEnded(context.Background(), topic, tr.id, at, StateFailed, mapAdapterError(err), 0, 0, 0)
		return
	}

	at.mu.Lock()
	at.handle = handle
	at.hasHandle = true
	at.state = StateRunning
	alreadyStopped := at.stopRequested
	stopSt := at.forcedEndState
	stopReason := at.stopReason
	cosenders := slices.Clone(at.cosenderIDs)
	at.mu.Unlock()

	// Persist Running state + append `turn.started` event (compatible with reducers.ReduceThread!).
	turnStartedProto := &v1.Turn{
		Id:                at.turnID,
		ThreadId:          tr.id,
		InitiatorId:       batch.InitiatorID,
		CosenderIds:       cosenders,
		State:             v1.TurnState_TURN_STATE_RUNNING,
		Backend:           backend,
		Profile:           profile,
		Model:             model,
		Effort:            effort,
		StartedAt:         proto.Int64(startedMs),
		MergedMessageSeqs: slices.Clone(batch.MergedMessageSeqs),
	}
	if err := s.deps.Store.Tx(context.Background(), func(w *store.Writer) error {
		if _, err := w.ExecContext(context.Background(), `
			UPDATE turn
			SET state = 'Running', backend = ?, profile = ?, model = ?, effort = ?, provider_account_id = ?
			WHERE id = ?`,
			backend, profile, model, effort, at.accountID, at.turnID); err != nil {
			return err
		}
		evSeq, err := appendTypedEventTx(context.Background(), w, topic, "turn.started", &v1.TurnPayload{
			Turn: turnStartedProto,
		})
		if err != nil {
			return err
		}
		if _, err := w.ExecContext(context.Background(), `
			UPDATE thread SET status = 'running', executor_session = ?, last_seq = ?, updated_at = ?
			WHERE id = ?`,
			sessRef.ID, evSeq, s.clock.Now().UTC().UnixMilli(), tr.id); err != nil {
			return err
		}
		return s.auditTx(context.Background(), w, batch.InitiatorID, "turn.started", tr.id, map[string]any{
			"turn_id":             at.turnID,
			"thread_id":           tr.id,
			"initiator_id":        batch.InitiatorID,
			"cosender_ids":        cosenders,
			"backend":             backend,
			"profile":             profile,
			"model":               model,
			"provider_account_id": at.accountID,
			"merged_message_seqs": batch.MergedMessageSeqs,
		})
	}); err != nil {
		_ = adp.Interrupt(context.Background(), handle)
		finalState = StateFailed
		s.persistTurnEnded(context.Background(), topic, tr.id, at, StateFailed, EndReasonBackendError, 0, 0, 0)
		return
	}

	// If Stop raced while StartTurn was in flight, interrupt immediately now that handle is bound.
	if alreadyStopped {
		_ = adp.Interrupt(context.Background(), handle)
		finalState = stopSt
		if finalState == "" {
			finalState = StateStopped
		}
		s.persistTurnEnded(context.Background(), topic, tr.id, at, finalState, stopReason, 0, 0, 0)
		return
	}

	// 7. Set up 10-minute inactivity guard + 6-hour max duration timer via injectable Clock.
	inactivityCh := make(chan struct{}, 1)
	maxDurCh := make(chan struct{}, 1)

	var timerMu sync.Mutex
	var cancelInactivity func()
	resetInactivity := func() {
		timerMu.Lock()
		defer timerMu.Unlock()
		if cancelInactivity != nil {
			cancelInactivity()
		}
		cancelInactivity = s.clock.AfterFunc(s.cfg.InactivityTimeout, func() {
			select {
			case inactivityCh <- struct{}{}:
			default:
			}
		})
	}
	stopTimers := func() {
		timerMu.Lock()
		if cancelInactivity != nil {
			cancelInactivity()
			cancelInactivity = nil
		}
		timerMu.Unlock()
	}

	resetInactivity()
	cancelMaxDur := s.clock.AfterFunc(s.cfg.MaxTurnDuration, func() {
		select {
		case maxDurCh <- struct{}{}:
		default:
		}
	})
	defer func() {
		stopTimers()
		if cancelMaxDur != nil {
			cancelMaxDur()
		}
	}()

	// 8. Pump adapter events until terminal event, inactivity kill, budget cap, lock loss, or stop.
	eventsCh := adp.Events(handle)
	var (
		accumulatedText strings.Builder
		lastItemID      = "msg_0"
		finalTextSent   bool
		sawUsageEvent   bool
		ended           bool
		tokensIn        int64
		tokensOut       int64
		costMicro       int64
		endReason       string
	)

	interruptAndFinish := func(st State, reason string) {
		ended = true
		finalState = st
		endReason = reason
		intCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = adp.Interrupt(intCtx, handle)
		cancel()
		if !finalTextSent && accumulatedText.Len() > 0 {
			s.persistFinalAgentText(context.Background(), topic, tr.id, at.turnID, backend, lastItemID, accumulatedText.String())
			finalTextSent = true
		}
		s.persistTurnEnded(context.Background(), topic, tr.id, at, st, reason, tokensIn, tokensOut, costMicro)
	}

	for !ended {
		select {
		case lerr := <-lockLostCh:
			s.log.Error("turns: branch lock lost during turn", "turn_id", at.turnID, "err", lerr)
			interruptAndFinish(StateFailed, EndReasonLockLost)
			return

		case <-maxDurCh:
			s.log.Warn("turns: max duration reached", "turn_id", at.turnID, "max_duration", s.cfg.MaxTurnDuration)
			interruptAndFinish(StateFailed, EndReasonMaxDuration)
			return

		case <-inactivityCh:
			// Master Plan 11.2 / C4: inactivity kill fires ONLY when no build job is pending for this turn.
			if s.hasPendingBuildJob(context.Background(), at.turnID) {
				resetInactivity()
				continue
			}
			s.log.Warn("turns: executor inactivity timeout", "turn_id", at.turnID, "timeout", s.cfg.InactivityTimeout)
			s.auditStandalone(context.Background(), "system", "turn.killed_inactive", tr.id, map[string]any{
				"turn_id":   at.turnID,
				"thread_id": tr.id,
				"backend":   backend,
				"timeout_s": int64(s.cfg.InactivityTimeout.Seconds()),
			})
			interruptAndFinish(StateFailed, EndReasonInactivityTimeout)
			return

		case ev, open := <-eventsCh:
			if !open {
				// Channel closed without explicit `turn.ended`.
				if st, reason, stopped := checkStopRequested(at); stopped {
					finalState = st
					endReason = reason
				} else {
					finalState = StateFailed
					endReason = EndReasonBackendExited
				}
				if !finalTextSent && accumulatedText.Len() > 0 {
					s.persistFinalAgentText(context.Background(), topic, tr.id, at.turnID, backend, lastItemID, accumulatedText.String())
					finalTextSent = true
				}
				s.persistTurnEnded(context.Background(), topic, tr.id, at, finalState, endReason, tokensIn, tokensOut, costMicro)
				return
			}

			// Any adapter event resets the 10-minute inactivity timer.
			resetInactivity()

			if ev.Kind == adapters.EventKindUnmapped || ev.Kind == "" {
				continue
			}

			// Lazy branch-lock acquisition on first WriteIntent signal in a code thread (Master Plan C4).
			if ev.WriteIntent && tr.isCodeThread() {
				if err := acquireLock(runCtx); err != nil {
					if st, reason, stopped := checkStopRequested(at); stopped {
						interruptAndFinish(st, reason)
						return
					}
					interruptAndFinish(StateFailed, EndReasonLockLost)
					return
				}
			}

			// Handle usage metering + V6 nullable budget check (R50, Q6).
			if ev.Kind == "agent.usage" && ev.Usage != nil {
				sawUsageEvent = true
				tokensIn += ev.Usage.TokensIn
				tokensOut += ev.Usage.TokensOut
				costMicro += ev.Usage.CostMicro

				// Emit cumulative agent.usage so reducers.ReduceThread sees exact turn totals.
				s.appendThreadEvent(context.Background(), tr.id, "agent.usage", &v1.AgentUsage{
					TurnId:    at.turnID,
					TokensIn:  tokensIn,
					TokensOut: tokensOut,
					CostMicro: costMicro,
				})

				// ALWAYS meter usage (even when all budget caps are null / Unlimited, R50).
				s.recordUsageEntry(context.Background(), UsageEntry{
					TurnID:            at.turnID,
					OrgID:             orgID,
					ProjectID:         tr.projectID,
					ThreadID:          tr.id,
					MemberID:          batch.InitiatorID,
					ProviderAccountID: firstNonEmpty(ev.Usage.AccountID, at.accountID),
					Model:             firstNonEmpty(ev.Usage.Model, model),
					TokensIn:          ev.Usage.TokensIn,
					TokensOut:         ev.Usage.TokensOut,
					CostMicro:         ev.Usage.CostMicro,
					At:                s.clock.Now().UTC().UnixMilli(),
				})

				// Check budget ONLY when at least one cap is non-null (R50 / Q6)!
				exceeded, berr := s.checkBudgetIfCapped(context.Background(), BudgetCheckRequest{
					Scopes:        scopes,
					TurnID:        at.turnID,
					ThreadID:      tr.id,
					AccountID:     at.accountID,
					TurnTokensIn:  tokensIn,
					TurnTokensOut: tokensOut,
					TurnCostMicro: costMicro,
				})
				if berr != nil {
					s.log.Warn("turns: mid-turn budget check failed", "turn_id", at.turnID, "err", berr)
				} else if exceeded {
					interruptAndFinish(StateStopped, EndReasonBudgetCap)
					return
				}
				continue
			}

			switch ev.Kind {
			case "agent.text.delta":
				if atMsg, ok := ev.Payload.(*v1.AgentText); ok && atMsg != nil {
					cp := proto.Clone(atMsg).(*v1.AgentText)
					if cp.TurnId == "" {
						cp.TurnId = at.turnID
					}
					accumulatedText.WriteString(cp.GetText())
					if cp.GetItemId() != "" {
						lastItemID = cp.GetItemId()
					}
					s.transitionBackToRunningIfSteering(at)
					s.appendThreadEvent(context.Background(), tr.id, "agent.text.delta", cp)
				}

			case "agent.text.final":
				finalTextSent = true
				if atMsg, ok := ev.Payload.(*v1.AgentText); ok && atMsg != nil {
					s.persistFinalAgentText(context.Background(), topic, tr.id, at.turnID, backend,
						firstNonEmpty(atMsg.GetItemId(), lastItemID), atMsg.GetText())
				}

			case "agent.question":
				if qMsg, ok := ev.Payload.(*v1.AgentQuestion); ok && qMsg != nil {
					cp := proto.Clone(qMsg).(*v1.AgentQuestion)
					if cp.TurnId == "" {
						cp.TurnId = at.turnID
					}
					s.appendThreadEventWithStatus(context.Background(), tr.id, "agent.question", cp, "needs_input")
				}

			case "turn.ended":
				ended = true
				if ev.Usage != nil && !sawUsageEvent {
					tokensIn += ev.Usage.TokensIn
					tokensOut += ev.Usage.TokensOut
					costMicro += ev.Usage.CostMicro
					s.recordUsageEntry(context.Background(), UsageEntry{
						TurnID:            at.turnID,
						OrgID:             orgID,
						ProjectID:         tr.projectID,
						ThreadID:          tr.id,
						MemberID:          batch.InitiatorID,
						ProviderAccountID: firstNonEmpty(ev.Usage.AccountID, at.accountID),
						Model:             firstNonEmpty(ev.Usage.Model, model),
						TokensIn:          ev.Usage.TokensIn,
						TokensOut:         ev.Usage.TokensOut,
						CostMicro:         ev.Usage.CostMicro,
						At:                s.clock.Now().UTC().UnixMilli(),
					})
				}
				if ev.Outcome != nil && ev.Outcome.EndReason == EndReasonQuota && s.deps.Usage != nil && at.accountID != "" {
					_ = s.deps.Usage.MarkWindowExhausted(context.Background(), at.accountID, ev.Outcome.ResetAt)
				}
				if !finalTextSent && accumulatedText.Len() > 0 {
					s.persistFinalAgentText(context.Background(), topic, tr.id, at.turnID, backend, lastItemID, accumulatedText.String())
					finalTextSent = true
				}
				finalState, endReason = resolveAdapterTurnEnd(at, ev)
				s.persistTurnEnded(context.Background(), topic, tr.id, at, finalState, endReason, tokensIn, tokensOut, costMicro)
				return

			default:
				if ev.Payload != nil {
					s.appendThreadEvent(context.Background(), tr.id, ev.Kind, stampTurnID(ev.Payload, at.turnID))
				}
			}
		}
	}
}

// superviseRun executes a non-thread Hermes run (reporter or automation) submitted via StartRun.
func (s *Scheduler) superviseRun(runCtx context.Context, at *activeTurn, req RunRequest) {
	startedMs := at.startedAt.UnixMilli()
	var (
		outcome = RunOutcome{
			RunID: at.runID,
			State: StateFailed,
		}
	)

	// Persist initial `run` row in SQLite.
	_ = s.deps.Store.Tx(context.Background(), func(w *store.Writer) error {
		_, err := w.ExecContext(context.Background(), `
			INSERT INTO run (id, kind, ref_id, initiator_id, state, started_at, summary)
			VALUES (?, ?, ?, ?, 'Running', ?, '')`,
			at.runID, string(req.Kind), req.RefID, req.InitiatorID, startedMs)
		return err
	})

	defer func() {
		s.tokens.Revoke(at.runID, "run_ended")
		endedMs := s.clock.Now().UTC().UnixMilli()
		dur := s.clock.Now().Sub(at.startedAt)
		if outcome.State == StateCompleted {
			s.mu.Lock()
			s.eta.recordTurnDuration(at.backend, dur)
			s.mu.Unlock()
		}
		s.m.ObserveTurnDuration(at.backend, strings.ToLower(string(outcome.State)), dur)

		_ = s.deps.Store.Tx(context.Background(), func(w *store.Writer) error {
			_, err := w.ExecContext(context.Background(), `
				UPDATE run SET state = ?, ended_at = ?, summary = ? WHERE id = ?`,
				string(outcome.State), endedMs, outcome.EndReason, at.runID)
			return err
		})

		s.mu.Lock()
		delete(s.runningByRun, at.runID)
		s.pools.release(at.grant)
		s.pools.recordMetrics(s.m)
		closed := s.closed
		s.mu.Unlock()

		if at.cancelCtx != nil {
			at.cancelCtx()
		}

		if at.runDone != nil {
			select {
			case at.runDone <- outcome:
			default:
			}
			close(at.runDone)
		}

		if !closed {
			s.runAdmissionPass(context.Background())
		}
	}()

	if st, reason, stopped := checkStopRequested(at); stopped {
		outcome.State = st
		outcome.EndReason = reason
		return
	}

	if s.deps.Adapters == nil {
		outcome.EndReason = EndReasonBackendDown
		outcome.Err = ErrAdapterNotFound
		return
	}
	adp, ok := s.deps.Adapters.Get(at.backend)
	if !ok || adp == nil {
		outcome.EndReason = EndReasonBackendDown
		outcome.Err = ErrAdapterNotFound
		return
	}

	model := firstNonEmpty(req.Model, s.cfg.DefaultModel)
	effort := req.Effort
	orgID := firstNonEmpty(req.OrgID, s.cfg.DefaultOrgID)
	var creds adapters.ProviderCreds
	if s.deps.Providers != nil {
		if resolved, rerr := s.deps.Providers.Resolve(runCtx, req.ProjectID, "", at.profile); rerr == nil {
			if resolved.Model != "" {
				model = resolved.Model
			}
			if resolved.Effort != "" {
				effort = resolved.Effort
			}
			if resolved.OrgID != "" {
				orgID = resolved.OrgID
			}
			creds = resolved.Creds
			at.accountID = firstNonEmpty(resolved.AccountID, creds.AccountID)
		}
	}

	mcpToken, _, err := s.tokens.Issue(runCtx, IssueTokenRequest{
		RunID:       at.runID,
		ProjectID:   req.ProjectID,
		OrgID:       orgID,
		InitiatorID: req.InitiatorID,
		Profile:     at.profile,
		Backend:     at.backend,
		WorkDir:     req.WorkDir,
	})
	if err != nil {
		outcome.EndReason = EndReasonBackendError
		outcome.Err = err
		return
	}
	at.mu.Lock()
	at.token = mcpToken
	at.adapter = adp
	at.mu.Unlock()

	sessRef, err := adp.EnsureSession(runCtx, adapters.SessionSpec{
		ThreadID:        at.runID,
		ProjectID:       req.ProjectID,
		OrgID:           orgID,
		Role:            at.profile,
		Profile:         at.profile,
		Model:           model,
		Effort:          effort,
		ProviderAccount: creds,
		WorkDir:         req.WorkDir,
		MCPURL:          s.cfg.MCPURL,
		MCPToken:        mcpToken,
		SystemPrompt:    req.SystemPrompt,
	})
	if err != nil {
		outcome.EndReason = mapAdapterError(err)
		outcome.Err = err
		return
	}

	handle, err := adp.StartTurn(runCtx, sessRef, adapters.TurnInput{
		TurnID:   at.runID,
		Text:     req.Prompt,
		MCPURL:   s.cfg.MCPURL,
		MCPToken: mcpToken,
		Model:    model,
		Effort:   effort,
	})
	if err != nil {
		outcome.EndReason = mapAdapterError(err)
		outcome.Err = err
		return
	}

	at.mu.Lock()
	at.handle = handle
	at.hasHandle = true
	at.state = StateRunning
	at.mu.Unlock()

	inactivityCh := make(chan struct{}, 1)
	var timerMu sync.Mutex
	var cancelInactivity func()
	resetInactivity := func() {
		timerMu.Lock()
		defer timerMu.Unlock()
		if cancelInactivity != nil {
			cancelInactivity()
		}
		cancelInactivity = s.clock.AfterFunc(s.cfg.InactivityTimeout, func() {
			select {
			case inactivityCh <- struct{}{}:
			default:
			}
		})
	}
	resetInactivity()
	defer func() {
		timerMu.Lock()
		if cancelInactivity != nil {
			cancelInactivity()
		}
		timerMu.Unlock()
	}()

	var textBuf strings.Builder
	var sawUsage bool
	eventsCh := adp.Events(handle)
	scopes := runBudgetScopes(req, orgID)

	for {
		select {
		case <-inactivityCh:
			_ = adp.Interrupt(context.Background(), handle)
			outcome.State = StateFailed
			outcome.EndReason = EndReasonInactivityTimeout
			outcome.Text = textBuf.String()
			return

		case ev, open := <-eventsCh:
			if !open {
				if st, reason, stopped := checkStopRequested(at); stopped {
					outcome.State = st
					outcome.EndReason = reason
				} else {
					outcome.State = StateFailed
					outcome.EndReason = EndReasonBackendExited
				}
				outcome.Text = textBuf.String()
				return
			}
			resetInactivity()
			if ev.Kind == "agent.usage" && ev.Usage != nil {
				sawUsage = true
				outcome.TokensIn += ev.Usage.TokensIn
				outcome.TokensOut += ev.Usage.TokensOut
				outcome.CostMicro += ev.Usage.CostMicro
				s.recordUsageEntry(context.Background(), UsageEntry{
					RunID:             at.runID,
					OrgID:             orgID,
					ProjectID:         req.ProjectID,
					MemberID:          req.InitiatorID,
					ProviderAccountID: firstNonEmpty(ev.Usage.AccountID, at.accountID),
					Model:             firstNonEmpty(ev.Usage.Model, model),
					TokensIn:          ev.Usage.TokensIn,
					TokensOut:         ev.Usage.TokensOut,
					CostMicro:         ev.Usage.CostMicro,
					At:                s.clock.Now().UTC().UnixMilli(),
				})
				if exceeded, _ := s.checkBudgetIfCapped(context.Background(), BudgetCheckRequest{
					Scopes:        scopes,
					TurnID:        at.runID,
					AccountID:     at.accountID,
					TurnTokensIn:  outcome.TokensIn,
					TurnTokensOut: outcome.TokensOut,
					TurnCostMicro: outcome.CostMicro,
				}); exceeded {
					_ = adp.Interrupt(context.Background(), handle)
					outcome.State = StateStopped
					outcome.EndReason = EndReasonBudgetCap
					outcome.Text = textBuf.String()
					return
				}
				continue
			}
			switch ev.Kind {
			case "agent.text.delta":
				if t, ok := ev.Payload.(*v1.AgentText); ok && t != nil {
					textBuf.WriteString(t.GetText())
				}
			case "agent.text.final":
				if t, ok := ev.Payload.(*v1.AgentText); ok && t != nil {
					textBuf.Reset()
					textBuf.WriteString(t.GetText())
				}
			case "turn.ended":
				if ev.Usage != nil && !sawUsage {
					outcome.TokensIn += ev.Usage.TokensIn
					outcome.TokensOut += ev.Usage.TokensOut
					outcome.CostMicro += ev.Usage.CostMicro
				}
				outcome.State, outcome.EndReason = resolveAdapterTurnEnd(at, ev)
				outcome.Text = textBuf.String()
				return
			}
		}
	}
}

// runLockHeartbeat renews the branch lock every `interval` (default 15 s) using Scheduler's
// injectable Clock until ctx ends or locks.Manager.Heartbeat fails (e.g. ErrStaleFencingToken).
func (s *Scheduler) runLockHeartbeat(
	ctx context.Context,
	resource string,
	token int64,
	interval time.Duration,
	tickCh chan struct{},
	firstCancel func(),
	onLost func(error),
) {
	if interval <= 0 {
		interval = locks.DefaultHeartbeat
	}
	scheduleNext := func() func() {
		return s.clock.AfterFunc(interval, func() {
			select {
			case tickCh <- struct{}{}:
			default:
			}
		})
	}
	cancel := firstCancel
	if cancel == nil {
		cancel = scheduleNext()
	}
	defer func() {
		if cancel != nil {
			cancel()
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tickCh:
			if ctx.Err() != nil {
				return
			}
			if err := s.deps.Locks.Heartbeat(ctx, resource, token); err != nil {
				if ctx.Err() != nil {
					return
				}
				if onLost != nil {
					onLost(err)
				}
				return
			}
			cancel = scheduleNext()
		}
	}
}

// checkBudgetIfCapped enforces the V6 R50 / Q6 invariant:
//   - Calls HasAnyCap first. When ALL caps are null (Unlimited), returns (false, nil) immediately
//     WITHOUT calling CheckBudget, producing ZERO warnings, ZERO banners, and ZERO stops!
//   - When at least one cap is non-null, calls CheckBudget and returns (true, nil) if exceeded.
func (s *Scheduler) checkBudgetIfCapped(ctx context.Context, req BudgetCheckRequest) (bool, error) {
	if s.deps.Budgets != nil {
		hasCap, err := s.deps.Budgets.HasAnyCap(ctx, req.Scopes)
		if err != nil {
			return false, err
		}
		if !hasCap {
			return false, nil
		}
		res, err := s.deps.Budgets.CheckBudget(ctx, req)
		if err != nil {
			return false, err
		}
		return !res.Allowed && !res.Unlimited, nil
	}

	// Default SQLite nullable budget check: skip spend queries entirely when every cap is NULL.
	hasCap, err := sqlHasAnyBudgetCap(ctx, s.deps.Store, req.Scopes)
	if err != nil || !hasCap {
		return false, err
	}
	res, err := sqlCheckBudget(ctx, s.deps.Store, req)
	if err != nil {
		return false, err
	}
	return !res.Allowed && !res.Unlimited, nil
}

func (s *Scheduler) recordUsageEntry(ctx context.Context, entry UsageEntry) {
	if s.deps.Usage != nil {
		if err := s.deps.Usage.RecordUsage(ctx, entry); err != nil {
			s.log.Warn("turns: usage meter record failed", "turn_id", entry.TurnID, "err", err)
		}
		return
	}
	// Built-in SQLite usage metering fallback (always on even when budgets are Unlimited, R50).
	at := entry.At
	if at == 0 {
		at = s.clock.Now().UTC().UnixMilli()
	}
	if err := s.deps.Store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			INSERT INTO usage (id, turn_id, run_id, org_id, provider_account_id, model, tokens_in, tokens_out, cost_micro, at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			newUsgID(), nullIfEmpty(entry.TurnID), nullIfEmpty(entry.RunID),
			nullIfEmpty(entry.OrgID), nullIfEmpty(entry.ProviderAccountID),
			nullIfEmpty(entry.Model), entry.TokensIn, entry.TokensOut, entry.CostMicro, at)
		return err
	}); err != nil {
		s.log.Warn("turns: insert usage row failed", "turn_id", entry.TurnID, "err", err)
	}
}

func (s *Scheduler) hasPendingBuildJob(ctx context.Context, turnID string) bool {
	if s.deps.BuildQueue == nil || turnID == "" {
		return false
	}
	n, err := s.deps.BuildQueue.PendingFor(ctx, turnID)
	return err == nil && n > 0
}

func (s *Scheduler) transitionBackToRunningIfSteering(at *activeTurn) {
	at.mu.Lock()
	changed := at.state == StateSteering || at.state == StateWaiting
	if changed {
		at.state = StateRunning
	}
	at.mu.Unlock()
	if changed {
		_ = s.deps.Store.Tx(context.Background(), func(w *store.Writer) error {
			_, err := w.ExecContext(context.Background(),
				`UPDATE turn SET state = 'Running' WHERE id = ? AND state IN ('Steering', 'Waiting')`, at.turnID)
			return err
		})
	}
}

func (s *Scheduler) appendThreadEvent(ctx context.Context, threadID, evType string, payload proto.Message) {
	nowMs := s.clock.Now().UTC().UnixMilli()
	topic := "thread:" + threadID
	if err := s.deps.Store.Tx(ctx, func(w *store.Writer) error {
		seq, err := appendTypedEventTx(ctx, w, topic, evType, payload)
		if err != nil {
			return err
		}
		_, err = w.ExecContext(ctx, `UPDATE thread SET last_seq = ?, updated_at = ? WHERE id = ?`, seq, nowMs, threadID)
		return err
	}); err != nil {
		s.log.Warn("turns: append thread event failed", "thread_id", threadID, "type", evType, "err", err)
	}
}

func (s *Scheduler) appendThreadEventWithStatus(ctx context.Context, threadID, evType string, payload proto.Message, threadStatus string) {
	nowMs := s.clock.Now().UTC().UnixMilli()
	topic := "thread:" + threadID
	if err := s.deps.Store.Tx(ctx, func(w *store.Writer) error {
		seq, err := appendTypedEventTx(ctx, w, topic, evType, payload)
		if err != nil {
			return err
		}
		_, err = w.ExecContext(ctx, `UPDATE thread SET status = ?, last_seq = ?, updated_at = ? WHERE id = ?`,
			threadStatus, seq, nowMs, threadID)
		return err
	}); err != nil {
		s.log.Warn("turns: append thread event with status failed", "thread_id", threadID, "type", evType, "err", err)
	}
}

func (s *Scheduler) appendTurnWaitingInTurn(ctx context.Context, threadID, turnID, reason string, detail *v1.TurnWaitingDetail) {
	nowMs := s.clock.Now().UTC().UnixMilli()
	topic := "thread:" + threadID
	_ = s.deps.Store.Tx(ctx, func(w *store.Writer) error {
		seq, err := appendTypedEventTx(ctx, w, topic, "turn.waiting", &v1.TurnWaiting{
			TurnId: turnID,
			Reason: reason,
			Detail: detail,
		})
		if err != nil {
			return err
		}
		_, err = w.ExecContext(ctx, `UPDATE thread SET status = 'waiting', last_seq = ?, updated_at = ? WHERE id = ?`,
			seq, nowMs, threadID)
		return err
	})
}

func (s *Scheduler) persistFinalAgentText(ctx context.Context, topic, threadID, turnID, backend, itemID, text string) {
	agentMsgID := newMsgID()
	nowMs := s.clock.Now().UTC().UnixMilli()
	if err := s.deps.Store.Tx(ctx, func(w *store.Writer) error {
		nextSeq, err := nextTopicSeqTx(ctx, w, topic)
		if err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `
			INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, mode, state, text, attachments, turn_id, created_at)
			VALUES (?, ?, ?, ?, ?, 'agent', '', 'answered', ?, '[]', ?, ?)`,
			agentMsgID, threadID, nextSeq, "agent:"+backend, "agent_"+turnID+"_"+agentMsgID, text, turnID, nowMs); err != nil {
			return err
		}
		seq, err := appendTypedEventTx(ctx, w, topic, "agent.text.final", &v1.AgentText{
			TurnId:    turnID,
			ItemId:    itemID,
			Text:      text,
			MessageId: agentMsgID,
		})
		if err != nil {
			return err
		}
		_, err = w.ExecContext(ctx, `UPDATE thread SET last_seq = ?, updated_at = ? WHERE id = ?`, seq, nowMs, threadID)
		return err
	}); err != nil {
		s.log.Warn("turns: persist agent.text.final failed", "thread_id", threadID, "turn_id", turnID, "err", err)
	}
}

func (s *Scheduler) persistTurnEnded(
	ctx context.Context,
	topic, threadID string,
	at *activeTurn,
	state State,
	endReason string,
	tokensIn, tokensOut, costMicro int64,
) {
	endedMs := s.clock.Now().UTC().UnixMilli()
	at.mu.Lock()
	at.state = state
	cosenders := slices.Clone(at.cosenderIDs)
	mergedSeqs := slices.Clone(at.mergedSeqs)
	initiatorID := at.initiatorID
	at.mu.Unlock()

	threadStatus := "idle"
	switch state {
	case StateStopped:
		threadStatus = "stopped"
	case StateInterrupted:
		threadStatus = "interrupted"
	}

	turnProto := &v1.Turn{
		Id:                at.turnID,
		ThreadId:          threadID,
		InitiatorId:       initiatorID,
		CosenderIds:       cosenders,
		State:             state.ToProto(),
		Backend:           at.backend,
		Profile:           at.profile,
		Model:             at.model,
		Effort:            at.effort,
		StartedAt:         proto.Int64(at.startedAt.UnixMilli()),
		EndedAt:           proto.Int64(endedMs),
		TokensIn:          tokensIn,
		TokensOut:         tokensOut,
		CostMicro:         costMicro,
		EndReason:         endReason,
		MergedMessageSeqs: mergedSeqs,
	}

	if err := s.deps.Store.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `
			UPDATE turn
			SET state = ?, cosender_ids = ?, ended_at = ?, tokens_in = ?, tokens_out = ?, cost_micro = ?, end_reason = ?
			WHERE id = ?`,
			string(state), encodeCosenderIDs(cosenders), endedMs, tokensIn, tokensOut, costMicro, endReason, at.turnID); err != nil {
			return err
		}
		if state == StateCompleted {
			if _, err := w.ExecContext(ctx, `
				UPDATE message SET state = 'answered'
				WHERE turn_id = ? AND LOWER(state) = 'in_turn'`, at.turnID); err != nil {
				return err
			}
		}
		seq, err := appendTypedEventTx(ctx, w, topic, "turn.ended", &v1.TurnPayload{Turn: turnProto})
		if err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `
			UPDATE thread SET status = ?, last_seq = ?, updated_at = ?
			WHERE id = ? AND LOWER(status) <> 'archived'`,
			threadStatus, seq, endedMs, threadID); err != nil {
			return err
		}
		return s.auditTx(ctx, w, initiatorID, "turn.ended", threadID, map[string]any{
			"turn_id":    at.turnID,
			"thread_id":  threadID,
			"state":      string(state),
			"end_reason": endReason,
			"tokens_in":  tokensIn,
			"tokens_out": tokensOut,
			"cost_micro": costMicro,
		})
	}); err != nil {
		s.log.Error("turns: persist turn.ended failed", "thread_id", threadID, "turn_id", at.turnID, "err", err)
	}
}

func checkStopRequested(at *activeTurn) (State, string, bool) {
	at.mu.Lock()
	defer at.mu.Unlock()
	if !at.stopRequested {
		return "", "", false
	}
	st := at.forcedEndState
	if st == "" {
		st = StateStopped
	}
	return st, at.stopReason, true
}

func resolveAdapterTurnEnd(at *activeTurn, ev adapters.AdapterEvent) (State, string) {
	// If the scheduler explicitly requested a stop (e.g. stopped_by_user, budget_cap,
	// member_deactivated, kill_switch), preserve the scheduler's authoritative state and reason.
	if st, reason, stopped := checkStopRequested(at); stopped {
		return st, reason
	}

	var protoState v1.TurnState
	var endReason string
	if tp, ok := ev.Payload.(*v1.TurnPayload); ok && tp != nil && tp.GetTurn() != nil {
		protoState = tp.GetTurn().GetState()
		endReason = tp.GetTurn().GetEndReason()
	}
	if ev.Outcome != nil {
		if endReason == "" {
			endReason = ev.Outcome.EndReason
		}
		if protoState == v1.TurnState_TURN_STATE_UNSPECIFIED {
			switch strings.ToLower(strings.TrimSpace(ev.Outcome.State)) {
			case "completed":
				protoState = v1.TurnState_TURN_STATE_COMPLETED
			case "stopped":
				protoState = v1.TurnState_TURN_STATE_STOPPED
			case "interrupted":
				protoState = v1.TurnState_TURN_STATE_INTERRUPTED
			case "failed":
				protoState = v1.TurnState_TURN_STATE_FAILED
			}
		}
	}
	switch protoState {
	case v1.TurnState_TURN_STATE_COMPLETED:
		return StateCompleted, endReason
	case v1.TurnState_TURN_STATE_STOPPED:
		return StateStopped, firstNonEmpty(endReason, EndReasonStoppedByUser)
	case v1.TurnState_TURN_STATE_INTERRUPTED:
		return StateInterrupted, endReason
	default:
		return StateFailed, firstNonEmpty(endReason, EndReasonBackendError)
	}
}

func mapAdapterError(err error) string {
	var ae *adapters.Error
	if errors.As(err, &ae) && ae.Reason != "" {
		return ae.Reason
	}
	return EndReasonBackendDown
}

func mapProviderResolveError(err error) string {
	switch {
	case errors.Is(err, providers.ErrBudgetCap):
		return EndReasonBudgetCap
	case errors.Is(err, providers.ErrQuotaExhausted):
		return EndReasonQuota
	case errors.Is(err, providers.ErrTermsCheckMissing):
		return "terms_check_missing"
	default:
		return EndReasonBackendDown
	}
}

func buildSystemContext(conflictHint, resumeNote string) string {
	parts := make([]string, 0, 2)
	if h := strings.TrimSpace(conflictHint); h != "" {
		parts = append(parts, h)
	}
	if n := strings.TrimSpace(resumeNote); n != "" {
		parts = append(parts, "Resume context: "+n)
	}
	return strings.Join(parts, "\n\n")
}

func runBudgetScopes(req RunRequest, orgID string) []BudgetScope {
	var scopes []BudgetScope
	if req.InitiatorID != "" && req.InitiatorID != "system" {
		scopes = append(scopes, BudgetScope{ScopeKind: "member", ScopeID: req.InitiatorID, Period: "month"})
	}
	if req.ProjectID != "" {
		scopes = append(scopes, BudgetScope{ScopeKind: "project", ScopeID: req.ProjectID, Period: "month"})
	}
	if orgID != "" {
		scopes = append(scopes, BudgetScope{ScopeKind: "organization", ScopeID: orgID, Period: "month"})
	}
	return scopes
}

func stampTurnID(payload proto.Message, turnID string) proto.Message {
	switch p := payload.(type) {
	case *v1.AgentText:
		cp := proto.Clone(p).(*v1.AgentText)
		if cp.TurnId == "" {
			cp.TurnId = turnID
		}
		return cp
	case *v1.AgentPlan:
		cp := proto.Clone(p).(*v1.AgentPlan)
		if cp.TurnId == "" {
			cp.TurnId = turnID
		}
		return cp
	case *v1.AgentTool:
		cp := proto.Clone(p).(*v1.AgentTool)
		if cp.TurnId == "" {
			cp.TurnId = turnID
		}
		return cp
	case *v1.AgentTerminalOutput:
		cp := proto.Clone(p).(*v1.AgentTerminalOutput)
		if cp.TurnId == "" {
			cp.TurnId = turnID
		}
		return cp
	case *v1.AgentFileChanged:
		cp := proto.Clone(p).(*v1.AgentFileChanged)
		if cp.TurnId == "" {
			cp.TurnId = turnID
		}
		return cp
	default:
		return payload
	}
}
