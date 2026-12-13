// Barrel for lightweight net exports (NOTE: `StreamClient` lives in `./stream` so the
// initial shell bundle doesn't eagerly pull in `stream_pb.ts` and all 21 stream payload protos).

export {
  ERROR_REASON_ALIASES,
  GuildError,
  isClientTooOld,
  isDeviceRevoked,
  isHubRecovering,
  isPrivacyAckRequired,
  isReauthRequired,
  isTokenExpired,
  normalizeErrorReason,
  parseGuildError,
  type GuildErrorInit,
  type GuildFieldError
} from './errors';

export {
  createCorrelationId,
  createDeviceId,
  createIdempotencyKey,
  generateUlid
} from './idempotency';

export {
  DEFAULT_PROTOCOL_VERSION,
  DEFAULT_RPC_TIMEOUT_MS,
  HEADER_IDEMPOTENCY_KEY,
  HEADER_PROTOCOL_VERSION,
  HEADER_REQUEST_ID,
  createGuildClient,
  createGuildTransport,
  resolveRpcBaseUrl,
  type GuildClient,
  type GuildClientOptions
} from './rpc';

export {
  AuthClient,
  detectFeishuEnvironment,
  generatePkcePair,
  type AuthClientOptions,
  type AuthSession,
  type FakeHubDevInfo,
  type FeishuEnvironment,
  type FeishuJSSDKWindow
} from './auth';

export {
  createOutboxStore,
  outboxStore,
  type OutboxEntry,
  type OutboxMessageMode,
  type OutboxStore
} from './outbox';

export {
  PENDING_DEEP_LINK_KEY,
  PENDING_REAUTH_RETURN_KEY,
  clearPendingDeepLink,
  consumePendingDeepLink,
  consumePendingReauthReturn,
  parseDeepLink,
  peekPendingDeepLink,
  resolvePostAuthHref,
  sanitizeAppReturnPath,
  savePendingDeepLink,
  savePendingReauthReturn,
  toAppHref,
  type AdminHubTab,
  type AdminPeopleTab,
  type DeepLinkTarget,
  type ParsedDeepLink,
  type StorageLike
} from './deepLinks';
