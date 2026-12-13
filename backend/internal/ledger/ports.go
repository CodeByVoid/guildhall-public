package ledger

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// AuditEvent is one audit record produced by internal/ledger.
type AuditEvent struct {
	Actor   string
	Action  string
	Target  string
	Details map[string]any
}

// TxAuditSink appends a hash-chained audit row inside an existing store write transaction.
type TxAuditSink interface {
	AppendTx(ctx context.Context, w *store.Writer, ev AuditEvent) error
}

// AuditLogAdapter adapts *audit.Log onto TxAuditSink.
type AuditLogAdapter struct {
	log *audit.Log
}

// NewAuditLogAdapter wraps log for atomic transaction-scoped audit recording.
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

// RoleResolver loads a member's V6-1 role grants for team ledger, budget, and kill-switch checks.
// *identity.Service implements this interface directly.
type RoleResolver interface {
	RolesOf(ctx context.Context, memberID string) ([]identity.RoleGrant, error)
}

// TokenVerifier verifies a Bearer access token for Connect RPC handlers.
// *identity.Service implements this interface directly.
type TokenVerifier interface {
	VerifyAccessToken(ctx context.Context, rawToken string) (identity.Session, error)
}

// Publisher broadcasts events onto stream topics (e.g. `hub`).
// *stream.Hub implements this interface directly.
type Publisher interface {
	Publish(ctx context.Context, topic, event string, payload any) error
}

// BlobWriter stores exported CSV ledger artifacts in the content-addressed blob store.
// *blob.Store implements this interface directly.
type BlobWriter interface {
	Put(ctx context.Context, r io.Reader, opts blob.PutOptions) (blob.Meta, error)
}

// KillSwitchHook is invoked after the kill switch changes so turns.Scheduler, buildq.Queue,
// and hubstatus can react immediately.
type KillSwitchHook func(ctx context.Context, st KillSwitchStatus)

// Metrics observes ledger bucket writes (Master Plan C26: `guild_ledger_buckets_written_total`).
type Metrics interface {
	IncBucketsWritten()
}

type registryMetrics struct {
	bucketsWritten *metrics.Counter
}

// NewMetrics registers the C26 ledger metric `guild_ledger_buckets_written_total` on reg.
func NewMetrics(reg *metrics.Registry) (Metrics, error) {
	if reg == nil {
		return nil, errors.New("ledger: metrics registry is nil")
	}
	c, err := reg.RegisterCounter(
		"guild_ledger_buckets_written_total",
		"Total 5-minute usage ledger buckets written or updated.",
	)
	if err != nil {
		return nil, fmt.Errorf("ledger: register guild_ledger_buckets_written_total: %w", err)
	}
	return &registryMetrics{bucketsWritten: c}, nil
}

func (m *registryMetrics) IncBucketsWritten() {
	m.bucketsWritten.Inc()
}

// Options configures a ledger Service.
type Options struct {
	Audit               TxAuditSink
	AuditLog            *audit.Log // convenience: automatically wrapped when Audit is nil
	Roles               RoleResolver
	Verifier            TokenVerifier
	Publisher           Publisher
	Blobs               BlobWriter
	Metrics             Metrics
	OnKillSwitchChanged KillSwitchHook
	BucketMinutes       int              // defaults to 5 (Master Plan C26 `ledger.bucket_min`)
	Now                 func() time.Time // defaults to time.Now
	Logger              *slog.Logger
}
