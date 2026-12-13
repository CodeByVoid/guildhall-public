package main

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/config"
	"github.com/CodeByVoid/guildhall/backend/internal/disk"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/mempressure"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/turns"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestP0_2_BuilddSocketSerialJobsInteractiveNotBlockedAndRestartCleanup verifies P0 #2 end-to-end:
//  1. Production guildd creates $GH/run/buildd.sock with mode 0600.
//  2. Real compiled `guild-buildd` binary connects over $GH/run/buildd.sock and claims two light jobs.
//  3. On 8 GB lean profile, strictly 1 hub build slot executes at a time (zero overlap proved via
//     atomic marker file + timestamps).
//  4. Interactive ThreadService.SendMessage runs and completes immediately WHILE the hub build slot
//     is occupied (AGENTS.md §3: interactive work never waits for the build queue).
//  5. Both job results and logs return cleanly via BuildService.GetJob and BuildService.GetJobLog.
//  6. Shutdown removes $GH/run/buildd.sock cleanly, and restarting after a stale socket cleans and
//     recreates a fresh mode-0600 socket.
func TestP0_2_BuilddSocketSerialJobsInteractiveNotBlockedAndRestartCleanup(t *testing.T) {
	// Use a short /tmp hub dir so real guild-buildd can dial $GH/run/buildd.sock within macOS sun_path limit.
	hubRoot, err := os.MkdirTemp("/tmp", "gh-p02-*")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(hubRoot) })

	// Compile real guild-buildd binary from this checkout.
	builddBin := filepath.Join(hubRoot, "guild-buildd")
	buildCmd := exec.Command("go", "build", "-o", builddBin, "../guild-buildd")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build guild-buildd: %v\n%s", err, string(out))
	}

	cfgPath := writeWiringConfig(t, hubRoot, "lean")
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	masterKey := newRandomMasterKey(t)
	sharedSessionKey := make([]byte, 32)
	copy(sharedSessionKey, masterKey)

	adp := &controlledTestAdapter{kind: adapters.KindHermes}
	adpMap := turns.AdapterMap{
		adapters.KindHermes:     adp,
		adapters.KindClaudeCode: adp,
		"claude_code":           adp,
	}
	fakeFeishu := &switchableFeishuClient{
		tok: identity.FeishuUserToken{
			AccessToken:      "u-p02-tok",
			RefreshToken:     "u-p02-ref",
			ExpiresAt:        time.Now().Add(2 * time.Hour),
			RefreshExpiresAt: time.Now().Add(24 * time.Hour),
		},
	}

	bootDaemon := func() (*daemon, string, context.CancelFunc, <-chan error) {
		t.Helper()
		d := newDaemon(cfg, slog.New(slog.DiscardHandler))
		d.configPath = cfgPath
		d.probe = fakeProbe{memBytes: 8 << 30, volBytes: 512 * 1000 * 1000 * 1000}
		d.keychain = secrets.NewMemoryKeychainProvider(masterKey)
		d.feishuClient = fakeFeishu
		d.sessionKey = sharedSessionKey
		d.turnAdapters = adpMap
		d.memSampler = &fakeMemSampler{sample: mempressure.Sample{Pressure: mempressure.PressureNormal, TotalBytes: 8 << 30}}
		d.diskSampler = &fakeDiskSampler{sample: disk.Sample{TotalBytes: 512e9, FreeBytes: 420e9, UsedBytes: 92e9}}

		addrCh := make(chan string, 1)
		d.onListen = func(a net.Addr) { addrCh <- a.String() }
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- d.Run(ctx) }()

		select {
		case addr := <-addrCh:
			return d, addr, cancel, done
		case derr := <-done:
			cancel()
			t.Fatalf("daemon exited before listening: %v", derr)
		case <-time.After(10 * time.Second):
			cancel()
			t.Fatal("daemon listen timeout")
		}
		return nil, "", nil, nil
	}

	d1, addr1, cancel1, done1 := bootDaemon()
	ctx := context.Background()

	// 1. Verify $GH/run/buildd.sock exists as a Unix socket with exact mode 0600.
	sockPath := filepath.Join(hubRoot, "run", "buildd.sock")
	info, err := os.Lstat(sockPath)
	if err != nil {
		t.Fatalf("stat %s: %v", sockPath, err)
	}
	if info.Mode()&os.ModeSocket == 0 {
		t.Fatalf("%s is not a Unix socket (mode=%v)", sockPath, info.Mode())
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("%s permissions = %04o, want 0600", sockPath, info.Mode().Perm())
	}

	// Prepare a real bare git mirror so BuildService.SubmitJob runs real detached git worktrees in guild-buildd.
	srcRepo := filepath.Join(hubRoot, "seed-src")
	bareRepo := filepath.Join(hubRoot, "repos", "repo_p02.git")
	if err := os.MkdirAll(srcRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(bareRepo), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcRepo, "README.md"), []byte("p02\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"git", "-C", srcRepo, "init", "-b", "main"},
		{"git", "-C", srcRepo, "config", "user.email", "test@guildhall.local"},
		{"git", "-C", srcRepo, "config", "user.name", "Guild Hall Test"},
		{"git", "-C", srcRepo, "add", "README.md"},
		{"git", "-C", srcRepo, "commit", "-m", "init"},
		{"git", "clone", "--bare", srcRepo, bareRepo},
	} {
		cmd := exec.Command(args[0], args[1:]...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, string(out))
		}
	}

	// Seed org, admin/member, project, repository, and shared thread for interactive check.
	nowMs := time.Now().UTC().UnixMilli()
	if err := d1.store.Tx(ctx, func(w *store.Writer) error {
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO organization (id, name, kind, created_at) VALUES ('org_p02', 'P02 Org', 'company', ?)`, []any{nowMs}},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_p02', 'ou_p02', 'P02 Admin', 'en', 'active')`, nil},
			{`INSERT INTO hub_owner (id, member_id, since) VALUES (1, 'mem_p02', ?)`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at) VALUES ('mem_p02', 'super_admin', 'all', 'test', ?)`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at) VALUES ('mem_p02', 'member', 'all', 'test', ?)`, []any{nowMs}},
			{`INSERT INTO project (id, org_id, name, stage, default_backend, created_at) VALUES ('prj_p02', 'org_p02', 'P02 Project', 'active', 'hermes', ?)`, []any{nowMs}},
			{`INSERT INTO project_member (project_id, member_id) VALUES ('prj_p02', 'mem_p02')`, nil},
			{`INSERT INTO repository (id, project_id, remote_url, default_branch, bare_path) VALUES ('repo_p02', 'prj_p02', 'https://example.invalid/p02.git', 'main', ?)`, []any{bareRepo}},
			{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, created_at, updated_at) VALUES ('thr_p02', 'prj_p02', 'shared', 'mem_p02', 'Interactive During Build', 'idle', ?, ?)`, []any{nowMs, nowMs}},
		} {
			if _, err := w.ExecContext(ctx, q.sql, q.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed db: %v", err)
	}

	// Sign in via real OAuth.
	tr := &http.Transport{DisableKeepAlives: true}
	defer tr.CloseIdleConnections()
	hc := &http.Client{
		Transport: tr,
		Timeout:   5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	fakeFeishu.SetUser(identity.FeishuUserInfo{OpenID: "ou_p02", Name: "P02 Admin"})
	authCli := guildhallv1connect.NewAuthServiceClient(newConnectClient(tr, "http://"+addr1, ""))
	startRes, err := authCli.StartFeishuLogin(ctx, &v1.StartFeishuLoginRequest{
		Platform:     v1.ClientKind_CLIENT_KIND_MACOS,
		RedirectKind: v1.RedirectKind_REDIRECT_KIND_LOOPBACK,
		LoopbackPort: 22002,
	})
	if err != nil {
		t.Fatalf("StartFeishuLogin: %v", err)
	}
	cbResp, err := hc.Get("http://" + addr1 + "/auth/feishu/callback?state=" + url.QueryEscape(startRes.GetState()) + "&code=c1")
	if err != nil {
		t.Fatalf("callback: %v", err)
	}
	_ = cbResp.Body.Close()
	loc, _ := url.Parse(cbResp.Header.Get("Location"))
	loginRes, err := authCli.CompleteLogin(ctx, &v1.CompleteLoginRequest{
		OneTimeCode: loc.Query().Get("code"),
		DeviceInfo:  &v1.DeviceInfo{ClientKind: v1.ClientKind_CLIENT_KIND_MACOS},
	})
	if err != nil {
		t.Fatalf("CompleteLogin: %v", err)
	}
	tok := loginRes.GetAccessToken()

	// 2. Launch REAL compiled guild-buildd pointing at $GH/run/buildd.sock.
	builddCtx, builddCancel := context.WithCancel(ctx)
	var builddOut, builddErr syncBuffer
	runnerCmd := exec.CommandContext(builddCtx, builddBin,
		"--socket", sockPath,
		"--root", hubRoot,
		"--profile", "lean",
		"--log-batch-ms", "50",
		"--poll-timeout", "1s",
	)
	runnerCmd.Stdout = &builddOut
	runnerCmd.Stderr = &builddErr
	if err := runnerCmd.Start(); err != nil {
		t.Fatalf("start guild-buildd: %v", err)
	}
	runnerDone := make(chan error, 1)
	var runnerStopped bool
	go func() {
		runnerDone <- runnerCmd.Wait()
	}()
	defer func() {
		if runnerStopped {
			return
		}
		if runnerCmd.Process != nil {
			_ = runnerCmd.Process.Signal(syscall.SIGTERM)
		}
		builddCancel()
		select {
		case <-runnerDone:
		case <-time.After(5 * time.Second):
			_ = runnerCmd.Process.Kill()
			<-runnerDone
		}
	}()

	// Marker files for deterministic 1-slot serial proof.
	markerDir := filepath.Join(hubRoot, "markers")
	if err := os.MkdirAll(markerDir, 0o755); err != nil {
		t.Fatal(err)
	}
	lockFile := filepath.Join(markerDir, "active.lock")
	job1Started := filepath.Join(markerDir, "job1.started")
	releaseJob1 := filepath.Join(markerDir, "job1.release")
	overlapFile := filepath.Join(markerDir, "overlap.err")

	script1 := filepath.Join(markerDir, "job1.sh")
	script2 := filepath.Join(markerDir, "job2.sh")
	if err := os.WriteFile(script1, []byte(fmt.Sprintf(`#!/bin/sh
set -e
echo "1" > %q
touch %q
while [ ! -f %q ]; do sleep 0.05; done
rm -f %q
echo "BUILD-JOB-1-OK"
`, lockFile, job1Started, releaseJob1, lockFile)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(script2, []byte(fmt.Sprintf(`#!/bin/sh
set -e
if [ -f %q ]; then
  echo "OVERLAP DETECTED" > %q
  exit 99
fi
echo "BUILD-JOB-2-OK"
`, lockFile, overlapFile)), 0o755); err != nil {
		t.Fatal(err)
	}

	buildCli := guildhallv1connect.NewBuildServiceClient(newConnectClient(tr, "http://"+addr1, tok))
	sub1, err := buildCli.SubmitJob(ctx, &v1.SubmitJobRequest{
		IdempotencyKey: "p02-job-1",
		Kind:           v1.JobKind_JOB_KIND_COMPILE,
		ProjectId:      "prj_p02",
		RepositoryId:   "repo_p02",
		Ref:            "main",
		Cmd:            "/bin/sh " + script1,
	})
	if err != nil {
		t.Fatalf("SubmitJob 1: %v", err)
	}
	sub2, err := buildCli.SubmitJob(ctx, &v1.SubmitJobRequest{
		IdempotencyKey: "p02-job-2",
		Kind:           v1.JobKind_JOB_KIND_TEST,
		ProjectId:      "prj_p02",
		RepositoryId:   "repo_p02",
		Ref:            "main",
		Cmd:            "/bin/sh " + script2,
	})
	if err != nil {
		t.Fatalf("SubmitJob 2: %v", err)
	}

	// Wait for real guild-buildd to claim and start job 1.
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(job1Started); err == nil {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if _, err := os.Stat(job1Started); err != nil {
		t.Fatalf("guild-buildd never started job 1; stderr:\n%s", builddErr.String())
	}

	// Confirm job 2 is STILL Queued (1-slot serial on 8 GB lean!) while job 1 holds the hub slot.
	j2Mid, err := buildCli.GetJob(ctx, &v1.GetJobRequest{JobId: sub2.GetJob().GetId()})
	if err != nil {
		t.Fatalf("GetJob 2 mid-flight: %v", err)
	}
	if j2Mid.GetJob().GetState() != v1.JobState_JOB_STATE_QUEUED {
		t.Fatalf("expected job 2 to remain QUEUED while job 1 holds lean single slot; got %v", j2Mid.GetJob().GetState())
	}

	// 3. While job 1 occupies the build slot, interactive SendMessage MUST run immediately without waiting!
	threadCli := guildhallv1connect.NewThreadServiceClient(newConnectClient(tr, "http://"+addr1, tok))
	if _, err := threadCli.SendMessage(ctx, &v1.SendMessageRequest{
		Thread:      "thr_p02",
		ClientMsgId: "p02-interactive-1",
		Text:        "Interactive reply while build runs",
	}); err != nil {
		t.Fatalf("interactive SendMessage during build: %v", err)
	}
	intDeadline := time.Now().Add(4 * time.Second)
	var interactiveReply string
	for time.Now().Before(intDeadline) {
		_ = d1.store.Read(ctx, func(r *store.Reader) error {
			_ = r.QueryRowContext(ctx, `SELECT text FROM message WHERE thread_id = 'thr_p02' AND kind = 'agent' ORDER BY seq DESC LIMIT 1`).Scan(&interactiveReply)
			return nil
		})
		if strings.Contains(interactiveReply, "ACK: Interactive reply while build runs") {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !strings.Contains(interactiveReply, "ACK: Interactive reply while build runs") {
		t.Fatalf("interactive turn was blocked by build queue! reply=%q", interactiveReply)
	}

	// Release job 1 and verify BOTH jobs succeed sequentially with real logs returned.
	if err := os.WriteFile(releaseJob1, []byte("go"), 0o644); err != nil {
		t.Fatal(err)
	}

	var j1Final, j2Final *v1.BuildJob
	finishDeadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(finishDeadline) {
		r1, _ := buildCli.GetJob(ctx, &v1.GetJobRequest{JobId: sub1.GetJob().GetId()})
		r2, _ := buildCli.GetJob(ctx, &v1.GetJobRequest{JobId: sub2.GetJob().GetId()})
		if r1 != nil {
			j1Final = r1.GetJob()
		}
		if r2 != nil {
			j2Final = r2.GetJob()
		}
		if j1Final.GetState() == v1.JobState_JOB_STATE_SUCCEEDED && j2Final.GetState() == v1.JobState_JOB_STATE_SUCCEEDED {
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	if j1Final.GetState() != v1.JobState_JOB_STATE_SUCCEEDED || j2Final.GetState() != v1.JobState_JOB_STATE_SUCCEEDED {
		t.Fatalf("build jobs did not both succeed: j1=%v j2=%v\nbuildd stderr:\n%s",
			j1Final.GetState(), j2Final.GetState(), builddErr.String())
	}
	if _, err := os.Stat(overlapFile); err == nil {
		t.Fatal("overlap detected: two jobs ran concurrently on 8 GB lean single slot!")
	}
	if j2Final.GetStartedAt() < j1Final.GetEndedAt() {
		t.Fatalf("expected strict serial execution: job2.started_at (%d) < job1.ended_at (%d)",
			j2Final.GetStartedAt(), j1Final.GetEndedAt())
	}

	// Verify job logs round-tripped back to guildd via BuildService.GetJobLog.
	for id, want := range map[string]string{
		sub1.GetJob().GetId(): "BUILD-JOB-1-OK",
		sub2.GetJob().GetId(): "BUILD-JOB-2-OK",
	} {
		logRes, err := buildCli.GetJobLog(ctx, &v1.GetJobLogRequest{JobId: id, Offset: 0, Length: 4096})
		if err != nil || !strings.Contains(string(logRes.GetData()), want) {
			t.Fatalf("GetJobLog(%s) = %q err=%v, want substring %q", id, string(logRes.GetData()), err, want)
		}
	}

	// 4. Gracefully stop guild-buildd and guildd; verify $GH/run/buildd.sock is cleaned up.
	_ = runnerCmd.Process.Signal(syscall.SIGTERM)
	select {
	case rerr := <-runnerDone:
		runnerStopped = true
		if rerr != nil {
			t.Fatalf("guild-buildd did not exit cleanly: %v\nstderr:\n%s", rerr, builddErr.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("guild-buildd shutdown timeout")
	}

	cancel1()
	if err := <-done1; err != nil {
		t.Fatalf("guildd 1 shutdown: %v", err)
	}
	if _, err := os.Lstat(sockPath); !os.IsNotExist(err) {
		t.Fatalf("expected %s to be removed on clean shutdown, stat err=%v", sockPath, err)
	}

	// 5. Leave a stale Unix socket (simulating crash) and confirm guildd 2 cleans & recreates mode 0600.
	staleLn, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("create stale unix socket: %v", err)
	}
	// Close raw FD without unlinking? On Go net.UnixListener.SetUnlinkOnClose(false) preserves the stale socket!
	if uln, ok := staleLn.(*net.UnixListener); ok {
		uln.SetUnlinkOnClose(false)
	}
	_ = staleLn.Close()
	if _, err := os.Lstat(sockPath); err != nil {
		t.Fatalf("stale socket missing before restart: %v", err)
	}

	_, _, cancel2, done2 := bootDaemon()
	info2, err := os.Lstat(sockPath)
	if err != nil || info2.Mode()&os.ModeSocket == 0 || info2.Mode().Perm() != 0o600 {
		t.Fatalf("after restart stale socket cleanup: stat=%v mode=%v err=%v", info2, info2.Mode(), err)
	}
	cancel2()
	if err := <-done2; err != nil {
		t.Fatalf("guildd 2 shutdown: %v", err)
	}
}
