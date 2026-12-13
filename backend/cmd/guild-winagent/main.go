// Command guild-winagent is the Guild Hall Windows VM build agent (Dev Plan §4.6, WP-117).
//
// It runs inside the hub's Windows 11 VM as a Windows service (`GuildHallWinAgent`) or foreground
// process, exposing an HTTP/TLS API (`GET /healthz`, `POST /jobs`, `GET /jobs/{id}/logs`,
// `GET /jobs/{id}/artifacts/{name}`, `DELETE /jobs/{id}`) backed by the shared `internal/winbuild`
// job runner.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/winbuild"
)

const winagentVersion = "0.4.0-wp117"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("guild-winagent", flag.ContinueOnError)
	fs.SetOutput(stderr)

	listenAddr := fs.String("listen", envOr("GUILDHALL_WINAGENT_LISTEN", winbuild.DefaultAgentListenAddr), "HTTP/TLS listen address (host-only VM interface or loopback)")
	workDir := fs.String("work-dir", envOr("GUILDHALL_WINAGENT_WORK", defaultWorkDir()), "ephemeral job workspace root")
	cacheDir := fs.String("cache-dir", envOr("GUILDHALL_WINAGENT_CACHE", ""), "optional NuGet/build cache directory")
	artifactsDir := fs.String("artifacts-dir", envOr("GUILDHALL_WINAGENT_ARTIFACTS", ""), "optional retained artifacts directory")
	authToken := fs.String("token", os.Getenv("GUILDHALL_WINAGENT_TOKEN"), "optional shared token required in X-Guild-Agent-Token")
	tlsCert := fs.String("tls-cert", os.Getenv("GUILDHALL_WINAGENT_TLS_CERT"), "optional TLS certificate PEM path")
	tlsKey := fs.String("tls-key", os.Getenv("GUILDHALL_WINAGENT_TLS_KEY"), "optional TLS private key PEM path")
	trustedSigning := fs.Bool("trusted-signing", false, "allow ephemeral PFX signing payloads over the private job channel")
	serviceName := fs.String("service-name", defaultServiceName, "Windows service name")
	installSvc := fs.Bool("install-service", false, "register Windows service and exit")
	uninstallSvc := fs.Bool("uninstall-service", false, "unregister Windows service and exit")
	logLevel := fs.String("log-level", "info", "log level: debug|info|warn|error")
	showVersion := fs.Bool("version", false, "print version and exit")

	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *showVersion {
		_, _ = fmt.Fprintf(stdout, "guild-winagent %s\n", winagentVersion)
		return 0
	}

	if *installSvc {
		exe, err := os.Executable()
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "guild-winagent: resolve executable: %v\n", err)
			return 1
		}
		svcArgs := []string{"--listen", *listenAddr, "--work-dir", *workDir}
		if *cacheDir != "" {
			svcArgs = append(svcArgs, "--cache-dir", *cacheDir)
		}
		if *trustedSigning {
			svcArgs = append(svcArgs, "--trusted-signing")
		}
		if err := installWindowsService(*serviceName, exe, svcArgs); err != nil {
			_, _ = fmt.Fprintf(stderr, "guild-winagent: install service %q: %v\n", *serviceName, err)
			return 1
		}
		_, _ = fmt.Fprintf(stdout, "Installed Windows service %s\n", *serviceName)
		return 0
	}
	if *uninstallSvc {
		if err := uninstallWindowsService(*serviceName); err != nil {
			_, _ = fmt.Fprintf(stderr, "guild-winagent: uninstall service %q: %v\n", *serviceName, err)
			return 1
		}
		_, _ = fmt.Fprintf(stdout, "Uninstalled Windows service %s\n", *serviceName)
		return 0
	}

	logger := slog.New(slog.NewJSONHandler(stderr, &slog.HandlerOptions{
		Level: parseSlogLevel(*logLevel),
	})).With("mod", "guild-winagent")

	serveFn := func(runCtx context.Context) error {
		return serveAgent(runCtx, serveConfig{
			listenAddr:     *listenAddr,
			workDir:        *workDir,
			cacheDir:       *cacheDir,
			artifactsDir:   *artifactsDir,
			authToken:      *authToken,
			tlsCert:        *tlsCert,
			tlsKey:         *tlsKey,
			trustedSigning: *trustedSigning,
			logger:         logger,
		}, nil)
	}

	if isWindowsService() {
		if err := runWindowsService(*serviceName, serveFn); err != nil {
			logger.Error("windows service failed", "service", *serviceName, "err", err)
			return 1
		}
		return 0
	}

	if err := serveFn(ctx); err != nil {
		logger.Error("guild-winagent exited with error", "err", err)
		return 1
	}
	return 0
}

type serveConfig struct {
	listenAddr     string
	workDir        string
	cacheDir       string
	artifactsDir   string
	authToken      string
	tlsCert        string
	tlsKey         string
	trustedSigning bool
	logger         *slog.Logger
}

func serveAgent(ctx context.Context, cfg serveConfig, onBound func(addr string)) error {
	runner, err := winbuild.NewRunner(winbuild.RunnerConfig{
		WorkDir:        cfg.workDir,
		CacheDir:       cfg.cacheDir,
		TrustedSigning: cfg.trustedSigning,
		Logger:         cfg.logger,
	})
	if err != nil {
		return fmt.Errorf("init winbuild runner: %w", err)
	}

	handler, err := winbuild.NewAgentServer(winbuild.AgentServerConfig{
		Version:      winagentVersion,
		Runner:       runner,
		Prober:       &winbuild.WindowsProber{},
		ArtifactsDir: cfg.artifactsDir,
		AuthToken:    cfg.authToken,
		Logger:       cfg.logger,
	})
	if err != nil {
		return fmt.Errorf("init agent server: %w", err)
	}

	ln, err := net.Listen("tcp", cfg.listenAddr)
	if err != nil {
		return fmt.Errorf("listen %q: %w", cfg.listenAddr, err)
	}
	defer func() { _ = ln.Close() }()

	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 30 * time.Second,
	}
	if cfg.tlsCert != "" && cfg.tlsKey != "" {
		srv.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS13}
	}

	if onBound != nil {
		onBound(ln.Addr().String())
	}
	cfg.logger.Info("guild-winagent listening",
		"addr", ln.Addr().String(),
		"work_dir", runner.WorkRoot(),
		"tls", cfg.tlsCert != "" && cfg.tlsKey != "",
		"trusted_signing", cfg.trustedSigning,
	)

	errCh := make(chan error, 1)
	go func() {
		if cfg.tlsCert != "" && cfg.tlsKey != "" {
			errCh <- srv.ServeTLS(ln, cfg.tlsCert, cfg.tlsKey)
		} else {
			errCh <- srv.Serve(ln)
		}
	}()

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		return nil
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

func defaultWorkDir() string {
	return filepath.Join(os.TempDir(), "guildhall-winagent")
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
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
