package onduty

import (
	"context"
	"fmt"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/hubstatus"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// RoleChecker checks admin authority without reading SQLite table `role_grant` directly
// (AGENTS.md §4: only internal/policy reads role_grant).
type RoleChecker interface {
	IsAdmin(ctx context.Context, memberID string) (bool, error)
}

// RoleCheckerFunc adapts a function to RoleChecker.
type RoleCheckerFunc func(ctx context.Context, memberID string) (bool, error)

// IsAdmin implements RoleChecker.
func (f RoleCheckerFunc) IsAdmin(ctx context.Context, memberID string) (bool, error) {
	if f == nil {
		return false, nil
	}
	return f(ctx, memberID)
}

// NewPolicyRoleChecker adapts *policy.Engine to RoleChecker via policy.Allow("onduty.manage", "all").
func NewPolicyRoleChecker(eng *policy.Engine) RoleChecker {
	if eng == nil {
		return nil
	}
	return policyRoleChecker{eng: eng}
}

type policyRoleChecker struct {
	eng *policy.Engine
}

func (c policyRoleChecker) IsAdmin(ctx context.Context, memberID string) (bool, error) {
	return c.eng.Allow(ctx, memberID, "onduty.manage", identity.ScopeAll)
}

// NewIdentityRoleChecker adapts *identity.Service to RoleChecker for environments wiring identity directly.
func NewIdentityRoleChecker(idSvc *identity.Service) RoleChecker {
	if idSvc == nil {
		return nil
	}
	return identityRoleChecker{svc: idSvc}
}

type identityRoleChecker struct {
	svc *identity.Service
}

func (c identityRoleChecker) IsAdmin(ctx context.Context, memberID string) (bool, error) {
	m, err := c.svc.GetMember(ctx, memberID)
	if err != nil {
		return false, err
	}
	if m.Status != "active" {
		return false, nil
	}
	grants, err := c.svc.RolesOf(ctx, memberID)
	if err != nil {
		return false, err
	}
	for _, g := range grants {
		if g.Scope == identity.ScopeAll && (g.Role == identity.RoleAdmin || g.Role == identity.RoleSuperAdmin) {
			return true, nil
		}
	}
	return false, nil
}

// AuditEvent is one non-secret audit record emitted by onduty.
type AuditEvent struct {
	Actor   string
	Action  string
	Target  string
	Details map[string]any
}

// AuditSink persists on-duty audit entries.
type AuditSink interface {
	Record(ctx context.Context, ev AuditEvent) error
}

// TxAuditSink is an optional extension of AuditSink that writes audit rows inside a store.Writer tx.
type TxAuditSink interface {
	AuditSink
	RecordTx(ctx context.Context, w *store.Writer, ev AuditEvent) error
}

// NewAuditLogSink adapts *audit.Log onto TxAuditSink.
func NewAuditLogSink(log *audit.Log) TxAuditSink {
	if log == nil {
		return nil
	}
	return auditLogSink{log: log}
}

type auditLogSink struct {
	log *audit.Log
}

func (a auditLogSink) Record(ctx context.Context, ev AuditEvent) error {
	actor := ev.Actor
	if actor == "" {
		actor = "system"
	}
	_, err := a.log.Append(ctx, audit.Entry{
		Actor:   actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Details,
	})
	return err
}

func (a auditLogSink) RecordTx(ctx context.Context, w *store.Writer, ev AuditEvent) error {
	actor := ev.Actor
	if actor == "" {
		actor = "system"
	}
	_, err := a.log.AppendTx(ctx, w, audit.Entry{
		Actor:   actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Details,
	})
	return err
}

// CardSender optionally delivers bilingual Feishu DM on-duty notice cards (C25: start/end/changed).
type CardSender interface {
	SendOnDutyCard(ctx context.Context, openID string, locale feishu.Locale, data feishu.OnDutyCardData, idemKey string) error
}

// NewFeishuCardSender adapts *feishu.Client onto CardSender.
func NewFeishuCardSender(client *feishu.Client, links feishu.DeepLinkConfig) CardSender {
	if client == nil {
		return nil
	}
	return feishuCardSender{client: client, links: links}
}

type feishuCardSender struct {
	client *feishu.Client
	links  feishu.DeepLinkConfig
}

func (s feishuCardSender) SendOnDutyCard(ctx context.Context, openID string, locale feishu.Locale, data feishu.OnDutyCardData, idemKey string) error {
	card := feishu.RenderOnDutyCard(locale, s.links, data)
	_, err := s.client.SendCard(ctx, "open_id", openID, card, idemKey)
	return err
}

// OutboxPlanner optionally records durable non-blocking (notice=1) Feishu on-duty cards inside the
// caller's SQLite writer transaction (Master Plan C19, C25).
type OutboxPlanner interface {
	PlanOnDutyCard(ctx context.Context, w *store.Writer, originID, initiatorID, openID string, locale feishu.Locale, data feishu.OnDutyCardData, idemKey string) error
}

// NewFeishuOutboxPlanner adapts *outbox.Engine onto OutboxPlanner via feishu.PlanNoticeCardIntent.
func NewFeishuOutboxPlanner(eng *outbox.Engine, links feishu.DeepLinkConfig) OutboxPlanner {
	if eng == nil {
		return nil
	}
	return feishuOutboxPlanner{eng: eng, links: links}
}

type feishuOutboxPlanner struct {
	eng   *outbox.Engine
	links feishu.DeepLinkConfig
}

func (p feishuOutboxPlanner) PlanOnDutyCard(
	ctx context.Context,
	w *store.Writer,
	originID, initiatorID, openID string,
	locale feishu.Locale,
	data feishu.OnDutyCardData,
	idemKey string,
) error {
	card := feishu.RenderOnDutyCard(locale, p.links, data)
	_, err := feishu.PlanNoticeCardIntent(ctx, p.eng, w, "onduty", originID, initiatorID, openID, "", locale, card, idemKey)
	return err
}

// OpenAlertCounter optionally returns the number of currently open alerts for handoff DM notices.
type OpenAlertCounter interface {
	OpenAlertCount(ctx context.Context) (int, error)
}

// SessionVerifier authenticates Bearer access tokens when AdminHandler is invoked outside api auth middleware.
type SessionVerifier interface {
	VerifyAccessToken(ctx context.Context, token string) (identity.Session, error)
}

// ScheduleRegistrar matches *scheduler.Scheduler.RegisterHandler for wiring C24 on-duty jobs into C20.
type ScheduleRegistrar interface {
	RegisterHandler(name string, h scheduler.Handler) error
}

// RegisterScheduledJobs wires C24 on-duty jobs (`onduty_materialize` at 00:10 daily and
// `onduty_handoff` at 09:00 daily) into the C20 scheduler (Dev Plan §3.4, Master Plan C20).
func (s *Service) RegisterScheduledJobs(reg ScheduleRegistrar) error {
	if reg == nil {
		return fmt.Errorf("onduty: schedule registrar is nil")
	}
	if err := reg.RegisterHandler(scheduler.JobOnDutyMaterialize, func(ctx context.Context, _ scheduler.RunContext) error {
		_, err := s.Materialize(ctx)
		return err
	}); err != nil {
		return fmt.Errorf("onduty: register %s: %w", scheduler.JobOnDutyMaterialize, err)
	}
	if err := reg.RegisterHandler(scheduler.JobOnDutyHandoff, func(ctx context.Context, _ scheduler.RunContext) error {
		_, err := s.TickHandoff(ctx)
		return err
	}); err != nil {
		return fmt.Errorf("onduty: register %s: %w", scheduler.JobOnDutyHandoff, err)
	}
	return nil
}

// HubStatusSource adapts *Service onto hubstatus.OnDutySource so guildd can wire hubstatus directly.
type HubStatusSource struct {
	Service       *Service
	AdminsGroupID string
}

var _ hubstatus.OnDutySource = (*HubStatusSource)(nil)

// NewHubStatusSource constructs a hubstatus.OnDutySource backed by svc.
func NewHubStatusSource(svc *Service, adminsGroupID string) hubstatus.OnDutySource {
	return &HubStatusSource{
		Service:       svc,
		AdminsGroupID: adminsGroupID,
	}
}

// OnDutySnapshot implements hubstatus.OnDutySource.
func (h *HubStatusSource) OnDutySnapshot(ctx context.Context) hubstatus.OnDutySnapshot {
	out := hubstatus.OnDutySnapshot{
		RosterState: hubstatus.RosterStateNone,
	}
	if h == nil {
		return out
	}
	out.AdminsGroupID = h.AdminsGroupID
	if h.Service == nil {
		return out
	}
	now, err := h.Service.GetOnDutyNow(ctx)
	if err != nil {
		return out
	}
	out.RosterConfigured = now.RosterConfigured
	out.RosterState = now.RosterState
	if now.Primary != nil {
		out.Primary = &hubstatus.OnDutyPerson{
			MemberID:     now.Primary.MemberID,
			Name:         now.Primary.Name,
			FeishuOpenID: now.Primary.FeishuOpenID,
			Until:        now.Primary.Until,
		}
	}
	if now.Backup != nil {
		out.Backup = &hubstatus.OnDutyPerson{
			MemberID:     now.Backup.MemberID,
			Name:         now.Backup.Name,
			FeishuOpenID: now.Backup.FeishuOpenID,
			Until:        now.Backup.Until,
		}
	}
	return out
}

type nopAuditSink struct{}

func (nopAuditSink) Record(context.Context, AuditEvent) error { return nil }

// Config configures an onduty.Service. Zero values use WP-182 defaults.
type Config struct {
	// HubLocation resolves timezone "hub_local" (defaults to time.Local).
	HubLocation *time.Location
	// MaterializeWeeks sets how many weeks ahead weekly rosters generate slots (default 8).
	MaterializeWeeks int
	// GapWarningDays sets how many days ahead SaveOnDutyRoster checks for primary gaps (default 14).
	GapWarningDays int
}

func (c Config) withDefaults() Config {
	if c.HubLocation == nil {
		c.HubLocation = time.Local
	}
	if c.MaterializeWeeks <= 0 {
		c.MaterializeWeeks = MaterializeWeeksAhead
	}
	if c.GapWarningDays <= 0 {
		c.GapWarningDays = GapWarningHorizonDays
	}
	return c
}

// Deps supplies collaborators for Service. Roles is required for admin RPC checks; other ports are optional.
type Deps struct {
	Roles            RoleChecker
	Audit            AuditSink
	Cards            CardSender
	Outbox           OutboxPlanner
	OpenAlertCounter OpenAlertCounter
	Sessions         SessionVerifier
	OnChange         func(ctx context.Context)
	Now              func() time.Time
}
