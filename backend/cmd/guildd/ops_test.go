package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/config"
	"github.com/CodeByVoid/guildhall/backend/internal/disk"
	"github.com/CodeByVoid/guildhall/backend/internal/hubstatus"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/mempressure"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
)

type recordingAlertRaiser struct {
	mu     sync.Mutex
	alerts []hubstatus.AlertOccurrence
}

func (r *recordingAlertRaiser) Raise(_ context.Context, occ hubstatus.AlertOccurrence) error {
	r.mu.Lock()
	r.alerts = append(r.alerts, occ)
	r.mu.Unlock()
	return nil
}

func (r *recordingAlertRaiser) Snapshot() []hubstatus.AlertOccurrence {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]hubstatus.AlertOccurrence(nil), r.alerts...)
}

type staticWindowSrc struct{ snap hubstatus.WindowSnapshot }

func (s staticWindowSrc) WindowSnapshot(context.Context) hubstatus.WindowSnapshot { return s.snap }

type staticUPSSrc struct{ snap hubstatus.UPSSnapshot }

func (s staticUPSSrc) UPSSnapshot(context.Context) hubstatus.UPSSnapshot { return s.snap }

type switchableFeishuClient struct {
	mu   sync.Mutex
	user identity.FeishuUserInfo
	tok  identity.FeishuUserToken
}

func (f *switchableFeishuClient) SetUser(u identity.FeishuUserInfo) {
	f.mu.Lock()
	f.user = u
	f.mu.Unlock()
}

func (f *switchableFeishuClient) AuthorizeURL(params identity.FeishuAuthorizeParams) (string, error) {
	u := url.URL{Scheme: "https", Host: "fake.feishu.local", Path: "/authorize"}
	q := u.Query()
	q.Set("state", params.State)
	q.Set("redirect_uri", params.RedirectURI)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func (f *switchableFeishuClient) ExchangeCode(_ context.Context, _, _, _ string) (identity.FeishuUserToken, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tok, nil
}

func (f *switchableFeishuClient) GetUserInfo(_ context.Context, _ string) (identity.FeishuUserInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.user, nil
}

func (f *switchableFeishuClient) ListOrgUsers(_ context.Context) ([]identity.FeishuUserInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return []identity.FeishuUserInfo{f.user}, nil
}

// Acceptance (WP-130): When guildd restarts after an internal watchdog stall exit (persisted marker
// under $GH/run/), it raises a `watchdog_restart` alert via AlertRaiser on boot, audits the restart,
// and removes the marker so subsequent clean boots do not duplicate it.
func TestInternalWatchdogRestartMarkerRaisesAlertOnBoot(t *testing.T) {
	root := t.TempDir()
	cfgPath := writeConfig(t, root, "127.0.0.1:0")
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	masterKey := newRandomMasterKey(t)

	startOnce := func(raiser *recordingAlertRaiser) (*daemon, context.CancelFunc, chan error) {
		t.Helper()
		d := newDaemon(cfg, slog.New(slog.DiscardHandler))
		d.probe = fakeProbe{memBytes: 8 << 30, volBytes: 512 * 1000 * 1000 * 1000}
		d.keychain = secrets.NewMemoryKeychainProvider(masterKey)
		d.watchdogAlerts = raiser
		addrCh := make(chan string, 1)
		d.onListen = func(a net.Addr) { addrCh <- a.String() }
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- d.Run(ctx) }()
		select {
		case <-addrCh:
			return d, cancel, done
		case err := <-done:
			cancel()
			t.Fatalf("daemon exited before listening: %v", err)
		case <-time.After(5 * time.Second):
			cancel()
			t.Fatal("daemon timed out before listening")
		}
		return nil, cancel, done
	}

	// Boot 1: normal start -> no watchdog_restart alert; simulate stall marker write before exit.
	r1 := &recordingAlertRaiser{}
	d1, cancel1, done1 := startOnce(r1)
	if got := r1.Snapshot(); len(got) != 0 {
		cancel1()
		<-done1
		t.Fatalf("clean boot 1 raised unexpected alerts: %+v", got)
	}
	boot1ID := d1.bootID
	if err := d1.recordWatchdogStall(35 * time.Second); err != nil {
		cancel1()
		<-done1
		t.Fatalf("recordWatchdogStall: %v", err)
	}
	if _, err := os.Stat(watchdogMarkerPath(root)); err != nil {
		cancel1()
		<-done1
		t.Fatalf("watchdog stall marker missing: %v", err)
	}
	cancel1()
	if err := <-done1; err != nil {
		t.Fatalf("boot 1 shutdown: %v", err)
	}

	// Boot 2: detects persisted stall marker -> raises `watchdog_restart` alert and deletes marker.
	r2 := &recordingAlertRaiser{}
	d2, cancel2, done2 := startOnce(r2)
	alerts := r2.Snapshot()
	if len(alerts) != 1 {
		cancel2()
		<-done2
		t.Fatalf("boot 2 alerts = %+v, want 1 watchdog_restart alert", alerts)
	}
	al := alerts[0]
	if al.Kind != "watchdog_restart" || al.Severity != "warning" || al.Detail["previous_boot_id"] != boot1ID || al.SubjectRef != d2.bootID {
		cancel2()
		<-done2
		t.Fatalf("unexpected watchdog_restart alert: %+v", al)
	}
	if _, err := os.Stat(watchdogMarkerPath(root)); !os.IsNotExist(err) {
		cancel2()
		<-done2
		t.Fatalf("watchdog stall marker should be consumed after boot 2, stat err=%v", err)
	}

	// Verify audit chain records hub.watchdog_restarted cleanly.
	rep, err := audit.Verify(context.Background(), d2.store)
	if err != nil || !rep.OK {
		cancel2()
		<-done2
		t.Fatalf("audit.Verify = %+v err=%v", rep, err)
	}
	var wdAuditCount int
	_ = d2.store.Read(context.Background(), func(r *store.Reader) error {
		return r.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM audit WHERE action = 'hub.watchdog_restarted'`).Scan(&wdAuditCount)
	})
	if wdAuditCount != 1 {
		cancel2()
		<-done2
		t.Fatalf("audit hub.watchdog_restarted count = %d, want 1", wdAuditCount)
	}
	cancel2()
	if err := <-done2; err != nil {
		t.Fatalf("boot 2 shutdown: %v", err)
	}

	// Boot 3: clean restart after marker consumed -> 0 watchdog_restart alerts.
	r3 := &recordingAlertRaiser{}
	_, cancel3, done3 := startOnce(r3)
	if got := r3.Snapshot(); len(got) != 0 {
		cancel3()
		<-done3
		t.Fatalf("boot 3 clean restart should not re-raise alert: %+v", got)
	}
	cancel3()
	if err := <-done3; err != nil {
		t.Fatalf("boot 3 shutdown: %v", err)
	}
}

func TestInternalWatchdogRestartLoopTriggersSafeMode(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 12, 13, 20, 0, 0, 0, time.UTC)

	sizes, err := store.SizesForProfile("lean")
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(context.Background(), store.Options{Path: root + "/db/guild.db"}.WithSizes(sizes))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	al, err := audit.Open(st, audit.Options{Dir: root + "/audit"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = al.Close() }()

	raiser := &recordingAlertRaiser{}
	var lastSafe bool
	for i := 1; i <= 5; i++ {
		if err := writeWatchdogStallMarker(root, watchdogStallMarker{
			BootID:      "boot_prev",
			FiredAt:     now.UnixMilli(),
			SinceLastMs: 31000,
			TimeoutMs:   30000,
		}); err != nil {
			t.Fatal(err)
		}
		restarted, safe, err := handleWatchdogRestartOnBoot(context.Background(), root, "boot_cur", now.Add(time.Duration(i)*10*time.Second), raiser, al, slog.New(slog.DiscardHandler))
		if err != nil || !restarted {
			t.Fatalf("iter %d: restarted=%v err=%v", i, restarted, err)
		}
		lastSafe = safe
	}
	if !lastSafe {
		t.Fatalf("5 watchdog restarts in 5 min must trigger safe mode")
	}
	all := raiser.Snapshot()
	if len(all) != 5 || all[4].Severity != "critical" {
		t.Fatalf("5th restart alert severity = %+v, want critical", all[len(all)-1])
	}
}

// Acceptance (WP-130): Full daemon integration test verifying AdminService.GetHubStatus,
// GetOnDutyNow, admin vs non-admin stream HubStatus redaction + affects_me, /healthz power state,
// and /local-admin loopback security + zero secret exposure.
func TestGuilddHubStatusRPCStreamLocalAdminAndHealthz(t *testing.T) {
	root := t.TempDir()
	cfgPath := writeWiringConfig(t, root, "lean")
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	memSamp := &fakeMemSampler{sample: mempressure.Sample{
		Pressure:        mempressure.PressureWarn,
		UsedBytes:       7 << 30,
		TotalBytes:      8 << 30,
		SwapUsedBytes:   2 << 30,
		CompressedBytes: 2500 << 20,
	}}
	diskSamp := &fakeDiskSampler{sample: disk.Sample{
		TotalBytes: 500 * 1000 * 1000 * 1000,
		UsedBytes:  440 * 1000 * 1000 * 1000, // 88% -> LevelHoldBuilds
		FreeBytes:  60 * 1000 * 1000 * 1000,
	}}
	fakeFeishu := &switchableFeishuClient{
		tok: identity.FeishuUserToken{
			AccessToken:      "u-feishu-tok",
			RefreshToken:     "u-feishu-ref",
			ExpiresAt:        time.Now().Add(2 * time.Hour),
			RefreshExpiresAt: time.Now().Add(24 * time.Hour),
		},
	}

	d := newDaemon(cfg, slog.New(slog.DiscardHandler))
	d.probe = fakeProbe{memBytes: 8 << 30, volBytes: 500 * 1000 * 1000 * 1000}
	d.keychain = secrets.NewMemoryKeychainProvider(newRandomMasterKey(t))
	d.feishuClient = fakeFeishu
	d.memSampler = memSamp
	d.diskSampler = diskSamp
	d.memPoll = 25 * time.Millisecond
	d.diskPoll = 25 * time.Millisecond
	d.statusMinInterval = 10 * time.Millisecond
	d.windowSource = staticWindowSrc{snap: hubstatus.WindowSnapshot{
		Enabled:   true,
		Effective: true,
		Active:    true,
		Manual:    true,
		ManualBy:  "Owner Admin",
		Start:     "23:00",
		End:       "03:00",
		State:     v1.WindowState_WINDOW_STATE_ACTIVE,
	}}
	d.upsSource = staticUPSSrc{snap: hubstatus.UPSSnapshot{
		Present:     true,
		Name:        "CyberPower 900VA",
		Source:      "battery",
		OnBattery:   true,
		Percent:     62,
		MinutesLeft: 19,
		State:       v1.UpsState_UPS_STATE_ON_BATTERY,
	}}

	addrCh := make(chan string, 1)
	d.onListen = func(a net.Addr) { addrCh <- a.String() }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	defer func() {
		cancel()
		<-done
	}()

	var httpAddr string
	select {
	case httpAddr = <-addrCh:
	case err := <-done:
		t.Fatalf("daemon stopped early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("daemon listen timeout")
	}

	// Seed owner (admin), regular non-admin member, on-duty roster, alert, waiting turn, and a secret.
	nowMs := time.Now().UTC().UnixMilli()
	secretSentinel := "sk-ant-never-expose-localadmin-secret-98765"
	privateSentinel := "TOP_SECRET_PRIVATE_THREAD_MESSAGE_XYZ"

	if err := d.secretsStore.Put(ctx, "providers/test_key", secrets.NewSecret(secretSentinel)); err != nil {
		t.Fatalf("secrets.Put: %v", err)
	}
	err = d.store.Tx(ctx, func(w *store.Writer) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT INTO organization (id, name, kind, created_at) VALUES ('org_1', 'Guild', 'company', ?)`, []any{nowMs}},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_admin', 'ou_adm', 'Owner Admin', 'en', 'active')`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_user', 'ou_usr', 'Regular Dev', 'en', 'active')`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_bak', 'ou_bak', 'Backup Ops', 'en', 'active')`, nil},
			{`INSERT INTO hub_owner (id, member_id, since) VALUES (1, 'mem_admin', ?)`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at) VALUES ('mem_admin', 'super_admin', 'all', 'test', ?)`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at) VALUES ('mem_user', 'member', 'all', 'test', ?)`, []any{nowMs}},
			{`INSERT INTO on_duty_roster (id, name, timezone, rotation, handoff_time, enabled, updated_at) VALUES ('odr_1', 'Main', 'UTC', 'weekly', '09:00', 1, ?)`, []any{nowMs}},
			{`INSERT INTO on_duty_slot (id, roster_id, member_id, kind, starts_at, ends_at) VALUES ('ods_p', 'odr_1', 'mem_admin', 'primary', ?, ?)`, []any{nowMs - 3600_000, nowMs + 3600_000}},
			{`INSERT INTO on_duty_slot (id, roster_id, member_id, kind, starts_at, ends_at) VALUES ('ods_b', 'odr_1', 'mem_bak', 'backup', ?, ?)`, []any{nowMs - 3600_000, nowMs + 3600_000}},
			{`INSERT INTO alert (id, kind, severity, source, subject_ref, title_key, created_at, last_seen_at, dedupe_key, count) VALUES ('alr_1', 'ups_on_battery', 'critical', 'C23', 'hub', 'alert.ups', ?, ?, 'ups', 1)`, []any{nowMs, nowMs}},
			// Private thread with sensitive message (must never appear in /local-admin).
			{`INSERT INTO thread (id, visibility, creator_id, title, status, created_at, updated_at) VALUES ('thr_priv', 'private', 'mem_user', 'Private Secret', 'Idle', ?, ?)`, []any{nowMs, nowMs}},
			{`INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, state, text, created_at) VALUES ('msg_priv', 'thr_priv', 1, 'mem_user', 'c1', 'user', 'Committed', ?, ?)`, []any{privateSentinel, nowMs}},
			// Waiting coding turn for mem_user -> affects_me includes WINDOW_ACTIVE.
			{`INSERT INTO turn (id, thread_id, initiator_id, state, backend, started_at) VALUES ('trn_wait', 'thr_priv', 'mem_user', 'Waiting', 'claude_code', ?)`, []any{nowMs}},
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

	baseURL := "http://" + httpAddr
	tr := &http.Transport{DisableKeepAlives: true}
	defer tr.CloseIdleConnections()
	hc := &http.Client{
		Transport: tr,
		Timeout:   5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// Sign in both admin and non-admin through the real OAuth flow.
	loginAs := func(openID, name string, port int32) (accessTok, deviceID string) {
		t.Helper()
		fakeFeishu.SetUser(identity.FeishuUserInfo{OpenID: openID, Name: name})
		authCli := guildhallv1connect.NewAuthServiceClient(newConnectClient(tr, baseURL, ""))
		startRes, err := authCli.StartFeishuLogin(ctx, &v1.StartFeishuLoginRequest{
			Platform:     v1.ClientKind_CLIENT_KIND_MACOS,
			RedirectKind: v1.RedirectKind_REDIRECT_KIND_LOOPBACK,
			LoopbackPort: port,
		})
		if err != nil {
			t.Fatalf("StartFeishuLogin(%s): %v", openID, err)
		}
		cbResp, err := hc.Get(baseURL + "/auth/feishu/callback?state=" + url.QueryEscape(startRes.GetState()) + "&code=c1")
		if err != nil {
			t.Fatalf("callback(%s): %v", openID, err)
		}
		_ = cbResp.Body.Close()
		loc, _ := url.Parse(cbResp.Header.Get("Location"))
		loginRes, err := authCli.CompleteLogin(ctx, &v1.CompleteLoginRequest{
			OneTimeCode: loc.Query().Get("code"),
			DeviceInfo:  &v1.DeviceInfo{ClientKind: v1.ClientKind_CLIENT_KIND_MACOS},
		})
		if err != nil {
			t.Fatalf("CompleteLogin(%s): %v", openID, err)
		}
		return loginRes.GetAccessToken(), loginRes.GetDeviceId()
	}

	adminTok, _ := loginAs("ou_adm", "Owner Admin", 19991)
	userTok, userDevID := loginAs("ou_usr", "Regular Dev", 19992)

	// Wait briefly for mem/disk samplers to settle and refresh HubStatus.
	time.Sleep(100 * time.Millisecond)
	d.refreshHubStatus()

	// 1. AdminService.GetHubStatus as admin returns full V6 details.
	adminCli := guildhallv1connect.NewAdminServiceClient(newConnectClient(tr, baseURL, adminTok))
	hsResp, err := adminCli.GetHubStatus(ctx, &v1.GetHubStatusRequest{})
	if err != nil {
		t.Fatalf("AdminService.GetHubStatus: %v", err)
	}
	// Note: alerts includes the seeded critical alert (alr_1) plus the live disk_low warning raised
	// through the wired disk monitor -> alerts.Service path (ADR 0475).
	if hsResp.GetStatus().GetProfile().GetDisplayName() != "8 GB baseline" ||
		hsResp.GetStatus().GetAlerts().GetCritical() != 1 ||
		hsResp.GetStatus().GetAlerts().GetOpen() < 1 ||
		hsResp.GetStatus().GetOnDuty().GetPrimary().GetName() != "Owner Admin" ||
		hsResp.GetStatus().GetOnDuty().GetBackup().GetName() != "Backup Ops" ||
		hsResp.GetStrip().GetActiveAlerts() != hsResp.GetStatus().GetAlerts().GetOpen() ||
		hsResp.GetStrip().GetUpsState() != v1.UpsState_UPS_STATE_ON_BATTERY {
		t.Fatalf("unexpected GetHubStatusResponse: %+v", hsResp)
	}

	// 2. GetOnDutyNow redacts backup & member_id for non-admin.
	userCli := guildhallv1connect.NewAdminServiceClient(newConnectClient(tr, baseURL, userTok))
	odAdmin, err := adminCli.GetOnDutyNow(ctx, &v1.GetOnDutyNowRequest{})
	if err != nil || odAdmin.GetOnDuty().GetBackup().GetName() != "Backup Ops" {
		t.Fatalf("admin GetOnDutyNow = %+v err=%v", odAdmin, err)
	}
	odUser, err := userCli.GetOnDutyNow(ctx, &v1.GetOnDutyNowRequest{})
	if err != nil || odUser.GetOnDuty().GetPrimary().GetName() != "Owner Admin" ||
		odUser.GetOnDuty().GetPrimary().GetMemberId() != "" || odUser.GetOnDuty().GetBackup() != nil {
		t.Fatalf("user GetOnDutyNow must redact backup & IDs: %+v err=%v", odUser, err)
	}

	// 3. WebSocket /stream delivers redacted HubStatus + per-member affects_me to non-admin.
	wsCtx, wsCancel := context.WithTimeout(ctx, 5*time.Second)
	defer wsCancel()
	wsUser, _, err := websocket.Dial(wsCtx, "ws://"+httpAddr+"/stream", &websocket.DialOptions{
		Subprotocols: []string{stream.Subprotocol},
	})
	if err != nil {
		t.Fatalf("dial /stream: %v", err)
	}
	defer func() { _ = wsUser.CloseNow() }()
	sendClientFrame(t, wsCtx, wsUser, &v1.ClientFrame{
		Frame: &v1.ClientFrame_Hello{
			Hello: &v1.Hello{
				ProtocolVersion: stream.ProtocolVersion,
				AccessToken:     userTok,
				DeviceId:        userDevID,
				AppVersion:      "1.0.0-test",
			},
		},
	})
	wf := readServerFrame(t, wsCtx, wsUser)
	userHS := wf.GetWelcome().GetHubStatus()
	if userHS == nil {
		t.Fatalf("expected Welcome.HubStatus, got %+v", wf)
	}
	if userHS.GetAlerts() != nil {
		t.Fatalf("non-admin stream HubStatus must redact alerts: %+v", userHS.GetAlerts())
	}
	if userHS.GetOnDuty().GetPrimary().GetName() != "Owner Admin" || userHS.GetOnDuty().GetBackup() != nil {
		t.Fatalf("non-admin stream HubStatus on_duty = %+v", userHS.GetOnDuty())
	}
	hasWindowAffect := false
	for _, k := range userHS.GetAffectsMe() {
		if k == v1.DegradedKind_DEGRADED_KIND_WINDOW_ACTIVE {
			hasWindowAffect = true
		}
	}
	if !hasWindowAffect {
		t.Fatalf("non-admin stream HubStatus affects_me = %+v, want WINDOW_ACTIVE", userHS.GetAffectsMe())
	}

	// 4. GET /healthz includes C23 power.state = on_battery.
	hzResp, err := http.Get(baseURL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	var hz hubstatus.HealthzPayload
	_ = json.NewDecoder(hzResp.Body).Decode(&hz)
	_ = hzResp.Body.Close()
	if hzResp.StatusCode != http.StatusOK || hz.Status != "ok" || hz.Power == nil || hz.Power.State != "on_battery" || hz.Power.Percent != 62 {
		t.Fatalf("GET /healthz = %d %+v", hzResp.StatusCode, hz)
	}

	// 5. GET /local-admin on loopback returns 200 with hub status and ZERO secrets / private text.
	laResp, err := http.Get(baseURL + "/local-admin")
	if err != nil {
		t.Fatalf("GET /local-admin: %v", err)
	}
	laBodyBytes, _ := io.ReadAll(laResp.Body)
	_ = laResp.Body.Close()
	laBody := string(laBodyBytes)
	if laResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /local-admin = %d, want 200", laResp.StatusCode)
	}
	for _, want := range []string{"8 GB baseline", "Owner Admin", "Backup Ops", "ups_on_battery", "23:00–03:00"} {
		if !strings.Contains(laBody, want) {
			t.Errorf("/local-admin missing %q", want)
		}
	}
	for _, forbidden := range []string{secretSentinel, privateSentinel} {
		if strings.Contains(laBody, forbidden) {
			t.Fatalf("/local-admin LEAKED forbidden content %q!", forbidden)
		}
	}

	// 6. GET /local-admin with forwarded proxy headers MUST return 403.
	for _, hdr := range []string{"X-Forwarded-For", "Tailscale-User-Login"} {
		req, _ := http.NewRequest(http.MethodGet, baseURL+"/local-admin", nil)
		req.Header.Set(hdr, "remote-caller")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET /local-admin with %s: %v", hdr, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("GET /local-admin with %s = %d, want 403", hdr, resp.StatusCode)
		}
	}
}
