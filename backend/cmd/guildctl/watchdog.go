package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/hubstatus"
)

func runWatchdog(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("guildctl watchdog", flag.ContinueOnError)
	fs.SetOutput(stderr)

	hubURL := fs.String("hub-url", "", "hub base URL on the tailnet, e.g. https://guildhall.<tailnet>.ts.net (required)")
	hubAlias := fs.String("hub", "", "alias for --hub-url")
	webhookURL := fs.String("webhook-url", "", "Feishu bot webhook URL for offline and recovery alerts (required)")
	webhookAlias := fs.String("webhook", "", "alias for --webhook-url")
	rosterCache := fs.String("roster-cache", defaultWatchdogRosterCachePath(), "path to cached on-duty roster JSON snapshot")
	stateFile := fs.String("state-file", "", "optional path to persist downtime/dedupe state across --once invocations")
	rosterURL := fs.String("roster-url", "", "optional URL to fetch latest on-duty roster while hub is healthy")
	token := fs.String("token", "", "optional watchdog bearer token (scope onduty.read); also read from GUILDHALL_WATCHDOG_TOKEN")
	adminsGroup := fs.String("admins-group-id", "", "optional Feishu admins group ID for alert mentions")
	pollInterval := fs.Duration("poll-interval", hubstatus.DefaultWatchdogPollInterval, "healthz poll interval")
	offlineAfter := fs.Duration("offline-after", hubstatus.DefaultWatchdogOfflineAfter, "continuous unreachable duration before alerting")
	repeatInterval := fs.Duration("repeat-interval", hubstatus.DefaultWatchdogRepeatInterval, "minimum interval between repeated offline alerts while down")
	rosterRefresh := fs.Duration("roster-refresh-interval", hubstatus.DefaultWatchdogRosterRefresh, "how often to refresh the cached on-duty roster while hub is healthy")
	httpTimeout := fs.Duration("http-timeout", hubstatus.DefaultWatchdogHTTPTimeout, "HTTP timeout for healthz and webhook requests")
	once := fs.Bool("once", false, "run a single poll tick and exit (suitable for launchd StartInterval)")
	asJSON := fs.Bool("json", false, "print tick result as JSON (with --once)")

	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	effectiveHub := *hubURL
	if effectiveHub == "" {
		effectiveHub = *hubAlias
	}
	effectiveWebhook := *webhookURL
	if effectiveWebhook == "" {
		effectiveWebhook = *webhookAlias
	}
	if effectiveHub == "" || effectiveWebhook == "" {
		_, _ = fmt.Fprintln(stderr, "guildctl watchdog: --hub-url and --webhook-url are required")
		return exitUsage
	}
	effectiveToken := *token
	if effectiveToken == "" {
		effectiveToken = os.Getenv("GUILDHALL_WATCHDOG_TOKEN")
	}

	logger := slog.New(slog.NewJSONHandler(stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	wd, err := hubstatus.NewWatchdog(hubstatus.WatchdogConfig{
		HubURL:                effectiveHub,
		WebhookURL:            effectiveWebhook,
		RosterURL:             *rosterURL,
		Token:                 effectiveToken,
		RosterCachePath:       *rosterCache,
		StateFilePath:         *stateFile,
		AdminsGroupID:         *adminsGroup,
		PollInterval:          *pollInterval,
		OfflineAfter:          *offlineAfter,
		RepeatInterval:        *repeatInterval,
		RosterRefreshInterval: *rosterRefresh,
		HTTPTimeout:           *httpTimeout,
		Logger:                logger,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "guildctl watchdog: %v\n", err)
		return exitFailure
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if *once {
		res, _ := wd.Tick(ctx)
		if *asJSON {
			enc := json.NewEncoder(stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(res)
		} else if res.Reachable {
			_, _ = fmt.Fprintf(stdout, "watchdog: hub reachable (recovery_alert=%v battery_alert=%v roster_refreshed=%v)\n",
				res.RecoveryAlerted, res.BatteryAlerted, res.RosterRefreshed)
		} else {
			_, _ = fmt.Fprintf(stdout, "watchdog: hub unreachable for %s (offline_alert=%v err=%s)\n",
				res.DownDuration.Round(time.Second), res.OfflineAlerted, res.ProbeError)
		}
		return exitOK
	}

	_, _ = fmt.Fprintf(stdout, "watchdog: monitoring %s every %s (offline_after=%s)\n",
		effectiveHub, *pollInterval, *offlineAfter)
	if err := wd.Run(ctx); err != nil && ctx.Err() == nil {
		_, _ = fmt.Fprintf(stderr, "guildctl watchdog: %v\n", err)
		return exitFailure
	}
	return exitOK
}

func defaultWatchdogRosterCachePath() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "watchdog-roster.json"
	}
	return filepath.Join(home, ".guildhall", "watchdog-roster.json")
}
