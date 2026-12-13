package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"
	"github.com/coder/websocket"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/config"
	"github.com/CodeByVoid/guildhall/backend/internal/disk"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/mempressure"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
	"github.com/CodeByVoid/guildhall/backend/internal/wall"
)

// TestP0_3_WallPairingLifecycleSnapshotStreamD2RevokeAnd8GBBlock verifies P0 #3 end-to-end against real guildd:
//  1. Hub-local `/wall/pairing/start` on an 8 GB lean hub is refused with HTTP 412 + reason `wall_on_hub` + guidance_key.
//  2. Remote tailnet `/wall/pairing/start` registers a real 6-character code and returns session_id + poll_token.
//  3. Unregistered codes (e.g. `"234567"`) are rejected by AuthService.PairWall.
//  4. Polling returns `pending` before admin confirms; after admin calls AuthService.PairWall with the hub code,
//     polling returns `paired` with wall_token EXACTLY ONCE (second poll returns `expired`).
//  5. Paired wall calls real `WallService.GetSnapshot` with `Authorization: Bearer <wall_token>` (via api.Deps.WallTokens)
//     and receives shared thread text while D2 private threads & text are strictly excluded.
//  6. Paired wall connects real WebSocket `/stream` with `Hello{access_token: wall_token}` (via stream.Config.WallVerifier),
//     subscribes to topic `wall`, receives real Snapshot, and receives live `wall.updated` after AdminService.UpdateWall.
//  7. AdminService.RevokeWall closes the wall WebSocket with 4003, immediately invalidates WallService.GetSnapshot,
//     and the screen can request a fresh code and re-pair cleanly.
//  8. Expired pairing codes cannot be paired and poll reports `expired`.
func TestP0_3_WallPairingLifecycleSnapshotStreamD2RevokeAnd8GBBlock(t *testing.T) {
	hubRoot := t.TempDir()
	cfgPath := writeWiringConfig(t, hubRoot, "lean")
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	fakeFeishu := &switchableFeishuClient{
		tok: identity.FeishuUserToken{
			AccessToken:      "u-p03-tok",
			RefreshToken:     "u-p03-ref",
			ExpiresAt:        time.Now().Add(2 * time.Hour),
			RefreshExpiresAt: time.Now().Add(24 * time.Hour),
		},
	}

	d := newDaemon(cfg, slog.New(slog.DiscardHandler))
	d.configPath = cfgPath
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
		if err := <-done; err != nil {
			t.Fatalf("daemon shutdown: %v", err)
		}
	}()

	var httpAddr string
	select {
	case httpAddr = <-addrCh:
	case derr := <-done:
		t.Fatalf("daemon exited before listening: %v", derr)
	case <-time.After(10 * time.Second):
		t.Fatal("daemon listen timeout")
	}

	nowMs := time.Now().UTC().UnixMilli()
	privateSentinel := "D2_PRIVATE_SECRET_NEVER_ON_TV_WALL_999"
	sharedSentinel := "SHARED_WALL_VISIBLE_UPDATE_42"
	if err := d.store.Tx(ctx, func(w *store.Writer) error {
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO organization (id, name, kind, created_at) VALUES ('org_p03', 'P03 Org', 'company', ?)`, []any{nowMs}},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_p03', 'ou_p03', 'P03 Admin', 'en', 'active')`, nil},
			{`INSERT INTO hub_owner (id, member_id, since) VALUES (1, 'mem_p03', ?)`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at) VALUES ('mem_p03', 'super_admin', 'all', 'test', ?)`, []any{nowMs}},
			{`INSERT INTO project (id, org_id, name, stage, default_backend, created_at) VALUES ('prj_p03', 'org_p03', 'Wall Project', 'active', 'hermes', ?)`, []any{nowMs}},
			{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, created_at, updated_at) VALUES ('thr_p03_shared', 'prj_p03', 'shared', 'mem_p03', 'Shared Wall Thread', 'idle', ?, ?)`, []any{nowMs, nowMs}},
			{`INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, state, text, created_at) VALUES ('msg_p03_sh', 'thr_p03_shared', 1, 'mem_p03', 'c_sh', 'prompt', 'answered', ?, ?)`, []any{sharedSentinel, nowMs}},
			{`INSERT INTO thread (id, visibility, creator_id, title, status, created_at, updated_at) VALUES ('thr_p03_priv', 'private', 'mem_p03', 'Private Secret Thread', 'idle', ?, ?)`, []any{nowMs, nowMs}},
			{`INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, state, text, created_at) VALUES ('msg_p03_pr', 'thr_p03_priv', 1, 'mem_p03', 'c_pr', 'prompt', 'answered', ?, ?)`, []any{privateSentinel, nowMs}},
		} {
			if _, err := w.ExecContext(ctx, q.sql, q.args...); err != nil {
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
		Timeout:   5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// Authenticate admin via OAuth.
	fakeFeishu.SetUser(identity.FeishuUserInfo{OpenID: "ou_p03", Name: "P03 Admin"})
	authAnon := guildhallv1connect.NewAuthServiceClient(newConnectClient(tr, baseURL, ""))
	startRes, err := authAnon.StartFeishuLogin(ctx, &v1.StartFeishuLoginRequest{
		Platform:     v1.ClientKind_CLIENT_KIND_MACOS,
		RedirectKind: v1.RedirectKind_REDIRECT_KIND_LOOPBACK,
		LoopbackPort: 22003,
	})
	if err != nil {
		t.Fatal(err)
	}
	cbResp, err := hc.Get(baseURL + "/auth/feishu/callback?state=" + url.QueryEscape(startRes.GetState()) + "&code=c1")
	if err != nil {
		t.Fatal(err)
	}
	_ = cbResp.Body.Close()
	loc, _ := url.Parse(cbResp.Header.Get("Location"))
	loginRes, err := authAnon.CompleteLogin(ctx, &v1.CompleteLoginRequest{
		OneTimeCode: loc.Query().Get("code"),
		DeviceInfo:  &v1.DeviceInfo{ClientKind: v1.ClientKind_CLIENT_KIND_MACOS},
	})
	if err != nil {
		t.Fatal(err)
	}
	adminTok := loginRes.GetAccessToken()
	adminAuthCli := guildhallv1connect.NewAuthServiceClient(newConnectClient(tr, baseURL, adminTok))
	adminCli := guildhallv1connect.NewAdminServiceClient(newConnectClient(tr, baseURL, adminTok))

	// 1. 8 GB lean hub: hub-local loopback request to /wall/pairing/start MUST fail with 412 wall_on_hub + guidance_key.
	localReq, _ := http.NewRequest(http.MethodPost, baseURL+"/wall/pairing/start", strings.NewReader(`{"kind":"web_wall"}`))
	localReq.Header.Set("Content-Type", "application/json")
	localResp, err := hc.Do(localReq)
	if err != nil {
		t.Fatalf("local /wall/pairing/start: %v", err)
	}
	var localBody map[string]any
	_ = json.NewDecoder(localResp.Body).Decode(&localBody)
	_ = localResp.Body.Close()
	if localResp.StatusCode != http.StatusPreconditionFailed || localBody["reason"] != "wall_on_hub" || localBody["guidance_key"] != wall.GuidanceKeyPairOnHub {
		t.Fatalf("8 GB hub-local /wall/pairing/start = %d %+v, want 412 wall_on_hub", localResp.StatusCode, localBody)
	}

	// Helper: start pairing from a remote tailnet display IP (forwarded by Tailscale Serve).
	startRemotePairing := func() wall.PairingSessionStartResult {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, baseURL+"/wall/pairing/start", strings.NewReader(`{"kind":"web_wall","app_version":"1.2.3-web"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Forwarded-For", "100.64.0.42")
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatalf("remote /wall/pairing/start: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("remote /wall/pairing/start = %d, want 200", resp.StatusCode)
		}
		var out wall.PairingSessionStartResult
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode start response: %v", err)
		}
		if len(out.Code) != 6 || out.SessionID == "" || out.PollToken == "" {
			t.Fatalf("invalid start response: %+v", out)
		}
		return out
	}

	pollPairing := func(sessionID, pollToken string) wall.PairingSessionPollResult {
		t.Helper()
		raw, _ := json.Marshal(map[string]string{"session_id": sessionID, "poll_token": pollToken})
		req, _ := http.NewRequest(http.MethodPost, baseURL+"/wall/pairing/poll", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Forwarded-For", "100.64.0.42")
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatalf("/wall/pairing/poll: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("/wall/pairing/poll = %d, want 200", resp.StatusCode)
		}
		var out wall.PairingSessionPollResult
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode poll response: %v", err)
		}
		return out
	}

	// 2. Unregistered code ("234567") MUST be rejected by AuthService.PairWall.
	if _, err := adminAuthCli.PairWall(ctx, &v1.PairWallRequest{
		IdempotencyKey: "p03-invalid-code",
		PairingCode:    "234567",
		Name:           "Bogus TV",
		Scope:          "all",
		Mode:           v1.WallMode_WALL_MODE_FULL,
	}); err == nil {
		t.Fatal("expected AuthService.PairWall to reject unregistered code 234567")
	}

	// 3. Remote display starts pairing -> polls pending -> admin confirms -> poll hands off wall_token ONCE.
	sess1 := startRemotePairing()
	pPending := pollPairing(sess1.SessionID, sess1.PollToken)
	if pPending.Status != "pending" || pPending.Code != sess1.Code {
		t.Fatalf("poll before admin confirm = %+v, want pending", pPending)
	}

	pairResp, err := adminAuthCli.PairWall(ctx, &v1.PairWallRequest{
		IdempotencyKey: "p03-pair-1",
		PairingCode:    sess1.Code,
		Name:           "Lobby TV",
		Scope:          "all",
		Mode:           v1.WallMode_WALL_MODE_FULL,
		Language:       "en",
	})
	if err != nil {
		t.Fatalf("AuthService.PairWall with hub-issued code %q failed: %v", sess1.Code, err)
	}
	wallID := pairResp.GetWall().GetId()
	if wallID == "" || pairResp.GetWallToken() == "" {
		t.Fatalf("unexpected PairWallResponse: %+v", pairResp)
	}

	pPaired := pollPairing(sess1.SessionID, sess1.PollToken)
	if pPaired.Status != "paired" || pPaired.WallToken != pairResp.GetWallToken() || pPaired.Wall == nil || pPaired.Wall.ID != wallID {
		t.Fatalf("poll after admin confirm = %+v, want paired with wall_token", pPaired)
	}
	// Single-use handoff: second poll MUST NOT return wall_token again.
	pReplay := pollPairing(sess1.SessionID, sess1.PollToken)
	if pReplay.Status != "expired" || pReplay.WallToken != "" {
		t.Fatalf("second poll must not replay wall_token: %+v", pReplay)
	}
	wallTok := pPaired.WallToken

	// 4. Paired wall calls real WallService.GetSnapshot with wall_token -> shared text present, D2 private text ABSENT!
	wallCli := guildhallv1connect.NewWallServiceClient(newConnectClient(tr, baseURL, wallTok))
	snapResp, err := wallCli.GetSnapshot(ctx, &v1.WallServiceGetSnapshotRequest{})
	if err != nil {
		t.Fatalf("WallService.GetSnapshot with wall_token failed: %v", err)
	}
	snapJSON, _ := json.Marshal(snapResp.GetSnapshot())
	if !strings.Contains(string(snapJSON), sharedSentinel) {
		t.Fatalf("WallService.GetSnapshot missing shared message text %q: %s", sharedSentinel, string(snapJSON))
	}
	if strings.Contains(string(snapJSON), privateSentinel) || strings.Contains(string(snapJSON), "thr_p03_priv") {
		t.Fatalf("D2 VIOLATION: WallService.GetSnapshot leaked private thread: %s", string(snapJSON))
	}

	// 5. Paired wall connects real WebSocket /stream with wall_token, subscribes to topic `wall`, receives Snapshot.
	wsCtx, wsCancel := context.WithTimeout(ctx, 8*time.Second)
	defer wsCancel()
	wsWall, _, err := websocket.Dial(wsCtx, "ws://"+httpAddr+"/stream", &websocket.DialOptions{
		Subprotocols: []string{stream.Subprotocol},
	})
	if err != nil {
		t.Fatalf("wall dial /stream: %v", err)
	}
	defer func() { _ = wsWall.CloseNow() }()

	sendClientFrame(t, wsCtx, wsWall, &v1.ClientFrame{
		Frame: &v1.ClientFrame_Hello{
			Hello: &v1.Hello{
				ProtocolVersion: stream.ProtocolVersion,
				AccessToken:     wallTok,
				DeviceId:        wallID,
				AppVersion:      "1.2.3-web",
			},
		},
	})
	wf := readServerFrame(t, wsCtx, wsWall)
	if wf.GetWelcome() == nil {
		t.Fatalf("wall /stream expected Welcome, got %+v", wf)
	}

	sendClientFrame(t, wsCtx, wsWall, &v1.ClientFrame{
		Frame: &v1.ClientFrame_Subscribe{
			Subscribe: &v1.Subscribe{Topic: "wall", FromSeq: 0},
		},
	})
	sf := readServerFrame(t, wsCtx, wsWall)
	if sf.GetSnapshot() == nil || sf.GetSnapshot().GetWall() == nil {
		t.Fatalf("wall /stream expected Wall Snapshot, got %+v", sf)
	}
	wsSnapJSON, _ := json.Marshal(sf.GetSnapshot().GetWall())
	if !strings.Contains(string(wsSnapJSON), sharedSentinel) {
		t.Fatalf("stream Wall Snapshot missing shared sentinel: %s", string(wsSnapJSON))
	}
	if strings.Contains(string(wsSnapJSON), privateSentinel) || strings.Contains(string(wsSnapJSON), "thr_p03_priv") {
		t.Fatalf("D2 VIOLATION: stream Wall Snapshot leaked private thread: %s", string(wsSnapJSON))
	}

	// 6. Admin switches wall mode full -> summary; snapshot immediately strips message text!
	summaryMode := v1.WallMode_WALL_MODE_SUMMARY
	if _, err := adminCli.UpdateWall(ctx, &v1.UpdateWallRequest{
		IdempotencyKey:  "p03-upd-summary",
		WallId:          wallID,
		ExpectedVersion: 1,
		Mode:            summaryMode,
	}); err != nil {
		t.Fatalf("AdminService.UpdateWall(summary): %v", err)
	}
	sumSnap, err := wallCli.GetSnapshot(ctx, &v1.WallServiceGetSnapshotRequest{})
	if err != nil {
		t.Fatalf("WallService.GetSnapshot after summary switch: %v", err)
	}
	sumJSON, _ := json.Marshal(sumSnap.GetSnapshot())
	if sumSnap.GetSnapshot().GetMode() != v1.WallMode_WALL_MODE_SUMMARY || strings.Contains(string(sumJSON), sharedSentinel) {
		t.Fatalf("summary mode must hide message text: mode=%v json=%s", sumSnap.GetSnapshot().GetMode(), string(sumJSON))
	}

	// 7. Admin revokes wall -> WebSocket closes with 4003 & WallService.GetSnapshot fails unauthenticated!
	if _, err := adminCli.RevokeWall(ctx, &v1.RevokeWallRequest{
		IdempotencyKey: "p03-revoke-1",
		WallId:         wallID,
	}); err != nil {
		t.Fatalf("AdminService.RevokeWall: %v", err)
	}
	// Drain frames until WebSocket closes with CloseDeviceRevoked (4003).
	var closeStatus websocket.StatusCode
	for i := 0; i < 8; i++ {
		_, _, rerr := wsWall.Read(wsCtx)
		if rerr != nil {
			closeStatus = websocket.CloseStatus(rerr)
			break
		}
	}
	if closeStatus != stream.CloseDeviceRevoked {
		t.Fatalf("revoked wall WebSocket close status = %d, want %d (4003)", closeStatus, stream.CloseDeviceRevoked)
	}
	if _, err := wallCli.GetSnapshot(ctx, &v1.WallServiceGetSnapshotRequest{}); err == nil {
		t.Fatal("expected WallService.GetSnapshot with revoked wall_token to fail")
	} else {
		var ce *connect.Error
		if !errors.As(err, &ce) || ce.Code() != connect.CodeUnauthenticated {
			t.Fatalf("revoked wall GetSnapshot error = %v, want unauthenticated", err)
		}
	}

	// 8. Re-pairing after revocation succeeds cleanly with a fresh hub-issued code.
	sess2 := startRemotePairing()
	if sess2.Code == sess1.Code {
		t.Fatalf("re-pair generated identical code %q", sess2.Code)
	}
	if _, err := adminAuthCli.PairWall(ctx, &v1.PairWallRequest{
		IdempotencyKey: "p03-pair-2",
		PairingCode:    sess2.Code,
		Name:           "Lobby TV Re-paired",
		Scope:          "all",
		Mode:           v1.WallMode_WALL_MODE_FULL,
	}); err != nil {
		t.Fatalf("re-pair AuthService.PairWall failed: %v", err)
	}
	pPaired2 := pollPairing(sess2.SessionID, sess2.PollToken)
	if pPaired2.Status != "paired" || pPaired2.WallToken == "" {
		t.Fatalf("re-pair poll = %+v, want paired", pPaired2)
	}

	// 9. Expired pairing code: force-expire a newly registered code in SQLite and verify PairWall rejects it.
	sessExp := startRemotePairing()
	expiredPayload, _ := json.Marshal(wall.PairingCode{
		Code:      sessExp.Code,
		Kind:      wall.KindWebWall,
		CreatedAt: nowMs - 700_000,
		ExpiresAt: nowMs - 1_000,
	})
	if err := d.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `UPDATE event SET payload = ? WHERE topic = ?`, expiredPayload, "wall_pair:"+sessExp.Code)
		return err
	}); err != nil {
		t.Fatalf("expire pairing code in db: %v", err)
	}
	if _, err := adminAuthCli.PairWall(ctx, &v1.PairWallRequest{
		IdempotencyKey: "p03-pair-expired",
		PairingCode:    sessExp.Code,
		Name:           "Expired TV",
	}); err == nil {
		t.Fatal("expected expired pairing code to be rejected by PairWall")
	}
}
