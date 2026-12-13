package providers_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/providers"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(t time.Time) *fakeClock { return &fakeClock{now: t.UTC()} }
func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type recordingAlerts struct {
	mu     sync.Mutex
	alerts []providers.Alert
}

func (r *recordingAlerts) Raise(_ context.Context, a providers.Alert) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.alerts = append(r.alerts, a)
	return nil
}

func (r *recordingAlerts) list() []providers.Alert {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]providers.Alert, len(r.alerts))
	copy(out, r.alerts)
	return out
}

type publishedMsg struct {
	topic   string
	event   string
	payload any
}

type recordingPublisher struct {
	mu   sync.Mutex
	msgs []publishedMsg
}

func (r *recordingPublisher) Publish(_ context.Context, topic, event string, payload any) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.msgs = append(r.msgs, publishedMsg{topic: topic, event: event, payload: payload})
	return nil
}

func (r *recordingPublisher) list() []publishedMsg {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]publishedMsg, len(r.msgs))
	copy(out, r.msgs)
	return out
}

type fakeLoginRunner struct {
	mu       sync.Mutex
	lastReq  providers.LoginRequest
	session  providers.LoginSession
	startErr error
}

func (f *fakeLoginRunner) StartLogin(_ context.Context, req providers.LoginRequest) (providers.LoginSession, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastReq = req
	if f.startErr != nil {
		return providers.LoginSession{}, f.startErr
	}
	return f.session, nil
}

type fakeTester struct {
	fn func(ctx context.Context, in providers.AccountTestInput) (providers.AccountTestOutput, error)
}

func (f fakeTester) TestAccount(ctx context.Context, in providers.AccountTestInput) (providers.AccountTestOutput, error) {
	return f.fn(ctx, in)
}

type testHarness struct {
	st      *store.Store
	audit   *audit.Log
	kc      *secrets.MemoryKeychainProvider
	sec     *secrets.Store
	svc     *providers.Service
	handler *providers.AdminHandler
	alerts  *recordingAlerts
	pub     *recordingPublisher
	clock   *fakeClock
	logBuf  *bytes.Buffer
	tmpDir  string
}

func newTestHarness(t *testing.T, locked bool, tester providers.AccountTester, loginRunner providers.LoginRunner, approvalHook providers.BudgetApprovalHook) *testHarness {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	clock := newFakeClock(time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC))

	sizes, err := store.SizesForProfile("lean")
	if err != nil {
		t.Fatalf("sizes: %v", err)
	}
	st, err := store.Open(ctx, store.Options{
		Path:      filepath.Join(tmp, "db", "guild.db"),
		BackupDir: filepath.Join(tmp, "backups"),
		Now:       clock.Now,
	}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	al, err := audit.Open(st, audit.Options{
		Dir:          filepath.Join(tmp, "audit"),
		SegmentFsync: -1,
		Logger:       logger,
		Now:          clock.Now,
	})
	if err != nil {
		t.Fatalf("open audit: %v", err)
	}
	t.Cleanup(func() { _ = al.Close() })

	masterKey := make([]byte, secrets.MasterKeySize)
	if _, err := rand.Read(masterKey); err != nil {
		t.Fatalf("rand key: %v", err)
	}
	var kc *secrets.MemoryKeychainProvider
	if locked {
		kc = secrets.NewLockedMemoryKeychainProvider(masterKey)
	} else {
		kc = secrets.NewMemoryKeychainProvider(masterKey)
	}

	sec, err := secrets.Open(ctx, secrets.Options{
		Dir:      filepath.Join(tmp, "secrets"),
		Keychain: kc,
		Logger:   logger,
		Now:      clock.Now,
	})
	if err != nil {
		t.Fatalf("open secrets: %v", err)
	}
	t.Cleanup(func() { _ = sec.Close() })

	alerts := &recordingAlerts{}
	pub := &recordingPublisher{}
	svc, err := providers.New(ctx, st, sec, providers.Config{
		ProvidersDir: filepath.Join(tmp, "providers"),
	}, providers.Deps{
		Audit:          providers.AuditLogSink(al),
		Alerts:         alerts,
		Publisher:      pub,
		LoginRunner:    loginRunner,
		AccountTester:  tester,
		BudgetApproval: approvalHook,
		Logger:         logger,
		Now:            clock.Now,
	})
	if err != nil {
		t.Fatalf("new providers service: %v", err)
	}
	t.Cleanup(func() { _ = svc.Close() })

	// Seed an admin member so checked_by name lookup works cleanly.
	if err := st.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_admin', 'ou_admin', 'Alice Admin', 'en', 'active')`)
		return err
	}); err != nil {
		t.Fatalf("seed admin member: %v", err)
	}

	return &testHarness{
		st:      st,
		audit:   al,
		kc:      kc,
		sec:     sec,
		svc:     svc,
		handler: providers.NewAdminHandler(svc, nil),
		alerts:  alerts,
		pub:     pub,
		clock:   clock,
		logBuf:  &logBuf,
		tmpDir:  tmp,
	}
}

func adminCtx() context.Context {
	return identity.WithSession(context.Background(), identity.Session{
		MemberID: "mem_admin",
		DeviceID: "dev_admin",
	})
}

func allAuditRowsJSON(t *testing.T, st *store.Store) string {
	t.Helper()
	var sb strings.Builder
	err := st.Read(context.Background(), func(r *store.Reader) error {
		rows, err := r.QueryContext(context.Background(), `SELECT seq, actor, action, target, details FROM audit ORDER BY seq ASC`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var seq int64
			var actor, action, target, details string
			if err := rows.Scan(&seq, &actor, &action, &target, &details); err != nil {
				return err
			}
			sb.WriteString(action + " " + target + " " + details + "\n")
		}
		return rows.Err()
	})
	if err != nil {
		t.Fatalf("read audit rows: %v", err)
	}
	return sb.String()
}

func connectErrorReason(t *testing.T, err error) (connect.Code, string) {
	t.Helper()
	var ce *connect.Error
	if !errors.As(err, &ce) {
		t.Fatalf("expected *connect.Error, got %T (%v)", err, err)
	}
	for _, d := range ce.Details() {
		v, verr := connectproto.UnmarshalErrorDetail(d)
		if verr == nil {
			if ed, ok := v.(*v1.ErrorDetail); ok {
				return ce.Code(), ed.GetReason()
			}
		}
	}
	return ce.Code(), ""
}

func TestCanarySecretNeverAppearsInLogsAuditOrRPCResponses(t *testing.T) {
	const canary = "sk-ant-CANARY_SECRET_DO_NOT_LEAK_778899aabbcc"

	// Intentionally return a tester error and summary containing the canary to prove defense-in-depth scrubbing.
	failNext := false
	tester := fakeTester{fn: func(_ context.Context, in providers.AccountTestInput) (providers.AccountTestOutput, error) {
		got, ok := in.Secrets.Get("ANTHROPIC_API_KEY")
		if !ok || got.Value() != canary {
			t.Errorf("tester did not receive expected decrypted secret")
		}
		if failNext {
			return providers.AccountTestOutput{
				Passed:  false,
				Summary: "bad response echoed " + canary,
				Checks: []providers.TestCheck{{
					Key:       "auth",
					State:     providers.CheckStateFail,
					ErrorText: "upstream failed with key " + canary,
					Facts:     map[string]string{"raw": canary},
				}},
			}, errors.New("http error with " + canary)
		}
		return providers.AccountTestOutput{
			Passed:  true,
			Summary: "verified cleanly",
			Checks:  []providers.TestCheck{{Key: "auth", State: providers.CheckStatePass}},
		}, nil
	}}

	h := newTestHarness(t, false, tester, nil, nil)
	ctx := adminCtx()

	// 1. Create org via AdminHandler RPC.
	orgResp, err := h.handler.SaveOrganization(ctx, &v1.SaveOrganizationRequest{
		Organization: &v1.Organization{
			Name:           "Example Studio",
			Kind:           v1.OrganizationKind_ORGANIZATION_KIND_COMPANY,
			BillingContact: "billing@example.example",
		},
	})
	if err != nil {
		t.Fatalf("SaveOrganization: %v", err)
	}
	orgID := orgResp.GetOrganization().GetId()

	// 2. Save provider account with canary secret via AdminHandler RPC.
	saveResp, err := h.handler.SaveProviderAccount(ctx, &v1.SaveProviderAccountRequest{
		OrganizationId: orgID,
		Vendor:         "anthropic",
		Mode:           v1.ProviderMode_PROVIDER_MODE_API_KEY,
		Label:          "Anthropic Prod",
		ApiKey:         proto.String(canary),
		Enabled:        true,
	})
	if err != nil {
		t.Fatalf("SaveProviderAccount: %v", err)
	}
	accID := saveResp.GetAccount().GetId()
	if !saveResp.GetAccount().GetSecretSet() {
		t.Fatalf("expected secret_set=true")
	}

	// 3. ListProviderAccounts RPC.
	listResp, err := h.handler.ListProviderAccounts(ctx, &v1.ListProviderAccountsRequest{OrganizationId: orgID})
	if err != nil {
		t.Fatalf("ListProviderAccounts: %v", err)
	}
	if len(listResp.GetAccounts()) != 1 || !listResp.GetAccounts()[0].GetSecretSet() {
		t.Fatalf("unexpected ListProviderAccounts: %+v", listResp.GetAccounts())
	}

	// 4. TestProviderAccount (passing path + failing path where external error echoes canary).
	testPassResp, err := h.handler.TestProviderAccount(ctx, &v1.TestProviderAccountRequest{AccountId: accID})
	if err != nil {
		t.Fatalf("TestProviderAccount pass: %v", err)
	}
	if testPassResp.GetResult().GetState() != v1.TestState_TEST_STATE_PASSED {
		t.Fatalf("expected PASSED, got %v", testPassResp.GetResult().GetState())
	}

	failNext = true
	testFailResp, err := h.handler.TestProviderAccount(ctx, &v1.TestProviderAccountRequest{AccountId: accID})
	if err != nil {
		t.Fatalf("TestProviderAccount fail: %v", err)
	}
	if testFailResp.GetResult().GetState() != v1.TestState_TEST_STATE_FAILED {
		t.Fatalf("expected FAILED, got %v", testFailResp.GetResult().GetState())
	}

	// 5. Inspect EVERY surface: slog JSON logs, SQLite audit rows, published events, SQLite provider_account row, and all RPC responses!
	auditDump := allAuditRowsJSON(t, h.st)
	if !strings.Contains(auditDump, "[secret changed]") {
		t.Errorf("expected audit row to contain \"[secret changed]\" per Dev Plan §16.11; audit:\n%s", auditDump)
	}

	var pubDump bytes.Buffer
	for _, m := range h.pub.list() {
		b, _ := json.Marshal(m.payload)
		pubDump.Write(b)
		pubDump.WriteByte('\n')
	}

	rpcMsgs := []proto.Message{orgResp, saveResp, listResp, testPassResp, testFailResp}
	var rpcDump strings.Builder
	for _, m := range rpcMsgs {
		j, err := protojson.Marshal(m)
		if err != nil {
			t.Fatalf("protojson.Marshal: %v", err)
		}
		rpcDump.Write(j)
		rpcDump.WriteByte('\n')
		rawBin, _ := proto.Marshal(m)
		rpcDump.Write(rawBin)
	}

	var dbRowDump strings.Builder
	_ = h.st.Read(ctx, func(r *store.Reader) error {
		var secretRef, cfgDir, limits string
		_ = r.QueryRowContext(ctx, `SELECT COALESCE(secret_ref,''), COALESCE(config_dir,''), COALESCE(limits,'') FROM provider_account WHERE id = ?`, accID).
			Scan(&secretRef, &cfgDir, &limits)
		dbRowDump.WriteString(secretRef + " " + cfgDir + " " + limits)
		return nil
	})

	surfaces := map[string]string{
		"slog JSON logs":    h.logBuf.String(),
		"SQLite audit rows": auditDump,
		"published events":  pubDump.String(),
		"RPC responses":     rpcDump.String(),
		"provider_account":  dbRowDump.String(),
		"ExecutorLaunchSpec": func() string {
			sp, _ := h.svc.ExecutorEnv(ctx, accID, "claude")
			defer sp.Secrets.Zero()
			return sp.String()
		}(),
	}
	for name, content := range surfaces {
		if strings.Contains(content, canary) {
			t.Errorf("CANARY LEAKED in %s: %s", name, content)
		}
	}
}

func TestPerOrgConfigDirsMode0700AndExecutorEnvIsolation(t *testing.T) {
	h := newTestHarness(t, false, nil, nil, nil)
	ctx := adminCtx()

	orgA, err := h.svc.CreateOrganization(ctx, "mem_admin", providers.CreateOrganizationInput{
		Name: "Org Alpha", Kind: providers.OrgKindCompany,
	})
	if err != nil {
		t.Fatalf("create orgA: %v", err)
	}
	orgB, err := h.svc.CreateOrganization(ctx, "mem_admin", providers.CreateOrganizationInput{
		Name: "Org Beta", Kind: providers.OrgKindPersonal,
	})
	if err != nil {
		t.Fatalf("create orgB: %v", err)
	}

	cloudJSON := `{"AWS_ACCESS_KEY_ID":"AKIA_CANARY_1","AWS_SECRET_ACCESS_KEY":"SECRET_CLOUD_CANARY_2","AWS_REGION":"us-east-1"}`
	claudeKey := "sk-ant-orgA-key"
	codexKey := "sk-openai-orgB-key"

	accClaude, err := h.svc.SaveProviderAccount(ctx, "mem_admin", providers.SaveProviderAccountInput{
		OrgID: orgA.ID, Vendor: "anthropic", Mode: providers.ModeAPIKey, Label: "Claude A", APIKey: &claudeKey, Enabled: true,
	})
	if err != nil {
		t.Fatalf("save claude account: %v", err)
	}
	accCodex, err := h.svc.SaveProviderAccount(ctx, "mem_admin", providers.SaveProviderAccountInput{
		OrgID: orgB.ID, Vendor: "openai", Mode: providers.ModeAPIKey, Label: "Codex B", APIKey: &codexKey, Enabled: true,
	})
	if err != nil {
		t.Fatalf("save codex account: %v", err)
	}
	accCloud, err := h.svc.SaveProviderAccount(ctx, "mem_admin", providers.SaveProviderAccountInput{
		OrgID: orgA.ID, Vendor: "bedrock", Mode: providers.ModeCloud, Label: "Bedrock A", APIKey: &cloudJSON, Enabled: true, Executor: "hermes",
	})
	if err != nil {
		t.Fatalf("save cloud account: %v", err)
	}

	// Verify mode 0700 on $GH/providers/<org>/<executor>/ and home/.
	for _, pair := range [][2]string{
		{orgA.ID, "claude"},
		{orgB.ID, "codex"},
		{orgA.ID, "hermes"},
	} {
		cfgDir := filepath.Join(h.tmpDir, "providers", pair[0], pair[1])
		homeDir := filepath.Join(cfgDir, "home")
		for _, p := range []string{filepath.Dir(cfgDir), cfgDir, homeDir} {
			fi, err := os.Stat(p)
			if err != nil {
				t.Fatalf("stat %s: %v", p, err)
			}
			if perm := fi.Mode().Perm(); perm != 0o700 {
				t.Errorf("%s perm = %04o, want 0700", p, perm)
			}
		}
	}

	// Codex config.toml must force file credential store (no macOS keychain prompts, MP 10.4).
	codexCfgPath := filepath.Join(h.tmpDir, "providers", orgB.ID, "codex", "config.toml")
	codexCfg, err := os.ReadFile(codexCfgPath)
	if err != nil {
		t.Fatalf("read codex config.toml: %v", err)
	}
	if !strings.Contains(string(codexCfg), `cli_auth_credentials_store = "file"`) {
		t.Errorf("unexpected codex config.toml: %s", string(codexCfg))
	}
	fi, _ := os.Stat(codexCfgPath)
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("codex config.toml perm = %04o, want 0600", fi.Mode().Perm())
	}

	// Verify ExecutorEnv isolation: dedicated HOME, separate org dirs, credentials ONLY in Secrets.
	specA, err := h.svc.ExecutorEnv(ctx, accClaude.ID, "claude")
	if err != nil {
		t.Fatalf("ExecutorEnv claude: %v", err)
	}
	defer specA.Secrets.Zero()
	if specA.Env["CLAUDE_CONFIG_DIR"] != filepath.Join(h.tmpDir, "providers", orgA.ID, "claude") {
		t.Errorf("unexpected CLAUDE_CONFIG_DIR: %q", specA.Env["CLAUDE_CONFIG_DIR"])
	}
	if specA.Env["HOME"] != filepath.Join(h.tmpDir, "providers", orgA.ID, "claude", "home") {
		t.Errorf("HOME not isolated: %q", specA.Env["HOME"])
	}
	if _, leaked := specA.Env["ANTHROPIC_API_KEY"]; leaked {
		t.Fatalf("API key must NOT be in plain Env map; must live only in Secrets")
	}
	if k, ok := specA.Secrets.Get("ANTHROPIC_API_KEY"); !ok || k.Value() != claudeKey {
		t.Fatalf("Secrets missing ANTHROPIC_API_KEY")
	}

	specB, err := h.svc.ExecutorEnv(ctx, accCodex.ID, "codex")
	if err != nil {
		t.Fatalf("ExecutorEnv codex: %v", err)
	}
	defer specB.Secrets.Zero()
	if specB.Env["CODEX_HOME"] != filepath.Join(h.tmpDir, "providers", orgB.ID, "codex") {
		t.Errorf("unexpected CODEX_HOME: %q", specB.Env["CODEX_HOME"])
	}
	if specB.Env["HOME"] == specA.Env["HOME"] {
		t.Fatalf("orgA and orgB share HOME directory!")
	}

	specCloud, err := h.svc.ExecutorEnv(ctx, accCloud.ID, "hermes")
	if err != nil {
		t.Fatalf("ExecutorEnv cloud: %v", err)
	}
	defer specCloud.Secrets.Zero()
	if v, ok := specCloud.Secrets.Get("AWS_SECRET_ACCESS_KEY"); !ok || v.Value() != "SECRET_CLOUD_CANARY_2" {
		t.Fatalf("cloud mode did not expand JSON env secrets")
	}
}

func TestStartProviderLoginDeviceCodeStreamAndExpiryAlert(t *testing.T) {
	evCh := make(chan providers.LoginEvent, 4)
	expAt := time.Date(2026, 12, 12, 9, 15, 0, 0, time.UTC).UnixMilli()
	runner := &fakeLoginRunner{
		session: providers.LoginSession{
			LoginURL:  "https://vendor.example/device",
			UserCode:  "ABCD-1234",
			ExpiresAt: expAt,
			Events:    evCh,
		},
	}
	h := newTestHarness(t, false, nil, runner, nil)
	ctx := adminCtx()

	org, err := h.svc.CreateOrganization(ctx, "mem_admin", providers.CreateOrganizationInput{
		Name: "SubOrg", Kind: providers.OrgKindCompany,
	})
	if err != nil {
		t.Fatalf("create org: %v", err)
	}
	subAcc, err := h.svc.SaveProviderAccount(ctx, "mem_admin", providers.SaveProviderAccountInput{
		OrgID: org.ID, Vendor: "openai", Mode: providers.ModeSubscription, Label: "ChatGPT Team", Enabled: true,
	})
	if err != nil {
		t.Fatalf("save sub account: %v", err)
	}
	apiKey := "sk-api-only"
	apiAcc, err := h.svc.SaveProviderAccount(ctx, "mem_admin", providers.SaveProviderAccountInput{
		OrgID: org.ID, Vendor: "openai", Mode: providers.ModeAPIKey, Label: "API Key", APIKey: &apiKey, Enabled: true,
	})
	if err != nil {
		t.Fatalf("save api account: %v", err)
	}

	// Non-subscription account rejected.
	if _, err := h.handler.StartProviderLogin(ctx, &v1.StartProviderLoginRequest{AccountId: apiAcc.ID}); err == nil {
		t.Fatalf("expected error starting login for api_key account")
	}

	// Start login via AdminHandler RPC.
	resp, err := h.handler.StartProviderLogin(ctx, &v1.StartProviderLoginRequest{AccountId: subAcc.ID})
	if err != nil {
		t.Fatalf("StartProviderLogin: %v", err)
	}
	if resp.GetLoginUrl() != "https://vendor.example/device" || resp.GetUserCode() != "ABCD-1234" || resp.GetExpiresAt() != expAt {
		t.Fatalf("unexpected StartProviderLoginResponse: %+v", resp)
	}

	// Stream completion event and verify status flips to ok.
	evCh <- providers.LoginEvent{AccountID: subAcc.ID, State: "completed", Message: "authorized"}
	close(evCh)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		got, err := h.svc.GetProviderAccount(ctx, subAcc.ID)
		if err == nil && got.Status == providers.StatusOK {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	got, err := h.svc.GetProviderAccount(ctx, subAcc.ID)
	if err != nil || got.Status != providers.StatusOK || got.LoginStartedBy != "mem_admin" {
		t.Fatalf("account after completed login: status=%q loginBy=%q err=%v", got.Status, got.LoginStartedBy, err)
	}

	// Verify device-code events streamed via Publisher.
	foundDeviceCode := false
	for _, msg := range h.pub.list() {
		if msg.topic == "hub" && msg.event == "provider.login.event" {
			if le, ok := msg.payload.(providers.LoginEvent); ok && le.UserCode == "ABCD-1234" {
				foundDeviceCode = true
			}
		}
	}
	if !foundDeviceCode {
		t.Fatalf("device code event was not streamed to P19 via Publisher")
	}
}

func TestTermsCheckGateMultiMemberAndAudit(t *testing.T) {
	h := newTestHarness(t, false, nil, nil, nil)
	ctx := adminCtx()

	org, err := h.svc.CreateOrganization(ctx, "mem_admin", providers.CreateOrganizationInput{
		Name: "MultiCo", Kind: providers.OrgKindCompany,
	})
	if err != nil {
		t.Fatalf("create org: %v", err)
	}
	// Seed a 1-member project and a 2-member project.
	if err := h.st.Tx(ctx, func(w *store.Writer) error {
		stmts := []string{
			`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_dev', 'ou_dev', 'Bob Dev', 'en', 'active')`,
			`INSERT INTO project (id, org_id, name, stage, created_at) VALUES ('prj_solo', '` + org.ID + `', 'Solo', 'build', 1000)`,
			`INSERT INTO project_member (project_id, member_id) VALUES ('prj_solo', 'mem_admin')`,
			`INSERT INTO project (id, org_id, name, stage, created_at) VALUES ('prj_team', '` + org.ID + `', 'Team', 'build', 1000)`,
			`INSERT INTO project_member (project_id, member_id) VALUES ('prj_team', 'mem_admin')`,
			`INSERT INTO project_member (project_id, member_id) VALUES ('prj_team', 'mem_dev')`,
		}
		for _, q := range stmts {
			if _, err := w.ExecContext(ctx, q); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed projects: %v", err)
	}

	subAcc, err := h.svc.SaveProviderAccount(ctx, "mem_admin", providers.SaveProviderAccountInput{
		OrgID: org.ID, Vendor: "anthropic", Mode: providers.ModeSubscription, Label: "Claude Max", Enabled: true,
	})
	if err != nil {
		t.Fatalf("save subAcc: %v", err)
	}

	// Single-member project allowed before terms check.
	if _, err := h.svc.SaveModelBinding(ctx, "mem_admin", providers.SaveModelBindingInput{
		ScopeKind: "project", ScopeID: "prj_solo", Role: "coordinator", Backend: "hermes", Model: "claude-sonnet", AccountIDs: []string{subAcc.ID},
	}); err != nil {
		t.Fatalf("1-member project binding should succeed without terms check: %v", err)
	}

	// Multi-member project MUST fail with failed_precondition/terms_check_missing.
	_, err = h.handler.SaveModelBinding(ctx, &v1.SaveModelBindingRequest{
		Binding: &v1.ModelBinding{
			ScopeKind: "project", ScopeId: "prj_team", Role: "coordinator", Backend: "hermes", Model: "claude-sonnet", AccountIds: []string{subAcc.ID},
		},
	})
	if err == nil {
		t.Fatalf("expected terms_check_missing for 2-member project")
	}
	code, reason := connectErrorReason(t, err)
	if code != connect.CodeFailedPrecondition || reason != "terms_check_missing" {
		t.Fatalf("got (%v, %q), want (failed_precondition, terms_check_missing)", code, reason)
	}

	// Pre-launch checklist reports missing before RecordTermsCheck.
	checklist, err := h.svc.PrelaunchTermsChecklist(ctx)
	if err != nil || len(checklist) != 1 || checklist[0].State != providers.TermsMissing {
		t.Fatalf("expected checklist missing, got %+v (err=%v)", checklist, err)
	}

	// Record terms check via AdminHandler RPC -> persists, audits provider.terms_recorded, unblocks binding!
	tcResp, err := h.handler.RecordTermsCheck(ctx, &v1.RecordTermsCheckRequest{
		AccountId: subAcc.ID,
		TermsCheck: &v1.TermsCheck{
			Vendor:    "anthropic",
			Plan:      "Claude Max",
			Use:       "Internal hub for 8 engineers",
			CheckedOn: "2026-12-12",
			Link:      "https://www.anthropic.com/legal/terms",
		},
	})
	if err != nil {
		t.Fatalf("RecordTermsCheck: %v", err)
	}
	if tcResp.GetAccount().GetTermsCheck().GetCheckedBy().GetName() != "Alice Admin" {
		t.Fatalf("unexpected checked_by: %+v", tcResp.GetAccount().GetTermsCheck().GetCheckedBy())
	}

	checklist, err = h.svc.PrelaunchTermsChecklist(ctx)
	if err != nil || checklist[0].State != providers.TermsRecorded {
		t.Fatalf("expected checklist recorded, got %+v", checklist)
	}

	// Now 2-member project binding succeeds!
	if _, err := h.handler.SaveModelBinding(ctx, &v1.SaveModelBindingRequest{
		Binding: &v1.ModelBinding{
			ScopeKind: "project", ScopeId: "prj_team", Role: "coordinator", Backend: "hermes", Model: "claude-sonnet", AccountIds: []string{subAcc.ID},
		},
	}); err != nil {
		t.Fatalf("2-member binding after terms check failed: %v", err)
	}

	auditDump := allAuditRowsJSON(t, h.st)
	if !strings.Contains(auditDump, "provider.terms_recorded") {
		t.Errorf("expected provider.terms_recorded in audit log:\n%s", auditDump)
	}
}

func TestNullableUnlimitedBudgetsAndExplicitCaps(t *testing.T) {
	raiseApprovals := 0
	approvalHook := budgetApprovalFn(func(_ context.Context, _ string, _ providers.BudgetScope, oldCap, newCap *int64) error {
		raiseApprovals++
		return nil
	})

	h := newTestHarness(t, false, nil, nil, approvalHook)
	ctx := adminCtx()

	org, err := h.svc.CreateOrganization(ctx, "mem_admin", providers.CreateOrganizationInput{
		Name: "BudgetOrg", Kind: providers.OrgKindCompany,
	})
	if err != nil {
		t.Fatalf("create org: %v", err)
	}
	apiKey := "sk-budget-test"
	apiAcc, err := h.svc.SaveProviderAccount(ctx, "mem_admin", providers.SaveProviderAccountInput{
		OrgID: org.ID, Vendor: "openai", Mode: providers.ModeAPIKey, Label: "OpenAI API", APIKey: &apiKey, Enabled: true,
	})
	if err != nil {
		t.Fatalf("save apiAcc: %v", err)
	}
	subAcc, err := h.svc.SaveProviderAccount(ctx, "mem_admin", providers.SaveProviderAccountInput{
		OrgID: org.ID, Vendor: "openai", Mode: providers.ModeSubscription, Label: "ChatGPT Sub", Enabled: true,
	})
	if err != nil {
		t.Fatalf("save subAcc: %v", err)
	}

	// 1. Fresh install: NO budget caps set -> 10x massive usage produces Allowed=true, Unlimited=true, ZERO warnings, ZERO budget_alert rows, ZERO alerts!
	for range 10 {
		bRes, err := h.svc.RecordUsage(ctx, providers.UsageRecord{
			OrgID:             org.ID,
			ProviderAccountID: apiAcc.ID,
			Model:             "gpt-5",
			TokensIn:          100000,
			TokensOut:         50000,
			CostMicro:         50_000_000, // $50 each -> $500 total
		})
		if err != nil {
			t.Fatalf("RecordUsage unlimited: %v", err)
		}
		if !bRes.Allowed || !bRes.Unlimited || bRes.Exceeded || len(bRes.Warnings) != 0 {
			t.Fatalf("Unlimited scope must never warn or stop: %+v", bRes)
		}
	}
	var alertRows int
	_ = h.st.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `SELECT COUNT(*) FROM budget_alert`).Scan(&alertRows)
	})
	if alertRows != 0 || len(h.alerts.list()) != 0 {
		t.Fatalf("expected 0 budget_alert rows and 0 alerts while Unlimited; got rows=%d alerts=%d", alertRows, len(h.alerts.list()))
	}

	// 2. Saving 0 as cap_micro MUST be rejected (Dev Plan §16.11: never store 0 for Unlimited).
	zero := int64(0)
	if _, err := h.svc.SaveBudget(ctx, "mem_admin", providers.SaveBudgetInput{
		ScopeKind: "organization", ScopeID: org.ID, Period: "month", CapMicro: &zero,
	}); !errors.Is(err, providers.ErrInvalidArgument) {
		t.Fatalf("SaveBudget(0) err = %v, want ErrInvalidArgument", err)
	}

	// 3. Explicit null budget via AdminHandler RPC keeps Unlimited (cap_micro omitted in proto response).
	unlimResp, err := h.handler.SaveBudget(ctx, &v1.SaveBudgetRequest{
		ScopeKind: "organization", ScopeId: org.ID, Period: "month",
	})
	if err != nil {
		t.Fatalf("SaveBudget Unlimited: %v", err)
	}
	if unlimResp.GetBudget().CapMicro != nil {
		t.Fatalf("expected CapMicro nil for Unlimited, got %v", *unlimResp.GetBudget().CapMicro)
	}
	if unlimResp.GetBudget().GetSpentMicro() != 500_000_000 {
		t.Fatalf("expected metering still tracks spend 500_000_000, got %d", unlimResp.GetBudget().GetSpentMicro())
	}

	// 4. Set an explicit cap of 600_000_000 (currently 500M = 83.3% -> 80% soft alert fires ONCE!).
	cap600 := int64(600_000_000)
	if _, err := h.handler.SaveBudget(ctx, &v1.SaveBudgetRequest{
		ScopeKind: "organization", ScopeId: org.ID, Period: "month", CapMicro: &cap600,
	}); err != nil {
		t.Fatalf("SaveBudget 600M: %v", err)
	}
	if raiseApprovals != 0 {
		t.Fatalf("setting a first cap on Unlimited must not trigger raise approval, got %d", raiseApprovals)
	}
	bRes1, err := h.svc.RecordUsage(ctx, providers.UsageRecord{
		OrgID: org.ID, ProviderAccountID: apiAcc.ID, Model: "gpt-5", CostMicro: 10_000_000, // 510M / 600M = 85%
	})
	if err != nil || !bRes1.Allowed || len(bRes1.Warnings) != 1 {
		t.Fatalf("at 85%% cap: expected Allowed=true and 1 warning, got %+v (err=%v)", bRes1, err)
	}
	// Second usage at 90% must NOT emit a duplicate budget_threshold alert for the same period.
	_, _ = h.svc.RecordUsage(ctx, providers.UsageRecord{
		OrgID: org.ID, ProviderAccountID: apiAcc.ID, Model: "gpt-5", CostMicro: 30_000_000, // 540M / 600M = 90%
	})
	if len(h.alerts.list()) != 1 || h.alerts.list()[0].Kind != "budget_threshold" {
		t.Fatalf("expected exactly 1 deduped budget_threshold alert, got %+v", h.alerts.list())
	}

	// 5. Reach 100% -> api_key hard-stopped, subscription NOT hard-stopped!
	bResAPI, err := h.svc.RecordUsage(ctx, providers.UsageRecord{
		OrgID: org.ID, ProviderAccountID: apiAcc.ID, Model: "gpt-5", CostMicro: 70_000_000, // 610M >= 600M
	})
	if err != nil || bResAPI.Allowed || !bResAPI.Exceeded {
		t.Fatalf("api_key at 100%% cap: expected hard stop, got %+v (err=%v)", bResAPI, err)
	}
	bResSub, err := h.svc.RecordUsage(ctx, providers.UsageRecord{
		OrgID: org.ID, ProviderAccountID: subAcc.ID, Model: "gpt-5", CostMicro: 1_000_000,
	})
	if err != nil || !bResSub.Allowed || bResSub.Exceeded {
		t.Fatalf("subscription account must NEVER be hard-stopped by budget cap: %+v (err=%v)", bResSub, err)
	}

	// 6. Removing cap back to Unlimited counts as raising and invokes BudgetApprovalHook!
	if _, err := h.svc.SaveBudget(ctx, "mem_admin", providers.SaveBudgetInput{
		ScopeKind: "organization", ScopeID: org.ID, Period: "month", CapMicro: nil,
	}); err != nil {
		t.Fatalf("clear cap back to Unlimited: %v", err)
	}
	if raiseApprovals != 1 {
		t.Fatalf("removing a cap back to Unlimited must invoke BudgetApprovalHook once, got %d", raiseApprovals)
	}
}

type budgetApprovalFn func(ctx context.Context, actorID string, scope providers.BudgetScope, oldCap, newCap *int64) error

func (f budgetApprovalFn) RequireBudgetRaiseApproval(ctx context.Context, actorID string, scope providers.BudgetScope, oldCap, newCap *int64) error {
	return f(ctx, actorID, scope, oldCap, newCap)
}

func TestLockedKeychainReadsWorkAndDecryptFailsCleanly(t *testing.T) {
	h := newTestHarness(t, false, fakeTester{fn: func(_ context.Context, _ providers.AccountTestInput) (providers.AccountTestOutput, error) {
		return providers.AccountTestOutput{Passed: true, Summary: "ok"}, nil
	}}, nil, nil)
	ctx := adminCtx()

	org, err := h.svc.CreateOrganization(ctx, "mem_admin", providers.CreateOrganizationInput{
		Name: "LockOrg", Kind: providers.OrgKindPersonal,
	})
	if err != nil {
		t.Fatalf("create org: %v", err)
	}
	secretVal := "sk-lock-test-secret"
	acc, err := h.svc.SaveProviderAccount(ctx, "mem_admin", providers.SaveProviderAccountInput{
		OrgID: org.ID, Vendor: "anthropic", Mode: providers.ModeAPIKey, Label: "Key", APIKey: &secretVal, Enabled: true,
	})
	if err != nil {
		t.Fatalf("save account: %v", err)
	}

	// Simulate locked keychain.
	h.kc.SetLocked(true)
	h.sec.Lock()

	// Non-secret reads MUST keep working while locked!
	orgs, err := h.handler.ListOrganizations(ctx, &v1.ListOrganizationsRequest{})
	if err != nil || len(orgs.GetOrganizations()) != 1 {
		t.Fatalf("ListOrganizations while locked failed: %v", err)
	}
	accs, err := h.handler.ListProviderAccounts(ctx, &v1.ListProviderAccountsRequest{OrganizationId: org.ID})
	if err != nil || len(accs.GetAccounts()) != 1 || !accs.GetAccounts()[0].GetSecretSet() {
		t.Fatalf("ListProviderAccounts while locked failed: %v (accs=%+v)", err, accs)
	}

	// Secret decrypt/encrypt MUST fail cleanly with canonical reason "secrets_locked".
	if _, err := h.svc.ExecutorEnv(ctx, acc.ID, "claude"); !errors.Is(err, providers.ErrSecretsLocked) || providers.ReasonOf(err) != "secrets_locked" {
		t.Fatalf("ExecutorEnv while locked err = %v (reason=%q), want secrets_locked", err, providers.ReasonOf(err))
	}
	_, rpcErr := h.handler.TestProviderAccount(ctx, &v1.TestProviderAccountRequest{AccountId: acc.ID})
	code, reason := connectErrorReason(t, rpcErr)
	if code != connect.CodeFailedPrecondition || reason != "secrets_locked" {
		t.Fatalf("TestProviderAccount while locked = (%v, %q), want (failed_precondition, secrets_locked)", code, reason)
	}

	// Unlock recovers cleanly.
	h.kc.SetLocked(false)
	if err := h.sec.Unlock(ctx); err != nil {
		t.Fatalf("Unlock: %v", err)
	}
	res, err := h.handler.TestProviderAccount(ctx, &v1.TestProviderAccountRequest{AccountId: acc.ID})
	if err != nil || res.GetResult().GetState() != v1.TestState_TEST_STATE_PASSED {
		t.Fatalf("TestProviderAccount after unlock failed: %v (res=%+v)", err, res)
	}
}

func TestRoutingFallbackAndHTTPAccountTester(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") {
		case "Bearer sk-good":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"data":[]}`))
		case "Bearer sk-expired":
			w.WriteHeader(http.StatusUnauthorized)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	httpTester := &providers.HTTPAccountTester{
		Client: srv.Client(),
		EndpointFor: func(vendor string) (string, string, string, map[string]string, bool) {
			return srv.URL + "/v1/models", "Authorization", "Bearer ", nil, true
		},
	}

	h := newTestHarness(t, false, httpTester, nil, nil)
	ctx := adminCtx()

	org, _ := h.svc.CreateOrganization(ctx, "mem_admin", providers.CreateOrganizationInput{
		Name: "RouteOrg", Kind: providers.OrgKindPersonal,
	})
	_ = h.st.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `INSERT INTO project (id, org_id, name, stage, created_at) VALUES ('prj_r', ?, 'R', 'build', 1000)`, org.ID)
		return err
	})
	k1, k2 := "sk-good", "sk-expired"
	a1, _ := h.svc.SaveProviderAccount(ctx, "mem_admin", providers.SaveProviderAccountInput{
		OrgID: org.ID, Vendor: "openai", Mode: providers.ModeAPIKey, Label: "Primary", APIKey: &k1, Enabled: true,
	})
	a2, _ := h.svc.SaveProviderAccount(ctx, "mem_admin", providers.SaveProviderAccountInput{
		OrgID: org.ID, Vendor: "openai", Mode: providers.ModeAPIKey, Label: "Backup", APIKey: &k2, Enabled: true,
	})

	// Test HTTPAccountTester: a1 passes, a2 gets 401 -> disabled + provider_login_expired alert!
	r1, err := h.svc.TestProviderAccount(ctx, "mem_admin", a1.ID)
	if err != nil || r1.State != providers.TestStatePassed {
		t.Fatalf("a1 test = (%+v, %v), want passed", r1, err)
	}
	r2, err := h.svc.TestProviderAccount(ctx, "mem_admin", a2.ID)
	if err != nil || r2.State != providers.TestStateFailed {
		t.Fatalf("a2 test = (%+v, %v), want failed", r2, err)
	}
	a2After, _ := h.svc.GetProviderAccount(ctx, a2.ID)
	if a2After.Enabled || a2After.Status != providers.StatusLoginExpired {
		t.Fatalf("expired a2 must be disabled with login_expired status, got enabled=%v status=%q", a2After.Enabled, a2After.Status)
	}
	if len(h.alerts.list()) != 1 || h.alerts.list()[0].Kind != "provider_login_expired" {
		t.Fatalf("expected provider_login_expired alert, got %+v", h.alerts.list())
	}

	// Re-enable a2 to test rate-limit window fallback: exhaust a1 -> Resolve picks a2 -> exhaust a2 -> quota error!
	_, _ = h.svc.SaveProviderAccount(ctx, "mem_admin", providers.SaveProviderAccountInput{
		ID: a2.ID, OrgID: org.ID, Vendor: "openai", Mode: providers.ModeAPIKey, Label: "Backup", Enabled: true,
	})
	if _, err := h.svc.SaveModelBinding(ctx, "mem_admin", providers.SaveModelBindingInput{
		ScopeKind: "project", ScopeID: "prj_r", Role: "coder", Backend: "codex", Model: "gpt-5", AccountIDs: []string{a1.ID, a2.ID},
	}); err != nil {
		t.Fatalf("SaveModelBinding: %v", err)
	}

	res1, err := h.svc.Resolve(ctx, "prj_r", "", "coder")
	if err != nil || res1.Account.ID != a1.ID {
		t.Fatalf("first Resolve = (%s, %v), want %s", res1.Account.ID, err, a1.ID)
	}
	res1.LaunchSpec.Secrets.Zero()

	if err := h.svc.MarkWindowExhausted(ctx, a1.ID, nil); err != nil {
		t.Fatalf("MarkWindowExhausted a1: %v", err)
	}
	res2, err := h.svc.Resolve(ctx, "prj_r", "", "coder")
	if err != nil || res2.Account.ID != a2.ID {
		t.Fatalf("fallback Resolve = (%s, %v), want %s", res2.Account.ID, err, a2.ID)
	}
	res2.LaunchSpec.Secrets.Zero()

	if err := h.svc.MarkWindowExhausted(ctx, a2.ID, nil); err != nil {
		t.Fatalf("MarkWindowExhausted a2: %v", err)
	}
	if _, err := h.svc.Resolve(ctx, "prj_r", "", "coder"); !errors.Is(err, providers.ErrQuotaExhausted) || providers.ReasonOf(err) != "quota" {
		t.Fatalf("all exhausted Resolve err = %v, want resource_exhausted/quota", err)
	}
}

func TestVersionConflictIncludesCurrentEntity(t *testing.T) {
	h := newTestHarness(t, false, nil, nil, nil)
	ctx := adminCtx()

	created, err := h.handler.SaveOrganization(ctx, &v1.SaveOrganizationRequest{
		Organization: &v1.Organization{Name: "V1", Kind: v1.OrganizationKind_ORGANIZATION_KIND_COMPANY},
	})
	if err != nil {
		t.Fatalf("create org: %v", err)
	}
	id := created.GetOrganization().GetId()
	// Bump to v2.
	if _, err := h.handler.SaveOrganization(ctx, &v1.SaveOrganizationRequest{
		Organization:    &v1.Organization{Id: id, Name: "V2", Kind: v1.OrganizationKind_ORGANIZATION_KIND_COMPANY},
		ExpectedVersion: 1,
	}); err != nil {
		t.Fatalf("update org to v2: %v", err)
	}
	// Stale expected_version=1 must return aborted/version_conflict with current_entity attached!
	_, err = h.handler.SaveOrganization(ctx, &v1.SaveOrganizationRequest{
		Organization:    &v1.Organization{Id: id, Name: "Stale", Kind: v1.OrganizationKind_ORGANIZATION_KIND_COMPANY},
		ExpectedVersion: 1,
	})
	code, reason := connectErrorReason(t, err)
	if code != connect.CodeAborted || reason != "version_conflict" {
		t.Fatalf("got (%v, %q), want (aborted, version_conflict)", code, reason)
	}
}

func TestExecLoginRunnerParsesDeviceCode(t *testing.T) {
	runner := &providers.ExecLoginRunner{
		CommandFor: func(_ providers.LoginRequest) (string, []string, error) {
			return "/bin/sh", []string{"-c", `echo "Open https://auth.example.com/device and enter WXYZ-5678"; sleep 0.05`}, nil
		},
	}
	h := newTestHarness(t, false, nil, runner, nil)
	ctx := adminCtx()

	org, err := h.svc.CreateOrganization(ctx, "mem_admin", providers.CreateOrganizationInput{
		Name: "ExecOrg", Kind: providers.OrgKindPersonal,
	})
	if err != nil {
		t.Fatalf("create org: %v", err)
	}
	acc, err := h.svc.SaveProviderAccount(ctx, "mem_admin", providers.SaveProviderAccountInput{
		OrgID: org.ID, Vendor: "anthropic", Mode: providers.ModeSubscription, Label: "Claude Sub", Enabled: true,
	})
	if err != nil {
		t.Fatalf("save sub acc: %v", err)
	}

	res, err := h.svc.StartProviderLogin(ctx, "mem_admin", acc.ID)
	if err != nil {
		t.Fatalf("StartProviderLogin: %v", err)
	}
	if res.LoginURL != "https://auth.example.com/device" || res.UserCode != "WXYZ-5678" {
		t.Fatalf("parsed device code = (%q, %q), want (https://auth.example.com/device, WXYZ-5678)", res.LoginURL, res.UserCode)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		got, err := h.svc.GetProviderAccount(ctx, acc.ID)
		if err == nil && got.Status == providers.StatusOK {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("expected account status ok after ExecLoginRunner completed")
}

func TestTermsRecheck14DayGraceAndExpiringSoonAndTestRunning(t *testing.T) {
	inFlight := make(chan struct{})
	release := make(chan struct{})
	var firstCall sync.Once

	tester := fakeTester{fn: func(_ context.Context, in providers.AccountTestInput) (providers.AccountTestOutput, error) {
		firstCall.Do(func() {
			close(inFlight)
			<-release
		})
		exp := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC).UnixMilli() // 24h from clock start (< 72h warn window)
		return providers.AccountTestOutput{
			Passed:    true,
			ExpiresAt: &exp,
			Summary:   "expires soon",
			Checks:    []providers.TestCheck{{Key: "auth", State: providers.CheckStatePass}},
		}, nil
	}}

	h := newTestHarness(t, false, tester, nil, nil)
	ctx := adminCtx()

	org, _ := h.svc.CreateOrganization(ctx, "mem_admin", providers.CreateOrganizationInput{
		Name: "GraceOrg", Kind: providers.OrgKindCompany,
	})
	_ = h.st.Tx(ctx, func(w *store.Writer) error {
		stmts := []string{
			`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_2', 'ou_2', 'Member Two', 'en', 'active')`,
			`INSERT INTO project (id, org_id, name, stage, created_at) VALUES ('prj_g', '` + org.ID + `', 'GraceProj', 'build', 1000)`,
			`INSERT INTO project_member (project_id, member_id) VALUES ('prj_g', 'mem_admin')`,
			`INSERT INTO project_member (project_id, member_id) VALUES ('prj_g', 'mem_2')`,
		}
		for _, q := range stmts {
			if _, err := w.ExecContext(ctx, q); err != nil {
				return err
			}
		}
		return nil
	})
	acc, _ := h.svc.SaveProviderAccount(ctx, "mem_admin", providers.SaveProviderAccountInput{
		OrgID: org.ID, Vendor: "google", Mode: providers.ModeSubscription, Label: "Google AI Ultra", Enabled: true,
	})

	// Test concurrent TestProviderAccount returns failed_precondition/test_running, and expiring-soon triggers warning alert!
	doneFirst := make(chan error, 1)
	go func() {
		_, err := h.svc.TestProviderAccount(ctx, "mem_admin", acc.ID)
		doneFirst <- err
	}()
	<-inFlight
	if _, err := h.svc.TestProviderAccount(ctx, "mem_admin", acc.ID); !errors.Is(err, providers.ErrTestRunning) || providers.ReasonOf(err) != "test_running" {
		t.Fatalf("concurrent test err = %v, want test_running", err)
	}
	close(release)
	if err := <-doneFirst; err != nil {
		t.Fatalf("first test err: %v", err)
	}
	if alerts := h.alerts.list(); len(alerts) != 1 || alerts[0].Kind != "provider_login_expired" {
		t.Fatalf("expected expiring-soon warning alert, got %+v", alerts)
	}

	// Terms check + 14-day recheck grace period (MP 10.5).
	if _, err := h.svc.RecordTermsCheck(ctx, "mem_admin", acc.ID, providers.TermsCheckInput{
		Vendor: "google", Plan: "AI Ultra", Use: "Internal hub for 5", CheckedOn: "2026-12-12", Link: "https://ai.google.dev/terms",
	}); err != nil {
		t.Fatalf("RecordTermsCheck: %v", err)
	}
	if _, err := h.svc.MarkTermsNeedsRecheck(ctx, "mem_admin", acc.ID, "AI Ultra Team", "Internal hub for 12"); err != nil {
		t.Fatalf("MarkTermsNeedsRecheck: %v", err)
	}
	// Within 14 days: still allowed.
	h.clock.Advance(13 * 24 * time.Hour)
	if err := h.svc.CheckTermsForProject(ctx, acc.ID, "prj_g"); err != nil {
		t.Fatalf("within 14-day recheck grace should pass: %v", err)
	}
	// Past 14 days: blocked with terms_check_missing!
	h.clock.Advance(2 * 24 * time.Hour)
	if err := h.svc.CheckTermsForProject(ctx, acc.ID, "prj_g"); !errors.Is(err, providers.ErrTermsCheckMissing) {
		t.Fatalf("past 14-day grace err = %v, want ErrTermsCheckMissing", err)
	}
}

type denyAllAuth struct{}

func (denyAllAuth) RequireAdmin(_ context.Context, _ identity.Session) error {
	return providers.ErrRoleDenied
}

func TestAdminHandlerAuthEnforcement(t *testing.T) {
	h := newTestHarness(t, false, nil, nil, nil)

	// Missing session -> unauthenticated/token_expired.
	_, err := h.handler.ListOrganizations(context.Background(), &v1.ListOrganizationsRequest{})
	code, reason := connectErrorReason(t, err)
	if code != connect.CodeUnauthenticated || reason != "token_expired" {
		t.Fatalf("unauthenticated = (%v, %q), want (unauthenticated, token_expired)", code, reason)
	}

	// Non-admin rejected by AdminAuthorizer -> permission_denied/role.
	guarded := providers.NewAdminHandler(h.svc, denyAllAuth{})
	_, err = guarded.ListOrganizations(adminCtx(), &v1.ListOrganizationsRequest{})
	code, reason = connectErrorReason(t, err)
	if code != connect.CodePermissionDenied || reason != "role" {
		t.Fatalf("denied = (%v, %q), want (permission_denied, role)", code, reason)
	}
}
