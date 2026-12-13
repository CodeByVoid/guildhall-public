<script lang="ts">
  // P22 Project board (Dev Plan §11.1, §14.1, WP-126).
  // - Kanban columns with touch-friendly card moves (`MoveCard` + `expectedVersion` optimistic lock)
  // - Feishu sync badges: Synced / Pending / amber "Changed in Feishu, review" / red Conflict
  // - Side-by-side Conflict Resolver modal (`ResolveSyncConflict`: Keep Local / Keep Remote / Custom)

  import { create } from '@bufbuild/protobuf';
  import { onMount } from 'svelte';
  import {
    BacklogService,
    BoardCardSchema,
    CreateItemRequestSchema,
    ListItemsRequestSchema,
    MoveCardRequestSchema,
    ResolveSyncConflictRequestSchema,
    SyncChoice,
    SyncState,
    UpdateItemRequestSchema,
    type BacklogItem,
    type BoardCard,
    type SyncConflict
  } from '$lib/gen/guildhall/v1/backlog_pb';
  import { localeStore, tStore } from '$lib/l10n';
  import { createIdempotencyKey, parseGuildError } from '$lib/net';
  import { authStore, type AuthStore } from '$lib/state';
  import Icon from '$lib/components/Icon.svelte';
  import { copyOf } from './copy';
  import { parseFieldsJson } from './format';
  import './styles.css';

  export interface ProjectBoardData {
    readonly items: readonly BacklogItem[];
  }

  export interface ProjectBoardApi {
    listItems: (projectId: string) => Promise<readonly BacklogItem[]>;
    createItem?: (projectId: string, title: string, column: string) => Promise<BacklogItem>;
    moveCard?: (input: {
      id: string;
      column: string;
      beforeId: string;
      expectedVersion: bigint;
    }) => Promise<BoardCard>;
    resolveSyncConflict?: (input: {
      id: string;
      field: string;
      choice: SyncChoice;
    }) => Promise<BacklogItem>;
    updateItem?: (input: {
      id: string;
      expectedVersion: bigint;
      patchJson: string;
    }) => Promise<BacklogItem>;
  }

  interface Props {
    projectId: string;
    highlightedCardId?: string | null;
    auth?: AuthStore;
    initialData?: ProjectBoardData;
    api?: ProjectBoardApi;
    baseHref?: string;
  }

  let {
    projectId,
    highlightedCardId = null,
    auth = authStore,
    initialData,
    api,
    baseHref = ''
  }: Props = $props();

  let locale = $derived($localeStore);
  let t = $derived($tStore);

  const DEFAULT_COLUMNS = ['todo', 'in_progress', 'review', 'done'] as const;

  let items = $state<readonly BacklogItem[]>([]);
  let loading = $state(false);
  let errorText = $state('');
  let versionConflictError = $state(false);
  let newCardTitle = $state('');
  let newCardColumn = $state('todo');
  let creating = $state(false);
  let movingId = $state('');

  // Side-by-side conflict resolver modal state
  let conflictItemId = $state('');
  let customDrafts = $state<Record<string, string>>({});
  let customActiveField = $state('');
  let resolvingField = $state('');

  $effect(() => {
    if (!initialData) return;
    items = initialData.items;
  });

  async function loadBoard(): Promise<void> {
    if (initialData && !api) return;
    loading = true;
    errorText = '';
    versionConflictError = false;
    try {
      if (api) {
        items = await api.listItems(projectId);
      } else {
        const svc = auth.guildClient.service(BacklogService);
        const resp = await svc.listItems(create(ListItemsRequestSchema, { projectId }));
        items = resp.items;
      }
    } catch (err) {
      errorText = parseGuildError(err).message;
    } finally {
      loading = false;
    }
  }

  onMount(() => {
    if (!initialData) {
      void loadBoard();
    }
  });

  function columnLabel(col: string): string {
    if (col === 'todo') return t('board.column.todo');
    if (col === 'in_progress') return t('board.column.inProgress');
    if (col === 'review') return t('board.column.review');
    if (col === 'done') return t('board.column.done');
    return col;
  }

  let columns = $derived.by(() => {
    const set = new Set<string>(DEFAULT_COLUMNS);
    for (const item of items) {
      if (item.card?.column) set.add(item.card.column);
    }
    return Array.from(set);
  });

  function itemsInColumn(col: string): readonly BacklogItem[] {
    return items
      .filter((it) => (it.card?.column || 'todo') === col)
      .sort((a, b) => (a.card?.sortKey || '').localeCompare(b.card?.sortKey || ''));
  }

  function hasFeishuReviewFlag(item: BacklogItem): boolean {
    if (item.conflicts.length > 0) return true;
    const fields = parseFieldsJson(item.fieldsJson);
    return Boolean(fields.changed_in_feishu || fields.feishu_changed || fields.feishu_review);
  }

  async function handleCreateCard(ev: SubmitEvent): Promise<void> {
    ev.preventDefault();
    const title = newCardTitle.trim();
    if (!title || creating) return;
    creating = true;
    errorText = '';
    try {
      let created: BacklogItem | undefined;
      if (api?.createItem) {
        created = await api.createItem(projectId, title, newCardColumn);
      } else {
        const svc = auth.guildClient.service(BacklogService);
        const resp = await svc.createItem(
          create(CreateItemRequestSchema, {
            idempotencyKey: createIdempotencyKey(),
            projectId,
            title,
            fieldsJson: '{}',
            column: newCardColumn
          })
        );
        created = resp.item;
      }
      if (created) {
        items = [...items, created];
        newCardTitle = '';
      }
    } catch (err) {
      errorText = parseGuildError(err).message;
    } finally {
      creating = false;
    }
  }

  async function handleMoveCard(item: BacklogItem, nextColumn: string): Promise<void> {
    const currentCol = item.card?.column || 'todo';
    if (nextColumn === currentCol) return;
    movingId = item.id;
    errorText = '';
    versionConflictError = false;
    const expectedVersion = item.card?.version ?? item.version;
    try {
      let updatedCard: BoardCard | undefined;
      if (api?.moveCard) {
        updatedCard = await api.moveCard({
          id: item.id,
          column: nextColumn,
          beforeId: '',
          expectedVersion
        });
      } else {
        const svc = auth.guildClient.service(BacklogService);
        const resp = await svc.moveCard(
          create(MoveCardRequestSchema, {
            idempotencyKey: createIdempotencyKey(),
            id: item.id,
            column: nextColumn,
            beforeId: '',
            expectedVersion
          })
        );
        updatedCard = resp.card;
      }
      const finalCard =
        updatedCard ??
        create(BoardCardSchema, {
          backlogItemId: item.id,
          column: nextColumn,
          sortKey: item.card?.sortKey || '',
          version: expectedVersion + 1n
        });
      items = items.map((it) => (it.id === item.id ? { ...it, card: finalCard } : it));
    } catch (err) {
      const ge = parseGuildError(err);
      if (ge.reason === 'version_conflict') {
        versionConflictError = true;
        errorText = t('error.versionConflict');
      } else {
        errorText = ge.message;
      }
    } finally {
      movingId = '';
    }
  }

  let activeConflictItem = $derived(items.find((it) => it.id === conflictItemId) ?? null);

  function openConflictModal(item: BacklogItem): void {
    conflictItemId = item.id;
    customActiveField = '';
    const drafts: Record<string, string> = {};
    for (const c of item.conflicts) {
      drafts[c.field] = stripJsonQuotes(c.localJson);
    }
    customDrafts = drafts;
  }

  function stripJsonQuotes(raw: string): string {
    try {
      const parsed = JSON.parse(raw);
      return typeof parsed === 'string' ? parsed : raw;
    } catch {
      return raw;
    }
  }

  async function resolveChoice(item: BacklogItem, conflict: SyncConflict, choice: SyncChoice): Promise<void> {
    resolvingField = conflict.field;
    errorText = '';
    try {
      let updated: BacklogItem | undefined;
      if (api?.resolveSyncConflict) {
        updated = await api.resolveSyncConflict({
          id: item.id,
          field: conflict.field,
          choice
        });
      } else {
        const svc = auth.guildClient.service(BacklogService);
        const resp = await svc.resolveSyncConflict(
          create(ResolveSyncConflictRequestSchema, {
            idempotencyKey: createIdempotencyKey(),
            id: item.id,
            field: conflict.field,
            choice
          })
        );
        updated = resp.item;
      }
      if (updated) {
        items = items.map((it) => (it.id === item.id ? updated! : it));
        if (updated.conflicts.length === 0) {
          conflictItemId = '';
        }
      }
    } catch (err) {
      errorText = parseGuildError(err).message;
    } finally {
      resolvingField = '';
    }
  }

  async function applyCustomResolution(item: BacklogItem, conflict: SyncConflict): Promise<void> {
    const customVal = customDrafts[conflict.field] ?? '';
    resolvingField = conflict.field;
    errorText = '';
    try {
      let current = item;
      // Clear conflict first with LOCAL, then apply custom merge patch via versioned UpdateItem.
      if (api?.resolveSyncConflict) {
        current = await api.resolveSyncConflict({
          id: item.id,
          field: conflict.field,
          choice: SyncChoice.LOCAL
        });
      } else {
        const svc = auth.guildClient.service(BacklogService);
        const res = await svc.resolveSyncConflict(
          create(ResolveSyncConflictRequestSchema, {
            idempotencyKey: createIdempotencyKey(),
            id: item.id,
            field: conflict.field,
            choice: SyncChoice.LOCAL
          })
        );
        if (res.item) current = res.item;
      }

      const patchJson = JSON.stringify({ [conflict.field]: customVal });
      if (api?.updateItem) {
        current = await api.updateItem({
          id: current.id,
          expectedVersion: current.version,
          patchJson
        });
      } else {
        const svc = auth.guildClient.service(BacklogService);
        const upd = await svc.updateItem(
          create(UpdateItemRequestSchema, {
            idempotencyKey: createIdempotencyKey(),
            id: current.id,
            expectedVersion: current.version,
            patchJson
          })
        );
        if (upd.item) current = upd.item;
      }

      items = items.map((it) => (it.id === item.id ? current : it));
      customActiveField = '';
      if (current.conflicts.length === 0) {
        conflictItemId = '';
      }
    } catch (err) {
      errorText = parseGuildError(err).message;
    } finally {
      resolvingField = '';
    }
  }
</script>

<section class="gh-page gh-page--wide" aria-labelledby="p22-title" data-testid="page-p22-board">
  <header class="gh-page-header">
    <div class="gh-page-title-group">
      <Icon name="board" size="lg" />
      <div>
        <h1 id="p22-title" class="gh-page-title">{t('page.p22.title')}</h1>
        <p class="gh-page-subtitle">
          <a class="gh-link" href={`${baseHref}/projects/${projectId}`}>{projectId}</a>
          · {items.length}
        </p>
      </div>
    </div>

    <button type="button" class="gh-btn gh-btn--sm" onclick={loadBoard}>
      {t('common.refresh')}
    </button>
  </header>

  <form class="gh-card" onsubmit={handleCreateCard}>
    <div class="gh-board-add">
      <input
        type="text"
        class="gh-input"
        placeholder={copyOf(locale, 'boardCardTitlePlaceholder')}
        bind:value={newCardTitle}
        data-testid="board-new-card-input"
      />
      <select class="gh-select" bind:value={newCardColumn} aria-label={copyOf(locale, 'boardMoveTo')}>
        {#each columns as col (col)}
          <option value={col}>{columnLabel(col)}</option>
        {/each}
      </select>
      <button type="submit" class="gh-btn gh-btn--primary" disabled={creating || !newCardTitle.trim()}>
        {copyOf(locale, 'boardAddCard')}
      </button>
    </div>
  </form>

  {#if errorText}
    <div class="gh-card gh-card--critical" role="alert">
      <div class="gh-row gh-row--between">
        <span>{errorText}</span>
        {#if versionConflictError}
          <button type="button" class="gh-btn gh-btn--sm" onclick={loadBoard}>
            {copyOf(locale, 'reloadLatest')}
          </button>
        {/if}
      </div>
    </div>
  {/if}

  {#if loading && items.length === 0}
    <div class="gh-empty">{t('common.loading')}</div>
  {:else if items.length === 0}
    <div class="gh-empty">{t('board.empty')}</div>
  {:else}
    <div class="gh-board-columns" data-testid="board-columns">
      {#each columns as col (col)}
        {@const colItems = itemsInColumn(col)}
        <section class="gh-board-col" data-testid={`board-col-${col}`}>
          <header class="gh-row gh-row--between">
            <h2 class="gh-section-heading">{columnLabel(col)}</h2>
            <span class="gh-chip">{colItems.length}</span>
          </header>

          <div class="gh-stack">
            {#each colItems as item (item.id)}
              {@const fields = parseFieldsJson(item.fieldsJson)}
              {@const feishuChanged = hasFeishuReviewFlag(item)}
              <article
                class="gh-board-card"
                class:gh-board-card--highlighted={highlightedCardId === item.id}
                data-testid="board-card"
                data-item-id={item.id}
                data-highlighted={highlightedCardId === item.id ? 'true' : 'false'}
              >
                <div class="gh-row gh-row--between">
                  <span class="gh-meta gh-mono">{item.key || item.id}</span>
                  {#if fields.priority}
                    <span class="gh-chip">{String(fields.priority)}</span>
                  {/if}
                </div>

                <a class="gh-link" href={`${baseHref}/backlog/${item.id}`}>
                  {item.title}
                </a>

                <!-- Feishu sync state badges -->
                <div class="gh-row">
                  {#if item.syncState === SyncState.CONFLICT}
                    <span class="gh-chip gh-chip--critical" data-testid="sync-badge-conflict">
                      {copyOf(locale, 'syncConflict')}
                    </span>
                    <button
                      type="button"
                      class="gh-chip gh-chip--warning gh-chip-btn"
                      onclick={() => openConflictModal(item)}
                      data-testid="sync-badge-feishu-review"
                    >
                      {copyOf(locale, 'syncChangedInFeishu')}
                    </button>
                  {:else if feishuChanged}
                    <button
                      type="button"
                      class="gh-chip gh-chip--warning gh-chip-btn"
                      onclick={() => openConflictModal(item)}
                      data-testid="sync-badge-feishu-review"
                    >
                      {copyOf(locale, 'syncChangedInFeishu')}
                    </button>
                  {:else if item.syncState === SyncState.PENDING}
                    <span class="gh-chip gh-chip--info" data-testid="sync-badge-pending">
                      {copyOf(locale, 'syncPending')}
                    </span>
                  {:else if item.syncState === SyncState.LOCAL_ONLY}
                    <span class="gh-chip">{copyOf(locale, 'syncLocalOnly')}</span>
                  {:else}
                    <span class="gh-chip gh-chip--success" data-testid="sync-badge-synced">
                      {copyOf(locale, 'syncSynced')}
                    </span>
                  {/if}
                </div>

                <!-- Touch-friendly column mover -->
                <label class="gh-row gh-meta">
                  <span>{copyOf(locale, 'boardMoveTo')}</span>
                  <select
                    class="gh-select gh-select--compact"
                    value={col}
                    disabled={movingId === item.id}
                    aria-label={`${copyOf(locale, 'boardMoveTo')} ${item.title}`}
                    data-testid={`move-card-select-${item.id}`}
                    onchange={(e) => handleMoveCard(item, (e.currentTarget as HTMLSelectElement).value)}
                  >
                    {#each columns as targetCol (targetCol)}
                      <option value={targetCol}>{columnLabel(targetCol)}</option>
                    {/each}
                  </select>
                </label>
              </article>
            {/each}
          </div>
        </section>
      {/each}
    </div>
  {/if}

  <!-- Side-by-side Conflict Resolver Modal -->
  {#if activeConflictItem}
    <div class="gh-modal-backdrop" role="presentation" data-testid="conflict-resolver-modal">
      <div class="gh-modal" role="dialog" aria-modal="true" aria-label={copyOf(locale, 'conflictModalTitle')}>
        <div class="gh-row gh-row--between">
          <div>
            <h2 class="gh-section-heading">{copyOf(locale, 'conflictModalTitle')}</h2>
            <p class="gh-meta">{activeConflictItem.key || activeConflictItem.id} · {activeConflictItem.title}</p>
          </div>
          <button type="button" class="gh-btn gh-btn--sm" onclick={() => (conflictItemId = '')}>
            {t('common.close')}
          </button>
        </div>

        {#if activeConflictItem.conflicts.length === 0}
          <p class="gh-meta">{copyOf(locale, 'syncSynced')}</p>
        {:else}
          <div class="gh-stack">
            {#each activeConflictItem.conflicts as conflict (conflict.field)}
              <article class="gh-card gh-card--tinted" data-testid={`conflict-field-${conflict.field}`}>
                <div class="gh-row gh-row--between">
                  <strong>{copyOf(locale, 'conflictField')}: {conflict.field}</strong>
                  {#if conflict.baseJson}
                    <span class="gh-meta">{copyOf(locale, 'conflictBase')}: {stripJsonQuotes(conflict.baseJson)}</span>
                  {/if}
                </div>

                <!-- Side-by-side Local vs Remote comparison -->
                <div class="gh-grid gh-grid--2">
                  <div class="gh-diff-pane" data-testid="conflict-local-pane">
                    <span class="gh-chip gh-chip--brand">{copyOf(locale, 'conflictLocal')}</span>
                    <p class="gh-diff-val">{stripJsonQuotes(conflict.localJson)}</p>
                  </div>
                  <div class="gh-diff-pane" data-testid="conflict-remote-pane">
                    <span class="gh-chip gh-chip--warning">{copyOf(locale, 'conflictRemote')}</span>
                    <p class="gh-diff-val">{stripJsonQuotes(conflict.remoteJson)}</p>
                  </div>
                </div>

                <div class="gh-row">
                  <button
                    type="button"
                    class="gh-btn gh-btn--primary gh-btn--sm"
                    disabled={resolvingField === conflict.field}
                    onclick={() => resolveChoice(activeConflictItem!, conflict, SyncChoice.LOCAL)}
                    data-testid="conflict-keep-local-btn"
                  >
                    {copyOf(locale, 'conflictKeepLocal')}
                  </button>
                  <button
                    type="button"
                    class="gh-btn gh-btn--sm"
                    disabled={resolvingField === conflict.field}
                    onclick={() => resolveChoice(activeConflictItem!, conflict, SyncChoice.REMOTE)}
                    data-testid="conflict-keep-remote-btn"
                  >
                    {copyOf(locale, 'conflictKeepRemote')}
                  </button>
                  <button
                    type="button"
                    class="gh-btn gh-btn--sm"
                    onclick={() =>
                      (customActiveField = customActiveField === conflict.field ? '' : conflict.field)}
                    data-testid="conflict-custom-toggle-btn"
                  >
                    {copyOf(locale, 'conflictCustom')}
                  </button>
                </div>

                {#if customActiveField === conflict.field}
                  <div class="gh-stack">
                    <input
                      type="text"
                      class="gh-input"
                      placeholder={copyOf(locale, 'conflictCustomPlaceholder')}
                      value={customDrafts[conflict.field] ?? ''}
                      oninput={(e) => {
                        customDrafts = {
                          ...customDrafts,
                          [conflict.field]: (e.currentTarget as HTMLInputElement).value
                        };
                      }}
                      data-testid="conflict-custom-input"
                    />
                    <div>
                      <button
                        type="button"
                        class="gh-btn gh-btn--primary gh-btn--sm"
                        disabled={resolvingField === conflict.field}
                        onclick={() => applyCustomResolution(activeConflictItem!, conflict)}
                        data-testid="conflict-apply-custom-btn"
                      >
                        {copyOf(locale, 'conflictApplyCustom')}
                      </button>
                    </div>
                  </div>
                {/if}
              </article>
            {/each}
          </div>
        {/if}
      </div>
    </div>
  {/if}
</section>

<style>
  .gh-board-add {
    display: grid;
    grid-template-columns: 1fr;
    gap: var(--gh-space-s2);
  }

  @media (min-width: 640px) {
    .gh-board-add {
      grid-template-columns: 2fr 1fr auto;
    }
  }

  .gh-board-columns {
    display: grid;
    grid-template-columns: 1fr;
    gap: var(--gh-space-s3);
    align-items: start;
  }

  @media (min-width: 768px) {
    .gh-board-columns {
      grid-template-columns: repeat(4, minmax(0, 1fr));
    }
  }

  .gh-board-col {
    background: var(--gh-color-surface-secondary);
    border: 1px solid var(--gh-color-border-default);
    border-radius: var(--gh-radius-card);
    padding: var(--gh-space-s3);
    display: flex;
    flex-direction: column;
    gap: var(--gh-space-s3);
  }

  .gh-board-card {
    background: var(--gh-color-surface-elevated);
    border: 1px solid var(--gh-color-border-default);
    border-radius: var(--gh-radius-card);
    padding: var(--gh-space-s3);
    box-shadow: var(--gh-shadow-sm);
    display: flex;
    flex-direction: column;
    gap: var(--gh-space-s2);
  }

  .gh-board-card--highlighted {
    border-color: var(--gh-color-brand-primary);
    background: var(--gh-color-brand-primary-tint);
  }

  .gh-chip-btn {
    cursor: pointer;
    font-family: var(--gh-font-sans);
  }

  .gh-select--compact {
    width: auto;
    padding: var(--gh-space-s1) var(--gh-space-s2);
    font-size: var(--gh-type-caption-size);
  }

  .gh-diff-pane {
    padding: var(--gh-space-s3);
    border-radius: var(--gh-radius-card);
    border: 1px solid var(--gh-color-border-default);
    background: var(--gh-color-surface-primary);
    display: flex;
    flex-direction: column;
    gap: var(--gh-space-s2);
  }

  .gh-diff-val {
    margin: 0;
    font-size: var(--gh-type-body-compact-size);
    word-break: break-word;
  }
</style>
