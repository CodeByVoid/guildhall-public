<script lang="ts">
  // V6 full-screen privacy notice acknowledgement gate (Dev Plan §2.2 step 8, §7.16, R38).
  // - Covers the entire app before Home when `acked_version < current_version`
  // - Exactly ONE action button ("I have read this") — no close, no decline (Q17 / R38)
  // - Supports toggling the notice text between English and zh-Hans

  import type { GetPrivacyNoticeResponse } from '$lib/gen/guildhall/v1/privacy_pb';
  import { formatShortDate, localeStore, tStore, type Locale } from '$lib/l10n';
  import type { GuildError } from '$lib/net';
  import Icon from './Icon.svelte';

  interface Props {
    noticeResponse: GetPrivacyNoticeResponse | null;
    loading?: boolean;
    submitting?: boolean;
    error?: GuildError | null;
    promptRetentionDays?: number;
    onAck: () => void | Promise<void>;
    onRetry: () => void | Promise<void>;
  }

  let {
    noticeResponse,
    loading = false,
    submitting = false,
    error = null,
    promptRetentionDays = 180,
    onAck,
    onRetry
  }: Props = $props();

  let locale = $derived($localeStore);
  let t = $derived($tStore);
  let showOtherLanguage = $state(false);

  let noticeLocale: Locale = $derived(
    showOtherLanguage ? (locale === 'en' ? 'zh-Hans' : 'en') : locale
  );

  let notice = $derived(noticeResponse?.notice ?? null);
  let noticeBody = $derived.by(() => {
    if (!notice) return '';
    return noticeLocale === 'zh-Hans'
      ? notice.textZh || notice.textEn
      : notice.textEn || notice.textZh;
  });
  let publishedDate = $derived(
    notice && Number(notice.publishedAt) > 0
      ? formatShortDate(Number(notice.publishedAt), locale)
      : ''
  );
  let contactAdmin = $derived(noticeResponse?.contactAdminName || 'Admin');
</script>

<div
  class="gh-privacy-gate"
  role="dialog"
  aria-modal="true"
  aria-labelledby="gh-privacy-gate-title"
>
  <div class="gh-privacy-gate__panel">
    <header class="gh-privacy-gate__header">
      <div class="gh-privacy-gate__brand">
        <Icon name="privacy" size="lg" />
        <h1 id="gh-privacy-gate-title" class="gh-privacy-gate__title">
          {t('privacy.notice.title')}
        </h1>
      </div>
      {#if notice}
        <div class="gh-privacy-gate__meta">
          <span>{t('privacy.notice.version', { n: notice.version, date: publishedDate })}</span>
          <button
            type="button"
            class="gh-privacy-gate__lang-toggle"
            onclick={() => (showOtherLanguage = !showOtherLanguage)}
          >
            {t('privacy.notice.otherLanguage')}
          </button>
        </div>
      {/if}
    </header>

    {#if loading && !notice}
      <div class="gh-privacy-gate__state" role="status">
        <p>{t('privacy.notice.loading')}</p>
      </div>
    {:else if error && !notice}
      <div class="gh-privacy-gate__state gh-privacy-gate__state--error" role="alert">
        <p>{t('privacy.notice.loadError')}</p>
        <button type="button" class="gh-privacy-gate__retry" onclick={onRetry}>
          {t('common.retry')}
        </button>
      </div>
    {:else}
      <div class="gh-privacy-gate__content">
        {#if noticeBody}
          <div class="gh-privacy-gate__body">
            {#each noticeBody.split('\n\n') as paragraph, i (i)}
              <p>{paragraph}</p>
            {/each}
          </div>
        {/if}

        <section class="gh-privacy-gate__card">
          <h2>{t('privacy.notice.recorded')}</h2>
          <ul>
            <li>{t('privacy.notice.item.activeTime')}</li>
            <li>{t('privacy.notice.item.prompts', { days: promptRetentionDays })}</li>
            <li>{t('privacy.notice.item.crash')}</li>
          </ul>
        </section>

        <section class="gh-privacy-gate__card gh-privacy-gate__card--never">
          <h2>{t('privacy.notice.never')}</h2>
          <p>{t('privacy.notice.never.list')}</p>
        </section>

        <p class="gh-privacy-gate__contact">
          {t('privacy.notice.contact', { admin: contactAdmin })}
        </p>

        {#if error}
          <p class="gh-privacy-gate__ack-error" role="alert">
            {t('privacy.notice.notSaved')}
          </p>
        {/if}
      </div>

      <footer class="gh-privacy-gate__footer">
        <button
          type="button"
          class="gh-privacy-gate__ack"
          disabled={submitting}
          onclick={onAck}
        >
          {submitting ? t('common.loading') : t('privacy.notice.ack')}
        </button>
      </footer>
    {/if}
  </div>
</div>

<style>
  .gh-privacy-gate {
    position: fixed;
    inset: 0;
    z-index: 100;
    display: flex;
    align-items: center;
    justify-content: center;
    padding: var(--gh-space-s4);
    background: var(--gh-color-surface-canvas);
    overflow-y: auto;
  }

  .gh-privacy-gate__panel {
    width: 100%;
    max-width: 640px;
    background: var(--gh-color-surface-elevated);
    border: 1px solid var(--gh-color-border-default);
    border-radius: var(--gh-radius-modal);
    box-shadow: var(--gh-shadow-lg);
    padding: var(--gh-space-s6);
    display: flex;
    flex-direction: column;
    gap: var(--gh-space-s4);
    color: var(--gh-color-text-primary);
  }

  .gh-privacy-gate__header {
    display: flex;
    flex-direction: column;
    gap: var(--gh-space-s2);
  }

  .gh-privacy-gate__brand {
    display: flex;
    align-items: center;
    gap: var(--gh-space-s3);
    color: var(--gh-color-brand-primary);
  }

  .gh-privacy-gate__title {
    margin: 0;
    color: var(--gh-color-text-primary);
    font-size: var(--gh-type-title-large-size);
    line-height: var(--gh-type-title-large-line-height);
    font-weight: var(--gh-type-title-large-weight);
  }

  .gh-privacy-gate__meta {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    justify-content: space-between;
    gap: var(--gh-space-s2);
    font-size: var(--gh-type-caption-size);
    line-height: var(--gh-type-caption-line-height);
    color: var(--gh-color-text-secondary);
  }

  .gh-privacy-gate__lang-toggle {
    background: transparent;
    border: none;
    padding: 0;
    color: var(--gh-color-brand-primary);
    font-size: var(--gh-type-label-size);
    font-weight: var(--gh-font-weight-medium);
    cursor: pointer;
    text-decoration: underline;
  }

  .gh-privacy-gate__content {
    display: flex;
    flex-direction: column;
    gap: var(--gh-space-s4);
  }

  .gh-privacy-gate__body p {
    margin: 0 0 var(--gh-space-s2);
    font-size: var(--gh-type-body-size);
    line-height: var(--gh-type-body-line-height);
    color: var(--gh-color-text-primary);
  }

  .gh-privacy-gate__card {
    background: var(--gh-color-surface-secondary);
    border: 1px solid var(--gh-color-border-default);
    border-radius: var(--gh-radius-card);
    padding: var(--gh-space-s4);
  }

  .gh-privacy-gate__card h2 {
    margin: 0 0 var(--gh-space-s2);
    font-size: var(--gh-type-headline-size);
    line-height: var(--gh-type-headline-line-height);
    font-weight: var(--gh-type-headline-weight);
  }

  .gh-privacy-gate__card ul {
    margin: 0;
    padding-left: var(--gh-space-s5);
    display: flex;
    flex-direction: column;
    gap: var(--gh-space-s2);
    font-size: var(--gh-type-body-compact-size);
    line-height: var(--gh-type-body-compact-line-height);
  }

  .gh-privacy-gate__card p {
    margin: 0;
    font-size: var(--gh-type-body-compact-size);
    line-height: var(--gh-type-body-compact-line-height);
  }

  .gh-privacy-gate__contact {
    margin: 0;
    font-size: var(--gh-type-caption-size);
    color: var(--gh-color-text-secondary);
  }

  .gh-privacy-gate__ack-error {
    margin: 0;
    padding: var(--gh-space-s2) var(--gh-space-s3);
    border-radius: var(--gh-radius-card);
    border: 1px solid var(--gh-color-status-critical-border);
    background: var(--gh-color-status-critical-tint);
    color: var(--gh-color-status-critical);
    font-size: var(--gh-type-body-compact-size);
  }

  .gh-privacy-gate__state {
    padding: var(--gh-space-s6);
    text-align: center;
    color: var(--gh-color-text-secondary);
  }

  .gh-privacy-gate__state--error {
    color: var(--gh-color-status-critical);
  }

  .gh-privacy-gate__retry {
    margin-top: var(--gh-space-s3);
    padding: var(--gh-space-s2) var(--gh-space-s4);
    border-radius: var(--gh-radius-button);
    border: 1px solid var(--gh-color-border-strong);
    background: var(--gh-color-surface-primary);
    color: var(--gh-color-text-primary);
    font-size: var(--gh-type-label-size);
    cursor: pointer;
  }

  .gh-privacy-gate__footer {
    display: flex;
    justify-content: flex-end;
    padding-top: var(--gh-space-s2);
  }

  .gh-privacy-gate__ack {
    width: 100%;
    padding: var(--gh-space-s3) var(--gh-space-s5);
    border: none;
    border-radius: var(--gh-radius-button);
    background: var(--gh-color-brand-primary);
    color: var(--gh-color-brand-on-primary);
    font-size: var(--gh-type-headline-size);
    line-height: var(--gh-type-headline-line-height);
    font-weight: var(--gh-font-weight-semibold);
    cursor: pointer;
  }

  .gh-privacy-gate__ack:hover:not(:disabled) {
    background: var(--gh-color-brand-primary-hover);
  }

  .gh-privacy-gate__ack:disabled {
    opacity: 0.65;
    cursor: wait;
  }
</style>
