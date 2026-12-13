package privacy

import (
	"context"
	"strings"

	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// Exact bilingual bot-card prompts for unacknowledged members messaging via Feishu
// (Dev Plan §22 WP-185 step 2, R22, R38).
const (
	FeishuPrivacyPromptEN = "Open Guild Hall to read the privacy notice first."
	FeishuPrivacyPromptZH = "请先打开 Guild Hall 阅读隐私说明。"
)

// FeishuPrivacyPromptText returns the exact localized bot prompt for locale (`en` or `zh-Hans`,
// normalizing legacy `zh-CN` to `zh-Hans` per R22).
func FeishuPrivacyPromptText(locale string) string {
	if feishu.NormalizeLocale(locale) == feishu.LocaleEN {
		return FeishuPrivacyPromptEN
	}
	return FeishuPrivacyPromptZH
}

// FeishuPrivacyCard returns the canonical bilingual Feishu interactive bot card sent when an
// unacknowledged member sends a message via Feishu (WP-185 step 2, C34).
//
// Per C34 & R38, this card NEVER contains an acknowledge or decline action button: the member
// must open Guild Hall to read and acknowledge the privacy notice in-app.
func FeishuPrivacyCard(locale string) feishu.Card {
	return FeishuPrivacyCardWithLinks(locale, feishu.DeepLinkConfig{})
}

// FeishuPrivacyCardWithLinks returns the bilingual Feishu privacy-gate bot card using links for
// its "Open in Guild Hall" deep-link button.
func FeishuPrivacyCardWithLinks(locale string, links feishu.DeepLinkConfig) feishu.Card {
	loc := feishu.NormalizeLocale(locale)
	title := "请先阅读隐私说明"
	prompt := FeishuPrivacyPromptZH
	btnLabel := "在百工坊中打开"
	footer := "需要连接公司 Tailscale 网络"
	if loc == feishu.LocaleEN {
		title = "Privacy notice required"
		prompt = FeishuPrivacyPromptEN
		btnLabel = "Open in Guild Hall"
		footer = "Requires company Tailscale network"
	}

	scheme := strings.TrimSpace(links.NativeScheme)
	if scheme == "" {
		scheme = "guildhall"
	}
	nativeURL := scheme + "://privacy"
	h5URL := nativeURL
	if base := strings.TrimRight(strings.TrimSpace(links.H5BaseURL), "/"); base != "" {
		h5URL = base + "/app/privacy"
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
		Elements: []map[string]any{
			{
				"tag": "div",
				"text": map[string]any{
					"tag":     "lark_md",
					"content": prompt,
				},
			},
			{
				"tag": "action",
				"actions": []map[string]any{
					{
						"tag":  "button",
						"type": "primary",
						"text": map[string]any{
							"tag":     "plain_text",
							"content": btnLabel,
						},
						"multi_url": map[string]any{
							"url":         h5URL,
							"pc_url":      nativeURL,
							"ios_url":     nativeURL,
							"android_url": nativeURL,
						},
					},
				},
			},
			{
				"tag": "note",
				"elements": []map[string]any{
					{
						"tag":     "plain_text",
						"content": footer,
					},
				},
			},
		},
	}
}

// CheckFeishuMember checks whether memberID is blocked from sending Feishu messages until they
// acknowledge the current privacy notice. When blocked is true, card is the localized bot card to
// reply with (rendered in locale, falling back to member.language / zh-Hans).
func (s *Service) CheckFeishuMember(ctx context.Context, memberID, locale string) (blocked bool, card *feishu.Card, err error) {
	needs, err := s.NeedsPrivacyAck(ctx, memberID)
	if err != nil {
		return false, nil, err
	}
	if !needs {
		return false, nil, nil
	}
	if strings.TrimSpace(locale) == "" {
		locale = s.lookupMemberLocale(ctx, memberID)
	}
	c := FeishuPrivacyCardWithLinks(locale, s.deepLinks)
	return true, &c, nil
}

func (s *Service) lookupMemberLocale(ctx context.Context, memberID string) string {
	memberID = strings.TrimSpace(memberID)
	if memberID == "" {
		return string(feishu.LocaleZhHans)
	}
	var lang string
	err := s.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `SELECT language FROM member WHERE id = ?`, memberID).Scan(&lang)
	})
	if err != nil || strings.TrimSpace(lang) == "" {
		return string(feishu.LocaleZhHans)
	}
	return string(feishu.NormalizeLocale(lang))
}

// FeishuCardSender sends the privacy-gate bot card back to an unacknowledged Feishu sender.
type FeishuCardSender interface {
	SendPrivacyCard(ctx context.Context, msg feishu.RelayMessageInput, card feishu.Card) error
}

// FeishuCardSenderFunc adapts a function onto FeishuCardSender.
type FeishuCardSenderFunc func(ctx context.Context, msg feishu.RelayMessageInput, card feishu.Card) error

// SendPrivacyCard implements FeishuCardSender.
func (f FeishuCardSenderFunc) SendPrivacyCard(ctx context.Context, msg feishu.RelayMessageInput, card feishu.Card) error {
	return f(ctx, msg, card)
}

// FeishuRelayGuard wraps a feishu.ThreadRelay so inbound Feishu messages from members who have not
// acknowledged the current privacy notice are refused before reaching the thread relay, replying
// with the bilingual Feishu privacy bot card (WP-185 step 2).
type FeishuRelayGuard struct {
	svc    *Service
	next   feishu.ThreadRelay
	sender FeishuCardSender
}

// Compile-time check: *FeishuRelayGuard implements feishu.ThreadRelay.
var _ feishu.ThreadRelay = (*FeishuRelayGuard)(nil)

// NewFeishuRelayGuard wraps next with the privacy notice gate. When sender is non-nil, blocked
// messages receive the localized FeishuPrivacyCard via sender and RelayMessage returns nil (so
// Feishu's long-connection consumer acknowledges the event without looping retries). When sender
// is nil, RelayMessage returns ErrPrivacyAckRequired directly.
func NewFeishuRelayGuard(svc *Service, next feishu.ThreadRelay, sender FeishuCardSender) *FeishuRelayGuard {
	return &FeishuRelayGuard{
		svc:    svc,
		next:   next,
		sender: sender,
	}
}

// RelayMessage implements feishu.ThreadRelay.
func (g *FeishuRelayGuard) RelayMessage(ctx context.Context, in feishu.RelayMessageInput) error {
	if g.svc != nil {
		blocked, card, err := g.svc.CheckFeishuMember(ctx, in.MemberID, "")
		if err != nil {
			return err
		}
		if blocked {
			if g.sender != nil && card != nil {
				return g.sender.SendPrivacyCard(ctx, in, *card)
			}
			return newError(ErrPrivacyAckRequired, FeishuPrivacyPromptEN, nil)
		}
	}
	if g.next == nil {
		return nil
	}
	return g.next.RelayMessage(ctx, in)
}
