package release_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/alerts"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/onduty"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/release"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/signer"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
	"github.com/CodeByVoid/guildhall/backend/internal/twoperson"
)

const (
	canaryASCKeyPEM   = "-----BEGIN PRIVATE KEY-----\nCANARY_ASC_KEY_BODY_9988776655\n-----END PRIVATE KEY-----"
	canaryPlayKeyJSON = `{"type":"service_account","private_key":"-----BEGIN PRIVATE KEY-----\nCANARY_PLAY_KEY_11223344\n-----END PRIVATE KEY-----"}`
)

// ---------- Test Fakes (External Store APIs Only; All Hub Subsystems Are Real) ----------

type fakeCredentialProvider struct {
	ascPEM   string
	playJSON string
}

func (p *fakeCredentialProvider) LoadAppleASC(_ context.Context, _, _ string) (*release.EphemeralCredential, error) {
	return &release.EphemeralCredential{
		ASCKeyID:      "KEY1234567",
		ASCIssuerID:   "00000000-0000-0000-0000-000000000001",
		ASCPrivateKey: secrets.NewSecret(p.ascPEM),
	}, nil
}

func (p *fakeCredentialProvider) LoadPlayServiceAccount(_ context.Context, _, _ string) (*release.EphemeralCredential, error) {
	return &release.EphemeralCredential{
		PlayServiceJSON: secrets.NewSecret(p.playJSON),
	}, nil
}

type fakeASCClient struct {
	mu           sync.Mutex
	uploads      []release.AppleUploadRequest
	uploadedKeys map[string]string // "bundle:build" -> buildID
	uploadErr    error
	onUpload     func(ctx context.Context, req release.AppleUploadRequest) error
}

func newFakeASCClient() *fakeASCClient {
	return &fakeASCClient{
		uploadedKeys: make(map[string]string),
	}
}

func (f *fakeASCClient) UploadBuild(ctx context.Context, req release.AppleUploadRequest) (release.AppleUploadResult, error) {
	f.mu.Lock()
	f.uploads = append(f.uploads, req)
	cb := f.onUpload
	errVal := f.uploadErr
	f.mu.Unlock()

	if cb != nil {
		if err := cb(ctx, req); err != nil {
			return release.AppleUploadResult{}, err
		}
	}
	if errVal != nil {
		return release.AppleUploadResult{}, errVal
	}

	key := fmt.Sprintf("%s:%d", req.BundleID, req.BuildNumber)
	buildID := fmt.Sprintf("asc_bld_%d", req.BuildNumber)
	f.mu.Lock()
	f.uploadedKeys[key] = buildID
	f.mu.Unlock()
	return release.AppleUploadResult{
		DeliveryID: fmt.Sprintf("del_%d", req.BuildNumber),
		BuildID:    buildID,
		Summary:    fmt.Sprintf("uploaded %s build %d to %s", req.BundleID, req.BuildNumber, req.Channel),
	}, nil
}

func (f *fakeASCClient) LookupBuild(_ context.Context, req release.AppleBuildLookupRequest) (release.AppleBuildLookupResult, error) {
	key := fmt.Sprintf("%s:%d", req.BundleID, req.BuildNumber)
	f.mu.Lock()
	buildID, ok := f.uploadedKeys[key]
	f.mu.Unlock()
	if !ok {
		return release.AppleBuildLookupResult{Found: false, Summary: "build not found in App Store Connect"}, nil
	}
	return release.AppleBuildLookupResult{
		Found:   true,
		BuildID: buildID,
		Summary: fmt.Sprintf("Build %d (%s) confirmed in App Store Connect", req.BuildNumber, buildID),
	}, nil
}

func (f *fakeASCClient) UploadCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.uploads)
}

type fakeNotaryRunner struct {
	mu      sync.Mutex
	calls   []release.NotaryRequest
	stapled map[string]string
	err     error
}

func newFakeNotaryRunner() *fakeNotaryRunner {
	return &fakeNotaryRunner{stapled: make(map[string]string)}
}

func (f *fakeNotaryRunner) SubmitAndStaple(_ context.Context, req release.NotaryRequest) (release.NotaryResult, error) {
	f.mu.Lock()
	f.calls = append(f.calls, req)
	errVal := f.err
	f.mu.Unlock()
	if errVal != nil {
		return release.NotaryResult{}, errVal
	}
	subID := fmt.Sprintf("notary_sub_%d", req.BuildNumber)
	f.mu.Lock()
	f.stapled[fmt.Sprintf("%s:%d", req.BundleID, req.BuildNumber)] = subID
	f.mu.Unlock()
	return release.NotaryResult{
		SubmissionID: subID,
		Status:       "Accepted",
		Stapled:      req.Staple,
		Summary:      fmt.Sprintf("notarized %s build %d (%s)", req.BundleID, req.BuildNumber, subID),
	}, nil
}

func (f *fakeNotaryRunner) CheckSubmission(_ context.Context, req release.NotaryRequest) (outbox.CheckResult, error) {
	f.mu.Lock()
	subID, ok := f.stapled[fmt.Sprintf("%s:%d", req.BundleID, req.BuildNumber)]
	f.mu.Unlock()
	return outbox.CheckResult{
		Found:   ok,
		Summary: fmt.Sprintf("notary submission %s found=%t", subID, ok),
	}, nil
}

// fakePlaySupplyClient wraps testkit.FakeAndroidPublisher over real HTTP so tests prove
// zero Play API traffic when distribution.android.play_internal=false and real edit calls when true.
type fakePlaySupplyClient struct {
	api      *testkit.FakeAndroidPublisher
	client   *http.Client
	mu       sync.Mutex
	uploads  []release.PlayUploadRequest
	versions map[string]bool // "pkg:track:code"
}

func newFakePlaySupplyClient(api *testkit.FakeAndroidPublisher) *fakePlaySupplyClient {
	return &fakePlaySupplyClient{
		api:      api,
		client:   &http.Client{Timeout: 5 * time.Second},
		versions: make(map[string]bool),
	}
}

func (f *fakePlaySupplyClient) Upload(ctx context.Context, req release.PlayUploadRequest) (release.PlayUploadResult, error) {
	// Exercise real HTTP edit creation against testkit.FakeAndroidPublisher.
	editURL := fmt.Sprintf("%s/androidpublisher/v3/applications/%s/edits", f.api.URL(), req.PackageName)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, editURL, bytes.NewReader([]byte(`{}`)))
	if err != nil {
		return release.PlayUploadResult{}, err
	}
	httpReq.Header.Set("Authorization", "Bearer fake_play_oauth_token")
	resp, err := f.client.Do(httpReq)
	if err != nil {
		return release.PlayUploadResult{}, err
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode >= 400 {
		return release.PlayUploadResult{}, &outbox.HTTPStatusError{StatusCode: resp.StatusCode, Body: string(body)}
	}
	var editResp struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(body, &editResp)

	f.mu.Lock()
	f.uploads = append(f.uploads, req)
	f.versions[fmt.Sprintf("%s:%s:%d", req.PackageName, req.Track, req.VersionCode)] = true
	f.mu.Unlock()

	return release.PlayUploadResult{
		EditID:      editResp.ID,
		Track:       req.Track,
		VersionCode: req.VersionCode,
		Summary:     fmt.Sprintf("fastlane supply uploaded %s v%d to %s (edit=%s)", req.PackageName, req.VersionCode, req.Track, editResp.ID),
	}, nil
}

func (f *fakePlaySupplyClient) LookupVersion(_ context.Context, req release.PlayLookupRequest) (release.PlayLookupResult, error) {
	f.mu.Lock()
	ok := f.versions[fmt.Sprintf("%s:%s:%d", req.PackageName, req.Track, req.VersionCode)]
	f.mu.Unlock()
	return release.PlayLookupResult{
		Found:   ok,
		Summary: fmt.Sprintf("play %s track=%s versionCode=%d found=%t", req.PackageName, req.Track, req.VersionCode, ok),
	}, nil
}

func (f *fakePlaySupplyClient) UploadCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.uploads)
}

// ---------- Full Real-Subsystem Test Harness ----------

type wp121Env struct {
	t           *testing.T
	ctx         context.Context
	dir         string
	dbPath      string
	devinfoDir  string
	appRepoDir  string
	clock       *testkit.FakeClock
	schedClock  *scheduler.FakeClock
	store       *store.Store
	blobs       *blob.Store
	audit       *audit.Log
	policy      *policy.Engine
	settings    *settings.Registry
	buildq      *buildq.Queue
	outboxReg   *outbox.Registry
	outbox      *outbox.Engine
	twoPerson   *twoperson.Manager
	onduty      *onduty.Service
	alerts      *alerts.Service
	scheduler   *scheduler.Scheduler
	winSvc      *signer.WindowsSigningService
	fakeFeishu  *testkit.FakeFeishu
	feishuConn  *feishu.Connector
	fakePlayAPI *testkit.FakeAndroidPublisher
	ascClient   *fakeASCClient
	notary      *fakeNotaryRunner
	playClient  *fakePlaySupplyClient
	devinfoSrc  *release.LocalDirDevinfoSource
	svc         *release.Service
}

type envOpts struct {
	startTime   time.Time
	soloMode    bool // when true, mem_rm1 is BOTH sole release_manager AND hub owner (no second RM)
	appleConf   string
	playConf    string
	feishuGroup string
}

type testPolicyRoleChecker struct {
	pol *policy.Engine
}

func (c testPolicyRoleChecker) HasRole(ctx context.Context, memberID string, want identity.Role, scope string) (bool, error) {
	actor, err := c.pol.LoadActor(ctx, memberID)
	if err != nil {
		return false, err
	}
	if actor.EffectiveStatus() != policy.MemberStatusActive {
		return false, nil
	}
	for _, g := range actor.Roles {
		if g.Role == want && (g.Scope == identity.ScopeAll || g.Scope == scope) {
			return true, nil
		}
	}
	return false, nil
}

func (c testPolicyRoleChecker) RolesOf(ctx context.Context, memberID string) ([]identity.RoleGrant, error) {
	actor, err := c.pol.LoadActor(ctx, memberID)
	if err != nil {
		return nil, err
	}
	return actor.Roles, nil
}

type testSettingsRoleResolver struct {
	pol *policy.Engine
}

func (r testSettingsRoleResolver) RolesOf(ctx context.Context, memberID string) ([]identity.RoleGrant, error) {
	actor, err := r.pol.LoadActor(ctx, memberID)
	if err != nil {
		return nil, err
	}
	return actor.Roles, nil
}

func newWP121Env(t *testing.T, opts envOpts) *wp121Env {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "guild.db")
	start := opts.startTime
	if start.IsZero() {
		start = time.Date(2027, 1, 1, 6, 0, 0, 0, time.UTC)
	}
	clk := testkit.NewClock(start)
	schedClk := scheduler.NewFakeClock(start)

	st, err := store.Open(ctx, store.Options{
		Path:           dbPath,
		CacheSizeBytes: 8 << 20,
		BatchWindow:    2 * time.Millisecond,
		Now:            clk.Now,
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	blobs, err := blob.Open(st, blob.Config{
		Root: filepath.Join(dir, "blobs"),
		Now:  clk.Now,
	})
	if err != nil {
		t.Fatalf("blob.Open: %v", err)
	}

	aud, err := audit.Open(st, audit.Options{
		Dir:          filepath.Join(dir, "audit"),
		SegmentFsync: -1,
		Now:          clk.Now,
	})
	if err != nil {
		t.Fatalf("audit.Open: %v", err)
	}
	t.Cleanup(func() { _ = aud.Close() })

	pol, err := policy.New(ctx, policy.Options{
		Store: st,
		Now:   clk.Now,
	})
	if err != nil {
		t.Fatalf("policy.New: %v", err)
	}

	// Seed organization, project, thread, members, roles, hub_owner, and developer_account rows.
	nowMs := clk.UnixMilli()
	appleStatus := opts.appleConf
	if appleStatus == "" {
		appleStatus = "confirmed"
	}
	playStatus := opts.playConf
	if playStatus == "" {
		playStatus = "configured"
	}

	err = st.Tx(ctx, func(w *store.Writer) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT INTO organization (id, name, kind, created_at) VALUES ('org_1', 'Guild Hall Org', 'company', ?)`, []any{nowMs}},
			{`INSERT INTO project (id, org_id, name, stage, created_at) VALUES ('prj_1', 'org_1', 'Guild Hall', 'build', ?)`, []any{nowMs}},
			{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, created_at, updated_at) VALUES ('thr_rel1', 'prj_1', 'shared', 'mem_lead', 'Release v1.2.0', 'idle', ?, ?)`, []any{nowMs, nowMs}},
			{`INSERT INTO member (id, feishu_open_id, name, language, github_login, status, version) VALUES ('mem_lead', 'ou_lead', 'Lead Lin', 'en', 'leadlin', 'active', 1)`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, github_login, status, version) VALUES ('mem_rm1', 'ou_rm1', 'RM One', 'en', 'rmone', 'active', 1)`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, github_login, status, version) VALUES ('mem_onduty', 'ou_onduty', 'OnDuty Wu', 'en', 'ondutywu', 'active', 1)`, nil},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_lead', 'lead', 'project:prj_1', 'seed', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_rm1', 'release_manager', 'all', 'seed', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_onduty', 'member', 'all', 'seed', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO project_member (project_id, member_id) VALUES ('prj_1', 'mem_lead')`, nil},
			{`INSERT INTO project_member (project_id, member_id) VALUES ('prj_1', 'mem_rm1')`, nil},
			{`INSERT INTO developer_account (id, platform, account_key, fields_json, status, confirmed_by, confirmed_at, updated_at)
			  VALUES ('dva_apple', 'apple', 'TEAM123456', '{"team_id":"TEAM123456","team_name":"Guild Hall Team","program_renewal":"2028-06-01"}', ?, 'mem_rm1', ?, ?)`,
				[]any{appleStatus, nowMs, nowMs}},
			{`INSERT INTO developer_account (id, platform, account_key, fields_json, status, updated_at)
			  VALUES ('dva_play', 'google_play', '1234567890', '{"developer_account_id":"1234567890","play_account":"main"}', ?, ?)`,
				[]any{playStatus, nowMs}},
		}
		if opts.soloMode {
			stmts = append(stmts,
				struct {
					q    string
					args []any
				}{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_rm1', 'super_admin', 'all', 'seed', ?, 'solo')`, []any{nowMs}},
				struct {
					q    string
					args []any
				}{`INSERT INTO hub_owner (id, member_id, since) VALUES (1, 'mem_rm1', ?)`, []any{nowMs}},
			)
		} else {
			stmts = append(stmts,
				struct {
					q    string
					args []any
				}{`INSERT INTO member (id, feishu_open_id, name, language, github_login, status, version) VALUES ('mem_rm2', 'ou_rm2', 'RM Two', 'en', 'rmtwo', 'active', 1)`, nil},
				struct {
					q    string
					args []any
				}{`INSERT INTO member (id, feishu_open_id, name, language, github_login, status, version) VALUES ('mem_owner', 'ou_owner', 'Owner Wei', 'en', 'ownerwei', 'active', 1)`, nil},
				struct {
					q    string
					args []any
				}{`INSERT INTO member (id, feishu_open_id, name, language, github_login, status, version) VALUES ('mem_admin', 'ou_admin', 'Admin Chen', 'en', 'adminchen', 'active', 1)`, nil},
				struct {
					q    string
					args []any
				}{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_rm2', 'release_manager', 'all', 'seed', ?, 'seed')`, []any{nowMs}},
				struct {
					q    string
					args []any
				}{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_owner', 'super_admin', 'all', 'seed', ?, 'seed')`, []any{nowMs}},
				struct {
					q    string
					args []any
				}{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_admin', 'admin', 'all', 'seed', ?, 'seed')`, []any{nowMs}},
				struct {
					q    string
					args []any
				}{`INSERT INTO hub_owner (id, member_id, since) VALUES (1, 'mem_owner', ?)`, []any{nowMs}},
			)
		}
		for _, s := range stmts {
			if _, err := w.ExecContext(ctx, s.q, s.args...); err != nil {
				return fmt.Errorf("seed %q: %w", s.q, err)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed db: %v", err)
	}

	settingsReg, err := settings.New(st, settings.Options{
		AuditLog: aud,
		Roles:    testSettingsRoleResolver{pol: pol},
		Now:      clk.Now,
		PlayAccountCheck: func(context.Context) (bool, error) {
			return true, nil
		},
	})
	if err != nil {
		t.Fatalf("settings.New: %v", err)
	}

	ff := testkit.NewFakeFeishu("cli_wp121", "sec_wp121", clk.Now)
	t.Cleanup(ff.Close)
	for _, u := range []testkit.FeishuUser{
		{OpenID: "ou_lead", Name: "Lead Lin", Locale: "en"},
		{OpenID: "ou_rm1", Name: "RM One", Locale: "en"},
		{OpenID: "ou_rm2", Name: "RM Two", Locale: "en"},
		{OpenID: "ou_owner", Name: "Owner Wei", Locale: "en"},
		{OpenID: "ou_admin", Name: "Admin Chen", Locale: "en"},
		{OpenID: "ou_onduty", Name: "OnDuty Wu", Locale: "en"},
	} {
		ff.AddUser(u)
	}
	feishuGroup := opts.feishuGroup
	if feishuGroup == "" {
		feishuGroup = "oc_release_managers"
	}
	ff.AddChat(feishuGroup, "Release Managers")

	feishuLinks := feishu.DeepLinkConfig{NativeScheme: "guildhall", H5BaseURL: "https://hub.example.ts.net"}
	feishuConn, err := feishu.NewConnector(feishu.ConnectorConfig{
		APIBase:         ff.URL(),
		AppID:           ff.AppID(),
		AppSecret:       secrets.NewSecret(ff.AppSecret()),
		DeepLinks:       feishuLinks,
		CardMinInterval: time.Millisecond,
		Now:             clk.Now,
	}, feishu.ConnectorDeps{
		Audit: feishu.NewAuditSink(aud),
	})
	if err != nil {
		t.Fatalf("feishu.NewConnector: %v", err)
	}
	t.Cleanup(feishuConn.Close)

	odSvc, err := onduty.New(st, onduty.Config{HubLocation: time.UTC}, onduty.Deps{
		Roles: onduty.NewPolicyRoleChecker(pol),
		Audit: onduty.NewAuditLogSink(aud),
		Now:   clk.Now,
	})
	if err != nil {
		t.Fatalf("onduty.New: %v", err)
	}
	// Seed an active on-duty slot for mem_onduty spanning the entire test window.
	err = st.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `
			INSERT INTO on_duty_roster (id, name, timezone, rotation, handoff_time, rotation_json, enabled, version)
			VALUES ('odr_1', 'Primary', 'UTC', 'custom', '09:00', '{}', 1, 1)`); err != nil {
			return err
		}
		_, err := w.ExecContext(ctx, `
			INSERT INTO on_duty_slot (id, roster_id, member_id, kind, starts_at, ends_at)
			VALUES ('ods_1', 'odr_1', 'mem_onduty', 'primary', ?, ?)`,
			start.Add(-24*time.Hour).UTC().UnixMilli(),
			start.Add(365*24*time.Hour).UTC().UnixMilli())
		return err
	})
	if err != nil {
		t.Fatalf("seed on-duty slot: %v", err)
	}

	alertsSvc, err := alerts.New(st, alerts.Config{DeepLinks: feishuLinks}, alerts.Deps{
		OnDuty: alerts.NewOnDutyReader(odSvc),
		Roles:  alerts.NewPolicyRoleDirectory(pol),
		Audit:  alerts.NewAuditLogSink(aud),
		Feishu: alerts.NewFeishuClientDelivery(feishuConn.Client, feishuConn.Throttler, feishuLinks),
		Now:    clk.Now,
	})
	if err != nil {
		t.Fatalf("alerts.New: %v", err)
	}

	outboxReg := outbox.DefaultRegistry()
	if err := feishuConn.RegisterOutboxExecutors(outboxReg); err != nil {
		t.Fatalf("feishu.RegisterOutboxExecutors: %v", err)
	}
	outboxEng, err := outbox.New(st, outbox.Config{
		Caps:      limits.For(limits.Lean, limits.DiskNormal),
		Registry:  outboxReg,
		BlobStore: blobs,
		Audit:     outbox.NewAuditSink(aud),
		Now:       clk.Now,
	})
	if err != nil {
		t.Fatalf("outbox.New: %v", err)
	}

	bq, err := buildq.New(ctx, buildq.Config{
		Caps:          limits.For(limits.Lean, limits.DiskNormal),
		BootID:        "boot_wp121",
		LogDir:        filepath.Join(dir, "buildlogs"),
		AllowAllKinds: true,
	}, buildq.Deps{
		Store: st,
		Blobs: blobs,
		Audit: buildq.AuditLogAdapter{Log: aud},
		Roles: testPolicyRoleChecker{pol: pol},
		Now:   clk.Now,
	})
	if err != nil {
		t.Fatalf("buildq.New: %v", err)
	}
	t.Cleanup(func() { _ = bq.Close() })

	tpMgr, err := twoperson.New(st, pol, twoperson.Options{
		Now: clk.Now,
	})
	if err != nil {
		t.Fatalf("twoperson.New: %v", err)
	}

	winSvc, err := signer.NewWindowsSigningService(signer.WindowsSigningServiceOptions{
		Store:    st,
		Audit:    aud,
		Settings: settingsReg,
		Roles:    testPolicyRoleChecker{pol: pol},
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("signer.NewWindowsSigningService: %v", err)
	}

	sched, err := scheduler.New(scheduler.Config{
		Store:    st,
		BootID:   "boot_wp121",
		Caps:     limits.For(limits.Lean, limits.DiskNormal),
		Location: time.UTC,
		Clock:    schedClk,
	})
	if err != nil {
		t.Fatalf("scheduler.New: %v", err)
	}

	// Build minimal valid devinfo + app-repo fixtures on disk.
	devinfoDir := filepath.Join(dir, "devinfo")
	appRepoDir := filepath.Join(dir, "apprepo")
	writeFixtureDevinfoAndAppRepo(t, devinfoDir, appRepoDir)

	devinfoSrc := &release.LocalDirDevinfoSource{
		Dir:       devinfoDir,
		CommitSHA: "abcdef0123456789abcdef0123456789abcdef01",
	}

	fakePlayAPI := testkit.NewFakeAndroidPublisher()
	t.Cleanup(fakePlayAPI.Close)

	ascClient := newFakeASCClient()
	notary := newFakeNotaryRunner()
	playClient := newFakePlaySupplyClient(fakePlayAPI)

	svc, err := release.NewService(release.Config{
		Store:                st,
		BuildQueue:           bq,
		Outbox:               outboxEng,
		Policy:               pol,
		TwoPerson:            tpMgr,
		Settings:             settingsReg,
		Alerts:               alertsSvc,
		Audit:                aud,
		Blobs:                blobs,
		WindowsService:       winSvc,
		DevinfoSource:        devinfoSrc,
		DownloadsDir:         filepath.Join(dir, "downloads"),
		FeishuReleaseGroupID: feishuGroup,
		FeishuDeepLinks:      feishuLinks,
		DefaultLocale:        feishu.LocaleEN,
		Credentials: &fakeCredentialProvider{
			ascPEM:   canaryASCKeyPEM,
			playJSON: canaryPlayKeyJSON,
		},
		ASC:      ascClient,
		Notary:   notary,
		Play:     playClient,
		Location: time.UTC,
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("release.NewService: %v", err)
	}
	if err := svc.RegisterOutboxHandlers(outboxReg); err != nil {
		t.Fatalf("svc.RegisterOutboxHandlers: %v", err)
	}
	if err := svc.RegisterScheduledHandlers(sched); err != nil {
		t.Fatalf("svc.RegisterScheduledHandlers: %v", err)
	}

	return &wp121Env{
		t:           t,
		ctx:         ctx,
		dir:         dir,
		dbPath:      dbPath,
		devinfoDir:  devinfoDir,
		appRepoDir:  appRepoDir,
		clock:       clk,
		schedClock:  schedClk,
		store:       st,
		blobs:       blobs,
		audit:       aud,
		policy:      pol,
		settings:    settingsReg,
		buildq:      bq,
		outboxReg:   outboxReg,
		outbox:      outboxEng,
		twoPerson:   tpMgr,
		onduty:      odSvc,
		alerts:      alertsSvc,
		scheduler:   sched,
		winSvc:      winSvc,
		fakeFeishu:  ff,
		feishuConn:  feishuConn,
		fakePlayAPI: fakePlayAPI,
		ascClient:   ascClient,
		notary:      notary,
		playClient:  playClient,
		devinfoSrc:  devinfoSrc,
		svc:         svc,
	}
}

func writeFixtureDevinfoAndAppRepo(t *testing.T, devinfoDir, appRepoDir string) {
	t.Helper()
	mustWriteFile(t, filepath.Join(devinfoDir, "registry", "apps", "guild-hall.yaml"), `key: guild-hall
display_name:
  en: Guild Hall
  zh-Hans: 百工坊
owners:
  - mem_rm1
apple:
  team_id: TEAM123456
  bundle_ids:
    ios: com.guildhall.app
    macos: com.guildhall.app.mac
  match_types:
    - appstore
    - developer_id
android:
  application_id: com.guildhall.android
  upload_keystore: android/guild-hall/upload.jks.sops
  play_account: main
  play_track_staging: internal
windows:
  identity_name: GuildHall.App
  distribution: sideload
versioning:
  marketing: 1.2.0
  build_counter: guild-hall/apple
environments:
  - prod
`)
	mustWriteFile(t, filepath.Join(devinfoDir, "registry", "team.yaml"), `org_name: Guild Hall Team
team_domain: guildhall.example
apple:
  teams:
    - team_id: TEAM123456
      name: Guild Hall Team
      account_holder: owner@guildhall.example
      membership_expires: "2028-06-01"
      asc_key_id: KEY1234567
contacts:
  - member: mem_rm1
    role: release_manager
timestamp_url: http://timestamp.digicert.com
`)
	mustWriteFile(t, filepath.Join(devinfoDir, "keys", "recipients.yaml"), `recipients:
  - name: hub
    age: age1hubpublickey000000000000000000000000000000000000000000000000
    role: hub
    added: "2026-01-01"
  - name: rm-one
    age: age1rmonepublickey00000000000000000000000000000000000000000000
    role: release_manager
    member: member:mem_rm1
    added: "2026-01-01"
`)
	mustWriteFile(t, filepath.Join(devinfoDir, "registry", "credentials.yaml"), "secrets: []\n")

	mustWriteFile(t, filepath.Join(appRepoDir, "guild.yaml"), `schema: 1
devinfo:
  app: guild-hall
signing:
  protected_branches: [main, "release/*"]
  release_tags: ["v*"]
  ios:
    workspace: apple/GuildHall.xcworkspace
    scheme: GuildHallMobile
    configuration: Release
  android:
    project_dir: android
    module: app
    artifact: both
`)
	mustWriteFile(t, filepath.Join(appRepoDir, "apple", "Config", "GuildIdentity.xcconfig"),
		"PRODUCT_BUNDLE_IDENTIFIER = com.guildhall.app\nDEVELOPMENT_TEAM = TEAM123456\n")
	mustWriteFile(t, filepath.Join(appRepoDir, "android", "app", "guild-identity.gradle.kts"),
		`android { defaultConfig { applicationId = "com.guildhall.android" } }`+"\n")
}

func mustWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o640); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func waitForSideEffectState(t *testing.T, ctx context.Context, eng *outbox.Engine, id string, want outbox.State) outbox.SideEffect {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		se, err := eng.Get(ctx, id)
		if err == nil && se.State == want {
			return se
		}
		time.Sleep(15 * time.Millisecond)
	}
	se, _ := eng.Get(ctx, id)
	t.Fatalf("side_effect %s state = %s, want %s (result=%q)", id, se.State, want, se.Result)
	return se
}

// =========================================================================
// WP-121 (a): Protected-branch/release-tag check & pre-release devinfo verify --app-repo gate
// =========================================================================

func TestWP121a_ProtectedRefAndPreReleaseAppRepoVerifyGate(t *testing.T) {
	env := newWP121Env(t, envOpts{})

	// 1. Arbitrary feature branch and agent thread branch MUST be rejected with signing_not_allowed.
	for _, badRef := range []string{"feat/new-ui", "gh/thr_rel1", "v-experiment", ""} {
		_, err := env.svc.SubmitReleaseJob(env.ctx, release.SubmitReleaseInput{
			Kind:        buildq.KindRelease,
			ProjectID:   "prj_1",
			ThreadID:    "thr_rel1",
			InitiatorID: "mem_lead",
			AppRepoDir:  env.appRepoDir,
			Ref:         badRef,
			AppKey:      "guild-hall",
			Platform:    "ios",
			Channel:     "testflight",
			Version:     "1.2.0",
		})
		if err == nil {
			t.Fatalf("ref %q unexpectedly allowed for release", badRef)
		}
		if !errors.Is(err, release.ErrSigningNotAllowed) || release.ReasonOf(err) != "signing_not_allowed" {
			t.Fatalf("ref %q err = %v (reason=%q), want ErrSigningNotAllowed/signing_not_allowed", badRef, err, release.ReasonOf(err))
		}
	}

	// Verify MCPBuildSigningChecker enforces the same protected-branch/tag policy.
	mcpChecker := env.svc.MCPBuildSigningChecker()
	for _, tc := range []struct {
		ref  string
		want bool
	}{
		{"main", true},
		{"refs/heads/release/1.2", true},
		{"v1.2.3", true},
		{"refs/tags/v2.0.0", true},
		{"feat/my-branch", false},
		{"gh/thr_abc", false},
	} {
		got, err := mcpChecker.IsProtectedOrReleaseRef(env.ctx, "", tc.ref)
		if err != nil || got != tc.want {
			t.Fatalf("MCP IsProtectedOrReleaseRef(%q) = (%v, %v), want (%v, nil)", tc.ref, got, err, tc.want)
		}
	}

	// 2. Plant a forbidden bundle ID mismatch in app repo -> pre-release `devinfo verify --app-repo`
	//    light job MUST fail and block release job creation!
	badRepoDir := filepath.Join(env.dir, "bad-app-repo")
	writeFixtureDevinfoAndAppRepo(t, env.devinfoDir, badRepoDir)
	mustWriteFile(t, filepath.Join(badRepoDir, "apple", "Config", "GuildIdentity.xcconfig"),
		"PRODUCT_BUNDLE_IDENTIFIER = com.rogue.unregistered\nDEVELOPMENT_TEAM = TEAM123456\n")

	_, err := env.svc.SubmitReleaseJob(env.ctx, release.SubmitReleaseInput{
		Kind:        buildq.KindRelease,
		ProjectID:   "prj_1",
		ThreadID:    "thr_rel1",
		InitiatorID: "mem_lead",
		AppRepoDir:  badRepoDir,
		Ref:         "main",
		AppKey:      "guild-hall",
		Platform:    "ios",
		Channel:     "testflight",
		Version:     "1.2.0",
	})
	if err == nil || !errors.Is(err, release.ErrDevinfoVerifyFailed) {
		t.Fatalf("expected ErrDevinfoVerifyFailed when app-repo bundle ID mismatches registry, got %v", err)
	}
	// Confirm a real buildq devinfo_verify light job failed, and ZERO release jobs exist.
	jobs, _, err := env.buildq.ListQueue(env.ctx, buildq.ListOptions{IncludeRecent: true})
	if err != nil {
		t.Fatalf("ListQueue: %v", err)
	}
	var verifyFailed, releaseJobs int
	for _, j := range jobs {
		if j.Kind == buildq.KindDevinfoVerify && j.State == buildq.StateFailed {
			verifyFailed++
		}
		if j.Kind == buildq.KindRelease {
			releaseJobs++
		}
	}
	if verifyFailed != 1 || releaseJobs != 0 {
		t.Fatalf("verifyFailed=%d releaseJobs=%d, want 1 and 0", verifyFailed, releaseJobs)
	}

	// 3. Valid app repo on release tag `v1.2.0` -> devinfo_verify light job succeeds BEFORE release
	//    job enters Held!
	res, err := env.svc.SubmitReleaseJob(env.ctx, release.SubmitReleaseInput{
		Kind:        buildq.KindRelease,
		ProjectID:   "prj_1",
		ThreadID:    "thr_rel1",
		InitiatorID: "mem_lead",
		AppRepoDir:  env.appRepoDir,
		Ref:         "v1.2.0",
		AppKey:      "guild-hall",
		Platform:    "ios",
		Channel:     "testflight",
		Version:     "1.2.0",
	})
	if err != nil {
		t.Fatalf("SubmitReleaseJob valid tag: %v", err)
	}
	if res.VerifyJobID == "" {
		t.Fatalf("expected pre-release devinfo_verify job ID")
	}
	vJob, err := env.buildq.GetJob(env.ctx, res.VerifyJobID)
	if err != nil || vJob.Kind != buildq.KindDevinfoVerify || vJob.State != buildq.StateSucceeded {
		t.Fatalf("verify job = %+v (err=%v), want KindDevinfoVerify/Succeeded", vJob, err)
	}
	if res.Job.State != buildq.StateHeld {
		t.Fatalf("release job state = %s, want Held", res.Job.State)
	}
}

// =========================================================================
// WP-121 (b): Lead WITHOUT release_manager refused; release_manager approves Held job
// =========================================================================

func TestWP121b_ReleaseManagerSignOffGating(t *testing.T) {
	env := newWP121Env(t, envOpts{})
	if err := env.outbox.Start(env.ctx); err != nil {
		t.Fatalf("outbox.Start: %v", err)
	}
	defer env.outbox.Stop()

	bn := int64(42)
	sub, err := env.svc.SubmitReleaseJob(env.ctx, release.SubmitReleaseInput{
		Kind:        buildq.KindRelease,
		ProjectID:   "prj_1",
		ThreadID:    "thr_rel1",
		InitiatorID: "mem_lead",
		AppRepoDir:  env.appRepoDir,
		Ref:         "main",
		AppKey:      "guild-hall",
		Platform:    "ios",
		Channel:     "testflight",
		Version:     "1.2.0",
		BuildNumber: &bn,
	})
	if err != nil {
		t.Fatalf("SubmitReleaseJob: %v", err)
	}

	// Verify thread status card NEVER carries an approve button (R6).
	if sub.ThreadStatusCard.HasApproveButton {
		t.Fatalf("desktop thread status card must NEVER have an approve button (R6)")
	}
	if sub.Job.State != buildq.StateHeld {
		t.Fatalf("job state = %s, want Held", sub.Job.State)
	}
	// Verify Held job cannot be claimed by build runners before sign-off.
	claimed, err := env.buildq.TryClaimHub(env.ctx, "runner-1")
	if err != nil || claimed != nil {
		t.Fatalf("Held release job must NOT be claimable before sign-off, got claimed=%+v err=%v", claimed, err)
	}

	// Verify actionable Feishu "Sign off release" card was delivered via outbox to FakeFeishu.
	if len(sub.FeishuOutboxIDs) == 0 {
		t.Fatalf("expected Feishu sign-off outbox intent to be planned")
	}
	waitForSideEffectState(t, env.ctx, env.outbox, sub.FeishuOutboxIDs[0], outbox.StateConfirmed)
	sentMsgs := env.fakeFeishu.SentMessages()
	if len(sentMsgs) == 0 {
		t.Fatalf("expected Feishu sign-off card to be delivered to FakeFeishu")
	}
	cardBytes, _ := json.Marshal(sentMsgs[0].Card)
	if !strings.Contains(string(cardBytes), "Sign off release") {
		t.Fatalf("Feishu sign-off card missing R6 label 'Sign off release': %s", string(cardBytes))
	}

	// 1. Project lead WITHOUT `release_manager` MUST be refused with `release_manager_required`!
	_, err = env.svc.SignOffRelease(env.ctx, release.SignOffReleaseInput{
		RequestID: sub.SignOffRequest.GetRequestId(),
		ActorID:   "mem_lead",
		Decision:  v1.SignOffDecision_SIGN_OFF_DECISION_SIGN_OFF,
		Surface:   release.SurfaceFeishu,
	})
	if err == nil || !errors.Is(err, release.ErrReleaseManagerRequired) || release.ReasonOf(err) != "release_manager_required" {
		t.Fatalf("lead without release_manager err = %v (reason=%q), want ErrReleaseManagerRequired/release_manager_required", err, release.ReasonOf(err))
	}

	// 2. Admin WITHOUT `release_manager` MUST ALSO be refused!
	_, err = env.svc.SignOffRelease(env.ctx, release.SignOffReleaseInput{
		RequestID: sub.SignOffRequest.GetRequestId(),
		ActorID:   "mem_admin",
		Decision:  v1.SignOffDecision_SIGN_OFF_DECISION_SIGN_OFF,
		Surface:   release.SurfaceMobile,
	})
	if err == nil || !errors.Is(err, release.ErrReleaseManagerRequired) {
		t.Fatalf("admin without release_manager err = %v, want ErrReleaseManagerRequired", err)
	}

	// 3. Inline desktop thread surface MUST be refused (R6)!
	_, err = env.svc.SignOffRelease(env.ctx, release.SignOffReleaseInput{
		RequestID: sub.SignOffRequest.GetRequestId(),
		ActorID:   "mem_rm1",
		Decision:  v1.SignOffDecision_SIGN_OFF_DECISION_SIGN_OFF,
		Surface:   release.SurfaceDesktopThread,
	})
	if err == nil || !errors.Is(err, release.ErrSignOffRequired) {
		t.Fatalf("desktop thread sign-off err = %v, want ErrSignOffRequired", err)
	}

	// Job MUST still be Held after all refused attempts!
	jStillHeld, err := env.buildq.GetJob(env.ctx, sub.Job.ID)
	if err != nil || jStillHeld.State != buildq.StateHeld {
		t.Fatalf("job state after refused sign-offs = %s, want Held", jStillHeld.State)
	}

	// 4. Active `release_manager` signs off via Feishu/mobile/H5 -> releases Held job to Queued!
	signRes, err := env.svc.SignOffRelease(env.ctx, release.SignOffReleaseInput{
		RequestID: sub.SignOffRequest.GetRequestId(),
		ActorID:   "mem_rm1",
		Decision:  v1.SignOffDecision_SIGN_OFF_DECISION_SIGN_OFF,
		Surface:   release.SurfaceFeishu,
		Note:      "Looks good for TestFlight",
	})
	if err != nil {
		t.Fatalf("release_manager SignOffRelease failed: %v", err)
	}
	if signRes.Job.State != buildq.StateQueued {
		t.Fatalf("job state after release_manager sign-off = %s, want Queued", signRes.Job.State)
	}
	if signRes.Request.GetState() != v1.SignOffState_SIGN_OFF_STATE_SIGNED_OFF {
		t.Fatalf("SignOffRequest state = %v, want SIGNED_OFF", signRes.Request.GetState())
	}

	// Released job is now claimable by buildd!
	claimed, err = env.buildq.TryClaimHub(env.ctx, "runner-1")
	if err != nil || claimed == nil || claimed.JobID != sub.Job.ID {
		t.Fatalf("expected released job %s to be claimed, got %+v err=%v", sub.Job.ID, claimed, err)
	}

	// Verify Connect RPC ThreadSignOffHandler enforces R6 for lead vs release_manager on a 2nd upload job (decline path).
	sub2, err := env.svc.SubmitReleaseJob(env.ctx, release.SubmitReleaseInput{
		Kind:        buildq.KindUpload,
		ProjectID:   "prj_1",
		ThreadID:    "thr_rel1",
		InitiatorID: "mem_lead",
		Ref:         "release/1.2",
		AppKey:      "guild-hall",
		Platform:    "ios",
		Channel:     "testflight",
		Version:     "1.2.1",
	})
	if err != nil {
		t.Fatalf("SubmitReleaseJob upload: %v", err)
	}
	rpcHandler := release.NewThreadSignOffHandler(env.svc)
	leadCtx := identity.WithSession(env.ctx, identity.Session{MemberID: "mem_lead", ClientKind: identity.ClientKindIOS})
	if _, err := rpcHandler.SignOffRelease(leadCtx, &v1.SignOffReleaseRequest{
		RequestId: sub2.SignOffRequest.GetRequestId(),
		Decision:  v1.SignOffDecision_SIGN_OFF_DECISION_SIGN_OFF,
	}); err == nil {
		t.Fatalf("Connect RPC SignOffRelease allowed lead without release_manager")
	}
	rmCtx := identity.WithSession(env.ctx, identity.Session{MemberID: "mem_rm1", ClientKind: identity.ClientKindH5})
	declResp, err := rpcHandler.SignOffRelease(rmCtx, &v1.SignOffReleaseRequest{
		RequestId: sub2.SignOffRequest.GetRequestId(),
		Decision:  v1.SignOffDecision_SIGN_OFF_DECISION_DECLINE,
		Note:      "Hold back 1.2.1",
	})
	if err != nil {
		t.Fatalf("Connect RPC SignOffRelease decline failed: %v", err)
	}
	if declResp.GetRequest().GetState() != v1.SignOffState_SIGN_OFF_STATE_DECLINED {
		t.Fatalf("declined request state = %v, want DECLINED", declResp.GetRequest().GetState())
	}
	jDecl, _ := env.buildq.GetJob(env.ctx, sub2.Job.ID)
	if jDecl.State != buildq.StateCancelled {
		t.Fatalf("declined upload job state = %s, want Cancelled", jDecl.State)
	}
}

// =========================================================================
// WP-121 (c): Crash mid-upload leaves intent Uncertain and NEVER auto-repeats on restart
// =========================================================================

func TestWP121c_UploadCrashBecomesUncertainAndNeverAutoRepeats(t *testing.T) {
	env := newWP121Env(t, envOpts{})

	// 1. Plan an Apple TestFlight upload intent with ManualDispatch so we simulate a mid-flight crash
	//    after the upload reaches the remote ASC server and BEFORE Confirm commits.
	planRes, err := env.svc.PlanStoreUpload(env.ctx, release.PlanUploadInput{
		JobID:            "job_upload_crash_1",
		ThreadID:         "thr_rel1",
		InitiatorID:      "mem_rm1",
		AppKey:           "guild-hall",
		Platform:         "ios",
		Channel:          "testflight",
		BundleID:         "com.guildhall.app",
		Version:          "1.2.0",
		BuildNumber:      201,
		ArtifactPath:     "/tmp/GuildHall-201.ipa",
		DevinfoCommit:    "abcdef0123456789abcdef0123456789abcdef01",
		ASCKeyPath:       "apple/asc-api-keys/KEY1234567.p8.sops",
		ManualDispatch:   true,
		SkipSignOffCheck: true,
	})
	if err != nil {
		t.Fatalf("PlanStoreUpload: %v", err)
	}
	seID := planRes.SideEffect.ID

	// Verify ZERO secret bytes persisted in side_effect.payload_blob.
	if strings.Contains(planRes.SideEffect.PayloadBlob, "CANARY_ASC_KEY") {
		t.Fatalf("ASC private key leaked into side_effect payload_blob!")
	}

	// Simulate crash mid-upload:
	//   Step A: BeginExecute durably transitions row to Executing (attempts = 1).
	//   Step B: Remote ASC upload executes once (side effect reaches remote!).
	//   Step C: Hub process is killed (kill -9) BEFORE Confirm() runs!
	if _, err := env.outbox.BeginExecute(env.ctx, seID); err != nil {
		t.Fatalf("BeginExecute: %v", err)
	}
	if _, err := env.ascClient.UploadBuild(env.ctx, release.AppleUploadRequest{
		AppKey:      "guild-hall",
		BundleID:    "com.guildhall.app",
		Platform:    "ios",
		Channel:     "testflight",
		Version:     "1.2.0",
		BuildNumber: 201,
	}); err != nil {
		t.Fatalf("simulated remote ASC upload: %v", err)
	}
	if env.ascClient.UploadCount() != 1 {
		t.Fatalf("expected 1 remote ASC upload before crash, got %d", env.ascClient.UploadCount())
	}

	// Simulate hub restart with a brand-new outbox.Engine attached to the SAME SQLite database.
	restartedReg := outbox.DefaultRegistry()
	if err := env.svc.RegisterOutboxHandlers(restartedReg); err != nil {
		t.Fatalf("RegisterOutboxHandlers after restart: %v", err)
	}
	restartedOutbox, err := outbox.New(env.store, outbox.Config{
		Caps:      limits.For(limits.Lean, limits.DiskNormal),
		Registry:  restartedReg,
		BlobStore: env.blobs,
		Audit:     outbox.NewAuditSink(env.audit),
		Now:       env.clock.Now,
	})
	if err != nil {
		t.Fatalf("outbox.New after restart: %v", err)
	}
	recovered, err := restartedOutbox.RecoverExecuting(env.ctx)
	if err != nil {
		t.Fatalf("RecoverExecuting: %v", err)
	}
	if len(recovered) != 1 || recovered[0].ID != seID || recovered[0].State != outbox.StateUncertain {
		t.Fatalf("recovered = %+v, want [%s -> Uncertain]", recovered, seID)
	}

	// Start the restarted worker pool and wait — Uncertain upload MUST NEVER be re-executed automatically!
	if err := restartedOutbox.Start(env.ctx); err != nil {
		t.Fatalf("restartedOutbox.Start: %v", err)
	}
	defer restartedOutbox.Stop()
	time.Sleep(100 * time.Millisecond)

	if env.ascClient.UploadCount() != 1 {
		t.Fatalf("CRITICAL: crashed upload was automatically replayed on restart! calls=%d, want 1", env.ascClient.UploadCount())
	}
	afterRestart, err := restartedOutbox.Get(env.ctx, seID)
	if err != nil || afterRestart.State != outbox.StateUncertain {
		t.Fatalf("side_effect %s state after restart = %s, want Uncertain", seID, afterRestart.State)
	}

	// Re-bind service with restartedOutbox for human resolution checks.
	svc2, err := release.NewService(release.Config{
		Store:          env.store,
		BuildQueue:     env.buildq,
		Outbox:         restartedOutbox,
		Policy:         env.policy,
		TwoPerson:      env.twoPerson,
		Settings:       env.settings,
		Alerts:         env.alerts,
		Audit:          env.audit,
		Blobs:          env.blobs,
		WindowsService: env.winSvc,
		DevinfoSource:  env.devinfoSrc,
		DownloadsDir:   filepath.Join(env.dir, "downloads"),
		Credentials:    &fakeCredentialProvider{ascPEM: canaryASCKeyPEM, playJSON: canaryPlayKeyJSON},
		ASC:            env.ascClient,
		Notary:         env.notary,
		Play:           env.playClient,
		Location:       time.UTC,
		Now:            env.clock.Now,
	})
	if err != nil {
		t.Fatalf("restarted release.NewService: %v", err)
	}

	// Non-release_manager (lead) cannot resolve Uncertain upload.
	if _, err := svc2.ResolveUploadSideEffect(env.ctx, "mem_lead", seID, outbox.ActionCheckAndMarkDone, "checked"); !errors.Is(err, release.ErrReleaseManagerRequired) {
		t.Fatalf("lead resolving upload err = %v, want ErrReleaseManagerRequired", err)
	}

	// Read-only CheckUploadSideEffect confirms build 201 landed in ASC without mutating state.
	chk, err := svc2.CheckUploadSideEffect(env.ctx, "mem_rm1", seID)
	if err != nil || !chk.Found {
		t.Fatalf("CheckUploadSideEffect = (%+v, %v), want Found=true", chk, err)
	}
	stillUnc, _ := restartedOutbox.Get(env.ctx, seID)
	if stillUnc.State != outbox.StateUncertain {
		t.Fatalf("CheckUploadSideEffect must be strictly read-only, state changed to %s", stillUnc.State)
	}

	// Release manager marks it checked_done -> Confirmed, still 1 upload call total!
	res, err := svc2.ResolveUploadSideEffect(env.ctx, "mem_rm1", seID, outbox.ActionCheckAndMarkDone, "verified in ASC")
	if err != nil {
		t.Fatalf("ResolveUploadSideEffect(checked_done): %v", err)
	}
	if res.SideEffect.State != outbox.StateConfirmed || env.ascClient.UploadCount() != 1 {
		t.Fatalf("after checked_done: state=%s calls=%d, want Confirmed and 1", res.SideEffect.State, env.ascClient.UploadCount())
	}

	// 2. Verify mid-flight error with leaked canary ASC key becomes Uncertain AND scrubs the secret!
	env.ascClient.mu.Lock()
	env.ascClient.uploadErr = &outbox.UncertainError{Err: errors.New("connection reset while sending " + canaryASCKeyPEM)}
	env.ascClient.mu.Unlock()

	plan2, err := svc2.PlanStoreUpload(env.ctx, release.PlanUploadInput{
		JobID:            "job_upload_crash_2",
		ThreadID:         "thr_rel1",
		InitiatorID:      "mem_rm1",
		AppKey:           "guild-hall",
		Platform:         "ios",
		Channel:          "app-store",
		BundleID:         "com.guildhall.app",
		Version:          "1.2.0",
		BuildNumber:      202,
		ArtifactPath:     "/tmp/GuildHall-202.ipa",
		ASCKeyPath:       "apple/asc-api-keys/KEY1234567.p8.sops",
		SkipSignOffCheck: true,
	})
	if err != nil {
		t.Fatalf("PlanStoreUpload #2: %v", err)
	}
	se2 := waitForSideEffectState(t, env.ctx, restartedOutbox, plan2.SideEffect.ID, outbox.StateUncertain)
	if strings.Contains(se2.Result, "CANARY_ASC_KEY") || strings.Contains(se2.Result, "BEGIN PRIVATE KEY") {
		t.Fatalf("CRITICAL: ASC private key leaked into side_effect.result: %q", se2.Result)
	}

	// Clear injected error and resolve via RunAgain -> executes fresh upload intent and succeeds!
	env.ascClient.mu.Lock()
	env.ascClient.uploadErr = nil
	env.ascClient.mu.Unlock()
	rerun, err := svc2.ResolveUploadSideEffect(env.ctx, "mem_rm1", se2.ID, outbox.ActionRunAgain, "retry after network fix")
	if err != nil || rerun.Retry == nil {
		t.Fatalf("ResolveUploadSideEffect(run_again) = (%+v, %v)", rerun, err)
	}
	waitForSideEffectState(t, env.ctx, restartedOutbox, rerun.Retry.ID, outbox.StateConfirmed)

	// 3. Also exercise macOS notarization (`notarize.macos`) through outbox end-to-end.
	notPlan, err := svc2.PlanStoreUpload(env.ctx, release.PlanUploadInput{
		JobID:            "job_notarize_1",
		ThreadID:         "thr_rel1",
		InitiatorID:      "mem_rm1",
		AppKey:           "guild-hall",
		Platform:         "macos",
		Channel:          "notarize",
		BundleID:         "com.guildhall.app.mac",
		Version:          "1.2.0",
		BuildNumber:      203,
		ArtifactPath:     "/tmp/GuildHall-203.dmg",
		ASCKeyPath:       "apple/asc-api-keys/KEY1234567.p8.sops",
		Staple:           true,
		SkipSignOffCheck: true,
	})
	if err != nil {
		t.Fatalf("PlanStoreUpload macOS notarize: %v", err)
	}
	seNot := waitForSideEffectState(t, env.ctx, restartedOutbox, notPlan.SideEffect.ID, outbox.StateConfirmed)
	if !strings.Contains(seNot.Result, "notarized") {
		t.Fatalf("notarize result = %q, want notarized summary", seNot.Result)
	}
}

// =========================================================================
// WP-121 (d): Android default publishes signed APK + SHA-256 to hub downloads (0 Play calls);
//             enabling distribution.android.play_internal runs fastlane supply against fake Play API
// =========================================================================

func TestWP121d_AndroidDefaultHubDownloadsVsPlayInternalSupply(t *testing.T) {
	env := newWP121Env(t, envOpts{playConf: "configured"})
	if err := env.outbox.Start(env.ctx); err != nil {
		t.Fatalf("outbox.Start: %v", err)
	}
	defer env.outbox.Stop()

	// 1. Default setting `distribution.android.play_internal` MUST be false (V6 Q39 / R23).
	playOn, err := settings.Get[bool](env.ctx, env.settings, settings.KeyAndroidPlayInternal)
	if err != nil || playOn {
		t.Fatalf("default distribution.android.play_internal = (%v, %v), want (false, nil)", playOn, err)
	}

	// 2. While play_internal=false, explicit `play-internal` release or upload is refused with channel_disabled (0 Play API calls!).
	_, err = env.svc.SubmitReleaseJob(env.ctx, release.SubmitReleaseInput{
		Kind:        buildq.KindUpload,
		ProjectID:   "prj_1",
		ThreadID:    "thr_rel1",
		InitiatorID: "mem_lead",
		Ref:         "main",
		AppKey:      "guild-hall",
		Platform:    "android",
		Channel:     "play-internal",
		Version:     "1.2.0",
	})
	if err == nil || !errors.Is(err, release.ErrChannelDisabled) || release.ReasonOf(err) != "channel_disabled" {
		t.Fatalf("play-internal while disabled err = %v (reason=%q), want ErrChannelDisabled/channel_disabled", err, release.ReasonOf(err))
	}

	// 3. Default Android APK release succeeds WITHOUT Google Play account confirmed, publishes signed
	//    APK + SHA-256 checksum to hub download page, and makes ZERO Google Play API calls!
	apkBytes := []byte("PK\x03\x04SIGNED_GUILDHALL_ANDROID_APK_V1_2_0_BYTES")
	wantSum := sha256.Sum256(apkBytes)
	wantSHA := hex.EncodeToString(wantSum[:])

	apkRes, err := env.svc.PlanStoreUpload(env.ctx, release.PlanUploadInput{
		JobID:            "job_android_apk_1",
		ThreadID:         "thr_rel1",
		InitiatorID:      "mem_rm1",
		AppKey:           "guild-hall",
		Platform:         "android",
		Channel:          "apk",
		PackageName:      "com.guildhall.android",
		Version:          "1.2.0",
		BuildNumber:      301,
		ArtifactFilename: "guild-hall-1.2.0-signed.apk",
		ArtifactData:     apkBytes,
		SkipSignOffCheck: true,
	})
	if err != nil {
		t.Fatalf("PlanStoreUpload Android default APK: %v", err)
	}
	if !apkRes.PlaySkipped || apkRes.SideEffect != nil || apkRes.DownloadArtifact == nil {
		t.Fatalf("expected PlaySkipped=true, SideEffect=nil, DownloadArtifact!=nil; got %+v", apkRes)
	}
	if apkRes.DownloadArtifact.SHA256 != wantSHA {
		t.Fatalf("APK sha256 = %s, want %s", apkRes.DownloadArtifact.SHA256, wantSHA)
	}
	if env.playClient.UploadCount() != 0 || len(env.fakePlayAPI.RecordedRequests()) != 0 {
		t.Fatalf("expected ZERO Play API calls when play_internal=false; supply=%d http=%v",
			env.playClient.UploadCount(), env.fakePlayAPI.RecordedRequests())
	}

	// Also publish a Windows unsigned (`none`) artifact and verify hub download HTTP server serves
	// both APK + `.sha256` AND Windows provider label + SmartScreen note (R23, R45)!
	winBytes := []byte("MSIX_UNSIGNED_PACKAGE_V1_2_0")
	if _, err := env.svc.PlanStoreUpload(env.ctx, release.PlanUploadInput{
		JobID:            "job_win_1",
		InitiatorID:      "mem_rm1",
		AppKey:           "guild-hall",
		Platform:         "windows",
		Channel:          "sideload",
		Version:          "1.2.0",
		BuildNumber:      301,
		ArtifactFilename: "guild-hall-1.2.0.msix",
		ArtifactData:     winBytes,
		SkipSignOffCheck: true,
	}); err != nil {
		t.Fatalf("PlanStoreUpload Windows none: %v", err)
	}

	dlSrv := httptest.NewServer(env.svc.DownloadsHandler())
	defer dlSrv.Close()

	// Check HTML download index shows SHA-256, Unsigned label, and SmartScreen note.
	idxResp, err := http.Get(dlSrv.URL + "/downloads/guild-hall/1.2.0/")
	if err != nil {
		t.Fatalf("GET /downloads/guild-hall/1.2.0/: %v", err)
	}
	idxBody, _ := io.ReadAll(idxResp.Body)
	_ = idxResp.Body.Close()
	if idxResp.StatusCode != http.StatusOK {
		t.Fatalf("downloads index status = %d", idxResp.StatusCode)
	}
	for _, wantSub := range []string{wantSHA, "Unsigned", signer.WindowsSmartScreenNoteEN} {
		if !strings.Contains(string(idxBody), wantSub) {
			t.Fatalf("downloads page missing %q:\n%s", wantSub, string(idxBody))
		}
	}

	// Check `.sha256` endpoint and actual APK download bytes.
	shaResp, err := http.Get(dlSrv.URL + apkRes.DownloadArtifact.ChecksumURL)
	if err != nil {
		t.Fatalf("GET .sha256: %v", err)
	}
	shaBody, _ := io.ReadAll(shaResp.Body)
	_ = shaResp.Body.Close()
	if strings.TrimSpace(string(shaBody)) != wantSHA+"  guild-hall-1.2.0-signed.apk" {
		t.Fatalf(".sha256 body = %q", string(shaBody))
	}
	binResp, err := http.Get(dlSrv.URL + apkRes.DownloadArtifact.DownloadURL)
	if err != nil {
		t.Fatalf("GET APK binary: %v", err)
	}
	gotAPK, _ := io.ReadAll(binResp.Body)
	_ = binResp.Body.Close()
	if !bytes.Equal(gotAPK, apkBytes) || binResp.Header.Get("X-Checksum-SHA256") != wantSHA {
		t.Fatalf("downloaded APK bytes/header mismatch")
	}

	// 4. Enable `distribution.android.play_internal = true` via settings.Registry.Set:
	entry, err := env.settings.GetEntry(env.ctx, settings.KeyAndroidPlayInternal)
	if err != nil {
		t.Fatalf("GetEntry play_internal: %v", err)
	}
	if _, err := env.settings.Set(env.ctx, settings.SetInput{
		Key:             settings.KeyAndroidPlayInternal,
		ValueJSON:       "true",
		ExpectedVersion: entry.Version,
		ActorID:         "mem_rm1",
		Roles:           []identity.Role{identity.RoleReleaseManager},
		Confirm:         true,
	}); err != nil {
		t.Fatalf("settings.Set play_internal=true: %v", err)
	}

	// While Google Play developer_account is still `configured` (not `confirmed`), Play upload MUST fail!
	_, err = env.svc.PlanStoreUpload(env.ctx, release.PlanUploadInput{
		JobID:            "job_play_unconfirmed",
		InitiatorID:      "mem_rm1",
		AppKey:           "guild-hall",
		Platform:         "android",
		Channel:          "play-internal",
		PackageName:      "com.guildhall.android",
		Version:          "1.2.0",
		BuildNumber:      302,
		Track:            "internal",
		ArtifactPath:     "/tmp/guild-hall-302.aab",
		SkipSignOffCheck: true,
	})
	if err == nil || !errors.Is(err, release.ErrDeveloperAccountUnconfirmed) {
		t.Fatalf("expected ErrDeveloperAccountUnconfirmed while Play account is configured, got %v", err)
	}
	if len(env.fakePlayAPI.RecordedRequests()) != 0 {
		t.Fatalf("expected 0 Play API calls while Play account unconfirmed, got %v", env.fakePlayAPI.RecordedRequests())
	}

	// Confirm the Google Play developer account -> Play `supply` runs via outbox against fake Play API!
	if err := env.store.Tx(env.ctx, func(w *store.Writer) error {
		_, uerr := w.ExecContext(env.ctx, `UPDATE developer_account SET status = 'confirmed', confirmed_by = 'mem_rm1', confirmed_at = ? WHERE id = 'dva_play'`, env.clock.UnixMilli())
		return uerr
	}); err != nil {
		t.Fatalf("confirm play account: %v", err)
	}

	playRes, err := env.svc.PlanStoreUpload(env.ctx, release.PlanUploadInput{
		JobID:              "job_play_confirmed",
		ThreadID:           "thr_rel1",
		InitiatorID:        "mem_rm1",
		AppKey:             "guild-hall",
		Platform:           "android",
		Channel:            "play-internal",
		PackageName:        "com.guildhall.android",
		Version:            "1.2.0",
		BuildNumber:        303,
		Track:              "internal",
		ArtifactPath:       "/tmp/guild-hall-303.aab",
		ServiceAccountPath: "android/play/main-service-account.sops.json",
		SkipSignOffCheck:   true,
	})
	if err != nil {
		t.Fatalf("PlanStoreUpload Play confirmed: %v", err)
	}
	if playRes.SideEffect == nil || playRes.SideEffect.Kind != outbox.KindStoreUploadPlay {
		t.Fatalf("expected KindStoreUploadPlay side effect, got %+v", playRes)
	}
	sePlay := waitForSideEffectState(t, env.ctx, env.outbox, playRes.SideEffect.ID, outbox.StateConfirmed)
	if !strings.Contains(sePlay.Result, "fastlane supply") {
		t.Fatalf("Play upload result = %q, want fastlane supply summary", sePlay.Result)
	}
	if env.playClient.UploadCount() != 1 || len(env.fakePlayAPI.RecordedRequests()) == 0 {
		t.Fatalf("expected 1 Play supply call hitting FakeAndroidPublisher; supply=%d reqs=%v",
			env.playClient.UploadCount(), env.fakePlayAPI.RecordedRequests())
	}
}

// =========================================================================
// WP-122 (a): StartSigningMaintenance requires 2nd release_manager/owner + solo-mode 10m fallback
// =========================================================================

func TestWP122a_SigningMaintenanceTwoPersonAndSoloFallback(t *testing.T) {
	// Part 1: Two-person mode (RM1 + RM2 + Owner + Admin + Lead).
	env := newWP121Env(t, envOpts{soloMode: false})

	// Non-release_manager (lead) cannot initiate signing maintenance.
	if _, err := env.svc.StartSigningMaintenance(env.ctx, release.StartMaintenanceInput{
		ActorID:    "mem_lead",
		ClientKind: identity.ClientKindMacOS,
		Kind:       v1.SigningMaintenanceKind_SIGNING_MAINTENANCE_KIND_MATCH_RENEW,
		AppKey:     "guild-hall",
		Platform:   "apple",
		Reason:     "renew distribution cert",
	}); !errors.Is(err, release.ErrReleaseManagerRequired) {
		t.Fatalf("lead StartSigningMaintenance err = %v, want ErrReleaseManagerRequired", err)
	}

	// Mobile client refused with desktop_required.
	if _, err := env.svc.StartSigningMaintenance(env.ctx, release.StartMaintenanceInput{
		ActorID:    "mem_rm1",
		ClientKind: identity.ClientKindIOS,
		Kind:       v1.SigningMaintenanceKind_SIGNING_MAINTENANCE_KIND_MATCH_RENEW,
		AppKey:     "guild-hall",
		Platform:   "apple",
		Reason:     "renew cert",
	}); !errors.Is(err, release.ErrDesktopRequired) {
		t.Fatalf("mobile StartSigningMaintenance err = %v, want ErrDesktopRequired", err)
	}

	// RM1 initiates signing maintenance -> enters `pending`, ZERO signing_maintenance jobs queued yet!
	startRes, err := env.svc.StartSigningMaintenance(env.ctx, release.StartMaintenanceInput{
		IdempotencyKey: "idem_maint_1",
		ActorID:        "mem_rm1",
		ClientKind:     identity.ClientKindMacOS,
		Kind:           v1.SigningMaintenanceKind_SIGNING_MAINTENANCE_KIND_MATCH_RENEW,
		AppKey:         "guild-hall",
		Platform:       "apple",
		Reason:         "T-14 cert renewal",
	})
	if err != nil {
		t.Fatalf("RM1 StartSigningMaintenance: %v", err)
	}
	if startRes.SoloMode || startRes.TwoPerson.State != twoperson.StatePending || startRes.JobID != "" {
		t.Fatalf("expected pending two-person request with no job yet, got %+v", startRes)
	}

	// RM1 attempting to self-confirm MUST be refused with `self_confirm`!
	if _, err := env.svc.ConfirmSigningMaintenance(env.ctx, release.ConfirmMaintenanceInput{
		RequestID:  startRes.TwoPerson.ID,
		ActorID:    "mem_rm1",
		ClientKind: identity.ClientKindMacOS,
	}); !errors.Is(err, release.ErrSelfConfirm) || release.ReasonOf(err) != "self_confirm" {
		t.Fatalf("self-confirm err = %v (reason=%q), want ErrSelfConfirm/self_confirm", err, release.ReasonOf(err))
	}

	// Regular admin (neither release_manager nor owner) MUST be refused!
	if _, err := env.svc.ConfirmSigningMaintenance(env.ctx, release.ConfirmMaintenanceInput{
		RequestID:  startRes.TwoPerson.ID,
		ActorID:    "mem_admin",
		ClientKind: identity.ClientKindMacOS,
	}); !errors.Is(err, release.ErrReleaseManagerRequired) {
		t.Fatalf("non-RM non-owner confirm err = %v, want ErrReleaseManagerRequired", err)
	}

	// Hub Owner (mem_owner) confirms -> queues real non-readonly `fastlane match` signing_maintenance job!
	confRes, err := env.svc.ConfirmSigningMaintenance(env.ctx, release.ConfirmMaintenanceInput{
		RequestID:  startRes.TwoPerson.ID,
		ActorID:    "mem_owner",
		ClientKind: identity.ClientKindMacOS,
	})
	if err != nil {
		t.Fatalf("owner ConfirmSigningMaintenance: %v", err)
	}
	if confRes.TwoPerson.State != twoperson.StateDone || confRes.JobID == "" || confRes.Job == nil {
		t.Fatalf("expected done two-person request + queued job, got %+v", confRes)
	}
	if confRes.Job.Kind != buildq.KindSigningMaintenance || confRes.Job.State != buildq.StateQueued {
		t.Fatalf("job = %+v, want signing_maintenance/Queued", confRes.Job)
	}
	if strings.Contains(confRes.Job.Cmd, "--readonly") || !strings.Contains(confRes.Job.Cmd, "fastlane match") || !strings.Contains(confRes.Job.Cmd, "ci-app-manager") {
		t.Fatalf("signing_maintenance cmd = %q, want non-readonly fastlane match with ci-app-manager key", confRes.Job.Cmd)
	}

	// Verify 2 distinct job_approval rows exist (mem_rm1 + mem_owner).
	var approvalCount int
	if err := env.store.Read(env.ctx, func(r *store.Reader) error {
		return r.QueryRowContext(env.ctx, `SELECT COUNT(*) FROM job_approval WHERE job_id = ?`, confRes.JobID).Scan(&approvalCount)
	}); err != nil || approvalCount != 2 {
		t.Fatalf("job_approval count = %d (err=%v), want 2", approvalCount, err)
	}

	// Also verify Connect RPC SigningHandler.StartSigningMaintenance works cleanly for RM2 -> RM1.
	rpcHandler := release.NewSigningHandler(env.svc)
	rm2Ctx := identity.WithSession(env.ctx, identity.Session{MemberID: "mem_rm2", ClientKind: identity.ClientKindMacOS})
	rpcResp, err := rpcHandler.StartSigningMaintenance(rm2Ctx, &v1.StartSigningMaintenanceRequest{
		IdempotencyKey: "idem_maint_rpc",
		Kind:           v1.SigningMaintenanceKind_SIGNING_MAINTENANCE_KIND_ROTATE_KEY,
		AppKey:         "guild-hall",
		Platform:       v1.AppPlatform_APP_PLATFORM_APPLE,
		Reason:         "180d key rotation",
	})
	if err != nil || rpcResp.GetTwoPerson().GetState() != v1.TwoPersonState_TWO_PERSON_STATE_PENDING {
		t.Fatalf("RPC StartSigningMaintenance = (%+v, %v), want PENDING", rpcResp, err)
	}

	// Part 2: Solo-mode 10-minute delay fallback (mem_rm1 is BOTH sole release_manager AND owner).
	soloEnv := newWP121Env(t, envOpts{soloMode: true})
	soloStart, err := soloEnv.svc.StartSigningMaintenance(soloEnv.ctx, release.StartMaintenanceInput{
		IdempotencyKey: "idem_solo_1",
		ActorID:        "mem_rm1",
		ClientKind:     identity.ClientKindMacOS,
		Kind:           v1.SigningMaintenanceKind_SIGNING_MAINTENANCE_KIND_MATCH_RENEW,
		AppKey:         "guild-hall",
		Platform:       "apple",
		Reason:         "solo hub renewal",
	})
	if err != nil {
		t.Fatalf("solo StartSigningMaintenance: %v", err)
	}
	if !soloStart.SoloMode || soloStart.TwoPerson.State != twoperson.StateSoloDelayed || soloStart.TwoPerson.SoloDueAt == nil {
		t.Fatalf("expected solo_delayed state with solo_due_at, got %+v", soloStart)
	}
	if _, ok := soloEnv.svc.MaintenanceJobForRequest(soloStart.TwoPerson.ID); ok {
		t.Fatalf("solo signing_maintenance job must NOT be queued before 10-minute delay expires")
	}

	// Advance 5 minutes -> still delayed, 0 jobs queued.
	soloEnv.clock.Advance(5 * time.Minute)
	rep5, err := soloEnv.svc.SweepSigningMaintenance(soloEnv.ctx)
	if err != nil || len(rep5.SoloExecutedIDs) != 0 {
		t.Fatalf("sweep at +5m = (%+v, %v), want 0 executed", rep5, err)
	}

	// Advance past 10 minutes -> sweep executes solo fallback and queues signing_maintenance job!
	soloEnv.clock.Advance(6 * time.Minute)
	rep11, err := soloEnv.svc.SweepSigningMaintenance(soloEnv.ctx)
	if err != nil || len(rep11.SoloExecutedIDs) != 1 || rep11.SoloExecutedIDs[0] != soloStart.TwoPerson.ID {
		t.Fatalf("sweep at +11m = (%+v, %v), want [%s]", rep11, err, soloStart.TwoPerson.ID)
	}
	soloJobID, ok := soloEnv.svc.MaintenanceJobForRequest(soloStart.TwoPerson.ID)
	if !ok || soloJobID == "" {
		t.Fatalf("expected signing_maintenance job to be queued after solo 10m delay")
	}
	soloJob, err := soloEnv.buildq.GetJob(soloEnv.ctx, soloJobID)
	if err != nil || soloJob.Kind != buildq.KindSigningMaintenance || soloJob.State != buildq.StateQueued {
		t.Fatalf("solo job = %+v (err=%v), want signing_maintenance/Queued", soloJob, err)
	}
}

// =========================================================================
// WP-122 (b): 06:00 Expiry Monitor + 09:00 Feishu post + notified_levels dedupe + alerts.Service
// =========================================================================

func TestWP122b_ExpiryMonitorThresholdsDedupeAndOnDutyAlert(t *testing.T) {
	// Anchor at 2027-02-01 05:59:00 UTC so scheduler naturally ticks across 06:00 and 09:00!
	start := time.Date(2027, 2, 1, 5, 59, 0, 0, time.UTC)
	env := newWP121Env(t, envOpts{startTime: start})
	if err := env.outbox.Start(env.ctx); err != nil {
		t.Fatalf("outbox.Start: %v", err)
	}
	defer env.outbox.Stop()

	// Seed credentials.yaml with:
	//   - cred_13d: Apple Distribution cert expiring in 13 days (must trigger EXACTLY ONE T-14 notice!)
	//   - cred_45d: Provisioning profile expiring in 45 days (must NOT trigger any notice)
	exp13 := start.Add(13 * 24 * time.Hour).Format(time.RFC3339)
	exp45 := start.Add(45 * 24 * time.Hour).Format(time.RFC3339)
	mustWriteFile(t, filepath.Join(env.devinfoDir, "registry", "credentials.yaml"), fmt.Sprintf(`secrets:
  - id: apple_dist_cert_main
    kind: apple_distribution_cert
    path: apple/certs/distribution.p12.sops
    owner: mem_rm1
    created: "2026-02-14"
    expires: %q
    rotate_every: 365d
    used_by: [guild-hall]
    last_rotated: "2026-02-14"
  - id: apple_profile_main
    kind: provisioning_profile
    path: apple/profiles/appstore.mobileprovision.sops
    owner: mem_rm1
    created: "2026-02-14"
    expires: %q
    rotate_every: 365d
    used_by: [guild-hall]
    last_rotated: "2026-02-14"
`, exp13, exp45))

	// Initialize scheduler at 05:59, then advance to 06:01 so fixed-clock `expiry_monitor` fires!
	if err := env.scheduler.Tick(env.ctx); err != nil {
		t.Fatalf("scheduler initial tick: %v", err)
	}
	env.clock.Advance(2 * time.Minute)
	env.schedClock.Advance(2 * time.Minute)
	if err := env.scheduler.Tick(env.ctx); err != nil {
		t.Fatalf("scheduler 06:01 tick: %v", err)
	}
	env.scheduler.WaitHandlers()

	// Verify 0 Feishu group messages were sent at 06:01 (held until 09:00 per V6-6!).
	if got := len(env.fakeFeishu.SentMessages()); got != 0 {
		t.Fatalf("expected 0 Feishu posts at 06:01 before 09:00 flush, got %d", got)
	}

	// Verify credential_expiries.notified_levels recorded `["-14"]` for apple_dist_cert_main.
	var notifiedRaw string
	if err := env.store.Read(env.ctx, func(r *store.Reader) error {
		return r.QueryRowContext(env.ctx, `SELECT notified_levels FROM credential_expiries WHERE id = 'apple_dist_cert_main'`).Scan(&notifiedRaw)
	}); err != nil {
		t.Fatalf("query notified_levels: %v", err)
	}
	if notifiedRaw != `["-14"]` {
		t.Fatalf("notified_levels = %s, want [\"-14\"]", notifiedRaw)
	}

	// Verify P19 timeline & P17 30-day count & weekly report summary lines!
	timeline, _, err := env.svc.ListCredentialExpiries(env.ctx, v1.AppPlatform_APP_PLATFORM_UNSPECIFIED)
	if err != nil {
		t.Fatalf("ListCredentialExpiries: %v", err)
	}
	foundOnTimeline := false
	for _, e := range timeline {
		if e.ID == "apple_dist_cert_main" && e.Level == v1.ExpiryLevel_EXPIRY_LEVEL_NOTICE {
			foundOnTimeline = true
		}
	}
	if !foundOnTimeline {
		t.Fatalf("expected apple_dist_cert_main on expiry timeline with NOTICE level, got %+v", timeline)
	}
	sum30, err := env.svc.ExpiringWithin30Days(env.ctx)
	if err != nil {
		t.Fatalf("ExpiringWithin30Days: %v", err)
	}
	if sum30.Count != 1 || len(sum30.Items) != 1 || sum30.Items[0].ID != "apple_dist_cert_main" {
		t.Fatalf("ExpiringWithin30Days = %+v, want Count=1 [apple_dist_cert_main]", sum30)
	}
	weeklyLines := sum30.FormatWeeklyLines(feishu.LocaleEN)
	if len(weeklyLines) == 0 || !strings.Contains(weeklyLines[0], "apple_distribution_cert") {
		t.Fatalf("FormatWeeklyLines = %v, want apple_distribution_cert summary", weeklyLines)
	}

	// Re-running RunExpiryMonitor MUST NOT duplicate the T-14 notice thanks to `notified_levels`!
	rerunRes, err := env.svc.RunExpiryMonitor(env.ctx)
	if err != nil {
		t.Fatalf("re-run RunExpiryMonitor: %v", err)
	}
	if len(rerunRes.StagedNotices) != 0 {
		t.Fatalf("re-running monitor duplicated notices: %+v", rerunRes.StagedNotices)
	}

	// Advance clock to 09:01 -> fixed-clock `expiry_monitor_post` flushes EXACTLY ONE T-14 Feishu notice!
	env.clock.Advance(3 * time.Hour)
	env.schedClock.Advance(3 * time.Hour)
	if err := env.scheduler.Tick(env.ctx); err != nil {
		t.Fatalf("scheduler 09:01 tick: %v", err)
	}
	env.scheduler.WaitHandlers()

	// Wait for outbox worker to deliver the Feishu expiry card to FakeFeishu.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && len(env.fakeFeishu.SentMessages()) < 1 {
		time.Sleep(15 * time.Millisecond)
	}
	msgs := env.fakeFeishu.SentMessages()
	if len(msgs) != 1 {
		t.Fatalf("expected EXACTLY 1 Feishu T-14 notice at 09:00, got %d", len(msgs))
	}
	if msgs[0].ReceiveID != "oc_release_managers" {
		t.Fatalf("T-14 notice sent to %q, want release managers group oc_release_managers", msgs[0].ReceiveID)
	}

	// Verify T-14 alert in real alerts.Service is strictly `info` (inbox only, NOT warning/critical).
	alList, err := env.alerts.ListAlerts(env.ctx, "mem_owner", alerts.ListFilter{Kinds: []string{alerts.KindSigningExpiry}})
	if err != nil {
		t.Fatalf("ListAlerts: %v", err)
	}
	if len(alList.Alerts) != 1 || alList.Alerts[0].Severity != alerts.SeverityInfo {
		t.Fatalf("T-14 alert = %+v, want 1 info-level signing_expiry alert", alList.Alerts)
	}

	// Now add a fixture credential expiring in 6 days (T-7 bucket) via observed match metadata!
	env.devinfoSrc.MatchExpiries = []release.ObservedMatchExpiry{{
		ID:        "match_cert_6d",
		Kind:      "apple_distribution_cert",
		Path:      "match/TEAM123456/certs/distribution/6d.cer",
		AppKey:    "guild-hall",
		Platform:  "apple",
		ExpiresAt: env.clock.Now().Add(6 * 24 * time.Hour),
	}}
	res6d, err := env.svc.RunExpiryMonitor(env.ctx)
	if err != nil {
		t.Fatalf("RunExpiryMonitor (6d fixture): %v", err)
	}
	if len(res6d.StagedNotices) != 1 || res6d.StagedNotices[0].Level != release.LevelT7 {
		t.Fatalf("6d fixture staged notices = %+v, want 1 notice at level -7", res6d.StagedNotices)
	}
	if res6d.WarningCriticalCount != 1 {
		t.Fatalf("6d fixture WarningCriticalCount = %d, want 1", res6d.WarningCriticalCount)
	}

	// Verify real alerts.Service raised a `warning` signing_expiry alert routed to on-duty primary `mem_onduty`!
	alList2, err := env.alerts.ListAlerts(env.ctx, "mem_owner", alerts.ListFilter{
		Kinds:      []string{alerts.KindSigningExpiry},
		Severities: []string{alerts.SeverityWarning},
	})
	if err != nil {
		t.Fatalf("ListAlerts warning: %v", err)
	}
	if len(alList2.Alerts) != 1 || alList2.Alerts[0].SubjectRef != "match_cert_6d" || alList2.Alerts[0].RoutedTo != "mem_onduty" {
		t.Fatalf("expected 1 warning signing_expiry alert for match_cert_6d routed to mem_onduty, got %+v", alList2.Alerts)
	}

	// Verify Connect RPC SigningHandler.ListCredentialExpiries returns both items + Windows informational row.
	rpcHandler := release.NewSigningHandler(env.svc)
	rmCtx := identity.WithSession(env.ctx, identity.Session{MemberID: "mem_rm1", ClientKind: identity.ClientKindMacOS})
	rpcResp, err := rpcHandler.ListCredentialExpiries(rmCtx, &v1.ListCredentialExpiriesRequest{})
	if err != nil {
		t.Fatalf("RPC ListCredentialExpiries: %v", err)
	}
	if len(rpcResp.GetExpiries()) < 3 {
		t.Fatalf("RPC ListCredentialExpiries count = %d, want >= 3", len(rpcResp.GetExpiries()))
	}
}

// =========================================================================
// WP-122 (c): Windows provider `none` & `self_signed_test` -> informational state, ZERO warning/critical alerts
// =========================================================================

func TestWP122c_WindowsInformationalExpiryZeroWarningOrCriticalAlerts(t *testing.T) {
	env := newWP121Env(t, envOpts{})

	// Ensure team.yaml has no soon-expiring Apple membership so alerts come ONLY from Windows if misbehaving.
	checkProvider := func(provider string) {
		t.Helper()
		res, err := env.svc.RunExpiryMonitor(env.ctx)
		if err != nil {
			t.Fatalf("provider=%s RunExpiryMonitor: %v", provider, err)
		}
		if res.WindowsInfo == nil || !res.WindowsInfo.Informational {
			t.Fatalf("provider=%s WindowsInfo = %+v, want Informational=true", provider, res.WindowsInfo)
		}
		if res.WindowsInfo.MessageEN != "No production certificate configured" || res.WindowsInfo.MessageZH != "未配置正式证书" {
			t.Fatalf("provider=%s messages = (%q, %q), want canonical EN/zh-Hans strings",
				provider, res.WindowsInfo.MessageEN, res.WindowsInfo.MessageZH)
		}
		if res.WindowsInfo.Level != v1.ExpiryLevel_EXPIRY_LEVEL_INFORMATIONAL {
			t.Fatalf("provider=%s level = %v, want EXPIRY_LEVEL_INFORMATIONAL", provider, res.WindowsInfo.Level)
		}
		if res.WarningCriticalCount != 0 || len(res.StagedNotices) != 0 {
			t.Fatalf("provider=%s unexpectedly raised warning/critical (%d) or Feishu notices (%d)",
				provider, res.WarningCriticalCount, len(res.StagedNotices))
		}

		// Verify real alerts.Service has ZERO warning or critical alerts!
		alRes, err := env.alerts.ListAlerts(env.ctx, "mem_owner", alerts.ListFilter{
			Severities: []string{alerts.SeverityWarning, alerts.SeverityCritical},
		})
		if err != nil {
			t.Fatalf("ListAlerts: %v", err)
		}
		if len(alRes.Alerts) != 0 {
			t.Fatalf("provider=%s raised warning/critical alerts: %+v", provider, alRes.Alerts)
		}

		// Verify P19 timeline carries the informational Windows entry and ExpiringWithin30Days count is 0.
		winTimeline, _, err := env.svc.ListCredentialExpiries(env.ctx, v1.AppPlatform_APP_PLATFORM_WINDOWS)
		if err != nil {
			t.Fatalf("ListCredentialExpiries(WINDOWS): %v", err)
		}
		if len(winTimeline) != 1 || !winTimeline[0].Informational || winTimeline[0].MessageEN != "No production certificate configured" {
			t.Fatalf("provider=%s Windows timeline = %+v", provider, winTimeline)
		}
		sum30, err := env.svc.ExpiringWithin30Days(env.ctx)
		if err != nil {
			t.Fatalf("ExpiringWithin30Days: %v", err)
		}
		if sum30.Count != 0 {
			t.Fatalf("provider=%s informational state must NOT increment 30d expiry count, got %d", provider, sum30.Count)
		}
	}

	// 1. Default Windows provider `none`.
	checkProvider(signer.WindowsProviderNone)

	// 2. Switch Windows provider to `self_signed_test` strictly via settings.Registry.Set.
	entry, err := env.settings.GetEntry(env.ctx, settings.KeyWindowsSigningProvider)
	if err != nil {
		t.Fatalf("GetEntry windows provider: %v", err)
	}
	if _, err := env.settings.Set(env.ctx, settings.SetInput{
		Key:             settings.KeyWindowsSigningProvider,
		ValueJSON:       `"self_signed_test"`,
		ExpectedVersion: entry.Version,
		ActorID:         "mem_rm1",
		Roles:           []identity.Role{identity.RoleReleaseManager},
		Confirm:         true,
	}); err != nil {
		t.Fatalf("settings.Set windows provider self_signed_test: %v", err)
	}
	checkProvider(signer.WindowsProviderSelfSignedTest)
}

// =========================================================================
// WP-122 (d): Quarterly access review triggers on first Monday of quarter at 10:00
// =========================================================================

func TestWP122d_QuarterlyAccessReviewFirstMondayAt1000(t *testing.T) {
	// 2027-01-04 is the FIRST Monday of Q1 (January 2027). Start at 09:59:00 UTC!
	firstMonBefore := time.Date(2027, 1, 4, 9, 59, 0, 0, time.UTC)
	if firstMonBefore.Weekday() != time.Monday {
		t.Fatalf("sanity check failed: 2027-01-04 weekday = %v", firstMonBefore.Weekday())
	}

	env := newWP121Env(t, envOpts{startTime: firstMonBefore})
	if err := env.outbox.Start(env.ctx); err != nil {
		t.Fatalf("outbox.Start: %v", err)
	}
	defer env.outbox.Stop()

	// Seed an open guided checklist to verify it appears in the quarterly review inventory.
	if err := env.store.Tx(env.ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(env.ctx, `
			INSERT INTO checklist_run (id, kind, subject, started_by, started_at, status)
			VALUES ('chk_q1', 'add_release_manager', 'member:mem_rm2', 'mem_owner', ?, 'running')`,
			firstMonBefore.UnixMilli())
		return err
	}); err != nil {
		t.Fatalf("seed checklist_run: %v", err)
	}

	var fired atomic.Int32
	if err := env.scheduler.RegisterHandler(scheduler.JobQuarterlyAccessReview, func(ctx context.Context, _ scheduler.RunContext) error {
		fired.Add(1)
		_, err := env.svc.RunQuarterlyAccessReview(ctx)
		return err
	}); err != nil {
		t.Fatalf("RegisterHandler quarterly: %v", err)
	}

	// Tick at 09:59 -> must NOT fire yet.
	if err := env.scheduler.Tick(env.ctx); err != nil {
		t.Fatalf("tick 09:59: %v", err)
	}
	env.scheduler.WaitHandlers()
	if fired.Load() != 0 {
		t.Fatalf("quarterly review fired early at 09:59")
	}

	// Advance 2 minutes to 10:01 on Monday Jan 4, 2027 -> MUST fire!
	env.clock.Advance(2 * time.Minute)
	env.schedClock.Advance(2 * time.Minute)
	if err := env.scheduler.Tick(env.ctx); err != nil {
		t.Fatalf("tick 10:01: %v", err)
	}
	env.scheduler.WaitHandlers()
	if fired.Load() != 1 {
		t.Fatalf("quarterly review fired count = %d, want 1 on first Monday of quarter at 10:00", fired.Load())
	}

	// Wait for outbox delivery of quarterly access review card to hub owner (`ou_owner`).
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && len(env.fakeFeishu.SentMessages()) < 1 {
		time.Sleep(15 * time.Millisecond)
	}
	msgs := env.fakeFeishu.SentMessages()
	if len(msgs) != 1 || msgs[0].ReceiveID != "ou_owner" {
		t.Fatalf("expected 1 quarterly review card sent to owner ou_owner, got %+v", msgs)
	}
	rawCard, _ := json.Marshal(msgs[0].Card)
	if err := feishu.ValidateCardJSON(rawCard); err != nil {
		t.Fatalf("quarterly review card JSON invalid: %v", err)
	}
	for _, want := range []string{"2027-Q1", "RM One", "RM Two", "hub (hub)", "Reviewed"} {
		if !strings.Contains(string(rawCard), want) {
			t.Fatalf("quarterly review card missing %q:\n%s", want, string(rawCard))
		}
	}

	// Advance to second Monday of January (2027-01-11 10:01) -> MUST NOT fire again!
	secondMon := time.Date(2027, 1, 11, 10, 1, 0, 0, time.UTC)
	env.clock.Set(secondMon)
	env.schedClock.Set(secondMon)
	if err := env.scheduler.Tick(env.ctx); err != nil {
		t.Fatalf("tick second Monday: %v", err)
	}
	env.scheduler.WaitHandlers()
	if fired.Load() != 1 {
		t.Fatalf("quarterly review fired on second Monday of quarter! count=%d", fired.Load())
	}

	// Owner marks quarterly review Reviewed -> audited cleanly; non-owner non-super_admin refused.
	if err := env.svc.MarkQuarterlyReviewReviewed(env.ctx, "mem_lead", "2027-Q1", "nope"); !errors.Is(err, release.ErrPermissionDenied) {
		t.Fatalf("lead MarkQuarterlyReviewReviewed err = %v, want ErrPermissionDenied", err)
	}
	if err := env.svc.MarkQuarterlyReviewReviewed(env.ctx, "mem_owner", "2027-Q1", "all access verified"); err != nil {
		t.Fatalf("owner MarkQuarterlyReviewReviewed: %v", err)
	}

	// Verify hash-chained audit integrity across the entire test session!
	verRep, err := audit.Verify(env.ctx, env.store)
	if err != nil || !verRep.OK {
		t.Fatalf("audit.Verify failed: rep=%+v err=%v", verRep, err)
	}
}
