package api

import (
	"context"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
)

// TokenVerifier authenticates a member Bearer access token into an identity.Session.
// Satisfied directly by *identity.Service (WP-015).
type TokenVerifier interface {
	VerifyAccessToken(ctx context.Context, rawToken string) (identity.Session, error)
}

// WallTokenVerifier authenticates a TV wall Bearer token into a WallSession (Dev Plan §2.2 step 7).
// Implemented by internal/wall (WP-320).
type WallTokenVerifier interface {
	VerifyWallToken(ctx context.Context, rawToken string) (WallSession, error)
}

// PrivacyChecker reports whether memberID must acknowledge the current privacy notice version
// before calling non-exempt RPCs (Dev Plan §2.2 step 8, R38, ADR 0013).
// Implemented by internal/privacy (WP-185).
type PrivacyChecker interface {
	NeedsPrivacyAck(ctx context.Context, memberID string) (bool, error)
}

// RoleChecker reports whether memberID holds role (directly or via V6-1 role inclusion) at scope.
// Satisfied by NewIdentityRoleChecker(identitySvc) or internal/policy (WP-021).
type RoleChecker interface {
	HasRole(ctx context.Context, memberID string, role identity.Role, scope string) (bool, error)
}

// PermissionChecker checks fine-grained V6-1 effective permissions (Master Plan C7, WP-021/WP-180).
type PermissionChecker interface {
	Allow(ctx context.Context, memberID, permission, scope string) (bool, error)
}

// DeviceReauthKeyLoader fetches a device's registered SPKI DER P-256 public key for mobile
// emergency-action re-authentication (Dev Plan §2.2 step 9, R36).
type DeviceReauthKeyLoader interface {
	ReauthPublicKey(ctx context.Context, deviceID string) ([]byte, error)
}

// AuditEvent is one mutation audit entry recorded by api's audit hook (Master Plan C1).
// Secret values (tokens, credentials) must never appear in Details.
type AuditEvent struct {
	Actor   string
	Action  string
	Target  string
	Details map[string]any
	At      time.Time
}

// AuditSink persists mutation audit rows. Satisfied by NewAuditLogSink(*audit.Log).
type AuditSink interface {
	Record(ctx context.Context, ev AuditEvent) error
}

type auditLogSink struct {
	log *audit.Log
}

// NewAuditLogSink adapts *audit.Log (WP-018) onto api.AuditSink.
func NewAuditLogSink(al *audit.Log) AuditSink {
	if al == nil {
		return nil
	}
	return &auditLogSink{log: al}
}

func (a *auditLogSink) Record(ctx context.Context, ev AuditEvent) error {
	var atMs int64
	if !ev.At.IsZero() {
		atMs = ev.At.UTC().UnixMilli()
	}
	_, err := a.log.Append(ctx, audit.Entry{
		Actor:   ev.Actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Details,
		At:      atMs,
	})
	return err
}
