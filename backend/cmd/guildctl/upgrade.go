package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	_ "github.com/mattn/go-sqlite3"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/config"
	"github.com/CodeByVoid/guildhall/backend/internal/hubstatus"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

const (
	defaultUpgradeDrainTimeout  = 10 * time.Minute
	defaultUpgradePollInterval  = 1 * time.Second
	defaultUpgradeVerifyTimeout = 30 * time.Second
)

// serviceController abstracts stopping and starting the hub guildd service (launchd in production,
// injectable subprocess controller in tests).
type serviceController interface {
	Stop(ctx context.Context) error
	Start(ctx context.Context) error
}

// launchdServiceController controls com.guildhall.guildd via macOS launchctl.
type launchdServiceController struct {
	label     string
	plistPath string
}

func (c launchdServiceController) Stop(ctx context.Context) error {
	if runtime.GOOS != "darwin" {
		return nil
	}
	uid := os.Getuid()
	domain := fmt.Sprintf("gui/%d/%s", uid, c.label)
	cmd := exec.CommandContext(ctx, "launchctl", "bootout", domain)
	out, err := cmd.CombinedOutput()
	if err != nil {
		// bootout returns non-zero if the service was not loaded; tolerate "Could not find service".
		msg := strings.ToLower(string(out))
		if strings.Contains(msg, "could not find service") || strings.Contains(msg, "no such process") {
			return nil
		}
		return fmt.Errorf("launchctl bootout %s: %w (%s)", domain, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (c launchdServiceController) Start(ctx context.Context) error {
	if runtime.GOOS != "darwin" {
		return nil
	}
	uid := os.Getuid()
	domain := fmt.Sprintf("gui/%d", uid)
	if c.plistPath != "" {
		if _, err := os.Stat(c.plistPath); err == nil {
			cmd := exec.CommandContext(ctx, "launchctl", "bootstrap", domain, c.plistPath)
			out, err := cmd.CombinedOutput()
			if err != nil && !strings.Contains(strings.ToLower(string(out)), "service already loaded") {
				return fmt.Errorf("launchctl bootstrap %s: %w (%s)", c.plistPath, err, strings.TrimSpace(string(out)))
			}
		}
	}
	target := fmt.Sprintf("gui/%d/%s", uid, c.label)
	cmd := exec.CommandContext(ctx, "launchctl", "kickstart", "-k", target)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("launchctl kickstart %s: %w (%s)", target, err, strings.TrimSpace(string(out)))
	}
	return nil
}

type noopServiceController struct{}

func (noopServiceController) Stop(context.Context) error  { return nil }
func (noopServiceController) Start(context.Context) error { return nil }

type upgradeOptions struct {
	FromDir       string
	HubRoot       string
	ConfigPath    string
	BinariesFlag  string
	TargetVersion string
	HubURL        string
	BackupDir     string
	DrainTimeout  time.Duration
	PollInterval  time.Duration
	VerifyTimeout time.Duration
	SkipService   bool
	Service       serviceController
	HTTPClient    *http.Client
	Now           func() time.Time
	Stdout        io.Writer
}

type upgradeReport struct {
	FromVersion      string   `json:"from_version"`
	ToVersion        string   `json:"to_version"`
	BackupPath       string   `json:"backup_path"`
	InterruptedTurns []string `json:"interrupted_turns"`
	Binaries         []string `json:"binaries"`
	HealthVerified   bool     `json:"health_verified"`
}

func runUpgrade(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("guildctl upgrade", flag.ContinueOnError)
	fs.SetOutput(stderr)

	fromDir := fs.String("from", "", "directory containing newly built binaries (required)")
	rootDir := fs.String("root", "", "hub root directory ($GH; default from --config or "+config.DefaultRoot+")")
	cfgPath := fs.String("config", "", "path to guildd.yaml")
	binariesFlag := fs.String("binaries", "", "comma-separated binary names (default: all present hub binaries)")
	ver := fs.String("version", "", "version label for bin/.manifest.json (defaults to probing new guildd --version)")
	hubURL := fs.String("hub-url", "", "loopback URL of running guildd (default http://<http.addr> from config)")
	backupDir := fs.String("backup-dir", "", "directory for pre-upgrade SQLite backup (default $GH/backups/pre-upgrade)")
	drainTimeout := fs.Duration("drain-timeout", defaultUpgradeDrainTimeout, "maximum time to wait for running turns to finish before interrupting them with reason 'upgrade'")
	pollInterval := fs.Duration("poll-interval", defaultUpgradePollInterval, "poll interval while draining")
	verifyTimeout := fs.Duration("verify-timeout", defaultUpgradeVerifyTimeout, "maximum time to wait for restarted guildd /healthz 200")
	skipService := fs.Bool("skip-service-control", false, "skip stopping/starting launchd services and live /healthz verification")
	asJSON := fs.Bool("json", false, "output upgrade report as JSON")

	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if *fromDir == "" {
		_, _ = fmt.Fprintln(stderr, "guildctl upgrade: --from <dir> is required")
		return exitUsage
	}

	hubRoot, resolvedCfgPath, err := resolveRootAndConfig(*rootDir, *cfgPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "guildctl upgrade: %v\n", err)
		return exitFailure
	}

	rep, err := executeUpgrade(context.Background(), upgradeOptions{
		FromDir:       *fromDir,
		HubRoot:       hubRoot,
		ConfigPath:    resolvedCfgPath,
		BinariesFlag:  *binariesFlag,
		TargetVersion: *ver,
		HubURL:        *hubURL,
		BackupDir:     *backupDir,
		DrainTimeout:  *drainTimeout,
		PollInterval:  *pollInterval,
		VerifyTimeout: *verifyTimeout,
		SkipService:   *skipService,
		Stdout:        stdout,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "guildctl upgrade: %v\n", err)
		return exitFailure
	}

	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)
		return exitOK
	}
	_, _ = fmt.Fprintf(stdout, "upgraded hub from %s to %s (interrupted_turns=%d, backup=%s, verified=%v)\n",
		rep.FromVersion, rep.ToVersion, len(rep.InterruptedTurns), rep.BackupPath, rep.HealthVerified)
	return exitOK
}

func executeUpgrade(ctx context.Context, opts upgradeOptions) (upgradeReport, error) {
	if opts.DrainTimeout < 0 {
		opts.DrainTimeout = defaultUpgradeDrainTimeout
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = defaultUpgradePollInterval
	}
	if opts.VerifyTimeout <= 0 {
		opts.VerifyTimeout = defaultUpgradeVerifyTimeout
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}

	// 1. Validate new binaries before touching the running hub (also enforces R2 guild-signer refusal).
	bins, err := selectBinaries(opts.FromDir, opts.BinariesFlag)
	if err != nil {
		return upgradeReport{}, err
	}

	cfg, hasCfg := loadOptionalConfig(opts.ConfigPath, opts.HubRoot)
	dbPath := cfg.Store.Path
	auditDir := cfg.Audit.Dir
	hubURL := strings.TrimRight(opts.HubURL, "/")
	if hubURL == "" && cfg.HTTP.Addr != "" {
		hubURL = "http://" + cfg.HTTP.Addr
	}
	backupDir := opts.BackupDir
	if backupDir == "" {
		backupDir = filepath.Join(opts.HubRoot, "backups", "pre-upgrade")
	}

	svc := opts.Service
	if svc == nil {
		if opts.SkipService {
			svc = noopServiceController{}
		} else {
			home, _ := os.UserHomeDir()
			plist := ""
			if home != "" {
				plist = filepath.Join(home, "Library", "LaunchAgents", "com.guildhall.guildd.plist")
			}
			svc = launchdServiceController{label: "com.guildhall.guildd", plistPath: plist}
		}
	}

	var fromVersion string
	if m, ok := readManifest(filepath.Join(opts.HubRoot, "bin")); ok {
		fromVersion = m.Version
	}
	if fromVersion == "" {
		fromVersion = "unknown"
	}
	toVersion := opts.TargetVersion
	if toVersion == "" {
		toVersion = probeBinaryVersion(ctx, filepath.Join(opts.FromDir, "guildd"))
	}
	if toVersion == "" {
		toVersion = version
	}

	rep := upgradeReport{
		FromVersion: fromVersion,
		ToVersion:   toVersion,
		Binaries:    bins,
	}

	// 2. Drain running guildd up to DrainTimeout; interrupt any turns still running with end_reason='upgrade'.
	interruptedSet := map[string]struct{}{}
	if hubURL != "" && isHealthzReachable(ctx, client, hubURL) {
		ids, err := drainRunningHub(ctx, client, hubURL, opts.DrainTimeout, opts.PollInterval, nowFn)
		if err != nil {
			return rep, fmt.Errorf("drain hub: %w", err)
		}
		for _, id := range ids {
			interruptedSet[id] = struct{}{}
		}
	}

	// 3. Stop running guildd cleanly before SQLite backup, binary swap, and migration.
	if err := svc.Stop(ctx); err != nil {
		return rep, fmt.Errorf("stop guildd: %w", err)
	}

	// 4. Post-stop safety net: if SQLite DB exists, ensure no live turns remain un-interrupted and
	// record end_reason='upgrade' BEFORE backup & restart so startup recovery preserves 'upgrade'.
	if fileExists(dbPath) {
		extraIDs, err := interruptRemainingTurnsSQLite(ctx, dbPath, "upgrade", nowFn())
		if err != nil {
			return rep, fmt.Errorf("interrupt remaining live turns: %w", err)
		}
		for _, id := range extraIDs {
			interruptedSet[id] = struct{}{}
		}
	}
	for id := range interruptedSet {
		rep.InterruptedTurns = append(rep.InterruptedTurns, id)
	}
	slices.Sort(rep.InterruptedTurns)

	// 5. Pre-upgrade SQLite backup using VACUUM INTO + PRAGMA integrity_check.
	if fileExists(dbPath) {
		bPath, err := vacuumIntoBackup(ctx, dbPath, backupDir, nowFn())
		if err != nil {
			return rep, fmt.Errorf("pre-upgrade backup: %w", err)
		}
		rep.BackupPath = bPath
	}

	// 6. Install new binaries atomically, preserving previous version in bin.prev.
	if _, _, err := installBinaries(opts.FromDir, opts.HubRoot, bins, toVersion); err != nil {
		return rep, fmt.Errorf("install new binaries: %w", err)
	}

	// 7. Run forward-only migrations (when DB exists) and record hash-chained audit entry `hub.upgraded`.
	if fileExists(dbPath) {
		if err := migrateAndAuditOp(ctx, dbPath, auditDir, cfg.Store.BackupDir, cfg.Hub.Profile, "hub.upgraded", toVersion, map[string]any{
			"from_version":      fromVersion,
			"to_version":        toVersion,
			"backup_path":       rep.BackupPath,
			"interrupted_turns": len(rep.InterruptedTurns),
			"binaries":          bins,
			"config_loaded":     hasCfg,
		}); err != nil {
			return rep, fmt.Errorf("migrate and audit upgrade: %w", err)
		}
	}

	// 8. Start new guildd and verify /healthz returns 200.
	if err := svc.Start(ctx); err != nil {
		return rep, fmt.Errorf("start new guildd: %w", err)
	}
	if !opts.SkipService && hubURL != "" {
		if err := waitForHubHealthz(ctx, client, hubURL, opts.VerifyTimeout); err != nil {
			return rep, fmt.Errorf("verify restarted guildd healthz (bin.prev is intact for rollback): %w", err)
		}
		rep.HealthVerified = true
	}

	return rep, nil
}

func drainRunningHub(
	ctx context.Context,
	client *http.Client,
	hubURL string,
	timeout, pollInterval time.Duration,
	nowFn func() time.Time,
) ([]string, error) {
	// Signal drain start via loopback-only POST /local-admin/drain.
	startBody, _ := json.Marshal(map[string]any{
		"reason":    "upgrade",
		"timeout_s": int(timeout.Seconds()),
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, hubURL+"/local-admin/drain", bytes.NewReader(startBody))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("POST /local-admin/drain: %w", err)
	}
	var st hubstatus.DrainStatus
	decErr := json.NewDecoder(resp.Body).Decode(&st)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("POST /local-admin/drain returned HTTP %d", resp.StatusCode)
	}
	if decErr == nil && st.ActiveTurns == 0 {
		return nil, nil
	}

	deadline := nowFn().Add(timeout)
	for nowFn().Before(deadline) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(pollInterval):
		}
		gReq, err := http.NewRequestWithContext(ctx, http.MethodGet, hubURL+"/local-admin/drain", nil)
		if err != nil {
			return nil, err
		}
		gResp, err := client.Do(gReq)
		if err != nil {
			// Hub may already be shutting down.
			break
		}
		var cur hubstatus.DrainStatus
		err = json.NewDecoder(gResp.Body).Decode(&cur)
		_ = gResp.Body.Close()
		if gResp.StatusCode == http.StatusOK && err == nil && cur.ActiveTurns == 0 {
			return nil, nil
		}
	}

	// Drain deadline expired with still-running turns: mark them Interrupted with end_reason='upgrade'.
	intBody, _ := json.Marshal(map[string]string{"reason": "upgrade"})
	iReq, err := http.NewRequestWithContext(ctx, http.MethodPost, hubURL+"/local-admin/drain/interrupt", bytes.NewReader(intBody))
	if err != nil {
		return nil, err
	}
	iReq.Header.Set("Content-Type", "application/json")
	iResp, err := client.Do(iReq)
	if err != nil {
		return nil, fmt.Errorf("POST /local-admin/drain/interrupt: %w", err)
	}
	var res hubstatus.DrainInterruptResult
	decErr = json.NewDecoder(iResp.Body).Decode(&res)
	_ = iResp.Body.Close()
	if iResp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("POST /local-admin/drain/interrupt returned HTTP %d", iResp.StatusCode)
	}
	if decErr != nil {
		return nil, fmt.Errorf("decode drain interrupt response: %w", decErr)
	}
	return res.InterruptedTurns, nil
}

// interruptRemainingTurnsSQLite transitions any live turns still in Starting/Running/Steering to
// Interrupted with end_reason = reason (e.g. "upgrade"), marks affected threads Interrupted, and
// appends thread.interrupted events. Never auto-replayed (Dev Plan §3.9, Master Plan 11.4).
func interruptRemainingTurnsSQLite(ctx context.Context, dbPath, reason string, now time.Time) ([]string, error) {
	sizes, err := store.SizesForProfile("lean")
	if err != nil {
		return nil, err
	}
	st, err := store.Open(ctx, store.Options{Path: dbPath}.WithSizes(sizes))
	if err != nil {
		return nil, err
	}
	defer func() { _ = st.Close() }()

	type liveTurn struct {
		id       string
		threadID string
	}
	var live []liveTurn
	err = st.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `
			SELECT id, thread_id
			FROM turn
			WHERE state IN ('Starting', 'Running', 'Steering')
			ORDER BY started_at, id`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var lt liveTurn
			if err := rows.Scan(&lt.id, &lt.threadID); err != nil {
				return err
			}
			live = append(live, lt)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	if len(live) == 0 {
		return nil, nil
	}

	nowMs := now.UTC().UnixMilli()
	var ids []string
	err = st.Tx(ctx, func(w *store.Writer) error {
		for _, lt := range live {
			res, err := w.ExecContext(ctx, `
				UPDATE turn
				SET state = 'Interrupted', ended_at = ?, end_reason = ?
				WHERE id = ? AND state IN ('Starting', 'Running', 'Steering')`,
				nowMs, reason, lt.id)
			if err != nil {
				return err
			}
			n, _ := res.RowsAffected()
			if n == 0 {
				continue
			}
			ids = append(ids, lt.id)
			if _, err := w.ExecContext(ctx, `
				UPDATE thread SET status = 'Interrupted', updated_at = ?
				WHERE id = ?`,
				nowMs, lt.threadID); err != nil {
				return err
			}
			payload, err := json.Marshal(map[string]any{
				"thread_id": lt.threadID,
				"turn_id":   lt.id,
				"reason":    reason,
				"confirmed": []string{},
				"uncertain": []string{},
			})
			if err != nil {
				return err
			}
			if _, err := w.AppendEvent(ctx, "thread:"+lt.threadID, "thread.interrupted", payload); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return ids, nil
}

// vacuumIntoBackup writes a verified point-in-time SQLite snapshot using VACUUM INTO.
func vacuumIntoBackup(ctx context.Context, srcDBPath, backupDir string, now time.Time) (string, error) {
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		return "", fmt.Errorf("create backup dir %s: %w", backupDir, err)
	}
	dstPath := filepath.Join(backupDir, fmt.Sprintf("guild-pre-upgrade-%s.db", now.UTC().Format("20060102T150405.000Z")))
	if err := os.Remove(dstPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}

	u := url.URL{Scheme: "file", Opaque: (&url.URL{Path: srcDBPath}).EscapedPath()}
	q := u.Query()
	q.Set("_busy_timeout", "5000")
	u.RawQuery = q.Encode()

	db, err := sql.Open("sqlite3", u.String())
	if err != nil {
		return "", fmt.Errorf("open db for VACUUM INTO: %w", err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)

	if _, err := db.ExecContext(ctx, "VACUUM INTO ?", dstPath); err != nil {
		_ = os.Remove(dstPath)
		return "", fmt.Errorf("VACUUM INTO %s: %w", dstPath, err)
	}
	if err := os.Chmod(dstPath, 0o600); err != nil {
		_ = os.Remove(dstPath)
		return "", err
	}

	// Verify the backup passes PRAGMA integrity_check.
	verifyURL := url.URL{Scheme: "file", Opaque: (&url.URL{Path: dstPath}).EscapedPath()}
	vq := verifyURL.Query()
	vq.Set("mode", "ro")
	verifyURL.RawQuery = vq.Encode()
	vdb, err := sql.Open("sqlite3", verifyURL.String())
	if err != nil {
		_ = os.Remove(dstPath)
		return "", fmt.Errorf("open backup for integrity_check: %w", err)
	}
	defer func() { _ = vdb.Close() }()
	var check string
	if err := vdb.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&check); err != nil || check != "ok" {
		_ = os.Remove(dstPath)
		return "", fmt.Errorf("backup integrity_check failed: %q err=%v", check, err)
	}
	return dstPath, nil
}

func migrateAndAuditOp(ctx context.Context, dbPath, auditDir, preMigrateBackupDir, profileName, action, target string, details map[string]any) error {
	prof := profileName
	if prof != "lean" && prof != "standard" && prof != "plus" {
		prof = "lean"
	}
	sizes, err := store.SizesForProfile(prof)
	if err != nil {
		return fmt.Errorf("sizes for profile %q: %w", prof, err)
	}
	opts := store.Options{
		Path:      dbPath,
		BackupDir: preMigrateBackupDir,
	}.WithSizes(sizes)
	st, err := store.Open(ctx, opts)
	if err != nil {
		return fmt.Errorf("open/migrate store: %w", err)
	}
	defer func() { _ = st.Close() }()

	al, err := audit.Open(st, audit.Options{Dir: auditDir})
	if err != nil {
		return fmt.Errorf("open audit log: %w", err)
	}
	defer func() { _ = al.Close() }()

	if _, err := al.Append(ctx, audit.Entry{
		Actor:   "guildctl",
		Action:  action,
		Target:  target,
		Details: details,
	}); err != nil {
		return fmt.Errorf("append audit %s: %w", action, err)
	}
	return nil
}

func isHealthzReachable(ctx context.Context, client *http.Client, hubURL string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, hubURL+"/healthz", nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func waitForHubHealthz(ctx context.Context, client *http.Client, hubURL string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, hubURL+"/healthz", nil)
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
			lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
		} else {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	if lastErr == nil {
		lastErr = errors.New("timed out")
	}
	return fmt.Errorf("healthz not 200 within %s: %w", timeout, lastErr)
}

func loadOptionalConfig(cfgPath, hubRoot string) (config.Config, bool) {
	if cfgPath != "" {
		if c, err := config.Load(cfgPath); err == nil {
			return c, true
		}
	}
	c, _ := config.Parse([]byte(fmt.Sprintf("hub:\n  root: %s\n", hubRoot)))
	return c, false
}

func probeBinaryVersion(ctx context.Context, binPath string) string {
	pCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(pCtx, binPath, "--version").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func fileExists(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}
