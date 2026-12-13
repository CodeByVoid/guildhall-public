<script lang="ts" generics="T">
  // Reusable virtualized list component (Dev Plan §11.2, §11.7).
  // Handles 10,000+ rows with O(visible + overscan) DOM nodes, supporting both fixed
  // and dynamically measured variable row heights via prefix sums + binary search.

  import type { Snippet } from 'svelte';

  interface Props {
    items: readonly T[];
    itemHeight?: number;
    estimatedItemHeight?: number;
    overscan?: number;
    viewportHeight?: number;
    itemKey?: (item: T, index: number) => string | number;
    ariaLabel?: string;
    class?: string;
    children: Snippet<[item: T, index: number]>;
  }

  let {
    items,
    itemHeight,
    estimatedItemHeight = 56,
    overscan = 6,
    viewportHeight = 480,
    itemKey = (_item, idx) => idx,
    ariaLabel = '',
    class: className = '',
    children
  }: Props = $props();

  let containerEl: HTMLDivElement | undefined = $state(undefined);
  let scrollTop = $state(0);
  let measuredViewportHeight = $state(0);
  let measuredVersion = $state(0);

  // Sparse height cache for variable-height rows (ignored when fixed `itemHeight` is set).
  const measuredHeights = new Map<string | number, number>();

  let effectiveViewportHeight = $derived(
    measuredViewportHeight > 0 ? measuredViewportHeight : viewportHeight
  );
  let defaultHeight = $derived(Math.max(1, itemHeight ?? estimatedItemHeight));

  // Prefix-sum offset table rebuilt when item count, fixed height, or measured heights change.
  let layout = $derived.by(() => {
    const count = items.length;
    const base = defaultHeight;
    if (itemHeight !== undefined) {
      return {
        fixed: true as const,
        totalHeight: count * base,
        offsets: null as Float64Array | null
      };
    }

    // Depend on measuredVersion so variable row height updates recompute offsets.
    void measuredVersion;
    const offsets = new Float64Array(count + 1);
    let acc = 0;
    for (let i = 0; i < count; i++) {
      offsets[i] = acc;
      const key = itemKey(items[i], i);
      acc += measuredHeights.get(key) ?? base;
    }
    offsets[count] = acc;
    return {
      fixed: false as const,
      totalHeight: acc,
      offsets
    };
  });

  function offsetAt(index: number): number {
    if (index <= 0) return 0;
    if (layout.fixed || !layout.offsets) {
      return index * defaultHeight;
    }
    const clamped = Math.min(index, items.length);
    return layout.offsets[clamped];
  }

  function findIndexAtOffset(targetY: number): number {
    const count = items.length;
    if (count === 0 || targetY <= 0) return 0;
    if (layout.fixed || !layout.offsets) {
      return Math.min(count - 1, Math.floor(targetY / defaultHeight));
    }
    const offsets = layout.offsets;
    let lo = 0;
    let hi = count - 1;
    while (lo <= hi) {
      const mid = (lo + hi) >>> 1;
      if (offsets[mid + 1] <= targetY) {
        lo = mid + 1;
      } else if (offsets[mid] > targetY) {
        hi = mid - 1;
      } else {
        return mid;
      }
    }
    return Math.min(count - 1, lo);
  }

  let visibleRange = $derived.by(() => {
    const count = items.length;
    if (count === 0) {
      return { start: 0, end: 0 };
    }
    const first = findIndexAtOffset(scrollTop);
    const last = findIndexAtOffset(scrollTop + effectiveViewportHeight);
    const start = Math.max(0, first - overscan);
    const end = Math.min(count, last + 1 + overscan);
    return { start, end };
  });

  let visibleEntries = $derived.by(() => {
    const out: Array<{ item: T; index: number; key: string | number; top: number }> = [];
    for (let i = visibleRange.start; i < visibleRange.end; i++) {
      const item = items[i];
      out.push({
        item,
        index: i,
        key: itemKey(item, i),
        top: offsetAt(i)
      });
    }
    return out;
  });

  function handleScroll(): void {
    if (!containerEl) return;
    scrollTop = containerEl.scrollTop;
  }

  $effect(() => {
    const el = containerEl;
    if (!el) return;
    if (el.scrollTop !== scrollTop) {
      el.scrollTop = scrollTop;
    }
    if (el.clientHeight > 0) {
      measuredViewportHeight = el.clientHeight;
    }
    if (typeof ResizeObserver === 'undefined') return;
    const ro = new ResizeObserver((entries) => {
      for (const entry of entries) {
        const h = Math.round(entry.contentRect.height);
        if (h > 0 && h !== measuredViewportHeight) {
          measuredViewportHeight = h;
        }
      }
    });
    ro.observe(el);
    return () => ro.disconnect();
  });

  function measureRow(node: HTMLElement, key: string | number) {
    if (itemHeight !== undefined) {
      return {};
    }
    let currentKey = key;
    const update = () => {
      const h = Math.round(node.getBoundingClientRect().height || node.offsetHeight);
      if (h > 0 && measuredHeights.get(currentKey) !== h) {
        measuredHeights.set(currentKey, h);
        measuredVersion += 1;
      }
    };
    update();
    let ro: ResizeObserver | null = null;
    if (typeof ResizeObserver !== 'undefined') {
      ro = new ResizeObserver(update);
      ro.observe(node);
    }
    return {
      update(nextKey: string | number) {
        currentKey = nextKey;
        update();
      },
      destroy() {
        ro?.disconnect();
      }
    };
  }

  /** Programmatically scroll a row into view. */
  export function scrollToIndex(index: number, align: 'start' | 'center' | 'end' = 'start'): void {
    if (items.length === 0) return;
    const clamped = Math.max(0, Math.min(items.length - 1, index));
    const rowTop = offsetAt(clamped);
    const rowBottom = offsetAt(clamped + 1);
    const rowHeight = rowBottom - rowTop;
    let nextTop = rowTop;
    if (align === 'center') {
      nextTop = Math.max(0, rowTop - (effectiveViewportHeight - rowHeight) / 2);
    } else if (align === 'end') {
      nextTop = Math.max(0, rowBottom - effectiveViewportHeight);
    }
    scrollTop = nextTop;
    if (containerEl) {
      containerEl.scrollTop = nextTop;
    }
  }

  /** Scroll to the bottom of the virtualized list. */
  export function scrollToBottom(): void {
    const target = Math.max(0, layout.totalHeight - effectiveViewportHeight);
    scrollTop = target;
    if (containerEl) {
      containerEl.scrollTop = target;
    }
  }

  /** Inspect the currently rendered [start, end) slice. */
  export function getVisibleRange(): { start: number; end: number } {
    return { ...visibleRange };
  }
</script>

<div
  bind:this={containerEl}
  class="gh-windowed-list {className}"
  role="list"
  aria-label={ariaLabel || undefined}
  onscroll={handleScroll}
  style:height="{viewportHeight}px"
>
  <div class="gh-windowed-list__spacer" style:height="{layout.totalHeight}px">
    {#each visibleEntries as entry (entry.key)}
      <div
        class="gh-windowed-list__row"
        role="listitem"
        data-index={entry.index}
        style:transform="translateY({entry.top}px)"
        use:measureRow={entry.key}
      >
        {@render children(entry.item, entry.index)}
      </div>
    {/each}
  </div>
</div>

<style>
  .gh-windowed-list {
    position: relative;
    overflow-y: auto;
    overflow-x: hidden;
    contain: strict;
    will-change: scroll-position;
    background: var(--gh-color-surface-primary);
    border: 1px solid var(--gh-color-border-default);
    border-radius: var(--gh-radius-card);
  }

  .gh-windowed-list__spacer {
    position: relative;
    width: 100%;
  }

  .gh-windowed-list__row {
    position: absolute;
    top: 0;
    left: 0;
    right: 0;
    will-change: transform;
  }
</style>
