package hubstatus_test

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/disk"
	"github.com/CodeByVoid/guildhall/backend/internal/hubstatus"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/mempressure"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// ---------- Test fakes ----------

type staticProfileSource struct{ snap hubstatus.ProfileSnapshot }

func (s staticProfileSource) ProfileSnapshot(context.Context) hubstatus.ProfileSnapshot {
	return s.snap
}

type mutableMemSource struct {
	mu   sync.Mutex
	snap hubstatus.MemorySnapshot
}

func (s *mutableMemSource) MemorySnapshot(context.Context) hubstatus.MemorySnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snap
}

func (s *mutableMemSource) Set(snap hubstatus.MemorySnapshot) {
	s.mu.Lock()
	s.snap = snap
	s.mu.Unlock()
}

type mutableDiskSource struct {
	mu   sync.Mutex
	snap hubstatus.DiskSnapshot
}

func (s *mutableDiskSource) DiskSnapshot(context.Context) hubstatus.DiskSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snap
}

func (s *mutableDiskSource) Set(snap hubstatus.DiskSnapshot) {
	s.mu.Lock()
	s.snap = snap
	s.mu.Unlock()
}

type staticQueueSource struct{ snap hubstatus.QueueSnapshot }

func (s staticQueueSource) QueueSnapshot(context.Context) hubstatus.QueueSnapshot { return s.snap }

type staticWindowSource struct{ snap hubstatus.WindowSnapshot }

func (s staticWindowSource) WindowSnapshot(context.Context) hubstatus.WindowSnapshot { return s.snap }

type staticUPSSource struct{ snap hubstatus.UPSSnapshot }

func (s staticUPSSource) UPSSnapshot(context.Context) hubstatus.UPSSnapshot { return s.snap }

type staticKillSwitchSource struct{ snap hubstatus.KillSwitchSnapshot }

func (s staticKillSwitchSource) KillSwitchSnapshot(context.Context) hubstatus.KillSwitchSnapshot {
	return s.snap
}

type staticAlertsSource struct{ snap hubstatus.AlertCountsSnapshot }

func (s staticAlertsSource) AlertCounts(context.Context) hubstatus.AlertCountsSnapshot { return s.snap }

type staticOnDutySource struct{ snap hubstatus.OnDutySnapshot }

func (s staticOnDutySource) OnDutySnapshot(context.Context) hubstatus.OnDutySnapshot { return s.snap }

type staticRuntimeSource struct{ snap hubstatus.RuntimeSnapshot }

func (s staticRuntimeSource) RuntimeSnapshot(context.Context) hubstatus.RuntimeSnapshot {
	return s.snap
}

type recordingBroadcaster struct {
	mu       sync.Mutex
	statuses []*v1.HubStatus
}

func (b *recordingBroadcaster) UpdateHubStatus(st *v1.HubStatus) {
	b.mu.Lock()
	b.statuses = append(b.statuses, st)
	b.mu.Unlock()
}

func (b *recordingBroadcaster) Count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.statuses)
}

func (b *recordingBroadcaster) Last() *v1.HubStatus {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.statuses) == 0 {
		return nil
	}
	return b.statuses[len(b.statuses)-1]
}

// ---------- Acceptance Tests ----------

func TestAggregatorFullV6StatusAndDegradedReasons(t *testing.T) {
	now := time.Date(2026, 12, 13, 14, 0, 0, 0, time.UTC)
	caps := limits.For(limits.Lean, limits.DiskSmall)

	memSrc := &mutableMemSource{
		snap: hubstatus.MemorySnapshot{
			Level:                  mempressure.LevelCritical,
			Reasons:                []string{mempressure.ReasonPressure, mempressure.ReasonSwap},
			UsedBytes:              7 << 30,
			TotalBytes:             8 << 30,
			SwapUsedBytes:          3500 << 20,
			SwapTotalBytes:         4096 << 20,
			CompressedBytes:        2200 << 20,
			SwapWritesTodayBytes:   23 << 30,
			SwapWearWarning:        true,
			ChangedAt:              now.Add(-45 * time.Second),
			CriticalEpisodeSamples: 2, // below 3 samples -> expected_duration_s MUST be absent
			CriticalMedianSec:      95,
		},
	}
	diskSrc := &mutableDiskSource{
		snap: hubstatus.DiskSnapshot{
			Class:       limits.DiskSmall,
			Level:       disk.LevelHoldBuilds, // 85% -> triggers DISK_LOW
			UsedPercent: 87,
			UsedBytes:   200 << 30,
			FreeBytes:   30 << 30,
			TotalBytes:  230 << 30,
			ChangedAt:   now.Add(-5 * time.Minute),
		},
	}

	windowEnd := now.Add(90 * time.Minute).UnixMilli()
	agg := hubstatus.New(hubstatus.Options{
		Profile: staticProfileSource{snap: hubstatus.ProfileSnapshot{
			Name:          limits.Lean,
			DisplayName:   caps.DisplayName(),
			DisplayKey:    caps.DisplayKey(),
			DiskClass:     limits.DiskSmall,
			MemoryBytes:   8 << 30,
			AutoName:      limits.Standard,
			Forced:        true,
			RestartNeeded: false,
			Caps:          caps,
		}},
		Memory: memSrc,
		Disk:   diskSrc,
		Queue: staticQueueSource{snap: hubstatus.QueueSnapshot{
			RunningCount:     1,
			QueuedCount:      4,
			Paused:           true,
			PausedBy:         "Alice",
			PausedAt:         now.Add(-10 * time.Minute).UnixMilli(),
			RunningJobID:     "job_01",
			RunningRoute:     "hub",
			P50WaitMs:        12000,
			P95WaitMs:        45000,
			NodesOnline:      2,
			NodesTotal:       3,
			HeavyJobsWaiting: 2,
		}},
		Window: staticWindowSource{snap: hubstatus.WindowSnapshot{
			Enabled:       true,
			Effective:     true,
			Active:        true,
			Manual:        true,
			ManualBy:      "Bob",
			ManualAt:      now.Add(-15 * time.Minute).UnixMilli(),
			Start:         "22:30",
			End:           "02:30",
			Days:          []string{"mon", "tue", "wed", "thu", "fri"},
			NextEndAt:     windowEnd,
			State:         v1.WindowState_WINDOW_STATE_ACTIVE,
			ConfigVersion: 4,
			DrainingTurns: 1,
		}},
		UPS: staticUPSSource{snap: hubstatus.UPSSnapshot{
			Present:     true,
			Name:        "APC Back-UPS 850",
			Source:      "battery",
			OnBattery:   true,
			Percent:     64,
			MinutesLeft: 18,
			State:       v1.UpsState_UPS_STATE_ON_BATTERY,
			Since:       now.Add(-2 * time.Minute).UnixMilli(),
		}},
		KillSwitch: staticKillSwitchSource{snap: hubstatus.KillSwitchSnapshot{
			On:                 true,
			Scope:              "project:prj_1",
			IncludeBuildIntake: true,
		}},
		Recovering: hubstatus.RecoveringFunc(func() bool { return false }),
		Alerts: staticAlertsSource{snap: hubstatus.AlertCountsSnapshot{
			Open:           5,
			Critical:       2,
			Warning:        2,
			Info:           1,
			Unacknowledged: 3,
		}},
		OnDuty: staticOnDutySource{snap: hubstatus.OnDutySnapshot{
			RosterConfigured: true,
			RosterState:      hubstatus.RosterStateOK,
			Primary:          &hubstatus.OnDutyPerson{MemberID: "mem_alice", Name: "Alice", Until: now.Add(12 * time.Hour).UnixMilli()},
			Backup:           &hubstatus.OnDutyPerson{MemberID: "mem_bob", Name: "Bob", Until: now.Add(12 * time.Hour).UnixMilli()},
		}},
		Runtime: staticRuntimeSource{snap: hubstatus.RuntimeSnapshot{
			HermesLive:    2,
			ExecutorsLive: 1,
			TurnsRunning:  3,
			BootID:        "boot_test",
			GuilddVersion: "1.2.3",
			StartedAt:     now.Add(-120 * time.Second),
		}},
		Now: func() time.Time { return now },
	})

	ctx := context.Background()
	resp := agg.GetHubStatusResponse(ctx)
	st := resp.GetStatus()

	// Verify V6 profile neutral display_name and forced flag.
	if st.GetProfile().GetDisplayName() != "8 GB baseline" || st.GetProfile().GetDisplayKey() != "hub.profile.chip.lean" || !st.GetProfile().GetForced() {
		t.Fatalf("unexpected profile: %+v", st.GetProfile())
	}

	// Verify priority ordering of all 5 server-side degraded reasons (never HUB_UNREACHABLE).
	wantOrder := []v1.DegradedKind{
		v1.DegradedKind_DEGRADED_KIND_ON_BATTERY,
		v1.DegradedKind_DEGRADED_KIND_MEMORY_PRESSURE,
		v1.DegradedKind_DEGRADED_KIND_DISK_LOW,
		v1.DegradedKind_DEGRADED_KIND_QUEUE_PAUSED,
		v1.DegradedKind_DEGRADED_KIND_WINDOW_ACTIVE,
	}
	if len(st.GetDegraded()) != len(wantOrder) {
		t.Fatalf("degraded len = %d, want %d: %+v", len(st.GetDegraded()), len(wantOrder), st.GetDegraded())
	}
	for i, want := range wantOrder {
		got := st.GetDegraded()[i]
		if got.GetKind() != want {
			t.Fatalf("degraded[%d] = %v, want %v", i, got.GetKind(), want)
		}
		if got.GetSince() <= 0 {
			t.Errorf("degraded[%d] (%v) missing since", i, want)
		}
		if got.GetParams()["what_to_do"] == "" {
			t.Errorf("degraded[%d] (%v) missing params[what_to_do]", i, want)
		}
	}

	// On battery carries minutes, pct, expected_until, and expected_duration_s.
	onBat := st.GetDegraded()[0]
	if onBat.GetExpectedDurationS() != 18*60 || onBat.GetParams()["minutes"] != "18" || onBat.GetParams()["what_to_do"] != hubstatus.WhatToDoOnBattery {
		t.Fatalf("unexpected on_battery degraded reason: %+v", onBat)
	}

	// Memory pressure has < 3 samples, so expected_duration_s MUST be absent (hubstatus.proto L57).
	memDeg := st.GetDegraded()[1]
	if memDeg.ExpectedDurationS != nil {
		t.Fatalf("memory expected_duration_s should be absent below 3 samples, got %d", memDeg.GetExpectedDurationS())
	}
	if memDeg.GetParams()["reasons"] != "pressure,swap" || memDeg.GetParams()["what_to_do"] != hubstatus.WhatToDoMemoryPressure {
		t.Fatalf("unexpected memory degraded params: %+v", memDeg.GetParams())
	}

	// Window carries live configured 22:30 / 02:30 (never hardcoded 01:00/05:00) and manual starter.
	winDeg := st.GetDegraded()[4]
	if winDeg.GetParams()["start"] != "22:30" || winDeg.GetParams()["end"] != "02:30" || winDeg.GetParams()["name"] != "Bob" {
		t.Fatalf("unexpected window degraded params: %+v", winDeg.GetParams())
	}
	if winDeg.GetExpectedUntil() != windowEnd {
		t.Fatalf("window expected_until = %d, want %d", winDeg.GetExpectedUntil(), windowEnd)
	}

	// With >= 3 critical episodes, memory pressure populates expected_duration_s.
	memSnap := memSrc.MemorySnapshot(ctx)
	memSnap.CriticalEpisodeSamples = 5
	memSnap.CriticalMedianSec = 95
	memSrc.Set(memSnap)
	st2 := agg.Snapshot(ctx)
	if st2.GetDegraded()[1].ExpectedDurationS == nil || st2.GetDegraded()[1].GetExpectedDurationS() != 95 {
		t.Fatalf("expected memory expected_duration_s=95 with 5 samples, got %+v", st2.GetDegraded()[1])
	}

	// Disk level 2 (80%) must NOT emit DISK_LOW degraded chip (Master Plan 21.12: >= 85% / LevelHoldBuilds).
	diskSrc.Set(hubstatus.DiskSnapshot{Class: limits.DiskSmall, Level: disk.Level2, UsedPercent: 81})
	st3 := agg.Snapshot(ctx)
	for _, r := range st3.GetDegraded() {
		if r.GetKind() == v1.DegradedKind_DEGRADED_KIND_DISK_LOW {
			t.Fatalf("unexpected DISK_LOW at disk Level2 (81%%)")
		}
	}

	// Verify P18 StatusStrip and runtime caps/uptime.
	if resp.GetStrip().GetProfileChipKey() != "hub.profile.chip.lean" ||
		resp.GetStrip().GetActiveAlerts() != 5 ||
		resp.GetStrip().GetUpsState() != v1.UpsState_UPS_STATE_ON_BATTERY ||
		resp.GetStrip().GetOnDuty().GetPrimary().GetName() != "Alice" ||
		resp.GetStrip().GetOnDuty().GetBackup().GetName() != "Bob" {
		t.Fatalf("unexpected P18 StatusStrip: %+v", resp.GetStrip())
	}
	if resp.GetTurnsCap() != int32(caps.AgentTurnsTotal()) || resp.GetUptimeS() != 120 || resp.GetBootId() != "boot_test" {
		t.Fatalf("unexpected runtime fields: turns_cap=%d uptime=%d boot=%s", resp.GetTurnsCap(), resp.GetUptimeS(), resp.GetBootId())
	}

	// Verify rich DetailsSnapshot carries queue p50/p95, nodes online, and swap wear warning.
	det := agg.Details(ctx)
	if det.Queue.P50WaitMs != 12000 || det.Queue.P95WaitMs != 45000 || det.Queue.NodesOnline != 2 || !det.Memory.SwapWearWarning {
		t.Fatalf("unexpected DetailsSnapshot: queue=%+v mem=%+v", det.Queue, det.Memory)
	}
}

func TestAggregatorAdminVsNonAdminRedactionAndAffectsMe(t *testing.T) {
	now := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)
	caps := limits.For(limits.Lean, limits.DiskNormal)

	agg := hubstatus.New(hubstatus.Options{
		Profile: staticProfileSource{snap: hubstatus.ProfileSnapshot{
			Name:        limits.Lean,
			DisplayName: caps.DisplayName(),
			DisplayKey:  caps.DisplayKey(),
			DiskClass:   limits.DiskNormal,
			MemoryBytes: 8 << 30,
			Forced:      true,
			Caps:        caps,
		}},
		Memory: &mutableMemSource{snap: hubstatus.MemorySnapshot{
			Level:                mempressure.LevelCritical,
			UsedBytes:            7 << 30,
			TotalBytes:           8 << 30,
			SwapUsedBytes:        3 << 30,
			CompressedBytes:      2 << 30,
			SwapWritesTodayBytes: 25 << 30,
			ChangedAt:            now,
		}},
		Disk: &mutableDiskSource{snap: hubstatus.DiskSnapshot{
			Level:       disk.Level3,
			UsedPercent: 91,
			FreeBytes:   20 << 30,
			ChangedAt:   now,
		}},
		Queue: staticQueueSource{snap: hubstatus.QueueSnapshot{
			Paused:   true,
			PausedBy: "AdminAlice",
			PausedAt: now.UnixMilli(),
		}},
		Window: staticWindowSource{snap: hubstatus.WindowSnapshot{
			Enabled:  true,
			Active:   true,
			Manual:   true,
			ManualBy: "LeadBob",
			Start:    "02:00",
			End:      "06:00",
			State:    v1.WindowState_WINDOW_STATE_ACTIVE,
		}},
		UPS: staticUPSSource{snap: hubstatus.UPSSnapshot{
			Present:     true,
			OnBattery:   true,
			Percent:     48,
			MinutesLeft: 12,
			State:       v1.UpsState_UPS_STATE_ON_BATTERY,
		}},
		Alerts: staticAlertsSource{snap: hubstatus.AlertCountsSnapshot{
			Open:           4,
			Critical:       1,
			Warning:        3,
			Unacknowledged: 2,
		}},
		OnDuty: staticOnDutySource{snap: hubstatus.OnDutySnapshot{
			RosterConfigured: true,
			RosterState:      hubstatus.RosterStateOK,
			Primary:          &hubstatus.OnDutyPerson{MemberID: "mem_pri", Name: "Primary Pat", Until: now.Add(time.Hour).UnixMilli()},
			Backup:           &hubstatus.OnDutyPerson{MemberID: "mem_bak", Name: "Backup Ben", Until: now.Add(time.Hour).UnixMilli()},
		}},
		MemberImpact: hubstatus.MemberImpactFunc(func(_ context.Context, memberID string) (hubstatus.MemberImpact, error) {
			switch memberID {
			case "mem_dev":
				return hubstatus.MemberImpact{HasWaitingCodingTurn: true, HasQueuedBuildJob: true}, nil
			case "mem_memwait":
				return hubstatus.MemberImpact{HasMemoryWaitingTurn: true}, nil
			default:
				return hubstatus.MemberImpact{}, nil
			}
		}),
		Now: func() time.Time { return now },
	})

	ctx := context.Background()

	// Admin receives full details.
	adminView := agg.SnapshotForMember(ctx, "mem_admin", true)
	if adminView.GetAlerts().GetOpen() != 4 ||
		adminView.GetMemory().GetSwapBytes() != 3<<30 ||
		adminView.GetDisk().GetUsedPercent() != 91 ||
		adminView.GetUps().GetPercent() != 48 ||
		adminView.GetOnDuty().GetPrimary().GetMemberId() != "mem_pri" ||
		adminView.GetOnDuty().GetBackup().GetName() != "Backup Ben" {
		t.Fatalf("admin should receive unredacted fields: %+v", adminView)
	}

	// Non-admin receives redacted fields + accurate per-member affects_me.
	devView := agg.SnapshotForMember(ctx, "mem_dev", false)
	if devView.GetAlerts() != nil {
		t.Fatalf("non-admin must not receive alerts: %+v", devView.GetAlerts())
	}
	if devView.GetMemory().GetPressure() != v1.MemoryPressure_MEMORY_PRESSURE_CRITICAL ||
		devView.GetMemory().GetUsedBytes() != 0 || devView.GetMemory().GetSwapBytes() != 0 || devView.GetMemory().GetSwapWritesTodayBytes() != 0 {
		t.Fatalf("non-admin memory must expose pressure only: %+v", devView.GetMemory())
	}
	if devView.GetDisk().GetLevel() != int32(disk.Level3) || devView.GetDisk().GetUsedPercent() != 0 || devView.GetDisk().GetFreeBytes() != 0 {
		t.Fatalf("non-admin disk must expose level only: %+v", devView.GetDisk())
	}
	if devView.GetProfile().GetDisplayName() != "8 GB baseline" || devView.GetProfile().GetMemoryBytes() != 0 || devView.GetProfile().GetForced() {
		t.Fatalf("non-admin profile must expose display identity only: %+v", devView.GetProfile())
	}
	if !devView.GetUps().GetOnBattery() || devView.GetUps().GetState() != v1.UpsState_UPS_STATE_ON_BATTERY || devView.GetUps().GetPercent() != 0 || devView.GetUps().GetPresent() {
		t.Fatalf("non-admin ups must expose on_battery & state only: %+v", devView.GetUps())
	}
	if devView.GetOnDuty().GetPrimary().GetName() != "Primary Pat" ||
		devView.GetOnDuty().GetPrimary().GetMemberId() != "" ||
		devView.GetOnDuty().GetPrimary().GetUntil() != 0 ||
		devView.GetOnDuty().GetBackup() != nil {
		t.Fatalf("non-admin on_duty must expose primary name only: %+v", devView.GetOnDuty())
	}
	if len(devView.GetAffectsMe()) != 2 ||
		devView.GetAffectsMe()[0] != v1.DegradedKind_DEGRADED_KIND_QUEUE_PAUSED ||
		devView.GetAffectsMe()[1] != v1.DegradedKind_DEGRADED_KIND_WINDOW_ACTIVE {
		t.Fatalf("mem_dev affects_me = %+v, want [QUEUE_PAUSED WINDOW_ACTIVE]", devView.GetAffectsMe())
	}

	memWaitView := agg.SnapshotForMember(ctx, "mem_memwait", false)
	if len(memWaitView.GetAffectsMe()) != 1 || memWaitView.GetAffectsMe()[0] != v1.DegradedKind_DEGRADED_KIND_MEMORY_PRESSURE {
		t.Fatalf("mem_memwait affects_me = %+v, want [MEMORY_PRESSURE]", memWaitView.GetAffectsMe())
	}

	idleView := agg.SnapshotForMember(ctx, "mem_idle", false)
	if len(idleView.GetAffectsMe()) != 0 {
		t.Fatalf("mem_idle affects_me = %+v, want empty", idleView.GetAffectsMe())
	}

	// No roster configured reports roster_state="none" and nil non-admin on_duty.
	noRosterAgg := hubstatus.New(hubstatus.Options{Now: func() time.Time { return now }})
	if det := noRosterAgg.Details(ctx); det.OnDuty.RosterState != hubstatus.RosterStateNone || det.Status.GetOnDuty().GetRosterConfigured() {
		t.Fatalf("unconfigured roster = %+v", det.OnDuty)
	}
	if nonAdminNone := noRosterAgg.SnapshotForMember(ctx, "mem_idle", false); nonAdminNone.GetOnDuty() != nil {
		t.Fatalf("non-admin unconfigured on_duty = %+v, want nil", nonAdminNone.GetOnDuty())
	}
}

func TestAggregatorRateLimit2sThrottleAndCoalescing(t *testing.T) {
	cur := time.Date(2026, 12, 13, 16, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return cur
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		cur = cur.Add(d)
		clockMu.Unlock()
	}

	memSrc := &mutableMemSource{snap: hubstatus.MemorySnapshot{Level: mempressure.LevelNormal}}
	bcast := &recordingBroadcaster{}

	agg := hubstatus.New(hubstatus.Options{
		Memory:               memSrc,
		Broadcaster:          bcast,
		MinBroadcastInterval: 2 * time.Second,
		Now:                  nowFn,
	})
	ctx := context.Background()

	// 1. Initial NotifyChange broadcasts immediately.
	if !agg.NotifyChange(ctx) || bcast.Count() != 1 {
		t.Fatalf("initial NotifyChange count=%d, want 1", bcast.Count())
	}

	// 2. Identical state does not broadcast again.
	advance(5 * time.Second)
	if agg.NotifyChange(ctx) || bcast.Count() != 1 {
		t.Fatalf("unchanged state should not broadcast; count=%d", bcast.Count())
	}

	// 3. Real state change after >= 2 s broadcasts immediately.
	memSrc.Set(hubstatus.MemorySnapshot{Level: mempressure.LevelWarn, ChangedAt: nowFn()})
	if !agg.NotifyChange(ctx) || bcast.Count() != 2 {
		t.Fatalf("state change after 5s should broadcast; count=%d", bcast.Count())
	}

	// 4. Rapid burst inside the 2 s rate-limit window is coalesced and NOT immediately broadcast.
	for i := 0; i < 4; i++ {
		advance(400 * time.Millisecond) // total +1.6s < 2.0s
		lvl := mempressure.LevelCritical
		if i%2 == 0 {
			lvl = mempressure.LevelNormal
		}
		memSrc.Set(hubstatus.MemorySnapshot{Level: lvl, ChangedAt: nowFn()})
		if agg.NotifyChange(ctx) {
			t.Fatalf("burst update %d inside 2s window should have been throttled", i)
		}
	}
	if bcast.Count() != 2 {
		t.Fatalf("count during 2s throttle window = %d, want 2", bcast.Count())
	}
	if agg.FlushPending(ctx) {
		t.Fatalf("FlushPending before 2s elapsed should not flush")
	}

	// 5. Once 2 s elapses, FlushPending delivers the latest coalesced state (Critical).
	advance(500 * time.Millisecond) // total +2.1s >= 2.0s
	if !agg.FlushPending(ctx) || bcast.Count() != 3 {
		t.Fatalf("FlushPending after 2s should flush once; count=%d", bcast.Count())
	}
	if bcast.Last().GetMemory().GetPressure() != v1.MemoryPressure_MEMORY_PRESSURE_CRITICAL {
		t.Fatalf("flushed status pressure = %v, want CRITICAL", bcast.Last().GetMemory().GetPressure())
	}
}

func TestStoreSourcesRealSQLite(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	nowMs := now.UnixMilli()

	sizes, err := store.SizesForProfile("lean")
	if err != nil {
		t.Fatalf("SizesForProfile: %v", err)
	}
	st, err := store.Open(ctx, store.Options{Path: filepath.Join(t.TempDir(), "guild.db")}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	err = st.Tx(ctx, func(w *store.Writer) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT INTO organization (id, name, kind, created_at) VALUES ('org_1', 'Acme', 'company', ?)`, []any{nowMs}},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_owner', 'ou_owner', 'Owner Lin', 'zh-Hans', 'active')`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_pri', 'ou_pri', 'Primary Alice', 'en', 'active')`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_bak', 'ou_bak', 'Backup Bob', 'en', 'active')`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_dev', 'ou_dev', 'Dev Carol', 'en', 'active')`, nil},
			{`INSERT INTO hub_owner (id, member_id, since) VALUES (1, 'mem_owner', ?)`, []any{nowMs}},
			{`INSERT INTO on_duty_roster (id, name, timezone, rotation, handoff_time, enabled, updated_at) VALUES ('odr_1', 'Default', 'UTC', 'weekly', '09:00', 1, ?)`, []any{nowMs}},
			{`INSERT INTO on_duty_slot (id, roster_id, member_id, kind, starts_at, ends_at) VALUES ('ods_1', 'odr_1', 'mem_pri', 'primary', ?, ?)`, []any{nowMs - 3600_000, nowMs + 3600_000}},
			{`INSERT INTO on_duty_slot (id, roster_id, member_id, kind, starts_at, ends_at) VALUES ('ods_2', 'odr_1', 'mem_bak', 'backup', ?, ?)`, []any{nowMs - 3600_000, nowMs + 3600_000}},
			// Alerts: 1 critical unacked, 1 warning acked, 1 resolved (ignored).
			{`INSERT INTO alert (id, kind, severity, source, subject_ref, title_key, created_at, last_seen_at, dedupe_key, count) VALUES ('alr_1', 'watchdog_restart', 'critical', 'C23', 'boot_1', 'alert.watchdog', ?, ?, 'k1', 2)`, []any{nowMs - 1000, nowMs}},
			{`INSERT INTO alert (id, kind, severity, source, subject_ref, title_key, created_at, last_seen_at, acked_by, acked_at, dedupe_key, count) VALUES ('alr_2', 'disk_threshold', 'warning', 'disk', 'hub', 'alert.disk', ?, ?, 'mem_pri', ?, 'k2', 1)`, []any{nowMs - 2000, nowMs, nowMs - 500}},
			{`INSERT INTO alert (id, kind, severity, source, subject_ref, title_key, created_at, last_seen_at, resolved_at, resolved_by, dedupe_key, count) VALUES ('alr_3', 'backup_failed', 'critical', 'C22', 'hub', 'alert.bak', ?, ?, ?, 'system', 'k3', 1)`, []any{nowMs - 3000, nowMs - 2000, nowMs - 1000}},
			// Build nodes: 1 online, 1 offline.
			{`INSERT INTO build_nodes (id, name, owner_member_id, os, state, created_at) VALUES ('nod_1', 'mac-1', 'mem_owner', 'macos', 'online', ?)`, []any{nowMs}},
			{`INSERT INTO build_nodes (id, name, owner_member_id, os, state, created_at) VALUES ('nod_2', 'mac-2', 'mem_owner', 'macos', 'offline', ?)`, []any{nowMs}},
			// Build jobs: 1 running, 1 queued heavy (window) for mem_dev, 4 historical jobs for p50/p95 wait.
			{`INSERT INTO build_job (id, kind, initiator_id, priority, state, enqueued_at, started_at, cmd, timeout_s, resource_class, route) VALUES ('job_run', 'compile', 'mem_owner', 'normal', 'Running', ?, ?, 'go build', 600, 'light', 'hub')`, []any{nowMs - 5000, nowMs - 4000}},
			{`INSERT INTO build_job (id, kind, initiator_id, priority, state, enqueued_at, cmd, timeout_s, resource_class, route, wait_reason) VALUES ('job_q1', 'ui-test', 'mem_dev', 'normal', 'Queued', ?, 'xcodebuild', 1800, 'heavy', 'window', 'heavy_window')`, []any{nowMs - 1000}},
			{`INSERT INTO build_job (id, kind, initiator_id, priority, state, enqueued_at, started_at, cmd, timeout_s) VALUES ('job_h1', 'test', 'mem_owner', 'normal', 'Succeeded', ?, ?, 'go test', 600)`, []any{nowMs - 60000, nowMs - 50000}}, // wait 10000ms
			{`INSERT INTO build_job (id, kind, initiator_id, priority, state, enqueued_at, started_at, cmd, timeout_s) VALUES ('job_h2', 'test', 'mem_owner', 'normal', 'Succeeded', ?, ?, 'go test', 600)`, []any{nowMs - 50000, nowMs - 30000}}, // wait 20000ms
			{`INSERT INTO build_job (id, kind, initiator_id, priority, state, enqueued_at, started_at, cmd, timeout_s) VALUES ('job_h3', 'test', 'mem_owner', 'normal', 'Succeeded', ?, ?, 'go test', 600)`, []any{nowMs - 40000, nowMs - 10000}}, // wait 30000ms
			// Waiting coding turn for mem_dev.
			{`INSERT INTO turn (id, thread_id, initiator_id, state, backend, started_at) VALUES ('trn_1', 'thr_1', 'mem_dev', 'Waiting', 'claude_code', ?)`, []any{nowMs}},
		}
		for _, s := range stmts {
			if _, err := w.ExecContext(ctx, s.q, s.args...); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed sqlite: %v", err)
	}

	src := &hubstatus.StoreSources{
		Store:         st,
		Now:           func() time.Time { return now },
		AdminsGroupID: "oc_admins",
	}

	alerts := src.AlertCounts(ctx)
	if alerts.Open != 2 || alerts.Critical != 1 || alerts.Warning != 1 || alerts.Unacknowledged != 1 {
		t.Fatalf("AlertCounts = %+v", alerts)
	}

	od := src.OnDutySnapshot(ctx)
	if !od.RosterConfigured || od.RosterState != hubstatus.RosterStateOK ||
		od.Primary == nil || od.Primary.Name != "Primary Alice" || od.Primary.FeishuOpenID != "ou_pri" ||
		od.Backup == nil || od.Backup.Name != "Backup Bob" {
		t.Fatalf("OnDutySnapshot = %+v", od)
	}

	q := src.QueueSnapshot(ctx)
	if q.RunningCount != 1 || q.QueuedCount != 1 || q.RunningJobID != "job_run" || q.HeavyJobsWaiting != 1 || q.NodesOnline != 1 || q.NodesTotal != 2 {
		t.Fatalf("QueueSnapshot = %+v", q)
	}
	if q.P50WaitMs != 10000 || q.P95WaitMs != 30000 {
		t.Fatalf("QueueSnapshot wait p50=%d p95=%d, want 10000 / 30000", q.P50WaitMs, q.P95WaitMs)
	}

	imp, err := src.MemberImpact(ctx, "mem_dev")
	if err != nil || !imp.HasWaitingCodingTurn || !imp.HasQueuedHeavyJob || !imp.HasQueuedBuildJob {
		t.Fatalf("MemberImpact(mem_dev) = %+v, err=%v", imp, err)
	}

	owner, err := src.HubOwner(ctx)
	if err != nil || owner.Name != "Owner Lin" {
		t.Fatalf("HubOwner = %+v, err=%v", owner, err)
	}
	openAlerts, err := src.OpenAlerts(ctx, 10)
	if err != nil || len(openAlerts) != 2 || openAlerts[0].Severity != "critical" {
		t.Fatalf("OpenAlerts = %+v, err=%v", openAlerts, err)
	}
}
