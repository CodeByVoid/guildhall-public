// Offline message outbox for H5 threads (Dev Plan §11.5–§11.6).
// Persists pending unsent messages in IndexedDB (`guildhall_h5_outbox`) with an automatic
// in-memory fallback when IndexedDB is unavailable (e.g. restricted webviews or unit tests).
// Never stores secrets or auth tokens (Dev Plan §11.5).

import { get, writable, type Readable } from 'svelte/store';
import { createIdempotencyKey } from './idempotency';

export type OutboxMessageMode = 'queue' | 'steer' | 'comment';

export interface OutboxEntry {
  readonly clientMsgId: string;
  readonly threadId: string;
  readonly text: string;
  readonly mode: OutboxMessageMode;
  readonly replyToId: string;
  readonly createdAt: number;
  readonly attempts: number;
  readonly lastError: string;
}

const DB_NAME = 'guildhall_h5_outbox';
const DB_VERSION = 1;
const STORE_NAME = 'pending_messages';

function openDb(): Promise<IDBDatabase | null> {
  if (typeof indexedDB === 'undefined') {
    return Promise.resolve(null);
  }
  return new Promise((resolve) => {
    try {
      const req = indexedDB.open(DB_NAME, DB_VERSION);
      req.onupgradeneeded = () => {
        const db = req.result;
        if (!db.objectStoreNames.contains(STORE_NAME)) {
          db.createObjectStore(STORE_NAME, { keyPath: 'clientMsgId' });
        }
      };
      req.onsuccess = () => resolve(req.result);
      req.onerror = () => resolve(null);
    } catch {
      resolve(null);
    }
  });
}

async function idbLoadAll(): Promise<OutboxEntry[]> {
  const db = await openDb();
  if (!db) return [];
  return new Promise((resolve) => {
    try {
      const tx = db.transaction(STORE_NAME, 'readonly');
      const req = tx.objectStore(STORE_NAME).getAll();
      req.onsuccess = () => resolve((req.result as OutboxEntry[]) ?? []);
      req.onerror = () => resolve([]);
    } catch {
      resolve([]);
    }
  });
}

async function idbPut(entry: OutboxEntry): Promise<void> {
  const db = await openDb();
  if (!db) return;
  await new Promise<void>((resolve) => {
    try {
      const tx = db.transaction(STORE_NAME, 'readwrite');
      tx.objectStore(STORE_NAME).put(entry);
      tx.oncomplete = () => resolve();
      tx.onerror = () => resolve();
    } catch {
      resolve();
    }
  });
}

async function idbDelete(clientMsgId: string): Promise<void> {
  const db = await openDb();
  if (!db) return;
  await new Promise<void>((resolve) => {
    try {
      const tx = db.transaction(STORE_NAME, 'readwrite');
      tx.objectStore(STORE_NAME).delete(clientMsgId);
      tx.oncomplete = () => resolve();
      tx.onerror = () => resolve();
    } catch {
      resolve();
    }
  });
}

export interface OutboxStore extends Readable<readonly OutboxEntry[]> {
  hydrate(): Promise<void>;
  enqueue(input: {
    threadId: string;
    text: string;
    mode: OutboxMessageMode;
    replyToId?: string;
    clientMsgId?: string;
  }): Promise<OutboxEntry>;
  remove(clientMsgId: string): Promise<void>;
  listForThread(threadId: string): readonly OutboxEntry[];
  flush(
    sender: (entry: OutboxEntry) => Promise<void>,
    threadId?: string
  ): Promise<{ sent: number; failed: number }>;
  clear(): void;
}

export function createOutboxStore(options?: { persist?: boolean; now?: () => number }): OutboxStore {
  const persist = options?.persist ?? true;
  const now = options?.now ?? (() => Date.now());
  const inner = writable<OutboxEntry[]>([]);

  async function hydrate(): Promise<void> {
    if (!persist) return;
    const loaded = await idbLoadAll();
    if (loaded.length > 0) {
      loaded.sort((a, b) => a.createdAt - b.createdAt);
      inner.set(loaded);
    }
  }

  async function enqueue(input: {
    threadId: string;
    text: string;
    mode: OutboxMessageMode;
    replyToId?: string;
    clientMsgId?: string;
  }): Promise<OutboxEntry> {
    const entry: OutboxEntry = {
      clientMsgId: input.clientMsgId ?? createIdempotencyKey(now()),
      threadId: input.threadId,
      text: input.text,
      mode: input.mode,
      replyToId: input.replyToId ?? '',
      createdAt: now(),
      attempts: 0,
      lastError: ''
    };
    inner.update((cur) => [...cur, entry]);
    if (persist) {
      await idbPut(entry);
    }
    return entry;
  }

  async function remove(clientMsgId: string): Promise<void> {
    inner.update((cur) => cur.filter((e) => e.clientMsgId !== clientMsgId));
    if (persist) {
      await idbDelete(clientMsgId);
    }
  }

  function listForThread(threadId: string): readonly OutboxEntry[] {
    return get(inner).filter((e) => e.threadId === threadId);
  }

  async function flush(
    sender: (entry: OutboxEntry) => Promise<void>,
    threadId?: string
  ): Promise<{ sent: number; failed: number }> {
    const snapshot = get(inner).filter((e) => !threadId || e.threadId === threadId);
    let sent = 0;
    let failed = 0;

    for (const item of snapshot) {
      try {
        await sender(item);
        await remove(item.clientMsgId);
        sent += 1;
      } catch (err) {
        failed += 1;
        const msg = err instanceof Error ? err.message : String(err);
        const updated: OutboxEntry = {
          ...item,
          attempts: item.attempts + 1,
          lastError: msg
        };
        inner.update((cur) => cur.map((e) => (e.clientMsgId === item.clientMsgId ? updated : e)));
        if (persist) {
          await idbPut(updated);
        }
      }
    }
    return { sent, failed };
  }

  function clear(): void {
    inner.set([]);
  }

  return {
    subscribe: inner.subscribe,
    hydrate,
    enqueue,
    remove,
    listForThread,
    flush,
    clear
  };
}

export const outboxStore = createOutboxStore();
