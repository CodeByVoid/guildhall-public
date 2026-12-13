package policy

import (
	"fmt"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/identity"
)

// Re-export the canonical V6-1 role types and constants from internal/identity (R3, R29).
type (
	Role      = identity.Role
	RoleGrant = identity.RoleGrant
)

const (
	RoleMember         = identity.RoleMember
	RoleBuilder        = identity.RoleBuilder
	RoleDeveloper      = identity.RoleDeveloper
	RoleLead           = identity.RoleLead
	RoleDeptLead       = identity.RoleDeptLead
	RoleExecutive      = identity.RoleExecutive
	RoleReleaseManager = identity.RoleReleaseManager
	RoleAdmin          = identity.RoleAdmin
	RoleSuperAdmin     = identity.RoleSuperAdmin

	ScopeAll = identity.ScopeAll
)

// Member lifecycle statuses (R31, migration 0003_v6).
const (
	MemberStatusInvited     = "invited"
	MemberStatusActive      = "active"
	MemberStatusDeactivated = "deactivated"
)

// DataClass classifies information sensitivity for vendor egress checks (Master Plan Part 10, Q4).
type DataClass string

const (
	DataClassPublic       DataClass = "public"
	DataClassInternal     DataClass = "internal"
	DataClassConfidential DataClass = "confidential"
	DataClassRestricted   DataClass = "restricted"
)

// ValidDataClass reports whether dc is one of the four canonical data classes.
func ValidDataClass(dc DataClass) bool {
	switch dc {
	case DataClassPublic, DataClassInternal, DataClassConfidential, DataClassRestricted:
		return true
	default:
		return false
	}
}

// AutonomyLevel classifies automation / execution autonomy (Master Plan 8.3, Q5, automation.proto).
type AutonomyLevel string

const (
	AutonomyL0 AutonomyLevel = "L0"
	AutonomyL1 AutonomyLevel = "L1"
	AutonomyL2 AutonomyLevel = "L2"
	AutonomyL3 AutonomyLevel = "L3"
)

// ValidAutonomyLevel reports whether lvl is one of L0..L3.
func ValidAutonomyLevel(lvl AutonomyLevel) bool {
	switch lvl {
	case AutonomyL0, AutonomyL1, AutonomyL2, AutonomyL3:
		return true
	default:
		return false
	}
}

// RedLineCategory identifies a red-line governance category decided only by the Chairman in Feishu
// (Master Plan Part 14, v3 p.33–36, R6).
type RedLineCategory string

const (
	RedLineNone               RedLineCategory = ""
	RedLineBudgetRaise        RedLineCategory = "budget_raise"
	RedLineDestructiveOps     RedLineCategory = "destructive_ops"
	RedLineSecretExfiltration RedLineCategory = "secret_exfiltration"
	RedLineLegalExternal      RedLineCategory = "legal_and_external"
	RedLineOrgPolicyChange    RedLineCategory = "org_and_policy_change"
	RedLineStorePublish       RedLineCategory = "store_publish"
)

// ValidRedLineCategory reports whether cat is a recognized non-empty red-line category.
func ValidRedLineCategory(cat RedLineCategory) bool {
	switch cat {
	case RedLineBudgetRaise, RedLineDestructiveOps, RedLineSecretExfiltration,
		RedLineLegalExternal, RedLineOrgPolicyChange, RedLineStorePublish:
		return true
	default:
		return false
	}
}

// SecondPersonRule defines who is eligible as the second person on a two-person action (R30, C7).
type SecondPersonRule string

const (
	SecondRuleSuperAdminOrOwner     SecondPersonRule = "super_admin_or_owner"
	SecondRuleReleaseManagerOrOwner SecondPersonRule = "release_manager_or_owner"
	SecondRuleAdminLevel            SecondPersonRule = "admin_level"
	SecondRuleTargetAccepts         SecondPersonRule = "target_accepts"
)

// ValidSecondPersonRule reports whether r is a valid two-person confirmer rule.
func ValidSecondPersonRule(r SecondPersonRule) bool {
	switch r {
	case SecondRuleSuperAdminOrOwner, SecondRuleReleaseManagerOrOwner,
		SecondRuleAdminLevel, SecondRuleTargetAccepts:
		return true
	default:
		return false
	}
}

// Canonical two-person action identifiers matching migration 0003_v6 `two_person_request.action`
// and members.proto TwoPersonAction (R30).
const (
	TwoPersonGrantSuperAdmin           = "grant_super_admin"
	TwoPersonRevokeSuperAdmin          = "revoke_super_admin"
	TwoPersonOwnershipTransfer         = "ownership_transfer"
	TwoPersonSigningMaintenance        = "signing_maintenance"
	TwoPersonDeleteOrganization        = "delete_organization"
	TwoPersonRotateHubAgeIdentity      = "rotate_hub_age_identity"
	TwoPersonReplaceArchiveCredentials = "replace_archive_credentials"
	TwoPersonReplaceBackupCredentials  = "replace_backup_credentials"
	TwoPersonRevokeLastReleaseManager  = "revoke_last_release_manager"
)

// Effect is the top-level authorization outcome of a policy evaluation (Master Plan C7).
type Effect string

const (
	EffectAllow            Effect = "allow"
	EffectReadOnly         Effect = "read_only"
	EffectMetadataOnly     Effect = "metadata_only"
	EffectDeny             Effect = "deny"
	EffectRequireApproval  Effect = "require_approval"   // Chairman Feishu flow only (§0.2 item 13)
	EffectRequireCard      Effect = "require_card"       // Role-gated "Sign off release" card (R6)
	EffectRequireTwoPerson Effect = "require_two_person" // Two-person confirmation with optional solo fallback (R30)
)

// Actor describes one member taking part in a request (initiator or co-sender).
type Actor struct {
	MemberID string
	// Status is "active", "invited", or "deactivated". Empty defaults to "active" in pure in-memory calls.
	Status         string
	Roles          []RoleGrant
	IsOwner        bool
	ProjectIDs     []string
	DepartmentID   string
	DeptProjectIDs map[string][]string // department_id -> project_ids for dept_lead expansion
}

// EffectiveStatus returns the normalized member status ("active" when omitted).
func (a Actor) EffectiveStatus() string {
	if a.Status == "" {
		return MemberStatusActive
	}
	return a.Status
}

// Target identifies the object and context of an action being evaluated.
type Target struct {
	Kind             string // e.g. "thread", "project", "department", "organization", "hub", "build_job", "devinfo", "signing", "node", "storage", "audit", "member", "two_person", "policy", "automation"
	ID               string
	ProjectID        string
	DepartmentID     string
	OrgID            string
	ThreadID         string
	ThreadVisibility string // "shared" | "private"
	ThreadCreatorID  string
	RepoID           string
	Ref              string
	Scope            string // explicit scope ("all", "project:<id>", "department:<id>")

	// Two-person, release, and role-grant metadata.
	InitiatorID       string // initiator member_id when evaluating two_person.confirm
	TwoPersonAction   string // explicit two-person action name when evaluating two_person.confirm
	TargetMemberID    string
	TargetRole        Role
	TargetIsOwner     bool
	IsLastHolder      bool
	SoloMode          bool // true in a 1-person hub or when no eligible second person exists
	ActiveSecondCount *int // optional explicit count of eligible second accounts (0 => solo fallback)
	SignedOff         bool // true when release sign-off (SignOffRelease) is already satisfied
	RedLineApproved   bool // true when Chairman Feishu approval is already satisfied
}

// BudgetScope represents spend versus an optional cap in micro-units (1 USD = 1_000_000) or tokens.
// CapMicro == nil ALWAYS means Unlimited (R50, Q6): never compared, never warns, never blocks.
type BudgetScope struct {
	ScopeKind  string // "thread" | "member" | "project" | "organization"
	ScopeID    string
	CapMicro   *int64
	SpentMicro int64
}

// BudgetState holds nullable caps across every Guild Hall budget level (R50, Q6).
// When every cap pointer is nil, evaluation always succeeds with zero budget warnings.
type BudgetState struct {
	ThreadCapMicro    *int64
	ThreadSpentMicro  int64
	MemberCapMicro    *int64
	MemberSpentMicro  int64
	ProjectCapMicro   *int64
	ProjectSpentMicro int64
	OrgCapMicro       *int64
	OrgSpentMicro     int64
	ExtraScopes       []BudgetScope
}

// BudgetWarning is emitted ONLY when an explicit non-null budget cap is set and spend reaches the
// warning threshold (80%, Master Plan C8 / WP-199). Never emitted when a cap is nil.
type BudgetWarning struct {
	ScopeKind  string
	ScopeID    string
	CapMicro   int64
	SpentMicro int64
	Percent    int
}

// Request is the complete input to Engine.Evaluate (Dev Plan §3.4 policy, Master Plan C7).
type Request struct {
	// Actors is the actor set (initiator + co-senders). For multi-actor sets the narrowest
	// (most restrictive) decision wins (C7).
	Actors []Actor
	// ActorIDs may be set instead of Actors when Engine is configured with a *store.Store;
	// Engine loads member status, unexpired role_grant rows, hub_owner, and project_member.
	ActorIDs        []string
	Action          string
	Target          Target
	DataClass       DataClass
	Vendor          string
	AutonomyLevel   AutonomyLevel
	RedLineCategory RedLineCategory
	MessageText     string
	Budget          *BudgetState
	HubProfile      string // "lean" | "standard" | "plus"
	KillSwitchOn    bool
	IsAgent         bool
	ClientKind      string
}

// RedLineMatch records a single red-line classifier rule hit.
type RedLineMatch struct {
	RuleID        string
	Category      RedLineCategory
	Pattern       string
	MatchedText   string
	DescriptionEN string
	DescriptionZH string
}

// RedLineResult is the output of ClassifyRedLine.
type RedLineResult struct {
	Matched         bool
	HighestCategory RedLineCategory
	Matches         []RedLineMatch
}

// Decision is the result of Engine.Evaluate.
type Decision struct {
	Effect          Effect
	Allowed         bool // true iff Effect == EffectAllow
	Code            ErrorCode
	Reason          string // canonical lower_snake reason (contracts/errors.md)
	Rule            string // hard rule, role rule, or custom policy rule identifier
	Message         string
	RedLineCategory RedLineCategory
	RedLineMatches  []RedLineMatch
	FeishuOnly      bool // true for red lines: Chairman decides in Feishu, never an in-app Approve button
	ApproverRole    Role
	CardKind        string // e.g. "release_signoff"
	CardLabel       string // e.g. "Sign off release" (never "Approve", R6)
	TwoPersonAction string
	SecondRule      SecondPersonRule
	SoloFallback    bool
	SoloDelay       time.Duration
	BudgetWarnings  []BudgetWarning // guaranteed empty when every budget cap is nil (R50)
	MatchedGrants   []RoleGrant
	PolicyVersion   int64
}

// Err converts a non-allowing Decision into a canonical *Error, or returns nil when Allowed is true.
func (d Decision) Err() error {
	if d.Allowed {
		return nil
	}
	code := d.Code
	reason := d.Reason
	if code == "" {
		switch d.Effect {
		case EffectRequireApproval:
			code = CodePermissionDenied
			if reason == "" {
				reason = ReasonRedLine
			}
		case EffectRequireCard:
			code = CodeFailedPrecondition
			if reason == "" {
				reason = ReasonSignoffRequired
			}
		case EffectReadOnly, EffectMetadataOnly:
			return nil
		default:
			code = CodePermissionDenied
			if reason == "" {
				reason = ReasonRole
			}
		}
	}
	msg := d.Message
	if msg == "" {
		msg = fmt.Sprintf("policy decision %s (%s)", d.Effect, reason)
	}
	return &Error{
		Code:    code,
		Reason:  reason,
		Message: msg,
	}
}

// DiagnosticsPolicy holds the typed diagnostics.* policy keys (R39, WP-186).
type DiagnosticsPolicy struct {
	CrashReportsEnabled bool
	RetentionDays       int
}

// PrivacyPolicy holds the typed privacy.* policy keys (R38, WP-185).
type PrivacyPolicy struct {
	PromptRetentionDays int
	ActiveTimeEnabled   bool
}

// TwoPersonRule describes one R30 two-person action configuration.
type TwoPersonRule struct {
	Action             string
	InitiatorRoles     []Role
	OwnerOnlyInitiator bool
	SecondRule         SecondPersonRule
	NeedsSuperAdmin    bool
	SoloFallback       bool
	TTL                time.Duration
	SoloDelay          time.Duration
}

// PolicyVersionInfo summarizes a loaded or updated policy file persisted in SQLite `policy_version`.
type PolicyVersionInfo struct {
	File      string
	Version   int64
	SHA256    string
	LoadedAt  int64
	UpdatedBy string
}

// PolicyKeyState mirrors contracts/proto/guildhall/v1/admin.proto `Policy` for typed keys.
type PolicyKeyState struct {
	Key         string
	ValueJSON   string
	DefaultJSON string
	Version     int64
	UpdatedBy   string
	UpdatedAt   int64
}

// EffectivePermission mirrors one row of the P19 "Who can do what" matrix (Master Plan C7, WP-180).
type EffectivePermission struct {
	Permission  string
	Scope       string
	Effect      Effect
	Allowed     bool
	NotGranted  bool
	SourceGrant *RoleGrant
	ViaRule     string
	Conditions  string
}
