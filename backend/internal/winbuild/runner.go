package winbuild

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// SignRequest is passed to SignToolFunc to sign one build artifact using an ephemeral PFX.
type SignRequest struct {
	ArtifactPath string
	PFXPath      string
	Password     string
	TimestampURL string
	Description  string
	Verify       bool
	WorkDir      string
}

// SignToolFunc signs an artifact with an ephemeral PFX (defaults to `signtool.exe`; injectable for tests).
type SignToolFunc func(ctx context.Context, req SignRequest) (output string, err error)

// CommandExecFunc optionally overrides real subprocess execution for deterministic unit tests.
type CommandExecFunc func(ctx context.Context, spec ExecSpec) (exitCode int32, err error)

// ExecSpec describes the command, working directory, environment, and scrubbed log writers.
type ExecSpec struct {
	Tool   string
	Args   []string
	Dir    string
	Env    []string
	Stdout io.Writer
	Stderr io.Writer
}

// RunnerConfig configures the shared Windows/node job Runner (used by BOTH `cmd/guild-winagent`
// and node-mode `cmd/guild-buildd` per WP-118 [DC]).
type RunnerConfig struct {
	WorkDir          string
	CacheDir         string
	TrustedSigning   bool
	SignTool         SignToolFunc
	CommandExec      CommandExecFunc
	ArchiveLimits    ArchiveLimits
	MaxArtifactBytes int64
	MaxJobArtifacts  int64
	LogBatchInterval time.Duration
	Logger           *slog.Logger
}

// Runner executes build jobs inside ephemeral per-job workspaces, streaming scrubbed stdout/stderr,
// parsing TRX test results, running optional MSIX packaging and ephemeral trusted signing,
// collecting artifacts + SHA-256 digests, and tearing down the workspace safely without os.RemoveAll.
type Runner struct {
	cfg      RunnerConfig
	workRoot string
	logger   *slog.Logger
}

// NewRunner initializes a Runner rooted at cfg.WorkDir.
func NewRunner(cfg RunnerConfig) (*Runner, error) {
	workDir := strings.TrimSpace(cfg.WorkDir)
	if workDir == "" {
		workDir = filepath.Join(os.TempDir(), "guildhall-winbuild")
	}
	absWork, err := filepath.Abs(workDir)
	if err != nil {
		return nil, fmt.Errorf("winbuild: resolve work dir: %w", err)
	}
	if err := os.MkdirAll(absWork, 0o750); err != nil {
		return nil, fmt.Errorf("winbuild: create work dir %q: %w", absWork, err)
	}
	if cfg.CacheDir != "" {
		if err := os.MkdirAll(cfg.CacheDir, 0o750); err != nil {
			return nil, fmt.Errorf("winbuild: create cache dir %q: %w", cfg.CacheDir, err)
		}
	}
	if cfg.MaxArtifactBytes <= 0 {
		cfg.MaxArtifactBytes = DefaultMaxArtifactBytes
	}
	if cfg.MaxJobArtifacts <= 0 {
		cfg.MaxJobArtifacts = DefaultMaxJobArtifacts
	}
	if cfg.LogBatchInterval <= 0 {
		cfg.LogBatchInterval = DefaultLogBatchInterval
	}
	cfg.ArchiveLimits = cfg.ArchiveLimits.withDefaults()
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Runner{
		cfg:      cfg,
		workRoot: absWork,
		logger:   logger,
	}, nil
}

// WorkRoot returns the absolute root directory containing ephemeral per-job directories.
func (r *Runner) WorkRoot() string { return r.workRoot }

// TrustedSigning reports whether this Runner is permitted to receive ephemeral signing material.
func (r *Runner) TrustedSigning() bool { return r.cfg.TrustedSigning }

// Execute runs req in an isolated ephemeral workspace, either unpacking srcTarGz or using
// req.SourceDir when provided by `guild-buildd --node`. Ephemeral workspaces and any signing
// files are ALWAYS wiped and removed before Execute returns.
func (r *Runner) Execute(ctx context.Context, req JobRequest, srcTarGz io.Reader, hooks RunHooks) (*JobResult, error) {
	started := time.Now()
	jobID := strings.TrimSpace(req.JobID)
	if jobID == "" {
		jobID = fmt.Sprintf("job_%d", started.UTC().UnixNano())
	}

	// Ensure any incoming ephemeral signing material is ALWAYS zeroed in memory before return.
	if req.Signing != nil {
		defer req.Signing.Zero()
	}

	// Strict R9 / WP-118 signing guard: never accept signing material unless trusted_signing == true.
	if req.Signing != nil || req.TrustedSigning {
		if !r.cfg.TrustedSigning {
			return &JobResult{
				JobID:          jobID,
				ExitCode:       1,
				Outcome:        OutcomeFailed,
				EndReason:      ReasonSigningNotAllowed,
				Summary:        "signing is not allowed on this runner (trusted_signing is false)",
				DurationMs:     time.Since(started).Milliseconds(),
				WorkspaceClean: true,
			}, &ReasonError{Reason: ReasonSigningNotAllowed, Message: "runner is not marked trusted_signing", Cause: ErrSigningNotAllowed}
		}
	}

	scrubber := NewLogScrubber()
	if req.Signing != nil && req.Signing.Password != "" {
		scrubber.AddSecret(req.Signing.Password)
	}

	safeID := SanitizeFilePart(jobID, "job")
	jobDir := filepath.Join(r.workRoot, fmt.Sprintf("%s-%d", safeID, started.UnixNano()))
	srcDir := filepath.Join(jobDir, "src")
	signDir := filepath.Join(jobDir, "sign")
	ownSrcDir := true

	if strings.TrimSpace(req.SourceDir) != "" {
		absSrc, err := filepath.Abs(req.SourceDir)
		if err != nil {
			return nil, fmt.Errorf("winbuild: resolve source_dir: %w", err)
		}
		srcDir = absSrc
		ownSrcDir = false
	}

	if err := os.MkdirAll(jobDir, 0o750); err != nil {
		return nil, fmt.Errorf("winbuild: create job dir: %w", err)
	}

	cleaned := false
	cleanupWorkspace := func() bool {
		if cleaned {
			_, serr := os.Stat(jobDir)
			return errors.Is(serr, os.ErrNotExist)
		}
		cleaned = true
		// Zero-and-unlink any files inside signDir first before removing jobDir.
		wipeDirContents(signDir)
		if err := SafeRemoveTree(r.workRoot, jobDir); err != nil {
			r.logger.Warn("winbuild: cleanup job dir failed", "job_id", jobID, "dir", jobDir, "err", err)
		}
		_, serr := os.Stat(jobDir)
		return errors.Is(serr, os.ErrNotExist)
	}
	defer cleanupWorkspace()

	// 1. Unpack source tarball when provided.
	if ownSrcDir {
		if err := os.MkdirAll(srcDir, 0o750); err != nil {
			return nil, fmt.Errorf("winbuild: create src dir: %w", err)
		}
		if srcTarGz != nil {
			if _, err := ExtractSourceArchive(srcTarGz, srcDir, r.cfg.ArchiveLimits); err != nil {
				wsClean := cleanupWorkspace()
				return &JobResult{
					JobID:          jobID,
					ExitCode:       1,
					Outcome:        OutcomeFailed,
					EndReason:      ReasonPrepareFailed,
					Summary:        fmt.Sprintf("source archive extract failed: %v", err),
					DurationMs:     time.Since(started).Milliseconds(),
					WorkspaceClean: wsClean,
				}, err
			}
		}
	}

	execDir, err := SafeSubdir(srcDir, req.CwdRel)
	if err != nil {
		wsClean := cleanupWorkspace()
		return &JobResult{
			JobID:          jobID,
			ExitCode:       1,
			Outcome:        OutcomeFailed,
			EndReason:      ReasonPrepareFailed,
			Summary:        fmt.Sprintf("invalid cwd_rel: %v", err),
			DurationMs:     time.Since(started).Milliseconds(),
			WorkspaceClean: wsClean,
		}, err
	}

	// 2. Prepare log capture & scrubbed streaming writers.
	var (
		logMu   sync.Mutex
		logBuf  bytes.Buffer
		seqAtom atomic.Int64
	)
	emitLog := func(stream string, raw []byte) {
		if len(raw) == 0 {
			return
		}
		scrubbed := scrubber.ScrubBytes(raw)
		logMu.Lock()
		_, _ = logBuf.Write(scrubbed)
		logMu.Unlock()
		if hooks.OnLogChunk != nil {
			seq := seqAtom.Add(1)
			_ = hooks.OnLogChunk(ctx, LogChunk{
				JobID:  jobID,
				Seq:    seq,
				Stream: stream,
				Data:   string(scrubbed),
				AtMs:   time.Now().UTC().UnixMilli(),
			})
		}
	}

	stdoutW := newChunkingWriter("stdout", r.cfg.LogBatchInterval, emitLog)
	stderrW := newChunkingWriter("stderr", r.cfg.LogBatchInterval, emitLog)

	// 3. Build command specification & execution context with timeout + cancel channel.
	tool, args, err := resolveCommand(req)
	if err != nil {
		wsClean := cleanupWorkspace()
		return &JobResult{
			JobID:          jobID,
			ExitCode:       1,
			Outcome:        OutcomeFailed,
			EndReason:      ReasonPrepareFailed,
			Summary:        err.Error(),
			DurationMs:     time.Since(started).Milliseconds(),
			WorkspaceClean: wsClean,
		}, err
	}

	timeout := DefaultJobTimeout
	if req.TimeoutS > 0 {
		timeout = time.Duration(req.TimeoutS) * time.Second
	}
	runCtx, cancelTimeout := context.WithTimeout(ctx, timeout)
	defer cancelTimeout()

	cancelledByHook := atomic.Bool{}
	if hooks.CancelCh != nil {
		go func() {
			select {
			case <-hooks.CancelCh:
				cancelledByHook.Store(true)
				cancelTimeout()
			case <-runCtx.Done():
			}
		}()
	}

	env := r.buildJobEnv(req.Env)

	var exitCode int32
	var execErr error
	if r.cfg.CommandExec != nil {
		exitCode, execErr = r.cfg.CommandExec(runCtx, ExecSpec{
			Tool:   tool,
			Args:   args,
			Dir:    execDir,
			Env:    env,
			Stdout: stdoutW,
			Stderr: stderrW,
		})
	} else {
		exitCode, execErr = runOSCommand(runCtx, ExecSpec{
			Tool:   tool,
			Args:   args,
			Dir:    execDir,
			Env:    env,
			Stdout: stdoutW,
			Stderr: stderrW,
		})
	}

	stdoutW.Flush()
	stderrW.Flush()

	outcome := OutcomeSucceeded
	endReason := ""
	summary := "succeeded"
	switch {
	case cancelledByHook.Load() || errors.Is(ctx.Err(), context.Canceled):
		outcome = OutcomeCancelled
		exitCode = 130
		endReason = "cancelled"
		summary = "job cancelled"
	case errors.Is(runCtx.Err(), context.DeadlineExceeded):
		outcome = OutcomeTimedOut
		exitCode = 124
		endReason = "timed_out"
		summary = fmt.Sprintf("job timed out after %s", timeout)
	case execErr != nil || exitCode != 0:
		outcome = OutcomeFailed
		if exitCode == 0 {
			exitCode = 1
		}
		if execErr != nil {
			summary = scrubber.ScrubString(execErr.Error())
		} else {
			summary = fmt.Sprintf("command exited with code %d", exitCode)
		}
	}

	// 4. Optional MSIX packaging (when build succeeded and MSIX options configured).
	var msixVersion string
	if outcome == OutcomeSucceeded && req.MSIX != nil {
		msixVersion = FormatMSIXVersion(req.MSIX.Major, req.MSIX.Minor, req.MSIX.BuildNumber, req.MSIX.StoreTarget)
		if req.MSIX.SourceDir != "" && req.MSIX.OutputRel != "" {
			if err := r.packageMSIX(runCtx, srcDir, req.MSIX, msixVersion, stdoutW, stderrW); err != nil {
				stdoutW.Flush()
				stderrW.Flush()
				outcome = OutcomeFailed
				exitCode = 1
				endReason = "msix_package_failed"
				summary = scrubber.ScrubString(fmt.Sprintf("MSIX packaging failed: %v", err))
			}
		}
	}

	// 5. Parse TRX test results if present or requested.
	var trxSummary *TRXSummary
	if wantTRXParser(req.ResultParsers) || outcome != OutcomeCancelled {
		if parsed, perr := ParseTRXFilesInDir(srcDir); perr == nil && parsed != nil {
			trxSummary = parsed
			if outcome == OutcomeSucceeded {
				summary = parsed.FormatLine()
			}
		}
	}

	// 6. Collect artifacts matching ArtifactGlobs (and optional MSIX output).
	globs := append([]string(nil), req.ArtifactGlobs...)
	if req.MSIX != nil && req.MSIX.OutputRel != "" {
		globs = append(globs, req.MSIX.OutputRel)
	}
	var artifacts []ArtifactInfo
	if outcome != OutcomeCancelled && len(globs) > 0 {
		collected, cerr := r.collectArtifacts(srcDir, execDir, globs)
		if cerr != nil && outcome == OutcomeSucceeded {
			outcome = OutcomeFailed
			exitCode = 1
			endReason = ReasonArtifactFailed
			summary = fmt.Sprintf("collect artifacts failed: %v", cerr)
		} else {
			artifacts = collected
		}
	}

	// 7. Ephemeral trusted signing channel receiver (strictly gated on TrustedSigning).
	var signedWith string
	if outcome == OutcomeSucceeded && req.TrustedSigning && req.Signing != nil && len(req.Signing.PFXBytes) > 0 {
		signedLabel, serr := r.signCollectedArtifacts(runCtx, signDir, req.Signing, artifacts, emitLog)
		if serr != nil {
			outcome = OutcomeFailed
			exitCode = 1
			endReason = "signing_failed"
			summary = scrubber.ScrubString(fmt.Sprintf("Windows signing failed: %v", serr))
		} else {
			signedWith = signedLabel
			// Recompute SHA-256 & size for signed artifacts!
			for i := range artifacts {
				if artifacts[i].Signed {
					if sha, sz, herr := HashFileSHA256(artifacts[i].AbsPath); herr == nil {
						artifacts[i].SHA256 = sha
						artifacts[i].SizeBytes = sz
					}
				}
			}
		}
	}

	// 8. Optionally preserve collected artifacts before ephemeral workspace cleanup.
	if hooks.PreserveArtifactsDir != "" && len(artifacts) > 0 {
		if err := os.MkdirAll(hooks.PreserveArtifactsDir, 0o750); err != nil {
			r.logger.Warn("winbuild: create preserve artifacts dir failed", "dir", hooks.PreserveArtifactsDir, "err", err)
		} else {
			for i := range artifacts {
				dst := filepath.Join(hooks.PreserveArtifactsDir, artifacts[i].Name)
				if cerr := copyFile(artifacts[i].AbsPath, dst); cerr == nil {
					artifacts[i].AbsPath = dst
				}
			}
		}
	}

	// 9. Tear down ephemeral job workspace (zero os.RemoveAll).
	wsClean := cleanupWorkspace()

	logMu.Lock()
	fullLogs := logBuf.String()
	logMu.Unlock()

	return &JobResult{
		JobID:          jobID,
		ExitCode:       exitCode,
		Outcome:        outcome,
		Summary:        summary,
		EndReason:      endReason,
		Logs:           fullLogs,
		Artifacts:      artifacts,
		TestSummary:    trxSummary,
		SignedWith:     signedWith,
		MSIXVersion:    msixVersion,
		DurationMs:     time.Since(started).Milliseconds(),
		WorkspaceClean: wsClean,
	}, nil
}

func (r *Runner) signCollectedArtifacts(
	ctx context.Context,
	signDir string,
	mat *SigningMaterial,
	artifacts []ArtifactInfo,
	emitLog func(stream string, raw []byte),
) (string, error) {
	if err := os.MkdirAll(signDir, 0o700); err != nil {
		return "", fmt.Errorf("create sign dir: %w", err)
	}
	pfxPath := filepath.Join(signDir, "ephemeral.pfx")
	// Always zero and unlink ephemeral PFX file when signing exits (even on failure).
	defer func() {
		_ = ZeroAndRemoveFile(pfxPath)
		wipeDirContents(signDir)
	}()

	if err := os.WriteFile(pfxPath, mat.PFXBytes, 0o600); err != nil {
		return "", fmt.Errorf("write ephemeral pfx: %w", err)
	}

	signTool := r.cfg.SignTool
	if signTool == nil {
		signTool = defaultSignTool
	}

	signedCount := 0
	for i := range artifacts {
		if !matchesSigningTarget(artifacts[i].Name, mat.TargetGlobs) {
			continue
		}
		out, err := signTool(ctx, SignRequest{
			ArtifactPath: artifacts[i].AbsPath,
			PFXPath:      pfxPath,
			Password:     mat.Password,
			TimestampURL: mat.TimestampURL,
			Description:  mat.Description,
			Verify:       mat.VerifySignature,
			WorkDir:      signDir,
		})
		if out != "" {
			emitLog("stdout", []byte(out+"\n"))
		}
		if err != nil {
			return "", fmt.Errorf("sign %s: %w", artifacts[i].Name, err)
		}
		artifacts[i].Signed = true
		signedCount++
	}
	if signedCount == 0 {
		return "", errors.New("no signable artifacts matched signing target globs")
	}
	if desc := strings.TrimSpace(mat.Description); desc != "" {
		return fmt.Sprintf("signed (%d artifact(s), %s)", signedCount, desc), nil
	}
	return fmt.Sprintf("signed (%d artifact(s))", signedCount), nil
}

func defaultSignTool(ctx context.Context, req SignRequest) (string, error) {
	bin := "signtool.exe"
	if runtime.GOOS != "windows" {
		bin = "signtool"
	}
	args := []string{"sign", "/fd", "SHA256", "/f", req.PFXPath}
	if req.Password != "" {
		args = append(args, "/p", req.Password)
	}
	if req.TimestampURL != "" {
		args = append(args, "/tr", req.TimestampURL, "/td", "SHA256")
	}
	if req.Description != "" {
		args = append(args, "/d", req.Description)
	}
	args = append(args, req.ArtifactPath)

	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = req.WorkDir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("signtool sign failed: %w", err)
	}
	if req.Verify {
		vcmd := exec.CommandContext(ctx, bin, "verify", "/pa", req.ArtifactPath)
		vcmd.Dir = req.WorkDir
		vout, verr := vcmd.CombinedOutput()
		if verr != nil {
			return string(out) + "\n" + string(vout), fmt.Errorf("signtool verify failed: %w", verr)
		}
		return string(out) + "\n" + string(vout), nil
	}
	return string(out), nil
}

func (r *Runner) packageMSIX(ctx context.Context, srcDir string, opts *MSIXOptions, version string, stdoutW, stderrW io.Writer) error {
	layoutDir, err := SafeSubdir(srcDir, opts.SourceDir)
	if err != nil {
		return fmt.Errorf("invalid msix source_dir: %w", err)
	}
	outPath, err := SafeSubdir(srcDir, opts.OutputRel)
	if err != nil {
		return fmt.Errorf("invalid msix output_rel: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o750); err != nil {
		return fmt.Errorf("create msix output dir: %w", err)
	}

	makeAppx := strings.TrimSpace(opts.MakeAppxPath)
	if makeAppx == "" {
		if runtime.GOOS == "windows" {
			makeAppx = "makeappx.exe"
		} else {
			makeAppx = "makeappx"
		}
	}
	_, _ = fmt.Fprintf(stdoutW, "guild-winbuild: packaging MSIX version %s -> %s\n", version, opts.OutputRel)
	if r.cfg.CommandExec != nil {
		code, cerr := r.cfg.CommandExec(ctx, ExecSpec{
			Tool:   makeAppx,
			Args:   []string{"pack", "/o", "/d", layoutDir, "/p", outPath},
			Dir:    srcDir,
			Env:    r.buildJobEnv(nil),
			Stdout: stdoutW,
			Stderr: stderrW,
		})
		if cerr != nil {
			return cerr
		}
		if code != 0 {
			return fmt.Errorf("makeappx exited with code %d", code)
		}
		return nil
	}
	cmd := exec.CommandContext(ctx, makeAppx, "pack", "/o", "/d", layoutDir, "/p", outPath)
	cmd.Dir = srcDir
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW
	return cmd.Run()
}

func (r *Runner) collectArtifacts(srcDir, execDir string, globs []string) ([]ArtifactInfo, error) {
	canonRoot, err := filepath.EvalSymlinks(srcDir)
	if err != nil {
		canonRoot = filepath.Clean(srcDir)
	}

	seenAbs := make(map[string]struct{})
	seenNames := make(map[string]int)
	var (
		out        []ArtifactInfo
		totalBytes int64
	)

	searchBases := []string{execDir}
	if filepath.Clean(execDir) != filepath.Clean(srcDir) {
		searchBases = append(searchBases, srcDir)
	}

	for _, rawGlob := range globs {
		pat := strings.TrimSpace(rawGlob)
		if pat == "" || filepath.IsAbs(pat) || strings.Contains(pat, "..") {
			continue
		}
		var matches []string
		for _, base := range searchBases {
			found, gerr := matchGlob(base, pat)
			if gerr == nil && len(found) > 0 {
				matches = append(matches, found...)
			}
		}
		sort.Strings(matches)
		for _, m := range matches {
			fi, serr := os.Lstat(m)
			if serr != nil || !fi.Mode().IsRegular() || fi.Mode()&os.ModeSymlink != 0 {
				continue
			}
			canon, rerr := filepath.EvalSymlinks(m)
			if rerr != nil {
				continue
			}
			if canon != canonRoot && !strings.HasPrefix(canon, canonRoot+string(filepath.Separator)) {
				continue
			}
			if _, dup := seenAbs[canon]; dup {
				continue
			}
			seenAbs[canon] = struct{}{}

			if fi.Size() > r.cfg.MaxArtifactBytes {
				return nil, fmt.Errorf("%w: %s (%d bytes)", ErrArtifactTooLarge, filepath.Base(canon), fi.Size())
			}
			if totalBytes+fi.Size() > r.cfg.MaxJobArtifacts {
				return nil, fmt.Errorf("%w: total job artifacts exceed %d bytes", ErrArtifactTooLarge, r.cfg.MaxJobArtifacts)
			}

			sha, sz, herr := HashFileSHA256(canon)
			if herr != nil {
				return nil, fmt.Errorf("hash artifact %q: %w", canon, herr)
			}
			totalBytes += sz

			rel, _ := filepath.Rel(canonRoot, canon)
			name := uniqueSafeArtifactName(filepath.Base(canon), seenNames)
			out = append(out, ArtifactInfo{
				Name:      name,
				RelPath:   filepath.ToSlash(rel),
				AbsPath:   canon,
				SizeBytes: sz,
				SHA256:    sha,
			})
		}
	}
	return out, nil
}

func matchGlob(baseDir, pattern string) ([]string, error) {
	// Support recursive `**` globbing in addition to filepath.Glob.
	if !strings.Contains(pattern, "**") {
		return filepath.Glob(filepath.Join(baseDir, filepath.FromSlash(pattern)))
	}
	suffix := strings.TrimPrefix(pattern, "**/")
	var matches []string
	err := filepath.WalkDir(baseDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		rel, err := filepath.Rel(baseDir, p)
		if err != nil {
			return nil
		}
		slashRel := filepath.ToSlash(rel)
		if ok, _ := filepath.Match(suffix, filepath.Base(p)); ok {
			matches = append(matches, p)
			return nil
		}
		if ok, _ := filepath.Match(suffix, slashRel); ok {
			matches = append(matches, p)
		}
		return nil
	})
	return matches, err
}

func uniqueSafeArtifactName(base string, seen map[string]int) string {
	safe := SanitizeFilePart(base, "artifact.bin")
	if count, ok := seen[safe]; ok {
		seen[safe] = count + 1
		ext := filepath.Ext(safe)
		stem := strings.TrimSuffix(safe, ext)
		return fmt.Sprintf("%s_%d%s", stem, count+1, ext)
	}
	seen[safe] = 1
	return safe
}

func matchesSigningTarget(name string, targetGlobs []string) bool {
	low := strings.ToLower(name)
	if len(targetGlobs) == 0 {
		return strings.HasSuffix(low, ".msix") || strings.HasSuffix(low, ".msixbundle") ||
			strings.HasSuffix(low, ".exe") || strings.HasSuffix(low, ".dll") || strings.HasSuffix(low, ".msi")
	}
	for _, g := range targetGlobs {
		if ok, _ := filepath.Match(strings.ToLower(strings.TrimSpace(g)), low); ok {
			return true
		}
	}
	return false
}

func (r *Runner) buildJobEnv(extra map[string]string) []string {
	env := os.Environ()
	if r.cfg.CacheDir != "" {
		env = append(env,
			"NUGET_PACKAGES="+filepath.Join(r.cfg.CacheDir, "nuget"),
			"GRADLE_USER_HOME="+filepath.Join(r.cfg.CacheDir, "gradle"),
			"GOCACHE="+filepath.Join(r.cfg.CacheDir, "go-build"),
			"GOMODCACHE="+filepath.Join(r.cfg.CacheDir, "go-mod"),
		)
	}
	env = append(env, "DOTNET_CLI_TELEMETRY_OPTOUT=1", "DOTNET_NOLOGO=1")
	if len(extra) > 0 {
		keys := make([]string, 0, len(extra))
		for k := range extra {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			env = append(env, k+"="+extra[k])
		}
	}
	return env
}

func resolveCommand(req JobRequest) (string, []string, error) {
	if tool := strings.TrimSpace(req.Tool); tool != "" {
		return tool, append([]string(nil), req.Args...), nil
	}
	cmdStr := strings.TrimSpace(req.Command)
	if cmdStr == "" {
		return "", nil, errors.New("winbuild: job command or tool is required")
	}
	if needsShell(cmdStr) {
		if runtime.GOOS == "windows" {
			return "cmd.exe", []string{"/C", cmdStr}, nil
		}
		return "/bin/sh", []string{"-c", cmdStr}, nil
	}
	parts := splitCommandLine(cmdStr)
	if len(parts) == 0 {
		return "", nil, errors.New("winbuild: empty command")
	}
	return parts[0], parts[1:], nil
}

func needsShell(cmdStr string) bool {
	return strings.ContainsAny(cmdStr, ";|><&`$")
}

func splitCommandLine(s string) []string {
	var (
		out   []string
		cur   strings.Builder
		quote rune
		esc   bool
	)
	for _, r := range s {
		switch {
		case esc:
			cur.WriteRune(r)
			esc = false
		case r == '\\' && quote != '\'' && runtime.GOOS != "windows":
			esc = true
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '"' || r == '\'':
			quote = r
		case r == ' ' || r == '\t' || r == '\n' || r == '\r':
			if cur.Len() > 0 {
				out = append(out, cur.String())
				cur.Reset()
			}
		default:
			cur.WriteRune(r)
		}
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

func runOSCommand(ctx context.Context, spec ExecSpec) (int32, error) {
	cmd := exec.CommandContext(ctx, spec.Tool, spec.Args...)
	cmd.Dir = spec.Dir
	cmd.Env = spec.Env
	cmd.Stdout = spec.Stdout
	cmd.Stderr = spec.Stderr
	err := cmd.Run()
	if err == nil {
		return 0, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return int32(exitErr.ExitCode()), err
	}
	return 1, err
}

func wantTRXParser(parsers []string) bool {
	for _, p := range parsers {
		if strings.EqualFold(strings.TrimSpace(p), "trx") {
			return true
		}
	}
	return false
}

func wipeDirContents(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		if e.IsDir() {
			wipeDirContents(p)
			_ = os.Remove(p)
		} else {
			_ = ZeroAndRemoveFile(p)
		}
	}
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, cerr := io.Copy(out, in)
	closeErr := out.Close()
	if cerr != nil {
		_ = os.Remove(dst)
		return cerr
	}
	return closeErr
}

// LogScrubber redacts registered secrets (such as ephemeral PFX passwords) from all log output.
type LogScrubber struct {
	mu      sync.RWMutex
	secrets []string
}

// NewLogScrubber returns an empty LogScrubber.
func NewLogScrubber() *LogScrubber {
	return &LogScrubber{}
}

// AddSecret registers a secret string so it never appears in emitted logs.
func (s *LogScrubber) AddSecret(secret string) {
	if s == nil || len(secret) < 3 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, existing := range s.secrets {
		if existing == secret {
			return
		}
	}
	s.secrets = append(s.secrets, secret)
}

// ScrubString replaces all registered secrets in text with `[REDACTED]`.
func (s *LogScrubber) ScrubString(text string) string {
	if s == nil || text == "" {
		return text
	}
	s.mu.RLock()
	list := append([]string(nil), s.secrets...)
	s.mu.RUnlock()
	out := text
	for _, sec := range list {
		out = strings.ReplaceAll(out, sec, "[REDACTED]")
	}
	return out
}

// ScrubBytes replaces all registered secrets in raw bytes with `[REDACTED]`.
func (s *LogScrubber) ScrubBytes(raw []byte) []byte {
	if s == nil || len(raw) == 0 {
		return raw
	}
	return []byte(s.ScrubString(string(raw)))
}

type chunkingWriter struct {
	stream   string
	interval time.Duration
	emit     func(stream string, data []byte)

	mu        sync.Mutex
	buf       bytes.Buffer
	lastFlush time.Time
}

func newChunkingWriter(stream string, interval time.Duration, emit func(string, []byte)) *chunkingWriter {
	return &chunkingWriter{
		stream:    stream,
		interval:  interval,
		emit:      emit,
		lastFlush: time.Now(),
	}
}

func (w *chunkingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	_, _ = w.buf.Write(p)
	shouldFlush := w.buf.Len() >= 4096 || time.Since(w.lastFlush) >= w.interval || bytes.IndexByte(p, '\n') >= 0
	var out []byte
	if shouldFlush && w.buf.Len() > 0 {
		out = append([]byte(nil), w.buf.Bytes()...)
		w.buf.Reset()
		w.lastFlush = time.Now()
	}
	w.mu.Unlock()

	if len(out) > 0 {
		w.emit(w.stream, out)
	}
	return len(p), nil
}

func (w *chunkingWriter) Flush() {
	w.mu.Lock()
	var out []byte
	if w.buf.Len() > 0 {
		out = append([]byte(nil), w.buf.Bytes()...)
		w.buf.Reset()
		w.lastFlush = time.Now()
	}
	w.mu.Unlock()

	if len(out) > 0 {
		w.emit(w.stream, out)
	}
}
