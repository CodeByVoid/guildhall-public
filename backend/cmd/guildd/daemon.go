package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/oklog/ulid/v2"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/config"
	"github.com/CodeByVoid/guildhall/backend/internal/disk"
	"github.com/CodeByVoid/guildhall/backend/internal/hubstatus"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/locks"
	"github.com/CodeByVoid/guildhall/backend/internal/mempressure"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/profile"
	"github.com/CodeByVoid/guildhall/backend/internal/providers"
	"github.com/CodeByVoid/guildhall/backend/internal/recovery"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
	"github.com/CodeByVoid/guildhall/backend/internal/stream/reducers"
	"github.com/CodeByVoid/guildhall/backend/internal/tokens"
	"github.com/CodeByVoid/guildhall/backend/internal/turns"
	"github.com/CodeByVoid/guildhall/backend/internal/twoperson"
)

// Timings of the main loop and watchdog (WP-013 step 4). Tests shorten them.
const (
	defaultWatchdogTimeout = 30 * time.Second
	defaultLoopInterval    = 5 * time.Second
	shutdownGrace          = 10 * time.Second
	sessionKeySecretRef    = "hub/session_key"
)

// daemon is one guildd process lifetime.
type daemon struct {
	cfg        config.Config
	configPath string
	log        *slog.Logger
	bootID     string
	version    string
	startedAt  time.Time

	watchdogTimeout time.Duration
	loopInterval    time.Duration
	onStall         func(since time.Duration)
	onListen        func(addr net.Addr) // tests learn the HTTP port here
	onMetricsListen func(addr net.Addr) // tests learn the metrics port here

	// Optional test / subsystem overrides (nil = production system implementations).
	probe             profile.Probe
	keychain          secrets.KeychainProvider
	feishuClient      identity.FeishuClient
	feishuRefresh     tokens.FeishuRefresher
	memSampler        mempressure.Sampler
	diskSampler       disk.Sampler
	turnAdapters      turns.AdapterLookup
	configWriter      profile.ConfigWriter
	watchdogAlerts    hubstatus.AlertRaiser
	queueSource       hubstatus.QueueSource
	windowSource      hubstatus.WindowSource
	upsSource         hubstatus.UPSSource
	alertsSource      hubstatus.AlertsSource
	onDutySource      hubstatus.OnDutySource
	memberImpact      hubstatus.MemberImpactSource
	statusMinInterval time.Duration
	sessionKey        []byte
	memPoll           time.Duration
	diskPoll          time.Duration
	applyMemLim       bool

	safeMode atomic.Bool

	// Wired Phase 0 & WP-130 components.
	profMgr         *profile.Manager
	caps            limits.Caps
	metricsReg      *metrics.Registry
	metricsSrv      *metrics.Server
	store           *store.Store
	auditLog        *audit.Log
	locksMgr        *locks.Manager
	recoveryRun     *recovery.Runner
	secretsStore    *secrets.Store
	tokenBroker     *tokens.Broker
	identitySvc     *identity.Service
	streamHub       *stream.Hub
	policyEng       *policy.Engine
	twoPersonMgr    *twoperson.Manager
	providersSvc    *providers.Service
	blobStore       *blob.Store
	blobHandler     *blob.Handler
	memGuard        *mempressure.Guard
	diskMon         *disk.Monitor
	drainCtrl       *hubDrainController
	killSwitch      *hubKillSwitchState
	statusAgg       *hubstatus.Aggregator
	localAdmin      *hubstatus.LocalAdminHandler
	apiServer       *api.Server
	wallPairer      *lateWallPairer
	welcomeProv     *lateWelcomeProvider
	streamWallVer   *lateStreamWallVerifier
	streamAuditHook *lateStreamAuditSink
	services        *hubServices
}

func newDaemon(cfg config.Config, logger *slog.Logger) *daemon {
	bootID := ulid.Make().String()
	d := &daemon{
		cfg:             cfg,
		log:             logger.With("boot_id", bootID),
		bootID:          bootID,
		version:         version,
		startedAt:       time.Now(),
		watchdogTimeout: defaultWatchdogTimeout,
		loopInterval:    defaultLoopInterval,
	}
	d.onStall = d.exitOnStall
	return d
}

func (d *daemon) recordWatchdogStall(since time.Duration) error {
	return writeWatchdogStallMarker(d.cfg.Hub.Root, watchdogStallMarker{
		BootID:      d.bootID,
		FiredAt:     time.Now().UTC().UnixMilli(),
		SinceLastMs: since.Milliseconds(),
		TimeoutMs:   d.watchdogTimeout.Milliseconds(),
		PID:         os.Getpid(),
	})
}

func (d *daemon) exitOnStall(since time.Duration) {
	if err := d.recordWatchdogStall(since); err != nil {
		d.log.Error("watchdog fired: failed to persist stall marker", "err", err)
	}
	d.log.Error("watchdog fired: main loop stopped ticking; exiting for launchd to restart",
		"since_last_tick", since.String(), "timeout", d.watchdogTimeout.String())
	os.Exit(exitWatchdog)
}

// Run starts every Phase 0 component in dependency order, runs start-up recovery before opening
// the HTTP listener, serves until ctx ends, and shuts down in strict reverse order.
func (d *daemon) Run(ctx context.Context) error {
	if err := d.runLifecycle(ctx); err != nil {
		return err
	}
	d.log.Info("guildd stopped")
	return nil
}

func (d *daemon) runLifecycle(ctx context.Context) (retErr error) {
	d.log.Info("guildd starting", "version", d.version, "config", d.configPath,
		"profile", d.cfg.Hub.Profile, "addr", d.cfg.HTTP.Addr)
	for _, k := range d.cfg.RemovedKeys() {
		d.log.Warn("config key removed in v6 is ignored", "key", k, "use", "P18 › Storage, archive and backups")
	}

	if err := os.MkdirAll(d.cfg.Hub.Root, 0o750); err != nil {
		return fmt.Errorf("create hub root %s: %w", d.cfg.Hub.Root, err)
	}

	// 1. Resolve hub profile and immutable caps via profile.Start BEFORE opening SQLite (Master Plan C16).
	// Deferred sinks buffer any refusal audit/hub.profile event until audit.Log and stream.Hub are ready.
	probe := d.probe
	if probe == nil {
		probe = profile.SystemProbe()
	}
	alertSink := &loggingAlertSink{log: d.log}
	deferredAudit := newDeferredProfileAudit()
	deferredPub := newDeferredProfilePublisher()
	cfgWriter := d.configWriter
	if cfgWriter == nil {
		cfgWriter = &yamlConfigWriter{path: d.configPath, log: d.log}
	}

	profMgr, err := profile.Start(ctx, profile.Config{
		Profile:   d.cfg.Hub.Profile,
		DiskClass: d.cfg.Hub.DiskClass,
		DataRoot:  d.cfg.Hub.Root,
	}, probe, profile.Deps{
		Audit:        deferredAudit,
		Alerts:       alertSink.Profile(),
		Publisher:    deferredPub,
		ConfigWriter: cfgWriter,
		Logger:       d.log,
		BootID:       d.bootID,
	})
	if err != nil {
		return fmt.Errorf("start hub profile: %w", err)
	}
	d.profMgr = profMgr
	d.caps = profMgr.Caps()
	resolved := profMgr.Resolved()

	if d.applyMemLim && os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(int64(d.caps.GoMemLimitBytes())) //nolint:gosec // <= 280 MiB
	}

	// 2. Initialize metrics registry and register component metric families.
	d.metricsReg = metrics.NewRegistry(metrics.Options{
		BootID:  d.bootID,
		Version: d.version,
		Profile: string(d.caps.Name()),
		DBPath:  d.cfg.Store.Path,
		Logger:  d.log,
	})
	apiMetrics, err := api.NewMetricsRecorder(d.metricsReg)
	if err != nil {
		return fmt.Errorf("register api metrics: %w", err)
	}
	streamMetrics, err := stream.NewRegistryMetrics(d.metricsReg)
	if err != nil {
		return fmt.Errorf("register stream metrics: %w", err)
	}
	compMetrics, err := registerComponentMetrics(d.metricsReg)
	if err != nil {
		return fmt.Errorf("register component metrics: %w", err)
	}

	// 3. Open SQLite store with the resolved profile's exact cache/mmap/reader caps (R18).
	sizes := store.ProfileSizes{
		CacheSizeBytes:  int64(d.caps.SQLiteCacheBytes()), //nolint:gosec // <= 256 MiB
		MmapSizeBytes:   int64(d.caps.SQLiteMmapBytes()),  //nolint:gosec // <= 256 MiB
		TempStoreMemory: d.caps.Name() != limits.Lean,
	}
	st, err := store.Open(ctx, store.Options{
		Path:      d.cfg.Store.Path,
		BackupDir: d.cfg.Store.BackupDir,
		Readers:   d.caps.SQLiteReaders(),
		Logger:    d.log,
		Metrics:   d.metricsReg.Store(),
	}.WithSizes(sizes))
	if err != nil {
		return fmt.Errorf("open store %s: %w", d.cfg.Store.Path, err)
	}
	d.store = st
	defer func() {
		if cerr := d.store.Close(); cerr != nil {
			retErr = errors.Join(retErr, cerr)
		}
	}()

	if err := d.recordProfileHistory(ctx, resolved); err != nil {
		return fmt.Errorf("record hub_profile_history: %w", err)
	}

	// 4. Open hash-chained audit log, record hub.started, and flush buffered profile refusal audits.
	al, err := audit.Open(d.store, audit.Options{
		Dir:     d.cfg.Audit.Dir,
		Metrics: d.metricsReg.Audit(),
		Logger:  d.log,
	})
	if err != nil {
		return fmt.Errorf("open audit log: %w", err)
	}
	d.auditLog = al
	defer func() {
		if cerr := d.auditLog.Close(); cerr != nil {
			retErr = errors.Join(retErr, cerr)
		}
	}()

	if _, err := d.auditLog.Append(ctx, audit.Entry{
		Actor:  "guildhall-hub",
		Action: "hub.started",
		Target: d.bootID,
		Details: map[string]any{
			"version":    d.version,
			"profile":    string(d.caps.Name()),
			"disk_class": string(d.caps.DiskClass()),
		},
	}); err != nil {
		return fmt.Errorf("audit hub.started: %w", err)
	}
	if err := deferredAudit.Attach(ctx, d.auditLog.ProfileSink()); err != nil {
		return fmt.Errorf("attach profile audit sink: %w", err)
	}

	// 4b. Inspect internal watchdog stall marker from previous process exit (WP-130, Master Plan C23).
	wdRaiser := d.watchdogAlerts
	if wdRaiser == nil {
		wdRaiser = alertSink.Watchdog()
	}
	if restarted, safeMode, wdErr := handleWatchdogRestartOnBoot(ctx, d.cfg.Hub.Root, d.bootID, time.Now(), wdRaiser, d.auditLog, d.log); wdErr != nil {
		d.log.Warn("watchdog restart boot handling reported error", "err", wdErr)
	} else if restarted {
		d.log.Warn("detected restart after internal watchdog stall", "safe_mode", safeMode)
		if safeMode {
			d.safeMode.Store(true)
		}
	}

	// 5. Start loopback Prometheus metrics server (shut down after stream/monitors, before audit/store).
	msrv, err := metrics.NewServer(d.cfg.Metrics.Listen, d.metricsReg, d.log)
	if err != nil {
		return fmt.Errorf("metrics server: %w", err)
	}
	mAddr, err := msrv.Start()
	if err != nil {
		return fmt.Errorf("metrics listen on %s: %w", d.cfg.Metrics.Listen, err)
	}
	d.metricsSrv = msrv
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
		defer cancel()
		if cerr := d.metricsSrv.Shutdown(shutCtx); cerr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("metrics shutdown: %w", cerr))
		}
	}()
	if d.onMetricsListen != nil {
		d.onMetricsListen(mAddr)
	}
	d.log.Info("metrics ready", "addr", mAddr.String())

	// 6. Initialize branch locks manager and start-up recovery runner (steps 1–3 & 9).
	locksMgr, err := locks.New(d.store, d.bootID, locks.Options{
		Audit:   locksAuditAdapter{d.auditLog},
		Metrics: compMetrics.locks,
		Logger:  d.log,
	})
	if err != nil {
		return fmt.Errorf("init locks manager: %w", err)
	}
	d.locksMgr = locksMgr

	recRun, err := recovery.NewRunner(recovery.Config{
		BootID: d.bootID,
		Store:  d.store,
		Locks:  d.locksMgr,
		Logger: d.log,
	})
	if err != nil {
		return fmt.Errorf("init recovery runner: %w", err)
	}
	d.recoveryRun = recRun

	// 7. Open encrypted secrets store (gracefully enters degraded secrets_locked mode if keychain is locked).
	secStore, err := secrets.Open(ctx, secrets.Options{
		Dir:      filepath.Join(d.cfg.Hub.Root, "secrets"),
		Keychain: d.keychain,
		Alerts:   alertSink.Secrets(),
		Audit:    secretsAuditAdapter{d.auditLog},
		Logger:   d.log,
	})
	if err != nil {
		return fmt.Errorf("open secrets store: %w", err)
	}
	d.secretsStore = secStore
	defer func() {
		if cerr := d.secretsStore.Close(); cerr != nil {
			retErr = errors.Join(retErr, cerr)
		}
	}()

	// 8. Wire Feishu clients, token broker, and identity service (leaving identity.Deps.Publisher nil per ADR 0070).
	feishuClient, feishuRefresher, err := d.buildFeishuClients(ctx)
	if err != nil {
		return err
	}

	tokBroker, err := tokens.New(d.secretsStore, tokens.Config{}, tokens.Deps{
		FeishuRefresher: feishuRefresher,
		Audit:           tokens.AuditLogSink(d.auditLog),
		Metrics:         compMetrics.tokens,
		Logger:          d.log,
	})
	if err != nil {
		return fmt.Errorf("init token broker: %w", err)
	}
	d.tokenBroker = tokBroker

	sessionKey, err := d.resolveSessionKey(ctx)
	if err != nil {
		return fmt.Errorf("resolve identity session key: %w", err)
	}
	defer secrets.ZeroBytes(sessionKey)

	reauth := &lateReauthorizer{}
	d.wallPairer = &lateWallPairer{}
	idSvc, err := identity.New(ctx, d.store, identity.ServiceConfig{
		SessionKey:      sessionKey,
		CallbackURL:     d.cfg.Feishu.CallbackURL,
		LoginStateTTL:   d.cfg.Identity.LoginTTL(),
		OrgSyncInterval: d.cfg.Identity.OrgSyncInterval(),
	}, identity.Deps{
		Feishu:       feishuClient,
		Audit:        identityAuditAdapter{d.auditLog},
		Alerts:       alertSink.Identity(),
		Publisher:    nil, // ADR 0070: identity writes via w.AppendEvent so store.OnCommit fans out once.
		Reauthorizer: reauth,
		TokenBroker:  d.tokenBroker,
		WallPairer:   d.wallPairer,
		Logger:       d.log,
	})
	if err != nil {
		return fmt.Errorf("init identity service: %w", err)
	}
	d.identitySvc = idSvc

	// 9. Construct HubStatus aggregator, drain/kill-switch controllers, stream.Hub, and /local-admin.
	storeSrc := &hubstatus.StoreSources{Store: d.store}
	lateBcast := &lateHubBroadcaster{}
	d.drainCtrl = &hubDrainController{
		store:    d.store,
		auditLog: d.auditLog,
		bootID:   d.bootID,
		onChange: d.refreshHubStatus,
	}
	d.killSwitch = &hubKillSwitchState{
		auditLog: d.auditLog,
		onChange: d.refreshHubStatus,
	}

	qSrc := d.queueSource
	if qSrc == nil {
		qSrc = storeSrc
	}
	alSrc := d.alertsSource
	if alSrc == nil {
		alSrc = storeSrc
	}
	odSrc := d.onDutySource
	if odSrc == nil {
		odSrc = storeSrc
	}
	miSrc := d.memberImpact
	if miSrc == nil {
		miSrc = storeSrc
	}

	d.statusAgg = hubstatus.New(hubstatus.Options{
		Profile:              hubstatus.ProfileManagerSource{Manager: d.profMgr},
		Memory:               lateMemSource{guard: func() *mempressure.Guard { return d.memGuard }},
		Disk:                 lateDiskSource{mon: func() *disk.Monitor { return d.diskMon }, class: d.caps.DiskClass()},
		Queue:                qSrc,
		Window:               d.windowSource,
		UPS:                  d.upsSource,
		KillSwitch:           d.killSwitch,
		Recovering:           hubstatus.RecoveringFunc(d.recoveryRun.Recovering),
		Alerts:               alSrc,
		OnDuty:               odSrc,
		Runtime:              daemonRuntimeSource{d: d},
		MemberImpact:         miSrc,
		Broadcaster:          lateBcast,
		Publisher:            lateBcast,
		MinBroadcastInterval: d.statusMinInterval,
		Logger:               d.log,
	})

	d.localAdmin = hubstatus.NewLocalAdminHandler(hubstatus.LocalAdminConfig{
		Aggregator:  d.statusAgg,
		Audit:       hubstatus.AuditVerifierFunc(func(vctx context.Context) (audit.VerifyReport, error) { return audit.Verify(vctx, d.store) }),
		Diagnostics: storeSrc,
		Drain:       d.drainCtrl,
		Emergency:   d.killSwitch,
	})

	d.welcomeProv = &lateWelcomeProvider{}
	d.welcomeProv.Set(&stream.IdentityWelcomeProvider{Identity: d.identitySvc})
	d.streamWallVer = &lateStreamWallVerifier{}
	d.streamAuditHook = &lateStreamAuditSink{}
	d.streamAuditHook.Set(streamAuditAdapter{d.auditLog})
	streamHub := stream.New(stream.Config{
		BootID:           d.bootID,
		Caps:             d.caps,
		Store:            d.store,
		Verifier:         d.identitySvc,
		WallVerifier:     d.streamWallVer,
		Welcome:          d.welcomeProv,
		Authorizer:       stream.NewRoleAuthorizer(d.store, d.identitySvc),
		InitialHubStatus: d.buildHubStatus(),
		AffectsMe:        d.statusAgg,
		Audit:            d.streamAuditHook,
		Metrics:          streamMetrics,
		Logger:           d.log,
	})
	d.streamHub = streamHub
	lateBcast.Set(streamHub)
	defer func() {
		if cerr := d.streamHub.Close(); cerr != nil {
			retErr = errors.Join(retErr, cerr)
		}
	}()
	d.streamHub.RegisterSnapshotProvider(reducers.TopicHub, stream.SnapshotFunc(d.buildHubSnapshot))
	reauth.Set(d.streamHub)

	if err := deferredPub.Attach(ctx, d.streamHub); err != nil {
		return fmt.Errorf("publish initial hub.profile: %w", err)
	}

	// 10. Initialize policy engine, providers service, and content-addressed blob store/handler.
	policyEng, err := policy.New(ctx, policy.Options{
		Store:     d.store,
		PolicyDir: filepath.Join(d.cfg.Hub.Root, "policies"),
		Audit:     policyAuditAdapter{d.auditLog},
		Publisher: d.streamHub,
		Metrics:   compMetrics.policy,
	})
	if err != nil {
		return fmt.Errorf("init policy engine: %w", err)
	}
	d.policyEng = policyEng

	tpMgr, err := twoperson.New(d.store, d.policyEng, twoperson.Options{
		Audit:  twopersonAuditAdapter{d.auditLog},
		Logger: d.log,
	})
	if err != nil {
		return fmt.Errorf("init twoperson manager: %w", err)
	}
	twoperson.RegisterIdentityExecutors(tpMgr, d.identitySvc)
	d.identitySvc.SetTwoPerson(twoperson.NewIdentityCoordinator(tpMgr))
	d.twoPersonMgr = tpMgr

	provSvc, err := providers.New(ctx, d.store, d.secretsStore, providers.Config{
		ProvidersDir: filepath.Join(d.cfg.Hub.Root, "providers"),
	}, providers.Deps{
		Audit:     providers.AuditLogSink(d.auditLog),
		Alerts:    alertSink.Providers(),
		Publisher: d.streamHub,
		Logger:    d.log,
	})
	if err != nil {
		return fmt.Errorf("init providers service: %w", err)
	}
	d.providersSvc = provSvc
	defer func() {
		if cerr := d.providersSvc.Close(); cerr != nil {
			retErr = errors.Join(retErr, cerr)
		}
	}()

	blobSt, err := blob.Open(d.store, blob.Config{
		Root: filepath.Join(d.cfg.Hub.Root, "blobs"),
	})
	if err != nil {
		return fmt.Errorf("open blob store: %w", err)
	}
	d.blobStore = blobSt

	blobH, err := blob.NewHandler(d.blobStore, blob.HTTPConfig{
		Verifier:   d.identitySvc,
		Recovering: d.recoveryRun.Recovering,
		Logger:     d.log,
	})
	if err != nil {
		return fmt.Errorf("init blob handler: %w", err)
	}
	d.blobHandler = blobH

	// 11. Initialize memory pressure guard and disk space monitor wired to caps and stream.Hub.
	memGuard, err := mempressure.New(mempressure.Options{
		Caps:         d.caps,
		Sampler:      d.memSampler,
		Store:        d.store,
		PollInterval: d.memPoll,
		OnTransition: func(tr mempressure.Transition) {
			d.streamHub.SetMemoryPressure(tr.To >= mempressure.LevelWarn)
			if d.services != nil && d.services.turnSched != nil {
				d.services.turnSched.SetMemoryGuard(tr.To, 0)
			}
			d.refreshHubStatus()
		},
		Alerts:    alertSink.Mempressure(),
		Audit:     memAuditAdapter{d.auditLog},
		Publisher: d.streamHub,
		Metrics:   compMetrics.mem,
		Logger:    d.log,
	})
	if err != nil {
		return fmt.Errorf("init memory guard: %w", err)
	}
	d.memGuard = memGuard

	diskMon, err := disk.New(disk.Options{
		Path:         d.cfg.Hub.Root,
		Sampler:      d.diskSampler,
		PollInterval: d.diskPoll,
		OnTransition: func(tr disk.Transition) {
			if d.services != nil && d.services.turnSched != nil {
				d.services.turnSched.SetDiskGuard(tr.To, int(tr.UsedPercent))
			}
			d.refreshHubStatus()
		},
		Alerts:    alertSink.Disk(),
		Publisher: d.streamHub,
		Metrics:   compMetrics.disk,
		Logger:    d.log,
	})
	if err != nil {
		return fmt.Errorf("init disk monitor: %w", err)
	}
	d.diskMon = diskMon

	// 11b. Initialize all Phase 1–4 domain services, attach alerts.Service, and wire stream/scheduler hooks (ADR 0475).
	hubSvcs, err := d.initHubServices(ctx, alertSink)
	if err != nil {
		return fmt.Errorf("init hub services: %w", err)
	}
	d.services = hubSvcs
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
		defer cancel()
		if cerr := d.services.Close(shutCtx); cerr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("hub services close: %w", cerr))
		}
	}()

	// 12. Construct api.Server mounting /healthz, /auth/feishu/callback, /stream, /blob, /rpc/, and extra HTTP routes.
	roleChecker := api.NewIdentityRoleChecker(d.identitySvc)
	apiSrv, err := api.NewServer(api.Config{
		Profile: d.caps.Name(),
	}, api.Deps{
		Store:       d.store,
		Tokens:      d.identitySvc,
		WallTokens:  d.services.wallSvc.APIWallVerifier(),
		Privacy:     d.services.privacySvc,
		Roles:       roleChecker,
		Permissions: policyPermissionChecker{d.policyEng},
		Recovering:  d.recoveryRun.Recovering,
		Audit:       api.NewAuditLogSink(d.auditLog),
		Metrics:     apiMetrics,
		Logger:      d.log,

		AuthCallback:      http.HandlerFunc(d.identitySvc.HandleFeishuCallback),
		BlobHandler:       d.blobHandler,
		StreamHandler:     d.streamHub.Handler(),
		HealthHandler:     d.buildHealthzHandler(),
		LocalAdminHandler: d.localAdmin,
		ExtraRoutes:       d.mountExtraHTTPRoutes,
	})
	if err != nil {
		return fmt.Errorf("init api server: %w", err)
	}
	d.registerRPCServices(apiSrv, roleChecker)
	d.apiServer = apiSrv

	// 13. Run start-up recovery (steps 1–3 & 9) BEFORE opening the HTTP listener (Master Plan 11.4).
	if _, err := d.recoveryRun.Run(ctx); err != nil {
		return fmt.Errorf("startup recovery: %w", err)
	}
	d.refreshHubStatus()

	// 14. Start background guard/monitor/broker loops (stopped AFTER HTTP server, BEFORE stream/store).
	bgCtx, stopBg := context.WithCancel(ctx)
	var bgWG sync.WaitGroup
	d.tokenBroker.Start(bgCtx)
	bgWG.Add(5)
	go func() {
		defer bgWG.Done()
		d.statusAgg.Run(bgCtx)
	}()
	go func() {
		defer bgWG.Done()
		d.memGuard.Run(bgCtx)
	}()
	go func() {
		defer bgWG.Done()
		d.diskMon.Run(bgCtx)
	}()
	go func() {
		defer bgWG.Done()
		d.identitySvc.RunRoleExpirySweeper(bgCtx, 0)
	}()
	go func() {
		defer bgWG.Done()
		d.twoPersonMgr.RunSweeper(bgCtx, 0)
	}()
	if d.cfg.Feishu.AppID != "" || d.feishuClient != nil {
		bgWG.Add(1)
		go func() {
			defer bgWG.Done()
			d.identitySvc.RunOrgSync(bgCtx)
		}()
	}
	stopHubSvcs, err := d.startHubServices(bgCtx, &bgWG)
	if err != nil {
		stopBg()
		d.tokenBroker.Stop()
		bgWG.Wait()
		return fmt.Errorf("start hub services: %w", err)
	}
	defer func() {
		stopHubSvcs()
		stopBg()
		d.tokenBroker.Stop()
		bgWG.Wait()
	}()

	// 15. Open loopback HTTP/1.1 + h2c listener serving api.Server.Handler().
	httpSrv, err := api.NewHTTPServer(d.cfg.HTTP.Addr, d.apiServer.Handler())
	if err != nil {
		return fmt.Errorf("http server config: %w", err)
	}
	ln, err := net.Listen("tcp", d.cfg.HTTP.Addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", d.cfg.HTTP.Addr, err)
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- httpSrv.Serve(ln) }()
	servedDone := false
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
		defer cancel()
		if serr := httpSrv.Shutdown(shutCtx); serr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("http shutdown: %w", serr))
		}
		if !servedDone {
			if err := <-serveErr; err != nil && !errors.Is(err, http.ErrServerClosed) {
				retErr = errors.Join(retErr, fmt.Errorf("http serve: %w", err))
			}
		}
	}()

	if d.onListen != nil {
		d.onListen(ln.Addr())
	}
	d.log.Info("guildd ready", "addr", ln.Addr().String())

	// 16. Start main loop and internal watchdog (stopped FIRST on shutdown).
	loopCtx, stopLoop := context.WithCancel(ctx)
	var loopWG sync.WaitGroup
	wd := newWatchdog(d.watchdogTimeout, d.onStall)
	loopWG.Add(2)
	go func() {
		defer loopWG.Done()
		wd.Run(loopCtx)
	}()
	go func() {
		defer loopWG.Done()
		d.mainLoop(loopCtx, wd)
	}()
	defer func() {
		stopLoop()
		loopWG.Wait()
	}()

	select {
	case <-ctx.Done():
		d.log.Info("guildd shutting down", "reason", context.Cause(ctx).Error())
		return nil
	case err := <-serveErr:
		servedDone = true
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("http server: %w", err)
		}
		return nil
	}
}

func (d *daemon) recordProfileHistory(ctx context.Context, r profile.Resolved) error {
	forced := 0
	if r.Forced {
		forced = 1
	}
	var refused any
	if r.Refused != "" {
		refused = r.Refused
	}
	return d.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			INSERT OR REPLACE INTO hub_profile_history
				(at, profile, disk_class, memsize_bytes, data_volume_bytes, forced, refused_value)
			VALUES (?, ?, ?, ?, ?, ?, ?)`,
			time.Now().UTC().UnixMilli(),
			string(r.Name),
			string(r.Disk),
			int64(r.MemBytes),  //nolint:gosec // physical RAM fits int64
			int64(r.DiskBytes), //nolint:gosec // disk volume fits int64
			forced,
			refused,
		)
		return err
	})
}

func (d *daemon) resolveSessionKey(ctx context.Context) ([]byte, error) {
	if len(d.sessionKey) > 0 {
		cp := make([]byte, len(d.sessionKey))
		copy(cp, d.sessionKey)
		return cp, nil
	}
	if d.secretsStore != nil && !d.secretsStore.Locked() {
		sec, err := d.secretsStore.Get(ctx, sessionKeySecretRef)
		if err == nil {
			defer sec.Zero()
			raw, derr := base64.RawURLEncoding.DecodeString(sec.Value())
			if derr == nil && len(raw) >= 32 {
				return raw, nil
			}
		} else if !errors.Is(err, secrets.ErrNotFound) && !errors.Is(err, secrets.ErrLocked) {
			d.log.Warn("failed to read persisted session key; generating fresh key", "err", err)
		}

		fresh := make([]byte, 32)
		if _, err := rand.Read(fresh); err != nil {
			return nil, fmt.Errorf("generate session key: %w", err)
		}
		encoded := base64.RawURLEncoding.EncodeToString(fresh)
		secVal := secrets.NewSecret(encoded)
		putErr := d.secretsStore.Put(ctx, sessionKeySecretRef, secVal)
		secVal.Zero()
		if putErr != nil {
			d.log.Warn("failed to persist session key; using in-memory key for this boot", "err", putErr)
		}
		return fresh, nil
	}

	d.log.Warn("secrets store locked; using ephemeral session key for this boot")
	ephemeral := make([]byte, 32)
	if _, err := rand.Read(ephemeral); err != nil {
		return nil, fmt.Errorf("generate ephemeral session key: %w", err)
	}
	return ephemeral, nil
}

func (d *daemon) buildFeishuClients(ctx context.Context) (identity.FeishuClient, tokens.FeishuRefresher, error) {
	var appSecret secrets.Secret
	defer appSecret.Zero()
	if d.cfg.Feishu.AppSecretRef != "" && d.secretsStore != nil && !d.secretsStore.Locked() {
		sec, err := d.secretsStore.Get(ctx, d.cfg.Feishu.AppSecretRef)
		if err == nil {
			appSecret = sec
		} else if !errors.Is(err, secrets.ErrNotFound) && !errors.Is(err, secrets.ErrLocked) {
			d.log.Warn("feishu app secret unavailable", "secret_ref", d.cfg.Feishu.AppSecretRef, "err", err)
		}
	}

	fc := d.feishuClient
	if fc == nil {
		var err error
		fc, err = identity.NewHTTPFeishuClient(identity.FeishuHTTPConfig{
			APIBase:   d.cfg.Feishu.APIBase,
			AppID:     d.cfg.Feishu.AppID,
			AppSecret: appSecret.Value(),
		})
		if err != nil {
			return nil, nil, fmt.Errorf("init feishu client: %w", err)
		}
	}

	fr := d.feishuRefresh
	if fr == nil {
		var err error
		fr, err = tokens.NewHTTPFeishuRefresher(tokens.FeishuHTTPConfig{
			APIBase:   d.cfg.Feishu.APIBase,
			AppID:     d.cfg.Feishu.AppID,
			AppSecret: appSecret,
		})
		if err != nil {
			return nil, nil, fmt.Errorf("init feishu token refresher: %w", err)
		}
	}

	return fc, fr, nil
}

func (d *daemon) buildHubStatus() *v1.HubStatus {
	if d.statusAgg != nil {
		return d.statusAgg.Snapshot(context.Background())
	}
	return &v1.HubStatus{
		SentAt:     time.Now().UTC().UnixMilli(),
		Recovering: d.recoveryRun != nil && d.recoveryRun.Recovering(),
	}
}

func (d *daemon) refreshHubStatus() {
	if d.statusAgg != nil {
		d.statusAgg.NotifyChange(context.Background())
		return
	}
	if d.streamHub != nil {
		d.streamHub.UpdateHubStatus(d.buildHubStatus())
	}
}

func (d *daemon) buildHubSnapshot(ctx context.Context, req stream.SnapshotRequest) (*v1.Snapshot, error) {
	var headSeq int64
	if d.store != nil {
		err := d.store.Read(ctx, func(r *store.Reader) error {
			err := r.QueryRowContext(ctx, `SELECT last_seq FROM topic_seq WHERE topic = ?`, req.InternalTopic).Scan(&headSeq)
			if errors.Is(err, sql.ErrNoRows) {
				headSeq = 0
				return nil
			}
			return err
		})
		if err != nil {
			return nil, fmt.Errorf("read hub topic seq: %w", err)
		}
	}
	var pendingTP []*v1.TwoPersonRequest
	if d.twoPersonMgr != nil {
		if reqs, lerr := d.twoPersonMgr.List(ctx, twoperson.ListFilter{
			States: []twoperson.State{twoperson.StatePending, twoperson.StateSoloDelayed},
		}); lerr == nil {
			pendingTP = make([]*v1.TwoPersonRequest, 0, len(reqs))
			for _, r := range reqs {
				pendingTP = append(pendingTP, twoperson.RequestToProto(r))
			}
		}
	}
	return &v1.Snapshot{
		Topic:  req.Topic,
		Seq:    headSeq,
		Reason: req.Reason,
		State: &v1.Snapshot_Hub{
			Hub: &v1.HubSnapshot{
				Status:           d.buildHubStatus(),
				PendingTwoPerson: pendingTP,
			},
		},
	}, nil
}

// mainLoop ticks the watchdog after each successful round trip through the store writer, so a wedged
// writer (or a wedged loop) stops the ticks and the watchdog restarts the process.
func (d *daemon) mainLoop(ctx context.Context, wd *watchdog) {
	t := time.NewTicker(d.loopInterval)
	defer t.Stop()
	for {
		if err := d.store.Ping(ctx); err != nil {
			if ctx.Err() != nil {
				return
			}
			d.log.Warn("main loop: store ping failed", "err", err)
		} else {
			wd.Tick()
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
