package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/config"
)

type rollbackOptions struct {
	HubRoot       string
	ConfigPath    string
	HubURL        string
	Restart       bool
	VerifyTimeout time.Duration
	Service       serviceController
	HTTPClient    *http.Client
}

type rollbackReport struct {
	FromVersion    string   `json:"from_version"`
	ToVersion      string   `json:"to_version"`
	Binaries       []string `json:"binaries"`
	Audited        bool     `json:"audited"`
	HealthVerified bool     `json:"health_verified"`
}

func runRollback(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("guildctl rollback", flag.ContinueOnError)
	fs.SetOutput(stderr)
	rootDir := fs.String("root", "", "hub root directory ($GH; default from --config or "+config.DefaultRoot+")")
	cfgPath := fs.String("config", "", "optional guildd.yaml path to infer hub.root")
	hubURL := fs.String("hub-url", "", "loopback URL of guildd to verify after --restart")
	restart := fs.Bool("restart", false, "stop guildd before swapping bin.prev, start it after, and verify /healthz")
	verifyTimeout := fs.Duration("verify-timeout", defaultUpgradeVerifyTimeout, "maximum time to wait for restarted guildd /healthz 200")
	asJSON := fs.Bool("json", false, "output rollback report as JSON")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}

	hubRoot, resolvedCfgPath, err := resolveRootAndConfig(*rootDir, *cfgPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "guildctl rollback: %v\n", err)
		return exitFailure
	}

	rep, err := executeRollback(context.Background(), rollbackOptions{
		HubRoot:       hubRoot,
		ConfigPath:    resolvedCfgPath,
		HubURL:        *hubURL,
		Restart:       *restart,
		VerifyTimeout: *verifyTimeout,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "guildctl rollback: %v\n", err)
		return exitFailure
	}

	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)
		return exitOK
	}

	binDir := filepath.Join(hubRoot, "bin")
	if rep.ToVersion != "" && rep.ToVersion != "unknown" {
		_, _ = fmt.Fprintf(stdout, "rolled back %s to version %s (%d binaries)\n", binDir, rep.ToVersion, len(rep.Binaries))
	} else {
		_, _ = fmt.Fprintf(stdout, "rolled back %s (%d binaries)\n", binDir, len(rep.Binaries))
	}
	for _, name := range rep.Binaries {
		_, _ = fmt.Fprintf(stdout, "  %s\n", name)
	}
	return exitOK
}

func executeRollback(ctx context.Context, opts rollbackOptions) (rollbackReport, error) {
	if opts.VerifyTimeout <= 0 {
		opts.VerifyTimeout = defaultUpgradeVerifyTimeout
	}
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}

	cfg, _ := loadOptionalConfig(opts.ConfigPath, opts.HubRoot)
	hubURL := strings.TrimRight(opts.HubURL, "/")
	if hubURL == "" && cfg.HTTP.Addr != "" {
		hubURL = "http://" + cfg.HTTP.Addr
	}

	svc := opts.Service
	if svc == nil && opts.Restart {
		home, _ := os.UserHomeDir()
		plist := ""
		if home != "" {
			plist = filepath.Join(home, "Library", "LaunchAgents", "com.guildhall.guildd.plist")
		}
		svc = launchdServiceController{label: "com.guildhall.guildd", plistPath: plist}
	}

	fromVersion := "unknown"
	if m, ok := readManifest(filepath.Join(opts.HubRoot, "bin")); ok && m.Version != "" {
		fromVersion = m.Version
	}

	if svc != nil {
		if err := svc.Stop(ctx); err != nil {
			return rollbackReport{}, fmt.Errorf("stop guildd before rollback: %w", err)
		}
	}

	restored, err := rollbackBinaries(opts.HubRoot)
	if err != nil {
		return rollbackReport{}, err
	}

	toVersion := "unknown"
	if m, ok := readManifest(filepath.Join(opts.HubRoot, "bin")); ok && m.Version != "" {
		toVersion = m.Version
	}

	rep := rollbackReport{
		FromVersion: fromVersion,
		ToVersion:   toVersion,
		Binaries:    restored,
	}

	if fileExists(cfg.Store.Path) {
		if err := migrateAndAuditOp(ctx, cfg.Store.Path, cfg.Audit.Dir, cfg.Store.BackupDir, cfg.Hub.Profile, "hub.rolled_back", toVersion, map[string]any{
			"from_version": fromVersion,
			"to_version":   toVersion,
			"binaries":     restored,
		}); err != nil {
			return rep, fmt.Errorf("audit hub.rolled_back: %w", err)
		}
		rep.Audited = true
	}

	if svc != nil {
		if err := svc.Start(ctx); err != nil {
			return rep, fmt.Errorf("start guildd after rollback: %w", err)
		}
		if hubURL != "" {
			if err := waitForHubHealthz(ctx, client, hubURL, opts.VerifyTimeout); err != nil {
				return rep, fmt.Errorf("verify guildd healthz after rollback: %w", err)
			}
			rep.HealthVerified = true
		}
	}

	return rep, nil
}

func rollbackBinaries(hubRoot string) ([]string, error) {
	binDir := filepath.Join(hubRoot, "bin")
	prevDir := filepath.Join(hubRoot, "bin.prev")

	entries, err := os.ReadDir(prevDir)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w (no previous install to roll back to)", prevDir, err)
	}
	var names []string
	for _, e := range entries {
		if e.Name() == manifestFileName || e.IsDir() {
			continue
		}
		names = append(names, e.Name())
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("%s contains no binaries", prevDir)
	}

	hadBin := false
	swapDir := filepath.Join(hubRoot, "bin.swap."+ulid.Make().String())
	if _, err := os.Stat(binDir); err == nil {
		hadBin = true
		if err := os.Rename(binDir, swapDir); err != nil {
			return nil, fmt.Errorf("move current bin aside: %w", err)
		}
	}

	if err := os.Rename(prevDir, binDir); err != nil {
		if hadBin {
			_ = os.Rename(swapDir, binDir)
		}
		return nil, fmt.Errorf("restore bin.prev to bin: %w", err)
	}

	if hadBin {
		// Keep the rolled-back build in bin.prev so rollback itself can be reversed cleanly.
		if err := os.Rename(swapDir, prevDir); err != nil {
			return nil, fmt.Errorf("save replaced bin to bin.prev: %w", err)
		}
	}
	return names, nil
}
