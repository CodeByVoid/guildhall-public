package hermes

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	connect "connectrpc.com/connect/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

const (
	defaultHealthPollInterval = 2 * time.Second  // Master Plan C5.1
	defaultHealthStartTimeout = 30 * time.Second // Master Plan C5.1
	defaultReaperInterval     = 30 * time.Second // Master Plan C5
	defaultFailureWindow      = 10 * time.Minute // Master Plan C5.1: 3 failed starts in 10 min -> down
	defaultFailureThreshold   = 3
)

// ProcessManagerConfig configures the per-(profile, org) Hermes ProcessManager.
// All capacity limits and idle stops are read strictly from Caps (limits.Caps, ADR 0030).
type ProcessManagerConfig struct {
	Caps limits.Caps

	// TemplatesDir points to ops/hermes/profiles/ (containing <profile>/config.yaml.tmpl).
	TemplatesDir string
	// HomesBaseDir is where .hermes-<profile>-<org>/ directories are created (0700/0600).
	HomesBaseDir string
	// PlistTemplatePath optionally overrides ops/launchd/com.guildhall.hermes.plist.tmpl.
	PlistTemplatePath string
	// LaunchAgentsDir optionally specifies where LaunchdLauncher writes plist files.
	LaunchAgentsDir string
	// LogsDir optionally specifies stdout/stderr log path root for rendered plists.
	LogsDir string
	// Binary is the path to the hermes binary for rendered plists / ExecLauncher.
	Binary string
	// MCPURL is the loopback Guild Hall MCP URL (default http://127.0.0.1:8481/mcp).
	MCPURL string
	// ProxyURL is the loopback allowlisting egress proxy URL (default http://127.0.0.1:8482).
	ProxyURL string

	Launcher           ProcessLauncher
	HTTPClient         *http.Client
	HealthPollInterval time.Duration
	HealthStartTimeout time.Duration
	ReaperInterval     time.Duration
	FailureWindow      time.Duration
	FailureThreshold   int

	Audit   AuditSink
	Alerts  AlertSink
	Metrics adapters.MetricsRecorder
	Logger  *slog.Logger
	Now     func() time.Time
}

func (c ProcessManagerConfig) withDefaults() ProcessManagerConfig {
	if c.Caps.Name() == "" {
		c.Caps = limits.For(limits.Lean, limits.DiskNormal)
	}
	if strings.TrimSpace(c.MCPURL) == "" {
		c.MCPURL = DefaultMCPURL
	}
	if strings.TrimSpace(c.ProxyURL) == "" {
		c.ProxyURL = DefaultProxyURL
	}
	if c.HTTPClient == nil {
		c.HTTPClient = &http.Client{Timeout: 5 * time.Second}
	}
	if c.HealthPollInterval <= 0 {
		c.HealthPollInterval = defaultHealthPollInterval
	}
	if c.HealthStartTimeout <= 0 {
		c.HealthStartTimeout = defaultHealthStartTimeout
	}
	if c.ReaperInterval <= 0 {
		c.ReaperInterval = defaultReaperInterval
	}
	if c.FailureWindow <= 0 {
		c.FailureWindow = defaultFailureWindow
	}
	if c.FailureThreshold <= 0 {
		c.FailureThreshold = defaultFailureThreshold
	}
	if c.Audit == nil {
		c.Audit = nopAuditSink{}
	}
	if c.Alerts == nil {
		c.Alerts = nopAlertSink{}
	}
	if c.Metrics == nil {
		c.Metrics = adapters.NopMetrics{}
	}
	if c.Logger == nil {
		c.Logger = slog.New(slog.DiscardHandler)
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Launcher == nil {
		c.Launcher = &ExecLauncher{Binary: c.Binary}
	}
	return c
}

// EnsureProcessRequest requests a running Hermes process for (Profile, OrgID).
type EnsureProcessRequest struct {
	Profile        string
	OrgID          string
	Model          string
	Effort         string
	ProviderVendor string
	HomeDir        string            // dedicated per-org HOME (if empty, uses HermesHome)
	Env            map[string]string // non-secret env vars
	Secrets        *secrets.Secrets  // redacted secret env vars; never persisted or logged
}

// ProcessHandle describes a live Hermes process returned by ProcessManager.
type ProcessHandle struct {
	Key        ProcessKey
	Label      string
	Port       int
	Endpoint   string
	HermesHome string
	ConfigPath string
	PID        int
}

// ProcessSnapshot is a read-only point-in-time view of one managed Hermes process.
type ProcessSnapshot struct {
	Key        ProcessKey
	Label      string
	Port       int
	Endpoint   string
	PID        int
	State      string // "starting" | "ready" | "stopping"
	ActiveRuns int
	StartedAt  time.Time
	LastUsed   time.Time
	IdleSince  time.Time
}

type procState int

const (
	procStarting procState = iota
	procReady
	procStopping
)

func (s procState) String() string {
	switch s {
	case procStarting:
		return "starting"
	case procReady:
		return "ready"
	case procStopping:
		return "stopping"
	default:
		return "unknown"
	}
}

type managedProc struct {
	key        ProcessKey
	label      string
	port       int
	endpoint   string
	hermesHome string
	configPath string
	pid        int
	stopFn     func(ctx context.Context) error

	state      procState
	activeRuns int
	startedAt  time.Time
	lastUsed   time.Time
	idleSince  time.Time

	readyCh   chan struct{}
	stoppedCh chan struct{}
	startErr  error
}

func (p *managedProc) handle() ProcessHandle {
	return ProcessHandle{
		Key:        p.key,
		Label:      p.label,
		Port:       p.port,
		Endpoint:   p.endpoint,
		HermesHome: p.hermesHome,
		ConfigPath: p.configPath,
		PID:        p.pid,
	}
}

// ProcessManager manages per-(profile, org) Hermes API servers on ports 8640–8659, enforcing
// caps strictly from limits.Caps (HermesProcesses, HermesIdleStop, HermesProcessesInWindow,
// HermesRuns), LRU idle eviction, exclusive-window drop, and 3-in-10m failure circuit breaking.
type ProcessManager struct {
	cfg      ProcessManagerConfig
	renderer ProfileRenderer

	mu           sync.Mutex
	procs        map[ProcessKey]*managedProc
	usedPorts    map[int]ProcessKey
	failures     map[ProcessKey][]time.Time
	downUntil    map[ProcessKey]time.Time
	windowActive bool
	closed       bool

	reaperOnce sync.Once
	reaperStop chan struct{}
	reaperDone chan struct{}
}

// NewProcessManager constructs a ProcessManager backed by cfg.Caps.
func NewProcessManager(cfg ProcessManagerConfig) *ProcessManager {
	cfg = cfg.withDefaults()
	return &ProcessManager{
		cfg: cfg,
		renderer: ProfileRenderer{
			TemplatesDir: cfg.TemplatesDir,
			HomesBaseDir: cfg.HomesBaseDir,
		},
		procs:     make(map[ProcessKey]*managedProc),
		usedPorts: make(map[int]ProcessKey),
		failures:  make(map[ProcessKey][]time.Time),
		downUntil: make(map[ProcessKey]time.Time),
	}
}

// Caps returns the immutable limits.Caps backing this ProcessManager.
func (pm *ProcessManager) Caps() limits.Caps { return pm.cfg.Caps }

// EffectiveProcessCap returns the currently active cap on live Hermes processes,
// dropping to Caps.HermesProcessesInWindow() during an active exclusive window on lean (R14).
func (pm *ProcessManager) EffectiveProcessCap() int {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	return pm.effectiveProcessCapLocked()
}

func (pm *ProcessManager) effectiveProcessCapLocked() int {
	base := pm.cfg.Caps.HermesProcesses()
	if pm.windowActive {
		if winCap := pm.cfg.Caps.HermesProcessesInWindow(); winCap > 0 && winCap < base {
			return winCap
		}
	}
	return base
}

func (pm *ProcessManager) windowEnforcedLocked() bool {
	return pm.windowActive && pm.cfg.Caps.HermesProcessesInWindow() > 0
}

// StartReaper starts the background idle-process reaper goroutine (Master Plan C5: 30 s tick).
// Calling StartReaper multiple times is safe; Close stops it cleanly.
func (pm *ProcessManager) StartReaper(ctx context.Context) {
	pm.reaperOnce.Do(func() {
		pm.reaperStop = make(chan struct{})
		pm.reaperDone = make(chan struct{})
		go func() {
			defer close(pm.reaperDone)
			ticker := time.NewTicker(pm.cfg.ReaperInterval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-pm.reaperStop:
					return
				case <-ticker.C:
					pm.StopIdle(ctx, pm.cfg.Caps.HermesIdleStop())
				}
			}
		}()
	})
}

// EnsureProcess returns a ready Hermes process for (req.Profile, req.OrgID), starting one if needed
// and evicting the least recently used idle process if the cap would be exceeded.
func (pm *ProcessManager) EnsureProcess(ctx context.Context, req EnsureProcessRequest) (ProcessHandle, error) {
	return pm.ensureProcess(ctx, req, false)
}

// AcquireProcessForRun ensures a ready Hermes process and atomically increments its activeRuns
// reference count so it cannot be evicted by LRU, idle stop, or DropToWindowCap while the turn runs.
// Callers MUST pair every successful call with ReleaseRun(handle.Key).
func (pm *ProcessManager) AcquireProcessForRun(ctx context.Context, req EnsureProcessRequest) (ProcessHandle, error) {
	return pm.ensureProcess(ctx, req, true)
}

func (pm *ProcessManager) ensureProcess(ctx context.Context, req EnsureProcessRequest, acquireRun bool) (ProcessHandle, error) {
	if !IsValidProfile(req.Profile) {
		return ProcessHandle{}, adapters.NewError(adapters.ErrInvalidArgument, connect.CodeInvalidArgument, "",
			fmt.Sprintf("invalid Hermes profile %q", req.Profile), nil)
	}
	if err := validateSegment("org_id", req.OrgID); err != nil {
		return ProcessHandle{}, err
	}
	key := ProcessKey{Profile: req.Profile, OrgID: req.OrgID}

	for {
		if err := ctx.Err(); err != nil {
			return ProcessHandle{}, err
		}

		pm.mu.Lock()
		if pm.closed {
			pm.mu.Unlock()
			return ProcessHandle{}, adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable,
				"backend_down", "hermes process manager is closed", nil)
		}

		now := pm.cfg.Now()

		// Enforce exclusive window profile restrictions (Master Plan 21.10 & C5.1).
		if pm.windowEnforcedLocked() && (key.Profile == ProfileCoordinatorStaging || key.Profile == ProfileReporter) {
			pm.mu.Unlock()
			return ProcessHandle{}, adapters.NewError(adapters.ErrProfileLimit, connect.CodeFailedPrecondition,
				"profile_limit", fmt.Sprintf("profile %q is not allowed during the exclusive window", key.Profile), nil)
		}

		// Circuit breaker: 3 failed starts in 10 minutes marks (profile, org) down (C5.1).
		if until, ok := pm.downUntil[key]; ok {
			if now.Before(until) {
				pm.mu.Unlock()
				return ProcessHandle{}, adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable,
					"backend_down", fmt.Sprintf("Hermes is down for %s after repeated start failures", key.String()), nil)
			}
			delete(pm.downUntil, key)
			delete(pm.failures, key)
		}

		// Existing entry for this (profile, org).
		if existing, ok := pm.procs[key]; ok {
			switch existing.state {
			case procReady:
				existing.lastUsed = now
				if acquireRun {
					existing.activeRuns++
				}
				h := existing.handle()
				pm.mu.Unlock()
				return h, nil

			case procStarting:
				readyCh := existing.readyCh
				pm.mu.Unlock()
				select {
				case <-readyCh:
					if existing.startErr != nil {
						return ProcessHandle{}, existing.startErr
					}
					continue
				case <-ctx.Done():
					return ProcessHandle{}, adapters.NewError(adapters.ErrHermesStarting, connect.CodeUnavailable,
						"hermes_starting", "Hermes process is starting", ctx.Err())
				}

			case procStopping:
				stoppedCh := existing.stoppedCh
				pm.mu.Unlock()
				select {
				case <-stoppedCh:
					continue
				case <-ctx.Done():
					return ProcessHandle{}, ctx.Err()
				}
			}
		}

		// Need to start a new process. Enforce live process cap strictly from limits.Caps.
		capLimit := pm.effectiveProcessCapLocked()
		liveCount := pm.countActiveLocked()
		if liveCount >= capLimit {
			victim := pm.pickLRUVictimLocked(false)
			if victim == nil {
				// All live processes have running turns; never kill running turns (R14, C5).
				pm.mu.Unlock()
				return ProcessHandle{}, adapters.NewError(adapters.ErrProfileLimit, connect.CodeFailedPrecondition,
					"profile_limit", fmt.Sprintf("all %d live Hermes processes are busy with active turns", capLimit), nil)
			}
			victim.state = procStopping
			pm.mu.Unlock()
			pm.stopEntry(ctx, victim, "lru")
			continue
		}

		// Allocate a free loopback port from 8640–8659.
		port, ok := pm.allocatePortLocked(key)
		if !ok {
			pm.mu.Unlock()
			return ProcessHandle{}, adapters.NewError(adapters.ErrProfileLimit, connect.CodeFailedPrecondition,
				"profile_limit", fmt.Sprintf("no free Hermes ports available in %d-%d", PortMin, PortMax), nil)
		}

		entry := &managedProc{
			key:       key,
			label:     key.LaunchdLabel(),
			port:      port,
			state:     procStarting,
			startedAt: now,
			lastUsed:  now,
			readyCh:   make(chan struct{}),
			stoppedCh: make(chan struct{}),
		}
		pm.procs[key] = entry
		pm.mu.Unlock()

		// Start process outside pm.mu so other operations never block on /health polling.
		if err := pm.launchAndWaitHealth(ctx, entry, req); err != nil {
			return ProcessHandle{}, err
		}

		// Re-acquire lock to mark ready (or acquireRun atomically).
		pm.mu.Lock()
		if pm.closed {
			entry.state = procStopping
			pm.mu.Unlock()
			pm.stopEntry(context.Background(), entry, "shutdown")
			return ProcessHandle{}, adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable,
				"backend_down", "hermes process manager closed during start", nil)
		}
		nowReady := pm.cfg.Now()
		entry.state = procReady
		entry.lastUsed = nowReady
		entry.idleSince = nowReady
		if acquireRun {
			entry.activeRuns++
		}
		delete(pm.failures, key)
		delete(pm.downUntil, key)
		readyTotal := pm.countReadyLocked()
		h := entry.handle()
		close(entry.readyCh)
		pm.mu.Unlock()

		pm.cfg.Metrics.SetProcesses(adapters.KindHermes, readyTotal)
		pm.cfg.Metrics.IncStart(adapters.KindHermes, "ok")
		pm.cfg.Metrics.ObserveStartDuration(nowReady.Sub(entry.startedAt))
		_ = pm.cfg.Audit.Record(ctx, AuditEvent{
			Action: "backend.process_started",
			Target: key.String(),
			Details: map[string]any{
				"kind":    adapters.KindHermes,
				"profile": key.Profile,
				"org_id":  key.OrgID,
				"label":   entry.label,
				"port":    entry.port,
			},
		})
		return h, nil
	}
}

func (pm *ProcessManager) launchAndWaitHealth(ctx context.Context, entry *managedProc, req EnsureProcessRequest) error {
	startTime := pm.cfg.Now()
	maxRuns := pm.cfg.Caps.HermesRuns()
	if maxRuns <= 0 {
		maxRuns = 1
	}

	var hermesHome, configPath string
	if strings.TrimSpace(pm.cfg.TemplatesDir) != "" && strings.TrimSpace(pm.cfg.HomesBaseDir) != "" {
		var err error
		hermesHome, configPath, _, err = pm.renderer.RenderToHome(ProfileRenderParams{
			Profile:           entry.key.Profile,
			OrgID:             entry.key.OrgID,
			Port:              entry.port,
			MaxConcurrentRuns: maxRuns,
			Model:             req.Model,
			Effort:            req.Effort,
			ProviderVendor:    req.ProviderVendor,
			MCPURL:            pm.cfg.MCPURL,
			ProxyURL:          pm.cfg.ProxyURL,
		})
		if err != nil {
			return pm.failStart(ctx, entry, fmt.Errorf("render profile config: %w", err))
		}
	} else if strings.TrimSpace(pm.cfg.HomesBaseDir) != "" {
		var err error
		hermesHome, err = pm.renderer.HermesHomeDir(entry.key.Profile, entry.key.OrgID)
		if err != nil {
			return pm.failStart(ctx, entry, err)
		}
		configPath = filepath.Join(hermesHome, "config.yaml")
	} else {
		hermesHome = fmt.Sprintf("/Users/guildhall/.hermes-%s-%s", entry.key.Profile, entry.key.OrgID)
		configPath = filepath.Join(hermesHome, "config.yaml")
	}

	homeDir := strings.TrimSpace(req.HomeDir)
	if homeDir == "" {
		homeDir = hermesHome
	}
	logsDir := strings.TrimSpace(pm.cfg.LogsDir)
	if logsDir == "" {
		logsDir = hermesHome
	}
	plistXML, err := RenderPlist(pm.cfg.PlistTemplatePath, PlistParams{
		Label:      entry.label,
		Binary:     pm.cfg.Binary,
		ConfigPath: configPath,
		Port:       entry.port,
		WorkingDir: hermesHome,
		StdOutPath: filepath.Join(logsDir, entry.label+".stdout.log"),
		StdErrPath: filepath.Join(logsDir, entry.label+".stderr.log"),
		HomeDir:    homeDir,
		HermesHome: hermesHome,
		ProxyURL:   pm.cfg.ProxyURL,
	})
	if err != nil {
		return pm.failStart(ctx, entry, fmt.Errorf("render launchd plist: %w", err))
	}

	var plistPath string
	if strings.TrimSpace(pm.cfg.LaunchAgentsDir) != "" {
		plistPath = filepath.Join(pm.cfg.LaunchAgentsDir, entry.label+".plist")
	}

	envCopy := make(map[string]string, len(req.Env)+4)
	for k, v := range req.Env {
		envCopy[k] = v
	}
	envCopy["HOME"] = homeDir
	envCopy["HERMES_HOME"] = hermesHome
	envCopy["HTTP_PROXY"] = pm.cfg.ProxyURL
	envCopy["HTTPS_PROXY"] = pm.cfg.ProxyURL

	startSpec := ProcessStartSpec{
		Key:        entry.key,
		Label:      entry.label,
		Port:       entry.port,
		HermesHome: hermesHome,
		ConfigPath: configPath,
		PlistPath:  plistPath,
		PlistXML:   plistXML,
		Env:        envCopy,
		Secrets:    req.Secrets,
	}

	startCtx, cancel := context.WithTimeout(ctx, pm.cfg.HealthStartTimeout)
	defer cancel()

	running, err := pm.cfg.Launcher.Start(startCtx, startSpec)
	if err != nil {
		return pm.failStart(ctx, entry, fmt.Errorf("launch %s: %w", entry.label, err))
	}
	endpoint := strings.TrimRight(strings.TrimSpace(running.Endpoint), "/")
	if endpoint == "" {
		endpoint = fmt.Sprintf("http://%s:%d", DefaultHost, entry.port)
	}
	entry.endpoint = endpoint
	entry.hermesHome = hermesHome
	entry.configPath = configPath
	entry.pid = running.PID
	entry.stopFn = running.Stop

	if err := pm.waitHealthy(startCtx, endpoint); err != nil {
		if running.Stop != nil {
			stopCtx, stopCancel := context.WithTimeout(context.Background(), adapters.DefaultKillGrace)
			_ = running.Stop(stopCtx)
			stopCancel()
		}
		pm.cfg.Metrics.ObserveStartDuration(pm.cfg.Now().Sub(startTime))
		return pm.failStart(ctx, entry, fmt.Errorf("health check %s (%s): %w", entry.label, endpoint, err))
	}
	return nil
}

func (pm *ProcessManager) waitHealthy(ctx context.Context, endpoint string) error {
	healthURL := endpoint + "/health"
	var lastErr error
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, healthURL, nil)
		if err != nil {
			return err
		}
		resp, err := pm.cfg.HTTPClient.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				return nil
			}
			lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
		} else {
			lastErr = err
		}

		timer := time.NewTimer(pm.cfg.HealthPollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			if lastErr != nil {
				return fmt.Errorf("%w (last error: %v)", ctx.Err(), lastErr)
			}
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (pm *ProcessManager) failStart(ctx context.Context, entry *managedProc, cause error) error {
	now := pm.cfg.Now()
	cutoff := now.Add(-pm.cfg.FailureWindow)

	pm.mu.Lock()
	delete(pm.procs, entry.key)
	delete(pm.usedPorts, entry.port)

	recent := pm.failures[entry.key]
	pruned := recent[:0]
	for _, ts := range recent {
		if !ts.Before(cutoff) {
			pruned = append(pruned, ts)
		}
	}
	pruned = append(pruned, now)
	pm.failures[entry.key] = pruned

	markedDown := false
	if len(pruned) >= pm.cfg.FailureThreshold {
		pm.downUntil[entry.key] = now.Add(pm.cfg.FailureWindow)
		markedDown = true
	}

	wrapped := adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable, "backend_down",
		fmt.Sprintf("failed to start Hermes process %s", entry.key.String()), cause)
	entry.startErr = wrapped
	close(entry.readyCh)
	close(entry.stoppedCh)
	readyTotal := pm.countReadyLocked()
	pm.mu.Unlock()

	pm.cfg.Metrics.SetProcesses(adapters.KindHermes, readyTotal)
	pm.cfg.Metrics.IncStart(adapters.KindHermes, "error")
	pm.cfg.Logger.Error("hermes process start failed",
		"profile", entry.key.Profile,
		"org_id", entry.key.OrgID,
		"failures_in_window", len(pruned),
		"marked_down", markedDown,
		"err", cause,
	)

	if markedDown {
		_ = pm.cfg.Alerts.Raise(ctx, Alert{
			Kind:      "backend_start_failed",
			Severity:  "critical",
			Subject:   entry.key.String(),
			DedupeKey: "backend:hermes:" + entry.key.String(),
			Detail: map[string]any{
				"kind":     adapters.KindHermes,
				"profile":  entry.key.Profile,
				"org_id":   entry.key.OrgID,
				"failures": len(pruned),
			},
		})
	}
	return wrapped
}

// AcquireRun increments activeRuns on an already-ready process.
func (pm *ProcessManager) AcquireRun(key ProcessKey) bool {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	p, ok := pm.procs[key]
	if !ok || p.state != procReady {
		return false
	}
	p.activeRuns++
	p.lastUsed = pm.cfg.Now()
	return true
}

// ReleaseRun decrements activeRuns on key, updates idleSince when activeRuns reaches 0, and
// converges toward the exclusive window cap if the window is currently active (R14).
func (pm *ProcessManager) ReleaseRun(ctx context.Context, key ProcessKey) {
	var excess []*managedProc
	pm.mu.Lock()
	if p, ok := pm.procs[key]; ok {
		if p.activeRuns > 0 {
			p.activeRuns--
		}
		now := pm.cfg.Now()
		p.lastUsed = now
		if p.activeRuns == 0 {
			p.idleSince = now
		}
	}
	if pm.windowEnforcedLocked() {
		excess = pm.selectWindowExcessLocked()
	}
	pm.mu.Unlock()

	for _, victim := range excess {
		pm.stopEntry(ctx, victim, "exclusive_window")
	}
}

// ResetDown clears the 3-in-10m failure circuit breaker for key.
func (pm *ProcessManager) ResetDown(key ProcessKey) {
	pm.mu.Lock()
	delete(pm.downUntil, key)
	delete(pm.failures, key)
	pm.mu.Unlock()
}

// IsDown reports whether (profile, org) is currently marked down after repeated start failures.
func (pm *ProcessManager) IsDown(key ProcessKey) bool {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	until, ok := pm.downUntil[key]
	return ok && pm.cfg.Now().Before(until)
}

// StopIdle stops idle Hermes processes (activeRuns == 0) that have been idle for at least olderThan.
// Passing olderThan == 0 stops every idle process immediately (memory guard warn, Master Plan C5).
// Passing olderThan < 0 uses Caps.HermesIdleStop() (5m lean / 15m standard & plus, R19).
// Running turns are NEVER killed. Returns the number of processes stopped.
func (pm *ProcessManager) StopIdle(ctx context.Context, olderThan time.Duration) int {
	if olderThan < 0 {
		olderThan = pm.cfg.Caps.HermesIdleStop()
	}
	reason := "idle"
	if olderThan == 0 {
		reason = "memory_pressure"
	}

	now := pm.cfg.Now()
	var victims []*managedProc

	pm.mu.Lock()
	for _, p := range pm.procs {
		if p.state != procReady || p.activeRuns > 0 {
			continue
		}
		if olderThan == 0 || now.Sub(p.idleSince) >= olderThan {
			p.state = procStopping
			victims = append(victims, p)
		}
	}
	pm.mu.Unlock()

	for _, v := range victims {
		pm.stopEntry(ctx, v, reason)
	}
	return len(victims)
}

// SetExclusiveWindow toggles exclusive-window enforcement (R14, Master Plan 21.10 & C5.1).
// When active is true on a profile with Caps.HermesProcessesInWindow() > 0 (1 on lean),
// live idle processes above the window cap are stopped immediately (never killing running turns).
// Returns the number of processes stopped immediately.
func (pm *ProcessManager) SetExclusiveWindow(ctx context.Context, active bool) int {
	pm.mu.Lock()
	pm.windowActive = active
	if !pm.windowEnforcedLocked() {
		pm.mu.Unlock()
		return 0
	}
	victims := pm.selectWindowExcessLocked()
	pm.mu.Unlock()

	for _, v := range victims {
		pm.stopEntry(ctx, v, "exclusive_window")
	}
	return len(victims)
}

// DropToWindowCap activates exclusive-window Hermes capping (R14: drops live Hermes processes to
// Caps.HermesProcessesInWindow(), i.e. 1 on lean, without ever killing running turns) and returns
// the number of idle processes stopped immediately.
func (pm *ProcessManager) DropToWindowCap(ctx context.Context) int {
	return pm.SetExclusiveWindow(ctx, true)
}

// StopProcessIfIdle stops a specific (profile, org) process if it currently has zero active runs.
// Returns true if stopped, false if not present or busy with active runs.
func (pm *ProcessManager) StopProcessIfIdle(ctx context.Context, key ProcessKey, reason string) bool {
	if reason == "" {
		reason = "hibernate"
	}
	pm.mu.Lock()
	p, ok := pm.procs[key]
	if !ok || p.state != procReady || p.activeRuns > 0 {
		pm.mu.Unlock()
		return false
	}
	p.state = procStopping
	pm.mu.Unlock()

	pm.stopEntry(ctx, p, reason)
	return true
}

// Snapshot returns a sorted point-in-time view of all managed Hermes processes.
func (pm *ProcessManager) Snapshot() []ProcessSnapshot {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	out := make([]ProcessSnapshot, 0, len(pm.procs))
	for _, p := range pm.procs {
		out = append(out, ProcessSnapshot{
			Key:        p.key,
			Label:      p.label,
			Port:       p.port,
			Endpoint:   p.endpoint,
			PID:        p.pid,
			State:      p.state.String(),
			ActiveRuns: p.activeRuns,
			StartedAt:  p.startedAt,
			LastUsed:   p.lastUsed,
			IdleSince:  p.idleSince,
		})
	}
	slices.SortFunc(out, func(a, b ProcessSnapshot) int {
		return strings.Compare(a.Key.String(), b.Key.String())
	})
	return out
}

// Close stops the reaper goroutine and terminates all managed Hermes processes cleanly.
func (pm *ProcessManager) Close(ctx context.Context) error {
	if pm.reaperStop != nil {
		select {
		case <-pm.reaperStop:
		default:
			close(pm.reaperStop)
		}
		if pm.reaperDone != nil {
			<-pm.reaperDone
		}
	}

	var all []*managedProc
	pm.mu.Lock()
	pm.closed = true
	for _, p := range pm.procs {
		if p.state == procReady {
			p.state = procStopping
			all = append(all, p)
		}
	}
	pm.mu.Unlock()

	for _, p := range all {
		pm.stopEntry(ctx, p, "shutdown")
	}
	return nil
}

func (pm *ProcessManager) stopEntry(ctx context.Context, p *managedProc, reason string) {
	if p.stopFn != nil {
		stopCtx := ctx
		if stopCtx == nil || stopCtx.Err() != nil {
			var cancel context.CancelFunc
			stopCtx, cancel = context.WithTimeout(context.Background(), adapters.DefaultKillGrace)
			defer cancel()
		}
		if err := p.stopFn(stopCtx); err != nil {
			pm.cfg.Logger.Warn("hermes process stop returned error",
				"profile", p.key.Profile, "org_id", p.key.OrgID, "reason", reason, "err", err)
		}
	}

	pm.mu.Lock()
	if cur, ok := pm.procs[p.key]; ok && cur == p {
		delete(pm.procs, p.key)
	}
	if owner, ok := pm.usedPorts[p.port]; ok && owner == p.key {
		delete(pm.usedPorts, p.port)
	}
	readyTotal := pm.countReadyLocked()
	close(p.stoppedCh)
	pm.mu.Unlock()

	pm.cfg.Metrics.SetProcesses(adapters.KindHermes, readyTotal)
	pm.cfg.Metrics.IncHibernation(adapters.KindHermes, reason)
	_ = pm.cfg.Audit.Record(ctx, AuditEvent{
		Action: "backend.process_stopped",
		Target: p.key.String(),
		Details: map[string]any{
			"kind":    adapters.KindHermes,
			"profile": p.key.Profile,
			"org_id":  p.key.OrgID,
			"label":   p.label,
			"port":    p.port,
			"reason":  reason,
		},
	})
}

func (pm *ProcessManager) countActiveLocked() int {
	n := 0
	for _, p := range pm.procs {
		if p.state == procReady || p.state == procStarting {
			n++
		}
	}
	return n
}

func (pm *ProcessManager) countReadyLocked() int {
	n := 0
	for _, p := range pm.procs {
		if p.state == procReady {
			n++
		}
	}
	return n
}

func (pm *ProcessManager) allocatePortLocked(owner ProcessKey) (int, bool) {
	for port := PortMin; port <= PortMax; port++ {
		if _, used := pm.usedPorts[port]; !used {
			pm.usedPorts[port] = owner
			return port, true
		}
	}
	return 0, false
}

// pickLRUVictimLocked picks the least-recently-used idle ready process.
// When preferNonCoordinator is true (exclusive window), non-coordinator profiles are evicted before
// coordinator profiles so interactive chat stays alive (Master Plan 21.10 & C5.1).
func (pm *ProcessManager) pickLRUVictimLocked(preferNonCoordinator bool) *managedProc {
	var best *managedProc
	for _, p := range pm.procs {
		if p.state != procReady || p.activeRuns > 0 {
			continue
		}
		if best == nil {
			best = p
			continue
		}
		if preferNonCoordinator {
			pCoord := p.key.Profile == ProfileCoordinator
			bCoord := best.key.Profile == ProfileCoordinator
			if !pCoord && bCoord {
				best = p
				continue
			}
			if pCoord && !bCoord {
				continue
			}
		}
		if p.lastUsed.Before(best.lastUsed) ||
			(p.lastUsed.Equal(best.lastUsed) && p.startedAt.Before(best.startedAt)) ||
			(p.lastUsed.Equal(best.lastUsed) && p.startedAt.Equal(best.startedAt) && p.key.String() < best.key.String()) {
			best = p
		}
	}
	return best
}

// selectWindowExcessLocked marks idle processes above the exclusive window cap as procStopping
// (preferring non-coordinator profiles first; never stopping processes with activeRuns > 0).
func (pm *ProcessManager) selectWindowExcessLocked() []*managedProc {
	winCap := pm.effectiveProcessCapLocked()
	var victims []*managedProc

	// First always stop any idle processes whose profile is disallowed in the exclusive window
	// (reporter, coordinator-staging, coder) even if liveCount <= winCap.
	for _, p := range pm.procs {
		if p.state != procReady || p.activeRuns > 0 {
			continue
		}
		if p.key.Profile != ProfileCoordinator {
			p.state = procStopping
			victims = append(victims, p)
		}
	}

	// Then evict LRU idle processes until active count <= winCap.
	for pm.countActiveLocked() > winCap {
		v := pm.pickLRUVictimLocked(true)
		if v == nil {
			break
		}
		v.state = procStopping
		victims = append(victims, v)
	}
	return victims
}
