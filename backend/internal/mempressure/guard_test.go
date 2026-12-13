package mempressure

import (
	"context"
	"errors"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/limits/limitstest"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

const (
	mib = uint64(1) << 20
	gib = uint64(1) << 30
)

type fakeSampler struct {
	mu     sync.Mutex
	sample Sample
	err    error
}

func (f *fakeSampler) Set(s Sample) {
	f.mu.Lock()
	f.sample = s
	f.mu.Unlock()
}

func (f *fakeSampler) Sample(_ context.Context) (Sample, error) {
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

type fakeAudit struct {
	mu     sync.Mutex
	events []AuditEvent
}

func (a *fakeAudit) Record(_ context.Context, ev AuditEvent) error {
	a.mu.Lock()
	a.events = append(a.events, ev)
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

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	sizes, err := store.SizesForProfile(string(limits.Lean))
	if err != nil {
		t.Fatalf("SizesForProfile: %v", err)
	}
	dir := t.TempDir()
	st, err := store.Open(context.Background(), store.Options{
		Path:      filepath.Join(dir, "db", "guild.db"),
		BackupDir: filepath.Join(dir, "backups"),
	}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("store.Close: %v", err)
		}
	})
	return st
}

func TestLeanThresholdsWarnAndCritical(t *testing.T) {
	ctx := context.Background()
	// Default test fixture: lean profile (ADR 0030).
	caps := limits.For(limits.Lean, limits.DiskNormal)
	want := limitstest.Want(limits.Lean, limits.DiskNormal)
	if caps.GuardWarnSwapBytes() != want["GuardWarnSwapBytes"].(uint64) {
		t.Fatalf("lean warn swap cap mismatch")
	}

	var transitions []Transition
	pub := &fakePub{}
	g, err := New(Options{
		Caps:      caps,
		Sampler:   &fakeSampler{},
		Publisher: pub,
		OnTransition: func(tr Transition) {
			transitions = append(transitions, tr)
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	t0 := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

	// Baseline normal: 1.0 GiB swap, 1.0 GiB compressed.
	st := g.Evaluate(ctx, Sample{At: t0, Pressure: PressureNormal, SwapUsedBytes: 1 * gib, CompressedBytes: 1 * gib})
	if st.Level != LevelNormal {
		t.Fatalf("baseline level = %s, want normal", st.Level)
	}
	if err := g.AllowBuildStart(); err != nil {
		t.Fatalf("AllowBuildStart at normal: %v", err)
	}

	// Acceptance criterion: simulated swap of 1.6 GiB on lean sets guard to warn.
	swap16 := uint64(1638) * mib // 1.6 GiB > 1.5 GiB (1536 MiB)
	st = g.Evaluate(ctx, Sample{At: t0.Add(2 * time.Second), Pressure: PressureNormal, SwapUsedBytes: swap16, CompressedBytes: 1 * gib})
	if st.Level != LevelWarn {
		t.Fatalf("lean 1.6 GiB swap level = %s, want warn", st.Level)
	}
	if !slices.Equal(st.Reasons, []string{ReasonSwap}) {
		t.Fatalf("reasons = %v, want [swap]", st.Reasons)
	}
	if err := g.AllowBuildStart(); !errors.Is(err, ErrMemoryGuard) {
		t.Fatalf("AllowBuildStart at warn = %v, want ErrMemoryGuard", err)
	}
	if err := g.AllowReporterStart(); !errors.Is(err, ErrMemoryGuard) {
		t.Fatalf("AllowReporterStart at warn = %v, want ErrMemoryGuard", err)
	}
	if err := g.AllowTurnStart(); err != nil {
		t.Fatalf("AllowTurnStart at warn = %v, want nil (turns only pause at critical)", err)
	}

	// Acceptance criterion: simulated swap of 3.1 GiB on lean sets guard to critical.
	swap31 := uint64(3175) * mib // 3.1 GiB > 3.0 GiB
	st = g.Evaluate(ctx, Sample{At: t0.Add(4 * time.Second), Pressure: PressureNormal, SwapUsedBytes: swap31, CompressedBytes: 1 * gib})
	if st.Level != LevelCritical {
		t.Fatalf("lean 3.1 GiB swap level = %s, want critical", st.Level)
	}
	if err := g.AllowTurnStart(); !errors.Is(err, ErrMemoryGuard) {
		t.Fatalf("AllowTurnStart at critical = %v, want ErrMemoryGuard", err)
	}

	// Drop to low memory: must hold non-normal for 30 s before returning to normal.
	st = g.Evaluate(ctx, Sample{At: t0.Add(6 * time.Second), Pressure: PressureNormal, SwapUsedBytes: 500 * mib, CompressedBytes: 500 * mib})
	if st.Level == LevelNormal {
		t.Fatalf("level returned to normal immediately without 30 s cooldown")
	}
	st = g.Evaluate(ctx, Sample{At: t0.Add(35 * time.Second), Pressure: PressureNormal, SwapUsedBytes: 500 * mib, CompressedBytes: 500 * mib})
	if st.Level == LevelNormal {
		t.Fatalf("level returned to normal after 29 s, want >= 30 s")
	}
	st = g.Evaluate(ctx, Sample{At: t0.Add(36 * time.Second), Pressure: PressureNormal, SwapUsedBytes: 500 * mib, CompressedBytes: 500 * mib})
	if st.Level != LevelNormal {
		t.Fatalf("level after 30 s all-clear = %s, want normal", st.Level)
	}

	// Compressed memory > 2 GiB on lean also triggers warn.
	st = g.Evaluate(ctx, Sample{At: t0.Add(40 * time.Second), Pressure: PressureNormal, SwapUsedBytes: 100 * mib, CompressedBytes: 2*gib + 1})
	if st.Level != LevelWarn || !slices.Equal(st.Reasons, []string{ReasonCompressed}) {
		t.Fatalf("compressed > 2 GiB on lean: level=%s reasons=%v, want warn [compressed]", st.Level, st.Reasons)
	}

	if len(transitions) < 4 || len(pub.events) < 4 {
		t.Fatalf("expected >=4 transitions and hub.guard publishes, got tr=%d pub=%d", len(transitions), len(pub.events))
	}
}

func TestStandardAndPlusThresholdsFromCaps(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

	profiles := []limits.Name{limits.Lean, limits.Standard, limits.Plus}
	for _, prof := range profiles {
		t.Run(string(prof), func(t *testing.T) {
			caps := limits.For(prof, limits.DiskNormal)
			want := limitstest.Want(prof, limits.DiskNormal)
			warnSwap := want["GuardWarnSwapBytes"].(uint64)
			warnComp := want["GuardWarnCompressedBytes"].(uint64)
			critSwap := want["GuardCritSwapBytes"].(uint64)

			g, err := New(Options{Caps: caps, Sampler: &fakeSampler{}})
			if err != nil {
				t.Fatalf("New(%s): %v", prof, err)
			}

			// Exactly at threshold is still normal (spec says "swap > X", "compressed > Y").
			st := g.Evaluate(ctx, Sample{At: t0, Pressure: PressureNormal, SwapUsedBytes: warnSwap, CompressedBytes: warnComp})
			if st.Level != LevelNormal {
				t.Fatalf("%s at exact warn boundary = %s, want normal", prof, st.Level)
			}

			// 1 byte over warn compressed -> warn.
			st = g.Evaluate(ctx, Sample{At: t0.Add(2 * time.Second), Pressure: PressureNormal, SwapUsedBytes: 0, CompressedBytes: warnComp + 1})
			if st.Level != LevelWarn {
				t.Fatalf("%s above warn compressed = %s, want warn", prof, st.Level)
			}

			// 1 byte over crit swap -> critical.
			st = g.Evaluate(ctx, Sample{At: t0.Add(4 * time.Second), Pressure: PressureNormal, SwapUsedBytes: critSwap + 1, CompressedBytes: 0})
			if st.Level != LevelCritical {
				t.Fatalf("%s above crit swap = %s, want critical", prof, st.Level)
			}

			// Pressure warn / critical work independently of swap/compressed.
			g2, _ := New(Options{Caps: caps, Sampler: &fakeSampler{}})
			if s := g2.Evaluate(ctx, Sample{At: t0, Pressure: PressureWarn}); s.Level != LevelWarn {
				t.Fatalf("%s pressure warn -> %s, want warn", prof, s.Level)
			}
			if s := g2.Evaluate(ctx, Sample{At: t0.Add(2 * time.Second), Pressure: PressureCritical}); s.Level != LevelCritical {
				t.Fatalf("%s pressure critical -> %s, want critical", prof, s.Level)
			}
		})
	}
}

func TestDailySwapWearWarningRebootAndRollover(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	alerts := &fakeAlerts{}
	aud := &fakeAudit{}
	var warnings []SwapWearWarning

	caps := limits.For(limits.Lean, limits.DiskNormal) // 20 GiB daily threshold (R20)
	wantDaily := limitstest.Want(limits.Lean, limits.DiskNormal)["SwapWearDailyBytes"].(uint64)

	g, err := New(Options{
		Caps:            caps,
		Sampler:         &fakeSampler{},
		Store:           st,
		Location:        time.UTC,
		PersistInterval: time.Minute,
		Alerts:          alerts,
		Audit:           aud,
		OnSwapWear: func(w SwapWearWarning) {
			warnings = append(warnings, w)
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	day1 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	// First sample establishes baseline (5 GiB cumulative since boot before guildd started).
	s := g.Evaluate(ctx, Sample{At: day1, Pressure: PressureNormal, SwapOutBytes: 5 * gib})
	if s.SwapWritesToday != 0 || s.SwapWearWarning {
		t.Fatalf("initial baseline: today=%d warn=%v, want 0/false", s.SwapWritesToday, s.SwapWearWarning)
	}

	// +15 GiB written -> still under 20 GiB.
	s = g.Evaluate(ctx, Sample{At: day1.Add(2 * time.Minute), Pressure: PressureNormal, SwapOutBytes: 20 * gib})
	if s.SwapWritesToday != 15*gib || s.SwapWearWarning {
		t.Fatalf("15 GiB written: today=%d warn=%v, want 15GiB/false", s.SwapWritesToday, s.SwapWearWarning)
	}

	// Simulate host reboot: cumulative counter drops from 20 GiB to 6 GiB -> +6 GiB delta -> 21 GiB > 20 GiB!
	s = g.Evaluate(ctx, Sample{At: day1.Add(4 * time.Minute), Pressure: PressureNormal, SwapOutBytes: 6 * gib})
	if s.SwapWritesToday != 21*gib || !s.SwapWearWarning {
		t.Fatalf("post-reboot 21 GiB: today=%d warn=%v, want 21GiB/true", s.SwapWritesToday, s.SwapWearWarning)
	}
	if len(warnings) != 1 || warnings[0].ThresholdBytes != wantDaily || warnings[0].Day != "2026-12-12" {
		t.Fatalf("warnings = %+v, want 1 warning on 2026-12-12 with threshold %d", warnings, wantDaily)
	}
	// Further swap writes on the same day do NOT emit a duplicate warning.
	g.Evaluate(ctx, Sample{At: day1.Add(6 * time.Minute), Pressure: PressureNormal, SwapOutBytes: 8 * gib})
	if len(warnings) != 1 {
		t.Fatalf("duplicate warning emitted on same day: %d", len(warnings))
	}

	// Verify persistence in metrics_daily and audit/alert delivery.
	if err := g.FlushSwapWear(ctx); err != nil {
		t.Fatalf("FlushSwapWear: %v", err)
	}
	hist, err := g.SwapWearHistory(ctx, 7)
	if err != nil || len(hist) != 1 || hist[0].Day != "2026-12-12" || hist[0].SwapOutBytes != 23*gib {
		t.Fatalf("history = %+v, err=%v; want 1 row with 23 GiB", hist, err)
	}
	if len(alerts.raised) != 1 || alerts.raised[0].Kind != AlertKindMemoryPressure || alerts.raised[0].Severity != "warning" || alerts.raised[0].DedupeKey != DedupeKeySwapWearPrefix+"2026-12-12" {
		t.Fatalf("alerts = %+v, want hub_memory_pressure (warning) %s2026-12-12", alerts.raised, DedupeKeySwapWearPrefix)
	}
	if len(aud.events) != 1 || aud.events[0].Action != "hub.swap_wear_warning" {
		t.Fatalf("audit = %+v, want hub.swap_wear_warning", aud.events)
	}

	// Roll over to next day: counter resets to new delta only.
	day2 := time.Date(2026, 12, 13, 0, 5, 0, 0, time.UTC)
	s = g.Evaluate(ctx, Sample{At: day2, Pressure: PressureNormal, SwapOutBytes: 9 * gib})
	if s.SwapWritesToday != 1*gib || s.SwapWearWarning {
		t.Fatalf("day2 rollover: today=%d warn=%v, want 1GiB/false", s.SwapWritesToday, s.SwapWearWarning)
	}

	// Standard profile uses 40 GiB threshold from limits.Caps (not 20 GiB).
	stdCaps := limits.For(limits.Standard, limits.DiskNormal)
	var stdWarned bool
	gStd, _ := New(Options{
		Caps:       stdCaps,
		Sampler:    &fakeSampler{},
		Location:   time.UTC,
		OnSwapWear: func(SwapWearWarning) { stdWarned = true },
	})
	gStd.Evaluate(ctx, Sample{At: day1, Pressure: PressureNormal, SwapOutBytes: 0})
	gStd.Evaluate(ctx, Sample{At: day1.Add(time.Minute), Pressure: PressureNormal, SwapOutBytes: 25 * gib})
	if stdWarned {
		t.Fatal("standard profile warned at 25 GiB, want threshold 40 GiB from limits.Caps")
	}
	gStd.Evaluate(ctx, Sample{At: day1.Add(2 * time.Minute), Pressure: PressureNormal, SwapOutBytes: 41 * gib})
	if !stdWarned {
		t.Fatal("standard profile did not warn at 41 GiB (> 40 GiB)")
	}
}

func TestAlertDwellAndTypicalClearDuration(t *testing.T) {
	ctx := context.Background()
	alerts := &fakeAlerts{}
	g, err := New(Options{
		Caps:            limits.For(limits.Lean, limits.DiskNormal),
		Sampler:         &fakeSampler{},
		Alerts:          alerts,
		NormalHold:      10 * time.Second,
		CritAlertAfter:  60 * time.Second,
		AlertClearAfter: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	t0 := time.Date(2026, 12, 12, 14, 0, 0, 0, time.UTC)
	// Fewer than 3 critical episodes -> default 120 s (Dev Plan §19.5).
	if st := g.Status(); st.TypicalClearSec != 120 {
		t.Fatalf("default TypicalClearSec = %d, want 120", st.TypicalClearSec)
	}

	// Stay critical for 65 s -> raises critical alert.
	g.Evaluate(ctx, Sample{At: t0, Pressure: PressureCritical})
	if len(alerts.raised) != 0 {
		t.Fatal("raised critical alert immediately without 60 s dwell")
	}
	g.Evaluate(ctx, Sample{At: t0.Add(65 * time.Second), Pressure: PressureCritical})
	if len(alerts.raised) != 1 || alerts.raised[0].Severity != "critical" {
		t.Fatalf("alerts after 65s critical = %+v, want 1 critical", alerts.raised)
	}

	// Clear back to normal (after 10 s NormalHold) and hold normal 5 min -> clears alert.
	g.Evaluate(ctx, Sample{At: t0.Add(70 * time.Second), Pressure: PressureNormal})
	g.Evaluate(ctx, Sample{At: t0.Add(80 * time.Second), Pressure: PressureNormal}) // becomes Normal at +80s
	g.Evaluate(ctx, Sample{At: t0.Add(80*time.Second + 5*time.Minute), Pressure: PressureNormal})
	if len(alerts.cleared) != 1 || alerts.cleared[0] != "hub_memory_pressure" {
		t.Fatalf("cleared alerts = %v, want [hub_memory_pressure]", alerts.cleared)
	}

	// Record two more critical episodes (durations: 70s, 150s, 210s -> 90th pct = 210s -> rounded up = 240s).
	cur := t0.Add(20 * time.Minute)
	for _, d := range []time.Duration{150 * time.Second, 210 * time.Second} {
		g.Evaluate(ctx, Sample{At: cur, Pressure: PressureCritical})
		g.Evaluate(ctx, Sample{At: cur.Add(d), Pressure: PressureNormal})
		g.Evaluate(ctx, Sample{At: cur.Add(d + 15*time.Second), Pressure: PressureNormal})
		cur = cur.Add(d + time.Minute)
	}
	if got := g.Status().TypicalClearSec; got != 240 {
		t.Fatalf("TypicalClearSec after 3 episodes (70s,150s,210s) = %d, want 240", got)
	}
}

func TestSystemSamplerLive(t *testing.T) {
	ctx := context.Background()
	s, err := SystemSampler().Sample(ctx)
	if err != nil {
		t.Fatalf("SystemSampler().Sample: %v", err)
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
		if s.TotalBytes == 0 {
			t.Fatalf("SystemSampler returned TotalBytes=0 on %s: %+v", runtime.GOOS, s)
		}
	}
}

func TestLinuxMeminfoAndVMStatParsers(t *testing.T) {
	const meminfo = `MemTotal:       16384000 kB
MemFree:         2000000 kB
MemAvailable:    8192000 kB
SwapTotal:       4194304 kB
SwapFree:        2097152 kB
`
	mt, ma, st, sf, err := parseLinuxMeminfo(strings.NewReader(meminfo))
	if err != nil {
		t.Fatalf("parseLinuxMeminfo: %v", err)
	}
	if mt != 16384000*1024 || ma != 8192000*1024 || st != 4194304*1024 || sf != 2097152*1024 {
		t.Fatalf("parsed meminfo = (%d, %d, %d, %d)", mt, ma, st, sf)
	}
	const vmstat = "pswpin 100\npswpout 42500\n"
	if got := parseLinuxVMStatSwapouts(strings.NewReader(vmstat)); got != 42500 {
		t.Fatalf("parseLinuxVMStatSwapouts = %d, want 42500", got)
	}
}
