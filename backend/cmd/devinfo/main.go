// Command devinfo implements the guild-devinfo CLI and verification tool.
//
// Spec: Master Plan Part 22, Dev Plan §21.4–§21.6; built by WP-027.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/devinfo"
)

// Version is overridden at release build time via -ldflags "-X main.Version=...".
var Version = "0.1.0-dev"

type globalOpts struct {
	repoDir string
	asJSON  bool
	quiet   bool
	noColor bool
}

type multiStringFlag []string

func (m *multiStringFlag) String() string { return strings.Join(*m, ",") }
func (m *multiStringFlag) Set(v string) error {
	*m = append(*m, v)
	return nil
}

func outf(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, format, args...)
}

func outln(w io.Writer, args ...any) {
	_, _ = fmt.Fprintln(w, args...)
}

func outStr(w io.Writer, s string) {
	_, _ = io.WriteString(w, s)
}

func main() {
	code := run(context.Background(), os.Args[1:], os.Stdin, os.Stdout, os.Stderr, devinfo.ExecRunner{}, os.Getenv)
	os.Exit(code)
}

func run(
	ctx context.Context,
	args []string,
	stdin io.Reader,
	stdout, stderr io.Writer,
	runner devinfo.CommandRunner,
	getenv func(string) string,
) int {
	if runner == nil {
		runner = devinfo.ExecRunner{}
	}
	if getenv == nil {
		getenv = os.Getenv
	}

	g, rest, err := parseLeadingGlobalFlags(args)
	if err != nil {
		outf(stderr, "devinfo: %v\n", err)
		return devinfo.ExitUsage
	}
	if len(rest) == 0 {
		printUsage(stderr)
		return devinfo.ExitUsage
	}

	cmd := rest[0]
	subArgs := rest[1:]

	switch cmd {
	case "-h", "--help", "help":
		printUsage(stdout)
		return devinfo.ExitOK
	case "version":
		return runVersion(g, subArgs, stdout, stderr)
	case "init":
		return runInit(g, subArgs, stdout, stderr)
	case "verify":
		return runVerify(ctx, g, subArgs, stdout, stderr, runner)
	case "app":
		return runApp(g, subArgs, stdout, stderr)
	case "device":
		return runDevice(g, subArgs, stdout, stderr)
	case "secret":
		return runSecret(ctx, g, subArgs, stdin, stdout, stderr, runner, getenv)
	case "recipients":
		return runRecipients(ctx, g, subArgs, stdout, stderr, runner)
	case "updatekeys":
		return runRecipientsUpdateKeys(ctx, g, subArgs, stdout, stderr, runner)
	case "expiries":
		return runExpiries(g, subArgs, stdout, stderr)
	case "expiry":
		if len(subArgs) > 0 && subArgs[0] == "list" {
			return runExpiries(g, subArgs[1:], stdout, stderr)
		}
		outf(stderr, "devinfo expiry: unknown subcommand (expected `expiry list`)\n")
		return devinfo.ExitUsage
	case "codeowners":
		return runCodeowners(g, subArgs, stdout, stderr)
	default:
		outf(stderr, "devinfo: unknown command %q\n", cmd)
		printUsage(stderr)
		return devinfo.ExitUsage
	}
}

func printUsage(w io.Writer) {
	outStr(w, `Usage: devinfo [--repo <dir>] [--json] [--quiet] <command> [options]

Commands:
  verify                  Verify guild-devinfo schemas, encryption, indices, recipients, expiries, and app-repo
  init                    Scaffold a new guild-devinfo repository skeleton
  app new|add <key>       Scaffold registry/apps/<key>.yaml
  app sync                Generate or check app-repo Xcode/Gradle identity files
  device add|remove       Manage registry/devices/apple-devices.yaml
  secret add|rotate       Encrypt and index a secret via SOPS (.sops.yaml creation rules)
  secret show-to-env      Decrypt a secret locally for a release manager (refused on hub)
  recipients list|render|update|updatekeys
                          Inspect/update keys/recipients.yaml, .sops.yaml, and SOPS file keys
  expiries | expiry list  Show credential and membership expiry schedule
  codeowners render       Generate or check CODEOWNERS
  version                 Print CLI version
`)
}

func parseLeadingGlobalFlags(args []string) (globalOpts, []string, error) {
	var g globalOpts
	i := 0
	for i < len(args) {
		a := args[i]
		if !strings.HasPrefix(a, "-") || a == "-" || a == "--" {
			break
		}
		switch {
		case a == "-h" || a == "--help":
			return g, args[i:], nil
		case a == "--json" || a == "-json":
			g.asJSON = true
			i++
		case a == "--quiet" || a == "-quiet":
			g.quiet = true
			i++
		case a == "--no-color" || a == "-no-color":
			g.noColor = true
			i++
		case a == "--repo" || a == "-repo":
			if i+1 >= len(args) {
				return g, nil, fmt.Errorf("flag %s requires a value", a)
			}
			g.repoDir = args[i+1]
			i += 2
		case strings.HasPrefix(a, "--repo="):
			g.repoDir = strings.TrimPrefix(a, "--repo=")
			i++
		case strings.HasPrefix(a, "-repo="):
			g.repoDir = strings.TrimPrefix(a, "-repo=")
			i++
		default:
			return g, nil, fmt.Errorf("unknown global flag %q", a)
		}
	}
	return g, args[i:], nil
}

func bindGlobalFlags(fs *flag.FlagSet, g *globalOpts) {
	fs.StringVar(&g.repoDir, "repo", g.repoDir, "Path to guild-devinfo repository (defaults to git root or current directory)")
	fs.BoolVar(&g.asJSON, "json", g.asJSON, "Emit machine-readable JSON output")
	fs.BoolVar(&g.quiet, "quiet", g.quiet, "Suppress non-error output")
	fs.BoolVar(&g.noColor, "no-color", g.noColor, "Disable ANSI color output")
}

// parseInterspersed parses flags even when positional arguments appear before flags
// (e.g. `devinfo app new my-app --owner member:taylor`).
func parseInterspersed(fs *flag.FlagSet, args []string) ([]string, error) {
	var flagArgs []string
	var posArgs []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			posArgs = append(posArgs, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			posArgs = append(posArgs, a)
			continue
		}
		trimmed := strings.TrimLeft(a, "-")
		name, _, hasEq := strings.Cut(trimmed, "=")
		f := fs.Lookup(name)
		if f == nil {
			// Let fs.Parse report the standard unknown-flag error.
			flagArgs = append(flagArgs, a)
			continue
		}
		flagArgs = append(flagArgs, a)
		if !hasEq && !isBoolFlag(f) {
			if i+1 < len(args) {
				i++
				flagArgs = append(flagArgs, args[i])
			}
		}
	}
	if err := fs.Parse(flagArgs); err != nil {
		return nil, err
	}
	posArgs = append(posArgs, fs.Args()...)
	return posArgs, nil
}

type boolFlagger interface {
	IsBoolFlag() bool
}

func isBoolFlag(f *flag.Flag) bool {
	bf, ok := f.Value.(boolFlagger)
	return ok && bf.IsBoolFlag()
}

func resolveRepoDir(explicit string) (string, error) {
	if strings.TrimSpace(explicit) != "" {
		return explicit, nil
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	dir := wd
	for {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return dir, nil
		}
		if _, err := os.Stat(filepath.Join(dir, "registry", "team.yaml")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return wd, nil
		}
		dir = parent
	}
}

func parseNowFlag(raw string) (time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC(), nil
	}
	return devinfo.ParseDate(s)
}

func writeJSON(w io.Writer, v any) int {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return devinfo.ExitFindings
	}
	return devinfo.ExitOK
}

func reportError(stderr io.Writer, asJSON bool, err error) int {
	code := devinfo.ExitCodeOf(err)
	if asJSON {
		_ = writeJSON(stderr, map[string]any{
			"ok":        false,
			"exit_code": code,
			"error":     err.Error(),
		})
	} else {
		outf(stderr, "devinfo: %v\n", err)
	}
	return code
}

// =========================================================================
// Subcommand Handlers
// =========================================================================

func runVersion(g globalOpts, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("version", flag.ContinueOnError)
	fs.SetOutput(stderr)
	bindGlobalFlags(fs, &g)
	if _, err := parseInterspersed(fs, args); err != nil {
		return devinfo.ExitUsage
	}
	if g.asJSON {
		return writeJSON(stdout, map[string]string{"version": Version})
	}
	outf(stdout, "devinfo %s\n", Version)
	return devinfo.ExitOK
}

func runInit(g globalOpts, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(stderr)
	bindGlobalFlags(fs, &g)
	var org, domain, outDir, tsURL, owner, nowStr string
	fs.StringVar(&org, "org", "", "Organization name")
	fs.StringVar(&domain, "team-domain", "", "Primary team domain (e.g. example.com)")
	fs.StringVar(&outDir, "out", "", "Output directory for scaffolded guild-devinfo repo")
	fs.StringVar(&tsURL, "timestamp-url", "", "Windows signing RFC 3161 timestamp server HTTPS URL")
	fs.StringVar(&owner, "owner", "member:owner", "Initial owner contact (member:<id>)")
	fs.StringVar(&nowStr, "now", "", "Override clock (RFC3339 or YYYY-MM-DD)")

	if _, err := parseInterspersed(fs, args); err != nil {
		return devinfo.ExitUsage
	}
	if outDir == "" {
		outDir = g.repoDir
	}
	now, err := parseNowFlag(nowStr)
	if err != nil {
		return reportError(stderr, g.asJSON, &devinfo.CLIError{Code: devinfo.ExitUsage, Msg: "invalid --now", Err: err})
	}
	files, err := devinfo.InitRepo(devinfo.InitOptions{
		OutDir:       outDir,
		Org:          org,
		TeamDomain:   domain,
		TimestampURL: tsURL,
		OwnerMember:  owner,
		Now:          now,
	})
	if err != nil {
		return reportError(stderr, g.asJSON, err)
	}
	if g.asJSON {
		return writeJSON(stdout, map[string]any{"ok": true, "out": outDir, "files": files})
	}
	if !g.quiet {
		outf(stdout, "Initialized guild-devinfo repository in %s (%d files)\n", outDir, len(files))
	}
	return devinfo.ExitOK
}

func runVerify(ctx context.Context, g globalOpts, args []string, stdout, stderr io.Writer, runner devinfo.CommandRunner) int {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	fs.SetOutput(stderr)
	bindGlobalFlags(fs, &g)

	var appRepo, appKey, matchBranch, winProvider, nowStr, scanRange string
	var strict bool
	var warnDays int
	fs.StringVar(&appRepo, "app-repo", "", "Optional path to app repository for cross-check")
	fs.StringVar(&appKey, "app", "", "Optional expected app key when verifying --app-repo")
	fs.StringVar(&matchBranch, "match-branch", "", "Verify a fastlane match branch (e.g. match/ABCDE12345)")
	fs.StringVar(&winProvider, "windows-provider", "", "Windows signing provider (none|self_signed_test|local_pfx|external)")
	fs.BoolVar(&strict, "strict", false, "Treat warnings as failures")
	fs.StringVar(&nowStr, "now", "", "Override clock (RFC3339 or YYYY-MM-DD)")
	fs.IntVar(&warnDays, "warn-days", 30, "Warn on credentials expiring within N days")
	fs.StringVar(&scanRange, "scan-range", "", "Git commit range (<base>..<head>) to scan for DV012 plaintext secrets")

	if _, err := parseInterspersed(fs, args); err != nil {
		return devinfo.ExitUsage
	}
	repoDir, err := resolveRepoDir(g.repoDir)
	if err != nil {
		return reportError(stderr, g.asJSON, &devinfo.CLIError{Code: devinfo.ExitUsage, Msg: "resolve repo dir", Err: err})
	}
	now, err := parseNowFlag(nowStr)
	if err != nil {
		return reportError(stderr, g.asJSON, &devinfo.CLIError{Code: devinfo.ExitUsage, Msg: "invalid --now", Err: err})
	}

	report, err := devinfo.Verify(ctx, devinfo.VerifyOptions{
		RepoDir:         repoDir,
		AppRepoDir:      appRepo,
		AppKey:          appKey,
		MatchBranch:     matchBranch,
		WindowsProvider: winProvider,
		Strict:          strict,
		WarnDays:        warnDays,
		Now:             now,
		ScanRange:       scanRange,
		Runner:          runner,
	})
	if err != nil {
		return reportError(stderr, g.asJSON, err)
	}

	if g.asJSON {
		_ = writeJSON(stdout, report)
	} else {
		for _, f := range report.Findings {
			outf(stdout, "%s %s %s %s\n", f.Code, f.Level, f.Path, f.Message)
		}
		if !g.quiet {
			if report.OK {
				outf(stdout, "OK (%d errors, %d warnings)\n", report.Summary.Errors, report.Summary.Warnings)
			} else {
				outf(stdout, "FAILED (%d errors, %d warnings)\n", report.Summary.Errors, report.Summary.Warnings)
			}
		}
	}
	if !report.OK {
		return devinfo.ExitFindings
	}
	return devinfo.ExitOK
}

func runApp(g globalOpts, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		outln(stderr, "devinfo app: subcommand required (new | add | sync)")
		return devinfo.ExitUsage
	}
	sub := args[0]
	subArgs := args[1:]
	switch sub {
	case "new", "add":
		fs := flag.NewFlagSet("app "+sub, flag.ContinueOnError)
		fs.SetOutput(stderr)
		bindGlobalFlags(fs, &g)
		var key, displayEN, displayZH, teamID, bundleBase, platformsCSV, ownersCSV, marketing, envsCSV, playAcct, winDist, winID string
		fs.StringVar(&key, "key", "", "App key (^[a-z][a-z0-9-]{2,30}$)")
		fs.StringVar(&displayEN, "display-en", "", "English display name")
		fs.StringVar(&displayZH, "display-zh", "", "Simplified Chinese (zh-Hans) display name")
		fs.StringVar(&teamID, "team", "", "Apple 10-char Team ID")
		fs.StringVar(&bundleBase, "bundle-base", "", "Base bundle/application ID (e.g. com.example.myapp)")
		fs.StringVar(&platformsCSV, "platforms", "", "Comma-separated platforms (ios,macos,tvos,android,windows)")
		fs.StringVar(&ownersCSV, "owner", "", "Comma-separated owner member refs (member:<id>)")
		fs.StringVar(&marketing, "marketing", "0.1.0", "Initial SemVer marketing version")
		fs.StringVar(&envsCSV, "environments", "dev,staging,prod", "Comma-separated environments")
		fs.StringVar(&playAcct, "play-account", "", "Optional Google Play account key")
		fs.StringVar(&winDist, "windows-distribution", "sideload", "Windows distribution mode (sideload|store)")
		fs.StringVar(&winID, "windows-identity", "", "Optional Windows MSIX identity name")

		pos, err := parseInterspersed(fs, subArgs)
		if err != nil {
			return devinfo.ExitUsage
		}
		if key == "" && len(pos) > 0 {
			key = pos[0]
		}
		if key == "" {
			return reportError(stderr, g.asJSON, &devinfo.CLIError{Code: devinfo.ExitUsage, Msg: "app key is required"})
		}
		repoDir, err := resolveRepoDir(g.repoDir)
		if err != nil {
			return reportError(stderr, g.asJSON, err)
		}
		app, relPath, err := devinfo.AppNew(repoDir, key, devinfo.AppNewOptions{
			DisplayEN:           displayEN,
			DisplayZhHans:       displayZH,
			TeamID:              teamID,
			BundleBase:          bundleBase,
			Platforms:           splitCSV(platformsCSV),
			Owners:              splitCSV(ownersCSV),
			Marketing:           marketing,
			Environments:        splitCSV(envsCSV),
			PlayAccount:         playAcct,
			WindowsDistribution: winDist,
			WindowsIdentity:     winID,
		})
		if err != nil {
			return reportError(stderr, g.asJSON, err)
		}
		if g.asJSON {
			return writeJSON(stdout, map[string]any{"ok": true, "path": relPath, "app": app})
		}
		if !g.quiet {
			outf(stdout, "Created %s\n", relPath)
		}
		return devinfo.ExitOK

	case "sync":
		fs := flag.NewFlagSet("app sync", flag.ContinueOnError)
		fs.SetOutput(stderr)
		bindGlobalFlags(fs, &g)
		var appRepo, appKey string
		var checkOnly bool
		fs.StringVar(&appRepo, "app-repo", "", "Path to app repository")
		fs.StringVar(&appKey, "app", "", "Optional app key override")
		fs.BoolVar(&checkOnly, "check", false, "Check whether generated identity files are up to date without writing")
		if _, err := parseInterspersed(fs, subArgs); err != nil {
			return devinfo.ExitUsage
		}
		repoDir, err := resolveRepoDir(g.repoDir)
		if err != nil {
			return reportError(stderr, g.asJSON, err)
		}
		res, err := devinfo.AppSync(repoDir, appRepo, appKey, checkOnly)
		if err != nil {
			if g.asJSON && res != nil {
				_ = writeJSON(stdout, map[string]any{"ok": false, "result": res, "error": err.Error()})
				return devinfo.ExitCodeOf(err)
			}
			return reportError(stderr, g.asJSON, err)
		}
		if g.asJSON {
			return writeJSON(stdout, map[string]any{"ok": true, "result": res})
		}
		if !g.quiet {
			outf(stdout, "Synced %d identity file(s) for %s\n", len(res.Files), res.AppKey)
		}
		return devinfo.ExitOK

	default:
		outf(stderr, "devinfo app: unknown subcommand %q (expected new, add, or sync)\n", sub)
		return devinfo.ExitUsage
	}
}

func runDevice(g globalOpts, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		outln(stderr, "devinfo device: subcommand required (add | remove)")
		return devinfo.ExitUsage
	}
	sub := args[0]
	subArgs := args[1:]
	switch sub {
	case "add":
		fs := flag.NewFlagSet("device add", flag.ContinueOnError)
		fs.SetOutput(stderr)
		bindGlobalFlags(fs, &g)
		var udid, model, devType, name, owner, nowStr string
		fs.StringVar(&udid, "udid", "", "Apple device UDID")
		fs.StringVar(&model, "model", "", "Device model (e.g. iPhone17,1)")
		fs.StringVar(&devType, "type", "", "Device type (iphone|ipad|mac|appletv|watch|vision)")
		fs.StringVar(&name, "name", "", "Human-friendly device name")
		fs.StringVar(&owner, "owner", "", "Owner member ref (member:<id>)")
		fs.StringVar(&nowStr, "now", "", "Override clock (RFC3339 or YYYY-MM-DD)")
		if _, err := parseInterspersed(fs, subArgs); err != nil {
			return devinfo.ExitUsage
		}
		repoDir, err := resolveRepoDir(g.repoDir)
		if err != nil {
			return reportError(stderr, g.asJSON, err)
		}
		now, err := parseNowFlag(nowStr)
		if err != nil {
			return reportError(stderr, g.asJSON, &devinfo.CLIError{Code: devinfo.ExitUsage, Msg: "invalid --now", Err: err})
		}
		entry, err := devinfo.DeviceAdd(repoDir, devinfo.DeviceAddOptions{
			UDID:  udid,
			Model: model,
			Type:  devType,
			Name:  name,
			Owner: owner,
			Now:   now,
		})
		if err != nil {
			return reportError(stderr, g.asJSON, err)
		}
		if g.asJSON {
			return writeJSON(stdout, map[string]any{"ok": true, "device": entry})
		}
		if !g.quiet {
			outf(stdout, "Added device %s (%s, %s)\n", entry.UDID, entry.Type, entry.Name)
		}
		return devinfo.ExitOK

	case "remove":
		fs := flag.NewFlagSet("device remove", flag.ContinueOnError)
		fs.SetOutput(stderr)
		bindGlobalFlags(fs, &g)
		var udid, nowStr string
		var purge bool
		fs.StringVar(&udid, "udid", "", "Apple device UDID to remove")
		fs.StringVar(&nowStr, "now", "", "Override clock (RFC3339 or YYYY-MM-DD)")
		fs.BoolVar(&purge, "purge", false, "Delete the entry instead of marking removed date")
		pos, err := parseInterspersed(fs, subArgs)
		if err != nil {
			return devinfo.ExitUsage
		}
		if udid == "" && len(pos) > 0 {
			udid = pos[0]
		}
		repoDir, err := resolveRepoDir(g.repoDir)
		if err != nil {
			return reportError(stderr, g.asJSON, err)
		}
		now, err := parseNowFlag(nowStr)
		if err != nil {
			return reportError(stderr, g.asJSON, &devinfo.CLIError{Code: devinfo.ExitUsage, Msg: "invalid --now", Err: err})
		}
		entry, err := devinfo.DeviceRemove(repoDir, devinfo.DeviceRemoveOptions{
			UDID:  udid,
			Now:   now,
			Purge: purge,
		})
		if err != nil {
			return reportError(stderr, g.asJSON, err)
		}
		if g.asJSON {
			return writeJSON(stdout, map[string]any{"ok": true, "device": entry, "purged": purge})
		}
		if !g.quiet {
			outf(stdout, "Removed device %s\n", entry.UDID)
		}
		return devinfo.ExitOK

	default:
		outf(stderr, "devinfo device: unknown subcommand %q (expected add or remove)\n", sub)
		return devinfo.ExitUsage
	}
}

func runSecret(
	ctx context.Context,
	g globalOpts,
	args []string,
	stdin io.Reader,
	stdout, stderr io.Writer,
	runner devinfo.CommandRunner,
	getenv func(string) string,
) int {
	if len(args) == 0 {
		outln(stderr, "devinfo secret: subcommand required (add | rotate | show-to-env)")
		return devinfo.ExitUsage
	}
	sub := args[0]
	subArgs := args[1:]

	// Policy guard (Dev Plan §21.4 & §21.13): NEVER accept a secret value on argv!
	if sub == "add" || sub == "rotate" {
		if err := rejectSecretValueArgv(subArgs); err != nil {
			return reportError(stderr, g.asJSON, err)
		}
	}

	switch sub {
	case "add":
		fs := flag.NewFlagSet("secret add", flag.ContinueOnError)
		fs.SetOutput(stderr)
		bindGlobalFlags(fs, &g)
		var id, kind, filePath, yamlKey, owner, expires, rotateEvery, usedByCSV, appFlag, nowStr string
		var fromStdin, noCommit bool
		fs.StringVar(&id, "id", "", "Credential ID in credentials.yaml")
		fs.StringVar(&kind, "kind", "", "Credential kind (see credentials.schema.json)")
		fs.StringVar(&filePath, "file", "", "Path to plaintext input file")
		fs.BoolVar(&fromStdin, "from-stdin", false, "Read plaintext secret from stdin")
		fs.StringVar(&yamlKey, "yaml-key", "", "Wrap plaintext value under this YAML key")
		fs.StringVar(&owner, "owner", "", "Owner member ref (member:<id>)")
		fs.StringVar(&expires, "expires", "never", "Expiry date YYYY-MM-DD or \"never\"")
		fs.StringVar(&rotateEvery, "rotate-every", "never", "Rotation cadence <N>d or \"never\"")
		fs.StringVar(&usedByCSV, "used-by", "", "Comma-separated app keys or \"*\"")
		fs.StringVar(&appFlag, "app", "", "Alias for --used-by <app>")
		fs.BoolVar(&noCommit, "no-commit", true, "Do not create a git commit")
		fs.StringVar(&nowStr, "now", "", "Override clock (RFC3339 or YYYY-MM-DD)")

		pos, err := parseInterspersed(fs, subArgs)
		if err != nil {
			return devinfo.ExitUsage
		}
		var targetPath string
		if len(pos) > 1 {
			return reportError(stderr, g.asJSON, &devinfo.CLIError{
				Code: devinfo.ExitPolicyRefused,
				Msg:  "refusing extra positional arguments; never pass secret values on the command line (use --file or --from-stdin)",
			})
		}
		if len(pos) == 1 {
			targetPath = pos[0]
		}
		if usedByCSV == "" && appFlag != "" {
			usedByCSV = appFlag
		}
		repoDir, err := resolveRepoDir(g.repoDir)
		if err != nil {
			return reportError(stderr, g.asJSON, err)
		}
		now, err := parseNowFlag(nowStr)
		if err != nil {
			return reportError(stderr, g.asJSON, &devinfo.CLIError{Code: devinfo.ExitUsage, Msg: "invalid --now", Err: err})
		}
		var inputBytes []byte
		if fromStdin {
			b, rErr := io.ReadAll(stdin)
			if rErr != nil {
				return reportError(stderr, g.asJSON, rErr)
			}
			inputBytes = b
		}
		entry, err := devinfo.SecretAdd(ctx, devinfo.SecretAddOptions{
			RepoDir:     repoDir,
			ID:          id,
			Kind:        kind,
			Path:        targetPath,
			InputFile:   filePath,
			InputBytes:  inputBytes,
			YAMLKey:     yamlKey,
			Owner:       owner,
			Expires:     expires,
			RotateEvery: rotateEvery,
			UsedBy:      splitCSV(usedByCSV),
			Now:         now,
			Runner:      runner,
		})
		if err != nil {
			return reportError(stderr, g.asJSON, err)
		}
		if g.asJSON {
			return writeJSON(stdout, map[string]any{"ok": true, "credential": entry})
		}
		if !g.quiet {
			outf(stdout, "Encrypted %s (id=%s)\n", entry.Path, entry.ID)
		}
		return devinfo.ExitOK

	case "rotate":
		fs := flag.NewFlagSet("secret rotate", flag.ContinueOnError)
		fs.SetOutput(stderr)
		bindGlobalFlags(fs, &g)
		var id, filePath, yamlKey, expires, reason, nowStr string
		var fromStdin bool
		fs.StringVar(&id, "id", "", "Credential ID or repo-relative path")
		fs.StringVar(&filePath, "file", "", "Path to new plaintext input file")
		fs.BoolVar(&fromStdin, "from-stdin", false, "Read new plaintext secret from stdin")
		fs.StringVar(&yamlKey, "yaml-key", "", "Wrap plaintext value under this YAML key")
		fs.StringVar(&expires, "expires", "", "Optional updated expiry date YYYY-MM-DD or \"never\"")
		fs.StringVar(&reason, "reason", "", "Optional rotation reason")
		fs.StringVar(&nowStr, "now", "", "Override clock (RFC3339 or YYYY-MM-DD)")

		pos, err := parseInterspersed(fs, subArgs)
		if err != nil {
			return devinfo.ExitUsage
		}
		if len(pos) > 1 {
			return reportError(stderr, g.asJSON, &devinfo.CLIError{
				Code: devinfo.ExitPolicyRefused,
				Msg:  "refusing extra positional arguments; never pass secret values on the command line (use --file or --from-stdin)",
			})
		}
		target := id
		if target == "" && len(pos) == 1 {
			target = pos[0]
		}
		repoDir, err := resolveRepoDir(g.repoDir)
		if err != nil {
			return reportError(stderr, g.asJSON, err)
		}
		now, err := parseNowFlag(nowStr)
		if err != nil {
			return reportError(stderr, g.asJSON, &devinfo.CLIError{Code: devinfo.ExitUsage, Msg: "invalid --now", Err: err})
		}
		var inputBytes []byte
		if fromStdin {
			b, rErr := io.ReadAll(stdin)
			if rErr != nil {
				return reportError(stderr, g.asJSON, rErr)
			}
			inputBytes = b
		}
		entry, err := devinfo.SecretRotate(ctx, devinfo.SecretRotateOptions{
			RepoDir:    repoDir,
			Target:     target,
			InputFile:  filePath,
			InputBytes: inputBytes,
			YAMLKey:    yamlKey,
			Expires:    expires,
			Now:        now,
			Runner:     runner,
		})
		if err != nil {
			return reportError(stderr, g.asJSON, err)
		}
		if g.asJSON {
			return writeJSON(stdout, map[string]any{"ok": true, "credential": entry, "reason": reason})
		}
		if !g.quiet {
			outf(stdout, "Rotated %s (id=%s, last_rotated=%s)\n", entry.Path, entry.ID, entry.LastRotated)
		}
		return devinfo.ExitOK

	case "show-to-env":
		if err := devinfo.CheckLocalSecretPolicy(getenv, ""); err != nil {
			return reportError(stderr, g.asJSON, err)
		}
		fs := flag.NewFlagSet("secret show-to-env", flag.ContinueOnError)
		fs.SetOutput(stderr)
		bindGlobalFlags(fs, &g)
		pos, err := parseInterspersed(fs, subArgs)
		if err != nil {
			return devinfo.ExitUsage
		}
		if len(pos) < 2 {
			return reportError(stderr, g.asJSON, &devinfo.CLIError{Code: devinfo.ExitUsage, Msg: "usage: devinfo secret show-to-env <path-or-id> <ENV_NAME>"})
		}
		repoDir, err := resolveRepoDir(g.repoDir)
		if err != nil {
			return reportError(stderr, g.asJSON, err)
		}
		target := pos[0]
		envKey := pos[1]
		out, errOut, runErr := runner.Run(ctx, repoDir, nil, "sops", "--decrypt", "--extract", fmt.Sprintf("[%q]", envKey), target)
		if runErr != nil {
			if devinfo.ExitCodeOf(runErr) == devinfo.ExitToolMissing {
				return reportError(stderr, g.asJSON, runErr)
			}
			return reportError(stderr, g.asJSON, &devinfo.CLIError{
				Code: devinfo.ExitCryptoError,
				Msg:  fmt.Sprintf("sops decrypt failed: %s", strings.TrimSpace(string(errOut))),
				Err:  runErr,
			})
		}
		outf(stdout, "%s\n", strings.TrimRight(string(out), "\r\n"))
		return devinfo.ExitOK

	default:
		outf(stderr, "devinfo secret: unknown subcommand %q (expected add, rotate, or show-to-env)\n", sub)
		return devinfo.ExitUsage
	}
}

func rejectSecretValueArgv(args []string) error {
	forbidden := []string{"--value", "-value", "--secret", "-secret", "--password", "-password", "--content", "-content", "--plaintext", "-plaintext"}
	for _, a := range args {
		low := strings.ToLower(a)
		for _, f := range forbidden {
			if low == f || strings.HasPrefix(low, f+"=") {
				return &devinfo.CLIError{
					Code: devinfo.ExitPolicyRefused,
					Msg:  fmt.Sprintf("flag %q is forbidden: never pass secret values on argv (use --file or --from-stdin)", f),
				}
			}
		}
	}
	return nil
}

func runRecipients(ctx context.Context, g globalOpts, args []string, stdout, stderr io.Writer, runner devinfo.CommandRunner) int {
	if len(args) == 0 {
		outln(stderr, "devinfo recipients: subcommand required (list | render | update | updatekeys)")
		return devinfo.ExitUsage
	}
	sub := args[0]
	subArgs := args[1:]
	switch sub {
	case "updatekeys":
		return runRecipientsUpdateKeys(ctx, g, subArgs, stdout, stderr, runner)

	case "render":
		fs := flag.NewFlagSet("recipients render", flag.ContinueOnError)
		fs.SetOutput(stderr)
		bindGlobalFlags(fs, &g)
		if _, err := parseInterspersed(fs, subArgs); err != nil {
			return devinfo.ExitUsage
		}
		repoDir, err := resolveRepoDir(g.repoDir)
		if err != nil {
			return reportError(stderr, g.asJSON, err)
		}
		cfg, err := devinfo.RecipientsRender(repoDir)
		if err != nil {
			return reportError(stderr, g.asJSON, err)
		}
		if g.asJSON {
			return writeJSON(stdout, map[string]any{"ok": true, "sops": cfg})
		}
		if !g.quiet {
			outf(stdout, "Rendered .sops.yaml (%d creation rule(s))\n", len(cfg.CreationRules))
		}
		return devinfo.ExitOK

	case "list":
		fs := flag.NewFlagSet("recipients list", flag.ContinueOnError)
		fs.SetOutput(stderr)
		bindGlobalFlags(fs, &g)
		var withFiles bool
		fs.BoolVar(&withFiles, "files", false, "Also list every SOPS file each recipient can decrypt")
		if _, err := parseInterspersed(fs, subArgs); err != nil {
			return devinfo.ExitUsage
		}
		repoDir, err := resolveRepoDir(g.repoDir)
		if err != nil {
			return reportError(stderr, g.asJSON, err)
		}
		items, err := devinfo.RecipientsList(repoDir, withFiles)
		if err != nil {
			return reportError(stderr, g.asJSON, err)
		}
		if g.asJSON {
			return writeJSON(stdout, map[string]any{"ok": true, "recipients": items})
		}
		tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
		outln(tw, "NAME\tROLE\tMEMBER\tADDED\tAGE")
		for _, r := range items {
			outf(tw, "%s\t%s\t%s\t%s\t%s\n", r.Name, r.Role, r.Member, r.Added, r.Age)
			if withFiles {
				for _, f := range r.Files {
					outf(tw, "  - %s\t\t\t\t\n", f)
				}
			}
		}
		_ = tw.Flush()
		return devinfo.ExitOK

	case "update":
		fs := flag.NewFlagSet("recipients update", flag.ContinueOnError)
		fs.SetOutput(stderr)
		bindGlobalFlags(fs, &g)
		var adds, removes multiStringFlag
		var role, member, nowStr string
		var dryRun bool
		fs.Var(&adds, "add", "Add recipient in name=age1... format (repeatable)")
		fs.Var(&removes, "remove", "Remove recipient by name (repeatable)")
		fs.StringVar(&role, "role", "", "Optional explicit role for --add entries")
		fs.StringVar(&member, "member", "", "Optional member:<id> for release_manager --add entries")
		fs.BoolVar(&dryRun, "dry-run", false, "Preview changes without writing or calling sops")
		fs.StringVar(&nowStr, "now", "", "Override clock (RFC3339 or YYYY-MM-DD)")
		if _, err := parseInterspersed(fs, subArgs); err != nil {
			return devinfo.ExitUsage
		}
		repoDir, err := resolveRepoDir(g.repoDir)
		if err != nil {
			return reportError(stderr, g.asJSON, err)
		}
		now, err := parseNowFlag(nowStr)
		if err != nil {
			return reportError(stderr, g.asJSON, &devinfo.CLIError{Code: devinfo.ExitUsage, Msg: "invalid --now", Err: err})
		}
		var addEntries []devinfo.RecipientEntry
		for _, spec := range adds {
			name, ageKey, ok := strings.Cut(spec, "=")
			if !ok || strings.TrimSpace(name) == "" || strings.TrimSpace(ageKey) == "" {
				return reportError(stderr, g.asJSON, &devinfo.CLIError{Code: devinfo.ExitUsage, Msg: fmt.Sprintf("invalid --add %q (expected name=age1...)", spec)})
			}
			addEntries = append(addEntries, devinfo.RecipientEntry{
				Name:   strings.TrimSpace(name),
				Age:    strings.TrimSpace(ageKey),
				Role:   role,
				Member: member,
			})
		}
		res, err := devinfo.RecipientsUpdate(ctx, devinfo.RecipientsUpdateOptions{
			RepoDir: repoDir,
			Add:     addEntries,
			Remove:  removes,
			DryRun:  dryRun,
			Now:     now,
			Runner:  runner,
		})
		if err != nil {
			return reportError(stderr, g.asJSON, err)
		}
		if g.asJSON {
			return writeJSON(stdout, map[string]any{"ok": true, "result": res})
		}
		if !g.quiet {
			outf(stdout, "Recipients updated (added=%d, removed=%d, files=%d)\n", len(res.Added), len(res.Removed), len(res.UpdatedFiles))
			for name, rotFiles := range res.RotationList {
				outf(stdout, "Rotation required for removed recipient %s (%d file(s)):\n", name, len(rotFiles))
				for _, rf := range rotFiles {
					outf(stdout, "  - %s\n", rf)
				}
			}
		}
		return devinfo.ExitOK

	default:
		outf(stderr, "devinfo recipients: unknown subcommand %q (expected list, render, update, or updatekeys)\n", sub)
		return devinfo.ExitUsage
	}
}

func runRecipientsUpdateKeys(ctx context.Context, g globalOpts, args []string, stdout, stderr io.Writer, runner devinfo.CommandRunner) int {
	fs := flag.NewFlagSet("recipients updatekeys", flag.ContinueOnError)
	fs.SetOutput(stderr)
	bindGlobalFlags(fs, &g)
	var renderSOPS, dryRun bool
	fs.BoolVar(&renderSOPS, "render", true, "Regenerate .sops.yaml from keys/recipients.yaml before running sops updatekeys")
	fs.BoolVar(&dryRun, "dry-run", false, "List SOPS files without executing sops updatekeys")
	if _, err := parseInterspersed(fs, args); err != nil {
		return devinfo.ExitUsage
	}
	repoDir, err := resolveRepoDir(g.repoDir)
	if err != nil {
		return reportError(stderr, g.asJSON, err)
	}
	res, err := devinfo.RecipientsUpdateKeys(ctx, devinfo.UpdateKeysOptions{
		RepoDir:    repoDir,
		RenderSOPS: renderSOPS,
		DryRun:     dryRun,
		Runner:     runner,
	})
	if err != nil {
		return reportError(stderr, g.asJSON, err)
	}
	if g.asJSON {
		return writeJSON(stdout, map[string]any{"ok": true, "result": res})
	}
	if !g.quiet {
		outf(stdout, "Updated SOPS keys for %d file(s)\n", len(res.Files))
	}
	return devinfo.ExitOK
}

func runExpiries(g globalOpts, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("expiries", flag.ContinueOnError)
	fs.SetOutput(stderr)
	bindGlobalFlags(fs, &g)
	var withinStr, failWithinStr, winProvider, nowStr string
	fs.StringVar(&withinStr, "within", "", "Only show items expiring within duration (e.g. 60d)")
	fs.StringVar(&failWithinStr, "fail-within", "", "Exit 10 if any non-informational item expires within duration (e.g. 14d)")
	fs.StringVar(&winProvider, "windows-provider", "", "Windows signing provider (none|self_signed_test|local_pfx|external)")
	fs.StringVar(&nowStr, "now", "", "Override clock (RFC3339 or YYYY-MM-DD)")
	if _, err := parseInterspersed(fs, args); err != nil {
		return devinfo.ExitUsage
	}
	repoDir, err := resolveRepoDir(g.repoDir)
	if err != nil {
		return reportError(stderr, g.asJSON, err)
	}
	now, err := parseNowFlag(nowStr)
	if err != nil {
		return reportError(stderr, g.asJSON, &devinfo.CLIError{Code: devinfo.ExitUsage, Msg: "invalid --now", Err: err})
	}
	var withinDays, failWithinDays int
	if withinStr != "" {
		withinDays, err = devinfo.ParseDaysFlag(withinStr)
		if err != nil {
			return reportError(stderr, g.asJSON, &devinfo.CLIError{Code: devinfo.ExitUsage, Msg: err.Error()})
		}
	}
	if failWithinStr != "" {
		failWithinDays, err = devinfo.ParseDaysFlag(failWithinStr)
		if err != nil {
			return reportError(stderr, g.asJSON, &devinfo.CLIError{Code: devinfo.ExitUsage, Msg: err.Error()})
		}
	}

	report, err := devinfo.Expiries(repoDir, devinfo.ExpiriesOptions{
		Now:             now,
		WithinDays:      withinDays,
		FailWithinDays:  failWithinDays,
		WindowsProvider: winProvider,
	})
	if err != nil {
		var ce *devinfo.CLIError
		if errors.As(err, &ce) && ce.Code == devinfo.ExitExpiringWithin && report != nil {
			// Still print report before returning exit code 10.
			printExpiriesReport(stdout, report, g.asJSON)
			return devinfo.ExitExpiringWithin
		}
		return reportError(stderr, g.asJSON, err)
	}
	printExpiriesReport(stdout, report, g.asJSON)
	return devinfo.ExitOK
}

func printExpiriesReport(w io.Writer, report *devinfo.ExpiriesReport, asJSON bool) {
	if asJSON {
		_ = writeJSON(w, report)
		return
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	outln(tw, "ID\tKIND\tEXPIRES\tDAYS\tSTATUS\tNOTE")
	for _, it := range report.Items {
		daysStr := "-"
		if it.DaysRemaining != nil {
			daysStr = fmt.Sprintf("%d", *it.DaysRemaining)
		}
		outf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", it.ID, it.Kind, it.Expires, daysStr, it.Status, it.Message)
	}
	_ = tw.Flush()
}

func runCodeowners(g globalOpts, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "render" {
		outln(stderr, "devinfo codeowners: expected `codeowners render`")
		return devinfo.ExitUsage
	}
	fs := flag.NewFlagSet("codeowners render", flag.ContinueOnError)
	fs.SetOutput(stderr)
	bindGlobalFlags(fs, &g)
	var org, rmsCSV, ownersCSV string
	var teamMode, checkOnly bool
	fs.StringVar(&org, "org", "", "GitHub org name (with --team-mode)")
	fs.BoolVar(&teamMode, "team-mode", false, "Use @<org>/release-managers and @<org>/owners teams")
	fs.StringVar(&rmsCSV, "release-managers", "", "Comma-separated release manager handles")
	fs.StringVar(&ownersCSV, "owners", "", "Comma-separated owner handles")
	fs.BoolVar(&checkOnly, "check", false, "Check if CODEOWNERS matches rendered output without writing")
	if _, err := parseInterspersed(fs, args[1:]); err != nil {
		return devinfo.ExitUsage
	}
	repoDir, err := resolveRepoDir(g.repoDir)
	if err != nil {
		return reportError(stderr, g.asJSON, err)
	}
	changed, err := devinfo.CodeownersRender(repoDir, devinfo.CodeownersOptions{
		Org:             org,
		TeamMode:        teamMode,
		ReleaseManagers: splitCSV(rmsCSV),
		Owners:          splitCSV(ownersCSV),
		CheckOnly:       checkOnly,
	})
	if err != nil {
		return reportError(stderr, g.asJSON, err)
	}
	if g.asJSON {
		return writeJSON(stdout, map[string]any{"ok": true, "changed": changed})
	}
	if !g.quiet {
		if checkOnly {
			outln(stdout, "CODEOWNERS is up to date")
		} else {
			outln(stdout, "Rendered CODEOWNERS")
		}
	}
	return devinfo.ExitOK
}

func splitCSV(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}
