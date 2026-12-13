package turns

import (
	"fmt"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
)

// Metrics records Master Plan Part 20 C4 observability gauges, counters, and histograms.
type Metrics interface {
	SetTurnsRunning(backend string, n int)
	SetTurnsWaiting(reason string, n int)
	ObserveTurnWait(reason string, d time.Duration)
	ObserveTurnDuration(backend, endState string, d time.Duration)
	SetSlotPoolUsed(pool string, n int)
	SetSlotPoolCapacity(pool string, n int)
	SetWindowActive(active bool)
	ObserveWaitETAError(reason string, diffSeconds float64)
}

type nopMetrics struct{}

func (nopMetrics) SetTurnsRunning(string, int)                       {}
func (nopMetrics) SetTurnsWaiting(string, int)                       {}
func (nopMetrics) ObserveTurnWait(string, time.Duration)             {}
func (nopMetrics) ObserveTurnDuration(string, string, time.Duration) {}
func (nopMetrics) SetSlotPoolUsed(string, int)                       {}
func (nopMetrics) SetSlotPoolCapacity(string, int)                   {}
func (nopMetrics) SetWindowActive(bool)                              {}
func (nopMetrics) ObserveWaitETAError(string, float64)               {}

// PromMetrics registers C4 turn scheduler metric families on *metrics.Registry.
type PromMetrics struct {
	turnsRunning    *metrics.GaugeVec
	turnsWaiting    *metrics.GaugeVec
	turnsEnded      *metrics.CounterVec
	turnWaitSec     *metrics.Histogram
	turnDurationSec *metrics.Histogram
	poolUsed        *metrics.GaugeVec
	poolCapacity    *metrics.GaugeVec
	windowActive    *metrics.Gauge
	waitETAErrorSec *metrics.Histogram
}

var _ Metrics = (*PromMetrics)(nil)

// RegisterMetrics registers all Master Plan C4 turn metrics on reg.
func RegisterMetrics(reg *metrics.Registry) (*PromMetrics, error) {
	if reg == nil {
		return nil, fmt.Errorf("turns: metrics registry is required")
	}
	turnsRunning, err := reg.RegisterGaugeVec(
		"guildhall_turns_running",
		"Currently running agent turns by backend.",
		"backend",
	)
	if err != nil {
		return nil, fmt.Errorf("turns: register guildhall_turns_running: %w", err)
	}
	turnsWaiting, err := reg.RegisterGaugeVec(
		"guildhall_turns_waiting",
		"Currently waiting turns by waiting reason (never includes budget).",
		"reason",
	)
	if err != nil {
		return nil, fmt.Errorf("turns: register guildhall_turns_waiting: %w", err)
	}
	turnsEnded, err := reg.RegisterCounterVec(
		"guildhall_turns_ended_total",
		"Completed/failed/stopped turns by backend and terminal state.",
		"backend", "end",
	)
	if err != nil {
		return nil, fmt.Errorf("turns: register guildhall_turns_ended_total: %w", err)
	}
	turnWaitSec, err := reg.RegisterHistogram(
		"guildhall_turn_wait_seconds",
		"Time spent waiting before turn admission in seconds.",
		[]float64{0.1, 0.5, 1, 5, 15, 30, 60, 180, 600, 1800},
	)
	if err != nil {
		return nil, fmt.Errorf("turns: register guildhall_turn_wait_seconds: %w", err)
	}
	turnDurationSec, err := reg.RegisterHistogram(
		"guildhall_turn_duration_seconds",
		"Running turn duration in seconds.",
		[]float64{0.5, 2, 5, 15, 30, 60, 180, 600, 1800, 3600},
	)
	if err != nil {
		return nil, fmt.Errorf("turns: register guildhall_turn_duration_seconds: %w", err)
	}
	poolUsed, err := reg.RegisterGaugeVec(
		"guildhall_slot_pool_used",
		"Currently occupied slots per turn scheduler pool.",
		"pool",
	)
	if err != nil {
		return nil, fmt.Errorf("turns: register guildhall_slot_pool_used: %w", err)
	}
	poolCapacity, err := reg.RegisterGaugeVec(
		"guildhall_slot_pool_capacity",
		"Configured profile capacity per turn scheduler pool.",
		"pool",
	)
	if err != nil {
		return nil, fmt.Errorf("turns: register guildhall_slot_pool_capacity: %w", err)
	}
	windowActive, err := reg.RegisterGauge(
		"guildhall_window_active",
		"1 when coding turns are paused for an active exclusive window, else 0.",
	)
	if err != nil {
		return nil, fmt.Errorf("turns: register guildhall_window_active: %w", err)
	}
	waitETAErrorSec, err := reg.RegisterHistogram(
		"guildhall_turn_wait_eta_error_seconds",
		"Signed error (actual start minus shown ETA) in seconds.",
		[]float64{-600, -120, -30, -5, 0, 5, 30, 120, 600},
	)
	if err != nil {
		return nil, fmt.Errorf("turns: register guildhall_turn_wait_eta_error_seconds: %w", err)
	}
	return &PromMetrics{
		turnsRunning:    turnsRunning,
		turnsWaiting:    turnsWaiting,
		turnsEnded:      turnsEnded,
		turnWaitSec:     turnWaitSec,
		turnDurationSec: turnDurationSec,
		poolUsed:        poolUsed,
		poolCapacity:    poolCapacity,
		windowActive:    windowActive,
		waitETAErrorSec: waitETAErrorSec,
	}, nil
}

func (m *PromMetrics) SetTurnsRunning(backend string, n int) {
	if m != nil && m.turnsRunning != nil {
		m.turnsRunning.With(backend).Set(float64(n))
	}
}

func (m *PromMetrics) SetTurnsWaiting(reason string, n int) {
	if m != nil && m.turnsWaiting != nil {
		m.turnsWaiting.With(reason).Set(float64(n))
	}
}

func (m *PromMetrics) ObserveTurnWait(_ string, d time.Duration) {
	if m != nil && m.turnWaitSec != nil {
		m.turnWaitSec.Observe(d.Seconds())
	}
}

func (m *PromMetrics) ObserveTurnDuration(backend, endState string, d time.Duration) {
	if m != nil {
		if m.turnsEnded != nil {
			m.turnsEnded.With(backend, endState).Inc()
		}
		if m.turnDurationSec != nil {
			m.turnDurationSec.Observe(d.Seconds())
		}
	}
}

func (m *PromMetrics) SetSlotPoolUsed(pool string, n int) {
	if m != nil && m.poolUsed != nil {
		m.poolUsed.With(pool).Set(float64(n))
	}
}

func (m *PromMetrics) SetSlotPoolCapacity(pool string, n int) {
	if m != nil && m.poolCapacity != nil {
		m.poolCapacity.With(pool).Set(float64(n))
	}
}

func (m *PromMetrics) SetWindowActive(active bool) {
	if m != nil && m.windowActive != nil {
		if active {
			m.windowActive.Set(1)
		} else {
			m.windowActive.Set(0)
		}
	}
}

func (m *PromMetrics) ObserveWaitETAError(_ string, diffSeconds float64) {
	if m != nil && m.waitETAErrorSec != nil {
		m.waitETAErrorSec.Observe(diffSeconds)
	}
}
