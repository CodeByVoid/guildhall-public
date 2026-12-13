<script lang="ts">
  // Permanent V6 "What is recorded / never recorded" card (R38, WP-185, WP-220, WP-222).
  // Shown permanently on P24 Usage ledger (and P17 Settings); replaces the removed v5 Q17 banner.
  // Strictly uses generated `--gh-*` design tokens and bilingual `en` / `zh-Hans` catalog keys.

  import type { GetPrivacyNoticeResponse } from '$lib/gen/guildhall/v1/privacy_pb';
  import { formatShortDate, localeStore, tStore, type Locale } from '$lib/l10n';
  import Icon from '$lib/components/Icon.svelte';
  import { copyOf } from './copy';
  import './styles.css';

  interface Props {
    privacyNotice?: GetPrivacyNoticeResponse | null;
    promptRetentionDays?: number;
  }

  let { privacyNotice = null, promptRetentionDays = 180 }: Props = $props();

  let locale = $derived($localeStore);
  let t = $derived($tStore);

  let showFullNotice = $state(false);
  let showOtherNoticeLang = $state(false);

  let noticeLocale: Locale = $derived(
    showOtherNoticeLang ? (locale === 'en' ? 'zh-Hans' : 'en') : locale
  );
  let noticeBody = $derived.by(() => {
    const n = privacyNotice?.notice;
    if (!n) return '';
    return noticeLocale === 'zh-Hans' ? n.textZh || n.textEn : n.textEn || n.textZh;
  });
</script>

<article class="gh-card gh-card--tinted" data-testid="what-is-recorded-card">
  <div class="gh-row gh-row--between">
    <div class="gh-row">
      <Icon name="privacy" size="sm" />
      <strong data-testid="what-is-recorded-title">{t('privacy.card.title')}</strong>
    </div>
    {#if privacyNotice?.notice}
      {#if privacyNotice.ackedAt !== undefined && Number(privacyNotice.ackedAt) > 0}
        <span class="gh-chip gh-chip--success" data-testid="privacy-card-acked-badge">
          {t('privacy.card.readOn', {
            version: privacyNotice.notice.version,
            date: formatShortDate(Number(privacyNotice.ackedAt), locale)
          })}
        </span>
      {:else}
        <span class="gh-chip gh-chip--warning">{copyOf(locale, 'privacyNotYetAcked')}</span>
      {/if}
    {/if}
  </div>

  <div class="gh-stack">
    <strong class="gh-meta">{t('privacy.notice.recorded')}</strong>
    <ul class="gh-recorded-list">
      <li>{t('privacy.notice.item.activeTime')}</li>
      <li>{t('privacy.notice.item.prompts', { days: promptRetentionDays })}</li>
      <li>{t('privacy.notice.item.crash')}</li>
    </ul>
    <strong class="gh-meta">{t('privacy.notice.never')}</strong>
    <p class="gh-meta gh-recorded-never">{t('privacy.notice.never.list')}</p>
  </div>

  {#if privacyNotice?.notice}
    <div class="gh-row">
      <button
        type="button"
        class="gh-btn gh-btn--sm"
        onclick={() => (showFullNotice = !showFullNotice)}
        data-testid="what-is-recorded-toggle-notice"
      >
        {showFullNotice ? copyOf(locale, 'privacyNoticeHide') : copyOf(locale, 'privacyNoticeView')}
      </button>
      {#if showFullNotice}
        <button
          type="button"
          class="gh-btn gh-btn--ghost gh-btn--sm"
          onclick={() => (showOtherNoticeLang = !showOtherNoticeLang)}
        >
          {t('privacy.notice.otherLanguage')}
        </button>
      {/if}
    </div>

    {#if showFullNotice && noticeBody}
      <div class="gh-card" data-testid="what-is-recorded-full-body">
        <p class="gh-meta">
          {t('privacy.notice.version', {
            n: privacyNotice.notice.version,
            date: formatShortDate(Number(privacyNotice.notice.publishedAt), locale)
          })}
        </p>
        <p class="gh-recorded-body">{noticeBody}</p>
      </div>
    {/if}
  {/if}
</article>

<style>
  .gh-recorded-list {
    margin: 0;
    padding-left: var(--gh-space-s5);
    display: flex;
    flex-direction: column;
    gap: var(--gh-space-s1);
    font-size: var(--gh-type-body-compact-size);
    line-height: var(--gh-type-body-compact-line-height);
  }

  .gh-recorded-never,
  .gh-recorded-body {
    margin: 0;
  }
</style>
