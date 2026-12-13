<script lang="ts">
  // P26 Stage archive — H5 read-only view (Level R) (Dev Plan §11.1, §14.1, §22 WP-301, WP-309, R40).
  // - Read-only archived & open stages with documents
  // - Snapshot SHA-256 verification status (tarball SHA-256 + archive Git commit)
  // - Git archive remote sync status (`last_push_at`, `lag_seconds`, or "No archive remote configured")
  // - P6 release notes read-only view
  // - Desktop continuation banner ("Continue in the desktop app" / "请在桌面端继续"); zero mutations

  import { create } from '@bufbuild/protobuf';
  import { onMount } from 'svelte';
  import {
    ArchiveService,
    ArchiveServiceGetSnapshotRequestSchema,
    ListStagesRequestSchema,
    StageState,
    type Stage,
    type StageSnapshot
  } from '$lib/gen/guildhall/v1/archive_pb';
  import { BriefService, GetReportRequestSchema, type Report } from '$lib/gen/guildhall/v1/brief_pb';
  import {
    ListProjectsRequestSchema,
    ProjectService,
    type Project
  } from '$lib/gen/guildhall/v1/project_pb';
  import {
    ArchiveLayout,
    ArchiveRemoteStatus,
    GetArchiveRemoteRequestSchema,
    type ArchiveRemote
  } from '$lib/gen/guildhall/v1/storage_pb';
  import { localeStore, tStore } from '$lib/l10n';
  import { parseGuildError } from '$lib/net';
  import { authStore, type AuthStore } from '$lib/state';
  import Icon from '$lib/components/Icon.svelte';
  import ReadOnlyDesktopBanner from './ReadOnlyDesktopBanner.svelte';
  import { p2p3CopyOf } from './copyP2P3';
  import { formatBinaryBytes, formatDateTime } from './format';
  import { formatArchiveLag, inspectSha256, parseReportMarkdown } from './p2p3Helpers';
  import './styles.css';

  export interface StageArchivePageData {
    readonly projectId: string;
    readonly projects?: readonly Project[];
    readonly stages: readonly Stage[];
    readonly snapshotsById?: Readonly<Record<string, StageSnapshot>>;
    readonly archiveRemote?: ArchiveRemote | null;
    readonly releaseNotes?: Report | null;
  }

  export interface StageArchivePageApi {
    listProjects?: () => Promise<readonly Project[]>;
    loadProjectArchive: (projectId: string) => Promise<{
      stages: readonly Stage[];
      snapshotsById: Readonly<Record<string, StageSnapshot>>;
      archiveRemote: ArchiveRemote | null;
      releaseNotes: Report | null;
    }>;
  }

  interface Props {
    projectId?: string;
    auth?: AuthStore;
    initialData?: StageArchivePageData;
    api?: StageArchivePageApi;
    baseHref?: string;
  }

  let { projectId = '', auth = authStore, initialData, api, baseHref = '' }: Props = $props();

  let authState = $derived($auth);
  let locale = $derived($localeStore);
  let t = $derived($tStore);
  let clock24h = $derived(authState.me?.clock24h ?? true);

  let selectedProjectId = $state('');
  let projects = $state<readonly Project[]>([]);
  let stages = $state<readonly Stage[]>([]);
  let snapshotsById = $state<Readonly<Record<string, StageSnapshot>>>({});
  let archiveRemote = $state<ArchiveRemote | null>(null);
  let releaseNotes = $state<Report | null>(null);
  let loading = $state(false);
  let errorText = $state('');

  $effect(() => {
    if (initialData) {
      selectedProjectId = initialData.projectId || projectId;
      projects = initialData.projects ?? [];
      stages = initialData.stages;
      snapshotsById = initialData.snapshotsById ?? {};
      archiveRemote = initialData.archiveRemote ?? null;
      releaseNotes = initialData.releaseNotes ?? null;
      return;
    }
    if (projectId) {
      selectedProjectId = projectId;
    }
  });

  function href(path: string): string {
    return `${baseHref}${path}`;
  }

  async function loadArchiveForProject(pid: string): Promise<void> {
    if (!pid) return;
    if (initialData && !api) return;
    loading = true;
    errorText = '';
    try {
      if (api) {
        const res = await api.loadProjectArchive(pid);
        stages = res.stages;
        snapshotsById = res.snapshotsById;
        archiveRemote = res.archiveRemote;
        releaseNotes = res.releaseNotes;
      } else {
        const arcSvc = auth.guildClient.service(ArchiveService);
        const briefSvc = auth.guildClient.service(BriefService);

        const [stagesRes, rnRes] = await Promise.allSettled([
          arcSvc.listStages(create(ListStagesRequestSchema, { projectId: pid })),
          briefSvc.getReport(
            create(GetReportRequestSchema, {
              kind: 'release_notes',
              scope: `project:${pid}`,
              date: ''
            })
          )
        ]);

        if (stagesRes.status === 'fulfilled') {
          stages = stagesRes.value.stages;
          const snapIds = stages.map((s) => s.snapshotId).filter((id) => Boolean(id));
          const snapEntries = await Promise.all(
            snapIds.map(async (sid) => {
              try {
                const resp = await arcSvc.getSnapshot(
                  create(ArchiveServiceGetSnapshotRequestSchema, { snapshotId: sid })
                );
                return resp.snapshot ? ([sid, resp.snapshot] as const) : null;
              } catch {
                return null;
              }
            })
          );
          snapshotsById = Object.fromEntries(
            snapEntries.filter((x): x is readonly [string, StageSnapshot] => x !== null)
          );
        } else {
          errorText = parseGuildError(stagesRes.reason).message;
        }

        if (rnRes.status === 'fulfilled') {
          releaseNotes = rnRes.value.report ?? null;
        } else {
          releaseNotes = null;
        }

        // Lazy-load AdminService for Git archive remote status so non-admin routes stay compact.
        try {
          const { AdminService } = await import('$lib/gen/guildhall/v1/admin_pb');
          const adminSvc = auth.guildClient.service(AdminService);
          const remRes = await adminSvc.getArchiveRemote(create(GetArchiveRemoteRequestSchema, {}));
          archiveRemote = remRes.remote ?? null;
        } catch {
          archiveRemote = null;
        }
      }
    } catch (err) {
      errorText = parseGuildError(err).message;
    } finally {
      loading = false;
    }
  }

  onMount(() => {
    if (initialData) return;
    void (async () => {
      if (!selectedProjectId) {
        try {
          if (api?.listProjects) {
            projects = await api.listProjects();
          } else {
            const projSvc = auth.guildClient.service(ProjectService);
            const resp = await projSvc.listProjects(create(ListProjectsRequestSchema, {}));
            projects = resp.projects;
          }
          if (projects.length > 0) {
            selectedProjectId = projects[0].id;
          }
        } catch {
          // Proceed cleanly if project list fails.
        }
      }
      if (selectedProjectId) {
        await loadArchiveForProject(selectedProjectId);
      }
    })();
  });

  function handleProjectChange(nextId: string): void {
    selectedProjectId = nextId;
    void loadArchiveForProject(nextId);
  }

  let remoteConfigured = $derived(
    Boolean(
      archiveRemote &&
        archiveRemote.url &&
        archiveRemote.status !== ArchiveRemoteStatus.UNCONFIGURED
    )
  );

  let projectPush = $derived(
    archiveRemote?.projects.find((p) => p.projectId === selectedProjectId) ?? null
  );

  let remoteLag = $derived(
    formatArchiveLag(archiveRemote?.lagSeconds, locale)
  );

  let parsedReleaseNotes = $derived(parseReportMarkdown(releaseNotes?.bodyMarkdown));

  let desktopUrl = $derived(
    selectedProjectId
      ? `guildhall://project/${encodeURIComponent(selectedProjectId)}/archive`
      : 'guildhall://archive'
  );
</script>

<section class="gh-page" aria-labelledby="p26-title" data-testid="page-p26-stage-archive">
  <header class="gh-page-header">
    <div class="gh-page-title-group">
      <Icon name="archive" size="lg" />
      <div>
        <h1 id="p26-title" class="gh-page-title">{t('archive.title')}</h1>
        <p class="gh-page-subtitle">{p2p3CopyOf(locale, 'archiveSubtitle')}</p>
      </div>
    </div>

    <div class="gh-row">
      <span class="gh-chip gh-chip--success">{p2p3CopyOf(locale, 'archiveRetainedForever')}</span>
      {#if selectedProjectId}
        <a class="gh-btn gh-btn--sm" href={href(`/projects/${selectedProjectId}`)}>
          {selectedProjectId}
        </a>
      {/if}
    </div>
  </header>

  <ReadOnlyDesktopBanner
    {desktopUrl}
    hint={p2p3CopyOf(locale, 'desktopEditHint')}
  />

  {#if !projectId && projects.length > 0}
    <div class="gh-card">
      <label class="gh-stack">
        <span class="gh-meta">{p2p3CopyOf(locale, 'archiveSelectProject')}</span>
        <select
          class="gh-select"
          value={selectedProjectId}
          onchange={(e) => handleProjectChange((e.currentTarget as HTMLSelectElement).value)}
          data-testid="archive-project-select"
        >
          {#each projects as p (p.id)}
            <option value={p.id}>{p.name} ({p.id})</option>
          {/each}
        </select>
      </label>
    </div>
  {/if}

  {#if errorText}
    <div class="gh-card gh-card--critical" role="alert">{errorText}</div>
  {/if}

  <!-- Git archive remote sync status (WP-189 & WP-301) -->
  <section
    class="gh-card {remoteConfigured ? '' : 'gh-card--warning'}"
    aria-labelledby="p26-remote-heading"
    data-testid="archive-remote-status"
  >
    <div class="gh-row gh-row--between">
      <h2 id="p26-remote-heading" class="gh-section-heading">
        <span class="gh-row">
          <Icon name="backup" size="sm" />
          <span>{p2p3CopyOf(locale, 'archiveRemoteTitle')}</span>
        </span>
      </h2>

      {#if !remoteConfigured}
        <span class="gh-chip gh-chip--warning" data-testid="archive-no-remote-badge">
          {p2p3CopyOf(locale, 'archiveNoRemoteConfigured')}
        </span>
      {:else if archiveRemote?.status === ArchiveRemoteStatus.FAILING}
        <span class="gh-chip gh-chip--critical">
          {p2p3CopyOf(locale, 'archiveRemoteStatusFailing')}
        </span>
      {:else if archiveRemote?.status === ArchiveRemoteStatus.OK}
        <span class="gh-chip gh-chip--success">
          {p2p3CopyOf(locale, 'archiveRemoteStatusOk')}
        </span>
      {:else}
        <span class="gh-chip">{p2p3CopyOf(locale, 'archiveRemoteStatusUntested')}</span>
      {/if}
    </div>

    {#if !remoteConfigured}
      <p class="gh-meta gh-arc-para" data-testid="archive-no-remote-text">
        {p2p3CopyOf(locale, 'archiveNoRemoteHint')}
      </p>
    {:else if archiveRemote}
      <div class="gh-grid gh-grid--auto">
        <div class="gh-card gh-card--tinted">
          <span class="gh-meta">URL</span>
          <strong class="gh-mono">{archiveRemote.url}</strong>
        </div>
        <div class="gh-card gh-card--tinted">
          <span class="gh-meta">{p2p3CopyOf(locale, 'archiveLayoutLabel')}</span>
          <strong>
            {archiveRemote.layout === ArchiveLayout.SINGLE_REPO
              ? p2p3CopyOf(locale, 'archiveLayoutSingleRepo')
              : p2p3CopyOf(locale, 'archiveLayoutPerProject')}
          </strong>
        </div>
        <div class="gh-card gh-card--tinted">
          <span class="gh-meta">{p2p3CopyOf(locale, 'archiveLastPush')}</span>
          <strong data-testid="archive-last-push">
            {archiveRemote.lastPushAt !== undefined && Number(archiveRemote.lastPushAt) > 0
              ? formatDateTime(archiveRemote.lastPushAt, locale, clock24h)
              : '—'}
          </strong>
        </div>
        <div class="gh-card gh-card--tinted">
          <span class="gh-meta">{p2p3CopyOf(locale, 'archiveLagLabel')}</span>
          <strong
            class={remoteLag.stale ? 'gh-chip gh-chip--warning' : ''}
            data-testid="archive-lag-value"
          >
            {archiveRemote.lagSeconds !== undefined && Number(archiveRemote.lagSeconds) === 0
              ? p2p3CopyOf(locale, 'archiveLagHealthy')
              : remoteLag.text}
          </strong>
        </div>
      </div>

      {#if projectPush}
        <div class="gh-row">
          {#if projectPush.lastPushedCommit}
            <span class="gh-chip gh-mono">
              {p2p3CopyOf(locale, 'archiveCommitLabel')}: {projectPush.lastPushedCommit.slice(0, 12)}
            </span>
          {/if}
          {#if projectPush.lastError}
            <span class="gh-chip gh-chip--critical">{projectPush.lastError}</span>
          {/if}
        </div>
      {/if}
    {/if}
  </section>

  <!-- Archived & open stages with SHA-256 snapshot verification -->
  <section class="gh-stack" aria-labelledby="p26-stages-heading">
    <h2 id="p26-stages-heading" class="gh-section-heading">
      {p2p3CopyOf(locale, 'archiveStagesTitle')} ({stages.length})
    </h2>

    {#if loading && stages.length === 0}
      <div class="gh-empty">{t('common.loading')}</div>
    {:else if stages.length === 0}
      <div class="gh-empty">{t('archive.empty')}</div>
    {:else}
      {#each stages as stg (`${stg.projectId}:${stg.stage}`)}
        {@const snap = stg.snapshotId ? snapshotsById[stg.snapshotId] : undefined}
        {@const shaInfo = inspectSha256(snap?.tar?.sha256)}
        {@const isClosed = stg.state === StageState.CLOSED}
        <article class="gh-card" data-testid="archive-stage-card">
          <div class="gh-row gh-row--between">
            <div class="gh-row">
              <strong>{stg.stage}</strong>
              <span class="gh-chip {isClosed ? 'gh-chip--success' : 'gh-chip--info'}">
                {isClosed
                  ? p2p3CopyOf(locale, 'archiveStageClosed')
                  : p2p3CopyOf(locale, 'archiveStageOpen')}
              </span>
            </div>
            {#if stg.closedAt !== undefined && Number(stg.closedAt) > 0}
              <span class="gh-meta">{formatDateTime(stg.closedAt, locale, clock24h)}</span>
            {/if}
          </div>

          <!-- Snapshot SHA-256 verification status -->
          <div class="gh-arc-box" data-testid="snapshot-sha256-status">
            <div class="gh-row gh-row--between">
              <strong class="gh-meta">{p2p3CopyOf(locale, 'archiveSnapshotTitle')}</strong>
              {#if shaInfo.valid}
                <span class="gh-chip gh-chip--success" data-testid="snapshot-sha256-verified">
                  {p2p3CopyOf(locale, 'archiveSha256Verified')}
                </span>
              {:else}
                <span class="gh-chip">{p2p3CopyOf(locale, 'archiveSha256Pending')}</span>
              {/if}
            </div>
            {#if snap}
              <div class="gh-row">
                <span class="gh-meta gh-mono">{snap.id}</span>
                {#if shaInfo.short}
                  <span class="gh-chip gh-mono" title={shaInfo.full}>sha256:{shaInfo.short}</span>
                {/if}
                {#if snap.tar?.sizeBytes}
                  <span class="gh-meta">{formatBinaryBytes(snap.tar.sizeBytes)}</span>
                {/if}
                {#if snap.archiveCommit}
                  <span class="gh-chip gh-mono">
                    {p2p3CopyOf(locale, 'archiveCommitLabel')}: {snap.archiveCommit.slice(0, 10)}
                  </span>
                {/if}
              </div>
            {/if}
          </div>

          <!-- Stage documents -->
          <div class="gh-stack">
            <strong class="gh-meta">{p2p3CopyOf(locale, 'archiveDocumentsTitle')}</strong>
            {#if stg.documents.length === 0}
              <p class="gh-meta gh-arc-para">{p2p3CopyOf(locale, 'archiveNoDocuments')}</p>
            {:else}
              {#each stg.documents as doc (doc.id)}
                {@const docSha = inspectSha256(doc.blob?.sha256)}
                <div class="gh-row gh-row--between gh-arc-doc-row" data-testid="archive-doc-row">
                  <div class="gh-row">
                    <strong>{doc.name}</strong>
                    {#if doc.required}
                      <span class="gh-chip">{p2p3CopyOf(locale, 'archiveRequiredBadge')}</span>
                    {/if}
                    {#if doc.waivedBy}
                      <span class="gh-chip gh-chip--warning">
                        {p2p3CopyOf(locale, 'archiveWaivedBadge')}
                        {#if doc.waiveReason}· {doc.waiveReason}{/if}
                      </span>
                    {:else if doc.blob?.sha256}
                      <span class="gh-chip gh-chip--success">
                        {p2p3CopyOf(locale, 'archiveUploadedBadge')}
                      </span>
                    {:else}
                      <span class="gh-chip">{p2p3CopyOf(locale, 'archiveMissingBadge')}</span>
                    {/if}
                  </div>
                  {#if docSha.short}
                    <span class="gh-meta gh-mono">
                      {docSha.short} · {formatBinaryBytes(doc.blob?.sizeBytes)}
                    </span>
                  {/if}
                </div>
              {/each}
            {/if}
          </div>
        </article>
      {/each}
    {/if}
  </section>

  <!-- P6 Release notes read-only view -->
  <section class="gh-card" aria-labelledby="p26-rn-heading" data-testid="archive-release-notes">
    <div class="gh-row gh-row--between">
      <h2 id="p26-rn-heading" class="gh-section-heading">
        {p2p3CopyOf(locale, 'archiveReleaseNotesTitle')}
      </h2>
      {#if releaseNotes?.date}
        <span class="gh-chip">{releaseNotes.date}</span>
      {/if}
    </div>
    <p class="gh-meta gh-arc-para">{p2p3CopyOf(locale, 'archiveReleaseNotesReadOnly')}</p>

    {#if !releaseNotes || !releaseNotes.bodyMarkdown}
      <div class="gh-empty">{p2p3CopyOf(locale, 'archiveReleaseNotesEmpty')}</div>
    {:else}
      <div class="gh-arc-box" data-testid="archive-release-notes-body">
        {#if parsedReleaseNotes.title}
          <strong>{parsedReleaseNotes.title}</strong>
        {/if}
        {#each parsedReleaseNotes.intro as para, pi (pi)}
          <p class="gh-arc-para">{para}</p>
        {/each}
        {#each parsedReleaseNotes.sections as sec, si (si)}
          <div class="gh-stack">
            {#if sec.heading}
              <strong class="gh-meta">{sec.heading}</strong>
            {/if}
            {#each sec.paragraphs as p, pi (pi)}
              <p class="gh-arc-para">{p}</p>
            {/each}
            {#if sec.bullets.length > 0}
              <ul class="gh-arc-list">
                {#each sec.bullets as b, bi (bi)}
                  <li>{b}</li>
                {/each}
              </ul>
            {/if}
          </div>
        {/each}
      </div>
    {/if}
  </section>
</section>

<style>
  .gh-arc-para {
    margin: 0;
  }

  .gh-arc-box {
    padding: var(--gh-space-s3);
    border-radius: var(--gh-radius-button);
    border: 1px solid var(--gh-color-border-default);
    background: var(--gh-color-surface-secondary);
    display: flex;
    flex-direction: column;
    gap: var(--gh-space-s2);
  }

  .gh-arc-doc-row {
    padding: var(--gh-space-s2) var(--gh-space-s3);
    border-radius: var(--gh-radius-button);
    border: 1px solid var(--gh-color-border-default);
    background: var(--gh-color-surface-primary);
  }

  .gh-arc-list {
    margin: 0;
    padding-left: var(--gh-space-s5);
    display: flex;
    flex-direction: column;
    gap: var(--gh-space-s1);
    font-size: var(--gh-type-body-compact-size);
    line-height: var(--gh-type-body-compact-line-height);
  }
</style>
