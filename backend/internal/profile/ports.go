package profile

import "context"

// AuditSink appends an audit row. The audit chain of WP-018 (internal/audit) implements it.
type AuditSink interface {
	Record(ctx context.Context, ev AuditEvent) error
}

// AuditEvent is one audit row as profile writes it.
type AuditEvent struct {
	Action string         // e.g. "hub.profile_refused", "setting.changed"
	Actor  string         // member id, or "system" for start-up decisions
	Detail map[string]any // canonical-JSON detail
}

// AlertSink raises an alert. Only internal/alerts creates alert rows (WP-182 implements this port).
type AlertSink interface {
	Raise(ctx context.Context, a Alert) error
}

// Alert is an alert request.
type Alert struct {
	Kind      string // e.g. "hub_profile_refused"
	Severity  string // "info" | "warning" | "critical"
	DedupeKey string
	Detail    map[string]any
}

// Publisher publishes an event on a stream topic. The stream hub of WP-016 implements it.
type Publisher interface {
	Publish(ctx context.Context, topic, event string, payload any) error
}

// ConfigWriter stores a guildd.yaml value through the ops repository flow (WP-013 config).
type ConfigWriter interface {
	SetValue(ctx context.Context, key, value string) error
}
