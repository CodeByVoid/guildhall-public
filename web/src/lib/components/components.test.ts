import { create } from '@bufbuild/protobuf';
import { createRawSnippet, flushSync, mount, unmount } from 'svelte';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { CompleteLoginResponseSchema } from '$lib/gen/guildhall/v1/auth_pb';
import { PrivacyStateSchema } from '$lib/gen/guildhall/v1/common_pb';
import {
  DegradedKind,
  DegradedReasonSchema,
  HubProfileSchema,
  HubStatusSchema,
  ProfileName
} from '$lib/gen/guildhall/v1/hubstatus_pb';
import { GetMeResponseSchema } from '$lib/gen/guildhall/v1/me_pb';
import {
  AckPrivacyNoticeResponseSchema,
  GetPrivacyNoticeResponseSchema,
  PrivacyNoticeSchema
} from '$lib/gen/guildhall/v1/privacy_pb';
import { localeStore } from '$lib/l10n';
import { AuthClient, type GuildClient } from '$lib/net';
import { createAuthStore, createHubStatusStore } from '$lib/state';
import { themeStore } from '$lib/tokens';
import AppShell from './AppShell.svelte';
import HubStatusIndicator from './HubStatusIndicator.svelte';
import PrivacyNoticeGate from './PrivacyNoticeGate.svelte';
import SignInPage from './SignInPage.svelte';
import WindowedList from './WindowedList.svelte';

let host: HTMLDivElement | null = null;

function mountHost(): HTMLDivElement {
  host = document.createElement('div');
  document.body.appendChild(host);
  return host;
}

afterEach(() => {
  if (host) {
    host.remove();
    host = null;
  }
  localeStore.set('en');
  themeStore.set('system');
});

describe('WindowedList virtualized list (10,000+ rows)', () => {
  it('renders only O(visible + overscan) DOM nodes for 12,000 items and updates cleanly on scrollToIndex', () => {
    const items = Array.from({ length: 12_000 }, (_, i) => ({
      id: `row_${i}`,
      label: `Event #${i}`
    }));

    const rowSnippet = createRawSnippet<[unknown, number]>((getItem) => ({
      render: () => `<div class="row-item">${(getItem() as { label: string }).label}</div>`
    }));

    const target = mountHost();
    const instance = mount(WindowedList, {
      target,
      props: {
        items,
        itemHeight: 40,
        viewportHeight: 400,
        overscan: 4,
        itemKey: (it: unknown) => (it as { id: string }).id,
        children: rowSnippet
      }
    });

    // Viewport 400px / 40px = 10 visible + overscan 4 -> ~15 DOM rows out of 12,000!
    const initialRows = target.querySelectorAll('[role="listitem"]');
    expect(initialRows.length).toBeGreaterThan(0);
    expect(initialRows.length).toBeLessThanOrEqual(25);
    expect(target.textContent).toContain('Event #0');
    expect(target.textContent).not.toContain('Event #6000');

    // Jump to middle (index 6000) -> DOM node count remains constant O(visible)!
    instance.scrollToIndex(6000);
    flushSync();
    const midRows = target.querySelectorAll('[role="listitem"]');
    expect(midRows.length).toBeLessThanOrEqual(25);
    expect(target.textContent).toContain('Event #6000');
    expect(target.textContent).not.toContain('Event #0');

    // Jump to bottom -> renders item 11,999 with bounded DOM nodes
    instance.scrollToBottom();
    flushSync();
    const tailRows = target.querySelectorAll('[role="listitem"]');
    expect(tailRows.length).toBeLessThanOrEqual(25);
    expect(target.textContent).toContain('Event #11999');

    void unmount(instance);
  });
});

describe('HubStatusIndicator (R48)', () => {
  it('renders nothing when healthy and displays chip + detail sheet when degraded', () => {
    const store = createHubStatusStore({ clearDebounceMs: 0 });
    store.setIsAdmin(true);
    const target = mountHost();
    const instance = mount(HubStatusIndicator, {
      target,
      props: { store }
    });

    // Healthy -> hidden (zero buttons rendered)
    expect(target.querySelector('button')).toBeNull();

    // Degraded with 2 reasons -> shows highest-priority chip + "+1"
    store.applyHubStatusProto(
      create(HubStatusSchema, {
        degraded: [
          create(DegradedReasonSchema, { kind: DegradedKind.MEMORY_PRESSURE, since: 1797120000000n }),
          create(DegradedReasonSchema, { kind: DegradedKind.DISK_LOW, since: 1797120000000n })
        ]
      })
    );
    flushSync();

    const chip = target.querySelector('button.gh-hub-status__chip') as HTMLButtonElement | null;
    expect(chip).not.toBeNull();
    // MEMORY_PRESSURE outranks DISK_LOW in degraded priority order
    expect(chip?.textContent).toContain('Hub short of memory');
    expect(chip?.textContent).toContain('+1');

    // Click opens detail sheet with both reasons and admin P18 link
    chip?.click();
    flushSync();
    const sheet = target.querySelector('[role="dialog"]');
    expect(sheet).not.toBeNull();
    expect(sheet?.textContent).toContain('The hub is short of memory');
    expect(sheet?.textContent).toContain('The hub is low on disk space');
    expect(sheet?.textContent).toContain('Open hub status');

    void unmount(instance);
    store.dispose();
  });
});

describe('P01 SignInPage and V6 PrivacyNoticeGate (R38)', () => {
  it('renders P01 in browser PKCE mode, transitions to full-screen V6 privacy notice gate, and unlocks after "I have read this"', async () => {
    const noticeResp = create(GetPrivacyNoticeResponseSchema, {
      notice: create(PrivacyNoticeSchema, {
        version: 2,
        textEn: 'English workspace privacy notice body.',
        textZh: '中文工作区隐私说明正文。',
        publishedAt: 1797120000000n
      }),
      contactAdminName: 'Taylor'
    });

    const ackSpy = vi.fn(async () =>
      create(AckPrivacyNoticeResponseSchema, {
        version: 2,
        ackedAt: 1797120005000n,
        privacy: create(PrivacyStateSchema, { currentVersion: 2, ackedVersion: 2 })
      })
    );

    const fakeGuildClient = {
      baseUrl: '/rpc',
      transport: {} as GuildClient['transport'],
      service: vi.fn(),
      auth: {
        startFeishuLogin: vi.fn(),
        completeLogin: vi.fn(async () =>
          create(CompleteLoginResponseSchema, {
            accessToken: 'tok_p01',
            accessExpiresAt: BigInt(Date.now() + 900_000),
            refreshToken: 'ref_p01',
            refreshExpiresAt: BigInt(Date.now() + 86_400_000),
            memberId: 'mem_p01',
            deviceId: 'dev_p01',
            privacy: create(PrivacyStateSchema, { currentVersion: 2, ackedVersion: 1 })
          })
        ),
        refresh: vi.fn(),
        logout: vi.fn()
      },
      me: {
        getMe: vi.fn(async () =>
          create(GetMeResponseSchema, {
            isOwner: false,
            privacy: create(PrivacyStateSchema, { currentVersion: 2, ackedVersion: 1 })
          })
        ),
        getPrivacyNotice: vi.fn(async () => noticeResp),
        ackPrivacyNotice: ackSpy
      }
    };

    const authClient = new AuthClient({
      authService: fakeGuildClient.auth as unknown as GuildClient['auth']
    });

    const store = createAuthStore({
      guildClient: fakeGuildClient as unknown as GuildClient,
      authClient
    });

    const target = mountHost();
    const instance = mount(SignInPage, {
      target,
      props: { store }
    });

    expect(target.textContent).toContain('Sign in with Feishu');
    expect(target.textContent).toContain('Browser PKCE OAuth');

    // Simulate OAuth callback completing with unacked privacy version 2 -> enters privacy_gate
    await store.handleOAuthCallback('https://hub.example.test/app/auth/callback?code=otc_1');
    flushSync();

    const dialog = target.querySelector('[role="dialog"]');
    expect(dialog).not.toBeNull();
    expect(dialog?.textContent).toContain('How Guild Hall records your work');
    expect(dialog?.textContent).toContain('English workspace privacy notice body.');
    expect(dialog?.textContent).toContain('Questions? Contact Taylor');

    // Toggle other language inside notice
    const langToggle = target.querySelector('.gh-privacy-gate__lang-toggle') as HTMLButtonElement;
    langToggle.click();
    flushSync();
    expect(dialog?.textContent).toContain('中文工作区隐私说明正文。');

    // Click the single "I have read this" button -> calls AckPrivacyNotice & transitions to authenticated
    const ackBtn = target.querySelector('.gh-privacy-gate__ack') as HTMLButtonElement;
    expect(ackBtn.textContent?.trim()).toBe('I have read this');
    ackBtn.click();
    await new Promise((r) => setTimeout(r, 0));
    flushSync();

    expect(ackSpy).toHaveBeenCalledTimes(1);
    expect(store.current().status).toBe('authenticated');

    void unmount(instance);
  });

  it('renders PrivacyNoticeGate error state with Retry and never renders a decline/close button', () => {
    const onRetry = vi.fn();
    const onAck = vi.fn();
    const target = mountHost();
    const instance = mount(PrivacyNoticeGate, {
      target,
      props: {
        noticeResponse: null,
        error: new Error('offline') as never,
        onAck,
        onRetry
      }
    });

    expect(target.textContent).toContain('We could not load the privacy notice');
    const retryBtn = target.querySelector('.gh-privacy-gate__retry') as HTMLButtonElement;
    retryBtn.click();
    expect(onRetry).toHaveBeenCalledTimes(1);
    // No close/decline button exists
    expect(target.querySelector('.gh-hub-status__close')).toBeNull();

    void unmount(instance);
  });
});

describe('AppShell theme, locale, and neutral profile chip', () => {
  it('switches theme and locale (zh-Hans) and shows neutral 8 GB baseline profile chip', () => {
    const hub = createHubStatusStore({ clearDebounceMs: 0 });
    hub.applyHubStatusProto(
      create(HubStatusSchema, {
        profile: create(HubProfileSchema, {
          name: ProfileName.LEAN,
          displayName: '8 GB baseline',
          displayKey: 'hub.profile.chip.lean'
        })
      })
    );
    const auth = createAuthStore();
    const bodySnippet = createRawSnippet(() => ({
      render: () => '<p>Shell body</p>'
    }));

    const target = mountHost();
    const instance = mount(AppShell, {
      target,
      props: { auth, hubStatus: hub, children: bodySnippet }
    });

    expect(target.querySelector('[data-testid="hub-profile-chip"]')?.textContent).toBe('8 GB baseline');

    const selects = target.querySelectorAll('select');
    const localeSelect = selects[0] as HTMLSelectElement;
    const themeSelect = selects[1] as HTMLSelectElement;

    localeSelect.value = 'zh-Hans';
    localeSelect.dispatchEvent(new Event('change', { bubbles: true }));
    themeSelect.value = 'dark';
    themeSelect.dispatchEvent(new Event('change', { bubbles: true }));
    flushSync();

    expect(document.documentElement.lang).toBe('zh-Hans');
    expect(document.documentElement.dataset.theme).toBe('dark');
    expect(target.querySelector('[data-testid="hub-profile-chip"]')?.textContent).toBe('8 GB 基准');

    void unmount(instance);
    hub.dispose();
  });
});
