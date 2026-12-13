// Reactive authStore wrapping AuthClient, GuildClient, MeService.GetMe, and V6 Privacy Notice Gate
// (Dev Plan §2.2 step 8, §7.16, §11.1, R38).

import { create } from '@bufbuild/protobuf';
import { get, writable, type Readable } from 'svelte/store';
import { Role } from '$lib/gen/guildhall/v1/common_pb';
import { GetMeRequestSchema, type GetMeResponse } from '$lib/gen/guildhall/v1/me_pb';
import {
  AckPrivacyNoticeRequestSchema,
  GetPrivacyNoticeRequestSchema,
  type GetPrivacyNoticeResponse
} from '$lib/gen/guildhall/v1/privacy_pb';
import {
  AuthClient,
  createGuildClient,
  createIdempotencyKey,
  detectFeishuEnvironment,
  parseGuildError,
  type AuthSession,
  type FakeHubDevInfo,
  type FeishuEnvironment,
  type GuildClient,
  type GuildError
} from '$lib/net';
import { localeStore } from '$lib/l10n';

export type AuthLifecycleStatus =
  | 'signed_out'
  | 'authenticating'
  | 'privacy_gate'
  | 'authenticated';

export interface AuthStoreState {
  readonly status: AuthLifecycleStatus;
  readonly session: AuthSession | null;
  readonly me: GetMeResponse | null;
  readonly isAdmin: boolean;
  readonly isOwner: boolean;
  readonly feishuEnv: FeishuEnvironment;
  readonly privacyNotice: GetPrivacyNoticeResponse | null;
  readonly privacyLoading: boolean;
  readonly privacyError: GuildError | null;
  readonly privacySubmitting: boolean;
  readonly authError: GuildError | null;
  readonly hubOrigin: string;
}

export interface AuthStoreOptions {
  hubOrigin?: string;
  appVersion?: string;
  buildNumber?: string;
  guildClient?: GuildClient;
  authClient?: AuthClient;
  fetch?: typeof globalThis.fetch;
  navigate?: (url: string) => void;
  onAuthenticated?: (session: AuthSession, me: GetMeResponse | null) => void;
  onSignedOut?: () => void;
}

function hasAdminRole(me: GetMeResponse | null): boolean {
  if (!me) return false;
  if (me.isOwner) return true;
  return me.roles.some((r) => r.role === Role.ADMIN || r.role === Role.SUPER_ADMIN);
}

export interface AuthStore extends Readable<AuthStoreState> {
  readonly guildClient: GuildClient;
  readonly authClient: AuthClient;
  current(): AuthStoreState;
  setHubOrigin(origin: string): void;
  signInWithFeishuJSSDK(appId?: string): Promise<void>;
  startBrowserOAuth(): Promise<void>;
  handleOAuthCallback(urlOrSearch: string): Promise<void>;
  signInWithFakeHub(accountLabel?: string, hubOrigin?: string): Promise<FakeHubDevInfo>;
  loadPrivacyNotice(): Promise<void>;
  ackPrivacyNotice(): Promise<void>;
  triggerPrivacyGate(): Promise<void>;
  signOut(): Promise<void>;
  clearError(): void;
}

export function createAuthStore(options: AuthStoreOptions = {}): AuthStore {
  const appVersion = options.appVersion ?? '0.1.0';
  const buildNumber = options.buildNumber ?? '1';
  let hubOrigin = options.hubOrigin ?? '';

  // Mutable reference so GuildClient interceptors can delegate to authClient created right after.
  let authClientRef: AuthClient | null = null;

  const guildClient =
    options.guildClient ??
    createGuildClient({
      baseUrl: hubOrigin || '/rpc',
      fetch: options.fetch,
      getAccessToken: () => authClientRef?.accessToken,
      onTokenExpired: async () => {
        if (!authClientRef) return null;
        const rotated = await authClientRef.refresh();
        return rotated?.accessToken ?? null;
      },
      onPrivacyAckRequired: () => {
        void triggerPrivacyGate();
      },
      onDeviceRevoked: () => {
        void handleForcedSignOut();
      }
    });

  const authClient =
    options.authClient ??
    new AuthClient({
      authService: guildClient.auth,
      hubOrigin: hubOrigin || undefined,
      appVersion,
      buildNumber,
      getLanguage: () => localeStore.current(),
      fetch: options.fetch,
      navigate: options.navigate
    });
  authClientRef = authClient;

  const initial: AuthStoreState = {
    status: 'signed_out',
    session: null,
    me: null,
    isAdmin: false,
    isOwner: false,
    feishuEnv: detectFeishuEnvironment(),
    privacyNotice: null,
    privacyLoading: false,
    privacyError: null,
    privacySubmitting: false,
    authError: null,
    hubOrigin
  };

  const inner = writable<AuthStoreState>(initial);

  function patch(partial: Partial<AuthStoreState>): void {
    inner.update((cur) => ({ ...cur, ...partial }));
  }

  async function handleForcedSignOut(): Promise<void> {
    authClient.setSession(null);
    patch({
      status: 'signed_out',
      session: null,
      me: null,
      isAdmin: false,
      isOwner: false,
      privacyNotice: null,
      privacyLoading: false,
      privacyError: null,
      privacySubmitting: false
    });
    options.onSignedOut?.();
  }

  async function finalizeSession(session: AuthSession): Promise<void> {
    let me: GetMeResponse | null = null;
    try {
      me = await guildClient.me.getMe(create(GetMeRequestSchema, {}));
    } catch (err) {
      const ge = parseGuildError(err);
      if (ge.reason !== 'privacy_ack_required') {
        // FakeHub or minimal servers might still work; keep session if GetMe is unimplemented.
        if (ge.reason === 'device_revoked' || ge.reason === 'member_deactivated') {
          await handleForcedSignOut();
          patch({ authError: ge });
          throw ge;
        }
      }
    }

    const privacy = me?.privacy ?? session.privacy;
    const currentVer = privacy?.currentVersion ?? 0;
    const ackedVer = privacy?.ackedVersion ?? 0;
    const needsPrivacyAck = currentVer > 0 && ackedVer < currentVer;

    const admin = hasAdminRole(me);
    const owner = me?.isOwner ?? false;

    if (needsPrivacyAck) {
      patch({
        status: 'privacy_gate',
        session,
        me,
        isAdmin: admin,
        isOwner: owner,
        authError: null
      });
      await loadPrivacyNotice();
      return;
    }

    patch({
      status: 'authenticated',
      session,
      me,
      isAdmin: admin,
      isOwner: owner,
      authError: null,
      privacyNotice: null,
      privacyError: null
    });
    options.onAuthenticated?.(session, me);
  }

  async function loadPrivacyNotice(): Promise<void> {
    patch({ privacyLoading: true, privacyError: null });
    try {
      const resp = await guildClient.me.getPrivacyNotice(create(GetPrivacyNoticeRequestSchema, {}));
      // Dev Plan §7.16: if no notice has been published yet (version === 0), there is no gate.
      if (!resp.notice || resp.notice.version <= 0) {
        const cur = get(inner);
        patch({
          status: cur.session ? 'authenticated' : 'signed_out',
          privacyNotice: null,
          privacyLoading: false,
          privacyError: null
        });
        if (cur.session) {
          options.onAuthenticated?.(cur.session, cur.me);
        }
        return;
      }
      patch({
        privacyNotice: resp,
        privacyLoading: false,
        privacyError: null
      });
    } catch (err) {
      patch({
        privacyLoading: false,
        privacyError: parseGuildError(err)
      });
    }
  }

  async function triggerPrivacyGate(): Promise<void> {
    const cur = get(inner);
    if (!cur.session) return;
    if (cur.status !== 'privacy_gate') {
      patch({ status: 'privacy_gate' });
    }
    await loadPrivacyNotice();
  }

  async function ackPrivacyNotice(): Promise<void> {
    const cur = get(inner);
    const version =
      cur.privacyNotice?.notice?.version ??
      cur.me?.privacy?.currentVersion ??
      cur.session?.privacy.currentVersion ??
      0;
    if (version <= 0 || !cur.session) return;

    patch({ privacySubmitting: true, privacyError: null });
    try {
      const resp = await guildClient.me.ackPrivacyNotice(
        create(AckPrivacyNoticeRequestSchema, {
          idempotencyKey: createIdempotencyKey(),
          version,
          client: `h5 ${appVersion} (${buildNumber})`,
          deviceId: cur.session.deviceId
        })
      );
      authClient.updatePrivacyAcked(
        resp.privacy?.ackedVersion ?? resp.version,
        resp.privacy?.currentVersion ?? version
      );
      const updatedSession = authClient.currentSession ?? cur.session;
      patch({
        status: 'authenticated',
        session: updatedSession,
        privacyNotice: null,
        privacySubmitting: false,
        privacyError: null
      });
      options.onAuthenticated?.(updatedSession, cur.me);
    } catch (err) {
      patch({
        privacySubmitting: false,
        privacyError: parseGuildError(err)
      });
    }
  }

  return {
    subscribe: inner.subscribe,
    guildClient,
    authClient,
    current: () => get(inner),
    setHubOrigin(origin: string): void {
      hubOrigin = origin.trim();
      patch({ hubOrigin });
    },
    async signInWithFeishuJSSDK(appId?: string): Promise<void> {
      patch({ status: 'authenticating', authError: null });
      try {
        const session = await authClient.signInWithFeishuJSSDK({ appId });
        await finalizeSession(session);
      } catch (err) {
        patch({ status: 'signed_out', authError: parseGuildError(err) });
      }
    },
    async startBrowserOAuth(): Promise<void> {
      patch({ status: 'authenticating', authError: null });
      try {
        await authClient.startBrowserOAuth();
      } catch (err) {
        patch({ status: 'signed_out', authError: parseGuildError(err) });
      }
    },
    async handleOAuthCallback(urlOrSearch: string): Promise<void> {
      patch({ status: 'authenticating', authError: null });
      try {
        const session = await authClient.handleOAuthCallback(urlOrSearch);
        await finalizeSession(session);
      } catch (err) {
        patch({ status: 'signed_out', authError: parseGuildError(err) });
      }
    },
    async signInWithFakeHub(accountLabel = 'owner', originOverride?: string): Promise<FakeHubDevInfo> {
      patch({ status: 'authenticating', authError: null });
      try {
        const targetOrigin = originOverride || hubOrigin || undefined;
        const { session, info } = await authClient.signInWithFakeHub(accountLabel, targetOrigin);
        await finalizeSession(session);
        return info;
      } catch (err) {
        const ge = parseGuildError(err);
        patch({ status: 'signed_out', authError: ge });
        throw ge;
      }
    },
    loadPrivacyNotice,
    ackPrivacyNotice,
    triggerPrivacyGate,
    async signOut(): Promise<void> {
      await authClient.logout();
      await handleForcedSignOut();
    },
    clearError(): void {
      patch({ authError: null, privacyError: null });
    }
  };
}

export const authStore = createAuthStore();
