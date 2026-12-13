package membercli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/handover"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/members"
)

// Deps bundles the RPC ports and optional ops adapters for Service.
type Deps struct {
	Members      MemberAdminPort
	Handovers    HandoverPort
	Tokens       TokenBrokerRevoker
	Devinfo      DevinfoRepoSource
	DevinfoPR    DevinfoPRCreator
	TailscaleACL TailscaleACLApplier
	Audit        AuditSink
	Now          func() time.Time
}

// Service implements the WP-504 `guildctl member add|remove` CLI backend over the core V6
// AdminService RPCs (`ProvisionMember`, `DeactivateMember`, `GetHandover`).
type Service struct {
	deps Deps
	now  func() time.Time
}

// New creates a membercli Service.
func New(deps Deps) (*Service, error) {
	if deps.Members == nil {
		return nil, errors.New("membercli: Members port is required")
	}
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Service{deps: deps, now: nowFn}, nil
}

// AddMember provisions a member via ProvisionMember, prepares Tailscale ACL tag diff
// (`tag:guildhall-member`), GitHub org invite commands, optional devinfo recipient onboarding PR
// for release managers, and the bilingual onboarding checklist card.
func (s *Service) AddMember(ctx context.Context, in AddMemberInput) (*AddMemberResult, error) {
	if strings.TrimSpace(in.ActorID) == "" {
		return nil, errors.New("membercli: actor_id is required")
	}
	if strings.TrimSpace(in.FeishuOpenID) == "" {
		return nil, errors.New("membercli: feishu_open_id is required")
	}

	provRes, err := s.deps.Members.ProvisionMember(ctx, members.ProvisionMemberInput{
		ActorID:       in.ActorID,
		ClientKind:    identity.ClientKindMacOS,
		FeishuOpenID:  in.FeishuOpenID,
		FeishuUnionID: in.FeishuUnionID,
		Name:          in.Name,
		Email:         in.Email,
		DepartmentID:  in.DepartmentID,
		Language:      in.Language,
		Roles:         in.Roles,
		ProjectIDs:    in.ProjectIDs,
		SendInvite:    in.SendInvite,
	})
	if err != nil {
		return nil, fmt.Errorf("membercli: ProvisionMember: %w", err)
	}

	tailnetUser := firstNonEmpty(in.TailnetUser, in.Email, provRes.Member.Name, provRes.Member.ID)
	tsDiff := BuildTailscaleACLDiff("add", tailnetUser)
	if s.deps.TailscaleACL != nil {
		if err := s.deps.TailscaleACL.ApplyACLDiff(ctx, tsDiff); err != nil {
			return nil, fmt.Errorf("membercli: apply tailscale ACL diff: %w", err)
		}
		tsDiff.Applied = true
	}

	ghPlan := BuildGitHubPlan("invite", in.GitHubOrg, firstNonEmpty(in.GitHubLogin, provRes.Member.GitHubLogin), nil)

	var devChange *DevinfoRecipientChange
	if hasReleaseManagerRole(in.Roles) && strings.TrimSpace(in.AgePublicKey) != "" && s.deps.Devinfo != nil {
		snap, err := s.deps.Devinfo.LoadSnapshot(ctx)
		if err != nil {
			return nil, err
		}
		recName := firstNonEmpty(in.RecipientName, slugify(provRes.Member.Name), provRes.Member.ID)
		devChange, err = planRecipientAddition(snap, provRes.Member.ID, recName, in.AgePublicKey, s.now().UTC().Format("2006-01-02"))
		if err != nil {
			return nil, err
		}
		if s.deps.DevinfoPR != nil {
			branch := "proposal/add-recipient-" + slugify(recName)
			pr, err := s.deps.DevinfoPR.OpenRecipientPR(ctx, OpenRecipientPRInput{
				HeadBranch: branch,
				BaseBranch: "main",
				Title:      fmt.Sprintf("devinfo: add release manager recipient %s", recName),
				Body:       buildRecipientPRBody("add", provRes.Member, devChange),
				Files: map[string]string{
					"keys/recipients.yaml": devChange.UpdateKeys.UpdatedRecipients,
					".sops.yaml":           devChange.UpdateKeys.UpdatedSOPSConfig,
				},
			})
			if err != nil {
				return nil, fmt.Errorf("membercli: open devinfo onboarding PR: %w", err)
			}
			devChange.PR = &pr
		}
	}

	res := &AddMemberResult{
		Member:        provRes.Member,
		Created:       provRes.Created,
		TailscaleDiff: tsDiff,
		GitHubPlan:    ghPlan,
		DevinfoChange: devChange,
	}
	res.ChecklistCard = BuildAddChecklistCard(feishu.NormalizeLocale(firstNonEmpty(in.Locale, in.Language)), *res)

	if s.deps.Audit != nil {
		_ = s.deps.Audit.Record(ctx, in.ActorID, AuditActionCLIAddMember, provRes.Member.ID, map[string]any{
			"created":        provRes.Created,
			"tailscale_tag":  tsDiff.Tag,
			"devinfo_pr_set": devChange != nil && devChange.PR != nil,
		})
	}
	return res, nil
}

// RemoveMember deactivates a member immediately via DeactivateMember (revoking devices & session
// tokens within seconds), loads the handover via GetHandover, revokes brokered Feishu/GitHub tokens,
// builds the Tailscale ACL removal diff and GitHub team removal commands, opens a devinfo recipient
// removal PR with `sops updatekeys` plan + secret rotation list when the member held a devinfo age
// recipient, and returns the bilingual offboarding checklist card.
func (s *Service) RemoveMember(ctx context.Context, in RemoveMemberInput) (*RemoveMemberResult, error) {
	if strings.TrimSpace(in.ActorID) == "" {
		return nil, errors.New("membercli: actor_id is required")
	}
	if strings.TrimSpace(in.MemberID) == "" {
		return nil, errors.New("membercli: member_id is required")
	}

	startWall := time.Now()
	deactRes, err := s.deps.Members.DeactivateMember(ctx, members.DeactivateMemberInput{
		ActorID:     in.ActorID,
		ClientKind:  identity.ClientKindMacOS,
		MemberID:    in.MemberID,
		Reason:      firstNonEmpty(in.Reason, "member offboarding via guildctl"),
		ConfirmName: in.ConfirmName,
	})
	if err != nil {
		return nil, fmt.Errorf("membercli: DeactivateMember: %w", err)
	}

	var revokedTokens RevokedTokensSummary
	if s.deps.Tokens != nil {
		revokedTokens, err = s.deps.Tokens.RevokeMemberTokens(ctx, in.MemberID)
		if err != nil {
			return nil, fmt.Errorf("membercli: revoke member tokens: %w", err)
		}
	}
	revocationDur := time.Since(startWall)

	var hnd *handover.Handover
	if s.deps.Handovers != nil {
		loaded, herr := s.deps.Handovers.GetHandover(ctx, handover.GetHandoverInput{
			ActorID:    in.ActorID,
			HandoverID: deactRes.HandoverID,
			MemberID:   in.MemberID,
		})
		if herr == nil {
			hnd = &loaded
		}
	}

	tailnetUser := firstNonEmpty(in.TailnetUser, deactRes.Member.GitEmail, deactRes.Member.Name, deactRes.Member.ID)
	tsDiff := BuildTailscaleACLDiff("remove", tailnetUser)
	if s.deps.TailscaleACL != nil {
		if err := s.deps.TailscaleACL.ApplyACLDiff(ctx, tsDiff); err != nil {
			return nil, fmt.Errorf("membercli: apply tailscale removal diff: %w", err)
		}
		tsDiff.Applied = true
	}

	ghPlan := BuildGitHubPlan("remove", in.GitHubOrg, firstNonEmpty(in.GitHubLogin, deactRes.Member.GitHubLogin), in.GitHubTeams)

	var devChange *DevinfoRecipientChange
	if s.deps.Devinfo != nil {
		snap, err := s.deps.Devinfo.LoadSnapshot(ctx)
		if err != nil {
			return nil, err
		}
		change, found, err := planRecipientRemoval(snap, deactRes.Member.ID, deactRes.Member.Name, in.RecipientName)
		if err != nil {
			return nil, err
		}
		if found {
			devChange = change
			if s.deps.DevinfoPR != nil {
				branch := "proposal/remove-recipient-" + slugify(change.RecipientName)
				pr, err := s.deps.DevinfoPR.OpenRecipientPR(ctx, OpenRecipientPRInput{
					HeadBranch: branch,
					BaseBranch: "main",
					Title:      fmt.Sprintf("devinfo: remove recipient %s (%s)", change.RecipientName, deactRes.Member.ID),
					Body:       buildRecipientPRBody("remove", deactRes.Member, change),
					Files: map[string]string{
						"keys/recipients.yaml": change.UpdateKeys.UpdatedRecipients,
						".sops.yaml":           change.UpdateKeys.UpdatedSOPSConfig,
					},
				})
				if err != nil {
					return nil, fmt.Errorf("membercli: open devinfo removal PR: %w", err)
				}
				devChange.PR = &pr
			}
		}
	}

	res := &RemoveMemberResult{
		Member:             deactRes.Member,
		HandoverID:         deactRes.HandoverID,
		Handover:           hnd,
		RevokedDevices:     deactRes.RevokedDevices,
		RevokedTokens:      revokedTokens,
		RevocationDuration: revocationDur,
		TailscaleDiff:      tsDiff,
		GitHubPlan:         ghPlan,
		DevinfoChange:      devChange,
	}
	res.ChecklistCard = BuildRemoveChecklistCard(feishu.NormalizeLocale(in.Locale), *res)

	if s.deps.Audit != nil {
		details := map[string]any{
			"handover_id":     deactRes.HandoverID,
			"revoked_devices": deactRes.RevokedDevices,
			"devinfo_pr_open": devChange != nil && devChange.PR != nil,
		}
		if devChange != nil {
			details["rotation_count"] = len(devChange.RotationList)
		}
		_ = s.deps.Audit.Record(ctx, in.ActorID, AuditActionCLIRemoveMember, in.MemberID, details)
	}
	return res, nil
}

func buildRecipientPRBody(action string, m identity.Member, ch *DevinfoRecipientChange) string {
	var b strings.Builder
	fmt.Fprintf(&b, "## Devinfo recipient %s: `%s`\n\n", action, ch.RecipientName)
	fmt.Fprintf(&b, "- Member: %s (`%s`)\n", m.Name, m.ID)
	fmt.Fprintf(&b, "- Key fingerprint: `%s`\n\n", ch.AgeKeyMasked)
	b.WriteString("### `sops updatekeys` plan\n```sh\n")
	for _, cmd := range ch.UpdateKeys.Commands {
		b.WriteString(cmd + "\n")
	}
	b.WriteString("```\n")
	if len(ch.RotationList) > 0 {
		b.WriteString("\n### Secrets to rotate\n")
		for _, r := range ch.RotationList {
			fmt.Fprintf(&b, "- [%s] `%s` (`%s`, path `%s`, owner `%s`)\n", r.Priority, r.CredentialID, r.Kind, r.Path, r.Owner)
		}
	}
	return b.String()
}

func hasReleaseManagerRole(roles []members.RoleGrantSpec) bool {
	for _, r := range roles {
		if r.Role == identity.RoleReleaseManager {
			return true
		}
	}
	return false
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

func slugify(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var out strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			out.WriteRune(r)
		} else if out.Len() > 0 {
			out.WriteByte('-')
		}
	}
	res := strings.Trim(out.String(), "-")
	if res == "" {
		return "member"
	}
	return res
}
