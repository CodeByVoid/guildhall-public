<script lang="ts">
  // P16 Search & command palette (Dev Plan §11.1, §14.1).
  // Unified search across threads, messages, projects, backlog items, jobs, and quick route commands.
  // Reused by both `/search` route and lazy-loaded `SearchPaletteModal.svelte`.

  import { create } from '@bufbuild/protobuf';
  import { onMount } from 'svelte';
  import {
    ListCommandsRequestSchema,
    SearchRequestSchema,
    SearchService,
    type PaletteCommand,
    type SearchHit
  } from '$lib/gen/guildhall/v1/search_pb';
  import { localeStore, tStore } from '$lib/l10n';
  import { parseGuildError } from '$lib/net';
  import { authStore, type AuthStore } from '$lib/state';
  import Icon from '$lib/components/Icon.svelte';
  import { copyOf } from './copy';
  import './styles.css';

  export interface SearchPageData {
    readonly hits: readonly SearchHit[];
    readonly commands?: readonly PaletteCommand[];
  }

  export interface SearchPageApi {
    search: (query: string, scopes: string[]) => Promise<readonly SearchHit[]>;
    listCommands?: () => Promise<readonly PaletteCommand[]>;
  }

  interface Props {
    auth?: AuthStore;
    initialData?: SearchPageData;
    api?: SearchPageApi;
    modalMode?: boolean;
    onClose?: () => void;
    onNavigate?: (href: string) => void;
    baseHref?: string;
  }

  let {
    auth = authStore,
    initialData,
    api,
    modalMode = false,
    onClose,
    onNavigate,
    baseHref = ''
  }: Props = $props();

  let locale = $derived($localeStore);
  let t = $derived($tStore);

  let query = $state('');
  let scope = $state<'all' | 'thread' | 'message' | 'project' | 'backlog_item' | 'job'>('all');
  let hits = $state<readonly SearchHit[]>([]);
  let serverCommands = $state<readonly PaletteCommand[]>([]);
  let loading = $state(false);
  let errorText = $state('');

  $effect(() => {
    if (!initialData) return;
    hits = initialData.hits;
    serverCommands = initialData.commands ?? [];
  });

  interface QuickCommand {
    readonly id: string;
    readonly label: string;
    readonly href: string;
    readonly shortcut: string;
  }

  let routeCommands = $derived<readonly QuickCommand[]>([
    { id: 'cmd-home', label: t('page.p02.title'), href: `${baseHref}/`, shortcut: 'G H' },
    { id: 'cmd-projects', label: t('page.p03.title'), href: `${baseHref}/projects`, shortcut: 'G P' },
    { id: 'cmd-new-thread', label: t('page.p06.title'), href: `${baseHref}/threads/new`, shortcut: 'N' },
    { id: 'cmd-inbox', label: t('page.p09.title'), href: `${baseHref}/inbox`, shortcut: 'G I' },
    { id: 'cmd-runs', label: t('page.p12.title'), href: `${baseHref}/runs`, shortcut: 'G R' },
    { id: 'cmd-daily', label: t('page.p25.title'), href: `${baseHref}/daily-log`, shortcut: 'G D' },
    { id: 'cmd-notif', label: t('page.p30.title'), href: `${baseHref}/notifications`, shortcut: 'G N' },
    { id: 'cmd-settings', label: t('page.p17.title'), href: `${baseHref}/settings`, shortcut: 'G S' }
  ]);

  let filteredCommands = $derived.by(() => {
    const q = query.trim().toLowerCase();
    const extra: QuickCommand[] = serverCommands.map((c) => ({
      id: c.id,
      label: c.titleKey,
      href: c.link.startsWith('/') ? `${baseHref}${c.link}` : c.link,
      shortcut: c.shortcut
    }));
    const all = [...routeCommands, ...extra];
    if (!q) return all;
    return all.filter((c) => c.label.toLowerCase().includes(q) || c.id.toLowerCase().includes(q));
  });

  let visibleHits = $derived.by(() => {
    const q = query.trim().toLowerCase();
    return hits.filter((h) => {
      if (scope !== 'all' && h.kind !== scope) return false;
      if (!q) return true;
      return (
        h.title.toLowerCase().includes(q) ||
        h.snippet.toLowerCase().includes(q) ||
        h.id.toLowerCase().includes(q)
      );
    });
  });

  function hitHref(h: SearchHit): string {
    if (h.kind === 'thread') return `${baseHref}/threads/${h.id}`;
    if (h.kind === 'message') return `${baseHref}/threads/${h.threadId || h.id}`;
    if (h.kind === 'project') return `${baseHref}/projects/${h.id}`;
    if (h.kind === 'backlog_item') return `${baseHref}/backlog/${h.id}`;
    if (h.kind === 'job') return `${baseHref}/runs`;
    return `${baseHref}/`;
  }

  async function runSearch(): Promise<void> {
    if (initialData && !api) return;
    loading = true;
    errorText = '';
    try {
      const scopes = scope === 'all' ? [] : [scope];
      if (api) {
        hits = await api.search(query.trim(), scopes);
      } else {
        const svc = auth.guildClient.service(SearchService);
        const resp = await svc.search(
          create(SearchRequestSchema, {
            query: query.trim(),
            scopes,
            limit: 40
          })
        );
        hits = resp.hits;
      }
    } catch (err) {
      errorText = parseGuildError(err).message;
    } finally {
      loading = false;
    }
  }

  onMount(() => {
    if (initialData) return;
    if (!api?.listCommands && !auth.current().session) return;
    void (async () => {
      try {
        if (api?.listCommands) {
          serverCommands = await api.listCommands();
        } else {
          const svc = auth.guildClient.service(SearchService);
          const resp = await svc.listCommands(create(ListCommandsRequestSchema, {}));
          serverCommands = resp.commands;
        }
      } catch {
        // Quick route commands still work offline.
      }
    })();
  });

  function handleLinkClick(ev: MouseEvent, target: string): void {
    if (onNavigate) {
      ev.preventDefault();
      onNavigate(target);
      onClose?.();
    } else if (onClose) {
      onClose();
    }
  }
</script>

<section class="gh-page" aria-labelledby="p16-title" data-testid="page-p16-search">
  <header class="gh-page-header">
    <div class="gh-page-title-group">
      <Icon name="search" size="lg" />
      <h1 id="p16-title" class="gh-page-title">{t('page.p16.title')}</h1>
    </div>

    {#if modalMode && onClose}
      <div class="gh-row">
        <span class="gh-meta">{t('search.shortcutHint')}</span>
        <button type="button" class="gh-btn gh-btn--sm" onclick={onClose}>
          {t('common.close')}
        </button>
      </div>
    {/if}
  </header>

  <form
    class="gh-card"
    onsubmit={(e) => {
      e.preventDefault();
      void runSearch();
    }}
  >
    <div class="gh-row">
      <input
        type="search"
        class="gh-input"
        placeholder={t('search.placeholder')}
        aria-label={t('search.placeholder')}
        bind:value={query}
        data-testid="search-query-input"
      />
      <button type="submit" class="gh-btn gh-btn--primary" disabled={loading}>
        {t('common.search')}
      </button>
    </div>

    <div class="gh-tabs" role="tablist">
      {#each [
        { id: 'all', label: copyOf(locale, 'searchScopeAll') },
        { id: 'thread', label: copyOf(locale, 'searchScopeThreads') },
        { id: 'message', label: copyOf(locale, 'searchScopeMessages') },
        { id: 'project', label: copyOf(locale, 'searchScopeProjects') },
        { id: 'backlog_item', label: copyOf(locale, 'searchScopeBacklog') },
        { id: 'job', label: copyOf(locale, 'searchScopeJobs') }
      ] as s (s.id)}
        <button
          type="button"
          role="tab"
          aria-selected={scope === s.id}
          class="gh-tab"
          class:gh-tab--active={scope === s.id}
          onclick={() => (scope = s.id as typeof scope)}
        >
          {s.label}
        </button>
      {/each}
    </div>
  </form>

  {#if errorText}
    <div class="gh-card gh-card--critical" role="alert">{errorText}</div>
  {/if}

  <!-- Quick commands -->
  <section class="gh-card" aria-labelledby="p16-commands-heading" data-testid="search-commands">
    <h2 id="p16-commands-heading" class="gh-section-heading">{copyOf(locale, 'quickCommands')}</h2>
    <div class="gh-grid gh-grid--2">
      {#each filteredCommands as cmd (cmd.id)}
        <a
          class="gh-cmd-row"
          href={cmd.href}
          onclick={(e) => handleLinkClick(e, cmd.href)}
          data-testid="palette-command"
        >
          <span>{cmd.label}</span>
          {#if cmd.shortcut}
            <kbd class="gh-chip gh-mono">{cmd.shortcut}</kbd>
          {/if}
        </a>
      {/each}
    </div>
  </section>

  <!-- Unified search results -->
  <section class="gh-card" aria-labelledby="p16-results-heading" data-testid="search-results">
    <h2 id="p16-results-heading" class="gh-section-heading">{copyOf(locale, 'searchResults')}</h2>
    {#if loading}
      <p class="gh-meta">{t('common.loading')}</p>
    {:else if visibleHits.length === 0}
      <div class="gh-empty">
        {query.trim() ? t('search.empty', { query: query.trim() }) : copyOf(locale, 'noData')}
      </div>
    {:else}
      <div class="gh-stack">
        {#each visibleHits as hit (hit.id)}
          {@const target = hitHref(hit)}
          <a
            class="gh-cmd-row"
            href={target}
            onclick={(e) => handleLinkClick(e, target)}
            data-testid="search-hit-row"
          >
            <div class="gh-stack">
              <div class="gh-row">
                <span class="gh-chip">{hit.kind}</span>
                <strong>{hit.title}</strong>
              </div>
              {#if hit.snippet}
                <span class="gh-meta">{hit.snippet}</span>
              {/if}
            </div>
          </a>
        {/each}
      </div>
    {/if}
  </section>
</section>

<style>
  .gh-cmd-row {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: var(--gh-space-s2);
    padding: var(--gh-space-s2) var(--gh-space-s3);
    border-radius: var(--gh-radius-button);
    border: 1px solid var(--gh-color-border-default);
    background: var(--gh-color-surface-secondary);
    color: var(--gh-color-text-primary);
    text-decoration: none;
  }

  .gh-cmd-row:hover {
    background: var(--gh-color-surface-hover);
    border-color: var(--gh-color-border-strong);
  }
</style>
