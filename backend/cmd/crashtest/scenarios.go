package main

import (
	"bufio"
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
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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
	"github.com/CodeByVoid/guildhall/backend/internal/signer"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

type scenarioDef struct {
	name string
	run  func(ctx context.Context, exe, dir string, opts Options) (string, error)
}

var allScenarios = []scenarioDef{
	{name: "turn-mid-stream", run: runTurnMidStreamScenario},
	{name: "outbox-executing", run: runOutboxExecutingScenario},
	{name: "build-reconnect-reclaim", run: runBuildReconnectReclaimScenario},
	{name: "build-reconnect-timeout", run: runBuildReconnectTimeoutScenario},
	{name: "signer-ramdisk-keychain", run: runSignerRAMDiskKeychainScenario},
	{name: "ups-clean-drain", run: runUPSCleanDrainScenario},
}

// ExecuteSuite runs the requested scenario(s) and returns the structured SuiteReport.
func ExecuteSuite(ctx context.Context, exe string, opts Options, logOut io.Writer) (SuiteReport, error) {
	selected, err := selectScenarios(opts.Scenario)
	if err != nil {
		return SuiteReport{}, err
	}

	rootDir := opts.WorkDir
	createdRoot := false
	if strings.TrimSpace(rootDir) == "" {
		rootDir, err = os.MkdirTemp("", "guildhall-crashtest-*")
		if err != nil {
			return SuiteReport{}, fmt.Errorf("create temp root: %w", err)
		}
		createdRoot = true
	} else if err := os.MkdirAll(rootDir, 0o700); err != nil {
		return SuiteReport{}, fmt.Errorf("create work dir %s: %w", rootDir, err)
	}
	if createdRoot && !opts.KeepWorkDir {
		defer func() {
			_ = removeTreeSafely(os.TempDir(), rootDir)
		}()
	}

	report := SuiteReport{
		Passed:  true,
		Total:   len(selected),
		Results: make([]ScenarioResult, 0, len(selected)),
	}

	for _, sc := range selected {
		scDir := filepath.Join(rootDir, sc.name)
		if err := os.MkdirAll(scDir, 0o700); err != nil {
			return SuiteReport{}, fmt.Errorf("create scenario dir %s: %w", scDir, err)
		}
		t0 := time.Now()
		summary, rerr := sc.run(ctx, exe, scDir, opts)
		dur := time.Since(t0)
		res := ScenarioResult{
			Name:       sc.name,
			Passed:     rerr == nil,
			Duration:   dur,
			DurationMs: dur.Milliseconds(),
			Summary:    summary,
		}
		if rerr != nil {
			res.Error = rerr.Error()
			report.Failed++
			report.Passed = false
		} else {
			report.Succeeded++
		}
		report.Results = append(report.Results, res)
		if opts.Verbose && logOut != nil {
			_, _ = fmt.Fprintf(logOut, "crashtest[%s]: passed=%v dur=%s %s\n", sc.name, res.Passed, dur.Round(time.Millisecond), summary)
		}
	}
	return report, nil
}

func selectScenarios(name string) ([]scenarioDef, error) {
	name = strings.TrimSpace(strings.ToLower(name))
	if name == "" || name == "all" {
		return allScenarios, nil
	}
	for _, sc := range allScenarios {
		if sc.name == name {
			return []scenarioDef{sc}, nil
		}
	}
	return nil, fmt.Errorf("unknown scenario %q (valid: all, turn-mid-stream, outbox-executing, build-reconnect-reclaim, build-reconnect-timeout, signer-ramdisk-keychain, ups-clean-drain)", name)
}

// spawnAndSIGKILL runs the worker subprocess until READY_FOR_SIGKILL:<json>, then delivers a real
// SIGKILL (kill -9) and waits for exit.
func spawnAndSIGKILL(ctx context.Context, exe, scenario, dir, httpURL string, metaOut any) error {
	args := []string{
		"--worker-scenario=" + scenario,
		"--worker-dir=" + dir,
	}
	if httpURL != "" {
		args = append(args, "--worker-http="+httpURL)
	}
	cmd := exec.CommandContext(ctx, exe, args...)
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("stdout pipe: %w", err)
	}
	var stderrBuf strings.Builder
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start worker %s: %w", scenario, err)
	}

	readyLineCh := make(chan string, 1)
	readErrCh := make(chan error, 1)
	go func() {
		sc := bufio.NewScanner(stdoutPipe)
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, readyPrefix) {
				readyLineCh <- strings.TrimPrefix(line, readyPrefix)
				return
			}
		}
		if err := sc.Err(); err != nil {
			readErrCh <- err
			return
		}
		readErrCh <- errors.New("worker exited before emitting READY_FOR_SIGKILL")
	}()

	var rawMeta string
	select {
	case rawMeta = <-readyLineCh:
	case rerr := <-readErrCh:
		_ = deliverSIGKILL(cmd.Process.Pid)
		_ = cmd.Wait()
		return fmt.Errorf("worker %s failed before SIGKILL: %w (stderr: %s)", scenario, rerr, strings.TrimSpace(stderrBuf.String()))
	case <-time.After(15 * time.Second):
		_ = deliverSIGKILL(cmd.Process.Pid)
		_ = cmd.Wait()
		return fmt.Errorf("worker %s timed out waiting for READY_FOR_SIGKILL (stderr: %s)", scenario, strings.TrimSpace(stderrBuf.String()))
	case <-ctx.Done():
		_ = deliverSIGKILL(cmd.Process.Pid)
		_ = cmd.Wait()
		return ctx.Err()
	}

	if err := json.Unmarshal([]byte(rawMeta), metaOut); err != nil {
		_ = deliverSIGKILL(cmd.Process.Pid)
		_ = cmd.Wait()
		return fmt.Errorf("decode worker meta: %w", err)
	}

	// Deliver genuine SIGKILL (kill -9)!
	if err := deliverSIGKILL(cmd.Process.Pid); err != nil {
		return fmt.Errorf("SIGKILL worker pid %d: %w", cmd.Process.Pid, err)
	}
	_ = cmd.Wait()
	return nil
}

// ---------- Scenario 1: Turn Mid-Stream ----------

func runTurnMidStreamScenario(ctx context.Context, exe, dir string, _ Options) (string, error) {
	var meta turnWorkerMeta
	if err := spawnAndSIGKILL(ctx, exe, "turn-mid-stream", dir, "", &meta); err != nil {
		return "", err
	}
	defer func() {
		if meta.ExecutorPID > 1 && isProcessAlive(meta.ExecutorPID) {
			_ = deliverSIGKILL(meta.ExecutorPID)
		}
	}()

	if !isProcessAlive(meta.ExecutorPID) {
		return "", fmt.Errorf("expected orphan executor pid %d to still be alive immediately after guildd SIGKILL", meta.ExecutorPID)
	}

	st, err := openScenarioStore(ctx, dir)
	if err != nil {
		return "", err
	}
	defer func() { _ = st.Close() }()

	alog, err := audit.Open(st, audit.Options{Dir: filepath.Join(dir, "audit")})
	if err != nil {
		return "", err
	}
	defer func() { _ = alog.Close() }()

	newBoot := recovery.NewBootID()
	lm, err := locks.New(st, newBoot, locks.Options{})
	if err != nil {
		return "", err
	}

	var listenerReady bool
	runner, err := recovery.NewRunner(recovery.Config{
		BootID: newBoot,
		Store:  st,
		Locks:  lm,
		Audit:  recovery.NewAuditLogSink(alog),
		OnReady: func(_ context.Context, _ recovery.Report) error {
			listenerReady = true
			return nil
		},
	})
	if err != nil {
		return "", err
	}
	rep, err := runner.Run(ctx)
	if err != nil {
		return "", fmt.Errorf("recovery.Run: %w", err)
	}
	if !listenerReady || runner.Recovering() {
		return "", errors.New("recovery did not complete step 9 cleanly")
	}
	if rep.ExpiredLocks != 1 {
		return "", fmt.Errorf("ExpiredLocks = %d, want 1", rep.ExpiredLocks)
	}
	if len(rep.InterruptedTurns) != 1 || rep.InterruptedTurns[0].TurnID != meta.TurnID {
		return "", fmt.Errorf("InterruptedTurns = %+v, want [%s]", rep.InterruptedTurns, meta.TurnID)
	}
	if !slices.Contains(rep.TerminatedPIDs, meta.ExecutorPID) {
		return "", fmt.Errorf("orphan executor pid %d not in TerminatedPIDs %v", meta.ExecutorPID, rep.TerminatedPIDs)
	}
	// Wait briefly for OS reap and confirm orphan process is gone.
	deadline := time.Now().Add(2 * time.Second)
	for isProcessAlive(meta.ExecutorPID) && time.Now().Before(deadline) {
		time.Sleep(25 * time.Millisecond)
	}
	if isProcessAlive(meta.ExecutorPID) {
		return "", fmt.Errorf("orphan executor pid %d survived recovery", meta.ExecutorPID)
	}

	// Verify Interrupted banner accurately separates Confirmed vs Uncertain and holds queued messages.
	banner, err := recovery.BuildInterruptedBanner(ctx, st, meta.ThreadID)
	if err != nil {
		return "", err
	}
	if !slices.Equal(banner.ConfirmedIDs, []string{meta.ConfirmedID}) {
		return "", fmt.Errorf("banner ConfirmedIDs = %v, want [%s]", banner.ConfirmedIDs, meta.ConfirmedID)
	}
	if !slices.Equal(banner.UncertainIDs, []string{meta.ExecutingID}) {
		return "", fmt.Errorf("banner UncertainIDs = %v, want [%s]", banner.UncertainIDs, meta.ExecutingID)
	}
	if len(banner.Planned) != 1 || banner.Planned[0].ID != meta.PlannedID {
		return "", fmt.Errorf("banner Planned = %+v, want [%s]", banner.Planned, meta.PlannedID)
	}
	if banner.HeldQueuedMessages != 1 {
		return "", fmt.Errorf("banner HeldQueuedMessages = %d, want 1", banner.HeldQueuedMessages)
	}
	if rep.UnheldQueuedMessages != 1 {
		return "", fmt.Errorf("UnheldQueuedMessages = %d, want 1 (healthy thread)", rep.UnheldQueuedMessages)
	}

	// Verify real relay.Service strictly holds the interrupted thread's queue until Continue/Restart,
	// while permitting the healthy thread to claim its queued message normally.
	relaySvc, err := relay.New(ctx, relay.Config{}, relay.Deps{Store: st})
	if err != nil {
		return "", fmt.Errorf("relay.New: %w", err)
	}
	_, claimedInterrupted, err := relaySvc.ClaimQueuedBatchTx(ctx, meta.ThreadID, "trn_probe_int")
	if err != nil {
		return "", fmt.Errorf("ClaimQueuedBatchTx(interrupted): %w", err)
	}
	if claimedInterrupted {
		return "", errors.New("interrupted thread queue was NOT held before Continue/Restart")
	}
	_, claimedHealthy, err := relaySvc.ClaimQueuedBatchTx(ctx, meta.HealthyThr, "trn_probe_ok")
	if err != nil {
		return "", fmt.Errorf("ClaimQueuedBatchTx(healthy): %w", err)
	}
	if !claimedHealthy {
		return "", errors.New("healthy thread queued message failed to claim normally")
	}

	if vrep, err := audit.Verify(ctx, st); err != nil || !vrep.OK || vrep.Mismatch != nil {
		return "", fmt.Errorf("audit.Verify: rep=%+v err=%w", vrep, err)
	}

	return fmt.Sprintf("killed orphan pid=%d, expired_locks=%d, banner confirmed=%v uncertain=%v, interrupted queue held",
		meta.ExecutorPID, rep.ExpiredLocks, banner.ConfirmedIDs, banner.UncertainIDs), nil
}

// ---------- Scenario 2: Outbox Executing (Zero Double-Execution) ----------

func runOutboxExecutingScenario(ctx context.Context, exe, dir string, _ Options) (string, error) {
	var (
		mu            sync.Mutex
		callsByTarget = make(map[string]int)
		totalCalls    int
	)
	fakeRemote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target := r.Header.Get("X-Target")
		mu.Lock()
		callsByTarget[target]++
		totalCalls++
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer fakeRemote.Close()

	var meta outboxWorkerMeta
	if err := spawnAndSIGKILL(ctx, exe, "outbox-executing", dir, fakeRemote.URL, &meta); err != nil {
		return "", err
	}

	st, err := openScenarioStore(ctx, dir)
	if err != nil {
		return "", err
	}
	defer func() { _ = st.Close() }()

	// Restart outbox engine with the SAME HTTP fake URL and run full recovery before starting workers!
	reg := outbox.DefaultRegistry()
	restartedExec := outbox.ExecutorFunc(func(callCtx context.Context, er outbox.ExecRequest) (outbox.ExecResult, error) {
		req, err := http.NewRequestWithContext(callCtx, http.MethodPost, fakeRemote.URL+"/side-effect", strings.NewReader(string(er.Payload)))
		if err != nil {
			return outbox.ExecResult{}, err
		}
		req.Header.Set("X-Idempotency-Key", er.SideEffect.IdemKey)
		req.Header.Set("X-Target", er.SideEffect.Target)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return outbox.ExecResult{}, err
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return outbox.ExecResult{Summary: "ok"}, nil
	})
	for _, k := range []outbox.Kind{outbox.KindGitPush, outbox.KindStoreUploadAppStore} {
		if err := reg.RegisterExecutor(k, restartedExec); err != nil {
			return "", err
		}
	}
	eng, err := outbox.New(st, outbox.Config{
		Caps:     limits.For(limits.Lean, limits.DiskNormal),
		Registry: reg,
	})
	if err != nil {
		return "", err
	}

	newBoot := recovery.NewBootID()
	lm, err := locks.New(st, newBoot, locks.Options{})
	if err != nil {
		return "", err
	}
	runner, err := recovery.NewRunner(recovery.Config{
		BootID: newBoot,
		Store:  st,
		Locks:  lm,
	})
	if err != nil {
		return "", err
	}
	if err := runner.Register(eng.RecoveryStep()); err != nil {
		return "", err
	}
	rep, err := runner.Run(ctx)
	if err != nil {
		return "", err
	}
	if rep.UncertainSideEffects != 2 {
		return "", fmt.Errorf("UncertainSideEffects = %d, want 2", rep.UncertainSideEffects)
	}

	// Start worker pool and wait to prove ZERO automatic replay occurs!
	if err := eng.Start(ctx); err != nil {
		return "", err
	}
	defer eng.Stop()
	time.Sleep(150 * time.Millisecond)

	mu.Lock()
	pushCalls := callsByTarget[meta.PushTarget]
	upCalls := callsByTarget[meta.UpTarget]
	tot := totalCalls
	mu.Unlock()

	if pushCalls != 1 || upCalls != 1 || tot != 2 {
		return "", fmt.Errorf("remote side effect replayed after crash! push=%d upload=%d total=%d (want 1, 1, 2)", pushCalls, upCalls, tot)
	}
	for _, id := range []string{meta.PushID, meta.UploadID} {
		se, err := eng.Get(ctx, id)
		if err != nil || se.State != outbox.StateUncertain {
			return "", fmt.Errorf("row %s after recovery = %q (err=%v), want Uncertain", id, se.State, err)
		}
	}
	planned, err := eng.Get(ctx, meta.PlannedID)
	if err != nil || planned.State != outbox.StatePlanned {
		return "", fmt.Errorf("pre-crash Planned row = %q (err=%v), want Planned", planned.State, err)
	}

	return "HTTP fake calls exact once-only (push=1, upload=1, total=2); 2 Uncertain, 1 Planned untouched", nil
}

// ---------- Scenario 3: Build Reconnect Reclaim (V5/V6 Window) ----------

func runBuildReconnectReclaimScenario(ctx context.Context, exe, dir string, opts Options) (string, error) {
	var meta buildWorkerMeta
	if err := spawnAndSIGKILL(ctx, exe, "build-reconnect-reclaim", dir, "", &meta); err != nil {
		return "", err
	}
	st, err := openScenarioStore(ctx, dir)
	if err != nil {
		return "", err
	}
	defer func() { _ = st.Close() }()

	newBoot := recovery.NewBootID()
	lm, err := locks.New(st, newBoot, locks.Options{})
	if err != nil {
		return "", err
	}
	coord := recovery.NewReconnectCoordinator()

	// Simulate guild-buildd and build node reconnecting partway through the reconnect window!
	go func() {
		time.Sleep(40 * time.Millisecond)
		coord.ReportHubRunner("buildd-hub", meta.HubJobID)
		time.Sleep(30 * time.Millisecond)
		coord.ReportNode(meta.NodeID, meta.NodeJobID)
	}()

	t0 := time.Now()
	runner, err := recovery.NewRunner(recovery.Config{
		BootID:            newBoot,
		Store:             st,
		Locks:             lm,
		ReconnectWindow:   opts.ReconnectWindow,
		ReconnectObserver: coord,
	})
	if err != nil {
		return "", err
	}
	rep, err := runner.Run(ctx)
	if err != nil {
		return "", err
	}
	elapsed := time.Since(t0)

	wantReclaimed := []string{meta.HubJobID, meta.NodeJobID}
	slices.Sort(wantReclaimed)
	if !slices.Equal(rep.ReclaimedJobs, wantReclaimed) {
		return "", fmt.Errorf("ReclaimedJobs = %v, want %v", rep.ReclaimedJobs, wantReclaimed)
	}
	if rep.InterruptedJobs != 0 {
		return "", fmt.Errorf("InterruptedJobs = %d, want 0", rep.InterruptedJobs)
	}

	// Verify both jobs remain Running in SQLite.
	for _, jid := range wantReclaimed {
		var state string
		if err := st.Read(ctx, func(rd *store.Reader) error {
			return rd.QueryRowContext(ctx, `SELECT state FROM build_job WHERE id = ?`, jid).Scan(&state)
		}); err != nil {
			return "", err
		}
		if state != "Running" {
			return "", fmt.Errorf("reclaimed job %s state = %q, want Running", jid, state)
		}
	}

	return fmt.Sprintf("reclaimed 2 running jobs (%s, %s) in %dms before window expiry", meta.HubJobID, meta.NodeJobID, elapsed.Milliseconds()), nil
}

// ---------- Scenario 4: Build Reconnect Timeout + Signing/Upload Never Auto-Rerun + Window Restore ----------

func runBuildReconnectTimeoutScenario(ctx context.Context, exe, dir string, opts Options) (string, error) {
	var meta buildWorkerMeta
	if err := spawnAndSIGKILL(ctx, exe, "build-reconnect-timeout", dir, "", &meta); err != nil {
		return "", err
	}
	st, err := openScenarioStore(ctx, dir)
	if err != nil {
		return "", err
	}
	defer func() { _ = st.Close() }()

	// Wire a real buildq.Queue with a held exclusive window state to prove Step 4c restores normal caps.
	q, err := buildq.New(ctx, buildq.Config{
		BootID: "boot_bld_next",
		Caps:   limits.For(limits.Lean, limits.DiskNormal),
	}, buildq.Deps{Store: st})
	if err != nil {
		return "", err
	}
	defer func() { _ = q.Close() }()

	if err := q.SetWindowState(ctx, buildq.WindowState{
		Enabled:  true,
		Active:   true,
		Draining: true,
		Start:    "01:00",
		End:      "05:00",
	}); err != nil {
		return "", err
	}

	var windowRestored atomic.Bool
	newBoot := recovery.NewBootID()
	lm, err := locks.New(st, newBoot, locks.Options{})
	if err != nil {
		return "", err
	}
	// Empty coordinator: neither guild-buildd nor nod_mac_1 reconnects before window expires!
	coord := recovery.NewReconnectCoordinator()

	runner, err := recovery.NewRunner(recovery.Config{
		BootID:            newBoot,
		Store:             st,
		Locks:             lm,
		ReconnectWindow:   opts.ReconnectWindow,
		ReconnectObserver: coord,
		WindowRestorer: recovery.WindowRestorerFunc(func(rctx context.Context) error {
			windowRestored.Store(true)
			return q.SetWindowState(rctx, buildq.WindowState{
				Enabled:  true,
				Active:   false,
				Draining: false,
				Start:    "01:00",
				End:      "05:00",
			})
		}),
	})
	if err != nil {
		return "", err
	}
	rep, err := runner.Run(ctx)
	if err != nil {
		return "", err
	}

	if rep.InterruptedJobs != 4 {
		return "", fmt.Errorf("InterruptedJobs = %d, want 4 (hub, node, signing, upload); got %v", rep.InterruptedJobs, rep.InterruptedJobIDs)
	}
	if !rep.WindowRestored || !windowRestored.Load() {
		return "", errors.New("exclusive window normal caps were not restored")
	}

	// Verify all 4 active jobs became Interrupted with partial logs intact, Queued job untouched,
	// and ZERO new retry jobs were created (signing/upload never auto-re-run!).
	if err := st.Read(ctx, func(rd *store.Reader) error {
		for _, jid := range []string{meta.HubJobID, meta.NodeJobID, meta.SignJobID, meta.UploadID} {
			var state, endReason, logBlob string
			if err := rd.QueryRowContext(ctx, `SELECT state, COALESCE(end_reason,''), COALESCE(log_blob,'') FROM build_job WHERE id = ?`, jid).Scan(&state, &endReason, &logBlob); err != nil {
				return err
			}
			if state != "Interrupted" || endReason != recovery.EndReasonHubRestarted {
				return fmt.Errorf("job %s = (%q, %q), want (Interrupted, hub_restarted)", jid, state, endReason)
			}
			if logBlob != meta.PartialLog {
				return fmt.Errorf("job %s partial log lost: got %q, want %q", jid, logBlob, meta.PartialLog)
			}
		}
		var qState string
		if err := rd.QueryRowContext(ctx, `SELECT state FROM build_job WHERE id = ?`, meta.QueuedID).Scan(&qState); err != nil {
			return err
		}
		if qState != "Queued" {
			return fmt.Errorf("queued job %s state = %q, want Queued", meta.QueuedID, qState)
		}
		var totalJobs int
		if err := rd.QueryRowContext(ctx, `SELECT COUNT(*) FROM build_job`).Scan(&totalJobs); err != nil {
			return err
		}
		if totalJobs != 5 {
			return fmt.Errorf("total build_job rows = %d, want 5 (no auto-re-run copies)", totalJobs)
		}
		return nil
	}); err != nil {
		return "", err
	}

	return "4 unclaimed/signing/upload jobs -> Interrupted (partial logs kept, 0 auto-re-runs), 1 Queued kept, window restored", nil
}

// ---------- Scenario 5: Signer RAM Disk & Temp Keychain Zero-Leak Cleanup ----------

// fsAwareRAMDiskManager extends *signer.EphemeralRAMDiskManager so ListMounted discovers leftover
// `guildsign-*` directories on disk even across a hard SIGKILL process restart.
type fsAwareRAMDiskManager struct {
	*signer.EphemeralRAMDiskManager
	rootDir string
}

func (f *fsAwareRAMDiskManager) ListMounted(ctx context.Context) ([]signer.MountedRAMDisk, error) {
	inMem, err := f.EphemeralRAMDiskManager.ListMounted(ctx)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(inMem))
	for _, m := range inMem {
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
		inMem = append(inMem, signer.MountedRAMDisk{
			JobID:      jid,
			VolumeName: e.Name(),
			MountPoint: filepath.Join(f.rootDir, e.Name()),
		})
	}
	return inMem, nil
}

// crossPlatformKeychainCleaner cleans per-job temp keychain files on both macOS and Linux CI
// without requiring the macOS `security` binary.
type crossPlatformKeychainCleaner struct {
	homeDir string
}

func (c *crossPlatformKeychainCleaner) DeleteTempKeychain(_ context.Context, jobID, keychainPath string, _ []string) error {
	p := strings.TrimSpace(keychainPath)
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

func (c *crossPlatformKeychainCleaner) RemoveProvisioningProfiles(_ context.Context, _ []string) ([]string, error) {
	return nil, nil
}

func (c *crossPlatformKeychainCleaner) ListStaleKeychains(_ context.Context) ([]string, error) {
	pattern := filepath.Join(c.homeDir, "Library", "Keychains", "guild-job-*.keychain-db")
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return nil, err
	}
	slices.Sort(matches)
	return matches, nil
}

func newSignerCleanerForDir(ctx context.Context, st *store.Store, dir string) (recovery.SignerCleaner, *fsAwareRAMDiskManager, *crossPlatformKeychainCleaner, *signer.LocalSessionStore, error) {
	ramRoot := filepath.Join(dir, "ramdisks")
	stateDir := filepath.Join(dir, "signer-state")
	homeDir := filepath.Join(dir, "signer-home")

	baseRAM, err := signer.NewEphemeralRAMDiskManager(ramRoot)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	ramMgr := &fsAwareRAMDiskManager{EphemeralRAMDiskManager: baseRAM, rootDir: ramRoot}
	kcCleaner := &crossPlatformKeychainCleaner{homeDir: homeDir}
	localSessions, err := signer.NewLocalSessionStore(stateDir)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	hubSvc, err := signer.NewHubService(signer.HubOptions{Store: st})
	if err != nil {
		return nil, nil, nil, nil, err
	}
	eng, err := signer.NewEngine(signer.EngineDeps{
		Hub:      hubSvc,
		RAMDisk:  ramMgr,
		Keychain: kcCleaner,
		Sessions: localSessions,
	})
	if err != nil {
		return nil, nil, nil, nil, err
	}
	cleaner := recovery.SignerCleanerFunc(func(cctx context.Context) (recovery.SignerCleanupReport, error) {
		res, cerr := eng.CleanupAllInterrupted(cctx)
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
	_ = ctx
	return cleaner, ramMgr, kcCleaner, localSessions, nil
}

func runSignerRAMDiskKeychainScenario(ctx context.Context, exe, dir string, _ Options) (string, error) {
	var meta signerWorkerMeta
	if err := spawnAndSIGKILL(ctx, exe, "signer-ramdisk-keychain", dir, "", &meta); err != nil {
		return "", err
	}

	// Confirm leaks exist on disk BEFORE recovery runs.
	if _, err := os.Stat(meta.SecretFile); err != nil {
		return "", fmt.Errorf("expected planted RAM disk secret file before recovery: %w", err)
	}
	if _, err := os.Stat(meta.KeychainPath); err != nil {
		return "", fmt.Errorf("expected planted temp keychain before recovery: %w", err)
	}

	st, err := openScenarioStore(ctx, dir)
	if err != nil {
		return "", err
	}
	defer func() { _ = st.Close() }()

	cleaner, ramMgr, kcCleaner, localSessions, err := newSignerCleanerForDir(ctx, st, dir)
	if err != nil {
		return "", err
	}

	newBoot := recovery.NewBootID()
	lm, err := locks.New(st, newBoot, locks.Options{})
	if err != nil {
		return "", err
	}
	runner, err := recovery.NewRunner(recovery.Config{
		BootID:                   newBoot,
		Store:                    st,
		Locks:                    lm,
		SignerCleaner:            cleaner,
		FailOnSignerCleanupError: true,
	})
	if err != nil {
		return "", err
	}
	rep, err := runner.Run(ctx)
	if err != nil {
		return "", fmt.Errorf("recovery.Run: %w", err)
	}
	if rep.SignerCleanup == nil || !rep.SignerCleanup.Invoked || rep.SignerCleanup.IncompleteCount != 0 {
		return "", fmt.Errorf("unexpected SignerCleanup report: %+v", rep.SignerCleanup)
	}

	// Verify 0 RAM disks, 0 temp keychains, 0 local sessions, and signing_session == 'cleaned'.
	remRAM, err := ramMgr.ListMounted(ctx)
	if err != nil || len(remRAM) != 0 {
		return "", fmt.Errorf("leftover mounted RAM disks: %+v (err=%v)", remRAM, err)
	}
	if _, err := os.Stat(meta.RAMDiskMount); !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("RAM disk mount dir still exists: %s", meta.RAMDiskMount)
	}
	remKC, err := kcCleaner.ListStaleKeychains(ctx)
	if err != nil || len(remKC) != 0 {
		return "", fmt.Errorf("leftover temp keychains: %v (err=%v)", remKC, err)
	}
	remSess, err := localSessions.ListAll()
	if err != nil || len(remSess) != 0 {
		return "", fmt.Errorf("leftover local session records: %+v (err=%v)", remSess, err)
	}
	var sessState string
	if err := st.Read(ctx, func(rd *store.Reader) error {
		return rd.QueryRowContext(ctx, `SELECT state FROM signing_session WHERE job_id = ?`, meta.JobID).Scan(&sessState)
	}); err != nil {
		return "", err
	}
	if sessState != "cleaned" {
		return "", fmt.Errorf("signing_session state = %q, want cleaned", sessState)
	}

	return fmt.Sprintf("cleaned job=%s; 0 RAM disks, 0 temp keychains, 0 session files remaining", meta.JobID), nil
}

// ---------- Scenario 6: WP-514 UPS Low-Battery Clean Drain ----------

func runUPSCleanDrainScenario(ctx context.Context, _ string, dir string, opts Options) (string, error) {
	st, err := openScenarioStore(ctx, dir)
	if err != nil {
		return "", err
	}
	defer func() { _ = st.Close() }()
	if err := seedBaseEntities(ctx, st); err != nil {
		return "", err
	}

	alog, err := audit.Open(st, audit.Options{Dir: filepath.Join(dir, "audit")})
	if err != nil {
		return "", err
	}
	defer func() { _ = alog.Close() }()

	pol, err := policy.New(ctx, policy.Options{Store: st})
	if err != nil {
		return "", err
	}
	now := time.Now().UTC()
	odSvc, err := onduty.New(st, onduty.Config{}, onduty.Deps{
		Roles: alerts.NewPolicyRoleDirectory(pol),
		Now:   func() time.Time { return now },
	})
	if err != nil {
		return "", err
	}
	if _, err := odSvc.SaveOnDutyRoster(ctx, onduty.SaveRosterInput{
		ActorID: "mem_alice",
		Roster: onduty.Roster{
			Name:        "Primary Ops",
			Timezone:    "UTC",
			Rotation:    onduty.RotationCustom,
			HandoffTime: "09:00",
			Enabled:     true,
		},
		Slots: []onduty.Slot{
			{
				MemberID: "mem_alice",
				Kind:     onduty.SlotKindPrimary,
				StartsAt: now.Add(-time.Hour).UnixMilli(),
				EndsAt:   now.Add(24 * time.Hour).UnixMilli(),
			},
		},
	}); err != nil {
		return "", fmt.Errorf("SaveOnDutyRoster: %w", err)
	}

	alertSvc, err := alerts.New(st, alerts.Config{}, alerts.Deps{
		OnDuty: alerts.NewOnDutyReader(odSvc),
		Roles:  alerts.NewPolicyRoleDirectory(pol),
		Audit:  alerts.NewAuditLogSink(alog),
		Now:    func() time.Time { return now },
	})
	if err != nil {
		return "", err
	}

	// Seed an active turn, an active build job, an Executing outbox row, and an open signing session.
	nowMs := now.UnixMilli()
	if err := st.Tx(ctx, func(w *store.Writer) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, created_at, updated_at)
			  VALUES ('thr_ups', 'prj_ct', 'shared', 'mem_alice', 'UPS Drain Thread', 'Running', ?, ?)`, []any{nowMs, nowMs}},
			{`INSERT INTO turn (id, thread_id, initiator_id, state, boot_id, started_at)
			  VALUES ('trn_ups', 'thr_ups', 'mem_alice', 'Running', 'boot_ups', ?)`, []any{nowMs}},
			{`INSERT INTO build_job (id, kind, project_id, initiator_id, priority, state, enqueued_at, started_at, cmd, timeout_s, route, resource_class)
			  VALUES ('job_ups', 'compile', 'prj_ct', 'mem_alice', 'P1', 'Running', ?, ?, 'go build', 300, 'hub', 'standard')`, []any{nowMs, nowMs}},
			{`INSERT INTO side_effect (id, origin_kind, origin_id, thread_id, initiator_id, kind, target, idem_key, state, attempts, created_at, updated_at)
			  VALUES ('sfx_ups_exec', 'turn', 'trn_ups', 'thr_ups', 'mem_alice', 'git.push', 'repo_ct:main', 'idem_ups_1', 'Executing', 1, ?, ?)`, []any{nowMs, nowMs}},
			{`INSERT INTO signing_session (job_id, state, opened_at) VALUES ('job_ups_sign', 'ready', ?)`, []any{nowMs}},
		}
		for _, s := range stmts {
			if _, err := w.ExecContext(ctx, s.q, s.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return "", err
	}

	// Plant an ephemeral RAM disk + temp keychain to confirm clean drain removes them too.
	cleaner, ramMgr, kcCleaner, localSessions, err := newSignerCleanerForDir(ctx, st, dir)
	if err != nil {
		return "", err
	}
	mounted, err := ramMgr.Create(ctx, "job_ups_sign", signer.DefaultRAMDiskSectors)
	if err != nil {
		return "", err
	}
	kcPath := signer.TempKeychainPath(filepath.Join(dir, "signer-home"), "job_ups_sign")
	if err := os.MkdirAll(filepath.Dir(kcPath), 0o700); err != nil {
		return "", err
	}
	if err := os.WriteFile(kcPath, []byte("UPS-KEYCHAIN"), 0o600); err != nil {
		return "", err
	}
	if err := localSessions.Save(signer.LocalSessionRecord{
		JobID:        "job_ups_sign",
		MountPoint:   mounted.MountPoint,
		KeychainPath: kcPath,
		OpenedAt:     nowMs,
	}); err != nil {
		return "", err
	}

	fakeUPS := testkit.NewFakeUPS()
	fakeUPS.SetACPower(100)

	alertAdapter := recovery.AlertSinkFuncs{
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

	var intakeHalted atomic.Bool
	mon, err := recovery.NewUPSMonitor(recovery.UPSConfig{
		BootID:          "boot_ups",
		Store:           st,
		Reader:          recovery.NewPmsetSourceReader(fakeUPS),
		OutboxFlushWait: opts.OutboxFlushWait,
		Alerts:          alertAdapter,
		Audit:           recovery.NewAuditLogSink(alog),
		SignerCleaner:   cleaner,
		Hooks: recovery.UPSDrainHooks{
			HaltTurnIntake: func(context.Context, string) error {
				intakeHalted.Store(true)
				return nil
			},
		},
	})
	if err != nil {
		return "", err
	}

	agg := hubstatus.New(hubstatus.Options{UPS: mon})

	// 1. Mains
	ps, err := mon.Poll(ctx)
	if err != nil || ps.State != recovery.PowerStateOnMains {
		return "", fmt.Errorf("mains poll = (%+v, %v), want on_mains", ps, err)
	}

	// 2. On battery (65%, 20 min) -> raises ups_on_battery critical alert to on-duty primary.
	fakeUPS.SetOnBattery(65, 20)
	ps, err = mon.Poll(ctx)
	if err != nil || ps.State != recovery.PowerStateOnBattery {
		return "", fmt.Errorf("battery poll = (%+v, %v), want on_battery", ps, err)
	}
	if strip := agg.Details(ctx).Status.GetUps(); strip.GetState() != v1.UpsState_UPS_STATE_ON_BATTERY {
		return "", fmt.Errorf("hubstatus UPS state = %v, want ON_BATTERY", strip.GetState())
	}

	// 3. Low battery (15%, 4 min) -> triggers Clean Drain within < 60 s!
	fakeUPS.SetOnBattery(15, 4)
	drainStart := time.Now()
	ps, err = mon.Poll(ctx)
	drainElapsed := time.Since(drainStart)
	if err != nil {
		return "", fmt.Errorf("low-battery poll/drain: %w", err)
	}
	if ps.State != recovery.PowerStateDraining || ps.LastDrainReport == nil {
		return "", fmt.Errorf("after low-battery poll: state=%q report=%+v", ps.State, ps.LastDrainReport)
	}
	if drainElapsed >= 60*time.Second {
		return "", fmt.Errorf("clean drain took %s, exceeds 60 s SLA", drainElapsed)
	}
	if !intakeHalted.Load() || ps.LastDrainReport.OutboxExecutingRemaining != 0 {
		return "", fmt.Errorf("drain failed to halt intake or left Executing outbox rows: %+v", ps.LastDrainReport)
	}
	if remRAM, _ := ramMgr.ListMounted(ctx); len(remRAM) != 0 {
		return "", fmt.Errorf("leftover RAM disks after UPS drain: %+v", remRAM)
	}
	if remKC, _ := kcCleaner.ListStaleKeychains(ctx); len(remKC) != 0 {
		return "", fmt.Errorf("leftover temp keychains after UPS drain: %v", remKC)
	}

	// Verify both critical alerts routed to on-duty primary `mem_alice`.
	listed, err := alertSvc.ListAlerts(ctx, "mem_alice", alerts.ListFilter{State: alerts.StateOpen})
	if err != nil {
		return "", err
	}
	seenKinds := make(map[string]alerts.Alert)
	for _, a := range listed.Alerts {
		seenKinds[a.Kind] = a
	}
	for _, k := range []string{alerts.KindUPSOnBattery, alerts.KindUPSShutdownPending} {
		a, ok := seenKinds[k]
		if !ok {
			return "", fmt.Errorf("missing expected alert %q in alerts.Service", k)
		}
		if a.Severity != alerts.SeverityCritical || a.RoutedTo != "mem_alice" {
			return "", fmt.Errorf("alert %q = (sev=%q, routed_to=%q), want (critical, mem_alice)", k, a.Severity, a.RoutedTo)
		}
	}

	// Verify audit chain integrity including `hub.power_drain`.
	if vrep, err := audit.Verify(ctx, st); err != nil || !vrep.OK || vrep.Mismatch != nil {
		return "", fmt.Errorf("audit.Verify after power drain: rep=%+v err=%w", vrep, err)
	}

	return fmt.Sprintf("drained in %dms (<60s), 0 Executing outbox rows, 0 RAM/keychain leaks, ups_on_battery+ups_shutdown_pending routed to mem_alice, audit OK",
		drainElapsed.Milliseconds()), nil
}
