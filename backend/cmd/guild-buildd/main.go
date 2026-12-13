//go:build cgo

// Command guild-buildd is the Guild Hall build runner:
//   - Default (hub mode): long-polls guildd over $GH/run/buildd.sock (Master Plan Part 20 C13,
//     Dev Plan §4.5, WP-022, WP-113).
//   - Node mode (`--node`): remote build-node agent on a member Mac (or Windows/Linux node)
//     speaking mTLS WebSocket to hub `:8483/node/v1/ws` (Master Plan Part 20 C15, Dev Plan §20,
//     WP-116, WP-118, WP-190): `enroll`, `run`, `status`, `service`, `uninstall`.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/buildrun"
	"github.com/CodeByVoid/guildhall/backend/internal/config"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/profile"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if nodeArgs, ok := extractNodeModeArgs(args); ok {
		return runNodeMode(ctx, nodeArgs, stdout, stderr)
	}

	fs := flag.NewFlagSet("guild-buildd", flag.ContinueOnError)
	fs.SetOutput(stderr)

	socketPath := fs.String("socket", os.Getenv("GUILDHALL_BUILD_SOCKET"), "path to guildd Unix domain socket (default: <root>/run/buildd.sock)")
	rootDir := fs.String("root", os.Getenv("GUILDHALL_ROOT"), "hub root directory ($GH; defaults to parent of run/ or cwd)")
	configPath := fs.String("config", os.Getenv("GUILDHALL_CONFIG"), "optional path to guildd.yaml (default: <root>/config/guildd.yaml if present)")
	profileFlag := fs.String("profile", os.Getenv("GUILDHALL_PROFILE"), "hub profile override: auto|lean|standard|plus (may lower hardware profile, never raise)")
	diskClassFlag := fs.String("disk-class", os.Getenv("GUILDHALL_DISK_CLASS"), "disk class override: auto|small|normal (may lower hardware disk class, never raise)")
	toolchainsPath := fs.String("toolchains", os.Getenv("GUILDHALL_TOOLCHAINS_LOCK"), "path to ops/toolchains.lock.yaml (optional)")
	cacheRoot := fs.String("cache-root", os.Getenv("GUILDHALL_BUILD_CACHE"), "build cache root directory (default: <root>/build/cache)")
	runnerID := fs.String("runner-id", "hub-buildd", "runner identifier reported to guildd")
	logBatchMs := fs.Int("log-batch-ms", 200, "log chunk batching interval in milliseconds (C13)")
	pollTimeout := fs.Duration("poll-timeout", 30*time.Second, "long-poll claim timeout")
	logLevel := fs.String("log-level", "info", "log level: debug|info|warn|error")
	showVersion := fs.Bool("version", false, "print version and exit")

	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *showVersion {
		_, _ = fmt.Fprintf(stdout, "guild-buildd %s\n", builddVersion)
		return 0
	}

	resolvedRoot, resolvedSocket, err := resolvePaths(*rootDir, *socketPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "guild-buildd: %v\n", err)
		return 2
	}

	logger := slog.New(slog.NewJSONHandler(stderr, &slog.HandlerOptions{
		Level: parseSlogLevel(*logLevel),
	})).With("mod", "guild-buildd", "runner_id", *runnerID)

	caps, err := resolveBuilddCaps(resolvedRoot, *configPath, *profileFlag, *diskClassFlag, profile.SystemProbe(), logger)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "guild-buildd: %v\n", err)
		if errors.Is(err, profile.ErrBadConfig) {
			return 78
		}
		return 2
	}

	lockPath := strings.TrimSpace(*toolchainsPath)
	if lockPath == "" {
		cand := filepath.Join(resolvedRoot, "ops", "toolchains.lock.yaml")
		if _, err := os.Stat(cand); err == nil {
			lockPath = cand
		}
	}

	var lock *buildrun.ToolchainLock
	if lockPath != "" {
		loaded, lerr := buildrun.LoadToolchainLock(lockPath)
		if lerr != nil {
			_, _ = fmt.Fprintf(stderr, "guild-buildd: load toolchains lock %q: %v\n", lockPath, lerr)
			return 2
		}
		lock = loaded
	}

	resolvedCache := strings.TrimSpace(*cacheRoot)
	if resolvedCache == "" {
		resolvedCache = filepath.Join(resolvedRoot, "build", "cache")
	}

	batchInterval := time.Duration(*logBatchMs) * time.Millisecond
	if batchInterval <= 0 {
		batchInterval = buildrun.DefaultLogBatchInterval
	}

	var excludeShims []string
	excludeShims = append(excludeShims, filepath.Join(resolvedRoot, "shims"))
	if envShimDir := strings.TrimSpace(os.Getenv("GUILDHALL_SHIM_DIR")); envShimDir != "" {
		excludeShims = append(excludeShims, envShimDir)
	}

	runner, err := buildrun.NewRunner(buildrun.RunnerConfig{
		SocketPath:  resolvedSocket,
		RunnerID:    *runnerID,
		Version:     builddVersion,
		PollTimeout: *pollTimeout,
		Executor: buildrun.ExecutorConfig{
			WorkRoot:         resolvedRoot,
			CacheRoot:        resolvedCache,
			Caps:             caps,
			LockPath:         lockPath,
			Lock:             lock,
			ExcludeShimDirs:  excludeShims,
			LogBatchInterval: batchInterval,
			Logger:           logger,
		},
		Logger: logger,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "guild-buildd: init runner: %v\n", err)
		return 1
	}

	logger.Info("starting guild-buildd",
		"socket", resolvedSocket,
		"root", resolvedRoot,
		"cache_root", resolvedCache,
		"profile", caps.Name(),
		"disk_class", caps.DiskClass(),
		"gradle_xmx_bytes", caps.GradleXmxBytes(),
		"gradle_cache_cap_bytes", caps.GradleCacheCapBytes(),
		"xcodebuild_jobs", caps.XcodebuildJobs(),
	)
	if err := runner.Run(ctx); err != nil {
		logger.Error("guild-buildd exited with error", "err", err)
		return 1
	}
	logger.Info("guild-buildd stopped cleanly")
	return 0
}

func resolveBuilddCaps(
	hubRoot, configFlag, profileFlag, diskFlag string,
	probe profile.Probe,
	logger *slog.Logger,
) (limits.Caps, error) {
	profCfg := strings.TrimSpace(profileFlag)
	diskCfg := strings.TrimSpace(diskFlag)

	cfgPath := strings.TrimSpace(configFlag)
	if cfgPath == "" {
		cand := filepath.Join(hubRoot, "config", "guildd.yaml")
		if _, err := os.Stat(cand); err == nil {
			cfgPath = cand
		}
	}
	if cfgPath != "" {
		c, err := config.Load(cfgPath)
		if err != nil {
			return limits.Caps{}, fmt.Errorf("load config %q: %w", cfgPath, err)
		}
		if profCfg == "" {
			profCfg = c.Hub.Profile
		}
		if diskCfg == "" {
			diskCfg = c.Hub.DiskClass
		}
	}

	// Ensure statfs targets an existing directory under hubRoot.
	probeRoot := hubRoot
	if _, err := os.Stat(probeRoot); err != nil {
		if err := os.MkdirAll(probeRoot, 0o750); err != nil {
			probeRoot = filepath.Dir(hubRoot)
		}
	}

	resolved, err := profile.Resolve(profile.Config{
		Profile:   profCfg,
		DiskClass: diskCfg,
		DataRoot:  probeRoot,
	}, probe)
	if err != nil {
		if errors.Is(err, profile.ErrBadConfig) {
			return limits.Caps{}, err
		}
		if logger != nil {
			logger.Warn("hardware profile probe failed; defaulting to lean baseline", "err", err)
		}
		return limits.For(limits.Lean, limits.DiskNormal), nil
	}
	if resolved.Refused != "" && logger != nil {
		logger.Warn("PROFILE_EXCEEDS_HARDWARE: requested profile exceeds hardware; using detected profile",
			"requested", resolved.Refused, "effective", resolved.Name)
	}
	if resolved.DiskRefused != "" && logger != nil {
		logger.Warn("DISK_CLASS_EXCEEDS_HARDWARE: requested disk class exceeds hardware; using detected disk class",
			"requested", resolved.DiskRefused, "effective", resolved.Disk)
	}
	return limits.Lookup(resolved.Name, resolved.Disk)
}

func resolvePaths(rootFlag, socketFlag string) (root, sock string, err error) {
	root = strings.TrimSpace(rootFlag)
	sock = strings.TrimSpace(socketFlag)

	if root == "" && sock != "" {
		// When launched by launchd with `--socket $GH/run/buildd.sock`, infer $GH from socket path
		// if its parent directory is `run`.
		absSock, aerr := filepath.Abs(sock)
		if aerr == nil {
			parent := filepath.Dir(absSock)
			if filepath.Base(parent) == "run" {
				root = filepath.Dir(parent)
			}
		}
	}
	if root == "" {
		cwd, cerr := os.Getwd()
		if cerr != nil {
			return "", "", fmt.Errorf("determine working directory: %w", cerr)
		}
		root = cwd
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return "", "", fmt.Errorf("resolve root %q: %w", root, err)
	}
	if sock == "" {
		sock = filepath.Join(root, "run", "buildd.sock")
	} else {
		sock, err = filepath.Abs(sock)
		if err != nil {
			return "", "", fmt.Errorf("resolve socket %q: %w", sock, err)
		}
	}
	return root, sock, nil
}

func parseSlogLevel(s string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
