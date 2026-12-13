package codex

import (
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
)

// Config configures the Codex app-server adapter (Master Plan C5, C5.3, Part 21.5).
// All live process caps (1 lean / 2 standard / 3 plus) and idle stops (2 / 10 / 15 min)
// are read strictly from Caps (limits.Caps).
type Config struct {
	Caps limits.Caps

	// ProvidersRoot is the parent directory for per-org `$GH/providers/<org>/codex` directories.
	// Optional when SessionSpec.ProviderAccount.ConfigDir is provided by callers.
	ProvidersRoot string
	// SecretsDir is an optional path to `$GH/secrets` added to approval deny rules.
	SecretsDir string

	ShimsDir string
	BasePATH string
	ProxyURL string
	MCPURL   string
	Binary   string

	Launcher ProcessLauncher
	Approval ApprovalPolicy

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
	if strings.TrimSpace(c.Binary) == "" {
		c.Binary = "codex"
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
			Binary:    c.Binary,
			KillGrace: c.KillGrace,
		}
	}
	if c.Approval == nil {
		var denied []string
		if strings.TrimSpace(c.SecretsDir) != "" {
			denied = append(denied, c.SecretsDir)
		}
		c.Approval = &WorktreeApprovalPolicy{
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

type serverState int

const (
	serverStarting serverState = iota
	serverReady
	serverStopping
)

// ServerSnapshot is a read-only point-in-time view of one live per-org `codex app-server`.
type ServerSnapshot struct {
	OrgID       string
	PID         int
	State       string
	ActiveTurns int
	StartedAt   time.Time
	LastUsed    time.Time
	IdleSince   time.Time
}

type threadSession struct {
	threadID      string // Guild Hall thread ID
	codexThreadID string // Codex app-server threadId (stored in thread.executor_session)
	orgID         string
	spec          adapters.SessionSpec
	ref           adapters.SessionRef
	active        bool // attached to current org server
}

type activeTurn struct {
	turnID        string // Guild Hall turn ID
	backendTurnID string // Codex app-server turn.id (may equal turnID or server-assigned)
	threadID      string // Guild Hall thread ID
	codexThreadID string
	orgID         string
	projectID     string
	workDir       string
	accountID     string
	model         string
	mcpToken      secrets.Secret
	credSecrets   *secrets.Secrets
	server        *orgServer

	events      chan adapters.AdapterEvent
	interrupted atomic.Bool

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

func (t *activeTurn) finish(terminalEv *adapters.AdapterEvent) bool {
	// Signal any blocked emitBlocking writers to unwind before acquiring the write lock.
	t.stopOnce.Do(func() {
		close(t.stopping)
	})
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return false
	}
	if terminalEv != nil {
		select {
		case t.events <- *terminalEv:
		default:
		}
	}
	t.closed = true
	close(t.events)
	close(t.doneCh)
	t.mu.Unlock()
	return true
}

type orgServer struct {
	orgID   string
	creds   adapters.ProviderCreds
	state   serverState
	proc    Process
	rpc     *RPCClient
	stderr  *cappedBuffer
	adapter *Adapter

	readyCh   chan struct{}
	stoppedCh chan struct{}
	startErr  error

	activeTurns int
	startedAt   time.Time
	lastUsed    time.Time
	idleSince   time.Time

	turnsMu          sync.Mutex
	turnsByID        map[string]*activeTurn // Guild Hall turnID -> activeTurn
	turnsByBackendID map[string]*activeTurn // Codex backend turn.id -> activeTurn
	turnsByCodexThr  map[string]*activeTurn // Codex threadId -> currently running turn on that thread
}

func (s *orgServer) registerTurn(t *activeTurn) {
	s.turnsMu.Lock()
	s.turnsByID[t.turnID] = t
	if t.backendTurnID != "" {
		s.turnsByBackendID[t.backendTurnID] = t
	}
	if t.codexThreadID != "" {
		s.turnsByCodexThr[t.codexThreadID] = t
	}
	s.turnsMu.Unlock()
}

func (s *orgServer) bindBackendTurnID(t *activeTurn, backendID string) {
	if backendID == "" {
		return
	}
	s.turnsMu.Lock()
	t.backendTurnID = backendID
	s.turnsByBackendID[backendID] = t
	s.turnsMu.Unlock()
}

func (s *orgServer) unregisterTurn(t *activeTurn) {
	s.turnsMu.Lock()
	delete(s.turnsByID, t.turnID)
	if t.backendTurnID != "" {
		if cur, ok := s.turnsByBackendID[t.backendTurnID]; ok && cur == t {
			delete(s.turnsByBackendID, t.backendTurnID)
		}
	}
	if t.codexThreadID != "" {
		if cur, ok := s.turnsByCodexThr[t.codexThreadID]; ok && cur == t {
			delete(s.turnsByCodexThr, t.codexThreadID)
		}
	}
	s.turnsMu.Unlock()
}

func (s *orgServer) lookupTurnForRoute(turnID, codexThreadID string) *activeTurn {
	s.turnsMu.Lock()
	defer s.turnsMu.Unlock()
	if turnID != "" {
		if t, ok := s.turnsByID[turnID]; ok {
			return t
		}
		if t, ok := s.turnsByBackendID[turnID]; ok {
			return t
		}
	}
	if codexThreadID != "" {
		if t, ok := s.turnsByCodexThr[codexThreadID]; ok {
			return t
		}
	}
	return nil
}

func (s *orgServer) snapshotActiveTurns() []*activeTurn {
	s.turnsMu.Lock()
	defer s.turnsMu.Unlock()
	out := make([]*activeTurn, 0, len(s.turnsByID))
	for _, t := range s.turnsByID {
		out = append(out, t)
	}
	return out
}

// Adapter implements adapters.Adapter for Codex app-server (one `codex app-server` subprocess
// per organization, multiplexed across threads via JSON-RPC 2.0 over stdio; Master Plan C5, C5.3,
// Part 21.5; Dev Plan §3.4; WP-103).
type Adapter struct {
	cfg Config

	mu           sync.Mutex
	servers      map[string]*orgServer                   // orgID -> live orgServer
	sessions     map[string]*threadSession               // threadID -> threadSession (preserved across Hibernate/eviction)
	turns        map[string]*activeTurn                  // turnID -> activeTurn
	recentEvents map[string]<-chan adapters.AdapterEvent // closed channels retained briefly so Events(h) never misses buffered terminal events
	recentOrder  []string
	closed       bool

	reaperOnce sync.Once
	reaperStop chan struct{}
	reaperDone chan struct{}
}

var _ adapters.Adapter = (*Adapter)(nil)

// NewAdapter creates a Codex app-server Adapter bounded strictly by cfg.Caps.
func NewAdapter(cfg Config) *Adapter {
	cfg = cfg.withDefaults()
	return &Adapter{
		cfg:          cfg,
		servers:      make(map[string]*orgServer),
		sessions:     make(map[string]*threadSession),
		turns:        make(map[string]*activeTurn),
		recentEvents: make(map[string]<-chan adapters.AdapterEvent),
	}
}

// Kind returns "codex" (Master Plan C5).
func (a *Adapter) Kind() string { return adapters.KindCodex }

// Capabilities reports Codex app-server capabilities derived from limits.Caps (Master Plan C5, C5.3).
func (a *Adapter) Capabilities() adapters.Caps {
	runs := a.cfg.Caps.AgentTurnsTotal()
	if runs < 2 {
		runs = 2
	}
	return adapters.Caps{
		Steer:          true,
		Resume:         true,
		RunsPerProcess: runs,
		ProcessScope:   adapters.ProcessScopeOrg,
	}
}

// Caps returns the immutable limits.Caps backing this adapter.
func (a *Adapter) Caps() limits.Caps { return a.cfg.Caps }

// LiveServers returns a sorted point-in-time snapshot of live per-org `codex app-server` processes.
func (a *Adapter) LiveServers() []ServerSnapshot {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]ServerSnapshot, 0, len(a.servers))
	for _, s := range a.servers {
		pid := 0
		if s.proc != nil {
			pid = s.proc.PID()
		}
		stateStr := "ready"
		switch s.state {
		case serverStarting:
			stateStr = "starting"
		case serverStopping:
			stateStr = "stopping"
		}
		out = append(out, ServerSnapshot{
			OrgID:       s.orgID,
			PID:         pid,
			State:       stateStr,
			ActiveTurns: s.activeTurns,
			StartedAt:   s.startedAt,
			LastUsed:    s.lastUsed,
			IdleSince:   s.idleSince,
		})
	}
	slices.SortFunc(out, func(x, y ServerSnapshot) int {
		return strings.Compare(x.OrgID, y.OrgID)
	})
	return out
}

// StartReaper starts the background 30 s idle reaper enforcing Caps.CodexIdleStop() (2/10/15 min).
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
					idleLimit := a.cfg.Caps.CodexIdleStop()
					if idleLimit > 0 {
						a.StopIdle(context.Background(), idleLimit)
					}
				}
			}
		}()
	})
}

// EnsureSession ensures the organization's `codex app-server` is running (enforcing
// Caps.CodexProcesses(): 1 lean / 2 standard / 3 plus with LRU idle eviction) and opens or
// resumes the thread via JSON-RPC `thread/start` or `thread/resume`.
// No sender identity is ever sent to Codex (Dev Plan §0.2 item 5).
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

	srv, err := a.ensureOrgServer(ctx, orgID, spec.ProviderAccount, spec.Env)
	if err != nil {
		return adapters.SessionRef{}, err
	}

	a.mu.Lock()
	prev := a.sessions[threadID]
	resumeID := strings.TrimSpace(spec.ExistingSessionID)
	if resumeID == "" && prev != nil {
		resumeID = prev.codexThreadID
	}
	a.mu.Unlock()

	codexThreadID, err := a.ensureCodexThread(ctx, srv, spec, resumeID)
	if err != nil {
		return adapters.SessionRef{}, err
	}

	ref := adapters.SessionRef{
		ID:                codexThreadID,
		ThreadID:          threadID,
		OrgID:             orgID,
		Profile:           firstNonEmpty(spec.Profile, spec.Role, "executor"),
		ProcessKey:        "codex:" + orgID,
		ProviderAccountID: spec.ProviderAccount.AccountID,
		Model:             spec.Model,
		Effort:            spec.Effort,
	}

	a.mu.Lock()
	a.sessions[threadID] = &threadSession{
		threadID:      threadID,
		codexThreadID: codexThreadID,
		orgID:         orgID,
		spec:          spec,
		ref:           ref,
		active:        true,
	}
	srv.lastUsed = a.cfg.Now()
	a.mu.Unlock()

	return ref, nil
}

func (a *Adapter) ensureCodexThread(ctx context.Context, srv *orgServer, spec adapters.SessionSpec, resumeID string) (string, error) {
	rpcCtx, cancel := withDefaultTimeout(ctx, a.cfg.RPCTimeout)
	defer cancel()

	method := "thread/start"
	// Strictly ZERO sender identity in params (Dev Plan §0.2 item 5).
	params := map[string]any{}
	if resumeID != "" {
		method = "thread/resume"
		params["threadId"] = resumeID
	}
	if wd := strings.TrimSpace(spec.WorkDir); wd != "" {
		params["cwd"] = wd
	}
	if m := strings.TrimSpace(spec.Model); m != "" {
		params["model"] = m
	}
	if ef := strings.TrimSpace(spec.Effort); ef != "" {
		params["effort"] = ef
	}
	if sp := strings.TrimSpace(spec.SystemPrompt); sp != "" {
		params["baseInstructions"] = sp
	}

	var resp struct {
		ThreadID string `json:"threadId"`
		Thread   *struct {
			ID string `json:"id"`
		} `json:"thread"`
	}
	if err := srv.rpc.Call(rpcCtx, method, params, &resp); err != nil {
		return "", classifyRPCError(method, err, secrets.Secret{}, srv.creds.Secrets)
	}
	codexID := resp.ThreadID
	if codexID == "" && resp.Thread != nil {
		codexID = resp.Thread.ID
	}
	if codexID == "" {
		codexID = resumeID
	}
	if codexID == "" {
		return "", adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable, "backend_down",
			fmt.Sprintf("codex %s returned empty thread id", method), nil)
	}
	return codexID, nil
}

// StartTurn sends JSON-RPC `turn/start` to the org's `codex app-server` (re-spawning and calling
// `thread/resume` automatically if the org server had been evicted, hibernated, or crashed).
// Each turn passes its own working directory and opaque MCP token in `turn/start` params;
// sender identity is NEVER included (Master Plan C5.3, Dev Plan §0.2 item 5).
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
			"codex adapter is closed", nil)
	}
	sess := a.sessions[threadID]
	var spec adapters.SessionSpec
	orgID := strings.TrimSpace(ref.OrgID)
	codexThreadID := strings.TrimSpace(ref.ID)
	needResume := false
	if sess != nil {
		spec = sess.spec
		if orgID == "" {
			orgID = sess.orgID
		}
		if codexThreadID == "" {
			codexThreadID = sess.codexThreadID
		}
		if !sess.active {
			needResume = true
		}
	} else {
		spec = adapters.SessionSpec{
			ThreadID:          threadID,
			OrgID:             orgID,
			Model:             firstNonEmpty(input.Model, ref.Model),
			Effort:            firstNonEmpty(input.Effort, ref.Effort),
			ExistingSessionID: codexThreadID,
		}
		needResume = true
	}
	a.mu.Unlock()

	if err := validateSegment("org_id", orgID); err != nil {
		return adapters.TurnHandle{}, err
	}

	// Atomically ensure & pin the org's `codex app-server` so LRU eviction / StopIdle cannot stop it.
	srv, freshStart, err := a.acquireOrgServerForTurn(ctx, orgID, spec.ProviderAccount, spec.Env)
	if err != nil {
		return adapters.TurnHandle{}, err
	}
	unpinServer := func() {
		a.releaseOrgServerTurn(srv)
	}

	// Re-resume (or start) the thread on the org server if it restarted or was hibernated.
	if freshStart || needResume || codexThreadID == "" {
		resumedID, rerr := a.ensureCodexThread(ctx, srv, spec, codexThreadID)
		if rerr != nil {
			unpinServer()
			return adapters.TurnHandle{}, rerr
		}
		codexThreadID = resumedID
		a.mu.Lock()
		if sess != nil {
			sess.codexThreadID = codexThreadID
			sess.ref.ID = codexThreadID
			sess.active = true
		}
		a.mu.Unlock()
	}

	mcpURL := firstNonEmpty(input.MCPURL, spec.MCPURL, a.cfg.MCPURL)
	mcpToken := input.MCPToken
	if mcpToken.IsEmpty() {
		mcpToken = spec.MCPToken
	}
	model := firstNonEmpty(input.Model, ref.Model, spec.Model)
	effort := firstNonEmpty(input.Effort, ref.Effort, spec.Effort)

	turn := &activeTurn{
		turnID:        turnID,
		backendTurnID: turnID,
		threadID:      threadID,
		codexThreadID: codexThreadID,
		orgID:         orgID,
		projectID:     spec.ProjectID,
		workDir:       spec.WorkDir,
		accountID:     firstNonEmpty(ref.ProviderAccountID, spec.ProviderAccount.AccountID),
		model:         model,
		mcpToken:      mcpToken,
		credSecrets:   spec.ProviderAccount.Secrets,
		server:        srv,
		events:        make(chan adapters.AdapterEvent, a.cfg.EventBuffer),
		stopping:      make(chan struct{}),
		doneCh:        make(chan struct{}),
	}

	// Register BEFORE calling `turn/start` so immediate notifications never race the RPC response.
	srv.registerTurn(turn)
	a.mu.Lock()
	a.turns[turnID] = turn
	a.mu.Unlock()

	params := buildTurnStartParams(codexThreadID, turnID, spec.WorkDir, model, effort, mcpURL, mcpToken, input)
	rpcCtx, cancel := withDefaultTimeout(ctx, a.cfg.RPCTimeout)
	defer cancel()

	var resp struct {
		TurnID string `json:"turnId"`
		Turn   *struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	if err := srv.rpc.Call(rpcCtx, "turn/start", params, &resp); err != nil {
		srv.unregisterTurn(turn)
		a.mu.Lock()
		delete(a.turns, turnID)
		a.mu.Unlock()
		turn.finish(nil)
		unpinServer()
		return adapters.TurnHandle{}, classifyRPCError("turn/start", err, mcpToken, spec.ProviderAccount.Secrets)
	}

	backendTurnID := resp.TurnID
	if backendTurnID == "" && resp.Turn != nil {
		backendTurnID = resp.Turn.ID
	}
	if backendTurnID != "" && backendTurnID != turnID {
		srv.bindBackendTurnID(turn, backendTurnID)
	}

	updatedRef := ref
	updatedRef.ID = codexThreadID
	updatedRef.OrgID = orgID
	updatedRef.ProcessKey = "codex:" + orgID
	updatedRef.Model = model
	updatedRef.Effort = effort

	return adapters.TurnHandle{
		TurnID:  turnID,
		RunID:   firstNonEmpty(backendTurnID, turnID),
		Session: updatedRef,
	}, nil
}

// Steer sends JSON-RPC `turn/steer` to steer one active turn without affecting other threads
// multiplexed on the same per-org `codex app-server` (Master Plan C5.3).
// Sender identity is NEVER included (Dev Plan §0.2 item 5).
func (a *Adapter) Steer(ctx context.Context, h adapters.TurnHandle, text string) error {
	if strings.TrimSpace(text) == "" {
		return adapters.NewError(adapters.ErrInvalidArgument, connect.CodeInvalidArgument, "",
			"steer text is required", nil)
	}
	turn, ok := a.lookupTurn(h.TurnID)
	if !ok {
		return adapters.NewError(adapters.ErrThreadBusyForSteer, connect.CodeFailedPrecondition,
			"thread_busy_for_steer", "no active Codex turn to steer", nil)
	}
	turn.server.turnsMu.Lock()
	backendTurnID := firstNonEmpty(turn.backendTurnID, h.RunID, turn.turnID)
	turn.server.turnsMu.Unlock()

	rpcCtx, cancel := withDefaultTimeout(ctx, a.cfg.RPCTimeout)
	defer cancel()

	// Include both `text` (FakeCodex) and `input` array (Codex app-server spec); zero sender identity.
	params := map[string]any{
		"threadId": turn.codexThreadID,
		"turnId":   backendTurnID,
		"text":     text,
		"input": []map[string]any{
			{"type": "text", "text": text},
		},
	}
	if err := turn.server.rpc.Call(rpcCtx, "turn/steer", params, nil); err != nil {
		var rpcErr *RPCError
		if errors.As(err, &rpcErr) && (rpcErr.Code == -32004 || strings.Contains(strings.ToLower(rpcErr.Message), "not found") || strings.Contains(strings.ToLower(rpcErr.Message), "busy")) {
			return adapters.NewError(adapters.ErrThreadBusyForSteer, connect.CodeFailedPrecondition,
				"thread_busy_for_steer", "Codex turn cannot be steered right now", err)
		}
		return classifyRPCError("turn/steer", err, turn.mcpToken, turn.credSecrets)
	}
	return nil
}

// Interrupt sends JSON-RPC `turn/interrupt` to stop one active turn without affecting sibling
// threads multiplexed on the same per-org `codex app-server` (Master Plan C5.3).
func (a *Adapter) Interrupt(ctx context.Context, h adapters.TurnHandle) error {
	turn, ok := a.lookupTurn(h.TurnID)
	if !ok {
		return adapters.NewError(adapters.ErrTurnNotFound, connect.CodeNotFound, "",
			"active Codex turn not found", nil)
	}
	turn.interrupted.Store(true)

	turn.server.turnsMu.Lock()
	backendTurnID := firstNonEmpty(turn.backendTurnID, h.RunID, turn.turnID)
	turn.server.turnsMu.Unlock()

	// Fallback if server fails to emit turn/completed within KillGrace.
	go func() {
		timer := time.NewTimer(a.cfg.KillGrace)
		defer timer.Stop()
		select {
		case <-turn.doneCh:
			return
		case <-timer.C:
			a.completeTurn(turn, adapters.AdapterEvent{
				Kind: "turn.ended",
				Payload: &v1.TurnPayload{
					Turn: &v1.Turn{
						Id:        turn.turnID,
						State:     v1.TurnState_TURN_STATE_STOPPED,
						EndReason: "stopped",
					},
				},
				Outcome: &adapters.TurnOutcome{
					State:     "stopped",
					EndReason: "stopped",
				},
				RawBackendEvent: "interrupt.timeout",
			})
		}
	}()

	rpcCtx, cancel := withDefaultTimeout(ctx, a.cfg.KillGrace)
	defer cancel()

	params := map[string]any{
		"threadId": turn.codexThreadID,
		"turnId":   backendTurnID,
	}
	if err := turn.server.rpc.Call(rpcCtx, "turn/interrupt", params, nil); err != nil {
		return classifyRPCError("turn/interrupt", err, turn.mcpToken, turn.credSecrets)
	}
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

// Hibernate detaches the thread session (preserving its Codex threadId for `thread/resume`)
// and stops the org's `codex app-server` if no other active thread or running turn needs it.
func (a *Adapter) Hibernate(ctx context.Context, ref adapters.SessionRef) error {
	threadID := strings.TrimSpace(ref.ThreadID)
	var (
		victim *orgServer
	)
	a.mu.Lock()
	orgID := strings.TrimSpace(ref.OrgID)
	if sess, ok := a.sessions[threadID]; ok {
		sess.active = false
		if orgID == "" {
			orgID = sess.orgID
		}
	}
	if orgID != "" {
		if srv, ok := a.servers[orgID]; ok && srv.state == serverReady && srv.activeTurns == 0 {
			if !a.hasOtherActiveSessionLocked(orgID, threadID) {
				srv.state = serverStopping
				victim = srv
			}
		}
	}
	a.mu.Unlock()

	if victim != nil {
		a.stopServer(ctx, victim, "hibernate")
	}
	return nil
}

// Close detaches and forgets the thread session, stopping the org server if it becomes unused.
func (a *Adapter) Close(ctx context.Context, ref adapters.SessionRef) error {
	threadID := strings.TrimSpace(ref.ThreadID)
	var victim *orgServer

	a.mu.Lock()
	orgID := strings.TrimSpace(ref.OrgID)
	if sess, ok := a.sessions[threadID]; ok {
		if orgID == "" {
			orgID = sess.orgID
		}
		delete(a.sessions, threadID)
	}
	if orgID != "" {
		if srv, ok := a.servers[orgID]; ok && srv.state == serverReady && srv.activeTurns == 0 {
			if !a.hasOtherActiveSessionLocked(orgID, threadID) {
				srv.state = serverStopping
				victim = srv
			}
		}
	}
	a.mu.Unlock()

	if victim != nil {
		a.stopServer(ctx, victim, "close")
	}
	return nil
}

// StopIdle stops every idle per-org `codex app-server` idle for at least olderThan (0 stops all
// idle org servers immediately). Servers with active turns are never stopped.
func (a *Adapter) StopIdle(ctx context.Context, olderThan time.Duration) int {
	now := a.cfg.Now()
	var victims []*orgServer

	a.mu.Lock()
	for _, srv := range a.servers {
		if srv.state != serverReady || srv.activeTurns > 0 {
			continue
		}
		if olderThan <= 0 || now.Sub(srv.idleSince) >= olderThan {
			srv.state = serverStopping
			victims = append(victims, srv)
		}
	}
	a.mu.Unlock()

	reason := "idle"
	if olderThan <= 0 {
		reason = "memory_guard"
	}
	for _, v := range victims {
		a.stopServer(ctx, v, reason)
	}
	return len(victims)
}

// Shutdown stops the background reaper and cleanly terminates every live `codex app-server`.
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

	var all []*orgServer
	a.mu.Lock()
	a.closed = true
	for _, srv := range a.servers {
		if srv.state != serverStopping {
			srv.state = serverStopping
			all = append(all, srv)
		}
	}
	a.mu.Unlock()

	for _, srv := range all {
		a.stopServer(ctx, srv, "shutdown")
	}
	return nil
}

// --- Per-org server pool & LRU eviction ---

func (a *Adapter) ensureOrgServer(ctx context.Context, orgID string, creds adapters.ProviderCreds, extraEnv map[string]string) (*orgServer, error) {
	srv, _, err := a.getOrStartOrgServer(ctx, orgID, creds, extraEnv, false)
	return srv, err
}

func (a *Adapter) acquireOrgServerForTurn(ctx context.Context, orgID string, creds adapters.ProviderCreds, extraEnv map[string]string) (*orgServer, bool, error) {
	return a.getOrStartOrgServer(ctx, orgID, creds, extraEnv, true)
}

func (a *Adapter) getOrStartOrgServer(ctx context.Context, orgID string, creds adapters.ProviderCreds, extraEnv map[string]string, pinTurn bool) (*orgServer, bool, error) {
	for {
		a.mu.Lock()
		if a.closed {
			a.mu.Unlock()
			return nil, false, adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable, "backend_down",
				"codex adapter is closed", nil)
		}

		if existing, ok := a.servers[orgID]; ok {
			switch existing.state {
			case serverStarting:
				readyCh := existing.readyCh
				a.mu.Unlock()
				select {
				case <-readyCh:
					continue
				case <-ctx.Done():
					return nil, false, ctx.Err()
				}
			case serverStopping:
				stoppedCh := existing.stoppedCh
				a.mu.Unlock()
				select {
				case <-stoppedCh:
					continue
				case <-ctx.Done():
					return nil, false, ctx.Err()
				}
			case serverReady:
				existing.lastUsed = a.cfg.Now()
				if pinTurn {
					existing.activeTurns++
				}
				a.mu.Unlock()
				return existing, false, nil
			}
		}

		// Enforce Caps.CodexProcesses() strictly from limits.Caps (1 lean / 2 standard / 3 plus).
		capMax := a.cfg.Caps.CodexProcesses()
		if capMax <= 0 {
			a.mu.Unlock()
			return nil, false, adapters.NewError(adapters.ErrProfileLimit, connect.CodeFailedPrecondition, "profile_limit",
				"Codex is disabled by hub profile", nil)
		}
		if a.countActiveServersLocked() >= capMax {
			if stopping := a.findStoppingServerLocked(); stopping != nil {
				stoppedCh := stopping.stoppedCh
				a.mu.Unlock()
				select {
				case <-stoppedCh:
					continue
				case <-ctx.Done():
					return nil, false, ctx.Err()
				}
			}
			victim := a.pickLRUVictimLocked()
			if victim == nil {
				a.mu.Unlock()
				return nil, false, adapters.NewError(adapters.ErrProfileLimit, connect.CodeFailedPrecondition, "profile_limit",
					fmt.Sprintf("live Codex app-server cap (%d) reached; all org servers busy", capMax), nil)
			}
			victim.state = serverStopping
			a.mu.Unlock()
			a.stopServer(ctx, victim, "lru")
			continue
		}

		now := a.cfg.Now()
		srv := &orgServer{
			orgID:            orgID,
			creds:            creds,
			state:            serverStarting,
			adapter:          a,
			readyCh:          make(chan struct{}),
			stoppedCh:        make(chan struct{}),
			startedAt:        now,
			lastUsed:         now,
			idleSince:        now,
			turnsByID:        make(map[string]*activeTurn),
			turnsByBackendID: make(map[string]*activeTurn),
			turnsByCodexThr:  make(map[string]*activeTurn),
		}
		a.servers[orgID] = srv
		a.mu.Unlock()

		if err := a.startOrgServer(ctx, srv, extraEnv); err != nil {
			a.mu.Lock()
			if cur, ok := a.servers[orgID]; ok && cur == srv {
				delete(a.servers, orgID)
			}
			srv.startErr = err
			close(srv.readyCh)
			close(srv.stoppedCh)
			readyCount := a.countReadyServersLocked()
			a.mu.Unlock()
			a.cfg.Metrics.SetProcesses(adapters.KindCodex, readyCount)
			return nil, false, err
		}

		a.mu.Lock()
		srv.state = serverReady
		srv.lastUsed = a.cfg.Now()
		srv.idleSince = srv.lastUsed
		if pinTurn {
			srv.activeTurns++
		}
		close(srv.readyCh)
		readyCount := a.countReadyServersLocked()
		a.mu.Unlock()

		a.cfg.Metrics.SetProcesses(adapters.KindCodex, readyCount)
		return srv, true, nil
	}
}

func (a *Adapter) releaseOrgServerTurn(srv *orgServer) {
	a.mu.Lock()
	if srv.activeTurns > 0 {
		srv.activeTurns--
	}
	now := a.cfg.Now()
	srv.lastUsed = now
	if srv.activeTurns == 0 {
		srv.idleSince = now
	}
	a.mu.Unlock()
}

func (a *Adapter) startOrgServer(ctx context.Context, srv *orgServer, extraEnv map[string]string) error {
	startTime := a.cfg.Now()

	cfgDir, homeDir, err := a.ensureOrgDirs(srv.orgID, srv.creds)
	if err != nil {
		a.cfg.Metrics.IncStart(adapters.KindCodex, "error")
		return err
	}

	// Process-level env carries ONLY the org's config dir, dedicated HOME, shim-first PATH,
	// proxy env, and org credentials — NEVER per-turn MCP tokens or sender identity (C5.3).
	env := a.buildProcessEnv(cfgDir, homeDir, srv.creds, extraEnv)
	startSpec := ProcessStartSpec{
		OrgID:     srv.orgID,
		ConfigDir: cfgDir,
		HomeDir:   homeDir,
		Args:      []string{"app-server"},
		Env:       env,
		Secrets:   srv.creds.Secrets,
	}

	proc, err := a.cfg.Launcher.Start(ctx, startSpec)
	if err != nil {
		a.cfg.Metrics.IncStart(adapters.KindCodex, "error")
		a.raiseStartAlert(ctx, srv.creds.AccountID, srv.orgID, err.Error(), "")
		return adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable, "backend_down",
			"failed to start codex app-server: "+scrubAll(err.Error(), secrets.Secret{}, srv.creds.Secrets), nil)
	}

	srv.proc = proc
	srv.stderr = newCappedBuffer(maxStderrBytes)
	if stderr := proc.Stderr(); stderr != nil {
		go func() {
			_, _ = io.Copy(srv.stderr, stderr)
			_ = stderr.Close()
		}()
	}

	srv.rpc = NewRPCClient(
		proc.Stdin(),
		proc.Stdout(),
		func(method string, params json.RawMessage) {
			a.handleServerNotification(srv, method, params)
		},
		func(reqCtx context.Context, rawID json.RawMessage, method string, params json.RawMessage) (any, *RPCError) {
			return a.handleServerRequest(reqCtx, srv, rawID, method, params)
		},
		func(readErr error) {
			a.handleServerClosed(srv, readErr)
		},
	)

	// Perform JSON-RPC `initialize` handshake (Master Plan C5.3).
	initCtx, cancel := withDefaultTimeout(ctx, a.cfg.RPCTimeout)
	defer cancel()
	initParams := map[string]any{
		"clientInfo": map[string]any{
			"name":    "guildhall",
			"version": "1.0.0",
		},
	}
	if err := srv.rpc.Call(initCtx, "initialize", initParams, nil); err != nil {
		_ = srv.rpc.Close()
		_ = proc.Kill(context.Background())
		a.cfg.Metrics.IncStart(adapters.KindCodex, "error")
		stderrTail := scrubAll(srv.stderr.String(), secrets.Secret{}, srv.creds.Secrets)
		a.raiseStartAlert(ctx, srv.creds.AccountID, srv.orgID, err.Error(), stderrTail)
		return adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable, "backend_down",
			"codex app-server initialize failed: "+scrubAll(err.Error(), secrets.Secret{}, srv.creds.Secrets), nil)
	}

	a.cfg.Metrics.IncStart(adapters.KindCodex, "ok")
	a.cfg.Metrics.ObserveStartDuration(a.cfg.Now().Sub(startTime))
	_ = a.cfg.Audit.Record(ctx, AuditEvent{
		Action: "backend.process_started",
		Target: srv.orgID,
		Details: map[string]any{
			"kind":   adapters.KindCodex,
			"org_id": srv.orgID,
			"pid":    proc.PID(),
		},
	})
	return nil
}

func (a *Adapter) stopServer(ctx context.Context, srv *orgServer, reason string) {
	// Mark sessions on this org as detached so future StartTurn automatically calls thread/resume.
	a.mu.Lock()
	for _, sess := range a.sessions {
		if sess.orgID == srv.orgID {
			sess.active = false
		}
	}
	a.mu.Unlock()

	if srv.rpc != nil {
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = srv.rpc.Call(shutCtx, "shutdown", nil, nil)
		cancel()
		_ = srv.rpc.Close()
	}
	if srv.proc != nil {
		killCtx := ctx
		if killCtx == nil || killCtx.Err() != nil {
			var cancel context.CancelFunc
			killCtx, cancel = context.WithTimeout(context.Background(), a.cfg.KillGrace+time.Second)
			defer cancel()
		}
		if err := srv.proc.Kill(killCtx); err != nil {
			a.cfg.Logger.Warn("codex app-server kill returned error",
				"org_id", srv.orgID, "reason", reason, "err", err)
		}
	}

	// Fail any remaining active turns if stopping during shutdown.
	for _, turn := range srv.snapshotActiveTurns() {
		a.failTurnOnCrash(turn, "Codex app-server stopped ("+reason+")")
	}

	a.mu.Lock()
	if cur, ok := a.servers[srv.orgID]; ok && cur == srv {
		delete(a.servers, srv.orgID)
	}
	readyTotal := a.countReadyServersLocked()
	select {
	case <-srv.stoppedCh:
	default:
		close(srv.stoppedCh)
	}
	a.mu.Unlock()

	a.cfg.Metrics.SetProcesses(adapters.KindCodex, readyTotal)
	a.cfg.Metrics.IncHibernation(adapters.KindCodex, reason)
	_ = a.cfg.Audit.Record(ctx, AuditEvent{
		Action: "backend.process_stopped",
		Target: srv.orgID,
		Details: map[string]any{
			"kind":   adapters.KindCodex,
			"org_id": srv.orgID,
			"reason": reason,
		},
	})
}

// --- Inbound notification, approval, and crash handling ---

func (a *Adapter) handleServerNotification(srv *orgServer, method string, params json.RawMessage) {
	routeTurnID, routeThreadID := ExtractRouteIDs(params)
	turn := srv.lookupTurnForRoute(routeTurnID, routeThreadID)
	if turn == nil {
		// Global server notifications (e.g. account/rateLimits/updated) or late notifications after completion.
		mapped := MapNotification("", srv.creds.AccountID, "", secrets.Secret{}, srv.creds.Secrets, method, params)
		if mapped.MappedControl {
			a.cfg.Metrics.IncEvent(adapters.KindCodex, true)
		} else if len(mapped.Events) > 0 && mapped.Events[0].Kind == adapters.EventKindUnmapped {
			a.cfg.Metrics.IncEvent(adapters.KindCodex, false)
			a.cfg.Logger.Warn("unmapped codex global notification",
				"org_id", srv.orgID, "backend_event", method)
		}
		return
	}

	mapped := MapNotification(turn.turnID, turn.accountID, turn.model, turn.mcpToken, turn.credSecrets, method, params)
	if mapped.MappedControl && len(mapped.Events) == 0 {
		a.cfg.Metrics.IncEvent(adapters.KindCodex, true)
		return
	}

	for _, ev := range mapped.Events {
		if ev.Kind == adapters.EventKindUnmapped {
			a.cfg.Metrics.IncEvent(adapters.KindCodex, false)
			turn.mu.Lock()
			turn.unmappedCount++
			cnt := turn.unmappedCount
			turn.mu.Unlock()
			if cnt <= unmappedLogFloodThreshold || cnt%unmappedLogSampleEvery == 0 {
				a.cfg.Logger.Warn("unmapped codex JSON-RPC notification",
					"turn_id", turn.turnID,
					"org_id", srv.orgID,
					"backend_event", ev.RawBackendEvent,
					"unmapped_count", cnt,
				)
			}
		} else {
			a.cfg.Metrics.IncEvent(adapters.KindCodex, true)
		}

		if ev.Kind == "agent.tool.started" {
			if tp, ok := ev.Payload.(*v1.AgentTool); ok && tp != nil {
				_ = a.cfg.Audit.Record(context.Background(), AuditEvent{
					Action: "tool.call",
					Target: turn.threadID,
					Details: map[string]any{
						"kind":    adapters.KindCodex,
						"org_id":  srv.orgID,
						"turn_id": turn.turnID,
						"call_id": tp.GetCallId(),
						"tool":    tp.GetTool(),
						"title":   tp.GetTitle(),
					},
				})
			}
		}

		if mapped.Terminal && ev.Kind == "turn.ended" {
			// If Interrupt was requested on this turn, normalize state to stopped if needed.
			if turn.interrupted.Load() && ev.Outcome != nil && ev.Outcome.State == "failed" {
				ev.Outcome.State = "stopped"
				ev.Outcome.EndReason = "stopped"
				if tp, ok := ev.Payload.(*v1.TurnPayload); ok && tp != nil && tp.Turn != nil {
					tp.Turn.State = v1.TurnState_TURN_STATE_STOPPED
					tp.Turn.EndReason = "stopped"
				}
			}
			a.completeTurn(turn, ev)
			return
		}
		turn.emitBlocking(ev)
	}
}

func (a *Adapter) handleServerRequest(ctx context.Context, srv *orgServer, rawID json.RawMessage, method string, params json.RawMessage) (any, *RPCError) {
	req, isApproval := parseApprovalRequest(strings.TrimSpace(string(rawID)), method, params)
	if !isApproval {
		a.cfg.Metrics.IncEvent(adapters.KindCodex, false)
		return nil, &RPCError{Code: -32601, Message: "unsupported client request method: " + method}
	}
	a.cfg.Metrics.IncEvent(adapters.KindCodex, true)

	turn := srv.lookupTurnForRoute(req.TurnID, req.CodexThreadID)
	var mcpToken secrets.Secret
	var credSecrets *secrets.Secrets
	if turn != nil {
		req.TurnID = turn.turnID
		req.ThreadID = turn.threadID
		req.ProjectID = turn.projectID
		req.OrgID = turn.orgID
		req.WorkDir = turn.workDir
		mcpToken = turn.mcpToken
		credSecrets = turn.credSecrets
	} else {
		req.OrgID = srv.orgID
		credSecrets = srv.creds.Secrets
		// Best-effort lookup workDir from known thread session.
		a.mu.Lock()
		for _, sess := range a.sessions {
			if sess.orgID == srv.orgID && sess.codexThreadID == req.CodexThreadID {
				req.ThreadID = sess.threadID
				req.ProjectID = sess.spec.ProjectID
				req.WorkDir = sess.spec.WorkDir
				break
			}
		}
		a.mu.Unlock()
	}

	dec, err := a.cfg.Approval.Evaluate(ctx, mcpToken, req)
	if err != nil {
		a.cfg.Logger.Warn("codex approval policy error",
			"org_id", srv.orgID,
			"turn_id", req.TurnID,
			"method", method,
			"err", scrubAll(err.Error(), mcpToken, credSecrets),
		)
		dec.Allowed = false
		if dec.Reason == "" {
			dec.Reason = "approval policy evaluation failed"
		}
	}

	permStatus := "denied"
	decisionStr := "decline"
	toolState := "failed"
	if dec.Allowed {
		permStatus = "allowed"
		decisionStr = "accept"
		toolState = "running"
	}

	if turn != nil {
		summary := "permission: " + permStatus
		if dec.Reason != "" {
			summary += " — " + scrubAll(dec.Reason, mcpToken, credSecrets)
		}
		toolName := "commandExecution"
		inputSummary := scrubAll(req.Command, mcpToken, credSecrets)
		if req.Kind == "file_change" {
			toolName = "fileChange"
			inputSummary = strings.Join(req.Paths, ", ")
		}
		turn.emitBlocking(adapters.AdapterEvent{
			Kind: "agent.tool.updated",
			Payload: &v1.AgentTool{
				TurnId:        turn.turnID,
				CallId:        firstNonEmpty(req.ItemID, req.RequestID),
				Tool:          toolName,
				Title:         toolName,
				InputSummary:  truncateUTF8(inputSummary, maxToolSummaryBytes),
				OutputSummary: summary,
				State:         toolState,
			},
			WriteIntent:     true,
			RawBackendEvent: method,
		})
	}

	_ = a.cfg.Audit.Record(ctx, AuditEvent{
		Action: "tool.call",
		Target: firstNonEmpty(req.ThreadID, srv.orgID),
		Details: map[string]any{
			"kind":          adapters.KindCodex,
			"org_id":        srv.orgID,
			"turn_id":       req.TurnID,
			"method":        method,
			"approval_kind": req.Kind,
			"permission":    permStatus,
			"routed_to_mcp": dec.RoutedToMCP,
			"reason":        dec.Reason,
		},
	})

	resp := map[string]any{
		"decision": decisionStr,
	}
	if !dec.Allowed && dec.Reason != "" {
		resp["reason"] = dec.Reason
	}
	return resp, nil
}

func (a *Adapter) handleServerClosed(srv *orgServer, readErr error) {
	// Ignore expected closes when stopServer already marked serverStopping.
	a.mu.Lock()
	expectedStop := srv.state == serverStopping
	if !expectedStop {
		if cur, ok := a.servers[srv.orgID]; ok && cur == srv {
			delete(a.servers, srv.orgID)
		}
		for _, sess := range a.sessions {
			if sess.orgID == srv.orgID {
				sess.active = false
			}
		}
		readyCount := a.countReadyServersLocked()
		a.mu.Unlock()
		a.cfg.Metrics.SetProcesses(adapters.KindCodex, readyCount)
		a.cfg.Metrics.IncHibernation(adapters.KindCodex, "crash")
	} else {
		a.mu.Unlock()
	}

	stderrTail := ""
	if srv.stderr != nil {
		stderrTail = strings.TrimSpace(scrubAll(srv.stderr.String(), secrets.Secret{}, srv.creds.Secrets))
	}
	errMsg := "Codex app-server exited unexpectedly"
	if stderrTail != "" {
		errMsg = truncateUTF8(stderrTail, 512)
	} else if readErr != nil && !errors.Is(readErr, io.EOF) {
		errMsg = scrubAll(readErr.Error(), secrets.Secret{}, srv.creds.Secrets)
	}

	// Fail every in-flight turn on the crashed org server (Master Plan C5.3:
	// "app-server crash fails both running turns and restarts on the next turn").
	for _, turn := range srv.snapshotActiveTurns() {
		a.failTurnOnCrash(turn, errMsg)
	}
}

func (a *Adapter) completeTurn(turn *activeTurn, terminalEv adapters.AdapterEvent) {
	if !turn.finish(&terminalEv) {
		return
	}
	turn.server.unregisterTurn(turn)
	a.mu.Lock()
	delete(a.turns, turn.turnID)
	a.rememberRecentEventsLocked(turn.turnID, turn.events)
	a.mu.Unlock()
	a.releaseOrgServerTurn(turn.server)
}

func (a *Adapter) failTurnOnCrash(turn *activeTurn, errMsg string) {
	state := v1.TurnState_TURN_STATE_FAILED
	stateStr := "failed"
	endReason := "backend_exited"
	if turn.interrupted.Load() {
		state = v1.TurnState_TURN_STATE_STOPPED
		stateStr = "stopped"
		endReason = "stopped"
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
			ErrorMessage: scrubAll(errMsg, turn.mcpToken, turn.credSecrets),
		},
		RawBackendEvent: "server.eof",
	}
	a.completeTurn(turn, ev)
}

// --- Helpers ---

func parseApprovalRequest(reqID, method string, params json.RawMessage) (ApprovalRequest, bool) {
	switch method {
	case "item/commandExecution/requestApproval", "execCommandApproval":
		var p struct {
			ThreadID  string   `json:"threadId"`
			TurnID    string   `json:"turnId"`
			ItemID    string   `json:"itemId"`
			Command   any      `json:"command"`
			Cwd       string   `json:"cwd"`
			Reason    string   `json:"reason"`
			Paths     []string `json:"paths"`
			GrantRoot string   `json:"grantRoot"`
		}
		_ = json.Unmarshal(params, &p)
		cmdStr := stringifyCommand(p.Command)
		paths := slices.Clone(p.Paths)
		if p.GrantRoot != "" {
			paths = append(paths, p.GrantRoot)
		}
		var raw map[string]any
		_ = json.Unmarshal(params, &raw)
		return ApprovalRequest{
			RequestID:     reqID,
			Method:        method,
			TurnID:        p.TurnID,
			CodexThreadID: p.ThreadID,
			ItemID:        p.ItemID,
			Kind:          "command",
			Command:       cmdStr,
			Cwd:           p.Cwd,
			Paths:         paths,
			Reason:        p.Reason,
			RawParams:     raw,
		}, true

	case "item/fileChange/requestApproval", "applyPatchApproval":
		var p struct {
			ThreadID  string   `json:"threadId"`
			TurnID    string   `json:"turnId"`
			ItemID    string   `json:"itemId"`
			Path      string   `json:"path"`
			GrantRoot string   `json:"grantRoot"`
			Paths     []string `json:"paths"`
			Reason    string   `json:"reason"`
			Changes   []struct {
				Path string `json:"path"`
			} `json:"changes"`
			FileChanges map[string]any `json:"fileChanges"`
		}
		_ = json.Unmarshal(params, &p)
		paths := slices.Clone(p.Paths)
		if p.Path != "" {
			paths = append(paths, p.Path)
		}
		if p.GrantRoot != "" {
			paths = append(paths, p.GrantRoot)
		}
		for _, ch := range p.Changes {
			if ch.Path != "" {
				paths = append(paths, ch.Path)
			}
		}
		for fp := range p.FileChanges {
			if fp != "" {
				paths = append(paths, fp)
			}
		}
		slices.Sort(paths)
		paths = slices.Compact(paths)
		var raw map[string]any
		_ = json.Unmarshal(params, &raw)
		return ApprovalRequest{
			RequestID:     reqID,
			Method:        method,
			TurnID:        p.TurnID,
			CodexThreadID: p.ThreadID,
			ItemID:        p.ItemID,
			Kind:          "file_change",
			Paths:         paths,
			Reason:        p.Reason,
			RawParams:     raw,
		}, true

	default:
		return ApprovalRequest{}, false
	}
}

func stringifyCommand(v any) string {
	switch c := v.(type) {
	case string:
		return c
	case []any:
		parts := make([]string, 0, len(c))
		for _, elem := range c {
			if s, ok := elem.(string); ok {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, " ")
	default:
		return ""
	}
}

// buildTurnStartParams constructs the JSON-RPC `turn/start` payload with ZERO sender identity
// (Master Plan C5.3, Dev Plan §0.2 item 5). Per-turn cwd and opaque MCP token travel here.
func buildTurnStartParams(
	codexThreadID, turnID, workDir, model, effort, mcpURL string,
	mcpToken secrets.Secret,
	input adapters.TurnInput,
) map[string]any {
	var textBuf strings.Builder
	if ctxNote := strings.TrimSpace(input.SystemContext); ctxNote != "" {
		textBuf.WriteString("[System context]\n")
		textBuf.WriteString(ctxNote)
		textBuf.WriteString("\n\n")
	}
	textBuf.WriteString(input.Text)
	if len(input.Attachments) > 0 {
		textBuf.WriteString("\n\n[Attachments]\n")
		for _, att := range input.Attachments {
			fmt.Fprintf(&textBuf, "- %s (%s, sha256:%s, %d bytes)\n",
				firstNonEmpty(att.Filename, "attachment"),
				firstNonEmpty(att.MimeType, "application/octet-stream"),
				att.SHA256,
				att.Size,
			)
		}
	}

	params := map[string]any{
		"threadId": codexThreadID,
		"turnId":   turnID,
		"input": []map[string]any{
			{"type": "text", "text": textBuf.String()},
		},
	}
	if strings.TrimSpace(workDir) != "" {
		params["cwd"] = workDir
	}
	if strings.TrimSpace(model) != "" {
		params["model"] = model
	}
	if strings.TrimSpace(effort) != "" {
		params["effort"] = effort
	}
	if strings.TrimSpace(mcpURL) != "" {
		mcpObj := map[string]any{
			"url": mcpURL,
		}
		if !mcpToken.IsEmpty() {
			mcpObj["bearerToken"] = mcpToken.Value()
		}
		params["mcp"] = mcpObj
	}
	return params
}

func (a *Adapter) ensureOrgDirs(orgID string, creds adapters.ProviderCreds) (cfgDir, homeDir string, err error) {
	cfgDir = strings.TrimSpace(creds.ConfigDir)
	homeDir = strings.TrimSpace(creds.HomeDir)

	if cfgDir == "" {
		if strings.TrimSpace(a.cfg.ProvidersRoot) == "" {
			return "", "", adapters.NewError(adapters.ErrInvalidArgument, connect.CodeInvalidArgument, "",
				"CODEX_HOME or Config.ProvidersRoot is required", nil)
		}
		dirs, derr := providers.EnsureExecutorDir(a.cfg.ProvidersRoot, orgID, "codex")
		if derr != nil {
			return "", "", adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable, "backend_down",
				"failed to create per-org Codex directory", derr)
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
					"failed to create Codex directory", mkErr)
			}
			if chErr := os.Chmod(d, 0o700); chErr != nil {
				return "", "", adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable, "backend_down",
					"failed to chmod 0700 Codex directory", chErr)
			}
		}
		if err := ensureFileCredStore(cfgDir); err != nil {
			return "", "", adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable, "backend_down",
				"failed to write Codex config.toml", err)
		}
	}
	return cfgDir, homeDir, nil
}

func ensureFileCredStore(cfgDir string) error {
	cfgPath := filepath.Join(cfgDir, "config.toml")
	if _, err := os.Stat(cfgPath); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	content := []byte("# Managed by Guild Hall (Master Plan 10.4): avoid macOS keychain prompts in headless executors.\ncli_auth_credentials_store = \"file\"\n")
	return os.WriteFile(cfgPath, content, 0o600)
}

func (a *Adapter) buildProcessEnv(cfgDir, homeDir string, creds adapters.ProviderCreds, extraEnv map[string]string) map[string]string {
	env := make(map[string]string, 14)
	for k, v := range creds.Env {
		env[k] = v
	}
	for k, v := range extraEnv {
		// Never leak per-turn tokens into the shared org-level process env (C5.3).
		if strings.EqualFold(k, "GUILDHALL_TURN_TOKEN") {
			continue
		}
		env[k] = v
	}
	env["CODEX_HOME"] = cfgDir
	env["HOME"] = homeDir
	env["XDG_CONFIG_HOME"] = filepath.Join(homeDir, ".config")
	env["XDG_CACHE_HOME"] = filepath.Join(homeDir, ".cache")
	env["PATH"] = buildShimFirstPATH(a.cfg.ShimsDir, env["PATH"], a.cfg.BasePATH)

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
		DedupeKey: fmt.Sprintf("backend:%s:%s", adapters.KindCodex, acct),
		Detail: map[string]any{
			"kind":       adapters.KindCodex,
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

func (a *Adapter) countActiveServersLocked() int {
	// Include serverStopping entries until proc.Kill() finishes so concurrent callers never
	// exceed Caps.CodexProcesses() while a victim process is still tearing down.
	return len(a.servers)
}

func (a *Adapter) findStoppingServerLocked() *orgServer {
	for _, s := range a.servers {
		if s.state == serverStopping {
			return s
		}
	}
	return nil
}

func (a *Adapter) countReadyServersLocked() int {
	n := 0
	for _, s := range a.servers {
		if s.state == serverReady {
			n++
		}
	}
	return n
}

func (a *Adapter) hasOtherActiveSessionLocked(orgID, excludeThreadID string) bool {
	for _, sess := range a.sessions {
		if sess.orgID == orgID && sess.threadID != excludeThreadID && sess.active {
			return true
		}
	}
	return false
}

func (a *Adapter) pickLRUVictimLocked() *orgServer {
	var best *orgServer
	for _, s := range a.servers {
		if s.state != serverReady || s.activeTurns > 0 {
			continue
		}
		if best == nil ||
			s.lastUsed.Before(best.lastUsed) ||
			(s.lastUsed.Equal(best.lastUsed) && s.startedAt.Before(best.startedAt)) ||
			(s.lastUsed.Equal(best.lastUsed) && s.startedAt.Equal(best.startedAt) && s.orgID < best.orgID) {
			best = s
		}
	}
	return best
}

func classifyRPCError(method string, err error, mcpToken secrets.Secret, credSecrets *secrets.Secrets) error {
	clean := scrubAll(err.Error(), mcpToken, credSecrets)
	var rpcErr *RPCError
	if errors.As(err, &rpcErr) {
		low := strings.ToLower(rpcErr.Message)
		if rpcErr.Code == 429 || strings.Contains(low, "rate limit") || strings.Contains(low, "rate_limit") || strings.Contains(low, "quota") {
			return adapters.NewError(adapters.ErrRateLimited, connect.CodeResourceExhausted, "quota",
				fmt.Sprintf("codex %s rate limit reached: %s", method, scrubAll(rpcErr.Message, mcpToken, credSecrets)), nil)
		}
	}
	return adapters.NewError(adapters.ErrBackendDown, connect.CodeUnavailable, "backend_down",
		fmt.Sprintf("codex %s failed: %s", method, clean), nil)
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

func scrubAll(text string, mcpToken secrets.Secret, credSecrets *secrets.Secrets) string {
	out := secrets.ScrubString(text, mcpToken)
	if credSecrets != nil {
		out = credSecrets.Scrub(out)
	}
	return out
}

func withDefaultTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if ctx == nil {
		return context.WithTimeout(context.Background(), d)
	}
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, d)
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

func looksLikeAuthFailure(s string) bool {
	l := strings.ToLower(s)
	return strings.Contains(l, "unauthorized") ||
		strings.Contains(l, "invalid api key") ||
		strings.Contains(l, "invalid_api_key") ||
		strings.Contains(l, "login expired") ||
		strings.Contains(l, "authentication failed")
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
