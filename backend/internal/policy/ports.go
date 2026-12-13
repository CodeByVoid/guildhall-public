package policy

import (
	"context"

	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// AuditSink records audit entries for policy reloads, updates, and denials.
// Implemented by internal/audit (WP-018) via an adapter so internal/policy stays decoupled.
type AuditSink interface {
	Record(ctx context.Context, ev AuditEvent) error
}

// TxAuditSink is an optional extension of AuditSink allowing atomic recording inside a store
// writer transaction alongside policy_version updates (Master Plan C11, ADR 0045).
type TxAuditSink interface {
	AuditSink
	RecordTx(ctx context.Context, w *store.Writer, ev AuditEvent) error
}

// AuditEvent is one audit record produced by policy. Secret values never appear in Detail.
type AuditEvent struct {
	Action string
	Actor  string
	Target string
	Detail map[string]any
}

// SettingsReader reads typed hub settings owned by internal/settings (Dev Plan §1).
// internal/policy NEVER reads table hub_setting directly.
type SettingsReader interface {
	GetJSON(ctx context.Context, key string) (valueJSON string, version int64, ok bool, err error)
}

// Publisher publishes stream events (e.g. policy.updated on topic "hub") when wired to internal/stream.
type Publisher interface {
	Publish(ctx context.Context, topic, event string, payload any) error
}

// MetricsRecorder records guildhall_policy_decisions_total{action,decision} (Master Plan C7).
type MetricsRecorder interface {
	IncDecision(action, decision string)
}

// DepartmentProjectsResolver resolves which project IDs belong to a Feishu department_id for
// dept_lead scope expansion (R29, WP-180, ADR 0125). When omitted on Options, LoadActor inspects
// SQLite (using project.department_id if present, otherwise falling back to project_member JOIN member).
type DepartmentProjectsResolver interface {
	ProjectsInDepartment(ctx context.Context, departmentID string) ([]string, error)
}

// DepartmentProjectsFunc adapts a function onto DepartmentProjectsResolver.
type DepartmentProjectsFunc func(ctx context.Context, departmentID string) ([]string, error)

func (f DepartmentProjectsFunc) ProjectsInDepartment(ctx context.Context, departmentID string) ([]string, error) {
	return f(ctx, departmentID)
}

type nopAuditSink struct{}

func (nopAuditSink) Record(context.Context, AuditEvent) error { return nil }

type nopSettingsReader struct{}

func (nopSettingsReader) GetJSON(context.Context, string) (string, int64, bool, error) {
	return "", 0, false, nil
}

type nopPublisher struct{}

func (nopPublisher) Publish(context.Context, string, string, any) error { return nil }

type nopMetricsRecorder struct{}

func (nopMetricsRecorder) IncDecision(string, string) {}
