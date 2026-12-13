package api

import (
	"fmt"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
)

// Metrics receives API server observations (Master Plan C1 Observability).
type Metrics interface {
	IncInflight()
	DecInflight()
	ObserveRPC(method, code string, dur time.Duration)
	IncRateLimited(bucket string)
	IncIdempotentHit()
	IncAuthFailure(reason string)
	IncReauth(clientKind, method, result string)
	IncEmergencyAction(action, clientKind string)
	IncDesktopRequired(method string)
	IncPrivacyGate()
	IncPanic()
}

type registryMetrics struct {
	requestsTotal   *metrics.CounterVec
	durationSec     *metrics.Histogram
	inflight        *metrics.Gauge
	rateLimited     *metrics.CounterVec
	idempotentHits  *metrics.Counter
	authFailures    *metrics.CounterVec
	reauthTotal     *metrics.CounterVec
	emergencyTotal  *metrics.CounterVec
	desktopRequired *metrics.CounterVec
	privacyGate     *metrics.Counter
	panics          *metrics.Counter
}

// NewMetricsRecorder registers Master Plan C1 API metrics on reg and returns a Metrics recorder.
func NewMetricsRecorder(reg *metrics.Registry) (Metrics, error) {
	if reg == nil {
		return nopMetrics{}, nil
	}
	var err error
	m := &registryMetrics{}
	if m.requestsTotal, err = reg.RegisterCounterVec(
		"guildhall_rpc_requests_total",
		"Total Connect RPC requests handled by method and Connect code.",
		"method", "code",
	); err != nil {
		return nil, fmt.Errorf("api metrics: %w", err)
	}
	if m.durationSec, err = reg.RegisterHistogram(
		"guildhall_rpc_duration_seconds",
		"Connect RPC handler latency in seconds.",
		[]float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10},
	); err != nil {
		return nil, fmt.Errorf("api metrics: %w", err)
	}
	if m.inflight, err = reg.RegisterGauge(
		"guildhall_rpc_inflight",
		"Current number of in-flight Connect RPC requests.",
	); err != nil {
		return nil, fmt.Errorf("api metrics: %w", err)
	}
	if m.rateLimited, err = reg.RegisterCounterVec(
		"guildhall_rate_limited_total",
		"Total requests rejected by API rate limiters by bucket.",
		"bucket",
	); err != nil {
		return nil, fmt.Errorf("api metrics: %w", err)
	}
	if m.idempotentHits, err = reg.RegisterCounter(
		"guildhall_idempotent_hits_total",
		"Total Connect RPC mutation calls served from the idempotency store.",
	); err != nil {
		return nil, fmt.Errorf("api metrics: %w", err)
	}
	if m.authFailures, err = reg.RegisterCounterVec(
		"guildhall_auth_failures_total",
		"Total API authentication failures by canonical reason.",
		"reason",
	); err != nil {
		return nil, fmt.Errorf("api metrics: %w", err)
	}
	if m.reauthTotal, err = reg.RegisterCounterVec(
		"guildhall_reauth_total",
		"Total mobile/H5 emergency re-authentication verifications.",
		"client_kind", "method", "result",
	); err != nil {
		return nil, fmt.Errorf("api metrics: %w", err)
	}
	if m.emergencyTotal, err = reg.RegisterCounterVec(
		"guildhall_emergency_actions_total",
		"Total mobile/H5 emergency actions admitted.",
		"action", "client_kind",
	); err != nil {
		return nil, fmt.Errorf("api metrics: %w", err)
	}
	if m.desktopRequired, err = reg.RegisterCounterVec(
		"guildhall_desktop_required_total",
		"Total mobile/H5 admin-grade mutations rejected with desktop_required.",
		"method",
	); err != nil {
		return nil, fmt.Errorf("api metrics: %w", err)
	}
	if m.privacyGate, err = reg.RegisterCounter(
		"guildhall_privacy_gate_total",
		"Total requests rejected with privacy_ack_required.",
	); err != nil {
		return nil, fmt.Errorf("api metrics: %w", err)
	}
	if m.panics, err = reg.RegisterCounter(
		"guildhall_rpc_panics_total",
		"Total panics recovered inside RPC handlers.",
	); err != nil {
		return nil, fmt.Errorf("api metrics: %w", err)
	}
	return m, nil
}

func (m *registryMetrics) IncInflight() { m.inflight.Inc() }
func (m *registryMetrics) DecInflight() { m.inflight.Dec() }
func (m *registryMetrics) ObserveRPC(method, code string, dur time.Duration) {
	m.requestsTotal.With(method, code).Inc()
	m.durationSec.Observe(dur.Seconds())
}
func (m *registryMetrics) IncRateLimited(bucket string) { m.rateLimited.With(bucket).Inc() }
func (m *registryMetrics) IncIdempotentHit()            { m.idempotentHits.Inc() }
func (m *registryMetrics) IncAuthFailure(reason string) {
	if reason == "" {
		reason = ReasonTokenExpired
	}
	m.authFailures.With(reason).Inc()
}
func (m *registryMetrics) IncReauth(clientKind, method, result string) {
	m.reauthTotal.With(clientKind, method, result).Inc()
}
func (m *registryMetrics) IncEmergencyAction(action, clientKind string) {
	m.emergencyTotal.With(action, clientKind).Inc()
}
func (m *registryMetrics) IncDesktopRequired(method string) { m.desktopRequired.With(method).Inc() }
func (m *registryMetrics) IncPrivacyGate()                  { m.privacyGate.Inc() }
func (m *registryMetrics) IncPanic()                        { m.panics.Inc() }

type nopMetrics struct{}

func (nopMetrics) IncInflight()                             {}
func (nopMetrics) DecInflight()                             {}
func (nopMetrics) ObserveRPC(string, string, time.Duration) {}
func (nopMetrics) IncRateLimited(string)                    {}
func (nopMetrics) IncIdempotentHit()                        {}
func (nopMetrics) IncAuthFailure(string)                    {}
func (nopMetrics) IncReauth(string, string, string)         {}
func (nopMetrics) IncEmergencyAction(string, string)        {}
func (nopMetrics) IncDesktopRequired(string)                {}
func (nopMetrics) IncPrivacyGate()                          {}
func (nopMetrics) IncPanic()                                {}
