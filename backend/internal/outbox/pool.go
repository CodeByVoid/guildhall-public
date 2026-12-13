package outbox

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

type workItem struct {
	id     string
	target string
	notice bool
}

// Start launches the profile-bounded worker pool (2 goroutines on lean, 4 on standard/plus).
//
// CRITICAL CRASH-RECOVERY INVARIANT (Dev Plan §0.2 items 10 & 21; Master Plan 11.4 step 5):
// Start hydrates blockedTargets for any pre-existing Uncertain non-notice rows in SQLite,
// but NEVER automatically scans or dispatches pre-existing Planned or Uncertain rows left over
// from a previous boot.
func (e *Engine) Start(ctx context.Context) error {
	if err := e.hydrateBlockedTargets(ctx); err != nil {
		return fmt.Errorf("outbox: hydrate blocked targets: %w", err)
	}

	e.schedMu.Lock()
	if e.stopped {
		e.schedMu.Unlock()
		return ErrStopped
	}
	if e.started {
		e.schedMu.Unlock()
		return nil
	}
	runCtx, cancel := context.WithCancel(ctx)
	e.started = true
	e.runCancel = cancel
	workers := e.workers
	e.wg.Add(workers)
	e.schedMu.Unlock()

	for i := 0; i < workers; i++ {
		go e.workerLoop(runCtx)
	}
	e.signalWakeIfRunnable()
	return nil
}

// Stop halts the worker pool and waits for all worker goroutines to exit.
func (e *Engine) Stop() {
	e.schedMu.Lock()
	if e.stopped {
		e.schedMu.Unlock()
		return
	}
	e.stopped = true
	close(e.stopCh)
	cancel := e.runCancel
	e.schedMu.Unlock()

	if cancel != nil {
		cancel()
	}
	e.wg.Wait()
}

// Enqueue schedules a Planned side effect for asynchronous execution by the worker pool.
// Use this when explicitly authorizing execution of a ManualDispatch intent or after a person
// presses Continue on an interrupted thread.
func (e *Engine) Enqueue(ctx context.Context, id string) error {
	se, err := e.Get(ctx, id)
	if err != nil {
		return err
	}
	if se.State != StatePlanned {
		return fmt.Errorf("%w: cannot enqueue %s in state %s", ErrInvalidTransition, id, se.State)
	}
	e.enqueueInternal(se.ID, se.Target, se.Notice, false)
	return nil
}

// Execute synchronously executes one Planned side effect by ID:
//  1. Acquires per-ID and per-target (for non-notice intents) execution exclusivity.
//  2. Transitions Planned -> Executing in SQLite and commits BEFORE calling the remote.
//  3. Verifies any attached branch/repo/devinfo lock fencing token BEFORE calling the remote.
//  4. Invokes the kind's registered Executor with deterministic idempotency key and timeout,
//     applying C19's proven-no-effect retry policy (max 3; 2s/8s/30s) and immediately marking
//     timeout-after-send as Uncertain.
//  5. Finalizes via Confirm, Fail, or MarkUncertain.
func (e *Engine) Execute(ctx context.Context, id string) (SideEffect, error) {
	se, err := e.Get(ctx, id)
	if err != nil {
		return SideEffect{}, err
	}
	if se.State != StatePlanned {
		return SideEffect{}, fmt.Errorf("%w: cannot execute %s in state %s", ErrInvalidTransition, id, se.State)
	}

	if err := e.claimDirect(se.ID, se.Target, se.Notice); err != nil {
		return SideEffect{}, err
	}
	defer e.releaseDirect(se.ID, se.Target, se.Notice)

	return e.executeClaimed(ctx, se.ID)
}

func (e *Engine) claimDirect(id, target string, notice bool) error {
	e.schedMu.Lock()
	defer e.schedMu.Unlock()
	if e.inFlight[id] {
		return fmt.Errorf("%w: %s is already executing", ErrInvalidTransition, id)
	}
	if !notice && e.activeTargets[target] > 0 {
		return &TargetBlockedError{Target: target, BlockerState: StateExecuting}
	}
	e.inFlight[id] = true
	if !notice {
		e.activeTargets[target]++
	}
	return nil
}

func (e *Engine) releaseDirect(id, target string, notice bool) {
	e.schedMu.Lock()
	delete(e.inFlight, id)
	if !notice && e.activeTargets[target] > 0 {
		e.activeTargets[target]--
	}
	e.schedMu.Unlock()
	e.signalWakeIfRunnable()
}

func (e *Engine) workerLoop(ctx context.Context) {
	defer e.wg.Done()
	for {
		item, hasMore, ok := e.popNextRunnable()
		if ok {
			if hasMore {
				e.signalWake()
			}
			e.runWorkerItem(ctx, item)
			e.signalWakeIfRunnable()
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-e.stopCh:
			return
		case <-e.wakeCh:
		}
	}
}

func (e *Engine) runWorkerItem(ctx context.Context, item workItem) {
	var requeueBlocked bool
	defer func() {
		e.schedMu.Lock()
		delete(e.inFlight, item.id)
		e.activeTotal--
		if !item.notice && e.activeTargets[item.target] > 0 {
			e.activeTargets[item.target]--
		}
		if requeueBlocked {
			e.blockedTargets[item.target] = true
			e.prependTargetLocked(item.id, item.target)
		}
		e.schedMu.Unlock()
	}()

	_, err := e.executeClaimed(ctx, item.id)
	if err == nil {
		return
	}
	var blocked *TargetBlockedError
	if errors.As(err, &blocked) {
		requeueBlocked = true
		e.cfg.Logger.Info("outbox target paused pending earlier side effect",
			"side_effect_id", item.id, "target", item.target,
			"blocker_id", blocked.BlockerID, "blocker_state", string(blocked.BlockerState))
		return
	}
	if errors.Is(err, ErrInvalidTransition) || errors.Is(err, ErrNotFound) || errors.Is(err, store.ErrClosed) {
		return
	}
	e.cfg.Logger.Warn("outbox execution finished with error",
		"side_effect_id", item.id, "target", item.target, "err", err)
}

// executeClaimed performs the full execution lifecycle for an item whose inFlight and target
// slots have already been reserved by either the worker pool or Execute().
func (e *Engine) executeClaimed(ctx context.Context, id string) (SideEffect, error) {
	// Step 1: commit Planned -> Executing BEFORE any remote call (Dev Plan §16.4).
	se, err := e.BeginExecute(ctx, id)
	if err != nil {
		return SideEffect{}, err
	}

	spec, ok := e.registry.Lookup(se.Kind)
	if !ok {
		return e.failAndReturn(ctx, se, fmt.Sprintf("%s: %s", ErrUnknownKind, se.Kind), fmt.Errorf("%w: %q", ErrUnknownKind, se.Kind))
	}
	if spec.Executor == nil {
		return e.failAndReturn(ctx, se, fmt.Sprintf("%s: %s", ErrNoExecutor, se.Kind), fmt.Errorf("%w: %q", ErrNoExecutor, se.Kind))
	}

	// Step 2: resolve payload (from inline storage or blob.Store).
	payload, err := e.loadPayloadBytes(ctx, se)
	if err != nil {
		return e.failAndReturn(ctx, se, err.Error(), err)
	}

	// Step 3: verify lock fencing token right before remote mutation (Master Plan 7.5, DP §3.4).
	if e.locks != nil && se.LockResource != "" && se.FencingToken > 0 {
		if lerr := e.locks.Check(ctx, se.LockResource, se.FencingToken); lerr != nil {
			return e.failAndReturn(ctx, se, lerr.Error(), lerr)
		}
	}

	// Step 4: invoke remote executor with C19 timeout and proven-no-effect retry policy.
	idemKey := ""
	if spec.SupportsRemoteIdemKey {
		idemKey = se.IdemKey
	}
	timeout := spec.EffectiveTimeout(e.cfg.DefaultCallTimeout)

	for retryIndex := 0; ; retryIndex++ {
		attemptNum := retryIndex + 1
		if retryIndex > 0 {
			if e.metrics != nil {
				e.metrics.IncRetry()
			}
			if attempts, aerr := e.incrementAttempt(ctx, se.ID); aerr == nil {
				se.Attempts = attempts
			} else {
				se.Attempts++
			}
		}

		callCtx, cancel := context.WithTimeout(ctx, timeout)
		started := time.Now()
		res, callErr := spec.Executor.Execute(callCtx, ExecRequest{
			SideEffect:     se,
			Payload:        payload,
			IdempotencyKey: idemKey,
			Attempt:        attemptNum,
		})
		elapsed := time.Since(started)
		cancel()

		if e.metrics != nil {
			e.metrics.ObserveCall(se.Kind, elapsed)
		}

		if callErr == nil {
			return e.confirmAndReturn(ctx, se, res.Summary)
		}

		classified := classifyError(callErr, spec, idemKey != "")
		switch classified.disposition {
		case dispositionUncertain:
			return e.uncertainAndReturn(ctx, se, callErr.Error(), callErr)

		case dispositionFailed:
			return e.failAndReturn(ctx, se, callErr.Error(), callErr)

		case dispositionRetryNoEffect, dispositionRetry5xxIdem:
			if retryIndex >= e.cfg.RetryMax {
				if classified.disposition == dispositionRetry5xxIdem {
					return e.uncertainAndReturn(ctx, se, callErr.Error(), callErr)
				}
				return e.failAndReturn(ctx, se, callErr.Error(), callErr)
			}

			wait := e.backoffForRetry(retryIndex)
			if classified.retryAfter > wait {
				wait = classified.retryAfter
			}
			if wait > 0 {
				timer := time.NewTimer(wait)
				select {
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
					return e.uncertainAndReturn(ctx, se, ctx.Err().Error(), ctx.Err())
				}
			} else if err := ctx.Err(); err != nil {
				return e.uncertainAndReturn(ctx, se, err.Error(), err)
			}
		}
	}
}

func (e *Engine) confirmAndReturn(ctx context.Context, se SideEffect, summary string) (SideEffect, error) {
	fctx, cancel := finalizeWithTimeout(ctx)
	defer cancel()
	confirmed, cerr := e.Confirm(fctx, se.ID, summary)
	if cerr != nil {
		return se, cerr
	}
	return confirmed, nil
}

func (e *Engine) failAndReturn(ctx context.Context, se SideEffect, reason string, cause error) (SideEffect, error) {
	fctx, cancel := finalizeWithTimeout(ctx)
	defer cancel()
	failed, ferr := e.Fail(fctx, se.ID, reason)
	if ferr != nil {
		return se, errors.Join(cause, ferr)
	}
	return failed, cause
}

func (e *Engine) uncertainAndReturn(ctx context.Context, se SideEffect, reason string, cause error) (SideEffect, error) {
	fctx, cancel := finalizeWithTimeout(ctx)
	defer cancel()
	unc, uerr := e.MarkUncertain(fctx, se.ID, reason)
	if uerr != nil {
		return se, errors.Join(cause, uerr)
	}
	return unc, cause
}

func (e *Engine) backoffForRetry(retryIndex int) time.Duration {
	if len(e.cfg.RetryBackoffs) == 0 {
		return 0
	}
	if retryIndex < len(e.cfg.RetryBackoffs) {
		return e.cfg.RetryBackoffs[retryIndex]
	}
	return e.cfg.RetryBackoffs[len(e.cfg.RetryBackoffs)-1]
}

func finalizeWithTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx.Err() == nil {
		return ctx, func() {}
	}
	return context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
}

// --- Scheduler queue helpers ---

func (e *Engine) enqueueInternal(id, target string, notice, front bool) {
	e.schedMu.Lock()
	if e.stopped || e.queuedSet[id] || e.inFlight[id] {
		e.schedMu.Unlock()
		return
	}
	e.queuedSet[id] = true
	if notice {
		if front {
			e.noticeQueue = append([]string{id}, e.noticeQueue...)
		} else {
			e.noticeQueue = append(e.noticeQueue, id)
		}
	} else {
		q := e.targetQueues[target]
		if len(q) == 0 {
			e.targetOrder = append(e.targetOrder, target)
		}
		if front {
			e.targetQueues[target] = append([]string{id}, q...)
		} else {
			e.targetQueues[target] = append(q, id)
		}
	}
	e.schedMu.Unlock()
	e.signalWakeIfRunnable()
}

func (e *Engine) prependTargetLocked(id, target string) {
	if e.queuedSet[id] {
		return
	}
	e.queuedSet[id] = true
	q := e.targetQueues[target]
	if len(q) == 0 {
		e.targetOrder = append(e.targetOrder, target)
	}
	e.targetQueues[target] = append([]string{id}, q...)
}

func (e *Engine) popNextRunnable() (item workItem, hasMore bool, ok bool) {
	e.schedMu.Lock()
	defer e.schedMu.Unlock()

	if e.stopped || e.activeTotal >= e.workers {
		return workItem{}, false, false
	}

	// 1. C19 [V6] notice intents never wait on target locks or Uncertain blockers.
	if len(e.noticeQueue) > 0 {
		id := e.noticeQueue[0]
		e.noticeQueue = e.noticeQueue[1:]
		delete(e.queuedSet, id)
		e.inFlight[id] = true
		e.activeTotal++
		return workItem{id: id, notice: true}, e.hasRunnableLocked(), true
	}

	// 2. Round-robin across targets, strictly FIFO within each target.
	n := len(e.targetOrder)
	for i := 0; i < n; i++ {
		target := e.targetOrder[i]
		q := e.targetQueues[target]
		if len(q) == 0 {
			e.removeTargetOrderLocked(i)
			return e.popNextRunnableLockedRetry()
		}
		if e.blockedTargets[target] || e.activeTargets[target] > 0 {
			continue
		}

		id := q[0]
		if len(q) == 1 {
			delete(e.targetQueues, target)
			e.removeTargetOrderLocked(i)
		} else {
			e.targetQueues[target] = q[1:]
			// Rotate target to back of targetOrder for cross-target fairness.
			e.targetOrder = append(append(e.targetOrder[:i], e.targetOrder[i+1:]...), target)
		}
		delete(e.queuedSet, id)
		e.inFlight[id] = true
		e.activeTotal++
		e.activeTargets[target]++
		return workItem{id: id, target: target, notice: false}, e.hasRunnableLocked(), true
	}

	return workItem{}, false, false
}

// popNextRunnableLockedRetry finishes a pop after removing an empty target entry (caller holds schedMu).
func (e *Engine) popNextRunnableLockedRetry() (workItem, bool, bool) {
	for i := 0; i < len(e.targetOrder); i++ {
		target := e.targetOrder[i]
		q := e.targetQueues[target]
		if len(q) == 0 {
			e.removeTargetOrderLocked(i)
			i--
			continue
		}
		if e.blockedTargets[target] || e.activeTargets[target] > 0 {
			continue
		}
		id := q[0]
		if len(q) == 1 {
			delete(e.targetQueues, target)
			e.removeTargetOrderLocked(i)
		} else {
			e.targetQueues[target] = q[1:]
			e.targetOrder = append(append(e.targetOrder[:i], e.targetOrder[i+1:]...), target)
		}
		delete(e.queuedSet, id)
		e.inFlight[id] = true
		e.activeTotal++
		e.activeTargets[target]++
		return workItem{id: id, target: target, notice: false}, e.hasRunnableLocked(), true
	}
	return workItem{}, false, false
}

func (e *Engine) hasRunnableLocked() bool {
	if e.stopped || e.activeTotal >= e.workers {
		return false
	}
	if len(e.noticeQueue) > 0 {
		return true
	}
	for _, target := range e.targetOrder {
		if len(e.targetQueues[target]) > 0 && !e.blockedTargets[target] && e.activeTargets[target] == 0 {
			return true
		}
	}
	return false
}

func (e *Engine) removeTargetOrderLocked(idx int) {
	e.targetOrder = append(e.targetOrder[:idx], e.targetOrder[idx+1:]...)
}

func (e *Engine) markTargetBlocked(target string) {
	if target == "" {
		return
	}
	e.schedMu.Lock()
	e.blockedTargets[target] = true
	e.schedMu.Unlock()
}

func (e *Engine) refreshTargetBlockAndWake(ctx context.Context, target string) {
	if target == "" {
		return
	}
	stillBlocked := false
	err := e.store.Read(ctx, func(rd *store.Reader) error {
		blocker, qerr := findTargetBlocker(ctx, rd, target, "")
		if qerr != nil {
			return qerr
		}
		if blocker != nil {
			stillBlocked = true
		}
		return nil
	})
	if err != nil {
		return
	}
	e.schedMu.Lock()
	if stillBlocked {
		e.blockedTargets[target] = true
	} else {
		delete(e.blockedTargets, target)
	}
	e.schedMu.Unlock()
	if !stillBlocked {
		e.signalWakeIfRunnable()
	}
}

func (e *Engine) hydrateBlockedTargets(ctx context.Context) error {
	var blocked []string
	err := e.store.Read(ctx, func(rd *store.Reader) error {
		rows, err := rd.QueryContext(ctx, `
			SELECT id, origin_kind, origin_id, thread_id, initiator_id,
			       kind, target, idem_key, payload_blob, state,
			       attempts, result, created_at, updated_at, resolved_by, resolution
			FROM side_effect
			WHERE state = ?`, string(StateUncertain))
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			se, err := scanSideEffect(rows)
			if err != nil {
				return err
			}
			if !se.Notice {
				blocked = append(blocked, se.Target)
			}
		}
		return rows.Err()
	})
	if err != nil {
		return err
	}
	e.schedMu.Lock()
	for _, t := range blocked {
		e.blockedTargets[t] = true
	}
	e.schedMu.Unlock()
	return nil
}

func (e *Engine) signalWakeIfRunnable() {
	e.schedMu.Lock()
	runnable := e.hasRunnableLocked()
	e.schedMu.Unlock()
	if runnable {
		e.signalWake()
	}
}

func (e *Engine) signalWake() {
	select {
	case e.wakeCh <- struct{}{}:
	default:
	}
}
