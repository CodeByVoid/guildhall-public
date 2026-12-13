<script lang="ts">
  // P01 Sign in with Feishu (Dev Plan §2.2, §7.16, §11.1, §14.1, R38).
  // Supports:
  //   - Inside Feishu H5 webview via JSSDK (`window.h5sdk` / `window.tt`)
  //   - Standard browser PKCE OAuth redirect flow
  //   - Loopback dev FakeHub sign-in helper (`tools/fakehub` `/dev/info`)
  //   - Full-screen V6 Privacy Notice Gate when `privacy_ack_required`

  import { tStore } from '$lib/l10n';
  import type { GuildError } from '$lib/net';
  import { authStore, type AuthStore } from '$lib/state';
  import Icon from './Icon.svelte';
  import PrivacyNoticeGate from './PrivacyNoticeGate.svelte';

  interface Props {
    store?: AuthStore;
    showDevFakeHub?: boolean;
  }

  let { store = authStore, showDevFakeHub = true }: Props = $props();

  let auth = $derived($store);
  let t = $derived($tStore);

  let hubOriginInput = $state('');
  let fakeHubAccount = $state('owner');
  let devPanelOpen = $state(false);

  let isBusy = $derived(auth.status === 'authenticating');
  let useFeishuSdk = $derived(
    auth.feishuEnv.isFeishuWebview &&
      (auth.feishuEnv.hasRequestAccess || auth.feishuEnv.hasRequestAuthCode)
  );

  function errorMessageFor(err: GuildError | null): string {
    if (!err) return '';
    switch (err.reason) {
      case 'not_provisioned':
        return t('signin.notProvisioned');
      case 'member_deactivated':
        return t('signin.deactivated');
      case 'device_revoked':
      case 'token_expired':
        return t('signin.sessionExpired');
      case 'hub_recovering':
        return t('error.hubRecovering');
      case 'client_too_old':
        return t('error.clientTooOld');
      case 'internal':
        return err.correlationId
          ? t('error.internal', { id: err.correlationId })
          : t('error.generic');
      default:
        return err.message || t('error.generic');
    }
  }

  async function handlePrimarySignIn(): Promise<void> {
    if (hubOriginInput.trim() !== '') {
      store.setHubOrigin(hubOriginInput.trim());
    }
    if (useFeishuSdk) {
      await store.signInWithFeishuJSSDK();
    } else {
      await store.startBrowserOAuth();
    }
  }

  async function handleFakeHubSignIn(): Promise<void> {
    try {
      await store.signInWithFakeHub(fakeHubAccount, hubOriginInput.trim() || undefined);
    } catch {
      // Error is reflected in auth.authError.
    }
  }
</script>

{#if auth.status === 'privacy_gate'}
  <PrivacyNoticeGate
    noticeResponse={auth.privacyNotice}
    loading={auth.privacyLoading}
    submitting={auth.privacySubmitting}
    error={auth.privacyError}
    onAck={() => store.ackPrivacyNotice()}
    onRetry={() => store.loadPrivacyNotice()}
  />
{:else}
  <section class="gh-signin" aria-labelledby="gh-signin-title">
    <div class="gh-signin__card">
      <div class="gh-signin__brand">
        <span class="gh-signin__mark">
          <Icon name="guild-mark" size="lg" />
        </span>
        <div>
          <h1 id="gh-signin-title" class="gh-signin__title">{t('common.appName')}</h1>
          <p class="gh-signin__subtitle">{t('page.p01.title')}</p>
        </div>
      </div>

      {#if auth.authError}
        <div class="gh-signin__error" role="alert">
          <Icon name="alert-critical" size="sm" />
          <span>{errorMessageFor(auth.authError)}</span>
        </div>
      {/if}

      <div class="gh-signin__mode-tag" data-testid="signin-mode">
        {#if useFeishuSdk}
          <span class="gh-signin__pill">Feishu H5 JSSDK</span>
        {:else}
          <span class="gh-signin__pill">Browser PKCE OAuth</span>
        {/if}
      </div>

      <button
        type="button"
        class="gh-signin__primary"
        disabled={isBusy}
        onclick={handlePrimarySignIn}
      >
        {isBusy ? t('signin.connecting') : t('signin.button')}
      </button>

      {#if showDevFakeHub && !useFeishuSdk}
        <div class="gh-signin__dev">
          <button
            type="button"
            class="gh-signin__dev-toggle"
            aria-expanded={devPanelOpen}
            onclick={() => (devPanelOpen = !devPanelOpen)}
          >
            {t('signin.hubAddress')} / FakeHub
          </button>

          {#if devPanelOpen}
            <div class="gh-signin__dev-body">
              <label class="gh-signin__field">
                <span>{t('signin.hubAddress')}</span>
                <input
                  type="url"
                  bind:value={hubOriginInput}
                  placeholder="http://127.0.0.1:8480"
                  autocomplete="url"
                />
              </label>

              <label class="gh-signin__field">
                <span>FakeHub</span>
                <select bind:value={fakeHubAccount}>
                  <option value="owner">owner</option>
                  <option value="admin">admin</option>
                  <option value="lead">lead</option>
                  <option value="developer">developer</option>
                  <option value="member">member</option>
                </select>
              </label>

              <button
                type="button"
                class="gh-signin__secondary"
                disabled={isBusy}
                onclick={handleFakeHubSignIn}
              >
                {t('common.continue')} (FakeHub: {fakeHubAccount})
              </button>
            </div>
          {/if}
        </div>
      {/if}
    </div>
  </section>
{/if}

<style>
  .gh-signin {
    display: flex;
    align-items: center;
    justify-content: center;
    min-height: 70vh;
    padding: var(--gh-space-s4);
  }

  .gh-signin__card {
    width: 100%;
    max-width: 420px;
    background: var(--gh-color-surface-elevated);
    border: 1px solid var(--gh-color-border-default);
    border-radius: var(--gh-radius-modal);
    box-shadow: var(--gh-shadow-md);
    padding: var(--gh-space-s6);
    display: flex;
    flex-direction: column;
    gap: var(--gh-space-s4);
  }

  .gh-signin__brand {
    display: flex;
    align-items: center;
    gap: var(--gh-space-s3);
  }

  .gh-signin__mark {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    width: var(--gh-space-s12);
    height: var(--gh-space-s12);
    border-radius: var(--gh-radius-card);
    background: var(--gh-color-brand-primary-tint);
    border: 1px solid var(--gh-color-brand-primary-border);
    color: var(--gh-color-brand-primary);
  }

  .gh-signin__title {
    margin: 0;
    font-size: var(--gh-type-title-large-size);
    line-height: var(--gh-type-title-large-line-height);
    font-weight: var(--gh-type-title-large-weight);
    color: var(--gh-color-text-primary);
  }

  .gh-signin__subtitle {
    margin: var(--gh-space-s1) 0 0;
    font-size: var(--gh-type-body-compact-size);
    line-height: var(--gh-type-body-compact-line-height);
    color: var(--gh-color-text-secondary);
  }

  .gh-signin__error {
    display: flex;
    align-items: flex-start;
    gap: var(--gh-space-s2);
    padding: var(--gh-space-s3);
    border-radius: var(--gh-radius-card);
    border: 1px solid var(--gh-color-status-critical-border);
    background: var(--gh-color-status-critical-tint);
    color: var(--gh-color-status-critical);
    font-size: var(--gh-type-body-compact-size);
    line-height: var(--gh-type-body-compact-line-height);
  }

  .gh-signin__mode-tag {
    display: flex;
  }

  .gh-signin__pill {
    display: inline-flex;
    align-items: center;
    padding: var(--gh-space-s1) var(--gh-space-s2);
    border-radius: var(--gh-radius-tag);
    border: 1px solid var(--gh-color-chip-neutral-border);
    background: var(--gh-color-chip-neutral-bg);
    color: var(--gh-color-chip-neutral-text);
    font-size: var(--gh-type-caption-size);
    line-height: var(--gh-type-caption-line-height);
  }

  .gh-signin__primary {
    width: 100%;
    padding: var(--gh-space-s3) var(--gh-space-s4);
    border: none;
    border-radius: var(--gh-radius-button);
    background: var(--gh-color-brand-primary);
    color: var(--gh-color-brand-on-primary);
    font-family: var(--gh-font-sans);
    font-size: var(--gh-type-headline-size);
    line-height: var(--gh-type-headline-line-height);
    font-weight: var(--gh-font-weight-semibold);
    cursor: pointer;
  }

  .gh-signin__primary:hover:not(:disabled) {
    background: var(--gh-color-brand-primary-hover);
  }

  .gh-signin__primary:disabled {
    opacity: 0.65;
    cursor: wait;
  }

  .gh-signin__dev {
    border-top: 1px solid var(--gh-color-border-subtle);
    padding-top: var(--gh-space-s3);
    display: flex;
    flex-direction: column;
    gap: var(--gh-space-s3);
  }

  .gh-signin__dev-toggle {
    align-self: flex-start;
    background: transparent;
    border: none;
    padding: 0;
    color: var(--gh-color-text-secondary);
    font-size: var(--gh-type-caption-size);
    cursor: pointer;
    text-decoration: underline;
  }

  .gh-signin__dev-body {
    display: flex;
    flex-direction: column;
    gap: var(--gh-space-s3);
  }

  .gh-signin__field {
    display: flex;
    flex-direction: column;
    gap: var(--gh-space-s1);
    font-size: var(--gh-type-label-size);
    color: var(--gh-color-text-secondary);
  }

  .gh-signin__field input,
  .gh-signin__field select {
    padding: var(--gh-space-s2) var(--gh-space-s3);
    border-radius: var(--gh-radius-input);
    border: 1px solid var(--gh-color-border-strong);
    background: var(--gh-color-surface-primary);
    color: var(--gh-color-text-primary);
    font-family: var(--gh-font-sans);
    font-size: var(--gh-type-body-compact-size);
  }

  .gh-signin__secondary {
    padding: var(--gh-space-s2) var(--gh-space-s3);
    border-radius: var(--gh-radius-button);
    border: 1px solid var(--gh-color-border-strong);
    background: var(--gh-color-surface-secondary);
    color: var(--gh-color-text-primary);
    font-size: var(--gh-type-label-size);
    font-weight: var(--gh-font-weight-medium);
    cursor: pointer;
  }
</style>
