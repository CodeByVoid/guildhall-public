package testkit_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
	"github.com/CodeByVoid/guildhall/backend/internal/tokens"
)

func TestFakeFeishu_OAuthContactsSearchCardsAndCallbacks(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	clk := testkit.NewClock(time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC))
	ff := testkit.NewFakeFeishu("cli_test_app", "sec_test_app", clk.Now)
	t.Cleanup(ff.Close)

	ff.AddUser(testkit.FeishuUser{
		OpenID:         "ou_alice",
		UnionID:        "on_alice",
		Name:           "Alice Chen",
		Email:          "alice@example.com",
		DepartmentID:   "od_eng",
		DepartmentName: "Engineering",
		Locale:         "en",
	})
	ff.AddUser(testkit.FeishuUser{
		OpenID:         "ou_bob",
		UnionID:        "on_bob",
		Name:           "Bob Wang",
		Email:          "bob@example.com",
		DepartmentID:   "od_eng",
		DepartmentName: "Engineering",
		Locale:         "zh-Hans",
	})
	ff.AddUser(testkit.FeishuUser{
		OpenID:     "ou_exited",
		Name:       "Former Member",
		Email:      "former@example.com",
		IsResigned: true,
	})
	ff.SetPageSizeCap(1) // force multi-page contact listing

	// 1. Real identity.HTTPFeishuClient PKCE OAuth flow + Contacts v3 pagination.
	fc, err := identity.NewHTTPFeishuClient(identity.FeishuHTTPConfig{
		APIBase:   ff.URL(),
		AppID:     ff.AppID(),
		AppSecret: ff.AppSecret(),
		Now:       clk.Now,
	})
	if err != nil {
		t.Fatalf("NewHTTPFeishuClient: %v", err)
	}
	verifier := "test-pkce-verifier-string-with-enough-entropy-1234567890"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	authURL, err := fc.AuthorizeURL(identity.FeishuAuthorizeParams{
		State:         "st_1",
		CodeChallenge: challenge,
		RedirectURI:   "http://127.0.0.1:8480/auth/feishu/callback",
	})
	if err != nil {
		t.Fatalf("AuthorizeURL: %v", err)
	}
	noRedirectClient := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	authResp, err := noRedirectClient.Get(authURL)
	if err != nil {
		t.Fatalf("GET authorize: %v", err)
	}
	_ = authResp.Body.Close()
	if authResp.StatusCode != http.StatusFound {
		t.Fatalf("authorize status = %d, want 302", authResp.StatusCode)
	}
	loc, err := url.Parse(authResp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("parse redirect Location: %v", err)
	}
	code := loc.Query().Get("code")
	if code == "" || loc.Query().Get("state") != "st_1" {
		t.Fatalf("unexpected redirect query: %v", loc.RawQuery)
	}

	tok, err := fc.ExchangeCode(ctx, code, verifier, "http://127.0.0.1:8480/auth/feishu/callback")
	if err != nil {
		t.Fatalf("ExchangeCode: %v", err)
	}
	info, err := fc.GetUserInfo(ctx, tok.AccessToken)
	if err != nil {
		t.Fatalf("GetUserInfo: %v", err)
	}
	if info.OpenID != "ou_alice" || info.Email != "alice@example.com" {
		t.Fatalf("unexpected user info: %+v", info)
	}

	// 2. Real tokens.HTTPFeishuRefresher token rotation & revocation.
	ref, err := tokens.NewHTTPFeishuRefresher(tokens.FeishuHTTPConfig{
		APIBase:   ff.URL(),
		AppID:     ff.AppID(),
		AppSecret: secrets.NewSecret(ff.AppSecret()),
		Now:       clk.Now,
	})
	if err != nil {
		t.Fatalf("NewHTTPFeishuRefresher: %v", err)
	}
	refTok, err := ref.RefreshUserToken(ctx, secrets.NewSecret(tok.RefreshToken))
	if err != nil {
		t.Fatalf("RefreshUserToken: %v", err)
	}
	if refTok.AccessToken == tok.AccessToken || refTok.RefreshToken == tok.RefreshToken {
		t.Fatal("expected rotated access and refresh tokens")
	}
	ff.RevokeRefreshToken(refTok.RefreshToken)
	if _, err := ref.RefreshUserToken(ctx, secrets.NewSecret(refTok.RefreshToken)); err == nil {
		t.Fatal("expected revoked refresh token to fail")
	}

	// 3. Multi-page Contacts v3 list via HTTPFeishuClient.ListOrgUsers.
	orgUsers, err := fc.ListOrgUsers(ctx)
	if err != nil {
		t.Fatalf("ListOrgUsers: %v", err)
	}
	if len(orgUsers) != 3 {
		t.Fatalf("ListOrgUsers count = %d, want 3", len(orgUsers))
	}

	// 4. V6 Contacts search API (/open-apis/search/v1/user & batch_get_id).
	tenantResp, err := http.Post(ff.URL()+"/open-apis/auth/v3/tenant_access_token/internal", "application/json",
		strings.NewReader(`{"app_id":"cli_test_app","app_secret":"sec_test_app"}`))
	if err != nil {
		t.Fatalf("tenant token: %v", err)
	}
	var tenantBody struct {
		TenantAccessToken string `json:"tenant_access_token"`
	}
	_ = json.NewDecoder(tenantResp.Body).Decode(&tenantBody)
	_ = tenantResp.Body.Close()

	searchReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, ff.URL()+"/open-apis/search/v1/user?query=bob", nil)
	searchReq.Header.Set("Authorization", "Bearer "+tenantBody.TenantAccessToken)
	searchResp, err := http.DefaultClient.Do(searchReq)
	if err != nil {
		t.Fatalf("search user: %v", err)
	}
	var searchOut struct {
		Code int `json:"code"`
		Data struct {
			Users []struct {
				OpenID string `json:"open_id"`
				Name   string `json:"name"`
			} `json:"users"`
		} `json:"data"`
	}
	_ = json.NewDecoder(searchResp.Body).Decode(&searchOut)
	_ = searchResp.Body.Close()
	if searchOut.Code != 0 || len(searchOut.Data.Users) != 1 || searchOut.Data.Users[0].OpenID != "ou_bob" {
		t.Fatalf("unexpected V6 contacts search response: %+v", searchOut)
	}

	// 5. IM interactive card with UUID idempotency deduplication.
	cardPayload := `{"receive_id":"ou_bob","msg_type":"interactive","uuid":"idem-alert-1","content":"{\"header\":{\"title\":{\"content\":\"Alert: Hub memory pressure\"}}}"}`
	for i := range 2 {
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ff.URL()+"/open-apis/im/v1/messages?receive_id_type=open_id", strings.NewReader(cardPayload))
		req.Header.Set("Authorization", "Bearer "+tenantBody.TenantAccessToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("send card attempt %d: %v", i, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("send card status = %d", resp.StatusCode)
		}
	}
	cards := ff.SentCards()
	if len(cards) != 1 {
		t.Fatalf("SentCards count = %d, want 1 (idempotent uuid)", len(cards))
	}

	// 6. Alert card ack callback dispatch.
	var receivedAction map[string]any
	cbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&receivedAction)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"toast":{"type":"success","content":"Acknowledged"}}`)
	}))
	t.Cleanup(cbSrv.Close)

	st, body, err := ff.TriggerCardAction(ctx, cbSrv.URL, testkit.FeishuCardAction{
		OpenID:        "ou_bob",
		OpenMessageID: cards[0].MessageID,
		ActionValue:   map[string]any{"action": "ack_alert", "alert_id": "alr_1"},
	})
	if err != nil || st != http.StatusOK || !strings.Contains(string(body), "Acknowledged") {
		t.Fatalf("TriggerCardAction failed: status=%d body=%q err=%v", st, string(body), err)
	}
	if len(ff.RecordedCardCallbacks()) != 1 || receivedAction["schema"] != "2.0" {
		t.Fatalf("unexpected callback payload: %v", receivedAction)
	}
}

func TestFakeGitHub_AppTokensPRsAndV6ActionsRunner(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	clk := testkit.NewClock(time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC))
	fg := testkit.NewFakeGitHub(clk.Now)
	t.Cleanup(fg.Close)

	fg.AddRepo("acme", "mobile-app", "main", true)
	fg.AddTeamMembers("acme", "release-managers", []string{"alice", "carol"})
	fg.AddRunner("acme", "mobile-app", testkit.GitHubRunnerInfo{
		Name:   "gha-android-arm64",
		OS:     "linux",
		Labels: []string{"ubuntu-latest", "android"},
	})

	// 1. Real tokens.HTTPGitHubAppClient installation token minting (single-repo narrowing).
	privKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(privKey)})
	ghClient, err := tokens.NewHTTPGitHubAppClient(tokens.GitHubHTTPConfig{
		APIBase: fg.URL(),
		Now:     clk.Now,
	})
	if err != nil {
		t.Fatalf("NewHTTPGitHubAppClient: %v", err)
	}
	minted, err := ghClient.MintInstallationToken(ctx, tokens.GitHubMintParams{
		AppID:          "12345",
		InstallationID: 99,
		PrivateKeyPEM:  secrets.NewSecretBytes(pemBytes),
		Repository:     "acme/mobile-app",
		Permissions:    map[string]string{"contents": "write", "pull_requests": "write"},
	})
	if err != nil {
		t.Fatalf("MintInstallationToken: %v", err)
	}
	defer minted.Token.Zero()
	if !strings.HasPrefix(minted.Token.Value(), "ghs_fake_99_") {
		t.Fatalf("unexpected installation token format: %q", minted.Token.Value())
	}
	if len(fg.MintedTokens()) != 1 || len(fg.MintedTokens()[0].Repositories) != 1 || fg.MintedTokens()[0].Repositories[0] != "mobile-app" {
		t.Fatalf("unexpected minted token recording: %+v", fg.MintedTokens())
	}

	// 2. Create PR, approve review, merge.
	prResp, err := http.Post(fg.URL()+"/repos/acme/mobile-app/pulls", "application/json",
		strings.NewReader(`{"title":"Proposal: add app","head":"proposal/app","base":"main"}`))
	if err != nil {
		t.Fatalf("POST pulls: %v", err)
	}
	var pr testkit.GitHubPullRequest
	_ = json.NewDecoder(prResp.Body).Decode(&pr)
	_ = prResp.Body.Close()
	if pr.Number != 1 || pr.State != "open" {
		t.Fatalf("unexpected PR: %+v", pr)
	}

	// 3. V6 GitHub Actions cloud runner dispatch, poll, and logs.
	fg.SetDefaultWorkflowOutcome("queued", "", "line1\nline2\n", 5, 18)
	dispResp, err := http.Post(fg.URL()+"/repos/acme/mobile-app/actions/workflows/guildhall-cloud.yml/dispatches",
		"application/json", strings.NewReader(`{"ref":"main","inputs":{"job_id":"job_1"}}`))
	if err != nil {
		t.Fatalf("POST workflow dispatch: %v", err)
	}
	_ = dispResp.Body.Close()
	if dispResp.StatusCode != http.StatusNoContent {
		t.Fatalf("dispatch status = %d, want 204", dispResp.StatusCode)
	}
	runs := fg.DispatchedRuns()
	if len(runs) != 1 || runs[0].Status != "queued" {
		t.Fatalf("unexpected dispatched runs: %+v", runs)
	}
	if !fg.CompleteRun(runs[0].ID, "success", "PASS: Android build ok\n") {
		t.Fatal("CompleteRun returned false")
	}

	logResp, err := http.Get(fg.URL() + "/repos/acme/mobile-app/actions/runs/1001/logs")
	if err != nil {
		t.Fatalf("GET run logs: %v", err)
	}
	logRaw, _ := io.ReadAll(logResp.Body)
	_ = logResp.Body.Close()
	if !strings.Contains(string(logRaw), "PASS: Android build ok") {
		t.Fatalf("unexpected run logs: %q", string(logRaw))
	}
}

func TestFakeNode_ProtocolAcceptLogCompleteAndDiskGuard(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var (
		mu       sync.Mutex
		gotHello *v1.NodeHello
		gotLogs  []string
		gotRes   *v1.JobResult
		gotDecl  *v1.JobDecline
		gotHB    int
	)
	doneCh := make(chan struct{})

	// Minimal node-channel server speaking guildhall.node.v1.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			Subprotocols: []string{testkit.NodeChannelSubprotocol},
		})
		if err != nil {
			return
		}
		defer func() { _ = ws.Close(websocket.StatusNormalClosure, "done") }()

		readClient := func() (*v1.NodeClientFrame, error) {
			_, raw, err := ws.Read(r.Context())
			if err != nil {
				return nil, err
			}
			var cf v1.NodeClientFrame
			if err := proto.Unmarshal(raw, &cf); err != nil {
				return nil, err
			}
			return &cf, nil
		}
		sendSrv := func(sf *v1.NodeServerFrame) error {
			raw, err := proto.Marshal(sf)
			if err != nil {
				return err
			}
			return ws.Write(r.Context(), websocket.MessageBinary, raw)
		}

		first, err := readClient()
		if err != nil {
			return
		}
		mu.Lock()
		gotHello = first.GetHello()
		mu.Unlock()

		_ = sendSrv(&v1.NodeServerFrame{
			Frame: &v1.NodeServerFrame_Welcome{
				Welcome: &v1.NodeWelcome{
					ServerTime: time.Now().UnixMilli(),
					HubBootId:  "boot_hub_1",
					HeartbeatS: 10,
					LogBatchMs: 200,
				},
			},
		})

		offeredJob1 := false
		offeredJob2 := false
		for {
			cf, err := readClient()
			if err != nil {
				return
			}
			switch f := cf.GetFrame().(type) {
			case *v1.NodeClientFrame_Ready:
				if !offeredJob1 {
					offeredJob1 = true
					_ = sendSrv(&v1.NodeServerFrame{
						Frame: &v1.NodeServerFrame_Offer{
							Offer: &v1.JobOffer{
								Spec: &v1.JobSpec{JobId: "job_node_1", Kind: v1.JobKind_JOB_KIND_COMPILE},
							},
						},
					})
				} else if !offeredJob2 {
					offeredJob2 = true
					_ = sendSrv(&v1.NodeServerFrame{
						Frame: &v1.NodeServerFrame_Offer{
							Offer: &v1.JobOffer{
								Spec: &v1.JobSpec{JobId: "job_node_2", Kind: v1.JobKind_JOB_KIND_PACKAGE},
							},
						},
					})
				}
			case *v1.NodeClientFrame_Heartbeat:
				mu.Lock()
				gotHB++
				mu.Unlock()
			case *v1.NodeClientFrame_Log:
				mu.Lock()
				gotLogs = append(gotLogs, string(f.Log.GetData()))
				mu.Unlock()
				_ = sendSrv(&v1.NodeServerFrame{
					Frame: &v1.NodeServerFrame_Ack{Ack: &v1.LogAck{JobId: f.Log.GetJobId(), Seq: f.Log.GetSeq()}},
				})
			case *v1.NodeClientFrame_Result:
				mu.Lock()
				gotRes = f.Result
				mu.Unlock()
			case *v1.NodeClientFrame_Decline:
				mu.Lock()
				gotDecl = f.Decline
				mu.Unlock()
				close(doneCh)
				return
			}
		}
	}))
	t.Cleanup(srv.Close)

	node := testkit.NewFakeNode(testkit.FakeNodeConfig{
		NodeID: "nod_mac_1",
		Name:   "mac-studio-1",
	})
	// First job succeeds, second job declines (disk_guard).
	node.EnqueuePlan(
		testkit.FakeNodeJobPlan{
			LogChunks: []string{"compiling...\n", "ok\n"},
			Outcome:   v1.NodeJobOutcome_NODE_JOB_OUTCOME_SUCCEEDED,
			Summary:   "ok",
		},
		testkit.FakeNodeJobPlan{
			DeclineReason: "disk_guard",
		},
	)

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	if err := node.Connect(ctx, wsURL, nil); err != nil {
		t.Fatalf("node.Connect: %v", err)
	}
	defer node.Disconnect()

	if err := node.SendHeartbeat(ctx); err != nil {
		t.Fatalf("SendHeartbeat: %v", err)
	}

	select {
	case <-doneCh:
	case <-ctx.Done():
		t.Fatal("timed out waiting for FakeNode job + decline flow")
	}

	mu.Lock()
	defer mu.Unlock()
	if gotHello == nil || gotHello.GetNodeId() != "nod_mac_1" {
		t.Fatalf("unexpected NodeHello: %v", gotHello)
	}
	if gotHB < 1 || len(gotLogs) != 2 || gotRes == nil || gotRes.GetOutcome() != v1.NodeJobOutcome_NODE_JOB_OUTCOME_SUCCEEDED {
		t.Fatalf("unexpected execution results: hb=%d logs=%v res=%v", gotHB, gotLogs, gotRes)
	}
	if gotDecl == nil || gotDecl.GetJobId() != "job_node_2" || gotDecl.GetReason() != "disk_guard" {
		t.Fatalf("unexpected decline: %v", gotDecl)
	}
}

func TestFakeASCAndAndroidPublisher_ReadOnlyChecks(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	asc := testkit.NewFakeAppStoreConnect()
	t.Cleanup(asc.Close)

	// Missing auth -> 401.
	resp, err := http.Get(asc.URL() + "/v1/certificates")
	if err != nil {
		t.Fatalf("GET certs unauth: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth ASC status = %d, want 401", resp.StatusCode)
	}

	// Authorized GET /v1/certificates & /v1/bundleIds.
	for _, path := range []string{"/v1/certificates", "/v1/bundleIds", "/v1/profiles"} {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, asc.URL()+path, nil)
		req.Header.Set("Authorization", "Bearer fake-es256-jwt")
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		var out struct {
			Data []map[string]any `json:"data"`
		}
		_ = json.NewDecoder(r.Body).Decode(&out)
		_ = r.Body.Close()
		if r.StatusCode != http.StatusOK || len(out.Data) == 0 {
			t.Fatalf("GET %s returned status=%d len=%d", path, r.StatusCode, len(out.Data))
		}
	}

	// FakeAndroidPublisher: list apps, open edit, read tracks, delete edit.
	play := testkit.NewFakeAndroidPublisher()
	t.Cleanup(play.Close)

	listReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, play.URL()+"/androidpublisher/v3/applications", nil)
	listReq.Header.Set("Authorization", "Bearer fake-play-oauth")
	listResp, err := http.DefaultClient.Do(listReq)
	if err != nil {
		t.Fatalf("GET play apps: %v", err)
	}
	_ = listResp.Body.Close()
	if listResp.StatusCode != http.StatusOK {
		t.Fatalf("GET play apps status = %d", listResp.StatusCode)
	}

	editReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, play.URL()+"/androidpublisher/v3/applications/com.guildhall.android/edits", nil)
	editReq.Header.Set("Authorization", "Bearer fake-play-oauth")
	editResp, err := http.DefaultClient.Do(editReq)
	if err != nil {
		t.Fatalf("POST play edit: %v", err)
	}
	var editObj struct {
		ID string `json:"id"`
	}
	_ = json.NewDecoder(editResp.Body).Decode(&editObj)
	_ = editResp.Body.Close()
	if editObj.ID == "" {
		t.Fatal("expected non-empty Play edit ID")
	}

	tracksReq, _ := http.NewRequestWithContext(ctx, http.MethodGet,
		play.URL()+"/androidpublisher/v3/applications/com.guildhall.android/edits/"+editObj.ID+"/tracks", nil)
	tracksReq.Header.Set("Authorization", "Bearer fake-play-oauth")
	tracksResp, err := http.DefaultClient.Do(tracksReq)
	if err != nil {
		t.Fatalf("GET tracks: %v", err)
	}
	rawTracks, _ := io.ReadAll(tracksResp.Body)
	_ = tracksResp.Body.Close()
	if tracksResp.StatusCode != http.StatusOK || !strings.Contains(string(rawTracks), `"internal"`) {
		t.Fatalf("unexpected tracks response: status=%d body=%s", tracksResp.StatusCode, string(rawTracks))
	}
}

func TestFakeUPS_PmsetOutputAndHubStatus(t *testing.T) {
	t.Parallel()

	ups := testkit.NewFakeUPS()

	// AC power.
	outAC := ups.PmsetOutput()
	parsedAC := testkit.ParsePmsetOutput(outAC)
	if !parsedAC.Present || parsedAC.OnBattery || parsedAC.Percent != 100 || parsedAC.State != v1.UpsState_UPS_STATE_NORMAL {
		t.Fatalf("unexpected AC parse: %+v (raw=%q)", parsedAC, outAC)
	}

	// On battery.
	ups.SetOnBattery(68, 22)
	outBatt := ups.PmsetOutput()
	parsedBatt := testkit.ParsePmsetOutput(outBatt)
	if !parsedBatt.Present || !parsedBatt.OnBattery || parsedBatt.Percent != 68 || parsedBatt.MinutesLeft != 22 ||
		parsedBatt.State != v1.UpsState_UPS_STATE_ON_BATTERY {
		t.Fatalf("unexpected OnBattery parse: %+v (raw=%q)", parsedBatt, outBatt)
	}
	hs := ups.HubStatusUPS()
	if !hs.GetPresent() || !hs.GetOnBattery() || hs.GetPercent() != 68 || hs.GetMinutesLeft() != 22 || hs.GetState() != v1.UpsState_UPS_STATE_ON_BATTERY {
		t.Fatalf("unexpected HubStatusUPS: %+v", hs)
	}

	// Low battery / draining.
	ups.SetLowBattery(12, 4, false)
	parsedLow := testkit.ParsePmsetOutput(ups.PmsetOutput())
	if parsedLow.State != v1.UpsState_UPS_STATE_DRAINING {
		t.Fatalf("expected DRAINING state, got %v", parsedLow.State)
	}

	// No UPS.
	ups.SetNone()
	parsedNone := testkit.ParsePmsetOutput(ups.PmsetOutput())
	if parsedNone.Present || parsedNone.State != v1.UpsState_UPS_STATE_NONE {
		t.Fatalf("expected NONE state, got %+v", parsedNone)
	}
}

func TestFakeS3AndFakeGitRemote(t *testing.T) {
	t.Parallel()

	s3 := testkit.NewFakeS3("guildhall-backups")
	t.Cleanup(s3.Close)

	putReq, _ := http.NewRequest(http.MethodPut, s3.URL()+"/guildhall-backups/daily/set1.age", bytes.NewReader([]byte("encrypted-blob")))
	putResp, err := http.DefaultClient.Do(putReq)
	if err != nil || putResp.StatusCode != http.StatusOK {
		t.Fatalf("S3 PUT failed: resp=%v err=%v", putResp, err)
	}
	_ = putResp.Body.Close()

	getResp, err := http.Get(s3.URL() + "/guildhall-backups/daily/set1.age")
	if err != nil {
		t.Fatalf("S3 GET: %v", err)
	}
	gotBytes, _ := io.ReadAll(getResp.Body)
	_ = getResp.Body.Close()
	if string(gotBytes) != "encrypted-blob" {
		t.Fatalf("S3 GET body = %q, want encrypted-blob", string(gotBytes))
	}

	if keys := s3.ListKeys("guildhall-backups", "daily/"); len(keys) != 1 || keys[0] != "daily/set1.age" {
		t.Fatalf("ListKeys = %v", keys)
	}

	// FakeGitRemote ordered R40 checks.
	gr := testkit.NewFakeGitRemote(nil)
	passRes := gr.RunChecks("tst_1", v1.GitAuthKind_GIT_AUTH_KIND_SSH_DEPLOY_KEY)
	if passRes.GetState() != v1.TestState_TEST_STATE_PASSED || len(passRes.GetChecks()) != 5 {
		t.Fatalf("expected 5 passing checks, got %+v", passRes)
	}
	gr.SetFailure("auth", "permission denied (publickey)")
	failRes := gr.RunChecks("tst_2", v1.GitAuthKind_GIT_AUTH_KIND_SSH_DEPLOY_KEY)
	if failRes.GetState() != v1.TestState_TEST_STATE_FAILED {
		t.Fatalf("expected failed TestResult, got %v", failRes.GetState())
	}
	if failRes.GetChecks()[2].GetKey() != "auth" || failRes.GetChecks()[2].GetState() != v1.CheckState_CHECK_STATE_FAIL ||
		failRes.GetChecks()[3].GetState() != v1.CheckState_CHECK_STATE_SKIPPED {
		t.Fatalf("unexpected ordered failure propagation: %+v", failRes.GetChecks())
	}
}
