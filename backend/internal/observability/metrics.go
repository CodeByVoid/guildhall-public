package observability

import (
	"fmt"

	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
)

// PromMetrics holds the WP-505 Prometheus metric families registered on *metrics.Registry.
type PromMetrics struct {
	QueueWaitP50Sec      *metrics.Gauge
	QueueWaitP95Sec      *metrics.Gauge
	MemoryPressureLevel  *metrics.Gauge
	SwapUsedBytes        *metrics.Gauge
	SwapWritesDailyBytes *metrics.Gauge
	CompressedMemBytes   *metrics.Gauge
	TurnLatencyP50Sec    *metrics.Gauge
	TurnLatencyP95Sec    *metrics.Gauge
	TurnLatencyHist      *metrics.Histogram
	FanoutLatencyMs      *metrics.Gauge
	DiskUsedPercent      *metrics.Gauge
	NodeState            *metrics.GaugeVec
}

// RegisterPromMetrics registers all WP-505 hub observability metrics on reg.
func RegisterPromMetrics(reg *metrics.Registry) (*PromMetrics, error) {
	if reg == nil {
		return nil, nil
	}
	pm := &PromMetrics{}
	var err error
	if pm.QueueWaitP50Sec, err = reg.RegisterGauge("guildhall_obs_queue_wait_p50_seconds", "Build queue wait latency p50 in seconds"); err != nil {
		return nil, fmt.Errorf("observability: register queue_wait_p50: %w", err)
	}
	if pm.QueueWaitP95Sec, err = reg.RegisterGauge("guildhall_obs_queue_wait_p95_seconds", "Build queue wait latency p95 in seconds"); err != nil {
		return nil, fmt.Errorf("observability: register queue_wait_p95: %w", err)
	}
	if pm.MemoryPressureLevel, err = reg.RegisterGauge("guildhall_obs_memory_pressure_level", "Hub memory pressure level (0=normal, 1=warn, 2=critical)"); err != nil {
		return nil, fmt.Errorf("observability: register memory_pressure_level: %w", err)
	}
	if pm.SwapUsedBytes, err = reg.RegisterGauge("guildhall_obs_swap_used_bytes", "Hub swap currently in use in bytes"); err != nil {
		return nil, fmt.Errorf("observability: register swap_used_bytes: %w", err)
	}
	if pm.SwapWritesDailyBytes, err = reg.RegisterGauge("guildhall_obs_swap_writes_daily_bytes", "Hub swap writes accumulated today in bytes"); err != nil {
		return nil, fmt.Errorf("observability: register swap_writes_daily_bytes: %w", err)
	}
	if pm.CompressedMemBytes, err = reg.RegisterGauge("guildhall_obs_compressed_memory_bytes", "Hub compressed memory footprint in bytes"); err != nil {
		return nil, fmt.Errorf("observability: register compressed_memory_bytes: %w", err)
	}
	if pm.TurnLatencyP50Sec, err = reg.RegisterGauge("guildhall_obs_turn_latency_p50_seconds", "Interactive turn start latency p50 in seconds"); err != nil {
		return nil, fmt.Errorf("observability: register turn_latency_p50: %w", err)
	}
	if pm.TurnLatencyP95Sec, err = reg.RegisterGauge("guildhall_obs_turn_latency_p95_seconds", "Interactive turn start latency p95 in seconds"); err != nil {
		return nil, fmt.Errorf("observability: register turn_latency_p95: %w", err)
	}
	if pm.TurnLatencyHist, err = reg.RegisterHistogram("guildhall_obs_turn_latency_seconds", "Interactive turn start latency histogram in seconds", []float64{0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30}); err != nil {
		return nil, fmt.Errorf("observability: register turn_latency_hist: %w", err)
	}
	if pm.FanoutLatencyMs, err = reg.RegisterGauge("guildhall_obs_fanout_latency_ms", "Stream event fan-out latency in milliseconds"); err != nil {
		return nil, fmt.Errorf("observability: register fanout_latency_ms: %w", err)
	}
	if pm.DiskUsedPercent, err = reg.RegisterGauge("guildhall_obs_disk_used_percent", "Hub data volume disk usage percentage"); err != nil {
		return nil, fmt.Errorf("observability: register disk_used_percent: %w", err)
	}
	if pm.NodeState, err = reg.RegisterGaugeVec("guildhall_obs_node_state", "Build node state indicator (1=active in state)", "node", "state"); err != nil {
		return nil, fmt.Errorf("observability: register node_state: %w", err)
	}
	return pm, nil
}

// RecordSample publishes a Sample's gauges and histogram observations to Prometheus.
func (pm *PromMetrics) RecordSample(s Sample) {
	if pm == nil {
		return
	}
	pm.QueueWaitP50Sec.Set(float64(s.QueueWaitP50Ms) / 1000.0)
	pm.QueueWaitP95Sec.Set(float64(s.QueueWaitP95Ms) / 1000.0)
	pm.MemoryPressureLevel.Set(float64(s.MemoryPressure.NumericLevel()))
	pm.SwapUsedBytes.Set(float64(s.SwapUsedBytes))
	pm.SwapWritesDailyBytes.Set(float64(s.SwapWritesDailyBytes))
	pm.CompressedMemBytes.Set(float64(s.CompressedMemoryBytes))
	pm.TurnLatencyP50Sec.Set(float64(s.TurnLatencyP50Ms) / 1000.0)
	pm.TurnLatencyP95Sec.Set(float64(s.TurnLatencyP95Ms) / 1000.0)
	if s.TurnLatencyP95Ms > 0 {
		pm.TurnLatencyHist.Observe(float64(s.TurnLatencyP95Ms) / 1000.0)
	}
	pm.FanoutLatencyMs.Set(float64(s.FanoutLatencyMs))
	pm.DiskUsedPercent.Set(s.DiskUsedPercent)

	knownStates := []string{"online", "offline", "draining", "disabled"}
	for _, n := range s.NodeStates {
		for _, st := range knownStates {
			val := 0.0
			if n.State == st {
				val = 1.0
			}
			pm.NodeState.With(n.NodeID, st).Set(val)
		}
	}
}
