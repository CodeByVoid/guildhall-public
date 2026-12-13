package alerts

import (
	"fmt"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
)

// Metrics records Master Plan C24 / WP-182 alert observability metrics:
//   - guild_alerts_open{severity}
//   - guild_alert_ack_seconds (histogram)
//   - guild_alerts_raised_total{kind,severity}
//   - guild_alert_escalations_total{step}
//   - guild_alert_deliveries_total{channel,result}
type Metrics interface {
	SetOpen(counts Counts)
	ObserveAck(d time.Duration)
	IncRaised(kind, severity string)
	IncEscalation(step string)
	IncDelivery(channel, result string)
}

// RegistryMetrics binds C24 alert metrics onto *metrics.Registry.
type RegistryMetrics struct {
	alertsOpen   *metrics.GaugeVec
	ackSeconds   *metrics.Histogram
	alertsRaised *metrics.CounterVec
	escalations  *metrics.CounterVec
	deliveries   *metrics.CounterVec
}

var _ Metrics = (*RegistryMetrics)(nil)

// DefaultAckHistogramBuckets covers fast (1 s) to multi-hour (2 h) acknowledgement latencies.
var DefaultAckHistogramBuckets = []float64{1, 5, 15, 30, 60, 120, 300, 600, 900, 1800, 3600, 7200}

// NewRegistryMetrics registers WP-182 / C24 alert metrics on reg.
func NewRegistryMetrics(reg *metrics.Registry) (*RegistryMetrics, error) {
	if reg == nil {
		return nil, nil
	}
	openG, err := reg.RegisterGaugeVec(
		"guild_alerts_open",
		"Current number of open (unresolved) alerts by severity.",
		"severity",
	)
	if err != nil {
		return nil, fmt.Errorf("alerts: register guild_alerts_open: %w", err)
	}
	ackH, err := reg.RegisterHistogram(
		"guild_alert_ack_seconds",
		"Time from alert creation to acknowledgement in seconds.",
		DefaultAckHistogramBuckets,
	)
	if err != nil {
		return nil, fmt.Errorf("alerts: register guild_alert_ack_seconds: %w", err)
	}
	raisedC, err := reg.RegisterCounterVec(
		"guild_alerts_raised_total",
		"Total alerts raised by kind and severity.",
		"kind", "severity",
	)
	if err != nil {
		return nil, fmt.Errorf("alerts: register guild_alerts_raised_total: %w", err)
	}
	escC, err := reg.RegisterCounterVec(
		"guild_alert_escalations_total",
		"Total alert escalations by target step.",
		"step",
	)
	if err != nil {
		return nil, fmt.Errorf("alerts: register guild_alert_escalations_total: %w", err)
	}
	delivC, err := reg.RegisterCounterVec(
		"guild_alert_deliveries_total",
		"Total alert notification deliveries by channel and result.",
		"channel", "result",
	)
	if err != nil {
		return nil, fmt.Errorf("alerts: register guild_alert_deliveries_total: %w", err)
	}
	m := &RegistryMetrics{
		alertsOpen:   openG,
		ackSeconds:   ackH,
		alertsRaised: raisedC,
		escalations:  escC,
		deliveries:   delivC,
	}
	// Pre-initialize all canonical severity labels to 0 so scrapes always expose them.
	m.SetOpen(Counts{})
	return m, nil
}

// SetOpen updates guild_alerts_open{severity} for info, warning, and critical.
func (m *RegistryMetrics) SetOpen(c Counts) {
	if m == nil {
		return
	}
	m.alertsOpen.With(SeverityInfo).Set(float64(c.Info))
	m.alertsOpen.With(SeverityWarning).Set(float64(c.Warning))
	m.alertsOpen.With(SeverityCritical).Set(float64(c.Critical))
}

// ObserveAck records alert raise-to-ack duration in seconds.
func (m *RegistryMetrics) ObserveAck(d time.Duration) {
	if m == nil {
		return
	}
	sec := d.Seconds()
	if sec < 0 {
		sec = 0
	}
	m.ackSeconds.Observe(sec)
}

// IncRaised increments guild_alerts_raised_total{kind,severity}.
func (m *RegistryMetrics) IncRaised(kind, severity string) {
	if m == nil {
		return
	}
	if kind == "" {
		kind = "unknown"
	}
	if severity == "" {
		severity = "unknown"
	}
	m.alertsRaised.With(kind, severity).Inc()
}

// IncEscalation increments guild_alert_escalations_total{step}.
func (m *RegistryMetrics) IncEscalation(step string) {
	if m == nil {
		return
	}
	if step == "" {
		step = "unknown"
	}
	m.escalations.With(step).Inc()
}

// IncDelivery increments guild_alert_deliveries_total{channel,result}.
func (m *RegistryMetrics) IncDelivery(channel, result string) {
	if m == nil {
		return
	}
	m.deliveries.With(channel, result).Inc()
}

type nopMetrics struct{}

func (nopMetrics) SetOpen(Counts)             {}
func (nopMetrics) ObserveAck(time.Duration)   {}
func (nopMetrics) IncRaised(string, string)   {}
func (nopMetrics) IncEscalation(string)       {}
func (nopMetrics) IncDelivery(string, string) {}
