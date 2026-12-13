// Connect-ES RPC client factory for Guild Hall (Dev Plan §2.1, §2.2, §2.6, §11.2, ADR 0075).
// Mounts at `/rpc` (binary protobuf by default, JSON optional for debugging), attaches
// Authorization Bearer, X-Request-Id correlation ID, X-Guildhall-Protocol-Version,
// parses canonical ErrorDetail with ADR 0013 alias normalization, and coordinates
// token refresh, reauth_required, privacy_ack_required, and device_revoked hooks.

import { createClient, type Client, type Interceptor, type Transport } from '@connectrpc/connect';
import { createConnectTransport } from '@connectrpc/connect-web';
import type { DescService } from '@bufbuild/protobuf';
import { AuthService } from '$lib/gen/guildhall/v1/auth_pb';
import { MeService } from '$lib/gen/guildhall/v1/me_pb';
import {
  GuildError,
  isDeviceRevoked,
  isPrivacyAckRequired,
  isReauthRequired,
  isTokenExpired,
  parseGuildError
} from './errors';
import { createCorrelationId } from './idempotency';

export const HEADER_REQUEST_ID = 'X-Request-Id';
export const HEADER_PROTOCOL_VERSION = 'X-Guildhall-Protocol-Version';
export const HEADER_IDEMPOTENCY_KEY = 'X-Idempotency-Key';
export const DEFAULT_PROTOCOL_VERSION = 1;
export const DEFAULT_RPC_TIMEOUT_MS = 10_000;

const PUBLIC_PROCEDURES = new Set([
  '/guildhall.v1.AuthService/StartFeishuLogin',
  '/guildhall.v1.AuthService/CompleteLogin',
  '/guildhall.v1.AuthService/Refresh',
  '/guildhall.v1.AuthService/PairWall'
]);

/** Resolve a hub origin or path into the Connect RPC base URL ending in `/rpc`. */
export function resolveRpcBaseUrl(hubOriginOrBase?: string): string {
  if (!hubOriginOrBase || hubOriginOrBase.trim() === '') {
    return '/rpc';
  }
  const trimmed = hubOriginOrBase.trim().replace(/\/+$/, '');
  if (trimmed === '/rpc' || trimmed.endsWith('/rpc')) {
    return trimmed;
  }
  return `${trimmed}/rpc`;
}

export interface GuildClientOptions {
  /** Hub origin (e.g. `https://guildhall.tailnet.ts.net` or `http://127.0.0.1:8480`) or `/rpc`. */
  baseUrl?: string;
  /** Binary protobuf (`application/proto`, default true per §2.1) or JSON (`application/json`). */
  useBinaryFormat?: boolean;
  /** Guild Hall wire protocol version header value (default 1). */
  protocolVersion?: number;
  /** Default unary call timeout in ms (default 10_000 per Master Plan C1). */
  defaultTimeoutMs?: number;
  /** Returns the current in-memory Bearer access token. */
  getAccessToken?: () => string | null | undefined | Promise<string | null | undefined>;
  /**
   * Called once when an authenticated RPC fails with `unauthenticated/token_expired`.
   * Return the freshly rotated access token to retry the RPC once, or null to fail.
   */
  onTokenExpired?: () => Promise<string | null>;
  /**
   * Called when an H5 emergency RPC fails with `unauthenticated/reauth_required` (§2.2 step 9).
   * Return `true` after fresh Feishu re-authentication completes to retry the RPC once.
   */
  onReauthRequired?: (error: GuildError, procedure: string) => Promise<boolean> | boolean | void;
  /** Called when an RPC fails with `failed_precondition/privacy_ack_required` (§2.2 step 8, R38). */
  onPrivacyAckRequired?: (error: GuildError) => void;
  /** Called when an RPC fails with `device_revoked` or `member_deactivated`. */
  onDeviceRevoked?: (error: GuildError) => void;
  /** Optional custom fetch implementation (for tests or custom credentials). */
  fetch?: typeof globalThis.fetch;
  /** Optional extra Connect interceptors appended after the built-in Guild Hall interceptor. */
  interceptors?: Interceptor[];
}

export interface GuildClient {
  readonly baseUrl: string;
  readonly transport: Transport;
  /** Create a typed Connect-ES client for any generated protobuf `DescService`. */
  service<T extends DescService>(desc: T): Client<T>;
  /** Pre-bound `AuthService` client. */
  readonly auth: Client<typeof AuthService>;
  /** Pre-bound `MeService` client. */
  readonly me: Client<typeof MeService>;
}

function procedureFromUrl(url: string): string {
  const idx = url.indexOf('/guildhall.v1.');
  if (idx >= 0) {
    return url.slice(idx);
  }
  return url;
}

function createGuildInterceptor(options: GuildClientOptions): Interceptor {
  const protoVersion = String(options.protocolVersion ?? DEFAULT_PROTOCOL_VERSION);

  return (next) => async (req) => {
    const procedure = procedureFromUrl(req.url);
    const isPublic = PUBLIC_PROCEDURES.has(procedure);

    if (!req.header.get(HEADER_REQUEST_ID)) {
      req.header.set(HEADER_REQUEST_ID, createCorrelationId());
    }
    if (!req.header.get(HEADER_PROTOCOL_VERSION)) {
      req.header.set(HEADER_PROTOCOL_VERSION, protoVersion);
    }

    const applyBearer = async (overrideToken?: string | null) => {
      if (isPublic && !overrideToken) return;
      const token =
        overrideToken !== undefined ? overrideToken : await options.getAccessToken?.();
      if (token) {
        req.header.set('Authorization', `Bearer ${token}`);
      }
    };

    if (!req.header.get('Authorization')) {
      await applyBearer();
    }

    try {
      return await next(req);
    } catch (err) {
      const guildErr = parseGuildError(err);

      if (isDeviceRevoked(guildErr)) {
        options.onDeviceRevoked?.(guildErr);
        throw guildErr;
      }

      if (isPrivacyAckRequired(guildErr)) {
        options.onPrivacyAckRequired?.(guildErr);
        throw guildErr;
      }

      if (!isPublic && isTokenExpired(guildErr) && options.onTokenExpired) {
        const refreshed = await options.onTokenExpired();
        if (refreshed) {
          req.header.set(HEADER_REQUEST_ID, createCorrelationId());
          await applyBearer(refreshed);
          try {
            return await next(req);
          } catch (retryErr) {
            const parsedRetry = parseGuildError(retryErr);
            if (isDeviceRevoked(parsedRetry)) {
              options.onDeviceRevoked?.(parsedRetry);
            } else if (isPrivacyAckRequired(parsedRetry)) {
              options.onPrivacyAckRequired?.(parsedRetry);
            }
            throw parsedRetry;
          }
        }
      }

      if (!isPublic && isReauthRequired(guildErr) && options.onReauthRequired) {
        const reauthed = await options.onReauthRequired(guildErr, procedure);
        if (reauthed) {
          req.header.set(HEADER_REQUEST_ID, createCorrelationId());
          await applyBearer();
          try {
            return await next(req);
          } catch (retryErr) {
            throw parseGuildError(retryErr);
          }
        }
      }

      throw guildErr;
    }
  };
}

/** Create a Connect-Web Transport configured for Guild Hall `/rpc/`. */
export function createGuildTransport(options: GuildClientOptions = {}): Transport {
  const baseUrl = resolveRpcBaseUrl(options.baseUrl);
  const baseFetch = options.fetch ?? globalThis.fetch.bind(globalThis);
  const fetchWithCredentials: typeof globalThis.fetch = (input, init) =>
    baseFetch(input, {
      credentials: 'same-origin',
      ...init
    });

  return createConnectTransport({
    baseUrl,
    useBinaryFormat: options.useBinaryFormat ?? true,
    defaultTimeoutMs: options.defaultTimeoutMs ?? DEFAULT_RPC_TIMEOUT_MS,
    fetch: fetchWithCredentials,
    interceptors: [createGuildInterceptor(options), ...(options.interceptors ?? [])]
  });
}

/** Create a Guild Hall RPC client with lazy per-service binding. */
export function createGuildClient(options: GuildClientOptions = {}): GuildClient {
  const baseUrl = resolveRpcBaseUrl(options.baseUrl);
  const transport = createGuildTransport(options);

  return {
    baseUrl,
    transport,
    service<T extends DescService>(desc: T): Client<T> {
      return createClient(desc, transport);
    },
    auth: createClient(AuthService, transport),
    me: createClient(MeService, transport)
  };
}
