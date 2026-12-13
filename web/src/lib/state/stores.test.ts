import { create } from '@bufbuild/protobuf';
import { get } from 'svelte/store';
import { describe, expect, it, vi } from 'vitest';
import {
  DegradedKind,
  DegradedReasonSchema,
  HubStatusSchema,
  WindowStatusSchema
} from '$lib/gen/guildhall/v1/hubstatus_pb';
import {
  EventSchema,
  ServerFrameSchema,
  SnapshotSchema,
  ThreadPayloadSchema,
  ThreadSnapshotSchema
} from '$lib/gen/guildhall/v1/stream_pb';
import { ThreadSchema, ThreadStatus } from '$lib/gen/guildhall/v1/thread_pb';
import { DEGRADED_KIND_NAMES, createHubStatusStore } from './index';
import { createTopicStore } from './topicStore';

describe('HubStatusStore (R48, Dev Plan §7.13)', () => {
  it('hides indicator when healthy, orders degraded reasons by priority, and filters window_active by affects_me/admin', () => {
    let nowMs = 1_797_120_000_000;
    const store = createHubStatusStore({ clearDebounceMs: 0, now: () => nowMs });

    // Healthy -> hidden
    expect(get(store).indicator.visible).toBe(false);

    // Window active for unaffected non-admin -> stays hidden
    store.applyHubStatusProto(
      create(HubStatusSchema, {
        sentAt: BigInt(nowMs),
        degraded: [
          create(DegradedReasonSchema, { kind: DegradedKind.WINDOW_ACTIVE, since: BigInt(nowMs) })
        ],
        affectsMe: [],
        window: create(WindowStatusSchema, {
          enabled: true,
          effective: true,
          active: true,
          start: '02:00',
          end: '06:00',
          nextEndAt: BigInt(nowMs + 3_600_000)
        })
      })
    );
    expect(get(store).indicator.visible).toBe(false);
    expect(get(store).windowBanner).toBeNull();

    // Admin sees window_active even when affects_me is empty
    store.setIsAdmin(true);
    expect(get(store).indicator.visible).toBe(true);
    expect(get(store).indicator.primary_kind).toBe(DEGRADED_KIND_NAMES.WINDOW_ACTIVE);

    // Non-admin with affects_me sees both indicator and window banner
    store.setIsAdmin(false);
    store.applyHubStatusProto(
      create(HubStatusSchema, {
        sentAt: BigInt(nowMs),
        degraded: [
          create(DegradedReasonSchema, { kind: DegradedKind.WINDOW_ACTIVE, since: BigInt(nowMs) }),
          create(DegradedReasonSchema, { kind: DegradedKind.MEMORY_PRESSURE, since: BigInt(nowMs) }),
          create(DegradedReasonSchema, { kind: DegradedKind.ON_BATTERY, since: BigInt(nowMs) })
        ],
        affectsMe: [DegradedKind.WINDOW_ACTIVE],
        window: create(WindowStatusSchema, {
          enabled: true,
          effective: true,
          active: true,
          start: '02:00',
          end: '06:00',
          nextEndAt: BigInt(nowMs + 1_800_000)
        })
      })
    );
    const snap = get(store);
    expect(snap.indicator.visible).toBe(true);
    // Priority order: ON_BATTERY (#2) beats MEMORY_PRESSURE (#3) and WINDOW_ACTIVE (#6)
    expect(snap.indicator.primary_kind).toBe(DEGRADED_KIND_NAMES.ON_BATTERY);
    expect(snap.indicator.extra_count).toBe(2);
    expect(snap.windowBanner?.phase).toBe('during');

    // Disconnected > 10 s synthesizes HUB_UNREACHABLE (#1)
    store.setConnectionState({
      connected: false,
      disconnectedSince: nowMs - 11_000,
      nextRetryAt: nowMs + 4_000
    });
    const unreachSnap = get(store);
    expect(unreachSnap.indicator.primary_kind).toBe(DEGRADED_KIND_NAMES.HUB_UNREACHABLE);
    expect(unreachSnap.indicator.extra_count).toBe(3);
    expect(unreachSnap.retryInSeconds).toBe(4);

    store.dispose();
  });

  it('debounces clearing the last degraded reason for 10 s to avoid header flicker', () => {
    vi.useFakeTimers();
    let nowMs = 1_797_120_000_000;
    const store = createHubStatusStore({ clearDebounceMs: 10_000, now: () => nowMs });

    store.applyHubStatusProto(
      create(HubStatusSchema, {
        degraded: [create(DegradedReasonSchema, { kind: DegradedKind.DISK_LOW, since: BigInt(nowMs) })]
      })
    );
    expect(get(store).indicator.visible).toBe(true);

    // Clear all reasons -> stays visible during 10 s debounce window
    store.applyHubStatusProto(create(HubStatusSchema, { degraded: [] }));
    expect(get(store).indicator.visible).toBe(true);

    nowMs += 10_000;
    vi.advanceTimersByTime(10_000);
    expect(get(store).indicator.visible).toBe(false);

    store.dispose();
    vi.useRealTimers();
  });
});

describe('createTopicStore', () => {
  it('reduces Snapshot and Event frames reactively through the pure reducer', () => {
    const store = createTopicStore('thread', 'thread:thr_42');
    const seenTitles: string[] = [];
    const unsub = store.subscribe((s) => {
      if (s.thread) seenTitles.push(s.thread.title);
    });

    store.applyFrame(
      create(ServerFrameSchema, {
        frame: {
          case: 'snapshot',
          value: create(SnapshotSchema, {
            topic: 'thread:thr_42',
            seq: 1n,
            state: {
              case: 'thread',
              value: create(ThreadSnapshotSchema, {
                thread: create(ThreadSchema, {
                  id: 'thr_42',
                  title: 'Initial title',
                  status: ThreadStatus.IDLE
                })
              })
            }
          })
        }
      })
    );

    store.applyFrame(
      create(ServerFrameSchema, {
        frame: {
          case: 'event',
          value: create(EventSchema, {
            topic: 'thread:thr_42',
            seq: 2n,
            at: 1797120001000n,
            type: 'thread.renamed',
            payload: {
              case: 'threadRenamed',
              value: create(ThreadPayloadSchema, {
                thread: create(ThreadSchema, { id: 'thr_42', title: 'Updated title' })
              })
            }
          })
        }
      })
    );

    expect(store.current().last_seq).toBe(2);
    expect(seenTitles).toEqual(['Initial title', 'Updated title']);
    unsub();
  });
});
