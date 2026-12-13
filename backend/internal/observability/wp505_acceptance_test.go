package observability_test

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/alerts"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/observability"
	"github.com/CodeByVoid/guildhall/backend/internal/onduty"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

func setupObsHarness(t *testing.T, start time.Time) (*store.Store, *alerts.Service, *metrics.Registry, *testkit.FakeClock) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	clk := testkit.NewClock(start)

	st, err := store.Open(ctx, store.Options{
		Path:           filepath.Join(dir, "guild.db"),
		CacheSizeBytes: 8 << 20,
		Now:            clk.Now,
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	aud, err := audit.Open(st, audit.Options{
		Dir:          filepath.Join(dir, "audit"),
		SegmentFsync: -1,
		Now:          clk.Now,
	})
	if err != nil {
		t.Fatalf("open audit: %v", err)
	}
	t.Cleanup(func() { _ = aud.Close() })

	pol, err := policy.New(ctx, policy.Options{Store: st, Now: clk.Now})
	if err != nil {
		t.Fatalf("policy.New: %v", err)
	}

	nowMs := clk.UnixMilli()
	err = st.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `
			INSERT INTO member (id, feishu_open_id, name, status, language) VALUES
			  ('mem_primary', 'ou_primary', 'Primary OnDuty', 'active', 'en'),
			  ('mem_admin1',  'ou_admin1',  'Hub Admin',      'active', 'en')`); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `
			INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES
			  ('mem_primary', 'developer',   'all', 'init', ?, 'seed'),
			  ('mem_admin1',  'super_admin', 'all', 'init', ?, 'seed')`, nowMs, nowMs); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `INSERT INTO hub_owner (id, member_id, since) VALUES (1, 'mem_admin1', ?)`, nowMs); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed db: %v", err)
	}

	odSvc, err := onduty.New(st, onduty.Config{HubLocation: time.UTC}, onduty.Deps{
		Roles: onduty.NewPolicyRoleChecker(pol),
		Audit: onduty.NewAuditLogSink(aud),
		Now:   clk.Now,
	})
	if err != nil {
		t.Fatalf("onduty.New: %v", err)
	}
	if _, err := odSvc.SaveOnDutyRoster(ctx, onduty.SaveRosterInput{
		ActorID:    "mem_admin1",
		ClientKind: string(identity.ClientKindMacOS),
		Roster: onduty.Roster{
			Name:                   "Ops On-Duty",
			Timezone:               "UTC",
			Rotation:               onduty.RotationWeekly,
			HandoffTime:            "09:00",
			Enabled:                true,
			WeeklyStartDate:        start.AddDate(0, 0, -1).Format("2006-01-02"),
			WeeklyPrimaryMemberIDs: []string{"mem_primary"},
			WeeklyBackupMemberIDs:  []string{"mem_admin1"},
		},
	}); err != nil {
		t.Fatalf("SaveOnDutyRoster: %v", err)
	}

	alSvc, err := alerts.New(st, alerts.Config{}, alerts.Deps{
		OnDuty: alerts.NewOnDutyReader(odSvc),
		Roles:  alerts.NewPolicyRoleDirectory(pol),
		Audit:  alerts.NewAuditLogSink(aud),
		Now:    clk.Now,
	})
	if err != nil {
		t.Fatalf("alerts.New: %v", err)
	}

	reg := metrics.NewRegistry(metrics.Options{BootID: "boot_wp505"})
	return st, alSvc, reg, clk
}

// TestWP505AcceptanceGuardCriticalRaisesMemoryPressureAndRecords24hSpike verifies Dev Plan §22.8 WP-505:
// forcing guard critical raises 1 `hub_memory_pressure` alert to the on-duty person through
// alerts.Service and records the spike in the 24h series + Prometheus exposition text.
func TestWP505AcceptanceGuardCriticalRaisesMemoryPressureAndRecords24hSpike(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 12, 14, 14, 0, 0, 0, time.UTC)
	st, alSvc, reg, clk := setupObsHarness(t, start)

	svc, err := observability.New(observability.Deps{
		Store:      st,
		Alerts:     observability.NewAlertsAdapter(alSvc),
		MetricsReg: reg,
		Now:        clk.Now,
	})
	if err != nil {
		t.Fatalf("observability.New: %v", err)
	}
	if err := svc.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}

	// 1. Record 2 baseline normal samples.
	for i := 0; i < 2; i++ {
		out, err := svc.RecordAndEvaluate(ctx, observability.Sample{
			QueueWaitP50Ms:        1200,
			QueueWaitP95Ms:        4500,
			MemoryPressure:        observability.PressureNormal,
			SwapUsedBytes:         256 << 20,
			CompressedMemoryBytes: 512 << 20,
			TurnLatencyP50Ms:      300,
			TurnLatencyP95Ms:      900,
			FanoutLatencyMs:       12,
			DiskUsedPercent:       45.0,
			NodeStates:            []observability.NodeSnapshot{{NodeID: "nod_1", Name: "mac-node-1", State: "online"}},
		})
		if err != nil {
			t.Fatalf("normal sample %d: %v", i, err)
		}
		if len(out.RaisedKeys) != 0 {
			t.Fatalf("expected 0 alerts on normal sample, got %v", out.RaisedKeys)
		}
		clk.Advance(time.Minute)
	}

	// 2. Force memory guard CRITICAL spike!
	spikeTime := clk.UnixMilli()
	out, err := svc.RecordAndEvaluate(ctx, observability.Sample{
		QueueWaitP50Ms:        3000,
		QueueWaitP95Ms:        8000,
		MemoryPressure:        observability.PressureCritical,
		SwapUsedBytes:         4 << 30,
		CompressedMemoryBytes: 3 << 30,
		TurnLatencyP50Ms:      800,
		TurnLatencyP95Ms:      2400,
		FanoutLatencyMs:       35,
		DiskUsedPercent:       46.0,
		NodeStates:            []observability.NodeSnapshot{{NodeID: "nod_1", Name: "mac-node-1", State: "online"}},
	})
	if err != nil {
		t.Fatalf("critical sample: %v", err)
	}
	if len(out.RaisedKeys) != 1 || out.RaisedKeys[0] != "obs:hub_memory_pressure" {
		t.Fatalf("expected 1 raised memory pressure alert, got %+v", out)
	}

	// Verify alert exists in alerts.Service, severity critical, routed to on-duty primary!
	list, err := alSvc.ListAlerts(ctx, "mem_admin1", alerts.ListFilter{State: alerts.StateOpen})
	if err != nil {
		t.Fatalf("ListAlerts: %v", err)
	}
	if len(list.Alerts) != 1 {
		t.Fatalf("expected 1 open alert, got %d: %+v", len(list.Alerts), list.Alerts)
	}
	al := list.Alerts[0]
	if al.Kind != alerts.KindHubMemoryPressure || al.Severity != alerts.SeverityCritical || al.RoutedTo != "mem_primary" {
		t.Fatalf("unexpected alert: %+v", al)
	}

	// Verify 24h series shows the spike!
	series24h := svc.QuerySeries(observability.Window24h)
	if len(series24h.Samples) != 3 {
		t.Fatalf("expected 3 samples in 24h series, got %d", len(series24h.Samples))
	}
	if series24h.Summary.PeakMemoryPressure != observability.PressureCritical || series24h.Summary.CriticalSpikeCount != 1 {
		t.Fatalf("expected critical spike in 24h summary, got %+v", series24h.Summary)
	}
	if series24h.Samples[2].TimestampMs != spikeTime || series24h.Samples[2].MemoryPressure != observability.PressureCritical {
		t.Fatalf("expected spike sample at %d, got %+v", spikeTime, series24h.Samples[2])
	}

	// Verify Prometheus text exposition includes all WP-505 metrics.
	var buf bytes.Buffer
	if err := reg.WriteText(&buf); err != nil {
		t.Fatalf("WriteText: %v", err)
	}
	promText := buf.String()
	for _, metricName := range []string{
		"guildhall_obs_queue_wait_p95_seconds",
		"guildhall_obs_memory_pressure_level 2",
		"guildhall_obs_swap_used_bytes",
		"guildhall_obs_compressed_memory_bytes",
		"guildhall_obs_turn_latency_p95_seconds",
		"guildhall_obs_fanout_latency_ms",
		"guildhall_obs_node_state",
	} {
		if !strings.Contains(promText, metricName) {
			t.Fatalf("Prometheus output missing %q:\n%s", metricName, promText)
		}
	}
}

func TestWP505AllAlertRulesAnd7dWindowRetention(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	st, alSvc, reg, clk := setupObsHarness(t, start)

	svc, err := observability.New(observability.Deps{
		Store:      st,
		Alerts:     observability.NewAlertsAdapter(alSvc),
		MetricsReg: reg,
		Now:        clk.Now,
	})
	if err != nil {
		t.Fatalf("observability.New: %v", err)
	}

	// Sample 3 days ago (visible in 7d window, excluded from 24h window).
	if _, err := svc.RecordAndEvaluate(ctx, observability.Sample{
		MemoryPressure:  observability.PressureNormal,
		DiskUsedPercent: 50.0,
	}); err != nil {
		t.Fatalf("old sample: %v", err)
	}

	// Advance 3 days -> trigger disk >= 85%, node offline > 10m, queue p95 > 15m simultaneously!
	clk.Advance(72 * time.Hour)
	out, err := svc.RecordAndEvaluate(ctx, observability.Sample{
		MemoryPressure:  observability.PressureNormal,
		DiskUsedPercent: 88.5,
		QueueWaitP95Ms:  int64((16 * time.Minute).Milliseconds()),
		NodeStates: []observability.NodeSnapshot{
			{NodeID: "nod_win", Name: "win-builder", State: "offline", OfflineFor: 12 * time.Minute},
		},
	})
	if err != nil {
		t.Fatalf("multi-rule sample: %v", err)
	}
	if len(out.RaisedKeys) != 3 {
		t.Fatalf("expected 3 raised alerts (disk, node_offline, queue_wait_high), got %v", out.RaisedKeys)
	}

	// Verify 24h has 1 point while 7d has 2 points.
	s24 := svc.QuerySeries(observability.Window24h)
	s7d := svc.QuerySeries(observability.Window7d)
	if len(s24.Samples) != 1 || len(s7d.Samples) != 2 {
		t.Fatalf("expected 24h=1 and 7d=2 samples, got 24h=%d 7d=%d", len(s24.Samples), len(s7d.Samples))
	}

	// Recovery clears all 3 alerts.
	clk.Advance(5 * time.Minute)
	recOut, err := svc.RecordAndEvaluate(ctx, observability.Sample{
		MemoryPressure:  observability.PressureNormal,
		DiskUsedPercent: 60.0,
		QueueWaitP95Ms:  1000,
		NodeStates: []observability.NodeSnapshot{
			{NodeID: "nod_win", Name: "win-builder", State: "online"},
		},
	})
	if err != nil {
		t.Fatalf("recovery sample: %v", err)
	}
	if len(recOut.ClearedKeys) != 3 {
		t.Fatalf("expected 3 cleared alerts on recovery, got %v", recOut.ClearedKeys)
	}
}
