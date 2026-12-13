package nodes

import (
	"context"
	"io"
	"log/slog"
	"os"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// SecretStore persists encrypted Hub Node CA and server private keys via internal/secrets.
// *secrets.Store implements this interface directly.
type SecretStore interface {
	Put(ctx context.Context, ref string, val secrets.Secret) error
	Get(ctx context.Context, ref string) (secrets.Secret, error)
	Exists(ref string) (bool, error)
}

// BlobStore stores streamed job logs and build artifacts and serves patch/input blobs.
// *blob.Store implements this interface directly.
type BlobStore interface {
	Put(ctx context.Context, r io.Reader, opts blob.PutOptions) (blob.Meta, error)
	OpenFile(ctx context.Context, digest string) (*os.File, blob.Meta, error)
	Stat(ctx context.Context, digest string) (blob.Meta, error)
}

// AuditEvent is one audit entry emitted by nodes. Details NEVER contain private keys or tokens.
type AuditEvent struct {
	Actor   string
	Action  string
	Target  string
	Details map[string]any
}

// AuditSink records node lifecycle audit events outside a transaction.
type AuditSink interface {
	Record(ctx context.Context, ev AuditEvent) error
}

// TxAuditSink records node lifecycle audit events atomically inside a store write transaction.
type TxAuditSink interface {
	RecordTx(ctx context.Context, w *store.Writer, ev AuditEvent) error
}

// AuditLogAdapter bridges *audit.Log to AuditSink and TxAuditSink.
type AuditLogAdapter struct {
	Log *audit.Log
}

// Record writes one audit row in its own transaction.
func (a AuditLogAdapter) Record(ctx context.Context, ev AuditEvent) error {
	if a.Log == nil {
		return nil
	}
	actor := ev.Actor
	if actor == "" {
		actor = "system"
	}
	_, err := a.Log.Append(ctx, audit.Entry{
		Actor:   actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Details,
	})
	return err
}

// RecordTx writes one audit row inside an existing store write transaction.
func (a AuditLogAdapter) RecordTx(ctx context.Context, w *store.Writer, ev AuditEvent) error {
	if a.Log == nil {
		return nil
	}
	actor := ev.Actor
	if actor == "" {
		actor = "system"
	}
	_, err := a.Log.AppendTx(ctx, w, audit.Entry{
		Actor:   actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Details,
	})
	return err
}

// Alert is a V6 operational alert raised by nodes (Dev Plan §20.18, WP-115 step 6).
// Only internal/alerts creates alert rows (Dev Plan §1 boundary; wired in WP-182).
type Alert struct {
	Kind       string         // e.g. "node_offline", "node_unhealthy"
	Severity   string         // "info" | "warning" | "critical"
	Source     string         // "nodes"
	SubjectRef string         // node ID
	TitleKey   string         // e.g. "alert.node_offline.title"
	DedupeKey  string         // e.g. "node_offline:<node_id>"
	Params     map[string]any // template parameters and NodesHealthSummary
}

// AlertRaiser delivers node health/offline alerts to internal/alerts (WP-182).
type AlertRaiser interface {
	Raise(ctx context.Context, alert Alert) error
}

// AlertResolver is an optional extension implemented by alert sinks that support automatic
// system resolution when a node returns online or its health condition clears (§20.18).
type AlertResolver interface {
	Resolve(ctx context.Context, dedupeKey, resolvedBy string) error
}

// AlertRaiserFunc adapts a plain function to AlertRaiser.
type AlertRaiserFunc func(ctx context.Context, alert Alert) error

// Raise calls f(ctx, alert).
func (f AlertRaiserFunc) Raise(ctx context.Context, alert Alert) error { return f(ctx, alert) }

// JobCallbacks delivers remote build-job lifecycle events from nodes back to buildq (or tests).
// Every method is optional when using JobCallbackFuncs; a nil JobCallbacks is safe.
type JobCallbacks interface {
	OnJobAccepted(ctx context.Context, jobID, nodeID string) error
	OnJobDeclined(ctx context.Context, jobID, nodeID, reason string) error
	OnJobProgress(ctx context.Context, jobID, nodeID string, phase v1.JobPhase, percent *int32, label string) error
	OnJobLog(ctx context.Context, jobID, nodeID string, seq int64, stream v1.LogStream, data []byte) error
	OnJobResult(ctx context.Context, jobID, nodeID string, res *v1.JobResult, logBlobSHA256 string, late bool) error
	// OnJobInterrupted fires when a job's node stays offline > 120 s or is revoked.
	// Nodes NEVER auto-replay interrupted jobs (AGENTS.md §3, Dev Plan §20.9).
	OnJobInterrupted(ctx context.Context, jobID, nodeID, reason string) error
}

// JobCallbackFuncs provides convenient nil-safe function fields implementing JobCallbacks.
type JobCallbackFuncs struct {
	Accepted    func(ctx context.Context, jobID, nodeID string) error
	Declined    func(ctx context.Context, jobID, nodeID, reason string) error
	Progress    func(ctx context.Context, jobID, nodeID string, phase v1.JobPhase, percent *int32, label string) error
	Log         func(ctx context.Context, jobID, nodeID string, seq int64, stream v1.LogStream, data []byte) error
	Result      func(ctx context.Context, jobID, nodeID string, res *v1.JobResult, logBlobSHA256 string, late bool) error
	Interrupted func(ctx context.Context, jobID, nodeID, reason string) error
}

func (f JobCallbackFuncs) OnJobAccepted(ctx context.Context, jobID, nodeID string) error {
	if f.Accepted != nil {
		return f.Accepted(ctx, jobID, nodeID)
	}
	return nil
}

func (f JobCallbackFuncs) OnJobDeclined(ctx context.Context, jobID, nodeID, reason string) error {
	if f.Declined != nil {
		return f.Declined(ctx, jobID, nodeID, reason)
	}
	return nil
}

func (f JobCallbackFuncs) OnJobProgress(ctx context.Context, jobID, nodeID string, phase v1.JobPhase, percent *int32, label string) error {
	if f.Progress != nil {
		return f.Progress(ctx, jobID, nodeID, phase, percent, label)
	}
	return nil
}

func (f JobCallbackFuncs) OnJobLog(ctx context.Context, jobID, nodeID string, seq int64, stream v1.LogStream, data []byte) error {
	if f.Log != nil {
		return f.Log(ctx, jobID, nodeID, seq, stream, data)
	}
	return nil
}

func (f JobCallbackFuncs) OnJobResult(ctx context.Context, jobID, nodeID string, res *v1.JobResult, logBlobSHA256 string, late bool) error {
	if f.Result != nil {
		return f.Result(ctx, jobID, nodeID, res, logBlobSHA256, late)
	}
	return nil
}

func (f JobCallbackFuncs) OnJobInterrupted(ctx context.Context, jobID, nodeID, reason string) error {
	if f.Interrupted != nil {
		return f.Interrupted(ctx, jobID, nodeID, reason)
	}
	return nil
}

// PinnedJobCounter reports how many currently queued jobs are pinned/routed to nodeID.
// When nil, Manager queries SQLite build_job directly for state='Queued' AND (node_id=? OR route='node:'||?).
type PinnedJobCounter interface {
	QueuedJobsForNode(ctx context.Context, nodeID string) (int, error)
}

// PinnedJobStats summarizes queued jobs waiting on a node, including whether any high-severity
// release/package/P0 job is blocked (WP-190, Dev Plan §20.18).
type PinnedJobStats struct {
	Total       int
	HasCritical bool
}

// PinnedJobInspector is an optional extension of PinnedJobCounter that also reports whether a
// release, package, or P0 job is waiting so `node_offline` escalates from warning to critical.
type PinnedJobInspector interface {
	InspectQueuedJobsForNode(ctx context.Context, nodeID string) (PinnedJobStats, error)
}

// PinnedJobCounterFunc adapts a function to PinnedJobCounter.
type PinnedJobCounterFunc func(ctx context.Context, nodeID string) (int, error)

// QueuedJobsForNode calls f(ctx, nodeID).
func (f PinnedJobCounterFunc) QueuedJobsForNode(ctx context.Context, nodeID string) (int, error) {
	return f(ctx, nodeID)
}

// PinnedJobInspectorFunc adapts a function to both PinnedJobCounter and PinnedJobInspector.
type PinnedJobInspectorFunc func(ctx context.Context, nodeID string) (PinnedJobStats, error)

// InspectQueuedJobsForNode calls f(ctx, nodeID).
func (f PinnedJobInspectorFunc) InspectQueuedJobsForNode(ctx context.Context, nodeID string) (PinnedJobStats, error) {
	return f(ctx, nodeID)
}

// QueuedJobsForNode returns Total from f(ctx, nodeID).
func (f PinnedJobInspectorFunc) QueuedJobsForNode(ctx context.Context, nodeID string) (int, error) {
	st, err := f(ctx, nodeID)
	return st.Total, err
}

// RepoResolver resolves a repository ID to its bare git repository directory on disk.
// When nil, Manager falls back to querying SQLite repository.bare_path.
type RepoResolver interface {
	BarePath(ctx context.Context, repoID string) (string, error)
}

// RepoResolverFunc adapts a function to RepoResolver.
type RepoResolverFunc func(ctx context.Context, repoID string) (string, error)

// BarePath calls f(ctx, repoID).
func (f RepoResolverFunc) BarePath(ctx context.Context, repoID string) (string, error) {
	return f(ctx, repoID)
}

// RoleChecker checks member roles for AdminService build-node mutations (Dev Plan §1 boundary:
// nodes never reads role_grant directly).
type RoleChecker interface {
	HasRole(ctx context.Context, memberID string, role identity.Role, scope string) (bool, error)
}

// PeerChecker performs optional transport-level peer verification (e.g. Tailscale CGNAT range +
// LocalAPI whois `tag:guild-node` check per Dev Plan §20.3).
type PeerChecker interface {
	CheckPeer(ctx context.Context, remoteAddr string) error
}

// Deps supplies all dependencies for Manager. Store and Secrets are required; all other ports are
// nil-safe with sensible defaults.
type Deps struct {
	Store            *store.Store
	Secrets          SecretStore
	Blobs            BlobStore
	Audit            AuditSink
	Alerts           AlertRaiser
	Jobs             JobCallbacks
	PinnedJobCounter PinnedJobCounter
	Repos            RepoResolver
	Roles            RoleChecker
	PeerChecker      PeerChecker
	Logger           *slog.Logger
	Now              func() time.Time
}

type nopAuditSink struct{}

func (nopAuditSink) Record(context.Context, AuditEvent) error { return nil }

type nopAlertRaiser struct{}

func (nopAlertRaiser) Raise(context.Context, Alert) error { return nil }
