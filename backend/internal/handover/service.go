package handover

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/members"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
)

// Compile-time check: *Service directly implements members.HandoverStarter (WP-181 hook).
var _ members.HandoverStarter = (*Service)(nil)

// Service manages handover checklists, owned-resource discovery across all 9 item categories,
// item resolution (reassign, close, waive), auto-completion, stream events, audit trails,
// open/overdue alerts (via internal/alerts), and automatic reconciliation.
type Service struct {
	store  *store.Store
	cfg    Config
	deps   Deps
	now    func() time.Time
	logger *slog.Logger

	postMu      sync.Mutex
	postPending map[string][]chan struct{}
	bgWG        sync.WaitGroup
}

// New constructs a handover.Service backed by st.
func New(st *store.Store, cfg Config, deps Deps) (*Service, error) {
	if st == nil {
		return nil, errors.New("handover: store is required")
	}
	if deps.Audit == nil {
		deps.Audit = nopAuditSink{}
	}
	if deps.Alerts == nil {
		deps.Alerts = nopAlertRaiser{}
	}
	logger := deps.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Service{
		store:       st,
		cfg:         cfg.withDefaults(),
		deps:        deps,
		now:         nowFn,
		logger:      logger,
		postPending: make(map[string][]chan struct{}),
	}, nil
}

// Flush waits for any post-commit alert tasks spawned by StartHandoverTx to finish.
func (s *Service) Flush(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		s.bgWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close waits for all in-flight post-commit tasks to drain.
func (s *Service) Close() error {
	s.bgWG.Wait()
	return nil
}

func (s *Service) waitPostCommit(ctx context.Context, handoverID string) {
	for {
		s.postMu.Lock()
		chans := append([]chan struct{}(nil), s.postPending[handoverID]...)
		s.postMu.Unlock()
		if len(chans) == 0 {
			return
		}
		for _, ch := range chans {
			select {
			case <-ch:
			case <-ctx.Done():
				return
			}
		}
	}
}

func (s *Service) schedulePostCommit(w *store.Writer, handoverID string, fn func()) {
	w.AfterCommit(func() {
		ch := make(chan struct{})
		s.postMu.Lock()
		s.postPending[handoverID] = append(s.postPending[handoverID], ch)
		s.bgWG.Add(1)
		s.postMu.Unlock()

		go func() {
			defer func() {
				close(ch)
				s.postMu.Lock()
				list := s.postPending[handoverID]
				for i, c := range list {
					if c == ch {
						list = append(list[:i], list[i+1:]...)
						break
					}
				}
				if len(list) == 0 {
					delete(s.postPending, handoverID)
				} else {
					s.postPending[handoverID] = list
				}
				s.postMu.Unlock()
				s.bgWG.Done()
			}()
			fn()
		}()
	})
}

// StartHandoverTx implements members.HandoverStarter so members.Service.DeactivateMember
// atomically creates/updates the handover and discovers all owned items inside the deactivation
// writer transaction (after the member is locked and role_grant rows are removed).
func (s *Service) StartHandoverTx(ctx context.Context, w *store.Writer, in members.HandoverStartInput) (string, error) {
	if w == nil {
		return "", errors.New("handover: writer is required")
	}
	reason := strings.TrimSpace(in.Reason)
	if reason == "" {
		reason = ReasonDeactivation
	}
	if !validReason(reason) {
		return "", newError(ErrInvalidArgument, fmt.Sprintf("invalid handover reason %q", reason), nil)
	}
	memberID := strings.TrimSpace(in.MemberID)
	if memberID == "" {
		return "", newError(ErrInvalidArgument, "member_id is required", nil)
	}
	startedBy := strings.TrimSpace(in.StartedBy)
	if startedBy == "" {
		startedBy = "system"
	}

	nowMs := s.now().UTC().UnixMilli()
	prof, err := loadMemberProfileSQL(ctx, w, memberID)
	if err != nil {
		return "", err
	}

	// Master Plan C7: automations owned by a deactivated member are paused until resolved.
	if reason == ReasonDeactivation {
		if _, err := w.ExecContext(ctx, `
			UPDATE automation
			SET state = 'paused', version = COALESCE(version, 0) + 1
			WHERE owner_id = ? AND LOWER(COALESCE(state, '')) IN ('active', 'enabled')`, memberID); err != nil {
			return "", fmt.Errorf("handover: pause automations for %s: %w", memberID, err)
		}
	}

	discovered, err := s.discoverItems(ctx, w, prof, discoveryOptions{
		MemberID:      memberID,
		Reason:        reason,
		StartedBy:     startedBy,
		NowMs:         nowMs,
		RevokedGrants: in.RevokedGrants,
	})
	if err != nil {
		return "", err
	}

	res, err := s.persistStartedHandoverTx(ctx, w, prof, reason, startedBy, nowMs, discovered)
	if err != nil {
		return "", err
	}

	// Post-commit non-blocking alert raise & non-tx audit fallback (must not call store.Tx on writer goroutine).
	hndSnap := res.handover
	auditEvs := res.auditEvents
	_, isTxAudit := s.deps.Audit.(TxAuditSink)
	shouldRaiseAlert := hndSnap.State == StateOpen && hndSnap.OpenItems > 0

	if shouldRaiseAlert || (!isTxAudit && len(auditEvs) > 0) {
		s.schedulePostCommit(w, hndSnap.ID, func() {
			bgCtx := context.Background()
			if !isTxAudit {
				for _, ev := range auditEvs {
					_ = s.deps.Audit.Record(bgCtx, ev)
				}
			}
			if shouldRaiseAlert {
				if aerr := s.raiseOpenAlert(bgCtx, hndSnap); aerr != nil {
					s.logger.Warn("handover: raise open alert after deactivation failed",
						"handover_id", hndSnap.ID, "err", aerr)
				}
			}
		})
	}

	return hndSnap.ID, nil
}

// StartHandover creates (or idempotently refreshes an open) handover checklist for in.MemberID,
// discovers owned resources, persists rows, emits `handover.started`, writes hash-chained audit
// rows, and raises the `info` alert via internal/alerts.
func (s *Service) StartHandover(ctx context.Context, in StartInput) (Handover, error) {
	memberID := strings.TrimSpace(in.MemberID)
	if memberID == "" {
		return Handover{}, newError(ErrInvalidArgument, "member_id is required", nil)
	}
	reason := strings.TrimSpace(in.Reason)
	if reason == "" {
		reason = ReasonManual
	}
	if !validReason(reason) {
		return Handover{}, newError(ErrInvalidArgument, fmt.Sprintf("invalid handover reason %q", reason), nil)
	}

	startedBy := strings.TrimSpace(in.ActorID)
	if !in.SkipAuthCheck {
		if err := s.requireResolveAuthority(ctx, startedBy); err != nil {
			return Handover{}, err
		}
		if isMobileOrH5Client(in.ClientKind) {
			return Handover{}, newError(ErrDesktopRequired, "starting a handover requires a desktop client", nil)
		}
	}
	if startedBy == "" {
		startedBy = "system"
	}

	var projectFilter map[string]bool
	if pid, ok := strings.CutPrefix(strings.TrimSpace(in.ScopeFilter), "project:"); ok && pid != "" {
		projectFilter = map[string]bool{pid: true}
	}

	nowMs := s.now().UTC().UnixMilli()
	var persistRes startPersistResult

	err := s.store.Tx(ctx, func(w *store.Writer) error {
		prof, err := loadMemberProfileSQL(ctx, w, memberID)
		if err != nil {
			return err
		}
		if reason == ReasonDeactivation {
			if _, err := w.ExecContext(ctx, `
				UPDATE automation
				SET state = 'paused', version = COALESCE(version, 0) + 1
				WHERE owner_id = ? AND LOWER(COALESCE(state, '')) IN ('active', 'enabled')`, memberID); err != nil {
				return fmt.Errorf("handover: pause automations for %s: %w", memberID, err)
			}
		}
		discovered, err := s.discoverItems(ctx, w, prof, discoveryOptions{
			MemberID:      memberID,
			Reason:        reason,
			StartedBy:     startedBy,
			NowMs:         nowMs,
			RevokedGrants: in.RevokedGrants,
			ProjectFilter: projectFilter,
		})
		if err != nil {
			return err
		}
		persistRes, err = s.persistStartedHandoverTx(ctx, w, prof, reason, startedBy, nowMs, discovered)
		return err
	})
	if err != nil {
		return Handover{}, err
	}

	s.emitPostTxStartSideEffects(ctx, persistRes)
	return persistRes.handover, nil
}

// OnRoleRevoked inspects resources owned by in.MemberID under the revoked role and scope.
// If revoking that role leaves owned resources behind (for example, revoking `release_manager`
// when they have a devinfo age recipient or pending release sign-off, or revoking `admin` while
// they hold future on-duty slots), a scoped handover (or append to an existing open handover) is
// started with reason `role_removed`. If no resources are affected, returns (nil, nil).
func (s *Service) OnRoleRevoked(ctx context.Context, in RoleRemovedInput) (*Handover, error) {
	memberID := strings.TrimSpace(in.MemberID)
	if memberID == "" {
		return nil, newError(ErrInvalidArgument, "member_id is required", nil)
	}
	startedBy := strings.TrimSpace(in.ActorID)
	if startedBy == "" {
		startedBy = "system"
	}

	opts := s.buildRoleRemovalDiscoveryOptions(ctx, in, startedBy)
	if opts == nil {
		return nil, nil
	}

	var persistRes startPersistResult
	var createdOrUpdated bool

	err := s.store.Tx(ctx, func(w *store.Writer) error {
		prof, err := loadMemberProfileSQL(ctx, w, memberID)
		if err != nil {
			return err
		}
		discovered, err := s.discoverItems(ctx, w, prof, *opts)
		if err != nil {
			return err
		}
		if len(discovered) == 0 {
			return nil
		}
		createdOrUpdated = true
		persistRes, err = s.persistStartedHandoverTx(ctx, w, prof, ReasonRoleRemoved, startedBy, opts.NowMs, discovered)
		return err
	})
	if err != nil {
		return nil, err
	}
	if !createdOrUpdated {
		return nil, nil
	}

	s.emitPostTxStartSideEffects(ctx, persistRes)
	h := persistRes.handover
	return &h, nil
}

// HandleCommittedEvent processes a committed `role.revoked` event from topic `hub` and triggers
// OnRoleRevoked when a role with owned resources was revoked outside member deactivation.
func (s *Service) HandleCommittedEvent(ctx context.Context, ce store.CommittedEvent) error {
	if ce.Topic != TopicHub || ce.Type != "role.revoked" {
		return nil
	}
	var ev v1.Event
	if err := proto.Unmarshal(ce.Payload, &ev); err != nil {
		return fmt.Errorf("handover: unmarshal role.revoked event: %w", err)
	}
	rp := ev.GetRoleRevoked()
	if rp == nil || rp.GetGrant() == nil {
		return nil
	}
	// Deactivation already invokes StartHandoverTx atomically inside members.Service.
	if strings.EqualFold(strings.TrimSpace(rp.GetGrant().GetReason()), "deactivated") {
		return nil
	}
	role, err := identity.RoleFromProto(rp.GetGrant().GetRole())
	if err != nil {
		return nil
	}
	_, err = s.OnRoleRevoked(ctx, RoleRemovedInput{
		ActorID:  rp.GetBy(),
		MemberID: rp.GetGrant().GetMemberId(),
		Role:     role,
		Scope:    rp.GetGrant().GetScope(),
		Reason:   rp.GetGrant().GetReason(),
	})
	return err
}

func (s *Service) buildRoleRemovalDiscoveryOptions(ctx context.Context, in RoleRemovedInput, startedBy string) *discoveryOptions {
	nowMs := s.now().UTC().UnixMilli()
	scope := strings.TrimSpace(in.Scope)
	revoked := []identity.RoleGrant{{
		MemberID: in.MemberID,
		Role:     in.Role,
		Scope:    scope,
		Reason:   in.Reason,
	}}

	allowed := make(map[string]bool)
	var projectFilter map[string]bool
	approvalOnlySign := false

	allowPerm := func(perm, sc string) bool {
		if s.deps.Policy == nil {
			return false
		}
		ok, err := s.deps.Policy.Allow(ctx, in.MemberID, perm, sc)
		return err == nil && ok
	}

	switch in.Role {
	case identity.RoleReleaseManager:
		if !allowPerm("release.sign_off", identity.ScopeAll) {
			allowed[KindDevinfoRecipient] = true
			allowed[KindSignoff] = true
			allowed[KindApproval] = true
			approvalOnlySign = true
		}
	case identity.RoleAdmin, identity.RoleSuperAdmin:
		if !allowPerm("handover.resolve", identity.ScopeAll) {
			allowed[KindOnDutySlot] = true
			allowed[KindProviderLogin] = true
			allowed[KindWallPairing] = true
			allowed[KindApproval] = true
		}
	case identity.RoleBuilder, identity.RoleDeveloper, identity.RoleLead:
		if pid, ok := strings.CutPrefix(scope, "project:"); ok && pid != "" {
			projectFilter = map[string]bool{pid: true}
			if !allowPerm("automation.manage", scope) {
				allowed[KindAutomation] = true
			}
			if !allowPerm("turn.build_mode", scope) {
				allowed[KindLock] = true
			}
			if in.Role == identity.RoleLead && !allowPerm("project.members", scope) {
				allowed[KindFeishuGroup] = true
				allowed[KindApproval] = true
			}
		} else if scope == identity.ScopeAll {
			if !allowPerm("automation.manage", identity.ScopeAll) {
				allowed[KindAutomation] = true
			}
		}
	case identity.RoleDeptLead:
		if deptID, ok := strings.CutPrefix(scope, "department:"); ok && deptID != "" && s.deps.Policy != nil {
			if actor, err := s.deps.Policy.LoadActor(ctx, in.MemberID); err == nil {
				for _, pid := range actor.DeptProjectIDs[deptID] {
					if projectFilter == nil {
						projectFilter = make(map[string]bool)
					}
					projectFilter[pid] = true
				}
			}
			if len(projectFilter) > 0 {
				allowed[KindAutomation] = true
				allowed[KindFeishuGroup] = true
				allowed[KindApproval] = true
			}
		}
	case identity.RoleExecutive:
		if !allowPerm("redline.approve", identity.ScopeAll) {
			allowed[KindApproval] = true
		}
	default:
		return nil
	}

	if len(allowed) == 0 {
		return nil
	}
	return &discoveryOptions{
		MemberID:         in.MemberID,
		Reason:           ReasonRoleRemoved,
		StartedBy:        startedBy,
		NowMs:            nowMs,
		RevokedGrants:    revoked,
		AllowedKinds:     allowed,
		ProjectFilter:    projectFilter,
		ApprovalOnlySign: approvalOnlySign,
	}
}

type startPersistResult struct {
	handover    Handover
	created     bool
	appended    int
	auditEvents []AuditEvent
}

// persistStartedHandoverTx creates a new handover or idempotently appends newly discovered items
// to an existing open handover for prof.ID, appending hub events and transactional audit rows.
func (s *Service) persistStartedHandoverTx(
	ctx context.Context,
	w *store.Writer,
	prof memberProfile,
	reason, startedBy string,
	nowMs int64,
	discovered []discoveredItem,
) (startPersistResult, error) {
	// Check for an existing open handover for this member (idempotency per WP-183).
	var existingID, existingReason string
	qerr := w.QueryRowContext(ctx, `
		SELECT id, reason
		FROM handover
		WHERE member_id = ? AND state = 'open'
		ORDER BY started_at DESC
		LIMIT 1`, prof.ID).Scan(&existingID, &existingReason)
	if qerr != nil && !errors.Is(qerr, sql.ErrNoRows) {
		return startPersistResult{}, fmt.Errorf("handover: check open handover for %s: %w", prof.ID, qerr)
	}

	var (
		handoverID string
		created    bool
		existing   = make(map[string]struct{})
	)

	if errors.Is(qerr, sql.ErrNoRows) {
		handoverID = "hnd_" + ulid.Make().String()
		created = true
		state := StateOpen
		var completedAt any
		if len(discovered) == 0 {
			state = StateCompleted
			completedAt = nowMs
		}
		if _, err := w.ExecContext(ctx, `
			INSERT INTO handover (id, member_id, reason, started_by, started_at, state, completed_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)`,
			handoverID, prof.ID, reason, startedBy, nowMs, state, completedAt); err != nil {
			return startPersistResult{}, fmt.Errorf("handover: insert handover %s: %w", handoverID, err)
		}
	} else {
		handoverID = existingID
		// If the member is now being deactivated while a role_removed/manual handover was open,
		// record deactivation as the superseding reason.
		if reason == ReasonDeactivation && existingReason != ReasonDeactivation {
			if _, err := w.ExecContext(ctx, `UPDATE handover SET reason = 'deactivation' WHERE id = ?`, handoverID); err != nil {
				return startPersistResult{}, fmt.Errorf("handover: update reason %s: %w", handoverID, err)
			}
		}
		// Load existing open (todo) items so we never duplicate them.
		rows, err := w.QueryContext(ctx, `
			SELECT kind, ref FROM handover_item WHERE handover_id = ? AND state = 'todo'`, handoverID)
		if err != nil {
			return startPersistResult{}, fmt.Errorf("handover: load existing open items for %s: %w", handoverID, err)
		}
		for rows.Next() {
			var k, r string
			if err := rows.Scan(&k, &r); err != nil {
				_ = rows.Close()
				return startPersistResult{}, err
			}
			existing[k+"|"+r] = struct{}{}
		}
		if err := rows.Close(); err != nil {
			return startPersistResult{}, err
		}
		if err := rows.Err(); err != nil {
			return startPersistResult{}, err
		}
	}

	appended := 0
	countsByKind := make(map[string]int)
	for _, d := range discovered {
		if _, dup := existing[d.Kind+"|"+d.Ref]; dup {
			continue
		}
		itemID := "hni_" + ulid.Make().String()
		if _, err := w.ExecContext(ctx, `
			INSERT INTO handover_item (id, handover_id, kind, ref, summary, suggested_to, state)
			VALUES (?, ?, ?, ?, ?, ?, 'todo')`,
			itemID, handoverID, d.Kind, d.Ref, d.Summary, nullStr(d.SuggestedTo)); err != nil {
			return startPersistResult{}, fmt.Errorf("handover: insert item %s (%s): %w", itemID, d.Kind, err)
		}
		existing[d.Kind+"|"+d.Ref] = struct{}{}
		countsByKind[d.Kind]++
		appended++
	}

	loaded, err := loadHandoverByIDSQL(ctx, w, handoverID)
	if err != nil {
		return startPersistResult{}, err
	}

	var auditEvs []AuditEvent
	if created || appended > 0 {
		if err := appendHandoverEventTx(ctx, w, EventHandoverStarted, loaded.ID, loaded.MemberID, nil, loaded.OpenItems, ""); err != nil {
			return startPersistResult{}, err
		}
		startAudit := AuditEvent{
			Actor:  startedBy,
			Action: AuditActionStarted,
			Target: loaded.ID,
			Details: map[string]any{
				"handover_id":   loaded.ID,
				"member_id":     loaded.MemberID,
				"reason":        loaded.Reason,
				"created":       created,
				"added_items":   appended,
				"open_items":    loaded.OpenItems,
				"items_by_kind": countsByKind,
			},
		}
		if err := s.recordAuditTx(ctx, w, startAudit); err != nil {
			return startPersistResult{}, err
		}
		auditEvs = append(auditEvs, startAudit)

		if created && loaded.State == StateCompleted {
			if err := appendHandoverEventTx(ctx, w, EventHandoverCompleted, loaded.ID, loaded.MemberID, nil, 0, ""); err != nil {
				return startPersistResult{}, err
			}
			compAudit := AuditEvent{
				Actor:  startedBy,
				Action: AuditActionCompleted,
				Target: loaded.ID,
				Details: map[string]any{
					"handover_id": loaded.ID,
					"member_id":   loaded.MemberID,
					"reason":      loaded.Reason,
					"total_items": 0,
				},
			}
			if err := s.recordAuditTx(ctx, w, compAudit); err != nil {
				return startPersistResult{}, err
			}
			auditEvs = append(auditEvs, compAudit)
		}
	}

	return startPersistResult{
		handover:    loaded,
		created:     created,
		appended:    appended,
		auditEvents: auditEvs,
	}, nil
}

func (s *Service) emitPostTxStartSideEffects(ctx context.Context, res startPersistResult) {
	if _, isTxAudit := s.deps.Audit.(TxAuditSink); !isTxAudit {
		for _, ev := range res.auditEvents {
			_ = s.deps.Audit.Record(ctx, ev)
		}
	}
	if res.handover.State == StateOpen && res.handover.OpenItems > 0 {
		if err := s.raiseOpenAlert(ctx, res.handover); err != nil {
			s.logger.Warn("handover: raise open alert failed", "handover_id", res.handover.ID, "err", err)
		}
	}
}

func (s *Service) raiseOpenAlert(ctx context.Context, h Handover) error {
	return s.deps.Alerts.Raise(ctx, AlertInput{
		Kind:       AlertKindOpen,
		Severity:   "info",
		Source:     AlertSource,
		SubjectRef: h.ID,
		TitleKey:   "alert.kind." + AlertKindOpen,
		DedupeKey:  OpenAlertDedupeKey(h.ID),
		Detail: map[string]any{
			"handover_id": h.ID,
			"member_id":   h.MemberID,
			"member_name": h.MemberName,
			"reason":      h.Reason,
			"started_by":  h.StartedBy,
			"open_items":  h.OpenItems,
		},
	})
}

// GetHandover loads a handover by HandoverID or MemberID (preferring the open handover).
// When Start is true and MemberID has no open handover, starts a manual handover (WP-183 step 2).
func (s *Service) GetHandover(ctx context.Context, in GetHandoverInput) (Handover, error) {
	if err := s.requireResolveAuthority(ctx, in.ActorID); err != nil {
		return Handover{}, err
	}
	handoverID := strings.TrimSpace(in.HandoverID)
	memberID := strings.TrimSpace(in.MemberID)
	if handoverID == "" && memberID == "" {
		return Handover{}, newError(ErrInvalidArgument, "handover_id or member_id is required", nil)
	}

	if handoverID != "" {
		s.waitPostCommit(ctx, handoverID)
		var loaded Handover
		err := s.store.Read(ctx, func(r *store.Reader) error {
			var lerr error
			loaded, lerr = loadHandoverByIDSQL(ctx, r, handoverID)
			return lerr
		})
		return loaded, err
	}

	// Lookup by member_id.
	var (
		openFound bool
		anyFound  bool
		loaded    Handover
	)
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var id, state string
		qerr := r.QueryRowContext(ctx, `
			SELECT id, state
			FROM handover
			WHERE member_id = ?
			ORDER BY CASE WHEN state = 'open' THEN 0 ELSE 1 END, started_at DESC
			LIMIT 1`, memberID).Scan(&id, &state)
		if errors.Is(qerr, sql.ErrNoRows) {
			return nil
		}
		if qerr != nil {
			return fmt.Errorf("handover: lookup member %s: %w", memberID, qerr)
		}
		anyFound = true
		openFound = state == StateOpen
		loaded, qerr = loadHandoverByIDSQL(ctx, r, id)
		return qerr
	})
	if err != nil {
		return Handover{}, err
	}

	if in.Start {
		if isMobileOrH5Client(in.ClientKind) {
			return Handover{}, newError(ErrDesktopRequired, "starting a handover requires a desktop client", nil)
		}
		// Starts a new manual handover if none is open, or idempotently refreshes the open one.
		started, serr := s.StartHandover(ctx, StartInput{
			ActorID:    in.ActorID,
			ClientKind: in.ClientKind,
			DeviceID:   in.DeviceID,
			MemberID:   memberID,
			Reason:     ReasonManual,
		})
		if serr != nil {
			return Handover{}, serr
		}
		return started, nil
	}

	if !anyFound {
		return Handover{}, newError(ErrNotFound, fmt.Sprintf("no handover found for member %q", memberID), nil)
	}
	if openFound {
		s.waitPostCommit(ctx, loaded.ID)
	}
	return loaded, nil
}

// ListHandovers returns handovers filtered by optional member ID and state (open/completed),
// ordered newest first with open handovers prioritized.
func (s *Service) ListHandovers(ctx context.Context, actorID string, filter ListHandoversFilter) ([]Handover, error) {
	if err := s.requireResolveAuthority(ctx, actorID); err != nil {
		return nil, err
	}
	state := strings.ToLower(strings.TrimSpace(filter.State))
	if state != "" && state != StateOpen && state != StateCompleted {
		return nil, newError(ErrInvalidArgument, fmt.Sprintf("invalid handover state filter %q", filter.State), nil)
	}
	limit := filter.Limit
	if limit <= 0 {
		limit = DefaultListLimit
	}
	if limit > MaxListLimit {
		limit = MaxListLimit
	}

	var out []Handover
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var (
			clauses []string
			args    []any
		)
		if mid := strings.TrimSpace(filter.MemberID); mid != "" {
			clauses = append(clauses, "member_id = ?")
			args = append(args, mid)
		}
		if state != "" {
			clauses = append(clauses, "state = ?")
			args = append(args, state)
		}
		q := `SELECT id FROM handover`
		if len(clauses) > 0 {
			q += " WHERE " + strings.Join(clauses, " AND ")
		}
		q += ` ORDER BY CASE WHEN state = 'open' THEN 0 ELSE 1 END, started_at DESC, id DESC LIMIT ?`
		args = append(args, limit)

		rows, err := r.QueryContext(ctx, q, args...)
		if err != nil {
			return fmt.Errorf("handover: list handovers: %w", err)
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
			h, err := loadHandoverByIDSQL(ctx, r, id)
			if err != nil {
				return err
			}
			out = append(out, h)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ResolveHandoverItem resolves one open handover item via `reassign`, `close`, or `waive`.
//
// Rules enforced (WP-183 steps 4–6, Master Plan 7.13 & C7, R31):
//   - Desktop-only admin mutation (`permission_denied/desktop_required` on mobile/H5).
//   - `reassign` & `close` require an active `admin` or `super_admin` (`handover.resolve`).
//   - `waive` strictly requires an active `super_admin` (`handover.waive` -> `permission_denied/super_admin_only`
//     for non-super-admins) AND a non-empty `note`.
//   - `reassign` validates target is `active`, differs from the leaving member, and holds the
//     required role in the item's scope via PolicyAuthorizer (`policy.Engine`), then performs the
//     concrete ownership transfer (SQLite updates atomically inside the same tx; external ports before commit).
//   - `close` executes the item's concrete close action (cancel approval, release lock, revoke wall/node,
//     disable automation, remove on-duty slot, start/link remove_release_manager checklist).
//   - Resolving the final open item transitions the handover to `completed`, emits `handover.completed`,
//     writes hash-chained audit rows, and clears open/overdue alerts in internal/alerts.
func (s *Service) ResolveHandoverItem(ctx context.Context, in ResolveItemInput) (ResolveItemResult, error) {
	itemID := strings.TrimSpace(in.ItemID)
	if itemID == "" {
		return ResolveItemResult{}, newError(ErrInvalidArgument, "item_id is required", nil)
	}
	action := strings.ToLower(strings.TrimSpace(in.Action))
	if !validAction(action) {
		return ResolveItemResult{}, newError(ErrInvalidArgument, fmt.Sprintf("invalid handover action %q", in.Action), nil)
	}
	toMemberID := strings.TrimSpace(in.ToMemberID)
	note := strings.TrimSpace(in.Note)

	// 1. Desktop-only gate & caller authorization (via PolicyAuthorizer — never reading role_grant directly).
	if strings.TrimSpace(in.ActorID) == "" {
		return ResolveItemResult{}, newError(ErrUnauthenticated, "actor_id is required", nil)
	}
	if isMobileOrH5Client(in.ClientKind) {
		err := newError(ErrDesktopRequired, "resolving handover items requires a desktop client", nil)
		s.auditRefusal(ctx, in.ActorID, itemID, action, err)
		return ResolveItemResult{}, err
	}
	if action == ActionWaive {
		if err := s.requireWaiveAuthority(ctx, in.ActorID); err != nil {
			s.auditRefusal(ctx, in.ActorID, itemID, action, err)
			return ResolveItemResult{}, err
		}
		if note == "" {
			err := newError(ErrInvalidArgument, "waiving a handover item requires a non-empty note", nil)
			s.auditRefusal(ctx, in.ActorID, itemID, action, err)
			return ResolveItemResult{}, err
		}
	} else {
		if err := s.requireResolveAuthority(ctx, in.ActorID); err != nil {
			s.auditRefusal(ctx, in.ActorID, itemID, action, err)
			return ResolveItemResult{}, err
		}
	}

	// 2. Load item and parent handover snapshot.
	var (
		item   Item
		parent Handover
	)
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var lerr error
		item, lerr = loadItemByIDSQL(ctx, r, itemID)
		if lerr != nil {
			return lerr
		}
		parent, lerr = loadHandoverByIDSQL(ctx, r, item.HandoverID)
		return lerr
	})
	if err != nil {
		return ResolveItemResult{}, err
	}
	if parent.State == StateCompleted {
		return ResolveItemResult{}, newError(ErrAlreadyResolved, fmt.Sprintf("handover %s is already completed", parent.ID), nil)
	}
	if item.State != ItemStateTodo {
		return ResolveItemResult{}, newError(ErrAlreadyResolved, fmt.Sprintf("handover item %s is already %s", item.ID, item.State), nil)
	}

	// Ensure any post-commit open alert from deactivation has settled before potentially completing/clearing.
	s.waitPostCommit(ctx, parent.ID)

	// 3. Validate action-specific preconditions & run external ports before committing SQLite state.
	var (
		newState      string
		resolvedTo    string
		effectiveNote = note
		extraAudit    = make(map[string]any)
		txMutation    func(ctx context.Context, w *store.Writer, nowMs int64) error
	)

	switch action {
	case ActionWaive:
		newState = ItemStateWaived
		extraAudit["waived"] = true

	case ActionReassign:
		if toMemberID == "" {
			err := newError(ErrInvalidArgument, "to_member_id is required for reassign", nil)
			s.auditRefusal(ctx, in.ActorID, itemID, action, err)
			return ResolveItemResult{}, err
		}
		if toMemberID == parent.MemberID {
			err := newError(ErrInvalidArgument, "cannot reassign item back to the member leaving", nil)
			s.auditRefusal(ctx, in.ActorID, itemID, action, err)
			return ResolveItemResult{}, err
		}
		if item.Kind == KindLock || item.Kind == KindDevinfoRecipient {
			err := newError(ErrInvalidArgument, fmt.Sprintf("handover item kind %q cannot be reassigned; use close or waive", item.Kind), nil)
			s.auditRefusal(ctx, in.ActorID, itemID, action, err)
			return ResolveItemResult{}, err
		}

		var targetProf memberProfile
		if err := s.store.Read(ctx, func(r *store.Reader) error {
			var lerr error
			targetProf, lerr = loadMemberProfileSQL(ctx, r, toMemberID)
			return lerr
		}); err != nil {
			if errors.Is(err, ErrNotFound) {
				err = newError(ErrInvalidArgument, fmt.Sprintf("target member %q does not exist", toMemberID), err)
			}
			s.auditRefusal(ctx, in.ActorID, itemID, action, err)
			return ResolveItemResult{}, err
		}
		if targetProf.Status == "deactivated" {
			err := newError(ErrMemberDeactivated, fmt.Sprintf("target member %q is deactivated", toMemberID), nil)
			s.auditRefusal(ctx, in.ActorID, itemID, action, err)
			return ResolveItemResult{}, err
		}
		if targetProf.Status != "active" {
			err := newError(ErrInvalidArgument, fmt.Sprintf("target member %q must be active (current status: %s)", toMemberID, targetProf.Status), nil)
			s.auditRefusal(ctx, in.ActorID, itemID, action, err)
			return ResolveItemResult{}, err
		}

		mut, autoMissing, rerr := s.prepareReassign(ctx, in.ActorID, parent, item, targetProf, note, extraAudit)
		if rerr != nil {
			s.auditRefusal(ctx, in.ActorID, itemID, action, rerr)
			return ResolveItemResult{}, rerr
		}
		if autoMissing {
			newState = ItemStateClosed
			effectiveNote = AutoCloseMissingNote
			extraAudit["auto_closed_missing"] = true
		} else {
			newState = ItemStateReassigned
			resolvedTo = toMemberID
			txMutation = mut
		}

	case ActionClose:
		newState = ItemStateClosed
		mut, cerr := s.prepareClose(ctx, in.ActorID, parent, item, note, extraAudit)
		if cerr != nil {
			s.auditRefusal(ctx, in.ActorID, itemID, action, cerr)
			return ResolveItemResult{}, cerr
		}
		txMutation = mut
	}

	// 4. Atomically persist SQLite mutation, update handover_item, complete handover if last item,
	//    append stream events, and append hash-chained audit rows.
	nowMs := s.now().UTC().UnixMilli()
	var (
		updatedItem   Item
		handoverState = StateOpen
		openRemaining int32
		completedNow  bool
		auditEvs      []AuditEvent
	)

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if txMutation != nil {
			if err := txMutation(ctx, w, nowMs); err != nil {
				return err
			}
		}

		res, err := w.ExecContext(ctx, `
			UPDATE handover_item
			SET state = ?, resolved_to = ?, resolved_by = ?, resolved_at = ?, note = ?
			WHERE id = ? AND state = 'todo'`,
			newState, nullStr(resolvedTo), in.ActorID, nowMs, nullStr(effectiveNote), item.ID)
		if err != nil {
			return fmt.Errorf("handover: resolve item %s: %w", item.ID, err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if affected == 0 {
			return newError(ErrAlreadyResolved, fmt.Sprintf("handover item %s is no longer open", item.ID), nil)
		}

		updatedItem, err = loadItemByIDSQL(ctx, w, item.ID)
		if err != nil {
			return err
		}

		if err := w.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM handover_item WHERE handover_id = ? AND state = 'todo'`,
			parent.ID).Scan(&openRemaining); err != nil {
			return fmt.Errorf("handover: count open items for %s: %w", parent.ID, err)
		}

		if err := appendHandoverEventTx(ctx, w, EventHandoverItemResolved, parent.ID, parent.MemberID, &updatedItem, openRemaining, in.IdempotencyKey); err != nil {
			return err
		}

		itemDetails := map[string]any{
			"handover_id": parent.ID,
			"member_id":   parent.MemberID,
			"item_id":     updatedItem.ID,
			"kind":        updatedItem.Kind,
			"ref":         updatedItem.Ref,
			"action":      action,
			"state":       updatedItem.State,
			"resolved_to": updatedItem.ResolvedTo,
			"note":        updatedItem.Note,
			"open_items":  openRemaining,
			"client_kind": string(in.ClientKind),
			"device_id":   in.DeviceID,
		}
		for k, v := range extraAudit {
			itemDetails[k] = v
		}
		itemAudit := AuditEvent{
			Actor:   in.ActorID,
			Action:  AuditActionItemResolved,
			Target:  updatedItem.ID,
			Details: itemDetails,
		}
		if err := s.recordAuditTx(ctx, w, itemAudit); err != nil {
			return err
		}
		auditEvs = append(auditEvs, itemAudit)

		if openRemaining == 0 {
			cres, err := w.ExecContext(ctx, `
				UPDATE handover
				SET state = 'completed', completed_at = ?
				WHERE id = ? AND state = 'open'`, nowMs, parent.ID)
			if err != nil {
				return fmt.Errorf("handover: complete handover %s: %w", parent.ID, err)
			}
			ca, err := cres.RowsAffected()
			if err != nil {
				return err
			}
			handoverState = StateCompleted
			if ca > 0 {
				completedNow = true
				counts, cerr := queryItemStateCountsSQL(ctx, w, parent.ID)
				if cerr != nil {
					return cerr
				}
				if err := appendHandoverEventTx(ctx, w, EventHandoverCompleted, parent.ID, parent.MemberID, &updatedItem, 0, in.IdempotencyKey); err != nil {
					return err
				}
				compAudit := AuditEvent{
					Actor:  in.ActorID,
					Action: AuditActionCompleted,
					Target: parent.ID,
					Details: map[string]any{
						"handover_id":  parent.ID,
						"member_id":    parent.MemberID,
						"reason":       parent.Reason,
						"completed_at": nowMs,
						"total_items":  counts.total,
						"reassigned":   counts.reassigned,
						"closed":       counts.closed,
						"waived":       counts.waived,
					},
				}
				if err := s.recordAuditTx(ctx, w, compAudit); err != nil {
					return err
				}
				auditEvs = append(auditEvs, compAudit)
			}
		}
		return nil
	})
	if err != nil {
		return ResolveItemResult{}, err
	}

	// 5. Post-commit non-tx audit fallback and alert clearing upon completion.
	if _, isTxAudit := s.deps.Audit.(TxAuditSink); !isTxAudit {
		for _, ev := range auditEvs {
			_ = s.deps.Audit.Record(ctx, ev)
		}
	}
	if completedNow {
		if err := s.deps.Alerts.Clear(ctx, OpenAlertDedupeKey(parent.ID)); err != nil {
			s.logger.Warn("handover: clear open alert failed", "handover_id", parent.ID, "err", err)
		}
		if err := s.deps.Alerts.Clear(ctx, OverdueAlertDedupeKey(parent.ID)); err != nil {
			s.logger.Warn("handover: clear overdue alert failed", "handover_id", parent.ID, "err", err)
		}
	}

	return ResolveItemResult{
		Item:          updatedItem,
		HandoverState: handoverState,
		OpenItems:     openRemaining,
		Completed:     completedNow,
	}, nil
}

// prepareReassign validates target member's role/scope via PolicyAuthorizer (`policy.Engine`),
// executes any external port reassignment, and returns the optional SQLite writer mutation to apply
// atomically with the handover_item update.
func (s *Service) prepareReassign(
	ctx context.Context,
	actorID string,
	parent Handover,
	item Item,
	target memberProfile,
	note string,
	extraAudit map[string]any,
) (txMut func(ctx context.Context, w *store.Writer, nowMs int64) error, missing bool, err error) {
	switch item.Kind {
	case KindAutomation:
		var (
			projectID string
			state     string
			found     bool
		)
		if rerr := s.store.Read(ctx, func(r *store.Reader) error {
			qerr := r.QueryRowContext(ctx,
				`SELECT COALESCE(project_id, ''), COALESCE(state, '') FROM automation WHERE id = ?`, item.Ref).
				Scan(&projectID, &state)
			if errors.Is(qerr, sql.ErrNoRows) {
				return nil
			}
			if qerr != nil {
				return qerr
			}
			found = true
			return nil
		}); rerr != nil {
			return nil, false, fmt.Errorf("handover: read automation %s: %w", item.Ref, rerr)
		}
		if !found || strings.EqualFold(state, "deleted") || strings.EqualFold(state, "archived") {
			return nil, true, nil
		}
		scope := identity.ScopeAll
		if projectID != "" {
			scope = "project:" + projectID
		}
		if err := s.requireTargetPermission(ctx, target.ID, "automation.manage", scope, "builder or higher"); err != nil {
			return nil, false, err
		}
		extraAudit["project_id"] = projectID
		return func(ctx context.Context, w *store.Writer, _ int64) error {
			_, err := w.ExecContext(ctx, `
				UPDATE automation
				SET owner_id = ?, version = COALESCE(version, 0) + 1
				WHERE id = ?`, target.ID, item.Ref)
			if err != nil {
				return fmt.Errorf("handover: reassign automation %s: %w", item.Ref, err)
			}
			return nil
		}, false, nil

	case KindApproval:
		return s.prepareApprovalReassign(ctx, actorID, item, target, note, extraAudit)

	case KindSignoff:
		if err := s.requireTargetReleaseManager(ctx, target.ID); err != nil {
			return nil, false, err
		}
		if s.deps.Approvals != nil {
			if aerr := s.deps.Approvals.ReassignApproval(ctx, item.Ref, target.ID, actorID, note); aerr != nil {
				return nil, false, fmt.Errorf("handover: reassign signoff %s: %w", item.Ref, aerr)
			}
		}
		return func(ctx context.Context, w *store.Writer, _ int64) error {
			_, _ = w.ExecContext(ctx, `
				UPDATE build_job
				SET initiator_id = ?
				WHERE (approval_ref_id = ? OR id = ?) AND LOWER(state) = 'held'`,
				target.ID, item.Ref, item.Ref)
			return nil
		}, false, nil

	case KindOnDutySlot:
		var (
			rosterID string
			slotKind string
			startsAt int64
			endsAt   int64
			found    bool
		)
		if rerr := s.store.Read(ctx, func(r *store.Reader) error {
			qerr := r.QueryRowContext(ctx, `
				SELECT roster_id, kind, starts_at, ends_at
				FROM on_duty_slot WHERE id = ?`, item.Ref).
				Scan(&rosterID, &slotKind, &startsAt, &endsAt)
			if errors.Is(qerr, sql.ErrNoRows) {
				return nil
			}
			if qerr != nil {
				return qerr
			}
			found = true
			return nil
		}); rerr != nil {
			return nil, false, fmt.Errorf("handover: read on_duty_slot %s: %w", item.Ref, rerr)
		}
		if !found {
			return nil, true, nil
		}
		if s.deps.Policy != nil {
			ok, perr := s.deps.Policy.OnDutyEligible(ctx, target.ID)
			if perr != nil {
				return nil, false, fmt.Errorf("handover: check on-duty eligibility for %s: %w", target.ID, perr)
			}
			if !ok {
				return nil, false, newError(ErrRoleDenied, fmt.Sprintf("target member %q is not eligible for on-duty slots (requires active admin or super_admin)", target.ID), nil)
			}
		}
		return func(ctx context.Context, w *store.Writer, _ int64) error {
			// Ensure target does not hold an overlapping opposite-kind slot in the same roster.
			var overlap int
			if err := w.QueryRowContext(ctx, `
				SELECT COUNT(*) FROM on_duty_slot
				WHERE roster_id = ? AND member_id = ? AND id <> ?
				  AND starts_at < ? AND ends_at > ?`,
				rosterID, target.ID, item.Ref, endsAt, startsAt).Scan(&overlap); err != nil {
				return fmt.Errorf("handover: check on_duty_slot overlap: %w", err)
			}
			if overlap > 0 {
				return newError(ErrInvalidArgument, fmt.Sprintf("target member %q already holds an overlapping on-duty slot", target.ID), nil)
			}
			_, err := w.ExecContext(ctx, `UPDATE on_duty_slot SET member_id = ? WHERE id = ?`, target.ID, item.Ref)
			if err != nil {
				return fmt.Errorf("handover: reassign on_duty_slot %s: %w", item.Ref, err)
			}
			return nil
		}, false, nil

	case KindProviderLogin:
		if err := s.requireTargetPermission(ctx, target.ID, "providers.manage", identity.ScopeAll, "admin or super_admin"); err != nil {
			return nil, false, err
		}
		var exists int
		if rerr := s.store.Read(ctx, func(r *store.Reader) error {
			return r.QueryRowContext(ctx, `SELECT COUNT(*) FROM provider_account WHERE id = ?`, item.Ref).Scan(&exists)
		}); rerr != nil {
			return nil, false, fmt.Errorf("handover: read provider_account %s: %w", item.Ref, rerr)
		}
		if exists == 0 && s.deps.ProviderLogin == nil {
			return nil, true, nil
		}
		if s.deps.ProviderLogin != nil {
			if perr := s.deps.ProviderLogin.StartReassignLogin(ctx, actorID, target.ID, item.Ref); perr != nil {
				return nil, false, fmt.Errorf("handover: start provider re-login for %s: %w", item.Ref, perr)
			}
		}
		return nil, false, nil

	case KindWallPairing:
		if err := s.requireTargetPermission(ctx, target.ID, "hub.operate", identity.ScopeAll, "admin or super_admin"); err != nil {
			return nil, false, err
		}
		var tokenHash sql.NullString
		var found bool
		if rerr := s.store.Read(ctx, func(r *store.Reader) error {
			qerr := r.QueryRowContext(ctx, `SELECT token_hash FROM wall_device WHERE id = ?`, item.Ref).Scan(&tokenHash)
			if errors.Is(qerr, sql.ErrNoRows) {
				return nil
			}
			if qerr != nil {
				return qerr
			}
			found = true
			return nil
		}); rerr != nil {
			return nil, false, fmt.Errorf("handover: read wall_device %s: %w", item.Ref, rerr)
		}
		if !found || !tokenHash.Valid || tokenHash.String == "" {
			return nil, true, nil
		}
		return func(ctx context.Context, w *store.Writer, _ int64) error {
			_, err := w.ExecContext(ctx, `UPDATE wall_device SET paired_by = ? WHERE id = ?`, target.ID, item.Ref)
			if err != nil {
				return fmt.Errorf("handover: reassign wall_device %s: %w", item.Ref, err)
			}
			return nil
		}, false, nil

	case KindFeishuGroup:
		var projectID string
		_ = s.store.Read(ctx, func(r *store.Reader) error {
			_ = r.QueryRowContext(ctx, `SELECT id FROM project WHERE feishu_group_id = ? LIMIT 1`, item.Ref).Scan(&projectID)
			return nil
		})
		scope := identity.ScopeAll
		perm := "handover.resolve"
		desc := "admin or super_admin"
		if projectID != "" {
			scope = "project:" + projectID
			perm = "project.members"
			desc = "project lead or admin"
		}
		if err := s.requireTargetPermission(ctx, target.ID, perm, scope, desc); err != nil {
			return nil, false, err
		}
		if s.deps.FeishuGroups != nil {
			if ferr := s.deps.FeishuGroups.AssignGroupOwner(ctx, item.Ref, target.ID, target.FeishuOpenID, actorID); ferr != nil {
				return nil, false, fmt.Errorf("handover: assign feishu group owner %s: %w", item.Ref, ferr)
			}
		}
		extraAudit["project_id"] = projectID
		return nil, false, nil

	case KindBuildNode:
		var state string
		var found bool
		if rerr := s.store.Read(ctx, func(r *store.Reader) error {
			qerr := r.QueryRowContext(ctx, `SELECT state FROM build_nodes WHERE id = ?`, item.Ref).Scan(&state)
			if errors.Is(qerr, sql.ErrNoRows) {
				return nil
			}
			if qerr != nil {
				return qerr
			}
			found = true
			return nil
		}); rerr != nil {
			return nil, false, fmt.Errorf("handover: read build_nodes %s: %w", item.Ref, rerr)
		}
		if !found || state == "revoked" {
			return nil, true, nil
		}
		return func(ctx context.Context, w *store.Writer, _ int64) error {
			_, err := w.ExecContext(ctx, `
				UPDATE build_nodes
				SET owner_member_id = ?, version_row = version_row + 1
				WHERE id = ? AND state <> 'revoked'`, target.ID, item.Ref)
			if err != nil {
				return fmt.Errorf("handover: reassign build_nodes %s: %w", item.Ref, err)
			}
			return nil
		}, false, nil

	default:
		return nil, false, newError(ErrInvalidArgument, fmt.Sprintf("unsupported handover item kind %q", item.Kind), nil)
	}
}

func (s *Service) prepareApprovalReassign(
	ctx context.Context,
	actorID string,
	item Item,
	target memberProfile,
	note string,
	extraAudit map[string]any,
) (func(ctx context.Context, w *store.Writer, nowMs int64) error, bool, error) {
	// Check two_person_request first.
	var (
		tpFound      bool
		tpAction     string
		tpState      string
		tpNeedsSuper int
		tpSecondID   sql.NullString
		arFound      bool
		arCategory   string
		arState      string
		arProjectID  string
	)
	if rerr := s.store.Read(ctx, func(r *store.Reader) error {
		qerr := r.QueryRowContext(ctx, `
			SELECT action, state, needs_super_admin, second_id
			FROM two_person_request WHERE id = ?`, item.Ref).
			Scan(&tpAction, &tpState, &tpNeedsSuper, &tpSecondID)
		if qerr == nil {
			tpFound = true
			return nil
		}
		if !errors.Is(qerr, sql.ErrNoRows) {
			return qerr
		}

		qerr = r.QueryRowContext(ctx, `
			SELECT COALESCE(a.category, ''), COALESCE(a.state, ''),
			       COALESCE(NULLIF(j.project_id, ''), NULLIF(th.project_id, ''), NULLIF(tth.project_id, ''), '')
			FROM approval_ref a
			LEFT JOIN message m ON m.id = a.origin_id
			LEFT JOIN thread th ON th.id = m.thread_id
			LEFT JOIN turn t ON t.id = a.origin_id
			LEFT JOIN thread tth ON tth.id = t.thread_id
			LEFT JOIN build_job j ON j.approval_ref_id = a.id OR j.id = a.origin_id
			WHERE a.id = ?
			LIMIT 1`, item.Ref).
			Scan(&arCategory, &arState, &arProjectID)
		if qerr == nil {
			arFound = true
			return nil
		}
		if !errors.Is(qerr, sql.ErrNoRows) {
			return qerr
		}
		return nil
	}); rerr != nil {
		return nil, false, fmt.Errorf("handover: inspect approval %s: %w", item.Ref, rerr)
	}

	if tpFound {
		if tpState != "pending" && tpState != "solo_delayed" {
			return nil, true, nil
		}
		if tpSecondID.Valid && tpSecondID.String == target.ID {
			return nil, false, newError(ErrInvalidArgument, "cannot reassign two-person request to its second approver", nil)
		}
		switch {
		case tpNeedsSuper != 0:
			if err := s.requireTargetPermission(ctx, target.ID, "handover.waive", identity.ScopeAll, "super_admin"); err != nil {
				return nil, false, err
			}
		case tpAction == "signing_maintenance":
			if err := s.requireTargetReleaseManager(ctx, target.ID); err != nil {
				return nil, false, err
			}
		default:
			if err := s.requireTargetPermission(ctx, target.ID, "handover.resolve", identity.ScopeAll, "admin or super_admin"); err != nil {
				return nil, false, err
			}
		}
		extraAudit["approval_source"] = "two_person_request"
		return func(ctx context.Context, w *store.Writer, _ int64) error {
			_, err := w.ExecContext(ctx, `
				UPDATE two_person_request
				SET initiator_id = ?
				WHERE id = ? AND state IN ('pending', 'solo_delayed')`, target.ID, item.Ref)
			if err != nil {
				return fmt.Errorf("handover: reassign two_person_request %s: %w", item.Ref, err)
			}
			return nil
		}, false, nil
	}

	if arFound {
		if !strings.EqualFold(arState, "pending") {
			return nil, true, nil
		}
		catLower := strings.ToLower(arCategory)
		switch {
		case strings.Contains(catLower, "red_line") || strings.Contains(catLower, "redline"):
			if err := s.requireTargetAnyPermission(ctx, target.ID, identity.ScopeAll, "executive or admin", "redline.approve", "handover.resolve"); err != nil {
				return nil, false, err
			}
		case arProjectID != "":
			if err := s.requireTargetAnyPermission(ctx, target.ID, "project:"+arProjectID, "project lead or admin", "project.approve", "handover.resolve"); err != nil {
				return nil, false, err
			}
		default:
			if err := s.requireTargetPermission(ctx, target.ID, "handover.resolve", identity.ScopeAll, "admin or super_admin"); err != nil {
				return nil, false, err
			}
		}
		if s.deps.Approvals != nil {
			if aerr := s.deps.Approvals.ReassignApproval(ctx, item.Ref, target.ID, actorID, note); aerr != nil {
				return nil, false, fmt.Errorf("handover: reassign approval %s: %w", item.Ref, aerr)
			}
		}
		extraAudit["approval_source"] = "approval_ref"
		return func(ctx context.Context, w *store.Writer, _ int64) error {
			_, _ = w.ExecContext(ctx, `
				UPDATE build_job
				SET initiator_id = ?
				WHERE approval_ref_id = ? AND LOWER(state) = 'held'`, target.ID, item.Ref)
			return nil
		}, false, nil
	}

	// External ApprovalPort item.
	if err := s.requireTargetPermission(ctx, target.ID, "handover.resolve", identity.ScopeAll, "admin or super_admin"); err != nil {
		return nil, false, err
	}
	if s.deps.Approvals != nil {
		if aerr := s.deps.Approvals.ReassignApproval(ctx, item.Ref, target.ID, actorID, note); aerr != nil {
			return nil, false, fmt.Errorf("handover: reassign approval %s: %w", item.Ref, aerr)
		}
	}
	return nil, false, nil
}

// prepareClose executes external port close actions and returns the optional SQLite writer mutation
// to run atomically when resolving an item with action `close`.
func (s *Service) prepareClose(
	ctx context.Context,
	actorID string,
	parent Handover,
	item Item,
	note string,
	extraAudit map[string]any,
) (func(ctx context.Context, w *store.Writer, nowMs int64) error, error) {
	cancelReason := note
	if cancelReason == "" {
		cancelReason = "closed via handover"
	}

	switch item.Kind {
	case KindAutomation:
		return func(ctx context.Context, w *store.Writer, _ int64) error {
			_, err := w.ExecContext(ctx, `
				UPDATE automation
				SET state = 'disabled', version = COALESCE(version, 0) + 1
				WHERE id = ?`, item.Ref)
			if err != nil {
				return fmt.Errorf("handover: disable automation %s: %w", item.Ref, err)
			}
			return nil
		}, nil

	case KindApproval, KindSignoff:
		// Check whether ref is a two_person_request and delegate to TwoPersonPort when wired.
		var isTwoPerson bool
		_ = s.store.Read(ctx, func(r *store.Reader) error {
			var n int
			if rerr := r.QueryRowContext(ctx, `SELECT COUNT(*) FROM two_person_request WHERE id = ?`, item.Ref).Scan(&n); rerr == nil && n > 0 {
				isTwoPerson = true
			}
			return nil
		})
		if isTwoPerson && s.deps.TwoPerson != nil {
			if cerr := s.deps.TwoPerson.CancelTwoPerson(ctx, item.Ref, actorID, cancelReason); cerr != nil {
				return nil, fmt.Errorf("handover: cancel two_person_request %s: %w", item.Ref, cerr)
			}
			return nil, nil
		}
		if !isTwoPerson && s.deps.Approvals != nil {
			if cerr := s.deps.Approvals.CancelApproval(ctx, item.Ref, actorID, cancelReason); cerr != nil {
				return nil, fmt.Errorf("handover: cancel approval %s: %w", item.Ref, cerr)
			}
		}
		return func(ctx context.Context, w *store.Writer, nowMs int64) error {
			if isTwoPerson {
				_, err := w.ExecContext(ctx, `
					UPDATE two_person_request
					SET state = 'cancelled', result = ?
					WHERE id = ? AND state IN ('pending', 'solo_delayed')`, cancelReason, item.Ref)
				if err != nil {
					return fmt.Errorf("handover: cancel two_person_request %s: %w", item.Ref, err)
				}
				return nil
			}
			if _, err := w.ExecContext(ctx, `
				UPDATE approval_ref
				SET state = 'cancelled'
				WHERE id = ? AND LOWER(COALESCE(state, '')) = 'pending'`, item.Ref); err != nil {
				return fmt.Errorf("handover: cancel approval_ref %s: %w", item.Ref, err)
			}
			if _, err := w.ExecContext(ctx, `
				UPDATE build_job
				SET state = 'Cancelled', end_reason = 'handover_cancelled', ended_at = ?
				WHERE (approval_ref_id = ? OR id = ?) AND LOWER(state) = 'held'`,
				nowMs, item.Ref, item.Ref); err != nil {
				return fmt.Errorf("handover: cancel held build_job for %s: %w", item.Ref, err)
			}
			return nil
		}, nil

	case KindOnDutySlot:
		return func(ctx context.Context, w *store.Writer, _ int64) error {
			_, err := w.ExecContext(ctx, `DELETE FROM on_duty_slot WHERE id = ?`, item.Ref)
			if err != nil {
				return fmt.Errorf("handover: delete on_duty_slot %s: %w", item.Ref, err)
			}
			return nil
		}, nil

	case KindProviderLogin:
		// Close means keep the provider account as is (Master Plan C7).
		extraAudit["provider_login_kept"] = true
		return nil, nil

	case KindWallPairing:
		if s.deps.Walls != nil {
			if werr := s.deps.Walls.RevokeWall(ctx, actorID, item.Ref, cancelReason); werr != nil {
				return nil, fmt.Errorf("handover: revoke wall %s: %w", item.Ref, werr)
			}
			return nil, nil
		}
		return func(ctx context.Context, w *store.Writer, _ int64) error {
			_, err := w.ExecContext(ctx, `UPDATE wall_device SET token_hash = NULL WHERE id = ?`, item.Ref)
			if err != nil {
				return fmt.Errorf("handover: revoke wall_device %s: %w", item.Ref, err)
			}
			return nil
		}, nil

	case KindLock:
		if s.deps.Locks != nil {
			if lerr := s.deps.Locks.ReleaseLock(ctx, actorID, item.Ref); lerr != nil {
				return nil, fmt.Errorf("handover: release lock %s: %w", item.Ref, lerr)
			}
			return nil, nil
		}
		return func(ctx context.Context, w *store.Writer, _ int64) error {
			_, err := w.ExecContext(ctx, `
				UPDATE lock
				SET holder_turn_id = NULL, holder_boot_id = NULL, holder_pid = NULL,
				    lease_expires_at = NULL, heartbeat_at = NULL
				WHERE resource = ?`, item.Ref)
			if err != nil {
				return fmt.Errorf("handover: release lock %s: %w", item.Ref, err)
			}
			return nil
		}, nil

	case KindDevinfoRecipient:
		if s.deps.Devinfo != nil {
			if s.cfg.RequireDevinfoWizardDone {
				done, derr := s.deps.Devinfo.IsRemovalCompleted(ctx, parent.MemberID, item.Ref)
				if derr != nil {
					return nil, fmt.Errorf("handover: check devinfo recipient removal %s: %w", item.Ref, derr)
				}
				if !done {
					return nil, newError(ErrChecklistIncomplete,
						fmt.Sprintf("devinfo recipient %q must be removed through the Remove a release manager checklist before closing", item.Ref), nil)
				}
			}
			runID, werr := s.deps.Devinfo.StartOrLinkRemovalWizard(ctx, actorID, parent.MemberID, item.Ref, cancelReason)
			if werr != nil {
				return nil, fmt.Errorf("handover: start/link remove_release_manager checklist for %s: %w", parent.MemberID, werr)
			}
			if runID != "" {
				extraAudit["checklist_run_id"] = runID
			}
		}
		return nil, nil

	case KindFeishuGroup:
		return nil, nil

	case KindBuildNode:
		if s.deps.BuildNodes != nil {
			if nerr := s.deps.BuildNodes.RevokeNode(ctx, actorID, item.Ref, cancelReason); nerr != nil {
				return nil, fmt.Errorf("handover: revoke build node %s: %w", item.Ref, nerr)
			}
			return nil, nil
		}
		return func(ctx context.Context, w *store.Writer, _ int64) error {
			_, err := w.ExecContext(ctx, `
				UPDATE build_nodes
				SET state = 'revoked', token_hash = NULL, version_row = version_row + 1
				WHERE id = ?`, item.Ref)
			if err != nil {
				return fmt.Errorf("handover: revoke build_nodes %s: %w", item.Ref, err)
			}
			return nil
		}, nil

	default:
		return nil, newError(ErrInvalidArgument, fmt.Sprintf("unsupported handover item kind %q", item.Kind), nil)
	}
}

// ReconcileAutoClosed inspects every open (`todo`) item of handoverID and automatically closes
// any item whose underlying resource already disappeared or finished externally (Master Plan 7.13
// & C7: deleted automation, ended approval, ended on-duty slot, newer provider login, revoked wall,
// released/expired lock, completed remove_release_manager checklist, changed Feishu owner, revoked node).
func (s *Service) ReconcileAutoClosed(ctx context.Context, handoverID string) (ReconcileResult, error) {
	handoverID = strings.TrimSpace(handoverID)
	if handoverID == "" {
		return ReconcileResult{}, newError(ErrInvalidArgument, "handover_id is required", nil)
	}
	s.waitPostCommit(ctx, handoverID)

	var (
		parent Handover
		prof   memberProfile
	)
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var lerr error
		parent, lerr = loadHandoverByIDSQL(ctx, r, handoverID)
		if lerr != nil {
			return lerr
		}
		prof, lerr = loadMemberProfileSQL(ctx, r, parent.MemberID)
		return lerr
	})
	if err != nil {
		return ReconcileResult{}, err
	}
	if parent.State == StateCompleted {
		return ReconcileResult{HandoverID: parent.ID}, nil
	}

	nowMs := s.now().UTC().UnixMilli()
	type autoCloseTarget struct {
		item Item
		note string
	}
	var toClose []autoCloseTarget
	for _, it := range parent.Items {
		if it.State != ItemStateTodo {
			continue
		}
		done, note, cerr := s.checkItemAutoDone(ctx, prof, it, nowMs)
		if cerr != nil {
			return ReconcileResult{}, cerr
		}
		if done {
			toClose = append(toClose, autoCloseTarget{item: it, note: note})
		}
	}
	if len(toClose) == 0 {
		return ReconcileResult{HandoverID: parent.ID}, nil
	}

	var (
		closedItems  []Item
		completedNow bool
		auditEvs     []AuditEvent
	)
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		for _, tc := range toClose {
			res, err := w.ExecContext(ctx, `
				UPDATE handover_item
				SET state = 'closed', resolved_by = 'system', resolved_at = ?, note = ?
				WHERE id = ? AND state = 'todo'`, nowMs, tc.note, tc.item.ID)
			if err != nil {
				return fmt.Errorf("handover: auto-close item %s: %w", tc.item.ID, err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if n == 0 {
				continue
			}
			updated, err := loadItemByIDSQL(ctx, w, tc.item.ID)
			if err != nil {
				return err
			}
			closedItems = append(closedItems, updated)
		}
		if len(closedItems) == 0 {
			return nil
		}

		var openRemaining int32
		if err := w.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM handover_item WHERE handover_id = ? AND state = 'todo'`,
			parent.ID).Scan(&openRemaining); err != nil {
			return err
		}

		for _, it := range closedItems {
			if err := appendHandoverEventTx(ctx, w, EventHandoverItemResolved, parent.ID, parent.MemberID, &it, openRemaining, ""); err != nil {
				return err
			}
			ev := AuditEvent{
				Actor:  "system",
				Action: AuditActionItemResolved,
				Target: it.ID,
				Details: map[string]any{
					"handover_id": parent.ID,
					"member_id":   parent.MemberID,
					"item_id":     it.ID,
					"kind":        it.Kind,
					"ref":         it.Ref,
					"action":      ActionClose,
					"state":       ItemStateClosed,
					"auto_closed": true,
					"note":        it.Note,
					"open_items":  openRemaining,
				},
			}
			if err := s.recordAuditTx(ctx, w, ev); err != nil {
				return err
			}
			auditEvs = append(auditEvs, ev)
		}

		if openRemaining == 0 {
			cres, err := w.ExecContext(ctx, `
				UPDATE handover SET state = 'completed', completed_at = ?
				WHERE id = ? AND state = 'open'`, nowMs, parent.ID)
			if err != nil {
				return err
			}
			if ca, err := cres.RowsAffected(); err == nil && ca > 0 {
				completedNow = true
				counts, cerr := queryItemStateCountsSQL(ctx, w, parent.ID)
				if cerr != nil {
					return cerr
				}
				last := closedItems[len(closedItems)-1]
				if err := appendHandoverEventTx(ctx, w, EventHandoverCompleted, parent.ID, parent.MemberID, &last, 0, ""); err != nil {
					return err
				}
				compAudit := AuditEvent{
					Actor:  "system",
					Action: AuditActionCompleted,
					Target: parent.ID,
					Details: map[string]any{
						"handover_id":  parent.ID,
						"member_id":    parent.MemberID,
						"reason":       parent.Reason,
						"completed_at": nowMs,
						"auto_closed":  true,
						"total_items":  counts.total,
						"reassigned":   counts.reassigned,
						"closed":       counts.closed,
						"waived":       counts.waived,
					},
				}
				if err := s.recordAuditTx(ctx, w, compAudit); err != nil {
					return err
				}
				auditEvs = append(auditEvs, compAudit)
			}
		}
		return nil
	})
	if err != nil {
		return ReconcileResult{}, err
	}

	if _, isTxAudit := s.deps.Audit.(TxAuditSink); !isTxAudit {
		for _, ev := range auditEvs {
			_ = s.deps.Audit.Record(ctx, ev)
		}
	}
	if completedNow {
		_ = s.deps.Alerts.Clear(ctx, OpenAlertDedupeKey(parent.ID))
		_ = s.deps.Alerts.Clear(ctx, OverdueAlertDedupeKey(parent.ID))
	}

	return ReconcileResult{
		HandoverID: parent.ID,
		AutoClosed: closedItems,
		Completed:  completedNow,
	}, nil
}

func (s *Service) checkItemAutoDone(ctx context.Context, prof memberProfile, it Item, nowMs int64) (bool, string, error) {
	switch it.Kind {
	case KindAutomation:
		var state string
		var ownerID string
		var found bool
		err := s.store.Read(ctx, func(r *store.Reader) error {
			qerr := r.QueryRowContext(ctx, `SELECT COALESCE(owner_id, ''), COALESCE(state, '') FROM automation WHERE id = ?`, it.Ref).Scan(&ownerID, &state)
			if errors.Is(qerr, sql.ErrNoRows) {
				return nil
			}
			if qerr != nil {
				return qerr
			}
			found = true
			return nil
		})
		if err != nil {
			return false, "", err
		}
		if !found || strings.EqualFold(state, "deleted") || strings.EqualFold(state, "archived") {
			return true, AutoCloseMissingNote, nil
		}
		if ownerID != "" && ownerID != prof.ID {
			return true, "Reassigned externally", nil
		}
		return false, "", nil

	case KindApproval, KindSignoff:
		if s.deps.Approvals != nil {
			if done, err := s.deps.Approvals.IsApprovalResolved(ctx, it.Ref); err == nil && done {
				return true, "Approval ended", nil
			}
		}
		var stillPending bool
		err := s.store.Read(ctx, func(r *store.Reader) error {
			var n int
			if err := r.QueryRowContext(ctx, `SELECT COUNT(*) FROM two_person_request WHERE id = ? AND state IN ('pending', 'solo_delayed')`, it.Ref).Scan(&n); err != nil {
				return err
			}
			if n > 0 {
				stillPending = true
				return nil
			}
			if err := r.QueryRowContext(ctx, `SELECT COUNT(*) FROM approval_ref WHERE id = ? AND LOWER(COALESCE(state, '')) = 'pending'`, it.Ref).Scan(&n); err != nil {
				return err
			}
			if n > 0 {
				stillPending = true
				return nil
			}
			if err := r.QueryRowContext(ctx, `SELECT COUNT(*) FROM build_job WHERE id = ? AND LOWER(state) = 'held'`, it.Ref).Scan(&n); err != nil {
				return err
			}
			stillPending = n > 0
			return nil
		})
		if err != nil {
			return false, "", err
		}
		if !stillPending {
			return true, "Approval ended", nil
		}
		return false, "", nil

	case KindOnDutySlot:
		var memberID string
		var endsAt int64
		var found bool
		err := s.store.Read(ctx, func(r *store.Reader) error {
			qerr := r.QueryRowContext(ctx, `SELECT member_id, ends_at FROM on_duty_slot WHERE id = ?`, it.Ref).Scan(&memberID, &endsAt)
			if errors.Is(qerr, sql.ErrNoRows) {
				return nil
			}
			if qerr != nil {
				return qerr
			}
			found = true
			return nil
		})
		if err != nil {
			return false, "", err
		}
		if !found {
			return true, AutoCloseMissingNote, nil
		}
		if endsAt <= nowMs {
			return true, "On-duty slot ended", nil
		}
		if memberID != prof.ID {
			return true, "On-duty slot reassigned externally", nil
		}
		return false, "", nil

	case KindProviderLogin:
		var latestActor string
		var accFound bool
		err := s.store.Read(ctx, func(r *store.Reader) error {
			var n int
			if err := r.QueryRowContext(ctx, `SELECT COUNT(*) FROM provider_account WHERE id = ?`, it.Ref).Scan(&n); err != nil {
				return err
			}
			accFound = n > 0
			if !accFound {
				return nil
			}
			_ = r.QueryRowContext(ctx, `
				SELECT actor FROM audit
				WHERE target = ? AND action IN ('provider.login', 'provider.login_completed')
				ORDER BY seq DESC LIMIT 1`, it.Ref).Scan(&latestActor)
			return nil
		})
		if err != nil {
			return false, "", err
		}
		if !accFound {
			return true, AutoCloseMissingNote, nil
		}
		if latestActor != "" && latestActor != prof.ID {
			return true, "Newer provider login completed by another member", nil
		}
		return false, "", nil

	case KindWallPairing:
		var pairedBy, tokenHash sql.NullString
		var found bool
		err := s.store.Read(ctx, func(r *store.Reader) error {
			qerr := r.QueryRowContext(ctx, `SELECT paired_by, token_hash FROM wall_device WHERE id = ?`, it.Ref).Scan(&pairedBy, &tokenHash)
			if errors.Is(qerr, sql.ErrNoRows) {
				return nil
			}
			if qerr != nil {
				return qerr
			}
			found = true
			return nil
		})
		if err != nil {
			return false, "", err
		}
		if !found || !tokenHash.Valid || tokenHash.String == "" {
			return true, "Wall pairing revoked", nil
		}
		if pairedBy.Valid && pairedBy.String != prof.ID {
			return true, "Wall pairing reassigned externally", nil
		}
		return false, "", nil

	case KindLock:
		if s.deps.Locks != nil {
			released, err := s.deps.Locks.IsLockReleased(ctx, it.Ref)
			if err != nil {
				return false, "", err
			}
			if released {
				return true, "Lock released or expired", nil
			}
			return false, "", nil
		}
		var holderTurn sql.NullString
		var leaseExpires sql.NullInt64
		var found bool
		err := s.store.Read(ctx, func(r *store.Reader) error {
			qerr := r.QueryRowContext(ctx, `SELECT holder_turn_id, lease_expires_at FROM lock WHERE resource = ?`, it.Ref).Scan(&holderTurn, &leaseExpires)
			if errors.Is(qerr, sql.ErrNoRows) {
				return nil
			}
			if qerr != nil {
				return qerr
			}
			found = true
			return nil
		})
		if err != nil {
			return false, "", err
		}
		if !found || !holderTurn.Valid || holderTurn.String == "" || (leaseExpires.Valid && leaseExpires.Int64 <= nowMs) {
			return true, "Lock released or expired", nil
		}
		return false, "", nil

	case KindDevinfoRecipient:
		if s.deps.Devinfo != nil {
			done, err := s.deps.Devinfo.IsRemovalCompleted(ctx, prof.ID, it.Ref)
			if err != nil {
				return false, "", err
			}
			if done {
				return true, "Remove a release manager checklist completed", nil
			}
		}
		return false, "", nil

	case KindFeishuGroup:
		if s.deps.FeishuGroups != nil {
			changed, err := s.deps.FeishuGroups.IsGroupOwnerChanged(ctx, it.Ref, prof.ID, prof.FeishuOpenID)
			if err != nil {
				return false, "", err
			}
			if changed {
				return true, "Feishu group owner changed", nil
			}
		}
		return false, "", nil

	case KindBuildNode:
		var state, ownerID string
		var found bool
		err := s.store.Read(ctx, func(r *store.Reader) error {
			qerr := r.QueryRowContext(ctx, `SELECT owner_member_id, state FROM build_nodes WHERE id = ?`, it.Ref).Scan(&ownerID, &state)
			if errors.Is(qerr, sql.ErrNoRows) {
				return nil
			}
			if qerr != nil {
				return qerr
			}
			found = true
			return nil
		})
		if err != nil {
			return false, "", err
		}
		if !found || state == "revoked" {
			return true, "Build node revoked", nil
		}
		if ownerID != prof.ID {
			return true, "Build node reassigned externally", nil
		}
		return false, "", nil
	}
	return false, "", nil
}

// SweepOverdueReminders inspects all open handovers with unresolved items older than
// Config.OverdueAfter (default 7 days) and raises a `warning` reminder alert (`handover_overdue`)
// routed through internal/alerts (WP-183 step 5 & Master Plan C7).
func (s *Service) SweepOverdueReminders(ctx context.Context) (ReminderSweepResult, error) {
	nowMs := s.now().UTC().UnixMilli()
	overdueMs := s.cfg.OverdueAfter.Milliseconds()
	cutoffMs := nowMs - overdueMs

	type overdueRow struct {
		handoverID string
		memberID   string
		memberName string
		startedBy  string
		startedAt  int64
		reason     string
		openItems  []string
	}
	var (
		checked int
		overdue []overdueRow
	)

	err := s.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `
			SELECT h.id, h.member_id, COALESCE(m.name, ''), h.started_by, h.started_at, h.reason
			FROM handover h
			LEFT JOIN member m ON m.id = h.member_id
			WHERE h.state = 'open'
			ORDER BY h.started_at ASC, h.id ASC`)
		if err != nil {
			return fmt.Errorf("handover: query open handovers for reminder sweep: %w", err)
		}
		var openList []overdueRow
		for rows.Next() {
			var row overdueRow
			if err := rows.Scan(&row.handoverID, &row.memberID, &row.memberName, &row.startedBy, &row.startedAt, &row.reason); err != nil {
				_ = rows.Close()
				return err
			}
			openList = append(openList, row)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}
		checked = len(openList)

		for _, row := range openList {
			if row.startedAt >= cutoffMs {
				continue
			}
			iRows, err := r.QueryContext(ctx, `
				SELECT id FROM handover_item
				WHERE handover_id = ? AND state = 'todo'
				ORDER BY id ASC`, row.handoverID)
			if err != nil {
				return err
			}
			for iRows.Next() {
				var iid string
				if err := iRows.Scan(&iid); err != nil {
					_ = iRows.Close()
					return err
				}
				row.openItems = append(row.openItems, iid)
			}
			if err := iRows.Close(); err != nil {
				return err
			}
			if err := iRows.Err(); err != nil {
				return err
			}
			if len(row.openItems) > 0 {
				overdue = append(overdue, row)
			}
		}
		return nil
	})
	if err != nil {
		return ReminderSweepResult{}, err
	}

	res := ReminderSweepResult{Checked: checked}
	for _, row := range overdue {
		openDays := int((nowMs - row.startedAt) / (24 * time.Hour).Milliseconds())
		if err := s.deps.Alerts.Raise(ctx, AlertInput{
			Kind:       AlertKindOverdue,
			Severity:   "warning",
			Source:     AlertSource,
			SubjectRef: row.handoverID,
			TitleKey:   "alert.kind." + AlertKindOverdue,
			DedupeKey:  OverdueAlertDedupeKey(row.handoverID),
			Detail: map[string]any{
				"handover_id":      row.handoverID,
				"member_id":        row.memberID,
				"member_name":      row.memberName,
				"started_by":       row.startedBy,
				"reason":           row.reason,
				"open_items":       len(row.openItems),
				"overdue_item_ids": strings.Join(row.openItems, ","),
				"open_days":        openDays,
			},
		}); err != nil {
			return res, fmt.Errorf("handover: raise overdue reminder for %s: %w", row.handoverID, err)
		}
		_ = s.deps.Audit.Record(ctx, AuditEvent{
			Actor:  "system",
			Action: AuditActionOverdueReminded,
			Target: row.handoverID,
			Details: map[string]any{
				"handover_id": row.handoverID,
				"member_id":   row.memberID,
				"started_by":  row.startedBy,
				"open_items":  len(row.openItems),
				"open_days":   openDays,
			},
		})
		res.OverdueRaised = append(res.OverdueRaised, row.handoverID)
	}
	return res, nil
}

// ---------- Authorization helpers (via PolicyAuthorizer — never reading role_grant directly) ----------

func (s *Service) requireResolveAuthority(ctx context.Context, actorID string) error {
	if strings.TrimSpace(actorID) == "" {
		return newError(ErrUnauthenticated, "actor_id is required", nil)
	}
	if s.deps.Policy == nil {
		return newError(ErrRoleDenied, "policy authorizer is not configured", nil)
	}
	actor, err := s.deps.Policy.LoadActor(ctx, actorID)
	if err != nil {
		if errors.Is(err, policy.ErrNotFound) {
			return newError(ErrUnauthenticated, fmt.Sprintf("caller %q not found", actorID), err)
		}
		return fmt.Errorf("handover: load caller %s: %w", actorID, err)
	}
	if actor.EffectiveStatus() != policy.MemberStatusActive {
		return newError(ErrMemberDeactivated, "caller account is not active", nil)
	}
	ok, err := s.deps.Policy.Allow(ctx, actorID, "handover.resolve", identity.ScopeAll)
	if err != nil {
		return fmt.Errorf("handover: check handover.resolve for %s: %w", actorID, err)
	}
	if !ok {
		return newError(ErrRoleDenied, "handover management requires admin or super_admin", nil)
	}
	return nil
}

func (s *Service) requireWaiveAuthority(ctx context.Context, actorID string) error {
	if strings.TrimSpace(actorID) == "" {
		return newError(ErrUnauthenticated, "actor_id is required", nil)
	}
	if s.deps.Policy == nil {
		return newError(ErrSuperAdminOnly, "policy authorizer is not configured", nil)
	}
	actor, err := s.deps.Policy.LoadActor(ctx, actorID)
	if err != nil {
		if errors.Is(err, policy.ErrNotFound) {
			return newError(ErrUnauthenticated, fmt.Sprintf("caller %q not found", actorID), err)
		}
		return fmt.Errorf("handover: load caller %s: %w", actorID, err)
	}
	if actor.EffectiveStatus() != policy.MemberStatusActive {
		return newError(ErrMemberDeactivated, "caller account is not active", nil)
	}
	ok, err := s.deps.Policy.Allow(ctx, actorID, "handover.waive", identity.ScopeAll)
	if err != nil {
		return fmt.Errorf("handover: check handover.waive for %s: %w", actorID, err)
	}
	if !ok {
		return newError(ErrSuperAdminOnly, "waiving a handover item requires super_admin", nil)
	}
	return nil
}

func (s *Service) requireTargetPermission(ctx context.Context, targetID, permission, scope, roleDesc string) error {
	if s.deps.Policy == nil {
		return newError(ErrRoleDenied, "policy authorizer is not configured", nil)
	}
	ok, err := s.deps.Policy.Allow(ctx, targetID, permission, scope)
	if err != nil {
		return fmt.Errorf("handover: evaluate %s at %s for target %s: %w", permission, scope, targetID, err)
	}
	if !ok {
		return newError(ErrRoleDenied, fmt.Sprintf("target member %q lacks required role (%s) for %s", targetID, roleDesc, scope), nil)
	}
	return nil
}

func (s *Service) requireTargetAnyPermission(ctx context.Context, targetID, scope, roleDesc string, perms ...string) error {
	if s.deps.Policy == nil {
		return newError(ErrRoleDenied, "policy authorizer is not configured", nil)
	}
	for _, perm := range perms {
		sc := scope
		if perm == "handover.resolve" || perm == "redline.approve" {
			sc = identity.ScopeAll
		}
		ok, err := s.deps.Policy.Allow(ctx, targetID, perm, sc)
		if err != nil {
			return fmt.Errorf("handover: evaluate %s at %s for target %s: %w", perm, sc, targetID, err)
		}
		if ok {
			return nil
		}
	}
	return newError(ErrRoleDenied, fmt.Sprintf("target member %q lacks required role (%s) for %s", targetID, roleDesc, scope), nil)
}

func (s *Service) requireTargetReleaseManager(ctx context.Context, targetID string) error {
	if s.deps.Policy == nil {
		return newError(ErrReleaseManagerRequired, "policy authorizer is not configured", nil)
	}
	ok, err := s.deps.Policy.Allow(ctx, targetID, "release.sign_off", identity.ScopeAll)
	if err != nil {
		return fmt.Errorf("handover: evaluate release.sign_off for target %s: %w", targetID, err)
	}
	if !ok {
		return newError(ErrReleaseManagerRequired, fmt.Sprintf("target member %q does not hold release_manager", targetID), nil)
	}
	return nil
}

// ---------- SQL loaders, events, and audit helpers ----------

func loadHandoverByIDSQL(ctx context.Context, q sqlQuerier, handoverID string) (Handover, error) {
	var (
		h      Handover
		compAt sql.NullInt64
	)
	err := q.QueryRowContext(ctx, `
		SELECT h.id, h.member_id, COALESCE(m.name, ''), h.reason, h.started_by, h.started_at, h.state, h.completed_at
		FROM handover h
		LEFT JOIN member m ON m.id = h.member_id
		WHERE h.id = ?`, handoverID).
		Scan(&h.ID, &h.MemberID, &h.MemberName, &h.Reason, &h.StartedBy, &h.StartedAt, &h.State, &compAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Handover{}, newError(ErrNotFound, fmt.Sprintf("handover %q not found", handoverID), err)
	}
	if err != nil {
		return Handover{}, fmt.Errorf("handover: load %s: %w", handoverID, err)
	}
	if compAt.Valid {
		v := compAt.Int64
		h.CompletedAt = &v
	}

	rows, err := q.QueryContext(ctx, `
		SELECT
			i.id, i.handover_id, i.kind, i.ref, i.summary,
			COALESCE(i.suggested_to, ''), COALESCE(ms.name, ''),
			i.state,
			COALESCE(i.resolved_to, ''), COALESCE(mr.name, ''),
			COALESCE(i.resolved_by, ''), i.resolved_at, COALESCE(i.note, '')
		FROM handover_item i
		LEFT JOIN member ms ON ms.id = i.suggested_to
		LEFT JOIN member mr ON mr.id = i.resolved_to
		WHERE i.handover_id = ?
		ORDER BY i.id ASC`, h.ID)
	if err != nil {
		return Handover{}, fmt.Errorf("handover: load items for %s: %w", h.ID, err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			it    Item
			resAt sql.NullInt64
		)
		if err := rows.Scan(
			&it.ID, &it.HandoverID, &it.Kind, &it.Ref, &it.Summary,
			&it.SuggestedTo, &it.SuggestedToName,
			&it.State,
			&it.ResolvedTo, &it.ResolvedToName,
			&it.ResolvedBy, &resAt, &it.Note,
		); err != nil {
			return Handover{}, fmt.Errorf("handover: scan item for %s: %w", h.ID, err)
		}
		if resAt.Valid {
			v := resAt.Int64
			it.ResolvedAt = &v
		}
		if it.State == ItemStateTodo {
			h.OpenItems++
		}
		h.Items = append(h.Items, it)
	}
	if err := rows.Err(); err != nil {
		return Handover{}, err
	}
	return h, nil
}

func loadItemByIDSQL(ctx context.Context, q sqlQuerier, itemID string) (Item, error) {
	var (
		it    Item
		resAt sql.NullInt64
	)
	err := q.QueryRowContext(ctx, `
		SELECT
			i.id, i.handover_id, i.kind, i.ref, i.summary,
			COALESCE(i.suggested_to, ''), COALESCE(ms.name, ''),
			i.state,
			COALESCE(i.resolved_to, ''), COALESCE(mr.name, ''),
			COALESCE(i.resolved_by, ''), i.resolved_at, COALESCE(i.note, '')
		FROM handover_item i
		LEFT JOIN member ms ON ms.id = i.suggested_to
		LEFT JOIN member mr ON mr.id = i.resolved_to
		WHERE i.id = ?`, itemID).
		Scan(
			&it.ID, &it.HandoverID, &it.Kind, &it.Ref, &it.Summary,
			&it.SuggestedTo, &it.SuggestedToName,
			&it.State,
			&it.ResolvedTo, &it.ResolvedToName,
			&it.ResolvedBy, &resAt, &it.Note,
		)
	if errors.Is(err, sql.ErrNoRows) {
		return Item{}, newError(ErrNotFound, fmt.Sprintf("handover item %q not found", itemID), err)
	}
	if err != nil {
		return Item{}, fmt.Errorf("handover: load item %s: %w", itemID, err)
	}
	if resAt.Valid {
		v := resAt.Int64
		it.ResolvedAt = &v
	}
	return it, nil
}

type itemStateCounts struct {
	total      int
	reassigned int
	closed     int
	waived     int
}

func queryItemStateCountsSQL(ctx context.Context, q sqlQuerier, handoverID string) (itemStateCounts, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT state, COUNT(*) FROM handover_item WHERE handover_id = ? GROUP BY state`, handoverID)
	if err != nil {
		return itemStateCounts{}, err
	}
	defer func() { _ = rows.Close() }()
	var c itemStateCounts
	for rows.Next() {
		var st string
		var n int
		if err := rows.Scan(&st, &n); err != nil {
			return itemStateCounts{}, err
		}
		c.total += n
		switch st {
		case ItemStateReassigned:
			c.reassigned = n
		case ItemStateClosed:
			c.closed = n
		case ItemStateWaived:
			c.waived = n
		}
	}
	return c, rows.Err()
}

func appendHandoverEventTx(
	ctx context.Context,
	w *store.Writer,
	eventType, handoverID, memberID string,
	item *Item,
	openItems int32,
	idemKey string,
) error {
	payload := &v1.HandoverPayload{
		HandoverId: handoverID,
		MemberId:   memberID,
		OpenItems:  openItems,
	}
	if item != nil {
		payload.Item = ItemToProto(*item)
	}
	raw, err := stream.EncodePayload(eventType, payload, idemKey)
	if err != nil {
		return fmt.Errorf("handover: encode %s event: %w", eventType, err)
	}
	if _, err := w.AppendEvent(ctx, TopicHub, eventType, raw); err != nil {
		return fmt.Errorf("handover: append %s event: %w", eventType, err)
	}
	return nil
}

func (s *Service) recordAuditTx(ctx context.Context, w *store.Writer, ev AuditEvent) error {
	if txSink, ok := s.deps.Audit.(TxAuditSink); ok {
		return txSink.RecordTx(ctx, w, ev)
	}
	return nil
}

func (s *Service) auditRefusal(ctx context.Context, actorID, itemID, action string, err error) {
	if strings.TrimSpace(actorID) == "" {
		return
	}
	reason := ReasonOf(err)
	if reason == "" {
		reason = "invalid_argument"
	}
	_ = s.deps.Audit.Record(ctx, AuditEvent{
		Actor:  actorID,
		Action: AuditActionItemRefused,
		Target: itemID,
		Details: map[string]any{
			"action": action,
			"reason": reason,
		},
	})
}

func nullStr(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return s
}
