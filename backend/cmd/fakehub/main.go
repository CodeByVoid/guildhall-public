// Command fakehub runs a self-contained Guild Hall hub backed by internal/testkit fakes and
// scripted v5/v6 scenarios so native clients, H5, TV walls, and load tests can develop and test
// on any developer Mac or Linux box without a real hub (Dev Plan §18.2, WP-024).
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	os.Exit(runCLI(os.Args[1:]))
}

func runCLI(args []string) int {
	fs := flag.NewFlagSet("fakehub", flag.ContinueOnError)
	scenario := fs.String("scenario", "busy-thread", "scenario name to load (see --list-scenarios)")
	listScenarios := fs.Bool("list-scenarios", false, "list all available scenarios and exit")
	prof := fs.String("profile", "lean", "hub profile to simulate: lean|standard|plus (default lean = 8 GB baseline)")
	diskClass := fs.String("disk-class", "normal", "hub disk class to simulate: normal|small")
	addr := fs.String("addr", "127.0.0.1:8480", "loopback TCP listen address")
	rpcDelay := fs.Duration("rpc-delay", 0, "optional artificial delay added to every /rpc/ call (slow scenario defaults to 3s)")
	stateDir := fs.String("state-dir", "", "optional directory for SQLite/audit/blobs (ephemeral temp dir if empty)")
	devTokenFile := fs.String("dev-token-file", "", "optional file path to write JSON dev tokens & endpoints")
	quiet := fs.Bool("quiet", false, "suppress startup banner")

	if err := fs.Parse(args); err != nil {
		return 2
	}

	if *listScenarios {
		for _, s := range AllScenarios() {
			fmt.Printf("%-22s [%s] %s\n", s.Name, s.Group, s.Description)
		}
		return 0
	}

	logLevel := slog.LevelInfo
	if *quiet {
		logLevel = slog.LevelError
	}
	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: logLevel}))

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	hub, err := Start(ctx, Config{
		Scenario:  *scenario,
		Profile:   *prof,
		DiskClass: *diskClass,
		Addr:      *addr,
		RPCDelay:  *rpcDelay,
		StateDir:  *stateDir,
		Logger:    logger,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "fakehub: %v\n", err)
		return 1
	}

	info := hub.DevInfo()
	if *devTokenFile != "" {
		raw, merr := json.MarshalIndent(info, "", "  ")
		if merr != nil {
			fmt.Fprintf(os.Stderr, "fakehub: marshal dev token file: %v\n", merr)
			_ = hub.Close(context.Background())
			return 1
		}
		if werr := os.WriteFile(*devTokenFile, raw, 0o600); werr != nil {
			fmt.Fprintf(os.Stderr, "fakehub: write %s: %v\n", *devTokenFile, werr)
			_ = hub.Close(context.Background())
			return 1
		}
	}

	if !*quiet {
		fmt.Printf("Guild Hall fakehub ready\n")
		fmt.Printf("  Scenario:    %s\n", info.Scenario)
		fmt.Printf("  Profile:     %s (%s / %s)\n", info.Profile, info.ProfileDisplayName, info.ProfileDisplayKey)
		fmt.Printf("  HTTP:        %s\n", info.HTTPURL)
		fmt.Printf("  Stream WS:   %s (subprotocol guildhall.v1)\n", info.StreamURL)
		fmt.Printf("  Dev info:    %s/dev/info\n", info.HTTPURL)
		fmt.Printf("  Project:     %s\n", info.ProjectID)
		fmt.Printf("  Thread:      %s\n", info.ThreadID)
		fmt.Printf("  Owner token: %s\n", info.Tokens["owner"])
		fmt.Printf("  Dev token:   %s\n", info.Tokens["dev"])
		fmt.Printf("  Wall (full): %s\n", info.WallTokens["full"])
	}

	<-ctx.Done()
	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := hub.Close(shutCtx); err != nil {
		fmt.Fprintf(os.Stderr, "fakehub shutdown error: %v\n", err)
		return 1
	}
	return 0
}
