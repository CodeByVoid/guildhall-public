package identity

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// DefaultRoleExpirySweepInterval is the periodic interval for revoking expired role_grant rows
// (WP-180 step 8: 10-minute interval, also runnable on demand via SweepExpiredRoles).
const DefaultRoleExpirySweepInterval = 10 * time.Minute

// Role is one of the nine additive roles in the V6-1 hierarchy (R3, R29, Master Plan Part 8.3).
// "owner" is NOT a role; it is a designation in table hub_owner on one super_admin account.
type Role string

const (
	RoleMember         Role = "member"
	RoleBuilder        Role = "builder"
	RoleDeveloper      Role = "developer"
	RoleLead           Role = "lead"
	RoleDeptLead       Role = "dept_lead"
	RoleExecutive      Role = "executive"
	RoleReleaseManager Role = "release_manager"
	RoleAdmin          Role = "admin"
	RoleSuperAdmin     Role = "super_admin"
)

// ScopeAll is the hub-wide scope used by member, executive, release_manager, admin and super_admin.
const ScopeAll = "all"

// ValidRole reports whether r is one of the nine V6-1 roles.
func ValidRole(r Role) bool {
	switch r {
	case RoleMember, RoleBuilder, RoleDeveloper, RoleLead, RoleDeptLead,
		RoleExecutive, RoleReleaseManager, RoleAdmin, RoleSuperAdmin:
		return true
	default:
		return false
	}
}

// RoleDefinition describes a role in the V6-1 hierarchy (Master Plan Part 8.3, members.proto).
type RoleDefinition struct {
	Role        Role
	ScopeKinds  []string
	Includes    []Role
	Permissions []string
}

// AllRoleDefinitions returns the static V6-1 role table from Master Plan Part 8.3 and C7.
func AllRoleDefinitions() []RoleDefinition {
	return []RoleDefinition{
		{
			Role:        RoleMember,
			ScopeKinds:  []string{"all"},
			Permissions: []string{"thread.ask_shared", "thread.private", "self.settings"},
		},
		{
			Role:        RoleBuilder,
			ScopeKinds:  []string{"project"},
			Includes:    []Role{RoleMember},
			Permissions: []string{"automation.manage"},
		},
		{
			Role:        RoleDeveloper,
			ScopeKinds:  []string{"project"},
			Includes:    []Role{RoleBuilder},
			Permissions: []string{"turn.build_mode", "terminal.takeover", "build.request"},
		},
		{
			Role:        RoleLead,
			ScopeKinds:  []string{"project"},
			Includes:    []Role{RoleDeveloper},
			Permissions: []string{"project.members", "project.approve", "usage.project", "budget.project", "dashboard.team", "heavy.run_now", "role.grant_project"},
		},
		{
			Role:        RoleDeptLead,
			ScopeKinds:  []string{"department"},
			Includes:    []Role{RoleLead},
			Permissions: []string{"automation.approve_l0_l2"},
		},
		{
			Role:        RoleExecutive,
			ScopeKinds:  []string{"all"},
			Permissions: []string{"thread.ask_shared", "usage.project", "dashboard.team", "redline.approve"},
		},
		{
			Role:        RoleReleaseManager,
			ScopeKinds:  []string{"all"},
			Permissions: []string{"release.sign_off", "signing.maintenance", "devinfo.screen", "devinfo.accounts"},
		},
		{
			Role:        RoleAdmin,
			ScopeKinds:  []string{"all"},
			Permissions: []string{"hub.view", "hub.operate", "alert.manage", "onduty.manage", "people.manage", "handover.resolve", "role.grant_lead", "policy.settings", "providers.manage", "node.manage", "storage.targets", "privacy.publish", "diagnostics.all", "audit.read"},
		},
		{
			Role:        RoleSuperAdmin,
			ScopeKinds:  []string{"all"},
			Includes:    []Role{RoleAdmin},
			Permissions: []string{"people.manage_admins", "handover.waive", "role.grant_admin", "role.grant_super_admin", "policy.rules", "node.trusted_signing", "devinfo.recipients", "storage.credentials", "hub.identity", "killswitch.release_all"},
		},
	}
}

// RoleGrant is one row in role_grant (R3, R29).
type RoleGrant struct {
	MemberID  string
	Role      Role
	Scope     string
	GrantedBy string
	GrantedAt int64
	ExpiresAt *int64
	Reason    string
	GrantID   string
}

// FormatGrantID produces the stable grant_id required by members.proto (`member_id|role|scope`).
func FormatGrantID(memberID string, role Role, scope string) string {
	return memberID + "|" + string(role) + "|" + scope
}

// ValidateRoleScope checks that role is valid and scope matches its allowed scope kind (R29, C7).
func ValidateRoleScope(role Role, scope string, allowSoloAllLead bool) error {
	if !ValidRole(role) {
		return newError(ErrInvalidArgument, fmt.Sprintf("unknown role %q", role), nil)
	}
	scope = strings.TrimSpace(scope)
	switch role {
	case RoleMember, RoleExecutive, RoleReleaseManager, RoleAdmin, RoleSuperAdmin:
		if scope != ScopeAll {
			return newError(ErrInvalidArgument, fmt.Sprintf("role %q requires scope %q, got %q", role, ScopeAll, scope), nil)
		}
	case RoleBuilder, RoleDeveloper:
		if !hasPrefixedID(scope, "project:") {
			return newError(ErrInvalidArgument, fmt.Sprintf("role %q requires scope project:<id>, got %q", role, scope), nil)
		}
	case RoleLead:
		if allowSoloAllLead && scope == ScopeAll {
			return nil
		}
		if !hasPrefixedID(scope, "project:") {
			return newError(ErrInvalidArgument, fmt.Sprintf("role %q requires scope project:<id>, got %q", role, scope), nil)
		}
	case RoleDeptLead:
		if !hasPrefixedID(scope, "department:") {
			return newError(ErrInvalidArgument, fmt.Sprintf("role %q requires scope department:<id>, got %q", role, scope), nil)
		}
	}
	return nil
}

func hasPrefixedID(scope, prefix string) bool {
	if !strings.HasPrefix(scope, prefix) {
		return false
	}
	rest := strings.TrimSpace(strings.TrimPrefix(scope, prefix))
	return rest != "" && !strings.ContainsAny(rest, " \t\r\n")
}

// ListRolesFilter filters ListRoles results.
type ListRolesFilter struct {
	MemberID       string
	Role           Role
	IncludeExpired bool
}

// GrantRoleInput specifies an AdminService.GrantRole mutation.
type GrantRoleInput struct {
	ActorID       string
	MemberID      string
	Role          Role
	Scope         string
	ExpiresAt     *int64
	Reason        string
	ClientKind    ClientKind
	SoloConfirmed bool
}

// GrantRoleResult holds either the immediately granted RoleGrant or a pending two-person action
// (when granting super_admin, R30 / members.proto).
type GrantRoleResult struct {
	Grant     *RoleGrant
	TwoPerson *TwoPersonPending
}

// RevokeRoleInput specifies an AdminService.RevokeRole mutation.
type RevokeRoleInput struct {
	ActorID       string
	MemberID      string
	Role          Role
	Scope         string
	Reason        string
	ClientKind    ClientKind
	SoloConfirmed bool
}

// RevokeRoleResult holds an optional pending two-person action (when revoking super_admin or the
// last release_manager, R30 / members.proto) and optional handover ID.
type RevokeRoleResult struct {
	TwoPerson  *TwoPersonPending
	HandoverID string
}

// SetTwoPerson attaches the TwoPersonCoordinator used to initiate two-person requests for
// super_admin grants/revokes and revoking the last release_manager (R30, WP-180).
func (s *Service) SetTwoPerson(tp TwoPersonCoordinator) {
	s.mu.Lock()
	s.twoPerson = tp
	s.mu.Unlock()
}

func (s *Service) getTwoPerson() TwoPersonCoordinator {
	s.mu.RLock()
	tp := s.twoPerson
	s.mu.RUnlock()
	return tp
}

// ListRoles returns the V6-1 role definitions and matching role_grant rows.
func (s *Service) ListRoles(ctx context.Context, filter ListRolesFilter) ([]RoleDefinition, []RoleGrant, error) {
	if filter.Role != "" && !ValidRole(filter.Role) {
		return nil, nil, newError(ErrInvalidArgument, fmt.Sprintf("unknown role %q", filter.Role), nil)
	}
	var grants []RoleGrant
	nowMs := s.now().UnixMilli()
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var err error
		grants, err = queryRoleGrants(ctx, r, filter, nowMs)
		return err
	})
	if err != nil {
		return nil, nil, fmt.Errorf("identity: list roles: %w", err)
	}
	return AllRoleDefinitions(), grants, nil
}

// RolesOf returns all active (unexpired) grants of memberID.
func (s *Service) RolesOf(ctx context.Context, memberID string) ([]RoleGrant, error) {
	if memberID == "" {
		return nil, newError(ErrInvalidArgument, "member_id is required", nil)
	}
	var grants []RoleGrant
	nowMs := s.now().UnixMilli()
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var err error
		grants, err = queryRoleGrants(ctx, r, ListRolesFilter{MemberID: memberID}, nowMs)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("identity: roles of %s: %w", memberID, err)
	}
	return grants, nil
}

// IsOwner reports whether memberID is the current hub_owner (R29).
func (s *Service) IsOwner(ctx context.Context, memberID string) (bool, error) {
	if memberID == "" {
		return false, nil
	}
	var ownerID string
	err := s.store.Read(ctx, func(r *store.Reader) error {
		err := r.QueryRowContext(ctx, `SELECT member_id FROM hub_owner WHERE id = 1`).Scan(&ownerID)
		if err == sql.ErrNoRows {
			return nil
		}
		return err
	})
	if err != nil {
		return false, fmt.Errorf("identity: check hub_owner: %w", err)
	}
	return ownerID != "" && ownerID == memberID, nil
}

// OwnerID returns the member_id currently designated as hub_owner, or empty string if uninitialized.
func (s *Service) OwnerID(ctx context.Context) (string, error) {
	var ownerID string
	err := s.store.Read(ctx, func(r *store.Reader) error {
		err := r.QueryRowContext(ctx, `SELECT member_id FROM hub_owner WHERE id = 1`).Scan(&ownerID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	})
	if err != nil {
		return "", fmt.Errorf("identity: read hub_owner: %w", err)
	}
	return ownerID, nil
}

// CheckGrantAuthority checks whether actorID holds V6-1 authority to grant targetRole at scope
// (Master Plan 8.3 & C7, R29). Used by internal/members when validating default roles during
// ProvisionMember so provisioning obeys the exact same grant hierarchy as GrantRole.
func (s *Service) CheckGrantAuthority(ctx context.Context, actorID string, targetRole Role, scope string) error {
	scope = strings.TrimSpace(scope)
	if err := ValidateRoleScope(targetRole, scope, false); err != nil {
		return err
	}
	nowMs := s.now().UTC().UnixMilli()
	deptProjects, err := s.resolveActorDeptProjectsForRole(ctx, actorID, targetRole, nowMs)
	if err != nil {
		return err
	}
	return s.store.Read(ctx, func(r *store.Reader) error {
		actorStatus, err := getMemberStatusTx(ctx, r, actorID)
		if err != nil {
			return err
		}
		if actorStatus != "active" {
			return newError(ErrMemberDeactivated, "caller account is not active", nil)
		}
		actorGrants, err := queryRoleGrants(ctx, r, ListRolesFilter{MemberID: actorID}, nowMs)
		if err != nil {
			return err
		}
		return checkGrantAuthority(actorGrants, deptProjects, targetRole, scope)
	})
}

// DepartmentProjects returns the project IDs associated with departmentID via the configured
// DepartmentProjectsResolver port or SQLite fallback (ADR 0125).
func (s *Service) DepartmentProjects(ctx context.Context, departmentID string) ([]string, error) {
	departmentID = strings.TrimSpace(departmentID)
	if departmentID == "" {
		return nil, nil
	}
	if s.deps.DepartmentProjects != nil {
		return s.deps.DepartmentProjects.ProjectsInDepartment(ctx, departmentID)
	}
	var out []string
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var qerr error
		out, qerr = queryDepartmentProjectsSQL(ctx, r, departmentID)
		return qerr
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// GrantRole grants role at scope to target member after checking R29/Master Plan 8.3 grant rules.
// For super_admin grants (which require two-person confirmation, R30), callers that inspect the
// pending TwoPersonPending should call GrantRoleWithResult.
func (s *Service) GrantRole(ctx context.Context, in GrantRoleInput) (RoleGrant, error) {
	res, err := s.GrantRoleWithResult(ctx, in)
	if err != nil {
		return RoleGrant{}, err
	}
	if res.Grant != nil {
		return *res.Grant, nil
	}
	return RoleGrant{
		MemberID:  in.MemberID,
		Role:      in.Role,
		Scope:     strings.TrimSpace(in.Scope),
		GrantedBy: in.ActorID,
		Reason:    strings.TrimSpace(in.Reason),
		ExpiresAt: in.ExpiresAt,
		GrantID:   FormatGrantID(in.MemberID, in.Role, strings.TrimSpace(in.Scope)),
	}, nil
}

// GrantRoleWithResult enforces every V6-1 grant rule (R29, R30, Master Plan 8.3–8.7, WP-180):
//   - builder & developer: project lead (for that exact project), dept_lead of its department, admin, or super_admin.
//   - lead & dept_lead: admin or super_admin.
//   - release_manager: admin or super_admin, with a Feishu notice sent to the hub owner.
//   - admin & executive: super_admin only.
//   - super_admin: super_admin initiating a two-person action confirmed by a second super_admin or the owner (or 10-min solo delay).
//   - Nobody grants their own roles (except solo active hub setup). Refusals are audited.
func (s *Service) GrantRoleWithResult(ctx context.Context, in GrantRoleInput) (GrantRoleResult, error) {
	in.Scope = strings.TrimSpace(in.Scope)
	in.Reason = strings.TrimSpace(in.Reason)
	if in.ActorID == "" || in.MemberID == "" {
		return GrantRoleResult{}, newError(ErrInvalidArgument, "actor_id and member_id are required", nil)
	}
	if in.Reason == "" {
		return GrantRoleResult{}, newError(ErrInvalidArgument, "reason is required when granting a role", nil)
	}
	if isMobileOrH5Client(in.ClientKind) {
		err := newError(ErrDesktopRequired, "granting roles requires a desktop client", nil)
		s.auditRoleRefusal(ctx, "role.grant_refused", in.ActorID, in.MemberID, in.Role, in.Scope, err)
		return GrantRoleResult{}, err
	}
	nowMs := s.now().UnixMilli()
	if in.ExpiresAt != nil && *in.ExpiresAt <= nowMs {
		return GrantRoleResult{}, newError(ErrInvalidArgument, "expires_at must be in the future", nil)
	}

	// Pre-resolve dept_lead department projects outside any write transaction to avoid nested store calls.
	deptProjects, err := s.resolveActorDeptProjectsForRole(ctx, in.ActorID, in.Role, nowMs)
	if err != nil {
		return GrantRoleResult{}, err
	}

	// super_admin grants ALWAYS go through the two-person workflow (R30, WP-180 step 2 & 4).
	if in.Role == RoleSuperAdmin {
		if err := s.validateGrantRequestRead(ctx, in, deptProjects, nowMs); err != nil {
			s.auditRoleRefusal(ctx, "role.grant_refused", in.ActorID, in.MemberID, in.Role, in.Scope, err)
			return GrantRoleResult{}, err
		}
		tp := s.getTwoPerson()
		if tp == nil {
			return GrantRoleResult{}, newError(ErrInvalidArgument, "two-person coordinator is not configured for super_admin grant", nil)
		}
		payload := map[string]any{
			"member_id": in.MemberID,
			"role":      string(in.Role),
			"scope":     in.Scope,
			"reason":    in.Reason,
		}
		if in.ExpiresAt != nil {
			payload["expires_at"] = *in.ExpiresAt
		}
		pending, err := tp.RequestFromIdentity(ctx, TwoPersonRequestInput{
			Action:        "grant_super_admin",
			Target:        in.MemberID,
			Summary:       fmt.Sprintf("Grant super_admin to %s", in.MemberID),
			Payload:       payload,
			InitiatorID:   in.ActorID,
			Reason:        in.Reason,
			ClientKind:    in.ClientKind,
			SoloConfirmed: in.SoloConfirmed,
		})
		if err != nil {
			return GrantRoleResult{}, err
		}
		return GrantRoleResult{TwoPerson: &pending}, nil
	}

	var (
		grant       RoleGrant
		afterCommit func(context.Context)
	)
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if err := validateGrantTx(ctx, w, in, deptProjects, nowMs); err != nil {
			return err
		}
		var aerr error
		grant, afterCommit, aerr = s.ApplyRoleGrantTx(ctx, w, in)
		return aerr
	})
	if err != nil {
		s.auditRoleRefusal(ctx, "role.grant_refused", in.ActorID, in.MemberID, in.Role, in.Scope, err)
		return GrantRoleResult{}, err
	}

	if afterCommit != nil {
		afterCommit(ctx)
	}
	return GrantRoleResult{Grant: &grant}, nil
}

// ApplyRoleGrantTx upserts a role_grant row and appends the hub role.granted event inside an
// existing SQLite writer transaction. Callers MUST invoke the returned afterCommit callback
// after the transaction commits so roles_version, audit, Reauthorizer, and Notifier stay in sync.
// Used both by GrantRoleWithResult and by internal/twoperson executors for confirmed super_admin grants.
func (s *Service) ApplyRoleGrantTx(ctx context.Context, w *store.Writer, in GrantRoleInput) (RoleGrant, func(context.Context), error) {
	nowMs := s.now().UnixMilli()
	in.Scope = strings.TrimSpace(in.Scope)
	in.Reason = strings.TrimSpace(in.Reason)

	var ownerID string
	if err := w.QueryRowContext(ctx, `SELECT member_id FROM hub_owner WHERE id = 1`).Scan(&ownerID); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return RoleGrant{}, nil, fmt.Errorf("read hub_owner: %w", err)
	}
	if in.Role == RoleSuperAdmin && in.ExpiresAt != nil && ownerID != "" && ownerID == in.MemberID {
		return RoleGrant{}, nil, newError(ErrOwnerProtected, "cannot set an expiry on the hub owner's super_admin grant", nil)
	}

	var expVal any
	if in.ExpiresAt != nil {
		expVal = *in.ExpiresAt
	}
	_, err := w.ExecContext(ctx, `
		INSERT INTO role_grant (member_id, role, scope, granted_by, at, expires_at, reason)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(member_id, role, scope) DO UPDATE SET
			granted_by = excluded.granted_by,
			at = excluded.at,
			expires_at = excluded.expires_at,
			reason = excluded.reason`,
		in.MemberID, string(in.Role), in.Scope, in.ActorID, nowMs, expVal, in.Reason)
	if err != nil {
		return RoleGrant{}, nil, fmt.Errorf("upsert role_grant: %w", err)
	}

	grant := RoleGrant{
		MemberID:  in.MemberID,
		Role:      in.Role,
		Scope:     in.Scope,
		GrantedBy: in.ActorID,
		GrantedAt: nowMs,
		ExpiresAt: in.ExpiresAt,
		Reason:    in.Reason,
		GrantID:   FormatGrantID(in.MemberID, in.Role, in.Scope),
	}
	payload, err := json.Marshal(map[string]any{
		"member_id":  grant.MemberID,
		"role":       string(grant.Role),
		"scope":      grant.Scope,
		"granted_by": grant.GrantedBy,
		"granted_at": grant.GrantedAt,
		"expires_at": grant.ExpiresAt,
		"reason":     grant.Reason,
	})
	if err != nil {
		return RoleGrant{}, nil, fmt.Errorf("marshal role.granted event: %w", err)
	}
	if _, err := w.AppendEvent(ctx, "hub", "role.granted", payload); err != nil {
		return RoleGrant{}, nil, fmt.Errorf("append role.granted event: %w", err)
	}

	after := func(cbCtx context.Context) {
		newVer := s.bumpRolesVersion(grant.MemberID)
		detail := map[string]any{
			"role":   string(grant.Role),
			"scope":  grant.Scope,
			"reason": grant.Reason,
		}
		if grant.ExpiresAt != nil {
			detail["expires_at"] = *grant.ExpiresAt
		}
		if grant.Role == RoleReleaseManager {
			detail["notify_owner"] = true // R29: release_manager grants notify the owner
		}
		if err := s.deps.Audit.Record(cbCtx, AuditEvent{
			Action: "role.granted",
			Actor:  grant.GrantedBy,
			Target: grant.MemberID,
			Detail: detail,
		}); err != nil {
			s.deps.Logger.Warn("identity: audit role.granted failed", "member_id", grant.MemberID, "err", err)
		}
		_ = s.deps.Publisher.Publish(cbCtx, "hub", "role.granted", grant)
		_ = s.deps.Reauthorizer.ReauthorizeMember(cbCtx, grant.MemberID, newVer)

		// Notify the holder of their new role (Master Plan 8.4).
		_ = s.deps.Notifier.NotifyRoleChanged(cbCtx, RoleNotice{
			Event:       "role.granted",
			RecipientID: grant.MemberID,
			MemberID:    grant.MemberID,
			Role:        grant.Role,
			Scope:       grant.Scope,
			ActorID:     grant.GrantedBy,
			Reason:      grant.Reason,
			ExpiresAt:   grant.ExpiresAt,
		})
		// R29 / WP-180 step 2: granting release_manager ALWAYS sends a Feishu notice to the owner.
		if grant.Role == RoleReleaseManager && ownerID != "" {
			_ = s.deps.Notifier.NotifyRoleChanged(cbCtx, RoleNotice{
				Event:       "role.granted",
				RecipientID: ownerID,
				MemberID:    grant.MemberID,
				Role:        grant.Role,
				Scope:       grant.Scope,
				ActorID:     grant.GrantedBy,
				Reason:      grant.Reason,
				ExpiresAt:   grant.ExpiresAt,
			})
		}
	}
	return grant, after, nil
}

// RevokeRole revokes role at scope from target member, enforcing owner_protected, last_super_admin,
// self-revoke refusal, and two-person routing for super_admin / last release_manager.
// Callers that inspect the pending TwoPersonPending should call RevokeRoleWithResult.
func (s *Service) RevokeRole(ctx context.Context, in RevokeRoleInput) error {
	_, err := s.RevokeRoleWithResult(ctx, in)
	return err
}

// RevokeRoleWithResult enforces V6-1 revoke rules (R29, R30, WP-180):
//   - Owner's super_admin grant can NEVER be revoked (failed_precondition/owner_protected).
//   - Last active super_admin can NEVER be revoked (failed_precondition/last_super_admin).
//   - Nobody revokes their own roles (permission_denied/self_grant).
//   - Authority follows the same grant table (including dept_lead for builder/developer).
//   - Revoking super_admin or the last release_manager creates a two-person request (R30).
//   - Revoking release_manager sends a Feishu notice to the hub owner.
func (s *Service) RevokeRoleWithResult(ctx context.Context, in RevokeRoleInput) (RevokeRoleResult, error) {
	in.Scope = strings.TrimSpace(in.Scope)
	in.Reason = strings.TrimSpace(in.Reason)
	if in.ActorID == "" || in.MemberID == "" {
		return RevokeRoleResult{}, newError(ErrInvalidArgument, "actor_id and member_id are required", nil)
	}
	if isMobileOrH5Client(in.ClientKind) {
		err := newError(ErrDesktopRequired, "revoking roles requires a desktop client", nil)
		s.auditRoleRefusal(ctx, "role.revoke_refused", in.ActorID, in.MemberID, in.Role, in.Scope, err)
		return RevokeRoleResult{}, err
	}
	if err := ValidateRoleScope(in.Role, in.Scope, true); err != nil {
		return RevokeRoleResult{}, err
	}
	nowMs := s.now().UnixMilli()

	deptProjects, err := s.resolveActorDeptProjectsForRole(ctx, in.ActorID, in.Role, nowMs)
	if err != nil {
		return RevokeRoleResult{}, err
	}

	// Check if this revoke must route through two-person (super_admin or last release_manager).
	if in.Role == RoleSuperAdmin || in.Role == RoleReleaseManager {
		isLastRM, err := s.validateTwoPersonRevokeRead(ctx, in, deptProjects, nowMs)
		if err != nil {
			s.auditRoleRefusal(ctx, "role.revoke_refused", in.ActorID, in.MemberID, in.Role, in.Scope, err)
			return RevokeRoleResult{}, err
		}
		if in.Role == RoleSuperAdmin || isLastRM {
			tp := s.getTwoPerson()
			if tp == nil {
				return RevokeRoleResult{}, newError(ErrInvalidArgument, "two-person coordinator is not configured for this revocation", nil)
			}
			action := "revoke_super_admin"
			summary := fmt.Sprintf("Revoke super_admin from %s", in.MemberID)
			if isLastRM {
				action = "revoke_last_release_manager"
				summary = fmt.Sprintf("Revoke last release_manager from %s", in.MemberID)
			}
			pending, err := tp.RequestFromIdentity(ctx, TwoPersonRequestInput{
				Action:  action,
				Target:  in.MemberID,
				Summary: summary,
				Payload: map[string]any{
					"member_id": in.MemberID,
					"role":      string(in.Role),
					"scope":     in.Scope,
					"reason":    in.Reason,
				},
				InitiatorID:   in.ActorID,
				Reason:        in.Reason,
				ClientKind:    in.ClientKind,
				SoloConfirmed: in.SoloConfirmed,
			})
			if err != nil {
				return RevokeRoleResult{}, err
			}
			return RevokeRoleResult{TwoPerson: &pending}, nil
		}
	}

	var afterCommit func(context.Context)
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if err := validateImmediateRevokeTx(ctx, w, in, deptProjects, nowMs); err != nil {
			return err
		}
		var aerr error
		afterCommit, aerr = s.ApplyRoleRevokeTx(ctx, w, in)
		return aerr
	})
	if err != nil {
		s.auditRoleRefusal(ctx, "role.revoke_refused", in.ActorID, in.MemberID, in.Role, in.Scope, err)
		return RevokeRoleResult{}, err
	}

	if afterCommit != nil {
		afterCommit(ctx)
	}
	return RevokeRoleResult{}, nil
}

// ApplyRoleRevokeTx deletes a role_grant row inside an existing SQLite writer transaction while
// re-enforcing owner_protected and last_super_admin, and appends the hub role.revoked event.
// Callers MUST invoke the returned afterCommit callback after commit succeeds.
func (s *Service) ApplyRoleRevokeTx(ctx context.Context, w *store.Writer, in RevokeRoleInput) (func(context.Context), error) {
	nowMs := s.now().UnixMilli()
	in.Scope = strings.TrimSpace(in.Scope)
	in.Reason = strings.TrimSpace(in.Reason)

	var ownerID string
	if err := w.QueryRowContext(ctx, `SELECT member_id FROM hub_owner WHERE id = 1`).Scan(&ownerID); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("read hub_owner: %w", err)
	}
	if in.Role == RoleSuperAdmin {
		if ownerID != "" && ownerID == in.MemberID {
			return nil, newError(ErrOwnerProtected, "the hub owner's super_admin grant cannot be revoked before transferring ownership", nil)
		}
		remaining, err := countRemainingSuperAdmins(ctx, w, in.MemberID, nowMs)
		if err != nil {
			return nil, err
		}
		if remaining == 0 {
			return nil, newError(ErrLastSuperAdmin, "cannot revoke the last active super_admin", nil)
		}
	}

	res, err := w.ExecContext(ctx, `DELETE FROM role_grant WHERE member_id = ? AND role = ? AND scope = ?`,
		in.MemberID, string(in.Role), in.Scope)
	if err != nil {
		return nil, fmt.Errorf("delete role_grant: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("role_grant rows affected: %w", err)
	}
	if n == 0 {
		return nil, newError(ErrNotFound, fmt.Sprintf("role grant %s/%s not found for member %s", in.Role, in.Scope, in.MemberID), nil)
	}

	payload, err := json.Marshal(map[string]any{
		"member_id":  in.MemberID,
		"role":       string(in.Role),
		"scope":      in.Scope,
		"revoked_by": in.ActorID,
		"revoked_at": nowMs,
		"reason":     in.Reason,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal role.revoked event: %w", err)
	}
	if _, err := w.AppendEvent(ctx, "hub", "role.revoked", payload); err != nil {
		return nil, fmt.Errorf("append role.revoked event: %w", err)
	}

	after := func(cbCtx context.Context) {
		newVer := s.bumpRolesVersion(in.MemberID)
		detail := map[string]any{
			"role":   string(in.Role),
			"scope":  in.Scope,
			"reason": in.Reason,
		}
		if in.Role == RoleReleaseManager {
			detail["notify_owner"] = true
		}
		if err := s.deps.Audit.Record(cbCtx, AuditEvent{
			Action: "role.revoked",
			Actor:  in.ActorID,
			Target: in.MemberID,
			Detail: detail,
		}); err != nil {
			s.deps.Logger.Warn("identity: audit role.revoked failed", "member_id", in.MemberID, "err", err)
		}
		_ = s.deps.Publisher.Publish(cbCtx, "hub", "role.revoked", map[string]any{
			"member_id": in.MemberID, "role": string(in.Role), "scope": in.Scope, "reason": in.Reason,
		})
		_ = s.deps.Reauthorizer.ReauthorizeMember(cbCtx, in.MemberID, newVer)

		_ = s.deps.Notifier.NotifyRoleChanged(cbCtx, RoleNotice{
			Event:       "role.revoked",
			RecipientID: in.MemberID,
			MemberID:    in.MemberID,
			Role:        in.Role,
			Scope:       in.Scope,
			ActorID:     in.ActorID,
			Reason:      in.Reason,
		})
		if in.Role == RoleReleaseManager && ownerID != "" {
			_ = s.deps.Notifier.NotifyRoleChanged(cbCtx, RoleNotice{
				Event:       "role.revoked",
				RecipientID: ownerID,
				MemberID:    in.MemberID,
				Role:        in.Role,
				Scope:       in.Scope,
				ActorID:     in.ActorID,
				Reason:      in.Reason,
			})
		}
	}
	return after, nil
}

// SweepExpiredRoles revokes every role_grant whose expires_at is at or before the current clock,
// emits role.revoked{reason: "expired"} on topic "hub", bumps roles_version for affected members,
// reauthorizes their live sessions, and writes audit records (WP-180 step 8, Acceptance (f)).
func (s *Service) SweepExpiredRoles(ctx context.Context) ([]RoleGrant, error) {
	nowMs := s.now().UTC().UnixMilli()
	var expired []RoleGrant

	err := s.store.Tx(ctx, func(w *store.Writer) error {
		var ownerID string
		if err := w.QueryRowContext(ctx, `SELECT member_id FROM hub_owner WHERE id = 1`).Scan(&ownerID); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read hub_owner: %w", err)
		}

		rows, err := w.QueryContext(ctx, `
			SELECT member_id, role, scope, COALESCE(granted_by, ''), COALESCE(at, 0), expires_at, COALESCE(reason, '')
			FROM role_grant
			WHERE expires_at IS NOT NULL AND expires_at <= ?
			ORDER BY member_id, role, scope`, nowMs)
		if err != nil {
			return fmt.Errorf("query expired role_grant: %w", err)
		}
		var candidates []RoleGrant
		for rows.Next() {
			var (
				g     RoleGrant
				roleS string
				exp   int64
			)
			if err := rows.Scan(&g.MemberID, &roleS, &g.Scope, &g.GrantedBy, &g.GrantedAt, &exp, &g.Reason); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan expired role_grant: %w", err)
			}
			g.Role = Role(roleS)
			expCopy := exp
			g.ExpiresAt = &expCopy
			g.GrantID = FormatGrantID(g.MemberID, g.Role, g.Scope)
			// Defensive invariant (R29): never sweep the hub owner's super_admin grant.
			if g.Role == RoleSuperAdmin && ownerID != "" && g.MemberID == ownerID {
				continue
			}
			candidates = append(candidates, g)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}

		for _, g := range candidates {
			res, err := w.ExecContext(ctx,
				`DELETE FROM role_grant WHERE member_id = ? AND role = ? AND scope = ? AND expires_at IS NOT NULL AND expires_at <= ?`,
				g.MemberID, string(g.Role), g.Scope, nowMs)
			if err != nil {
				return fmt.Errorf("delete expired role_grant %s: %w", g.GrantID, err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if n == 0 {
				continue
			}
			payload, err := json.Marshal(map[string]any{
				"member_id":  g.MemberID,
				"role":       string(g.Role),
				"scope":      g.Scope,
				"revoked_by": "system",
				"revoked_at": nowMs,
				"expires_at": g.ExpiresAt,
				"reason":     "expired",
			})
			if err != nil {
				return fmt.Errorf("marshal expired role.revoked event: %w", err)
			}
			if _, err := w.AppendEvent(ctx, "hub", "role.revoked", payload); err != nil {
				return fmt.Errorf("append expired role.revoked event: %w", err)
			}
			expired = append(expired, g)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("identity: sweep expired roles: %w", err)
	}

	bumped := make(map[string]int64, len(expired))
	for _, g := range expired {
		if _, seen := bumped[g.MemberID]; !seen {
			bumped[g.MemberID] = s.bumpRolesVersion(g.MemberID)
		}
		detail := map[string]any{
			"role":   string(g.Role),
			"scope":  g.Scope,
			"reason": "expired",
		}
		if g.ExpiresAt != nil {
			detail["expires_at"] = *g.ExpiresAt
		}
		if err := s.deps.Audit.Record(ctx, AuditEvent{
			Action: "role.revoked",
			Actor:  "system",
			Target: g.MemberID,
			Detail: detail,
		}); err != nil {
			s.deps.Logger.Warn("identity: audit expired role.revoked failed", "grant_id", g.GrantID, "err", err)
		}
		_ = s.deps.Publisher.Publish(ctx, "hub", "role.revoked", map[string]any{
			"member_id":  g.MemberID,
			"role":       string(g.Role),
			"scope":      g.Scope,
			"revoked_by": "system",
			"reason":     "expired",
		})
		_ = s.deps.Notifier.NotifyRoleChanged(ctx, RoleNotice{
			Event:       "role.expired",
			RecipientID: g.MemberID,
			MemberID:    g.MemberID,
			Role:        g.Role,
			Scope:       g.Scope,
			ActorID:     "system",
			Reason:      "expired",
			ExpiresAt:   g.ExpiresAt,
		})
	}
	for mid, ver := range bumped {
		_ = s.deps.Reauthorizer.ReauthorizeMember(ctx, mid, ver)
	}
	return expired, nil
}

// RunRoleExpirySweeper runs SweepExpiredRoles on interval (default 10 minutes, WP-180 step 8)
// until ctx is cancelled.
func (s *Service) RunRoleExpirySweeper(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = DefaultRoleExpirySweepInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := s.SweepExpiredRoles(ctx); err != nil {
				s.deps.Logger.Warn("identity: periodic role expiry sweep failed", "err", err)
			}
		}
	}
}

func (s *Service) validateGrantRequestRead(ctx context.Context, in GrantRoleInput, deptProjects map[string][]string, nowMs int64) error {
	return s.store.Read(ctx, func(r *store.Reader) error {
		return validateGrantTx(ctx, r, in, deptProjects, nowMs)
	})
}

func validateGrantTx(ctx context.Context, q sqlQuerier, in GrantRoleInput, deptProjects map[string][]string, nowMs int64) error {
	soloMode, err := isSoloActiveHub(ctx, q)
	if err != nil {
		return err
	}
	if err := ValidateRoleScope(in.Role, in.Scope, soloMode); err != nil {
		return err
	}
	actorStatus, err := getMemberStatusTx(ctx, q, in.ActorID)
	if err != nil {
		return err
	}
	if actorStatus != "active" {
		return newError(ErrMemberDeactivated, "caller account is not active", nil)
	}
	targetStatus, err := getMemberStatusTx(ctx, q, in.MemberID)
	if err != nil {
		return err
	}
	if targetStatus == "deactivated" {
		return newError(ErrMemberDeactivated, "cannot grant a role to a deactivated member", nil)
	}
	if in.ActorID == in.MemberID && !soloMode {
		return newError(ErrSelfGrant, "a member cannot grant a role to themselves", nil)
	}
	actorGrants, err := queryRoleGrants(ctx, q, ListRolesFilter{MemberID: in.ActorID}, nowMs)
	if err != nil {
		return err
	}
	if err := checkGrantAuthority(actorGrants, deptProjects, in.Role, in.Scope); err != nil {
		return err
	}
	if in.Role == RoleSuperAdmin && in.ExpiresAt != nil {
		var ownerID string
		if err := q.QueryRowContext(ctx, `SELECT member_id FROM hub_owner WHERE id = 1`).Scan(&ownerID); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read hub_owner: %w", err)
		}
		if ownerID != "" && ownerID == in.MemberID {
			return newError(ErrOwnerProtected, "cannot set an expiry on the hub owner's super_admin grant", nil)
		}
	}
	return nil
}

func (s *Service) validateTwoPersonRevokeRead(ctx context.Context, in RevokeRoleInput, deptProjects map[string][]string, nowMs int64) (isLastRM bool, err error) {
	err = s.store.Read(ctx, func(r *store.Reader) error {
		actorStatus, err := getMemberStatusTx(ctx, r, in.ActorID)
		if err != nil {
			return err
		}
		if actorStatus != "active" {
			return newError(ErrMemberDeactivated, "caller account is not active", nil)
		}
		if _, err := getMemberStatusTx(ctx, r, in.MemberID); err != nil {
			return err
		}
		if in.Role == RoleSuperAdmin {
			var ownerID string
			if err := r.QueryRowContext(ctx, `SELECT member_id FROM hub_owner WHERE id = 1`).Scan(&ownerID); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("read hub_owner: %w", err)
			}
			if ownerID != "" && ownerID == in.MemberID {
				return newError(ErrOwnerProtected, "the hub owner's super_admin grant cannot be revoked before transferring ownership", nil)
			}
			remaining, err := countRemainingSuperAdmins(ctx, r, in.MemberID, nowMs)
			if err != nil {
				return err
			}
			if remaining == 0 {
				return newError(ErrLastSuperAdmin, "cannot revoke the last active super_admin", nil)
			}
		}
		if in.ActorID == in.MemberID {
			return newError(ErrSelfGrant, "a member cannot revoke their own role", nil)
		}
		actorGrants, err := queryRoleGrants(ctx, r, ListRolesFilter{MemberID: in.ActorID}, nowMs)
		if err != nil {
			return err
		}
		if err := checkGrantAuthority(actorGrants, deptProjects, in.Role, in.Scope); err != nil {
			return err
		}
		var exists int
		if err := r.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM role_grant WHERE member_id = ? AND role = ? AND scope = ?`,
			in.MemberID, string(in.Role), in.Scope).Scan(&exists); err != nil {
			return fmt.Errorf("check existing role_grant: %w", err)
		}
		if exists == 0 {
			return newError(ErrNotFound, fmt.Sprintf("role grant %s/%s not found for member %s", in.Role, in.Scope, in.MemberID), nil)
		}
		if in.Role == RoleReleaseManager {
			remRM, err := countRemainingReleaseManagers(ctx, r, in.MemberID, nowMs)
			if err != nil {
				return err
			}
			isLastRM = (remRM == 0)
		}
		return nil
	})
	return isLastRM, err
}

func validateImmediateRevokeTx(ctx context.Context, q sqlQuerier, in RevokeRoleInput, deptProjects map[string][]string, nowMs int64) error {
	actorStatus, err := getMemberStatusTx(ctx, q, in.ActorID)
	if err != nil {
		return err
	}
	if actorStatus != "active" {
		return newError(ErrMemberDeactivated, "caller account is not active", nil)
	}
	if _, err := getMemberStatusTx(ctx, q, in.MemberID); err != nil {
		return err
	}
	if in.ActorID == in.MemberID {
		return newError(ErrSelfGrant, "a member cannot revoke their own role", nil)
	}
	actorGrants, err := queryRoleGrants(ctx, q, ListRolesFilter{MemberID: in.ActorID}, nowMs)
	if err != nil {
		return err
	}
	return checkGrantAuthority(actorGrants, deptProjects, in.Role, in.Scope)
}

func countRemainingSuperAdmins(ctx context.Context, q sqlQuerier, excludeMemberID string, nowMs int64) (int, error) {
	var remaining int
	err := q.QueryRowContext(ctx, `
		SELECT COUNT(DISTINCT rg.member_id)
		FROM role_grant rg
		JOIN member m ON m.id = rg.member_id
		WHERE rg.role = 'super_admin'
		  AND rg.scope = 'all'
		  AND m.status = 'active'
		  AND (rg.expires_at IS NULL OR rg.expires_at > ?)
		  AND rg.member_id <> ?`, nowMs, excludeMemberID).Scan(&remaining)
	if err != nil {
		return 0, fmt.Errorf("count remaining super_admins: %w", err)
	}
	return remaining, nil
}

func countRemainingReleaseManagers(ctx context.Context, q sqlQuerier, excludeMemberID string, nowMs int64) (int, error) {
	var remaining int
	err := q.QueryRowContext(ctx, `
		SELECT COUNT(DISTINCT rg.member_id)
		FROM role_grant rg
		JOIN member m ON m.id = rg.member_id
		WHERE rg.role = 'release_manager'
		  AND rg.scope = 'all'
		  AND m.status = 'active'
		  AND (rg.expires_at IS NULL OR rg.expires_at > ?)
		  AND rg.member_id <> ?`, nowMs, excludeMemberID).Scan(&remaining)
	if err != nil {
		return 0, fmt.Errorf("count remaining release_managers: %w", err)
	}
	return remaining, nil
}

// resolveActorDeptProjectsForRole fetches department -> project_ids for an actor's active dept_lead
// grants when checking project-role (builder/developer) grant/revoke authority.
func (s *Service) resolveActorDeptProjectsForRole(ctx context.Context, actorID string, targetRole Role, nowMs int64) (map[string][]string, error) {
	if targetRole != RoleBuilder && targetRole != RoleDeveloper {
		return nil, nil
	}
	var deptIDs []string
	var out map[string][]string
	err := s.store.Read(ctx, func(r *store.Reader) error {
		grants, err := queryRoleGrants(ctx, r, ListRolesFilter{MemberID: actorID, Role: RoleDeptLead}, nowMs)
		if err != nil {
			return err
		}
		for _, g := range grants {
			if deptID, ok := strings.CutPrefix(g.Scope, "department:"); ok && deptID != "" {
				deptIDs = append(deptIDs, deptID)
			}
		}
		if len(deptIDs) == 0 || s.deps.DepartmentProjects != nil {
			return nil
		}
		out = make(map[string][]string, len(deptIDs))
		for _, d := range deptIDs {
			pids, derr := queryDepartmentProjectsSQL(ctx, r, d)
			if derr != nil {
				return derr
			}
			if len(pids) > 0 {
				out[d] = pids
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if s.deps.DepartmentProjects != nil && len(deptIDs) > 0 {
		out = make(map[string][]string, len(deptIDs))
		for _, d := range deptIDs {
			pids, derr := s.deps.DepartmentProjects.ProjectsInDepartment(ctx, d)
			if derr != nil {
				return nil, fmt.Errorf("identity: resolve department projects for %s: %w", d, derr)
			}
			if len(pids) > 0 {
				out[d] = pids
			}
		}
	}
	return out, nil
}

func queryDepartmentProjectsSQL(ctx context.Context, q sqlQuerier, departmentID string) ([]string, error) {
	var hasCol int
	if err := q.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM pragma_table_info('project') WHERE name = 'department_id'`).Scan(&hasCol); err != nil {
		return nil, fmt.Errorf("inspect project table columns: %w", err)
	}
	var (
		rows *sql.Rows
		err  error
	)
	if hasCol > 0 {
		rows, err = q.QueryContext(ctx,
			`SELECT id FROM project WHERE department_id = ? ORDER BY id`, departmentID)
	} else {
		rows, err = q.QueryContext(ctx, `
			SELECT DISTINCT pm.project_id
			FROM project_member pm
			JOIN member m ON m.id = pm.member_id
			WHERE m.department_id = ?
			ORDER BY pm.project_id`, departmentID)
	}
	if err != nil {
		return nil, fmt.Errorf("query department projects for %s: %w", departmentID, err)
	}
	defer func() { _ = rows.Close() }()

	var out []string
	for rows.Next() {
		var pid string
		if err := rows.Scan(&pid); err != nil {
			return nil, err
		}
		out = append(out, pid)
	}
	return out, rows.Err()
}

// checkGrantAuthority enforces Master Plan 8.3 / C7 / R29 grant and revoke authority.
func checkGrantAuthority(actorGrants []RoleGrant, deptProjects map[string][]string, targetRole Role, scope string) error {
	isSuperAdmin := hasRole(actorGrants, RoleSuperAdmin, ScopeAll)
	isAdmin := isSuperAdmin || hasRole(actorGrants, RoleAdmin, ScopeAll)

	switch targetRole {
	case RoleExecutive, RoleAdmin, RoleSuperAdmin:
		if isSuperAdmin {
			return nil
		}
		return newError(ErrSuperAdminOnly, fmt.Sprintf("granting or revoking %q requires super_admin", targetRole), nil)
	case RoleMember, RoleLead, RoleDeptLead, RoleReleaseManager:
		if isAdmin {
			return nil
		}
		return newError(ErrGrantNotAllowed, fmt.Sprintf("granting or revoking %q requires admin or super_admin", targetRole), nil)
	case RoleBuilder, RoleDeveloper:
		if isAdmin || hasRole(actorGrants, RoleLead, scope) || hasRole(actorGrants, RoleLead, ScopeAll) {
			return nil
		}
		if pid, ok := strings.CutPrefix(scope, "project:"); ok && pid != "" {
			for _, g := range actorGrants {
				if g.Role != RoleDeptLead {
					continue
				}
				if deptID, ok := strings.CutPrefix(g.Scope, "department:"); ok {
					if slices.Contains(deptProjects[deptID], pid) {
						return nil
					}
				}
			}
		}
		return newError(ErrGrantNotAllowed, fmt.Sprintf("granting or revoking %q at %q requires project lead, admin, or super_admin", targetRole, scope), nil)
	default:
		return newError(ErrInvalidArgument, fmt.Sprintf("unknown role %q", targetRole), nil)
	}
}

func (s *Service) auditRoleRefusal(ctx context.Context, action, actorID, targetID string, role Role, scope string, err error) {
	reason := ReasonOf(err)
	if reason == "" {
		return // Only audit domain authorization/precondition refusals, not generic DB errors.
	}
	_ = s.deps.Audit.Record(ctx, AuditEvent{
		Action: action,
		Actor:  actorID,
		Target: targetID,
		Detail: map[string]any{
			"role":   string(role),
			"scope":  scope,
			"reason": reason,
		},
	})
}

func isMobileOrH5Client(kind ClientKind) bool {
	switch kind {
	case ClientKindIOS, ClientKindIPadOS, ClientKindAndroid, ClientKindH5:
		return true
	default:
		return false
	}
}

func hasRole(grants []RoleGrant, role Role, scope string) bool {
	for _, g := range grants {
		if g.Role == role && g.Scope == scope {
			return true
		}
	}
	return false
}

func isAdminLevel(grants []RoleGrant) bool {
	return hasRole(grants, RoleAdmin, ScopeAll) || hasRole(grants, RoleSuperAdmin, ScopeAll)
}

type sqlQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func queryRoleGrants(ctx context.Context, q sqlQuerier, filter ListRolesFilter, nowMs int64) ([]RoleGrant, error) {
	var where []string
	var args []any
	if filter.MemberID != "" {
		where = append(where, "member_id = ?")
		args = append(args, filter.MemberID)
	}
	if filter.Role != "" {
		where = append(where, "role = ?")
		args = append(args, string(filter.Role))
	}
	if !filter.IncludeExpired {
		where = append(where, "(expires_at IS NULL OR expires_at > ?)")
		args = append(args, nowMs)
	}
	query := `SELECT member_id, role, scope, COALESCE(granted_by, ''), COALESCE(at, 0), expires_at, COALESCE(reason, '') FROM role_grant`
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += " ORDER BY member_id, role, scope"

	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []RoleGrant
	for rows.Next() {
		var (
			g      RoleGrant
			roleS  string
			expSQL sql.NullInt64
		)
		if err := rows.Scan(&g.MemberID, &roleS, &g.Scope, &g.GrantedBy, &g.GrantedAt, &expSQL, &g.Reason); err != nil {
			return nil, err
		}
		g.Role = Role(roleS)
		if expSQL.Valid {
			v := expSQL.Int64
			g.ExpiresAt = &v
		}
		g.GrantID = FormatGrantID(g.MemberID, g.Role, g.Scope)
		out = append(out, g)
	}
	return out, rows.Err()
}

func getMemberStatusTx(ctx context.Context, q sqlQuerier, memberID string) (string, error) {
	var status string
	err := q.QueryRowContext(ctx, `SELECT status FROM member WHERE id = ?`, memberID).Scan(&status)
	if err == sql.ErrNoRows {
		return "", newError(ErrNotFound, fmt.Sprintf("member %q not found", memberID), nil)
	}
	if err != nil {
		return "", fmt.Errorf("read member status: %w", err)
	}
	return status, nil
}

func isSoloActiveHub(ctx context.Context, q sqlQuerier) (bool, error) {
	var count int
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM member WHERE status = 'active'`).Scan(&count); err != nil {
		return false, fmt.Errorf("count active members: %w", err)
	}
	return count <= 1, nil
}
