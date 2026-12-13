package wall

import (
	"context"
	"log/slog"
	"net/netip"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/handover"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
)

// PolicyChecker authorizes wall administration RPCs via internal/policy without wall reading
// role_grant directly (AGENTS.md §4, Dev Plan §1). Satisfied directly by *policy.Engine.
type PolicyChecker interface {
	Allow(ctx context.Context, memberID, permission, scope string) (bool, error)
}

// WindowSettingsReader reads the typed `buildq.exclusive_window` hub setting without wall reading
// table `hub_setting` directly (AGENTS.md §4, Dev Plan §1).
type WindowSettingsReader interface {
	ExclusiveWindow(ctx context.Context) (settings.ExclusiveWindow, error)
}

// SettingsRegistryWindowReader adapts *settings.Registry using settings.Get[settings.ExclusiveWindow].
type SettingsRegistryWindowReader struct {
	Registry *settings.Registry
}

// ExclusiveWindow reads `buildq.exclusive_window` through the canonical generic settings.Get[T].
func (r SettingsRegistryWindowReader) ExclusiveWindow(ctx context.Context) (settings.ExclusiveWindow, error) {
	if r.Registry == nil {
		return settings.DefaultExclusiveWindow(), nil
	}
	return settings.Get[settings.ExclusiveWindow](ctx, r.Registry, settings.KeyExclusiveWindow)
}

// BuildQueueReader provides active build jobs, queue status, and live running-job log ranges.
// Satisfied directly by *buildq.Queue.
type BuildQueueReader interface {
	ListQueue(ctx context.Context, opts buildq.ListOptions) ([]*buildq.Job, buildq.QueueStatus, error)
	GetJobLog(ctx context.Context, jobID string, offset, length int64) (data []byte, total int64, complete bool, err error)
}

// WindowStatusReader reports live exclusive-window state including manual "Run heavy jobs now".
// Satisfied directly by *buildq.ExclusiveWindowController and buildq.WindowController.
type WindowStatusReader interface {
	WindowState() buildq.WindowState
}

// StreamHub is the subset of *stream.Hub used by wall for publishing throttled updates,
// pushing immediate mode/scope resyncs, and disconnecting revoked walls with close code 4003.
// Satisfied directly by *stream.Hub.
type StreamHub interface {
	PublishEvent(ctx context.Context, topic string, ev *v1.Event) (int64, error)
	RevokeDevice(ctx context.Context, deviceID string) error
	ResyncWall(ctx context.Context, wallID string) error
}

// TokenVerifier verifies a member Bearer token when PairWall is invoked over AuthService with
// an Authorization header. Satisfied directly by *identity.Service.
type TokenVerifier interface {
	VerifyAccessToken(ctx context.Context, rawToken string) (identity.Session, error)
}

// AuditSink records hash-chained audit entries. Use NewAuditLogSink(*audit.Log) for production
// atomic AppendTx integration.
type AuditSink interface {
	Record(ctx context.Context, entry audit.Entry) error
}

// TxAuditSink is an optional extension of AuditSink allowing audit records to commit inside the
// same SQLite transaction as wall_device mutations.
type TxAuditSink interface {
	AuditSink
	RecordTx(ctx context.Context, w *store.Writer, entry audit.Entry) error
}

// AlertEvent is the minimal alert payload routed exclusively through AlertRaiser (`alerts.Service`),
// never written directly to SQLite table `alert` (WP-182 boundary rule).
type AlertEvent struct {
	Kind      string
	Severity  string
	DedupeKey string
	Subject   string
	Detail    map[string]any
}

// AlertRaiser optionally routes operational wall alerts through internal/alerts.
type AlertRaiser interface {
	Raise(ctx context.Context, ev AlertEvent) error
}

// TextFilter scrubs API keys, tokens, internal hostnames, and internal IPs before text leaves
// guildd (Master Plan C33 & C34). Satisfied directly by *feishu.OutputFilter.
type TextFilter interface {
	FilterText(s string) string
}

// auditLogSink adapts *audit.Log onto TxAuditSink.
type auditLogSink struct {
	log *audit.Log
}

// NewAuditLogSink adapts *audit.Log onto TxAuditSink.
func NewAuditLogSink(al *audit.Log) TxAuditSink {
	if al == nil {
		return nil
	}
	return &auditLogSink{log: al}
}

func (a *auditLogSink) Record(ctx context.Context, entry audit.Entry) error {
	_, err := a.log.Append(ctx, entry)
	return err
}

func (a *auditLogSink) RecordTx(ctx context.Context, w *store.Writer, entry audit.Entry) error {
	_, err := a.log.AppendTx(ctx, w, entry)
	return err
}

// Config configures operational parameters for wall.Service.
type Config struct {
	Caps             limits.Caps    // hub profile caps (default lean / 8 GB baseline)
	HubWebWallURL    string         // hub web wall URL included in wall.pair.onHub guidance
	HubLocalIPs      []netip.Addr   // hub's own Tailscale / local IPs for wall_on_hub detection
	Location         *time.Location // hub local time zone for ambient_start & exclusive window
	AmbientEnd       string         // HH:MM hub local when daily ambient returns to configured mode (default 04:00)
	PairingCodeTTL   time.Duration  // default 10 min
	RevokedRetention time.Duration  // default 30 days
	OfflineAfter     time.Duration  // default 2 min
	PublishInterval  time.Duration  // default 250 ms (<= 4 updates/s)
	MaxUpdatesPerSec int            // default 4
	PreviewInterval  time.Duration  // default 1 s (1 fps)
	DisableAutoHook  bool           // if true, do not auto-attach Store.OnCommit trigger
}

// Deps holds injected collaborators for wall.Service.
type Deps struct {
	Store        *store.Store
	Settings     *settings.Registry   // convenience: wrapped in SettingsRegistryWindowReader if SettingsPort is nil
	SettingsPort WindowSettingsReader // optional override
	BuildQueue   BuildQueueReader     // *buildq.Queue
	WindowStatus WindowStatusReader   // *buildq.ExclusiveWindowController
	Stream       StreamHub            // *stream.Hub
	Policy       PolicyChecker        // *policy.Engine
	Audit        AuditSink            // or AuditLog
	AuditLog     *audit.Log           // convenience: wrapped in NewAuditLogSink if Audit is nil
	Alerts       AlertRaiser          // optional alerts.Service port
	Tokens       TokenVerifier        // optional *identity.Service for AuthService.PairWall bearer header
	OutputFilter TextFilter           // defaults to feishu.NewOutputFilter(nil)
	Logger       *slog.Logger
	Now          func() time.Time
}

// Compile-time port satisfaction checks for peer packages.
var (
	_ PolicyChecker           = (*policy.Engine)(nil)
	_ BuildQueueReader        = (*buildq.Queue)(nil)
	_ WindowStatusReader      = (*buildq.ExclusiveWindowController)(nil)
	_ StreamHub               = (*stream.Hub)(nil)
	_ TokenVerifier           = (*identity.Service)(nil)
	_ TextFilter              = (*feishu.OutputFilter)(nil)
	_ handover.WallPort       = (*Service)(nil)
	_ identity.WallPairer     = (*AuthPairer)(nil)
	_ api.WallTokenVerifier   = (*APIWallVerifier)(nil)
	_ stream.WallVerifier     = (*StreamWallVerifier)(nil)
	_ stream.SnapshotProvider = (*StreamSnapshotProvider)(nil)
	_ stream.EventShaper      = (*StreamEventShaper)(nil)
)
