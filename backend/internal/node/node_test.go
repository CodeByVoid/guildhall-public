package node

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/nodes"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

// --- Shared Test Harness & Doubles ---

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

type fakeHubEnv struct {
	dir   string
	clock *testkit.FakeClock
	st    *store.Store
	blobs *blob.Store
	mgr   *nodes.Manager
	cb    *recordingHubCallbacks
}

type recordingHubCallbacks struct {
	mu       sync.Mutex
	accepted []string
	declined map[string]string
	logs     map[string][]byte
	results  map[string]*v1.JobResult
}

func newRecordingHubCallbacks() *recordingHubCallbacks {
	return &recordingHubCallbacks{
		declined: make(map[string]string),
		logs:     make(map[string][]byte),
		results:  make(map[string]*v1.JobResult),
	}
}

func (c *recordingHubCallbacks) OnJobAccepted(_ context.Context, jobID, _ string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.accepted = append(c.accepted, jobID)
	return nil
}

func (c *recordingHubCallbacks) OnJobDeclined(_ context.Context, jobID, _, reason string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.declined[jobID] = reason
	return nil
}

func (c *recordingHubCallbacks) OnJobProgress(context.Context, string, string, v1.JobPhase, *int32, string) error {
	return nil
}

func (c *recordingHubCallbacks) OnJobLog(_ context.Context, jobID, _ string, _ int64, _ v1.LogStream, data []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.logs[jobID] = append(c.logs[jobID], data...)
	return nil
}

func (c *recordingHubCallbacks) OnJobResult(_ context.Context, jobID, _ string, res *v1.JobResult, _ string, _ bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.results[jobID] = res
	return nil
}

func (c *recordingHubCallbacks) OnJobInterrupted(context.Context, string, string, string) error {
	return nil
}

func newFakeHubEnv(t *testing.T, cfgMut func(*nodes.Config), depsMut func(*nodes.Deps)) *fakeHubEnv {
	t.Helper()
	dir := t.TempDir()
	clock := testkit.NewClock(time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC))

	sizes, _ := store.SizesForProfile("lean")
	st, err := store.Open(context.Background(), store.Options{Path: filepath.Join(dir, "guild.db")}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	// Seed admin member for build_nodes FK constraint.
	if err := st.Tx(context.Background(), func(w *store.Writer) error {
		_, err := w.ExecContext(context.Background(), `
			INSERT INTO member (id, feishu_open_id, name, language, status)
			VALUES ('mem_admin', 'ou_admin', 'Lin Admin', 'en', 'active')`)
		return err
	}); err != nil {
		t.Fatalf("seed member: %v", err)
	}

	masterKey := make([]byte, 32)
	for i := range masterKey {
		masterKey[i] = byte(i + 1)
	}
	secStore, err := secrets.Open(context.Background(), secrets.Options{
		Dir:      filepath.Join(dir, "secrets"),
		Keychain: staticMasterKey{key: masterKey},
	})
	if err != nil {
		t.Fatalf("open secrets: %v", err)
	}

	blobStore, err := blob.Open(st, blob.Config{
		Root: filepath.Join(dir, "blobs"),
		Now:  clock.Now,
	})
	if err != nil {
		t.Fatalf("open blobs: %v", err)
	}

	cb := newRecordingHubCallbacks()
	cfg := nodes.Config{
		ListenAddr:           "127.0.0.1:0",
		BundleDir:            filepath.Join(dir, "bundles"),
		HeartbeatInterval:    10 * time.Second,
		LivenessTickInterval: -1,
	}
	if cfgMut != nil {
		cfgMut(&cfg)
	}
	deps := nodes.Deps{
		Store:   st,
		Secrets: secStore,
		Blobs:   blobStore,
		Roles:   allowAllRoles{},
		Jobs:    cb,
		Now:     clock.Now,
	}
	if depsMut != nil {
		depsMut(&deps)
	}

	mgr, err := nodes.New(context.Background(), cfg, deps)
	if err != nil {
		t.Fatalf("new nodes manager: %v", err)
	}
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatalf("start nodes manager: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close(context.Background()) })

	return &fakeHubEnv{
		dir:   dir,
		clock: clock,
		st:    st,
		blobs: blobStore,
		mgr:   mgr,
		cb:    cb,
	}
}

type fakeProber struct {
	mu         sync.Mutex
	os         string
	arch       string
	caps       []string
	disk       DiskStat
	userActive bool
	now        func() time.Time
}

func (p *fakeProber) setDisk(d DiskStat) {
	p.mu.Lock()
	p.disk = d
	p.mu.Unlock()
}

func (p *fakeProber) Probe(_ context.Context, _ string) (ProbeResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	nowMs := time.Now().UTC().UnixMilli()
	if p.now != nil {
		nowMs = p.now().UTC().UnixMilli()
	}
	osStr := p.os
	if osStr == "" {
		osStr = nodes.OSMacOS
	}
	archStr := p.arch
	if archStr == "" {
		archStr = "arm64"
	}
	return ProbeResult{
		OS:           osStr,
		Arch:         archStr,
		Capabilities: append([]string(nil), p.caps...),
		Disk:         p.disk,
		UserActive:   p.userActive,
		Resources: &v1.NodeResources{
			CpuCores:       12,
			MemBytes:       32 << 30,
			DiskFreeBytes:  p.disk.FreeBytes,
			DiskTotalBytes: p.disk.TotalBytes,
			Load1:          1.25,
			NodeTimeMs:     nowMs,
		},
	}, nil
}

func (p *fakeProber) SampleResources(_ context.Context, _ string) (ResourceSample, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	nowMs := time.Now().UTC().UnixMilli()
	if p.now != nil {
		nowMs = p.now().UTC().UnixMilli()
	}
	return ResourceSample{
		Disk:       p.disk,
		UserActive: p.userActive,
		Resources: &v1.NodeResources{
			CpuCores:       12,
			MemBytes:       32 << 30,
			DiskFreeBytes:  p.disk.FreeBytes,
			DiskTotalBytes: p.disk.TotalBytes,
			Load1:          1.25,
			NodeTimeMs:     nowMs,
		},
	}, nil
}

type fakeSimTeardownRunner struct {
	mu          sync.Mutex
	listCalls   int
	bootedUDID  string
	shutdownIDs []string
}

func (f *fakeSimTeardownRunner) Run(_ context.Context, _ []string, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if name == "xcrun" && len(args) >= 4 && args[0] == "simctl" && args[1] == "list" {
		f.listCalls++
		if f.listCalls == 1 {
			// Before job starts: no simulators booted.
			return []byte(`{"devices":{"com.apple.CoreSimulator.SimRuntime.iOS-27-0":[]}}`), nil
		}
		// After job finishes: job booted f.bootedUDID!
		return []byte(`{"devices":{"com.apple.CoreSimulator.SimRuntime.iOS-27-0":[{"udid":"` + f.bootedUDID + `","state":"Booted"}]}}`), nil
	}
	if name == "xcrun" && len(args) >= 3 && args[0] == "simctl" && args[1] == "shutdown" {
		f.shutdownIDs = append(f.shutdownIDs, args[2])
		return []byte("ok"), nil
	}
	return nil, nil
}

func (f *fakeSimTeardownRunner) Shutdowns() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.shutdownIDs...)
}

func mustGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=Guild Test",
		"GIT_AUTHOR_EMAIL=test@guildhall.local",
		"GIT_COMMITTER_NAME=Guild Test",
		"GIT_COMMITTER_EMAIL=test@guildhall.local",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func createTestRepoAndCommits(t *testing.T) (barePath, commit1, commit2, commit3 string, patchBytes []byte) {
	t.Helper()
	root := t.TempDir()
	work := filepath.Join(root, "work")
	barePath = filepath.Join(root, "app.git")
	if err := os.MkdirAll(work, 0o750); err != nil {
		t.Fatal(err)
	}
	mustGit(t, work, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(work, "README.md"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, work, "add", ".")
	mustGit(t, work, "commit", "-m", "commit 1")
	commit1 = mustGit(t, work, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(work, "App.swift"), []byte("let version = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, work, "add", ".")
	mustGit(t, work, "commit", "-m", "commit 2")
	commit2 = mustGit(t, work, "rev-parse", "HEAD")

	// Generate an uncommitted binary-compatible git patch on top of commit2.
	if err := os.WriteFile(filepath.Join(work, "App.swift"), []byte("let version = 2\nlet patched = true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	patchStr := mustGit(t, work, "diff", "--binary")
	patchBytes = []byte(patchStr + "\n")
	mustGit(t, work, "checkout", "--", "App.swift")

	if err := os.WriteFile(filepath.Join(work, "Step3.swift"), []byte("let step = 3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, work, "add", ".")
	mustGit(t, work, "commit", "-m", "commit 3")
	commit3 = mustGit(t, work, "rev-parse", "HEAD")

	mustGit(t, root, "clone", "--bare", work, barePath)
	return barePath, commit1, commit2, commit3, patchBytes
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", desc)
}

// --- 1. Full End-to-End Integration & Acceptance Test ---

func TestNodeEndToEndIOSUITestJobWithTeardownAndCleanup(t *testing.T) {
	barePath, _, commit2, commit3, samplePatch := createTestRepoAndCommits(t)

	env := newFakeHubEnv(t, nil, func(d *nodes.Deps) {
		d.Repos = nodes.RepoResolverFunc(func(_ context.Context, repoID string) (string, error) {
			if repoID == "repo_ios" {
				return barePath, nil
			}
			return "", errors.New("unknown repo")
		})
	})
	ctx := context.Background()

	// Create build node token on hub ("Lin's Mac").
	tokResp, err := env.mgr.CreateBuildNode(ctx, "mem_admin", &v1.CreateBuildNodeTokenRequest{
		Name: "Lin's Mac",
		Os:   v1.NodeOs_NODE_OS_MACOS,
	})
	if err != nil {
		t.Fatalf("CreateBuildNode: %v", err)
	}

	prober := &fakeProber{
		os:   nodes.OSMacOS,
		arch: "arm64",
		caps: []string{"os:macos-26.6", "arch:arm64", "xcode:27.2", "sim:iOS-27", "go:1.26", "swift:6.2", "gui:yes"},
		disk: DiskStat{TotalBytes: 500 << 30, FreeBytes: 300 << 30}, // 40% used
		now:  env.clock.Now,
	}

	nodeHome := filepath.Join(t.TempDir(), "GuildHallNode")

	// Enrollment with wrong hub pin MUST fail!
	if _, err := Enroll(ctx, EnrollOptions{
		HomeDir: nodeHome,
		HubURL:  env.mgr.BaseURL(),
		HubPin:  "sha256:" + strings.Repeat("a", 64),
		Token:   tokResp.GetOneTimeToken(),
		Name:    "Lin's Mac",
		Prober:  prober,
		Now:     env.clock.Now,
	}); err == nil {
		t.Fatal("expected enrollment with wrong hub pin to fail")
	}

	// Enrollment with valid pin + one-time token MUST succeed and store 0600/0700 credentials.
	enrolled, err := Enroll(ctx, EnrollOptions{
		HomeDir: nodeHome,
		HubURL:  env.mgr.BaseURL(),
		HubPin:  env.mgr.HubPin(),
		Token:   tokResp.GetOneTimeToken(),
		Name:    "Lin's Mac",
		Version: "0.3.0-wp116",
		Prober:  prober,
		Now:     env.clock.Now,
	})
	if err != nil {
		t.Fatalf("Enroll: %v", err)
	}
	if enrolled.NodeID != tokResp.GetNode().GetId() {
		t.Fatalf("enrolled NodeID = %q, want %q", enrolled.NodeID, tokResp.GetNode().GetId())
	}

	layout := LayoutFor(nodeHome)
	if st, err := os.Stat(layout.CertsDir); err != nil || st.Mode().Perm() != 0o700 {
		t.Fatalf("certs dir mode = %o, err=%v; want 0700", st.Mode().Perm(), err)
	}
	for _, f := range []string{layout.ClientKeyPath, layout.ClientCertPath, layout.CACertPath, layout.HubPinPath, layout.ConfigPath} {
		st, err := os.Stat(f)
		if err != nil {
			t.Fatalf("expected enrolled file %s: %v", f, err)
		}
		if st.Mode().Perm() != 0o600 {
			t.Fatalf("file %s mode = %o, want 0600", f, st.Mode().Perm())
		}
	}

	// Launch real node Agent with fake simulator teardown runner.
	simTear := &fakeSimTeardownRunner{bootedUDID: "SIM-IOS-27-AAAA"}
	var (
		finishedMu sync.Mutex
		finished   []JobRunResult
	)

	agent, err := NewAgent(AgentConfig{
		HomeDir:           nodeHome,
		Version:           "0.3.0-wp116",
		HeartbeatOverride: 100 * time.Millisecond,
		Prober:            prober,
		TeardownRunner:    simTear,
		Now:               env.clock.Now,
		OnJobFinished: func(res JobRunResult) {
			finishedMu.Lock()
			finished = append(finished, res)
			finishedMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}

	agentCtx, agentCancel := context.WithCancel(ctx)
	agentDone := make(chan error, 1)
	go func() {
		agentDone <- agent.Run(agentCtx)
	}()
	defer func() {
		agentCancel()
		<-agentDone
	}()

	// Wait until node is online on hub and advertising xcode:27.2, sim:iOS-27, and ui-test.
	waitUntil(t, 5*time.Second, "node online with ui-test ready", func() bool {
		rec, err := env.mgr.GetNodeRecord(ctx, enrolled.NodeID)
		if err != nil || rec.State != nodes.StateOnline {
			return false
		}
		return len(rec.Meta.ReadyKinds) > 0 && nodes.CapabilitiesCover(rec.Capabilities, "sim:iOS-27")
	})

	// Verify 8 GB lean hub routes a heavy iOS UI-test job to `node:<id>` ("node: Lin's Mac")!
	q, err := buildq.New(ctx, buildq.Config{Caps: limits.For(limits.Lean, limits.DiskNormal)}, buildq.Deps{
		Store: env.st,
		Nodes: env.mgr,
		Now:   env.clock.Now,
	})
	if err != nil {
		t.Fatalf("buildq.New: %v", err)
	}
	t.Cleanup(func() { _ = q.Close() })

	routedJob, err := q.Submit(ctx, buildq.SubmitSpec{
		Kind:     buildq.KindUITest,
		Tool:     "xcodebuild",
		Args:     []string{"test", "-destination", "platform=iOS Simulator,OS=27.2"},
		WorkDir:  t.TempDir(),
		Requires: []string{"xcode:27.2", "sim:iOS-27"},
	})
	if err != nil {
		t.Fatalf("buildq.Submit ui-test: %v", err)
	}
	wantRoute := buildq.RouteNodePrefix + enrolled.NodeID
	if routedJob.Route != wantRoute {
		t.Fatalf("8 GB lean hub routed ui-test to %q, want %q (node: Lin's Mac)", routedJob.Route, wantRoute)
	}

	// Dispatch simulated iOS UI-test job through real hub `nodes.Manager.DispatchJob`.
	// Verifies: commit2 + patch applied, JUnit XML parsed, secret redacted in streamed log,
	// artifact uploaded with X-Guild-SHA256, simulator shut down, and <home>/jobs/<job_id> clean!
	jobID := "job_ios_uitest_01"
	cmdScript := `set -e
grep -q "let patched = true" App.swift
mkdir -p artifacts
cat > artifacts/TEST-LoginUITests.xml <<'XML'
<testsuite name="LoginUITests" tests="2" failures="0" skipped="0" time="1.40">
  <testcase classname="LoginUITests" name="testSignIn" time="0.70"/>
  <testcase classname="LoginUITests" name="testTimeline" time="0.70"/>
</testsuite>
XML
printf 'iOS UI test screenshot archive OK\n' > artifacts/ui-report.txt
echo "running on node: Lin's Mac"
echo "leaked-token-check ghp_1234567890abcdefghij123456"
`
	dj, err := env.mgr.DispatchJob(ctx, enrolled.NodeID, nodes.DispatchRequest{
		JobID:         jobID,
		Kind:          buildq.KindUITest,
		ResourceClass: buildq.ClassHeavy,
		RepoID:        "repo_ios",
		Commit:        commit2,
		PatchBytes:    samplePatch,
		Command:       "/bin/sh -c " + shellQuote(cmdScript),
		Requires:      []string{"xcode:27.2", "sim:iOS-27"},
		ArtifactGlobs: []string{"artifacts/*.txt", "artifacts/*.xml"},
	})
	if err != nil {
		t.Fatalf("DispatchJob: %v", err)
	}

	var comp nodes.JobCompletion
	select {
	case comp = <-dj.Done:
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for iOS UI-test job completion")
	}

	if comp.Outcome != v1.NodeJobOutcome_NODE_JOB_OUTCOME_SUCCEEDED || comp.ExitCode != 0 {
		t.Fatalf("job completion = %+v, want SUCCEEDED exit 0", comp)
	}
	if !strings.Contains(comp.Summary, "2 passed") {
		t.Fatalf("expected parsed JUnit summary containing '2 passed', got %q", comp.Summary)
	}

	// Verify streamed log blob in hub blob.Store has UI-test output AND scrubbed secret token.
	if comp.LogBlobSHA256 == "" {
		t.Fatal("expected non-empty LogBlobSHA256")
	}
	lf, _, err := env.blobs.OpenFile(ctx, comp.LogBlobSHA256)
	if err != nil {
		t.Fatalf("open log blob: %v", err)
	}
	logRaw, _ := io.ReadAll(lf)
	_ = lf.Close()
	logStr := string(logRaw)
	if !strings.Contains(logStr, "running on node: Lin's Mac") {
		t.Fatalf("log missing expected output: %q", logStr)
	}
	if strings.Contains(logStr, "ghp_1234567890abcdefghij123456") || !strings.Contains(logStr, "[REDACTED:TOKEN]") {
		t.Fatalf("expected scrubbed secret token in node logs, got: %q", logStr)
	}

	// Verify uploaded artifacts exist in hub blob.Store with verified hashes.
	if len(comp.Artifacts) != 2 {
		t.Fatalf("uploaded artifact count = %d, want 2 (%+v)", len(comp.Artifacts), comp.Artifacts)
	}
	for _, art := range comp.Artifacts {
		if _, err := env.blobs.Stat(ctx, art.SHA256); err != nil {
			t.Fatalf("artifact %s (%s) missing from hub blob store: %v", art.Name, art.SHA256, err)
		}
	}

	// Verify simulator teardown shut down the booted simulator!
	shutdowns := simTear.Shutdowns()
	if len(shutdowns) != 1 || shutdowns[0] != "SIM-IOS-27-AAAA" {
		t.Fatalf("simulator shutdowns = %v, want [SIM-IOS-27-AAAA]", shutdowns)
	}

	// Verify ephemeral job work directory `<home>/jobs/<job_id>` is completely removed!
	jobDir := filepath.Join(layout.JobsDir, jobID)
	if _, err := os.Stat(jobDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected job dir %s to be completely removed, stat err=%v", jobDir, err)
	}
	if entries, err := os.ReadDir(layout.JobsDir); err != nil || len(entries) != 0 {
		t.Fatalf("expected %s to be empty after job completion, got entries=%v err=%v", layout.JobsDir, entries, err)
	}

	// Verify CachedRepo tips were sent to hub so a second job on commit3 gets an incremental bundle!
	waitUntil(t, 3*time.Second, "cached repo tips reported to hub", func() bool {
		rec, err := env.mgr.GetNodeRecord(ctx, enrolled.NodeID)
		if err != nil {
			return false
		}
		return len(rec.Meta.CachedRepos["repo_ios"]) > 0
	})

	dj2, err := env.mgr.DispatchJob(ctx, enrolled.NodeID, nodes.DispatchRequest{
		JobID:         "job_ios_inc_02",
		Kind:          buildq.KindCompile,
		ResourceClass: buildq.ClassStandard,
		RepoID:        "repo_ios",
		Commit:        commit3,
		Command:       `/bin/sh -c "grep -q 'let step = 3' Step3.swift && echo incremental-ok"`,
	})
	if err != nil {
		t.Fatalf("DispatchJob #2 (incremental): %v", err)
	}
	select {
	case comp2 := <-dj2.Done:
		if comp2.Outcome != v1.NodeJobOutcome_NODE_JOB_OUTCOME_SUCCEEDED {
			t.Fatalf("job #2 failed: %+v", comp2)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for job #2")
	}
	if entries, err := os.ReadDir(layout.JobsDir); err != nil || len(entries) != 0 {
		t.Fatalf("expected jobs/ empty after job #2, got %v (err=%v)", entries, err)
	}
}

// --- 2. Disk >= 85% Refusal & Heartbeat Reporting Test ---

func TestNodeDiskGuardRefusesOfferAndReportsDiskLow(t *testing.T) {
	env := newFakeHubEnv(t, nil, nil)
	ctx := context.Background()

	tokResp, err := env.mgr.CreateBuildNode(ctx, "mem_admin", &v1.CreateBuildNodeTokenRequest{
		Name: "Disk Guard Mac",
		Os:   v1.NodeOs_NODE_OS_MACOS,
	})
	if err != nil {
		t.Fatal(err)
	}

	prober := &fakeProber{
		os:   nodes.OSMacOS,
		arch: "arm64",
		caps: []string{"os:macos-26.6", "arch:arm64", "xcode:27.2", "sim:iOS-27", "gui:yes"},
		disk: DiskStat{TotalBytes: 100 << 30, FreeBytes: 50 << 30}, // 50% used initially
		now:  env.clock.Now,
	}

	nodeHome := filepath.Join(t.TempDir(), "GuildHallNode")
	enrolled, err := Enroll(ctx, EnrollOptions{
		HomeDir: nodeHome,
		HubURL:  env.mgr.BaseURL(),
		HubPin:  env.mgr.HubPin(),
		Token:   tokResp.GetOneTimeToken(),
		Name:    "Disk Guard Mac",
		Prober:  prober,
		Now:     env.clock.Now,
	})
	if err != nil {
		t.Fatalf("Enroll: %v", err)
	}

	declinedCh := make(chan string, 4)
	agent, err := NewAgent(AgentConfig{
		HomeDir:           nodeHome,
		HeartbeatOverride: 10 * time.Second, // Slow heartbeat so we test offer-time disk guard first!
		Prober:            prober,
		Now:               env.clock.Now,
		OnOfferAction: func(_ string, accepted bool, reason string) {
			if !accepted {
				declinedCh <- reason
			}
		},
	})
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}

	agentCtx, agentCancel := context.WithCancel(ctx)
	agentDone := make(chan error, 1)
	go func() { agentDone <- agent.Run(agentCtx) }()
	defer func() {
		agentCancel()
		<-agentDone
	}()

	waitUntil(t, 5*time.Second, "node online", func() bool {
		rec, err := env.mgr.GetNodeRecord(ctx, enrolled.NodeID)
		return err == nil && rec.State == nodes.StateOnline && len(rec.Meta.ReadyKinds) > 0
	})

	// Disk crosses >= 85% threshold (88% used = 12 GiB free / 100 GiB total) BEFORE next heartbeat!
	prober.setDisk(DiskStat{TotalBytes: 100 << 30, FreeBytes: 12 << 30})

	// Hub dispatches job -> node MUST immediately decline with `disk_low` AND report disk_low!
	_, dispErr := env.mgr.DispatchJob(ctx, enrolled.NodeID, nodes.DispatchRequest{
		JobID:   "job_disk_low_01",
		Kind:    buildq.KindCompile,
		Command: "/bin/echo should-not-run",
	})
	if !errors.Is(dispErr, nodes.ErrJobDeclined) || !strings.Contains(dispErr.Error(), "disk_low") {
		t.Fatalf("expected ErrJobDeclined(disk_low), got: %v", dispErr)
	}
	select {
	case r := <-declinedCh:
		if r != "disk_low" {
			t.Fatalf("OnOfferAction decline reason = %q, want disk_low", r)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OnOfferAction decline")
	}

	// Verify hub persisted disk_low in health_json AND local run/health.json reports disk_used_pct >= 85!
	waitUntil(t, 3*time.Second, "hub records disk_low", func() bool {
		rec, err := env.mgr.GetNodeRecord(ctx, enrolled.NodeID)
		return err == nil && rec.Meta.DiskLow
	})

	rawHealth, err := os.ReadFile(LayoutFor(nodeHome).HealthFile)
	if err != nil {
		t.Fatalf("read health.json: %v", err)
	}
	var snap HealthSnapshot
	if err := json.Unmarshal(rawHealth, &snap); err != nil {
		t.Fatalf("parse health.json: %v", err)
	}
	if !snap.DiskLow || snap.DiskUsedPct < 85.0 {
		t.Fatalf("unexpected local health snapshot: %+v", snap)
	}
}

// --- 3. 30 GiB Default Cache Cap & LRU Pruning Test ---

func TestCacheManagerDefault30GiBAndLRUPrune(t *testing.T) {
	home := filepath.Join(t.TempDir(), "GuildHallNode")
	layout := LayoutFor(home)
	if err := EnsureLayout(layout); err != nil {
		t.Fatal(err)
	}
	del, err := NewNodeDeleter(home, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Verify 30 GiB default cache cap (WP-116 step 2).
	defaultCM := NewCacheManager(layout, 0, del)
	if defaultCM.CapBytes() != int64(30)<<30 {
		t.Fatalf("default cache cap = %d, want %d (30 GiB)", defaultCM.CapBytes(), int64(30)<<30)
	}

	// Scaled threshold test (10 KiB cap) verifying strict LRU eviction & active mirror protection.
	const testCap = 10 * 1024
	cm := NewCacheManager(layout, testCap, del)

	baseTime := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	mkDirWithFile := func(relDir, file string, size int, modTime time.Time) string {
		fullDir := filepath.Join(layout.CacheDir, relDir)
		if err := os.MkdirAll(fullDir, 0o750); err != nil {
			t.Fatal(err)
		}
		fp := filepath.Join(fullDir, file)
		if err := os.WriteFile(fp, bytes.Repeat([]byte("x"), size), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(fp, modTime, modTime); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(fullDir, modTime, modTime); err != nil {
			t.Fatal(err)
		}
		return fullDir
	}

	// 5 entries * 4 KiB = 20 KiB > 10 KiB cap.
	// Active repo mirror is oldest (T-5h) and MUST be protected!
	activeMirror := mkDirWithFile("repos/repo_active.git", "pack.bin", 4096, baseTime.Add(-5*time.Hour))
	oldDerived := mkDirWithFile("derived/projA/old-branch", "build.dat", 4096, baseTime.Add(-4*time.Hour))
	oldRepo := mkDirWithFile("repos/repo_stale.git", "pack.bin", 4096, baseTime.Add(-3*time.Hour))
	midGo := mkDirWithFile("go-build/entry-mid", "obj.a", 4096, baseTime.Add(-2*time.Hour))
	newestDerived := mkDirWithFile("derived/projA/main", "build.dat", 4096, baseTime.Add(-1*time.Hour))

	res, err := cm.PruneToCap(context.Background(), "repo_active")
	if err != nil {
		t.Fatalf("PruneToCap: %v", err)
	}
	if res.BeforeBytes != 20*1024 {
		t.Fatalf("BeforeBytes = %d, want %d", res.BeforeBytes, 20*1024)
	}
	if res.AfterBytes > testCap {
		t.Fatalf("AfterBytes = %d exceeds cap %d (result=%+v)", res.AfterBytes, testCap, res)
	}
	if res.PrunedCount != 3 {
		t.Fatalf("PrunedCount = %d, want 3 (evict oldDerived, oldRepo, midGo)", res.PrunedCount)
	}

	// Active repo mirror and newest derived data MUST survive!
	if _, err := os.Stat(activeMirror); err != nil {
		t.Fatalf("active repo mirror was wrongly evicted: %v", err)
	}
	if _, err := os.Stat(newestDerived); err != nil {
		t.Fatalf("newest cache entry was wrongly evicted: %v", err)
	}
	// Three oldest evictable entries MUST be gone!
	for _, evicted := range []string{oldDerived, oldRepo, midGo} {
		if _, err := os.Stat(evicted); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected LRU entry %s to be evicted, stat err=%v", evicted, err)
		}
	}
}

// --- 4. Untrusted Signing Refusal & Unsolicited SigningMaterial Guard Test (R9) ---

func TestNodeSigningGuardRefusesUntrustedAndUploadJobs(t *testing.T) {
	// Unit check SigningAllowed() matrix.
	fakeBin := filepath.Join(t.TempDir(), "guild-signer")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	nonExecBin := filepath.Join(t.TempDir(), "not-exec")
	if err := os.WriteFile(nonExecBin, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if (&Config{TrustedSigning: false, SignerBinary: fakeBin}).SigningAllowed() {
		t.Fatal("SigningAllowed must be false when TrustedSigning=false")
	}
	if (&Config{TrustedSigning: true, SignerBinary: ""}).SigningAllowed() {
		t.Fatal("SigningAllowed must be false when SignerBinary is empty")
	}
	if (&Config{TrustedSigning: true, SignerBinary: nonExecBin}).SigningAllowed() {
		t.Fatal("SigningAllowed must be false when SignerBinary is not executable")
	}
	if !(&Config{TrustedSigning: true, SignerBinary: fakeBin}).SigningAllowed() {
		t.Fatal("SigningAllowed must be true when TrustedSigning=true and SignerBinary is executable")
	}

	// End-to-end adversarial mock hub sending signing offers, upload offers, and unsolicited SigningMaterial
	// to a real node Agent with trusted_signing=false!
	caCert, caKey, srvCert, hubPin := generateTestCAAndServer(t)
	clientCertPEM, clientKeyPEM := issueTestClientCert(t, caCert, caKey, "nod_untrusted_01")

	declines := make(map[string]string)
	var declMu sync.Mutex
	allChecked := make(chan struct{})

	mux := http.NewServeMux()
	mux.HandleFunc(nodes.PathWS, func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{nodes.ChannelSubprotocol}})
		if err != nil {
			return
		}
		defer func() { _ = ws.Close(websocket.StatusNormalClosure, "done") }()

		// Read NodeHello.
		_, rawHello, err := ws.Read(r.Context())
		if err != nil {
			return
		}
		var helloFr v1.NodeClientFrame
		if err := proto.Unmarshal(rawHello, &helloFr); err != nil || helloFr.GetHello() == nil {
			return
		}

		// Send NodeWelcome.
		writeSrv := func(sf *v1.NodeServerFrame) {
			b, _ := proto.Marshal(sf)
			_ = ws.Write(r.Context(), websocket.MessageBinary, b)
		}
		writeSrv(&v1.NodeServerFrame{
			Frame: &v1.NodeServerFrame_Welcome{
				Welcome: &v1.NodeWelcome{
					ServerTime: time.Now().UTC().UnixMilli(),
					HubBootId:  "mock_hub",
					HeartbeatS: 30,
					LogBatchMs: 100,
				},
			},
		})

		// Send 3 forbidden offers + 1 unsolicited SigningMaterial frame.
		offers := []*v1.JobOffer{
			{
				Spec: &v1.JobSpec{
					JobId:        "job_signed_pkg",
					Kind:         v1.JobKind_JOB_KIND_PACKAGE,
					NeedsSigning: true,
					Command:      "/bin/echo sign",
				},
				SigningSessionId: "ss_01",
			},
			{
				Spec: &v1.JobSpec{
					JobId:   "job_release",
					Kind:    v1.JobKind_JOB_KIND_RELEASE,
					Command: "/bin/echo release",
				},
			},
			{
				Spec: &v1.JobSpec{
					JobId:   "job_upload",
					Kind:    v1.JobKind_JOB_KIND_UPLOAD,
					Command: "/bin/echo upload",
				},
			},
		}
		for _, off := range offers {
			writeSrv(&v1.NodeServerFrame{Frame: &v1.NodeServerFrame_Offer{Offer: off}})
		}
		writeSrv(&v1.NodeServerFrame{
			Frame: &v1.NodeServerFrame_Signing{
				Signing: &v1.SigningMaterial{
					JobId:            "job_signed_pkg",
					SigningSessionId: "ss_01",
					AgeCiphertext:    []byte("AGE-SECRET-CIPHERTEXT-NEVER-WRITE-TO-DISK"),
				},
			},
		})

		for {
			_, raw, err := ws.Read(r.Context())
			if err != nil {
				return
			}
			var cf v1.NodeClientFrame
			if proto.Unmarshal(raw, &cf) != nil {
				continue
			}
			if dec := cf.GetDecline(); dec != nil {
				declMu.Lock()
				declines[dec.GetJobId()] = dec.GetReason()
				done := len(declines) >= 3
				declMu.Unlock()
				if done {
					select {
					case <-allChecked:
					default:
						close(allChecked)
					}
					return
				}
			}
		}
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	caPool := x509.NewCertPool()
	caPool.AddCert(caCert)
	tlsLn := tls.NewListener(ln, &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{srvCert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    caPool,
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(tlsLn) }()
	t.Cleanup(func() { _ = srv.Close() })

	nodeHome := filepath.Join(t.TempDir(), "GuildHallNode")
	layout := LayoutFor(nodeHome)
	if err := SaveCredentials(layout, &nodes.EnrolledCredentials{
		NodeID:    "nod_untrusted_01",
		CertPEM:   clientCertPEM,
		KeyPEM:    clientKeyPEM,
		CACertPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caCert.Raw}),
		HubPin:    hubPin,
	}); err != nil {
		t.Fatal(err)
	}
	if err := SaveConfig(layout, &Config{
		NodeID:         "nod_untrusted_01",
		Name:           "Untrusted Mac",
		HubURL:         "https://" + ln.Addr().String(),
		HubPin:         hubPin,
		OS:             nodes.OSMacOS,
		Arch:           "arm64",
		TrustedSigning: false, // Explicitly untrusted!
	}); err != nil {
		t.Fatal(err)
	}

	prober := &fakeProber{
		caps: []string{"os:macos-26.6", "arch:arm64", "xcode:27.2"},
		disk: DiskStat{TotalBytes: 200 << 30, FreeBytes: 100 << 30},
	}
	agent, err := NewAgent(AgentConfig{
		HomeDir: nodeHome,
		Prober:  prober,
	})
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}

	agentCtx, agentCancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- agent.Run(agentCtx) }()

	select {
	case <-allChecked:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for signing/upload offers to be declined")
	}
	agentCancel()
	<-done

	declMu.Lock()
	defer declMu.Unlock()
	for _, id := range []string{"job_signed_pkg", "job_release", "job_upload"} {
		if got := declines[id]; got != "signing_not_allowed_here" {
			t.Fatalf("decline[%s] = %q, want signing_not_allowed_here", id, got)
		}
	}
	// Verify zero job directories were created for any refused signing/upload offer.
	if entries, err := os.ReadDir(layout.JobsDir); err != nil || len(entries) != 0 {
		t.Fatalf("expected jobs/ untouched after refused signing jobs, got %v (err=%v)", entries, err)
	}
}

// --- 5. Certificate Auto-Renewal & Revocation Test ---

func TestNodeCertAutoRenewalAndRevocation(t *testing.T) {
	// Issue a short-lived client cert (15 days < 30-day renewal threshold) so Agent auto-renews on start!
	env := newFakeHubEnv(t, func(c *nodes.Config) {
		c.ClientCertTTL = 15 * 24 * time.Hour
	}, nil)
	ctx := context.Background()

	tokResp, err := env.mgr.CreateBuildNode(ctx, "mem_admin", &v1.CreateBuildNodeTokenRequest{
		Name: "Renew Mac",
		Os:   v1.NodeOs_NODE_OS_MACOS,
	})
	if err != nil {
		t.Fatal(err)
	}
	prober := &fakeProber{
		caps: []string{"os:macos-26.6", "arch:arm64", "go:1.26"},
		disk: DiskStat{TotalBytes: 200 << 30, FreeBytes: 150 << 30},
		now:  env.clock.Now,
	}
	nodeHome := filepath.Join(t.TempDir(), "GuildHallNode")
	enrolled, err := Enroll(ctx, EnrollOptions{
		HomeDir: nodeHome,
		HubURL:  env.mgr.BaseURL(),
		HubPin:  env.mgr.HubPin(),
		Token:   tokResp.GetOneTimeToken(),
		Name:    "Renew Mac",
		Prober:  prober,
		Now:     env.clock.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	oldSHA := enrolled.CertSHA256

	// Advance clock by 2 hours so renewed cert has a strictly newer NotAfter and new SHA-256.
	env.clock.Advance(2 * time.Hour)

	var renewedCount atomic.Int32
	renewedSHA := make(chan string, 1)

	agent, err := NewAgent(AgentConfig{
		HomeDir:           nodeHome,
		CertRenewBefore:   30 * 24 * time.Hour,
		CertRenewCheckInt: 200 * time.Millisecond,
		Prober:            prober,
		Now:               env.clock.Now,
		OnCertRenewed: func(newSHA string, _ int64) {
			if renewedCount.Add(1) == 1 {
				renewedSHA <- newSHA
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	agentCtx, agentCancel := context.WithCancel(ctx)
	agentDone := make(chan error, 1)
	go func() { agentDone <- agent.Run(agentCtx) }()
	defer agentCancel()

	var newSHA string
	select {
	case newSHA = <-renewedSHA:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for automatic certificate renewal")
	}
	if newSHA == "" || newSHA == oldSHA {
		t.Fatalf("expected renewed cert SHA different from %s, got %s", oldSHA, newSHA)
	}

	// Verify node connects online with the renewed certificate and hub stores the new fingerprint.
	waitUntil(t, 5*time.Second, "online with renewed cert", func() bool {
		rec, err := env.mgr.GetNodeRecord(ctx, enrolled.NodeID)
		return err == nil && rec.State == nodes.StateOnline && rec.CertSHA256 == newSHA
	})

	// Now revoke the node on the hub -> Agent MUST receive NodeRevoked and exit cleanly with ErrNodeRevoked!
	if _, err := env.mgr.RevokeBuildNode(ctx, "mem_admin", &v1.RevokeBuildNodeRequest{
		Id:     enrolled.NodeID,
		Reason: "decommissioned",
	}); err != nil {
		t.Fatalf("RevokeBuildNode: %v", err)
	}

	select {
	case runErr := <-agentDone:
		if !errors.Is(runErr, ErrNodeRevoked) {
			t.Fatalf("expected ErrNodeRevoked after hub revocation, got %v", runErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Agent to exit after revocation")
	}
}

// --- 6. Capability Probe Parsers & macOS Prober Test ---

func TestCapabilityParsersAndReadyKinds(t *testing.T) {
	if got := ParseXcodeVersion("Xcode 27.2\nBuild version 27C100\n"); got != "27.2" {
		t.Fatalf("ParseXcodeVersion = %q, want 27.2", got)
	}
	simJSON := []byte(`{
		"runtimes": [
			{"name":"iOS 27.2","identifier":"com.apple.CoreSimulator.SimRuntime.iOS-27-2","version":"27.2","platform":"iOS","isAvailable":true},
			{"name":"tvOS 27.0","identifier":"com.apple.CoreSimulator.SimRuntime.tvOS-27-0","version":"27.0","platform":"tvOS","isAvailable":true},
			{"name":"iOS 25.0","identifier":"com.apple.CoreSimulator.SimRuntime.iOS-25-0","version":"25.0","platform":"iOS","isAvailable":false}
		]
	}`)
	simCaps := ParseSimctlRuntimes(simJSON)
	if strings.Join(simCaps, ",") != "sim:iOS-27,sim:tvOS-27" {
		t.Fatalf("ParseSimctlRuntimes = %v, want [sim:iOS-27 sim:tvOS-27]", simCaps)
	}
	sdkOut := "Installed packages:\n  platforms;android-36 | 2 | Android SDK Platform 36\n  platforms;android-35 | 1 | Android SDK Platform 35\n"
	if got := ParseSDKManagerPackages(sdkOut); strings.Join(got, ",") != "android-sdk:35,android-sdk:36" {
		t.Fatalf("ParseSDKManagerPackages = %v", got)
	}
	if got := ParseAVDConfigAPI("avd.ini.encoding=UTF-8\nimage.sysdir.1=system-images/android-36/google_apis/arm64-v8a/\n"); got != "36" {
		t.Fatalf("ParseAVDConfigAPI = %q, want 36", got)
	}
	javaOut := "Matching Java Virtual Machines (2):\n    21.0.5 (arm64) \"Eclipse Temurin\"\n    17.0.12 (arm64) \"Eclipse Temurin\"\n"
	if got := ParseJavaHomeV(javaOut); strings.Join(got, ",") != "jdk:17,jdk:21" {
		t.Fatalf("ParseJavaHomeV = %v", got)
	}
	if got := ParseGoVersion("go version go1.26.0 darwin/arm64"); got != "1.26" {
		t.Fatalf("ParseGoVersion = %q", got)
	}
	if got := ParseSwiftVersion("Apple Swift version 6.2.1 (swiftlang-6.2)\nTarget: arm64-apple-macosx26.0"); got != "6.2" {
		t.Fatalf("ParseSwiftVersion = %q", got)
	}
	if got := ParseNodeVersion("v24.3.0\n"); got != "24" {
		t.Fatalf("ParseNodeVersion = %q", got)
	}
	if got := ParseDotnetSDKs("10.0.100 [/usr/local/share/dotnet/sdk]\n"); strings.Join(got, ",") != "dotnet:10" {
		t.Fatalf("ParseDotnetSDKs = %v", got)
	}
	if sec, ok := ParseHIDIdleSeconds(`  |   "HIDIdleTime" = 420000000000`); !ok || sec != 420 {
		t.Fatalf("ParseHIDIdleSeconds = (%v, %v), want (420, true)", sec, ok)
	}

	// Verify DeriveReadyKinds never advertises upload/maintenance/devinfo_verify, and only advertises
	// release/signing_maintenance when trustedSigning && signerConfigured.
	untrustedKinds := DeriveReadyKinds([]string{"os:macos-26.6", "xcode:27.2", "sim:iOS-27"}, false, false)
	hasUITest := false
	for _, k := range untrustedKinds {
		if k == v1.JobKind_JOB_KIND_UI_TEST {
			hasUITest = true
		}
		if k == v1.JobKind_JOB_KIND_UPLOAD || k == v1.JobKind_JOB_KIND_RELEASE || k == v1.JobKind_JOB_KIND_SIGNING_MAINTENANCE {
			t.Fatalf("untrusted node must not advertise %v", k)
		}
	}
	if !hasUITest {
		t.Fatalf("node with sim:iOS-27 must advertise JOB_KIND_UI_TEST, got %v", untrustedKinds)
	}
}

// --- 7. ops/node/install-mac.sh & com.guildhall.buildnode.plist.tmpl Validation Test ---

func TestOpsNodeScriptAndPlistValidation(t *testing.T) {
	repoRoot := filepath.Join("..", "..", "..")
	scriptPath := filepath.Join(repoRoot, "ops", "node", "install-mac.sh")
	plistTmplPath := filepath.Join(repoRoot, "ops", "node", "com.guildhall.buildnode.plist.tmpl")

	// 1. Validate install-mac.sh syntax with `bash -n`.
	if out, err := exec.Command("bash", "-n", scriptPath).CombinedOutput(); err != nil {
		t.Fatalf("bash -n %s failed: %v\n%s", scriptPath, err, string(out))
	}
	if out, err := exec.Command("bash", scriptPath, "--help").CombinedOutput(); err != nil {
		t.Fatalf("install-mac.sh --help failed: %v\n%s", err, string(out))
	} else if !strings.Contains(string(out), "--hub") || !strings.Contains(string(out), "--pin") {
		t.Fatalf("install-mac.sh --help missing expected flags: %s", string(out))
	}

	// 2. Validate com.guildhall.buildnode.plist.tmpl directly with `plutil -lint` on macOS,
	//    and validate rendered output through RenderLaunchAgentPlist.
	rawTmpl, err := os.ReadFile(plistTmplPath)
	if err != nil {
		t.Fatalf("read plist template: %v", err)
	}
	if !strings.Contains(string(rawTmpl), "{{NODE_HOME}}") || !strings.Contains(string(rawTmpl), "<string>--node</string>") {
		t.Fatalf("plist template missing expected ProgramArguments placeholders")
	}

	if runtime.GOOS == "darwin" {
		if out, err := exec.Command("plutil", "-lint", plistTmplPath).CombinedOutput(); err != nil {
			t.Fatalf("plutil -lint %s failed: %v\n%s", plistTmplPath, err, string(out))
		}
		rendered, err := RenderLaunchAgentPlist(LaunchAgentConfig{
			Label:        LaunchAgentLabel,
			Binary:       "/Users/lin/GuildHallNode/bin/guild-buildd",
			NodeHome:     "/Users/lin/GuildHallNode",
			TemplatePath: plistTmplPath,
		})
		if err != nil {
			t.Fatalf("RenderLaunchAgentPlist: %v", err)
		}
		if !strings.Contains(string(rendered), "<string>com.guildhall.buildnode</string>") {
			t.Fatalf("rendered plist missing label com.guildhall.buildnode")
		}
		if strings.Contains(string(rendered), "{{") {
			t.Fatalf("rendered plist still contains unsubstituted placeholder:\n%s", string(rendered))
		}
	}
}

// --- TLS Helpers for Adversarial Mock Hub ---

func generateTestCAAndServer(t *testing.T) (*x509.Certificate, *ecdsa.PrivateKey, tls.Certificate, string) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Mock Node CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}

	srvKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	srvTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "mock-hub"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	srvDER, err := x509.CreateCertificate(rand.Reader, srvTmpl, caCert, &srvKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	srvCert := tls.Certificate{
		Certificate: [][]byte{srvDER, caDER},
		PrivateKey:  srvKey,
	}
	spki := sha256.Sum256(caCert.RawSubjectPublicKeyInfo)
	return caCert, caKey, srvCert, "sha256:" + hex.EncodeToString(spki[:])
}

func issueTestClientCert(t *testing.T, caCert *x509.Certificate, caKey *ecdsa.PrivateKey, nodeID string) (certPEM, keyPEM []byte) {
	t.Helper()
	ck, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(3),
		Subject:      pkix.Name{CommonName: nodeID, OrganizationalUnit: []string{"guild-node"}},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &ck.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(ck)
	if err != nil {
		t.Fatal(err)
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})
	return certPEM, keyPEM
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// --- 8. Range-Resumed Bundle Download & Cancel/Drain Lifecycle Tests ---

func TestDownloadBundleResumableRangeRetry(t *testing.T) {
	payload := bytes.Repeat([]byte("GUILD-BUNDLE-CHUNK-"), 4096)
	sum := sha256.Sum256(payload)
	wantSHA := hex.EncodeToString(sum[:])

	var calls atomic.Int32
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			w.Header().Set("X-Guild-SHA256", wantSHA)
			if n == 1 {
				// First attempt truncates half-way through to force HTTP Range resume.
				w.Header().Set("Content-Length", "999999")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(payload[:4096])
				if fl, ok := w.(http.Flusher); ok {
					fl.Flush()
				}
				if hj, ok := w.(http.Hijacker); ok {
					if conn, _, err := hj.Hijack(); err == nil {
						_ = conn.Close()
					}
				}
				return
			}
			// Second attempt MUST carry Range: bytes=4096- and complete cleanly with 206.
			if r.Header.Get("Range") != "bytes=4096-" {
				http.Error(w, "expected Range: bytes=4096-, got "+r.Header.Get("Range"), http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(payload[4096:])
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	dest := filepath.Join(t.TempDir(), "resumed.bundle")
	gotSHA, gotSize, err := DownloadBundleResumable(
		context.Background(),
		&http.Client{Timeout: 5 * time.Second},
		"http://"+ln.Addr().String(),
		"job_range_01",
		dest,
		wantSHA,
		10<<20,
	)
	if err != nil {
		t.Fatalf("DownloadBundleResumable: %v", err)
	}
	if gotSHA != wantSHA || gotSize != int64(len(payload)) {
		t.Fatalf("resumed bundle = (%s, %d), want (%s, %d)", gotSHA, gotSize, wantSHA, len(payload))
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 HTTP attempts (initial + Range resume), got %d", calls.Load())
	}
}

func TestNodeCancelJobAndCleanWorkspace(t *testing.T) {
	env := newFakeHubEnv(t, nil, nil)
	ctx := context.Background()

	tokResp, err := env.mgr.CreateBuildNode(ctx, "mem_admin", &v1.CreateBuildNodeTokenRequest{
		Name: "Cancel Mac",
		Os:   v1.NodeOs_NODE_OS_MACOS,
	})
	if err != nil {
		t.Fatal(err)
	}
	prober := &fakeProber{
		caps: []string{"os:macos-26.6", "arch:arm64", "go:1.26"},
		disk: DiskStat{TotalBytes: 200 << 30, FreeBytes: 150 << 30},
		now:  env.clock.Now,
	}
	nodeHome := filepath.Join(t.TempDir(), "GuildHallNode")
	enrolled, err := Enroll(ctx, EnrollOptions{
		HomeDir: nodeHome,
		HubURL:  env.mgr.BaseURL(),
		HubPin:  env.mgr.HubPin(),
		Token:   tokResp.GetOneTimeToken(),
		Name:    "Cancel Mac",
		Prober:  prober,
		Now:     env.clock.Now,
	})
	if err != nil {
		t.Fatal(err)
	}

	agent, err := NewAgent(AgentConfig{
		HomeDir: nodeHome,
		Prober:  prober,
		Now:     env.clock.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	agentCtx, agentCancel := context.WithCancel(ctx)
	agentDone := make(chan error, 1)
	go func() { agentDone <- agent.Run(agentCtx) }()
	defer func() {
		agentCancel()
		<-agentDone
	}()

	waitUntil(t, 5*time.Second, "node online", func() bool {
		rec, err := env.mgr.GetNodeRecord(ctx, enrolled.NodeID)
		return err == nil && rec.State == nodes.StateOnline && len(rec.Meta.ReadyKinds) > 0
	})

	dj, err := env.mgr.DispatchJob(ctx, enrolled.NodeID, nodes.DispatchRequest{
		JobID:   "job_cancel_01",
		Kind:    buildq.KindCompile,
		Command: `/bin/sh -c "echo started; sleep 30"`,
	})
	if err != nil {
		t.Fatalf("DispatchJob: %v", err)
	}

	// Give the job a moment to start, then cancel it from the hub!
	time.Sleep(150 * time.Millisecond)
	if err := env.mgr.CancelJob(ctx, "job_cancel_01", "user cancelled"); err != nil {
		t.Fatalf("CancelJob: %v", err)
	}

	select {
	case comp := <-dj.Done:
		if comp.Outcome != v1.NodeJobOutcome_NODE_JOB_OUTCOME_CANCELLED {
			t.Fatalf("expected CANCELLED outcome, got %+v", comp)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for cancelled job completion")
	}

	// Ephemeral job workspace MUST still be completely cleaned up after cancel!
	if entries, err := os.ReadDir(LayoutFor(nodeHome).JobsDir); err != nil || len(entries) != 0 {
		t.Fatalf("expected jobs/ empty after cancel, got %v (err=%v)", entries, err)
	}
}
