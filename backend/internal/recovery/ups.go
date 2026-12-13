package recovery

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/hubstatus"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// Compile-time check that *UPSMonitor directly satisfies hubstatus.UPSSource.
var _ hubstatus.UPSSource = (*UPSMonitor)(nil)

// Canonical hub power state strings exposed by PowerStatus() for P18 status strip, P28 step 11,
// and /healthz (Master Plan Part 20 C23, Part 23.14 A14, WP-514).
const (
	PowerStateOnMains     = "on_mains"
	PowerStateOnBattery   = "on_battery"
	PowerStateDraining    = "draining"
	PowerStateFlushing    = "flushing"
	PowerStateNotDetected = "not_detected"

	// Canonical alert dedupe keys for UPS events (routed strictly via internal/alerts).
	UPSOnBatteryDedupeKey       = "ups_on_battery"
	UPSShutdownPendingDedupeKey = "ups_shutdown_pending"

	// Default UPS monitor thresholds and timings (WP-514, ADR 0360).
	DefaultUPSPollInterval     = 10 * time.Second
	DefaultUPSDrainPercent     = 20 // battery <= 20% triggers clean drain (WP-514)
	DefaultUPSDrainMinutes     = 5  // <= 5 min remaining triggers clean drain when estimate is known
	DefaultUPSOutboxFlushWait  = 5 * time.Second
	DefaultUPSDrainHardTimeout = 45 * time.Second // strictly < 60 s WP-514 acceptance bound
)

// UPSReading is one structured power-source reading from macOS `pmset -g batt` or a test fake.
type UPSReading struct {
	Present       bool
	OnBattery     bool
	Percent       int
	MinutesLeft   int
	EstimateKnown bool
	ModelName     string
	RawOutput     string
}

// UPSReader reads the current UPS power state from the host OS or a test fake.
type UPSReader interface {
	Read(ctx context.Context) (UPSReading, error)
}

// UPSReaderFunc adapts a function to UPSReader.
type UPSReaderFunc func(ctx context.Context) (UPSReading, error)

// Read implements UPSReader.
func (f UPSReaderFunc) Read(ctx context.Context) (UPSReading, error) {
	if f == nil {
		return UPSReading{}, nil
	}
	return f(ctx)
}

// PmsetOutputSource matches testkit.FakeUPS (`PmsetOutput() string`) without importing testkit.
type PmsetOutputSource interface {
	PmsetOutput() string
}

type pmsetSourceReader struct {
	src PmsetOutputSource
}

// NewPmsetSourceReader adapts any PmsetOutputSource (such as *testkit.FakeUPS) to UPSReader.
func NewPmsetSourceReader(src PmsetOutputSource) UPSReader {
	if src == nil {
		return NoopUPSReader{}
	}
	return pmsetSourceReader{src: src}
}

func (r pmsetSourceReader) Read(_ context.Context) (UPSReading, error) {
	return ParsePmsetOutput(r.src.PmsetOutput()), nil
}

// NoopUPSReader always reports no UPS attached (used on non-Darwin platforms such as Linux CI).
type NoopUPSReader struct{}

// Read implements UPSReader.
func (NoopUPSReader) Read(_ context.Context) (UPSReading, error) {
	return UPSReading{Present: false}, nil
}

// PmsetUPSReader invokes `pmset -g batt` via Exec (injectable for deterministic cross-platform tests)
// and parses stdout with ParsePmsetOutput.
type PmsetUPSReader struct {
	Exec CommandRunner
}

// Read executes `pmset -g batt` and parses the result.
func (r *PmsetUPSReader) Read(ctx context.Context) (UPSReading, error) {
	run := r.Exec
	if run == nil {
		run = DefaultCommandRunner
	}
	stdout, stderr, err := run(ctx, "pmset", "-g", "batt")
	if err != nil {
		msg := strings.TrimSpace(string(stderr))
		if msg == "" {
			msg = err.Error()
		}
		return UPSReading{}, fmt.Errorf("recovery: pmset -g batt: %s: %w", msg, err)
	}
	return ParsePmsetOutput(string(stdout)), nil
}

var (
	pmsetPercentRe   = regexp.MustCompile(`(\d+)%`)
	pmsetRemainRe    = regexp.MustCompile(`(\d+):(\d{2})\s+remaining`)
	pmsetUPSPrefixRe = regexp.MustCompile(`(?i)^\s*-UPS\s+([^\(\t;]+)`)
	pmsetGenericRe   = regexp.MustCompile(`^\s*-([^\(\t;]+)`)
)

// ParsePmsetOutput parses macOS `pmset -g batt` stdout into a structured UPSReading.
// It handles both `testkit.FakeUPS` output (`-UPS Back-UPS 650 (id=...)`) and real macOS USB HID
// UPS lines (`Now drawing from 'UPS Power'`, `-Back-UPS XS 1000M (id=...)`), while ignoring
// laptop internal batteries (`-InternalBattery-...`) so MacBooks without a USB UPS report
// Present=false (`not_detected`).
func ParsePmsetOutput(out string) UPSReading {
	reading := UPSReading{RawOutput: out}
	trimmed := strings.TrimSpace(out)
	if trimmed == "" {
		return reading
	}

	lower := strings.ToLower(out)
	if strings.Contains(lower, "battery power") || strings.Contains(lower, "ups power") {
		reading.OnBattery = true
	}

	var upsLine string
	for _, rawLine := range strings.Split(out, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		if m := pmsetUPSPrefixRe.FindStringSubmatch(line); len(m) == 2 {
			reading.Present = true
			reading.ModelName = strings.TrimSpace(m[1])
			upsLine = line
			break
		}
		if m := pmsetGenericRe.FindStringSubmatch(line); len(m) == 2 {
			name := strings.TrimSpace(m[1])
			lowName := strings.ToLower(name)
			if strings.HasPrefix(lowName, "internalbattery") {
				continue
			}
			// Non-internal power source line on a Mac mini (USB HID UPS such as APC/CyberPower/Eaton).
			if strings.Contains(line, "%") {
				reading.Present = true
				reading.ModelName = name
				upsLine = line
				break
			}
		}
	}

	if !reading.Present {
		reading.OnBattery = false
		return reading
	}

	if m := pmsetPercentRe.FindStringSubmatch(upsLine); len(m) == 2 {
		if v, err := strconv.Atoi(m[1]); err == nil {
			reading.Percent = clampUPSPercent(v)
		}
	}
	if m := pmsetRemainRe.FindStringSubmatch(upsLine); len(m) == 3 {
		h, _ := strconv.Atoi(m[1])
		mn, _ := strconv.Atoi(m[2])
		reading.MinutesLeft = h*60 + mn
		if !strings.Contains(strings.ToLower(upsLine), "no estimate") {
			reading.EstimateKnown = true
		}
	}
	if strings.Contains(strings.ToLower(upsLine), "discharging") {
		reading.OnBattery = true
	}
	return reading
}

func clampUPSPercent(p int) int {
	if p < 0 {
		return 0
	}
	if p > 100 {
		return 100
	}
	return p
}

// ---------- UPS Drain Hooks & Reports ----------

// UPSDrainHooks wires optional subsystem drain controls into UPSMonitor so clean drain halts
// live intake, stops in-flight workers cleanly, and notifies HubStatus without import cycles.
type UPSDrainHooks struct {
	// SetPowerGuard pauses/resumes new build job starts while on battery (e.g. buildq.SetPowerGuard).
	SetPowerGuard func(ctx context.Context, onBattery bool) error
	// HaltTurnIntake stops new turns from starting during clean drain.
	HaltTurnIntake func(ctx context.Context, reason string) error
	// HaltBuildIntake stops new build jobs from starting during clean drain.
	HaltBuildIntake func(ctx context.Context, reason string) error
	// HaltOutboxIntake stops outbox workers from dispatching new Planned intents during drain.
	HaltOutboxIntake func(ctx context.Context) error
	// ResumeIntake reverses intake halts if mains power returns before shutdown.
	ResumeIntake func(ctx context.Context) error
	// InterruptLiveTurns signals active turn executors to stop cleanly for reason.
	InterruptLiveTurns func(ctx context.Context, reason string) error
	// CancelLiveBuilds signals active build runners to stop cleanly for reason.
	CancelLiveBuilds func(ctx context.Context, reason string) error
	// DrainExecutingOutbox optionally hooks into outbox.Engine to transition any remaining
	// Executing rows to Uncertain (returning count transitioned). If nil, recovery performs the
	// SQLite transition directly.
	DrainExecutingOutbox func(ctx context.Context) (int, error)
	// OnStatusChange is called whenever PowerStatus transitions state (e.g. hubstatus refresh).
	OnStatusChange func(status PowerStatus)
	// OnDrainComplete is invoked once clean drain finishes flushing and auditing.
	OnDrainComplete func(ctx context.Context, report DrainReport)
}

// DrainReport summarizes one completed WP-514 clean power-loss drain.
type DrainReport struct {
	BootID                   string               `json:"boot_id"`
	Reason                   string               `json:"reason"`
	BatteryPercent           int                  `json:"battery_percent"`
	RemainingMinutes         int                  `json:"remaining_minutes"`
	ModelName                string               `json:"model_name,omitempty"`
	StartedAt                time.Time            `json:"started_at"`
	FinishedAt               time.Time            `json:"finished_at"`
	Duration                 time.Duration        `json:"duration"`
	IntakeHalted             bool                 `json:"intake_halted"`
	OutboxInitialExecuting   int                  `json:"outbox_initial_executing"`
	OutboxFlushed            int                  `json:"outbox_flushed"`
	OutboxMarkedUncertain    int                  `json:"outbox_marked_uncertain"`
	OutboxExecutingRemaining int                  `json:"outbox_executing_remaining"`
	InterruptedTurns         []string             `json:"interrupted_turns"`
	InterruptedJobs          []string             `json:"interrupted_jobs"`
	SignerCleanup            *SignerCleanupReport `json:"signer_cleanup,omitempty"`
	WALCheckpoint            WALCheckpointResult  `json:"wal_checkpoint"`
	AuditRecorded            bool                 `json:"audit_recorded"`
	Errors                   []string             `json:"errors,omitempty"`
}

// PowerStatus is the hub UPS/power snapshot for P18 status strip, P28 step 11, and /healthz.
type PowerStatus struct {
	State            string       `json:"state"` // "on_mains" | "on_battery" | "draining" | "not_detected"
	Present          bool         `json:"present"`
	OnBattery        bool         `json:"on_battery"`
	Flushed          bool         `json:"flushed,omitempty"`
	ModelName        string       `json:"model_name,omitempty"`
	BatteryPercent   int          `json:"battery_percent"`
	RemainingMinutes int          `json:"remaining_minutes"`
	Since            time.Time    `json:"since,omitempty"`
	LastDrainAt      time.Time    `json:"last_drain_at,omitempty"`
	LastDrainReport  *DrainReport `json:"last_drain_report,omitempty"`
	LastReadAt       time.Time    `json:"last_read_at,omitempty"`
	LastError        string       `json:"last_error,omitempty"`
}

// UPSConfig configures a UPSMonitor (WP-514 [Approved A14]).
type UPSConfig struct {
	BootID           string
	Store            *store.Store
	Reader           UPSReader       // default NewSystemUPSReader() (`pmset -g batt` on darwin, noop elsewhere)
	PollInterval     time.Duration   // default DefaultUPSPollInterval (10 s)
	DrainPercent     int             // default DefaultUPSDrainPercent (20%)
	DrainMinutes     int             // default DefaultUPSDrainMinutes (5 min)
	OutboxFlushWait  time.Duration   // default DefaultUPSOutboxFlushWait (5 s)
	DrainHardTimeout time.Duration   // default DefaultUPSDrainHardTimeout (45 s, < 60 s)
	Alerts           AlertRaiser     // raises ups_on_battery & ups_shutdown_pending via internal/alerts
	AlertClearer     AlertClearer    // optional; if Alerts implements AlertClearer, auto-detected
	Audit            AuditSink       // writes hash-chained hub.power_drain audit row
	SignerCleaner    SignerCleaner   // runs guild-signer cleanup --all-interrupted during drain
	WALCheckpointer  WALCheckpointer // default CheckpointWAL
	Hooks            UPSDrainHooks
	Now              func() time.Time // default time.Now
	Logger           *slog.Logger     // default slog.Default()
}

// UPSMonitor watches the hub UPS via `pmset -g batt` (or an injected UPSReader), exposes live
// PowerStatus() and hubstatus.UPSSource, raises/resolves UPS alerts via internal/alerts, and
// executes clean power-loss drain when battery drops to or below the drain threshold.
type UPSMonitor struct {
	cfg     UPSConfig
	clearer AlertClearer

	mu               sync.RWMutex
	status           PowerStatus
	onBatteryAlerted bool
	shutdownAlerted  bool
	powerGuardSet    bool
	intakeHalted     bool
	drainInProgress  bool
	drainCompleted   bool

	drainMu sync.Mutex // serializes clean drain execution
}

// NewUPSMonitor constructs a UPSMonitor initialized to PowerStateNotDetected until first Poll.
func NewUPSMonitor(cfg UPSConfig) (*UPSMonitor, error) {
	if cfg.Store == nil {
		return nil, errors.New("recovery: ups monitor requires store")
	}
	if cfg.Reader == nil {
		cfg.Reader = NewSystemUPSReader()
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = DefaultUPSPollInterval
	}
	if cfg.DrainPercent <= 0 {
		cfg.DrainPercent = DefaultUPSDrainPercent
	}
	if cfg.DrainMinutes <= 0 {
		cfg.DrainMinutes = DefaultUPSDrainMinutes
	}
	if cfg.OutboxFlushWait <= 0 {
		cfg.OutboxFlushWait = DefaultUPSOutboxFlushWait
	}
	if cfg.DrainHardTimeout <= 0 {
		cfg.DrainHardTimeout = DefaultUPSDrainHardTimeout
	}
	if cfg.WALCheckpointer == nil {
		cfg.WALCheckpointer = WALCheckpointerFunc(CheckpointWAL)
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	clearer := cfg.AlertClearer
	if clearer == nil {
		if c, ok := cfg.Alerts.(AlertClearer); ok {
			clearer = c
		}
	}

	return &UPSMonitor{
		cfg:     cfg,
		clearer: clearer,
		status: PowerStatus{
			State: PowerStateNotDetected,
		},
	}, nil
}

// PowerStatus returns the latest hub power / UPS snapshot.
func (m *UPSMonitor) PowerStatus() PowerStatus {
	m.mu.RLock()
	defer m.mu.RUnlock()
	st := m.status
	if m.status.LastDrainReport != nil {
		cp := *m.status.LastDrainReport
		cp.InterruptedTurns = append([]string(nil), cp.InterruptedTurns...)
		cp.InterruptedJobs = append([]string(nil), cp.InterruptedJobs...)
		cp.Errors = append([]string(nil), cp.Errors...)
		st.LastDrainReport = &cp
	}
	return st
}

// UPSSnapshot implements hubstatus.UPSSource for P18 status strip, HubStatus proto, and P28 step 11.
func (m *UPSMonitor) UPSSnapshot(_ context.Context) hubstatus.UPSSnapshot {
	ps := m.PowerStatus()
	snap := hubstatus.UPSSnapshot{
		Present:     ps.Present,
		Name:        ps.ModelName,
		OnBattery:   ps.OnBattery,
		Percent:     int32(ps.BatteryPercent),   //nolint:gosec // clamped 0..100
		MinutesLeft: int32(ps.RemainingMinutes), //nolint:gosec // small minute count
	}
	if !ps.Since.IsZero() {
		snap.Since = ps.Since.UTC().UnixMilli()
	}
	if !ps.LastDrainAt.IsZero() {
		snap.LastDrainAt = ps.LastDrainAt.UTC().UnixMilli()
	}
	switch ps.State {
	case PowerStateNotDetected:
		snap.Source = "none"
		snap.State = v1.UpsState_UPS_STATE_NONE
	case PowerStateOnMains:
		snap.Source = "mains"
		snap.State = v1.UpsState_UPS_STATE_NORMAL
	case PowerStateOnBattery:
		snap.Source = "battery"
		snap.State = v1.UpsState_UPS_STATE_ON_BATTERY
	case PowerStateDraining:
		snap.Source = "battery"
		snap.State = v1.UpsState_UPS_STATE_DRAINING
	case PowerStateFlushing:
		snap.Source = "battery"
		snap.State = v1.UpsState_UPS_STATE_FLUSHING
	default:
		snap.Source = "unknown"
		snap.State = v1.UpsState_UPS_STATE_UNSPECIFIED
	}
	return snap
}

// Run polls the UPS at PollInterval until ctx is cancelled.
func (m *UPSMonitor) Run(ctx context.Context) error {
	// Take an immediate reading on startup so P18 and P28 step 11 see the UPS right away.
	if _, err := m.Poll(ctx); err != nil && !errors.Is(err, context.Canceled) {
		m.cfg.Logger.Warn("ups: initial poll failed", "err", err)
	}
	ticker := time.NewTicker(m.cfg.PollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if _, err := m.Poll(ctx); err != nil && !errors.Is(err, context.Canceled) {
				m.cfg.Logger.Warn("ups: poll failed", "err", err)
			}
		}
	}
}

// Poll performs one UPS reading, updates PowerStatus, raises or clears alerts via internal/alerts,
// and executes Clean Drain when battery drops to or below the drain threshold.
func (m *UPSMonitor) Poll(ctx context.Context) (PowerStatus, error) {
	reading, err := m.cfg.Reader.Read(ctx)
	now := m.cfg.Now().UTC()
	if err != nil {
		m.mu.Lock()
		m.status.LastReadAt = now
		m.status.LastError = err.Error()
		st := m.status
		m.mu.Unlock()
		return st, err
	}
	return m.applyReading(ctx, reading, now)
}

func (m *UPSMonitor) shouldTriggerDrain(reading UPSReading) bool {
	if !reading.Present || !reading.OnBattery {
		return false
	}
	if reading.Percent <= m.cfg.DrainPercent {
		return true
	}
	if reading.EstimateKnown && reading.MinutesLeft > 0 && reading.MinutesLeft <= m.cfg.DrainMinutes {
		return true
	}
	return false
}

func (m *UPSMonitor) applyReading(ctx context.Context, reading UPSReading, now time.Time) (PowerStatus, error) {
	var (
		prevState        string
		needBatteryAlert bool
		needClearAlerts  bool
		needPowerGuardOn bool
		needPowerGuardOf bool
		needResumeIntake bool
		needDrain        bool
		notifyChange     bool
	)

	m.mu.Lock()
	prevState = m.status.State
	m.status.LastReadAt = now
	m.status.LastError = ""
	m.status.Present = reading.Present
	m.status.OnBattery = reading.OnBattery
	m.status.ModelName = reading.ModelName
	m.status.BatteryPercent = reading.Percent
	m.status.RemainingMinutes = reading.MinutesLeft

	switch {
	case !reading.Present:
		m.status.State = PowerStateNotDetected
		m.status.Flushed = false
		if prevState != PowerStateNotDetected {
			m.status.Since = now
			notifyChange = true
		}
		if m.onBatteryAlerted || m.shutdownAlerted {
			needClearAlerts = true
		}
		if m.powerGuardSet {
			needPowerGuardOf = true
		}
		if m.intakeHalted {
			needResumeIntake = true
		}
		m.drainCompleted = false

	case !reading.OnBattery:
		m.status.State = PowerStateOnMains
		m.status.Flushed = false
		if prevState != PowerStateOnMains {
			m.status.Since = now
			notifyChange = true
		}
		if m.onBatteryAlerted || m.shutdownAlerted {
			needClearAlerts = true
		}
		if m.powerGuardSet {
			needPowerGuardOf = true
		}
		if m.intakeHalted {
			needResumeIntake = true
		}
		m.drainCompleted = false

	default:
		// Running on UPS battery!
		if !m.onBatteryAlerted {
			needBatteryAlert = true
		}
		if !m.powerGuardSet {
			needPowerGuardOn = true
		}
		if m.shouldTriggerDrain(reading) {
			if !m.drainInProgress && !m.drainCompleted {
				m.status.State = PowerStateDraining
				if prevState != PowerStateDraining {
					m.status.Since = now
					notifyChange = true
				}
				needDrain = true
			}
		} else if !m.drainInProgress && !m.drainCompleted {
			m.status.State = PowerStateOnBattery
			if prevState != PowerStateOnBattery {
				m.status.Since = now
				notifyChange = true
			}
		}
	}
	snapAfter := m.status
	m.mu.Unlock()

	var errs []error

	// Raise `ups_on_battery` critical alert on transition to battery (strictly via alerts port).
	if needBatteryAlert {
		if m.cfg.Alerts != nil {
			if err := m.cfg.Alerts.Raise(ctx, AlertOccurrence{
				Kind:       AlertKindUPSOnBattery,
				Severity:   AlertSeverityCritical,
				Source:     "ups",
				SubjectRef: reading.ModelName,
				DedupeKey:  UPSOnBatteryDedupeKey,
				Detail: map[string]any{
					"state":             snapAfter.State,
					"model_name":        reading.ModelName,
					"battery_percent":   reading.Percent,
					"remaining_minutes": reading.MinutesLeft,
				},
			}); err != nil {
				errs = append(errs, fmt.Errorf("raise ups_on_battery alert: %w", err))
			} else {
				m.mu.Lock()
				m.onBatteryAlerted = true
				m.mu.Unlock()
			}
		} else {
			m.mu.Lock()
			m.onBatteryAlerted = true
			m.mu.Unlock()
		}
	}

	// Hold/release new build jobs via power guard.
	if needPowerGuardOn {
		if m.cfg.Hooks.SetPowerGuard != nil {
			if err := m.cfg.Hooks.SetPowerGuard(ctx, true); err != nil {
				errs = append(errs, fmt.Errorf("engage build power guard: %w", err))
			}
		}
		m.mu.Lock()
		m.powerGuardSet = true
		m.mu.Unlock()
	}
	if needPowerGuardOf {
		if m.cfg.Hooks.SetPowerGuard != nil {
			if err := m.cfg.Hooks.SetPowerGuard(ctx, false); err != nil {
				errs = append(errs, fmt.Errorf("clear build power guard: %w", err))
			}
		}
		m.mu.Lock()
		m.powerGuardSet = false
		m.mu.Unlock()
	}
	if needResumeIntake {
		if m.cfg.Hooks.ResumeIntake != nil {
			if err := m.cfg.Hooks.ResumeIntake(ctx); err != nil {
				errs = append(errs, fmt.Errorf("resume intake on mains return: %w", err))
			}
		}
		m.mu.Lock()
		m.intakeHalted = false
		m.mu.Unlock()
	}

	// Resolve active UPS alerts when mains power returns.
	if needClearAlerts {
		if m.clearer != nil {
			if err := m.clearer.Clear(ctx, UPSShutdownPendingDedupeKey); err != nil {
				errs = append(errs, fmt.Errorf("clear ups_shutdown_pending alert: %w", err))
			}
			if err := m.clearer.Clear(ctx, UPSOnBatteryDedupeKey); err != nil {
				errs = append(errs, fmt.Errorf("clear ups_on_battery alert: %w", err))
			}
		}
		m.mu.Lock()
		m.onBatteryAlerted = false
		m.shutdownAlerted = false
		m.mu.Unlock()
	}

	if notifyChange && m.cfg.Hooks.OnStatusChange != nil {
		m.cfg.Hooks.OnStatusChange(m.PowerStatus())
	}

	// Execute clean drain when battery drops to or below drain threshold.
	if needDrain {
		if _, derr := m.executeCleanDrain(ctx, reading); derr != nil {
			errs = append(errs, derr)
		}
	}

	return m.PowerStatus(), errors.Join(errs...)
}

// ExecuteCleanDrain performs the full idempotent WP-514 clean power-loss drain sequence:
//  1. Raises critical `ups_shutdown_pending` alert via internal/alerts;
//  2. Halts intake of new turns, build jobs, and outbox dispatches;
//  3. Briefly flushes in-flight Executing outbox rows, then transitions any remaining Executing rows
//     to Uncertain so strictly ZERO Executing outbox rows remain;
//  4. Marks live turns and build jobs Interrupted with reason "power_loss_drain";
//  5. Runs `guild-signer cleanup --all-interrupted` (zero RAM disks / temp keychains left);
//  6. Checkpoints SQLite WAL (`PRAGMA wal_checkpoint(TRUNCATE)`);
//  7. Writes hash-chained `hub.power_drain` audit record and performs a final WAL checkpoint.
func (m *UPSMonitor) ExecuteCleanDrain(ctx context.Context) (DrainReport, error) {
	ps := m.PowerStatus()
	return m.executeCleanDrain(ctx, UPSReading{
		Present:     ps.Present,
		OnBattery:   true,
		Percent:     ps.BatteryPercent,
		MinutesLeft: ps.RemainingMinutes,
		ModelName:   ps.ModelName,
	})
}

func (m *UPSMonitor) executeCleanDrain(parentCtx context.Context, reading UPSReading) (DrainReport, error) {
	m.drainMu.Lock()
	defer m.drainMu.Unlock()

	m.mu.Lock()
	if m.drainCompleted && m.status.LastDrainReport != nil {
		cp := *m.status.LastDrainReport
		m.mu.Unlock()
		return cp, nil
	}
	m.drainInProgress = true
	m.status.State = PowerStateDraining
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		m.drainInProgress = false
		m.mu.Unlock()
	}()

	drainCtx, cancel := context.WithTimeout(parentCtx, m.cfg.DrainHardTimeout)
	defer cancel()

	started := m.cfg.Now().UTC()
	rep := DrainReport{
		BootID:           m.cfg.BootID,
		Reason:           EndReasonPowerLossDrain,
		BatteryPercent:   reading.Percent,
		RemainingMinutes: reading.MinutesLeft,
		ModelName:        reading.ModelName,
		StartedAt:        started,
		InterruptedTurns: []string{},
		InterruptedJobs:  []string{},
	}

	var errs []error

	// 1. Raise critical `ups_shutdown_pending` alert routed to on-duty primary via internal/alerts.
	if m.cfg.Alerts != nil {
		if err := m.cfg.Alerts.Raise(drainCtx, AlertOccurrence{
			Kind:       AlertKindUPSShutdownPending,
			Severity:   AlertSeverityCritical,
			Source:     "ups",
			SubjectRef: reading.ModelName,
			DedupeKey:  UPSShutdownPendingDedupeKey,
			Detail: map[string]any{
				"state":             PowerStateDraining,
				"model_name":        reading.ModelName,
				"battery_percent":   reading.Percent,
				"remaining_minutes": reading.MinutesLeft,
				"reason":            EndReasonPowerLossDrain,
			},
		}); err != nil {
			errs = append(errs, fmt.Errorf("raise ups_shutdown_pending alert: %w", err))
			rep.Errors = append(rep.Errors, err.Error())
		} else {
			m.mu.Lock()
			m.shutdownAlerted = true
			m.mu.Unlock()
		}
	}

	// 2. Halt intake of new turns, build jobs, and outbox dispatches.
	if m.cfg.Hooks.HaltTurnIntake != nil {
		if err := m.cfg.Hooks.HaltTurnIntake(drainCtx, EndReasonPowerLossDrain); err != nil {
			errs = append(errs, fmt.Errorf("halt turn intake: %w", err))
			rep.Errors = append(rep.Errors, err.Error())
		}
	}
	if m.cfg.Hooks.HaltBuildIntake != nil {
		if err := m.cfg.Hooks.HaltBuildIntake(drainCtx, EndReasonPowerLossDrain); err != nil {
			errs = append(errs, fmt.Errorf("halt build intake: %w", err))
			rep.Errors = append(rep.Errors, err.Error())
		}
	}
	if m.cfg.Hooks.HaltOutboxIntake != nil {
		if err := m.cfg.Hooks.HaltOutboxIntake(drainCtx); err != nil {
			errs = append(errs, fmt.Errorf("halt outbox intake: %w", err))
			rep.Errors = append(rep.Errors, err.Error())
		}
	}
	rep.IntakeHalted = true
	m.mu.Lock()
	m.intakeHalted = true
	m.mu.Unlock()

	// 3. Wait briefly for in-flight Executing outbox rows to finish naturally, then deliberately
	// transition any remaining Executing rows to Uncertain so ZERO Executing rows remain.
	initialExec, err := countExecutingOutbox(drainCtx, m.cfg.Store)
	if err != nil {
		errs = append(errs, fmt.Errorf("count initial executing outbox rows: %w", err))
		rep.Errors = append(rep.Errors, err.Error())
	}
	rep.OutboxInitialExecuting = initialExec

	remainingAfterWait := initialExec
	if initialExec > 0 {
		remainingAfterWait, err = waitForExecutingOutboxFlush(drainCtx, m.cfg.Store, m.cfg.OutboxFlushWait)
		if err != nil {
			errs = append(errs, fmt.Errorf("wait outbox flush: %w", err))
			rep.Errors = append(rep.Errors, err.Error())
		}
		if initialExec > remainingAfterWait {
			rep.OutboxFlushed = initialExec - remainingAfterWait
		}
	}

	if remainingAfterWait > 0 {
		var marked int
		if m.cfg.Hooks.DrainExecutingOutbox != nil {
			marked, err = m.cfg.Hooks.DrainExecutingOutbox(drainCtx)
		} else {
			marked, err = transitionExecutingOutboxToUncertain(drainCtx, m.cfg.Store, m.cfg.Now().UTC(), EndReasonPowerLossDrain)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("drain remaining executing outbox rows: %w", err))
			rep.Errors = append(rep.Errors, err.Error())
		}
		rep.OutboxMarkedUncertain = marked
	}

	finalExec, err := countExecutingOutbox(drainCtx, m.cfg.Store)
	if err != nil {
		errs = append(errs, fmt.Errorf("verify zero executing outbox rows: %w", err))
		rep.Errors = append(rep.Errors, err.Error())
	}
	rep.OutboxExecutingRemaining = finalExec

	// 4. Mark running turns and running/preparing build jobs Interrupted with reason "power_loss_drain".
	if m.cfg.Hooks.InterruptLiveTurns != nil {
		if err := m.cfg.Hooks.InterruptLiveTurns(drainCtx, EndReasonPowerLossDrain); err != nil {
			errs = append(errs, fmt.Errorf("interrupt live turns hook: %w", err))
			rep.Errors = append(rep.Errors, err.Error())
		}
	}
	if m.cfg.Hooks.CancelLiveBuilds != nil {
		if err := m.cfg.Hooks.CancelLiveBuilds(drainCtx, EndReasonPowerLossDrain); err != nil {
			errs = append(errs, fmt.Errorf("cancel live builds hook: %w", err))
			rep.Errors = append(rep.Errors, err.Error())
		}
	}

	intTurns, intJobs, err := interruptWorkForPowerDrain(drainCtx, m.cfg.Store, m.cfg.Now().UTC())
	if err != nil {
		errs = append(errs, fmt.Errorf("mark running work interrupted for power_loss_drain: %w", err))
		rep.Errors = append(rep.Errors, err.Error())
	}
	rep.InterruptedTurns = intTurns
	rep.InterruptedJobs = intJobs

	// 5. Run `guild-signer cleanup --all-interrupted` and reconcile open signing sessions.
	if m.cfg.SignerCleaner != nil {
		srep, serr := m.cfg.SignerCleaner.CleanupAllInterrupted(drainCtx)
		srep.Invoked = true
		if srep.CleanedJobs == nil {
			srep.CleanedJobs = []string{}
		}
		if srep.OrphanRAMDisks == nil {
			srep.OrphanRAMDisks = []string{}
		}
		rep.SignerCleanup = &srep

		sessionState := "cleaned"
		if serr != nil || srep.IncompleteCount > 0 || len(srep.Errors) > 0 {
			sessionState = "cleanup_incomplete"
			if serr != nil {
				errs = append(errs, fmt.Errorf("signer cleanup during power drain: %w", serr))
				rep.Errors = append(rep.Errors, serr.Error())
			}
			if m.cfg.Alerts != nil {
				_ = m.cfg.Alerts.Raise(drainCtx, AlertOccurrence{
					Kind:       AlertKindSigningCleanupFailed,
					Severity:   AlertSeverityCritical,
					Source:     "signer",
					SubjectRef: m.cfg.BootID,
					DedupeKey:  AlertKindSigningCleanupFailed + ":power_drain:" + m.cfg.BootID,
					Detail: map[string]any{
						"reason":           EndReasonPowerLossDrain,
						"incomplete_count": srep.IncompleteCount,
					},
				})
			}
		}
		nowMs := m.cfg.Now().UTC().UnixMilli()
		if err := m.cfg.Store.Tx(drainCtx, func(w *store.Writer) error {
			_, uerr := w.ExecContext(drainCtx, `
				UPDATE signing_session
				SET state = ?, closed_at = ?
				WHERE state IN ('open', 'ready')`, sessionState, nowMs)
			return uerr
		}); err != nil {
			errs = append(errs, fmt.Errorf("reconcile signing_session during power drain: %w", err))
			rep.Errors = append(rep.Errors, err.Error())
		}
	}

	// 6. Checkpoint SQLite WAL (`PRAGMA wal_checkpoint(TRUNCATE)`).
	cpRes, cpErr := m.cfg.WALCheckpointer.CheckpointWAL(drainCtx, m.cfg.Store)
	if cpErr != nil {
		errs = append(errs, fmt.Errorf("wal checkpoint: %w", cpErr))
		rep.Errors = append(rep.Errors, cpErr.Error())
	}
	rep.WALCheckpoint = cpRes

	finished := m.cfg.Now().UTC()
	rep.FinishedAt = finished
	rep.Duration = finished.Sub(started)

	// 7. Write hash-chained `hub.power_drain` audit row, then checkpoint WAL again so the audit
	// record itself is flushed out of the WAL before macOS cuts power at 10%.
	if m.cfg.Audit != nil {
		signerCleaned := 0
		if rep.SignerCleanup != nil {
			signerCleaned = len(rep.SignerCleanup.CleanedJobs)
		}
		if aerr := m.cfg.Audit.Record(drainCtx, AuditEvent{
			Actor:  "system",
			Action: AuditActionHubPowerDrain,
			Target: m.cfg.BootID,
			Details: map[string]any{
				"boot_id":                    m.cfg.BootID,
				"reason":                     EndReasonPowerLossDrain,
				"model_name":                 reading.ModelName,
				"battery_percent":            reading.Percent,
				"remaining_minutes":          reading.MinutesLeft,
				"intake_halted":              rep.IntakeHalted,
				"outbox_initial_executing":   rep.OutboxInitialExecuting,
				"outbox_flushed":             rep.OutboxFlushed,
				"outbox_marked_uncertain":    rep.OutboxMarkedUncertain,
				"outbox_executing_remaining": rep.OutboxExecutingRemaining,
				"interrupted_turns":          len(rep.InterruptedTurns),
				"interrupted_jobs":           len(rep.InterruptedJobs),
				"signer_cleaned_jobs":        signerCleaned,
				"wal_busy":                   rep.WALCheckpoint.Busy,
				"wal_log_frames":             rep.WALCheckpoint.LogFrames,
				"wal_checkpointed":           rep.WALCheckpoint.Checkpointed,
				"duration_ms":                rep.Duration.Milliseconds(),
			},
		}); aerr != nil {
			errs = append(errs, fmt.Errorf("record hub.power_drain audit row: %w", aerr))
			rep.Errors = append(rep.Errors, aerr.Error())
		} else {
			rep.AuditRecorded = true
			if cp2, cp2Err := m.cfg.WALCheckpointer.CheckpointWAL(drainCtx, m.cfg.Store); cp2Err == nil {
				rep.WALCheckpoint = cp2
			}
		}
	}

	finalFinished := m.cfg.Now().UTC()
	rep.FinishedAt = finalFinished
	rep.Duration = finalFinished.Sub(started)

	repCopy := rep
	m.mu.Lock()
	m.drainCompleted = true
	m.status.State = PowerStateDraining
	m.status.Flushed = cpErr == nil
	m.status.LastDrainAt = finalFinished
	m.status.LastDrainReport = &repCopy
	m.mu.Unlock()

	if m.cfg.Hooks.OnStatusChange != nil {
		m.cfg.Hooks.OnStatusChange(m.PowerStatus())
	}
	if m.cfg.Hooks.OnDrainComplete != nil {
		m.cfg.Hooks.OnDrainComplete(drainCtx, rep)
	}

	return rep, errors.Join(errs...)
}

func countExecutingOutbox(ctx context.Context, st *store.Store) (int, error) {
	var n int
	err := st.Read(ctx, func(rd *store.Reader) error {
		return rd.QueryRowContext(ctx, `SELECT COUNT(*) FROM side_effect WHERE state = 'Executing'`).Scan(&n)
	})
	return n, err
}

func waitForExecutingOutboxFlush(ctx context.Context, st *store.Store, maxWait time.Duration) (int, error) {
	n, err := countExecutingOutbox(ctx, st)
	if err != nil || n == 0 || maxWait <= 0 {
		return n, err
	}
	timer := time.NewTimer(maxWait)
	defer timer.Stop()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return n, ctx.Err()
		case <-timer.C:
			return countExecutingOutbox(ctx, st)
		case <-ticker.C:
			n, err = countExecutingOutbox(ctx, st)
			if err != nil || n == 0 {
				return n, err
			}
		}
	}
}

func interruptWorkForPowerDrain(ctx context.Context, st *store.Store, now time.Time) (turnsOut []string, jobsOut []string, err error) {
	turnsOut = []string{}
	jobsOut = []string{}
	nowMs := now.UTC().UnixMilli()

	err = st.Tx(ctx, func(w *store.Writer) error {
		// 1. Live turns -> Interrupted (reason = power_loss_drain).
		type turnRow struct {
			ID       string
			ThreadID string
		}
		trows, err := w.QueryContext(ctx, `
			SELECT id, thread_id FROM turn
			WHERE state IN ('Starting', 'Running', 'Steering')
			ORDER BY COALESCE(started_at, 0) ASC, id ASC`)
		if err != nil {
			return fmt.Errorf("query live turns for power drain: %w", err)
		}
		defer func() { _ = trows.Close() }()
		var liveTurns []turnRow
		for trows.Next() {
			var r turnRow
			if err := trows.Scan(&r.ID, &r.ThreadID); err != nil {
				return err
			}
			liveTurns = append(liveTurns, r)
		}
		if err := trows.Err(); err != nil {
			return err
		}
		_ = trows.Close()

		for _, t := range liveTurns {
			if _, err := w.ExecContext(ctx, `
				UPDATE turn
				SET state = 'Interrupted', ended_at = ?, end_reason = ?
				WHERE id = ? AND state IN ('Starting', 'Running', 'Steering')`,
				nowMs, EndReasonPowerLossDrain, t.ID); err != nil {
				return fmt.Errorf("mark turn %s interrupted for power drain: %w", t.ID, err)
			}
			if _, err := w.ExecContext(ctx, `
				UPDATE thread SET status = 'Interrupted', updated_at = ?
				WHERE id = ?`,
				nowMs, t.ThreadID); err != nil {
				return fmt.Errorf("mark thread %s interrupted for power drain: %w", t.ThreadID, err)
			}
			banner, err := queryInterruptedBanner(ctx, w, t.ThreadID, t.ID, true)
			if err != nil {
				return err
			}
			payload, err := json.Marshal(threadInterruptedEvent{
				ThreadID:  t.ThreadID,
				TurnID:    t.ID,
				Reason:    EndReasonPowerLossDrain,
				Confirmed: banner.ConfirmedIDs,
				Uncertain: banner.UncertainIDs,
			})
			if err != nil {
				return err
			}
			if _, err := w.AppendEvent(ctx, "thread:"+t.ThreadID, "thread.interrupted", payload); err != nil {
				return err
			}
			turnsOut = append(turnsOut, t.ID)
		}

		// 2. Live build jobs -> Interrupted (reason = power_loss_drain), preserving partial log_blob.
		type jobRow struct {
			ID      string
			LogBlob sql.NullString
		}
		jrows, err := w.QueryContext(ctx, `
			SELECT id, log_blob FROM build_job
			WHERE state IN ('Preparing', 'Running')
			ORDER BY enqueued_at ASC, id ASC`)
		if err != nil {
			return fmt.Errorf("query live build jobs for power drain: %w", err)
		}
		defer func() { _ = jrows.Close() }()
		var liveJobs []jobRow
		for jrows.Next() {
			var r jobRow
			if err := jrows.Scan(&r.ID, &r.LogBlob); err != nil {
				return err
			}
			liveJobs = append(liveJobs, r)
		}
		if err := jrows.Err(); err != nil {
			return err
		}
		_ = jrows.Close()

		for _, j := range liveJobs {
			summary := "hub draining cleanly due to low UPS battery"
			if _, err := w.ExecContext(ctx, `
				UPDATE build_job
				SET state = 'Interrupted',
				    ended_at = ?,
				    end_reason = ?,
				    summary = CASE WHEN summary IS NULL OR summary = '' THEN ? ELSE summary END
				WHERE id = ? AND state IN ('Preparing', 'Running')`,
				nowMs, EndReasonPowerLossDrain, summary, j.ID); err != nil {
				return fmt.Errorf("mark build job %s interrupted for power drain: %w", j.ID, err)
			}
			payload, err := json.Marshal(buildJobEndedEvent{
				JobID:     j.ID,
				State:     "Interrupted",
				EndReason: EndReasonPowerLossDrain,
				Summary:   summary,
				LogBlob:   j.LogBlob.String,
			})
			if err != nil {
				return err
			}
			if _, err := w.AppendEvent(ctx, "job:"+j.ID, "build.job.ended", payload); err != nil {
				return err
			}
			if _, err := w.AppendEvent(ctx, "buildq", "build.job.ended", payload); err != nil {
				return err
			}
			jobsOut = append(jobsOut, j.ID)
		}
		return nil
	})
	sort.Strings(turnsOut)
	sort.Strings(jobsOut)
	return turnsOut, jobsOut, err
}
