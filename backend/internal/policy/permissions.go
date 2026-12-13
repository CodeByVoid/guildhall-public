package policy

import (
	"fmt"
	"slices"
	"strings"
)

// CanonicalAction normalizes RPC names and shorthand action strings (including Dev Plan WP-180
// step 7 shorthand IDs, ADR 0125) onto the canonical C7 permission key used in default.yaml and
// Master Plan Part 20 C7.
func CanonicalAction(action string) string {
	switch strings.TrimSpace(action) {
	case "thread.ask", "read.all_shared":
		return "thread.ask_shared"
	case "thread.build":
		return "turn.build_mode"
	case "automation.edit":
		return "automation.manage"
	case "project.members.edit":
		return "project.members"
	case "approval.l0_l2":
		return "automation.approve_l0_l2"
	case "UseLatestDevinfo", "signing.use_latest_devinfo", "devinfo.pin_change":
		return "devinfo.use_latest_pin"
	case "devinfo.maintain":
		return "devinfo.accounts"
	case "SignOffRelease", "release.signoff":
		return "release.sign_off"
	case "build.release":
		return "release"
	case "build.upload":
		return "upload"
	case "signing_maintenance", "StartSigningMaintenance":
		return "signing.maintenance"
	case "RunHeavyJobsNow":
		return "heavy.run_now"
	case "SetBuildCounter":
		return "build.counter.set"
	case "admin.hub":
		return "hub.operate"
	case "admin.people":
		return "people.manage"
	case "kill_switch.release_all":
		return "killswitch.release_all"
	case "role.grant.builder", "role.grant.developer":
		return "role.grant_project"
	case "role.grant.lead", "role.grant.dept_lead", "role.grant.release_manager":
		return "role.grant_lead"
	case "role.grant.admin", "role.grant.executive":
		return "role.grant_admin"
	case "role.grant.super_admin", "grant_super_admin":
		return "role.grant_super_admin"
	case "StartOwnershipTransfer", "ownership_transfer":
		return "ownership.transfer"
	case "ConfirmTwoPerson", "ConfirmTwoPersonAction":
		return "two_person.confirm"
	case "revoke_super_admin":
		return "role.revoke_super_admin"
	case "delete_organization":
		return "org.delete"
	case "rotate_hub_age_identity":
		return "hub.identity"
	case "replace_archive_credentials", "replace_backup_credentials",
		"change_archive_credentials", "change_backup_credentials":
		return "storage.credentials"
	case "revoke_last_release_manager":
		return "role.revoke_last_release_manager"
	default:
		return strings.TrimSpace(action)
	}
}

// PermissionAliases returns the WP-180 shorthand alias → canonical C7 permission key table (ADR 0125).
func PermissionAliases() map[string]string {
	return map[string]string{
		"thread.ask":                 "thread.ask_shared",
		"read.all_shared":            "thread.ask_shared",
		"thread.build":               "turn.build_mode",
		"automation.edit":            "automation.manage",
		"project.members.edit":       "project.members",
		"approval.l0_l2":             "automation.approve_l0_l2",
		"release.signoff":            "release.sign_off",
		"devinfo.maintain":           "devinfo.accounts",
		"admin.hub":                  "hub.operate",
		"admin.people":               "people.manage",
		"kill_switch.release_all":    "killswitch.release_all",
		"role.grant.builder":         "role.grant_project",
		"role.grant.developer":       "role.grant_project",
		"role.grant.lead":            "role.grant_lead",
		"role.grant.dept_lead":       "role.grant_lead",
		"role.grant.release_manager": "role.grant_lead",
		"role.grant.admin":           "role.grant_admin",
		"role.grant.executive":       "role.grant_admin",
		"role.grant.super_admin":     "role.grant_super_admin",
	}
}

// Canonical C7 permission keys in Master Plan Part 20 C7 matrix order (used by EffectivePermissions
// for P19 › Roles › "Who can do what", WP-180).
var canonicalPermissionCatalog = []string{
	"thread.ask_shared",
	"thread.private",
	"self.settings",
	"automation.manage",
	"turn.build_mode",
	"terminal.takeover",
	"build.request",
	"project.members",
	"project.approve",
	"automation.approve_l0_l2",
	"usage.project",
	"budget.project",
	"dashboard.team",
	"redline.approve",
	"release.sign_off",
	"release",
	"upload",
	"signing.maintenance",
	"devinfo.screen",
	"devinfo.accounts",
	"devinfo.use_latest_pin",
	"devinfo.recipients",
	"build.counter.set",
	"hub.view",
	"hub.operate",
	"heavy.run_now",
	"killswitch.toggle",
	"killswitch.release_all",
	"alert.manage",
	"onduty.manage",
	"people.manage",
	"people.manage_admins",
	"handover.resolve",
	"handover.waive",
	"role.grant_project",
	"role.grant_lead",
	"role.grant_admin",
	"role.grant_super_admin",
	"two_person.confirm",
	"policy.settings",
	"policy.rules",
	"providers.manage",
	"org.delete",
	"node.manage",
	"node.trusted_signing",
	"storage.targets",
	"storage.credentials",
	"hub.identity",
	"privacy.publish",
	"diagnostics.all",
	"audit.read",
	"ownership.transfer",
	"breakglass",
	"private.read_others",
	"audit.disable",
	"audit.delete",
	"two_person.self_confirm",
}

// Super-admin-only actions whose denials emit canonical permission_denied/super_admin_only.
var superAdminOnlyActions = map[string]struct{}{
	"devinfo.recipients":      {},
	"killswitch.release_all":  {},
	"people.manage_admins":    {},
	"handover.waive":          {},
	"role.grant_admin":        {},
	"role.grant_super_admin":  {},
	"role.revoke_super_admin": {},
	"policy.rules":            {},
	"node.trusted_signing":    {},
	"storage.credentials":     {},
	"hub.identity":            {},
}

// Release-manager-required actions whose denials emit canonical permission_denied/release_manager_required.
var releaseManagerRequiredActions = map[string]struct{}{
	"release":             {},
	"upload":              {},
	"release.sign_off":    {},
	"signing.maintenance": {},
}

// Actions that apply to project scope when held by project roles (builder/developer/lead/dept_lead).
var projectScopedActions = map[string]struct{}{
	"thread.ask_shared":        {},
	"automation.manage":        {},
	"turn.build_mode":          {},
	"terminal.takeover":        {},
	"build.request":            {},
	"project.members":          {},
	"project.approve":          {},
	"automation.approve_l0_l2": {},
	"usage.project":            {},
	"budget.project":           {},
	"dashboard.team":           {},
	"heavy.run_now":            {},
	"role.grant_project":       {},
	"audit.read":               {},
}

// IsExpiredGrant reports whether g has passed its expires_at timestamp.
func IsExpiredGrant(g RoleGrant, nowMs int64) bool {
	return g.ExpiresAt != nil && *g.ExpiresAt <= nowMs
}

func hasActiveRoleAtScope(actor Actor, role Role, scope string, nowMs int64) bool {
	for _, g := range actor.Roles {
		if IsExpiredGrant(g, nowMs) {
			continue
		}
		if g.Role == role && g.Scope == scope {
			return true
		}
	}
	return false
}

func matchingGrantsForRole(actor Actor, role Role, scope string, nowMs int64) []RoleGrant {
	var out []RoleGrant
	for _, g := range actor.Roles {
		if IsExpiredGrant(g, nowMs) {
			continue
		}
		if g.Role == role && (scope == "" || g.Scope == scope) {
			out = append(out, g)
		}
	}
	return out
}

// isProjectMember reports whether actor belongs to projectID via project_member or a project/dept grant.
func isProjectMember(actor Actor, projectID string, nowMs int64) bool {
	if projectID == "" {
		return false
	}
	if slices.Contains(actor.ProjectIDs, projectID) {
		return true
	}
	for _, g := range actor.Roles {
		if IsExpiredGrant(g, nowMs) {
			continue
		}
		if g.Scope == "project:"+projectID {
			return true
		}
		if g.Role == RoleLead && g.Scope == ScopeAll {
			return true
		}
		if strings.HasPrefix(g.Scope, "department:") {
			deptID := strings.TrimPrefix(g.Scope, "department:")
			if slices.Contains(actor.DeptProjectIDs[deptID], projectID) {
				return true
			}
		}
	}
	return false
}

// grantAppliesToTarget checks whether grant g covers target for action.
func grantAppliesToTarget(actor Actor, g RoleGrant, action string, target Target) bool {
	if g.Scope == ScopeAll {
		return true
	}

	targetProjectID := target.ProjectID
	targetDeptID := target.DepartmentID
	if targetProjectID == "" && strings.HasPrefix(target.Scope, "project:") {
		targetProjectID = strings.TrimPrefix(target.Scope, "project:")
	}
	if targetDeptID == "" && strings.HasPrefix(target.Scope, "department:") {
		targetDeptID = strings.TrimPrefix(target.Scope, "department:")
	}

	// Hub-wide read views granted to any lead/dept_lead (e.g. hub.view:read_only) apply when no
	// conflicting project/department target is set.
	if _, projScoped := projectScopedActions[action]; !projScoped && targetProjectID == "" && targetDeptID == "" {
		return true
	}

	if strings.HasPrefix(g.Scope, "project:") {
		grantProj := strings.TrimPrefix(g.Scope, "project:")
		return targetProjectID != "" && grantProj == targetProjectID
	}

	if strings.HasPrefix(g.Scope, "department:") {
		grantDept := strings.TrimPrefix(g.Scope, "department:")
		if targetDeptID != "" && grantDept == targetDeptID {
			return true
		}
		if targetProjectID != "" && slices.Contains(actor.DeptProjectIDs[grantDept], targetProjectID) {
			return true
		}
		return false
	}

	return false
}

// expandedPermission captures the most permissive grant of a single permission for one actor.
type expandedPermission struct {
	effect Effect
	mode   string
	grants []RoleGrant
}

// evaluateRoleMatrix computes the role-matrix decision for one active actor on canonical action.
func evaluateRoleMatrix(cp *CompiledPolicy, actor Actor, action string, target Target, nowMs int64) Decision {
	// Owner-only actions (Master Plan 8.5).
	if _, ownerOnly := ownerOnlyPermissions[action]; ownerOnly {
		if actor.IsOwner {
			return Decision{
				Effect:  EffectAllow,
				Allowed: true,
				Rule:    "owner:" + action,
			}
		}
		return Decision{
			Effect:  EffectDeny,
			Allowed: false,
			Code:    CodePermissionDenied,
			Reason:  ReasonOwnerOnly,
			Rule:    "owner:" + action,
			Message: fmt.Sprintf("action %q requires the hub owner designation", action),
		}
	}

	best := resolvePermissionFromGrants(cp, actor, action, target, nowMs)
	if best.effect != "" && best.effect != EffectDeny {
		dec := Decision{
			Effect:        best.effect,
			Allowed:       best.effect == EffectAllow,
			Rule:          "role_matrix:" + action,
			MatchedGrants: best.grants,
		}
		if best.effect == EffectRequireApproval && best.mode == "feishu_only" {
			dec.FeishuOnly = true
			dec.ApproverRole = RoleExecutive
			dec.Code = CodePermissionDenied
			dec.Reason = ReasonRedLine
			dec.Message = "red-line approvals are decided only in Feishu"
		}
		return dec
	}

	// Select canonical denial reason from contracts/errors.md.
	if _, rmReq := releaseManagerRequiredActions[action]; rmReq {
		return Decision{
			Effect:  EffectDeny,
			Allowed: false,
			Code:    CodePermissionDenied,
			Reason:  ReasonReleaseManagerRequired,
			Rule:    "role_matrix:" + action,
			Message: fmt.Sprintf("action %q requires the release_manager role", action),
		}
	}
	if _, saOnly := superAdminOnlyActions[action]; saOnly {
		return Decision{
			Effect:  EffectDeny,
			Allowed: false,
			Code:    CodePermissionDenied,
			Reason:  ReasonSuperAdminOnly,
			Rule:    "role_matrix:" + action,
			Message: fmt.Sprintf("action %q requires the super_admin role", action),
		}
	}
	return Decision{
		Effect:  EffectDeny,
		Allowed: false,
		Code:    CodePermissionDenied,
		Reason:  ReasonRole,
		Rule:    "role_matrix:" + action,
		Message: fmt.Sprintf("caller's roles do not allow %q at this scope", action),
	}
}

func resolvePermissionFromGrants(cp *CompiledPolicy, actor Actor, action string, target Target, nowMs int64) expandedPermission {
	var best expandedPermission
	targetProjectID := target.ProjectID
	if targetProjectID == "" && strings.HasPrefix(target.Scope, "project:") {
		targetProjectID = strings.TrimPrefix(target.Scope, "project:")
	}

	for _, grant := range actor.Roles {
		if IsExpiredGrant(grant, nowMs) {
			continue
		}
		if !grantAppliesToTarget(actor, grant, action, target) {
			continue
		}
		// Walk grant.Role plus its transitive Includes chain.
		visited := make(map[Role]bool, 4)
		queue := []Role{grant.Role}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			if visited[cur] {
				continue
			}
			visited[cur] = true
			def, ok := cp.RoleDefs[cur]
			if !ok {
				continue
			}
			if spec, has := def.Permissions[action]; has {
				// Master Plan 8.2 / 8.3 / C7: member's base `thread.ask_shared` grant (scope `all`)
				// applies only to projects where the member belongs to the project.
				if action == "thread.ask_shared" && cur == RoleMember && grant.Role == RoleMember &&
					spec.Mode == "" && targetProjectID != "" && !isProjectMember(actor, targetProjectID, nowMs) {
					// Not a member of this project; skip base member full access.
				} else {
					eff := modeToEffect(spec.Mode)
					best = pickMorePermissive(best, expandedPermission{
						effect: eff,
						mode:   spec.Mode,
						grants: []RoleGrant{grant},
					})
				}
			}
			for _, inc := range def.Includes {
				if !visited[inc] {
					queue = append(queue, inc)
				}
			}
		}
	}
	return best
}

func modeToEffect(mode string) Effect {
	switch mode {
	case "", "project", "per_rule":
		return EffectAllow
	case "read_only":
		return EffectReadOnly
	case "metadata_only":
		return EffectMetadataOnly
	case "feishu_only":
		return EffectRequireApproval
	case "two_person":
		return EffectRequireTwoPerson
	default:
		return EffectAllow
	}
}

// permissivenessRank ranks effects when merging additive grants for ONE actor (most permissive wins).
func permissivenessRank(e Effect) int {
	switch e {
	case EffectAllow:
		return 60
	case EffectRequireTwoPerson:
		return 50
	case EffectRequireCard:
		return 45
	case EffectReadOnly:
		return 40
	case EffectMetadataOnly:
		return 30
	case EffectRequireApproval:
		return 20
	case EffectDeny:
		return 10
	default:
		return 0
	}
}

func pickMorePermissive(a, b expandedPermission) expandedPermission {
	ra, rb := permissivenessRank(a.effect), permissivenessRank(b.effect)
	if rb > ra {
		return b
	}
	if rb == ra && b.effect != "" {
		a.grants = append(a.grants, b.grants...)
	}
	return a
}

// restrictivenessRank ranks effects when combining decisions across an ActorSet (initiator + co-senders).
// Per Master Plan C7, the MOST restrictive decision wins.
func restrictivenessRank(e Effect) int {
	switch e {
	case EffectDeny:
		return 70
	case EffectRequireApproval:
		return 60
	case EffectRequireTwoPerson:
		return 50
	case EffectRequireCard:
		return 40
	case EffectMetadataOnly:
		return 30
	case EffectReadOnly:
		return 20
	case EffectAllow:
		return 10
	default:
		return 70
	}
}

func pickMoreRestrictive(a, b Decision) Decision {
	ra, rb := restrictivenessRank(a.Effect), restrictivenessRank(b.Effect)
	if rb > ra {
		return b
	}
	return a
}

// roleHierarchySatisfies reports whether actor holds minRole (or a role including it) at target scope.
func roleHierarchySatisfies(cp *CompiledPolicy, actor Actor, minRole Role, target Target, nowMs int64) bool {
	if minRole == "" {
		return true
	}
	for _, grant := range actor.Roles {
		if IsExpiredGrant(grant, nowMs) {
			continue
		}
		if !grantAppliesToTarget(actor, grant, "automation.manage", target) {
			continue
		}
		visited := make(map[Role]bool, 4)
		queue := []Role{grant.Role}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			if visited[cur] {
				continue
			}
			visited[cur] = true
			if cur == minRole {
				return true
			}
			if def, ok := cp.RoleDefs[cur]; ok {
				for _, inc := range def.Includes {
					if !visited[inc] {
						queue = append(queue, inc)
					}
				}
			}
		}
	}
	return false
}
