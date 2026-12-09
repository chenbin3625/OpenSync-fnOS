import { useEffect, useState } from 'react';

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

function readViewport(): ViewportState {
  if (typeof window === 'undefined') {
    return { isMobile: false, isCompact: false, isWide: false, isNarrow: false };
  }
  const width = window.innerWidth;
  return {
    isMobile: width < MOBILE_BREAKPOINT,
    isCompact: width < COMPACT_BREAKPOINT,
    isWide: width >= WIDE_BREAKPOINT,
    isNarrow: width < NARROW_BREAKPOINT,
  };
}

export function useViewport(): ViewportState {
  const [viewport, setViewport] = useState<ViewportState>(readViewport);

  useEffect(() => {
    if (typeof window === 'undefined' || !window.matchMedia) {
      return;
    }
    const mobileMql = window.matchMedia(`(max-width: ${MOBILE_BREAKPOINT - 1}px)`);
    const compactMql = window.matchMedia(`(max-width: ${COMPACT_BREAKPOINT - 1}px)`);
    const wideMql = window.matchMedia(`(min-width: ${WIDE_BREAKPOINT}px)`);
    const narrowMql = window.matchMedia(`(max-width: ${NARROW_BREAKPOINT - 1}px)`);

    const sync = () => {
      setViewport({
        isMobile: mobileMql.matches,
        isCompact: compactMql.matches,
        isWide: wideMql.matches,
        isNarrow: narrowMql.matches,
      });
    };

    sync();

    if (typeof mobileMql.addEventListener === 'function') {
      mobileMql.addEventListener('change', sync);
      compactMql.addEventListener('change', sync);
      wideMql.addEventListener('change', sync);
      narrowMql.addEventListener('change', sync);
      return () => {
        mobileMql.removeEventListener('change', sync);
        compactMql.removeEventListener('change', sync);
        wideMql.removeEventListener('change', sync);
        narrowMql.removeEventListener('change', sync);
      };
    }

    mobileMql.addListener(sync);
    compactMql.addListener(sync);
    wideMql.addListener(sync);
    narrowMql.addListener(sync);
    return () => {
      mobileMql.removeListener(sync);
      compactMql.removeListener(sync);
      wideMql.removeListener(sync);
      narrowMql.removeListener(sync);
    };
  }, []);

  return viewport;
}
