package procwatch

import (
	"fmt"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
)

// Metrics records procwatch and executor lifecycle Prometheus metrics
// (Master Plan C14 Observability & Dev Plan §19.4).
type Metrics interface {
	IncKill(tool string)
	ObserveScanDuration(d time.Duration)
	IncOverBudget(backend string)
	IncTurnStopped()
}

// NopMetrics is a no-op Metrics recorder used when no Registry is wired.
type NopMetrics struct{}

func (NopMetrics) IncKill(string)                    {}
func (NopMetrics) ObserveScanDuration(time.Duration) {}
func (NopMetrics) IncOverBudget(string)              {}
func (NopMetrics) IncTurnStopped()                   {}

type prometheusMetrics struct {
	kills       *metrics.CounterVec
	scanSeconds *metrics.Histogram
	overBudget  *metrics.CounterVec
	turnStopped *metrics.Counter
}

// NewRegistryMetrics registers Master Plan C14 and Dev Plan §19.4 procwatch metrics on reg.
func NewRegistryMetrics(reg *metrics.Registry) (Metrics, error) {
	if reg == nil {
		return NopMetrics{}, nil
	}
	kills, err := reg.RegisterCounterVec(
		"guild_procwatch_kills_total",
		"Total heavy build tool processes killed outside guild-buildd by tool name.",
		"tool",
	)
	if err != nil {
		return nil, fmt.Errorf("procwatch: register kills metric: %w", err)
	}
	scanSeconds, err := reg.RegisterHistogram(
		"guild_procwatch_scan_seconds",
		"Duration of each procwatch process-tree scan in seconds.",
		[]float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5},
	)
	if err != nil {
		return nil, fmt.Errorf("procwatch: register scan_seconds metric: %w", err)
	}
	overBudget, err := reg.RegisterCounterVec(
		"guild_executor_over_budget_total",
		"Total times an executor exceeded its soft resident memory budget (Dev Plan §19.4).",
		"backend",
	)
	if err != nil {
		return nil, fmt.Errorf("procwatch: register over_budget metric: %w", err)
	}
	turnStopped, err := reg.RegisterCounter(
		"guild_procwatch_turns_stopped_total",
		"Total turns stopped after repeated procwatch build-queue bypass kills.",
	)
	if err != nil {
		return nil, fmt.Errorf("procwatch: register turns_stopped metric: %w", err)
	}
	return &prometheusMetrics{
		kills:       kills,
		scanSeconds: scanSeconds,
		overBudget:  overBudget,
		turnStopped: turnStopped,
	}, nil
}

func (m *prometheusMetrics) IncKill(tool string) {
	if tool == "" {
		tool = "unknown"
	}
	m.kills.With(tool).Inc()
}

func (m *prometheusMetrics) ObserveScanDuration(d time.Duration) {
	m.scanSeconds.Observe(d.Seconds())
}

func (m *prometheusMetrics) IncOverBudget(backend string) {
	if backend == "" {
		backend = "unknown"
	}
	m.overBudget.With(backend).Inc()
}

func (m *prometheusMetrics) IncTurnStopped() {
	m.turnStopped.Inc()
}
