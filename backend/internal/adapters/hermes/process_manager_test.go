package hermes_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters/hermes"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{now: start.UTC()}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type fakeLauncher struct {
	mu          sync.Mutex
	started     []hermes.ProcessStartSpec
	stopped     []hermes.ProcessKey
	failNext    int
	failErr     error
	startDelay  time.Duration
	handlerFunc func(spec hermes.ProcessStartSpec) http.Handler
}

func (f *fakeLauncher) Start(ctx context.Context, spec hermes.ProcessStartSpec) (hermes.RunningProcess, error) {
	if f.startDelay > 0 {
		select {
		case <-time.After(f.startDelay):
		case <-ctx.Done():
			return hermes.RunningProcess{}, ctx.Err()
		}
	}
	f.mu.Lock()
	if f.failNext > 0 {
		f.failNext--
		err := f.failErr
		if err == nil {
			err = errors.New("simulated launch failure")
		}
		f.mu.Unlock()
		return hermes.RunningProcess{}, err
	}
	f.started = append(f.started, spec)
	hfn := f.handlerFunc
	f.mu.Unlock()

	var handler http.Handler
	if hfn != nil {
		handler = hfn(spec)
	} else {
		mux := http.NewServeMux()
		mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		})
		handler = mux
	}
	srv := httptest.NewServer(handler)
	var stopOnce sync.Once
	return hermes.RunningProcess{
		Endpoint: srv.URL,
		PID:      10000 + spec.Port,
		Stop: func(_ context.Context) error {
			stopOnce.Do(func() {
				srv.Close()
				f.mu.Lock()
				f.stopped = append(f.stopped, spec.Key)
				f.mu.Unlock()
			})
			return nil
		},
	}, nil
}

func (f *fakeLauncher) stoppedKeys() []hermes.ProcessKey {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]hermes.ProcessKey, len(f.stopped))
	copy(out, f.stopped)
	return out
}

func (f *fakeLauncher) startCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.started)
}

type recordingAudit struct {
	mu     sync.Mutex
	events []hermes.AuditEvent
}

func (r *recordingAudit) Record(_ context.Context, ev hermes.AuditEvent) error {
	r.mu.Lock()
	r.events = append(r.events, ev)
	r.mu.Unlock()
	return nil
}

type recordingAlerts struct {
	mu     sync.Mutex
	alerts []hermes.Alert
}

func (r *recordingAlerts) Raise(_ context.Context, a hermes.Alert) error {
	r.mu.Lock()
	r.alerts = append(r.alerts, a)
	r.mu.Unlock()
	return nil
}

func newTestProcessManager(t *testing.T, caps limits.Caps, clk *fakeClock, launcher hermes.ProcessLauncher) (*hermes.ProcessManager, *recordingAudit, *recordingAlerts) {
	t.Helper()
	profilesDir, plistTmpl := repoOpsPaths(t)
	aud := &recordingAudit{}
	al := &recordingAlerts{}
	pm := hermes.NewProcessManager(hermes.ProcessManagerConfig{
		Caps:               caps,
		TemplatesDir:       profilesDir,
		HomesBaseDir:       t.TempDir(),
		PlistTemplatePath:  plistTmpl,
		Launcher:           launcher,
		HealthPollInterval: 5 * time.Millisecond,
		HealthStartTimeout: 2 * time.Second,
		ReaperInterval:     20 * time.Millisecond,
		Audit:              aud,
		Alerts:             al,
		Now:                clk.Now,
	})
	t.Cleanup(func() {
		_ = pm.Close(context.Background())
	})
	return pm, aud, al
}

func TestProcessManagerLeanLRUEvictionAndPorts(t *testing.T) {
	// WP-020 Acceptance: on lean (Caps.HermesProcesses() == 2), starting a 3rd Hermes process
	// stops the least recently used idle process, with ports allocated strictly from 8640–8659.
	clk := newFakeClock(time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC))
	launcher := &fakeLauncher{}
	caps := limits.For(limits.Lean, limits.DiskNormal)
	if caps.HermesProcesses() != 2 {
		t.Fatalf("expected lean HermesProcesses=2, got %d", caps.HermesProcesses())
	}
	pm, aud, _ := newTestProcessManager(t, caps, clk, launcher)
	ctx := context.Background()

	// Start process 1: coordinator:org1 at t=0.
	p1, err := pm.EnsureProcess(ctx, hermes.EnsureProcessRequest{Profile: hermes.ProfileCoordinator, OrgID: "org1"})
	if err != nil {
		t.Fatalf("start p1: %v", err)
	}
	if p1.Port < hermes.PortMin || p1.Port > hermes.PortMax {
		t.Fatalf("p1 port %d outside %d-%d", p1.Port, hermes.PortMin, hermes.PortMax)
	}

	// Start process 2: coder:org1 at t+1m.
	clk.Advance(time.Minute)
	p2, err := pm.EnsureProcess(ctx, hermes.EnsureProcessRequest{Profile: hermes.ProfileCoder, OrgID: "org1"})
	if err != nil {
		t.Fatalf("start p2: %v", err)
	}
	if p2.Port == p1.Port || p2.Port < hermes.PortMin || p2.Port > hermes.PortMax {
		t.Fatalf("unexpected p2 port %d (p1=%d)", p2.Port, p1.Port)
	}

	// Touch p1 at t+2m so p2 becomes the least recently used!
	clk.Advance(time.Minute)
	p1Again, err := pm.EnsureProcess(ctx, hermes.EnsureProcessRequest{Profile: hermes.ProfileCoordinator, OrgID: "org1"})
	if err != nil {
		t.Fatalf("touch p1: %v", err)
	}
	if p1Again.Port != p1.Port {
		t.Fatalf("expected p1 reused on port %d, got %d", p1.Port, p1Again.Port)
	}

	// Start process 3: reporter:org1 at t+3m -> must evict p2 (coder:org1, LRU) and keep p1 alive.
	clk.Advance(time.Minute)
	p3, err := pm.EnsureProcess(ctx, hermes.EnsureProcessRequest{Profile: hermes.ProfileReporter, OrgID: "org1"})
	if err != nil {
		t.Fatalf("start p3: %v", err)
	}
	if p3.Port < hermes.PortMin || p3.Port > hermes.PortMax {
		t.Fatalf("p3 port %d outside range", p3.Port)
	}

	stopped := launcher.stoppedKeys()
	if len(stopped) != 1 || stopped[0] != (hermes.ProcessKey{Profile: hermes.ProfileCoder, OrgID: "org1"}) {
		t.Fatalf("expected LRU coder:org1 evicted, got stopped=%v", stopped)
	}
	snap := pm.Snapshot()
	if len(snap) != 2 {
		t.Fatalf("expected 2 live processes on lean, got %d: %+v", len(snap), snap)
	}

	// Verify audit recorded backend.process_stopped with reason="lru".
	foundLRU := false
	for _, ev := range aud.events {
		if ev.Action == "backend.process_stopped" && ev.Details["reason"] == "lru" && ev.Target == "coder:org1" {
			foundLRU = true
		}
	}
	if !foundLRU {
		t.Fatalf("expected backend.process_stopped(lru) audit event, got %+v", aud.events)
	}
}

func TestProcessManagerCapOverrideAndPlusCap6(t *testing.T) {
	ctx := context.Background()

	t.Run("ApplyOverrides_lowers_cap_to_2", func(t *testing.T) {
		base := limits.For(limits.Standard, limits.DiskNormal)
		overridden, refusals, err := limits.ApplyOverrides(base, map[string]string{
			"caps.hermes_processes": "2",
		})
		if err != nil || len(refusals) != 0 {
			t.Fatalf("ApplyOverrides: err=%v refusals=%v", err, refusals)
		}
		if overridden.HermesProcesses() != 2 {
			t.Fatalf("expected overridden HermesProcesses=2, got %d", overridden.HermesProcesses())
		}

		clk := newFakeClock(time.Date(2026, 12, 13, 11, 0, 0, 0, time.UTC))
		launcher := &fakeLauncher{}
		pm, _, _ := newTestProcessManager(t, overridden, clk, launcher)

		for i, org := range []string{"org1", "org2", "org3"} {
			clk.Advance(time.Second)
			if _, err := pm.EnsureProcess(ctx, hermes.EnsureProcessRequest{
				Profile: hermes.ProfileCoordinator,
				OrgID:   org,
			}); err != nil {
				t.Fatalf("EnsureProcess(%d %s): %v", i, org, err)
			}
		}
		if got := len(pm.Snapshot()); got != 2 {
			t.Fatalf("expected 2 live processes with cap override 2, got %d", got)
		}
		stopped := launcher.stoppedKeys()
		if len(stopped) != 1 || stopped[0].OrgID != "org1" {
			t.Fatalf("expected org1 evicted as LRU, got %v", stopped)
		}
	})

	t.Run("Plus_cap_6_evicts_7th", func(t *testing.T) {
		caps := limits.For(limits.Plus, limits.DiskNormal)
		if caps.HermesProcesses() != 6 {
			t.Fatalf("expected plus HermesProcesses=6, got %d", caps.HermesProcesses())
		}
		clk := newFakeClock(time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC))
		launcher := &fakeLauncher{}
		pm, _, _ := newTestProcessManager(t, caps, clk, launcher)

		for i := 1; i <= 6; i++ {
			clk.Advance(time.Second)
			if _, err := pm.EnsureProcess(ctx, hermes.EnsureProcessRequest{
				Profile: hermes.ProfileCoordinator,
				OrgID:   fmt.Sprintf("org%d", i),
			}); err != nil {
				t.Fatalf("start org%d: %v", i, err)
			}
		}
		if len(launcher.stoppedKeys()) != 0 || len(pm.Snapshot()) != 6 {
			t.Fatalf("expected 6 live and 0 stopped before cap+1, got live=%d stopped=%d", len(pm.Snapshot()), len(launcher.stoppedKeys()))
		}

		// Starting process 7 (cap + 1) evicts org1 (LRU).
		clk.Advance(time.Second)
		if _, err := pm.EnsureProcess(ctx, hermes.EnsureProcessRequest{
			Profile: hermes.ProfileCoordinator,
			OrgID:   "org7",
		}); err != nil {
			t.Fatalf("start org7: %v", err)
		}
		if len(pm.Snapshot()) != 6 {
			t.Fatalf("expected 6 live processes after cap+1, got %d", len(pm.Snapshot()))
		}
		stopped := launcher.stoppedKeys()
		if len(stopped) != 1 || stopped[0].OrgID != "org1" {
			t.Fatalf("expected org1 evicted on 7th start, got %v", stopped)
		}
	})
}

func TestProcessManagerNeverEvictsRunningTurns(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 13, 13, 0, 0, 0, time.UTC))
	launcher := &fakeLauncher{}
	pm, _, _ := newTestProcessManager(t, limits.For(limits.Lean, limits.DiskNormal), clk, launcher)
	ctx := context.Background()

	// Pin active runs on both lean slots.
	h1, err := pm.AcquireProcessForRun(ctx, hermes.EnsureProcessRequest{Profile: hermes.ProfileCoordinator, OrgID: "org1"})
	if err != nil {
		t.Fatalf("acquire h1: %v", err)
	}
	clk.Advance(time.Second)
	h2, err := pm.AcquireProcessForRun(ctx, hermes.EnsureProcessRequest{Profile: hermes.ProfileCoder, OrgID: "org1"})
	if err != nil {
		t.Fatalf("acquire h2: %v", err)
	}

	// Attempting to start a 3rd process must fail with ErrProfileLimit and MUST NOT kill h1 or h2.
	clk.Advance(time.Second)
	_, err = pm.EnsureProcess(ctx, hermes.EnsureProcessRequest{Profile: hermes.ProfileReporter, OrgID: "org1"})
	if !errors.Is(err, adapters.ErrProfileLimit) {
		t.Fatalf("expected ErrProfileLimit when all live processes are busy, got %v", err)
	}
	if len(launcher.stoppedKeys()) != 0 {
		t.Fatalf("running turns must NEVER be evicted, got stopped=%v", launcher.stoppedKeys())
	}

	// Releasing h1 allows starting the 3rd process, evicting only the now-idle h1.
	pm.ReleaseRun(ctx, h1.Key)
	clk.Advance(time.Second)
	if _, err := pm.EnsureProcess(ctx, hermes.EnsureProcessRequest{Profile: hermes.ProfileReporter, OrgID: "org1"}); err != nil {
		t.Fatalf("start 3rd after release: %v", err)
	}
	stopped := launcher.stoppedKeys()
	if len(stopped) != 1 || stopped[0] != h1.Key {
		t.Fatalf("expected idle h1 evicted, got %v", stopped)
	}
	pm.ReleaseRun(ctx, h2.Key)
}

func TestProcessManagerIdleStopAndReaper(t *testing.T) {
	for _, tc := range []struct {
		name     string
		profile  limits.Name
		wantIdle time.Duration
	}{
		{name: "lean_5m", profile: limits.Lean, wantIdle: 5 * time.Minute},
		{name: "standard_15m", profile: limits.Standard, wantIdle: 15 * time.Minute},
		{name: "plus_15m", profile: limits.Plus, wantIdle: 15 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caps := limits.For(tc.profile, limits.DiskNormal)
			if caps.HermesIdleStop() != tc.wantIdle {
				t.Fatalf("HermesIdleStop = %v, want %v", caps.HermesIdleStop(), tc.wantIdle)
			}
			clk := newFakeClock(time.Date(2026, 12, 13, 14, 0, 0, 0, time.UTC))
			launcher := &fakeLauncher{}
			pm, _, _ := newTestProcessManager(t, caps, clk, launcher)
			ctx := context.Background()

			// Start one idle process and one busy process.
			if _, err := pm.EnsureProcess(ctx, hermes.EnsureProcessRequest{Profile: hermes.ProfileCoordinator, OrgID: "idle_org"}); err != nil {
				t.Fatalf("start idle: %v", err)
			}
			busy, err := pm.AcquireProcessForRun(ctx, hermes.EnsureProcessRequest{Profile: hermes.ProfileCoder, OrgID: "busy_org"})
			if err != nil {
				t.Fatalf("start busy: %v", err)
			}

			// 1 second before Caps.HermesIdleStop(): nothing stopped.
			clk.Advance(tc.wantIdle - time.Second)
			if n := pm.StopIdle(ctx, -1); n != 0 {
				t.Fatalf("stopped %d processes before idle deadline", n)
			}

			// At exact Caps.HermesIdleStop(): idle process stopped, busy process stays alive.
			clk.Advance(time.Second)
			if n := pm.StopIdle(ctx, -1); n != 1 {
				t.Fatalf("expected 1 idle process stopped at %v, got %d", tc.wantIdle, n)
			}
			snap := pm.Snapshot()
			if len(snap) != 1 || snap[0].Key != busy.Key {
				t.Fatalf("expected only busy process remaining, got %+v", snap)
			}
			pm.ReleaseRun(ctx, busy.Key)

			// StopIdle(ctx, 0) (memory guard warn) immediately stops the now-idle process.
			if n := pm.StopIdle(ctx, 0); n != 1 {
				t.Fatalf("expected StopIdle(0) to stop 1 idle process, got %d", n)
			}
		})
	}

	// Verify background reaper stops idle processes automatically using lowered override duration.
	t.Run("background_reaper", func(t *testing.T) {
		caps, _, err := limits.ApplyOverrides(limits.For(limits.Lean, limits.DiskNormal), map[string]string{
			"caps.hermes_idle_stop": "30ms",
		})
		if err != nil {
			t.Fatalf("ApplyOverrides: %v", err)
		}
		profilesDir, plistTmpl := repoOpsPaths(t)
		launcher := &fakeLauncher{}
		pm := hermes.NewProcessManager(hermes.ProcessManagerConfig{
			Caps:               caps,
			TemplatesDir:       profilesDir,
			HomesBaseDir:       t.TempDir(),
			PlistTemplatePath:  plistTmpl,
			Launcher:           launcher,
			HealthPollInterval: 5 * time.Millisecond,
			ReaperInterval:     15 * time.Millisecond,
		})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer func() { _ = pm.Close(context.Background()) }()
		pm.StartReaper(ctx)

		if _, err := pm.EnsureProcess(ctx, hermes.EnsureProcessRequest{Profile: hermes.ProfileCoordinator, OrgID: "reap_org"}); err != nil {
			t.Fatalf("EnsureProcess: %v", err)
		}

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if len(pm.Snapshot()) == 0 {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("background reaper did not stop idle process; snapshot=%+v", pm.Snapshot())
	})
}

func TestProcessManagerExclusiveWindowDropToWindowCap(t *testing.T) {
	// R14: On lean, DropToWindowCap drops live Hermes processes to 1 (preferring to keep coordinator),
	// NEVER kills running turns, converges to 1 as soon as running turns finish, and rejects
	// coordinator-staging and reporter during the window.
	clk := newFakeClock(time.Date(2026, 12, 13, 1, 0, 0, 0, time.UTC))
	launcher := &fakeLauncher{}
	pm, _, _ := newTestProcessManager(t, limits.For(limits.Lean, limits.DiskNormal), clk, launcher)
	ctx := context.Background()

	// Start coordinator (idle) and coder (busy with running turn).
	coord, err := pm.EnsureProcess(ctx, hermes.EnsureProcessRequest{Profile: hermes.ProfileCoordinator, OrgID: "org1"})
	if err != nil {
		t.Fatalf("start coord: %v", err)
	}
	clk.Advance(time.Second)
	coder, err := pm.AcquireProcessForRun(ctx, hermes.EnsureProcessRequest{Profile: hermes.ProfileCoder, OrgID: "org1"})
	if err != nil {
		t.Fatalf("acquire coder: %v", err)
	}

	// Entering exclusive window: coder has an active run so MUST NOT be killed;
	// coordinator is idle and count (2) > windowCap (1), so coordinator is stopped for now, OR wait:
	// let's check both scenarios cleanly!
	// Scenario A: both idle -> coder is stopped first, coordinator survives!
	pm.ReleaseRun(ctx, coder.Key)
	stoppedNow := pm.DropToWindowCap(ctx)
	if stoppedNow != 1 {
		t.Fatalf("DropToWindowCap stopped %d, want 1", stoppedNow)
	}
	snap := pm.Snapshot()
	if len(snap) != 1 || snap[0].Key != coord.Key {
		t.Fatalf("expected coordinator kept during exclusive window, got %+v", snap)
	}
	if pm.EffectiveProcessCap() != 1 {
		t.Fatalf("EffectiveProcessCap during window = %d, want 1", pm.EffectiveProcessCap())
	}

	// coordinator-staging and reporter are refused during the exclusive window (C5.1, MP 21.10).
	if _, err := pm.EnsureProcess(ctx, hermes.EnsureProcessRequest{Profile: hermes.ProfileCoordinatorStaging, OrgID: "org1"}); !errors.Is(err, adapters.ErrProfileLimit) {
		t.Fatalf("expected coordinator-staging refused during window, got %v", err)
	}
	if _, err := pm.EnsureProcess(ctx, hermes.EnsureProcessRequest{Profile: hermes.ProfileReporter, OrgID: "org1"}); !errors.Is(err, adapters.ErrProfileLimit) {
		t.Fatalf("expected reporter refused during window, got %v", err)
	}

	// Leave window, start two busy turns, then re-enter window -> NEITHER is killed until ReleaseRun!
	pm.SetExclusiveWindow(ctx, false)
	if pm.EffectiveProcessCap() != 2 {
		t.Fatalf("EffectiveProcessCap after window = %d, want 2", pm.EffectiveProcessCap())
	}
	if !pm.AcquireRun(coord.Key) {
		t.Fatal("failed to AcquireRun on coord")
	}
	coder2, err := pm.AcquireProcessForRun(ctx, hermes.EnsureProcessRequest{Profile: hermes.ProfileCoder, OrgID: "org1"})
	if err != nil {
		t.Fatalf("acquire coder2: %v", err)
	}
	if n := pm.DropToWindowCap(ctx); n != 0 {
		t.Fatalf("DropToWindowCap must not kill running turns, stopped %d", n)
	}
	if len(pm.Snapshot()) != 2 {
		t.Fatalf("both busy processes must remain alive during window drain")
	}
	// When coder finishes its turn, ReleaseRun automatically drops live count to 1!
	pm.ReleaseRun(ctx, coder2.Key)
	snap = pm.Snapshot()
	if len(snap) != 1 || snap[0].Key != coord.Key {
		t.Fatalf("expected coder stopped on ReleaseRun to reach window cap 1, got %+v", snap)
	}
	pm.ReleaseRun(ctx, coord.Key)
}

func TestProcessManagerThreeFailuresCircuitBreakerAndAlert(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC))
	launcher := &fakeLauncher{failNext: 3, failErr: errors.New("binary missing")}
	pm, _, al := newTestProcessManager(t, limits.For(limits.Lean, limits.DiskNormal), clk, launcher)
	ctx := context.Background()
	key := hermes.ProcessKey{Profile: hermes.ProfileCoordinator, OrgID: "broken_org"}

	for i := 0; i < 3; i++ {
		clk.Advance(time.Minute)
		_, err := pm.EnsureProcess(ctx, hermes.EnsureProcessRequest{Profile: key.Profile, OrgID: key.OrgID})
		if !errors.Is(err, adapters.ErrBackendDown) {
			t.Fatalf("attempt %d: expected ErrBackendDown, got %v", i+1, err)
		}
	}
	if !pm.IsDown(key) {
		t.Fatal("expected (profile, org) marked down after 3 failed starts in 10 min")
	}
	if len(al.alerts) != 1 || al.alerts[0].Kind != "backend_start_failed" || al.alerts[0].Severity != "critical" {
		t.Fatalf("expected 1 critical backend_start_failed alert, got %+v", al.alerts)
	}

	// While down, EnsureProcess fails fast without invoking launcher.
	_, err := pm.EnsureProcess(ctx, hermes.EnsureProcessRequest{Profile: key.Profile, OrgID: key.OrgID})
	if !errors.Is(err, adapters.ErrBackendDown) {
		t.Fatalf("expected fast ErrBackendDown while marked down, got %v", err)
	}
	if launcher.startCount() != 0 {
		t.Fatalf("expected launcher not invoked while down, starts=%d", launcher.startCount())
	}

	// After 10-minute cooldown window, start succeeds.
	clk.Advance(11 * time.Minute)
	if _, err := pm.EnsureProcess(ctx, hermes.EnsureProcessRequest{Profile: key.Profile, OrgID: key.OrgID}); err != nil {
		t.Fatalf("expected recovery after cooldown, got %v", err)
	}
	if pm.IsDown(key) {
		t.Fatal("expected down flag cleared after healthy start")
	}
}

func TestProcessManagerConcurrentEnsure20Goroutines(t *testing.T) {
	// Master Plan C5: caps per profile enforced under 20 concurrent EnsureSession/EnsureProcess calls,
	// and starts are serialized per (profile, org).
	clk := newFakeClock(time.Date(2026, 12, 13, 16, 0, 0, 0, time.UTC))
	var live atomic.Int32
	var maxObserved atomic.Int32
	launcher := &fakeLauncher{
		startDelay: 10 * time.Millisecond,
		handlerFunc: func(_ hermes.ProcessStartSpec) http.Handler {
			cur := live.Add(1)
			for {
				prev := maxObserved.Load()
				if cur <= prev || maxObserved.CompareAndSwap(prev, cur) {
					break
				}
			}
			mux := http.NewServeMux()
			mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			})
			return mux
		},
	}
	// Wrap launcher Stop tracking via a second wrapper so live decrements accurately.
	wrappedLauncher := &countingLauncher{inner: launcher, live: &live}
	pm, _, _ := newTestProcessManager(t, limits.For(limits.Lean, limits.DiskNormal), clk, wrappedLauncher)

	// 20 concurrent calls for the SAME (profile, org) must coalesce into exactly 1 launch!
	var wg sync.WaitGroup
	errs := make(chan error, 20)
	ports := make(chan int, 20)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h, err := pm.EnsureProcess(context.Background(), hermes.EnsureProcessRequest{
				Profile: hermes.ProfileCoordinator,
				OrgID:   "same_org",
			})
			if err != nil {
				errs <- err
				return
			}
			ports <- h.Port
		}()
	}
	wg.Wait()
	close(errs)
	close(ports)
	for err := range errs {
		t.Fatalf("concurrent EnsureProcess error: %v", err)
	}
	firstPort := 0
	for p := range ports {
		if firstPort == 0 {
			firstPort = p
		} else if p != firstPort {
			t.Fatalf("same-key callers got different ports %d vs %d", firstPort, p)
		}
	}
	if launcher.startCount() != 1 {
		t.Fatalf("expected exactly 1 launch for 20 concurrent same-key callers, got %d", launcher.startCount())
	}

	// Now 20 concurrent calls spread across 4 different orgs on lean (cap 2) must NEVER exceed cap 2!
	var wg2 sync.WaitGroup
	for i := 0; i < 20; i++ {
		org := fmt.Sprintf("org_%d", i%4)
		wg2.Add(1)
		go func(o string) {
			defer wg2.Done()
			_, _ = pm.EnsureProcess(context.Background(), hermes.EnsureProcessRequest{
				Profile: hermes.ProfileCoordinator,
				OrgID:   o,
			})
		}(org)
	}
	wg2.Wait()
	if got := len(pm.Snapshot()); got > 2 {
		t.Fatalf("live processes exceeded lean cap 2: got %d", got)
	}
	if maxObserved.Load() > 2 {
		t.Fatalf("max simultaneous live processes exceeded lean cap 2: got %d", maxObserved.Load())
	}
}

type countingLauncher struct {
	inner *fakeLauncher
	live  *atomic.Int32
}

func (c *countingLauncher) Start(ctx context.Context, spec hermes.ProcessStartSpec) (hermes.RunningProcess, error) {
	rp, err := c.inner.Start(ctx, spec)
	if err != nil {
		return rp, err
	}
	origStop := rp.Stop
	var once sync.Once
	rp.Stop = func(stopCtx context.Context) error {
		once.Do(func() {
			c.live.Add(-1)
		})
		return origStop(stopCtx)
	}
	return rp, nil
}
