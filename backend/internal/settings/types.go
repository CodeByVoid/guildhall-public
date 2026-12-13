package settings

import (
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
)

// Hub and member setting keys (Dev Plan §3.13, Master Plan R52, WP-127, WP-188).
const (
	// §3.13 seeded v6 hub keys
	KeyExclusiveWindow          = "buildq.exclusive_window"
	KeyMergeSameSender          = "turn.queue.merge_same_sender"
	KeyCrashReportsEnabled      = "diagnostics.crash_reports.enabled"
	KeyDiagnosticsRetentionDays = "diagnostics.retention_days"
	KeyPromptRetentionDays      = "privacy.prompt_retention_days"
	KeyActiveTimeEnabled        = "privacy.active_time.enabled"
	KeyWindowsSigningProvider   = "signing.windows.provider"
	KeyAndroidPlayInternal      = "distribution.android.play_internal"

	// P13 kill switch & P14 retention keys
	KeyKillSwitch            = "kill_switch"
	KeyJobLogsRetentionDays  = "retention.job_logs_days"
	KeyArchivesRetentionDays = "retention.archives_days"

	// Derived read-only §3.13 hub key
	KeyCloudEnabled = "buildq.cloud.enabled"

	// §3.13 member-scope key (stored in member.crash_reports)
	KeyMeCrashReports = "me.crash_reports"
)

// Windows signing provider enum values (R45, Dev Plan §3.13).
const (
	WindowsProviderNone           = "none"
	WindowsProviderSelfSignedTest = "self_signed_test"
	WindowsProviderLocalPFX       = "local_pfx"
	WindowsProviderExternal       = "external"
)

// Retention defaults and bounds (Dev Plan §3.13, Master Plan 12.5, 16.3, R38, R39).
const (
	DefaultDiagnosticsRetentionDays = 90
	MinDiagnosticsRetentionDays     = 7
	MaxDiagnosticsRetentionDays     = 365

	DefaultPromptRetentionDays = 180
	MinPromptRetentionDays     = 30
	MaxPromptRetentionDays     = 730

	DefaultJobLogsRetentionDays = 30
	MinJobLogsRetentionDays     = 7
	MaxJobLogsRetentionDays     = 365
)

// Warning codes returned in SetResult.Warnings / UpdateSettingsResponse.warnings (never blocking).
const (
	WarnWindowOverlapsWeeklyBackup = "window_overlaps_weekly_backup"
	WarnWindowCleanupAfterEnd      = "window_cleanup_after_end"
	WarnActiveTimeOffCountsOnly    = "active_time_off_counts_only"
	WarnCrashReportsOffRetained    = "crash_reports_off_retained"
	WarnPromptRetentionShortened   = "prompt_retention_shortened"
)

// Scope identifies whether a setting is hub-wide or per-member.
type Scope string

const (
	ScopeHub    Scope = "hub"
	ScopeMember Scope = "member"
)

// ToProto converts Scope to guildhall.v1.SettingScope.
func (s Scope) ToProto() v1.SettingScope {
	switch s {
	case ScopeMember:
		return v1.SettingScope_SETTING_SCOPE_MEMBER
	case ScopeHub:
		return v1.SettingScope_SETTING_SCOPE_HUB
	default:
		return v1.SettingScope_SETTING_SCOPE_UNSPECIFIED
	}
}

// ScopeFromProto converts guildhall.v1.SettingScope to Scope (unspecified defaults to ScopeHub).
func ScopeFromProto(s v1.SettingScope) Scope {
	if s == v1.SettingScope_SETTING_SCOPE_MEMBER {
		return ScopeMember
	}
	return ScopeHub
}

// ExclusiveWindow is the typed value of `buildq.exclusive_window` (R37, Dev Plan §3.13).
// Defaults live strictly in DefaultExclusiveWindow() — never hardcoded in user-visible strings.
type ExclusiveWindow struct {
	Enabled bool     `json:"enabled"`
	Start   string   `json:"start"` // HH:MM on 15-minute step
	End     string   `json:"end"`   // HH:MM on 15-minute step
	Days    []string `json:"days"`  // mon..sun (non-empty)
	TZ      string   `json:"tz"`    // "hub_local" in v6
}

// ToProto converts ExclusiveWindow to *guildhallv1.ExclusiveWindowSetting.
func (w ExclusiveWindow) ToProto() *v1.ExclusiveWindowSetting {
	return &v1.ExclusiveWindowSetting{
		Enabled: w.Enabled,
		Start:   w.Start,
		End:     w.End,
		Days:    append([]string(nil), w.Days...),
		Tz:      w.TZ,
	}
}

// KillSwitchConfig is the typed value of `kill_switch` (Master Plan 2.1 P13, R36).
type KillSwitchConfig struct {
	On                 bool   `json:"on"`
	Scope              string `json:"scope"` // "", "all", "project:<id>", "member:<id>"
	IncludeBuildIntake bool   `json:"include_build_intake"`
	Reason             string `json:"reason,omitempty"`
	UpdatedBy          string `json:"updated_by,omitempty"`
	UpdatedAt          int64  `json:"updated_at,omitempty"`
}

// ToProto converts KillSwitchConfig to *guildhallv1.KillSwitchStatus.
func (k KillSwitchConfig) ToProto() *v1.KillSwitchStatus {
	return &v1.KillSwitchStatus{
		On:                 k.On,
		Scope:              k.Scope,
		IncludeBuildIntake: k.IncludeBuildIntake,
	}
}

// Entry represents a single setting with full versioning and metadata (settings.proto Setting).
type Entry struct {
	Key         string
	Scope       Scope
	ValueJSON   string
	DefaultJSON string
	IsSet       bool
	Version     int64
	UpdatedBy   string
	UpdatedAt   *int64
	EditRole    string
	ReadOnly    bool
	Secret      bool
}

// ToProto converts Entry to *guildhallv1.Setting. Secret values are never emitted.
func (e Entry) ToProto() *v1.Setting {
	valJSON := e.ValueJSON
	if e.Secret {
		valJSON = `"[secret]"`
	}
	out := &v1.Setting{
		Key:         e.Key,
		Scope:       e.Scope.ToProto(),
		ValueJson:   valJSON,
		DefaultJson: e.DefaultJSON,
		IsSet:       e.IsSet,
		Version:     e.Version,
		UpdatedBy:   e.UpdatedBy,
		EditRole:    e.EditRole,
	}
	if e.UpdatedAt != nil {
		out.UpdatedAt = proto.Int64(*e.UpdatedAt)
	}
	return out
}

// SetInput specifies an update to a hub-scope setting via Registry.Set.
type SetInput struct {
	Key             string
	ValueJSON       string
	ExpectedVersion int64
	ActorID         string
	Roles           []identity.Role
	Confirm         bool
}

// SetMemberInput specifies an update to a member-scope setting (e.g. `me.crash_reports`).
type SetMemberInput struct {
	MemberID        string
	Key             string
	ValueJSON       string
	ExpectedVersion int64
}

// SetResult is returned by Registry.Set and Registry.SetMember.
type SetResult struct {
	Entry        Entry
	DerivedTimes map[string]string
	Warnings     []string
}

// RetentionRule describes one P14 retention rule exposed by SettingsService.GetRetention.
type RetentionRule struct {
	Key      string
	Days     *int32 // nil means kept forever
	LabelKey string
}

// ToProto converts RetentionRule to *guildhallv1.RetentionRule.
func (r RetentionRule) ToProto() *v1.RetentionRule {
	out := &v1.RetentionRule{
		Key:      r.Key,
		LabelKey: r.LabelKey,
	}
	if r.Days != nil {
		out.Days = proto.Int32(*r.Days)
	}
	return out
}
