package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/limits"
)

const (
	ReportSchemaVersion = 1

	ModeCIFake    = "ci-fake"
	ModeReference = "reference"

	MeasureStatusPass          = "pass"
	MeasureStatusFail          = "fail"
	MeasureStatusNotMeasuredCI = "not_measured_in_ci"
	MeasureStatusSkipped       = "skipped"
)

// CapsSnapshot records the active limits.Caps values enforced during the load test so
// scripts/phase-gate-check.sh and verdict can reject any report whose caps exceeded the profile.
type CapsSnapshot struct {
	Profile                string `json:"profile"`
	DiskClass              string `json:"disk_class"`
	AgentTurnsTotal        int    `json:"agent_turns_total"`
	HermesRuns             int    `json:"hermes_runs"`
	HermesProcesses        int    `json:"hermes_processes"`
	ClaudeProcesses        int    `json:"claude_processes"`
	CodexProcesses         int    `json:"codex_processes"`
	ACPProcesses           int    `json:"acp_processes"`
	CodexACPShareSlot      bool   `json:"codex_acp_share_slot"`
	ExecutorProcessesTotal int    `json:"executor_processes_total"`
	ReporterRuns           int    `json:"reporter_runs"`
	BuildJobsOnHub         int    `json:"build_jobs_on_hub"`
	GoMemLimitBytes        uint64 `json:"gomemlimit_bytes"`
	WindowHeavyBudgetBytes uint64 `json:"window_heavy_budget_bytes"`
	StreamSendBufferBytes  uint64 `json:"stream_send_buffer_bytes"`
	SQLiteCacheBytes       uint64 `json:"sqlite_cache_bytes"`
	SQLiteMmapBytes        uint64 `json:"sqlite_mmap_bytes"`
	SQLiteReaders          int    `json:"sqlite_readers"`
	GuardWarnSwapBytes     uint64 `json:"guard_warn_swap_bytes"`
	GuardCritSwapBytes     uint64 `json:"guard_crit_swap_bytes"`
	CapsExceededProfile    bool   `json:"caps_exceeded_profile"`
	CapRefusals            int    `json:"cap_refusals"`
}

func snapshotCaps(caps limits.Caps, refusals int) CapsSnapshot {
	base := limits.For(caps.Name(), caps.DiskClass())
	exceeded := refusals > 0 ||
		caps.AgentTurnsTotal() > base.AgentTurnsTotal() ||
		caps.HermesRuns() > base.HermesRuns() ||
		caps.ExecutorProcessesTotal() > base.ExecutorProcessesTotal() ||
		caps.BuildJobsOnHub() > base.BuildJobsOnHub() ||
		caps.GoMemLimitBytes() > base.GoMemLimitBytes() ||
		caps.WindowHeavyBudgetBytes() > base.WindowHeavyBudgetBytes()

	return CapsSnapshot{
		Profile:                string(caps.Name()),
		DiskClass:              string(caps.DiskClass()),
		AgentTurnsTotal:        caps.AgentTurnsTotal(),
		HermesRuns:             caps.HermesRuns(),
		HermesProcesses:        caps.HermesProcesses(),
		ClaudeProcesses:        caps.ClaudeProcesses(),
		CodexProcesses:         caps.CodexProcesses(),
		ACPProcesses:           caps.ACPProcesses(),
		CodexACPShareSlot:      caps.CodexACPShareSlot(),
		ExecutorProcessesTotal: caps.ExecutorProcessesTotal(),
		ReporterRuns:           caps.ReporterRuns(),
		BuildJobsOnHub:         caps.BuildJobsOnHub(),
		GoMemLimitBytes:        caps.GoMemLimitBytes(),
		WindowHeavyBudgetBytes: caps.WindowHeavyBudgetBytes(),
		StreamSendBufferBytes:  caps.StreamSendBufferBytes(),
		SQLiteCacheBytes:       caps.SQLiteCacheBytes(),
		SQLiteMmapBytes:        caps.SQLiteMmapBytes(),
		SQLiteReaders:          caps.SQLiteReaders(),
		GuardWarnSwapBytes:     caps.GuardWarnSwapBytes(),
		GuardCritSwapBytes:     caps.GuardCritSwapBytes(),
		CapsExceededProfile:    exceeded,
		CapRefusals:            refusals,
	}
}

// MetricsSummary captures every numeric measurement collected during Scenario A and Scenario B.
type MetricsSummary struct {
	MembersSimulated   int      `json:"members_simulated"`
	WSConnections      int      `json:"ws_connections"`
	WSSubscriptions    int      `json:"ws_subscriptions"`
	WSFramesReceived   int64    `json:"ws_frames_received"`
	WSEventGaps        int64    `json:"ws_event_gaps"`
	WSDuplicateEvents  int64    `json:"ws_duplicate_events"`
	WSDroppedFrames    int64    `json:"ws_dropped_frames"`
	WSFanoutP50Ms      float64  `json:"ws_fanout_p50_ms"`
	WSFanoutP95Ms      float64  `json:"ws_fanout_p95_ms"`
	WSFanoutP99Ms      float64  `json:"ws_fanout_p99_ms"`
	WSFanoutMaxMs      float64  `json:"ws_fanout_max_ms"`
	ServerFanoutP95Ms  float64  `json:"server_fanout_p95_ms"`
	AcceptP50Ms        float64  `json:"accept_p50_ms"`
	AcceptP95Ms        float64  `json:"accept_p95_ms"`
	StatusReadP50Ms    float64  `json:"status_read_p50_ms"`
	StatusReadP95Ms    float64  `json:"status_read_p95_ms"`
	BacklogEditP50Ms   float64  `json:"backlog_edit_p50_ms"`
	BacklogEditP95Ms   float64  `json:"backlog_edit_p95_ms"`
	MessagesSent       int64    `json:"messages_sent"`
	TurnsCompleted     int64    `json:"turns_completed"`
	TurnsHermes        int64    `json:"turns_hermes"`
	TurnsClaudeCode    int64    `json:"turns_claudecode"`
	TurnsCodex         int64    `json:"turns_codex"`
	TurnsACP           int64    `json:"turns_acp"`
	PeakTurns          int      `json:"peak_concurrent_turns"`
	PeakExecutors      int      `json:"peak_concurrent_executors"`
	PeakCodexACP       int      `json:"peak_concurrent_codex_acp"`
	TurnsWaitedSlot    int64    `json:"turns_waited_agent_slot"`
	TurnsWaitedShared  int64    `json:"turns_waited_shared_slot"`
	BuildJobsCompleted int64    `json:"build_jobs_completed"`
	BuildJobsHeavy     int64    `json:"build_jobs_heavy_window"`
	PeakHubBuilds      int      `json:"peak_concurrent_hub_builds"`
	WindowManualStart  bool     `json:"window_manual_started"`
	WindowChatStreamed bool     `json:"window_chat_streamed_during_heavy"`
	GuilddPeakHeapMB   float64  `json:"guildd_peak_heap_mb"`
	GuilddPeakRSSMB    float64  `json:"guildd_peak_rss_mb"`
	GuilddBudgetMB     float64  `json:"guildd_budget_mb"`
	MemGuardCritical   int      `json:"memory_guard_critical_count"`
	MemGuardWarnPct    float64  `json:"memory_guard_warn_pct"`
	SwapUsedPeakBytes  uint64   `json:"swap_used_peak_bytes"`
	SwapWritesBytes    uint64   `json:"swap_writes_bytes"`
	HeavyJobPeakBytes  uint64   `json:"heavy_job_peak_bytes"`
	AuditChainVerified bool     `json:"audit_chain_verified"`
	AuditRowsVerified  int64    `json:"audit_rows_verified"`
	ErrorCount         int      `json:"error_count"`
	ErrorSamples       []string `json:"error_samples,omitempty"`
}

// MeasureResult is one pass/fail row in the WP-034 / §19.11 gate table.
type MeasureResult struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Target string `json:"target"`
	Actual string `json:"actual"`
	Pass   bool   `json:"pass"`
	Status string `json:"status"` // pass | fail | not_measured_in_ci | skipped
}

// Report is the canonical machine-readable JSON output emitted by `tools/loadtest`
// and checked by `tools/loadtest verdict` and `scripts/phase-gate-check.sh`.
type Report struct {
	SchemaVersion      int             `json:"schema_version"`
	Mode               string          `json:"mode"`
	Profile            string          `json:"profile"`
	ProfileDisplayName string          `json:"profile_display_name"`
	DiskClass          string          `json:"disk_class"`
	Phase              int             `json:"phase"`
	Target             string          `json:"target"`
	Quick              bool            `json:"quick"`
	StartedAt          string          `json:"started_at"`
	FinishedAt         string          `json:"finished_at"`
	DurationMs         int64           `json:"duration_ms"`
	GitCommit          string          `json:"git_commit"`
	Machine            MachineInfo     `json:"machine"`
	Caps               CapsSnapshot    `json:"caps"`
	Metrics            MetricsSummary  `json:"metrics"`
	Measures           []MeasureResult `json:"measures"`
	Pass               bool            `json:"pass"`
}

// EvaluateMeasures populates r.Measures and r.Pass from r.Metrics and r.Caps according to
// Master Plan Part 21.4–21.5 and Dev Plan §19.11.
func EvaluateMeasures(r *Report) {
	m := r.Metrics
	c := r.Caps
	isLean := r.Profile == string(limits.Lean)
	isRef := r.Mode == ModeReference

	measures := []MeasureResult{
		{
			ID:     "ws_fanout_p95",
			Name:   "WS fan-out p95 (hub to viewer)",
			Target: "<= 30.0 ms",
			Actual: fmt.Sprintf("%.2f ms (server %.2f ms)", m.WSFanoutP95Ms, m.ServerFanoutP95Ms),
			Pass:   m.WSFramesReceived > 0 && m.WSFanoutP95Ms <= 30.0,
		},
		{
			ID:     "message_accept_p95",
			Name:   "Message accept p95",
			Target: "<= 150.0 ms",
			Actual: fmt.Sprintf("%.2f ms", m.AcceptP95Ms),
			Pass:   m.MessagesSent > 0 && m.AcceptP95Ms <= 150.0,
		},
		{
			ID:     "status_read_p95",
			Name:   "Status read p95",
			Target: "<= 100.0 ms",
			Actual: fmt.Sprintf("%.2f ms", m.StatusReadP95Ms),
			Pass:   m.StatusReadP95Ms <= 100.0,
		},
		{
			ID:     "backlog_edit_p95",
			Name:   "Backlog / thread edit p95",
			Target: "<= 200.0 ms",
			Actual: fmt.Sprintf("%.2f ms", m.BacklogEditP95Ms),
			Pass:   m.BacklogEditP95Ms <= 200.0,
		},
		{
			ID:     "ws_zero_gaps_drops",
			Name:   "WS event gaps, duplicates, dropped frames",
			Target: "0 gaps / 0 dupes / 0 drops",
			Actual: fmt.Sprintf("%d gaps / %d dupes / %d drops (%d frames)", m.WSEventGaps, m.WSDuplicateEvents, m.WSDroppedFrames, m.WSFramesReceived),
			Pass:   m.WSFramesReceived > 0 && m.WSEventGaps == 0 && m.WSDuplicateEvents == 0 && m.WSDroppedFrames == 0,
		},
		{
			ID:     "hub_build_concurrency",
			Name:   "Hub build jobs running simultaneously",
			Target: "<= 1 (D7 single hub build slot)",
			Actual: fmt.Sprintf("peak=%d completed=%d", m.PeakHubBuilds, m.BuildJobsCompleted),
			Pass:   m.BuildJobsCompleted > 0 && m.PeakHubBuilds <= 1 && c.BuildJobsOnHub == 1,
		},
		{
			ID:     "profile_turn_cap",
			Name:   "Concurrent agent turns within profile cap",
			Target: fmt.Sprintf("<= %d", c.AgentTurnsTotal),
			Actual: fmt.Sprintf("peak=%d completed=%d waited=%d", m.PeakTurns, m.TurnsCompleted, m.TurnsWaitedSlot),
			Pass:   m.TurnsCompleted > 0 && m.PeakTurns <= c.AgentTurnsTotal && !c.CapsExceededProfile,
		},
		{
			ID:     "profile_executor_cap",
			Name:   "Concurrent coding executors within profile cap",
			Target: fmt.Sprintf("<= %d", c.ExecutorProcessesTotal),
			Actual: fmt.Sprintf("peak=%d (claude=%d codex=%d acp=%d)", m.PeakExecutors, m.TurnsClaudeCode, m.TurnsCodex, m.TurnsACP),
			Pass:   m.PeakExecutors <= c.ExecutorProcessesTotal,
		},
	}

	if isLean {
		measures = append(measures,
			MeasureResult{
				ID:     "lean_codex_acp_shared_slot",
				Name:   "Lean shared 2nd slot (Codex + ACP <= 1, >= 1 ACP turn)",
				Target: "peak(codex+acp) <= 1 && turns_acp >= 1",
				Actual: fmt.Sprintf("peak=%d turns_acp=%d turns_codex=%d waited_shared=%d", m.PeakCodexACP, m.TurnsACP, m.TurnsCodex, m.TurnsWaitedShared),
				Pass:   c.CodexACPShareSlot && m.PeakCodexACP <= 1 && m.TurnsACP >= 1,
			},
			MeasureResult{
				ID:     "lean_heavy_window_routing",
				Name:   "Lean heavy job routed to exclusive window & chat streams during heavy job",
				Target: "heavy_completed >= 1 && manual_window && chat_streamed",
				Actual: fmt.Sprintf("heavy=%d manual=%v chat_streamed=%v", m.BuildJobsHeavy, m.WindowManualStart, m.WindowChatStreamed),
				Pass:   m.BuildJobsHeavy >= 1 && m.WindowManualStart && m.WindowChatStreamed,
			},
		)
	} else {
		measures = append(measures, MeasureResult{
			ID:     "standard_acp_mix",
			Name:   "Standard workload includes ACP + Codex + Claude + Hermes turns",
			Target: "turns_acp >= 1 && turns_hermes >= 1",
			Actual: fmt.Sprintf("hermes=%d claude=%d codex=%d acp=%d", m.TurnsHermes, m.TurnsClaudeCode, m.TurnsCodex, m.TurnsACP),
			Pass:   m.TurnsACP >= 1 && m.TurnsHermes >= 1,
		})
	}

	// Memory budget measure: Go heap-in-use must stay strictly within Caps.GoMemLimitBytes().
	heapPass := m.GuilddPeakHeapMB > 0 && m.GuilddPeakHeapMB <= m.GuilddBudgetMB
	measures = append(measures,
		MeasureResult{
			ID:     "guildd_memory_budget",
			Name:   "guildd Go heap within limits.Caps GOMEMLIMIT budget",
			Target: fmt.Sprintf("<= %.1f MiB", m.GuilddBudgetMB),
			Actual: fmt.Sprintf("heap=%.2f MiB (proc RSS=%.2f MiB)", m.GuilddPeakHeapMB, m.GuilddPeakRSSMB),
			Pass:   heapPass,
		},
		MeasureResult{
			ID:     "memory_guard_critical",
			Name:   "Memory guard critical events",
			Target: "0",
			Actual: fmt.Sprintf("%d (warn %.1f%%)", m.MemGuardCritical, m.MemGuardWarnPct),
			Pass:   m.MemGuardCritical == 0 && m.MemGuardWarnPct <= 10.0,
		},
		MeasureResult{
			ID:     "audit_hash_chain",
			Name:   "Audit SHA-256 hash chain verification",
			Target: "100% verified (> 0 rows)",
			Actual: fmt.Sprintf("verified=%v rows=%d", m.AuditChainVerified, m.AuditRowsVerified),
			Pass:   m.AuditChainVerified && m.AuditRowsVerified > 0,
		},
		MeasureResult{
			ID:     "caps_not_raised",
			Name:   "Profile caps never raised above Master Plan Part 21",
			Target: "caps_exceeded_profile == false",
			Actual: fmt.Sprintf("exceeded=%v refusals=%d", c.CapsExceededProfile, c.CapRefusals),
			Pass:   !c.CapsExceededProfile && c.CapRefusals == 0,
		},
		MeasureResult{
			ID:     "zero_runtime_errors",
			Name:   "Zero workload errors",
			Target: "0 errors",
			Actual: fmt.Sprintf("%d errors", m.ErrorCount),
			Pass:   m.ErrorCount == 0,
		},
	)

	// Host-level OS pressure/swap/heavy footprint rows per DP §19.11: evaluated in `reference` mode,
	// marked `not_measured_in_ci` in `ci-fake` mode.
	swapPeakStatus := MeasureStatusNotMeasuredCI
	swapPeakPass := true
	swapWritesStatus := MeasureStatusNotMeasuredCI
	swapWritesPass := true
	heavyPeakStatus := MeasureStatusNotMeasuredCI
	heavyPeakPass := true

	if isRef {
		swapPeakPass = m.SwapUsedPeakBytes <= c.GuardWarnSwapBytes
		swapPeakStatus = passOrFail(swapPeakPass)
		const maxSwapWritesBytes = 4 * 1024 * 1024 * 1024 // 4 GiB per §19.11
		swapWritesPass = m.SwapWritesBytes <= maxSwapWritesBytes
		swapWritesStatus = passOrFail(swapWritesPass)
		heavyBudget := c.WindowHeavyBudgetBytes
		if heavyBudget == 0 {
			heavyBudget = 4608 * 1024 * 1024
		}
		heavyPeakPass = m.HeavyJobPeakBytes <= heavyBudget
		heavyPeakStatus = passOrFail(heavyPeakPass)
	}

	for i := range measures {
		if measures[i].Status == "" {
			measures[i].Status = passOrFail(measures[i].Pass)
		}
	}

	measures = append(measures,
		MeasureResult{
			ID:     "host_swap_used_peak",
			Name:   "Host swap used peak (Scenario A)",
			Target: fmt.Sprintf("<= %.1f GiB", float64(c.GuardWarnSwapBytes)/(1024*1024*1024)),
			Actual: formatHostBytes(m.SwapUsedPeakBytes, isRef),
			Pass:   swapPeakPass,
			Status: swapPeakStatus,
		},
		MeasureResult{
			ID:     "host_swap_writes",
			Name:   "Host swap writes (Scenario A + B)",
			Target: "<= 4.0 GiB",
			Actual: formatHostBytes(m.SwapWritesBytes, isRef),
			Pass:   swapWritesPass,
			Status: swapWritesStatus,
		},
		MeasureResult{
			ID:     "heavy_job_peak_footprint",
			Name:   "Heavy job peak footprint (Scenario B)",
			Target: "<= 4.5 GiB",
			Actual: formatHostBytes(m.HeavyJobPeakBytes, isRef),
			Pass:   heavyPeakPass,
			Status: heavyPeakStatus,
		},
	)

	allPass := true
	for _, mr := range measures {
		if mr.Status == MeasureStatusFail {
			allPass = false
		}
	}
	r.Measures = measures
	r.Pass = allPass
}

func passOrFail(ok bool) string {
	if ok {
		return MeasureStatusPass
	}
	return MeasureStatusFail
}

func formatHostBytes(b uint64, isRef bool) string {
	if !isRef {
		return "not_measured_in_ci"
	}
	return fmt.Sprintf("%.2f GiB", float64(b)/(1024*1024*1024))
}

// RenderTable formats a human-readable pass/fail summary table for terminal output.
func RenderTable(r Report) string {
	var sb strings.Builder
	verdict := "PASS"
	if !r.Pass {
		verdict = "FAIL"
	}
	fmt.Fprintf(&sb, "Guild Hall Load Test [%s] — profile=%s (%s) mode=%s phase=%d target=%s duration=%s\n",
		verdict, r.Profile, r.ProfileDisplayName, r.Mode, r.Phase, r.Target,
		(time.Duration(r.DurationMs) * time.Millisecond).Round(time.Millisecond))
	fmt.Fprintf(&sb, "Machine: %s (%s/%s, %.1f GiB RAM) commit=%s\n",
		r.Machine.Model, r.Machine.OS, r.Machine.Arch,
		float64(r.Machine.MemBytes)/(1024*1024*1024), r.GitCommit)
	fmt.Fprintf(&sb, "%-30s | %-18s | %-34s | %s\n", "MEASURE", "STATUS", "TARGET", "ACTUAL")
	fmt.Fprintf(&sb, "%s-+-%s-+-%s-+-%s\n",
		strings.Repeat("-", 30), strings.Repeat("-", 18), strings.Repeat("-", 34), strings.Repeat("-", 34))
	for _, mr := range r.Measures {
		status := strings.ToUpper(mr.Status)
		fmt.Fprintf(&sb, "%-30s | %-18s | %-34s | %s\n", truncate(mr.ID, 30), status, truncate(mr.Target, 34), mr.Actual)
	}
	if len(r.Metrics.ErrorSamples) > 0 {
		fmt.Fprintf(&sb, "\nError samples:\n")
		for _, es := range r.Metrics.ErrorSamples {
			fmt.Fprintf(&sb, "  - %s\n", es)
		}
	}
	return sb.String()
}

func truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	if maxLen <= 1 {
		return s[:maxLen]
	}
	return s[:maxLen-1] + "…"
}

// ReadReportFile loads a WP-034 JSON report from disk.
func ReadReportFile(path string) (Report, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Report{}, fmt.Errorf("read report %s: %w", path, err)
	}
	var r Report
	if err := json.Unmarshal(raw, &r); err != nil {
		return Report{}, fmt.Errorf("parse report %s: %w", path, err)
	}
	if r.SchemaVersion == 0 {
		return Report{}, fmt.Errorf("report %s missing schema_version", path)
	}
	return r, nil
}

// FailingMeasures returns all measures whose status is `fail` or whose Pass is false in a live check.
func FailingMeasures(r Report) []MeasureResult {
	var failed []MeasureResult
	for _, mr := range r.Measures {
		if mr.Status == MeasureStatusFail || (!mr.Pass && mr.Status != MeasureStatusNotMeasuredCI && mr.Status != MeasureStatusSkipped) {
			failed = append(failed, mr)
		}
	}
	return failed
}

// ValidateCapsNotRaised checks r.Caps against the compiled Master Plan Part 21 table for r.Profile.
func ValidateCapsNotRaised(r Report) error {
	prof := limits.Name(r.Profile)
	disk := limits.DiskClass(r.DiskClass)
	if disk == "" {
		disk = limits.DiskNormal
	}
	base, err := limits.Lookup(prof, disk)
	if err != nil {
		return fmt.Errorf("unknown profile/disk %q/%q: %w", r.Profile, r.DiskClass, err)
	}
	if r.Caps.CapsExceededProfile || r.Caps.CapRefusals > 0 {
		return fmt.Errorf("report recorded cap override refusal or profile exceedance")
	}
	if r.Caps.AgentTurnsTotal > base.AgentTurnsTotal() {
		return fmt.Errorf("agent_turns_total %d exceeds %s cap %d", r.Caps.AgentTurnsTotal, prof, base.AgentTurnsTotal())
	}
	if r.Caps.HermesRuns > base.HermesRuns() {
		return fmt.Errorf("hermes_runs %d exceeds %s cap %d", r.Caps.HermesRuns, prof, base.HermesRuns())
	}
	if r.Caps.ExecutorProcessesTotal > base.ExecutorProcessesTotal() {
		return fmt.Errorf("executor_processes_total %d exceeds %s cap %d", r.Caps.ExecutorProcessesTotal, prof, base.ExecutorProcessesTotal())
	}
	if r.Caps.BuildJobsOnHub > base.BuildJobsOnHub() {
		return fmt.Errorf("build_jobs_on_hub %d exceeds %s cap %d", r.Caps.BuildJobsOnHub, prof, base.BuildJobsOnHub())
	}
	if r.Caps.GoMemLimitBytes > base.GoMemLimitBytes() {
		return fmt.Errorf("gomemlimit_bytes %d exceeds %s cap %d", r.Caps.GoMemLimitBytes, prof, base.GoMemLimitBytes())
	}
	if r.Caps.WindowHeavyBudgetBytes > base.WindowHeavyBudgetBytes() {
		return fmt.Errorf("window_heavy_budget_bytes %d exceeds %s cap %d", r.Caps.WindowHeavyBudgetBytes, prof, base.WindowHeavyBudgetBytes())
	}
	return nil
}
