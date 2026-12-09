/**
 * Official fnOS Web App SDK (@trimjs/web-app) integration with graceful standalone-browser fallback.
 * Safely wraps TrimApp as a lazy singleton so standalone browsers never hang or throw unhandled rejections.
 */
import { TrimApp } from '@trimjs/web-app';

interface LegacyTrimHostBridge {
  pickSharedFile?: (options?: Record<string, unknown>) => Promise<unknown>;
}

declare global {
  interface Window {
    trim?: LegacyTrimHostBridge;
    __TRIM_WEB_APP__?: LegacyTrimHostBridge;
  }
}

export interface FnOSPlatformInfo {
  theme?: string;
  systemVersion?: string;
}

const APP_NAME = 'opensync';
const HOST_READY_TIMEOUT_MS = 10_000;
const HOST_ACTION_TIMEOUT_MS = 5_000;

let trimAppSingleton: TrimApp | null | undefined;

function isFnOSMobileWebView(): boolean {
  try {
    return typeof window !== 'undefined' && Boolean((window as { flutter_inappwebview?: unknown }).flutter_inappwebview);
  } catch (err) {
    console.warn('[opensync] unable to open fnOS app settings', err);
    return false;
  }
}

function withTimeout<T>(promise: Promise<T>, timeoutMs: number): Promise<T> {
  return new Promise<T>((resolve, reject) => {
    let settled = false;
    const timer = window.setTimeout(() => {
      if (!settled) {
        settled = true;
        reject(new Error(`fnOS SDK request timed out after ${timeoutMs}ms`));
      }
    }, timeoutMs);

    promise.then(
      (value) => {
        if (!settled) {
          settled = true;
          window.clearTimeout(timer);
          resolve(value);
        }
      },
      (err) => {
        if (!settled) {
          settled = true;
          window.clearTimeout(timer);
          reject(err);
        }
      },
    );
  });
}

/**
 * Lazily creates and caches the TrimApp singleton for opensync.
 * Returns null if construction throws in a restricted environment.
 */
export function getTrimApp(): TrimApp | null {
  if (trimAppSingleton !== undefined) {
    return trimAppSingleton;
  }
  try {
    const instance = new TrimApp({ appName: APP_NAME });
    // Swallow background handshake rejections when running outside an fnOS host.
    instance.ready().catch(() => undefined);
    trimAppSingleton = instance;
  } catch {
    trimAppSingleton = null;
  }
  return trimAppSingleton;
}

export function isInFnOSIframe(): boolean {
  try {
    return window.self !== window.top;
  } catch {
    return true;
  }
}

function isInFnOSHost(): boolean {
  return isInFnOSIframe() || isFnOSMobileWebView();
}

async function ensureFnOSBridgeReady(app: TrimApp): Promise<void> {
  try {
    await withTimeout(app.ready(), HOST_READY_TIMEOUT_MS);
  } catch {
    // The SDK may fail its first host probe while the fnOS desktop is still mounting.
    await withTimeout(
      app.reconnectHost().then(() => app.ready()),
      HOST_READY_TIMEOUT_MS,
    );
  }
}

/**
 * Starts fnOS host discovery early so the first picker/settings action
 * does not pay for the SDK's full fallback probe chain.
 */
export function warmUpFnOSHostBridge(): void {
  if (!isInFnOSHost()) {
    return;
  }
  const app = getTrimApp();
  if (!app) {
    return;
  }
  void ensureFnOSBridgeReady(app).catch(() => undefined);
}

export function hasPickSharedFileSupport(): boolean {
  if (isInFnOSHost()) {
    return true;
  }
  return Boolean(window.trim?.pickSharedFile || window.__TRIM_WEB_APP__?.pickSharedFile);
}

function extractLegacyPickedPath(result: unknown): string | null {
  if (typeof result === 'string' && result.trim()) {
    return result.trim();
  }
  if (Array.isArray(result) && typeof result[0] === 'string' && result[0].trim()) {
    return result[0].trim();
  }
  if (result && typeof result === 'object') {
    const obj = result as { code?: unknown; data?: unknown; path?: unknown };
    if (obj.code === 0 && Array.isArray(obj.data) && typeof obj.data[0] === 'string' && obj.data[0].trim()) {
      return obj.data[0].trim();
    }
    if (typeof obj.path === 'string' && obj.path.trim()) {
      return obj.path.trim();
    }
  }
  return null;
}

/**
 * Invokes fnOS shared folder authorization picker via official @trimjs/web-app SDK,
 * falling back to legacy window.trim.pickSharedFile if needed.
 */
export async function invokePickSharedFile(): Promise<string | null> {
  const app = getTrimApp();
  if (app && isInFnOSHost()) {
    try {
      await ensureFnOSBridgeReady(app);
      const res = await app.pickSharedFile({
        multiple: false,
        sidebarGroup: ['storage', 'myFiles', 'otherShare', 'external'],
      });
      if (res && res.code === 0 && Array.isArray(res.data) && res.data.length > 0) {
        const picked = res.data[0];
        return typeof picked === 'string' && picked.trim() ? picked.trim() : null;
      }
      // Valid response received from host (e.g. user cancelled); do not re-trigger fallback.
      if (res && typeof res.code === 'number') {
        return null;
      }
    } catch {
      // Fall through to legacy bridge below.
    }
  }

  const legacyFn = window.trim?.pickSharedFile || window.__TRIM_WEB_APP__?.pickSharedFile;
  if (!legacyFn) {
    return null;
  }
  try {
    const result = await legacyFn({ type: 'dir', multiple: false });
    return extractLegacyPickedPath(result);
  } catch {
    return null;
  }
}

/**
 * Opens fnOS system App Settings page for opensync when running inside fnOS host.
 * Returns true if the host call succeeded, false otherwise.
 */
export async function openFnOSAppSettings(): Promise<boolean> {
  if (!isInFnOSHost()) {
    return false;
  }
  const app = getTrimApp();
  if (!app) {
    return false;
  }
  try {
    await ensureFnOSBridgeReady(app);
    await withTimeout(app.openAppSetting(), HOST_ACTION_TIMEOUT_MS);
    return true;
  } catch {
    return false;
  }
}

/**
 * Opens an external URL via fnOS TrimApp.openURL inside fnOS host,
 * or falls back to window.open in standalone browsers.
 */
export async function openExternalUrl(url: string): Promise<void> {
  if (isInFnOSHost()) {
    const app = getTrimApp();
    if (app) {
      try {
        await withTimeout(app.ready(), 1500);
        await withTimeout(app.openURL(url, '_blank', 'noopener,noreferrer'), 2000);
        return;
      } catch {
        // Fall back to standard browser tab below.
      }
    }
  }
  window.open(url, '_blank', 'noopener,noreferrer');
}

/**
 * Queries fnOS platform config (theme, systemVersion) with a strict 1.5s timeout
 * so standalone browsers never hang.
 */
export async function getFnOSPlatformInfo(): Promise<FnOSPlatformInfo | null> {
  const app = getTrimApp();
  if (!app) {
    return null;
  }
  try {
    const config = await withTimeout(app.getPlatformConfig(), 1500);
    if (!config) {
      return null;
    }
    return {
      theme: config.theme,
      systemVersion: config.systemVersion,
    };
  } catch {
    return null;
  }
}
