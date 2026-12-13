package testkit_test

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/oklog/ulid/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/alerts"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/disk"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/mempressure"
	"github.com/CodeByVoid/guildhall/backend/internal/nodes"
	"github.com/CodeByVoid/guildhall/backend/internal/onduty"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/procwatch"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

// ---------- Shared Chaos Helpers ----------

func openChaosStore(t *testing.T, prof limits.Name) (*store.Store, *audit.Log) {
	t.Helper()
	dir := t.TempDir()
	sizes, err := store.SizesForProfile(string(prof))
	if err != nil {
		t.Fatalf("store.SizesForProfile(%s): %v", prof, err)
	}
	caps := limits.For(prof, limits.DiskNormal)
	st, err := store.Open(context.Background(), store.Options{
		Path:    filepath.Join(dir, "chaos.db"),
		Readers: caps.SQLiteReaders(),
	}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	alog, err := audit.Open(st, audit.Options{Dir: filepath.Join(dir, "audit")})
	if err != nil {
		t.Fatalf("audit.Open: %v", err)
	}
	t.Cleanup(func() { _ = alog.Close() })
	return st, alog
}

func seedChaosOnDutyAndAlerts(
	t *testing.T,
	st *store.Store,
	alog *audit.Log,
	clk *testkit.FakeClock,
) (*alerts.Service, *policy.Engine) {
	t.Helper()
	ctx := context.Background()
	nowMs := clk.UnixMilli()

	err := st.Tx(ctx, func(w *store.Writer) error {
		for _, m := range []struct {
			id, name, role string
		}{
			{"mem_primary", "Primary OnDuty", "admin"},
			{"mem_backup", "Backup OnDuty", "admin"},
			{"mem_super", "Super Admin", "super_admin"},
		} {
			if _, err := w.ExecContext(ctx,
				`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES (?, ?, ?, 'en', 'active')`,
				m.id, "ou_"+m.id, m.name); err != nil {
				return err
			}
			if _, err := w.ExecContext(ctx,
				`INSERT INTO role_grant (member_id, role, scope, granted_by, at) VALUES (?, ?, 'all', 'system', ?)`,
				m.id, m.role, nowMs); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed chaos members: %v", err)
	}

	pol, err := policy.New(ctx, policy.Options{Store: st, Now: clk.Now})
	if err != nil {
		t.Fatalf("policy.New: %v", err)
	}

	odSvc, err := onduty.New(st, onduty.Config{}, onduty.Deps{
		Roles: onduty.NewPolicyRoleChecker(pol),
		Audit: onduty.NewAuditLogSink(alog),
		Now:   clk.Now,
	})
	if err != nil {
		t.Fatalf("onduty.New: %v", err)
	}
	if _, err := odSvc.SaveOnDutyRoster(ctx, onduty.SaveRosterInput{
		ActorID: "mem_super",
		Roster: onduty.Roster{
			Name:                   "Primary Ops Roster",
			Timezone:               "UTC",
			Rotation:               onduty.RotationWeekly,
			HandoffTime:            "09:00",
			Enabled:                true,
			WeeklyStartDate:        "2026-12-14",
			WeeklyPrimaryMemberIDs: []string{"mem_primary"},
			WeeklyBackupMemberIDs:  []string{"mem_backup"},
		},
	}); err != nil {
		t.Fatalf("SaveOnDutyRoster: %v", err)
	}

	alSvc, err := alerts.New(st, alerts.Config{}, alerts.Deps{
		OnDuty: alerts.NewOnDutyReader(odSvc),
		Roles:  alerts.NewPolicyRoleDirectory(pol),
		Audit:  alerts.NewAuditLogSink(alog),
		Now:    clk.Now,
	})
	if err != nil {
		t.Fatalf("alerts.New: %v", err)
	}
	return alSvc, pol
}

type chaosTokenVerifier map[string]identity.Session

func (v chaosTokenVerifier) VerifyAccessToken(_ context.Context, tok string) (identity.Session, error) {
	sess, ok := v[tok]
	if !ok {
		return identity.Session{}, errors.New("unknown token")
	}
	return sess, nil
}

func dialChaosWS(t *testing.T, wsURL, tok, devID string) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		Subprotocols: []string{stream.Subprotocol},
	})
	if err != nil {
		t.Fatalf("dial WS: %v", err)
	}
	c.SetReadLimit(4 << 20)
	t.Cleanup(func() { _ = c.Close(websocket.StatusNormalClosure, "cleanup") })

	hello, _ := proto.Marshal(&v1.ClientFrame{
		Frame: &v1.ClientFrame_Hello{
			Hello: &v1.Hello{
				AccessToken:     tok,
				DeviceId:        devID,
				ProtocolVersion: stream.ProtocolVersion,
				AppVersion:      "chaos-1.0",
			},
		},
	})
	if err := c.Write(ctx, websocket.MessageBinary, hello); err != nil {
		t.Fatalf("write Hello: %v", err)
	}
	_, raw, err := c.Read(ctx)
	if err != nil {
		t.Fatalf("read Welcome: %v", err)
	}
	var sf v1.ServerFrame
	if err := proto.Unmarshal(raw, &sf); err != nil || sf.GetWelcome() == nil {
		t.Fatalf("expected Welcome, got %+v err=%v", &sf, err)
	}
	return c
}

func chaosSubscribe(t *testing.T, c *websocket.Conn, topic string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sub, _ := proto.Marshal(&v1.ClientFrame{
		Frame: &v1.ClientFrame_Subscribe{
			Subscribe: &v1.Subscribe{Topic: topic, FromSeq: 0},
		},
	})
	if err := c.Write(ctx, websocket.MessageBinary, sub); err != nil {
		t.Fatalf("write Subscribe(%s): %v", topic, err)
	}
}

func readWSFrame(c *websocket.Conn, timeout time.Duration) (*v1.ServerFrame, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	_, raw, err := c.Read(ctx)
	if err != nil {
		return nil, err
	}
	var sf v1.ServerFrame
	if err := proto.Unmarshal(raw, &sf); err != nil {
		return nil, err
	}
	return &sf, nil
}

func appendChaosMsgEvent(t *testing.T, st *store.Store, topic, msgID, text string, seq int64) {
	t.Helper()
	raw, err := stream.EncodePayload("message.added", &v1.MessagePayload{
		Message: &v1.Message{
			Id:       msgID,
			ThreadId: strings.TrimPrefix(topic, "thread:"),
			Seq:      seq,
			Text:     text,
		},
	}, msgID)
	if err != nil {
		t.Fatalf("EncodePayload: %v", err)
	}
	if err := st.Tx(context.Background(), func(w *store.Writer) error {
		_, err := w.AppendEvent(context.Background(), topic, "message.added", raw)
		return err
	}); err != nil {
		t.Fatalf("AppendEvent(%s): %v", topic, err)
	}
}

// ---------- 1. Slow WS Consumer Overflow (4008 + Resync Recovery Without Stalling Fast Subscribers) ----------

func TestWP172Chaos_SlowWSConsumerOverflow4008AndResyncRecovery(t *testing.T) {
	st, _ := openChaosStore(t, limits.Lean)
	baseCaps := limits.For(limits.Lean, limits.DiskNormal)
	ver := chaosTokenVerifier{
		"tok_fast": {MemberID: "mem_fast", DeviceID: "dev_fast", ClientKind: identity.ClientKindMacOS},
		"tok_slow": {MemberID: "mem_slow", DeviceID: "dev_slow", ClientKind: identity.ClientKindIOS},
		"tok_dead": {MemberID: "mem_dead", DeviceID: "dev_dead", ClientKind: identity.ClientKindAndroid},
	}

	// Use real lean caps (512 KiB send buffer) for Part A, matching Master Plan Part 21.4.
	hub := stream.New(stream.Config{
		BootID:           "boot_chaos_ws",
		Caps:             baseCaps,
		Store:            st,
		Verifier:         ver,
		SlowResyncLimit:  3,
		SlowResyncWindow: 60 * time.Second,
		AllowAnyOrigin:   true,
	})
	defer func() { _ = hub.Close() }()

	ts := httptest.NewServer(hub.Handler())
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http")

	cFast := dialChaosWS(t, wsURL, "tok_fast", "dev_fast")
	chaosSubscribe(t, cFast, "thread:thr_flood")
	if sf, err := readWSFrame(cFast, 3*time.Second); err != nil || sf.GetSnapshot() == nil {
		t.Fatalf("fast snapshot: sf=%v err=%v", sf, err)
	}

	cSlow := dialChaosWS(t, wsURL, "tok_slow", "dev_slow")
	chaosSubscribe(t, cSlow, "thread:thr_flood")
	if sf, err := readWSFrame(cSlow, 3*time.Second); err != nil || sf.GetSnapshot() == nil {
		t.Fatalf("slow flood snapshot: sf=%v err=%v", sf, err)
	}
	chaosSubscribe(t, cSlow, "thread:thr_quiet")
	if sf, err := readWSFrame(cSlow, 3*time.Second); err != nil || sf.GetSnapshot() == nil {
		t.Fatalf("slow quiet snapshot: sf=%v err=%v", sf, err)
	}

	// Fast client drains continuously while we flood 140 × 32 KiB events (~4.5 MiB >> kernel TCP + 512 KiB lean buffer).
	const floodCount = 140
	fastDone := make(chan error, 1)
	go func() {
		for want := int64(1); want <= floodCount; want++ {
			sf, rerr := readWSFrame(cFast, 10*time.Second)
			if rerr != nil {
				fastDone <- fmt.Errorf("fast read %d: %w", want, rerr)
				return
			}
			ev := sf.GetEvent()
			if ev == nil || ev.GetSeq() != want {
				fastDone <- fmt.Errorf("fast got %T seq=%v, want seq=%d", sf.GetFrame(), ev.GetSeq(), want)
				return
			}
		}
		fastDone <- nil
	}()

	// Publish one healthy event on thr_quiet before flooding thr_flood.
	appendChaosMsgEvent(t, st, "thread:thr_quiet", "quiet_1", "healthy quiet message", 1)

	bigPayload := strings.Repeat("Z", 32*1024)
	for i := 1; i <= floodCount; i++ {
		appendChaosMsgEvent(t, st, "thread:thr_flood", fmt.Sprintf("fl_%03d", i), bigPayload, int64(i))
	}

	// 1. Fast subscriber MUST receive all 140 events gaplessly with zero stalling.
	if err := <-fastDone; err != nil {
		t.Fatalf("fast subscriber stalled or dropped: %v", err)
	}

	// 2. Slow subscriber MUST receive quiet event intact + Resync(slow_consumer) on thr_flood.
	var gotQuiet, gotResync bool
	deadline := time.Now().Add(8 * time.Second)
	for (!gotQuiet || !gotResync) && time.Now().Before(deadline) {
		sf, rerr := readWSFrame(cSlow, 2*time.Second)
		if rerr != nil {
			t.Fatalf("slow read before resync (quiet=%v resync=%v): %v", gotQuiet, gotResync, rerr)
		}
		switch f := sf.GetFrame().(type) {
		case *v1.ServerFrame_Event:
			if f.Event.GetTopic() == "thread:thr_quiet" && f.Event.GetSeq() == 1 {
				gotQuiet = true
			}
		case *v1.ServerFrame_Resync:
			if f.Resync.GetTopic() == "thread:thr_flood" && f.Resync.GetReason() == "slow_consumer" {
				gotResync = true
			}
		}
	}
	if !gotQuiet || !gotResync {
		t.Fatalf("expected quiet=%v and resync=%v, both must be true", gotQuiet, gotResync)
	}

	// Slow subscriber recovers cleanly via re-subscribe from_seq=0 -> Snapshot at seq == floodCount.
	chaosSubscribe(t, cSlow, "thread:thr_flood")
	var recovered bool
	for i := 0; i < 15; i++ {
		sf, rerr := readWSFrame(cSlow, 3*time.Second)
		if rerr != nil {
			t.Fatalf("slow recovery read: %v", rerr)
		}
		if snap := sf.GetSnapshot(); snap != nil && snap.GetTopic() == "thread:thr_flood" && snap.GetSeq() == floodCount {
			recovered = true
			break
		}
	}
	if !recovered {
		t.Fatalf("slow consumer did not recover Snapshot at seq=%d", floodCount)
	}

	// 3. Chronically stalled consumer (>3 resyncs in 60s) MUST be closed with code 4008 (CloseSlowConsumer).
	// Use a dedicated hub with 16 KiB send buffer override (still <= profile cap) so 4 topics overflow rapidly.
	tightCaps, refusals, err := limits.ApplyOverrides(baseCaps, map[string]string{
		"stream.send_buffer_bytes": "16KiB",
	})
	if err != nil || len(refusals) > 0 {
		t.Fatalf("ApplyOverrides(16KiB): err=%v refusals=%v", err, refusals)
	}
	hub4008 := stream.New(stream.Config{
		BootID:           "boot_chaos_4008",
		Caps:             tightCaps,
		Verifier:         ver,
		SlowResyncLimit:  3,
		SlowResyncWindow: 60 * time.Second,
		AllowAnyOrigin:   true,
	})
	defer func() { _ = hub4008.Close() }()
	ts4008 := httptest.NewServer(hub4008.Handler())
	defer ts4008.Close()
	ws4008URL := "ws" + strings.TrimPrefix(ts4008.URL, "http")

	cDead := dialChaosWS(t, ws4008URL, "tok_dead", "dev_dead")
	topics4008 := []string{"thread:thr_ov1", "thread:thr_ov2", "thread:thr_ov3", "thread:thr_ov4"}
	for _, top := range topics4008 {
		chaosSubscribe(t, cDead, top)
		if sf, err := readWSFrame(cDead, 3*time.Second); err != nil || sf.GetSnapshot() == nil {
			t.Fatalf("cDead snapshot %s: sf=%v err=%v", top, sf, err)
		}
	}
	overflowPayload := strings.Repeat("Q", 12*1024)
	for round := 0; round < 50; round++ {
		for _, top := range topics4008 {
			_ = hub4008.Publish(context.Background(), top, "message.added", &v1.MessagePayload{
				Message: &v1.Message{
					Id:       fmt.Sprintf("%s_%02d", top, round),
					ThreadId: strings.TrimPrefix(top, "thread:"),
					Text:     overflowPayload,
				},
			})
		}
	}
	var closeStatus websocket.StatusCode
	closeDeadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(closeDeadline) {
		_, rerr := readWSFrame(cDead, 2*time.Second)
		if rerr != nil {
			closeStatus = websocket.CloseStatus(rerr)
			break
		}
	}
	if closeStatus != stream.CloseSlowConsumer {
		t.Fatalf("chronically slow consumer close status = %v, want %v (4008)", closeStatus, stream.CloseSlowConsumer)
	}

	// Fast subscriber on the primary hub is STILL live and receives event floodCount+1 cleanly!
	appendChaosMsgEvent(t, st, "thread:thr_flood", "fl_after_4008", "still healthy", floodCount+1)
	sf, err := readWSFrame(cFast, 3*time.Second)
	if err != nil || sf.GetEvent() == nil || sf.GetEvent().GetSeq() != floodCount+1 {
		t.Fatalf("fast client after 4008 close: sf=%v err=%v", sf, err)
	}
}

// ---------- 2. Disk Threshold Crossings (70/80/85/90/95%) -> Holds/Stops + disk_threshold Alerts ----------

type chaosDiskAlertSink struct {
	svc *alerts.Service
}

func (s chaosDiskAlertSink) Raise(ctx context.Context, a disk.Alert) error {
	sev := alerts.SeverityWarning
	if a.Severity == "critical" {
		sev = alerts.SeverityCritical
	}
	_, err := s.svc.Raise(ctx, alerts.RaiseInput{
		Kind:       alerts.KindDiskThreshold,
		Severity:   sev,
		SubjectRef: "hub:disk",
		DedupeKey:  a.DedupeKey,
		Detail:     a.Detail,
	})
	return err
}

func (s chaosDiskAlertSink) Clear(ctx context.Context, dedupeKey string) error {
	_, _, err := s.svc.Clear(ctx, dedupeKey)
	return err
}

type stepDiskSampler struct {
	mu      sync.Mutex
	usedPct float64
	now     func() time.Time
}

func (s *stepDiskSampler) SetPercent(pct float64) {
	s.mu.Lock()
	s.usedPct = pct
	s.mu.Unlock()
}

func (s *stepDiskSampler) Sample(_ context.Context, path string) (disk.Sample, error) {
	s.mu.Lock()
	pct := s.usedPct
	s.mu.Unlock()
	const total uint64 = 500 * 1024 * 1024 * 1024
	used := uint64(float64(total) * (pct / 100.0))
	return disk.Sample{
		At:         s.now(),
		Path:       path,
		TotalBytes: total,
		UsedBytes:  used,
		FreeBytes:  total - used,
	}, nil
}

func TestWP172Chaos_DiskThresholdCrossings70To95AndAlerts(t *testing.T) {
	ctx := context.Background()
	clk := testkit.NewClock(time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC))
	st, alog := openChaosStore(t, limits.Lean)
	alSvc, _ := seedChaosOnDutyAndAlerts(t, st, alog, clk)

	sampler := &stepDiskSampler{usedPct: 50, now: clk.Now}
	var transitions []disk.Level
	mon, err := disk.New(disk.Options{
		Path:            t.TempDir(),
		Sampler:         sampler,
		Now:             clk.Now,
		AlertClearAfter: 30 * time.Minute,
		Alerts:          chaosDiskAlertSink{svc: alSvc},
		OnTransition: func(tr disk.Transition) {
			transitions = append(transitions, tr.To)
		},
	})
	if err != nil {
		t.Fatalf("disk.New: %v", err)
	}

	// Step through 50% -> 72% (L1) -> 82% (L2 warning) -> 86% (hold builds) -> 91% (L3 critical) -> 96% (stop all).
	steps := []struct {
		pct             float64
		wantLevel       disk.Level
		wantAllowBuild  bool
		wantAllowWrite  bool
		wantAllowAnyTrn bool
	}{
		{50, disk.LevelNormal, true, true, true},
		{72, disk.Level1, true, true, true},
		{82, disk.Level2, true, true, true},
		{86, disk.LevelHoldBuilds, false, true, true},
		{91, disk.Level3, false, false, true},
		{96, disk.LevelStop, false, false, false},
	}

	for _, sc := range steps {
		sampler.SetPercent(sc.pct)
		status, serr := mon.CheckNow(ctx)
		if serr != nil {
			t.Fatalf("disk.CheckNow(%.0f%%): %v", sc.pct, serr)
		}
		if status.Level != sc.wantLevel {
			t.Fatalf("at %.0f%% level = %v, want %v", sc.pct, status.Level, sc.wantLevel)
		}
		if got := (mon.AllowBuildStart(false) == nil); got != sc.wantAllowBuild {
			t.Fatalf("at %.0f%% AllowBuildStart=%v, want %v", sc.pct, got, sc.wantAllowBuild)
		}
		if got := (mon.AllowTurnStart(true) == nil); got != sc.wantAllowWrite {
			t.Fatalf("at %.0f%% AllowTurnStart(write)=%v, want %v", sc.pct, got, sc.wantAllowWrite)
		}
		if got := (mon.AllowTurnStart(false) == nil); got != sc.wantAllowAnyTrn {
			t.Fatalf("at %.0f%% AllowTurnStart(read)=%v, want %v", sc.pct, got, sc.wantAllowAnyTrn)
		}
		clk.Advance(1 * time.Minute)
	}

	// Verify exactly ONE deduplicated open `disk_threshold` alert exists (escalated to critical, routed to mem_primary).
	listRes, err := alSvc.ListAlerts(ctx, "mem_super", alerts.ListFilter{
		State: alerts.StateOpen,
		Kinds: []string{alerts.KindDiskThreshold},
	})
	if err != nil {
		t.Fatalf("ListAlerts: %v", err)
	}
	if len(listRes.Alerts) != 1 {
		t.Fatalf("expected exactly 1 deduplicated disk_threshold alert, got %d: %+v", len(listRes.Alerts), listRes.Alerts)
	}
	al := listRes.Alerts[0]
	if al.Severity != alerts.SeverityCritical {
		t.Fatalf("disk_threshold alert severity = %q, want critical", al.Severity)
	}
	if al.RoutedTo != "mem_primary" {
		t.Fatalf("disk_threshold alert routed_to = %q, want mem_primary", al.RoutedTo)
	}
	if al.Count < 2 {
		t.Fatalf("expected repeated threshold crossings to increment count >= 2, got %d", al.Count)
	}

	// Unacknowledged critical alert escalates from mem_primary -> mem_backup after 10 min (WP-182).
	clk.Advance(11 * time.Minute)
	escRes, err := alSvc.TickEscalations(ctx)
	if err != nil {
		t.Fatalf("TickEscalations: %v", err)
	}
	if len(escRes.Escalated) < 1 {
		t.Fatalf("expected unacknowledged critical disk_threshold alert to escalate, got %+v", escRes)
	}
	escAl, err := alSvc.GetAlert(ctx, al.ID)
	if err != nil {
		t.Fatalf("GetAlert: %v", err)
	}
	if escAl.EscalationLevel < 1 {
		t.Fatalf("expected escalation level >= 1, got %d", escAl.EscalationLevel)
	}

	// Drop disk usage back to 55% and hold > 30 min -> clears alert & restores builds/turns.
	sampler.SetPercent(55)
	if _, err := mon.CheckNow(ctx); err != nil {
		t.Fatalf("disk.CheckNow(55%%): %v", err)
	}
	clk.Advance(31 * time.Minute)
	if _, err := mon.CheckNow(ctx); err != nil {
		t.Fatalf("disk.CheckNow(55%% +31m): %v", err)
	}
	if mon.AllowBuildStart(false) != nil || mon.AllowTurnStart(false) != nil {
		t.Fatalf("expected builds and turns unblocked after recovery")
	}
	openCount, err := alSvc.OpenAlertCount(ctx)
	if err != nil || openCount != 0 {
		t.Fatalf("expected 0 open alerts after disk recovery, got %d (err=%v)", openCount, err)
	}
}

// ---------- 3. Memory Pressure Warn -> Critical -> Recovery ----------

type chaosTurnCtrl struct {
	mu      sync.Mutex
	level   mempressure.Level
	paused  bool
	waitKey string
}

func (c *chaosTurnCtrl) SetMemoryGuard(level mempressure.Level, _ int64) {
	c.mu.Lock()
	c.level = level
	c.paused = level >= mempressure.LevelCritical
	c.mu.Unlock()
}

func (c *chaosTurnCtrl) OnTurnsPaused(_ context.Context, info mempressure.MemoryWaitInfo) {
	c.mu.Lock()
	c.waitKey = info.Key
	c.mu.Unlock()
}

type chaosReporterCtrl struct {
	mu      sync.Mutex
	blocked bool
}

func (c *chaosReporterCtrl) SetMemoryGuardBlocked(_ context.Context, blocked bool) error {
	c.mu.Lock()
	c.blocked = blocked
	c.mu.Unlock()
	return nil
}

type chaosBuildCtrl struct {
	mu   sync.Mutex
	held bool
}

func (c *chaosBuildCtrl) SetMemoryGuard(_ context.Context, active bool) error {
	c.mu.Lock()
	c.held = active
	c.mu.Unlock()
	return nil
}

type chaosIdleStopper struct {
	mgr *procwatch.LifecycleManager
}

func (s chaosIdleStopper) StopIdleExecutors(ctx context.Context) int {
	return s.mgr.StopIdleExecutors(ctx)
}

func TestWP172Chaos_MemoryPressureWarnCriticalRecovery(t *testing.T) {
	ctx := context.Background()
	clk := testkit.NewClock(time.Date(2026, 12, 14, 11, 0, 0, 0, time.UTC))
	caps := limits.For(limits.Lean, limits.DiskNormal)
	st, alog := openChaosStore(t, limits.Lean)
	alSvc, _ := seedChaosOnDutyAndAlerts(t, st, alog, clk)

	pwMgr, err := procwatch.NewLifecycleManager(procwatch.LifecycleOptions{Caps: caps, Now: clk.Now})
	if err != nil {
		t.Fatalf("procwatch.NewLifecycleManager: %v", err)
	}
	var idleStopped bool
	if _, err := pwMgr.Register(procwatch.ExecutorSpec{
		ID:       "exec_idle_claude",
		Kind:     adapters.KindClaudeCode,
		ThreadID: "thr_idle",
		PID:      4242,
		Hibernate: func(context.Context) error {
			idleStopped = true
			return nil
		},
	}); err != nil {
		t.Fatalf("register idle executor: %v", err)
	}

	turnCtrl := &chaosTurnCtrl{}
	repCtrl := &chaosReporterCtrl{}
	bldCtrl := &chaosBuildCtrl{}

	guard, err := mempressure.New(mempressure.Options{
		Caps:           caps,
		Now:            clk.Now,
		NormalHold:     30 * time.Second,
		CritAlertAfter: 60 * time.Second,
		Alerts:         alerts.NewMemPressureSink(alSvc),
	})
	if err != nil {
		t.Fatalf("mempressure.New: %v", err)
	}
	ctrl := mempressure.NewActionController(guard, mempressure.ActionOptions{
		IdleExecutors: chaosIdleStopper{mgr: pwMgr},
		BuildQueue:    bldCtrl,
		Turns:         turnCtrl,
		Reporters:     repCtrl,
		Alerts:        alerts.NewMemPressureSink(alSvc),
		OnTurnPaused:  turnCtrl,
		Now:           clk.Now,
	})
	guard.AttachActions(ctrl)

	// 1. Normal baseline.
	st0 := guard.Evaluate(ctx, mempressure.Sample{
		At:            clk.Now(),
		Pressure:      mempressure.PressureNormal,
		SwapUsedBytes: 256 << 20,
	})
	if st0.Level != mempressure.LevelNormal {
		t.Fatalf("baseline level = %v, want Normal", st0.Level)
	}

	// 2. Push into Warn (lean swap > 1.5 GiB) -> stops idle executor, blocks reporters, holds builds; turns still allowed.
	clk.Advance(5 * time.Second)
	stWarn := guard.Evaluate(ctx, mempressure.Sample{
		At:            clk.Now(),
		Pressure:      mempressure.PressureWarn,
		SwapUsedBytes: 2 * 1024 * 1024 * 1024, // 2 GiB > 1.5 GiB warn threshold
	})
	if stWarn.Level != mempressure.LevelWarn {
		t.Fatalf("warn level = %v, want Warn", stWarn.Level)
	}
	if !idleStopped {
		t.Fatalf("expected Warn to stop idle executor immediately")
	}
	if !repCtrl.blocked || !bldCtrl.held {
		t.Fatalf("expected Warn to block reporters (%v) and hold builds (%v)", repCtrl.blocked, bldCtrl.held)
	}
	if turnCtrl.paused {
		t.Fatalf("Warn must NOT pause member turns")
	}

	// 3. Push into Critical (swap > 3 GiB) -> pauses new turns with V6 turn.wait.memory + raises hub_memory_pressure alert.
	clk.Advance(5 * time.Second)
	stCrit := guard.Evaluate(ctx, mempressure.Sample{
		At:            clk.Now(),
		Pressure:      mempressure.PressureCritical,
		SwapUsedBytes: 3500 * 1024 * 1024, // > 3 GiB critical threshold
	})
	if stCrit.Level != mempressure.LevelCritical {
		t.Fatalf("critical level = %v, want Critical", stCrit.Level)
	}
	waitInfo, err := ctrl.AllowTurnStart()
	if !errors.Is(err, mempressure.ErrMemoryGuard) || waitInfo == nil || waitInfo.Key != "turn.wait.memory" {
		t.Fatalf("AllowTurnStart during Critical = (%+v, %v), want ErrMemoryGuard + turn.wait.memory", waitInfo, err)
	}
	if !turnCtrl.paused || turnCtrl.waitKey != "turn.wait.memory" {
		t.Fatalf("expected Critical to pause new turns with turn.wait.memory, got paused=%v key=%q",
			turnCtrl.paused, turnCtrl.waitKey)
	}

	// Hold critical for 65s to guarantee guard alert timer fires too, then verify hub_memory_pressure alert in DB.
	clk.Advance(65 * time.Second)
	guard.Evaluate(ctx, mempressure.Sample{
		At:            clk.Now(),
		Pressure:      mempressure.PressureCritical,
		SwapUsedBytes: 3500 * 1024 * 1024,
	})
	listRes, err := alSvc.ListAlerts(ctx, "mem_super", alerts.ListFilter{
		State: alerts.StateOpen,
		Kinds: []string{alerts.KindHubMemoryPressure},
	})
	if err != nil {
		t.Fatalf("ListAlerts(hub_memory_pressure): %v", err)
	}
	if len(listRes.Alerts) != 1 || listRes.Alerts[0].Severity != alerts.SeverityCritical {
		t.Fatalf("expected 1 open critical hub_memory_pressure alert, got %+v", listRes.Alerts)
	}

	// 4. Recovery: normal sample starts 30s hysteresis; still held at +15s, fully recovered at +35s!
	clk.Advance(5 * time.Second)
	guard.Evaluate(ctx, mempressure.Sample{At: clk.Now(), Pressure: mempressure.PressureNormal, SwapUsedBytes: 200 << 20})
	clk.Advance(15 * time.Second)
	stMid := guard.Evaluate(ctx, mempressure.Sample{At: clk.Now(), Pressure: mempressure.PressureNormal, SwapUsedBytes: 200 << 20})
	if stMid.Level == mempressure.LevelNormal {
		t.Fatalf("hysteresis violated: recovered before 30s hold elapsed")
	}
	clk.Advance(20 * time.Second)
	stRec := guard.Evaluate(ctx, mempressure.Sample{At: clk.Now(), Pressure: mempressure.PressureNormal, SwapUsedBytes: 200 << 20})
	if stRec.Level != mempressure.LevelNormal {
		t.Fatalf("expected recovery to Normal after 35s, got %v", stRec.Level)
	}
	if turnCtrl.paused || repCtrl.blocked || bldCtrl.held {
		t.Fatalf("expected all holds released after recovery: turns=%v rep=%v bld=%v",
			turnCtrl.paused, repCtrl.blocked, bldCtrl.held)
	}
	openCount, err := alSvc.OpenAlertCount(ctx)
	if err != nil || openCount != 0 {
		t.Fatalf("expected hub_memory_pressure alert cleared on recovery, open=%d err=%v", openCount, err)
	}
}

// ---------- 4. Build Node Abrupt Disconnect Mid-Job (30s Offline, 120s Interrupted, Pinned node_offline Alert) ----------

type chaosNodeCallbacks struct {
	mu          sync.Mutex
	interrupted []string
}

func (c *chaosNodeCallbacks) recordInterrupted(jobID string) {
	c.mu.Lock()
	c.interrupted = append(c.interrupted, jobID)
	c.mu.Unlock()
}

func (c *chaosNodeCallbacks) interruptedCopy() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.interrupted...)
}

type chaosNodeRoles struct{}

func (chaosNodeRoles) HasRole(_ context.Context, memberID string, _ identity.Role, _ string) (bool, error) {
	return memberID == "mem_super" || memberID == "mem_primary", nil
}

func TestWP172Chaos_BuildNodeAbruptDisconnectMidJobAndPinnedAlert(t *testing.T) {
	ctx := context.Background()
	clk := testkit.NewClock(time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC))
	st, alog := openChaosStore(t, limits.Lean)
	alSvc, _ := seedChaosOnDutyAndAlerts(t, st, alog, clk)

	masterKey := make([]byte, 32)
	if _, err := rand.Read(masterKey); err != nil {
		t.Fatal(err)
	}
	secStore, err := secrets.Open(ctx, secrets.Options{
		Dir:      filepath.Join(t.TempDir(), "secrets"),
		Keychain: secrets.NewMemoryKeychainProvider(masterKey),
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("secrets.Open: %v", err)
	}
	blobStore, err := blob.Open(st, blob.Config{Root: filepath.Join(t.TempDir(), "blobs")})
	if err != nil {
		t.Fatalf("blob.Open: %v", err)
	}

	var pinnedCount atomic.Int32
	cbs := &chaosNodeCallbacks{}
	mgr, err := nodes.New(ctx, nodes.Config{
		ListenAddr:           "127.0.0.1:0",
		BundleDir:            filepath.Join(t.TempDir(), "bundles"),
		LivenessTickInterval: -1,
	}, nodes.Deps{
		Store:   st,
		Secrets: secStore,
		Blobs:   blobStore,
		Audit:   nodes.AuditLogAdapter{Log: alog},
		Alerts:  alerts.NewNodesRaiser(alSvc),
		Jobs: nodes.JobCallbackFuncs{
			Interrupted: func(_ context.Context, jobID, _, _ string) error {
				cbs.recordInterrupted(jobID)
				return nil
			},
		},
		Roles: chaosNodeRoles{},
		PinnedJobCounter: nodes.PinnedJobCounterFunc(func(_ context.Context, _ string) (int, error) {
			return int(pinnedCount.Load()), nil
		}),
		Now: clk.Now,
	})
	if err != nil {
		t.Fatalf("nodes.New: %v", err)
	}
	if err := mgr.Start(ctx); err != nil {
		t.Fatalf("nodes.Start: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close(context.Background()) })

	created, err := mgr.CreateBuildNode(ctx, "mem_super", &v1.CreateBuildNodeTokenRequest{
		Name: "Chaos Mac Node",
		Os:   v1.NodeOs_NODE_OS_MACOS,
	})
	if err != nil {
		t.Fatalf("CreateBuildNode: %v", err)
	}
	creds, err := nodes.EnrollNode(ctx, mgr.BaseURL(), mgr.HubPin(), nodes.RegisterRequest{
		Token: created.GetOneTimeToken(),
		Name:  "Chaos Mac Node",
		OS:    nodes.OSMacOS,
		Arch:  "arm64",
	}, clk.Now)
	if err != nil {
		t.Fatalf("EnrollNode: %v", err)
	}

	// 1. Verify 30s heartbeat timeout marks node offline.
	fn1 := testkit.NewFakeNode(testkit.FakeNodeConfig{
		NodeID:       creds.NodeID,
		Name:         "Chaos Mac Node",
		Capabilities: []string{"xcode:27.2"},
		ReadyKinds:   []v1.JobKind{v1.JobKind_JOB_KIND_COMPILE},
		Clock:        clk.Now,
	})
	if err := fn1.Connect(ctx, mgr.WebSocketURL(), creds.TLSConfig(clk.Now)); err != nil {
		t.Fatalf("fn1.Connect: %v", err)
	}
	waitUntilChaos(t, 3*time.Second, "node online", func() bool {
		rec, rerr := mgr.GetNodeRecord(ctx, creds.NodeID)
		return rerr == nil && rec.State == nodes.StateOnline
	})
	clk.Advance(31 * time.Second)
	if err := mgr.EvaluateLiveness(ctx); err != nil {
		t.Fatalf("EvaluateLiveness(31s): %v", err)
	}
	rec, _ := mgr.GetNodeRecord(ctx, creds.NodeID)
	if rec.State != nodes.StateOffline {
		t.Fatalf("at 31s without heartbeat state = %q, want offline", rec.State)
	}
	fn1.Disconnect()

	// 2. Reconnect, start job, abrupt disconnect mid-job -> 120s grace -> Interrupted!
	fn2 := testkit.NewFakeNode(testkit.FakeNodeConfig{
		NodeID:       creds.NodeID,
		Name:         "Chaos Mac Node",
		Capabilities: []string{"xcode:27.2"},
		ReadyKinds:   []v1.JobKind{v1.JobKind_JOB_KIND_COMPILE},
		Clock:        clk.Now,
	})
	fn2.SetDefaultPlan(testkit.FakeNodeJobPlan{
		LogChunks:    []string{"compiling step 1\n", "compiling step 2\n"},
		ChunkDelay:   10 * time.Millisecond,
		DisconnectAt: 1, // abrupt TCP/WS drop mid-job
	})
	if err := fn2.Connect(ctx, mgr.WebSocketURL(), creds.TLSConfig(clk.Now)); err != nil {
		t.Fatalf("fn2.Connect: %v", err)
	}
	waitUntilChaos(t, 3*time.Second, "node back online", func() bool {
		rec, rerr := mgr.GetNodeRecord(ctx, creds.NodeID)
		return rerr == nil && rec.State == nodes.StateOnline
	})

	disp, err := mgr.DispatchJob(ctx, creds.NodeID, nodes.DispatchRequest{
		JobID:    "job_chaos_mid_01",
		Kind:     buildq.KindCompile,
		Requires: []string{"xcode:27.2"},
	})
	if err != nil {
		t.Fatalf("DispatchJob: %v", err)
	}
	waitUntilChaos(t, 3*time.Second, "node offline on abrupt disconnect", func() bool {
		rec, rerr := mgr.GetNodeRecord(ctx, creds.NodeID)
		return rerr == nil && rec.State == nodes.StateOffline
	})
	fn2.Disconnect()

	// At +115s: still within 120s grace window.
	clk.Advance(115 * time.Second)
	if err := mgr.EvaluateLiveness(ctx); err != nil {
		t.Fatalf("EvaluateLiveness(115s): %v", err)
	}
	if len(cbs.interruptedCopy()) != 0 {
		t.Fatalf("job should NOT be interrupted at +115s, got %v", cbs.interruptedCopy())
	}

	// At +121s (>120s): job marked Interrupted via OnJobInterrupted!
	clk.Advance(6 * time.Second)
	if err := mgr.EvaluateLiveness(ctx); err != nil {
		t.Fatalf("EvaluateLiveness(121s): %v", err)
	}
	select {
	case comp := <-disp.Done:
		if !comp.Interrupted || comp.EndReason != nodes.ReasonNodeOffline {
			t.Fatalf("expected Interrupted/node_offline, got %+v", comp)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Interrupted completion after 120s grace")
	}
	if got := cbs.interruptedCopy(); len(got) != 1 || got[0] != "job_chaos_mid_01" {
		t.Fatalf("OnJobInterrupted = %v, want [job_chaos_mid_01]", got)
	}

	// 3. Pinned jobs queued + offline > 5 minutes -> raises `node_offline` alert via alerts.Service!
	pinnedCount.Store(2)
	clk.Advance(4 * time.Minute) // total offline > 5 minutes
	if err := mgr.EvaluateLiveness(ctx); err != nil {
		t.Fatalf("EvaluateLiveness(>5m): %v", err)
	}
	alRes, err := alSvc.ListAlerts(ctx, "mem_super", alerts.ListFilter{
		State: alerts.StateOpen,
		Kinds: []string{alerts.KindNodeOffline},
	})
	if err != nil {
		t.Fatalf("ListAlerts(node_offline): %v", err)
	}
	if len(alRes.Alerts) != 1 || alRes.Alerts[0].RoutedTo != "mem_primary" {
		t.Fatalf("expected 1 open node_offline alert routed to mem_primary, got %+v", alRes.Alerts)
	}
}

// ---------- 5. Outbox Downstream 5xx / Timeout -> Uncertain (NEVER Auto-Replayed) ----------

func TestWP172Chaos_OutboxDownstream5xxTimeoutUncertainNeverAutoReplayed(t *testing.T) {
	ctx := context.Background()
	clk := testkit.NewClock(time.Date(2026, 12, 14, 13, 0, 0, 0, time.UTC))
	st, alog := openChaosStore(t, limits.Lean)
	blobStore, err := blob.Open(st, blob.Config{Root: filepath.Join(t.TempDir(), "blobs")})
	if err != nil {
		t.Fatalf("blob.Open: %v", err)
	}

	// Case A: Downstream 5xx / timeout after request left host -> Uncertain (never retried!).
	var execCalls atomic.Int32
	reg := outbox.DefaultRegistry()
	if err := reg.RegisterExecutor(outbox.KindFeishuMessagePost, outbox.ExecutorFunc(func(_ context.Context, _ outbox.ExecRequest) (outbox.ExecResult, error) {
		execCalls.Add(1)
		// Ambiguous downstream 504 gateway timeout after HTTP request sent.
		return outbox.ExecResult{}, &outbox.UncertainError{Err: &outbox.HTTPStatusError{StatusCode: 504, Body: "gateway timeout after write"}}
	})); err != nil {
		t.Fatalf("RegisterExecutor: %v", err)
	}

	eng, err := outbox.New(st, outbox.Config{
		Caps:      limits.For(limits.Lean, limits.DiskNormal),
		Registry:  reg,
		BlobStore: blobStore,
		Audit:     outbox.NewAuditSink(alog),
		Now:       clk.Now,
	})
	if err != nil {
		t.Fatalf("outbox.New: %v", err)
	}

	var seTimeout outbox.SideEffect
	if err := st.Tx(ctx, func(w *store.Writer) error {
		var perr error
		seTimeout, perr = eng.Plan(ctx, w, outbox.PlanRequest{
			Kind:           outbox.KindFeishuMessagePost,
			Target:         "chat:oc_chaos_1",
			Payload:        []byte(`{"text":"Chaos post"}`),
			IdemKey:        "idem_chaos_post_1",
			ManualDispatch: true,
		})
		return perr
	}); err != nil {
		t.Fatalf("Plan seTimeout: %v", err)
	}

	afterExec, err := eng.Execute(ctx, seTimeout.ID)
	if !errors.Is(err, outbox.ErrUncertain) {
		t.Fatalf("Execute(seTimeout) err = %v, want errors.Is(outbox.ErrUncertain)", err)
	}
	if afterExec.State != outbox.StateUncertain {
		t.Fatalf("state after downstream 504 timeout = %q, want Uncertain", afterExec.State)
	}
	if execCalls.Load() != 1 {
		t.Fatalf("ambiguous downstream timeout MUST NOT auto-retry, got %d calls", execCalls.Load())
	}

	// Case B: Crash mid-Executing -> restart Recovery marks Uncertain and worker pool NEVER auto-replays!
	var seCrash outbox.SideEffect
	if err := st.Tx(ctx, func(w *store.Writer) error {
		var perr error
		seCrash, perr = eng.Plan(ctx, w, outbox.PlanRequest{
			Kind:           outbox.KindFeishuMessagePost,
			Target:         "chat:oc_chaos_2",
			Payload:        []byte(`{"text":"Crash mid-exec post"}`),
			IdemKey:        "idem_chaos_crash_1",
			ManualDispatch: true,
		})
		return perr
	}); err != nil {
		t.Fatalf("Plan seCrash: %v", err)
	}
	if _, err := eng.BeginExecute(ctx, seCrash.ID); err != nil {
		t.Fatalf("BeginExecute(seCrash): %v", err)
	}

	// Simulate fresh guildd boot after SIGKILL with a new Engine and fresh call counter.
	var replayCalls atomic.Int32
	reg2 := outbox.DefaultRegistry()
	if err := reg2.RegisterExecutor(outbox.KindFeishuMessagePost, outbox.ExecutorFunc(func(_ context.Context, _ outbox.ExecRequest) (outbox.ExecResult, error) {
		replayCalls.Add(1)
		return outbox.ExecResult{Summary: "should never run automatically"}, nil
	})); err != nil {
		t.Fatalf("RegisterExecutor2: %v", err)
	}
	eng2, err := outbox.New(st, outbox.Config{
		Caps:      limits.For(limits.Lean, limits.DiskNormal),
		Registry:  reg2,
		BlobStore: blobStore,
		Audit:     outbox.NewAuditSink(alog),
		Now:       clk.Now,
	})
	if err != nil {
		t.Fatalf("outbox.New(restart): %v", err)
	}
	recovered, err := eng2.RecoverExecuting(ctx)
	if err != nil {
		t.Fatalf("RecoverExecuting: %v", err)
	}
	if len(recovered) != 1 || recovered[0].ID != seCrash.ID || recovered[0].State != outbox.StateUncertain {
		t.Fatalf("RecoverExecuting = %+v, want [id=%s Uncertain]", recovered, seCrash.ID)
	}

	// Start worker pool and wait briefly — Uncertain rows MUST NEVER auto-replay!
	if err := eng2.Start(ctx); err != nil {
		t.Fatalf("eng2.Start: %v", err)
	}
	time.Sleep(120 * time.Millisecond)
	eng2.Stop()

	if replayCalls.Load() != 0 {
		t.Fatalf("outbox auto-replayed Uncertain row after crash! calls=%d", replayCalls.Load())
	}

	// Target remains blocked until human explicitly resolves via ResolveSideEffect.
	res, err := eng2.ResolveSideEffect(ctx, seCrash.ID, outbox.ActionDiscard, "mem_alice", "verified not created on GitHub")
	if err != nil || res.SideEffect.State != outbox.StateDiscarded {
		t.Fatalf("ResolveSideEffect(Discard) = (%+v, %v)", res, err)
	}

	rep, err := audit.Verify(ctx, st)
	if err != nil || !rep.OK {
		t.Fatalf("audit.Verify after outbox chaos: ok=%v err=%v", rep.OK, err)
	}
}

// ---------- 6. Concurrent SQLite Writer Contention Under High Load (Zero SQLITE_BUSY) ----------

func TestWP172Chaos_ConcurrentSQLiteWriterContentionZeroBusy(t *testing.T) {
	ctx := context.Background()
	st, alog := openChaosStore(t, limits.Lean)

	const (
		numWriters   = 24
		opsPerWriter = 25
		numReaders   = 12
		readsPerRead = 40
		numTopics    = 6
	)

	var (
		wg          sync.WaitGroup
		writeErrs   atomic.Int64
		readErrs    atomic.Int64
		busyErrs    atomic.Int64
		firstErrMu  sync.Mutex
		firstErrStr string
	)
	recordErr := func(err error, isWrite bool) {
		if isWrite {
			writeErrs.Add(1)
		} else {
			readErrs.Add(1)
		}
		if strings.Contains(strings.ToUpper(err.Error()), "BUSY") || strings.Contains(strings.ToUpper(err.Error()), "LOCKED") {
			busyErrs.Add(1)
		}
		firstErrMu.Lock()
		if firstErrStr == "" {
			firstErrStr = err.Error()
		}
		firstErrMu.Unlock()
	}

	// Launch 24 concurrent writers appending topic events + hash-chained audit rows simultaneously.
	for wIdx := 0; wIdx < numWriters; wIdx++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			topic := fmt.Sprintf("thread:thr_contention_%d", id%numTopics)
			for i := 0; i < opsPerWriter; i++ {
				err := st.Tx(ctx, func(w *store.Writer) error {
					payload := fmt.Sprintf(`{"writer":%d,"iter":%d}`, id, i)
					if _, err := w.AppendEvent(ctx, topic, "chaos.ping", []byte(payload)); err != nil {
						return err
					}
					if i%2 == 0 {
						if _, err := alog.AppendTx(ctx, w, audit.Entry{
							Actor:  fmt.Sprintf("mem_w_%02d", id),
							Action: "chaos.write",
							Target: topic,
							Details: map[string]any{
								"writer": id,
								"iter":   i,
								"ulid":   ulid.Make().String(),
							},
						}); err != nil {
							return err
						}
					}
					return nil
				})
				if err != nil {
					recordErr(err, true)
				}
			}
		}(wIdx)
	}

	// Launch 12 concurrent readers querying event & audit tables continuously during peak writes.
	for rIdx := 0; rIdx < numReaders; rIdx++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			topic := fmt.Sprintf("thread:thr_contention_%d", id%numTopics)
			for i := 0; i < readsPerRead; i++ {
				err := st.Read(ctx, func(r *store.Reader) error {
					var cnt int
					if err := r.QueryRowContext(ctx, `SELECT COUNT(*) FROM event WHERE topic = ?`, topic).Scan(&cnt); err != nil {
						return err
					}
					var aCnt int
					return r.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit`).Scan(&aCnt)
				})
				if err != nil {
					recordErr(err, false)
				}
			}
		}(rIdx)
	}

	wg.Wait()

	if busyErrs.Load() > 0 || writeErrs.Load() > 0 || readErrs.Load() > 0 {
		t.Fatalf("SQLite contention errors: busy=%d write=%d read=%d first=%q",
			busyErrs.Load(), writeErrs.Load(), readErrs.Load(), firstErrStr)
	}

	// Verify strictly gapless monotonic seqs 1..expectedPerTopic for every topic.
	expectedPerTopic := (numWriters / numTopics) * opsPerWriter
	for ti := 0; ti < numTopics; ti++ {
		topic := fmt.Sprintf("thread:thr_contention_%d", ti)
		var seqs []int64
		if err := st.Read(ctx, func(r *store.Reader) error {
			rows, err := r.QueryContext(ctx, `SELECT seq FROM event WHERE topic = ? ORDER BY seq ASC`, topic)
			if err != nil {
				return err
			}
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				var s int64
				if err := rows.Scan(&s); err != nil {
					return err
				}
				seqs = append(seqs, s)
			}
			return rows.Err()
		}); err != nil {
			t.Fatalf("query seqs for %s: %v", topic, err)
		}
		if len(seqs) != expectedPerTopic {
			t.Fatalf("topic %s event count = %d, want %d", topic, len(seqs), expectedPerTopic)
		}
		for idx, s := range seqs {
			if s != int64(idx+1) {
				t.Fatalf("topic %s seq gap at index %d: got %d, want %d", topic, idx, s, idx+1)
			}
		}
	}

	// Verify 100% SHA-256 audit hash chain integrity across all concurrently written audit rows.
	vrep, err := audit.Verify(ctx, st)
	if err != nil || !vrep.OK || vrep.Checked == 0 {
		t.Fatalf("audit.Verify after contention: ok=%v checked=%d err=%v", vrep.OK, vrep.Checked, err)
	}
}

func waitUntilChaos(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for: %s", timeout, desc)
}
