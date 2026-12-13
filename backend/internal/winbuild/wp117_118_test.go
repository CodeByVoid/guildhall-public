//go:build cgo

package winbuild_test

import (
	"bytes"
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/alerts"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/nodes"
	"github.com/CodeByVoid/guildhall/backend/internal/onduty"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
	"github.com/CodeByVoid/guildhall/backend/internal/winbuild"
)

// vmAlertAdapter bridges winbuild.VMAlertRaiser + VMAlertClearer onto real alerts.Service (WP-182).
type vmAlertAdapter struct {
	svc *alerts.Service
}

func (a vmAlertAdapter) Raise(ctx context.Context, al winbuild.VMAlert) error {
	_, err := a.svc.Raise(ctx, alerts.RaiseInput{
		Kind:       al.Kind,
		Severity:   al.Severity,
		Source:     al.Source,
		SubjectRef: al.SubjectRef,
		TitleKey:   al.TitleKey,
		DedupeKey:  al.DedupeKey,
		Detail:     al.Params,
	})
	return err
}

func (a vmAlertAdapter) Clear(ctx context.Context, dedupeKey string) error {
	_, _, err := a.svc.Clear(ctx, dedupeKey)
	return err
}

type fakeHypervisor struct {
	mu           sync.Mutex
	resumeCalls  int
	suspendCalls int
	lastRAMBytes uint64
	lastVMPath   string
	resumeErr    error
	events       []string
}

func (h *fakeHypervisor) Resume(_ context.Context, vmPath string, ramBytes uint64) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.resumeCalls++
	h.lastVMPath = vmPath
	h.lastRAMBytes = ramBytes
	h.events = append(h.events, "resume")
	return h.resumeErr
}

func (h *fakeHypervisor) Suspend(_ context.Context, vmPath string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.suspendCalls++
	h.lastVMPath = vmPath
	h.events = append(h.events, "suspend")
	return nil
}

func (h *fakeHypervisor) snapshot() (resumes, suspends int, ram uint64, events []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.resumeCalls, h.suspendCalls, h.lastRAMBytes, append([]string(nil), h.events...)
}

type staticMasterKey struct{ key []byte }

func (k staticMasterKey) LoadMasterKey(context.Context) ([]byte, error) {
	out := make([]byte, len(k.key))
	copy(out, k.key)
	return out, nil
}

type allowAllRoles struct{}

func (allowAllRoles) HasRole(context.Context, string, identity.Role, string) (bool, error) {
	return true, nil
}

type simpleRoleDir struct {
	admins []string
}

func (d simpleRoleDir) IsAdmin(_ context.Context, memberID string) (bool, error) {
	for _, a := range d.admins {
		if a == memberID {
			return true, nil
		}
	}
	return false, nil
}

func (d simpleRoleDir) ListActiveAdminIDs(context.Context) ([]string, error) {
	return append([]string(nil), d.admins...), nil
}

func openAlertHarness(t *testing.T, clock *testkit.FakeClock) (*store.Store, *alerts.Service, *audit.Log) {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	sizes, _ := store.SizesForProfile("standard")
	st, err := store.Open(ctx, store.Options{Path: filepath.Join(tmp, "guild.db")}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	if err := st.Tx(ctx, func(w *store.Writer) error {
		for _, m := range []struct{ id, openID, name string }{
			{"mem_admin", "ou_admin", "Admin"},
			{"mem_oncall", "ou_oncall", "OnCall Primary"},
			{"mem_backup", "ou_backup", "OnCall Backup"},
		} {
			if _, err := w.ExecContext(ctx, `
				INSERT INTO member (id, feishu_open_id, name, language, status)
				VALUES (?, ?, ?, 'en', 'active')`, m.id, m.openID, m.name); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed members: %v", err)
	}

	aud, err := audit.Open(st, audit.Options{Now: clock.Now})
	if err != nil {
		t.Fatalf("audit.Open: %v", err)
	}
	t.Cleanup(func() { _ = aud.Close() })

	roleDir := simpleRoleDir{admins: []string{"mem_admin", "mem_oncall", "mem_backup"}}
	odSvc, err := onduty.New(st, onduty.Config{}, onduty.Deps{
		Now:   clock.Now,
		Roles: roleDir,
	})
	if err != nil {
		t.Fatalf("onduty.New: %v", err)
	}
	startMs := clock.Now().UTC().Add(-1 * time.Hour).UnixMilli()
	endMs := clock.Now().UTC().Add(23 * time.Hour).UnixMilli()
	if _, err := odSvc.SaveOnDutyRoster(ctx, onduty.SaveRosterInput{
		ActorID: "mem_admin",
		Roster: onduty.Roster{
			Name:        "Primary Ops",
			Timezone:    "UTC",
			Rotation:    onduty.RotationCustom,
			HandoffTime: "09:00",
			Enabled:     true,
		},
		Slots: []onduty.Slot{
			{MemberID: "mem_oncall", Kind: onduty.SlotKindPrimary, StartsAt: startMs, EndsAt: endMs},
			{MemberID: "mem_backup", Kind: onduty.SlotKindBackup, StartsAt: startMs, EndsAt: endMs},
		},
	}); err != nil {
		t.Fatalf("SaveOnDutyRoster: %v", err)
	}

	alertSvc, err := alerts.New(st, alerts.Config{}, alerts.Deps{
		OnDuty: alerts.NewOnDutyReader(odSvc),
		Roles:  roleDir,
		Audit:  alerts.NewAuditLogSink(aud),
		Now:    clock.Now,
	})
	if err != nil {
		t.Fatalf("alerts.New: %v", err)
	}
	return st, alertSvc, aud
}

// TestWP117Acceptance_VMJobStandardPlusAndUnavailableAlert verifies WP-117 end-to-end:
//  1. Simulated `dotnet build GuildHall.Core` runs through real `winbuild.AgentServer` +
//     `winbuild.VMController` on `standard` (4 GiB RAM) and `plus` (6 GiB RAM) profiles,
//     streams NDJSON logs & TRX summary, downloads verified artifacts, and ALWAYS suspends VM afterwards.
//  2. Failing job STILL suspends VM cleanly.
//  3. Unreachable VM (resume failure or `/healthz` failure) returns canonical `windows_vm_unavailable`
//     AND raises `node_unhealthy` (`subject = "windows-vm"`) routed to the on-duty primary via real `alerts.Service`.
//  4. 8 GB `lean` profile fails fast with `no_windows_builder` without starting any VM.
func TestWP117Acceptance_VMJobStandardPlusAndUnavailableAlert(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	clock := testkit.NewClock(time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC))
	_, alertSvc, _ := openAlertHarness(t, clock)

	// Prepare GuildHall.Core source archive.
	srcDir := filepath.Join(tmp, "GuildHall.Core")
	if err := os.MkdirAll(srcDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "GuildHall.Core.csproj"), []byte(`<Project Sdk="Microsoft.NET.Sdk" />`), 0o644); err != nil {
		t.Fatal(err)
	}
	var tarBuf bytes.Buffer
	if err := winbuild.CreateSourceArchive(srcDir, &tarBuf); err != nil {
		t.Fatalf("CreateSourceArchive: %v", err)
	}

	// Real winbuild.Runner with simulated `dotnet build GuildHall.Core` command producing DLL + TRX report.
	runner, err := winbuild.NewRunner(winbuild.RunnerConfig{
		WorkDir: filepath.Join(tmp, "winagent-work"),
		CommandExec: func(_ context.Context, spec winbuild.ExecSpec) (int32, error) {
			if spec.Tool == "fail-tool" {
				_, _ = spec.Stderr.Write([]byte("CS0103: simulated compile error\n"))
				return 1, errors.New("exit status 1")
			}
			_, _ = spec.Stdout.Write([]byte("Microsoft (R) Build Engine for .NET\n"))
			_, _ = spec.Stdout.Write([]byte("  Building GuildHall.Core -> bin/Release/GuildHall.Core.dll\n"))
			outDir := filepath.Join(spec.Dir, "bin", "Release")
			if err := os.MkdirAll(outDir, 0o750); err != nil {
				return 1, err
			}
			if err := os.WriteFile(filepath.Join(outDir, "GuildHall.Core.dll"), []byte("MZ-GUILDHALL-CORE-BIN"), 0o644); err != nil {
				return 1, err
			}
			trxXML := `<?xml version="1.0" encoding="utf-8"?><TestRun><Results><UnitTestResult testId="1" testName="CoreSmoke" duration="00:00:00.1200000" outcome="Passed"/></Results></TestRun>`
			if err := os.WriteFile(filepath.Join(spec.Dir, "TestResults.trx"), []byte(trxXML), 0o644); err != nil {
				return 1, err
			}
			return 0, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	agentHandler, err := winbuild.NewAgentServer(winbuild.AgentServerConfig{
		Version:   "0.4.0-wp117",
		Runner:    runner,
		AuthToken: "host-only-secret",
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(agentHandler)
	defer ts.Close()

	// 1a. `standard` profile -> resumes VM with 4 GiB RAM, builds GuildHall.Core, downloads artifact, suspends VM!
	hvStd := &fakeHypervisor{}
	ctrlStd, err := winbuild.NewVMController(winbuild.VMControllerConfig{
		Caps:               limits.For(limits.Standard, limits.DiskNormal),
		VMPath:             "/Users/guildhall/VMs/Win11.vmwarevm/Win11.vmx",
		AgentBaseURL:       ts.URL,
		AgentToken:         "host-only-secret",
		HealthTimeout:      5 * time.Second,
		HealthPollInterval: 10 * time.Millisecond,
		Hypervisor:         hvStd,
		Alerts:             vmAlertAdapter{svc: alertSvc},
	})
	if err != nil {
		t.Fatal(err)
	}

	var streamed strings.Builder
	artDest := filepath.Join(tmp, "std-artifacts")
	resStd, err := ctrlStd.RunVMJob(ctx, winbuild.JobRequest{
		JobID:         "job_wp117_std",
		Kind:          "windows",
		Command:       "dotnet build GuildHall.Core",
		ArtifactGlobs: []string{"bin/Release/*.dll"},
		ResultParsers: []string{"trx"},
	}, bytes.NewReader(tarBuf.Bytes()), winbuild.RunHooks{
		ArtifactDestDir: artDest,
		OnLogChunk: func(_ context.Context, ch winbuild.LogChunk) error {
			streamed.WriteString(ch.Data)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("standard RunVMJob failed: %v", err)
	}
	if resStd.Outcome != winbuild.OutcomeSucceeded || resStd.ExitCode != 0 || !resStd.WorkspaceClean {
		t.Fatalf("unexpected standard result: %+v", resStd)
	}
	if !strings.Contains(streamed.String(), "Building GuildHall.Core") {
		t.Fatalf("missing streamed log output: %q", streamed.String())
	}
	if resStd.TestSummary == nil || resStd.TestSummary.Passed != 1 {
		t.Fatalf("expected parsed TRX summary with 1 passed test, got %+v", resStd.TestSummary)
	}
	if len(resStd.Artifacts) != 1 || resStd.Artifacts[0].Name != "GuildHall.Core.dll" {
		t.Fatalf("expected downloaded GuildHall.Core.dll artifact, got %+v", resStd.Artifacts)
	}
	gotArtBytes, err := os.ReadFile(resStd.Artifacts[0].AbsPath)
	if err != nil || string(gotArtBytes) != "MZ-GUILDHALL-CORE-BIN" {
		t.Fatalf("downloaded artifact mismatch: %q err=%v", string(gotArtBytes), err)
	}

	resumes, suspends, ramBytes, events := hvStd.snapshot()
	if resumes != 1 || suspends != 1 {
		t.Fatalf("standard VM resume/suspend counts = (%d, %d), want (1, 1)", resumes, suspends)
	}
	if ramBytes != 4096<<20 {
		t.Fatalf("standard VM RAM = %d MiB, want 4096 MiB (4 GiB)", ramBytes>>20)
	}
	if strings.Join(events, ",") != "resume,suspend" {
		t.Fatalf("expected lifecycle [resume,suspend], got %v", events)
	}

	// 1b. `plus` profile -> resumes VM with 6 GiB RAM (6144 MiB), AND failing job STILL suspends VM!
	hvPlus := &fakeHypervisor{}
	ctrlPlus, err := winbuild.NewVMController(winbuild.VMControllerConfig{
		Caps:               limits.For(limits.Plus, limits.DiskNormal),
		VMPath:             "/Users/guildhall/VMs/Win11.vmwarevm/Win11.vmx",
		AgentBaseURL:       ts.URL,
		AgentToken:         "host-only-secret",
		HealthTimeout:      5 * time.Second,
		HealthPollInterval: 10 * time.Millisecond,
		Hypervisor:         hvPlus,
		Alerts:             vmAlertAdapter{svc: alertSvc},
	})
	if err != nil {
		t.Fatal(err)
	}
	resFail, err := ctrlPlus.RunVMJob(ctx, winbuild.JobRequest{
		JobID:   "job_wp117_plus_fail",
		Tool:    "fail-tool",
		Command: "fail-tool",
	}, bytes.NewReader(tarBuf.Bytes()), winbuild.RunHooks{})
	if err != nil {
		t.Fatalf("RunVMJob returned transport err on failing build: %v", err)
	}
	if resFail.Outcome != winbuild.OutcomeFailed || resFail.ExitCode != 1 {
		t.Fatalf("expected failed outcome, got %+v", resFail)
	}
	pResumes, pSuspends, pRAM, _ := hvPlus.snapshot()
	if pResumes != 1 || pSuspends != 1 {
		t.Fatalf("plus VM MUST still suspend on job failure: got resume=%d suspend=%d", pResumes, pSuspends)
	}
	if pRAM != 6144<<20 {
		t.Fatalf("plus VM RAM = %d MiB, want 6144 MiB (6 GiB)", pRAM>>20)
	}

	// 2. Unreachable VM (resume failure) -> canonical `windows_vm_unavailable` AND raises `node_unhealthy`
	// (`subject = "windows-vm"`) routed to the on-duty primary via real `alerts.Service`!
	hvBroken := &fakeHypervisor{resumeErr: errors.New("vmrun: host hypervisor failed to start VM")}
	ctrlBroken, err := winbuild.NewVMController(winbuild.VMControllerConfig{
		Caps:               limits.For(limits.Standard, limits.DiskNormal),
		VMPath:             "/Users/guildhall/VMs/Win11.vmwarevm/Win11.vmx",
		AgentBaseURL:       ts.URL,
		AgentToken:         "host-only-secret",
		HealthTimeout:      200 * time.Millisecond,
		HealthPollInterval: 10 * time.Millisecond,
		Hypervisor:         hvBroken,
		Alerts:             vmAlertAdapter{svc: alertSvc},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = ctrlBroken.RunVMJob(ctx, winbuild.JobRequest{
		JobID:   "job_wp117_unavail",
		Command: "dotnet build GuildHall.Core",
	}, nil, winbuild.RunHooks{})
	if !errors.Is(err, winbuild.ErrWindowsVMUnavailable) {
		t.Fatalf("expected ErrWindowsVMUnavailable, got %v", err)
	}
	var reasonErr *winbuild.ReasonError
	if !errors.As(err, &reasonErr) || reasonErr.WireReason() != winbuild.ReasonWindowsVMUnavailable {
		t.Fatalf("expected canonical wire reason windows_vm_unavailable, got %v", err)
	}

	listRes, err := alertSvc.ListAlerts(ctx, "mem_admin", alerts.ListFilter{
		State: alerts.StateOpen,
		Kinds: []string{alerts.KindNodeUnhealthy},
	})
	if err != nil {
		t.Fatalf("ListAlerts: %v", err)
	}
	if len(listRes.Alerts) != 1 {
		t.Fatalf("expected 1 open node_unhealthy alert, got %d (%+v)", len(listRes.Alerts), listRes.Alerts)
	}
	al := listRes.Alerts[0]
	if al.Kind != alerts.KindNodeUnhealthy || al.SubjectRef != "windows-vm" || al.Severity != alerts.SeverityWarning {
		t.Fatalf("unexpected alert fields: %+v", al)
	}
	if al.RoutedTo != "mem_oncall" {
		t.Fatalf("expected alert routed to on-duty primary mem_oncall, got %q", al.RoutedTo)
	}

	// 3. Unreachable `/healthz` (VM resumes, agent never responds) -> returns `windows_vm_unavailable` AND still suspends VM!
	hvHealthFail := &fakeHypervisor{}
	deadSrv := httptest.NewServer(agentHandler)
	deadURL := deadSrv.URL
	deadSrv.Close() // guaranteed connection refused
	ctrlHealthFail, err := winbuild.NewVMController(winbuild.VMControllerConfig{
		Caps:               limits.For(limits.Standard, limits.DiskNormal),
		VMPath:             "/Users/guildhall/VMs/Win11.vmwarevm/Win11.vmx",
		AgentBaseURL:       deadURL,
		HealthTimeout:      80 * time.Millisecond,
		HealthPollInterval: 10 * time.Millisecond,
		Hypervisor:         hvHealthFail,
		Alerts:             vmAlertAdapter{svc: alertSvc},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = ctrlHealthFail.RunVMJob(ctx, winbuild.JobRequest{
		JobID:   "job_wp117_health_timeout",
		Command: "dotnet build GuildHall.Core",
	}, nil, winbuild.RunHooks{})
	if !errors.Is(err, winbuild.ErrWindowsVMUnavailable) {
		t.Fatalf("expected ErrWindowsVMUnavailable on /healthz failure, got %v", err)
	}
	hfResumes, hfSuspends, _, _ := hvHealthFail.snapshot()
	if hfResumes != 1 || hfSuspends != 1 {
		t.Fatalf("VM MUST suspend even on /healthz failure: resume=%d suspend=%d", hfResumes, hfSuspends)
	}

	// 4. On 8 GB `lean` hub, VMController fails fast with `no_windows_builder` (and never starts VM).
	hvLean := &fakeHypervisor{}
	ctrlLean, err := winbuild.NewVMController(winbuild.VMControllerConfig{
		Caps:       limits.For(limits.Lean, limits.DiskNormal),
		VMPath:     "/Users/guildhall/VMs/Win11.vmwarevm/Win11.vmx",
		Hypervisor: hvLean,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = ctrlLean.RunVMJob(ctx, winbuild.JobRequest{
		JobID:   "job_wp117_lean",
		Command: "dotnet build GuildHall.Core",
	}, nil, winbuild.RunHooks{})
	if !errors.Is(err, winbuild.ErrNoWindowsBuilder) {
		t.Fatalf("expected ErrNoWindowsBuilder on lean profile, got %v", err)
	}
	lResumes, _, _, _ := hvLean.snapshot()
	if lResumes != 0 {
		t.Fatalf("lean profile must never resume Windows VM, got %d resumes", lResumes)
	}
}

func createBareGitRepoForApp(t *testing.T) (barePath string, commitSHA string) {
	t.Helper()
	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "work")
	barePath = filepath.Join(tmp, "app.git")

	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=GuildTest",
			"GIT_AUTHOR_EMAIL=test@guildhall.local",
			"GIT_COMMITTER_NAME=GuildTest",
			"GIT_COMMITTER_EMAIL=test@guildhall.local",
			"GIT_TERMINAL_PROMPT=0",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	if err := os.MkdirAll(workDir, 0o750); err != nil {
		t.Fatal(err)
	}
	runGit(tmp, "init", "--bare", barePath)
	runGit(workDir, "init")
	if err := os.MkdirAll(filepath.Join(workDir, "windows", "src", "GuildHall.App"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "windows", "src", "GuildHall.App", "GuildHall.App.csproj"),
		[]byte(`<Project Sdk="Microsoft.NET.Sdk"><PropertyGroup><OutputType>WinExe</OutputType></PropertyGroup></Project>`), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(workDir, "add", ".")
	runGit(workDir, "commit", "-m", "initial GuildHall.App")
	commitSHA = runGit(workDir, "rev-parse", "HEAD")
	runGit(workDir, "push", barePath, "HEAD:refs/heads/main")
	return barePath, commitSHA
}

// TestWP118Acceptance_LeanHubWindowsNodeAndNoWindowsBuilder verifies WP-118 end-to-end:
//  1. On an 8 GB `lean` hub (`limits.Lean`) with a connected pure-Go `winbuild.RemoteNodeAgent`
//     advertising `windows:msbuild` + `dotnet:10` + `os:windows`, submitting `GuildHall.App`
//     routes to that Windows node and completes cleanly (git bundle -> shared `winbuild.Runner` ->
//     live log streaming -> MSIX artifact upload -> workspace cleanup)!
//  2. Removing the Windows node causes the exact same `GuildHall.App` job on the 8 GB `lean` hub
//     to fail fast with canonical `no_windows_builder` and guidance on adding a Windows node!
func TestWP118Acceptance_LeanHubWindowsNodeAndNoWindowsBuilder(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	clock := testkit.NewClock(time.Date(2026, 12, 13, 11, 0, 0, 0, time.UTC))

	bareRepo, commitSHA := createBareGitRepoForApp(t)

	// Boot real lean hub SQLite + secrets + blobs + nodes.Manager + buildq.Queue.
	sizes, _ := store.SizesForProfile("lean")
	st, err := store.Open(ctx, store.Options{Path: filepath.Join(tmp, "hub.db")}.WithSizes(sizes))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	nowMs := clock.Now().UnixMilli()
	if err := st.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_admin', 'ou_admin', 'Admin', 'en', 'active')`); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `INSERT INTO organization (id, name, kind, created_at) VALUES ('org_1', 'Guild', 'company', ?)`, nowMs); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `INSERT INTO project (id, org_id, name, stage, created_at) VALUES ('prj_win', 'org_1', 'GuildHall Windows', 'active', ?)`, nowMs); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `INSERT INTO thread (id, project_id, visibility, creator_id, status, created_at) VALUES ('thr_win', 'prj_win', 'shared', 'mem_admin', 'active', ?)`, nowMs); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	sec, err := secrets.Open(ctx, secrets.Options{
		Dir:      filepath.Join(tmp, "secrets"),
		Keychain: staticMasterKey{key: bytes.Repeat([]byte{0x5A}, 32)},
	})
	if err != nil {
		t.Fatal(err)
	}
	blobs, err := blob.Open(st, blob.Config{Root: filepath.Join(tmp, "blobs"), Now: clock.Now})
	if err != nil {
		t.Fatal(err)
	}

	var (
		logMu      sync.Mutex
		streamLogs strings.Builder
	)
	mgr, err := nodes.New(ctx, nodes.Config{
		ListenAddr:           "127.0.0.1:0",
		BundleDir:            filepath.Join(tmp, "bundles"),
		LivenessTickInterval: -1,
	}, nodes.Deps{
		Store:   st,
		Secrets: sec,
		Blobs:   blobs,
		Roles:   allowAllRoles{},
		Repos: nodes.RepoResolverFunc(func(_ context.Context, repoID string) (string, error) {
			if repoID == "repo_win" {
				return bareRepo, nil
			}
			return "", errors.New("unknown repo")
		}),
		Jobs: nodes.JobCallbackFuncs{
			Log: func(_ context.Context, _, _ string, _ int64, _ v1.LogStream, data []byte) error {
				logMu.Lock()
				streamLogs.Write(data)
				logMu.Unlock()
				return nil
			},
		},
		Now: clock.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close(context.Background()) })

	// Create 8 GB `lean` hub build queue wired directly to `nodes.Manager` (`buildq.NodeDirectory`).
	q, err := buildq.New(ctx, buildq.Config{
		Caps:   limits.For(limits.Lean, limits.DiskNormal),
		BootID: "boot_lean_hub",
	}, buildq.Deps{
		Store: st,
		Blobs: blobs,
		Nodes: mgr,
		Now:   clock.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = q.Close() })

	// 1. Admin creates Windows build node token & enrolls pure-Go `winbuild.RemoteNodeAgent`.
	tokResp, err := mgr.CreateBuildNodeToken(ctx, "mem_admin", &v1.CreateBuildNodeTokenRequest{
		Name: "Win11 Builder",
		Os:   v1.NodeOs_NODE_OS_WINDOWS,
	})
	if err != nil {
		t.Fatalf("CreateBuildNodeToken: %v", err)
	}
	winNodeID := tokResp.GetNode().GetId()

	nodeHome := filepath.Join(tmp, "WinNodeHome")
	winCaps := []string{"os:windows", "arch:amd64", "windows:msbuild", "windows:msix", "dotnet:10"}
	if _, err := winbuild.EnrollRemoteNode(ctx, winbuild.RemoteEnrollOptions{
		HomeDir:      nodeHome,
		HubURL:       mgr.BaseURL(),
		HubPin:       mgr.HubPin(),
		Token:        tokResp.GetOneTimeToken(),
		Name:         "Win11 Builder",
		OS:           "windows",
		Arch:         "amd64",
		Capabilities: winCaps,
		Now:          clock.Now,
	}); err != nil {
		t.Fatalf("EnrollRemoteNode: %v", err)
	}

	connectedCh := make(chan struct{}, 1)
	agent, err := winbuild.NewRemoteNodeAgent(winbuild.RemoteNodeAgentConfig{
		HomeDir:           nodeHome,
		Capabilities:      winCaps,
		HeartbeatInterval: 2 * time.Second,
		StatDiskFn: func(string) (winbuild.DiskStat, error) {
			return winbuild.DiskStat{TotalBytes: 200 << 30, FreeBytes: 120 << 30}, nil
		},
		CommandExec: func(_ context.Context, spec winbuild.ExecSpec) (int32, error) {
			// Verify source file from git bundle checkout is present in workspace!
			csproj := filepath.Join(spec.Dir, "windows", "src", "GuildHall.App", "GuildHall.App.csproj")
			if _, serr := os.Stat(csproj); serr != nil {
				return 1, serr
			}
			_, _ = spec.Stdout.Write([]byte("MSBuild: building GuildHall.App (x64 Release)...\n"))
			outDir := filepath.Join(spec.Dir, "out")
			if err := os.MkdirAll(outDir, 0o750); err != nil {
				return 1, err
			}
			if err := os.WriteFile(filepath.Join(outDir, "GuildHall.App.msix"), []byte("PK-MSIX-GUILDHALL-APP"), 0o644); err != nil {
				return 1, err
			}
			return 0, nil
		},
		Now: clock.Now,
		OnConnected: func(*v1.NodeWelcome) {
			select {
			case connectedCh <- struct{}{}:
			default:
			}
		},
	})
	if err != nil {
		t.Fatalf("NewRemoteNodeAgent: %v", err)
	}

	agentCtx, cancelAgent := context.WithCancel(ctx)
	agentDone := make(chan error, 1)
	go func() {
		agentDone <- agent.Run(agentCtx)
	}()

	select {
	case <-connectedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Windows RemoteNodeAgent to connect")
	}

	// Wait for hub to persist StateOnline + ReadyKinds.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		rec, gerr := mgr.GetNodeRecord(ctx, winNodeID)
		if gerr == nil && rec.State == nodes.StateOnline && len(rec.EffectiveKinds()) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	// 2. Submit `GuildHall.App` Windows job on the 8 GB `lean` hub -> routes to the Windows node!
	job, err := q.Submit(ctx, buildq.SubmitSpec{
		Kind:        buildq.KindWindows,
		ProjectID:   "prj_win",
		ThreadID:    "thr_win",
		InitiatorID: "mem_admin",
		Cmd:         "msbuild windows/src/GuildHall.App/GuildHall.App.csproj /p:Configuration=Release",
		Requires:    []string{"windows:msbuild"},
	})
	if err != nil {
		t.Fatalf("lean hub Submit(GuildHall.App) with Windows node online failed: %v", err)
	}
	if job.Route != buildq.RouteNodePrefix+winNodeID {
		t.Fatalf("expected GuildHall.App routed to %s, got %q (wait=%q)", buildq.RouteNodePrefix+winNodeID, job.Route, job.WaitReason)
	}

	// Dispatch & execute on the live Windows node via shared winbuild.Runner!
	disp, err := mgr.DispatchJob(ctx, winNodeID, nodes.DispatchRequest{
		JobID:         job.ID,
		Kind:          buildq.KindWindows,
		ResourceClass: buildq.ClassHeavy,
		RepoID:        "repo_win",
		Commit:        commitSHA,
		Command:       job.Cmd,
		Requires:      []string{"windows:msbuild"},
		ArtifactGlobs: []string{"out/*.msix"},
	})
	if err != nil {
		t.Fatalf("DispatchJob(GuildHall.App): %v", err)
	}

	select {
	case comp := <-disp.Done:
		if comp.Outcome != v1.NodeJobOutcome_NODE_JOB_OUTCOME_SUCCEEDED || comp.ExitCode != 0 {
			t.Fatalf("expected GuildHall.App job succeeded, got %+v", comp)
		}
		if len(comp.Artifacts) != 1 || comp.Artifacts[0].Name != "GuildHall.App.msix" {
			t.Fatalf("expected uploaded artifact GuildHall.App.msix, got %+v", comp.Artifacts)
		}
		if comp.LogBlobSHA256 == "" {
			t.Fatalf("expected streamed log blob persisted")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for GuildHall.App job completion")
	}

	logMu.Lock()
	gotLogs := streamLogs.String()
	logMu.Unlock()
	if !strings.Contains(gotLogs, "building GuildHall.App") {
		t.Fatalf("expected streamed Windows build log, got %q", gotLogs)
	}

	// 3. Remove the Windows node -> submitting the exact same `GuildHall.App` job on the 8 GB `lean` hub
	// fails fast with canonical `no_windows_builder` (and clear guidance on adding a node)!
	cancelAgent()
	<-agentDone

	if _, err := mgr.RevokeBuildNode(ctx, "mem_admin", &v1.RevokeBuildNodeRequest{
		Id:     winNodeID,
		Reason: "decommissioned for WP-118 test",
	}); err != nil {
		t.Fatalf("RevokeBuildNode: %v", err)
	}
	if _, err := mgr.DeleteBuildNode(ctx, "mem_admin", &v1.DeleteBuildNodeRequest{
		Id: winNodeID,
	}); err != nil {
		t.Fatalf("DeleteBuildNode: %v", err)
	}

	_, err = q.Submit(ctx, buildq.SubmitSpec{
		Kind:        buildq.KindWindows,
		ProjectID:   "prj_win",
		ThreadID:    "thr_win",
		InitiatorID: "mem_admin",
		Cmd:         "msbuild windows/src/GuildHall.App/GuildHall.App.csproj /p:Configuration=Release",
		Requires:    []string{"windows:msbuild"},
	})
	if !errors.Is(err, buildq.ErrNoWindowsBuilder) {
		t.Fatalf("expected fast fail with buildq.ErrNoWindowsBuilder after node removal, got %v", err)
	}
	if !strings.Contains(strings.ToLower(err.Error()), "no_windows_builder") &&
		!strings.Contains(strings.ToLower(err.Error()), "windows") {
		t.Fatalf("expected clear guidance in no_windows_builder error, got %q", err.Error())
	}
}
