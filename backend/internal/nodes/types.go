package nodes

import (
	"encoding/json"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
)

// Operational constants and defaults (Dev Plan §20, Master Plan C15, R8, R26, WP-115).
const (
	DefaultListenAddr = "127.0.0.1:8483"

	// ChannelSubprotocol is the WebSocket subprotocol spoken on /node/v1/ws (node.proto).
	ChannelSubprotocol = "guildhall.node.v1"

	NodeIDPrefix = "nod_"
	TokenPrefix  = "gnt_"

	// Secret refs stored encrypted in internal/secrets (never plaintext on disk).
	SecretRefCAKey      = "nodes/ca.key"
	SecretRefCACert     = "nodes/ca.crt"
	SecretRefServerKey  = "nodes/server.key"
	SecretRefServerCert = "nodes/server.crt"

	// Node OS strings persisted in SQLite build_nodes.os (migration 0003_v6.sql).
	OSMacOS   = "macos"
	OSWindows = "windows"
	OSLinux   = "linux"

	// Node state strings matching buildq.NodeState* and build_nodes.state.
	StatePending    = buildq.NodeStatePending
	StateRegistered = buildq.NodeStateRegistered
	StateOnline     = buildq.NodeStateOnline
	StateOffline    = buildq.NodeStateOffline
	StateDraining   = buildq.NodeStateDraining
	StateDisabled   = buildq.NodeStateDisabled
	StateRevoked    = buildq.NodeStateRevoked

	// Timing defaults (WP-115, Dev Plan §20.3, §20.4, §20.9, §20.18).
	DefaultTokenTTL             = 30 * time.Minute
	DefaultClientCertTTL        = 365 * 24 * time.Hour // WP-115 step 2; configurable (e.g. 90d per R8)
	DefaultServerCertTTL        = 365 * 24 * time.Hour
	DefaultCACertTTL            = 10 * 365 * 24 * time.Hour
	DefaultHeartbeatInterval    = 10 * time.Second
	DefaultOfflineTimeout       = 30 * time.Second
	DefaultJobGraceTimeout      = 120 * time.Second
	DefaultOfflineAlertTimeout  = 5 * time.Minute
	DefaultOfferAcceptTimeout   = 10 * time.Second
	DefaultLivenessTickInterval = 5 * time.Second
	DefaultLogBatchMs           = 200

	// Resource and transfer limits (R26, Dev Plan §20.7, §20.8).
	DefaultMaxBundleBytes       int64 = 2 << 30 // 2 GiB
	DefaultMaxArtifactBytes     int64 = 4 << 30 // 4 GiB per artifact
	DefaultMaxJobArtifactsBytes int64 = 8 << 30 // 8 GiB per job
	DefaultMaxEnrollBodyBytes   int64 = 64 << 10
	DefaultMaxLogBufferBytes    int64 = 64 << 20 // 64 MiB

	// Enrollment brute-force protection (Dev Plan §20.4).
	DefaultMaxEnrollFailures   = 5
	DefaultEnrollFailWindow    = 10 * time.Minute
	DefaultEnrollBlockDuration = 1 * time.Hour

	// Disk guard thresholds (R26, §20.18): free < 15% warning, free < 5% critical, >= 20% clear hysteresis.
	DiskLowUsedPercent      = 85.0
	DiskLowFreePercent      = 15.0
	DiskCriticalFreePercent = 5.0
	DiskRecoverFreePercent  = 20.0

	// Repeated consecutive failure threshold raising node_unhealthy (WP-190, §20.18).
	DefaultConsecutiveFailureThreshold = 3

	// Node channel HTTP/WebSocket paths (§20.6 + C15 aliases).
	PathRegister      = "/node/v1/register"
	PathEnrollAlias   = "/nodes/enroll"
	PathWS            = "/node/v1/ws"
	PathWSAlias       = "/nodes/ws"
	PathRenew         = "/node/v1/renew"
	PathJobsPrefix    = "/node/v1/jobs/"
	PathJobsAliasPref = "/nodes/jobs/"
	PathBlobPrefix    = "/node/v1/blob/"
)

// Config configures the build-node registry and TLS node channel.
type Config struct {
	// ListenAddr is the hub node channel listen address. Defaults to "127.0.0.1:8483".
	// Wildcard ("0.0.0.0", "::") and public addresses are rejected.
	ListenAddr string

	// AllowTailnetBind allows ListenAddr to bind a Tailscale CGNAT (100.64.0.0/10) or
	// Tailscale IPv6 (fd7a:115c:a1e0::/48) address in addition to loopback.
	AllowTailnetBind bool

	// HubPublicURL is the hub node channel base URL embedded in install commands
	// (e.g. "https://guildhall.example.ts.net:8483"). Defaults to "https://" + ListenAddr.
	HubPublicURL string

	// HubDownloadBaseURL is the base URL for binary downloads in install commands.
	// Defaults to HubPublicURL without port 8483.
	HubDownloadBaseURL string

	// HubBootID identifies this guildd boot in NodeWelcome frames.
	HubBootID string

	// BundleDir stores temporary git bundle files while jobs are transferred to nodes.
	// Defaults to a subdirectory inside os.TempDir() when empty.
	BundleDir string

	// ServerDNSNames and ServerIPs are SANs embedded in the Hub Node CA's server certificate.
	// Loopback IPs (127.0.0.1, ::1) and "localhost" are always included.
	ServerDNSNames []string
	ServerIPs      []string

	// MinNodeVersion optionally rejects node registrations below this version (HTTP 426 node_too_old).
	MinNodeVersion string

	// TokenTTL is the one-time enrollment token lifetime (default 30 minutes).
	TokenTTL time.Duration

	// ClientCertTTL is the issued client certificate lifetime (default 1 year per WP-115;
	// configurable to 90 days per R8).
	ClientCertTTL time.Duration

	// ServerCertTTL is the hub server leaf certificate lifetime (default 1 year).
	ServerCertTTL time.Duration

	// CACertTTL is the Hub Node CA certificate lifetime (default 10 years).
	CACertTTL time.Duration

	// HeartbeatInterval is advertised in NodeWelcome (default 10 s).
	HeartbeatInterval time.Duration

	// OfflineTimeout is how long without a frame before a node transitions to offline (default 30 s).
	OfflineTimeout time.Duration

	// JobGraceTimeout is how long a running job waits while its node is offline before becoming
	// Interrupted (default 120 s).
	JobGraceTimeout time.Duration

	// OfflineAlertTimeout is how long a node must stay offline with pinned queued jobs before
	// emitting a node_offline alert (default 5 min).
	OfflineAlertTimeout time.Duration

	// OfferAcceptTimeout is how long the hub waits for JobAccept after sending JobOffer (default 10 s).
	OfferAcceptTimeout time.Duration

	// LivenessTickInterval controls the background liveness evaluator period (default 5 s).
	// Set negative to disable the background ticker (tests drive EvaluateLiveness explicitly).
	LivenessTickInterval time.Duration

	// Transfer limits (R26).
	MaxBundleBytes       int64
	MaxArtifactBytes     int64
	MaxJobArtifactsBytes int64
	MaxLogBufferBytes    int64

	// Enrollment rate limiting (§20.4).
	MaxEnrollFailures   int
	EnrollFailWindow    time.Duration
	EnrollBlockDuration time.Duration

	// WP-190 node health rules (§20.18):
	// RequiredToolchains maps node OS ("macos"|"windows"|"linux") to required capability tokens
	// derived from ops/toolchains.lock.yaml. When empty and ToolchainLockPath is set, the file is parsed.
	RequiredToolchains          map[string][]string
	ToolchainLockPath           string
	ConsecutiveFailureThreshold int
}

func (c Config) withDefaults() Config {
	if strings.TrimSpace(c.ListenAddr) == "" {
		c.ListenAddr = DefaultListenAddr
	}
	if c.TokenTTL <= 0 {
		c.TokenTTL = DefaultTokenTTL
	}
	if c.ClientCertTTL <= 0 {
		c.ClientCertTTL = DefaultClientCertTTL
	}
	if c.ServerCertTTL <= 0 {
		c.ServerCertTTL = DefaultServerCertTTL
	}
	if c.CACertTTL <= 0 {
		c.CACertTTL = DefaultCACertTTL
	}
	if c.HeartbeatInterval <= 0 {
		c.HeartbeatInterval = DefaultHeartbeatInterval
	}
	if c.OfflineTimeout <= 0 {
		c.OfflineTimeout = DefaultOfflineTimeout
	}
	if c.JobGraceTimeout <= 0 {
		c.JobGraceTimeout = DefaultJobGraceTimeout
	}
	if c.OfflineAlertTimeout <= 0 {
		c.OfflineAlertTimeout = DefaultOfflineAlertTimeout
	}
	if c.OfferAcceptTimeout <= 0 {
		c.OfferAcceptTimeout = DefaultOfferAcceptTimeout
	}
	if c.LivenessTickInterval == 0 {
		c.LivenessTickInterval = DefaultLivenessTickInterval
	}
	if c.MaxBundleBytes <= 0 {
		c.MaxBundleBytes = DefaultMaxBundleBytes
	}
	if c.MaxArtifactBytes <= 0 {
		c.MaxArtifactBytes = DefaultMaxArtifactBytes
	}
	if c.MaxJobArtifactsBytes <= 0 {
		c.MaxJobArtifactsBytes = DefaultMaxJobArtifactsBytes
	}
	if c.MaxLogBufferBytes <= 0 {
		c.MaxLogBufferBytes = DefaultMaxLogBufferBytes
	}
	if c.MaxEnrollFailures <= 0 {
		c.MaxEnrollFailures = DefaultMaxEnrollFailures
	}
	if c.EnrollFailWindow <= 0 {
		c.EnrollFailWindow = DefaultEnrollFailWindow
	}
	if c.EnrollBlockDuration <= 0 {
		c.EnrollBlockDuration = DefaultEnrollBlockDuration
	}
	if strings.TrimSpace(c.HubBootID) == "" {
		c.HubBootID = "hub_boot_default"
	}
	if c.ConsecutiveFailureThreshold <= 0 {
		c.ConsecutiveFailureThreshold = DefaultConsecutiveFailureThreshold
	}
	return c
}

// NodeResources is the JSON-persisted resource telemetry in build_nodes.resources_json.
type NodeResources struct {
	CPUCores       int32   `json:"cpu_cores,omitempty"`
	MemBytes       int64   `json:"mem_bytes,omitempty"`
	DiskFreeBytes  int64   `json:"disk_free_bytes,omitempty"`
	DiskTotalBytes int64   `json:"disk_total_bytes,omitempty"`
	Load1          float64 `json:"load1,omitempty"`
	NodeTimeMs     int64   `json:"node_time_ms,omitempty"`
}

// DiskUsedPercent returns disk utilization in [0, 100], or 0 if DiskTotalBytes <= 0.
func (r NodeResources) DiskUsedPercent() float64 {
	if r.DiskTotalBytes <= 0 {
		return 0
	}
	used := r.DiskTotalBytes - r.DiskFreeBytes
	if used < 0 {
		used = 0
	}
	return float64(used) * 100.0 / float64(r.DiskTotalBytes)
}

// DiskFreePercent returns available disk space in [0, 100], or 0 if DiskTotalBytes <= 0.
func (r NodeResources) DiskFreePercent() float64 {
	if r.DiskTotalBytes <= 0 {
		return 0
	}
	free := r.DiskFreeBytes
	if free < 0 {
		free = 0
	}
	if free > r.DiskTotalBytes {
		free = r.DiskTotalBytes
	}
	return float64(free) * 100.0 / float64(r.DiskTotalBytes)
}

// ToProto converts NodeResources to protobuf.
func (r *NodeResources) ToProto() *v1.NodeResources {
	if r == nil {
		return nil
	}
	return &v1.NodeResources{
		CpuCores:       r.CPUCores,
		MemBytes:       r.MemBytes,
		DiskFreeBytes:  r.DiskFreeBytes,
		DiskTotalBytes: r.DiskTotalBytes,
		Load1:          r.Load1,
		NodeTimeMs:     r.NodeTimeMs,
	}
}

func nodeResourcesFromProto(pb *v1.NodeResources) *NodeResources {
	if pb == nil {
		return nil
	}
	return &NodeResources{
		CPUCores:       pb.GetCpuCores(),
		MemBytes:       pb.GetMemBytes(),
		DiskFreeBytes:  pb.GetDiskFreeBytes(),
		DiskTotalBytes: pb.GetDiskTotalBytes(),
		Load1:          pb.GetLoad1(),
		NodeTimeMs:     pb.GetNodeTimeMs(),
	}
}

// NodeCheckSummary captures the latest health check results attached to node alerts (WP-190, §20.18).
type NodeCheckSummary struct {
	DiskFreePct         float64  `json:"disk_free_pct,omitempty"`
	DiskUsedPct         float64  `json:"disk_used_pct,omitempty"`
	DiskLow             bool     `json:"disk_low"`
	ToolchainOK         bool     `json:"toolchain_ok"`
	MissingToolchains   []string `json:"missing_toolchains,omitempty"`
	ConsecutiveFailures int      `json:"consecutive_failures"`
	LastFailureReason   string   `json:"last_failure_reason,omitempty"`
	ClockSkewMs         *int64   `json:"clock_skew_ms,omitempty"`
	HealthReasons       []string `json:"health_reasons,omitempty"`
}

// NodeAlertSummary is the per-node summary attached to every node_offline / node_unhealthy alert (WP-190).
type NodeAlertSummary struct {
	NodeID      string           `json:"node_id"`
	Name        string           `json:"name"`
	OS          string           `json:"os"`
	State       string           `json:"state"`
	LastSeenAt  *int64           `json:"last_seen_at,omitempty"`
	JobsWaiting int              `json:"jobs_waiting"`
	LastChecks  NodeCheckSummary `json:"last_checks"`
}

// NodeHealthMeta is the structured JSON document persisted in build_nodes.health_json (ADR 0195).
// Storing V6 metadata inside health_json avoids modifying applied SQLite migrations 0001..0003.
type NodeHealthMeta struct {
	Enabled             *bool               `json:"enabled,omitempty"`
	Labels              []string            `json:"labels,omitempty"`
	PinnedKinds         []string            `json:"pinned_kinds,omitempty"`
	ReadyKinds          []string            `json:"ready_kinds,omitempty"`
	Overflow            bool                `json:"overflow,omitempty"`
	BusyLocal           bool                `json:"busy_local,omitempty"`
	DiskLow             bool                `json:"disk_low,omitempty"`
	ToolchainMismatch   bool                `json:"toolchain_mismatch,omitempty"`
	MissingToolchains   []string            `json:"missing_toolchains,omitempty"`
	ConsecutiveFailures int                 `json:"consecutive_failures,omitempty"`
	LastFailureReason   string              `json:"last_failure_reason,omitempty"`
	Health              []string            `json:"health,omitempty"`
	ClockSkewMs         *int64              `json:"clock_skew_ms,omitempty"`
	SetupStep           *int32              `json:"setup_step,omitempty"`
	MissingAgeRecipient bool                `json:"missing_age_recipient,omitempty"`
	OfflineSince        *int64              `json:"offline_since,omitempty"`
	Drained             bool                `json:"drained,omitempty"`
	CachedRepos         map[string][]string `json:"cached_repos,omitempty"`
}

func parseNodeHealthMeta(raw string) NodeHealthMeta {
	if strings.TrimSpace(raw) == "" {
		return NodeHealthMeta{}
	}
	var m NodeHealthMeta
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return NodeHealthMeta{}
	}
	return m
}

func marshalNodeHealthMeta(m NodeHealthMeta) string {
	b, err := json.Marshal(m)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// IsEnabled returns the effective admin enable flag for a node row.
func (m NodeHealthMeta) IsEnabled(state string) bool {
	switch state {
	case StateRevoked, StateDisabled, StateDraining:
		return false
	}
	if m.Drained {
		return false
	}
	if m.Enabled != nil {
		return *m.Enabled
	}
	return true
}

// NodeRecord is the full persistent + runtime representation of one build node.
type NodeRecord struct {
	ID             string
	Name           string
	OwnerMemberID  string
	OwnerName      string
	OS             string
	Arch           string
	Version        string
	BootID         string
	State          string
	Capabilities   []string
	TrustedSigning bool
	TokenExpiresAt *int64
	CertSHA256     string
	CertNotAfter   *int64
	LastSeenAt     *int64
	Resources      *NodeResources
	CreatedBy      string
	CreatedAt      int64
	VersionRow     int64
	Meta           NodeHealthMeta
	RunningJobID   string
}

// EffectiveKinds returns the effective list of job kinds advertised/allowed for this node.
// When both admin PinnedKinds and live NodeReady ReadyKinds are present, their intersection is
// returned so a node never receives a kind it did not advertise.
func (n NodeRecord) EffectiveKinds() []buildq.Kind {
	ready := make([]buildq.Kind, 0, len(n.Meta.ReadyKinds))
	for _, s := range n.Meta.ReadyKinds {
		if k := buildq.NormalizeKind(buildq.Kind(s)); k.Valid() {
			ready = append(ready, k)
		}
	}
	pinned := make([]buildq.Kind, 0, len(n.Meta.PinnedKinds))
	for _, s := range n.Meta.PinnedKinds {
		if k := buildq.NormalizeKind(buildq.Kind(s)); k.Valid() {
			pinned = append(pinned, k)
		}
	}
	if len(ready) == 0 {
		return pinned
	}
	if len(pinned) == 0 {
		return ready
	}
	pinnedSet := make(map[buildq.Kind]struct{}, len(pinned))
	for _, k := range pinned {
		pinnedSet[k] = struct{}{}
	}
	out := make([]buildq.Kind, 0, len(ready))
	for _, k := range ready {
		if _, ok := pinnedSet[k]; ok {
			out = append(out, k)
		}
	}
	return out
}

// ToNodeInfo converts NodeRecord into a buildq.NodeInfo snapshot for buildq.NodeDirectory.
func (n NodeRecord) ToNodeInfo() buildq.NodeInfo {
	trusted := n.TrustedSigning && n.OS != OSLinux
	return buildq.NodeInfo{
		ID:                  n.ID,
		Name:                n.Name,
		OS:                  n.OS,
		State:               n.State,
		Enabled:             n.Meta.IsEnabled(n.State),
		Capabilities:        append([]string(nil), n.Capabilities...),
		Labels:              append([]string(nil), n.Meta.Labels...),
		Kinds:               n.EffectiveKinds(),
		TrustedSigning:      trusted,
		MissingAgeRecipient: n.Meta.MissingAgeRecipient,
		Overflow:            n.Meta.Overflow,
		BusyLocal:           n.Meta.BusyLocal,
		DiskLow:             n.Meta.DiskLow,
	}
}

// ToProto converts NodeRecord into the wire protobuf guildhall.v1.BuildNode message.
// Never includes token_hash or any secret material.
func (n NodeRecord) ToProto() *v1.BuildNode {
	var owner *v1.MemberRef
	if n.OwnerMemberID != "" {
		owner = &v1.MemberRef{
			MemberId: n.OwnerMemberID,
			Name:     n.OwnerName,
		}
	}
	pinnedPB := make([]v1.JobKind, 0, len(n.Meta.PinnedKinds))
	for _, s := range n.Meta.PinnedKinds {
		if pk := kindToProto(buildq.Kind(s)); pk != v1.JobKind_JOB_KIND_UNSPECIFIED {
			pinnedPB = append(pinnedPB, pk)
		}
	}
	pb := &v1.BuildNode{
		Id:             n.ID,
		Name:           n.Name,
		Os:             osToProto(n.OS),
		Arch:           n.Arch,
		Owner:          owner,
		State:          stateToProto(n.State),
		Capabilities:   append([]string(nil), n.Capabilities...),
		Labels:         append([]string(nil), n.Meta.Labels...),
		PinnedKinds:    pinnedPB,
		TrustedSigning: n.TrustedSigning && n.OS != OSLinux,
		Overflow:       n.Meta.Overflow,
		Enabled:        n.Meta.IsEnabled(n.State),
		Resources:      n.Resources.ToProto(),
		Version:        n.Version,
		RunningJobId:   n.RunningJobID,
		Health:         append([]string(nil), n.Meta.Health...),
		RegisteredBy:   n.CreatedBy,
		CreatedAt:      n.CreatedAt,
		VersionRow:     n.VersionRow,
	}
	if n.LastSeenAt != nil {
		pb.LastSeenAt = proto.Int64(*n.LastSeenAt)
	}
	if n.CertNotAfter != nil {
		pb.CertNotAfter = proto.Int64(*n.CertNotAfter)
	}
	if n.Meta.SetupStep != nil {
		pb.SetupStep = proto.Int32(*n.Meta.SetupStep)
	}
	if n.Meta.ClockSkewMs != nil {
		pb.ClockSkewMs = proto.Int64(*n.Meta.ClockSkewMs)
	}
	return pb
}

// NodesHealthSummary summarizes cluster node health for alerts and HubStatus (§20.18).
type NodesHealthSummary struct {
	Online    int                    `json:"online"`
	Offline   int                    `json:"offline"`
	Draining  int                    `json:"draining"`
	Disabled  int                    `json:"disabled"`
	Unhealthy int                    `json:"unhealthy"`
	Details   []UnhealthyNodeSummary `json:"details,omitempty"`
}

// UnhealthyNodeSummary describes one unhealthy or offline node in NodesHealthSummary.
type UnhealthyNodeSummary struct {
	ID     string   `json:"id"`
	Name   string   `json:"name"`
	State  string   `json:"state"`
	Reason []string `json:"reason,omitempty"`
}

// DispatchRequest specifies one remote build job to dispatch to a connected build node.
type DispatchRequest struct {
	JobID          string
	Kind           buildq.Kind
	ResourceClass  buildq.ResourceClass
	RepoID         string
	RepoPath       string // optional bare repo path override; falls back to RepoResolver / SQLite
	Commit         string
	PatchBlob      string // optional SHA-256 of patch already stored in BlobStore
	PatchBytes     []byte // optional raw patch bytes; stored into BlobStore when PatchBlob is empty
	Command        string
	CwdRel         string
	Requires       []string          // required capabilities (e.g. xcode:27.2, sim:iOS-27, windows:msbuild)
	ToolchainPins  map[string]string // exact capability pins (e.g. {"xcode": "27.2"})
	EnvAllowlist   []string
	TimeoutS       int32
	Tuning         map[string]string
	ArtifactGlobs  []string
	ResultParsers  []string
	NeedsSigning   bool
	SigningSession string // trusted signing nodes only
}

// DispatchedJob tracks a dispatched remote job and lets callers wait for completion.
type DispatchedJob struct {
	JobID        string
	NodeID       string
	BundleSHA256 string
	BundleBytes  int64
	PatchBlob    string
	Done         <-chan JobCompletion
}

// JobCompletion is delivered on DispatchedJob.Done when the job finishes or is interrupted.
type JobCompletion struct {
	JobID         string
	NodeID        string
	ExitCode      int32
	Outcome       v1.NodeJobOutcome
	Summary       string
	EndReason     string
	LogBlobSHA256 string
	Artifacts     []buildq.Artifact
	Interrupted   bool
	Late          bool
}

// UpdateNodeInput is the Go-level input for UpdateNode covering all WP-115 editable fields.
type UpdateNodeInput struct {
	NodeID          string
	ExpectedVersion int64
	Name            *string
	Enabled         *bool
	TrustedSigning  *bool
	Overflow        *bool
	Drain           *bool
	SetLabels       bool
	Labels          []string
	SetPinnedKinds  bool
	PinnedKinds     []buildq.Kind
	IdempotencyKey  string
}

func osFromProto(o v1.NodeOs) (string, bool) {
	switch o {
	case v1.NodeOs_NODE_OS_MACOS:
		return OSMacOS, true
	case v1.NodeOs_NODE_OS_WINDOWS:
		return OSWindows, true
	case v1.NodeOs_NODE_OS_LINUX:
		return OSLinux, true
	default:
		return "", false
	}
}

func osToProto(s string) v1.NodeOs {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case OSMacOS:
		return v1.NodeOs_NODE_OS_MACOS
	case OSWindows:
		return v1.NodeOs_NODE_OS_WINDOWS
	case OSLinux:
		return v1.NodeOs_NODE_OS_LINUX
	default:
		return v1.NodeOs_NODE_OS_UNSPECIFIED
	}
}

func stateToProto(s string) v1.NodeState {
	switch s {
	case StatePending:
		return v1.NodeState_NODE_STATE_PENDING
	case StateRegistered:
		return v1.NodeState_NODE_STATE_REGISTERED
	case StateOnline:
		return v1.NodeState_NODE_STATE_ONLINE
	case StateOffline:
		return v1.NodeState_NODE_STATE_OFFLINE
	case StateDraining:
		return v1.NodeState_NODE_STATE_DRAINING
	case StateDisabled:
		return v1.NodeState_NODE_STATE_DISABLED
	case StateRevoked:
		return v1.NodeState_NODE_STATE_REVOKED
	default:
		return v1.NodeState_NODE_STATE_UNSPECIFIED
	}
}

func stateFromProto(st v1.NodeState) (string, bool) {
	switch st {
	case v1.NodeState_NODE_STATE_PENDING:
		return StatePending, true
	case v1.NodeState_NODE_STATE_REGISTERED:
		return StateRegistered, true
	case v1.NodeState_NODE_STATE_ONLINE:
		return StateOnline, true
	case v1.NodeState_NODE_STATE_OFFLINE:
		return StateOffline, true
	case v1.NodeState_NODE_STATE_DRAINING:
		return StateDraining, true
	case v1.NodeState_NODE_STATE_DISABLED:
		return StateDisabled, true
	case v1.NodeState_NODE_STATE_REVOKED:
		return StateRevoked, true
	default:
		return "", false
	}
}

func kindFromProto(k v1.JobKind) buildq.Kind {
	switch k {
	case v1.JobKind_JOB_KIND_COMPILE:
		return buildq.KindCompile
	case v1.JobKind_JOB_KIND_TEST:
		return buildq.KindTest
	case v1.JobKind_JOB_KIND_UI_TEST:
		return buildq.KindUITest
	case v1.JobKind_JOB_KIND_PACKAGE:
		return buildq.KindPackage
	case v1.JobKind_JOB_KIND_PACKAGE_PREVIEW:
		return buildq.KindPackagePreview
	case v1.JobKind_JOB_KIND_WINDOWS:
		return buildq.KindWindows
	case v1.JobKind_JOB_KIND_MAINTENANCE:
		return buildq.KindMaintenance
	case v1.JobKind_JOB_KIND_RELEASE:
		return buildq.KindRelease
	case v1.JobKind_JOB_KIND_UPLOAD:
		return buildq.KindUpload
	case v1.JobKind_JOB_KIND_SIGNING_MAINTENANCE:
		return buildq.KindSigningMaintenance
	default:
		return ""
	}
}

func kindToProto(k buildq.Kind) v1.JobKind {
	switch buildq.NormalizeKind(k) {
	case buildq.KindCompile:
		return v1.JobKind_JOB_KIND_COMPILE
	case buildq.KindTest:
		return v1.JobKind_JOB_KIND_TEST
	case buildq.KindUITest:
		return v1.JobKind_JOB_KIND_UI_TEST
	case buildq.KindPackage:
		return v1.JobKind_JOB_KIND_PACKAGE
	case buildq.KindPackagePreview:
		return v1.JobKind_JOB_KIND_PACKAGE_PREVIEW
	case buildq.KindWindows:
		return v1.JobKind_JOB_KIND_WINDOWS
	case buildq.KindMaintenance:
		return v1.JobKind_JOB_KIND_MAINTENANCE
	case buildq.KindRelease:
		return v1.JobKind_JOB_KIND_RELEASE
	case buildq.KindUpload:
		return v1.JobKind_JOB_KIND_UPLOAD
	case buildq.KindSigningMaintenance:
		return v1.JobKind_JOB_KIND_SIGNING_MAINTENANCE
	default:
		return v1.JobKind_JOB_KIND_UNSPECIFIED
	}
}

func resourceClassToProto(rc buildq.ResourceClass) v1.ResourceClass {
	switch rc {
	case buildq.ClassLight:
		return v1.ResourceClass_RESOURCE_CLASS_LIGHT
	case buildq.ClassStandard:
		return v1.ResourceClass_RESOURCE_CLASS_STANDARD
	case buildq.ClassHeavy:
		return v1.ResourceClass_RESOURCE_CLASS_HEAVY
	default:
		return v1.ResourceClass_RESOURCE_CLASS_STANDARD
	}
}
