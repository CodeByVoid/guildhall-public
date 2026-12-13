package identity

import (
	"context"
	"time"
)

// AuditSink appends an audit row. Implemented by internal/audit (WP-018).
type AuditSink interface {
	Record(ctx context.Context, ev AuditEvent) error
}

// AuditEvent is one audit row recorded by identity. Secret values (tokens, credentials) never appear
// in Detail.
type AuditEvent struct {
	Action string
	Actor  string
	Target string
	Detail map[string]any
}

// AlertSink raises an alert. Only internal/alerts creates alert rows (WP-182 implements this port).
type AlertSink interface {
	Raise(ctx context.Context, a Alert) error
}

// Alert is an alert request routed to the on-duty person.
type Alert struct {
	Kind      string // e.g. "feishu_sync_failed", "member_left"
	Severity  string // "info" | "warning" | "critical"
	Subject   string
	DedupeKey string
	Detail    map[string]any
}

// Publisher publishes an event on a stream topic (implemented by internal/stream, WP-016).
type Publisher interface {
	Publish(ctx context.Context, topic, event string, payload any) error
}

// Reauthorizer notifies live transports (such as internal/stream, WP-016) when a device is revoked or
// a member's roles change so sockets close (4003) or re-evaluate subscriptions.
type Reauthorizer interface {
	RevokeDevice(ctx context.Context, deviceID string) error
	ReauthorizeMember(ctx context.Context, memberID string, rolesVersion int64) error
}

// FeishuUserToken holds a member's Feishu OAuth tokens handed off to the token broker (WP-019).
// String and GoString always return "[redacted]" so tokens never leak to logs or formatted errors.
type FeishuUserToken struct {
	AccessToken      string
	RefreshToken     string
	ExpiresAt        time.Time
	RefreshExpiresAt time.Time
	Scope            string
}

// String redacts token material.
func (FeishuUserToken) String() string { return "[redacted]" }

// GoString redacts token material.
func (FeishuUserToken) GoString() string { return "identity.FeishuUserToken{[redacted]}" }

// TokenBroker persists and refreshes per-member Feishu user tokens (C8, WP-019).
type TokenBroker interface {
	StoreFeishuUserToken(ctx context.Context, memberID string, tok FeishuUserToken) error
	DeleteFeishuUserToken(ctx context.Context, memberID string) error
}

// FeishuAuthorizeParams are the parameters used to build a Feishu OAuth authorize URL.
type FeishuAuthorizeParams struct {
	State         string
	CodeChallenge string
	RedirectURI   string
	ForcePrompt   bool // true for REAUTH (H5 emergency re-authentication)
}

// FeishuUserInfo is the contact data returned by Feishu for a signed-in user or org contact.
type FeishuUserInfo struct {
	OpenID       string
	UnionID      string
	Name         string
	Email        string
	DepartmentID string
	Locale       string
	IsResigned   bool
	IsDeleted    bool
}

// FeishuClient abstracts Feishu OAuth and Contacts HTTP calls (default base https://open.feishu.cn).
type FeishuClient interface {
	AuthorizeURL(params FeishuAuthorizeParams) (string, error)
	ExchangeCode(ctx context.Context, code, codeVerifier, redirectURI string) (FeishuUserToken, error)
	GetUserInfo(ctx context.Context, userAccessToken string) (FeishuUserInfo, error)
	ListOrgUsers(ctx context.Context) ([]FeishuUserInfo, error)
}

// WallPairRequest/Result are the minimal port types for delegating AuthService.PairWall to WP-320.
type WallPairer interface {
	PairWall(ctx context.Context, req WallPairInput) (WallPairOutput, error)
}

// WallPairInput carries PairWall fields when delegated to the wall module.
type WallPairInput struct {
	IdempotencyKey string
	PairingCode    string
	Name           string
	Scope          string
	Mode           string
	AmbientStart   *string
	Language       string
	AppVersion     string
}

// WallPairOutput carries the paired wall device and wall token returned by the wall module.
type WallPairOutput struct {
	ID           string
	Name         string
	Scope        string
	Mode         string
	AmbientStart *string
	AppVersion   string
	PairedBy     string
	LastSeen     *int64
	RevokedAt    *int64
	Version      int64
	WallToken    string
}

// CrashReportsAdminPolicy reports the hub-wide diagnostics.crash_reports.enabled setting without
// reading hub_setting directly (only internal/settings reads hub_setting, Dev Plan §1).
type CrashReportsAdminPolicy interface {
	CrashReportsAdminEnabled(ctx context.Context) bool
}

// RoleNotice describes a Feishu notification triggered by a role grant, revoke, or expiry
// (R29, Master Plan 8.3 & 8.4, WP-180). In particular, granting or revoking release_manager
// always sends a Feishu notice to the hub owner.
type RoleNotice struct {
	Event       string // "role.granted" | "role.revoked" | "role.expired"
	RecipientID string // member_id receiving the notice (e.g. hub owner or role holder)
	MemberID    string // member_id whose role changed
	Role        Role
	Scope       string
	ActorID     string
	Reason      string
	ExpiresAt   *int64
}

// Notifier delivers Feishu role-change notices (wired to Feishu/outbox in production, fake in tests).
type Notifier interface {
	NotifyRoleChanged(ctx context.Context, notice RoleNotice) error
}

// DepartmentProjectsResolver resolves which project IDs belong to a department for dept_lead
// grant authority (Master Plan C7, ADR 0125).
type DepartmentProjectsResolver interface {
	ProjectsInDepartment(ctx context.Context, departmentID string) ([]string, error)
}

// DepartmentProjectsFunc adapts a function onto DepartmentProjectsResolver.
type DepartmentProjectsFunc func(ctx context.Context, departmentID string) ([]string, error)

func (f DepartmentProjectsFunc) ProjectsInDepartment(ctx context.Context, departmentID string) ([]string, error) {
	return f(ctx, departmentID)
}

// TwoPersonPending describes a newly created pending or solo-delayed two-person action returned
// by GrantRole / RevokeRole (members.proto TwoPersonPending, R30, WP-180).
type TwoPersonPending struct {
	RequestID string
	State     string // "pending" | "solo_delayed"
	SoloDueAt *int64
	ExpiresAt int64
}

// TwoPersonRequestInput carries the parameters needed by TwoPersonCoordinator to create a
// two-person request for super_admin grant/revoke or revoking the last release_manager (R30).
type TwoPersonRequestInput struct {
	Action        string
	Target        string
	Summary       string
	Payload       map[string]any
	InitiatorID   string
	Reason        string
	ClientKind    ClientKind
	SoloConfirmed bool
}

// TwoPersonCoordinator decouples internal/identity from internal/twoperson (acyclic deps).
// Implemented by twoperson.NewIdentityCoordinator(mgr).
type TwoPersonCoordinator interface {
	RequestFromIdentity(ctx context.Context, in TwoPersonRequestInput) (TwoPersonPending, error)
}

type nopAuditSink struct{}

func (nopAuditSink) Record(context.Context, AuditEvent) error { return nil }

type nopAlertSink struct{}

func (nopAlertSink) Raise(context.Context, Alert) error { return nil }

type nopPublisher struct{}

func (nopPublisher) Publish(context.Context, string, string, any) error { return nil }

type nopReauthorizer struct{}

func (nopReauthorizer) RevokeDevice(context.Context, string) error             { return nil }
func (nopReauthorizer) ReauthorizeMember(context.Context, string, int64) error { return nil }

type nopTokenBroker struct{}

func (nopTokenBroker) StoreFeishuUserToken(context.Context, string, FeishuUserToken) error {
	return nil
}
func (nopTokenBroker) DeleteFeishuUserToken(context.Context, string) error { return nil }

type defaultCrashReportsAdminPolicy struct{}

func (defaultCrashReportsAdminPolicy) CrashReportsAdminEnabled(context.Context) bool { return true }

type nopNotifier struct{}

func (nopNotifier) NotifyRoleChanged(context.Context, RoleNotice) error { return nil }
