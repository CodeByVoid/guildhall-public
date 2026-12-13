import { create, toBinary } from '@bufbuild/protobuf';
import { Code, ConnectError } from '@connectrpc/connect';
import { afterEach, describe, expect, it, vi } from 'vitest';
import {
  CompleteLoginResponseSchema,
  RefreshResponseSchema,
  StartFeishuLoginResponseSchema
} from '$lib/gen/guildhall/v1/auth_pb';
import {
  ErrorDetailSchema,
  FieldErrorSchema,
  PrivacyStateSchema
} from '$lib/gen/guildhall/v1/common_pb';
import { GetMeRequestSchema, GetMeResponseSchema } from '$lib/gen/guildhall/v1/me_pb';
import {
  ClientFrameSchema,
  EventSchema,
  PongSchema,
  ResyncSchema,
  ServerFrameSchema,
  SnapshotSchema,
  ThreadSnapshotSchema,
  WelcomeSchema,
  type ClientFrame,
  type ServerFrame
} from '$lib/gen/guildhall/v1/stream_pb';
import { fromBinary } from '@bufbuild/protobuf';
import {
  AuthClient,
  ERROR_REASON_ALIASES,
  HEADER_PROTOCOL_VERSION,
  HEADER_REQUEST_ID,
  type GuildClient,
  createCorrelationId,
  createDeviceId,
  createGuildClient,
  createIdempotencyKey,
  detectFeishuEnvironment,
  isDeviceRevoked,
  isPrivacyAckRequired,
  isReauthRequired,
  isTokenExpired,
  normalizeErrorReason,
  parseGuildError,
  resolveRpcBaseUrl
} from './index';
import {
  STREAM_SUBPROTOCOL,
  StreamClient,
  StreamCloseCode,
  type WebSocketLike
} from './stream';

describe('idempotency & correlation IDs', () => {
  it('generates prefixed ULIDs and RFC 9562 UUIDv7 keys', () => {
    const corr = createCorrelationId(1797120000000);
    expect(corr).toMatch(/^req_[0-9A-HJKMNP-TV-Z]{26}$/);

    const dev = createDeviceId(1797120000000);
    expect(dev).toMatch(/^dev_[0-9A-HJKMNP-TV-Z]{26}$/);
    expect(dev.length).toBeLessThanOrEqual(64);

    const k1 = createIdempotencyKey(1797120000000);
    const k2 = createIdempotencyKey(1797120001000);
    expect(k1).toMatch(/^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/);
    expect(k2.slice(0, 13) > k1.slice(0, 13)).toBe(true);
  });
});

describe('canonical error parser & ADR 0013 alias normalization', () => {
  it('normalizes every ADR 0013 / contracts/errors.md alias to its canonical lower_snake reason', () => {
    for (const [alias, canonical] of Object.entries(ERROR_REASON_ALIASES)) {
      expect(normalizeErrorReason(alias)).toBe(canonical);
      expect(normalizeErrorReason(alias.toUpperCase())).toBe(canonical);
    }
    expect(normalizeErrorReason('PROFILE_EXCEEDS_HARDWARE')).toBe('profile_exceeds_hardware');
    expect(normalizeErrorReason('setting_invalid:buildq.exclusive_window')).toBe(
      'setting_invalid:buildq.exclusive_window'
    );
    expect(normalizeErrorReason('policy:red_line')).toBe('policy:red_line');
  });

  it('extracts ErrorDetail fields, correlation ID, retryAfterMs, and normalizes aliases from ConnectError', () => {
    const detail = create(ErrorDetailSchema, {
      reason: 'privacy_notice_required',
      message: 'Please acknowledge privacy notice',
      correlationId: 'req_01JTEST0000000000000000001',
      retryAfterMs: 2500n,
      fieldErrors: [
        create(FieldErrorSchema, {
          field: 'start',
          reason: 'START_EQUALS_END',
          message: 'start equals end'
        })
      ],
      params: { version: '2' },
      link: 'guildhall://privacy'
    });

    const connectErr = new ConnectError(
      'privacy notice required',
      Code.FailedPrecondition,
      { 'x-request-id': 'req_fallback' },
      [{ desc: ErrorDetailSchema, value: detail }]
    );

    const parsed = parseGuildError(connectErr);
    expect(parsed.code).toBe(Code.FailedPrecondition);
    expect(parsed.reason).toBe('privacy_ack_required');
    expect(parsed.rawReason).toBe('privacy_notice_required');
    expect(parsed.correlationId).toBe('req_01JTEST0000000000000000001');
    expect(parsed.retryAfterMs).toBe(2500);
    expect(parsed.fieldErrors).toEqual([
      { field: 'start', reason: 'start_equals_end', message: 'start equals end' }
    ]);
    expect(parsed.params).toEqual({ version: '2' });
    expect(isPrivacyAckRequired(parsed)).toBe(true);

    const reauthErr = parseGuildError(
      new ConnectError('step up', Code.Unauthenticated, undefined, [
        {
          desc: ErrorDetailSchema,
          value: create(ErrorDetailSchema, { reason: 'step_up_required' })
        }
      ])
    );
    expect(reauthErr.reason).toBe('reauth_required');
    expect(isReauthRequired(reauthErr)).toBe(true);

    const conflictErr = parseGuildError(
      new ConnectError('conflict', Code.FailedPrecondition, undefined, [
        {
          desc: ErrorDetailSchema,
          value: create(ErrorDetailSchema, { reason: 'setting_version_conflict' })
        }
      ])
    );
    expect(conflictErr.code).toBe(Code.Aborted);
    expect(conflictErr.reason).toBe('version_conflict');
  });
});

function connectErrorResponse(code: string, reason: string, message: string, httpStatus = 401): Response {
  const detailBytes = toBinary(
    ErrorDetailSchema,
    create(ErrorDetailSchema, { reason, message, correlationId: 'req_01JTESTERR00000000000000' })
  );
  const b64 = Buffer.from(detailBytes).toString('base64');
  return new Response(
    JSON.stringify({
      code,
      message,
      details: [{ type: 'guildhall.v1.ErrorDetail', value: b64 }]
    }),
    {
      status: httpStatus,
      headers: { 'Content-Type': 'application/json' }
    }
  );
}

describe('Connect-ES GuildClient transport & interceptors', () => {
  it('resolves RPC base URLs cleanly', () => {
    expect(resolveRpcBaseUrl()).toBe('/rpc');
    expect(resolveRpcBaseUrl('https://hub.tailnet.ts.net')).toBe('https://hub.tailnet.ts.net/rpc');
    expect(resolveRpcBaseUrl('https://hub.tailnet.ts.net/rpc/')).toBe('https://hub.tailnet.ts.net/rpc');
  });

  it('sends Bearer auth, correlation ID, protocol version, refreshes on token_expired, and signals privacy/reauth', async () => {
    let currentToken = 'expired-tok';
    const seenAuthHeaders: string[] = [];
    const seenCorrIds: string[] = [];
    const seenProtoVersions: string[] = [];
    let callCount = 0;

    const mockFetch: typeof globalThis.fetch = async (_input, init) => {
      callCount++;
      const headers = new Headers(init?.headers);
      seenAuthHeaders.push(headers.get('Authorization') ?? '');
      seenCorrIds.push(headers.get(HEADER_REQUEST_ID) ?? '');
      seenProtoVersions.push(headers.get(HEADER_PROTOCOL_VERSION) ?? '');

      if (callCount === 1) {
        return connectErrorResponse('unauthenticated', 'token_expired', 'token expired', 401);
      }
      const body = toBinary(GetMeResponseSchema, create(GetMeResponseSchema, { isOwner: true }));
      return new Response(body, {
        status: 200,
        headers: { 'Content-Type': 'application/proto' }
      });
    };

    const client = createGuildClient({
      baseUrl: 'https://hub.example.test',
      fetch: mockFetch,
      getAccessToken: () => currentToken,
      onTokenExpired: async () => {
        currentToken = 'fresh-tok';
        return currentToken;
      }
    });

    const resp = await client.me.getMe(create(GetMeRequestSchema, {}));
    expect(resp.isOwner).toBe(true);
    expect(callCount).toBe(2);
    expect(seenAuthHeaders).toEqual(['Bearer expired-tok', 'Bearer fresh-tok']);
    expect(seenProtoVersions).toEqual(['1', '1']);
    expect(seenCorrIds[0]).toMatch(/^req_/);
    expect(seenCorrIds[1]).toMatch(/^req_/);
    expect(seenCorrIds[0]).not.toBe(seenCorrIds[1]);
  });

  it('triggers onPrivacyAckRequired, onReauthRequired retry, and onDeviceRevoked hooks', async () => {
    const onPrivacy = vi.fn();
    const onRevoked = vi.fn();

    const privacyClient = createGuildClient({
      baseUrl: 'https://hub.example.test',
      getAccessToken: () => 'tok',
      onPrivacyAckRequired: onPrivacy,
      fetch: async () =>
        connectErrorResponse('failed_precondition', 'privacy_notice_required', 'ack required', 412)
    });

    await expect(privacyClient.me.getMe(create(GetMeRequestSchema, {}))).rejects.toMatchObject({
      reason: 'privacy_ack_required'
    });
    expect(onPrivacy).toHaveBeenCalledTimes(1);

    let reauthAttempt = 0;
    const onReauth = vi.fn(async () => true);
    const reauthClient = createGuildClient({
      baseUrl: 'https://hub.example.test',
      getAccessToken: () => 'tok',
      onReauthRequired: onReauth,
      fetch: async () => {
        reauthAttempt++;
        if (reauthAttempt === 1) {
          return connectErrorResponse('unauthenticated', 'step_up_required', 'reauth', 401);
        }
        return new Response(toBinary(GetMeResponseSchema, create(GetMeResponseSchema, {})), {
          status: 200,
          headers: { 'Content-Type': 'application/proto' }
        });
      }
    });
    await reauthClient.me.getMe(create(GetMeRequestSchema, {}));
    expect(onReauth).toHaveBeenCalledTimes(1);
    expect(reauthAttempt).toBe(2);

    const revokedClient = createGuildClient({
      baseUrl: 'https://hub.example.test',
      getAccessToken: () => 'tok',
      onDeviceRevoked: onRevoked,
      fetch: async () => connectErrorResponse('unauthenticated', 'device_revoked', 'revoked', 401)
    });
    try {
      await revokedClient.me.getMe(create(GetMeRequestSchema, {}));
      expect.fail('expected error');
    } catch (err) {
      expect(isDeviceRevoked(err)).toBe(true);
      expect(isTokenExpired(err)).toBe(false);
    }
    expect(onRevoked).toHaveBeenCalledTimes(1);
  });
});

class FakeWebSocket implements WebSocketLike {
  binaryType = 'arraybuffer';
  readyState = 0;
  protocol = STREAM_SUBPROTOCOL;
  onopen: ((ev: unknown) => void) | null = null;
  onmessage: ((ev: { data: unknown }) => void) | null = null;
  onerror: ((ev: unknown) => void) | null = null;
  onclose: ((ev: { code: number; reason: string }) => void) | null = null;

  readonly sentFrames: ClientFrame[] = [];
  closedWith: { code?: number; reason?: string } | null = null;

  constructor(
    readonly url: string,
    readonly protocols?: string | string[]
  ) {}

  send(data: string | ArrayBuffer | Uint8Array): void {
    if (data instanceof Uint8Array) {
      this.sentFrames.push(fromBinary(ClientFrameSchema, data));
    } else if (data instanceof ArrayBuffer) {
      this.sentFrames.push(fromBinary(ClientFrameSchema, new Uint8Array(data)));
    }
  }

  close(code?: number, reason?: string): void {
    this.readyState = 3;
    this.closedWith = { code, reason };
  }

  simulateOpen(): void {
    this.readyState = 1;
    this.onopen?.({});
  }

  simulateServerFrame(frame: ServerFrame): void {
    const bytes = toBinary(ServerFrameSchema, frame);
    this.onmessage?.({ data: bytes });
  }

  simulateClose(code: number, reason = ''): void {
    this.readyState = 3;
    this.onclose?.({ code, reason });
  }
}

describe('StreamClient WebSocket protocol', () => {
  afterEach(() => {
    vi.useRealTimers();
  });

  it('negotiates guildhall.v1, sends Hello, enforces privacy gate, detects gaps, handles Resync, Ping/Pong, and backoff 1s..30s', async () => {
    vi.useFakeTimers();
    const sockets: FakeWebSocket[] = [];
    const received: ServerFrame[] = [];
    const onPrivacy = vi.fn();
    const onRevoked = vi.fn();

    const stream = new StreamClient({
      url: 'https://hub.example.test',
      deviceId: 'dev_01JTEST0000000000000000001',
      appVersion: '0.1.0',
      getLanguage: () => 'zh-Hans',
      getAccessToken: () => 'tok_123',
      backoffJitter: 0,
      onPrivacyAckRequired: onPrivacy,
      onDeviceRevoked: onRevoked,
      webSocketFactory: (url, protocols) => {
        const ws = new FakeWebSocket(url, protocols);
        sockets.push(ws);
        return ws;
      }
    });

    stream.subscribe('me', (f) => received.push(f));
    stream.subscribe('thread:thr_1', (f) => received.push(f));
    stream.connect();

    await vi.advanceTimersByTimeAsync(0);
    expect(sockets.length).toBe(1);
    expect(sockets[0].url).toBe('wss://hub.example.test/stream');
    expect(sockets[0].protocols).toEqual([STREAM_SUBPROTOCOL]);

    // Open triggers Hello
    sockets[0].simulateOpen();
    expect(sockets[0].sentFrames.length).toBe(1);
    expect(sockets[0].sentFrames[0].frame.case).toBe('hello');
    if (sockets[0].sentFrames[0].frame.case === 'hello') {
      expect(sockets[0].sentFrames[0].frame.value.language).toBe('zh-Hans');
      expect(sockets[0].sentFrames[0].frame.value.protocolVersion).toBe(1);
    }

    // Welcome with unacked privacy only subscribes to `me` (§2.2 step 8)
    sockets[0].simulateServerFrame(
      create(ServerFrameSchema, {
        frame: {
          case: 'welcome',
          value: create(WelcomeSchema, {
            bootId: 'boot_1',
            serverTime: BigInt(Date.now() + 500),
            protocolVersion: 1,
            privacy: create(PrivacyStateSchema, { currentVersion: 2, ackedVersion: 1 })
          })
        }
      })
    );
    expect(onPrivacy).toHaveBeenCalledTimes(1);
    const subsWhileBlocked = sockets[0].sentFrames.filter((f) => f.frame.case === 'subscribe');
    expect(subsWhileBlocked.map((f) => (f.frame.case === 'subscribe' ? f.frame.value.topic : ''))).toEqual([
      'me'
    ]);

    // Clearing privacy gate immediately subscribes queued non-`me` topics
    stream.clearPrivacyGate();
    const subsAfterClear = sockets[0].sentFrames.filter((f) => f.frame.case === 'subscribe');
    expect(subsAfterClear.map((f) => (f.frame.case === 'subscribe' ? f.frame.value.topic : ''))).toEqual([
      'me',
      'thread:thr_1'
    ]);

    // Snapshot seq 5, in-order seq 6, then GAP seq 8 -> must re-subscribe fromSeq: 6n
    sockets[0].simulateServerFrame(
      create(ServerFrameSchema, {
        frame: {
          case: 'snapshot',
          value: create(SnapshotSchema, {
            topic: 'thread:thr_1',
            seq: 5n,
            state: { case: 'thread', value: create(ThreadSnapshotSchema, {}) }
          })
        }
      })
    );
    sockets[0].simulateServerFrame(
      create(ServerFrameSchema, {
        frame: {
          case: 'event',
          value: create(EventSchema, { topic: 'thread:thr_1', seq: 6n, type: 'unknown.noop' })
        }
      })
    );
    sockets[0].simulateServerFrame(
      create(ServerFrameSchema, {
        frame: {
          case: 'event',
          value: create(EventSchema, { topic: 'thread:thr_1', seq: 8n, type: 'unknown.gap' })
        }
      })
    );
    const gapSub = sockets[0].sentFrames[sockets[0].sentFrames.length - 1];
    expect(gapSub.frame.case).toBe('subscribe');
    if (gapSub.frame.case === 'subscribe') {
      expect(gapSub.frame.value.topic).toBe('thread:thr_1');
      expect(gapSub.frame.value.fromSeq).toBe(6n);
    }

    // Server Resync -> must re-subscribe fromSeq: 0n
    sockets[0].simulateServerFrame(
      create(ServerFrameSchema, {
        frame: {
          case: 'resync',
          value: create(ResyncSchema, { topic: 'thread:thr_1', reason: 'too_old' })
        }
      })
    );
    const resyncSub = sockets[0].sentFrames[sockets[0].sentFrames.length - 1];
    expect(resyncSub.frame.case).toBe('subscribe');
    if (resyncSub.frame.case === 'subscribe') {
      expect(resyncSub.frame.value.topic).toBe('thread:thr_1');
      expect(resyncSub.frame.value.fromSeq).toBe(0n);
    }

    // Ping every 25 s and respond with Pong
    await vi.advanceTimersByTimeAsync(25_000);
    const pingFrame = sockets[0].sentFrames[sockets[0].sentFrames.length - 1];
    expect(pingFrame.frame.case).toBe('ping');
    if (pingFrame.frame.case === 'ping') {
      sockets[0].simulateServerFrame(
        create(ServerFrameSchema, {
          frame: {
            case: 'pong',
            value: create(PongSchema, { nonce: pingFrame.frame.value.nonce })
          }
        })
      );
    }

    // Exponential backoff 1s -> 2s -> 4s -> 8s -> 16s -> 30s -> 30s
    expect(stream.computeBackoffMs(1)).toBe(1_000);
    expect(stream.computeBackoffMs(2)).toBe(2_000);
    expect(stream.computeBackoffMs(3)).toBe(4_000);
    expect(stream.computeBackoffMs(4)).toBe(8_000);
    expect(stream.computeBackoffMs(5)).toBe(16_000);
    expect(stream.computeBackoffMs(6)).toBe(30_000);
    expect(stream.computeBackoffMs(7)).toBe(30_000);

    // Transient close triggers reconnect after 1 s
    sockets[0].simulateClose(1006, 'network drop');
    expect(stream.state.status).toBe('reconnecting');
    await vi.advanceTimersByTimeAsync(1_000);
    expect(sockets.length).toBe(2);

    // Device revoked (4003) stops reconnecting
    sockets[1].simulateClose(StreamCloseCode.DEVICE_REVOKED, 'device revoked');
    expect(onRevoked).toHaveBeenCalledTimes(1);
    expect(stream.state.status).toBe('closed');
    await vi.advanceTimersByTimeAsync(60_000);
    expect(sockets.length).toBe(2);

    stream.disconnect();
  });
});

describe('AuthClient Feishu JSSDK, Browser PKCE OAuth, single-flight refresh, and FakeHub helper', () => {
  it('detects Feishu webview and completes JSSDK sign-in cleanly', async () => {
    const fakeWin = {
      h5sdk: { ready: (cb: () => void) => cb() },
      tt: {
        requestAccess: vi.fn((opts: { success?: (r: { code: string }) => void }) => {
          opts.success?.({ code: 'feishu_js_code_99' });
        })
      },
      navigator: { userAgent: 'Mozilla/5.0 Lark/7.0' }
    };

    expect(detectFeishuEnvironment(fakeWin)).toEqual({
      isFeishuWebview: true,
      hasRequestAccess: true,
      hasRequestAuthCode: false
    });

    const authService = {
      startFeishuLogin: vi.fn(async () =>
        create(StartFeishuLoginResponseSchema, {
          authorizeUrl: 'https://open.feishu.cn/authen?client_id=cli_guildhall',
          state: 'st_js_1',
          expiresAt: BigInt(Date.now() + 600_000)
        })
      ),
      completeLogin: vi.fn(async () =>
        create(CompleteLoginResponseSchema, {
          accessToken: 'acc_js',
          accessExpiresAt: BigInt(Date.now() + 900_000),
          refreshToken: 'ref_js',
          refreshExpiresAt: BigInt(Date.now() + 86_400_000),
          memberId: 'mem_1',
          deviceId: 'dev_1',
          privacy: create(PrivacyStateSchema, { currentVersion: 1, ackedVersion: 1 })
        })
      ),
      refresh: vi.fn(),
      logout: vi.fn()
    };

    const mockFetch: typeof globalThis.fetch = async (url) => {
      expect(String(url)).toContain('/auth/feishu/callback?code=feishu_js_code_99&state=st_js_1');
      return new Response(null, {
        status: 302,
        headers: { Location: '/app/auth/callback?code=otc_from_cb&state=st_js_1' }
      });
    };

    const client = new AuthClient({
      authService: authService as unknown as GuildClient['auth'],
      hubOrigin: 'https://hub.example.test',
      windowObj: fakeWin,
      fetch: mockFetch
    });

    const session = await client.signInWithFeishuJSSDK();
    expect(session.accessToken).toBe('acc_js');
    expect(session.memberId).toBe('mem_1');
    expect(authService.completeLogin).toHaveBeenCalledTimes(1);
  });

  it('completes browser PKCE OAuth redirect, deduplicates concurrent refresh rotation, and writes zero secrets to localStorage', async () => {
    const localMap = new Map<string, string>();
    const sessionMap = new Map<string, string>();
    const localStorageStub = {
      getItem: (k: string) => localMap.get(k) ?? null,
      setItem: (k: string, v: string) => void localMap.set(k, v)
    };
    const sessionStorageStub = {
      getItem: (k: string) => sessionMap.get(k) ?? null,
      setItem: (k: string, v: string) => void sessionMap.set(k, v),
      removeItem: (k: string) => void sessionMap.delete(k)
    };

    let navigatedTo = '';
    const authService = {
      startFeishuLogin: vi.fn(async () =>
        create(StartFeishuLoginResponseSchema, {
          authorizeUrl: 'https://open.feishu.cn/authen?state=st_browser',
          state: 'st_browser',
          expiresAt: BigInt(Date.now() + 600_000)
        })
      ),
      completeLogin: vi.fn(async () =>
        create(CompleteLoginResponseSchema, {
          accessToken: 'secret_access_1',
          accessExpiresAt: BigInt(Date.now() + 900_000),
          refreshToken: 'secret_refresh_1',
          refreshExpiresAt: BigInt(Date.now() + 86_400_000),
          memberId: 'mem_browser',
          deviceId: 'dev_browser',
          privacy: create(PrivacyStateSchema, { currentVersion: 2, ackedVersion: 1 })
        })
      ),
      refresh: vi.fn(async () => {
        await new Promise((r) => setTimeout(r, 10));
        return create(RefreshResponseSchema, {
          accessToken: 'secret_access_2',
          accessExpiresAt: BigInt(Date.now() + 900_000),
          refreshToken: 'secret_refresh_2',
          refreshExpiresAt: BigInt(Date.now() + 86_400_000)
        });
      }),
      logout: vi.fn()
    };

    const client = new AuthClient({
      authService: authService as unknown as GuildClient['auth'],
      hubOrigin: 'https://hub.example.test',
      localStorage: localStorageStub,
      sessionStorage: sessionStorageStub,
      navigate: (u) => {
        navigatedTo = u;
      }
    });

    await client.startBrowserOAuth();
    expect(navigatedTo).toBe('https://open.feishu.cn/authen?state=st_browser');
    expect(sessionMap.size).toBe(1);

    const session = await client.handleOAuthCallback(
      'https://hub.example.test/app/auth/callback?code=otc_browser&state=st_browser'
    );
    expect(session.accessToken).toBe('secret_access_1');
    expect(sessionMap.size).toBe(0);

    // Security check (Dev Plan §11.5): ZERO tokens in localStorage.
    for (const val of localMap.values()) {
      expect(val).not.toContain('secret_access');
      expect(val).not.toContain('secret_refresh');
    }

    // Single-flight refresh rotation: two concurrent calls execute ONE Refresh RPC.
    const [r1, r2] = await Promise.all([client.refresh(), client.refresh()]);
    expect(authService.refresh).toHaveBeenCalledTimes(1);
    expect(r1?.accessToken).toBe('secret_access_2');
    expect(r2?.refreshToken).toBe('secret_refresh_2');
  });

  it('supports FakeHub loopback dev sign-in via /dev/info', async () => {
    const authService = {
      startFeishuLogin: vi.fn(),
      completeLogin: vi.fn(),
      refresh: vi.fn(),
      logout: vi.fn()
    };
    const client = new AuthClient({
      authService: authService as unknown as GuildClient['auth'],
      fetch: async () =>
        new Response(
          JSON.stringify({
            addr: '127.0.0.1:8480',
            profile: 'lean',
            scenarios: ['busy-thread'],
            tokens: { owner: 'fakehub_owner_tok' },
            device_ids: { owner: 'dev_fakehub_owner' }
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        )
    });

    const { session, info } = await client.signInWithFakeHub('owner', 'http://127.0.0.1:8480');
    expect(info.profile).toBe('lean');
    expect(session.accessToken).toBe('fakehub_owner_tok');
    expect(session.deviceId).toBe('dev_fakehub_owner');
    expect(session.isFakeHubDevSession).toBe(true);
  });
});
