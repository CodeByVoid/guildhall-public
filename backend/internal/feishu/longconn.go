package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

const (
	// DefaultReconnectInitial is C25's initial exponential reconnect delay (1 s).
	DefaultReconnectInitial = 1 * time.Second
	// DefaultReconnectMax is C25's reconnect back-off ceiling (60 s).
	DefaultReconnectMax = 60 * time.Second
	// DefaultConnDownAlertAfter triggers the C25 `feishu_conn_down` critical alert hook after 5 min.
	DefaultConnDownAlertAfter = 5 * time.Minute

	maxWSEventBytes = 4 << 20
)

var reFeishuMentionTag = regexp.MustCompile(`@_user_\d+\s*`)

// EventStream represents one active Feishu long-connection session (WebSocket or test transport).
type EventStream interface {
	ReadFrame(ctx context.Context) ([]byte, error)
	WriteFrame(ctx context.Context, payload []byte) error
	Close() error
}

// EventStreamDialer establishes a new long-connection EventStream.
type EventStreamDialer interface {
	Dial(ctx context.Context, wsURL string) (EventStream, error)
}

// EventStreamDialerFunc adapts a function onto EventStreamDialer.
type EventStreamDialerFunc func(ctx context.Context, wsURL string) (EventStream, error)

func (f EventStreamDialerFunc) Dial(ctx context.Context, wsURL string) (EventStream, error) {
	return f(ctx, wsURL)
}

type websocketDialer struct{}

func (websocketDialer) Dial(ctx context.Context, wsURL string) (EventStream, error) {
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(maxWSEventBytes)
	return &wsEventStream{conn: conn}, nil
}

type wsEventStream struct {
	conn *websocket.Conn
}

func (s *wsEventStream) ReadFrame(ctx context.Context) ([]byte, error) {
	_, data, err := s.conn.Read(ctx)
	return data, err
}

func (s *wsEventStream) WriteFrame(ctx context.Context, payload []byte) error {
	return s.conn.Write(ctx, websocket.MessageText, payload)
}

func (s *wsEventStream) Close() error {
	return s.conn.Close(websocket.StatusNormalClosure, "closing")
}

// LongConnConfig configures LongConnConsumer.
type LongConnConfig struct {
	Client             *Client
	WSURL              string // optional direct WebSocket URL; if empty, fetched via Client.FetchWSEndpoint
	Dialer             EventStreamDialer
	Deduper            EventDeduper
	Members            MemberResolver
	Topics             TopicMapper
	Relay              ThreadRelay
	Callbacks          *CardCallbackHandler
	Approvals          *ApprovalManager
	BaseChanges        BaseChangeHandler
	Metrics            Metrics
	Logger             *slog.Logger
	Now                func() time.Time
	Sleep              func(ctx context.Context, d time.Duration) error
	InitialBackoff     time.Duration // default 1 s
	MaxBackoff         time.Duration // default 60 s
	ConnDownAlertAfter time.Duration // default 5 min
	OnConnDown         func(ctx context.Context, downFor time.Duration)
	OnConnUp           func(ctx context.Context)
}

// LongConnConsumer maintains a single Feishu long-connection event stream per app with
// exponential reconnect back-off capped at 60 s, 24-hour event-ID deduplication, and dispatch to
// Guild Hall's thread relay, card callback handler, approval watcher, and Base sync handler (C25).
type LongConnConsumer struct {
	client             *Client
	wsURL              string
	dialer             EventStreamDialer
	deduper            EventDeduper
	members            MemberResolver
	topics             TopicMapper
	relay              ThreadRelay
	callbacks          *CardCallbackHandler
	approvals          *ApprovalManager
	baseChanges        BaseChangeHandler
	metrics            Metrics
	logger             *slog.Logger
	now                func() time.Time
	sleep              func(ctx context.Context, d time.Duration) error
	initialBackoff     time.Duration
	maxBackoff         time.Duration
	connDownAlertAfter time.Duration
	onConnDown         func(ctx context.Context, downFor time.Duration)
	onConnUp           func(ctx context.Context)

	mu        sync.Mutex
	connected bool
}

// NewLongConnConsumer constructs a LongConnConsumer.
func NewLongConnConsumer(cfg LongConnConfig) *LongConnConsumer {
	dialer := cfg.Dialer
	if dialer == nil {
		dialer = websocketDialer{}
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	sleepFn := cfg.Sleep
	if sleepFn == nil {
		sleepFn = sleepContext
	}
	deduper := cfg.Deduper
	if deduper == nil {
		deduper = NewMemoryDeduper(DefaultEventDedupeTTL, DefaultEventDedupeMaxEntries, nowFn)
	}
	met := cfg.Metrics
	if met == nil {
		met = nopMetrics{}
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	initBackoff := cfg.InitialBackoff
	if initBackoff <= 0 {
		initBackoff = DefaultReconnectInitial
	}
	maxBackoff := cfg.MaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = DefaultReconnectMax
	}
	if initBackoff > maxBackoff {
		initBackoff = maxBackoff
	}
	downAfter := cfg.ConnDownAlertAfter
	if downAfter <= 0 {
		downAfter = DefaultConnDownAlertAfter
	}
	return &LongConnConsumer{
		client:             cfg.Client,
		wsURL:              strings.TrimSpace(cfg.WSURL),
		dialer:             dialer,
		deduper:            deduper,
		members:            cfg.Members,
		topics:             cfg.Topics,
		relay:              cfg.Relay,
		callbacks:          cfg.Callbacks,
		approvals:          cfg.Approvals,
		baseChanges:        cfg.BaseChanges,
		metrics:            met,
		logger:             logger,
		now:                nowFn,
		sleep:              sleepFn,
		initialBackoff:     initBackoff,
		maxBackoff:         maxBackoff,
		connDownAlertAfter: downAfter,
		onConnDown:         cfg.OnConnDown,
		onConnUp:           cfg.OnConnUp,
	}
}

// Connected reports whether the consumer currently holds an active long connection.
func (c *LongConnConsumer) Connected() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.connected
}

// NextBackoff returns the exponential reconnect delay for consecutiveFailureCount (1-based),
// capped strictly at MaxBackoff (default 60 s): 1s, 2s, 4s, 8s, 16s, 32s, 60s, 60s...
func (c *LongConnConsumer) NextBackoff(consecutiveFailures int) time.Duration {
	if consecutiveFailures <= 1 {
		return c.initialBackoff
	}
	d := c.initialBackoff
	for i := 1; i < consecutiveFailures; i++ {
		if d >= c.maxBackoff/2 {
			return c.maxBackoff
		}
		d *= 2
	}
	if d > c.maxBackoff {
		return c.maxBackoff
	}
	return d
}

// Run connects to Feishu and processes incoming events until ctx is canceled.
// Reconnects automatically on drops using exponential back-off capped at MaxBackoff (60 s).
func (c *LongConnConsumer) Run(ctx context.Context) error {
	failures := 0
	var downSince time.Time
	downAlerted := false

	for {
		if err := ctx.Err(); err != nil {
			c.setConnected(false)
			return err
		}

		wsURL, err := c.resolveWSURL(ctx)
		if err != nil {
			if ctx.Err() != nil {
				c.setConnected(false)
				return ctx.Err()
			}
			failures++
			downSince, downAlerted = c.recordDown(ctx, downSince, downAlerted)
			delay := c.NextBackoff(failures)
			c.logger.Warn("feishu long-connection endpoint lookup failed; backing off",
				"failures", failures, "backoff", delay, "error", err)
			if serr := c.sleep(ctx, delay); serr != nil {
				return serr
			}
			continue
		}

		stream, err := c.dialer.Dial(ctx, wsURL)
		if err != nil {
			if ctx.Err() != nil {
				c.setConnected(false)
				return ctx.Err()
			}
			failures++
			downSince, downAlerted = c.recordDown(ctx, downSince, downAlerted)
			delay := c.NextBackoff(failures)
			c.logger.Warn("feishu long-connection dial failed; backing off",
				"failures", failures, "backoff", delay, "error", err)
			if serr := c.sleep(ctx, delay); serr != nil {
				return serr
			}
			continue
		}

		// Connected: reset failure back-off and clear any down state.
		failures = 0
		if !downSince.IsZero() && c.onConnUp != nil {
			c.onConnUp(ctx)
		}
		downSince = time.Time{}
		downAlerted = false
		c.setConnected(true)

		readErr := c.consumeStream(ctx, stream)
		_ = stream.Close()
		c.setConnected(false)

		if ctx.Err() != nil {
			return ctx.Err()
		}
		failures++
		downSince, downAlerted = c.recordDown(ctx, downSince, downAlerted)
		delay := c.NextBackoff(failures)
		c.logger.Warn("feishu long-connection dropped; reconnecting",
			"failures", failures, "backoff", delay, "error", readErr)
		if serr := c.sleep(ctx, delay); serr != nil {
			return serr
		}
	}
}

func (c *LongConnConsumer) resolveWSURL(ctx context.Context) (string, error) {
	if c.wsURL != "" {
		return c.wsURL, nil
	}
	if c.client == nil {
		return "", errInvalidArg("either WSURL or Client is required for long-connection consumer")
	}
	info, err := c.client.FetchWSEndpoint(ctx)
	if err != nil {
		return "", err
	}
	return info.URL, nil
}

func (c *LongConnConsumer) setConnected(up bool) {
	c.mu.Lock()
	c.connected = up
	c.mu.Unlock()
	c.metrics.SetConnUp(up)
}

func (c *LongConnConsumer) recordDown(ctx context.Context, downSince time.Time, alerted bool) (time.Time, bool) {
	now := c.now()
	if downSince.IsZero() {
		downSince = now
	}
	if !alerted && c.onConnDown != nil && now.Sub(downSince) >= c.connDownAlertAfter {
		alerted = true
		c.onConnDown(ctx, now.Sub(downSince))
	}
	return downSince, alerted
}

type wsAckFrame struct {
	Type     string `json:"type"`
	EventID  string `json:"event_id,omitempty"`
	Status   int    `json:"status"`
	Response any    `json:"response,omitempty"`
}

func (c *LongConnConsumer) consumeStream(ctx context.Context, stream EventStream) error {
	for {
		raw, err := stream.ReadFrame(ctx)
		if err != nil {
			return err
		}
		if len(raw) == 0 {
			continue
		}
		respPayload, eventID, handleErr := c.HandleEventPayload(ctx, raw)
		if handleErr != nil {
			c.logger.Warn("feishu event processing failed (not acknowledging event_id)",
				"event_id", eventID, "error", handleErr)
			// Do not ack / mark seen so Feishu can redeliver after transient store failure (C25).
			_ = stream.WriteFrame(ctx, mustMarshal(wsAckFrame{
				Type:    "nack",
				EventID: eventID,
				Status:  500,
			}))
			continue
		}
		if eventID != "" {
			ack := wsAckFrame{
				Type:     "ack",
				EventID:  eventID,
				Status:   200,
				Response: respPayload,
			}
			if werr := stream.WriteFrame(ctx, mustMarshal(ack)); werr != nil {
				return werr
			}
		}
	}
}

// HandleEventPayload parses, deduplicates, and dispatches one Feishu v2 event JSON frame.
// Returns an optional response payload (used for `card.action.trigger`), the extracted event_id,
// and any processing error. Events are marked seen strictly AFTER handler success (C25).
func (c *LongConnConsumer) HandleEventPayload(ctx context.Context, raw []byte) (any, string, error) {
	var env struct {
		Schema string `json:"schema"`
		Type   string `json:"type"` // optional ping/pong control frames
		Header struct {
			EventID    string `json:"event_id"`
			EventType  string `json:"event_type"`
			CreateTime string `json:"create_time"`
			Token      string `json:"token"`
			AppID      string `json:"app_id"`
		} `json:"header"`
		Event json.RawMessage `json:"event"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, "", fmt.Errorf("feishu: decode event frame: %w", err)
	}
	if env.Type == "ping" {
		return map[string]string{"type": "pong"}, "", nil
	}
	eventID := strings.TrimSpace(env.Header.EventID)
	eventType := strings.TrimSpace(env.Header.EventType)
	if eventType == "" {
		return nil, eventID, nil
	}

	if eventID != "" && c.deduper != nil {
		seen, err := c.deduper.Seen(ctx, eventID)
		if err != nil {
			return nil, eventID, fmt.Errorf("feishu: dedupe check %s: %w", eventID, err)
		}
		if seen {
			return nil, eventID, nil
		}
	}

	var respPayload any
	var err error
	switch eventType {
	case "im.message.receive_v1":
		err = c.handleIMMessage(ctx, env.Event)
	case "card.action.trigger":
		if c.callbacks != nil {
			act, perr := ParseCardActionEnvelope(raw)
			if perr != nil {
				return nil, eventID, perr
			}
			if verr := c.callbacks.VerifyToken(act.Token); verr != nil {
				return nil, eventID, verr
			}
			respPayload, err = c.callbacks.HandleAction(ctx, act)
		}
	case "approval_instance", "approval.instance.status_changed_v4":
		if c.approvals != nil {
			err = c.handleApprovalEvent(ctx, env.Event)
		}
	case "drive.file.bitable_record_changed_v1":
		if c.baseChanges != nil {
			err = c.handleBaseChange(ctx, eventID, env.Event)
		}
	default:
		// Unknown event types are safely ignored and marked seen.
	}

	if err != nil {
		return nil, eventID, err
	}
	if eventID != "" && c.deduper != nil {
		if merr := c.deduper.MarkSeen(ctx, eventID); merr != nil {
			return respPayload, eventID, fmt.Errorf("feishu: dedupe mark %s: %w", eventID, merr)
		}
	}
	return respPayload, eventID, nil
}

func (c *LongConnConsumer) handleIMMessage(ctx context.Context, rawEvent json.RawMessage) error {
	var ev struct {
		Sender struct {
			SenderID struct {
				OpenID  string `json:"open_id"`
				UnionID string `json:"union_id"`
			} `json:"sender_id"`
			SenderType string `json:"sender_type"`
		} `json:"sender"`
		Message struct {
			MessageID   string `json:"message_id"`
			RootID      string `json:"root_id"`
			ParentID    string `json:"parent_id"`
			ThreadID    string `json:"thread_id"`
			ChatID      string `json:"chat_id"`
			ChatType    string `json:"chat_type"`
			MessageType string `json:"message_type"`
			Content     string `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal(rawEvent, &ev); err != nil {
		return fmt.Errorf("feishu: decode im.message.receive_v1: %w", err)
	}
	// Ignore bot-originated messages to prevent echo loops.
	if strings.EqualFold(ev.Sender.SenderType, "app") || strings.EqualFold(ev.Sender.SenderType, "bot") {
		return nil
	}
	if c.members == nil || c.topics == nil || c.relay == nil {
		return nil
	}

	member, found, err := c.members.ResolveByFeishuID(ctx, ev.Sender.SenderID.OpenID, ev.Sender.SenderID.UnionID)
	if err != nil {
		return fmt.Errorf("feishu: resolve member for message: %w", err)
	}
	if !found || !member.Active {
		c.logger.Info("ignoring Feishu bot message from unmapped or inactive user",
			"open_id", ev.Sender.SenderID.OpenID)
		return nil
	}

	topicID := firstNonEmpty(ev.Message.ThreadID, ev.Message.RootID, ev.Message.ParentID)
	binding, mapped, err := c.topics.ResolveThread(ctx, ev.Message.ChatID, topicID)
	if err != nil {
		return fmt.Errorf("feishu: resolve topic mapping: %w", err)
	}
	if !mapped {
		return nil
	}
	if binding.IsPrivate {
		// C34 hard rule: private threads are never mirrored or relayed through Feishu.
		return nil
	}

	text := extractMessageText(ev.Message.MessageType, ev.Message.Content)
	if strings.TrimSpace(text) == "" {
		return nil
	}

	return c.relay.RelayMessage(ctx, RelayMessageInput{
		ThreadID:        binding.ThreadID,
		ProjectID:       binding.ProjectID,
		MemberID:        member.MemberID,
		ClientMsgID:     "feishu:" + ev.Message.MessageID,
		Text:            text,
		FeishuChatID:    ev.Message.ChatID,
		FeishuTopicID:   topicID,
		FeishuMessageID: ev.Message.MessageID,
	})
}

func (c *LongConnConsumer) handleApprovalEvent(ctx context.Context, rawEvent json.RawMessage) error {
	var ev struct {
		InstanceCode   string `json:"instance_code"`
		ApprovalCode   string `json:"approval_code"`
		Status         string `json:"status"`
		ApproverOpenID string `json:"open_id"`
		OperateOpenID  string `json:"operate_open_id"`
		Comment        string `json:"comment"`
		OperateTimeMs  int64  `json:"operate_time"`
	}
	if err := json.Unmarshal(rawEvent, &ev); err != nil {
		return fmt.Errorf("feishu: decode approval_instance event: %w", err)
	}
	approver := firstNonEmpty(ev.OperateOpenID, ev.ApproverOpenID)
	var at time.Time
	if ev.OperateTimeMs > 0 {
		at = time.UnixMilli(ev.OperateTimeMs).UTC()
	}
	return c.approvals.HandleApprovalEvent(ctx, ApprovalStatusEvent{
		InstanceCode:   ev.InstanceCode,
		ApprovalCode:   ev.ApprovalCode,
		Status:         ev.Status,
		ApproverOpenID: approver,
		Note:           ev.Comment,
		ResolvedAt:     at,
	})
}

func (c *LongConnConsumer) handleBaseChange(ctx context.Context, eventID string, rawEvent json.RawMessage) error {
	var ev struct {
		FileToken  string `json:"file_token"`
		TableID    string `json:"table_id"`
		ActionList []struct {
			RecordID string `json:"record_id"`
			Action   string `json:"action"`
		} `json:"action_list"`
	}
	if err := json.Unmarshal(rawEvent, &ev); err != nil {
		return fmt.Errorf("feishu: decode bitable_record_changed event: %w", err)
	}
	if len(ev.ActionList) == 0 {
		return c.baseChanges.OnBaseRecordChanged(ctx, BaseRecordChangedEvent{
			EventID:  eventID,
			AppToken: ev.FileToken,
			TableID:  ev.TableID,
			RawEvent: append([]byte(nil), rawEvent...),
		})
	}
	for _, act := range ev.ActionList {
		if err := c.baseChanges.OnBaseRecordChanged(ctx, BaseRecordChangedEvent{
			EventID:  eventID,
			AppToken: ev.FileToken,
			TableID:  ev.TableID,
			RecordID: act.RecordID,
			Action:   act.Action,
			RawEvent: append([]byte(nil), rawEvent...),
		}); err != nil {
			return err
		}
	}
	return nil
}

func extractMessageText(msgType, rawContent string) string {
	rawContent = strings.TrimSpace(rawContent)
	if rawContent == "" {
		return ""
	}
	switch strings.ToLower(strings.TrimSpace(msgType)) {
	case "", "text":
		var body struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal([]byte(rawContent), &body); err == nil {
			return strings.TrimSpace(reFeishuMentionTag.ReplaceAllString(body.Text, ""))
		}
		return strings.TrimSpace(reFeishuMentionTag.ReplaceAllString(rawContent, ""))
	default:
		return ""
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func mustMarshal(v any) []byte {
	raw, err := json.Marshal(v)
	if err != nil {
		return []byte("{}")
	}
	return raw
}

// ErrUnexpectedEOF is exported for test stream implementations.
var ErrUnexpectedEOF = errors.New("feishu: unexpected end of event stream")
