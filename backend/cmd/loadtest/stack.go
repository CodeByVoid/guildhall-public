package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	connect "connectrpc.com/connect/v2"
	"github.com/oklog/ulid/v2"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/locks"
	"github.com/CodeByVoid/guildhall/backend/internal/mempressure"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/relay"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
	"github.com/CodeByVoid/guildhall/backend/internal/turns"
)

const (
	loadOrgID   = "org_01LOADTEST00000000000001"
	loadProjID  = "prj_01LOADTEST00000000000001"
	loadRepoID  = "rep_01LOADTEST00000000000001"
	loadAdminID = "mem_01LOADTEST00000000ADMIN"
)

// loadStack hosts a complete in-process real Guild Hall backend stack (SQLite store, audit log,
// stream.Hub, relay.Service, turns.Scheduler, buildq.Queue, ExclusiveWindowController,
// mempressure.Guard, and api.Server) for deterministic WP-034/WP-170/WP-171 load testing.
type loadStack struct {
	caps        limits.Caps
	capRefusals int
	tempDir     string
	store       *store.Store
	auditLog    *audit.Log
	locksMgr    *locks.Manager
	policyEng   *policy.Engine
	settingsReg *settings.Registry
	streamHub   *stream.Hub
	relaySvc    *relay.Service
	turnSched   *turns.Scheduler
	buildQueue  *buildq.Queue
	windowCtrl  *buildq.ExclusiveWindowController
	memGuard    *mempressure.Guard
	apiSrv      *api.Server
	httpSrv     *httptest.Server

	verifier      *staticTokenVerifier
	wallVerifier  *staticWallVerifier
	streamMetrics *streamFanoutMetrics
	turnStats     *adapterConcurrencyTracker
	waitedAgent   atomic.Int64
	waitedShared  atomic.Int64

	members     []memberFixture
	wallToken   string
	adminToken  string
	hermesAdap  *loadtestAdapter
	claudeAdap  *loadtestAdapter
	codexAdap   *loadtestAdapter
	acpAdap     *loadtestAdapter
	turnHoldDur time.Duration
}

type memberFixture struct {
	MemberID string
	Name     string
	Devices  []deviceFixture
}

type deviceFixture struct {
	DeviceID string
	Token    string
	Kind     identity.ClientKind
}

func startLoadStack(ctx context.Context, prof limits.Name, diskClass limits.DiskClass, capOverrides map[string]string, turnHold time.Duration) (*loadStack, error) {
	baseCaps, err := limits.Lookup(prof, diskClass)
	if err != nil {
		return nil, fmt.Errorf("limits.Lookup(%s, %s): %w", prof, diskClass, err)
	}
	caps := baseCaps
	var capRefusals int
	if len(capOverrides) > 0 {
		applied, refusals, aerr := limits.ApplyOverrides(baseCaps, capOverrides)
		if aerr != nil {
			return nil, fmt.Errorf("limits.ApplyOverrides: %w", aerr)
		}
		caps = applied
		capRefusals = len(refusals)
	}

	tmpDir, err := os.MkdirTemp("", "guildhall-loadtest-*")
	if err != nil {
		return nil, fmt.Errorf("mkdirtemp: %w", err)
	}
	cleanupOnErr := func(retErr error) (*loadStack, error) {
		_ = removeTempDirSafely(tmpDir)
		return nil, retErr
	}

	sizes, err := store.SizesForProfile(string(prof))
	if err != nil {
		return cleanupOnErr(fmt.Errorf("store.SizesForProfile: %w", err))
	}
	st, err := store.Open(ctx, store.Options{
		Path:    filepath.Join(tmpDir, "guild.db"),
		Readers: caps.SQLiteReaders(),
	}.WithSizes(sizes))
	if err != nil {
		return cleanupOnErr(fmt.Errorf("store.Open: %w", err))
	}

	alog, err := audit.Open(st, audit.Options{
		Dir: filepath.Join(tmpDir, "audit"),
	})
	if err != nil {
		_ = st.Close()
		return cleanupOnErr(fmt.Errorf("audit.Open: %w", err))
	}

	bootID := "boot_load_" + ulid.Make().String()
	locksMgr, err := locks.New(st, bootID, locks.Options{})
	if err != nil {
		_ = alog.Close()
		_ = st.Close()
		return cleanupOnErr(fmt.Errorf("locks.New: %w", err))
	}

	polEng, err := policy.New(ctx, policy.Options{Store: st})
	if err != nil {
		_ = alog.Close()
		_ = st.Close()
		return cleanupOnErr(fmt.Errorf("policy.New: %w", err))
	}

	verifier := newStaticTokenVerifier()
	wallVer := &staticWallVerifier{tokens: map[string]stream.WallSession{}}
	sm := &streamFanoutMetrics{}

	hub := stream.New(stream.Config{
		BootID:         bootID,
		Caps:           caps,
		Store:          st,
		Verifier:       verifier,
		WallVerifier:   wallVer,
		Metrics:        sm,
		AllowAnyOrigin: true,
	})

	settingsReg, err := settings.New(st, settings.Options{
		AuditLog:  alog,
		Publisher: hub,
	})
	if err != nil {
		_ = hub.Close()
		_ = alog.Close()
		_ = st.Close()
		return cleanupOnErr(fmt.Errorf("settings.New: %w", err))
	}

	// Seed org, project, admin, and 10 members (each with 3 devices: macOS, iOS, H5) + 1 web wall.
	members, adminTok, wallTok, err := seedLoadWorkspace(ctx, st, verifier, wallVer)
	if err != nil {
		_ = hub.Close()
		_ = alog.Close()
		_ = st.Close()
		return cleanupOnErr(err)
	}

	// Set exclusive window setting dynamically via internal/settings (no hardcoded 01:00/05:00 in UI strings).
	if prof == limits.Lean {
		winJSON, _ := json.Marshal(settings.ExclusiveWindow{
			Enabled: true,
			Start:   "23:00",
			End:     "03:00",
			Days:    []string{"mon", "tue", "wed", "thu", "fri", "sat", "sun"},
			TZ:      "hub_local",
		})
		if _, err := settingsReg.Set(ctx, settings.SetInput{
			Key:       settings.KeyExclusiveWindow,
			ValueJSON: string(winJSON),
			ActorID:   loadAdminID,
			Roles:     []identity.Role{identity.RoleSuperAdmin},
		}); err != nil {
			_ = hub.Close()
			_ = alog.Close()
			_ = st.Close()
			return cleanupOnErr(fmt.Errorf("configure exclusive window: %w", err))
		}
	}

	// Memory guard with deterministic healthy host samples (0 critical events).
	memGuard, err := mempressure.New(mempressure.Options{
		Caps:      caps,
		Sampler:   healthyMemSampler{},
		Publisher: hub,
	})
	if err != nil {
		_ = hub.Close()
		_ = alog.Close()
		_ = st.Close()
		return cleanupOnErr(fmt.Errorf("mempressure.New: %w", err))
	}
	_, _ = memGuard.Step(ctx)

	tracker := &adapterConcurrencyTracker{}
	hermesAdap := newLoadtestAdapter(adapters.KindHermes, tracker, turnHold)
	claudeAdap := newLoadtestAdapter(adapters.KindClaudeCode, tracker, turnHold)
	codexAdap := newLoadtestAdapter(adapters.KindCodex, tracker, turnHold)
	acpAdap := newLoadtestAdapter(adapters.KindACP, tracker, turnHold)

	ls := &loadStack{
		caps:          caps,
		capRefusals:   capRefusals,
		tempDir:       tmpDir,
		store:         st,
		auditLog:      alog,
		locksMgr:      locksMgr,
		policyEng:     polEng,
		settingsReg:   settingsReg,
		streamHub:     hub,
		memGuard:      memGuard,
		verifier:      verifier,
		wallVerifier:  wallVer,
		streamMetrics: sm,
		turnStats:     tracker,
		members:       members,
		wallToken:     wallTok,
		adminToken:    adminTok,
		hermesAdap:    hermesAdap,
		claudeAdap:    claudeAdap,
		codexAdap:     codexAdap,
		acpAdap:       acpAdap,
		turnHoldDur:   turnHold,
	}

	turnSched, err := turns.New(turns.Config{
		Caps:          caps,
		BootID:        bootID,
		DefaultOrgID:  loadOrgID,
		AdmissionTick: 25 * time.Millisecond,
	}, turns.Deps{
		Store: st,
		Adapters: turns.AdapterMap{
			adapters.KindHermes:     hermesAdap,
			adapters.KindClaudeCode: claudeAdap,
			adapters.KindCodex:      codexAdap,
			adapters.KindACP:        acpAdap,
		},
		Locks:   locksMgr,
		Policy:  polEng,
		TxAudit: alog,
		OnTurnWaiting: func(_ string, ev turns.WaitingTurnSummary) {
			if ev.Reason == turns.WaitReasonAgentSlot {
				ls.waitedAgent.Add(1)
				if ev.Backend == adapters.KindCodex || ev.Backend == adapters.KindACP {
					ls.waitedShared.Add(1)
				}
			}
		},
	})
	if err != nil {
		ls.Close(ctx)
		return nil, fmt.Errorf("turns.New: %w", err)
	}
	ls.turnSched = turnSched

	relaySvc, err := relay.New(ctx, relay.Config{
		Profile: prof,
	}, relay.Deps{
		Store:  st,
		Policy: polEng,
		Turns:  turnSched,
		Audit:  alog,
	})
	if err != nil {
		ls.Close(ctx)
		return nil, fmt.Errorf("relay.New: %w", err)
	}
	ls.relaySvc = relaySvc
	turnSched.SetBatchClaimer(relaySvc)

	roles := &loadRoleChecker{adminID: loadAdminID}
	bq, err := buildq.New(ctx, buildq.Config{
		Caps:   caps,
		BootID: bootID,
		LogDir: filepath.Join(tmpDir, "joblogs"),
	}, buildq.Deps{
		Store: st,
		Audit: buildq.AuditLogAdapter{Log: alog},
		Roles: roles,
	})
	if err != nil {
		ls.Close(ctx)
		return nil, fmt.Errorf("buildq.New: %w", err)
	}
	ls.buildQueue = bq

	winCtrl, err := buildq.NewExclusiveWindowController(ctx, buildq.WindowControllerConfig{
		Caps:         caps,
		Location:     time.UTC,
		PollInterval: 25 * time.Millisecond,
	}, buildq.WindowControllerDeps{
		Queue:     bq,
		Registry:  settingsReg,
		Turns:     loadWindowTurnAdapter{sched: turnSched},
		Publisher: hub,
		AuditLog:  alog,
		Roles:     roles,
	})
	if err != nil {
		ls.Close(ctx)
		return nil, fmt.Errorf("buildq.NewExclusiveWindowController: %w", err)
	}
	ls.windowCtrl = winCtrl

	apiSrv, err := api.NewServer(api.Config{
		Profile: prof,
		RateLimit: api.RateLimitConfig{
			MemberRPC:     api.LimitRule{Limit: 10_000, Window: 10 * time.Second},
			ThreadMessage: api.LimitRule{Limit: 500, Window: 10 * time.Second},
			WallSnapshot:  api.LimitRule{Limit: 600, Window: time.Minute},
			LoginStart:    api.LimitRule{Limit: 600, Window: time.Hour},
			TestCheck:     api.LimitRule{Limit: 600, Window: 10 * time.Minute},
		},
	}, api.Deps{
		Store:         st,
		Tokens:        verifier,
		Roles:         roles,
		Audit:         api.NewAuditLogSink(alog),
		Logger:        slog.New(slog.DiscardHandler),
		StreamHandler: hub.Handler(),
		Health: &api.HealthConfig{
			BootID:  bootID,
			Version: "loadtest",
			Store:   st,
		},
	})
	if err != nil {
		ls.Close(ctx)
		return nil, fmt.Errorf("api.NewServer: %w", err)
	}
	ls.apiSrv = apiSrv

	buildHandler := buildq.NewConnectHandler(bq)
	adminHandler := &loadAdminHandler{
		caps:       caps,
		windowCtrl: winCtrl,
		buildQueue: bq,
	}
	apiSrv.Register(func(cs *connect.Server) {
		guildhallv1connect.RegisterThreadServiceHandler(cs, relaySvc)
		guildhallv1connect.RegisterBuildServiceHandler(cs, buildHandler)
		guildhallv1connect.RegisterAdminServiceHandler(cs, adminHandler)
	})

	ls.httpSrv = httptest.NewServer(apiSrv.Handler())
	return ls, nil
}

func (ls *loadStack) Close(ctx context.Context) {
	if ls.httpSrv != nil {
		ls.httpSrv.Close()
	}
	if ls.turnSched != nil {
		_ = ls.turnSched.Close(ctx)
	}
	if ls.buildQueue != nil {
		_ = ls.buildQueue.Close()
	}
	if ls.streamHub != nil {
		_ = ls.streamHub.Close()
	}
	if ls.auditLog != nil {
		_ = ls.auditLog.Close()
	}
	if ls.store != nil {
		_ = ls.store.Close()
	}
	if ls.tempDir != "" {
		_ = removeTempDirSafely(ls.tempDir)
	}
}

func seedLoadWorkspace(
	ctx context.Context,
	st *store.Store,
	v *staticTokenVerifier,
	wv *staticWallVerifier,
) ([]memberFixture, string, string, error) {
	nowMs := time.Now().UTC().UnixMilli()
	members := make([]memberFixture, 0, 10)
	clientKinds := []identity.ClientKind{
		identity.ClientKindMacOS,
		identity.ClientKindIOS,
		identity.ClientKindH5,
	}

	err := st.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx,
			`INSERT INTO organization (id, name, kind, created_at) VALUES (?, 'LoadTest Org', 'company', ?)`,
			loadOrgID, nowMs); err != nil {
			return fmt.Errorf("seed org: %w", err)
		}
		if _, err := w.ExecContext(ctx,
			`INSERT INTO project (id, org_id, name, stage, default_backend, created_at) VALUES (?, ?, 'LoadTest Project', 'active', 'hermes', ?)`,
			loadProjID, loadOrgID, nowMs); err != nil {
			return fmt.Errorf("seed project: %w", err)
		}
		if _, err := w.ExecContext(ctx,
			`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES (?, 'ou_load_admin', 'Load Admin', 'en', 'active')`,
			loadAdminID); err != nil {
			return fmt.Errorf("seed admin: %w", err)
		}
		if _, err := w.ExecContext(ctx,
			`INSERT INTO role_grant (member_id, role, scope, granted_by, at) VALUES (?, 'super_admin', 'all', 'system', ?)`,
			loadAdminID, nowMs); err != nil {
			return fmt.Errorf("seed admin role: %w", err)
		}
		if _, err := w.ExecContext(ctx,
			`INSERT INTO project_member (project_id, member_id) VALUES (?, ?)`,
			loadProjID, loadAdminID); err != nil {
			return fmt.Errorf("seed admin project_member: %w", err)
		}

		for i := 0; i < 10; i++ {
			memID := fmt.Sprintf("mem_01LOADTEST0000000000%02d", i)
			name := fmt.Sprintf("Member %02d", i+1)
			if _, err := w.ExecContext(ctx,
				`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES (?, ?, ?, 'en', 'active')`,
				memID, fmt.Sprintf("ou_load_%02d", i), name); err != nil {
				return fmt.Errorf("seed member %d: %w", i, err)
			}
			role := "developer"
			if i == 0 {
				role = "lead"
			}
			if _, err := w.ExecContext(ctx,
				`INSERT INTO role_grant (member_id, role, scope, granted_by, at) VALUES (?, ?, ?, 'system', ?)`,
				memID, role, "project:"+loadProjID, nowMs); err != nil {
				return fmt.Errorf("seed role %d: %w", i, err)
			}
			if _, err := w.ExecContext(ctx,
				`INSERT INTO project_member (project_id, member_id) VALUES (?, ?)`,
				loadProjID, memID); err != nil {
				return fmt.Errorf("seed project_member %d: %w", i, err)
			}

			mf := memberFixture{MemberID: memID, Name: name}
			for d := 0; d < 3; d++ {
				devID := fmt.Sprintf("dev_load_%02d_%d", i, d)
				tok := fmt.Sprintf("tok_load_%02d_%d", i, d)
				ck := clientKinds[d%len(clientKinds)]
				v.add(tok, identity.Session{
					MemberID:   memID,
					DeviceID:   devID,
					ClientKind: ck,
				})
				mf.Devices = append(mf.Devices, deviceFixture{
					DeviceID: devID,
					Token:    tok,
					Kind:     ck,
				})
			}
			members = append(members, mf)
		}
		return nil
	})
	if err != nil {
		return nil, "", "", err
	}

	adminTok := "tok_load_admin"
	v.add(adminTok, identity.Session{
		MemberID:   loadAdminID,
		DeviceID:   "dev_load_admin",
		ClientKind: identity.ClientKindMacOS,
	})

	wallTok := "wtok_load_wall_01"
	wv.tokens[wallTok] = stream.WallSession{
		WallID:   "wall_load_01",
		Language: "en",
		Device: &v1.WallDevice{
			Id:    "wall_load_01",
			Name:  "Team TV Wall",
			Scope: "project:" + loadProjID,
			Mode:  v1.WallMode_WALL_MODE_FULL,
		},
	}

	return members, adminTok, wallTok, nil
}

// ---------- In-Process Adapters & Concurrency Tracker ----------

type adapterConcurrencyTracker struct {
	mu              sync.Mutex
	activeTurns     int
	activeExecutors int
	activeCodexACP  int
	peakTurns       int
	peakExecutors   int
	peakCodexACP    int
	completedTotal  int64
	completedHermes int64
	completedClaude int64
	completedCodex  int64
	completedACP    int64
}

func (t *adapterConcurrencyTracker) enter(kind string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.activeTurns++
	if t.activeTurns > t.peakTurns {
		t.peakTurns = t.activeTurns
	}
	if kind != adapters.KindHermes {
		t.activeExecutors++
		if t.activeExecutors > t.peakExecutors {
			t.peakExecutors = t.activeExecutors
		}
	}
	if kind == adapters.KindCodex || kind == adapters.KindACP {
		t.activeCodexACP++
		if t.activeCodexACP > t.peakCodexACP {
			t.peakCodexACP = t.activeCodexACP
		}
	}
}

func (t *adapterConcurrencyTracker) leave(kind string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.activeTurns--
	if kind != adapters.KindHermes {
		t.activeExecutors--
	}
	if kind == adapters.KindCodex || kind == adapters.KindACP {
		t.activeCodexACP--
	}
	t.completedTotal++
	switch kind {
	case adapters.KindHermes:
		t.completedHermes++
	case adapters.KindClaudeCode:
		t.completedClaude++
	case adapters.KindCodex:
		t.completedCodex++
	case adapters.KindACP:
		t.completedACP++
	}
}

type loadtestAdapter struct {
	kind    string
	tracker *adapterConcurrencyTracker
	holdDur time.Duration

	mu      sync.Mutex
	streams map[string]chan adapters.AdapterEvent
	cancels map[string]context.CancelFunc
}

func newLoadtestAdapter(kind string, tracker *adapterConcurrencyTracker, hold time.Duration) *loadtestAdapter {
	if hold <= 0 {
		hold = 50 * time.Millisecond
	}
	return &loadtestAdapter{
		kind:    kind,
		tracker: tracker,
		holdDur: hold,
		streams: make(map[string]chan adapters.AdapterEvent),
		cancels: make(map[string]context.CancelFunc),
	}
}

func (a *loadtestAdapter) Kind() string { return a.kind }

func (a *loadtestAdapter) Capabilities() adapters.Caps {
	return adapters.Caps{
		Steer:          a.kind != adapters.KindACP,
		Resume:         true,
		RunsPerProcess: 1,
		ProcessScope:   adapters.ProcessScopeSession,
	}
}

func (a *loadtestAdapter) EnsureSession(_ context.Context, spec adapters.SessionSpec) (adapters.SessionRef, error) {
	return adapters.SessionRef{
		ID:       a.kind + "_sess_" + spec.ThreadID,
		ThreadID: spec.ThreadID,
		OrgID:    spec.OrgID,
		Profile:  spec.Profile,
	}, nil
}

func (a *loadtestAdapter) StartTurn(ctx context.Context, ref adapters.SessionRef, input adapters.TurnInput) (adapters.TurnHandle, error) {
	turnID := input.TurnID
	if turnID == "" {
		turnID = "trn_" + ulid.Make().String()
	}
	evCh := make(chan adapters.AdapterEvent, 16)
	runCtx, cancel := context.WithCancel(ctx)

	a.mu.Lock()
	a.streams[turnID] = evCh
	a.cancels[turnID] = cancel
	a.mu.Unlock()

	a.tracker.enter(a.kind)
	go func() {
		defer func() {
			a.tracker.leave(a.kind)
			a.mu.Lock()
			delete(a.streams, turnID)
			delete(a.cancels, turnID)
			a.mu.Unlock()
			close(evCh)
		}()

		evCh <- adapters.AdapterEvent{
			Kind: "agent.text.delta",
			Payload: &v1.AgentText{
				TurnId: turnID,
				ItemId: "txt_" + turnID,
				Text:   fmt.Sprintf("[%s] working on request: ", a.kind),
			},
		}

		timer := time.NewTimer(a.holdDur)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-runCtx.Done():
			evCh <- adapters.AdapterEvent{
				Kind: "turn.ended",
				Payload: &v1.TurnPayload{
					Turn: &v1.Turn{Id: turnID, State: v1.TurnState_TURN_STATE_STOPPED},
				},
				Outcome: &adapters.TurnOutcome{State: "stopped"},
			}
			return
		}

		evCh <- adapters.AdapterEvent{
			Kind: "agent.text.delta",
			Payload: &v1.AgentText{
				TurnId: turnID,
				ItemId: "txt_" + turnID,
				Text:   "completed cleanly.",
			},
		}
		evCh <- adapters.AdapterEvent{
			Kind: "agent.usage",
			Usage: &adapters.Usage{
				TokensIn:  120,
				TokensOut: 48,
			},
		}
		evCh <- adapters.AdapterEvent{
			Kind: "turn.ended",
			Payload: &v1.TurnPayload{
				Turn: &v1.Turn{Id: turnID, State: v1.TurnState_TURN_STATE_COMPLETED},
			},
			Outcome: &adapters.TurnOutcome{State: "completed"},
		}
	}()

	return adapters.TurnHandle{
		TurnID:  turnID,
		Session: ref,
	}, nil
}

func (a *loadtestAdapter) Steer(_ context.Context, _ adapters.TurnHandle, _ string) error { return nil }

func (a *loadtestAdapter) Interrupt(_ context.Context, h adapters.TurnHandle) error {
	a.mu.Lock()
	cancel := a.cancels[h.TurnID]
	a.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return nil
}

func (a *loadtestAdapter) Events(h adapters.TurnHandle) <-chan adapters.AdapterEvent {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.streams[h.TurnID]
}

func (a *loadtestAdapter) Hibernate(_ context.Context, _ adapters.SessionRef) error { return nil }
func (a *loadtestAdapter) Close(_ context.Context, _ adapters.SessionRef) error     { return nil }
func (a *loadtestAdapter) StopIdle(_ context.Context, _ time.Duration) int          { return 0 }

// ---------- Supporting Adapters ----------

type staticTokenVerifier struct {
	mu       sync.RWMutex
	sessions map[string]identity.Session
}

func newStaticTokenVerifier() *staticTokenVerifier {
	return &staticTokenVerifier{sessions: make(map[string]identity.Session)}
}

func (v *staticTokenVerifier) add(tok string, sess identity.Session) {
	v.mu.Lock()
	v.sessions[tok] = sess
	v.mu.Unlock()
}

func (v *staticTokenVerifier) VerifyAccessToken(_ context.Context, rawToken string) (identity.Session, error) {
	v.mu.RLock()
	sess, ok := v.sessions[rawToken]
	v.mu.RUnlock()
	if !ok {
		return identity.Session{}, api.ErrUnauthenticated(api.ReasonTokenExpired, "unknown loadtest token")
	}
	return sess, nil
}

type staticWallVerifier struct {
	tokens map[string]stream.WallSession
}

func (w *staticWallVerifier) VerifyWallToken(_ context.Context, raw string) (stream.WallSession, error) {
	ws, ok := w.tokens[raw]
	if !ok {
		return stream.WallSession{}, api.ErrUnauthenticated(api.ReasonTokenExpired, "unknown wall token")
	}
	return ws, nil
}

type loadRoleChecker struct {
	adminID string
}

func (c *loadRoleChecker) HasRole(_ context.Context, memberID string, want identity.Role, _ string) (bool, error) {
	if memberID == c.adminID {
		return true, nil
	}
	switch want {
	case identity.RoleMember, identity.RoleBuilder, identity.RoleDeveloper, identity.RoleLead:
		return true, nil
	default:
		return false, nil
	}
}

type loadWindowTurnAdapter struct {
	sched *turns.Scheduler
}

func (a loadWindowTurnAdapter) EnterExclusiveWindow(ctx context.Context, info buildq.WindowTurnInfo) {
	a.sched.EnterExclusiveWindow(ctx, turns.WindowInfo{
		Start:         info.Start,
		End:           info.End,
		StartAt:       info.StartAt,
		EndAt:         info.EndAt,
		Manual:        info.Manual,
		StartedByName: info.StartedByName,
		StartedAt:     info.StartedAt,
	})
}

func (a loadWindowTurnAdapter) LeaveExclusiveWindow(ctx context.Context) {
	a.sched.LeaveExclusiveWindow(ctx)
}

func (a loadWindowTurnAdapter) RunningCodingTurns() int { return a.sched.RunningCodingTurns() }
func (a loadWindowTurnAdapter) WindowDrained() bool     { return a.sched.WindowDrained() }

type healthyMemSampler struct{}

func (healthyMemSampler) Sample(_ context.Context) (mempressure.Sample, error) {
	return mempressure.Sample{
		At:              time.Now().UTC(),
		Pressure:        mempressure.PressureNormal,
		SwapUsedBytes:   256 * 1024 * 1024,
		CompressedBytes: 512 * 1024 * 1024,
		SwapOutBytes:    0,
	}, nil
}

type streamFanoutMetrics struct {
	mu      sync.Mutex
	samples []time.Duration
	resyncs int64
	gaps    int64
}

func (m *streamFanoutMetrics) SetConnections(int)     {}
func (m *streamFanoutMetrics) AddConnections(int)     {}
func (m *streamFanoutMetrics) SetSubscriptions(int)   {}
func (m *streamFanoutMetrics) IncEventsPublished(int) {}
func (m *streamFanoutMetrics) IncFrame(string)        {}
func (m *streamFanoutMetrics) IncResync(string)       { m.mu.Lock(); m.resyncs++; m.mu.Unlock() }
func (m *streamFanoutMetrics) IncGap()                { m.mu.Lock(); m.gaps++; m.mu.Unlock() }
func (m *streamFanoutMetrics) ObserveFanout(d time.Duration) {
	m.mu.Lock()
	m.samples = append(m.samples, d)
	m.mu.Unlock()
}

func (m *streamFanoutMetrics) p95Ms() float64 {
	m.mu.Lock()
	cp := append([]time.Duration(nil), m.samples...)
	m.mu.Unlock()
	if len(cp) == 0 {
		return 0
	}
	slices.Sort(cp)
	idx := int(float64(len(cp)-1) * 0.95)
	return float64(cp[idx]) / float64(time.Millisecond)
}

// loadAdminHandler mounts GetHubStatus and RunHeavyJobsNow for loadtest status reads and window control.
type loadAdminHandler struct {
	guildhallv1connect.UnimplementedAdminServiceHandler
	caps       limits.Caps
	windowCtrl *buildq.ExclusiveWindowController
	buildQueue *buildq.Queue
}

func (h *loadAdminHandler) GetHubStatus(ctx context.Context, _ *v1.GetHubStatusRequest) (*v1.GetHubStatusResponse, error) {
	_, qst, err := h.buildQueue.ListQueue(ctx, buildq.ListOptions{})
	if err != nil {
		return nil, err
	}
	qProto := qst.ToProto()
	return &v1.GetHubStatusResponse{
		Status: &v1.HubStatus{
			Profile: &v1.HubProfile{
				DisplayName: h.caps.DisplayName(),
				DisplayKey:  h.caps.DisplayKey(),
			},
			Queue: &v1.HubQueueStatus{
				Paused:       qProto.GetPaused(),
				PausedBy:     qProto.GetPausedBy(),
				Length:       qProto.GetLength(),
				RunningJobId: qProto.GetRunningJobId(),
			},
			Window: h.windowCtrl.Snapshot().ToProto(),
		},
	}, nil
}

func (h *loadAdminHandler) RunHeavyJobsNow(ctx context.Context, req *v1.RunHeavyJobsNowRequest) (*v1.RunHeavyJobsNowResponse, error) {
	return h.windowCtrl.HandleRunHeavyJobsNow(ctx, req)
}

func (h *loadAdminHandler) HandlerCheck() http.Handler { return nil }
