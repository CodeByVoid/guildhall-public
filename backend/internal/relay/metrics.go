package relay

import (
	"fmt"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
)

// Metrics records Master Plan Part 20 C3 observability counters, histograms, and gauges.
type Metrics interface {
	IncMessage(mode, result string)
	ObserveAccept(d time.Duration)
	SetMaxQueueLength(n int)
	IncSteer(result string)
	IncStop()
	IncRedLineFlag(category string)
	AddMessagesMerged(n int)
}

type nopMetrics struct{}

func (nopMetrics) IncMessage(string, string)   {}
func (nopMetrics) ObserveAccept(time.Duration) {}
func (nopMetrics) SetMaxQueueLength(int)       {}
func (nopMetrics) IncSteer(string)             {}
func (nopMetrics) IncStop()                    {}
func (nopMetrics) IncRedLineFlag(string)       {}
func (nopMetrics) AddMessagesMerged(int)       {}

// PromMetrics registers C3 relay metrics on *metrics.Registry.
type PromMetrics struct {
	messagesTotal  *metrics.CounterVec
	acceptSeconds  *metrics.Histogram
	maxQueueLength *metrics.Gauge
	steerTotal     *metrics.CounterVec
	stopsTotal     *metrics.Counter
	redLineTotal   *metrics.CounterVec
	mergedTotal    *metrics.Counter
}

var _ Metrics = (*PromMetrics)(nil)

// RegisterMetrics registers the Master Plan C3 relay metric families on reg.
func RegisterMetrics(reg *metrics.Registry) (*PromMetrics, error) {
	if reg == nil {
		return nil, fmt.Errorf("relay: metrics registry is required")
	}
	messagesTotal, err := reg.RegisterCounterVec(
		"guildhall_messages_total",
		"Messages received by relay, by mode and outcome.",
		"mode", "result",
	)
	if err != nil {
		return nil, fmt.Errorf("relay: register guildhall_messages_total: %w", err)
	}
	acceptSeconds, err := reg.RegisterHistogram(
		"guildhall_message_accept_seconds",
		"Server-side message accept latency in seconds.",
		[]float64{0.001, 0.005, 0.01, 0.02, 0.05, 0.1, 0.15, 0.5, 1.0},
	)
	if err != nil {
		return nil, fmt.Errorf("relay: register guildhall_message_accept_seconds: %w", err)
	}
	maxQueueLength, err := reg.RegisterGauge(
		"guildhall_thread_queue_length",
		"Maximum current queued message count across all threads.",
	)
	if err != nil {
		return nil, fmt.Errorf("relay: register guildhall_thread_queue_length: %w", err)
	}
	steerTotal, err := reg.RegisterCounterVec(
		"guildhall_steer_total",
		"Steer message attempts by outcome.",
		"result",
	)
	if err != nil {
		return nil, fmt.Errorf("relay: register guildhall_steer_total: %w", err)
	}
	stopsTotal, err := reg.RegisterCounter(
		"guildhall_stops_total",
		"Total StopTurn requests accepted.",
	)
	if err != nil {
		return nil, fmt.Errorf("relay: register guildhall_stops_total: %w", err)
	}
	redLineTotal, err := reg.RegisterCounterVec(
		"guildhall_redline_flags_total",
		"Messages flagged by the red-line classifier, by category.",
		"category",
	)
	if err != nil {
		return nil, fmt.Errorf("relay: register guildhall_redline_flags_total: %w", err)
	}
	mergedTotal, err := reg.RegisterCounter(
		"guildhall_messages_merged_total",
		"Total queued messages merged into multi-message same-sender turns (R49).",
	)
	if err != nil {
		return nil, fmt.Errorf("relay: register guildhall_messages_merged_total: %w", err)
	}
	return &PromMetrics{
		messagesTotal:  messagesTotal,
		acceptSeconds:  acceptSeconds,
		maxQueueLength: maxQueueLength,
		steerTotal:     steerTotal,
		stopsTotal:     stopsTotal,
		redLineTotal:   redLineTotal,
		mergedTotal:    mergedTotal,
	}, nil
}

func (m *PromMetrics) IncMessage(mode, result string) {
	if m != nil && m.messagesTotal != nil {
		m.messagesTotal.With(mode, result).Inc()
	}
}

func (m *PromMetrics) ObserveAccept(d time.Duration) {
	if m != nil && m.acceptSeconds != nil {
		m.acceptSeconds.Observe(d.Seconds())
	}
}

func (m *PromMetrics) SetMaxQueueLength(n int) {
	if m != nil && m.maxQueueLength != nil {
		m.maxQueueLength.Set(float64(n))
	}
}

func (m *PromMetrics) IncSteer(result string) {
	if m != nil && m.steerTotal != nil {
		m.steerTotal.With(result).Inc()
	}
}

func (m *PromMetrics) IncStop() {
	if m != nil && m.stopsTotal != nil {
		m.stopsTotal.Inc()
	}
}

func (m *PromMetrics) IncRedLineFlag(category string) {
	if m != nil && m.redLineTotal != nil {
		m.redLineTotal.With(category).Inc()
	}
}

func (m *PromMetrics) AddMessagesMerged(n int) {
	if m != nil && m.mergedTotal != nil && n > 0 {
		m.mergedTotal.Add(float64(n))
	}
}
