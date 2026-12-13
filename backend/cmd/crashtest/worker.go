package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/locks"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/signer"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

const readyPrefix = "READY_FOR_SIGKILL:"

type turnWorkerMeta struct {
	OldBootID   string `json:"old_boot_id"`
	ExecutorPID int    `json:"executor_pid"`
	ThreadID    string `json:"thread_id"`
	TurnID      string `json:"turn_id"`
	HealthyThr  string `json:"healthy_thread_id"`
	ConfirmedID string `json:"confirmed_id"`
	ExecutingID string `json:"executing_id"`
	PlannedID   string `json:"planned_id"`
}

type outboxWorkerMeta struct {
	OldBootID  string `json:"old_boot_id"`
	PushID     string `json:"push_id"`
	UploadID   string `json:"upload_id"`
	PlannedID  string `json:"planned_id"`
	PushTarget string `json:"push_target"`
	UpTarget   string `json:"upload_target"`
}

type buildWorkerMeta struct {
	OldBootID  string `json:"old_boot_id"`
	HubJobID   string `json:"hub_job_id"`
	NodeJobID  string `json:"node_job_id"`
	NodeID     string `json:"node_id"`
	SignJobID  string `json:"sign_job_id,omitempty"`
	UploadID   string `json:"upload_job_id,omitempty"`
	QueuedID   string `json:"queued_job_id,omitempty"`
	PartialLog string `json:"partial_log"`
}

type signerWorkerMeta struct {
	OldBootID    string `json:"old_boot_id"`
	JobID        string `json:"job_id"`
	RAMDiskMount string `json:"ramdisk_mount"`
	SecretFile   string `json:"secret_file"`
	KeychainPath string `json:"keychain_path"`
}

func runWorker(ctx context.Context, scenario, dir, httpURL string, stdout io.Writer) error {
	switch scenario {
	case "idle-executor":
		// Acts as a cross-platform orphan executor child process until terminated by Step 3 recovery.
		<-ctx.Done()
		return nil
	case "turn-mid-stream":
		return workerTurnMidStream(ctx, dir, stdout)
	case "outbox-executing":
		return workerOutboxExecuting(ctx, dir, httpURL, stdout)
	case "build-reconnect-reclaim":
		return workerBuildJobs(ctx, dir, false, stdout)
	case "build-reconnect-timeout":
		return workerBuildJobs(ctx, dir, true, stdout)
	case "signer-ramdisk-keychain":
		return workerSignerSession(ctx, dir, stdout)
	default:
		return fmt.Errorf("unknown worker scenario %q", scenario)
	}
}

func openScenarioStore(ctx context.Context, dir string) (*store.Store, error) {
	sizes, err := store.SizesForProfile(string(limits.Lean))
	if err != nil {
		return nil, err
	}
	return store.Open(ctx, store.Options{
		Path:      filepath.Join(dir, "db", "guild.db"),
		BackupDir: filepath.Join(dir, "backups"),
	}.WithSizes(sizes))
}

func seedBaseEntities(ctx context.Context, st *store.Store) error {
	nowMs := time.Now().UTC().UnixMilli()
	return st.Tx(ctx, func(w *store.Writer) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT OR IGNORE INTO organization (id, name, kind, created_at) VALUES ('org_ct', 'CrashTest Org', 'company', ?)`, []any{nowMs}},
			{`INSERT OR IGNORE INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_alice', 'ou_alice', 'Alice', 'en', 'active')`, nil},
			{`INSERT OR IGNORE INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_bob', 'ou_bob', 'Bob', 'en', 'active')`, nil},
			{`INSERT OR IGNORE INTO role_grant (member_id, role, scope, granted_by, at) VALUES ('mem_alice', 'super_admin', 'all', 'mem_alice', ?)`, []any{nowMs}},
			{`INSERT OR IGNORE INTO role_grant (member_id, role, scope, granted_by, at) VALUES ('mem_alice', 'member', 'all', 'mem_alice', ?)`, []any{nowMs}},
			{`INSERT OR IGNORE INTO role_grant (member_id, role, scope, granted_by, at) VALUES ('mem_bob', 'member', 'all', 'mem_alice', ?)`, []any{nowMs}},
			{`INSERT OR IGNORE INTO project (id, org_id, name, stage, created_at) VALUES ('prj_ct', 'org_ct', 'CrashApp', 'build', ?)`, []any{nowMs}},
			{`INSERT OR IGNORE INTO project_member (project_id, member_id) VALUES ('prj_ct', 'mem_alice')`, nil},
			{`INSERT OR IGNORE INTO project_member (project_id, member_id) VALUES ('prj_ct', 'mem_bob')`, nil},
			{`INSERT OR IGNORE INTO repository (id, project_id, remote_url, default_branch) VALUES ('repo_ct', 'prj_ct', 'https://example.invalid/repo.git', 'main')`, nil},
		}
		for _, s := range stmts {
			if _, err := w.ExecContext(ctx, s.q, s.args...); err != nil {
				return err
			}
		}
		return nil
	})
}

func emitReadyAndBlock(stdout io.Writer, meta any) error {
	raw, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(stdout, "%s%s\n", readyPrefix, string(raw)); err != nil {
		return err
	}
	if f, ok := stdout.(*os.File); ok {
		_ = f.Sync()
	}
	// Block forever until parent delivers SIGKILL (kill -9).
	select {}
}

func workerTurnMidStream(ctx context.Context, dir string, stdout io.Writer) error {
	st, err := openScenarioStore(ctx, dir)
	if err != nil {
		return err
	}
	if err := seedBaseEntities(ctx, st); err != nil {
		return err
	}
	alog, err := audit.Open(st, audit.Options{Dir: filepath.Join(dir, "audit")})
	if err != nil {
		return err
	}
	if _, err := alog.Append(ctx, audit.Entry{
		Actor:   "system",
		Action:  "hub.started",
		Target:  "boot_turn_prev",
		Details: map[string]any{"scenario": "turn-mid-stream"},
	}); err != nil {
		return err
	}

	// Spawn a real cross-platform child process simulating an active executor that survives SIGKILL of guildd.
	selfExe, err := os.Executable()
	if err != nil {
		return err
	}
	execCmd := exec.Command(selfExe, "--worker-scenario=idle-executor")
	if err := execCmd.Start(); err != nil {
		return fmt.Errorf("spawn fake executor: %w", err)
	}
	execPID := execCmd.Process.Pid

	oldBoot := "boot_turn_prev"
	lm, err := locks.New(st, oldBoot, locks.Options{})
	if err != nil {
		return err
	}
	if _, err := lm.Acquire(ctx, locks.BranchResource("repo_ct", "feat/crash"), locks.Holder{
		TurnID: "trn_crash_1",
		PID:    execPID,
	}); err != nil {
		return err
	}

	nowMs := time.Now().UTC().UnixMilli()
	if err := st.Tx(ctx, func(w *store.Writer) error {
		queries := []struct {
			q    string
			args []any
		}{
			{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, repository_id, branch, executor_session, created_at, updated_at)
			  VALUES ('thr_crash', 'prj_ct', 'shared', 'mem_alice', 'Crashed Thread', 'Running', 'repo_ct', 'feat/crash', 'sess_prev_abc', ?, ?)`, []any{nowMs, nowMs}},
			{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, created_at, updated_at)
			  VALUES ('thr_healthy', 'prj_ct', 'shared', 'mem_alice', 'Healthy Thread', 'Idle', ?, ?)`, []any{nowMs, nowMs}},
			{`INSERT INTO turn (id, thread_id, initiator_id, state, backend, boot_id, executor_pid, started_at)
			  VALUES ('trn_crash_1', 'thr_crash', 'mem_alice', 'Running', 'codex', ?, ?, ?)`, []any{oldBoot, execPID, nowMs}},
			// Original user prompt + a queued follow-up on the crashed thread (must stay HELD after recovery).
			{`INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, mode, state, text, turn_id, created_at)
			  VALUES ('msg_orig', 'thr_crash', 1, 'mem_alice', 'cm_orig', 'user', 'build', 'Sent', 'Deploy feature', 'trn_crash_1', ?)`, []any{nowMs}},
			{`INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, mode, state, text, created_at)
			  VALUES ('msg_held', 'thr_crash', 2, 'mem_alice', 'cm_held', 'user', 'build', 'Queued', 'Follow-up after crash', ?)`, []any{nowMs + 1}},
			// Queued message on an unrelated healthy thread (must NOT be held).
			{`INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, mode, state, text, created_at)
			  VALUES ('msg_free', 'thr_healthy', 1, 'mem_alice', 'cm_free', 'user', 'chat', 'Queued', 'Hello healthy thread', ?)`, []any{nowMs + 2}},
			// Three side effects on the crashed turn: Confirmed, Executing (-> Uncertain), Planned (untouched).
			{`INSERT INTO side_effect (id, origin_kind, origin_id, thread_id, initiator_id, kind, target, idem_key, state, attempts, result, created_at, updated_at)
			  VALUES ('sfx_conf_1', 'turn', 'trn_crash_1', 'thr_crash', 'mem_alice', 'git.push', 'repo_ct:feat/crash', 'idem_conf_1', 'Confirmed', 1, 'ok', ?, ?)`, []any{nowMs, nowMs}},
			{`INSERT INTO side_effect (id, origin_kind, origin_id, thread_id, initiator_id, kind, target, idem_key, state, attempts, created_at, updated_at)
			  VALUES ('sfx_exec_1', 'turn', 'trn_crash_1', 'thr_crash', 'mem_alice', 'feishu.message.post', 'chat:oc_team', 'idem_exec_1', 'Executing', 1, ?, ?)`, []any{nowMs + 1, nowMs + 1}},
			{`INSERT INTO side_effect (id, origin_kind, origin_id, thread_id, initiator_id, kind, target, idem_key, state, attempts, created_at, updated_at)
			  VALUES ('sfx_plan_1', 'turn', 'trn_crash_1', 'thr_crash', 'mem_alice', 'github.pr.open', 'repo_ct#1', 'idem_plan_1', 'Planned', 0, ?, ?)`, []any{nowMs + 2, nowMs + 2}},
		}
		for _, s := range queries {
			if _, err := w.ExecContext(ctx, s.q, s.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}

	return emitReadyAndBlock(stdout, turnWorkerMeta{
		OldBootID:   oldBoot,
		ExecutorPID: execPID,
		ThreadID:    "thr_crash",
		TurnID:      "trn_crash_1",
		HealthyThr:  "thr_healthy",
		ConfirmedID: "sfx_conf_1",
		ExecutingID: "sfx_exec_1",
		PlannedID:   "sfx_plan_1",
	})
}

func workerOutboxExecuting(ctx context.Context, dir, httpURL string, stdout io.Writer) error {
	st, err := openScenarioStore(ctx, dir)
	if err != nil {
		return err
	}
	if err := seedBaseEntities(ctx, st); err != nil {
		return err
	}
	nowMs := time.Now().UTC().UnixMilli()
	if err := st.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			INSERT INTO thread (id, project_id, visibility, creator_id, title, status, created_at, updated_at)
			VALUES ('thr_ob', 'prj_ct', 'shared', 'mem_alice', 'Outbox Crash', 'Running', ?, ?)`, nowMs, nowMs)
		return err
	}); err != nil {
		return err
	}

	var calls atomic.Int32
	bothCalled := make(chan struct{})
	reg := outbox.DefaultRegistry()
	blockingExec := outbox.ExecutorFunc(func(callCtx context.Context, er outbox.ExecRequest) (outbox.ExecResult, error) {
		req, err := http.NewRequestWithContext(callCtx, http.MethodPost, httpURL+"/side-effect", bytes.NewReader(er.Payload))
		if err != nil {
			return outbox.ExecResult{}, err
		}
		req.Header.Set("X-Idempotency-Key", er.SideEffect.IdemKey)
		req.Header.Set("X-Target", er.SideEffect.Target)
		req.Header.Set("X-SideEffect-ID", er.SideEffect.ID)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return outbox.ExecResult{}, err
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()

		if calls.Add(1) == 2 {
			close(bothCalled)
		}
		// Hang right between remote HTTP effect and SQLite Confirm until SIGKILL!
		<-callCtx.Done()
		return outbox.ExecResult{}, callCtx.Err()
	})
	for _, k := range []outbox.Kind{outbox.KindGitPush, outbox.KindStoreUploadAppStore} {
		if err := reg.RegisterExecutor(k, blockingExec); err != nil {
			return err
		}
	}

	eng, err := outbox.New(st, outbox.Config{
		Caps:     limits.For(limits.Standard, limits.DiskNormal),
		Registry: reg,
	})
	if err != nil {
		return err
	}

	planOne := func(pr outbox.PlanRequest) (outbox.SideEffect, error) {
		var se outbox.SideEffect
		err := st.Tx(ctx, func(w *store.Writer) error {
			var perr error
			se, perr = eng.Plan(ctx, w, pr)
			return perr
		})
		return se, err
	}

	if err := eng.Start(ctx); err != nil {
		return err
	}

	pushRow, err := planOne(outbox.PlanRequest{
		OriginKind:  "turn",
		OriginID:    "trn_ob",
		ThreadID:    "thr_ob",
		InitiatorID: "mem_alice",
		Kind:        outbox.KindGitPush,
		Target:      "repo:push-once",
		IdemKey:     "idem_ob_push",
		Payload:     []byte(`{"ref":"main"}`),
	})
	if err != nil {
		return err
	}
	upRow, err := planOne(outbox.PlanRequest{
		OriginKind:  "job",
		OriginID:    "job_up",
		ThreadID:    "thr_ob",
		InitiatorID: "mem_alice",
		Kind:        outbox.KindStoreUploadAppStore,
		Target:      "asc:app1:42",
		IdemKey:     "idem_ob_upload",
		Payload:     []byte(`{"build":42}`),
	})
	if err != nil {
		return err
	}

	select {
	case <-bothCalled:
	case <-time.After(10 * time.Second):
		return fmt.Errorf("timed out waiting for 2 remote HTTP calls (got %d)", calls.Load())
	}

	// Plan a follow-up intent on the SAME target while pushRow is Executing: strict per-target
	// serialization holds it in Planned before the crash and behind Uncertain after recovery.
	plannedRow, err := planOne(outbox.PlanRequest{
		OriginKind:  "turn",
		OriginID:    "trn_ob",
		ThreadID:    "thr_ob",
		InitiatorID: "mem_alice",
		Kind:        outbox.KindGitPush,
		Target:      "repo:push-once",
		IdemKey:     "idem_ob_planned",
		Payload:     []byte(`{"step":"planned"}`),
	})
	if err != nil {
		return err
	}

	return emitReadyAndBlock(stdout, outboxWorkerMeta{
		OldBootID:  "boot_ob_prev",
		PushID:     pushRow.ID,
		UploadID:   upRow.ID,
		PlannedID:  plannedRow.ID,
		PushTarget: pushRow.Target,
		UpTarget:   upRow.Target,
	})
}

func workerBuildJobs(ctx context.Context, dir string, includeSigningAndQueued bool, stdout io.Writer) error {
	st, err := openScenarioStore(ctx, dir)
	if err != nil {
		return err
	}
	if err := seedBaseEntities(ctx, st); err != nil {
		return err
	}
	nowMs := time.Now().UTC().UnixMilli()
	meta := buildWorkerMeta{
		OldBootID:  "boot_bld_prev",
		HubJobID:   "job_hub_compile",
		NodeJobID:  "job_node_test",
		NodeID:     "nod_mac_1",
		PartialLog: "sha256:partial_build_log_blob",
	}

	if err := st.Tx(ctx, func(w *store.Writer) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT INTO build_nodes (id, name, owner_member_id, os, capabilities_json, trusted_signing, state, boot_id, created_at)
			  VALUES (?, 'Mac Build Node', 'mem_alice', 'macos', '["xcode","sim:ios"]', 0, 'online', ?, ?)`,
				[]any{meta.NodeID, meta.OldBootID, nowMs}},
			{`INSERT INTO build_job (id, kind, project_id, initiator_id, priority, state, enqueued_at, started_at, cmd, timeout_s, route, resource_class, log_blob)
			  VALUES (?, 'compile', 'prj_ct', 'mem_alice', 'P1', 'Running', ?, ?, 'go build ./...', 600, 'hub', 'standard', ?)`,
				[]any{meta.HubJobID, nowMs, nowMs, meta.PartialLog}},
			{`INSERT INTO build_job (id, kind, project_id, initiator_id, priority, state, enqueued_at, started_at, cmd, timeout_s, route, node_id, resource_class, log_blob)
			  VALUES (?, 'test', 'prj_ct', 'mem_alice', 'P1', 'Running', ?, ?, 'xcodebuild test', 900, ?, ?, 'heavy', ?)`,
				[]any{meta.NodeJobID, nowMs + 1, nowMs + 1, "node:" + meta.NodeID, meta.NodeID, meta.PartialLog}},
		}
		if includeSigningAndQueued {
			meta.SignJobID = "job_sign_release"
			meta.UploadID = "job_store_upload"
			meta.QueuedID = "job_queued_safe"
			stmts = append(stmts,
				struct {
					q    string
					args []any
				}{`INSERT INTO build_job (id, kind, project_id, initiator_id, priority, state, enqueued_at, started_at, cmd, timeout_s, route, resource_class, needs_signing, log_blob)
				   VALUES (?, 'release', 'prj_ct', 'mem_alice', 'P0', 'Running', ?, ?, 'archive-and-sign', 1200, 'hub', 'heavy', 1, ?)`,
					[]any{meta.SignJobID, nowMs + 2, nowMs + 2, meta.PartialLog}},
				struct {
					q    string
					args []any
				}{`INSERT INTO build_job (id, kind, project_id, initiator_id, priority, state, enqueued_at, started_at, cmd, timeout_s, route, resource_class, log_blob)
				   VALUES (?, 'upload', 'prj_ct', 'mem_alice', 'P0', 'Preparing', ?, ?, 'asc-upload', 1200, 'hub', 'light', ?)`,
					[]any{meta.UploadID, nowMs + 3, nowMs + 3, meta.PartialLog}},
				struct {
					q    string
					args []any
				}{`INSERT INTO build_job (id, kind, project_id, initiator_id, priority, state, enqueued_at, cmd, timeout_s, route, resource_class)
				   VALUES (?, 'compile', 'prj_ct', 'mem_alice', 'P2', 'Queued', ?, 'go test ./...', 300, 'hub', 'light')`,
					[]any{meta.QueuedID, nowMs + 4}},
			)
		}
		for _, s := range stmts {
			if _, err := w.ExecContext(ctx, s.q, s.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}

	return emitReadyAndBlock(stdout, meta)
}

func workerSignerSession(ctx context.Context, dir string, stdout io.Writer) error {
	st, err := openScenarioStore(ctx, dir)
	if err != nil {
		return err
	}
	if err := seedBaseEntities(ctx, st); err != nil {
		return err
	}

	jobID := "job_sign_crash_1"
	nowMs := time.Now().UTC().UnixMilli()
	if err := st.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `
			INSERT INTO build_job (id, kind, project_id, initiator_id, priority, state, enqueued_at, started_at, cmd, timeout_s, route, resource_class, needs_signing)
			VALUES (?, 'release', 'prj_ct', 'mem_alice', 'P0', 'Running', ?, ?, 'codesign', 600, 'hub', 'heavy', 1)`,
			jobID, nowMs, nowMs); err != nil {
			return err
		}
		_, err := w.ExecContext(ctx, `
			INSERT INTO signing_session (job_id, node_id, state, opened_at)
			VALUES (?, NULL, 'ready', ?)`, jobID, nowMs)
		return err
	}); err != nil {
		return err
	}

	// Mount ephemeral RAM disk and plant a fake decrypted cert + fake temp keychain file.
	ramRoot := filepath.Join(dir, "ramdisks")
	stateDir := filepath.Join(dir, "signer-state")
	homeDir := filepath.Join(dir, "signer-home")

	ramMgr, err := signer.NewEphemeralRAMDiskManager(ramRoot)
	if err != nil {
		return err
	}
	mounted, err := ramMgr.Create(ctx, jobID, signer.DefaultRAMDiskSectors)
	if err != nil {
		return err
	}
	secretFile := filepath.Join(mounted.MountPoint, "dist-cert.p12")
	if err := os.WriteFile(secretFile, []byte("FAKE-EPHEMERAL-SIGNING-MATERIAL-NOT-REAL"), 0o600); err != nil {
		return err
	}

	kcPath := signer.TempKeychainPath(homeDir, jobID)
	if err := os.MkdirAll(filepath.Dir(kcPath), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(kcPath, []byte("FAKE-TEMP-KEYCHAIN-DB"), 0o600); err != nil {
		return err
	}

	localStore, err := signer.NewLocalSessionStore(stateDir)
	if err != nil {
		return err
	}
	if err := localStore.Save(signer.LocalSessionRecord{
		JobID:        jobID,
		AppKey:       "crashapp",
		Kind:         "release",
		InitiatorID:  "mem_alice",
		RAMDevice:    mounted.Device,
		VolumeName:   mounted.VolumeName,
		MountPoint:   mounted.MountPoint,
		KeychainPath: kcPath,
		OpenedAt:     nowMs,
	}); err != nil {
		return err
	}

	return emitReadyAndBlock(stdout, signerWorkerMeta{
		OldBootID:    "boot_sign_prev",
		JobID:        jobID,
		RAMDiskMount: mounted.MountPoint,
		SecretFile:   secretFile,
		KeychainPath: kcPath,
	})
}
