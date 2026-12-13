// Reactive Svelte store for topic `wall` backed directly by the conformance-tested
// `reduceWall` reducer (`src/lib/state/reducers/wall.ts`, tested against
// `contracts/conformance/13_wall_modes_and_privacy.json`).
//
// Importing directly from `$lib/state/reducers/wall` (rather than the all-topics barrel)
// guarantees identical conformance behaviour while keeping `/wall/`'s route chunk tiny.

import { create } from '@bufbuild/protobuf';
import { get, writable, type Readable } from 'svelte/store';
import {
  ServerFrameSchema,
  SnapshotSchema,
  type ServerFrame
} from '$lib/gen/guildhall/v1/stream_pb';
import type { WallSnapshot } from '$lib/gen/guildhall/v1/wall_pb';
import type { StreamClient } from '$lib/net/stream';
import { newWallState, reduceWall, type WallState } from '$lib/state/reducers/wall';

export interface WallStore extends Readable<WallState> {
  readonly topic: 'wall';
  current(): WallState;
  applyFrame(frame: ServerFrame): WallState;
  applySnapshotProto(snapshot: WallSnapshot, seq?: number): WallState;
  restoreCachedState(cached: WallState): void;
  bindStream(stream: Pick<StreamClient, 'subscribe'>): () => void;
  reset(): void;
}

/** Create a reactive `wall` topic store backed by the exact conformance reducer `reduceWall`. */
export function createWallStore(initial?: WallState): WallStore {
  const inner = writable<WallState>(initial ?? newWallState());

  function applyFrame(frame: ServerFrame): WallState {
    let nextState!: WallState;
    inner.update((prev) => {
      nextState = reduceWall(prev, frame);
      return nextState;
    });
    return nextState;
  }

  function applySnapshotProto(snapshot: WallSnapshot, seq?: number): WallState {
    const curSeq = Math.max(get(inner).last_seq, seq ?? 1);
    const frame = create(ServerFrameSchema, {
      frame: {
        case: 'snapshot',
        value: create(SnapshotSchema, {
          topic: 'wall',
          seq: BigInt(curSeq),
          state: {
            case: 'wall',
            value: snapshot
          }
        })
      }
    });
    return applyFrame(frame);
  }

  function restoreCachedState(cached: WallState): void {
    if (cached && cached.topic === 'wall' && cached.has_snapshot) {
      inner.set({ ...cached, needs_resync: false });
    }
  }

  function bindStream(stream: Pick<StreamClient, 'subscribe'>): () => void {
    const initialSeq = get(inner).last_seq;
    return stream.subscribe(
      'wall',
      (frame) => {
        applyFrame(frame);
      },
      initialSeq
    );
  }

  function reset(): void {
    inner.set(newWallState());
  }

  return {
    subscribe: inner.subscribe,
    topic: 'wall',
    current: () => get(inner),
    applyFrame,
    applySnapshotProto,
    restoreCachedState,
    bindStream,
    reset
  };
}
