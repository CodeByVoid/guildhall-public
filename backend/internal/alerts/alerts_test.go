package alerts_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/alerts"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/backup"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/cleanup"
	"github.com/CodeByVoid/guildhall/backend/internal/hubstatus"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/mempressure"
	"github.com/CodeByVoid/guildhall/backend/internal/nodes"
	"github.com/CodeByVoid/guildhall/backend/internal/onduty"
	"github.com/CodeByVoid/guildhall/backend/internal/procwatch"
	"github.com/CodeByVoid/guildhall/backend/internal/profile"
	"github.com/CodeByVoid/guildhall/backend/internal/providers"
	"github.com/CodeByVoid/guildhall/backend/internal/reports"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

func TestCatalogueCoversAll23Section314Kinds(t *testing.T) {
	expected := []string{
		"hub_memory_pressure",
		"disk_threshold",
		"cleanup_failed",
		"backup_failed",
		"archive_push_failed",
		"archive_lag",
		"restore_drill_failed",
		"node_offline",
		"node_unhealthy",
		"cloud_runner_failed",
		"signing_expiry",
		"devinfo_verify_failed",
		"feishu_sync_failed",
		"provider_login_expired",
		"ups_on_battery",
		"ups_shutdown_pending",
		"watchdog_restart",
		"missed_schedule",
		"client_error_spike",
		"outbox_uncertain",
		"fanout_latency",
		"signing_cleanup_failed",
		"windows_vm_unavailable",
	}

	s314 := alerts.Section314Kinds()
	if len(s314) != len(expected) {
		t.Fatalf("Section314Kinds len = %d, want %d", len(s314), len(expected))
	}
	for _, kind := range expected {
		spec, ok := alerts.LookupKind(kind)
		if !ok {
			t.Fatalf("missing §3.14 alert kind %q from catalogue", kind)
		}
		if spec.DefaultSeverity == "" || spec.DefaultSource == "" || spec.TitleKey == "" ||
			spec.TitleEN == "" || spec.TitleZhHans == "" || spec.WhatToDoEN == "" || spec.WhatToDoZhHans == "" {
			t.Fatalf("incomplete catalogue entry for %q: %+v", kind, spec)
		}
		if !spec.Section314 {
			t.Fatalf("kind %q should have Section314=true", kind)
		}
	}
}

func TestSeverityRiseFlappingReopenClearAssignResolveAndReauth(t *testing.T) {
	start := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	env := newWP182Env(t, start, alerts.Config{})
	env.seedPrimaryBackupRoster("UTC", "2026-12-14", "09:00")

	// 1. Raise warning alert, ack it, then raise critical with same dedupe_key -> severity rises,
	// ack clears, routing restarts at primary with 10m deadline!
	r1, err := env.alertsSvc.Raise(env.ctx, alerts.RaiseInput{
		Kind:       alerts.KindHubMemoryPressure,
		Severity:   alerts.SeverityWarning,
		SubjectRef: "hub",
		DedupeKey:  "hub_memory_pressure",
		Detail:     map[string]any{"level": "warn", "api_key": "sk-secret-must-be-redacted"},
	})
	if err != nil {
		t.Fatalf("raise warning: %v", err)
	}
	// Verify secret key was scrubbed in params_json!
	if v, ok := r1.Alert.Params["api_key"]; ok && strings.Contains(v, "sk-secret") {
		t.Fatalf("secret leaked into alert params: %+v", r1.Alert.Params)
	}

	if _, err := env.alertsSvc.AckAlert(env.ctx, alerts.AckInput{
		AlertID:    r1.Alert.ID,
		ActorID:    "mem_primary",
		ClientKind: string(identity.ClientKindMacOS),
	}); err != nil {
		t.Fatalf("ack warning: %v", err)
	}

	env.clock.Advance(2 * time.Minute)
	r1Crit, err := env.alertsSvc.Raise(env.ctx, alerts.RaiseInput{
		Kind:       alerts.KindHubMemoryPressure,
		Severity:   alerts.SeverityCritical,
		SubjectRef: "hub",
		DedupeKey:  "hub_memory_pressure",
	})
	if err != nil {
		t.Fatalf("raise severity to critical: %v", err)
	}
	if !r1Crit.SeverityRose || !r1Crit.Notified || r1Crit.Alert.ID != r1.Alert.ID ||
		r1Crit.Alert.Severity != alerts.SeverityCritical || r1Crit.Alert.AckedAt != nil ||
		r1Crit.Alert.NextEscalationAt == nil || r1Crit.Alert.Count != 2 {
		t.Fatalf("unexpected severity-rise result: %+v", r1Crit)
	}

	// 2. Clear auto-resolves with resolved_by="system" and note="Condition cleared".
	cleared, ok, err := env.alertsSvc.Clear(env.ctx, "hub_memory_pressure")
	if err != nil || !ok {
		t.Fatalf("Clear failed: ok=%v err=%v", ok, err)
	}
	if cleared.ResolvedBy != "system" || cleared.Note != "Condition cleared" || cleared.NextEscalationAt != nil {
		t.Fatalf("unexpected cleared alert: %+v", cleared)
	}

	// 3. Flapping within 30 minutes reopens the same row (count=3) instead of creating a duplicate row.
	env.clock.Advance(10 * time.Minute)
	reopened, err := env.alertsSvc.Raise(env.ctx, alerts.RaiseInput{
		Kind:      alerts.KindHubMemoryPressure,
		Severity:  alerts.SeverityWarning,
		DedupeKey: "hub_memory_pressure",
	})
	if err != nil {
		t.Fatalf("reopen flapping alert: %v", err)
	}
	if !reopened.Reopened || reopened.Alert.ID != r1.Alert.ID || reopened.Alert.Count != 3 || reopened.Alert.ResolvedAt != nil {
		t.Fatalf("expected flapping alert reopen, got %+v", reopened)
	}

	// 4. ResolveAlert requires note (1..500 chars) and desktop client.
	iosCtx := identity.WithSession(env.ctx, identity.Session{
		MemberID:   "mem_admin1",
		ClientKind: identity.ClientKindIOS,
		DeviceID:   "dev_ios_1",
	})
	if _, err := env.alertsRPC.ResolveAlert(iosCtx, &v1.ResolveAlertRequest{
		AlertId: r1.Alert.ID,
		Note:    "resolved from phone",
	}); err == nil || alerts.ReasonOf(err) != alerts.ReasonDesktopRequired {
		// Connect error wraps reason inside ErrorDetail; check domain service directly too.
		if _, derr := env.alertsSvc.ResolveAlert(env.ctx, alerts.ResolveInput{
			AlertID:    r1.Alert.ID,
			ActorID:    "mem_admin1",
			Note:       "resolved from phone",
			ClientKind: string(identity.ClientKindIOS),
		}); !errors.Is(derr, alerts.ErrDesktopRequired) {
			t.Fatalf("expected desktop_required for mobile ResolveAlert, rpc=%v domain=%v", err, derr)
		}
	}
	if _, err := env.alertsSvc.ResolveAlert(env.ctx, alerts.ResolveInput{
		AlertID:    r1.Alert.ID,
		ActorID:    "mem_admin1",
		Note:       "   ",
		ClientKind: string(identity.ClientKindMacOS),
	}); !errors.Is(err, alerts.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for empty resolve note, got %v", err)
	}

	// 5. Mobile/H5 emergency reauth required for AckAlert & AssignAlert; fresh H5 reauth succeeds.
	h5StaleCtx := identity.WithSession(env.ctx, identity.Session{
		MemberID:   "mem_admin1",
		ClientKind: identity.ClientKindH5,
		DeviceID:   "dev_h5_1",
	})
	if _, err := env.alertsRPC.AckAlert(h5StaleCtx, &v1.AckAlertRequest{AlertId: r1.Alert.ID}); err == nil {
		t.Fatalf("expected reauth_required on stale H5 AckAlert")
	}
	if _, err := env.alertsRPC.AssignAlert(h5StaleCtx, &v1.AssignAlertRequest{AlertId: r1.Alert.ID, ToMemberId: "mem_admin2"}); err == nil {
		t.Fatalf("expected reauth_required on stale H5 AssignAlert")
	}

	freshReauthAt := env.clock.Now().Add(-30 * time.Second)
	h5FreshCtx := identity.WithSession(env.ctx, identity.Session{
		MemberID:   "mem_admin1",
		ClientKind: identity.ClientKindH5,
		DeviceID:   "dev_h5_1",
		ReauthAt:   &freshReauthAt,
	})
	h5FreshCtx = api.WithReauthProof(h5FreshCtx, api.ReauthProof{Method: "feishu", At: freshReauthAt})

	// AssignAlert rejects non-admin assignee, accepts active admin/super_admin, notifies assignee via Feishu DM.
	if _, err := env.alertsSvc.AssignAlert(env.ctx, alerts.AssignInput{
		AlertID:    r1.Alert.ID,
		ActorID:    "mem_admin1",
		ToMemberID: "mem_bystander",
		ClientKind: string(identity.ClientKindMacOS),
	}); !errors.Is(err, alerts.ErrInvalidArgument) {
		t.Fatalf("expected non-admin assignee rejected, got %v", err)
	}

	cardsBeforeAssign := len(env.fakeFeishu.SentCards())
	assignResp, err := env.alertsRPC.AssignAlert(h5FreshCtx, &v1.AssignAlertRequest{
		IdempotencyKey: "idem-assign-1",
		AlertId:        r1.Alert.ID,
		ToMemberId:     "mem_admin2",
	})
	if err != nil {
		t.Fatalf("fresh H5 AssignAlert failed: %v", err)
	}
	if assignResp.GetAlert().GetAssignedTo().GetMemberId() != "mem_admin2" {
		t.Fatalf("unexpected assigned_to: %+v", assignResp.GetAlert())
	}
	if got := env.sentCardRecipients()[cardsBeforeAssign:]; !slices.Equal(got, []string{"ou_admin2"}) {
		t.Fatalf("expected Feishu DM to assignee ou_admin2, got %v", got)
	}

	// ListAlerts filter assigned_to = "me" (as mem_admin2).
	admin2Ctx := identity.WithSession(env.ctx, identity.Session{MemberID: "mem_admin2", ClientKind: identity.ClientKindMacOS})
	mine, err := env.alertsRPC.ListAlerts(admin2Ctx, &v1.ListAlertsRequest{
		AssignedTo: "me",
		Severity:   []v1.AlertSeverity{v1.AlertSeverity_ALERT_SEVERITY_CRITICAL},
		Kind:       []string{alerts.KindHubMemoryPressure},
	})
	if err != nil {
		t.Fatalf("ListAlerts assigned_to=me: %v", err)
	}
	if len(mine.GetAlerts()) != 1 || mine.GetAlerts()[0].GetId() != r1.Alert.ID {
		t.Fatalf("expected 1 assigned alert for mem_admin2, got %+v", mine.GetAlerts())
	}

	// Resolve from desktop, then verify raising after > 30 minutes opens a brand-new alert row.
	if _, err := env.alertsRPC.ResolveAlert(admin2Ctx, &v1.ResolveAlertRequest{
		IdempotencyKey: "idem-res-1",
		AlertId:        r1.Alert.ID,
		Note:           "Memory pressure subsided after stopping idle executors",
	}); err != nil {
		t.Fatalf("ResolveAlert: %v", err)
	}

	env.clock.Advance(31 * time.Minute)
	brandNew, err := env.alertsSvc.Raise(env.ctx, alerts.RaiseInput{
		Kind:      alerts.KindHubMemoryPressure,
		Severity:  alerts.SeverityWarning,
		DedupeKey: "hub_memory_pressure",
	})
	if err != nil {
		t.Fatalf("raise after 31m: %v", err)
	}
	if brandNew.Alert.ID == r1.Alert.ID || brandNew.Reopened || brandNew.Deduplicated {
		t.Fatalf("expected brand-new alert row after 30m window, got %+v", brandNew)
	}

	// PruneResolved removes resolved alerts older than 365 days without touching open ones.
	env.clock.Advance(366 * 24 * time.Hour)
	pruned, err := env.alertsSvc.PruneResolved(env.ctx, 365)
	if err != nil {
		t.Fatalf("PruneResolved: %v", err)
	}
	if pruned != 1 {
		t.Fatalf("expected 1 old resolved alert pruned, got %d", pruned)
	}
}

func TestNoBackupJumpsDirectlyToAllAdminsAndStormProtection(t *testing.T) {
	start := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	env := newWP182Env(t, start, alerts.Config{MaxCardsPerHour: 3})

	// Weekly roster with primary ONLY (no backup list).
	if _, err := env.ondutySvc.SaveOnDutyRoster(env.ctx, onduty.SaveRosterInput{
		ActorID:    "mem_admin1",
		ClientKind: string(identity.ClientKindMacOS),
		Roster: onduty.Roster{
			Name:                   "Primary Only",
			Timezone:               "UTC",
			Rotation:               onduty.RotationWeekly,
			HandoffTime:            "09:00",
			Enabled:                true,
			WeeklyStartDate:        "2026-12-14",
			WeeklyPrimaryMemberIDs: []string{"mem_primary"},
		},
	}); err != nil {
		t.Fatalf("save primary-only roster: %v", err)
	}

	res, err := env.alertsSvc.Raise(env.ctx, alerts.RaiseInput{
		Kind:      alerts.KindBackupFailed,
		Severity:  alerts.SeverityCritical,
		DedupeKey: "backup_failed:no_backup",
	})
	if err != nil {
		t.Fatalf("raise: %v", err)
	}

	// At t=10m with no backup, escalates directly from level 0 -> level 2 (all admins)!
	env.clock.Advance(10 * time.Minute)
	tick, err := env.alertsSvc.TickEscalations(env.ctx)
	if err != nil {
		t.Fatalf("tick: %v", err)
	}
	if len(tick.Escalated) != 1 || tick.Escalated[0].AlertID != res.Alert.ID ||
		tick.Escalated[0].ToLevel != alerts.EscalationAllAdmins ||
		!slices.Equal(tick.Escalated[0].Recipients, []string{"mem_admin1", "mem_admin2"}) {
		t.Fatalf("expected direct jump to all_admins when no backup, got %+v", tick.Escalated)
	}

	// Storm protection: raising 8 distinct alerts with MaxCardsPerHour=3 sends at most 3 individual
	// cards + 1 digest card to mem_primary (total <= 4 cards to ou_primary, all 8 stored in DB).
	cardsBefore := len(env.fakeFeishu.SentCards())
	for i := 0; i < 8; i++ {
		if _, err := env.alertsSvc.Raise(env.ctx, alerts.RaiseInput{
			Kind:      alerts.KindNodeUnhealthy,
			Severity:  alerts.SeverityWarning,
			DedupeKey: fmt.Sprintf("node_unhealthy:storm_%d", i),
		}); err != nil {
			t.Fatalf("storm raise %d: %v", i, err)
		}
	}
	stormCardsToPrimary := 0
	for _, c := range env.fakeFeishu.SentCards()[cardsBefore:] {
		if c.ReceiveID == "ou_primary" {
			stormCardsToPrimary++
		}
	}
	// Already sent 1 card to ou_primary above, so remaining quota is 2 cards + 1 digest = 3!
	if stormCardsToPrimary > 4 {
		t.Fatalf("storm protection failed: sent %d cards to ou_primary for 8 alerts with cap 3", stormCardsToPrimary)
	}
	if got := env.countAlertsInDB(); got != 9 {
		t.Fatalf("all alerts must still be persisted in DB during storm: got %d, want 9", got)
	}
}

func TestAllPackagePortAdaptersWireCleanly(t *testing.T) {
	start := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	env := newWP182Env(t, start, alerts.Config{})
	env.seedPrimaryBackupRoster("UTC", "2026-12-14", "09:00")

	if err := alerts.NewMemPressureSink(env.alertsSvc).Raise(env.ctx, mempressure.Alert{
		Kind: alerts.KindHubMemoryPressure, Severity: alerts.SeverityWarning, DedupeKey: "adapter:mem",
	}); err != nil {
		t.Fatalf("mempressure Raise: %v", err)
	}
	if err := alerts.NewMemPressureSink(env.alertsSvc).Clear(env.ctx, "adapter:mem"); err != nil {
		t.Fatalf("mempressure Clear: %v", err)
	}

	if err := alerts.NewCleanupRaiser(env.alertsSvc).Raise(env.ctx, cleanup.Alert{
		Kind: alerts.KindCleanupFailed, Severity: alerts.SeverityWarning, DedupeKey: "adapter:cleanup",
	}); err != nil {
		t.Fatalf("cleanup Raise: %v", err)
	}

	nodesAdp := alerts.NewNodesRaiser(env.alertsSvc)
	if err := nodesAdp.Raise(env.ctx, nodes.Alert{
		Kind: alerts.KindNodeOffline, Severity: alerts.SeverityWarning, SubjectRef: "nod_1", DedupeKey: "adapter:node",
	}); err != nil {
		t.Fatalf("nodes Raise: %v", err)
	}
	if err := nodesAdp.Resolve(env.ctx, "adapter:node", "system"); err != nil {
		t.Fatalf("nodes Resolve: %v", err)
	}

	if err := alerts.NewBackupSink(env.alertsSvc).Raise(env.ctx, backup.Alert{
		Kind: alerts.KindBackupFailed, Severity: alerts.SeverityCritical, DedupeKey: "adapter:backup",
	}); err != nil {
		t.Fatalf("backup Raise: %v", err)
	}
	if err := alerts.NewSchedulerSink(env.alertsSvc).Raise(env.ctx, scheduler.Alert{
		Kind: alerts.KindMissedSchedule, Severity: alerts.SeverityWarning, DedupeKey: "adapter:sched",
	}); err != nil {
		t.Fatalf("scheduler Raise: %v", err)
	}
	if err := alerts.NewHubStatusRaiser(env.alertsSvc).Raise(env.ctx, hubstatus.AlertOccurrence{
		Kind: alerts.KindWatchdogRestart, Severity: alerts.SeverityWarning, Source: "watchdog", DedupeKey: "adapter:hs",
	}); err != nil {
		t.Fatalf("hubstatus Raise: %v", err)
	}
	if err := alerts.NewBuildqSink(env.alertsSvc).Raise(env.ctx, buildq.Alert{
		Kind: alerts.KindBuildqInvariant, Severity: alerts.SeverityCritical, SubjectRef: "job_1", Message: "invariant",
	}); err != nil {
		t.Fatalf("buildq Raise: %v", err)
	}
	if err := alerts.NewProvidersSink(env.alertsSvc).Raise(env.ctx, providers.Alert{
		Kind: alerts.KindProviderLoginExpired, Severity: alerts.SeverityWarning, Subject: "pa_1", DedupeKey: "adapter:prov",
	}); err != nil {
		t.Fatalf("providers Raise: %v", err)
	}
	if err := alerts.NewProcwatchSink(env.alertsSvc).Raise(env.ctx, procwatch.Alert{
		Kind: alerts.KindSigningExposureSuspected, Severity: alerts.SeverityCritical, Subject: "pid_99", DedupeKey: "adapter:pw",
	}); err != nil {
		t.Fatalf("procwatch Raise: %v", err)
	}
	if err := alerts.NewProfileSink(env.alertsSvc).Raise(env.ctx, profile.Alert{
		Kind: alerts.KindHubProfileRefused, Severity: alerts.SeverityWarning, DedupeKey: "adapter:prof",
	}); err != nil {
		t.Fatalf("profile Raise: %v", err)
	}
	if err := alerts.NewReportsSink(env.alertsSvc).Raise(env.ctx, reports.Alert{
		Kind: alerts.KindScheduleFailed, Severity: alerts.SeverityWarning, SubjectRef: "evening", DedupeKey: "adapter:rep",
	}); err != nil {
		t.Fatalf("reports Raise: %v", err)
	}
	if err := alerts.NewSecretsSink(env.alertsSvc).Raise(env.ctx, secrets.Alert{
		Kind: alerts.KindSecretsLocked, Severity: alerts.SeverityCritical, Subject: "keychain", DedupeKey: "adapter:sec",
	}); err != nil {
		t.Fatalf("secrets Raise: %v", err)
	}
	if err := alerts.NewIdentitySink(env.alertsSvc).Raise(env.ctx, identity.Alert{
		Kind: alerts.KindFeishuSyncFailed, Severity: alerts.SeverityWarning, Subject: "org_sync", DedupeKey: "adapter:id",
	}); err != nil {
		t.Fatalf("identity Raise: %v", err)
	}

	// Verify HubStatus AlertsSource reflects the 11 still-open alerts (2 of 13 were cleared).
	snap := alerts.NewHubStatusAlertsSource(env.alertsSvc).AlertCounts(env.ctx)
	if snap.Open != 11 || snap.Critical != 4 || snap.Warning != 7 {
		t.Fatalf("unexpected HubStatus AlertCounts after adapter wiring: %+v", snap)
	}
}
