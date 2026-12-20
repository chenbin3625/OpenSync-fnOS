import { useSyncExternalStore } from 'react';

export const MOBILE_BREAKPOINT = 1024;
export const COMPACT_BREAKPOINT = 520;
export const WIDE_BREAKPOINT = 1600;
export const NARROW_BREAKPOINT = 1024;

export interface ViewportState {
  isMobile: boolean;
  isCompact: boolean;
  isWide: boolean;
  isNarrow: boolean;
}

const SERVER_SNAPSHOT: ViewportState = {
  isMobile: false,
  isCompact: false,
  isWide: false,
  isNarrow: false,
};

let mobileMql: MediaQueryList | null = null;
let compactMql: MediaQueryList | null = null;
let wideMql: MediaQueryList | null = null;
let currentSnapshot: ViewportState = SERVER_SNAPSHOT;
let listenerCount = 0;
const subscribers = new Set<() => void>();

function ensureMediaQueries(): boolean {
  if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') {
    return false;
  }
  if (!mobileMql) {
    mobileMql = window.matchMedia(`(max-width: ${MOBILE_BREAKPOINT - 1}px)`);
    compactMql = window.matchMedia(`(max-width: ${COMPACT_BREAKPOINT - 1}px)`);
    wideMql = window.matchMedia(`(min-width: ${WIDE_BREAKPOINT}px)`);
  }
  return true;
}

function readViewport(): ViewportState {
  if (!ensureMediaQueries()) {
    return typeof window === 'undefined' ? SERVER_SNAPSHOT : {
      isMobile: window.innerWidth < MOBILE_BREAKPOINT,
      isCompact: window.innerWidth < COMPACT_BREAKPOINT,
      isWide: window.innerWidth >= WIDE_BREAKPOINT,
      isNarrow: window.innerWidth < NARROW_BREAKPOINT,
    };
  }
  const isMobile = mobileMql!.matches;
  const isCompact = compactMql!.matches;
  const isWide = wideMql!.matches;
  if (
    currentSnapshot !== SERVER_SNAPSHOT &&
    currentSnapshot.isMobile === isMobile &&
    currentSnapshot.isCompact === isCompact &&
    currentSnapshot.isWide === isWide
  ) {
    return currentSnapshot;
  }
  currentSnapshot = {
    isMobile,
    isCompact,
    isWide,
    isNarrow: isMobile,
  };
  return currentSnapshot;
}

function handleChange(): void {
  const prev = currentSnapshot;
  const next = readViewport();
  if (next === prev) return;
  for (const cb of subscribers) {
    cb();
  }
}

function attachListeners(): void {
  if (!ensureMediaQueries()) return;
  const queries = [mobileMql!, compactMql!, wideMql!];
  for (const mql of queries) {
    if (typeof mql.addEventListener === 'function') {
      mql.addEventListener('change', handleChange);
    } else {
      mql.addListener(handleChange);
    }
  }
}

function detachListeners(): void {
  if (!mobileMql || !compactMql || !wideMql) return;
  const queries = [mobileMql, compactMql, wideMql];
  for (const mql of queries) {
    if (typeof mql.removeEventListener === 'function') {
      mql.removeEventListener('change', handleChange);
    } else {
      mql.removeListener(handleChange);
    }
  }
}

function subscribe(callback: () => void): () => void {
  subscribers.add(callback);
  if (listenerCount === 0) {
    attachListeners();
    currentSnapshot = readViewport();
  }
  listenerCount += 1;

  return () => {
    subscribers.delete(callback);
    listenerCount = Math.max(0, listenerCount - 1);
    if (listenerCount === 0) {
      detachListeners();
    }
  };
}

function getSnapshot(): ViewportState {
  return readViewport();
}

function getServerSnapshot(): ViewportState {
  return SERVER_SNAPSHOT;
}

export function useViewport(): ViewportState {
  return useSyncExternalStore(subscribe, getSnapshot, getServerSnapshot);
}
