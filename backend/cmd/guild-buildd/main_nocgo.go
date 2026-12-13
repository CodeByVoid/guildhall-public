//go:build !cgo

// Command guild-buildd (pure-Go / CGO_ENABLED=0 node-mode build for Windows amd64/arm64 and
// Linux amd64/arm64 remote build nodes; Dev Plan §20, Master Plan C15, WP-118, WP-190).
//
// Shares the job runner implementation (`internal/winbuild`) with `cmd/guild-winagent` [DC].
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"

	"github.com/CodeByVoid/guildhall/backend/internal/winbuild"
)

type stringSliceFlag []string

func (s *stringSliceFlag) String() string { return strings.Join(*s, ",") }
func (s *stringSliceFlag) Set(v string) error {
	for _, part := range strings.Split(v, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			*s = append(*s, trimmed)
		}
	}
	return nil
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	for _, a := range args {
		if a == "--version" || a == "-version" {
			_, _ = fmt.Fprintf(stdout, "guild-buildd %s (node-only %s/%s)\n", builddVersion, runtime.GOOS, runtime.GOARCH)
			return 0
		}
	}

	nodeArgs, ok := extractNodeModeArgs(args)
	if !ok {
		_, _ = fmt.Fprintln(stderr, "guild-buildd: this cross-built binary supports remote node mode only (`guild-buildd --node <enroll|run|status|service|uninstall>`).")
		return 2
	}
	return runNodeMode(ctx, nodeArgs, stdout, stderr)
}

func extractNodeModeArgs(args []string) ([]string, bool) {
	for i, a := range args {
		if a == "--" {
			return nil, false
		}
		if a == "--node" || a == "-node" || a == "--node=true" || a == "-node=true" {
			rest := make([]string, 0, len(args)-1)
			rest = append(rest, args[:i]...)
			rest = append(rest, args[i+1:]...)
			return rest, true
		}
	}
	return nil, false
}

func runNodeMode(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	var preHome string
	rest := args
	for len(rest) > 0 {
		if rest[0] == "--home" && len(rest) >= 2 {
			preHome = rest[1]
			rest = rest[2:]
			continue
		}
		if strings.HasPrefix(rest[0], "--home=") {
			preHome = strings.TrimPrefix(rest[0], "--home=")
			rest = rest[1:]
			continue
		}
		break
	}
	if len(rest) == 0 {
		printNodeUsage(stderr)
		return 2
	}

	sub := strings.ToLower(strings.TrimSpace(rest[0]))
	subArgs := rest[1:]

	switch sub {
	case "help", "-h", "--help":
		printNodeUsage(stdout)
		return 0
	case "version", "--version":
		_, _ = fmt.Fprintf(stdout, "guild-buildd %s (node-only %s/%s)\n", builddVersion, runtime.GOOS, runtime.GOARCH)
		return 0
	case "enroll", "register":
		return runNodeEnroll(ctx, preHome, subArgs, stdout, stderr)
	case "run":
		return runNodeAgent(ctx, preHome, subArgs, stdout, stderr)
	case "status":
		return runNodeStatus(ctx, preHome, subArgs, stdout, stderr)
	case "service":
		return runNodeService(ctx, preHome, subArgs, stdout, stderr)
	case "uninstall", "unregister", "leave":
		return runNodeUninstall(ctx, preHome, subArgs, stdout, stderr)
	default:
		_, _ = fmt.Fprintf(stderr, "guild-buildd --node: unknown subcommand %q\n", rest[0])
		printNodeUsage(stderr)
		return 2
	}
}

func printNodeUsage(w io.Writer) {
	_, _ = fmt.Fprintln(w, "Usage: guild-buildd --node <subcommand> [flags]")
	_, _ = fmt.Fprintln(w, "")
	_, _ = fmt.Fprintln(w, "Subcommands:")
	_, _ = fmt.Fprintln(w, "  enroll (register)   Enroll this build node with a Guild Hall hub using a one-time token and hub pin")
	_, _ = fmt.Fprintln(w, "  run                 Connect to the hub over pinned mTLS and execute dispatched build jobs")
	_, _ = fmt.Fprintln(w, "  status              Show enrollment state, certificate expiry, capabilities, disk, and service status")
	_, _ = fmt.Fprintln(w, "  service             Manage the platform service (install | uninstall | status)")
	_, _ = fmt.Fprintln(w, "  uninstall           Remove platform service, node certs, config, and work state")
}

func runNodeEnroll(ctx context.Context, preHome string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("guild-buildd --node enroll", flag.ContinueOnError)
	fs.SetOutput(stderr)

	homeFlag := fs.String("home", preHome, "node home directory")
	hubURL := fs.String("hub", "", "hub node channel URL (e.g. https://guildhall.ts.net:8483)")
	token := fs.String("token", "", "one-time enrollment token")
	pin := fs.String("pin", "", "hub CA SPKI SHA-256 pin (aliases: --hub-pin, --ca-sha256)")
	hubPinAlias := fs.String("hub-pin", "", "alias for --pin")
	caSHA256Alias := fs.String("ca-sha256", "", "alias for --pin")
	name := fs.String("name", "", "display name of this build node")
	osFlag := fs.String("os", "", "node OS override (windows|linux)")
	trustedSigning := fs.Bool("trusted-signing", false, "opt in to trusted signing on Windows nodes (default false; disallowed on Linux)")
	cacheCapGB := fs.Int64("cache-cap-gb", 30, "cache directory cap in GiB (default 30)")
	diskGuardPct := fs.Float64("disk-guard-pct", winbuild.DefaultDiskGuardPct, "refuse jobs when disk usage >= this percentage (default 85)")
	installService := fs.Bool("install-service", false, "install Windows service after enrolling")
	installUnit := fs.Bool("install-unit", false, "install Linux systemd unit after enrolling")
	serviceAccount := fs.String("account", "", "Windows service logon account (e.g. .\\guildnode)")
	serviceUser := fs.String("user", "guildnode", "Linux systemd service user")
	serviceName := fs.String("service-name", "", "override platform service/unit name")
	jsonOut := fs.Bool("json", false, "print JSON output")
	var labels stringSliceFlag
	fs.Var(&labels, "label", "node label (repeatable or comma-separated)")

	if err := fs.Parse(args); err != nil {
		return 2
	}

	effectivePin := firstNonEmpty(*pin, *hubPinAlias, *caSHA256Alias)
	if strings.TrimSpace(*hubURL) == "" || strings.TrimSpace(*token) == "" || effectivePin == "" {
		_, _ = fmt.Fprintln(stderr, "guild-buildd --node enroll: --hub, --token, and --pin (or --ca-sha256/--hub-pin) are required")
		return 2
	}

	var capBytes int64
	if *cacheCapGB > 0 {
		capBytes = (*cacheCapGB) << 30
	}

	res, err := winbuild.EnrollRemoteNode(ctx, winbuild.RemoteEnrollOptions{
		HomeDir:        *homeFlag,
		HubURL:         *hubURL,
		HubPin:         effectivePin,
		Token:          *token,
		Name:           *name,
		OS:             *osFlag,
		Version:        builddVersion,
		TrustedSigning: *trustedSigning,
		CacheCapBytes:  capBytes,
		DiskGuardPct:   *diskGuardPct,
		Labels:         labels,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "guild-buildd --node enroll: %v\n", err)
		return 1
	}

	if *installService || *installUnit {
		exe, _ := os.Executable()
		if _, serr := winbuild.InstallPlatformService(ctx, winbuild.ServiceInstallOptions{
			ServiceName: *serviceName,
			BinaryPath:  exe,
			HomeDir:     res.HomeDir,
			Account:     *serviceAccount,
			User:        *serviceUser,
			Start:       true,
		}); serr != nil {
			_, _ = fmt.Fprintf(stderr, "guild-buildd --node enroll: install service: %v\n", serr)
			return 1
		}
	}

	if *jsonOut {
		_ = json.NewEncoder(stdout).Encode(res)
		return 0
	}
	_, _ = fmt.Fprintf(stdout, "Enrolled build node %q (%s)\nOS:   %s/%s\nHome: %s\nHub:  %s\nCert: %s\nCapabilities: %s\n",
		res.Name, res.NodeID, res.OS, res.Arch, res.HomeDir, res.HubURL, res.CertSHA256, strings.Join(res.Capabilities, ", "))
	return 0
}

func runNodeAgent(ctx context.Context, preHome string, args []string, _, stderr io.Writer) int {
	fs := flag.NewFlagSet("guild-buildd --node run", flag.ContinueOnError)
	fs.SetOutput(stderr)

	homeFlag := fs.String("home", preHome, "node home directory")
	hubOverride := fs.String("hub", "", "optional hub URL override")
	serviceName := fs.String("service-name", "", "Windows service name")
	logLevel := fs.String("log-level", "info", "log level: debug|info|warn|error")

	if err := fs.Parse(args); err != nil {
		return 2
	}

	logger := slog.New(slog.NewJSONHandler(stderr, &slog.HandlerOptions{
		Level: parseSlogLevel(*logLevel),
	})).With("mod", "guild-buildd-node")

	agent, err := winbuild.NewRemoteNodeAgent(winbuild.RemoteNodeAgentConfig{
		HomeDir:        *homeFlag,
		HubURLOverride: *hubOverride,
		Version:        builddVersion,
		Logger:         logger,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "guild-buildd --node run: %v\n", err)
		if errors.Is(err, winbuild.ErrNodeNotEnrolled) {
			return 78
		}
		return 1
	}

	if winbuild.IsRunningAsWindowsService() {
		if err := winbuild.RunAsPlatformService(*serviceName, agent.Run); err != nil {
			logger.Error("windows node service exited with error", "err", err)
			return 1
		}
		return 0
	}

	if err := agent.Run(ctx); err != nil {
		logger.Error("node agent exited with error", "err", err)
		if errors.Is(err, winbuild.ErrNodeRevoked) {
			return 3
		}
		return 1
	}
	return 0
}

func runNodeStatus(ctx context.Context, preHome string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("guild-buildd --node status", flag.ContinueOnError)
	fs.SetOutput(stderr)

	homeFlag := fs.String("home", preHome, "node home directory")
	serviceName := fs.String("service-name", "", "platform service name")
	unitDir := fs.String("unit-dir", "", "optional systemd unit directory override")
	jsonOut := fs.Bool("json", false, "print JSON output")

	if err := fs.Parse(args); err != nil {
		return 2
	}

	rep, err := winbuild.InspectRemoteNodeStatus(ctx, *homeFlag, *serviceName, *unitDir)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "guild-buildd --node status: %v\n", err)
		return 1
	}
	if *jsonOut {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)
		return 0
	}
	state := "not enrolled"
	if rep.Enrolled {
		state = "enrolled"
	}
	_, _ = fmt.Fprintf(stdout, "Enrollment:   %s\nOS/Arch:      %s/%s\nHome:         %s\nNode:         %s (%s)\nHub:          %s\nCertificate:  %s (%s)\nCapabilities: %s\nDisk:         %.1f%% used\nService:      %s (installed=%v running=%v)\n",
		state, rep.OS, rep.Arch, rep.HomeDir, rep.Name, rep.NodeID, rep.HubURL, rep.CertStatus, rep.CertExpiresAtUTC,
		strings.Join(rep.Capabilities, ", "), rep.DiskUsedPct, rep.Service.Name, rep.Service.Installed, rep.Service.Running)
	return 0
}

func runNodeService(ctx context.Context, preHome string, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprintln(stderr, "Usage: guild-buildd --node service <install|uninstall|status> [flags]")
		return 2
	}
	action := strings.ToLower(strings.TrimSpace(args[0]))
	subArgs := args[1:]

	switch action {
	case "install":
		fs := flag.NewFlagSet("guild-buildd --node service install", flag.ContinueOnError)
		fs.SetOutput(stderr)
		homeFlag := fs.String("home", preHome, "node home directory")
		binaryPath := fs.String("binary", "", "path to guild-buildd executable")
		serviceName := fs.String("service-name", "", "service or unit name")
		account := fs.String("account", "", "Windows service logon account")
		password := fs.String("password", "", "Windows service logon password")
		user := fs.String("user", "guildnode", "Linux systemd user")
		unitDir := fs.String("unit-dir", "", "optional systemd unit directory")
		noStart := fs.Bool("no-start", false, "install without starting")
		if err := fs.Parse(subArgs); err != nil {
			return 2
		}
		homeDir, err := winbuild.ResolveNodeHomeDir(*homeFlag)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "guild-buildd --node service install: %v\n", err)
			return 1
		}
		bin := strings.TrimSpace(*binaryPath)
		if bin == "" {
			exe, err := os.Executable()
			if err != nil {
				_, _ = fmt.Fprintf(stderr, "guild-buildd --node service install: resolve executable: %v\n", err)
				return 1
			}
			bin = exe
		}
		installed, err := winbuild.InstallPlatformService(ctx, winbuild.ServiceInstallOptions{
			ServiceName: *serviceName,
			BinaryPath:  bin,
			HomeDir:     homeDir,
			Account:     *account,
			Password:    *password,
			User:        *user,
			UnitDir:     *unitDir,
			Start:       !*noStart,
		})
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "guild-buildd --node service install: %v\n", err)
			return 1
		}
		_, _ = fmt.Fprintf(stdout, "Installed build-node service: %s\n", installed)
		return 0

	case "uninstall":
		fs := flag.NewFlagSet("guild-buildd --node service uninstall", flag.ContinueOnError)
		fs.SetOutput(stderr)
		serviceName := fs.String("service-name", "", "service or unit name")
		unitDir := fs.String("unit-dir", "", "optional systemd unit directory")
		if err := fs.Parse(subArgs); err != nil {
			return 2
		}
		if err := winbuild.UninstallPlatformService(ctx, *serviceName, *unitDir); err != nil {
			_, _ = fmt.Fprintf(stderr, "guild-buildd --node service uninstall: %v\n", err)
			return 1
		}
		_, _ = fmt.Fprintln(stdout, "Uninstalled build-node service")
		return 0

	case "status":
		fs := flag.NewFlagSet("guild-buildd --node service status", flag.ContinueOnError)
		fs.SetOutput(stderr)
		serviceName := fs.String("service-name", "", "service or unit name")
		unitDir := fs.String("unit-dir", "", "optional systemd unit directory")
		jsonOut := fs.Bool("json", false, "print JSON output")
		if err := fs.Parse(subArgs); err != nil {
			return 2
		}
		st := winbuild.InspectPlatformService(ctx, *serviceName, *unitDir)
		if *jsonOut {
			_ = json.NewEncoder(stdout).Encode(st)
			return 0
		}
		_, _ = fmt.Fprintf(stdout, "%s: installed=%v running=%v (%s)\n", st.Name, st.Installed, st.Running, st.Detail)
		return 0

	default:
		_, _ = fmt.Fprintf(stderr, "guild-buildd --node service: unknown action %q\n", args[0])
		return 2
	}
}

func runNodeUninstall(ctx context.Context, preHome string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("guild-buildd --node uninstall", flag.ContinueOnError)
	fs.SetOutput(stderr)
	homeFlag := fs.String("home", preHome, "node home directory")
	serviceName := fs.String("service-name", "", "service or unit name")
	unitDir := fs.String("unit-dir", "", "optional systemd unit directory")
	keepCache := fs.Bool("keep-cache", false, "preserve <home>/cache")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if err := winbuild.UninstallRemoteNode(ctx, *homeFlag, *serviceName, *unitDir, *keepCache); err != nil {
		_, _ = fmt.Fprintf(stderr, "guild-buildd --node uninstall: %v\n", err)
		return 1
	}
	_, _ = fmt.Fprintln(stdout, "Uninstalled build node cleanly")
	return 0
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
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
