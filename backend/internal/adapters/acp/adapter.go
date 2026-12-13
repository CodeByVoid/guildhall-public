package acp

import (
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

	maxStderrBytes            = 4096
	unmappedLogFloodThreshold = 100 // Master Plan C5: sample unmapped logs above 100/turn
	unmappedLogSampleEvery    = 50
	defaultRPCTimeout         = 30 * time.Second
	defaultReaperInterval     = 30 * time.Second
	acpProtocolVersion        = 1
)

// Config configures the generic ACP stdio adapter (Master Plan C5, C5.4, Part 21.5, WP-303).
// All live process caps (1 lean / 2 standard / 3 plus) and idle stops (2 / 5 / 10 min)
// are read strictly from Caps (limits.Caps).
type Config struct {
	Caps limits.Caps

	// Agent identifies the concrete ACP agent (binary, args, Q22 terms requirement, Needs16GB flag).
	Agent AgentProfile

	// ProvidersRoot is the parent directory for per-org `$GH/providers/<org>/acp` directories.
	// Optional when SessionSpec.ProviderAccount.ConfigDir is provided by callers.
	ProvidersRoot string
	// SecretsDir is an optional path to `$GH/secrets` added to permission deny rules.
	SecretsDir string

	ShimsDir string
	BasePATH string
	ProxyURL string
	MCPURL   string
	Binary   string
	Args     []string

	Launcher    ProcessLauncher
	Permissions PermissionPolicy
	TermsGate   TermsCheckGate

	// SharedSlot optionally coordinates the lean shared 2nd executor slot with Codex directly at
	// the adapter layer when not already driven by turns.Scheduler (V6-13).
	SharedSlot *SharedExecutorSlotPool
	// OnSlotWait is invoked when a turn waits on SharedSlot with `turn.wait.agentSlot`.
	OnSlotWait func(threadID, turnID string, notice WaitNotice)

	EventBuffer    int
	KillGrace      time.Duration
	RPCTimeout     time.Duration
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
	if strings.TrimSpace(c.Agent.Binary) == "" {
		if strings.TrimSpace(c.Binary) != "" {
			c.Agent.Binary = strings.TrimSpace(c.Binary)
		} else {
			c.Agent.Binary = "acp"
		}
	}
	if len(c.Agent.Args) == 0 && len(c.Args) > 0 {
		c.Agent.Args = append([]string(nil), c.Args...)
	}
	if c.Agent.Name == "" {
		c.Agent.Name = filepath.Base(c.Agent.Binary)
	}
	if c.EventBuffer <= 0 {
		c.EventBuffer = adapters.DefaultEventBuffer
	}
	if c.KillGrace <= 0 {
		c.KillGrace = adapters.DefaultKillGrace
	}
	if c.RPCTimeout <= 0 {
		c.RPCTimeout = defaultRPCTimeout
	}
	if c.ReaperInterval <= 0 {
		c.ReaperInterval = defaultReaperInterval
	}
	if c.Launcher == nil {
		c.Launcher = &ExecLauncher{
			Binary:    c.Agent.Binary,
			Args:      append([]string(nil), c.Agent.Args...),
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

// SessionSnapshot is a read-only point-in-time view of one live session-scoped ACP subprocess.
type SessionSnapshot struct {
	ThreadID  string
	SessionID string
	OrgID     string
	PID       int
	State     string
	HasTurn   bool
	StartedAt time.Time
	LastUsed  time.Time
	IdleSince time.Time
}

type activeTurn struct {
	turnID      string
	threadID    string
	sessionID   string
	projectID   string
	orgID       string
	workDir     string
	accountID   string
	model       string
	mcpToken    secrets.Secret
	credSecrets *secrets.Secrets
	session     *managedSession
	mapper      *TurnMapper
	lease       *SlotLease

	events      chan adapters.AdapterEvent
	interrupted atomic.Bool
	cancel      context.CancelFunc

	mu            sync.RWMutex
	closed        bool
	unmappedCount int
	stopping      chan struct{}
	stopOnce      sync.Once
	doneCh        chan struct{}
}

func (t *activeTurn) emitBlocking(ev adapters.AdapterEvent) bool {
	t.mu.RLock()
	if t.closed {
		t.mu.RUnlock()
		return false
	}
	select {
	case t.events <- ev:
		t.mu.RUnlock()
		return true
	case <-t.stopping:
		t.mu.RUnlock()
		return false
	}
}

func (t *activeTurn) finish(terminalEvs ...adapters.AdapterEvent) bool {
	t.stopOnce.Do(func() {
		close(t.stopping)
	})
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return false
	}
	for _, ev := range terminalEvs {
		select {
		case t.events <- ev:
		default:
		}
	}
	t.closed = true
	close(t.events)
	close(t.doneCh)
	t.mu.Unlock()
	return true
}

type managedSession struct {
	threadID    string
	orgID       string
	spec        adapters.SessionSpec
	sessionID   string
	loadCapable bool
	state       sessState
	proc        Process
	rpc         *RPCClient
	stderr      *cappedBuffer
	adapter     *Adapter

	readyCh   chan struct{}
	stoppedCh chan struct{}
	startErr  error

	activeTurn *activeTurn
	startedAt  time.Time
	lastUsed   time.Time
	idleSince  time.Time
}

func (s *managedSession) ref() adapters.SessionRef {
	return adapters.SessionRef{
		ID:                s.sessionID,
		ThreadID:          s.threadID,
		OrgID:             s.orgID,
		Profile:           firstNonEmpty(s.spec.Profile, s.spec.Role, "executor"),
		ProcessKey:        "acp:" + s.threadID,
		ProviderAccountID: s.spec.ProviderAccount.AccountID,
		Model:             s.spec.Model,
		Effort:            s.spec.Effort,
	}
}

// Adapter implements adapters.Adapter for generic ACP agents over stdio JSON-RPC 2.0
// (Master Plan Part 20 C5 & C5.4, Part 21.5, Part 10.5 Q22, Dev Plan §3.4, WP-303).
type Adapter struct {
	cfg Config

	mu              sync.Mutex
	sessions        map[string]*managedSession // threadID -> live process session
	knownSessionIDs map[string]string          // threadID -> ACP sessionId preserved across Hibernate
	savedSpecs      map[string]adapters.SessionSpec
	turns           map[string]*activeTurn // turnID -> activeTurn
	recentEvents    map[string]<-chan adapters.AdapterEvent
	recentOrder     []string
	closed          bool
	turnWG          sync.WaitGroup

	reaperOnce sync.Once
	reaperStop chan struct{}
	reaperDone chan struct{}
}

var _ adapters.Adapter = (*Adapter)(nil)

// NewAdapter creates a generic ACP stdio Adapter bounded strictly by cfg.Caps.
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

// Kind returns "acp" (Master Plan C5).
func (a *Adapter) Kind() string { return adapters.KindACP }

// Capabilities reports ACP runtime capabilities (Master Plan C5.4: Steer is false, Resume is true).
func (a *Adapter) Capabilities() adapters.Caps {
	return adapters.Caps{
		Steer:          false,
		Resume:         true,
		RunsPerProcess: 1,
		ProcessScope:   adapters.ProcessScopeSession,
	}
}

// Caps returns the immutable limits.Caps backing this adapter.
func (a *Adapter) Caps() limits.Caps { return a.cfg.Caps }

// AgentProfile returns the configured ACP agent profile.
func (a *Adapter) AgentProfile() AgentProfile { return a.cfg.Agent }

// SessionID returns the last recorded ACP sessionId for threadID (for resume tracking).
func (a *Adapter) SessionID(threadID string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if s, ok := a.sessions[threadID]; ok && s.sessionID != "" {
		return s.sessionID
	}
	return a.knownSessionIDs[threadID]
}

// LiveSessions returns a sorted point-in-time snapshot of live ACP subprocesses.
func (a *Adapter) LiveSessions() []SessionSnapshot {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]SessionSnapshot, 0, len(a.sessions))
	for _, s := range a.sessions {
		pid := 0
		if s.proc != nil {
			pid = s.proc.PID()
		}
		stateStr := "ready"
		switch s.state {
		case sessStarting:
			stateStr = "starting"
		case sessStopping:
			stateStr = "stopping"
		}
		out = append(out, SessionSnapshot{
			ThreadID:  s.threadID,
			SessionID: s.sessionID,
			OrgID:     s.orgID,
			PID:       pid,
			State:     stateStr,
			HasTurn:   s.activeTurn != nil,
			StartedAt: s.startedAt,
			LastUsed:  s.lastUsed,
			IdleSince: s.idleSince,
		})
	}
	slices.SortFunc(out, func(x, y SessionSnapshot) int {
		return strings.Compare(x.ThreadID, y.ThreadID)
	})
	return out
}

// StartReaper starts the background 30 s idle reaper enforcing Caps.ACPIdleStop() (2/5/10 min).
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
					idleLimit := a.cfg.Caps.ACPIdleStop()
					if idleLimit > 0 {
						a.StopIdle(context.Background(), idleLimit)
					}
				}
			}
		}()
	})
}

func (a *Adapter) checkProfileAndTermsGate(ctx context.Context, spec adapters.SessionSpec) error {
	// V6-13: ACP IS allowed on lean by default (Caps.AcpAllowed() == true, Caps.ACPProcesses() == 1).
	// Refuse only when an admin explicitly set acp_processes = 0 (Master Plan C5).
	if !a.cfg.Caps.AcpAllowed() || a.cfg.Caps.ACPProcesses() <= 0 {
		return adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable, "backend_down",
			"ACP adapter is disabled by configuration (acp_processes = 0)", nil)
	}
	// Master Plan C5.4: an ACP agent explicitly marked "Needs 16 GB" is refused on lean only.
	if a.cfg.Agent.Needs16GB && a.cfg.Caps.Name() == limits.Lean {
		return adapters.NewError(adapters.ErrProfileLimit, connect.CodeFailedPrecondition, "profile_limit",
			fmt.Sprintf("ACP agent %q requires a 16 GB (standard) or larger hub profile", a.cfg.Agent.Name), nil)
	}
	// Q22 Antigravity vendor terms check gate (Master Plan 10.5, WP-303):
	// fail closed until RecordTermsCheck passes for that provider account.
	if a.requiresTermsCheck(spec) {
		if a.cfg.TermsGate == nil {
			return adapters.NewError(ErrTermsNotAccepted, connect.CodeFailedPrecondition, ReasonTermsNotAccepted,
				"Antigravity vendor terms check gate is required before starting a session (Q22)", nil)
		}
		if err := a.cfg.TermsGate.VerifyTermsChecked(ctx, spec.ProviderAccount.AccountID); err != nil {
			return err
		}
	}
	return nil
}

func (a *Adapter) requiresTermsCheck(spec adapters.SessionSpec) bool {
	if a.cfg.Agent.RequireTermsCheck {
		return true
	}
	return IsAntigravity(a.cfg.Agent.Name, spec.ProviderAccount.Vendor, a.cfg.Agent.Binary, a.cfg.Agent.Args)
}

// EnsureSession creates or resumes a thread-scoped ACP subprocess, enforcing Caps.ACPProcesses()
// (1 lean / 2 standard / 3 plus with LRU idle eviction) and the Q22 Antigravity vendor terms gate.
// No sender identity is ever sent to the ACP agent (Dev Plan §0.2 item 5).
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

	if err := a.checkProfileAndTermsGate(ctx, spec); err != nil {
		return adapters.SessionRef{}, err
	}

	sess, err := a.ensureManagedSession(ctx, spec)
	if err != nil {
		return adapters.SessionRef{}, err
	}
	a.mu.Lock()
	ref := sess.ref()
	a.mu.Unlock()
	return ref, nil
}

func (a *Adapter) ensureManagedSession(ctx context.Context, spec adapters.SessionSpec) (*managedSession, error) {
	for {
		a.mu.Lock()
		if a.closed {
			a.mu.Unlock()
			return nil, adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable, "backend_down",
				"acp adapter is closed", nil)
		}
		a.savedSpecs[spec.ThreadID] = spec

		if existing, exists := a.sessions[spec.ThreadID]; exists {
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
				if existing.rpc != nil && !rpcClosed(existing.rpc) {
					existing.lastUsed = a.cfg.Now()
					a.mu.Unlock()
					return existing, nil
				}
				// Subprocess exited unexpectedly; clean up and respawn with resume.
				existing.state = sessStopping
				if existing.sessionID != "" {
					a.knownSessionIDs[spec.ThreadID] = existing.sessionID
				}
				a.mu.Unlock()
				a.stopSession(ctx, existing, "respawn")
				continue
			}
		}

		// Enforce Caps.ACPProcesses() (1 lean / 2 standard / 3 plus) with LRU eviction of idle sessions.
		capMax := a.cfg.Caps.ACPProcesses()
		if len(a.sessions) >= capMax {
			victim := a.pickLRUEvictionVictimLocked()
			if victim == nil {
				a.mu.Unlock()
				return nil, adapters.NewError(adapters.ErrProfileLimit, connect.CodeFailedPrecondition, "profile_limit",
					fmt.Sprintf("live ACP process cap (%d) reached and all sessions have active turns", capMax), nil)
			}
			victim.state = sessStopping
			if victim.sessionID != "" {
				a.knownSessionIDs[victim.threadID] = victim.sessionID
			}
			a.mu.Unlock()
			a.stopSession(ctx, victim, "lru_evict")
			continue
		}

		resumeID := firstNonEmpty(spec.ExistingSessionID, a.knownSessionIDs[spec.ThreadID])
		placeholder := &managedSession{
			threadID:  spec.ThreadID,
			orgID:     spec.OrgID,
			spec:      spec,
			state:     sessStarting,
			adapter:   a,
			readyCh:   make(chan struct{}),
			stoppedCh: make(chan struct{}),
			startedAt: a.cfg.Now(),
			lastUsed:  a.cfg.Now(),
			idleSince: a.cfg.Now(),
		}
		a.sessions[spec.ThreadID] = placeholder
		a.mu.Unlock()

		if err := a.startManagedSession(ctx, placeholder, resumeID); err != nil {
			a.mu.Lock()
			placeholder.startErr = err
			if cur, ok := a.sessions[spec.ThreadID]; ok && cur == placeholder {
				delete(a.sessions, spec.ThreadID)
			}
			close(placeholder.readyCh)
			close(placeholder.stoppedCh)
			a.cfg.Metrics.SetProcesses(adapters.KindACP, len(a.sessions))
			a.mu.Unlock()
			return nil, err
		}

		a.mu.Lock()
		placeholder.state = sessReady
		placeholder.lastUsed = a.cfg.Now()
		placeholder.idleSince = a.cfg.Now()
		if placeholder.sessionID != "" {
			a.knownSessionIDs[spec.ThreadID] = placeholder.sessionID
		}
		close(placeholder.readyCh)
		a.cfg.Metrics.SetProcesses(adapters.KindACP, len(a.sessions))
		a.mu.Unlock()
		return placeholder, nil
	}
}

func (a *Adapter) startManagedSession(ctx context.Context, sess *managedSession, resumeID string) error {
	startTime := a.cfg.Now()
	spec := sess.spec

	dirs, err := a.prepareOrgDirs(spec)
	if err != nil {
		a.cfg.Metrics.IncStart(adapters.KindACP, "failed")
		return err
	}

	env := a.buildProcessEnv(dirs, spec)
	secBag := cloneSecretsWithToken(spec.ProviderAccount.Secrets, spec.MCPToken)

	startSpec := ProcessStartSpec{
		ThreadID:  spec.ThreadID,
		OrgID:     spec.OrgID,
		WorkDir:   spec.WorkDir,
		ConfigDir: dirs.ConfigDir,
		HomeDir:   dirs.HomeDir,
		Binary:    a.cfg.Agent.Binary,
		Args:      append([]string(nil), a.cfg.Agent.Args...),
		Env:       env,
		Secrets:   secBag,
	}

	proc, err := a.cfg.Launcher.Start(ctx, startSpec)
	if err != nil {
		a.cfg.Metrics.IncStart(adapters.KindACP, "failed")
		a.raiseStartAlert(ctx, spec, err)
		scrubbed := scrubErr(err, spec.MCPToken, spec.ProviderAccount.Secrets)
		return adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable, "backend_down",
			"failed to start ACP process: "+scrubbed, nil)
	}

	sess.proc = proc
	sess.stderr = newCappedBuffer(maxStderrBytes)
	if proc.Stderr() != nil {
		go func(r io.ReadCloser, buf *cappedBuffer) {
			_, _ = io.Copy(buf, r)
		}(proc.Stderr(), sess.stderr)
	}

	sess.rpc = NewRPCClient(
		proc.Stdin(),
		proc.Stdout(),
		func(method string, params json.RawMessage) {
			a.handleNotification(sess, method, params)
		},
		func(reqCtx context.Context, rawID json.RawMessage, method string, params json.RawMessage) (any, *RPCError) {
			return a.handleServerRequest(reqCtx, sess, rawID, method, params)
		},
		func(readErr error) {
			a.handleProcessClosed(sess, readErr)
		},
	)

	// 1. JSON-RPC `initialize` handshake (strictly zero sender identity).
	rpcCtx, cancel := context.WithTimeout(ctx, a.cfg.RPCTimeout)
	defer cancel()

	var initResp struct {
		ProtocolVersion   int `json:"protocolVersion"`
		AgentCapabilities struct {
			LoadSession bool `json:"loadSession"`
		} `json:"agentCapabilities"`
	}
	initParams := map[string]any{
		"protocolVersion": acpProtocolVersion,
		"clientCapabilities": map[string]any{
			"fs": map[string]any{
				"readTextFile":  false,
				"writeTextFile": false,
			},
			"terminal": false,
		},
		"clientInfo": map[string]any{
			"name":    "guildhall",
			"version": "1.0.0",
		},
	}
	if err := sess.rpc.Call(rpcCtx, "initialize", initParams, &initResp); err != nil {
		_ = sess.rpc.Close()
		_ = proc.Kill(context.Background())
		a.cfg.Metrics.IncStart(adapters.KindACP, "failed")
		a.raiseStartAlert(ctx, spec, err)
		scrubbed := scrubErr(err, spec.MCPToken, spec.ProviderAccount.Secrets)
		return adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable, "backend_down",
			"ACP initialize failed: "+scrubbed, nil)
	}
	sess.loadCapable = initResp.AgentCapabilities.LoadSession

	// 2. Establish or resume ACP session (`session/load` when resuming and supported, else `session/new`).
	mcpServers := buildMCPServerList(firstNonEmpty(spec.MCPURL, a.cfg.MCPURL), spec.MCPToken)
	cwd := spec.WorkDir
	if strings.TrimSpace(cwd) == "" {
		cwd = dirs.HomeDir
	}

	var sessionID string
	if resumeID != "" && sess.loadCapable {
		var loadResp struct {
			SessionID string `json:"sessionId"`
		}
		loadParams := map[string]any{
			"sessionId":  resumeID,
			"cwd":        cwd,
			"mcpServers": mcpServers,
		}
		if err := sess.rpc.Call(rpcCtx, "session/load", loadParams, &loadResp); err == nil {
			sessionID = firstNonEmpty(loadResp.SessionID, resumeID)
		}
	}

	if sessionID == "" {
		var newResp struct {
			SessionID string `json:"sessionId"`
		}
		newParams := map[string]any{
			"cwd":        cwd,
			"mcpServers": mcpServers,
		}
		if err := sess.rpc.Call(rpcCtx, "session/new", newParams, &newResp); err != nil {
			_ = sess.rpc.Close()
			_ = proc.Kill(context.Background())
			a.cfg.Metrics.IncStart(adapters.KindACP, "failed")
			a.raiseStartAlert(ctx, spec, err)
			scrubbed := scrubErr(err, spec.MCPToken, spec.ProviderAccount.Secrets)
			return adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable, "backend_down",
				"ACP session/new failed: "+scrubbed, nil)
		}
		sessionID = firstNonEmpty(newResp.SessionID, "acp_"+ulid.Make().String())
	}

	sess.sessionID = sessionID
	a.cfg.Metrics.IncStart(adapters.KindACP, "ok")
	a.cfg.Metrics.ObserveStartDuration(a.cfg.Now().Sub(startTime))
	_ = a.cfg.Audit.Record(ctx, AuditEvent{
		Action: "backend.process_started",
		Target: "acp:" + spec.ThreadID,
		Details: map[string]any{
			"kind":       adapters.KindACP,
			"agent":      a.cfg.Agent.Name,
			"org_id":     spec.OrgID,
			"thread_id":  spec.ThreadID,
			"session_id": sessionID,
			"pid":        proc.PID(),
			"resumed":    resumeID != "" && sessionID == resumeID,
		},
	})
	return nil
}

// StartTurn sends ACP `session/prompt` and returns a TurnHandle whose Events channel streams
// mapped Guild Hall events in strict wire order until `turn.ended`.
// Sender identity is NEVER sent in prompt text, context, or tool arguments (Dev Plan §0.2 item 5).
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
			"acp adapter is closed", nil)
	}
	savedSpec := a.savedSpecs[threadID]
	a.mu.Unlock()

	if savedSpec.ThreadID == "" {
		savedSpec = adapters.SessionSpec{
			ThreadID:          threadID,
			OrgID:             ref.OrgID,
			Model:             firstNonEmpty(input.Model, ref.Model),
			Effort:            firstNonEmpty(input.Effort, ref.Effort),
			ExistingSessionID: ref.ID,
			ProviderAccount: adapters.ProviderCreds{
				AccountID: ref.ProviderAccountID,
				OrgID:     ref.OrgID,
			},
		}
	}
	if !input.MCPToken.IsEmpty() {
		savedSpec.MCPToken = input.MCPToken
	}
	if strings.TrimSpace(input.MCPURL) != "" {
		savedSpec.MCPURL = input.MCPURL
	}

	// Re-enforce profile caps and Q22 Antigravity terms gate before acquiring slots or spawning.
	if err := a.checkProfileAndTermsGate(ctx, savedSpec); err != nil {
		return adapters.TurnHandle{}, err
	}

	// V6-13 lean shared 2nd executor slot acquisition (when configured directly on the adapter).
	var lease *SlotLease
	if a.cfg.SharedSlot != nil {
		var err error
		lease, err = a.cfg.SharedSlot.Acquire(ctx, adapters.KindACP, func(notice WaitNotice) {
			if a.cfg.OnSlotWait != nil {
				a.cfg.OnSlotWait(threadID, turnID, notice)
			}
		})
		if err != nil {
			return adapters.TurnHandle{}, err
		}
	}

	sess, err := a.ensureManagedSession(ctx, savedSpec)
	if err != nil {
		lease.Release()
		return adapters.TurnHandle{}, err
	}

	model := firstNonEmpty(input.Model, ref.Model, sess.spec.Model)
	accountID := firstNonEmpty(ref.ProviderAccountID, sess.spec.ProviderAccount.AccountID)
	mcpToken := input.MCPToken
	if mcpToken.IsEmpty() {
		mcpToken = sess.spec.MCPToken
	}

	a.mu.Lock()
	if sess.activeTurn != nil {
		a.mu.Unlock()
		lease.Release()
		return adapters.TurnHandle{}, adapters.NewError(adapters.ErrThreadBusyForSteer, connect.CodeFailedPrecondition,
			"thread_busy_for_steer", "ACP session already has an active turn", nil)
	}
	promptCtx, promptCancel := context.WithCancel(context.Background())
	turn := &activeTurn{
		turnID:      turnID,
		threadID:    threadID,
		sessionID:   sess.sessionID,
		projectID:   sess.spec.ProjectID,
		orgID:       sess.orgID,
		workDir:     sess.spec.WorkDir,
		accountID:   accountID,
		model:       model,
		mcpToken:    mcpToken,
		credSecrets: sess.spec.ProviderAccount.Secrets,
		session:     sess,
		mapper:      NewTurnMapper(turnID, accountID, model, mcpToken, sess.spec.ProviderAccount.Secrets),
		lease:       lease,
		events:      make(chan adapters.AdapterEvent, a.cfg.EventBuffer),
		cancel:      promptCancel,
		stopping:    make(chan struct{}),
		doneCh:      make(chan struct{}),
	}
	sess.activeTurn = turn
	sess.lastUsed = a.cfg.Now()
	a.turns[turnID] = turn
	updatedRef := sess.ref()
	a.mu.Unlock()

	promptText := buildPromptText(input.Text, input.SystemContext)
	promptParams := map[string]any{
		"sessionId": sess.sessionID,
		"prompt": []map[string]any{
			{
				"type": "text",
				"text": promptText,
			},
		},
	}

	a.turnWG.Add(1)
	go a.runPrompt(promptCtx, sess, turn, promptParams)

	return adapters.TurnHandle{
		TurnID:  turnID,
		RunID:   turnID,
		Session: updatedRef,
	}, nil
}

func (a *Adapter) runPrompt(ctx context.Context, sess *managedSession, turn *activeTurn, params map[string]any) {
	defer a.turnWG.Done()
	defer a.cleanupFinishedTurn(sess, turn)

	var resp struct {
		StopReason string `json:"stopReason"`
		Usage      *struct {
			TokensIn     int64  `json:"tokensIn"`
			TokensOut    int64  `json:"tokensOut"`
			InputTokens  int64  `json:"inputTokens"`
			OutputTokens int64  `json:"outputTokens"`
			CostMicro    int64  `json:"costMicro"`
			Model        string `json:"model"`
		} `json:"usage"`
	}

	err := sess.rpc.Call(ctx, "session/prompt", params, &resp)
	if err != nil {
		// If the turn was already closed (e.g. via Interrupt fallback or process exit), stop here.
		if turn.interrupted.Load() {
			finalEvs := turn.mapper.FinalizePrompt("cancelled", nil, "")
			a.recordMappedMetrics(finalEvs)
			a.cleanupFinishedTurn(sess, turn)
			turn.finish(finalEvs...)
			return
		}

		var rpcErr *RPCError
		if errors.As(err, &rpcErr) {
			endReason := classifyACPError("", rpcErr.Message)
			finalEvs := turn.mapper.FinalizePrompt(endReason, nil, rpcErr.Message)
			a.recordMappedMetrics(finalEvs)
			a.cleanupFinishedTurn(sess, turn)
			turn.finish(finalEvs...)
			return
		}

		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			_ = sess.rpc.Notify("session/cancel", map[string]any{"sessionId": sess.sessionID})
			finalEvs := turn.mapper.FinalizePrompt("cancelled", nil, "")
			a.recordMappedMetrics(finalEvs)
			a.cleanupFinishedTurn(sess, turn)
			turn.finish(finalEvs...)
			return
		}

		errSummary := scrubErr(err, turn.mcpToken, turn.credSecrets)
		if sess.stderr != nil {
			if tail := strings.TrimSpace(sess.stderr.String()); tail != "" {
				errSummary += " | stderr: " + scrubString(tail, turn.mcpToken, turn.credSecrets)
			}
		}
		term := adapters.AdapterEvent{
			Kind: "turn.ended",
			Payload: &v1.TurnPayload{
				Turn: &v1.Turn{
					Id:        turn.turnID,
					State:     v1.TurnState_TURN_STATE_FAILED,
					EndReason: "backend_exited",
				},
			},
			Outcome: &adapters.TurnOutcome{
				State:        "failed",
				EndReason:    "backend_exited",
				ErrorMessage: errSummary,
			},
			RawBackendEvent: "acp.eof",
		}
		a.cfg.Metrics.IncEvent(adapters.KindACP, true)
		a.cleanupFinishedTurn(sess, turn)
		turn.finish(term)
		return
	}

	var promptUsage *adapters.Usage
	if resp.Usage != nil {
		inTok := resp.Usage.TokensIn
		if inTok == 0 {
			inTok = resp.Usage.InputTokens
		}
		outTok := resp.Usage.TokensOut
		if outTok == 0 {
			outTok = resp.Usage.OutputTokens
		}
		promptUsage = &adapters.Usage{
			TokensIn:  inTok,
			TokensOut: outTok,
			CostMicro: resp.Usage.CostMicro,
			AccountID: turn.accountID,
			Model:     firstNonEmpty(resp.Usage.Model, turn.model),
		}
	}

	stopReason := firstNonEmpty(resp.StopReason, "end_turn")
	if turn.interrupted.Load() && stopReason == "end_turn" {
		stopReason = "cancelled"
	}
	finalEvs := turn.mapper.FinalizePrompt(stopReason, promptUsage, "")
	a.recordMappedMetrics(finalEvs)
	a.cleanupFinishedTurn(sess, turn)
	turn.finish(finalEvs...)
}

func (a *Adapter) recordMappedMetrics(evs []adapters.AdapterEvent) {
	for _, ev := range evs {
		a.cfg.Metrics.IncEvent(adapters.KindACP, ev.Kind != adapters.EventKindUnmapped)
	}
}

func (a *Adapter) cleanupFinishedTurn(sess *managedSession, turn *activeTurn) {
	if turn.cancel != nil {
		turn.cancel()
	}
	a.mu.Lock()
	if sess.activeTurn == turn {
		sess.activeTurn = nil
		sess.idleSince = a.cfg.Now()
		sess.lastUsed = a.cfg.Now()
	}
	delete(a.turns, turn.turnID)
	a.rememberRecentEventsLocked(turn.turnID, turn.events)
	a.mu.Unlock()

	if turn.lease != nil {
		turn.lease.Release()
	}
}

func (a *Adapter) rememberRecentEventsLocked(turnID string, ch <-chan adapters.AdapterEvent) {
	const maxRecent = 64
	if _, exists := a.recentEvents[turnID]; !exists {
		a.recentOrder = append(a.recentOrder, turnID)
	}
	a.recentEvents[turnID] = ch
	for len(a.recentOrder) > maxRecent {
		old := a.recentOrder[0]
		a.recentOrder = a.recentOrder[1:]
		delete(a.recentEvents, old)
	}
}

func (a *Adapter) handleNotification(sess *managedSession, method string, params json.RawMessage) {
	a.mu.Lock()
	turn := sess.activeTurn
	a.mu.Unlock()
	if turn == nil {
		return
	}

	mapped := turn.mapper.MapNotification(method, params)
	if mapped.MappedControl {
		a.cfg.Metrics.IncEvent(adapters.KindACP, true)
		return
	}

	for _, ev := range mapped.Events {
		if ev.Kind == adapters.EventKindUnmapped {
			a.cfg.Metrics.IncEvent(adapters.KindACP, false)
			turn.mu.Lock()
			turn.unmappedCount++
			cnt := turn.unmappedCount
			turn.mu.Unlock()
			if cnt <= unmappedLogFloodThreshold || cnt%unmappedLogSampleEvery == 0 {
				a.cfg.Logger.Warn("unmapped acp notification",
					"turn_id", turn.turnID,
					"backend_event", ev.RawBackendEvent,
					"unmapped_count", cnt,
				)
			}
		} else {
			a.cfg.Metrics.IncEvent(adapters.KindACP, true)
		}
		turn.emitBlocking(ev)
	}
}

func (a *Adapter) handleServerRequest(ctx context.Context, sess *managedSession, rawID json.RawMessage, method string, params json.RawMessage) (any, *RPCError) {
	if strings.TrimSpace(method) != "session/request_permission" {
		return nil, &RPCError{Code: -32601, Message: "method not handled by guildhall acp client: " + method}
	}

	a.mu.Lock()
	turn := sess.activeTurn
	spec := sess.spec
	a.mu.Unlock()

	req := parsePermissionRequest(strings.Trim(string(rawID), `"`), sess, turn, spec, params)
	var mcpToken secrets.Secret
	if turn != nil {
		mcpToken = turn.mcpToken
	} else {
		mcpToken = spec.MCPToken
	}

	dec, evalErr := a.cfg.Permissions.Evaluate(ctx, mcpToken, req)
	dec = finalizeDecision(req.Options, dec)
	if evalErr != nil && dec.Reason == "" {
		dec.Reason = "permission policy error"
	}

	permLabel := "denied"
	if dec.Allowed {
		permLabel = "allowed"
	}
	summary := "permission: " + permLabel
	if dec.Reason != "" {
		summary += " (" + dec.Reason + ")"
	}

	if turn != nil {
		a.cfg.Metrics.IncEvent(adapters.KindACP, true)
		turn.emitBlocking(adapters.AdapterEvent{
			Kind: "agent.tool.updated",
			Payload: &v1.AgentTool{
				TurnId:        turn.turnID,
				CallId:        firstNonEmpty(req.ToolCallID, req.RequestID),
				Tool:          firstNonEmpty(req.ToolName, req.Kind, "tool"),
				Title:         firstNonEmpty(req.Title, req.ToolName, req.Kind, "permission"),
				OutputSummary: truncateUTF8(summary, maxToolSummaryBytes),
				State:         ternary(dec.Allowed, "running", "failed"),
			},
			WriteIntent:     IsWriteIntentTool(req.Kind, req.ToolName),
			RawBackendEvent: "session/request_permission",
		})
	}

	// Redacted tool.call audit record (Master Plan C5: name, target path or command head; arguments redacted; zero secrets).
	_ = a.cfg.Audit.Record(ctx, AuditEvent{
		Action: "tool.call",
		Target: firstNonEmpty(req.ThreadID, sess.threadID),
		Details: map[string]any{
			"kind":          adapters.KindACP,
			"agent":         a.cfg.Agent.Name,
			"turn_id":       req.TurnID,
			"tool":          firstNonEmpty(req.ToolName, req.Kind),
			"permission":    permLabel,
			"reason":        dec.Reason,
			"routed_to_mcp": dec.RoutedToMCP,
			"paths_count":   len(req.Paths),
		},
	})

	return buildPermissionRPCResult(dec), nil
}

func parsePermissionRequest(reqID string, sess *managedSession, turn *activeTurn, spec adapters.SessionSpec, params json.RawMessage) PermissionRequest {
	var p struct {
		SessionID string `json:"sessionId"`
		ToolCall  struct {
			ToolCallID string         `json:"toolCallId"`
			Title      string         `json:"title"`
			Kind       string         `json:"kind"`
			Tool       string         `json:"tool"`
			RawInput   map[string]any `json:"rawInput"`
			Locations  []acpLocation  `json:"locations"`
		} `json:"toolCall"`
		Options []PermissionOption `json:"options"`
	}
	_ = json.Unmarshal(params, &p)

	req := PermissionRequest{
		RequestID:  reqID,
		ThreadID:   sess.threadID,
		SessionID:  firstNonEmpty(p.SessionID, sess.sessionID),
		ProjectID:  spec.ProjectID,
		OrgID:      sess.orgID,
		WorkDir:    spec.WorkDir,
		ToolCallID: p.ToolCall.ToolCallID,
		ToolName:   firstNonEmpty(p.ToolCall.Tool, p.ToolCall.Kind, p.ToolCall.Title),
		Title:      p.ToolCall.Title,
		Kind:       strings.ToLower(strings.TrimSpace(p.ToolCall.Kind)),
		RawInput:   p.ToolCall.RawInput,
		Paths:      extractLocationPaths(p.ToolCall.Locations, p.ToolCall.RawInput),
		Options:    p.Options,
	}
	if turn != nil {
		req.TurnID = turn.turnID
		if turn.workDir != "" {
			req.WorkDir = turn.workDir
		}
		if turn.projectID != "" {
			req.ProjectID = turn.projectID
		}
	}
	if p.ToolCall.RawInput != nil {
		for _, k := range []string{"command", "cmd"} {
			if s, ok := p.ToolCall.RawInput[k].(string); ok && strings.TrimSpace(s) != "" {
				req.Command = strings.TrimSpace(s)
				break
			}
		}
		for _, k := range []string{"cwd", "workdir", "working_directory"} {
			if s, ok := p.ToolCall.RawInput[k].(string); ok && strings.TrimSpace(s) != "" {
				req.Cwd = strings.TrimSpace(s)
				break
			}
		}
	}
	if req.Kind == "" && req.Command != "" {
		req.Kind = "execute"
	}
	return req
}

func (a *Adapter) handleProcessClosed(sess *managedSession, readErr error) {
	a.mu.Lock()
	turn := sess.activeTurn
	if sess.sessionID != "" {
		a.knownSessionIDs[sess.threadID] = sess.sessionID
	}
	if cur, ok := a.sessions[sess.threadID]; ok && cur == sess && sess.state == sessReady {
		delete(a.sessions, sess.threadID)
		a.cfg.Metrics.SetProcesses(adapters.KindACP, len(a.sessions))
	}
	a.mu.Unlock()

	if turn != nil {
		if turn.interrupted.Load() {
			finalEvs := turn.mapper.FinalizePrompt("cancelled", nil, "")
			a.recordMappedMetrics(finalEvs)
			turn.finish(finalEvs...)
			return
		}
		errMsg := "ACP process exited unexpectedly"
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			errMsg = scrubErr(readErr, turn.mcpToken, turn.credSecrets)
		}
		if sess.stderr != nil {
			if tail := strings.TrimSpace(sess.stderr.String()); tail != "" {
				errMsg += " | stderr: " + scrubString(tail, turn.mcpToken, turn.credSecrets)
			}
		}
		a.cfg.Metrics.IncEvent(adapters.KindACP, true)
		turn.finish(adapters.AdapterEvent{
			Kind: "turn.ended",
			Payload: &v1.TurnPayload{
				Turn: &v1.Turn{
					Id:        turn.turnID,
					State:     v1.TurnState_TURN_STATE_FAILED,
					EndReason: "backend_exited",
				},
			},
			Outcome: &adapters.TurnOutcome{
				State:        "failed",
				EndReason:    "backend_exited",
				ErrorMessage: errMsg,
			},
			RawBackendEvent: "acp.process_exited",
		})
	}
}

// Steer always returns ErrSteerUnsupported per Master Plan C5.4 (relay queues steer messages instead).
func (a *Adapter) Steer(_ context.Context, _ adapters.TurnHandle, _ string) error {
	return adapters.NewError(adapters.ErrSteerUnsupported, connect.CodeFailedPrecondition, "thread_busy_for_steer",
		"ACP adapter does not support mid-turn steer; queue message instead", nil)
}

// Interrupt cancels an in-flight ACP turn via `session/cancel` with a KillGrace fallback.
func (a *Adapter) Interrupt(_ context.Context, h adapters.TurnHandle) error {
	a.mu.Lock()
	turn, ok := a.turns[h.TurnID]
	a.mu.Unlock()
	if !ok {
		return adapters.NewError(adapters.ErrTurnNotFound, connect.CodeNotFound, "",
			"active ACP turn not found", nil)
	}
	turn.interrupted.Store(true)
	if turn.session != nil && turn.session.rpc != nil {
		_ = turn.session.rpc.Notify("session/cancel", map[string]any{
			"sessionId": turn.sessionID,
		})
	}
	time.AfterFunc(a.cfg.KillGrace, func() {
		if turn.cancel != nil {
			turn.cancel()
		}
		finalEvs := turn.mapper.FinalizePrompt("cancelled", nil, "")
		if turn.finish(finalEvs...) {
			a.recordMappedMetrics(finalEvs)
		}
	})
	return nil
}

// Events returns the ordered AdapterEvent channel for an active or recently finished turn.
func (a *Adapter) Events(h adapters.TurnHandle) <-chan adapters.AdapterEvent {
	a.mu.Lock()
	defer a.mu.Unlock()
	if t, ok := a.turns[h.TurnID]; ok {
		return t.events
	}
	if ch, ok := a.recentEvents[h.TurnID]; ok {
		return ch
	}
	closed := make(chan adapters.AdapterEvent)
	close(closed)
	return closed
}

// Hibernate stops the thread's ACP process group while preserving its resumable sessionId so the
// next EnsureSession resumes via `session/load`. Refuses while a turn is active (Master Plan C5).
func (a *Adapter) Hibernate(ctx context.Context, ref adapters.SessionRef) error {
	threadID := strings.TrimSpace(ref.ThreadID)
	if threadID == "" {
		return nil
	}
	a.mu.Lock()
	sess, ok := a.sessions[threadID]
	if !ok {
		a.mu.Unlock()
		return nil
	}
	if sess.activeTurn != nil {
		a.mu.Unlock()
		return adapters.NewError(adapters.ErrThreadBusyForSteer, connect.CodeFailedPrecondition,
			"thread_busy_for_steer", "cannot hibernate ACP session while a turn is running", nil)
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
	if sess.sessionID != "" {
		a.knownSessionIDs[threadID] = sess.sessionID
	}
	a.mu.Unlock()

	a.stopSession(ctx, sess, "hibernate")
	return nil
}

// Close stops the thread's ACP process group and discards its stored resumable sessionId.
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

// StopIdle stops every idle ACP session (no running turn) that has been idle for at least olderThan.
// Passing olderThan == 0 stops all currently idle ACP processes (memory guard warn / exclusive window).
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

	for _, v := range victims {
		reason := "idle_stop"
		if olderThan <= 0 {
			reason = "memory_guard"
		}
		a.stopSession(ctx, v, reason)
	}
	return len(victims)
}

// Shutdown stops the idle reaper, cancels active turns, and terminates all live ACP process groups.
func (a *Adapter) Shutdown(ctx context.Context) error {
	if a.reaperStop != nil {
		select {
		case <-a.reaperStop:
		default:
			close(a.reaperStop)
		}
		<-a.reaperDone
	}

	a.mu.Lock()
	a.closed = true
	sessions := make([]*managedSession, 0, len(a.sessions))
	for _, s := range a.sessions {
		if s.state != sessStopping {
			s.state = sessStopping
			sessions = append(sessions, s)
		}
	}
	activeTurns := make([]*activeTurn, 0, len(a.turns))
	for _, t := range a.turns {
		activeTurns = append(activeTurns, t)
	}
	a.mu.Unlock()

	for _, t := range activeTurns {
		t.interrupted.Store(true)
		if t.cancel != nil {
			t.cancel()
		}
		if t.session != nil && t.session.rpc != nil {
			_ = t.session.rpc.Notify("session/cancel", map[string]any{"sessionId": t.sessionID})
		}
	}
	for _, s := range sessions {
		a.stopSession(ctx, s, "shutdown")
	}
	a.turnWG.Wait()
	return nil
}

func (a *Adapter) stopSession(ctx context.Context, sess *managedSession, reason string) {
	if ctx == nil {
		ctx = context.Background()
	}
	if sess.rpc != nil {
		_ = sess.rpc.Close()
	}
	pid := 0
	if sess.proc != nil {
		pid = sess.proc.PID()
		_ = sess.proc.Kill(ctx)
	}

	a.mu.Lock()
	if cur, ok := a.sessions[sess.threadID]; ok && cur == sess {
		delete(a.sessions, sess.threadID)
	}
	select {
	case <-sess.stoppedCh:
	default:
		close(sess.stoppedCh)
	}
	a.cfg.Metrics.SetProcesses(adapters.KindACP, len(a.sessions))
	a.mu.Unlock()

	a.cfg.Metrics.IncHibernation(adapters.KindACP, reason)
	_ = a.cfg.Audit.Record(ctx, AuditEvent{
		Action: "backend.process_stopped",
		Target: "acp:" + sess.threadID,
		Details: map[string]any{
			"kind":      adapters.KindACP,
			"agent":     a.cfg.Agent.Name,
			"org_id":    sess.orgID,
			"thread_id": sess.threadID,
			"pid":       pid,
			"reason":    reason,
		},
	})
}

func (a *Adapter) pickLRUEvictionVictimLocked() *managedSession {
	var victim *managedSession
	for _, s := range a.sessions {
		if s.state != sessReady || s.activeTurn != nil {
			continue
		}
		if victim == nil || s.lastUsed.Before(victim.lastUsed) {
			victim = s
		}
	}
	return victim
}

func (a *Adapter) prepareOrgDirs(spec adapters.SessionSpec) (providers.ExecutorDirs, error) {
	cfgDir := strings.TrimSpace(spec.ProviderAccount.ConfigDir)
	homeDir := strings.TrimSpace(spec.ProviderAccount.HomeDir)

	if cfgDir != "" {
		if homeDir == "" {
			homeDir = filepath.Join(cfgDir, "home")
		}
		for _, d := range []string{cfgDir, homeDir} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				return providers.ExecutorDirs{}, fmt.Errorf("acp: mkdir %s: %w", d, err)
			}
			if err := os.Chmod(d, 0o700); err != nil {
				return providers.ExecutorDirs{}, fmt.Errorf("acp: chmod 0700 %s: %w", d, err)
			}
		}
		return providers.ExecutorDirs{
			ConfigDir: cfgDir,
			HomeDir:   homeDir,
		}, nil
	}

	root := strings.TrimSpace(a.cfg.ProvidersRoot)
	if root == "" {
		root = filepath.Join(os.TempDir(), "guildhall-acp-providers")
	}
	return providers.EnsureExecutorDir(root, spec.OrgID, adapters.KindACP)
}

func (a *Adapter) buildProcessEnv(dirs providers.ExecutorDirs, spec adapters.SessionSpec) map[string]string {
	env := providers.BaseExecutorEnv(dirs, adapters.KindACP)
	for k, v := range spec.ProviderAccount.Env {
		env[k] = v
	}
	for k, v := range spec.Env {
		env[k] = v
	}
	// Enforce shim-first PATH and loopback egress proxy (Master Plan 3.6, C5).
	basePath := a.cfg.BasePATH
	if extraPath := strings.TrimSpace(env["PATH"]); extraPath != "" && !strings.HasPrefix(extraPath, a.cfg.ShimsDir+":") {
		basePath = extraPath
	}
	env["PATH"] = a.cfg.ShimsDir + ":" + basePath
	env["HTTP_PROXY"] = a.cfg.ProxyURL
	env["HTTPS_PROXY"] = a.cfg.ProxyURL
	env["NO_PROXY"] = "127.0.0.1,localhost"
	env["HOME"] = dirs.HomeDir
	env["GUILDHALL_PROVIDER_CONFIG_DIR"] = dirs.ConfigDir
	return env
}

func (a *Adapter) raiseStartAlert(ctx context.Context, spec adapters.SessionSpec, startErr error) {
	acct := firstNonEmpty(spec.ProviderAccount.AccountID, spec.OrgID)
	kind := "backend_start_failed"
	if startErr != nil {
		lower := strings.ToLower(startErr.Error())
		if strings.Contains(lower, "auth") || strings.Contains(lower, "login") || strings.Contains(lower, "401") || strings.Contains(lower, "unauthorized") {
			kind = "provider_login_expired"
		}
	}
	_ = a.cfg.Alerts.Raise(ctx, Alert{
		Kind:      kind,
		Severity:  "warning",
		Subject:   "acp:" + acct,
		DedupeKey: "backend:acp:" + acct,
		Detail: map[string]any{
			"kind":       adapters.KindACP,
			"agent":      a.cfg.Agent.Name,
			"org_id":     spec.OrgID,
			"account_id": spec.ProviderAccount.AccountID,
			"error":      scrubErr(startErr, spec.MCPToken, spec.ProviderAccount.Secrets),
		},
	})
}

func buildMCPServerList(mcpURL string, mcpToken secrets.Secret) []map[string]any {
	u := strings.TrimSpace(mcpURL)
	if u == "" {
		return []map[string]any{}
	}
	entry := map[string]any{
		"name": "guildhall",
		"type": "http",
		"url":  u,
	}
	if !mcpToken.IsEmpty() {
		entry["headers"] = []map[string]string{
			{
				"name":  "Authorization",
				"value": "Bearer " + mcpToken.Value(),
			},
		}
	}
	return []map[string]any{entry}
}

func buildPromptText(text, systemContext string) string {
	if strings.TrimSpace(systemContext) == "" {
		return text
	}
	return strings.TrimSpace(systemContext) + "\n\n" + text
}

func cloneSecretsWithToken(base *secrets.Secrets, mcpToken secrets.Secret) *secrets.Secrets {
	bag := secrets.NewSecrets(nil)
	if base != nil {
		for _, kv := range base.ApplyEnv(nil) {
			if k, v, ok := strings.Cut(kv, "="); ok {
				bag.Set(k, v)
			}
		}
	}
	if !mcpToken.IsEmpty() {
		bag.SetSecret("GUILDHALL_TURN_TOKEN", mcpToken)
	}
	return bag
}

func scrubErr(err error, tok secrets.Secret, sec *secrets.Secrets) string {
	if err == nil {
		return ""
	}
	return scrubString(err.Error(), tok, sec)
}

func scrubString(s string, tok secrets.Secret, sec *secrets.Secrets) string {
	out := secrets.ScrubString(s, tok)
	if sec != nil {
		out = sec.Scrub(out)
	}
	return out
}

func rpcClosed(c *RPCClient) bool {
	select {
	case <-c.Done():
		return true
	default:
		return false
	}
}

func validateSegment(field, val string) error {
	val = strings.TrimSpace(val)
	if val == "" || len(val) > 128 || val == "." || val == ".." {
		return adapters.NewError(adapters.ErrInvalidArgument, connect.CodeInvalidArgument, "",
			fmt.Sprintf("%s is required and must be a safe identifier", field), nil)
	}
	for i := 0; i < len(val); i++ {
		c := val[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_'
		if !ok {
			return adapters.NewError(adapters.ErrInvalidArgument, connect.CodeInvalidArgument, "",
				fmt.Sprintf("%s contains disallowed character %q", field, c), nil)
		}
	}
	return nil
}

func ternary[T any](cond bool, a, b T) T {
	if cond {
		return a
	}
	return b
}

type cappedBuffer struct {
	mu  sync.Mutex
	max int
	buf bytes.Buffer
}

func newCappedBuffer(max int) *cappedBuffer {
	return &cappedBuffer{max: max}
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.buf.Len()+len(p) <= b.max {
		_, _ = b.buf.Write(p)
		return len(p), nil
	}
	combined := append(b.buf.Bytes(), p...)
	if len(combined) > b.max {
		combined = combined[len(combined)-b.max:]
	}
	b.buf.Reset()
	_, _ = b.buf.Write(combined)
	return len(p), nil
}

func (b *cappedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
