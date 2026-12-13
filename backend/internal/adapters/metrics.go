package adapters

import (
	"fmt"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
)

// MetricsRecorder observes backend process and event metrics (Master Plan Part 20 C5 Observability).
type MetricsRecorder interface {
	SetProcesses(kind string, count int)
	IncStart(kind, result string)
	ObserveStartDuration(d time.Duration)
	IncEvent(kind string, mapped bool)
	IncHibernation(kind, reason string)
}

// NopMetrics is a no-op MetricsRecorder used when no Registry is wired.
type NopMetrics struct{}

func (NopMetrics) SetProcesses(string, int)           {}
func (NopMetrics) IncStart(string, string)            {}
func (NopMetrics) ObserveStartDuration(time.Duration) {}
func (NopMetrics) IncEvent(string, bool)              {}
func (NopMetrics) IncHibernation(string, string)      {}

type prometheusMetrics struct {
	processes    *metrics.GaugeVec
	starts       *metrics.CounterVec
	startSeconds *metrics.Histogram
	events       *metrics.CounterVec
	hibernations *metrics.CounterVec
}

// RegisterMetrics registers Master Plan C5 adapter metrics on reg and returns a MetricsRecorder.
func RegisterMetrics(reg *metrics.Registry) (MetricsRecorder, error) {
	if reg == nil {
		return NopMetrics{}, nil
	}
	processes, err := reg.RegisterGaugeVec(
		"guildhall_backend_processes",
		"Current number of live backend processes by kind.",
		"kind",
	)
	if err != nil {
		return nil, fmt.Errorf("adapters: register processes metric: %w", err)
	}
	starts, err := reg.RegisterCounterVec(
		"guildhall_backend_starts_total",
		"Total backend process start attempts by kind and result.",
		"kind", "result",
	)
	if err != nil {
		return nil, fmt.Errorf("adapters: register starts metric: %w", err)
	}
	startSeconds, err := reg.RegisterHistogram(
		"guildhall_backend_start_seconds",
		"Backend process startup duration until healthy in seconds.",
		[]float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 20, 30},
	)
	if err != nil {
		return nil, fmt.Errorf("adapters: register start_seconds metric: %w", err)
	}
	events, err := reg.RegisterCounterVec(
		"guildhall_backend_events_total",
		"Total backend events processed by kind and mapped status.",
		"kind", "mapped",
	)
	if err != nil {
		return nil, fmt.Errorf("adapters: register events metric: %w", err)
	}
	hibernations, err := reg.RegisterCounterVec(
		"guildhall_backend_hibernations_total",
		"Total backend process stops/hibernations by kind and reason.",
		"kind", "reason",
	)
	if err != nil {
		return nil, fmt.Errorf("adapters: register hibernations metric: %w", err)
	}
	return &prometheusMetrics{
		processes:    processes,
		starts:       starts,
		startSeconds: startSeconds,
		events:       events,
		hibernations: hibernations,
	}, nil
}

func (m *prometheusMetrics) SetProcesses(kind string, count int) {
	m.processes.With(kind).Set(float64(count))
}

func (m *prometheusMetrics) IncStart(kind, result string) {
	m.starts.With(kind, result).Inc()
}

func (m *prometheusMetrics) ObserveStartDuration(d time.Duration) {
	m.startSeconds.Observe(d.Seconds())
}

func (m *prometheusMetrics) IncEvent(kind string, mapped bool) {
	mappedStr := "false"
	if mapped {
		mappedStr = "true"
	}
	m.events.With(kind, mappedStr).Inc()
}

func (m *prometheusMetrics) IncHibernation(kind, reason string) {
	m.hibernations.With(kind, reason).Inc()
}
