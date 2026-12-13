package release

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// QuarterlyAccessReviewReport captures the non-secret access inventory posted on the first Monday
// of January, April, July, and October at 10:00 hub local time (Master Plan Part 22.13, WP-122 step 3).
type QuarterlyAccessReviewReport struct {
	Quarter           string                   `json:"quarter"` // e.g. "2027-Q1"
	GeneratedAt       int64                    `json:"generated_at"`
	AgeRecipients     []QuarterlyRecipientItem `json:"age_recipients"`
	ReleaseManagers   []QuarterlyMemberItem    `json:"release_managers"`
	DeveloperAccounts []QuarterlyAccountItem   `json:"developer_accounts"`
	OpenChecklists    []QuarterlyChecklistItem `json:"open_checklists"`
	GitHostAccess     GitHostAccessSummary     `json:"git_host_access"`
	RecipientIDs      []string                 `json:"recipient_ids"`
	SideEffectIDs     []string                 `json:"side_effect_ids,omitempty"`
}

// QuarterlyRecipientItem summarizes one public age recipient in keys/recipients.yaml.
type QuarterlyRecipientItem struct {
	Name   string `json:"name"`
	Role   string `json:"role"`
	Member string `json:"member,omitempty"`
}

// QuarterlyMemberItem summarizes one active Guild Hall release_manager holder.
type QuarterlyMemberItem struct {
	MemberID    string `json:"member_id"`
	Name        string `json:"name"`
	GitHubLogin string `json:"github_login,omitempty"`
}

// QuarterlyAccountItem summarizes one developer_account row and its confirmation state.
type QuarterlyAccountItem struct {
	Platform    string `json:"platform"`
	AccountKey  string `json:"account_key"`
	Status      string `json:"status"`
	ConfirmedAt *int64 `json:"confirmed_at,omitempty"`
}

// QuarterlyChecklistItem summarizes one open guided checklist run.
type QuarterlyChecklistItem struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	Subject   string `json:"subject"`
	StartedAt int64  `json:"started_at"`
}

// RunQuarterlyAccessReview compiles the quarterly signing access review inventory and plans a
// Feishu interactive review card to the hub owner (and every active super_admin) through
// `outbox.Engine` (Master Plan Part 22.13, WP-122 step 3). Zero model calls.
func (s *Service) RunQuarterlyAccessReview(ctx context.Context) (*QuarterlyAccessReviewReport, error) {
	now := s.now().In(s.loc)
	nowMs := now.UTC().UnixMilli()
	quarter := formatQuarter(now)

	report := &QuarterlyAccessReviewReport{
		Quarter:     quarter,
		GeneratedAt: nowMs,
	}

	// 1. Age recipients from pinned devinfo keys/recipients.yaml (public keys/names only).
	if s.devinfoSource != nil {
		if recs, err := s.devinfoSource.ReadRecipientsRegistry(ctx); err == nil && recs != nil {
			for _, r := range recs.Recipients {
				report.AgeRecipients = append(report.AgeRecipients, QuarterlyRecipientItem{
					Name:   r.Name,
					Role:   r.Role,
					Member: r.Member,
				})
			}
		}
	}

	// 2. Active Guild Hall release_manager grants via policy.Engine (never raw SQL on role_grant!).
	rmIDs, err := s.roles.ListActiveReleaseManagerIDs(ctx)
	if err != nil {
		return nil, fmt.Errorf("release: list release managers for quarterly review: %w", err)
	}
	var rmLogins []string
	for _, id := range rmIDs {
		mc, _ := s.members.GetMember(ctx, id)
		report.ReleaseManagers = append(report.ReleaseManagers, QuarterlyMemberItem{
			MemberID:    id,
			Name:        nonEmpty(mc.Name, id),
			GitHubLogin: mc.GitHubLogin,
		})
		if strings.TrimSpace(mc.GitHubLogin) != "" {
			rmLogins = append(rmLogins, strings.TrimSpace(mc.GitHubLogin))
		}
	}

	// 3. Developer accounts with status & confirmation timestamps.
	if s.devAccounts != nil {
		if accts, aerr := s.devAccounts.ListDeveloperAccounts(ctx); aerr == nil {
			for _, a := range accts {
				report.DeveloperAccounts = append(report.DeveloperAccounts, QuarterlyAccountItem{
					Platform:    a.Platform,
					AccountKey:  a.AccountKey,
					Status:      a.Status,
					ConfirmedAt: a.ConfirmedAt,
				})
			}
		}
	}

	// 4. Open guided checklists (status = 'running').
	_ = s.store.Read(ctx, func(r *store.Reader) error {
		rows, qerr := r.QueryContext(ctx, `
			SELECT id, kind, subject, started_at
			FROM checklist_run
			WHERE status = 'running'
			ORDER BY started_at ASC`)
		if qerr != nil {
			return qerr
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var it QuarterlyChecklistItem
			if serr := rows.Scan(&it.ID, &it.Kind, &it.Subject, &it.StartedAt); serr != nil {
				return serr
			}
			report.OpenChecklists = append(report.OpenChecklists, it)
		}
		return rows.Err()
	})

	// 5. Devinfo Git host access (or "Not verifiable on this host").
	if s.gitHostAccess != nil {
		if gh, gerr := s.gitHostAccess.InspectDevinfoAccess(ctx, rmLogins); gerr == nil {
			report.GitHostAccess = gh
		} else {
			report.GitHostAccess = GitHostAccessSummary{
				Verifiable: false,
				Note:       "Not verifiable on this host",
			}
		}
	} else {
		report.GitHostAccess = GitHostAccessSummary{
			Verifiable: false,
			Note:       "Not verifiable on this host",
		}
	}

	// 6. Resolve recipients: hub owner + every active super_admin (deduplicated, owner first).
	ownerID, superAdminIDs, err := s.roles.ListActiveSuperAdminAndOwnerIDs(ctx)
	if err != nil {
		return nil, fmt.Errorf("release: resolve quarterly review recipients: %w", err)
	}
	recipientSet := make([]string, 0, len(superAdminIDs)+1)
	if ownerID != "" {
		recipientSet = append(recipientSet, ownerID)
	}
	for _, saID := range superAdminIDs {
		if !slices.Contains(recipientSet, saID) {
			recipientSet = append(recipientSet, saID)
		}
	}
	report.RecipientIDs = recipientSet

	contacts := make([]MemberContact, 0, len(recipientSet))
	for _, id := range recipientSet {
		mc, _ := s.members.GetMember(ctx, id)
		contacts = append(contacts, mc)
	}

	// 7. Plan quarterly access review card via outbox.Engine + audit signing.quarterly_review_sent.
	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if s.outbox != nil {
			for _, mc := range contacts {
				if strings.TrimSpace(mc.FeishuOpenID) == "" {
					continue
				}
				loc := mc.Language
				if loc == "" {
					loc = s.defaultLocale
				}
				card := RenderQuarterlyAccessReviewCard(loc, s.feishuLinks, report)
				idemKey := fmt.Sprintf("quarterly_access_review:%s:%s", quarter, mc.MemberID)
				se, perr := s.planFeishuCardTx(ctx, w, "scheduler", "quarterly_access_review:"+quarter, "", "system",
					"open_id", mc.FeishuOpenID, true, card, idemKey)
				if perr != nil {
					return perr
				}
				report.SideEffectIDs = append(report.SideEffectIDs, se.ID)
			}
		}

		if s.audit != nil {
			if _, aerr := s.audit.AppendTx(ctx, w, audit.Entry{
				Actor:  "system",
				Action: AuditActionQuarterlyReviewSent,
				Target: quarter,
				Details: map[string]any{
					"quarter":            quarter,
					"age_recipients":     len(report.AgeRecipients),
					"release_managers":   len(report.ReleaseManagers),
					"developer_accounts": len(report.DeveloperAccounts),
					"open_checklists":    len(report.OpenChecklists),
					"recipients":         report.RecipientIDs,
					"drift_lines":        report.GitHostAccess.DriftLines,
				},
				At: nowMs,
			}); aerr != nil {
				return fmt.Errorf("release: audit quarterly review: %w", aerr)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return report, nil
}

// MarkQuarterlyReviewReviewed records the hub owner or super_admin's "Reviewed" acknowledgement
// on a quarterly access review card in the hash-chained audit log (Master Plan Part 22.13).
func (s *Service) MarkQuarterlyReviewReviewed(ctx context.Context, actorID, quarter, note string) error {
	actor, err := s.roles.LoadActor(ctx, actorID)
	if err != nil {
		return wrapWireError(ErrPermissionDenied, "caller could not be loaded", err)
	}
	isSuperAdmin := false
	for _, g := range actor.Roles {
		if g.Role == "super_admin" && g.Scope == "all" {
			isSuperAdmin = true
			break
		}
	}
	if !actor.IsOwner && !isSuperAdmin {
		return wrapWireError(ErrPermissionDenied, "only the hub owner or a super_admin may mark a quarterly access review as reviewed", nil)
	}
	if s.audit != nil {
		_, err = s.audit.Append(ctx, audit.Entry{
			Actor:  actorID,
			Action: AuditActionQuarterlyReviewDone,
			Target: nonEmpty(quarter, formatQuarter(s.now().In(s.loc))),
			Details: map[string]any{
				"quarter": quarter,
				"note":    strings.TrimSpace(note),
			},
			At: s.now().UTC().UnixMilli(),
		})
		return err
	}
	return nil
}

// RenderQuarterlyAccessReviewCard builds a valid bilingual Feishu interactive card for the
// quarterly access review sent to the hub owner & super_admins (Master Plan Part 22.13).
func RenderQuarterlyAccessReviewCard(locale feishu.Locale, links feishu.DeepLinkConfig, r *QuarterlyAccessReviewReport) feishu.Card {
	loc := feishu.NormalizeLocale(string(locale))
	title := fmt.Sprintf("Quarterly signing access review (%s)", r.Quarter)
	reviewedLabel := "Reviewed"
	openLabel := "Open Developer info and signing"
	if loc == feishu.LocaleZhHans {
		title = fmt.Sprintf("季度签名权限复核（%s）", r.Quarter)
		reviewedLabel = "已复核"
		openLabel = "打开开发者信息与签名"
	}

	rmNames := make([]string, 0, len(r.ReleaseManagers))
	for _, rm := range r.ReleaseManagers {
		rmNames = append(rmNames, rm.Name)
	}
	sort.Strings(rmNames)
	rmText := "None"
	if len(rmNames) > 0 {
		rmText = strings.Join(rmNames, ", ")
	}

	recNames := make([]string, 0, len(r.AgeRecipients))
	for _, rec := range r.AgeRecipients {
		recNames = append(recNames, fmt.Sprintf("%s (%s)", rec.Name, rec.Role))
	}
	recText := "None"
	if len(recNames) > 0 {
		recText = strings.Join(recNames, ", ")
	}

	acctLines := make([]string, 0, len(r.DeveloperAccounts))
	for _, a := range r.DeveloperAccounts {
		acctLines = append(acctLines, fmt.Sprintf("%s:%s (%s)", a.Platform, a.AccountKey, a.Status))
	}
	acctText := "None"
	if len(acctLines) > 0 {
		acctText = strings.Join(acctLines, ", ")
	}

	gitText := r.GitHostAccess.Note
	if r.GitHostAccess.Verifiable {
		gitText = fmt.Sprintf("Collaborators: %d", len(r.GitHostAccess.Collaborators))
		if len(r.GitHostAccess.DriftLines) > 0 {
			gitText += " · Drift: " + strings.Join(r.GitHostAccess.DriftLines, "; ")
		}
	}
	if gitText == "" {
		gitText = "Not verifiable on this host"
	}

	scheme := strings.TrimSpace(links.NativeScheme)
	if scheme == "" {
		scheme = "guildhall"
	}
	nativeURL := scheme + "://admin/people/signing"
	h5URL := nativeURL
	if base := strings.TrimRight(strings.TrimSpace(links.H5BaseURL), "/"); base != "" {
		h5URL = base + "/app/admin/signing"
	}

	elems := []map[string]any{
		{
			"tag": "div",
			"text": map[string]any{
				"tag": "lark_md",
				"content": fmt.Sprintf(
					"**Release managers:** %s\n**Devinfo age recipients:** %s\n**Developer accounts:** %s\n**Open checklists:** %d\n**Devinfo Git host:** %s",
					rmText, recText, acctText, len(r.OpenChecklists), gitText,
				),
			},
		},
		{
			"tag": "action",
			"actions": []map[string]any{
				{
					"tag":  "button",
					"type": "primary",
					"text": map[string]any{"tag": "plain_text", "content": reviewedLabel},
					"value": map[string]any{
						"action":  "quarterly_review.reviewed",
						"quarter": r.Quarter,
					},
				},
				{
					"tag":  "button",
					"type": "default",
					"text": map[string]any{"tag": "plain_text", "content": openLabel},
					"multi_url": map[string]any{
						"url":         h5URL,
						"pc_url":      nativeURL,
						"ios_url":     nativeURL,
						"android_url": nativeURL,
					},
				},
			},
		},
	}

	return feishu.Card{
		Config: feishu.CardConfig{
			WideScreenMode: true,
			UpdateMulti:    true,
		},
		Header: feishu.CardHeader{
			Template: "blue",
			Title: feishu.CardTextElem{
				Tag:     "plain_text",
				Content: title,
			},
		},
		Elements: elems,
	}
}

func formatQuarter(t time.Time) string {
	q := ((int(t.Month()) - 1) / 3) + 1
	return fmt.Sprintf("%04d-Q%d", t.Year(), q)
}
