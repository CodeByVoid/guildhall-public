package observability

import "time"

// SeriesWindow selects the chart range for P18 › Diagnostics (WP-505).
type SeriesWindow string

const (
	Window24h SeriesWindow = "24h"
	Window7d  SeriesWindow = "7d"

	// DefaultRingCapacity holds 7 days of 1-minute samples (~2 MB fixed memory budget, Part 23.5).
	DefaultRingCapacity = 7 * 24 * 60
)

// Duration returns the time span of w.
func (w SeriesWindow) Duration() time.Duration {
	if w == Window7d {
		return 7 * 24 * time.Hour
	}
	return 24 * time.Hour
}

// MemoryPressureState identifies the hub memory guard level.
type MemoryPressureState string

const (
	PressureNormal   MemoryPressureState = "normal"
	PressureWarn     MemoryPressureState = "warn"
	PressureCritical MemoryPressureState = "critical"
)

// NumericLevel maps pressure state to a chartable integer (0 normal, 1 warn, 2 critical).
func (p MemoryPressureState) NumericLevel() int {
	switch p {
	case PressureCritical:
		return 2
	case PressureWarn:
		return 1
	default:
		return 0
	}
}

// NodeSnapshot captures a build node's current state and offline duration.
type NodeSnapshot struct {
	NodeID     string        `json:"node_id"`
	Name       string        `json:"name"`
	State      string        `json:"state"` // "online" | "offline" | "draining" | "disabled"
	OfflineFor time.Duration `json:"offline_for"`
}

// Sample is one 1-minute hub observability snapshot stored in the ring buffer and emitted to Prometheus.
type Sample struct {
	TimestampMs           int64               `json:"timestamp_ms"`
	QueueWaitP50Ms        int64               `json:"queue_wait_p50_ms"`
	QueueWaitP95Ms        int64               `json:"queue_wait_p95_ms"`
	MemoryPressure        MemoryPressureState `json:"memory_pressure"`
	SwapUsedBytes         int64               `json:"swap_used_bytes"`
	SwapWritesDailyBytes  int64               `json:"swap_writes_daily_bytes"`
	CompressedMemoryBytes int64               `json:"compressed_memory_bytes"`
	TurnLatencyP50Ms      int64               `json:"turn_latency_p50_ms"`
	TurnLatencyP95Ms      int64               `json:"turn_latency_p95_ms"`
	FanoutLatencyMs       int64               `json:"fanout_latency_ms"`
	DiskUsedPercent       float64             `json:"disk_used_percent"`
	DiskByFolderBytes     map[string]int64    `json:"disk_by_folder_bytes,omitempty"`
	NodeStates            []NodeSnapshot      `json:"node_states,omitempty"`
	WatchdogRestarts10m   int                 `json:"watchdog_restarts_10m"`
}

// SeriesSummary aggregates chart peaks and spike counts over a queried SeriesWindow.
type SeriesSummary struct {
	SampleCount         int                 `json:"sample_count"`
	PeakMemoryPressure  MemoryPressureState `json:"peak_memory_pressure"`
	CriticalSpikeCount  int                 `json:"critical_spike_count"`
	MaxQueueWaitP95Ms   int64               `json:"max_queue_wait_p95_ms"`
	MaxSwapUsedBytes    int64               `json:"max_swap_used_bytes"`
	MaxCompressedBytes  int64               `json:"max_compressed_bytes"`
	MaxTurnLatencyP95Ms int64               `json:"max_turn_latency_p95_ms"`
	MaxFanoutLatencyMs  int64               `json:"max_fanout_latency_ms"`
	MaxDiskUsedPercent  float64             `json:"max_disk_used_percent"`
	Latest              *Sample             `json:"latest,omitempty"`
}

// SeriesResult is returned by QuerySeries for P18 › Diagnostics 24h/7d charts.
type SeriesResult struct {
	Window  SeriesWindow  `json:"window"`
	FromMs  int64         `json:"from_ms"`
	ToMs    int64         `json:"to_ms"`
	Samples []Sample      `json:"samples"`
	Summary SeriesSummary `json:"summary"`
}

// RuleConfig tunes alert rule thresholds (WP-505 & Master Plan Part 23.5).
type RuleConfig struct {
	DiskWarnPercent           float64       // default 80.0
	DiskCriticalPercent       float64       // default 85.0
	NodeOfflineAfter          time.Duration // default 10m
	QueueWaitP95Threshold     time.Duration // default 15m
	MemWarnSustainedFor       time.Duration // default 30m
	SwapWritesDailyBytesLimit int64         // default 20 GiB (lean)
	WatchdogRestartsLimit10m  int           // default 3
}

func (c RuleConfig) withDefaults() RuleConfig {
	if c.DiskWarnPercent <= 0 {
		c.DiskWarnPercent = 80.0
	}
	if c.DiskCriticalPercent <= 0 {
		c.DiskCriticalPercent = 85.0
	}
	if c.NodeOfflineAfter <= 0 {
		c.NodeOfflineAfter = 10 * time.Minute
	}
	if c.QueueWaitP95Threshold <= 0 {
		c.QueueWaitP95Threshold = 15 * time.Minute
	}
	if c.MemWarnSustainedFor <= 0 {
		c.MemWarnSustainedFor = 30 * time.Minute
	}
	if c.SwapWritesDailyBytesLimit <= 0 {
		c.SwapWritesDailyBytesLimit = 20 << 30 // 20 GiB
	}
	if c.WatchdogRestartsLimit10m <= 0 {
		c.WatchdogRestartsLimit10m = 3
	}
	return c
}

// EvalOutcome reports alert dedupe keys raised or cleared while evaluating a Sample.
type EvalOutcome struct {
	RaisedAlertIDs []string `json:"raised_alert_ids,omitempty"`
	RaisedKeys     []string `json:"raised_keys,omitempty"`
	ClearedKeys    []string `json:"cleared_keys,omitempty"`
}
