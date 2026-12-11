import type { RemoteItem } from '../../lib/api';

export type BoxAuthMode = 'jwt' | 'token';
export type AzureBlobAuthMode = 'key' | 'sas' | 'connection_string' | 'entra' | 'msi';

export interface BoxAuthState {
  authMode: BoxAuthMode;
  rootFolderId: string;
  boxSubType: 'user' | 'enterprise';
  impersonate: string;
  configCredentials: string;
  hasConfigCredentials: boolean;
  token: string;
  hasToken: boolean;
  clientId: string;
  clientSecret: string;
  hasClientSecret: boolean;
  ownedBy: string;
  uploadCutoff: string;
  commitRetries: string;
  listChunk: string;
}

export interface AzureBlobAuthState {
  authMode: AzureBlobAuthMode;
  container: string;
  account: string;
  key: string;
  hasKey: boolean;
  sasUrl: string;
  hasSasUrl: boolean;
  connectionString: string;
  hasConnectionString: boolean;
  tenant: string;
  clientId: string;
  clientSecret: string;
  hasClientSecret: boolean;
  useMsi: boolean;
  msiClientId: string;
  msiMiResId: string;
  endpoint: string;
  chunkSize: string;
  uploadConcurrency: string;
  directoryMarkers: boolean;
  copyCutoff: string;
  copyConcurrency: string;
}

export interface SeafileAuthState {
  url: string;
  user: string;
  password: string;
  otp: string;
  authToken: string;
  hasAuthToken: boolean;
  library: string;
  libraryKey: string;
  hasLibraryKey: boolean;
  createLibrary: boolean;
  insecureSkipVerify: boolean;
  requires2FA: boolean;
}

export interface RcloneStorageAuthState {
  box: BoxAuthState;
  azureBlob: AzureBlobAuthState;
  seafile: SeafileAuthState;
}

export function defaultRcloneStorageAuthState(): RcloneStorageAuthState {
  return {
    box: {
      authMode: 'jwt',
      rootFolderId: '0',
      boxSubType: 'user',
      impersonate: '',
      configCredentials: '',
      hasConfigCredentials: false,
      token: '',
      hasToken: false,
      clientId: '',
      clientSecret: '',
      hasClientSecret: false,
      ownedBy: '',
      uploadCutoff: '50Mi',
      commitRetries: '100',
      listChunk: '1000',
    },
    azureBlob: {
      authMode: 'key',
      container: '',
      account: '',
      key: '',
      hasKey: false,
      sasUrl: '',
      hasSasUrl: false,
      connectionString: '',
      hasConnectionString: false,
      tenant: '',
      clientId: '',
      clientSecret: '',
      hasClientSecret: false,
      useMsi: false,
      msiClientId: '',
      msiMiResId: '',
      endpoint: '',
      chunkSize: '4Mi',
      uploadConcurrency: '16',
      directoryMarkers: true,
      copyCutoff: '8Mi',
      copyConcurrency: '64',
    },
    seafile: {
      url: '',
      user: '',
      password: '',
      otp: '',
      authToken: '',
      hasAuthToken: false,
      library: '',
      libraryKey: '',
      hasLibraryKey: false,
      createLibrary: false,
      insecureSkipVerify: false,
      requires2FA: false,
    },
  };
}

function isMasked(value: string | undefined): boolean {
  const trimmed = (value ?? '').trim();
  return !trimmed || /^\*+$/.test(trimmed) || trimmed === '[REDACTED]';
}

function extractTokenJson(raw: string): string | null {
  const trimmed = raw.trim();
  if (!trimmed) return null;
  const start = trimmed.indexOf('{');
  const end = trimmed.lastIndexOf('}');
  if (start < 0 || end <= start) return null;
  try {
    const parsed = JSON.parse(trimmed.slice(start, end + 1));
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return null;
    if (!parsed.access_token && !parsed.refresh_token) return null;
    return JSON.stringify(parsed);
  } catch {
    return null;
  }
}

function extractJsonObject(raw: string): string | null {
  const trimmed = raw.trim();
  if (!trimmed) return null;
  const start = trimmed.indexOf('{');
  const end = trimmed.lastIndexOf('}');
  if (start < 0 || end <= start) return null;
  try {
    const parsed = JSON.parse(trimmed.slice(start, end + 1));
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return null;
    return JSON.stringify(parsed);
  } catch {
    return null;
  }
}

function validateAzureContainer(container: string): string | null {
  if (!/^[a-z0-9](?:[a-z0-9-]{1,61})[a-z0-9]$/.test(container)) {
    return 'Azure 容器名称必须为 3–63 位小写字母、数字或连字符，且以字母/数字开头和结尾';
  }
  if (container.includes('--')) {
    return 'Azure 容器名称不能包含连续连字符';
  }
  return null;
}

export function rcloneStorageAuthStateFromRemote(rm: RemoteItem): RcloneStorageAuthState {
  const base = defaultRcloneStorageAuthState();
  const cfg = rm.config ?? {};
  if (rm.driver === 'box') {
    const mode: BoxAuthMode =
      cfg.auth_mode === 'token' || (!cfg.config_credentials && cfg.token) ? 'token' : 'jwt';
    return {
      ...base,
      box: {
        ...base.box,
        authMode: mode,
        rootFolderId: cfg.root_folder_id || '0',
        boxSubType: cfg.box_sub_type === 'enterprise' ? 'enterprise' : 'user',
        impersonate: cfg.impersonate || '',
        hasConfigCredentials: Boolean(cfg.config_credentials),
        token: '',
        hasToken: Boolean(cfg.token),
        clientId: isMasked(cfg.client_id) ? '' : cfg.client_id || '',
        clientSecret: '',
        hasClientSecret: Boolean(cfg.client_secret),
        ownedBy: cfg.owned_by || '',
        uploadCutoff: cfg.upload_cutoff || '50Mi',
        commitRetries: cfg.commit_retries || '100',
        listChunk: cfg.list_chunk || '1000',
      },
    };
  }
  if (rm.driver === 'azureblob') {
    const rawMode = (cfg.auth_mode || '').trim();
    const mode: AzureBlobAuthMode =
      rawMode === 'sas' ||
      rawMode === 'connection_string' ||
      rawMode === 'entra' ||
      rawMode === 'msi' ||
      rawMode === 'key'
        ? rawMode
        : cfg.connection_string
          ? 'connection_string'
          : cfg.sas_url
            ? 'sas'
            : cfg.use_msi === 'true'
              ? 'msi'
              : cfg.tenant && cfg.client_id
                ? 'entra'
                : 'key';
    return {
      ...base,
      azureBlob: {
        ...base.azureBlob,
        authMode: mode,
        container: cfg.container || '',
        account: cfg.account || '',
        key: '',
        hasKey: Boolean(cfg.key),
        sasUrl: '',
        hasSasUrl: Boolean(cfg.sas_url),
        connectionString: '',
        hasConnectionString: Boolean(cfg.connection_string),
        tenant: cfg.tenant || '',
        clientId: cfg.client_id || '',
        clientSecret: '',
        hasClientSecret: Boolean(cfg.client_secret),
        useMsi: cfg.use_msi === 'true',
        msiClientId: cfg.msi_client_id || '',
        msiMiResId: cfg.msi_mi_res_id || '',
        endpoint: cfg.endpoint || '',
        chunkSize: cfg.chunk_size || '4Mi',
        uploadConcurrency: cfg.upload_concurrency || '16',
        directoryMarkers: cfg.directory_markers !== 'false',
        copyCutoff: cfg.copy_cutoff || '8Mi',
        copyConcurrency: cfg.copy_concurrency || '64',
      },
    };
  }
  if (rm.driver === 'seafile') {
    return {
      ...base,
      seafile: {
        ...base.seafile,
        url: cfg.url || '',
        user: cfg.user || '',
        authToken: '',
        hasAuthToken: Boolean(cfg.auth_token),
        library: cfg.library || '',
        libraryKey: '',
        hasLibraryKey: Boolean(cfg.library_key),
        createLibrary: cfg.create_library === 'true',
        insecureSkipVerify: cfg.insecure_skip_verify === 'true',
      },
    };
  }
  return base;
}

export function buildBoxConfig(
  state: BoxAuthState,
  isEdit: boolean,
  existingConfig: Record<string, string> = {},
): { config: Record<string, string> } | { error: string } {
  const existingMode = existingConfig.auth_mode === 'token' || (!existingConfig.config_credentials && existingConfig.token)
    ? 'token'
    : existingConfig.auth_mode === 'jwt' || existingConfig.config_credentials
      ? 'jwt'
      : '';
  const modeChanged = isEdit && Boolean(existingMode) && existingMode !== state.authMode;
  const rootFolderId = state.rootFolderId.trim() || '0';
  if (!/^\d+$/.test(rootFolderId)) {
    return { error: 'Box 根目录 ID 必须是非负整数（默认 0）' };
  }
  const config: Record<string, string> = {
    auth_mode: state.authMode,
    root_folder_id: rootFolderId,
    box_sub_type: state.boxSubType,
  };
  const setOptional = (key: string, value: string) => {
    const trimmed = value.trim();
    if (isEdit || trimmed) config[key] = trimmed;
  };
  setOptional('impersonate', state.impersonate);
  setOptional('owned_by', state.ownedBy);
  setOptional('upload_cutoff', state.uploadCutoff);
  setOptional('commit_retries', state.commitRetries);
  setOptional('list_chunk', state.listChunk);

  if (state.authMode === 'jwt') {
    const credentials = extractJsonObject(state.configCredentials);
    if (credentials) {
      config.config_credentials = credentials;
    } else if (!isEdit || !existingConfig.config_credentials) {
      return { error: '请粘贴 Box App config.json 内容（JWT 服务账号）' };
    } else if (modeChanged) {
      return { error: '切换 Box 授权方式后，请重新粘贴 JWT config.json' };
    }
  } else {
    const token = extractTokenJson(state.token);
    if (token) {
      config.token = token;
    } else if (!isEdit || !existingConfig.token) {
      return { error: '请粘贴包含 access_token 或 refresh_token 的 Box Token JSON' };
    } else if (modeChanged) {
      return { error: '切换 Box 授权方式后，请重新粘贴 OAuth Token' };
    }
    if (state.clientId.trim()) config.client_id = state.clientId.trim();
    if (state.clientSecret) config.client_secret = state.clientSecret;
  }
  return { config };
}

export function buildAzureBlobConfig(
  state: AzureBlobAuthState,
  isEdit: boolean,
  existingConfig: Record<string, string> = {},
): { config: Record<string, string> } | { error: string } {
  const container = state.container.trim();
  const containerError = validateAzureContainer(container);
  if (containerError) return { error: containerError };
  const config: Record<string, string> = {
    auth_mode: state.authMode,
    container,
    chunk_size: state.chunkSize.trim() || '4Mi',
    upload_concurrency: state.uploadConcurrency.trim() || '16',
    directory_markers: state.directoryMarkers ? 'true' : 'false',
  };
  if (isEdit || state.endpoint.trim()) config.endpoint = state.endpoint.trim();
  if (isEdit || state.copyCutoff.trim()) config.copy_cutoff = state.copyCutoff.trim();
  if (isEdit || state.copyConcurrency.trim()) config.copy_concurrency = state.copyConcurrency.trim();

  const hasExisting = (key: string) => Boolean(existingConfig[key]);
  switch (state.authMode) {
    case 'key':
      if (!state.account.trim()) return { error: '请填写 Azure Storage Account' };
      config.account = state.account.trim();
      if (state.key) config.key = state.key;
      else if (!isEdit || !hasExisting('key')) return { error: '请填写 Azure Storage Account Key' };
      break;
    case 'sas':
      if (state.sasUrl.trim()) config.sas_url = state.sasUrl.trim();
      else if (!isEdit || !hasExisting('sas_url')) return { error: '请填写容器级或账户级 SAS URL' };
      break;
    case 'connection_string':
      if (state.connectionString.trim()) config.connection_string = state.connectionString.trim();
      else if (!isEdit || !hasExisting('connection_string')) {
        return { error: '请填写 Azure Storage Connection String' };
      }
      break;
    case 'entra':
      if (!state.account.trim() || !state.tenant.trim() || !state.clientId.trim()) {
        return { error: 'Entra 模式需要 Account、Tenant ID 和 Client ID' };
      }
      config.account = state.account.trim();
      config.tenant = state.tenant.trim();
      config.client_id = state.clientId.trim();
      if (state.clientSecret) config.client_secret = state.clientSecret;
      else if (!isEdit || !hasExisting('client_secret')) {
        return { error: '请填写 Entra Client Secret' };
      }
      break;
    case 'msi':
      if (!state.account.trim()) return { error: 'MSI 模式需要 Azure Storage Account' };
      config.account = state.account.trim();
      config.use_msi = 'true';
      if (state.msiClientId.trim()) config.msi_client_id = state.msiClientId.trim();
      if (state.msiMiResId.trim()) config.msi_mi_res_id = state.msiMiResId.trim();
      if (isEdit && !state.msiClientId.trim()) config.msi_client_id = '';
      if (isEdit && !state.msiMiResId.trim()) config.msi_mi_res_id = '';
      if (config.msi_client_id && config.msi_mi_res_id) {
        return { error: 'MSI Client ID 与 Resource ID 只能填写一个' };
      }
      break;
  }
  return { config };
}

export function buildSeafileConfig(
  state: SeafileAuthState,
  isEdit: boolean,
  existingConfig: Record<string, string> = {},
): { config: Record<string, string> } | { error: string } {
  const url = state.url.trim();
  if (!url) return { error: '请填写 Seafile 服务地址' };
  try {
    const parsed = new URL(url);
    if ((parsed.protocol !== 'http:' && parsed.protocol !== 'https:') || !parsed.hostname) {
      return { error: 'Seafile 服务地址必须是有效的 HTTP/HTTPS URL' };
    }
    if (parsed.username || parsed.password || parsed.search || parsed.hash) {
      return { error: 'Seafile 服务地址不能包含账号、查询参数或片段' };
    }
  } catch {
    return { error: 'Seafile 服务地址必须是有效的 HTTP/HTTPS URL' };
  }
  const user = state.user.trim();
  if (!user) return { error: '请填写 Seafile 用户名' };
  const token = state.authToken.trim();
  const urlChanged = Boolean(existingConfig.url) && url.replace(/\/+$/, '') !== (existingConfig.url || '').replace(/\/+$/, '');
  const userChanged = Boolean(existingConfig.user) && user !== existingConfig.user;
  if (token) {
    // keep
  } else if (!isEdit || !existingConfig.auth_token) {
    return { error: '请先通过「获取 Auth Token」完成 Seafile 认证' };
  } else if (urlChanged || userChanged) {
    return { error: '修改 Seafile 地址或账号后，请重新获取 Auth Token' };
  }
  const library = state.library.trim();
  const libraryKey = state.libraryKey;
  if (libraryKey && !library) return { error: '加密资料库必须同时填写资料库名称' };

  const config: Record<string, string> = {
    url,
    user,
    library,
    create_library: state.createLibrary ? 'true' : 'false',
    insecure_skip_verify: state.insecureSkipVerify ? 'true' : 'false',
  };
  if (token) config.auth_token = token;
  if (libraryKey) config.library_key = libraryKey;
  return { config };
}
