package policy

import (
	"fmt"
	"strings"
)

// NormalizeTwoPersonAction maps a policy action or RPC name onto the canonical two-person action
// identifier stored in two_person_request.action (migration 0003_v6, R30).
func NormalizeTwoPersonAction(action string, target Target) (string, bool) {
	switch strings.TrimSpace(action) {
	case TwoPersonGrantSuperAdmin, "role.grant_super_admin":
		return TwoPersonGrantSuperAdmin, true
	case TwoPersonRevokeSuperAdmin, "role.revoke_super_admin":
		return TwoPersonRevokeSuperAdmin, true
	case TwoPersonOwnershipTransfer, "ownership.transfer", "StartOwnershipTransfer":
		return TwoPersonOwnershipTransfer, true
	case TwoPersonSigningMaintenance, "signing.maintenance", "StartSigningMaintenance":
		return TwoPersonSigningMaintenance, true
	case TwoPersonDeleteOrganization, "org.delete":
		return TwoPersonDeleteOrganization, true
	case TwoPersonRotateHubAgeIdentity, "hub.identity":
		return TwoPersonRotateHubAgeIdentity, true
	case TwoPersonReplaceArchiveCredentials, "change_archive_credentials", "storage.credentials":
		return TwoPersonReplaceArchiveCredentials, true
	case TwoPersonReplaceBackupCredentials, "change_backup_credentials":
		return TwoPersonReplaceBackupCredentials, true
	case TwoPersonRevokeLastReleaseManager, "role.revoke_last_release_manager":
		return TwoPersonRevokeLastReleaseManager, true
	case "role.grant":
		if target.TargetRole == RoleSuperAdmin {
			return TwoPersonGrantSuperAdmin, true
		}
	case "role.revoke":
		if target.TargetRole == RoleSuperAdmin {
			return TwoPersonRevokeSuperAdmin, true
		}
		if target.TargetRole == RoleReleaseManager && target.IsLastHolder {
			return TwoPersonRevokeLastReleaseManager, true
		}
	}
	return "", false
}

// ValidateTwoPersonConfirmation verifies whether confirmer may confirm a two-person action
// initiated by initiator (R6, R30, Master Plan 8.7 & C7, ADR 0013, ADR 0085).
//
// Hard rules enforced unconditionally:
//   - confirmer must be active (not deactivated or invited).
//   - confirmer.MemberID == initiator.MemberID ALWAYS returns permission_denied/self_confirm.
//   - For signing_maintenance (R6/R30): second person must be a different release_manager or the owner.
//   - For *-marked actions (super_admin_or_owner): second person must be a super_admin or the owner.
//   - For admin_level actions: second person must be an admin or super_admin.
//   - For ownership_transfer (target_accepts): confirmer must be target.TargetMemberID and an active super_admin.
func ValidateTwoPersonConfirmation(cp *CompiledPolicy, action string, initiator, confirmer Actor, target Target, nowMs int64) Decision {
	if confirmer.EffectiveStatus() != MemberStatusActive {
		return Decision{
			Effect:  EffectDeny,
			Allowed: false,
			Code:    CodePermissionDenied,
			Reason:  ReasonMemberDeactivated,
			Rule:    "hard:member_active",
			Message: "confirmer account is not active",
		}
	}
	if initiator.MemberID == "" || confirmer.MemberID == "" {
		return Decision{
			Effect:  EffectDeny,
			Allowed: false,
			Code:    CodeInvalidArgument,
			Reason:  ReasonRole,
			Rule:    "hard:two_person_actor_required",
			Message: "initiator and confirmer member IDs are required",
		}
	}
	// Hard rule (R30, Master Plan 8.6, ADR 0013): nobody can confirm their own two-person action.
	if confirmer.MemberID == initiator.MemberID {
		return Decision{
			Effect:  EffectDeny,
			Allowed: false,
			Code:    CodePermissionDenied,
			Reason:  ReasonSelfConfirm,
			Rule:    "hard:self_confirm",
			Message: "initiator cannot confirm their own two-person action",
		}
	}

	canon, ok := NormalizeTwoPersonAction(action, target)
	if !ok {
		return Decision{
			Effect:  EffectDeny,
			Allowed: false,
			Code:    CodePermissionDenied,
			Reason:  ReasonRole,
			Rule:    "two_person:unknown_action",
			Message: fmt.Sprintf("unknown two-person action %q", action),
		}
	}
	rule, ok := cp.TwoPersonRules[canon]
	if !ok {
		return Decision{
			Effect:  EffectDeny,
			Allowed: false,
			Code:    CodePermissionDenied,
			Reason:  ReasonRole,
			Rule:    "two_person:unconfigured_action",
			Message: fmt.Sprintf("two-person action %q is not configured", canon),
		}
	}

	switch rule.SecondRule {
	case SecondRuleReleaseManagerOrOwner:
		// Normative R6 & R30 (Part 20.0, ADR 0085): another release_manager or the owner.
		if hasActiveRoleAtScope(confirmer, RoleReleaseManager, ScopeAll, nowMs) || confirmer.IsOwner {
			return Decision{
				Effect:          EffectAllow,
				Allowed:         true,
				Rule:            "two_person:" + canon,
				TwoPersonAction: canon,
				SecondRule:      rule.SecondRule,
				MatchedGrants:   matchingGrantsForRole(confirmer, RoleReleaseManager, ScopeAll, nowMs),
			}
		}
		return Decision{
			Effect:          EffectDeny,
			Allowed:         false,
			Code:            CodePermissionDenied,
			Reason:          ReasonReleaseManagerRequired,
			Rule:            "two_person:" + canon,
			TwoPersonAction: canon,
			SecondRule:      rule.SecondRule,
			Message:         "signing_maintenance confirmation requires another release_manager or the hub owner",
		}

	case SecondRuleSuperAdminOrOwner:
		if hasActiveRoleAtScope(confirmer, RoleSuperAdmin, ScopeAll, nowMs) || confirmer.IsOwner {
			return Decision{
				Effect:          EffectAllow,
				Allowed:         true,
				Rule:            "two_person:" + canon,
				TwoPersonAction: canon,
				SecondRule:      rule.SecondRule,
				MatchedGrants:   matchingGrantsForRole(confirmer, RoleSuperAdmin, ScopeAll, nowMs),
			}
		}
		return Decision{
			Effect:          EffectDeny,
			Allowed:         false,
			Code:            CodePermissionDenied,
			Reason:          ReasonSuperAdminOnly,
			Rule:            "two_person:" + canon,
			TwoPersonAction: canon,
			SecondRule:      rule.SecondRule,
			Message:         fmt.Sprintf("confirming %s requires a second super_admin or the hub owner", canon),
		}

	case SecondRuleAdminLevel:
		if hasActiveRoleAtScope(confirmer, RoleSuperAdmin, ScopeAll, nowMs) ||
			hasActiveRoleAtScope(confirmer, RoleAdmin, ScopeAll, nowMs) {
			grants := append(
				matchingGrantsForRole(confirmer, RoleSuperAdmin, ScopeAll, nowMs),
				matchingGrantsForRole(confirmer, RoleAdmin, ScopeAll, nowMs)...,
			)
			return Decision{
				Effect:          EffectAllow,
				Allowed:         true,
				Rule:            "two_person:" + canon,
				TwoPersonAction: canon,
				SecondRule:      rule.SecondRule,
				MatchedGrants:   grants,
			}
		}
		return Decision{
			Effect:          EffectDeny,
			Allowed:         false,
			Code:            CodePermissionDenied,
			Reason:          ReasonRole,
			Rule:            "two_person:" + canon,
			TwoPersonAction: canon,
			SecondRule:      rule.SecondRule,
			Message:         fmt.Sprintf("confirming %s requires a second admin or super_admin", canon),
		}

	case SecondRuleTargetAccepts:
		if target.TargetMemberID == "" || confirmer.MemberID != target.TargetMemberID {
			return Decision{
				Effect:          EffectDeny,
				Allowed:         false,
				Code:            CodePermissionDenied,
				Reason:          ReasonRole,
				Rule:            "two_person:" + canon,
				TwoPersonAction: canon,
				SecondRule:      rule.SecondRule,
				Message:         "only the designated transfer target may accept ownership",
			}
		}
		if !hasActiveRoleAtScope(confirmer, RoleSuperAdmin, ScopeAll, nowMs) {
			return Decision{
				Effect:          EffectDeny,
				Allowed:         false,
				Code:            CodePermissionDenied,
				Reason:          ReasonSuperAdminOnly,
				Rule:            "two_person:" + canon,
				TwoPersonAction: canon,
				SecondRule:      rule.SecondRule,
				Message:         "ownership transfer target must hold super_admin",
			}
		}
		return Decision{
			Effect:          EffectAllow,
			Allowed:         true,
			Rule:            "two_person:" + canon,
			TwoPersonAction: canon,
			SecondRule:      rule.SecondRule,
			MatchedGrants:   matchingGrantsForRole(confirmer, RoleSuperAdmin, ScopeAll, nowMs),
		}

	default:
		return Decision{
			Effect:  EffectDeny,
			Allowed: false,
			Code:    CodePermissionDenied,
			Reason:  ReasonRole,
			Rule:    "two_person:invalid_rule",
			Message: fmt.Sprintf("unsupported second-person rule %q", rule.SecondRule),
		}
	}
}

func checkTwoPersonInitiator(rule TwoPersonRule, actor Actor, nowMs int64) (bool, string, string) {
	if rule.OwnerOnlyInitiator && !actor.IsOwner {
		return false, ReasonOwnerOnly, fmt.Sprintf("%s may only be initiated by the hub owner", rule.Action)
	}
	for _, needed := range rule.InitiatorRoles {
		if hasActiveRoleOrIncludedAtAll(actor, needed, nowMs) {
			return true, "", ""
		}
	}
	if len(rule.InitiatorRoles) == 1 {
		switch rule.InitiatorRoles[0] {
		case RoleReleaseManager:
			return false, ReasonReleaseManagerRequired, fmt.Sprintf("%s requires the release_manager role", rule.Action)
		case RoleSuperAdmin:
			return false, ReasonSuperAdminOnly, fmt.Sprintf("%s requires the super_admin role", rule.Action)
		}
	}
	return false, ReasonRole, fmt.Sprintf("caller lacks required role to initiate %s", rule.Action)
}

func hasActiveRoleOrIncludedAtAll(actor Actor, needed Role, nowMs int64) bool {
	if hasActiveRoleAtScope(actor, needed, ScopeAll, nowMs) {
		return true
	}
	if needed == RoleAdmin && hasActiveRoleAtScope(actor, RoleSuperAdmin, ScopeAll, nowMs) {
		return true
	}
	return false
}
