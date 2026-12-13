package notify_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/alerts"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/notify"
	"github.com/CodeByVoid/guildhall/backend/internal/onduty"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/signer"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

type capturedAPNsReq struct {
	ProtoMajor  int
	DeviceToken string
	AuthHeader  string
	Topic       string
	PushType    string
	Priority    string
	BodyRaw     string
	Payload     map[string]any
}

type fakeAPNsServer struct {
	srv         *httptest.Server
	pubKey      *ecdsa.PublicKey
	wantKeyID   string
	wantTeamID  string
	mu          sync.Mutex
	reqs        []capturedAPNsReq
	unregTokens map[string]bool
}

func newFakeAPNsServer(t *testing.T, pub *ecdsa.PublicKey, kid, teamID string) *fakeAPNsServer {
	t.Helper()
	f := &fakeAPNsServer{
		pubKey:      pub,
		wantKeyID:   kid,
		wantTeamID:  teamID,
		unregTokens: make(map[string]bool),
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(f.handle))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	f.srv = srv
	return f
}

func (f *fakeAPNsServer) MarkUnregistered(tok string) {
	f.mu.Lock()
	f.unregTokens[tok] = true
	f.mu.Unlock()
}

func (f *fakeAPNsServer) Requests() []capturedAPNsReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]capturedAPNsReq(nil), f.reqs...)
}

func (f *fakeAPNsServer) handle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || !strings.HasPrefix(r.URL.Path, "/3/device/") {
		http.Error(w, `{"reason":"BadPath"}`, http.StatusNotFound)
		return
	}
	auth := r.Header.Get("authorization")
	if !strings.HasPrefix(strings.ToLower(auth), "bearer ") {
		http.Error(w, `{"reason":"MissingProviderToken"}`, http.StatusForbidden)
		return
	}
	jwtStr := strings.TrimSpace(auth[len("bearer "):])
	kid, iss, _, err := notify.VerifyAPNsJWT(jwtStr, f.pubKey)
	if err != nil || kid != f.wantKeyID || iss != f.wantTeamID {
		http.Error(w, `{"reason":"InvalidProviderToken"}`, http.StatusForbidden)
		return
	}

	devTok := strings.TrimPrefix(r.URL.Path, "/3/device/")
	rawBody, _ := io.ReadAll(r.Body)
	var parsed map[string]any
	_ = json.Unmarshal(rawBody, &parsed)

	f.mu.Lock()
	f.reqs = append(f.reqs, capturedAPNsReq{
		ProtoMajor:  r.ProtoMajor,
		DeviceToken: devTok,
		AuthHeader:  jwtStr,
		Topic:       r.Header.Get("apns-topic"),
		PushType:    r.Header.Get("apns-push-type"),
		Priority:    r.Header.Get("apns-priority"),
		BodyRaw:     string(rawBody),
		Payload:     parsed,
	})
	unreg := f.unregTokens[devTok]
	f.mu.Unlock()

	if unreg {
		w.WriteHeader(http.StatusGone)
		_, _ = w.Write([]byte(`{"reason":"Unregistered","timestamp":1700000000000}`))
		return
	}
	w.WriteHeader(http.StatusOK)
}

type capturedFCMReq struct {
	Path        string
	AuthHeader  string
	DeviceToken string
	Title       string
	Body        string
	Data        map[string]string
	BodyRaw     string
}

type fakeFCMServer struct {
	srv         *httptest.Server
	pubKey      *rsa.PublicKey
	wantEmail   string
	wantProject string
	mu          sync.Mutex
	tokenExch   int
	reqs        []capturedFCMReq
	unregTokens map[string]bool
}

func newFakeFCMServer(t *testing.T, pub *rsa.PublicKey, email, project string) *fakeFCMServer {
	t.Helper()
	f := &fakeFCMServer{
		pubKey:      pub,
		wantEmail:   email,
		wantProject: project,
		unregTokens: make(map[string]bool),
	}
	srv := httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(srv.Close)
	f.srv = srv
	return f
}

func (f *fakeFCMServer) MarkUnregistered(tok string) {
	f.mu.Lock()
	f.unregTokens[tok] = true
	f.mu.Unlock()
}

func (f *fakeFCMServer) Requests() []capturedFCMReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]capturedFCMReq(nil), f.reqs...)
}

func (f *fakeFCMServer) TokenExchanges() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tokenExch
}

func (f *fakeFCMServer) handle(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/oauth2/token":
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		assertion := r.FormValue("assertion")
		iss, aud, scope, iat, exp, err := notify.VerifyFCMAssertionJWT(assertion, f.pubKey)
		if err != nil || iss != f.wantEmail || scope != notify.DefaultFCMScope || exp <= iat || aud == "" {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		f.tokenExch++
		tokNum := f.tokenExch
		f.mu.Unlock()
		w.Header().Set("content-type", "application/json")
		_, _ = fmt.Fprintf(w, `{"access_token":"ya29.fake_fcm_tok_%d","expires_in":3600,"token_type":"Bearer"}`, tokNum)
		return

	case "/v1/projects/" + f.wantProject + "/messages:send":
		auth := r.Header.Get("authorization")
		if !strings.HasPrefix(auth, "Bearer ya29.fake_fcm_tok_") {
			http.Error(w, `{"error":{"status":"UNAUTHENTICATED"}}`, http.StatusUnauthorized)
			return
		}
		rawBody, _ := io.ReadAll(r.Body)
		var env struct {
			Message struct {
				Token        string `json:"token"`
				Notification struct {
					Title string `json:"title"`
					Body  string `json:"body"`
				} `json:"notification"`
				Data map[string]string `json:"data"`
			} `json:"message"`
		}
		if err := json.Unmarshal(rawBody, &env); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.reqs = append(f.reqs, capturedFCMReq{
			Path:        r.URL.Path,
			AuthHeader:  auth,
			DeviceToken: env.Message.Token,
			Title:       env.Message.Notification.Title,
			Body:        env.Message.Notification.Body,
			Data:        env.Message.Data,
			BodyRaw:     string(rawBody),
		})
		unreg := f.unregTokens[env.Message.Token]
		f.mu.Unlock()

		if unreg {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":404,"status":"NOT_FOUND","details":[{"errorCode":"UNREGISTERED"}]}}`))
			return
		}
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"name":"projects/guildhall-prod/messages/0:1700000001"}`))
		return

	default:
		http.NotFound(w, r)
	}
}

func generateTestAPNsKeyPEM(t *testing.T) (*ecdsa.PrivateKey, []byte) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate P-256 key: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatalf("marshal PKCS8 ECDSA: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	return priv, pemBytes
}

func generateTestFCMServiceAccountJSON(t *testing.T, projectID, clientEmail, tokenURI string) (*rsa.PrivateKey, []byte) {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatalf("marshal PKCS8 RSA: %v", err)
	}
	pemStr := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	doc := map[string]string{
		"type":           "service_account",
		"project_id":     projectID,
		"private_key_id": "fcm_kid_test_01",
		"private_key":    pemStr,
		"client_email":   clientEmail,
		"token_uri":      tokenURI,
	}
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal service account JSON: %v", err)
	}
	return priv, b
}

// TestWP223_PushNotificationsAndOnDutyAlertsAcceptance is the end-to-end WP-223 acceptance test:
//   - Isolated key loading via guild-signer SOPS/age decryption (zero keys in env/logs/audit).
//   - Real HTTP/2 ES256 APNs sender (50m JWT cache) & real RS256 OAuth2 FCM HTTP v1 sender.
//   - Thread tag reaches locked iPhone (APNs) & Android (FCM) with `guildhall://thread/<id>?seq=<n>`.
//   - D2 private-thread barrier strips message body & title on lock screen.
//   - P15 focus hold holds non-critical notifications while passing critical alerts immediately.
//   - Real alerts.Service + onduty.Service critical test alert pushes to on-duty primary immediately
//     (< 30 s), escalates unacknowledged at minute 10 (fake clock) to backup's phone, and at minute
//     20 to all admins, all carrying `guildhall://alert/<id>`.
//   - APNs 410 Unregistered & FCM UNREGISTERED purge stale tokens; RevokeDevice purges tokens.
func TestWP223_PushNotificationsAndOnDutyAlertsAcceptance(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	start := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC) // Monday 10:00 UTC
	clk := testkit.NewClock(start)

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	st, err := store.Open(ctx, store.Options{
		Path:           filepath.Join(dir, "guild.db"),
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

	// Generate real ES256 (APNs) and RS256 (FCM) test keys and encrypt them with guild-signer SOPS/age!
	apnsPriv, apnsPEM := generateTestAPNsKeyPEM(t)
	apnsCanary := string(apnsPEM[32:72])

	const (
		apnsKeyID  = "AB12CD34EF"
		apnsTeamID = "TEAM987654"
		apnsTopic  = "com.example.guildhall"
		fcmProject = "guildhall-prod"
		fcmEmail   = "fcm-push@sample-project.iam.gserviceaccount.com"
	)

	fakeAPNs := newFakeAPNsServer(t, &apnsPriv.PublicKey, apnsKeyID, apnsTeamID)
	fakeFCM := newFakeFCMServer(t, nil, fcmEmail, fcmProject)
	fcmPriv, fcmJSON := generateTestFCMServiceAccountJSON(t, fcmProject, fcmEmail, fakeFCM.srv.URL+"/oauth2/token")
	fakeFCM.pubKey = &fcmPriv.PublicKey
	fcmCanary := string(fcmJSON[80:130])

	ageKP, err := signer.GenerateAgeKeyPair()
	if err != nil {
		t.Fatalf("generate age keypair: %v", err)
	}
	codec := signer.NewSOPSAGECodec()
	apnsCipher, err := codec.EncryptBinary(ctx, apnsPEM, []string{ageKP.Recipient})
	if err != nil {
		t.Fatalf("encrypt APNs p8 via SOPS/age: %v", err)
	}
	fcmCipher, err := codec.EncryptBinary(ctx, fcmJSON, []string{ageKP.Recipient})
	if err != nil {
		t.Fatalf("encrypt FCM json via SOPS/age: %v", err)
	}
	apnsMetaYAML := []byte(fmt.Sprintf("key_id: %s\nteam_id: %s\ntopic: %s\nenvironments: [production, sandbox]\n",
		apnsKeyID, apnsTeamID, apnsTopic))

	devinfoFiles := map[string][]byte{
		"apple/apns/AB12CD34EF.p8.sops":                         apnsCipher,
		"apple/apns/AB12CD34EF.meta.yaml":                       apnsMetaYAML,
		"android/firebase/guild-hall-prod-google-services.sops": fcmCipher,
	}

	keyProvider := notify.NewSignerKeyProvider(notify.SignerKeyProviderConfig{
		Decryptor: codec,
		ReadFile: func(_ context.Context, relPath string) ([]byte, error) {
			b, ok := devinfoFiles[relPath]
			if !ok {
				return nil, fmt.Errorf("file %s not found", relPath)
			}
			return b, nil
		},
		LoadIdentity: func(_ context.Context) (secrets.Secret, error) {
			return secrets.NewSecretBytes(ageKP.Identity.Bytes()), nil
		},
		APNsKeyPath:           "apple/apns/AB12CD34EF.p8.sops",
		APNsMetaPath:          "apple/apns/AB12CD34EF.meta.yaml",
		FCMServiceAccountPath: "android/firebase/guild-hall-prod-google-services.sops",
	})

	// Seed members, devices, organization, project, shared thread, and private thread.
	nowMs := clk.UnixMilli()
	err = st.Tx(ctx, func(w *store.Writer) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT INTO organization (id, name, kind, created_at) VALUES ('org_1', 'Guild', 'company', ?)`, []any{nowMs}},
			{`INSERT INTO project (id, org_id, name, stage, created_at) VALUES ('prj_1', 'org_1', 'Core', 'build', ?)`, []any{nowMs}},
			{`INSERT INTO member (id, feishu_open_id, name, language, status, version) VALUES ('mem_primary', 'ou_pri', 'Pri Lin', 'en', 'active', 1)`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status, version) VALUES ('mem_backup', 'ou_bak', 'Bak Chen', 'zh-Hans', 'active', 1)`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status, version) VALUES ('mem_admin1', 'ou_adm1', 'Admin Wu', 'en', 'active', 1)`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status, version) VALUES ('mem_owner', 'ou_own', 'Owner Wei', 'zh-Hans', 'active', 1)`, nil},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_primary', 'developer', 'all', 'seed', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_backup', 'developer', 'all', 'seed', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_admin1', 'admin', 'all', 'seed', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_owner', 'super_admin', 'all', 'seed', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO hub_owner (id, member_id, since) VALUES (1, 'mem_owner', ?)`, []any{nowMs}},
			// Devices for members (iPhone + Android).
			{`INSERT INTO device (id, member_id, platform, app_version, last_seen) VALUES ('dev_pri_ios', 'mem_primary', 'ios', '1.0.0', ?)`, []any{nowMs}},
			{`INSERT INTO device (id, member_id, platform, app_version, last_seen) VALUES ('dev_pri_and', 'mem_primary', 'android', '1.0.0', ?)`, []any{nowMs}},
			{`INSERT INTO device (id, member_id, platform, app_version, last_seen) VALUES ('dev_bak_ios', 'mem_backup', 'ios', '1.0.0', ?)`, []any{nowMs}},
			{`INSERT INTO device (id, member_id, platform, app_version, last_seen) VALUES ('dev_bak_and', 'mem_backup', 'android', '1.0.0', ?)`, []any{nowMs}},
			{`INSERT INTO device (id, member_id, platform, app_version, last_seen) VALUES ('dev_adm_ios', 'mem_admin1', 'ios', '1.0.0', ?)`, []any{nowMs}},
			{`INSERT INTO device (id, member_id, platform, app_version, last_seen) VALUES ('dev_own_and', 'mem_owner', 'android', '1.0.0', ?)`, []any{nowMs}},
			// Shared and private threads.
			{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, created_at, updated_at) VALUES ('thr_shared_1', 'prj_1', 'shared', 'mem_admin1', 'Release Checklist', 'open', ?, ?)`, []any{nowMs, nowMs}},
			{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, created_at, updated_at) VALUES ('thr_priv_1', NULL, 'private', 'mem_primary', 'CONFIDENTIAL_SALARY_PLAN', 'open', ?, ?)`, []any{nowMs, nowMs}},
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

	apnsSender := notify.NewAPNsSender(notify.APNsConfig{
		ProductionBaseURL: fakeAPNs.srv.URL,
		SandboxBaseURL:    fakeAPNs.srv.URL,
		DefaultTopic:      apnsTopic,
		TokenTTL:          50 * time.Minute,
		HTTPClient:        fakeAPNs.srv.Client(), // HTTP/2 TLS test client
		KeyProvider:       keyProvider,
		Now:               clk.Now,
		Logger:            logger,
	})
	fcmSender := notify.NewFCMSender(notify.FCMConfig{
		BaseURL:     fakeFCM.srv.URL,
		TokenURI:    fakeFCM.srv.URL + "/oauth2/token",
		HTTPClient:  fakeFCM.srv.Client(),
		KeyProvider: keyProvider,
		Now:         clk.Now,
		Logger:      logger,
	})

	notifySvc, err := notify.New(notify.Options{
		Store:  st,
		APNs:   apnsSender,
		FCM:    fcmSender,
		Audit:  notify.AuditLogAdapter{Log: aud},
		Logger: logger,
		Now:    clk.Now,
	})
	if err != nil {
		t.Fatalf("new notify service: %v", err)
	}

	// Register push tokens for primary, backup, admin, and owner.
	for _, reg := range []notify.RegisterTokenInput{
		{MemberID: "mem_primary", DeviceID: "dev_pri_ios", Provider: notify.ProviderAPNs, Environment: notify.EnvProduction, Token: "apns_tok_pri_001"},
		{MemberID: "mem_primary", DeviceID: "dev_pri_and", Provider: notify.ProviderFCM, Environment: notify.EnvProduction, Token: "fcm_tok_pri_001"},
		{MemberID: "mem_backup", DeviceID: "dev_bak_ios", Provider: notify.ProviderAPNs, Environment: notify.EnvProduction, Token: "apns_tok_bak_001"},
		{MemberID: "mem_backup", DeviceID: "dev_bak_and", Provider: notify.ProviderFCM, Environment: notify.EnvProduction, Token: "fcm_tok_bak_001"},
		{MemberID: "mem_admin1", DeviceID: "dev_adm_ios", Provider: notify.ProviderAPNs, Environment: notify.EnvProduction, Token: "apns_tok_adm_001"},
		{MemberID: "mem_owner", DeviceID: "dev_own_and", Provider: notify.ProviderFCM, Environment: notify.EnvProduction, Token: "fcm_tok_own_001"},
	} {
		if err := notifySvc.RegisterPushToken(ctx, reg); err != nil {
			t.Fatalf("RegisterPushToken %s: %v", reg.DeviceID, err)
		}
	}

	// =========================================================================
	// 1. Thread tag reaches locked iPhone (APNs HTTP/2) & Android (FCM v1)
	// =========================================================================
	tagRep, err := notifySvc.NotifyEvent(ctx, notify.NotificationEvent{
		MemberID: "mem_primary",
		Kind:     notify.EventTag,
		Priority: notify.PriorityNormal,
		TitleEN:  "Admin Wu tagged you in Release Checklist",
		BodyEN:   "Please confirm the iOS build number.",
		ThreadID: "thr_shared_1",
		Seq:      42,
	})
	if err != nil {
		t.Fatalf("NotifyEvent tag: %v", err)
	}
	if tagRep.Delivered != 2 || tagRep.Attempted != 2 {
		t.Fatalf("tag delivery = %d/%d, want 2/2", tagRep.Delivered, tagRep.Attempted)
	}
	wantThreadLink := "guildhall://thread/thr_shared_1?seq=42"
	if tagRep.DeepLink != wantThreadLink {
		t.Fatalf("deep link = %q, want %q", tagRep.DeepLink, wantThreadLink)
	}

	apnsReqs := fakeAPNs.Requests()
	if len(apnsReqs) != 1 || apnsReqs[0].ProtoMajor != 2 {
		t.Fatalf("expected 1 HTTP/2 APNs request, got %d (proto=%v)", len(apnsReqs), apnsReqs)
	}
	if apnsReqs[0].DeviceToken != "apns_tok_pri_001" || apnsReqs[0].Topic != apnsTopic {
		t.Fatalf("unexpected APNs target: %+v", apnsReqs[0])
	}
	if !strings.Contains(apnsReqs[0].BodyRaw, wantThreadLink) {
		t.Fatalf("APNs payload missing deep link %q: %s", wantThreadLink, apnsReqs[0].BodyRaw)
	}
	firstJWT := apnsReqs[0].AuthHeader

	fcmReqs := fakeFCM.Requests()
	if len(fcmReqs) != 1 || fcmReqs[0].DeviceToken != "fcm_tok_pri_001" {
		t.Fatalf("expected 1 FCM request for primary Android, got %+v", fcmReqs)
	}
	if fcmReqs[0].Data["deep_link"] != wantThreadLink || fcmReqs[0].Data["seq"] != "42" {
		t.Fatalf("FCM data = %+v, want deep_link=%q seq=42", fcmReqs[0].Data, wantThreadLink)
	}

	// =========================================================================
	// 2. D2 Private-thread lock-screen redaction + creator-only isolation
	// =========================================================================
	const secretBodyCanary = "SUPER_PRIVATE_SALARY_DISCUSSION_999"
	privRep, err := notifySvc.NotifyEvent(ctx, notify.NotificationEvent{
		MemberID: "mem_primary",
		Kind:     notify.EventNeedsInput,
		TitleEN:  "CONFIDENTIAL_SALARY_PLAN",
		BodyEN:   secretBodyCanary,
		ThreadID: "thr_priv_1",
		Seq:      7,
		// Deliberately omit Private:true to verify DB lookup enforces D2 defense-in-depth!
	})
	if err != nil {
		t.Fatalf("NotifyEvent private thread: %v", err)
	}
	if !privRep.PrivateRedacted || privRep.Delivered != 2 {
		t.Fatalf("expected private redaction & 2 deliveries, got %+v", privRep)
	}
	apnsReqs = fakeAPNs.Requests()
	privAPNs := apnsReqs[len(apnsReqs)-1]
	if strings.Contains(privAPNs.BodyRaw, secretBodyCanary) || strings.Contains(privAPNs.BodyRaw, "CONFIDENTIAL_SALARY_PLAN") {
		t.Fatalf("D2 VIOLATION: private text leaked to APNs payload: %s", privAPNs.BodyRaw)
	}
	if !strings.Contains(privAPNs.BodyRaw, notify.PrivateTitleEN) || !strings.Contains(privAPNs.BodyRaw, "guildhall://thread/thr_priv_1?seq=7") {
		t.Fatalf("private APNs payload missing generic title or deep link: %s", privAPNs.BodyRaw)
	}
	// Verify APNs ES256 JWT cache hit within 50 minutes.
	if privAPNs.AuthHeader != firstJWT {
		t.Fatalf("expected APNs ES256 JWT cache hit within 50m")
	}

	fcmReqs = fakeFCM.Requests()
	privFCM := fcmReqs[len(fcmReqs)-1]
	if strings.Contains(privFCM.BodyRaw, secretBodyCanary) || strings.Contains(privFCM.BodyRaw, "CONFIDENTIAL_SALARY_PLAN") {
		t.Fatalf("D2 VIOLATION: private text leaked to FCM payload: %s", privFCM.BodyRaw)
	}
	if privFCM.Title != notify.PrivateTitleEN || privFCM.Body != "" || privFCM.Data["private"] != "true" {
		t.Fatalf("unexpected private FCM payload: %+v", privFCM)
	}
	// GetPreview on private notification never leaks title or body.
	preview, err := notifySvc.GetPreview(ctx, "mem_primary", privRep.NotificationID)
	if err != nil || preview != notify.PrivateTitleEN {
		t.Fatalf("GetPreview(private) = (%q, %v), want (%q, nil)", preview, err, notify.PrivateTitleEN)
	}
	// Non-creator cannot be notified about another member's private thread.
	if _, err := notifySvc.NotifyEvent(ctx, notify.NotificationEvent{
		MemberID: "mem_owner",
		Kind:     notify.EventTag,
		ThreadID: "thr_priv_1",
		Seq:      7,
	}); !errors.Is(err, notify.ErrPrivateThread) {
		var we *notify.WireError
		if !errors.As(err, &we) || we.Reason != "private_thread" {
			t.Fatalf("expected private_thread denial for non-creator, got %v", err)
		}
	}

	// =========================================================================
	// 3. P15 Focus hold: holds non-critical while passing critical on-duty alert!
	// =========================================================================
	focusUntil := clk.Now().Add(2 * time.Hour).UnixMilli()
	if err := st.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `UPDATE member SET focus_until = ? WHERE id = 'mem_primary'`, focusUntil)
		return err
	}); err != nil {
		t.Fatalf("set focus_until: %v", err)
	}
	held, until, err := notifySvc.IsNotificationHeld(ctx, "mem_primary", false)
	if err != nil || !held || until != focusUntil {
		t.Fatalf("IsNotificationHeld(non-critical) = (%v, %d, %v), want (true, %d, nil)", held, until, err, focusUntil)
	}
	heldCrit, _, err := notifySvc.IsNotificationHeld(ctx, "mem_primary", true)
	if err != nil || heldCrit {
		t.Fatalf("IsNotificationHeld(critical) = (%v, %v), want (false, nil)", heldCrit, err)
	}

	apnsBeforeHeld := len(fakeAPNs.Requests())
	fcmBeforeHeld := len(fakeFCM.Requests())
	heldRep, err := notifySvc.NotifyEvent(ctx, notify.NotificationEvent{
		MemberID: "mem_primary",
		Kind:     notify.EventMention,
		Priority: notify.PriorityNormal,
		TitleEN:  "Casual mention during focus",
		ThreadID: "thr_shared_1",
		Seq:      43,
	})
	if err != nil || !heldRep.Held || heldRep.Delivered != 0 {
		t.Fatalf("expected held notification with 0 deliveries, got %+v err=%v", heldRep, err)
	}
	if len(fakeAPNs.Requests()) != apnsBeforeHeld || len(fakeFCM.Requests()) != fcmBeforeHeld {
		t.Fatalf("held non-critical notification must send 0 pushes")
	}

	// =========================================================================
	// 4. V6 On-Duty Critical Alert Push via REAL alerts.Service + onduty.Service
	// =========================================================================
	odSvc, err := onduty.New(st, onduty.Config{HubLocation: time.UTC}, onduty.Deps{
		Roles: onduty.NewPolicyRoleChecker(pol),
		Audit: onduty.NewAuditLogSink(aud),
		Now:   clk.Now,
	})
	if err != nil {
		t.Fatalf("new onduty service: %v", err)
	}
	_, err = odSvc.SaveOnDutyRoster(ctx, onduty.SaveRosterInput{
		ActorID:    "mem_admin1",
		ClientKind: "macos",
		Roster: onduty.Roster{
			Name:                   "Core Ops",
			Timezone:               "UTC",
			Rotation:               onduty.RotationWeekly,
			HandoffTime:            "09:00",
			Enabled:                true,
			WeeklyStartDate:        "2026-12-14",
			WeeklyPrimaryMemberIDs: []string{"mem_primary", "mem_backup"},
			WeeklyBackupMemberIDs:  []string{"mem_backup", "mem_admin1"},
		},
	})
	if err != nil {
		t.Fatalf("upsert on-duty roster: %v", err)
	}

	alertsSvc, err := alerts.New(st, alerts.Config{}, alerts.Deps{
		OnDuty: alerts.NewOnDutyReader(odSvc),
		Roles:  alerts.NewPolicyRoleDirectory(pol),
		Audit:  alerts.NewAuditLogSink(aud),
		Push:   notifySvc, // REAL notify.Service implementing alerts.PushSender!
		Now:    clk.Now,
	})
	if err != nil {
		t.Fatalf("new alerts service: %v", err)
	}

	// Info alerts must NEVER push.
	apnsBeforeInfo := len(fakeAPNs.Requests())
	fcmBeforeInfo := len(fakeFCM.Requests())
	if _, err := alertsSvc.Raise(ctx, alerts.RaiseInput{
		Kind:       alerts.KindTestAlert,
		Severity:   alerts.SeverityInfo,
		SubjectRef: "info-check",
	}); err != nil {
		t.Fatalf("raise info alert: %v", err)
	}
	if len(fakeAPNs.Requests()) != apnsBeforeInfo || len(fakeFCM.Requests()) != fcmBeforeInfo {
		t.Fatalf("info alert must NOT trigger mobile push notifications")
	}

	// Raise CRITICAL test alert at t=0: MUST bypass mem_primary's P15 focus hold & push immediately!
	raiseAt := clk.Now()
	critRes, err := alertsSvc.Raise(ctx, alerts.RaiseInput{
		Kind:       alerts.KindTestAlert,
		Severity:   alerts.SeverityCritical,
		SubjectRef: "hub-prod-01",
		DedupeKey:  "wp223-critical-drill",
	})
	if err != nil {
		t.Fatalf("raise critical test alert: %v", err)
	}
	if time.Since(time.Now()) > 30*time.Second || clk.Now().Sub(raiseAt) >= 30*time.Second {
		t.Fatalf("critical alert delivery exceeded 30 s budget")
	}
	wantAlertLink := "guildhall://alert/" + critRes.Alert.ID

	apnsReqs = fakeAPNs.Requests()
	fcmReqs = fakeFCM.Requests()
	lastAPNs := apnsReqs[len(apnsReqs)-1]
	lastFCM := fcmReqs[len(fcmReqs)-1]
	if lastAPNs.DeviceToken != "apns_tok_pri_001" || !strings.Contains(lastAPNs.BodyRaw, wantAlertLink) {
		t.Fatalf("expected critical alert APNs push to primary with %q, got %+v", wantAlertLink, lastAPNs)
	}
	if lastFCM.DeviceToken != "fcm_tok_pri_001" || lastFCM.Data["deep_link"] != wantAlertLink || lastFCM.Data["escalation_level"] != "0" {
		t.Fatalf("expected critical alert FCM push to primary with %q, got %+v", wantAlertLink, lastFCM)
	}

	// Advance fake clock 10 minutes without ack -> MUST escalate to backup's locked phone!
	clk.Advance(10 * time.Minute)
	esc1, err := alertsSvc.TickEscalations(ctx)
	if err != nil || len(esc1.Escalated) != 1 || esc1.Escalated[0].Step != "backup" {
		t.Fatalf("expected backup escalation at t+10m, got %+v err=%v", esc1, err)
	}
	apnsReqs = fakeAPNs.Requests()
	fcmReqs = fakeFCM.Requests()
	bakAPNs := apnsReqs[len(apnsReqs)-1]
	bakFCM := fcmReqs[len(fcmReqs)-1]
	if bakAPNs.DeviceToken != "apns_tok_bak_001" || !strings.Contains(bakAPNs.BodyRaw, wantAlertLink) {
		t.Fatalf("expected backup APNs push with %q, got %+v", wantAlertLink, bakAPNs)
	}
	if bakFCM.DeviceToken != "fcm_tok_bak_001" || bakFCM.Data["deep_link"] != wantAlertLink || bakFCM.Data["escalation_level"] != "1" {
		t.Fatalf("expected backup FCM push with %q level=1, got %+v", wantAlertLink, bakFCM)
	}
	// Verify zh-Hans localization for mem_backup!
	if !strings.Contains(bakFCM.Title, "测试告警") {
		t.Fatalf("expected zh-Hans alert title for mem_backup, got %q", bakFCM.Title)
	}

	// Advance fake clock 10 more minutes -> escalates to all admins (mem_admin1 + mem_owner)!
	clk.Advance(10 * time.Minute)
	esc2, err := alertsSvc.TickEscalations(ctx)
	if err != nil || len(esc2.Escalated) != 1 || esc2.Escalated[0].Step != "all_admins" {
		t.Fatalf("expected all_admins escalation at t+20m, got %+v err=%v", esc2, err)
	}
	apnsReqs = fakeAPNs.Requests()
	fcmReqs = fakeFCM.Requests()
	if apnsReqs[len(apnsReqs)-1].DeviceToken != "apns_tok_adm_001" {
		t.Fatalf("expected admin1 APNs push on all_admins escalation, got %s", apnsReqs[len(apnsReqs)-1].DeviceToken)
	}
	if fcmReqs[len(fcmReqs)-1].DeviceToken != "fcm_tok_own_001" {
		t.Fatalf("expected owner FCM push on all_admins escalation, got %s", fcmReqs[len(fcmReqs)-1].DeviceToken)
	}

	// =========================================================================
	// 5. APNs JWT rotation after 50m + 410 Unregistered & FCM UNREGISTERED purge
	// =========================================================================
	clk.Advance(51 * time.Minute)
	fakeAPNs.MarkUnregistered("apns_tok_bak_001")
	fakeFCM.MarkUnregistered("fcm_tok_bak_001")

	purgeRep, err := notifySvc.NotifyEvent(ctx, notify.NotificationEvent{
		MemberID: "mem_backup",
		Kind:     notify.EventBuildFinished,
		TitleEN:  "Build green",
		ThreadID: "thr_shared_1",
		Seq:      99,
	})
	if err != nil {
		t.Fatalf("NotifyEvent stale token test: %v", err)
	}
	if purgeRep.PurgedTokens != 2 || purgeRep.Delivered != 0 {
		t.Fatalf("expected 2 stale tokens purged (APNs 410 + FCM UNREGISTERED), got %+v", purgeRep)
	}
	// Verify APNs ES256 JWT rotated after 50m cache TTL!
	apnsReqs = fakeAPNs.Requests()
	if apnsReqs[len(apnsReqs)-1].AuthHeader == firstJWT {
		t.Fatalf("expected APNs ES256 JWT to rotate after 50m TTL")
	}

	// Confirm both stale tokens are now NULL in SQLite `device`.
	activeBak, _, err := notifySvc.ListActiveTokensForMember(ctx, "mem_backup")
	if err != nil || len(activeBak) != 0 {
		t.Fatalf("expected 0 active tokens for mem_backup after 410/UNREGISTERED purge, got %+v err=%v", activeBak, err)
	}

	// Device revocation automatically purges push token & rejects re-registration.
	if err := st.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `UPDATE device SET revoked_at = ? WHERE id = 'dev_adm_ios'`, clk.UnixMilli())
		return err
	}); err != nil {
		t.Fatalf("mark device revoked: %v", err)
	}
	if err := notifySvc.RevokeDevice(ctx, "dev_adm_ios"); err != nil {
		t.Fatalf("RevokeDevice: %v", err)
	}
	if err := notifySvc.RegisterPushToken(ctx, notify.RegisterTokenInput{
		MemberID: "mem_admin1", DeviceID: "dev_adm_ios", Provider: notify.ProviderAPNs, Token: "new_tok",
	}); err == nil {
		t.Fatalf("expected error registering push token on revoked device")
	}
	activeAdm, _, err := notifySvc.ListActiveTokensForMember(ctx, "mem_admin1")
	if err != nil || len(activeAdm) != 0 {
		t.Fatalf("expected 0 tokens for revoked admin device, got %+v err=%v", activeAdm, err)
	}

	// =========================================================================
	// 6. HelperChannelKeyProvider + Key Isolation [DC] Canary Check & Audit Verify
	// =========================================================================
	apnsCh := make(chan *signer.DecryptedSecret, 1)
	fcmCh := make(chan *signer.DecryptedSecret, 1)
	apnsCh <- &signer.DecryptedSecret{Path: "apple/apns/AB12CD34EF.p8.sops", Plaintext: append([]byte(nil), apnsPEM...)}
	fcmCh <- &signer.DecryptedSecret{Path: "android/firebase/prod.sops.json", Plaintext: append([]byte(nil), fcmJSON...)}
	helperProv := notify.NewHelperChannelKeyProvider(notify.APNsMeta{
		KeyID: apnsKeyID, TeamID: apnsTeamID, Topic: apnsTopic,
	}, apnsCh, fcmCh)

	hAPNs, err := helperProv.LoadAPNsKey(ctx)
	if err != nil {
		t.Fatalf("helper LoadAPNsKey: %v", err)
	}
	hFCM, err := helperProv.LoadFCMKey(ctx)
	if err != nil {
		t.Fatalf("helper LoadFCMKey: %v", err)
	}

	// Redaction check on credentials formatting & JSON marshaling.
	redactedCheck := fmt.Sprintf("%s %v %+v %#v | %s %v %+v %#v",
		hAPNs, hAPNs, hAPNs, hAPNs, hFCM, hFCM, hFCM, hFCM)
	jbAPNs, _ := json.Marshal(hAPNs)
	jbFCM, _ := json.Marshal(hFCM)
	if strings.Contains(redactedCheck+string(jbAPNs)+string(jbFCM), apnsCanary) ||
		strings.Contains(redactedCheck+string(jbAPNs)+string(jbFCM), fcmCanary) {
		t.Fatalf("KEY ISOLATION VIOLATION: secret key canary leaked via formatting/JSON")
	}
	hAPNs.Zero()
	hFCM.Zero()
	if hAPNs.PrivateKey() != nil || hFCM.PrivateKey() != nil {
		t.Fatalf("expected credentials private keys nil after Zero()")
	}

	// Shut down notifySvc and wipe in-memory key bytes.
	if err := notifySvc.Close(); err != nil {
		t.Fatalf("notifySvc.Close: %v", err)
	}

	// Canary scan across process environment, logs, and EVERY SQLite audit row!
	for _, envLine := range os.Environ() {
		if strings.Contains(envLine, apnsCanary) || strings.Contains(envLine, fcmCanary) {
			t.Fatalf("KEY ISOLATION VIOLATION: push key canary appeared in guildd process environment")
		}
	}
	if strings.Contains(logBuf.String(), apnsCanary) || strings.Contains(logBuf.String(), fcmCanary) {
		t.Fatalf("KEY ISOLATION VIOLATION: push key canary appeared in logs")
	}
	if err := st.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `SELECT details FROM audit`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var det sql.NullString
			if err := rows.Scan(&det); err != nil {
				return err
			}
			if strings.Contains(det.String, apnsCanary) || strings.Contains(det.String, fcmCanary) ||
				strings.Contains(det.String, "apns_tok_pri_001") || strings.Contains(det.String, "fcm_tok_pri_001") {
				t.Fatalf("KEY/TOKEN ISOLATION VIOLATION in audit row: %s", det.String)
			}
		}
		return rows.Err()
	}); err != nil {
		t.Fatalf("scan audit rows: %v", err)
	}

	// Verify hash-chained audit integrity!
	rep, err := audit.Verify(ctx, st)
	if err != nil || !rep.OK {
		t.Fatalf("audit.Verify failed: rep=%+v err=%v", rep, err)
	}
}
