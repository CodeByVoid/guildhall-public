package buildq

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// TurnClaims is the authenticated context extracted from GUILDHALL_TURN_TOKEN by TurnTokenVerifier.
type TurnClaims struct {
	TurnID       string `json:"turn_id"`
	ThreadID     string `json:"thread_id,omitempty"`
	ProjectID    string `json:"project_id,omitempty"`
	InitiatorID  string `json:"initiator_id,omitempty"`
	RepositoryID string `json:"repository_id,omitempty"`
	RepoPath     string `json:"repo_path,omitempty"`
	WorkDir      string `json:"work_dir,omitempty"`
	ExpiresAt    int64  `json:"exp,omitempty"` // ms UTC; 0 = no expiry
}

// TurnTokenVerifier verifies a GUILDHALL_TURN_TOKEN presented by guild-shim on internal endpoints.
type TurnTokenVerifier interface {
	VerifyTurnToken(ctx context.Context, rawToken string) (TurnClaims, error)
}

// TurnTokenVerifierFunc adapts a function to TurnTokenVerifier.
type TurnTokenVerifierFunc func(ctx context.Context, rawToken string) (TurnClaims, error)

// VerifyTurnToken calls f(ctx, rawToken).
func (f TurnTokenVerifierFunc) VerifyTurnToken(ctx context.Context, rawToken string) (TurnClaims, error) {
	return f(ctx, rawToken)
}

// HMACTurnTokenManager mints and verifies self-contained HMAC-SHA256 turn tokens (`ght1.<payload>.<mac>`).
// Tokens are never logged and carry zero model/vendor credentials.
type HMACTurnTokenManager struct {
	key []byte
	now func() time.Time
}

// NewHMACTurnTokenManager constructs a TurnTokenVerifier + issuer backed by key (>= 16 bytes).
func NewHMACTurnTokenManager(key []byte, now func() time.Time) (*HMACTurnTokenManager, error) {
	if len(key) < 16 {
		return nil, errors.New("buildq: turn token HMAC key must be at least 16 bytes")
	}
	if now == nil {
		now = time.Now
	}
	cp := append([]byte(nil), key...)
	return &HMACTurnTokenManager{key: cp, now: now}, nil
}

// Issue mints a signed GUILDHALL_TURN_TOKEN for claims.
func (m *HMACTurnTokenManager) Issue(claims TurnClaims) (string, error) {
	if strings.TrimSpace(claims.TurnID) == "" {
		return "", errors.New("buildq: turn token requires turn_id")
	}
	raw, err := json.Marshal(claims)
	if err != nil {
		return "", fmt.Errorf("buildq: marshal turn claims: %w", err)
	}
	payload := base64.RawURLEncoding.EncodeToString(raw)
	mac := m.sign(payload)
	return "ght1." + payload + "." + mac, nil
}

// VerifyTurnToken verifies signature and optional expiry of a GUILDHALL_TURN_TOKEN.
func (m *HMACTurnTokenManager) VerifyTurnToken(_ context.Context, rawToken string) (TurnClaims, error) {
	token := strings.TrimSpace(rawToken)
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] != "ght1" {
		return TurnClaims{}, ErrUnauthenticated
	}
	wantMAC := m.sign(parts[1])
	if !hmac.Equal([]byte(parts[2]), []byte(wantMAC)) {
		return TurnClaims{}, ErrUnauthenticated
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return TurnClaims{}, ErrUnauthenticated
	}
	var claims TurnClaims
	if err := json.Unmarshal(raw, &claims); err != nil {
		return TurnClaims{}, ErrUnauthenticated
	}
	if strings.TrimSpace(claims.TurnID) == "" {
		return TurnClaims{}, ErrUnauthenticated
	}
	if claims.ExpiresAt > 0 && m.now().UTC().UnixMilli() > claims.ExpiresAt {
		return TurnClaims{}, ErrUnauthenticated
	}
	return claims, nil
}

func (m *HMACTurnTokenManager) sign(payload string) string {
	mac := hmac.New(sha256.New, m.key)
	_, _ = mac.Write([]byte("ght1."))
	_, _ = mac.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// AuditEvent is one audit entry emitted by buildq.
type AuditEvent struct {
	Actor   string
	Action  string
	Target  string
	Details map[string]any
}

// AuditSink records buildq audit rows inside a store write transaction (or standalone).
type AuditSink interface {
	RecordTx(ctx context.Context, w *store.Writer, ev AuditEvent) error
}

// AuditLogAdapter adapts *audit.Log onto AuditSink without duplicating audit transactions.
type AuditLogAdapter struct {
	Log *audit.Log
}

// RecordTx appends ev inside w via *audit.Log.AppendTx.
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

// RoleChecker checks role grants for Connect BuildService mutations and release sign-offs
// (Dev Plan §1 boundary: buildq never reads role_grant directly).
type RoleChecker interface {
	HasRole(ctx context.Context, memberID string, want identity.Role, scope string) (bool, error)
}

// NodeState constants matching SQLite build_nodes.state (Dev Plan §20.13).
const (
	NodeStatePending    = "pending"
	NodeStateRegistered = "registered"
	NodeStateOnline     = "online"
	NodeStateOffline    = "offline"
	NodeStateDraining   = "draining"
	NodeStateDisabled   = "disabled"
	NodeStateRevoked    = "revoked"
)

// NodeInfo is the read-only snapshot of one remote build node exposed by WP-115 (`internal/nodes`)
// to `buildq` through NodeDirectory.
type NodeInfo struct {
	ID                  string
	Name                string
	OS                  string   // "macos" | "windows" | "linux"
	State               string   // online | offline | draining | registered | disabled | pending | revoked
	Enabled             bool     // admin enable toggle
	Capabilities        []string // advertised capabilities (`xcode:27.2`, `sim:iOS-27`, `windows:msbuild`, ...)
	Labels              []string // optional node labels
	Kinds               []Kind   // optional advertised kinds; empty = any kind whose capabilities match
	TrustedSigning      bool     // R9: may execute signing jobs (never upload)
	MissingAgeRecipient bool     // optional R9 check: true if trusted_signing node lacks its own age recipient
	Overflow            bool     // R7: per-node overflow opt-in (default false)
	BusyLocal           bool     // C15: node reported local interactive activity
	DiskLow             bool     // R26: node disk >= 85% full
}

// IsRegistered reports whether the node is an active (enabled, non-revoked, non-pending) node that
// queued jobs may wait for if currently offline (Dev Plan §19.7).
func (n NodeInfo) IsRegistered() bool {
	if !n.Enabled {
		return false
	}
	switch n.State {
	case NodeStateOnline, NodeStateOffline, NodeStateDraining, NodeStateRegistered:
		return true
	default:
		return false
	}
}

// IsAssignable reports whether the node is currently online and free to accept a new job.
func (n NodeInfo) IsAssignable() bool {
	return n.Enabled && n.State == NodeStateOnline && !n.BusyLocal && !n.DiskLow
}

// CanSign reports whether this node is trusted to run signing jobs (R9; never upload).
func (n NodeInfo) CanSign() bool {
	return n.TrustedSigning && !n.MissingAgeRecipient
}

// NodeDirectory is the port implemented by WP-115 (`internal/nodes`) to supply registered remote
// build nodes and their capabilities to `buildq`.
type NodeDirectory interface {
	ListNodes(ctx context.Context) ([]NodeInfo, error)
}

// NodeDirectoryFunc adapts a function to NodeDirectory.
type NodeDirectoryFunc func(ctx context.Context) ([]NodeInfo, error)

// ListNodes calls f(ctx).
func (f NodeDirectoryFunc) ListNodes(ctx context.Context) ([]NodeInfo, error) {
	return f(ctx)
}

// CloudRunnerInfo is the read-only snapshot of one configured cloud runner (R42, WP-191/WP-503).
type CloudRunnerInfo struct {
	ID               string
	Name             string
	Provider         string   // "github_actions" (dispatchable) | "other" (not dispatched in v6)
	Labels           []string // e.g. "macos-15", "windows-latest", "ubuntu-latest"
	Capabilities     []string // optional explicit capabilities in addition to label-derived ones
	Enabled          bool
	SpendCapMicro    *int64 // nil = Unlimited (R50)
	SpendMonthMicro  int64
	MaxConcurrent    int   // <= 0 defaults to 1
	UnavailableUntil int64 // ms UTC backoff timestamp after dispatch failure
}

// MaxSlots returns the per-runner concurrency cap (default 1 per C12).
func (r CloudRunnerInfo) MaxSlots() int {
	if r.MaxConcurrent <= 0 {
		return 1
	}
	return r.MaxConcurrent
}

// CapReached reports whether a configured spend cap has been reached. Always false when
// SpendCapMicro is nil (Unlimited, R50).
func (r CloudRunnerInfo) CapReached() bool {
	if r.SpendCapMicro == nil {
		return false
	}
	return r.SpendMonthMicro >= *r.SpendCapMicro
}

// IsDispatchable reports whether r is enabled, uses a supported provider, and has not reached its
// spend cap or backoff window at nowMs.
func (r CloudRunnerInfo) IsDispatchable(nowMs int64) bool {
	if !r.Enabled {
		return false
	}
	if r.Provider != "" && r.Provider != "github_actions" {
		return false
	}
	if r.CapReached() {
		return false
	}
	if r.UnavailableUntil > 0 && nowMs < r.UnavailableUntil {
		return false
	}
	return true
}

// CloudRunnerDirectory is the port implemented by WP-191 / WP-503 (`internal/cloudrunner`).
type CloudRunnerDirectory interface {
	ListCloudRunners(ctx context.Context) ([]CloudRunnerInfo, error)
}

// CloudRunnerDirectoryFunc adapts a function to CloudRunnerDirectory.
type CloudRunnerDirectoryFunc func(ctx context.Context) ([]CloudRunnerInfo, error)

// ListCloudRunners calls f(ctx).
func (f CloudRunnerDirectoryFunc) ListCloudRunners(ctx context.Context) ([]CloudRunnerInfo, error) {
	return f(ctx)
}

// WindowState represents the current exclusive heavy-job window state controlled by WP-114
// (Dev Plan §4.9, §19.8, R13, R14, R37).
type WindowState struct {
	Enabled     bool              // hub setting `buildq.exclusive_window.enabled`
	Active      bool              // true when window is open/Exclusive for heavy hub jobs
	Draining    bool              // true while draining coding turns before opening
	Start       string            // configured HH:MM (never hardcoded in user strings)
	End         string            // configured HH:MM (never hardcoded in user strings)
	NextStartAt *int64            // ms UTC of next window start (used for ETA clamping, §4.3)
	NextEndAt   *int64            // ms UTC of current/next window end
	Manual      *ManualWindowInfo // non-nil when "Run heavy jobs now" is active (R14, R48)
}

// WindowController is the WP-114 hook allowing buildq to query the live exclusive window state.
type WindowController interface {
	WindowState() WindowState
}

// WindowControllerFunc adapts a function to WindowController.
type WindowControllerFunc func() WindowState

// WindowState calls f().
func (f WindowControllerFunc) WindowState() WindowState { return f() }

// DiskGuard matches *disk.Monitor.AllowBuildStart(isMaintenanceOrP0 bool) error directly.
type DiskGuard interface {
	AllowBuildStart(isMaintenanceOrP0 bool) error
}

// MemoryGuard matches *mempressure.Guard.AllowBuildStart() error directly.
type MemoryGuard interface {
	AllowBuildStart() error
}

// PowerGuard reports whether the hub is currently running on UPS battery (Dev Plan §4.3, C23).
type PowerGuard interface {
	OnBattery() bool
}

// DeveloperAccountChecker verifies whether the developer account required for a signing job is
// confirmed (Dev Plan §4.2, R44). Only `devaccounts` owns developer_account rows.
type DeveloperAccountChecker interface {
	IsAccountConfirmed(ctx context.Context, platform, appKey string) (bool, error)
}

// Alert is an operational alert raised through internal/alerts (Dev Plan §1 boundary: only alerts
// creates alert rows).
type Alert struct {
	Kind       string
	Severity   string // "info" | "warning" | "critical"
	Source     string
	SubjectRef string
	Message    string
}

// AlertSink delivers buildq alerts to internal/alerts (WP-182).
type AlertSink interface {
	Raise(ctx context.Context, alert Alert) error
}

// Config configures a buildq Queue.
type Config struct {
	// Caps supplies BuildJobsOnHub() (strictly 1 in every profile, R27) and profile routing flags.
	Caps limits.Caps

	// BootID is guildd's boot ULID sent in runner Hello responses.
	BootID string

	// LogDir is the optional directory for temporary live job log files (e.g. $GH/build/logs).
	// When empty, live job logs are buffered in memory (bounded to MaxLiveLogBytes).
	LogDir string

	// MaxLiveLogBytes caps per-job in-memory log storage when LogDir is empty (default 4 MiB).
	MaxLiveLogBytes int

	// MaxQueuedPerThread caps active queued jobs per thread (default 10, Master Plan C12).
	MaxQueuedPerThread int

	// MaxQueuedTotal caps total active queued jobs across the hub (default 200, Master Plan C12).
	MaxQueuedTotal int

	// AllowedKinds optionally restricts accepted job kinds. Empty (or AllowAllKinds=true) allows
	// all recognized WP-112 job kinds.
	AllowedKinds  []Kind
	AllowAllKinds bool

	// ClaimPollTimeout bounds long-poll waits when callers omit wait_ms (default 30 s, C13).
	ClaimPollTimeout time.Duration

	// OverflowToNodes is the global `buildq.overflow_to_nodes` master switch (R7, default false).
	// When true, idle nodes with per-node `Overflow: true` may take hub-eligible non-signing jobs
	// after the hub wait exceeds OverflowAfter.
	OverflowToNodes bool

	// OverflowAfter is `buildq.overflow_after` (R7: default 120 s on lean, 300 s on standard/plus).
	OverflowAfter time.Duration

	// NodesTakeStandard is lean-only `buildq.nodes_take_standard` (R7, default false).
	NodesTakeStandard bool

	// WindowsVMInstalled indicates whether the hub Windows VM is installed and available.
	// When nil, defaults to Caps.WindowsVMOnHub().
	WindowsVMInstalled *bool

	// NodeRequired maps heavy job types (`apple_ui_test`), project-scoped type IDs
	// (`prj_1:apple_ui_test`), or kinds (`ui-test`) marked `node_required` on 8 GB lean hubs
	// (WP-035, R14, §4.11). Android emulator tests are always `node_required` on lean (R56).
	NodeRequired map[string]bool

	// DisableCoalescing turns off coalescing of superseded queued same-thread compile/test jobs.
	// False (default) enables coalescing per Dev Plan §4.3.
	DisableCoalescing bool

	// ApprovalTTL is the lifetime of release sign-off approvals (default 24 h, R6, C12).
	ApprovalTTL time.Duration

	// ETASampleLimit is the sliding window of completed jobs per (project, class) (default 20, R48).
	ETASampleLimit int

	// ETAMinSamples is the minimum sample count required before emitting an ETA (default 3, R48).
	ETAMinSamples int
}

// Deps holds injectable dependencies for Queue. All optional ports are nil-safe.
type Deps struct {
	Store       *store.Store
	Blobs       *blob.Store
	TurnAuth    TurnTokenVerifier
	Audit       AuditSink
	Roles       RoleChecker
	Nodes       NodeDirectory
	Cloud       CloudRunnerDirectory
	Window      WindowController
	DiskGuard   DiskGuard
	MemoryGuard MemoryGuard
	PowerGuard  PowerGuard
	DevAccounts DeveloperAccountChecker
	Alerts      AlertSink
	Logger      *slog.Logger
	Now         func() time.Time
}

func (c Config) withDefaults() Config {
	if c.Caps.BuildJobsOnHub() == 0 {
		c.Caps = limits.For(limits.Lean, limits.DiskNormal)
	}
	if c.MaxQueuedPerThread <= 0 {
		c.MaxQueuedPerThread = DefaultMaxQueuedThread
	}
	if c.MaxQueuedTotal <= 0 {
		c.MaxQueuedTotal = DefaultMaxQueuedTotal
	}
	if c.MaxLiveLogBytes <= 0 {
		c.MaxLiveLogBytes = 4 << 20 // 4 MiB fallback when LogDir is unset
	}
	if c.ClaimPollTimeout <= 0 {
		c.ClaimPollTimeout = DefaultClaimPollTimeout
	}
	if c.OverflowAfter <= 0 {
		if c.Caps.RouteHeavyOffHub() {
			c.OverflowAfter = DefaultOverflowAfterLean
		} else {
			c.OverflowAfter = DefaultOverflowAfterStd
		}
	}
	if c.ApprovalTTL <= 0 {
		c.ApprovalTTL = DefaultApprovalTTL
	}
	if c.ETASampleLimit <= 0 {
		c.ETASampleLimit = DefaultETASampleLimit
	}
	if c.ETAMinSamples <= 0 {
		c.ETAMinSamples = DefaultETAMinSamples
	}
	if len(c.AllowedKinds) == 0 {
		c.AllowAllKinds = true
	}
	return c
}

func (c Config) windowsVMAvailable() bool {
	if !c.Caps.WindowsVMOnHub() || !c.Caps.WindowsVMAllowedOnDisk() {
		return false
	}
	if c.WindowsVMInstalled != nil {
		return *c.WindowsVMInstalled
	}
	return true
}
