package alerts

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/onduty"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// OnDutyReader resolves who is currently on duty (satisfied by *onduty.Service via NewOnDutyReader).
type OnDutyReader interface {
	GetOnDutyNow(ctx context.Context) (onduty.NowState, error)
}

// RoleDirectory checks admin authority and enumerates active admin/super_admin member IDs without
// reading SQLite table `role_grant` directly (AGENTS.md §4: only internal/policy reads role_grant).
type RoleDirectory interface {
	IsAdmin(ctx context.Context, memberID string) (bool, error)
	ListActiveAdminIDs(ctx context.Context) ([]string, error)
}

// AuditEvent is one non-secret audit record emitted by alerts.
type AuditEvent struct {
	Actor   string
	Action  string
	Target  string
	Details map[string]any
}

// AuditSink records alert lifecycle audit entries.
type AuditSink interface {
	Record(ctx context.Context, ev AuditEvent) error
}

// TxAuditSink is an optional extension of AuditSink that writes audit rows inside a store.Writer tx.
type TxAuditSink interface {
	AuditSink
	RecordTx(ctx context.Context, w *store.Writer, ev AuditEvent) error
}

// FeishuDelivery delivers and updates bilingual Feishu DM alert cards (C24, C25).
type FeishuDelivery interface {
	SendAlertCard(ctx context.Context, openID string, locale feishu.Locale, data feishu.AlertCardData, idemKey string) (messageID string, err error)
	SendDigestCard(ctx context.Context, openID string, locale feishu.Locale, suppressedCount int, idemKey string) error
	UpdateAlertCards(ctx context.Context, data feishu.AlertCardData, terminal bool) error
	TrackAlertCard(alertID, messageID string, locale feishu.Locale)
	UntrackAlert(alertID string)
}

// OutboxPlanner optionally records durable non-blocking (notice=1) Feishu alert card intents
// inside the caller's SQLite writer transaction (Master Plan C19, C24, C25).
type OutboxPlanner interface {
	PlanAlertCard(ctx context.Context, w *store.Writer, alertID, openID string, locale feishu.Locale, data feishu.AlertCardData, idemKey string) error
}

// PushMessage is a push/local notification payload sent to a routed member's devices (C24, C35).
type PushMessage struct {
	MemberID        string
	AlertID         string
	Kind            string
	Severity        string
	TitleKey        string
	TitleEN         string
	TitleZhHans     string
	SubjectRef      string
	EscalationLevel int32
}

// PushSender optionally delivers device push notifications alongside Feishu DM cards.
type PushSender interface {
	SendPush(ctx context.Context, msg PushMessage) error
}

// PushSenderFunc adapts a function to PushSender.
type PushSenderFunc func(ctx context.Context, msg PushMessage) error

// SendPush implements PushSender.
func (f PushSenderFunc) SendPush(ctx context.Context, msg PushMessage) error {
	if f == nil {
		return nil
	}
	return f(ctx, msg)
}

// SessionVerifier authenticates Bearer access tokens when AdminHandler runs outside api auth middleware.
type SessionVerifier interface {
	VerifyAccessToken(ctx context.Context, token string) (identity.Session, error)
}

// ScheduleRegistrar matches *scheduler.Scheduler.RegisterHandler for wiring C24 alert escalation into C20.
type ScheduleRegistrar interface {
	RegisterHandler(name string, h scheduler.Handler) error
}

// RegisterScheduledJobs wires C24's alert escalation sweep (`alert_escalation_sweep`, every 30 s)
// into the C20 scheduler (Dev Plan §3.4, Master Plan C20).
func (s *Service) RegisterScheduledJobs(reg ScheduleRegistrar) error {
	if reg == nil {
		return fmt.Errorf("alerts: schedule registrar is nil")
	}
	if err := reg.RegisterHandler(scheduler.JobAlertEscalationSweep, func(ctx context.Context, _ scheduler.RunContext) error {
		_, err := s.TickEscalations(ctx)
		return err
	}); err != nil {
		return fmt.Errorf("alerts: register %s: %w", scheduler.JobAlertEscalationSweep, err)
	}
	return nil
}

// Config configures alerts.Service timings and limits. Zero values use WP-182 / C24 defaults.
type Config struct {
	// DedupeWindow is the deduplication/reopen window for matching dedupe_key (default 30 min).
	DedupeWindow time.Duration
	// CriticalEscalateAfter is the wait before escalating an unacked critical alert to backup (default 10 min).
	CriticalEscalateAfter time.Duration
	// WarningEscalateAfter is the wait before escalating an unacked warning alert to backup (default 30 min).
	WarningEscalateAfter time.Duration
	// AllAdminsEscalateAfter is the wait after backup notification before escalating to all admins (default 10 min).
	AllAdminsEscalateAfter time.Duration
	// MaxCardsPerHour caps Feishu DM alert cards per recipient per rolling hour (default 20; < 0 disables).
	MaxCardsPerHour int
	// DeepLinks configures "Open in Guild Hall" links on rendered Feishu cards.
	DeepLinks feishu.DeepLinkConfig
}

func (c Config) withDefaults() Config {
	if c.DedupeWindow <= 0 {
		c.DedupeWindow = DefaultDedupeWindow
	}
	if c.CriticalEscalateAfter <= 0 {
		c.CriticalEscalateAfter = DefaultCriticalEscalateAfter
	}
	if c.WarningEscalateAfter <= 0 {
		c.WarningEscalateAfter = DefaultWarningEscalateAfter
	}
	if c.AllAdminsEscalateAfter <= 0 {
		c.AllAdminsEscalateAfter = DefaultAllAdminsEscalateAfter
	}
	if c.MaxCardsPerHour == 0 {
		c.MaxCardsPerHour = DefaultMaxCardsPerHour
	}
	return c
}

// Deps supplies collaborators for alerts.Service. All ports except Store are optional and nil-safe.
type Deps struct {
	OnDuty   OnDutyReader
	Roles    RoleDirectory
	Audit    AuditSink
	Feishu   FeishuDelivery
	Outbox   OutboxPlanner
	Push     PushSender
	Metrics  Metrics
	Sessions SessionVerifier
	OnChange func(ctx context.Context)
	Logger   *slog.Logger
	Now      func() time.Time
}

type nopAuditSink struct{}

func (nopAuditSink) Record(context.Context, AuditEvent) error { return nil }
