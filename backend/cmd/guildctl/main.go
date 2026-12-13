// Command guildctl: Hub operations CLI (init, install, upgrade, rollback, watchdog, verify, audit, plist, profile).
//
// Spec: Dev Plan §3.9, §6.4, §22 WP-015, WP-018 & WP-130; Master Plan 11.5, Part 20 C7, C11, C23.
// Build: CGO_ENABLED=1 go build -trimpath -ldflags "-X main.version=<version>" ./cmd/guildctl
package main

import (
	"fmt"
	"io"
	"os"
)

// version is stamped at build time with -ldflags "-X main.version=…".
var version = "dev"

const (
	exitOK      = 0
	exitFailure = 1
	exitUsage   = 2
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stderr)
		return exitUsage
	}
	switch args[0] {
	case "init":
		return runInit(args[1:], stdout, stderr)
	case "install":
		return runInstall(args[1:], stdout, stderr)
	case "upgrade":
		return runUpgrade(args[1:], stdout, stderr)
	case "rollback":
		return runRollback(args[1:], stdout, stderr)
	case "watchdog":
		return runWatchdog(args[1:], stdout, stderr)
	case "verify":
		return runVerify(args[1:], stdout, stderr)
	case "audit":
		return runAudit(args[1:], stdout, stderr)
	case "plist":
		return runPlist(args[1:], stdout, stderr)
	case "profile":
		return runProfile(args[1:], stdout, stderr)
	case "version", "--version", "-version":
		_, _ = fmt.Fprintln(stdout, version)
		return exitOK
	case "help", "-h", "--help":
		printUsage(stdout)
		return exitOK
	default:
		_, _ = fmt.Fprintf(stderr, "guildctl: unknown command %q\n\n", args[0])
		printUsage(stderr)
		return exitUsage
	}
}

func printUsage(w io.Writer) {
	_, _ = fmt.Fprintln(w, `Usage: guildctl <command> [flags]

Commands:
  init             Initialize the hub database, owner account, and master key
  install          Install hub binaries into <root>/bin (keeping previous version in bin.prev)
  upgrade          Drain guildd, back up SQLite, swap binaries, migrate, and restart
  rollback         Restore previous hub binaries from <root>/bin.prev into <root>/bin
  watchdog         External hub monitor posting Feishu webhook alerts when hub is offline
  verify           Verify config, profile, disk, memory, toolchains, plists, services, and audit chain
  audit            Audit chain operations: verify, rebuild-segment
  plist            Render or lint launchd plist templates
  profile          Hub profile commands: detect
  version          Print guildctl version`)
}
