package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/signer"
)

// Exit codes for guild-signer CLI.
const (
	ExitOK     = 0
	ExitError  = 1
	ExitUsage  = 2
	ExitPolicy = 7
)

// Runtime carries injectable I/O and engine hooks so guild-signer CLI commands are
// hermetically testable without root/sudo or real macOS hdiutil attachments.
type Runtime struct {
	Stdout         io.Writer
	Stderr         io.Writer
	EngineOverride *signer.Engine // optional: bypasses flag-based Engine construction in tests
	Logger         *slog.Logger
}

// DefaultRuntime constructs the standard production Runtime.
func DefaultRuntime() Runtime {
	return Runtime{
		Stdout: os.Stdout,
		Stderr: os.Stderr,
		Logger: slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})),
	}
}

type commonFlags struct {
	guilddURL      string
	tokenFile      string
	signerdSocket  string
	devinfoURL     string
	devinfoMirror  string
	devinfoDir     string
	identityFile   string
	stateDir       string
	ramdiskRoot    string
	ramdiskSectors int64
	requireTicket  bool
	jsonOutput     bool
}

func (c *commonFlags) bind(fs *flag.FlagSet) {
	fs.StringVar(&c.guilddURL, "guildd-url", "http://127.0.0.1:8480", "guildd internal HTTP base URL")
	fs.StringVar(&c.tokenFile, "token-file", "", "path to mode-0600 guildsign bearer token file")
	fs.StringVar(&c.signerdSocket, "signerd-socket", "", "delegate prepare/cleanup/recover to running signerd Unix socket")
	fs.StringVar(&c.devinfoURL, "devinfo-url", "", "devinfo git remote URL")
	fs.StringVar(&c.devinfoMirror, "devinfo-mirror", "", "bare git mirror path for devinfo fetches")
	fs.StringVar(&c.devinfoDir, "devinfo-dir", "", "local devinfo directory fixture (for offline/test runs)")
	fs.StringVar(&c.identityFile, "identity-file", "", "mode-0600 age identity file (defaults to macOS login keychain)")
	fs.StringVar(&c.stateDir, "state-dir", "", "directory for non-secret session recovery files")
	fs.StringVar(&c.ramdiskRoot, "ramdisk-root", "", "ephemeral ramdisk directory root (overrides hdiutil for non-Darwin/test)")
	fs.Int64Var(&c.ramdiskSectors, "ramdisk-sectors", signer.DefaultRAMDiskSectors, "RAM disk size in 512-byte sectors (131072 = 64 MiB)")
	fs.BoolVar(&c.requireTicket, "require-ticket", false, "require a single-use Ed25519 signing ticket")
	fs.BoolVar(&c.jsonOutput, "json", true, "emit structured JSON output")
}

// Run executes one guild-signer CLI invocation and returns the process exit code.
func Run(ctx context.Context, args []string, rt Runtime) int {
	if rt.Stdout == nil {
		rt.Stdout = os.Stdout
	}
	if rt.Stderr == nil {
		rt.Stderr = os.Stderr
	}
	if rt.Logger == nil {
		rt.Logger = slog.New(slog.DiscardHandler)
	}

	// Policy guard: refuse raw age private keys or PEM private keys passed via argv (R21.5).
	for _, arg := range args {
		upper := strings.ToUpper(arg)
		if strings.Contains(upper, "AGE-SECRET-KEY-1") || strings.Contains(upper, "BEGIN PRIVATE KEY") || strings.Contains(upper, "BEGIN RSA PRIVATE KEY") {
			_, _ = fmt.Fprintln(rt.Stderr, "guild-signer: refusing secret material in command-line arguments")
			return ExitPolicy
		}
	}

	if len(args) == 0 {
		printUsage(rt.Stderr)
		return ExitUsage
	}

	sub := args[0]
	subArgs := args[1:]

	switch sub {
	case "prepare":
		return runPrepare(ctx, subArgs, rt)
	case "cleanup":
		return runCleanup(ctx, subArgs, rt)
	case "recover":
		return runRecover(ctx, subArgs, rt)
	case "serve":
		return runServe(ctx, subArgs, rt)
	case "-h", "--help", "help":
		printUsage(rt.Stdout)
		return ExitOK
	default:
		_, _ = fmt.Fprintf(rt.Stderr, "guild-signer: unknown subcommand %q\n", sub)
		printUsage(rt.Stderr)
		return ExitUsage
	}
}

func printUsage(w io.Writer) {
	_, _ = fmt.Fprintln(w, "usage: guild-signer <prepare|cleanup|recover|serve> [flags]")
	_, _ = fmt.Fprintln(w, "  prepare --job <id> --app <key> --kind <kind> [--platform <p>] [--redactor-socket <path>]")
	_, _ = fmt.Fprintln(w, "  cleanup --job <id> | --all-interrupted")
	_, _ = fmt.Fprintln(w, "  recover")
	_, _ = fmt.Fprintln(w, "  serve --socket <path>")
}

type stringListFlag []string

func (s *stringListFlag) String() string { return strings.Join(*s, ",") }
func (s *stringListFlag) Set(v string) error {
	v = strings.TrimSpace(v)
	if v != "" {
		*s = append(*s, v)
	}
	return nil
}

func runPrepare(ctx context.Context, args []string, rt Runtime) int {
	fs := flag.NewFlagSet("prepare", flag.ContinueOnError)
	fs.SetOutput(rt.Stderr)

	var cf commonFlags
	cf.bind(fs)

	var (
		jobID          string
		appKey         string
		kind           string
		platform       string
		exportMethod   string
		ticket         string
		ticketFile     string
		redactorSocket string
		requestedFiles stringListFlag
	)
	fs.StringVar(&jobID, "job", "", "signing job ID (required)")
	fs.StringVar(&appKey, "app", "", "devinfo app key (required)")
	fs.StringVar(&kind, "kind", "", "signing job kind: package|release|upload|signing_maintenance (required)")
	fs.StringVar(&platform, "platform", "", "target platform: apple|android|windows (optional)")
	fs.StringVar(&exportMethod, "export-method", "", "optional Apple export method")
	fs.StringVar(&ticket, "ticket", "", "single-use Ed25519 signing ticket")
	fs.StringVar(&ticketFile, "ticket-file", "", "path to file containing single-use signing ticket")
	fs.StringVar(&redactorSocket, "redactor-socket", "", "private mode-0600 Unix domain socket of the build log redactor")
	fs.Var(&requestedFiles, "file", "explicit allowlisted file path to decrypt (repeatable)")

	if err := fs.Parse(args); err != nil {
		return ExitUsage
	}
	if strings.TrimSpace(jobID) == "" || strings.TrimSpace(appKey) == "" || strings.TrimSpace(kind) == "" {
		_, _ = fmt.Fprintln(rt.Stderr, "guild-signer prepare: --job, --app, and --kind are required")
		return ExitUsage
	}

	if ticket == "" && strings.TrimSpace(ticketFile) != "" {
		raw, err := os.ReadFile(filepath.Clean(ticketFile))
		if err != nil {
			_, _ = fmt.Fprintf(rt.Stderr, "guild-signer prepare: read ticket file: %v\n", err)
			return ExitError
		}
		ticket = strings.TrimSpace(string(raw))
	}

	req := signer.PrepareRequest{
		JobID:              jobID,
		AppKey:             appKey,
		Kind:               kind,
		Platform:           platform,
		ExportMethod:       exportMethod,
		Ticket:             ticket,
		RedactorSocketPath: redactorSocket,
		RequestedFiles:     requestedFiles,
		RAMDiskSectors:     cf.ramdiskSectors,
	}

	var (
		res *signer.PrepareResult
		err error
	)
	if strings.TrimSpace(cf.signerdSocket) != "" {
		client := signer.NewSignerdClient(cf.signerdSocket)
		res, err = client.Prepare(ctx, req)
	} else {
		eng, cleanup, bErr := buildEngine(cf, rt)
		if bErr != nil {
			_, _ = fmt.Fprintf(rt.Stderr, "guild-signer prepare: %v\n", bErr)
			return ExitError
		}
		defer cleanup()
		res, err = eng.Prepare(ctx, req)
	}
	if err != nil {
		_, _ = fmt.Fprintf(rt.Stderr, "guild-signer prepare: %v\n", err)
		return ExitError
	}

	if err := writeJSONOutput(rt.Stdout, res); err != nil {
		_, _ = fmt.Fprintf(rt.Stderr, "guild-signer prepare: encode output: %v\n", err)
		return ExitError
	}
	return ExitOK
}

func runCleanup(ctx context.Context, args []string, rt Runtime) int {
	fs := flag.NewFlagSet("cleanup", flag.ContinueOnError)
	fs.SetOutput(rt.Stderr)

	var cf commonFlags
	cf.bind(fs)

	var (
		jobID          string
		allInterrupted bool
		redactorSocket string
	)
	fs.StringVar(&jobID, "job", "", "signing job ID to clean up")
	fs.BoolVar(&allInterrupted, "all-interrupted", false, "clean up all interrupted signing sessions and orphaned RAM disks")
	fs.StringVar(&redactorSocket, "redactor-socket", "", "optional redactor socket to clear fingerprints")

	if err := fs.Parse(args); err != nil {
		return ExitUsage
	}
	if !allInterrupted && strings.TrimSpace(jobID) == "" {
		_, _ = fmt.Fprintln(rt.Stderr, "guild-signer cleanup: specify either --job <id> or --all-interrupted")
		return ExitUsage
	}
	if allInterrupted && strings.TrimSpace(jobID) != "" {
		_, _ = fmt.Fprintln(rt.Stderr, "guild-signer cleanup: --job and --all-interrupted are mutually exclusive")
		return ExitUsage
	}

	if allInterrupted {
		return executeRecover(ctx, cf, rt)
	}

	req := signer.CleanupRequest{
		JobID:              jobID,
		RedactorSocketPath: redactorSocket,
	}

	var (
		res *signer.CleanupResult
		err error
	)
	if strings.TrimSpace(cf.signerdSocket) != "" {
		client := signer.NewSignerdClient(cf.signerdSocket)
		res, err = client.Cleanup(ctx, req)
	} else {
		eng, cleanup, bErr := buildEngine(cf, rt)
		if bErr != nil {
			_, _ = fmt.Fprintf(rt.Stderr, "guild-signer cleanup: %v\n", bErr)
			return ExitError
		}
		defer cleanup()
		res, err = eng.Cleanup(ctx, req)
	}
	if res != nil {
		_ = writeJSONOutput(rt.Stdout, res)
	}
	if err != nil {
		_, _ = fmt.Fprintf(rt.Stderr, "guild-signer cleanup: %v\n", err)
		return ExitError
	}
	return ExitOK
}

func runRecover(ctx context.Context, args []string, rt Runtime) int {
	fs := flag.NewFlagSet("recover", flag.ContinueOnError)
	fs.SetOutput(rt.Stderr)

	var cf commonFlags
	cf.bind(fs)

	if err := fs.Parse(args); err != nil {
		return ExitUsage
	}
	return executeRecover(ctx, cf, rt)
}

func executeRecover(ctx context.Context, cf commonFlags, rt Runtime) int {
	var (
		res *signer.RecoveryResult
		err error
	)
	if strings.TrimSpace(cf.signerdSocket) != "" {
		client := signer.NewSignerdClient(cf.signerdSocket)
		res, err = client.Recover(ctx)
	} else {
		eng, cleanup, bErr := buildEngine(cf, rt)
		if bErr != nil {
			_, _ = fmt.Fprintf(rt.Stderr, "guild-signer recover: %v\n", bErr)
			return ExitError
		}
		defer cleanup()
		res, err = eng.CleanupAllInterrupted(ctx)
	}
	if res != nil {
		_ = writeJSONOutput(rt.Stdout, res)
	}
	if err != nil {
		_, _ = fmt.Fprintf(rt.Stderr, "guild-signer recover: %v\n", err)
		return ExitError
	}
	return ExitOK
}

func runServe(ctx context.Context, args []string, rt Runtime) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(rt.Stderr)

	var cf commonFlags
	cf.bind(fs)

	var (
		socketPath         string
		socketMode         uint
		allowPeerUID       int
		skipStartupRecover bool
	)
	fs.StringVar(&socketPath, "socket", signer.DefaultSignerdSocketPath, "Unix domain socket path for signerd")
	fs.UintVar(&socketMode, "socket-mode", 0o600, "Unix domain socket permissions (octal, e.g. 0600 or 0660)")
	fs.IntVar(&allowPeerUID, "allow-peer-uid", -1, "restrict Unix socket connections to this peer UID (-1 disables check)")
	fs.BoolVar(&skipStartupRecover, "skip-startup-recover", false, "skip automatic interrupted-session cleanup on startup")

	if err := fs.Parse(args); err != nil {
		return ExitUsage
	}

	eng, cleanup, err := buildEngine(cf, rt)
	if err != nil {
		_, _ = fmt.Fprintf(rt.Stderr, "guild-signer serve: %v\n", err)
		return ExitError
	}
	defer cleanup()

	var peerUIDPtr *uint32
	if allowPeerUID >= 0 {
		u := uint32(allowPeerUID)
		peerUIDPtr = &u
	}

	srv, err := signer.StartSignerd(ctx, signer.SignerdOptions{
		SocketPath:         socketPath,
		SocketMode:         os.FileMode(socketMode),
		AllowedPeerUID:     peerUIDPtr,
		Engine:             eng,
		SkipStartupRecover: skipStartupRecover,
		Logger:             rt.Logger,
	})
	if err != nil {
		_, _ = fmt.Fprintf(rt.Stderr, "guild-signer serve: %v\n", err)
		return ExitError
	}

	rt.Logger.Info("guild-signerd listening", "socket", srv.Path())
	<-ctx.Done()

	if err := srv.Close(context.Background()); err != nil {
		_, _ = fmt.Fprintf(rt.Stderr, "guild-signer serve shutdown: %v\n", err)
		return ExitError
	}
	return ExitOK
}

func buildEngine(cf commonFlags, rt Runtime) (*signer.Engine, func(), error) {
	if rt.EngineOverride != nil {
		return rt.EngineOverride, func() {}, nil
	}

	var bearerTok secrets.Secret
	if strings.TrimSpace(cf.tokenFile) != "" {
		raw, err := readModeRestrictedFile(cf.tokenFile)
		if err != nil {
			return nil, nil, fmt.Errorf("read token file: %w", err)
		}
		trimmed := bytes.TrimSpace(raw)
		bearerTok = secrets.NewSecretBytes(trimmed)
		secrets.ZeroBytes(raw)
	}

	var hubClient *signer.HubHTTPClient
	if strings.TrimSpace(cf.guilddURL) != "" {
		hubClient = signer.NewHubHTTPClient(cf.guilddURL, bearerTok, nil)
	}
	bearerTok.Zero()

	var fetcher signer.RepoFetcher
	switch {
	case strings.TrimSpace(cf.devinfoDir) != "":
		fetcher = &signer.DirRepoFetcher{Dir: cf.devinfoDir}
	case strings.TrimSpace(cf.devinfoMirror) != "":
		fetcher = &signer.GitRepoFetcher{
			RemoteURL: cf.devinfoURL,
			MirrorDir: cf.devinfoMirror,
		}
	}

	var idProv signer.IdentityProvider
	if strings.TrimSpace(cf.identityFile) != "" {
		idProv = signer.FileAgeIdentityProvider{Path: cf.identityFile}
	} else {
		idProv = signer.NewMacOSAgeIdentityProvider()
	}

	var ramDisk signer.RAMDiskManager
	if strings.TrimSpace(cf.ramdiskRoot) != "" {
		ephem, err := signer.NewEphemeralRAMDiskManager(cf.ramdiskRoot)
		if err != nil {
			if hubClient != nil {
				hubClient.Zero()
			}
			return nil, nil, err
		}
		ramDisk = ephem
	} else {
		ramDisk = signer.NewDarwinRAMDiskManager()
	}

	var sessStore *signer.LocalSessionStore
	if strings.TrimSpace(cf.stateDir) != "" {
		st, err := signer.NewLocalSessionStore(cf.stateDir)
		if err != nil {
			if hubClient != nil {
				hubClient.Zero()
			}
			return nil, nil, err
		}
		sessStore = st
	}

	eng, err := signer.NewEngine(signer.EngineDeps{
		Hub:           hubClient,
		Fetcher:       fetcher,
		Identity:      idProv,
		Decryptor:     signer.NewSOPSAGECodec(),
		RAMDisk:       ramDisk,
		Keychain:      signer.NewMacOSKeychainCleaner(""),
		Sessions:      sessStore,
		RequireTicket: cf.requireTicket,
		Logger:        rt.Logger,
	})
	if err != nil {
		if hubClient != nil {
			hubClient.Zero()
		}
		return nil, nil, err
	}

	cleanup := func() {
		if hubClient != nil {
			hubClient.Zero()
		}
	}
	return eng, cleanup, nil
}

func readModeRestrictedFile(path string) ([]byte, error) {
	clean := filepath.Clean(strings.TrimSpace(path))
	info, err := os.Stat(clean)
	if err != nil {
		return nil, err
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("file permissions are too broad (must be mode 0600)")
	}
	return os.ReadFile(clean)
}

func writeJSONOutput(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
