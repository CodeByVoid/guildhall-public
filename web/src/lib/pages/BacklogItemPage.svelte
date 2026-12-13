<script lang="ts">
  // P29 Backlog item (Dev Plan §11.1, §14.1, WP-126).
  // Full item detail, versioned field editor (`expected_version` optimistic locking),
  // embedded side-by-side sync conflict resolver, linked threads/PRs, history.

  import { create } from '@bufbuild/protobuf';
  import { onMount } from 'svelte';
  import {
    BacklogService,
    GetItemRequestSchema,
    MoveCardRequestSchema,
    ResolveSyncConflictRequestSchema,
    SyncChoice,
    SyncState,
    UpdateItemRequestSchema,
    type BacklogItem,
    type SyncConflict
  } from '$lib/gen/guildhall/v1/backlog_pb';
  import { localeStore, tStore } from '$lib/l10n';
  import { createIdempotencyKey, parseGuildError } from '$lib/net';
  import { authStore, type AuthStore } from '$lib/state';
  import Icon from '$lib/components/Icon.svelte';
  import { copyOf } from './copy';
  import { formatDateTime, parseFieldsJson } from './format';
  import './styles.css';

  export interface BacklogLinkedRef {
    readonly id: string;
    readonly kind: 'thread' | 'pr';
    readonly title: string;
    readonly href: string;
  }

  export interface BacklogItemPageData {
    readonly item: BacklogItem;
    readonly linked?: readonly BacklogLinkedRef[];
  }

  export interface BacklogItemPageApi {
    getItem: (id: string) => Promise<BacklogItem>;
    updateItem?: (input: { id: string; expectedVersion: bigint; patchJson: string }) => Promise<BacklogItem>;
    moveCard?: (input: { id: string; column: string; expectedVersion: bigint }) => Promise<void>;
    resolveSyncConflict?: (input: { id: string; field: string; choice: SyncChoice }) => Promise<BacklogItem>;
  }

  interface Props {
    itemId: string;
    auth?: AuthStore;
    initialData?: BacklogItemPageData;
    api?: BacklogItemPageApi;
    baseHref?: string;
  }

  let { itemId, auth = authStore, initialData, api, baseHref = '' }: Props = $props();

  let authState = $derived($auth);
  let locale = $derived($localeStore);
  let t = $derived($tStore);

  let item = $state<BacklogItem | null>(null);
  let linked = $state<readonly BacklogLinkedRef[]>([]);
  let titleDraft = $state('');
  let priorityDraft = $state('');
  let assigneeDraft = $state('');
  let descriptionDraft = $state('');
  let columnDraft = $state('todo');

  let loading = $state(false);
  let saving = $state(false);
  let savedBanner = $state(false);
  let versionConflict = $state(false);
  let errorText = $state('');

  function hydrateDrafts(it: BacklogItem): void {
    const fields = parseFieldsJson(it.fieldsJson);
    titleDraft = it.title;
    priorityDraft = typeof fields.priority === 'string' ? fields.priority : '';
    assigneeDraft = typeof fields.assignee === 'string' ? fields.assignee : '';
    descriptionDraft = typeof fields.description === 'string' ? fields.description : '';
    columnDraft = it.card?.column || 'todo';
  }

  $effect(() => {
    if (!initialData) return;
    item = initialData.item;
    linked = initialData.linked ?? [];
    hydrateDrafts(initialData.item);
  });

  async function loadItem(): Promise<void> {
    if (initialData && !api) return;
    loading = true;
    errorText = '';
    versionConflict = false;
    try {
      const loaded = api
        ? await api.getItem(itemId)
        : (await auth.guildClient.service(BacklogService).getItem(create(GetItemRequestSchema, { id: itemId }))).item;
      if (loaded) {
        item = loaded;
        hydrateDrafts(loaded);
      }
    } catch (err) {
      errorText = parseGuildError(err).message;
    } finally {
      loading = false;
    }
  }

  onMount(() => {
    if (!initialData) {
      void loadItem();
    }
  });

  async function handleSave(ev: SubmitEvent): Promise<void> {
    ev.preventDefault();
    if (!item || saving) return;
    saving = true;
    savedBanner = false;
    errorText = '';
    versionConflict = false;

    const patch = {
      title: titleDraft.trim(),
      priority: priorityDraft.trim(),
      assignee: assigneeDraft.trim(),
      description: descriptionDraft.trim()
    };
    const patchJson = JSON.stringify(patch);

    try {
      let updated: BacklogItem | undefined;
      if (api?.updateItem) {
        updated = await api.updateItem({
          id: item.id,
          expectedVersion: item.version,
          patchJson
        });
      } else {
        const svc = auth.guildClient.service(BacklogService);
        const resp = await svc.updateItem(
          create(UpdateItemRequestSchema, {
            idempotencyKey: createIdempotencyKey(),
            id: item.id,
            expectedVersion: item.version,
            patchJson
          })
        );
        updated = resp.item;
      }

      if (updated) {
        item = updated;
        hydrateDrafts(updated);
      }

      if (item && columnDraft !== (item.card?.column || 'todo')) {
        if (api?.moveCard) {
          await api.moveCard({
            id: item.id,
            column: columnDraft,
            expectedVersion: item.card?.version ?? item.version
          });
        } else {
          const svc = auth.guildClient.service(BacklogService);
          await svc.moveCard(
            create(MoveCardRequestSchema, {
              idempotencyKey: createIdempotencyKey(),
              id: item.id,
              column: columnDraft,
              beforeId: '',
              expectedVersion: item.card?.version ?? item.version
            })
          );
        }
      }
      savedBanner = true;
    } catch (err) {
      const ge = parseGuildError(err);
      if (ge.reason === 'version_conflict') {
        versionConflict = true;
        errorText = t('error.versionConflict');
      } else {
        errorText = ge.message;
      }
    } finally {
      saving = false;
    }
  }

  async function resolveConflict(c: SyncConflict, choice: SyncChoice): Promise<void> {
    if (!item) return;
    errorText = '';
    try {
      let updated: BacklogItem | undefined;
      if (api?.resolveSyncConflict) {
        updated = await api.resolveSyncConflict({ id: item.id, field: c.field, choice });
      } else {
        const svc = auth.guildClient.service(BacklogService);
        const resp = await svc.resolveSyncConflict(
          create(ResolveSyncConflictRequestSchema, {
            idempotencyKey: createIdempotencyKey(),
            id: item.id,
            field: c.field,
            choice
          })
        );
        updated = resp.item;
      }
      if (updated) {
        item = updated;
        hydrateDrafts(updated);
      }
    } catch (err) {
      errorText = parseGuildError(err).message;
    }
  }
</script>

<section class="gh-page" aria-labelledby="p29-title" data-testid="page-p29-backlog-item">
  <header class="gh-page-header">
    <div class="gh-page-title-group">
      <Icon name="board" size="lg" />
      <div>
        <h1 id="p29-title" class="gh-page-title">
          {item?.key || itemId} · {item?.title || t('backlog.title')}
        </h1>
        <div class="gh-row">
          {#if item}
            <span class="gh-chip" data-testid="backlog-version-chip">
              {copyOf(locale, 'versionLabel')} v{String(item.version)}
            </span>
            {#if item.syncState === SyncState.CONFLICT}
              <span class="gh-chip gh-chip--critical">{copyOf(locale, 'syncConflict')}</span>
            {:else if item.syncState === SyncState.PENDING}
              <span class="gh-chip gh-chip--info">{copyOf(locale, 'syncPending')}</span>
            {:else}
              <span class="gh-chip gh-chip--success">{copyOf(locale, 'syncSynced')}</span>
            {/if}
          {/if}
        </div>
      </div>
    </div>

    {#if item}
      <div class="gh-row">
        <a
          class="gh-btn gh-btn--primary gh-btn--sm"
          href={`${baseHref}/threads/new?project=${encodeURIComponent(item.projectId)}&title=${encodeURIComponent(`${item.key}: ${item.title}`)}`}
        >
          {t('backlog.createThread')}
        </a>
        {#if item.projectId}
          <a class="gh-btn gh-btn--sm" href={`${baseHref}/projects/${item.projectId}/board`}>
            {copyOf(locale, 'openBoard')}
          </a>
        {/if}
      </div>
    {/if}
  </header>

  {#if errorText}
    <div class="gh-card gh-card--critical" role="alert" data-testid="backlog-error-banner">
      <div class="gh-row gh-row--between">
        <span>{errorText}</span>
        {#if versionConflict}
          <button type="button" class="gh-btn gh-btn--sm" onclick={loadItem}>
            {copyOf(locale, 'reloadLatest')}
          </button>
        {/if}
      </div>
    </div>
  {/if}

  {#if savedBanner}
    <div class="gh-card gh-card--info" role="status" data-testid="backlog-saved-banner">
      {copyOf(locale, 'backlogSaved')}
    </div>
  {/if}

  {#if loading && !item}
    <div class="gh-empty">{t('common.loading')}</div>
  {:else if item}
    <!-- Sync conflict resolution view -->
    {#if item.conflicts.length > 0}
      <section class="gh-card gh-card--warning" data-testid="backlog-conflicts-section">
        <h2 class="gh-section-heading">{copyOf(locale, 'conflictModalTitle')}</h2>
        <div class="gh-stack">
          {#each item.conflicts as c (c.field)}
            <div class="gh-card">
              <strong>{copyOf(locale, 'conflictField')}: {c.field}</strong>
              <div class="gh-grid gh-grid--2">
                <div>
                  <span class="gh-chip gh-chip--brand">{copyOf(locale, 'conflictLocal')}</span>
                  <p class="gh-meta">{c.localJson}</p>
                </div>
                <div>
                  <span class="gh-chip gh-chip--warning">{copyOf(locale, 'conflictRemote')}</span>
                  <p class="gh-meta">{c.remoteJson}</p>
                </div>
              </div>
              <div class="gh-row">
                <button
                  type="button"
                  class="gh-btn gh-btn--primary gh-btn--sm"
                  onclick={() => resolveConflict(c, SyncChoice.LOCAL)}
                >
                  {copyOf(locale, 'conflictKeepLocal')}
                </button>
                <button
                  type="button"
                  class="gh-btn gh-btn--sm"
                  onclick={() => resolveConflict(c, SyncChoice.REMOTE)}
                >
                  {copyOf(locale, 'conflictKeepRemote')}
                </button>
              </div>
            </div>
          {/each}
        </div>
      </section>
    {/if}

    <!-- Versioned field editor -->
    <form class="gh-card" onsubmit={handleSave} data-testid="backlog-editor-form">
      <h2 class="gh-section-heading">{copyOf(locale, 'backlogFields')}</h2>

      <div class="gh-grid gh-grid--2">
        <label class="gh-stack">
          <span class="gh-meta">{copyOf(locale, 'threadTitleLabel')}</span>
          <input type="text" class="gh-input" bind:value={titleDraft} data-testid="backlog-title-input" />
        </label>

        <label class="gh-stack">
          <span class="gh-meta">{copyOf(locale, 'backlogStatus')}</span>
          <select class="gh-select" bind:value={columnDraft}>
            <option value="todo">{t('board.column.todo')}</option>
            <option value="in_progress">{t('board.column.inProgress')}</option>
            <option value="review">{t('board.column.review')}</option>
            <option value="done">{t('board.column.done')}</option>
          </select>
        </label>

        <label class="gh-stack">
          <span class="gh-meta">{t('backlog.priority')}</span>
          <input
            type="text"
            class="gh-input"
            placeholder={copyOf(locale, 'backlogPriorityPlaceholder')}
            bind:value={priorityDraft}
            data-testid="backlog-priority-input"
          />
        </label>

        <label class="gh-stack">
          <span class="gh-meta">{copyOf(locale, 'backlogAssignee')}</span>
          <input type="text" class="gh-input" bind:value={assigneeDraft} />
        </label>
      </div>

      <label class="gh-stack">
        <span class="gh-meta">{copyOf(locale, 'backlogDescription')}</span>
        <textarea class="gh-textarea" rows="4" bind:value={descriptionDraft}></textarea>
      </label>

      <div class="gh-row gh-row--between">
        <span class="gh-meta">
          {copyOf(locale, 'backlogFeishuRecord')}: {item.feishuRecordId || '—'}
        </span>
        <button type="submit" class="gh-btn gh-btn--primary" disabled={saving} data-testid="backlog-save-btn">
          {saving ? t('common.loading') : t('common.save')}
        </button>
      </div>
    </form>

    <!-- Linked threads & PRs -->
    <section class="gh-card" data-testid="backlog-linked-section">
      <h2 class="gh-section-heading">{copyOf(locale, 'backlogLinkedWork')}</h2>
      {#if linked.length === 0}
        <p class="gh-meta">{copyOf(locale, 'noData')}</p>
      {:else}
        <div class="gh-stack">
          {#each linked as refItem (refItem.id)}
            <a class="gh-link" href={refItem.href}>
              [{refItem.kind}] {refItem.title}
            </a>
          {/each}
        </div>
      {/if}
    </section>

    <!-- History metadata -->
    <section class="gh-card gh-card--tinted" data-testid="backlog-history-section">
      <h2 class="gh-section-heading">{copyOf(locale, 'backlogHistory')}</h2>
      <div class="gh-row gh-meta">
        <span>{copyOf(locale, 'backlogUpdatedBy')}: {item.updatedBy || '—'}</span>
        <span>·</span>
        <span>{formatDateTime(item.updatedAt, locale, authState.me?.clock24h ?? true)}</span>
        <span>·</span>
        <span>{copyOf(locale, 'versionLabel')} v{String(item.version)}</span>
      </div>
    </section>
  {/if}
</section>
