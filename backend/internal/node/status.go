package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// DiskStatusReport summarizes node work-volume disk usage relative to the 85% disk guard.
type DiskStatusReport struct {
	TotalBytes   int64   `json:"total_bytes"`
	FreeBytes    int64   `json:"free_bytes"`
	UsedPct      float64 `json:"used_pct"`
	ThresholdPct float64 `json:"threshold_pct"`
	DiskLow      bool    `json:"disk_low"`
}

// CacheStatusReport summarizes `<home>/cache` usage relative to the 30 GiB cache cap.
type CacheStatusReport struct {
	UsedBytes int64   `json:"used_bytes"`
	CapBytes  int64   `json:"cap_bytes"`
	UsedPct   float64 `json:"used_pct"`
}

// StatusReport is the structured output returned by `guild-buildd --node status`.
type StatusReport struct {
	Enrolled         bool              `json:"enrolled"`
	HomeDir          string            `json:"home_dir"`
	NodeID           string            `json:"node_id,omitempty"`
	Name             string            `json:"name,omitempty"`
	HubURL           string            `json:"hub_url,omitempty"`
	HubPin           string            `json:"hub_pin,omitempty"`
	CertSHA256       string            `json:"cert_sha256,omitempty"`
	CertNotAfter     int64             `json:"cert_not_after,omitempty"`
	CertExpiresAtUTC string            `json:"cert_expires_at_utc,omitempty"`
	CertDaysLeft     float64           `json:"cert_days_left,omitempty"`
	CertStatus       string            `json:"cert_status"`
	TrustedSigning   bool              `json:"trusted_signing"`
	SignerConfigured bool              `json:"signer_configured"`
	Capabilities     []string          `json:"capabilities"`
	Disk             DiskStatusReport  `json:"disk"`
	Cache            CacheStatusReport `json:"cache"`
	LaunchAgent      ServiceStatus     `json:"launch_agent"`
}

// StatusOptions configures InspectStatus (all host probes injectable for tests).
type StatusOptions struct {
	HomeDir     string
	Prober      Prober
	StatDiskFn  DiskStatFunc
	LaunchAgent *LaunchAgentManager
	Now         func() time.Time
}

// InspectStatus collects enrollment state, certificate expiry, probed capabilities, disk usage %,
// cache usage vs 30 GiB cap, and LaunchAgent status.
func InspectStatus(ctx context.Context, opts StatusOptions) (StatusReport, error) {
	homeDir, err := ResolveHomeDir(opts.HomeDir)
	if err != nil {
		return StatusReport{}, err
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()
	layout := LayoutFor(homeDir)

	rep := StatusReport{
		HomeDir:      layout.Home,
		CertStatus:   "missing",
		Capabilities: []string{},
	}

	var cfg *Config
	loadedCfg, cfgErr := LoadConfig(layout)
	if cfgErr == nil {
		cfg = loadedCfg
	}

	var credsNotAfter int64
	var credsSHA string
	if cfg != nil {
		rep.NodeID = cfg.NodeID
		rep.Name = cfg.Name
		rep.HubURL = cfg.HubURL
		rep.HubPin = cfg.HubPin
		rep.TrustedSigning = cfg.TrustedSigning
		rep.SignerConfigured = cfg.SigningAllowed()
		credsNotAfter = cfg.CertNotAfter
		credsSHA = cfg.CertSHA256

		if creds, cerr := LoadCredentials(layout, cfg); cerr == nil {
			rep.Enrolled = true
			if creds.CertNotAfter > 0 {
				credsNotAfter = creds.CertNotAfter
			}
			if creds.CertSHA256 != "" {
				credsSHA = creds.CertSHA256
			}
		}
	}

	if credsSHA != "" {
		rep.CertSHA256 = credsSHA
	}
	if credsNotAfter > 0 {
		exp := time.UnixMilli(credsNotAfter).UTC()
		daysLeft := exp.Sub(now).Hours() / 24.0
		rep.CertNotAfter = credsNotAfter
		rep.CertExpiresAtUTC = exp.Format(time.RFC3339)
		rep.CertDaysLeft = math.Round(daysLeft*10) / 10
		switch {
		case daysLeft <= 0:
			rep.CertStatus = "expired"
		case exp.Sub(now) <= DefaultCertRenewBefore:
			rep.CertStatus = "expiring_soon"
		default:
			rep.CertStatus = "valid"
		}
	}

	prober := opts.Prober
	if prober == nil {
		prober = NewSystemProber()
	}
	if probeRes, perr := prober.Probe(ctx, layout.Home); perr == nil {
		rep.Capabilities = probeRes.Capabilities
	}

	statFn := opts.StatDiskFn
	if statFn == nil {
		statFn = StatDisk
	}
	threshold := DefaultDiskGuardPct
	if cfg != nil {
		threshold = cfg.EffectiveDiskGuardPct()
	}
	if ds, derr := statFn(layout.Home); derr == nil {
		rep.Disk = DiskStatusReport{
			TotalBytes:   ds.TotalBytes,
			FreeBytes:    ds.FreeBytes,
			UsedPct:      ds.UsedPct(),
			ThresholdPct: threshold,
			DiskLow:      ds.IsLow(threshold),
		}
	} else {
		rep.Disk.ThresholdPct = threshold
	}

	capBytes := DefaultCacheCapBytes
	if cfg != nil {
		capBytes = cfg.EffectiveCacheCapBytes()
	}
	cm := NewCacheManager(layout, capBytes, nil)
	usedCache, _ := cm.UsageBytes()
	cachePct := 0.0
	if capBytes > 0 {
		cachePct = math.Round(float64(usedCache)*10000.0/float64(capBytes)) / 100.0
	}
	rep.Cache = CacheStatusReport{
		UsedBytes: usedCache,
		CapBytes:  capBytes,
		UsedPct:   cachePct,
	}

	la := opts.LaunchAgent
	if la == nil {
		la = &LaunchAgentManager{}
	}
	rep.LaunchAgent = la.Status(ctx, LaunchAgentLabel)
	return rep, nil
}

// FormatStatusText formats StatusReport as concise human-readable text.
func FormatStatusText(rep StatusReport) string {
	var b strings.Builder
	state := "not enrolled"
	if rep.Enrolled {
		state = "enrolled"
	}
	fmt.Fprintf(&b, "Enrollment:   %s\n", state)
	fmt.Fprintf(&b, "Home:         %s\n", rep.HomeDir)
	if rep.NodeID != "" {
		fmt.Fprintf(&b, "Node:         %s (%s)\n", rep.Name, rep.NodeID)
	}
	if rep.HubURL != "" {
		fmt.Fprintf(&b, "Hub:          %s\n", rep.HubURL)
	}
	if rep.CertExpiresAtUTC != "" {
		fmt.Fprintf(&b, "Certificate:  %s (expires %s, %.1f days left)\n", rep.CertStatus, rep.CertExpiresAtUTC, rep.CertDaysLeft)
	} else {
		fmt.Fprintf(&b, "Certificate:  %s\n", rep.CertStatus)
	}
	fmt.Fprintf(&b, "Signing:      trusted_signing=%v signer_configured=%v\n", rep.TrustedSigning, rep.SignerConfigured)
	fmt.Fprintf(&b, "Capabilities: %s\n", strings.Join(rep.Capabilities, ", "))
	fmt.Fprintf(&b, "Disk:         %.1f%% used (%.1f GiB free / %.1f GiB total; guard %.0f%%; disk_low=%v)\n",
		rep.Disk.UsedPct,
		float64(rep.Disk.FreeBytes)/float64(1<<30),
		float64(rep.Disk.TotalBytes)/float64(1<<30),
		rep.Disk.ThresholdPct,
		rep.Disk.DiskLow,
	)
	fmt.Fprintf(&b, "Cache:        %.2f GiB / %.2f GiB (%.1f%%)\n",
		float64(rep.Cache.UsedBytes)/float64(1<<30),
		float64(rep.Cache.CapBytes)/float64(1<<30),
		rep.Cache.UsedPct,
	)
	fmt.Fprintf(&b, "LaunchAgent:  %s (installed=%v loaded=%v pid=%d)\n",
		rep.LaunchAgent.Label, rep.LaunchAgent.Installed, rep.LaunchAgent.Loaded, rep.LaunchAgent.PID)
	return b.String()
}

// UninstallOptions configures `guild-buildd --node uninstall`.
type UninstallOptions struct {
	HomeDir     string
	KeepCache   bool
	LaunchAgent *LaunchAgentManager
	Logger      *slog.Logger
}

// UninstallReport summarizes what `Uninstall` removed.
type UninstallReport struct {
	HomeDir             string `json:"home_dir"`
	LaunchAgentUnloaded bool   `json:"launch_agent_unloaded"`
	CertsRemoved        bool   `json:"certs_removed"`
	ConfigRemoved       bool   `json:"config_removed"`
	WorkDirsCleaned     bool   `json:"work_dirs_cleaned"`
	CacheRemoved        bool   `json:"cache_removed"`
}

// Uninstall unloads LaunchAgent `com.guildhall.buildnode`, removes its plist, securely overwrites
// the node private key before unlinking, and deletes local certs, config, jobs, run state, and
// (unless KeepCache is true) caches cleanly via internal/cleanup.Deleter and os.Remove (zero os.RemoveAll).
func Uninstall(ctx context.Context, opts UninstallOptions) (UninstallReport, error) {
	homeDir, err := ResolveHomeDir(opts.HomeDir)
	if err != nil {
		return UninstallReport{}, err
	}
	layout := LayoutFor(homeDir)
	rep := UninstallReport{HomeDir: layout.Home}

	la := opts.LaunchAgent
	if la == nil {
		la = &LaunchAgentManager{}
	}
	if err := la.Uninstall(ctx, LaunchAgentLabel); err != nil {
		return rep, fmt.Errorf("node: uninstall launchagent: %w", err)
	}
	rep.LaunchAgentUnloaded = true

	// Overwrite private key with zeros before removing cert files individually.
	if err := zeroAndRemoveFile(layout.ClientKeyPath); err != nil {
		return rep, fmt.Errorf("node: remove client key: %w", err)
	}
	for _, f := range []string{layout.ClientCertPath, layout.CACertPath, layout.HubPinPath} {
		if err := os.Remove(f); err != nil && !errors.Is(err, os.ErrNotExist) {
			return rep, fmt.Errorf("node: remove cert file %q: %w", f, err)
		}
	}
	_ = os.Remove(layout.CertsDir)
	rep.CertsRemoved = true

	if err := os.Remove(layout.ConfigPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return rep, fmt.Errorf("node: remove config %q: %w", layout.ConfigPath, err)
	}
	rep.ConfigRemoved = true

	// Clean jobs/, run/, and optionally cache/ via guarded internal/cleanup.Deleter.
	if _, statErr := os.Stat(layout.Home); statErr == nil {
		del, derr := NewNodeDeleter(layout.Home, opts.Logger)
		if derr != nil {
			return rep, fmt.Errorf("node: init deleter for uninstall: %w", derr)
		}
		for _, sub := range []string{layout.JobsDir, layout.ExecDir, layout.BundlesDir, layout.LogsDir} {
			if err := del.Delete(ctx, sub); err != nil && !errors.Is(err, os.ErrNotExist) {
				return rep, fmt.Errorf("node: delete %q: %w", sub, err)
			}
		}
		_ = os.Remove(layout.HealthFile)
		_ = os.Remove(layout.RunDir)
		rep.WorkDirsCleaned = true

		if !opts.KeepCache {
			if err := del.Delete(ctx, layout.CacheDir); err != nil && !errors.Is(err, os.ErrNotExist) {
				return rep, fmt.Errorf("node: delete cache %q: %w", layout.CacheDir, err)
			}
			rep.CacheRemoved = true
		}

		// Remove Spotlight marker & empty node home dir if nothing remains.
		_ = os.Remove(filepath.Join(layout.Home, ".metadata_never_index"))
		_ = os.Remove(layout.Home)
	}
	return rep, nil
}

// HealthSnapshot is written to `<home>/run/health.json` on each heartbeat for local inspection.
type HealthSnapshot struct {
	NodeID      string  `json:"node_id"`
	DiskUsedPct float64 `json:"disk_used_pct"`
	DiskLow     bool    `json:"disk_low"`
	BusyLocal   bool    `json:"busy_local"`
	FreeBytes   int64   `json:"free_bytes"`
	TotalBytes  int64   `json:"total_bytes"`
	RunningJob  string  `json:"running_job,omitempty"`
	Draining    bool    `json:"draining"`
	UpdatedAtMs int64   `json:"updated_at_ms"`
}

func writeHealthSnapshot(path string, snap HealthSnapshot) {
	raw, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return
	}
	_ = atomicWriteFile(path, raw, 0o600)
}
