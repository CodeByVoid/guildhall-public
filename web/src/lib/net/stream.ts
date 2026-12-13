// WebSocket StreamClient for `/stream` (Dev Plan §2.4, §11.6, Master Plan C2, ADR 0070).
// - Subprotocol `guildhall.v1`, binary protobuf frames by default (JSON optional)
// - Sends `Hello` first, tracks `Welcome.server_time` offset and `Welcome.privacy` gate
// - Per-topic sequencing with gap detection -> immediate `Subscribe{topic, from_seq}`
// - Server `Resync` -> immediate `Subscribe{topic, from_seq: 0}`
// - `Ping`/`Pong` keepalive every 25 s
// - Exponential backoff 1 s .. 30 s on transient disconnects
// - Handles close codes 4001/4003/4008/4009/4010/4011
// - Visibility pause: closes 30 s after hidden, reconnects on visible (Dev Plan §11.6)

import { create, fromBinary, fromJson, toBinary, toJson, type JsonValue } from '@bufbuild/protobuf';
import {
  ActivityPingSchema,
  ClientFrameSchema,
  HelloSchema,
  PingSchema,
  PresenceSchema,
  PresenceState,
  ServerFrameSchema,
  SubscribeSchema,
  TypingSchema,
  UnsubscribeSchema,
  type ClientFrame,
  type Event as StreamEvent,
  type ServerFrame,
  type StreamError,
  type Welcome
} from '$lib/gen/guildhall/v1/stream_pb';
import type { HubStatus } from '$lib/gen/guildhall/v1/hubstatus_pb';

export const STREAM_SUBPROTOCOL = 'guildhall.v1';
export const STREAM_PROTOCOL_VERSION = 1;
export const DEFAULT_PING_INTERVAL_MS = 25_000;
export const DEFAULT_PONG_TIMEOUT_MS = 10_000;
export const DEFAULT_BACKOFF_BASE_MS = 1_000;
export const DEFAULT_BACKOFF_MAX_MS = 30_000;
export const DEFAULT_HIDDEN_CLOSE_DELAY_MS = 30_000;

/** Server close codes defined by `backend/internal/stream/ports.go` (ADR 0070). */
export const StreamCloseCode = {
  UNAUTHENTICATED: 4001,
  DEVICE_REVOKED: 4003,
  SLOW_CONSUMER: 4008,
  BAD_PROTOCOL: 4009,
  SHUTTING_DOWN: 4010,
  REPLACED: 4011
} as const;

export type StreamConnectionStatus =
  | 'disconnected'
  | 'connecting'
  | 'connected'
  | 'reconnecting'
  | 'closed';

export interface StreamConnectionState {
  readonly status: StreamConnectionStatus;
  readonly attempt: number;
  readonly nextRetryAt: number | null;
  readonly disconnectedSince: number | null;
  readonly bootId: string;
  readonly serverTimeOffsetMs: number;
  readonly lastError: StreamError | null;
}

/** Minimal WebSocket shape for browser WebSocket and deterministic unit-test fakes. */
export interface WebSocketLike {
  binaryType: string;
  readonly readyState: number;
  readonly protocol?: string;
  onopen: ((ev: unknown) => void) | null;
  onmessage: ((ev: { data: unknown }) => void) | null;
  onerror: ((ev: unknown) => void) | null;
  onclose: ((ev: { code: number; reason: string }) => void) | null;
  send(data: string | ArrayBuffer | Uint8Array): void;
  close(code?: number, reason?: string): void;
}

export type WebSocketFactory = (url: string, protocols?: string | string[]) => WebSocketLike;

export interface StreamClientOptions {
  /** Full ws(s) URL (e.g. `wss://hub.ts.net/stream`) or hub origin; defaults to current origin `/stream`. */
  url?: string;
  /** Wire frame format (`binary` default per §2.1 & ADR 0070, or `json` for debug). */
  format?: 'binary' | 'json';
  deviceId: string;
  appVersion: string;
  getLanguage: () => string;
  getAccessToken: () => string | null | undefined | Promise<string | null | undefined>;
  /** Called on close 4001 to rotate access token before reconnecting. */
  onTokenExpired?: () => Promise<string | null>;
  /** Called on close 4003 (device revoked or member deactivated). Reconnect stops. */
  onDeviceRevoked?: (reason: string) => void;
  /** Called on close 4009 (bad protocol / client too old). Reconnect stops. */
  onProtocolError?: (reason: string) => void;
  /** Called on close 4011 (replaced by newer connection for same device). Reconnect stops. */
  onReplaced?: (reason: string) => void;
  /** Called when `Welcome.privacy` requires acknowledgement before subscribing to non-`me` topics. */
  onPrivacyAckRequired?: (welcome: Welcome) => void;
  onWelcome?: (welcome: Welcome) => void;
  onHubStatus?: (status: HubStatus) => void;
  onFrame?: (frame: ServerFrame) => void;
  onError?: (error: StreamError) => void;
  onStateChange?: (state: StreamConnectionState) => void;
  pingIntervalMs?: number;
  pongTimeoutMs?: number;
  backoffBaseMs?: number;
  backoffMaxMs?: number;
  /** Random jitter factor [0..1] applied to backoff (default 0.2; set 0 in deterministic tests). */
  backoffJitter?: number;
  hiddenCloseDelayMs?: number;
  webSocketFactory?: WebSocketFactory;
  now?: () => number;
}

interface TopicSubscription {
  topic: string;
  lastSeq: number;
  needsFullResync: boolean;
  listeners: Set<(frame: ServerFrame) => void>;
}

const WS_OPEN = 1;

/** Resolve an http(s)/ws(s) hub URL into the `/stream` WebSocket URL. */
export function resolveStreamUrl(urlOrOrigin?: string): string {
  if (!urlOrOrigin || urlOrOrigin.trim() === '') {
    if (typeof globalThis.location !== 'undefined') {
      const proto = globalThis.location.protocol === 'https:' ? 'wss:' : 'ws:';
      return `${proto}//${globalThis.location.host}/stream`;
    }
    return 'ws://127.0.0.1:8480/stream';
  }
  let u = urlOrOrigin.trim().replace(/\/+$/, '');
  if (u.startsWith('https://')) {
    u = `wss://${u.slice('https://'.length)}`;
  } else if (u.startsWith('http://')) {
    u = `ws://${u.slice('http://'.length)}`;
  }
  if (!u.endsWith('/stream')) {
    u = `${u}/stream`;
  }
  return u;
}

export class StreamClient {
  private readonly opts: StreamClientOptions;
  private readonly wsUrl: string;
  private readonly format: 'binary' | 'json';
  private readonly pingIntervalMs: number;
  private readonly pongTimeoutMs: number;
  private readonly backoffBaseMs: number;
  private readonly backoffMaxMs: number;
  private readonly backoffJitter: number;
  private readonly hiddenCloseDelayMs: number;
  private readonly wsFactory: WebSocketFactory;
  private readonly now: () => number;

  private ws: WebSocketLike | null = null;
  private welcomed = false;
  private privacyBlocked = false;
  private manuallyClosed = false;
  private pausedForHidden = false;

  private pingTimer: ReturnType<typeof setInterval> | null = null;
  private pongTimer: ReturnType<typeof setTimeout> | null = null;
  private reconnectTimer: ReturnType<typeof setTimeout> | null = null;
  private hiddenTimer: ReturnType<typeof setTimeout> | null = null;
  private pendingPingNonce: string | null = null;
  private pingCounter = 0;

  private readonly topics = new Map<string, TopicSubscription>();
  private readonly stateListeners = new Set<(state: StreamConnectionState) => void>();

  private connState: StreamConnectionState = {
    status: 'disconnected',
    attempt: 0,
    nextRetryAt: null,
    disconnectedSince: null,
    bootId: '',
    serverTimeOffsetMs: 0,
    lastError: null
  };

  constructor(options: StreamClientOptions) {
    this.opts = options;
    this.wsUrl = resolveStreamUrl(options.url);
    this.format = options.format ?? 'binary';
    this.pingIntervalMs = options.pingIntervalMs ?? DEFAULT_PING_INTERVAL_MS;
    this.pongTimeoutMs = options.pongTimeoutMs ?? DEFAULT_PONG_TIMEOUT_MS;
    this.backoffBaseMs = options.backoffBaseMs ?? DEFAULT_BACKOFF_BASE_MS;
    this.backoffMaxMs = options.backoffMaxMs ?? DEFAULT_BACKOFF_MAX_MS;
    this.backoffJitter = options.backoffJitter ?? 0.2;
    this.hiddenCloseDelayMs = options.hiddenCloseDelayMs ?? DEFAULT_HIDDEN_CLOSE_DELAY_MS;
    this.now = options.now ?? (() => Date.now());
    this.wsFactory =
      options.webSocketFactory ??
      ((url, protocols) => new globalThis.WebSocket(url, protocols) as unknown as WebSocketLike);
  }

  get state(): StreamConnectionState {
    return this.connState;
  }

  onStateChange(listener: (state: StreamConnectionState) => void): () => void {
    this.stateListeners.add(listener);
    listener(this.connState);
    return () => {
      this.stateListeners.delete(listener);
    };
  }

  private setState(patch: Partial<StreamConnectionState>): void {
    this.connState = { ...this.connState, ...patch };
    this.opts.onStateChange?.(this.connState);
    for (const listener of this.stateListeners) {
      listener(this.connState);
    }
  }

  /** Start connecting (and auto-reconnecting on transient disconnects). */
  connect(): void {
    this.manuallyClosed = false;
    this.pausedForHidden = false;
    this.clearReconnectTimer();
    if (this.ws && (this.connState.status === 'connecting' || this.connState.status === 'connected')) {
      return;
    }
    void this.openSocket();
  }

  /** Cleanly close the socket and stop all timers/reconnections. */
  disconnect(): void {
    this.manuallyClosed = true;
    this.clearAllTimers();
    this.welcomed = false;
    const sock = this.ws;
    this.ws = null;
    if (sock) {
      this.detachSocketHandlers(sock);
      try {
        sock.close(1000, 'client disconnect');
      } catch {
        // Ignore close errors on already-closed sockets.
      }
    }
    this.setState({
      status: 'closed',
      attempt: 0,
      nextRetryAt: null,
      disconnectedSince: null
    });
  }

  /**
   * Release privacy gate after `AckPrivacyNotice` succeeds, immediately subscribing to
   * any non-`me` topics that were queued while blocked.
   */
  clearPrivacyGate(): void {
    if (!this.privacyBlocked) return;
    this.privacyBlocked = false;
    if (this.welcomed) {
      for (const sub of this.topics.values()) {
        if (sub.topic !== 'me') {
          this.sendSubscribe(sub);
        }
      }
    }
  }

  /**
   * Subscribe to a stream topic. Returns an unsubscribe function.
   * Multiple listeners for the same topic share one server subscription.
   */
  subscribe(
    topic: string,
    listener: (frame: ServerFrame) => void,
    initialFromSeq = 0
  ): () => void {
    let sub = this.topics.get(topic);
    const isNew = !sub;
    if (!sub) {
      sub = {
        topic,
        lastSeq: Math.max(0, initialFromSeq),
        needsFullResync: initialFromSeq === 0,
        listeners: new Set()
      };
      this.topics.set(topic, sub);
    }
    sub.listeners.add(listener);

    if (isNew && this.welcomed && this.canSubscribeTopic(topic)) {
      this.sendSubscribe(sub);
    }

    return () => {
      const existing = this.topics.get(topic);
      if (!existing) return;
      existing.listeners.delete(listener);
      if (existing.listeners.size === 0) {
        this.topics.delete(topic);
        if (this.welcomed) {
          this.sendFrame(
            create(ClientFrameSchema, {
              frame: {
                case: 'unsubscribe',
                value: create(UnsubscribeSchema, { topic })
              }
            })
          );
        }
      }
    };
  }

  /** Force a topic resync from seq 0 (snapshot). */
  requestResync(topic: string, fromSeq = 0): void {
    const sub = this.topics.get(topic);
    if (!sub) return;
    sub.needsFullResync = fromSeq === 0;
    if (fromSeq > 0) {
      sub.lastSeq = fromSeq;
    }
    if (this.welcomed && this.canSubscribeTopic(topic)) {
      this.sendSubscribe(sub);
    }
  }

  sendPresence(threadId: string, state: PresenceState): void {
    if (!this.welcomed) return;
    this.sendFrame(
      create(ClientFrameSchema, {
        frame: {
          case: 'presence',
          value: create(PresenceSchema, { threadId, state })
        }
      })
    );
  }

  sendTyping(threadId: string): void {
    if (!this.welcomed) return;
    this.sendFrame(
      create(ClientFrameSchema, {
        frame: {
          case: 'typing',
          value: create(TypingSchema, { threadId })
        }
      })
    );
  }

  sendActivityPing(focused: boolean, hadInputLast5Min: boolean): void {
    if (!this.welcomed) return;
    this.sendFrame(
      create(ClientFrameSchema, {
        frame: {
          case: 'activityPing',
          value: create(ActivityPingSchema, { focused, hadInputLast5Min })
        }
      })
    );
  }

  /**
   * Attach Dev Plan §11.6 `visibilitychange` lifecycle:
   * - Socket stays open while page is visible
   * - Closed 30 s after hidden
   * - Reconnected immediately on next visible.
   */
  attachVisibilityLifecycle(doc: Document | null = typeof document !== 'undefined' ? document : null): () => void {
    if (!doc) return () => {};
    const onChange = () => {
      if (doc.hidden) {
        this.clearHiddenTimer();
        this.hiddenTimer = setTimeout(() => {
          this.hiddenTimer = null;
          if (!this.manuallyClosed && doc.hidden) {
            this.pausedForHidden = true;
            this.closeActiveSocket(1000, 'page hidden');
            this.setState({ status: 'disconnected', nextRetryAt: null });
          }
        }, this.hiddenCloseDelayMs);
      } else {
        this.clearHiddenTimer();
        if (this.pausedForHidden && !this.manuallyClosed) {
          this.pausedForHidden = false;
          void this.openSocket();
        }
      }
    };
    doc.addEventListener('visibilitychange', onChange);
    return () => {
      this.clearHiddenTimer();
      doc.removeEventListener('visibilitychange', onChange);
    };
  }

  /** Compute the next backoff delay in ms (1s..30s exponential). */
  computeBackoffMs(attempt: number): number {
    const exp = Math.min(this.backoffMaxMs, this.backoffBaseMs * Math.pow(2, Math.max(0, attempt - 1)));
    if (this.backoffJitter <= 0) return exp;
    const delta = exp * this.backoffJitter;
    const jittered = exp - delta / 2 + Math.random() * delta;
    return Math.min(this.backoffMaxMs, Math.max(this.backoffBaseMs, Math.round(jittered)));
  }

  private canSubscribeTopic(topic: string): boolean {
    return !this.privacyBlocked || topic === 'me';
  }

  private async openSocket(): Promise<void> {
    if (this.manuallyClosed || this.pausedForHidden) return;

    this.clearPingTimers();
    this.welcomed = false;
    this.setState({
      status: this.connState.attempt > 0 ? 'reconnecting' : 'connecting',
      nextRetryAt: null
    });

    const token = await this.opts.getAccessToken();
    if (this.manuallyClosed || this.pausedForHidden) return;
    if (!token) {
      this.scheduleReconnect();
      return;
    }

    let sock: WebSocketLike;
    try {
      sock = this.wsFactory(this.wsUrl, [STREAM_SUBPROTOCOL]);
    } catch {
      this.scheduleReconnect();
      return;
    }

    sock.binaryType = 'arraybuffer';
    this.ws = sock;

    sock.onopen = () => {
      if (this.ws !== sock) return;
      this.sendFrame(
        create(ClientFrameSchema, {
          frame: {
            case: 'hello',
            value: create(HelloSchema, {
              accessToken: token,
              deviceId: this.opts.deviceId,
              appVersion: this.opts.appVersion,
              protocolVersion: STREAM_PROTOCOL_VERSION,
              language: this.opts.getLanguage()
            })
          }
        })
      );
    };

    sock.onmessage = (ev) => {
      if (this.ws !== sock) return;
      void this.handleIncomingData(ev.data);
    };

    sock.onerror = () => {
      // Errors are followed by onclose in WebSocket implementations.
    };

    sock.onclose = (ev) => {
      if (this.ws !== sock) return;
      this.ws = null;
      this.welcomed = false;
      this.clearPingTimers();
      void this.handleClose(ev.code, ev.reason ?? '');
    };
  }

  private async handleIncomingData(data: unknown): Promise<void> {
    let frame: ServerFrame;
    try {
      if (typeof data === 'string') {
        const parsed = JSON.parse(data) as JsonValue;
        frame = fromJson(ServerFrameSchema, parsed, { ignoreUnknownFields: true });
      } else if (data instanceof ArrayBuffer) {
        frame = fromBinary(ServerFrameSchema, new Uint8Array(data));
      } else if (data instanceof Uint8Array) {
        frame = fromBinary(ServerFrameSchema, data);
      } else if (typeof Blob !== 'undefined' && data instanceof Blob) {
        const buf = await data.arrayBuffer();
        frame = fromBinary(ServerFrameSchema, new Uint8Array(buf));
      } else {
        return;
      }
    } catch {
      return;
    }

    this.handleServerFrame(frame);
  }

  private handleServerFrame(frame: ServerFrame): void {
    switch (frame.frame.case) {
      case 'welcome': {
        const w = frame.frame.value;
        this.welcomed = true;
        const offset = Number(w.serverTime) - this.now();
        const needsPrivacyAck =
          w.privacy !== undefined && w.privacy.ackedVersion < w.privacy.currentVersion;
        this.privacyBlocked = needsPrivacyAck;

        const bootChanged = this.connState.bootId !== '' && w.bootId !== '' && w.bootId !== this.connState.bootId;
        if (bootChanged) {
          for (const sub of this.topics.values()) {
            sub.needsFullResync = true;
          }
        }

        this.setState({
          status: 'connected',
          attempt: 0,
          nextRetryAt: null,
          disconnectedSince: null,
          bootId: w.bootId,
          serverTimeOffsetMs: offset,
          lastError: null
        });

        this.startPingLoop();
        this.opts.onWelcome?.(w);
        if (w.hubStatus) {
          this.opts.onHubStatus?.(w.hubStatus);
        }
        if (needsPrivacyAck) {
          this.opts.onPrivacyAckRequired?.(w);
        }

        // Subscribe active topics (only `me` if privacy ack is required per §2.2 step 8).
        for (const sub of this.topics.values()) {
          if (this.canSubscribeTopic(sub.topic)) {
            this.sendSubscribe(sub);
          }
        }
        break;
      }

      case 'snapshot': {
        const snap = frame.frame.value;
        const sub = this.topics.get(snap.topic);
        if (sub) {
          sub.lastSeq = Number(snap.seq);
          sub.needsFullResync = false;
          this.dispatchToTopic(sub, frame);
        }
        break;
      }

      case 'event': {
        const ev = frame.frame.value;
        const sub = this.topics.get(ev.topic);
        if (sub) {
          this.processEventSeq(sub, ev);
          this.dispatchToTopic(sub, frame);
        }
        break;
      }

      case 'batch': {
        const batch = frame.frame.value;
        const byTopic = new Set<string>();
        for (const ev of batch.events) {
          const sub = this.topics.get(ev.topic);
          if (sub) {
            byTopic.add(ev.topic);
            const ok = this.processEventSeq(sub, ev);
            if (!ok) {
              // Gap or awaiting resync stops batch processing for this topic.
              break;
            }
          }
        }
        for (const topic of byTopic) {
          const sub = this.topics.get(topic);
          if (sub) {
            this.dispatchToTopic(sub, frame);
          }
        }
        break;
      }

      case 'resync': {
        const resync = frame.frame.value;
        const sub = this.topics.get(resync.topic);
        if (sub) {
          sub.needsFullResync = true;
          this.dispatchToTopic(sub, frame);
          if (this.welcomed && this.canSubscribeTopic(sub.topic)) {
            this.sendSubscribe(sub);
          }
        }
        break;
      }

      case 'presenceUpdate': {
        const sub = this.topics.get(`thread:${frame.frame.value.threadId}`);
        if (sub) {
          this.dispatchToTopic(sub, frame);
        }
        break;
      }

      case 'typingUpdate': {
        const sub = this.topics.get(`thread:${frame.frame.value.threadId}`);
        if (sub) {
          this.dispatchToTopic(sub, frame);
        }
        break;
      }

      case 'hubStatus': {
        this.opts.onHubStatus?.(frame.frame.value);
        const hubSub = this.topics.get('hub');
        if (hubSub) {
          this.dispatchToTopic(hubSub, frame);
        }
        break;
      }

      case 'pong': {
        const nonce = frame.frame.value.nonce;
        if (this.pendingPingNonce === null || nonce === this.pendingPingNonce) {
          this.pendingPingNonce = null;
          this.clearPongTimer();
        }
        break;
      }

      case 'error': {
        const err = frame.frame.value;
        this.setState({ lastError: err });
        this.opts.onError?.(err);
        break;
      }
    }

    this.opts.onFrame?.(frame);
  }

  /**
   * Checks gap/duplicate/resync rules for one event and triggers automatic re-subscribe
   * from `lastSeq` on any sequence gap (Dev Plan §2.4 Gap rule).
   * Returns false if a gap or full-resync wait occurred.
   */
  private processEventSeq(sub: TopicSubscription, ev: StreamEvent): boolean {
    const seq = Number(ev.seq);
    if (seq <= 0) return true;
    if (sub.needsFullResync) {
      return false;
    }
    if (seq <= sub.lastSeq) {
      // Duplicate event
      return true;
    }
    if (seq !== sub.lastSeq + 1) {
      // Gap detected! Immediately re-subscribe from last good seq.
      if (this.welcomed && this.canSubscribeTopic(sub.topic)) {
        this.sendFrame(
          create(ClientFrameSchema, {
            frame: {
              case: 'subscribe',
              value: create(SubscribeSchema, {
                topic: sub.topic,
                fromSeq: BigInt(sub.lastSeq)
              })
            }
          })
        );
      }
      return false;
    }
    sub.lastSeq = seq;
    return true;
  }

  private dispatchToTopic(sub: TopicSubscription, frame: ServerFrame): void {
    for (const listener of sub.listeners) {
      listener(frame);
    }
  }

  private sendSubscribe(sub: TopicSubscription): void {
    const fromSeq = sub.needsFullResync ? 0n : BigInt(sub.lastSeq);
    this.sendFrame(
      create(ClientFrameSchema, {
        frame: {
          case: 'subscribe',
          value: create(SubscribeSchema, {
            topic: sub.topic,
            fromSeq
          })
        }
      })
    );
  }

  private sendFrame(frame: ClientFrame): void {
    if (!this.ws || this.ws.readyState !== WS_OPEN) return;
    if (this.format === 'json') {
      const json = toJson(ClientFrameSchema, frame);
      this.ws.send(JSON.stringify(json));
    } else {
      const bytes = toBinary(ClientFrameSchema, frame);
      this.ws.send(bytes);
    }
  }

  private async handleClose(code: number, reason: string): Promise<void> {
    if (this.manuallyClosed || this.pausedForHidden) return;

    if (code === StreamCloseCode.DEVICE_REVOKED) {
      this.manuallyClosed = true;
      this.setState({ status: 'closed', nextRetryAt: null });
      this.opts.onDeviceRevoked?.(reason);
      return;
    }

    if (code === StreamCloseCode.BAD_PROTOCOL) {
      this.manuallyClosed = true;
      this.setState({ status: 'closed', nextRetryAt: null });
      this.opts.onProtocolError?.(reason);
      return;
    }

    if (code === StreamCloseCode.REPLACED) {
      this.manuallyClosed = true;
      this.setState({ status: 'closed', nextRetryAt: null });
      this.opts.onReplaced?.(reason);
      return;
    }

    if (code === StreamCloseCode.SLOW_CONSUMER) {
      for (const sub of this.topics.values()) {
        sub.needsFullResync = true;
      }
    }

    if (code === StreamCloseCode.UNAUTHENTICATED && this.opts.onTokenExpired) {
      const refreshed = await this.opts.onTokenExpired();
      if (!refreshed) {
        this.scheduleReconnect();
        return;
      }
      if (!this.manuallyClosed && !this.pausedForHidden) {
        void this.openSocket();
      }
      return;
    }

    this.scheduleReconnect();
  }

  private scheduleReconnect(): void {
    if (this.manuallyClosed || this.pausedForHidden) return;
    this.clearReconnectTimer();

    const nowMs = this.now();
    const attempt = this.connState.attempt + 1;
    const delayMs = this.computeBackoffMs(attempt);
    const disconnectedSince = this.connState.disconnectedSince ?? nowMs;

    this.setState({
      status: 'reconnecting',
      attempt,
      nextRetryAt: nowMs + delayMs,
      disconnectedSince
    });

    this.reconnectTimer = setTimeout(() => {
      this.reconnectTimer = null;
      void this.openSocket();
    }, delayMs);
  }

  private startPingLoop(): void {
    this.clearPingTimers();
    this.pingTimer = setInterval(() => {
      if (!this.ws || this.ws.readyState !== WS_OPEN || !this.welcomed) return;
      this.pingCounter += 1;
      const nonce = `p_${this.pingCounter}_${this.now()}`;
      this.pendingPingNonce = nonce;
      this.sendFrame(
        create(ClientFrameSchema, {
          frame: {
            case: 'ping',
            value: create(PingSchema, { nonce })
          }
        })
      );
      this.clearPongTimer();
      this.pongTimer = setTimeout(() => {
        this.pongTimer = null;
        if (this.pendingPingNonce === nonce) {
          this.pendingPingNonce = null;
          // Stale half-open connection: tear down and trigger backoff reconnect.
          this.closeActiveSocket(4000, 'pong timeout');
          this.scheduleReconnect();
        }
      }, this.pongTimeoutMs);
    }, this.pingIntervalMs);
  }

  private closeActiveSocket(code: number, reason: string): void {
    const sock = this.ws;
    this.ws = null;
    this.welcomed = false;
    this.clearPingTimers();
    if (sock) {
      this.detachSocketHandlers(sock);
      try {
        sock.close(code, reason);
      } catch {
        // Ignore close errors.
      }
    }
  }

  private detachSocketHandlers(sock: WebSocketLike): void {
    sock.onopen = null;
    sock.onmessage = null;
    sock.onerror = null;
    sock.onclose = null;
  }

  private clearPingTimers(): void {
    if (this.pingTimer !== null) {
      clearInterval(this.pingTimer);
      this.pingTimer = null;
    }
    this.clearPongTimer();
    this.pendingPingNonce = null;
  }

  private clearPongTimer(): void {
    if (this.pongTimer !== null) {
      clearTimeout(this.pongTimer);
      this.pongTimer = null;
    }
  }

  private clearReconnectTimer(): void {
    if (this.reconnectTimer !== null) {
      clearTimeout(this.reconnectTimer);
      this.reconnectTimer = null;
    }
  }

  private clearHiddenTimer(): void {
    if (this.hiddenTimer !== null) {
      clearTimeout(this.hiddenTimer);
      this.hiddenTimer = null;
    }
  }

  private clearAllTimers(): void {
    this.clearPingTimers();
    this.clearReconnectTimer();
    this.clearHiddenTimer();
  }
}
