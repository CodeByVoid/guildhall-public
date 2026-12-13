// Command guildd: Main hub service (API, stream, MCP, scheduler, all internal modules).
//
// Spec: Dev Plan §3 (§3.3 processes, §3.9 build); Master Plan 3.2; built from WP-013 (Dev Plan §22).
// WP-013 provides the skeleton: config, JSON logs, boot ID, store and migrations, /healthz, graceful
// shutdown and the internal watchdog. Later packages mount their modules here.
//
// Build: CGO_ENABLED=1 go build -trimpath -ldflags "-X main.version=<version>" ./cmd/guildd
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/CodeByVoid/guildhall/backend/internal/config"
)

// version is stamped at build time with -ldflags "-X main.version=…".
var version = "dev"

// Exit codes. launchd (KeepAlive) restarts guildd after any exit.
const (
	exitOK       = 0
	exitFailure  = 1
	exitUsage    = 2
	exitWatchdog = 70 // EX_SOFTWARE: the main loop stopped ticking
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("guildd", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", config.DefaultPath, "path to guildd.yaml")
	showVersion := fs.Bool("version", false, "print the version and exit")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if *showVersion {
		_, _ = fmt.Fprintln(stdout, version)
		return exitOK
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "guildd: %v\n", err)
		return exitFailure
	}
	logger, closeLog, err := newLogger(cfg, stderr)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "guildd: %v\n", err)
		return exitFailure
	}
	defer closeLog()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	d := newDaemon(cfg, logger)
	d.configPath = *cfgPath
	d.applyMemLim = true
	if err := d.Run(ctx); err != nil {
		logger.Error("guildd stopped with an error", "err", err)
		return exitFailure
	}
	return exitOK
}
