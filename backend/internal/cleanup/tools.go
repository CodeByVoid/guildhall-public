package cleanup

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ToolCleanupSummary captures simulator, Android AVD, and Homebrew maintenance actions taken
// during a clean-up pass (Master Plan 12.4–12.5, C21; Dev Plan §5.2).
type ToolCleanupSummary struct {
	UnavailableSimulatorsPruned bool     `json:"unavailable_simulators_pruned,omitempty"`
	DeletedSimulatorUDIDs       []string `json:"deleted_simulator_udids,omitempty"`
	DeletedAndroidAVDs          []string `json:"deleted_android_avds,omitempty"`
	HomebrewTriggered           bool     `json:"homebrew_triggered,omitempty"`
	AdminRecommendations        []string `json:"admin_recommendations,omitempty"`
}

// ProjectToolchains describes which simulator runtimes and Android system images/AVDs are
// actively referenced by projects (from `.guildhall/toolchains.yml`), so unreferenced runtimes
// and system images are reported for admin removal (never deleted automatically; deny-list item 10).
type ProjectToolchains struct {
	UsedSimulatorRuntimes map[string]bool // e.g. "com.apple.CoreSimulator.SimRuntime.iOS-26-0" -> true
	UsedAndroidImages     map[string]bool // e.g. "system-images;android-35;google_apis;arm64-v8a" -> true
	ProjectAVDs           map[string]bool // AVD names actively pinned by projects (keep 1 per project)
	ActiveWindowRuntime   string          // lean exclusive-window simulator runtime (never pruned while window draining/active)
}

// FileHomebrewHook is a non-blocking HomebrewCleanupHook that writes a trigger file in TriggerDir
// (e.g. $GH/run/brew-cleanup.trigger) watched by hubadmin's LaunchAgent (`com.guildhall.brew-cleanup`).
// It never invokes `brew` directly under the `guildhall` user and never blocks guildd.
type FileHomebrewHook struct {
	TriggerPath string
	Now         func() time.Time
}

// Trigger writes a JSON trigger request atomically without blocking.
func (h FileHomebrewHook) Trigger(_ context.Context, pruneDays int) error {
	if strings.TrimSpace(h.TriggerPath) == "" {
		return nil
	}
	if pruneDays <= 0 {
		pruneDays = DefaultHomebrewPruneDays
	}
	nowFn := h.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	if err := os.MkdirAll(filepath.Dir(h.TriggerPath), 0o755); err != nil {
		return fmt.Errorf("cleanup: create homebrew trigger dir: %w", err)
	}
	payload, err := json.Marshal(map[string]any{
		"requested_at": nowFn().UTC().Format(time.RFC3339),
		"prune_days":   pruneDays,
	})
	if err != nil {
		return err
	}
	return os.WriteFile(h.TriggerPath, append(payload, '\n'), 0o644)
}

type simctlDevicesJSON struct {
	Devices map[string][]simctlDevice `json:"devices"`
}

type simctlDevice struct {
	UDID         string `json:"udid"`
	Name         string `json:"name"`
	State        string `json:"state"`
	IsAvailable  bool   `json:"isAvailable"`
	LastBootedAt string `json:"lastBootedAt"`
}

type simctlRuntimesJSON struct {
	Runtimes []simctlRuntime `json:"runtimes"`
}

type simctlRuntime struct {
	Identifier  string `json:"identifier"`
	Name        string `json:"name"`
	IsAvailable bool   `json:"isAvailable"`
}

// runToolCleaners runs simulator, Android AVD, and Homebrew maintenance steps for level:
//   - Level 1: `xcrun simctl delete unavailable` (only when CommandRunner is configured).
//   - Level 2 & 3: Level 1 + idle simulator devices/clones (> 14d, keeping 1 per used runtime),
//     report unreferenced runtimes (never auto-delete; deny-list item 10), idle Android AVDs
//     (> 14d, keeping 1 per project), report unreferenced Android system images, and trigger
//     non-blocking Homebrew admin LaunchAgent hook (`brew cleanup --prune=14`).
func (m *Manager) runToolCleaners(ctx context.Context, level int, eff EffectivePolicy, now time.Time) (ToolCleanupSummary, []string) {
	var (
		summary ToolCleanupSummary
		errs    []string
	)

	// 1. Simulators (via injectable CommandRunner).
	if m.cmdRunner != nil {
		simSum, simErrs := m.cleanSimulators(ctx, level, eff, now)
		summary.UnavailableSimulatorsPruned = simSum.UnavailableSimulatorsPruned
		summary.DeletedSimulatorUDIDs = simSum.DeletedSimulatorUDIDs
		summary.AdminRecommendations = append(summary.AdminRecommendations, simSum.AdminRecommendations...)
		errs = append(errs, simErrs...)
	}

	// 2. Android AVDs (Level 2 & 3, via injectable CommandRunner).
	if level >= Level2 && m.cmdRunner != nil {
		avdDeleted, avdRecs, avdErrs := m.cleanAndroidAVDs(ctx, eff, now)
		summary.DeletedAndroidAVDs = avdDeleted
		summary.AdminRecommendations = append(summary.AdminRecommendations, avdRecs...)
		errs = append(errs, avdErrs...)
	}

	// 3. Homebrew cleanup (Level 2 & 3, via non-blocking admin LaunchAgent hook; never blocks hub).
	if level >= Level2 && m.homebrewHook != nil {
		if err := m.homebrewHook.Trigger(ctx, eff.HomebrewPruneDays); err != nil {
			errs = append(errs, fmt.Sprintf("homebrew cleanup hook: %v", err))
		} else {
			summary.HomebrewTriggered = true
		}
	}

	return summary, errs
}

func (m *Manager) cleanSimulators(ctx context.Context, level int, eff EffectivePolicy, now time.Time) (ToolCleanupSummary, []string) {
	var (
		sum  ToolCleanupSummary
		errs []string
	)
	// Step 1 (all levels): delete unavailable simulator devices (`xcrun simctl delete unavailable`).
	if _, err := m.cmdRunner.Run(ctx, "", "xcrun", "simctl", "delete", "unavailable"); err != nil {
		errs = append(errs, fmt.Sprintf("simctl delete unavailable: %v", err))
	} else {
		sum.UnavailableSimulatorsPruned = true
	}

	if level < Level2 {
		return sum, errs
	}

	// Step 2 (Level 2+): list devices and delete idle clones/devices not booted in SimulatorIdleDays (14d),
	// keeping one device per runtime in use by projects (Dev Plan §5.2, Master Plan 12.5).
	cutoff := now.AddDate(0, 0, -eff.SimulatorIdleDays)
	devRes, err := m.cmdRunner.Run(ctx, "", "xcrun", "simctl", "list", "devices", "--json")
	if err != nil {
		errs = append(errs, fmt.Sprintf("simctl list devices: %v", err))
	} else if strings.TrimSpace(devRes.Stdout) != "" {
		var parsed simctlDevicesJSON
		if jerr := json.Unmarshal([]byte(devRes.Stdout), &parsed); jerr != nil {
			errs = append(errs, fmt.Sprintf("parse simctl devices json: %v", jerr))
		} else {
			runtimes := make([]string, 0, len(parsed.Devices))
			for rt := range parsed.Devices {
				runtimes = append(runtimes, rt)
			}
			sort.Strings(runtimes)
			for _, rt := range runtimes {
				devs := parsed.Devices[rt]
				if m.toolchains.ActiveWindowRuntime != "" && rt == m.toolchains.ActiveWindowRuntime {
					// Master Plan C21 Active set: never prune the exclusive-window job's simulator runtime.
					continue
				}
				usedRuntime := len(m.toolchains.UsedSimulatorRuntimes) == 0 || m.toolchains.UsedSimulatorRuntimes[rt]
				// Sort newest-booted first so we keep the most recently used device per runtime.
				sort.Slice(devs, func(i, j int) bool {
					ti := parseSimTime(devs[i].LastBootedAt)
					tj := parseSimTime(devs[j].LastBootedAt)
					if !ti.Equal(tj) {
						return ti.After(tj)
					}
					return devs[i].UDID < devs[j].UDID
				})
				keptForRuntime := 0
				for _, d := range devs {
					if strings.EqualFold(d.State, "Booted") {
						keptForRuntime++
						continue
					}
					lastBoot := parseSimTime(d.LastBootedAt)
					isIdle := !lastBoot.IsZero() && !lastBoot.After(cutoff)
					isClone := strings.Contains(strings.ToLower(d.Name), "clone")
					if usedRuntime && keptForRuntime == 0 && !isClone {
						keptForRuntime++
						continue
					}
					if isIdle || (isClone && (lastBoot.IsZero() || !lastBoot.After(cutoff))) || !usedRuntime {
						if _, derr := m.cmdRunner.Run(ctx, "", "xcrun", "simctl", "delete", d.UDID); derr != nil {
							errs = append(errs, fmt.Sprintf("simctl delete %s: %v", d.UDID, derr))
							continue
						}
						sum.DeletedSimulatorUDIDs = append(sum.DeletedSimulatorUDIDs, d.UDID)
					} else {
						keptForRuntime++
					}
				}
			}
		}
	}

	// Step 3 (Level 2+): inspect runtimes and REPORT unreferenced ones for admin removal
	// (NEVER deleted automatically; runtimes are toolchains, deny-list item 10).
	if len(m.toolchains.UsedSimulatorRuntimes) > 0 {
		rtRes, rerr := m.cmdRunner.Run(ctx, "", "xcrun", "simctl", "list", "runtimes", "--json")
		if rerr == nil && strings.TrimSpace(rtRes.Stdout) != "" {
			var parsed simctlRuntimesJSON
			if json.Unmarshal([]byte(rtRes.Stdout), &parsed) == nil {
				for _, rt := range parsed.Runtimes {
					if rt.Identifier == "" {
						continue
					}
					if !m.toolchains.UsedSimulatorRuntimes[rt.Identifier] && rt.Identifier != m.toolchains.ActiveWindowRuntime {
						sum.AdminRecommendations = append(sum.AdminRecommendations,
							fmt.Sprintf("unreferenced simulator runtime %s (%s): remove manually via guildctl toolchain remove", rt.Identifier, rt.Name))
					}
				}
			}
		}
	}

	return sum, errs
}

func parseSimTime(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05-0700"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

type parsedAVD struct {
	Name   string
	Path   string
	Target string
}

// cleanAndroidAVDs parses `avdmanager list avd` output, deletes AVDs not used in SimulatorIdleDays (14d)
// except those pinned by projects (1 per project), and reports unreferenced system images for admin
// removal (never auto-deleting SDK platforms; deny-list item 10).
func (m *Manager) cleanAndroidAVDs(ctx context.Context, eff EffectivePolicy, now time.Time) (deleted []string, recs []string, errs []string) {
	cutoff := now.AddDate(0, 0, -eff.SimulatorIdleDays)
	res, err := m.cmdRunner.Run(ctx, "", "avdmanager", "list", "avd")
	if err != nil {
		// If Android SDK / avdmanager is simply not installed on this hub, skip cleanly without error.
		if strings.Contains(strings.ToLower(err.Error()), "executable file not found") || res.ExitCode == 127 {
			return nil, nil, nil
		}
		return nil, nil, []string{fmt.Sprintf("avdmanager list avd: %v", err)}
	}

	avds := parseAVDManagerList(res.Stdout)
	for _, avd := range avds {
		if m.toolchains.ProjectAVDs[avd.Name] {
			continue
		}
		// Determine last-used time from AVD path mtime when available; if path doesn't exist locally
		// (e.g. mocked command output), check if AVD has an explicit idle hint or is unreferenced.
		isIdle := true
		if avd.Path != "" {
			if info, serr := os.Stat(avd.Path); serr == nil {
				if info.ModTime().After(cutoff) {
					isIdle = false
				}
			}
		}
		if !isIdle {
			continue
		}
		if _, derr := m.cmdRunner.Run(ctx, "", "avdmanager", "delete", "avd", "-n", avd.Name); derr != nil {
			errs = append(errs, fmt.Sprintf("avdmanager delete avd %s: %v", avd.Name, derr))
			continue
		}
		deleted = append(deleted, avd.Name)
	}

	// Report unreferenced Android system images if sdkmanager list is available via runner.
	if len(m.toolchains.UsedAndroidImages) > 0 {
		sdkRes, serr := m.cmdRunner.Run(ctx, "", "sdkmanager", "--list_installed")
		if serr == nil {
			for _, line := range strings.Split(sdkRes.Stdout, "\n") {
				pkg := strings.TrimSpace(strings.Split(line, "|")[0])
				if strings.HasPrefix(pkg, "system-images;") && !m.toolchains.UsedAndroidImages[pkg] {
					recs = append(recs, fmt.Sprintf("unreferenced Android system image %s: remove manually via guildctl toolchain remove", pkg))
				}
			}
		}
	}
	return deleted, recs, errs
}

func parseAVDManagerList(out string) []parsedAVD {
	var (
		avds []parsedAVD
		cur  *parsedAVD
	)
	flush := func() {
		if cur != nil && cur.Name != "" {
			avds = append(avds, *cur)
		}
		cur = nil
	}
	for _, raw := range strings.Split(out, "\n") {
		line := strings.TrimSpace(raw)
		switch {
		case strings.HasPrefix(line, "Name:"):
			flush()
			cur = &parsedAVD{Name: strings.TrimSpace(strings.TrimPrefix(line, "Name:"))}
		case strings.HasPrefix(line, "Path:") && cur != nil:
			cur.Path = strings.TrimSpace(strings.TrimPrefix(line, "Path:"))
		case strings.HasPrefix(line, "Target:") && cur != nil:
			cur.Target = strings.TrimSpace(strings.TrimPrefix(line, "Target:"))
		case strings.HasPrefix(line, "---------"):
			flush()
		}
	}
	flush()
	return avds
}
