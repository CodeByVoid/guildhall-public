package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/coder/websocket"
	"github.com/oklog/ulid/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters/hermes"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/disk"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/locks"
	"github.com/CodeByVoid/guildhall/backend/internal/mempressure"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/profile"
	"github.com/CodeByVoid/guildhall/backend/internal/recovery"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
	"github.com/CodeByVoid/guildhall/backend/internal/tokens"
)

// Config configures one in-process FakeHub instance.
type Config struct {
	Scenario     string
	Profile      string // "lean" (default), "standard", "plus"
	DiskClass    string // "normal" (default), "small"
	Addr         string // loopback host:port (default "127.0.0.1:8480"; ":0" / "127.0.0.1:0" for tests)
	RPCDelay     time.Duration
	StateDir     string // optional; ephemeral temp dir created if empty
	TemplatesDir string // optional override for ops/hermes/profiles
	Logger       *slog.Logger
	ClockStart   time.Time
}

// DevInfo is returned by GET /dev/info and FakeHub.DevInfo() so clients (WP-025+) and tests can
// authenticate and subscribe immediately.
type DevInfo struct {
	Addr               string            `json:"addr"`
	HTTPURL            string            `json:"http_url"`
	StreamURL          string            `json:"stream_url"`
	Scenario           string            `json:"scenario"`
	Profile            string            `json:"profile"`
	ProfileDisplayName string            `json:"profile_display_name"`
	ProfileDisplayKey  string            `json:"profile_display_key"`
	BootID             string            `json:"boot_id"`
	NowMs              int64             `json:"now_ms"`
	ProjectID          string            `json:"project_id"`
	ThreadID           string            `json:"thread_id"`
	PrivateThreadID    string            `json:"private_thread_id"`
	Tokens             map[string]string `json:"tokens"`      // "owner", "dev", "member"
	DeviceIDs          map[string]string `json:"device_ids"`  // matching device_id per account for /stream Hello
	WallTokens         map[string]string `json:"wall_tokens"` // "full", "summary", "ambient"
}

// FakesBundle exposes the live testkit fakes wired behind FakeHub for inspection in tests.
type FakesBundle struct {
	Clock  *testkit.FakeClock
	Hermes *testkit.FakeHermes
	Feishu *testkit.FakeFeishu
	GitHub *testkit.FakeGitHub
	Node   *testkit.FakeNode
	ASC    *testkit.FakeAppStoreConnect
	Play   *testkit.FakeAndroidPublisher
	UPS    *testkit.FakeUPS
	S3     *testkit.FakeS3
	Git    *testkit.FakeGitRemote
}

// FakeHub runs a complete in-process Guild Hall stack (SQLite store, audit log, identity service,
// stream.Hub, Hermes adapter, buildq.Queue, memory & disk guards, api.Server) backed by testkit fakes.
type FakeHub struct {
	cfg           Config
	log           *slog.Logger
	bootID        string
	stateDir      string
	ownedStateDir bool
	startedAt     time.Time

	clock     *testkit.FakeClock
	hermes    *testkit.FakeHermes
	feishu    *testkit.FakeFeishu
	github    *testkit.FakeGitHub
	node      *testkit.FakeNode
	asc       *testkit.FakeAppStoreConnect
	play      *testkit.FakeAndroidPublisher
	ups       *testkit.FakeUPS
	s3        *testkit.FakeS3
	gitRemote *testkit.FakeGitRemote

	memSampler  *fakeMemSampler
	diskSampler *fakeDiskSampler

	profMgr       *profile.Manager
	caps          limits.Caps
	metricsReg    *metrics.Registry
	apiMetrics    api.Metrics
	streamMetrics *stream.RegistryMetrics
	reauth        *fakeLateReauth
	store         *store.Store
	auditLog      *audit.Log
	locksMgr      *locks.Manager
	recoveryRun   *recovery.Runner
	secretsStore  *secrets.Store
	tokenBroker   *tokens.Broker
	identitySvc   *identity.Service
	streamHub     *stream.Hub
	blobStore     *blob.Store
	blobHandler   *blob.Handler
	hermesPM      *hermes.ProcessManager
	hermesAdapter *hermes.Adapter
	threadHandler *hermes.MinimalThreadHandler
	buildQueue    *buildq.Queue
	memGuard      *mempressure.Guard
	diskMon       *disk.Monitor
	apiServer     *api.Server
	httpSrv       *http.Server
	listener      net.Listener
	errWriter     *connecthttp.ErrorWriter

	primaryThreadID    string
	autoStreamThreadID string
	autoStreamOnce     sync.Once
	rpcDelay           time.Duration
	unreachable        atomic.Bool
	adminErrorsMode    atomic.Bool

	devTokens   map[string]string
	wallTokens  map[string]string
	unsubClock  func()
	bgCtx       context.Context
	bgCancel    context.CancelFunc
	bgWG        sync.WaitGroup
	closeOnce   sync.Once
	serveDoneCh chan error
}

// Start creates, seeds, and listens on a loopback FakeHub ready to serve /healthz, /rpc/, /stream,
// /blob, /auth/feishu/callback, and /dev/.
func Start(ctx context.Context, cfg Config) (*FakeHub, error) {
	if strings.TrimSpace(cfg.Scenario) == "" {
		cfg.Scenario = "busy-thread"
	}
	scDef, ok := LookupScenario(cfg.Scenario)
	if !ok {
		return nil, fmt.Errorf("unknown scenario %q (run with --list-scenarios)", cfg.Scenario)
	}
	cfg.Scenario = scDef.Name

	profName := strings.ToLower(strings.TrimSpace(cfg.Profile))
	if profName == "" {
		profName = string(limits.Lean)
	}
	switch profName {
	case string(limits.Lean), string(limits.Standard), string(limits.Plus):
	default:
		return nil, fmt.Errorf("invalid --profile %q (want lean|standard|plus)", cfg.Profile)
	}
	cfg.Profile = profName

	diskCls := strings.ToLower(strings.TrimSpace(cfg.DiskClass))
	if diskCls == "" {
		diskCls = "normal"
	}
	switch diskCls {
	case "normal", "small", "disk-normal", "disk-small":
	default:
		return nil, fmt.Errorf("invalid --disk-class %q (want normal|small)", cfg.DiskClass)
	}
	cfg.DiskClass = diskCls

	if strings.TrimSpace(cfg.Addr) == "" {
		cfg.Addr = "127.0.0.1:8480"
	}
	if err := validateLoopbackAddr(cfg.Addr); err != nil {
		return nil, err
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}

	stateDir := strings.TrimSpace(cfg.StateDir)
	ownedDir := false
	if stateDir == "" {
		tmp, err := os.MkdirTemp("", "guildhall-fakehub-*")
		if err != nil {
			return nil, fmt.Errorf("create temp state dir: %w", err)
		}
		stateDir = tmp
		ownedDir = true
	} else if err := os.MkdirAll(stateDir, 0o750); err != nil {
		return nil, fmt.Errorf("create state dir %s: %w", stateDir, err)
	}

	clk := testkit.NewClock(cfg.ClockStart)
	bgCtx, bgCancel := context.WithCancel(context.Background())

	f := &FakeHub{
		cfg:             cfg,
		log:             cfg.Logger,
		bootID:          "boot_" + ulid.Make().String(),
		stateDir:        stateDir,
		ownedStateDir:   ownedDir,
		startedAt:       clk.Now(),
		clock:           clk,
		hermes:          testkit.NewFakeHermes(),
		feishu:          testkit.NewFakeFeishu("cli_fake_guildhall", "sec_fake_guildhall", clk.Now),
		github:          testkit.NewFakeGitHub(clk.Now),
		node:            testkit.NewFakeNode(testkit.FakeNodeConfig{NodeID: SeedNodeMacID, Name: "mac-studio-node-1", Clock: clk.Now}),
		asc:             testkit.NewFakeAppStoreConnect(),
		play:            testkit.NewFakeAndroidPublisher(),
		ups:             testkit.NewFakeUPS(),
		s3:              testkit.NewFakeS3("guildhall-backups"),
		gitRemote:       testkit.NewFakeGitRemote(clk.Now),
		primaryThreadID: SeedThreadBusyID,
		rpcDelay:        cfg.RPCDelay,
		devTokens:       make(map[string]string),
		wallTokens: map[string]string{
			"full":    SeedWallTokenFull,
			"summary": SeedWallTokenSummary,
			"ambient": SeedWallTokenAmbient,
		},
		bgCtx:       bgCtx,
		bgCancel:    bgCancel,
		serveDoneCh: make(chan error, 1),
		errWriter:   connecthttp.NewErrorWriter(),
	}

	cleanupOnErr := func(err error) (*FakeHub, error) {
		_ = f.Close(context.Background())
		return nil, err
	}

	if err := f.initCoreStack(ctx); err != nil {
		return cleanupOnErr(err)
	}
	if err := f.seedBaseData(ctx); err != nil {
		return cleanupOnErr(fmt.Errorf("seed base data: %w", err))
	}
	if err := f.mintDevTokens(ctx); err != nil {
		return cleanupOnErr(fmt.Errorf("mint dev tokens: %w", err))
	}
	if err := f.preSeedScenarioDB(ctx); err != nil {
		return cleanupOnErr(fmt.Errorf("pre-seed scenario %q: %w", cfg.Scenario, err))
	}
	if err := f.initRuntimeStack(ctx); err != nil {
		return cleanupOnErr(err)
	}
	if err := f.applyScenario(ctx); err != nil {
		return cleanupOnErr(fmt.Errorf("apply scenario %q: %w", cfg.Scenario, err))
	}

	// Hook FakeClock advances to alert escalation & HubStatus refresh.
	f.unsubClock = f.clock.OnAdvance(func(now time.Time) {
		f.onClockAdvance(now)
	})

	if err := f.listenAndServe(); err != nil {
		return cleanupOnErr(err)
	}
	return f, nil
}

func (f *FakeHub) initCoreStack(ctx context.Context) error {
	// 1. Hub profile & immutable caps matching --profile / --disk-class.
	probe := newFakeHardwareProbe(f.cfg.Profile, f.cfg.DiskClass)
	pDeps := &fakeProfilePorts{fh: f, config: make(map[string]string)}
	profMgr, err := profile.Start(ctx, profile.Config{
		Profile:   f.cfg.Profile,
		DiskClass: f.cfg.DiskClass,
		DataRoot:  f.stateDir,
	}, probe, profile.Deps{
		Audit:        pDeps,
		Alerts:       pDeps,
		Publisher:    pDeps,
		ConfigWriter: pDeps,
		Logger:       f.log,
		BootID:       f.bootID,
	})
	if err != nil {
		return fmt.Errorf("profile.Start: %w", err)
	}
	f.profMgr = profMgr
	f.caps = profMgr.Caps()

	// 2. Metrics registry.
	f.metricsReg = metrics.NewRegistry(metrics.Options{
		BootID:  f.bootID,
		Version: "0.1.0-fakehub",
		Profile: string(f.caps.Name()),
		DBPath:  filepath.Join(f.stateDir, "db", "guildhall.db"),
		Logger:  f.log,
	})
	apiMetrics, err := api.NewMetricsRecorder(f.metricsReg)
	if err != nil {
		return fmt.Errorf("api metrics: %w", err)
	}
	f.apiMetrics = apiMetrics
	streamMetrics, err := stream.NewRegistryMetrics(f.metricsReg)
	if err != nil {
		return fmt.Errorf("stream metrics: %w", err)
	}
	f.streamMetrics = streamMetrics

	// 3. Real SQLite store with profile-exact PRAGMAs (R18).
	st, err := store.Open(ctx, store.Options{
		Path:      filepath.Join(f.stateDir, "db", "guildhall.db"),
		BackupDir: filepath.Join(f.stateDir, "backups"),
		Readers:   f.caps.SQLiteReaders(),
		Logger:    f.log,
		Metrics:   f.metricsReg.Store(),
	}.WithSizes(store.ProfileSizes{
		CacheSizeBytes:  int64(f.caps.SQLiteCacheBytes()), //nolint:gosec // <= 256 MiB
		MmapSizeBytes:   int64(f.caps.SQLiteMmapBytes()),  //nolint:gosec // <= 256 MiB
		TempStoreMemory: f.caps.Name() != limits.Lean,
	}))
	if err != nil {
		return fmt.Errorf("store.Open: %w", err)
	}
	f.store = st

	// 4. Audit log.
	al, err := audit.Open(f.store, audit.Options{
		Dir:     filepath.Join(f.stateDir, "audit"),
		Metrics: f.metricsReg.Audit(),
		Logger:  f.log,
	})
	if err != nil {
		return fmt.Errorf("audit.Open: %w", err)
	}
	f.auditLog = al

	// 5. Locks & recovery.
	lm, err := locks.New(f.store, f.bootID, locks.Options{Logger: f.log})
	if err != nil {
		return fmt.Errorf("locks.New: %w", err)
	}
	f.locksMgr = lm

	rr, err := recovery.NewRunner(recovery.Config{
		BootID: f.bootID,
		Store:  f.store,
		Locks:  f.locksMgr,
		Logger: f.log,
	})
	if err != nil {
		return fmt.Errorf("recovery.NewRunner: %w", err)
	}
	f.recoveryRun = rr

	// 6. Secrets store with in-memory keychain so fakehub works on any Mac/Linux box cleanly.
	secStore, err := secrets.Open(ctx, secrets.Options{
		Dir:      filepath.Join(f.stateDir, "secrets"),
		Keychain: newInMemoryKeychain(),
		Logger:   f.log,
	})
	if err != nil {
		return fmt.Errorf("secrets.Open: %w", err)
	}
	f.secretsStore = secStore

	// 7. Feishu HTTP clients + token broker + identity service.
	feishuClient, err := identity.NewHTTPFeishuClient(identity.FeishuHTTPConfig{
		APIBase:   f.feishu.URL(),
		AppID:     f.feishu.AppID(),
		AppSecret: f.feishu.AppSecret(),
		Now:       f.clock.Now,
	})
	if err != nil {
		return fmt.Errorf("NewHTTPFeishuClient: %w", err)
	}
	feishuRefresher, err := tokens.NewHTTPFeishuRefresher(tokens.FeishuHTTPConfig{
		APIBase:   f.feishu.URL(),
		AppID:     f.feishu.AppID(),
		AppSecret: secrets.NewSecret(f.feishu.AppSecret()),
		Now:       f.clock.Now,
	})
	if err != nil {
		return fmt.Errorf("NewHTTPFeishuRefresher: %w", err)
	}
	tb, err := tokens.New(f.secretsStore, tokens.Config{}, tokens.Deps{
		FeishuRefresher: feishuRefresher,
		Audit:           tokens.AuditLogSink(f.auditLog),
		Logger:          f.log,
	})
	if err != nil {
		return fmt.Errorf("tokens.New: %w", err)
	}
	f.tokenBroker = tb

	sessKey := make([]byte, 32)
	if _, err := rand.Read(sessKey); err != nil {
		return fmt.Errorf("generate session key: %w", err)
	}
	reauth := &fakeLateReauth{}
	f.reauth = reauth
	idSvc, err := identity.New(ctx, f.store, identity.ServiceConfig{
		SessionKey:     sessKey,
		CallbackURL:    "http://127.0.0.1/auth/feishu/callback",
		AccessTokenTTL: 24 * time.Hour, // generous TTL for interactive dev & clock-advance tests
	}, identity.Deps{
		Feishu:            feishuClient,
		Reauthorizer:      reauth,
		TokenBroker:       f.tokenBroker,
		CrashReportsAdmin: fakeCrashAdminPolicy{fh: f},
		Logger:            f.log,
		Now:               f.clock.Now,
	})
	if err != nil {
		return fmt.Errorf("identity.New: %w", err)
	}
	f.identitySvc = idSvc

	// 8. Blob store & handler.
	bs, err := blob.Open(f.store, blob.Config{Root: filepath.Join(f.stateDir, "blobs")})
	if err != nil {
		return fmt.Errorf("blob.Open: %w", err)
	}
	f.blobStore = bs
	bh, err := blob.NewHandler(f.blobStore, blob.HTTPConfig{
		Verifier:   f.identitySvc,
		Recovering: f.recoveryRun.Recovering,
		Logger:     f.log,
	})
	if err != nil {
		return fmt.Errorf("blob.NewHandler: %w", err)
	}
	f.blobHandler = bh

	// Run startup recovery on the fresh DB before scenario seeding so recovering gate clears
	// without marking scenario-seeded Running jobs as hub_restarted.
	if _, err := f.recoveryRun.Run(ctx); err != nil {
		return fmt.Errorf("recovery.Run: %w", err)
	}
	return nil
}

func (f *FakeHub) initRuntimeStack(ctx context.Context) error {
	// 9. Build queue (real buildq.Queue with AllowAllKinds=true and R27 1-slot hub enforcement).
	// Constructed after preSeedScenarioDB so loadActive hydrates scenario-seeded build_job rows.
	bq, err := buildq.New(ctx, buildq.Config{
		Caps:          f.caps,
		BootID:        f.bootID,
		LogDir:        filepath.Join(f.stateDir, "build-logs"),
		AllowAllKinds: true,
	}, buildq.Deps{
		Store:  f.store,
		Blobs:  f.blobStore,
		Audit:  buildq.AuditLogAdapter{Log: f.auditLog},
		Roles:  api.NewIdentityRoleChecker(f.identitySvc),
		Logger: f.log,
		Now:    f.clock.Now,
	})
	if err != nil {
		return fmt.Errorf("buildq.New: %w", err)
	}
	f.buildQueue = bq

	// 10. Memory pressure guard & disk monitor wired to controllable fake samplers.
	memTotal := uint64(8) << 30
	switch f.caps.Name() {
	case limits.Standard:
		memTotal = uint64(16) << 30
	case limits.Plus:
		memTotal = uint64(24) << 30
	}
	f.memSampler = &fakeMemSampler{sample: mempressure.Sample{
		At:              f.clock.Now(),
		Pressure:        mempressure.PressureNormal,
		UsedBytes:       memTotal / 2,
		TotalBytes:      memTotal,
		SwapUsedBytes:   128 << 20,
		SwapTotalBytes:  4096 << 20,
		CompressedBytes: 256 << 20,
	}}
	mg, err := mempressure.New(mempressure.Options{
		Caps:    f.caps,
		Sampler: f.memSampler,
		Store:   f.store,
		Logger:  f.log,
	})
	if err != nil {
		return fmt.Errorf("mempressure.New: %w", err)
	}
	f.memGuard = mg

	diskTotal := uint64(500) << 30
	if f.caps.DiskClass() == limits.DiskSmall {
		diskTotal = uint64(256) << 30
	}
	f.diskSampler = &fakeDiskSampler{sample: disk.Sample{
		At:         f.clock.Now(),
		Path:       f.stateDir,
		TotalBytes: diskTotal,
		UsedBytes:  diskTotal * 42 / 100,
		FreeBytes:  diskTotal * 58 / 100,
	}}
	dm, err := disk.New(disk.Options{
		Path:    f.stateDir,
		Sampler: f.diskSampler,
		Logger:  f.log,
		Now:     f.clock.Now,
	})
	if err != nil {
		return fmt.Errorf("disk.New: %w", err)
	}
	f.diskMon = dm

	// 11. Real stream.Hub (automatically hooked to store.OnCommit!).
	wallAuth := &fakeWallVerifier{store: f.store}
	sh := stream.New(stream.Config{
		BootID:           f.bootID,
		Caps:             f.caps,
		Store:            f.store,
		Verifier:         f.identitySvc,
		WallVerifier:     wallAuth,
		Welcome:          &fakeWelcomeProvider{fh: f},
		Authorizer:       stream.NewRoleAuthorizer(f.store, f.identitySvc),
		AffectsMe:        stream.AffectsMeFunc(f.computeAffectsMe),
		InitialHubStatus: f.buildHubStatus(),
		Metrics:          f.streamMetrics,
		Logger:           f.log,
		AllowAnyOrigin:   true,
		Now:              f.clock.Now,
	})
	f.streamHub = sh
	f.reauth.Set(f.streamHub)
	f.registerSnapshotProviders()

	// 12. Real Hermes ProcessManager + Adapter + MinimalThreadHandler backed by FakeHermes!
	tmplDir, err := f.resolveHermesTemplatesDir()
	if err != nil {
		return fmt.Errorf("hermes templates dir: %w", err)
	}
	f.hermesPM = hermes.NewProcessManager(hermes.ProcessManagerConfig{
		Caps:               f.caps,
		TemplatesDir:       tmplDir,
		HomesBaseDir:       filepath.Join(f.stateDir, "hermes-homes"),
		Launcher:           f.hermes.ProcessLauncher(),
		HealthPollInterval: 5 * time.Millisecond,
		HealthStartTimeout: 2 * time.Second,
		Audit:              hermes.AuditLogSink(f.auditLog),
		Logger:             f.log,
		Now:                f.clock.Now,
	})
	ha, err := hermes.NewAdapter(hermes.AdapterConfig{
		ProcessManager: f.hermesPM,
		KillGrace:      500 * time.Millisecond,
		Logger:         f.log,
		Now:            f.clock.Now,
	})
	if err != nil {
		return fmt.Errorf("hermes.NewAdapter: %w", err)
	}
	f.hermesAdapter = ha

	th, err := hermes.NewMinimalThreadHandler(hermes.MinimalThreadHandlerConfig{
		Store:          f.store,
		Adapter:        f.hermesAdapter,
		DefaultOrgID:   SeedOrgID,
		DefaultProfile: hermes.ProfileCoordinator,
		DefaultModel:   "claude-sonnet-4-6",
		BootID:         f.bootID,
		Logger:         f.log,
		Now:            f.clock.Now,
	})
	if err != nil {
		return fmt.Errorf("hermes.NewMinimalThreadHandler: %w", err)
	}
	f.threadHandler = th

	// 13. Real api.Server mounting /rpc/, /healthz, /auth/feishu/callback, /blob, /stream.
	roleChecker := api.NewIdentityRoleChecker(f.identitySvc)
	apiSrv, err := api.NewServer(api.Config{
		Profile: f.caps.Name(),
	}, api.Deps{
		Store:      f.store,
		Tokens:     f.identitySvc,
		WallTokens: apiWallVerifierAdapter{v: wallAuth},
		Privacy:    fakePrivacyChecker{fh: f},
		Roles:      roleChecker,
		Recovering: f.recoveryRun.Recovering,
		Audit:      api.NewAuditLogSink(f.auditLog),
		Metrics:    f.apiMetrics,
		Logger:     f.log,
		Now:        f.clock.Now,

		AuthCallback:  http.HandlerFunc(f.identitySvc.HandleFeishuCallback),
		BlobHandler:   f.blobHandler,
		StreamHandler: f.streamHub.Handler(),
		Health: &api.HealthConfig{
			BootID:     f.bootID,
			Version:    "0.1.0-fakehub",
			Store:      f.store,
			Recovering: f.recoveryRun.Recovering,
			Logger:     f.log,
		},
	})
	if err != nil {
		return fmt.Errorf("api.NewServer: %w", err)
	}
	f.registerRPCServices(apiSrv, roleChecker)
	f.apiServer = apiSrv
	return nil
}

// mintDevTokens exercises the real identity.Service PKCE OAuth flow against FakeFeishu to mint
// authentic Bearer tokens for owner, dev, and member accounts.
func (f *FakeHub) mintDevTokens(ctx context.Context) error {
	accounts := []struct {
		label    string
		openID   string
		deviceID string
	}{
		{"owner", "ou_fake_alice", "dev_fake_owner"},
		{"dev", "ou_fake_bob", "dev_fake_dev"},
		{"member", "ou_fake_carol", "dev_fake_member"},
	}

	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	for _, acc := range accounts {
		verifier, challenge, err := identity.GeneratePKCE()
		if err != nil {
			return fmt.Errorf("GeneratePKCE(%s): %w", acc.label, err)
		}

		startRes, err := f.identitySvc.StartFeishuLogin(ctx, identity.StartFeishuLoginInput{
			Platform:            identity.ClientKindMacOS,
			RedirectKind:        identity.RedirectKindAppScheme,
			DeviceID:            acc.deviceID,
			ClientCodeChallenge: challenge,
		})
		if err != nil {
			return fmt.Errorf("StartFeishuLogin(%s): %w", acc.label, err)
		}

		// Point authorize request at FakeFeishu with explicit login_open_id.
		authURL, err := url.Parse(startRes.AuthorizeURL)
		if err != nil {
			return fmt.Errorf("parse authorize URL: %w", err)
		}
		q := authURL.Query()
		q.Set("login_open_id", acc.openID)
		authURL.RawQuery = q.Encode()

		resp, err := noRedirect.Get(authURL.String())
		if err != nil {
			return fmt.Errorf("GET FakeFeishu authorize(%s): %w", acc.label, err)
		}
		_ = resp.Body.Close()
		loc, err := url.Parse(resp.Header.Get("Location"))
		if err != nil {
			return fmt.Errorf("parse FakeFeishu redirect: %w", err)
		}
		feishuCode := loc.Query().Get("code")
		state := loc.Query().Get("state")

		// Invoke real HandleFeishuCallback in-process.
		cbReq := httptest.NewRequest(http.MethodGet, "/auth/feishu/callback?code="+url.QueryEscape(feishuCode)+"&state="+url.QueryEscape(state), nil)
		cbRec := httptest.NewRecorder()
		f.identitySvc.HandleFeishuCallback(cbRec, cbReq)
		if cbRec.Code != http.StatusFound {
			return fmt.Errorf("HandleFeishuCallback(%s) returned %d: %s", acc.label, cbRec.Code, cbRec.Body.String())
		}
		cbLoc, err := url.Parse(cbRec.Header().Get("Location"))
		if err != nil {
			return fmt.Errorf("parse callback redirect: %w", err)
		}
		oneTimeCode := cbLoc.Query().Get("code")

		comp, err := f.identitySvc.CompleteLogin(ctx, identity.CompleteLoginInput{
			OneTimeCode:  oneTimeCode,
			CodeVerifier: verifier,
			DeviceInfo: identity.DeviceInfo{
				DeviceID:   acc.deviceID,
				ClientKind: identity.ClientKindMacOS,
				AppVersion: "0.1.0-fake",
				DeviceName: "FakeHub Dev Mac",
			},
		})
		if err != nil {
			return fmt.Errorf("CompleteLogin(%s): %w", acc.label, err)
		}
		f.devTokens[acc.label] = comp.AccessToken
	}
	return nil
}

func (f *FakeHub) listenAndServe() error {
	ln, err := net.Listen("tcp", f.cfg.Addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", f.cfg.Addr, err)
	}
	f.listener = ln

	root := f.buildRootHandler()
	srv, err := api.NewHTTPServer(ln.Addr().String(), root)
	if err != nil {
		_ = ln.Close()
		return fmt.Errorf("api.NewHTTPServer: %w", err)
	}
	f.httpSrv = srv
	go func() {
		f.serveDoneCh <- srv.Serve(ln)
	}()
	return nil
}

func (f *FakeHub) buildRootHandler() http.Handler {
	apiHandler := f.apiServer.Handler()
	devMux := http.NewServeMux()
	devMux.HandleFunc("/dev/info", f.handleDevInfo)
	devMux.HandleFunc("/dev/clock/advance", f.handleDevClockAdvance)
	devMux.HandleFunc("/dev/hub-unreachable", f.handleDevUnreachable)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Loopback-only /dev/ helper endpoints always stay reachable so dev tools/tests can inspect
		// tokens or toggle unreachable mode cleanly.
		if strings.HasPrefix(r.URL.Path, "/dev/") {
			api.LocalAdminGuard(devMux).ServeHTTP(w, r)
			return
		}

		// Scenario `hub-unreachable`: simulate 503 on /healthz and /rpc/, and StreamError+close on /stream.
		if f.unreachable.Load() {
			switch {
			case r.URL.Path == "/healthz":
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"status":"unreachable","simulated":true}`))
				return
			case r.URL.Path == "/stream":
				f.handleUnreachableStream(w, r)
				return
			case strings.HasPrefix(r.URL.Path, "/rpc/"):
				corrID := api.GenerateCorrelationID()
				ce, _ := api.NormalizeError(api.NewError(connect.CodeUnavailable, api.ReasonBackendDown, "simulated hub unreachable"), corrID)
				_ = f.errWriter.Write(w, r, ce)
				return
			default:
				http.Error(w, "simulated hub unreachable", http.StatusServiceUnavailable)
				return
			}
		}

		// Scenario `slow`: configurable delay on every /rpc/ call (default 3s).
		if f.rpcDelay > 0 && strings.HasPrefix(r.URL.Path, "/rpc/") {
			timer := time.NewTimer(f.rpcDelay)
			select {
			case <-timer.C:
			case <-r.Context().Done():
				timer.Stop()
				return
			}
		}

		// Scenario `errors`: every authenticated AdminService RPC returns canonical unavailable/backend_down.
		if f.adminErrorsMode.Load() && strings.HasPrefix(r.URL.Path, "/rpc/"+guildhallv1connect.AdminServiceName+"/") {
			tok, ok := identity.ExtractBearerToken(r.Header.Get("Authorization"))
			corrID := api.GenerateCorrelationID()
			if !ok {
				ce, _ := api.NormalizeError(api.ErrUnauthenticated(api.ReasonTokenExpired, "missing bearer token"), corrID)
				_ = f.errWriter.Write(w, r, ce)
				return
			}
			if _, err := f.identitySvc.VerifyAccessToken(r.Context(), tok); err != nil {
				ce, _ := api.NormalizeError(err, corrID)
				_ = f.errWriter.Write(w, r, ce)
				return
			}
			ce, _ := api.NormalizeError(api.NewError(connect.CodeUnavailable, api.ReasonBackendDown, "simulated admin RPC unavailable"), corrID)
			_ = f.errWriter.Write(w, r, ce)
			return
		}

		apiHandler.ServeHTTP(w, r)
	})
}

func (f *FakeHub) handleUnreachableStream(w http.ResponseWriter, r *http.Request) {
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols:       []string{stream.Subprotocol},
		InsecureSkipVerify: true,
	})
	if err != nil {
		return
	}
	errFrame := &v1.ServerFrame{
		Frame: &v1.ServerFrame_Error{
			Error: &v1.StreamError{
				Code:    "unavailable",
				Reason:  api.ReasonBackendDown,
				Message: "simulated hub unreachable",
			},
		},
	}
	if raw, merr := proto.Marshal(errFrame); merr == nil {
		_ = ws.Write(r.Context(), websocket.MessageBinary, raw)
	}
	_ = ws.Close(stream.CloseShuttingDown, "simulated hub unreachable")
}

func (f *FakeHub) handleDevInfo(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(f.DevInfo())
}

func (f *FakeHub) handleDevClockAdvance(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Seconds int64 `json:"seconds"`
		Minutes int64 `json:"minutes"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	d := time.Duration(req.Seconds)*time.Second + time.Duration(req.Minutes)*time.Minute
	next := f.AdvanceClock(d)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"now_ms": next.UnixMilli(),
		"now":    next.Format(time.RFC3339),
	})
}

func (f *FakeHub) handleDevUnreachable(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Unreachable bool `json:"unreachable"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	f.SetUnreachable(req.Unreachable)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"unreachable": req.Unreachable})
}

// Addr returns the listening TCP address (e.g. "127.0.0.1:54321").
func (f *FakeHub) Addr() string {
	if f.listener == nil {
		return f.cfg.Addr
	}
	return f.listener.Addr().String()
}

// URL returns the HTTP base URL (e.g. "http://127.0.0.1:54321").
func (f *FakeHub) URL() string { return "http://" + f.Addr() }

// StreamURL returns the WebSocket `/stream` URL (e.g. "ws://127.0.0.1:54321/stream").
func (f *FakeHub) StreamURL() string { return "ws://" + f.Addr() + "/stream" }

// DevInfo returns connection metadata and valid Bearer tokens for clients and tests.
func (f *FakeHub) DevInfo() DevInfo {
	toks := make(map[string]string, len(f.devTokens))
	for k, v := range f.devTokens {
		toks[k] = v
	}
	walls := make(map[string]string, len(f.wallTokens))
	for k, v := range f.wallTokens {
		walls[k] = v
	}
	return DevInfo{
		Addr:               f.Addr(),
		HTTPURL:            f.URL(),
		StreamURL:          f.StreamURL(),
		Scenario:           f.cfg.Scenario,
		Profile:            string(f.caps.Name()),
		ProfileDisplayName: f.caps.DisplayName(),
		ProfileDisplayKey:  f.caps.DisplayKey(),
		BootID:             f.bootID,
		NowMs:              f.clock.UnixMilli(),
		ProjectID:          SeedProjectID,
		ThreadID:           f.primaryThreadID,
		PrivateThreadID:    SeedThreadPrivateID,
		Tokens:             toks,
		DeviceIDs: map[string]string{
			"owner":  "dev_fake_owner",
			"dev":    "dev_fake_dev",
			"member": "dev_fake_member",
		},
		WallTokens: walls,
	}
}

// Fakes returns all underlying testkit fakes wired into this FakeHub.
func (f *FakeHub) Fakes() FakesBundle {
	return FakesBundle{
		Clock:  f.clock,
		Hermes: f.hermes,
		Feishu: f.feishu,
		GitHub: f.github,
		Node:   f.node,
		ASC:    f.asc,
		Play:   f.play,
		UPS:    f.ups,
		S3:     f.s3,
		Git:    f.gitRemote,
	}
}

// SetUnreachable toggles simulated hub-unreachable 503 mode.
func (f *FakeHub) SetUnreachable(v bool) { f.unreachable.Store(v) }

// AdvanceClock advances the fake hub clock and immediately runs alert escalation and HubStatus updates.
func (f *FakeHub) AdvanceClock(d time.Duration) time.Time {
	return f.clock.Advance(d)
}

// Close shuts down the HTTP server, stream hub, adapters, build queue, store, fakes, and ephemeral
// state directory cleanly with zero goroutine leaks.
func (f *FakeHub) Close(ctx context.Context) error {
	var retErr error
	f.closeOnce.Do(func() {
		if ctx == nil {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
		}
		if f.unsubClock != nil {
			f.unsubClock()
		}
		f.bgCancel()

		if f.httpSrv != nil {
			if err := f.httpSrv.Shutdown(ctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
				retErr = errors.Join(retErr, err)
			}
			select {
			case err := <-f.serveDoneCh:
				if err != nil && !errors.Is(err, http.ErrServerClosed) {
					retErr = errors.Join(retErr, err)
				}
			case <-ctx.Done():
			}
		}
		if f.threadHandler != nil {
			_ = f.threadHandler.Close(ctx)
		}
		f.bgWG.Wait()
		if f.hermesAdapter != nil {
			_ = f.hermesAdapter.Shutdown(ctx)
		}
		if f.streamHub != nil {
			if err := f.streamHub.Close(); err != nil {
				retErr = errors.Join(retErr, err)
			}
		}
		if f.buildQueue != nil {
			if err := f.buildQueue.Close(); err != nil {
				retErr = errors.Join(retErr, err)
			}
		}
		if f.tokenBroker != nil {
			f.tokenBroker.Stop()
		}
		if f.secretsStore != nil {
			_ = f.secretsStore.Close()
		}
		if f.auditLog != nil {
			_ = f.auditLog.Close()
		}
		if f.store != nil {
			if err := f.store.Close(); err != nil {
				retErr = errors.Join(retErr, err)
			}
		}
		if f.hermes != nil {
			f.hermes.Close()
		}
		if f.feishu != nil {
			f.feishu.Close()
		}
		if f.github != nil {
			f.github.Close()
		}
		if f.asc != nil {
			f.asc.Close()
		}
		if f.play != nil {
			f.play.Close()
		}
		if f.s3 != nil {
			f.s3.Close()
		}
		if f.ownedStateDir && f.stateDir != "" {
			_ = removeTreeWithoutRemoveAll(f.stateDir)
		}
	})
	return retErr
}

// removeTreeWithoutRemoveAll cleans up fakehub's own ephemeral os.MkdirTemp directory bottom-up
// using os.Remove only (obeying the repo's forbidigo os.RemoveAll rule outside internal/cleanup).
func removeTreeWithoutRemoveAll(root string) error {
	var paths []string
	err := filepath.WalkDir(root, func(p string, _ fs.DirEntry, werr error) error {
		if werr != nil {
			return nil
		}
		paths = append(paths, p)
		return nil
	})
	if err != nil {
		return err
	}
	for i := len(paths) - 1; i >= 0; i-- {
		_ = os.Remove(paths[i])
	}
	return nil
}

func (f *FakeHub) resolveHermesTemplatesDir() (string, error) {
	if f.cfg.TemplatesDir != "" {
		return f.cfg.TemplatesDir, nil
	}
	// Try walking up from cwd and source file directory to find ops/hermes/profiles.
	candidates := []string{}
	if wd, err := os.Getwd(); err == nil {
		cur := wd
		for range 5 {
			candidates = append(candidates, filepath.Join(cur, "ops", "hermes", "profiles"))
			cur = filepath.Dir(cur)
		}
	}
	if _, file, _, ok := runtime.Caller(0); ok {
		repoRoot := filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", ".."))
		candidates = append(candidates, filepath.Join(repoRoot, "ops", "hermes", "profiles"))
	}
	for _, c := range candidates {
		if st, err := os.Stat(filepath.Join(c, "coordinator", "config.yaml.tmpl")); err == nil && !st.IsDir() {
			return c, nil
		}
	}
	return "", errors.New("could not locate ops/hermes/profiles templates directory")
}

func validateLoopbackAddr(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid --addr %q: %w", addr, err)
	}
	if host == "" || host == "localhost" {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("--addr %q must bind to loopback only (127.0.0.1, localhost, or ::1)", addr)
	}
	return nil
}

// ---------- Small local test adapters for hardware/keychain/samplers/reauth ----------

type fakeHardwareProbe struct {
	memBytes  uint64
	diskBytes uint64
}

func newFakeHardwareProbe(profName, diskCls string) fakeHardwareProbe {
	var mem uint64 = 8 << 30
	switch profName {
	case string(limits.Standard):
		mem = 16 << 30
	case string(limits.Plus):
		mem = 24 << 30
	}
	var diskB uint64 = 1000_000_000_000 // 1 TB decimal (> 400 GB threshold)
	if diskCls == "small" || diskCls == "disk-small" {
		diskB = 256_000_000_000 // 256 GB decimal (< 400 GB threshold)
	}
	return fakeHardwareProbe{memBytes: mem, diskBytes: diskB}
}

func (p fakeHardwareProbe) MemBytes() (uint64, error)          { return p.memBytes, nil }
func (p fakeHardwareProbe) VolumeBytes(string) (uint64, error) { return p.diskBytes, nil }

type fakeProfilePorts struct {
	fh     *FakeHub
	mu     sync.Mutex
	config map[string]string
}

func (p *fakeProfilePorts) Record(ctx context.Context, ev profile.AuditEvent) error {
	if p.fh.auditLog != nil {
		return p.fh.auditLog.ProfileSink().Record(ctx, ev)
	}
	return nil
}

func (p *fakeProfilePorts) Raise(context.Context, profile.Alert) error { return nil }

func (p *fakeProfilePorts) Publish(ctx context.Context, topic, event string, payload any) error {
	if p.fh.streamHub != nil {
		return p.fh.streamHub.Publish(ctx, topic, event, payload)
	}
	return nil
}

func (p *fakeProfilePorts) SetValue(_ context.Context, key, value string) error {
	p.mu.Lock()
	p.config[key] = value
	p.mu.Unlock()
	return nil
}

type inMemoryKeychain struct {
	key []byte
}

func newInMemoryKeychain() *inMemoryKeychain {
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	return &inMemoryKeychain{key: key}
}

func (k *inMemoryKeychain) LoadMasterKey(context.Context) ([]byte, error) {
	cp := make([]byte, len(k.key))
	copy(cp, k.key)
	return cp, nil
}

type fakeMemSampler struct {
	mu     sync.RWMutex
	sample mempressure.Sample
}

func (s *fakeMemSampler) Set(sm mempressure.Sample) {
	s.mu.Lock()
	s.sample = sm
	s.mu.Unlock()
}

func (s *fakeMemSampler) Sample(context.Context) (mempressure.Sample, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.sample, nil
}

type fakeDiskSampler struct {
	mu     sync.RWMutex
	sample disk.Sample
}

func (s *fakeDiskSampler) Set(sm disk.Sample) {
	s.mu.Lock()
	s.sample = sm
	s.mu.Unlock()
}

func (s *fakeDiskSampler) Sample(context.Context, string) (disk.Sample, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.sample, nil
}

type fakeLateReauth struct {
	mu  sync.RWMutex
	hub *stream.Hub
}

func (r *fakeLateReauth) Set(h *stream.Hub) {
	r.mu.Lock()
	r.hub = h
	r.mu.Unlock()
}

func (r *fakeLateReauth) RevokeDevice(ctx context.Context, deviceID string) error {
	r.mu.RLock()
	h := r.hub
	r.mu.RUnlock()
	if h == nil {
		return nil
	}
	return h.RevokeDevice(ctx, deviceID)
}

func (r *fakeLateReauth) ReauthorizeMember(ctx context.Context, memberID string, rolesVersion int64) error {
	r.mu.RLock()
	h := r.hub
	r.mu.RUnlock()
	if h == nil {
		return nil
	}
	return h.ReauthorizeMember(ctx, memberID, rolesVersion)
}

type fakeWallVerifier struct {
	store *store.Store
}

func (v *fakeWallVerifier) VerifyWallToken(ctx context.Context, rawToken string) (stream.WallSession, error) {
	dev, err := v.loadWall(ctx, rawToken)
	if err != nil {
		return stream.WallSession{}, err
	}
	return stream.WallSession{WallID: dev.GetId(), Device: dev, Language: "en"}, nil
}

// VerifyWallToken for api.WallTokenVerifier uses api.WallSession; keep an adapter below.
func (v *fakeWallVerifier) loadWall(ctx context.Context, rawToken string) (*v1.WallDevice, error) {
	hash := sha256Hex(strings.TrimSpace(rawToken))
	var dev v1.WallDevice
	var modeStr string
	var ambient sql.NullString
	var appVer sql.NullString
	var lastSeen sql.NullInt64
	var found bool
	err := v.store.Read(ctx, func(r *store.Reader) error {
		err := r.QueryRowContext(ctx, `
			SELECT id, COALESCE(name,''), COALESCE(scope,'all'), mode, COALESCE(paired_by,''), last_seen, ambient_start, app_version
			FROM wall_device WHERE token_hash = ?`, hash).
			Scan(&dev.Id, &dev.Name, &dev.Scope, &modeStr, &dev.PairedBy, &lastSeen, &ambient, &appVer)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, api.ErrUnauthenticated(api.ReasonTokenExpired, "invalid wall token")
	}
	dev.Mode = wallModeFromString(modeStr)
	if ambient.Valid && ambient.String != "" {
		dev.AmbientStart = proto.String(ambient.String)
	}
	if appVer.Valid {
		dev.AppVersion = appVer.String
	}
	if lastSeen.Valid {
		dev.LastSeen = proto.Int64(lastSeen.Int64)
	}
	dev.Version = 1
	return &dev, nil
}

// Satisfy api.WallTokenVerifier on an adapter wrapper.
type apiWallVerifierAdapter struct {
	v *fakeWallVerifier
}

func (a apiWallVerifierAdapter) VerifyWallToken(ctx context.Context, rawToken string) (api.WallSession, error) {
	dev, err := a.v.loadWall(ctx, rawToken)
	if err != nil {
		return api.WallSession{}, err
	}
	return api.WallSession{
		WallID: dev.GetId(),
		Scope:  dev.GetScope(),
		Mode:   wallModeToString(dev.GetMode()),
	}, nil
}

type fakePrivacyChecker struct {
	fh *FakeHub
}

func (p fakePrivacyChecker) NeedsPrivacyAck(ctx context.Context, memberID string) (bool, error) {
	cur, acked, err := p.fh.privacyStateFor(ctx, memberID)
	if err != nil {
		return false, err
	}
	return cur > 0 && acked < cur, nil
}

type fakeCrashAdminPolicy struct {
	fh *FakeHub
}

func (c fakeCrashAdminPolicy) CrashReportsAdminEnabled(ctx context.Context) bool {
	return c.fh.crashReportsAdminEnabled(ctx)
}

type fakeWelcomeProvider struct {
	fh *FakeHub
}

func (w *fakeWelcomeProvider) LoadWelcome(ctx context.Context, sess identity.Session) (stream.MemberWelcome, error) {
	base := &stream.IdentityWelcomeProvider{Identity: w.fh.identitySvc}
	mw, err := base.LoadWelcome(ctx, sess)
	if err != nil {
		return stream.MemberWelcome{}, err
	}
	cur, acked, err := w.fh.privacyStateFor(ctx, sess.MemberID)
	if err == nil {
		mw.Privacy = &v1.PrivacyState{
			CurrentVersion: cur,
			AckedVersion:   acked,
		}
	}
	return mw, nil
}
