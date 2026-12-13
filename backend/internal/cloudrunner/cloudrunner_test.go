package cloudrunner_test

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/cloudrunner"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

type stubKeychain struct {
	key []byte
}

func newStubKeychain(t *testing.T) *stubKeychain {
	t.Helper()
	k := make([]byte, secrets.MasterKeySize)
	if _, err := rand.Read(k); err != nil {
		t.Fatalf("rand master key: %v", err)
	}
	return &stubKeychain{key: k}
}

func (k *stubKeychain) LoadMasterKey(_ context.Context) ([]byte, error) {
	return append([]byte(nil), k.key...), nil
}

type stubRoleChecker struct {
	admins      map[string]bool
	deactivated map[string]bool
}

func (r *stubRoleChecker) IsAdmin(_ context.Context, memberID string) (bool, error) {
	if r.deactivated[memberID] {
		return false, cloudrunner.ErrMemberDeactivated
	}
	return r.admins[memberID], nil
}

type stubAlertRaiser struct {
	mu     sync.Mutex
	alerts []cloudrunner.Alert
}

func (a *stubAlertRaiser) Raise(_ context.Context, al cloudrunner.Alert) error {
	a.mu.Lock()
	a.alerts = append(a.alerts, al)
	a.mu.Unlock()
	return nil
}

func (a *stubAlertRaiser) Snapshot() []cloudrunner.Alert {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]cloudrunner.Alert(nil), a.alerts...)
}

type fakeOtherDriver struct {
	mu         sync.Mutex
	dispatched []cloudrunner.DispatchRequest
	cancelled  []string
	failPoll   bool
	conclusion string
	logs       []byte
	queueSec   int64
	runSec     int64
	pollHook   func()
}

func (d *fakeOtherDriver) Provider() cloudrunner.Provider { return cloudrunner.ProviderOther }

func (d *fakeOtherDriver) CheckAccess(_ context.Context, cfg cloudrunner.DriverConfig) (cloudrunner.RepoCheckResult, error) {
	return cloudrunner.RepoCheckResult{Repository: cfg.Repository, DefaultBranch: "main"}, nil
}

func (d *fakeOtherDriver) Dispatch(_ context.Context, cfg cloudrunner.DriverConfig, req cloudrunner.DispatchRequest) (cloudrunner.RunRef, error) {
	d.mu.Lock()
	d.dispatched = append(d.dispatched, req)
	d.mu.Unlock()
	return cloudrunner.RunRef{Provider: cloudrunner.ProviderOther, Repository: cfg.Repository, RunID: "other_run_1"}, nil
}

func (d *fakeOtherDriver) Poll(_ context.Context, _ cloudrunner.DriverConfig, _ cloudrunner.RunRef) (cloudrunner.RunStatus, error) {
	if d.pollHook != nil {
		d.pollHook()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.failPoll {
		return cloudrunner.RunStatus{}, errors.New("simulated poll error")
	}
	conc := d.conclusion
	if conc == "" {
		conc = "success"
	}
	return cloudrunner.RunStatus{
		Status:       "completed",
		Conclusion:   conc,
		QueueSeconds: d.queueSec,
		RunSeconds:   d.runSec,
	}, nil
}

func (d *fakeOtherDriver) Logs(_ context.Context, _ cloudrunner.DriverConfig, _ cloudrunner.RunRef) ([]byte, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]byte(nil), d.logs...), nil
}

func (d *fakeOtherDriver) Artifacts(_ context.Context, _ cloudrunner.DriverConfig, _ cloudrunner.RunRef) ([]cloudrunner.DownloadedArtifact, error) {
	return nil, nil
}

func (d *fakeOtherDriver) Cancel(_ context.Context, _ cloudrunner.DriverConfig, ref cloudrunner.RunRef) error {
	d.mu.Lock()
	d.cancelled = append(d.cancelled, ref.RunID)
	d.mu.Unlock()
	return nil
}

func TestParseCostPerMinuteMicro(t *testing.T) {
	cases := []struct {
		note   string
		want   int64
		wantOK bool
	}{
		{"0.008", 8000, true},
		{"$0.008/min", 8000, true},
		{"0.008 USD/min", 8000, true},
		{"0.08 USD per minute", 80000, true},
		{"¥0.06/min", 60000, true},
		{"$0.16 per min", 160000, true},
		{"1.5/minutes", 1500000, true},
		{"", 0, false},
		{"0", 0, false},
		{"-0.05/min", 0, false},
		{"GitHub Actions pricing — see docs", 0, false},
		{"macOS 10x, Windows 2x", 0, false},
	}
	for _, tc := range cases {
		got, ok := cloudrunner.ParseCostPerMinuteMicro(tc.note)
		if ok != tc.wantOK || got != tc.want {
			t.Errorf("ParseCostPerMinuteMicro(%q) = (%d, %v), want (%d, %v)", tc.note, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestCloudRefNameAndSigningGuard(t *testing.T) {
	ref, err := cloudrunner.CloudRefName("job_01JTEST12345")
	if err != nil || ref != "refs/guildhall/cloud/job_01JTEST12345" {
		t.Fatalf("CloudRefName valid = (%q, %v)", ref, err)
	}
	for _, bad := range []string{"", "../escape", "a/b", "job..bad", "-leading"} {
		if _, err := cloudrunner.CloudRefName(bad); err == nil {
			t.Errorf("CloudRefName(%q) expected error, got nil", bad)
		}
	}

	if !cloudrunner.IsSigningJob(buildq.KindRelease, false) {
		t.Error("release must be treated as signing job")
	}
	if !cloudrunner.IsSigningJob(buildq.KindUpload, false) {
		t.Error("upload must be treated as signing job")
	}
	if !cloudrunner.IsSigningJob(buildq.KindSigningMaintenance, false) {
		t.Error("signing_maintenance must be treated as signing job")
	}
	if !cloudrunner.IsSigningJob(buildq.KindPackage, true) {
		t.Error("signed package must be treated as signing job")
	}
	if cloudrunner.IsSigningJob(buildq.KindWindows, false) {
		t.Error("unsigned windows compile must NOT be treated as signing job")
	}
	if cloudrunner.IsSigningJob(buildq.KindUITest, false) {
		t.Error("unsigned ui-test must NOT be treated as signing job")
	}
}

func TestValidationRolesClientGateAndVersionConflict(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	clk := testkit.NewClock(time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC))

	st, err := store.Open(ctx, store.Options{Path: filepath.Join(dir, "guild.db"), CacheSizeBytes: 8 << 20, Now: clk.Now})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	secStore, err := secrets.Open(ctx, secrets.Options{
		Dir:      filepath.Join(dir, "secrets"),
		Keychain: newStubKeychain(t),
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("open secrets: %v", err)
	}
	t.Cleanup(func() { _ = secStore.Close() })

	aud, err := audit.Open(st, audit.Options{Dir: filepath.Join(dir, "audit"), SegmentFsync: -1, Now: clk.Now})
	if err != nil {
		t.Fatalf("open audit: %v", err)
	}
	t.Cleanup(func() { _ = aud.Close() })

	fg := testkit.NewFakeGitHub(clk.Now)
	t.Cleanup(fg.Close)
	fg.AddRepo("acme", "guild-cloud-runner", "main", true)

	roles := &stubRoleChecker{
		admins:      map[string]bool{"mem_admin": true},
		deactivated: map[string]bool{"mem_dead": true},
	}

	svc, err := cloudrunner.New(cloudrunner.Config{
		GitHubAPIBase: fg.URL(),
		PollInterval:  5 * time.Millisecond,
	}, cloudrunner.Deps{
		Store:   st,
		Secrets: secStore,
		Audit:   cloudrunner.NewAuditLogSink(aud),
		Roles:   roles,
		Now:     clk.Now,
	})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	t.Cleanup(func() { _ = svc.Close() })

	adminDesktop := cloudrunner.ActorContext{MemberID: "mem_admin", ClientKind: identity.ClientKindMacOS, DeviceID: "dev_mac"}
	adminH5 := cloudrunner.ActorContext{MemberID: "mem_admin", ClientKind: identity.ClientKindH5, DeviceID: "dev_h5"}
	devDesktop := cloudrunner.ActorContext{MemberID: "mem_dev", ClientKind: identity.ClientKindMacOS, DeviceID: "dev_dev"}
	deadActor := cloudrunner.ActorContext{MemberID: "mem_dead", ClientKind: identity.ClientKindMacOS}

	// Non-admin refused on List and Save.
	if _, err := svc.ListRunners(ctx, devDesktop); !errors.Is(err, cloudrunner.ErrRoleDenied) {
		t.Fatalf("expected ErrRoleDenied for developer list, got %v", err)
	}
	if _, err := svc.ListRunners(ctx, deadActor); !errors.Is(err, cloudrunner.ErrMemberDeactivated) {
		t.Fatalf("expected ErrMemberDeactivated, got %v", err)
	}
	// Mobile/H5 allowed on List (read-only), refused on mutations with desktop_required.
	if list, err := svc.ListRunners(ctx, adminH5); err != nil || len(list) != 0 {
		t.Fatalf("H5 admin read-only list = (%d, %v), want (0, nil)", len(list), err)
	}
	tok := secrets.NewSecret("ghp_0123456789abcdefghij1234567890")
	if _, err := svc.SaveCloudRunner(ctx, cloudrunner.SaveRunnerInput{
		Actor: adminH5, Name: "gha-win", Provider: cloudrunner.ProviderGitHubActions,
		Repository: "acme/guild-cloud-runner", Token: &tok,
	}); !errors.Is(err, cloudrunner.ErrDesktopRequired) {
		t.Fatalf("expected ErrDesktopRequired on H5 Save, got %v", err)
	}

	// Validation: missing token on create -> secret_required.
	if _, err := svc.SaveCloudRunner(ctx, cloudrunner.SaveRunnerInput{
		Actor: adminDesktop, Name: "gha-win", Provider: cloudrunner.ProviderGitHubActions,
		Repository: "acme/guild-cloud-runner",
	}); cloudrunner.ReasonOf(err) != cloudrunner.ReasonSecretRequired {
		t.Fatalf("expected secret_required, got %v", err)
	}

	// Validation: invalid repository format -> url_invalid.
	tok2 := secrets.NewSecret("ghp_0123456789abcdefghij1234567890")
	if _, err := svc.SaveCloudRunner(ctx, cloudrunner.SaveRunnerInput{
		Actor: adminDesktop, Name: "gha-win", Provider: cloudrunner.ProviderGitHubActions,
		Repository: "https://github.com/acme/repo", Token: &tok2,
	}); cloudrunner.ReasonOf(err) != cloudrunner.ReasonURLInvalid {
		t.Fatalf("expected url_invalid, got %v", err)
	}

	// Validation: non-positive spend cap refused (R50: only nil = Unlimited, never 0).
	zeroCap := int64(0)
	tok3 := secrets.NewSecret("ghp_0123456789abcdefghij1234567890")
	if _, err := svc.SaveCloudRunner(ctx, cloudrunner.SaveRunnerInput{
		Actor: adminDesktop, Name: "gha-win", Provider: cloudrunner.ProviderGitHubActions,
		Repository: "acme/guild-cloud-runner", Token: &tok3, SpendCapMicro: &zeroCap,
	}); err == nil {
		t.Fatal("expected error for spend_cap_micro=0")
	}

	// Create valid runner (default labels applied when empty, starts disabled).
	tokCreate := secrets.NewSecret("ghp_validTokenSecret1234567890abcdef")
	created, err := svc.SaveCloudRunner(ctx, cloudrunner.SaveRunnerInput{
		Actor: adminDesktop, Name: "gha-win", Provider: cloudrunner.ProviderGitHubActions,
		Repository: "acme/guild-cloud-runner", Token: &tokCreate, CostPerMinuteNote: "$0.008/min",
	})
	if err != nil {
		t.Fatalf("SaveCloudRunner create: %v", err)
	}
	if !strings.HasPrefix(created.ID, "clr_") || created.Version != 1 || created.Enabled || !created.SecretSet {
		t.Fatalf("unexpected created runner: %+v", created)
	}
	if len(created.Labels) != 2 {
		t.Fatalf("expected default labels, got %v", created.Labels)
	}

	// Duplicate name refused with ErrAlreadyExists.
	tokDup := secrets.NewSecret("ghp_otherTokenSecret1234567890abcdef")
	if _, err := svc.SaveCloudRunner(ctx, cloudrunner.SaveRunnerInput{
		Actor: adminDesktop, Name: "gha-win", Provider: cloudrunner.ProviderGitHubActions,
		Repository: "acme/guild-cloud-runner", Token: &tokDup,
	}); !errors.Is(err, cloudrunner.ErrAlreadyExists) {
		t.Fatalf("expected ErrAlreadyExists, got %v", err)
	}

	// Enabling before passing smoke test refused with runner_untested.
	if _, err := svc.SetCloudRunnerEnabled(ctx, cloudrunner.SetEnabledInput{
		Actor: adminDesktop, ID: created.ID, Enabled: true,
	}); !errors.Is(err, cloudrunner.ErrRunnerUntested) {
		t.Fatalf("expected ErrRunnerUntested before smoke test, got %v", err)
	}

	// Update without token preserves existing secret and increments version.
	updated, err := svc.SaveCloudRunner(ctx, cloudrunner.SaveRunnerInput{
		Actor: adminDesktop, ID: created.ID, Name: "gha-win-2", Provider: cloudrunner.ProviderGitHubActions,
		Repository: "acme/guild-cloud-runner", Labels: []string{"windows-latest"},
		CostPerMinuteNote: "$0.008/min", ExpectedVersion: 1,
	})
	if err != nil {
		t.Fatalf("SaveCloudRunner update: %v", err)
	}
	if updated.Version != 2 || !updated.SecretSet || len(updated.Labels) != 1 || updated.Labels[0] != "windows-latest" {
		t.Fatalf("unexpected updated runner: %+v", updated)
	}

	// Stale expected_version returns aborted/version_conflict with serialized current CloudRunner.
	_, err = svc.SaveCloudRunner(ctx, cloudrunner.SaveRunnerInput{
		Actor: adminDesktop, ID: created.ID, Name: "gha-win-stale", Provider: cloudrunner.ProviderGitHubActions,
		Repository: "acme/guild-cloud-runner", ExpectedVersion: 1,
	})
	if !errors.Is(err, cloudrunner.ErrVersionConflict) {
		t.Fatalf("expected ErrVersionConflict, got %v", err)
	}
	ce := cloudrunner.ToConnectError(err)
	if ce.Code() != connect.CodeAborted {
		t.Fatalf("expected CodeAborted, got %v", ce.Code())
	}
	var domErr *cloudrunner.Error
	if !errors.As(err, &domErr) || len(domErr.CurrentEntity) == 0 {
		t.Fatalf("expected CurrentEntity on version conflict error")
	}
	var curProto v1.CloudRunner
	if uerr := proto.Unmarshal(domErr.CurrentEntity, &curProto); uerr != nil || curProto.GetVersion() != 2 {
		t.Fatalf("unmarshal CurrentEntity = (%+v, %v), want version 2", &curProto, uerr)
	}

	// Audit hash chain must verify cleanly.
	vrep, err := audit.VerifyFull(ctx, st, audit.VerifyOptions{AuditDir: filepath.Join(dir, "audit"), RequireSegments: true})
	if err != nil || !vrep.OK {
		t.Fatalf("audit.VerifyFull failed: %+v, err=%v", vrep, err)
	}
}

func TestOtherProviderPortAndFailedTestAlert(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	clk := testkit.NewClock(time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC))

	st, err := store.Open(ctx, store.Options{Path: filepath.Join(dir, "guild.db"), CacheSizeBytes: 8 << 20, Now: clk.Now})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	secStore, err := secrets.Open(ctx, secrets.Options{Dir: filepath.Join(dir, "secrets"), Keychain: newStubKeychain(t), Now: clk.Now})
	if err != nil {
		t.Fatalf("open secrets: %v", err)
	}
	t.Cleanup(func() { _ = secStore.Close() })

	alertSink := &stubAlertRaiser{}
	reg := metrics.NewRegistry(metrics.Options{})
	promMet, err := cloudrunner.NewPrometheusMetrics(reg)
	if err != nil {
		t.Fatalf("register metrics: %v", err)
	}

	svc, err := cloudrunner.New(cloudrunner.Config{PollInterval: 5 * time.Millisecond}, cloudrunner.Deps{
		Store:   st,
		Secrets: secStore,
		Alerts:  alertSink,
		Metrics: promMet,
		Now:     clk.Now,
	})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	t.Cleanup(func() { _ = svc.Close() })

	admin := cloudrunner.ActorContext{MemberID: "mem_admin", ClientKind: identity.ClientKindMacOS}

	// Create `other` runner with NO driver registered yet.
	other, err := svc.SaveCloudRunner(ctx, cloudrunner.SaveRunnerInput{
		Actor: admin, Name: "buildkite-custom", Provider: cloudrunner.ProviderOther,
		Repository: "org/pipeline", Labels: []string{"windows-latest"},
	})
	if err != nil {
		t.Fatalf("save other runner: %v", err)
	}

	// Test without driver fails cleanly with admin.cloud.noDriver and raises cloud_runner_failed alert.
	tr, err := svc.TestCloudRunner(ctx, cloudrunner.TestRunnerInput{Actor: admin, ID: other.ID})
	if err != nil {
		t.Fatalf("TestCloudRunner(other): %v", err)
	}
	if tr.Passed || len(tr.Result.Checks) == 0 || tr.Result.Checks[0].Facts["i18n_key"] != "admin.cloud.noDriver" {
		t.Fatalf("expected failed noDriver test result, got %+v", tr)
	}
	if gotAlerts := alertSink.Snapshot(); len(gotAlerts) != 1 || gotAlerts[0].Kind != cloudrunner.AlertKindCloudRunnerFailed {
		t.Fatalf("expected 1 cloud_runner_failed alert on failed test, got %+v", gotAlerts)
	}

	// Register custom ProviderOther driver -> test passes, enable succeeds, ExecuteJob runs and bills minutes!
	drv := &fakeOtherDriver{
		conclusion: "success",
		logs:       []byte("custom cloud build ok\n"),
		queueSec:   3,
		runSec:     125, // 3 billed minutes (ceil(125/60))
	}
	if err := svc.RegisterDriver(drv); err != nil {
		t.Fatalf("RegisterDriver: %v", err)
	}

	tr2, err := svc.TestCloudRunner(ctx, cloudrunner.TestRunnerInput{Actor: admin, ID: other.ID})
	if err != nil || !tr2.Passed || tr2.StartedAfterSeconds != 3 {
		t.Fatalf("TestCloudRunner(other with driver) = (%+v, %v)", tr2, err)
	}
	if _, err := svc.SetCloudRunnerEnabled(ctx, cloudrunner.SetEnabledInput{Actor: admin, ID: other.ID, Enabled: true}); err != nil {
		t.Fatalf("enable other runner: %v", err)
	}
	if enabled, err := svc.CloudEnabled(ctx); err != nil || !enabled {
		t.Fatalf("CloudEnabled = (%v, %v), want true", enabled, err)
	}

	execRes, err := svc.ExecuteJob(ctx, other.ID, &buildq.ClaimedJob{
		JobID:     "job_other_1",
		Kind:      buildq.KindWindows,
		Cmd:       "msbuild /p:Configuration=Release",
		SrcCommit: "abc1234567890",
	})
	if err != nil || execRes.State != buildq.StateSucceeded || execRes.BilledMinutes != 3 {
		t.Fatalf("ExecuteJob(other) = (%+v, %v), want Succeeded with 3 billed minutes", execRes, err)
	}

	var buf bytes.Buffer
	if err := reg.WriteText(&buf); err != nil {
		t.Fatalf("write metrics: %v", err)
	}
	text := buf.String()
	for _, want := range []string{
		`guild_cloud_runner_jobs_total{runner="buildkite-custom",result="succeeded"} 1`,
		`guild_cloud_runner_minutes_total{runner="buildkite-custom"} 3`,
		`guild_cloud_runner_queue_to_start_seconds_count 2`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("metrics output missing %q:\n%s", want, text)
		}
	}
}

func TestZipLogExtractionAndTokenScrubbing(t *testing.T) {
	ctx := context.Background()
	const secretToken = "ghp_SuperSecretCloudRunnerToken9876543210"

	// Build a ZIP archive mimicking real GitHub Actions /actions/runs/{id}/logs response.
	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)
	f1, _ := zw.Create("1_checkout.txt")
	_, _ = io.WriteString(f1, "Checkout complete\n")
	f2, _ := zw.Create("2_build.txt")
	_, _ = io.WriteString(f2, "Leaked token="+secretToken+" and sk-ant-abcdefghijklmnop1234\nBuild OK\n")
	_ = zw.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+secretToken {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/logs") {
			w.Header().Set("Content-Type", "application/zip")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(zipBuf.Bytes())
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	drv := cloudrunner.NewGitHubActionsDriver(cloudrunner.GitHubDriverOptions{APIBase: srv.URL})
	logs, err := drv.Logs(ctx, cloudrunner.DriverConfig{
		Repository: "acme/cloud-runner",
		Token:      secretToken,
	}, cloudrunner.RunRef{
		Provider:   cloudrunner.ProviderGitHubActions,
		Repository: "acme/cloud-runner",
		RunID:      "42",
	})
	if err != nil {
		t.Fatalf("Logs: %v", err)
	}
	s := string(logs)
	if !strings.Contains(s, "Checkout complete") || !strings.Contains(s, "Build OK") {
		t.Fatalf("expected extracted zip log entries, got %q", s)
	}
	if strings.Contains(s, secretToken) || strings.Contains(s, "sk-ant-") {
		t.Fatalf("secret leaked in extracted logs: %q", s)
	}
	if !strings.Contains(s, "[REDACTED:TOKEN]") || !strings.Contains(s, "[REDACTED:API_KEY]") {
		t.Fatalf("expected redaction markers in logs, got %q", s)
	}
}

func TestMonthlySpendIsolatesCalendarMonths(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	clk := testkit.NewClock(time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC))

	st, err := store.Open(ctx, store.Options{Path: filepath.Join(dir, "guild.db"), CacheSizeBytes: 8 << 20, Now: clk.Now})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	secStore, err := secrets.Open(ctx, secrets.Options{Dir: filepath.Join(dir, "secrets"), Keychain: newStubKeychain(t), Now: clk.Now})
	if err != nil {
		t.Fatalf("open secrets: %v", err)
	}
	t.Cleanup(func() { _ = secStore.Close() })

	svc, err := cloudrunner.New(cloudrunner.Config{}, cloudrunner.Deps{
		Store:   st,
		Secrets: secStore,
		Now:     clk.Now,
	})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	t.Cleanup(func() { _ = svc.Close() })

	admin := cloudrunner.ActorContext{MemberID: "mem_admin", ClientKind: identity.ClientKindMacOS}
	cap10 := int64(10)
	tok := secrets.NewSecret("ghp_monthBoundaryToken1234567890abcdef")
	r, err := svc.SaveCloudRunner(ctx, cloudrunner.SaveRunnerInput{
		Actor: admin, Name: "gha-month", Provider: cloudrunner.ProviderGitHubActions,
		Repository: "acme/runner", Token: &tok, SpendCapMicro: &cap10,
	})
	if err != nil {
		t.Fatalf("save runner: %v", err)
	}

	// Record 15 minutes in November -> cap reached in November.
	novRunner, err := svc.RecordRunnerMinutes(ctx, r.ID, "job_nov", "org_1", 15)
	if err != nil || !novRunner.CapReached || novRunner.MonthMinutes != 15 {
		t.Fatalf("November runner = (%+v, %v), want CapReached=true MonthMinutes=15", novRunner, err)
	}

	// Advance clock to December 1 -> monthly spend resets to 0 and runner is no longer capped!
	clk.Set(time.Date(2026, 12, 1, 0, 5, 0, 0, time.UTC))
	decRunner, err := svc.GetRunner(ctx, r.ID)
	if err != nil || decRunner.CapReached || decRunner.MonthMinutes != 0 || decRunner.SpendMonthMicro != 0 {
		t.Fatalf("December runner = (%+v, %v), want CapReached=false MonthMinutes=0", decRunner, err)
	}
}

func TestFailedJobCancelWatchTestRunningAndBackgroundWorker(t *testing.T) {
	env := newWP191Env(t)
	ctx := env.ctx
	rpcCtx := adminRPCCtx("mem_admin", identity.ClientKindMacOS)

	// 1. Add runner with WRONG token -> TestCloudRunner fails cleanly, raises cloud_runner_failed alert,
	//    persists failed last_test_result, refuses enable with runner_untested, and NEVER leaks bad token.
	const badToken = "ghp_BadTokenMustNeverLeak1234567890abcd"
	badResp, err := env.rpc.SaveCloudRunner(rpcCtx, &v1.SaveCloudRunnerRequest{
		IdempotencyKey: "idem_bad_tok",
		Name:           "gha-bad-token",
		Provider:       v1.CloudRunnerProvider_CLOUD_RUNNER_PROVIDER_GITHUB_ACTIONS,
		Repository:     "acme/guildhall-cloud-runner",
		Labels:         []string{"windows-latest"},
		Token:          proto.String(badToken),
	})
	if err != nil {
		t.Fatalf("SaveCloudRunner(bad): %v", err)
	}
	badID := badResp.GetRunner().GetId()
	badTest, err := env.svc.TestCloudRunner(ctx, cloudrunner.TestRunnerInput{
		Actor: cloudrunner.ActorContext{MemberID: "mem_admin", ClientKind: identity.ClientKindMacOS},
		ID:    badID,
	})
	if err != nil {
		t.Fatalf("TestCloudRunner(bad): %v", err)
	}
	if badTest.Passed || badTest.Result.State != "failed" {
		t.Fatalf("expected failed test for bad token, got %+v", badTest)
	}
	if strings.Contains(badTest.Result.Summary, badToken) {
		t.Fatalf("bad token leaked into test summary: %q", badTest.Result.Summary)
	}
	if _, err := env.svc.SetCloudRunnerEnabled(ctx, cloudrunner.SetEnabledInput{
		Actor: cloudrunner.ActorContext{MemberID: "mem_admin", ClientKind: identity.ClientKindMacOS},
		ID:    badID, Enabled: true,
	}); !errors.Is(err, cloudrunner.ErrRunnerUntested) {
		t.Fatalf("expected ErrRunnerUntested after failed smoke test, got %v", err)
	}

	// Replace token with valid token -> test passes -> enable.
	curBad, _ := env.svc.GetRunner(ctx, badID)
	if _, err := env.rpc.SaveCloudRunner(rpcCtx, &v1.SaveCloudRunnerRequest{
		IdempotencyKey:  "idem_fix_tok",
		Id:              proto.String(badID),
		Name:            curBad.Name,
		Provider:        v1.CloudRunnerProvider_CLOUD_RUNNER_PROVIDER_GITHUB_ACTIONS,
		Repository:      curBad.Repository,
		Labels:          curBad.Labels,
		Token:           proto.String(wp191SecretToken),
		ExpectedVersion: curBad.Version,
	}); err != nil {
		t.Fatalf("replace token: %v", err)
	}

	// 2. Concurrent TestCloudRunner while a test is in flight -> ErrTestRunning (`test_running`).
	env.gh.SetBlockRuns(true)
	t1, err := env.rpc.TestCloudRunner(rpcCtx, &v1.TestCloudRunnerRequest{
		IdempotencyKey: "idem_conc_test_1",
		Id:             badID,
	})
	if err != nil {
		t.Fatalf("start concurrent test 1: %v", err)
	}
	if _, err := env.svc.StartTestCloudRunner(ctx, cloudrunner.TestRunnerInput{
		Actor: cloudrunner.ActorContext{MemberID: "mem_admin", ClientKind: identity.ClientKindMacOS},
		ID:    badID,
	}); !errors.Is(err, cloudrunner.ErrTestRunning) {
		t.Fatalf("expected ErrTestRunning for overlapping test, got %v", err)
	}
	env.gh.ReleaseAllRuns("success")
	env.gh.SetBlockRuns(false)
	t1Res, err := env.svc.WaitTest(ctx, t1.GetTestId())
	if err != nil || !t1Res.Passed {
		t.Fatalf("WaitTest(t1) = (%+v, %v), want passed", t1Res, err)
	}
	if _, err := env.rpc.SetCloudRunnerEnabled(rpcCtx, &v1.SetCloudRunnerEnabledRequest{
		IdempotencyKey: "idem_en_fixed",
		Id:             badID,
		Enabled:        true,
	}); err != nil {
		t.Fatalf("enable fixed runner: %v", err)
	}

	// 3. Failed cloud job raises cloud_runner_failed warning alert, cleans up ref, and marks job Failed.
	env.gh.SetOutcome("failure", "==> msbuild error CS1002\n", 2, 65)
	failJob, err := env.queue.Submit(ctx, buildq.SubmitSpec{
		Kind:      buildq.KindWindows,
		ProjectID: "prj_win",
		ThreadID:  "thr_win_fail",
		Cmd:       "dotnet build broken.sln",
	})
	if err != nil {
		t.Fatalf("submit failing job: %v", err)
	}
	execFail, claimed, err := env.svc.DispatchNext(ctx)
	if err != nil || !claimed || execFail == nil {
		t.Fatalf("DispatchNext(fail) = (%+v, %v, %v)", execFail, claimed, err)
	}
	if execFail.State != buildq.StateFailed || execFail.EndReason != cloudrunner.EndReasonCloudJobFailed || !execFail.RefCleanedUp {
		t.Fatalf("unexpected failed execution result: %+v", execFail)
	}
	gotJob, err := env.queue.GetJob(ctx, failJob.ID)
	if err != nil || gotJob.State != buildq.StateFailed {
		t.Fatalf("GetJob(fail) = (%+v, %v), want StateFailed", gotJob, err)
	}

	// 4. Mid-flight buildq.Cancel propagates cancellation to GitHub Actions run and finishes Cancelled.
	env.gh.SetOutcome("success", "==> building...\n", 1, 30)
	env.gh.SetBlockRuns(true)
	cancelJob, err := env.queue.Submit(ctx, buildq.SubmitSpec{
		Kind:      buildq.KindWindows,
		ProjectID: "prj_win",
		ThreadID:  "thr_win_cancel",
		Cmd:       "dotnet build cancelme.sln",
	})
	if err != nil {
		t.Fatalf("submit cancel job: %v", err)
	}
	claimedCancel, err := env.queue.TryClaimForCloud(ctx, badID)
	if err != nil || claimedCancel == nil {
		t.Fatalf("TryClaimForCloud(cancel) = (%+v, %v)", claimedCancel, err)
	}
	cancelDone := make(chan cloudrunner.ExecutionResult, 1)
	go func() {
		r, _ := env.svc.ExecuteJob(ctx, badID, claimedCancel)
		cancelDone <- r
	}()
	deadline := time.Now().Add(3 * time.Second)
	for {
		var saw bool
		for _, rn := range env.gh.Runs() {
			if rn.Inputs["job_id"] == cancelJob.ID {
				saw = true
				break
			}
		}
		if saw {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for cancellable job dispatch")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := env.queue.Cancel(ctx, cancelJob.ID, "mem_admin", "user cancelled", "idem_cancel_live"); err != nil {
		t.Fatalf("Cancel live cloud job: %v", err)
	}
	cRes := <-cancelDone
	if cRes.State != buildq.StateCancelled || !cRes.RefCleanedUp {
		t.Fatalf("cancelled cloud job result = %+v, want Cancelled with RefCleanedUp=true", cRes)
	}

	// 5. Background worker Start()/Close() automatically drains a queued Windows job!
	env.gh.SetBlockRuns(false)
	env.gh.SetOutcome("success", "==> worker auto-dispatched ok\n", 1, 15)
	if err := env.svc.Start(ctx); err != nil {
		t.Fatalf("Start worker: %v", err)
	}
	bgJob, err := env.queue.Submit(ctx, buildq.SubmitSpec{
		Kind:      buildq.KindWindows,
		ProjectID: "prj_win",
		ThreadID:  "thr_win_bg",
		Cmd:       "dotnet build auto.sln",
	})
	if err != nil {
		t.Fatalf("submit bg job: %v", err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		j, gerr := env.queue.GetJob(ctx, bgJob.ID)
		if gerr == nil && j.State == buildq.StateSucceeded {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for background worker to finish %s (last=%+v)", bgJob.ID, j)
		}
		time.Sleep(15 * time.Millisecond)
	}
	if err := env.svc.Close(); err != nil {
		t.Fatalf("Close worker: %v", err)
	}
}
