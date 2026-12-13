package onduty_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/hubstatus"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/onduty"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

type onDutyTestEnv struct {
	t      *testing.T
	ctx    context.Context
	clock  *testkit.FakeClock
	store  *store.Store
	audit  *audit.Log
	policy *policy.Engine
	svc    *onduty.Service
	rpc    *onduty.AdminHandler
}

func newOnDutyEnv(t *testing.T, start time.Time) *onDutyTestEnv {
	t.Helper()
	ctx := context.Background()
	clk := testkit.NewClock(start)
	dir := t.TempDir()

	st, err := store.Open(ctx, store.Options{
		Path:           filepath.Join(dir, "guild.db"),
		CacheSizeBytes: 8 << 20,
		Now:            clk.Now,
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	aud, err := audit.Open(st, audit.Options{Dir: filepath.Join(dir, "audit"), Now: clk.Now})
	if err != nil {
		t.Fatalf("open audit: %v", err)
	}
	t.Cleanup(func() { _ = aud.Close() })

	pol, err := policy.New(ctx, policy.Options{Store: st, Now: clk.Now})
	if err != nil {
		t.Fatalf("new policy: %v", err)
	}

	nowMs := clk.UnixMilli()
	// Seed members: admin, super_admin, active non-admin developer, invited user, deactivated user.
	err = st.Tx(ctx, func(w *store.Writer) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT INTO member (id, feishu_open_id, name, language, status, version) VALUES ('mem_admin', 'ou_admin', 'Admin Lin', 'en', 'active', 1)`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status, version) VALUES ('mem_super', 'ou_super', 'Owner Wei', 'zh-Hans', 'active', 1)`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status, version) VALUES ('mem_dev1', 'ou_dev1', 'Dev Chen', 'en', 'active', 1)`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status, version) VALUES ('mem_dev2', 'ou_dev2', 'Dev Mei', 'zh-Hans', 'active', 1)`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status, version) VALUES ('mem_invited', 'ou_invited', 'Invited Bo', 'en', 'invited', 1)`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status, version) VALUES ('mem_deact', 'ou_deact', 'Former Yan', 'en', 'deactivated', 1)`, nil},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_admin', 'admin', 'all', 'seed', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_super', 'super_admin', 'all', 'seed', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_dev1', 'member', 'all', 'seed', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_dev2', 'member', 'all', 'seed', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO hub_owner (id, member_id, since) VALUES (1, 'mem_super', ?)`, []any{nowMs}},
		}
		for _, s := range stmts {
			if _, err := w.ExecContext(ctx, s.q, s.args...); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed db: %v", err)
	}

	svc, err := onduty.New(st, onduty.Config{HubLocation: time.UTC}, onduty.Deps{
		Roles: onduty.NewPolicyRoleChecker(pol),
		Audit: onduty.NewAuditLogSink(aud),
		Now:   clk.Now,
	})
	if err != nil {
		t.Fatalf("new onduty service: %v", err)
	}

	return &onDutyTestEnv{
		t:      t,
		ctx:    ctx,
		clock:  clk,
		store:  st,
		audit:  aud,
		policy: pol,
		svc:    svc,
		rpc:    onduty.NewAdminHandler(svc),
	}
}

func (e *onDutyTestEnv) countHubEvents(eventType string) int {
	e.t.Helper()
	var n int
	if err := e.store.Read(e.ctx, func(r *store.Reader) error {
		return r.QueryRowContext(e.ctx, `SELECT COUNT(*) FROM event WHERE topic = 'hub' AND type = ?`, eventType).Scan(&n)
	}); err != nil {
		e.t.Fatalf("count events %s: %v", eventType, err)
	}
	return n
}

func TestWeeklyRosterHandoffAsiaShanghaiAndMaterialisation(t *testing.T) {
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("load Asia/Shanghai: %v", err)
	}
	// Monday 2026-12-14 08:59:00 Asia/Shanghai (1 minute before week 1 handoff from week 0).
	start := time.Date(2026, 12, 14, 8, 59, 0, 0, shanghai)
	env := newOnDutyEnv(t, start)

	// Any active member (even non-admin dev1 / dev2) may hold on-duty slots (WP-182 step 3).
	saved, err := env.svc.SaveOnDutyRoster(env.ctx, onduty.SaveRosterInput{
		ActorID:    "mem_admin",
		ClientKind: string(identity.ClientKindMacOS),
		Roster: onduty.Roster{
			Name:                   "Primary Ops",
			Timezone:               "Asia/Shanghai",
			Rotation:               onduty.RotationWeekly,
			HandoffTime:            "09:00",
			Enabled:                true,
			WeeklyStartDate:        "2026-12-07",
			WeeklyPrimaryMemberIDs: []string{"mem_dev1", "mem_dev2"},
			WeeklyBackupMemberIDs:  []string{"mem_dev2", "mem_admin"},
		},
	})
	if err != nil {
		t.Fatalf("SaveOnDutyRoster failed: %v", err)
	}
	if len(saved.GapWarnings) != 0 {
		t.Fatalf("expected 0 gap warnings for weekly roster, got %+v", saved.GapWarnings)
	}

	// Verify 8+ weeks of primary and backup slots were materialized.
	primCount := 0
	backCount := 0
	for _, sl := range saved.Slots {
		switch sl.Kind {
		case onduty.SlotKindPrimary:
			primCount++
		case onduty.SlotKindBackup:
			backCount++
		}
	}
	if primCount < 8 || backCount < 8 {
		t.Fatalf("expected >= 8 weeks materialized, got primary=%d backup=%d", primCount, backCount)
	}
	if got := env.countHubEvents(onduty.EventOnDutyChange); got != 1 {
		t.Fatalf("expected 1 onduty.changed event after save, got %d", got)
	}

	// At 08:59 Asia/Shanghai, week 0 is still active (mem_dev1 primary, mem_dev2 backup).
	nowState, err := env.svc.GetOnDutyNow(env.ctx)
	if err != nil {
		t.Fatalf("GetOnDutyNow at 08:59: %v", err)
	}
	if !nowState.RosterConfigured || nowState.RosterState != onduty.RosterStateOK {
		t.Fatalf("unexpected roster state at 08:59: %+v", nowState)
	}
	if nowState.Primary == nil || nowState.Primary.MemberID != "mem_dev1" {
		t.Fatalf("expected primary=mem_dev1 at 08:59, got %+v", nowState.Primary)
	}
	if nowState.Backup == nil || nowState.Backup.MemberID != "mem_dev2" {
		t.Fatalf("expected backup=mem_dev2 at 08:59, got %+v", nowState.Backup)
	}
	wantHandoff := time.Date(2026, 12, 14, 9, 0, 0, 0, shanghai).UTC().UnixMilli()
	if nowState.NextHandoffAt != wantHandoff {
		t.Fatalf("NextHandoffAt = %d, want %d", nowState.NextHandoffAt, wantHandoff)
	}

	// Ticking at 08:59:30 emits nothing.
	env.clock.Advance(30 * time.Second)
	hr, err := env.svc.TickHandoff(env.ctx)
	if err != nil {
		t.Fatalf("TickHandoff at 08:59:30: %v", err)
	}
	if hr.Changed {
		t.Fatalf("did not expect handoff at 08:59:30: %+v", hr)
	}

	// Advance to exact 09:00:00 Asia/Shanghai: handoff to week 1 (mem_dev2 primary, mem_admin backup).
	env.clock.Advance(30 * time.Second)
	hr, err = env.svc.TickHandoff(env.ctx)
	if err != nil {
		t.Fatalf("TickHandoff at 09:00:00: %v", err)
	}
	if !hr.Changed {
		t.Fatalf("expected handoff at 09:00:00 Asia/Shanghai")
	}
	if hr.Current.Primary == nil || hr.Current.Primary.MemberID != "mem_dev2" {
		t.Fatalf("expected new primary=mem_dev2 at 09:00, got %+v", hr.Current.Primary)
	}
	if hr.Current.Backup == nil || hr.Current.Backup.MemberID != "mem_admin" {
		t.Fatalf("expected new backup=mem_admin at 09:00, got %+v", hr.Current.Backup)
	}
	if got := env.countHubEvents(onduty.EventOnDutyChange); got != 2 {
		t.Fatalf("expected 2 onduty.changed events (save + handoff), got %d", got)
	}

	// Repeating TickHandoff does not double-emit.
	hr2, err := env.svc.TickHandoff(env.ctx)
	if err != nil {
		t.Fatalf("second TickHandoff: %v", err)
	}
	if hr2.Changed || env.countHubEvents(onduty.EventOnDutyChange) != 2 {
		t.Fatalf("expected no duplicate handoff event, changed=%v count=%d", hr2.Changed, env.countHubEvents(onduty.EventOnDutyChange))
	}

	// Verify audit rows for onduty.roster_saved and onduty.changed and intact hash chain.
	var savedAudits, changedAudits int
	if err := env.store.Read(env.ctx, func(r *store.Reader) error {
		if err := r.QueryRowContext(env.ctx, `SELECT COUNT(*) FROM audit WHERE action = ?`, onduty.AuditActionRosterSaved).Scan(&savedAudits); err != nil {
			return err
		}
		return r.QueryRowContext(env.ctx, `SELECT COUNT(*) FROM audit WHERE action = ?`, onduty.AuditActionChanged).Scan(&changedAudits)
	}); err != nil {
		t.Fatalf("query audit: %v", err)
	}
	if savedAudits != 1 || changedAudits != 1 {
		t.Fatalf("expected 1 roster_saved and 1 onduty.changed audit row, got saved=%d changed=%d", savedAudits, changedAudits)
	}
	if rep, err := audit.Verify(env.ctx, env.store); err != nil || !rep.OK {
		t.Fatalf("audit chain verify failed: rep=%+v err=%v", rep, err)
	}

	// Advance 3 weeks and run Materialize to verify it extends to 8 weeks ahead idempotently.
	env.clock.Advance(21 * 24 * time.Hour)
	added, err := env.svc.Materialize(env.ctx)
	if err != nil {
		t.Fatalf("Materialize: %v", err)
	}
	if added == 0 {
		t.Fatalf("expected Materialize to add new future slots after 3 weeks")
	}
	addedAgain, err := env.svc.Materialize(env.ctx)
	if err != nil {
		t.Fatalf("second Materialize: %v", err)
	}
	if addedAgain != 0 {
		t.Fatalf("expected idempotent Materialize to insert 0 slots, got %d", addedAgain)
	}
}

func TestValidationRefusalsAndGapWarnings(t *testing.T) {
	start := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	env := newOnDutyEnv(t, start)
	baseMs := start.UnixMilli()
	hour := time.Hour.Milliseconds()

	// 1. Non-admin caller refused.
	_, err := env.svc.SaveOnDutyRoster(env.ctx, onduty.SaveRosterInput{
		ActorID:    "mem_dev1",
		ClientKind: string(identity.ClientKindMacOS),
		Roster: onduty.Roster{
			Name:                   "Denied",
			Rotation:               onduty.RotationWeekly,
			Enabled:                true,
			WeeklyPrimaryMemberIDs: []string{"mem_dev1"},
		},
	})
	if !errors.Is(err, onduty.ErrRoleDenied) {
		t.Fatalf("expected ErrRoleDenied for non-admin, got %v", err)
	}

	// 2. Mobile / H5 caller refused with desktop_required.
	_, err = env.svc.SaveOnDutyRoster(env.ctx, onduty.SaveRosterInput{
		ActorID:    "mem_admin",
		ClientKind: string(identity.ClientKindIOS),
		Roster: onduty.Roster{
			Name:                   "Mobile Denied",
			Rotation:               onduty.RotationWeekly,
			Enabled:                true,
			WeeklyPrimaryMemberIDs: []string{"mem_dev1"},
		},
	})
	if !errors.Is(err, onduty.ErrDesktopRequired) {
		t.Fatalf("expected ErrDesktopRequired on iOS, got %v", err)
	}

	// 3. Overlapping primary slots refused.
	_, err = env.svc.SaveOnDutyRoster(env.ctx, onduty.SaveRosterInput{
		ActorID:    "mem_admin",
		ClientKind: string(identity.ClientKindMacOS),
		Roster: onduty.Roster{
			Name:     "Overlap",
			Rotation: onduty.RotationCustom,
			Enabled:  true,
		},
		Slots: []onduty.Slot{
			{MemberID: "mem_dev1", Kind: onduty.SlotKindPrimary, StartsAt: baseMs, EndsAt: baseMs + 4*hour},
			{MemberID: "mem_dev2", Kind: onduty.SlotKindPrimary, StartsAt: baseMs + 2*hour, EndsAt: baseMs + 6*hour},
		},
	})
	if !errors.Is(err, onduty.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for overlapping primaries, got %v", err)
	}

	// 4. Overlapping backup slots refused.
	_, err = env.svc.SaveOnDutyRoster(env.ctx, onduty.SaveRosterInput{
		ActorID:    "mem_admin",
		ClientKind: string(identity.ClientKindMacOS),
		Roster: onduty.Roster{
			Name:     "Overlap Backup",
			Rotation: onduty.RotationCustom,
			Enabled:  true,
		},
		Slots: []onduty.Slot{
			{MemberID: "mem_dev1", Kind: onduty.SlotKindBackup, StartsAt: baseMs, EndsAt: baseMs + 4*hour},
			{MemberID: "mem_dev2", Kind: onduty.SlotKindBackup, StartsAt: baseMs + 3*hour, EndsAt: baseMs + 6*hour},
		},
	})
	if !errors.Is(err, onduty.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for overlapping backups, got %v", err)
	}

	// 5. Same member as primary and backup simultaneously refused.
	_, err = env.svc.SaveOnDutyRoster(env.ctx, onduty.SaveRosterInput{
		ActorID:    "mem_admin",
		ClientKind: string(identity.ClientKindMacOS),
		Roster: onduty.Roster{
			Name:     "Same Member",
			Rotation: onduty.RotationCustom,
			Enabled:  true,
		},
		Slots: []onduty.Slot{
			{MemberID: "mem_dev1", Kind: onduty.SlotKindPrimary, StartsAt: baseMs, EndsAt: baseMs + 4*hour},
			{MemberID: "mem_dev1", Kind: onduty.SlotKindBackup, StartsAt: baseMs + hour, EndsAt: baseMs + 3*hour},
		},
	})
	if !errors.Is(err, onduty.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for same primary & backup, got %v", err)
	}

	// 6. Inactive (invited & deactivated) members refused.
	for _, badID := range []string{"mem_invited", "mem_deact", "mem_missing"} {
		_, err = env.svc.SaveOnDutyRoster(env.ctx, onduty.SaveRosterInput{
			ActorID:    "mem_admin",
			ClientKind: string(identity.ClientKindMacOS),
			Roster: onduty.Roster{
				Name:                   "Bad Member",
				Rotation:               onduty.RotationWeekly,
				Enabled:                true,
				WeeklyPrimaryMemberIDs: []string{badID},
			},
		})
		if !errors.Is(err, onduty.ErrInvalidArgument) {
			t.Fatalf("expected ErrInvalidArgument for %s, got %v", badID, err)
		}
	}

	// 7. Custom roster with intentional gap is ALLOWED and returns explicit gap warnings.
	res, err := env.svc.SaveOnDutyRoster(env.ctx, onduty.SaveRosterInput{
		ActorID:    "mem_admin",
		ClientKind: string(identity.ClientKindMacOS),
		Roster: onduty.Roster{
			Name:     "Custom With Gap",
			Timezone: "UTC",
			Rotation: onduty.RotationCustom,
			Enabled:  true,
		},
		Slots: []onduty.Slot{
			{MemberID: "mem_dev1", Kind: onduty.SlotKindPrimary, StartsAt: baseMs, EndsAt: baseMs + 2*hour},
			// 4-hour gap from +2h to +6h
			{MemberID: "mem_dev2", Kind: onduty.SlotKindPrimary, StartsAt: baseMs + 6*hour, EndsAt: baseMs + 12*hour},
		},
	})
	if err != nil {
		t.Fatalf("expected custom roster with gap to save cleanly, got %v", err)
	}
	if len(res.GapWarnings) < 2 {
		t.Fatalf("expected explicit gap warnings (interior gap + trailing gap), got %+v", res.GapWarnings)
	}
	if res.GapWarnings[0].StartsAt != baseMs+2*hour || res.GapWarnings[0].EndsAt != baseMs+6*hour {
		t.Fatalf("first gap = %+v, want [%d, %d)", res.GapWarnings[0], baseMs+2*hour, baseMs+6*hour)
	}

	// 8. During the gap, GetOnDutyNow and HubStatus adapter report gap / none.
	env.clock.Advance(3 * time.Hour) // inside [+2h, +6h) gap
	nowGap, err := env.svc.GetOnDutyNow(env.ctx)
	if err != nil {
		t.Fatalf("GetOnDutyNow in gap: %v", err)
	}
	if nowGap.RosterState != onduty.RosterStateGap || nowGap.Primary != nil || nowGap.EffectiveStatus() != onduty.StatusNone {
		t.Fatalf("expected gap / none status, got %+v", nowGap)
	}
	if nowGap.NextHandoffAt != baseMs+6*hour {
		t.Fatalf("NextHandoffAt in gap = %d, want %d", nowGap.NextHandoffAt, baseMs+6*hour)
	}

	hsSrc := onduty.NewHubStatusSource(env.svc, "oc_admins")
	hsSnap := hsSrc.OnDutySnapshot(env.ctx)
	if !hsSnap.RosterConfigured || hsSnap.RosterState != hubstatus.RosterStateGap || hsSnap.Primary != nil {
		t.Fatalf("unexpected hubstatus snapshot during gap: %+v", hsSnap)
	}

	// 9. Optimistic concurrency: stale expected_version fails with aborted/version_conflict.
	_, err = env.svc.SaveOnDutyRoster(env.ctx, onduty.SaveRosterInput{
		ActorID:         "mem_admin",
		ClientKind:      string(identity.ClientKindMacOS),
		ExpectedVersion: 99,
		Roster: onduty.Roster{
			ID:                     res.Roster.ID,
			Name:                   "Stale",
			Timezone:               "UTC",
			Rotation:               onduty.RotationWeekly,
			Enabled:                true,
			WeeklyPrimaryMemberIDs: []string{"mem_dev1"},
		},
	})
	if !errors.Is(err, onduty.ErrVersionConflict) {
		t.Fatalf("expected ErrVersionConflict, got %v", err)
	}
	ce := onduty.ToConnectError(err)
	if ce.Code() != connect.CodeAborted {
		t.Fatalf("expected CodeAborted, got %v", ce.Code())
	}
}

func TestRPCGetOnDutyNowRedactionAndNoRoster(t *testing.T) {
	start := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	env := newOnDutyEnv(t, start)

	adminCtx := identity.WithSession(env.ctx, identity.Session{
		MemberID:   "mem_admin",
		ClientKind: identity.ClientKindMacOS,
		DeviceID:   "dev_mac_1",
	})
	memberCtx := identity.WithSession(env.ctx, identity.Session{
		MemberID:   "mem_dev1",
		ClientKind: identity.ClientKindMacOS,
		DeviceID:   "dev_mac_2",
	})

	// Before any roster exists: GetOnDutyNow reports RosterConfigured=false, Primary=nil.
	resp, err := env.rpc.GetOnDutyNow(memberCtx, &v1.GetOnDutyNowRequest{})
	if err != nil {
		t.Fatalf("GetOnDutyNow with no roster: %v", err)
	}
	if resp.GetOnDuty().GetRosterConfigured() || resp.GetOnDuty().GetPrimary() != nil {
		t.Fatalf("expected unconfigured roster, got %+v", resp.GetOnDuty())
	}

	// Non-admin cannot call GetOnDutyRoster.
	if _, err := env.rpc.GetOnDutyRoster(memberCtx, &v1.GetOnDutyRosterRequest{}); err == nil {
		t.Fatalf("expected permission denied for non-admin GetOnDutyRoster")
	}

	// Save weekly roster via RPC.
	_, err = env.rpc.SaveOnDutyRoster(adminCtx, &v1.SaveOnDutyRosterRequest{
		IdempotencyKey: "idem-save-1",
		Roster: &v1.OnDutyRoster{
			Name:                   "Ops",
			Timezone:               "UTC",
			Rotation:               v1.OnDutyRotation_ON_DUTY_ROTATION_WEEKLY,
			HandoffTime:            "09:00",
			Enabled:                true,
			WeeklyStartDate:        "2026-12-14",
			WeeklyPrimaryMemberIds: []string{"mem_dev1", "mem_dev2"},
			WeeklyBackupMemberIds:  []string{"mem_dev2", "mem_admin"},
		},
	})
	if err != nil {
		t.Fatalf("RPC SaveOnDutyRoster: %v", err)
	}

	// Admin receives primary + backup + member IDs.
	adminNow, err := env.rpc.GetOnDutyNow(adminCtx, &v1.GetOnDutyNowRequest{})
	if err != nil {
		t.Fatalf("RPC GetOnDutyNow (admin): %v", err)
	}
	if !adminNow.GetOnDuty().GetRosterConfigured() ||
		adminNow.GetOnDuty().GetPrimary().GetMemberId() != "mem_dev1" ||
		adminNow.GetOnDuty().GetBackup().GetMemberId() != "mem_dev2" {
		t.Fatalf("unexpected admin GetOnDutyNow: %+v", adminNow.GetOnDuty())
	}

	// Non-admin receives primary name only (backup redacted, member_id omitted).
	memberNow, err := env.rpc.GetOnDutyNow(memberCtx, &v1.GetOnDutyNowRequest{})
	if err != nil {
		t.Fatalf("RPC GetOnDutyNow (member): %v", err)
	}
	if !memberNow.GetOnDuty().GetRosterConfigured() ||
		memberNow.GetOnDuty().GetPrimary().GetName() != "Dev Chen" ||
		memberNow.GetOnDuty().GetPrimary().GetMemberId() != "" ||
		memberNow.GetOnDuty().GetBackup() != nil {
		t.Fatalf("unexpected non-admin GetOnDutyNow: %+v", memberNow.GetOnDuty())
	}
}

func TestDeactivatedMemberTreatedAsGapAndRestartHandoff(t *testing.T) {
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("load Asia/Shanghai: %v", err)
	}
	start := time.Date(2026, 12, 14, 8, 50, 0, 0, shanghai)
	env := newOnDutyEnv(t, start)

	_, err = env.svc.SaveOnDutyRoster(env.ctx, onduty.SaveRosterInput{
		ActorID:    "mem_admin",
		ClientKind: string(identity.ClientKindMacOS),
		Roster: onduty.Roster{
			Name:                   "Ops",
			Timezone:               "Asia/Shanghai",
			Rotation:               onduty.RotationWeekly,
			HandoffTime:            "09:00",
			Enabled:                true,
			WeeklyStartDate:        "2026-12-07",
			WeeklyPrimaryMemberIDs: []string{"mem_dev1", "mem_dev2"},
			WeeklyBackupMemberIDs:  []string{"mem_dev2", "mem_admin"},
		},
	})
	if err != nil {
		t.Fatalf("save roster: %v", err)
	}

	// Simulate restart at 08:55 (no handoff yet): fresh Service instance must NOT emit spurious event.
	env.clock.Advance(5 * time.Minute)
	restarted, err := onduty.New(env.store, onduty.Config{HubLocation: time.UTC}, onduty.Deps{
		Roles: onduty.NewPolicyRoleChecker(env.policy),
		Audit: onduty.NewAuditLogSink(env.audit),
		Now:   env.clock.Now,
	})
	if err != nil {
		t.Fatalf("new restarted service: %v", err)
	}
	hr, err := restarted.TickHandoff(env.ctx)
	if err != nil {
		t.Fatalf("TickHandoff after restart before boundary: %v", err)
	}
	if hr.Changed || env.countHubEvents(onduty.EventOnDutyChange) != 1 {
		t.Fatalf("expected no spurious handoff before 09:00, changed=%v events=%d", hr.Changed, env.countHubEvents(onduty.EventOnDutyChange))
	}

	// Simulate another restart occurring AFTER 09:00 handoff: fresh Service detects missed handoff boundary!
	env.clock.Advance(6 * time.Minute) // 09:01 Asia/Shanghai
	restartedAfter, err := onduty.New(env.store, onduty.Config{HubLocation: time.UTC}, onduty.Deps{
		Roles: onduty.NewPolicyRoleChecker(env.policy),
		Audit: onduty.NewAuditLogSink(env.audit),
		Now:   env.clock.Now,
	})
	if err != nil {
		t.Fatalf("new restartedAfter service: %v", err)
	}
	hr2, err := restartedAfter.TickHandoff(env.ctx)
	if err != nil {
		t.Fatalf("TickHandoff after restart past boundary: %v", err)
	}
	if !hr2.Changed || hr2.Current.Primary == nil || hr2.Current.Primary.MemberID != "mem_dev2" {
		t.Fatalf("expected handoff to mem_dev2 after restart past 09:00, got %+v", hr2)
	}
	if env.countHubEvents(onduty.EventOnDutyChange) != 2 {
		t.Fatalf("expected 2 onduty.changed events, got %d", env.countHubEvents(onduty.EventOnDutyChange))
	}

	// Deactivate current primary mem_dev2: routing immediately treats the slot as a gap.
	if err := env.store.Tx(env.ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(env.ctx, `UPDATE member SET status = 'deactivated' WHERE id = 'mem_dev2'`)
		return err
	}); err != nil {
		t.Fatalf("deactivate mem_dev2: %v", err)
	}
	nowGap, err := restartedAfter.GetOnDutyNow(env.ctx)
	if err != nil {
		t.Fatalf("GetOnDutyNow after deactivation: %v", err)
	}
	if nowGap.RosterState != onduty.RosterStateGap || nowGap.Primary != nil || nowGap.EffectiveStatus() != onduty.StatusNone {
		t.Fatalf("expected gap / none after primary deactivation, got %+v", nowGap)
	}
}

func TestWeeklyRosterDSTPreservesLocalHandoffWallClock(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatalf("load America/New_York: %v", err)
	}
	// Week spanning US spring-forward DST transition (2026-03-08 02:00 EST -> EDT).
	start := time.Date(2026, 3, 2, 10, 0, 0, 0, ny)
	env := newOnDutyEnv(t, start)

	res, err := env.svc.SaveOnDutyRoster(env.ctx, onduty.SaveRosterInput{
		ActorID:    "mem_admin",
		ClientKind: string(identity.ClientKindMacOS),
		Roster: onduty.Roster{
			Name:                   "NY DST",
			Timezone:               "America/New_York",
			Rotation:               onduty.RotationWeekly,
			HandoffTime:            "09:00",
			Enabled:                true,
			WeeklyStartDate:        "2026-03-02",
			WeeklyPrimaryMemberIDs: []string{"mem_dev1", "mem_dev2"},
		},
	})
	if err != nil {
		t.Fatalf("save NY DST roster: %v", err)
	}
	for _, sl := range res.Slots {
		stLocal := time.UnixMilli(sl.StartsAt).In(ny)
		enLocal := time.UnixMilli(sl.EndsAt).In(ny)
		if stLocal.Hour() != 9 || stLocal.Minute() != 0 || enLocal.Hour() != 9 || enLocal.Minute() != 0 {
			t.Fatalf("slot %s lost 09:00 local wall clock across DST: start=%s end=%s", sl.ID, stLocal, enLocal)
		}
	}
}
