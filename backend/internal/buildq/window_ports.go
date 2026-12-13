package buildq

import (
	"context"
	"errors"
	"log/slog"
	"time"

	connect "connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/mempressure"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// Canonical exclusive window wire errors (contracts/errors.md, admin.proto, R1, R14, R37).
var (
	ErrNoHeavyJobs = &WireError{
		Code:    connect.CodeFailedPrecondition,
		Reason:  "no_heavy_jobs",
		Message: "no heavy job is waiting for the exclusive window",
	}
	ErrWindowNotNeeded = &WireError{
		Code:    connect.CodeFailedPrecondition,
		Reason:  "window_not_needed",
		Message: "exclusive heavy-job window is not needed on this hub right now",
	}
	ErrWindowAlreadyActive = &WireError{
		Code:    connect.CodeFailedPrecondition,
		Reason:  "window_already_active",
		Message: "exclusive heavy-job window is already draining or active",
	}
)

// Canonical audit actions and stream event identifiers for WP-114 (Dev Plan §3.15, §19.8, R16).
const (
	AuditActionWindowManualStarted = "window.manual_started"
	AuditActionWindowEntered       = "hub.window_entered"
	AuditActionWindowLeft          = "hub.window_left"

	TopicHub       = "hub"
	EventHubWindow = "hub.window"

	DefaultManualWindowMaxDuration = 60 * time.Minute // R14, Dev Plan §19.8 [DC]
	DefaultWindowMemoryNormalHold  = 30 * time.Second // Dev Plan §19.8 step 6
	DefaultWindowPollInterval      = 500 * time.Millisecond
	DefaultDrainWarningAfter       = 20 * time.Minute // R14: P18 shows waiting turns after 20 min
)

// WindowPhase is the internal lifecycle state machine phase of the exclusive window controller
// (Dev Plan §19.8: closed -> draining -> open -> closing -> closed).
type WindowPhase string

const (
	WindowPhaseClosed   WindowPhase = "closed"
	WindowPhaseDraining WindowPhase = "draining"
	WindowPhaseOpen     WindowPhase = "open"
	WindowPhaseClosing  WindowPhase = "closing"
)

// WindowActiveReason explains why the exclusive window is scheduled, manual, inactive, or disabled
// (R37, Master Plan 21.10, Dev Plan §19.18).
type WindowActiveReason string

const (
	WindowReasonScheduled    WindowActiveReason = "scheduled"
	WindowReasonManual       WindowActiveReason = "manual"
	WindowReasonNotNeededNow WindowActiveReason = "not_needed_now"
	WindowReasonDisabled     WindowActiveReason = "disabled"
)

// WindowExecutionCaps holds the active hub resource caps applied while the exclusive window is open
// vs. closed. Every cap is strictly derived from limits.Caps (never raised above profile caps;
// Master Plan Part 21.4, R14, R46).
type WindowExecutionCaps struct {
	WindowOpen         bool   `json:"window_open"`
	HeavyBudgetBytes   uint64 `json:"heavy_budget_bytes"`   // Caps.WindowHeavyBudgetBytes() (4.5 GiB on lean) while open; Caps.BuildSlotBytes() when closed
	MaxSimulators      int    `json:"max_simulators"`       // Caps.SimulatorsInWindow() (1 on lean) while open; Caps.SimulatorsOnHub() when closed
	EmulatorAllowed    bool   `json:"emulator_allowed"`     // Caps.EmulatorOnHub() (false on lean, R56)
	HermesProcessesCap int    `json:"hermes_processes_cap"` // Caps.HermesProcessesInWindow() (1 on lean) while open; Caps.HermesProcesses() when closed
	MaxConcurrentJobs  int    `json:"max_concurrent_jobs"`  // Caps.BuildJobsOnHub() (strictly 1, R27)
}

// CleanupPassSlots captures the R12 window-relative clean-up and restore-drill clock times derived
// from `buildq.exclusive_window` (start + 1h30m, start + 2h30m, end + 30m; or 02:30/03:30/05:30
// when the window is disabled).
type CleanupPassSlots struct {
	NightlyCleanup string `json:"nightly_cleanup"`
	SundayCleanup  string `json:"sunday_cleanup"`
	RestoreDrill   string `json:"restore_drill"`
	WindowEnabled  bool   `json:"window_enabled"`
	WindowStart    string `json:"window_start"`
	WindowEnd      string `json:"window_end"`
}

// Map returns the derived schedule times keyed by canonical job name matching settings.proto
// (`cleanup_nightly`, `cleanup_sunday`, `restore_drill`).
func (s CleanupPassSlots) Map() map[string]string {
	return map[string]string{
		settings.DerivedJobCleanupNightly: s.NightlyCleanup,
		settings.DerivedJobCleanupSunday:  s.SundayCleanup,
		settings.DerivedJobRestoreDrill:   s.RestoreDrill,
	}
}

// WindowTurnInfo passes dynamic exclusive-window metadata to the turn scheduler (C4 turns) when
// pausing coding turns and reporter runs without killing already-running turns or Hermes chat.
type WindowTurnInfo struct {
	Start         string // configured HH:MM in hub local time
	End           string // effective HH:MM in hub local time (configured end or manual ends_by)
	StartAt       *int64 // unix ms UTC
	EndAt         *int64 // unix ms UTC
	Manual        bool
	StartedBy     string // member ID (manual run)
	StartedByName string // display name (manual run)
	StartedAt     *int64 // unix ms UTC (manual run)
}

// WindowSnapshot is the full point-in-time state exposed by ExclusiveWindowController for P18,
// HubStatus, stream `hub.window` events, and dynamic UI string rendering.
type WindowSnapshot struct {
	Phase                 WindowPhase         `json:"phase"`
	ProtoState            v1.WindowState      `json:"proto_state"`
	ActiveReason          WindowActiveReason  `json:"active_reason"`
	DisplayStatus         string              `json:"display_status"`
	Enabled               bool                `json:"enabled"`
	Effective             bool                `json:"effective"`
	Active                bool                `json:"active"` // true when window is open or closing (heavy jobs executing, coding turns paused)
	AcceptingNewHeavyJobs bool                `json:"accepting_new_heavy_jobs"`
	Draining              bool                `json:"draining"`
	CodingTurnsPaused     bool                `json:"coding_turns_paused"`
	Manual                bool                `json:"manual"`
	Start                 string              `json:"start"`          // configured HH:MM
	End                   string              `json:"end"`            // effective HH:MM (manual ends_by HH:MM during manual run, else configured HH:MM)
	ConfiguredEnd         string              `json:"configured_end"` // always configured HH:MM from setting
	Days                  []string            `json:"days"`
	TZ                    string              `json:"tz"`
	StartedBy             string              `json:"started_by,omitempty"`
	StartedByName         string              `json:"started_by_name,omitempty"`
	StartedAt             *int64              `json:"started_at,omitempty"`
	Reason                string              `json:"reason,omitempty"`
	EndsAt                *int64              `json:"ends_at,omitempty"`
	NextStartAt           *int64              `json:"next_start_at,omitempty"`
	NextEndAt             *int64              `json:"next_end_at,omitempty"`
	HeavyJobsWaiting      int32               `json:"heavy_jobs_waiting"`
	RunningCodingTurns    int                 `json:"running_coding_turns"`
	DrainElapsedMs        int64               `json:"drain_elapsed_ms,omitempty"`
	ConfigVersion         int64               `json:"config_version"`
	ExecutionCaps         WindowExecutionCaps `json:"execution_caps"`
	CleanupSlots          CleanupPassSlots    `json:"cleanup_slots"`
}

// ToWindowState projects WindowSnapshot onto the buildq.WindowState consumed by Queue routing,
// hub claiming, and ETA clamping. Active is true ONLY in phase `open` so `closing` never starts a
// new heavy job while allowing an already-running heavy job to finish cleanly.
func (s WindowSnapshot) ToWindowState() WindowState {
	ws := WindowState{
		Enabled:     s.Enabled,
		Active:      s.AcceptingNewHeavyJobs,
		Draining:    s.Draining,
		Start:       s.Start,
		End:         s.End,
		NextStartAt: cloneInt64(s.NextStartAt),
		NextEndAt:   cloneInt64(s.NextEndAt),
	}
	if s.Manual && s.StartedAt != nil {
		ws.Manual = &ManualWindowInfo{
			By:     s.StartedBy,
			ByName: s.StartedByName,
			At:     *s.StartedAt,
		}
	}
	return ws
}

// ToProto converts WindowSnapshot into the wire protobuf *guildhallv1.WindowStatus.
func (s WindowSnapshot) ToProto() *v1.WindowStatus {
	manualBy := s.StartedByName
	if manualBy == "" {
		manualBy = s.StartedBy
	}
	pb := &v1.WindowStatus{
		Enabled:          s.Enabled,
		Effective:        s.Effective,
		Active:           s.Active,
		Manual:           s.Manual,
		ManualBy:         manualBy,
		Start:            s.Start,
		End:              s.End,
		Days:             append([]string(nil), s.Days...),
		State:            s.ProtoState,
		HeavyJobsWaiting: s.HeavyJobsWaiting,
		ConfigVersion:    s.ConfigVersion,
	}
	if s.StartedAt != nil {
		pb.ManualAt = proto.Int64(*s.StartedAt)
	}
	if s.NextStartAt != nil {
		pb.NextStartAt = proto.Int64(*s.NextStartAt)
	}
	if s.NextEndAt != nil {
		pb.NextEndAt = proto.Int64(*s.NextEndAt)
	}
	return pb
}

// WindowEvent is emitted whenever the exclusive window state, schedule, eligibility, or manual
// run metadata changes. It accompanies the canonical `hub.window` proto event on topic `hub`.
type WindowEvent struct {
	State              string              `json:"state"`
	Phase              WindowPhase         `json:"phase"`
	ActiveReason       WindowActiveReason  `json:"active_reason"`
	DisplayStatus      string              `json:"display_status"`
	Enabled            bool                `json:"enabled"`
	Effective          bool                `json:"effective"`
	Active             bool                `json:"active"`
	Draining           bool                `json:"draining"`
	Manual             bool                `json:"manual"`
	Start              string              `json:"start"`
	End                string              `json:"end"`
	StartedBy          string              `json:"started_by,omitempty"`
	StartedByName      string              `json:"started_by_name,omitempty"`
	StartedAt          *int64              `json:"started_at,omitempty"`
	Reason             string              `json:"reason,omitempty"`
	EndsAt             *int64              `json:"ends_at,omitempty"`
	NextStartAt        *int64              `json:"next_start_at,omitempty"`
	NextEndAt          *int64              `json:"next_end_at,omitempty"`
	HeavyJobsWaiting   int32               `json:"heavy_jobs_waiting"`
	RunningCodingTurns int                 `json:"running_coding_turns"`
	ConfigVersion      int64               `json:"config_version"`
	ExecutionCaps      WindowExecutionCaps `json:"execution_caps"`
	CleanupSlots       CleanupPassSlots    `json:"cleanup_slots"`
	At                 int64               `json:"at"`
}

// ToHubWindowPayload converts WindowSnapshot into the wire *guildhallv1.HubWindowPayload sent on
// topic `hub` as event `hub.window` (stream.proto, R16).
func (s WindowSnapshot) ToHubWindowPayload() *v1.HubWindowPayload {
	pbWin := s.ToProto()
	payload := &v1.HubWindowPayload{
		Window: pbWin,
	}
	if s.Manual {
		payload.ManualBy = pbWin.GetManualBy()
		if s.StartedAt != nil {
			payload.ManualAt = proto.Int64(*s.StartedAt)
		}
	}
	return payload
}

// RunHeavyJobsNowInput carries the authenticated actor and context for AdminService.RunHeavyJobsNow
// (Master Plan R14, R36, R48, Dev Plan §19.8, admin.proto).
type RunHeavyJobsNowInput struct {
	ActorID        string
	ActorName      string
	Scope          string // optional project scope (e.g. "project:prj_1") for project-lead checks
	Reason         string
	IdempotencyKey string
	Client         string // e.g. "macos", "ios", "h5"
	Device         string // optional device ID for mobile/H5 emergency action audit
}

// RunHeavyJobsNowResult is returned by ExclusiveWindowController.RunHeavyJobsNow.
type RunHeavyJobsNowResult struct {
	Window WindowSnapshot
	EndsBy int64
}

// ToProto converts RunHeavyJobsNowResult to *guildhallv1.RunHeavyJobsNowResponse.
func (r RunHeavyJobsNowResult) ToProto() *v1.RunHeavyJobsNowResponse {
	return &v1.RunHeavyJobsNowResponse{
		Window: r.Window.ToProto(),
		EndsBy: r.EndsBy,
	}
}

// ---------- Ports for Peer Packages ----------

// WindowSettingsReader reads the live `buildq.exclusive_window` setting and version strictly via
// `internal/settings` (Dev Plan §1 boundary: buildq never queries `hub_setting` directly).
type WindowSettingsReader interface {
	ReadExclusiveWindow(ctx context.Context) (cfg settings.ExclusiveWindow, version int64, err error)
}

// SettingsRegistryWindowReader adapts *settings.Registry onto WindowSettingsReader using
// settings.Get[settings.ExclusiveWindow] (zero-glue wiring).
type SettingsRegistryWindowReader struct {
	Registry *settings.Registry
}

// ReadExclusiveWindow loads the typed `buildq.exclusive_window` setting and its version via
// `settings.Get[settings.ExclusiveWindow]`.
func (r SettingsRegistryWindowReader) ReadExclusiveWindow(ctx context.Context) (settings.ExclusiveWindow, int64, error) {
	if r.Registry == nil {
		return settings.DefaultExclusiveWindow(), 0, errors.New("buildq: settings registry is nil")
	}
	cfg, err := settings.Get[settings.ExclusiveWindow](ctx, r.Registry, settings.KeyExclusiveWindow)
	if err != nil {
		return settings.ExclusiveWindow{}, 0, err
	}
	entry, err := r.Registry.GetEntry(ctx, settings.KeyExclusiveWindow)
	if err != nil {
		return cfg, 0, nil
	}
	return cfg, entry.Version, nil
}

// TurnWindowController integrates C4 turns with WP-114: pauses starts of coding-executor turns
// (Claude Code, Codex, ACP) without killing running turns and keeps Hermes coordinator chat turns
// running/streaming (Dev Plan §19.8, R13, R14).
type TurnWindowController interface {
	EnterExclusiveWindow(ctx context.Context, info WindowTurnInfo)
	LeaveExclusiveWindow(ctx context.Context)
	RunningCodingTurns() int
	WindowDrained() bool
}

// ExecutorWindowController integrates C6/procwatch with WP-114: immediately stops idle coding
// executors upon entering draining and reports remaining live coding executor processes.
type ExecutorWindowController interface {
	StopIdleExecutors(ctx context.Context) int
	LiveCodingExecutors() int
}

// ReporterWindowController integrates C18 reports with WP-114: pauses reporter runs while the
// exclusive window is draining/open and resumes them when the window closes.
type ReporterWindowController interface {
	PauseReporters(ctx context.Context, reason string)
	ResumeReporters(ctx context.Context)
	ActiveReporterRuns() int
}

// HermesWindowCapController optionally integrates C5.1 Hermes process manager directly to drop live
// Hermes processes to Caps.HermesProcessesInWindow() (1 on lean) while chat continues streaming.
type HermesWindowCapController interface {
	SetExclusiveWindow(ctx context.Context, active bool) int
}

// WindowMemoryGuard reports the live memory pressure guard level (Dev Plan §19.8 step 6: Normal
// for 30 s before opening; Critical triggers closing after the running heavy job completes).
// *mempressure.Guard implements this interface directly.
type WindowMemoryGuard interface {
	Level() mempressure.Level
}

// WindowEventPublisher broadcasts `hub.window` events onto topic `hub` (R16).
// *stream.Hub implements this interface directly.
type WindowEventPublisher interface {
	Publish(ctx context.Context, topic, event string, payload any) error
}

// CleanupPriorityHook connects C21 cleanup / C20 scheduler to the exclusive window so derived
// clean-up passes (start + 1h30m, start + 2h30m; 02:30/03:30 when disabled) stay synchronized on
// window edits and keep priority between heavy jobs inside an open window (R12, WP-114 step 4).
type CleanupPriorityHook interface {
	OnCleanupScheduleUpdated(ctx context.Context, slots CleanupPassSlots)
	DueCleanupPass(ctx context.Context, now time.Time, slots CleanupPassSlots) (*SubmitSpec, bool)
}

// WindowCapsObserver receives active hub execution caps when entering and leaving the exclusive
// window (4.5 GiB heavy budget, 1 simulator, 1 Hermes live process on lean; restored on leave).
type WindowCapsObserver interface {
	ApplyWindowCaps(ctx context.Context, caps WindowExecutionCaps)
}

// WindowCapsObserverFunc adapts a function to WindowCapsObserver.
type WindowCapsObserverFunc func(ctx context.Context, caps WindowExecutionCaps)

// ApplyWindowCaps calls f(ctx, caps).
func (f WindowCapsObserverFunc) ApplyWindowCaps(ctx context.Context, caps WindowExecutionCaps) {
	f(ctx, caps)
}

// WindowControllerConfig configures ExclusiveWindowController. All caps come strictly from Caps;
// config values may lower a cap or timeout, never raise it above limits.Caps (AGENTS.md §3).
type WindowControllerConfig struct {
	Caps limits.Caps

	// Location is the hub local timezone (`tz: "hub_local"`). Defaults to time.Local.
	Location *time.Location

	// ManualMaxDuration caps on-demand "Run heavy jobs now" runs (default and maximum 60 min, R14).
	ManualMaxDuration time.Duration

	// MemoryNormalHold is the continuous Normal memory guard duration required before draining -> open
	// (default 30 s per Dev Plan §19.8 step 6). Zero uses the 30 s default; negative disables wait.
	MemoryNormalHold time.Duration

	// PollInterval is the background evaluation tick interval in Run(ctx) (default 500 ms so
	// `buildq.exclusive_window` reloads and transitions take effect well within < 2 s).
	PollInterval time.Duration

	// MaxHeavyBudgetBytes optionally lowers the heavy-job memory budget below Caps.WindowHeavyBudgetBytes()
	// (never raised above Caps.WindowHeavyBudgetBytes()).
	MaxHeavyBudgetBytes uint64

	// MaxSimulators optionally lowers the window simulator cap below Caps.SimulatorsInWindow()
	// (never raised above Caps.SimulatorsInWindow()).
	MaxSimulators int
}

// WindowControllerDeps holds injectable ports for ExclusiveWindowController. All optional ports
// are nil-safe so unit tests and incremental wiring stay clean.
type WindowControllerDeps struct {
	Queue         *Queue
	Store         *store.Store
	Settings      WindowSettingsReader
	Registry      *settings.Registry // convenience: auto-wrapped in SettingsRegistryWindowReader if Settings is nil
	Turns         TurnWindowController
	Executors     ExecutorWindowController
	Reporters     ReporterWindowController
	Hermes        HermesWindowCapController
	Nodes         NodeDirectory
	Cloud         CloudRunnerDirectory
	MemoryGuard   WindowMemoryGuard
	CleanupHook   CleanupPriorityHook
	CapsObserver  WindowCapsObserver
	Publisher     WindowEventPublisher
	Audit         AuditSink
	AuditLog      *audit.Log // convenience: auto-wrapped in AuditLogAdapter if Audit is nil
	Roles         RoleChecker
	OnWindowEvent func(WindowEvent)
	Now           func() time.Time
	Logger        *slog.Logger
}
