package privacy

import (
	"context"
	"log/slog"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// AuditEvent is one audit record produced by internal/privacy.
// Secret values never appear in Details.
type AuditEvent struct {
	Actor   string
	Action  string
	Target  string
	Details map[string]any
}

// TxAuditSink appends a hash-chained audit row inside an existing store write transaction so that
// privacy notice publishes and acknowledgements commit atomically with their audit rows (Master Plan C11).
type TxAuditSink interface {
	AppendTx(ctx context.Context, w *store.Writer, ev AuditEvent) error
}

// AuditLogAdapter adapts *audit.Log onto TxAuditSink.
type AuditLogAdapter struct {
	log *audit.Log
}

// NewAuditLogAdapter wraps log for atomic transaction-scoped audit recording.
func NewAuditLogAdapter(log *audit.Log) TxAuditSink {
	if log == nil {
		return nil
	}
	return &AuditLogAdapter{log: log}
}

// AppendTx implements TxAuditSink.
func (a *AuditLogAdapter) AppendTx(ctx context.Context, w *store.Writer, ev AuditEvent) error {
	_, err := a.log.AppendTx(ctx, w, audit.Entry{
		Actor:   ev.Actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Details,
	})
	return err
}

// Publisher broadcasts stream events (`privacy.notice_published`, `privacy.acked`) onto
// stream topics (`hub` and `me:<member_id>`). *stream.Hub implements this interface directly.
type Publisher interface {
	Publish(ctx context.Context, topic, event string, payload any) error
}

// RoleChecker reports whether memberID holds role (directly or via V6-1 inclusion) at scope.
// Satisfied directly by api.RoleChecker / api.NewIdentityRoleChecker.
type RoleChecker interface {
	HasRole(ctx context.Context, memberID string, role identity.Role, scope string) (bool, error)
}

// RoleResolver loads a member's active V6-1 role grants.
// *identity.Service implements this interface directly.
type RoleResolver interface {
	RolesOf(ctx context.Context, memberID string) ([]identity.RoleGrant, error)
}

// PermissionChecker checks fine-grained V6-1 effective permissions (`privacy.publish`).
// *policy.Engine implements this interface directly.
type PermissionChecker interface {
	Allow(ctx context.Context, memberID, permission, scope string) (bool, error)
}

// TokenVerifier verifies a Bearer access token for Connect RPC handlers when called standalone.
// *identity.Service implements this interface directly.
type TokenVerifier interface {
	VerifyAccessToken(ctx context.Context, rawToken string) (identity.Session, error)
}

// OnDutyResolver looks up the current on-duty primary person for "Questions? Contact {admin}" (WP-185 step 4).
// When nil in Options, Service falls back to querying active `on_duty_slot` rows in SQLite.
type OnDutyResolver interface {
	PrimaryOnDuty(ctx context.Context) (MemberRef, bool, error)
}

// OnDutyFunc adapts a function onto OnDutyResolver.
type OnDutyFunc func(ctx context.Context) (MemberRef, bool, error)

// PrimaryOnDuty implements OnDutyResolver.
func (f OnDutyFunc) PrimaryOnDuty(ctx context.Context) (MemberRef, bool, error) {
	return f(ctx)
}

// OwnerResolver looks up the hub owner for fallback contact attribution ("Questions? Contact {admin}")
// and default v1 `published_by` attribution. When nil in Options, Service reads `hub_owner` in SQLite.
type OwnerResolver interface {
	HubOwner(ctx context.Context) (MemberRef, bool, error)
}

// OwnerFunc adapts a function onto OwnerResolver.
type OwnerFunc func(ctx context.Context) (MemberRef, bool, error)

// HubOwner implements OwnerResolver.
func (f OwnerFunc) HubOwner(ctx context.Context) (MemberRef, bool, error) {
	return f(ctx)
}

// Options configures a privacy Service.
type Options struct {
	// Settings is the hub settings registry (Dev Plan §1: only internal/settings reads `hub_setting`).
	Settings *settings.Registry

	// Audit / AuditLog persists atomic hash-chained audit entries (`privacy.acked`, `privacy.notice_published`).
	Audit    TxAuditSink
	AuditLog *audit.Log // convenience: wrapped with NewAuditLogAdapter when Audit is nil

	// Publisher broadcasts `privacy.notice_published` and `privacy.acked` on `hub` and `me:<id>`.
	Publisher Publisher

	// Authorization ports for AdminService.PublishPrivacyNotice (fail closed when all three are nil).
	// Precedence: Permissions (`privacy.publish`) > RoleChecker (`admin` at scope `all`) > Roles (`RolesOf`).
	Permissions PermissionChecker
	RoleChecker RoleChecker
	Roles       RoleResolver

	// Verifier verifies Bearer tokens when MeHandler / AdminHandler are invoked outside api.Server.
	Verifier TokenVerifier

	// Contact admin attribution ports (optional; fall back to SQLite `on_duty_slot` -> `hub_owner` -> "Admin").
	OnDuty OnDutyResolver
	Owner  OwnerResolver

	// DeepLinks configures deep links for Feishu privacy gate cards.
	DeepLinks feishu.DeepLinkConfig

	Now    func() time.Time
	Logger *slog.Logger
}
