package alerts_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/alerts"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/hubstatus"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/onduty"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

type pushRecorder struct {
	mu   sync.Mutex
	msgs []alerts.PushMessage
}

func (p *pushRecorder) SendPush(_ context.Context, msg alerts.PushMessage) error {
	p.mu.Lock()
	p.msgs = append(p.msgs, msg)
	p.mu.Unlock()
	return nil
}

func (p *pushRecorder) Messages() []alerts.PushMessage {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]alerts.PushMessage(nil), p.msgs...)
}

type storeMemberResolver struct {
	st *store.Store
}

func (r storeMemberResolver) ResolveByFeishuID(ctx context.Context, openID, unionID string) (feishu.MemberIdentity, bool, error) {
	var (
		out    feishu.MemberIdentity
		status string
		lang   string
		found  bool
	)
	err := r.st.Read(ctx, func(rd *store.Reader) error {
		row := rd.QueryRowContext(ctx, `
			SELECT id, feishu_open_id, COALESCE(feishu_union_id, ''), name, COALESCE(language, 'zh-Hans'), status
			FROM member
			WHERE feishu_open_id = ? OR (? <> '' AND feishu_union_id = ?)
			LIMIT 1`, openID, unionID, unionID)
		if err := row.Scan(&out.MemberID, &out.OpenID, &out.UnionID, &out.Name, &lang, &status); err != nil {
			return nil
		}
		found = true
		return nil
	})
	if err != nil || !found {
		return feishu.MemberIdentity{}, false, err
	}
	out.Locale = feishu.NormalizeLocale(lang)
	out.Active = status == "active"
	return out, true, nil
}

type wp182Env struct {
	t           *testing.T
	ctx         context.Context
	dir         string
	dbPath      string
	clock       *testkit.FakeClock
	store       *store.Store
	audit       *audit.Log
	policy      *policy.Engine
	metricsReg  *metrics.Registry
	alertMet    *alerts.RegistryMetrics
	fakeFeishu  *testkit.FakeFeishu
	feishuConn  *feishu.Connector
	callbackSrv *httptest.Server
	push        *pushRecorder
	ondutySvc   *onduty.Service
	alertsSvc   *alerts.Service
	alertsRPC   *alerts.AdminHandler
	ondutyRPC   *onduty.AdminHandler
	hubAgg      *hubstatus.Aggregator
}

func newWP182Env(t *testing.T, start time.Time, cfg alerts.Config) *wp182Env {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "guild.db")
	clk := testkit.NewClock(start)

	st, err := store.Open(ctx, store.Options{
		Path:           dbPath,
		CacheSizeBytes: 8 << 20,
		Now:            clk.Now,
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	aud, err := audit.Open(st, audit.Options{
		Dir:          filepath.Join(dir, "audit"),
		SegmentFsync: -1,
		Now:          clk.Now,
	})
	if err != nil {
		t.Fatalf("open audit: %v", err)
	}
	t.Cleanup(func() { _ = aud.Close() })

	pol, err := policy.New(ctx, policy.Options{Store: st, Now: clk.Now})
	if err != nil {
		t.Fatalf("new policy: %v", err)
	}

	nowMs := clk.UnixMilli()
	// Seed members:
	//   - mem_primary: active developer (non-admin! verifies WP-182: any active member may be on duty)
	//   - mem_backup:  active developer (non-admin)
	//   - mem_admin1:  active admin
	//   - mem_admin2:  active super_admin (hub owner)
	//   - mem_bystander: active non-admin who is NOT on duty
	//   - mem_inactive: deactivated member
	err = st.Tx(ctx, func(w *store.Writer) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT INTO member (id, feishu_open_id, name, language, status, version) VALUES ('mem_primary', 'ou_primary', 'Pri Lin', 'en', 'active', 1)`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status, version) VALUES ('mem_backup', 'ou_backup', 'Bak Chen', 'zh-Hans', 'active', 1)`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status, version) VALUES ('mem_admin1', 'ou_admin1', 'Admin Wu', 'en', 'active', 1)`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status, version) VALUES ('mem_admin2', 'ou_admin2', 'Owner Wei', 'zh-Hans', 'active', 1)`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status, version) VALUES ('mem_bystander', 'ou_bystander', 'Bystander Li', 'en', 'active', 1)`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status, version) VALUES ('mem_inactive', 'ou_inactive', 'Former Yan', 'en', 'deactivated', 1)`, nil},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_primary', 'member', 'all', 'seed', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_backup', 'member', 'all', 'seed', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_admin1', 'admin', 'all', 'seed', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_admin2', 'super_admin', 'all', 'seed', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_bystander', 'member', 'all', 'seed', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO hub_owner (id, member_id, since) VALUES (1, 'mem_admin2', ?)`, []any{nowMs}},
		}
		for _, s := range stmts {
			if _, err := w.ExecContext(ctx, s.q, s.args...); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed db: %v", err)
	}

	reg := metrics.NewRegistry(metrics.Options{BootID: "boot_wp182"})
	alertMet, err := alerts.NewRegistryMetrics(reg)
	if err != nil {
		t.Fatalf("new alert metrics: %v", err)
	}

	ff := testkit.NewFakeFeishu("cli_wp182", "sec_wp182", clk.Now)
	t.Cleanup(ff.Close)
	for _, u := range []testkit.FeishuUser{
		{OpenID: "ou_primary", Name: "Pri Lin", Locale: "en"},
		{OpenID: "ou_backup", Name: "Bak Chen", Locale: "zh-Hans"},
		{OpenID: "ou_admin1", Name: "Admin Wu", Locale: "en"},
		{OpenID: "ou_admin2", Name: "Owner Wei", Locale: "zh-Hans"},
		{OpenID: "ou_bystander", Name: "Bystander Li", Locale: "en"},
	} {
		ff.AddUser(u)
	}

	odSvc, err := onduty.New(st, onduty.Config{HubLocation: time.UTC}, onduty.Deps{
		Roles: onduty.NewPolicyRoleChecker(pol),
		Audit: onduty.NewAuditLogSink(aud),
		Now:   clk.Now,
	})
	if err != nil {
		t.Fatalf("new onduty service: %v", err)
	}

	push := &pushRecorder{}
	links := feishu.DeepLinkConfig{NativeScheme: "guildhall"}

	// Create Feishu connector first with a dynamic AlertAcker delegate wired right after alertsSvc is built.
	var ackerDelegate feishu.AlertAcker
	conn, err := feishu.NewConnector(feishu.ConnectorConfig{
		APIBase:         ff.URL(),
		AppID:           ff.AppID(),
		AppSecret:       secrets.NewSecret(ff.AppSecret()),
		DeepLinks:       links,
		CardMinInterval: time.Millisecond, // fast deterministic updates in tests
		Now:             clk.Now,
	}, feishu.ConnectorDeps{
		Members: storeMemberResolver{st: st},
		AlertAcker: alertAckerFunc(func(ctx context.Context, alertID, memberID string) (feishu.AlertCardData, error) {
			return ackerDelegate.AckAlert(ctx, alertID, memberID)
		}),
		Audit: feishu.NewAuditSink(aud),
	})
	if err != nil {
		t.Fatalf("new feishu connector: %v", err)
	}
	t.Cleanup(conn.Close)

	callbackSrv := httptest.NewServer(conn.Callbacks)
	t.Cleanup(callbackSrv.Close)

	if cfg.DeepLinks.NativeScheme == "" {
		cfg.DeepLinks = links
	}
	alSvc, err := alerts.New(st, cfg, alerts.Deps{
		OnDuty:  alerts.NewOnDutyReader(odSvc),
		Roles:   alerts.NewPolicyRoleDirectory(pol),
		Audit:   alerts.NewAuditLogSink(aud),
		Feishu:  alerts.NewFeishuClientDelivery(conn.Client, conn.Throttler, links),
		Push:    push,
		Metrics: alertMet,
		Now:     clk.Now,
	})
	if err != nil {
		t.Fatalf("new alerts service: %v", err)
	}
	ackerDelegate = alerts.NewFeishuAlertAcker(alSvc)

	hubAgg := hubstatus.New(hubstatus.Options{
		Alerts: alerts.NewHubStatusAlertsSource(alSvc),
		OnDuty: onduty.NewHubStatusSource(odSvc, "oc_admins"),
		Now:    clk.Now,
	})

	return &wp182Env{
		t:           t,
		ctx:         ctx,
		dir:         dir,
		dbPath:      dbPath,
		clock:       clk,
		store:       st,
		audit:       aud,
		policy:      pol,
		metricsReg:  reg,
		alertMet:    alertMet,
		fakeFeishu:  ff,
		feishuConn:  conn,
		callbackSrv: callbackSrv,
		push:        push,
		ondutySvc:   odSvc,
		alertsSvc:   alSvc,
		alertsRPC:   alerts.NewAdminHandler(alSvc),
		ondutyRPC:   onduty.NewAdminHandler(odSvc),
		hubAgg:      hubAgg,
	}
}

type alertAckerFunc func(ctx context.Context, alertID, memberID string) (feishu.AlertCardData, error)

func (f alertAckerFunc) AckAlert(ctx context.Context, alertID, memberID string) (feishu.AlertCardData, error) {
	return f(ctx, alertID, memberID)
}

func (e *wp182Env) seedPrimaryBackupRoster(tz, startDate, handoff string) {
	e.t.Helper()
	_, err := e.ondutySvc.SaveOnDutyRoster(e.ctx, onduty.SaveRosterInput{
		ActorID:    "mem_admin1",
		ClientKind: string(identity.ClientKindMacOS),
		Roster: onduty.Roster{
			Name:                   "Hub On-Duty",
			Timezone:               tz,
			Rotation:               onduty.RotationWeekly,
			HandoffTime:            handoff,
			Enabled:                true,
			WeeklyStartDate:        startDate,
			WeeklyPrimaryMemberIDs: []string{"mem_primary", "mem_backup"},
			WeeklyBackupMemberIDs:  []string{"mem_backup", "mem_admin1"},
		},
	})
	if err != nil {
		e.t.Fatalf("seed weekly roster: %v", err)
	}
}

func (e *wp182Env) sentCardRecipients() []string {
	cards := e.fakeFeishu.SentCards()
	out := make([]string, 0, len(cards))
	for _, c := range cards {
		out = append(out, c.ReceiveID)
	}
	return out
}

func (e *wp182Env) countAlertsInDB() int {
	e.t.Helper()
	var n int
	if err := e.store.Read(e.ctx, func(r *store.Reader) error {
		return r.QueryRowContext(e.ctx, `SELECT COUNT(*) FROM alert`).Scan(&n)
	}); err != nil {
		e.t.Fatalf("count alert rows: %v", err)
	}
	return n
}

func (e *wp182Env) auditActorsForAction(action, target string) []string {
	e.t.Helper()
	var actors []string
	if err := e.store.Read(e.ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(e.ctx, `SELECT actor FROM audit WHERE action = ? AND target = ? ORDER BY seq ASC`, action, target)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var a string
			if err := rows.Scan(&a); err != nil {
				return err
			}
			actors = append(actors, a)
		}
		return rows.Err()
	}); err != nil {
		e.t.Fatalf("query audit: %v", err)
	}
	return actors
}

// WP-182 Acceptance (a):
// Critical `backup_failed` reaches primary only at t=0 -> backup at t=10m -> all admins at t=20m;
// warning escalates at t=30m & t=40m; info sends 0 notifications.
func TestWP182AcceptanceA_EscalationTimelinesAndInfoSilence(t *testing.T) {
	start := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	env := newWP182Env(t, start, alerts.Config{})
	env.seedPrimaryBackupRoster("UTC", "2026-12-14", "09:00")

	// --- 1. Info alert: stored in inbox ONLY, sends ZERO Feishu DM or push notifications ---
	infoRes, err := env.alertsSvc.Raise(env.ctx, alerts.RaiseInput{
		Kind:       alerts.KindNodeOffline,
		Severity:   alerts.SeverityInfo,
		Source:     "nodes",
		SubjectRef: "nod_idle_1",
		DedupeKey:  "node_offline:nod_idle_1",
	})
	if err != nil {
		t.Fatalf("raise info alert: %v", err)
	}
	if infoRes.Notified || infoRes.Alert.NextEscalationAt != nil {
		t.Fatalf("info alert must not notify or schedule escalation: %+v", infoRes)
	}
	if len(env.fakeFeishu.SentCards()) != 0 || len(env.push.Messages()) != 0 {
		t.Fatalf("info alert sent notifications: cards=%d push=%d", len(env.fakeFeishu.SentCards()), len(env.push.Messages()))
	}

	// --- 2. Critical backup_failed: t=0 primary -> t=10m backup -> t=20m all admins ---
	critRes, err := env.alertsSvc.Raise(env.ctx, alerts.RaiseInput{
		Kind:       alerts.KindBackupFailed,
		Severity:   alerts.SeverityCritical,
		Source:     "backup",
		SubjectRef: "bkt_s3_prod",
		DedupeKey:  "backup_failed:nightly:bkt_s3_prod",
		Detail:     map[string]any{"reason": "disk-small offsite copy failed"},
	})
	if err != nil {
		t.Fatalf("raise critical alert: %v", err)
	}
	if !critRes.Notified || !slices.Equal(critRes.Recipients, []string{"mem_primary"}) {
		t.Fatalf("t=0 critical recipients = %v, want [mem_primary]", critRes.Recipients)
	}
	if got := env.sentCardRecipients(); !slices.Equal(got, []string{"ou_primary"}) {
		t.Fatalf("t=0 Feishu cards = %v, want [ou_primary]", got)
	}

	// At t=9m59s: no escalation yet.
	env.clock.Advance(9*time.Minute + 59*time.Second)
	tick, err := env.alertsSvc.TickEscalations(env.ctx)
	if err != nil {
		t.Fatalf("tick at 9m59s: %v", err)
	}
	if len(tick.Escalated) != 0 {
		t.Fatalf("unexpected escalation at 9m59s: %+v", tick)
	}

	// At t=10m00s: escalates to backup only.
	env.clock.Advance(1 * time.Second)
	tick, err = env.alertsSvc.TickEscalations(env.ctx)
	if err != nil {
		t.Fatalf("tick at 10m: %v", err)
	}
	if len(tick.Escalated) != 1 || tick.Escalated[0].ToLevel != alerts.EscalationBackup ||
		!slices.Equal(tick.Escalated[0].Recipients, []string{"mem_backup"}) {
		t.Fatalf("t=10m escalation = %+v, want backup [mem_backup]", tick.Escalated)
	}
	if got := env.sentCardRecipients(); !slices.Equal(got, []string{"ou_primary", "ou_backup"}) {
		t.Fatalf("t=10m Feishu cards = %v, want [ou_primary ou_backup]", got)
	}

	// At t=19m59s: no level-2 escalation yet.
	env.clock.Advance(9*time.Minute + 59*time.Second)
	tick, err = env.alertsSvc.TickEscalations(env.ctx)
	if err != nil {
		t.Fatalf("tick at 19m59s: %v", err)
	}
	if len(tick.Escalated) != 0 {
		t.Fatalf("unexpected escalation at 19m59s: %+v", tick)
	}

	// At t=20m00s: escalates to ALL active admins/super_admins (mem_admin1 + mem_admin2).
	env.clock.Advance(1 * time.Second)
	tick, err = env.alertsSvc.TickEscalations(env.ctx)
	if err != nil {
		t.Fatalf("tick at 20m: %v", err)
	}
	if len(tick.Escalated) != 1 || tick.Escalated[0].ToLevel != alerts.EscalationAllAdmins ||
		!slices.Equal(tick.Escalated[0].Recipients, []string{"mem_admin1", "mem_admin2"}) {
		t.Fatalf("t=20m escalation = %+v, want all admins [mem_admin1 mem_admin2]", tick.Escalated)
	}
	if got := env.sentCardRecipients(); !slices.Equal(got, []string{"ou_primary", "ou_backup", "ou_admin1", "ou_admin2"}) {
		t.Fatalf("t=20m Feishu cards = %v, want [ou_primary ou_backup ou_admin1 ou_admin2]", got)
	}
	// NextEscalationAt is now cleared; further ticks do nothing for this alert.
	critAfter, err := env.alertsSvc.GetAlert(env.ctx, critRes.Alert.ID)
	if err != nil {
		t.Fatalf("get critical alert: %v", err)
	}
	if critAfter.NextEscalationAt != nil || critAfter.EscalationLevel != alerts.EscalationAllAdmins {
		t.Fatalf("expected cleared deadline at level 2, got %+v", critAfter)
	}

	// --- 3. Warning alert: t=0 primary -> t=30m backup -> t=40m all admins ---
	cardsBeforeWarn := len(env.fakeFeishu.SentCards())
	warnRes, err := env.alertsSvc.Raise(env.ctx, alerts.RaiseInput{
		Kind:       alerts.KindCleanupFailed,
		Severity:   alerts.SeverityWarning,
		Source:     "cleanup",
		SubjectRef: "cln_run_1",
		DedupeKey:  "cleanup_failed:level1",
	})
	if err != nil {
		t.Fatalf("raise warning alert: %v", err)
	}
	if !slices.Equal(warnRes.Recipients, []string{"mem_primary"}) {
		t.Fatalf("warning t=0 recipients = %v, want [mem_primary]", warnRes.Recipients)
	}

	// At t=+29m59s: NOT escalated yet!
	env.clock.Advance(29*time.Minute + 59*time.Second)
	tick, err = env.alertsSvc.TickEscalations(env.ctx)
	if err != nil {
		t.Fatalf("warning tick at 29m59s: %v", err)
	}
	if len(tick.Escalated) != 0 {
		t.Fatalf("warning escalated prematurely at 29m59s: %+v", tick)
	}

	// At t=+30m00s: escalates to backup.
	env.clock.Advance(1 * time.Second)
	tick, err = env.alertsSvc.TickEscalations(env.ctx)
	if err != nil {
		t.Fatalf("warning tick at 30m: %v", err)
	}
	if len(tick.Escalated) != 1 || tick.Escalated[0].AlertID != warnRes.Alert.ID ||
		tick.Escalated[0].ToLevel != alerts.EscalationBackup ||
		!slices.Equal(tick.Escalated[0].Recipients, []string{"mem_backup"}) {
		t.Fatalf("warning t=30m escalation = %+v, want backup", tick.Escalated)
	}

	// At t=+40m00s: escalates to all admins.
	env.clock.Advance(10 * time.Minute)
	tick, err = env.alertsSvc.TickEscalations(env.ctx)
	if err != nil {
		t.Fatalf("warning tick at 40m: %v", err)
	}
	if len(tick.Escalated) != 1 || tick.Escalated[0].AlertID != warnRes.Alert.ID ||
		tick.Escalated[0].ToLevel != alerts.EscalationAllAdmins ||
		!slices.Equal(tick.Escalated[0].Recipients, []string{"mem_admin1", "mem_admin2"}) {
		t.Fatalf("warning t=40m escalation = %+v, want all admins", tick.Escalated)
	}
	warnCards := env.sentCardRecipients()[cardsBeforeWarn:]
	if !slices.Equal(warnCards, []string{"ou_primary", "ou_backup", "ou_admin1", "ou_admin2"}) {
		t.Fatalf("warning Feishu cards = %v", warnCards)
	}

	// Info alert is still present in P18 inbox even though it sent 0 notifications.
	adminCtx := identity.WithSession(env.ctx, identity.Session{MemberID: "mem_admin1", ClientKind: identity.ClientKindMacOS})
	inbox, err := env.alertsRPC.ListAlerts(adminCtx, &v1.ListAlertsRequest{State: v1.AlertState_ALERT_STATE_OPEN})
	if err != nil {
		t.Fatalf("ListAlerts: %v", err)
	}
	if len(inbox.GetAlerts()) != 3 || inbox.GetCounts().GetCritical() != 1 || inbox.GetCounts().GetWarning() != 1 || inbox.GetCounts().GetInfo() != 1 {
		t.Fatalf("unexpected inbox counts: len=%d counts=%+v", len(inbox.GetAlerts()), inbox.GetCounts())
	}

	// Verify Prometheus metrics output includes guild_alerts_open{severity}.
	var buf bytes.Buffer
	if err := env.metricsReg.WriteText(&buf); err != nil {
		t.Fatalf("scrape metrics: %v", err)
	}
	promText := buf.String()
	for _, wantLine := range []string{
		`guild_alerts_open{severity="critical"} 1`,
		`guild_alerts_open{severity="warning"} 1`,
		`guild_alerts_open{severity="info"} 1`,
	} {
		if !strings.Contains(promText, wantLine) {
			t.Fatalf("Prometheus output missing %q:\n%s", wantLine, promText)
		}
	}
}

// WP-182 Acceptance (b):
// Acking at t=5m (both via RPC and via Feishu card callback) stops all escalation, updates cards
// in place, observes guild_alert_ack_seconds, and writes audit row with actor.
func TestWP182AcceptanceB_AckViaRPCAndFeishuCallbackStopsEscalation(t *testing.T) {
	start := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	env := newWP182Env(t, start, alerts.Config{})
	env.seedPrimaryBackupRoster("UTC", "2026-12-14", "09:00")

	// --- Case 1: Ack via RPC at t=5m ---
	r1, err := env.alertsSvc.Raise(env.ctx, alerts.RaiseInput{
		Kind:       alerts.KindBackupFailed,
		Severity:   alerts.SeverityCritical,
		Source:     "backup",
		SubjectRef: "bkt_1",
		DedupeKey:  "backup_failed:rpc_ack",
	})
	if err != nil {
		t.Fatalf("raise alert 1: %v", err)
	}
	env.clock.Advance(5 * time.Minute)

	primaryCtx := identity.WithSession(env.ctx, identity.Session{
		MemberID:   "mem_primary",
		ClientKind: identity.ClientKindMacOS,
		DeviceID:   "dev_mac_primary",
	})
	ackResp, err := env.alertsRPC.AckAlert(primaryCtx, &v1.AckAlertRequest{
		IdempotencyKey: "idem-ack-1",
		AlertId:        r1.Alert.ID,
	})
	if err != nil {
		t.Fatalf("RPC AckAlert by routed primary: %v", err)
	}
	if ackResp.GetAlert().GetState() != v1.AlertState_ALERT_STATE_ACKED ||
		ackResp.GetAlert().GetAckedBy().GetMemberId() != "mem_primary" {
		t.Fatalf("unexpected acked alert: %+v", ackResp.GetAlert())
	}

	// Verify audit row recorded with actor = mem_primary.
	if actors := env.auditActorsForAction(alerts.AuditActionAcked, r1.Alert.ID); !slices.Equal(actors, []string{"mem_primary"}) {
		t.Fatalf("audit actors for RPC ack = %v, want [mem_primary]", actors)
	}

	// --- Case 2: Ack via Feishu card callback at t=5m (and refusal for unauthorized bystander) ---
	r2, err := env.alertsSvc.Raise(env.ctx, alerts.RaiseInput{
		Kind:       alerts.KindDevinfoVerifyFailed,
		Severity:   alerts.SeverityCritical,
		Source:     "devinfo",
		SubjectRef: "commit_abc",
		DedupeKey:  "devinfo_verify_failed:callback_ack",
	})
	if err != nil {
		t.Fatalf("raise alert 2: %v", err)
	}
	cards := env.fakeFeishu.SentCards()
	if len(cards) < 2 {
		t.Fatalf("expected 2 sent alert cards, got %d", len(cards))
	}
	card2MsgID := cards[len(cards)-1].MessageID

	env.clock.Advance(5 * time.Minute)

	// Unauthorized non-admin bystander clicking Acknowledge on Feishu card MUST be refused.
	status, body, err := env.fakeFeishu.TriggerCardAction(env.ctx, env.callbackSrv.URL, testkit.FeishuCardAction{
		EventID:       "ev_unauth_1",
		OpenID:        "ou_bystander",
		OpenMessageID: card2MsgID,
		ActionTag:     "button",
		ActionValue:   map[string]any{"action": "alert.ack", "alert_id": r2.Alert.ID},
	})
	if err != nil || status != 200 {
		t.Fatalf("unauthorized callback failed: status=%d err=%v", status, err)
	}
	var unauthResp feishu.CardCallbackResponse
	if err := json.Unmarshal(body, &unauthResp); err != nil {
		t.Fatalf("decode unauthorized callback response: %v", err)
	}
	if unauthResp.Toast == nil || unauthResp.Toast.Type != "error" {
		t.Fatalf("expected error toast for unauthorized bystander, got %+v", unauthResp)
	}
	if alCheck, _ := env.alertsSvc.GetAlert(env.ctx, r2.Alert.ID); alCheck.AckedAt != nil {
		t.Fatalf("bystander must not have acknowledged alert: %+v", alCheck)
	}

	// Authorized admin clicking Acknowledge on Feishu card succeeds and updates card in place.
	status, body, err = env.fakeFeishu.TriggerCardAction(env.ctx, env.callbackSrv.URL, testkit.FeishuCardAction{
		EventID:       "ev_ack_ok_1",
		OpenID:        "ou_admin1",
		OpenMessageID: card2MsgID,
		ActionTag:     "button",
		ActionValue:   map[string]any{"action": "alert.ack", "alert_id": r2.Alert.ID},
	})
	if err != nil || status != 200 {
		t.Fatalf("authorized Feishu callback failed: status=%d err=%v body=%s", status, err, string(body))
	}
	var okResp feishu.CardCallbackResponse
	if err := json.Unmarshal(body, &okResp); err != nil {
		t.Fatalf("decode callback response: %v", err)
	}
	if okResp.Toast == nil || okResp.Toast.Type != "success" || okResp.Card == nil {
		t.Fatalf("expected success toast and updated card, got %+v", okResp)
	}

	// Verify alert 2 is acknowledged with cleared next_escalation_at and audited actor mem_admin1.
	al2, err := env.alertsSvc.GetAlert(env.ctx, r2.Alert.ID)
	if err != nil {
		t.Fatalf("get alert 2: %v", err)
	}
	if al2.AckedBy != "mem_admin1" || al2.AckedAt == nil || al2.NextEscalationAt != nil {
		t.Fatalf("unexpected alert 2 state after callback ack: %+v", al2)
	}
	if actors := env.auditActorsForAction(alerts.AuditActionAcked, r2.Alert.ID); len(actors) == 0 || actors[0] != "mem_admin1" {
		t.Fatalf("expected audit actor mem_admin1 for callback ack, got %v", actors)
	}

	// Advance clock well past t=10m and t=20m: ZERO escalations occur for either alert!
	cardsBeforeAdvance := len(env.fakeFeishu.SentCards())
	env.clock.Advance(30 * time.Minute)
	tick, err := env.alertsSvc.TickEscalations(env.ctx)
	if err != nil {
		t.Fatalf("tick after acks: %v", err)
	}
	if len(tick.Escalated) != 0 || len(env.fakeFeishu.SentCards()) != cardsBeforeAdvance {
		t.Fatalf("acked alerts must never escalate: escalated=%+v cardsBefore=%d cardsNow=%d",
			tick.Escalated, cardsBeforeAdvance, len(env.fakeFeishu.SentCards()))
	}

	// Verify card was updated in place on FakeFeishu AND guild_alert_ack_seconds recorded 2 samples (300s each).
	sentAfter := env.fakeFeishu.SentCards()
	updatedCount := 0
	for _, c := range sentAfter {
		if c.UpdatedCount > 0 {
			updatedCount++
		}
	}
	if updatedCount < 2 {
		t.Fatalf("expected both alert cards updated in place, got %d updated", updatedCount)
	}

	var buf bytes.Buffer
	if err := env.metricsReg.WriteText(&buf); err != nil {
		t.Fatalf("scrape metrics: %v", err)
	}
	if !strings.Contains(buf.String(), "guild_alert_ack_seconds_count 2") {
		t.Fatalf("expected guild_alert_ack_seconds_count 2 in metrics:\n%s", buf.String())
	}

	// Verify audit hash chain stays completely valid.
	if rep, err := audit.Verify(env.ctx, env.store); err != nil || !rep.OK {
		t.Fatalf("audit chain verify failed: rep=%+v err=%v", rep, err)
	}
}

// WP-182 Acceptance (c):
// Same dedupe_key raised 5 times in 30 minutes -> 1 row with count=5 and 1 notification.
func TestWP182AcceptanceC_DedupeFiveRaisesOneRowOneNotification(t *testing.T) {
	start := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	env := newWP182Env(t, start, alerts.Config{})
	env.seedPrimaryBackupRoster("UTC", "2026-12-14", "09:00")

	var firstID string
	for i := 1; i <= 5; i++ {
		if i > 1 {
			env.clock.Advance(5 * time.Minute) // 0m, 5m, 10m, 15m, 20m (all inside 30m)
		}
		res, err := env.alertsSvc.Raise(env.ctx, alerts.RaiseInput{
			Kind:       alerts.KindArchivePushFailed,
			Severity:   alerts.SeverityWarning,
			Source:     "archive/remote",
			SubjectRef: "prj_alpha",
			DedupeKey:  "archive_push_failed:prj_alpha",
			Detail:     map[string]any{"attempt": i},
		})
		if err != nil {
			t.Fatalf("raise #%d: %v", i, err)
		}
		if i == 1 {
			firstID = res.Alert.ID
			if res.Deduplicated || !res.Notified {
				t.Fatalf("first raise must notify and not be deduplicated: %+v", res)
			}
		} else {
			if res.Alert.ID != firstID || !res.Deduplicated || res.Notified {
				t.Fatalf("raise #%d must deduplicate silently onto %s: %+v", i, firstID, res)
			}
		}
		if res.Alert.Count != int32(i) {
			t.Fatalf("raise #%d count = %d, want %d", i, res.Alert.Count, i)
		}
	}

	if gotRows := env.countAlertsInDB(); gotRows != 1 {
		t.Fatalf("alert table row count = %d, want 1", gotRows)
	}
	if gotCards := len(env.fakeFeishu.SentCards()); gotCards != 1 {
		t.Fatalf("Feishu notification count = %d, want 1", gotCards)
	}
	if gotPush := len(env.push.Messages()); gotPush != 1 {
		t.Fatalf("push notification count = %d, want 1", gotPush)
	}
}

// WP-182 Acceptance (d):
// No roster (and gap slot) -> all admins notified immediately and GetOnDutyNow / HubStatus.on_duty
// reports `none`.
func TestWP182AcceptanceD_NoRosterAndGapSlotNotifyAllAdminsAndReportNone(t *testing.T) {
	start := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	env := newWP182Env(t, start, alerts.Config{})

	// --- Subcase 1: No roster configured at all ---
	odNow, err := env.ondutySvc.GetOnDutyNow(env.ctx)
	if err != nil {
		t.Fatalf("GetOnDutyNow (no roster): %v", err)
	}
	if odNow.RosterConfigured || odNow.RosterState != onduty.RosterStateNone || odNow.EffectiveStatus() != onduty.StatusNone {
		t.Fatalf("expected no roster -> none, got %+v", odNow)
	}
	hs := env.hubAgg.SnapshotForMember(env.ctx, "mem_admin1", true)
	if hs.GetOnDuty().GetRosterConfigured() || hs.GetOnDuty().GetPrimary() != nil {
		t.Fatalf("expected HubStatus.on_duty unconfigured/none, got %+v", hs.GetOnDuty())
	}
	det := env.hubAgg.Details(env.ctx)
	if det.OnDuty.RosterState != hubstatus.RosterStateNone {
		t.Fatalf("HubStatus OnDuty.RosterState = %q, want %q", det.OnDuty.RosterState, hubstatus.RosterStateNone)
	}

	resNoRoster, err := env.alertsSvc.Raise(env.ctx, alerts.RaiseInput{
		Kind:       alerts.KindBackupFailed,
		Severity:   alerts.SeverityCritical,
		Source:     "backup",
		SubjectRef: "bkt_local",
		DedupeKey:  "backup_failed:no_roster",
	})
	if err != nil {
		t.Fatalf("raise with no roster: %v", err)
	}
	if resNoRoster.Alert.EscalationLevel != alerts.EscalationAllAdmins ||
		resNoRoster.Alert.NextEscalationAt != nil ||
		!slices.Equal(resNoRoster.Recipients, []string{"mem_admin1", "mem_admin2"}) {
		t.Fatalf("expected immediate all-admin routing with no roster, got %+v", resNoRoster)
	}
	if got := env.sentCardRecipients(); !slices.Equal(got, []string{"ou_admin1", "ou_admin2"}) {
		t.Fatalf("Feishu recipients with no roster = %v, want [ou_admin1 ou_admin2]", got)
	}

	// --- Subcase 2: Roster exists, but current time falls inside an uncovered gap ---
	baseMs := start.UnixMilli()
	hour := time.Hour.Milliseconds()
	saveRes, err := env.ondutySvc.SaveOnDutyRoster(env.ctx, onduty.SaveRosterInput{
		ActorID:    "mem_admin1",
		ClientKind: string(identity.ClientKindMacOS),
		Roster: onduty.Roster{
			Name:     "Custom Gap Roster",
			Timezone: "UTC",
			Rotation: onduty.RotationCustom,
			Enabled:  true,
		},
		// Slot starts 2 hours in the future, leaving [now, now+2h) as an intentional gap.
		Slots: []onduty.Slot{
			{MemberID: "mem_primary", Kind: onduty.SlotKindPrimary, StartsAt: baseMs + 2*hour, EndsAt: baseMs + 10*hour},
		},
	})
	if err != nil {
		t.Fatalf("save custom gap roster: %v", err)
	}
	if len(saveRes.GapWarnings) == 0 {
		t.Fatalf("expected explicit gap warning when saving roster with current gap")
	}

	odGap, err := env.ondutySvc.GetOnDutyNow(env.ctx)
	if err != nil {
		t.Fatalf("GetOnDutyNow during gap: %v", err)
	}
	if !odGap.RosterConfigured || odGap.RosterState != onduty.RosterStateGap || odGap.Primary != nil || odGap.EffectiveStatus() != onduty.StatusNone {
		t.Fatalf("expected gap / none status during gap, got %+v", odGap)
	}
	hsGap := env.hubAgg.SnapshotForMember(env.ctx, "mem_admin1", true)
	if hsGap.GetOnDuty().GetPrimary() != nil {
		t.Fatalf("expected HubStatus.on_duty.primary == nil during gap, got %+v", hsGap.GetOnDuty())
	}

	cardsBefore := len(env.fakeFeishu.SentCards())
	resGap, err := env.alertsSvc.Raise(env.ctx, alerts.RaiseInput{
		Kind:       alerts.KindDiskThreshold,
		Severity:   alerts.SeverityWarning,
		Source:     "disk",
		SubjectRef: "data_vol",
		DedupeKey:  "disk_threshold:gap_case",
	})
	if err != nil {
		t.Fatalf("raise during gap: %v", err)
	}
	if resGap.Alert.EscalationLevel != alerts.EscalationAllAdmins ||
		resGap.Alert.NextEscalationAt != nil ||
		!slices.Equal(resGap.Recipients, []string{"mem_admin1", "mem_admin2"}) {
		t.Fatalf("expected immediate all-admin routing during gap, got %+v", resGap)
	}
	gapCards := env.sentCardRecipients()[cardsBefore:]
	if !slices.Equal(gapCards, []string{"ou_admin1", "ou_admin2"}) {
		t.Fatalf("Feishu recipients during gap = %v, want [ou_admin1 ou_admin2]", gapCards)
	}
}

// WP-182 Acceptance (e):
// Weekly roster hands off at 09:00 in roster timezone (Asia/Shanghai) and emits onduty.changed;
// overlapping primaries refused; inactive member refused.
func TestWP182AcceptanceE_AsiaShanghaiHandoffAndValidation(t *testing.T) {
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("load Asia/Shanghai: %v", err)
	}
	// Monday 2026-12-14 08:59:00 Asia/Shanghai (00:59 UTC).
	start := time.Date(2026, 12, 14, 8, 59, 0, 0, shanghai)
	env := newWP182Env(t, start, alerts.Config{})

	// Overlapping primaries refused.
	baseMs := start.UTC().UnixMilli()
	_, err = env.ondutySvc.SaveOnDutyRoster(env.ctx, onduty.SaveRosterInput{
		ActorID:    "mem_admin1",
		ClientKind: string(identity.ClientKindMacOS),
		Roster:     onduty.Roster{Name: "Bad Overlap", Timezone: "Asia/Shanghai", Rotation: onduty.RotationCustom, Enabled: true},
		Slots: []onduty.Slot{
			{MemberID: "mem_primary", Kind: onduty.SlotKindPrimary, StartsAt: baseMs, EndsAt: baseMs + int64(4*time.Hour/time.Millisecond)},
			{MemberID: "mem_backup", Kind: onduty.SlotKindPrimary, StartsAt: baseMs + int64(2*time.Hour/time.Millisecond), EndsAt: baseMs + int64(6*time.Hour/time.Millisecond)},
		},
	})
	if err == nil {
		t.Fatalf("expected overlapping primaries to be refused")
	}

	// Inactive (deactivated) member refused.
	_, err = env.ondutySvc.SaveOnDutyRoster(env.ctx, onduty.SaveRosterInput{
		ActorID:    "mem_admin1",
		ClientKind: string(identity.ClientKindMacOS),
		Roster: onduty.Roster{
			Name:                   "Bad Inactive",
			Timezone:               "Asia/Shanghai",
			Rotation:               onduty.RotationWeekly,
			HandoffTime:            "09:00",
			Enabled:                true,
			WeeklyStartDate:        "2026-12-07",
			WeeklyPrimaryMemberIDs: []string{"mem_inactive"},
		},
	})
	if err == nil {
		t.Fatalf("expected inactive member to be refused")
	}

	// Save valid weekly roster starting 2026-12-07 09:00 Asia/Shanghai.
	env.seedPrimaryBackupRoster("Asia/Shanghai", "2026-12-07", "09:00")

	// Alert raised at 08:59 Asia/Shanghai routes to week-0 primary (mem_primary).
	rBefore, err := env.alertsSvc.Raise(env.ctx, alerts.RaiseInput{
		Kind:      alerts.KindMissedSchedule,
		Severity:  alerts.SeverityWarning,
		DedupeKey: "missed_schedule:before_handoff",
	})
	if err != nil {
		t.Fatalf("raise before handoff: %v", err)
	}
	if !slices.Equal(rBefore.Recipients, []string{"mem_primary"}) {
		t.Fatalf("before 09:00 Asia/Shanghai primary = %v, want [mem_primary]", rBefore.Recipients)
	}

	// Advance 1 minute to exact 09:00:00 Asia/Shanghai -> handoff switches to week-1 primary (mem_backup) and emits onduty.changed.
	env.clock.Advance(1 * time.Minute)
	hr, err := env.ondutySvc.TickHandoff(env.ctx)
	if err != nil {
		t.Fatalf("TickHandoff at 09:00 Asia/Shanghai: %v", err)
	}
	if !hr.Changed || hr.Current.Primary == nil || hr.Current.Primary.MemberID != "mem_backup" {
		t.Fatalf("expected handoff to mem_backup at 09:00 Asia/Shanghai, got %+v", hr)
	}

	var eventCount int
	if err := env.store.Read(env.ctx, func(r *store.Reader) error {
		return r.QueryRowContext(env.ctx, `SELECT COUNT(*) FROM event WHERE topic = 'hub' AND type = 'onduty.changed'`).Scan(&eventCount)
	}); err != nil {
		t.Fatalf("count onduty.changed events: %v", err)
	}
	if eventCount != 2 {
		t.Fatalf("expected 2 onduty.changed events (save + 09:00 handoff), got %d", eventCount)
	}

	// Alert raised at 09:00 Asia/Shanghai routes to the NEW primary (mem_backup)!
	rAfter, err := env.alertsSvc.Raise(env.ctx, alerts.RaiseInput{
		Kind:      alerts.KindMissedSchedule,
		Severity:  alerts.SeverityWarning,
		DedupeKey: "missed_schedule:after_handoff",
	})
	if err != nil {
		t.Fatalf("raise after handoff: %v", err)
	}
	if !slices.Equal(rAfter.Recipients, []string{"mem_backup"}) {
		t.Fatalf("after 09:00 Asia/Shanghai primary = %v, want [mem_backup]", rAfter.Recipients)
	}
}

// WP-182 Acceptance (f):
// Simulated kill -9 / restart at t=7m of a critical alert (reopening the SAME SQLite DB and
// constructing a brand-new alerts.Service) still escalates to backup at exact t=10m and all admins
// at t=20m without double-notifying!
func TestWP182AcceptanceF_CrashRestartAtMinute7EscalatesAtExactMinute10(t *testing.T) {
	start := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	env := newWP182Env(t, start, alerts.Config{})
	env.seedPrimaryBackupRoster("UTC", "2026-12-14", "09:00")

	// t=0: raise critical alert -> primary notified, deadline persisted in SQLite at t+10m.
	res, err := env.alertsSvc.Raise(env.ctx, alerts.RaiseInput{
		Kind:       alerts.KindRestoreDrillFailed,
		Severity:   alerts.SeverityCritical,
		Source:     "backup",
		SubjectRef: "drill_monthly",
		DedupeKey:  "restore_drill_failed",
	})
	if err != nil {
		t.Fatalf("raise critical alert: %v", err)
	}
	if got := env.sentCardRecipients(); !slices.Equal(got, []string{"ou_primary"}) {
		t.Fatalf("t=0 recipients = %v, want [ou_primary]", got)
	}

	// t=7m: simulate hard crash (`kill -9`) by closing store & audit and discarding old Service instances!
	env.clock.Advance(7 * time.Minute)
	if err := env.audit.Close(); err != nil {
		t.Fatalf("close audit before restart: %v", err)
	}
	if err := env.store.Close(); err != nil {
		t.Fatalf("close store before restart: %v", err)
	}

	// Reopen the SAME SQLite DB on a brand-new Service stack (same FakeClock at t=7m, same FakeFeishu).
	st2, err := store.Open(env.ctx, store.Options{
		Path:           env.dbPath,
		CacheSizeBytes: 8 << 20,
		Now:            env.clock.Now,
	})
	if err != nil {
		t.Fatalf("reopen store after crash: %v", err)
	}
	t.Cleanup(func() { _ = st2.Close() })

	aud2, err := audit.Open(st2, audit.Options{
		Dir:          filepath.Join(env.dir, "audit"),
		SegmentFsync: -1,
		Now:          env.clock.Now,
	})
	if err != nil {
		t.Fatalf("reopen audit after crash: %v", err)
	}
	t.Cleanup(func() { _ = aud2.Close() })

	pol2, err := policy.New(env.ctx, policy.Options{Store: st2, Now: env.clock.Now})
	if err != nil {
		t.Fatalf("recreate policy after crash: %v", err)
	}
	od2, err := onduty.New(st2, onduty.Config{HubLocation: time.UTC}, onduty.Deps{
		Roles: onduty.NewPolicyRoleChecker(pol2),
		Audit: onduty.NewAuditLogSink(aud2),
		Now:   env.clock.Now,
	})
	if err != nil {
		t.Fatalf("recreate onduty after crash: %v", err)
	}
	al2, err := alerts.New(st2, alerts.Config{}, alerts.Deps{
		OnDuty: alerts.NewOnDutyReader(od2),
		Roles:  alerts.NewPolicyRoleDirectory(pol2),
		Audit:  alerts.NewAuditLogSink(aud2),
		Feishu: alerts.NewFeishuClientDelivery(env.feishuConn.Client, env.feishuConn.Throttler, feishu.DeepLinkConfig{NativeScheme: "guildhall"}),
		Now:    env.clock.Now,
	})
	if err != nil {
		t.Fatalf("recreate alerts service after crash: %v", err)
	}

	// Immediately upon restart at t=7m: recovery sweep sees deadline at t=10m -> does NOT fire early or re-send primary.
	tick7, err := al2.TickEscalations(env.ctx)
	if err != nil {
		t.Fatalf("recovery tick at t=7m: %v", err)
	}
	if len(tick7.Escalated) != 0 || len(env.fakeFeishu.SentCards()) != 1 {
		t.Fatalf("restart at t=7m must not escalate or double-notify primary: tick=%+v cards=%v", tick7, env.sentCardRecipients())
	}

	// At t=9m59s: still not due.
	env.clock.Advance(2*time.Minute + 59*time.Second)
	tick959, err := al2.TickEscalations(env.ctx)
	if err != nil {
		t.Fatalf("tick at t=9m59s: %v", err)
	}
	if len(tick959.Escalated) != 0 {
		t.Fatalf("escalated 1s early at t=9m59s: %+v", tick959)
	}

	// At EXACT t=10m00s: escalates to backup!
	env.clock.Advance(1 * time.Second)
	tick10, err := al2.TickEscalations(env.ctx)
	if err != nil {
		t.Fatalf("tick at t=10m: %v", err)
	}
	if len(tick10.Escalated) != 1 || tick10.Escalated[0].AlertID != res.Alert.ID ||
		tick10.Escalated[0].ToLevel != alerts.EscalationBackup ||
		!slices.Equal(tick10.Escalated[0].Recipients, []string{"mem_backup"}) {
		t.Fatalf("expected backup escalation at exact t=10m after restart, got %+v", tick10.Escalated)
	}
	if got := env.sentCardRecipients(); !slices.Equal(got, []string{"ou_primary", "ou_backup"}) {
		t.Fatalf("cards at t=10m after restart = %v, want [ou_primary ou_backup]", got)
	}

	// At t=20m00s: escalates to all admins!
	env.clock.Advance(10 * time.Minute)
	tick20, err := al2.TickEscalations(env.ctx)
	if err != nil {
		t.Fatalf("tick at t=20m: %v", err)
	}
	if len(tick20.Escalated) != 1 || tick20.Escalated[0].ToLevel != alerts.EscalationAllAdmins ||
		!slices.Equal(tick20.Escalated[0].Recipients, []string{"mem_admin1", "mem_admin2"}) {
		t.Fatalf("expected all-admins escalation at t=20m after restart, got %+v", tick20.Escalated)
	}
}
