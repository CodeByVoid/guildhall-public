package stream

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/coder/websocket"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream/reducers"
)

// Wire protocol constants (Dev Plan §2.4, §2.5; Master Plan C2).
const (
	// Subprotocol is the WebSocket subprotocol negotiated at `/stream`.
	Subprotocol = "guildhall.v1"

	// ProtocolVersion is the current stream wire protocol version.
	ProtocolVersion    int32 = 1
	MinProtocolVersion int32 = 1
	MaxProtocolVersion int32 = 1
)

// WebSocket application close codes (Master Plan C2).
const (
	CloseUnauthenticated websocket.StatusCode = 4001
	CloseDeviceRevoked   websocket.StatusCode = 4003
	CloseSlowConsumer    websocket.StatusCode = 4008
	CloseBadProtocol     websocket.StatusCode = 4009
	CloseShuttingDown    websocket.StatusCode = 4010
	CloseReplaced        websocket.StatusCode = 4011
)

// Default operational limits and timers from Dev Plan §2.4 & Master Plan C2.
// Per-profile caps (`StreamRingPerTopic`, `StreamSendBufferBytes`) always come from `limits.Caps`.
const (
	DefaultMaxReplayAge         = 24 * time.Hour
	DefaultMaxReplayEvents      = 50_000
	DefaultCoalesceWindow       = 50 * time.Millisecond
	DefaultCoalesceMaxEvents    = 256
	DefaultCoalesceMaxBytes     = 128 * 1024
	DefaultControlBufferBytes   = 16 * 1024
	DefaultPingInterval         = 25 * time.Second
	DefaultPingTimeout          = 60 * time.Second
	DefaultHelloTimeout         = 10 * time.Second
	DefaultWriteDeadline        = 10 * time.Second
	DefaultPresenceTTL          = 45 * time.Second
	DefaultTypingTTL            = 5 * time.Second
	DefaultTopicIdleDrop        = 60 * time.Second
	DefaultActivityMinInterval  = 60 * time.Second
	DefaultHubStatusMinInterval = 2 * time.Second
	DefaultHubStatusKeepalive   = 60 * time.Second
	DefaultSlowResyncWindow     = 60 * time.Second
	DefaultSlowResyncLimit      = 3
	DefaultMaxReadBytes         = 1 << 20 // 1 MiB max incoming ClientFrame
	LeanWarnRingEvents          = 200     // Master Plan C2: lean memory guard warn shrinks rings to 200
)

// DefaultCapabilities lists the v6 capability strings advertised in Welcome.capabilities
// (Dev Plan §2.5, Master Plan C35 CR7).
func DefaultCapabilities() []string {
	return []string{
		"roles_v6",
		"alerts",
		"on_duty",
		"members_admin",
		"handover",
		"two_person",
		"privacy_notice",
		"crash_reports_default_on",
		"my_diagnostics",
		"archive_remote",
		"backup_targets",
		"cloud_runners",
		"developer_accounts",
		"windows_signing_provider",
		"checklists",
		"emergency_actions",
		"hub_status_indicator",
		"queue_eta",
		"window_editor",
		"merge_queued",
		"wall_modes",
	}
}

// Subscriber identifies an authenticated WebSocket client (either a member device or a TV wall).
type Subscriber struct {
	IsWall       bool
	MemberID     string
	DeviceID     string
	RolesVersion int64
	ClientKind   identity.ClientKind
	AppVersion   string
	Language     string
	Wall         *v1.WallDevice
}

// AuthDecision is returned by Authorizer.CanSubscribe.
type AuthDecision struct {
	Allowed      bool
	MetadataOnly bool   // true for non-member admins subscribing to project:<id>
	Code         string // Connect code name on denial (default "permission_denied")
	Reason       string // canonical lower_snake reason from contracts/errors.md
	Message      string
}

// TokenVerifier verifies a member access token (implemented directly by *identity.Service).
type TokenVerifier interface {
	VerifyAccessToken(ctx context.Context, rawToken string) (identity.Session, error)
}

// WallSession describes a verified TV wall device connecting with a wall token.
type WallSession struct {
	WallID   string
	Device   *v1.WallDevice
	Language string
}

// WallVerifier optionally verifies TV wall tokens sent in Hello.access_token (WP-320).
type WallVerifier interface {
	VerifyWallToken(ctx context.Context, rawToken string) (WallSession, error)
}

// MemberWelcome carries the member-specific metadata included in the Welcome frame.
type MemberWelcome struct {
	Member       *v1.Member
	Privacy      *v1.PrivacyState
	Capabilities []string
	FeatureFlags map[string]bool
}

// WelcomeProvider loads Welcome metadata for an authenticated member session.
type WelcomeProvider interface {
	LoadWelcome(ctx context.Context, sess identity.Session) (MemberWelcome, error)
}

// Authorizer enforces per-topic subscription permissions and identifies admin connections
// (Master Plan C2, C7).
type Authorizer interface {
	CanSubscribe(ctx context.Context, sub Subscriber, topic string) (AuthDecision, error)
	IsAdmin(ctx context.Context, sub Subscriber) (bool, error)
}

// SnapshotRequest describes a topic snapshot requested by a subscribing connection.
type SnapshotRequest struct {
	Topic         string             // wire topic (e.g. "thread:thr_1", "me", "wall")
	InternalTopic string             // storage topic (e.g. "thread:thr_1", "me:mem_1", "wall")
	Kind          reducers.TopicKind // parsed topic kind
	Subscriber    Subscriber
	MetadataOnly  bool
	Reason        string // "", "too_old", or "compacted"
}

// SnapshotProvider builds a typed Snapshot for a topic at a consistent seq.
type SnapshotProvider interface {
	BuildSnapshot(ctx context.Context, req SnapshotRequest) (*v1.Snapshot, error)
}

// SnapshotFunc adapts a function to SnapshotProvider.
type SnapshotFunc func(ctx context.Context, req SnapshotRequest) (*v1.Snapshot, error)

// BuildSnapshot calls f(ctx, req).
func (f SnapshotFunc) BuildSnapshot(ctx context.Context, req SnapshotRequest) (*v1.Snapshot, error) {
	return f(ctx, req)
}

// EventShaper optionally transforms or drops an event for a specific subscriber before delivery
// (for example masking private thread titles on `buildq` or shaping `wall` events by mode).
// Returning (nil, false) drops the event for that subscriber.
type EventShaper interface {
	ShapeEvent(ctx context.Context, sub Subscriber, ev *v1.Event) (*v1.Event, bool)
}

// EventShaperFunc adapts a function to EventShaper.
type EventShaperFunc func(ctx context.Context, sub Subscriber, ev *v1.Event) (*v1.Event, bool)

// ShapeEvent calls f(ctx, sub, ev).
func (f EventShaperFunc) ShapeEvent(ctx context.Context, sub Subscriber, ev *v1.Event) (*v1.Event, bool) {
	return f(ctx, sub, ev)
}

// AffectsMeProvider computes HubStatus.affects_me for a specific member connection (Dev Plan §2.4).
type AffectsMeProvider interface {
	AffectsMe(ctx context.Context, memberID string, status *v1.HubStatus) []v1.DegradedKind
}

// AffectsMeFunc adapts a function to AffectsMeProvider.
type AffectsMeFunc func(ctx context.Context, memberID string, status *v1.HubStatus) []v1.DegradedKind

// AffectsMe calls f(ctx, memberID, status).
func (f AffectsMeFunc) AffectsMe(ctx context.Context, memberID string, status *v1.HubStatus) []v1.DegradedKind {
	return f(ctx, memberID, status)
}

// ActivitySink receives rate-limited foreground activity pings for the ledger (Master Plan C2, R38).
type ActivitySink interface {
	RecordActivity(ctx context.Context, memberID, deviceID string, focused, hadInputLast5Min bool) error
}

// AuditEvent is an audit entry emitted by stream (e.g. `auth.wall_connected`).
type AuditEvent struct {
	Action string
	Actor  string
	Target string
	Detail map[string]any
}

// AuditSink records stream audit events (only auth.wall_connected per Master Plan C2).
type AuditSink interface {
	Record(ctx context.Context, ev AuditEvent) error
}

// Metrics matches metrics.StreamRecorder (internal/metrics/base.go) verbatim.
type Metrics interface {
	SetConnections(n int)
	AddConnections(delta int)
	SetSubscriptions(n int)
	IncEventsPublished(n int)
	IncFrame(frameType string)
	IncResync(reason string)
	IncGap()
	ObserveFanout(d time.Duration)
}

// DetailedMetrics is an optional extension of Metrics for the additional C2/v6 stream metrics.
type DetailedMetrics interface {
	Metrics
	AddBytes(n int)
	ObserveSnapshot(d time.Duration)
	SetSendQueueMaxBytes(n int)
	IncHubStatusFrame()
	SetIndicatorReason(code string, active bool)
	IncAdminEvent(eventType string)
	SetWallConnections(mode string, n int)
}

// RegistryMetrics wraps a *metrics.Registry, implementing both Metrics and DetailedMetrics.
type RegistryMetrics struct {
	base            metrics.StreamRecorder
	bytesTotal      *metrics.Counter
	snapshotSec     *metrics.Histogram
	sendQueueBytes  *metrics.Gauge
	hubStatusFrames *metrics.Counter
	indicatorReason *metrics.GaugeVec
	adminEvents     *metrics.CounterVec
	wallConns       *metrics.GaugeVec
}

var _ DetailedMetrics = (*RegistryMetrics)(nil)

// NewRegistryMetrics registers the extra C2/v6 stream metrics on reg and returns a DetailedMetrics
// recorder backed by reg.Stream(). Safe to call once per *metrics.Registry.
func NewRegistryMetrics(reg *metrics.Registry) (*RegistryMetrics, error) {
	if reg == nil {
		return nil, nil
	}
	bytesTotal, err := reg.RegisterCounter("guildhall_stream_bytes_total", "Total outbound WebSocket frame bytes sent.")
	if err != nil {
		return nil, err
	}
	snapshotSec, err := reg.RegisterHistogram(
		"guildhall_stream_snapshot_seconds",
		"Duration of topic snapshot builds in seconds.",
		[]float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5},
	)
	if err != nil {
		return nil, err
	}
	sendQueueBytes, err := reg.RegisterGauge("guildhall_stream_send_queue_bytes", "High-water outbound send queue depth in bytes.")
	if err != nil {
		return nil, err
	}
	hubStatusFrames, err := reg.RegisterCounter("guildhall_stream_hubstatus_frames_total", "Total HubStatus frames sent.")
	if err != nil {
		return nil, err
	}
	indicatorReason, err := reg.RegisterGaugeVec("guildhall_hub_indicator_reasons", "Active global header degraded reasons (0 or 1).", "code")
	if err != nil {
		return nil, err
	}
	adminEvents, err := reg.RegisterCounterVec("guildhall_stream_admin_events_total", "Total admin events published on the hub topic by type.", "type")
	if err != nil {
		return nil, err
	}
	wallConns, err := reg.RegisterGaugeVec("guildhall_wall_connections", "Active TV wall WebSocket connections by mode.", "mode")
	if err != nil {
		return nil, err
	}
	return &RegistryMetrics{
		base:            reg.Stream(),
		bytesTotal:      bytesTotal,
		snapshotSec:     snapshotSec,
		sendQueueBytes:  sendQueueBytes,
		hubStatusFrames: hubStatusFrames,
		indicatorReason: indicatorReason,
		adminEvents:     adminEvents,
		wallConns:       wallConns,
	}, nil
}

func (m *RegistryMetrics) SetConnections(n int)          { m.base.SetConnections(n) }
func (m *RegistryMetrics) AddConnections(delta int)      { m.base.AddConnections(delta) }
func (m *RegistryMetrics) SetSubscriptions(n int)        { m.base.SetSubscriptions(n) }
func (m *RegistryMetrics) IncEventsPublished(n int)      { m.base.IncEventsPublished(n) }
func (m *RegistryMetrics) IncFrame(frameType string)     { m.base.IncFrame(frameType) }
func (m *RegistryMetrics) IncResync(reason string)       { m.base.IncResync(reason) }
func (m *RegistryMetrics) IncGap()                       { m.base.IncGap() }
func (m *RegistryMetrics) ObserveFanout(d time.Duration) { m.base.ObserveFanout(d) }
func (m *RegistryMetrics) AddBytes(n int) {
	if n > 0 {
		m.bytesTotal.Add(float64(n))
	}
}
func (m *RegistryMetrics) ObserveSnapshot(d time.Duration) { m.snapshotSec.Observe(d.Seconds()) }
func (m *RegistryMetrics) SetSendQueueMaxBytes(n int)      { m.sendQueueBytes.Set(float64(n)) }
func (m *RegistryMetrics) IncHubStatusFrame()              { m.hubStatusFrames.Inc() }
func (m *RegistryMetrics) SetIndicatorReason(code string, active bool) {
	if active {
		m.indicatorReason.With(code).Set(1)
	} else {
		m.indicatorReason.With(code).Set(0)
	}
}
func (m *RegistryMetrics) IncAdminEvent(eventType string) { m.adminEvents.With(eventType).Inc() }
func (m *RegistryMetrics) SetWallConnections(mode string, n int) {
	m.wallConns.With(mode).Set(float64(n))
}

// Config configures a stream Hub. Caps MUST be populated via limits.For or profile.Manager.Caps().
type Config struct {
	// BootID is the guildd boot ULID sent in Welcome.boot_id so clients detect restarts.
	BootID string

	// Caps supplies StreamRingPerTopic() and StreamSendBufferBytes() (single source of truth).
	Caps limits.Caps

	// Store is optional for pure unit tests, required for SQLite replay, Publish durability,
	// and built-in thread/project authorization lookups.
	Store *store.Store

	// DisableAutoOnCommit prevents New from automatically calling Store.OnCommit(h.OnCommit).
	DisableAutoOnCommit bool

	// Verifier verifies member access tokens during Hello (e.g. *identity.Service).
	Verifier TokenVerifier

	// WallVerifier optionally verifies wall tokens during Hello.
	WallVerifier WallVerifier

	// Welcome optionally populates Welcome.member, Welcome.privacy, capabilities, and feature flags.
	Welcome WelcomeProvider

	// Authorizer enforces subscription authorization and admin checks. When nil, every valid
	// non-wall topic is allowed for members (useful only in focused transport tests); production
	// callers should pass policy or NewRoleAuthorizer.
	Authorizer Authorizer

	// SnapshotProvider optionally provides snapshots for all topic kinds when no per-kind provider
	// is registered via RegisterSnapshotProvider.
	SnapshotProvider SnapshotProvider

	// EventShaper optionally shapes per-subscriber events (e.g. buildq private-thread redaction
	// or wall mode filtering).
	EventShaper EventShaper

	// InitialHubStatus is the starting HubStatus sent in Welcome until UpdateHubStatus is called.
	InitialHubStatus *v1.HubStatus

	// AffectsMe computes HubStatus.affects_me per member connection.
	AffectsMe AffectsMeProvider

	// Activity receives rate-limited ActivityPing updates for the ledger.
	Activity ActivitySink

	// Audit records wall first-connection audit events (`auth.wall_connected`).
	Audit AuditSink

	// Metrics receives stream metrics (compatible with *metrics.Registry.Stream() and *RegistryMetrics).
	Metrics Metrics

	// Logger defaults to slog.New(slog.DiscardHandler).
	Logger *slog.Logger

	// Capabilities overrides DefaultCapabilities() in Welcome.
	Capabilities []string

	// OriginPatterns configures allowed WebSocket Origin patterns (coder/websocket).
	// Empty defaults to InsecureSkipVerify=true when AllowAnyOrigin is true; if both are unset,
	// same-origin and non-browser clients (no Origin header) are accepted.
	OriginPatterns []string
	AllowAnyOrigin bool

	// Operational limits (zero values take profile-derived defaults from Master Plan C2).
	MaxConnections          int
	MaxSubscriptionsPerConn int
	SnapshotWorkers         int
	ControlBufferBytes      int
	MaxReplayAge            time.Duration
	MaxReplayEvents         int64
	CoalesceWindow          time.Duration
	CoalesceMaxEvents       int
	CoalesceMaxBytes        int
	PingInterval            time.Duration
	PingTimeout             time.Duration
	HelloTimeout            time.Duration
	WriteDeadline           time.Duration
	PresenceTTL             time.Duration
	TypingTTL               time.Duration
	TopicIdleDrop           time.Duration
	ActivityMinInterval     time.Duration
	HubStatusMinInterval    time.Duration
	HubStatusKeepalive      time.Duration
	SlowResyncWindow        time.Duration
	SlowResyncLimit         int

	// Now provides the clock for timestamps, replay age, presence/typing TTLs, and rate limits.
	Now func() time.Time
}

func (c Config) withDefaults() Config {
	if c.Caps.StreamRingPerTopic() == 0 || c.Caps.StreamSendBufferBytes() == 0 {
		// Fallback to lean (8 GB baseline, R46) only if zero Caps was passed.
		c.Caps = limits.For(limits.Lean, limits.DiskNormal)
	}
	if c.Logger == nil {
		c.Logger = slog.New(slog.DiscardHandler)
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if len(c.Capabilities) == 0 {
		c.Capabilities = DefaultCapabilities()
	} else {
		c.Capabilities = append([]string(nil), c.Capabilities...)
	}
	// Profile-derived operational defaults (Master Plan C2 Configuration table).
	if c.MaxConnections <= 0 {
		switch c.Caps.Name() {
		case limits.Plus:
			c.MaxConnections = 64
		case limits.Standard:
			c.MaxConnections = 48
		default:
			c.MaxConnections = 40
		}
	}
	if c.MaxSubscriptionsPerConn <= 0 {
		switch c.Caps.Name() {
		case limits.Lean:
			c.MaxSubscriptionsPerConn = 32
		default:
			c.MaxSubscriptionsPerConn = 64
		}
	}
	if c.SnapshotWorkers <= 0 {
		switch c.Caps.Name() {
		case limits.Plus:
			c.SnapshotWorkers = 8
		case limits.Standard:
			c.SnapshotWorkers = 4
		default:
			c.SnapshotWorkers = 2
		}
	}
	if c.ControlBufferBytes <= 0 {
		c.ControlBufferBytes = DefaultControlBufferBytes
	}
	if c.MaxReplayAge <= 0 {
		c.MaxReplayAge = DefaultMaxReplayAge
	}
	if c.MaxReplayEvents <= 0 {
		c.MaxReplayEvents = DefaultMaxReplayEvents
	}
	if c.CoalesceWindow <= 0 {
		c.CoalesceWindow = DefaultCoalesceWindow
	}
	if c.CoalesceMaxEvents <= 0 {
		c.CoalesceMaxEvents = DefaultCoalesceMaxEvents
	}
	if c.CoalesceMaxBytes <= 0 {
		c.CoalesceMaxBytes = DefaultCoalesceMaxBytes
	}
	if c.PingInterval <= 0 {
		c.PingInterval = DefaultPingInterval
	}
	if c.PingTimeout <= 0 {
		c.PingTimeout = DefaultPingTimeout
	}
	if c.HelloTimeout <= 0 {
		c.HelloTimeout = DefaultHelloTimeout
	}
	if c.WriteDeadline <= 0 {
		c.WriteDeadline = DefaultWriteDeadline
	}
	if c.PresenceTTL <= 0 {
		c.PresenceTTL = DefaultPresenceTTL
	}
	if c.TypingTTL <= 0 {
		c.TypingTTL = DefaultTypingTTL
	}
	if c.TopicIdleDrop <= 0 {
		c.TopicIdleDrop = DefaultTopicIdleDrop
	}
	if c.ActivityMinInterval <= 0 {
		c.ActivityMinInterval = DefaultActivityMinInterval
	}
	if c.HubStatusMinInterval <= 0 {
		c.HubStatusMinInterval = DefaultHubStatusMinInterval
	}
	if c.HubStatusKeepalive <= 0 {
		c.HubStatusKeepalive = DefaultHubStatusKeepalive
	}
	if c.SlowResyncWindow <= 0 {
		c.SlowResyncWindow = DefaultSlowResyncWindow
	}
	if c.SlowResyncLimit <= 0 {
		c.SlowResyncLimit = DefaultSlowResyncLimit
	}
	return c
}

// dynamicSemaphore is a resizing concurrency limiter for snapshot workers (shrinks to 1 on lean
// memory pressure warn per Master Plan C2).
type dynamicSemaphore struct {
	mu     sync.Mutex
	cond   *sync.Cond
	limit  int
	inUse  int
	closed bool
}

func newDynamicSemaphore(limit int) *dynamicSemaphore {
	if limit < 1 {
		limit = 1
	}
	s := &dynamicSemaphore{limit: limit}
	s.cond = sync.NewCond(&s.mu)
	return s
}

func (s *dynamicSemaphore) SetLimit(limit int) {
	if limit < 1 {
		limit = 1
	}
	s.mu.Lock()
	s.limit = limit
	s.cond.Broadcast()
	s.mu.Unlock()
}

func (s *dynamicSemaphore) Acquire(ctx context.Context) error {
	stop := context.AfterFunc(ctx, func() {
		s.mu.Lock()
		s.cond.Broadcast()
		s.mu.Unlock()
	})
	defer stop()

	s.mu.Lock()
	defer s.mu.Unlock()
	for s.inUse >= s.limit && !s.closed && ctx.Err() == nil {
		s.cond.Wait()
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if s.closed {
		return context.Canceled
	}
	s.inUse++
	return nil
}

func (s *dynamicSemaphore) Release() {
	s.mu.Lock()
	if s.inUse > 0 {
		s.inUse--
	}
	s.cond.Signal()
	s.mu.Unlock()
}

func (s *dynamicSemaphore) Close() {
	s.mu.Lock()
	s.closed = true
	s.cond.Broadcast()
	s.mu.Unlock()
}
