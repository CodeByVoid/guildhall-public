// Canonical IDs and idempotency keys (Dev Plan §2.3, Master Plan C1, AGENTS.md).
// - Correlation IDs: `req_<ulid>`
// - Device IDs:      `dev_<ulid>` (matches [A-Za-z0-9_-], <= 64 chars)
// - Idempotency keys: RFC 9562 UUIDv7

const CROCKFORD = '0123456789ABCDEFGHJKMNPQRSTVWXYZ';

function randomBytes(len: number): Uint8Array {
  const out = new Uint8Array(len);
  if (typeof globalThis.crypto !== 'undefined' && typeof globalThis.crypto.getRandomValues === 'function') {
    globalThis.crypto.getRandomValues(out);
    return out;
  }
  for (let i = 0; i < len; i++) {
    out[i] = Math.floor(Math.random() * 256);
  }
  return out;
}

/** Generate a 26-character Crockford Base32 ULID string. */
export function generateUlid(nowMs: number = Date.now()): string {
  let time = Math.max(0, Math.floor(nowMs));
  const timeChars = new Array<string>(10);
  for (let i = 9; i >= 0; i--) {
    timeChars[i] = CROCKFORD[time % 32];
    time = Math.floor(time / 32);
  }

  // 80 bits of randomness encoded as 16 Base32 characters (5 bits each).
  const rand = randomBytes(10);
  let bits = 0;
  let value = 0;
  const randChars: string[] = [];
  for (let i = 0; i < rand.length; i++) {
    value = (value << 8) | rand[i];
    bits += 8;
    while (bits >= 5) {
      bits -= 5;
      randChars.push(CROCKFORD[(value >>> bits) & 31]);
    }
  }
  return timeChars.join('') + randChars.slice(0, 16).join('');
}

/** Generate a prefixed correlation ID (`req_<ulid>`) for `X-Request-Id`. */
export function createCorrelationId(nowMs: number = Date.now()): string {
  return `req_${generateUlid(nowMs)}`;
}

/** Generate a prefixed device ID (`dev_<ulid>`) accepted by `identity.Service`. */
export function createDeviceId(nowMs: number = Date.now()): string {
  return `dev_${generateUlid(nowMs)}`;
}

/**
 * Generate an RFC 9562 UUIDv7 string for mutation `idempotency_key` fields (Dev Plan §2.3).
 * Layout: 48-bit Unix ms timestamp | 4-bit version (7) | 12-bit rand_a | 2-bit variant (10) | 62-bit rand_b.
 */
export function createIdempotencyKey(nowMs: number = Date.now()): string {
  const bytes = randomBytes(16);
  const ts = BigInt(Math.max(0, Math.floor(nowMs)));

  bytes[0] = Number((ts >> 40n) & 0xffn);
  bytes[1] = Number((ts >> 32n) & 0xffn);
  bytes[2] = Number((ts >> 24n) & 0xffn);
  bytes[3] = Number((ts >> 16n) & 0xffn);
  bytes[4] = Number((ts >> 8n) & 0xffn);
  bytes[5] = Number(ts & 0xffn);

  // Version 7
  bytes[6] = (bytes[6] & 0x0f) | 0x70;
  // Variant RFC 4122 / 9562 (10xxxxxx)
  bytes[8] = (bytes[8] & 0x3f) | 0x80;

  const hex: string[] = [];
  for (let i = 0; i < 16; i++) {
    hex.push(bytes[i].toString(16).padStart(2, '0'));
  }
  return `${hex.slice(0, 4).join('')}-${hex.slice(4, 6).join('')}-${hex.slice(6, 8).join('')}-${hex.slice(8, 10).join('')}-${hex.slice(10, 16).join('')}`;
}
