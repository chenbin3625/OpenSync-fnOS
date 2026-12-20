export const THEME_STORAGE_KEY = 'opensync-theme';

export type ThemeMode = 'dark' | 'light';

export function getPreferredTheme(): boolean {
  try {
    const saved = window.localStorage.getItem(THEME_STORAGE_KEY);
    return (
      saved === 'dark' ||
      (saved === null &&
        typeof window.matchMedia === 'function' &&
        window.matchMedia('(prefers-color-scheme: dark)').matches)
    );
  } catch {
    return false;
  }
}

export function isDarkMode(): boolean {
  if (typeof document === 'undefined') return false;
  return (
    document.body.getAttribute('theme-mode') === 'dark' ||
    document.documentElement.getAttribute('data-theme') === 'dark'
  );
}

export function applyTheme(dark: boolean, persist = false): void {
  if (typeof document !== 'undefined') {
    const mode: ThemeMode = dark ? 'dark' : 'light';
    document.documentElement.setAttribute('data-theme', mode);
    document.documentElement.style.colorScheme = mode;
    if (dark) {
      document.body.setAttribute('theme-mode', 'dark');
    } else {
      document.body.removeAttribute('theme-mode');
    }
  }
  if (persist) {
    try {
      window.localStorage.setItem(THEME_STORAGE_KEY, dark ? 'dark' : 'light');
    } catch {
      // ignore storage access errors in sandboxed iframes
    }
  }
}

export function initTheme(): boolean {
  const preferDark = getPreferredTheme();
  applyTheme(preferDark, false);
  if (typeof document !== 'undefined') {
    document.documentElement.removeAttribute('data-booting');
  }
  return preferDark;
}

export function toggleTheme(currentDark?: boolean): boolean {
  const next = !(currentDark ?? isDarkMode());
  applyTheme(next, true);
  return next;
}
