package node

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/buildrun"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/nodes"
)

// JobCallbacks delivers live job lifecycle updates from JobRunner back to the WebSocket Agent.
type JobCallbacks struct {
	OnProgress    func(ctx context.Context, phase v1.JobPhase, label string)
	OnLogChunk    func(ctx context.Context, chunk buildq.LogChunk) error
	OnTestSummary func(ctx context.Context, summary *buildrun.TestSummary)
	OnTeardown    func(ctx context.Context, report buildrun.TeardownReport)
}

// JobRunResult is the completed output of running one offered JobSpec on the node.
type JobRunResult struct {
	Result      *v1.JobResult
	CachedRepo  *v1.CachedRepo
	Teardown    buildrun.TeardownReport
	TestSummary *buildrun.TestSummary
	CachePruned CachePruneResult
	JobDirClean bool
}

// JobRunner executes a single accepted build job in an isolated workspace under
// `<home>/jobs/<job_id>/src`, delegating execution, profile tuning, log batching, structured test
// result parsing, and simulator/emulator/daemon teardown to `internal/buildrun`.
type JobRunner struct {
	layout           Layout
	nodeID           string
	hubBaseURL       string
	caps             limits.Caps
	lock             *buildrun.ToolchainLock
	deleter          buildrun.Deleter
	cache            *CacheManager
	logBatchInterval time.Duration
	teardownRunner   buildrun.TeardownToolRunner
	xcresultExporter buildrun.XCResultExporter
	maxBundleBytes   int64
	maxArtifactBytes int64
	maxJobArtifacts  int64
	logger           *slog.Logger
}

// JobRunnerConfig configures a JobRunner.
type JobRunnerConfig struct {
	Layout           Layout
	NodeID           string
	HubBaseURL       string
	Caps             limits.Caps
	Lock             *buildrun.ToolchainLock
	Deleter          buildrun.Deleter
	Cache            *CacheManager
	LogBatchInterval time.Duration
	TeardownRunner   buildrun.TeardownToolRunner
	XCResultExporter buildrun.XCResultExporter
	MaxBundleBytes   int64
	MaxArtifactBytes int64
	MaxJobArtifacts  int64
	Logger           *slog.Logger
}

// NewJobRunner builds a JobRunner for node job execution.
func NewJobRunner(cfg JobRunnerConfig) (*JobRunner, error) {
	if cfg.Deleter == nil {
		d, err := NewNodeDeleter(cfg.Layout.Home, cfg.Logger)
		if err != nil {
			return nil, err
		}
		cfg.Deleter = d
	}
	if cfg.Cache == nil {
		cfg.Cache = NewCacheManager(cfg.Layout, DefaultCacheCapBytes, cfg.Deleter)
	}
	if cfg.LogBatchInterval <= 0 {
		cfg.LogBatchInterval = DefaultLogBatchInterval
	}
	if cfg.MaxBundleBytes <= 0 {
		cfg.MaxBundleBytes = DefaultMaxBundleBytes
	}
	if cfg.MaxArtifactBytes <= 0 {
		cfg.MaxArtifactBytes = DefaultMaxArtifactBytes
	}
	if cfg.MaxJobArtifacts <= 0 {
		cfg.MaxJobArtifacts = DefaultMaxJobArtifacts
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	return &JobRunner{
		layout:           cfg.Layout,
		nodeID:           cfg.NodeID,
		hubBaseURL:       cfg.HubBaseURL,
		caps:             buildrun.EffectiveCaps(cfg.Caps),
		lock:             cfg.Lock,
		deleter:          cfg.Deleter,
		cache:            cfg.Cache,
		logBatchInterval: cfg.LogBatchInterval,
		teardownRunner:   cfg.TeardownRunner,
		xcresultExporter: cfg.XCResultExporter,
		maxBundleBytes:   cfg.MaxBundleBytes,
		maxArtifactBytes: cfg.MaxArtifactBytes,
		maxJobArtifacts:  cfg.MaxJobArtifacts,
		logger:           cfg.Logger,
	}, nil
}

// Run executes spec end-to-end:
//  1. PREPARE: fetches git bundle + optional patch, verifies SHA-256 and `git bundle verify`,
//     checks out detached worktree under `<home>/jobs/<job_id>/src`.
//  2. RUN: runs `buildrun.Executor` with profile tuning, 200 ms scrubbed logs, parsers, and
//     device/daemon teardown.
//  3. COLLECT: gathers files matching `spec.ArtifactGlobs` and uploads with `X-Guild-SHA256`.
//  4. TEARDOWN: removes worktree and `<home>/jobs/<job_id>` completely via `cleanup.Deleter`,
//     updates cached repo tips, and enforces the 30 GiB LRU cache cap BEFORE returning `JobResult`.
func (r *JobRunner) Run(
	ctx context.Context,
	spec *v1.JobSpec,
	httpClient *http.Client,
	cancelCh <-chan struct{},
	cb JobCallbacks,
) JobRunResult {
	jobID := strings.TrimSpace(spec.GetJobId())
	safeJobID := sanitizePathID(jobID, "job")
	jobDir := filepath.Join(r.layout.JobsDir, safeJobID)
	srcDir := filepath.Join(jobDir, "src")

	var (
		mirrorPath string
		worktreeUp bool
		cleaned    bool
	)

	cleanupJobWorkspace := func() {
		if cleaned {
			return
		}
		cleaned = true
		tearCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		if worktreeUp && mirrorPath != "" {
			if out, err := runGitCmd(tearCtx, mirrorPath, "worktree", "remove", "--force", srcDir); err != nil {
				r.logger.Warn("node: git worktree remove failed", "job_id", jobID, "err", err, "out", strings.TrimSpace(out))
			}
			_, _ = runGitCmd(tearCtx, mirrorPath, "worktree", "prune")
		}
		if err := r.deleter.Delete(tearCtx, jobDir); err != nil && !errors.Is(err, os.ErrNotExist) {
			r.logger.Warn("node: delete job workspace failed", "job_id", jobID, "dir", jobDir, "err", err)
		}
	}
	// Safety net: guarantee `<home>/jobs/<job_id>` is removed even on panic or early return.
	defer cleanupJobWorkspace()

	emitProgress := func(phase v1.JobPhase, label string) {
		if cb.OnProgress != nil {
			cb.OnProgress(ctx, phase, label)
		}
	}

	// Phase 1: PREPARE
	emitProgress(v1.JobPhase_JOB_PHASE_PREPARE, "preparing workspace")
	if err := os.MkdirAll(jobDir, 0o750); err != nil {
		return r.failedResult(jobID, 1, buildq.EndReasonPrepareFailed, fmt.Sprintf("create job dir: %v", err), cleanupJobWorkspace, jobDir)
	}

	repoID := strings.TrimSpace(spec.GetRepoId())
	commit := strings.TrimSpace(spec.GetCommit())
	var cachedRepo *v1.CachedRepo

	if commit != "" {
		if repoID == "" {
			repoID = "default"
		}
		bundleFile := filepath.Join(jobDir, "source.bundle")
		if _, _, err := DownloadBundleResumable(
			ctx, httpClient, r.hubBaseURL, jobID, bundleFile, spec.GetBundleSha256(), r.maxBundleBytes,
		); err != nil {
			endReason := "transfer_failed"
			if errors.Is(err, nodes.ErrBundleTooLarge) {
				endReason = "bundle_too_large"
			}
			return r.failedResult(jobID, 1, endReason, err.Error(), cleanupJobWorkspace, jobDir)
		}

		mirrorPath = r.cache.RepoMirrorPath(repoID)
		if err := ensureBareMirror(ctx, mirrorPath); err != nil {
			_ = os.Remove(bundleFile)
			return r.failedResult(jobID, 1, buildq.EndReasonPrepareFailed, err.Error(), cleanupJobWorkspace, jobDir)
		}

		// Verify bundle integrity against the target mirror before fetching (§20.7).
		if out, err := runGitCmd(ctx, mirrorPath, "bundle", "verify", bundleFile); err != nil {
			_ = os.Remove(bundleFile)
			return r.failedResult(jobID, 1, "transfer_failed",
				fmt.Sprintf("git bundle verify failed: %v (%s)", err, strings.TrimSpace(out)), cleanupJobWorkspace, jobDir)
		}

		jobRef := "refs/guildhall/jobs/" + safeJobID
		if _, err := runGitCmd(ctx, mirrorPath, "fetch", "--no-tags", bundleFile, jobRef+":"+jobRef); err != nil {
			// Fallback: fetch all refs contained in the bundle if ref name differs.
			if out2, err2 := runGitCmd(ctx, mirrorPath, "fetch", "--no-tags", bundleFile, "+refs/*:refs/guildhall/imported/*"); err2 != nil {
				_ = os.Remove(bundleFile)
				return r.failedResult(jobID, 1, buildq.EndReasonPrepareFailed,
					fmt.Sprintf("git fetch bundle failed: %v (%s)", err2, strings.TrimSpace(out2)), cleanupJobWorkspace, jobDir)
			}
		}
		_ = os.Remove(bundleFile)

		if out, err := runGitCmd(ctx, mirrorPath, "worktree", "add", "--detach", srcDir, commit); err != nil {
			return r.failedResult(jobID, 1, buildq.EndReasonPrepareFailed,
				fmt.Sprintf("git worktree add --detach %s: %v (%s)", commit, err, strings.TrimSpace(out)), cleanupJobWorkspace, jobDir)
		}
		worktreeUp = true
		r.cache.TouchRepoMirror(repoID, time.Now())

		// Clean temporary fetch ref while keeping the commit reachable under a rolling cache ref.
		cacheRef := fmt.Sprintf("refs/guildhall/cache/%s", safeJobID)
		_, _ = runGitCmd(ctx, mirrorPath, "update-ref", cacheRef, commit)
		_, _ = runGitCmd(ctx, mirrorPath, "update-ref", "-d", jobRef)

		if tips := RepoTips(ctx, mirrorPath); len(tips) > 0 {
			cachedRepo = &v1.CachedRepo{RepoId: repoID, Tips: tips}
		}
	} else {
		if err := os.MkdirAll(srcDir, 0o750); err != nil {
			return r.failedResult(jobID, 1, buildq.EndReasonPrepareFailed, fmt.Sprintf("create src dir: %v", err), cleanupJobWorkspace, jobDir)
		}
	}

	// Optional shim uncommitted patch (`git apply --binary`).
	if patchBlob := strings.TrimSpace(spec.GetPatchBlob()); patchBlob != "" {
		patchBytes, err := DownloadPatchVerified(ctx, httpClient, r.hubBaseURL, jobID, patchBlob, 64<<20)
		if err != nil {
			return r.failedResult(jobID, 1, "transfer_failed", err.Error(), cleanupJobWorkspace, jobDir)
		}
		if len(patchBytes) > 0 {
			patchFile := filepath.Join(jobDir, "job.patch")
			if err := os.WriteFile(patchFile, patchBytes, 0o600); err != nil {
				return r.failedResult(jobID, 1, buildq.EndReasonPrepareFailed, fmt.Sprintf("write patch: %v", err), cleanupJobWorkspace, jobDir)
			}
			out, applyErr := runGitCmd(ctx, srcDir, "apply", "--binary", patchFile)
			_ = os.Remove(patchFile)
			if applyErr != nil {
				return r.failedResult(jobID, 1, buildq.EndReasonPrepareFailed,
					fmt.Sprintf("git apply --binary: %v (%s)", applyErr, strings.TrimSpace(out)), cleanupJobWorkspace, jobDir)
			}
		}
	}

	execDir, err := safeSubdir(srcDir, spec.GetCwdRel())
	if err != nil {
		return r.failedResult(jobID, 1, buildq.EndReasonPrepareFailed, fmt.Sprintf("invalid cwd_rel: %v", err), cleanupJobWorkspace, jobDir)
	}

	// Phase 2: RUN (via shared internal/buildrun.Executor)
	emitProgress(v1.JobPhase_JOB_PHASE_RUN, "running job")

	executor, err := buildrun.NewExecutor(buildrun.ExecutorConfig{
		WorkRoot:         r.layout.ExecDir,
		CacheRoot:        r.layout.CacheDir,
		Caps:             r.caps,
		Lock:             r.lock,
		LogBatchInterval: r.logBatchInterval,
		Deleter:          r.deleter,
		TeardownRunner:   r.teardownRunner,
		XCResultExporter: r.xcresultExporter,
		DisableCacheCap:  true, // Node enforces the unified 30 GiB LRU cache cap below.
		Logger:           r.logger,
	})
	if err != nil {
		return r.failedResult(jobID, 1, buildq.EndReasonPrepareFailed, fmt.Sprintf("init buildrun executor: %v", err), cleanupJobWorkspace, jobDir)
	}

	claimed := buildClaimedJob(spec, r.nodeID, srcDir, r.lock)

	var (
		capturedSummary  *buildrun.TestSummary
		capturedTeardown buildrun.TeardownReport
	)
	report := executor.Execute(ctx, claimed, buildrun.ExecutionHooks{
		OnLogChunk: cb.OnLogChunk,
		OnTestSummary: func(hctx context.Context, sum *buildrun.TestSummary) {
			capturedSummary = sum
			if cb.OnTestSummary != nil {
				cb.OnTestSummary(hctx, sum)
			}
		},
		OnTeardown: func(hctx context.Context, rep buildrun.TeardownReport) {
			capturedTeardown = rep
			if cb.OnTeardown != nil {
				cb.OnTeardown(hctx, rep)
			}
		},
		CancelCh: cancelCh,
	})

	// Phase 3: COLLECT (before removing <home>/jobs/<job_id>/src!)
	var uploadedArtifacts []*v1.Artifact
	var artifactErr error
	if len(spec.GetArtifactGlobs()) > 0 && report.State != buildq.StateCancelled {
		emitProgress(v1.JobPhase_JOB_PHASE_COLLECT, "collecting artifacts")
		collected, cerr := CollectArtifacts(srcDir, execDir, spec.GetArtifactGlobs())
		if cerr != nil {
			artifactErr = cerr
		} else {
			var totalUploaded int64
			for _, art := range collected {
				if totalUploaded+art.SizeBytes > r.maxJobArtifacts {
					artifactErr = fmt.Errorf("per-job artifact total exceeds %d bytes", r.maxJobArtifacts)
					break
				}
				sha, sz, uerr := UploadArtifactFile(
					ctx, httpClient, r.hubBaseURL, jobID, art.UploadName, art.AbsPath, r.maxArtifactBytes,
				)
				if uerr != nil {
					artifactErr = uerr
					break
				}
				totalUploaded += sz
				uploadedArtifacts = append(uploadedArtifacts, &v1.Artifact{
					Name:           art.UploadName,
					Sha256:         sha,
					SizeBytes:      sz,
					RetentionClass: blob.ClassArtifact,
				})
			}
		}
	}

	// Phase 4: TEARDOWN — remove ephemeral `<home>/jobs/<job_id>` and enforce 30 GiB LRU cache cap
	// BEFORE delivering JobResult to the hub!
	emitProgress(v1.JobPhase_JOB_PHASE_TEARDOWN, "cleaning workspace")
	cleanupJobWorkspace()
	_, statErr := os.Stat(jobDir)
	jobDirClean := errors.Is(statErr, os.ErrNotExist)

	pruneCtx, pruneCancel := context.WithTimeout(context.Background(), 30*time.Second)
	cachePruned, perr := r.cache.PruneToCap(pruneCtx, repoID)
	pruneCancel()
	if perr != nil {
		r.logger.Warn("node: LRU cache prune failed", "job_id", jobID, "err", perr)
	}

	outcome := outcomeFromBuildqState(report.State)
	exitCode := report.ExitCode
	summary := report.Summary
	endReason := report.EndReason

	if artifactErr != nil && outcome == v1.NodeJobOutcome_NODE_JOB_OUTCOME_SUCCEEDED {
		outcome = v1.NodeJobOutcome_NODE_JOB_OUTCOME_FAILED
		exitCode = 1
		endReason = "artifact_upload_failed"
		summary = fmt.Sprintf("artifact upload failed: %v", artifactErr)
	}

	return JobRunResult{
		Result: &v1.JobResult{
			JobId:     jobID,
			ExitCode:  exitCode,
			Outcome:   outcome,
			Summary:   summary,
			Artifacts: uploadedArtifacts,
			EndReason: endReason,
		},
		CachedRepo:  cachedRepo,
		Teardown:    capturedTeardown,
		TestSummary: capturedSummary,
		CachePruned: cachePruned,
		JobDirClean: jobDirClean,
	}
}

func (r *JobRunner) failedResult(
	jobID string,
	exitCode int32,
	endReason string,
	summary string,
	cleanupFn func(),
	jobDir string,
) JobRunResult {
	cleanupFn()
	_, statErr := os.Stat(jobDir)
	return JobRunResult{
		Result: &v1.JobResult{
			JobId:     jobID,
			ExitCode:  exitCode,
			Outcome:   v1.NodeJobOutcome_NODE_JOB_OUTCOME_FAILED,
			Summary:   summary,
			EndReason: endReason,
		},
		JobDirClean: errors.Is(statErr, os.ErrNotExist),
	}
}

func buildClaimedJob(spec *v1.JobSpec, nodeID, srcDir string, lock *buildrun.ToolchainLock) *buildq.ClaimedJob {
	cmdStr := strings.TrimSpace(spec.GetCommand())
	var (
		tool string
		args []string
	)
	if needsShellWrap(cmdStr) {
		tool = "/bin/sh"
		args = []string{"-c", cmdStr}
	}

	// Only forward toolchain pins to buildrun when lock has entries so probed/lockfile paths
	// (e.g. DEVELOPER_DIR) are wired cleanly while synthetic test environments still execute.
	var tcParts []string
	if lock != nil && len(spec.GetToolchainPins()) > 0 {
		keys := make([]string, 0, len(spec.GetToolchainPins()))
		for k := range spec.GetToolchainPins() {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			v := strings.TrimSpace(spec.GetToolchainPins()[k])
			if v == "" {
				continue
			}
			if _, ok := lock.LookupVersion(k, v); ok {
				tcParts = append(tcParts, k+"="+v)
			}
		}
	}

	return &buildq.ClaimedJob{
		JobID:     spec.GetJobId(),
		Kind:      protoKindToBuildq(spec.GetKind()),
		Tool:      tool,
		Args:      args,
		Cmd:       cmdStr,
		WorkDir:   srcDir,
		CwdRel:    spec.GetCwdRel(),
		Toolchain: strings.Join(tcParts, ","),
		TimeoutS:  spec.GetTimeoutS(),
		Route:     buildq.RouteNodePrefix + nodeID,
	}
}

// needsShellWrap detects shell pipelines/compounds (`&&`, `||`, `;`, `|`, `>`, `$`) when the
// command is not already invoking a shell or a known single-binary build tool.
func needsShellWrap(cmdStr string) bool {
	toks := buildq.SplitCommand(cmdStr)
	if len(toks) == 0 {
		return false
	}
	first := filepath.Base(toks[0])
	switch first {
	case "sh", "bash", "zsh", "xcodebuild", "gradle", "gradlew", "swift", "go", "cargo", "xcrun", "dotnet", "msbuild":
		return false
	}
	return strings.ContainsAny(cmdStr, ";|><&`$")
}

func ensureBareMirror(ctx context.Context, mirrorPath string) error {
	if _, err := os.Stat(filepath.Join(mirrorPath, "HEAD")); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(mirrorPath), 0o750); err != nil {
		return fmt.Errorf("create repos cache dir: %w", err)
	}
	if out, err := runGitCmd(ctx, filepath.Dir(mirrorPath), "init", "--bare", mirrorPath); err != nil {
		return fmt.Errorf("git init --bare %q: %w (%s)", mirrorPath, err, strings.TrimSpace(out))
	}
	return nil
}

func runGitCmd(ctx context.Context, dir string, args ...string) (string, error) {
	full := append([]string{"-C", dir}, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	return buf.String(), err
}

func safeSubdir(root, rel string) (string, error) {
	cleanRoot := filepath.Clean(root)
	trimmed := strings.TrimSpace(rel)
	if trimmed == "" || trimmed == "." {
		return cleanRoot, nil
	}
	if filepath.IsAbs(trimmed) {
		return "", errors.New("path must be relative")
	}
	joined := filepath.Clean(filepath.Join(cleanRoot, filepath.FromSlash(trimmed)))
	if joined == cleanRoot {
		return joined, nil
	}
	if !strings.HasPrefix(joined, cleanRoot+string(filepath.Separator)) {
		return "", errors.New("path escapes job source root")
	}
	return joined, nil
}

func protoKindToBuildq(k v1.JobKind) buildq.Kind {
	switch k {
	case v1.JobKind_JOB_KIND_COMPILE:
		return buildq.KindCompile
	case v1.JobKind_JOB_KIND_TEST:
		return buildq.KindTest
	case v1.JobKind_JOB_KIND_UI_TEST:
		return buildq.KindUITest
	case v1.JobKind_JOB_KIND_PACKAGE:
		return buildq.KindPackage
	case v1.JobKind_JOB_KIND_PACKAGE_PREVIEW:
		return buildq.KindPackagePreview
	case v1.JobKind_JOB_KIND_WINDOWS:
		return buildq.KindWindows
	case v1.JobKind_JOB_KIND_MAINTENANCE:
		return buildq.KindMaintenance
	case v1.JobKind_JOB_KIND_RELEASE:
		return buildq.KindRelease
	case v1.JobKind_JOB_KIND_UPLOAD:
		return buildq.KindUpload
	case v1.JobKind_JOB_KIND_SIGNING_MAINTENANCE:
		return buildq.KindSigningMaintenance
	default:
		return buildq.KindCompile
	}
}

func outcomeFromBuildqState(s buildq.State) v1.NodeJobOutcome {
	switch s {
	case buildq.StateSucceeded:
		return v1.NodeJobOutcome_NODE_JOB_OUTCOME_SUCCEEDED
	case buildq.StateCancelled:
		return v1.NodeJobOutcome_NODE_JOB_OUTCOME_CANCELLED
	case buildq.StateTimedOut:
		return v1.NodeJobOutcome_NODE_JOB_OUTCOME_TIMED_OUT
	default:
		return v1.NodeJobOutcome_NODE_JOB_OUTCOME_FAILED
	}
}
