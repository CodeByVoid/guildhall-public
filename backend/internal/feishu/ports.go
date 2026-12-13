package feishu

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

// MemberIdentity represents a Guild Hall member resolved from a Feishu open_id or union_id.
type MemberIdentity struct {
	MemberID string
	OpenID   string
	UnionID  string
	Name     string
	Locale   Locale
	Active   bool
}

// MemberResolver maps a Feishu open_id/union_id to a Guild Hall member.
type MemberResolver interface {
	ResolveByFeishuID(ctx context.Context, openID, unionID string) (MemberIdentity, bool, error)
}

// TopicThreadBinding maps a Feishu (chat_id, topic_id/root_id) to a Guild Hall shared thread.
type TopicThreadBinding struct {
	ThreadID  string
	ProjectID string
	IsPrivate bool
}

// TopicMapper looks up which Guild Hall thread a Feishu chat/topic is bound to.
type TopicMapper interface {
	ResolveThread(ctx context.Context, chatID, topicID string) (TopicThreadBinding, bool, error)
}

// RelayMessageInput is passed to ThreadRelay when a member sends a message to the Guild Hall bot
// inside a thread-bound Feishu topic (Dev Plan §13, C25).
type RelayMessageInput struct {
	ThreadID        string
	ProjectID       string
	MemberID        string
	ClientMsgID     string
	Text            string
	FeishuChatID    string
	FeishuTopicID   string
	FeishuMessageID string
}

// ThreadRelay relays inbound Feishu bot messages into Guild Hall's thread relay as that member.
type ThreadRelay interface {
	RelayMessage(ctx context.Context, in RelayMessageInput) error
}

// AlertAcker acknowledges a Guild Hall alert on behalf of memberID (WP-110 step 7, WP-182).
// Implementations MUST verify that memberID is an active admin/super_admin or the alert's current
// routing target, returning ErrCallbackUnauthorized otherwise, or ErrNotFound if already resolved.
type AlertAcker interface {
	AckAlert(ctx context.Context, alertID, memberID string) (AlertCardData, error)
}

// ApproverDirectory lists Feishu open_ids holding a given Guild Hall role ("executive" for
// red-line approvals, "release_manager" for release approvals).
type ApproverDirectory interface {
	ListApproverOpenIDs(ctx context.Context, role string) ([]string, error)
}

// ApprovalHandler is notified once when a Feishu approval instance resolves (approved, rejected,
// cancelled, or expired) so waiting turns and Held release jobs can resume.
type ApprovalHandler interface {
	OnApprovalResolved(ctx context.Context, res ApprovalResolution) error
}

// ApprovalHandlerFunc adapts a function onto ApprovalHandler.
type ApprovalHandlerFunc func(ctx context.Context, res ApprovalResolution) error

func (f ApprovalHandlerFunc) OnApprovalResolved(ctx context.Context, res ApprovalResolution) error {
	return f(ctx, res)
}

// BaseRecordChangedEvent carries a Feishu Bitable record change event for WP-126 Feishu sync.
type BaseRecordChangedEvent struct {
	EventID  string
	AppToken string
	TableID  string
	RecordID string
	Action   string
	RawEvent []byte
}

// BaseChangeHandler receives Feishu Base table change events from the long connection.
type BaseChangeHandler interface {
	OnBaseRecordChanged(ctx context.Context, ev BaseRecordChangedEvent) error
}

// AuditEvent is one audit row recorded by the Feishu connector (never contains secret values).
type AuditEvent struct {
	Actor   string
	Action  string
	Target  string
	Details map[string]any
}

// AuditSink records Feishu connector audit events (e.g., alert.ack_refused, approval.resolved).
type AuditSink interface {
	Record(ctx context.Context, ev AuditEvent) error
}

// NewAuditSink adapts *audit.Log to AuditSink.
func NewAuditSink(log *audit.Log) AuditSink {
	if log == nil {
		return nopAuditSink{}
	}
	return auditLogAdapter{log: log}
}

type auditLogAdapter struct{ log *audit.Log }

func (a auditLogAdapter) Record(ctx context.Context, ev AuditEvent) error {
	actor := ev.Actor
	if actor == "" {
		actor = "feishu-connector"
	}
	_, err := a.log.Append(ctx, audit.Entry{
		Actor:   actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Details,
	})
	return err
}

type nopAuditSink struct{}

func (nopAuditSink) Record(context.Context, AuditEvent) error { return nil }

// ConnectorConfig configures the unified Feishu Connector facade.
type ConnectorConfig struct {
	APIBase              string
	Domain               string
	StrictChinaTenant    bool
	AppID                string
	AppSecret            secrets.Secret
	VerificationToken    string
	EncryptKey           secrets.Secret
	WSURL                string // optional explicit WebSocket URL; empty uses /callback/ws/endpoint
	DeepLinks            DeepLinkConfig
	RateLimits           map[APIFamily]FamilyLimit
	CardMinInterval      time.Duration // default 3 s
	ReconnectInitial     time.Duration // default 1 s
	ReconnectMax         time.Duration // default 60 s
	ConnDownAlertAfter   time.Duration // default 5 min (C25)
	InviteResendMinWait  time.Duration // default 60 min (C25)
	ApprovalPollInterval time.Duration // default 30 s
	RedLineApprovalCode  string
	ReleaseApprovalCode  string
	HTTPClient           *http.Client
	Now                  func() time.Time
	Sleep                func(ctx context.Context, d time.Duration) error
	AfterFunc            func(d time.Duration, fn func()) Timer
	Logger               *slog.Logger
}

// ConnectorDeps holds injectable collaborators wired into Connector.
type ConnectorDeps struct {
	Members     MemberResolver
	Topics      TopicMapper
	Relay       ThreadRelay
	AlertAcker  AlertAcker
	Approvers   ApproverDirectory
	Approvals   ApprovalHandler
	BaseChanges BaseChangeHandler
	Deduper     EventDeduper
	Audit       AuditSink
	Metrics     Metrics
	UserTokens  UserTokenProvider
	WSDialer    EventStreamDialer
	OnConnDown  func(ctx context.Context, downFor time.Duration)
	OnConnUp    func(ctx context.Context)
}

// Connector ties together the Feishu HTTP Client, OutputFilter, RateLimiter, CardThrottler,
// CardCallbackHandler, ApprovalManager, LongConnConsumer, and Outbox executors.
type Connector struct {
	Client    *Client
	Filter    *OutputFilter
	Limiter   *RateLimiter
	Throttler *CardThrottler
	Callbacks *CardCallbackHandler
	Approvals *ApprovalManager
	Consumer  *LongConnConsumer
	Links     DeepLinkConfig

	inviteMu         sync.Mutex
	inviteResendWait time.Duration
	inviteLastSent   map[string]time.Time
	inviteLastMsgID  map[string]string
	now              func() time.Time
}

// NewConnector wires a complete Feishu Connector ready to register onto outbox.Registry and run.
func NewConnector(cfg ConnectorConfig, deps ConnectorDeps) (*Connector, error) {
	met := deps.Metrics
	if met == nil {
		met = nopMetrics{}
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	sleepFn := cfg.Sleep
	if sleepFn == nil {
		sleepFn = sleepContext
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	aud := deps.Audit
	if aud == nil {
		aud = nopAuditSink{}
	}

	filter := NewOutputFilter(met)
	limiter := NewRateLimiter(RateLimiterOptions{
		Limits:  cfg.RateLimits,
		Metrics: met,
		Now:     nowFn,
		Sleep:   sleepFn,
	})
	client, err := NewClient(ClientConfig{
		APIBase:           cfg.APIBase,
		Domain:            cfg.Domain,
		StrictChinaTenant: cfg.StrictChinaTenant,
		AppID:             cfg.AppID,
		AppSecret:         cfg.AppSecret,
		UserTokens:        deps.UserTokens,
		HTTPClient:        cfg.HTTPClient,
		RateLimiter:       limiter,
		Filter:            filter,
		Metrics:           met,
		Logger:            logger,
		Now:               nowFn,
		Sleep:             sleepFn,
	})
	if err != nil {
		return nil, err
	}

	throttler := NewCardThrottler(CardThrottlerOptions{
		MinInterval: cfg.CardMinInterval,
		Updater:     client.UpdateCard,
		Metrics:     met,
		Logger:      logger,
		Now:         nowFn,
		AfterFunc:   cfg.AfterFunc,
	})

	callbacks := NewCardCallbackHandler(CardCallbackConfig{
		VerificationToken: cfg.VerificationToken,
		EncryptKey:        cfg.EncryptKey,
		DeepLinks:         cfg.DeepLinks,
		Members:           deps.Members,
		AlertAcker:        deps.AlertAcker,
		Throttler:         throttler,
		Filter:            filter,
		Audit:             aud,
		Logger:            logger,
		Now:               nowFn,
	})

	approvals := NewApprovalManager(ApprovalConfig{
		Client:              client,
		Approvers:           deps.Approvers,
		Members:             deps.Members,
		Handler:             deps.Approvals,
		Throttler:           throttler,
		DeepLinks:           cfg.DeepLinks,
		Audit:               aud,
		Logger:              logger,
		Now:                 nowFn,
		RedLineApprovalCode: cfg.RedLineApprovalCode,
		ReleaseApprovalCode: cfg.ReleaseApprovalCode,
	})

	deduper := deps.Deduper
	if deduper == nil {
		deduper = NewMemoryDeduper(DefaultEventDedupeTTL, DefaultEventDedupeMaxEntries, nowFn)
	}

	consumer := NewLongConnConsumer(LongConnConfig{
		Client:             client,
		WSURL:              cfg.WSURL,
		Dialer:             deps.WSDialer,
		Deduper:            deduper,
		Members:            deps.Members,
		Topics:             deps.Topics,
		Relay:              deps.Relay,
		Callbacks:          callbacks,
		Approvals:          approvals,
		BaseChanges:        deps.BaseChanges,
		Metrics:            met,
		Logger:             logger,
		Now:                nowFn,
		Sleep:              sleepFn,
		InitialBackoff:     cfg.ReconnectInitial,
		MaxBackoff:         cfg.ReconnectMax,
		ConnDownAlertAfter: cfg.ConnDownAlertAfter,
		OnConnDown:         deps.OnConnDown,
		OnConnUp:           deps.OnConnUp,
	})

	resendWait := cfg.InviteResendMinWait
	if resendWait <= 0 {
		resendWait = 60 * time.Minute
	}

	return &Connector{
		Client:           client,
		Filter:           filter,
		Limiter:          limiter,
		Throttler:        throttler,
		Callbacks:        callbacks,
		Approvals:        approvals,
		Consumer:         consumer,
		Links:            cfg.DeepLinks,
		inviteResendWait: resendWait,
		inviteLastSent:   make(map[string]time.Time),
		inviteLastMsgID:  make(map[string]string),
		now:              nowFn,
	}, nil
}

// Close shuts down the card throttler and scrubs cached credentials.
func (c *Connector) Close() {
	if c == nil {
		return
	}
	c.Throttler.Close()
	c.Client.Close()
}
