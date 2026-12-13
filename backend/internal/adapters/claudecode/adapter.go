package claudecode

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	connect "connectrpc.com/connect/v2"
	"github.com/oklog/ulid/v2"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/providers"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

const (
	// DefaultMCPURL is the loopback Guild Hall MCP endpoint (Master Plan C6).
	DefaultMCPURL = "http://127.0.0.1:8481/mcp"
	// DefaultProxyURL is the loopback allowlisting egress proxy endpoint (Master Plan 3.6, C5).
	DefaultProxyURL = "http://127.0.0.1:8482"
	// DefaultShimsDir is prepended first in PATH so executor build/git invocations hit guild-shim.
	DefaultShimsDir = "/Users/guildhall/GuildHall/shims"
	// DefaultBasePATH is appended after ShimsDir for standard macOS/Unix toolchains.
	DefaultBasePATH = "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin"
	// DefaultBashMaxTimeoutMS sets Claude Code's bash timeouts to their maximum (10 min, Master Plan 12.2, C5.2).
	DefaultBashMaxTimeoutMS = 600000
	// DefaultPermissionMode is passed via --permission-mode to Claude Code (Master Plan C5.2).
	DefaultPermissionMode = "default"
	// DefaultPermissionPromptTool routes non-allowlisted prompts to Guild Hall MCP approval (Dev Plan §3.4).
	DefaultPermissionPromptTool = "mcp__guildhall__request_approval"

	maxLineBytes              = 16 * 1024 * 1024 // 16 MiB cap for stream-json NDJSON lines
	maxStderrBytes            = 4096
	unmappedLogFloodThreshold = 100 // Master Plan C5: sample unmapped logs above 100/turn
	unmappedLogSampleEvery    = 50
	defaultInitWait           = 150 * time.Millisecond
	defaultReaperInterval     = 30 * time.Second
)

// Config configures the Claude Code stream-json adapter (Master Plan C5, C5.2).
// All capacity caps and idle stops are read strictly from Caps (limits.Caps).
type Config struct {
	Caps limits.Caps

	// ProvidersRoot is the parent directory for per-org `$GH/providers/<org>/claude` directories.
	// Optional when SessionSpec.ProviderAccount.ConfigDir is always provided by the caller.
	ProvidersRoot string
	// RunDir is the parent directory for ephemeral mode-0600 per-turn files (`mcp.json`, `system-prompt.md`).
	RunDir string
	// SecretsDir is an optional absolute path to `$GH/secrets` added to managed deny rules.
	SecretsDir string

	ShimsDir             string
	BasePATH             string
	ProxyURL             string
	MCPURL               string
	Binary               string
	PermissionMode       string
	PermissionPromptTool string
	BashMaxTimeoutMS     int

	Launcher    ProcessLauncher
	Permissions PermissionPolicy

	EventBuffer    int
	KillGrace      time.Duration
	InitWait       time.Duration
	ReaperInterval time.Duration

	Audit   AuditSink
	Alerts  AlertSink
	Metrics adapters.MetricsRecorder
	Logger  *slog.Logger
	Now     func() time.Time
}

func (c Config) withDefaults() Config {
	if c.Caps.Name() == "" {
		c.Caps = limits.For(limits.Lean, limits.DiskNormal)
	}
	if strings.TrimSpace(c.ShimsDir) == "" {
		c.ShimsDir = DefaultShimsDir
	}
	if strings.TrimSpace(c.BasePATH) == "" {
		c.BasePATH = DefaultBasePATH
	}
	if strings.TrimSpace(c.ProxyURL) == "" {
		c.ProxyURL = DefaultProxyURL
	}
	if strings.TrimSpace(c.MCPURL) == "" {
		c.MCPURL = DefaultMCPURL
	}
	if strings.TrimSpace(c.Binary) == "" {
		c.Binary = "claude"
	}
	if strings.TrimSpace(c.PermissionMode) == "" {
		c.PermissionMode = DefaultPermissionMode
	}
	if strings.TrimSpace(c.PermissionPromptTool) == "" {
		c.PermissionPromptTool = DefaultPermissionPromptTool
	}
	if c.BashMaxTimeoutMS <= 0 {
		c.BashMaxTimeoutMS = DefaultBashMaxTimeoutMS
	}
	if c.EventBuffer <= 0 {
		c.EventBuffer = adapters.DefaultEventBuffer
	}
	if c.KillGrace <= 0 {
		c.KillGrace = adapters.DefaultKillGrace
	}
	if c.InitWait <= 0 {
		c.InitWait = defaultInitWait
	}
	if c.ReaperInterval <= 0 {
		c.ReaperInterval = defaultReaperInterval
	}
	if c.Launcher == nil {
		c.Launcher = &ExecLauncher{
			Binary:    c.Binary,
			KillGrace: c.KillGrace,
		}
	}
	if c.Permissions == nil {
		var denied []string
		if strings.TrimSpace(c.SecretsDir) != "" {
			denied = append(denied, c.SecretsDir)
		}
		c.Permissions = &WorktreePermissionPolicy{
			DeniedPaths: denied,
		}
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
	return c
}

type sessState int

const (
	sessStarting sessState = iota
	sessReady
	sessStopping
)

type turnFiles struct {
	dir              string
	mcpConfigPath    string
	systemPromptPath string
}

// cleanup removes per-turn files using os.Remove only (never os.RemoveAll, Master Plan 12.7).
func (f turnFiles) cleanup() {
	if f.mcpConfigPath != "" {
		_ = os.Remove(f.mcpConfigPath)
	}
	if f.systemPromptPath != "" {
		_ = os.Remove(f.systemPromptPath)
	}
	if f.dir != "" {
		_ = os.Remove(f.dir)
	}
}

type activeTurn struct {
	turnID      string
	session     *managedSession
	events      chan adapters.AdapterEvent
	mapper      *TurnMapper
	mcpToken    secrets.Secret
	credSecrets *secrets.Secrets
	cancel      context.CancelFunc
	interrupted atomic.Bool
	doneCh      chan struct{}
	doneOnce    sync.Once
}

func (t *activeTurn) finish() {
	t.doneOnce.Do(func() {
		close(t.doneCh)
	})
}

type managedSession struct {
	threadID string
	orgID    string
	spec     adapters.SessionSpec

	state      sessState
	sessionID  string // Claude Code session_id captured from system/init or result
	model      string
	mcpTokenFP string // non-secret fingerprint of token used to start this process (to detect rotation)
	files      turnFiles

	proc      Process
	stdinMu   sync.Mutex
	linesCh   chan []byte
	exitedCh  chan struct{}
	exitErrMu sync.Mutex
	exitErr   error
	stderrBuf *cappedBuffer

	pendingLines [][]byte // non-init lines received before StartTurn attached
	initReady    chan struct{}
	initOnce     sync.Once

	readyCh   chan struct{}
	stoppedCh chan struct{}
	startErr  error

	activeTurn *activeTurn
	startedAt  time.Time
	lastUsed   time.Time
	idleSince  time.Time
}

func (s *managedSession) markInitReady() {
	s.initOnce.Do(func() { close(s.initReady) })
}

func (s *managedSession) writeStdinJSON(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	s.stdinMu.Lock()
	defer s.stdinMu.Unlock()
	if s.proc == nil || s.proc.Stdin() == nil {
		return errors.New("claudecode: stdin unavailable")
	}
	_, err = s.proc.Stdin().Write(raw)
	return err
}

func (s *managedSession) hasExited() bool {
	if s.exitedCh == nil {
		return true
	}
	select {
	case <-s.exitedCh:
		return true
	default:
		return false
	}
}

func (s *managedSession) ref() adapters.SessionRef {
	return adapters.SessionRef{
		ID:                s.sessionID,
		ThreadID:          s.threadID,
		OrgID:             s.orgID,
		Profile:           firstNonEmpty(s.spec.Profile, s.spec.Role, "executor"),
		ProcessKey:        "claudecode:" + s.threadID,
		ProviderAccountID: s.spec.ProviderAccount.AccountID,
		Model:             firstNonEmpty(s.model, s.spec.Model),
		Effort:            s.spec.Effort,
	}
}

// Adapter implements adapters.Adapter for Claude Code (`claude -p --input-format stream-json
// --output-format stream-json --verbose`, Master Plan Part 20 C5 & C5.2, Dev Plan §3.4, WP-103).
type Adapter struct {
	cfg Config

	mu              sync.Mutex
	sessions        map[string]*managedSession // threadID -> live session
	knownSessionIDs map[string]string          // threadID -> last Claude session_id (preserved across Hibernate)
	savedSpecs      map[string]adapters.SessionSpec
	turns           map[string]*activeTurn                  // turnID -> activeTurn
	recentEvents    map[string]<-chan adapters.AdapterEvent // closed channels retained briefly so Events(h) never misses buffered terminal events
	recentOrder     []string
	closed          bool
	pumpWG          sync.WaitGroup

	reaperOnce sync.Once
	reaperStop chan struct{}
	reaperDone chan struct{}
}

var _ adapters.Adapter = (*Adapter)(nil)

// NewAdapter creates a Claude Code Adapter bounded strictly by cfg.Caps.
func NewAdapter(cfg Config) *Adapter {
	cfg = cfg.withDefaults()
	return &Adapter{
		cfg:             cfg,
		sessions:        make(map[string]*managedSession),
		knownSessionIDs: make(map[string]string),
		savedSpecs:      make(map[string]adapters.SessionSpec),
		turns:           make(map[string]*activeTurn),
		recentEvents:    make(map[string]<-chan adapters.AdapterEvent),
	}
}

// Kind returns "claudecode" (Master Plan C5).
func (a *Adapter) Kind() string { return adapters.KindClaudeCode }

// Capabilities reports Claude Code's runtime capabilities (Master Plan C5, C5.2).
func (a *Adapter) Capabilities() adapters.Caps {
	return adapters.Caps{
		Steer:          true,
		Resume:         true,
		RunsPerProcess: 1,
		ProcessScope:   adapters.ProcessScopeSession,
	}
}

// Caps returns the immutable limits.Caps backing this adapter.
func (a *Adapter) Caps() limits.Caps { return a.cfg.Caps }

// SessionID returns the last recorded Claude Code session_id for threadID (for resume tracking).
func (a *Adapter) SessionID(threadID string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if s, ok := a.sessions[threadID]; ok && s.sessionID != "" {
		return s.sessionID
	}
	return a.knownSessionIDs[threadID]
}

// StartReaper starts the background 30 s idle reaper enforcing Caps.ClaudeIdleStop() (2/5/10 min).
func (a *Adapter) StartReaper() {
	a.reaperOnce.Do(func() {
		a.reaperStop = make(chan struct{})
		a.reaperDone = make(chan struct{})
		go func() {
			defer close(a.reaperDone)
			ticker := time.NewTicker(a.cfg.ReaperInterval)
			defer ticker.Stop()
			for {
				select {
				case <-a.reaperStop:
					return
				case <-ticker.C:
					idleLimit := a.cfg.Caps.ClaudeIdleStop()
					if idleLimit > 0 {
						a.StopIdle(context.Background(), idleLimit)
					}
				}
			}
		}()
	})
}

// EnsureSession creates or resumes a thread-scoped Claude Code subprocess, enforcing
// Caps.ClaudeProcesses() (1/4/6) with LRU eviction of idle processes.
// No sender identity is ever passed to the subprocess (Dev Plan §0.2 item 5).
func (a *Adapter) EnsureSession(ctx context.Context, spec adapters.SessionSpec) (adapters.SessionRef, error) {
	threadID := strings.TrimSpace(spec.ThreadID)
	if threadID == "" {
		return adapters.SessionRef{}, adapters.NewError(adapters.ErrInvalidArgument, connect.CodeInvalidArgument, "",
			"thread_id is required", nil)
	}
	orgID := firstNonEmpty(spec.OrgID, spec.ProviderAccount.OrgID)
	if err := validateSegment("org_id", orgID); err != nil {
		return adapters.SessionRef{}, err
	}
	spec.ThreadID = threadID
	spec.OrgID = orgID

	sess, err := a.ensureManagedSession(ctx, spec, "", false)
	if err != nil {
		return adapters.SessionRef{}, err
	}
	a.mu.Lock()
	ref := sess.ref()
	a.mu.Unlock()
	return ref, nil
}

func (a *Adapter) ensureManagedSession(ctx context.Context, spec adapters.SessionSpec, turnID string, forceRespawn bool) (*managedSession, error) {
	for {
		a.mu.Lock()
		if a.closed {
			a.mu.Unlock()
			return nil, adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable, "backend_down",
				"claudecode adapter is closed", nil)
		}
		a.savedSpecs[spec.ThreadID] = spec

		existing, exists := a.sessions[spec.ThreadID]
		if exists {
			switch existing.state {
			case sessStarting:
				readyCh := existing.readyCh
				a.mu.Unlock()
				select {
				case <-readyCh:
					continue
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			case sessStopping:
				stoppedCh := existing.stoppedCh
				a.mu.Unlock()
				select {
				case <-stoppedCh:
					continue
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			case sessReady:
				if !forceRespawn && !existing.hasExited() {
					existing.lastUsed = a.cfg.Now()
					a.mu.Unlock()
					return existing, nil
				}
				// Process exited or respawn forced (e.g. per-turn MCP token rotation).
				if existing.activeTurn != nil {
					a.mu.Unlock()
					return nil, adapters.NewError(adapters.ErrThreadBusyForSteer, connect.CodeFailedPrecondition,
						"thread_busy_for_steer", "Claude Code session already has a running turn", nil)
				}
				existing.state = sessStopping
				if existing.sessionID != "" {
					a.knownSessionIDs[spec.ThreadID] = existing.sessionID
				}
				a.mu.Unlock()
				a.stopSession(ctx, existing, "respawn")
				forceRespawn = false
				continue
			}
		}

		// Enforce Caps.ClaudeProcesses() (1 lean / 4 standard / 6 plus).
		capMax := a.cfg.Caps.ClaudeProcesses()
		if capMax <= 0 {
			a.mu.Unlock()
			return nil, adapters.NewError(adapters.ErrProfileLimit, connect.CodeFailedPrecondition, "profile_limit",
				"Claude Code is disabled by hub profile", nil)
		}
		if a.countActiveLocked() >= capMax {
			if stopping := a.findStoppingSessionLocked(); stopping != nil {
				stoppedCh := stopping.stoppedCh
				a.mu.Unlock()
				select {
				case <-stoppedCh:
					continue
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			victim := a.pickLRUVictimLocked()
			if victim == nil {
				a.mu.Unlock()
				return nil, adapters.NewError(adapters.ErrProfileLimit, connect.CodeFailedPrecondition, "profile_limit",
					fmt.Sprintf("live Claude Code process cap (%d) reached; all sessions busy", capMax), nil)
			}
			victim.state = sessStopping
			if victim.sessionID != "" {
				a.knownSessionIDs[victim.threadID] = victim.sessionID
			}
			a.mu.Unlock()
			a.stopSession(ctx, victim, "lru")
			continue
		}

		resumeID := firstNonEmpty(spec.ExistingSessionID, a.knownSessionIDs[spec.ThreadID])
		now := a.cfg.Now()
		entry := &managedSession{
			threadID:   spec.ThreadID,
			orgID:      spec.OrgID,
			spec:       spec,
			state:      sessStarting,
			sessionID:  resumeID,
			model:      spec.Model,
			mcpTokenFP: tokenFingerprint(spec.MCPToken),
			initReady:  make(chan struct{}),
			readyCh:    make(chan struct{}),
			stoppedCh:  make(chan struct{}),
			startedAt:  now,
			lastUsed:   now,
			idleSince:  now,
		}
		a.sessions[spec.ThreadID] = entry
		a.mu.Unlock()

		if err := a.spawnSession(ctx, entry, turnID); err != nil {
			a.mu.Lock()
			if cur, ok := a.sessions[spec.ThreadID]; ok && cur == entry {
				delete(a.sessions, spec.ThreadID)
			}
			entry.startErr = err
			close(entry.readyCh)
			close(entry.stoppedCh)
			readyCount := a.countReadyLocked()
			a.mu.Unlock()
			a.cfg.Metrics.SetProcesses(adapters.KindClaudeCode, readyCount)
			return nil, err
		}

		a.mu.Lock()
		entry.state = sessReady
		entry.lastUsed = a.cfg.Now()
		entry.idleSince = entry.lastUsed
		if entry.sessionID != "" {
			a.knownSessionIDs[entry.threadID] = entry.sessionID
		}
		close(entry.readyCh)
		readyCount := a.countReadyLocked()
		a.mu.Unlock()

		a.cfg.Metrics.SetProcesses(adapters.KindClaudeCode, readyCount)
		return entry, nil
	}
}

func (a *Adapter) spawnSession(ctx context.Context, s *managedSession, turnID string) error {
	startTime := a.cfg.Now()

	// 1. Prepare isolated mode-0700 per-org CLAUDE_CONFIG_DIR and HOME (Master Plan 10.4, Dev Plan §16.6).
	cfgDir, homeDir, err := a.ensureOrgDirs(s.orgID, s.spec.ProviderAccount)
	if err != nil {
		a.cfg.Metrics.IncStart(adapters.KindClaudeCode, "error")
		return err
	}
	if _, err := EnsureManagedSettings(cfgDir, a.cfg.SecretsDir); err != nil {
		a.cfg.Metrics.IncStart(adapters.KindClaudeCode, "error")
		return adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable, "backend_down",
			"failed to write Claude Code managed settings", err)
	}

	// 2. Write ephemeral mode-0600 per-turn/session files (`mcp.json`, `system-prompt.md`).
	fileKey := firstNonEmpty(turnID, s.threadID+"_"+ulid.Make().String())
	files, err := a.writeTurnFiles(fileKey, s.spec)
	if err != nil {
		a.cfg.Metrics.IncStart(adapters.KindClaudeCode, "error")
		return adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable, "backend_down",
			"failed to prepare Claude Code turn runtime files", err)
	}
	s.files = files

	// 3. Build CLI arguments (Master Plan C5.2, Dev Plan §3.4).
	args := []string{
		"-p",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--verbose",
	}
	if s.sessionID != "" {
		args = append(args, "--resume", s.sessionID)
	}
	if m := strings.TrimSpace(s.spec.Model); m != "" {
		args = append(args, "--model", m)
	}
	if files.mcpConfigPath != "" {
		args = append(args, "--mcp-config", files.mcpConfigPath)
		if a.cfg.PermissionPromptTool != "" {
			args = append(args, "--permission-prompt-tool", a.cfg.PermissionPromptTool)
		}
	}
	if a.cfg.PermissionMode != "" {
		args = append(args, "--permission-mode", a.cfg.PermissionMode)
	}
	if files.systemPromptPath != "" {
		args = append(args, "--append-system-prompt", files.systemPromptPath)
	}

	// 4. Build isolated non-secret environment + redacted *secrets.Secrets (ZERO sender identity).
	env := a.buildProcessEnv(cfgDir, homeDir, s.spec)
	secretBag := combineSecrets(s.spec.ProviderAccount.Secrets, s.spec.MCPToken)

	startSpec := ProcessStartSpec{
		ThreadID:             s.threadID,
		OrgID:                s.orgID,
		SessionID:            s.sessionID,
		Model:                s.spec.Model,
		Effort:               s.spec.Effort,
		WorkDir:              s.spec.WorkDir,
		ConfigDir:            cfgDir,
		HomeDir:              homeDir,
		MCPConfigPath:        files.mcpConfigPath,
		SystemPromptPath:     files.systemPromptPath,
		PermissionMode:       a.cfg.PermissionMode,
		PermissionPromptTool: a.cfg.PermissionPromptTool,
		Args:                 args,
		Env:                  env,
		Secrets:              secretBag,
	}

	proc, err := a.cfg.Launcher.Start(ctx, startSpec)
	if err != nil {
		files.cleanup()
		a.cfg.Metrics.IncStart(adapters.KindClaudeCode, "error")
		a.raiseStartAlert(ctx, s.spec.ProviderAccount.AccountID, s.orgID, err.Error(), "")
		return adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable, "backend_down",
			"failed to start Claude Code process: "+scrubAll(err.Error(), s.spec.MCPToken, s.spec.ProviderAccount.Secrets), nil)
	}

	s.proc = proc
	s.linesCh = make(chan []byte)
	s.exitedCh = make(chan struct{})
	s.stderrBuf = newCappedBuffer(maxStderrBytes)

	// Drain stderr into capped ring buffer so stderr never blocks the child and diagnostics stay bounded.
	if stderr := proc.Stderr(); stderr != nil {
		go func() {
			_, _ = io.Copy(s.stderrBuf, stderr)
			_ = stderr.Close()
		}()
	}

	// Read stdout NDJSON lines (up to 16 MiB per line) into unbuffered linesCh for natural backpressure.
	go func() {
		defer close(s.linesCh)
		stdout := proc.Stdout()
		if stdout == nil {
			return
		}
		reader := bufio.NewReaderSize(stdout, 64*1024)
		for {
			line, err := readBoundedLine(reader, maxLineBytes)
			if len(line) > 0 {
				s.linesCh <- line
			}
			if err != nil {
				return
			}
		}
	}()

	// Wait for process exit in background.
	go func() {
		err := proc.Wait()
		s.exitErrMu.Lock()
		s.exitErr = err
		s.exitErrMu.Unlock()
		close(s.exitedCh)
	}()

	// Probe eagerly for `system/init` within InitWait (so immediate-init fakes/CLIs populate
	// SessionRef.ID right away while stdin-waiting CLIs proceed without failing).
	if err := a.probeInit(ctx, s); err != nil {
		_ = proc.Kill(context.Background())
		files.cleanup()
		a.cfg.Metrics.IncStart(adapters.KindClaudeCode, "error")
		stderrText := scrubAll(s.stderrBuf.String(), s.spec.MCPToken, s.spec.ProviderAccount.Secrets)
		a.raiseStartAlert(ctx, s.spec.ProviderAccount.AccountID, s.orgID, err.Error(), stderrText)
		return adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable, "backend_down",
			"Claude Code exited during startup: "+scrubAll(err.Error(), s.spec.MCPToken, s.spec.ProviderAccount.Secrets), nil)
	}

	a.cfg.Metrics.IncStart(adapters.KindClaudeCode, "ok")
	a.cfg.Metrics.ObserveStartDuration(a.cfg.Now().Sub(startTime))
	_ = a.cfg.Audit.Record(ctx, AuditEvent{
		Action: "backend.process_started",
		Target: s.threadID,
		Details: map[string]any{
			"kind":       adapters.KindClaudeCode,
			"org_id":     s.orgID,
			"thread_id":  s.threadID,
			"session_id": s.sessionID,
			"pid":        proc.PID(),
			"resumed":    s.spec.ExistingSessionID != "",
		},
	})
	return nil
}

func (a *Adapter) probeInit(ctx context.Context, s *managedSession) error {
	timer := time.NewTimer(a.cfg.InitWait)
	defer timer.Stop()

	for {
		select {
		case line, ok := <-s.linesCh:
			if !ok {
				// Stdout closed before any turn started -> check process exit error.
				<-s.exitedCh
				s.exitErrMu.Lock()
				exitErr := s.exitErr
				s.exitErrMu.Unlock()
				if exitErr != nil {
					return exitErr
				}
				return errors.New("claude process closed stdout immediately")
			}
			// Peek whether this line is `system/init`.
			var hdr struct {
				Type      string `json:"type"`
				Subtype   string `json:"subtype"`
				SessionID string `json:"session_id"`
				Model     string `json:"model"`
			}
			if err := json.Unmarshal(line, &hdr); err == nil &&
				strings.EqualFold(hdr.Type, "system") &&
				strings.EqualFold(hdr.Subtype, "init") {
				if hdr.SessionID != "" {
					s.sessionID = hdr.SessionID
				}
				if hdr.Model != "" {
					s.model = hdr.Model
				}
				a.cfg.Metrics.IncEvent(adapters.KindClaudeCode, true)
				s.markInitReady()
				return nil
			}
			// Not `system/init`: preserve line for StartTurn so zero events are ever lost.
			s.pendingLines = append(s.pendingLines, line)
			s.markInitReady()
			return nil

		case <-timer.C:
			// Process is alive and waiting for the first stdin user message (standard `claude -p` behavior).
			s.markInitReady()
			return nil

		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// StartTurn sends a user turn JSON line to the thread's Claude Code process and returns a
// TurnHandle whose Events channel streams canonical Guild Hall AdapterEvents in order.
// Sender identity is NEVER included in stdin prompts or tool arguments (Dev Plan §0.2 item 5).
func (a *Adapter) StartTurn(ctx context.Context, ref adapters.SessionRef, input adapters.TurnInput) (adapters.TurnHandle, error) {
	threadID := strings.TrimSpace(ref.ThreadID)
	if threadID == "" {
		return adapters.TurnHandle{}, adapters.NewError(adapters.ErrInvalidArgument, connect.CodeInvalidArgument, "",
			"session ref requires thread_id", nil)
	}
	if strings.TrimSpace(input.Text) == "" {
		return adapters.TurnHandle{}, adapters.NewError(adapters.ErrInvalidArgument, connect.CodeInvalidArgument, "",
			"turn input text is required", nil)
	}
	turnID := strings.TrimSpace(input.TurnID)
	if turnID == "" {
		turnID = "trn_" + ulid.Make().String()
	}

	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return adapters.TurnHandle{}, adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable, "backend_down",
			"claudecode adapter is closed", nil)
	}
	spec, hasSpec := a.savedSpecs[threadID]
	existing := a.sessions[threadID]
	if !hasSpec {
		spec = adapters.SessionSpec{
			ThreadID:          threadID,
			OrgID:             ref.OrgID,
			Profile:           ref.Profile,
			Model:             firstNonEmpty(input.Model, ref.Model),
			Effort:            firstNonEmpty(input.Effort, ref.Effort),
			ExistingSessionID: ref.ID,
			MCPURL:            input.MCPURL,
			MCPToken:          input.MCPToken,
		}
	} else {
		if input.Model != "" {
			spec.Model = input.Model
		}
		if input.Effort != "" {
			spec.Effort = input.Effort
		}
		if input.MCPURL != "" {
			spec.MCPURL = input.MCPURL
		}
		if !input.MCPToken.IsEmpty() {
			spec.MCPToken = input.MCPToken
		}
		if ref.ID != "" && spec.ExistingSessionID == "" {
			spec.ExistingSessionID = ref.ID
		}
	}
	// Detect if per-turn MCP token rotated on a warm process so the new turn never runs with a revoked token (C6).
	forceRespawn := false
	if existing != nil && existing.state == sessReady && existing.activeTurn == nil {
		newFP := tokenFingerprint(input.MCPToken)
		if existing.mcpTokenFP != "" && newFP != "" && existing.mcpTokenFP != newFP {
			forceRespawn = true
		}
	}
	a.mu.Unlock()

	sess, err := a.ensureManagedSession(ctx, spec, turnID, forceRespawn)
	if err != nil {
		return adapters.TurnHandle{}, err
	}

	a.mu.Lock()
	if sess.activeTurn != nil {
		a.mu.Unlock()
		return adapters.TurnHandle{}, adapters.NewError(adapters.ErrThreadBusyForSteer, connect.CodeFailedPrecondition,
			"thread_busy_for_steer", "Claude Code session already has a running turn", nil)
	}

	mcpToken := input.MCPToken
	if mcpToken.IsEmpty() {
		mcpToken = sess.spec.MCPToken
	}
	turnCtx, cancel := context.WithCancel(ctx)
	turn := &activeTurn{
		turnID:      turnID,
		session:     sess,
		events:      make(chan adapters.AdapterEvent, a.cfg.EventBuffer),
		mapper:      NewTurnMapper(turnID, sess.spec.ProviderAccount.AccountID, firstNonEmpty(input.Model, sess.model, sess.spec.Model), mcpToken, sess.spec.ProviderAccount.Secrets),
		mcpToken:    mcpToken,
		credSecrets: sess.spec.ProviderAccount.Secrets,
		cancel:      cancel,
		doneCh:      make(chan struct{}),
	}
	sess.activeTurn = turn
	sess.lastUsed = a.cfg.Now()
	a.turns[turnID] = turn
	updatedRef := sess.ref()
	a.mu.Unlock()

	// Write the user turn message to stdin as NDJSON (ZERO sender identity!).
	userMsg := buildUserStdinMessage(input)
	if writeErr := sess.writeStdinJSON(userMsg); writeErr != nil {
		// Allow single-shot replay fakes that already emitted events and closed stdin to finish draining.
		if !errors.Is(writeErr, io.ErrClosedPipe) && !errors.Is(writeErr, os.ErrClosed) {
			a.mu.Lock()
			if sess.activeTurn == turn {
				sess.activeTurn = nil
			}
			delete(a.turns, turnID)
			a.mu.Unlock()
			cancel()
			turn.finish()
			return adapters.TurnHandle{}, adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable,
				"backend_down", "failed to write turn input to Claude Code stdin: "+scrubAll(writeErr.Error(), mcpToken, sess.spec.ProviderAccount.Secrets), nil)
		}
	}

	a.pumpWG.Add(1)
	go a.pumpTurn(turnCtx, turn)

	return adapters.TurnHandle{
		TurnID:  turnID,
		RunID:   turnID,
		Session: updatedRef,
	}, nil
}

func (a *Adapter) pumpTurn(ctx context.Context, turn *activeTurn) {
	defer a.pumpWG.Done()
	sess := turn.session
	defer func() {
		turn.cancel()
		a.mu.Lock()
		if sess.activeTurn == turn {
			sess.activeTurn = nil
			sess.idleSince = a.cfg.Now()
			sess.lastUsed = sess.idleSince
		}
		delete(a.turns, turn.turnID)
		a.rememberRecentEventsLocked(turn.turnID, turn.events)
		a.mu.Unlock()
		turn.finish()
		close(turn.events)
	}()

	var unmappedCount int

	emit := func(ev adapters.AdapterEvent) bool {
		if ev.Kind == adapters.EventKindUnmapped {
			unmappedCount++
			a.cfg.Metrics.IncEvent(adapters.KindClaudeCode, false)
			if unmappedCount <= unmappedLogFloodThreshold || unmappedCount%unmappedLogSampleEvery == 0 {
				a.cfg.Logger.Warn("unmapped claudecode stream-json event",
					"turn_id", turn.turnID,
					"backend_event", ev.RawBackendEvent,
					"unmapped_count", unmappedCount,
				)
			}
		} else {
			a.cfg.Metrics.IncEvent(adapters.KindClaudeCode, true)
		}
		select {
		case turn.events <- ev:
			return true
		case <-ctx.Done():
			return false
		}
	}

	processLine := func(line []byte) (terminal bool, keepGoing bool) {
		mapped := turn.mapper.MapLine(line)
		if mapped.SessionID != "" {
			a.mu.Lock()
			sess.sessionID = mapped.SessionID
			a.knownSessionIDs[sess.threadID] = mapped.SessionID
			a.mu.Unlock()
		}
		if mapped.Model != "" {
			a.mu.Lock()
			sess.model = mapped.Model
			a.mu.Unlock()
		}
		if mapped.Keepalive {
			return false, true
		}

		// Handle inbound bidirectional `control_request` (e.g. `can_use_tool`) via PermissionPolicy + ApprovalBridge.
		if mapped.ControlRequest != nil {
			a.cfg.Metrics.IncEvent(adapters.KindClaudeCode, true)
			permEv := a.handleControlRequest(ctx, turn, mapped.ControlRequest)
			if permEv != nil && !emit(*permEv) {
				return false, false
			}
			return false, true
		}

		if mapped.MappedControl && len(mapped.Events) == 0 {
			a.cfg.Metrics.IncEvent(adapters.KindClaudeCode, true)
			return false, true
		}

		for _, ev := range mapped.Events {
			// Audit tool calls (Master Plan C5 Observability; arguments redacted).
			if ev.Kind == "agent.tool.started" {
				if tp, ok := ev.Payload.(*v1.AgentTool); ok && tp != nil {
					_ = a.cfg.Audit.Record(ctx, AuditEvent{
						Action: "tool.call",
						Target: sess.threadID,
						Details: map[string]any{
							"kind":    adapters.KindClaudeCode,
							"turn_id": turn.turnID,
							"call_id": tp.GetCallId(),
							"tool":    tp.GetTool(),
							"title":   tp.GetTitle(),
						},
					})
				}
			}
			if !emit(ev) {
				return false, false
			}
		}
		return mapped.Terminal, true
	}

	// 1. Drain any prefetched lines captured during EnsureSession's init probe.
	a.mu.Lock()
	pending := sess.pendingLines
	sess.pendingLines = nil
	a.mu.Unlock()
	for _, line := range pending {
		term, ok := processLine(line)
		if !ok || term {
			return
		}
	}

	// 2. Read live stream-json lines until `result` or EOF.
	for {
		select {
		case line, open := <-sess.linesCh:
			if !open {
				a.emitDisconnectTerminal(turn, sess)
				return
			}
			term, ok := processLine(line)
			if !ok || term {
				return
			}
		case <-ctx.Done():
			a.emitDisconnectTerminal(turn, sess)
			return
		}
	}
}

func (a *Adapter) handleControlRequest(ctx context.Context, turn *activeTurn, cr *ControlRequest) *adapters.AdapterEvent {
	sess := turn.session
	req := PermissionRequest{
		RequestID: cr.RequestID,
		TurnID:    turn.turnID,
		ThreadID:  sess.threadID,
		ProjectID: sess.spec.ProjectID,
		OrgID:     sess.orgID,
		WorkDir:   sess.spec.WorkDir,
		ToolName:  cr.ToolName,
		Input:     cr.Input,
	}

	dec, err := a.cfg.Permissions.Evaluate(ctx, turn.mcpToken, req)
	if err != nil {
		a.cfg.Logger.Warn("claudecode permission policy evaluation error",
			"turn_id", turn.turnID,
			"tool", cr.ToolName,
			"err", scrubAll(err.Error(), turn.mcpToken, turn.credSecrets),
		)
		dec.Allowed = false
		if dec.Reason == "" {
			dec.Reason = "permission check failed"
		}
	}

	permStatus := "denied"
	var respPayload map[string]any
	if dec.Allowed {
		permStatus = "allowed"
		updatedInput := dec.UpdatedInput
		if updatedInput == nil {
			updatedInput = cr.Input
		}
		if updatedInput == nil {
			updatedInput = map[string]any{}
		}
		respPayload = map[string]any{
			"behavior":     "allow",
			"updatedInput": updatedInput,
		}
	} else {
		reason := dec.Reason
		if reason == "" {
			reason = "denied by Guild Hall policy"
		}
		respPayload = map[string]any{
			"behavior": "deny",
			"message":  reason,
		}
	}

	ctrlResp := map[string]any{
		"type": "control_response",
		"response": map[string]any{
			"subtype":    "success",
			"request_id": cr.RequestID,
			"response":   respPayload,
		},
	}
	if writeErr := sess.writeStdinJSON(ctrlResp); writeErr != nil {
		a.cfg.Logger.Warn("claudecode failed writing control_response",
			"turn_id", turn.turnID,
			"request_id", cr.RequestID,
			"err", writeErr,
		)
	}

	_ = a.cfg.Audit.Record(ctx, AuditEvent{
		Action: "tool.call",
		Target: sess.threadID,
		Details: map[string]any{
			"kind":          adapters.KindClaudeCode,
			"turn_id":       turn.turnID,
			"request_id":    cr.RequestID,
			"tool":          cr.ToolName,
			"permission":    permStatus,
			"routed_to_mcp": dec.RoutedToMCP,
			"reason":        dec.Reason,
		},
	})

	outputSummary := "permission: " + permStatus
	if dec.Reason != "" {
		outputSummary += " — " + scrubAll(dec.Reason, turn.mcpToken, turn.credSecrets)
	}
	state := "running"
	if !dec.Allowed {
		state = "failed"
	}
	return &adapters.AdapterEvent{
		Kind: "agent.tool.updated",
		Payload: &v1.AgentTool{
			TurnId:        turn.turnID,
			CallId:        cr.RequestID,
			Tool:          cr.ToolName,
			Title:         toolTitle(cr.ToolName, cr.Input),
			InputSummary:  scrubAll(summarizeToolInput(cr.ToolName, cr.Input), turn.mcpToken, turn.credSecrets),
			OutputSummary: outputSummary,
			State:         state,
		},
		WriteIntent:     IsWriteIntentTool(cr.ToolName),
		RawBackendEvent: "control_request.can_use_tool",
	}
}

func (a *Adapter) emitDisconnectTerminal(turn *activeTurn, sess *managedSession) {
	state := v1.TurnState_TURN_STATE_FAILED
	stateStr := "failed"
	endReason := "backend_exited"
	errMsg := ""

	if turn.interrupted.Load() {
		state = v1.TurnState_TURN_STATE_STOPPED
		stateStr = "stopped"
		endReason = "stopped"
	} else {
		stderrTail := ""
		if sess.stderrBuf != nil {
			stderrTail = strings.TrimSpace(scrubAll(sess.stderrBuf.String(), turn.mcpToken, turn.credSecrets))
		}
		if stderrTail != "" {
			errMsg = truncateUTF8(stderrTail, 512)
		} else {
			errMsg = "Claude Code process exited before turn completion"
		}
		if looksLikeRateLimit(stderrTail) {
			endReason = "quota"
		}
	}

	ev := adapters.AdapterEvent{
		Kind: "turn.ended",
		Payload: &v1.TurnPayload{
			Turn: &v1.Turn{
				Id:        turn.turnID,
				State:     state,
				EndReason: endReason,
			},
		},
		Outcome: &adapters.TurnOutcome{
			State:        stateStr,
			EndReason:    endReason,
			ErrorMessage: errMsg,
		},
		RawBackendEvent: "process.eof",
	}
	select {
	case turn.events <- ev:
	default:
	}

	// Mark exited process dead in pool so next turn respawns with --resume.
	a.mu.Lock()
	if cur, ok := a.sessions[sess.threadID]; ok && cur == sess && sess.hasExited() {
		delete(a.sessions, sess.threadID)
		a.cfg.Metrics.SetProcesses(adapters.KindClaudeCode, a.countReadyLocked())
	}
	a.mu.Unlock()
}

// Steer sends a mid-turn user steering JSON line onto Claude Code's stdin (Master Plan C5.2).
// Sender identity is NEVER included (Dev Plan §0.2 item 5).
func (a *Adapter) Steer(_ context.Context, h adapters.TurnHandle, text string) error {
	if strings.TrimSpace(text) == "" {
		return adapters.NewError(adapters.ErrInvalidArgument, connect.CodeInvalidArgument, "",
			"steer text is required", nil)
	}
	turn, ok := a.lookupTurn(h.TurnID)
	if !ok {
		return adapters.NewError(adapters.ErrThreadBusyForSteer, connect.CodeFailedPrecondition,
			"thread_busy_for_steer", "no active Claude Code turn to steer", nil)
	}
	msg := map[string]any{
		"type": "user",
		"message": map[string]any{
			"role":    "user",
			"content": text,
		},
	}
	if err := turn.session.writeStdinJSON(msg); err != nil {
		return adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable, "backend_down",
			"failed to deliver steer message to Claude Code", err)
	}
	return nil
}

// Interrupt stops a running Claude Code turn via bidirectional control_request `interrupt`
// plus process-group SIGINT, falling back to full process-group kill after KillGrace (C5.2).
func (a *Adapter) Interrupt(_ context.Context, h adapters.TurnHandle) error {
	turn, ok := a.lookupTurn(h.TurnID)
	if !ok {
		return adapters.NewError(adapters.ErrTurnNotFound, connect.CodeNotFound, "",
			"active Claude Code turn not found", nil)
	}
	turn.interrupted.Store(true)

	// 1. Send bidirectional stream-json interrupt control request.
	_ = turn.session.writeStdinJSON(map[string]any{
		"type":       "control_request",
		"request_id": "int_" + ulid.Make().String(),
		"request": map[string]any{
			"subtype": "interrupt",
		},
	})
	// 2. Deliver SIGINT to the process group.
	if turn.session.proc != nil {
		_ = turn.session.proc.Interrupt()
	}

	// 3. Fallback: kill process group if the turn does not emit a terminal event within KillGrace.
	go func() {
		timer := time.NewTimer(a.cfg.KillGrace)
		defer timer.Stop()
		select {
		case <-turn.doneCh:
			return
		case <-timer.C:
			if turn.session.proc != nil {
				_ = turn.session.proc.Kill(context.Background())
			}
			turn.cancel()
		}
	}()
	return nil
}

// Events returns the ordered read-only AdapterEvent channel for an active (or recently completed) turn handle.
func (a *Adapter) Events(h adapters.TurnHandle) <-chan adapters.AdapterEvent {
	a.mu.Lock()
	defer a.mu.Unlock()
	if turn, ok := a.turns[h.TurnID]; ok {
		return turn.events
	}
	if ch, ok := a.recentEvents[h.TurnID]; ok {
		return ch
	}
	ch := make(chan adapters.AdapterEvent)
	close(ch)
	return ch
}

func (a *Adapter) rememberRecentEventsLocked(turnID string, ch <-chan adapters.AdapterEvent) {
	const maxRecent = 64
	if _, exists := a.recentEvents[turnID]; !exists {
		a.recentOrder = append(a.recentOrder, turnID)
	}
	a.recentEvents[turnID] = ch
	for len(a.recentOrder) > maxRecent {
		oldest := a.recentOrder[0]
		a.recentOrder = a.recentOrder[1:]
		delete(a.recentEvents, oldest)
	}
}

// Hibernate stops the Claude Code process group while preserving its resumable session_id
// for `--resume <session_id>` on the next turn (Master Plan C5, C5.2).
// Refuses while the session has a running turn (Master Plan C5: Hibernate never kills active turns).
func (a *Adapter) Hibernate(ctx context.Context, ref adapters.SessionRef) error {
	threadID := strings.TrimSpace(ref.ThreadID)
	if threadID == "" {
		return nil
	}
	a.mu.Lock()
	sess, ok := a.sessions[threadID]
	if !ok || sess.state != sessReady {
		if ref.ID != "" {
			a.knownSessionIDs[threadID] = ref.ID
		}
		a.mu.Unlock()
		return nil
	}
	if sess.activeTurn != nil {
		a.mu.Unlock()
		return adapters.NewError(adapters.ErrThreadBusyForSteer, connect.CodeFailedPrecondition,
			"thread_busy_for_steer", "cannot hibernate Claude Code session while a turn is running", nil)
	}
	sess.state = sessStopping
	if sess.sessionID != "" {
		a.knownSessionIDs[threadID] = sess.sessionID
	} else if ref.ID != "" {
		a.knownSessionIDs[threadID] = ref.ID
	}
	a.mu.Unlock()

	a.stopSession(ctx, sess, "hibernate")
	return nil
}

// Close terminates the thread's Claude Code process group (interrupting any active turn)
// and clears its saved session metadata.
func (a *Adapter) Close(ctx context.Context, ref adapters.SessionRef) error {
	threadID := strings.TrimSpace(ref.ThreadID)
	if threadID == "" {
		return nil
	}
	a.mu.Lock()
	delete(a.knownSessionIDs, threadID)
	delete(a.savedSpecs, threadID)
	sess, ok := a.sessions[threadID]
	if !ok {
		a.mu.Unlock()
		return nil
	}
	if sess.activeTurn != nil {
		sess.activeTurn.interrupted.Store(true)
		sess.activeTurn.cancel()
	}
	if sess.state == sessStopping {
		stoppedCh := sess.stoppedCh
		a.mu.Unlock()
		select {
		case <-stoppedCh:
		case <-ctx.Done():
			return ctx.Err()
		}
		return nil
	}
	sess.state = sessStopping
	a.mu.Unlock()

	a.stopSession(ctx, sess, "close")
	return nil
}

// StopIdle hibernates every idle Claude Code process idle for at least olderThan (0 stops all
// idle processes immediately, used by memory guard warn and exclusive window). Never stops busy turns.
func (a *Adapter) StopIdle(ctx context.Context, olderThan time.Duration) int {
	now := a.cfg.Now()
	var victims []*managedSession

	a.mu.Lock()
	for _, s := range a.sessions {
		if s.state != sessReady || s.activeTurn != nil {
			continue
		}
		if olderThan <= 0 || now.Sub(s.idleSince) >= olderThan {
			s.state = sessStopping
			if s.sessionID != "" {
				a.knownSessionIDs[s.threadID] = s.sessionID
			}
			victims = append(victims, s)
		}
	}
	a.mu.Unlock()

	reason := "idle"
	if olderThan <= 0 {
		reason = "memory_guard"
	}
	for _, v := range victims {
		a.stopSession(ctx, v, reason)
	}
	return len(victims)
}

// Shutdown stops the background reaper, interrupts all running turns, kills all process groups,
// and cleans up ephemeral per-turn runtime files.
func (a *Adapter) Shutdown(ctx context.Context) error {
	if a.reaperStop != nil {
		select {
		case <-a.reaperStop:
		default:
			close(a.reaperStop)
		}
		if a.reaperDone != nil {
			<-a.reaperDone
		}
	}

	var all []*managedSession
	a.mu.Lock()
	a.closed = true
	for _, s := range a.sessions {
		if s.activeTurn != nil {
			s.activeTurn.interrupted.Store(true)
			s.activeTurn.cancel()
		}
		if s.state != sessStopping {
			s.state = sessStopping
			all = append(all, s)
		}
	}
	a.mu.Unlock()

	for _, s := range all {
		a.stopSession(ctx, s, "shutdown")
	}
	a.pumpWG.Wait()
	return nil
}

func (a *Adapter) stopSession(ctx context.Context, s *managedSession, reason string) {
	if s.proc != nil {
		killCtx := ctx
		if killCtx == nil || killCtx.Err() != nil {
			var cancel context.CancelFunc
			killCtx, cancel = context.WithTimeout(context.Background(), a.cfg.KillGrace+time.Second)
			defer cancel()
		}
		if err := s.proc.Kill(killCtx); err != nil {
			a.cfg.Logger.Warn("claudecode process kill returned error",
				"thread_id", s.threadID, "reason", reason, "err", err)
		}
	}
	s.files.cleanup()

	a.mu.Lock()
	if cur, ok := a.sessions[s.threadID]; ok && cur == s {
		delete(a.sessions, s.threadID)
	}
	readyTotal := a.countReadyLocked()
	select {
	case <-s.stoppedCh:
	default:
		close(s.stoppedCh)
	}
	a.mu.Unlock()

	a.cfg.Metrics.SetProcesses(adapters.KindClaudeCode, readyTotal)
	a.cfg.Metrics.IncHibernation(adapters.KindClaudeCode, reason)
	_ = a.cfg.Audit.Record(ctx, AuditEvent{
		Action: "backend.process_stopped",
		Target: s.threadID,
		Details: map[string]any{
			"kind":       adapters.KindClaudeCode,
			"org_id":     s.orgID,
			"thread_id":  s.threadID,
			"session_id": s.sessionID,
			"reason":     reason,
		},
	})
}

func (a *Adapter) ensureOrgDirs(orgID string, creds adapters.ProviderCreds) (cfgDir, homeDir string, err error) {
	cfgDir = strings.TrimSpace(creds.ConfigDir)
	homeDir = strings.TrimSpace(creds.HomeDir)

	if cfgDir == "" {
		if strings.TrimSpace(a.cfg.ProvidersRoot) == "" {
			return "", "", adapters.NewError(adapters.ErrInvalidArgument, connect.CodeInvalidArgument, "",
				"CLAUDE_CONFIG_DIR or Config.ProvidersRoot is required", nil)
		}
		dirs, derr := providers.EnsureExecutorDir(a.cfg.ProvidersRoot, orgID, "claude")
		if derr != nil {
			return "", "", adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable, "backend_down",
				"failed to create per-org Claude directory", derr)
		}
		cfgDir = dirs.ConfigDir
		if homeDir == "" {
			homeDir = dirs.HomeDir
		}
	} else {
		if homeDir == "" {
			homeDir = filepath.Join(cfgDir, "home")
		}
		for _, d := range []string{cfgDir, homeDir} {
			if mkErr := os.MkdirAll(d, 0o700); mkErr != nil {
				return "", "", adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable, "backend_down",
					"failed to create Claude directory", mkErr)
			}
			if chErr := os.Chmod(d, 0o700); chErr != nil {
				return "", "", adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable, "backend_down",
					"failed to chmod 0700 Claude directory", chErr)
			}
		}
	}
	return cfgDir, homeDir, nil
}

func (a *Adapter) writeTurnFiles(fileKey string, spec adapters.SessionSpec) (turnFiles, error) {
	mcpURL := firstNonEmpty(spec.MCPURL, a.cfg.MCPURL)
	sysPrompt := strings.TrimSpace(spec.SystemPrompt)
	if mcpURL == "" && sysPrompt == "" {
		return turnFiles{}, nil
	}

	runBase := strings.TrimSpace(a.cfg.RunDir)
	if runBase == "" {
		if strings.TrimSpace(a.cfg.ProvidersRoot) != "" {
			runBase = filepath.Join(filepath.Dir(a.cfg.ProvidersRoot), "run", "turns")
		} else if strings.TrimSpace(spec.ProviderAccount.ConfigDir) != "" {
			runBase = filepath.Join(spec.ProviderAccount.ConfigDir, "run-turns")
		} else {
			runBase = filepath.Join(os.TempDir(), "guildhall-claude-turns")
		}
	}

	turnDir := filepath.Join(runBase, sanitizePathSegment(fileKey))
	if err := os.MkdirAll(turnDir, 0o700); err != nil {
		return turnFiles{}, err
	}
	_ = os.Chmod(turnDir, 0o700)

	out := turnFiles{dir: turnDir}
	if mcpURL != "" {
		headers := map[string]string{}
		if !spec.MCPToken.IsEmpty() {
			headers["Authorization"] = "Bearer " + spec.MCPToken.Value()
		}
		cfgObj := map[string]any{
			"mcpServers": map[string]any{
				"guildhall": map[string]any{
					"type":    "http",
					"url":     mcpURL,
					"headers": headers,
				},
			},
		}
		raw, err := json.MarshalIndent(cfgObj, "", "  ")
		if err != nil {
			out.cleanup()
			return turnFiles{}, err
		}
		mcpPath := filepath.Join(turnDir, "mcp.json")
		if err := writeFileAtomic0600(mcpPath, raw); err != nil {
			out.cleanup()
			return turnFiles{}, err
		}
		out.mcpConfigPath = mcpPath
	}

	if sysPrompt != "" {
		promptPath := filepath.Join(turnDir, "system-prompt.md")
		if err := writeFileAtomic0600(promptPath, []byte(sysPrompt)); err != nil {
			out.cleanup()
			return turnFiles{}, err
		}
		out.systemPromptPath = promptPath
	}
	return out, nil
}

func (a *Adapter) buildProcessEnv(cfgDir, homeDir string, spec adapters.SessionSpec) map[string]string {
	env := make(map[string]string, 16)
	for k, v := range spec.ProviderAccount.Env {
		env[k] = v
	}
	for k, v := range spec.Env {
		env[k] = v
	}

	// Enforce per-org config dir and dedicated mode-0700 HOME (Master Plan 10.4, Dev Plan §16.6).
	env["CLAUDE_CONFIG_DIR"] = cfgDir
	env["HOME"] = homeDir
	env["XDG_CONFIG_HOME"] = filepath.Join(homeDir, ".config")
	env["XDG_CACHE_HOME"] = filepath.Join(homeDir, ".cache")

	// Enforce shim-first PATH (Master Plan 3.5, 12.2, C5).
	env["PATH"] = buildShimFirstPATH(a.cfg.ShimsDir, env["PATH"], a.cfg.BasePATH)

	// Raise Claude Code bash timeouts to maximum so build-shim waits do not trip early (Master Plan 12.2, C5.2).
	timeoutStr := strconv.Itoa(a.cfg.BashMaxTimeoutMS)
	env["BASH_DEFAULT_TIMEOUT_MS"] = timeoutStr
	env["BASH_MAX_TIMEOUT_MS"] = timeoutStr

	// Configure loopback allowlisting proxy + NO_PROXY for loopback MCP (Master Plan 3.6, C5).
	if proxy := strings.TrimSpace(a.cfg.ProxyURL); proxy != "" {
		env["HTTP_PROXY"] = proxy
		env["HTTPS_PROXY"] = proxy
		env["http_proxy"] = proxy
		env["https_proxy"] = proxy
		env["NO_PROXY"] = "127.0.0.1,localhost"
		env["no_proxy"] = "127.0.0.1,localhost"
	}

	return env
}

func (a *Adapter) raiseStartAlert(ctx context.Context, accountID, orgID, errMsg, stderrTail string) {
	kind := "backend_start_failed"
	if looksLikeAuthFailure(errMsg + " " + stderrTail) {
		kind = "provider_login_expired"
	}
	acct := firstNonEmpty(accountID, orgID)
	_ = a.cfg.Alerts.Raise(ctx, Alert{
		Kind:      kind,
		Severity:  "warning",
		Subject:   acct,
		DedupeKey: fmt.Sprintf("backend:%s:%s", adapters.KindClaudeCode, acct),
		Detail: map[string]any{
			"kind":       adapters.KindClaudeCode,
			"org_id":     orgID,
			"account_id": accountID,
		},
	})
}

func (a *Adapter) lookupTurn(turnID string) (*activeTurn, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	t, ok := a.turns[turnID]
	return t, ok
}

func (a *Adapter) countActiveLocked() int {
	// Include sessStopping entries until proc.Kill() finishes so concurrent callers never
	// exceed Caps.ClaudeProcesses() while a victim process is still tearing down.
	return len(a.sessions)
}

func (a *Adapter) findStoppingSessionLocked() *managedSession {
	for _, s := range a.sessions {
		if s.state == sessStopping {
			return s
		}
	}
	return nil
}

func (a *Adapter) countReadyLocked() int {
	n := 0
	for _, s := range a.sessions {
		if s.state == sessReady {
			n++
		}
	}
	return n
}

func (a *Adapter) pickLRUVictimLocked() *managedSession {
	var best *managedSession
	for _, s := range a.sessions {
		if s.state != sessReady || s.activeTurn != nil {
			continue
		}
		if best == nil ||
			s.lastUsed.Before(best.lastUsed) ||
			(s.lastUsed.Equal(best.lastUsed) && s.startedAt.Before(best.startedAt)) ||
			(s.lastUsed.Equal(best.lastUsed) && s.startedAt.Equal(best.startedAt) && s.threadID < best.threadID) {
			best = s
		}
	}
	return best
}

// buildUserStdinMessage builds the Claude Code stream-json user message line.
// By construction (Dev Plan §0.2 item 5), it contains ZERO sender identity fields.
func buildUserStdinMessage(input adapters.TurnInput) map[string]any {
	var b strings.Builder
	if ctxNote := strings.TrimSpace(input.SystemContext); ctxNote != "" {
		b.WriteString("[System context]\n")
		b.WriteString(ctxNote)
		b.WriteString("\n\n")
	}
	b.WriteString(input.Text)
	if len(input.Attachments) > 0 {
		b.WriteString("\n\n[Attachments]\n")
		for _, att := range input.Attachments {
			fmt.Fprintf(&b, "- %s (%s, sha256:%s, %d bytes)\n",
				firstNonEmpty(att.Filename, "attachment"),
				firstNonEmpty(att.MimeType, "application/octet-stream"),
				att.SHA256,
				att.Size,
			)
		}
	}
	return map[string]any{
		"type": "user",
		"message": map[string]any{
			"role":    "user",
			"content": b.String(),
		},
	}
}

func buildShimFirstPATH(shimsDir, existingPATH, basePATH string) string {
	shimsDir = strings.TrimSpace(shimsDir)
	tail := strings.TrimSpace(existingPATH)
	if tail == "" {
		tail = strings.TrimSpace(basePATH)
	}
	if shimsDir == "" {
		return tail
	}
	parts := strings.Split(tail, string(os.PathListSeparator))
	filtered := make([]string, 0, len(parts)+1)
	filtered = append(filtered, shimsDir)
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" || p == shimsDir {
			continue
		}
		if !slices.Contains(filtered, p) {
			filtered = append(filtered, p)
		}
	}
	return strings.Join(filtered, string(os.PathListSeparator))
}

func combineSecrets(credSecrets *secrets.Secrets, mcpToken secrets.Secret) *secrets.Secrets {
	bag := secrets.NewSecrets(nil)
	if credSecrets != nil {
		for _, k := range credSecrets.Keys() {
			if sec, ok := credSecrets.Get(k); ok {
				bag.SetSecret(k, sec)
				sec.Zero()
			}
		}
	}
	if !mcpToken.IsEmpty() {
		bag.SetSecret("GUILDHALL_TURN_TOKEN", mcpToken)
	}
	return bag
}

func scrubAll(text string, mcpToken secrets.Secret, credSecrets *secrets.Secrets) string {
	out := secrets.ScrubString(text, mcpToken)
	if credSecrets != nil {
		out = credSecrets.Scrub(out)
	}
	return out
}

func tokenFingerprint(tok secrets.Secret) string {
	if tok.IsEmpty() {
		return ""
	}
	// Non-reversible short length+fnv64 fingerprint strictly for in-memory rotation detection (never logged).
	var h uint64 = 14695981039346656037
	b := tok.Bytes()
	defer secrets.ZeroBytes(b)
	for _, c := range b {
		h ^= uint64(c)
		h *= 1099511628211
	}
	return fmt.Sprintf("%d:%x", len(b), h)
}

func readBoundedLine(r *bufio.Reader, limit int) ([]byte, error) {
	var buf bytes.Buffer
	for {
		chunk, isPrefix, err := r.ReadLine()
		if len(chunk) > 0 {
			remaining := limit - buf.Len()
			if remaining > 0 {
				if len(chunk) > remaining {
					buf.Write(chunk[:remaining])
				} else {
					buf.Write(chunk)
				}
			}
		}
		if err != nil {
			return buf.Bytes(), err
		}
		if !isPrefix {
			return buf.Bytes(), nil
		}
	}
}

func validateSegment(field, val string) error {
	if val == "" || len(val) > 128 || val == "." || val == ".." {
		return adapters.NewError(adapters.ErrInvalidArgument, connect.CodeInvalidArgument, "",
			fmt.Sprintf("%s is invalid", field), nil)
	}
	for i := 0; i < len(val); i++ {
		c := val[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_'
		if !ok {
			return adapters.NewError(adapters.ErrInvalidArgument, connect.CodeInvalidArgument, "",
				fmt.Sprintf("%s contains disallowed character", field), nil)
		}
	}
	return nil
}

func sanitizePathSegment(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	res := strings.Trim(b.String(), "_")
	if res == "" {
		return "turn"
	}
	return res
}

func looksLikeAuthFailure(s string) bool {
	l := strings.ToLower(s)
	return strings.Contains(l, "unauthorized") ||
		strings.Contains(l, "invalid api key") ||
		strings.Contains(l, "invalid_api_key") ||
		strings.Contains(l, "oauth") && strings.Contains(l, "expired") ||
		strings.Contains(l, "login expired") ||
		strings.Contains(l, "authentication failed")
}

func looksLikeRateLimit(s string) bool {
	l := strings.ToLower(s)
	return strings.Contains(l, "rate limit") ||
		strings.Contains(l, "rate_limit") ||
		strings.Contains(l, "429") ||
		strings.Contains(l, "quota exceeded")
}

type cappedBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func newCappedBuffer(max int) *cappedBuffer {
	return &cappedBuffer{max: max}
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	if len(b.buf) > b.max {
		b.buf = append([]byte(nil), b.buf[len(b.buf)-b.max:]...)
	}
	return len(p), nil
}

func (b *cappedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}
