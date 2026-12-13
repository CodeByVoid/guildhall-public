package alerts

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/backup"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/cleanup"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/hubstatus"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/mempressure"
	"github.com/CodeByVoid/guildhall/backend/internal/nodes"
	"github.com/CodeByVoid/guildhall/backend/internal/onduty"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/procwatch"
	"github.com/CodeByVoid/guildhall/backend/internal/profile"
	"github.com/CodeByVoid/guildhall/backend/internal/providers"
	"github.com/CodeByVoid/guildhall/backend/internal/reports"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// ---------- Inbound Collaborator Adapters (into alerts.Service) ----------

// NewOnDutyReader adapts *onduty.Service onto OnDutyReader.
func NewOnDutyReader(svc *onduty.Service) OnDutyReader {
	if svc == nil {
		return nil
	}
	return svc
}

// NewPolicyRoleDirectory adapts *policy.Engine onto RoleDirectory without reading SQLite table
// `role_grant` directly from internal/alerts (AGENTS.md §4).
func NewPolicyRoleDirectory(eng *policy.Engine) RoleDirectory {
	if eng == nil {
		return nil
	}
	return policyRoleDirectory{eng: eng}
}

type policyRoleDirectory struct {
	eng *policy.Engine
}

func (d policyRoleDirectory) IsAdmin(ctx context.Context, memberID string) (bool, error) {
	return d.eng.Allow(ctx, memberID, "alert.manage", identity.ScopeAll)
}

func (d policyRoleDirectory) ListActiveAdminIDs(ctx context.Context) ([]string, error) {
	// TwoPersonDeleteOrganization uses SecondRuleAdminLevel, returning all active members holding
	// unexpired admin or super_admin grants at scope "all" when initiatorID is empty.
	return d.eng.ListEligibleSecondPersonIDs(ctx, policy.TwoPersonDeleteOrganization, "")
}

// NewIdentityRoleDirectory adapts *identity.Service onto RoleDirectory for environments wiring
// identity directly without a separate policy.Engine.
func NewIdentityRoleDirectory(idSvc *identity.Service) RoleDirectory {
	if idSvc == nil {
		return nil
	}
	return identityRoleDirectory{svc: idSvc}
}

type identityRoleDirectory struct {
	svc *identity.Service
}

func (d identityRoleDirectory) IsAdmin(ctx context.Context, memberID string) (bool, error) {
	m, err := d.svc.GetMember(ctx, memberID)
	if err != nil {
		return false, err
	}
	if m.Status != "active" {
		return false, nil
	}
	grants, err := d.svc.RolesOf(ctx, memberID)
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

func (d identityRoleDirectory) ListActiveAdminIDs(ctx context.Context) ([]string, error) {
	_, grants, err := d.svc.ListRoles(ctx, identity.ListRolesFilter{})
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{})
	var ids []string
	for _, g := range grants {
		if g.Scope != identity.ScopeAll || (g.Role != identity.RoleAdmin && g.Role != identity.RoleSuperAdmin) {
			continue
		}
		if _, ok := seen[g.MemberID]; ok {
			continue
		}
		seen[g.MemberID] = struct{}{}
		ids = append(ids, g.MemberID)
	}
	slices.Sort(ids)
	return ids, nil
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

// NewFeishuClientDelivery adapts *feishu.Client and optional *feishu.CardThrottler onto FeishuDelivery.
// When throttler is nil, tracked alert cards are still recorded internally and updated via client.UpdateCard.
func NewFeishuClientDelivery(client *feishu.Client, throttler *feishu.CardThrottler, links feishu.DeepLinkConfig) FeishuDelivery {
	if client == nil {
		return nil
	}
	return &feishuClientDelivery{
		client:    client,
		throttler: throttler,
		links:     links,
		tracked:   make(map[string]map[string]feishu.Locale),
	}
}

type feishuClientDelivery struct {
	client    *feishu.Client
	throttler *feishu.CardThrottler
	links     feishu.DeepLinkConfig

	mu      sync.Mutex
	tracked map[string]map[string]feishu.Locale // alertID -> messageID -> locale
}

func (d *feishuClientDelivery) SendAlertCard(ctx context.Context, openID string, locale feishu.Locale, data feishu.AlertCardData, idemKey string) (string, error) {
	card := feishu.RenderAlertCard(locale, d.links, data)
	resp, err := d.client.SendCard(ctx, "open_id", openID, card, idemKey)
	if err != nil {
		return "", err
	}
	return resp.MessageID, nil
}

func (d *feishuClientDelivery) SendDigestCard(ctx context.Context, openID string, locale feishu.Locale, suppressedCount int, idemKey string) error {
	loc := feishu.NormalizeLocale(string(locale))
	title := "Alert storm digest"
	body := fmt.Sprintf("%d more alerts. Open the alert inbox.", suppressedCount)
	if loc == feishu.LocaleZhHans {
		title = "告警汇总提醒"
		body = fmt.Sprintf("另有 %d 条告警，请打开告警收件箱。", suppressedCount)
	}
	card := feishu.Card{
		Config: feishu.CardConfig{WideScreenMode: true, UpdateMulti: true},
		Header: feishu.CardHeader{
			Template: "orange",
			Title:    feishu.CardTextElem{Tag: "plain_text", Content: title},
		},
		Elements: []map[string]any{
			{
				"tag":  "div",
				"text": map[string]any{"tag": "lark_md", "content": body},
			},
		},
	}
	_, err := d.client.SendCard(ctx, "open_id", openID, card, idemKey)
	return err
}

func (d *feishuClientDelivery) TrackAlertCard(alertID, messageID string, locale feishu.Locale) {
	if alertID == "" || messageID == "" {
		return
	}
	loc := feishu.NormalizeLocale(string(locale))
	if d.throttler != nil {
		d.throttler.TrackAlertCard(alertID, messageID, loc)
		return
	}
	d.mu.Lock()
	m := d.tracked[alertID]
	if m == nil {
		m = make(map[string]feishu.Locale)
		d.tracked[alertID] = m
	}
	m[messageID] = loc
	d.mu.Unlock()
}

func (d *feishuClientDelivery) UpdateAlertCards(ctx context.Context, data feishu.AlertCardData, terminal bool) error {
	if d.throttler != nil {
		return d.throttler.UpdateAlertCards(ctx, d.links, data, terminal)
	}
	d.mu.Lock()
	copies := make(map[string]feishu.Locale, len(d.tracked[data.AlertID]))
	for msgID, loc := range d.tracked[data.AlertID] {
		copies[msgID] = loc
	}
	d.mu.Unlock()

	var firstErr error
	for msgID, loc := range copies {
		card := feishu.RenderAlertCard(loc, d.links, data)
		if err := d.client.UpdateCard(ctx, msgID, card); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (d *feishuClientDelivery) UntrackAlert(alertID string) {
	if d.throttler != nil {
		d.throttler.UntrackAlert(alertID)
		return
	}
	d.mu.Lock()
	delete(d.tracked, alertID)
	d.mu.Unlock()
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

func (p feishuOutboxPlanner) PlanAlertCard(
	ctx context.Context,
	w *store.Writer,
	alertID, openID string,
	locale feishu.Locale,
	data feishu.AlertCardData,
	idemKey string,
) error {
	card := feishu.RenderAlertCard(locale, p.links, data)
	_, err := feishu.PlanNoticeCardIntent(ctx, p.eng, w, "alert", alertID, "system", openID, alertID, locale, card, idemKey)
	return err
}

// ---------- Outbound Port Adapters (for guildd zero-glue wiring) ----------

// NewFeishuAlertAcker adapts *Service onto feishu.AlertAcker so Feishu alert.card "Acknowledge"
// callbacks invoke alerts.Service.AckAlert seamlessly (WP-110 step 7, WP-182).
func NewFeishuAlertAcker(svc *Service) feishu.AlertAcker {
	return feishuAlertAcker{svc: svc}
}

type feishuAlertAcker struct {
	svc *Service
}

var _ feishu.AlertAcker = feishuAlertAcker{}

func (a feishuAlertAcker) AckAlert(ctx context.Context, alertID, memberID string) (feishu.AlertCardData, error) {
	if a.svc == nil {
		return feishu.AlertCardData{}, feishu.ErrNotFound
	}
	al, err := a.svc.AckAlert(ctx, AckInput{
		AlertID:    alertID,
		ActorID:    memberID,
		ClientKind: "feishu",
	})
	if err != nil {
		if errors.Is(err, ErrRoleDenied) || errors.Is(err, ErrMemberDeactivated) || errors.Is(err, ErrUnauthenticated) {
			return feishu.AlertCardData{}, feishu.ErrCallbackUnauthorized
		}
		if errors.Is(err, ErrNotFound) || errors.Is(err, ErrAlreadyResolved) {
			return feishu.AlertCardData{}, feishu.ErrNotFound
		}
		return feishu.AlertCardData{}, err
	}
	return AlertToCardData(al), nil
}

// NewMemPressureSink adapts *Service onto mempressure.AlertSink.
func NewMemPressureSink(svc *Service) mempressure.AlertSink {
	return memPressureSink{svc: svc}
}

type memPressureSink struct{ svc *Service }

var _ mempressure.AlertSink = memPressureSink{}

func (s memPressureSink) Raise(ctx context.Context, a mempressure.Alert) error {
	_, err := s.svc.Raise(ctx, RaiseInput{
		Kind:      a.Kind,
		Severity:  a.Severity,
		Source:    "mempressure",
		DedupeKey: a.DedupeKey,
		Detail:    a.Detail,
	})
	return err
}

func (s memPressureSink) Clear(ctx context.Context, dedupeKey string) error {
	_, _, err := s.svc.Clear(ctx, dedupeKey)
	return err
}

// NewCleanupRaiser adapts *Service onto cleanup.AlertRaiser.
func NewCleanupRaiser(svc *Service) cleanup.AlertRaiser {
	return cleanupRaiser{svc: svc}
}

type cleanupRaiser struct{ svc *Service }

var _ cleanup.AlertRaiser = cleanupRaiser{}

func (s cleanupRaiser) Raise(ctx context.Context, a cleanup.Alert) error {
	src := a.Source
	if src == "" {
		src = "cleanup"
	}
	_, err := s.svc.Raise(ctx, RaiseInput{
		Kind:       a.Kind,
		Severity:   a.Severity,
		Source:     src,
		SubjectRef: a.SubjectRef,
		DedupeKey:  a.DedupeKey,
		Detail:     a.Detail,
	})
	return err
}

func (s cleanupRaiser) Clear(ctx context.Context, dedupeKey string) error {
	_, _, err := s.svc.Clear(ctx, dedupeKey)
	return err
}

// NodesAlertAdapter implements both nodes.AlertRaiser and nodes.AlertResolver.
type NodesAlertAdapter struct {
	svc *Service
}

var (
	_ nodes.AlertRaiser   = (*NodesAlertAdapter)(nil)
	_ nodes.AlertResolver = (*NodesAlertAdapter)(nil)
)

// NewNodesRaiser adapts *Service onto nodes.AlertRaiser and nodes.AlertResolver.
func NewNodesRaiser(svc *Service) *NodesAlertAdapter {
	return &NodesAlertAdapter{svc: svc}
}

func (s *NodesAlertAdapter) Raise(ctx context.Context, a nodes.Alert) error {
	src := a.Source
	if src == "" {
		src = "nodes"
	}
	_, err := s.svc.Raise(ctx, RaiseInput{
		Kind:       a.Kind,
		Severity:   a.Severity,
		Source:     src,
		SubjectRef: a.SubjectRef,
		TitleKey:   a.TitleKey,
		DedupeKey:  a.DedupeKey,
		Detail:     a.Params,
	})
	return err
}

func (s *NodesAlertAdapter) Resolve(ctx context.Context, dedupeKey, _ string) error {
	_, _, err := s.svc.Clear(ctx, dedupeKey)
	return err
}

// NewBackupSink adapts *Service onto backup.AlertSink.
func NewBackupSink(svc *Service) backup.AlertSink {
	return backupSink{svc: svc}
}

type backupSink struct{ svc *Service }

var _ backup.AlertSink = backupSink{}

func (s backupSink) Raise(ctx context.Context, a backup.Alert) error {
	src := a.Source
	if src == "" {
		src = "backup"
	}
	_, err := s.svc.Raise(ctx, RaiseInput{
		Kind:       a.Kind,
		Severity:   a.Severity,
		Source:     src,
		SubjectRef: a.SubjectRef,
		DedupeKey:  a.DedupeKey,
		Detail:     a.Detail,
	})
	return err
}

func (s backupSink) Clear(ctx context.Context, dedupeKey string) error {
	_, _, err := s.svc.Clear(ctx, dedupeKey)
	return err
}

// NewSchedulerSink adapts *Service onto scheduler.AlertSink.
func NewSchedulerSink(svc *Service) scheduler.AlertSink {
	return schedulerSink{svc: svc}
}

type schedulerSink struct{ svc *Service }

var _ scheduler.AlertSink = schedulerSink{}

func (s schedulerSink) Raise(ctx context.Context, a scheduler.Alert) error {
	src := a.Source
	if src == "" {
		src = "scheduler"
	}
	_, err := s.svc.Raise(ctx, RaiseInput{
		Kind:       a.Kind,
		Severity:   a.Severity,
		Source:     src,
		SubjectRef: a.SubjectRef,
		DedupeKey:  a.DedupeKey,
		Detail:     a.Detail,
	})
	return err
}

func (s schedulerSink) Clear(ctx context.Context, dedupeKey string) error {
	_, _, err := s.svc.Clear(ctx, dedupeKey)
	return err
}

// NewHubStatusRaiser adapts *Service onto hubstatus.AlertRaiser.
func NewHubStatusRaiser(svc *Service) hubstatus.AlertRaiser {
	return hubStatusRaiser{svc: svc}
}

type hubStatusRaiser struct{ svc *Service }

var _ hubstatus.AlertRaiser = hubStatusRaiser{}

func (s hubStatusRaiser) Raise(ctx context.Context, occ hubstatus.AlertOccurrence) error {
	_, err := s.svc.Raise(ctx, RaiseInput{
		Kind:       occ.Kind,
		Severity:   occ.Severity,
		Source:     occ.Source,
		SubjectRef: occ.SubjectRef,
		DedupeKey:  occ.DedupeKey,
		Detail:     occ.Detail,
	})
	return err
}

// NewHubStatusAlertsSource adapts *Service onto hubstatus.AlertsSource.
func NewHubStatusAlertsSource(svc *Service) hubstatus.AlertsSource {
	return hubStatusAlertsSource{svc: svc}
}

type hubStatusAlertsSource struct{ svc *Service }

var _ hubstatus.AlertsSource = hubStatusAlertsSource{}

func (s hubStatusAlertsSource) AlertCounts(ctx context.Context) hubstatus.AlertCountsSnapshot {
	if s.svc == nil {
		return hubstatus.AlertCountsSnapshot{}
	}
	c, err := s.svc.AlertCounts(ctx)
	if err != nil {
		return hubstatus.AlertCountsSnapshot{}
	}
	return hubstatus.AlertCountsSnapshot{
		Open:           c.Open,
		Critical:       c.Critical,
		Warning:        c.Warning,
		Info:           c.Info,
		Unacknowledged: c.Unacknowledged,
	}
}

// NewBuildqSink adapts *Service onto buildq.AlertSink.
func NewBuildqSink(svc *Service) buildq.AlertSink {
	return buildqSink{svc: svc}
}

type buildqSink struct{ svc *Service }

var _ buildq.AlertSink = buildqSink{}

func (s buildqSink) Raise(ctx context.Context, a buildq.Alert) error {
	src := a.Source
	if src == "" {
		src = "buildq"
	}
	var det map[string]any
	if strings.TrimSpace(a.Message) != "" {
		det = map[string]any{"message": a.Message}
	}
	_, err := s.svc.Raise(ctx, RaiseInput{
		Kind:       a.Kind,
		Severity:   a.Severity,
		Source:     src,
		SubjectRef: a.SubjectRef,
		Detail:     det,
	})
	return err
}

// NewProvidersSink adapts *Service onto providers.AlertSink.
func NewProvidersSink(svc *Service) providers.AlertSink {
	return providersSink{svc: svc}
}

type providersSink struct{ svc *Service }

var _ providers.AlertSink = providersSink{}

func (s providersSink) Raise(ctx context.Context, a providers.Alert) error {
	_, err := s.svc.Raise(ctx, RaiseInput{
		Kind:       a.Kind,
		Severity:   a.Severity,
		Source:     "providers",
		SubjectRef: a.Subject,
		DedupeKey:  a.DedupeKey,
		Detail:     a.Detail,
	})
	return err
}

// NewProcwatchSink adapts *Service onto procwatch.AlertSink.
func NewProcwatchSink(svc *Service) procwatch.AlertSink {
	return procwatchSink{svc: svc}
}

type procwatchSink struct{ svc *Service }

var _ procwatch.AlertSink = procwatchSink{}

func (s procwatchSink) Raise(ctx context.Context, a procwatch.Alert) error {
	_, err := s.svc.Raise(ctx, RaiseInput{
		Kind:       a.Kind,
		Severity:   a.Severity,
		Source:     "procwatch",
		SubjectRef: a.Subject,
		DedupeKey:  a.DedupeKey,
		Detail:     a.Detail,
	})
	return err
}

// NewProfileSink adapts *Service onto profile.AlertSink.
func NewProfileSink(svc *Service) profile.AlertSink {
	return profileSink{svc: svc}
}

type profileSink struct{ svc *Service }

var _ profile.AlertSink = profileSink{}

func (s profileSink) Raise(ctx context.Context, a profile.Alert) error {
	_, err := s.svc.Raise(ctx, RaiseInput{
		Kind:      a.Kind,
		Severity:  a.Severity,
		Source:    "profile",
		DedupeKey: a.DedupeKey,
		Detail:    a.Detail,
	})
	return err
}

// NewReportsSink adapts *Service onto reports.AlertSink.
func NewReportsSink(svc *Service) reports.AlertSink {
	return reportsSink{svc: svc}
}

type reportsSink struct{ svc *Service }

var _ reports.AlertSink = reportsSink{}

func (s reportsSink) Raise(ctx context.Context, a reports.Alert) error {
	src := a.Source
	if src == "" {
		src = "reports"
	}
	_, err := s.svc.Raise(ctx, RaiseInput{
		Kind:       a.Kind,
		Severity:   a.Severity,
		Source:     src,
		SubjectRef: a.SubjectRef,
		DedupeKey:  a.DedupeKey,
		Detail:     a.Detail,
	})
	return err
}

// NewSecretsSink adapts *Service onto secrets.AlertSink.
func NewSecretsSink(svc *Service) secrets.AlertSink {
	return secretsSink{svc: svc}
}

type secretsSink struct{ svc *Service }

var _ secrets.AlertSink = secretsSink{}

func (s secretsSink) Raise(ctx context.Context, a secrets.Alert) error {
	_, err := s.svc.Raise(ctx, RaiseInput{
		Kind:       a.Kind,
		Severity:   a.Severity,
		Source:     "secrets",
		SubjectRef: a.Subject,
		DedupeKey:  a.DedupeKey,
		Detail:     a.Detail,
	})
	return err
}

// NewIdentitySink adapts *Service onto identity.AlertSink.
func NewIdentitySink(svc *Service) identity.AlertSink {
	return identitySink{svc: svc}
}

type identitySink struct{ svc *Service }

var _ identity.AlertSink = identitySink{}

func (s identitySink) Raise(ctx context.Context, a identity.Alert) error {
	_, err := s.svc.Raise(ctx, RaiseInput{
		Kind:       a.Kind,
		Severity:   a.Severity,
		Source:     "identity",
		SubjectRef: a.Subject,
		DedupeKey:  a.DedupeKey,
		Detail:     a.Detail,
	})
	return err
}
