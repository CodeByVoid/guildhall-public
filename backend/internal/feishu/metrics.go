package feishu

import (
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
)

// Metrics records Feishu connector observability signals (Master Plan C25 Observability & §21.8).
type Metrics interface {
	IncCall(family APIFamily, result string)
	ObserveRateWait(family APIFamily, d time.Duration)
	SetConnUp(up bool)
	IncCardUpdateCoalesced()
	IncRedaction(layer string)
}

// RegistryMetrics registers C25 Prometheus metrics onto a *metrics.Registry.
type RegistryMetrics struct {
	callsTotal       *metrics.CounterVec
	rateWaitSeconds  *metrics.Histogram
	connUp           *metrics.Gauge
	updatesCoalesced *metrics.Counter
	redactionsTotal  *metrics.CounterVec
}

var _ Metrics = (*RegistryMetrics)(nil)

// NewRegistryMetrics registers the C25 Feishu Prometheus metrics on reg.
// Returns nil without error when reg is nil.
func NewRegistryMetrics(reg *metrics.Registry) (*RegistryMetrics, error) {
	if reg == nil {
		return nil, nil
	}
	callsTotal, err := reg.RegisterCounterVec(
		"guild_feishu_calls_total",
		"Total Feishu Open Platform API calls by API family and result.",
		"family", "result",
	)
	if err != nil {
		return nil, err
	}
	rateWaitSeconds, err := reg.RegisterHistogram(
		"guild_feishu_rate_wait_seconds",
		"Time spent waiting for the Feishu per-family token bucket in seconds.",
		[]float64{0.001, 0.005, 0.01, 0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10},
	)
	if err != nil {
		return nil, err
	}
	connUp, err := reg.RegisterGauge(
		"guild_feishu_conn_up",
		"Whether the Feishu long-connection event stream is currently connected (1=up, 0=down).",
	)
	if err != nil {
		return nil, err
	}
	updatesCoalesced, err := reg.RegisterCounter(
		"guild_feishu_card_updates_coalesced_total",
		"Total Feishu in-place card updates coalesced by the 3-second per-card throttler.",
	)
	if err != nil {
		return nil, err
	}
	redactionsTotal, err := reg.RegisterCounterVec(
		"guild_feishu_redactions_total",
		"Total outbound Feishu text/card redactions performed by the output filter, by layer.",
		"layer",
	)
	if err != nil {
		return nil, err
	}
	return &RegistryMetrics{
		callsTotal:       callsTotal,
		rateWaitSeconds:  rateWaitSeconds,
		connUp:           connUp,
		updatesCoalesced: updatesCoalesced,
		redactionsTotal:  redactionsTotal,
	}, nil
}

func (m *RegistryMetrics) IncCall(family APIFamily, result string) {
	if m == nil {
		return
	}
	m.callsTotal.With(string(family), result).Inc()
}

func (m *RegistryMetrics) ObserveRateWait(_ APIFamily, d time.Duration) {
	if m == nil {
		return
	}
	m.rateWaitSeconds.Observe(d.Seconds())
}

func (m *RegistryMetrics) SetConnUp(up bool) {
	if m == nil {
		return
	}
	if up {
		m.connUp.Set(1)
	} else {
		m.connUp.Set(0)
	}
}

func (m *RegistryMetrics) IncCardUpdateCoalesced() {
	if m == nil {
		return
	}
	m.updatesCoalesced.Inc()
}

func (m *RegistryMetrics) IncRedaction(layer string) {
	if m == nil {
		return
	}
	m.redactionsTotal.With(layer).Inc()
}

type nopMetrics struct{}

func (nopMetrics) IncCall(APIFamily, string)                {}
func (nopMetrics) ObserveRateWait(APIFamily, time.Duration) {}
func (nopMetrics) SetConnUp(bool)                           {}
func (nopMetrics) IncCardUpdateCoalesced()                  {}
func (nopMetrics) IncRedaction(string)                      {}
