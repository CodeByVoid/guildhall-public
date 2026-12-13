// Package limitstest holds the caps table test fixture (WP-014 outputs): every cap of Master Plan
// Part 21 with the Part 20.0 rules applied (ADR 0030). Tests of limits, profile and every capped
// module compare against it.
package limitstest

import (
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/limits"
)

// The fixture: every cap of Master Plan Part 21 with the Part 20.0
// rules applied (ADR 0030). It is written by hand from the spec, independently of limits.yaml, so a
// wrong value in limits.yaml fails the test instead of being copied into the expectation.

const (
	tKiB = uint64(1) << 10
	tMiB = tKiB << 10
	tGiB = tMiB << 10
)

var wantProfile = map[limits.Name]map[string]any{
	limits.Lean: {
		"DisplayName": "8 GB baseline", "DisplayKey": "hub.profile.chip.lean",
		"TurnsPerThread": 1, "HermesRuns": 6, "HermesProcesses": 2,
		"ClaudeProcesses": 1, "CodexProcesses": 1, "ACPProcesses": 1,
		"AcpAllowed": true, "CodexACPShareSlot": true,
		"ExecutorProcessesTotal": 2, "AgentTurnsTotal": 6, "ReporterRuns": 1, "LightChecks": 1,
		"ClaudeIdleStop": 2 * time.Minute, "ACPIdleStop": 2 * time.Minute,
		"CodexIdleStop": 2 * time.Minute, "HermesIdleStop": 5 * time.Minute,
		"BuildJobsOnHub": 1, "BuildSlotBytes": 2867 * tMiB, "BuildOverBudgetWarnBytes": 3277 * tMiB,
		"GradleXmxBytes": 1536 * tMiB, "GradleWorkersMax": 2, "KotlinInProcess": true,
		"GradleDaemonKept": false, "XcodebuildJobs": 4,
		"SimulatorsOnHub": 0, "SimulatorsInWindow": 1, "EmulatorOnHub": false,
		"WindowsVMOnHub": false, "WindowsVMRAMBytes": uint64(0), "WallOnHub": false,
		"RouteHeavyOffHub": true, "WindowHeavyBudgetBytes": 4608 * tMiB,
		"HermesProcessesInWindow": 1, "HeavyNodeRequiredAboveBytes": 4608 * tMiB,
		"GoMemLimitBytes": 140 * tMiB, "SQLiteCacheBytes": 48 * tMiB, "SQLiteMmapBytes": 64 * tMiB,
		"SQLiteReaders": 4, "StreamSendBufferBytes": 512 * tKiB, "StreamRingPerTopic": 500,
		"GuardWarnSwapBytes": 1536 * tMiB, "GuardWarnCompressedBytes": 2 * tGiB,
		"GuardCritSwapBytes": 3 * tGiB, "SwapWearDailyBytes": 20 * tGiB,
	},
	limits.Standard: {
		"DisplayName": "16 GB", "DisplayKey": "hub.profile.chip.standard",
		"TurnsPerThread": 1, "HermesRuns": 8, "HermesProcesses": 4,
		"ClaudeProcesses": 4, "CodexProcesses": 2, "ACPProcesses": 2,
		"AcpAllowed": true, "CodexACPShareSlot": false,
		"ExecutorProcessesTotal": 6, "AgentTurnsTotal": 10, "ReporterRuns": 2, "LightChecks": 2,
		"ClaudeIdleStop": 5 * time.Minute, "ACPIdleStop": 5 * time.Minute,
		"CodexIdleStop": 10 * time.Minute, "HermesIdleStop": 15 * time.Minute,
		"BuildJobsOnHub": 1, "BuildSlotBytes": 6656 * tMiB, "BuildOverBudgetWarnBytes": uint64(0),
		"GradleXmxBytes": 3072 * tMiB, "GradleWorkersMax": 0, "KotlinInProcess": false,
		"GradleDaemonKept": false, "XcodebuildJobs": 0,
		"SimulatorsOnHub": 1, "SimulatorsInWindow": 0, "EmulatorOnHub": true,
		"WindowsVMOnHub": true, "WindowsVMRAMBytes": 4 * tGiB, "WallOnHub": true,
		"RouteHeavyOffHub": false, "WindowHeavyBudgetBytes": uint64(0),
		"HermesProcessesInWindow": 0, "HeavyNodeRequiredAboveBytes": uint64(0),
		"GoMemLimitBytes": 190 * tMiB, "SQLiteCacheBytes": 192 * tMiB, "SQLiteMmapBytes": 256 * tMiB,
		"SQLiteReaders": 8, "StreamSendBufferBytes": 1 * tMiB, "StreamRingPerTopic": 2000,
		"GuardWarnSwapBytes": 3 * tGiB, "GuardWarnCompressedBytes": 4 * tGiB,
		"GuardCritSwapBytes": 6 * tGiB, "SwapWearDailyBytes": 40 * tGiB,
	},
	limits.Plus: {
		"DisplayName": "24 GB+", "DisplayKey": "hub.profile.chip.plus",
		"TurnsPerThread": 1, "HermesRuns": 12, "HermesProcesses": 6,
		"ClaudeProcesses": 6, "CodexProcesses": 3, "ACPProcesses": 3,
		"AcpAllowed": true, "CodexACPShareSlot": false,
		"ExecutorProcessesTotal": 8, "AgentTurnsTotal": 14, "ReporterRuns": 3, "LightChecks": 3,
		"ClaudeIdleStop": 10 * time.Minute, "ACPIdleStop": 10 * time.Minute,
		"CodexIdleStop": 15 * time.Minute, "HermesIdleStop": 15 * time.Minute,
		"BuildJobsOnHub": 1, "BuildSlotBytes": 9 * tGiB, "BuildOverBudgetWarnBytes": uint64(0),
		"GradleXmxBytes": 4 * tGiB, "GradleWorkersMax": 0, "KotlinInProcess": false,
		"GradleDaemonKept": false, "XcodebuildJobs": 0,
		"SimulatorsOnHub": 1, "SimulatorsInWindow": 0, "EmulatorOnHub": true,
		"WindowsVMOnHub": true, "WindowsVMRAMBytes": 6 * tGiB, "WallOnHub": true,
		"RouteHeavyOffHub": false, "WindowHeavyBudgetBytes": uint64(0),
		"HermesProcessesInWindow": 0, "HeavyNodeRequiredAboveBytes": uint64(0),
		"GoMemLimitBytes": 280 * tMiB, "SQLiteCacheBytes": 256 * tMiB, "SQLiteMmapBytes": 256 * tMiB,
		"SQLiteReaders": 8, "StreamSendBufferBytes": 1 * tMiB, "StreamRingPerTopic": 4000,
		"GuardWarnSwapBytes": 4 * tGiB, "GuardWarnCompressedBytes": 6 * tGiB,
		"GuardCritSwapBytes": 8 * tGiB, "SwapWearDailyBytes": 40 * tGiB,
	},
}

var wantDisk = map[limits.DiskClass]map[string]any{
	limits.DiskSmall: {
		"JobLogDays": 14, "NonReleaseArtifactDays": 3, "DerivedDataIdleDays": 2,
		"GradleCacheCapBytes": 8 * tGiB, "WorktreesActiveCap": 12,
		"ReleaseArchiveOffsiteAfterDays": 30, "OffsiteBackupRequired": true,
		"WindowsVMAllowedOnDisk": false,
	},
	limits.DiskNormal: {
		"JobLogDays": 30, "NonReleaseArtifactDays": 7, "DerivedDataIdleDays": 5,
		"GradleCacheCapBytes": 15 * tGiB, "WorktreesActiveCap": 0,
		"ReleaseArchiveOffsiteAfterDays": 0, "OffsiteBackupRequired": false,
		"WindowsVMAllowedOnDisk": true,
	},
}

// Want returns the expected value of every cap for a profile and disk class, including the
// cross-table rule that a disk-small volume never hosts the Windows VM (Master Plan 21.2).
func Want(p limits.Name, d limits.DiskClass) map[string]any {
	out := map[string]any{}
	for k, v := range wantProfile[p] {
		out[k] = v
	}
	for k, v := range wantDisk[d] {
		out[k] = v
	}
	if d == limits.DiskSmall {
		out["WindowsVMOnHub"] = false
		out["WindowsVMRAMBytes"] = uint64(0)
	}
	return out
}
