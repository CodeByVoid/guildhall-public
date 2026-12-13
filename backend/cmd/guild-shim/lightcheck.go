package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/buildrun"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
)

const (
	// Hard cap for inline light checks (Master Plan 12.1, Part 20 C14, Dev Plan §4.4).
	maxLightCheckTimeout = 60 * time.Second
	// Default wait time for a free light-check lock slot before queueing as a light job (C14).
	defaultLightSlotWait = 30 * time.Second
	exitLightTimedOut    = 124
)

// resolveLightSlots computes the concurrent inline light-check slot limit solely from limits.Caps
// (`1` lean, `2` standard, `3` plus; Master Plan Part 21.5, C14). An explicit env override may
// lower the cap for the active profile, never raise it above the profile cap (Dev Plan §0.2 #17).
func resolveLightSlots(profileName, envLightSlots string) int {
	prof := strings.ToLower(strings.TrimSpace(profileName))
	var profileCap int
	if prof != "" {
		if caps, err := limits.Lookup(limits.Name(prof), limits.DiskNormal); err == nil {
			profileCap = caps.LightChecks()
		}
	}

	var envVal int
	if raw := strings.TrimSpace(envLightSlots); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			envVal = v
		}
	}

	if profileCap > 0 {
		if envVal > 0 && envVal < profileCap {
			return envVal
		}
		return profileCap
	}
	if envVal > 0 {
		maxCap := limits.For(limits.Plus, limits.DiskNormal).LightChecks()
		if envVal > maxCap {
			return maxCap
		}
		return envVal
	}
	// Default to the 8 GB baseline (`lean`) reference cap when profile is unspecified.
	return limits.For(limits.Lean, limits.DiskNormal).LightChecks()
}

// resolveLightTimeout caps the inline light-check timeout at 60 s (never higher than maxLightCheckTimeout).
func resolveLightTimeout(override time.Duration) time.Duration {
	if override > 0 && override < maxLightCheckTimeout {
		return override
	}
	return maxLightCheckTimeout
}

type lightSlotLease struct {
	slot int
	file *os.File
	path string
}

func (l *lightSlotLease) Release() {
	if l == nil || l.file == nil {
		return
	}
	unlockFlock(l.file)
	_ = l.file.Close()
	l.file = nil
}

// acquireLightSlot acquires one of `slots` non-blocking flock lock files `$GH/run/light.<n>.lock`,
// retrying until waitTimeout elapses (Master Plan C14). Returns (nil, nil) if all slots remained
// occupied for the full wait window (caller then submits the command as a queued `light` job).
func acquireLightSlot(ctx context.Context, lockDir string, slots int, waitTimeout time.Duration) (*lightSlotLease, error) {
	if slots <= 0 {
		slots = 1
	}
	if err := os.MkdirAll(lockDir, 0o750); err != nil {
		return nil, fmt.Errorf("create light lock dir %q: %w", lockDir, err)
	}
	if waitTimeout < 0 {
		waitTimeout = 0
	}

	deadline := time.Now().Add(waitTimeout)
	for {
		for slot := 0; slot < slots; slot++ {
			p := filepath.Join(lockDir, fmt.Sprintf("light.%d.lock", slot))
			f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR, 0o600)
			if err != nil {
				continue
			}
			locked, lerr := tryFlockNonBlocking(f)
			if lerr == nil && locked {
				return &lightSlotLease{slot: slot, file: f, path: p}, nil
			}
			_ = f.Close()
		}

		if !time.Now().Before(deadline) {
			return nil, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
}

// buildLightCheckCommand wraps (realBin, args) in `taskpolicy -b` on macOS (Master Plan 12.1,
// Dev Plan §4.4, WP-113) to enforce background QoS for inline light checks.
func buildLightCheckCommand(realBin string, args []string) (execPath string, execArgs []string, usedTaskpolicy bool) {
	if runtime.GOOS == "darwin" {
		if tp, ok := findTaskpolicyBinary(); ok {
			wrapped := make([]string, 0, len(args)+2)
			wrapped = append(wrapped, "-b", realBin)
			wrapped = append(wrapped, args...)
			return tp, wrapped, true
		}
	}
	return realBin, append([]string(nil), args...), false
}

func findTaskpolicyBinary() (string, bool) {
	const darwinPath = "/usr/sbin/taskpolicy"
	if st, err := os.Stat(darwinPath); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
		return darwinPath, true
	}
	if p, err := exec.LookPath("taskpolicy"); err == nil && p != "" {
		return p, true
	}
	return "", false
}

// execLightCheck runs a light check inline under profile-capped concurrency (`limits.Caps.LightChecks()`),
// background QoS (`taskpolicy -b` on macOS), and a strict 60 s timeout cap. If all light slots stay
// occupied past `lightSlotWait`, it falls back to submitting the command as a queued `light` build job.
func execLightCheck(
	ctx context.Context,
	opts shimOptions,
	arg0 string,
	buildCfg *buildrun.BuildConfig,
	guildYAML *buildrun.GuildYAML,
	stdin io.Reader,
	stdout, stderr io.Writer,
) int {
	slots := resolveLightSlots(opts.profile, opts.lightSlotsEnv)
	lockDir := resolveLightLockDir(opts)
	slotWait := opts.lightSlotWait
	if slotWait < 0 {
		slotWait = defaultLightSlotWait
	}

	lease, err := acquireLightSlot(ctx, lockDir, slots, slotWait)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "guild-shim: acquire light check slot: %v\n", err)
		return 1
	}
	if lease == nil {
		// All light slots occupied for wait window -> submit as a queued light job (Master Plan C14).
		_, _ = fmt.Fprintf(stderr, "Guild Hall: all %d light check slot(s) busy; submitting %s as a queued build job\n",
			slots, opts.tool)
		return submitAndStreamJob(ctx, opts, buildq.KindCompile, 0, guildYAML, stdout, stderr)
	}
	defer lease.Release()

	tool := opts.tool
	args := append([]string(nil), opts.toolArgs...)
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

	selfPath, _ := os.Executable()
	excludeDirs := collectExcludeDirs(opts, arg0)
	realBin, err := buildrun.ResolveRealBinary(tool, buildrun.ResolveOptions{
		LockPath:    opts.toolchainsLock,
		ExcludeDirs: excludeDirs,
		SelfPath:    selfPath,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "guild-shim: cannot resolve real binary for %q: %v\n", tool, err)
		return 127
	}

	capDur := resolveLightTimeout(opts.lightTimeout)
	runCtx, cancel := context.WithTimeout(ctx, capDur)
	defer cancel()

	execBin, execArgs, _ := buildLightCheckCommand(realBin, args)
	cmd := exec.Command(execBin, execArgs...)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.Env = applyOverrideEnv(filterEnvPath(os.Environ(), excludeDirs...), overrideEnv)
	setLightProcessGroup(cmd)

	if err := cmd.Start(); err != nil {
		_, _ = fmt.Fprintf(stderr, "guild-shim: start light check %s: %v\n", realBin, err)
		return 1
	}

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- cmd.Wait()
	}()

	var (
		timedOut bool
		waitErr  error
	)
	select {
	case waitErr = <-waitDone:
	case <-runCtx.Done():
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			timedOut = true
		}
		terminateLightProcessGroup(cmd)
		grace := time.NewTimer(500 * time.Millisecond)
		select {
		case waitErr = <-waitDone:
			grace.Stop()
		case <-grace.C:
			killLightProcessGroup(cmd)
			waitErr = <-waitDone
		}
	}
	killLightProcessGroup(cmd)

	if timedOut {
		_, _ = fmt.Fprintf(stderr,
			"Guild Hall: light check %q exceeded %s limit and was killed; submit it as a build job instead.\n",
			opts.tool, capDur)
		return exitLightTimedOut
	}
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			return exitErr.ExitCode()
		}
		_, _ = fmt.Fprintf(stderr, "guild-shim: light check %s failed: %v\n", realBin, waitErr)
		return 1
	}
	return exitOK
}

func resolveLightLockDir(opts shimOptions) string {
	if strings.TrimSpace(opts.lightLockDir) != "" {
		return strings.TrimSpace(opts.lightLockDir)
	}
	if ghRoot := strings.TrimSpace(os.Getenv("GUILDHALL_ROOT")); ghRoot != "" {
		return filepath.Join(ghRoot, "run")
	}
	if strings.TrimSpace(opts.socketPath) != "" {
		return filepath.Dir(opts.socketPath)
	}
	return filepath.Join(os.TempDir(), "guildhall-run")
}

func applyOverrideEnv(env []string, extra map[string]string) []string {
	if len(extra) == 0 {
		return env
	}
	for k, v := range extra {
		prefix := k + "="
		replaced := false
		for i, kv := range env {
			if strings.HasPrefix(kv, prefix) {
				env[i] = prefix + v
				replaced = true
				break
			}
		}
		if !replaced {
			env = append(env, prefix+v)
		}
	}
	return env
}
