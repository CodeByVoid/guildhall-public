package mcp

import (
	"fmt"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
)

// Metrics records Master Plan Part 20 C6 observability counters, gauges, and histograms.
type Metrics interface {
	IncCall(tool, result string)
	ObserveCallDuration(tool string, d time.Duration)
	SetTokensLive(n int)
	IncDenied(tool, rule string)
	IncKillSwitchRefusal()
}

type nopMetrics struct{}

func (nopMetrics) IncCall(string, string)                    {}
func (nopMetrics) ObserveCallDuration(string, time.Duration) {}
func (nopMetrics) SetTokensLive(int)                         {}
func (nopMetrics) IncDenied(string, string)                  {}
func (nopMetrics) IncKillSwitchRefusal()                     {}

// PromMetrics registers all Master Plan C6 MCP metric families on *metrics.Registry.
type PromMetrics struct {
	callsTotal       *metrics.CounterVec
	callSeconds      *metrics.Histogram
	tokensLive       *metrics.Gauge
	deniedTotal      *metrics.CounterVec
	killSwitchRefuse *metrics.Counter
}

var _ Metrics = (*PromMetrics)(nil)

// RegisterMetrics registers the Master Plan Part 20 C6 MCP metrics on reg.
func RegisterMetrics(reg *metrics.Registry) (*PromMetrics, error) {
	if reg == nil {
		return nil, fmt.Errorf("mcp: metrics registry is required")
	}
	callsTotal, err := reg.RegisterCounterVec(
		"guildhall_mcp_calls_total",
		"Total Guild Hall MCP tool calls by tool name and result (ok, denied, error).",
		"tool", "result",
	)
	if err != nil {
		return nil, fmt.Errorf("mcp: register guildhall_mcp_calls_total: %w", err)
	}
	callSeconds, err := reg.RegisterHistogram(
		"guildhall_mcp_call_seconds",
		"Guild Hall MCP tool call execution duration in seconds.",
		[]float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 15, 30},
	)
	if err != nil {
		return nil, fmt.Errorf("mcp: register guildhall_mcp_call_seconds: %w", err)
	}
	tokensLive, err := reg.RegisterGauge(
		"guildhall_mcp_tokens_live",
		"Currently active per-turn MCP bearer tokens.",
	)
	if err != nil {
		return nil, fmt.Errorf("mcp: register guildhall_mcp_tokens_live: %w", err)
	}
	deniedTotal, err := reg.RegisterCounterVec(
		"guildhall_mcp_denied_total",
		"Total Guild Hall MCP tool calls denied by tool name and rule.",
		"tool", "rule",
	)
	if err != nil {
		return nil, fmt.Errorf("mcp: register guildhall_mcp_denied_total: %w", err)
	}
	killSwitchRefuse, err := reg.RegisterCounter(
		"guildhall_mcp_kill_switch_refusals_total",
		"Total MCP requests or build submissions refused because the kill switch is active.",
	)
	if err != nil {
		return nil, fmt.Errorf("mcp: register guildhall_mcp_kill_switch_refusals_total: %w", err)
	}
	return &PromMetrics{
		callsTotal:       callsTotal,
		callSeconds:      callSeconds,
		tokensLive:       tokensLive,
		deniedTotal:      deniedTotal,
		killSwitchRefuse: killSwitchRefuse,
	}, nil
}

func (m *PromMetrics) IncCall(tool, result string) {
	if m != nil && m.callsTotal != nil {
		m.callsTotal.With(tool, result).Inc()
	}
}

func (m *PromMetrics) ObserveCallDuration(_ string, d time.Duration) {
	if m != nil && m.callSeconds != nil {
		m.callSeconds.Observe(d.Seconds())
	}
}

func (m *PromMetrics) SetTokensLive(n int) {
	if m != nil && m.tokensLive != nil {
		m.tokensLive.Set(float64(n))
	}
}

func (m *PromMetrics) IncDenied(tool, rule string) {
	if m != nil && m.deniedTotal != nil {
		if rule == "" {
			rule = "denied"
		}
		m.deniedTotal.With(tool, rule).Inc()
	}
}

func (m *PromMetrics) IncKillSwitchRefusal() {
	if m != nil && m.killSwitchRefuse != nil {
		m.killSwitchRefuse.Inc()
	}
}
