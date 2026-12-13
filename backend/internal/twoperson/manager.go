package twoperson

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"
	"google.golang.org/protobuf/encoding/protojson"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// Options configures a twoperson Manager.
type Options struct {
	Audit     AuditSink
	Notifier  Notifier
	Publisher Publisher
	Logger    *slog.Logger
	Now       func() time.Time
}

// Manager persists, validates, confirms, cancels, expires, and executes R30 two-person actions
// (including 10-minute solo-mode delays) backed by SQLite table `two_person_request`.
type Manager struct {
	store    *store.Store
	policy   *policy.Engine
	audit    AuditSink
	txAudit  TxAuditSink
	notifier Notifier
	pub      Publisher
	log      *slog.Logger
	now      func() time.Time

	execMu    sync.RWMutex
	executors map[string]ActionExecutor
}

// New constructs a two-person workflow Manager.
func New(st *store.Store, pol *policy.Engine, opts Options) (*Manager, error) {
	if st == nil {
		return nil, errors.New("twoperson: store is required")
	}
	if pol == nil {
		return nil, errors.New("twoperson: policy engine is required")
	}
	if opts.Audit == nil {
		opts.Audit = nopAuditSink{}
	}
	if opts.Notifier == nil {
		opts.Notifier = nopNotifier{}
	}
	if opts.Publisher == nil {
		opts.Publisher = nopPublisher{}
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}

	var txAudit TxAuditSink
	if ta, ok := opts.Audit.(TxAuditSink); ok {
		txAudit = ta
	}

	return &Manager{
		store:     st,
		policy:    pol,
		audit:     opts.Audit,
		txAudit:   txAudit,
		notifier:  opts.Notifier,
		pub:       opts.Publisher,
		log:       opts.Logger,
		now:       now,
		executors: make(map[string]ActionExecutor),
	}, nil
}

// RegisterExecutor attaches an ActionExecutor that runs atomically inside the confirmation or
// solo-execution SQLite writer transaction for action.
func (m *Manager) RegisterExecutor(action string, exec ActionExecutor) {
	canon, ok := NormalizeAction(action)
	if !ok {
		canon = strings.TrimSpace(action)
	}
	m.execMu.Lock()
	if exec == nil {
		delete(m.executors, canon)
	} else {
		m.executors[canon] = exec
	}
	m.execMu.Unlock()
}

func (m *Manager) executorFor(action string) ActionExecutor {
	m.execMu.RLock()
	exec := m.executors[action]
	m.execMu.RUnlock()
	return exec
}

// Request creates a persisted two_person_request row (state `pending` or, when no eligible second
// person exists and solo fallback is allowed, `solo_delayed` with a 10-minute delay).
func (m *Manager) Request(ctx context.Context, in RequestInput) (Request, error) {
	if isMobileOrH5Client(in.ClientKind) {
		err := newError(ErrDesktopRequired, "initiating a two-person action requires a desktop client", nil)
		m.recordAudit(ctx, AuditEvent{
			Action: "two_person.refused",
			Actor:  in.InitiatorID,
			Target: strings.TrimSpace(in.Target),
			Detail: map[string]any{"action": strings.TrimSpace(in.Action), "reason": ReasonDesktopRequired},
		})
		return Request{}, err
	}

	action, ok := NormalizeAction(in.Action)
	if !ok {
		return Request{}, newError(ErrInvalidArgument, fmt.Sprintf("unknown two-person action %q", in.Action), nil)
	}
	rule, ok := m.policy.TwoPersonRuleFor(action)
	if !ok {
		return Request{}, newError(ErrInvalidArgument, fmt.Sprintf("two-person action %q is not configured in policy", action), nil)
	}

	target := strings.TrimSpace(in.Target)
	if target == "" {
		return Request{}, newError(ErrInvalidArgument, "target is required", nil)
	}
	if strings.TrimSpace(in.InitiatorID) == "" {
		return Request{}, newError(ErrInvalidArgument, "initiator_id is required", nil)
	}
	if err := ValidatePayloadNoSecrets(in.Payload); err != nil {
		return Request{}, err
	}

	// Validate initiator eligibility via policy engine.
	initiator, err := m.policy.LoadActor(ctx, in.InitiatorID)
	if err != nil {
		return Request{}, mapPolicyError(err)
	}
	evalTarget := policy.Target{
		Kind:           "two_person",
		ID:             target,
		TargetMemberID: target,
	}
	initDec := m.policy.Evaluate(ctx, policy.Request{
		Actors: []policy.Actor{initiator},
		Action: action,
		Target: evalTarget,
	})
	if initDec.Effect == policy.EffectDeny {
		err := mapPolicyDecisionError(initDec)
		m.recordAudit(ctx, AuditEvent{
			Action: "two_person.refused",
			Actor:  in.InitiatorID,
			Target: target,
			Detail: map[string]any{"action": action, "reason": ReasonOf(err)},
		})
		return Request{}, err
	}

	// Determine eligible second persons.
	var eligibleIDs []string
	if rule.SecondRule == policy.SecondRuleTargetAccepts {
		if target == in.InitiatorID {
			return Request{}, newError(ErrSelfConfirm, "ownership transfer target cannot be the initiator", nil)
		}
		targetActor, err := m.policy.LoadActor(ctx, target)
		if err != nil {
			return Request{}, mapPolicyError(err)
		}
		dec := m.policy.ConfirmTwoPerson(action, initiator, targetActor, policy.Target{TargetMemberID: target})
		if !dec.Allowed {
			return Request{}, mapPolicyDecisionError(dec)
		}
		eligibleIDs = []string{target}
	} else {
		eligibleIDs, err = m.policy.ListEligibleSecondPersonIDs(ctx, action, in.InitiatorID)
		if err != nil {
			return Request{}, fmt.Errorf("twoperson: list eligible confirmers: %w", err)
		}
	}

	ttl := rule.TTL
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	soloDelay := rule.SoloDelay
	if soloDelay <= 0 {
		soloDelay = DefaultSoloDelay
	}

	nowMs := m.now().UTC().UnixMilli()
	expiresAt := nowMs + ttl.Milliseconds()
	state := StatePending
	var soloDueAt *int64

	if len(eligibleIDs) == 0 {
		if !rule.SoloFallback {
			return Request{}, newError(ErrSoloNotAllowed, fmt.Sprintf("%s cannot run in solo mode without an eligible second person", action), nil)
		}
		if in.RequireSoloConfirmation && !in.SoloConfirmed {
			return Request{}, newError(ErrSoloConfirmationRequired, "solo-mode two-person action requires explicit confirmation before starting the 10-minute delay", nil)
		}
		state = StateSoloDelayed
		due := nowMs + soloDelay.Milliseconds()
		soloDueAt = &due
	}

	summary := strings.TrimSpace(in.Summary)
	if summary == "" {
		summary = fmt.Sprintf("%s on %s", action, target)
	}
	reason := strings.TrimSpace(in.Reason)
	env := storedPayloadEnvelope{
		Summary: summary,
		Reason:  reason,
		Data:    cloneMap(in.Payload),
	}
	payloadBytes, err := json.Marshal(env)
	if err != nil {
		return Request{}, fmt.Errorf("twoperson: marshal payload: %w", err)
	}

	reqID := "tpr_" + ulid.Make().String()
	needsSuper := 0
	if rule.NeedsSuperAdmin {
		needsSuper = 1
	}

	var (
		created      Request
		expiredStale []Request
	)

	err = m.store.Tx(ctx, func(w *store.Writer) error {
		// Expire any stale open request for (action, target) before inserting so an expired
		// row never blocks a fresh request with two_person_pending.
		stale, err := expireMatchingOpenTx(ctx, w, action, target, nowMs)
		if err != nil {
			return err
		}
		expiredStale = stale
		for _, exp := range expiredStale {
			if err := m.appendRequestEventTx(ctx, w, "twoperson.expired", exp); err != nil {
				return err
			}
			if m.txAudit != nil {
				if err := m.txAudit.RecordTx(ctx, w, AuditEvent{
					Action: "two_person.expired",
					Actor:  "system",
					Target: exp.ID,
					Detail: map[string]any{"action": exp.Action, "target": exp.Target, "initiator_id": exp.InitiatorID},
				}); err != nil {
					return err
				}
			}
		}

		// Check if an unexpired open request already exists for (action, target).
		var existingID string
		err = w.QueryRowContext(ctx, `
			SELECT id FROM two_person_request
			WHERE action = ? AND target = ? AND state IN ('pending', 'solo_delayed')`,
			action, target).Scan(&existingID)
		if err == nil {
			return newError(ErrTwoPersonPending, fmt.Sprintf("a two-person request (%s) for %s on %s is already open", existingID, action, target), nil)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("check open two_person_request: %w", err)
		}

		var soloDueVal any
		if soloDueAt != nil {
			soloDueVal = *soloDueAt
		}
		_, err = w.ExecContext(ctx, `
			INSERT INTO two_person_request (
				id, action, target, payload_json, initiator_id, initiated_at, expires_at,
				needs_super_admin, state, solo_due_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			reqID, action, target, string(payloadBytes), in.InitiatorID, nowMs, expiresAt,
			needsSuper, string(state), soloDueVal)
		if err != nil {
			if strings.Contains(err.Error(), "UNIQUE constraint failed") {
				return newError(ErrTwoPersonPending, fmt.Sprintf("a two-person request for %s on %s is already open", action, target), err)
			}
			return fmt.Errorf("insert two_person_request: %w", err)
		}

		created, err = loadRequestTx(ctx, w, reqID)
		if err != nil {
			return err
		}
		if err := m.appendRequestEventTx(ctx, w, "twoperson.requested", created); err != nil {
			return err
		}

		if m.txAudit != nil {
			if err := m.txAudit.RecordTx(ctx, w, requestAuditEvent(created, state == StateSoloDelayed)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return Request{}, err
	}

	if m.txAudit == nil {
		for _, exp := range expiredStale {
			m.recordAudit(ctx, AuditEvent{
				Action: "two_person.expired",
				Actor:  "system",
				Target: exp.ID,
				Detail: map[string]any{"action": exp.Action, "target": exp.Target, "initiator_id": exp.InitiatorID},
			})
		}
		m.recordAudit(ctx, requestAuditEvent(created, state == StateSoloDelayed))
	}

	if state == StateSoloDelayed {
		if nerr := m.notifier.NotifySoloStarted(ctx, created); nerr != nil {
			m.log.Warn("twoperson: solo start notification failed", "request_id", created.ID, "err", nerr)
		}
	} else {
		if nerr := m.notifier.NotifyTwoPersonRequested(ctx, created, eligibleIDs); nerr != nil {
			m.log.Warn("twoperson: request notification failed", "request_id", created.ID, "err", nerr)
		}
	}
	return created, nil
}

// Confirm validates a second person's confirmation and executes the underlying action atomically
// inside one SQLite writer transaction (R30, ADR 0013, ADR 0085).
//
// Hard rules enforced unconditionally:
//   - Mobile/H5 clients are refused with permission_denied/desktop_required (R30, R36).
//   - Initiator attempting to confirm their own request ALWAYS receives permission_denied/self_confirm
//     (never legacy alias two_person_required, ADR 0013).
//   - Concurrent confirmations execute the underlying action at most once.
func (m *Manager) Confirm(ctx context.Context, in ConfirmInput) (Request, error) {
	if strings.TrimSpace(in.RequestID) == "" || strings.TrimSpace(in.ActorID) == "" {
		return Request{}, newError(ErrInvalidArgument, "request_id and actor_id are required", nil)
	}
	if isMobileOrH5Client(in.ClientKind) {
		err := newError(ErrDesktopRequired, "two-person approvals require a desktop client", nil)
		m.recordAudit(ctx, AuditEvent{
			Action: "two_person.refused",
			Actor:  in.ActorID,
			Target: in.RequestID,
			Detail: map[string]any{"reason": ReasonDesktopRequired},
		})
		return Request{}, err
	}

	req, err := m.Get(ctx, in.RequestID)
	if err != nil {
		return Request{}, err
	}

	// Hard rule (R30, Master Plan 8.6, ADR 0013): initiator can NEVER confirm their own request,
	// even when the request is in solo_delayed state.
	if in.ActorID == req.InitiatorID {
		err := newError(ErrSelfConfirm, "initiator cannot confirm their own two-person action", nil)
		m.recordAudit(ctx, AuditEvent{
			Action: "two_person.refused",
			Actor:  in.ActorID,
			Target: req.ID,
			Detail: map[string]any{
				"action":       req.Action,
				"target":       req.Target,
				"initiator_id": req.InitiatorID,
				"reason":       ReasonSelfConfirm,
			},
		})
		return Request{}, err
	}

	if req.State != StatePending {
		return Request{}, newError(ErrNotPending, fmt.Sprintf("two-person request %s is in state %q and cannot be confirmed", req.ID, req.State), nil)
	}

	nowMs := m.now().UTC().UnixMilli()
	if nowMs >= req.ExpiresAt {
		if expErr := m.expireSingle(ctx, req.ID, nowMs); expErr != nil {
			m.log.Warn("twoperson: mark expired during confirm failed", "request_id", req.ID, "err", expErr)
		}
		return Request{}, newError(ErrExpired, fmt.Sprintf("two-person request %s expired", req.ID), nil)
	}

	// Re-evaluate both initiator and confirmer at confirmation time (Master Plan C7).
	initiator, err := m.policy.LoadActor(ctx, req.InitiatorID)
	if err != nil {
		return Request{}, mapPolicyError(err)
	}
	confirmer, err := m.policy.LoadActor(ctx, in.ActorID)
	if err != nil {
		return Request{}, mapPolicyError(err)
	}
	dec := m.policy.ConfirmTwoPerson(req.Action, initiator, confirmer, policy.Target{
		Kind:           "two_person",
		ID:             req.Target,
		TargetMemberID: req.Target,
	})
	if !dec.Allowed {
		err := mapPolicyDecisionError(dec)
		m.recordAudit(ctx, AuditEvent{
			Action: "two_person.refused",
			Actor:  in.ActorID,
			Target: req.ID,
			Detail: map[string]any{
				"action":       req.Action,
				"target":       req.Target,
				"initiator_id": req.InitiatorID,
				"reason":       ReasonOf(err),
			},
		})
		return Request{}, err
	}

	exec := m.executorFor(req.Action)
	var (
		updated     Request
		afterCommit func(context.Context)
	)

	err = m.store.Tx(ctx, func(w *store.Writer) error {
		res, err := w.ExecContext(ctx, `
			UPDATE two_person_request
			SET state = 'confirmed', second_id = ?, second_at = ?
			WHERE id = ? AND state = 'pending' AND expires_at > ?`,
			in.ActorID, nowMs, req.ID, nowMs)
		if err != nil {
			return fmt.Errorf("confirm two_person_request %s: %w", req.ID, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			cur, rerr := loadRequestTx(ctx, w, req.ID)
			if rerr != nil {
				return rerr
			}
			if cur.State == StatePending && nowMs >= cur.ExpiresAt {
				return newError(ErrExpired, fmt.Sprintf("two-person request %s expired", req.ID), nil)
			}
			return newError(ErrNotPending, fmt.Sprintf("two-person request %s is already %q", req.ID, cur.State), nil)
		}

		cur, err := loadRequestTx(ctx, w, req.ID)
		if err != nil {
			return err
		}

		finalState := StateConfirmed
		resultText := "confirmed"
		if exec != nil {
			resStr, cb, execErr := exec.ExecuteTx(ctx, w, cur)
			if execErr != nil {
				return execErr
			}
			finalState = StateDone
			resultText = resStr
			afterCommit = cb
		}

		if _, err := w.ExecContext(ctx,
			`UPDATE two_person_request SET state = ?, result = ? WHERE id = ?`,
			string(finalState), resultText, req.ID); err != nil {
			return fmt.Errorf("finalize two_person_request %s: %w", req.ID, err)
		}

		updated, err = loadRequestTx(ctx, w, req.ID)
		if err != nil {
			return err
		}
		if err := m.appendRequestEventTx(ctx, w, "twoperson.confirmed", updated); err != nil {
			return err
		}
		if m.txAudit != nil {
			if err := m.txAudit.RecordTx(ctx, w, approvedAuditEvent(updated)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return Request{}, err
	}

	if m.txAudit == nil {
		m.recordAudit(ctx, approvedAuditEvent(updated))
	}
	if afterCommit != nil {
		afterCommit(ctx)
	}
	_ = m.notifier.NotifyTwoPersonResolved(ctx, updated, "approved")
	return updated, nil
}

// Cancel cancels a pending or solo_delayed two-person request. Allowed for the initiator or any
// active admin/super_admin (Master Plan C7: an eligible person may cancel a solo_delayed request).
func (m *Manager) Cancel(ctx context.Context, in CancelInput) (Request, error) {
	if strings.TrimSpace(in.RequestID) == "" || strings.TrimSpace(in.ActorID) == "" {
		return Request{}, newError(ErrInvalidArgument, "request_id and actor_id are required", nil)
	}
	if isMobileOrH5Client(in.ClientKind) {
		return Request{}, newError(ErrDesktopRequired, "cancelling a two-person action requires a desktop client", nil)
	}

	req, err := m.Get(ctx, in.RequestID)
	if err != nil {
		return Request{}, err
	}
	if req.State != StatePending && req.State != StateSoloDelayed {
		return Request{}, newError(ErrNotPending, fmt.Sprintf("two-person request %s is already %q", req.ID, req.State), nil)
	}

	actor, err := m.policy.LoadActor(ctx, in.ActorID)
	if err != nil {
		return Request{}, mapPolicyError(err)
	}
	if actor.EffectiveStatus() != policy.MemberStatusActive {
		return Request{}, newError(ErrMemberDeactivated, "caller account is not active", nil)
	}
	if in.ActorID != req.InitiatorID && !isAdminOrSuperAdmin(actor, m.now().UTC().UnixMilli()) {
		return Request{}, newError(ErrRoleDenied, "only the initiator or an admin may cancel this two-person request", nil)
	}

	reason := strings.TrimSpace(in.Reason)
	if reason == "" {
		reason = "cancelled"
	}
	nowMs := m.now().UTC().UnixMilli()
	var updated Request

	err = m.store.Tx(ctx, func(w *store.Writer) error {
		res, err := w.ExecContext(ctx, `
			UPDATE two_person_request
			SET state = 'cancelled', result = ?
			WHERE id = ? AND state IN ('pending', 'solo_delayed')`,
			reason, req.ID)
		if err != nil {
			return fmt.Errorf("cancel two_person_request %s: %w", req.ID, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return newError(ErrNotPending, fmt.Sprintf("two-person request %s is no longer open", req.ID), nil)
		}
		updated, err = loadRequestTx(ctx, w, req.ID)
		if err != nil {
			return err
		}
		if err := m.appendRequestEventTx(ctx, w, "twoperson.cancelled", updated); err != nil {
			return err
		}
		if m.txAudit != nil {
			if err := m.txAudit.RecordTx(ctx, w, cancelledAuditEvent("two_person.cancelled", updated, in.ActorID, reason, nowMs)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return Request{}, err
	}

	if m.txAudit == nil {
		m.recordAudit(ctx, cancelledAuditEvent("two_person.cancelled", updated, in.ActorID, reason, nowMs))
	}
	_ = m.notifier.NotifyTwoPersonResolved(ctx, updated, "cancelled")
	return updated, nil
}

// Decline lets an eligible second person explicitly decline a pending two-person request
// (Master Plan 8.7 & C7), cancelling execution and auditing two_person.declined.
func (m *Manager) Decline(ctx context.Context, in DeclineInput) (Request, error) {
	if strings.TrimSpace(in.RequestID) == "" || strings.TrimSpace(in.ActorID) == "" {
		return Request{}, newError(ErrInvalidArgument, "request_id and actor_id are required", nil)
	}
	if isMobileOrH5Client(in.ClientKind) {
		return Request{}, newError(ErrDesktopRequired, "declining a two-person action requires a desktop client", nil)
	}

	req, err := m.Get(ctx, in.RequestID)
	if err != nil {
		return Request{}, err
	}
	if req.State != StatePending {
		return Request{}, newError(ErrNotPending, fmt.Sprintf("two-person request %s is in state %q", req.ID, req.State), nil)
	}

	initiator, err := m.policy.LoadActor(ctx, req.InitiatorID)
	if err != nil {
		return Request{}, mapPolicyError(err)
	}
	decliner, err := m.policy.LoadActor(ctx, in.ActorID)
	if err != nil {
		return Request{}, mapPolicyError(err)
	}
	dec := m.policy.ConfirmTwoPerson(req.Action, initiator, decliner, policy.Target{
		Kind:           "two_person",
		ID:             req.Target,
		TargetMemberID: req.Target,
	})
	if !dec.Allowed {
		err := mapPolicyDecisionError(dec)
		m.recordAudit(ctx, AuditEvent{
			Action: "two_person.refused",
			Actor:  in.ActorID,
			Target: req.ID,
			Detail: map[string]any{"action": req.Action, "reason": ReasonOf(err)},
		})
		return Request{}, err
	}

	reason := strings.TrimSpace(in.Reason)
	resultText := "declined"
	if reason != "" {
		resultText = "declined: " + reason
	}
	nowMs := m.now().UTC().UnixMilli()
	var updated Request

	err = m.store.Tx(ctx, func(w *store.Writer) error {
		res, err := w.ExecContext(ctx, `
			UPDATE two_person_request
			SET state = 'cancelled', second_id = ?, second_at = ?, result = ?
			WHERE id = ? AND state = 'pending'`,
			in.ActorID, nowMs, resultText, req.ID)
		if err != nil {
			return fmt.Errorf("decline two_person_request %s: %w", req.ID, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return newError(ErrNotPending, fmt.Sprintf("two-person request %s is no longer pending", req.ID), nil)
		}
		updated, err = loadRequestTx(ctx, w, req.ID)
		if err != nil {
			return err
		}
		if err := m.appendRequestEventTx(ctx, w, "twoperson.cancelled", updated); err != nil {
			return err
		}
		if m.txAudit != nil {
			if err := m.txAudit.RecordTx(ctx, w, cancelledAuditEvent("two_person.declined", updated, in.ActorID, reason, nowMs)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return Request{}, err
	}

	if m.txAudit == nil {
		m.recordAudit(ctx, cancelledAuditEvent("two_person.declined", updated, in.ActorID, reason, nowMs))
	}
	_ = m.notifier.NotifyTwoPersonResolved(ctx, updated, "declined")
	return updated, nil
}

// Get loads a single two_person_request by ID.
func (m *Manager) Get(ctx context.Context, requestID string) (Request, error) {
	if strings.TrimSpace(requestID) == "" {
		return Request{}, newError(ErrInvalidArgument, "request_id is required", nil)
	}
	var req Request
	err := m.store.Read(ctx, func(r *store.Reader) error {
		var rerr error
		req, rerr = loadRequestTx(ctx, r, requestID)
		return rerr
	})
	if err != nil {
		return Request{}, err
	}
	return req, nil
}

// List returns two_person_request rows matching filter, newest first.
func (m *Manager) List(ctx context.Context, filter ListFilter) ([]Request, error) {
	var out []Request
	err := m.store.Read(ctx, func(r *store.Reader) error {
		query := selectRequestBaseSQL
		var args []any
		if len(filter.States) > 0 {
			placeholders := make([]string, 0, len(filter.States))
			for _, st := range filter.States {
				if !ValidState(st) {
					return newError(ErrInvalidArgument, fmt.Sprintf("unknown state %q", st), nil)
				}
				placeholders = append(placeholders, "?")
				args = append(args, string(st))
			}
			query += " WHERE r.state IN (" + strings.Join(placeholders, ",") + ")"
		}
		query += " ORDER BY r.initiated_at DESC, r.id DESC"

		rows, err := r.QueryContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("list two_person_request: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			rec, serr := scanRequestRow(rows)
			if serr != nil {
				return serr
			}
			out = append(out, rec)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Sweep expires pending requests past expires_at (24 h) and executes solo_delayed requests whose
// 10-minute solo_due_at has elapsed (R30, WP-180 steps 4–5).
func (m *Manager) Sweep(ctx context.Context) (SweepReport, error) {
	nowMs := m.now().UTC().UnixMilli()
	var report SweepReport

	// 1. Expire pending requests past expires_at.
	var expired []Request
	err := m.store.Tx(ctx, func(w *store.Writer) error {
		rows, err := w.QueryContext(ctx,
			`SELECT id FROM two_person_request WHERE state = 'pending' AND expires_at <= ? ORDER BY initiated_at ASC`,
			nowMs)
		if err != nil {
			return fmt.Errorf("query expired two_person_request: %w", err)
		}
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}

		for _, id := range ids {
			res, err := w.ExecContext(ctx,
				`UPDATE two_person_request SET state = 'expired', result = 'expired' WHERE id = ? AND state = 'pending' AND expires_at <= ?`,
				id, nowMs)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if n == 0 {
				continue
			}
			rec, err := loadRequestTx(ctx, w, id)
			if err != nil {
				return err
			}
			if err := m.appendRequestEventTx(ctx, w, "twoperson.expired", rec); err != nil {
				return err
			}
			if m.txAudit != nil {
				if err := m.txAudit.RecordTx(ctx, w, AuditEvent{
					Action: "two_person.expired",
					Actor:  "system",
					Target: rec.ID,
					Detail: map[string]any{"action": rec.Action, "target": rec.Target, "initiator_id": rec.InitiatorID},
				}); err != nil {
					return err
				}
			}
			expired = append(expired, rec)
		}
		return nil
	})
	if err != nil {
		return report, fmt.Errorf("twoperson: sweep expired: %w", err)
	}
	for _, rec := range expired {
		report.ExpiredIDs = append(report.ExpiredIDs, rec.ID)
		if m.txAudit == nil {
			m.recordAudit(ctx, AuditEvent{
				Action: "two_person.expired",
				Actor:  "system",
				Target: rec.ID,
				Detail: map[string]any{"action": rec.Action, "target": rec.Target, "initiator_id": rec.InitiatorID},
			})
		}
		_ = m.notifier.NotifyTwoPersonResolved(ctx, rec, "expired")
	}

	// 2. Find matured solo_delayed requests (solo_due_at <= nowMs).
	var dueSoloIDs []string
	err = m.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx,
			`SELECT id FROM two_person_request WHERE state = 'solo_delayed' AND solo_due_at IS NOT NULL AND solo_due_at <= ? ORDER BY solo_due_at ASC`,
			nowMs)
		if err != nil {
			return fmt.Errorf("query due solo two_person_request: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			dueSoloIDs = append(dueSoloIDs, id)
		}
		return rows.Err()
	})
	if err != nil {
		return report, fmt.Errorf("twoperson: query due solo requests: %w", err)
	}

	for _, id := range dueSoloIDs {
		status, err := m.executeSoloOne(ctx, id, nowMs)
		if err != nil {
			m.log.Warn("twoperson: solo execution failed", "request_id", id, "err", err)
			report.SoloFailedIDs = append(report.SoloFailedIDs, id)
			continue
		}
		if status == StateDone {
			report.SoloExecutedIDs = append(report.SoloExecutedIDs, id)
		}
	}

	return report, nil
}

func (m *Manager) executeSoloOne(ctx context.Context, id string, nowMs int64) (State, error) {
	req, err := m.Get(ctx, id)
	if err != nil {
		return "", err
	}
	if req.State != StateSoloDelayed || req.SoloDueAt == nil || *req.SoloDueAt > nowMs {
		return req.State, nil
	}

	// Verify initiator is still active before executing.
	initiator, err := m.policy.LoadActor(ctx, req.InitiatorID)
	if err != nil || initiator.EffectiveStatus() != policy.MemberStatusActive {
		_ = m.cancelDeactivatedSolo(ctx, id, nowMs)
		return StateCancelled, nil
	}

	exec := m.executorFor(req.Action)
	var (
		updated     Request
		afterCommit func(context.Context)
	)

	err = m.store.Tx(ctx, func(w *store.Writer) error {
		// Re-check atomically that it was not cancelled concurrently.
		cur, err := loadRequestTx(ctx, w, id)
		if err != nil {
			return err
		}
		if cur.State != StateSoloDelayed || cur.SoloDueAt == nil || *cur.SoloDueAt > nowMs {
			updated = cur
			return nil
		}

		resultText := "solo_executed"
		if exec != nil {
			resStr, cb, execErr := exec.ExecuteTx(ctx, w, cur)
			if execErr != nil {
				return execErr
			}
			if resStr != "" {
				resultText = resStr
			}
			afterCommit = cb
		}

		res, err := w.ExecContext(ctx, `
			UPDATE two_person_request
			SET state = 'done', result = ?
			WHERE id = ? AND state = 'solo_delayed' AND solo_due_at <= ?`,
			resultText, id, nowMs)
		if err != nil {
			return fmt.Errorf("finalize solo two_person_request %s: %w", id, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}

		updated, err = loadRequestTx(ctx, w, id)
		if err != nil {
			return err
		}
		if err := m.appendRequestEventTx(ctx, w, "twoperson.confirmed", updated); err != nil {
			return err
		}
		if m.txAudit != nil {
			if err := m.txAudit.RecordTx(ctx, w, soloExecutedAuditEvent(updated, nowMs)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		// Record permanent failure state so a broken action does not hot-loop every sweep.
		_ = m.markSoloFailed(ctx, id, err.Error(), nowMs)
		return StateFailed, err
	}

	if updated.State != StateDone {
		return updated.State, nil
	}
	if m.txAudit == nil {
		m.recordAudit(ctx, soloExecutedAuditEvent(updated, nowMs))
	}
	if afterCommit != nil {
		afterCommit(ctx)
	}
	if nerr := m.notifier.NotifySoloExecuted(ctx, updated); nerr != nil {
		m.log.Warn("twoperson: solo executed notification failed", "request_id", updated.ID, "err", nerr)
	}
	return StateDone, nil
}

func (m *Manager) cancelDeactivatedSolo(ctx context.Context, id string, nowMs int64) error {
	var updated Request
	err := m.store.Tx(ctx, func(w *store.Writer) error {
		res, err := w.ExecContext(ctx,
			`UPDATE two_person_request SET state = 'cancelled', result = 'initiator_deactivated' WHERE id = ? AND state = 'solo_delayed'`,
			id)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return nil
		}
		updated, err = loadRequestTx(ctx, w, id)
		if err != nil {
			return err
		}
		return m.appendRequestEventTx(ctx, w, "twoperson.cancelled", updated)
	})
	if err == nil && updated.ID != "" {
		m.recordAudit(ctx, cancelledAuditEvent("two_person.cancelled", updated, "system", "initiator_deactivated", nowMs))
	}
	return err
}

func (m *Manager) markSoloFailed(ctx context.Context, id, reason string, nowMs int64) error {
	var updated Request
	err := m.store.Tx(ctx, func(w *store.Writer) error {
		res, err := w.ExecContext(ctx,
			`UPDATE two_person_request SET state = 'failed', result = ? WHERE id = ? AND state = 'solo_delayed'`,
			reason, id)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return nil
		}
		updated, err = loadRequestTx(ctx, w, id)
		if err != nil {
			return err
		}
		return m.appendRequestEventTx(ctx, w, "twoperson.cancelled", updated)
	})
	if err == nil && updated.ID != "" {
		m.recordAudit(ctx, AuditEvent{
			Action: "two_person.solo_failed",
			Actor:  updated.InitiatorID,
			Target: updated.ID,
			Detail: map[string]any{
				"action":    updated.Action,
				"target":    updated.Target,
				"error":     reason,
				"failed_at": nowMs,
			},
		})
	}
	return err
}

// RunSweeper runs Sweep on interval (default 60s, Dev Plan §3.4) until ctx is cancelled.
func (m *Manager) RunSweeper(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = DefaultSweepInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := m.Sweep(ctx); err != nil {
				m.log.Warn("twoperson: periodic sweep failed", "err", err)
			}
		}
	}
}

func (m *Manager) expireSingle(ctx context.Context, id string, nowMs int64) error {
	var rec Request
	err := m.store.Tx(ctx, func(w *store.Writer) error {
		res, err := w.ExecContext(ctx,
			`UPDATE two_person_request SET state = 'expired', result = 'expired' WHERE id = ? AND state = 'pending' AND expires_at <= ?`,
			id, nowMs)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return nil
		}
		rec, err = loadRequestTx(ctx, w, id)
		if err != nil {
			return err
		}
		if err := m.appendRequestEventTx(ctx, w, "twoperson.expired", rec); err != nil {
			return err
		}
		if m.txAudit != nil {
			return m.txAudit.RecordTx(ctx, w, AuditEvent{
				Action: "two_person.expired",
				Actor:  "system",
				Target: rec.ID,
				Detail: map[string]any{"action": rec.Action, "target": rec.Target, "initiator_id": rec.InitiatorID},
			})
		}
		return nil
	})
	if err == nil && rec.ID != "" && m.txAudit == nil {
		m.recordAudit(ctx, AuditEvent{
			Action: "two_person.expired",
			Actor:  "system",
			Target: rec.ID,
			Detail: map[string]any{"action": rec.Action, "target": rec.Target, "initiator_id": rec.InitiatorID},
		})
	}
	return err
}

func expireMatchingOpenTx(ctx context.Context, w *store.Writer, action, target string, nowMs int64) ([]Request, error) {
	rows, err := w.QueryContext(ctx, `
		SELECT id FROM two_person_request
		WHERE action = ? AND target = ? AND state = 'pending' AND expires_at <= ?`,
		action, target, nowMs)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var expired []Request
	for _, id := range ids {
		if _, err := w.ExecContext(ctx,
			`UPDATE two_person_request SET state = 'expired', result = 'expired' WHERE id = ?`, id); err != nil {
			return nil, err
		}
		rec, err := loadRequestTx(ctx, w, id)
		if err != nil {
			return nil, err
		}
		expired = append(expired, rec)
	}
	return expired, nil
}

func (m *Manager) appendRequestEventTx(ctx context.Context, w *store.Writer, eventType string, req Request) error {
	payload, err := protojson.Marshal(&v1.TwoPersonPayload{Request: RequestToProto(req)})
	if err != nil {
		return fmt.Errorf("marshal %s payload: %w", eventType, err)
	}
	if _, err := w.AppendEvent(ctx, "hub", eventType, payload); err != nil {
		return fmt.Errorf("append %s event: %w", eventType, err)
	}
	return nil
}

func (m *Manager) recordAudit(ctx context.Context, ev AuditEvent) {
	if err := m.audit.Record(ctx, ev); err != nil {
		m.log.Warn("twoperson: audit record failed", "action", ev.Action, "target", ev.Target, "err", err)
	}
}

func requestAuditEvent(req Request, solo bool) AuditEvent {
	detail := map[string]any{
		"request_id":        req.ID,
		"action":            req.Action,
		"target":            req.Target,
		"reason":            req.Reason,
		"needs_super_admin": req.NeedsSuperAdmin,
		"expires_at":        req.ExpiresAt,
		"solo":              solo,
	}
	if solo {
		detail["note"] = "Solo mode: no second approver"
		if req.SoloDueAt != nil {
			detail["solo_due_at"] = *req.SoloDueAt
		}
	}
	return AuditEvent{
		Action: "two_person.requested",
		Actor:  req.InitiatorID,
		Target: req.Target,
		Detail: detail,
	}
}

func approvedAuditEvent(req Request) AuditEvent {
	detail := map[string]any{
		"request_id":   req.ID,
		"action":       req.Action,
		"target":       req.Target,
		"initiator_id": req.InitiatorID,
		"second_id":    req.SecondID,
		"initiated_at": req.InitiatedAt,
		"result":       req.Result,
	}
	if req.SecondAt != nil {
		detail["second_at"] = *req.SecondAt
	}
	return AuditEvent{
		Action: "two_person.approved",
		Actor:  req.SecondID,
		Target: req.Target,
		Detail: detail,
	}
}

func cancelledAuditEvent(action string, req Request, actorID, reason string, atMs int64) AuditEvent {
	return AuditEvent{
		Action: action,
		Actor:  actorID,
		Target: req.Target,
		Detail: map[string]any{
			"request_id":   req.ID,
			"action":       req.Action,
			"initiator_id": req.InitiatorID,
			"reason":       reason,
			"at":           atMs,
		},
	}
}

func soloExecutedAuditEvent(req Request, executedAt int64) AuditEvent {
	detail := map[string]any{
		"request_id":   req.ID,
		"action":       req.Action,
		"target":       req.Target,
		"initiator_id": req.InitiatorID,
		"initiated_at": req.InitiatedAt,
		"executed_at":  executedAt,
		"solo":         true,
		"note":         "Solo mode: no second approver",
		"result":       req.Result,
	}
	if req.SoloDueAt != nil {
		detail["solo_due_at"] = *req.SoloDueAt
	}
	return AuditEvent{
		Action: "two_person.solo_executed",
		Actor:  req.InitiatorID,
		Target: req.Target,
		Detail: detail,
	}
}

const selectRequestBaseSQL = `
	SELECT r.id, r.action, r.target, r.payload_json, r.initiator_id, COALESCE(mi.name, ''),
	       r.initiated_at, r.expires_at, r.needs_super_admin, r.state,
	       COALESCE(r.second_id, ''), COALESCE(ms.name, ''), r.second_at, r.solo_due_at,
	       COALESCE(r.result, '')
	FROM two_person_request r
	LEFT JOIN member mi ON mi.id = r.initiator_id
	LEFT JOIN member ms ON ms.id = r.second_id`

type sqlRowScanner interface {
	Scan(dest ...any) error
}

type sqlQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func loadRequestTx(ctx context.Context, q sqlQuerier, id string) (Request, error) {
	row := q.QueryRowContext(ctx, selectRequestBaseSQL+` WHERE r.id = ?`, id)
	rec, err := scanRequestRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Request{}, newError(ErrNotFound, fmt.Sprintf("two-person request %q not found", id), err)
	}
	return rec, err
}

func scanRequestRow(s sqlRowScanner) (Request, error) {
	var (
		rec         Request
		payloadJSON string
		needsSuper  int
		stateStr    string
		secondAt    sql.NullInt64
		soloDueAt   sql.NullInt64
	)
	if err := s.Scan(
		&rec.ID, &rec.Action, &rec.Target, &payloadJSON, &rec.InitiatorID, &rec.InitiatorName,
		&rec.InitiatedAt, &rec.ExpiresAt, &needsSuper, &stateStr,
		&rec.SecondID, &rec.SecondName, &secondAt, &soloDueAt, &rec.Result,
	); err != nil {
		return Request{}, err
	}
	rec.NeedsSuperAdmin = needsSuper != 0
	rec.State = State(stateStr)
	if secondAt.Valid {
		v := secondAt.Int64
		rec.SecondAt = &v
	}
	if soloDueAt.Valid {
		v := soloDueAt.Int64
		rec.SoloDueAt = &v
	}
	if payloadJSON != "" {
		var env storedPayloadEnvelope
		if err := json.Unmarshal([]byte(payloadJSON), &env); err == nil {
			rec.Summary = env.Summary
			rec.Reason = env.Reason
			rec.Payload = env.Data
		}
	}
	return rec, nil
}

func isAdminOrSuperAdmin(actor policy.Actor, nowMs int64) bool {
	for _, g := range actor.Roles {
		if policy.IsExpiredGrant(g, nowMs) {
			continue
		}
		if g.Scope == policy.ScopeAll && (g.Role == policy.RoleAdmin || g.Role == policy.RoleSuperAdmin) {
			return true
		}
	}
	return false
}

func mapPolicyError(err error) error {
	var pe *policy.Error
	if !errors.As(err, &pe) {
		return err
	}
	switch pe.Reason {
	case policy.ReasonSelfConfirm:
		return newError(ErrSelfConfirm, pe.Message, err)
	case policy.ReasonSuperAdminOnly:
		return newError(ErrSuperAdminOnly, pe.Message, err)
	case policy.ReasonReleaseManagerRequired:
		return newError(ErrReleaseManagerRequired, pe.Message, err)
	case policy.ReasonOwnerOnly:
		return newError(ErrOwnerOnly, pe.Message, err)
	case policy.ReasonMemberDeactivated:
		return newError(ErrMemberDeactivated, pe.Message, err)
	case policy.ReasonRole:
		return newError(ErrRoleDenied, pe.Message, err)
	default:
		if pe.Code == policy.CodeNotFound {
			return newError(ErrNotFound, pe.Message, err)
		}
		return newError(ErrInvalidArgument, pe.Message, err)
	}
}

func mapPolicyDecisionError(dec policy.Decision) error {
	switch dec.Reason {
	case policy.ReasonSelfConfirm:
		return newError(ErrSelfConfirm, dec.Message, nil)
	case policy.ReasonSuperAdminOnly:
		return newError(ErrSuperAdminOnly, dec.Message, nil)
	case policy.ReasonReleaseManagerRequired:
		return newError(ErrReleaseManagerRequired, dec.Message, nil)
	case policy.ReasonOwnerOnly:
		return newError(ErrOwnerOnly, dec.Message, nil)
	case policy.ReasonMemberDeactivated:
		return newError(ErrMemberDeactivated, dec.Message, nil)
	default:
		return newError(ErrRoleDenied, dec.Message, nil)
	}
}

func cloneMap(in map[string]any) map[string]any {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
