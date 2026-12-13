package diagnostics

import (
	"context"
	"log/slog"
	"os"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// AlertOccurrence is the canonical alert payload raised when a crash spike occurs
// (Dev Plan §3.14 `client_error_spike`, Master Plan C24).
// internal/diagnostics NEVER writes the SQLite `alert` table directly (AGENTS.md §4).
type AlertOccurrence struct {
	Kind       string         // "client_error_spike"
	Severity   string         // "warning"
	Source     string         // "diagnostics"
	SubjectRef string         // "stack_hash:<hash>"
	TitleKey   string         // "alert.kind.client_error_spike"
	DedupeKey  string         // "client_error_spike:<stack_hash>"
	Detail     map[string]any // non-secret structured summary (never stack text or tokens)
}

// AlertRaiser delivers spike alerts to internal/alerts (wired in guildd).
type AlertRaiser interface {
	Raise(ctx context.Context, occ AlertOccurrence) error
}

// AlertRaiserFunc adapts a plain function onto AlertRaiser.
type AlertRaiserFunc func(ctx context.Context, occ AlertOccurrence) error

// Raise implements AlertRaiser.
func (f AlertRaiserFunc) Raise(ctx context.Context, occ AlertOccurrence) error {
	if f == nil {
		return nil
	}
	return f(ctx, occ)
}

// AuditEvent is one audit record produced by internal/diagnostics.
// Never contains stack text, message text, or credentials (Dev Plan §2.3.1, §3.15).
type AuditEvent struct {
	Actor   string
	Action  string
	Target  string
	Details map[string]any
}

// TxAuditSink appends a hash-chained audit row inside the store write transaction.
type TxAuditSink interface {
	AppendTx(ctx context.Context, w *store.Writer, ev AuditEvent) error
}

// AuditLogAdapter adapts *audit.Log onto TxAuditSink.
type AuditLogAdapter struct {
	log *audit.Log
}

// NewAuditLogAdapter wraps log so internal/diagnostics writes hash-chained audit rows atomically.
func NewAuditLogAdapter(log *audit.Log) TxAuditSink {
	if log == nil {
		return nil
	}
	return &AuditLogAdapter{log: log}
}

// AppendTx implements TxAuditSink.
func (a *AuditLogAdapter) AppendTx(ctx context.Context, w *store.Writer, ev AuditEvent) error {
	_, err := a.log.AppendTx(ctx, w, audit.Entry{
		Actor:   ev.Actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Details,
	})
	return err
}

// Publisher broadcasts stream events (such as `diagnostics.changed` on `me:<member_id>`).
// *stream.Hub implements this interface directly.
type Publisher interface {
	Publish(ctx context.Context, topic, event string, payload any) error
}

// RoleResolver loads a member's active V6-1 roles without querying `role_grant` directly (AGENTS.md §4).
// *identity.Service implements this interface directly.
type RoleResolver interface {
	RolesOf(ctx context.Context, memberID string) ([]identity.RoleGrant, error)
}

// TokenVerifier verifies Bearer access tokens for HTTP and standalone RPC handlers.
// *identity.Service implements this interface directly.
type TokenVerifier interface {
	VerifyAccessToken(ctx context.Context, rawToken string) (identity.Session, error)
}

// PrivacyChecker reports whether memberID must acknowledge the current privacy notice first.
type PrivacyChecker interface {
	NeedsPrivacyAck(ctx context.Context, memberID string) (bool, error)
}

// BlobStore validates, reads, and pins content-addressed blobs uploaded via PUT /blob.
// *blob.Store implements this interface directly.
type BlobStore interface {
	Stat(ctx context.Context, digest string) (blob.Meta, error)
	OpenFile(ctx context.Context, digest string) (*os.File, blob.Meta, error)
	AddRef(ctx context.Context, w *store.Writer, digest string) error
}

// SymbolFormat identifies a local symbol map artifact format produced by build/release jobs.
type SymbolFormat string

const (
	SymbolFormatDSYM      SymbolFormat = "dsym"
	SymbolFormatProGuard  SymbolFormat = "proguard"
	SymbolFormatPDB       SymbolFormat = "pdb"
	SymbolFormatSourceMap SymbolFormat = "sourcemap"
)

// SymbolArtifact holds raw bytes of one locally stored build symbol map for (Platform, Build).
type SymbolArtifact struct {
	Platform string
	Build    string
	Format   SymbolFormat
	Name     string
	Data     []byte
}

// SymbolStore resolves locally stored symbol maps by (platform, build).
// Implementations MUST be local-only (blob.Store, local artifact directory, or memory)
// and NEVER make outbound network requests (WP-186, Master Plan Part 23·A15).
type SymbolStore interface {
	LoadSymbols(ctx context.Context, platform, build string) ([]SymbolArtifact, error)
}

// Metrics optionally records diagnostics counters.
type Metrics interface {
	IncReportAccepted(platform, kind string, symbolicated bool)
	IncReportRejected(reason string)
	IncScrubbed()
	IncSpikeAlertRaised()
	IncPruned(count int64)
}

type nopMetrics struct{}

func (nopMetrics) IncReportAccepted(string, string, bool) {}
func (nopMetrics) IncReportRejected(string)               {}
func (nopMetrics) IncScrubbed()                           {}
func (nopMetrics) IncSpikeAlertRaised()                   {}
func (nopMetrics) IncPruned(int64)                        {}

// Options configures a diagnostics Service.
type Options struct {
	Settings *settings.Registry
	Roles    RoleResolver
	Verifier TokenVerifier
	Audit    TxAuditSink
	AuditLog *audit.Log // convenience: automatically wrapped with NewAuditLogAdapter when Audit is nil
	Pub      Publisher
	Alerts   AlertRaiser
	Symbols  SymbolStore
	Blobs    BlobStore
	Filter   *feishu.OutputFilter // optional; defaults to feishu.NewOutputFilter(nil)
	Metrics  Metrics

	// MaxBodyBytes optionally lowers the crash payload cap below MaxCrashBodyBytes (256 KiB).
	// Values <= 0 or > MaxCrashBodyBytes are clamped to MaxCrashBodyBytes.
	MaxBodyBytes int64

	// MaxReportsPerDevicePerHour optionally enforces Master Plan 23.15's per-device hourly cap
	// (e.g. 10 in guildd). 0 disables the per-device cap.
	MaxReportsPerDevicePerHour int

	// Spike detection knobs (zero values use §3.14 / WP-186 defaults: >= 20 reports or > 3 members in 1h).
	SpikeCountThreshold  int
	SpikeMemberThreshold int
	SpikeWindow          time.Duration
	SpikeDedupeWindow    time.Duration

	Now    func() time.Time
	Logger *slog.Logger
}
