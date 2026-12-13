// Reactive Svelte store wrapper for any of the 9 Guild Hall stream topic reducers
// (Dev Plan §2.7, §11.3, ADR 0055).

import { get, writable, type Readable } from 'svelte/store';
import type { ServerFrame } from '$lib/gen/guildhall/v1/stream_pb';
import type { StreamClient } from '$lib/net/stream';
import {
  newInitialState,
  reduceTopic,
  topicKindOf,
  type TopicKind,
  type TopicStateMap
} from './reducers';

export interface TopicStore<K extends TopicKind> extends Readable<TopicStateMap[K]> {
  readonly topic: string;
  readonly kind: K;
  current(): TopicStateMap[K];
  applyFrame(frame: ServerFrame): TopicStateMap[K];
  bindStream(stream: StreamClient): () => void;
  reset(): void;
}

/** Create a reactive Svelte store backed by the pure conformance-tested reducer for `topic`. */
export function createTopicStore<K extends TopicKind>(kind: K, topic: string): TopicStore<K> {
  const detected = topicKindOf(topic);
  if (detected !== kind) {
    throw new Error(`Topic "${topic}" does not match topic kind "${kind}"`);
  }

  const inner = writable<TopicStateMap[K]>(newInitialState(kind, topic));

  function applyFrame(frame: ServerFrame): TopicStateMap[K] {
    let nextState!: TopicStateMap[K];
    inner.update((prev) => {
      nextState = reduceTopic(kind, prev, frame);
      return nextState;
    });
    return nextState;
  }

  function bindStream(stream: StreamClient): () => void {
    const initialSeq = get(inner).last_seq;
    return stream.subscribe(
      topic,
      (frame) => {
        applyFrame(frame);
      },
      initialSeq
    );
  }

  function reset(): void {
    inner.set(newInitialState(kind, topic));
  }

  return {
    subscribe: inner.subscribe,
    topic,
    kind,
    current: () => get(inner),
    applyFrame,
    bindStream,
    reset
  };
}
