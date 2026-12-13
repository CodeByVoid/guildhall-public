package expiryext

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/signer"
)

// Extended expiry item kinds (Master Plan Part 23.2, Dev Plan §22.8 WP-502).
const (
	KindAppleMembership  = "ops.apple_membership"
	KindGoogleMembership = "ops.google_membership"
	KindDomain           = "ops.domain"
	KindTailscaleNodeKey = "ops.tailscale_node_key"
	KindGitHubAppKey     = "ops.github_app_key"
	KindFeishuSecret     = "ops.feishu_secret"
	KindWindowsCert      = signer.WindowsCredentialExpiryKind

	// Threshold levels persisted in credential_expiries.notified_levels.
	LevelT30     = "-30"
	LevelT14     = "-14"
	LevelT7      = "-7"
	LevelT1      = "-1"
	LevelExpired = "expired"

	// Canonical V6 informational strings for Windows provider none / self_signed_test (Part 23.2).
	NoProductionCertKey    = signer.WindowsNoProductionCertKey
	NoProductionCertEN     = signer.WindowsNoProductionCertEN
	NoProductionCertZH     = signer.WindowsNoProductionCertZH
	NoProductionCertNextEN = "Add a certificate in Developer info and signing"
	NoProductionCertNextZH = "请在“开发者信息与签名”中添加证书"

	AuditActionExtendedMonitorRun = "expiryext.monitor_run"
)

// OpsExpiriesFile models `ops/expiries.yaml` for non-secret expiry entries (Part 23.2).
type OpsExpiriesFile struct {
	Items []OpsExpiryEntry `yaml:"items" json:"items"`
}

// OpsExpiryEntry is one row in `ops/expiries.yaml`.
// Expiry may be specified either as an explicit date (`expires`, YYYY-MM-DD or RFC3339)
// or derived from `last_rotated` (or `created`) + `rotate_every` (e.g. "90d", "180d", "365d").
type OpsExpiryEntry struct {
	ID            string `yaml:"id" json:"id"`
	Kind          string `yaml:"kind" json:"kind"`
	Path          string `yaml:"path,omitempty" json:"path,omitempty"`
	AppKey        string `yaml:"app_key,omitempty" json:"app_key,omitempty"`
	Platform      string `yaml:"platform,omitempty" json:"platform,omitempty"`
	Expires       string `yaml:"expires,omitempty" json:"expires,omitempty"`
	LastRotated   string `yaml:"last_rotated,omitempty" json:"last_rotated,omitempty"`
	Created       string `yaml:"created,omitempty" json:"created,omitempty"`
	RotateEvery   string `yaml:"rotate_every,omitempty" json:"rotate_every,omitempty"`
	Owner         string `yaml:"owner,omitempty" json:"owner,omitempty"`
	RenewURLLabel string `yaml:"renew_url_label,omitempty" json:"renew_url_label,omitempty"`
}

// TrackedItem is one normalized expiry record evaluated by Monitor.
type TrackedItem struct {
	ID            string     `json:"id"`
	Kind          string     `json:"kind"`
	Path          string     `json:"path"`
	AppKey        string     `json:"app_key,omitempty"`
	Platform      string     `json:"platform,omitempty"`
	Owner         string     `json:"owner,omitempty"`
	RenewURLLabel string     `json:"renew_url_label,omitempty"`
	ExpiresAt     *time.Time `json:"expires_at,omitempty"`
	Informational bool       `json:"informational,omitempty"`
	StateTextEN   string     `json:"state_text_en,omitempty"`
	StateTextZH   string     `json:"state_text_zh,omitempty"`
	NextStepEN    string     `json:"next_step_en,omitempty"`
	NextStepZH    string     `json:"next_step_zh,omitempty"`
}

// TimelineRow is one entry in the unified extended expiry timeline.
type TimelineRow struct {
	ID             string   `json:"id"`
	Kind           string   `json:"kind"`
	Path           string   `json:"path"`
	Owner          string   `json:"owner,omitempty"`
	RenewURLLabel  string   `json:"renew_url_label,omitempty"`
	ExpiresAtMs    *int64   `json:"expires_at_ms,omitempty"`
	DaysRemaining  *int     `json:"days_remaining,omitempty"`
	Level          string   `json:"level"` // "ok" | "-30" | "-14" | "-7" | "-1" | "expired" | "info"
	Informational  bool     `json:"informational,omitempty"`
	StateTextEN    string   `json:"state_text_en,omitempty"`
	StateTextZH    string   `json:"state_text_zh,omitempty"`
	NextStepEN     string   `json:"next_step_en,omitempty"`
	NextStepZH     string   `json:"next_step_zh,omitempty"`
	NotifiedLevels []string `json:"notified_levels,omitempty"`
}

// Notice records one newly emitted threshold notice routed through alerts.Service.
type Notice struct {
	ItemID            string   `json:"item_id"`
	Kind              string   `json:"kind"`
	Level             string   `json:"level"`
	Severity          string   `json:"severity"`
	DaysRemaining     int      `json:"days_remaining"`
	ExpiresAtMs       int64    `json:"expires_at_ms"`
	AlertID           string   `json:"alert_id"`
	AlertKind         string   `json:"alert_kind"`
	RoutedTo          string   `json:"routed_to,omitempty"`
	ReleaseManagerIDs []string `json:"release_manager_ids,omitempty"`
}

// RunResult summarizes one extended expiry monitor sweep.
type RunResult struct {
	CheckedCount int           `json:"checked_count"`
	Notices      []Notice      `json:"notices"`
	WindowsState *TimelineRow  `json:"windows_state,omitempty"`
	Timeline     []TimelineRow `json:"timeline"`
}

// ParseExpiryDate parses YYYY-MM-DD or RFC3339 date strings into UTC time.
func ParseExpiryDate(raw string) (time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, fmt.Errorf("empty date")
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return t.UTC(), nil
	}
	return time.Time{}, fmt.Errorf("unsupported date format %q (want YYYY-MM-DD or RFC3339)", raw)
}

// ParseRotationDuration parses day-based rotation strings like "90d", "180d", "365d" or Go durations.
func ParseRotationDuration(raw string) (time.Duration, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return 0, fmt.Errorf("empty rotation duration")
	}
	if strings.HasSuffix(s, "d") {
		days, err := strconv.Atoi(strings.TrimSuffix(s, "d"))
		if err != nil || days <= 0 {
			return 0, fmt.Errorf("invalid day duration %q", raw)
		}
		return time.Duration(days) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("invalid duration %q", raw)
	}
	return d, nil
}
