package handover

import (
	"context"
	"log/slog"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// PolicyAuthorizer evaluates caller permissions, target reassignment role eligibility, and
// active admin enumeration without reading SQLite table `role_grant` directly from internal/handover
// (AGENTS.md §4: only internal/policy reads role_grant).
type PolicyAuthorizer interface {
	LoadActor(ctx context.Context, memberID string) (policy.Actor, error)
	Allow(ctx context.Context, memberID, permission, scope string) (bool, error)
	OnDutyEligible(ctx context.Context, memberID string) (bool, error)
	ListActiveAdminIDs(ctx context.Context) ([]string, error)
}

// AuditEvent is one non-secret audit record emitted by handover.
type AuditEvent struct {
	Actor   string
	Action  string
	Target  string
	Details map[string]any
}

// AuditSink records handover audit entries.
type AuditSink interface {
	Record(ctx context.Context, ev AuditEvent) error
}

// TxAuditSink is an optional extension of AuditSink that writes audit rows inside a store.Writer tx
// so domain state transitions and hash-chained audit rows commit atomically.
type TxAuditSink interface {
	AuditSink
	RecordTx(ctx context.Context, w *store.Writer, ev AuditEvent) error
}

// AlertInput is the alert payload passed to AlertRaiser (always routed through internal/alerts,
// never writing to SQLite table `alert` or sending direct admin Feishu notifications — WP-182).
type AlertInput struct {
	Kind       string
	Severity   string // "info" | "warning" | "critical"
	Source     string
	SubjectRef string
	TitleKey   string
	DedupeKey  string
	Detail     map[string]any
}

// AlertRaiser raises and clears operational alerts via internal/alerts.
type AlertRaiser interface {
	Raise(ctx context.Context, in AlertInput) error
	Clear(ctx context.Context, dedupeKey string) error
}

// SessionVerifier authenticates Bearer access tokens when AdminHandler runs outside api auth middleware.
type SessionVerifier interface {
	VerifyAccessToken(ctx context.Context, token string) (identity.Session, error)
}

// ---------- Resource discovery and resolution ports (all 9 WP-183 item categories) ----------

// DiscoveredApproval describes a pending approval or release sign-off discovered by an external port.
type DiscoveredApproval struct {
	Kind        string // KindApproval or KindSignoff
	Ref         string
	Summary     string
	ProjectID   string
	SuggestedTo string
}

// ApprovalPort optionally extends discovery and resolution of pending approvals and release sign-offs
// (for example in-memory Feishu approval instances alongside SQLite `two_person_request` & `approval_ref`).
type ApprovalPort interface {
	ListPendingApprovals(ctx context.Context, memberID string) ([]DiscoveredApproval, error)
	ReassignApproval(ctx context.Context, ref, toMemberID, actorID, note string) error
	CancelApproval(ctx context.Context, ref, actorID, note string) error
	IsApprovalResolved(ctx context.Context, ref string) (bool, error)
}

// TwoPersonPort optionally delegates cancelling a pending `two_person_request` to *twoperson.Manager
// so `twoperson.cancelled` events, audit rows, and Feishu card updates run through C7's coordinator.
type TwoPersonPort interface {
	CancelTwoPerson(ctx context.Context, requestID, actorID, reason string) error
}

// ProviderLoginInfo describes one provider account whose latest login was initiated by a member.
type ProviderLoginInfo struct {
	AccountID string
	Vendor    string
	Label     string
}

// ProviderLoginPort optionally discovers subscription provider logins and initiates re-login on reassign.
// When nil, handover discovers provider logins from SQLite `provider_account` + latest `provider.login`
// audit row (Master Plan C7).
type ProviderLoginPort interface {
	ListProviderLogins(ctx context.Context, memberID string) ([]ProviderLoginInfo, error)
	StartReassignLogin(ctx context.Context, actorID, toMemberID, accountID string) error
}

// WallPort optionally revokes wall pairings and closes live wall connections on close.
// When nil, handover clears `wall_device.token_hash` inside the SQLite transaction.
type WallPort interface {
	RevokeWall(ctx context.Context, actorID, wallID, reason string) error
}

// LockInfo describes a held branch/repo/devinfo/archive lock.
type LockInfo struct {
	Resource     string
	HolderTurnID string
	FencingToken int64
	Expired      bool
}

// LockPort optionally releases held locks through *locks.Manager (keeping monotonic lease memory
// and waiters synchronized). When nil, handover clears the SQLite `lock` row inside the transaction.
type LockPort interface {
	ReleaseLock(ctx context.Context, actorID, resource string) error
	IsLockReleased(ctx context.Context, resource string) (bool, error)
}

// DevinfoRecipient describes an age recipient entry in devinfo `keys/recipients.yaml`.
type DevinfoRecipient struct {
	Name   string // e.g. "rm-alice"
	Age    string // public age1... key (not secret)
	Role   string // e.g. "release_manager"
	Member string // member ID or login
}

// DevinfoRecipientPort discovers a release manager's devinfo age recipient and links/checks the
// WP-194 "Remove a release manager" (`remove_release_manager`) guided checklist run.
type DevinfoRecipientPort interface {
	FindRecipientsForMember(ctx context.Context, memberID, githubLogin string) ([]DevinfoRecipient, error)
	// StartOrLinkRemovalWizard ensures a `remove_release_manager` checklist run exists for memberID
	// (or returns the existing run ID). Called when closing a devinfo_recipient item.
	StartOrLinkRemovalWizard(ctx context.Context, actorID, memberID, recipientRef, note string) (checklistRunID string, err error)
	// IsRemovalCompleted reports whether the recipient has been removed (or its `remove_release_manager`
	// checklist run is in state `done`).
	IsRemovalCompleted(ctx context.Context, memberID, recipientRef string) (bool, error)
}

// ProjectFeishuGroup pairs a Guild Hall project with its configured Feishu group chat ID.
type ProjectFeishuGroup struct {
	ProjectID   string
	ProjectName string
	ChatID      string
}

// FeishuGroupInfo describes a Guild Hall Feishu group administered by a member.
type FeishuGroupInfo struct {
	ChatID      string
	ProjectID   string
	ProjectName string
	GroupName   string
}

// FeishuGroupPort discovers Guild Hall Feishu groups owned by a member and assigns a new group owner
// through Feishu chat APIs / outbox.
type FeishuGroupPort interface {
	ListAdministeredGroups(ctx context.Context, memberID, feishuOpenID string, projectGroups []ProjectFeishuGroup) ([]FeishuGroupInfo, error)
	AssignGroupOwner(ctx context.Context, chatID, toMemberID, toFeishuOpenID, actorID string) error
	IsGroupOwnerChanged(ctx context.Context, chatID, oldMemberID, oldFeishuOpenID string) (bool, error)
}

// BuildNodePort optionally revokes a build node through *nodes.Manager (revoking mTLS certs,
// closing active node sessions, and emitting `node.state`). When nil, handover updates
// `build_nodes.state = 'revoked'` inside the SQLite transaction.
type BuildNodePort interface {
	RevokeNode(ctx context.Context, actorID, nodeID, reason string) error
}

// Config configures handover.Service timings and options. Zero values select WP-183 defaults.
type Config struct {
	// OverdueAfter is how long an open handover item may remain unresolved before raising a
	// warning reminder alert (default 7 days per WP-183 step 5 & Master Plan C7).
	OverdueAfter time.Duration
	// RequireDevinfoWizardDone, when true, refuses manual `close` on a `devinfo_recipient` item
	// until DevinfoRecipientPort.IsRemovalCompleted returns true (Master Plan 22.18 strict mode).
	// When false (default), `close` starts/links the `remove_release_manager` checklist run and
	// marks the item closed.
	RequireDevinfoWizardDone bool
}

func (c Config) withDefaults() Config {
	if c.OverdueAfter <= 0 {
		c.OverdueAfter = DefaultOverdueAfter
	}
	return c
}

// Deps supplies collaborators for handover.Service. Only Store is strictly required;
// Policy should always be wired in production (required for role/permission validation).
type Deps struct {
	Policy        PolicyAuthorizer
	Audit         AuditSink
	Alerts        AlertRaiser
	Sessions      SessionVerifier
	Approvals     ApprovalPort
	TwoPerson     TwoPersonPort
	ProviderLogin ProviderLoginPort
	Walls         WallPort
	Locks         LockPort
	Devinfo       DevinfoRecipientPort
	FeishuGroups  FeishuGroupPort
	BuildNodes    BuildNodePort
	Logger        *slog.Logger
	Now           func() time.Time
}

type nopAuditSink struct{}

func (nopAuditSink) Record(context.Context, AuditEvent) error { return nil }

type nopAlertRaiser struct{}

func (nopAlertRaiser) Raise(context.Context, AlertInput) error { return nil }
func (nopAlertRaiser) Clear(context.Context, string) error     { return nil }
