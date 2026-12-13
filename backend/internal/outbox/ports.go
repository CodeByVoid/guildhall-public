package outbox

import (
	"context"
	"log/slog"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// Default retry configuration from Master Plan Part 20 C19 Configuration.
const (
	DefaultRetryMax = 3
)

// DefaultRetryBackoffs returns the C19 back-off schedule (2 s, 8 s, 30 s) for proven-no-effect retries.
func DefaultRetryBackoffs() []time.Duration {
	return []time.Duration{
		2 * time.Second,
		8 * time.Second,
		30 * time.Second,
	}
}

// WorkersForProfile returns the C19 worker-pool concurrency cap for caps:
// 2 on lean (8 GB baseline), 4 on standard and plus.
func WorkersForProfile(caps limits.Caps) int {
	switch caps.Name() {
	case limits.Standard, limits.Plus:
		return 4
	default:
		// Lean (8 GB baseline, R46) is the reference default.
		return 2
	}
}

// AuditEvent is the structured audit event emitted on Confirm, Fail, Uncertain, and ResolveSideEffect
// (Master Plan C19 Observability).
type AuditEvent struct {
	Actor      string
	OnBehalfOf string
	Action     string
	Target     string
	Details    map[string]any
}

// AuditSink records outbox audit events.
type AuditSink interface {
	Record(ctx context.Context, ev AuditEvent) error
}

// TxAuditSink is an optional extension of AuditSink that writes audit rows inside the same SQLite
// transaction as the side-effect transition so domain state and audit commit atomically.
type TxAuditSink interface {
	AuditSink
	RecordTx(ctx context.Context, w *store.Writer, ev AuditEvent) error
}

type auditLogAdapter struct {
	log *audit.Log
}

// NewAuditSink adapts *audit.Log to TxAuditSink so outbox transitions and hash-chained audit rows
// commit atomically inside the same SQLite transaction.
func NewAuditSink(log *audit.Log) TxAuditSink {
	if log == nil {
		return nil
	}
	return auditLogAdapter{log: log}
}

func (a auditLogAdapter) Record(ctx context.Context, ev AuditEvent) error {
	actor := ev.Actor
	if actor == "" {
		actor = "system"
	}
	_, err := a.log.Append(ctx, audit.Entry{
		Actor:      actor,
		OnBehalfOf: ev.OnBehalfOf,
		Action:     ev.Action,
		Target:     ev.Target,
		Details:    ev.Details,
	})
	return err
}

func (a auditLogAdapter) RecordTx(ctx context.Context, w *store.Writer, ev AuditEvent) error {
	actor := ev.Actor
	if actor == "" {
		actor = "system"
	}
	_, err := a.log.AppendTx(ctx, w, audit.Entry{
		Actor:      actor,
		OnBehalfOf: ev.OnBehalfOf,
		Action:     ev.Action,
		Target:     ev.Target,
		Details:    ev.Details,
	})
	return err
}

// LockChecker verifies that a lock fencing token is still live before an external mutation
// (implemented directly by *locks.Manager; Master Plan 7.5, Dev Plan §3.4).
type LockChecker interface {
	Check(ctx context.Context, resource string, token int64) error
}

// Metrics receives outbox observability updates (Master Plan C19:
// guild_outbox_intents{state,kind}, guild_outbox_uncertain_age_seconds,
// guild_outbox_retries_total, guild_outbox_call_seconds).
type Metrics interface {
	SetIntentCount(state State, kind Kind, n int)
	SetUncertainAgeSeconds(seconds float64)
	IncRetry()
	ObserveCall(kind Kind, d time.Duration)
}

// RegistryMetrics registers the C19 outbox Prometheus metrics on a *metrics.Registry.
type RegistryMetrics struct {
	intents      *metrics.GaugeVec
	uncertainAge *metrics.Gauge
	retries      *metrics.Counter
	callSeconds  *metrics.Histogram
}

var _ Metrics = (*RegistryMetrics)(nil)

// NewRegistryMetrics registers the outbox metrics on reg. Safe to call once per *metrics.Registry.
func NewRegistryMetrics(reg *metrics.Registry) (*RegistryMetrics, error) {
	if reg == nil {
		return nil, nil
	}
	intents, err := reg.RegisterGaugeVec(
		"guild_outbox_intents",
		"Current number of outbox side-effect intents by state and kind.",
		"state", "kind",
	)
	if err != nil {
		return nil, err
	}
	uncertainAge, err := reg.RegisterGauge(
		"guild_outbox_uncertain_age_seconds",
		"Age in seconds of the oldest unresolved Uncertain outbox intent (0 when none).",
	)
	if err != nil {
		return nil, err
	}
	retries, err := reg.RegisterCounter(
		"guild_outbox_retries_total",
		"Total automatic proven-no-effect outbox execution retries.",
	)
	if err != nil {
		return nil, err
	}
	callSeconds, err := reg.RegisterHistogram(
		"guild_outbox_call_seconds",
		"Duration of external outbox calls in seconds.",
		[]float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 300, 900, 3600},
	)
	if err != nil {
		return nil, err
	}
	return &RegistryMetrics{
		intents:      intents,
		uncertainAge: uncertainAge,
		retries:      retries,
		callSeconds:  callSeconds,
	}, nil
}

func (m *RegistryMetrics) SetIntentCount(state State, kind Kind, n int) {
	m.intents.With(string(state), string(kind)).Set(float64(n))
}

func (m *RegistryMetrics) SetUncertainAgeSeconds(seconds float64) {
	if seconds < 0 {
		seconds = 0
	}
	m.uncertainAge.Set(seconds)
}

func (m *RegistryMetrics) IncRetry() {
	m.retries.Inc()
}

func (m *RegistryMetrics) ObserveCall(_ Kind, d time.Duration) {
	m.callSeconds.Observe(d.Seconds())
}

// Config configures an outbox Engine.
type Config struct {
	// Caps supplies the profile for sizing the worker pool (2 on lean, 4 on standard/plus).
	// Zero value defaults to limits.For(limits.Lean, limits.DiskNormal) (8 GB baseline, R46).
	Caps limits.Caps

	// Workers optionally lowers the worker pool size below WorkersForProfile(Caps)
	// (Dev Plan §0.2 item 17: config may lower a cap, never raise it above the profile).
	Workers int

	// Registry holds known side-effect kinds, executors, and checkers. Nil uses DefaultRegistry().
	Registry *Registry

	// BlobStore optionally stores and loads large payload blobs referenced by SHA-256 digest.
	BlobStore *blob.Store

	// Audit records Confirm, Fail, Uncertain, and ResolveSideEffect transitions.
	// Pass NewAuditSink(auditLog) to write hash-chained audit rows atomically inside store.Tx.
	Audit AuditSink

	// Locks optionally checks branch/repo/devinfo fencing tokens before remote mutations.
	Locks LockChecker

	// Metrics optionally records C19 Prometheus metrics.
	Metrics Metrics

	// RetryMax sets the maximum automatic retries for proven-no-effect errors.
	// Zero uses DefaultRetryMax (3); negative disables automatic retries.
	RetryMax int

	// RetryBackoffs sets the back-off durations between retries. Empty uses DefaultRetryBackoffs (2s, 8s, 30s).
	RetryBackoffs []time.Duration

	// DefaultCallTimeout overrides DefaultCallTimeout (30s) for kinds without a specific timeout.
	DefaultCallTimeout time.Duration

	// Now provides the clock for timestamps and uncertain age calculation. Defaults to time.Now.
	Now func() time.Time

	// Logger defaults to slog.New(slog.DiscardHandler).
	Logger *slog.Logger
}

func (c Config) withDefaults() (Config, int) {
	if c.Caps.Name() == "" {
		c.Caps = limits.For(limits.Lean, limits.DiskNormal)
	}
	if c.Logger == nil {
		c.Logger = slog.New(slog.DiscardHandler)
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Registry == nil {
		c.Registry = DefaultRegistry()
	}
	if c.DefaultCallTimeout <= 0 {
		c.DefaultCallTimeout = DefaultCallTimeout
	}
	if c.RetryMax == 0 {
		c.RetryMax = DefaultRetryMax
	} else if c.RetryMax < 0 {
		c.RetryMax = 0
	}
	if len(c.RetryBackoffs) == 0 {
		c.RetryBackoffs = DefaultRetryBackoffs()
	} else {
		c.RetryBackoffs = append([]time.Duration(nil), c.RetryBackoffs...)
	}

	profileCap := WorkersForProfile(c.Caps)
	workers := profileCap
	if c.Workers > 0 {
		if c.Workers < profileCap {
			workers = c.Workers
		} else if c.Workers > profileCap {
			c.Logger.Warn("outbox.workers exceeds hub profile cap; clamping to profile cap",
				"code", "cap_exceeds_profile",
				"requested", c.Workers,
				"profile", string(c.Caps.Name()),
				"cap", profileCap,
			)
		}
	}
	return c, workers
}
