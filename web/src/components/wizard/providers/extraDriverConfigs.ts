import { extractTokenJson, isMaskedSecret } from '../shared/credentialUtils.ts';

/* =====================================================================
   International Rclone Drivers (Dropbox / MEGA / pCloud / iCloud Drive)
   ===================================================================== */

export type InternationalRcloneDriver = 'dropbox' | 'mega' | 'pcloud' | 'iclouddrive';

export interface InternationalRcloneAuthState {
  dropboxToken: string;
  dropboxClientId: string;
  dropboxClientSecret: string;
  dropboxChunkSize: string;
  dropboxSharedFiles: boolean;
  dropboxSharedFolders: boolean;
  megaUser: string;
  megaPass: string;
  mega2FA: string;
  megaHardDelete: boolean;
  megaUseHTTPS: boolean;
  pcloudToken: string;
  pcloudAuthMode: 'token' | 'password';
  pcloudUsername: string;
  pcloudPassword: string;
  pcloudHostname: 'api.pcloud.com' | 'eapi.pcloud.com';
  pcloudRootFolderId: string;
  icloudAppleId: string;
  icloudPassword: string;
  icloudTrustToken: string;
  icloudCookies: string;
  icloudClientId: string;
  icloudRegion: 'global' | 'china';
}

export function defaultInternationalRcloneAuthState(): InternationalRcloneAuthState {
  return {
    dropboxToken: '',
    dropboxClientId: '',
    dropboxClientSecret: '',
    dropboxChunkSize: '48Mi',
    dropboxSharedFiles: false,
    dropboxSharedFolders: false,
    megaUser: '',
    megaPass: '',
    mega2FA: '',
    megaHardDelete: false,
    megaUseHTTPS: false,
    pcloudToken: '',
    pcloudAuthMode: 'token',
    pcloudUsername: '',
    pcloudPassword: '',
    pcloudHostname: 'api.pcloud.com',
    pcloudRootFolderId: 'd0',
    icloudAppleId: '',
    icloudPassword: '',
    icloudTrustToken: '',
    icloudCookies: '',
    icloudClientId: '',
    icloudRegion: 'global',
  };
}

function parseDropboxChunkSizeBytes(raw: string): number | null {
  const trimmed = raw.trim();
  const match = /^(\d+(?:\.\d+)?)([KMGTP]i?)?$/i.exec(trimmed);
  if (!match) return null;
  const value = Number(match[1]);
  if (!Number.isFinite(value) || value <= 0) return null;
  const suffix = (match[2] ?? '').toLowerCase();
  const multiplier =
    suffix === ''
      ? 1024
      : suffix === 'k' || suffix === 'ki'
        ? 1024
        : suffix === 'm' || suffix === 'mi'
          ? 1024 ** 2
          : suffix === 'g' || suffix === 'gi'
            ? 1024 ** 3
            : suffix === 't' || suffix === 'ti'
              ? 1024 ** 4
              : 1024 ** 5;
  return value * multiplier;
}

function normalizePCloudRoot(raw: string): string {
  const trimmed = raw.trim();
  if (!trimmed) return 'd0';
  if (/^\d+$/.test(trimmed)) return `d${trimmed}`;
  return trimmed;
}

export function buildInternationalRcloneConfig(
  driver: InternationalRcloneDriver,
  state: InternationalRcloneAuthState,
  existingConfig: Record<string, string> = {},
): { config: Record<string, string> } | { error: string } {
  if (driver === 'dropbox') {
    const token = extractTokenJson(state.dropboxToken)?.json ?? (existingConfig.token || null);
    if (!token) return { error: '请粘贴 rclone authorize "dropbox" 输出的完整 token JSON' };
    if (state.dropboxSharedFiles && state.dropboxSharedFolders) {
      return { error: 'shared_files 与 shared_folders 不能同时启用' };
    }
    const chunkSize = state.dropboxChunkSize.trim() || '48Mi';
    const chunkSizeBytes = parseDropboxChunkSizeBytes(chunkSize);
    if (chunkSizeBytes === null) {
      return { error: '分片大小格式无效，例如 48Mi' };
    }
    if (chunkSizeBytes > 150 * 1024 ** 2) {
      return { error: 'Dropbox 分片大小不能超过 150MiB' };
    }
    const config: Record<string, string> = {
      chunk_size: chunkSize,
      shared_files: state.dropboxSharedFiles ? 'true' : 'false',
      shared_folders: state.dropboxSharedFolders ? 'true' : 'false',
    };
    if (state.dropboxToken.trim()) config.token = token;
    if (state.dropboxClientId.trim()) config.client_id = state.dropboxClientId.trim();
    if (state.dropboxClientSecret.trim()) config.client_secret = state.dropboxClientSecret.trim();
    if (!state.dropboxClientId.trim() && existingConfig.client_id) config.client_id = '';
    if (!state.dropboxClientId.trim() && existingConfig.client_secret) config.client_secret = '';
    return { config };
  }

  if (driver === 'mega') {
    const user = state.megaUser.trim() || existingConfig.user || '';
    const pass = state.megaPass;
    if (!user) return { error: '请填写 MEGA 账号邮箱' };
    if (!pass && !existingConfig.pass) return { error: '请填写 MEGA 账号密码' };
    const config: Record<string, string> = {
      user,
      hard_delete: state.megaHardDelete ? 'true' : 'false',
      use_https: state.megaUseHTTPS ? 'true' : 'false',
    };
    if (pass) config.pass = pass;
    if (state.mega2FA.trim()) config['2fa'] = state.mega2FA.trim();
    return { config };
  }

  if (driver === 'pcloud') {
    const username = state.pcloudUsername.trim() || existingConfig.username || '';
    const mode = state.pcloudAuthMode;
    const regionChanged = Boolean(existingConfig.hostname) && existingConfig.hostname !== state.pcloudHostname;
    const config: Record<string, string> = {
      hostname: state.pcloudHostname,
      root_folder_id: normalizePCloudRoot(state.pcloudRootFolderId),
      auth_mode: mode,
    };
    if (mode === 'token') {
      const typed = state.pcloudToken.trim();
      const parsed = typed ? extractTokenJson(typed)?.json ?? null : null;
      if (typed && !parsed) {
        return { error: 'pCloud Token JSON 格式无效，请粘贴完整 token JSON' };
      }
      const tokenPresent = !regionChanged && Boolean(existingConfig.token);
      if (!parsed && !tokenPresent) {
        return { error: '请填写 pCloud Token JSON，或切换到账号密码模式' };
      }
      if (parsed) config.token = parsed;
      else if (!isMaskedSecret(existingConfig.token, { treatEmptyAsMasked: true })) config.token = existingConfig.token;
    } else {
      const passwordPresent = !regionChanged && Boolean(existingConfig.password);
      const password = state.pcloudPassword || (passwordPresent ? existingConfig.password : '');
      if (!username) return { error: '请填写 pCloud 账号邮箱' };
      if (!password) return { error: '请填写 pCloud 账号密码' };
      if (existingConfig.username && username !== existingConfig.username && !state.pcloudPassword) {
        return { error: '更换 pCloud 账号后需要重新填写密码' };
      }
      config.username = username;
      if (state.pcloudPassword) config.password = state.pcloudPassword;
    }
    return { config };
  }

  const appleId = state.icloudAppleId.trim() || existingConfig.apple_id || '';
  if (!appleId) return { error: '请填写 Apple ID' };
  if (!state.icloudPassword && !existingConfig.password) return { error: '请填写 Apple ID 密码' };
  if (!state.icloudTrustToken.trim() && !existingConfig.trust_token) return { error: '请填写 iCloud trust_token' };
  const config: Record<string, string> = {
    service: 'drive',
    apple_id: appleId,
    region: state.icloudRegion,
  };
  if (state.icloudPassword) config.password = state.icloudPassword;
  if (state.icloudTrustToken.trim()) config.trust_token = state.icloudTrustToken.trim();
  if (state.icloudCookies.trim()) config.cookies = state.icloudCookies.trim();
  if (state.icloudClientId.trim() || existingConfig.client_id) config.client_id = state.icloudClientId.trim();
  return { config };
}

/* =====================================================================
   PikPak
   ===================================================================== */

export type PikPakPlatform = 'web' | 'android' | 'pc';
export type PikPakAuthMode = 'token' | 'password';

export interface PikPakAuthState {
  authMode: PikPakAuthMode;
  platform: PikPakPlatform;
  refreshToken: string;
  accessToken: string;
  tokenExpiresAt: string;
  username: string;
  password: string;
  captchaToken: string;
  deviceId: string;
  rootFolderId: string;
  userAgent: string;
  uploadConcurrency: number;
}

export function createDefaultPikPakAuthState(): PikPakAuthState {
  return {
    authMode: 'token',
    platform: 'web',
    refreshToken: '',
    accessToken: '',
    tokenExpiresAt: '',
    username: '',
    password: '',
    captchaToken: '',
    deviceId: '',
    rootFolderId: '',
    userAgent: '',
    uploadConcurrency: 4,
  };
}

export function normalizedPikPakConcurrency(value: number): number {
  return Math.min(16, Math.max(1, Math.round(Number(value) || 4)));
}

function validatePikPakAuthState(
  state: PikPakAuthState,
  mode: 'create' | 'edit' = 'create',
  existingConfig: Record<string, string> = {},
): string | null {
  const hasRefresh = !isMaskedSecret(state.refreshToken, { treatEmptyAsMasked: true });
  const hasAccess = !isMaskedSecret(state.accessToken, { treatEmptyAsMasked: true });
  const existingHasRefresh = Boolean((existingConfig.refresh_token ?? '').trim());
  const existingHasAccess = Boolean((existingConfig.access_token ?? '').trim());
  const existingHasPassword = Boolean((existingConfig.password ?? '').trim());

  if (state.authMode === 'token') {
    if (!hasRefresh && !hasAccess && !(mode === 'edit' && (existingHasRefresh || existingHasAccess))) {
      return '请填写 PikPak Refresh Token；也可填写 Access Token 临时接入';
    }
  } else {
    if (!state.username.trim()) {
      return '请填写 PikPak 用户名（手机号或邮箱）';
    }
    if (!state.password.trim() && !(mode === 'edit' && existingHasPassword)) {
      return '请填写 PikPak 密码';
    }
  }
  if (state.deviceId.trim() && state.deviceId.trim().length !== 32) {
    return 'PikPak device_id 必须是 32 个字符';
  }
  if (state.rootFolderId.trim() && /[/\\\u0000]/.test(state.rootFolderId.trim())) {
    return 'PikPak 根目录 ID 不能包含斜杠或空字符';
  }
  return null;
}

export function buildPikPakConfig(
  state: PikPakAuthState,
  mode: 'create' | 'edit' = 'create',
  existingConfig: Record<string, string> = {},
): { config: Record<string, string> } | { error: string } {
  const validationError = validatePikPakAuthState(state, mode, existingConfig);
  if (validationError) {
    return { error: validationError };
  }

  const config: Record<string, string> = {
    platform: state.platform,
    upload_concurrency: String(normalizedPikPakConcurrency(state.uploadConcurrency)),
  };
  const put = (key: string, value: string) => {
    const trimmed = value.trim();
    if (!trimmed || isMaskedSecret(trimmed, { treatEmptyAsMasked: false })) {
      return;
    }
    config[key] = key === 'password' ? value : trimmed;
  };

  put('refresh_token', state.refreshToken);
  put('access_token', state.accessToken);
  if (state.authMode === 'password') {
    put('username', state.username);
    put('password', state.password);
  }
  put('token_expires_at', state.tokenExpiresAt);
  put('captcha_token', state.captchaToken);
  put('device_id', state.deviceId);
  put('root_folder_id', state.rootFolderId);
  put('user_agent', state.userAgent);
  return { config };
}

/* =====================================================================
   WPS
   ===================================================================== */

export type WPSMode = 'auto' | 'personal' | 'business';

export interface WPSAuthState {
  cookie: string;
  mode: WPSMode;
  userAgent: string;
  cookieExpiresAt: string;
}

export const DEFAULT_WPS_AUTH_STATE: WPSAuthState = {
  cookie: '',
  mode: 'auto',
  userAgent: '',
  cookieExpiresAt: '',
};

/** Accepts a raw Cookie header, a `Cookie:` line, or a bare wps_sid value. */
export function normalizeWPSCookie(raw: string): string {
  let value = raw.trim();
  if ((value.startsWith('"') && value.endsWith('"')) || (value.startsWith("'") && value.endsWith("'"))) {
    value = value.slice(1, -1).trim();
  }
  const header = /(?:^|(['"]))cookie:\s*/iu.exec(value);
  if (header) {
    value = value.slice(header.index + header[0].length).split(/[\r\n]/u, 1)[0] ?? '';
    if (header[1]) value = value.split(header[1], 1)[0] ?? '';
    value = value.trim();
  }
  if (isMaskedSecret(value, { treatEmptyAsMasked: true })) return '';
  if (!/[=;\s]/u.test(value)) {
    value = `wps_sid=${value}`;
  }
  return value
    .split(/[;\r\n]/u)
    .map((part) => part.trim())
    .filter(Boolean)
    .join('; ');
}

export function validateWPSAuthState(
  state: WPSAuthState,
  options: { isEdit?: boolean; maskedCookie?: boolean } = {},
): string | null {
  const cookie = state.cookie.trim();
  const keepExisting = Boolean(
    options.isEdit && options.maskedCookie && isMaskedSecret(cookie, { treatEmptyAsMasked: true }),
  );
  if (!keepExisting) {
    const normalized = normalizeWPSCookie(cookie);
    const sid = normalized.split('; ').find((part) => part.startsWith('wps_sid='));
    const sidValue = sid?.slice('wps_sid='.length).trim().replace(/^"(.*)"$/u, '$1');
    if (isMaskedSecret(sidValue, { treatEmptyAsMasked: true })) {
      return '请粘贴包含有效 wps_sid 的 WPS 浏览器 Cookie';
    }
  }
  if (!['auto', 'personal', 'business'].includes(state.mode)) {
    return '请选择 WPS 账号模式';
  }
  if (state.cookieExpiresAt.trim() && Number.isNaN(Date.parse(state.cookieExpiresAt))) {
    return 'Cookie 过期时间格式不正确（建议 ISO 8601，如 2026-01-01T00:00:00Z）';
  }
  return null;
}

export function buildWPSConfig(
  state: WPSAuthState,
  options: { isEdit?: boolean; maskedCookie?: boolean; existingConfig?: Record<string, string> } = {},
): { config: Record<string, string> } | { error: string } {
  const error = validateWPSAuthState(state, options);
  if (error) return { error };
  const config: Record<string, string> = { mode: state.mode };
  const cookie = state.cookie.trim();
  if (!(options.isEdit && options.maskedCookie && isMaskedSecret(cookie, { treatEmptyAsMasked: true }))) {
    config.cookie = normalizeWPSCookie(cookie);
  }
  const userAgent = state.userAgent.trim();
  if (userAgent || options.existingConfig?.user_agent) config.user_agent = userAgent;
  const expiresAt = state.cookieExpiresAt.trim();
  if (expiresAt || options.existingConfig?.cookie_expires_at) {
    config.cookie_expires_at = expiresAt ? new Date(expiresAt).toISOString() : '';
  }
  return { config };
}

/* =====================================================================
   Xunlei
   ===================================================================== */

export type XunleiAuthMode = 'refresh_token' | 'access_token';

export interface XunleiAuthValues {
  authMode: XunleiAuthMode;
  accessToken: string;
  refreshToken: string;
  tokenExpiresAt?: string;
  clientId: string;
  clientSecret: string;
  clientVersion: string;
  packageName: string;
  deviceId: string;
  userId?: string;
  captchaToken: string;
  captchaTokenExpiresAt?: string;
  rootFolderId: string;
  space: string;
  apiBaseUrl: string;
  authBaseUrl: string;
  uploadConcurrency: number;
}

export interface XunleiAuthFieldErrors {
  accessToken?: string;
  refreshToken?: string;
  general?: string;
}

export type XunleiConfigPayload = Record<string, string>;

export const XUNLEI_DEFAULTS = {
  clientId: 'Xp6vsxz_7IYVw2BB',
  clientSecret: 'Xp6vsy4tN9toTVdMSpomVdXpRmES',
  clientVersion: '8.31.0.9726',
  packageName: 'com.xunlei.downloadprovider',
} as const;

export const DEFAULT_XUNLEI_AUTH_VALUES: XunleiAuthValues = {
  authMode: 'refresh_token',
  accessToken: '',
  refreshToken: '',
  clientId: XUNLEI_DEFAULTS.clientId,
  clientSecret: XUNLEI_DEFAULTS.clientSecret,
  clientVersion: XUNLEI_DEFAULTS.clientVersion,
  packageName: XUNLEI_DEFAULTS.packageName,
  deviceId: '',
  captchaToken: '',
  rootFolderId: '',
  space: '',
  apiBaseUrl: '',
  authBaseUrl: '',
  uploadConcurrency: 3,
};

export function validateXunleiAuthValues(
  values: XunleiAuthValues,
  options: { isEdit?: boolean; hasStoredToken?: boolean } = {},
): XunleiAuthFieldErrors {
  const errors: XunleiAuthFieldErrors = {};
  const hasAccess = !isMaskedSecret(values.accessToken, { treatEmptyAsMasked: true });
  const hasRefresh = !isMaskedSecret(values.refreshToken, { treatEmptyAsMasked: true });

  if (!hasAccess && !hasRefresh && !(options.isEdit && options.hasStoredToken)) {
    errors.general = '迅雷云盘至少需要 Refresh Token 或 Access Token';
  }
  return errors;
}

export function toXunleiConfigPayload(values: XunleiAuthValues): XunleiConfigPayload {
  const payload: XunleiConfigPayload = {};
  const put = (key: string, value: string, trim = true) => {
    const normalized = trim ? value.trim() : value;
    if (normalized) payload[key] = normalized;
  };

  put('refresh_token', values.refreshToken);
  put('access_token', values.accessToken);
  if (values.tokenExpiresAt !== undefined) payload.token_expires_at = values.tokenExpiresAt;
  put('client_id', values.clientId);
  put('client_secret', values.clientSecret, false);
  put('client_version', values.clientVersion);
  put('package_name', values.packageName);
  put('device_id', values.deviceId);
  put('user_id', values.userId ?? '');
  put('captcha_token', values.captchaToken);
  put('captcha_token_expires_at', values.captchaTokenExpiresAt ?? '');
  payload.root_folder_id = values.rootFolderId.trim();
  payload.space = values.space.trim();
  payload.api_base_url = values.apiBaseUrl.trim();
  payload.auth_base_url = values.authBaseUrl.trim();
  if (Number.isFinite(values.uploadConcurrency) && values.uploadConcurrency > 0) {
    payload.upload_concurrency = String(Math.trunc(values.uploadConcurrency));
  }
  return payload;
}

/* =====================================================================
   GuangYaPan
   ===================================================================== */

export type GuangYaPanAuthTab = 'qr' | 'token';

export interface GuangYaPanAuthValues {
  tab: GuangYaPanAuthTab;
  accessToken: string;
  refreshToken: string;
  tokenExpiresAt: string;
  clientId: string;
  rootFolderId: string;
}

export type GuangYaPanConfigPayload = Record<string, string>;

export const DEFAULT_GUANGYAPAN_CLIENT_ID = 'aMe-8VSlkrbQXpUR';

export const DEFAULT_GUANGYAPAN_AUTH_VALUES: GuangYaPanAuthValues = {
  tab: 'qr',
  accessToken: '',
  refreshToken: '',
  tokenExpiresAt: '',
  clientId: DEFAULT_GUANGYAPAN_CLIENT_ID,
  rootFolderId: '',
};

export function usableGuangYaPanToken(value: string | undefined): string {
  const trimmed = (value ?? '').trim();
  return trimmed && !isMaskedSecret(trimmed, { treatEmptyAsMasked: false }) ? trimmed : '';
}

export function toGuangYaPanConfigPayload(values: GuangYaPanAuthValues): GuangYaPanConfigPayload {
  const payload: GuangYaPanConfigPayload = {
    client_id: values.clientId.trim() || DEFAULT_GUANGYAPAN_CLIENT_ID,
  };
  const accessToken = usableGuangYaPanToken(values.accessToken);
  const refreshToken = usableGuangYaPanToken(values.refreshToken);
  const rootFolderId = values.rootFolderId.trim();
  const tokenExpiresAt = values.tokenExpiresAt.trim();
  if (accessToken) payload.access_token = accessToken;
  if (refreshToken) payload.refresh_token = refreshToken;
  if (tokenExpiresAt) payload.token_expires_at = tokenExpiresAt;
  if (rootFolderId) payload.root_folder_id = rootFolderId;
  return payload;
}
