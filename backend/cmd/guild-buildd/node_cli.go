//go:build cgo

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
	"strings"

	"github.com/CodeByVoid/guildhall/backend/internal/node"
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

// extractNodeModeArgs detects `--node` / `-node` / `--node=true` anywhere before `--` and returns
// the remaining arguments for the node-mode subcommand dispatcher.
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
	// Support optional `--home <dir>` placed before the subcommand as well as after it.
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
		_, _ = fmt.Fprintf(stdout, "guild-buildd %s (node mode)\n", builddVersion)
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
	_, _ = fmt.Fprintln(w, "  enroll (register)   Enroll this Mac with a Guild Hall hub using a one-time token and hub pin")
	_, _ = fmt.Fprintln(w, "  run                 Connect to the hub over pinned mTLS and execute dispatched build jobs")
	_, _ = fmt.Fprintln(w, "  status              Show enrollment state, certificate expiry, capabilities, disk, cache, and LaunchAgent")
	_, _ = fmt.Fprintln(w, "  service             Manage the macOS LaunchAgent (install | uninstall | status)")
	_, _ = fmt.Fprintln(w, "  uninstall           Unload LaunchAgent and remove local node certs, config, and work state")
}

func runNodeEnroll(ctx context.Context, preHome string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("guild-buildd --node enroll", flag.ContinueOnError)
	fs.SetOutput(stderr)

	homeFlag := fs.String("home", preHome, "node home directory (default ~/GuildHallNode)")
	hubURL := fs.String("hub", "", "hub node channel URL (e.g. https://guildhall.ts.net:8483)")
	token := fs.String("token", "", "one-time enrollment token from P18 Add build node")
	pin := fs.String("pin", "", "hub CA SPKI SHA-256 pin (aliases: --hub-pin, --ca-sha256)")
	hubPinAlias := fs.String("hub-pin", "", "alias for --pin")
	caSHA256Alias := fs.String("ca-sha256", "", "alias for --pin")
	name := fs.String("name", "", "display name of this build node")
	osFlag := fs.String("os", "", "node OS override (macos|windows|linux)")
	trustedSigning := fs.Bool("trusted-signing", false, "opt in to trusted signing on this node (requires --signer-binary; default false)")
	signerBinary := fs.String("signer-binary", "", "path to local guild-signer executable (used only when --trusted-signing=true)")
	cacheCapGB := fs.Int64("cache-cap-gb", 30, "cache directory cap in GiB (default 30)")
	diskGuardPct := fs.Float64("disk-guard-pct", node.DefaultDiskGuardPct, "refuse jobs when disk usage >= this percentage (default 85)")
	installAgent := fs.Bool("install-agent", false, "install and load macOS LaunchAgent com.guildhall.buildnode after enrolling")
	plistDir := fs.String("plist-dir", "", "optional override for LaunchAgents directory")
	plistTemplate := fs.String("template", "", "optional path to com.guildhall.buildnode.plist.tmpl")
	noLoad := fs.Bool("no-load", false, "write plist without calling launchctl bootstrap (with --install-agent)")
	jsonOut := fs.Bool("json", false, "print machine-readable JSON output")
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

	res, err := node.Enroll(ctx, node.EnrollOptions{
		HomeDir:        *homeFlag,
		HubURL:         *hubURL,
		HubPin:         effectivePin,
		Token:          *token,
		Name:           *name,
		OS:             *osFlag,
		Version:        builddVersion,
		TrustedSigning: *trustedSigning,
		SignerBinary:   *signerBinary,
		CacheCapBytes:  capBytes,
		DiskGuardPct:   *diskGuardPct,
		Labels:         labels,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "guild-buildd --node enroll: %v\n", err)
		return 1
	}

	if *installAgent {
		exe, _ := os.Executable()
		la := &node.LaunchAgentManager{PlistDir: *plistDir}
		if _, lerr := la.Install(ctx, node.LaunchAgentConfig{
			Label:        node.LaunchAgentLabel,
			Binary:       exe,
			NodeHome:     res.HomeDir,
			TemplatePath: *plistTemplate,
		}, !*noLoad); lerr != nil {
			_, _ = fmt.Fprintf(stderr, "guild-buildd --node enroll: install LaunchAgent: %v\n", lerr)
			return 1
		}
	}

	if *jsonOut {
		_ = json.NewEncoder(stdout).Encode(res)
		return 0
	}
	_, _ = fmt.Fprintf(stdout, "Enrolled build node %q (%s)\nHome: %s\nHub:  %s\nCert: %s\nCapabilities: %s\n",
		res.Name, res.NodeID, res.HomeDir, res.HubURL, res.CertSHA256, strings.Join(res.Capabilities, ", "))
	return 0
}

func runNodeAgent(ctx context.Context, preHome string, args []string, _, stderr io.Writer) int {
	fs := flag.NewFlagSet("guild-buildd --node run", flag.ContinueOnError)
	fs.SetOutput(stderr)

	homeFlag := fs.String("home", preHome, "node home directory (default ~/GuildHallNode)")
	hubOverride := fs.String("hub", "", "optional hub URL override")
	profileFlag := fs.String("profile", os.Getenv("GUILDHALL_PROFILE"), "node hardware profile override: auto|lean|standard|plus")
	diskClassFlag := fs.String("disk-class", os.Getenv("GUILDHALL_DISK_CLASS"), "disk class override: auto|small|normal")
	toolchainsPath := fs.String("toolchains", os.Getenv("GUILDHALL_TOOLCHAINS_LOCK"), "optional path to toolchains.lock.yaml")
	cacheCapGB := fs.Int64("cache-cap-gb", 0, "optional cache cap override in GiB (0 uses node.yaml / 30 GiB)")
	logLevel := fs.String("log-level", "info", "log level: debug|info|warn|error")

	if err := fs.Parse(args); err != nil {
		return 2
	}

	logger := slog.New(slog.NewJSONHandler(stderr, &slog.HandlerOptions{
		Level: parseSlogLevel(*logLevel),
	})).With("mod", "guild-buildd-node")

	var capOverride int64
	if *cacheCapGB > 0 {
		capOverride = (*cacheCapGB) << 30
	}

	agent, err := node.NewAgent(node.AgentConfig{
		HomeDir:            *homeFlag,
		HubURLOverride:     *hubOverride,
		Version:            builddVersion,
		ProfileFlag:        *profileFlag,
		DiskClassFlag:      *diskClassFlag,
		ToolchainsLockPath: *toolchainsPath,
		CacheCapOverride:   capOverride,
		Logger:             logger,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "guild-buildd --node run: %v\n", err)
		if errors.Is(err, node.ErrNotEnrolled) {
			return 78
		}
		return 1
	}

	if err := agent.Run(ctx); err != nil {
		logger.Error("node agent exited with error", "err", err)
		if errors.Is(err, node.ErrNodeRevoked) {
			return 3
		}
		return 1
	}
	return 0
}

func runNodeStatus(ctx context.Context, preHome string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("guild-buildd --node status", flag.ContinueOnError)
	fs.SetOutput(stderr)

	homeFlag := fs.String("home", preHome, "node home directory (default ~/GuildHallNode)")
	plistDir := fs.String("plist-dir", "", "optional override for LaunchAgents directory")
	jsonOut := fs.Bool("json", false, "print machine-readable JSON output")

	if err := fs.Parse(args); err != nil {
		return 2
	}

	rep, err := node.InspectStatus(ctx, node.StatusOptions{
		HomeDir:     *homeFlag,
		LaunchAgent: &node.LaunchAgentManager{PlistDir: *plistDir},
	})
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
	_, _ = io.WriteString(stdout, node.FormatStatusText(rep))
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
		homeFlag := fs.String("home", preHome, "node home directory (default ~/GuildHallNode)")
		binaryPath := fs.String("binary", "", "path to guild-buildd binary (defaults to current executable)")
		plistDir := fs.String("plist-dir", "", "optional LaunchAgents directory override")
		tmplPath := fs.String("template", "", "optional path to com.guildhall.buildnode.plist.tmpl")
		noLoad := fs.Bool("no-load", false, "write plist without calling launchctl bootstrap")
		jsonOut := fs.Bool("json", false, "print machine-readable JSON output")
		if err := fs.Parse(subArgs); err != nil {
			return 2
		}
		homeDir, err := node.ResolveHomeDir(*homeFlag)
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
		la := &node.LaunchAgentManager{PlistDir: *plistDir}
		plistPath, err := la.Install(ctx, node.LaunchAgentConfig{
			Label:        node.LaunchAgentLabel,
			Binary:       bin,
			NodeHome:     homeDir,
			TemplatePath: *tmplPath,
		}, !*noLoad)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "guild-buildd --node service install: %v\n", err)
			return 1
		}
		if *jsonOut {
			_ = json.NewEncoder(stdout).Encode(map[string]any{
				"label":      node.LaunchAgentLabel,
				"plist_path": plistPath,
				"loaded":     !*noLoad,
			})
			return 0
		}
		_, _ = fmt.Fprintf(stdout, "Installed LaunchAgent %s at %s\n", node.LaunchAgentLabel, plistPath)
		return 0

	case "uninstall":
		fs := flag.NewFlagSet("guild-buildd --node service uninstall", flag.ContinueOnError)
		fs.SetOutput(stderr)
		plistDir := fs.String("plist-dir", "", "optional LaunchAgents directory override")
		if err := fs.Parse(subArgs); err != nil {
			return 2
		}
		la := &node.LaunchAgentManager{PlistDir: *plistDir}
		if err := la.Uninstall(ctx, node.LaunchAgentLabel); err != nil {
			_, _ = fmt.Fprintf(stderr, "guild-buildd --node service uninstall: %v\n", err)
			return 1
		}
		_, _ = fmt.Fprintf(stdout, "Uninstalled LaunchAgent %s\n", node.LaunchAgentLabel)
		return 0

	case "status":
		fs := flag.NewFlagSet("guild-buildd --node service status", flag.ContinueOnError)
		fs.SetOutput(stderr)
		plistDir := fs.String("plist-dir", "", "optional LaunchAgents directory override")
		jsonOut := fs.Bool("json", false, "print machine-readable JSON output")
		if err := fs.Parse(subArgs); err != nil {
			return 2
		}
		la := &node.LaunchAgentManager{PlistDir: *plistDir}
		st := la.Status(ctx, node.LaunchAgentLabel)
		if *jsonOut {
			_ = json.NewEncoder(stdout).Encode(st)
			return 0
		}
		_, _ = fmt.Fprintf(stdout, "%s: installed=%v loaded=%v pid=%d (%s)\n",
			st.Label, st.Installed, st.Loaded, st.PID, st.PlistPath)
		return 0

	default:
		_, _ = fmt.Fprintf(stderr, "guild-buildd --node service: unknown action %q\n", args[0])
		return 2
	}
}

func runNodeUninstall(ctx context.Context, preHome string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("guild-buildd --node uninstall", flag.ContinueOnError)
	fs.SetOutput(stderr)

	homeFlag := fs.String("home", preHome, "node home directory (default ~/GuildHallNode)")
	keepCache := fs.Bool("keep-cache", false, "preserve <home>/cache while removing certs, config, and jobs")
	plistDir := fs.String("plist-dir", "", "optional LaunchAgents directory override")
	jsonOut := fs.Bool("json", false, "print machine-readable JSON output")

	if err := fs.Parse(args); err != nil {
		return 2
	}

	rep, err := node.Uninstall(ctx, node.UninstallOptions{
		HomeDir:     *homeFlag,
		KeepCache:   *keepCache,
		LaunchAgent: &node.LaunchAgentManager{PlistDir: *plistDir},
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "guild-buildd --node uninstall: %v\n", err)
		return 1
	}

	if *jsonOut {
		_ = json.NewEncoder(stdout).Encode(rep)
		return 0
	}
	_, _ = fmt.Fprintf(stdout, "Uninstalled build node from %s (launchagent_unloaded=%v certs_removed=%v cache_removed=%v)\n",
		rep.HomeDir, rep.LaunchAgentUnloaded, rep.CertsRemoved, rep.CacheRemoved)
	return 0
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
