package signer

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"strings"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

// Operational constants matching Master Plan Part 20.0 (R2, R4, R5, R9, R10), C17, and Dev Plan §21.
const (
	// DefaultTeamID is the single Guild Hall team key used in devinfo_pins (Dev Plan §21.12).
	DefaultTeamID = "default"

	// DefaultRAMDiskSectors is 64 MiB in 512-byte sectors (Master Plan Part 22.8, C17, Dev Plan §21.7.3).
	DefaultRAMDiskSectors int64 = 131072
	// SectorSizeBytes is the standard macOS hdiutil ram:// sector size.
	SectorSizeBytes int64 = 512

	// DefaultRAMDiskPrefix is the volume name prefix for signing RAM disks (WP-031).
	DefaultRAMDiskPrefix = "guildsign-"

	// DefaultTicketTTL is the default single-use signing ticket lifetime.
	DefaultTicketTTL = 10 * time.Minute

	// DefaultMinHashLen is the minimum secret byte length hashed for exact log redaction (C17, §21.8).
	DefaultMinHashLen = 8

	// DefaultCleanupRetries is the retry count for RAM disk detach during cleanup (Master Plan C17).
	DefaultCleanupRetries = 3

	// KeychainService is the macOS login keychain service name for the hub age identity (Dev Plan §21.3 step 8).
	KeychainService = "com.guildhall.signer.age"
	// KeychainAccount is the macOS login keychain account name for the hub age identity.
	KeychainAccount = "hub"
	// LegacyKeychainService is the R5 alternate keychain service name checked as fallback.
	LegacyKeychainService = "guildhall.devinfo.age"

	// DefaultSignerdSocketPath is the production Unix socket path for signerd (Dev Plan §21.2, R4).
	DefaultSignerdSocketPath = "/opt/guildhall/run/signerd.sock"

	// Signing session lifecycle states persisted in signing_session.state (Dev Plan §21.12).
	SessionStateOpen              = "open"
	SessionStateReady             = "ready"
	SessionStateCleaned           = "cleaned"
	SessionStateCleanupIncomplete = "cleanup_incomplete"

	// Audit action names (Master Plan Part 22.13, C17).
	AuditActionDecrypt          = "signing.decrypt"
	AuditActionCleanup          = "signing.cleanup"
	AuditActionCleanupRecovered = "signing.cleanup_recovered"
	AuditActionTicketRejected   = "signing.ticket_rejected"
	AuditActionPinChanged       = "devinfo.pin_changed"

	// Alert kinds emitted via the injectable AlertRaiser hook (never writing table alert directly).
	AlertKindCleanupFailed = "signing_cleanup_failed"
	AlertKindTicketInvalid = "signing_ticket_invalid"

	// TicketTokenPrefix prefixes Ed25519-signed single-use signing tickets.
	TicketTokenPrefix = "gst1."

	// MaxJobIDLen caps signing job identifiers used in volume/keychain names.
	MaxJobIDLen = 64
)

var reSafeJobID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// ValidateJobID ensures jobID is safe for volume names, keychain names, and session filenames.
func ValidateJobID(jobID string) error {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" || !reSafeJobID.MatchString(jobID) {
		return wrapWireError(ErrInvalidArgument, fmt.Sprintf("invalid job_id %q", jobID), nil)
	}
	return nil
}

// DevinfoPin mirrors one row of table `devinfo_pins`.
type DevinfoPin struct {
	TeamID       string            `json:"team_id"`
	CommitSHA    string            `json:"commit_sha"`
	PinnedBy     string            `json:"pinned_by"`
	PinnedAt     int64             `json:"pinned_at"` // ms UTC
	VerifyJobID  string            `json:"verify_job_id"`
	MatchCommits map[string]string `json:"match_commits,omitempty"`
}

// SigningSession mirrors one row of table `signing_session`.
type SigningSession struct {
	JobID    string `json:"job_id"`
	NodeID   string `json:"node_id,omitempty"`
	State    string `json:"state"` // open, ready, cleaned, cleanup_incomplete
	OpenedAt int64  `json:"opened_at"`
	ClosedAt *int64 `json:"closed_at,omitempty"`
}

// SigningEvent mirrors one row of table `signing_events`.
// Files contains relative devinfo paths (or cleanup item descriptors) ONLY — never secret values.
type SigningEvent struct {
	ID          string   `json:"id"`
	JobID       string   `json:"job_id"`
	InitiatorID string   `json:"initiator_id"`
	CommitSHA   string   `json:"commit_sha"`
	Files       []string `json:"files"`
	Purpose     string   `json:"purpose"`
	Result      string   `json:"result"`
	At          int64    `json:"at"`
}

// SigningJobSpec holds the validated non-secret metadata returned by InternalSignerService.GetSigningJob.
type SigningJobSpec struct {
	JobID           string   `json:"job_id"`
	AppKey          string   `json:"app_key"`
	Kind            string   `json:"kind"`     // package, release, upload, signing_maintenance
	Platform        string   `json:"platform"` // apple, android, windows, web, ""
	CommitSHA       string   `json:"commit_sha"`
	RepoID          string   `json:"repo_id"`
	DevinfoCommit   string   `json:"devinfo_commit"`
	ExportMethod    string   `json:"export_method,omitempty"`
	Files           []string `json:"files"` // exact allowlisted devinfo paths
	BuildNumber     int64    `json:"build_number,omitempty"`
	NodeID          string   `json:"node_id,omitempty"`
	WindowsProvider string   `json:"windows_provider,omitempty"`
	InitiatorID     string   `json:"initiator_id,omitempty"`
	Purpose         string   `json:"purpose,omitempty"`
}

// ToProto converts SigningJobSpec to *v1.GetSigningJobResponse.
func (s SigningJobSpec) ToProto() *v1.GetSigningJobResponse {
	return &v1.GetSigningJobResponse{
		JobId:           s.JobID,
		AppKey:          s.AppKey,
		Kind:            jobKindToProto(s.Kind),
		Platform:        platformToProto(s.Platform),
		CommitSha:       s.CommitSHA,
		RepoId:          s.RepoID,
		DevinfoCommit:   s.DevinfoCommit,
		ExportMethod:    s.ExportMethod,
		Files:           append([]string(nil), s.Files...),
		BuildNumber:     s.BuildNumber,
		NodeId:          s.NodeID,
		WindowsProvider: windowsProviderToProto(s.WindowsProvider),
	}
}

// SigningJobSpecFromProto converts *v1.GetSigningJobResponse to SigningJobSpec.
func SigningJobSpecFromProto(resp *v1.GetSigningJobResponse) SigningJobSpec {
	if resp == nil {
		return SigningJobSpec{}
	}
	return SigningJobSpec{
		JobID:           resp.GetJobId(),
		AppKey:          resp.GetAppKey(),
		Kind:            jobKindFromProto(resp.GetKind()),
		Platform:        platformFromProto(resp.GetPlatform()),
		CommitSHA:       resp.GetCommitSha(),
		RepoID:          resp.GetRepoId(),
		DevinfoCommit:   resp.GetDevinfoCommit(),
		ExportMethod:    resp.GetExportMethod(),
		Files:           append([]string(nil), resp.GetFiles()...),
		BuildNumber:     resp.GetBuildNumber(),
		NodeID:          resp.GetNodeId(),
		WindowsProvider: windowsProviderFromProto(resp.GetWindowsProvider()),
	}
}

// MountedRAMDisk describes a created/mounted ephemeral RAM disk.
type MountedRAMDisk struct {
	JobID      string `json:"job_id"`
	VolumeName string `json:"volume_name"`
	Device     string `json:"device"`
	MountPoint string `json:"mount_point"`
	SizeBytes  int64  `json:"size_bytes"`
}

// LocalSessionRecord is persisted at <stateDir>/sessions/<job>.json (mode 0600) for crash recovery.
// It contains ONLY paths, device identifiers, and profile UUIDs — NEVER decrypted secret values.
type LocalSessionRecord struct {
	JobID            string   `json:"job_id"`
	AppKey           string   `json:"app_key,omitempty"`
	Kind             string   `json:"kind,omitempty"`
	Purpose          string   `json:"purpose,omitempty"`
	InitiatorID      string   `json:"initiator_id,omitempty"`
	DevinfoCommit    string   `json:"devinfo_commit,omitempty"`
	RAMDevice        string   `json:"ram_device,omitempty"`
	VolumeName       string   `json:"volume_name,omitempty"`
	MountPoint       string   `json:"mount_point,omitempty"`
	KeychainPath     string   `json:"keychain_path,omitempty"`
	SearchListBefore []string `json:"search_list_before,omitempty"`
	ProfileUUIDs     []string `json:"profile_uuids,omitempty"`
	Files            []string `json:"files,omitempty"`
	OpenedAt         int64    `json:"opened_at"`
}

// AlertEvent is passed to an optional AlertRaiser hook (implemented by internal/alerts once wired).
type AlertEvent struct {
	Kind       string
	Severity   string // "info", "warning", "critical"
	Source     string // "signer"
	SubjectRef string // e.g. job ID
	TitleKey   string
	Params     map[string]any
	DedupeKey  string
}

// AlertRaiser raises operational alerts without internal/signer writing to table `alert` directly
// (Dev Plan §1 package boundary: only internal/alerts creates alert rows).
type AlertRaiser interface {
	RaiseAlert(ctx context.Context, ev AlertEvent) error
}

// AlertRaiserFunc adapts a function to AlertRaiser.
type AlertRaiserFunc func(ctx context.Context, ev AlertEvent) error

// RaiseAlert invokes f(ctx, ev).
func (f AlertRaiserFunc) RaiseAlert(ctx context.Context, ev AlertEvent) error {
	if f == nil {
		return nil
	}
	return f(ctx, ev)
}

// DecryptedSecret represents one decrypted secret file held strictly in memory until written
// to the ephemeral RAM disk and zeroed. Formatting/logging always redacts its bytes.
type DecryptedSecret struct {
	Path      string // relative devinfo path
	Plaintext []byte // wiped immediately via Zero()
	Values    [][]byte
}

// Zero overwrites all plaintext byte slices in place.
func (d *DecryptedSecret) Zero() {
	if d == nil {
		return
	}
	secrets.ZeroBytes(d.Plaintext)
	d.Plaintext = nil
	for i := range d.Values {
		secrets.ZeroBytes(d.Values[i])
		d.Values[i] = nil
	}
	d.Values = nil
}

// String redacts DecryptedSecret so it can never be logged accidentally.
func (DecryptedSecret) String() string { return secrets.Redacted }

// GoString redacts DecryptedSecret.
func (DecryptedSecret) GoString() string { return secrets.Redacted }

// Format redacts DecryptedSecret for all fmt verbs.
func (DecryptedSecret) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, secrets.Redacted) }

// MarshalJSON redacts DecryptedSecret.
func (DecryptedSecret) MarshalJSON() ([]byte, error) {
	return json.Marshal(secrets.Redacted)
}

// LogValue redacts DecryptedSecret in slog output.
func (DecryptedSecret) LogValue() slog.Value { return slog.StringValue(secrets.Redacted) }

// PrepareRequest configures one `guild-signer prepare` operation.
type PrepareRequest struct {
	JobID              string   `json:"job_id"`
	AppKey             string   `json:"app_key"`
	Kind               string   `json:"kind"`
	Platform           string   `json:"platform,omitempty"`
	ExportMethod       string   `json:"export_method,omitempty"`
	Ticket             string   `json:"ticket,omitempty"`
	RedactorSocketPath string   `json:"redactor_socket_path,omitempty"`
	RequestedFiles     []string `json:"requested_files,omitempty"` // optional explicit subset validated against allowlist
	RAMDiskSectors     int64    `json:"ram_disk_sectors,omitempty"`
}

// PrepareResult is the non-secret summary returned by Prepare (safe to print as JSON).
type PrepareResult struct {
	JobID             string   `json:"job_id"`
	AppKey            string   `json:"app_key"`
	Kind              string   `json:"kind"`
	DevinfoCommit     string   `json:"devinfo_commit"`
	RAMDevice         string   `json:"ram_device"`
	VolumeName        string   `json:"volume_name"`
	MountPoint        string   `json:"mount_point"`
	Files             []string `json:"files"` // relative paths ONLY
	FingerprintCount  int      `json:"fingerprint_count"`
	RedactorDelivered bool     `json:"redactor_delivered"`
	SessionState      string   `json:"session_state"`
}

// CleanupRequest configures one `guild-signer cleanup --job <id>` operation.
type CleanupRequest struct {
	JobID              string `json:"job_id"`
	RedactorSocketPath string `json:"redactor_socket_path,omitempty"`
}

// CleanupResult summarizes items removed by Cleanup (paths/names ONLY, never secret values).
type CleanupResult struct {
	JobID           string   `json:"job_id"`
	State           string   `json:"state"` // cleaned | cleanup_incomplete
	ItemsRemoved    []string `json:"items_removed"`
	RAMDiskDetached bool     `json:"ram_disk_detached"`
	KeychainDeleted bool     `json:"keychain_deleted"`
	ProfilesRemoved []string `json:"profiles_removed,omitempty"`
	Errors          []string `json:"errors,omitempty"`
}

// RecoveryResult summarizes `guild-signer cleanup --all-interrupted` / `recover`.
type RecoveryResult struct {
	CleanedJobs        []CleanupResult `json:"cleaned_jobs"`
	OrphanMounts       []string        `json:"orphan_mounts,omitempty"`
	StaleKeychains     []string        `json:"stale_keychains,omitempty"`
	IncompleteCount    int             `json:"incomplete_count"`
	Errors             []string        `json:"errors,omitempty"`
	AllClean           bool            `json:"all_clean"`
	RecoveredTimestamp int64           `json:"recovered_at"`
}

// IsSigningJobKind reports whether kind is a signing-capable build job kind.
func IsSigningJobKind(kind string) bool {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "package", "release", "upload", "signing_maintenance":
		return true
	default:
		return false
	}
}

func jobKindToProto(kind string) v1.JobKind {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "compile":
		return v1.JobKind_JOB_KIND_COMPILE
	case "test":
		return v1.JobKind_JOB_KIND_TEST
	case "ui-test", "ui_test":
		return v1.JobKind_JOB_KIND_UI_TEST
	case "package":
		return v1.JobKind_JOB_KIND_PACKAGE
	case "package-preview", "package_preview":
		return v1.JobKind_JOB_KIND_PACKAGE_PREVIEW
	case "windows":
		return v1.JobKind_JOB_KIND_WINDOWS
	case "maintenance":
		return v1.JobKind_JOB_KIND_MAINTENANCE
	case "release":
		return v1.JobKind_JOB_KIND_RELEASE
	case "upload":
		return v1.JobKind_JOB_KIND_UPLOAD
	case "signing_maintenance", "signing-maintenance":
		return v1.JobKind_JOB_KIND_SIGNING_MAINTENANCE
	default:
		return v1.JobKind_JOB_KIND_UNSPECIFIED
	}
}

func jobKindFromProto(kind v1.JobKind) string {
	switch kind {
	case v1.JobKind_JOB_KIND_COMPILE:
		return "compile"
	case v1.JobKind_JOB_KIND_TEST:
		return "test"
	case v1.JobKind_JOB_KIND_UI_TEST:
		return "ui-test"
	case v1.JobKind_JOB_KIND_PACKAGE:
		return "package"
	case v1.JobKind_JOB_KIND_PACKAGE_PREVIEW:
		return "package-preview"
	case v1.JobKind_JOB_KIND_WINDOWS:
		return "windows"
	case v1.JobKind_JOB_KIND_MAINTENANCE:
		return "maintenance"
	case v1.JobKind_JOB_KIND_RELEASE:
		return "release"
	case v1.JobKind_JOB_KIND_UPLOAD:
		return "upload"
	case v1.JobKind_JOB_KIND_SIGNING_MAINTENANCE:
		return "signing_maintenance"
	default:
		return ""
	}
}

func platformToProto(p string) v1.AppPlatform {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case "apple", "ios", "macos", "tvos", "watchos", "visionos":
		return v1.AppPlatform_APP_PLATFORM_APPLE
	case "android", "google_play":
		return v1.AppPlatform_APP_PLATFORM_ANDROID
	case "windows":
		return v1.AppPlatform_APP_PLATFORM_WINDOWS
	case "web":
		return v1.AppPlatform_APP_PLATFORM_WEB
	default:
		return v1.AppPlatform_APP_PLATFORM_UNSPECIFIED
	}
}

func platformFromProto(p v1.AppPlatform) string {
	switch p {
	case v1.AppPlatform_APP_PLATFORM_APPLE:
		return "apple"
	case v1.AppPlatform_APP_PLATFORM_ANDROID:
		return "android"
	case v1.AppPlatform_APP_PLATFORM_WINDOWS:
		return "windows"
	case v1.AppPlatform_APP_PLATFORM_WEB:
		return "web"
	default:
		return ""
	}
}

func windowsProviderToProto(p string) v1.WindowsSigningProviderKind {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case "none":
		return v1.WindowsSigningProviderKind_WINDOWS_SIGNING_PROVIDER_KIND_NONE
	case "self_signed_test":
		return v1.WindowsSigningProviderKind_WINDOWS_SIGNING_PROVIDER_KIND_SELF_SIGNED_TEST
	case "local_pfx":
		return v1.WindowsSigningProviderKind_WINDOWS_SIGNING_PROVIDER_KIND_LOCAL_PFX
	case "external":
		return v1.WindowsSigningProviderKind_WINDOWS_SIGNING_PROVIDER_KIND_EXTERNAL
	default:
		return v1.WindowsSigningProviderKind_WINDOWS_SIGNING_PROVIDER_KIND_UNSPECIFIED
	}
}

func windowsProviderFromProto(p v1.WindowsSigningProviderKind) string {
	switch p {
	case v1.WindowsSigningProviderKind_WINDOWS_SIGNING_PROVIDER_KIND_NONE:
		return "none"
	case v1.WindowsSigningProviderKind_WINDOWS_SIGNING_PROVIDER_KIND_SELF_SIGNED_TEST:
		return "self_signed_test"
	case v1.WindowsSigningProviderKind_WINDOWS_SIGNING_PROVIDER_KIND_LOCAL_PFX:
		return "local_pfx"
	case v1.WindowsSigningProviderKind_WINDOWS_SIGNING_PROVIDER_KIND_EXTERNAL:
		return "external"
	default:
		return ""
	}
}
