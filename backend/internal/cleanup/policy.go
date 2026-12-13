package cleanup

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/CodeByVoid/guildhall/backend/internal/disk"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
)

const gib uint64 = 1 << 30

// Policy models guildhall-ops/cleanup/policy.yaml (Dev Plan §5.1, Master Plan C21).
// The deny list is never represented here; it is compiled into Deleter.
type Policy struct {
	Thresholds      ThresholdsYAML  `yaml:"thresholds"`
	Schedule        ScheduleYAML    `yaml:"schedule"`
	Retention       RetentionYAML   `yaml:"retention"`
	CapsGB          CacheCapsGBYAML `yaml:"caps_gb"`
	UnusedCacheDays int             `yaml:"unused_cache_days"`
	DiskClass       DiskClassYAML   `yaml:"disk_class,omitempty"`
}

type ThresholdsYAML struct {
	Level1     int `yaml:"level1"`
	Level2     int `yaml:"level2"`
	HoldBuilds int `yaml:"hold_builds"`
	Level3     int `yaml:"level3"`
	Stop       int `yaml:"stop"`
}

func (t ThresholdsYAML) ToDisk() disk.Thresholds {
	return disk.Thresholds{
		Level1:     t.Level1,
		Level2:     t.Level2,
		HoldBuilds: t.HoldBuilds,
		Level3:     t.Level3,
		Stop:       t.Stop,
	}
}

type ScheduleYAML struct {
	Nightly      string         `yaml:"nightly"`
	Weekly       WeeklySchedule `yaml:"weekly"`
	MonitorEvery string         `yaml:"monitor_every"`
}

type WeeklySchedule struct {
	Day string `yaml:"day"`
	At  string `yaml:"at"`
}

type RetentionYAML struct {
	BuildLogsFullDays       int            `yaml:"build_logs_full_days"`
	BuildLogsTrimmedDays    int            `yaml:"build_logs_trimmed_days"`
	TestResultsDays         int            `yaml:"test_results_days"`
	ArtifactsKeepLatest     int            `yaml:"artifacts_keep_latest"`
	NonReleaseArtifactsDays int            `yaml:"non_release_artifacts_days,omitempty"`
	ReleaseArtifactsDays    int            `yaml:"release_artifacts_days"`
	PreviewAfterCloseDays   int            `yaml:"preview_after_close_days"`
	WorktreeAfterMergeHours int            `yaml:"worktree_after_merge_hours"`
	WorktreeIdleDays        int            `yaml:"worktree_idle_days"`
	ExecutorSessionsDays    int            `yaml:"executor_sessions_days"`
	ServiceLogs             ServiceLogYAML `yaml:"service_logs"`
	PromptTextDays          int            `yaml:"prompt_text_days"`
	ClientErrorsDays        int            `yaml:"client_errors_days"`
}

type ServiceLogYAML struct {
	PlainDays      int `yaml:"plain_days"`
	CompressedDays int `yaml:"compressed_days"`
}

type CacheCapsGBYAML struct {
	DerivedDataPerProject int `yaml:"derived_data_per_project"`
	Gradle                int `yaml:"gradle"`
	SwiftPM               int `yaml:"swiftpm,omitempty"`
	Npm                   int `yaml:"npm"`
	Pnpm                  int `yaml:"pnpm"`
	Nuget                 int `yaml:"nuget"`
	Go                    int `yaml:"go"`
	Cargo                 int `yaml:"cargo"`
	Android               int `yaml:"android,omitempty"`
}

type DiskClassYAML struct {
	Small *DiskClassOverride `yaml:"small,omitempty"`
}

type DiskClassOverride struct {
	Retention *RetentionYAML   `yaml:"retention,omitempty"`
	CapsGB    *CacheCapsGBYAML `yaml:"caps_gb,omitempty"`
}

// DefaultPolicy returns the spec default clean-up policy (Dev Plan §5.1, Master Plan C21, Part 21.11).
func DefaultPolicy() Policy {
	return Policy{
		Thresholds: ThresholdsYAML{
			Level1:     70,
			Level2:     80,
			HoldBuilds: 85,
			Level3:     90,
			Stop:       95,
		},
		Schedule: ScheduleYAML{
			Nightly:      "02:30",
			Weekly:       WeeklySchedule{Day: "sunday", At: "03:30"},
			MonitorEvery: "10m",
		},
		Retention: RetentionYAML{
			BuildLogsFullDays:       30,
			BuildLogsTrimmedDays:    180,
			TestResultsDays:         30,
			ArtifactsKeepLatest:     3,
			NonReleaseArtifactsDays: 7,
			ReleaseArtifactsDays:    90,
			PreviewAfterCloseDays:   7,
			WorktreeAfterMergeHours: 24,
			WorktreeIdleDays:        30,
			ExecutorSessionsDays:    30,
			ServiceLogs:             ServiceLogYAML{PlainDays: 14, CompressedDays: 90},
			PromptTextDays:          180,
			ClientErrorsDays:        90,
		},
		CapsGB: CacheCapsGBYAML{
			DerivedDataPerProject: 15,
			Gradle:                15,
			SwiftPM:               10,
			Npm:                   10,
			Pnpm:                  10,
			Nuget:                 10,
			Go:                    10,
			Cargo:                 10,
			Android:               10,
		},
		UnusedCacheDays: 14,
		DiskClass: DiskClassYAML{
			Small: &DiskClassOverride{
				Retention: &RetentionYAML{
					BuildLogsFullDays:       14,
					BuildLogsTrimmedDays:    90,
					TestResultsDays:         14,
					NonReleaseArtifactsDays: 3,
					ReleaseArtifactsDays:    30,
					PreviewAfterCloseDays:   2,
					WorktreeIdleDays:        7,
					ExecutorSessionsDays:    14,
					ServiceLogs:             ServiceLogYAML{PlainDays: 7, CompressedDays: 30},
				},
				CapsGB: &CacheCapsGBYAML{
					DerivedDataPerProject: 8,
					Gradle:                8,
					SwiftPM:               4,
					Npm:                   4,
					Pnpm:                  4,
					Nuget:                 4,
					Go:                    4,
					Cargo:                 4,
					Android:               4,
				},
			},
		},
	}
}

// LoadPolicyFile reads, parses and validates a clean-up policy YAML file.
func LoadPolicyFile(path string) (Policy, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Policy{}, fmt.Errorf("cleanup: read policy %s: %w", path, err)
	}
	return ParsePolicy(data)
}

// ParsePolicy parses and validates policy YAML. Any key targeting stage archives (`archive`) is
// refused with ErrArchiveRetainedForever (Master Plan C21, Dev Plan §0.2 item 24, Q18).
func ParsePolicy(data []byte) (Policy, error) {
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		return Policy{}, fmt.Errorf("cleanup: parse policy yaml: %w", err)
	}
	if key := findArchivePolicyKey(&root); key != "" {
		return Policy{}, fmt.Errorf("cleanup: %w: policy key %q cannot configure archive retention", ErrArchiveRetainedForever, key)
	}

	p := DefaultPolicy()
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&p); err != nil && !errors.Is(err, io.EOF) {
		return Policy{}, fmt.Errorf("cleanup: decode policy: %w", err)
	}
	if err := p.Validate(); err != nil {
		return Policy{}, err
	}
	return p, nil
}

// MarshalPolicyYAML renders p as canonical YAML text.
func MarshalPolicyYAML(p Policy) ([]byte, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(p); err != nil {
		_ = enc.Close()
		return nil, fmt.Errorf("cleanup: marshal policy yaml: %w", err)
	}
	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("cleanup: close yaml encoder: %w", err)
	}
	return buf.Bytes(), nil
}

// findArchivePolicyKey recursively inspects YAML mapping keys so no policy can set retention,
// caps, or clean-up levels for stage archives (Master Plan C21).
func findArchivePolicyKey(n *yaml.Node) string {
	if n == nil {
		return ""
	}
	if n.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(n.Content); i += 2 {
			k := n.Content[i].Value
			if strings.Contains(strings.ToLower(k), "archive") {
				return k
			}
			if found := findArchivePolicyKey(n.Content[i+1]); found != "" {
				return found
			}
		}
		return ""
	}
	for _, child := range n.Content {
		if found := findArchivePolicyKey(child); found != "" {
			return found
		}
	}
	return ""
}

// Validate checks threshold ordering and positive retention/cap fields.
func (p Policy) Validate() error {
	if err := p.Thresholds.ToDisk().Validate(); err != nil {
		return err
	}
	if p.Schedule.MonitorEvery != "" {
		d, err := time.ParseDuration(p.Schedule.MonitorEvery)
		if err != nil || d <= 0 {
			return fmt.Errorf("cleanup: invalid schedule.monitor_every %q", p.Schedule.MonitorEvery)
		}
	}
	if p.Retention.BuildLogsFullDays <= 0 || p.Retention.BuildLogsTrimmedDays <= 0 ||
		p.Retention.TestResultsDays <= 0 || p.Retention.ArtifactsKeepLatest <= 0 ||
		p.Retention.NonReleaseArtifactsDays <= 0 ||
		p.Retention.ReleaseArtifactsDays <= 0 || p.Retention.PreviewAfterCloseDays <= 0 ||
		p.Retention.WorktreeAfterMergeHours <= 0 || p.Retention.WorktreeIdleDays <= 0 ||
		p.Retention.ExecutorSessionsDays <= 0 || p.Retention.ServiceLogs.PlainDays <= 0 ||
		p.Retention.ServiceLogs.CompressedDays <= 0 ||
		p.Retention.PromptTextDays <= 0 || p.Retention.ClientErrorsDays <= 0 {
		return errors.New("cleanup: retention values must be positive")
	}
	if p.CapsGB.DerivedDataPerProject <= 0 || p.CapsGB.Gradle <= 0 || p.CapsGB.SwiftPM <= 0 ||
		p.CapsGB.Npm <= 0 || p.CapsGB.Pnpm <= 0 || p.CapsGB.Nuget <= 0 ||
		p.CapsGB.Go <= 0 || p.CapsGB.Cargo <= 0 || p.CapsGB.Android <= 0 {
		return errors.New("cleanup: cache caps_gb values must be positive")
	}
	if p.UnusedCacheDays <= 0 {
		return errors.New("cleanup: unused_cache_days must be positive")
	}
	return nil
}

// EffectivePolicy resolves retention and cache caps for the active limits.Caps (combining policy
// defaults, disk_class.small overrides, and caps from internal/limits so caps never exceed limits.Caps).
type EffectivePolicy struct {
	DiskClass               limits.DiskClass
	Thresholds              disk.Thresholds
	BuildLogsFullDays       int
	BuildLogsTrimmedDays    int
	TestResultsDays         int
	ArtifactsKeepLatest     int
	NonReleaseArtifactsDays int
	ReleaseArtifactsDays    int
	ReleaseOffsiteAfterDays int // 30 on disk-small (from limits.Caps), 0 on disk-normal (uses ReleaseArtifactsDays=90)
	PreviewAfterCloseDays   int
	WorktreeAfterMergeHours int
	WorktreeIdleDays        int
	WorktreesActiveCap      int // 12 on disk-small (from limits.Caps), 0 on disk-normal (no cap)
	ExecutorSessionsDays    int
	ServiceLogsPlainDays    int
	ServiceLogsGzipDays     int
	PromptTextDays          int
	ClientErrorsDays        int
	DerivedDataIdleDays     int
	UnusedCacheDays         int
	SimulatorIdleDays       int
	XcodeArchiveDays        int
	HomebrewPruneDays       int
	TempScratchMaxAge       time.Duration
	BlobGCGracePeriod       time.Duration
	CacheCapsBytes          map[string]uint64
}

// ResolveEffective applies caps (from limits.Caps) and disk-class overrides to policy.
// Any policy cap larger than the corresponding limits.Caps value is clamped to limits.Caps (Dev Plan §0.2 item 17).
func ResolveEffective(p Policy, caps limits.Caps) EffectivePolicy {
	ret := p.Retention
	cc := p.CapsGB
	if caps.DiskClass() == limits.DiskSmall && p.DiskClass.Small != nil {
		if sr := p.DiskClass.Small.Retention; sr != nil {
			overridePos(&ret.BuildLogsFullDays, sr.BuildLogsFullDays)
			overridePos(&ret.BuildLogsTrimmedDays, sr.BuildLogsTrimmedDays)
			overridePos(&ret.TestResultsDays, sr.TestResultsDays)
			overridePos(&ret.ArtifactsKeepLatest, sr.ArtifactsKeepLatest)
			overridePos(&ret.NonReleaseArtifactsDays, sr.NonReleaseArtifactsDays)
			overridePos(&ret.ReleaseArtifactsDays, sr.ReleaseArtifactsDays)
			overridePos(&ret.PreviewAfterCloseDays, sr.PreviewAfterCloseDays)
			overridePos(&ret.WorktreeAfterMergeHours, sr.WorktreeAfterMergeHours)
			overridePos(&ret.WorktreeIdleDays, sr.WorktreeIdleDays)
			overridePos(&ret.ExecutorSessionsDays, sr.ExecutorSessionsDays)
			overridePos(&ret.ServiceLogs.PlainDays, sr.ServiceLogs.PlainDays)
			overridePos(&ret.ServiceLogs.CompressedDays, sr.ServiceLogs.CompressedDays)
			overridePos(&ret.PromptTextDays, sr.PromptTextDays)
			overridePos(&ret.ClientErrorsDays, sr.ClientErrorsDays)
		}
		if sc := p.DiskClass.Small.CapsGB; sc != nil {
			overridePos(&cc.DerivedDataPerProject, sc.DerivedDataPerProject)
			overridePos(&cc.Gradle, sc.Gradle)
			overridePos(&cc.SwiftPM, sc.SwiftPM)
			overridePos(&cc.Npm, sc.Npm)
			overridePos(&cc.Pnpm, sc.Pnpm)
			overridePos(&cc.Nuget, sc.Nuget)
			overridePos(&cc.Go, sc.Go)
			overridePos(&cc.Cargo, sc.Cargo)
			overridePos(&cc.Android, sc.Android)
		}
	}

	// Enforce limits.Caps ceilings where defined (ADR 0030, Master Plan Part 21.11).
	buildLogsFull := ret.BuildLogsFullDays
	if capDays := caps.JobLogDays(); capDays > 0 && buildLogsFull > capDays {
		buildLogsFull = capDays
	}
	nonReleaseDays := ret.NonReleaseArtifactsDays
	if nonReleaseDays <= 0 {
		nonReleaseDays = 7
	}
	if capNR := caps.NonReleaseArtifactDays(); capNR > 0 && nonReleaseDays > capNR {
		nonReleaseDays = capNR
	}
	derivedIdle := p.UnusedCacheDays
	if capIdle := caps.DerivedDataIdleDays(); capIdle > 0 && derivedIdle > capIdle {
		derivedIdle = capIdle
	}
	gradleBytes := uint64(cc.Gradle) * gib
	if capGradle := caps.GradleCacheCapBytes(); capGradle > 0 && gradleBytes > capGradle {
		gradleBytes = capGradle
	}
	releaseOffsite := caps.ReleaseArchiveOffsiteAfterDays()
	releaseLocal := ret.ReleaseArtifactsDays
	if releaseOffsite > 0 && releaseLocal > releaseOffsite {
		releaseLocal = releaseOffsite
	}
	swiftpmGB := cc.SwiftPM
	if swiftpmGB <= 0 {
		if caps.DiskClass() == limits.DiskSmall {
			swiftpmGB = 4
		} else {
			swiftpmGB = 10
		}
	}
	androidGB := cc.Android
	if androidGB <= 0 {
		if caps.DiskClass() == limits.DiskSmall {
			androidGB = 4
		} else {
			androidGB = 10
		}
	}

	return EffectivePolicy{
		DiskClass:               caps.DiskClass(),
		Thresholds:              p.Thresholds.ToDisk(),
		BuildLogsFullDays:       buildLogsFull,
		BuildLogsTrimmedDays:    ret.BuildLogsTrimmedDays,
		TestResultsDays:         ret.TestResultsDays,
		ArtifactsKeepLatest:     ret.ArtifactsKeepLatest,
		NonReleaseArtifactsDays: nonReleaseDays,
		ReleaseArtifactsDays:    releaseLocal,
		ReleaseOffsiteAfterDays: releaseOffsite,
		PreviewAfterCloseDays:   ret.PreviewAfterCloseDays,
		WorktreeAfterMergeHours: ret.WorktreeAfterMergeHours,
		WorktreeIdleDays:        ret.WorktreeIdleDays,
		WorktreesActiveCap:      caps.WorktreesActiveCap(),
		ExecutorSessionsDays:    ret.ExecutorSessionsDays,
		ServiceLogsPlainDays:    ret.ServiceLogs.PlainDays,
		ServiceLogsGzipDays:     ret.ServiceLogs.CompressedDays,
		PromptTextDays:          ret.PromptTextDays,
		ClientErrorsDays:        ret.ClientErrorsDays,
		DerivedDataIdleDays:     derivedIdle,
		UnusedCacheDays:         p.UnusedCacheDays,
		SimulatorIdleDays:       DefaultSimulatorIdleDays,
		XcodeArchiveDays:        DefaultXcodeArchiveDays,
		HomebrewPruneDays:       DefaultHomebrewPruneDays,
		TempScratchMaxAge:       24 * time.Hour,
		BlobGCGracePeriod:       DefaultBlobGCGracePeriod,
		CacheCapsBytes: map[string]uint64{
			"derived_data": uint64(cc.DerivedDataPerProject) * gib,
			"gradle":       gradleBytes,
			"swiftpm":      uint64(swiftpmGB) * gib,
			"npm":          uint64(cc.Npm) * gib,
			"pnpm":         uint64(cc.Pnpm) * gib,
			"nuget":        uint64(cc.Nuget) * gib,
			"go":           uint64(cc.Go) * gib,
			"cargo":        uint64(cc.Cargo) * gib,
			"android":      uint64(androidGB) * gib,
		},
	}
}

func overridePos(dst *int, src int) {
	if src > 0 {
		*dst = src
	}
}
