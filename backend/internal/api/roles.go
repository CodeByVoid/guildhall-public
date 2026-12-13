package api

import (
	"context"
	"fmt"

	connect "connectrpc.com/connect/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/identity"
)

// RequireRole verifies that the authenticated caller in ctx holds role (directly or via V6-1 role
// inclusion) at scope. Returns unauthenticated/token_expired when unauthenticated, or the canonical
// permission_denied reason (`super_admin_only`, `release_manager_required`, or `role`) when denied.
func RequireRole(ctx context.Context, checker RoleChecker, role identity.Role, scope string) error {
	sess, ok := identity.SessionFromContext(ctx)
	if !ok {
		return ErrUnauthenticated(ReasonTokenExpired, "missing authentication")
	}
	if checker == nil {
		return ErrPermissionDenied(ReasonRole, "role checker not configured")
	}
	if scope == "" {
		scope = identity.ScopeAll
	}
	allowed, err := checker.HasRole(ctx, sess.MemberID, role, scope)
	if err != nil {
		return fmt.Errorf("api: check role %s for %s: %w", role, sess.MemberID, err)
	}
	if !allowed {
		return roleDeniedError(role)
	}
	return nil
}

// RequireAnyRole verifies that the authenticated caller in ctx holds at least one of roles at scope.
func RequireAnyRole(ctx context.Context, checker RoleChecker, scope string, roles ...identity.Role) error {
	sess, ok := identity.SessionFromContext(ctx)
	if !ok {
		return ErrUnauthenticated(ReasonTokenExpired, "missing authentication")
	}
	if checker == nil || len(roles) == 0 {
		return ErrPermissionDenied(ReasonRole, "role does not allow this action")
	}
	if scope == "" {
		scope = identity.ScopeAll
	}
	for _, r := range roles {
		allowed, err := checker.HasRole(ctx, sess.MemberID, r, scope)
		if err != nil {
			return fmt.Errorf("api: check role %s for %s: %w", r, sess.MemberID, err)
		}
		if allowed {
			return nil
		}
	}
	if len(roles) == 1 {
		return roleDeniedError(roles[0])
	}
	return ErrPermissionDenied(ReasonRole, "caller lacks required role")
}

// RequirePermission verifies that the authenticated caller in ctx holds permission at scope via
// PermissionChecker (Master Plan C7 / WP-021 policy engine).
func RequirePermission(ctx context.Context, checker PermissionChecker, permission, scope string) error {
	sess, ok := identity.SessionFromContext(ctx)
	if !ok {
		return ErrUnauthenticated(ReasonTokenExpired, "missing authentication")
	}
	if checker == nil {
		return ErrPermissionDenied(ReasonRole, "permission checker not configured")
	}
	if scope == "" {
		scope = identity.ScopeAll
	}
	allowed, err := checker.Allow(ctx, sess.MemberID, permission, scope)
	if err != nil {
		return fmt.Errorf("api: check permission %s for %s: %w", permission, sess.MemberID, err)
	}
	if !allowed {
		return ErrPermissionDenied(ReasonRole, "permission denied")
	}
	return nil
}

func roleDeniedError(role identity.Role) *Error {
	switch role {
	case identity.RoleSuperAdmin:
		return ErrPermissionDenied(ReasonSuperAdminOnly, "action requires super_admin")
	case identity.RoleReleaseManager:
		return ErrPermissionDenied(ReasonReleaseManagerRequired, "action requires release_manager")
	default:
		return ErrPermissionDenied(ReasonRole, fmt.Sprintf("action requires role %s", role))
	}
}

// RoleRequirement declares an interceptor-enforced role or permission requirement for one RPC procedure.
type RoleRequirement struct {
	AnyRole    []identity.Role // caller must hold at least one of these roles
	Permission string          // optional fine-grained permission checked via PermissionChecker
	Scope      string          // defaults to "all"
}

// MethodRoleInterceptor enforces declarative per-procedure role/permission requirements using the
// injected RoleChecker and/or PermissionChecker. Procedures absent from rules pass through so
// handlers can apply dynamic resource-scoped checks via RequireRole / RequirePermission.
func MethodRoleInterceptor(
	roles RoleChecker,
	perms PermissionChecker,
	rules map[string]RoleRequirement,
) connect.ServerInterceptor {
	return func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			req, ok := rules[spec.Procedure]
			if !ok {
				return next(ctx, spec, stream)
			}
			scope := req.Scope
			if scope == "" {
				scope = identity.ScopeAll
			}
			if len(req.AnyRole) > 0 {
				if err := RequireAnyRole(ctx, roles, scope, req.AnyRole...); err != nil {
					return err
				}
			}
			if req.Permission != "" {
				if err := RequirePermission(ctx, perms, req.Permission, scope); err != nil {
					return err
				}
			}
			return next(ctx, spec, stream)
		}
	}
}

type identityRoleChecker struct {
	svc *identity.Service
}

// NewIdentityRoleChecker adapts *identity.Service (WP-015) onto RoleChecker using the V6-1 role
// inclusion hierarchy (R29): super_admin includes admin; dept_lead includes lead; lead includes
// developer; developer includes builder; builder includes member.
func NewIdentityRoleChecker(svc *identity.Service) RoleChecker {
	if svc == nil {
		return nil
	}
	return &identityRoleChecker{svc: svc}
}

func (c *identityRoleChecker) HasRole(ctx context.Context, memberID string, want identity.Role, scope string) (bool, error) {
	grants, err := c.svc.RolesOf(ctx, memberID)
	if err != nil {
		return false, err
	}
	if scope == "" {
		scope = identity.ScopeAll
	}
	for _, g := range grants {
		if !scopeSatisfies(g.Scope, scope) {
			continue
		}
		if roleSatisfies(g.Role, want) {
			return true, nil
		}
	}
	return false, nil
}

func scopeSatisfies(grantScope, wantScope string) bool {
	return grantScope == identity.ScopeAll || grantScope == wantScope
}

// roleSatisfies implements the V6-1 inclusion rules from Master Plan Part 8.3 and R29.
// Note: admin and super_admin do NOT automatically include release_manager, executive, or member.
func roleSatisfies(held, want identity.Role) bool {
	if held == want {
		return true
	}
	switch held {
	case identity.RoleSuperAdmin:
		return want == identity.RoleAdmin
	case identity.RoleDeptLead:
		return want == identity.RoleLead || want == identity.RoleDeveloper || want == identity.RoleBuilder || want == identity.RoleMember
	case identity.RoleLead:
		return want == identity.RoleDeveloper || want == identity.RoleBuilder || want == identity.RoleMember
	case identity.RoleDeveloper:
		return want == identity.RoleBuilder || want == identity.RoleMember
	case identity.RoleBuilder:
		return want == identity.RoleMember
	default:
		return false
	}
}
