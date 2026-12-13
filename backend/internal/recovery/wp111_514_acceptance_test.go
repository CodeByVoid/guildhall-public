package recovery_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/alerts"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/hubstatus"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/locks"
	"github.com/CodeByVoid/guildhall/backend/internal/onduty"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/recovery"
	"github.com/CodeByVoid/guildhall/backend/internal/relay"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/signer"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

const (
	envCrashWorkerMode = "GUILDHALL_RECOVERY_TEST_WORKER"
	envCrashWorkerDir  = "GUILDHALL_RECOVERY_TEST_DIR"
	envCrashWorkerHTTP = "GUILDHALL_RECOVERY_TEST_HTTP"
	workerReadyPrefix  = "RECOVERY_TEST_READY:"
)

// TestHelperCrashWorker is re-executed as a real OS subprocess by the WP-111 kill -9 tests below.
// When GUILDHALL_RECOVERY_TEST_WORKER is unset (normal `go test`), it exits cleanly as a no-op.
func TestHelperCrashWorker(t *testing.T) {
	mode := os.Getenv(envCrashWorkerMode)
	if mode == "" {
		return
	}
	dir := os.Getenv(envCrashWorkerDir)
	httpURL := os.Getenv(envCrashWorkerHTTP)
	ctx := context.Background()

	switch mode {
	case "idle-executor":
		select {}

	case "full-crash":
		st := openStoreAt(t, dir)
		seedAcceptanceBase(t, st)
		alog, err := audit.Open(st, audit.Options{Dir: filepath.Join(dir, "audit")})
		if err != nil {
			t.Fatalf("audit.Open: %v", err)
		}
		if _, err := alog.Append(ctx, audit.Entry{
			Actor:  "system",
			Action: "hub.started",
			Target: "boot_prev_acc",
		}); err != nil {
			t.Fatalf("audit.Append: %v", err)
		}

		// Spawn a real orphan executor child process that survives SIGKILL of the hub worker.
		execCmd := exec.Command(os.Args[0], "-test.run=^TestHelperCrashWorker$")
		execCmd.Env = append(os.Environ(), envCrashWorkerMode+"=idle-executor")
		if err := execCmd.Start(); err != nil {
			t.Fatalf("spawn orphan executor: %v", err)
		}
		execPID := execCmd.Process.Pid

		// Acquire a previous-boot branch lock.
		lm, err := locks.New(st, "boot_prev_acc", locks.Options{})
		if err != nil {
			t.Fatalf("locks.New: %v", err)
		}
		if _, err := lm.Acquire(ctx, locks.BranchResource("repo_acc", "main"), locks.Holder{
			TurnID: "trn_acc_1",
			PID:    execPID,
		}); err != nil {
			t.Fatalf("locks.Acquire: %v", err)
		}

		nowMs := time.Now().UTC().UnixMilli()
		if err := st.Tx(ctx, func(w *store.Writer) error {
			stmts := []struct {
				q    string
				args []any
			}{
				{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, repository_id, branch, executor_session, created_at, updated_at)
				  VALUES ('thr_acc', 'prj_acc', 'shared', 'mem_primary', 'Crash Thread', 'Running', 'repo_acc', 'main', 'sess_1', ?, ?)`, []any{nowMs, nowMs}},
				{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, created_at, updated_at)
				  VALUES ('thr_ok', 'prj_acc', 'shared', 'mem_primary', 'Healthy Thread', 'Idle', ?, ?)`, []any{nowMs, nowMs}},
				{`INSERT INTO turn (id, thread_id, initiator_id, state, backend, boot_id, executor_pid, started_at)
				  VALUES ('trn_acc_1', 'thr_acc', 'mem_primary', 'Running', 'codex', 'boot_prev_acc', ?, ?)`, []any{execPID, nowMs}},
				{`INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, mode, state, text, turn_id, created_at)
				  VALUES ('msg_1', 'thr_acc', 1, 'mem_primary', 'cm_1', 'user', 'build', 'Sent', 'Build and ship', 'trn_acc_1', ?)`, []any{nowMs}},
				{`INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, mode, state, text, created_at)
				  VALUES ('msg_held', 'thr_acc', 2, 'mem_primary', 'cm_2', 'user', 'build', 'Queued', 'Wait until continued', ?)`, []any{nowMs + 1}},
				{`INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, mode, state, text, created_at)
				  VALUES ('msg_ok', 'thr_ok', 1, 'mem_primary', 'cm_3', 'user', 'chat', 'Queued', 'Proceed normally', ?)`, []any{nowMs + 2}},
				{`INSERT INTO side_effect (id, origin_kind, origin_id, thread_id, initiator_id, kind, target, idem_key, state, attempts, result, created_at, updated_at)
				  VALUES ('sfx_confirmed', 'turn', 'trn_acc_1', 'thr_acc', 'mem_primary', 'git.push', 'repo_acc:ok', 'idem_conf_acc', 'Confirmed', 1, 'pushed', ?, ?)`, []any{nowMs, nowMs}},
				{`INSERT INTO build_nodes (id, name, owner_member_id, os, capabilities_json, trusted_signing, state, boot_id, created_at)
				  VALUES ('nod_reclaim', 'Node Reclaim', 'mem_primary', 'macos', '["xcode"]', 0, 'online', 'boot_prev_acc', ?)`, []any{nowMs}},
				{`INSERT INTO build_nodes (id, name, owner_member_id, os, capabilities_json, trusted_signing, state, boot_id, created_at)
				  VALUES ('nod_lost', 'Node Lost', 'mem_primary', 'macos', '["xcode"]', 0, 'online', 'boot_prev_acc', ?)`, []any{nowMs}},
				{`INSERT INTO build_job (id, kind, project_id, initiator_id, priority, state, enqueued_at, started_at, cmd, timeout_s, route, node_id, resource_class, log_blob)
				  VALUES ('job_reclaim', 'test', 'prj_acc', 'mem_primary', 'P1', 'Running', ?, ?, 'xcodebuild test', 600, 'node:nod_reclaim', 'nod_reclaim', 'heavy', 'sha256:log_reclaim')`, []any{nowMs, nowMs}},
				{`INSERT INTO build_job (id, kind, project_id, initiator_id, priority, state, enqueued_at, started_at, cmd, timeout_s, route, node_id, resource_class, log_blob)
				  VALUES ('job_unclaimed', 'compile', 'prj_acc', 'mem_primary', 'P1', 'Running', ?, ?, 'go build', 600, 'node:nod_lost', 'nod_lost', 'standard', 'sha256:log_unclaimed')`, []any{nowMs + 1, nowMs + 1}},
				{`INSERT INTO build_job (id, kind, project_id, initiator_id, priority, state, enqueued_at, started_at, cmd, timeout_s, route, resource_class, needs_signing, log_blob)
				  VALUES ('job_sign', 'release', 'prj_acc', 'mem_primary', 'P0', 'Running', ?, ?, 'codesign', 600, 'hub', 'heavy', 1, 'sha256:log_sign')`, []any{nowMs + 2, nowMs + 2}},
				{`INSERT INTO build_job (id, kind, project_id, initiator_id, priority, state, enqueued_at, started_at, cmd, timeout_s, route, resource_class, log_blob)
				  VALUES ('job_upload', 'upload', 'prj_acc', 'mem_primary', 'P0', 'Preparing', ?, ?, 'asc upload', 600, 'hub', 'light', 'sha256:log_upload')`, []any{nowMs + 3, nowMs + 3}},
				{`INSERT INTO build_job (id, kind, project_id, initiator_id, priority, state, enqueued_at, cmd, timeout_s, route, resource_class)
				  VALUES ('job_queued', 'compile', 'prj_acc', 'mem_primary', 'P2', 'Queued', ?, 'go test', 300, 'hub', 'light')`, []any{nowMs + 4}},
				{`INSERT INTO signing_session (job_id, state, opened_at) VALUES ('job_sign', 'ready', ?)`, []any{nowMs}},
			}
			for _, s := range stmts {
				if _, err := w.ExecContext(ctx, s.q, s.args...); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("seed full-crash: %v", err)
		}

		// Plant ephemeral RAM disk + temp keychain + local session record.
		ramRoot := filepath.Join(dir, "ramdisks")
		stateDir := filepath.Join(dir, "signer-state")
		homeDir := filepath.Join(dir, "signer-home")
		ramMgr, err := signer.NewEphemeralRAMDiskManager(ramRoot)
		if err != nil {
			t.Fatalf("NewEphemeralRAMDiskManager: %v", err)
		}
		mounted, err := ramMgr.Create(ctx, "job_sign", signer.DefaultRAMDiskSectors)
		if err != nil {
			t.Fatalf("ramMgr.Create: %v", err)
		}
		if err := os.WriteFile(filepath.Join(mounted.MountPoint, "cert.p12"), []byte("EPHEMERAL-TEST-KEY"), 0o600); err != nil {
			t.Fatalf("write cert: %v", err)
		}
		kcPath := signer.TempKeychainPath(homeDir, "job_sign")
		if err := os.MkdirAll(filepath.Dir(kcPath), 0o700); err != nil {
			t.Fatalf("mkdir keychain dir: %v", err)
		}
		if err := os.WriteFile(kcPath, []byte("TEMP-KEYCHAIN"), 0o600); err != nil {
			t.Fatalf("write keychain: %v", err)
		}
		lss, err := signer.NewLocalSessionStore(stateDir)
		if err != nil {
			t.Fatalf("NewLocalSessionStore: %v", err)
		}
		if err := lss.Save(signer.LocalSessionRecord{
			JobID:        "job_sign",
			MountPoint:   mounted.MountPoint,
			KeychainPath: kcPath,
			OpenedAt:     nowMs,
		}); err != nil {
			t.Fatalf("lss.Save: %v", err)
		}

		// Drive a real outbox Executing intent against the parent's HTTP fake, then block before Confirm.
		called := make(chan struct{})
		reg := outbox.DefaultRegistry()
		if err := reg.RegisterExecutor(outbox.KindGitPush, outbox.ExecutorFunc(func(cctx context.Context, er outbox.ExecRequest) (outbox.ExecResult, error) {
			req, err := http.NewRequestWithContext(cctx, http.MethodPost, httpURL+"/push", bytes.NewReader(er.Payload))
			if err != nil {
				return outbox.ExecResult{}, err
			}
			req.Header.Set("X-Idempotency-Key", er.SideEffect.IdemKey)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return outbox.ExecResult{}, err
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			close(called)
			<-cctx.Done()
			return outbox.ExecResult{}, cctx.Err()
		})); err != nil {
			t.Fatalf("RegisterExecutor: %v", err)
		}
		eng, err := outbox.New(st, outbox.Config{
			Caps:     limits.For(limits.Lean, limits.DiskNormal),
			Registry: reg,
		})
		if err != nil {
			t.Fatalf("outbox.New: %v", err)
		}
		if err := eng.Start(ctx); err != nil {
			t.Fatalf("outbox.Start: %v", err)
		}
		var execSE, planSE outbox.SideEffect
		if err := st.Tx(ctx, func(w *store.Writer) error {
			var perr error
			execSE, perr = eng.Plan(ctx, w, outbox.PlanRequest{
				OriginKind:  "turn",
				OriginID:    "trn_acc_1",
				ThreadID:    "thr_acc",
				InitiatorID: "mem_primary",
				Kind:        outbox.KindGitPush,
				Target:      "repo_acc:main",
				IdemKey:     "idem_acc_exec",
				Payload:     []byte(`{"ref":"main"}`),
			})
			return perr
		}); err != nil {
			t.Fatalf("Plan execSE: %v", err)
		}
		<-called
		if err := st.Tx(ctx, func(w *store.Writer) error {
			var perr error
			planSE, perr = eng.Plan(ctx, w, outbox.PlanRequest{
				OriginKind:  "turn",
				OriginID:    "trn_acc_1",
				ThreadID:    "thr_acc",
				InitiatorID: "mem_primary",
				Kind:        outbox.KindGitPush,
				Target:      "repo_acc:main",
				IdemKey:     "idem_acc_planned",
				Payload:     []byte(`{"ref":"main-2"}`),
			})
			return perr
		}); err != nil {
			t.Fatalf("Plan planSE: %v", err)
		}

		payload, _ := json.Marshal(map[string]any{
			"executor_pid":  execPID,
			"exec_se_id":    execSE.ID,
			"planned_se_id": planSE.ID,
			"ramdisk_mount": mounted.MountPoint,
			"keychain_path": kcPath,
		})
		fmt.Printf("%s%s\n", workerReadyPrefix, string(payload))
		_ = os.Stdout.Sync()
		select {}
	}
}

func openStoreAt(t *testing.T, dir string) *store.Store {
	t.Helper()
	sizes, err := store.SizesForProfile(string(limits.Lean))
	if err != nil {
		t.Fatalf("SizesForProfile: %v", err)
	}
	st, err := store.Open(context.Background(), store.Options{
		Path:      filepath.Join(dir, "db", "guild.db"),
		BackupDir: filepath.Join(dir, "backups"),
	}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func seedAcceptanceBase(t *testing.T, st *store.Store) {
	t.Helper()
	ctx := context.Background()
	nowMs := time.Now().UTC().UnixMilli()
	err := st.Tx(ctx, func(w *store.Writer) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT OR IGNORE INTO organization (id, name, kind, created_at) VALUES ('org_acc', 'Guild Org', 'company', ?)`, []any{nowMs}},
			{`INSERT OR IGNORE INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_primary', 'ou_primary', 'Alice Primary', 'en', 'active')`, nil},
			{`INSERT OR IGNORE INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_backup', 'ou_backup', 'Bob Backup', 'zh-Hans', 'active')`, nil},
			{`INSERT OR IGNORE INTO role_grant (member_id, role, scope, granted_by, at) VALUES ('mem_primary', 'super_admin', 'all', 'mem_primary', ?)`, []any{nowMs}},
			{`INSERT OR IGNORE INTO role_grant (member_id, role, scope, granted_by, at) VALUES ('mem_primary', 'member', 'all', 'mem_primary', ?)`, []any{nowMs}},
			{`INSERT OR IGNORE INTO role_grant (member_id, role, scope, granted_by, at) VALUES ('mem_backup', 'admin', 'all', 'mem_primary', ?)`, []any{nowMs}},
			{`INSERT OR IGNORE INTO role_grant (member_id, role, scope, granted_by, at) VALUES ('mem_backup', 'member', 'all', 'mem_primary', ?)`, []any{nowMs}},
			{`INSERT OR IGNORE INTO project (id, org_id, name, stage, created_at) VALUES ('prj_acc', 'org_acc', 'GuildApp', 'build', ?)`, []any{nowMs}},
			{`INSERT OR IGNORE INTO project_member (project_id, member_id) VALUES ('prj_acc', 'mem_primary')`, nil},
			{`INSERT OR IGNORE INTO project_member (project_id, member_id) VALUES ('prj_acc', 'mem_backup')`, nil},
			{`INSERT OR IGNORE INTO repository (id, project_id, remote_url, default_branch) VALUES ('repo_acc', 'prj_acc', 'https://example.invalid/guild.git', 'main')`, nil},
		}
		for _, s := range stmts {
			if _, err := w.ExecContext(ctx, s.q, s.args...); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seedAcceptanceBase: %v", err)
	}
}

func setupAlertsAndOnDuty(t *testing.T, st *store.Store, alog *audit.Log, now time.Time) (*alerts.Service, *onduty.Service, recovery.AlertSink) {
	t.Helper()
	ctx := context.Background()
	pol, err := policy.New(ctx, policy.Options{Store: st})
	if err != nil {
		t.Fatalf("policy.New: %v", err)
	}
	odSvc, err := onduty.New(st, onduty.Config{}, onduty.Deps{
		Roles: alerts.NewPolicyRoleDirectory(pol),
		Now:   func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("onduty.New: %v", err)
	}
	if _, err := odSvc.SaveOnDutyRoster(ctx, onduty.SaveRosterInput{
		ActorID: "mem_primary",
		Roster: onduty.Roster{
			Name:        "Ops Primary",
			Timezone:    "UTC",
			Rotation:    onduty.RotationCustom,
			HandoffTime: "09:00",
			Enabled:     true,
		},
		Slots: []onduty.Slot{
			{
				MemberID: "mem_primary",
				Kind:     onduty.SlotKindPrimary,
				StartsAt: now.Add(-time.Hour).UnixMilli(),
				EndsAt:   now.Add(24 * time.Hour).UnixMilli(),
			},
			{
				MemberID: "mem_backup",
				Kind:     onduty.SlotKindBackup,
				StartsAt: now.Add(-time.Hour).UnixMilli(),
				EndsAt:   now.Add(24 * time.Hour).UnixMilli(),
			},
		},
	}); err != nil {
		t.Fatalf("SaveOnDutyRoster: %v", err)
	}
	alertSvc, err := alerts.New(st, alerts.Config{}, alerts.Deps{
		OnDuty: alerts.NewOnDutyReader(odSvc),
		Roles:  alerts.NewPolicyRoleDirectory(pol),
		Audit:  alerts.NewAuditLogSink(alog),
		Now:    func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("alerts.New: %v", err)
	}
	sink := recovery.AlertSinkFuncs{
		RaiseFn: func(rctx context.Context, occ recovery.AlertOccurrence) error {
			_, rerr := alertSvc.Raise(rctx, alerts.RaiseInput{
				Kind:       occ.Kind,
				Severity:   occ.Severity,
				Source:     occ.Source,
				SubjectRef: occ.SubjectRef,
				DedupeKey:  occ.DedupeKey,
				Detail:     occ.Detail,
			})
			return rerr
		},
		ClearFn: func(cctx context.Context, dedupeKey string) error {
			_, _, cerr := alertSvc.Clear(cctx, dedupeKey)
			return cerr
		},
	}
	return alertSvc, odSvc, sink
}

// testFSRamDisk wraps *signer.EphemeralRAMDiskManager so ListMounted sees orphan directories across SIGKILL.
type testFSRamDisk struct {
	*signer.EphemeralRAMDiskManager
	rootDir string
}

func (f *testFSRamDisk) ListMounted(ctx context.Context) ([]signer.MountedRAMDisk, error) {
	base, err := f.EphemeralRAMDiskManager.ListMounted(ctx)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(base))
	for _, m := range base {
		seen[m.JobID] = true
	}
	entries, err := os.ReadDir(f.rootDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), signer.DefaultRAMDiskPrefix) {
			continue
		}
		jid := strings.TrimPrefix(e.Name(), signer.DefaultRAMDiskPrefix)
		if jid == "" || seen[jid] {
			continue
		}
		seen[jid] = true
		base = append(base, signer.MountedRAMDisk{
			JobID:      jid,
			VolumeName: e.Name(),
			MountPoint: filepath.Join(f.rootDir, e.Name()),
		})
	}
	return base, nil
}

type testFileKeychainCleaner struct {
	homeDir string
}

func (c *testFileKeychainCleaner) DeleteTempKeychain(_ context.Context, jobID, kcPath string, _ []string) error {
	p := strings.TrimSpace(kcPath)
	if p == "" && jobID != "" {
		p = signer.TempKeychainPath(c.homeDir, jobID)
	}
	if p == "" {
		return nil
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (c *testFileKeychainCleaner) RemoveProvisioningProfiles(_ context.Context, _ []string) ([]string, error) {
	return nil, nil
}

func (c *testFileKeychainCleaner) ListStaleKeychains(_ context.Context) ([]string, error) {
	matches, err := filepath.Glob(filepath.Join(c.homeDir, "Library", "Keychains", "guild-job-*.keychain-db"))
	if err != nil {
		return nil, err
	}
	slices.Sort(matches)
	return matches, nil
}

func buildSignerCleaner(t *testing.T, st *store.Store, dir string) (recovery.SignerCleaner, *testFSRamDisk, *testFileKeychainCleaner, *signer.LocalSessionStore) {
	t.Helper()
	ramRoot := filepath.Join(dir, "ramdisks")
	stateDir := filepath.Join(dir, "signer-state")
	homeDir := filepath.Join(dir, "signer-home")
	baseRAM, err := signer.NewEphemeralRAMDiskManager(ramRoot)
	if err != nil {
		t.Fatalf("NewEphemeralRAMDiskManager: %v", err)
	}
	ramMgr := &testFSRamDisk{EphemeralRAMDiskManager: baseRAM, rootDir: ramRoot}
	kcCleaner := &testFileKeychainCleaner{homeDir: homeDir}
	lss, err := signer.NewLocalSessionStore(stateDir)
	if err != nil {
		t.Fatalf("NewLocalSessionStore: %v", err)
	}
	hubSvc, err := signer.NewHubService(signer.HubOptions{Store: st})
	if err != nil {
		t.Fatalf("NewHubService: %v", err)
	}
	eng, err := signer.NewEngine(signer.EngineDeps{
		Hub:      hubSvc,
		RAMDisk:  ramMgr,
		Keychain: kcCleaner,
		Sessions: lss,
	})
	if err != nil {
		t.Fatalf("signer.NewEngine: %v", err)
	}
	cleaner := recovery.SignerCleanerFunc(func(ctx context.Context) (recovery.SignerCleanupReport, error) {
		res, cerr := eng.CleanupAllInterrupted(ctx)
		out := recovery.SignerCleanupReport{
			Invoked:        true,
			CleanedJobs:    []string{},
			OrphanRAMDisks: []string{},
		}
		if res != nil {
			for _, cj := range res.CleanedJobs {
				out.CleanedJobs = append(out.CleanedJobs, cj.JobID)
				if cj.KeychainDeleted {
					out.RemovedKeychains++
				}
			}
			out.OrphanRAMDisks = append(out.OrphanRAMDisks, res.OrphanMounts...)
			out.IncompleteCount = res.IncompleteCount
			out.Errors = append(out.Errors, res.Errors...)
		}
		return out, cerr
	})
	return cleaner, ramMgr, kcCleaner, lss
}

// TestWP111Acceptance_RealSubprocessSIGKILLFullNineSteps proves WP-111 end-to-end:
//  1. A real OS subprocess writes live turn + orphan executor process + previous-boot lock +
//     outbox Executing (hitting a real HTTP fake once) + Planned intent + running hub/node/signing/upload
//     build jobs + mounted ephemeral RAM disk + temp keychain, then is killed with SIGKILL (`kill -9`).
//  2. Restarting runs ALL 9 Master Plan 11.4 steps in exact order 1..9 strictly BEFORE listeners open:
//     - Step 1: SQLite quick_check + WAL + audit tail check OK
//     - Step 2: Previous-boot locks expired
//     - Step 3: Orphan executor process terminated; running turn -> Interrupted
//     - Step 4: Reconnect window reclaims `job_reclaim` (node reconnects) and marks unclaimed `job_unclaimed`,
//     `job_sign`, `job_upload` Interrupted (preserving partial logs, zero auto-re-runs, `job_queued` intact);
//     `guild-signer cleanup --all-interrupted` removes all RAM disks & temp keychains (0 leaks);
//     held exclusive window caps restored to normal
//     - Step 5: Outbox Executing -> Uncertain; restarted worker pool NEVER replays remote HTTP call (calls == 1!)
//     - Step 6: Interrupted thread queue held (relay ClaimQueuedBatchTx refuses until Continue/Restart),
//     healthy thread queue proceeds normally, Interrupted banner separates Confirmed vs Uncertain,
//     card refresh hook invoked
//     - Step 7: Missed scheduled jobs reconciled without running late
//     - Step 8: Hash-chained `hub.recovered` audit row (audit.Verify OK) + `watchdog_restart` alert routed
//     to on-duty primary via real `alerts.Service`
//     - Step 9: Recovering() flips to false strictly before OnReady opens listeners.
func TestWP111Acceptance_RealSubprocessSIGKILLFullNineSteps(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	var httpCalls atomic.Int32
	fakeRemote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		httpCalls.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer fakeRemote.Close()

	// Spawn real child subprocess and deliver SIGKILL (kill -9) once all states are live.
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHelperCrashWorker$")
	cmd.Env = append(os.Environ(),
		envCrashWorkerMode+"=full-crash",
		envCrashWorkerDir+"="+dir,
		envCrashWorkerHTTP+"="+fakeRemote.URL,
	)
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf
	if err := cmd.Start(); err != nil {
		t.Fatalf("start crash worker: %v", err)
	}

	readyCh := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(stdoutPipe)
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, workerReadyPrefix) {
				readyCh <- strings.TrimPrefix(line, workerReadyPrefix)
				return
			}
		}
	}()

	var rawMeta string
	select {
	case rawMeta = <-readyCh:
	case <-time.After(15 * time.Second):
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("worker timed out before READY (stderr=%s)", stderrBuf.String())
	}

	var meta struct {
		ExecutorPID  int    `json:"executor_pid"`
		ExecSEID     string `json:"exec_se_id"`
		PlannedSEID  string `json:"planned_se_id"`
		RAMDiskMount string `json:"ramdisk_mount"`
		KeychainPath string `json:"keychain_path"`
	}
	if err := json.Unmarshal([]byte(rawMeta), &meta); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("unmarshal worker meta: %v", err)
	}

	// Deliver hard SIGKILL (`kill -9`).
	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("SIGKILL crash worker: %v", err)
	}
	_ = cmd.Wait()
	t.Cleanup(func() {
		if p, err := os.FindProcess(meta.ExecutorPID); err == nil {
			_ = p.Kill()
		}
	})

	// Confirm remote HTTP call happened exactly once and signer artifacts exist on disk pre-recovery.
	if got := httpCalls.Load(); got != 1 {
		t.Fatalf("HTTP fake calls before recovery = %d, want 1", got)
	}
	if _, err := os.Stat(meta.RAMDiskMount); err != nil {
		t.Fatalf("expected planted RAM disk before recovery: %v", err)
	}
	if _, err := os.Stat(meta.KeychainPath); err != nil {
		t.Fatalf("expected planted temp keychain before recovery: %v", err)
	}

	// Reopen the SAME SQLite DB on a brand new boot ID and wire all real subsystems!
	st := openStoreAt(t, dir)
	alog, err := audit.Open(st, audit.Options{Dir: filepath.Join(dir, "audit")})
	if err != nil {
		t.Fatalf("audit.Open: %v", err)
	}
	t.Cleanup(func() { _ = alog.Close() })

	now := time.Now().UTC()
	alertSvc, _, alertSink := setupAlertsAndOnDuty(t, st, alog, now)
	cleaner, ramMgr, kcCleaner, localSessions := buildSignerCleaner(t, st, dir)

	// Wire real outbox.Engine with the SAME HTTP fake to prove ZERO replay after restart!
	reg := outbox.DefaultRegistry()
	if err := reg.RegisterExecutor(outbox.KindGitPush, outbox.ExecutorFunc(func(cctx context.Context, er outbox.ExecRequest) (outbox.ExecResult, error) {
		req, err := http.NewRequestWithContext(cctx, http.MethodPost, fakeRemote.URL+"/push", bytes.NewReader(er.Payload))
		if err != nil {
			return outbox.ExecResult{}, err
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return outbox.ExecResult{}, err
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return outbox.ExecResult{Summary: "replayed"}, nil
	})); err != nil {
		t.Fatalf("RegisterExecutor: %v", err)
	}
	obEng, err := outbox.New(st, outbox.Config{
		Caps:     limits.For(limits.Lean, limits.DiskNormal),
		Registry: reg,
		Audit:    outbox.NewAuditSink(alog),
	})
	if err != nil {
		t.Fatalf("outbox.New: %v", err)
	}

	// Wire real buildq.Queue with held exclusive window state to prove Step 4c restores normal caps!
	newBoot := recovery.NewBootID()
	bq, err := buildq.New(ctx, buildq.Config{
		BootID: newBoot,
		Caps:   limits.For(limits.Lean, limits.DiskNormal),
	}, buildq.Deps{Store: st})
	if err != nil {
		t.Fatalf("buildq.New: %v", err)
	}
	t.Cleanup(func() { _ = bq.Close() })
	if err := bq.SetWindowState(ctx, buildq.WindowState{Enabled: true, Active: true, Draining: true, Start: "01:00", End: "05:00"}); err != nil {
		t.Fatalf("SetWindowState(active): %v", err)
	}

	// Simulate nod_reclaim reconnecting partway through the reconnect window while nod_lost never reconnects.
	coord := recovery.NewReconnectCoordinator()
	go func() {
		time.Sleep(60 * time.Millisecond)
		coord.ReportNode("nod_reclaim", "job_reclaim")
	}()

	// Wire real scheduler with a missed schedule watermark from 2 hours ago (must NOT run late!).
	schedClock := testkit.NewClock(time.Date(2026, 12, 14, 7, 0, 0, 0, time.UTC))
	sched, err := scheduler.New(scheduler.Config{
		Store:    st,
		BootID:   newBoot,
		Clock:    schedClock,
		Location: time.UTC,
	})
	if err != nil {
		t.Fatalf("scheduler.New: %v", err)
	}
	var briefAutoRan atomic.Int32
	if err := sched.RegisterHandler(scheduler.JobMorningBrief, func(context.Context, scheduler.RunContext) error {
		briefAutoRan.Add(1)
		return nil
	}); err != nil {
		t.Fatalf("RegisterHandler: %v", err)
	}
	// Persist watermark at 07:00 UTC, then advance simulated clock across 08:30 morning_brief to 09:00 UTC.
	if _, err := sched.SweepMissed(ctx); err != nil {
		t.Fatalf("init watermark: %v", err)
	}
	schedClock.Advance(2 * time.Hour)

	lm, err := locks.New(st, newBoot, locks.Options{})
	if err != nil {
		t.Fatalf("locks.New: %v", err)
	}

	var (
		refreshedCards []string
		readyCalled    bool
		recAtReady     bool
		windowRestored bool
		runner         *recovery.Runner
	)
	runner, err = recovery.NewRunner(recovery.Config{
		BootID:            newBoot,
		Store:             st,
		Locks:             lm,
		Now:               func() time.Time { return now },
		ReconnectWindow:   300 * time.Millisecond,
		ReconnectObserver: coord,
		SignerCleaner:     cleaner,
		WindowRestorer: recovery.WindowRestorerFunc(func(rctx context.Context) error {
			windowRestored = true
			return bq.SetWindowState(rctx, buildq.WindowState{Enabled: true, Active: false, Draining: false, Start: "01:00", End: "05:00"})
		}),
		CardRefresher: recovery.CardRefresherFunc(func(_ context.Context, threadID, turnID string, _ time.Time) error {
			refreshedCards = append(refreshedCards, threadID+":"+turnID)
			return nil
		}),
		Audit:  recovery.NewAuditLogSink(alog),
		Alerts: alertSink,
		OnReady: func(_ context.Context, _ recovery.Report) error {
			readyCalled = true
			recAtReady = runner.Recovering()
			return nil
		},
	})
	if err != nil {
		t.Fatalf("recovery.NewRunner: %v", err)
	}
	if err := runner.Register(obEng.RecoveryStep()); err != nil {
		t.Fatalf("Register(outbox): %v", err)
	}
	if err := runner.Register(sched.RecoveryStep()); err != nil {
		t.Fatalf("Register(scheduler): %v", err)
	}

	// Must remain recovering until step 9 finishes.
	if !runner.Recovering() {
		t.Fatal("Recovering() = false before Run")
	}

	rep, err := runner.Run(ctx)
	if err != nil {
		t.Fatalf("runner.Run: %v", err)
	}

	// Verify exact 1..9 execution order before listeners open.
	var stepNums []int
	for _, s := range rep.Steps {
		stepNums = append(stepNums, s.Number)
	}
	if !slices.Equal(stepNums, []int{1, 2, 3, 4, 5, 6, 7, 8, 9}) {
		t.Fatalf("executed step order = %v, want [1 2 3 4 5 6 7 8 9]", stepNums)
	}
	if !readyCalled || recAtReady || runner.Recovering() {
		t.Fatalf("listener gate wrong: readyCalled=%v recAtReady=%v recovering=%v", readyCalled, recAtReady, runner.Recovering())
	}
	if !rep.IntegrityOK || rep.WALMode != "wal" || !rep.AuditTailOK {
		t.Fatalf("step 1 failed: integrity=%v wal=%q auditTail=%v", rep.IntegrityOK, rep.WALMode, rep.AuditTailOK)
	}
	if rep.ExpiredLocks != 1 {
		t.Fatalf("ExpiredLocks = %d, want 1", rep.ExpiredLocks)
	}
	if !slices.Contains(rep.TerminatedPIDs, meta.ExecutorPID) {
		t.Fatalf("orphan executor PID %d not terminated: %v", meta.ExecutorPID, rep.TerminatedPIDs)
	}
	if !slices.Equal(rep.ReclaimedJobs, []string{"job_reclaim"}) {
		t.Fatalf("ReclaimedJobs = %v, want [job_reclaim]", rep.ReclaimedJobs)
	}
	if !slices.Equal(rep.InterruptedJobIDs, []string{"job_sign", "job_unclaimed", "job_upload"}) {
		t.Fatalf("InterruptedJobIDs = %v, want [job_sign job_unclaimed job_upload]", rep.InterruptedJobIDs)
	}
	if !slices.Equal(rep.OfflineNodeIDs, []string{"nod_lost"}) {
		t.Fatalf("OfflineNodeIDs = %v, want [nod_lost]", rep.OfflineNodeIDs)
	}
	if !rep.WindowRestored || !windowRestored {
		t.Fatal("exclusive window caps not restored to normal")
	}
	if rep.UncertainSideEffects != 1 {
		t.Fatalf("UncertainSideEffects = %d, want 1", rep.UncertainSideEffects)
	}
	if rep.MissedSchedules < 1 || briefAutoRan.Load() != 0 {
		t.Fatalf("missed schedules = %d, briefAutoRan = %d (must be >=1 and 0)", rep.MissedSchedules, briefAutoRan.Load())
	}
	if !slices.Equal(refreshedCards, []string{"thr_acc:trn_acc_1"}) {
		t.Fatalf("refreshedCards = %v, want [thr_acc:trn_acc_1]", refreshedCards)
	}

	// Start outbox worker pool and prove ZERO automatic replay happens (HTTP fake calls stays == 1!).
	if err := obEng.Start(ctx); err != nil {
		t.Fatalf("obEng.Start: %v", err)
	}
	defer obEng.Stop()
	time.Sleep(150 * time.Millisecond)
	if got := httpCalls.Load(); got != 1 {
		t.Fatalf("HTTP fake calls after restart = %d, want EXACTLY 1 (side effect must NEVER execute twice!)", got)
	}

	// Verify 0 RAM disks, 0 temp keychains, 0 local session files remain!
	if remRAM, _ := ramMgr.ListMounted(ctx); len(remRAM) != 0 {
		t.Fatalf("leftover RAM disks: %+v", remRAM)
	}
	if remKC, _ := kcCleaner.ListStaleKeychains(ctx); len(remKC) != 0 {
		t.Fatalf("leftover temp keychains: %v", remKC)
	}
	if remSess, _ := localSessions.ListAll(); len(remSess) != 0 {
		t.Fatalf("leftover local signing sessions: %+v", remSess)
	}

	// Verify Interrupted banner separates Confirmed vs Uncertain + identity-free resume note!
	if len(rep.InterruptedBanners) != 1 {
		t.Fatalf("InterruptedBanners len = %d, want 1", len(rep.InterruptedBanners))
	}
	b := rep.InterruptedBanners[0]
	if !slices.Equal(b.ConfirmedIDs, []string{"sfx_confirmed"}) {
		t.Fatalf("banner ConfirmedIDs = %v, want [sfx_confirmed]", b.ConfirmedIDs)
	}
	if !slices.Equal(b.UncertainIDs, []string{meta.ExecSEID}) {
		t.Fatalf("banner UncertainIDs = %v, want [%s]", b.UncertainIDs, meta.ExecSEID)
	}
	if len(b.Planned) != 1 || b.Planned[0].ID != meta.PlannedSEID {
		t.Fatalf("banner Planned = %+v, want [%s]", b.Planned, meta.PlannedSEID)
	}
	if !b.RequiresResolution || b.HeldQueuedMessages != 1 {
		t.Fatalf("banner flags wrong: %+v", b)
	}
	note := b.FormatResumeNote()
	if !strings.Contains(note, "sfx_confirmed") || !strings.Contains(note, meta.ExecSEID) {
		t.Fatalf("resume note missing confirmed/uncertain IDs: %q", note)
	}
	if strings.Contains(note, "Alice") || strings.Contains(note, "mem_primary") {
		t.Fatalf("resume note leaked sender identity: %q", note)
	}
	pb := b.ToThreadInterruptedProto()
	if pb.GetThreadId() != "thr_acc" || !slices.Equal(pb.GetConfirmed(), b.ConfirmedIDs) || !slices.Equal(pb.GetUncertain(), b.UncertainIDs) {
		t.Fatalf("ToThreadInterruptedProto mismatch: %+v", pb)
	}

	// Verify real relay.Service holds thr_acc queue until Continue/Restart, while thr_ok claims normally.
	relaySvc, err := relay.New(ctx, relay.Config{}, relay.Deps{Store: st})
	if err != nil {
		t.Fatalf("relay.New: %v", err)
	}
	if _, claimed, err := relaySvc.ClaimQueuedBatchTx(ctx, "thr_acc", "trn_new"); err != nil || claimed {
		t.Fatalf("interrupted thread queue was not held: claimed=%v err=%v", claimed, err)
	}
	if _, claimed, err := relaySvc.ClaimQueuedBatchTx(ctx, "thr_ok", "trn_ok"); err != nil || !claimed {
		t.Fatalf("healthy thread queue failed to claim: claimed=%v err=%v", claimed, err)
	}

	// Verify hash-chained `hub.recovered` audit record + `watchdog_restart` alert routed to on-duty primary.
	if !rep.AuditRecorded || rep.AlertRaised != recovery.AlertKindWatchdogRestart {
		t.Fatalf("step 8 output wrong: AuditRecorded=%v AlertRaised=%q", rep.AuditRecorded, rep.AlertRaised)
	}
	if vrep, err := audit.Verify(ctx, st); err != nil || !vrep.OK || vrep.Mismatch != nil {
		t.Fatalf("audit.Verify: rep=%+v err=%v", vrep, err)
	}
	listed, err := alertSvc.ListAlerts(ctx, "mem_primary", alerts.ListFilter{
		State: alerts.StateOpen,
		Kinds: []string{alerts.KindWatchdogRestart},
	})
	if err != nil || len(listed.Alerts) != 1 {
		t.Fatalf("watchdog_restart alert lookup = (%+v, %v), want 1 alert", listed, err)
	}
	if listed.Alerts[0].RoutedTo != "mem_primary" || listed.Alerts[0].Severity != alerts.SeverityWarning {
		t.Fatalf("watchdog_restart routing = (routed=%q, sev=%q), want (mem_primary, warning)",
			listed.Alerts[0].RoutedTo, listed.Alerts[0].Severity)
	}
}

func TestWP111_AuditTailTamperFailsStep1AndBlocksListeners(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st := openStoreAt(t, dir)
	seedAcceptanceBase(t, st)
	alog, err := audit.Open(st, audit.Options{Dir: filepath.Join(dir, "audit")})
	if err != nil {
		t.Fatalf("audit.Open: %v", err)
	}
	t.Cleanup(func() { _ = alog.Close() })

	if _, err := alog.Append(ctx, audit.Entry{Actor: "system", Action: "hub.started", Target: "b1"}); err != nil {
		t.Fatalf("audit.Append: %v", err)
	}
	// Tamper the audit row directly to trigger hash mismatch in Step 1.
	if err := st.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `UPDATE audit SET target = 'tampered' WHERE seq = 1`)
		return err
	}); err != nil {
		t.Fatalf("tamper audit: %v", err)
	}

	var raisedKind string
	lm, err := locks.New(st, "boot_tamper", locks.Options{})
	if err != nil {
		t.Fatalf("locks.New: %v", err)
	}
	runner, err := recovery.NewRunner(recovery.Config{
		BootID: "boot_tamper",
		Store:  st,
		Locks:  lm,
		Alerts: recovery.AlertRaiserFunc(func(_ context.Context, occ recovery.AlertOccurrence) error {
			raisedKind = occ.Kind
			return nil
		}),
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	if _, err := runner.Run(ctx); err == nil {
		t.Fatal("expected Step 1 audit tail verification failure, got nil")
	}
	if !runner.Recovering() {
		t.Fatal("Recovering() must stay true after Step 1 failure")
	}
	if raisedKind != recovery.AlertKindAuditVerifyFailed {
		t.Fatalf("raised alert kind = %q, want %q", raisedKind, recovery.AlertKindAuditVerifyFailed)
	}
}

func TestWP111_CLISignerCleanerAndFailureAlert(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st := openStoreAt(t, dir)
	seedAcceptanceBase(t, st)
	nowMs := time.Now().UTC().UnixMilli()
	if err := st.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `INSERT INTO signing_session (job_id, state, opened_at) VALUES ('job_cli_1', 'ready', ?)`, nowMs)
		return err
	}); err != nil {
		t.Fatalf("seed signing_session: %v", err)
	}

	var gotArgs []string
	cliCleaner := &recovery.CLISignerCleaner{
		Binary:      "/fake/guild-signer",
		RAMDiskRoot: "/tmp/ram",
		StateDir:    "/tmp/state",
		Exec: func(_ context.Context, name string, args ...string) ([]byte, []byte, error) {
			gotArgs = append([]string{name}, args...)
			return []byte(`{"cleaned_jobs":[{"job_id":"job_cli_1","keychain_deleted":true,"ramdisk_detached":true,"cleanup_completed":true}],"orphan_mounts":[],"incomplete_count":0,"errors":[]}`), nil, nil
		},
	}

	lm, err := locks.New(st, "boot_cli", locks.Options{})
	if err != nil {
		t.Fatalf("locks.New: %v", err)
	}
	rep, err := recovery.Run(ctx, recovery.Config{
		BootID:        "boot_cli",
		Store:         st,
		Locks:         lm,
		SignerCleaner: cliCleaner,
	})
	if err != nil {
		t.Fatalf("recovery.Run: %v", err)
	}
	if !slices.Contains(gotArgs, "cleanup") || !slices.Contains(gotArgs, "--all-interrupted") {
		t.Fatalf("unexpected CLI args: %v", gotArgs)
	}
	if rep.SignerCleanup == nil || !slices.Equal(rep.SignerCleanup.CleanedJobs, []string{"job_cli_1"}) || rep.SignerCleanup.RemovedKeychains != 1 {
		t.Fatalf("SignerCleanup = %+v", rep.SignerCleanup)
	}

	// Verify incomplete cleanup marks session `cleanup_incomplete` and raises critical `signing_cleanup_failed`.
	if err := st.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `INSERT INTO signing_session (job_id, state, opened_at) VALUES ('job_cli_fail', 'open', ?)`, nowMs)
		return err
	}); err != nil {
		t.Fatalf("seed failing signing_session: %v", err)
	}
	failCleaner := &recovery.CLISignerCleaner{
		Binary: "/fake/guild-signer",
		Exec: func(_ context.Context, _ string, _ ...string) ([]byte, []byte, error) {
			return []byte(`{"cleaned_jobs":[],"incomplete_count":1,"errors":["hdiutil busy"]}`), []byte("hdiutil busy"), errors.New("exit 1")
		},
	}
	var failAlert recovery.AlertOccurrence
	lm2, err := locks.New(st, "boot_cli_2", locks.Options{})
	if err != nil {
		t.Fatalf("locks.New 2: %v", err)
	}
	_, err = recovery.Run(ctx, recovery.Config{
		BootID:        "boot_cli_2",
		Store:         st,
		Locks:         lm2,
		SignerCleaner: failCleaner,
		Alerts: recovery.AlertRaiserFunc(func(_ context.Context, occ recovery.AlertOccurrence) error {
			if occ.Kind == recovery.AlertKindSigningCleanupFailed {
				failAlert = occ
			}
			return nil
		}),
	})
	if err != nil {
		t.Fatalf("recovery.Run with non-fatal signer failure: %v", err)
	}
	if failAlert.Kind != recovery.AlertKindSigningCleanupFailed || failAlert.Severity != recovery.AlertSeverityCritical {
		t.Fatalf("expected critical signing_cleanup_failed alert, got %+v", failAlert)
	}
	var stVal string
	_ = st.Read(ctx, func(rd *store.Reader) error {
		return rd.QueryRowContext(ctx, `SELECT state FROM signing_session WHERE job_id = 'job_cli_fail'`).Scan(&stVal)
	})
	if stVal != "cleanup_incomplete" {
		t.Fatalf("signing_session state = %q, want cleanup_incomplete", stVal)
	}
}

// ---------- WP-514 [Approved A14] Acceptance Tests ----------

func TestWP514_ParsePmsetOutputAndCrossPlatformSafety(t *testing.T) {
	fake := testkit.NewFakeUPS()

	// 1. No UPS attached -> not detected.
	fake.SetNone()
	r := recovery.ParsePmsetOutput(fake.PmsetOutput())
	if r.Present || r.OnBattery {
		t.Fatalf("SetNone parsed = %+v, want Present=false", r)
	}

	// 2. AC mains with USB UPS.
	fake.SetACPower(98)
	r = recovery.ParsePmsetOutput(fake.PmsetOutput())
	if !r.Present || r.OnBattery || r.Percent != 98 || r.ModelName != "Back-UPS 650" {
		t.Fatalf("SetACPower parsed = %+v", r)
	}

	// 3. On battery (65%, 22 min).
	fake.SetOnBattery(65, 22)
	r = recovery.ParsePmsetOutput(fake.PmsetOutput())
	if !r.Present || !r.OnBattery || r.Percent != 65 || r.MinutesLeft != 22 || !r.EstimateKnown {
		t.Fatalf("SetOnBattery parsed = %+v", r)
	}

	// 4. Real macOS `UPS Power` output from an APC USB HID UPS without "-UPS" prefix.
	realMacOut := "Now drawing from 'UPS Power'\n -Back-UPS XS 1000M FW:949.d10 (id=98765)\t17%; discharging; 0:04 remaining present: true\n"
	r = recovery.ParsePmsetOutput(realMacOut)
	if !r.Present || !r.OnBattery || r.Percent != 17 || r.MinutesLeft != 4 || !strings.Contains(r.ModelName, "Back-UPS XS 1000M") {
		t.Fatalf("real macOS UPS Power parsed = %+v", r)
	}

	// 5. MacBook InternalBattery is NOT treated as a hub USB UPS.
	macbookOut := "Now drawing from 'AC Power'\n -InternalBattery-0 (id=11111)\t100%; charged; 0:00 remaining present: true\n"
	r = recovery.ParsePmsetOutput(macbookOut)
	if r.Present {
		t.Fatalf("MacBook InternalBattery wrongly detected as USB UPS: %+v", r)
	}

	// 6. PmsetUPSReader with injected CommandRunner works identically on Linux & macOS.
	reader := &recovery.PmsetUPSReader{
		Exec: func(_ context.Context, name string, args ...string) ([]byte, []byte, error) {
			if name != "pmset" || !slices.Equal(args, []string{"-g", "batt"}) {
				return nil, nil, fmt.Errorf("unexpected cmd %s %v", name, args)
			}
			return []byte(realMacOut), nil, nil
		},
	}
	got, err := reader.Read(context.Background())
	if err != nil || !got.Present || !got.OnBattery || got.Percent != 17 {
		t.Fatalf("PmsetUPSReader = (%+v, %v)", got, err)
	}

	// 7. NoopUPSReader returns graceful not_detected without failing or raising alerts.
	st := openStoreAt(t, t.TempDir())
	mon, err := recovery.NewUPSMonitor(recovery.UPSConfig{
		Store:  st,
		Reader: recovery.NoopUPSReader{},
	})
	if err != nil {
		t.Fatalf("NewUPSMonitor: %v", err)
	}
	ps, err := mon.Poll(context.Background())
	if err != nil || ps.State != recovery.PowerStateNotDetected || ps.Present {
		t.Fatalf("NoopUPSReader Poll = (%+v, %v), want not_detected", ps, err)
	}
	snap := mon.UPSSnapshot(context.Background())
	if snap.State != v1.UpsState_UPS_STATE_NONE || snap.Present {
		t.Fatalf("NoopUPSReader UPSSnapshot = %+v, want UPS_STATE_NONE", snap)
	}
	if runtime.GOOS != "darwin" {
		if sysR, err := recovery.NewSystemUPSReader().Read(context.Background()); err != nil || sysR.Present {
			t.Fatalf("non-darwin NewSystemUPSReader = (%+v, %v), want not_detected", sysR, err)
		}
	}
}

// TestWP514Acceptance_UPSOnBatteryCleanDrainAndMainsRecovery proves WP-514 [Approved A14] end-to-end:
//  1. Mains (100%) -> PowerStatus() = "on_mains", HubStatus = UPS_STATE_NORMAL, 0 alerts.
//  2. On battery (65%, 20 min) -> PowerStatus() = "on_battery", HubStatus status strip reports
//     UPS_STATE_ON_BATTERY & DEGRADED_KIND_ON_BATTERY, build power guard engaged, critical
//     `ups_on_battery` alert raised via real `alerts.Service` and routed to on-duty primary.
//  3. Low battery (< 20%, e.g. 16%, 4 min):
//     - Raises critical `ups_shutdown_pending` alert routed to on-duty primary;
//     - Executes Clean Drain well within < 60 s:
//     * Halts intake of turns, build jobs, and outbox dispatches;
//     * Flushes a quick in-flight Executing outbox row AND moves a stuck Executing row to Uncertain
//     so strictly ZERO `Executing` outbox rows remain;
//     * Marks running turn & running build job Interrupted with reason = "power_loss_drain";
//     * Runs `guild-signer cleanup --all-interrupted` leaving 0 RAM disks & 0 temp keychains;
//     * Checkpoints SQLite WAL (`PRAGMA wal_checkpoint(TRUNCATE)`) with Busy == 0;
//     * Writes hash-chained `hub.power_drain` audit row verified by `audit.Verify`.
//     - Repeated poll at 14% is idempotent (no duplicate drain).
//  4. Return to mains (100%) -> PowerStatus() = "on_mains", both UPS alerts resolved
//     (`resolved_by = "system"`), intake & power guard restored, while Interrupted turn stays
//     Interrupted waiting for a person (Continue or Restart).
func TestWP514Acceptance_UPSOnBatteryCleanDrainAndMainsRecovery(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st := openStoreAt(t, dir)
	seedAcceptanceBase(t, st)

	alog, err := audit.Open(st, audit.Options{Dir: filepath.Join(dir, "audit")})
	if err != nil {
		t.Fatalf("audit.Open: %v", err)
	}
	t.Cleanup(func() { _ = alog.Close() })

	now := time.Now().UTC()
	alertSvc, odSvc, alertSink := setupAlertsAndOnDuty(t, st, alog, now)
	cleaner, ramMgr, kcCleaner, localSessions := buildSignerCleaner(t, st, dir)

	bq, err := buildq.New(ctx, buildq.Config{
		BootID: "boot_wp514",
		Caps:   limits.For(limits.Lean, limits.DiskNormal),
	}, buildq.Deps{Store: st})
	if err != nil {
		t.Fatalf("buildq.New: %v", err)
	}
	t.Cleanup(func() { _ = bq.Close() })

	// Seed live turn, live build job, two Executing outbox rows (one that finishes flushing during
	// the brief flush window, one that stays stuck and must become Uncertain), and an open signing session.
	nowMs := now.UnixMilli()
	if err := st.Tx(ctx, func(w *store.Writer) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, created_at, updated_at)
			  VALUES ('thr_p514', 'prj_acc', 'shared', 'mem_primary', 'Power Drain Thread', 'Running', ?, ?)`, []any{nowMs, nowMs}},
			{`INSERT INTO turn (id, thread_id, initiator_id, state, boot_id, started_at)
			  VALUES ('trn_p514', 'thr_p514', 'mem_primary', 'Running', 'boot_wp514', ?)`, []any{nowMs}},
			{`INSERT INTO build_job (id, kind, project_id, initiator_id, priority, state, enqueued_at, started_at, cmd, timeout_s, route, resource_class, log_blob)
			  VALUES ('job_p514', 'compile', 'prj_acc', 'mem_primary', 'P1', 'Running', ?, ?, 'go build', 300, 'hub', 'standard', 'sha256:partial_p514')`, []any{nowMs, nowMs}},
			{`INSERT INTO side_effect (id, origin_kind, origin_id, thread_id, initiator_id, kind, target, idem_key, state, attempts, created_at, updated_at)
			  VALUES ('sfx_flush_ok', 'turn', 'trn_p514', 'thr_p514', 'mem_primary', 'feishu.message.post', 'chat:oc_1', 'idem_p514_1', 'Executing', 1, ?, ?)`, []any{nowMs, nowMs}},
			{`INSERT INTO side_effect (id, origin_kind, origin_id, thread_id, initiator_id, kind, target, idem_key, state, attempts, created_at, updated_at)
			  VALUES ('sfx_stuck_unc', 'turn', 'trn_p514', 'thr_p514', 'mem_primary', 'git.push', 'repo_acc:main', 'idem_p514_2', 'Executing', 1, ?, ?)`, []any{nowMs + 1, nowMs + 1}},
			{`INSERT INTO signing_session (job_id, state, opened_at) VALUES ('job_sign_p514', 'ready', ?)`, []any{nowMs}},
		}
		for _, s := range stmts {
			if _, err := w.ExecContext(ctx, s.q, s.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed WP-514 live work: %v", err)
	}

	// Plant RAM disk & temp keychain for `job_sign_p514`.
	mounted, err := ramMgr.Create(ctx, "job_sign_p514", signer.DefaultRAMDiskSectors)
	if err != nil {
		t.Fatalf("ramMgr.Create: %v", err)
	}
	if err := os.WriteFile(filepath.Join(mounted.MountPoint, "key.p12"), []byte("SIGNING-KEY"), 0o600); err != nil {
		t.Fatalf("write signing key: %v", err)
	}
	kcPath := signer.TempKeychainPath(filepath.Join(dir, "signer-home"), "job_sign_p514")
	if err := os.MkdirAll(filepath.Dir(kcPath), 0o700); err != nil {
		t.Fatalf("mkdir keychain dir: %v", err)
	}
	if err := os.WriteFile(kcPath, []byte("KEYCHAIN"), 0o600); err != nil {
		t.Fatalf("write keychain: %v", err)
	}
	if err := localSessions.Save(signer.LocalSessionRecord{
		JobID:        "job_sign_p514",
		MountPoint:   mounted.MountPoint,
		KeychainPath: kcPath,
		OpenedAt:     nowMs,
	}); err != nil {
		t.Fatalf("localSessions.Save: %v", err)
	}

	fakeUPS := testkit.NewFakeUPS()
	fakeUPS.SetACPower(100)

	var (
		turnIntakeHalted   atomic.Bool
		buildIntakeHalted  atomic.Bool
		outboxIntakeHalted atomic.Bool
		intakeResumed      atomic.Bool
		powerGuardStates   []bool
		statusChanges      []string
		drainCompletions   atomic.Int32
		hookMu             sync.Mutex
	)

	mon, err := recovery.NewUPSMonitor(recovery.UPSConfig{
		BootID:          "boot_wp514",
		Store:           st,
		Reader:          recovery.NewPmsetSourceReader(fakeUPS),
		DrainPercent:    20,
		DrainMinutes:    5,
		OutboxFlushWait: 200 * time.Millisecond,
		Alerts:          alertSink,
		Audit:           recovery.NewAuditLogSink(alog),
		SignerCleaner:   cleaner,
		Hooks: recovery.UPSDrainHooks{
			SetPowerGuard: func(gctx context.Context, onBattery bool) error {
				hookMu.Lock()
				powerGuardStates = append(powerGuardStates, onBattery)
				hookMu.Unlock()
				return bq.SetPowerGuard(gctx, onBattery)
			},
			HaltTurnIntake: func(context.Context, string) error {
				turnIntakeHalted.Store(true)
				return nil
			},
			HaltBuildIntake: func(context.Context, string) error {
				buildIntakeHalted.Store(true)
				return nil
			},
			HaltOutboxIntake: func(context.Context) error {
				outboxIntakeHalted.Store(true)
				return nil
			},
			ResumeIntake: func(context.Context) error {
				intakeResumed.Store(true)
				return nil
			},
			OnStatusChange: func(ps recovery.PowerStatus) {
				hookMu.Lock()
				statusChanges = append(statusChanges, ps.State)
				hookMu.Unlock()
			},
			OnDrainComplete: func(context.Context, recovery.DrainReport) {
				drainCompletions.Add(1)
			},
		},
	})
	if err != nil {
		t.Fatalf("NewUPSMonitor: %v", err)
	}

	agg := hubstatus.New(hubstatus.Options{
		UPS:    mon,
		OnDuty: onduty.NewHubStatusSource(odSvc, ""),
	})

	// Step 1: On mains -> on_mains, 0 alerts.
	ps, err := mon.Poll(ctx)
	if err != nil || ps.State != recovery.PowerStateOnMains || ps.BatteryPercent != 100 {
		t.Fatalf("mains poll = (%+v, %v), want on_mains 100%%", ps, err)
	}
	if det := agg.Details(ctx); det.Status.GetUps().GetState() != v1.UpsState_UPS_STATE_NORMAL {
		t.Fatalf("hubstatus on mains = %v, want UPS_STATE_NORMAL", det.Status.GetUps().GetState())
	}

	// Step 2: Transition to battery (65%, 20 min) -> on_battery + ups_on_battery critical alert to on-duty primary.
	fakeUPS.SetOnBattery(65, 20)
	ps, err = mon.Poll(ctx)
	if err != nil || ps.State != recovery.PowerStateOnBattery || ps.BatteryPercent != 65 || ps.RemainingMinutes != 20 {
		t.Fatalf("on_battery poll = (%+v, %v)", ps, err)
	}
	det := agg.Details(ctx)
	if det.Status.GetUps().GetState() != v1.UpsState_UPS_STATE_ON_BATTERY || !det.Status.GetUps().GetOnBattery() {
		t.Fatalf("hubstatus on battery = %+v", det.Status.GetUps())
	}
	if det.Strip.GetUpsState() != v1.UpsState_UPS_STATE_ON_BATTERY {
		t.Fatalf("P18 status strip UPS state = %v, want ON_BATTERY", det.Strip.GetUpsState())
	}
	hasOnBatteryDegraded := false
	for _, dr := range det.Status.GetDegraded() {
		if dr.GetKind() == v1.DegradedKind_DEGRADED_KIND_ON_BATTERY {
			hasOnBatteryDegraded = true
		}
	}
	if !hasOnBatteryDegraded {
		t.Fatalf("HubStatus degraded reasons missing DEGRADED_KIND_ON_BATTERY: %+v", det.Status.GetDegraded())
	}
	listedBatt, err := alertSvc.ListAlerts(ctx, "mem_primary", alerts.ListFilter{
		State: alerts.StateOpen,
		Kinds: []string{alerts.KindUPSOnBattery},
	})
	if err != nil || len(listedBatt.Alerts) != 1 {
		t.Fatalf("ups_on_battery alert = (%+v, %v), want 1 open alert", listedBatt, err)
	}
	if listedBatt.Alerts[0].Severity != alerts.SeverityCritical || listedBatt.Alerts[0].RoutedTo != "mem_primary" {
		t.Fatalf("ups_on_battery alert routing = (sev=%q, routed=%q), want (critical, mem_primary)",
			listedBatt.Alerts[0].Severity, listedBatt.Alerts[0].RoutedTo)
	}

	// Simulate `sfx_flush_ok` finishing its remote call 50ms into the drain flush window while `sfx_stuck_unc` stays stuck.
	go func() {
		time.Sleep(50 * time.Millisecond)
		_ = st.Tx(context.Background(), func(w *store.Writer) error {
			_, err := w.ExecContext(context.Background(), `UPDATE side_effect SET state = 'Confirmed', result = 'flushed_in_time' WHERE id = 'sfx_flush_ok'`)
			return err
		})
	}()

	// Step 3: Battery drops below 20% (16%, 4 min) -> critical `ups_shutdown_pending` + Clean Drain (< 60 s)!
	fakeUPS.SetOnBattery(16, 4)
	t0 := time.Now()
	ps, err = mon.Poll(ctx)
	elapsed := time.Since(t0)
	if err != nil {
		t.Fatalf("low-battery Poll/CleanDrain: %v", err)
	}
	if elapsed >= 60*time.Second {
		t.Fatalf("clean drain took %s, exceeds 60 s SLA", elapsed)
	}
	if ps.State != recovery.PowerStateDraining || !ps.Flushed || ps.LastDrainReport == nil {
		t.Fatalf("post-drain PowerStatus = %+v, want draining + Flushed=true + LastDrainReport", ps)
	}
	dr := ps.LastDrainReport
	if !turnIntakeHalted.Load() || !buildIntakeHalted.Load() || !outboxIntakeHalted.Load() || !dr.IntakeHalted {
		t.Fatalf("intake was not halted cleanly: turn=%v build=%v outbox=%v report=%+v",
			turnIntakeHalted.Load(), buildIntakeHalted.Load(), outboxIntakeHalted.Load(), dr)
	}
	if dr.OutboxExecutingRemaining != 0 {
		t.Fatalf("OutboxExecutingRemaining = %d, want 0", dr.OutboxExecutingRemaining)
	}
	if dr.OutboxFlushed != 1 || dr.OutboxMarkedUncertain != 1 {
		t.Fatalf("outbox flush breakdown = (flushed=%d, marked_uncertain=%d), want (1, 1)", dr.OutboxFlushed, dr.OutboxMarkedUncertain)
	}
	if !slices.Equal(dr.InterruptedTurns, []string{"trn_p514"}) {
		t.Fatalf("InterruptedTurns = %v, want [trn_p514]", dr.InterruptedTurns)
	}
	if !slices.Equal(dr.InterruptedJobs, []string{"job_p514"}) {
		t.Fatalf("InterruptedJobs = %v, want [job_p514]", dr.InterruptedJobs)
	}
	if dr.WALCheckpoint.Busy != 0 {
		t.Fatalf("WAL checkpoint busy = %d, want 0 (%+v)", dr.WALCheckpoint.Busy, dr.WALCheckpoint)
	}
	if !dr.AuditRecorded {
		t.Fatal("hub.power_drain audit row not recorded")
	}

	// Verify DB invariants: 0 Executing outbox rows, turn/job Interrupted with `power_loss_drain`,
	// signer session cleaned, 0 RAM disks & 0 temp keychains, audit chain verified!
	if err := st.Read(ctx, func(rd *store.Reader) error {
		var execCnt int
		if err := rd.QueryRowContext(ctx, `SELECT COUNT(*) FROM side_effect WHERE state = 'Executing'`).Scan(&execCnt); err != nil {
			return err
		}
		if execCnt != 0 {
			t.Errorf("SQLite Executing outbox count = %d, want 0", execCnt)
		}
		var tState, tReason string
		if err := rd.QueryRowContext(ctx, `SELECT state, end_reason FROM turn WHERE id = 'trn_p514'`).Scan(&tState, &tReason); err != nil {
			return err
		}
		if tState != "Interrupted" || tReason != recovery.EndReasonPowerLossDrain {
			t.Errorf("turn trn_p514 = (%q, %q), want (Interrupted, power_loss_drain)", tState, tReason)
		}
		var jState, jReason, jLog string
		if err := rd.QueryRowContext(ctx, `SELECT state, end_reason, COALESCE(log_blob,'') FROM build_job WHERE id = 'job_p514'`).Scan(&jState, &jReason, &jLog); err != nil {
			return err
		}
		if jState != "Interrupted" || jReason != recovery.EndReasonPowerLossDrain || jLog != "sha256:partial_p514" {
			t.Errorf("build_job job_p514 = (%q, %q, %q), want (Interrupted, power_loss_drain, sha256:partial_p514)", jState, jReason, jLog)
		}
		var auditCnt int
		if err := rd.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit WHERE action = 'hub.power_drain'`).Scan(&auditCnt); err != nil {
			return err
		}
		if auditCnt != 1 {
			t.Errorf("hub.power_drain audit rows = %d, want 1", auditCnt)
		}
		return nil
	}); err != nil {
		t.Fatalf("verify DB after drain: %v", err)
	}
	if remRAM, _ := ramMgr.ListMounted(ctx); len(remRAM) != 0 {
		t.Fatalf("leftover RAM disks after power drain: %+v", remRAM)
	}
	if remKC, _ := kcCleaner.ListStaleKeychains(ctx); len(remKC) != 0 {
		t.Fatalf("leftover temp keychains after power drain: %v", remKC)
	}
	if vrep, err := audit.Verify(ctx, st); err != nil || !vrep.OK || vrep.Mismatch != nil {
		t.Fatalf("audit.Verify after power drain: rep=%+v err=%v", vrep, err)
	}

	// Verify `ups_shutdown_pending` critical alert routed to on-duty primary `mem_primary`.
	listedShut, err := alertSvc.ListAlerts(ctx, "mem_primary", alerts.ListFilter{
		State: alerts.StateOpen,
		Kinds: []string{alerts.KindUPSShutdownPending},
	})
	if err != nil || len(listedShut.Alerts) != 1 {
		t.Fatalf("ups_shutdown_pending alert = (%+v, %v), want 1 open alert", listedShut, err)
	}
	if listedShut.Alerts[0].Severity != alerts.SeverityCritical || listedShut.Alerts[0].RoutedTo != "mem_primary" {
		t.Fatalf("ups_shutdown_pending routing = (sev=%q, routed=%q), want (critical, mem_primary)",
			listedShut.Alerts[0].Severity, listedShut.Alerts[0].RoutedTo)
	}

	// Repeated poll while still low battery (14%) must be idempotent (no second drain).
	fakeUPS.SetOnBattery(14, 3)
	if _, err := mon.Poll(ctx); err != nil {
		t.Fatalf("repeat low-battery poll: %v", err)
	}
	if drainCompletions.Load() != 1 {
		t.Fatalf("drainCompletions = %d, want 1 (idempotent)", drainCompletions.Load())
	}

	// Step 4: Return to mains (100%) -> alerts resolved by system, intake & power guard restored,
	// Interrupted thread STILL waits for Continue or Restart!
	fakeUPS.SetACPower(100)
	ps, err = mon.Poll(ctx)
	if err != nil || ps.State != recovery.PowerStateOnMains {
		t.Fatalf("mains return poll = (%+v, %v), want on_mains", ps, err)
	}
	if !intakeResumed.Load() {
		t.Fatal("intake was not resumed on return to mains")
	}
	openAfterMains, err := alertSvc.ListAlerts(ctx, "mem_primary", alerts.ListFilter{
		State: alerts.StateOpen,
		Kinds: []string{alerts.KindUPSOnBattery, alerts.KindUPSShutdownPending},
	})
	if err != nil || len(openAfterMains.Alerts) != 0 {
		t.Fatalf("UPS alerts still open after return to mains: %+v (err=%v)", openAfterMains, err)
	}
	resolvedAfterMains, err := alertSvc.ListAlerts(ctx, "mem_primary", alerts.ListFilter{
		State: alerts.StateResolved,
		Kinds: []string{alerts.KindUPSOnBattery, alerts.KindUPSShutdownPending},
	})
	if err != nil || len(resolvedAfterMains.Alerts) != 2 {
		t.Fatalf("expected 2 system-resolved UPS alerts, got %+v (err=%v)", resolvedAfterMains, err)
	}
	for _, a := range resolvedAfterMains.Alerts {
		if a.ResolvedBy != "system" {
			t.Errorf("alert %s resolved_by = %q, want system", a.Kind, a.ResolvedBy)
		}
	}

	// Interrupted thread must STILL remain Interrupted waiting for Continue or Restart.
	var thrStatus string
	_ = st.Read(ctx, func(rd *store.Reader) error {
		return rd.QueryRowContext(ctx, `SELECT status FROM thread WHERE id = 'thr_p514'`).Scan(&thrStatus)
	})
	if thrStatus != "Interrupted" {
		t.Fatalf("thread status after mains return = %q, want Interrupted (must wait for Continue/Restart)", thrStatus)
	}

	hookMu.Lock()
	gotGuard := append([]bool(nil), powerGuardStates...)
	hookMu.Unlock()
	if !slices.Equal(gotGuard, []bool{true, false}) {
		t.Fatalf("powerGuardStates = %v, want [true false]", gotGuard)
	}
}
