<script lang="ts">
  // P06 New thread (Dev Plan §11.1, §14.1, R50, D2 private thread rules).
  // Project picker, title, initial message, Shared vs Private visibility with mandatory
  // bilingual private-thread notice when Private is selected, nullable Unlimited budget field.

  import { create } from '@bufbuild/protobuf';
  import { onMount } from 'svelte';
  import {
    ListProjectsRequestSchema,
    ProjectService,
    type Project
  } from '$lib/gen/guildhall/v1/project_pb';
  import {
    CreateThreadRequestSchema,
    MessageMode,
    SendMessageRequestSchema,
    ThreadService,
    ThreadVisibility,
    type Thread
  } from '$lib/gen/guildhall/v1/thread_pb';
  import { localeStore, tStore } from '$lib/l10n';
  import { createIdempotencyKey, parseGuildError } from '$lib/net';
  import { authStore, type AuthStore } from '$lib/state';
  import Icon from '$lib/components/Icon.svelte';
  import { copyOf } from './copy';
  import { formatBudgetCap } from './format';
  import './styles.css';

  export interface NewThreadSubmitPayload {
    readonly projectId?: string;
    readonly visibility: ThreadVisibility;
    readonly title: string;
    readonly initialMessage: string;
    readonly backendOverride: string;
    readonly budgetCapMicro: bigint | null;
  }

  export interface NewThreadApi {
    listProjects?: () => Promise<readonly Project[]>;
    createThread?: (payload: NewThreadSubmitPayload) => Promise<Thread>;
  }

  interface Props {
    initialProjectId?: string;
    initialTitle?: string;
    projects?: readonly Project[];
    auth?: AuthStore;
    api?: NewThreadApi;
    onCreated?: (thread: Thread) => void;
    baseHref?: string;
  }

  let {
    initialProjectId = '',
    initialTitle = '',
    projects: initialProjects,
    auth = authStore,
    api,
    onCreated,
    baseHref = ''
  }: Props = $props();

  let locale = $derived($localeStore);
  let t = $derived($tStore);

  let projects = $state<readonly Project[]>([]);
  let projectId = $state('');
  let title = $state('');
  let initialMessage = $state('');
  let visibility = $state<ThreadVisibility>(ThreadVisibility.SHARED);
  let backendOverride = $state('');
  let budgetInput = $state(''); // Empty = null = Unlimited (R50)
  let submitting = $state(false);
  let errorText = $state('');

  $effect(() => {
    if (initialProjects) {
      projects = initialProjects;
      if (!projectId && initialProjectId) {
        projectId = initialProjectId;
      } else if (!projectId && initialProjects.length > 0 && visibility === ThreadVisibility.SHARED) {
        projectId = initialProjects[0].id;
      }
    }
  });

  $effect(() => {
    if (initialProjectId && !projectId) projectId = initialProjectId;
    if (initialTitle && !title) title = initialTitle;
  });

  let parsedBudgetMicro = $derived.by((): bigint | null => {
    const trimmed = budgetInput.trim();
    if (!trimmed) return null;
    const n = Number(trimmed);
    if (!Number.isFinite(n) || n <= 0) return null;
    return BigInt(Math.round(n * 1_000_000));
  });

  onMount(() => {
    if (initialProjects) return;
    void (async () => {
      try {
        if (api?.listProjects) {
          projects = await api.listProjects();
        } else {
          const projSvc = auth.guildClient.service(ProjectService);
          const resp = await projSvc.listProjects(create(ListProjectsRequestSchema, {}));
          projects = resp.projects;
        }
        if (!projectId && projects.length > 0) {
          projectId = initialProjectId || projects[0].id;
        }
      } catch (err) {
        errorText = parseGuildError(err).message;
      }
    })();
  });

  async function handleSubmit(ev: SubmitEvent): Promise<void> {
    ev.preventDefault();
    errorText = '';

    const cleanTitle = title.trim();
    const cleanMsg = initialMessage.trim();
    if (!cleanTitle && !cleanMsg) {
      errorText = copyOf(locale, 'validationTitleOrMsg');
      return;
    }
    if (visibility === ThreadVisibility.SHARED && !projectId) {
      errorText = copyOf(locale, 'validationSharedProject');
      return;
    }

    const payload: NewThreadSubmitPayload = {
      projectId: projectId || undefined,
      visibility,
      title: cleanTitle || cleanMsg.slice(0, 80),
      initialMessage: cleanMsg,
      backendOverride,
      budgetCapMicro: parsedBudgetMicro
    };

    submitting = true;
    try {
      let created: Thread | undefined;
      if (api?.createThread) {
        created = await api.createThread(payload);
      } else {
        const threadSvc = auth.guildClient.service(ThreadService);
        const resp = await threadSvc.createThread(
          create(CreateThreadRequestSchema, {
            idempotencyKey: createIdempotencyKey(),
            projectId: payload.projectId,
            visibility: payload.visibility,
            title: payload.title,
            backendOverride: payload.backendOverride,
            firstMessage: cleanMsg
              ? create(SendMessageRequestSchema, {
                  thread: '',
                  clientMsgId: createIdempotencyKey(),
                  text: cleanMsg,
                  mode: MessageMode.QUEUE
                })
              : undefined
          })
        );
        created = resp.thread;
      }

      if (created) {
        if (onCreated) {
          onCreated(created);
        } else if (typeof window !== 'undefined') {
          window.location.assign(`${baseHref}/threads/${created.id}`);
        }
      }
    } catch (err) {
      errorText = parseGuildError(err).message;
    } finally {
      submitting = false;
    }
  }
</script>

<section class="gh-page" aria-labelledby="p06-title" data-testid="page-p06-new-thread">
  <header class="gh-page-header">
    <div class="gh-page-title-group">
      <Icon name="thread" size="lg" />
      <div>
        <h1 id="p06-title" class="gh-page-title">{t('thread.new.title')}</h1>
        <p class="gh-page-subtitle">{t('page.p06.title')}</p>
      </div>
    </div>
  </header>

  <form class="gh-card" onsubmit={handleSubmit} data-testid="new-thread-form">
    {#if errorText}
      <div class="gh-card gh-card--critical" role="alert">{errorText}</div>
    {/if}

    <!-- Visibility choice: Shared vs Private -->
    <fieldset class="gh-fieldset">
      <legend class="gh-field-label">{t('thread.new.visibility')}</legend>
      <div class="gh-grid gh-grid--2">
        <label
          class="gh-vis-option"
          class:gh-vis-option--selected={visibility === ThreadVisibility.SHARED}
          data-testid="visibility-shared-option"
        >
          <input
            type="radio"
            name="visibility"
            checked={visibility === ThreadVisibility.SHARED}
            onchange={() => (visibility = ThreadVisibility.SHARED)}
          />
          <div class="gh-stack">
            <strong>{t('thread.visibility.shared')}</strong>
            <span class="gh-meta">{copyOf(locale, 'sharedDescription')}</span>
          </div>
        </label>

        <label
          class="gh-vis-option"
          class:gh-vis-option--selected={visibility === ThreadVisibility.PRIVATE}
          data-testid="visibility-private-option"
        >
          <input
            type="radio"
            name="visibility"
            checked={visibility === ThreadVisibility.PRIVATE}
            onchange={() => (visibility = ThreadVisibility.PRIVATE)}
          />
          <div class="gh-stack">
            <span class="gh-row">
              <Icon name="lock" size="sm" />
              <strong>{t('thread.visibility.private')}</strong>
            </span>
            <span class="gh-meta">{copyOf(locale, 'privateDescription')}</span>
          </div>
        </label>
      </div>
    </fieldset>

    <!-- Mandatory bilingual private-thread notice when Private is selected (D2) -->
    {#if visibility === ThreadVisibility.PRIVATE}
      <aside class="gh-card gh-card--ai" role="note" data-testid="private-thread-notice">
        <div class="gh-row">
          <Icon name="lock" size="sm" />
          <strong>{copyOf(locale, 'privateNoticeBannerTitle')}</strong>
        </div>
        <p class="gh-notice-copy">{t('thread.visibility.privateNote')}</p>
        <p class="gh-meta">{copyOf(locale, 'privateNoticeBannerBody')}</p>
      </aside>
    {/if}

    <!-- Project picker -->
    <div class="gh-field">
      <label class="gh-field-label" for="p06-project">{t('thread.new.project')}</label>
      <select
        id="p06-project"
        class="gh-select"
        bind:value={projectId}
        data-testid="new-thread-project"
      >
        {#if visibility === ThreadVisibility.PRIVATE}
          <option value="">{copyOf(locale, 'projectScratchOption')}</option>
        {/if}
        {#each projects as p (p.id)}
          <option value={p.id}>{p.name}</option>
        {/each}
      </select>
    </div>

    <!-- Title -->
    <div class="gh-field">
      <label class="gh-field-label" for="p06-thread-title">{copyOf(locale, 'threadTitleLabel')}</label>
      <input
        id="p06-thread-title"
        type="text"
        class="gh-input"
        placeholder={copyOf(locale, 'threadTitlePlaceholder')}
        bind:value={title}
        data-testid="new-thread-title"
      />
    </div>

    <!-- Executor backend -->
    <div class="gh-field">
      <label class="gh-field-label" for="p06-backend">{t('thread.new.backend')}</label>
      <select id="p06-backend" class="gh-select" bind:value={backendOverride}>
        <option value="">Hermes (default)</option>
        <option value="claude_code">Claude Code</option>
        <option value="codex">Codex</option>
        <option value="acp">ACP</option>
      </select>
    </div>

    <!-- Initial message -->
    <div class="gh-field">
      <label class="gh-field-label" for="p06-message">{copyOf(locale, 'initialMessageLabel')}</label>
      <textarea
        id="p06-message"
        class="gh-textarea"
        rows="4"
        placeholder={copyOf(locale, 'initialMessagePlaceholder')}
        bind:value={initialMessage}
        data-testid="new-thread-message"
      ></textarea>
    </div>

    <!-- Nullable Unlimited budget field (R50: default null = Unlimited) -->
    <div class="gh-field">
      <label class="gh-field-label" for="p06-budget">
        {copyOf(locale, 'budgetCapLabel')}
        <span class="gh-chip" data-testid="new-thread-budget-display">
          {formatBudgetCap(parsedBudgetMicro, locale)}
        </span>
      </label>
      <input
        id="p06-budget"
        type="number"
        min="0"
        step="0.5"
        class="gh-input"
        placeholder={t('budget.unlimited')}
        bind:value={budgetInput}
        data-testid="new-thread-budget-input"
      />
      <span class="gh-meta">{copyOf(locale, 'budgetCapHint')}</span>
    </div>

    <div class="gh-row gh-row--between">
      <a class="gh-btn" href={`${baseHref}/`}>{t('common.cancel')}</a>
      <button
        type="submit"
        class="gh-btn gh-btn--primary"
        disabled={submitting}
        data-testid="new-thread-submit"
      >
        {submitting ? t('common.loading') : t('thread.new.create')}
      </button>
    </div>
  </form>
</section>

<style>
  .gh-fieldset {
    border: none;
    padding: 0;
    margin: 0;
    display: flex;
    flex-direction: column;
    gap: var(--gh-space-s2);
  }

  .gh-field {
    display: flex;
    flex-direction: column;
    gap: var(--gh-space-s1);
  }

  .gh-field-label {
    display: flex;
    align-items: center;
    gap: var(--gh-space-s2);
    font-size: var(--gh-type-label-size);
    line-height: var(--gh-type-label-line-height);
    font-weight: var(--gh-font-weight-semibold);
    color: var(--gh-color-text-primary);
  }

  .gh-vis-option {
    display: flex;
    align-items: flex-start;
    gap: var(--gh-space-s2);
    padding: var(--gh-space-s3);
    border-radius: var(--gh-radius-card);
    border: 1px solid var(--gh-color-border-default);
    background: var(--gh-color-surface-secondary);
    cursor: pointer;
  }

  .gh-vis-option--selected {
    border-color: var(--gh-color-brand-primary);
    background: var(--gh-color-brand-primary-tint);
  }

  .gh-notice-copy {
    margin: 0;
    font-size: var(--gh-type-body-compact-size);
    font-weight: var(--gh-font-weight-medium);
    color: var(--gh-color-text-primary);
  }
</style>
