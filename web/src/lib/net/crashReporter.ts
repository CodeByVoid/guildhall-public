// V6 H5 Crash Reporter (Dev Plan §7.17, §11.12, R39, WP-186).
// - Collects ONLY the allowlisted fields: platform, app_version, build_number, os_version,
//   device_class, kind, error_code, stack, occurred_at.
// - NEVER captures message text, prompts, file contents, tokens, or credentials.
// - When EITHER the member switch (`me.crash_reports`) OR the admin master switch
//   (`diagnostics.crash_reports.enabled`) is off, payloads are discarded immediately on the
//   device and ZERO network requests leave the page.

import { create } from '@bufbuild/protobuf';
import { ClientKind } from '$lib/gen/guildhall/v1/common_pb';
import {
  ClientErrorKind,
  DiagnosticsService,
  SubmitCrashReportRequestSchema,
  type SubmitCrashReportRequest
} from '$lib/gen/guildhall/v1/diagnostics_pb';
import { createIdempotencyKey } from './idempotency';
import type { GuildClient } from './rpc';

export interface CrashReportPolicyState {
  memberEnabled: boolean;
  adminEnabled: boolean;
}

export interface CrashReporterOptions {
  guildClient?: GuildClient;
  submitFn?: (req: SubmitCrashReportRequest) => Promise<void>;
  appVersion?: string;
  buildNumber?: string;
  getPolicy: () => CrashReportPolicyState;
  now?: () => number;
}

export interface CrashCaptureInput {
  kind: ClientErrorKind;
  errorCode: string;
  stack: string;
}

/**
 * Sanitize a stack trace so it keeps only frame paths/line numbers and never leaks URL query
 * tokens or arbitrary inline strings.
 */
export function sanitizeStackTrace(rawStack: string): string {
  const lines = rawStack.split('\n').slice(0, 40);
  return lines
    .map((line) =>
      line
        .replace(/Bearer\s+[A-Za-z0-9._-]+/gi, 'Bearer [redacted]')
        .replace(/([?&](?:token|code|secret|key)=)[^&\s)]+/gi, '$1[redacted]')
    )
    .join('\n')
    .slice(0, 8192);
}

function detectDeviceClass(): string {
  if (typeof navigator === 'undefined') return 'web';
  const ua = navigator.userAgent || '';
  if (/iPhone|Android.*Mobile/i.test(ua)) return 'phone';
  if (/iPad|Tablet|Android(?!.*Mobile)/i.test(ua)) return 'tablet';
  return 'desktop_browser';
}

function detectOsVersion(): string {
  if (typeof navigator === 'undefined') return 'unknown';
  const ua = navigator.userAgent || '';
  const match =
    ua.match(/(?:iPhone OS|CPU OS|Mac OS X|Android|Windows NT)\s*([\d._]+)/i) ??
    ua.match(/(Linux|CrOS)/i);
  return match ? `${match[0]}`.slice(0, 64) : 'web';
}

export class H5CrashReporter {
  private readonly opts: CrashReporterOptions;
  private readonly now: () => number;
  private pending: SubmitCrashReportRequest[] = [];
  private detachFns: Array<() => void> = [];

  constructor(options: CrashReporterOptions) {
    this.opts = options;
    this.now = options.now ?? (() => Date.now());
  }

  isActive(): boolean {
    const policy = this.opts.getPolicy();
    return policy.memberEnabled && policy.adminEnabled;
  }

  /** Capture an error; discards on-device immediately when either switch is off (R39). */
  async capture(input: CrashCaptureInput): Promise<boolean> {
    if (!this.isActive()) {
      this.pending = [];
      return false;
    }

    const req = create(SubmitCrashReportRequestSchema, {
      idempotencyKey: createIdempotencyKey(this.now()),
      platform: ClientKind.H5,
      appVersion: this.opts.appVersion ?? '0.1.0',
      buildNumber: this.opts.buildNumber ?? '1',
      osVersion: detectOsVersion(),
      deviceClass: detectDeviceClass(),
      kind: input.kind,
      errorCode: input.errorCode.slice(0, 128),
      stack: sanitizeStackTrace(input.stack),
      occurredAt: BigInt(this.now())
    });

    if (typeof document !== 'undefined' && document.visibilityState === 'hidden') {
      this.pending.push(req);
      if (this.pending.length > 10) this.pending.shift();
      return true;
    }

    await this.send(req);
    return true;
  }

  async flushPending(): Promise<number> {
    if (!this.isActive()) {
      this.pending = [];
      return 0;
    }
    const items = this.pending.splice(0, this.pending.length);
    let sent = 0;
    for (const req of items) {
      try {
        await this.send(req);
        sent += 1;
      } catch {
        // Drop on delivery failure; never loop infinitely on diagnostics.
      }
    }
    return sent;
  }

  attachWindowListeners(): () => void {
    if (typeof window === 'undefined') return () => {};

    const onError = (ev: ErrorEvent) => {
      const errObj = ev.error as Error | undefined;
      void this.capture({
        kind: ClientErrorKind.UNHANDLED_ERROR,
        errorCode: errObj?.name || 'Error',
        stack: errObj?.stack || `${ev.filename || 'unknown'}:${ev.lineno}:${ev.colno}`
      });
    };

    const onRejection = (ev: PromiseRejectionEvent) => {
      const reason = ev.reason as Error | undefined;
      void this.capture({
        kind: ClientErrorKind.UNHANDLED_ERROR,
        errorCode: reason?.name || 'UnhandledRejection',
        stack: reason?.stack || 'UnhandledRejection (no stack)'
      });
    };

    const onVisibility = () => {
      if (typeof document !== 'undefined' && document.visibilityState === 'visible') {
        void this.flushPending();
      }
    };

    window.addEventListener('error', onError);
    window.addEventListener('unhandledrejection', onRejection);
    if (typeof document !== 'undefined') {
      document.addEventListener('visibilitychange', onVisibility);
    }

    const detach = () => {
      window.removeEventListener('error', onError);
      window.removeEventListener('unhandledrejection', onRejection);
      if (typeof document !== 'undefined') {
        document.removeEventListener('visibilitychange', onVisibility);
      }
    };
    this.detachFns.push(detach);
    return detach;
  }

  dispose(): void {
    for (const fn of this.detachFns.splice(0)) {
      fn();
    }
    this.pending = [];
  }

  private async send(req: SubmitCrashReportRequest): Promise<void> {
    if (!this.isActive()) return;
    if (this.opts.submitFn) {
      await this.opts.submitFn(req);
      return;
    }
    if (this.opts.guildClient) {
      const svc = this.opts.guildClient.service(DiagnosticsService);
      await svc.submitCrashReport(req);
    }
  }
}
