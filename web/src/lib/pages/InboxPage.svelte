<script lang="ts">
  // P09 Inbox (Dev Plan §11.1, §14.1, R6, R29, R31).
  // - Red-line / Feishu approvals: status + "Open in Feishu" link ONLY — NEVER an Approve button!
  // - Non-red-line release sign-offs: "Sign off release" / "Decline" (R6)
  // - Mentions & tags, handover alerts, ownership transfer acceptance card
  // - Read / unread state with Mark read & Mark all read

  import { create } from '@bufbuild/protobuf';
  import { onMount } from 'svelte';
  import { AdminService } from '$lib/gen/guildhall/v1/admin_pb';
  import { ReauthSchema } from '$lib/gen/guildhall/v1/common_pb';
  import {
    AcceptOwnershipTransferRequestSchema,
    OwnershipTransferState,
    type OwnershipTransfer
  } from '$lib/gen/guildhall/v1/members_pb';
  import {
    MarkAllReadRequestSchema,
    MarkReadRequestSchema,
    NotificationService,
    NotificationServiceListRequestSchema,
    NotificationState,
    type Notification
  } from '$lib/gen/guildhall/v1/notification_pb';
  import {
    SignOffDecision,
    SignOffReleaseRequestSchema,
    SignOffState,
    ThreadService,
    type SignOffRequest
  } from '$lib/gen/guildhall/v1/thread_pb';
  import { localeStore, tStore } from '$lib/l10n';
  import { createIdempotencyKey, parseGuildError } from '$lib/net';
  import { authStore, type AuthStore } from '$lib/state';
  import Icon from '$lib/components/Icon.svelte';
  import { copyOf } from './copy';
  import { formatDateTime } from './format';
  import './styles.css';

  export interface InboxApprovalCard {
    readonly id: string;
    readonly title: string;
    readonly category: string;
    readonly state: string;
    readonly feishuUrl: string;
    readonly deadline?: number | null;
    readonly threadId?: string;
  }

  export interface InboxPageData {
    readonly notifications: readonly Notification[];
    readonly approvals?: readonly InboxApprovalCard[];
    readonly signoffs?: readonly SignOffRequest[];
    readonly pendingTransfer?: OwnershipTransfer | null;
  }

  export interface InboxPageApi {
    listNotifications?: () => Promise<readonly Notification[]>;
    markRead?: (ids: string[]) => Promise<void>;
    markAllRead?: () => Promise<void>;
    signOffRelease?: (requestId: string, decision: SignOffDecision) => Promise<void>;
    acceptOwnershipTransfer?: (transferId: string) => Promise<void>;
  }

  interface Props {
    auth?: AuthStore;
    initialData?: InboxPageData;
    api?: InboxPageApi;
    baseHref?: string;
  }

  let { auth = authStore, initialData, api, baseHref = '' }: Props = $props();

  let authState = $derived($auth);
  let locale = $derived($localeStore);
  let t = $derived($tStore);

  type InboxTab = 'all' | 'unread' | 'approvals' | 'mentions' | 'handovers';

  let notifications = $state<readonly Notification[]>([]);
  let approvals = $state<readonly InboxApprovalCard[]>([]);
  let signoffs = $state<readonly SignOffRequest[]>([]);
  let pendingTransfer = $state<OwnershipTransfer | null>(null);
  let activeTab = $state<InboxTab>('all');
  let loading = $state(false);
  let errorText = $state('');
  let busyId = $state('');

  $effect(() => {
    if (!initialData) return;
    notifications = initialData.notifications;
    approvals = initialData.approvals ?? [];
    signoffs = initialData.signoffs ?? [];
    pendingTransfer = initialData.pendingTransfer ?? null;
  });

  async function loadInbox(): Promise<void> {
    if (initialData && !api?.listNotifications) return;
    loading = true;
    errorText = '';
    try {
      if (api?.listNotifications) {
        notifications = await api.listNotifications();
      } else {
        const notifSvc = auth.guildClient.service(NotificationService);
        const resp = await notifSvc.list(create(NotificationServiceListRequestSchema, {}));
        notifications = resp.notifications;
      }
    } catch (err) {
      errorText = parseGuildError(err).message;
    } finally {
      loading = false;
    }
  }

  onMount(() => {
    if (!initialData) {
      void loadInbox();
    }
  });

  async function handleMarkRead(id: string): Promise<void> {
    busyId = id;
    try {
      if (api?.markRead) {
        await api.markRead([id]);
      } else {
        const notifSvc = auth.guildClient.service(NotificationService);
        await notifSvc.markRead(
          create(MarkReadRequestSchema, {
            idempotencyKey: createIdempotencyKey(),
            ids: [id]
          })
        );
      }
      notifications = notifications.map((n) =>
        n.id === id ? { ...n, state: NotificationState.READ } : n
      );
    } catch (err) {
      errorText = parseGuildError(err).message;
    } finally {
      busyId = '';
    }
  }

  async function handleMarkAllRead(): Promise<void> {
    busyId = '__all__';
    try {
      if (api?.markAllRead) {
        await api.markAllRead();
      } else {
        const notifSvc = auth.guildClient.service(NotificationService);
        await notifSvc.markAllRead(
          create(MarkAllReadRequestSchema, { idempotencyKey: createIdempotencyKey() })
        );
      }
      notifications = notifications.map((n) => ({ ...n, state: NotificationState.READ }));
    } catch (err) {
      errorText = parseGuildError(err).message;
    } finally {
      busyId = '';
    }
  }

  async function handleSignOff(req: SignOffRequest, decision: SignOffDecision): Promise<void> {
    busyId = req.requestId;
    try {
      if (api?.signOffRelease) {
        await api.signOffRelease(req.requestId, decision);
      } else {
        const threadSvc = auth.guildClient.service(ThreadService);
        await threadSvc.signOffRelease(
          create(SignOffReleaseRequestSchema, {
            idempotencyKey: createIdempotencyKey(),
            requestId: req.requestId,
            decision,
            note: ''
          })
        );
      }
      signoffs = signoffs.map((s) =>
        s.requestId === req.requestId
          ? {
              ...s,
              state:
                decision === SignOffDecision.SIGN_OFF
                  ? SignOffState.SIGNED_OFF
                  : SignOffState.DECLINED
            }
          : s
      );
    } catch (err) {
      errorText = parseGuildError(err).message;
    } finally {
      busyId = '';
    }
  }

  async function handleAcceptTransfer(tr: OwnershipTransfer): Promise<void> {
    busyId = tr.id;
    try {
      if (api?.acceptOwnershipTransfer) {
        await api.acceptOwnershipTransfer(tr.id);
      } else {
        const adminSvc = auth.guildClient.service(AdminService);
        await adminSvc.acceptOwnershipTransfer(
          create(AcceptOwnershipTransferRequestSchema, {
            idempotencyKey: createIdempotencyKey(),
            transferId: tr.id,
            reauth: create(ReauthSchema, { unixMs: BigInt(Date.now()) })
          })
        );
      }
      pendingTransfer = { ...tr, state: OwnershipTransferState.ACCEPTED };
    } catch (err) {
      errorText = parseGuildError(err).message;
    } finally {
      busyId = '';
    }
  }

  function resolveLink(link: string): string {
    if (!link) return '';
    if (link.startsWith('http://') || link.startsWith('https://')) return link;
    return `${baseHref}${link.startsWith('/') ? link : `/${link}`}`;
  }

  let unreadCount = $derived(
    notifications.filter((n) => n.state === NotificationState.UNREAD).length
  );
  let handoverNotifications = $derived(
    notifications.filter((n) => n.kind.includes('handover'))
  );
  let mentionNotifications = $derived(
    notifications.filter((n) => !n.kind.includes('handover'))
  );

  let visibleNotifications = $derived.by(() => {
    if (activeTab === 'unread') {
      return notifications.filter((n) => n.state === NotificationState.UNREAD);
    }
    if (activeTab === 'mentions') return mentionNotifications;
    if (activeTab === 'handovers') return handoverNotifications;
    if (activeTab === 'approvals') return [];
    return notifications;
  });

  let showApprovalsSection = $derived(
    (activeTab === 'all' || activeTab === 'approvals') &&
      (approvals.length > 0 || signoffs.length > 0)
  );
  let showTransferCard = $derived(
    pendingTransfer !== null && pendingTransfer.state === OwnershipTransferState.PENDING
  );
</script>

<section class="gh-page" aria-labelledby="p09-title" data-testid="page-p09-inbox">
  <header class="gh-page-header">
    <div class="gh-page-title-group">
      <Icon name="inbox" size="lg" />
      <div>
        <h1 id="p09-title" class="gh-page-title">{t('page.p09.title')}</h1>
        <p class="gh-page-subtitle">{t('inbox.unread.count', { n: unreadCount })}</p>
      </div>
    </div>

    {#if unreadCount > 0}
      <button
        type="button"
        class="gh-btn gh-btn--sm"
        disabled={busyId === '__all__'}
        onclick={handleMarkAllRead}
        data-testid="inbox-mark-all-read"
      >
        {t('notifications.markAllRead')}
      </button>
    {/if}
  </header>

  <div class="gh-tabs" role="tablist" aria-label={t('page.p09.title')}>
    {#each [
      { id: 'all', label: copyOf(locale, 'inboxTabAll') },
      { id: 'unread', label: `${copyOf(locale, 'unread')} (${unreadCount})` },
      { id: 'approvals', label: copyOf(locale, 'inboxTabApprovals') },
      { id: 'mentions', label: copyOf(locale, 'inboxTabMentions') },
      { id: 'handovers', label: copyOf(locale, 'inboxTabHandovers') }
    ] as tab (tab.id)}
      <button
        type="button"
        role="tab"
        aria-selected={activeTab === tab.id}
        class="gh-tab"
        class:gh-tab--active={activeTab === tab.id}
        data-testid={`inbox-tab-${tab.id}`}
        onclick={() => (activeTab = tab.id as InboxTab)}
      >
        {tab.label}
      </button>
    {/each}
  </div>

  {#if errorText}
    <div class="gh-card gh-card--critical" role="alert">{errorText}</div>
  {/if}

  <!-- Ownership transfer acceptance card (R29) -->
  {#if showTransferCard && pendingTransfer}
    {@const hoursLeft = Math.max(
      1,
      Math.round((Number(pendingTransfer.expiresAt) - Date.now()) / 3_600_000)
    )}
    <section class="gh-card gh-card--warning" data-testid="inbox-ownership-transfer">
      <div class="gh-row gh-row--between">
        <div class="gh-stack">
          <strong>{copyOf(locale, 'ownershipTransferTitle')}</strong>
          <span class="gh-meta">
            {copyOf(locale, 'ownershipTransferFrom')}: {pendingTransfer.from?.name || pendingTransfer.from?.memberId}
            · {t('admin.owner.transferPending', { name: pendingTransfer.to?.name || '', hours: hoursLeft })}
          </span>
        </div>
        <button
          type="button"
          class="gh-btn gh-btn--primary"
          disabled={busyId === pendingTransfer.id}
          onclick={() => handleAcceptTransfer(pendingTransfer!)}
          data-testid="inbox-accept-transfer-btn"
        >
          {copyOf(locale, 'ownershipTransferAccept')}
        </button>
      </div>
    </section>
  {/if}

  <!-- Approvals & release sign-offs (STRICT INVARIANT: NEVER show an Approve button!) -->
  {#if showApprovalsSection}
    <section class="gh-card" aria-labelledby="p09-approvals-heading" data-testid="inbox-approvals">
      <div class="gh-section-heading">
        <span id="p09-approvals-heading" class="gh-row">
          <Icon name="signing" size="sm" />
          <span>{copyOf(locale, 'approvalsWaiting')}</span>
        </span>
      </div>
      <p class="gh-meta">{copyOf(locale, 'redLinePolicyHint')}</p>

      <div class="gh-stack">
        {#each approvals as ap (ap.id)}
          <article class="gh-inbox-row" data-testid="inbox-redline-approval">
            <div class="gh-row gh-row--between">
              <div class="gh-stack">
                <strong>{ap.title}</strong>
                <span class="gh-meta">
                  {ap.category} · {ap.state} · {t('thread.signoff.redLineNote')}
                </span>
              </div>
              <a
                class="gh-btn gh-btn--sm"
                href={ap.feishuUrl}
                target="_blank"
                rel="noopener noreferrer"
                data-testid="open-in-feishu-link"
              >
                {copyOf(locale, 'openInFeishu')}
              </a>
            </div>
          </article>
        {/each}

        {#each signoffs as req (req.requestId)}
          <article class="gh-inbox-row" data-testid="inbox-signoff-card">
            <div class="gh-row gh-row--between">
              <div class="gh-stack">
                <strong>{req.appKey} · {req.version} ({String(req.buildNumber)})</strong>
                <span class="gh-meta">{t('thread.signoff.status.held')}</span>
              </div>
              {#if req.state === SignOffState.PENDING}
                <div class="gh-row">
                  <button
                    type="button"
                    class="gh-btn gh-btn--primary gh-btn--sm"
                    disabled={busyId === req.requestId}
                    onclick={() => handleSignOff(req, SignOffDecision.SIGN_OFF)}
                  >
                    {t('thread.signoff.action')}
                  </button>
                  <button
                    type="button"
                    class="gh-btn gh-btn--danger gh-btn--sm"
                    disabled={busyId === req.requestId}
                    onclick={() => handleSignOff(req, SignOffDecision.DECLINE)}
                  >
                    {t('thread.signoff.decline')}
                  </button>
                </div>
              {:else}
                <span class="gh-chip">{SignOffState[req.state]}</span>
              {/if}
            </div>
          </article>
        {/each}
      </div>
    </section>
  {/if}

  <!-- Mentions, handovers & general inbox notifications -->
  {#if activeTab !== 'approvals'}
    <section class="gh-card" aria-labelledby="p09-feed-heading" data-testid="inbox-notifications">
      <h2 id="p09-feed-heading" class="gh-section-heading">
        {activeTab === 'handovers' ? copyOf(locale, 'handoversTitle') : copyOf(locale, 'mentionsTitle')}
      </h2>

      {#if loading && notifications.length === 0}
        <p class="gh-meta">{t('common.loading')}</p>
      {:else if visibleNotifications.length === 0}
        <div class="gh-empty">{t('inbox.empty')}</div>
      {:else}
        <div class="gh-stack">
          {#each visibleNotifications as n (n.id)}
            {@const isUnread = n.state === NotificationState.UNREAD}
            {@const isHandover = n.kind.includes('handover')}
            <article
              class="gh-inbox-row"
              class:gh-inbox-row--unread={isUnread}
              data-testid="inbox-notification-row"
            >
              <div class="gh-row gh-row--between">
                <div class="gh-row">
                  <Icon name={isHandover ? 'handover' : 'bell'} size="sm" />
                  <strong>{n.params.summary || n.titleKey || n.kind}</strong>
                  <span class="gh-chip {isUnread ? 'gh-chip--brand' : ''}">
                    {isUnread ? copyOf(locale, 'unread') : copyOf(locale, 'read')}
                  </span>
                </div>
                <span class="gh-meta">{formatDateTime(n.at, locale, authState.me?.clock24h ?? true)}</span>
              </div>

              <div class="gh-row gh-row--between">
                <div class="gh-row">
                  {#if n.link}
                    <a class="gh-link gh-meta" href={resolveLink(n.link)}>
                      {t('common.open')}
                    </a>
                  {/if}
                </div>
                {#if isUnread}
                  <button
                    type="button"
                    class="gh-btn gh-btn--sm"
                    disabled={busyId === n.id}
                    onclick={() => handleMarkRead(n.id)}
                    data-testid="inbox-mark-read-btn"
                  >
                    {t('inbox.markRead')}
                  </button>
                {/if}
              </div>
            </article>
          {/each}
        </div>
      {/if}
    </section>
  {/if}
</section>

<style>
  .gh-inbox-row {
    display: flex;
    flex-direction: column;
    gap: var(--gh-space-s2);
    padding: var(--gh-space-s3);
    border-radius: var(--gh-radius-card);
    border: 1px solid var(--gh-color-border-default);
    background: var(--gh-color-surface-secondary);
  }

  .gh-inbox-row--unread {
    border-color: var(--gh-color-brand-primary-border);
    background: var(--gh-color-brand-primary-tint);
  }
</style>
