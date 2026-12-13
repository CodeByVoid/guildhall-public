package buildq

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	connect "connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
)

// Job kind strings persisted in SQLite build_job.kind (Dev Plan §4.2, Master Plan C12, WP-112).
type Kind string

const (
	KindCompile            Kind = "compile"
	KindTest               Kind = "test"
	KindUITest             Kind = "ui-test"
	KindPackage            Kind = "package"
	KindPackagePreview     Kind = "package-preview"
	KindWindows            Kind = "windows"
	KindMaintenance        Kind = "maintenance"
	KindRelease            Kind = "release"
	KindUpload             Kind = "upload"
	KindSigningMaintenance Kind = "signing_maintenance"
	KindDevinfoVerify      Kind = "devinfo_verify"
)

// NormalizeKind maps accepted spelling aliases (such as "devinfo-verify" from C12) to the
// canonical Kind string persisted in SQLite and scheduler registries.
func NormalizeKind(k Kind) Kind {
	s := strings.TrimSpace(string(k))
	if s == "devinfo-verify" {
		return KindDevinfoVerify
	}
	return Kind(s)
}

// Valid reports whether k is a recognized build job kind.
func (k Kind) Valid() bool {
	switch NormalizeKind(k) {
	case KindCompile, KindTest, KindUITest, KindPackage, KindPackagePreview,
		KindWindows, KindMaintenance, KindRelease, KindUpload,
		KindSigningMaintenance, KindDevinfoVerify:
		return true
	default:
		return false
	}
}

// IsHubOnly reports whether k may only ever execute on the hub (never on a build node or cloud
// runner). Per Dev Plan §0.2 item 19, R9, and Master Plan C12: `upload`, `maintenance`, and
// `devinfo_verify` never leave the hub.
func (k Kind) IsHubOnly() bool {
	switch NormalizeKind(k) {
	case KindUpload, KindMaintenance, KindDevinfoVerify:
		return true
	default:
		return false
	}
}

// RequiresSignOff reports whether k enters state Held awaiting release-manager sign-off (R6, R30).
func (k Kind) RequiresSignOff() bool {
	switch NormalizeKind(k) {
	case KindRelease, KindUpload, KindSigningMaintenance:
		return true
	default:
		return false
	}
}

// RequiredApprovals returns the number of distinct approvers needed before k leaves Held (R6, R30).
func (k Kind) RequiredApprovals() int {
	switch NormalizeKind(k) {
	case KindSigningMaintenance:
		return 2
	case KindRelease, KindUpload:
		return 1
	default:
		return 0
	}
}

// CanAutoRequeueOnNodeLoss reports whether an Interrupted job on a lost node may be re-queued once
// automatically (R8, Master Plan Part 21.9). Side-effecting / signing kinds are never re-queued.
func (k Kind) CanAutoRequeueOnNodeLoss() bool {
	switch NormalizeKind(k) {
	case KindCompile, KindTest, KindUITest, KindWindows:
		return true
	default:
		return false
	}
}

// DefaultTimeout returns the Dev Plan §4.2 default timeout for k.
func (k Kind) DefaultTimeout() time.Duration {
	switch NormalizeKind(k) {
	case KindCompile, KindPackagePreview, KindUpload, KindDevinfoVerify:
		return 20 * time.Minute
	case KindTest, KindSigningMaintenance:
		return 30 * time.Minute
	case KindUITest, KindPackage, KindWindows, KindRelease:
		return 45 * time.Minute
	case KindMaintenance:
		return 60 * time.Minute
	default:
		return 20 * time.Minute
	}
}

// State is the lifecycle state persisted in SQLite build_job.state (Master Plan 7.4, R17).
type State string

const (
	StateQueued      State = "Queued"
	StateHeld        State = "Held"
	StatePreparing   State = "Preparing"
	StateRunning     State = "Running"
	StateSucceeded   State = "Succeeded"
	StateFailed      State = "Failed"
	StateCancelled   State = "Cancelled"
	StateTimedOut    State = "Timed out"
	StateInterrupted State = "Interrupted"
	StateReplaced    State = "Replaced"
)

// IsTerminal reports whether s is a finished job state.
func (s State) IsTerminal() bool {
	switch s {
	case StateSucceeded, StateFailed, StateCancelled, StateTimedOut, StateInterrupted, StateReplaced:
		return true
	default:
		return false
	}
}

// IsActive reports whether s occupies or waits in the queue.
func (s State) IsActive() bool {
	switch s {
	case StateQueued, StateHeld, StatePreparing, StateRunning:
		return true
	default:
		return false
	}
}

// Priority is the queue ordering tier persisted in SQLite build_job.priority (Dev Plan §4.3).
type Priority string

const (
	PriorityP0          Priority = "P0"
	PriorityMaintenance Priority = "maintenance"
	PriorityNormal      Priority = "normal"
	PriorityBackground  Priority = "background"
)

// Rank returns the sort rank (lower executes first: P0 < maintenance < normal < background).
func (p Priority) Rank() int {
	switch p {
	case PriorityP0:
		return 0
	case PriorityMaintenance:
		return 1
	case PriorityNormal:
		return 2
	case PriorityBackground:
		return 3
	default:
		return 2
	}
}

// Valid reports whether p is a valid Priority value.
func (p Priority) Valid() bool {
	switch p {
	case PriorityP0, PriorityMaintenance, PriorityNormal, PriorityBackground:
		return true
	default:
		return false
	}
}

// ResourceClass is the job memory/compute tier (Dev Plan §19.6, R17).
type ResourceClass string

const (
	ClassLight    ResourceClass = "light"
	ClassStandard ResourceClass = "standard"
	ClassHeavy    ResourceClass = "heavy"
)

// Heavy job type identifiers resolved on heavy jobs (Dev Plan §19.16, WP-035).
const (
	HeavyTypeIOSSimTest       = "ios_sim_test"
	HeavyTypeTVOSSimTest      = "tvos_sim_test"
	HeavyTypeAppleUITest      = "apple_ui_test"
	HeavyTypeScreenshots      = "screenshots"
	HeavyTypeXcodeCleanBuild  = "xcode_clean_build"
	HeavyTypeGradleCleanBuild = "gradle_clean_build"
	HeavyTypeAndroidEmulator  = "android_emulator_test"
	HeavyTypeWindows          = "windows"
	HeavyTypeCustom           = "custom_heavy"
)

// Route constants persisted in SQLite build_job.route (R17).
const (
	RouteHub    = "hub"
	RouteWindow = "window"
)

// RoutePrefix constants for node and cloud routes.
const (
	RouteNodePrefix  = "node:"
	RouteCloudPrefix = "cloud:"
)

// RouteReason keys shown in P08 / stream Route.reason_key (Dev Plan §19.7).
const (
	RouteReasonHub         = "route.hub"
	RouteReasonNode        = "route.node"
	RouteReasonNodeWaiting = "route.node_waiting"
	RouteReasonCloud       = "route.cloud"
	RouteReasonWindow      = "route.window"
	RouteReasonManual      = "route.manual"
)

// Canonical build_job end and wait reasons (contracts/errors.md, R1, R13, R14, R56).
const (
	EndReasonPrepareFailed               = "prepare_failed"
	EndReasonToolchainMissing            = "toolchain_missing"
	EndReasonTimedOut                    = "timed_out"
	EndReasonCancelled                   = "cancelled"
	EndReasonHubRestarted                = "hub_restarted"
	EndReasonNoHeavyBuilder              = "no_heavy_builder"
	EndReasonNoWindowsBuilder            = "no_windows_builder"
	EndReasonNoTrustedWindowsSigner      = "no_trusted_windows_signer"
	EndReasonDeveloperAccountUnconfirmed = "developer_account_unconfirmed"
	EndReasonMemoryBudgetExceeded        = "memory_budget_exceeded"
	EndReasonNodeOffline                 = "node_offline"
	EndReasonSigningNotAllowedHere       = "signing_not_allowed_here"

	WaitReasonSlotBusy        = "slot_busy"
	WaitReasonPaused          = "paused"
	WaitReasonKillSwitch      = "kill_switch"
	WaitReasonDiskGuard       = "disk_guard"
	WaitReasonMemoryGuard     = "memory_guard"
	WaitReasonPower           = "power"
	WaitReasonHeavyWindow     = "heavy_window"
	WaitReasonNodeOffline     = "node_offline"
	WaitReasonNodeBusy        = "node_busy"
	WaitReasonCloudBusy       = "cloud_busy"
	WaitReasonSignoffRequired = "signoff_required"
)

// Operational defaults (Master Plan C12, C13, Dev Plan §4.2, §4.3, R7, R48).
const (
	MaxTimeoutDuration       = 90 * time.Minute
	DefaultMaxQueuedThread   = 10
	DefaultMaxQueuedTotal    = 200
	DefaultLogTailBytes      = 64 * 1024
	DefaultClaimPollTimeout  = 30 * time.Second
	DefaultMaxLogRangeBytes  = 8 << 20 // 8 MiB per GetJobLog call (build.proto)
	DefaultApprovalTTL       = 24 * time.Hour
	DefaultETASampleLimit    = 20
	DefaultETAMinSamples     = 3
	DefaultMinRemainingETA   = 30 * time.Second // Dev Plan §4.3: never below 30 s
	DefaultOverflowAfterLean = 120 * time.Second
	DefaultOverflowAfterStd  = 300 * time.Second
	DefaultHeavyTimeoutLean  = 60 * time.Minute // Master Plan C12: lean heavy timeout 60m
	DefaultHeavyTimeoutStd   = 45 * time.Minute
)

// WireError implements internal/api.WireError without importing internal/api.
type WireError struct {
	Code    connect.Code
	Reason  string
	Message string
	Cause   error
}

func (e *WireError) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("buildq: %s/%s: %s", e.Code, e.Reason, e.Message)
	}
	return fmt.Sprintf("buildq: %s: %s", e.Code, e.Message)
}

func (e *WireError) Unwrap() error          { return e.Cause }
func (e *WireError) WireCode() connect.Code { return e.Code }
func (e *WireError) WireReason() string     { return e.Reason }
func (e *WireError) WireMessage() string    { return e.Message }

// Sentinel errors for callers inspecting errors.Is.
var (
	ErrNotFound                    = &WireError{Code: connect.CodeNotFound, Message: "build job not found"}
	ErrQueueFull                   = &WireError{Code: connect.CodeResourceExhausted, Reason: "queue_full", Message: "build queue is full"}
	ErrUnauthenticated             = &WireError{Code: connect.CodeUnauthenticated, Reason: "token_expired", Message: "missing or invalid turn token"}
	ErrPermission                  = &WireError{Code: connect.CodePermissionDenied, Reason: "role", Message: "permission denied"}
	ErrReleaseManagerRequired      = &WireError{Code: connect.CodePermissionDenied, Reason: "release_manager_required", Message: "release_manager role is required"}
	ErrSelfConfirm                 = &WireError{Code: connect.CodePermissionDenied, Reason: "self_confirm", Message: "initiator cannot confirm their own two-person action"}
	ErrInvalidArgument             = &WireError{Code: connect.CodeInvalidArgument, Message: "invalid build job request"}
	ErrNoHeavyBuilder              = &WireError{Code: connect.CodeFailedPrecondition, Reason: EndReasonNoHeavyBuilder, Message: "this heavy job requires a build node or an enabled cloud runner on this hub"}
	ErrNoWindowsBuilder            = &WireError{Code: connect.CodeFailedPrecondition, Reason: EndReasonNoWindowsBuilder, Message: "no Windows build node or enabled cloud runner is available"}
	ErrNoTrustedWindowsSigner      = &WireError{Code: connect.CodeFailedPrecondition, Reason: EndReasonNoTrustedWindowsSigner, Message: "no trusted Windows signing node is available"}
	ErrDeveloperAccountUnconfirmed = &WireError{Code: connect.CodeFailedPrecondition, Reason: EndReasonDeveloperAccountUnconfirmed, Message: "developer account must be confirmed before running signing jobs"}
)

func invalidArg(msg string) error {
	return &WireError{Code: connect.CodeInvalidArgument, Message: msg}
}

func notFoundErr(jobID string) error {
	return &WireError{Code: connect.CodeNotFound, Message: fmt.Sprintf("build job %q not found", jobID)}
}

// UntrackedFile carries an untracked workspace file captured by guild-shim (Dev Plan §4.4).
type UntrackedFile struct {
	Path string `json:"path"` // slash-separated relative path inside repo root
	Mode uint32 `json:"mode"` // file mode bits (e.g. 0644 or 0755)
	Data []byte `json:"data"`
}

// Artifact describes a build artifact stored in the blob store (never a secret).
type Artifact struct {
	Name           string `json:"name"`
	SHA256         string `json:"sha256"`
	SizeBytes      int64  `json:"size_bytes"`
	RetentionClass string `json:"retention_class,omitempty"`
}

// SigningInfo holds non-secret signing metadata persisted in build_job.signing (R17, R45).
type SigningInfo struct {
	AppKey        string `json:"app_key,omitempty"`
	Platform      string `json:"platform,omitempty"` // "apple" | "google_play" | "windows" | ...
	Channel       string `json:"channel,omitempty"`  // "testflight" | "app-store" | "play-internal" | "apk" | ...
	Method        string `json:"method,omitempty"`   // "app-store" | "developer-id" | "play-upload" | "local_pfx" | "none"
	DevinfoCommit string `json:"devinfo_commit,omitempty"`
	Label         string `json:"label,omitempty"` // "signed" | "test_signed" | "unsigned"
}

// FormatSummary renders the canonical human-readable `build_job.signing_summary` string (C12).
func (s *SigningInfo) FormatSummary() string {
	if s == nil {
		return ""
	}
	parts := make([]string, 0, 3)
	if s.AppKey != "" {
		parts = append(parts, s.AppKey)
	}
	if s.Method != "" {
		parts = append(parts, s.Method)
	} else if s.Label != "" {
		parts = append(parts, s.Label)
	}
	if s.DevinfoCommit != "" {
		commit := s.DevinfoCommit
		if len(commit) > 7 {
			commit = commit[:7]
		}
		parts = append(parts, "devinfo "+commit)
	}
	if len(parts) == 0 {
		return ""
	}
	return "Signed with: " + strings.Join(parts, " · ")
}

// ManualWindowInfo records who started "Run heavy jobs now" and when (R14, R48).
type ManualWindowInfo struct {
	By     string `json:"by"`
	ByName string `json:"by_name,omitempty"`
	At     int64  `json:"at"`
}

// Job is the canonical in-memory and SQLite representation of one build_job row.
type Job struct {
	ID             string
	Kind           Kind
	ProjectID      string
	ThreadID       string
	TurnID         string
	InitiatorID    string
	Priority       Priority
	State          State
	EnqueuedAt     int64 // ms UTC
	StartedAt      *int64
	EndedAt        *int64
	Cmd            string
	Tool           string   // optional parsed tool name (e.g. "go", "xcodebuild")
	Args           []string // optional exact argv passed to tool
	CwdRel         string
	Branch         string // optional branch name for coalescing & signing ref context
	RepoPath       string // local repository path for detached git worktree (in-memory runner hint)
	WorkDir        string // direct non-git workspace dir for test/standalone compile jobs
	SrcCommit      string
	SrcPatchBlob   string
	Patch          []byte // transient patch payload delivered to runner
	Untracked      []UntrackedFile
	Toolchain      string
	TimeoutS       int32
	ExitCode       *int32
	LogBlob        string
	Summary        string
	Artifacts      []Artifact
	ReplacedBy     string
	CoalesceKey    string
	ResourceClass  ResourceClass
	HeavyType      string   // Dev Plan §19.16 heavy job type (empty unless heavy)
	JobTypeID      string   // Master Plan C12 `<project>:<heavy_type>`
	Requires       []string // capability list (e.g. `sim:iOS-27`, `windows:msbuild`)
	PinnedNode     string   // optional guild.yaml build.pin.<kind> (node ID, name, or "any")
	Route          string   // "hub" | "node:<id>" | "cloud:<id>" | "window"
	RouteLabel     string   // "hub" | "node: <name>" | "cloud: <runner name>" | "window"
	RouteReasonKey string   // "route.hub" | "route.node" | "route.cloud" | "route.window" | ...
	CloudRunnerID  string
	CloudRunner    string // display name for `cloud: <name>` (R42)
	RanOn          string
	NodeID         string
	NodeName       string
	WaitReason     string
	Detached       bool
	NeedsSigning   bool
	Signing        *SigningInfo
	DevinfoCommit  string
	BuildNumber    *int64
	SigningSummary string
	RetryOf        string
	EndReason      string
	Position       int32
	EtaAt          *int64
	NodeRequired   bool
	ManualWindow   *ManualWindowInfo
	Title          string
	AppKey         string
	Channel        string
	OrderHint      int64 // optional within-priority manual reorder tiebreaker (0 = default)
}

// SubmitSpec describes a job submission from Connect RPC, guild-shim, or internal callers.
type SubmitSpec struct {
	IdempotencyKey string
	Kind           Kind
	ProjectID      string
	ThreadID       string
	TurnID         string
	InitiatorID    string
	RepositoryID   string
	RepoPath       string
	WorkDir        string
	Branch         string
	SrcCommit      string
	Patch          []byte
	SrcPatchBlob   string
	Untracked      []UntrackedFile
	Tool           string
	Args           []string
	Cmd            string
	CwdRel         string
	Toolchain      string
	Priority       Priority
	TimeoutS       int32
	Title          string
	RetryOf        string
	Overrides      *ClassifyOverrides
	Requires       []string     // extra required capabilities from `.guildhall/toolchains.yml`
	PinnedNode     string       // explicit node pin (`guild.yaml` `build.pin.<kind>`)
	NeedsSigning   bool         // true for signed `package` (always true for release/upload/signing_maintenance)
	AppKey         string       // app identity key from `guild.yaml`
	Platform       string       // "apple" | "google_play" | "windows" | ...
	Channel        string       // "testflight" | "app-store" | "play-internal" | "apk" | ...
	Signing        *SigningInfo // optional pre-populated non-secret signing metadata
	BuildNumber    *int64
	NodeRequired   bool // optional explicit node_required flag (e.g. caller-known)
	NoCoalesce     bool // opt out of coalescing for this submission
	PreApproved    bool // internal/system submissions already signed off
}

// QueueStatus summarizes queue pause state and active counts.
type QueueStatus struct {
	Paused       bool              `json:"paused"`
	PausedBy     string            `json:"paused_by,omitempty"`
	PausedAt     *int64            `json:"paused_at,omitempty"`
	PauseReason  string            `json:"pause_reason,omitempty"`
	Length       int32             `json:"length"`
	RunningJobID string            `json:"running_job_id,omitempty"`
	ManualWindow *ManualWindowInfo `json:"manual_window,omitempty"`
}

// ClaimedJob is the payload handed to guild-buildd, a build node, or a cloud runner when a slot
// claims a job.
type ClaimedJob struct {
	JobID         string          `json:"job_id"`
	Kind          Kind            `json:"kind"`
	ResourceClass ResourceClass   `json:"resource_class"`
	HeavyType     string          `json:"heavy_type,omitempty"`
	Route         string          `json:"route,omitempty"`
	RouteLabel    string          `json:"route_label,omitempty"`
	NodeID        string          `json:"node_id,omitempty"`
	CloudRunnerID string          `json:"cloud_runner_id,omitempty"`
	NeedsSigning  bool            `json:"needs_signing,omitempty"`
	Requires      []string        `json:"requires,omitempty"`
	Tool          string          `json:"tool,omitempty"`
	Args          []string        `json:"args,omitempty"`
	Cmd           string          `json:"cmd"`
	CwdRel        string          `json:"cwd_rel,omitempty"`
	RepoPath      string          `json:"repo_path,omitempty"`
	WorkDir       string          `json:"work_dir,omitempty"`
	SrcCommit     string          `json:"src_commit,omitempty"`
	Patch         []byte          `json:"patch,omitempty"`
	Untracked     []UntrackedFile `json:"untracked,omitempty"`
	Toolchain     string          `json:"toolchain,omitempty"`
	TimeoutS      int32           `json:"timeout_s"`
}

// FinishReport is sent by guild-buildd, a node, or a cloud runner when a job completes or fails.
type FinishReport struct {
	State          State        `json:"state"`
	ExitCode       int32        `json:"exit_code"`
	EndReason      string       `json:"end_reason,omitempty"`
	Summary        string       `json:"summary,omitempty"`
	DurationMs     int64        `json:"duration_ms,omitempty"`
	Artifacts      []Artifact   `json:"artifacts,omitempty"`
	SigningSummary string       `json:"signing_summary,omitempty"`
	SignedWith     *SigningInfo `json:"signed_with,omitempty"`
}

// LogChunk is one batched output chunk sent by guild-buildd (every ~200 ms) and streamed to shims.
type LogChunk struct {
	JobID  string `json:"job_id"`
	Seq    int64  `json:"seq"`
	Offset int64  `json:"offset"`
	Stream string `json:"stream,omitempty"` // "stdout" or "stderr"
	Data   []byte `json:"data"`
}

// JobUpdate is an in-process notification emitted to live waiters (e.g. guild-shim).
type JobUpdate struct {
	Type       string `json:"type"` // "position" | "state" | "log" | "ended" | "replaced"
	JobID      string `json:"job_id"`
	State      State  `json:"state,omitempty"`
	Position   int32  `json:"position,omitempty"`
	EtaAt      *int64 `json:"eta_at,omitempty"`
	Route      string `json:"route,omitempty"`
	RouteLabel string `json:"route_label,omitempty"`
	WaitReason string `json:"wait_reason,omitempty"`
	Offset     int64  `json:"offset,omitempty"`
	Stream     string `json:"stream,omitempty"`
	Data       []byte `json:"data,omitempty"`
	ExitCode   *int32 `json:"exit_code,omitempty"`
	EndReason  string `json:"end_reason,omitempty"`
	Summary    string `json:"summary,omitempty"`
	ReplacedBy string `json:"replaced_by,omitempty"`
}

// ToProto converts Job into the wire protobuf guildhall.v1.BuildJob.
func (j *Job) ToProto() *v1.BuildJob {
	if j == nil {
		return nil
	}
	pb := &v1.BuildJob{
		Id:            j.ID,
		Kind:          KindToProto(j.Kind),
		ProjectId:     j.ProjectID,
		ThreadId:      j.ThreadID,
		TurnId:        j.TurnID,
		InitiatorId:   j.InitiatorID,
		Priority:      PriorityToProto(j.Priority),
		State:         StateToProto(j.State),
		EnqueuedAt:    j.EnqueuedAt,
		Cmd:           j.Cmd,
		CwdRel:        j.CwdRel,
		SrcCommit:     j.SrcCommit,
		TimeoutS:      j.TimeoutS,
		Summary:       j.Summary,
		ReplacedBy:    j.ReplacedBy,
		ResourceClass: ResourceClassToProto(j.ResourceClass),
		Route:         j.routeProto(),
		NodeId:        j.NodeID,
		NodeName:      j.NodeName,
		RanOn:         j.RanOn,
		WaitingReason: j.WaitReason,
		NeedsSigning:  j.NeedsSigning,
		RetryOf:       j.RetryOf,
		EndReason:     j.EndReason,
		Position:      j.Position,
		NodeRequired:  j.NodeRequired,
		HeavyType:     j.HeavyType,
		Requires:      append([]string(nil), j.Requires...),
		Title:         j.Title,
		AppKey:        j.AppKey,
		Channel:       j.Channel,
	}
	if len(j.Artifacts) > 0 {
		pb.Artifacts = make([]*v1.Artifact, 0, len(j.Artifacts))
		for _, a := range j.Artifacts {
			pb.Artifacts = append(pb.Artifacts, &v1.Artifact{
				Name:           a.Name,
				Sha256:         a.SHA256,
				SizeBytes:      a.SizeBytes,
				RetentionClass: a.RetentionClass,
			})
		}
	}
	if j.StartedAt != nil {
		pb.StartedAt = proto.Int64(*j.StartedAt)
	}
	if j.EndedAt != nil {
		pb.EndedAt = proto.Int64(*j.EndedAt)
	}
	if j.ExitCode != nil {
		pb.ExitCode = proto.Int32(*j.ExitCode)
	}
	if j.EtaAt != nil {
		pb.EtaAt = proto.Int64(*j.EtaAt)
	}
	if j.BuildNumber != nil {
		pb.BuildNumber = proto.Int64(*j.BuildNumber)
	}
	if j.Signing != nil || j.DevinfoCommit != "" || j.SigningSummary != "" {
		sw := &v1.SignedWith{
			AppKey:        j.AppKey,
			DevinfoCommit: j.DevinfoCommit,
		}
		if j.Signing != nil {
			if j.Signing.AppKey != "" {
				sw.AppKey = j.Signing.AppKey
			}
			sw.Method = j.Signing.Method
			if j.Signing.DevinfoCommit != "" {
				sw.DevinfoCommit = j.Signing.DevinfoCommit
			}
			sw.Label = j.Signing.Label
		}
		pb.SignedWith = sw
	}
	if j.ManualWindow != nil {
		pb.ManualWindow = &v1.ManualWindow{
			By:     j.ManualWindow.By,
			ByName: j.ManualWindow.ByName,
			At:     j.ManualWindow.At,
		}
	}
	return pb
}

func (j *Job) routeProto() *v1.Route {
	r := routeToProto(j.Route, j.RouteLabel, j.NodeID)
	if j.NodeName != "" {
		r.NodeName = j.NodeName
	}
	if j.CloudRunnerID != "" {
		r.CloudRunnerId = j.CloudRunnerID
	}
	if j.CloudRunner != "" {
		r.CloudRunnerName = j.CloudRunner
	}
	if j.RouteReasonKey != "" {
		r.ReasonKey = j.RouteReasonKey
	}
	return r
}

// ToProto converts QueueStatus into guildhall.v1.QueueStatus.
func (s QueueStatus) ToProto() *v1.QueueStatus {
	pb := &v1.QueueStatus{
		Paused:       s.Paused,
		PausedBy:     s.PausedBy,
		Length:       s.Length,
		RunningJobId: s.RunningJobID,
	}
	if s.PausedAt != nil {
		pb.PausedAt = proto.Int64(*s.PausedAt)
	}
	if s.ManualWindow != nil {
		pb.ManualWindow = &v1.ManualWindow{
			By:     s.ManualWindow.By,
			ByName: s.ManualWindow.ByName,
			At:     s.ManualWindow.At,
		}
	}
	return pb
}

func routeToProto(route, label, nodeID string) *v1.Route {
	if route == "" {
		route = RouteHub
	}
	if label == "" {
		label = route
	}
	r := &v1.Route{
		Label:  label,
		NodeId: nodeID,
	}
	switch {
	case route == RouteHub:
		r.Kind = v1.RouteKind_ROUTE_KIND_HUB
		r.ReasonKey = RouteReasonHub
	case route == RouteWindow:
		r.Kind = v1.RouteKind_ROUTE_KIND_WINDOW
		r.ReasonKey = RouteReasonWindow
	case strings.HasPrefix(route, RouteNodePrefix):
		r.Kind = v1.RouteKind_ROUTE_KIND_NODE
		if r.NodeId == "" {
			r.NodeId = strings.TrimPrefix(route, RouteNodePrefix)
		}
		r.ReasonKey = RouteReasonNode
	case strings.HasPrefix(route, RouteCloudPrefix):
		r.Kind = v1.RouteKind_ROUTE_KIND_CLOUD
		r.CloudRunnerId = strings.TrimPrefix(route, RouteCloudPrefix)
		r.ReasonKey = RouteReasonCloud
	default:
		r.Kind = v1.RouteKind_ROUTE_KIND_HUB
		r.ReasonKey = RouteReasonHub
	}
	return r
}

// KindToProto converts Kind to v1.JobKind.
func KindToProto(k Kind) v1.JobKind {
	switch NormalizeKind(k) {
	case KindCompile:
		return v1.JobKind_JOB_KIND_COMPILE
	case KindTest:
		return v1.JobKind_JOB_KIND_TEST
	case KindUITest:
		return v1.JobKind_JOB_KIND_UI_TEST
	case KindPackage:
		return v1.JobKind_JOB_KIND_PACKAGE
	case KindPackagePreview:
		return v1.JobKind_JOB_KIND_PACKAGE_PREVIEW
	case KindWindows:
		return v1.JobKind_JOB_KIND_WINDOWS
	case KindMaintenance:
		return v1.JobKind_JOB_KIND_MAINTENANCE
	case KindRelease:
		return v1.JobKind_JOB_KIND_RELEASE
	case KindUpload:
		return v1.JobKind_JOB_KIND_UPLOAD
	case KindSigningMaintenance:
		return v1.JobKind_JOB_KIND_SIGNING_MAINTENANCE
	default:
		return v1.JobKind_JOB_KIND_UNSPECIFIED
	}
}

// KindFromProto converts v1.JobKind to Kind.
func KindFromProto(k v1.JobKind) Kind {
	switch k {
	case v1.JobKind_JOB_KIND_COMPILE:
		return KindCompile
	case v1.JobKind_JOB_KIND_TEST:
		return KindTest
	case v1.JobKind_JOB_KIND_UI_TEST:
		return KindUITest
	case v1.JobKind_JOB_KIND_PACKAGE:
		return KindPackage
	case v1.JobKind_JOB_KIND_PACKAGE_PREVIEW:
		return KindPackagePreview
	case v1.JobKind_JOB_KIND_WINDOWS:
		return KindWindows
	case v1.JobKind_JOB_KIND_MAINTENANCE:
		return KindMaintenance
	case v1.JobKind_JOB_KIND_RELEASE:
		return KindRelease
	case v1.JobKind_JOB_KIND_UPLOAD:
		return KindUpload
	case v1.JobKind_JOB_KIND_SIGNING_MAINTENANCE:
		return KindSigningMaintenance
	default:
		return ""
	}
}

// PlatformFromProto converts v1.AppPlatform to the canonical platform string used by devaccounts.
func PlatformFromProto(p v1.AppPlatform) string {
	switch p {
	case v1.AppPlatform_APP_PLATFORM_APPLE:
		return "apple"
	case v1.AppPlatform_APP_PLATFORM_ANDROID:
		return "google_play"
	case v1.AppPlatform_APP_PLATFORM_WINDOWS:
		return "windows"
	case v1.AppPlatform_APP_PLATFORM_WEB:
		return "web"
	default:
		return ""
	}
}

// StateToProto converts State to v1.JobState.
func StateToProto(s State) v1.JobState {
	switch s {
	case StateQueued:
		return v1.JobState_JOB_STATE_QUEUED
	case StateHeld:
		return v1.JobState_JOB_STATE_HELD
	case StatePreparing:
		return v1.JobState_JOB_STATE_PREPARING
	case StateRunning:
		return v1.JobState_JOB_STATE_RUNNING
	case StateSucceeded:
		return v1.JobState_JOB_STATE_SUCCEEDED
	case StateFailed:
		return v1.JobState_JOB_STATE_FAILED
	case StateCancelled:
		return v1.JobState_JOB_STATE_CANCELLED
	case StateTimedOut:
		return v1.JobState_JOB_STATE_TIMED_OUT
	case StateInterrupted:
		return v1.JobState_JOB_STATE_INTERRUPTED
	case StateReplaced:
		return v1.JobState_JOB_STATE_REPLACED
	default:
		return v1.JobState_JOB_STATE_UNSPECIFIED
	}
}

// PriorityToProto converts Priority to v1.JobPriority.
func PriorityToProto(p Priority) v1.JobPriority {
	switch p {
	case PriorityP0:
		return v1.JobPriority_JOB_PRIORITY_P0
	case PriorityMaintenance:
		return v1.JobPriority_JOB_PRIORITY_MAINTENANCE
	case PriorityNormal:
		return v1.JobPriority_JOB_PRIORITY_NORMAL
	case PriorityBackground:
		return v1.JobPriority_JOB_PRIORITY_BACKGROUND
	default:
		return v1.JobPriority_JOB_PRIORITY_NORMAL
	}
}

// PriorityFromProto converts v1.JobPriority to Priority.
func PriorityFromProto(p v1.JobPriority) Priority {
	switch p {
	case v1.JobPriority_JOB_PRIORITY_P0:
		return PriorityP0
	case v1.JobPriority_JOB_PRIORITY_MAINTENANCE:
		return PriorityMaintenance
	case v1.JobPriority_JOB_PRIORITY_NORMAL:
		return PriorityNormal
	case v1.JobPriority_JOB_PRIORITY_BACKGROUND:
		return PriorityBackground
	default:
		return PriorityNormal
	}
}

// ResourceClassToProto converts ResourceClass to v1.ResourceClass.
func ResourceClassToProto(rc ResourceClass) v1.ResourceClass {
	switch rc {
	case ClassLight:
		return v1.ResourceClass_RESOURCE_CLASS_LIGHT
	case ClassStandard:
		return v1.ResourceClass_RESOURCE_CLASS_STANDARD
	case ClassHeavy:
		return v1.ResourceClass_RESOURCE_CLASS_HEAVY
	default:
		return v1.ResourceClass_RESOURCE_CLASS_STANDARD
	}
}

func cloneJob(j *Job) *Job {
	if j == nil {
		return nil
	}
	cp := *j
	if j.StartedAt != nil {
		v := *j.StartedAt
		cp.StartedAt = &v
	}
	if j.EndedAt != nil {
		v := *j.EndedAt
		cp.EndedAt = &v
	}
	if j.ExitCode != nil {
		v := *j.ExitCode
		cp.ExitCode = &v
	}
	if j.EtaAt != nil {
		v := *j.EtaAt
		cp.EtaAt = &v
	}
	if j.BuildNumber != nil {
		v := *j.BuildNumber
		cp.BuildNumber = &v
	}
	if j.Signing != nil {
		s := *j.Signing
		cp.Signing = &s
	}
	if j.ManualWindow != nil {
		mw := *j.ManualWindow
		cp.ManualWindow = &mw
	}
	if len(j.Args) > 0 {
		cp.Args = append([]string(nil), j.Args...)
	}
	if len(j.Requires) > 0 {
		cp.Requires = append([]string(nil), j.Requires...)
	}
	if len(j.Artifacts) > 0 {
		cp.Artifacts = append([]Artifact(nil), j.Artifacts...)
	}
	if len(j.Patch) > 0 {
		cp.Patch = append([]byte(nil), j.Patch...)
	}
	if len(j.Untracked) > 0 {
		cp.Untracked = make([]UntrackedFile, len(j.Untracked))
		for i, u := range j.Untracked {
			cp.Untracked[i] = UntrackedFile{
				Path: u.Path,
				Mode: u.Mode,
				Data: append([]byte(nil), u.Data...),
			}
		}
	}
	return &cp
}

// MarshalCommand formats tool and args into a single shell-escaped command string when cmd is empty.
func MarshalCommand(tool string, args []string) string {
	parts := make([]string, 0, 1+len(args))
	if strings.TrimSpace(tool) != "" {
		parts = append(parts, quoteArg(tool))
	}
	for _, a := range args {
		parts = append(parts, quoteArg(a))
	}
	return strings.Join(parts, " ")
}

func quoteArg(s string) string {
	if s == "" {
		return `""`
	}
	needsQuote := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '"' || c == '\'' || c == '\\' {
			needsQuote = true
			break
		}
	}
	if !needsQuote {
		return s
	}
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// asWireError checks whether err carries a canonical wire error and extracts it.
func asWireError(err error) (*WireError, bool) {
	var we *WireError
	if errors.As(err, &we) {
		return we, true
	}
	return nil, false
}

// jsonErrorPayload is the wire error body returned by internal HTTP endpoints (/runner/v1, /internal/shim/v1).
type jsonErrorPayload struct {
	Code    string `json:"code"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message"`
}

func encodeJSONError(code, reason, msg string) []byte {
	b, _ := json.Marshal(jsonErrorPayload{Code: code, Reason: reason, Message: msg})
	return b
}
