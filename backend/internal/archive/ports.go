package archive

import (
	"context"
	"log/slog"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/archive/remote"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/locks"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/reports"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// AuditEvent is one non-secret audit record emitted by internal/archive.
type AuditEvent struct {
	Actor   string
	Action  string
	Target  string
	Details map[string]any
}

// AuditSink records stage archive audit events.
type AuditSink interface {
	Record(ctx context.Context, ev AuditEvent) error
}

// TxAuditSink appends audit entries atomically inside a store.Writer transaction.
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

// RemotePusher integrates internal/archive with WP-189's internal/archive/remote.Service.
// `*remote.Service` implements RemotePusher directly.
type RemotePusher interface {
	Get(ctx context.Context) (*remote.Remote, error)
	MarkArchiveCommit(ctx context.Context, projectID string, commitAt time.Time) error
	PushProject(ctx context.Context, in remote.PushProjectInput) (remote.PushResult, error)
	PushAll(ctx context.Context) ([]remote.PushResult, error)
	CheckLag(ctx context.Context) (remote.LagReport, error)
}

var _ RemotePusher = (*remote.Service)(nil)

// FeishuDocExporter creates a Feishu cloud document from a scrubbed FeishuDocExportPayload
// when invoked by the outbox executor for `feishu.doc.create`.
type FeishuDocExporter interface {
	CreateFeishuDoc(ctx context.Context, payload FeishuDocExportPayload, idemKey string) (docURL string, err error)
}

// FeishuDocExporterFunc adapts a function to FeishuDocExporter.
type FeishuDocExporterFunc func(ctx context.Context, payload FeishuDocExportPayload, idemKey string) (string, error)

// CreateFeishuDoc calls f(ctx, payload, idemKey).
func (f FeishuDocExporterFunc) CreateFeishuDoc(ctx context.Context, payload FeishuDocExportPayload, idemKey string) (string, error) {
	return f(ctx, payload, idemKey)
}

// TokenVerifier validates Bearer access tokens when Handler is invoked without api auth middleware.
type TokenVerifier interface {
	VerifyAccessToken(ctx context.Context, token string) (identity.Session, error)
}

// ScheduleRegistrar matches *scheduler.Scheduler.RegisterHandler.
type ScheduleRegistrar interface {
	RegisterHandler(name string, h scheduler.Handler) error
}

// Config configures the stage archive Service.
type Config struct {
	// HubRoot is the hub data directory ($GH). Optional when ArchiveDir is set.
	HubRoot string
	// ArchiveDir overrides $GH/archive (local bare Git stage archive repositories).
	ArchiveDir string
	// GitBin overrides the git executable path (defaults to "git").
	GitBin string

	// Store is the hub SQLite store (required).
	Store *store.Store
	// Blobs is the content-addressed blob store (required for documents and snapshot tarballs).
	Blobs *blob.Store

	// Remote pushes `$GH/archive/<project>.git` to the configured Git archive remote (WP-189).
	// Optional: when nil or unconfigured, archives remain local with status "No archive remote configured".
	Remote RemotePusher
	// Outbox queues Feishu Doc exports (`feishu.doc.create`) and Git archive pushes (`git.archive_push`).
	Outbox *outbox.Engine
	// Locks acquires per-project `archive:<project>` locks during archive commits and pushes (Master Plan C18, C22).
	Locks *locks.Manager
	// Policy enforces RBAC on all ArchiveService and P6 release notes operations.
	Policy *policy.Engine
	// Audit records hash-chained audit rows (typically NewAuditSink(auditLog)).
	Audit AuditSink
	// Filter scrubs outbound Feishu Doc exports and reporter inputs (defaults to feishu.NewOutputFilter(nil)).
	Filter *feishu.OutputFilter
	// Reporter invokes the Hermes `reporter` profile for P6 release notes drafts (zero sender identity).
	Reporter reports.ReporterRunner
	// FeishuDocExporter optionally binds the outbox executor for `feishu.doc.create`.
	FeishuDocExporter FeishuDocExporter
	// Verifier verifies Bearer access tokens if api auth middleware is not mounted ahead of Handler.
	Verifier TokenVerifier
	// Idempotency optionally caches Connect RPC mutation responses keyed by idempotency_key.
	Idempotency *api.IdempotencyStore

	// ReleaseNotesTokenCap overrides the output token cap for P6 release notes reporter drafts (default 2000).
	ReleaseNotesTokenCap int

	// Now provides wall-clock timestamps (defaults to time.Now).
	Now func() time.Time
	// Logger defaults to slog.New(slog.DiscardHandler).
	Logger *slog.Logger
}
