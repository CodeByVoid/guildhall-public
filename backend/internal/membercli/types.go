package membercli

import (
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/handover"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/members"
)

const (
	// TailscaleMemberTag is the canonical tailnet ACL tag for Guild Hall members (Master Plan Part 23.4).
	TailscaleMemberTag = "tag:guildhall-member"

	AuditActionCLIAddMember    = "membercli.add"
	AuditActionCLIRemoveMember = "membercli.remove"
)

// AddMemberInput specifies `guildctl member add <feishu-open-id>`.
type AddMemberInput struct {
	ActorID       string
	FeishuOpenID  string
	FeishuUnionID string
	Name          string
	Email         string
	DepartmentID  string
	Language      string
	Roles         []members.RoleGrantSpec
	ProjectIDs    []string
	GitHubOrg     string
	GitHubLogin   string
	TailnetUser   string
	// Optional devinfo onboarding fields when adding a release_manager.
	RecipientName string
	AgePublicKey  string
	SendInvite    *bool
	Locale        string
}

// RemoveMemberInput specifies `guildctl member remove <member-id>`.
type RemoveMemberInput struct {
	ActorID       string
	MemberID      string
	Reason        string
	ConfirmName   string
	GitHubOrg     string
	GitHubTeams   []string
	GitHubLogin   string
	TailnetUser   string
	RecipientName string // optional explicit recipient name in keys/recipients.yaml
	Locale        string
}

// TailscaleACLDiff describes the tailnet ACL tag change for adding or removing a member.
type TailscaleACLDiff struct {
	Action    string   `json:"action"` // "add" | "remove"
	Tag       string   `json:"tag"`
	User      string   `json:"user"`
	DiffLines []string `json:"diff_lines"`
	Commands  []string `json:"commands"`
	Applied   bool     `json:"applied"`
}

// GitHubMembershipPlan lists GitHub org/team invite or removal steps.
type GitHubMembershipPlan struct {
	Action   string   `json:"action"` // "invite" | "remove"
	Org      string   `json:"org,omitempty"`
	Login    string   `json:"login,omitempty"`
	Teams    []string `json:"teams,omitempty"`
	Commands []string `json:"commands"`
}

// RevokedTokensSummary records token broker revocations performed on offboarding.
type RevokedTokensSummary struct {
	FeishuTokensRevoked int `json:"feishu_tokens_revoked"`
	GitHubTokensRevoked int `json:"github_tokens_revoked"`
}

// SOPSUpdateKeysPlan describes the exact `sops updatekeys` commands needed after a recipient change.
type SOPSUpdateKeysPlan struct {
	AffectedFiles     []string `json:"affected_files"`
	Commands          []string `json:"commands"`
	UpdatedRecipients string   `json:"updated_recipients_yaml"`
	UpdatedSOPSConfig string   `json:"updated_sops_yaml"`
}

// RotationItem names one encrypted credential that a departing member could decrypt and must be rotated.
type RotationItem struct {
	CredentialID string `json:"credential_id"`
	Kind         string `json:"kind"`
	Path         string `json:"path"`
	Owner        string `json:"owner"`
	Priority     string `json:"priority"` // "immediate" | "high"
	Reason       string `json:"reason"`
}

// OpenedPR captures metadata of an opened guild-devinfo pull request.
type OpenedPR struct {
	Number     int      `json:"number"`
	URL        string   `json:"url"`
	HeadBranch string   `json:"head_branch"`
	BaseBranch string   `json:"base_branch"`
	Title      string   `json:"title"`
	Body       string   `json:"body"`
	Files      []string `json:"files"`
}

// DevinfoRecipientChange captures recipient diff, `sops updatekeys` plan, secret rotation list,
// and opened devinfo pull request metadata.
type DevinfoRecipientChange struct {
	Action        string             `json:"action"` // "add" | "remove"
	RecipientName string             `json:"recipient_name"`
	AgeKeyMasked  string             `json:"age_key_masked,omitempty"`
	UpdateKeys    SOPSUpdateKeysPlan `json:"sops_updatekeys"`
	RotationList  []RotationItem     `json:"rotation_list,omitempty"`
	PR            *OpenedPR          `json:"pr,omitempty"`
}

// AddMemberResult is returned by Service.AddMember.
type AddMemberResult struct {
	Member        identity.Member         `json:"member"`
	Created       bool                    `json:"created"`
	TailscaleDiff TailscaleACLDiff        `json:"tailscale_diff"`
	GitHubPlan    GitHubMembershipPlan    `json:"github_plan"`
	DevinfoChange *DevinfoRecipientChange `json:"devinfo_change,omitempty"`
	ChecklistCard map[string]any          `json:"checklist_card"`
}

// RemoveMemberResult is returned by Service.RemoveMember.
type RemoveMemberResult struct {
	Member             identity.Member         `json:"member"`
	HandoverID         string                  `json:"handover_id"`
	Handover           *handover.Handover      `json:"handover,omitempty"`
	RevokedDevices     int                     `json:"revoked_devices"`
	RevokedTokens      RevokedTokensSummary    `json:"revoked_tokens"`
	RevocationDuration time.Duration           `json:"revocation_duration"`
	TailscaleDiff      TailscaleACLDiff        `json:"tailscale_diff"`
	GitHubPlan         GitHubMembershipPlan    `json:"github_plan"`
	DevinfoChange      *DevinfoRecipientChange `json:"devinfo_change,omitempty"`
	ChecklistCard      map[string]any          `json:"checklist_card"`
}
