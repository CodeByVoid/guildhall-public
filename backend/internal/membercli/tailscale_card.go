package membercli

import (
	"fmt"
	"strings"

	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
)

// BuildTailscaleACLDiff produces the tailnet ACL diff and admin commands for tag:guildhall-member.
func BuildTailscaleACLDiff(action, tailnetUser string) TailscaleACLDiff {
	user := strings.TrimSpace(tailnetUser)
	if user == "" {
		user = "<tailnet-user>"
	}
	if action == "add" {
		return TailscaleACLDiff{
			Action: "add",
			Tag:    TailscaleMemberTag,
			User:   user,
			DiffLines: []string{
				"  \"tagOwners\": {",
				fmt.Sprintf("+   \"%s\": [\"%s\"]", TailscaleMemberTag, user),
				"  }",
			},
			Commands: []string{
				fmt.Sprintf("# Tailscale Admin › Access Controls: add %s to %s and approve device", user, TailscaleMemberTag),
			},
		}
	}
	return TailscaleACLDiff{
		Action: "remove",
		Tag:    TailscaleMemberTag,
		User:   user,
		DiffLines: []string{
			"  \"tagOwners\": {",
			fmt.Sprintf("-   \"%s\": [\"%s\"]", TailscaleMemberTag, user),
			"  }",
		},
		Commands: []string{
			fmt.Sprintf("# Tailscale Admin › Machines: remove/expire all devices owned by %s", user),
			fmt.Sprintf("# Tailscale Admin › Access Controls: remove %s from %s", user, TailscaleMemberTag),
		},
	}
}

// BuildGitHubPlan generates GitHub org invite or team removal commands.
func BuildGitHubPlan(action, org, login string, teams []string) GitHubMembershipPlan {
	plan := GitHubMembershipPlan{
		Action: action,
		Org:    strings.TrimSpace(org),
		Login:  strings.TrimSpace(login),
		Teams:  append([]string(nil), teams...),
	}
	if plan.Org == "" || plan.Login == "" {
		return plan
	}
	if action == "invite" {
		plan.Commands = []string{
			fmt.Sprintf("gh api -X PUT /orgs/%s/memberships/%s -f role=member", plan.Org, plan.Login),
		}
		return plan
	}
	for _, team := range plan.Teams {
		if strings.TrimSpace(team) != "" {
			plan.Commands = append(plan.Commands,
				fmt.Sprintf("gh api -X DELETE /orgs/%s/teams/%s/memberships/%s", plan.Org, strings.TrimSpace(team), plan.Login))
		}
	}
	plan.Commands = append(plan.Commands,
		fmt.Sprintf("gh api -X DELETE /orgs/%s/memberships/%s", plan.Org, plan.Login))
	return plan
}

// BuildAddChecklistCard renders a bilingual onboarding checklist card (pure JSON structure).
func BuildAddChecklistCard(locale feishu.Locale, res AddMemberResult) map[string]any {
	loc := feishu.NormalizeLocale(string(locale))
	title := fmt.Sprintf("Member onboarding checklist · %s (%s)", res.Member.Name, res.Member.ID)
	if loc == feishu.LocaleZhHans {
		title = fmt.Sprintf("成员入职检查清单 · %s（%s）", res.Member.Name, res.Member.ID)
	}
	lines := []string{
		fmt.Sprintf("- [x] ProvisionMember (`%s`, status `%s`)", res.Member.ID, res.Member.Status),
		fmt.Sprintf("- [ ] Tailscale ACL tag `%s` (`%s`)", res.TailscaleDiff.Tag, res.TailscaleDiff.User),
	}
	if len(res.GitHubPlan.Commands) > 0 {
		lines = append(lines, fmt.Sprintf("- [ ] GitHub org invite (`%s` -> `%s`)", res.GitHubPlan.Login, res.GitHubPlan.Org))
	}
	if res.DevinfoChange != nil && res.DevinfoChange.PR != nil {
		lines = append(lines, fmt.Sprintf("- [ ] Devinfo recipient PR #%d (%s)", res.DevinfoChange.PR.Number, res.DevinfoChange.PR.URL))
	}
	return map[string]any{
		"schema": "2.0",
		"header": map[string]any{
			"template": "blue",
			"title":    map[string]any{"tag": "plain_text", "content": title},
		},
		"body": map[string]any{
			"elements": []any{
				map[string]any{"tag": "markdown", "content": strings.Join(lines, "\n")},
			},
		},
		"metadata": map[string]any{
			"action":    "member_add",
			"member_id": res.Member.ID,
			"locale":    string(loc),
		},
	}
}

// BuildRemoveChecklistCard renders a bilingual offboarding checklist card (pure JSON structure).
func BuildRemoveChecklistCard(locale feishu.Locale, res RemoveMemberResult) map[string]any {
	loc := feishu.NormalizeLocale(string(locale))
	title := fmt.Sprintf("Member offboarding checklist · %s (%s)", res.Member.Name, res.Member.ID)
	if loc == feishu.LocaleZhHans {
		title = fmt.Sprintf("成员离职检查清单 · %s（%s）", res.Member.Name, res.Member.ID)
	}
	lines := []string{
		fmt.Sprintf("- [x] DeactivateMember (`%s`, revoked %d devices in %s)", res.Member.ID, res.RevokedDevices, res.RevocationDuration.Round(timeUnitMS)),
		fmt.Sprintf("- [ ] Complete handover `%s` in P19 › Handovers", res.HandoverID),
		fmt.Sprintf("- [ ] Remove Tailscale ACL `%s` for `%s`", res.TailscaleDiff.Tag, res.TailscaleDiff.User),
	}
	if len(res.GitHubPlan.Commands) > 0 {
		lines = append(lines, fmt.Sprintf("- [ ] Remove GitHub user `%s` from `%s`", res.GitHubPlan.Login, res.GitHubPlan.Org))
	}
	if res.DevinfoChange != nil {
		if res.DevinfoChange.PR != nil {
			lines = append(lines, fmt.Sprintf("- [x] Opened devinfo recipient removal PR #%d (%s)", res.DevinfoChange.PR.Number, res.DevinfoChange.PR.URL))
		}
		lines = append(lines, fmt.Sprintf("- [ ] Run `sops updatekeys` on %d encrypted file(s)", len(res.DevinfoChange.UpdateKeys.AffectedFiles)))
		lines = append(lines, fmt.Sprintf("- [ ] Rotate %d secret(s) previously readable by `%s`", len(res.DevinfoChange.RotationList), res.DevinfoChange.RecipientName))
	}
	return map[string]any{
		"schema": "2.0",
		"header": map[string]any{
			"template": "orange",
			"title":    map[string]any{"tag": "plain_text", "content": title},
		},
		"body": map[string]any{
			"elements": []any{
				map[string]any{"tag": "markdown", "content": strings.Join(lines, "\n")},
			},
		},
		"metadata": map[string]any{
			"action":      "member_remove",
			"member_id":   res.Member.ID,
			"handover_id": res.HandoverID,
			"locale":      string(loc),
		},
	}
}

const timeUnitMS = 1_000_000 // 1ms in nanoseconds for formatting without importing time here
