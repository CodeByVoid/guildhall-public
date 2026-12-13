package outbox

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/oklog/ulid/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/recovery"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// Engine manages durable side-effect intents, state transitions, crash recovery, human resolution,
// and the profile-bounded per-target-ordered worker pool (Master Plan Part 20 C19, WP-109).
type Engine struct {
	store    *store.Store
	cfg      Config
	registry *Registry
	blob     *blob.Store
	audit    AuditSink
	txAudit  TxAuditSink
	locks    LockChecker
	metrics  Metrics
	workers  int

	// Worker pool and per-target ordering scheduler state.
	schedMu        sync.Mutex
	started        bool
	stopped        bool
	stopCh         chan struct{}
	wakeCh         chan struct{}
	runCancel      context.CancelFunc
	wg             sync.WaitGroup
	activeTotal    int
	activeTargets  map[string]int      // currently executing non-notice count per target (0 or 1)
	blockedTargets map[string]bool     // targets currently paused by an Uncertain non-notice row
	targetQueues   map[string][]string // per-target FIFO queues of pending non-notice IDs
	targetOrder    []string            // round-robin order of targets with pending items
	noticeQueue    []string            // FIFO queue of pending C19 [V6] notice=1 IDs (never blocked)
	queuedSet      map[string]bool     // deduplicates queued IDs
	inFlight       map[string]bool     // prevents concurrent double execution of the same ID
}

// New creates an outbox Engine backed by st with worker concurrency sized from cfg.Caps
// (2 workers on lean, 4 on standard/plus). It does NOT start background workers or execute
// pre-existing rows automatically; call RecoverExecuting before Start.
func New(st *store.Store, cfg Config) (*Engine, error) {
	if st == nil {
		return nil, fmt.Errorf("%w: store is required", ErrInvalidRequest)
	}
	normCfg, workers := cfg.withDefaults()
	var txAudit TxAuditSink
	if ta, ok := normCfg.Audit.(TxAuditSink); ok {
		txAudit = ta
	}
	return &Engine{
		store:          st,
		cfg:            normCfg,
		registry:       normCfg.Registry,
		blob:           normCfg.BlobStore,
		audit:          normCfg.Audit,
		txAudit:        txAudit,
		locks:          normCfg.Locks,
		metrics:        normCfg.Metrics,
		workers:        workers,
		stopCh:         make(chan struct{}),
		wakeCh:         make(chan struct{}, 1),
		activeTargets:  make(map[string]int),
		blockedTargets: make(map[string]bool),
		targetQueues:   make(map[string][]string),
		queuedSet:      make(map[string]bool),
		inFlight:       make(map[string]bool),
	}, nil
}

// Workers returns the effective worker pool concurrency cap (2 on lean, 4 on standard/plus,
// or lower if Config.Workers lowered it).
func (e *Engine) Workers() int { return e.workers }

// Registry returns the Engine's typed Kind registry.
func (e *Engine) Registry() *Registry { return e.registry }

// PreparePayload streams raw payload bytes into the configured blob.Store outside any SQLite
// write transaction and returns the content-addressed SHA-256 digest to pass in PlanRequest.PayloadBlob.
// Call this before opening store.Tx so blob writes never nest inside the single SQLite writer.
func (e *Engine) PreparePayload(ctx context.Context, raw []byte) (string, error) {
	if e.blob == nil {
		return "", fmt.Errorf("%w: blob store not configured", ErrInvalidRequest)
	}
	meta, err := e.blob.Put(ctx, bytes.NewReader(raw), blob.PutOptions{Class: blob.ClassSnapshot})
	if err != nil {
		return "", fmt.Errorf("outbox: put payload blob: %w", err)
	}
	return meta.SHA256, nil
}

// Plan inserts a new side_effect row in state Planned and appends its side_effect.planned event
// atomically inside the caller's store.Writer transaction (Master Plan 11.3, Dev Plan §16.4).
//
// If the caller's transaction rolls back, neither the side_effect row nor its event commits, and
// the worker pool is never notified. If a row with the same idem_key already exists, Plan returns
// (existing, ErrDuplicateIdemKey) without modifying the existing row.
func (e *Engine) Plan(ctx context.Context, w *store.Writer, req PlanRequest) (SideEffect, error) {
	if w == nil {
		return SideEffect{}, fmt.Errorf("%w: store.Writer is required", ErrInvalidRequest)
	}
	spec, ok := e.registry.Lookup(req.Kind)
	if !ok {
		return SideEffect{}, fmt.Errorf("%w: %q", ErrUnknownKind, req.Kind)
	}
	target := strings.TrimSpace(req.Target)
	if target == "" {
		return SideEffect{}, fmt.Errorf("%w: target is required", ErrInvalidRequest)
	}
	if req.PayloadBlob != "" && len(req.Payload) > 0 {
		return SideEffect{}, fmt.Errorf("%w: specify either Payload or PayloadBlob, not both", ErrInvalidRequest)
	}
	if req.PayloadBlob != "" && !blob.ValidSHA256(req.PayloadBlob) {
		return SideEffect{}, fmt.Errorf("%w: invalid payload_blob sha256", ErrInvalidRequest)
	}

	isNotice := req.Notice
	if !isNotice && spec.AllowsNoticeNonBlock && jsonHasNoticeFlag(req.Payload) {
		isNotice = true
	}
	if req.Notice && !spec.AllowsNoticeNonBlock {
		return SideEffect{}, fmt.Errorf("%w: notice=1 is not allowed for kind %q", ErrInvalidRequest, req.Kind)
	}

	id := req.ID
	if id == "" {
		id = "sfx_" + ulid.Make().String()
	} else if !strings.HasPrefix(id, "sfx_") {
		return SideEffect{}, fmt.Errorf("%w: side effect id %q must start with sfx_", ErrInvalidRequest, id)
	}

	idemKey := strings.TrimSpace(req.IdemKey)
	if idemKey == "" {
		payloadInput := req.Payload
		if req.PayloadBlob != "" {
			payloadInput = []byte("blob:" + req.PayloadBlob)
		}
		idemKey = DeriveIdempotencyKey(req.Kind, target, req.OriginKind, req.OriginID, payloadInput)
	}

	// Check for an existing row with the same deterministic idem_key inside the writer transaction.
	existing, found, err := querySideEffectByIdemKey(ctx, w, idemKey)
	if err != nil {
		return SideEffect{}, err
	}
	if found {
		return existing, ErrDuplicateIdemKey
	}

	storedPayload, err := encodePayloadBlob(
		req.PayloadBlob, req.Payload, isNotice, req.LockResource, req.FencingToken, "",
	)
	if err != nil {
		return SideEffect{}, err
	}

	if req.PayloadBlob != "" && e.blob != nil {
		if err := e.blob.AddRef(ctx, w, req.PayloadBlob); err != nil {
			return SideEffect{}, fmt.Errorf("outbox: add blob ref %s: %w", req.PayloadBlob, err)
		}
	}

	nowMs := e.cfg.Now().UTC().UnixMilli()
	se := SideEffect{
		ID:           id,
		OriginKind:   req.OriginKind,
		OriginID:     req.OriginID,
		ThreadID:     req.ThreadID,
		InitiatorID:  req.InitiatorID,
		Kind:         req.Kind,
		Target:       target,
		IdemKey:      idemKey,
		PayloadBlob:  storedPayload,
		State:        StatePlanned,
		Attempts:     0,
		Result:       "",
		CreatedAt:    nowMs,
		UpdatedAt:    nowMs,
		Notice:       isNotice,
		LockResource: req.LockResource,
		FencingToken: req.FencingToken,
	}

	if _, err := w.ExecContext(ctx, `
		INSERT INTO side_effect (
			id, origin_kind, origin_id, thread_id, initiator_id,
			kind, target, idem_key, payload_blob, state,
			attempts, result, created_at, updated_at, resolved_by, resolution
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		se.ID, nullStr(se.OriginKind), nullStr(se.OriginID), nullStr(se.ThreadID), nullStr(se.InitiatorID),
		string(se.Kind), se.Target, se.IdemKey, nullStr(se.PayloadBlob), string(se.State),
		se.Attempts, nullStr(se.Result), se.CreatedAt, se.UpdatedAt, nil, nil,
	); err != nil {
		return SideEffect{}, fmt.Errorf("outbox: insert side_effect %s: %w", se.ID, err)
	}

	if err := appendThreadEvent(ctx, w, EventPlanned, se); err != nil {
		return SideEffect{}, err
	}

	if !req.ManualDispatch {
		planned := se
		w.AfterCommit(func() {
			e.enqueueInternal(planned.ID, planned.Target, planned.Notice, false)
		})
	}
	return se, nil
}

// BeginExecute atomically transitions a Planned side effect to Executing (incrementing attempts)
// and commits before any remote call may start (Dev Plan §16.4).
//
// For non-notice intents, BeginExecute refuses with *TargetBlockedError (ErrTargetBlocked /
// ErrTargetBusy) if another non-notice intent on the same target is already Uncertain or Executing.
func (e *Engine) BeginExecute(ctx context.Context, id string) (SideEffect, error) {
	if id == "" {
		return SideEffect{}, fmt.Errorf("%w: id is required", ErrInvalidRequest)
	}
	var updated SideEffect
	err := e.store.Tx(ctx, func(w *store.Writer) error {
		se, found, err := querySideEffectByID(ctx, w, id)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("%w: %s", ErrNotFound, id)
		}
		if se.State != StatePlanned {
			return fmt.Errorf("%w: cannot begin execution of %s in state %s", ErrInvalidTransition, id, se.State)
		}

		if !se.Notice {
			blocker, err := findTargetBlocker(ctx, w, se.Target, se.ID)
			if err != nil {
				return err
			}
			if blocker != nil {
				return blocker
			}
		}

		nowMs := e.cfg.Now().UTC().UnixMilli()
		res, err := w.ExecContext(ctx, `
			UPDATE side_effect
			SET state = ?, attempts = attempts + 1, updated_at = ?
			WHERE id = ? AND state = ?`,
			string(StateExecuting), nowMs, se.ID, string(StatePlanned),
		)
		if err != nil {
			return fmt.Errorf("outbox: mark %s executing: %w", se.ID, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("outbox: rows affected for %s: %w", se.ID, err)
		}
		if n != 1 {
			return fmt.Errorf("%w: %s state changed concurrently", ErrInvalidTransition, se.ID)
		}
		se.State = StateExecuting
		se.Attempts++
		se.UpdatedAt = nowMs
		updated = se
		return nil
	})
	if err != nil {
		return SideEffect{}, err
	}
	return updated, nil
}

// Confirm transitions an Executing side effect to Confirmed, emits side_effect.confirmed on the
// owning thread topic (when set), writes an audit record, and wakes waiting intents on the target.
func (e *Engine) Confirm(ctx context.Context, id, result string) (SideEffect, error) {
	if id == "" {
		return SideEffect{}, fmt.Errorf("%w: id is required", ErrInvalidRequest)
	}
	var updated SideEffect
	var auditEv AuditEvent
	err := e.store.Tx(ctx, func(w *store.Writer) error {
		se, found, err := querySideEffectByID(ctx, w, id)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("%w: %s", ErrNotFound, id)
		}
		if se.State != StateExecuting {
			return fmt.Errorf("%w: cannot confirm %s from state %s", ErrInvalidTransition, id, se.State)
		}

		nowMs := e.cfg.Now().UTC().UnixMilli()
		if _, err := w.ExecContext(ctx, `
			UPDATE side_effect
			SET state = ?, result = ?, updated_at = ?
			WHERE id = ? AND state = ?`,
			string(StateConfirmed), nullStr(result), nowMs, se.ID, string(StateExecuting),
		); err != nil {
			return fmt.Errorf("outbox: confirm %s: %w", se.ID, err)
		}
		se.State = StateConfirmed
		se.Result = result
		se.UpdatedAt = nowMs

		if err := appendThreadEvent(ctx, w, EventConfirmed, se); err != nil {
			return err
		}

		auditEv = AuditEvent{
			Actor:      "system",
			OnBehalfOf: se.InitiatorID,
			Action:     "outbox.confirmed",
			Target:     se.ID,
			Details: map[string]any{
				"side_effect_id":  se.ID,
				"kind":            string(se.Kind),
				"target":          se.Target,
				"origin_kind":     se.OriginKind,
				"origin_id":       se.OriginID,
				"thread_id":       se.ThreadID,
				"idempotency_key": se.IdemKey,
				"attempts":        se.Attempts,
				"state":           string(se.State),
			},
		}
		if e.txAudit != nil {
			if err := e.txAudit.RecordTx(ctx, w, auditEv); err != nil {
				return fmt.Errorf("outbox: audit confirm %s: %w", se.ID, err)
			}
		}
		updated = se
		return nil
	})
	if err != nil {
		return SideEffect{}, err
	}
	e.refreshTargetBlockAndWake(ctx, updated.Target)
	if err := e.recordNonTxAudit(ctx, auditEv); err != nil {
		return updated, err
	}
	e.refreshMetricsAsync(ctx)
	return updated, nil
}

// Fail transitions an Executing side effect to Failed, emits side_effect.failed on the owning
// thread topic (when set), writes an audit record, and wakes waiting intents on the target.
func (e *Engine) Fail(ctx context.Context, id, reason string) (SideEffect, error) {
	if id == "" {
		return SideEffect{}, fmt.Errorf("%w: id is required", ErrInvalidRequest)
	}
	var updated SideEffect
	var auditEv AuditEvent
	err := e.store.Tx(ctx, func(w *store.Writer) error {
		se, found, err := querySideEffectByID(ctx, w, id)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("%w: %s", ErrNotFound, id)
		}
		if se.State != StateExecuting {
			return fmt.Errorf("%w: cannot fail %s from state %s", ErrInvalidTransition, id, se.State)
		}

		nowMs := e.cfg.Now().UTC().UnixMilli()
		if _, err := w.ExecContext(ctx, `
			UPDATE side_effect
			SET state = ?, result = ?, updated_at = ?
			WHERE id = ? AND state = ?`,
			string(StateFailed), nullStr(reason), nowMs, se.ID, string(StateExecuting),
		); err != nil {
			return fmt.Errorf("outbox: fail %s: %w", se.ID, err)
		}
		se.State = StateFailed
		se.Result = reason
		se.UpdatedAt = nowMs

		if err := appendThreadEvent(ctx, w, EventFailed, se); err != nil {
			return err
		}

		auditEv = AuditEvent{
			Actor:      "system",
			OnBehalfOf: se.InitiatorID,
			Action:     "outbox.failed",
			Target:     se.ID,
			Details: map[string]any{
				"side_effect_id":  se.ID,
				"kind":            string(se.Kind),
				"target":          se.Target,
				"origin_kind":     se.OriginKind,
				"origin_id":       se.OriginID,
				"thread_id":       se.ThreadID,
				"idempotency_key": se.IdemKey,
				"attempts":        se.Attempts,
				"state":           string(se.State),
				"reason":          reason,
			},
		}
		if e.txAudit != nil {
			if err := e.txAudit.RecordTx(ctx, w, auditEv); err != nil {
				return fmt.Errorf("outbox: audit fail %s: %w", se.ID, err)
			}
		}
		updated = se
		return nil
	})
	if err != nil {
		return SideEffect{}, err
	}
	e.refreshTargetBlockAndWake(ctx, updated.Target)
	if err := e.recordNonTxAudit(ctx, auditEv); err != nil {
		return updated, err
	}
	e.refreshMetricsAsync(ctx)
	return updated, nil
}

// MarkUncertain transitions an Executing side effect to Uncertain, emits side_effect.uncertain,
// writes an audit record, and pauses the target queue for non-notice intents until a human
// resolves the item via ResolveSideEffect.
func (e *Engine) MarkUncertain(ctx context.Context, id, reason string) (SideEffect, error) {
	if id == "" {
		return SideEffect{}, fmt.Errorf("%w: id is required", ErrInvalidRequest)
	}
	var updated SideEffect
	var auditEv AuditEvent
	err := e.store.Tx(ctx, func(w *store.Writer) error {
		se, found, err := querySideEffectByID(ctx, w, id)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("%w: %s", ErrNotFound, id)
		}
		if se.State != StateExecuting {
			return fmt.Errorf("%w: cannot mark %s uncertain from state %s", ErrInvalidTransition, id, se.State)
		}

		nowMs := e.cfg.Now().UTC().UnixMilli()
		finalResult := reason
		if finalResult == "" {
			finalResult = se.Result
		}
		if _, err := w.ExecContext(ctx, `
			UPDATE side_effect
			SET state = ?, result = ?, updated_at = ?
			WHERE id = ? AND state = ?`,
			string(StateUncertain), nullStr(finalResult), nowMs, se.ID, string(StateExecuting),
		); err != nil {
			return fmt.Errorf("outbox: mark %s uncertain: %w", se.ID, err)
		}
		se.State = StateUncertain
		se.Result = finalResult
		se.UpdatedAt = nowMs

		if err := appendThreadEvent(ctx, w, EventUncertain, se); err != nil {
			return err
		}

		auditEv = AuditEvent{
			Actor:      "system",
			OnBehalfOf: se.InitiatorID,
			Action:     "outbox.uncertain",
			Target:     se.ID,
			Details: map[string]any{
				"side_effect_id":  se.ID,
				"kind":            string(se.Kind),
				"target":          se.Target,
				"origin_kind":     se.OriginKind,
				"origin_id":       se.OriginID,
				"thread_id":       se.ThreadID,
				"idempotency_key": se.IdemKey,
				"attempts":        se.Attempts,
				"state":           string(se.State),
				"reason":          finalResult,
				"notice":          se.Notice,
			},
		}
		if e.txAudit != nil {
			if err := e.txAudit.RecordTx(ctx, w, auditEv); err != nil {
				return fmt.Errorf("outbox: audit uncertain %s: %w", se.ID, err)
			}
		}
		updated = se
		return nil
	})
	if err != nil {
		return SideEffect{}, err
	}
	if !updated.Notice {
		e.markTargetBlocked(updated.Target)
	}
	if err := e.recordNonTxAudit(ctx, auditEv); err != nil {
		return updated, err
	}
	e.refreshMetricsAsync(ctx)
	return updated, nil
}

// CheckSideEffect invokes the kind's read-only remote Checker without changing side_effect.state
// (Master Plan Part 20 C19 ThreadService.CheckSideEffect).
func (e *Engine) CheckSideEffect(ctx context.Context, id string) (CheckResult, error) {
	if id == "" {
		return CheckResult{}, fmt.Errorf("%w: id is required", ErrInvalidRequest)
	}
	se, err := e.Get(ctx, id)
	if err != nil {
		return CheckResult{}, err
	}
	spec, ok := e.registry.Lookup(se.Kind)
	if !ok {
		return CheckResult{}, fmt.Errorf("%w: %q", ErrUnknownKind, se.Kind)
	}
	if spec.Checker == nil {
		return CheckResult{}, fmt.Errorf("%w: %q", ErrNoChecker, se.Kind)
	}
	payload, err := e.loadPayloadBytes(ctx, se)
	if err != nil {
		return CheckResult{}, err
	}
	idemKey := ""
	if spec.SupportsRemoteIdemKey {
		idemKey = se.IdemKey
	}
	res, err := spec.Checker.Check(ctx, ExecRequest{
		SideEffect:     se,
		Payload:        payload,
		IdempotencyKey: idemKey,
		Attempt:        se.Attempts,
	})
	if err != nil {
		return CheckResult{}, fmt.Errorf("outbox: check %s: %w", id, err)
	}
	res.SideEffectID = se.ID
	if res.CheckedAt == 0 {
		res.CheckedAt = e.cfg.Now().UTC().UnixMilli()
	}
	return res, nil
}

// ResolveSideEffect applies an explicit human resolution to an Uncertain, Failed, or Planned side
// effect (Master Plan 7.6, 11.3, C19):
//   - ActionCheckAndMarkDone: optionally invokes the kind's read-only Checker (if registered),
//     transitions the row to Confirmed, emits side_effect.confirmed, audits outbox.resolved, and
//     unblocks the target queue.
//   - ActionRunAgain: marks the old row Discarded (resolution="run_again:<new_id>"), atomically
//     inserts a new Planned row linked to the old row with a fresh deterministic idempotency key,
//     emits side_effect.planned, audits outbox.resolved, and schedules the new row at the front of
//     its target queue ahead of any later waiting intents.
//   - ActionDiscard: transitions the row to Discarded, audits outbox.resolved, and unblocks the
//     target queue.
func (e *Engine) ResolveSideEffect(ctx context.Context, id string, action Action, actor, note string) (Resolution, error) {
	if id == "" {
		return Resolution{}, fmt.Errorf("%w: id is required", ErrInvalidRequest)
	}
	if !action.Valid() {
		return Resolution{}, fmt.Errorf("%w: unknown action %q", ErrInvalidRequest, action)
	}
	actor = strings.TrimSpace(actor)
	if actor == "" {
		return Resolution{}, fmt.Errorf("%w: actor is required", ErrInvalidRequest)
	}

	// Pre-flight read outside SQLite Tx so any optional remote check hook never holds a DB write lock.
	current, err := e.Get(ctx, id)
	if err != nil {
		return Resolution{}, err
	}
	if !current.State.Resolvable() {
		return Resolution{}, fmt.Errorf("%w: cannot resolve %s in state %s", ErrInvalidTransition, id, current.State)
	}

	var checkRes *CheckResult
	if action == ActionCheckAndMarkDone {
		if spec, ok := e.registry.Lookup(current.Kind); ok && spec.Checker != nil {
			payload, perr := e.loadPayloadBytes(ctx, current)
			if perr != nil {
				return Resolution{}, perr
			}
			idemKey := ""
			if spec.SupportsRemoteIdemKey {
				idemKey = current.IdemKey
			}
			cr, cerr := spec.Checker.Check(ctx, ExecRequest{
				SideEffect:     current,
				Payload:        payload,
				IdempotencyKey: idemKey,
				Attempt:        current.Attempts,
			})
			if cerr != nil {
				return Resolution{}, fmt.Errorf("outbox: remote check failed for %s: %w", id, cerr)
			}
			cr.SideEffectID = current.ID
			if cr.CheckedAt == 0 {
				cr.CheckedAt = e.cfg.Now().UTC().UnixMilli()
			}
			checkRes = &cr
		}
	}

	switch action {
	case ActionCheckAndMarkDone:
		return e.resolveCheckAndMarkDone(ctx, id, actor, note, checkRes)
	case ActionRunAgain:
		return e.resolveRunAgain(ctx, id, actor, note)
	case ActionDiscard:
		return e.resolveDiscard(ctx, id, actor, note)
	default:
		return Resolution{}, fmt.Errorf("%w: unknown action %q", ErrInvalidRequest, action)
	}
}

func (e *Engine) resolveCheckAndMarkDone(ctx context.Context, id, actor, note string, checkRes *CheckResult) (Resolution, error) {
	var updated SideEffect
	var auditEv AuditEvent
	err := e.store.Tx(ctx, func(w *store.Writer) error {
		se, found, err := querySideEffectByID(ctx, w, id)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("%w: %s", ErrNotFound, id)
		}
		if !se.State.Resolvable() {
			return fmt.Errorf("%w: cannot resolve %s in state %s", ErrInvalidTransition, id, se.State)
		}
		prevState := se.State
		nowMs := e.cfg.Now().UTC().UnixMilli()
		resolution := formatResolution(ActionCheckAndMarkDone, note)

		resultText := se.Result
		if checkRes != nil && checkRes.Summary != "" {
			resultText = checkRes.Summary
		} else if strings.TrimSpace(note) != "" && resultText == "" {
			resultText = strings.TrimSpace(note)
		}

		if _, err := w.ExecContext(ctx, `
			UPDATE side_effect
			SET state = ?, result = ?, resolved_by = ?, resolution = ?, updated_at = ?
			WHERE id = ? AND state = ?`,
			string(StateConfirmed), nullStr(resultText), actor, resolution, nowMs, se.ID, string(prevState),
		); err != nil {
			return fmt.Errorf("outbox: resolve checked_done %s: %w", se.ID, err)
		}
		se.State = StateConfirmed
		se.Result = resultText
		se.ResolvedBy = actor
		se.Resolution = resolution
		se.UpdatedAt = nowMs

		if err := appendThreadEvent(ctx, w, EventConfirmed, se); err != nil {
			return err
		}

		details := map[string]any{
			"side_effect_id":  se.ID,
			"kind":            string(se.Kind),
			"target":          se.Target,
			"thread_id":       se.ThreadID,
			"idempotency_key": se.IdemKey,
			"previous_state":  string(prevState),
			"action":          string(ActionCheckAndMarkDone),
			"note":            note,
		}
		if checkRes != nil {
			details["check_found"] = checkRes.Found
			details["check_summary"] = checkRes.Summary
		}
		auditEv = AuditEvent{
			Actor:   actor,
			Action:  "outbox.resolved",
			Target:  se.ID,
			Details: details,
		}
		if e.txAudit != nil {
			if err := e.txAudit.RecordTx(ctx, w, auditEv); err != nil {
				return fmt.Errorf("outbox: audit resolve %s: %w", se.ID, err)
			}
		}
		updated = se
		return nil
	})
	if err != nil {
		return Resolution{}, err
	}
	e.refreshTargetBlockAndWake(ctx, updated.Target)
	if err := e.recordNonTxAudit(ctx, auditEv); err != nil {
		return Resolution{SideEffect: updated, Check: checkRes}, err
	}
	e.refreshMetricsAsync(ctx)
	return Resolution{SideEffect: updated, Check: checkRes}, nil
}

func (e *Engine) resolveDiscard(ctx context.Context, id, actor, note string) (Resolution, error) {
	var updated SideEffect
	var auditEv AuditEvent
	err := e.store.Tx(ctx, func(w *store.Writer) error {
		se, found, err := querySideEffectByID(ctx, w, id)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("%w: %s", ErrNotFound, id)
		}
		if !se.State.Resolvable() {
			return fmt.Errorf("%w: cannot resolve %s in state %s", ErrInvalidTransition, id, se.State)
		}
		prevState := se.State
		nowMs := e.cfg.Now().UTC().UnixMilli()
		resolution := formatResolution(ActionDiscard, note)

		if _, err := w.ExecContext(ctx, `
			UPDATE side_effect
			SET state = ?, resolved_by = ?, resolution = ?, updated_at = ?
			WHERE id = ? AND state = ?`,
			string(StateDiscarded), actor, resolution, nowMs, se.ID, string(prevState),
		); err != nil {
			return fmt.Errorf("outbox: resolve discard %s: %w", se.ID, err)
		}
		se.State = StateDiscarded
		se.ResolvedBy = actor
		se.Resolution = resolution
		se.UpdatedAt = nowMs

		auditEv = AuditEvent{
			Actor:  actor,
			Action: "outbox.resolved",
			Target: se.ID,
			Details: map[string]any{
				"side_effect_id":  se.ID,
				"kind":            string(se.Kind),
				"target":          se.Target,
				"thread_id":       se.ThreadID,
				"idempotency_key": se.IdemKey,
				"previous_state":  string(prevState),
				"action":          string(ActionDiscard),
				"note":            note,
			},
		}
		if e.txAudit != nil {
			if err := e.txAudit.RecordTx(ctx, w, auditEv); err != nil {
				return fmt.Errorf("outbox: audit discard %s: %w", se.ID, err)
			}
		}
		updated = se
		return nil
	})
	if err != nil {
		return Resolution{}, err
	}
	e.refreshTargetBlockAndWake(ctx, updated.Target)
	if err := e.recordNonTxAudit(ctx, auditEv); err != nil {
		return Resolution{SideEffect: updated}, err
	}
	e.refreshMetricsAsync(ctx)
	return Resolution{SideEffect: updated}, nil
}

func (e *Engine) resolveRunAgain(ctx context.Context, id, actor, note string) (Resolution, error) {
	var updatedOld SideEffect
	var retrySE SideEffect
	var auditEv AuditEvent

	err := e.store.Tx(ctx, func(w *store.Writer) error {
		old, found, err := querySideEffectByID(ctx, w, id)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("%w: %s", ErrNotFound, id)
		}
		if !old.State.Resolvable() {
			return fmt.Errorf("%w: cannot resolve %s in state %s", ErrInvalidTransition, id, old.State)
		}

		dec, err := decodePayloadBlob(old.Kind, old.PayloadBlob)
		if err != nil {
			return err
		}
		prevState := old.State
		nowMs := e.cfg.Now().UTC().UnixMilli()
		newID := "sfx_" + ulid.Make().String()
		newIdemKey := DeriveRetryIdempotencyKey(old.IdemKey, newID)

		retryStoredPayload, err := encodePayloadBlob(
			dec.BlobSHA256, dec.Inline, old.Notice, old.LockResource, old.FencingToken, old.ID,
		)
		if err != nil {
			return err
		}
		if dec.BlobSHA256 != "" && e.blob != nil {
			if err := e.blob.AddRef(ctx, w, dec.BlobSHA256); err != nil {
				return fmt.Errorf("outbox: add blob ref on retry %s: %w", dec.BlobSHA256, err)
			}
		}

		resDetail := newID
		if trimmed := strings.TrimSpace(note); trimmed != "" {
			resDetail = newID + " " + trimmed
		}
		resolution := formatResolution(ActionRunAgain, resDetail)

		if _, err := w.ExecContext(ctx, `
			UPDATE side_effect
			SET state = ?, resolved_by = ?, resolution = ?, updated_at = ?
			WHERE id = ? AND state = ?`,
			string(StateDiscarded), actor, resolution, nowMs, old.ID, string(prevState),
		); err != nil {
			return fmt.Errorf("outbox: mark %s superseded for run_again: %w", old.ID, err)
		}
		old.State = StateDiscarded
		old.ResolvedBy = actor
		old.Resolution = resolution
		old.UpdatedAt = nowMs

		retrySE = SideEffect{
			ID:           newID,
			OriginKind:   old.OriginKind,
			OriginID:     old.OriginID,
			ThreadID:     old.ThreadID,
			InitiatorID:  old.InitiatorID,
			Kind:         old.Kind,
			Target:       old.Target,
			IdemKey:      newIdemKey,
			PayloadBlob:  retryStoredPayload,
			State:        StatePlanned,
			Attempts:     0,
			CreatedAt:    nowMs,
			UpdatedAt:    nowMs,
			Notice:       old.Notice,
			LockResource: old.LockResource,
			FencingToken: old.FencingToken,
			RetryOf:      old.ID,
		}
		if _, err := w.ExecContext(ctx, `
			INSERT INTO side_effect (
				id, origin_kind, origin_id, thread_id, initiator_id,
				kind, target, idem_key, payload_blob, state,
				attempts, result, created_at, updated_at, resolved_by, resolution
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			retrySE.ID, nullStr(retrySE.OriginKind), nullStr(retrySE.OriginID), nullStr(retrySE.ThreadID),
			nullStr(retrySE.InitiatorID), string(retrySE.Kind), retrySE.Target, retrySE.IdemKey,
			nullStr(retrySE.PayloadBlob), string(retrySE.State), 0, nil, retrySE.CreatedAt, retrySE.UpdatedAt, nil, nil,
		); err != nil {
			return fmt.Errorf("outbox: insert retry side_effect %s: %w", retrySE.ID, err)
		}

		if err := appendThreadEvent(ctx, w, EventPlanned, retrySE); err != nil {
			return err
		}

		auditEv = AuditEvent{
			Actor:  actor,
			Action: "outbox.resolved",
			Target: old.ID,
			Details: map[string]any{
				"side_effect_id":      old.ID,
				"new_id":              retrySE.ID,
				"idempotency_key":     old.IdemKey,
				"new_idempotency_key": retrySE.IdemKey,
				"kind":                string(old.Kind),
				"target":              old.Target,
				"thread_id":           old.ThreadID,
				"previous_state":      string(prevState),
				"action":              string(ActionRunAgain),
				"note":                note,
			},
		}
		if e.txAudit != nil {
			if err := e.txAudit.RecordTx(ctx, w, auditEv); err != nil {
				return fmt.Errorf("outbox: audit run_again %s: %w", old.ID, err)
			}
		}

		updatedOld = old
		queuedRetry := retrySE
		w.AfterCommit(func() {
			// Place human-authorized RunAgain ahead of later intents queued for the same target.
			e.enqueueInternal(queuedRetry.ID, queuedRetry.Target, queuedRetry.Notice, true)
		})
		return nil
	})
	if err != nil {
		return Resolution{}, err
	}
	e.refreshTargetBlockAndWake(ctx, updatedOld.Target)
	if err := e.recordNonTxAudit(ctx, auditEv); err != nil {
		return Resolution{SideEffect: updatedOld, Retry: &retrySE}, err
	}
	e.refreshMetricsAsync(ctx)
	return Resolution{SideEffect: updatedOld, Retry: &retrySE}, nil
}

// RecoverExecuting implements Master Plan 11.4 step 5 and Part 20 C19 crash recovery:
// every side_effect row left in state Executing from a previous boot transitions to Uncertain,
// emits side_effect.uncertain on its thread topic, and writes an audit record.
//
// Pre-existing Planned rows are intentionally untouched and NEVER executed automatically
// (Dev Plan §0.2 items 10 & 21, §16.4).
func (e *Engine) RecoverExecuting(ctx context.Context) ([]SideEffect, error) {
	var recovered []SideEffect
	var auditEvents []AuditEvent

	err := e.store.Tx(ctx, func(w *store.Writer) error {
		rows, err := w.QueryContext(ctx, `
			SELECT id, origin_kind, origin_id, thread_id, initiator_id,
			       kind, target, idem_key, payload_blob, state,
			       attempts, result, created_at, updated_at, resolved_by, resolution
			FROM side_effect
			WHERE state = ?
			ORDER BY created_at, id`, string(StateExecuting))
		if err != nil {
			return fmt.Errorf("outbox: query executing rows during recovery: %w", err)
		}
		defer func() { _ = rows.Close() }()

		var inFlight []SideEffect
		for rows.Next() {
			se, err := scanSideEffect(rows)
			if err != nil {
				return err
			}
			inFlight = append(inFlight, se)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("outbox: iterate executing rows: %w", err)
		}
		_ = rows.Close()

		nowMs := e.cfg.Now().UTC().UnixMilli()
		for _, se := range inFlight {
			resultText := se.Result
			if resultText == "" {
				resultText = "hub restarted while executing"
			}
			if _, err := w.ExecContext(ctx, `
				UPDATE side_effect
				SET state = ?, result = ?, updated_at = ?
				WHERE id = ? AND state = ?`,
				string(StateUncertain), resultText, nowMs, se.ID, string(StateExecuting),
			); err != nil {
				return fmt.Errorf("outbox: mark %s uncertain during recovery: %w", se.ID, err)
			}
			se.State = StateUncertain
			se.Result = resultText
			se.UpdatedAt = nowMs

			if err := appendThreadEvent(ctx, w, EventUncertain, se); err != nil {
				return err
			}

			ev := AuditEvent{
				Actor:      "system",
				OnBehalfOf: se.InitiatorID,
				Action:     "outbox.uncertain",
				Target:     se.ID,
				Details: map[string]any{
					"side_effect_id":  se.ID,
					"kind":            string(se.Kind),
					"target":          se.Target,
					"origin_kind":     se.OriginKind,
					"origin_id":       se.OriginID,
					"thread_id":       se.ThreadID,
					"idempotency_key": se.IdemKey,
					"attempts":        se.Attempts,
					"reason":          "recovery_executing",
					"notice":          se.Notice,
				},
			}
			if e.txAudit != nil {
				if err := e.txAudit.RecordTx(ctx, w, ev); err != nil {
					return fmt.Errorf("outbox: audit recovery uncertain %s: %w", se.ID, err)
				}
			} else {
				auditEvents = append(auditEvents, ev)
			}
			recovered = append(recovered, se)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	for _, se := range recovered {
		if !se.Notice {
			e.markTargetBlocked(se.Target)
		}
	}
	for _, ev := range auditEvents {
		if err := e.recordNonTxAudit(ctx, ev); err != nil {
			return recovered, err
		}
	}
	e.refreshMetricsAsync(ctx)
	return recovered, nil
}

// RecoverUncertain is an alias for RecoverExecuting for callers referencing the step by target state.
func (e *Engine) RecoverUncertain(ctx context.Context) ([]SideEffect, error) {
	return e.RecoverExecuting(ctx)
}

// RecoveryStep returns the Master Plan 11.4 step 5 (recovery.StepOutboxUncertain) hook ready to
// register with recovery.Runner.Register.
func (e *Engine) RecoveryStep() recovery.Step {
	return recovery.Step{
		Number: recovery.StepOutboxUncertain,
		Name:   "outbox_uncertain",
		Run: func(ctx context.Context, st *recovery.State) error {
			recovered, err := e.RecoverExecuting(ctx)
			if err != nil {
				return err
			}
			st.Report.UncertainSideEffects = len(recovered)
			return nil
		},
	}
}

// Get loads one side_effect row by ID.
func (e *Engine) Get(ctx context.Context, id string) (SideEffect, error) {
	if id == "" {
		return SideEffect{}, fmt.Errorf("%w: id is required", ErrInvalidRequest)
	}
	var (
		se    SideEffect
		found bool
	)
	err := e.store.Read(ctx, func(rd *store.Reader) error {
		var qerr error
		se, found, qerr = querySideEffectByID(ctx, rd, id)
		return qerr
	})
	if err != nil {
		return SideEffect{}, err
	}
	if !found {
		return SideEffect{}, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	return se, nil
}

// GetByIdemKey loads one side_effect row by its unique idem_key.
func (e *Engine) GetByIdemKey(ctx context.Context, idemKey string) (SideEffect, error) {
	if idemKey == "" {
		return SideEffect{}, fmt.Errorf("%w: idem_key is required", ErrInvalidRequest)
	}
	var (
		se    SideEffect
		found bool
	)
	err := e.store.Read(ctx, func(rd *store.Reader) error {
		var qerr error
		se, found, qerr = querySideEffectByIdemKey(ctx, rd, idemKey)
		return qerr
	})
	if err != nil {
		return SideEffect{}, err
	}
	if !found {
		return SideEffect{}, fmt.Errorf("%w: idem_key %s", ErrNotFound, idemKey)
	}
	return se, nil
}

// List queries side_effect rows matching filter ordered by created_at ASC, id ASC.
func (e *Engine) List(ctx context.Context, filter ListFilter) ([]SideEffect, error) {
	var (
		clauses []string
		args    []any
	)
	if filter.OriginKind != "" {
		clauses = append(clauses, "origin_kind = ?")
		args = append(args, filter.OriginKind)
	}
	if filter.OriginID != "" {
		clauses = append(clauses, "origin_id = ?")
		args = append(args, filter.OriginID)
	}
	if filter.ThreadID != "" {
		clauses = append(clauses, "thread_id = ?")
		args = append(args, filter.ThreadID)
	}
	if filter.Target != "" {
		clauses = append(clauses, "target = ?")
		args = append(args, filter.Target)
	}
	if len(filter.Kinds) > 0 {
		ph := make([]string, len(filter.Kinds))
		for i, k := range filter.Kinds {
			ph[i] = "?"
			args = append(args, string(k))
		}
		clauses = append(clauses, "kind IN ("+strings.Join(ph, ",")+")")
	}
	if len(filter.States) > 0 {
		ph := make([]string, len(filter.States))
		for i, s := range filter.States {
			ph[i] = "?"
			args = append(args, string(s))
		}
		clauses = append(clauses, "state IN ("+strings.Join(ph, ",")+")")
	}

	var b strings.Builder
	b.WriteString(`
		SELECT id, origin_kind, origin_id, thread_id, initiator_id,
		       kind, target, idem_key, payload_blob, state,
		       attempts, result, created_at, updated_at, resolved_by, resolution
		FROM side_effect`)
	if len(clauses) > 0 {
		b.WriteString(" WHERE ")
		b.WriteString(strings.Join(clauses, " AND "))
	}
	b.WriteString(" ORDER BY created_at ASC, id ASC")
	if filter.Limit > 0 {
		b.WriteString(" LIMIT ?")
		args = append(args, filter.Limit)
	}

	var out []SideEffect
	err := e.store.Read(ctx, func(rd *store.Reader) error {
		rows, err := rd.QueryContext(ctx, b.String(), args...)
		if err != nil {
			return fmt.Errorf("outbox: list side_effects: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			se, err := scanSideEffect(rows)
			if err != nil {
				return err
			}
			out = append(out, se)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ListOpenForThread returns all non-terminal side effects (Planned, Executing, Uncertain, Failed)
// belonging to threadID, ordered oldest first (for ThreadSnapshot.open_side_effects).
func (e *Engine) ListOpenForThread(ctx context.Context, threadID string) ([]SideEffect, error) {
	if threadID == "" {
		return nil, fmt.Errorf("%w: thread_id is required", ErrInvalidRequest)
	}
	return e.List(ctx, ListFilter{
		ThreadID: threadID,
		States:   []State{StatePlanned, StateExecuting, StateUncertain, StateFailed},
	})
}

// TargetStatus reports whether target is currently blocked by an Uncertain non-notice intent or
// actively executing an intent.
func (e *Engine) TargetStatus(ctx context.Context, target string) (TargetState, error) {
	if target == "" {
		return TargetState{}, fmt.Errorf("%w: target is required", ErrInvalidRequest)
	}
	ts := TargetState{Target: target}
	err := e.store.Read(ctx, func(rd *store.Reader) error {
		rows, err := rd.QueryContext(ctx, `
			SELECT id, origin_kind, origin_id, thread_id, initiator_id,
			       kind, target, idem_key, payload_blob, state,
			       attempts, result, created_at, updated_at, resolved_by, resolution
			FROM side_effect
			WHERE target = ? AND state IN (?, ?, ?)
			ORDER BY created_at ASC, id ASC`,
			target, string(StateUncertain), string(StateExecuting), string(StatePlanned))
		if err != nil {
			return fmt.Errorf("outbox: target status %q: %w", target, err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			se, err := scanSideEffect(rows)
			if err != nil {
				return err
			}
			if se.Notice {
				continue
			}
			switch se.State {
			case StateUncertain:
				if !ts.Blocked {
					ts.Blocked = true
					ts.BlockingUncertainID = se.ID
				}
			case StateExecuting:
				if ts.ExecutingID == "" {
					ts.ExecutingID = se.ID
				}
			case StatePlanned:
				ts.PendingCount++
			}
		}
		return rows.Err()
	})
	return ts, err
}

// RefreshMetrics queries SQLite and updates guild_outbox_intents{state,kind} and
// guild_outbox_uncertain_age_seconds on the configured Metrics sink.
func (e *Engine) RefreshMetrics(ctx context.Context) error {
	if e.metrics == nil {
		return nil
	}
	type sk struct {
		state State
		kind  Kind
	}
	counts := make(map[sk]int)
	var oldestUncertainMs int64
	err := e.store.Read(ctx, func(rd *store.Reader) error {
		rows, err := rd.QueryContext(ctx, `
			SELECT state, kind, COUNT(*) FROM side_effect GROUP BY state, kind`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var s, k string
			var c int
			if err := rows.Scan(&s, &k, &c); err != nil {
				return err
			}
			counts[sk{state: State(s), kind: Kind(k)}] = c
		}
		if err := rows.Err(); err != nil {
			return err
		}
		var oldest sql.NullInt64
		if err := rd.QueryRowContext(ctx, `
			SELECT MIN(updated_at) FROM side_effect WHERE state = ?`, string(StateUncertain)).Scan(&oldest); err != nil {
			return err
		}
		if oldest.Valid {
			oldestUncertainMs = oldest.Int64
		}
		return nil
	})
	if err != nil {
		return err
	}
	// Reset registered kinds across all states to 0 before applying current counts.
	allStates := []State{StatePlanned, StateExecuting, StateConfirmed, StateFailed, StateUncertain, StateDiscarded}
	seenKinds := make(map[Kind]bool)
	for _, k := range e.registry.Kinds() {
		seenKinds[k] = true
	}
	for k := range counts {
		seenKinds[k.kind] = true
	}
	for k := range seenKinds {
		for _, s := range allStates {
			e.metrics.SetIntentCount(s, k, counts[sk{state: s, kind: k}])
		}
	}
	if oldestUncertainMs > 0 {
		ageSec := float64(e.cfg.Now().UTC().UnixMilli()-oldestUncertainMs) / 1000.0
		if ageSec < 0 {
			ageSec = 0
		}
		e.metrics.SetUncertainAgeSeconds(ageSec)
	} else {
		e.metrics.SetUncertainAgeSeconds(0)
	}
	return nil
}

func (e *Engine) refreshMetricsAsync(ctx context.Context) {
	if e.metrics == nil {
		return
	}
	if err := e.RefreshMetrics(ctx); err != nil && !errors.Is(err, store.ErrClosed) && ctx.Err() == nil {
		e.cfg.Logger.Warn("outbox: refresh metrics failed", "err", err)
	}
}

func (e *Engine) loadPayloadBytes(ctx context.Context, se SideEffect) ([]byte, error) {
	dec, err := decodePayloadBlob(se.Kind, se.PayloadBlob)
	if err != nil {
		return nil, err
	}
	if dec.BlobSHA256 != "" {
		if e.blob == nil {
			return nil, fmt.Errorf("%w: side effect %s references blob %s but no BlobStore is configured",
				ErrInvalidRequest, se.ID, dec.BlobSHA256)
		}
		f, _, err := e.blob.OpenFile(ctx, dec.BlobSHA256)
		if err != nil {
			return nil, fmt.Errorf("outbox: open payload blob %s: %w", dec.BlobSHA256, err)
		}
		defer func() { _ = f.Close() }()
		raw, err := io.ReadAll(f)
		if err != nil {
			return nil, fmt.Errorf("outbox: read payload blob %s: %w", dec.BlobSHA256, err)
		}
		return raw, nil
	}
	return dec.Inline, nil
}

func (e *Engine) recordNonTxAudit(ctx context.Context, ev AuditEvent) error {
	if e.audit == nil || e.txAudit != nil {
		return nil
	}
	if err := e.audit.Record(ctx, ev); err != nil {
		return fmt.Errorf("outbox: audit %s for %s: %w", ev.Action, ev.Target, err)
	}
	return nil
}

func (e *Engine) incrementAttempt(ctx context.Context, id string) (int, error) {
	var attempts int
	err := e.store.Tx(ctx, func(w *store.Writer) error {
		nowMs := e.cfg.Now().UTC().UnixMilli()
		if _, err := w.ExecContext(ctx, `
			UPDATE side_effect
			SET attempts = attempts + 1, updated_at = ?
			WHERE id = ? AND state = ?`,
			nowMs, id, string(StateExecuting),
		); err != nil {
			return fmt.Errorf("outbox: increment attempt for %s: %w", id, err)
		}
		return w.QueryRowContext(ctx, `SELECT attempts FROM side_effect WHERE id = ?`, id).Scan(&attempts)
	})
	return attempts, err
}

// --- SQLite query helpers ---

type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func querySideEffectByID(ctx context.Context, q rowQuerier, id string) (SideEffect, bool, error) {
	row := q.QueryRowContext(ctx, `
		SELECT id, origin_kind, origin_id, thread_id, initiator_id,
		       kind, target, idem_key, payload_blob, state,
		       attempts, result, created_at, updated_at, resolved_by, resolution
		FROM side_effect WHERE id = ?`, id)
	se, err := scanSideEffect(row)
	if errors.Is(err, sql.ErrNoRows) {
		return SideEffect{}, false, nil
	}
	if err != nil {
		return SideEffect{}, false, fmt.Errorf("outbox: read side_effect %s: %w", id, err)
	}
	return se, true, nil
}

func querySideEffectByIdemKey(ctx context.Context, q rowQuerier, idemKey string) (SideEffect, bool, error) {
	row := q.QueryRowContext(ctx, `
		SELECT id, origin_kind, origin_id, thread_id, initiator_id,
		       kind, target, idem_key, payload_blob, state,
		       attempts, result, created_at, updated_at, resolved_by, resolution
		FROM side_effect WHERE idem_key = ?`, idemKey)
	se, err := scanSideEffect(row)
	if errors.Is(err, sql.ErrNoRows) {
		return SideEffect{}, false, nil
	}
	if err != nil {
		return SideEffect{}, false, fmt.Errorf("outbox: read side_effect by idem_key: %w", err)
	}
	return se, true, nil
}

func findTargetBlocker(ctx context.Context, q rowQuerier, target, excludeID string) (*TargetBlockedError, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT id, origin_kind, origin_id, thread_id, initiator_id,
		       kind, target, idem_key, payload_blob, state,
		       attempts, result, created_at, updated_at, resolved_by, resolution
		FROM side_effect
		WHERE target = ? AND state IN (?, ?) AND id <> ?
		ORDER BY created_at ASC, id ASC`,
		target, string(StateUncertain), string(StateExecuting), excludeID)
	if err != nil {
		return nil, fmt.Errorf("outbox: check blockers for target %q: %w", target, err)
	}
	defer func() { _ = rows.Close() }()

	var busy *TargetBlockedError
	for rows.Next() {
		se, err := scanSideEffect(rows)
		if err != nil {
			return nil, err
		}
		if se.Notice {
			// C19 [V6]: notice=1 intents never block other intents to the same target.
			continue
		}
		if se.State == StateUncertain {
			// Uncertain takes precedence over Executing as a blocker reason.
			return &TargetBlockedError{
				Target:       target,
				BlockerID:    se.ID,
				BlockerState: StateUncertain,
			}, nil
		}
		if se.State == StateExecuting && busy == nil {
			busy = &TargetBlockedError{
				Target:       target,
				BlockerID:    se.ID,
				BlockerState: StateExecuting,
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("outbox: iterate blockers for target %q: %w", target, err)
	}
	return busy, nil
}

func scanSideEffect(scanner interface{ Scan(...any) error }) (SideEffect, error) {
	var (
		se          SideEffect
		originKind  sql.NullString
		originID    sql.NullString
		threadID    sql.NullString
		initiatorID sql.NullString
		kindStr     string
		payloadBlob sql.NullString
		stateStr    string
		result      sql.NullString
		createdAt   sql.NullInt64
		updatedAt   sql.NullInt64
		resolvedBy  sql.NullString
		resolution  sql.NullString
	)
	if err := scanner.Scan(
		&se.ID, &originKind, &originID, &threadID, &initiatorID,
		&kindStr, &se.Target, &se.IdemKey, &payloadBlob, &stateStr,
		&se.Attempts, &result, &createdAt, &updatedAt, &resolvedBy, &resolution,
	); err != nil {
		return SideEffect{}, err
	}
	se.OriginKind = originKind.String
	se.OriginID = originID.String
	se.ThreadID = threadID.String
	se.InitiatorID = initiatorID.String
	se.Kind = Kind(kindStr)
	se.PayloadBlob = payloadBlob.String
	se.State = State(stateStr)
	se.Result = result.String
	se.CreatedAt = createdAt.Int64
	se.UpdatedAt = updatedAt.Int64
	se.ResolvedBy = resolvedBy.String
	se.Resolution = resolution.String

	if dec, err := decodePayloadBlob(se.Kind, se.PayloadBlob); err == nil {
		se.Notice = dec.Notice
		se.LockResource = dec.LockResource
		se.FencingToken = dec.FencingToken
		se.RetryOf = dec.RetryOf
	}
	return se, nil
}

func appendThreadEvent(ctx context.Context, w *store.Writer, eventType string, se SideEffect) error {
	if se.ThreadID == "" {
		return nil
	}
	raw, err := encodeSideEffectEvent(eventType, se)
	if err != nil {
		return err
	}
	if _, err := w.AppendEvent(ctx, "thread:"+se.ThreadID, eventType, raw); err != nil {
		return fmt.Errorf("outbox: append %s for %s: %w", eventType, se.ID, err)
	}
	return nil
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}
