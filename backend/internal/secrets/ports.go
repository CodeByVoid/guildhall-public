package secrets

import "context"

// KeychainProvider loads the 32-byte hub master key from a platform keychain (or test double).
// Implementations must return an error wrapping ErrKeychainLocked when the keychain is locked or
// unavailable so Store can enter degraded "secrets locked" mode.
type KeychainProvider interface {
	LoadMasterKey(ctx context.Context) ([]byte, error)
}

// AlertSink raises an alert when the secrets store enters degraded "secrets locked" mode.
// Only internal/alerts creates alert rows (WP-182 implements this port).
type AlertSink interface {
	Raise(ctx context.Context, a Alert) error
}

// Alert is an alert request emitted by secrets.
type Alert struct {
	Kind      string // e.g. "secrets_locked"
	Severity  string // "info" | "warning" | "critical"
	Subject   string
	DedupeKey string
	Detail    map[string]any
}

// AuditSink records security-relevant secrets lifecycle events (e.g. unlock) without secret values.
type AuditSink interface {
	Record(ctx context.Context, ev AuditEvent) error
}

// AuditEvent is one audit entry emitted by secrets. Details never contain secret values.
type AuditEvent struct {
	Actor   string
	Action  string
	Target  string
	Details map[string]any
}

type nopAlertSink struct{}

func (nopAlertSink) Raise(context.Context, Alert) error { return nil }

type nopAuditSink struct{}

func (nopAuditSink) Record(context.Context, AuditEvent) error { return nil }
