package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	archiveremote "github.com/CodeByVoid/guildhall/backend/internal/archive/remote"
	backuptargets "github.com/CodeByVoid/guildhall/backend/internal/backup/targets"
	"github.com/CodeByVoid/guildhall/backend/internal/config"
	"github.com/CodeByVoid/guildhall/backend/internal/disk"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/mempressure"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// TestP1_5_Setup13StepsPermissionsSkipAndOneHourTestGates verifies Dev Plan §2.3.1 / R35 end-to-end
// against a real guildd daemon:
//   - Exact 13 canonical keys, order (organization first), and skippable flags.
//   - CompleteStep requires super_admin on desktop (regular admin, member, and mobile/H5 refused).
//   - Steps 8 (archive_remote) and 9 (backup_target) require a passed test within the last 1 hour:
//     unconfigured, untested, failed, disabled, and expired (> 1 h) are refused with
//     failed_precondition/test_required; fresh passed tests (including real RunBackupTest) succeed.
func TestP1_5_Setup13StepsPermissionsSkipAndOneHourTestGates(t *testing.T) {
	hubRoot := t.TempDir()
	cfgPath := writeWiringConfig(t, hubRoot, "lean")
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	fakeFeishu := &switchableFeishuClient{
		tok: identity.FeishuUserToken{
			AccessToken:      "u-setup-tok",
			RefreshToken:     "u-setup-ref",
			ExpiresAt:        time.Now().Add(2 * time.Hour),
			RefreshExpiresAt: time.Now().Add(24 * time.Hour),
		},
	}
	d := newDaemon(cfg, slog.New(slog.DiscardHandler))
	d.probe = fakeProbe{memBytes: 8 << 30, volBytes: 512 * 1000 * 1000 * 1000}
	d.keychain = secrets.NewMemoryKeychainProvider(newRandomMasterKey(t))
	d.feishuClient = fakeFeishu
	d.memSampler = &fakeMemSampler{sample: mempressure.Sample{Pressure: mempressure.PressureNormal, TotalBytes: 8 << 30}}
	d.diskSampler = &fakeDiskSampler{sample: disk.Sample{TotalBytes: 512e9, FreeBytes: 420e9, UsedBytes: 92e9}}

	addrCh := make(chan string, 1)
	d.onListen = func(a net.Addr) { addrCh <- a.String() }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	defer func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("daemon shutdown: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("daemon shutdown timeout")
		}
	}()

	var httpAddr string
	select {
	case httpAddr = <-addrCh:
	case err := <-done:
		t.Fatalf("daemon exited before listening: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("daemon listen timeout")
	}

	nowMs := time.Now().UTC().UnixMilli()
	if err := d.store.Tx(ctx, func(w *store.Writer) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT INTO organization (id, name, kind, created_at) VALUES ('org_s', 'Setup Org', 'company', ?)`, []any{nowMs}},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_super', 'ou_s_super', 'Super Admin', 'en', 'active')`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_reg_admin', 'ou_s_admin', 'Regular Admin', 'en', 'active')`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_bob', 'ou_s_bob', 'Regular Member', 'en', 'active')`, nil},
			{`INSERT INTO hub_owner (id, member_id, since) VALUES (1, 'mem_super', ?)`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at) VALUES ('mem_super', 'super_admin', 'all', 'test', ?)`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at) VALUES ('mem_reg_admin', 'admin', 'all', 'test', ?)`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at) VALUES ('mem_bob', 'member', 'all', 'test', ?)`, []any{nowMs}},
		}
		for _, s := range stmts {
			if _, err := w.ExecContext(ctx, s.q, s.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed db: %v", err)
	}

	baseURL := "http://" + httpAddr
	tr := &http.Transport{DisableKeepAlives: true}
	defer tr.CloseIdleConnections()
	hc := &http.Client{
		Transport: tr,
		Timeout:   10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	loginAs := func(openID, name string, platform v1.ClientKind, port int32) *connect.Client {
		t.Helper()
		fakeFeishu.SetUser(identity.FeishuUserInfo{OpenID: openID, Name: name})
		authCli := guildhallv1connect.NewAuthServiceClient(newConnectClient(tr, baseURL, ""))
		redirectKind := v1.RedirectKind_REDIRECT_KIND_LOOPBACK
		if platform == v1.ClientKind_CLIENT_KIND_IOS {
			redirectKind = v1.RedirectKind_REDIRECT_KIND_APP_SCHEME
		}
		startRes, err := authCli.StartFeishuLogin(ctx, &v1.StartFeishuLoginRequest{
			Platform:     platform,
			RedirectKind: redirectKind,
			LoopbackPort: port,
		})
		if err != nil {
			t.Fatalf("StartFeishuLogin(%s/%v): %v", openID, platform, err)
		}
		cbResp, err := hc.Get(baseURL + "/auth/feishu/callback?state=" + url.QueryEscape(startRes.GetState()) + "&code=c1")
		if err != nil {
			t.Fatalf("callback(%s): %v", openID, err)
		}
		_ = cbResp.Body.Close()
		loc, _ := url.Parse(cbResp.Header.Get("Location"))
		loginRes, err := authCli.CompleteLogin(ctx, &v1.CompleteLoginRequest{
			OneTimeCode: loc.Query().Get("code"),
			DeviceInfo:  &v1.DeviceInfo{ClientKind: platform},
		})
		if err != nil {
			t.Fatalf("CompleteLogin(%s/%v): %v", openID, platform, err)
		}
		return newConnectClient(tr, baseURL, loginRes.GetAccessToken())
	}

	superMac := loginAs("ou_s_super", "Super Admin", v1.ClientKind_CLIENT_KIND_MACOS, 21101)
	superIOS := loginAs("ou_s_super", "Super Admin", v1.ClientKind_CLIENT_KIND_IOS, 0)
	regAdminMac := loginAs("ou_s_admin", "Regular Admin", v1.ClientKind_CLIENT_KIND_MACOS, 21102)
	bobMac := loginAs("ou_s_bob", "Regular Member", v1.ClientKind_CLIENT_KIND_MACOS, 21103)

	setupSuper := guildhallv1connect.NewSetupServiceClient(superMac)
	setupIOS := guildhallv1connect.NewSetupServiceClient(superIOS)
	setupAdmin := guildhallv1connect.NewSetupServiceClient(regAdminMac)
	setupBob := guildhallv1connect.NewSetupServiceClient(bobMac)

	// 1. Canonical 13 steps in Dev Plan §2.3.1 order with exact skippable flags.
	wantSteps := []struct {
		key       string
		skippable bool
	}{
		{"organization", false},
		{"hub_profile", false},
		{"provider_accounts", false},
		{"toolchains", false},
		{"cleanup_policy", false},
		{"roles_on_duty", false},
		{"build_node", true},
		{"archive_remote", false},
		{"backup_target", false},
		{"developer_accounts", true},
		{"ups", true},
		{"privacy_diagnostics", false},
		{"budgets", true},
	}

	state, err := setupSuper.GetSetupState(ctx, &v1.GetSetupStateRequest{})
	if err != nil {
		t.Fatalf("GetSetupState: %v", err)
	}
	if state.GetComplete() {
		t.Fatal("fresh hub must not be complete")
	}
	if len(state.GetSteps()) != len(wantSteps) {
		t.Fatalf("steps len = %d, want %d", len(state.GetSteps()), len(wantSteps))
	}
	for i, want := range wantSteps {
		got := state.GetSteps()[i]
		if got.GetIndex() != int32(i+1) || got.GetKey() != want.key || got.GetSkippable() != want.skippable {
			t.Fatalf("step[%d] = (index=%d key=%q skippable=%v), want (%d %q %v)",
				i, got.GetIndex(), got.GetKey(), got.GetSkippable(), i+1, want.key, want.skippable)
		}
		if got.GetStatus() != v1.SetupStepStatus_SETUP_STEP_STATUS_TODO {
			t.Fatalf("step %s initial status = %v, want TODO", want.key, got.GetStatus())
		}
	}

	// Mobile/H5 can read GetSetupState read-only.
	if iosState, err := setupIOS.GetSetupState(ctx, &v1.GetSetupStateRequest{}); err != nil || len(iosState.GetSteps()) != 13 {
		t.Fatalf("iOS GetSetupState = (len=%d, err=%v), want 13 steps", len(iosState.GetSteps()), err)
	}

	// 2. Permissions: member, plain admin, and mobile super_admin MUST be rejected.
	assertErrorReason := func(t *testing.T, label string, err error, wantCode connect.Code, wantReason string) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: expected error %s/%s, got nil", label, wantCode, wantReason)
		}
		if gotCode := connect.CodeOf(err); gotCode != wantCode {
			t.Fatalf("%s: code = %v, want %v (err=%v)", label, gotCode, wantCode, err)
		}
		if wantReason != "" {
			if det, ok := api.ExtractErrorDetail(err); !ok || det == nil || det.GetReason() != wantReason {
				t.Fatalf("%s: reason = %v, want %q (err=%v)", label, det, wantReason, err)
			}
		}
	}

	_, err = setupBob.CompleteStep(ctx, &v1.CompleteStepRequest{Key: "organization", IdempotencyKey: "perm-bob"})
	assertErrorReason(t, "member CompleteStep", err, connect.CodePermissionDenied, api.ReasonSuperAdminOnly)

	_, err = setupAdmin.CompleteStep(ctx, &v1.CompleteStepRequest{Key: "organization", IdempotencyKey: "perm-admin"})
	assertErrorReason(t, "regular admin CompleteStep", err, connect.CodePermissionDenied, api.ReasonSuperAdminOnly)

	_, err = setupIOS.CompleteStep(ctx, &v1.CompleteStepRequest{Key: "organization", IdempotencyKey: "perm-ios"})
	assertErrorReason(t, "mobile super_admin CompleteStep", err, connect.CodePermissionDenied, api.ReasonDesktopRequired)

	// 3. Non-skippable steps refuse skip=true; organization succeeds for super_admin on desktop.
	_, err = setupSuper.CompleteStep(ctx, &v1.CompleteStepRequest{Key: "organization", Skip: true, IdempotencyKey: "skip-org"})
	assertErrorReason(t, "skip non-skippable organization", err, connect.CodeInvalidArgument, "")

	_, err = setupSuper.CompleteStep(ctx, &v1.CompleteStepRequest{Key: "archive_remote", Skip: true, IdempotencyKey: "skip-arch"})
	assertErrorReason(t, "skip non-skippable archive_remote", err, connect.CodeInvalidArgument, "")

	_, err = setupSuper.CompleteStep(ctx, &v1.CompleteStepRequest{Key: "backup_target", Skip: true, IdempotencyKey: "skip-bkp"})
	assertErrorReason(t, "skip non-skippable backup_target", err, connect.CodeInvalidArgument, "")

	orgResp, err := setupSuper.CompleteStep(ctx, &v1.CompleteStepRequest{Key: "organization", IdempotencyKey: "done-org"})
	if err != nil {
		t.Fatalf("CompleteStep(organization): %v", err)
	}
	if orgResp.GetStep().GetStatus() != v1.SetupStepStatus_SETUP_STEP_STATUS_DONE || orgResp.GetStep().GetIndex() != 1 {
		t.Fatalf("organization step = %+v", orgResp.GetStep())
	}
	if orgResp.GetStep().GetCompletedBy().GetMemberId() != "mem_super" || orgResp.GetStep().GetCompletedBy().GetName() != "Super Admin" {
		t.Fatalf("completed_by = %+v, want mem_super/Super Admin", orgResp.GetStep().GetCompletedBy())
	}

	// 4. Step 8 (archive_remote): unconfigured -> untested -> failed -> expired (>1h) -> fresh passed (<1h).
	_, err = setupSuper.CompleteStep(ctx, &v1.CompleteStepRequest{Key: "archive_remote", IdempotencyKey: "arch-unconfigured"})
	assertErrorReason(t, "archive_remote unconfigured", err, connect.CodeFailedPrecondition, api.ReasonTestRequired)

	// Insert configured but untested archive_remote.
	if err := d.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			INSERT INTO archive_remote (id, url, auth_kind, layout, status, version, updated_at)
			VALUES (1, 'https://git.example.test/org/archive.git', 'https_token', 'single_repo', 'untested', 1, ?)`, nowMs)
		return err
	}); err != nil {
		t.Fatalf("insert archive_remote untested: %v", err)
	}
	_, err = setupSuper.CompleteStep(ctx, &v1.CompleteStepRequest{Key: "archive_remote", IdempotencyKey: "arch-untested"})
	assertErrorReason(t, "archive_remote untested", err, connect.CodeFailedPrecondition, api.ReasonTestRequired)

	// Fresh FAILED archive_remote test must still be refused.
	failArchAt := time.Now().UTC().UnixMilli()
	failArchJSON, _ := json.Marshal(archiveremote.TestResult{
		TestID: "tst_arch_fail", State: archiveremote.TestFailed, StartedAt: failArchAt, EndedAt: &failArchAt, Summary: "auth failed",
	})
	if err := d.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `UPDATE archive_remote SET status = 'failing', last_test_at = ?, last_test_result = ? WHERE id = 1`, failArchAt, string(failArchJSON))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	_, err = setupSuper.CompleteStep(ctx, &v1.CompleteStepRequest{Key: "archive_remote", IdempotencyKey: "arch-failed"})
	assertErrorReason(t, "archive_remote failed", err, connect.CodeFailedPrecondition, api.ReasonTestRequired)

	// EXPIRED (> 1 hour ago) passed archive_remote test must be refused.
	staleArchAt := time.Now().UTC().Add(-61 * time.Minute).UnixMilli()
	staleArchJSON, _ := json.Marshal(archiveremote.TestResult{
		TestID: "tst_arch_stale", State: archiveremote.TestPassed, StartedAt: staleArchAt, EndedAt: &staleArchAt, Summary: "ok long ago",
	})
	if err := d.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `UPDATE archive_remote SET status = 'ok', last_test_at = ?, last_test_result = ? WHERE id = 1`, staleArchAt, string(staleArchJSON))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	_, err = setupSuper.CompleteStep(ctx, &v1.CompleteStepRequest{Key: "archive_remote", IdempotencyKey: "arch-expired"})
	assertErrorReason(t, "archive_remote expired", err, connect.CodeFailedPrecondition, api.ReasonTestRequired)

	// FRESH passed archive_remote test (5 minutes ago) succeeds!
	freshArchAt := time.Now().UTC().Add(-5 * time.Minute).UnixMilli()
	freshArchJSON, _ := json.Marshal(archiveremote.TestResult{
		TestID: "tst_arch_ok", State: archiveremote.TestPassed, StartedAt: freshArchAt, EndedAt: &freshArchAt, Summary: "ok",
	})
	if err := d.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `UPDATE archive_remote SET status = 'ok', last_test_at = ?, last_test_result = ? WHERE id = 1`, freshArchAt, string(freshArchJSON))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	archDone, err := setupSuper.CompleteStep(ctx, &v1.CompleteStepRequest{Key: "archive_remote", IdempotencyKey: "arch-fresh"})
	if err != nil {
		t.Fatalf("CompleteStep(archive_remote) with fresh passed test: %v", err)
	}
	if archDone.GetStep().GetStatus() != v1.SetupStepStatus_SETUP_STEP_STATUS_DONE || archDone.GetStep().GetLastTest().GetState() != v1.TestState_TEST_STATE_PASSED {
		t.Fatalf("archive_remote done = %+v", archDone.GetStep())
	}

	// 5. Step 9 (backup_target): unconfigured -> untested -> failed -> expired (>1h) -> disabled -> real RunBackupTest!
	_, err = setupSuper.CompleteStep(ctx, &v1.CompleteStepRequest{Key: "backup_target", IdempotencyKey: "bkp-unconfigured"})
	assertErrorReason(t, "backup_target unconfigured", err, connect.CodeFailedPrecondition, api.ReasonTestRequired)

	// Create a real enabled external_disk backup target via backup manager (untested).
	mountDir := t.TempDir()
	adminClient := guildhallv1connect.NewAdminServiceClient(superMac)
	savedTarget, err := adminClient.SaveBackupTarget(ctx, &v1.SaveBackupTargetRequest{
		IdempotencyKey: "save-bkp-setup",
		Name:           "Setup External Disk",
		Kind:           v1.BackupTargetKind_BACKUP_TARGET_KIND_EXTERNAL_DISK,
		Enabled:        true,
		Config: &v1.SaveBackupTargetRequest_ExternalDisk{
			ExternalDisk: &v1.ExternalDiskConfig{MountPath: mountDir},
		},
	})
	if err != nil {
		t.Fatalf("SaveBackupTarget: %v", err)
	}
	targetID := savedTarget.GetTarget().GetId()

	_, err = setupSuper.CompleteStep(ctx, &v1.CompleteStepRequest{Key: "backup_target", IdempotencyKey: "bkp-untested"})
	assertErrorReason(t, "backup_target untested", err, connect.CodeFailedPrecondition, api.ReasonTestRequired)

	// Fresh FAILED test result must be refused.
	failBkpAt := time.Now().UTC().UnixMilli()
	failBkpJSON, _ := json.Marshal(backuptargets.TestResult{OK: false, CheckedAt: failBkpAt, Summary: "write denied"})
	if err := d.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `UPDATE backup_target SET last_test_at = ?, last_test_result = ? WHERE id = ?`, failBkpAt, string(failBkpJSON), targetID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	_, err = setupSuper.CompleteStep(ctx, &v1.CompleteStepRequest{Key: "backup_target", IdempotencyKey: "bkp-failed"})
	assertErrorReason(t, "backup_target failed", err, connect.CodeFailedPrecondition, api.ReasonTestRequired)

	// EXPIRED (> 1 hour ago) passed test result must be refused.
	staleBkpAt := time.Now().UTC().Add(-65 * time.Minute).UnixMilli()
	staleBkpJSON, _ := json.Marshal(backuptargets.TestResult{OK: true, CheckedAt: staleBkpAt, Summary: "stale pass"})
	if err := d.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `UPDATE backup_target SET last_test_at = ?, last_test_result = ? WHERE id = ?`, staleBkpAt, string(staleBkpJSON), targetID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	_, err = setupSuper.CompleteStep(ctx, &v1.CompleteStepRequest{Key: "backup_target", IdempotencyKey: "bkp-expired"})
	assertErrorReason(t, "backup_target expired", err, connect.CodeFailedPrecondition, api.ReasonTestRequired)

	// DISABLED target with a fresh pass must be refused!
	freshDisabledAt := time.Now().UTC().UnixMilli()
	freshDisabledJSON, _ := json.Marshal(backuptargets.TestResult{OK: true, CheckedAt: freshDisabledAt, Summary: "disabled pass"})
	if err := d.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `UPDATE backup_target SET enabled = 0, last_test_at = ?, last_test_result = ? WHERE id = ?`, freshDisabledAt, string(freshDisabledJSON), targetID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	_, err = setupSuper.CompleteStep(ctx, &v1.CompleteStepRequest{Key: "backup_target", IdempotencyKey: "bkp-disabled"})
	assertErrorReason(t, "backup_target disabled", err, connect.CodeFailedPrecondition, api.ReasonTestRequired)

	// Re-enable target, clear test columns, and execute REAL AdminService.TestBackupTarget RPC!
	if err := d.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `UPDATE backup_target SET enabled = 1, last_test_at = NULL, last_test_result = NULL WHERE id = ?`, targetID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	bkpTestResp, err := adminClient.TestBackupTarget(ctx, &v1.TestBackupTargetRequest{Id: targetID})
	if err != nil || bkpTestResp.GetResult().GetState() != v1.TestState_TEST_STATE_PASSED {
		t.Fatalf("real TestBackupTarget failed: resp=%+v err=%v", bkpTestResp, err)
	}
	bkpDone, err := setupSuper.CompleteStep(ctx, &v1.CompleteStepRequest{Key: "backup_target", IdempotencyKey: "bkp-real-pass"})
	if err != nil {
		t.Fatalf("CompleteStep(backup_target) after real TestBackupTarget: %v", err)
	}
	if bkpDone.GetStep().GetStatus() != v1.SetupStepStatus_SETUP_STEP_STATUS_DONE || bkpDone.GetStep().GetLastTest().GetState() != v1.TestState_TEST_STATE_PASSED {
		t.Fatalf("backup_target done = %+v", bkpDone.GetStep())
	}

	// 6. Complete/skip all remaining steps and verify GetSetupState().Complete becomes true.
	for _, s := range wantSteps {
		if s.key == "organization" || s.key == "archive_remote" || s.key == "backup_target" {
			continue
		}
		resp, err := setupSuper.CompleteStep(ctx, &v1.CompleteStepRequest{
			Key:            s.key,
			Skip:           s.skippable,
			IdempotencyKey: "finish-" + s.key,
		})
		if err != nil {
			t.Fatalf("CompleteStep(%s, skip=%v): %v", s.key, s.skippable, err)
		}
		wantSt := v1.SetupStepStatus_SETUP_STEP_STATUS_DONE
		if s.skippable {
			wantSt = v1.SetupStepStatus_SETUP_STEP_STATUS_SKIPPED
		}
		if resp.GetStep().GetStatus() != wantSt {
			t.Fatalf("step %s status = %v, want %v", s.key, resp.GetStep().GetStatus(), wantSt)
		}
	}

	finalState, err := setupSuper.GetSetupState(ctx, &v1.GetSetupStateRequest{})
	if err != nil {
		t.Fatalf("final GetSetupState: %v", err)
	}
	if !finalState.GetComplete() {
		t.Fatalf("expected Complete=true after finishing all 13 steps, got steps=%+v", finalState.GetSteps())
	}
}
