package winbuild

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Canonical wire error reasons and operational defaults (R1, R24, R26, Dev Plan §4.6, §20).
const (
	ReasonWindowsVMUnavailable = "windows_vm_unavailable"
	ReasonNoWindowsBuilder     = "no_windows_builder"
	ReasonSigningNotAllowed    = "signing_not_allowed_here"
	ReasonPrepareFailed        = "prepare_failed"
	ReasonToolchainMissing     = "toolchain_missing"
	ReasonArtifactFailed       = "artifact_upload_failed"

	AlertKindNodeUnhealthy = "node_unhealthy"
	AlertSubjectWindowsVM  = "windows-vm"

	DefaultAgentListenAddr    = "127.0.0.1:8490"
	DefaultHealthTimeout      = 90 * time.Second // Dev Plan §4.6 (<= 90 s)
	DefaultHealthPollInterval = 250 * time.Millisecond
	DefaultSuspendTimeout     = 60 * time.Second
	DefaultLogBatchInterval   = 200 * time.Millisecond
	DefaultJobTimeout         = 30 * time.Minute
	DefaultMaxArchiveBytes    = int64(2) << 30 // 2 GiB
	DefaultMaxArchiveFiles    = 50_000
	DefaultMaxArtifactBytes   = int64(4) << 30 // 4 GiB per artifact (R26)
	DefaultMaxJobArtifacts    = int64(8) << 30 // 8 GiB per job (R26)
	DefaultDiskGuardPct       = 85.0           // R26: refuse jobs at >= 85% disk used
	DefaultCacheCapBytes      = int64(30) << 30
	DefaultHeartbeatInterval  = 10 * time.Second
	DefaultNodeVersion        = "0.4.0-wp118"
)

// Job outcome strings mirroring build_job / NodeJobOutcome semantics.
const (
	OutcomeSucceeded = "succeeded"
	OutcomeFailed    = "failed"
	OutcomeTimedOut  = "timed_out"
	OutcomeCancelled = "cancelled"
)

// Sentinel errors for callers inspecting with errors.Is.
var (
	ErrWindowsVMUnavailable = errors.New("winbuild: " + ReasonWindowsVMUnavailable)
	ErrNoWindowsBuilder     = errors.New("winbuild: " + ReasonNoWindowsBuilder)
	ErrSigningNotAllowed    = errors.New("winbuild: " + ReasonSigningNotAllowed)
	ErrPathTraversal        = errors.New("winbuild: archive or path traversal rejected")
	ErrArchiveTooLarge      = errors.New("winbuild: source archive exceeds maximum size")
	ErrArtifactTooLarge     = errors.New("winbuild: artifact exceeds maximum size")
)

// ReasonError attaches a canonical lower_snake Guild Hall wire reason (R1) to a domain error.
type ReasonError struct {
	Reason  string
	Message string
	Hint    string
	Cause   error
}

func (e *ReasonError) Error() string {
	if e.Hint != "" {
		return fmt.Sprintf("%s: %s (%s)", e.Reason, e.Message, e.Hint)
	}
	return fmt.Sprintf("%s: %s", e.Reason, e.Message)
}

func (e *ReasonError) Unwrap() error { return e.Cause }

// WireReason returns the lower_snake canonical wire error reason (R1).
func (e *ReasonError) WireReason() string { return e.Reason }

// SigningMaterial carries an ephemeral PFX certificate and password delivered strictly over a
// private job channel when trusted_signing == true (WP-118, WP-120). Callers MUST call Zero()
// once signing finishes.
type SigningMaterial struct {
	PFXBytes     []byte `json:"pfx_bytes,omitempty"`
	Password     string `json:"password,omitempty"`
	TimestampURL string `json:"timestamp_url,omitempty"`
	Description  string `json:"description,omitempty"`
	// TargetGlobs selects artifacts to sign (e.g. "*.msix", "*.exe"); empty signs all .msix/.exe/.dll artifacts.
	TargetGlobs []string `json:"target_globs,omitempty"`
	// VerifySignature runs `signtool verify /pa` after signing when true.
	VerifySignature bool `json:"verify_signature,omitempty"`
}

// Zero overwrites PFX bytes in place and clears the password reference.
func (s *SigningMaterial) Zero() {
	if s == nil {
		return
	}
	ZeroBytes(s.PFXBytes)
	s.PFXBytes = nil
	s.Password = ""
}

// MSIXOptions configures optional MSIX packaging and R24 version normalization.
type MSIXOptions struct {
	// SourceDir is relative to the job workspace (e.g. "out/msix-layout").
	SourceDir string `json:"source_dir,omitempty"`
	// OutputRel is relative to the job workspace (e.g. "artifacts/GuildHall.App.msix").
	OutputRel string `json:"output_rel,omitempty"`
	// Major and Minor set the MSIX version prefix.
	Major int `json:"major,omitempty"`
	Minor int `json:"minor,omitempty"`
	// BuildNumber is mapped per R24:
	//   - sideload: MAJOR.MINOR.0.<build mod 65536>
	//   - store:    MAJOR.MINOR.<build mod 65536>.0
	BuildNumber int  `json:"build_number,omitempty"`
	StoreTarget bool `json:"store_target,omitempty"`
	// MakeAppxPath optionally overrides makeappx.exe lookup.
	MakeAppxPath string `json:"makeappx_path,omitempty"`
}

// FormatMSIXVersion computes the R24 four-part MSIX version string.
// Sideloaded MSIX sets the 4th field = build mod 65536; Store MSIX sets the 3rd field = build mod 65536
// and the 4th field = 0 (Master Plan Part 20.0 R24).
func FormatMSIXVersion(major, minor, buildNumber int, storeTarget bool) string {
	if major < 0 {
		major = 0
	}
	if minor < 0 {
		minor = 0
	}
	b := buildNumber % 65536
	if b < 0 {
		b += 65536
	}
	if storeTarget {
		return fmt.Sprintf("%d.%d.%d.0", major, minor, b)
	}
	return fmt.Sprintf("%d.%d.0.%d", major, minor, b)
}

// JobRequest describes one Windows (or cross-platform node) build job executed by Runner.
type JobRequest struct {
	JobID          string            `json:"job_id"`
	Kind           string            `json:"kind,omitempty"`
	Command        string            `json:"command,omitempty"`
	Tool           string            `json:"tool,omitempty"`
	Args           []string          `json:"args,omitempty"`
	CwdRel         string            `json:"cwd_rel,omitempty"`
	SourceDir      string            `json:"-"` // pre-populated workspace dir (used by guild-buildd --node)
	Env            map[string]string `json:"env,omitempty"`
	TimeoutS       int32             `json:"timeout_s,omitempty"`
	ArtifactGlobs  []string          `json:"artifact_globs,omitempty"`
	ResultParsers  []string          `json:"result_parsers,omitempty"`
	ToolchainPins  map[string]string `json:"toolchain_pins,omitempty"`
	TrustedSigning bool              `json:"trusted_signing,omitempty"`
	Signing        *SigningMaterial  `json:"signing,omitempty"`
	MSIX           *MSIXOptions      `json:"msix,omitempty"`
}

// ArtifactInfo describes a collected build artifact with its SHA-256 digest and local/download path.
type ArtifactInfo struct {
	Name        string `json:"name"`
	RelPath     string `json:"rel_path,omitempty"`
	AbsPath     string `json:"-"`
	SizeBytes   int64  `json:"size_bytes"`
	SHA256      string `json:"sha256"`
	DownloadURL string `json:"download_url,omitempty"`
	Signed      bool   `json:"signed,omitempty"`
}

// LogChunk represents one scrubbed log batch emitted during job execution.
type LogChunk struct {
	JobID  string `json:"job_id"`
	Seq    int64  `json:"seq"`
	Stream string `json:"stream"` // "stdout" | "stderr"
	Data   string `json:"data"`
	AtMs   int64  `json:"at_ms"`
}

// JobResult is the structured completion record produced by Runner and returned by guild-winagent.
type JobResult struct {
	JobID          string         `json:"job_id"`
	ExitCode       int32          `json:"exit_code"`
	Outcome        string         `json:"outcome"`
	Summary        string         `json:"summary"`
	EndReason      string         `json:"end_reason,omitempty"`
	Logs           string         `json:"logs,omitempty"`
	Artifacts      []ArtifactInfo `json:"artifacts,omitempty"`
	TestSummary    *TRXSummary    `json:"test_summary,omitempty"`
	SignedWith     string         `json:"signed_with,omitempty"`
	MSIXVersion    string         `json:"msix_version,omitempty"`
	DurationMs     int64          `json:"duration_ms"`
	WorkspaceClean bool           `json:"workspace_clean"`
}

// RunHooks receives live streaming callbacks while Runner or VMController executes a job.
type RunHooks struct {
	OnLogChunk func(ctx context.Context, chunk LogChunk) error
	// ArtifactDestDir, when set in VMController/AgentClient, downloads collected artifacts to disk
	// and populates ArtifactInfo.AbsPath after verifying SHA-256.
	ArtifactDestDir string
	// PreserveArtifactsDir, when set in Runner.Execute, copies matched artifacts to this directory
	// before cleaning up the ephemeral job workspace so callers (e.g. winagent) can serve them.
	PreserveArtifactsDir string
	// CancelCh optionally cancels the running command early.
	CancelCh <-chan struct{}
}

// HealthResponse is returned by guild-winagent's `GET /healthz`.
type HealthResponse struct {
	Status       string   `json:"status"`
	Version      string   `json:"version"`
	OS           string   `json:"os"`
	Arch         string   `json:"arch"`
	Capabilities []string `json:"capabilities"`
	Busy         bool     `json:"busy"`
	UptimeMs     int64    `json:"uptime_ms"`
}

// ZeroBytes overwrites every byte of b with 0.
func ZeroBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}
