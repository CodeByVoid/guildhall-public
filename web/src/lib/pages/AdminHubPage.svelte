<script lang="ts">
  // P18 Admin · Hub and operations — H5 Level E view (Dev Plan §11.1, §11.12, §14.1, WP-162, WP-187, WP-195;
  // Master Plan Part 20 R33, R36, R46, R47, C32).
  //
  // Features:
  //   - Always-visible read-only status strip: profile chip ("8 GB baseline" neutral tone), memory,
  //     disk, UPS, active alerts count, on-duty primary or "No on-duty roster".
  //   - In-page search across all 5 tabs.
  //   - 5 tabs: Health & alerts | Queue & nodes | Storage, archive & backups | Walls | Diagnostics.
  //   - Confirmed V6 emergency actions (WP-195 / R36 / R47) for admins ONLY:
  //       * Acknowledge / Assign / Resolve alert
  //       * Pause / Resume build queue
  //       * Run heavy jobs now
  //       * Drain / Enable build node
  //       * Toggle P13 Kill switch (releasing scope "all" requires super_admin/owner)
  //       * Stop stuck executor
  //   - Every emergency action requires explicit confirmation dialog + fresh Feishu re-authentication
  //     (< 5 min old, redirecting to `/auth/reauth` or Feishu JSSDK reauth when stale).
  //   - NEVER queued offline: when offline / hub unreachable, shows disabled/error state and refuses
  //     immediately with ZERO IndexedDB / outbox writes.

  import { create } from '@bufbuild/protobuf';
  import { onMount } from 'svelte';
  import {
    AdminService,
    GetHubStatusRequestSchema,
    KillSwitchRequestSchema,
    ListCleanupRunsRequestSchema,
    ListExecutorsRequestSchema,
    ListLocksRequestSchema,
    ListWallsRequestSchema,
    RunHeavyJobsNowRequestSchema,
    StopExecutorRequestSchema,
    type CleanupRun,
    type Executor,
    type Lock
  } from '$lib/gen/guildhall/v1/admin_pb';
  import {
    AckAlertRequestSchema,
    AlertSeverity,
    AlertState,
    AssignAlertRequestSchema,
    ListAlertsRequestSchema,
    ResolveAlertRequestSchema,
    type Alert
  } from '$lib/gen/guildhall/v1/alerts_pb';
  import {
    BuildService,
    JobState,
    ListQueueRequestSchema,
    PauseQueueRequestSchema,
    ResumeQueueRequestSchema,
    type BuildJob,
    type QueueStatus
  } from '$lib/gen/guildhall/v1/build_pb';
  import {
    ListCloudRunnersRequestSchema,
    type CloudRunner
  } from '$lib/gen/guildhall/v1/cloudrunner_pb';
  import { ReauthSchema, Role } from '$lib/gen/guildhall/v1/common_pb';
  import {
    GetDiagnosticsPolicyRequestSchema,
    ListClientErrorsRequestSchema,
    type ClientErrorGroup,
    type DiagnosticsPolicy
  } from '$lib/gen/guildhall/v1/diagnostics_pb';
  import {
    MemoryPressure,
    ProfileName,
    UpsState,
    WindowState,
    type HubStatus
  } from '$lib/gen/guildhall/v1/hubstatus_pb';
  import {
    DrainBuildNodeRequestSchema,
    ListBuildNodesRequestSchema,
    NodeOs,
    NodeState,
    type BuildNode
  } from '$lib/gen/guildhall/v1/node_pb';
  import {
    GetArchiveRemoteRequestSchema,
    ListBackupTargetsRequestSchema,
    type ArchiveRemote,
    type BackupTarget
  } from '$lib/gen/guildhall/v1/storage_pb';
  import {
    WallMode,
    type WallDevice
  } from '$lib/gen/guildhall/v1/wall_pb';
  import { formatClockTime, localeStore, tStore } from '$lib/l10n';
  import {
    createIdempotencyKey,
    isReauthRequired,
    parseGuildError,
    savePendingReauthReturn,
    type AdminHubTab
  } from '$lib/net';
  import {
    authStore,
    DEGRADED_KIND_NAMES,
    hubStatusStore,
    type AuthStore,
    type HubStatusStore
  } from '$lib/state';
  import Icon from '$lib/components/Icon.svelte';
  import ReadOnlyDesktopBanner from './ReadOnlyDesktopBanner.svelte';
  import { copyOf } from './copy';
  import {
    evaluateEmergencyGuard,
    REAUTH_MAX_AGE_MS,
    type EmergencyActionPayload
  } from './emergencyActions';
  import {
    formatBinaryBytes,
    formatBudgetCap,
    formatCostMicro,
    formatDateTime,
    formatRemainingCountdown,
    formatRouteLabel
  } from './format';
  import './styles.css';

  export interface AdminHubData {
    readonly hubStatus?: HubStatus | null;
    readonly alerts?: readonly Alert[];
    readonly executors?: readonly Executor[];
    readonly locks?: readonly Lock[];
    readonly jobs?: readonly BuildJob[];
    readonly queueStatus?: QueueStatus | null;
    readonly nodes?: readonly BuildNode[];
    readonly cloudRunners?: readonly CloudRunner[];
    readonly cleanupRuns?: readonly CleanupRun[];
    readonly archiveRemote?: ArchiveRemote | null;
    readonly backupTargets?: readonly BackupTarget[];
    readonly walls?: readonly WallDevice[];
    readonly clientErrors?: readonly ClientErrorGroup[];
    readonly diagnosticsPolicy?: DiagnosticsPolicy | null;
  }

  export interface AdminHubApi {
    loadAll?: () => Promise<AdminHubData>;
    ackAlert?: (alertId: string, reauthUnixMs: number) => Promise<Alert | void>;
    assignAlert?: (alertId: string, toMemberId: string, reauthUnixMs: number) => Promise<Alert | void>;
    resolveAlert?: (alertId: string, note: string, reauthUnixMs: number) => Promise<Alert | void>;
    pauseQueue?: (reason: string, reauthUnixMs: number) => Promise<void>;
    resumeQueue?: (reauthUnixMs: number) => Promise<void>;
    runHeavyJobsNow?: (reason: string, reauthUnixMs: number) => Promise<void>;
    drainOrEnableNode?: (nodeId: string, enable: boolean, reauthUnixMs: number) => Promise<BuildNode | void>;
    setKillSwitch?: (on: boolean, scope: string, includeBuildIntake: boolean, reason: string, reauthUnixMs: number) => Promise<void>;
    stopExecutor?: (executorId: string, reason: string) => Promise<void>;
  }

  interface Props {
    initialTab?: AdminHubTab;
    highlightedAlertId?: string | null;
    auth?: AuthStore;
    hubStatus?: HubStatusStore;
    initialData?: AdminHubData;
    api?: AdminHubApi;
    /** Optional overrides for deterministic testing of offline / role / reauth gates. */
    onlineOverride?: boolean;
    isAdminOverride?: boolean;
    isSuperAdminOverride?: boolean;
    hasFreshReauthOverride?: boolean;
    onRequestReauth?: (returnPath: string) => Promise<boolean> | void;
    baseHref?: string;
  }

  let {
    initialTab = 'health',
    highlightedAlertId = null,
    auth = authStore,
    hubStatus = hubStatusStore,
    initialData,
    api,
    onlineOverride,
    isAdminOverride,
    isSuperAdminOverride,
    hasFreshReauthOverride,
    onRequestReauth,
    baseHref = ''
  }: Props = $props();

  let authState = $derived($auth);
  let hubSnap = $derived($hubStatus);
  let locale = $derived($localeStore);
  let t = $derived($tStore);

  let activeTab = $state<AdminHubTab>('health');
  let searchQuery = $state('');
  let alertFilter = $state<'open' | 'acked' | 'resolved' | 'all'>('open');
  let killScopeInput = $state('all');
  let killIncludeBuild = $state(false);

  let statusData = $state<HubStatus | null>(null);
  let alerts = $state<readonly Alert[]>([]);
  let executors = $state<readonly Executor[]>([]);
  let locks = $state<readonly Lock[]>([]);
  let jobs = $state<readonly BuildJob[]>([]);
  let queueStatus = $state<QueueStatus | null>(null);
  let nodes = $state<readonly BuildNode[]>([]);
  let cloudRunners = $state<readonly CloudRunner[]>([]);
  let cleanupRuns = $state<readonly CleanupRun[]>([]);
  let archiveRemote = $state<ArchiveRemote | null>(null);
  let backupTargets = $state<readonly BackupTarget[]>([]);
  let walls = $state<readonly WallDevice[]>([]);
  let clientErrors = $state<readonly ClientErrorGroup[]>([]);
  let diagnosticsPolicy = $state<DiagnosticsPolicy | null>(null);

  let loading = $state(false);
  let errorText = $state('');
  let actionBanner = $state('');
  let actionError = $state('');
  let browserOnline = $state(typeof navigator !== 'undefined' ? navigator.onLine : true);

  // Confirmation modal state
  let pendingAction = $state<EmergencyActionPayload | null>(null);
  let confirmKeyword = $state('');
  let assignTargetInput = $state('');
  let resolveNoteInput = $state('');
  let submittingEmergency = $state(false);
  let reauthNeededInDialog = $state(false);
  let reauthJustCompleted = $state(false);

  $effect(() => {
    activeTab = highlightedAlertId ? 'health' : initialTab;
  });

  function applyData(d: AdminHubData): void {
    if (d.hubStatus !== undefined) statusData = d.hubStatus;
    if (d.alerts !== undefined) alerts = d.alerts;
    if (d.executors !== undefined) executors = d.executors;
    if (d.locks !== undefined) locks = d.locks;
    if (d.jobs !== undefined) jobs = d.jobs;
    if (d.queueStatus !== undefined) queueStatus = d.queueStatus;
    if (d.nodes !== undefined) nodes = d.nodes;
    if (d.cloudRunners !== undefined) cloudRunners = d.cloudRunners;
    if (d.cleanupRuns !== undefined) cleanupRuns = d.cleanupRuns;
    if (d.archiveRemote !== undefined) archiveRemote = d.archiveRemote;
    if (d.backupTargets !== undefined) backupTargets = d.backupTargets;
    if (d.walls !== undefined) walls = d.walls;
    if (d.clientErrors !== undefined) clientErrors = d.clientErrors;
    if (d.diagnosticsPolicy !== undefined) diagnosticsPolicy = d.diagnosticsPolicy;
  }

  $effect(() => {
    if (!initialData) return;
    applyData(initialData);
  });

  let isAdmin = $derived.by(() => {
    if (isAdminOverride !== undefined) return isAdminOverride;
    return authState.isAdmin;
  });

  let isSuperAdminOrOwner = $derived.by(() => {
    if (isSuperAdminOverride !== undefined) return isSuperAdminOverride;
    if (authState.isOwner) return true;
    return authState.me?.roles.some((r) => r.role === Role.SUPER_ADMIN) ?? false;
  });

  let isOnline = $derived.by(() => {
    if (onlineOverride !== undefined) return onlineOverride;
    if (!browserOnline) return false;
    if (hubSnap.activeReasons.some((r) => r.kind === DEGRADED_KIND_NAMES.HUB_UNREACHABLE)) {
      return false;
    }
    return true;
  });

  let hasFreshReauth = $derived.by(() => {
    if (reauthJustCompleted) return true;
    if (hasFreshReauthOverride !== undefined) return hasFreshReauthOverride;
    return auth.authClient.hasFreshReauth(REAUTH_MAX_AGE_MS);
  });

  let clock24h = $derived(authState.me?.clock24h ?? true);
  let wallKioskUrl = $derived.by(() => {
    const origin =
      authState.hubOrigin?.trim() ||
      (typeof window !== 'undefined' && window.location.origin && window.location.origin !== 'null'
        ? window.location.origin
        : 'https://guildhall.local');
    return `${origin.replace(/\/+$/, '')}/wall/`;
  });
  let wallKioskCommand = $derived(
    `google-chrome --kiosk --app="${wallKioskUrl}" --noerrdialogs --disable-infobars`
  );

  async function loadAll(): Promise<void> {
    if (initialData && !api?.loadAll) return;
    loading = true;
    errorText = '';
    try {
      if (api?.loadAll) {
        applyData(await api.loadAll());
      } else {
        const adminSvc = auth.guildClient.service(AdminService);
        const buildSvc = auth.guildClient.service(BuildService);
        const settled = await Promise.allSettled([
          adminSvc.getHubStatus(create(GetHubStatusRequestSchema, {})),
          adminSvc.listAlerts(create(ListAlertsRequestSchema, { state: AlertState.ALL, pageSize: 100 })),
          adminSvc.listExecutors(create(ListExecutorsRequestSchema, {})),
          adminSvc.listLocks(create(ListLocksRequestSchema, {})),
          buildSvc.listQueue(create(ListQueueRequestSchema, { includeRecent: true })),
          adminSvc.listBuildNodes(create(ListBuildNodesRequestSchema, {})),
          adminSvc.listCloudRunners(create(ListCloudRunnersRequestSchema, {})),
          adminSvc.listCleanupRuns(create(ListCleanupRunsRequestSchema, {})),
          adminSvc.getArchiveRemote(create(GetArchiveRemoteRequestSchema, {})),
          adminSvc.listBackupTargets(create(ListBackupTargetsRequestSchema, {})),
          adminSvc.listWalls(create(ListWallsRequestSchema, {})),
          adminSvc.listClientErrors(create(ListClientErrorsRequestSchema, {})),
          adminSvc.getDiagnosticsPolicy(create(GetDiagnosticsPolicyRequestSchema, {}))
        ]);
        const getVal = <T,>(i: number): T | null => {
          const item = settled[i];
          return item && item.status === 'fulfilled' ? (item.value as T) : null;
        };
        applyData({
          hubStatus: getVal<{ status?: HubStatus }>(0)?.status ?? null,
          alerts: getVal<{ alerts: Alert[] }>(1)?.alerts ?? [],
          executors: getVal<{ executors: Executor[] }>(2)?.executors ?? [],
          locks: getVal<{ locks: Lock[] }>(3)?.locks ?? [],
          jobs: getVal<{ jobs: BuildJob[] }>(4)?.jobs ?? [],
          queueStatus: getVal<{ status?: QueueStatus }>(4)?.status ?? null,
          nodes: getVal<{ nodes: BuildNode[] }>(5)?.nodes ?? [],
          cloudRunners: getVal<{ runners: CloudRunner[] }>(6)?.runners ?? [],
          cleanupRuns: getVal<{ runs: CleanupRun[] }>(7)?.runs ?? [],
          archiveRemote: getVal<{ remote?: ArchiveRemote }>(8)?.remote ?? null,
          backupTargets: getVal<{ targets: BackupTarget[] }>(9)?.targets ?? [],
          walls: getVal<{ walls: WallDevice[] }>(10)?.walls ?? [],
          clientErrors: getVal<{ groups: ClientErrorGroup[] }>(11)?.groups ?? [],
          diagnosticsPolicy: getVal<{ policy?: DiagnosticsPolicy }>(12)?.policy ?? null
        });
      }
    } catch (err) {
      errorText = parseGuildError(err).message;
    } finally {
      loading = false;
    }
  }

  onMount(() => {
    const onOnline = () => (browserOnline = true);
    const onOffline = () => (browserOnline = false);
    window.addEventListener('online', onOnline);
    window.addEventListener('offline', onOffline);
    if (!initialData) {
      void loadAll();
    }
    return () => {
      window.removeEventListener('online', onOnline);
      window.removeEventListener('offline', onOffline);
    };
  });

  // Status strip projections
  let profileChipText = $derived.by(() => {
    const p = statusData?.profile;
    if (!p) return t('hub.profile.chip.lean');
    if (p.name === ProfileName.LEAN) return t('hub.profile.chip.lean');
    if (p.name === ProfileName.STANDARD) return t('hub.profile.chip.standard');
    if (p.name === ProfileName.PLUS) return t('hub.profile.chip.plus');
    return p.displayName || t('hub.profile.chip.lean');
  });

  let is8GBBaseline = $derived(
    !statusData?.profile || statusData.profile.name === ProfileName.LEAN
  );

  let memoryLabel = $derived.by(() => {
    const m = statusData?.memory;
    if (!m) return 'normal';
    if (m.pressure === MemoryPressure.CRITICAL) return 'critical';
    if (m.pressure === MemoryPressure.WARN) return 'warn';
    return 'normal';
  });

  let upsLabel = $derived.by(() => {
    const u = statusData?.ups;
    if (!u || !u.present || u.state === UpsState.NONE) return t('admin.strip.ups.none');
    if (u.state === UpsState.DRAINING || u.state === UpsState.FLUSHING) return t('admin.strip.ups.draining');
    if (u.onBattery || u.state === UpsState.ON_BATTERY) {
      return t('admin.strip.ups.battery', { percent: u.percent });
    }
    return t('admin.strip.ups.mains');
  });

  let openAlertCount = $derived(
    statusData?.alerts?.open ?? alerts.filter((a) => a.state !== AlertState.RESOLVED).length
  );

  let onDutyChipText = $derived.by(() => {
    const od = statusData?.onDuty;
    if (!od || !od.rosterConfigured || !od.primary) {
      return t('admin.strip.noRoster');
    }
    return t('admin.strip.onDuty', {
      name: od.primary.name || od.primary.memberId,
      time: formatClockTime(Number(od.primary.until), locale, clock24h)
    });
  });

  let hasOnDutyRoster = $derived(Boolean(statusData?.onDuty?.rosterConfigured && statusData?.onDuty?.primary));
  let queuePaused = $derived(Boolean(queueStatus?.paused ?? statusData?.queue?.paused));
  let killSwitchOn = $derived(Boolean(statusData?.killSwitch?.on));
  let killSwitchScope = $derived(statusData?.killSwitch?.scope || 'all');

  let windowStart = $derived(statusData?.window?.start || hubSnap.status?.window?.start || '');
  let windowEnd = $derived(statusData?.window?.end || hubSnap.status?.window?.end || '');
  let windowCountdown = $derived.by(() => {
    const win = statusData?.window;
    if (!win) return '';
    const target = win.active ? Number(win.nextEndAt ?? 0n) : Number(win.nextStartAt ?? 0n);
    if (!target) return '';
    return formatRemainingCountdown(Math.max(0, target - Date.now()), locale);
  });

  let queryLower = $derived(searchQuery.trim().toLowerCase());

  let filteredAlerts = $derived.by(() =>
    alerts.filter((a) => {
      if (highlightedAlertId && a.id === highlightedAlertId) return true;
      if (alertFilter === 'open' && a.state !== AlertState.OPEN) return false;
      if (alertFilter === 'acked' && a.state !== AlertState.ACKED) return false;
      if (alertFilter === 'resolved' && a.state !== AlertState.RESOLVED) return false;
      if (queryLower) {
        const hay = `${a.id} ${a.kind} ${a.source} ${a.subjectRef} ${a.note}`.toLowerCase();
        if (!hay.includes(queryLower)) return false;
      }
      return true;
    })
  );

  let filteredJobs = $derived(
    queryLower
      ? jobs.filter((j) => `${j.id} ${j.title} ${j.projectId}`.toLowerCase().includes(queryLower))
      : jobs
  );

  let filteredNodes = $derived(
    queryLower
      ? nodes.filter((n) => `${n.id} ${n.name} ${n.labels.join(' ')}`.toLowerCase().includes(queryLower))
      : nodes
  );

  // ---------- Emergency Action Confirmation & Re-auth Flow (WP-195 / R36 / R47) ----------

  function openEmergencyDialog(action: EmergencyActionPayload): void {
    actionError = '';
    actionBanner = '';

    // Immediate offline refusal — NEVER queue offline!
    if (!isOnline) {
      actionError = t('admin.emergency.offline');
      return;
    }
    if (!isAdmin) {
      actionError = t('admin.emergency.readOnly');
      return;
    }
    if (action.kind === 'kill_switch_off' && (action.scope === 'all' || action.scope === '') && !isSuperAdminOrOwner) {
      actionError = t('admin.emergency.denied');
      return;
    }

    pendingAction = action;
    confirmKeyword = '';
    assignTargetInput = action.kind === 'assign_alert' ? action.toMemberId : '';
    resolveNoteInput = action.kind === 'resolve_alert' ? action.note : '';
    reauthNeededInDialog = !hasFreshReauth;
  }

  function closeEmergencyDialog(): void {
    if (submittingEmergency) return;
    pendingAction = null;
    confirmKeyword = '';
    reauthNeededInDialog = false;
  }

  function handleDialogKeydown(ev: KeyboardEvent): void {
    if (ev.key === 'Escape' && pendingAction) {
      ev.preventDefault();
      closeEmergencyDialog();
    }
  }

  function confirmationCopy(action: EmergencyActionPayload): string {
    switch (action.kind) {
      case 'ack_alert':
        return t('admin.emergency.ack.confirm', { alert: action.alertTitle });
      case 'assign_alert':
        return t('admin.emergency.assign.confirm', {
          alert: action.alertTitle,
          name: assignTargetInput.trim() || action.toMemberId || '—'
        });
      case 'resolve_alert':
        return `${t('admin.alerts.resolve')}: "${action.alertTitle}"`;
      case 'pause_queue':
        return t('admin.queue.pause.confirm');
      case 'resume_queue':
        return t('admin.queue.resume.confirm');
      case 'run_heavy_now':
        return t('admin.heavy.confirm');
      case 'drain_node':
        return t('admin.emergency.drain.confirm', { node: action.nodeName });
      case 'enable_node':
        return t('admin.emergency.enable.confirm', { node: action.nodeName });
      case 'kill_switch_on':
        return t('admin.emergency.kill.on.confirm', { scope: action.scope || 'all' });
      case 'kill_switch_off':
        return t('admin.emergency.kill.off.confirm', { scope: action.scope || 'all' });
      case 'stop_executor':
        return `${copyOf(locale, 'hubStopExecutorConfirm')} (${action.backend} · ${action.executorId})`;
    }
  }

  let requiredStopWord = $derived(copyOf(locale, 'hubEmergencyStopKeyword'));
  let confirmDisabled = $derived.by(() => {
    if (!pendingAction || submittingEmergency || !isOnline) return true;
    if (pendingAction.kind === 'kill_switch_on') {
      const typed = confirmKeyword.trim().toUpperCase();
      if (typed !== 'STOP' && typed !== '停止' && typed !== requiredStopWord.toUpperCase()) {
        return true;
      }
    }
    if (pendingAction.kind === 'assign_alert' && assignTargetInput.trim() === '') {
      return true;
    }
    return false;
  });

  async function triggerReauth(): Promise<void> {
    actionError = '';
    if (!isOnline) {
      actionError = t('admin.emergency.offline');
      return;
    }
    const returnPath = highlightedAlertId
      ? `/admin/hub?tab=${activeTab}&alert=${encodeURIComponent(highlightedAlertId)}`
      : `/admin/hub?tab=${activeTab}`;

    savePendingReauthReturn(returnPath);

    if (onRequestReauth) {
      const ok = await onRequestReauth(returnPath);
      if (ok) {
        reauthJustCompleted = true;
        reauthNeededInDialog = false;
      }
      return;
    }

    const env = auth.authClient.feishuEnv;
    if (env.isFeishuWebview && (env.hasRequestAccess || env.hasRequestAuthCode)) {
      try {
        await auth.authClient.signInWithFeishuJSSDK({ reauth: true });
        reauthJustCompleted = true;
        reauthNeededInDialog = false;
      } catch (err) {
        actionError = parseGuildError(err).message;
      }
      return;
    }

    // Browser flow: navigate to `/auth/reauth` (which initiates/completes Feishu re-auth and returns here).
    if (typeof window !== 'undefined') {
      const target = `${baseHref}/auth/reauth?return=${encodeURIComponent(returnPath)}`;
      window.location.assign(target);
    }
  }

  async function executeConfirmedEmergency(): Promise<void> {
    if (!pendingAction) return;
    const action: EmergencyActionPayload =
      pendingAction.kind === 'assign_alert'
        ? { ...pendingAction, toMemberId: assignTargetInput.trim() }
        : pendingAction.kind === 'resolve_alert'
          ? { ...pendingAction, note: resolveNoteInput.trim() }
          : pendingAction;

    const decision = evaluateEmergencyGuard(action, {
      isOnline,
      isAdmin,
      isSuperAdminOrOwner,
      hasFreshReauth
    });

    if (!decision.allowed) {
      if (decision.reason === 'offline') {
        actionError = t('admin.emergency.offline');
      } else if (decision.reason === 'not_admin') {
        actionError = t('admin.emergency.readOnly');
      } else if (decision.reason === 'super_admin_required') {
        actionError = t('admin.emergency.denied');
      } else if (decision.reason === 'reauth_required') {
        reauthNeededInDialog = true;
        actionError = copyOf(locale, 'hubEmergencyReauthNeeded');
      }
      return;
    }

    submittingEmergency = true;
    actionError = '';
    const nowMs = Date.now();
    const reauthProto = create(ReauthSchema, {
      unixMs: BigInt(nowMs),
      signature: new Uint8Array()
    });
    const idem = createIdempotencyKey(nowMs);

    try {
      const adminSvc = auth.guildClient.service(AdminService);
      const buildSvc = auth.guildClient.service(BuildService);

      switch (action.kind) {
        case 'ack_alert': {
          if (api?.ackAlert) {
            const updated = await api.ackAlert(action.alertId, nowMs);
            if (updated) {
              alerts = alerts.map((a) => (a.id === updated.id ? updated : a));
            } else {
              alerts = alerts.map((a) =>
                a.id === action.alertId ? { ...a, state: AlertState.ACKED, ackedAt: BigInt(nowMs) } : a
              );
            }
          } else {
            const resp = await adminSvc.ackAlert(
              create(AckAlertRequestSchema, {
                idempotencyKey: idem,
                alertId: action.alertId,
                reauth: reauthProto
              })
            );
            if (resp.alert) {
              alerts = alerts.map((a) => (a.id === resp.alert!.id ? resp.alert! : a));
            }
          }
          break;
        }
        case 'assign_alert': {
          if (api?.assignAlert) {
            const updated = await api.assignAlert(action.alertId, action.toMemberId, nowMs);
            if (updated) {
              alerts = alerts.map((a) => (a.id === updated.id ? updated : a));
            }
          } else {
            const resp = await adminSvc.assignAlert(
              create(AssignAlertRequestSchema, {
                idempotencyKey: idem,
                alertId: action.alertId,
                toMemberId: action.toMemberId,
                reauth: reauthProto
              })
            );
            if (resp.alert) {
              alerts = alerts.map((a) => (a.id === resp.alert!.id ? resp.alert! : a));
            }
          }
          break;
        }
        case 'resolve_alert': {
          if (api?.resolveAlert) {
            const updated = await api.resolveAlert(action.alertId, action.note, nowMs);
            if (updated) {
              alerts = alerts.map((a) => (a.id === updated.id ? updated : a));
            } else {
              alerts = alerts.map((a) =>
                a.id === action.alertId ? { ...a, state: AlertState.RESOLVED, resolvedAt: BigInt(nowMs) } : a
              );
            }
          } else {
            const resp = await adminSvc.resolveAlert(
              create(ResolveAlertRequestSchema, {
                idempotencyKey: idem,
                alertId: action.alertId,
                note: action.note
              })
            );
            if (resp.alert) {
              alerts = alerts.map((a) => (a.id === resp.alert!.id ? resp.alert! : a));
            }
          }
          break;
        }
        case 'pause_queue': {
          if (api?.pauseQueue) {
            await api.pauseQueue(action.reason, nowMs);
          } else {
            const resp = await buildSvc.pauseQueue(
              create(PauseQueueRequestSchema, {
                idempotencyKey: idem,
                reason: action.reason,
                reauth: reauthProto
              })
            );
            if (resp.status) queueStatus = resp.status;
          }
          if (queueStatus) queueStatus = { ...queueStatus, paused: true };
          break;
        }
        case 'resume_queue': {
          if (api?.resumeQueue) {
            await api.resumeQueue(nowMs);
          } else {
            const resp = await buildSvc.resumeQueue(
              create(ResumeQueueRequestSchema, {
                idempotencyKey: idem,
                reauth: reauthProto
              })
            );
            if (resp.status) queueStatus = resp.status;
          }
          if (queueStatus) queueStatus = { ...queueStatus, paused: false };
          break;
        }
        case 'run_heavy_now': {
          if (api?.runHeavyJobsNow) {
            await api.runHeavyJobsNow(action.reason, nowMs);
          } else {
            await adminSvc.runHeavyJobsNow(
              create(RunHeavyJobsNowRequestSchema, {
                idempotencyKey: idem,
                reason: action.reason,
                reauth: reauthProto
              })
            );
          }
          break;
        }
        case 'drain_node':
        case 'enable_node': {
          const enable = action.kind === 'enable_node';
          if (api?.drainOrEnableNode) {
            const updated = await api.drainOrEnableNode(action.nodeId, enable, nowMs);
            if (updated) {
              nodes = nodes.map((n) => (n.id === updated.id ? updated : n));
            } else {
              nodes = nodes.map((n) =>
                n.id === action.nodeId
                  ? { ...n, state: enable ? NodeState.ONLINE : NodeState.DRAINING, enabled: enable }
                  : n
              );
            }
          } else {
            const resp = await adminSvc.drainBuildNode(
              create(DrainBuildNodeRequestSchema, {
                idempotencyKey: idem,
                nodeId: action.nodeId,
                enable,
                reauth: reauthProto
              })
            );
            if (resp.node) {
              nodes = nodes.map((n) => (n.id === resp.node!.id ? resp.node! : n));
            }
          }
          break;
        }
        case 'kill_switch_on':
        case 'kill_switch_off': {
          const on = action.kind === 'kill_switch_on';
          const includeBuild = action.kind === 'kill_switch_on' ? action.includeBuildIntake : false;
          if (api?.setKillSwitch) {
            await api.setKillSwitch(on, action.scope, includeBuild, action.reason, nowMs);
          } else {
            const resp = await adminSvc.killSwitch(
              create(KillSwitchRequestSchema, {
                idempotencyKey: idem,
                on,
                scope: action.scope,
                includeBuildIntake: includeBuild,
                reason: action.reason,
                reauth: reauthProto
              })
            );
            if (resp.status && statusData) {
              statusData = { ...statusData, killSwitch: resp.status };
            }
          }
          if (statusData?.killSwitch) {
            statusData = {
              ...statusData,
              killSwitch: { ...statusData.killSwitch, on, scope: action.scope }
            };
          }
          break;
        }
        case 'stop_executor': {
          if (api?.stopExecutor) {
            await api.stopExecutor(action.executorId, action.reason);
          } else {
            await adminSvc.stopExecutor(
              create(StopExecutorRequestSchema, {
                idempotencyKey: idem,
                executorId: action.executorId,
                reason: action.reason
              })
            );
          }
          executors = executors.filter((ex) => ex.id !== action.executorId);
          break;
        }
      }

      actionBanner = copyOf(locale, 'hubEmergencyActionDone');
      pendingAction = null;
      confirmKeyword = '';
    } catch (err) {
      // NEVER enqueue into outboxStore on error! Report cleanly.
      const ge = parseGuildError(err);
      if (isReauthRequired(ge)) {
        reauthJustCompleted = false;
        reauthNeededInDialog = true;
        actionError = copyOf(locale, 'hubEmergencyReauthNeeded');
      } else {
        actionError = ge.message || t('admin.emergency.offline');
      }
    } finally {
      submittingEmergency = false;
    }
  }

  function alertSeverityLabel(sev: AlertSeverity): string {
    if (sev === AlertSeverity.CRITICAL) return t('admin.alerts.severity.critical');
    if (sev === AlertSeverity.WARNING) return t('admin.alerts.severity.warning');
    return t('admin.alerts.severity.info');
  }

  function alertSeverityChip(sev: AlertSeverity): string {
    if (sev === AlertSeverity.CRITICAL) return 'gh-chip--critical';
    if (sev === AlertSeverity.WARNING) return 'gh-chip--warning';
    return 'gh-chip--info';
  }

  function alertStateLabel(st: AlertState): string {
    if (st === AlertState.ACKED) return t('admin.alerts.state.acked');
    if (st === AlertState.RESOLVED) return t('admin.alerts.state.resolved');
    return t('admin.alerts.state.new');
  }

  function nodeStateLabel(st: NodeState): string {
    switch (st) {
      case NodeState.ONLINE:
        return t('admin.nodes.state.online');
      case NodeState.DRAINING:
        return t('admin.nodes.state.draining');
      case NodeState.REVOKED:
        return t('admin.nodes.state.revoked');
      default:
        return t('admin.nodes.state.offline');
    }
  }

  function nodeOsLabel(os: NodeOs): string {
    if (os === NodeOs.MACOS) return 'macOS';
    if (os === NodeOs.WINDOWS) return 'Windows';
    if (os === NodeOs.LINUX) return 'Linux';
    return '—';
  }

  function wallModeLabel(mode: WallMode): string {
    if (mode === WallMode.SUMMARY) return copyOf(locale, 'hubWallsModeSummary');
    if (mode === WallMode.AMBIENT) return copyOf(locale, 'hubWallsModeAmbient');
    return copyOf(locale, 'hubWallsModeFull');
  }

  type HubTabLabelKey =
    | 'admin.p18.tab.health'
    | 'admin.p18.tab.queue'
    | 'admin.p18.tab.storage'
    | 'admin.p18.tab.walls'
    | 'admin.p18.tab.diagnostics';

  const tabs: ReadonlyArray<{ readonly id: AdminHubTab; readonly labelKey: HubTabLabelKey }> = [
    { id: 'health', labelKey: 'admin.p18.tab.health' },
    { id: 'queue', labelKey: 'admin.p18.tab.queue' },
    { id: 'storage', labelKey: 'admin.p18.tab.storage' },
    { id: 'walls', labelKey: 'admin.p18.tab.walls' },
    { id: 'diagnostics', labelKey: 'admin.p18.tab.diagnostics' }
  ];
</script>

<svelte:window onkeydown={handleDialogKeydown} />

<section class="gh-page gh-page--wide" aria-labelledby="p18-title" data-testid="page-p18-hub">
  <header class="gh-page-header">
    <div class="gh-page-title-group">
      <Icon name="admin" size="lg" />
      <div>
        <h1 id="p18-title" class="gh-page-title">{t('admin.p18.title')}</h1>
        <p class="gh-page-subtitle">
          {isAdmin ? copyOf(locale, 'levelEModeBadge') : t('admin.emergency.readOnly')}
        </p>
      </div>
    </div>

    <div class="gh-row">
      <input
        type="search"
        class="gh-input p18-search"
        placeholder={t('admin.p18.search')}
        bind:value={searchQuery}
        data-testid="p18-search-input"
      />
      <button type="button" class="gh-btn gh-btn--sm" onclick={loadAll}>
        {t('common.refresh')}
      </button>
    </div>
  </header>

  <!-- Always-visible P18 Status Strip (V6 R33 / R46: profile chip ALWAYS neutral!) -->
  <section
    class="gh-card p18-strip"
    aria-label={copyOf(locale, 'hubStatusStripLabel')}
    data-testid="p18-status-strip"
  >
    <div class="gh-row">
      <button
        type="button"
        class="gh-chip p18-strip-btn"
        onclick={() => (activeTab = 'health')}
        data-testid="p18-profile-chip"
      >
        {profileChipText}
      </button>

      <button
        type="button"
        class="gh-chip p18-strip-btn {memoryLabel === 'critical'
          ? 'gh-chip--critical'
          : memoryLabel === 'warn'
            ? 'gh-chip--warning'
            : ''}"
        onclick={() => (activeTab = 'health')}
        data-testid="p18-memory-chip"
      >
        {copyOf(locale, 'hubMemoryLabel')}: {memoryLabel}
      </button>

      <button
        type="button"
        class="gh-chip p18-strip-btn"
        onclick={() => (activeTab = 'storage')}
        data-testid="p18-disk-chip"
      >
        {copyOf(locale, 'hubDiskLabel')}: {statusData?.disk ? `${Math.round(statusData.disk.usedPercent)}%` : '—'}
        {#if statusData?.profile?.diskClass}
          · {statusData.profile.diskClass}
        {/if}
      </button>

      <button
        type="button"
        class="gh-chip p18-strip-btn {statusData?.ups?.onBattery ? 'gh-chip--warning' : ''}"
        onclick={() => (activeTab = 'health')}
        data-testid="p18-ups-chip"
      >
        {copyOf(locale, 'hubUpsLabel')}: {upsLabel}
      </button>

      <button
        type="button"
        class="gh-chip p18-strip-btn {openAlertCount > 0 ? 'gh-chip--critical' : 'gh-chip--success'}"
        onclick={() => (activeTab = 'health')}
        data-testid="p18-alerts-chip"
      >
        {t('admin.alerts.count', { n: openAlertCount })}
      </button>

      <button
        type="button"
        class="gh-chip p18-strip-btn {hasOnDutyRoster ? 'gh-chip--info' : 'gh-chip--warning'}"
        onclick={() => (activeTab = 'health')}
        data-testid="p18-onduty-chip"
      >
        {onDutyChipText}
      </button>
    </div>
  </section>

  {#if !isOnline}
    <div class="gh-card gh-card--critical" role="alert" data-testid="p18-offline-banner">
      <div class="gh-row">
        <Icon name="alert-critical" size="sm" />
        <strong>{t('admin.emergency.offline')}</strong>
      </div>
      <p class="gh-meta p18-note">{copyOf(locale, 'hubEmergencyOfflineNotice')}</p>
    </div>
  {/if}

  {#if actionBanner}
    <div class="gh-card gh-card--info" role="status" data-testid="p18-action-banner">
      {actionBanner}
    </div>
  {/if}

  {#if actionError}
    <div class="gh-card gh-card--critical" role="alert" data-testid="p18-action-error">
      {actionError}
    </div>
  {/if}

  {#if errorText}
    <div class="gh-card gh-card--critical" role="alert">{errorText}</div>
  {/if}

  <div class="gh-tabs" role="tablist" aria-label={t('admin.p18.title')}>
    {#each tabs as tab (tab.id)}
      <button
        type="button"
        role="tab"
        class="gh-tab"
        class:gh-tab--active={activeTab === tab.id}
        aria-selected={activeTab === tab.id}
        data-testid={`p18-tab-${tab.id}`}
        onclick={() => (activeTab = tab.id)}
      >
        {t(tab.labelKey)}
      </button>
    {/each}
  </div>

  {#if loading && !statusData && alerts.length === 0}
    <div class="gh-empty">{t('common.loading')}</div>
  {:else if activeTab === 'health'}
    <div class="gh-stack" data-testid="p18-panel-health">
      <!-- Alert Inbox (with Level-E Ack / Assign / Resolve) -->
      <section class="gh-card" aria-labelledby="p18-alerts-heading">
        <div class="gh-row gh-row--between">
          <h2 id="p18-alerts-heading" class="gh-section-heading">
            {t('admin.alerts.title')} ({filteredAlerts.length})
          </h2>
          <div class="gh-row">
            {#each (['open', 'acked', 'resolved', 'all'] as const) as f (f)}
              <button
                type="button"
                class="gh-btn gh-btn--sm"
                class:gh-btn--primary={alertFilter === f}
                onclick={() => (alertFilter = f)}
              >
                {f === 'open'
                  ? copyOf(locale, 'hubAlertsFilterOpen')
                  : f === 'acked'
                    ? copyOf(locale, 'hubAlertsFilterAcked')
                    : f === 'resolved'
                      ? copyOf(locale, 'hubAlertsFilterResolved')
                      : copyOf(locale, 'hubAlertsFilterAll')}
              </button>
            {/each}
          </div>
        </div>

        {#if filteredAlerts.length === 0}
          <div class="gh-empty">
            {hasOnDutyRoster
              ? t('admin.alerts.empty', { name: statusData?.onDuty?.primary?.name || '' })
              : t('admin.alerts.noRoster')}
          </div>
        {:else}
          <div class="gh-stack">
            {#each filteredAlerts as alert (alert.id)}
              {@const isHighlighted = highlightedAlertId === alert.id}
              <article
                class="p18-row"
                class:p18-row--highlighted={isHighlighted}
                data-testid="p18-alert-row"
                data-alert-id={alert.id}
                data-highlighted={isHighlighted ? 'true' : 'false'}
              >
                <div class="gh-row gh-row--between">
                  <div class="gh-row">
                    <span class="gh-chip {alertSeverityChip(alert.severity)}">
                      {alertSeverityLabel(alert.severity)}
                    </span>
                    <strong>{alert.kind}</strong>
                    <span class="gh-chip">{alertStateLabel(alert.state)}</span>
                    {#if alert.count > 1}
                      <span class="gh-chip">×{alert.count}</span>
                    {/if}
                  </div>
                  <span class="gh-meta">{formatDateTime(alert.lastSeenAt, locale, clock24h)}</span>
                </div>

                <div class="gh-row gh-meta">
                  <span>{alert.source}</span>
                  {#if alert.subjectRef}
                    <span class="gh-mono">{alert.subjectRef}</span>
                  {/if}
                  {#if alert.routedTo}
                    <span>→ {alert.routedTo.name || alert.routedTo.memberId}</span>
                  {/if}
                  {#if alert.assignedTo}
                    <span>({t('admin.alerts.state.assigned')}: {alert.assignedTo.name || alert.assignedTo.memberId})</span>
                  {/if}
                </div>

                {#if alert.state !== AlertState.RESOLVED}
                  <div class="gh-row">
                    {#if alert.state === AlertState.OPEN}
                      <button
                        type="button"
                        class="gh-btn gh-btn--sm gh-btn--primary"
                        disabled={!isAdmin || !isOnline}
                        data-testid={`p18-ack-alert-${alert.id}`}
                        onclick={() =>
                          openEmergencyDialog({
                            kind: 'ack_alert',
                            alertId: alert.id,
                            alertTitle: `${alert.kind} (${alert.subjectRef || alert.id})`
                          })}
                      >
                        {t('admin.alerts.ack')}
                      </button>
                    {/if}
                    <button
                      type="button"
                      class="gh-btn gh-btn--sm"
                      disabled={!isAdmin || !isOnline}
                      data-testid={`p18-assign-alert-${alert.id}`}
                      onclick={() =>
                        openEmergencyDialog({
                          kind: 'assign_alert',
                          alertId: alert.id,
                          alertTitle: `${alert.kind} (${alert.subjectRef || alert.id})`,
                          toMemberId: ''
                        })}
                    >
                      {t('admin.alerts.assign')}
                    </button>
                    <button
                      type="button"
                      class="gh-btn gh-btn--sm"
                      disabled={!isAdmin || !isOnline}
                      data-testid={`p18-resolve-alert-${alert.id}`}
                      onclick={() =>
                        openEmergencyDialog({
                          kind: 'resolve_alert',
                          alertId: alert.id,
                          alertTitle: `${alert.kind} (${alert.subjectRef || alert.id})`,
                          note: ''
                        })}
                    >
                      {t('admin.alerts.resolve')}
                    </button>
                  </div>
                {/if}
              </article>
            {/each}
          </div>
        {/if}
      </section>

      <!-- P13 Kill Switch (Emergency Action) -->
      <section class="gh-card" aria-labelledby="p18-killswitch-heading" data-testid="p18-killswitch-card">
        <div class="gh-row gh-row--between">
          <div class="gh-row">
            <Icon name="kill-switch" size="sm" />
            <h2 id="p18-killswitch-heading" class="gh-section-heading">
              {copyOf(locale, 'hubKillSwitchTitle')}
            </h2>
          </div>
          <span
            class="gh-chip {killSwitchOn ? 'gh-chip--critical' : 'gh-chip--success'}"
            data-testid="p18-killswitch-status"
          >
            {killSwitchOn ? copyOf(locale, 'hubKillSwitchOn') : copyOf(locale, 'hubKillSwitchOff')}
            ({killSwitchScope})
          </span>
        </div>

        <div class="gh-row">
          <input
            type="text"
            class="gh-input p18-scope-input"
            bind:value={killScopeInput}
            aria-label="Kill switch scope"
            data-testid="p18-killswitch-scope"
          />
          <button
            type="button"
            class="gh-btn gh-btn--sm {killSwitchOn ? 'gh-btn--primary' : 'gh-btn--danger'}"
            disabled={!isAdmin || !isOnline}
            data-testid="p18-killswitch-toggle"
            onclick={() =>
              openEmergencyDialog(
                killSwitchOn
                  ? {
                      kind: 'kill_switch_off',
                      scope: killScopeInput.trim() || 'all',
                      reason: 'H5 emergency release'
                    }
                  : {
                      kind: 'kill_switch_on',
                      scope: killScopeInput.trim() || 'all',
                      includeBuildIntake: killIncludeBuild,
                      reason: 'H5 emergency stop'
                    }
              )}
          >
            {killSwitchOn ? copyOf(locale, 'hubKillSwitchDisable') : copyOf(locale, 'hubKillSwitchEnable')}
          </button>
        </div>
        <p class="gh-meta p18-note">{copyOf(locale, 'hubKillSwitchSuperAdminHint')}</p>
      </section>

      <!-- Executors (Stop stuck executor emergency action) & Locks (read-only) -->
      <section class="gh-card" aria-labelledby="p18-executors-heading">
        <h2 id="p18-executors-heading" class="gh-section-heading">
          {copyOf(locale, 'hubExecutorsTitle')} ({executors.length})
        </h2>
        {#if executors.length === 0}
          <p class="gh-meta p18-note">{copyOf(locale, 'hubExecutorsEmpty')}</p>
        {:else}
          <div class="gh-stack">
            {#each executors as ex (ex.id)}
              <div class="gh-row gh-row--between p18-row" data-testid="p18-executor-row">
                <div class="gh-row">
                  <strong class="gh-mono">{ex.backend}</strong>
                  <span class="gh-chip">PID {ex.pid}</span>
                  <span class="gh-chip">{formatBinaryBytes(ex.rssBytes)}</span>
                  {#if ex.threadId}
                    <span class="gh-mono gh-meta">{ex.threadId}</span>
                  {/if}
                </div>
                <button
                  type="button"
                  class="gh-btn gh-btn--sm gh-btn--danger"
                  disabled={!isAdmin || !isOnline}
                  data-testid={`p18-stop-executor-${ex.id}`}
                  onclick={() =>
                    openEmergencyDialog({
                      kind: 'stop_executor',
                      executorId: ex.id,
                      backend: ex.backend,
                      reason: 'Stopped stuck executor from H5'
                    })}
                >
                  {copyOf(locale, 'hubStopExecutor')}
                </button>
              </div>
            {/each}
          </div>
        {/if}

        <h3 class="gh-section-heading">{copyOf(locale, 'hubLocksTitle')} ({locks.length})</h3>
        {#if locks.length === 0}
          <p class="gh-meta p18-note">{copyOf(locale, 'hubLocksEmpty')}</p>
        {:else}
          <div class="gh-stack">
            {#each locks as lk (lk.resource)}
              <div class="gh-row gh-row--between p18-row">
                <span class="gh-mono">{lk.resource}</span>
                <span class="gh-meta">{lk.holderTurnId}</span>
              </div>
            {/each}
          </div>
        {/if}
      </section>
    </div>
  {:else if activeTab === 'queue'}
    <div class="gh-stack" data-testid="p18-panel-queue">
      <!-- Build Queue & Run Heavy Jobs Now (Emergency Actions) -->
      <section class="gh-card" aria-labelledby="p18-queue-heading">
        <div class="gh-row gh-row--between">
          <h2 id="p18-queue-heading" class="gh-section-heading">
            {t('build.workspace.queue')} ({filteredJobs.length})
          </h2>
          <div class="gh-row">
            <button
              type="button"
              class="gh-btn gh-btn--sm {queuePaused ? 'gh-btn--primary' : 'gh-btn--danger'}"
              disabled={!isAdmin || !isOnline}
              data-testid="p18-queue-pause-toggle"
              onclick={() =>
                openEmergencyDialog(
                  queuePaused ? { kind: 'resume_queue' } : { kind: 'pause_queue', reason: 'H5 emergency pause' }
                )}
            >
              {queuePaused ? copyOf(locale, 'hubQueueResume') : copyOf(locale, 'hubQueuePause')}
            </button>

            <button
              type="button"
              class="gh-btn gh-btn--sm"
              disabled={!isAdmin || !isOnline}
              data-testid="p18-run-heavy-now"
              onclick={() =>
                openEmergencyDialog({ kind: 'run_heavy_now', reason: 'H5 manual heavy window' })}
            >
              {copyOf(locale, 'hubRunHeavyNow')}
            </button>
          </div>
        </div>

        <!-- Exclusive Window summary (dynamic {start}/{end}/{countdown}; read-only config) -->
        <div class="p18-row" data-testid="p18-window-summary">
          <div class="gh-row gh-row--between">
            <strong>{copyOf(locale, 'hubWindowConfigTitle')}</strong>
            {#if statusData?.window?.state === WindowState.NOT_NEEDED}
              <span class="gh-chip">{copyOf(locale, 'hubWindowNotNeeded')}</span>
            {:else if windowStart && windowEnd}
              <span class="gh-chip">
                {windowStart} – {windowEnd}
                {#if windowCountdown}
                  · {windowCountdown}
                {/if}
              </span>
            {/if}
          </div>
          {#if statusData?.window?.manual && statusData.window.manualBy}
            <p class="gh-meta p18-note">
              {t('hub.status.window.manual', {
                name: statusData.window.manualBy,
                time: statusData.window.manualAt
                  ? formatClockTime(Number(statusData.window.manualAt), locale, clock24h)
                  : '—',
                end: windowEnd || '—'
              })}
            </p>
          {/if}
        </div>

        {#if filteredJobs.length === 0}
          <div class="gh-empty">{t('admin.queue.empty')}</div>
        {:else}
          <div class="gh-stack">
            {#each filteredJobs as job (job.id)}
              <div class="gh-row gh-row--between p18-row">
                <div class="gh-row">
                  <strong>{job.title || job.id}</strong>
                  <span class="gh-chip">{formatRouteLabel(job.route, locale)}</span>
                </div>
                <span class="gh-chip">
                  {job.state === JobState.RUNNING ? t('build.workspace.running') : t('build.workspace.waiting')}
                </span>
              </div>
            {/each}
          </div>
        {/if}
      </section>

      <!-- Build Nodes (Drain / Enable Emergency Actions; Add/Revoke desktop-only) -->
      <section class="gh-card" aria-labelledby="p18-nodes-heading">
        <div class="gh-row gh-row--between">
          <h2 id="p18-nodes-heading" class="gh-section-heading">
            {t('admin.nodes.title')} ({filteredNodes.length})
          </h2>
          <button
            type="button"
            class="gh-btn gh-btn--sm"
            disabled
            title={copyOf(locale, 'continueInDesktopApp')}
          >
            {t('admin.nodes.add')}
          </button>
        </div>

        {#if filteredNodes.length === 0}
          <div class="gh-empty">
            {windowStart && windowEnd
              ? t('admin.nodes.emptyLean', { start: windowStart, end: windowEnd })
              : copyOf(locale, 'noData')}
          </div>
        {:else}
          <div class="gh-stack">
            {#each filteredNodes as node (node.id)}
              {@const isDraining = node.state === NodeState.DRAINING || !node.enabled}
              <div class="gh-row gh-row--between p18-row" data-testid="p18-node-row">
                <div class="gh-row">
                  <strong>{node.name}</strong>
                  <span class="gh-chip">{nodeOsLabel(node.os)}</span>
                  <span class="gh-chip">{nodeStateLabel(node.state)}</span>
                </div>
                <div class="gh-row">
                  <button
                    type="button"
                    class="gh-btn gh-btn--sm"
                    disabled={!isAdmin || !isOnline}
                    data-testid={`p18-node-drain-${node.id}`}
                    onclick={() =>
                      openEmergencyDialog(
                        isDraining
                          ? { kind: 'enable_node', nodeId: node.id, nodeName: node.name }
                          : { kind: 'drain_node', nodeId: node.id, nodeName: node.name }
                      )}
                  >
                    {isDraining ? copyOf(locale, 'hubNodeEnable') : copyOf(locale, 'hubNodeDrain')}
                  </button>
                </div>
              </div>
            {/each}
          </div>
        {/if}
      </section>

      <!-- Cloud Runners (read-only) -->
      <section class="gh-card" aria-labelledby="p18-cloud-heading">
        <h2 id="p18-cloud-heading" class="gh-section-heading">
          {copyOf(locale, 'hubCloudRunnersTitle')} ({cloudRunners.length})
        </h2>
        {#if cloudRunners.length === 0}
          <p class="gh-meta p18-note">{t('admin.cloud.empty')}</p>
        {:else}
          <div class="gh-stack">
            {#each cloudRunners as cr (cr.id)}
              <div class="gh-row gh-row--between p18-row">
                <div class="gh-row">
                  <strong>{cr.name}</strong>
                  <span class="gh-chip">{cr.repository}</span>
                </div>
                <div class="gh-row">
                  <span class="gh-meta">{formatCostMicro(cr.spendMonthMicro)}</span>
                  <span class="gh-chip">{formatBudgetCap(cr.spendCapMicro, locale)}</span>
                </div>
              </div>
            {/each}
          </div>
        {/if}
      </section>

      <ReadOnlyDesktopBanner desktopUrl="guildhall://admin/hub?tab=queue" />
    </div>
  {:else if activeTab === 'storage'}
    <div class="gh-stack" data-testid="p18-panel-storage">
      <ReadOnlyDesktopBanner desktopUrl="guildhall://admin/hub?tab=storage" />

      <section class="gh-card">
        <h2 class="gh-section-heading">{copyOf(locale, 'hubStorageArchiveTitle')}</h2>
        {#if !archiveRemote || !archiveRemote.url}
          <div class="gh-empty">{t('admin.storage.archive.empty')}</div>
        {:else}
          <div class="p18-row">
            <div class="gh-row gh-row--between">
              <strong class="gh-mono">{archiveRemote.url}</strong>
              <span class="gh-chip">
                {archiveRemote.lastPushAt
                  ? formatDateTime(archiveRemote.lastPushAt, locale, clock24h)
                  : '—'}
              </span>
            </div>
          </div>
        {/if}
      </section>

      <section class="gh-card">
        <h2 class="gh-section-heading">{copyOf(locale, 'hubStorageBackupsTitle')}</h2>
        {#if backupTargets.length === 0}
          <div class="gh-empty">{copyOf(locale, 'hubStorageBackupsEmpty')}</div>
        {:else}
          <div class="gh-stack">
            {#each backupTargets as bt (bt.id)}
              <div class="gh-row gh-row--between p18-row">
                <strong>{bt.name}</strong>
                <span class="gh-chip">{bt.enabled ? 'enabled' : 'disabled'}</span>
              </div>
            {/each}
          </div>
        {/if}
      </section>

      <section class="gh-card">
        <h2 class="gh-section-heading">{copyOf(locale, 'hubStorageCleanupTitle')}</h2>
        {#if cleanupRuns.length === 0}
          <p class="gh-meta p18-note">{copyOf(locale, 'hubStorageCleanupEmpty')}</p>
        {:else}
          <div class="gh-stack">
            {#each cleanupRuns as cr (cr.id)}
              <div class="gh-row gh-row--between p18-row">
                <span>L{cr.level} · {cr.trigger}</span>
                <span class="gh-chip">{formatBinaryBytes(cr.freedBytes)}</span>
              </div>
            {/each}
          </div>
        {/if}
      </section>
    </div>
  {:else if activeTab === 'walls'}
    <div class="gh-stack" data-testid="p18-panel-walls">
      <ReadOnlyDesktopBanner desktopUrl="guildhall://admin/hub?tab=walls" />

      {#if is8GBBaseline}
        <div class="gh-card gh-card--info" role="note" data-testid="p18-walls-8gb-guidance">
          <div class="gh-row">
            <Icon name="wall" size="sm" />
            <span>{copyOf(locale, 'hubWallsOn8GBGuidance')}</span>
          </div>
        </div>
      {/if}

      <section class="gh-card">
        <div class="gh-row gh-row--between">
          <h2 class="gh-section-heading">{t('admin.walls.title')} ({walls.length})</h2>
          <button type="button" class="gh-btn gh-btn--sm" disabled title={copyOf(locale, 'continueInDesktopApp')}>
            {t('admin.walls.pair')}
          </button>
        </div>

        {#if walls.length === 0}
          <div class="gh-empty">{t('admin.walls.empty')}</div>
        {:else}
          <div class="gh-stack">
            {#each walls as w (w.id)}
              <div class="gh-row gh-row--between p18-row" data-testid="p18-wall-row">
                <div class="gh-row">
                  <strong>{w.name}</strong>
                  <span class="gh-chip">{wallModeLabel(w.mode)}</span>
                  <span class="gh-chip">{w.scope || 'all'}</span>
                </div>
                <span class="gh-meta">{w.appVersion || '—'}</span>
              </div>
            {/each}
          </div>
        {/if}
      </section>

      <details class="gh-card p18-kiosk-details" data-testid="p18-walls-kiosk-instructions">
        <summary class="gh-section-heading p18-kiosk-summary">
          {copyOf(locale, 'hubWallsKioskTitle')}
        </summary>
        <div class="gh-stack p18-kiosk-body">
          <p class="gh-meta p18-note">{copyOf(locale, 'hubWallsKioskIntro')}</p>
          <div class="gh-stack">
            <span class="gh-meta">{copyOf(locale, 'hubWallsKioskUrlLabel')}</span>
            <code class="gh-mono p18-kiosk-code" data-testid="p18-walls-kiosk-url">{wallKioskUrl}</code>
          </div>
          <div class="gh-stack">
            <span class="gh-meta">{copyOf(locale, 'hubWallsKioskCommandLabel')}</span>
            <code class="gh-mono p18-kiosk-code" data-testid="p18-walls-kiosk-cmd">{wallKioskCommand}</code>
          </div>
          <p class="gh-meta p18-note">{copyOf(locale, 'hubWallsKioskReloadNote')}</p>
        </div>
      </details>
    </div>
  {:else if activeTab === 'diagnostics'}
    <div class="gh-stack" data-testid="p18-panel-diagnostics">
      <ReadOnlyDesktopBanner desktopUrl="guildhall://admin/hub?tab=diagnostics" />

      <section class="gh-card">
        <div class="gh-row gh-row--between">
          <h2 class="gh-section-heading">{copyOf(locale, 'hubDiagnosticsPolicyTitle')}</h2>
          <span class="gh-chip">
            {diagnosticsPolicy?.crashReportsEnabled === false
              ? copyOf(locale, 'hubDiagnosticsMasterOff')
              : copyOf(locale, 'hubDiagnosticsMasterOn')}
          </span>
        </div>
        <p class="gh-meta p18-note">
          {t('admin.diag.retention', { days: diagnosticsPolicy?.retentionDays ?? 90 })}
        </p>
      </section>

      <section class="gh-card">
        <h2 class="gh-section-heading">{copyOf(locale, 'hubDiagnosticsErrorsTitle')}</h2>
        {#if clientErrors.length === 0}
          <div class="gh-empty">
            {t('admin.diag.empty', { days: diagnosticsPolicy?.retentionDays ?? 90 })}
          </div>
        {:else}
          <div class="gh-stack">
            {#each clientErrors as grp (grp.stackHash)}
              <div class="gh-row gh-row--between p18-row">
                <div class="gh-row">
                  <span class="gh-mono">{grp.stackHash.slice(0, 12)}</span>
                  <span class="gh-chip">×{grp.count}</span>
                </div>
                <span class="gh-meta">{formatDateTime(grp.lastSeen, locale, clock24h)}</span>
              </div>
            {/each}
          </div>
        {/if}
      </section>
    </div>
  {/if}
</section>

<!-- Level-E Emergency Action Confirmation + Fresh Re-Authentication Modal (R36 / R47 / C32) -->
{#if pendingAction}
  <div
    class="gh-modal-backdrop"
    role="presentation"
    onclick={(ev) => {
      if (ev.target === ev.currentTarget) closeEmergencyDialog();
    }}
  >
    <div
      class="gh-modal"
      role="dialog"
      aria-modal="true"
      aria-labelledby="p18-emergency-dialog-title"
      data-testid="p18-emergency-dialog"
    >
      <div class="gh-row gh-row--between">
        <div class="gh-row">
          <Icon name="alert-warning" size="sm" />
          <h2 id="p18-emergency-dialog-title" class="gh-section-heading">
            {copyOf(locale, 'hubEmergencyConfirmTitle')}
          </h2>
        </div>
        <span class="gh-chip gh-chip--warning">{copyOf(locale, 'hubEmergencyBadge')}</span>
      </div>

      <p class="p18-dialog-body" data-testid="p18-emergency-confirm-text">
        {confirmationCopy(pendingAction)}
      </p>

      {#if pendingAction.kind === 'assign_alert'}
        <label class="gh-stack">
          <span class="gh-meta">{t('admin.alerts.assign')}</span>
          <input
            type="text"
            class="gh-input"
            placeholder={copyOf(locale, 'hubEmergencyAssignPlaceholder')}
            bind:value={assignTargetInput}
            data-testid="p18-assign-member-input"
          />
        </label>
      {/if}

      {#if pendingAction.kind === 'resolve_alert'}
        <label class="gh-stack">
          <span class="gh-meta">{t('admin.alerts.note')}</span>
          <input
            type="text"
            class="gh-input"
            placeholder={copyOf(locale, 'hubEmergencyResolveNotePlaceholder')}
            bind:value={resolveNoteInput}
            data-testid="p18-resolve-note-input"
          />
        </label>
      {/if}

      {#if pendingAction.kind === 'kill_switch_on'}
        <label class="gh-stack">
          <span class="gh-meta">{t('admin.emergency.kill.typeWord')}</span>
          <input
            type="text"
            class="gh-input"
            bind:value={confirmKeyword}
            placeholder={requiredStopWord}
            data-testid="p18-killswitch-stop-input"
          />
        </label>
      {/if}

      {#if reauthNeededInDialog || !hasFreshReauth}
        <div class="gh-card gh-card--warning" role="alert" data-testid="p18-reauth-required-box">
          <span>{copyOf(locale, 'hubEmergencyReauthNeeded')}</span>
          <button
            type="button"
            class="gh-btn gh-btn--primary"
            disabled={!isOnline}
            data-testid="p18-reauth-btn"
            onclick={triggerReauth}
          >
            {copyOf(locale, 'hubEmergencyReauthButton')}
          </button>
        </div>
      {/if}

      <p class="gh-meta p18-note">{copyOf(locale, 'hubEmergencyNoOutboxNote')}</p>

      <div class="gh-row gh-row--between">
        <button
          type="button"
          class="gh-btn"
          onclick={closeEmergencyDialog}
          data-testid="p18-emergency-cancel"
        >
          {t('common.cancel')}
        </button>

        <button
          type="button"
          class="gh-btn gh-btn--danger"
          disabled={confirmDisabled || !hasFreshReauth}
          data-testid="p18-emergency-confirm"
          onclick={executeConfirmedEmergency}
        >
          {submittingEmergency ? t('common.loading') : t('common.confirm')}
        </button>
      </div>
    </div>
  </div>
{/if}

<style>
  .p18-search {
    max-width: 240px;
  }

  .p18-strip {
    padding: var(--gh-space-s3);
  }

  .p18-strip-btn {
    cursor: pointer;
    font-family: var(--gh-font-sans);
  }

  .p18-row {
    display: flex;
    flex-direction: column;
    gap: var(--gh-space-s2);
    padding: var(--gh-space-s3);
    border-radius: var(--gh-radius-card);
    border: 1px solid var(--gh-color-border-subtle);
    background: var(--gh-color-surface-secondary);
  }

  .p18-row--highlighted {
    border-color: var(--gh-color-brand-primary);
    background: var(--gh-color-brand-primary-tint);
  }

  .p18-scope-input {
    max-width: 220px;
  }

  .p18-note {
    margin: 0;
  }

  .p18-dialog-body {
    margin: 0;
    color: var(--gh-color-text-primary);
  }

  .p18-kiosk-summary {
    cursor: pointer;
    list-style: none;
  }

  .p18-kiosk-body {
    margin-top: var(--gh-space-s3);
  }

  .p18-kiosk-code {
    display: block;
    padding: var(--gh-space-s2) var(--gh-space-s3);
    border-radius: var(--gh-radius-tag);
    border: 1px solid var(--gh-color-terminal-border);
    background: var(--gh-color-terminal-background);
    color: var(--gh-color-terminal-text);
    overflow-x: auto;
    word-break: break-all;
  }
</style>
