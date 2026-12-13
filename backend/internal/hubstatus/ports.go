package hubstatus

import (
	"context"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/disk"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/mempressure"
	"github.com/CodeByVoid/guildhall/backend/internal/profile"
)

// Canonical degraded reason what_to_do i18n keys (i18n/messages/{en,zh-Hans}.yaml, R48, Master Plan 21.12).
const (
	WhatToDoOnBattery      = "hub.status.onBattery.youCan"
	WhatToDoMemoryPressure = "hub.status.memory.youCan"
	WhatToDoDiskLow        = "hub.status.disk.youCan"
	WhatToDoQueuePaused    = "hub.status.queuePaused.youCan"
	WhatToDoWindowActive   = "hub.status.window.youCan"
)

// On-duty roster states reported in hub details and P18 status strip (Master Plan C24).
const (
	RosterStateOK   = "ok"
	RosterStateNone = "none"
	RosterStateGap  = "gap"
)

// DefaultMinBroadcastInterval is the Dev Plan §2.4 / Master Plan C24 HubStatus broadcast rate limit.
const DefaultMinBroadcastInterval = 2 * time.Second

// ---------- Read Ports ----------

// ProfileSource supplies the hub profile and resolved immutable caps.
type ProfileSource interface {
	ProfileSnapshot(ctx context.Context) ProfileSnapshot
}

// ProfileSnapshot mirrors profile.HubProfile plus cap summaries (never secrets).
type ProfileSnapshot struct {
	Name            limits.Name
	DisplayName     string
	DisplayKey      string
	DiskClass       limits.DiskClass
	MemoryBytes     uint64
	DataVolumeBytes uint64
	AutoName        limits.Name
	Forced          bool
	RestartNeeded   bool
	Caps            limits.Caps
}

// MemorySource supplies live memory guard status, swap wear, and episode statistics.
type MemorySource interface {
	MemorySnapshot(ctx context.Context) MemorySnapshot
}

// MemorySnapshot captures memory guard state without exposing secrets.
type MemorySnapshot struct {
	Level                  mempressure.Level
	Reasons                []string
	UsedBytes              uint64
	TotalBytes             uint64
	SwapUsedBytes          uint64
	SwapTotalBytes         uint64
	CompressedBytes        uint64
	SwapWritesTodayBytes   uint64
	SwapWearWarning        bool
	ChangedAt              time.Time
	CriticalEpisodeSamples int
	CriticalMedianSec      int64
}

// DiskSource supplies live disk space usage and threshold level (Master Plan 12.6).
type DiskSource interface {
	DiskSnapshot(ctx context.Context) DiskSnapshot
}

// DiskSnapshot captures data volume utilization and threshold tier 0..5.
type DiskSnapshot struct {
	Class       limits.DiskClass
	Level       disk.Level
	UsedPercent int
	UsedBytes   uint64
	FreeBytes   uint64
	TotalBytes  uint64
	ChangedAt   time.Time
}

// QueueSource supplies live build queue and build node counts/latencies.
type QueueSource interface {
	QueueSnapshot(ctx context.Context) QueueSnapshot
}

// QueueSnapshot captures live build queue state and p50/p95 queue wait metrics.
type QueueSnapshot struct {
	RunningCount     int32
	QueuedCount      int32
	Paused           bool
	PausedBy         string
	PausedAt         int64 // ms UTC; 0 if unset
	RunningJobID     string
	RunningRoute     string
	P50WaitMs        int64
	P95WaitMs        int64
	NodesOnline      int32
	NodesTotal       int32
	HeavyJobsWaiting int32
}

// WindowSource supplies live exclusive heavy-job window state (Master Plan 21.10, R37).
type WindowSource interface {
	WindowSnapshot(ctx context.Context) WindowSnapshot
}

// WindowSnapshot captures exclusive window configuration and runtime state.
// Start and End are live HH:MM values from config/settings, never hardcoded in user strings.
type WindowSnapshot struct {
	Enabled          bool
	Effective        bool
	Active           bool
	Manual           bool
	ManualBy         string
	ManualAt         int64 // ms UTC; 0 if unset
	Start            string
	End              string
	Days             []string
	NextStartAt      int64 // ms UTC; 0 if unset
	NextEndAt        int64 // ms UTC; 0 if unset
	State            v1.WindowState
	HeavyJobsWaiting int32
	ConfigVersion    int64
	Since            int64 // ms UTC; 0 if unset
	DrainingTurns    int32
}

// UPSSource supplies live UPS power source state (Master Plan C23, PROP-A14).
type UPSSource interface {
	UPSSnapshot(ctx context.Context) UPSSnapshot
}

// UPSSnapshot captures USB UPS presence, battery status, and drain state.
type UPSSnapshot struct {
	Present     bool
	Name        string
	Source      string // "mains" | "battery" | "none" | "unknown"
	OnBattery   bool
	Percent     int32
	MinutesLeft int32
	State       v1.UpsState
	Since       int64 // ms UTC; 0 if unset
	LastDrainAt int64 // ms UTC; 0 if unset
}

// KillSwitchSource supplies the current hub kill switch state.
type KillSwitchSource interface {
	KillSwitchSnapshot(ctx context.Context) KillSwitchSnapshot
}

// KillSwitchSnapshot captures emergency kill switch activation and scope.
type KillSwitchSnapshot struct {
	On                 bool
	Scope              string
	IncludeBuildIntake bool
}

// RecoveringSource reports whether start-up recovery (Master Plan 11.4) is running.
type RecoveringSource interface {
	Recovering() bool
}

// RecoveringFunc adapts a plain func() bool to RecoveringSource.
type RecoveringFunc func() bool

// Recovering implements RecoveringSource.
func (f RecoveringFunc) Recovering() bool {
	if f == nil {
		return false
	}
	return f()
}

// AlertsSource supplies aggregate open alert counts (read-only; never creates alert rows).
type AlertsSource interface {
	AlertCounts(ctx context.Context) AlertCountsSnapshot
}

// AlertCountsSnapshot mirrors guildhall.v1.AlertCounts.
type AlertCountsSnapshot struct {
	Open           int32
	Critical       int32
	Warning        int32
	Info           int32
	Unacknowledged int32
}

// OnDutySource supplies the current primary and backup on-duty holders.
type OnDutySource interface {
	OnDutySnapshot(ctx context.Context) OnDutySnapshot
}

// OnDutyPerson describes a member currently holding an on-duty slot.
// FeishuOpenID is used strictly for internal/watchdog routing and is never exposed in HubStatus proto.
type OnDutyPerson struct {
	MemberID     string `json:"member_id,omitempty"`
	Name         string `json:"name"`
	FeishuOpenID string `json:"feishu_open_id,omitempty"`
	Until        int64  `json:"until,omitempty"` // ms UTC
}

// OnDutySnapshot captures the active on-duty roster coverage.
type OnDutySnapshot struct {
	RosterConfigured bool          `json:"roster_configured"`
	RosterState      string        `json:"roster_state"` // "ok" | "none" | "gap"
	Primary          *OnDutyPerson `json:"primary,omitempty"`
	Backup           *OnDutyPerson `json:"backup,omitempty"`
	AdminsGroupID    string        `json:"admins_group_id,omitempty"`
}

// RuntimeSource supplies process-level runtime counters for AdminService.GetHubStatus.
type RuntimeSource interface {
	RuntimeSnapshot(ctx context.Context) RuntimeSnapshot
}

// RuntimeSnapshot holds guildd live process stats and immutable caps.
type RuntimeSnapshot struct {
	HermesLive    int32
	HermesCap     int32
	ExecutorsLive int32
	ExecutorsCap  int32
	TurnsRunning  int32
	TurnsCap      int32
	DrainingTurns int32
	BootID        string
	GuilddVersion string
	StartedAt     time.Time
	SafeMode      bool
}

// MemberImpact describes which active degraded conditions directly impact a specific member
// (Dev Plan §2.4 `affects_me[]`).
type MemberImpact struct {
	HasWaitingCodingTurn bool
	HasQueuedHeavyJob    bool
	HasQueuedBuildJob    bool
	HasMemoryWaitingTurn bool
}

// MemberImpactSource determines per-member impact for HubStatus.affects_me.
type MemberImpactSource interface {
	MemberImpact(ctx context.Context, memberID string) (MemberImpact, error)
}

// MemberImpactFunc adapts a function to MemberImpactSource.
type MemberImpactFunc func(ctx context.Context, memberID string) (MemberImpact, error)

// MemberImpact implements MemberImpactSource.
func (f MemberImpactFunc) MemberImpact(ctx context.Context, memberID string) (MemberImpact, error) {
	if f == nil {
		return MemberImpact{}, nil
	}
	return f(ctx, memberID)
}

// Broadcaster receives updated HubStatus snapshots for connection-wide fan-out (*stream.Hub satisfies this).
type Broadcaster interface {
	UpdateHubStatus(status *v1.HubStatus)
}

// Publisher publishes events onto named topics such as `hub` (*stream.Hub satisfies this).
type Publisher interface {
	Publish(ctx context.Context, topic, event string, payload any) error
}

// AlertOccurrence is the canonical alert payload passed to AlertRaiser (matches WP-182 alerts.Raise).
type AlertOccurrence struct {
	Kind       string
	Severity   string // "info" | "warning" | "critical"
	Source     string
	SubjectRef string
	DedupeKey  string
	Detail     map[string]any
}

// AlertRaiser abstracts internal/alerts.Raise so hub operations never write the `alert` table directly.
type AlertRaiser interface {
	Raise(ctx context.Context, occ AlertOccurrence) error
}

// AlertRaiserFunc adapts a function to AlertRaiser.
type AlertRaiserFunc func(ctx context.Context, occ AlertOccurrence) error

// Raise implements AlertRaiser.
func (f AlertRaiserFunc) Raise(ctx context.Context, occ AlertOccurrence) error {
	if f == nil {
		return nil
	}
	return f(ctx, occ)
}

// AuditVerifier performs read-only hash-chain verification for /local-admin diagnostics.
type AuditVerifier interface {
	Verify(ctx context.Context) (audit.VerifyReport, error)
}

// AuditVerifierFunc adapts a function to AuditVerifier.
type AuditVerifierFunc func(ctx context.Context) (audit.VerifyReport, error)

// Verify implements AuditVerifier.
func (f AuditVerifierFunc) Verify(ctx context.Context) (audit.VerifyReport, error) {
	if f == nil {
		return audit.VerifyReport{}, nil
	}
	return f(ctx)
}

// DrainStatus reports current hub drain state for /local-admin and `guildctl upgrade`.
type DrainStatus struct {
	Draining    bool   `json:"draining"`
	Reason      string `json:"reason,omitempty"`
	StartedAt   int64  `json:"started_at,omitempty"` // ms UTC
	DeadlineAt  int64  `json:"deadline_at,omitempty"`
	ActiveTurns int32  `json:"active_turns"`
	ActiveJobs  int32  `json:"active_jobs"`
	BootID      string `json:"boot_id,omitempty"`
}

// DrainInterruptResult reports turns interrupted when a drain deadline expires.
type DrainInterruptResult struct {
	Reason           string   `json:"reason"`
	InterruptedTurns []string `json:"interrupted_turns"`
	InterruptedAt    int64    `json:"interrupted_at"`
}

// DrainController manages graceful hub draining and forced turn interruption on upgrade/emergency.
type DrainController interface {
	Status(ctx context.Context) (DrainStatus, error)
	StartDrain(ctx context.Context, reason string, timeout time.Duration) (DrainStatus, error)
	CancelDrain(ctx context.Context) (DrainStatus, error)
	InterruptLiveTurns(ctx context.Context, reason string) (DrainInterruptResult, error)
}

// LocalAdminOwnerInfo describes the designated hub owner (read-only, no secrets).
type LocalAdminOwnerInfo struct {
	MemberID string `json:"member_id,omitempty"`
	Name     string `json:"name,omitempty"`
	Since    int64  `json:"since,omitempty"`
}

// LocalAdminAlertSummary is a redacted read-only summary of one open alert for /local-admin (Dev Plan §3.6).
type LocalAdminAlertSummary struct {
	ID         string `json:"id"`
	Kind       string `json:"kind"`
	Severity   string `json:"severity"`
	Source     string `json:"source"`
	SubjectRef string `json:"subject_ref,omitempty"`
	Count      int32  `json:"count"`
	Acked      bool   `json:"acked"`
	CreatedAt  int64  `json:"created_at"`
	LastSeenAt int64  `json:"last_seen_at"`
}

// LocalAdminDiagnosticsSource provides read-only owner and open-alert list data for /local-admin.
type LocalAdminDiagnosticsSource interface {
	HubOwner(ctx context.Context) (LocalAdminOwnerInfo, error)
	OpenAlerts(ctx context.Context, limit int) ([]LocalAdminAlertSummary, error)
}

// LocalAdminEmergencyController optionally exposes safe local recovery actions on /local-admin.
type LocalAdminEmergencyController interface {
	ToggleKillSwitch(ctx context.Context, actor, scope string) (KillSwitchSnapshot, error)
}

// ---------- Built-in Adapters for Existing Phase 0 Components ----------

// ProfileManagerSource adapts *profile.Manager to ProfileSource.
type ProfileManagerSource struct {
	Manager *profile.Manager
}

// ProfileSnapshot implements ProfileSource.
func (s ProfileManagerSource) ProfileSnapshot(_ context.Context) ProfileSnapshot {
	if s.Manager == nil {
		return ProfileSnapshot{}
	}
	hp := s.Manager.HubProfile()
	return ProfileSnapshot{
		Name:            hp.Name,
		DisplayName:     hp.DisplayName,
		DisplayKey:      hp.DisplayKey,
		DiskClass:       hp.DiskClass,
		MemoryBytes:     hp.MemoryBytes,
		DataVolumeBytes: hp.DataVolumeBytes,
		AutoName:        hp.AutoName,
		Forced:          hp.Forced,
		RestartNeeded:   hp.RestartNeeded,
		Caps:            s.Manager.Caps(),
	}
}

// MemGuardSource adapts *mempressure.Guard to MemorySource.
type MemGuardSource struct {
	Guard *mempressure.Guard
}

// MemorySnapshot implements MemorySource.
func (s MemGuardSource) MemorySnapshot(_ context.Context) MemorySnapshot {
	if s.Guard == nil {
		return MemorySnapshot{}
	}
	ms := s.Guard.Status()
	return MemorySnapshot{
		Level:                ms.Level,
		Reasons:              append([]string(nil), ms.Reasons...),
		UsedBytes:            ms.Sample.UsedBytes,
		TotalBytes:           ms.Sample.TotalBytes,
		SwapUsedBytes:        ms.Sample.SwapUsedBytes,
		SwapTotalBytes:       ms.Sample.SwapTotalBytes,
		CompressedBytes:      ms.Sample.CompressedBytes,
		SwapWritesTodayBytes: ms.SwapWritesToday,
		SwapWearWarning:      ms.SwapWearWarning,
		ChangedAt:            ms.ChangedAt,
	}
}

// DiskMonitorSource adapts *disk.Monitor to DiskSource.
type DiskMonitorSource struct {
	Monitor *disk.Monitor
	Class   limits.DiskClass
}

// DiskSnapshot implements DiskSource.
func (s DiskMonitorSource) DiskSnapshot(_ context.Context) DiskSnapshot {
	if s.Monitor == nil {
		return DiskSnapshot{Class: s.Class}
	}
	ds := s.Monitor.Status()
	return DiskSnapshot{
		Class:       s.Class,
		Level:       ds.Level,
		UsedPercent: ds.UsedPercent,
		UsedBytes:   ds.Sample.UsedBytes,
		FreeBytes:   ds.FreeBytes,
		TotalBytes:  ds.TotalBytes,
		ChangedAt:   ds.ChangedAt,
	}
}
