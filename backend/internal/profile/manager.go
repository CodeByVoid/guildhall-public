package profile

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/CodeByVoid/guildhall/backend/internal/limits"
)

// Topic and event names (Master Plan 21.3 step 9, C16).
const (
	Topic        = "hub"
	EventProfile = "hub.profile"
)

// Deps are the ports Start needs. All are required except Logger (default slog.Default()).
type Deps struct {
	Audit        AuditSink
	Alerts       AlertSink
	Publisher    Publisher
	ConfigWriter ConfigWriter
	Logger       *slog.Logger
	BootID       string // dedupe key of the hub_profile_refused alert
}

// HubProfile is the hub.profile event payload and the profile part of GetHubStatus (Dev Plan §19.3
// HubProfile; C16 adds profile_display).
type HubProfile struct {
	Name            Name      `json:"name"`
	DisplayName     string    `json:"display_name"`
	DisplayKey      string    `json:"display_key"`
	DiskClass       DiskClass `json:"disk_class"`
	MemoryBytes     uint64    `json:"memory_bytes"`
	DataVolumeBytes uint64    `json:"data_volume_bytes"`
	AutoName        Name      `json:"auto_name"`
	Forced          bool      `json:"forced"`
	RefusedValue    string    `json:"refused_value,omitempty"`
	Configured      string    `json:"configured"`
	RestartNeeded   bool      `json:"restart_needed"`
}

// Manager holds the resolved profile and caps for the life of guildd.
type Manager struct {
	resolved Resolved
	caps     Caps
	refusals []limits.Refusal
	deps     Deps

	mu            sync.Mutex // serialises SetHubProfile; guards the fields below
	configured    string
	restartNeeded bool
}

// Start resolves the profile, reports refusals (log, audit, alert), applies cap overrides and
// publishes hub.profile with restart_needed false. A refused forced value never stops guildd; a bad
// value (ErrBadConfig), a failed probe or a failed audit write does.
func Start(ctx context.Context, cfg Config, probe Probe, deps Deps) (*Manager, error) {
	if deps.Audit == nil || deps.Alerts == nil || deps.Publisher == nil || deps.ConfigWriter == nil {
		return nil, errors.New("profile: Start needs Audit, Alerts, Publisher and ConfigWriter")
	}
	if deps.Logger == nil {
		deps.Logger = slog.Default()
	}
	r, err := Resolve(cfg, probe)
	if err != nil {
		return nil, err
	}
	caps, refusals, err := limits.ApplyOverrides(limits.For(r.Name, r.Disk), cfg.CapOverrides)
	if err != nil {
		return nil, fmt.Errorf("profile: %w: %w", ErrBadConfig, err)
	}
	m := &Manager{resolved: r, caps: caps, refusals: refusals, deps: deps, configured: r.Configured}
	if err := m.reportStart(ctx); err != nil {
		return nil, err
	}
	if err := deps.Publisher.Publish(ctx, Topic, EventProfile, m.HubProfile()); err != nil {
		return nil, fmt.Errorf("profile: publish %s: %w", EventProfile, err)
	}
	return m, nil
}

func (m *Manager) reportStart(ctx context.Context) error {
	r, log := m.resolved, m.deps.Logger
	log.Info("hub_profile", "profile", r.Name, "disk_class", r.Disk, "memsize_bytes", r.MemBytes,
		"data_volume_bytes", r.DiskBytes, "forced", r.Forced)
	if r.Refused != "" {
		if err := m.reportProfileRefused(ctx); err != nil {
			return err
		}
	}
	if r.DiskRefused != "" {
		log.Error("disk_class_exceeds_hardware", "wanted", r.DiskRefused, "hardware", r.AutoDisk,
			"data_volume_bytes", r.DiskBytes)
		err := m.deps.Audit.Record(ctx, AuditEvent{Action: "hub.disk_class_refused", Actor: "system", Detail: map[string]any{
			"wanted": r.DiskRefused, "hardware": string(r.AutoDisk), "data_volume_bytes": r.DiskBytes,
		}})
		if err != nil {
			return fmt.Errorf("profile: audit hub.disk_class_refused: %w", err)
		}
	}
	for _, ref := range m.refusals {
		log.Warn("cap_exceeds_profile", "key", ref.Key, "configured", ref.Configured, "profile_value", ref.ProfileValue)
	}
	return nil
}

// reportProfileRefused handles PROFILE_EXCEEDS_HARDWARE (Master Plan 21.3 step 7, Dev Plan §19.3).
func (m *Manager) reportProfileRefused(ctx context.Context) error {
	r := m.resolved
	m.deps.Logger.Error("profile_exceeds_hardware", "wanted", r.Refused, "hardware", r.Auto, "memsize_bytes", r.MemBytes)
	detail := map[string]any{"wanted": r.Refused, "hardware": string(r.Auto), "memsize_bytes": r.MemBytes}
	if err := m.deps.Audit.Record(ctx, AuditEvent{Action: "hub.profile_refused", Actor: "system", Detail: detail}); err != nil {
		return fmt.Errorf("profile: audit hub.profile_refused: %w", err)
	}
	alert := Alert{Kind: "hub_profile_refused", Severity: "warning",
		DedupeKey: "hub_profile_refused:" + m.deps.BootID, Detail: detail}
	if err := m.deps.Alerts.Raise(ctx, alert); err != nil {
		return fmt.Errorf("profile: raise hub_profile_refused: %w", err)
	}
	return nil
}

// Caps returns the immutable caps every capped module reads (C16 profile.Caps()).
func (m *Manager) Caps() Caps { return m.caps }

// Resolved returns the detection and selection result of this start.
func (m *Manager) Resolved() Resolved { return m.resolved }

// CapRefusals returns the cap overrides refused at start (cap_exceeds_profile).
func (m *Manager) CapRefusals() []limits.Refusal { return append([]limits.Refusal(nil), m.refusals...) }

// HubProfile returns the current HubProfile snapshot.
func (m *Manager) HubProfile() HubProfile {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.snapshot()
}

func (m *Manager) snapshot() HubProfile {
	r := m.resolved
	return HubProfile{
		Name: r.Name, DisplayName: m.caps.DisplayName(), DisplayKey: m.caps.DisplayKey(),
		DiskClass: r.Disk, MemoryBytes: r.MemBytes, DataVolumeBytes: r.DiskBytes, AutoName: r.Auto,
		Forced: r.Forced, RefusedValue: r.Refused, Configured: m.configured, RestartNeeded: m.restartNeeded,
	}
}

// SetHubProfile stores a new hub.profile (AdminService.SetHubProfile). The running profile and caps
// do not change; restart_needed is true when the stored value resolves to a profile other than the
// running one. A value above the hardware is refused with ErrProfileExceedsHardware and nothing is
// written. The change is audited as setting.changed and published as hub.profile.
func (m *Manager) SetHubProfile(ctx context.Context, actor, value string) (HubProfile, error) {
	want, err := parseProfile(value, m.resolved.Auto)
	if err != nil {
		return HubProfile{}, err
	}
	if want.Rank() > m.resolved.Auto.Rank() {
		return HubProfile{}, fmt.Errorf("profile: %w: %s needs more memory than this hub has (%s)",
			ErrProfileExceedsHardware, value, m.resolved.Auto)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.deps.ConfigWriter.SetValue(ctx, ConfigKey, value); err != nil {
		return HubProfile{}, fmt.Errorf("profile: write %s: %w", ConfigKey, err)
	}
	old := m.configured
	m.configured = value
	m.restartNeeded = want != m.resolved.Name
	hp := m.snapshot()
	err = m.deps.Audit.Record(ctx, AuditEvent{Action: "setting.changed", Actor: actor, Detail: map[string]any{
		"key": ConfigKey, "old_value": old, "new_value": value, "restart_needed": hp.RestartNeeded,
	}})
	if err != nil {
		return hp, fmt.Errorf("profile: audit setting.changed: %w", err)
	}
	if err := m.deps.Publisher.Publish(ctx, Topic, EventProfile, hp); err != nil {
		return hp, fmt.Errorf("profile: publish %s: %w", EventProfile, err)
	}
	return hp, nil
}
