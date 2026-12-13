// Canonical Guild Hall Connect error parser and ADR 0013 alias normalizer
// (Dev Plan §2.6, R1, contracts/errors.md, ADR 0013).

import { Code, ConnectError } from '@connectrpc/connect';
import { ErrorDetailSchema, type ErrorDetail } from '$lib/gen/guildhall/v1/common_pb';

/**
 * Alias -> canonical reason mapping from contracts/errors.md and ADR 0013.
 * The backend emits only canonical reasons; clients normalize any alias to its canonical name.
 */
export const ERROR_REASON_ALIASES: Readonly<Record<string, string>> = {
  privacy_notice_required: 'privacy_ack_required',
  two_person_required: 'self_confirm',
  self_approval: 'self_confirm',
  transfer_pending: 'ownership_transfer_pending',
  account_deactivated: 'member_deactivated',
  check_not_passed: 'check_required',
  last_check_failed: 'check_required',
  provider_not_available: 'provider_not_implemented',
  windows_provider_not_implemented: 'provider_not_implemented',
  step_up_required: 'reauth_required',
  setting_version_conflict: 'version_conflict',
  'failed_precondition/version_conflict': 'version_conflict',
  not_release_manager: 'release_manager_required',
  play_channel_disabled: 'channel_disabled'
};

export interface GuildFieldError {
  readonly field: string;
  readonly reason: string;
  readonly message: string;
}

/**
 * Normalize a wire error reason:
 * - Preserves parameterized suffixes (`setting_invalid:<key>`, `policy:<name>`)
 * - Converts UPPER_SNAKE docs spellings to lower_snake (R1)
 * - Maps every ADR 0013 / contracts/errors.md alias to its canonical reason.
 */
export function normalizeErrorReason(raw: string): string {
  const trimmed = raw.trim();
  if (!trimmed) return '';

  // Handle parameterized reasons like `setting_invalid:buildq.exclusive_window` or `policy:red_line`.
  const colonIdx = trimmed.indexOf(':');
  if (colonIdx > 0) {
    const prefix = trimmed.slice(0, colonIdx).toLowerCase();
    const suffix = trimmed.slice(colonIdx + 1);
    return `${prefix}:${suffix}`;
  }

  const lower = trimmed.toLowerCase();
  if (lower in ERROR_REASON_ALIASES) {
    return ERROR_REASON_ALIASES[lower];
  }

  // Handle `<code>/<reason>` shorthand such as `failed_precondition/version_conflict`.
  const slashIdx = lower.indexOf('/');
  if (slashIdx > 0) {
    const reasonPart = lower.slice(slashIdx + 1);
    return ERROR_REASON_ALIASES[reasonPart] ?? reasonPart;
  }

  return lower;
}

function defaultReasonForCode(code: Code): string {
  switch (code) {
    case Code.Unauthenticated:
      return 'token_expired';
    case Code.PermissionDenied:
      return 'role';
    case Code.ResourceExhausted:
      return 'rate_limit';
    case Code.Unavailable:
      return 'backend_down';
    case Code.DeadlineExceeded:
      return 'deadline_exceeded';
    case Code.Aborted:
      return 'version_conflict';
    case Code.Internal:
      return 'internal';
    default:
      return '';
  }
}

function parseRetryAfterHeader(metadata: Headers): number | null {
  const raw = metadata.get('retry-after');
  if (!raw) return null;
  const secs = Number(raw.trim());
  if (Number.isFinite(secs) && secs >= 0) {
    return Math.round(secs * 1000);
  }
  const dateMs = Date.parse(raw);
  if (Number.isFinite(dateMs)) {
    return Math.max(0, dateMs - Date.now());
  }
  return null;
}

export interface GuildErrorInit {
  code: Code;
  reason: string;
  rawReason: string;
  message: string;
  correlationId?: string;
  retryAfterMs?: number | null;
  fieldErrors?: readonly GuildFieldError[];
  params?: Readonly<Record<string, string>>;
  link?: string;
  currentEntity?: Uint8Array | null;
  currentEntityType?: string;
  updateUrl?: string;
  metadata?: HeadersInit;
  details?: ConnectError['details'];
  cause?: unknown;
}

/**
 * Structured Guild Hall RPC/stream error with canonical lower_snake `reason`.
 * Extends `ConnectError` (preserving `name = 'ConnectError'`) so Connect-ES
 * interceptors and `ConnectError.from` pass it through without wrapping it in
 * `Code.Unknown`.
 */
export class GuildError extends ConnectError {
  readonly isGuildError = true;
  readonly reason: string;
  readonly rawReason: string;
  readonly correlationId: string;
  readonly retryAfterMs: number | null;
  readonly fieldErrors: readonly GuildFieldError[];
  readonly params: Readonly<Record<string, string>>;
  readonly link: string;
  readonly currentEntity: Uint8Array | null;
  readonly currentEntityType: string;
  readonly updateUrl: string;

  constructor(init: GuildErrorInit) {
    const msg = init.message || init.reason || 'Guild Hall RPC error';
    super(msg, init.code, init.metadata, undefined, init.cause);
    if (init.details) {
      this.details = init.details;
    }
    this.reason = init.reason;
    this.rawReason = init.rawReason;
    this.correlationId = init.correlationId ?? '';
    this.retryAfterMs = init.retryAfterMs ?? null;
    this.fieldErrors = init.fieldErrors ?? [];
    this.params = init.params ?? {};
    this.link = init.link ?? '';
    this.currentEntity = init.currentEntity ?? null;
    this.currentEntityType = init.currentEntityType ?? '';
    this.updateUrl = init.updateUrl ?? '';
  }

  static override [Symbol.hasInstance](v: unknown): boolean {
    return (
      v instanceof Error &&
      (Object.prototype.isPrototypeOf.call(GuildError.prototype, v) ||
        ('isGuildError' in v && (v as { isGuildError?: unknown }).isGuildError === true))
    );
  }
}

function detailFromConnectError(err: ConnectError): ErrorDetail | undefined {
  try {
    const details = err.findDetails(ErrorDetailSchema);
    if (details.length > 0) {
      return details[0];
    }
  } catch {
    // Ignore malformed details; fall back to ConnectError metadata/message.
  }
  return undefined;
}

/** Parse any thrown error (ConnectError, GuildError, network TypeError, etc.) into a canonical GuildError. */
export function parseGuildError(err: unknown): GuildError {
  if (err instanceof GuildError) {
    return err;
  }

  if (err instanceof ConnectError) {
    if (err.cause instanceof GuildError) {
      return err.cause;
    }
    const detail = detailFromConnectError(err);
    const rawReason = detail?.reason ?? '';
    const normalized = normalizeErrorReason(rawReason) || defaultReasonForCode(err.code);

    // ADR 0013: `setting_version_conflict` and `failed_precondition/version_conflict`
    // normalize to `aborted/version_conflict`.
    let code = err.code;
    const rawLower = rawReason.trim().toLowerCase();
    if (
      normalized === 'version_conflict' &&
      (rawLower === 'setting_version_conflict' || rawLower === 'failed_precondition/version_conflict')
    ) {
      code = Code.Aborted;
    }

    const correlationId = detail?.correlationId || err.metadata.get('x-request-id') || '';
    const retryAfterMs =
      detail?.retryAfterMs !== undefined
        ? Number(detail.retryAfterMs)
        : parseRetryAfterHeader(err.metadata);

    const fieldErrors: GuildFieldError[] = (detail?.fieldErrors ?? []).map((fe) => ({
      field: fe.field,
      reason: normalizeErrorReason(fe.reason),
      message: fe.message
    }));

    const params: Record<string, string> = {};
    if (detail?.params) {
      for (const [k, v] of Object.entries(detail.params)) {
        params[k] = v;
      }
    }

    return new GuildError({
      code,
      reason: normalized,
      rawReason,
      message: detail?.message || err.rawMessage || err.message,
      correlationId,
      retryAfterMs,
      fieldErrors,
      params,
      link: detail?.link ?? '',
      currentEntity: detail && detail.currentEntity.length > 0 ? detail.currentEntity : null,
      currentEntityType: detail?.currentEntityType ?? '',
      updateUrl: detail?.updateUrl ?? '',
      metadata: err.metadata,
      details: err.details,
      cause: err
    });
  }

  if (err instanceof Error) {
    // Browser fetch network failure or abort
    const isAbort = err.name === 'AbortError' || err.name === 'TimeoutError';
    return new GuildError({
      code: isAbort ? Code.DeadlineExceeded : Code.Unavailable,
      reason: isAbort ? 'deadline_exceeded' : 'backend_down',
      rawReason: '',
      message: err.message,
      cause: err
    });
  }

  return new GuildError({
    code: Code.Unknown,
    reason: 'internal',
    rawReason: '',
    message: String(err),
    cause: err
  });
}

/** Predicate helpers for common Guild Hall wire error reasons. */
export function isReauthRequired(err: unknown): boolean {
  return parseGuildError(err).reason === 'reauth_required';
}

export function isPrivacyAckRequired(err: unknown): boolean {
  return parseGuildError(err).reason === 'privacy_ack_required';
}

export function isTokenExpired(err: unknown): boolean {
  const ge = parseGuildError(err);
  return ge.code === Code.Unauthenticated && ge.reason === 'token_expired';
}

export function isDeviceRevoked(err: unknown): boolean {
  const reason = parseGuildError(err).reason;
  return reason === 'device_revoked' || reason === 'member_deactivated';
}

export function isClientTooOld(err: unknown): boolean {
  return parseGuildError(err).reason === 'client_too_old';
}

export function isHubRecovering(err: unknown): boolean {
  return parseGuildError(err).reason === 'hub_recovering';
}
