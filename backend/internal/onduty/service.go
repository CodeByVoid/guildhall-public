package onduty

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
)

type sqlQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

type memberContact struct {
	ID       string
	Name     string
	Status   string
	OpenID   string
	Language string
}

// Service implements on-duty roster management, weekly 8-week slot materialisation,
// custom slot validation, current on-duty queries, and timezone-aware handoff watching.
type Service struct {
	store *store.Store
	cfg   Config
	deps  Deps
	now   func() time.Time

	mu          sync.Mutex
	initialized bool
	lastState   NowState
}

// New constructs an onduty.Service backed by st.
func New(st *store.Store, cfg Config, deps Deps) (*Service, error) {
	if st == nil {
		return nil, errors.New("onduty: store is required")
	}
	if deps.Audit == nil {
		deps.Audit = nopAuditSink{}
	}
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Service{
		store: st,
		cfg:   cfg.withDefaults(),
		deps:  deps,
		now:   nowFn,
	}, nil
}

// GetOnDutyRoster returns the requested roster (or the active default roster when rosterID is empty)
// together with its slots over the next 8 weeks and any primary coverage gap warnings.
// Requires admin or super_admin.
func (s *Service) GetOnDutyRoster(ctx context.Context, actorID, rosterID string) (GetRosterResult, error) {
	if err := s.requireAdminActor(ctx, actorID); err != nil {
		return GetRosterResult{}, err
	}

	now := s.now().UTC()
	nowMs := now.UnixMilli()
	horizonMs := now.AddDate(0, 0, 7*s.cfg.MaterializeWeeks).UnixMilli()
	gapEndMs := now.AddDate(0, 0, s.cfg.GapWarningDays).UnixMilli()

	var res GetRosterResult
	err := s.store.Read(ctx, func(r *store.Reader) error {
		roster, found, err := loadRosterSQL(ctx, r, strings.TrimSpace(rosterID))
		if err != nil {
			return err
		}
		if !found {
			return nil
		}
		slots, err := loadSlotsWindowSQL(ctx, r, roster.ID, nowMs, horizonMs)
		if err != nil {
			return err
		}
		res.Roster = &roster
		res.Slots = slots
		res.GapWarnings = detectPrimaryGaps(slots, nowMs, gapEndMs)
		return nil
	})
	if err != nil {
		return GetRosterResult{}, err
	}
	return res, nil
}

// SaveOnDutyRoster validates and saves the on-duty roster and its materialized or custom slots.
//
// Rules enforced (WP-182 step 3, R32, Master Plan C24):
//   - Only active admin or super_admin may edit rosters (desktop-only on RPC).
//   - Every slot member must exist and be `active` (any active member may be on duty).
//   - Overlapping primary slots, overlapping backup slots, and same member holding overlapping
//     primary & backup slots are refused.
//   - Gaps in coverage are allowed and returned as explicit GapWarnings.
//   - Weekly rosters materialize slots 8 weeks ahead in the roster timezone at handoff_time.
//   - Optimistic concurrency: expected_version mismatch returns aborted/version_conflict.
//   - Audits `onduty.roster_saved` (old & new) and emits `onduty.changed` on topic `hub`.
func (s *Service) SaveOnDutyRoster(ctx context.Context, in SaveRosterInput) (SaveRosterResult, error) {
	if err := s.requireAdminActor(ctx, in.ActorID); err != nil {
		return SaveRosterResult{}, err
	}
	if isMobileOrH5Client(identity.ClientKind(in.ClientKind)) {
		return SaveRosterResult{}, newError(ErrDesktopRequired, "editing the on-duty roster requires desktop", nil)
	}

	name := strings.TrimSpace(in.Roster.Name)
	if name == "" {
		return SaveRosterResult{}, fieldError("roster.name", "required", "roster name is required")
	}
	if len(name) > 128 {
		return SaveRosterResult{}, fieldError("roster.name", "too_long", "roster name must be at most 128 characters")
	}

	_, normTZ, err := resolveLocation(in.Roster.Timezone, s.cfg.HubLocation)
	if err != nil {
		return SaveRosterResult{}, err
	}
	_, _, normHandoff, err := parseHandoffTime(in.Roster.HandoffTime)
	if err != nil {
		return SaveRosterResult{}, err
	}

	rotation := strings.ToLower(strings.TrimSpace(in.Roster.Rotation))
	if rotation == "" {
		rotation = RotationWeekly
	}
	if rotation != RotationWeekly && rotation != RotationCustom {
		return SaveRosterResult{}, fieldError("roster.rotation", "invalid_rotation", fmt.Sprintf("unsupported rotation %q", rotation))
	}

	now := s.now().UTC()
	nowMs := now.UnixMilli()

	// Collect all referenced member IDs so we validate existence and active status upfront.
	memberIDs := make(map[string]struct{})
	var (
		weeklyCfg     WeeklyConfig
		preparedSlots []Slot
		normStartDate string
	)

	rosterID := strings.TrimSpace(in.Roster.ID)
	isNew := rosterID == ""
	if isNew {
		rosterID = "odr_" + ulid.Make().String()
	}

	switch rotation {
	case RotationWeekly:
		prim := trimIDList(in.Roster.WeeklyPrimaryMemberIDs)
		back := trimIDList(in.Roster.WeeklyBackupMemberIDs)
		if len(prim) == 0 {
			return SaveRosterResult{}, fieldError("roster.weekly_primary_member_ids", "empty_primary_list", "weekly rotation requires at least one primary member")
		}
		for _, id := range prim {
			memberIDs[id] = struct{}{}
		}
		for _, id := range back {
			memberIDs[id] = struct{}{}
		}
		weeklyCfg = WeeklyConfig{
			StartDate: strings.TrimSpace(in.Roster.WeeklyStartDate),
			Primary:   prim,
			Backup:    back,
		}
		preparedSlots, normStartDate, err = materializeWeeklySlots(
			rosterID,
			weeklyCfg,
			normHandoff,
			normTZ,
			s.cfg.HubLocation,
			now,
			s.cfg.MaterializeWeeks,
		)
		if err != nil {
			return SaveRosterResult{}, err
		}
		weeklyCfg.StartDate = normStartDate
	case RotationCustom:
		preparedSlots = make([]Slot, 0, len(in.Slots))
		for _, sl := range in.Slots {
			id := strings.TrimSpace(sl.ID)
			if id == "" {
				id = "ods_" + ulid.Make().String()
			}
			mid := strings.TrimSpace(sl.MemberID)
			if mid != "" {
				memberIDs[mid] = struct{}{}
			}
			preparedSlots = append(preparedSlots, Slot{
				ID:       id,
				RosterID: rosterID,
				MemberID: mid,
				Kind:     strings.ToLower(strings.TrimSpace(sl.Kind)),
				StartsAt: sl.StartsAt,
				EndsAt:   sl.EndsAt,
			})
		}
		if err := validateSlots(preparedSlots); err != nil {
			return SaveRosterResult{}, err
		}
	}

	var (
		savedRoster      Roster
		savedSlots       []Slot
		beforeRoster     *Roster
		nowStateAfter    NowState
		nowStateBefore   NowState
		affectedContacts []memberContact
		rosterJSON       []byte
	)

	if rotation == RotationWeekly {
		rosterJSON, err = json.Marshal(weeklyCfg)
		if err != nil {
			return SaveRosterResult{}, fmt.Errorf("onduty: marshal rotation_json: %w", err)
		}
	} else {
		rosterJSON = []byte("{}")
	}

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		// Validate every referenced member exists and is active inside the writer transaction
		// so a concurrent deactivation cannot race with roster save.
		contacts, err := loadMemberContactsSQL(ctx, w, memberIDs)
		if err != nil {
			return err
		}
		for id := range memberIDs {
			mc, ok := contacts[id]
			if !ok {
				return fieldError("slots", "member_not_found", fmt.Sprintf("member %q does not exist", id))
			}
			if mc.Status != "active" {
				return fieldError("slots", "member_not_active", fmt.Sprintf("member %q is %s (must be active)", id, mc.Status))
			}
		}

		// Capture prior on-duty state before applying changes.
		nowStateBefore, err = computeNowStateSQL(ctx, w, nowMs)
		if err != nil {
			return err
		}

		// Check existing roster row for optimistic concurrency and single-roster update support.
		var existing Roster
		var hasExisting bool
		if !isNew {
			existing, hasExisting, err = loadRosterSQL(ctx, w, rosterID)
			if err != nil {
				return err
			}
		} else if in.ExpectedVersion > 0 {
			// Caller omitted ID when updating the existing single hub roster.
			existing, hasExisting, err = loadRosterSQL(ctx, w, "")
			if err != nil {
				return err
			}
			if hasExisting {
				rosterID = existing.ID
				isNew = false
				for i := range preparedSlots {
					preparedSlots[i].RosterID = rosterID
				}
			}
		}

		var nextVersion int64 = 1
		if hasExisting {
			cp := existing
			beforeRoster = &cp
			if in.ExpectedVersion > 0 && in.ExpectedVersion != existing.Version {
				return versionConflictError(existing)
			}
			nextVersion = existing.Version + 1
		} else if !isNew && in.ExpectedVersion > 0 {
			return newError(ErrNotFound, fmt.Sprintf("on-duty roster %q not found", rosterID), nil)
		}

		enabledInt := 0
		if in.Roster.Enabled {
			enabledInt = 1
		}

		if hasExisting {
			if _, err := w.ExecContext(ctx, `
				UPDATE on_duty_roster
				SET name = ?, timezone = ?, rotation = ?, handoff_time = ?, rotation_json = ?,
				    enabled = ?, version = ?, updated_by = ?, updated_at = ?
				WHERE id = ?`,
				name, normTZ, rotation, normHandoff, string(rosterJSON),
				enabledInt, nextVersion, in.ActorID, nowMs, rosterID); err != nil {
				return fmt.Errorf("onduty: update roster: %w", err)
			}
		} else {
			if _, err := w.ExecContext(ctx, `
				INSERT INTO on_duty_roster (
					id, name, timezone, rotation, handoff_time, rotation_json,
					enabled, version, updated_by, updated_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				rosterID, name, normTZ, rotation, normHandoff, string(rosterJSON),
				enabledInt, nextVersion, in.ActorID, nowMs); err != nil {
				return fmt.Errorf("onduty: insert roster: %w", err)
			}
		}

		// Replace active and future slots (ends_at > nowMs) while preserving ended historical slots.
		if _, err := w.ExecContext(ctx, `DELETE FROM on_duty_slot WHERE roster_id = ? AND ends_at > ?`, rosterID, nowMs); err != nil {
			return fmt.Errorf("onduty: clear future slots: %w", err)
		}

		savedSlots = make([]Slot, 0, len(preparedSlots))
		for _, sl := range preparedSlots {
			// Skip already-ended historical slots if a caller passed past custom slots.
			if sl.EndsAt <= nowMs {
				continue
			}
			if _, err := w.ExecContext(ctx, `
				INSERT INTO on_duty_slot (id, roster_id, member_id, kind, starts_at, ends_at)
				VALUES (?, ?, ?, ?, ?, ?)`,
				sl.ID, rosterID, sl.MemberID, sl.Kind, sl.StartsAt, sl.EndsAt); err != nil {
				return fmt.Errorf("onduty: insert slot %s: %w", sl.ID, err)
			}
			sl.MemberName = contacts[sl.MemberID].Name
			savedSlots = append(savedSlots, sl)
		}

		updatedAt := nowMs
		savedRoster = Roster{
			ID:                     rosterID,
			Name:                   name,
			Timezone:               normTZ,
			Rotation:               rotation,
			HandoffTime:            normHandoff,
			Enabled:                in.Roster.Enabled,
			Version:                nextVersion,
			WeeklyStartDate:        weeklyCfg.StartDate,
			WeeklyPrimaryMemberIDs: append([]string(nil), weeklyCfg.Primary...),
			WeeklyBackupMemberIDs:  append([]string(nil), weeklyCfg.Backup...),
			UpdatedBy:              in.ActorID,
			UpdatedAt:              &updatedAt,
		}

		nowStateAfter, err = computeNowStateSQL(ctx, w, nowMs)
		if err != nil {
			return err
		}

		// Emit onduty.changed on topic "hub" atomically with the save.
		if err := appendOnDutyChangedEventTx(ctx, w, savedRoster.ID, nowStateAfter, in.IdempotencyKey); err != nil {
			return err
		}

		// Record audit entry `onduty.roster_saved` (with old and new state).
		auditEv := AuditEvent{
			Actor:  in.ActorID,
			Action: AuditActionRosterSaved,
			Target: savedRoster.ID,
			Details: map[string]any{
				"old":         rosterAuditSummary(beforeRoster),
				"new":         rosterAuditSummary(&savedRoster),
				"slot_count":  len(savedSlots),
				"client_kind": in.ClientKind,
				"device_id":   in.DeviceID,
			},
		}
		if err := s.recordAuditTx(ctx, w, auditEv); err != nil {
			return err
		}

		// Plan optional outbox Feishu DM notices inside the same transaction.
		affectedContacts = make([]memberContact, 0, len(contacts))
		for _, mc := range contacts {
			affectedContacts = append(affectedContacts, mc)
		}
		slices.SortFunc(affectedContacts, func(a, b memberContact) int {
			return strings.Compare(a.ID, b.ID)
		})
		if s.deps.Outbox != nil {
			for _, mc := range affectedContacts {
				if mc.OpenID == "" {
					continue
				}
				summary := formatMemberSlotsSummary(savedSlots, mc.ID)
				if summary == "" {
					continue
				}
				idem := fmt.Sprintf("onduty:saved:%s:v%d:%s", savedRoster.ID, savedRoster.Version, mc.ID)
				if err := s.deps.Outbox.PlanOnDutyCard(ctx, w, savedRoster.ID, in.ActorID, mc.OpenID, feishu.NormalizeLocale(mc.Language), feishu.OnDutyCardData{
					NoticeType: "changed",
					NextSlots:  summary,
				}, idem); err != nil {
					return fmt.Errorf("onduty: plan roster changed card: %w", err)
				}
			}
		}

		return nil
	})
	if err != nil {
		return SaveRosterResult{}, err
	}

	// If audit sink did not support transactional RecordTx, record outside the tx.
	if _, ok := s.deps.Audit.(TxAuditSink); !ok {
		_ = s.deps.Audit.Record(ctx, AuditEvent{
			Actor:  in.ActorID,
			Action: AuditActionRosterSaved,
			Target: savedRoster.ID,
			Details: map[string]any{
				"old":         rosterAuditSummary(beforeRoster),
				"new":         rosterAuditSummary(&savedRoster),
				"slot_count":  len(savedSlots),
				"client_kind": in.ClientKind,
				"device_id":   in.DeviceID,
			},
		})
	}

	// Best-effort direct Feishu DM notifications when Outbox is not wired.
	if s.deps.Outbox == nil && s.deps.Cards != nil {
		for _, mc := range affectedContacts {
			if mc.OpenID == "" {
				continue
			}
			summary := formatMemberSlotsSummary(savedSlots, mc.ID)
			if summary == "" {
				continue
			}
			idem := fmt.Sprintf("onduty:saved:%s:v%d:%s", savedRoster.ID, savedRoster.Version, mc.ID)
			_ = s.deps.Cards.SendOnDutyCard(ctx, mc.OpenID, feishu.NormalizeLocale(mc.Language), feishu.OnDutyCardData{
				NoticeType: "changed",
				NextSlots:  summary,
			}, idem)
		}
	}

	s.mu.Lock()
	s.initialized = true
	s.lastState = nowStateAfter
	s.mu.Unlock()

	if s.deps.OnChange != nil {
		s.deps.OnChange(ctx)
	}

	gapEndMs := now.AddDate(0, 0, s.cfg.GapWarningDays).UnixMilli()
	return SaveRosterResult{
		Roster:      savedRoster,
		Slots:       savedSlots,
		GapWarnings: detectPrimaryGaps(savedSlots, nowMs, gapEndMs),
		ChangedNow:  !sameNowState(nowStateBefore, nowStateAfter),
	}, nil
}

// GetOnDutyNow returns the current primary and backup on-duty holders, roster state
// (`ok`, `none`, or `gap`), and next handoff timestamp. Safe for internal callers (alerts, hubstatus).
func (s *Service) GetOnDutyNow(ctx context.Context) (NowState, error) {
	nowMs := s.now().UTC().UnixMilli()
	var out NowState
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var err error
		out, err = computeNowStateSQL(ctx, r, nowMs)
		return err
	})
	if err != nil {
		return NowState{}, err
	}
	return out, nil
}

// GetOnDutyNowForMember verifies that actorID is an active member, checks whether they are an admin,
// and returns the current on-duty state (used by AdminService.GetOnDutyNow).
func (s *Service) GetOnDutyNowForMember(ctx context.Context, actorID string) (NowState, bool, error) {
	if strings.TrimSpace(actorID) == "" {
		return NowState{}, false, newError(ErrUnauthenticated, "actor_id is required", nil)
	}
	var status string
	err := s.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `SELECT status FROM member WHERE id = ?`, actorID).Scan(&status)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return NowState{}, false, newError(ErrUnauthenticated, fmt.Sprintf("member %q not found", actorID), err)
	}
	if err != nil {
		return NowState{}, false, fmt.Errorf("onduty: read caller %s: %w", actorID, err)
	}
	if status != "active" {
		return NowState{}, false, newError(ErrMemberDeactivated, "caller account is not active", nil)
	}

	isAdmin := false
	if s.deps.Roles != nil {
		var rerr error
		isAdmin, rerr = s.deps.Roles.IsAdmin(ctx, actorID)
		if rerr != nil {
			return NowState{}, false, fmt.Errorf("onduty: check admin role for %s: %w", actorID, rerr)
		}
	}
	nowState, err := s.GetOnDutyNow(ctx)
	if err != nil {
		return NowState{}, false, err
	}
	return nowState, isAdmin, nil
}

// Materialize extends weekly roster slots up to 8 weeks ahead of now (idempotent daily 00:10 job).
// Returns the number of newly inserted slots.
func (s *Service) Materialize(ctx context.Context) (int, error) {
	now := s.now().UTC()
	nowMs := now.UnixMilli()
	inserted := 0

	err := s.store.Tx(ctx, func(w *store.Writer) error {
		rows, err := w.QueryContext(ctx, `
			SELECT id, name, timezone, rotation, handoff_time, rotation_json, enabled, version, COALESCE(updated_by, ''), updated_at
			FROM on_duty_roster
			WHERE enabled = 1 AND rotation = 'weekly'
			ORDER BY id ASC`)
		if err != nil {
			return fmt.Errorf("onduty: list weekly rosters: %w", err)
		}
		var rosters []Roster
		for rows.Next() {
			r, err := scanRosterRow(rows)
			if err != nil {
				_ = rows.Close()
				return err
			}
			rosters = append(rosters, r)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}

		for _, r := range rosters {
			if len(r.WeeklyPrimaryMemberIDs) == 0 {
				continue
			}
			// Verify all referenced weekly members still exist before inserting (skip deactivated gracefully?
			// Keep member IDs referenced in slots because GetOnDutyNow filters active status & treats deactivated as gaps).
			cfg := WeeklyConfig{
				StartDate: r.WeeklyStartDate,
				Primary:   r.WeeklyPrimaryMemberIDs,
				Backup:    r.WeeklyBackupMemberIDs,
			}
			slots, _, err := materializeWeeklySlots(r.ID, cfg, r.HandoffTime, r.Timezone, s.cfg.HubLocation, now, s.cfg.MaterializeWeeks)
			if err != nil {
				return fmt.Errorf("onduty: materialize roster %s: %w", r.ID, err)
			}

			// Find existing slots in the materialisation window so we don't duplicate or overlap existing weeks.
			var existing []Slot
			sRows, err := w.QueryContext(ctx, `
				SELECT id, roster_id, member_id, kind, starts_at, ends_at
				FROM on_duty_slot
				WHERE roster_id = ? AND ends_at > ?`, r.ID, nowMs)
			if err != nil {
				return fmt.Errorf("onduty: read existing slots for %s: %w", r.ID, err)
			}
			for sRows.Next() {
				var sl Slot
				if err := sRows.Scan(&sl.ID, &sl.RosterID, &sl.MemberID, &sl.Kind, &sl.StartsAt, &sl.EndsAt); err != nil {
					_ = sRows.Close()
					return err
				}
				existing = append(existing, sl)
			}
			if err := sRows.Close(); err != nil {
				return err
			}
			if err := sRows.Err(); err != nil {
				return err
			}

			for _, cand := range slots {
				if hasOverlappingSlot(existing, cand) {
					continue
				}
				if _, err := w.ExecContext(ctx, `
					INSERT INTO on_duty_slot (id, roster_id, member_id, kind, starts_at, ends_at)
					VALUES (?, ?, ?, ?, ?, ?)`,
					cand.ID, cand.RosterID, cand.MemberID, cand.Kind, cand.StartsAt, cand.EndsAt); err != nil {
					return fmt.Errorf("onduty: insert materialized slot: %w", err)
				}
				existing = append(existing, cand)
				inserted++
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return inserted, nil
}

// TickHandoff checks whether the current on-duty primary or backup changed (e.g. at handoff_time
// in the roster timezone), and when changed emits `onduty.changed` on topic `hub`, audits the
// transition, and sends optional start/end Feishu notices.
//
// Crash-safe: on a fresh Service instance, compares the active slot's `starts_at` against the
// latest `onduty.changed` event timestamp in SQLite so a handoff occurring across a restart is
// still detected and emitted exactly once.
func (s *Service) TickHandoff(ctx context.Context) (HandoffResult, error) {
	nowMs := s.now().UTC().UnixMilli()

	var (
		curr           NowState
		currentStartMs int64
		lastEventAt    int64
	)
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var err error
		curr, err = computeNowStateSQL(ctx, r, nowMs)
		if err != nil {
			return err
		}
		if curr.RosterID != "" {
			var maxStart sql.NullInt64
			err = r.QueryRowContext(ctx, `
				SELECT MAX(sl.starts_at)
				FROM on_duty_slot sl
				JOIN member m ON m.id = sl.member_id
				WHERE sl.roster_id = ? AND sl.starts_at <= ? AND sl.ends_at > ? AND m.status = 'active'`,
				curr.RosterID, nowMs, nowMs).Scan(&maxStart)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if maxStart.Valid {
				currentStartMs = maxStart.Int64
			}
		}
		var evAt sql.NullInt64
		err = r.QueryRowContext(ctx, `
			SELECT at FROM event WHERE topic = ? AND type = ? ORDER BY seq DESC LIMIT 1`,
			TopicHub, EventOnDutyChange).Scan(&evAt)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if evAt.Valid {
			lastEventAt = evAt.Int64
		}
		return nil
	})
	if err != nil {
		return HandoffResult{}, err
	}

	s.mu.Lock()
	wasInit := s.initialized
	prev := s.lastState
	s.mu.Unlock()

	changed := false
	if !wasInit {
		// On first tick after startup, emit only if an active slot began strictly after the
		// most recent persisted onduty.changed event (meaning a handoff occurred while stopped).
		if curr.RosterConfigured && currentStartMs > 0 && currentStartMs > lastEventAt {
			changed = true
		} else {
			s.mu.Lock()
			s.initialized = true
			s.lastState = curr
			s.mu.Unlock()
			return HandoffResult{Changed: false, Previous: curr, Current: curr}, nil
		}
	} else {
		changed = !sameNowState(prev, curr)
	}

	if !changed {
		return HandoffResult{Changed: false, Previous: prev, Current: curr}, nil
	}

	openAlerts := 0
	if s.deps.OpenAlertCounter != nil {
		if n, cerr := s.deps.OpenAlertCounter.OpenAlertCount(ctx); cerr == nil {
			openAlerts = n
		}
	}

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if err := appendOnDutyChangedEventTx(ctx, w, curr.RosterID, curr, ""); err != nil {
			return err
		}
		auditEv := AuditEvent{
			Actor:  "system",
			Action: AuditActionChanged,
			Target: curr.RosterID,
			Details: map[string]any{
				"previous_primary": personID(prev.Primary),
				"previous_backup":  personID(prev.Backup),
				"primary":          personID(curr.Primary),
				"backup":           personID(curr.Backup),
				"roster_state":     curr.RosterState,
			},
		}
		if err := s.recordAuditTx(ctx, w, auditEv); err != nil {
			return err
		}
		if s.deps.Outbox != nil {
			if err := s.planHandoffCardsTx(ctx, w, prev, curr, nowMs, openAlerts); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return HandoffResult{}, err
	}

	if _, ok := s.deps.Audit.(TxAuditSink); !ok {
		_ = s.deps.Audit.Record(ctx, AuditEvent{
			Actor:  "system",
			Action: AuditActionChanged,
			Target: curr.RosterID,
			Details: map[string]any{
				"previous_primary": personID(prev.Primary),
				"previous_backup":  personID(prev.Backup),
				"primary":          personID(curr.Primary),
				"backup":           personID(curr.Backup),
				"roster_state":     curr.RosterState,
			},
		})
	}

	if s.deps.Outbox == nil && s.deps.Cards != nil {
		s.sendHandoffCardsDirect(ctx, prev, curr, nowMs, openAlerts)
	}

	s.mu.Lock()
	s.initialized = true
	s.lastState = curr
	s.mu.Unlock()

	if s.deps.OnChange != nil {
		s.deps.OnChange(ctx)
	}

	return HandoffResult{
		Changed:  true,
		Previous: prev,
		Current:  curr,
	}, nil
}

// RunHandoffWatcher runs TickHandoff immediately and then on every interval tick until ctx ends.
func (s *Service) RunHandoffWatcher(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	_, _ = s.TickHandoff(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_, _ = s.TickHandoff(ctx)
		}
	}
}

func (s *Service) planHandoffCardsTx(ctx context.Context, w *store.Writer, prev, curr NowState, nowMs int64, openAlerts int) error {
	startTime := time.UnixMilli(nowMs).UTC()
	if curr.Primary != nil && curr.Primary.FeishuOpenID != "" && personID(prev.Primary) != curr.Primary.MemberID {
		idem := fmt.Sprintf("onduty:handoff:start:primary:%s:%d", curr.Primary.MemberID, curr.Primary.Until)
		if err := s.deps.Outbox.PlanOnDutyCard(ctx, w, curr.RosterID, "system", curr.Primary.FeishuOpenID, feishu.NormalizeLocale(curr.Primary.Language), feishu.OnDutyCardData{
			NoticeType: "start",
			SlotKind:   SlotKindPrimary,
			Start:      startTime,
			End:        time.UnixMilli(curr.Primary.Until).UTC(),
			OpenAlerts: openAlerts,
		}, idem); err != nil {
			return err
		}
	}
	if curr.Backup != nil && curr.Backup.FeishuOpenID != "" && personID(prev.Backup) != curr.Backup.MemberID {
		idem := fmt.Sprintf("onduty:handoff:start:backup:%s:%d", curr.Backup.MemberID, curr.Backup.Until)
		if err := s.deps.Outbox.PlanOnDutyCard(ctx, w, curr.RosterID, "system", curr.Backup.FeishuOpenID, feishu.NormalizeLocale(curr.Backup.Language), feishu.OnDutyCardData{
			NoticeType: "start",
			SlotKind:   SlotKindBackup,
			Start:      startTime,
			End:        time.UnixMilli(curr.Backup.Until).UTC(),
			OpenAlerts: openAlerts,
		}, idem); err != nil {
			return err
		}
	}
	if prev.Primary != nil && prev.Primary.FeishuOpenID != "" && personID(curr.Primary) != prev.Primary.MemberID {
		nextName := "all admins"
		if curr.Primary != nil && curr.Primary.Name != "" {
			nextName = curr.Primary.Name
		}
		idem := fmt.Sprintf("onduty:handoff:end:primary:%s:%d", prev.Primary.MemberID, prev.Primary.Until)
		if err := s.deps.Outbox.PlanOnDutyCard(ctx, w, curr.RosterID, "system", prev.Primary.FeishuOpenID, feishu.NormalizeLocale(prev.Primary.Language), feishu.OnDutyCardData{
			NoticeType:   "end",
			SlotKind:     SlotKindPrimary,
			OpenAlerts:   openAlerts,
			NextAssignee: nextName,
		}, idem); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) sendHandoffCardsDirect(ctx context.Context, prev, curr NowState, nowMs int64, openAlerts int) {
	startTime := time.UnixMilli(nowMs).UTC()
	if curr.Primary != nil && curr.Primary.FeishuOpenID != "" && personID(prev.Primary) != curr.Primary.MemberID {
		idem := fmt.Sprintf("onduty:handoff:start:primary:%s:%d", curr.Primary.MemberID, curr.Primary.Until)
		_ = s.deps.Cards.SendOnDutyCard(ctx, curr.Primary.FeishuOpenID, feishu.NormalizeLocale(curr.Primary.Language), feishu.OnDutyCardData{
			NoticeType: "start",
			SlotKind:   SlotKindPrimary,
			Start:      startTime,
			End:        time.UnixMilli(curr.Primary.Until).UTC(),
			OpenAlerts: openAlerts,
		}, idem)
	}
	if curr.Backup != nil && curr.Backup.FeishuOpenID != "" && personID(prev.Backup) != curr.Backup.MemberID {
		idem := fmt.Sprintf("onduty:handoff:start:backup:%s:%d", curr.Backup.MemberID, curr.Backup.Until)
		_ = s.deps.Cards.SendOnDutyCard(ctx, curr.Backup.FeishuOpenID, feishu.NormalizeLocale(curr.Backup.Language), feishu.OnDutyCardData{
			NoticeType: "start",
			SlotKind:   SlotKindBackup,
			Start:      startTime,
			End:        time.UnixMilli(curr.Backup.Until).UTC(),
			OpenAlerts: openAlerts,
		}, idem)
	}
	if prev.Primary != nil && prev.Primary.FeishuOpenID != "" && personID(curr.Primary) != prev.Primary.MemberID {
		nextName := "all admins"
		if curr.Primary != nil && curr.Primary.Name != "" {
			nextName = curr.Primary.Name
		}
		idem := fmt.Sprintf("onduty:handoff:end:primary:%s:%d", prev.Primary.MemberID, prev.Primary.Until)
		_ = s.deps.Cards.SendOnDutyCard(ctx, prev.Primary.FeishuOpenID, feishu.NormalizeLocale(prev.Primary.Language), feishu.OnDutyCardData{
			NoticeType:   "end",
			SlotKind:     SlotKindPrimary,
			OpenAlerts:   openAlerts,
			NextAssignee: nextName,
		}, idem)
	}
}

func (s *Service) requireAdminActor(ctx context.Context, actorID string) error {
	if strings.TrimSpace(actorID) == "" {
		return newError(ErrUnauthenticated, "actor_id is required", nil)
	}
	var status string
	err := s.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `SELECT status FROM member WHERE id = ?`, actorID).Scan(&status)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return newError(ErrUnauthenticated, fmt.Sprintf("member %q not found", actorID), err)
	}
	if err != nil {
		return fmt.Errorf("onduty: check actor %s: %w", actorID, err)
	}
	if status != "active" {
		return newError(ErrMemberDeactivated, "caller account is not active", nil)
	}
	if s.deps.Roles == nil {
		return newError(ErrRoleDenied, "role checker is not configured", nil)
	}
	ok, err := s.deps.Roles.IsAdmin(ctx, actorID)
	if err != nil {
		return fmt.Errorf("onduty: check admin role for %s: %w", actorID, err)
	}
	if !ok {
		return newError(ErrRoleDenied, "on-duty roster administration requires admin or super_admin", nil)
	}
	return nil
}

func (s *Service) recordAuditTx(ctx context.Context, w *store.Writer, ev AuditEvent) error {
	if txAud, ok := s.deps.Audit.(TxAuditSink); ok {
		return txAud.RecordTx(ctx, w, ev)
	}
	return nil
}

func loadRosterSQL(ctx context.Context, q sqlQuerier, rosterID string) (Roster, bool, error) {
	var row *sql.Row
	if rosterID != "" {
		row = q.QueryRowContext(ctx, `
			SELECT id, name, timezone, rotation, handoff_time, rotation_json, enabled, version, COALESCE(updated_by, ''), updated_at
			FROM on_duty_roster
			WHERE id = ?`, rosterID)
	} else {
		row = q.QueryRowContext(ctx, `
			SELECT id, name, timezone, rotation, handoff_time, rotation_json, enabled, version, COALESCE(updated_by, ''), updated_at
			FROM on_duty_roster
			ORDER BY enabled DESC, COALESCE(updated_at, 0) DESC, id ASC
			LIMIT 1`)
	}
	r, err := scanRosterRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Roster{}, false, nil
	}
	if err != nil {
		return Roster{}, false, fmt.Errorf("onduty: load roster: %w", err)
	}
	return r, true, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanRosterRow(sc rowScanner) (Roster, error) {
	var (
		r          Roster
		rotJSON    string
		enabledInt int
		updatedAt  sql.NullInt64
	)
	if err := sc.Scan(
		&r.ID, &r.Name, &r.Timezone, &r.Rotation, &r.HandoffTime,
		&rotJSON, &enabledInt, &r.Version, &r.UpdatedBy, &updatedAt,
	); err != nil {
		return Roster{}, err
	}
	r.Enabled = enabledInt != 0
	if updatedAt.Valid {
		v := updatedAt.Int64
		r.UpdatedAt = &v
	}
	if r.Rotation == RotationWeekly && strings.TrimSpace(rotJSON) != "" && rotJSON != "{}" {
		var wcfg WeeklyConfig
		if err := json.Unmarshal([]byte(rotJSON), &wcfg); err == nil {
			r.WeeklyStartDate = wcfg.StartDate
			r.WeeklyPrimaryMemberIDs = wcfg.Primary
			r.WeeklyBackupMemberIDs = wcfg.Backup
		}
	}
	return r, nil
}

func loadSlotsWindowSQL(ctx context.Context, q sqlQuerier, rosterID string, fromMs, toMs int64) ([]Slot, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT sl.id, sl.roster_id, sl.member_id, COALESCE(m.name, ''), sl.kind, sl.starts_at, sl.ends_at
		FROM on_duty_slot sl
		LEFT JOIN member m ON m.id = sl.member_id
		WHERE sl.roster_id = ?
		  AND sl.ends_at > ?
		  AND sl.starts_at < ?
		ORDER BY sl.starts_at ASC, CASE sl.kind WHEN 'primary' THEN 0 ELSE 1 END, sl.id ASC`,
		rosterID, fromMs, toMs)
	if err != nil {
		return nil, fmt.Errorf("onduty: load slots: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []Slot
	for rows.Next() {
		var sl Slot
		if err := rows.Scan(&sl.ID, &sl.RosterID, &sl.MemberID, &sl.MemberName, &sl.Kind, &sl.StartsAt, &sl.EndsAt); err != nil {
			return nil, fmt.Errorf("onduty: scan slot: %w", err)
		}
		out = append(out, sl)
	}
	return out, rows.Err()
}

func computeNowStateSQL(ctx context.Context, q sqlQuerier, nowMs int64) (NowState, error) {
	out := NowState{
		RosterState: RosterStateNone,
	}
	var rosterID string
	err := q.QueryRowContext(ctx, `
		SELECT id FROM on_duty_roster
		WHERE enabled = 1
		ORDER BY COALESCE(updated_at, 0) DESC, id ASC
		LIMIT 1`).Scan(&rosterID)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return NowState{}, fmt.Errorf("onduty: query active roster: %w", err)
	}

	out.RosterID = rosterID
	out.RosterConfigured = true
	out.RosterState = RosterStateGap

	rows, err := q.QueryContext(ctx, `
		SELECT sl.kind, sl.member_id, m.name, COALESCE(m.feishu_open_id, ''), COALESCE(m.language, 'zh-Hans'), sl.ends_at
		FROM on_duty_slot sl
		JOIN member m ON m.id = sl.member_id
		WHERE sl.roster_id = ?
		  AND sl.starts_at <= ?
		  AND sl.ends_at > ?
		  AND m.status = 'active'
		ORDER BY sl.starts_at ASC, sl.id ASC`,
		rosterID, nowMs, nowMs)
	if err != nil {
		return NowState{}, fmt.Errorf("onduty: query active slots: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			kind string
			p    Person
		)
		if err := rows.Scan(&kind, &p.MemberID, &p.Name, &p.FeishuOpenID, &p.Language, &p.Until); err != nil {
			return NowState{}, fmt.Errorf("onduty: scan active slot: %w", err)
		}
		cp := p
		switch kind {
		case SlotKindPrimary:
			if out.Primary == nil {
				out.Primary = &cp
				out.RosterState = RosterStateOK
			}
		case SlotKindBackup:
			if out.Backup == nil {
				out.Backup = &cp
			}
		}
		if out.NextHandoffAt == 0 || cp.Until < out.NextHandoffAt {
			out.NextHandoffAt = cp.Until
		}
	}
	if err := rows.Err(); err != nil {
		return NowState{}, err
	}

	// If currently in a gap (or no current slot end found), report the next upcoming slot start as NextHandoffAt.
	if out.NextHandoffAt == 0 {
		var nextStart sql.NullInt64
		err := q.QueryRowContext(ctx, `
			SELECT MIN(sl.starts_at)
			FROM on_duty_slot sl
			JOIN member m ON m.id = sl.member_id
			WHERE sl.roster_id = ?
			  AND sl.starts_at > ?
			  AND m.status = 'active'`,
			rosterID, nowMs).Scan(&nextStart)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return NowState{}, fmt.Errorf("onduty: query next slot start: %w", err)
		}
		if nextStart.Valid {
			out.NextHandoffAt = nextStart.Int64
		}
	}
	return out, nil
}

func loadMemberContactsSQL(ctx context.Context, q sqlQuerier, ids map[string]struct{}) (map[string]memberContact, error) {
	out := make(map[string]memberContact, len(ids))
	for id := range ids {
		var mc memberContact
		err := q.QueryRowContext(ctx, `
			SELECT id, name, status, COALESCE(feishu_open_id, ''), COALESCE(language, 'zh-Hans')
			FROM member
			WHERE id = ?`, id).Scan(&mc.ID, &mc.Name, &mc.Status, &mc.OpenID, &mc.Language)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("onduty: load member %s: %w", id, err)
		}
		out[id] = mc
	}
	return out, nil
}

func appendOnDutyChangedEventTx(ctx context.Context, w *store.Writer, rosterID string, nowState NowState, idemKey string) error {
	raw, err := stream.EncodePayload(EventOnDutyChange, &v1.OnDutyChanged{
		RosterId: rosterID,
		OnDuty:   NowToProto(nowState),
	}, idemKey)
	if err != nil {
		return fmt.Errorf("onduty: encode %s event: %w", EventOnDutyChange, err)
	}
	if _, err := w.AppendEvent(ctx, TopicHub, EventOnDutyChange, raw); err != nil {
		return fmt.Errorf("onduty: append %s event: %w", EventOnDutyChange, err)
	}
	return nil
}

func trimIDList(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if t := strings.TrimSpace(s); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func hasOverlappingSlot(existing []Slot, cand Slot) bool {
	for _, e := range existing {
		if e.Kind == cand.Kind && e.StartsAt < cand.EndsAt && cand.StartsAt < e.EndsAt {
			return true
		}
	}
	return false
}

func sameNowState(a, b NowState) bool {
	return a.RosterID == b.RosterID &&
		a.RosterConfigured == b.RosterConfigured &&
		a.RosterState == b.RosterState &&
		samePerson(a.Primary, b.Primary) &&
		samePerson(a.Backup, b.Backup)
}

func samePerson(a, b *Person) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.MemberID == b.MemberID && a.Until == b.Until
}

func personID(p *Person) string {
	if p == nil {
		return ""
	}
	return p.MemberID
}

func rosterAuditSummary(r *Roster) map[string]any {
	if r == nil {
		return nil
	}
	return map[string]any{
		"id":           r.ID,
		"name":         r.Name,
		"timezone":     r.Timezone,
		"rotation":     r.Rotation,
		"handoff_time": r.HandoffTime,
		"enabled":      r.Enabled,
		"version":      r.Version,
		"start_date":   r.WeeklyStartDate,
		"primary":      r.WeeklyPrimaryMemberIDs,
		"backup":       r.WeeklyBackupMemberIDs,
	}
}

func formatMemberSlotsSummary(slots []Slot, memberID string) string {
	var parts []string
	for _, sl := range slots {
		if sl.MemberID != memberID {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s (%s–%s)",
			sl.Kind,
			time.UnixMilli(sl.StartsAt).UTC().Format("2006-01-02 15:04 UTC"),
			time.UnixMilli(sl.EndsAt).UTC().Format("2006-01-02 15:04 UTC"),
		))
		if len(parts) >= 4 {
			break
		}
	}
	return strings.Join(parts, "; ")
}

func isMobileOrH5Client(kind identity.ClientKind) bool {
	switch kind {
	case identity.ClientKindIOS, identity.ClientKindIPadOS, identity.ClientKindAndroid, identity.ClientKindH5:
		return true
	default:
		return false
	}
}
