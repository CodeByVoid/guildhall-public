<script lang="ts">
  // P19 Admin · People, accounts and policies — H5 read-only view (Level R)
  // (Dev Plan §11.1, §14.1, §22 WP-162, WP-184, R29, R31, R34, R44, R45, R49, R50).
  // Read-only view of all 8 V6 tabs:
  //   Members | Roles | On-duty | Handovers | Policies | Providers & models | Developer info & signing | Budgets
  // Every budget defaults to "Unlimited" / "不限" when unset (R50); zero budget banners/alerts when unset.
  // Every mutation action is disabled with "Continue in the desktop app" / "请在桌面端继续".

  import { create } from '@bufbuild/protobuf';
  import { onMount } from 'svelte';
  import {
    AdminService,
    GetPoliciesRequestSchema,
    ListBudgetsRequestSchema,
    ListModelBindingsRequestSchema,
    ListProviderAccountsRequestSchema,
    ProviderMode,
    type Budget,
    type ModelBinding,
    type Policy,
    type ProviderAccount
  } from '$lib/gen/guildhall/v1/admin_pb';
  import { Role } from '$lib/gen/guildhall/v1/common_pb';
  import {
    DeveloperAccountStatus,
    DeveloperPlatform,
    ListDeveloperAccountsRequestSchema,
    type DeveloperAccount
  } from '$lib/gen/guildhall/v1/devaccounts_pb';
  import {
    GetHandoverRequestSchema,
    HandoverItemState,
    HandoverState,
    type Handover
  } from '$lib/gen/guildhall/v1/handover_pb';
  import {
    AdminServiceListMembersRequestSchema,
    ListRolesRequestSchema,
    ListTwoPersonActionsRequestSchema,
    MemberStatus,
    type EffectivePermission,
    type Member,
    type RoleGrant,
    type TwoPersonRequest
  } from '$lib/gen/guildhall/v1/members_pb';
  import {
    GetOnDutyNowRequestSchema,
    GetOnDutyRosterRequestSchema,
    OnDutySlotKind,
    type OnDutyNow,
    type OnDutyRoster,
    type OnDutySlot
  } from '$lib/gen/guildhall/v1/onduty_pb';
  import {
    ExpiryLevel,
    GetSigningOverviewRequestSchema,
    GetWindowsSigningProviderRequestSchema,
    ListCredentialExpiriesRequestSchema,
    SigningService,
    WindowsSigningProviderKind,
    type CredentialExpiry,
    type GetSigningOverviewResponse,
    type WindowsSigningProvider
  } from '$lib/gen/guildhall/v1/signing_pb';
  import { localeStore, tStore } from '$lib/l10n';
  import { parseGuildError, type AdminPeopleTab } from '$lib/net';
  import { authStore, type AuthStore } from '$lib/state';
  import Icon from '$lib/components/Icon.svelte';
  import ReadOnlyDesktopBanner from './ReadOnlyDesktopBanner.svelte';
  import { copyOf } from './copy';
  import { formatBudgetCap, formatCostMicro, formatDateTime } from './format';
  import './styles.css';

  export interface AdminPeopleData {
    readonly members?: readonly Member[];
    readonly roles?: readonly RoleGrant[];
    readonly effectivePermissions?: readonly EffectivePermission[];
    readonly twoPersonActions?: readonly TwoPersonRequest[];
    readonly onDutyNow?: OnDutyNow | null;
    readonly onDutyRoster?: OnDutyRoster | null;
    readonly onDutySlots?: readonly OnDutySlot[];
    readonly handovers?: readonly Handover[];
    readonly policies?: readonly Policy[];
    readonly providers?: readonly ProviderAccount[];
    readonly modelBindings?: readonly ModelBinding[];
    readonly developerAccounts?: readonly DeveloperAccount[];
    readonly signingOverview?: GetSigningOverviewResponse | null;
    readonly windowsSigning?: WindowsSigningProvider | null;
    readonly credentialExpiries?: readonly CredentialExpiry[];
    readonly budgets?: readonly Budget[];
  }

  export interface AdminPeopleApi {
    loadAll: () => Promise<AdminPeopleData>;
  }

  interface Props {
    initialTab?: AdminPeopleTab;
    auth?: AuthStore;
    initialData?: AdminPeopleData;
    api?: AdminPeopleApi;
  }

  let { initialTab = 'members', auth = authStore, initialData, api }: Props = $props();

  let authState = $derived($auth);
  let locale = $derived($localeStore);
  let t = $derived($tStore);

  let activeTab = $state<AdminPeopleTab>('members');
  let members = $state<readonly Member[]>([]);
  let roles = $state<readonly RoleGrant[]>([]);
  let effectivePermissions = $state<readonly EffectivePermission[]>([]);
  let twoPersonActions = $state<readonly TwoPersonRequest[]>([]);
  let onDutyNow = $state<OnDutyNow | null>(null);
  let onDutyRoster = $state<OnDutyRoster | null>(null);
  let onDutySlots = $state<readonly OnDutySlot[]>([]);
  let handovers = $state<readonly Handover[]>([]);
  let policies = $state<readonly Policy[]>([]);
  let providers = $state<readonly ProviderAccount[]>([]);
  let modelBindings = $state<readonly ModelBinding[]>([]);
  let developerAccounts = $state<readonly DeveloperAccount[]>([]);
  let signingOverview = $state<GetSigningOverviewResponse | null>(null);
  let windowsSigning = $state<WindowsSigningProvider | null>(null);
  let credentialExpiries = $state<readonly CredentialExpiry[]>([]);
  let budgets = $state<readonly Budget[]>([]);

  let loading = $state(false);
  let errorText = $state('');

  $effect(() => {
    activeTab = initialTab;
  });

  function applyData(d: AdminPeopleData): void {
    members = d.members ?? [];
    roles = d.roles ?? [];
    effectivePermissions = d.effectivePermissions ?? [];
    twoPersonActions = d.twoPersonActions ?? [];
    onDutyNow = d.onDutyNow ?? null;
    onDutyRoster = d.onDutyRoster ?? null;
    onDutySlots = d.onDutySlots ?? [];
    handovers = d.handovers ?? [];
    policies = d.policies ?? [];
    providers = d.providers ?? [];
    modelBindings = d.modelBindings ?? [];
    developerAccounts = d.developerAccounts ?? [];
    signingOverview = d.signingOverview ?? null;
    windowsSigning = d.windowsSigning ?? null;
    credentialExpiries = d.credentialExpiries ?? [];
    budgets = d.budgets ?? [];
  }

  $effect(() => {
    if (!initialData) return;
    applyData(initialData);
  });

  async function loadAll(): Promise<void> {
    if (initialData && !api) return;
    loading = true;
    errorText = '';
    try {
      if (api) {
        applyData(await api.loadAll());
      } else {
        const adminSvc = auth.guildClient.service(AdminService);
        const signingSvc = auth.guildClient.service(SigningService);
        const settled = await Promise.allSettled([
          adminSvc.listMembers(create(AdminServiceListMembersRequestSchema, { pageSize: 100 })),
          adminSvc.listRoles(create(ListRolesRequestSchema, {})),
          adminSvc.listTwoPersonActions(create(ListTwoPersonActionsRequestSchema, {})),
          adminSvc.getOnDutyNow(create(GetOnDutyNowRequestSchema, {})),
          adminSvc.getOnDutyRoster(create(GetOnDutyRosterRequestSchema, {})),
          adminSvc.getHandover(create(GetHandoverRequestSchema, {})),
          adminSvc.getPolicies(create(GetPoliciesRequestSchema, {})),
          adminSvc.listProviderAccounts(create(ListProviderAccountsRequestSchema, {})),
          adminSvc.listModelBindings(create(ListModelBindingsRequestSchema, {})),
          signingSvc.listDeveloperAccounts(create(ListDeveloperAccountsRequestSchema, {})),
          signingSvc.getSigningOverview(create(GetSigningOverviewRequestSchema, {})),
          signingSvc.getWindowsSigningProvider(create(GetWindowsSigningProviderRequestSchema, {})),
          signingSvc.listCredentialExpiries(create(ListCredentialExpiriesRequestSchema, {})),
          adminSvc.listBudgets(create(ListBudgetsRequestSchema, {}))
        ]);
        const getVal = <T,>(idx: number): T | null => {
          const item = settled[idx];
          return item && item.status === 'fulfilled' ? (item.value as T) : null;
        };
        const memR = getVal<{ members: Member[] }>(0);
        const roleR = getVal<{ grants: RoleGrant[] }>(1);
        const tpR = getVal<{ requests: TwoPersonRequest[] }>(2);
        const odNowR = getVal<{ onDuty?: OnDutyNow }>(3);
        const odRosterR = getVal<{ roster?: OnDutyRoster; slots: OnDutySlot[] }>(4);
        const hoR = getVal<{ handover?: Handover }>(5);
        const polR = getVal<{ policies: Policy[] }>(6);
        const provR = getVal<{ accounts: ProviderAccount[] }>(7);
        const modR = getVal<{ bindings: ModelBinding[] }>(8);
        const devR = getVal<{ accounts: DeveloperAccount[] }>(9);
        const sigR = getVal<GetSigningOverviewResponse>(10);
        const winSigR = getVal<{ provider?: WindowsSigningProvider }>(11);
        const expR = getVal<{ expiries: CredentialExpiry[] }>(12);
        const budR = getVal<{ budgets: Budget[] }>(13);

        applyData({
          members: memR?.members ?? [],
          roles: roleR?.grants ?? [],
          twoPersonActions: tpR?.requests ?? [],
          onDutyNow: odNowR?.onDuty ?? null,
          onDutyRoster: odRosterR?.roster ?? null,
          onDutySlots: odRosterR?.slots ?? [],
          handovers: hoR?.handover ? [hoR.handover] : [],
          policies: polR?.policies ?? [],
          providers: provR?.accounts ?? [],
          modelBindings: modR?.bindings ?? [],
          developerAccounts: devR?.accounts ?? [],
          signingOverview: sigR ?? null,
          windowsSigning: winSigR?.provider ?? null,
          credentialExpiries: expR?.expiries ?? [],
          budgets: budR?.budgets ?? []
        });
      }
    } catch (err) {
      errorText = parseGuildError(err).message;
    } finally {
      loading = false;
    }
  }

  onMount(() => {
    if (!initialData) {
      void loadAll();
    }
  });

  type PeopleTabLabelKey =
    | 'admin.p19.tab.members'
    | 'admin.p19.tab.roles'
    | 'admin.p19.tab.onduty'
    | 'admin.p19.tab.handovers'
    | 'admin.p19.tab.policies'
    | 'admin.p19.tab.providers'
    | 'admin.p19.tab.signing'
    | 'admin.p19.tab.budgets';

  const tabs: ReadonlyArray<{ readonly id: AdminPeopleTab; readonly labelKey: PeopleTabLabelKey }> = [
    { id: 'members', labelKey: 'admin.p19.tab.members' },
    { id: 'roles', labelKey: 'admin.p19.tab.roles' },
    { id: 'onduty', labelKey: 'admin.p19.tab.onduty' },
    { id: 'handovers', labelKey: 'admin.p19.tab.handovers' },
    { id: 'policies', labelKey: 'admin.p19.tab.policies' },
    { id: 'providers', labelKey: 'admin.p19.tab.providers' },
    { id: 'signing', labelKey: 'admin.p19.tab.signing' },
    { id: 'budgets', labelKey: 'admin.p19.tab.budgets' }
  ];

  let clock24h = $derived(authState.me?.clock24h ?? true);

  function memberStatusLabel(st: MemberStatus): string {
    if (st === MemberStatus.INVITED) return t('admin.members.state.invited');
    if (st === MemberStatus.DEACTIVATED) return t('admin.members.state.deactivated');
    return t('admin.members.state.active');
  }

  function memberStatusChip(st: MemberStatus): string {
    if (st === MemberStatus.ACTIVE) return 'gh-chip--success';
    if (st === MemberStatus.INVITED) return 'gh-chip--info';
    return 'gh-chip--critical';
  }

  function roleName(r: Role): string {
    const map: Record<number, string> = {
      [Role.MEMBER]: 'member',
      [Role.BUILDER]: 'builder',
      [Role.DEVELOPER]: 'developer',
      [Role.LEAD]: 'lead',
      [Role.DEPT_LEAD]: 'dept_lead',
      [Role.EXECUTIVE]: 'executive',
      [Role.RELEASE_MANAGER]: 'release_manager',
      [Role.ADMIN]: 'admin',
      [Role.SUPER_ADMIN]: 'super_admin'
    };
    return map[r] ?? 'member';
  }

  function windowsProviderLabel(kind: WindowsSigningProviderKind | undefined): string {
    if (kind === WindowsSigningProviderKind.SELF_SIGNED_TEST) {
      return t('signing.windows.testSigned');
    }
    if (kind === WindowsSigningProviderKind.LOCAL_PFX) return 'local_pfx';
    if (kind === WindowsSigningProviderKind.EXTERNAL) return 'external';
    return t('signing.windows.unsigned');
  }

  function devAccountStatusLabel(st: DeveloperAccountStatus): string {
    switch (st) {
      case DeveloperAccountStatus.CONFIRMED:
        return 'confirmed';
      case DeveloperAccountStatus.CONFIGURED:
        return 'configured';
      case DeveloperAccountStatus.FAILED:
        return 'failed';
      default:
        return 'unconfigured';
    }
  }

  function expiryChip(lvl: ExpiryLevel): string {
    if (lvl === ExpiryLevel.CRITICAL || lvl === ExpiryLevel.EXPIRED) return 'gh-chip--critical';
    if (lvl === ExpiryLevel.WARNING || lvl === ExpiryLevel.NOTICE) return 'gh-chip--warning';
    if (lvl === ExpiryLevel.OK) return 'gh-chip--success';
    return '';
  }

  function budgetScopeLabel(scopeKind: string): string {
    if (scopeKind === 'organization') return t('budget.scope.organization');
    if (scopeKind === 'project') return t('budget.scope.project');
    if (scopeKind === 'member') return t('budget.scope.member');
    if (scopeKind === 'thread') return t('budget.scope.thread');
    return scopeKind;
  }

  let effectiveBudgets = $derived.by(() => {
    if (budgets.length > 0) return budgets;
    return [
      { scopeKind: 'organization', scopeId: 'default', period: 'month', capMicro: undefined, spentMicro: 0n },
      { scopeKind: 'project', scopeId: 'all', period: 'month', capMicro: undefined, spentMicro: 0n },
      { scopeKind: 'member', scopeId: 'all', period: 'month', capMicro: undefined, spentMicro: 0n },
      { scopeKind: 'thread', scopeId: 'default', period: 'month', capMicro: undefined, spentMicro: 0n }
    ];
  });
</script>

<section class="gh-page gh-page--wide" aria-labelledby="p19-title" data-testid="page-p19-people">
  <header class="gh-page-header">
    <div class="gh-page-title-group">
      <Icon name="roles" size="lg" />
      <div>
        <h1 id="p19-title" class="gh-page-title">{t('admin.p19.title')}</h1>
        <p class="gh-page-subtitle">{copyOf(locale, 'adminPeopleSubtitle')}</p>
      </div>
    </div>

    <button type="button" class="gh-btn gh-btn--sm" onclick={loadAll}>
      {t('common.refresh')}
    </button>
  </header>

  <ReadOnlyDesktopBanner
    hint={copyOf(locale, 'peopleActionsDisabledHint')}
    desktopUrl={`guildhall://admin/people?tab=${activeTab}`}
  />

  {#if errorText}
    <div class="gh-card gh-card--critical" role="alert">
      <div class="gh-row gh-row--between">
        <span>{errorText}</span>
        <button type="button" class="gh-btn gh-btn--sm" onclick={loadAll}>
          {t('common.retry')}
        </button>
      </div>
    </div>
  {/if}

  <div class="gh-tabs" role="tablist" aria-label={t('admin.p19.title')}>
    {#each tabs as tab (tab.id)}
      <button
        type="button"
        role="tab"
        class="gh-tab"
        class:gh-tab--active={activeTab === tab.id}
        aria-selected={activeTab === tab.id}
        data-testid={`p19-tab-${tab.id}`}
        onclick={() => (activeTab = tab.id)}
      >
        {t(tab.labelKey)}
      </button>
    {/each}
  </div>

  {#if loading}
    <div class="gh-empty">{t('common.loading')}</div>
  {:else if activeTab === 'members'}
    <section class="gh-card" data-testid="p19-panel-members">
      <div class="gh-row gh-row--between">
        <h2 class="gh-section-heading">{t('admin.p19.tab.members')} ({members.length})</h2>
        <button
          type="button"
          class="gh-btn gh-btn--sm"
          disabled
          title={copyOf(locale, 'continueInDesktopApp')}
          data-testid="p19-add-member-disabled"
        >
          {t('admin.members.provision')}
        </button>
      </div>

      {#if members.length === 0}
        <div class="gh-empty">{t('admin.members.empty')}</div>
      {:else}
        <div class="gh-stack">
          {#each members as m (m.id)}
            <article class="p19-row" data-testid="p19-member-row">
              <div class="gh-row gh-row--between">
                <div class="gh-row">
                  <strong>{m.name}</strong>
                  <span class="gh-chip {memberStatusChip(m.status)}">{memberStatusLabel(m.status)}</span>
                  {#if m.isOwner}
                    <span class="gh-chip gh-chip--brand">owner</span>
                  {/if}
                </div>
                <span class="gh-mono gh-meta">{m.id}</span>
              </div>
              <div class="gh-row gh-meta">
                {#if m.departmentName}
                  <span>{m.departmentName}</span>
                {/if}
                {#each m.roles as g (`${g.role}-${g.scope}`)}
                  <span class="gh-chip">{roleName(g.role)} · {g.scope}</span>
                {/each}
              </div>
            </article>
          {/each}
        </div>
      {/if}
    </section>
  {:else if activeTab === 'roles'}
    <section class="gh-card" data-testid="p19-panel-roles">
      <div class="gh-row gh-row--between">
        <h2 class="gh-section-heading">{t('admin.p19.tab.roles')} ({roles.length})</h2>
        <div class="gh-row">
          <button type="button" class="gh-btn gh-btn--sm" disabled title={copyOf(locale, 'continueInDesktopApp')}>
            {t('admin.roles.grant')}
          </button>
          <button type="button" class="gh-btn gh-btn--sm" disabled title={copyOf(locale, 'continueInDesktopApp')}>
            {t('admin.owner.transfer')}
          </button>
        </div>
      </div>

      {#if roles.length === 0}
        <div class="gh-empty">{copyOf(locale, 'noData')}</div>
      {:else}
        <div class="gh-stack">
          {#each roles as grant (`${grant.memberId}-${grant.role}-${grant.scope}-${grant.grantId}`)}
            <div class="p19-row" data-testid="p19-role-row">
              <div class="gh-row gh-row--between">
                <div class="gh-row">
                  <strong class="gh-mono">{grant.memberId}</strong>
                  <span class="gh-chip gh-chip--brand">{roleName(grant.role)}</span>
                  <span class="gh-chip">{grant.scope}</span>
                </div>
                <span class="gh-meta">{grant.reason || '—'}</span>
              </div>
            </div>
          {/each}
        </div>
      {/if}

      {#if effectivePermissions.length > 0}
        <h3 class="gh-section-heading">{copyOf(locale, 'peopleEffectivePermsTitle')}</h3>
        <div class="gh-stack">
          {#each effectivePermissions as ep (`${ep.permission}-${ep.scope}`)}
            <div class="gh-row gh-row--between p19-row">
              <span class="gh-mono">{ep.permission} ({ep.scope})</span>
              <span class="gh-chip {ep.allowed ? 'gh-chip--success' : 'gh-chip--critical'}">
                {ep.allowed ? 'allowed' : 'denied'}
              </span>
            </div>
          {/each}
        </div>
      {/if}

      <h3 class="gh-section-heading">{copyOf(locale, 'peopleTwoPersonTitle')}</h3>
      {#if twoPersonActions.length === 0}
        <p class="gh-meta p19-note">{copyOf(locale, 'peopleTwoPersonEmpty')}</p>
      {:else}
        <div class="gh-stack">
          {#each twoPersonActions as tp (tp.id)}
            <div class="gh-row gh-row--between p19-row">
              <span>{tp.summary || tp.target}</span>
              <span class="gh-chip gh-chip--warning">{tp.id}</span>
            </div>
          {/each}
        </div>
      {/if}
    </section>
  {:else if activeTab === 'onduty'}
    <section class="gh-card" data-testid="p19-panel-onduty">
      <div class="gh-row gh-row--between">
        <h2 class="gh-section-heading">{t('admin.onduty.now')}</h2>
        <button type="button" class="gh-btn gh-btn--sm" disabled title={copyOf(locale, 'continueInDesktopApp')}>
          {t('admin.onduty.testAlert')}
        </button>
      </div>

      {#if !onDutyNow?.rosterConfigured}
        <div class="gh-card gh-card--warning" data-testid="p19-no-roster">
          <span>{t('admin.onduty.empty')}</span>
        </div>
      {:else}
        <div class="gh-grid gh-grid--2">
          <div class="p19-row">
            <span class="gh-meta">{t('admin.onduty.primary')}</span>
            <strong>{onDutyNow.primary?.name || '—'}</strong>
            {#if onDutyNow.primary?.until}
              <span class="gh-meta">{formatDateTime(onDutyNow.primary.until, locale, clock24h)}</span>
            {/if}
          </div>
          <div class="p19-row">
            <span class="gh-meta">{t('admin.onduty.backup')}</span>
            <strong>{onDutyNow.backup?.name || '—'}</strong>
            {#if onDutyNow.backup?.until}
              <span class="gh-meta">{formatDateTime(onDutyNow.backup.until, locale, clock24h)}</span>
            {/if}
          </div>
        </div>
      {/if}

      {#if onDutyRoster}
        <div class="gh-row gh-meta">
          <span>{onDutyRoster.name}</span>
          <span>{onDutyRoster.timezone}</span>
          <span>{onDutyRoster.handoffTime}</span>
        </div>
      {/if}

      <p class="gh-meta p19-note">{copyOf(locale, 'peopleOnDutyRoutingSummary')}</p>

      {#if onDutySlots.length > 0}
        <div class="gh-stack">
          {#each onDutySlots as slot (slot.id)}
            <div class="gh-row gh-row--between p19-row">
              <div class="gh-row">
                <strong>{slot.member?.name || slot.member?.memberId || '—'}</strong>
                <span class="gh-chip">
                  {slot.kind === OnDutySlotKind.BACKUP
                    ? t('admin.onduty.backup')
                    : t('admin.onduty.primary')}
                </span>
              </div>
              <span class="gh-meta">
                {formatDateTime(slot.startsAt, locale, clock24h)} – {formatDateTime(
                  slot.endsAt,
                  locale,
                  clock24h
                )}
              </span>
            </div>
          {/each}
        </div>
      {/if}
    </section>
  {:else if activeTab === 'handovers'}
    <section class="gh-card" data-testid="p19-panel-handovers">
      <div class="gh-row gh-row--between">
        <h2 class="gh-section-heading">{t('admin.p19.tab.handovers')}</h2>
        <button type="button" class="gh-btn gh-btn--sm" disabled title={copyOf(locale, 'continueInDesktopApp')}>
          {t('admin.handover.start')}
        </button>
      </div>

      {#if handovers.length === 0}
        <div class="gh-empty">{t('admin.handover.empty')}</div>
      {:else}
        <div class="gh-stack">
          {#each handovers as ho (ho.id)}
            {@const doneCount = ho.items.filter((i) => i.state !== HandoverItemState.TODO).length}
            <article class="p19-row" data-testid="p19-handover-row">
              <div class="gh-row gh-row--between">
                <div class="gh-row">
                  <strong>{ho.member?.name || ho.member?.memberId || ho.id}</strong>
                  <span
                    class="gh-chip {ho.state === HandoverState.COMPLETED
                      ? 'gh-chip--success'
                      : 'gh-chip--warning'}"
                  >
                    {doneCount}/{ho.items.length} {copyOf(locale, 'peopleHandoverProgress')}
                  </span>
                </div>
                <span class="gh-meta">{formatDateTime(ho.startedAt, locale, clock24h)}</span>
              </div>

              {#if ho.items.length > 0}
                <div class="gh-stack">
                  {#each ho.items as item (item.id)}
                    <div class="gh-row gh-row--between gh-meta">
                      <span>{item.summary || item.ref}</span>
                      <span class="gh-chip">
                        {item.state === HandoverItemState.TODO ? 'todo' : 'done'}
                      </span>
                    </div>
                  {/each}
                </div>
              {/if}
            </article>
          {/each}
        </div>
      {/if}
    </section>
  {:else if activeTab === 'policies'}
    <section class="gh-card" data-testid="p19-panel-policies">
      <h2 class="gh-section-heading">{t('admin.p19.tab.policies')}</h2>
      {#if policies.length === 0}
        <div class="gh-empty">{copyOf(locale, 'noData')}</div>
      {:else}
        <div class="gh-stack">
          {#each policies as pol (pol.key)}
            <div class="gh-row gh-row--between p19-row" data-testid="p19-policy-row">
              <div>
                <strong class="gh-mono">{pol.key}</strong>
                {#if pol.key === 'turn.queue.merge_same_sender'}
                  <p class="gh-meta p19-note">{copyOf(locale, 'peoplePolicyMergeQueued')}</p>
                {:else if pol.key === 'privacy.active_time.enabled'}
                  <p class="gh-meta p19-note">{copyOf(locale, 'peoplePolicyActiveTime')}</p>
                {:else if pol.key === 'privacy.prompt_retention_days'}
                  <p class="gh-meta p19-note">{copyOf(locale, 'peoplePolicyPromptRetention')}</p>
                {/if}
              </div>
              <span class="gh-chip gh-mono">{pol.valueJson || pol.defaultJson || '—'}</span>
            </div>
          {/each}
        </div>
      {/if}
    </section>
  {:else if activeTab === 'providers'}
    <section class="gh-card" data-testid="p19-panel-providers">
      <h2 class="gh-section-heading">{t('admin.p19.tab.providers')}</h2>
      {#if providers.length === 0}
        <div class="gh-empty">{copyOf(locale, 'peopleProvidersEmpty')}</div>
      {:else}
        <div class="gh-stack">
          {#each providers as acc (acc.id)}
            <div class="gh-row gh-row--between p19-row" data-testid="p19-provider-row">
              <div class="gh-row">
                <strong>{acc.label || acc.vendor}</strong>
                <span class="gh-chip">{acc.vendor}</span>
                <span class="gh-chip">
                  {acc.mode === ProviderMode.SUBSCRIPTION ? 'subscription' : 'api_key'}
                </span>
              </div>
              <span class="gh-chip">{acc.status || '—'}</span>
            </div>
          {/each}
        </div>
      {/if}

      {#if modelBindings.length > 0}
        <h3 class="gh-section-heading">{copyOf(locale, 'peopleModelsTitle')}</h3>
        <div class="gh-stack">
          {#each modelBindings as b (b.id)}
            <div class="gh-row gh-row--between p19-row">
              <span>{b.role} · {b.backend}</span>
              <span class="gh-mono gh-chip">{b.model}</span>
            </div>
          {/each}
        </div>
      {/if}
    </section>
  {:else if activeTab === 'signing'}
    <section class="gh-card" data-testid="p19-panel-signing">
      <h2 class="gh-section-heading">{t('admin.p19.tab.signing')}</h2>

      <div class="p19-row" data-testid="p19-windows-signing">
        <div class="gh-row gh-row--between">
          <strong>{copyOf(locale, 'peopleWindowsSigningTitle')}</strong>
          <span class="gh-chip gh-chip--info">
            {windowsProviderLabel(windowsSigning?.provider)}
          </span>
        </div>
        {#if !windowsSigning || windowsSigning.provider === WindowsSigningProviderKind.NONE || windowsSigning.provider === WindowsSigningProviderKind.SELF_SIGNED_TEST}
          <p class="gh-meta p19-note">{t('signing.windows.noProdCert')}</p>
        {/if}
      </div>

      {#if signingOverview?.pin}
        <div class="p19-row">
          <div class="gh-row gh-row--between">
            <span>devinfo</span>
            <span class="gh-mono gh-chip">{signingOverview.pin.commitSha.slice(0, 10)}</span>
          </div>
        </div>
      {/if}

      <h3 class="gh-section-heading">{copyOf(locale, 'peopleDevAccountsTitle')}</h3>
      {#if developerAccounts.length === 0}
        <p class="gh-meta p19-note">{copyOf(locale, 'peopleDevAccountsEmpty')}</p>
      {:else}
        <div class="gh-stack">
          {#each developerAccounts as acct (acct.id)}
            <div class="gh-row gh-row--between p19-row">
              <div class="gh-row">
                <strong>{acct.accountKey || acct.id}</strong>
                <span class="gh-chip">
                  {acct.platform === DeveloperPlatform.APPLE ? 'Apple' : 'Google Play'}
                </span>
              </div>
              <span class="gh-chip">{devAccountStatusLabel(acct.status)}</span>
            </div>
          {/each}
        </div>
      {/if}

      <h3 class="gh-section-heading">{copyOf(locale, 'peopleExpiriesTitle')}</h3>
      {#if credentialExpiries.length === 0}
        <p class="gh-meta p19-note">{copyOf(locale, 'peopleExpiriesEmpty')}</p>
      {:else}
        <div class="gh-stack">
          {#each credentialExpiries as exp (exp.id)}
            <div class="gh-row gh-row--between p19-row">
              <span>{exp.kind} · {exp.appKey}</span>
              <span class="gh-chip {expiryChip(exp.level)}">
                {exp.expiresAt ? formatDateTime(exp.expiresAt, locale, clock24h) : t('signing.windows.noCert')}
              </span>
            </div>
          {/each}
        </div>
      {/if}
    </section>
  {:else if activeTab === 'budgets'}
    <!-- R50: Budgets default to "Unlimited" / "不限" when capMicro is unset; zero budget warning banners! -->
    <section class="gh-card" data-testid="p19-panel-budgets">
      <div class="gh-row gh-row--between">
        <h2 class="gh-section-heading">{t('admin.p19.tab.budgets')}</h2>
        <button
          type="button"
          class="gh-btn gh-btn--sm"
          disabled
          title={copyOf(locale, 'continueInDesktopApp')}
        >
          {copyOf(locale, 'continueInDesktopApp')}
        </button>
      </div>
      <p class="gh-meta p19-note">{copyOf(locale, 'peopleBudgetsUnlimitedNote')}</p>

      <div class="gh-stack">
        {#each effectiveBudgets as bud (`${bud.scopeKind}-${bud.scopeId}-${bud.period}`)}
          <div class="gh-row gh-row--between p19-row" data-testid="p19-budget-row">
            <div>
              <strong>{budgetScopeLabel(bud.scopeKind)}</strong>
              <span class="gh-meta"> · {bud.scopeId} ({bud.period})</span>
            </div>
            <div class="gh-row">
              <span class="gh-meta">
                {copyOf(locale, 'spendSoFar')}: {formatCostMicro(bud.spentMicro)}
              </span>
              <span class="gh-chip" data-testid="p19-budget-cap">
                {formatBudgetCap(bud.capMicro, locale)}
              </span>
            </div>
          </div>
        {/each}
      </div>
    </section>
  {/if}
</section>

<style>
  .p19-row {
    display: flex;
    flex-direction: column;
    gap: var(--gh-space-s1);
    padding: var(--gh-space-s3);
    border-radius: var(--gh-radius-card);
    border: 1px solid var(--gh-color-border-subtle);
    background: var(--gh-color-surface-secondary);
  }

  .p19-note {
    margin: 0;
  }
</style>
