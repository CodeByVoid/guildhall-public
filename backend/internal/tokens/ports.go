package tokens

import (
	"context"
	"encoding"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

// FeishuRefresher refreshes a member's Feishu OAuth user token using their refresh_token.
// Implementations must never log tokens or include token material in errors.
type FeishuRefresher interface {
	RefreshUserToken(ctx context.Context, refreshToken secrets.Secret) (identity.FeishuUserToken, error)
}

// GitHubUserToken holds a member's optional GitHub user OAuth token for "act as user" reads.
// Formatting, JSON/text marshaling, and slog output always redact token fields.
type GitHubUserToken struct {
	AccessToken      string
	RefreshToken     string
	ExpiresAt        time.Time // zero value means non-expiring token
	RefreshExpiresAt time.Time
	Scope            string
	Login            string
}

// String redacts token material.
func (GitHubUserToken) String() string { return secrets.Redacted }

// GoString redacts token material.
func (GitHubUserToken) GoString() string { return secrets.Redacted }

// Format ensures all fmt verbs redact token material.
func (GitHubUserToken) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, secrets.Redacted) }

// MarshalText redacts token material.
func (GitHubUserToken) MarshalText() ([]byte, error) { return []byte(secrets.Redacted), nil }

// MarshalJSON redacts token material.
func (GitHubUserToken) MarshalJSON() ([]byte, error) {
	return []byte(`"` + secrets.Redacted + `"`), nil
}

// LogValue redacts token material in slog output.
func (GitHubUserToken) LogValue() slog.Value { return slog.StringValue(secrets.Redacted) }

// GitHubUserRefresher refreshes an expiring GitHub user OAuth token.
type GitHubUserRefresher interface {
	RefreshUserToken(ctx context.Context, refreshToken secrets.Secret) (GitHubUserToken, error)
}

// GitHubAppKind identifies one of the two Guild Hall GitHub Apps (R10, Master Plan C8).
type GitHubAppKind string

const (
	// GitHubAppHub ("Guild Hall Hub") operates on team app repositories and read-only on guild-devinfo.
	GitHubAppHub GitHubAppKind = "guildhall-hub"
	// GitHubAppDevinfo ("guildhall-devinfo") operates ONLY on the guild-devinfo repository.
	GitHubAppDevinfo GitHubAppKind = "guildhall-devinfo"
)

// GitHubPurpose is the narrow operation scope for minting a single-repository installation token (R10, C8).
type GitHubPurpose string

const (
	PurposePush                      GitHubPurpose = "push"
	PurposePR                        GitHubPurpose = "pr"
	PurposeStatus                    GitHubPurpose = "status"
	PurposeDevinfoRead               GitHubPurpose = "devinfo_read"
	PurposeDevinfoPROpen             GitHubPurpose = "devinfo_pr_open"
	PurposeDevinfoSigningMaintenance GitHubPurpose = "devinfo_signing_maintenance"
	PurposeDevinfoStatus             GitHubPurpose = "devinfo_status"
)

// GitHubAppConfig holds non-secret coordinates for one GitHub App installation.
// The app's private key is stored separately encrypted in internal/secrets (never in config).
type GitHubAppConfig struct {
	AppID          string
	InstallationID int64
	PrivateKeyRef  string // default "github/app/<app_kind>"
}

// GitHubMintParams is passed to GitHubAppClient.MintInstallationToken.
type GitHubMintParams struct {
	App            GitHubAppKind
	AppID          string
	InstallationID int64
	PrivateKeyPEM  secrets.Secret
	Repository     string            // single repository name (never wildcard/all)
	Permissions    map[string]string // narrowest permissions for purpose
}

// GitHubInstallationToken is the minted single-repository GitHub App token returned by GitHubAppClient.
type GitHubInstallationToken struct {
	Token       secrets.Secret
	ExpiresAt   time.Time
	Repository  string
	Permissions map[string]string
}

// String redacts token material.
func (GitHubInstallationToken) String() string { return secrets.Redacted }

// GoString redacts token material.
func (GitHubInstallationToken) GoString() string { return secrets.Redacted }

// LogValue redacts token material.
func (GitHubInstallationToken) LogValue() slog.Value { return slog.StringValue(secrets.Redacted) }

// GitHubAppClient exchanges an App JWT for a narrowed single-repository installation access token.
type GitHubAppClient interface {
	MintInstallationToken(ctx context.Context, params GitHubMintParams) (GitHubInstallationToken, error)
}

// FeishuHandout is a short-lived in-process token copy handed out to guildd's Feishu MCP client (C8).
// It never leaves guildd and always redacts itself when formatted, logged, or marshaled.
type FeishuHandout struct {
	MemberID         string
	Token            secrets.Secret
	Scope            string
	ExpiresAt        time.Time
	HandoutExpiresAt time.Time
}

var (
	_ fmt.Stringer           = FeishuHandout{}
	_ fmt.GoStringer         = FeishuHandout{}
	_ fmt.Formatter          = FeishuHandout{}
	_ encoding.TextMarshaler = FeishuHandout{}
	_ json.Marshaler         = FeishuHandout{}
	_ slog.LogValuer         = FeishuHandout{}
)

// Zero wipes the handout's token bytes.
func (h *FeishuHandout) Zero() { h.Token.Zero() }

// String always redacts handout token material.
func (FeishuHandout) String() string { return secrets.Redacted }

// GoString always redacts handout token material.
func (FeishuHandout) GoString() string { return secrets.Redacted }

// Format always writes "[redacted]".
func (FeishuHandout) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, secrets.Redacted) }

// MarshalText always returns "[redacted]".
func (FeishuHandout) MarshalText() ([]byte, error) { return []byte(secrets.Redacted), nil }

// MarshalJSON always returns `"[redacted]"`.
func (FeishuHandout) MarshalJSON() ([]byte, error) { return []byte(`"` + secrets.Redacted + `"`), nil }

// LogValue always returns "[redacted]".
func (FeishuHandout) LogValue() slog.Value { return slog.StringValue(secrets.Redacted) }

// GitHubHandout is a short-lived in-process GitHub token copy (never passed to executor envs, §16.6).
type GitHubHandout struct {
	App              GitHubAppKind // empty for GitHub user tokens
	MemberID         string        // set for GitHub user tokens
	Purpose          GitHubPurpose
	Repository       string
	Permissions      map[string]string
	Token            secrets.Secret
	ExpiresAt        time.Time
	HandoutExpiresAt time.Time
}

var (
	_ fmt.Stringer           = GitHubHandout{}
	_ fmt.GoStringer         = GitHubHandout{}
	_ fmt.Formatter          = GitHubHandout{}
	_ encoding.TextMarshaler = GitHubHandout{}
	_ json.Marshaler         = GitHubHandout{}
	_ slog.LogValuer         = GitHubHandout{}
)

// Zero wipes the handout's token bytes.
func (h *GitHubHandout) Zero() { h.Token.Zero() }

// String always redacts handout token material.
func (GitHubHandout) String() string { return secrets.Redacted }

// GoString always redacts handout token material.
func (GitHubHandout) GoString() string { return secrets.Redacted }

// Format always writes "[redacted]".
func (GitHubHandout) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, secrets.Redacted) }

// MarshalText always returns "[redacted]".
func (GitHubHandout) MarshalText() ([]byte, error) { return []byte(secrets.Redacted), nil }

// MarshalJSON always returns `"[redacted]"`.
func (GitHubHandout) MarshalJSON() ([]byte, error) { return []byte(`"` + secrets.Redacted + `"`), nil }

// LogValue always returns "[redacted]".
func (GitHubHandout) LogValue() slog.Value { return slog.StringValue(secrets.Redacted) }

// AuditSink records token lifecycle audit entries (e.g. token.github_minted). Never carries tokens.
type AuditSink interface {
	Record(ctx context.Context, ev AuditEvent) error
}

// AuditEvent is one audit row produced by tokens.
type AuditEvent struct {
	Actor   string
	Action  string
	Target  string
	Details map[string]any
}

// AuditLogSink adapts *audit.Log to AuditSink.
func AuditLogSink(log *audit.Log) AuditSink {
	if log == nil {
		return nopAuditSink{}
	}
	return auditLogAdapter{log: log}
}

type auditLogAdapter struct{ log *audit.Log }

func (a auditLogAdapter) Record(ctx context.Context, ev AuditEvent) error {
	actor := ev.Actor
	if actor == "" {
		actor = "guildhall-hub"
	}
	_, err := a.log.Append(ctx, audit.Entry{
		Actor:   actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Details,
	})
	return err
}

// MetricsRecorder observes token refresh results (`guildhall_token_refresh_total{kind,result}`, C8).
type MetricsRecorder interface {
	IncTokenRefresh(kind, result string)
}

// FeishuRefreshFailureHook is called when a member's Feishu token refresh fails so Feishu tools
// can pause and ask the member to sign in again (Dev Plan §16.9, C8).
type FeishuRefreshFailureHook func(ctx context.Context, memberID string, reason string)

type nopAuditSink struct{}

func (nopAuditSink) Record(context.Context, AuditEvent) error { return nil }

type nopMetrics struct{}

func (nopMetrics) IncTokenRefresh(string, string) {}
