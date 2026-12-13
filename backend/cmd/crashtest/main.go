// Command crashtest is the WP-111 & WP-514 real-subprocess SIGKILL crash-testing harness
// invoked directly or via `tools/crashtest`.
//
// It spawns real OS subprocesses against real SQLite WAL databases, delivers SIGKILL (kill -9)
// at every critical turn, outbox, build job, and signer state, runs full 9-step start-up recovery
// (Master Plan 11.4), and verifies:
//   - Zero external side effects are executed twice (outbox Executing -> Uncertain, never replayed).
//   - Every interrupted thread holds its queue and waits for Continue or Restart.
//   - Orphan executor processes are terminated and previous-boot locks are expired.
//   - V5/V6 build reconnect window supports both live reclaim and timeout-to-Interrupted, while
//     signing and upload jobs never auto-re-run and held exclusive window caps restore cleanly.
//   - Zero ephemeral RAM disks and zero temporary keychains remain after `guild-signer cleanup --all-interrupted`.
//   - WP-514 simulated low-battery UPS drain completes cleanly in < 60 s with 0 Executing outbox rows.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	exitOK    = 0
	exitFail  = 1
	exitUsage = 2
)

// Runtime bundles I/O streams and executable path for testable CLI execution.
type Runtime struct {
	Stdout     io.Writer
	Stderr     io.Writer
	Executable string
}

// ScenarioResult records the pass/fail result of one crash scenario.
type ScenarioResult struct {
	Name       string        `json:"name"`
	Passed     bool          `json:"passed"`
	DurationMs int64         `json:"duration_ms"`
	Summary    string        `json:"summary"`
	Error      string        `json:"error,omitempty"`
	Duration   time.Duration `json:"-"`
}

// SuiteReport is the full output emitted by `crashtest` (and printed as JSON with --json).
type SuiteReport struct {
	Passed    bool             `json:"passed"`
	Total     int              `json:"total"`
	Succeeded int              `json:"succeeded"`
	Failed    int              `json:"failed"`
	Results   []ScenarioResult `json:"results"`
}

// Options configures a crashtest run.
type Options struct {
	Scenario        string
	Quick           bool
	ReconnectWindow time.Duration
	OutboxFlushWait time.Duration
	WorkDir         string
	KeepWorkDir     bool
	JSONOutput      bool
	Verbose         bool
}

func main() {
	os.Exit(Run(context.Background(), os.Args[1:], Runtime{
		Stdout: os.Stdout,
		Stderr: os.Stderr,
	}))
}

// Run parses CLI arguments and executes either a child worker scenario (internal re-exec) or the
// full parent crash-testing suite.
func Run(ctx context.Context, args []string, rt Runtime) int {
	if rt.Stdout == nil {
		rt.Stdout = os.Stdout
	}
	if rt.Stderr == nil {
		rt.Stderr = os.Stderr
	}

	fsFlags := flag.NewFlagSet("crashtest", flag.ContinueOnError)
	fsFlags.SetOutput(rt.Stderr)

	var (
		opts           Options
		workerScenario string
		workerDir      string
		workerHTTP     string
	)
	fsFlags.StringVar(&opts.Scenario, "scenario", "all", "scenario to run: all | turn-mid-stream | outbox-executing | build-reconnect-reclaim | build-reconnect-timeout | signer-ramdisk-keychain | ups-clean-drain")
	fsFlags.BoolVar(&opts.Quick, "quick", false, "use shortened reconnect/flush timers for fast smoke/CI runs")
	fsFlags.DurationVar(&opts.ReconnectWindow, "reconnect-window", 0, "override V5/V6 build reconnect window duration (default 2s, or 300ms with --quick)")
	fsFlags.DurationVar(&opts.OutboxFlushWait, "outbox-flush-wait", 0, "override WP-514 outbox flush wait duration (default 300ms, or 150ms with --quick)")
	fsFlags.StringVar(&opts.WorkDir, "work-dir", "", "optional parent working directory for temporary scenario state")
	fsFlags.BoolVar(&opts.KeepWorkDir, "keep", false, "preserve scenario working directories after completion")
	fsFlags.BoolVar(&opts.JSONOutput, "json", false, "emit structured JSON summary to stdout")
	fsFlags.BoolVar(&opts.Verbose, "verbose", false, "print verbose per-scenario details")

	// Internal re-exec flags used when spawning real SIGKILL child subprocesses.
	fsFlags.StringVar(&workerScenario, "worker-scenario", "", "internal: run a child worker scenario waiting for SIGKILL")
	fsFlags.StringVar(&workerDir, "worker-dir", "", "internal: scenario state directory for child worker")
	fsFlags.StringVar(&workerHTTP, "worker-http", "", "internal: loopback fake remote HTTP URL for child worker")

	if err := fsFlags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage
	}

	if workerScenario != "" {
		if err := runWorker(ctx, workerScenario, workerDir, workerHTTP, rt.Stdout); err != nil {
			_, _ = fmt.Fprintf(rt.Stderr, "crashtest worker (%s): %v\n", workerScenario, err)
			return exitFail
		}
		return exitOK
	}

	if opts.ReconnectWindow <= 0 {
		if opts.Quick {
			opts.ReconnectWindow = 300 * time.Millisecond
		} else {
			opts.ReconnectWindow = 2 * time.Second
		}
	}
	if opts.OutboxFlushWait <= 0 {
		if opts.Quick {
			opts.OutboxFlushWait = 150 * time.Millisecond
		} else {
			opts.OutboxFlushWait = 300 * time.Millisecond
		}
	}

	execPath := rt.Executable
	if execPath == "" {
		p, err := os.Executable()
		if err != nil {
			_, _ = fmt.Fprintf(rt.Stderr, "crashtest: resolve executable: %v\n", err)
			return exitFail
		}
		execPath = p
	}

	report, err := ExecuteSuite(ctx, execPath, opts, rt.Stderr)
	if err != nil {
		_, _ = fmt.Fprintf(rt.Stderr, "crashtest: %v\n", err)
		return exitUsage
	}

	if opts.JSONOutput {
		enc := json.NewEncoder(rt.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(report)
	} else {
		for _, r := range report.Results {
			status := "PASS"
			if !r.Passed {
				status = "FAIL"
			}
			_, _ = fmt.Fprintf(rt.Stdout, "[%s] %-25s (%dms) %s\n", status, r.Name, r.DurationMs, r.Summary)
			if r.Error != "" {
				_, _ = fmt.Fprintf(rt.Stdout, "       error: %s\n", r.Error)
			}
		}
		_, _ = fmt.Fprintf(rt.Stdout, "crashtest summary: %d/%d passed\n", report.Succeeded, report.Total)
	}

	if !report.Passed {
		return exitFail
	}
	return exitOK
}

// removeTreeSafely removes target inside allowedRoot bottom-up using os.Remove only (never
// calling os.RemoveAll, complying with AGENTS.md §3 and forbidigo).
func removeTreeSafely(allowedRoot, target string) error {
	rootAbs, err := filepath.Abs(allowedRoot)
	if err != nil {
		return err
	}
	targetAbs, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(rootAbs, targetAbs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return fmt.Errorf("crashtest: refusing cleanup outside %s: %s", rootAbs, targetAbs)
	}
	if _, err := os.Lstat(targetAbs); errors.Is(err, os.ErrNotExist) {
		return nil
	}

	var files []string
	var dirs []string
	err = filepath.WalkDir(targetAbs, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, os.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if d.IsDir() {
			dirs = append(dirs, path)
		} else {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, f := range files {
		if rerr := os.Remove(f); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			return rerr
		}
	}
	slices.Reverse(dirs)
	for _, d := range dirs {
		if rerr := os.Remove(d); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			return rerr
		}
	}
	return nil
}
