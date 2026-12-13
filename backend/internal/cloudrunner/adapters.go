package cloudrunner

import (
	"context"
	"fmt"

	"github.com/CodeByVoid/guildhall/backend/internal/alerts"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/ledger"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// NewPolicyRoleChecker adapts *policy.Engine onto RoleChecker without reading `role_grant` directly.
func NewPolicyRoleChecker(eng *policy.Engine) RoleChecker {
	if eng == nil {
		return nil
	}
	return policyRoleChecker{eng: eng}
}

type policyRoleChecker struct {
	eng *policy.Engine
}

func (c policyRoleChecker) IsAdmin(ctx context.Context, memberID string) (bool, error) {
	return c.eng.Allow(ctx, memberID, "node.manage", identity.ScopeAll)
}

// NewIdentityRoleChecker adapts *identity.Service onto RoleChecker for environments without policy.Engine.
func NewIdentityRoleChecker(svc *identity.Service) RoleChecker {
	if svc == nil {
		return nil
	}
	return identityRoleChecker{svc: svc}
}

type identityRoleChecker struct {
	svc *identity.Service
}

func (c identityRoleChecker) IsAdmin(ctx context.Context, memberID string) (bool, error) {
	m, err := c.svc.GetMember(ctx, memberID)
	if err != nil {
		return false, err
	}
	if m.Status != "active" {
		return false, newError(ErrMemberDeactivated, "member is deactivated", nil)
	}
	grants, err := c.svc.RolesOf(ctx, memberID)
	if err != nil {
		return false, err
	}
	for _, g := range grants {
		if g.Scope == identity.ScopeAll && (g.Role == identity.RoleAdmin || g.Role == identity.RoleSuperAdmin) {
			return true, nil
		}
	}
	return false, nil
}

// NewAuditLogSink adapts *audit.Log onto AuditSink so mutations and audit entries commit atomically.
func NewAuditLogSink(log *audit.Log) AuditSink {
	if log == nil {
		return nil
	}
	return auditLogSink{log: log}
}

type auditLogSink struct {
	log *audit.Log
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

// NewAlertsServiceRaiser adapts *alerts.Service onto AlertRaiser (Dev Plan §1 boundary:
// only internal/alerts creates rows in table `alert`).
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
		src = "cloudrunner"
	}
	kind := a.Kind
	if kind == "" {
		kind = alerts.KindCloudRunnerFailed
	}
	sev := a.Severity
	if sev == "" {
		sev = alerts.SeverityWarning
	}
	_, err := r.svc.Raise(ctx, alerts.RaiseInput{
		Kind:       kind,
		Severity:   sev,
		Source:     src,
		SubjectRef: a.SubjectRef,
		DedupeKey:  a.DedupeKey,
		Params:     a.Params,
		Detail:     a.Detail,
	})
	return err
}

// NewLedgerUsageAdapter adapts *ledger.Service onto UsageLedger.
func NewLedgerUsageAdapter(svc *ledger.Service) UsageLedger {
	if svc == nil {
		return nil
	}
	return ledgerUsageAdapter{svc: svc}
}

type ledgerUsageAdapter struct {
	svc *ledger.Service
}

func (a ledgerUsageAdapter) RecordCloudRunnerUsage(ctx context.Context, rec UsageRecord) error {
	_, err := a.svc.RecordCloudRunnerUsage(ctx, ledger.CloudRunnerUsageInput{
		JobID:               rec.JobID,
		RunnerID:            rec.RunnerID,
		OrgID:               rec.OrgID,
		Minutes:             rec.Minutes,
		CostRatePerMinMicro: rec.CostRatePerMinMicro,
		At:                  rec.At,
	})
	return err
}

// GitRefPusherFunc adapts pair of functions onto GitRefPusher.
type GitRefPusherFunc struct {
	PushFn   func(ctx context.Context, req PushRefRequest) (PushRefResult, error)
	DeleteFn func(ctx context.Context, repository, remoteRef string) error
}

// PushJobRef invokes PushFn.
func (f GitRefPusherFunc) PushJobRef(ctx context.Context, req PushRefRequest) (PushRefResult, error) {
	if f.PushFn == nil {
		return PushRefResult{RemoteRef: req.RemoteRef, CommitSHA: req.SrcCommit}, nil
	}
	return f.PushFn(ctx, req)
}

// DeleteJobRef invokes DeleteFn.
func (f GitRefPusherFunc) DeleteJobRef(ctx context.Context, repository, remoteRef string) error {
	if f.DeleteFn == nil {
		return nil
	}
	return f.DeleteFn(ctx, repository, remoteRef)
}

// PrometheusMetrics registers Master Plan C12 cloud runner metrics on a metrics.Registry.
type PrometheusMetrics struct {
	jobsTotal    *metrics.CounterVec
	queueToStart *metrics.Histogram
	minutesTotal *metrics.CounterVec
}

// NewPrometheusMetrics registers the canonical C12 cloud runner metrics on reg:
//   - guild_cloud_runner_jobs_total{runner,result}
//   - guild_cloud_runner_queue_to_start_seconds
//   - guild_cloud_runner_minutes_total{runner}
func NewPrometheusMetrics(reg *metrics.Registry) (*PrometheusMetrics, error) {
	if reg == nil {
		return nil, fmt.Errorf("cloudrunner: metrics registry is required")
	}
	jobs, err := reg.RegisterCounterVec(
		"guild_cloud_runner_jobs_total",
		"Total cloud runner jobs executed by runner and outcome.",
		"runner", "result",
	)
	if err != nil {
		return nil, fmt.Errorf("cloudrunner: register jobs metric: %w", err)
	}
	qts, err := reg.RegisterHistogram(
		"guild_cloud_runner_queue_to_start_seconds",
		"Observed queue-to-start latency in seconds for cloud runner runs.",
		[]float64{1, 5, 10, 30, 60, 120, 300, 600, 900},
	)
	if err != nil {
		return nil, fmt.Errorf("cloudrunner: register queue-to-start metric: %w", err)
	}
	mins, err := reg.RegisterCounterVec(
		"guild_cloud_runner_minutes_total",
		"Total billed cloud runner minutes by runner.",
		"runner",
	)
	if err != nil {
		return nil, fmt.Errorf("cloudrunner: register minutes metric: %w", err)
	}
	return &PrometheusMetrics{
		jobsTotal:    jobs,
		queueToStart: qts,
		minutesTotal: mins,
	}, nil
}

// IncJob increments guild_cloud_runner_jobs_total{runner,result}.
func (m *PrometheusMetrics) IncJob(runner, result string) {
	if m == nil || m.jobsTotal == nil {
		return
	}
	m.jobsTotal.With(runner, result).Inc()
}

// ObserveQueueToStart records one queue-to-start latency sample in seconds.
func (m *PrometheusMetrics) ObserveQueueToStart(seconds float64) {
	if m == nil || m.queueToStart == nil || seconds < 0 {
		return
	}
	m.queueToStart.Observe(seconds)
}

// AddMinutes adds billed cloud runner minutes to guild_cloud_runner_minutes_total{runner}.
func (m *PrometheusMetrics) AddMinutes(runner string, minutes int64) {
	if m == nil || m.minutesTotal == nil || minutes <= 0 {
		return
	}
	m.minutesTotal.With(runner).Add(float64(minutes))
}

type nopMetrics struct{}

func (nopMetrics) IncJob(string, string)       {}
func (nopMetrics) ObserveQueueToStart(float64) {}
func (nopMetrics) AddMinutes(string, int64)    {}
