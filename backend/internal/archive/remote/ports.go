package remote

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/alerts"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/twoperson"
)

// Default lag thresholds from Master Plan C22 (24 h warning, 72 h critical).
const (
	DefaultLagAlertAfter    = 24 * time.Hour
	DefaultLagCriticalAfter = 72 * time.Hour
)

// Alert is an alert notification emitted by archive/remote through internal/alerts.
type Alert struct {
	Kind       string
	Severity   string
	Source     string
	SubjectRef string
	DedupeKey  string
	Detail     map[string]any
}

// AlertRaiser raises and clears alerts through internal/alerts (never writing SQLite table
// `alert` directly; AGENTS.md §4, WP-182 boundary guard).
type AlertRaiser interface {
	Raise(ctx context.Context, a Alert) error
	Clear(ctx context.Context, dedupeKey string) error
}

// NewAlertsServiceRaiser adapts *alerts.Service onto AlertRaiser.
func NewAlertsServiceRaiser(svc *alerts.Service) AlertRaiser {
	if svc == nil {
		return nil
	}
	return alertsServiceRaiser{svc: svc}
}

type alertsServiceRaiser struct {
	svc *alerts.Service
}

func (r alertsServiceRaiser) Raise(ctx context.Context, a Alert) error {
	src := a.Source
	if src == "" {
		src = "archive/remote"
	}
	_, err := r.svc.Raise(ctx, alerts.RaiseInput{
		Kind:       a.Kind,
		Severity:   a.Severity,
		Source:     src,
		SubjectRef: a.SubjectRef,
		DedupeKey:  a.DedupeKey,
		Detail:     a.Detail,
	})
	return err
}

func (r alertsServiceRaiser) Clear(ctx context.Context, dedupeKey string) error {
	_, _, err := r.svc.Clear(ctx, dedupeKey)
	return err
}

// AuditEvent is one non-secret audit record emitted by archive/remote.
type AuditEvent struct {
	Actor   string
	Action  string
	Target  string
	Details map[string]any
}

// AuditSink records archive remote audit events.
type AuditSink interface {
	Record(ctx context.Context, ev AuditEvent) error
}

// TxAuditSink writes audit rows inside a store.Writer transaction so state and audit commit atomically.
type TxAuditSink interface {
	AuditSink
	RecordTx(ctx context.Context, w *store.Writer, ev AuditEvent) error
}

type auditLogSink struct {
	log *audit.Log
}

// NewAuditSink adapts *audit.Log onto TxAuditSink.
func NewAuditSink(log *audit.Log) TxAuditSink {
	if log == nil {
		return nil
	}
	return auditLogSink{log: log}
}

func (s auditLogSink) Record(ctx context.Context, ev AuditEvent) error {
	actor := ev.Actor
	if actor == "" {
		actor = "system"
	}
	_, err := s.log.Append(ctx, audit.Entry{
		Actor:   actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Details,
	})
	return err
}

func (s auditLogSink) RecordTx(ctx context.Context, w *store.Writer, ev AuditEvent) error {
	actor := ev.Actor
	if actor == "" {
		actor = "system"
	}
	_, err := s.log.AppendTx(ctx, w, audit.Entry{
		Actor:   actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Details,
	})
	return err
}

// Deleter removes ephemeral scratch directory trees (wired to *cleanup.Deleter in production).
// archive/remote never calls os.RemoveAll directly (AGENTS.md §3).
type Deleter interface {
	Delete(ctx context.Context, path string) error
}

// TokenVerifier validates Bearer tokens when AdminHandler is invoked without api auth middleware.
type TokenVerifier interface {
	VerifyAccessToken(ctx context.Context, token string) (identity.Session, error)
}

// ScheduleRegistrar matches *scheduler.Scheduler.RegisterHandler.
type ScheduleRegistrar interface {
	RegisterHandler(name string, h scheduler.Handler) error
}

// LookupHostFunc resolves hostnames during DNS connectivity checks.
type LookupHostFunc func(ctx context.Context, host string) ([]string, error)

// DialFunc dials TCP endpoints during connectivity checks.
type DialFunc func(ctx context.Context, network, address string) (net.Conn, error)

// Metrics receives C22 archive remote Prometheus observations (Master Plan C22 Observability).
type Metrics interface {
	IncPush(result string)
	SetLagSeconds(seconds float64)
}

// RegistryMetrics registers the C22 archive remote Prometheus metrics on *metrics.Registry.
type RegistryMetrics struct {
	pushTotal  *metrics.CounterVec
	lagSeconds *metrics.Gauge
}

var _ Metrics = (*RegistryMetrics)(nil)

// NewRegistryMetrics registers guild_archive_push_total and guild_archive_lag_seconds on reg.
func NewRegistryMetrics(reg *metrics.Registry) (*RegistryMetrics, error) {
	if reg == nil {
		return nil, nil
	}
	pushTotal, err := reg.RegisterCounterVec(
		"guild_archive_push_total",
		"Total stage archive remote push attempts by result.",
		"result",
	)
	if err != nil {
		return nil, fmt.Errorf("archive/remote: register guild_archive_push_total: %w", err)
	}
	lagSeconds, err := reg.RegisterGauge(
		"guild_archive_lag_seconds",
		"Age in seconds of the oldest unpushed stage archive commit.",
	)
	if err != nil {
		return nil, fmt.Errorf("archive/remote: register guild_archive_lag_seconds: %w", err)
	}
	return &RegistryMetrics{
		pushTotal:  pushTotal,
		lagSeconds: lagSeconds,
	}, nil
}

func (m *RegistryMetrics) IncPush(result string) {
	m.pushTotal.With(result).Inc()
}

func (m *RegistryMetrics) SetLagSeconds(seconds float64) {
	if seconds < 0 {
		seconds = 0
	}
	m.lagSeconds.Set(seconds)
}

// Config configures the Git archive remote Service.
type Config struct {
	// HubRoot is the hub data directory ($GH). Optional when ArchiveDir is set.
	HubRoot string
	// ArchiveDir overrides $GH/archive (local stage archive repositories).
	ArchiveDir string
	// ScratchBaseDir overrides the parent dir for ephemeral connectivity-test git workspaces.
	ScratchBaseDir string

	// Store is the hub SQLite store (required).
	Store *store.Store
	// Secrets stores encrypted deploy keys and HTTPS tokens under archive/* (required).
	Secrets *secrets.Store
	// Policy enforces RBAC for Get/Save/Test RPCs when wired.
	Policy *policy.Engine
	// TwoPerson enforces two-person approval (and 10m solo-mode delay) when replacing URL or credentials.
	TwoPerson *twoperson.Manager
	// Verifier verifies Bearer access tokens if api auth middleware is not in front of AdminHandler.
	Verifier TokenVerifier

	// Deleter deletes ephemeral connectivity-test scratch dirs (wired to *cleanup.Deleter in production).
	Deleter Deleter
	// Alerts raises archive_push_failed and archive_lag through internal/alerts.
	Alerts AlertRaiser
	// Audit records setting.changed, archive.remote_saved, archive.test, archive.pushed, archive.push_failed.
	Audit AuditSink
	// Metrics records guild_archive_push_total and guild_archive_lag_seconds.
	Metrics Metrics

	// GitBin overrides the git executable path (defaults to "git").
	GitBin string
	// HTTPClient overrides the HTTP client used for HTTPS auth probe and TLS config.
	HTTPClient *http.Client
	// GitCAFile optionally points to a PEM CA bundle passed via GIT_SSL_CAINFO (useful for self-signed TLS test remotes).
	GitCAFile string
	// LookupHost overrides DNS resolution (defaults to net.DefaultResolver.LookupHost).
	LookupHost LookupHostFunc
	// Dial overrides TCP dialing (defaults to 5s net.Dialer).
	Dial DialFunc

	// LagAlertAfter overrides the 24 h lag warning threshold (Master Plan C22).
	LagAlertAfter time.Duration
	// LagCriticalAfter overrides the 72 h lag critical threshold (Master Plan C22).
	LagCriticalAfter time.Duration

	// Now provides timestamps (defaults to time.Now).
	Now func() time.Time
	// Logger defaults to slog.New(slog.DiscardHandler).
	Logger *slog.Logger
}
