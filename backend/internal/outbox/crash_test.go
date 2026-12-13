package outbox_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/locks"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/recovery"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

const crashHelperEnv = "GUILDHALL_OUTBOX_CRASH_HELPER"

type crashMeta struct {
	CheckID   string `json:"check_id"`
	RerunID   string `json:"rerun_id"`
	DiscardID string `json:"discard_id"`
	NoticeID  string `json:"notice_id"`
	PlannedID string `json:"planned_id"`
	ThreadID  string `json:"thread_id"`
}

func TestMain(m *testing.M) {
	if os.Getenv(crashHelperEnv) == "1" {
		if err := runCrashSubprocessHelper(); err != nil {
			fmt.Fprintf(os.Stderr, "crash helper error: %v\n", err)
			os.Exit(2)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// runCrashSubprocessHelper runs inside the child OS process spawned by
// TestWP109Acceptance_Kill9CrashRecoveryAndResolution. It opens the real SQLite WAL store, starts
// a 4-worker outbox pool, plans 4 executing intents (including a v5 store upload, a devinfo PR, a
// Feishu chat message, and a V6 notice=1 alert card) plus 1 ManualDispatch Planned intent, calls
// the parent's real httptest.Server once for each executing intent, prints READY_FOR_SIGKILL, and
// blocks BEFORE Confirm so the parent kills it with SIGKILL (kill -9).
func runCrashSubprocessHelper() error {
	ctx := context.Background()
	dbPath := os.Getenv("OUTBOX_DB_PATH")
	remoteURL := os.Getenv("OUTBOX_REMOTE_URL")
	if dbPath == "" || remoteURL == "" {
		return fmt.Errorf("missing OUTBOX_DB_PATH or OUTBOX_REMOTE_URL")
	}

	sizes, err := store.SizesForProfile("lean")
	if err != nil {
		return fmt.Errorf("SizesForProfile: %w", err)
	}
	st, err := store.Open(ctx, store.Options{
		Path:        dbPath,
		BatchWindow: 2 * time.Millisecond,
	}.WithSizes(sizes))
	if err != nil {
		return fmt.Errorf("child store.Open: %w", err)
	}
	// Intentionally leave store open: parent kills this process with SIGKILL (kill -9).

	client := &http.Client{Timeout: 5 * time.Second}
	var calledCount atomic.Int32
	allCalled := make(chan struct{})
	var closeOnce sync.Once

	reg := outbox.DefaultRegistry()
	execFn := outbox.ExecutorFunc(func(ctx context.Context, req outbox.ExecRequest) (outbox.ExecResult, error) {
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, remoteURL+"/effect", bytes.NewReader(req.Payload))
		if err != nil {
			return outbox.ExecResult{}, err
		}
		httpReq.Header.Set("Content-Type", "application/json")
		httpReq.Header.Set("Idempotency-Key", req.IdempotencyKey)
		httpReq.Header.Set("X-Side-Effect-ID", req.SideEffect.ID)
		httpReq.Header.Set("X-Side-Effect-Target", req.SideEffect.Target)
		resp, err := client.Do(httpReq)
		if err != nil {
			return outbox.ExecResult{}, err
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return outbox.ExecResult{}, &outbox.HTTPStatusError{StatusCode: resp.StatusCode}
		}

		// Remote effect HAS SUCCEEDED and SQLite row is durably in state Executing.
		// Signal parent once all 4 executing workers have hit the remote, then block BEFORE Confirm.
		if calledCount.Add(1) == 4 {
			closeOnce.Do(func() { close(allCalled) })
		}
		<-ctx.Done()
		return outbox.ExecResult{}, ctx.Err()
	})
	for _, k := range []outbox.Kind{
		outbox.KindStoreUploadAppStore,
		outbox.KindDevinfoPROpen,
		outbox.KindFeishuMessagePost,
	} {
		if err := reg.RegisterExecutor(k, execFn); err != nil {
			return fmt.Errorf("RegisterExecutor(%s): %w", k, err)
		}
	}

	eng, err := outbox.New(st, outbox.Config{
		Caps:     limits.For(limits.Standard, limits.DiskNormal), // 4 workers for 4 simultaneous in-flight intents
		Registry: reg,
	})
	if err != nil {
		return fmt.Errorf("outbox.New: %w", err)
	}
	if err := eng.Start(ctx); err != nil {
		return fmt.Errorf("Start: %w", err)
	}

	threadID := "thr_01CRASHACCEPT"
	meta := crashMeta{ThreadID: threadID}

	plan := func(req outbox.PlanRequest) (string, error) {
		var se outbox.SideEffect
		if err := st.Tx(ctx, func(w *store.Writer) error {
			var perr error
			se, perr = eng.Plan(ctx, w, req)
			return perr
		}); err != nil {
			return "", err
		}
		return se.ID, nil
	}

	if meta.CheckID, err = plan(outbox.PlanRequest{
		Kind:        outbox.KindStoreUploadAppStore,
		Target:      "asc:app_ios:901",
		OriginKind:  "build_job",
		OriginID:    "job_crash_1",
		ThreadID:    threadID,
		InitiatorID: "mem_alice",
		Payload:     []byte(`{"build":901,"channel":"appstore"}`),
	}); err != nil {
		return err
	}
	if meta.RerunID, err = plan(outbox.PlanRequest{
		Kind:        outbox.KindDevinfoPROpen,
		Target:      "devinfo:CodeByVoid/guild-devinfo:proposal/crash",
		OriginKind:  "turn",
		OriginID:    "trn_crash_1",
		ThreadID:    threadID,
		InitiatorID: "mem_alice",
		Payload:     []byte(`{"branch":"proposal/crash"}`),
	}); err != nil {
		return err
	}
	if meta.DiscardID, err = plan(outbox.PlanRequest{
		Kind:        outbox.KindFeishuMessagePost,
		Target:      "chat:oc_crash_discard",
		OriginKind:  "turn",
		OriginID:    "trn_crash_1",
		ThreadID:    threadID,
		InitiatorID: "mem_alice",
		Payload:     []byte(`{"text":"status update"}`),
	}); err != nil {
		return err
	}
	if meta.NoticeID, err = plan(outbox.PlanRequest{
		Kind:        outbox.KindFeishuMessagePost,
		Target:      "user:ou_oncall",
		OriginKind:  "alert",
		OriginID:    "alr_crash_1",
		InitiatorID: "system",
		Notice:      true,
		Payload:     []byte(`{"notice":1,"alert":"disk_85"}`),
	}); err != nil {
		return err
	}
	// Fifth row stays Planned in SQLite across the crash (simulating a Planned intent of an interrupted turn).
	if meta.PlannedID, err = plan(outbox.PlanRequest{
		Kind:           outbox.KindFeishuMessagePost,
		Target:         "chat:oc_crash_planned",
		OriginKind:     "turn",
		OriginID:       "trn_crash_1",
		ThreadID:       threadID,
		InitiatorID:    "mem_alice",
		Payload:        []byte(`{"text":"must stay planned after restart"}`),
		ManualDispatch: true,
	}); err != nil {
		return err
	}

	select {
	case <-allCalled:
	case <-time.After(10 * time.Second):
		return fmt.Errorf("timed out waiting for 4 remote calls (got %d)", calledCount.Load())
	}

	rawMeta, _ := json.Marshal(meta)
	if _, err := fmt.Fprintf(os.Stdout, "READY_FOR_SIGKILL:%s\n", string(rawMeta)); err != nil {
		return err
	}
	_ = os.Stdout.Sync()

	// Block forever until parent sends SIGKILL (kill -9).
	select {}
}

// TestWP109Acceptance_Kill9CrashRecoveryAndResolution proves WP-109 Acceptance end-to-end:
//  1. A real OS subprocess plans intents, commits Executing, calls a real HTTP fake remote once,
//     and is killed with SIGKILL (kill -9) between Executing and Confirm.
//  2. Restarting against the same SQLite database with recovery.Runner (StepOutboxUncertain)
//     and an active outbox worker pool leaves every crashed Executing row Uncertain, leaves
//     pre-crash Planned rows untouched, and calls the remote fake EXACTLY ONCE (never auto-replayed).
//  3. Read-only CheckSideEffect inspects the remote without changing state.
//  4. All 3 human resolutions (CheckAndMarkDone, RunAgain, Discard) succeed, unblock per-target
//     queues, use a fresh idempotency key on RunAgain, and pass hash-chained audit verification.
//  5. [V6] An Uncertain notice=1 alert card does not block a later alert card to the same member
//     after recovery and is never re-sent automatically.
func TestWP109Acceptance_Kill9CrashRecoveryAndResolution(t *testing.T) {
	ctx := context.Background()

	type remoteCall struct {
		IdemKey string
		Target  string
		ID      string
		Body    string
	}
	var (
		remoteMu      sync.Mutex
		calls         []remoteCall
		callsByTarget = make(map[string]int)
		idemSeen      = make(map[string]bool)
		checkCalls    atomic.Int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/effect":
			body, _ := io.ReadAll(r.Body)
			idem := r.Header.Get("Idempotency-Key")
			target := r.Header.Get("X-Side-Effect-Target")
			id := r.Header.Get("X-Side-Effect-ID")
			remoteMu.Lock()
			calls = append(calls, remoteCall{IdemKey: idem, Target: target, ID: id, Body: string(body)})
			callsByTarget[target]++
			idemSeen[idem] = true
			remoteMu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		case r.Method == http.MethodGet && r.URL.Path == "/check":
			checkCalls.Add(1)
			idem := r.URL.Query().Get("idem")
			remoteMu.Lock()
			found := idemSeen[idem]
			remoteMu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"found": found})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "guild.db")

	// Launch real OS subprocess entering TestMain helper mode (no skipped tests).
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(),
		crashHelperEnv+"=1",
		"OUTBOX_DB_PATH="+dbPath,
		"OUTBOX_REMOTE_URL="+srv.URL,
	)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	var stderrBuf syncBuffer
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		t.Fatalf("start crash subprocess: %v", err)
	}

	readyCh := make(chan crashMeta, 1)
	readErrCh := make(chan error, 1)
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			line := sc.Text()
			if raw, ok := strings.CutPrefix(line, "READY_FOR_SIGKILL:"); ok {
				var m crashMeta
				if err := json.Unmarshal([]byte(raw), &m); err != nil {
					readErrCh <- fmt.Errorf("parse crashMeta: %w", err)
					return
				}
				readyCh <- m
				return
			}
		}
		if err := sc.Err(); err != nil {
			readErrCh <- err
			return
		}
		readErrCh <- fmt.Errorf("subprocess exited before READY_FOR_SIGKILL (stderr: %s)", stderrBuf.String())
	}()

	var meta crashMeta
	select {
	case meta = <-readyCh:
	case err := <-readErrCh:
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("subprocess failed: %v", err)
	case <-time.After(15 * time.Second):
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("timed out waiting for subprocess READY_FOR_SIGKILL (stderr: %s)", stderrBuf.String())
	}

	// Send real SIGKILL (kill -9) between Executing and Confirm!
	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("SIGKILL subprocess: %v", err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatalf("expected non-zero exit after SIGKILL")
	}

	// Verify remote fake was called exactly once per executing intent before the crash.
	remoteMu.Lock()
	preCrashCalls := len(calls)
	remoteMu.Unlock()
	if preCrashCalls != 4 {
		t.Fatalf("pre-crash remote calls = %d, want 4", preCrashCalls)
	}

	// --- Restart hub against the EXACT SAME SQLite DB ---
	sizes, err := store.SizesForProfile("lean")
	if err != nil {
		t.Fatalf("restarted SizesForProfile: %v", err)
	}
	st, err := store.Open(ctx, store.Options{
		Path:        dbPath,
		BatchWindow: 2 * time.Millisecond,
	}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("restarted store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	auditDir := filepath.Join(tmpDir, "audit")
	alog, err := audit.Open(st, audit.Options{Dir: auditDir, SegmentFsync: -1})
	if err != nil {
		t.Fatalf("audit.Open: %v", err)
	}
	defer func() { _ = alog.Close() }()

	lm, err := locks.New(st, "boot_restarted", locks.Options{})
	if err != nil {
		t.Fatalf("locks.New: %v", err)
	}

	httpClient := &http.Client{Timeout: 5 * time.Second}
	reg := outbox.DefaultRegistry()
	restartedExec := outbox.ExecutorFunc(func(ctx context.Context, req outbox.ExecRequest) (outbox.ExecResult, error) {
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/effect", bytes.NewReader(req.Payload))
		if err != nil {
			return outbox.ExecResult{}, err
		}
		httpReq.Header.Set("Idempotency-Key", req.IdempotencyKey)
		httpReq.Header.Set("X-Side-Effect-ID", req.SideEffect.ID)
		httpReq.Header.Set("X-Side-Effect-Target", req.SideEffect.Target)
		resp, err := httpClient.Do(httpReq)
		if err != nil {
			return outbox.ExecResult{}, err
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return outbox.ExecResult{}, &outbox.HTTPStatusError{StatusCode: resp.StatusCode}
		}
		return outbox.ExecResult{Summary: "restarted-confirmed:" + req.SideEffect.ID}, nil
	})
	restartedChecker := outbox.CheckerFunc(func(ctx context.Context, req outbox.ExecRequest) (outbox.CheckResult, error) {
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/check?idem="+req.IdempotencyKey, nil)
		if err != nil {
			return outbox.CheckResult{}, err
		}
		resp, err := httpClient.Do(httpReq)
		if err != nil {
			return outbox.CheckResult{}, err
		}
		defer func() { _ = resp.Body.Close() }()
		var body struct {
			Found bool `json:"found"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			return outbox.CheckResult{}, err
		}
		summary := "not found on remote"
		if body.Found {
			summary = "found on remote (build 901 confirmed)"
		}
		return outbox.CheckResult{Found: body.Found, Summary: summary}, nil
	})
	for _, k := range []outbox.Kind{
		outbox.KindStoreUploadAppStore,
		outbox.KindDevinfoPROpen,
		outbox.KindFeishuMessagePost,
	} {
		if err := reg.RegisterExecutor(k, restartedExec); err != nil {
			t.Fatalf("RegisterExecutor(%s): %v", k, err)
		}
	}
	if err := reg.RegisterChecker(outbox.KindStoreUploadAppStore, restartedChecker); err != nil {
		t.Fatalf("RegisterChecker: %v", err)
	}

	eng, err := outbox.New(st, outbox.Config{
		Caps:     limits.For(limits.Lean, limits.DiskNormal),
		Registry: reg,
		Audit:    outbox.NewAuditSink(alog),
	})
	if err != nil {
		t.Fatalf("restarted outbox.New: %v", err)
	}

	// Run real recovery.Runner with outbox.RecoveryStep() registered at StepOutboxUncertain!
	runner, err := recovery.NewRunner(recovery.Config{
		BootID: "boot_restarted",
		Store:  st,
		Locks:  lm,
	})
	if err != nil {
		t.Fatalf("recovery.NewRunner: %v", err)
	}
	if err := runner.Register(eng.RecoveryStep()); err != nil {
		t.Fatalf("runner.Register(StepOutboxUncertain): %v", err)
	}
	report, err := runner.Run(ctx)
	if err != nil {
		t.Fatalf("recovery.Run: %v", err)
	}

	// (a) Verify all 4 crashed Executing rows became Uncertain and pre-crash Planned row stayed Planned.
	if report.UncertainSideEffects != 4 {
		t.Fatalf("report.UncertainSideEffects = %d, want 4", report.UncertainSideEffects)
	}
	for _, id := range []string{meta.CheckID, meta.RerunID, meta.DiscardID, meta.NoticeID} {
		se, err := eng.Get(ctx, id)
		if err != nil {
			t.Fatalf("Get(%s): %v", id, err)
		}
		if se.State != outbox.StateUncertain || se.Attempts != 1 {
			t.Fatalf("recovered row %s = {state=%s, attempts=%d}, want {Uncertain, 1}", id, se.State, se.Attempts)
		}
	}
	plannedAfter, err := eng.Get(ctx, meta.PlannedID)
	if err != nil || plannedAfter.State != outbox.StatePlanned {
		t.Fatalf("pre-crash Planned row = %+v (err=%v), want Planned", plannedAfter, err)
	}

	// Start the restarted worker pool and prove ZERO automatic replay happens!
	if err := eng.Start(ctx); err != nil {
		t.Fatalf("restarted Start: %v", err)
	}
	defer eng.Stop()

	// Plan a follow-up non-notice intent on the SAME target as meta.CheckID -> MUST WAIT while Uncertain.
	followUp := planTx(t, st, eng, outbox.PlanRequest{
		Kind:     outbox.KindStoreUploadAppStore,
		Target:   "asc:app_ios:901",
		OriginID: "job_after_restart",
		Payload:  []byte(`{"build":901,"followup":true}`),
	})

	// Plan a NEW V6 notice=1 alert card to user:ou_oncall -> MUST NOT be blocked by crashed meta.NoticeID!
	nextNotice := planTx(t, st, eng, outbox.PlanRequest{
		Kind:     outbox.KindFeishuMessagePost,
		Target:   "user:ou_oncall",
		OriginID: "alr_after_restart",
		Notice:   true,
		Payload:  []byte(`{"notice":1,"alert":"watchdog_restart"}`),
	})
	waitForState(t, eng, nextNotice.ID, outbox.StateConfirmed, 3*time.Second)

	time.Sleep(150 * time.Millisecond)

	// (b) Assert each crashed intent was called EXACTLY ONCE (0 auto-replays, follow-up still blocked,
	// nextNotice ran without unblocking or replaying crashed meta.NoticeID).
	remoteMu.Lock()
	afterRestartCalls := len(calls)
	ascCalls := callsByTarget["asc:app_ios:901"]
	devinfoCalls := callsByTarget["devinfo:CodeByVoid/guild-devinfo:proposal/crash"]
	feishuCalls := callsByTarget["chat:oc_crash_discard"]
	noticeCalls := callsByTarget["user:ou_oncall"]
	plannedCalls := callsByTarget["chat:oc_crash_planned"]
	remoteMu.Unlock()

	if afterRestartCalls != 5 || ascCalls != 1 || devinfoCalls != 1 || feishuCalls != 1 || noticeCalls != 2 || plannedCalls != 0 {
		t.Fatalf("remote counts after restart = total:%d asc:%d devinfo:%d feishu:%d notice:%d planned:%d; want 5, 1, 1, 1, 2, 0",
			afterRestartCalls, ascCalls, devinfoCalls, feishuCalls, noticeCalls, plannedCalls)
	}
	gotFollowUp, err := eng.Get(ctx, followUp.ID)
	if err != nil || gotFollowUp.State != outbox.StatePlanned {
		t.Fatalf("followUp state while target blocked = %s, want Planned", gotFollowUp.State)
	}
	stillUncNotice, err := eng.Get(ctx, meta.NoticeID)
	if err != nil || stillUncNotice.State != outbox.StateUncertain {
		t.Fatalf("crashed notice state = %s, want Uncertain (never auto-replayed)", stillUncNotice.State)
	}

	// (c1) Read-only CheckSideEffect inspects remote without mutating state.
	cr, err := eng.CheckSideEffect(ctx, meta.CheckID)
	if err != nil {
		t.Fatalf("CheckSideEffect: %v", err)
	}
	if !cr.Found || checkCalls.Load() != 1 {
		t.Fatalf("CheckSideEffect = %+v, checkCalls = %d", cr, checkCalls.Load())
	}
	stillUnc, err := eng.Get(ctx, meta.CheckID)
	if err != nil || stillUnc.State != outbox.StateUncertain {
		t.Fatalf("CheckSideEffect mutated state to %s", stillUnc.State)
	}

	// (c2) Resolve #1: CheckAndMarkDone -> Confirmed + unblocks followUp!
	resCheck, err := eng.ResolveSideEffect(ctx, meta.CheckID, outbox.ActionCheckAndMarkDone, "mem_rm", "confirmed in ASC")
	if err != nil {
		t.Fatalf("ResolveSideEffect(CheckAndMarkDone): %v", err)
	}
	if resCheck.SideEffect.State != outbox.StateConfirmed || resCheck.SideEffect.ResolvedBy != "mem_rm" {
		t.Fatalf("resCheck = %+v", resCheck.SideEffect)
	}
	if resCheck.Check == nil || !resCheck.Check.Found {
		t.Fatalf("resCheck.Check = %+v, want Found=true", resCheck.Check)
	}
	waitForState(t, eng, followUp.ID, outbox.StateConfirmed, 3*time.Second)

	// (c3) Resolve #2: RunAgain -> old row Discarded, new Planned row with fresh idem_key dispatched and Confirmed!
	oldRerun, _ := eng.Get(ctx, meta.RerunID)
	resRerun, err := eng.ResolveSideEffect(ctx, meta.RerunID, outbox.ActionRunAgain, "mem_bob", "PR not found, re-open")
	if err != nil {
		t.Fatalf("ResolveSideEffect(RunAgain): %v", err)
	}
	if resRerun.SideEffect.State != outbox.StateDiscarded || resRerun.Retry == nil {
		t.Fatalf("resRerun = %+v", resRerun)
	}
	if resRerun.Retry.IdemKey == oldRerun.IdemKey || resRerun.Retry.RetryOf != meta.RerunID {
		t.Fatalf("retry metadata invalid: retry=%+v old=%+v", resRerun.Retry, oldRerun)
	}
	waitForState(t, eng, resRerun.Retry.ID, outbox.StateConfirmed, 3*time.Second)

	// (c4) Resolve #3: Discard -> Discarded, remote NOT called again!
	resDiscard, err := eng.ResolveSideEffect(ctx, meta.DiscardID, outbox.ActionDiscard, "mem_alice", "superseded")
	if err != nil {
		t.Fatalf("ResolveSideEffect(Discard): %v", err)
	}
	if resDiscard.SideEffect.State != outbox.StateDiscarded || resDiscard.SideEffect.ResolvedBy != "mem_alice" {
		t.Fatalf("resDiscard = %+v", resDiscard.SideEffect)
	}

	// Verify exact final remote call counts:
	//   asc:app_ios:901 = 2 (1 crashed + 1 unblocked followUp; crashed row NEVER replayed)
	//   devinfo = 2 (1 crashed + 1 explicit human RunAgain with NEW idempotency key)
	//   chat:oc_crash_discard = 1 (1 crashed + 0 after Discard)
	//   user:ou_oncall = 2 (1 crashed notice + 1 new unblocked notice; crashed notice NEVER replayed)
	//   chat:oc_crash_planned = 0 (pre-crash Planned row NEVER auto-executed)
	remoteMu.Lock()
	finalTotal := len(calls)
	finalAsc := callsByTarget["asc:app_ios:901"]
	finalDevinfo := callsByTarget["devinfo:CodeByVoid/guild-devinfo:proposal/crash"]
	finalDiscard := callsByTarget["chat:oc_crash_discard"]
	finalNotice := callsByTarget["user:ou_oncall"]
	finalPlanned := callsByTarget["chat:oc_crash_planned"]
	rerunRetryCalled := idemSeen[resRerun.Retry.IdemKey]
	remoteMu.Unlock()

	if finalTotal != 7 || finalAsc != 2 || finalDevinfo != 2 || finalDiscard != 1 || finalNotice != 2 || finalPlanned != 0 || !rerunRetryCalled {
		t.Fatalf("final remote counts = total:%d asc:%d devinfo:%d discard:%d notice:%d planned:%d rerunKeySeen:%v",
			finalTotal, finalAsc, finalDevinfo, finalDiscard, finalNotice, finalPlanned, rerunRetryCalled)
	}

	// Verify hash-chained audit log contains recovery + all resolutions + confirmations cleanly.
	if err := alog.Sync(); err != nil {
		t.Fatalf("audit.Sync: %v", err)
	}
	vr, err := audit.VerifyFull(ctx, st, audit.VerifyOptions{AuditDir: auditDir, RequireSegments: true})
	if err != nil || !vr.OK {
		t.Fatalf("audit.VerifyFull = (%+v, %v)", vr, err)
	}
	// Expected audit records:
	// 4 recovery outbox.uncertain + 3 outbox.resolved + 3 outbox.confirmed (nextNotice, followUp, rerun retry) = 10.
	if vr.Checked != 10 {
		t.Fatalf("audit record count = %d, want 10", vr.Checked)
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}
