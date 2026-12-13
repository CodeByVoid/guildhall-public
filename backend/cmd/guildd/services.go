package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters/acp"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters/claudecode"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters/codex"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters/hermes"
	"github.com/CodeByVoid/guildhall/backend/internal/alerts"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/archive"
	archiveremote "github.com/CodeByVoid/guildhall/backend/internal/archive/remote"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/automation"
	"github.com/CodeByVoid/guildhall/backend/internal/backlog"
	"github.com/CodeByVoid/guildhall/backend/internal/backup"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/checklist"
	"github.com/CodeByVoid/guildhall/backend/internal/cleanup"
	"github.com/CodeByVoid/guildhall/backend/internal/cloudrunner"
	"github.com/CodeByVoid/guildhall/backend/internal/devaccounts"
	"github.com/CodeByVoid/guildhall/backend/internal/devinfo"
	"github.com/CodeByVoid/guildhall/backend/internal/diagnostics"
	"github.com/CodeByVoid/guildhall/backend/internal/expiryext"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/flags"
	"github.com/CodeByVoid/guildhall/backend/internal/handover"
	"github.com/CodeByVoid/guildhall/backend/internal/ledger"
	"github.com/CodeByVoid/guildhall/backend/internal/library"
	"github.com/CodeByVoid/guildhall/backend/internal/members"
	"github.com/CodeByVoid/guildhall/backend/internal/nodes"
	"github.com/CodeByVoid/guildhall/backend/internal/notify"
	"github.com/CodeByVoid/guildhall/backend/internal/observability"
	"github.com/CodeByVoid/guildhall/backend/internal/onduty"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/preview"
	"github.com/CodeByVoid/guildhall/backend/internal/privacy"
	"github.com/CodeByVoid/guildhall/backend/internal/relay"
	"github.com/CodeByVoid/guildhall/backend/internal/release"
	"github.com/CodeByVoid/guildhall/backend/internal/reports"
	"github.com/CodeByVoid/guildhall/backend/internal/restoredrill"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/signer"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
	"github.com/CodeByVoid/guildhall/backend/internal/turns"
	"github.com/CodeByVoid/guildhall/backend/internal/wall"
	"github.com/CodeByVoid/guildhall/backend/webapp"
)

// hubServices holds every Phase 1–4 domain service wired into the live guildd daemon (ADR 0475).
type hubServices struct {
	settingsReg      *settings.Registry
	ledgerSvc        *ledger.Service
	ondutySvc        *onduty.Service
	alertsSvc        *alerts.Service
	privacySvc       *privacy.Service
	diagnosticsSvc   *diagnostics.Service
	diagnosticsHTTP  *diagnostics.HTTPHandler
	outboxEng        *outbox.Engine
	cleanupDeleter   *cleanup.Deleter
	cleanupMgr       *cleanup.Manager
	backupMgr        *backup.Manager
	archiveRemoteSvc *archiveremote.Service
	nodesMgr         *nodes.Manager
	windowCtrl       *buildq.ExclusiveWindowController
	turnTokenAuth    *lateTurnTokenVerifier
	buildQueue       *buildq.Queue
	buildSock        *buildq.SocketServer
	cloudRunnerSvc   *cloudrunner.Service
	handoverSvc      *handover.Service
	membersSvc       *members.Service
	hermesPM         *hermes.ProcessManager
	claudeAdp        *claudecode.Adapter
	codexAdp         *codex.Adapter
	acpAdp           *acp.Adapter
	turnSched        *turns.Scheduler
	relaySvc         *relay.Service
	devinfoSvc       *devinfo.HubService
	winSignSvc       *signer.WindowsSigningService
	devAccountsSvc   *devaccounts.Service
	checklistSvc     *checklist.Service
	releaseSvc       *release.Service
	downloadsCat     *release.DownloadCatalog
	archiveSvc       *archive.Service
	backlogSvc       *backlog.Service
	automationSvc    *automation.Service
	librarySvc       *library.Service
	wallSvc          *wall.Service
	previewSvc       *preview.Service
	previewHTTP      *preview.HTTPHandler
	reportsSvc       *reports.Service
	notifySvc        *notify.Service
	flagsSvc         *flags.Service
	obsSvc           *observability.Service
	restoreDrill     *restoredrill.Runner
	expiryExtMon     *expiryext.Monitor
	sched            *scheduler.Scheduler
}

// initHubServices constructs and cross-wires every Phase 1–4 hub service using constructor
// injection after Phase 0 core primitives (store, audit, locks, secrets, identity, stream,
// policy, twoperson, providers, blob, mempressure, disk) are initialized.
func (d *daemon) initHubServices(ctx context.Context, alertSink *loggingAlertSink) (res *hubServices, retErr error) {
	s := &hubServices{}
	defer func() {
		if retErr != nil {
			_ = s.Close(ctx)
		}
	}()
	hubRoot := d.cfg.Hub.Root
	outputFilter := feishu.NewOutputFilter(nil)

	// 1. Settings registry (single owner of `hub_setting`, Dev Plan §1).
	settingsReg, err := settings.New(d.store, settings.Options{
		AuditLog:  d.auditLog,
		Publisher: d.streamHub,
		Verifier:  d.identitySvc,
		Logger:    d.log,
	})
	if err != nil {
		return nil, fmt.Errorf("init settings registry: %w", err)
	}
	s.settingsReg = settingsReg

	// 2. Ledger & daily log service (WP-127, WP-199, WP-507).
	ledgerSvc, err := ledger.New(d.store, s.settingsReg, ledger.Options{
		AuditLog:  d.auditLog,
		Verifier:  d.identitySvc,
		Publisher: d.streamHub,
		Logger:    d.log,
	})
	if err != nil {
		return nil, fmt.Errorf("init ledger service: %w", err)
	}
	s.ledgerSvc = ledgerSvc

	// 3. Outbox engine (WP-109 — crash-safe external side effects; never auto-replays Uncertain).
	outboxEng, err := outbox.New(d.store, outbox.Config{
		Caps:   d.caps,
		Audit:  outboxAuditAdapter{d.auditLog},
		Logger: d.log,
	})
	if err != nil {
		return nil, fmt.Errorf("init outbox engine: %w", err)
	}
	s.outboxEng = outboxEng

	// 4. Push notification service (WP-223 — optional APNs/FCM).
	notifySvc, err := notify.New(notify.Options{
		Store:  d.store,
		Audit:  notify.AuditLogAdapter{Log: d.auditLog},
		Logger: d.log,
	})
	if err != nil {
		return nil, fmt.Errorf("init notify service: %w", err)
	}
	s.notifySvc = notifySvc

	// 5. On-duty roster & Alerts service (WP-182 — single writer of table `alert`).
	ondutySvc, err := onduty.New(d.store, onduty.Config{
		HubLocation: time.Local,
	}, onduty.Deps{
		Roles:    onduty.NewPolicyRoleChecker(d.policyEng),
		Audit:    onduty.NewAuditLogSink(d.auditLog),
		Outbox:   onduty.NewFeishuOutboxPlanner(s.outboxEng, feishu.DeepLinkConfig{}),
		Sessions: d.identitySvc,
		OnChange: func(context.Context) { d.refreshHubStatus() },
	})
	if err != nil {
		return nil, fmt.Errorf("init onduty service: %w", err)
	}
	s.ondutySvc = ondutySvc

	alertMetrics, err := alerts.NewRegistryMetrics(d.metricsReg)
	if err != nil {
		return nil, fmt.Errorf("register alerts metrics: %w", err)
	}
	alertsSvc, err := alerts.New(d.store, alerts.Config{}, alerts.Deps{
		OnDuty:   alerts.NewOnDutyReader(s.ondutySvc),
		Roles:    alerts.NewPolicyRoleDirectory(d.policyEng),
		Audit:    alerts.NewAuditLogSink(d.auditLog),
		Push:     s.notifySvc,
		Metrics:  alertMetrics,
		Sessions: d.identitySvc,
		OnChange: func(context.Context) { d.refreshHubStatus() },
		Logger:   d.log,
	})
	if err != nil {
		return nil, fmt.Errorf("init alerts service: %w", err)
	}
	s.alertsSvc = alertsSvc

	// Attach alerts.Service to the early-boot alert sink and flush any buffered boot alerts.
	if err := alertSink.Attach(ctx, s.alertsSvc); err != nil {
		return nil, fmt.Errorf("attach alerts service to boot sink: %w", err)
	}

	// 6. Privacy notice service (WP-185) and Client crash diagnostics service (WP-186).
	privacySvc, err := privacy.New(d.store, privacy.Options{
		Settings:  s.settingsReg,
		AuditLog:  d.auditLog,
		Publisher: d.streamHub,
		Verifier:  d.identitySvc,
		Logger:    d.log,
	})
	if err != nil {
		return nil, fmt.Errorf("init privacy service: %w", err)
	}
	s.privacySvc = privacySvc

	diagnosticsSvc, err := diagnostics.NewService(d.store, diagnostics.Options{
		Settings: s.settingsReg,
		Verifier: d.identitySvc,
		AuditLog: d.auditLog,
		Pub:      d.streamHub,
		Alerts:   diagnosticsAlertAdapter{s.alertsSvc},
		Filter:   outputFilter,
		Logger:   d.log,
	})
	if err != nil {
		return nil, fmt.Errorf("init diagnostics service: %w", err)
	}
	s.diagnosticsSvc = diagnosticsSvc

	diagnosticsHTTP, err := diagnostics.NewHTTPHandler(s.diagnosticsSvc, diagnostics.HTTPConfig{
		Verifier:   d.identitySvc,
		Privacy:    s.privacySvc,
		Recovering: d.recoveryRun.Recovering,
		Logger:     d.log,
	})
	if err != nil {
		return nil, fmt.Errorf("init diagnostics http handler: %w", err)
	}
	s.diagnosticsHTTP = diagnosticsHTTP

	// 7. Cleanup deleter & Level 1–3 cleanup manager (WP-123 — sole caller of os.RemoveAll).
	cleanupDeleter, err := cleanup.NewDeleter(cleanup.DeleterOptions{
		HubRoot: hubRoot,
		Logger:  d.log,
	})
	if err != nil {
		return nil, fmt.Errorf("init cleanup deleter: %w", err)
	}
	s.cleanupDeleter = cleanupDeleter

	cleanupMetrics, err := cleanup.NewRegistryMetrics(d.metricsReg)
	if err != nil {
		return nil, fmt.Errorf("register cleanup metrics: %w", err)
	}
	cleanupMgr, err := cleanup.NewManager(cleanup.ManagerOptions{
		Deleter: cleanupDeleter,
		Caps:    d.caps,
		Store:   d.store,
		Audit:   cleanup.NewAuditSink(d.auditLog),
		Alerts:  cleanupAlertAdapter{s.alertsSvc},
		Metrics: cleanupMetrics,
		Logger:  d.log,
	})
	if err != nil {
		return nil, fmt.Errorf("init cleanup manager: %w", err)
	}
	s.cleanupMgr = cleanupMgr

	// 8. Backup manager & Git archive remote service (WP-124, WP-189).
	backupMetrics, err := backup.NewRegistryMetrics(d.metricsReg)
	if err != nil {
		return nil, fmt.Errorf("register backup metrics: %w", err)
	}
	backupMgr, err := backup.NewManager(backup.Config{
		HubRoot:    hubRoot,
		BackupsDir: d.cfg.Store.BackupDir,
		AuditDir:   d.cfg.Audit.Dir,
		Caps:       d.caps,
		Store:      d.store,
		Secrets:    d.secretsStore,
		Policy:     d.policyEng,
		TwoPerson:  d.twoPersonMgr,
		Verifier:   d.identitySvc,
		Deleter:    s.cleanupDeleter,
		Alerts:     backupAlertAdapter{s.alertsSvc},
		Audit:      backup.NewAuditSink(d.auditLog),
		Metrics:    backupMetrics,
		Logger:     d.log,
	})
	if err != nil {
		return nil, fmt.Errorf("init backup manager: %w", err)
	}
	s.backupMgr = backupMgr

	archiveRemoteMetrics, err := archiveremote.NewRegistryMetrics(d.metricsReg)
	if err != nil {
		return nil, fmt.Errorf("register archive remote metrics: %w", err)
	}
	archiveRemoteSvc, err := archiveremote.New(archiveremote.Config{
		HubRoot:   hubRoot,
		Store:     d.store,
		Secrets:   d.secretsStore,
		Policy:    d.policyEng,
		TwoPerson: d.twoPersonMgr,
		Verifier:  d.identitySvc,
		Deleter:   s.cleanupDeleter,
		Alerts:    archiveremote.NewAlertsServiceRaiser(s.alertsSvc),
		Audit:     archiveremote.NewAuditSink(d.auditLog),
		Metrics:   archiveRemoteMetrics,
		Logger:    d.log,
	})
	if err != nil {
		return nil, fmt.Errorf("init archive remote service: %w", err)
	}
	s.archiveRemoteSvc = archiveRemoteSvc

	// 9. Build nodes manager, Exclusive Window controller, Build Queue, and Cloud Runners (WP-112, 114, 115, 190, 191, 503).
	if !d.secretsStore.Locked() {
		nodesMgr, err := nodes.New(ctx, nodes.Config{
			ListenAddr: "127.0.0.1:0",
		}, nodes.Deps{
			Store:   d.store,
			Secrets: d.secretsStore,
			Blobs:   d.blobStore,
			Audit:   nodesAuditAdapter{d.auditLog},
			Alerts:  nodesAlertAdapter{s.alertsSvc},
			Logger:  d.log,
		})
		if err != nil {
			return nil, fmt.Errorf("init nodes manager: %w", err)
		}
		s.nodesMgr = nodesMgr
	} else {
		d.log.Warn("nodes manager deferred while secrets store is locked")
	}

	windowCtrl, err := buildq.NewExclusiveWindowController(ctx, buildq.WindowControllerConfig{
		Caps:     d.caps,
		Location: time.Local,
	}, buildq.WindowControllerDeps{
		Store:  d.store,
		Audit:  buildqAuditAdapter{d.auditLog},
		Logger: d.log,
	})
	if err != nil {
		return nil, fmt.Errorf("init exclusive window controller: %w", err)
	}
	s.windowCtrl = windowCtrl

	s.turnTokenAuth = &lateTurnTokenVerifier{}
	var buildNodes buildq.NodeDirectory
	if s.nodesMgr != nil {
		buildNodes = s.nodesMgr
	}
	buildQueue, err := buildq.New(ctx, buildq.Config{
		Caps:   d.caps,
		BootID: d.bootID,
		LogDir: filepath.Join(hubRoot, "build", "logs"),
	}, buildq.Deps{
		Store:    d.store,
		Blobs:    d.blobStore,
		TurnAuth: s.turnTokenAuth,
		Audit:    buildqAuditAdapter{d.auditLog},
		Roles:    api.NewIdentityRoleChecker(d.identitySvc),
		Nodes:    buildNodes,
		Window:   s.windowCtrl,
		Alerts:   buildqAlertAdapter{s.alertsSvc},
		Logger:   d.log,
	})
	if err != nil {
		return nil, fmt.Errorf("init build queue: %w", err)
	}
	s.buildQueue = buildQueue

	cloudRunnerSvc, err := cloudrunner.New(cloudrunner.Config{}, cloudrunner.Deps{
		Store:     d.store,
		Secrets:   d.secretsStore,
		Blobs:     d.blobStore,
		Outbox:    s.outboxEng,
		Ledger:    cloudrunner.NewLedgerUsageAdapter(s.ledgerSvc),
		Alerts:    cloudrunner.NewAlertsServiceRaiser(s.alertsSvc),
		Audit:     cloudrunner.NewAuditLogSink(d.auditLog),
		Roles:     cloudrunner.NewPolicyRoleChecker(d.policyEng),
		Sessions:  d.identitySvc,
		Publisher: d.streamHub,
		Logger:    d.log,
	})
	if err != nil {
		return nil, fmt.Errorf("init cloudrunner service: %w", err)
	}
	s.cloudRunnerSvc = cloudRunnerSvc

	// 10. Handover & Members lifecycle services (WP-181, WP-183).
	var handoverNodes handover.BuildNodePort
	if s.nodesMgr != nil {
		handoverNodes = handover.NewNodesManagerAdapter(s.nodesMgr)
	}
	handoverSvc, err := handover.New(d.store, handover.Config{}, handover.Deps{
		Policy:     handover.NewPolicyAuthorizer(d.policyEng),
		Audit:      handover.NewAuditLogSink(d.auditLog),
		Alerts:     handover.NewAlertsServiceRaiser(s.alertsSvc),
		Sessions:   d.identitySvc,
		Locks:      handover.NewLocksManagerAdapter(d.locksMgr),
		BuildNodes: handoverNodes,
		TwoPerson:  handover.NewTwoPersonManagerAdapter(d.twoPersonMgr),
		Logger:     d.log,
	})
	if err != nil {
		return nil, fmt.Errorf("init handover service: %w", err)
	}
	s.handoverSvc = handoverSvc

	membersSvc, err := members.New(d.store, d.identitySvc, members.Config{}, members.Deps{
		Outbox:   members.NewFeishuOutboxPlanner(s.outboxEng),
		Stream:   d.streamHub,
		Handover: s.handoverSvc,
		Audit:    members.NewAuditLogSink(d.auditLog),
		Logger:   d.log,
	})
	if err != nil {
		return nil, fmt.Errorf("init members service: %w", err)
	}
	s.membersSvc = membersSvc

	// 11. Turn scheduler, executor adapters, and Relay service (WP-101, WP-102, WP-103, WP-198, WP-303).
	var (
		adapterLookup turns.AdapterLookup
		hermesWindow  turns.HermesWindowController
	)
	if d.turnAdapters != nil {
		adapterLookup = d.turnAdapters
	} else {
		shimsDir := filepath.Join(hubRoot, "shims")
		providersDir := filepath.Join(hubRoot, "providers")
		secretsDir := filepath.Join(hubRoot, "secrets")

		hermesPM := hermes.NewProcessManager(hermes.ProcessManagerConfig{
			Caps:   d.caps,
			Logger: d.log,
		})
		s.hermesPM = hermesPM
		hermesWindow = hermesPM

		hermesAdp, err := hermes.NewAdapter(hermes.AdapterConfig{
			ProcessManager: hermesPM,
			Logger:         d.log,
		})
		if err != nil {
			return nil, fmt.Errorf("init hermes adapter: %w", err)
		}
		claudeAdp := claudecode.NewAdapter(claudecode.Config{
			Caps:          d.caps,
			ProvidersRoot: providersDir,
			RunDir:        filepath.Join(hubRoot, "run", "claude"),
			SecretsDir:    secretsDir,
			ShimsDir:      shimsDir,
			Logger:        d.log,
		})
		s.claudeAdp = claudeAdp

		codexAdp := codex.NewAdapter(codex.Config{
			Caps:          d.caps,
			ProvidersRoot: providersDir,
			SecretsDir:    secretsDir,
			ShimsDir:      shimsDir,
			Logger:        d.log,
		})
		s.codexAdp = codexAdp

		acpAdp := acp.NewAdapter(acp.Config{
			Caps:          d.caps,
			ProvidersRoot: providersDir,
			SecretsDir:    secretsDir,
			ShimsDir:      shimsDir,
			Logger:        d.log,
		})
		s.acpAdp = acpAdp

		adapterLookup = turns.AdapterMap{
			adapters.KindHermes:     hermesAdp,
			adapters.KindClaudeCode: claudeAdp,
			"claude_code":           claudeAdp,
			adapters.KindCodex:      codexAdp,
			adapters.KindACP:        acpAdp,
		}
	}

	turnsMetrics, err := turns.RegisterMetrics(d.metricsReg)
	if err != nil {
		return nil, fmt.Errorf("register turns metrics: %w", err)
	}
	provAdapter := &turns.ProvidersAdapter{
		Store: d.store,
		Svc:   d.providersSvc,
	}
	turnSched, err := turns.New(turns.Config{
		Caps:     d.caps,
		BootID:   d.bootID,
		Location: time.Local,
	}, turns.Deps{
		Store:        d.store,
		Adapters:     adapterLookup,
		Locks:        d.locksMgr,
		Providers:    provAdapter,
		Usage:        provAdapter,
		Budgets:      provAdapter,
		Policy:       d.policyEng,
		BuildQueue:   turnsBuildQueueAdapter{s.buildQueue},
		MemoryGuard:  d.memGuard,
		DiskGuard:    d.diskMon,
		HermesWindow: hermesWindow,
		KillSwitch: func(kctx context.Context, projectID string) bool {
			if d.killSwitch == nil {
				return false
			}
			snap := d.killSwitch.KillSwitchSnapshot(kctx)
			return snap.On && (snap.Scope == "" || snap.Scope == "all" || snap.Scope == projectID)
		},
		Audit:   turns.AuditLogSink{Log: d.auditLog},
		TxAudit: turns.AuditLogSink{Log: d.auditLog},
		Metrics: turnsMetrics,
		Logger:  d.log,
	})
	if err != nil {
		return nil, fmt.Errorf("init turns scheduler: %w", err)
	}
	s.turnSched = turnSched
	s.turnTokenAuth.Set(turnSched.BuildqTurnVerifier())

	relaySvc, err := relay.New(ctx, relay.Config{
		Profile: d.caps.Name(),
	}, relay.Deps{
		Store:   d.store,
		Policy:  d.policyEng,
		Turns:   s.turnSched,
		Budgets: relay.NewProvidersBudgetAdapter(d.store, d.providersSvc),
		Blobs:   d.blobStore,
		Outbox:  s.outboxEng,
		Audit:   d.auditLog,
		Logger:  d.log,
	})
	if err != nil {
		return nil, fmt.Errorf("init relay service: %w", err)
	}
	s.relaySvc = relaySvc
	s.turnSched.SetBatchClaimer(relaySvc)

	// 12. Signing, Devinfo, Developer Accounts, Guided Checklists, Release & Downloads (WP-119, 121, 122, 192, 193, 194).
	winSignSvc, err := signer.NewWindowsSigningService(signer.WindowsSigningServiceOptions{
		Store:    d.store,
		Audit:    d.auditLog,
		Settings: s.settingsReg,
		ProbeDir: filepath.Join(hubRoot, "scratch", "win-signing-probe"),
		Alerts:   winSignAlertAdapter{s.alertsSvc},
		Logger:   d.log,
	})
	if err != nil {
		return nil, fmt.Errorf("init windows signing service: %w", err)
	}
	s.winSignSvc = winSignSvc

	devinfoSvc, err := devinfo.NewHubService(devinfo.HubServiceConfig{
		Store:           d.store,
		BuildQueue:      s.buildQueue,
		HubRoot:         hubRoot,
		WindowsProvider: devinfoWinProviderAdapter{s.winSignSvc},
		Secrets:         d.secretsStore,
		AuditLog:        d.auditLog,
		Alerts:          devinfoAlertAdapter{s.alertsSvc},
		Logger:          d.log,
	})
	if err != nil {
		return nil, fmt.Errorf("init devinfo hub service: %w", err)
	}
	s.devinfoSvc = devinfoSvc

	devAccountsSvc, err := devaccounts.New(devaccounts.Config{
		HubRoot:         hubRoot,
		Store:           d.store,
		Settings:        s.settingsReg,
		Secrets:         d.secretsStore,
		Policy:          d.policyEng,
		Verifier:        d.identitySvc,
		Audit:           devaccountsAuditAdapter{d.auditLog},
		Alerts:          devaccounts.NewAlertsServiceRaiser(s.alertsSvc),
		Deleter:         s.cleanupDeleter,
		WindowsProvider: devaccounts.NewWindowsSigningServiceAdapter(s.winSignSvc),
		ReleaseManagers: devaccounts.NewIdentityReleaseManagerLister(d.identitySvc, d.store),
		Logger:          d.log,
	})
	if err != nil {
		return nil, fmt.Errorf("init devaccounts service: %w", err)
	}
	s.devAccountsSvc = devAccountsSvc

	var checklistDir string
	if cand := filepath.Join(hubRoot, "ops", "checklists"); func() bool {
		info, statErr := os.Stat(cand)
		return statErr == nil && info.IsDir()
	}() {
		checklistDir = cand
	}
	checklistSvc, err := checklist.New(checklist.Config{
		DefinitionsDir: checklistDir,
		Store:          d.store,
		Settings:       s.settingsReg,
		Policy:         d.policyEng,
		Verifier:       d.identitySvc,
		Audit:          checklist.NewAuditSink(d.auditLog),
		DevAccounts:    checklist.NewDevaccountsInspector(s.devAccountsSvc),
		Roles:          checklist.NewIdentityRoleManager(d.identitySvc),
		Handover:       checklist.NewHandoverPort(s.handoverSvc, d.store),
		Logger:         d.log,
	})
	if err != nil {
		return nil, fmt.Errorf("init checklist service: %w", err)
	}
	s.checklistSvc = checklistSvc

	downloadsDir := filepath.Join(hubRoot, "downloads")
	if err := os.MkdirAll(downloadsDir, 0o750); err != nil {
		return nil, fmt.Errorf("create downloads dir: %w", err)
	}

	releaseSvc, err := release.NewService(release.Config{
		Store:            d.store,
		Blobs:            d.blobStore,
		BuildQueue:       s.buildQueue,
		Outbox:           s.outboxEng,
		Policy:           d.policyEng,
		TwoPerson:        d.twoPersonMgr,
		Settings:         s.settingsReg,
		WindowsService:   s.winSignSvc,
		Audit:            d.auditLog,
		Alerts:           s.alertsSvc,
		DownloadsDir:     downloadsDir,
		DownloadsBaseURL: "/downloads",
		Location:         time.Local,
		Logger:           d.log,
	})
	if err != nil {
		return nil, fmt.Errorf("init release service: %w", err)
	}
	s.releaseSvc = releaseSvc
	// Single unified DownloadCatalog shared by release.Service and HTTP `/downloads/` (P0 #4).
	s.downloadsCat = releaseSvc.Downloads()

	// 13. Stage archive, Backlog, Automations, Library, Wall, Preview, Reports (WP-126, 128, 201, 202, 301, 302, 304, 320).
	archiveSvc, err := archive.New(archive.Config{
		HubRoot:  hubRoot,
		Store:    d.store,
		Blobs:    d.blobStore,
		Remote:   s.archiveRemoteSvc,
		Outbox:   s.outboxEng,
		Locks:    d.locksMgr,
		Policy:   d.policyEng,
		Audit:    archive.NewAuditSink(d.auditLog),
		Filter:   outputFilter,
		Verifier: d.identitySvc,
		Logger:   d.log,
	})
	if err != nil {
		return nil, fmt.Errorf("init archive service: %w", err)
	}
	s.archiveSvc = archiveSvc

	backlogSvc, err := backlog.NewService(backlog.Deps{
		Store:  d.store,
		Outbox: s.outboxEng,
		Audit:  d.auditLog,
		Filter: outputFilter,
		Alerts: backlogAlertAdapter{s.alertsSvc},
		Logger: d.log,
	})
	if err != nil {
		return nil, fmt.Errorf("init backlog service: %w", err)
	}
	s.backlogSvc = backlogSvc

	automationSvc, err := automation.New(d.store, automation.Config{}, automation.Deps{
		Policy:     automation.NewPolicyAuthorizer(d.policyEng),
		Audit:      automation.NewAuditLogSink(d.auditLog),
		Alerts:     automation.NewAlertsServiceRaiser(s.alertsSvc),
		KillSwitch: automation.NewLedgerKillSwitchAdapter(s.ledgerSvc),
		BuildQueue: automation.NewBuildQueueAdapter(s.buildQueue),
		Backlog:    automation.NewBacklogCreatorAdapter(s.backlogSvc),
		Sessions:   d.identitySvc,
		Logger:     d.log,
	})
	if err != nil {
		return nil, fmt.Errorf("init automation service: %w", err)
	}
	s.automationSvc = automationSvc

	librarySvc, err := library.New(d.store, library.Config{}, library.Deps{
		Policy:      library.NewPolicyAuthorizer(d.policyEng),
		Audit:       library.NewAuditLogSink(d.auditLog),
		Automations: library.NewAutomationDraftCreator(s.automationSvc),
		Sessions:    d.identitySvc,
		Logger:      d.log,
	})
	if err != nil {
		return nil, fmt.Errorf("init library service: %w", err)
	}
	s.librarySvc = librarySvc

	wallSvc, err := wall.New(wall.Config{
		Caps:     d.caps,
		Location: time.Local,
	}, wall.Deps{
		Store:        d.store,
		Settings:     s.settingsReg,
		BuildQueue:   s.buildQueue,
		WindowStatus: s.windowCtrl,
		Stream:       d.streamHub,
		Policy:       d.policyEng,
		Audit:        wall.NewAuditLogSink(d.auditLog),
		Logger:       d.log,
	})
	if err != nil {
		return nil, fmt.Errorf("init wall service: %w", err)
	}
	s.wallSvc = wallSvc
	s.wallSvc.RegisterWithStream(d.streamHub)
	if d.wallPairer != nil {
		d.wallPairer.Set(wall.NewAuthPairer(s.wallSvc))
	}
	if d.streamWallVer != nil {
		d.streamWallVer.Set(s.wallSvc.StreamWallVerifier())
	}
	if d.streamAuditHook != nil {
		d.streamAuditHook.Set(s.wallSvc.StreamAuditHook(streamAuditAdapter{d.auditLog}))
	}

	previewSvc, err := preview.New(preview.Config{
		Caps: d.caps,
	}, preview.Deps{
		Store:  d.store,
		Blobs:  d.blobStore,
		Audit:  preview.NewAuditSink(d.auditLog),
		Logger: d.log,
	})
	if err != nil {
		return nil, fmt.Errorf("init preview service: %w", err)
	}
	s.previewSvc = previewSvc

	previewHTTP, err := preview.NewHTTPHandler(s.previewSvc, preview.HTTPConfig{
		Verifier:   d.identitySvc,
		Privacy:    s.privacySvc,
		Recovering: d.recoveryRun.Recovering,
		Logger:     d.log,
	})
	if err != nil {
		return nil, fmt.Errorf("init preview http handler: %w", err)
	}
	s.previewHTTP = previewHTTP

	reportsMetrics, err := reports.NewRegistryMetrics(d.metricsReg)
	if err != nil {
		return nil, fmt.Errorf("register reports metrics: %w", err)
	}
	reportsSvc, err := reports.New(reports.Config{
		Caps: d.caps,
	}, reports.Deps{
		Store:        d.store,
		Outbox:       reports.NewOutboxPort(s.outboxEng),
		OutputFilter: outputFilter,
		Audit:        reports.NewAuditSink(d.auditLog),
		Alerts:       reportsAlertAdapter{s.alertsSvc},
		Metrics:      reportsMetrics,
		Logger:       d.log,
	})
	if err != nil {
		return nil, fmt.Errorf("init reports service: %w", err)
	}
	s.reportsSvc = reportsSvc

	// 14. Feature flags (WP-518), Observability (WP-505), Restore Drill (WP-506), Extended Expiry Monitor (WP-502).
	flagsSvc, err := flags.New(flags.Deps{
		Store: d.store,
		Roles: flags.NewPolicyRoleResolver(d.policyEng),
		Audit: flags.NewAuditAdapter(d.auditLog),
	})
	if err != nil {
		return nil, fmt.Errorf("init flags service: %w", err)
	}
	if err := flagsSvc.EnsureSchema(ctx); err != nil {
		return nil, fmt.Errorf("ensure flags schema: %w", err)
	}
	s.flagsSvc = flagsSvc
	if d.welcomeProv != nil {
		d.welcomeProv.Set(&flags.WelcomeDecorator{
			Inner: &stream.IdentityWelcomeProvider{Identity: d.identitySvc},
			Flags: s.flagsSvc,
		})
	}

	obsSvc, err := observability.New(observability.Deps{
		Store:      d.store,
		Alerts:     observability.NewAlertsAdapter(s.alertsSvc),
		MetricsReg: d.metricsReg,
	})
	if err != nil {
		return nil, fmt.Errorf("init observability service: %w", err)
	}
	if err := obsSvc.EnsureSchema(ctx); err != nil {
		return nil, fmt.Errorf("ensure observability schema: %w", err)
	}
	s.obsSvc = obsSvc

	drillScratch := filepath.Join(hubRoot, "scratch", "restore-drill")
	restoreDrill, err := restoredrill.NewRunner(restoredrill.Deps{
		ScratchRoot: drillScratch,
		Restorer:    backupRestorerAdapter{mgr: s.backupMgr},
		Cleanup: func(cctx context.Context, dir string) error {
			return s.cleanupDeleter.Delete(cctx, dir)
		},
		Alerts: restoredrill.NewAlertsAdapter(s.alertsSvc),
		Audit:  restoredrill.NewAuditAdapter(d.auditLog),
	})
	if err != nil {
		return nil, fmt.Errorf("init restore drill runner: %w", err)
	}
	s.restoreDrill = restoreDrill

	expiryExtMon, err := expiryext.New(expiryext.Deps{
		Store:           d.store,
		Alerts:          expiryext.NewAlertsAdapter(s.alertsSvc),
		ReleaseManagers: expiryext.NewPolicyReleaseManagerLister(d.policyEng),
		Audit:           expiryext.NewAuditAdapter(d.auditLog),
	})
	if err != nil {
		return nil, fmt.Errorf("init extended expiry monitor: %w", err)
	}
	s.expiryExtMon = expiryExtMon

	// 15. Scheduler (WP-125) wired with ALL domain schedules using dynamic window-relative times.
	schedMetrics, err := scheduler.NewMetrics(d.metricsReg)
	if err != nil {
		return nil, fmt.Errorf("register scheduler metrics: %w", err)
	}
	sched, err := scheduler.New(scheduler.Config{
		Store:    d.store,
		BootID:   d.bootID,
		Caps:     d.caps,
		Location: time.Local,
		Metrics:  schedMetrics,
		Alerts:   schedulerAlertAdapter{s.alertsSvc},
		Audit:    schedulerAuditAdapter{d.auditLog},
		Logger:   d.log,
	})
	if err != nil {
		return nil, fmt.Errorf("init scheduler: %w", err)
	}
	if err := s.alertsSvc.RegisterScheduledJobs(sched); err != nil {
		return nil, fmt.Errorf("register alert schedules: %w", err)
	}
	if err := s.cleanupMgr.RegisterScheduledJobs(sched); err != nil {
		return nil, fmt.Errorf("register cleanup schedules: %w", err)
	}
	if err := s.backupMgr.RegisterSchedules(sched); err != nil {
		return nil, fmt.Errorf("register backup schedules: %w", err)
	}
	if err := s.releaseSvc.RegisterScheduledHandlers(sched); err != nil {
		return nil, fmt.Errorf("register release schedules: %w", err)
	}
	if err := s.reportsSvc.RegisterSchedulerHandlers(sched); err != nil {
		return nil, fmt.Errorf("register report schedules: %w", err)
	}
	if err := sched.RegisterEntry(scheduler.Entry{
		Name:       "expiry_ext_daily",
		Rule:       scheduler.RuleFixed,
		Kind:       scheduler.KindJob,
		Spec:       scheduler.ScheduleSpec{Cadence: scheduler.CadenceDaily, Hour: 8, Minute: 15},
		ActiveWhen: scheduler.ActiveAlways,
		Owner:      "WP-502",
	}); err != nil {
		return nil, fmt.Errorf("register extended expiry schedule: %w", err)
	}
	if err := sched.RegisterHandler("expiry_ext_daily", func(jctx context.Context, _ scheduler.RunContext) error {
		_, rerr := s.expiryExtMon.Run(jctx)
		return rerr
	}); err != nil {
		return nil, fmt.Errorf("register extended expiry handler: %w", err)
	}
	s.sched = sched

	return s, nil
}

// Close releases background loops and resources owned by hubServices in reverse init order.
func (s *hubServices) Close(ctx context.Context) error {
	if s == nil {
		return nil
	}
	var errs []error
	if s.turnSched != nil {
		if err := s.turnSched.Close(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if s.acpAdp != nil {
		if err := s.acpAdp.Shutdown(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if s.codexAdp != nil {
		if err := s.codexAdp.Shutdown(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if s.claudeAdp != nil {
		if err := s.claudeAdp.Shutdown(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if s.hermesPM != nil {
		if err := s.hermesPM.Close(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if s.wallSvc != nil {
		if err := s.wallSvc.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if s.buildSock != nil {
		if err := s.buildSock.Close(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if s.buildQueue != nil {
		if err := s.buildQueue.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if s.nodesMgr != nil {
		if err := s.nodesMgr.Close(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// mountExtraHTTPRoutes binds all Phase 1–4 non-RPC HTTP endpoints onto api.Server's shared mux.
func (d *daemon) mountExtraHTTPRoutes(mux *http.ServeMux) {
	if d.services == nil {
		return
	}
	if d.services.diagnosticsHTTP != nil {
		mux.Handle("/crash", d.services.diagnosticsHTTP)
		mux.Handle("/v1/diagnostics/report", d.services.diagnosticsHTTP)
	}
	if d.services.previewHTTP != nil {
		mux.Handle("/preview/", d.services.previewHTTP)
	}
	if d.services.wallSvc != nil {
		mux.Handle("/wall/pairing/", d.services.wallSvc.PairingHTTPHandler())
	}
	if d.services.releaseSvc != nil {
		mux.Handle("/downloads/", d.services.releaseSvc.DownloadsHandler())
	}

	// Static update feeds (/updates/mac/ Sparkle appcast, /updates/win/ MSIX .appinstaller).
	macUpdatesDir := filepath.Join(d.cfg.Hub.Root, "updates", "mac")
	winUpdatesDir := filepath.Join(d.cfg.Hub.Root, "updates", "win")
	mux.Handle("/updates/mac/", http.StripPrefix("/updates/mac/", staticDirHandler(macUpdatesDir)))
	mux.Handle("/updates/win/", http.StripPrefix("/updates/win/", staticDirHandler(winUpdatesDir)))

	// Built web/H5 (/app/) and Web TV wall (/wall/) SvelteKit SPA bundles under <hub.root>/web/
	// with fallback to the compile-time embedded webapp assets. Uses backend/webapp SPA handler so
	// client-side deep links (/app/auth/callback, /app/threads/<id>, ...) serve index.html while
	// missing static assets (.js, .css, .png, _app/...) and source maps strictly return 404.
	webAppDir := filepath.Join(d.cfg.Hub.Root, "web", "app")
	webWallDir := filepath.Join(d.cfg.Hub.Root, "web", "wall")
	embeddedWeb := webapp.EmbeddedFS()
	appHandler := spaDirOrFallbackHandler("/app", []string{webAppDir}, embeddedWeb)
	wallHandler := spaDirOrFallbackHandler("/wall", []string{webWallDir, webAppDir}, embeddedWeb)
	mux.Handle("/app", appHandler)
	mux.Handle("/app/", appHandler)
	mux.Handle("/wall", wallHandler)
	mux.Handle("/wall/", wallHandler)
}

func spaDirOrFallbackHandler(mountPrefix string, dirs []string, fallback fs.FS) http.Handler {
	var fallbackHandler http.Handler
	if fallback != nil {
		fallbackHandler = webapp.NewHandler(fallback, webapp.Options{MountPrefix: mountPrefix})
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, dir := range dirs {
			if dir == "" {
				continue
			}
			if info, err := os.Stat(filepath.Join(dir, "index.html")); err == nil && !info.IsDir() {
				webapp.NewHandler(os.DirFS(dir), webapp.Options{MountPrefix: mountPrefix}).ServeHTTP(w, r)
				return
			}
		}
		if fallbackHandler != nil {
			fallbackHandler.ServeHTTP(w, r)
			return
		}
		http.NotFound(w, r)
	})
}

func staticDirHandler(dir string) http.Handler {
	fs := http.FileServer(http.Dir(dir))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if _, err := os.Stat(dir); err != nil {
			http.NotFound(w, r)
			return
		}
		fs.ServeHTTP(w, r)
	})
}

// startHubServices launches the background workers for Phase 1–4 services and returns a stop
// callback that drains them in strict reverse order.
func (d *daemon) startHubServices(bgCtx context.Context, bgWG *sync.WaitGroup) (func(), error) {
	if d.services == nil {
		return func() {}, nil
	}
	if d.services.buildQueue != nil {
		sockPath := filepath.Join(d.cfg.Hub.Root, "run", "buildd.sock")
		bs, err := buildq.ListenUnix(sockPath, d.services.buildQueue)
		if err != nil {
			return nil, fmt.Errorf("listen buildd socket %s: %w", sockPath, err)
		}
		d.services.buildSock = bs
	}
	if d.services.relaySvc != nil {
		if err := d.services.relaySvc.ReloadQueues(bgCtx); err != nil {
			d.log.Warn("reload relay queues after recovery", "err", err)
		}
	}
	if d.services.turnSched != nil {
		d.services.turnSched.Start(bgCtx)
	}
	if err := d.services.outboxEng.Start(bgCtx); err != nil {
		if d.services.buildSock != nil {
			_ = d.services.buildSock.Close(context.Background())
		}
		return nil, fmt.Errorf("start outbox engine: %w", err)
	}
	if err := d.services.sched.Start(bgCtx); err != nil {
		d.services.outboxEng.Stop()
		if d.services.buildSock != nil {
			_ = d.services.buildSock.Close(context.Background())
		}
		return nil, fmt.Errorf("start scheduler: %w", err)
	}
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		d.services.windowCtrl.Run(bgCtx)
	}()

	stop := func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
		defer cancel()
		if d.services.buildSock != nil {
			if err := d.services.buildSock.Close(shutCtx); err != nil {
				d.log.Warn("buildd socket close reported error", "err", err)
			}
		}
		if err := d.services.sched.Stop(shutCtx); err != nil {
			d.log.Warn("scheduler stop reported error", "err", err)
		}
		if d.services.turnSched != nil {
			if err := d.services.turnSched.Close(shutCtx); err != nil {
				d.log.Warn("turns scheduler close reported error", "err", err)
			}
		}
		d.services.outboxEng.Stop()
	}
	return stop, nil
}

// ---------- Thin port adapters bridging domain services to audit.Log & alerts.Service ----------

type outboxAuditAdapter struct{ log *audit.Log }

func (a outboxAuditAdapter) Record(ctx context.Context, ev outbox.AuditEvent) error {
	_, err := a.log.Append(ctx, audit.Entry{Actor: ev.Actor, OnBehalfOf: ev.OnBehalfOf, Action: ev.Action, Target: ev.Target, Details: ev.Details})
	return err
}

func (a outboxAuditAdapter) RecordTx(ctx context.Context, w *store.Writer, ev outbox.AuditEvent) error {
	_, err := a.log.AppendTx(ctx, w, audit.Entry{Actor: ev.Actor, OnBehalfOf: ev.OnBehalfOf, Action: ev.Action, Target: ev.Target, Details: ev.Details})
	return err
}

type nodesAuditAdapter struct{ log *audit.Log }

func (a nodesAuditAdapter) Record(ctx context.Context, ev nodes.AuditEvent) error {
	_, err := a.log.Append(ctx, audit.Entry{Actor: ev.Actor, Action: ev.Action, Target: ev.Target, Details: ev.Details})
	return err
}

type buildqAuditAdapter struct{ log *audit.Log }

func (a buildqAuditAdapter) RecordTx(ctx context.Context, w *store.Writer, ev buildq.AuditEvent) error {
	_, err := a.log.AppendTx(ctx, w, audit.Entry{Actor: ev.Actor, Action: ev.Action, Target: ev.Target, Details: ev.Details})
	return err
}

type devaccountsAuditAdapter struct{ log *audit.Log }

func (a devaccountsAuditAdapter) Record(ctx context.Context, ev devaccounts.AuditEvent) error {
	_, err := a.log.Append(ctx, audit.Entry{Actor: ev.Actor, Action: ev.Action, Target: ev.Target, Details: ev.Details})
	return err
}

func (a devaccountsAuditAdapter) RecordTx(ctx context.Context, w *store.Writer, ev devaccounts.AuditEvent) error {
	_, err := a.log.AppendTx(ctx, w, audit.Entry{Actor: ev.Actor, Action: ev.Action, Target: ev.Target, Details: ev.Details})
	return err
}

type schedulerAuditAdapter struct{ log *audit.Log }

func (a schedulerAuditAdapter) Record(ctx context.Context, ev scheduler.AuditEvent) error {
	_, err := a.log.Append(ctx, audit.Entry{Actor: ev.Actor, Action: ev.Action, Target: ev.Target, Details: ev.Detail})
	return err
}

type diagnosticsAlertAdapter struct{ svc *alerts.Service }

func (a diagnosticsAlertAdapter) Raise(ctx context.Context, occ diagnostics.AlertOccurrence) error {
	_, err := a.svc.Raise(ctx, alerts.RaiseInput{
		Kind: occ.Kind, Severity: occ.Severity, Source: occ.Source, SubjectRef: occ.SubjectRef, TitleKey: occ.TitleKey, DedupeKey: occ.DedupeKey, Detail: occ.Detail,
	})
	return err
}

type cleanupAlertAdapter struct{ svc *alerts.Service }

func (a cleanupAlertAdapter) Raise(ctx context.Context, al cleanup.Alert) error {
	_, err := a.svc.Raise(ctx, alerts.RaiseInput{
		Kind: al.Kind, Severity: al.Severity, Source: al.Source, SubjectRef: al.SubjectRef, DedupeKey: al.DedupeKey, Detail: al.Detail,
	})
	return err
}

func (a cleanupAlertAdapter) Clear(ctx context.Context, dedupeKey string) error {
	_, _, err := a.svc.Clear(ctx, dedupeKey)
	return err
}

type backupAlertAdapter struct{ svc *alerts.Service }

func (a backupAlertAdapter) Raise(ctx context.Context, al backup.Alert) error {
	_, err := a.svc.Raise(ctx, alerts.RaiseInput{
		Kind: al.Kind, Severity: al.Severity, Source: al.Source, SubjectRef: al.SubjectRef, DedupeKey: al.DedupeKey, Detail: al.Detail,
	})
	return err
}

func (a backupAlertAdapter) Clear(ctx context.Context, dedupeKey string) error {
	_, _, err := a.svc.Clear(ctx, dedupeKey)
	return err
}

type nodesAlertAdapter struct{ svc *alerts.Service }

func (a nodesAlertAdapter) Raise(ctx context.Context, al nodes.Alert) error {
	_, err := a.svc.Raise(ctx, alerts.RaiseInput{
		Kind: al.Kind, Severity: al.Severity, Source: al.Source, SubjectRef: al.SubjectRef, TitleKey: al.TitleKey, DedupeKey: al.DedupeKey, Detail: al.Params,
	})
	return err
}

func (a nodesAlertAdapter) Clear(ctx context.Context, dedupeKey string) error {
	_, _, err := a.svc.Clear(ctx, dedupeKey)
	return err
}

type buildqAlertAdapter struct{ svc *alerts.Service }

func (a buildqAlertAdapter) Raise(ctx context.Context, al buildq.Alert) error {
	_, err := a.svc.Raise(ctx, alerts.RaiseInput{
		Kind: al.Kind, Severity: al.Severity, Source: al.Source, SubjectRef: al.SubjectRef, Detail: map[string]any{"message": al.Message},
	})
	return err
}

type winSignAlertAdapter struct{ svc *alerts.Service }

func (a winSignAlertAdapter) RaiseAlert(ctx context.Context, ev signer.AlertEvent) error {
	_, err := a.svc.Raise(ctx, alerts.RaiseInput{
		Kind: ev.Kind, Severity: ev.Severity, Source: ev.Source, SubjectRef: ev.SubjectRef, TitleKey: ev.TitleKey, DedupeKey: ev.DedupeKey, Detail: ev.Params,
	})
	return err
}

type devinfoAlertAdapter struct{ svc *alerts.Service }

func (a devinfoAlertAdapter) Raise(ctx context.Context, occ devinfo.AlertOccurrence) error {
	_, err := a.svc.Raise(ctx, alerts.RaiseInput{
		Kind: occ.Kind, Severity: occ.Severity, Source: occ.Source, SubjectRef: occ.SubjectRef, TitleKey: occ.TitleKey, DedupeKey: occ.DedupeKey, Detail: occ.Detail,
	})
	return err
}

type backlogAlertAdapter struct{ svc *alerts.Service }

func (a backlogAlertAdapter) RaiseFeishuSyncFailed(ctx context.Context, subjectRef, dedupeKey, detail string) error {
	_, err := a.svc.Raise(ctx, alerts.RaiseInput{
		Kind: "feishu_sync_failed", Severity: "warning", Source: "backlog", SubjectRef: subjectRef, DedupeKey: dedupeKey, Detail: map[string]any{"detail": detail},
	})
	return err
}

type reportsAlertAdapter struct{ svc *alerts.Service }

func (a reportsAlertAdapter) Raise(ctx context.Context, al reports.Alert) error {
	_, err := a.svc.Raise(ctx, alerts.RaiseInput{
		Kind: al.Kind, Severity: al.Severity, Source: al.Source, SubjectRef: al.SubjectRef, DedupeKey: al.DedupeKey, Detail: al.Detail,
	})
	return err
}

type schedulerAlertAdapter struct{ svc *alerts.Service }

func (a schedulerAlertAdapter) Raise(ctx context.Context, al scheduler.Alert) error {
	_, err := a.svc.Raise(ctx, alerts.RaiseInput{
		Kind: al.Kind, Severity: al.Severity, Source: al.Source, SubjectRef: al.SubjectRef, DedupeKey: al.DedupeKey, Detail: al.Detail,
	})
	return err
}

func (a schedulerAlertAdapter) Clear(ctx context.Context, dedupeKey string) error {
	_, _, err := a.svc.Clear(ctx, dedupeKey)
	return err
}

type devinfoWinProviderAdapter struct{ svc *signer.WindowsSigningService }

func (a devinfoWinProviderAdapter) WindowsSigningProvider(ctx context.Context) (string, error) {
	p, _, err := a.svc.CurrentProvider(ctx)
	if err != nil {
		return "none", err
	}
	return p, nil
}

type backupRestorerAdapter struct{ mgr *backup.Manager }

func (a backupRestorerAdapter) RestoreLatest(ctx context.Context, destDir string) (restoredrill.RestoredSet, error) {
	sets, err := a.mgr.ListBackups(ctx, "")
	if err != nil {
		return restoredrill.RestoredSet{}, err
	}
	if len(sets) == 0 {
		return restoredrill.RestoredSet{}, errors.New("no backup sets available")
	}
	return restoredrill.RestoredSet{
		BackupSetID: sets[0].ID,
		DBPath:      filepath.Join(destDir, "guildhall.db"),
	}, nil
}
