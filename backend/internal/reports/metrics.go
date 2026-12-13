package reports

import (
	"fmt"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
)

// Canonical metric result labels for `guild_reporter_runs_total{job,result}` (Master Plan C26).
const (
	ResultSucceeded        = "succeeded"
	ResultRetriedSucceeded = "retried_succeeded"
	ResultFailed           = "failed"
	ResultBlocked          = "blocked"
	ResultMissed           = "missed"
	ResultSkipped          = "skipped"
)

// Metrics records C26 control-plane reporter observability signals:
//   - `guild_reporter_runs_total{job,result}`
//   - `guild_reporter_wait_seconds`
type Metrics interface {
	IncRun(job ReportKind, result string)
	ObserveWait(wait time.Duration)
}

// NopMetrics discards all metric observations.
type NopMetrics struct{}

func (NopMetrics) IncRun(ReportKind, string) {}
func (NopMetrics) ObserveWait(time.Duration) {}

// RegistryMetrics binds C26 reporter metrics onto a *metrics.Registry.
type RegistryMetrics struct {
	runs *metrics.CounterVec
	wait *metrics.Histogram
}

var _ Metrics = (*RegistryMetrics)(nil)

// NewRegistryMetrics registers `guild_reporter_runs_total` and `guild_reporter_wait_seconds` on reg.
func NewRegistryMetrics(reg *metrics.Registry) (*RegistryMetrics, error) {
	if reg == nil {
		return nil, nil
	}
	runs, err := reg.RegisterCounterVec(
		"guild_reporter_runs_total",
		"Total control-plane reporter runs by job kind and result.",
		"job", "result",
	)
	if err != nil {
		return nil, fmt.Errorf("reports: register guild_reporter_runs_total: %w", err)
	}
	wait, err := reg.RegisterHistogram(
		"guild_reporter_wait_seconds",
		"Time spent waiting for a reporter concurrency slot or gate in seconds.",
		[]float64{0.05, 0.25, 1, 5, 15, 30, 60, 300, 900, 3600, 7200},
	)
	if err != nil {
		return nil, fmt.Errorf("reports: register guild_reporter_wait_seconds: %w", err)
	}
	return &RegistryMetrics{runs: runs, wait: wait}, nil
}

// IncRun increments `guild_reporter_runs_total{job,result}`.
func (m *RegistryMetrics) IncRun(job ReportKind, result string) {
	if m == nil || m.runs == nil {
		return
	}
	m.runs.With(string(job), result).Inc()
}

// ObserveWait records slot/gate queue wait latency in `guild_reporter_wait_seconds`.
func (m *RegistryMetrics) ObserveWait(wait time.Duration) {
	if m == nil || m.wait == nil {
		return
	}
	secs := wait.Seconds()
	if secs < 0 {
		secs = 0
	}
	m.wait.Observe(secs)
}
