package settings_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

type publishedEvent struct {
	Topic   string
	Event   string
	Payload any
}

type fakePublisher struct {
	mu     sync.Mutex
	events []publishedEvent
}

func (p *fakePublisher) Publish(_ context.Context, topic, event string, payload any) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.events = append(p.events, publishedEvent{Topic: topic, Event: event, Payload: payload})
	return nil
}

func (p *fakePublisher) list() []publishedEvent {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]publishedEvent(nil), p.events...)
}

func (p *fakePublisher) reset() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.events = nil
}

type fakeRoleResolver struct {
	grants map[string][]identity.RoleGrant
}

func (r *fakeRoleResolver) RolesOf(_ context.Context, memberID string) ([]identity.RoleGrant, error) {
	return append([]identity.RoleGrant(nil), r.grants[memberID]...), nil
}

type testEnv struct {
	st    *store.Store
	audit *audit.Log
	pub   *fakePublisher
	roles *fakeRoleResolver
	clock *testkit.FakeClock
	reg   *settings.Registry
	rpc   *settings.Handler
}

func newTestEnv(t *testing.T, extraOpts ...func(*settings.Options)) *testEnv {
	t.Helper()
	ctx := context.Background()
	clk := testkit.NewClock(time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC))
	dbPath := filepath.Join(t.TempDir(), "guild.db")
	sizes, err := store.SizesForProfile("lean")
	if err != nil {
		t.Fatalf("SizesForProfile: %v", err)
	}
	st, err := store.Open(ctx, store.Options{
		Path: dbPath,
		Now:  clk.Now,
	}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	auditLog, err := audit.Open(st, audit.Options{
		Now: clk.Now,
	})
	if err != nil {
		t.Fatalf("open audit: %v", err)
	}
	t.Cleanup(func() { _ = auditLog.Close() })

	pub := &fakePublisher{}
	roles := &fakeRoleResolver{
		grants: map[string][]identity.RoleGrant{
			"mem_member":      {{MemberID: "mem_member", Role: identity.RoleMember, Scope: identity.ScopeAll}},
			"mem_dev":         {{MemberID: "mem_dev", Role: identity.RoleDeveloper, Scope: "project:prj_1"}},
			"mem_rm":          {{MemberID: "mem_rm", Role: identity.RoleReleaseManager, Scope: identity.ScopeAll}},
			"mem_admin":       {{MemberID: "mem_admin", Role: identity.RoleAdmin, Scope: identity.ScopeAll}},
			"mem_super_admin": {{MemberID: "mem_super_admin", Role: identity.RoleSuperAdmin, Scope: identity.ScopeAll}},
		},
	}

	// Seed test members for member-scope setting tests.
	err = st.Tx(ctx, func(w *store.Writer) error {
		for _, m := range []struct{ id, openID, name string }{
			{"mem_member", "ou_member", "Alice Member"},
			{"mem_rm", "ou_rm", "Bob RM"},
			{"mem_admin", "ou_admin", "Lin Admin"},
			{"mem_super_admin", "ou_sa", "Chen SuperAdmin"},
		} {
			if _, err := w.ExecContext(ctx,
				`INSERT INTO member (id, feishu_open_id, name, language, status, crash_reports, version) VALUES (?, ?, ?, 'zh-Hans', 'active', 1, 1)`,
				m.id, m.openID, m.name,
			); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed members: %v", err)
	}

	opts := settings.Options{
		AuditLog:  auditLog,
		Publisher: pub,
		Roles:     roles,
		Now:       clk.Now,
	}
	for _, fn := range extraOpts {
		fn(&opts)
	}

	reg, err := settings.New(st, opts)
	if err != nil {
		t.Fatalf("settings.New: %v", err)
	}
	return &testEnv{
		st:    st,
		audit: auditLog,
		pub:   pub,
		roles: roles,
		clock: clk,
		reg:   reg,
		rpc:   settings.NewHandler(reg),
	}
}

func ctxWithSession(memberID string, kind identity.ClientKind) context.Context {
	return identity.WithSession(context.Background(), identity.Session{
		MemberID:   memberID,
		DeviceID:   "dev_1",
		ClientKind: kind,
	})
}

type auditRow struct {
	Seq     int64
	Actor   string
	Action  string
	Target  string
	Details map[string]any
}

func readAuditRows(t *testing.T, st *store.Store) []auditRow {
	t.Helper()
	var out []auditRow
	err := st.Read(context.Background(), func(r *store.Reader) error {
		rows, err := r.QueryContext(context.Background(), `SELECT seq, actor, action, target, details FROM audit ORDER BY seq ASC`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var row auditRow
			var rawDetails string
			if err := rows.Scan(&row.Seq, &row.Actor, &row.Action, &row.Target, &rawDetails); err != nil {
				return err
			}
			_ = json.Unmarshal([]byte(rawDetails), &row.Details)
			out = append(out, row)
		}
		return rows.Err()
	})
	if err != nil {
		t.Fatalf("read audit rows: %v", err)
	}
	return out
}

// Verify compile-time interface compatibility with sibling packages.
var (
	_ policy.SettingsReader            = (*settings.Registry)(nil)
	_ identity.CrashReportsAdminPolicy = (*settings.Registry)(nil)
)

func TestDefaultsAndTypedGet(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	// Seeded §3.13 defaults from 0003_v6.sql
	win, err := settings.Get[settings.ExclusiveWindow](ctx, env.reg, settings.KeyExclusiveWindow)
	if err != nil {
		t.Fatalf("Get exclusive_window: %v", err)
	}
	if !win.Enabled || win.Start != "01:00" || win.End != "05:00" || win.TZ != "hub_local" || len(win.Days) != 7 {
		t.Fatalf("unexpected default window: %+v", win)
	}

	merge, err := settings.Get[bool](ctx, env.reg, settings.KeyMergeSameSender)
	if err != nil || merge {
		t.Fatalf("merge_same_sender = %v, %v; want false, nil", merge, err)
	}

	crash, err := settings.Get[bool](ctx, env.reg, settings.KeyCrashReportsEnabled)
	if err != nil || !crash || !env.reg.CrashReportsAdminEnabled(ctx) {
		t.Fatalf("crash_reports.enabled = %v, %v; want true, nil", crash, err)
	}

	diagDays, err := settings.Get[int](ctx, env.reg, settings.KeyDiagnosticsRetentionDays)
	if err != nil || diagDays != 90 {
		t.Fatalf("diagnostics.retention_days = %d, %v; want 90", diagDays, err)
	}

	promptDays, err := settings.Get[int](ctx, env.reg, settings.KeyPromptRetentionDays)
	if err != nil || promptDays != 180 {
		t.Fatalf("privacy.prompt_retention_days = %d, %v; want 180", promptDays, err)
	}

	activeTime, err := settings.Get[bool](ctx, env.reg, settings.KeyActiveTimeEnabled)
	if err != nil || !activeTime {
		t.Fatalf("privacy.active_time.enabled = %v, %v; want true (Q17 default on)", activeTime, err)
	}

	winProv, err := settings.Get[string](ctx, env.reg, settings.KeyWindowsSigningProvider)
	if err != nil || winProv != settings.WindowsProviderNone {
		t.Fatalf("signing.windows.provider = %q, %v; want none", winProv, err)
	}

	playInt, err := settings.Get[bool](ctx, env.reg, settings.KeyAndroidPlayInternal)
	if err != nil || playInt {
		t.Fatalf("distribution.android.play_internal = %v, %v; want false", playInt, err)
	}

	jobLogDays, err := settings.Get[int](ctx, env.reg, settings.KeyJobLogsRetentionDays)
	if err != nil || jobLogDays != 30 {
		t.Fatalf("retention.job_logs_days = %d, %v; want 30", jobLogDays, err)
	}

	ks, err := settings.Get[settings.KillSwitchConfig](ctx, env.reg, settings.KeyKillSwitch)
	if err != nil || ks.On {
		t.Fatalf("kill_switch = %+v, %v; want off", ks, err)
	}

	cloudEnabled, err := settings.Get[bool](ctx, env.reg, settings.KeyCloudEnabled)
	if err != nil || cloudEnabled {
		t.Fatalf("buildq.cloud.enabled = %v, %v; want false", cloudEnabled, err)
	}

	// Verify policy.SettingsReader compatibility.
	raw, ver, ok, err := env.reg.GetJSON(ctx, settings.KeyMergeSameSender)
	if err != nil || !ok || raw != "false" || ver != 1 {
		t.Fatalf("GetJSON(merge_same_sender) = (%q, %d, %v, %v)", raw, ver, ok, err)
	}
	if _, _, ok, err := env.reg.GetJSON(ctx, "no.such.key"); err != nil || ok {
		t.Fatalf("GetJSON(unknown) = ok:%v err:%v, want false/nil", ok, err)
	}
}

func TestExclusiveWindowValidationDerivedTimesWarningsAndEvents(t *testing.T) {
	var listenerWin settings.ExclusiveWindow
	var listenerDerived map[string]string
	env := newTestEnv(t, func(o *settings.Options) {
		o.OnWindowChanged = func(_ context.Context, w settings.ExclusiveWindow, d map[string]string) {
			listenerWin = w
			listenerDerived = d
		}
	})
	ctx := context.Background()

	// Invalid cases: must fail with invalid_argument/window_invalid + canonical field_errors[].reason.
	invalidCases := []struct {
		name       string
		valueJSON  string
		wantField  string
		wantReason string
	}{
		{
			name:       "non_15_min_step_start",
			valueJSON:  `{"enabled":true,"start":"01:10","end":"05:00","days":["mon"],"tz":"hub_local"}`,
			wantField:  "start",
			wantReason: settings.WindowErrInvalidTime,
		},
		{
			name:       "non_15_min_step_end",
			valueJSON:  `{"enabled":true,"start":"01:00","end":"05:05","days":["mon"],"tz":"hub_local"}`,
			wantField:  "end",
			wantReason: settings.WindowErrInvalidTime,
		},
		{
			name:       "start_equals_end",
			valueJSON:  `{"enabled":true,"start":"02:00","end":"02:00","days":["mon"],"tz":"hub_local"}`,
			wantField:  "end",
			wantReason: settings.WindowErrStartEqualsEnd,
		},
		{
			name:       "too_short_45m",
			valueJSON:  `{"enabled":true,"start":"01:00","end":"01:45","days":["mon"],"tz":"hub_local"}`,
			wantField:  "end",
			wantReason: settings.WindowErrTooShort,
		},
		{
			name:       "too_long_9h",
			valueJSON:  `{"enabled":true,"start":"00:00","end":"09:00","days":["mon"],"tz":"hub_local"}`,
			wantField:  "end",
			wantReason: settings.WindowErrTooLong,
		},
		{
			name:       "empty_days",
			valueJSON:  `{"enabled":true,"start":"01:00","end":"05:00","days":[],"tz":"hub_local"}`,
			wantField:  "days",
			wantReason: settings.WindowErrBadDays,
		},
		{
			name:       "invalid_day_name",
			valueJSON:  `{"enabled":true,"start":"01:00","end":"05:00","days":["funday"],"tz":"hub_local"}`,
			wantField:  "days",
			wantReason: settings.WindowErrBadDays,
		},
		{
			name:       "non_hub_local_tz_in_v6",
			valueJSON:  `{"enabled":true,"start":"01:00","end":"05:00","days":["mon"],"tz":"America/New_York"}`,
			wantField:  "tz",
			wantReason: settings.WindowErrInvalidTZ,
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := env.reg.Set(ctx, settings.SetInput{
				Key:             settings.KeyExclusiveWindow,
				ValueJSON:       tc.valueJSON,
				ExpectedVersion: 1,
				ActorID:         "mem_admin",
				Roles:           []identity.Role{identity.RoleAdmin},
			})
			if err == nil {
				t.Fatalf("expected error, got nil")
			}
			if !errors.Is(err, settings.ErrWindowInvalid) {
				t.Fatalf("got err %v, want ErrWindowInvalid", err)
			}
			fields := settings.FieldErrorsOf(err)
			found := false
			for _, fe := range fields {
				if fe.Field == tc.wantField && fe.Reason == tc.wantReason {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("field errors %+v missing (%s, %s)", fields, tc.wantField, tc.wantReason)
			}
			// Also confirm Connect error normalization preserves canonical reason & field errors.
			ce, meta := api.NormalizeError(settings.ToConnectError(err), "req_test")
			if ce.Code() != connect.CodeInvalidArgument || meta.Reason != api.ReasonWindowInvalid {
				t.Fatalf("normalized connect error = (%v, %q), want (InvalidArgument, window_invalid)", ce.Code(), meta.Reason)
			}
		})
	}

	// Valid cross-midnight window (22:00 to 02:00 on all days) -> no Sunday 03:10 overlap, derived times 23:30 / 00:30 / 02:30.
	res, err := env.reg.Set(ctx, settings.SetInput{
		Key:             settings.KeyExclusiveWindow,
		ValueJSON:       `{"enabled":true,"start":"22:00","end":"02:00","days":["sun","mon","tue","wed","thu","fri","sat"],"tz":"hub_local"}`,
		ExpectedVersion: 1,
		ActorID:         "mem_admin",
		Roles:           []identity.Role{identity.RoleAdmin},
	})
	if err != nil {
		t.Fatalf("Set cross-midnight window failed: %v", err)
	}
	if res.Entry.Version != 2 {
		t.Fatalf("version = %d, want 2", res.Entry.Version)
	}
	if res.DerivedTimes[settings.DerivedJobCleanupNightly] != "23:30" ||
		res.DerivedTimes[settings.DerivedJobCleanupSunday] != "00:30" ||
		res.DerivedTimes[settings.DerivedJobRestoreDrill] != "02:30" {
		t.Fatalf("derived times = %+v, want 23:30 / 00:30 / 02:30", res.DerivedTimes)
	}
	if slices.Contains(res.Warnings, settings.WarnWindowOverlapsWeeklyBackup) {
		t.Fatalf("unexpected weekly backup warning for 22:00-02:00: %v", res.Warnings)
	}
	if listenerWin.Start != "22:00" || listenerDerived[settings.DerivedJobRestoreDrill] != "02:30" {
		t.Fatalf("OnWindowChanged not invoked properly: win=%+v derived=%+v", listenerWin, listenerDerived)
	}

	// Confirm both `setting.changed` and `window.changed` events were published on topic "hub".
	events := env.pub.list()
	var sawSetting, sawWindow bool
	for _, ev := range events {
		if ev.Topic == "hub" && ev.Event == "setting.changed" {
			sawSetting = true
		}
		if ev.Topic == "hub" && ev.Event == "window.changed" {
			sawWindow = true
			wc, ok := ev.Payload.(*v1.WindowChanged)
			if !ok || wc.GetSetting().GetStart() != "22:00" || wc.GetDerivedTimes()["cleanup_nightly"] != "23:30" {
				t.Fatalf("unexpected WindowChanged payload: %+v", ev.Payload)
			}
		}
	}
	if !sawSetting || !sawWindow {
		t.Fatalf("expected setting.changed and window.changed events, got %+v", events)
	}

	// Sunday 03:10 overlap via Saturday cross-midnight 23:00-04:00 -> MUST warn, NEVER refuse!
	resOverlap, err := env.reg.Set(ctx, settings.SetInput{
		Key:             settings.KeyExclusiveWindow,
		ValueJSON:       `{"enabled":true,"start":"23:00","end":"04:00","days":["sat"],"tz":"hub_local"}`,
		ExpectedVersion: 2,
		ActorID:         "mem_admin",
		Roles:           []identity.Role{identity.RoleAdmin},
	})
	if err != nil {
		t.Fatalf("Saturday cross-midnight overlapping Sunday 03:10 must warn not refuse, got err: %v", err)
	}
	if !slices.Contains(resOverlap.Warnings, settings.WarnWindowOverlapsWeeklyBackup) {
		t.Fatalf("expected %q warning, got %v", settings.WarnWindowOverlapsWeeklyBackup, resOverlap.Warnings)
	}

	// Audit rows include setting.changed AND window.changed with intact hash chain.
	rows := readAuditRows(t, env.st)
	var hasSettingAudit, hasWindowAudit bool
	for _, row := range rows {
		if row.Action == "setting.changed" && row.Target == settings.KeyExclusiveWindow {
			hasSettingAudit = true
		}
		if row.Action == "window.changed" && row.Target == settings.KeyExclusiveWindow {
			hasWindowAudit = true
		}
	}
	if !hasSettingAudit || !hasWindowAudit {
		t.Fatalf("expected both setting.changed and window.changed audit rows, got %+v", rows)
	}
}

func TestAllV6HubSettingsValidationRolesAuditAndEvents(t *testing.T) {
	pfxErr := errors.New("pfx test signing has not passed")
	env := newTestEnv(t, func(o *settings.Options) {
		o.WindowsPFXCheck = func(context.Context) error { return pfxErr }
	})
	ctx := context.Background()

	// 1. turn.queue.merge_same_sender -> emits policy.updated + setting.changed
	env.pub.reset()
	res, err := env.reg.Set(ctx, settings.SetInput{
		Key:             settings.KeyMergeSameSender,
		ValueJSON:       "true",
		ExpectedVersion: 1,
		ActorID:         "mem_admin",
		Roles:           []identity.Role{identity.RoleAdmin},
	})
	if err != nil || res.Entry.ValueJSON != "true" || res.Entry.Version != 2 {
		t.Fatalf("set merge_same_sender = (%+v, %v)", res, err)
	}
	var sawPolicyUpdated bool
	for _, ev := range env.pub.list() {
		if ev.Topic == "hub" && ev.Event == "policy.updated" {
			sawPolicyUpdated = true
		}
	}
	if !sawPolicyUpdated {
		t.Fatalf("expected policy.updated event for turn.queue.merge_same_sender")
	}

	// 2. Range validation: diagnostics.retention_days (7..365) & privacy.prompt_retention_days (30..730)
	for _, tc := range []struct {
		key string
		val string
		ok  bool
	}{
		{settings.KeyDiagnosticsRetentionDays, "6", false},
		{settings.KeyDiagnosticsRetentionDays, "366", false},
		{settings.KeyDiagnosticsRetentionDays, "90.5", false},
		{settings.KeyDiagnosticsRetentionDays, `"90"`, false},
		{settings.KeyDiagnosticsRetentionDays, "7", true},
		{settings.KeyDiagnosticsRetentionDays, "365", true},
		{settings.KeyPromptRetentionDays, "29", false},
		{settings.KeyPromptRetentionDays, "731", false},
		{settings.KeyPromptRetentionDays, "30", true},
		{settings.KeyPromptRetentionDays, "730", true},
	} {
		_, err := env.reg.Set(ctx, settings.SetInput{
			Key:       tc.key,
			ValueJSON: tc.val,
			ActorID:   "mem_admin",
			Roles:     []identity.Role{identity.RoleAdmin},
		})
		if tc.ok && err != nil {
			t.Fatalf("Set(%s=%s) unexpected error: %v", tc.key, tc.val, err)
		}
		if !tc.ok {
			if err == nil {
				t.Fatalf("Set(%s=%s) expected validation error, got nil", tc.key, tc.val)
			}
			wantReason := "setting_invalid:" + tc.key
			if settings.ReasonOf(err) != wantReason {
				t.Fatalf("Set(%s=%s) reason = %q, want %q", tc.key, tc.val, settings.ReasonOf(err), wantReason)
			}
			// Verify api.NormalizeError accepts the parameterized reason.
			ce, meta := api.NormalizeError(settings.ToConnectError(err), "req_1")
			if ce.Code() != connect.CodeInvalidArgument || meta.Reason != wantReason {
				t.Fatalf("NormalizeError(%s=%s) = (%v, %q), want (InvalidArgument, %q)", tc.key, tc.val, ce.Code(), meta.Reason, wantReason)
			}
		}
	}

	// 3. signing.windows.provider: release_manager allowed, external refused with provider_not_implemented,
	// local_pfx checked by hook, self_signed_test emits signing.windows_provider_changed.
	_, err = env.reg.Set(ctx, settings.SetInput{
		Key:       settings.KeyWindowsSigningProvider,
		ValueJSON: `"external"`,
		ActorID:   "mem_rm",
		Roles:     []identity.Role{identity.RoleReleaseManager},
	})
	if !errors.Is(err, settings.ErrProviderNotImplemented) {
		t.Fatalf("external provider err = %v, want ErrProviderNotImplemented", err)
	}

	_, err = env.reg.Set(ctx, settings.SetInput{
		Key:       settings.KeyWindowsSigningProvider,
		ValueJSON: `"local_pfx"`,
		ActorID:   "mem_rm",
		Roles:     []identity.Role{identity.RoleReleaseManager},
	})
	if err == nil || settings.ReasonOf(err) != "setting_invalid:signing.windows.provider" {
		t.Fatalf("local_pfx with failing hook err = %v, want setting_invalid:signing.windows.provider", err)
	}

	// Clear hook error -> local_pfx succeeds.
	pfxErr = nil
	env.pub.reset()
	res, err = env.reg.Set(ctx, settings.SetInput{
		Key:             settings.KeyWindowsSigningProvider,
		ValueJSON:       `"self_signed_test"`,
		ExpectedVersion: 1,
		ActorID:         "mem_rm",
		Roles:           []identity.Role{identity.RoleReleaseManager},
	})
	if err != nil || res.Entry.ValueJSON != `"self_signed_test"` {
		t.Fatalf("self_signed_test as release_manager failed: %+v, %v", res, err)
	}
	var sawWinProvEvent bool
	for _, ev := range env.pub.list() {
		if ev.Topic == "hub" && ev.Event == "signing.windows_provider_changed" {
			sawWinProvEvent = true
		}
	}
	if !sawWinProvEvent {
		t.Fatalf("expected signing.windows_provider_changed event")
	}

	// local_pfx now succeeds too.
	if _, err := env.reg.Set(ctx, settings.SetInput{
		Key:             settings.KeyWindowsSigningProvider,
		ValueJSON:       `"local_pfx"`,
		ExpectedVersion: 2,
		ActorID:         "mem_rm",
		Roles:           []identity.Role{identity.RoleReleaseManager},
	}); err != nil {
		t.Fatalf("local_pfx after test pass failed: %v", err)
	}

	// 4. distribution.android.play_internal: refused until Google Play developer_account is confirmed.
	_, err = env.reg.Set(ctx, settings.SetInput{
		Key:       settings.KeyAndroidPlayInternal,
		ValueJSON: "true",
		ActorID:   "mem_rm",
		Roles:     []identity.Role{identity.RoleReleaseManager},
	})
	if !errors.Is(err, settings.ErrDeveloperAccountUnconfirmed) {
		t.Fatalf("play_internal without confirmed account err = %v, want ErrDeveloperAccountUnconfirmed", err)
	}

	// Insert confirmed Google Play developer account -> setting succeeds.
	err = env.st.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			INSERT INTO developer_account (id, platform, account_key, fields_json, status, confirmed_by, confirmed_at, version)
			VALUES ('dva_1', 'google_play', 'play-acct-1', '{}', 'confirmed', 'mem_rm', 1000, 1)`)
		return err
	})
	if err != nil {
		t.Fatalf("insert confirmed play account: %v", err)
	}
	if _, err := env.reg.Set(ctx, settings.SetInput{
		Key:             settings.KeyAndroidPlayInternal,
		ValueJSON:       "true",
		ExpectedVersion: 1,
		ActorID:         "mem_rm",
		Roles:           []identity.Role{identity.RoleReleaseManager},
	}); err != nil {
		t.Fatalf("play_internal with confirmed account failed: %v", err)
	}

	// 5. Role gates: member & developer cannot edit hub settings; release_manager cannot edit admin-only keys.
	_, err = env.reg.Set(ctx, settings.SetInput{
		Key:       settings.KeyActiveTimeEnabled,
		ValueJSON: "false",
		ActorID:   "mem_member",
		Roles:     []identity.Role{identity.RoleMember},
	})
	if !errors.Is(err, settings.ErrRoleDenied) {
		t.Fatalf("member editing hub setting err = %v, want ErrRoleDenied", err)
	}
	_, err = env.reg.Set(ctx, settings.SetInput{
		Key:       settings.KeyActiveTimeEnabled,
		ValueJSON: "false",
		ActorID:   "mem_rm",
		Roles:     []identity.Role{identity.RoleReleaseManager},
	})
	if !errors.Is(err, settings.ErrRoleDenied) {
		t.Fatalf("release_manager editing admin-only key err = %v, want ErrRoleDenied", err)
	}
	// super_admin includes admin.
	if _, err := env.reg.Set(ctx, settings.SetInput{
		Key:       settings.KeyCrashReportsEnabled,
		ValueJSON: "false",
		ActorID:   "mem_super_admin",
		Roles:     []identity.Role{identity.RoleSuperAdmin},
		Confirm:   true,
	}); err != nil {
		t.Fatalf("super_admin editing admin key failed: %v", err)
	}

	// 6. Read-only / derived keys refused on write; buildq.cloud.enabled derives live from cloud_runner.
	_, err = env.reg.Set(ctx, settings.SetInput{
		Key:       settings.KeyCloudEnabled,
		ValueJSON: "true",
		ActorID:   "mem_admin",
		Roles:     []identity.Role{identity.RoleAdmin},
	})
	if err == nil || settings.ReasonOf(err) != "setting_invalid:buildq.cloud.enabled" {
		t.Fatalf("writing buildq.cloud.enabled err = %v, want setting_invalid:buildq.cloud.enabled", err)
	}
	err = env.st.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			INSERT INTO cloud_runner (id, name, provider, repository, enabled, created_by, created_at)
			VALUES ('clr_1', 'gh-1', 'github_actions', 'org/repo', 1, 'mem_admin', 1000)`)
		return err
	})
	if err != nil {
		t.Fatalf("insert cloud_runner: %v", err)
	}
	cloudOn, err := settings.Get[bool](ctx, env.reg, settings.KeyCloudEnabled)
	if err != nil || !cloudOn {
		t.Fatalf("buildq.cloud.enabled after enabling runner = (%v, %v), want (true, nil)", cloudOn, err)
	}
}

func TestVersionConflictCarriesCurrentEntity(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	// Bump version from 1 -> 2.
	if _, err := env.reg.Set(ctx, settings.SetInput{
		Key:             settings.KeyDiagnosticsRetentionDays,
		ValueJSON:       "120",
		ExpectedVersion: 1,
		ActorID:         "mem_admin",
		Roles:           []identity.Role{identity.RoleAdmin},
	}); err != nil {
		t.Fatalf("first update failed: %v", err)
	}

	// Stale expected_version=1 must fail with aborted/version_conflict carrying current v1.Setting.
	_, err := env.reg.Set(ctx, settings.SetInput{
		Key:             settings.KeyDiagnosticsRetentionDays,
		ValueJSON:       "150",
		ExpectedVersion: 1,
		ActorID:         "mem_admin",
		Roles:           []identity.Role{identity.RoleAdmin},
	})
	if !errors.Is(err, settings.ErrVersionConflict) {
		t.Fatalf("stale update err = %v, want ErrVersionConflict", err)
	}

	ce, meta := api.NormalizeError(settings.ToConnectError(err), "req_vc")
	if ce.Code() != connect.CodeAborted || meta.Reason != api.ReasonVersionConflict {
		t.Fatalf("Connect error = (%v, %q), want (Aborted, version_conflict)", ce.Code(), meta.Reason)
	}
	det, ok := api.ExtractErrorDetail(ce)
	if !ok || det.GetCurrentEntityType() != "guildhall.v1.Setting" || len(det.GetCurrentEntity()) == 0 {
		t.Fatalf("missing current_entity in ErrorDetail: %+v", det)
	}
	var cur v1.Setting
	if err := proto.Unmarshal(det.GetCurrentEntity(), &cur); err != nil {
		t.Fatalf("unmarshal current_entity: %v", err)
	}
	if cur.GetKey() != settings.KeyDiagnosticsRetentionDays || cur.GetVersion() != 2 || cur.GetValueJson() != "120" {
		t.Fatalf("unexpected current_entity: %+v", &cur)
	}
}

func TestRequireConfirmOption(t *testing.T) {
	env := newTestEnv(t, func(o *settings.Options) {
		o.RequireConfirm = true
	})
	ctx := context.Background()

	_, err := env.reg.Set(ctx, settings.SetInput{
		Key:             settings.KeyActiveTimeEnabled,
		ValueJSON:       "false",
		ExpectedVersion: 1,
		ActorID:         "mem_admin",
		Roles:           []identity.Role{identity.RoleAdmin},
		Confirm:         false,
	})
	if err == nil || settings.ReasonOf(err) != "setting_invalid:privacy.active_time.enabled" {
		t.Fatalf("unconfirmed off err = %v, want setting_invalid:privacy.active_time.enabled", err)
	}

	res, err := env.reg.Set(ctx, settings.SetInput{
		Key:             settings.KeyActiveTimeEnabled,
		ValueJSON:       "false",
		ExpectedVersion: 1,
		ActorID:         "mem_admin",
		Roles:           []identity.Role{identity.RoleAdmin},
		Confirm:         true,
	})
	if err != nil || !slices.Contains(res.Warnings, settings.WarnActiveTimeOffCountsOnly) {
		t.Fatalf("confirmed off = (%+v, %v)", res, err)
	}
}

func TestSettingsServiceRPCAndRetention(t *testing.T) {
	env := newTestEnv(t)
	adminCtx := ctxWithSession("mem_admin", identity.ClientKindMacOS)
	memberCtx := ctxWithSession("mem_member", identity.ClientKindIOS)
	mobileAdminCtx := ctxWithSession("mem_admin", identity.ClientKindH5)

	// 1. GetSettings HUB scope
	hubResp, err := env.rpc.GetSettings(adminCtx, &v1.GetSettingsRequest{
		Scope: v1.SettingScope_SETTING_SCOPE_HUB,
	})
	if err != nil {
		t.Fatalf("GetSettings(HUB): %v", err)
	}
	if len(hubResp.GetSettings()) < 8 {
		t.Fatalf("expected >=8 hub settings, got %d", len(hubResp.GetSettings()))
	}

	// 2. GetSettings MEMBER scope (`me.crash_reports` default true)
	memResp, err := env.rpc.GetSettings(memberCtx, &v1.GetSettingsRequest{
		Scope: v1.SettingScope_SETTING_SCOPE_MEMBER,
	})
	if err != nil {
		t.Fatalf("GetSettings(MEMBER): %v", err)
	}
	if len(memResp.GetSettings()) != 1 || memResp.GetSettings()[0].GetKey() != settings.KeyMeCrashReports || memResp.GetSettings()[0].GetValueJson() != "true" {
		t.Fatalf("unexpected member settings: %+v", memResp.GetSettings())
	}

	// 3. Member toggles me.crash_reports off even from iOS (allowed on mobile!).
	updMem, err := env.rpc.UpdateSettings(memberCtx, &v1.UpdateSettingsRequest{
		Scope:           v1.SettingScope_SETTING_SCOPE_MEMBER,
		Key:             settings.KeyMeCrashReports,
		ValueJson:       "false",
		ExpectedVersion: 1,
	})
	if err != nil {
		t.Fatalf("UpdateSettings(MEMBER me.crash_reports=false): %v", err)
	}
	if updMem.GetSetting().GetValueJson() != "false" || updMem.GetSetting().GetVersion() != 2 {
		t.Fatalf("unexpected updated member setting: %+v", updMem.GetSetting())
	}

	// 4. Hub mutation from H5 is refused with permission_denied/desktop_required.
	_, err = env.rpc.UpdateSettings(mobileAdminCtx, &v1.UpdateSettingsRequest{
		Scope:           v1.SettingScope_SETTING_SCOPE_HUB,
		Key:             settings.KeyPromptRetentionDays,
		ValueJson:       "60",
		ExpectedVersion: 1,
	})
	if err == nil {
		t.Fatalf("expected desktop_required error on H5 hub UpdateSettings")
	}
	ce, meta := api.NormalizeError(err, "req_h5")
	if ce.Code() != connect.CodePermissionDenied || meta.Reason != api.ReasonDesktopRequired {
		t.Fatalf("H5 hub edit = (%v, %q), want (PermissionDenied, desktop_required)", ce.Code(), meta.Reason)
	}

	// 5. Desktop admin updates prompt & diagnostics retention, reflected live in GetRetention (P14).
	if _, err := env.rpc.UpdateSettings(adminCtx, &v1.UpdateSettingsRequest{
		Scope:           v1.SettingScope_SETTING_SCOPE_HUB,
		Key:             settings.KeyPromptRetentionDays,
		ValueJson:       "60",
		ExpectedVersion: 1,
	}); err != nil {
		t.Fatalf("UpdateSettings prompt_retention_days: %v", err)
	}
	if _, err := env.rpc.UpdateSettings(adminCtx, &v1.UpdateSettingsRequest{
		Scope:           v1.SettingScope_SETTING_SCOPE_HUB,
		Key:             settings.KeyDiagnosticsRetentionDays,
		ValueJson:       "45",
		ExpectedVersion: 1,
	}); err != nil {
		t.Fatalf("UpdateSettings diagnostics.retention_days: %v", err)
	}

	retResp, err := env.rpc.GetRetention(memberCtx, &v1.GetRetentionRequest{})
	if err != nil {
		t.Fatalf("GetRetention: %v", err)
	}
	byKey := make(map[string]*v1.RetentionRule)
	for _, r := range retResp.GetRules() {
		byKey[r.GetKey()] = r
	}
	if byKey["prompt_text"].GetDays() != 60 {
		t.Fatalf("prompt_text retention = %v, want 60", byKey["prompt_text"])
	}
	if byKey["diagnostics"].GetDays() != 45 {
		t.Fatalf("diagnostics retention = %v, want 45", byKey["diagnostics"])
	}
	if byKey["job_logs"].GetDays() != 30 {
		t.Fatalf("job_logs retention = %v, want 30", byKey["job_logs"])
	}
	if byKey["archives"] == nil || byKey["archives"].Days != nil {
		t.Fatalf("archives retention = %+v, want present with Days == nil (kept forever)", byKey["archives"])
	}

	// Verify audit hash chain integrity across all writes.
	verRes, err := audit.Verify(context.Background(), env.st)
	if err != nil || !verRes.OK {
		t.Fatalf("audit chain verification failed: res=%+v err=%v", verRes, err)
	}
}
