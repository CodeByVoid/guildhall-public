package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// OutboxMessagePayload is the JSON payload executed by the outbox executor for
// outbox.KindFeishuMessagePost (including V6 notice=1 alert/invite/on-duty DM cards).
type OutboxMessagePayload struct {
	ReceiveIDType string `json:"receive_id_type,omitempty"`
	ReceiveID     string `json:"receive_id,omitempty"`
	MsgType       string `json:"msg_type,omitempty"` // "text" | "interactive"
	Text          string `json:"text,omitempty"`
	Content       string `json:"content,omitempty"`
	Card          *Card  `json:"card,omitempty"`
	AlertID       string `json:"alert_id,omitempty"` // registers delivered card copy with CardThrottler
	Locale        Locale `json:"locale,omitempty"`
}

// OutboxCardUpdatePayload is the JSON payload executed by outbox.KindFeishuCardUpdate.
type OutboxCardUpdatePayload struct {
	MessageID string `json:"message_id"`
	Card      Card   `json:"card"`
	Terminal  bool   `json:"terminal,omitempty"`
	Bypass    bool   `json:"bypass_throttle,omitempty"`
}

// OutboxApprovalPayload is the JSON payload executed by outbox.KindFeishuApprovalRequest.
// Field names match internal/relay/messages.go (`approval_id`, `category`, `thread_id`,
// `message_id`, `deadline`) and extend cleanly for release approvals (`kind`, `job_id`).
type OutboxApprovalPayload struct {
	ApprovalID      string       `json:"approval_id"`
	Kind            ApprovalKind `json:"kind,omitempty"`
	Category        string       `json:"category"`
	ThreadID        string       `json:"thread_id,omitempty"`
	MessageID       string       `json:"message_id,omitempty"`
	JobID           string       `json:"job_id,omitempty"`
	Deadline        int64        `json:"deadline,omitempty"` // ms UTC
	RequesterOpenID string       `json:"requester_open_id,omitempty"`
	RequesterName   string       `json:"requester_name,omitempty"`
	ApproverOpenIDs []string     `json:"approver_open_ids,omitempty"`
	Title           string       `json:"title,omitempty"`
	Summary         string       `json:"summary,omitempty"`
	FormJSON        string       `json:"form_json,omitempty"`
	CardMessageID   string       `json:"card_message_id,omitempty"`
	CardLocale      Locale       `json:"card_locale,omitempty"`
}

// RegisterOutboxExecutors binds Feishu executors onto reg for:
//   - outbox.KindFeishuMessagePost
//   - outbox.KindFeishuCardUpdate
//   - outbox.KindFeishuApprovalRequest
func (c *Connector) RegisterOutboxExecutors(reg *outbox.Registry) error {
	if reg == nil {
		return errInvalidArg("outbox registry must not be nil")
	}
	if err := reg.RegisterExecutor(outbox.KindFeishuMessagePost, outbox.ExecutorFunc(c.executeMessagePost)); err != nil {
		return err
	}
	if err := reg.RegisterExecutor(outbox.KindFeishuCardUpdate, outbox.ExecutorFunc(c.executeCardUpdate)); err != nil {
		return err
	}
	if err := reg.RegisterExecutor(outbox.KindFeishuApprovalRequest, outbox.ExecutorFunc(c.executeApprovalRequest)); err != nil {
		return err
	}
	return nil
}

func (c *Connector) executeMessagePost(ctx context.Context, req outbox.ExecRequest) (outbox.ExecResult, error) {
	var p OutboxMessagePayload
	if err := json.Unmarshal(req.Payload, &p); err != nil {
		return outbox.ExecResult{}, &outbox.PermanentError{Err: fmt.Errorf("feishu: decode outbox message payload: %w", err)}
	}
	recvType, recvID := resolveTargetReceiver(p.ReceiveIDType, p.ReceiveID, req.SideEffect.Target)
	if recvID == "" {
		return outbox.ExecResult{}, &outbox.PermanentError{Err: errInvalidArg("feishu message target receive_id is empty")}
	}

	var (
		resp SendMessageResponse
		err  error
	)
	switch {
	case p.Card != nil:
		resp, err = c.Client.SendCard(ctx, recvType, recvID, *p.Card, req.IdempotencyKey)
	case strings.EqualFold(p.MsgType, "text") || (p.MsgType == "" && p.Text != "" && p.Content == ""):
		resp, err = c.Client.SendTextMessage(ctx, recvType, recvID, p.Text, req.IdempotencyKey)
	default:
		msgType := p.MsgType
		if msgType == "" {
			msgType = "interactive"
		}
		resp, err = c.Client.SendMessage(ctx, SendMessageRequest{
			ReceiveIDType: recvType,
			ReceiveID:     recvID,
			MsgType:       msgType,
			Content:       p.Content,
			UUID:          req.IdempotencyKey,
		})
	}
	if err != nil {
		return outbox.ExecResult{}, err
	}

	if p.AlertID != "" && resp.MessageID != "" && c.Throttler != nil {
		c.Throttler.TrackAlertCard(p.AlertID, resp.MessageID, p.Locale)
	}
	return outbox.ExecResult{Summary: "message_id:" + resp.MessageID}, nil
}

func (c *Connector) executeCardUpdate(ctx context.Context, req outbox.ExecRequest) (outbox.ExecResult, error) {
	var p OutboxCardUpdatePayload
	if err := json.Unmarshal(req.Payload, &p); err != nil {
		return outbox.ExecResult{}, &outbox.PermanentError{Err: fmt.Errorf("feishu: decode outbox card update payload: %w", err)}
	}
	if strings.TrimSpace(p.MessageID) == "" {
		return outbox.ExecResult{}, &outbox.PermanentError{Err: errInvalidArg("message_id is required for feishu.card.update")}
	}
	if !p.Bypass && c.Throttler != nil {
		if err := c.Throttler.Schedule(ctx, p.MessageID, p.Card, p.Terminal); err != nil {
			return outbox.ExecResult{}, err
		}
	} else {
		if err := c.Client.UpdateCard(ctx, p.MessageID, p.Card); err != nil {
			return outbox.ExecResult{}, err
		}
	}
	return outbox.ExecResult{Summary: "card_updated:" + p.MessageID}, nil
}

func (c *Connector) executeApprovalRequest(ctx context.Context, req outbox.ExecRequest) (outbox.ExecResult, error) {
	var p OutboxApprovalPayload
	if err := json.Unmarshal(req.Payload, &p); err != nil {
		return outbox.ExecResult{}, &outbox.PermanentError{Err: fmt.Errorf("feishu: decode outbox approval payload: %w", err)}
	}
	var deadline time.Time
	if p.Deadline > 0 {
		deadline = time.UnixMilli(p.Deadline).UTC()
	}
	originID := firstNonEmpty(p.JobID, p.MessageID, req.SideEffect.OriginID)
	rec, err := c.Approvals.SubmitApproval(ctx, SubmitApprovalRequest{
		ApprovalID:      p.ApprovalID,
		Kind:            p.Kind,
		Category:        p.Category,
		OriginID:        originID,
		ThreadID:        firstNonEmpty(p.ThreadID, req.SideEffect.ThreadID),
		JobID:           p.JobID,
		RequesterOpenID: p.RequesterOpenID,
		RequesterName:   p.RequesterName,
		ApproverOpenIDs: p.ApproverOpenIDs,
		Title:           p.Title,
		Summary:         p.Summary,
		FormJSON:        p.FormJSON,
		Deadline:        deadline,
		CardMessageID:   p.CardMessageID,
		CardLocale:      p.CardLocale,
		UUID:            req.IdempotencyKey,
	})
	if err != nil {
		return outbox.ExecResult{}, err
	}
	return outbox.ExecResult{Summary: "instance_code:" + rec.InstanceCode}, nil
}

// PlanNoticeCardIntent plans a V6 non-blocking (`notice=1`) Feishu DM card intent (alert, invite,
// on-duty, handover, ownership transfer, or two-person notice) into eng inside caller's writer tx
// (Master Plan C19, C25).
func PlanNoticeCardIntent(
	ctx context.Context,
	eng *outbox.Engine,
	w *store.Writer,
	originKind, originID, initiatorID, openID, alertID string,
	locale Locale,
	card Card,
	idemKey string,
) (outbox.SideEffect, error) {
	payload, err := json.Marshal(OutboxMessagePayload{
		ReceiveIDType: "open_id",
		ReceiveID:     openID,
		MsgType:       "interactive",
		Card:          &card,
		AlertID:       alertID,
		Locale:        NormalizeLocale(string(locale)),
	})
	if err != nil {
		return outbox.SideEffect{}, fmt.Errorf("feishu: marshal notice card intent: %w", err)
	}
	return eng.Plan(ctx, w, outbox.PlanRequest{
		OriginKind:  originKind,
		OriginID:    originID,
		InitiatorID: initiatorID,
		Kind:        outbox.KindFeishuMessagePost,
		Target:      "user:" + openID,
		IdemKey:     idemKey,
		Payload:     payload,
		Notice:      true,
	})
}

// PlanCardIntent plans an ordered (non-notice) Feishu interactive card post to a chat or user.
func PlanCardIntent(
	ctx context.Context,
	eng *outbox.Engine,
	w *store.Writer,
	originKind, originID, threadID, initiatorID, receiveIDType, receiveID string,
	card Card,
	idemKey string,
) (outbox.SideEffect, error) {
	targetPrefix := "chat:"
	if receiveIDType == "open_id" || receiveIDType == "union_id" || receiveIDType == "user_id" {
		targetPrefix = "user:"
	}
	payload, err := json.Marshal(OutboxMessagePayload{
		ReceiveIDType: receiveIDType,
		ReceiveID:     receiveID,
		MsgType:       "interactive",
		Card:          &card,
	})
	if err != nil {
		return outbox.SideEffect{}, fmt.Errorf("feishu: marshal card intent: %w", err)
	}
	return eng.Plan(ctx, w, outbox.PlanRequest{
		OriginKind:  originKind,
		OriginID:    originID,
		ThreadID:    threadID,
		InitiatorID: initiatorID,
		Kind:        outbox.KindFeishuMessagePost,
		Target:      targetPrefix + receiveID,
		IdemKey:     idemKey,
		Payload:     payload,
	})
}

// PlanCardUpdateIntent plans a Feishu in-place card update intent into eng.
func PlanCardUpdateIntent(
	ctx context.Context,
	eng *outbox.Engine,
	w *store.Writer,
	originKind, originID, threadID, initiatorID, messageID string,
	card Card,
	terminal, notice bool,
	idemKey string,
) (outbox.SideEffect, error) {
	payload, err := json.Marshal(OutboxCardUpdatePayload{
		MessageID: messageID,
		Card:      card,
		Terminal:  terminal,
	})
	if err != nil {
		return outbox.SideEffect{}, fmt.Errorf("feishu: marshal card update intent: %w", err)
	}
	return eng.Plan(ctx, w, outbox.PlanRequest{
		OriginKind:  originKind,
		OriginID:    originID,
		ThreadID:    threadID,
		InitiatorID: initiatorID,
		Kind:        outbox.KindFeishuCardUpdate,
		Target:      "card:" + messageID,
		IdemKey:     idemKey,
		Payload:     payload,
		Notice:      notice,
	})
}

// SendInviteCard sends a V6-3 provisioning invite DM card to openID and tracks delivery time for
// C25's once-per-hour resend limit (`feishu.invite_resend_min_interval_min = 60`).
func (c *Connector) SendInviteCard(ctx context.Context, memberID, openID string, locale Locale, data InviteCardData, uuid string) (SendMessageResponse, error) {
	data.Resent = false
	card := RenderInviteCard(locale, c.Links, data)
	resp, err := c.Client.SendCard(ctx, "open_id", openID, card, uuid)
	if err != nil {
		return SendMessageResponse{}, err
	}
	c.inviteMu.Lock()
	c.inviteLastSent[memberID] = c.now().UTC()
	if resp.MessageID != "" {
		c.inviteLastMsgID[memberID] = resp.MessageID
	}
	c.inviteMu.Unlock()
	return resp, nil
}

// ResendInviteCard enforces C25's 60-minute minimum resend interval per member, updates the prior
// invite card in place to "Invite resent" / "邀请已重新发送" (Dev Plan §13), and sends a fresh card.
func (c *Connector) ResendInviteCard(ctx context.Context, memberID, openID string, locale Locale, data InviteCardData, uuid string) (SendMessageResponse, error) {
	now := c.now().UTC()
	c.inviteMu.Lock()
	lastSent, hasPrev := c.inviteLastSent[memberID]
	prevMsgID := c.inviteLastMsgID[memberID]
	c.inviteMu.Unlock()

	if hasPrev && now.Sub(lastSent) < c.inviteResendWait {
		return SendMessageResponse{}, ErrInviteResendTooSoon
	}
	if prevMsgID != "" {
		resentCard := RenderInviteCard(locale, c.Links, InviteCardData{Resent: true})
		_ = c.Client.UpdateCard(ctx, prevMsgID, resentCard)
	}
	return c.SendInviteCard(ctx, memberID, openID, locale, data, uuid)
}

func resolveTargetReceiver(recvType, recvID, target string) (string, string) {
	recvType = strings.TrimSpace(recvType)
	recvID = strings.TrimSpace(recvID)
	if recvID != "" {
		if recvType == "" {
			recvType = "open_id"
		}
		return recvType, recvID
	}
	target = strings.TrimSpace(target)
	switch {
	case strings.HasPrefix(target, "user:"):
		return "open_id", strings.TrimPrefix(target, "user:")
	case strings.HasPrefix(target, "chat:"):
		return "chat_id", strings.TrimPrefix(target, "chat:")
	default:
		if recvType == "" {
			recvType = "open_id"
		}
		return recvType, target
	}
}
