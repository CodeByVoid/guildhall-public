// AuthClient for Guild Hall web/H5 (Dev Plan §2.2, §11.2, §11.5, §11.12, R36, R38).
// Supports:
//   1. Inside Feishu H5 webview via JSSDK (`window.h5sdk` / `window.tt.requestAccess` or `requestAuthCode`)
//   2. Standard browser PKCE OAuth redirect flow (`/auth/feishu/callback` -> `/app/auth/callback` or `/auth/callback`)
//   3. Single-flight refresh token rotation (prevents refresh reuse device revocation, §2.2 step 6)
//   4. H5 emergency re-authentication (`REDIRECT_KIND_REAUTH`, 5 min TTL)
//   5. Dev FakeHub sign-in helper (`/dev/info` on loopback `tools/fakehub`)
// Security rule (§11.5): NO secrets or tokens are ever written to `localStorage`.

import { create } from '@bufbuild/protobuf';
import type { Client } from '@connectrpc/connect';
import {
  AuthService,
  CompleteLoginRequestSchema,
  DeviceInfoSchema,
  LogoutRequestSchema,
  RedirectKind,
  RefreshRequestSchema,
  StartFeishuLoginRequestSchema
} from '$lib/gen/guildhall/v1/auth_pb';
import { ClientKind, type PrivacyState } from '$lib/gen/guildhall/v1/common_pb';
import { createDeviceId, createIdempotencyKey } from './idempotency';
import { GuildError, isDeviceRevoked, parseGuildError } from './errors';

const DEVICE_ID_STORAGE_KEY = 'guildhall.web.device_id';
const PENDING_PKCE_SESSION_KEY = 'guildhall.web.pending_oauth';

/** Feishu H5 JSSDK surface exposed in Feishu/Lark mobile & desktop webviews. */
export interface FeishuJSSDKWindow {
  h5sdk?: {
    ready?: (cb: () => void) => void;
    error?: (cb: (err: unknown) => void) => void;
    config?: (cfg: Record<string, unknown>) => void;
  };
  tt?: {
    requestAccess?: (opts: {
      appID: string;
      scopeList?: string[];
      success?: (res: { code: string }) => void;
      fail?: (err: { errString?: string; errMsg?: string; errno?: number }) => void;
    }) => void;
    requestAuthCode?: (opts: {
      appId: string;
      success?: (res: { code: string }) => void;
      fail?: (err: { errString?: string; errMsg?: string; errno?: number }) => void;
    }) => void;
  };
  navigator?: { userAgent?: string };
}

export interface FeishuEnvironment {
  readonly isFeishuWebview: boolean;
  readonly hasRequestAccess: boolean;
  readonly hasRequestAuthCode: boolean;
}

export function detectFeishuEnvironment(
  win: FeishuJSSDKWindow | undefined = typeof window !== 'undefined'
    ? (window as unknown as FeishuJSSDKWindow)
    : undefined
): FeishuEnvironment {
  if (!win) {
    return { isFeishuWebview: false, hasRequestAccess: false, hasRequestAuthCode: false };
  }
  const hasRequestAccess = typeof win.tt?.requestAccess === 'function';
  const hasRequestAuthCode = typeof win.tt?.requestAuthCode === 'function';
  const ua = win.navigator?.userAgent ?? '';
  const uaMatches = /Lark|Feishu/i.test(ua);
  const isFeishuWebview = Boolean(win.h5sdk || hasRequestAccess || hasRequestAuthCode || uaMatches);
  return { isFeishuWebview, hasRequestAccess, hasRequestAuthCode };
}

export interface AuthSession {
  readonly accessToken: string;
  readonly accessExpiresAt: number;
  readonly refreshToken: string;
  readonly refreshExpiresAt: number;
  readonly memberId: string;
  readonly deviceId: string;
  readonly privacy: {
    readonly currentVersion: number;
    readonly ackedVersion: number;
  };
  readonly reauthAt: number | null;
  readonly isFakeHubDevSession?: boolean;
}

interface PendingPKCE {
  state: string;
  codeVerifier: string;
  redirectKind: RedirectKind;
  deviceId: string;
  expiresAt: number;
}

export interface FakeHubDevInfo {
  readonly addr: string;
  readonly profile: string;
  readonly scenarios: string[];
  readonly tokens: Record<string, string>;
  readonly device_ids: Record<string, string>;
  readonly member_ids?: Record<string, string>;
}

export interface AuthClientOptions {
  authService: Client<typeof AuthService>;
  hubOrigin?: string;
  appVersion?: string;
  buildNumber?: string;
  getLanguage?: () => string;
  fetch?: typeof globalThis.fetch;
  navigate?: (url: string) => void;
  windowObj?: FeishuJSSDKWindow;
  sessionStorage?: Pick<Storage, 'getItem' | 'setItem' | 'removeItem'>;
  localStorage?: Pick<Storage, 'getItem' | 'setItem'>;
  now?: () => number;
  onSessionChange?: (session: AuthSession | null) => void;
}

function base64UrlEncode(bytes: Uint8Array): string {
  let bin = '';
  for (let i = 0; i < bytes.length; i++) {
    bin += String.fromCharCode(bytes[i]);
  }
  return btoa(bin).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
}

/** Generate an RFC 7636 PKCE verifier and S256 challenge using Web Crypto. */
export async function generatePkcePair(): Promise<{ verifier: string; challenge: string }> {
  const bytes = new Uint8Array(32);
  if (typeof globalThis.crypto !== 'undefined' && globalThis.crypto.getRandomValues) {
    globalThis.crypto.getRandomValues(bytes);
  } else {
    for (let i = 0; i < bytes.length; i++) {
      bytes[i] = Math.floor(Math.random() * 256);
    }
  }
  const verifier = base64UrlEncode(bytes);
  const data = new TextEncoder().encode(verifier);

  let challenge = verifier;
  if (typeof globalThis.crypto !== 'undefined' && globalThis.crypto.subtle) {
    const digest = await globalThis.crypto.subtle.digest('SHA-256', data);
    challenge = base64UrlEncode(new Uint8Array(digest));
  }
  return { verifier, challenge };
}

function privacyFromProto(p: PrivacyState | undefined): { currentVersion: number; ackedVersion: number } {
  return {
    currentVersion: p?.currentVersion ?? 0,
    ackedVersion: p?.ackedVersion ?? 0
  };
}

export class AuthClient {
  private readonly opts: AuthClientOptions;
  private readonly fetchImpl: typeof globalThis.fetch;
  private readonly now: () => number;
  private readonly deviceId: string;
  private session: AuthSession | null = null;
  private refreshInFlight: Promise<AuthSession | null> | null = null;

  constructor(options: AuthClientOptions) {
    this.opts = options;
    this.fetchImpl = options.fetch ?? globalThis.fetch.bind(globalThis);
    this.now = options.now ?? (() => Date.now());
    this.deviceId = this.loadOrCreateDeviceId();
  }

  get currentDeviceId(): string {
    return this.deviceId;
  }

  get currentSession(): AuthSession | null {
    return this.session;
  }

  get accessToken(): string | null {
    return this.session?.accessToken ?? null;
  }

  /** Detect whether running inside Feishu H5 webview with JSSDK support. */
  get feishuEnv(): FeishuEnvironment {
    return detectFeishuEnvironment(this.opts.windowObj);
  }

  /** Returns true if session has fresh H5 re-authentication (< 5 min old, R36). */
  hasFreshReauth(maxAgeMs = 5 * 60_000): boolean {
    if (!this.session?.reauthAt) return false;
    const age = this.now() - this.session.reauthAt;
    return age >= -60_000 && age <= maxAgeMs;
  }

  setSession(next: AuthSession | null): void {
    this.session = next;
    this.opts.onSessionChange?.(next);
  }

  updatePrivacyAcked(ackedVersion: number, currentVersion?: number): void {
    if (!this.session) return;
    this.setSession({
      ...this.session,
      privacy: {
        currentVersion: currentVersion ?? this.session.privacy.currentVersion,
        ackedVersion: Math.max(this.session.privacy.ackedVersion, ackedVersion)
      }
    });
  }

  /**
   * Sign in via Feishu H5 JSSDK inside the Feishu webview (`window.h5sdk` + `window.tt`).
   * Calls StartFeishuLogin -> tt.requestAccess/requestAuthCode -> /auth/feishu/callback -> CompleteLogin.
   */
  async signInWithFeishuJSSDK(options?: {
    appId?: string;
    reauth?: boolean;
  }): Promise<AuthSession> {
    const win =
      this.opts.windowObj ??
      (typeof window !== 'undefined' ? (window as unknown as FeishuJSSDKWindow) : undefined);
    const env = detectFeishuEnvironment(win);
    if (!win || (!env.hasRequestAccess && !env.hasRequestAuthCode)) {
      throw new Error('Feishu H5 JSSDK (window.tt.requestAccess / requestAuthCode) is unavailable');
    }

    const redirectKind = options?.reauth ? RedirectKind.REAUTH : RedirectKind.H5;
    const pkce = await generatePkcePair();
    const startResp = await this.opts.authService.startFeishuLogin(
      create(StartFeishuLoginRequestSchema, {
        platform: ClientKind.H5,
        redirectKind,
        deviceId: this.deviceId
      })
    );

    const parsedAuthUrl = new URL(startResp.authorizeUrl, this.resolveOrigin());
    const appId =
      options?.appId ||
      parsedAuthUrl.searchParams.get('client_id') ||
      parsedAuthUrl.searchParams.get('app_id') ||
      '';

    const feishuCode = await this.requestFeishuCodeFromJSSDK(win, appId);
    const callbackUrl = new URL('/auth/feishu/callback', this.resolveOrigin());
    callbackUrl.searchParams.set('code', feishuCode);
    callbackUrl.searchParams.set('state', startResp.state);

    // Exchange Feishu code at guildd's callback endpoint to obtain one_time_code.
    const cbResp = await this.fetchImpl(callbackUrl.toString(), {
      method: 'GET',
      credentials: 'same-origin',
      redirect: 'manual'
    });

    let oneTimeCode = '';
    const locationHeader = cbResp.headers.get('location') ?? cbResp.url;
    if (locationHeader) {
      const redirected = new URL(locationHeader, this.resolveOrigin());
      const cbErr = redirected.searchParams.get('error');
      if (cbErr) {
        throw new Error(`Feishu authorization failed: ${cbErr}`);
      }
      oneTimeCode = redirected.searchParams.get('code') ?? '';
    }
    if (!oneTimeCode) {
      throw new Error('Feishu callback did not return a one-time login code');
    }

    return this.completeLogin(oneTimeCode, pkce.verifier);
  }

  /**
   * Start browser PKCE OAuth redirect flow (Dev Plan §2.2 steps 1-3).
   * Saves ephemeral PKCE verifier + state in `sessionStorage` and redirects to Feishu authorize URL.
   */
  async startBrowserOAuth(options?: { reauth?: boolean }): Promise<{ authorizeUrl: string; state: string }> {
    const redirectKind = options?.reauth ? RedirectKind.REAUTH : RedirectKind.H5;
    const pkce = await generatePkcePair();
    const startResp = await this.opts.authService.startFeishuLogin(
      create(StartFeishuLoginRequestSchema, {
        platform: ClientKind.H5,
        redirectKind,
        deviceId: this.deviceId
      })
    );

    const pending: PendingPKCE = {
      state: startResp.state,
      codeVerifier: pkce.verifier,
      redirectKind,
      deviceId: this.deviceId,
      expiresAt: Number(startResp.expiresAt) || this.now() + 10 * 60_000
    };
    this.savePendingPkce(pending);

    const navigate =
      this.opts.navigate ??
      ((url: string) => {
        if (typeof window !== 'undefined') {
          window.location.assign(url);
        }
      });
    navigate(startResp.authorizeUrl);

    return {
      authorizeUrl: startResp.authorizeUrl,
      state: startResp.state
    };
  }

  /**
   * Complete browser PKCE OAuth callback (`/auth/callback` or `/auth/reauth`) using URL query params.
   */
  async handleOAuthCallback(urlOrSearch: string): Promise<AuthSession> {
    const parsed = urlOrSearch.startsWith('?')
      ? new URL(`https://local.invalid/callback${urlOrSearch}`)
      : new URL(urlOrSearch, this.resolveOrigin());

    const errorParam = parsed.searchParams.get('error');
    const state = parsed.searchParams.get('state') ?? '';
    const oneTimeCode = parsed.searchParams.get('code') ?? '';

    const pending = this.consumePendingPkce();
    if (errorParam) {
      throw new Error(`Feishu sign-in returned error: ${errorParam}`);
    }
    if (!oneTimeCode) {
      throw new Error('Missing one-time authorization code in callback URL');
    }
    if (pending) {
      if (state && pending.state !== state) {
        throw new Error('OAuth state mismatch; please try signing in again');
      }
      if (this.now() > pending.expiresAt) {
        throw new Error('OAuth sign-in state expired; please try signing in again');
      }
    }

    return this.completeLogin(oneTimeCode, pending?.codeVerifier ?? '');
  }

  /** Exchange a one-time code for access & refresh tokens via `AuthService.CompleteLogin`. */
  async completeLogin(oneTimeCode: string, codeVerifier = ''): Promise<AuthSession> {
    const resp = await this.opts.authService.completeLogin(
      create(CompleteLoginRequestSchema, {
        oneTimeCode,
        codeVerifier,
        deviceInfo: this.buildDeviceInfo()
      })
    );

    const session: AuthSession = {
      accessToken: resp.accessToken,
      accessExpiresAt: Number(resp.accessExpiresAt),
      refreshToken: resp.refreshToken,
      refreshExpiresAt: Number(resp.refreshExpiresAt),
      memberId: resp.memberId,
      deviceId: resp.deviceId || this.deviceId,
      privacy: privacyFromProto(resp.privacy),
      reauthAt: resp.reauthAt !== undefined ? Number(resp.reauthAt) : null
    };
    this.setSession(session);
    return session;
  }

  /**
   * Rotate access + refresh tokens via `AuthService.Refresh`.
   * Single-flight deduplicated so concurrent 401s never reuse a rotated refresh token (§2.2 step 6).
   */
  async refresh(): Promise<AuthSession | null> {
    if (this.refreshInFlight) {
      return this.refreshInFlight;
    }
    const current = this.session;
    if (!current || !current.refreshToken) {
      return null;
    }

    const promise = (async (): Promise<AuthSession | null> => {
      try {
        const resp = await this.opts.authService.refresh(
          create(RefreshRequestSchema, {
            refreshToken: current.refreshToken,
            deviceId: current.deviceId,
            deviceInfo: this.buildDeviceInfo()
          })
        );
        const rotated: AuthSession = {
          ...current,
          accessToken: resp.accessToken,
          accessExpiresAt: Number(resp.accessExpiresAt),
          refreshToken: resp.refreshToken,
          refreshExpiresAt: Number(resp.refreshExpiresAt)
        };
        this.setSession(rotated);
        return rotated;
      } catch (err) {
        const ge = parseGuildError(err);
        if (isDeviceRevoked(ge)) {
          this.setSession(null);
        }
        throw ge;
      } finally {
        this.refreshInFlight = null;
      }
    })();

    this.refreshInFlight = promise;
    return promise;
  }

  /** Sign out and revoke the current session on guildd. */
  async logout(): Promise<void> {
    const hadSession = this.session !== null && !this.session.isFakeHubDevSession;
    try {
      if (hadSession) {
        await this.opts.authService.logout(
          create(LogoutRequestSchema, {
            idempotencyKey: createIdempotencyKey(this.now())
          })
        );
      }
    } catch (err) {
      // Clear local session even if server already revoked/expired the token.
      const ge = parseGuildError(err);
      if (!(ge instanceof GuildError)) {
        // Swallow unreachable errors on logout while clearing memory.
      }
    } finally {
      this.setSession(null);
    }
  }

  /**
   * Dev helper for loopback `tools/fakehub` (WP-024): fetches `/dev/info` to list seeded accounts.
   */
  async fetchFakeHubInfo(hubOrigin?: string): Promise<FakeHubDevInfo> {
    const url = new URL('/dev/info', hubOrigin || this.resolveOrigin());
    const res = await this.fetchImpl(url.toString(), {
      method: 'GET',
      headers: { Accept: 'application/json' }
    });
    if (!res.ok) {
      throw new Error(`FakeHub /dev/info returned HTTP ${res.status}`);
    }
    return (await res.json()) as FakeHubDevInfo;
  }

  /**
   * Sign in using a pre-seeded loopback `tools/fakehub` dev account (e.g. `owner`, `admin`, `developer`).
   */
  async signInWithFakeHub(
    accountLabel = 'owner',
    hubOrigin?: string
  ): Promise<{ session: AuthSession; info: FakeHubDevInfo }> {
    const info = await this.fetchFakeHubInfo(hubOrigin);
    const token = info.tokens[accountLabel];
    if (!token) {
      const available = Object.keys(info.tokens).join(', ');
      throw new Error(`Unknown FakeHub account "${accountLabel}". Available: ${available || 'none'}`);
    }
    const devDeviceId = info.device_ids[accountLabel] || this.deviceId;
    const memberId = info.member_ids?.[accountLabel] ?? accountLabel;
    const nowMs = this.now();
    const session: AuthSession = {
      accessToken: token,
      accessExpiresAt: nowMs + 15 * 60_000,
      refreshToken: '',
      refreshExpiresAt: nowMs + 30 * 24 * 3600_000,
      memberId,
      deviceId: devDeviceId,
      privacy: { currentVersion: 0, ackedVersion: 0 },
      reauthAt: nowMs,
      isFakeHubDevSession: true
    };
    this.setSession(session);
    return { session, info };
  }

  private buildDeviceInfo() {
    const ua =
      this.opts.windowObj?.navigator?.userAgent ??
      (typeof navigator !== 'undefined' ? navigator.userAgent : 'web');
    return create(DeviceInfoSchema, {
      deviceId: this.deviceId,
      clientKind: ClientKind.H5,
      appVersion: this.opts.appVersion ?? '0.1.0',
      buildNumber: this.opts.buildNumber ?? '1',
      osVersion: ua.slice(0, 64),
      deviceName: this.feishuEnv.isFeishuWebview ? 'Feishu H5' : 'Web Browser',
      language: this.opts.getLanguage?.() ?? 'en'
    });
  }

  private requestFeishuCodeFromJSSDK(win: FeishuJSSDKWindow, appId: string): Promise<string> {
    return new Promise<string>((resolve, reject) => {
      const invoke = () => {
        if (typeof win.tt?.requestAccess === 'function') {
          win.tt.requestAccess({
            appID: appId,
            scopeList: [],
            success: (res) => {
              if (res?.code) resolve(res.code);
              else reject(new Error('Feishu requestAccess returned empty code'));
            },
            fail: (err) => reject(new Error(err?.errString || err?.errMsg || 'Feishu requestAccess failed'))
          });
          return;
        }
        if (typeof win.tt?.requestAuthCode === 'function') {
          win.tt.requestAuthCode({
            appId,
            success: (res) => {
              if (res?.code) resolve(res.code);
              else reject(new Error('Feishu requestAuthCode returned empty code'));
            },
            fail: (err) => reject(new Error(err?.errString || err?.errMsg || 'Feishu requestAuthCode failed'))
          });
          return;
        }
        reject(new Error('No Feishu H5 authorization API available'));
      };

      if (typeof win.h5sdk?.ready === 'function') {
        win.h5sdk.error?.((err) => reject(err instanceof Error ? err : new Error(String(err))));
        win.h5sdk.ready(invoke);
      } else {
        invoke();
      }
    });
  }

  private resolveOrigin(): string {
    if (this.opts.hubOrigin) return this.opts.hubOrigin;
    if (typeof window !== 'undefined' && window.location?.origin) {
      return window.location.origin;
    }
    return 'http://127.0.0.1:8480';
  }

  private loadOrCreateDeviceId(): string {
    const store = this.getLocalStorage();
    const existing = store?.getItem(DEVICE_ID_STORAGE_KEY);
    if (existing && /^[A-Za-z0-9_-]{4,64}$/.test(existing)) {
      return existing;
    }
    const created = createDeviceId(this.now());
    try {
      store?.setItem(DEVICE_ID_STORAGE_KEY, created);
    } catch {
      // Storage unavailable (private mode); keep in-memory ID.
    }
    return created;
  }

  private savePendingPkce(pending: PendingPKCE): void {
    const store = this.getSessionStorage();
    try {
      store?.setItem(PENDING_PKCE_SESSION_KEY, JSON.stringify(pending));
    } catch {
      // Ignore storage quota errors.
    }
  }

  private consumePendingPkce(): PendingPKCE | null {
    const store = this.getSessionStorage();
    if (!store) return null;
    try {
      const raw = store.getItem(PENDING_PKCE_SESSION_KEY);
      store.removeItem(PENDING_PKCE_SESSION_KEY);
      if (!raw) return null;
      return JSON.parse(raw) as PendingPKCE;
    } catch {
      return null;
    }
  }

  private getSessionStorage(): Pick<Storage, 'getItem' | 'setItem' | 'removeItem'> | null {
    if (this.opts.sessionStorage) return this.opts.sessionStorage;
    if (typeof sessionStorage !== 'undefined') return sessionStorage;
    return null;
  }

  private getLocalStorage(): Pick<Storage, 'getItem' | 'setItem'> | null {
    if (this.opts.localStorage) return this.opts.localStorage;
    if (typeof localStorage !== 'undefined') return localStorage;
    return null;
  }
}
