package hermes

import (
	"context"

	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/providers"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

// AuditEvent describes one adapter audit record (Master Plan C5: backend.process_started,
// backend.process_stopped). Details must never contain secret values.
type AuditEvent struct {
	Actor   string
	Action  string
	Target  string
	Details map[string]any
}

// AuditSink records adapter lifecycle audit entries.
type AuditSink interface {
	Record(ctx context.Context, ev AuditEvent) error
}

// AuditLogSink adapts *audit.Log to AuditSink.
func AuditLogSink(log *audit.Log) AuditSink {
	if log == nil {
		return nopAuditSink{}
	}
	return auditLogAdapter{log: log}
}

type auditLogAdapter struct {
	log *audit.Log
}

func (a auditLogAdapter) Record(ctx context.Context, ev AuditEvent) error {
	actor := ev.Actor
	if actor == "" {
		actor = "guildhall-hub"
	}
	_, err := a.log.Append(ctx, audit.Entry{
		Actor:   actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Details,
	})
	return err
}

type nopAuditSink struct{}

func (nopAuditSink) Record(context.Context, AuditEvent) error { return nil }

// Alert describes an operational alert raised by the Hermes adapter (Master Plan C5.1:
// backend_start_failed after 3 failed starts in 10 minutes).
type Alert struct {
	Kind      string // "backend_start_failed" | "provider_login_expired"
	Severity  string // "info" | "warning" | "critical"
	Subject   string
	DedupeKey string
	Detail    map[string]any
}

// AlertSink raises operational alerts without touching the alert SQLite table directly
// (Dev Plan §1: only internal/alerts creates alert rows).
type AlertSink interface {
	Raise(ctx context.Context, a Alert) error
}

type nopAlertSink struct{}

func (nopAlertSink) Raise(context.Context, Alert) error { return nil }

// ProcessKey uniquely identifies a managed Hermes API server process: one per (profile, org).
type ProcessKey struct {
	Profile string
	OrgID   string
}

// String returns "<profile>:<org>".
func (k ProcessKey) String() string {
	return k.Profile + ":" + k.OrgID
}

// LaunchdLabel returns the canonical LaunchAgent label `com.guildhall.hermes.<profile>.<org>`
// (Dev Plan §3.3, Master Plan C5.1).
func (k ProcessKey) LaunchdLabel() string {
	return "com.guildhall.hermes." + k.Profile + "." + k.OrgID
}

// ProcessStartSpec contains everything a ProcessLauncher needs to start one Hermes API server.
// Secrets live strictly inside the redacted *secrets.Secrets bag and are never written to YAML or plist.
type ProcessStartSpec struct {
	Key        ProcessKey
	Label      string
	Port       int
	HermesHome string
	ConfigPath string
	PlistPath  string
	PlistXML   []byte
	Env        map[string]string // non-secret environment variables
	Secrets    *secrets.Secrets  // redacted secret env vars; never logged or persisted
}

// RunningProcess is returned by ProcessLauncher.Start.
type RunningProcess struct {
	// Endpoint is the loopback HTTP base URL (e.g. "http://127.0.0.1:8640").
	// If empty, ProcessManager defaults to "http://127.0.0.1:<Port>".
	Endpoint string
	PID      int
	Stop     func(ctx context.Context) error
}

// ProcessLauncher abstracts starting and stopping Hermes API server processes so production
// code can use launchctl (LaunchdLauncher) or os/exec (ExecLauncher) while tests can run
// deterministic in-process fake Hermes servers.
type ProcessLauncher interface {
	Start(ctx context.Context, spec ProcessStartSpec) (RunningProcess, error)
}

// ProviderResolver resolves the organization, model binding, and provider credentials for a
// thread turn. *providers.Service adapts cleanly via ProvidersServiceResolver.
type ProviderResolver interface {
	Resolve(ctx context.Context, projectID, threadID, role string) (ResolvedBinding, error)
}

// ResolvedBinding is the resolved provider account and model metadata for a Hermes turn.
type ResolvedBinding struct {
	OrgID     string
	AccountID string
	Model     string
	Effort    string
	Creds     adapters.ProviderCreds
}

// ProvidersServiceResolver adapts *providers.Service to ProviderResolver.
func ProvidersServiceResolver(svc *providers.Service) ProviderResolver {
	if svc == nil {
		return nil
	}
	return providersServiceAdapter{svc: svc}
}

type providersServiceAdapter struct {
	svc *providers.Service
}

func (a providersServiceAdapter) Resolve(ctx context.Context, projectID, threadID, role string) (ResolvedBinding, error) {
	res, err := a.svc.Resolve(ctx, projectID, threadID, role)
	if err != nil {
		return ResolvedBinding{}, err
	}
	return ResolvedBinding{
		OrgID:     res.Account.OrgID,
		AccountID: res.Account.ID,
		Model:     res.Binding.Model,
		Effort:    res.Binding.Effort,
		Creds:     adapters.ProviderCredsFromLaunchSpec(res.LaunchSpec),
	}, nil
}

// UsageRecorder records turn usage and rate-limit windows back into providers.Service (C8).
type UsageRecorder interface {
	RecordUsage(ctx context.Context, rec providers.UsageRecord) error
	MarkWindowExhausted(ctx context.Context, accountID string, resetAt *int64) error
}
