//go:build cgo

package devinfo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/tokens"
)

// Canonical hub-plumbing constants (Master Plan Part 20 C17, R10, R11, R16, Part 22; Dev Plan §3.14, §21, WP-119).
const (
	// DefaultTeamID is the default `devinfo_pins.team_id` on a single-organization hub (Dev Plan §21.12 [DC]).
	DefaultTeamID = "default"

	// StatusContextDevinfoVerify is the required GitHub commit status context published by the hub (WP-119 [DC]).
	StatusContextDevinfoVerify = "devinfo-verify"

	// DefaultPRPollInterval is the cadence of the open PR poller on guild-devinfo (WP-119 step 2).
	DefaultPRPollInterval = 60 * time.Second

	// Fixed verify schedules independent of the exclusive window (R11, R12).
	DefaultNightlyVerifyClock = "04:15"
	DefaultDeepVerifyClock    = "06:00"

	// Default branch conventions (Dev Plan §21.16, Master Plan Part 22.2 & R10).
	DefaultMainBranch           = "main"
	DefaultMatchBranchPrefix    = "match/"
	DefaultProposalBranchPrefix = "proposal/"

	// Setting key for the V6 devinfo remote configuration (Dev Plan §21.12, §21.16).
	SettingKeyDevinfoRemote = "devinfo.remote"

	// Stream topics and event types (R16, contracts/proto/guildhall/v1/stream.proto).
	TopicSigning      = "signing"
	EventSigningEvent = "signing.event"

	// Audit actions owned by devinfo hub plumbing (Master Plan Part 22.13, C17).
	AuditActionPinChanged = "devinfo.pin_changed"
	AuditActionVerify     = "devinfo.verify"
	AuditActionPROpened   = "devinfo.pr_opened"

	// Alert kind and severity for verify failures (Dev Plan §3.14, Master Plan C17 & C24).
	AlertKindDevinfoVerifyFailed     = "devinfo_verify_failed"
	AlertTitleKeyDevinfoVerifyFailed = "alert.kind.devinfo_verify_failed"
	AlertSeverityInfo                = "info"
	AlertSeverityWarning             = "warning"
	AlertSeverityCritical            = "critical"

	// Canonical wire error reasons (contracts/errors.md, R1).
	ReasonDevinfoPinMissing    = "devinfo_pin_missing"
	ReasonDevinfoPinUnverified = "devinfo_pin_unverified"
	ReasonDevinfoVerifyFailed  = "devinfo_verify_failed"
	ReasonDevinfoFetchFailed   = "devinfo_fetch_failed"
	ReasonDevinfoPathRefused   = "devinfo_path_not_allowed"
	ReasonSecretDetected       = "secret_detected"
	ReasonURLInvalid           = "url_invalid"
	ReasonVersionConflict      = "version_conflict"
	ReasonRoleDenied           = "role"

	// Commit attribution committer identity (Master Plan 9.2).
	HubCommitterName  = "Guild Hall Hub"
	HubCommitterEmail = "hub@guildhall.invalid"

	// MaxGitHubStatusDescriptionBytes is GitHub's 140-character limit on commit status descriptions.
	MaxGitHubStatusDescriptionBytes = 140
)

// Sentinel errors returned by WP-119 hub plumbing.
var (
	ErrPinNotFound            = errors.New("devinfo: pin not found")
	ErrRemoteNotConfigured    = errors.New("devinfo: remote not configured")
	ErrInvalidRemoteURL       = errors.New("devinfo: invalid remote URL")
	ErrCredentialsInURL       = errors.New("devinfo: credentials must not be embedded in remote URL")
	ErrWriteCredMissing       = errors.New("devinfo: write credential not configured")
	ErrVersionConflict        = errors.New("devinfo: expected commit does not match remote HEAD")
	ErrVerifyFailed           = errors.New("devinfo: verification failed")
	ErrPermissionDenied       = errors.New("devinfo: permission denied")
	ErrUnauthenticated        = errors.New("devinfo: unauthenticated")
	ErrProposalPathNotAllowed = errors.New("devinfo: proposal path not allowed")
	ErrProposalSecretDetected = errors.New("devinfo: plaintext secret detected in proposal")
)

// PinRecord represents one row of SQLite table `devinfo_pins` (migration 0002_v5.sql, Dev Plan §21.12).
type PinRecord struct {
	TeamID       string            `json:"team_id"`
	CommitSHA    string            `json:"commit_sha"`
	PinnedBy     string            `json:"pinned_by"`
	PinnedByName string            `json:"pinned_by_name,omitempty"`
	PinnedAt     int64             `json:"pinned_at"` // ms UTC
	VerifyJobID  string            `json:"verify_job_id"`
	MatchCommits map[string]string `json:"match_commits,omitempty"` // Apple team ID -> match/<TEAM> commit SHA
}

// MatchCommitForTeam returns the pinned match branch commit SHA for appleTeamID, if present.
func (p PinRecord) MatchCommitForTeam(appleTeamID string) (string, bool) {
	if len(p.MatchCommits) == 0 {
		return "", false
	}
	sha, ok := p.MatchCommits[strings.TrimSpace(appleTeamID)]
	return sha, ok && sha != ""
}

// ToProto converts PinRecord to guildhall.v1.DevinfoPin.
func (p PinRecord) ToProto() *v1.DevinfoPin {
	return &v1.DevinfoPin{
		CommitSha: p.CommitSHA,
		PinnedBy: &v1.MemberRef{
			MemberId: p.PinnedBy,
			Name:     p.PinnedByName,
		},
		PinnedAt:    p.PinnedAt,
		VerifyJobId: p.VerifyJobID,
	}
}

// VerifyState represents the overall verification status reported by GetSigningOverview.
type VerifyState string

const (
	VerifyStateUnknown VerifyState = ""
	VerifyStateRunning VerifyState = "running"
	VerifyStatePassed  VerifyState = "passed"
	VerifyStateFailed  VerifyState = "failed"
)

// ToProto maps VerifyState to guildhall.v1.TestState.
func (s VerifyState) ToProto() v1.TestState {
	switch s {
	case VerifyStateRunning:
		return v1.TestState_TEST_STATE_RUNNING
	case VerifyStatePassed:
		return v1.TestState_TEST_STATE_PASSED
	case VerifyStateFailed:
		return v1.TestState_TEST_STATE_FAILED
	default:
		return v1.TestState_TEST_STATE_UNSPECIFIED
	}
}

// VerifyStatus tracks the hub's latest devinfo verification outcome (nightly, deep, and pin checks).
// Message and Findings NEVER contain secret values.
type VerifyStatus struct {
	State              VerifyState `json:"state"`
	LastVerifyAt       *int64      `json:"last_verify_at,omitempty"`
	LastDeepVerifyAt   *int64      `json:"last_deep_verify_at,omitempty"`
	LatestRemoteCommit string      `json:"latest_remote_commit,omitempty"`
	LastJobID          string      `json:"last_job_id,omitempty"`
	Message            string      `json:"message,omitempty"`
	Findings           []Finding   `json:"findings,omitempty"`
}

// ToProto converts VerifyStatus to guildhall.v1.DevinfoVerifyStatus.
func (s VerifyStatus) ToProto() *v1.DevinfoVerifyStatus {
	out := &v1.DevinfoVerifyStatus{
		State:              s.State.ToProto(),
		LatestRemoteCommit: s.LatestRemoteCommit,
		Message:            s.Message,
	}
	if s.LastVerifyAt != nil {
		v := *s.LastVerifyAt
		out.LastVerifyAt = &v
	}
	if s.LastDeepVerifyAt != nil {
		v := *s.LastDeepVerifyAt
		out.LastDeepVerifyAt = &v
	}
	return out
}

// RemoteHostKind identifies the Git hosting provider configured for guild-devinfo (Master Plan Part 22.2, §21.16).
type RemoteHostKind string

const (
	RemoteHostGitHub  RemoteHostKind = "github"
	RemoteHostGitLab  RemoteHostKind = "gitlab"
	RemoteHostGitea   RemoteHostKind = "gitea"
	RemoteHostGeneric RemoteHostKind = "generic"
)

// NormalizeRemoteHostKind canonicalizes a host kind string ("other" -> "generic", empty -> "github").
func NormalizeRemoteHostKind(raw string) RemoteHostKind {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "github":
		return RemoteHostGitHub
	case "gitlab":
		return RemoteHostGitLab
	case "gitea", "forgejo":
		return RemoteHostGitea
	case "generic", "other":
		return RemoteHostGeneric
	default:
		return RemoteHostKind(strings.ToLower(strings.TrimSpace(raw)))
	}
}

// RemoteAuthKind identifies how guildd authenticates to the configured devinfo Git host (§21.16).
type RemoteAuthKind string

const (
	RemoteAuthGitHubApp    RemoteAuthKind = "github_app"
	RemoteAuthSSHDeployKey RemoteAuthKind = "ssh_deploy_key"
	RemoteAuthHTTPSToken   RemoteAuthKind = "https_token"
)

// TeamMirrorConfig holds the optional read-only GitHub team mirror coordinates (Dev Plan §21.17).
type TeamMirrorConfig struct {
	Enabled  bool   `json:"enabled"`
	Org      string `json:"org,omitempty"`
	TeamSlug string `json:"team_slug,omitempty"`
}

// RemoteConfig holds the V6 devinfo repository remote settings (Master Plan Part 22.2, Dev Plan §21.16, WP-192).
// Secret values are NEVER stored in RemoteConfig; credentials are referenced only by secret_ref or
// minted per-use via tokens.Broker (`guildhall-devinfo` GitHub App).
type RemoteConfig struct {
	TeamID               string           `json:"team_id,omitempty"`
	URL                  string           `json:"url"`
	HostKind             RemoteHostKind   `json:"host_kind"`
	AuthKind             RemoteAuthKind   `json:"auth_kind"`
	Owner                string           `json:"owner,omitempty"` // optional override; otherwise parsed from URL
	Repo                 string           `json:"repo,omitempty"`  // optional override; otherwise parsed from URL
	ReadSecretRef        string           `json:"read_secret_ref,omitempty"`
	WriteSecretRef       string           `json:"write_secret_ref,omitempty"`
	SSHPublicKey         string           `json:"ssh_public_key,omitempty"`
	SSHHostKey           string           `json:"ssh_host_key,omitempty"`
	MainBranch           string           `json:"main_branch,omitempty"`
	MatchBranchPrefix    string           `json:"match_branch_prefix,omitempty"`
	ProposalBranchPrefix string           `json:"proposal_branch_prefix,omitempty"`
	TeamMirror           TeamMirrorConfig `json:"team_mirror,omitempty"`
	Version              int64            `json:"version,omitempty"`
	// AllowLocalPath permits a local filesystem bare repository path in tests/fixtures.
	AllowLocalPath bool `json:"allow_local_path,omitempty"`
}

// EffectiveMainBranch returns MainBranch or DefaultMainBranch ("main").
func (r RemoteConfig) EffectiveMainBranch() string {
	if b := strings.TrimSpace(r.MainBranch); b != "" {
		return b
	}
	return DefaultMainBranch
}

// EffectiveMatchPrefix returns MatchBranchPrefix or DefaultMatchBranchPrefix ("match/").
func (r RemoteConfig) EffectiveMatchPrefix() string {
	if p := strings.TrimSpace(r.MatchBranchPrefix); p != "" {
		if !strings.HasSuffix(p, "/") {
			return p + "/"
		}
		return p
	}
	return DefaultMatchBranchPrefix
}

// EffectiveProposalPrefix returns ProposalBranchPrefix or DefaultProposalBranchPrefix ("proposal/").
func (r RemoteConfig) EffectiveProposalPrefix() string {
	if p := strings.TrimSpace(r.ProposalBranchPrefix); p != "" {
		if !strings.HasSuffix(p, "/") {
			return p + "/"
		}
		return p
	}
	return DefaultProposalBranchPrefix
}

// EffectiveHostKind returns the normalized RemoteHostKind.
func (r RemoteConfig) EffectiveHostKind() RemoteHostKind {
	return NormalizeRemoteHostKind(string(r.HostKind))
}

// EffectiveAuthKind returns AuthKind, defaulting to github_app for GitHub remotes.
func (r RemoteConfig) EffectiveAuthKind() RemoteAuthKind {
	if k := RemoteAuthKind(strings.ToLower(strings.TrimSpace(string(r.AuthKind)))); k != "" {
		return k
	}
	if r.EffectiveHostKind() == RemoteHostGitHub {
		return RemoteAuthGitHubApp
	}
	return RemoteAuthHTTPSToken
}

// GitHubCoords returns (owner, repo, ok) from explicit Owner/Repo fields or parsed from URL.
func (r RemoteConfig) GitHubCoords() (string, string, bool) {
	if o, n := strings.TrimSpace(r.Owner), strings.TrimSpace(r.Repo); o != "" && n != "" {
		return o, strings.TrimSuffix(n, ".git"), true
	}
	return ParseGitHubOwnerRepo(r.URL)
}

// Validate checks that RemoteConfig has a valid Git remote URL without embedded credentials (Dev Plan §21.16).
func (r RemoteConfig) Validate() error {
	rawURL := strings.TrimSpace(r.URL)
	if rawURL == "" {
		return ErrRemoteNotConfigured
	}
	if strings.ContainsAny(rawURL, "\r\n\x00") {
		return fmt.Errorf("%w: URL contains control characters", ErrInvalidRemoteURL)
	}
	if strings.HasPrefix(rawURL, "/") || strings.HasPrefix(rawURL, "./") || strings.HasPrefix(rawURL, "../") || strings.HasPrefix(rawURL, "file://") {
		if r.AllowLocalPath {
			return nil
		}
		return fmt.Errorf("%w: local filesystem URL not permitted", ErrInvalidRemoteURL)
	}
	if strings.Contains(rawURL, "://") {
		u, err := url.Parse(rawURL)
		if err != nil || u.Host == "" {
			return fmt.Errorf("%w: malformed Git URL", ErrInvalidRemoteURL)
		}
		switch strings.ToLower(u.Scheme) {
		case "https", "http", "ssh":
		default:
			return fmt.Errorf("%w: unsupported scheme %q", ErrInvalidRemoteURL, u.Scheme)
		}
		// §21.16: refuse credentials embedded inside HTTP/HTTPS URLs (SSH user@ like git@ is allowed without password).
		if u.User != nil {
			if strings.EqualFold(u.Scheme, "https") || strings.EqualFold(u.Scheme, "http") {
				return ErrCredentialsInURL
			}
			if _, hasPass := u.User.Password(); hasPass {
				return ErrCredentialsInURL
			}
		}
		return nil
	}
	// SCP-style SSH URL: git@host:owner/repo.git
	if atIdx := strings.Index(rawURL, "@"); atIdx > 0 {
		colonIdx := strings.Index(rawURL[atIdx+1:], ":")
		if colonIdx > 0 {
			userPart := rawURL[:atIdx]
			if strings.Contains(userPart, ":") {
				return ErrCredentialsInURL
			}
			hostPart := rawURL[atIdx+1 : atIdx+1+colonIdx]
			pathPart := rawURL[atIdx+1+colonIdx+1:]
			if hostPart != "" && pathPart != "" && !strings.ContainsAny(hostPart, " \t") {
				return nil
			}
		}
	}
	return fmt.Errorf("%w: expected https:// or SSH Git URL", ErrInvalidRemoteURL)
}

// ToProto converts RemoteConfig to guildhall.v1.DevinfoRemote without EVER returning secrets.
func (r RemoteConfig) ToProto() *v1.DevinfoRemote {
	authKind := v1.GitAuthKind_GIT_AUTH_KIND_UNSPECIFIED
	switch r.EffectiveAuthKind() {
	case RemoteAuthSSHDeployKey:
		authKind = v1.GitAuthKind_GIT_AUTH_KIND_SSH_DEPLOY_KEY
	case RemoteAuthHTTPSToken, RemoteAuthGitHubApp:
		authKind = v1.GitAuthKind_GIT_AUTH_KIND_HTTPS_TOKEN
	}
	secretSet := r.ReadSecretRef != "" || r.WriteSecretRef != "" || r.EffectiveAuthKind() == RemoteAuthGitHubApp
	var tm *v1.TeamMirror
	if r.TeamMirror.Enabled || r.TeamMirror.Org != "" || r.TeamMirror.TeamSlug != "" {
		tm = &v1.TeamMirror{
			Enabled: r.TeamMirror.Enabled,
			Org:     r.TeamMirror.Org,
			Team:    r.TeamMirror.TeamSlug,
		}
	}
	return &v1.DevinfoRemote{
		Url:                r.URL,
		AuthKind:           authKind,
		SecretSet:          secretSet,
		SshPublicKey:       r.SSHPublicKey,
		HostKeyFingerprint: r.SSHHostKey,
		TeamMirror:         tm,
		Version:            r.Version,
	}
}

// DevinfoRemoteProvider supplies the configured V6 devinfo repository remote settings
// (Master Plan Part 22.2, Dev Plan §21.16, WP-192 GetDevinfoRemote).
type DevinfoRemoteProvider interface {
	GetDevinfoRemote(ctx context.Context, teamID string) (RemoteConfig, error)
}

// DevinfoRemoteProviderFunc adapts a function to DevinfoRemoteProvider.
type DevinfoRemoteProviderFunc func(ctx context.Context, teamID string) (RemoteConfig, error)

// GetDevinfoRemote calls f(ctx, teamID).
func (f DevinfoRemoteProviderFunc) GetDevinfoRemote(ctx context.Context, teamID string) (RemoteConfig, error) {
	return f(ctx, teamID)
}

// StaticRemoteProvider serves a fixed RemoteConfig (or per-team map) for tests and static deployments.
type StaticRemoteProvider struct {
	Default RemoteConfig
	ByTeam  map[string]RemoteConfig
}

// GetDevinfoRemote returns the configured RemoteConfig for teamID, falling back to Default.
func (p *StaticRemoteProvider) GetDevinfoRemote(_ context.Context, teamID string) (RemoteConfig, error) {
	if p == nil {
		return RemoteConfig{}, ErrRemoteNotConfigured
	}
	tid := normalizeTeamID(teamID)
	if cfg, ok := p.ByTeam[tid]; ok && strings.TrimSpace(cfg.URL) != "" {
		if cfg.TeamID == "" {
			cfg.TeamID = tid
		}
		return cfg, nil
	}
	if strings.TrimSpace(p.Default.URL) == "" {
		return RemoteConfig{}, ErrRemoteNotConfigured
	}
	cfg := p.Default
	if cfg.TeamID == "" {
		cfg.TeamID = tid
	}
	return cfg, nil
}

// SettingsJSONGetter reads raw JSON setting values from internal/settings without touching `hub_setting` directly
// (AGENTS.md §4 package boundary).
type SettingsJSONGetter interface {
	GetRawJSON(ctx context.Context, key string) (rawJSON string, version int64, found bool, err error)
}

// SettingsRemoteProvider resolves RemoteConfig from the `devinfo.remote` hub setting (Dev Plan §21.12, §21.16).
type SettingsRemoteProvider struct {
	Getter SettingsJSONGetter
}

// GetDevinfoRemote decodes the `devinfo.remote` setting JSON into RemoteConfig.
func (p *SettingsRemoteProvider) GetDevinfoRemote(ctx context.Context, teamID string) (RemoteConfig, error) {
	if p == nil || p.Getter == nil {
		return RemoteConfig{}, ErrRemoteNotConfigured
	}
	raw, ver, found, err := p.Getter.GetRawJSON(ctx, SettingKeyDevinfoRemote)
	if err != nil {
		return RemoteConfig{}, fmt.Errorf("devinfo: read %s setting: %w", SettingKeyDevinfoRemote, err)
	}
	if !found || strings.TrimSpace(raw) == "" || strings.TrimSpace(raw) == "null" {
		return RemoteConfig{}, ErrRemoteNotConfigured
	}
	var cfg RemoteConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return RemoteConfig{}, fmt.Errorf("devinfo: decode %s setting: %w", SettingKeyDevinfoRemote, err)
	}
	if cfg.TeamID == "" {
		cfg.TeamID = normalizeTeamID(teamID)
	}
	if cfg.Version == 0 {
		cfg.Version = ver
	}
	if strings.TrimSpace(cfg.URL) == "" {
		return RemoteConfig{}, ErrRemoteNotConfigured
	}
	return cfg, nil
}

// WindowsProviderReader reads the active hub setting `signing.windows.provider` without touching `hub_setting` directly.
type WindowsProviderReader interface {
	WindowsSigningProvider(ctx context.Context) (string, error)
}

// WindowsProviderReaderFunc adapts a function to WindowsProviderReader.
type WindowsProviderReaderFunc func(ctx context.Context) (string, error)

// WindowsSigningProvider calls f(ctx).
func (f WindowsProviderReaderFunc) WindowsSigningProvider(ctx context.Context) (string, error) {
	if f == nil {
		return WindowsProviderNone, nil
	}
	return f(ctx)
}

// SecretReader resolves encrypted secret references from internal/secrets (never logging or returning values).
// *secrets.Store satisfies this interface directly.
type SecretReader interface {
	Get(ctx context.Context, ref string) (secrets.Secret, error)
}

// TokenBroker mints single-repository GitHub App installation tokens with narrowest permissions (R10, C8).
// *tokens.Broker satisfies this interface directly.
type TokenBroker interface {
	MintGitHubAppToken(ctx context.Context, req tokens.GitHubMintRequest) (tokens.GitHubHandout, error)
}

// PolicyChecker evaluates Guild Hall RBAC permissions without reading `role_grant` directly (AGENTS.md §4).
// *policy.Engine satisfies this interface directly.
type PolicyChecker interface {
	Evaluate(ctx context.Context, req policy.Request) policy.Decision
}

// AuditEvent is one non-secret audit record emitted by devinfo hub plumbing (Master Plan Part 22.13).
type AuditEvent struct {
	Actor      string
	OnBehalfOf string
	Action     string
	Target     string
	Details    map[string]any
}

// TxAuditSink writes hash-chained audit rows both atomically inside store.Tx and standalone.
type TxAuditSink interface {
	AppendTx(ctx context.Context, w *store.Writer, ev AuditEvent) error
	Append(ctx context.Context, ev AuditEvent) error
}

// AuditLogAdapter adapts *audit.Log to TxAuditSink.
type AuditLogAdapter struct {
	log *audit.Log
}

// NewAuditLogAdapter wraps log so devinfo writes hash-chained audit rows atomically.
func NewAuditLogAdapter(log *audit.Log) TxAuditSink {
	if log == nil {
		return nil
	}
	return &AuditLogAdapter{log: log}
}

// AppendTx writes ev inside an existing SQLite store transaction.
func (a *AuditLogAdapter) AppendTx(ctx context.Context, w *store.Writer, ev AuditEvent) error {
	actor := strings.TrimSpace(ev.Actor)
	if actor == "" {
		actor = "guildhall-hub"
	}
	_, err := a.log.AppendTx(ctx, w, audit.Entry{
		Actor:      actor,
		OnBehalfOf: ev.OnBehalfOf,
		Action:     ev.Action,
		Target:     ev.Target,
		Details:    ev.Details,
	})
	return err
}

// Append writes ev in its own SQLite transaction.
func (a *AuditLogAdapter) Append(ctx context.Context, ev AuditEvent) error {
	actor := strings.TrimSpace(ev.Actor)
	if actor == "" {
		actor = "guildhall-hub"
	}
	_, err := a.log.Append(ctx, audit.Entry{
		Actor:      actor,
		OnBehalfOf: ev.OnBehalfOf,
		Action:     ev.Action,
		Target:     ev.Target,
		Details:    ev.Details,
	})
	return err
}

// AlertOccurrence is the canonical alert payload passed to AlertRaiser (Dev Plan §3.14, WP-182).
// internal/devinfo NEVER writes the SQLite `alert` table directly (AGENTS.md §4).
type AlertOccurrence struct {
	Kind       string         // "devinfo_verify_failed"
	Severity   string         // "critical" (Dev Plan §3.14)
	Source     string         // "devinfo"
	SubjectRef string         // e.g. "devinfo:team:default" or "devinfo:pr:42"
	TitleKey   string         // "alert.kind.devinfo_verify_failed"
	DedupeKey  string         // e.g. "devinfo_verify_failed:team:default"
	Detail     map[string]any // strictly non-secret structured summary
}

// AlertRaiser delivers devinfo_verify_failed alerts to internal/alerts (wired in guildd by WP-182).
type AlertRaiser interface {
	Raise(ctx context.Context, occ AlertOccurrence) error
}

// AlertRaiserFunc adapts a plain function to AlertRaiser.
type AlertRaiserFunc func(ctx context.Context, occ AlertOccurrence) error

// Raise implements AlertRaiser.
func (f AlertRaiserFunc) Raise(ctx context.Context, occ AlertOccurrence) error {
	if f == nil {
		return nil
	}
	return f(ctx, occ)
}

// AlertResolver is an optional extension of AlertRaiser that clears an alert when the next verify passes
// (Dev Plan §3.14: "Cleared when: next verify passes").
type AlertResolver interface {
	Resolve(ctx context.Context, dedupeKey, note string) error
}

// EventPublisher publishes events onto stream topics (e.g. *stream.Hub).
type EventPublisher interface {
	Publish(ctx context.Context, topic, eventType string, payload any) error
}

// MemberIdentity holds non-secret member attribution details used for git commits and MemberRef responses.
type MemberIdentity struct {
	MemberID     string
	Name         string
	GitName      string
	GitEmail     string
	FeishuOpenID string
	GitHubLogin  string
}

// MemberLookup resolves member attribution fields from SQLite or an injected directory.
type MemberLookup interface {
	LookupMember(ctx context.Context, memberID string) (MemberIdentity, error)
}

// VerifyJobRequest describes one hub `devinfo_verify` light job invocation.
type VerifyJobRequest struct {
	TeamID          string
	CommitSHA       string
	BaseSHA         string // optional; enables --scan-range <BaseSHA>..<CommitSHA>
	MatchBranch     string // optional; verifies a single match/* branch when set
	MatchBranches   []string
	InitiatorID     string
	Deep            bool
	Strict          bool
	WindowsProvider string
	Purpose         string // "use_latest" | "pr_poll" | "nightly" | "deep_weekly"
	PRNumber        int    // optional; >0 for PR poll verifications
}

// VerifyJobResult holds the completed result of a `devinfo_verify` light job.
type VerifyJobResult struct {
	JobID   string
	Commit  string
	Report  *VerifyReport
	Summary string
}

// VerifyJobRunner executes a `devinfo_verify` light job (backed by *buildq.Queue or direct store job record).
type VerifyJobRunner interface {
	RunVerifyJob(ctx context.Context, req VerifyJobRequest) (VerifyJobResult, error)
}

// DeepVerifier is an optional extension invoked during weekly Monday 06:00 `--deep` verify (R11, C17).
// Actual secret decryption lives strictly in `guild-signer` (R4, WP-120); internal/devinfo never decrypts secrets itself.
type DeepVerifier interface {
	DeepVerify(ctx context.Context, commitSHA string, matchCommits map[string]string) (*VerifyReport, error)
}

// DeepVerifierFunc adapts a function to DeepVerifier.
type DeepVerifierFunc func(ctx context.Context, commitSHA string, matchCommits map[string]string) (*VerifyReport, error)

// DeepVerify calls f(ctx, commitSHA, matchCommits).
func (f DeepVerifierFunc) DeepVerify(ctx context.Context, commitSHA string, matchCommits map[string]string) (*VerifyReport, error) {
	return f(ctx, commitSHA, matchCommits)
}

// ScratchCleaner optionally delegates removal of temporary scratch directories to internal/cleanup
// (AGENTS.md §3: only internal/cleanup may call os.RemoveAll).
type ScratchCleaner interface {
	RemoveScratchDir(path string) error
}

// SchedulerRegistrar is satisfied by *scheduler.Scheduler so devinfo can register its C20 handlers.
type SchedulerRegistrar interface {
	RegisterHandler(jobName string, h scheduler.Handler) error
}

// PullRequest represents one open pull request on guild-devinfo.
type PullRequest struct {
	Number  int
	Title   string
	Body    string
	State   string
	HeadRef string
	HeadSHA string
	BaseRef string
	BaseSHA string
	HTMLURL string
	Labels  []string
}

// CreatePRInput contains the fields required to open a proposal PR on GitHub.
type CreatePRInput struct {
	Title string
	Body  string
	Head  string
	Base  string
	Draft bool
}

// CommitStatusInput contains the fields posted to POST /repos/{owner}/{repo}/statuses/{sha}.
type CommitStatusInput struct {
	State       string // "success" | "failure" | "error" | "pending"
	Context     string // "devinfo-verify"
	Description string // <= 140 bytes, never contains secrets
	TargetURL   string
}

// DevinfoGitHubClient abstracts GitHub REST v3 calls for guild-devinfo PR polling, status checks,
// and registry proposal PRs (Master Plan Part 20.0 R10, WP-119).
type DevinfoGitHubClient interface {
	ListOpenPRs(ctx context.Context, token secrets.Secret, owner, repo, headBranch string) ([]PullRequest, error)
	CreatePR(ctx context.Context, token secrets.Secret, owner, repo string, in CreatePRInput) (PullRequest, error)
	AddLabels(ctx context.Context, token secrets.Secret, owner, repo string, number int, labels []string) error
	CreateCommitStatus(ctx context.Context, token secrets.Secret, owner, repo, sha string, in CommitStatusInput) error
}

func normalizeTeamID(teamID string) string {
	t := strings.TrimSpace(teamID)
	if t == "" {
		return DefaultTeamID
	}
	return t
}

func shortSHA(sha string) string {
	s := strings.TrimSpace(sha)
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

// DefaultMirrorPath returns the canonical bare devinfo mirror path `$GH/repos/_devinfo/guild-devinfo.git`
// (Master Plan Part 20 C17, Dev Plan §21.16).
func DefaultMirrorPath(hubRoot string) string {
	return filepath.Join(hubRoot, "repos", "_devinfo", "guild-devinfo.git")
}
