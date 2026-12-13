package disk

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"
)

type fakeSampler struct {
	mu     sync.Mutex
	sample Sample
	err    error
}

func (f *fakeSampler) SetPercent(pct uint64, at time.Time) {
	const total = uint64(500) << 30 // 500 GiB
	used := (total * pct) / 100
	f.mu.Lock()
	f.sample = Sample{
		At:         at,
		Path:       "/data",
		TotalBytes: total,
		UsedBytes:  used,
		FreeBytes:  total - used,
	}
	f.mu.Unlock()
}

func (f *fakeSampler) Sample(_ context.Context, _ string) (Sample, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return Sample{}, f.err
	}
	return f.sample, nil
}

type fakeAlerts struct {
	mu      sync.Mutex
	raised  []Alert
	cleared []string
}

func (a *fakeAlerts) Raise(_ context.Context, al Alert) error {
	a.mu.Lock()
	a.raised = append(a.raised, al)
	a.mu.Unlock()
	return nil
}

func (a *fakeAlerts) Clear(_ context.Context, dedupeKey string) error {
	a.mu.Lock()
	a.cleared = append(a.cleared, dedupeKey)
	a.mu.Unlock()
	return nil
}

type fakePub struct {
	mu     sync.Mutex
	events []string
}

func (p *fakePub) Publish(_ context.Context, topic, event string, _ any) error {
	p.mu.Lock()
	p.events = append(p.events, topic+"/"+event)
	p.mu.Unlock()
	return nil
}

type fakeMetrics struct {
	ratio float64
}

func (m *fakeMetrics) SetDiskUsedRatio(r float64) { m.ratio = r }

func TestDiskThresholds70_80_85_90_95(t *testing.T) {
	ctx := context.Background()
	sampler := &fakeSampler{}
	alerts := &fakeAlerts{}
	pub := &fakePub{}
	met := &fakeMetrics{}
	var levels []Level

	mon, err := New(Options{
		Path:            "/data",
		Sampler:         sampler,
		Alerts:          alerts,
		Publisher:       pub,
		Metrics:         met,
		AlertClearAfter: 30 * time.Minute,
		OnTransition: func(tr Transition) {
			levels = append(levels, tr.To)
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if mon.PollInterval() != 10*time.Minute {
		t.Fatalf("default PollInterval = %s, want 10m", mon.PollInterval())
	}

	t0 := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)

	cases := []struct {
		pct            uint64
		wantLevel      Level
		allowBuild     bool
		allowMaintOrP0 bool
		allowWriteTurn bool
		allowReadTurn  bool
	}{
		{69, LevelNormal, true, true, true, true},
		{70, Level1, true, true, true, true},
		{80, Level2, true, true, true, true},
		{85, LevelHoldBuilds, false, true, true, true},
		{90, Level3, false, true, false, true},
		{95, LevelStop, false, false, false, false},
	}

	for i, tc := range cases {
		sampler.SetPercent(tc.pct, t0.Add(time.Duration(i)*time.Minute))
		st, err := mon.CheckNow(ctx)
		if err != nil {
			t.Fatalf("CheckNow(%d%%): %v", tc.pct, err)
		}
		if st.Level != tc.wantLevel {
			t.Fatalf("at %d%%: level = %v, want %v", tc.pct, st.Level, tc.wantLevel)
		}
		if (mon.AllowBuildStart(false) == nil) != tc.allowBuild {
			t.Fatalf("at %d%%: AllowBuildStart(false) = %v, want allow=%v", tc.pct, mon.AllowBuildStart(false), tc.allowBuild)
		}
		if (mon.AllowBuildStart(true) == nil) != tc.allowMaintOrP0 {
			t.Fatalf("at %d%%: AllowBuildStart(true) = %v, want allow=%v", tc.pct, mon.AllowBuildStart(true), tc.allowMaintOrP0)
		}
		if (mon.AllowTurnStart(true) == nil) != tc.allowWriteTurn {
			t.Fatalf("at %d%%: AllowTurnStart(true) = %v, want allow=%v", tc.pct, mon.AllowTurnStart(true), tc.allowWriteTurn)
		}
		if (mon.AllowTurnStart(false) == nil) != tc.allowReadTurn {
			t.Fatalf("at %d%%: AllowTurnStart(false) = %v, want allow=%v", tc.pct, mon.AllowTurnStart(false), tc.allowReadTurn)
		}
		if !tc.allowBuild {
			if err := mon.AllowBuildStart(false); !errors.Is(err, ErrDiskGuard) {
				t.Fatalf("at %d%%: err = %v, want ErrDiskGuard", tc.pct, err)
			}
		}
	}

	wantTransitions := []Level{Level1, Level2, LevelHoldBuilds, Level3, LevelStop}
	if !slices.Equal(levels, wantTransitions) {
		t.Fatalf("transitions = %v, want %v", levels, wantTransitions)
	}
	if len(pub.events) != len(wantTransitions) {
		t.Fatalf("published hub.guard events = %d, want %d", len(pub.events), len(wantTransitions))
	}

	// Alerts: warning raised at 80%, escalated to critical at 90%.
	if len(alerts.raised) != 2 || alerts.raised[0].Severity != "warning" || alerts.raised[1].Severity != "critical" {
		t.Fatalf("alerts raised = %+v, want [warning, critical]", alerts.raised)
	}

	// Recovery below 80%: alert must NOT clear until 30 minutes have passed (Dev Plan §3.14).
	sampler.SetPercent(60, t0.Add(10*time.Minute))
	if _, err := mon.CheckNow(ctx); err != nil {
		t.Fatalf("CheckNow 60%%: %v", err)
	}
	if len(alerts.cleared) != 0 {
		t.Fatal("disk_threshold alert cleared immediately without 30 min hold")
	}
	sampler.SetPercent(60, t0.Add(39*time.Minute))
	_, _ = mon.CheckNow(ctx)
	if len(alerts.cleared) != 0 {
		t.Fatal("disk_threshold alert cleared after 29 min, want 30 min")
	}
	sampler.SetPercent(60, t0.Add(40*time.Minute))
	_, _ = mon.CheckNow(ctx)
	if len(alerts.cleared) != 1 || alerts.cleared[0] != "disk_threshold" {
		t.Fatalf("cleared alerts = %v, want [disk_threshold]", alerts.cleared)
	}
}

func TestThresholdsValidationOrder(t *testing.T) {
	bad := Thresholds{Level1: 80, Level2: 75, HoldBuilds: 85, Level3: 90, Stop: 95}
	if err := bad.Validate(); err == nil {
		t.Fatal("Validate accepted out-of-order thresholds, want error")
	}
	if _, err := New(Options{Thresholds: &bad, Sampler: &fakeSampler{}}); err == nil {
		t.Fatal("New accepted invalid thresholds, want error")
	}
}

func TestSystemSamplerLiveStatfs(t *testing.T) {
	s, err := SystemSampler().Sample(context.Background(), t.TempDir())
	if err != nil {
		t.Fatalf("SystemSampler.Sample: %v", err)
	}
	if s.TotalBytes == 0 {
		t.Fatalf("statfs returned TotalBytes=0: %+v", s)
	}
}
