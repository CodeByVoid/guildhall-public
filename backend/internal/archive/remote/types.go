package remote

import (
	"fmt"
	"strings"

	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/twoperson"
)

// AuthKind identifies how guildd authenticates to the Git archive remote (0003_v6.sql, R40).
type AuthKind string

const (
	AuthSSHDeployKey AuthKind = "ssh_deploy_key"
	AuthHTTPSToken   AuthKind = "https_token"
)

// Valid reports whether k is a valid archive remote authentication kind.
func (k AuthKind) Valid() bool {
	return k == AuthSSHDeployKey || k == AuthHTTPSToken
}

// Layout identifies how project stage archives map onto the Git remote (0003_v6.sql, R40).
type Layout string

const (
	LayoutRepoPerProject Layout = "repo_per_project"
	LayoutSingleRepo     Layout = "single_repo"
)

// Valid reports whether l is a valid archive remote layout.
func (l Layout) Valid() bool {
	return l == LayoutRepoPerProject || l == LayoutSingleRepo
}

// DefaultBranchTemplate is the default branch template for LayoutSingleRepo (0003_v6.sql).
const DefaultBranchTemplate = "archive/{project}"

// Status represents archive_remote.status in SQLite (0003_v6.sql, storage.proto).
type Status string

const (
	StatusUnconfigured Status = "unconfigured"
	StatusUntested     Status = "untested"
	StatusOK           Status = "ok"
	StatusFailing      Status = "failing"
)

// Canonical check keys for TestArchiveRemote (storage.proto, common.proto, testkit).
const (
	CheckDNS     = "dns"
	CheckTLS     = "tcp_tls"
	CheckHostKey = "ssh_host_key"
	CheckAuth    = "auth"
	CheckRead    = "read"
	CheckWrite   = "write"
)

// I18n check labels from Dev Plan WP-189 step 5.
const (
	I18nCheckDNS     = "archive.check.dns"
	I18nCheckTLS     = "archive.check.tls"
	I18nCheckHostKey = "archive.check.hostkey"
	I18nCheckAuth    = "archive.check.auth"
	I18nCheckRead    = "archive.check.read"
	I18nCheckWrite   = "archive.check.write"
)

// CheckState identifies the outcome of one ordered connectivity check.
type CheckState string

const (
	CheckPending CheckState = "pending"
	CheckRunning CheckState = "running"
	CheckPass    CheckState = "pass"
	CheckWarn    CheckState = "warn"
	CheckFail    CheckState = "fail"
	CheckSkipped CheckState = "skipped"
)

// TestState identifies the aggregate state of a connectivity test run.
type TestState string

const (
	TestRunning TestState = "running"
	TestPassed  TestState = "passed"
	TestFailed  TestState = "failed"
)

// Canonical alert kinds and audit actions for archive remote (Master Plan 11.8, C22; WP-189 step 6).
const (
	AlertKindArchivePushFailed = "archive_push_failed"
	AlertKindArchiveLag        = "archive_lag"

	AuditSettingChanged    = "setting.changed"
	AuditArchiveRemoteSave = "archive.remote_saved"
	AuditArchiveTest       = "archive.test"
	AuditArchivePushed     = "archive.pushed"
	AuditArchivePushFailed = "archive.push_failed"
)

// TestCheck is one ordered check in a TestArchiveRemote result.
type TestCheck struct {
	Key        string            `json:"key"`
	State      CheckState        `json:"state"`
	ErrorText  string            `json:"error_text,omitempty"`
	DurationMs int64             `json:"duration_ms"`
	Facts      map[string]string `json:"facts,omitempty"`
}

// TestResult aggregates all ordered checks from one TestArchiveRemote run.
type TestResult struct {
	TestID    string      `json:"test_id"`
	State     TestState   `json:"state"`
	Checks    []TestCheck `json:"checks"`
	StartedAt int64       `json:"started_at"`
	EndedAt   *int64      `json:"ended_at,omitempty"`
	Summary   string      `json:"summary,omitempty"`
}

// Passed reports whether the connectivity test succeeded.
func (r TestResult) Passed() bool {
	return r.State == TestPassed
}

// ProjectPushState mirrors one row in SQLite table `archive_push_state`.
type ProjectPushState struct {
	ProjectID           string `json:"project_id"`
	ProjectName         string `json:"project_name,omitempty"`
	LastPushedCommit    string `json:"last_pushed_commit,omitempty"`
	LastPushAt          *int64 `json:"last_push_at,omitempty"`
	OldestUnpushedAt    *int64 `json:"oldest_unpushed_at,omitempty"`
	ConsecutiveFailures int32  `json:"consecutive_failures"`
	LastError           string `json:"last_error,omitempty"`
}

// Remote represents the hub's single Git archive remote row in SQLite (`archive_remote`).
// Secret values are never loaded into Remote; only SecretRef and SecretSet metadata appear here.
type Remote struct {
	URL                string             `json:"url"`
	AuthKind           AuthKind           `json:"auth_kind"`
	SecretRef          string             `json:"secret_ref,omitempty"`
	SecretSet          bool               `json:"secret_set"`
	SSHPublicKey       string             `json:"ssh_public_key,omitempty"`
	HostKeyPin         string             `json:"host_key_pin,omitempty"`
	HostKeyFingerprint string             `json:"host_key_fingerprint,omitempty"`
	Layout             Layout             `json:"layout"`
	BranchTemplate     string             `json:"branch_template"`
	LastPushAt         *int64             `json:"last_push_at,omitempty"`
	LagSeconds         *int64             `json:"lag_seconds,omitempty"`
	Status             Status             `json:"status"`
	LastTestAt         *int64             `json:"last_test_at,omitempty"`
	LastTest           *TestResult        `json:"last_test,omitempty"`
	Projects           []ProjectPushState `json:"projects,omitempty"`
	Version            int64              `json:"version"`
	UpdatedBy          string             `json:"updated_by,omitempty"`
	UpdatedAt          *int64             `json:"updated_at,omitempty"`
}

// SaveInput carries parameters for Service.Save.
// Token is write-only and wrapped in secrets.Secret so it never appears in logs, JSON, or audit.
type SaveInput struct {
	ActorID         string
	ClientKind      identity.ClientKind
	IdempotencyKey  string
	URL             string
	URLTemplate     string
	AuthKind        AuthKind
	Token           secrets.Secret // write-only for https_token
	TokenProvided   bool
	GenerateSSHKey  bool
	Layout          Layout
	BranchTemplate  string
	ConfirmHostKey  *string
	ExpectedVersion int64
}

// SaveResult returns the saved remote or a pending two-person request when URL or credentials
// of an already-saved remote are being replaced.
type SaveResult struct {
	Remote    *Remote
	TwoPerson *twoperson.Request
}

// DraftInput specifies an unsaved remote configuration for TestArchiveRemote.
type DraftInput struct {
	URL      string
	AuthKind AuthKind
	Token    secrets.Secret // write-only
}

// TestInput configures Service.TestConnection.
type TestInput struct {
	ActorID     string
	ClientKind  identity.ClientKind
	UseSaved    bool
	Draft       *DraftInput
	ProjectSlug string // optional project slug override when testing repo_per_project template
}

// PushProjectInput configures Service.PushProject.
type PushProjectInput struct {
	ProjectID     string
	ProjectSlug   string // defaults to sanitized project name or ProjectID
	LocalRepoPath string // defaults to $GH/archive/<slug>.git
	Actor         string
}

// PushResult reports the outcome of pushing one project's stage archive repository.
type PushResult struct {
	ProjectID  string `json:"project_id"`
	RemoteURL  string `json:"remote_url"`
	Branch     string `json:"branch,omitempty"`
	CommitSHA  string `json:"commit_sha,omitempty"`
	PushedAt   int64  `json:"pushed_at,omitempty"`
	LagSeconds int64  `json:"lag_seconds"`
	Diverged   bool   `json:"diverged,omitempty"`
	Error      string `json:"error,omitempty"`
}

// LagReport summarizes one pass of Service.CheckLag.
type LagReport struct {
	Configured       bool   `json:"configured"`
	LagSeconds       int64  `json:"lag_seconds"`
	AlertRaised      bool   `json:"alert_raised"`
	AlertCleared     bool   `json:"alert_cleared"`
	AlertSeverity    string `json:"alert_severity,omitempty"`
	UnpushedProjects int    `json:"unpushed_projects"`
	OldestUnpushedAt *int64 `json:"oldest_unpushed_at,omitempty"`
}

// --- Protobuf conversions ---

// AuthKindToProto converts domain AuthKind to guildhall.v1.GitAuthKind.
func AuthKindToProto(k AuthKind) v1.GitAuthKind {
	switch k {
	case AuthSSHDeployKey:
		return v1.GitAuthKind_GIT_AUTH_KIND_SSH_DEPLOY_KEY
	case AuthHTTPSToken:
		return v1.GitAuthKind_GIT_AUTH_KIND_HTTPS_TOKEN
	default:
		return v1.GitAuthKind_GIT_AUTH_KIND_UNSPECIFIED
	}
}

// AuthKindFromProto converts guildhall.v1.GitAuthKind to domain AuthKind.
func AuthKindFromProto(k v1.GitAuthKind) (AuthKind, error) {
	switch k {
	case v1.GitAuthKind_GIT_AUTH_KIND_SSH_DEPLOY_KEY:
		return AuthSSHDeployKey, nil
	case v1.GitAuthKind_GIT_AUTH_KIND_HTTPS_TOKEN:
		return AuthHTTPSToken, nil
	default:
		return "", newError(ErrInvalidArgument, fmt.Sprintf("invalid git auth_kind %v", k), nil)
	}
}

// LayoutToProto converts domain Layout to guildhall.v1.ArchiveLayout.
func LayoutToProto(l Layout) v1.ArchiveLayout {
	switch l {
	case LayoutRepoPerProject:
		return v1.ArchiveLayout_ARCHIVE_LAYOUT_REPO_PER_PROJECT
	case LayoutSingleRepo:
		return v1.ArchiveLayout_ARCHIVE_LAYOUT_SINGLE_REPO
	default:
		return v1.ArchiveLayout_ARCHIVE_LAYOUT_UNSPECIFIED
	}
}

// LayoutFromProto converts guildhall.v1.ArchiveLayout to domain Layout.
func LayoutFromProto(l v1.ArchiveLayout) (Layout, error) {
	switch l {
	case v1.ArchiveLayout_ARCHIVE_LAYOUT_REPO_PER_PROJECT:
		return LayoutRepoPerProject, nil
	case v1.ArchiveLayout_ARCHIVE_LAYOUT_SINGLE_REPO:
		return LayoutSingleRepo, nil
	default:
		return "", newError(ErrInvalidArgument, fmt.Sprintf("invalid archive layout %v", l), nil)
	}
}

// StatusToProto converts domain Status to guildhall.v1.ArchiveRemoteStatus.
func StatusToProto(s Status) v1.ArchiveRemoteStatus {
	switch s {
	case StatusUnconfigured:
		return v1.ArchiveRemoteStatus_ARCHIVE_REMOTE_STATUS_UNCONFIGURED
	case StatusUntested:
		return v1.ArchiveRemoteStatus_ARCHIVE_REMOTE_STATUS_UNTESTED
	case StatusOK:
		return v1.ArchiveRemoteStatus_ARCHIVE_REMOTE_STATUS_OK
	case StatusFailing:
		return v1.ArchiveRemoteStatus_ARCHIVE_REMOTE_STATUS_FAILING
	default:
		return v1.ArchiveRemoteStatus_ARCHIVE_REMOTE_STATUS_UNSPECIFIED
	}
}

// CheckStateToProto converts CheckState to guildhall.v1.CheckState.
func CheckStateToProto(s CheckState) v1.CheckState {
	switch s {
	case CheckPending:
		return v1.CheckState_CHECK_STATE_PENDING
	case CheckRunning:
		return v1.CheckState_CHECK_STATE_RUNNING
	case CheckPass:
		return v1.CheckState_CHECK_STATE_PASS
	case CheckWarn:
		return v1.CheckState_CHECK_STATE_WARN
	case CheckFail:
		return v1.CheckState_CHECK_STATE_FAIL
	case CheckSkipped:
		return v1.CheckState_CHECK_STATE_SKIPPED
	default:
		return v1.CheckState_CHECK_STATE_UNSPECIFIED
	}
}

// TestStateToProto converts TestState to guildhall.v1.TestState.
func TestStateToProto(s TestState) v1.TestState {
	switch s {
	case TestRunning:
		return v1.TestState_TEST_STATE_RUNNING
	case TestPassed:
		return v1.TestState_TEST_STATE_PASSED
	case TestFailed:
		return v1.TestState_TEST_STATE_FAILED
	default:
		return v1.TestState_TEST_STATE_UNSPECIFIED
	}
}

// TestResultToProto converts TestResult to *guildhallv1.TestResult.
func TestResultToProto(tr *TestResult) *v1.TestResult {
	if tr == nil {
		return nil
	}
	checks := make([]*v1.TestCheck, 0, len(tr.Checks))
	for _, c := range tr.Checks {
		var facts map[string]string
		if len(c.Facts) > 0 {
			facts = make(map[string]string, len(c.Facts))
			for k, v := range c.Facts {
				facts[k] = v
			}
		}
		checks = append(checks, &v1.TestCheck{
			Key:        c.Key,
			State:      CheckStateToProto(c.State),
			ErrorText:  c.ErrorText,
			DurationMs: c.DurationMs,
			Facts:      facts,
		})
	}
	out := &v1.TestResult{
		TestId:    tr.TestID,
		State:     TestStateToProto(tr.State),
		Checks:    checks,
		StartedAt: tr.StartedAt,
		Summary:   tr.Summary,
	}
	if tr.EndedAt != nil {
		out.EndedAt = proto.Int64(*tr.EndedAt)
	}
	return out
}

// RemoteToProto converts Remote to *guildhallv1.ArchiveRemote (zero secrets ever included).
func RemoteToProto(r *Remote) *v1.ArchiveRemote {
	if r == nil {
		return nil
	}
	out := &v1.ArchiveRemote{
		Url:                r.URL,
		AuthKind:           AuthKindToProto(r.AuthKind),
		SecretSet:          r.SecretSet,
		SshPublicKey:       r.SSHPublicKey,
		HostKeyFingerprint: r.HostKeyFingerprint,
		Layout:             LayoutToProto(r.Layout),
		BranchTemplate:     r.BranchTemplate,
		Status:             StatusToProto(r.Status),
		LastTest:           TestResultToProto(r.LastTest),
		Version:            r.Version,
	}
	if r.Layout == LayoutRepoPerProject {
		out.UrlTemplate = r.URL
	}
	if r.LastPushAt != nil {
		out.LastPushAt = proto.Int64(*r.LastPushAt)
	}
	if r.LagSeconds != nil {
		out.LagSeconds = proto.Int64(*r.LagSeconds)
	}
	for _, p := range r.Projects {
		pp := &v1.ArchiveProjectPush{
			ProjectId:           p.ProjectID,
			ProjectName:         p.ProjectName,
			LastPushedCommit:    p.LastPushedCommit,
			ConsecutiveFailures: p.ConsecutiveFailures,
			LastError:           p.LastError,
		}
		if p.LastPushAt != nil {
			pp.LastPushAt = proto.Int64(*p.LastPushAt)
		}
		if p.OldestUnpushedAt != nil {
			pp.OldestUnpushedAt = proto.Int64(*p.OldestUnpushedAt)
		}
		out.Projects = append(out.Projects, pp)
	}
	return out
}

func isMobileOrH5Client(kind identity.ClientKind) bool {
	switch kind {
	case identity.ClientKindIOS, identity.ClientKindIPadOS, identity.ClientKindAndroid, identity.ClientKindH5:
		return true
	default:
		return false
	}
}

func i18nKeyForCheck(key string) string {
	switch strings.TrimSpace(key) {
	case CheckDNS:
		return I18nCheckDNS
	case CheckTLS:
		return I18nCheckTLS
	case CheckHostKey:
		return I18nCheckHostKey
	case CheckAuth:
		return I18nCheckAuth
	case CheckRead:
		return I18nCheckRead
	case CheckWrite:
		return I18nCheckWrite
	default:
		return ""
	}
}
