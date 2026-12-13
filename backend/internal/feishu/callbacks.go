package feishu

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

const maxCallbackBodyBytes = 1 << 20

// CardCallbackConfig configures CardCallbackHandler.
type CardCallbackConfig struct {
	VerificationToken string
	EncryptKey        secrets.Secret
	DeepLinks         DeepLinkConfig
	Members           MemberResolver
	AlertAcker        AlertAcker
	Throttler         *CardThrottler
	Filter            *OutputFilter
	Audit             AuditSink
	Logger            *slog.Logger
	Now               func() time.Time
}

// CardActionEvent represents a parsed Feishu v2 `card.action.trigger` callback payload.
type CardActionEvent struct {
	EventID       string
	Token         string
	OpenID        string
	UnionID       string
	OpenMessageID string
	ActionTag     string
	ActionValue   map[string]any
}

// CardCallbackToast is returned to Feishu to show an immediate toast on the user's card.
type CardCallbackToast struct {
	Type    string `json:"type"` // success | info | warning | error
	Content string `json:"content"`
}

// CardCallbackCard wraps a raw updated interactive card in Feishu's v2 callback response schema.
type CardCallbackCard struct {
	Type string         `json:"type"` // "raw"
	Data map[string]any `json:"data"`
}

// CardCallbackResponse is the Feishu v2 response returned from `card.action.trigger`.
type CardCallbackResponse struct {
	Challenge string             `json:"challenge,omitempty"`
	Toast     *CardCallbackToast `json:"toast,omitempty"`
	Card      *CardCallbackCard  `json:"card,omitempty"`
}

// CardCallbackHandler verifies and dispatches Feishu interactive card callbacks (`card.action.trigger`),
// including V6 `alert.ack` (WP-110 step 7, WP-182, Dev Plan §13, Master Plan C25 & C34).
type CardCallbackHandler struct {
	verifyToken string
	encryptKey  secrets.Secret
	links       DeepLinkConfig
	members     MemberResolver
	alertAcker  AlertAcker
	throttler   *CardThrottler
	filter      *OutputFilter
	audit       AuditSink
	logger      *slog.Logger
	now         func() time.Time
}

// NewCardCallbackHandler constructs a CardCallbackHandler.
func NewCardCallbackHandler(cfg CardCallbackConfig) *CardCallbackHandler {
	flt := cfg.Filter
	if flt == nil {
		flt = defaultFilter
	}
	aud := cfg.Audit
	if aud == nil {
		aud = nopAuditSink{}
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &CardCallbackHandler{
		verifyToken: strings.TrimSpace(cfg.VerificationToken),
		encryptKey:  secrets.NewSecretBytes(cfg.EncryptKey.Bytes()),
		links:       cfg.DeepLinks,
		members:     cfg.Members,
		alertAcker:  cfg.AlertAcker,
		throttler:   cfg.Throttler,
		filter:      flt,
		audit:       aud,
		logger:      logger,
		now:         nowFn,
	}
}

// ServeHTTP handles Feishu HTTP card-callback POST requests (including URL verification challenges
// and v2 `card.action.trigger` callbacks from testkit.FakeFeishu.TriggerCardAction).
func (h *CardCallbackHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxCallbackBodyBytes))
	if err != nil {
		http.Error(w, "read body failed", http.StatusBadRequest)
		return
	}
	if err := h.VerifySignature(
		r.Header.Get("X-Lark-Request-Timestamp"),
		r.Header.Get("X-Lark-Request-Nonce"),
		r.Header.Get("X-Lark-Signature"),
		raw,
	); err != nil {
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}

	// Support Feishu URL verification challenge handshake.
	var challengeReq struct {
		Type      string `json:"type"`
		Challenge string `json:"challenge"`
		Token     string `json:"token"`
	}
	if err := json.Unmarshal(raw, &challengeReq); err == nil && challengeReq.Type == "url_verification" {
		if err := h.VerifyToken(challengeReq.Token); err != nil {
			http.Error(w, "invalid token", http.StatusUnauthorized)
			return
		}
		writeCallbackJSON(w, http.StatusOK, CardCallbackResponse{Challenge: challengeReq.Challenge})
		return
	}

	act, err := ParseCardActionEnvelope(raw)
	if err != nil {
		http.Error(w, "invalid card callback payload", http.StatusBadRequest)
		return
	}
	if err := h.VerifyToken(act.Token); err != nil {
		http.Error(w, "invalid token", http.StatusUnauthorized)
		return
	}

	resp, err := h.HandleAction(r.Context(), act)
	if err != nil {
		h.logger.Warn("feishu card callback error", "event_id", act.EventID, "error", err)
		writeCallbackJSON(w, http.StatusInternalServerError, map[string]any{"error": "callback failed"})
		return
	}
	writeCallbackJSON(w, http.StatusOK, resp)
}

// VerifyToken checks the callback verification token when configured.
func (h *CardCallbackHandler) VerifyToken(token string) error {
	if h.verifyToken == "" {
		return nil
	}
	if subtle.ConstantTimeCompare([]byte(h.verifyToken), []byte(strings.TrimSpace(token))) != 1 {
		return ErrInvalidSignature
	}
	return nil
}

// VerifySignature verifies Feishu's X-Lark-Signature (SHA-256 of timestamp+nonce+encryptKey+body)
// when an EncryptKey is configured.
func (h *CardCallbackHandler) VerifySignature(timestamp, nonce, sig string, body []byte) error {
	if h.encryptKey.IsEmpty() {
		return nil
	}
	if timestamp == "" || nonce == "" || sig == "" {
		return ErrInvalidSignature
	}
	expected := ComputeCallbackSignature(timestamp, nonce, h.encryptKey.Value(), body)
	if subtle.ConstantTimeCompare([]byte(strings.ToLower(expected)), []byte(strings.ToLower(strings.TrimSpace(sig)))) != 1 {
		return ErrInvalidSignature
	}
	return nil
}

// ComputeCallbackSignature computes Feishu's standard SHA-256 callback signature.
func ComputeCallbackSignature(timestamp, nonce, encryptKey string, body []byte) string {
	sum := sha256.New()
	_, _ = sum.Write([]byte(timestamp))
	_, _ = sum.Write([]byte(nonce))
	_, _ = sum.Write([]byte(encryptKey))
	_, _ = sum.Write(body)
	return hex.EncodeToString(sum.Sum(nil))
}

// ParseCardActionEnvelope parses a Feishu v2 `card.action.trigger` JSON envelope.
func ParseCardActionEnvelope(raw []byte) (CardActionEvent, error) {
	var env struct {
		Schema string `json:"schema"`
		Header struct {
			EventID   string `json:"event_id"`
			EventType string `json:"event_type"`
			Token     string `json:"token"`
		} `json:"header"`
		Event struct {
			Operator struct {
				OpenID  string `json:"open_id"`
				UnionID string `json:"union_id"`
			} `json:"operator"`
			Token  string `json:"token"`
			Action struct {
				Tag   string         `json:"tag"`
				Value map[string]any `json:"value"`
			} `json:"action"`
			Context struct {
				OpenMessageID string `json:"open_message_id"`
			} `json:"context"`
		} `json:"event"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return CardActionEvent{}, fmt.Errorf("feishu: decode card action envelope: %w", err)
	}
	tok := env.Header.Token
	if tok == "" {
		tok = env.Event.Token
	}
	return CardActionEvent{
		EventID:       env.Header.EventID,
		Token:         tok,
		OpenID:        env.Event.Operator.OpenID,
		UnionID:       env.Event.Operator.UnionID,
		OpenMessageID: env.Event.Context.OpenMessageID,
		ActionTag:     env.Event.Action.Tag,
		ActionValue:   env.Event.Action.Value,
	}, nil
}

// HandleAction executes a parsed Feishu card callback (from HTTP webhook or long connection).
func (h *CardCallbackHandler) HandleAction(ctx context.Context, act CardActionEvent) (CardCallbackResponse, error) {
	actionName, _ := act.ActionValue["action"].(string)
	switch strings.TrimSpace(actionName) {
	case "alert.ack":
		return h.handleAlertAck(ctx, act)
	default:
		return CardCallbackResponse{}, nil
	}
}

func (h *CardCallbackHandler) handleAlertAck(ctx context.Context, act CardActionEvent) (CardCallbackResponse, error) {
	alertID, _ := act.ActionValue["alert_id"].(string)
	alertID = strings.TrimSpace(alertID)
	if alertID == "" {
		return CardCallbackResponse{}, errInvalidArg("alert_id missing in alert.ack callback")
	}

	// Resolve clicking Feishu user to a Guild Hall member.
	locale := LocaleZhHans
	var member MemberIdentity
	var found bool
	if h.members != nil {
		var err error
		member, found, err = h.members.ResolveByFeishuID(ctx, act.OpenID, act.UnionID)
		if err != nil {
			return CardCallbackResponse{}, fmt.Errorf("feishu: resolve member for alert.ack: %w", err)
		}
		if found {
			locale = NormalizeLocale(string(member.Locale))
		}
	}

	if !found || !member.Active {
		_ = h.audit.Record(ctx, AuditEvent{
			Actor:  fallbackActor(member.MemberID, act.OpenID),
			Action: "alert.ack_refused",
			Target: alertID,
			Details: map[string]any{
				"client":  "feishu",
				"open_id": act.OpenID,
				"reason":  "unmapped_or_inactive_member",
			},
		})
		return CardCallbackResponse{
			Toast: &CardCallbackToast{
				Type:    "error",
				Content: msg(locale, "alert.toast.notAllowed"),
			},
		}, nil
	}

	if h.alertAcker == nil {
		return CardCallbackResponse{}, errInvalidArg("alert acker is not configured")
	}

	updated, err := h.alertAcker.AckAlert(ctx, alertID, member.MemberID)
	if err != nil {
		if errors.Is(err, ErrCallbackUnauthorized) {
			_ = h.audit.Record(ctx, AuditEvent{
				Actor:  member.MemberID,
				Action: "alert.ack_refused",
				Target: alertID,
				Details: map[string]any{
					"client": "feishu",
					"reason": "not_allowed",
				},
			})
			return CardCallbackResponse{
				Toast: &CardCallbackToast{
					Type:    "error",
					Content: msg(locale, "alert.toast.notAllowed"),
				},
			}, nil
		}
		if errors.Is(err, ErrNotFound) {
			return CardCallbackResponse{
				Toast: &CardCallbackToast{
					Type:    "info",
					Content: msg(locale, "alert.toast.gone"),
				},
			}, nil
		}
		return CardCallbackResponse{}, err
	}

	if updated.AlertID == "" {
		updated.AlertID = alertID
	}
	if updated.AckedByID == "" {
		updated.AckedByID = member.MemberID
	}
	if updated.AckedByName == "" {
		updated.AckedByName = member.Name
	}
	if updated.AckedAt.IsZero() {
		updated.AckedAt = h.now().UTC()
	}

	_ = h.audit.Record(ctx, AuditEvent{
		Actor:  member.MemberID,
		Action: "alert.acked",
		Target: alertID,
		Details: map[string]any{
			"client":          "feishu",
			"open_message_id": act.OpenMessageID,
		},
	})

	// Update every tracked copy of this alert (plus the clicked card itself) via the 3 s throttler.
	if h.throttler != nil {
		if act.OpenMessageID != "" {
			h.throttler.TrackAlertCard(alertID, act.OpenMessageID, locale)
		}
		if err := h.throttler.UpdateAlertCards(ctx, h.links, updated, true); err != nil {
			h.logger.Warn("feishu alert card in-place update failed", "alert_id", alertID, "error", err)
		}
	}

	// Return the filtered updated card directly in the callback response as well.
	rendered := RenderAlertCard(locale, h.links, updated)
	rawCard, err := rendered.MarshalFilteredJSON(h.filter)
	if err != nil {
		return CardCallbackResponse{}, err
	}
	var cardMap map[string]any
	_ = json.Unmarshal(rawCard, &cardMap)

	return CardCallbackResponse{
		Toast: &CardCallbackToast{
			Type:    "success",
			Content: msg(locale, "alert.toast.acked"),
		},
		Card: &CardCallbackCard{
			Type: "raw",
			Data: cardMap,
		},
	}, nil
}

func fallbackActor(memberID, openID string) string {
	if memberID != "" {
		return memberID
	}
	if openID != "" {
		return "feishu:" + openID
	}
	return "feishu:unknown"
}

func writeCallbackJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
