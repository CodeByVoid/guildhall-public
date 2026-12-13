// Lightweight live stream handle store for H5 pages without importing `stream_pb.ts` into the shell.
// `+layout.svelte` publishes the lazily created `StreamClient` here once connected.

import { get, writable, type Readable } from 'svelte/store';

export interface StreamHandle {
  subscribe(topic: string, handler: (frame: unknown) => void, fromSeq?: number): () => void;
  sendTyping?(threadId: string): void;
  sendPresence?(threadId: string, state: number): void;
}

export interface StreamRefStore extends Readable<StreamHandle | null> {
  set(handle: StreamHandle | null): void;
  current(): StreamHandle | null;
}

function createStreamRefStore(): StreamRefStore {
  const inner = writable<StreamHandle | null>(null);
  return {
    subscribe: inner.subscribe,
    set: inner.set,
    current: () => get(inner)
  };
}

export const streamRefStore = createStreamRefStore();
