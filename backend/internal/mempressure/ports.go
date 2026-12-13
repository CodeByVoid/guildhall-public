package mempressure

import (
	"context"
	"time"
)

// Sampler reads a point-in-time memory snapshot from the host OS (or a test fake).
type Sampler interface {
	Sample(ctx context.Context) (Sample, error)
}

// Sample is one host memory reading (Dev Plan §19.5).
type Sample struct {
	At              time.Time
	Pressure        PressureLevel // OS pressure level: Normal (1), Warn (2), Critical (4)
	UsedBytes       uint64
	TotalBytes      uint64
	SwapUsedBytes   uint64 // vm.swapusage xsu_used
	SwapTotalBytes  uint64 // vm.swapusage xsu_total
	CompressedBytes uint64 // compressor_page_count * page_size
	SwapOutBytes    uint64 // cumulative swap-out bytes since boot
}

// AlertSink raises and clears memory alerts. Only internal/alerts writes alert rows (WP-182).
type AlertSink interface {
	Raise(ctx context.Context, a Alert) error
	Clear(ctx context.Context, dedupeKey string) error
}

// Canonical V6 alert kind, dedupe keys and i18n keys (Master Plan R32, 21.6, 21.12; WP-104, WP-196).
const (
	AlertKindMemoryPressure = "hub_memory_pressure"
	DedupeKeyMemoryPressure = "hub_memory_pressure"
	DedupeKeySwapWearPrefix = "hub_memory_pressure:swap_wear:"

	TurnWaitMemoryKey    = "turn.wait.memory"
	JobWaitMemoryHoldKey = "job.wait.memoryHold"
	SwapWearKey          = "hub.swapWear"
	SwapWearBannerKey    = "hub.swapWear.banner"
)

// Alert is an alert request emitted by mempressure.
type Alert struct {
	Kind      string // "hub_memory_pressure" (canonical V6 kind, R32)
	Severity  string // "info" | "warning" | "critical"
	DedupeKey string
	Detail    map[string]any
}

// AuditSink records memory-guard audit events (e.g. hub.swap_wear_warning).
type AuditSink interface {
	Record(ctx context.Context, ev AuditEvent) error
}

// AuditEvent is one audit record produced by mempressure.
type AuditEvent struct {
	Action string
	Actor  string
	Target string
	Detail map[string]any
}

// Publisher broadcasts hub.guard events on topic "hub" (R16).
type Publisher interface {
	Publish(ctx context.Context, topic, event string, payload any) error
}

// Metrics receives memory guard metrics (Dev Plan §19.5).
type Metrics interface {
	ObserveSample(s Sample, level Level)
	IncTransition(to Level)
}

// IdleExecutorStopper immediately hibernates/stops idle coding and Hermes executors without
// killing busy turns (Master Plan 5.3, 21.6). Satisfied directly by *procwatch.LifecycleManager.
type IdleExecutorStopper interface {
	StopIdleExecutors(ctx context.Context) int
}

// BuildQueueController holds or releases the next hub build job under memory pressure without
// killing an already-running build job (Master Plan 5.3, 21.6). Satisfied directly by *buildq.Queue.
type BuildQueueController interface {
	SetMemoryGuard(ctx context.Context, active bool) error
}

// TurnController updates the turn scheduler's memory guard state: Warn blocks new reporter runs
// while member turns continue; Critical pauses new turns with turn.wait.memory without killing
// running turns (Master Plan 5.3, 21.6). Satisfied directly by *turns.Scheduler.
type TurnController interface {
	SetMemoryGuard(level Level, expectedDurationSec int64)
}

// ReporterController optionally blocks or unblocks new reporter runs independently of TurnController.
type ReporterController interface {
	SetMemoryGuardBlocked(ctx context.Context, blocked bool) error
}

// StatusStripObserver receives memory guard and swap-wear status updates for P18 / HubStatus.
type StatusStripObserver interface {
	OnMemoryGuardStatus(ctx context.Context, status Status)
}

// TurnWaitObserver receives V6 turn.wait.memory metadata whenever Critical pauses new turns.
type TurnWaitObserver interface {
	OnTurnsPaused(ctx context.Context, info MemoryWaitInfo)
}
