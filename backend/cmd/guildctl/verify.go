package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	_ "github.com/mattn/go-sqlite3"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/config"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/profile"
)

type checkStatus string

const (
	statusPass checkStatus = "PASS"
	statusWarn checkStatus = "WARN"
	statusFail checkStatus = "FAIL"
	statusSkip checkStatus = "SKIP"
)

type verifyCheck struct {
	Name   string      `json:"name"`
	Status checkStatus `json:"status"`
	Detail string      `json:"detail"`
}

type verifyReport struct {
	OK      bool          `json:"ok"`
	Profile string        `json:"profile,omitempty"`
	Disk    string        `json:"disk_class,omitempty"`
	Checks  []verifyCheck `json:"checks"`
}

// diskUsageReader is swappable in tests so disk threshold tests are deterministic regardless of host fill.
var diskUsageReader = readDiskUsage

func runVerify(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("guildctl verify", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "", "path to guildd.yaml")
	rootDir := fs.String("root", "", "hub root directory ($GH; overrides config hub.root in --offline mode)")
	plistsDir := fs.String("plists-dir", "", "directory containing rendered launchd plists to validate")
	templatesDir := fs.String("templates", "", "directory containing ops/launchd/*.plist.tmpl to render and lint")
	healthURL := fs.String("health-url", "", "override guildd /healthz URL")
	metricsURL := fs.String("metrics-url", "", "override guildd /metrics URL")
	toolchains := fs.String("toolchains", "go,git", "comma-separated required executables in PATH")
	diskFailPct := fs.Float64("disk-fail-pct", -1, "fail when disk used % >= this value (default 90; 0 = record baseline/warn only; default 0 in --offline mode)")
	offline := fs.Bool("offline", false, "skip live HTTP healthz/metrics probes (local/CI verification)")
	skipAudit := fs.Bool("skip-audit", false, "skip SQLite quick_check and audit chain verification")
	asJSON := fs.Bool("json", false, "output JSON report")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	effectiveDiskFailPct := *diskFailPct
	if effectiveDiskFailPct < 0 {
		if *offline {
			effectiveDiskFailPct = 0 // record baseline/warn without failing on developer/CI APFS volumes
		} else {
			effectiveDiskFailPct = 90.0
		}
	}

	rep := verifyReport{OK: true}
	add := func(name string, st checkStatus, detail string) {
		rep.Checks = append(rep.Checks, verifyCheck{Name: name, Status: st, Detail: detail})
		if st == statusFail {
			rep.OK = false
		}
	}

	// 1. Config check.
	var (
		cfg        config.Config
		haveConfig bool
	)
	effectiveCfgPath := *cfgPath
	if effectiveCfgPath == "" && !*offline {
		effectiveCfgPath = config.DefaultPath
	}
	if effectiveCfgPath != "" {
		c, err := config.Load(effectiveCfgPath)
		if err != nil {
			add("config", statusFail, err.Error())
		} else {
			cfg = c
			haveConfig = true
			detail := fmt.Sprintf("%s valid (http=%s metrics=%s)", effectiveCfgPath, cfg.HTTP.Addr, cfg.Metrics.Listen)
			if removed := cfg.RemovedKeys(); len(removed) > 0 {
				add("config", statusWarn, fmt.Sprintf("%s; ignored v5 keys: %s", detail, strings.Join(removed, ", ")))
			} else {
				add("config", statusPass, detail)
			}
		}
	} else {
		// Offline check without a live guildd.yaml: synthesize defaults rooted at --root (or cwd).
		root := *rootDir
		if root == "" {
			if cwd, err := os.Getwd(); err == nil {
				root = cwd
			} else {
				root = config.DefaultRoot
			}
		}
		absRoot, err := filepath.Abs(root)
		if err != nil {
			add("config", statusFail, fmt.Sprintf("resolve root %q: %v", root, err))
		} else {
			c, err := config.Parse([]byte(fmt.Sprintf("hub:\n  root: %s\n", absRoot)))
			if err != nil {
				add("config", statusFail, err.Error())
			} else {
				cfg = c
				haveConfig = true
				add("config", statusPass, fmt.Sprintf("offline defaults rooted at %s", cfg.Hub.Root))
			}
		}
	}
	if haveConfig && *rootDir != "" {
		if abs, err := filepath.Abs(*rootDir); err == nil {
			cfg.Hub.Root = abs
		}
	}

	// 2. Profile & memory baseline check.
	if haveConfig {
		dataRoot := existingAncestry(cfg.Hub.Root)
		resolved, err := profile.Resolve(profile.Config{
			Profile:   cfg.Hub.Profile,
			DiskClass: cfg.Hub.DiskClass,
			DataRoot:  dataRoot,
		}, profile.SystemProbe())
		if err != nil {
			add("profile", statusFail, err.Error())
			add("memory", statusFail, "skipped: hardware probe failed")
		} else {
			caps := limits.For(resolved.Name, resolved.Disk)
			rep.Profile = string(resolved.Name)
			rep.Disk = string(resolved.Disk)
			profDetail := fmt.Sprintf("profile=%s (%s) disk_class=%s auto=%s",
				resolved.Name, caps.DisplayName(), resolved.Disk, resolved.Auto)
			if resolved.Refused != "" || resolved.DiskRefused != "" {
				add("profile", statusWarn, profDetail+fmt.Sprintf(" refused=(profile:%q disk:%q)", resolved.Refused, resolved.DiskRefused))
			} else {
				add("profile", statusPass, profDetail)
			}
			memGiB := float64(resolved.MemBytes) / float64(1<<30)
			goMemMiB := caps.GoMemLimitBytes() / (1 << 20)
			add("memory", statusPass, fmt.Sprintf("ram=%.1f GiB gomemlimit=%d MiB sqlite_cache=%d MiB",
				memGiB, goMemMiB, caps.SQLiteCacheBytes()/(1<<20)))
		}

		// 3. Disk baseline check (Master Plan 12.6 thresholds: warn >= 80%, fail >= 90%).
		du, err := diskUsageReader(dataRoot)
		if err != nil {
			add("disk", statusFail, err.Error())
		} else {
			totalGiB := float64(du.TotalBytes) / float64(1<<30)
			freeGiB := float64(du.FreeBytes) / float64(1<<30)
			detail := fmt.Sprintf("volume=%s total=%.1f GiB free=%.1f GiB used=%.1f%%",
				dataRoot, totalGiB, freeGiB, du.UsedPct)
			switch {
			case effectiveDiskFailPct > 0 && du.UsedPct >= effectiveDiskFailPct:
				add("disk", statusFail, fmt.Sprintf("%s (>=%.0f%% critical threshold)", detail, effectiveDiskFailPct))
			case du.UsedPct >= 80.0:
				add("disk", statusWarn, detail+" (>=80% warning threshold)")
			default:
				add("disk", statusPass, detail)
			}
		}
	}

	// 4. Toolchain checks.
	checkToolchains(*toolchains, add)

	// 5. Launchd plist validation (rendered plists dir or template render+lint).
	checkPlists(*plistsDir, *templatesDir, cfg, effectiveCfgPath, add)

	// 6. Live service probes (/healthz and /metrics).
	if *offline {
		add("services", statusSkip, "offline mode: skipped live /healthz and /metrics probes")
	} else if haveConfig {
		hURL := *healthURL
		if hURL == "" {
			hURL = "http://" + cfg.HTTP.Addr + "/healthz"
		}
		mURL := *metricsURL
		if mURL == "" {
			mURL = "http://" + cfg.Metrics.Listen + "/metrics"
		}
		checkLiveServices(hURL, mURL, add)
	}

	// 7. Database quick_check and audit chain integrity (when database file exists).
	if *skipAudit {
		add("database", statusSkip, "skipped by --skip-audit")
		add("audit", statusSkip, "skipped by --skip-audit")
	} else if haveConfig {
		if _, err := os.Stat(cfg.Store.Path); err == nil {
			checkDatabaseAndAudit(cfg.Store.Path, cfg.Audit.Dir, add)
		} else if *offline {
			add("database", statusSkip, fmt.Sprintf("no database yet at %s (offline)", cfg.Store.Path))
			add("audit", statusSkip, fmt.Sprintf("no database yet at %s (offline)", cfg.Store.Path))
		} else {
			add("database", statusFail, fmt.Sprintf("database missing at %s", cfg.Store.Path))
		}
	}

	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)
	} else {
		for _, c := range rep.Checks {
			_, _ = fmt.Fprintf(stdout, "[%-4s] %-11s %s\n", c.Status, c.Name, c.Detail)
		}
		if rep.OK {
			_, _ = fmt.Fprintln(stdout, "guildctl verify: OK")
		} else {
			_, _ = fmt.Fprintln(stderr, "guildctl verify: FAILED")
		}
	}

	if !rep.OK {
		return exitFailure
	}
	return exitOK
}

func runProfile(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "detect" {
		_, _ = fmt.Fprintln(stderr, "Usage: guildctl profile detect [--root <dir>] [--profile <auto|lean|standard|plus>] [--disk-class <auto|small|normal>] [--json]")
		return exitUsage
	}
	fs := flag.NewFlagSet("guildctl profile detect", flag.ContinueOnError)
	fs.SetOutput(stderr)
	rootDir := fs.String("root", "", "data volume path to inspect (defaults to cwd if $GH does not exist)")
	profCfg := fs.String("profile", "auto", "configured hub.profile")
	diskCfg := fs.String("disk-class", "auto", "configured hub.disk_class")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args[1:]); err != nil {
		return exitUsage
	}
	root := *rootDir
	if root == "" {
		if _, err := os.Stat(config.DefaultRoot); err == nil {
			root = config.DefaultRoot
		} else if cwd, err := os.Getwd(); err == nil {
			root = cwd
		} else {
			root = "/"
		}
	}
	r, err := profile.Resolve(profile.Config{
		Profile:   *profCfg,
		DiskClass: *diskCfg,
		DataRoot:  existingAncestry(root),
	}, profile.SystemProbe())
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "guildctl profile detect: %v\n", err)
		return exitFailure
	}
	caps := limits.For(r.Name, r.Disk)
	if *asJSON {
		out := map[string]any{
			"profile":           r.Name,
			"display_name":      caps.DisplayName(),
			"disk_class":        r.Disk,
			"memory_bytes":      r.MemBytes,
			"data_volume_bytes": r.DiskBytes,
			"gomemlimit_bytes":  caps.GoMemLimitBytes(),
			"forced":            r.Forced,
			"refused":           r.Refused,
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(out)
		return exitOK
	}
	_, _ = fmt.Fprintf(stdout, "profile:      %s (%s)\ndisk_class:   %s\nmemory:       %.1f GiB\ndata_volume:  %.1f GB\ngomemlimit:   %d MiB\n",
		r.Name, caps.DisplayName(), r.Disk,
		float64(r.MemBytes)/float64(1<<30),
		float64(r.DiskBytes)/1e9,
		caps.GoMemLimitBytes()/(1<<20))
	return exitOK
}

func existingAncestry(p string) string {
	cur := filepath.Clean(p)
	for {
		if _, err := os.Stat(cur); err == nil {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "/"
		}
		cur = parent
	}
}

func checkToolchains(csv string, add func(string, checkStatus, string)) {
	var missing []string
	var found []string
	for _, raw := range strings.Split(csv, ",") {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if p, err := exec.LookPath(name); err != nil {
			missing = append(missing, name)
		} else {
			found = append(found, fmt.Sprintf("%s=%s", name, p))
		}
	}
	if len(missing) > 0 {
		add("toolchains", statusFail, fmt.Sprintf("missing required tools: %s", strings.Join(missing, ", ")))
		return
	}
	add("toolchains", statusPass, strings.Join(found, ", "))
}

func checkPlists(plistsDir, templatesDir string, cfg config.Config, cfgPath string, add func(string, checkStatus, string)) {
	if plistsDir != "" {
		names := []string{"com.guildhall.guildd.plist", "com.guildhall.buildd.plist"}
		for _, name := range names {
			p := filepath.Join(plistsDir, name)
			data, err := os.ReadFile(p)
			if err != nil {
				add("plists", statusFail, fmt.Sprintf("read %s: %v", p, err))
				return
			}
			if err := validatePlistBytes(data); err != nil {
				add("plists", statusFail, fmt.Sprintf("%s: %v", name, err))
				return
			}
		}
		add("plists", statusPass, fmt.Sprintf("validated %s in %s", strings.Join(names, ", "), plistsDir))
		return
	}

	if templatesDir != "" {
		specs := []struct {
			tmpl   string
			params plistParams
		}{
			{guilddPlistTmpl, defaultGuilddPlistParams(cfg.Hub.Root, cfgPath, "")},
			{builddPlistTmpl, defaultBuilddPlistParams(cfg.Hub.Root)},
		}
		for _, sp := range specs {
			raw, err := os.ReadFile(filepath.Join(templatesDir, sp.tmpl))
			if err != nil {
				add("plists", statusFail, fmt.Sprintf("read %s: %v", sp.tmpl, err))
				return
			}
			rendered, err := renderTemplate(sp.tmpl, raw, sp.params)
			if err != nil {
				add("plists", statusFail, fmt.Sprintf("render %s: %v", sp.tmpl, err))
				return
			}
			if err := validatePlistBytes(rendered); err != nil {
				add("plists", statusFail, fmt.Sprintf("lint %s: %v", sp.tmpl, err))
				return
			}
		}
		add("plists", statusPass, fmt.Sprintf("rendered and linted launchd templates from %s", templatesDir))
		return
	}

	add("plists", statusSkip, "no --plists-dir or --templates supplied")
}

func checkLiveServices(healthURL, metricsURL string, add func(string, checkStatus, string)) {
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(healthURL)
	if err != nil {
		add("services", statusFail, fmt.Sprintf("GET %s: %v", healthURL, err))
		return
	}
	var h struct {
		Status  string `json:"status"`
		BootID  string `json:"boot_id"`
		Version string `json:"version"`
	}
	decErr := json.NewDecoder(resp.Body).Decode(&h)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || decErr != nil || h.Status != "ok" {
		add("services", statusFail, fmt.Sprintf("GET %s returned status=%d health=%q err=%v",
			healthURL, resp.StatusCode, h.Status, decErr))
		return
	}

	mResp, err := client.Get(metricsURL)
	if err != nil {
		add("services", statusFail, fmt.Sprintf("GET %s: %v", metricsURL, err))
		return
	}
	mBody, readErr := io.ReadAll(io.LimitReader(mResp.Body, 512*1024))
	_ = mResp.Body.Close()
	if mResp.StatusCode != http.StatusOK || readErr != nil || !strings.Contains(string(mBody), "guildhall_process_info") {
		add("services", statusFail, fmt.Sprintf("GET %s returned status=%d (missing guildhall_process_info)", metricsURL, mResp.StatusCode))
		return
	}
	add("services", statusPass, fmt.Sprintf("guildd healthy (boot_id=%s version=%s) and /metrics ok", h.BootID, h.Version))
}

func checkDatabaseAndAudit(dbPath, auditDir string, add func(string, checkStatus, string)) {
	u := url.URL{Scheme: "file", Path: dbPath}
	q := u.Query()
	q.Set("mode", "ro")
	q.Set("_query_only", "1")
	q.Set("_busy_timeout", "5000")
	u.RawQuery = q.Encode()

	db, err := sql.Open("sqlite3", u.String())
	if err != nil {
		add("database", statusFail, fmt.Sprintf("open %s: %v", dbPath, err))
		return
	}
	defer func() { _ = db.Close() }()

	var quick string
	if err := db.QueryRowContext(context.Background(), "PRAGMA quick_check").Scan(&quick); err != nil || quick != "ok" {
		add("database", statusFail, fmt.Sprintf("PRAGMA quick_check=%q err=%v", quick, err))
		return
	}
	add("database", statusPass, fmt.Sprintf("%s quick_check=ok", dbPath))

	rep, err := audit.VerifyDBPath(context.Background(), dbPath, "", audit.VerifyOptions{AuditDir: auditDir})
	if err != nil {
		add("audit", statusFail, err.Error())
		return
	}
	if !rep.OK {
		add("audit", statusFail, fmt.Sprintf("tampered at seq %d (%s): %s",
			rep.Mismatch.Seq, rep.Mismatch.Kind, rep.Mismatch.Detail))
		return
	}
	add("audit", statusPass, fmt.Sprintf("chain valid (%d records, segments=%d)", rep.Checked, rep.SegmentsChecked))
}
