package buildrun

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/cleanup"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/signer"
)

// Deleter removes job scratch folders cleanly via internal/cleanup (never calling os.RemoveAll
// outside internal/cleanup). *cleanup.Deleter implements this directly.
type Deleter interface {
	Delete(ctx context.Context, path string) error
}

// ExecutorConfig configures local build job execution (Master Plan C13, Dev Plan §4.5, WP-113).
type ExecutorConfig struct {
	// WorkRoot is the hub root ($GH) under which build/jobs/<job_id>/ workspaces are created.
	WorkRoot string
	// CacheRoot sets persistent build cache directories (defaults to $GH/build/cache).
	CacheRoot string
	// Caps supplies hub profile and disk-class limits from internal/limits (defaults to lean).
	Caps limits.Caps
	// LockPath optionally points to ops/toolchains.lock.yaml.
	LockPath string
	// Lock optionally supplies a pre-parsed ToolchainLock.
	Lock *ToolchainLock
	// ExcludeShimDirs lists shim directories stripped from PATH and binary lookup.
	ExcludeShimDirs []string
	// LogBatchInterval controls log chunk batching (default 200 ms, C13).
	LogBatchInterval time.Duration
	// CancelGrace is the SIGTERM-to-SIGKILL grace period on cancel/timeout (default 10 s, C13).
	CancelGrace time.Duration
	// SurvivorGrace is the SIGTERM-to-SIGKILL grace for lingering daemon sweep on teardown.
	SurvivorGrace time.Duration
	// Deleter optionally overrides workspace deletion (defaults to cleanup.NewDeleter on WorkRoot).
	Deleter Deleter
	// TeardownRunner optionally overrides xcrun/adb/gradle --stop invocation (for deterministic tests).
	TeardownRunner TeardownToolRunner
	// XCResultExporter optionally overrides xcresulttool JSON export (for deterministic tests).
	XCResultExporter XCResultExporter
	// DisableCacheCap skips post-job Gradle cache cap pruning when true.
	DisableCacheCap bool
	// Signing configures WP-120 / WP-193 signer integration (optional; nil disables signing flow).
	Signing *SigningConfig
	// Logger defaults to slog.New(slog.DiscardHandler).
	Logger *slog.Logger
}

// ExecutionHooks receives lifecycle callbacks while Execute runs a job.
type ExecutionHooks struct {
	OnRunning      func(ctx context.Context) error
	OnLogChunk     LogSink
	OnTestSummary  func(ctx context.Context, summary *TestSummary)
	OnTeardown     func(ctx context.Context, report TeardownReport)
	OnSigningEvent func(ctx context.Context, summary JobSigningSummary)
	Signing        *JobSigningHints
	CancelCh       <-chan struct{}
}

// Executor prepares detached git worktrees (or direct workspaces), selects pinned toolchains,
// applies profile-specific build flags from limits.Caps, shares caches under build/cache/,
// streams scrubbed logs in 200 ms batches, parses structured test results, and tears down all
// spawned processes, daemons, simulators, emulators, and scratch workspaces cleanly.
type Executor struct {
	cfg     ExecutorConfig
	caps    limits.Caps
	deleter Deleter
	log     *slog.Logger
}

// NewExecutor builds an Executor for guild-buildd.
func NewExecutor(cfg ExecutorConfig) (*Executor, error) {
	if strings.TrimSpace(cfg.WorkRoot) == "" {
		return nil, errors.New("buildrun: WorkRoot is required")
	}
	absRoot, err := filepath.Abs(cfg.WorkRoot)
	if err != nil {
		return nil, fmt.Errorf("buildrun: resolve WorkRoot: %w", err)
	}
	cfg.WorkRoot = filepath.Clean(absRoot)

	if strings.TrimSpace(cfg.CacheRoot) == "" {
		cfg.CacheRoot = filepath.Join(cfg.WorkRoot, "build", "cache")
	} else {
		absCache, err := filepath.Abs(cfg.CacheRoot)
		if err != nil {
			return nil, fmt.Errorf("buildrun: resolve CacheRoot: %w", err)
		}
		cfg.CacheRoot = filepath.Clean(absCache)
	}

	caps := EffectiveCaps(cfg.Caps)
	if cfg.LogBatchInterval <= 0 {
		cfg.LogBatchInterval = DefaultLogBatchInterval
	}
	if cfg.CancelGrace <= 0 {
		cfg.CancelGrace = 10 * time.Second
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	del := cfg.Deleter
	if del == nil {
		if err := os.MkdirAll(cfg.WorkRoot, 0o750); err != nil {
			return nil, fmt.Errorf("buildrun: create WorkRoot: %w", err)
		}
		var extraCaches []string
		if !strings.HasPrefix(cfg.CacheRoot, cfg.WorkRoot+string(filepath.Separator)) && cfg.CacheRoot != cfg.WorkRoot {
			if err := os.MkdirAll(cfg.CacheRoot, 0o750); err != nil {
				return nil, fmt.Errorf("buildrun: create CacheRoot: %w", err)
			}
			extraCaches = []string{cfg.CacheRoot}
		}
		d, err := cleanup.NewDeleter(cleanup.DeleterOptions{
			HubRoot:                cfg.WorkRoot,
			ExtraAllowedCacheRoots: extraCaches,
			Logger:                 logger,
		})
		if err != nil {
			return nil, fmt.Errorf("buildrun: init cleanup deleter: %w", err)
		}
		del = d
	}
	return &Executor{
		cfg:     cfg,
		caps:    caps,
		deleter: del,
		log:     logger,
	}, nil
}

// Caps returns the immutable profile and disk caps governing this Executor.
func (e *Executor) Caps() limits.Caps { return e.caps }

// Execute runs one claimed build job end-to-end and returns its FinishReport.
// Teardown always runs before Execute returns, even on error, timeout, or cancellation.
func (e *Executor) Execute(ctx context.Context, job *buildq.ClaimedJob, hooks ExecutionHooks) buildq.FinishReport {
	started := time.Now()
	if job == nil {
		return buildq.FinishReport{
			State:     buildq.StateFailed,
			ExitCode:  1,
			EndReason: buildq.EndReasonPrepareFailed,
			Summary:   "empty job payload",
		}
	}

	batcher := NewLogBatcher(ctx, job.JobID, e.cfg.LogBatchInterval, hooks.OnLogChunk)
	stdoutW := batcher.Writer("stdout")
	stderrW := batcher.Writer("stderr")
	defer batcher.Close()

	// Step 0 (WP-120 V6 Pre-Preparing Gate): Resolve signing plan and verify developer_account
	// confirmation BEFORE creating any worktree, RAM disk, or temporary keychain.
	// A Windows job with provider "none" is NOT a signing job and is NEVER blocked here.
	signingPlan, planErr := e.resolveSigningPlan(ctx, job, hooks.Signing)
	if planErr != nil {
		_, _ = fmt.Fprintf(stderrW, "guild-buildd: signing plan failed: %v\n", planErr)
		return buildq.FinishReport{
			State:      buildq.StateFailed,
			ExitCode:   1,
			EndReason:  reasonOrFallback(planErr, buildq.EndReasonPrepareFailed),
			Summary:    planErr.Error(),
			DurationMs: time.Since(started).Milliseconds(),
		}
	}
	if failReason, failKey, failMsg, blocked := e.checkPrePreparingGates(ctx, signingPlan); blocked {
		_, _ = fmt.Fprintf(stderrW, "guild-buildd: %s\n", failMsg)
		if hooks.OnSigningEvent != nil {
			hooks.OnSigningEvent(ctx, JobSigningSummary{
				JobID:             job.JobID,
				AppKey:            signingPlan.AppKey,
				Platform:          signingPlan.Platform,
				WindowsProvider:   signingPlan.WindowsProvider,
				AccountGateFailed: failReason == buildq.EndReasonDeveloperAccountUnconfirmed,
				ErrorKey:          failKey,
				EndReason:         failReason,
			})
		}
		return buildq.FinishReport{
			State:      buildq.StateFailed,
			ExitCode:   ExitCodeSigningPrecondition,
			EndReason:  failReason,
			Summary:    failMsg,
			DurationMs: time.Since(started).Milliseconds(),
		}
	}

	// Step 1: Prepare workspace (detached git worktree or direct workspace dir) + job scratch dir.
	ws, err := e.prepareWorkspace(ctx, job)
	if ws != nil && ws.cleanupFn != nil {
		defer ws.cleanupFn()
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderrW, "guild-buildd: prepare failed: %v\n", err)
		return buildq.FinishReport{
			State:      buildq.StateFailed,
			ExitCode:   1,
			EndReason:  buildq.EndReasonPrepareFailed,
			Summary:    err.Error(),
			DurationMs: time.Since(started).Milliseconds(),
		}
	}

	// Step 2: Prepare shared persistent caches under $GH/build/cache/.
	projectKey := inferProjectKey(job, ws.repoRoot)
	branchKey := inferBranchKey(ctx, job.RepoPath)
	caches, err := PrepareCaches(e.cfg.WorkRoot, e.cfg.CacheRoot, projectKey, branchKey)
	if err != nil {
		_, _ = fmt.Fprintf(stderrW, "guild-buildd: prepare caches failed: %v\n", err)
		return buildq.FinishReport{
			State:      buildq.StateFailed,
			ExitCode:   1,
			EndReason:  buildq.EndReasonPrepareFailed,
			Summary:    err.Error(),
			DurationMs: time.Since(started).Milliseconds(),
		}
	}

	// Step 3: Load project `.guildhall/build.yml` and toolchain pins (`.guildhall/toolchains.yml` >
	// `guild.yaml` > `.mise.toml`) and validate pinned toolchains against ops/toolchains.lock.yaml.
	buildCfg, err := LoadBuildConfig(ws.repoRoot)
	if err != nil {
		_, _ = fmt.Fprintf(stderrW, "guild-buildd: load .guildhall/build.yml: %v\n", err)
		return buildq.FinishReport{
			State:      buildq.StateFailed,
			ExitCode:   1,
			EndReason:  buildq.EndReasonPrepareFailed,
			Summary:    err.Error(),
			DurationMs: time.Since(started).Milliseconds(),
		}
	}

	pins, err := LoadProjectToolchains(ws.repoRoot)
	if err != nil {
		_, _ = fmt.Fprintf(stderrW, "guild-buildd: load project toolchains: %v\n", err)
		return buildq.FinishReport{
			State:      buildq.StateFailed,
			ExitCode:   1,
			EndReason:  buildq.EndReasonPrepareFailed,
			Summary:    err.Error(),
			DurationMs: time.Since(started).Milliseconds(),
		}
	}
	if strings.TrimSpace(job.Toolchain) != "" {
		if pins == nil {
			pins = make(map[string]string)
		}
		for k, v := range parseJobToolchainSpec(job.Toolchain) {
			pins[k] = v
		}
	}

	lock := e.loadEffectiveLock()
	selected, err := SelectToolchains(pins, lock)
	if err != nil {
		_, _ = fmt.Fprintf(stderrW, "guild-buildd: toolchain missing: %v\n", err)
		return buildq.FinishReport{
			State:      buildq.StateFailed,
			ExitCode:   127,
			EndReason:  buildq.EndReasonToolchainMissing,
			Summary:    err.Error(),
			DurationMs: time.Since(started).Milliseconds(),
		}
	}

	// Step 4: Resolve tool invocation, apply `.guildhall/build.yml` tool overrides, and inject
	// per-profile build flags strictly from limits.Caps (Master Plan Part 21, Dev Plan §19.9).
	tool, args := resolveJobInvocation(job)
	if tool == "" {
		_, _ = fmt.Fprintln(stderrW, "guild-buildd: empty build command")
		return buildq.FinishReport{
			State:      buildq.StateFailed,
			ExitCode:   1,
			EndReason:  buildq.EndReasonPrepareFailed,
			Summary:    "empty build command",
			DurationMs: time.Since(started).Milliseconds(),
		}
	}

	var overrideEnv map[string]string
	if ov, ok := buildCfg.ToolOverrideFor(tool); ok {
		if strings.TrimSpace(ov.Binary) != "" {
			tool = strings.TrimSpace(ov.Binary)
		}
		if len(ov.Args) > 0 {
			args = append(args, ov.Args...)
		}
		overrideEnv = ov.Env
	}

	normTool := normalizeToolKey(tool)
	gradleHome := ""
	if normTool == "gradle" || normTool == "gradlew" {
		props := GradleProperties(e.caps)
		gh, unlinkGradle, gerr := PrepareJobGradleHome(ws.jobDir, caches.Gradle, props)
		if gerr != nil {
			_, _ = fmt.Fprintf(stderrW, "guild-buildd: prepare gradle home: %v\n", gerr)
			return buildq.FinishReport{
				State:      buildq.StateFailed,
				ExitCode:   1,
				EndReason:  buildq.EndReasonPrepareFailed,
				Summary:    gerr.Error(),
				DurationMs: time.Since(started).Milliseconds(),
			}
		}
		gradleHome = gh
		// Unlink gradle-home symlinks BEFORE ws.cleanupFn invokes cleanup.Deleter (LIFO defer).
		defer unlinkGradle()
	}

	tuned := TuneCommand(tool, args, TuneOptions{
		Caps:            e.caps,
		Kind:            job.Kind,
		Route:           job.Route,
		JobID:           job.JobID,
		DerivedDataPath: caches.DerivedData,
		GradleHome:      gradleHome,
	})
	args = tuned.Args

	// Step 5: Resolve real toolchain binary (never through shims!).
	selfPath, _ := os.Executable()
	realBin, err := e.resolveJobBinary(tool, ws.execDir, ws.repoRoot, lock, selected, selfPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderrW, "guild-buildd: toolchain missing (%s): %v\n", tool, err)
		return buildq.FinishReport{
			State:      buildq.StateFailed,
			ExitCode:   127,
			EndReason:  buildq.EndReasonToolchainMissing,
			Summary:    err.Error(),
			DurationMs: time.Since(started).Milliseconds(),
		}
	}

	cmdEnv := e.buildCleanEnv(caches, lock, selected, tuned.Env, overrideEnv, job.JobID)

	// Step 5b (WP-120): Initialize signing session (build number, redactor socket, RAM disk,
	// Apple temp keychain + readonly match, Android RAM-disk signing.properties, Windows MSIX env).
	var (
		signingSess *activeSigningSession
		stdoutScrub *signer.ScrubWriter
		stderrScrub *signer.ScrubWriter
		cmdStdout   io.Writer
		cmdStderr   io.Writer
	)
	stdoutCap := newBoundedBuffer(4 << 20)
	if signingPlan.Active {
		scrubber := signer.NewLogScrubber()
		batcher.SetScrubber(scrubber)
		stdoutScrub = signer.NewScrubWriter(io.MultiWriter(stdoutW, stdoutCap), scrubber, job.JobID)
		stderrScrub = signer.NewScrubWriter(stderrW, scrubber, job.JobID)

		var endReason string
		var signErr error
		signingSess, endReason, signErr = e.beginSigningSession(ctx, job, signingPlan, ws, tool, args, scrubber, stdoutScrub, stderrScrub)
		if signingSess != nil {
			// LIFO defer order:
			//   1st (innermost): flush ScrubWriters while job fingerprints are still loaded
			//   2nd: teardown signing session (delete temp keychain, restore search list, detach RAM disk, clear fingerprints)
			//   3rd: ws.cleanupFn() (registered earlier)
			//   4th: batcher.Close() (registered earliest)
			defer func() {
				signingSess.teardown()
				if hooks.OnSigningEvent != nil {
					hooks.OnSigningEvent(ctx, signingSess.summary)
				}
			}()
			defer func() {
				_ = stdoutScrub.Flush()
				_ = stderrScrub.Flush()
			}()
		} else {
			defer func() {
				_ = stdoutScrub.Flush()
				_ = stderrScrub.Flush()
			}()
		}
		if signErr != nil {
			safeErr := signErr.Error()
			if signingSess != nil && signingSess.scrubber != nil {
				safeErr = string(signingSess.scrubber.Scrub(job.JobID, []byte(safeErr)))
			}
			if stderrScrub != nil {
				_, _ = fmt.Fprintf(stderrScrub, "guild-buildd: signing prepare failed: %s\n", safeErr)
			} else {
				_, _ = fmt.Fprintf(stderrW, "guild-buildd: signing prepare failed: %s\n", safeErr)
			}
			if endReason == "" {
				endReason = buildq.EndReasonPrepareFailed
			}
			if signingSess != nil {
				signingSess.summary.EndReason = endReason
			}
			return buildq.FinishReport{
				State:      buildq.StateFailed,
				ExitCode:   1,
				EndReason:  endReason,
				Summary:    safeErr,
				DurationMs: time.Since(started).Milliseconds(),
			}
		}
		// Apply non-secret signing environment variables strictly for this job step.
		envKeys := make([]string, 0, len(signingSess.extraEnv))
		for k := range signingSess.extraEnv {
			envKeys = append(envKeys, k)
		}
		sort.Strings(envKeys)
		for _, k := range envKeys {
			cmdEnv = setEnv(cmdEnv, k, signingSess.extraEnv[k])
		}
		cmdStdout = stdoutScrub
		cmdStderr = stderrScrub
	} else {
		cmdStdout = io.MultiWriter(stdoutW, stdoutCap)
		cmdStderr = stderrW
	}

	// Step 6: Snapshot booted simulators / emulators before launch so teardown is job-scoped.
	preSims, preEmus := SnapshotJobDevices(ctx, tool, job.Kind, args, cmdEnv, e.cfg.TeardownRunner)

	// Step 7: Notify Running before launching child process.
	if hooks.OnRunning != nil {
		if err := hooks.OnRunning(ctx); err != nil {
			e.log.Warn("buildrun: report running state failed", "job_id", job.JobID, "err", err)
		}
	}

	timeout := time.Duration(job.TimeoutS) * time.Second
	if timeout <= 0 {
		timeout = job.Kind.DefaultTimeout()
	}
	runCtx, cancelTimeout := context.WithTimeout(ctx, timeout)
	defer cancelTimeout()

	cmd := exec.Command(realBin, args...)
	cmd.Dir = ws.execDir
	cmd.Env = cmdEnv
	cmd.Stdout = cmdStdout
	cmd.Stderr = cmdStderr
	configureProcessGroup(cmd)

	if err := cmd.Start(); err != nil {
		_, _ = fmt.Fprintf(stderrW, "guild-buildd: start %s: %v\n", realBin, err)
		return buildq.FinishReport{
			State:      buildq.StateFailed,
			ExitCode:   1,
			EndReason:  buildq.EndReasonPrepareFailed,
			Summary:    err.Error(),
			DurationMs: time.Since(started).Milliseconds(),
		}
	}
	jobPID := cmd.Process.Pid

	// Wait for completion while monitoring external cancel and timeout.
	waitDone := make(chan error, 1)
	go func() {
		waitDone <- cmd.Wait()
	}()

	var (
		cancelled bool
		timedOut  bool
		waitErr   error
	)

	select {
	case waitErr = <-waitDone:
	case <-hooks.CancelCh:
		cancelled = true
		waitErr = e.stopProcessGroup(cmd, waitDone)
	case <-runCtx.Done():
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			timedOut = true
		} else {
			cancelled = true
		}
		waitErr = e.stopProcessGroup(cmd, waitDone)
	}

	// Step 8: Targeted teardown hygiene — kill process group, stop Gradle daemon, shut down
	// job-booted simulators & emulators, and sweep any detached setsid survivors (C13, WP-113).
	killProcessGroup(cmd)
	tearRep := TeardownJob(context.Background(), JobTeardownScope{
		JobID:         job.JobID,
		Tool:          tool,
		Kind:          job.Kind,
		Args:          args,
		RealBinary:    realBin,
		JobDir:        ws.jobDir,
		GradleHome:    gradleHome,
		Env:           cmdEnv,
		JobPID:        jobPID,
		JobPGID:       jobPID,
		PreSimulators: preSims,
		PreEmulators:  preEmus,
		SurvivorGrace: e.cfg.SurvivorGrace,
		ToolRunner:    e.cfg.TeardownRunner,
		Logger:        e.log,
	})
	if hooks.OnTeardown != nil {
		hooks.OnTeardown(ctx, tearRep)
	}

	// Enforce disk-class Gradle cache cap (8 GiB on disk-small, 15 GiB on disk-normal; MP 21.11).
	if (normTool == "gradle" || normTool == "gradlew") && !e.cfg.DisableCacheCap {
		capCtx, capCancel := context.WithTimeout(context.Background(), 15*time.Second)
		prunedBytes, prunedCount, perr := EnforceGradleCacheCap(capCtx, caches.Gradle, e.caps.GradleCacheCapBytes(), e.deleter)
		capCancel()
		if perr != nil {
			e.log.Warn("buildrun: gradle cache cap enforcement failed", "err", perr)
		} else if prunedCount > 0 {
			e.log.Info("buildrun: pruned gradle cache to cap",
				"job_id", job.JobID,
				"pruned_entries", prunedCount,
				"pruned_bytes", prunedBytes,
				"cap_bytes", e.caps.GradleCacheCapBytes(),
			)
		}
	}

	durMs := time.Since(started).Milliseconds()
	if cancelled {
		return buildq.FinishReport{
			State:      buildq.StateCancelled,
			ExitCode:   130,
			EndReason:  buildq.EndReasonCancelled,
			Summary:    "job cancelled",
			DurationMs: durMs,
		}
	}
	if timedOut {
		_, _ = fmt.Fprintf(stderrW, "guild-buildd: job timed out after %s\n", timeout)
		return buildq.FinishReport{
			State:      buildq.StateTimedOut,
			ExitCode:   124,
			EndReason:  buildq.EndReasonTimedOut,
			Summary:    fmt.Sprintf("job timed out after %s", timeout),
			DurationMs: durMs,
		}
	}

	// Step 9: Collect structured test results BEFORE deferred workspace teardown removes srcDir.
	var declaredReports []TestReportSpec
	if buildCfg != nil {
		declaredReports = buildCfg.TestReports
	}
	var testSummary *TestSummary
	if job.Kind == buildq.KindTest || job.Kind == buildq.KindUITest || len(declaredReports) > 0 || (normTool == "go" && hasArg(args, "-json")) {
		collectCtx, collectCancel := context.WithTimeout(context.Background(), 15*time.Second)
		testSummary = CollectTestResults(
			collectCtx,
			ws.execDir,
			tool,
			args,
			stdoutCap.Bytes(),
			declaredReports,
			started,
			e.cfg.XCResultExporter,
		)
		collectCancel()
		if testSummary != nil && hooks.OnTestSummary != nil {
			hooks.OnTestSummary(ctx, testSummary)
		}
	}

	summaryText := ""
	if testSummary != nil {
		summaryText = testSummary.FormatSummary()
	}

	if waitErr == nil {
		report := buildq.FinishReport{
			State:      buildq.StateSucceeded,
			ExitCode:   0,
			Summary:    summaryText,
			DurationMs: durMs,
		}
		if signingSess != nil {
			signingSess.finalizeSigning(ctx, ws, &report, stdoutScrub, stderrScrub)
			if signingSess.scrubber != nil && report.Summary != "" {
				report.Summary = string(signingSess.scrubber.Scrub(job.JobID, []byte(report.Summary)))
			}
		}
		return report
	}

	exitCode := int32(1)
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		exitCode = int32(exitErr.ExitCode())
	}
	if summaryText == "" {
		summaryText = waitErr.Error()
	}
	if signingSess != nil && signingSess.scrubber != nil && summaryText != "" {
		summaryText = string(signingSess.scrubber.Scrub(job.JobID, []byte(summaryText)))
	}
	return buildq.FinishReport{
		State:      buildq.StateFailed,
		ExitCode:   exitCode,
		Summary:    summaryText,
		DurationMs: durMs,
	}
}

func (e *Executor) loadEffectiveLock() *ToolchainLock {
	if e.cfg.Lock != nil {
		return e.cfg.Lock
	}
	if strings.TrimSpace(e.cfg.LockPath) != "" {
		if loaded, err := LoadToolchainLock(e.cfg.LockPath); err == nil {
			return loaded
		}
	}
	return nil
}

func (e *Executor) resolveJobBinary(
	tool, execDir, repoRoot string,
	lock *ToolchainLock,
	selected *SelectedToolchains,
	selfPath string,
) (string, error) {
	realBin, err := ResolveRealBinary(tool, ResolveOptions{
		LockPath:    e.cfg.LockPath,
		Lock:        lock,
		Selected:    selected,
		ExcludeDirs: e.cfg.ExcludeShimDirs,
		SelfPath:    selfPath,
	})
	if err == nil {
		return realBin, nil
	}
	// Support repository-local `./gradlew` when not pinned to an external wrapper in toolchains.lock.yaml.
	if normalizeToolKey(tool) == "gradlew" {
		for _, base := range []string{execDir, repoRoot} {
			if base == "" {
				continue
			}
			cand := filepath.Join(base, "gradlew")
			if st, serr := os.Stat(cand); serr == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
				return cand, nil
			}
		}
	}
	return "", err
}

func (e *Executor) stopProcessGroup(cmd *exec.Cmd, waitDone <-chan error) error {
	terminateProcessGroup(cmd)
	grace := time.NewTimer(e.cfg.CancelGrace)
	defer grace.Stop()
	select {
	case err := <-waitDone:
		return err
	case <-grace.C:
		killProcessGroup(cmd)
		return <-waitDone
	}
}

type preparedWorkspace struct {
	jobDir    string
	execDir   string
	repoRoot  string
	cleanupFn func()
}

func (e *Executor) prepareWorkspace(ctx context.Context, job *buildq.ClaimedJob) (*preparedWorkspace, error) {
	jobsDir := filepath.Join(e.cfg.WorkRoot, "build", "jobs")
	if err := os.MkdirAll(jobsDir, 0o750); err != nil {
		return nil, fmt.Errorf("create jobs dir: %w", err)
	}
	jobDir := filepath.Join(jobsDir, sanitizePathToken(job.JobID, "job"))
	if err := os.MkdirAll(jobDir, 0o750); err != nil {
		return nil, fmt.Errorf("create job dir: %w", err)
	}

	// Mode A: Git detached worktree (Dev Plan §4.5 step 2, Master Plan 12.3).
	if strings.TrimSpace(job.RepoPath) != "" && strings.TrimSpace(job.SrcCommit) != "" {
		srcDir := filepath.Join(jobDir, "src")
		ws := &preparedWorkspace{
			jobDir:   jobDir,
			repoRoot: srcDir,
			cleanupFn: func() {
				e.teardownWorktree(job.RepoPath, srcDir, jobDir)
			},
		}

		if out, err := runGit(ctx, job.RepoPath, "worktree", "add", "--detach", srcDir, job.SrcCommit); err != nil {
			return ws, fmt.Errorf("git worktree add --detach %s: %w (%s)", job.SrcCommit, err, strings.TrimSpace(out))
		}

		if len(job.Patch) > 0 {
			patchPath := filepath.Join(jobDir, "patch.diff")
			if err := os.WriteFile(patchPath, job.Patch, 0o600); err != nil {
				return ws, fmt.Errorf("write patch file: %w", err)
			}
			out, applyErr := runGit(ctx, srcDir, "apply", "--binary", patchPath)
			_ = os.Remove(patchPath)
			if applyErr != nil {
				return ws, fmt.Errorf("git apply --binary: %w (%s)", applyErr, strings.TrimSpace(out))
			}
		}

		for _, uf := range job.Untracked {
			target, perr := safeJoinUnder(srcDir, uf.Path)
			if perr != nil {
				return ws, fmt.Errorf("unsafe untracked path %q: %w", uf.Path, perr)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
				return ws, fmt.Errorf("mkdir for untracked %q: %w", uf.Path, err)
			}
			mode := os.FileMode(uf.Mode)
			if mode == 0 {
				mode = 0o644
			}
			if err := os.WriteFile(target, uf.Data, mode&0o777); err != nil {
				return ws, fmt.Errorf("write untracked %q: %w", uf.Path, err)
			}
		}

		execDir, err := safeJoinUnder(srcDir, job.CwdRel)
		if err != nil {
			return ws, fmt.Errorf("invalid cwd_rel %q: %w", job.CwdRel, err)
		}
		ws.execDir = execDir
		return ws, nil
	}

	// Mode B: Direct non-git workspace directory (e.g. standalone compile test mode).
	if strings.TrimSpace(job.WorkDir) != "" {
		base, err := filepath.Abs(job.WorkDir)
		if err != nil {
			e.deleteJobDir(jobDir)
			return nil, fmt.Errorf("resolve work_dir: %w", err)
		}
		info, err := os.Stat(base)
		if err != nil || !info.IsDir() {
			e.deleteJobDir(jobDir)
			return nil, fmt.Errorf("work_dir %q is not an accessible directory", base)
		}
		execDir, err := safeJoinUnder(base, job.CwdRel)
		if err != nil {
			e.deleteJobDir(jobDir)
			return nil, fmt.Errorf("invalid cwd_rel %q: %w", job.CwdRel, err)
		}
		return &preparedWorkspace{
			jobDir:   jobDir,
			execDir:  execDir,
			repoRoot: FindRepoRoot(execDir),
			cleanupFn: func() {
				e.deleteJobDir(jobDir)
			},
		}, nil
	}

	e.deleteJobDir(jobDir)
	return nil, errors.New("job has neither repo_path+src_commit nor work_dir")
}

// teardownWorktree cleanly removes the detached git worktree via `git worktree remove --force`
// and removes the job folder via internal/cleanup.Deleter (NEVER calling os.RemoveAll here).
func (e *Executor) teardownWorktree(repoPath, srcDir, jobDir string) {
	tearCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if _, err := os.Stat(srcDir); err == nil {
		if out, err := runGit(tearCtx, repoPath, "worktree", "remove", "--force", srcDir); err != nil {
			e.log.Warn("buildrun: git worktree remove failed", "src", srcDir, "err", err, "out", strings.TrimSpace(out))
		}
		_, _ = runGit(tearCtx, repoPath, "worktree", "prune")
	}
	e.deleteJobDir(jobDir)
}

func (e *Executor) deleteJobDir(jobDir string) {
	tearCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if e.deleter != nil {
		if err := e.deleter.Delete(tearCtx, jobDir); err != nil && !errors.Is(err, os.ErrNotExist) {
			e.log.Warn("buildrun: cleanup deleter failed on job dir", "dir", jobDir, "err", err)
		}
	} else {
		_ = os.Remove(jobDir)
	}
}

func (e *Executor) buildCleanEnv(
	caches CacheLayout,
	lock *ToolchainLock,
	selected *SelectedToolchains,
	tunedEnv map[string]string,
	overrideEnv map[string]string,
	jobID string,
) []string {
	// Strip Guild Hall shim/turn tokens and provider/secret variables (Master Plan C13).
	var out []string
	var rawPath string
	for _, kv := range os.Environ() {
		eq := strings.IndexByte(kv, '=')
		if eq <= 0 {
			continue
		}
		k := kv[:eq]
		v := kv[eq+1:]
		if k == "PATH" {
			rawPath = v
			continue
		}
		if shouldStripEnvKey(k) {
			continue
		}
		out = append(out, kv)
	}

	cleanPath := FilterShimPATH(rawPath, e.cfg.ExcludeShimDirs...)
	var prependDirs []string
	seenDir := make(map[string]bool)
	addPathDir := func(d string) {
		d = strings.TrimSpace(d)
		if d == "" || d == "." || seenDir[d] {
			return
		}
		seenDir[d] = true
		prependDirs = append(prependDirs, d)
	}

	// Selected project toolchain bin dirs come first, followed by lockfile tool dirs.
	if selected != nil {
		for _, d := range selected.PathDirs {
			addPathDir(d)
		}
	}
	if lock != nil {
		keys := make([]string, 0, len(lock.Tools))
		for k := range lock.Tools {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			entry := lock.Tools[k]
			if strings.TrimSpace(entry.BinDir) != "" {
				addPathDir(entry.BinDir)
			}
			if p := strings.TrimSpace(entry.Path); p != "" {
				addPathDir(filepath.Dir(p))
			}
		}
	}
	if len(prependDirs) > 0 {
		if cleanPath != "" {
			cleanPath = strings.Join(prependDirs, string(os.PathListSeparator)) + string(os.PathListSeparator) + cleanPath
		} else {
			cleanPath = strings.Join(prependDirs, string(os.PathListSeparator))
		}
	}
	out = append(out, "PATH="+cleanPath)

	// Shared caches + clean HOME (Master Plan C13, Dev Plan §4.5 step 4).
	out = caches.ApplyCacheEnv(out)

	// Selected toolchain environment variables (DEVELOPER_DIR, JAVA_HOME, ANDROID_HOME, GOROOT).
	if selected != nil {
		keys := make([]string, 0, len(selected.Env))
		for k := range selected.Env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if !shouldStripEnvKey(k) {
				out = setEnv(out, k, selected.Env[k])
			}
		}
	}

	// Non-secret tool overrides from `.guildhall/build.yml`.
	for k, v := range overrideEnv {
		if !shouldStripEnvKey(k) {
			out = setEnv(out, k, v)
		}
	}

	// Authoritative profile tuning env vars (GRADLE_USER_HOME, GRADLE_OPTS, GOMAXPROCS, CARGO_BUILD_JOBS).
	for k, v := range tunedEnv {
		out = setEnv(out, k, v)
	}

	// Job-scoping non-secret marker inherited by children and detached daemons for teardown hygiene.
	if strings.TrimSpace(jobID) != "" {
		out = setEnv(out, "GUILDHALL_JOB_ID", strings.TrimSpace(jobID))
	}

	return out
}

func shouldStripEnvKey(k string) bool {
	up := strings.ToUpper(k)
	switch {
	case strings.HasPrefix(up, "GUILDHALL_TURN_TOKEN"),
		strings.HasPrefix(up, "GUILDHALL_CMD_DEADLINE"),
		strings.HasPrefix(up, "GUILDHALL_SHIM_"),
		strings.HasPrefix(up, "GUILDHALL_BUILD_SOCKET"),
		strings.HasPrefix(up, "GUILDHALL_REAL_"),
		strings.HasPrefix(up, "ANTHROPIC_"),
		strings.HasPrefix(up, "OPENAI_"),
		strings.HasPrefix(up, "GEMINI_"),
		strings.HasPrefix(up, "CLAUDE_"),
		strings.HasPrefix(up, "CODEX_"),
		strings.HasPrefix(up, "FEISHU_"),
		strings.HasPrefix(up, "GITHUB_TOKEN"),
		strings.HasSuffix(up, "_API_KEY"),
		strings.HasSuffix(up, "_SECRET"),
		strings.HasSuffix(up, "_SECRET_KEY"):
		return true
	default:
		return false
	}
}

func setEnv(env []string, key, val string) []string {
	prefix := key + "="
	for i, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			env[i] = prefix + val
			return env
		}
	}
	return append(env, prefix+val)
}

func resolveJobInvocation(job *buildq.ClaimedJob) (string, []string) {
	if strings.TrimSpace(job.Tool) != "" {
		return strings.TrimSpace(job.Tool), append([]string(nil), job.Args...)
	}
	toks := buildq.SplitCommand(job.Cmd)
	if len(toks) == 0 {
		return "", nil
	}
	return toks[0], toks[1:]
}

func parseJobToolchainSpec(spec string) map[string]string {
	out := make(map[string]string)
	for _, part := range strings.FieldsFunc(spec, func(r rune) bool { return r == ',' || r == ';' || r == ' ' }) {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		var k, v string
		if a, b, ok := strings.Cut(part, "="); ok {
			k, v = a, b
		} else if a, b, ok := strings.Cut(part, "@"); ok {
			k, v = a, b
		} else if a, b, ok := strings.Cut(part, ":"); ok {
			k, v = a, b
		}
		if strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
			out[canonicalToolchainKey(k)] = strings.TrimSpace(v)
		}
	}
	return out
}

func inferProjectKey(job *buildq.ClaimedJob, repoRoot string) string {
	if strings.TrimSpace(job.RepoPath) != "" {
		base := filepath.Base(filepath.Clean(job.RepoPath))
		base = strings.TrimSuffix(base, ".git")
		if base != "" && base != "." {
			return base
		}
	}
	if strings.TrimSpace(repoRoot) != "" {
		base := filepath.Base(filepath.Clean(repoRoot))
		if base != "" && base != "." {
			return base
		}
	}
	return "default"
}

func inferBranchKey(ctx context.Context, repoPath string) string {
	if strings.TrimSpace(repoPath) == "" {
		return "default"
	}
	out, err := runGit(ctx, repoPath, "symbolic-ref", "--short", "HEAD")
	if err != nil {
		return "default"
	}
	return strings.TrimSpace(out)
}

func safeJoinUnder(root, rel string) (string, error) {
	cleanRoot := filepath.Clean(root)
	if strings.TrimSpace(rel) == "" || rel == "." {
		return cleanRoot, nil
	}
	if filepath.IsAbs(rel) {
		return "", errors.New("path must be relative")
	}
	joined := filepath.Clean(filepath.Join(cleanRoot, filepath.FromSlash(rel)))
	if joined == cleanRoot {
		return joined, nil
	}
	if !strings.HasPrefix(joined, cleanRoot+string(filepath.Separator)) {
		return "", errors.New("path escapes workspace root")
	}
	return joined, nil
}

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	return buf.String(), err
}

type boundedBuffer struct {
	mu  sync.Mutex
	max int
	buf bytes.Buffer
}

func newBoundedBuffer(maxBytes int) *boundedBuffer {
	return &boundedBuffer{max: maxBytes}
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	rem := b.max - b.buf.Len()
	if rem > 0 {
		if len(p) <= rem {
			_, _ = b.buf.Write(p)
		} else {
			_, _ = b.buf.Write(p[:rem])
		}
	}
	return len(p), nil
}

func (b *boundedBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.buf.Bytes()...)
}
