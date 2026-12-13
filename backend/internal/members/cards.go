package members

import (
	"fmt"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/identity"
)

// DeepLinkConfig configures native (`guildhall://`) and H5 links embedded in Feishu cards.
type DeepLinkConfig struct {
	// HubOrigin is the hub's Tailscale HTTPS base URL (e.g. "https://hub.tailnet.ts.net").
	HubOrigin string
	// AppsDownloadURL optionally overrides the "Get the apps" download URL.
	AppsDownloadURL string
}

func (d DeepLinkConfig) multiURL(nativePath, h5Path string) map[string]any {
	native := "guildhall://" + strings.TrimLeft(nativePath, "/")
	h5 := "/" + strings.TrimLeft(h5Path, "/")
	if base := strings.TrimRight(strings.TrimSpace(d.HubOrigin), "/"); base != "" {
		h5 = base + h5
	}
	return map[string]any{
		"url":         h5,
		"pc_url":      native,
		"ios_url":     native,
		"android_url": native,
	}
}

// InviteCardData populates the bilingual V6-3 `member.invite.card` (WP-181 step 2, Dev Plan §13).
type InviteCardData struct {
	AdminName string
	Roles     []string
	Projects  []string
	Resent    bool // when true, renders the updated "Invite resent" state for a superseded card
}

// BuildInviteCard constructs the bilingual Feishu interactive card (`member.invite.card`) sent
// when an admin provisions a new member. It always includes both the exact EN and ZH WP-181 invite
// messages alongside the "Open Guild Hall" action button, ordered with the recipient's locale first.
func BuildInviteCard(locale string, links DeepLinkConfig, d InviteCardData) map[string]any {
	loc := identity.NormalizeLocale(locale)
	if d.Resent {
		headerTitle := "Invite resent · 邀请已重新发送"
		body := "Invite resent.\n邀请已重新发送。"
		if loc == "zh-Hans" {
			headerTitle = "邀请已重新发送 · Invite resent"
			body = "邀请已重新发送。\nInvite resent."
		}
		return buildFeishuCard("grey", headerTitle, []map[string]any{
			cardMarkdown(body),
		})
	}

	adminName := strings.TrimSpace(d.AdminName)
	if adminName == "" {
		adminName = "Admin"
	}

	msgEN := fmt.Sprintf("You have been added to Guild Hall by %s. Open Guild Hall to sign in.", adminName)
	msgZH := fmt.Sprintf("%s 已将你加入 Guild Hall。请打开 Guild Hall 登录。", adminName)

	headerTitle := "You have been added to Guild Hall · 你已被加入 Guild Hall"
	body := msgEN + "\n\n" + msgZH
	openLabel := "Open Guild Hall"
	appsLabel := "Get the apps"
	privacyLabel := "Read what Guild Hall records"
	rolesLabel := "Roles / 角色"
	projectsLabel := "Projects / 项目"
	noneText := "None / 无"
	if loc == "zh-Hans" {
		headerTitle = "你已被加入 Guild Hall · You have been added to Guild Hall"
		body = msgZH + "\n\n" + msgEN
		openLabel = "打开 Guild Hall (Open Guild Hall)"
		appsLabel = "下载应用 (Get the apps)"
		privacyLabel = "查看记录内容 (Privacy)"
		rolesLabel = "角色 / Roles"
		projectsLabel = "项目 / Projects"
		noneText = "无 / None"
	}

	rolesText := noneText
	if len(d.Roles) > 0 {
		rolesText = strings.Join(d.Roles, ", ")
	}
	projectsText := noneText
	if len(d.Projects) > 0 {
		projectsText = strings.Join(d.Projects, ", ")
	}

	appsURLMap := links.multiURL("download", "download")
	if dl := strings.TrimSpace(links.AppsDownloadURL); dl != "" {
		appsURLMap = map[string]any{
			"url":         dl,
			"pc_url":      dl,
			"ios_url":     dl,
			"android_url": dl,
		}
	}

	elems := []map[string]any{
		cardMarkdown(body),
		cardFields([][2]string{
			{rolesLabel, rolesText},
			{projectsLabel, projectsText},
		}),
		cardActions(
			cardURLButton(openLabel, "primary", links.multiURL("signin", "app/signin")),
			cardURLButton(appsLabel, "default", appsURLMap),
			cardURLButton(privacyLabel, "default", links.multiURL("privacy", "app/privacy")),
		),
	}
	return buildFeishuCard("indigo", headerTitle, elems)
}

// OwnershipTransferCardData populates the bilingual V6-3 ownership transfer DM card
// (WP-181 step 6, Master Plan C7, Dev Plan §13).
type OwnershipTransferCardData struct {
	TransferID string
	FromName   string
	ExpiresAt  time.Time
}

// BuildOwnershipTransferCard constructs the bilingual Feishu interactive card sent to the target
// super_admin when the hub owner initiates a 24-hour ownership transfer. Acceptance happens only in
// the Guild Hall app ("Open in Guild Hall"), never via a Feishu Approve button.
func BuildOwnershipTransferCard(locale string, links DeepLinkConfig, d OwnershipTransferCardData) map[string]any {
	loc := identity.NormalizeLocale(locale)
	fromName := strings.TrimSpace(d.FromName)
	if fromName == "" {
		fromName = "Hub Owner"
	}

	msgEN := fmt.Sprintf("%s wants to make you the owner of this hub. Accept within 24 hours in Guild Hall.", fromName)
	msgZH := fmt.Sprintf("%s 希望将本中枢的所有者身份转给你，请在 24 小时内在 Guild Hall 中接受。", fromName)

	expiresStr := d.ExpiresAt.UTC().Format("2006-01-02 15:04 UTC")
	headerTitle := "Ownership transfer waiting for you · 所有权转移等待你确认"
	body := msgEN + "\n\n" + msgZH
	expiresLabel := "Accept before / 截止时间"
	openLabel := "Open in Guild Hall"
	if loc == "zh-Hans" {
		headerTitle = "所有权转移等待你确认 · Ownership transfer waiting for you"
		body = msgZH + "\n\n" + msgEN
		expiresLabel = "截止时间 / Accept before"
		openLabel = "在 Guild Hall 中打开 (Open in Guild Hall)"
	}

	elems := []map[string]any{
		cardMarkdown(body),
		cardFields([][2]string{
			{expiresLabel, expiresStr},
		}),
		cardActions(
			cardURLButton(openLabel, "primary",
				links.multiURL("admin/ownership/"+d.TransferID, "app/admin/ownership/"+d.TransferID)),
		),
	}
	return buildFeishuCard("orange", headerTitle, elems)
}

func buildFeishuCard(template, title string, elements []map[string]any) map[string]any {
	return map[string]any{
		"config": map[string]any{
			"wide_screen_mode": true,
			"update_multi":     true,
		},
		"header": map[string]any{
			"template": template,
			"title": map[string]any{
				"tag":     "plain_text",
				"content": title,
			},
		},
		"elements": elements,
	}
}

func cardMarkdown(text string) map[string]any {
	return map[string]any{
		"tag":     "markdown",
		"content": text,
	}
}

func cardFields(pairs [][2]string) map[string]any {
	fields := make([]map[string]any, 0, len(pairs))
	for _, p := range pairs {
		fields = append(fields, map[string]any{
			"is_short": true,
			"text": map[string]any{
				"tag":     "lark_md",
				"content": fmt.Sprintf("**%s**\n%s", p[0], p[1]),
			},
		})
	}
	return map[string]any{
		"tag":    "div",
		"fields": fields,
	}
}

func cardActions(buttons ...map[string]any) map[string]any {
	return map[string]any{
		"tag":     "action",
		"actions": buttons,
	}
}

func cardURLButton(label, style string, multiURL map[string]any) map[string]any {
	return map[string]any{
		"tag":  "button",
		"type": style,
		"text": map[string]any{
			"tag":     "plain_text",
			"content": label,
		},
		"multi_url": multiURL,
	}
}
