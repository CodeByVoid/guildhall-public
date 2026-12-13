package larkcli

import (
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
)

// Metrics observes lark-cli execution latency and outcomes (Master Plan Part 20 C25 Observability:
// `guild_larkcli_seconds{cmd}`).
type Metrics interface {
	ObserveCommand(cmd string, mode IdentityMode, result string, d time.Duration)
}

// RegistryMetrics registers C25 lark-cli Prometheus metrics on a *metrics.Registry.
type RegistryMetrics struct {
	durationSeconds *metrics.Histogram
	callsTotal      *metrics.CounterVec
}

var _ Metrics = (*RegistryMetrics)(nil)

// NewRegistryMetrics registers `guild_larkcli_seconds` and `guild_larkcli_calls_total` on reg.
// Returns nil without error when reg is nil.
func NewRegistryMetrics(reg *metrics.Registry) (*RegistryMetrics, error) {
	if reg == nil {
		return nil, nil
	}
	dur, err := reg.RegisterHistogram(
		"guild_larkcli_seconds",
		"Duration of lark-cli sync subprocess executions in seconds.",
		[]float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60},
	)
	if err != nil {
		return nil, err
	}
	calls, err := reg.RegisterCounterVec(
		"guild_larkcli_calls_total",
		"Total lark-cli sync invocations by command, identity mode, and result.",
		"cmd", "mode", "result",
	)
	if err != nil {
		return nil, err
	}
	return &RegistryMetrics{
		durationSeconds: dur,
		callsTotal:      calls,
	}, nil
}

// ObserveCommand records one completed lark-cli invocation.
func (m *RegistryMetrics) ObserveCommand(cmd string, mode IdentityMode, result string, d time.Duration) {
	if m == nil {
		return
	}
	m.durationSeconds.Observe(d.Seconds())
	m.callsTotal.With(cmd, string(mode), result).Inc()
}

type nopMetrics struct{}

func (nopMetrics) ObserveCommand(string, IdentityMode, string, time.Duration) {}
