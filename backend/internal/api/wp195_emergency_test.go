package api_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream/reducers"
)

// ---------- WP-195 End-to-End Test Harness ----------

type wp195Env struct {
	t         *testing.T
	st        *store.Store
	alog      *audit.Log
	guard     *api.EmergencyGuard
	srv       *api.Server
	httpSrv   *httptest.Server
	adminCli  guildhallv1connect.AdminServiceClient
	buildCli  guildhallv1connect.BuildServiceClient
	tokens    *wp195TokenVerifier
	roles     *wp195RoleChecker
	keyLoader *wp195KeyLoader
	now       time.Time
	mu        sync.Mutex
	handler   *wp195EmergencyHandlers
}

func newWP195Env(t *testing.T) *wp195Env {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	sizes, err := store.SizesForProfile("lean")
	if err != nil {
		t.Fatalf("SizesForProfile: %v", err)
	}
	st, err := store.Open(ctx, store.Options{
		Path:    filepath.Join(dir, "wp195.db"),
		Readers: 4,
	}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	env := &wp195Env{
		t:         t,
		st:        st,
		tokens:    &wp195TokenVerifier{sessions: map[string]identity.Session{}},
		roles:     &wp195RoleChecker{grants: map[string][]identity.Role{}},
		keyLoader: &wp195KeyLoader{keys: map[string][]byte{}},
		now:       time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC),
	}
	nowFn := func() time.Time {
		env.mu.Lock()
		defer env.mu.Unlock()
		return env.now
	}

	alog, err := audit.Open(st, audit.Options{Dir: filepath.Join(dir, "audit"), Now: nowFn})
	if err != nil {
		t.Fatalf("audit.Open: %v", err)
	}
	t.Cleanup(func() { _ = alog.Close() })
	env.alog = alog

	auditSink := api.NewAuditLogSink(alog)
	env.guard = api.NewEmergencyGuard(api.EmergencyGuardConfig{
		Verifier: api.ReauthVerifierConfig{
			KeyLoader: env.keyLoader,
			TTL:       api.DefaultReauthTTL,
			ClockSkew: api.DefaultReauthClockSkew,
			Now:       nowFn,
		},
		Audit: auditSink,
	})

	srv, err := api.NewServer(api.Config{
		Profile: limits.Lean,
	}, api.Deps{
		Store:      st,
		Tokens:     env.tokens,
		Roles:      env.roles,
		ReauthKeys: env.keyLoader,
		Audit:      auditSink,
		Now:        nowFn,
	})
	if err != nil {
		t.Fatalf("api.NewServer: %v", err)
	}
	env.srv = srv

	env.handler = &wp195EmergencyHandlers{
		roles: env.roles,
		guard: env.guard,
		nodes: map[string]v1.NodeState{
			"node_mac_1": v1.NodeState_NODE_STATE_ONLINE,
		},
	}
	srv.Register(func(cs *connect.Server) {
		guildhallv1connect.RegisterAdminServiceHandler(cs, env.handler)
		guildhallv1connect.RegisterBuildServiceHandler(cs, env.handler)
	})

	env.httpSrv = httptest.NewServer(srv.Handler())
	t.Cleanup(env.httpSrv.Close)

	rpcClient := connect.NewClient(connecthttp.NewTransport(env.httpSrv.Client(), env.httpSrv.URL+"/rpc"))
	env.adminCli = guildhallv1connect.NewAdminServiceClient(rpcClient)
	env.buildCli = guildhallv1connect.NewBuildServiceClient(rpcClient)
	return env
}

func (e *wp195Env) registerDeviceKey(t *testing.T, deviceID string) *ecdsa.PrivateKey {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey(P256): %v", err)
	}
	spki, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatalf("MarshalPKIXPublicKey: %v", err)
	}
	e.keyLoader.keys[deviceID] = spki
	return priv
}

func (e *wp195Env) signReauthDER(t *testing.T, priv *ecdsa.PrivateKey, proc, idemKey string, at time.Time) *v1.Reauth {
	t.Helper()
	unixMs := at.UTC().UnixMilli()
	payload := api.ReauthSigningPayload(proc, idemKey, unixMs)
	digest := sha256.Sum256(payload)
	sig, err := ecdsa.SignASN1(rand.Reader, priv, digest[:])
	if err != nil {
		t.Fatalf("SignASN1: %v", err)
	}
	return &v1.Reauth{UnixMs: unixMs, Signature: sig}
}

func (e *wp195Env) signReauthRawP1363(t *testing.T, priv *ecdsa.PrivateKey, proc, idemKey string, at time.Time) *v1.Reauth {
	t.Helper()
	unixMs := at.UTC().UnixMilli()
	payload := api.ReauthSigningPayload(proc, idemKey, unixMs)
	digest := sha256.Sum256(payload)
	r, s, err := ecdsa.Sign(rand.Reader, priv, digest[:])
	if err != nil {
		t.Fatalf("ecdsa.Sign: %v", err)
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return &v1.Reauth{UnixMs: unixMs, Signature: sig}
}

func wp195AuthCtx(token string) context.Context {
	ctx, info := connect.NewClientContext(context.Background())
	info.RequestHeader().Set("Authorization", "Bearer "+token)
	info.RequestHeader().Set("X-Guildhall-Protocol-Version", "1")
	return ctx
}

type auditRow struct {
	Seq     int64
	Actor   string
	Action  string
	Target  string
	Details map[string]any
}

func (e *wp195Env) queryAuditRows(t *testing.T) []auditRow {
	t.Helper()
	var rowsOut []auditRow
	err := e.st.Read(context.Background(), func(r *store.Reader) error {
		rows, err := r.QueryContext(context.Background(), `SELECT seq, actor, action, target, details FROM audit ORDER BY seq ASC`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var ar auditRow
			var raw string
			if err := rows.Scan(&ar.Seq, &ar.Actor, &ar.Action, &ar.Target, &raw); err != nil {
				return err
			}
			_ = json.Unmarshal([]byte(raw), &ar.Details)
			rowsOut = append(rowsOut, ar)
		}
		return rows.Err()
	})
	if err != nil {
		t.Fatalf("queryAuditRows: %v", err)
	}
	return rowsOut
}

// ---------- Acceptance (a): H5 AckAlert Fresh (<5m) vs Stale (>5m) + Canonical Audit Fields ----------

func TestWP195_AcceptanceA_H5AckAlertFreshVsStaleAndAudit(t *testing.T) {
	env := newWP195Env(t)
	env.roles.grants["mem_onduty_admin"] = []identity.Role{identity.RoleAdmin}

	freshAt := env.now.Add(-2 * time.Minute)
	staleAt := env.now.Add(-6 * time.Minute)

	env.tokens.sessions["tok_h5_fresh"] = identity.Session{
		MemberID:   "mem_onduty_admin",
		DeviceID:   "dev_h5_feishu_01",
		ClientKind: identity.ClientKindH5,
		ReauthAt:   &freshAt,
	}
	env.tokens.sessions["tok_h5_stale"] = identity.Session{
		MemberID:   "mem_onduty_admin",
		DeviceID:   "dev_h5_feishu_02",
		ClientKind: identity.ClientKindH5,
		ReauthAt:   &staleAt,
	}

	// 1. Stale (> 5m) H5 Feishu token MUST return canonical `unauthenticated/reauth_required`!
	_, err := env.adminCli.AckAlert(wp195AuthCtx("tok_h5_stale"), &v1.AckAlertRequest{
		IdempotencyKey: "ack_stale_1",
		AlertId:        "alr_01",
	})
	if det, ok := api.ExtractErrorDetail(err); !ok || connect.CodeOf(err) != connect.CodeUnauthenticated || det.GetReason() != api.ReasonReauthRequired {
		t.Fatalf("stale H5 AckAlert: err=%v det=%+v, want unauthenticated/reauth_required", err, det)
	}

	// 2. Fresh (< 5m) H5 Feishu reauth succeeds and writes canonical audit `{actor, device, client="h5", reauth_kind="feishu_reauth"}`!
	resp, err := env.adminCli.AckAlert(wp195AuthCtx("tok_h5_fresh"), &v1.AckAlertRequest{
		IdempotencyKey: "ack_fresh_1",
		AlertId:        "alr_01",
	})
	if err != nil || resp.GetAlert().GetId() != "alr_01" || resp.GetAlert().GetState() != v1.AlertState_ALERT_STATE_ACKED {
		t.Fatalf("fresh H5 AckAlert = (%+v, %v)", resp, err)
	}

	rows := env.queryAuditRows(t)
	var found bool
	for _, r := range rows {
		if r.Action == "alert.acked" && r.Target == "alr_01" {
			found = true
			if r.Actor != "mem_onduty_admin" {
				t.Fatalf("audit actor = %q, want mem_onduty_admin", r.Actor)
			}
			if r.Details["device"] != "dev_h5_feishu_01" {
				t.Fatalf("audit device = %v, want dev_h5_feishu_01", r.Details["device"])
			}
			if r.Details["client"] != "h5" {
				t.Fatalf("audit client = %v, want h5", r.Details["client"])
			}
			if r.Details["reauth_kind"] != api.ReauthKindFeishu {
				t.Fatalf("audit reauth_kind = %v, want %q", r.Details["reauth_kind"], api.ReauthKindFeishu)
			}
		}
	}
	if !found {
		t.Fatalf("expected canonical alert.acked audit row, got %+v", rows)
	}

	vrep, err := audit.Verify(context.Background(), env.st)
	if err != nil || !vrep.OK {
		t.Fatalf("audit.Verify: ok=%v err=%v", vrep.OK, err)
	}
}

// ---------- Acceptance (b): All 5 Allowed Emergency Actions Across H5, iOS Secure Enclave, and Android Keystore ----------

func TestWP195_AcceptanceB_AllFiveEmergencyActionsAcrossH5IOSAndroid(t *testing.T) {
	env := newWP195Env(t)
	env.roles.grants["mem_super"] = []identity.Role{identity.RoleSuperAdmin}

	freshAt := env.now.Add(-90 * time.Second)
	iosPriv := env.registerDeviceKey(t, "dev_ios_enclave_1")
	androidPriv := env.registerDeviceKey(t, "dev_android_keystore_1")
	roguePriv := env.registerDeviceKey(t, "dev_rogue_other")

	env.tokens.sessions["tok_h5"] = identity.Session{
		MemberID: "mem_super", DeviceID: "dev_h5_1", ClientKind: identity.ClientKindH5, ReauthAt: &freshAt,
	}
	env.tokens.sessions["tok_ios"] = identity.Session{
		MemberID: "mem_super", DeviceID: "dev_ios_enclave_1", ClientKind: identity.ClientKindIOS,
	}
	env.tokens.sessions["tok_android"] = identity.Session{
		MemberID: "mem_super", DeviceID: "dev_android_keystore_1", ClientKind: identity.ClientKindAndroid,
	}

	clients := []struct {
		name           string
		token          string
		wantReauthKind string
		reauthFor      func(proc, idem string) *v1.Reauth
	}{
		{
			name:           "h5",
			token:          "tok_h5",
			wantReauthKind: api.ReauthKindFeishu,
			reauthFor:      func(_, _ string) *v1.Reauth { return nil },
		},
		{
			name:           "ios_secure_enclave_p256_der",
			token:          "tok_ios",
			wantReauthKind: api.ReauthKindSecureEnclave,
			reauthFor: func(proc, idem string) *v1.Reauth {
				return env.signReauthDER(t, iosPriv, proc, idem, env.now)
			},
		},
		{
			name:           "android_keystore_p256_p1363",
			token:          "tok_android",
			wantReauthKind: api.ReauthKindAndroidKeystore,
			reauthFor: func(proc, idem string) *v1.Reauth {
				return env.signReauthRawP1363(t, androidPriv, proc, idem, env.now)
			},
		},
	}

	for _, cl := range clients {
		t.Run(cl.name, func(t *testing.T) {
			ctx := wp195AuthCtx(cl.token)

			// 1a. AckAlert
			k1 := "ack_" + cl.name
			if _, err := env.adminCli.AckAlert(ctx, &v1.AckAlertRequest{
				IdempotencyKey: k1,
				AlertId:        "alr_" + cl.name,
				Reauth:         cl.reauthFor(guildhallv1connect.AdminServiceAckAlertProcedure, k1),
			}); err != nil {
				t.Fatalf("%s AckAlert: %v", cl.name, err)
			}

			// 1b. AssignAlert
			k2 := "assign_" + cl.name
			if _, err := env.adminCli.AssignAlert(ctx, &v1.AssignAlertRequest{
				IdempotencyKey: k2,
				AlertId:        "alr_" + cl.name,
				ToMemberId:     "mem_backup",
				Reauth:         cl.reauthFor(guildhallv1connect.AdminServiceAssignAlertProcedure, k2),
			}); err != nil {
				t.Fatalf("%s AssignAlert: %v", cl.name, err)
			}

			// 2a. PauseQueue
			k3 := "pause_" + cl.name
			if resp, err := env.buildCli.PauseQueue(ctx, &v1.PauseQueueRequest{
				IdempotencyKey: k3,
				Reason:         "incident mitigation",
				Reauth:         cl.reauthFor(guildhallv1connect.BuildServicePauseQueueProcedure, k3),
			}); err != nil || !resp.GetStatus().GetPaused() {
				t.Fatalf("%s PauseQueue = (%+v, %v)", cl.name, resp, err)
			}

			// 2b. ResumeQueue
			k4 := "resume_" + cl.name
			if resp, err := env.buildCli.ResumeQueue(ctx, &v1.ResumeQueueRequest{
				IdempotencyKey: k4,
				Reauth:         cl.reauthFor(guildhallv1connect.BuildServiceResumeQueueProcedure, k4),
			}); err != nil || resp.GetStatus().GetPaused() {
				t.Fatalf("%s ResumeQueue = (%+v, %v)", cl.name, resp, err)
			}

			// 3. RunHeavyJobsNow
			k5 := "heavy_" + cl.name
			if resp, err := env.adminCli.RunHeavyJobsNow(ctx, &v1.RunHeavyJobsNowRequest{
				IdempotencyKey: k5,
				Reason:         "urgent release test",
				Reauth:         cl.reauthFor(guildhallv1connect.AdminServiceRunHeavyJobsNowProcedure, k5),
			}); err != nil || !resp.GetWindow().GetManual() {
				t.Fatalf("%s RunHeavyJobsNow = (%+v, %v)", cl.name, resp, err)
			}

			// 4a. DrainBuildNode (drain: enable=false)
			k6 := "drain_" + cl.name
			if resp, err := env.adminCli.DrainBuildNode(ctx, &v1.DrainBuildNodeRequest{
				IdempotencyKey: k6,
				NodeId:         "node_mac_1",
				Enable:         false,
				Reauth:         cl.reauthFor(guildhallv1connect.AdminServiceDrainBuildNodeProcedure, k6),
			}); err != nil || resp.GetNode().GetState() != v1.NodeState_NODE_STATE_DRAINING {
				t.Fatalf("%s DrainBuildNode(drain) = (%+v, %v)", cl.name, resp, err)
			}

			// 4b. DrainBuildNode (re-enable: enable=true)
			k7 := "enable_" + cl.name
			if resp, err := env.adminCli.DrainBuildNode(ctx, &v1.DrainBuildNodeRequest{
				IdempotencyKey: k7,
				NodeId:         "node_mac_1",
				Enable:         true,
				Reauth:         cl.reauthFor(guildhallv1connect.AdminServiceDrainBuildNodeProcedure, k7),
			}); err != nil || resp.GetNode().GetState() != v1.NodeState_NODE_STATE_ONLINE {
				t.Fatalf("%s DrainBuildNode(enable) = (%+v, %v)", cl.name, resp, err)
			}

			// 5. KillSwitch (on -> off scope "all")
			k8 := "ks_on_" + cl.name
			if resp, err := env.adminCli.KillSwitch(ctx, &v1.KillSwitchRequest{
				IdempotencyKey: k8,
				On:             true,
				Scope:          "all",
				Reauth:         cl.reauthFor(guildhallv1connect.AdminServiceKillSwitchProcedure, k8),
			}); err != nil || !resp.GetStatus().GetOn() {
				t.Fatalf("%s KillSwitch(on) = (%+v, %v)", cl.name, resp, err)
			}
			k9 := "ks_off_" + cl.name
			if resp, err := env.adminCli.KillSwitch(ctx, &v1.KillSwitchRequest{
				IdempotencyKey: k9,
				On:             false,
				Scope:          "all",
				Reauth:         cl.reauthFor(guildhallv1connect.AdminServiceKillSwitchProcedure, k9),
			}); err != nil || resp.GetStatus().GetOn() {
				t.Fatalf("%s KillSwitch(off) = (%+v, %v)", cl.name, resp, err)
			}
		})
	}

	// Negative mobile crypto checks (§18.8 step 3):
	// (i) Signed by another device's P-256 key -> refused with reauth_required!
	rogueReauth := env.signReauthDER(t, roguePriv, guildhallv1connect.AdminServiceKillSwitchProcedure, "ks_rogue_1", env.now)
	if _, err := env.adminCli.KillSwitch(wp195AuthCtx("tok_ios"), &v1.KillSwitchRequest{
		IdempotencyKey: "ks_rogue_1", On: true, Scope: "all", Reauth: rogueReauth,
	}); !isReauthRequired(err) {
		t.Fatalf("wrong-device key KillSwitch err=%v, want reauth_required", err)
	}

	// (ii) Proof older than 60s -> refused with reauth_required!
	staleMobileReauth := env.signReauthDER(t, iosPriv, guildhallv1connect.AdminServiceKillSwitchProcedure, "ks_old_1", env.now.Add(-90*time.Second))
	if _, err := env.adminCli.KillSwitch(wp195AuthCtx("tok_ios"), &v1.KillSwitchRequest{
		IdempotencyKey: "ks_old_1", On: true, Scope: "all", Reauth: staleMobileReauth,
	}); !isReauthRequired(err) {
		t.Fatalf("stale (>60s) mobile signature err=%v, want reauth_required", err)
	}

	// (iii) Single-use proof replay directly via EmergencyGuard -> second use refused with reauth_required & audited!
	singleProof := env.signReauthDER(t, iosPriv, guildhallv1connect.AdminServiceAckAlertProcedure, "replay_key_1", env.now)
	iosSess := env.tokens.sessions["tok_ios"]
	if _, err := env.guard.VerifyAndConsume(context.Background(), iosSess, guildhallv1connect.AdminServiceAckAlertProcedure, "replay_key_1", singleProof); err != nil {
		t.Fatalf("first VerifyAndConsume: %v", err)
	}
	if _, err := env.guard.VerifyAndConsume(context.Background(), iosSess, guildhallv1connect.AdminServiceAckAlertProcedure, "replay_key_1", singleProof); !isReauthRequired(err) {
		t.Fatalf("replayed mobile proof err=%v, want reauth_required", err)
	}

	// Verify audit rows recorded exact reauth_kind for all three client families (feishu_reauth, secure_enclave, android_keystore).
	seenKinds := map[string]bool{}
	for _, r := range env.queryAuditRows(t) {
		if rk, ok := r.Details["reauth_kind"].(string); ok {
			seenKinds[rk] = true
		}
	}
	for _, want := range []string{api.ReauthKindFeishu, api.ReauthKindSecureEnclave, api.ReauthKindAndroidKeystore} {
		if !seenKinds[want] {
			t.Fatalf("missing audit reauth_kind %q; saw %v", want, seenKinds)
		}
	}
}

// ---------- Acceptance (c): Non-Emergency Admin Writes From Mobile/H5 Return permission_denied/desktop_required ----------

func TestWP195_AcceptanceC_NonEmergencyAdminWritesRefusedDesktopRequired(t *testing.T) {
	env := newWP195Env(t)
	env.roles.grants["mem_super"] = []identity.Role{identity.RoleSuperAdmin}
	freshAt := env.now.Add(-1 * time.Minute)

	mobileTokens := map[string]identity.Session{
		"tok_h5":      {MemberID: "mem_super", DeviceID: "dev_h5", ClientKind: identity.ClientKindH5, ReauthAt: &freshAt},
		"tok_ios":     {MemberID: "mem_super", DeviceID: "dev_ios", ClientKind: identity.ClientKindIOS},
		"tok_ipados":  {MemberID: "mem_super", DeviceID: "dev_ipados", ClientKind: identity.ClientKindIPadOS},
		"tok_android": {MemberID: "mem_super", DeviceID: "dev_android", ClientKind: identity.ClientKindAndroid},
	}
	for tok, sess := range mobileTokens {
		env.tokens.sessions[tok] = sess
	}
	env.tokens.sessions["tok_macos"] = identity.Session{
		MemberID: "mem_super", DeviceID: "dev_macos", ClientKind: identity.ClientKindMacOS,
	}

	for tok := range mobileTokens {
		ctx := wp195AuthCtx(tok)

		// SaveArchiveRemote -> permission_denied/desktop_required
		_, err := env.adminCli.SaveArchiveRemote(ctx, &v1.SaveArchiveRemoteRequest{
			IdempotencyKey: "arch_" + tok,
		})
		assertDesktopRequired(t, tok+" SaveArchiveRemote", err)

		// UpdatePolicy -> permission_denied/desktop_required
		_, err = env.adminCli.UpdatePolicy(ctx, &v1.UpdatePolicyRequest{
			IdempotencyKey: "pol_" + tok,
			Key:            "turn.queue.merge_same_sender",
			ValueJson:      "true",
		})
		assertDesktopRequired(t, tok+" UpdatePolicy", err)

		// ResolveAlert -> desktop-only (only AckAlert and AssignAlert are emergency level E!)
		_, err = env.adminCli.ResolveAlert(ctx, &v1.ResolveAlertRequest{
			IdempotencyKey: "res_" + tok,
			AlertId:        "alr_01",
			Note:           "resolved",
		})
		assertDesktopRequired(t, tok+" ResolveAlert", err)

		// UpdateBuildNode -> desktop-only (mobile/H5 uses DrainBuildNode!)
		_, err = env.adminCli.UpdateBuildNode(ctx, &v1.UpdateBuildNodeRequest{
			IdempotencyKey: "upd_node_" + tok,
			Id:             "node_mac_1",
		})
		assertDesktopRequired(t, tok+" UpdateBuildNode", err)
	}

	// Desktop macOS succeeds on SaveArchiveRemote and UpdatePolicy (non-vacuous check)!
	if _, err := env.adminCli.SaveArchiveRemote(wp195AuthCtx("tok_macos"), &v1.SaveArchiveRemoteRequest{
		IdempotencyKey: "arch_macos",
	}); err != nil {
		t.Fatalf("desktop macOS SaveArchiveRemote failed: %v", err)
	}
	if _, err := env.adminCli.UpdatePolicy(wp195AuthCtx("tok_macos"), &v1.UpdatePolicyRequest{
		IdempotencyKey: "pol_macos",
		Key:            "turn.queue.merge_same_sender",
		ValueJson:      "true",
	}); err != nil {
		t.Fatalf("desktop macOS UpdatePolicy failed: %v", err)
	}
}

// ---------- Acceptance (d): Releasing Kill Switch Scope `all` Requires super_admin (Refused for admin) ----------

func TestWP195_AcceptanceD_KillSwitchReleaseAllRequiresSuperAdmin(t *testing.T) {
	env := newWP195Env(t)
	env.roles.grants["mem_admin"] = []identity.Role{identity.RoleAdmin}
	env.roles.grants["mem_super"] = []identity.Role{identity.RoleSuperAdmin}

	freshAt := env.now.Add(-1 * time.Minute)
	adminIOSPriv := env.registerDeviceKey(t, "dev_admin_ios")
	superIOSPriv := env.registerDeviceKey(t, "dev_super_ios")

	env.tokens.sessions["tok_admin_h5"] = identity.Session{
		MemberID: "mem_admin", DeviceID: "dev_admin_h5", ClientKind: identity.ClientKindH5, ReauthAt: &freshAt,
	}
	env.tokens.sessions["tok_super_h5"] = identity.Session{
		MemberID: "mem_super", DeviceID: "dev_super_h5", ClientKind: identity.ClientKindH5, ReauthAt: &freshAt,
	}
	env.tokens.sessions["tok_admin_ios"] = identity.Session{
		MemberID: "mem_admin", DeviceID: "dev_admin_ios", ClientKind: identity.ClientKindIOS,
	}
	env.tokens.sessions["tok_super_ios"] = identity.Session{
		MemberID: "mem_super", DeviceID: "dev_super_ios", ClientKind: identity.ClientKindIOS,
	}

	// Admin CAN engage kill switch scope `all` from H5.
	if resp, err := env.adminCli.KillSwitch(wp195AuthCtx("tok_admin_h5"), &v1.KillSwitchRequest{
		IdempotencyKey: "ks_engage_admin", On: true, Scope: "all",
	}); err != nil || !resp.GetStatus().GetOn() {
		t.Fatalf("admin engage KillSwitch(all) = (%+v, %v)", resp, err)
	}

	// Admin attempting to RELEASE kill switch scope `all` from H5 MUST be refused with permission_denied/super_admin_only!
	_, err := env.adminCli.KillSwitch(wp195AuthCtx("tok_admin_h5"), &v1.KillSwitchRequest{
		IdempotencyKey: "ks_rel_admin_h5", On: false, Scope: "all",
	})
	if det, ok := api.ExtractErrorDetail(err); !ok || connect.CodeOf(err) != connect.CodePermissionDenied || det.GetReason() != api.ReasonSuperAdminOnly {
		t.Fatalf("admin H5 release KillSwitch(all): err=%v det=%+v, want permission_denied/super_admin_only", err, det)
	}

	// Admin attempting to RELEASE kill switch scope `all` from iOS (even with valid Secure Enclave sig!) MUST be refused!
	_, err = env.adminCli.KillSwitch(wp195AuthCtx("tok_admin_ios"), &v1.KillSwitchRequest{
		IdempotencyKey: "ks_rel_admin_ios",
		On:             false,
		Scope:          "all",
		Reauth:         env.signReauthDER(t, adminIOSPriv, guildhallv1connect.AdminServiceKillSwitchProcedure, "ks_rel_admin_ios", env.now),
	})
	if det, ok := api.ExtractErrorDetail(err); !ok || connect.CodeOf(err) != connect.CodePermissionDenied || det.GetReason() != api.ReasonSuperAdminOnly {
		t.Fatalf("admin iOS release KillSwitch(all): err=%v det=%+v, want permission_denied/super_admin_only", err, det)
	}

	// Super Admin releasing kill switch scope `all` from H5 SUCCEEDS!
	if resp, err := env.adminCli.KillSwitch(wp195AuthCtx("tok_super_h5"), &v1.KillSwitchRequest{
		IdempotencyKey: "ks_rel_super_h5", On: false, Scope: "all",
	}); err != nil || resp.GetStatus().GetOn() {
		t.Fatalf("super_admin H5 release KillSwitch(all) = (%+v, %v)", resp, err)
	}

	// Re-engage, then Super Admin releasing from iOS with P-256 signature SUCCEEDS!
	_, _ = env.adminCli.KillSwitch(wp195AuthCtx("tok_admin_h5"), &v1.KillSwitchRequest{
		IdempotencyKey: "ks_engage_admin_2", On: true, Scope: "all",
	})
	if resp, err := env.adminCli.KillSwitch(wp195AuthCtx("tok_super_ios"), &v1.KillSwitchRequest{
		IdempotencyKey: "ks_rel_super_ios",
		On:             false,
		Scope:          "all",
		Reauth:         env.signReauthDER(t, superIOSPriv, guildhallv1connect.AdminServiceKillSwitchProcedure, "ks_rel_super_ios", env.now),
	}); err != nil || resp.GetStatus().GetOn() {
		t.Fatalf("super_admin iOS release KillSwitch(all) = (%+v, %v)", resp, err)
	}
}

// ---------- Acceptance (e): Go Reference Reducers Conformance For All 5 Emergency Actions ----------

func TestWP195_AcceptanceE_GoReferenceReducersAllFiveEmergencyActions(t *testing.T) {
	const t0 int64 = 1_765_735_200_000

	// 1. Hub topic reducer: AckAlert, AssignAlert, RunHeavyJobsNow (hub.window), Drain/Enable node (node.state), KillSwitch (HubStatus).
	hubFrames := []*v1.ServerFrame{
		// Initial snapshot with 1 open alert and 1 online build node.
		{
			Frame: &v1.ServerFrame_Snapshot{
				Snapshot: &v1.Snapshot{
					Topic: "hub",
					Seq:   1,
					State: &v1.Snapshot_Hub{
						Hub: &v1.HubSnapshot{
							Status: &v1.HubStatus{
								KillSwitch: &v1.KillSwitchStatus{On: false, Scope: "all"},
							},
							OpenAlerts: []*v1.Alert{
								{
									Id:       "alr_emg_1",
									Kind:     "hub_memory_pressure",
									Severity: v1.AlertSeverity_ALERT_SEVERITY_CRITICAL,
									State:    v1.AlertState_ALERT_STATE_OPEN,
								},
							},
							Nodes: []*v1.BuildNode{
								{
									Id:      "node_emg_1",
									Name:    "Mac Build Box",
									State:   v1.NodeState_NODE_STATE_ONLINE,
									Enabled: true,
								},
							},
						},
					},
				},
			},
		},
		// Emergency Action 1a: alert.acked
		{
			Frame: &v1.ServerFrame_Event{
				Event: &v1.Event{
					Topic: "hub",
					Seq:   2,
					Type:  "alert.acked",
					At:    t0 + 1000,
					Payload: &v1.Event_AlertAcked{
						AlertAcked: &v1.AlertPayload{
							Alert: &v1.Alert{
								Id:       "alr_emg_1",
								Kind:     "hub_memory_pressure",
								Severity: v1.AlertSeverity_ALERT_SEVERITY_CRITICAL,
								State:    v1.AlertState_ALERT_STATE_ACKED,
								AckedBy:  &v1.MemberRef{MemberId: "mem_onduty_admin", Name: "OnDuty Admin"},
								AckedAt:  proto.Int64(t0 + 1000),
							},
						},
					},
				},
			},
		},
		// Emergency Action 1b: alert.assigned
		{
			Frame: &v1.ServerFrame_Event{
				Event: &v1.Event{
					Topic: "hub",
					Seq:   3,
					Type:  "alert.assigned",
					At:    t0 + 2000,
					Payload: &v1.Event_AlertAssigned{
						AlertAssigned: &v1.AlertPayload{
							Alert: &v1.Alert{
								Id:         "alr_emg_1",
								Kind:       "hub_memory_pressure",
								Severity:   v1.AlertSeverity_ALERT_SEVERITY_CRITICAL,
								State:      v1.AlertState_ALERT_STATE_ACKED,
								AckedBy:    &v1.MemberRef{MemberId: "mem_onduty_admin", Name: "OnDuty Admin"},
								AckedAt:    proto.Int64(t0 + 1000),
								AssignedTo: &v1.MemberRef{MemberId: "mem_backup", Name: "Backup Admin"},
							},
						},
					},
				},
			},
		},
		// Emergency Action 3: hub.window (RunHeavyJobsNow manual start)
		{
			Frame: &v1.ServerFrame_Event{
				Event: &v1.Event{
					Topic: "hub",
					Seq:   4,
					Type:  "hub.window",
					At:    t0 + 3000,
					Payload: &v1.Event_HubWindow{
						HubWindow: &v1.HubWindowPayload{
							Window: &v1.WindowStatus{
								Enabled:   true,
								Effective: true,
								Active:    true,
								Manual:    true,
								ManualBy:  "mem_onduty_admin",
								ManualAt:  proto.Int64(t0 + 3000),
								Start:     "23:00",
								End:       "03:00",
								State:     v1.WindowState_WINDOW_STATE_ACTIVE,
							},
							ManualBy: "mem_onduty_admin",
							ManualAt: proto.Int64(t0 + 3000),
						},
					},
				},
			},
		},
		// Emergency Action 4a: node.state -> DRAINING
		{
			Frame: &v1.ServerFrame_Event{
				Event: &v1.Event{
					Topic: "hub",
					Seq:   5,
					Type:  "node.state",
					At:    t0 + 4000,
					Payload: &v1.Event_NodeState{
						NodeState: &v1.NodeStatePayload{
							Node: &v1.BuildNode{
								Id:      "node_emg_1",
								Name:    "Mac Build Box",
								State:   v1.NodeState_NODE_STATE_DRAINING,
								Enabled: false,
							},
						},
					},
				},
			},
		},
		// Emergency Action 4b: node.state -> ONLINE (re-enabled)
		{
			Frame: &v1.ServerFrame_Event{
				Event: &v1.Event{
					Topic: "hub",
					Seq:   6,
					Type:  "node.state",
					At:    t0 + 5000,
					Payload: &v1.Event_NodeState{
						NodeState: &v1.NodeStatePayload{
							Node: &v1.BuildNode{
								Id:      "node_emg_1",
								Name:    "Mac Build Box",
								State:   v1.NodeState_NODE_STATE_ONLINE,
								Enabled: true,
							},
						},
					},
				},
			},
		},
		// Emergency Action 5a: KillSwitch ON via connection-wide HubStatus frame
		{
			Frame: &v1.ServerFrame_HubStatus{
				HubStatus: &v1.HubStatus{
					KillSwitch: &v1.KillSwitchStatus{On: true, Scope: "all"},
					Degraded: []*v1.DegradedReason{
						{Kind: v1.DegradedKind_DEGRADED_KIND_QUEUE_PAUSED, Since: t0 + 6000},
					},
				},
			},
		},
		// Emergency Action 5b: KillSwitch OFF (released by super_admin)
		{
			Frame: &v1.ServerFrame_HubStatus{
				HubStatus: &v1.HubStatus{
					KillSwitch: &v1.KillSwitchStatus{On: false, Scope: "all"},
				},
			},
		},
	}

	// Deterministic double-run verification: two independent reducer passes produce byte-identical JSON states!
	runHubPass := func() (reducers.HubState, []byte) {
		state := reducers.NewHubState()
		for i, f := range hubFrames {
			state = reducers.ReduceHub(state, f)
			if state.LastOutcome == reducers.OutcomeIgnored || state.LastOutcome == reducers.OutcomeUnknownEvent {
				t.Fatalf("hub frame %d unexpectedly ignored/unknown: %s", i, state.LastOutcome)
			}
			// Intermediate state assertions:
			switch i {
			case 1: // AckAlert
				if len(state.OpenAlerts) != 1 || state.OpenAlerts[0].State != v1.AlertState_ALERT_STATE_ACKED.String() {
					t.Fatalf("after alert.acked: %+v", state.OpenAlerts)
				}
			case 2: // AssignAlert
				if state.OpenAlerts[0].AssignedTo == nil || state.OpenAlerts[0].AssignedTo.MemberID != "mem_backup" {
					t.Fatalf("after alert.assigned: %+v", state.OpenAlerts[0])
				}
			case 3: // RunHeavyJobsNow
				if state.Status == nil || state.Status.Window == nil || !state.Status.Window.Manual || !state.Status.Window.Active {
					t.Fatalf("after hub.window manual: %+v", state.Status)
				}
			case 4: // DrainBuildNode
				if len(state.Nodes) != 1 || state.Nodes[0].State != v1.NodeState_NODE_STATE_DRAINING.String() || state.Nodes[0].Enabled {
					t.Fatalf("after node.state draining: %+v", state.Nodes)
				}
			case 5: // Enable BuildNode
				if state.Nodes[0].State != v1.NodeState_NODE_STATE_ONLINE.String() || !state.Nodes[0].Enabled {
					t.Fatalf("after node.state online: %+v", state.Nodes)
				}
			case 6: // KillSwitch ON
				if state.Status == nil || state.Status.KillSwitch == nil || !state.Status.KillSwitch.On || !state.HeaderIndicator.Visible {
					t.Fatalf("after KillSwitch ON: status=%+v indicator=%+v", state.Status, state.HeaderIndicator)
				}
			case 7: // KillSwitch OFF
				if state.Status == nil || state.Status.KillSwitch == nil || state.Status.KillSwitch.On || state.HeaderIndicator.Visible {
					t.Fatalf("after KillSwitch OFF: status=%+v indicator=%+v", state.Status, state.HeaderIndicator)
				}
			}
		}
		raw, err := json.Marshal(state)
		if err != nil {
			t.Fatalf("marshal HubState: %v", err)
		}
		return state, raw
	}

	hubState1, hubJSON1 := runHubPass()
	_, hubJSON2 := runHubPass()
	if string(hubJSON1) != string(hubJSON2) {
		t.Fatalf("non-deterministic HubState reducer output!\nrun1=%s\nrun2=%s", hubJSON1, hubJSON2)
	}
	if hubState1.LastSeq != 6 {
		t.Fatalf("final hub LastSeq = %d, want 6", hubState1.LastSeq)
	}

	// 2. Buildq topic reducer: Emergency Action 2 (PauseQueue / ResumeQueue) + Emergency Action 3 (build.job.manual_window).
	bqFrames := []*v1.ServerFrame{
		{
			Frame: &v1.ServerFrame_Snapshot{
				Snapshot: &v1.Snapshot{
					Topic: "buildq",
					Seq:   1,
					State: &v1.Snapshot_Buildq{
						Buildq: &v1.BuildqSnapshot{
							Status: &v1.QueueStatus{Paused: false, Length: 2},
						},
					},
				},
			},
		},
		// PauseQueue -> buildq.changed (paused=true)
		{
			Frame: &v1.ServerFrame_Event{
				Event: &v1.Event{
					Topic: "buildq",
					Seq:   2,
					Type:  "buildq.changed",
					At:    t0 + 1000,
					Payload: &v1.Event_BuildqChanged{
						BuildqChanged: &v1.BuildqChanged{
							Status: &v1.QueueStatus{
								Paused:   true,
								PausedBy: "mem_onduty_admin",
								Length:   2,
							},
						},
					},
				},
			},
		},
		// ResumeQueue -> buildq.changed (paused=false)
		{
			Frame: &v1.ServerFrame_Event{
				Event: &v1.Event{
					Topic: "buildq",
					Seq:   3,
					Type:  "buildq.changed",
					At:    t0 + 2000,
					Payload: &v1.Event_BuildqChanged{
						BuildqChanged: &v1.BuildqChanged{
							Status: &v1.QueueStatus{Paused: false, Length: 2},
						},
					},
				},
			},
		},
		// RunHeavyJobsNow -> build.job.manual_window
		{
			Frame: &v1.ServerFrame_Event{
				Event: &v1.Event{
					Topic: "buildq",
					Seq:   4,
					Type:  "build.job.manual_window",
					At:    t0 + 3000,
					Payload: &v1.Event_BuildJobManualWindow{
						BuildJobManualWindow: &v1.ManualWindowPayload{
							ManualWindow: &v1.ManualWindow{
								By:     "mem_onduty_admin",
								ByName: "OnDuty Admin",
								At:     t0 + 3000,
							},
						},
					},
				},
			},
		},
	}

	runBQPass := func() (reducers.BuildqState, []byte) {
		st := reducers.NewBuildqState()
		for i, f := range bqFrames {
			st = reducers.ReduceBuildq(st, f)
			if st.LastOutcome == reducers.OutcomeIgnored || st.LastOutcome == reducers.OutcomeUnknownEvent {
				t.Fatalf("buildq frame %d unexpectedly ignored/unknown: %s", i, st.LastOutcome)
			}
			switch i {
			case 1:
				if st.Status == nil || !st.Status.Paused || st.Status.PausedBy != "mem_onduty_admin" {
					t.Fatalf("after PauseQueue: %+v", st.Status)
				}
			case 2:
				if st.Status == nil || st.Status.Paused {
					t.Fatalf("after ResumeQueue: %+v", st.Status)
				}
			case 3:
				if st.Status == nil || st.Status.ManualWindow == nil || st.Status.ManualWindow.By != "mem_onduty_admin" {
					t.Fatalf("after build.job.manual_window: %+v", st.Status)
				}
			}
		}
		raw, err := json.Marshal(st)
		if err != nil {
			t.Fatalf("marshal BuildqState: %v", err)
		}
		return st, raw
	}

	bqState1, bqJSON1 := runBQPass()
	_, bqJSON2 := runBQPass()
	if string(bqJSON1) != string(bqJSON2) {
		t.Fatalf("non-deterministic BuildqState reducer output!\nrun1=%s\nrun2=%s", bqJSON1, bqJSON2)
	}
	if bqState1.LastSeq != 4 {
		t.Fatalf("final buildq LastSeq = %d, want 4", bqState1.LastSeq)
	}
}

// ---------- Supporting Stubs & Handlers ----------

func assertDesktopRequired(t *testing.T, label string, err error) {
	t.Helper()
	det, ok := api.ExtractErrorDetail(err)
	if !ok || connect.CodeOf(err) != connect.CodePermissionDenied || det.GetReason() != api.ReasonDesktopRequired {
		t.Fatalf("%s: err=%v det=%+v, want permission_denied/desktop_required", label, err, det)
	}
}

func isReauthRequired(err error) bool {
	det, ok := api.ExtractErrorDetail(err)
	if ok && connect.CodeOf(err) == connect.CodeUnauthenticated && det.GetReason() == api.ReasonReauthRequired {
		return true
	}
	var ae *api.Error
	if errors.As(err, &ae) && ae.Reason == api.ReasonReauthRequired {
		return true
	}
	return false
}

type wp195TokenVerifier struct {
	sessions map[string]identity.Session
}

func (v *wp195TokenVerifier) VerifyAccessToken(_ context.Context, tok string) (identity.Session, error) {
	sess, ok := v.sessions[tok]
	if !ok {
		return identity.Session{}, api.ErrUnauthenticated(api.ReasonTokenExpired, "unknown token")
	}
	return sess, nil
}

type wp195RoleChecker struct {
	grants map[string][]identity.Role
}

func (r *wp195RoleChecker) HasRole(_ context.Context, memberID string, want identity.Role, _ string) (bool, error) {
	for _, held := range r.grants[memberID] {
		if held == want {
			return true, nil
		}
		if held == identity.RoleSuperAdmin && want == identity.RoleAdmin {
			return true, nil
		}
	}
	return false, nil
}

type wp195KeyLoader struct {
	keys map[string][]byte
}

func (l *wp195KeyLoader) ReauthPublicKey(_ context.Context, deviceID string) ([]byte, error) {
	if der, ok := l.keys[deviceID]; ok {
		return der, nil
	}
	return nil, nil
}

type wp195EmergencyHandlers struct {
	guildhallv1connect.UnimplementedAdminServiceHandler
	guildhallv1connect.UnimplementedBuildServiceHandler

	mu         sync.Mutex
	roles      api.RoleChecker
	guard      *api.EmergencyGuard
	queuePause bool
	killOn     bool
	killScope  string
	nodes      map[string]v1.NodeState
}

func (h *wp195EmergencyHandlers) auditEmergency(ctx context.Context, action, target string, extra map[string]any) {
	sess, _ := identity.SessionFromContext(ctx)
	var reauthAt time.Time
	if p, ok := api.ReauthProofFromContext(ctx); ok {
		reauthAt = p.At
	}
	confirm := api.EmergencyConfirm{
		DeviceID:   sess.DeviceID,
		Client:     sess.ClientKind,
		ReauthKind: api.ReauthKindForClient(sess.ClientKind),
		ReauthAt:   reauthAt,
	}
	_ = h.guard.RecordEmergencyAudit(ctx, action, target, sess, confirm, extra)
	api.MarkAuditRecorded(ctx)
}

func (h *wp195EmergencyHandlers) AckAlert(ctx context.Context, req *v1.AckAlertRequest) (*v1.AckAlertResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	sess, _ := identity.SessionFromContext(ctx)
	h.auditEmergency(ctx, "alert.acked", req.GetAlertId(), nil)
	return &v1.AckAlertResponse{
		Alert: &v1.Alert{
			Id:      req.GetAlertId(),
			State:   v1.AlertState_ALERT_STATE_ACKED,
			AckedBy: &v1.MemberRef{MemberId: sess.MemberID},
		},
	}, nil
}

func (h *wp195EmergencyHandlers) AssignAlert(ctx context.Context, req *v1.AssignAlertRequest) (*v1.AssignAlertResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	h.auditEmergency(ctx, "alert.assigned", req.GetAlertId(), map[string]any{"to_member_id": req.GetToMemberId()})
	return &v1.AssignAlertResponse{
		Alert: &v1.Alert{
			Id:         req.GetAlertId(),
			AssignedTo: &v1.MemberRef{MemberId: req.GetToMemberId()},
		},
	}, nil
}

func (h *wp195EmergencyHandlers) PauseQueue(ctx context.Context, req *v1.PauseQueueRequest) (*v1.PauseQueueResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	sess, _ := identity.SessionFromContext(ctx)
	h.mu.Lock()
	h.queuePause = true
	h.mu.Unlock()
	h.auditEmergency(ctx, "buildq.paused", "buildq", map[string]any{"reason": req.GetReason()})
	return &v1.PauseQueueResponse{
		Status: &v1.QueueStatus{Paused: true, PausedBy: sess.MemberID},
	}, nil
}

func (h *wp195EmergencyHandlers) ResumeQueue(ctx context.Context, _ *v1.ResumeQueueRequest) (*v1.ResumeQueueResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	h.mu.Lock()
	h.queuePause = false
	h.mu.Unlock()
	h.auditEmergency(ctx, "buildq.resumed", "buildq", nil)
	return &v1.ResumeQueueResponse{
		Status: &v1.QueueStatus{Paused: false},
	}, nil
}

func (h *wp195EmergencyHandlers) RunHeavyJobsNow(ctx context.Context, req *v1.RunHeavyJobsNowRequest) (*v1.RunHeavyJobsNowResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	sess, _ := identity.SessionFromContext(ctx)
	h.auditEmergency(ctx, "window.manual_started", "buildq.window", map[string]any{"reason": req.GetReason()})
	return &v1.RunHeavyJobsNowResponse{
		Window: &v1.WindowStatus{
			Enabled:  true,
			Active:   true,
			Manual:   true,
			ManualBy: sess.MemberID,
			State:    v1.WindowState_WINDOW_STATE_ACTIVE,
		},
	}, nil
}

func (h *wp195EmergencyHandlers) DrainBuildNode(ctx context.Context, req *v1.DrainBuildNodeRequest) (*v1.DrainBuildNodeResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	h.mu.Lock()
	newState := v1.NodeState_NODE_STATE_DRAINING
	action := "node.drained"
	if req.GetEnable() {
		newState = v1.NodeState_NODE_STATE_ONLINE
		action = "node.enabled"
	}
	h.nodes[req.GetNodeId()] = newState
	h.mu.Unlock()
	h.auditEmergency(ctx, action, req.GetNodeId(), map[string]any{"enable": req.GetEnable()})
	return &v1.DrainBuildNodeResponse{
		Node: &v1.BuildNode{
			Id:      req.GetNodeId(),
			State:   newState,
			Enabled: req.GetEnable(),
		},
	}, nil
}

func (h *wp195EmergencyHandlers) KillSwitch(ctx context.Context, req *v1.KillSwitchRequest) (*v1.KillSwitchResponse, error) {
	if err := api.CheckKillSwitchRole(ctx, h.roles, req.GetOn(), req.GetScope()); err != nil {
		return nil, err
	}
	scope := req.GetScope()
	if scope == "" {
		scope = "all"
	}
	h.mu.Lock()
	h.killOn = req.GetOn()
	h.killScope = scope
	h.mu.Unlock()
	h.auditEmergency(ctx, "hub.kill_switch", scope, map[string]any{"on": req.GetOn(), "scope": scope})
	return &v1.KillSwitchResponse{
		Status: &v1.KillSwitchStatus{On: req.GetOn(), Scope: scope},
	}, nil
}

func (h *wp195EmergencyHandlers) SaveArchiveRemote(_ context.Context, _ *v1.SaveArchiveRemoteRequest) (*v1.SaveArchiveRemoteResponse, error) {
	return &v1.SaveArchiveRemoteResponse{}, nil
}

func (h *wp195EmergencyHandlers) UpdatePolicy(_ context.Context, req *v1.UpdatePolicyRequest) (*v1.UpdatePolicyResponse, error) {
	return &v1.UpdatePolicyResponse{
		Policy: &v1.Policy{Key: req.GetKey(), ValueJson: req.GetValueJson(), Version: 1},
	}, nil
}

func (h *wp195EmergencyHandlers) ResolveAlert(_ context.Context, req *v1.ResolveAlertRequest) (*v1.ResolveAlertResponse, error) {
	return &v1.ResolveAlertResponse{Alert: &v1.Alert{Id: req.GetAlertId(), State: v1.AlertState_ALERT_STATE_RESOLVED}}, nil
}

func (h *wp195EmergencyHandlers) UpdateBuildNode(_ context.Context, req *v1.UpdateBuildNodeRequest) (*v1.UpdateBuildNodeResponse, error) {
	return &v1.UpdateBuildNodeResponse{Node: &v1.BuildNode{Id: req.GetId()}}, nil
}

// Compile-time check ensuring base64 import stays cleanly used if SQLite key encoding is tested too.
var _ = base64.StdEncoding
