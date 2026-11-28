import { useEffect, useState } from 'react';

export const MOBILE_BREAKPOINT = 768;
export const COMPACT_BREAKPOINT = 520;

export interface ViewportState {
  isMobile: boolean;
  isCompact: boolean;
}

function readViewport(): ViewportState {
  if (typeof window === 'undefined') {
    return { isMobile: false, isCompact: false };
  }
  const width = window.innerWidth;
  return {
    isMobile: width < MOBILE_BREAKPOINT,
    isCompact: width < COMPACT_BREAKPOINT,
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

    const sync = () => {
      setViewport({
        isMobile: mobileMql.matches,
        isCompact: compactMql.matches,
      });
    };

    sync();

    if (typeof mobileMql.addEventListener === 'function') {
      mobileMql.addEventListener('change', sync);
      compactMql.addEventListener('change', sync);
      return () => {
        mobileMql.removeEventListener('change', sync);
        compactMql.removeEventListener('change', sync);
      };
    }

    mobileMql.addListener(sync);
    compactMql.addListener(sync);
    return () => {
      mobileMql.removeListener(sync);
      compactMql.removeListener(sync);
    };
  }, []);

  return viewport;
}
