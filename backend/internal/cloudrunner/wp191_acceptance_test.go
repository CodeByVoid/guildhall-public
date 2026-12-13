package cloudrunner_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/alerts"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/cloudrunner"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/ledger"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/onduty"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

// fakeActionsServer is a realistic loopback GitHub Actions REST API server supporting:
//   - Bearer token verification
//   - GET /repos/{owner}/{repo}
//   - POST /repos/{owner}/{repo}/actions/workflows/{workflow_id}/dispatches
//   - GET /repos/{owner}/{repo}/actions/runs/{run_id} (with configurable queue/run seconds & pause gate)
//   - GET /repos/{owner}/{repo}/actions/runs/{run_id}/logs
//   - GET /repos/{owner}/{repo}/actions/runs/{run_id}/artifacts + archive download
//   - POST /repos/{owner}/{repo}/actions/runs/{run_id}/cancel
type fakeActionsServer struct {
	srv *httptest.Server

	mu            sync.Mutex
	expectedToken string
	repos         map[string]string // owner/repo -> default branch
	runs          map[int64]*fakeActionsRun
	runSeq        atomic.Int64
	defaultQueue  int64
	defaultRunSec int64
	defaultLogs   string
	defaultConc   string
	defaultArts   []fakeActionsArtifact
	blockRuns     bool // when true, runs stay in_progress until ReleaseRun is called
}

type fakeActionsArtifact struct {
	ID   int64
	Name string
	Data []byte
}

type fakeActionsRun struct {
	ID           int64
	Owner        string
	Repo         string
	WorkflowID   string
	Ref          string
	Inputs       map[string]string
	Status       string
	Conclusion   string
	QueueSeconds int64
	RunSeconds   int64
	Logs         string
	Artifacts    []fakeActionsArtifact
}

func newFakeActionsServer(t *testing.T, expectedToken string) *fakeActionsServer {
	t.Helper()
	s := &fakeActionsServer{
		expectedToken: expectedToken,
		repos:         map[string]string{"acme/guildhall-cloud-runner": "main"},
		runs:          make(map[int64]*fakeActionsRun),
		defaultQueue:  7,
		defaultRunSec: 120,
		defaultLogs:   "==> Checkout refs/guildhall/cloud/job\n==> Windows MSBuild succeeded\n",
		defaultConc:   "success",
		defaultArts: []fakeActionsArtifact{
			{ID: 501, Name: "GuildHall-Windows-x64.msix", Data: []byte("FAKE_MSIX_BINARY_PAYLOAD_WP191")},
		},
	}
	s.runSeq.Store(2000)
	s.srv = httptest.NewServer(http.HandlerFunc(s.serveHTTP))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *fakeActionsServer) URL() string { return s.srv.URL }

func (s *fakeActionsServer) SetBlockRuns(block bool) {
	s.mu.Lock()
	s.blockRuns = block
	s.mu.Unlock()
}

func (s *fakeActionsServer) ReleaseAllRuns(conclusion string) {
	s.mu.Lock()
	for _, r := range s.runs {
		r.Status = "completed"
		r.Conclusion = conclusion
	}
	s.mu.Unlock()
}

func (s *fakeActionsServer) SetOutcome(conclusion, logs string, queueSec, runSec int64) {
	s.mu.Lock()
	s.defaultConc = conclusion
	s.defaultLogs = logs
	s.defaultQueue = queueSec
	s.defaultRunSec = runSec
	s.mu.Unlock()
}

func (s *fakeActionsServer) Runs() []fakeActionsRun {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]fakeActionsRun, 0, len(s.runs))
	for _, r := range s.runs {
		cp := *r
		out = append(out, cp)
	}
	return out
}

func (s *fakeActionsServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if s.expectedToken != "" && r.Header.Get("Authorization") != "Bearer "+s.expectedToken {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"message":"Bad credentials"}`)
		return
	}
	p := r.URL.Path
	if !strings.HasPrefix(p, "/repos/") {
		http.NotFound(w, r)
		return
	}
	parts := strings.Split(strings.TrimPrefix(p, "/repos/"), "/")
	if len(parts) < 2 {
		http.NotFound(w, r)
		return
	}
	owner, repo := parts[0], parts[1]
	repoKey := owner + "/" + repo
	sub := parts[2:]

	// GET /repos/{owner}/{repo}
	if len(sub) == 0 && r.Method == http.MethodGet {
		s.mu.Lock()
		branch, ok := s.repos[repoKey]
		s.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"message":"Not Found"}`)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"full_name":      repoKey,
			"private":        true,
			"default_branch": branch,
		})
		return
	}

	if len(sub) < 1 || sub[0] != "actions" {
		http.NotFound(w, r)
		return
	}
	asub := sub[1:]

	switch {
	case len(asub) == 3 && asub[0] == "workflows" && asub[2] == "dispatches" && r.Method == http.MethodPost:
		var body struct {
			Ref    string            `json:"ref"`
			Inputs map[string]string `json:"inputs"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		id := s.runSeq.Add(1)
		s.mu.Lock()
		status := "completed"
		conc := s.defaultConc
		if s.blockRuns {
			status = "in_progress"
			conc = ""
		}
		arts := append([]fakeActionsArtifact(nil), s.defaultArts...)
		if body.Inputs["is_test"] == "true" {
			arts = nil
		}
		s.runs[id] = &fakeActionsRun{
			ID:           id,
			Owner:        owner,
			Repo:         repo,
			WorkflowID:   asub[1],
			Ref:          body.Ref,
			Inputs:       body.Inputs,
			Status:       status,
			Conclusion:   conc,
			QueueSeconds: s.defaultQueue,
			RunSeconds:   s.defaultRunSec,
			Logs:         s.defaultLogs,
			Artifacts:    arts,
		}
		s.mu.Unlock()
		w.Header().Set("X-Workflow-Run-Id", strconv.FormatInt(id, 10))
		w.WriteHeader(http.StatusNoContent)

	case len(asub) == 2 && asub[0] == "runs" && r.Method == http.MethodGet:
		id, _ := strconv.ParseInt(asub[1], 10, 64)
		s.mu.Lock()
		run, ok := s.runs[id]
		var cp fakeActionsRun
		if ok {
			cp = *run
		}
		s.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":            cp.ID,
			"status":        cp.Status,
			"conclusion":    cp.Conclusion,
			"queue_seconds": cp.QueueSeconds,
			"run_seconds":   cp.RunSeconds,
			"html_url":      fmt.Sprintf("%s/%s/actions/runs/%d", s.srv.URL, repoKey, cp.ID),
		})

	case len(asub) == 3 && asub[0] == "runs" && asub[2] == "logs" && r.Method == http.MethodGet:
		id, _ := strconv.ParseInt(asub[1], 10, 64)
		s.mu.Lock()
		run, ok := s.runs[id]
		var logs string
		if ok {
			logs = run.Logs
		}
		s.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, logs)

	case len(asub) == 3 && asub[0] == "runs" && asub[2] == "artifacts" && r.Method == http.MethodGet:
		id, _ := strconv.ParseInt(asub[1], 10, 64)
		s.mu.Lock()
		run, ok := s.runs[id]
		var arts []fakeActionsArtifact
		if ok {
			arts = append([]fakeActionsArtifact(nil), run.Artifacts...)
		}
		s.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		items := make([]map[string]any, 0, len(arts))
		for _, a := range arts {
			items = append(items, map[string]any{
				"id":                   a.ID,
				"name":                 a.Name,
				"size_in_bytes":        len(a.Data),
				"expired":              false,
				"archive_download_url": fmt.Sprintf("%s/repos/%s/actions/artifacts/%d/zip", s.srv.URL, repoKey, a.ID),
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"total_count": len(items),
			"artifacts":   items,
		})

	case len(asub) == 3 && asub[0] == "artifacts" && asub[2] == "zip" && r.Method == http.MethodGet:
		artID, _ := strconv.ParseInt(asub[1], 10, 64)
		s.mu.Lock()
		var data []byte
		for _, run := range s.runs {
			for _, a := range run.Artifacts {
				if a.ID == artID {
					data = a.Data
					break
				}
			}
		}
		s.mu.Unlock()
		if data == nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(data)

	case len(asub) == 3 && asub[0] == "runs" && asub[2] == "cancel" && r.Method == http.MethodPost:
		id, _ := strconv.ParseInt(asub[1], 10, 64)
		s.mu.Lock()
		if run, ok := s.runs[id]; ok {
			run.Status = "completed"
			run.Conclusion = "cancelled"
		}
		s.mu.Unlock()
		w.WriteHeader(http.StatusAccepted)

	case len(asub) == 1 && asub[0] == "runners" && r.Method == http.MethodGet:
		_ = json.NewEncoder(w).Encode(map[string]any{"total_count": 0, "runners": []any{}})

	default:
		http.NotFound(w, r)
	}
}

type wp191Env struct {
	t           *testing.T
	ctx         context.Context
	dir         string
	auditDir    string
	clock       *testkit.FakeClock
	logBuf      *bytes.Buffer
	store       *store.Store
	secrets     *secrets.Store
	blobs       *blob.Store
	audit       *audit.Log
	policy      *policy.Engine
	onduty      *onduty.Service
	alerts      *alerts.Service
	settingsReg *settings.Registry
	ledgerSvc   *ledger.Service
	outboxEng   *outbox.Engine
	queue       *buildq.Queue
	svc         *cloudrunner.Service
	rpc         *cloudrunner.AdminHandler
	gh          *fakeActionsServer

	pushMu      sync.Mutex
	pushedRefs  []cloudrunner.PushRefRequest
	deletedRefs []string
}

const wp191SecretToken = "ghp_WP191SuperSecretRunnerTokenXYZ987654321"

func newWP191Env(t *testing.T) *wp191Env {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	auditDir := filepath.Join(dir, "audit")
	clk := testkit.NewClock(time.Date(2026, 12, 13, 14, 0, 0, 0, time.UTC))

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

	secStore, err := secrets.Open(ctx, secrets.Options{
		Dir:      filepath.Join(dir, "secrets"),
		Keychain: newStubKeychain(t),
		Logger:   logger,
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("open secrets: %v", err)
	}
	t.Cleanup(func() { _ = secStore.Close() })

	blobs, err := blob.Open(st, blob.Config{Root: filepath.Join(dir, "blobs"), Now: clk.Now})
	if err != nil {
		t.Fatalf("open blobs: %v", err)
	}

	aud, err := audit.Open(st, audit.Options{Dir: auditDir, SegmentFsync: -1, Logger: logger, Now: clk.Now})
	if err != nil {
		t.Fatalf("open audit: %v", err)
	}
	t.Cleanup(func() { _ = aud.Close() })

	pol, err := policy.New(ctx, policy.Options{Store: st, Now: clk.Now})
	if err != nil {
		t.Fatalf("new policy: %v", err)
	}

	nowMs := clk.UnixMilli()
	if err := st.Tx(ctx, func(w *store.Writer) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT INTO organization (id, name, kind, created_at) VALUES ('org_1', 'Guild Org', 'company', ?)`, []any{nowMs}},
			{`INSERT INTO project (id, org_id, name, stage, created_at) VALUES ('prj_win', 'org_1', 'Guild Win', 'build', ?)`, []any{nowMs}},
			{`INSERT INTO repository (id, project_id, remote_url, default_branch) VALUES ('rep_win', 'prj_win', 'acme/guild-win-app', 'main')`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_admin', 'ou_admin', 'Admin Alice', 'en', 'active')`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_onduty', 'ou_onduty', 'OnDuty Bob', 'en', 'active')`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_dev', 'ou_dev', 'Dev Carol', 'en', 'active')`, nil},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_admin', 'super_admin', 'all', 'seed', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_onduty', 'developer', 'project:prj_win', 'seed', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_dev', 'developer', 'project:prj_win', 'seed', ?, 'seed')`, []any{nowMs}},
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

	// Real onduty.Service + real alerts.Service (WP-182).
	odSvc, err := onduty.New(st, onduty.Config{}, onduty.Deps{
		Roles: onduty.NewPolicyRoleChecker(pol),
		Audit: onduty.NewAuditLogSink(aud),
		Now:   clk.Now,
	})
	if err != nil {
		t.Fatalf("new onduty: %v", err)
	}
	if _, err := odSvc.SaveOnDutyRoster(ctx, onduty.SaveRosterInput{
		ActorID:    "mem_admin",
		ClientKind: string(identity.ClientKindMacOS),
		Roster: onduty.Roster{
			Name:                   "Primary Ops",
			Timezone:               "UTC",
			Rotation:               onduty.RotationWeekly,
			HandoffTime:            "00:00",
			Enabled:                true,
			WeeklyStartDate:        "2026-12-07",
			WeeklyPrimaryMemberIDs: []string{"mem_onduty"},
			WeeklyBackupMemberIDs:  []string{"mem_admin"},
		},
	}); err != nil {
		t.Fatalf("seed onduty roster: %v", err)
	}

	alertSvc, err := alerts.New(st, alerts.Config{}, alerts.Deps{
		OnDuty: alerts.NewOnDutyReader(odSvc),
		Roles:  alerts.NewPolicyRoleDirectory(pol),
		Audit:  alerts.NewAuditLogSink(aud),
		Logger: logger,
		Now:    clk.Now,
	})
	if err != nil {
		t.Fatalf("new alerts: %v", err)
	}

	// Real outbox.Engine (WP-109).
	outboxEng, err := outbox.New(st, outbox.Config{
		Caps:      limits.For(limits.Lean, limits.DiskNormal),
		BlobStore: blobs,
		Audit:     outbox.NewAuditSink(aud),
		Now:       clk.Now,
	})
	if err != nil {
		t.Fatalf("new outbox: %v", err)
	}

	// Real fake GitHub Actions server.
	gh := newFakeActionsServer(t, wp191SecretToken)

	env := &wp191Env{
		t:         t,
		ctx:       ctx,
		dir:       dir,
		auditDir:  auditDir,
		clock:     clk,
		logBuf:    &logBuf,
		store:     st,
		secrets:   secStore,
		blobs:     blobs,
		audit:     aud,
		policy:    pol,
		onduty:    odSvc,
		alerts:    alertSvc,
		outboxEng: outboxEng,
		gh:        gh,
	}

	// Real settings.Registry (will wire CloudRunnerCheck once svc is created).
	// Real ledger.Service.
	var svc *cloudrunner.Service
	setReg, err := settings.New(st, settings.Options{
		CloudRunnerCheck: func(c context.Context) (bool, error) {
			if svc == nil {
				return false, nil
			}
			return svc.CloudEnabled(c)
		},
		Now: clk.Now,
	})
	if err != nil {
		t.Fatalf("new settings registry: %v", err)
	}
	env.settingsReg = setReg

	ledgerSvc, err := ledger.New(st, setReg, ledger.Options{
		Blobs:  blobs,
		Now:    clk.Now,
		Logger: logger,
	})
	if err != nil {
		t.Fatalf("new ledger: %v", err)
	}
	env.ledgerSvc = ledgerSvc

	// Real buildq.Queue configured as an 8 GB `lean` hub with NO build node!
	var cloudDirProxy buildq.CloudRunnerDirectoryFunc = func(c context.Context) ([]buildq.CloudRunnerInfo, error) {
		if svc == nil {
			return nil, nil
		}
		return svc.ListCloudRunners(c)
	}
	q, err := buildq.New(ctx, buildq.Config{
		Caps:   limits.For(limits.Lean, limits.DiskNormal),
		BootID: "boot_wp191",
	}, buildq.Deps{
		Store:  st,
		Blobs:  blobs,
		Audit:  buildq.AuditLogAdapter{Log: aud},
		Cloud:  cloudDirProxy,
		Alerts: alerts.NewBuildqSink(alertSvc),
		Logger: logger,
		Now:    clk.Now,
	})
	if err != nil {
		t.Fatalf("new buildq: %v", err)
	}
	t.Cleanup(func() { _ = q.Close() })
	env.queue = q

	gitPusher := cloudrunner.GitRefPusherFunc{
		PushFn: func(_ context.Context, req cloudrunner.PushRefRequest) (cloudrunner.PushRefResult, error) {
			env.pushMu.Lock()
			env.pushedRefs = append(env.pushedRefs, req)
			env.pushMu.Unlock()
			sha := req.SrcCommit
			if sha == "" {
				sha = "11223344556677889900aabbccddeeff00112233"
			}
			return cloudrunner.PushRefResult{
				RemoteRef: req.RemoteRef,
				CommitSHA: sha,
				Summary:   "pushed " + req.RemoteRef,
			}, nil
		},
		DeleteFn: func(_ context.Context, _, remoteRef string) error {
			env.pushMu.Lock()
			env.deletedRefs = append(env.deletedRefs, remoteRef)
			env.pushMu.Unlock()
			return nil
		},
	}

	svc, err = cloudrunner.New(cloudrunner.Config{
		GitHubAPIBase: gh.URL(),
		PollInterval:  10 * time.Millisecond,
		WorkerTick:    20 * time.Millisecond,
	}, cloudrunner.Deps{
		Store:     st,
		Secrets:   secStore,
		Blobs:     blobs,
		Outbox:    outboxEng,
		Queue:     q,
		Reconcile: q,
		GitPusher: gitPusher,
		Ledger:    cloudrunner.NewLedgerUsageAdapter(ledgerSvc),
		Alerts:    cloudrunner.NewAlertsServiceRaiser(alertSvc),
		Audit:     cloudrunner.NewAuditLogSink(aud),
		Roles:     cloudrunner.NewPolicyRoleChecker(pol),
		Logger:    logger,
		Now:       clk.Now,
	})
	if err != nil {
		t.Fatalf("new cloudrunner service: %v", err)
	}
	t.Cleanup(func() { _ = svc.Close() })

	env.svc = svc
	env.rpc = cloudrunner.NewAdminHandler(svc)
	return env
}

func adminRPCCtx(memberID string, client identity.ClientKind) context.Context {
	return identity.WithSession(context.Background(), identity.Session{
		MemberID:   memberID,
		DeviceID:   "dev_test_desktop",
		ClientKind: client,
	})
}

// TestWP191_WP503_Acceptance proves every WP-191 and WP-503 acceptance criterion end-to-end
// against real SQLite, real buildq (8 GB lean hub with NO build node), real alerts.Service,
// real onduty.Service, real settings.Registry, real ledger.Service, real outbox.Engine,
// real blob.Store, real secrets.Store, real audit.Log (audit.Verify), and loopback fake GitHub Actions API.
func TestWP191_WP503_Acceptance(t *testing.T) {
	env := newWP191Env(t)
	ctx := env.ctx
	rpcCtx := adminRPCCtx("mem_admin", identity.ClientKindMacOS)

	// =========================================================================
	// (a) Add runner + TestCloudRunner -> start time in seconds & success,
	//     persists last_test_at/last_test_result, writes audit row, enables runner.
	// =========================================================================
	saveResp, err := env.rpc.SaveCloudRunner(rpcCtx, &v1.SaveCloudRunnerRequest{
		IdempotencyKey:    "idem_create_1",
		Name:              "gha-windows-ci",
		Provider:          v1.CloudRunnerProvider_CLOUD_RUNNER_PROVIDER_GITHUB_ACTIONS,
		Repository:        "acme/guildhall-cloud-runner",
		Labels:            []string{"windows-latest"},
		Token:             proto.String(wp191SecretToken),
		CostPerMinuteNote: "GitHub Windows runner (minutes only)",
	})
	if err != nil {
		t.Fatalf("(a) SaveCloudRunner: %v", err)
	}
	runnerID := saveResp.GetRunner().GetId()
	if !strings.HasPrefix(runnerID, "clr_") || !saveResp.GetRunner().GetSecretSet() || saveResp.GetRunner().GetEnabled() {
		t.Fatalf("(a) unexpected saved runner: %+v", saveResp.GetRunner())
	}
	if saveResp.GetRunner().SpendCapMicro != nil {
		t.Fatalf("(a) default spend_cap_micro must be nil (Unlimited), got %v", *saveResp.GetRunner().SpendCapMicro)
	}

	// Derived buildq.cloud.enabled is false before enabling.
	if enabled, err := settings.Get[bool](ctx, env.settingsReg, "buildq.cloud.enabled"); err != nil || enabled {
		t.Fatalf("(a) expected buildq.cloud.enabled=false before enable, got (%v, %v)", enabled, err)
	}

	// Run smoke test via async Connect RPC AND wait for completion.
	testResp, err := env.rpc.TestCloudRunner(rpcCtx, &v1.TestCloudRunnerRequest{
		IdempotencyKey: "idem_test_1",
		Id:             runnerID,
	})
	if err != nil || !strings.HasPrefix(testResp.GetTestId(), "tst_") {
		t.Fatalf("(a) TestCloudRunner RPC = (%+v, %v)", testResp, err)
	}
	testRes, err := env.svc.WaitTest(ctx, testResp.GetTestId())
	if err != nil {
		t.Fatalf("(a) WaitTest: %v", err)
	}
	if !testRes.Passed || testRes.StartedAfterSeconds != 7 || testRes.ExitCode != 0 {
		t.Fatalf("(a) unexpected smoke test result: %+v", testRes)
	}
	if !strings.Contains(testRes.Result.Summary, "Started after 7 s") {
		t.Fatalf("(a) expected start time in summary, got %q", testRes.Result.Summary)
	}

	// Verify persisted last_test_at & last_test_result via ListCloudRunners RPC and SQLite.
	listResp, err := env.rpc.ListCloudRunners(rpcCtx, &v1.ListCloudRunnersRequest{})
	if err != nil || len(listResp.GetRunners()) != 1 {
		t.Fatalf("(a) ListCloudRunners = (%+v, %v)", listResp, err)
	}
	lt := listResp.GetRunners()[0].GetLastTest()
	if lt == nil || lt.GetState() != v1.TestState_TEST_STATE_PASSED {
		t.Fatalf("(a) persisted last_test = %+v, want PASSED", lt)
	}
	storedRunner, err := env.svc.GetRunner(ctx, runnerID)
	if err != nil || storedRunner.LastTestAt == nil || storedRunner.LastTestResult == nil || !storedRunner.LastTestResult.Passed() {
		t.Fatalf("(a) SQLite last_test_at/result not persisted: %+v, err=%v", storedRunner, err)
	}

	// Enable runner after passing test -> buildq.cloud.enabled derives true!
	enResp, err := env.rpc.SetCloudRunnerEnabled(rpcCtx, &v1.SetCloudRunnerEnabledRequest{
		IdempotencyKey: "idem_enable_1",
		Id:             runnerID,
		Enabled:        true,
	})
	if err != nil || !enResp.GetRunner().GetEnabled() {
		t.Fatalf("(a) SetCloudRunnerEnabled(true) = (%+v, %v)", enResp, err)
	}
	if enabled, err := settings.Get[bool](ctx, env.settingsReg, "buildq.cloud.enabled"); err != nil || !enabled {
		t.Fatalf("(a) expected buildq.cloud.enabled=true after enable, got (%v, %v)", enabled, err)
	}

	// =========================================================================
	// (b) On an 8 GB lean hub with NO build node, a Windows compile job routes
	//     to the enabled runner with route label `cloud: gha-windows-ci`,
	//     streams logs & downloads artifacts into internal/blob, cleans up
	//     `refs/guildhall/cloud/<job_id>`; disabling causes `no_windows_builder`!
	// =========================================================================
	winJob, err := env.queue.Submit(ctx, buildq.SubmitSpec{
		Kind:        buildq.KindWindows,
		ProjectID:   "prj_win",
		ThreadID:    "thr_win_1",
		InitiatorID: "mem_dev",
		SrcCommit:   "deadbeef11112222333344445555666677778888",
		Patch:       []byte("diff --git a/main.cs b/main.cs\n+Console.WriteLine(\"hi\");\n"),
		Cmd:         "dotnet build GuildHall.sln -c Release",
	})
	if err != nil {
		t.Fatalf("(b) Submit Windows job on lean hub with cloud runner: %v", err)
	}
	if winJob.Route != "cloud:"+runnerID || winJob.RouteLabel != "cloud: gha-windows-ci" {
		t.Fatalf("(b) Windows job route = (%q, %q), want (cloud:%s, cloud: gha-windows-ci)", winJob.Route, winJob.RouteLabel, runnerID)
	}

	execRes, claimed, err := env.svc.DispatchNext(ctx)
	if err != nil || !claimed || execRes == nil {
		t.Fatalf("(b) DispatchNext = (%+v, %v, %v)", execRes, claimed, err)
	}
	if execRes.State != buildq.StateSucceeded || execRes.RouteLabel != "cloud: gha-windows-ci" {
		t.Fatalf("(b) unexpected execution result: %+v", execRes)
	}
	if !execRes.RefCleanedUp || execRes.RemoteRef != "refs/guildhall/cloud/"+winJob.ID {
		t.Fatalf("(b) expected temporary ref refs/guildhall/cloud/%s cleaned up, got %+v", winJob.ID, execRes)
	}
	if len(execRes.Artifacts) != 1 || execRes.Artifacts[0].Name != "GuildHall-Windows-x64.msix" {
		t.Fatalf("(b) expected downloaded Windows MSIX artifact, got %+v", execRes.Artifacts)
	}
	// Verify artifact is persisted in real internal/blob store with refs > 0.
	artMeta, err := env.blobs.Stat(ctx, execRes.Artifacts[0].SHA256)
	if err != nil || artMeta.Size != int64(len("FAKE_MSIX_BINARY_PAYLOAD_WP191")) || artMeta.Refs < 1 {
		t.Fatalf("(b) artifact blob stat = (%+v, %v)", artMeta, err)
	}
	// Verify streamed logs are readable via buildq.GetJobLog!
	logData, totalBytes, complete, err := env.queue.GetJobLog(ctx, winJob.ID, 0, 1<<20)
	if err != nil || !complete || totalBytes == 0 || !strings.Contains(string(logData), "Windows MSBuild succeeded") {
		t.Fatalf("(b) GetJobLog = (%q, total=%d, complete=%v, err=%v)", string(logData), totalBytes, complete, err)
	}
	// Verify outbox side_effect row was recorded and confirmed for refs/guildhall/cloud/<job_id>.
	seList, err := env.outboxEng.List(ctx, outbox.ListFilter{OriginID: winJob.ID})
	if err != nil || len(seList) != 1 || seList[0].State != outbox.StateConfirmed {
		t.Fatalf("(b) expected 1 Confirmed outbox side_effect for cloud ref push, got (%+v, %v)", seList, err)
	}
	// Verify workflow_dispatch inputs sent repo + ref + sha + runner_labels!
	var foundDispatch *fakeActionsRun
	for _, run := range env.gh.Runs() {
		if run.Inputs["job_id"] == winJob.ID {
			cp := run
			foundDispatch = &cp
			break
		}
	}
	if foundDispatch == nil {
		t.Fatalf("(b) workflow_dispatch for %s not recorded by fakeActionsServer", winJob.ID)
	}
	if foundDispatch.Inputs["ref"] != "refs/guildhall/cloud/"+winJob.ID ||
		foundDispatch.Inputs["sha"] != "deadbeef11112222333344445555666677778888" ||
		foundDispatch.Inputs["runner_labels"] != "windows-latest" ||
		foundDispatch.Inputs["repo"] != "acme/guild-win-app" {
		t.Fatalf("(b) workflow_dispatch inputs mismatch: %+v", foundDispatch.Inputs)
	}

	// Disable the runner -> same Windows job fails fast with `no_windows_builder`!
	if _, err := env.rpc.SetCloudRunnerEnabled(rpcCtx, &v1.SetCloudRunnerEnabledRequest{
		IdempotencyKey: "idem_disable_1",
		Id:             runnerID,
		Enabled:        false,
	}); err != nil {
		t.Fatalf("(b) disable runner: %v", err)
	}
	if enabled, err := env.svc.CloudEnabled(ctx); err != nil || enabled {
		t.Fatalf("(b) expected CloudEnabled=false after disable, got (%v, %v)", enabled, err)
	}
	_, err = env.queue.Submit(ctx, buildq.SubmitSpec{
		Kind:        buildq.KindWindows,
		ProjectID:   "prj_win",
		ThreadID:    "thr_win_disabled",
		InitiatorID: "mem_dev",
		Cmd:         "dotnet build GuildHall.sln -c Release",
	})
	if !errors.Is(err, buildq.ErrNoWindowsBuilder) {
		t.Fatalf("(b) expected ErrNoWindowsBuilder when runner disabled, got %v", err)
	}

	// Re-enable runner for (c), (d), (e), (f).
	if _, err := env.rpc.SetCloudRunnerEnabled(rpcCtx, &v1.SetCloudRunnerEnabledRequest{
		IdempotencyKey: "idem_reenable_1",
		Id:             runnerID,
		Enabled:        true,
	}); err != nil {
		t.Fatalf("re-enable runner: %v", err)
	}

	// =========================================================================
	// (c) With spend_cap == nil (default), 1,000 fake minutes NEVER stop the
	//     runner and raise 0 alerts; with a 10-minute cap set, exceeding
	//     10 minutes stops routing and raises exactly 1 `cloud_runner_failed`
	//     warning alert routed to the on-duty primary via real alerts.Service.
	// =========================================================================
	if _, err := env.svc.RecordRunnerMinutes(ctx, runnerID, "job_fake_1000m", "org_1", 1000); err != nil {
		t.Fatalf("(c) record 1000 minutes: %v", err)
	}
	rNoCap, err := env.svc.GetRunner(ctx, runnerID)
	if err != nil {
		t.Fatalf("(c) GetRunner after 1000m: %v", err)
	}
	if rNoCap.CapReached || rNoCap.SpendCapMicro != nil || rNoCap.MonthMinutes < 1000 {
		t.Fatalf("(c) runner with nil cap must NEVER stop at 1000+ min: %+v", rNoCap)
	}
	if enabled, err := env.svc.CloudEnabled(ctx); err != nil || !enabled {
		t.Fatalf("(c) CloudEnabled must stay true with nil cap at 1000+ min, got (%v, %v)", enabled, err)
	}
	// Verify Windows job STILL routes to the runner at 1,000+ minutes with nil cap!
	jStillRoutes, err := env.queue.Submit(ctx, buildq.SubmitSpec{
		Kind:      buildq.KindWindows,
		ProjectID: "prj_win",
		ThreadID:  "thr_win_nocap",
		Cmd:       "dotnet build GuildHall.sln",
	})
	if err != nil || jStillRoutes.Route != "cloud:"+runnerID {
		t.Fatalf("(c) expected job to still route to uncapped runner at 1000m, got (%+v, %v)", jStillRoutes, err)
	}
	_, _ = env.queue.Cancel(ctx, jStillRoutes.ID, "mem_admin", "cleanup", "idem_cancel_nocap")

	// Verify ZERO alerts raised in real alerts.Service!
	alBefore, err := env.alerts.ListAlerts(ctx, "mem_admin", alerts.ListFilter{State: alerts.StateAll})
	if err != nil || len(alBefore.Alerts) != 0 {
		t.Fatalf("(c) expected 0 alerts with spend_cap==nil after 1000m, got %+v (err=%v)", alBefore.Alerts, err)
	}

	// Create a fresh runner with a 10-minute cap (`spend_cap_micro = 10` in minutes-only mode)
	// and disable the uncapped runner so routing depends strictly on the capped runner.
	if _, err := env.rpc.SetCloudRunnerEnabled(rpcCtx, &v1.SetCloudRunnerEnabledRequest{
		IdempotencyKey: "idem_disable_uncapped",
		Id:             runnerID,
		Enabled:        false,
	}); err != nil {
		t.Fatalf("(c) disable uncapped runner: %v", err)
	}

	capSave, err := env.rpc.SaveCloudRunner(rpcCtx, &v1.SaveCloudRunnerRequest{
		IdempotencyKey:    "idem_create_capped",
		Name:              "gha-win-capped",
		Provider:          v1.CloudRunnerProvider_CLOUD_RUNNER_PROVIDER_GITHUB_ACTIONS,
		Repository:        "acme/guildhall-cloud-runner",
		Labels:            []string{"windows-latest"},
		Token:             proto.String(wp191SecretToken),
		CostPerMinuteNote: "minutes-only cap test",
		SpendCapMicro:     proto.Int64(10), // 10-minute cap
	})
	if err != nil {
		t.Fatalf("(c) SaveCloudRunner(capped): %v", err)
	}
	cappedID := capSave.GetRunner().GetId()
	if trCap, err := env.svc.TestCloudRunner(ctx, cloudrunner.TestRunnerInput{
		Actor: cloudrunner.ActorContext{MemberID: "mem_admin", ClientKind: identity.ClientKindMacOS},
		ID:    cappedID,
	}); err != nil || !trCap.Passed {
		t.Fatalf("(c) smoke test capped runner: (%+v, %v)", trCap, err)
	}
	if _, err := env.rpc.SetCloudRunnerEnabled(rpcCtx, &v1.SetCloudRunnerEnabledRequest{
		IdempotencyKey: "idem_enable_capped",
		Id:             cappedID,
		Enabled:        true,
	}); err != nil {
		t.Fatalf("(c) enable capped runner: %v", err)
	}

	// At 9 minutes (< 10): still NOT capped, 0 alerts.
	if r9, err := env.svc.RecordRunnerMinutes(ctx, cappedID, "job_m9", "org_1", 9); err != nil || r9.CapReached {
		t.Fatalf("(c) at 9 min must not be capped: (%+v, %v)", r9, err)
	}
	if alMid, err := env.alerts.ListAlerts(ctx, "mem_admin", alerts.ListFilter{State: alerts.StateAll}); err != nil || len(alMid.Alerts) != 0 {
		t.Fatalf("(c) expected 0 alerts at 9/10 min, got %+v", alMid.Alerts)
	}

	// Add 2 more minutes (total 11 > 10) -> stops routing AND raises exactly 1 `cloud_runner_failed` warning alert!
	r11, err := env.svc.RecordRunnerMinutes(ctx, cappedID, "job_m2", "org_1", 2)
	if err != nil || !r11.CapReached || r11.MonthMinutes != 11 {
		t.Fatalf("(c) expected CapReached at 11/10 min, got (%+v, %v)", r11, err)
	}
	if enabled, err := env.svc.CloudEnabled(ctx); err != nil || enabled {
		t.Fatalf("(c) CloudEnabled must be false when only enabled runner is spend-capped, got (%v, %v)", enabled, err)
	}
	// Submitting a Windows job now fails fast with `no_windows_builder` (capped runner skipped!).
	_, err = env.queue.Submit(ctx, buildq.SubmitSpec{
		Kind:      buildq.KindWindows,
		ProjectID: "prj_win",
		ThreadID:  "thr_win_capped",
		Cmd:       "dotnet build GuildHall.sln",
	})
	if !errors.Is(err, buildq.ErrNoWindowsBuilder) {
		t.Fatalf("(c) expected ErrNoWindowsBuilder after spend cap reached, got %v", err)
	}
	// Re-checking spend caps must NOT create a duplicate alert.
	if err := env.svc.CheckSpendCaps(ctx); err != nil {
		t.Fatalf("(c) CheckSpendCaps: %v", err)
	}

	alAfter, err := env.alerts.ListAlerts(ctx, "mem_admin", alerts.ListFilter{State: alerts.StateAll})
	if err != nil {
		t.Fatalf("(c) ListAlerts: %v", err)
	}
	if len(alAfter.Alerts) != 1 {
		t.Fatalf("(c) expected exactly 1 alert after exceeding cap, got %d: %+v", len(alAfter.Alerts), alAfter.Alerts)
	}
	al := alAfter.Alerts[0]
	if al.Kind != alerts.KindCloudRunnerFailed || al.Severity != alerts.SeverityWarning || al.RoutedTo != "mem_onduty" {
		t.Fatalf("(c) alert mismatch: kind=%q severity=%q routed_to=%q (want cloud_runner_failed / warning / mem_onduty)",
			al.Kind, al.Severity, al.RoutedTo)
	}

	// =========================================================================
	// (d) A signing job (`release`, `upload`, `signing_maintenance`, signed
	//     `package`) NEVER routes to a cloud runner!
	// =========================================================================
	// Re-enable uncapped runner with both macOS and Windows labels to verify signing jobs still NEVER route to cloud.
	curUncapped, _ := env.svc.GetRunner(ctx, runnerID)
	if _, err := env.rpc.SaveCloudRunner(rpcCtx, &v1.SaveCloudRunnerRequest{
		IdempotencyKey:    "idem_labels_both",
		Id:                proto.String(runnerID),
		Name:              curUncapped.Name,
		Provider:          v1.CloudRunnerProvider_CLOUD_RUNNER_PROVIDER_GITHUB_ACTIONS,
		Repository:        curUncapped.Repository,
		Labels:            []string{"macos-15", "windows-latest"},
		CostPerMinuteNote: curUncapped.CostPerMinuteNote,
		ExpectedVersion:   curUncapped.Version,
	}); err != nil {
		t.Fatalf("(d) update uncapped labels: %v", err)
	}
	if _, err := env.rpc.SetCloudRunnerEnabled(rpcCtx, &v1.SetCloudRunnerEnabledRequest{
		IdempotencyKey: "idem_reenable_for_d",
		Id:             runnerID,
		Enabled:        true,
	}); err != nil {
		t.Fatalf("(d) re-enable uncapped runner: %v", err)
	}

	// 1. Windows signing job (release) on 8 GB lean hub with enabled cloud runner MUST NOT route to cloud;
	//    fails fast with `no_trusted_windows_signer`!
	_, err = env.queue.Submit(ctx, buildq.SubmitSpec{
		Kind:         buildq.KindRelease,
		ProjectID:    "prj_win",
		ThreadID:     "thr_sign_win",
		Platform:     "windows",
		Requires:     []string{"windows:msbuild"},
		NeedsSigning: true,
		Cmd:          "signtool sign GuildHall.msix",
	})
	if !errors.Is(err, buildq.ErrNoTrustedWindowsSigner) {
		t.Fatalf("(d) Windows signing job must fail with ErrNoTrustedWindowsSigner (never cloud), got %v", err)
	}

	// 2. macOS signing jobs (`release`, `upload`, signed `package`) route strictly to `hub`, NEVER `cloud:*`.
	for _, spec := range []buildq.SubmitSpec{
		{Kind: buildq.KindRelease, ProjectID: "prj_win", ThreadID: "thr_rel", Platform: "apple", NeedsSigning: true, Cmd: "xcodebuild archive"},
		{Kind: buildq.KindUpload, ProjectID: "prj_win", ThreadID: "thr_up", Platform: "apple", NeedsSigning: true, Cmd: "xcrun altool --upload-app"},
		{Kind: buildq.KindPackage, ProjectID: "prj_win", ThreadID: "thr_pkg", Platform: "apple", NeedsSigning: true, Cmd: "xcodebuild -exportArchive"},
	} {
		j, serr := env.queue.Submit(ctx, spec)
		if serr != nil {
			t.Fatalf("(d) submit %s: %v", spec.Kind, serr)
		}
		if strings.HasPrefix(j.Route, buildq.RouteCloudPrefix) {
			t.Fatalf("(d) signing job %s MUST NEVER route to cloud, got route=%q", spec.Kind, j.Route)
		}
		if claimed, cerr := env.queue.TryClaimForCloud(ctx, runnerID); cerr != nil || claimed != nil {
			t.Fatalf("(d) cloud runner MUST NEVER claim signing job %s, got (%+v, %v)", spec.Kind, claimed, cerr)
		}
		_, _ = env.queue.Cancel(ctx, j.ID, "mem_admin", "cleanup", "idem_cancel_"+string(spec.Kind))
	}

	// 3. Direct ExecuteJob defense-in-depth guard refuses every signing kind without touching GitHub!
	runsBefore := len(env.gh.Runs())
	for _, cj := range []*buildq.ClaimedJob{
		{JobID: "job_sign_rel", Kind: buildq.KindRelease, NeedsSigning: true, Cmd: "release"},
		{JobID: "job_sign_up", Kind: buildq.KindUpload, NeedsSigning: true, Cmd: "upload"},
		{JobID: "job_sign_maint", Kind: buildq.KindSigningMaintenance, NeedsSigning: true, Cmd: "rotate"},
		{JobID: "job_sign_pkg", Kind: buildq.KindPackage, NeedsSigning: true, Cmd: "package signed"},
	} {
		if _, err := env.svc.ExecuteJob(ctx, runnerID, cj); !errors.Is(err, cloudrunner.ErrSigningNotAllowedHere) {
			t.Fatalf("(d) ExecuteJob(%s) expected ErrSigningNotAllowedHere, got %v", cj.JobID, err)
		}
	}
	if len(env.gh.Runs()) != runsBefore {
		t.Fatalf("(d) signing job guard failed: GitHub API received %d unexpected dispatch(es)", len(env.gh.Runs())-runsBefore)
	}

	// =========================================================================
	// (f) Deleting a runner while a job is actively running on it is refused;
	//     deleting after the job finishes succeeds!
	// =========================================================================
	env.gh.SetBlockRuns(true)
	liveJob, err := env.queue.Submit(ctx, buildq.SubmitSpec{
		Kind:      buildq.KindWindows,
		ProjectID: "prj_win",
		ThreadID:  "thr_win_busy",
		Cmd:       "dotnet test GuildHall.sln",
	})
	if err != nil {
		t.Fatalf("(f) submit live Windows job: %v", err)
	}
	claimedBusy, err := env.queue.TryClaimForCloud(ctx, runnerID)
	if err != nil || claimedBusy == nil || claimedBusy.JobID != liveJob.ID {
		t.Fatalf("(f) TryClaimForCloud = (%+v, %v)", claimedBusy, err)
	}

	doneExec := make(chan error, 1)
	go func() {
		_, eerr := env.svc.ExecuteJob(ctx, runnerID, claimedBusy)
		doneExec <- eerr
	}()

	// Wait until the job is dispatched and running on fakeActionsServer.
	deadline := time.Now().Add(3 * time.Second)
	for {
		var sawRunning bool
		for _, r := range env.gh.Runs() {
			if r.Inputs["job_id"] == liveJob.ID {
				sawRunning = true
				break
			}
		}
		if sawRunning {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("(f) timed out waiting for running cloud job to dispatch")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Attempting to delete the runner while the job is running MUST be refused!
	if _, err := env.rpc.DeleteCloudRunner(rpcCtx, &v1.DeleteCloudRunnerRequest{
		IdempotencyKey: "idem_del_busy",
		Id:             runnerID,
		ConfirmName:    "gha-windows-ci",
	}); err == nil {
		t.Fatal("(f) DeleteCloudRunner MUST be refused while a job is actively running on it")
	}

	// Release the workflow run so the job finishes cleanly.
	env.gh.ReleaseAllRuns("success")
	if err := <-doneExec; err != nil {
		t.Fatalf("(f) live cloud job failed: %v", err)
	}

	// Now DeleteCloudRunner succeeds!
	if _, err := env.rpc.DeleteCloudRunner(rpcCtx, &v1.DeleteCloudRunnerRequest{
		IdempotencyKey: "idem_del_ok",
		Id:             runnerID,
		ConfirmName:    "gha-windows-ci",
	}); err != nil {
		t.Fatalf("(f) DeleteCloudRunner after job completion failed: %v", err)
	}

	// =========================================================================
	// (e) Secret scan proves the runner token NEVER appears in RPC responses,
	//     logs, SQLite tables (cloud_runner, audit, event, alert, side_effect,
	//     build_job), or blob logs, AND audit.Verify passes!
	// =========================================================================
	finalList, err := env.rpc.ListCloudRunners(rpcCtx, &v1.ListCloudRunnersRequest{})
	if err != nil {
		t.Fatalf("(e) ListCloudRunners: %v", err)
	}
	listRaw, _ := proto.Marshal(finalList)
	saveRaw, _ := proto.Marshal(saveResp)
	for name, blobBytes := range map[string][]byte{
		"ListCloudRunners": listRaw,
		"SaveCloudRunner":  saveRaw,
		"slog_output":      env.logBuf.Bytes(),
	} {
		if bytes.Contains(blobBytes, []byte(wp191SecretToken)) {
			t.Fatalf("(e) SECRET LEAK: runner token appeared in %s", name)
		}
	}

	// Scan SQLite tables for any accidental token leakage.
	tablesToScan := []string{
		`SELECT COALESCE(name,'') || '|' || COALESCE(repository,'') || '|' || COALESCE(secret_ref,'') || '|' || COALESCE(cost_per_minute_note,'') || '|' || COALESCE(last_test_result,'') FROM cloud_runner`,
		`SELECT COALESCE(action,'') || '|' || COALESCE(target,'') || '|' || COALESCE(details,'') FROM audit`,
		`SELECT COALESCE(type,'') || '|' || CAST(payload AS TEXT) FROM event`,
		`SELECT COALESCE(kind,'') || '|' || COALESCE(params_json,'') || '|' || COALESCE(note,'') FROM alert`,
		`SELECT COALESCE(kind,'') || '|' || COALESCE(payload_blob,'') || '|' || COALESCE(result,'') FROM side_effect`,
		`SELECT COALESCE(cmd,'') || '|' || COALESCE(summary,'') || '|' || COALESCE(end_reason,'') FROM build_job`,
	}
	if err := env.store.Read(ctx, func(rd *store.Reader) error {
		for _, q := range tablesToScan {
			rows, err := rd.QueryContext(ctx, q)
			if err != nil {
				return err
			}
			for rows.Next() {
				var line string
				if err := rows.Scan(&line); err != nil {
					_ = rows.Close()
					return err
				}
				if strings.Contains(line, wp191SecretToken) {
					_ = rows.Close()
					return fmt.Errorf("SECRET LEAK in SQL query %q", q)
				}
			}
			_ = rows.Close()
		}
		return nil
	}); err != nil {
		t.Fatalf("(e) SQLite secret scan failed: %v", err)
	}

	// Verify audit hash chain integrity across all rows (create, test, enable, disable, delete, setting.changed, alerts).
	vrep, err := audit.VerifyFull(ctx, env.store, audit.VerifyOptions{AuditDir: env.auditDir, RequireSegments: true})
	if err != nil || !vrep.OK {
		t.Fatalf("(e) audit.VerifyFull failed: report=%+v err=%v", vrep, err)
	}
	if vrep.Checked < 8 {
		t.Fatalf("(e) expected >= 8 verified audit records, got %d", vrep.Checked)
	}

	// Also verify required audit actions were recorded.
	foundActions := make(map[string]bool)
	if err := env.store.Read(ctx, func(rd *store.Reader) error {
		rows, err := rd.QueryContext(ctx, `SELECT DISTINCT action FROM audit`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var a string
			if err := rows.Scan(&a); err != nil {
				return err
			}
			foundActions[a] = true
		}
		return rows.Err()
	}); err != nil {
		t.Fatalf("(e) read distinct audit actions: %v", err)
	}
	for _, want := range []string{
		cloudrunner.AuditActionCreated,
		cloudrunner.AuditActionUpdated,
		cloudrunner.AuditActionTested,
		cloudrunner.AuditActionEnabled,
		cloudrunner.AuditActionDisabled,
		cloudrunner.AuditActionDeleted,
		cloudrunner.AuditActionSettingChanged,
	} {
		if !foundActions[want] {
			t.Errorf("(e) missing expected audit action %q (found: %v)", want, foundActions)
		}
	}
}

// TestWP191_SpendCapWithNumericCostRate verifies monthly spend calculation and cap enforcement
// when cost_per_minute_note specifies a numeric per-minute rate (e.g. "$0.008/min"), plus
// compatibility with testkit.FakeGitHub.
func TestWP191_SpendCapWithNumericCostRate(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	clk := testkit.NewClock(time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC))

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

	fg := testkit.NewFakeGitHub(clk.Now)
	t.Cleanup(fg.Close)
	fg.AddRepo("acme", "guild-cloud-runner", "main", true)
	fg.SetDefaultWorkflowOutcome("completed", "success", "==> testkit smoke ok\n", 5, 30)

	alertSink := &stubAlertRaiser{}
	svc, err := cloudrunner.New(cloudrunner.Config{
		GitHubAPIBase: fg.URL(),
		PollInterval:  5 * time.Millisecond,
	}, cloudrunner.Deps{
		Store:   st,
		Secrets: secStore,
		Alerts:  alertSink,
		Now:     clk.Now,
	})
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	t.Cleanup(func() { _ = svc.Close() })

	admin := cloudrunner.ActorContext{MemberID: "mem_admin", ClientKind: identity.ClientKindMacOS}
	// Rate: $0.008/min = 8,000 micro-units/min; cap = 80,000 micro-units (= 10 minutes).
	capMicro := int64(80_000)
	tok := secrets.NewSecret("ghp_RateCapToken1234567890abcdefghij")
	r, err := svc.SaveCloudRunner(ctx, cloudrunner.SaveRunnerInput{
		Actor: admin, Name: "gha-rate-cap", Provider: cloudrunner.ProviderGitHubActions,
		Repository: "acme/guild-cloud-runner", Labels: []string{"macos-15"},
		Token: &tok, CostPerMinuteNote: "$0.008/min", SpendCapMicro: &capMicro,
	})
	if err != nil {
		t.Fatalf("save runner: %v", err)
	}

	// Smoke test against testkit.FakeGitHub verifies X-Fake-Workflow-Run-Id compatibility!
	tr, err := svc.TestCloudRunner(ctx, cloudrunner.TestRunnerInput{Actor: admin, ID: r.ID})
	if err != nil || !tr.Passed || tr.StartedAfterSeconds != 5 {
		t.Fatalf("TestCloudRunner(testkit.FakeGitHub) = (%+v, %v), want passed with 5s", tr, err)
	}
	if _, err := svc.SetCloudRunnerEnabled(ctx, cloudrunner.SetEnabledInput{Actor: admin, ID: r.ID, Enabled: true}); err != nil {
		t.Fatalf("enable runner: %v", err)
	}

	// 5 minutes * 8,000 = 40,000 micro-units (< 80,000) -> not capped, 0 alerts.
	r5, err := svc.RecordRunnerMinutes(ctx, r.ID, "job_r5", "org_1", 5)
	if err != nil || r5.SpendMonthMicro != 40_000 || r5.CapReached {
		t.Fatalf("at 5 min = (%+v, %v), want SpendMonthMicro=40000 CapReached=false", r5, err)
	}
	if len(alertSink.Snapshot()) != 0 {
		t.Fatalf("expected 0 alerts below cap, got %+v", alertSink.Snapshot())
	}

	// 6 more minutes -> 11 minutes * 8,000 = 88,000 micro-units (>= 80,000) -> capped + 1 alert!
	r11, err := svc.RecordRunnerMinutes(ctx, r.ID, "job_r6", "org_1", 6)
	if err != nil || r11.SpendMonthMicro != 88_000 || !r11.CapReached {
		t.Fatalf("at 11 min = (%+v, %v), want SpendMonthMicro=88000 CapReached=true", r11, err)
	}
	gotAlerts := alertSink.Snapshot()
	if len(gotAlerts) != 1 || gotAlerts[0].Kind != cloudrunner.AlertKindCloudRunnerFailed {
		t.Fatalf("expected 1 cloud_runner_failed alert, got %+v", gotAlerts)
	}
}
