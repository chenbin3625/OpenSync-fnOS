import type { DriverKey, SyncModeKey } from './format';

export interface ApiError {
  code: string;
  message: string;
}

interface ApiEnvelope<T> {
  data?: T;
  error?: ApiError;
}

const GATEWAY_PREFIX = '/app/opensync';

/**
 * Resolves the active base path so API & WebSocket calls work seamlessly
 * under fnOS gateway (/app/opensync or /app/opensync/) and local dev (/).
 */
function getGatewayBasePath(): string {
  const p = window.location.pathname;
  if (p === GATEWAY_PREFIX || p.startsWith(`${GATEWAY_PREFIX}/`)) {
    return `${GATEWAY_PREFIX}/`;
  }
  if (p.endsWith('/')) {
    return p;
  }
  const idx = p.lastIndexOf('/');
  if (idx <= 0) {
    return '/';
  }
  return p.slice(0, idx + 1);
}

export function apiUrl(path: string): string {
  const clean = path.replace(/^\/+/, '');
  return `${getGatewayBasePath()}${clean}`;
}

export function wsUrl(path: string): string {
  const proto = window.location.protocol === 'https:' ? 'wss:' : 'ws:';
  return `${proto}//${window.location.host}${apiUrl(path)}`;
}

function apiError(message: string, code?: string): Error {
  return Object.assign(new Error(message), { code });
}

function isHtmlResponse(resp: Response, text: string): boolean {
  const type = resp.headers.get('Content-Type') ?? '';
  return /\btext\/html\b/i.test(type) || /^\s*<(?:!doctype|html|head|body)\b/i.test(text);
}

function invalidResponseError(resp: Response, text: string): Error {
  if (isHtmlResponse(resp, text)) {
    return apiError(
      `服务器返回了网页而不是接口数据（HTTP ${resp.status}），可能登录已失效或请求被网关拦截，请刷新页面后重试`,
      'INVALID_RESPONSE',
    );
  }
  return apiError(`服务器响应无法识别（HTTP ${resp.status}），操作结果未知，请刷新页面确认`, 'INVALID_RESPONSE');
}

function parseEnvelope<T>(text: string): ApiEnvelope<T> | null {
  if (text.trim() === '') return null;
  let parsed: unknown;
  try {
    parsed = JSON.parse(text);
  } catch {
    return null;
  }
  if (parsed === null || typeof parsed !== 'object' || Array.isArray(parsed)) return null;
  return parsed as ApiEnvelope<T>;
}

/**
 * Calls an OpenSync API endpoint and unwraps its `{data}` / `{error}` envelope.
 * A body that is not a JSON envelope (e.g. a gateway login page served with 200)
 * is rejected instead of being reported as success. Only 204/205 may carry no body.
 */
export async function request<T>(path: string, init?: RequestInit, onErrorData?: (data: T) => void): Promise<T> {
  const headers = new Headers(init?.headers);
  if (
    init?.body !== undefined &&
    !headers.has('Content-Type') &&
    !(typeof FormData !== 'undefined' && init.body instanceof FormData) &&
    !(typeof Blob !== 'undefined' && init.body instanceof Blob) &&
    !(typeof URLSearchParams !== 'undefined' && init.body instanceof URLSearchParams)
  ) {
    headers.set('Content-Type', 'application/json');
  }
  const resp = await fetch(apiUrl(path), {
    ...init,
    headers,
  });
  const text = await resp.text().catch(() => '');
  init?.signal?.throwIfAborted();
  if (resp.ok && (resp.status === 204 || resp.status === 205)) {
    return undefined as T;
  }
  const body = parseEnvelope<T>(text);
  if (!body) {
    if (!resp.ok) throw apiError(`HTTP ${resp.status}`);
    throw invalidResponseError(resp, text);
  }
  if (!resp.ok || body.error) {
    if (body.data !== undefined) onErrorData?.(body.data);
    throw apiError(body.error?.message || `HTTP ${resp.status}`, body.error?.code);
  }
  if (!Object.prototype.hasOwnProperty.call(body, 'data')) {
    throw invalidResponseError(resp, text);
  }
  return body.data as T;
}

/**
 * Validates a file download response obtained with fetch. Rejects error statuses
 * (using the API error message when present) and bodies whose Content-Type is not
 * one of `acceptedTypes`, so an HTML login/error page is never saved as the file.
 */
export async function readDownloadResponse(resp: Response, acceptedTypes: string[]): Promise<Blob> {
  if (!resp.ok) {
    const text = await resp.text().catch(() => '');
    const body = parseEnvelope<unknown>(text);
    throw apiError(body?.error?.message || `HTTP ${resp.status}`, body?.error?.code);
  }
  const type = (resp.headers.get('Content-Type') ?? '').split(';')[0].trim().toLowerCase();
  if (!acceptedTypes.includes(type)) {
    const text = await resp.text().catch(() => '');
    throw invalidResponseError(resp, text);
  }
  return resp.blob();
}

export interface SystemInfo {
  version: string;
  github_repo?: string;
  commit: string;
  build_time: string;
  go_version: string;
  os: string;
  arch: string;
  dev_mode: boolean;
  uptime_sec: number;
  ws_clients: number;
  gateway: {
    user_id: string;
    username: string;
    is_admin: string;
  };
  fnos: {
    app_name: string;
    app_dest: string;
    pkg_var: string;
    pkg_etc: string;
    run_username: string;
    process_uid: number;
    process_gid: number;
    accessible_paths_raw: string;
    authorized_roots: string[];
    open_api_socket_exists: boolean;
    inotify: {
      supported: boolean;
      max_user_watches: number;
      max_user_instances: number;
    };
  };
  db: {
    path: string;
    journal_mode: string;
    schema_version: number;
    file_size_bytes: number;
    remotes_count: number;
    tasks_count: number;
    open_conflicts: number;
  };
  supported_drivers: string[];
}

export interface FolderEntry {
  name: string;
  path: string;
  display_path?: string;
  is_root: boolean;
  readable: boolean;
}

export interface BandwidthSchedule {
  enabled: boolean;
  start_hour: number;
  end_hour: number;
  up_kbps: number;
  down_kbps: number;
  time_zone?: string;
  grid?: boolean[][];
}

export interface AppSettings {
  proxy_url: string;
  bandwidth_up_kbps: number;
  bandwidth_down_kbps: number;
  bandwidth_schedule?: BandwidthSchedule;
  local_space_reserve_mib?: number;
  cloud_space_reserve_mib?: number;
  audit_read_budget_mib?: number;
  log_retention_days: number;
  log_retention_max_entries: number;
  trash_retention_days: number;
  full_rescan_interval_days: number;
  sync_folders_per_remote: number;
  transfer_memory_mb: number;
  remote_batch_size: number;
  audit_interval_days: number;
  hashless_audit_interval_days: number;
  hashless_audit_sample_percent: number;
  strict_hash_verification: boolean;
  enable_beta_bidi_sync: boolean;
  auto_check_updates?: boolean;
  /** 0 表示按目录规模自动 */
  watch_dirty_path_limit?: number;
  /** 0 表示按目录规模自动 */
  watch_dirty_dir_limit?: number;
  /** 0 表示默认 80% */
  watch_quota_percent?: number;
  /** Extra extensions per file category ID, lowercase without the leading dot. */
  category_extensions?: Record<string, string[]>;
}

export interface FileCategory {
  id: string;
  label: string;
  default_extensions: string[];
}

export interface ReleaseAsset {
  name: string;
  size: number;
  download_url: string;
  content_type?: string;
  recommended?: boolean;
}

export interface UpdateCheckResult {
  current_version: string;
  latest_version?: string;
  tag_name?: string;
  release_name?: string;
  release_notes?: string;
  release_url?: string;
  published_at?: string;
  has_update: boolean;
  checked_at?: number;
  os: string;
  arch: string;
  repo: string;
  recommended_asset?: ReleaseAsset;
  assets?: ReleaseAsset[];
  error?: string;
}

export interface ProxyTargetResult {
  remote_id?: string;
  name: string;
  driver?: string;
  url: string;
  proxy_source?: 'global' | 'remote_override' | 'direct' | string;
  effective_proxy?: string;
  reachable: boolean;
  status_code?: number;
  latency_ms: number;
  error?: string;
}

export interface RemoteItem {
  id: string;
  name: string;
  driver: DriverKey;
  config?: Record<string, string>;
  proxy_url: string;
  crypt_enabled: boolean;
  /** False when the cloud driver exposes no per-file content hash. */
  hash_available?: boolean;
  crypt_config?: Record<string, string>;
  rate_limit_qps: number;
	polling_interval_sec?: number;
  bandwidth_up_kbps?: number;
  bandwidth_down_kbps?: number;
  schedule_enabled?: boolean;
  schedule_grid?: boolean[][];
  status: string;
  last_error: string;
  created_at: number;
  updated_at: number;
}

export type CryptExportMode = 'remote' | 'local';

export interface CryptExportEntry {
  remote: string;
  local_path?: string;
  remote_path: string;
  compression_enabled: boolean;
  compression_mode?: string;
}

export interface CryptExportResult {
  mode: CryptExportMode;
  base_remote: string;
  entries: CryptExportEntry[];
  config: string;
}

export interface RemoteTestResult {
  ok: boolean;
  latency_ms: number;
  message?: string;
  account?: {
    nickname?: string;
    used_bytes?: number;
    total_bytes?: number;
  };
}

export interface RemoteBrowseEntry {
  name: string;
  rel_path: string;
  is_dir: boolean;
  size: number;
  mod_time: string;
}

export interface RemoteBrowseResult {
  path: string;
  entries: RemoteBrowseEntry[];
}

export interface ProviderCapabilities {
  has_file_id: boolean;
  supports_server_move: boolean;
  supports_delta: boolean;
  supports_set_mod_time: boolean;
  preferred_hash: string;
  case_insensitive: boolean;
  allows_duplicate_name: boolean;
  default_concurrency: number;
  default_qps: number;
  compression_enabled: boolean;
  supports_multipart_upload: boolean;
  supports_upload_resume: boolean;
}

/** One rendered capability row; the list is driven entirely by the backend. */
export interface CapabilityItem {
  key: string;
  label: string;
  supported: boolean;
  value: string;
  impact: string;
}

/** A task setting suggestion; field/value are present when it maps to a task field. */
export interface CapabilityRecommendation {
  key: string;
  title: string;
  detail: string;
  field?: string;
  value?: string | number | boolean;
}

export interface RemoteCapabilityReport {
  remote_id: string;
  driver: string;
  /** backend: read from the opened backend; driver_default: driver defaults (backend could not be opened). */
  source: 'backend' | 'driver_default';
  probe_error?: string;
  capabilities: ProviderCapabilities;
  polling_interval_sec: number;
  remote_detect_delay_sec: number;
  full_rescan_interval_sec: number;
  task_intervals: {
    task_id: string;
    local_path: string;
    mode: string;
    scan_interval_sec: number;
    delta_interval_sec: number;
  }[];
  items: CapabilityItem[];
  recommendations: CapabilityRecommendation[];
}

export interface DriverCapabilityReport {
  driver: string;
  source: 'driver_default';
  polling_interval_sec: number;
  full_rescan_interval_sec: number;
  items: CapabilityItem[];
}

export interface OneDriveDeviceStartResult {
  session_id: string;
  user_code: string;
  verification_uri: string;
  expires_in: number;
  interval: number;
  message?: string;
}

export interface OneDriveDevicePollResult {
  status: 'pending' | 'slow_down' | 'expired' | 'denied' | 'authorized';
  token_json?: string;
  expiry?: string;
  drive_id?: string;
  drive_type?: string;
  drive_name?: string;
  owner_name?: string;
  used_bytes?: number;
  total_bytes?: number;
  message?: string;
}

export interface OneDriveAuthStartResult {
  session_id: string;
  auth_url: string;
  state: string;
  redirect_uri: string;
}

export interface OneDriveAuthExchangeResult {
  token_json: string;
  expiry?: string;
  drive_id?: string;
  drive_type?: string;
  drive_name?: string;
  owner_name?: string;
  used_bytes?: number;
  total_bytes?: number;
}

export interface GDriveAuthStartResult {
  session_id: string;
  auth_url: string;
  state: string;
  redirect_uri: string;
}

export interface GDriveAuthExchangeResult {
  token_json: string;
  expiry?: string;
}

export interface ProviderOAuthStartResult {
  session_id: string;
  auth_url: string;
  state: string;
  redirect_uri: string;
}

export interface ProviderOAuthExchangeResult {
  token_json: string;
  expiry?: string;
  access_token?: string;
  refresh_token?: string;
  token_type?: string;
}

export interface ICloudDriveAuthOption {
  value: string;
  help?: string;
}

export interface ICloudDriveAuthStep {
  state?: string;
  prompt?: string;
  input_name?: string;
  options?: ICloudDriveAuthOption[];
  done: boolean;
  apple_id?: string;
  client_id?: string;
  region?: 'global' | 'china';
  trust_token?: string;
  cookies?: string;
}

export interface ICloudDriveAuthStartResult {
  session_id: string;
  step: ICloudDriveAuthStep;
}

export interface ICloudDriveAuthStepResult {
  step: ICloudDriveAuthStep;
}

export interface QuarkVerifyResult {
  valid: boolean;
  nickname: string;
  member_type: string;
  use_capacity: number;
  total_capacity: number;
  refreshed_cookie?: string;
}

export interface QuarkQRStartResult {
  session_id: string;
  qr_code_url: string;
  qr_code_image: string;
  expires_in: number;
}

export interface Cloud189VerifyPayload {
  username?: string;
  password?: string;
  validate_code?: string;
  sms_code?: string;
  access_token?: string;
  refresh_token?: string;
  session_key?: string;
  session_secret?: string;
  device_id?: string;
  user_finger?: string;
  type?: 'personal' | 'family';
  family_id?: string;
  root_folder_id?: string;
  proxy_url?: string;
}

export interface Cloud189VerifyResult {
  valid: boolean;
  account?: string;
  login_name?: string;
  type: string;
  family_id?: string;
  root_folder_id?: string;
  total_space: number;
  used_space: number;
  free_space: number;
  credentials?: Record<string, string>;
}

export interface Cloud139QRStartResult {
  session_id: string;
  qr_code_url: string;
  qr_code_image: string;
  expires_in: number;
}

export interface Cloud139QRPollResult {
  status: 'waiting' | 'scanned' | 'confirmed' | 'expired' | 'error';
  account?: string;
  authorization?: string;
  token_expires_at?: string;
  message?: string;
}

export interface Cloud139VerifyPayload {
  authorization: string;
  root_folder_id?: string;
  client_type?: 'pc' | 'web';
  remove_way?: 'trash' | 'delete';
  proxy_url?: string;
}

export interface Cloud139VerifyResult {
  valid: boolean;
  account?: string;
  personal_host?: string;
  root_folder_id?: string;
  total_space: number;
  used_space: number;
  free_space: number;
  authorization?: string;
  token_expires_at?: string;
}

export interface Pan115QRStartResult {
  session_id: string;
  qr_code_url: string;
  qr_code_image: string;
  expires_in: number;
}

export interface Pan115QRPollResult {
  status: 'waiting' | 'scanned' | 'confirmed' | 'expired';
  access_token?: string;
  refresh_token?: string;
  token_expires_at?: string;
  expires_in?: number;
  message?: string;
}

export interface Pan115VerifyPayload {
  login_mode?: 'open' | 'cookie';
  cookie?: string;
  client_id?: string;
  client_secret?: string;
  access_token?: string;
  refresh_token?: string;
  token_expires_at?: string;
  root_folder_id?: string;
  proxy_url?: string;
}

export interface Pan115VerifyResult {
  valid: boolean;
  user_id: number;
  user_name: string;
  vip_level?: string;
  total_space: number;
  used_space: number;
  remain_space: number;
  access_token?: string;
  refresh_token?: string;
  token_expires_at?: string;
}

export interface AliyunDriveVerifyPayload {
  drive_type?: 'resource' | 'backup' | 'default';
  drive_id?: string;
  client_id?: string;
  client_secret?: string;
  refresh_token?: string;
  access_token?: string;
  api_url_address?: string;
  root_folder_id?: string;
  remove_way?: 'trash' | 'delete';
  proxy_url?: string;
}

export interface AliyunDriveVerifyResult {
  valid: boolean;
  user_id?: string;
  user_name?: string;
  nick_name?: string;
  drive_type?: string;
  drive_id?: string;
  default_drive_id?: string;
  resource_drive_id?: string;
  backup_drive_id?: string;
  credentials?: Record<string, string>;
}

export interface BaiduPanVerifyPayload {
  client_id?: string;
  client_secret?: string;
  refresh_token?: string;
  access_token?: string;
  api_url_address?: string;
  root_path?: string;
  download_api?: 'official' | 'crack';
  proxy_url?: string;
}

export interface BaiduPanVerifyResult {
  valid: boolean;
  uk: number;
  baidu_name: string;
  netdisk_name: string;
  vip_type: number;
  root_path: string;
  access_token?: string;
  refresh_token?: string;
  token_expires_at?: string;
}

export interface QuarkQRPollResult {
  status: 'waiting' | 'confirmed' | 'expired';
  cookie?: string;
  nickname?: string;
  message?: string;
}

export interface Pan123VerifyPayload {
  protocol: 'open_api' | 'web';
  client_id?: string;
  client_secret?: string;
  access_token?: string;
  token_expires_at?: string;
  web_user?: string;
  web_password?: string;
  root_folder_id?: string;
  use_direct_link?: boolean;
  direct_link_key?: string;
  direct_link_ttl?: number;
  proxy_url?: string;
}

export interface Pan123VerifyResult {
  valid: boolean;
  uid: number;
  nickname: string;
  used_bytes: number;
  total_bytes: number;
  free_bytes: number;
  access_token?: string;
  token_expires_at?: string;
}

export interface SFTPHostKeyResult {
  host: string;
  port: string;
  addr: string;
  known_host_line: string;
  host_key: string;
  key_type: string;
  fingerprint_sha256: string;
}

export interface S3VerifyPayload {
  provider?: string;
  endpoint?: string;
  region?: string;
  bucket: string;
  access_key_id: string;
  secret_access_key: string;
  session_token?: string;
  user_agent_suffix?: string;
  force_path_style?: string;
  list_version?: string;
  disable_http2?: boolean;
  insecure_skip_verify?: boolean;
  proxy_url?: string;
}

export interface S3VerifyResult {
  valid: boolean;
  bucket: string;
  endpoint: string;
  region: string;
  provider?: string;
  list_version?: string;
  disable_http2?: boolean;
}

export interface RcloneStorageVerifyPayload {
  config: Record<string, string>;
  proxy_url?: string;
}

export interface BoxVerifyResult {
  valid: boolean;
  auth_mode?: string;
  root_folder_id?: string;
  token?: string;
}

export interface AzureBlobVerifyResult {
  valid: boolean;
  container?: string;
  endpoint?: string;
}

export interface SeafileVerifyResult {
  valid: boolean;
  url?: string;
  library?: string;
}

export interface SeafileAuthTokenPayload {
  url: string;
  user: string;
  pass: string;
  otp?: string;
  proxy_url?: string;
  insecure_skip_verify?: boolean;
}

export interface SeafileAuthTokenResult {
  valid: boolean;
  requires_2fa?: boolean;
  auth_token?: string;
  url?: string;
  message?: string;
}

export interface WPSVerifyPayload {
  cookie: string;
  mode?: string;
  user_agent?: string;
  proxy_url?: string;
}

export interface WPSVerifyResult {
  valid: boolean;
  mode?: string;
  personal?: boolean;
  company_id?: number;
  user_id?: number;
  is_company_account?: boolean;
  is_plus?: boolean;
  groups?: Array<{ id: string; name: string }>;
}

export interface XunleiVerifyPayload {
  access_token?: string;
  refresh_token?: string;
  token_expires_at?: string;
  client_id?: string;
  client_secret?: string;
  client_version?: string;
  package_name?: string;
  device_id?: string;
  user_id?: string;
  captcha_token?: string;
  root_folder_id?: string;
  space?: string;
  api_base_url?: string;
  auth_base_url?: string;
  upload_concurrency?: string;
  proxy_url?: string;
}

export interface XunleiVerifyResult {
  valid: boolean;
  access_token?: string;
  refresh_token?: string;
  token_expires_at?: string;
  device_id?: string;
  user_id?: string;
  captcha_token?: string;
  captcha_token_expires_at?: string;
}

export interface GuangYaPanVerifyPayload {
  access_token?: string;
  refresh_token?: string;
  token_expires_at?: string;
  client_id?: string;
  root_folder_id?: string;
  proxy_url?: string;
}

export interface GuangYaPanVerifyResult {
  valid: boolean;
  sub?: string;
  name?: string;
  nickname?: string;
  access_token?: string;
  refresh_token?: string;
  token_expires_at?: string;
  used_bytes?: number;
  total_bytes?: number;
}

export interface GuangYaPanQRStartResult {
  session_id: string;
  qr_code_url: string;
  qr_code_image: string;
  expires_in: number;
}

export interface GuangYaPanQRPollResult {
  status: 'waiting' | 'confirmed' | 'expired' | 'denied';
  access_token?: string;
  refresh_token?: string;
  token_expires_at?: string;
  sub?: string;
  message?: string;
}

export interface PikPakVerifyPayload {
  username?: string;
  password?: string;
  refresh_token?: string;
  access_token?: string;
  token_expires_at?: string;
  device_id?: string;
  captcha_token?: string;
  platform?: string;
  root_folder_id?: string;
  upload_concurrency?: string;
  proxy_url?: string;
}

export interface PikPakVerifyResult {
  valid: boolean;
  user_id?: string;
  access_token?: string;
  refresh_token?: string;
  device_id?: string;
  root_folder_id?: string;
  platform?: string;
  token_expires_at?: string;
}

export interface MirrorPlanPreview {
  added_files: number;
  overwritten_files: number;
  deleted_files: number;
  deleted_dirs: number;
  deleted_bytes: number;
  deletions: { path: string; is_directory: boolean }[];
}

export interface SyncTaskItem {
  id: string;
  remote_id: string;
  local_path: string;
  remote_path: string;
  priority?: 'high' | 'medium' | 'low';
  sort_order?: number;
  mode: SyncModeKey;
  conflict_policy: string;
  delete_policy: string;
  ignore_rules: string[];
  /** File categories excluded by extension, compiled to ignore rules on the server. */
  excluded_categories?: string[];
  watch_enabled: boolean;
  scan_interval_sec: number;
  delta_interval_sec: number;
  full_scan_interval_sec?: number;
  concurrency: number;
  bandwidth_up_kbps: number;
  bandwidth_down_kbps: number;
  compression_enabled?: boolean;
  compression_mode?: 'gzip' | 'zstd' | '';
  compression_level?: number;
  normalize_nfc?: boolean;
  /** Imported from a config backup; the first sync full-scans and any deletion needs confirmation. */
  restore_pending?: boolean;
  mass_delete_threshold?: number;
  mass_delete_min_count?: number;
  dir_delete_min_count?: number;
  /** Master switch: disables every deletion/overwrite confirmation guard for this task. */
  delete_guard_disabled?: boolean;
  min_file_size_bytes?: number;
  max_file_size_bytes?: number;
  enabled: boolean;
  start_warning?: string;
  status: string;
  last_error: string;
  delete_plan_id?: string;
  mirror_plan?: MirrorPlanPreview;
  audit_running?: boolean;
  last_local_scan?: LocalScanInfo;
  last_sync_at: number;
  created_at: number;
}

export interface PathPrecheckIssue {
  rel_path: string;
  component?: string;
  kind?: string;
  reason: string;
}

export interface PathPrecheckReport {
  applicable: boolean;
  driver: string;
  driver_name: string;
  rules_source: string;
  driver_case_insensitive: boolean;
  checked_paths: number;
  incompatible_count: number;
  items: PathPrecheckIssue[];
  unreadable_count?: number;
  remote_path_issues?: {
    candidate_path: string;
    existing_task_id: string;
    existing_path: string;
    existing_mode: SyncModeKey;
    severity: 'blocked' | 'warning';
    suggestion: string;
  }[];
}

export interface TaskFilterOptions {
  ignore_rules?: string[];
  excluded_categories?: string[];
  min_file_size_bytes?: number;
  max_file_size_bytes?: number;
  normalize_nfc?: boolean;
}

export interface FilterPreviewResult {
  path: string;
  excluded: boolean;
  reason: string;
  rule?: string;
  rule_source?: string;
  rule_order?: number;
  matched_path?: string;
}

export type LocalScanType = 'incremental' | 'partial' | 'full';

export interface LocalScanInfo {
  run_id: string;
  type: LocalScanType;
  reason: string;
  scanned_at: number;
}

export interface ConfigImportRemotePlan {
  source_id: string;
  name: string;
  original_name: string;
  driver: string;
  renamed: boolean;
  crypt_enabled: boolean;
  id?: string;
}

export type ConfigImportTaskStatus =
  | 'ready'
  | 'conflict'
  | 'missing_path'
  | 'invalid'
  | 'skipped';

export interface ConfigImportTaskPlan {
  source_id: string;
  remote_source_id: string;
  remote_name: string;
  original_local_path: string;
  local_path: string;
  remote_path: string;
  mode: SyncTaskItem['mode'];
  status: ConfigImportTaskStatus;
  message?: string;
  id?: string;
}

export interface ConfigImportPlan {
  app_version: string;
  exported_at: number;
  remotes: ConfigImportRemotePlan[];
  tasks: ConfigImportTaskPlan[];
  has_settings: boolean;
  settings_imported: boolean;
  has_notifications?: boolean;
  notification_channel_count?: number;
  notifications_imported?: boolean;
}

export interface ConfigImportPayload {
  backup: string;
  passphrase: string;
  remote_ids?: string[];
  task_ids?: string[];
  local_path_overrides?: Record<string, string>;
  import_settings?: boolean;
  import_notifications?: boolean;
}

export type AuditItemStatus = 'match' | 'mismatch' | 'unverifiable' | 'skipped' | 'error';

export interface AuditRunItem {
  id: string;
  task_id: string;
  trigger_type: string;
  status: string;
  total_files: number;
  processed_files: number;
  matched_files: number;
  mismatch_files: number;
  unverifiable_files: number;
  skipped_files: number;
  error_files: number;
  local_hash_algo: string;
  audit_mode: 'full' | 'hashless_sample' | string;
  sample_percent: number;
  candidate_files: number;
  conflict_files: number;
  read_budget_bytes?: number;
  read_bytes?: number;
  budget_skipped_files?: number;
  incomplete?: boolean;
  error_summary: string;
  started_at: number;
  finished_at: number;
}

export interface AuditFileItem {
  id: number;
  run_id: string;
  task_id: string;
  rel_path: string;
  status: AuditItemStatus;
  reason: string;
  size: number;
  local_hash_algo: string;
  local_hash: string;
  baseline_local_hash_algo: string;
  baseline_local_hash: string;
  remote_hash_algo: string;
  remote_hash: string;
  baseline_remote_hash_algo: string;
  baseline_remote_hash: string;
  remote_etag: string;
  baseline_remote_etag: string;
  created_at: number;
}

export interface AuditItemPage {
  items: AuditFileItem[];
  total: number;
  limit: number;
  offset: number;
}

export interface SyncRunItem {
  id: string;
  task_id: string;
  trigger_type: string;
  status: string;
  files_scanned: number;
  uploaded_cnt: number;
  downloaded_cnt: number;
  moved_cnt: number;
  deleted_cnt: number;
  conflict_cnt: number;
  failed_cnt: number;
  bytes_up: number;
  bytes_down: number;
  error_summary: string;
  started_at: number;
  finished_at: number;
  local_scan_type?: LocalScanType | '';
  local_scan_reason?: string;
}

export interface SyncActionItem {
  id: number;
  run_id: string;
  task_id: string;
  phase: number;
  action_type: string;
  rel_path: string;
  target_path: string;
  entry_type: string;
  size: number;
  state: string;
  retry_count: number;
  next_retry_at?: number;
  error_msg: string;
  created_at: number;
  updated_at: number;
}

export interface ConflictItem {
  id: string;
  task_id: string;
  run_id?: string;
  rel_path: string;
  conflict_type: string;
  resolution_applied: string;
  conflict_copy_path: string;
  local_meta_json?: string;
  remote_meta_json?: string;
  status: string;
  created_at: number;
  resolved_at?: number;
  reason?: string;
  suggestion?: string;
}

export interface TodayStats {
  uploaded_cnt: number;
  downloaded_cnt: number;
  failed_cnt: number;
  bytes_up: number;
  bytes_down: number;
}

export interface MemoryBudgetStats {
  limit_bytes: number;
  used_bytes: number;
  peak_bytes: number;
  cached_bytes: number;
  waiting_requests: number;
  waiting_bytes: number;
  total_waits: number;
}

export interface SystemStats {
  today: TodayStats;
  today_by_remote?: Record<string, TodayStats>;
  open_conflicts_by_remote?: Record<string, number>;
  watch_used: number;
  watch_limit: number;
  memory_budget?: MemoryBudgetStats;
  remotes_summary: {
    total: number;
    ready: number;
    auth_expired: number;
    error: number;
  };
}

export interface CleanupResult {
  logs_deleted: number;
  runs_deleted: number;
  trash_dirs_deleted: number;
}

export interface LogSearchResult {
  items: TransferLogItem[];
  total: number;
  has_more: boolean;
  next_before_id: number;
}

interface HistoryScope {
  remote_id?: string;
  task_id?: string;
}

interface TransferLogFilters extends HistoryScope {
  action_type?: string;
  status?: string;
  q?: string;
}

export type ClearHistoryRequest =
  | (TransferLogFilters & { kind: 'logs' })
  | (HistoryScope & { kind: 'runs' });

export type ConflictResolveAction = 'acknowledge' | 'delete_copy' | 'keep_local' | 'keep_remote';

export interface TransferLogItem {
  id: number;
  task_id: string;
  action_type: string;
  rel_path: string;
  bytes: number;
  duration_ms: number;
  status: string;
  error_msg: string;
  created_at: number;
}

export interface ActiveTransfer {
  task_id: string;
  rel_path: string;
  direction: 'upload' | 'download';
  bytes_done: number;
  bytes_total: number;
  speed_bps: number;
  eta_sec: number;
}

export interface TaskTransferProgress {
  task_id: string;
  direction: 'upload' | 'download';
  files_done: number;
  files_total: number;
  bytes_done: number;
  bytes_total: number;
}

export interface TaskScanProgress {
  task_id: string;
  phase: string;
  message?: string;
  pages?: number;
  dirs?: number;
  items?: number;
  updated_at?: number;
}

export interface TransferSnapshot {
  upload_bps: number;
  download_bps: number;
  transfers: ActiveTransfer[];
  task_progress: TaskTransferProgress[];
  scan_progress?: TaskScanProgress[];
}

export type AbortSignalArg = AbortSignal | { signal?: AbortSignal };

export function unwrapSignal(arg?: AbortSignalArg): AbortSignal | undefined {
  if (!arg) return undefined;
  if (typeof AbortSignal !== 'undefined' && arg instanceof AbortSignal) {
    return arg;
  }
  return 'aborted' in arg ? (arg as AbortSignal) : arg.signal;
}

export const api = {
  getSystemInfo: (signal?: AbortSignalArg) =>
    request<SystemInfo>('api/v1/system/info', { signal: unwrapSignal(signal) }),
  listFolders: (path = '', signal?: AbortSignal) =>
    request<{ path: string; entries: FolderEntry[] }>(
      `api/v1/system/folders${path ? `?path=${encodeURIComponent(path)}` : ''}`,
      { signal },
    ),
  getSettings: () => request<AppSettings>('api/v1/system/settings'),
  listFileCategories: () => request<FileCategory[]>('api/v1/system/file-categories'),
  saveSettings: (settings: AppSettings) =>
    request<AppSettings>('api/v1/system/settings', {
      method: 'PUT',
      body: JSON.stringify(settings),
    }),
  testProxy: (proxyUrl: string, signal?: AbortSignal) =>
    request<{ proxy_url: string; results: ProxyTargetResult[] }>('api/v1/system/proxy/test', {
      method: 'POST',
      body: JSON.stringify({ proxy_url: proxyUrl }),
      signal,
    }),

  // Remotes
  listRemotes: (signal?: AbortSignalArg) =>
    request<RemoteItem[]>('api/v1/remotes', { signal: unwrapSignal(signal) }),
  createRemote: (payload: Partial<RemoteItem>) =>
    request<RemoteItem>('api/v1/remotes', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  updateRemote: (id: string, payload: Partial<RemoteItem> & { preserve_sync_history?: boolean }) =>
    request<RemoteItem>(`api/v1/remotes/${encodeURIComponent(id)}`, {
      method: 'PUT',
      body: JSON.stringify(payload),
    }),
  deleteRemote: (id: string, cascade = false) =>
    request<{ deleted: string }>(
      `api/v1/remotes/${encodeURIComponent(id)}${cascade ? '?cascade=true' : ''}`,
      {
        method: 'DELETE',
      },
    ),
  pauseRemote: (id: string) =>
    request<{ remote_id: string; affected: number }>(`api/v1/remotes/${encodeURIComponent(id)}/pause`, {
      method: 'POST',
    }),
  resumeRemote: (id: string) =>
    request<{ remote_id: string; affected: number }>(`api/v1/remotes/${encodeURIComponent(id)}/resume`, {
      method: 'POST',
    }),
  runRemote: (id: string) =>
    request<{ remote_id: string; triggered: number }>(`api/v1/remotes/${encodeURIComponent(id)}/run`, {
      method: 'POST',
    }),
  testRemote: (id: string, signal?: AbortSignal) =>
    request<RemoteTestResult>(`api/v1/remotes/${encodeURIComponent(id)}/test`, {
      method: 'POST',
      signal,
    }),
  exportRemoteCrypt: (id: string, payload: { admin_password: string; mode: CryptExportMode }) =>
    request<CryptExportResult>(`api/v1/remotes/${encodeURIComponent(id)}/crypt-export`, {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  getRemoteCapabilities: (
    id: string,
    optsOrSignal?: AbortSignal | { quota?: boolean; signal?: AbortSignal },
  ) => {
    const isSignal =
      optsOrSignal !== undefined &&
      (typeof AbortSignal !== 'undefined' && optsOrSignal instanceof AbortSignal
        ? true
        : 'aborted' in optsOrSignal);
    const opts = isSignal ? { signal: optsOrSignal as AbortSignal } : (optsOrSignal as { quota?: boolean; signal?: AbortSignal } | undefined);
    const qs = opts?.quota ? '?quota=true' : '';
    return request<RemoteCapabilityReport>(
      `api/v1/remotes/${encodeURIComponent(id)}/capabilities${qs}`,
      { signal: opts?.signal },
    );
  },
  getDriverCapabilities: (driver: DriverKey, signal?: AbortSignal) =>
    request<DriverCapabilityReport>(`api/v1/drivers/${encodeURIComponent(driver)}/capabilities`, { signal }),
  browseRemote: (id: string, path = '', signal?: AbortSignal) =>
    request<RemoteBrowseResult>(
      `api/v1/remotes/${encodeURIComponent(id)}/browse${path ? `?path=${encodeURIComponent(path)}` : ''}`,
      { signal },
    ),

  // Remote OAuth & Cookie Helpers
  startOneDriveDevice: (payload: {
    region: 'global' | 'cn';
    tenant_id?: string;
    client_id: string;
    drive_id?: string;
    proxy_url?: string;
  }) =>
    request<OneDriveDeviceStartResult>('api/v1/remotes/oauth/onedrive/device', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  pollOneDriveDevice: (sid: string) =>
    request<OneDriveDevicePollResult>(`api/v1/remotes/oauth/onedrive/device/${encodeURIComponent(sid)}`),
  startOneDriveAuth: (payload: {
    region: 'global' | 'cn';
    tenant_id?: string;
    client_id: string;
    client_secret?: string;
    drive_id?: string;
    redirect_uri?: string;
    proxy_url?: string;
  }) =>
    request<OneDriveAuthStartResult>('api/v1/remotes/oauth/onedrive/auth-url', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  exchangeOneDriveCode: (payload: { session_id: string; callback_input: string; proxy_url?: string }) =>
    request<OneDriveAuthExchangeResult>('api/v1/remotes/oauth/onedrive/exchange', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  startGDriveAuth: (payload: { client_id: string; client_secret: string; redirect_uri?: string }) =>
    request<GDriveAuthStartResult>('api/v1/remotes/oauth/gdrive/auth-url', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  exchangeGDriveCode: (payload: { session_id: string; callback_input: string; proxy_url?: string }) =>
    request<GDriveAuthExchangeResult>('api/v1/remotes/oauth/gdrive/exchange', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  startDropboxOAuth: (payload: {
    client_id: string;
    client_secret?: string;
    redirect_uri?: string;
    proxy_url?: string;
  }) =>
    request<ProviderOAuthStartResult>('api/v1/remotes/oauth/dropbox/auth-url', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  exchangeDropboxOAuth: (payload: {
    session_id: string;
    callback_input: string;
    proxy_url?: string;
  }) =>
    request<ProviderOAuthExchangeResult>('api/v1/remotes/oauth/dropbox/exchange', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  startHuaweiDriveOAuth: (payload: {
    client_id: string;
    client_secret: string;
    redirect_uri?: string;
    proxy_url?: string;
  }) =>
    request<ProviderOAuthStartResult>('api/v1/remotes/oauth/huaweidrive/auth-url', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  exchangeHuaweiDriveOAuth: (payload: {
    session_id: string;
    callback_input: string;
    proxy_url?: string;
  }) =>
    request<ProviderOAuthExchangeResult>('api/v1/remotes/oauth/huaweidrive/exchange', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  startAliyunDriveOAuth: (payload: {
    client_id: string;
    client_secret: string;
    redirect_uri?: string;
    proxy_url?: string;
  }) =>
    request<ProviderOAuthStartResult>('api/v1/remotes/oauth/aliyundrive/auth-url', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  exchangeAliyunDriveOAuth: (payload: {
    session_id: string;
    callback_input: string;
    proxy_url?: string;
  }) =>
    request<ProviderOAuthExchangeResult>('api/v1/remotes/oauth/aliyundrive/exchange', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  startBaiduPanOAuth: (payload: {
    client_id: string;
    client_secret: string;
    redirect_uri?: string;
    proxy_url?: string;
  }) =>
    request<ProviderOAuthStartResult>('api/v1/remotes/oauth/baidupan/auth-url', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  exchangeBaiduPanOAuth: (payload: {
    session_id: string;
    callback_input: string;
    proxy_url?: string;
  }) =>
    request<ProviderOAuthExchangeResult>('api/v1/remotes/oauth/baidupan/exchange', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  startICloudDriveAuth: (payload: {
    apple_id: string;
    password: string;
    client_id?: string;
    region: 'global' | 'china';
    proxy_url?: string;
    insecure_skip_verify?: boolean;
  }) =>
    request<ICloudDriveAuthStartResult>('api/v1/remotes/oauth/iclouddrive/start', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  stepICloudDriveAuth: (payload: { session_id: string; result: string }) =>
    request<ICloudDriveAuthStepResult>('api/v1/remotes/oauth/iclouddrive/step', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  verifyQuarkCookie: (payload: {
    cookie: string;
    provider?: 'quark' | 'uc';
    root_folder_id?: string;
    proxy_url?: string;
    rate_limit_qps?: number;
    base_url?: string;
    user_agent?: string;
    insecure_skip_verify?: boolean;
  }) =>
    request<QuarkVerifyResult>('api/v1/remotes/quark/verify', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  startQuarkQR: (payload?: { proxy_url?: string }) =>
    request<QuarkQRStartResult>('api/v1/remotes/quark/qr/start', {
      method: 'POST',
      body: JSON.stringify(payload ?? {}),
    }),
  pollQuarkQR: (sid: string) =>
    request<QuarkQRPollResult>(`api/v1/remotes/quark/qr/${encodeURIComponent(sid)}`),
  cancelQuarkQR: (sid: string) =>
    request<{ cancelled: string }>(`api/v1/remotes/quark/qr/${encodeURIComponent(sid)}`, {
      method: 'DELETE',
    }),
  verifyPan123: (payload: Pan123VerifyPayload) =>
    request<Pan123VerifyResult>('api/v1/remotes/pan123/verify', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  verifyCloud189: (payload: Cloud189VerifyPayload) =>
    request<Cloud189VerifyResult>('api/v1/remotes/cloud189/verify', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  verifyCloud139: (payload: Cloud139VerifyPayload) =>
    request<Cloud139VerifyResult>('api/v1/remotes/cloud139/verify', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  startCloud139QR: (payload?: { proxy_url?: string }) =>
    request<Cloud139QRStartResult>('api/v1/remotes/cloud139/qr/start', {
      method: 'POST',
      body: JSON.stringify(payload ?? {}),
    }),
  pollCloud139QR: (sid: string) =>
    request<Cloud139QRPollResult>(`api/v1/remotes/cloud139/qr/${encodeURIComponent(sid)}`),
  cancelCloud139QR: (sid: string) =>
    request<{ cancelled: string }>(`api/v1/remotes/cloud139/qr/${encodeURIComponent(sid)}`, {
      method: 'DELETE',
    }),
  verifyPan115: (payload: Pan115VerifyPayload, signal?: AbortSignal) =>
    request<Pan115VerifyResult>('api/v1/remotes/pan115/verify', {
      method: 'POST',
      body: JSON.stringify(payload),
      signal,
    }),
  startPan115QR: (payload: { client_id: string; proxy_url?: string }) =>
    request<Pan115QRStartResult>('api/v1/remotes/pan115/qr/start', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  pollPan115QR: (sid: string) =>
    request<Pan115QRPollResult>(`api/v1/remotes/pan115/qr/${encodeURIComponent(sid)}`),
  cancelPan115QR: (sid: string) =>
    request<{ cancelled: string }>(`api/v1/remotes/pan115/qr/${encodeURIComponent(sid)}`, {
      method: 'DELETE',
    }),
  verifyAliyunDrive: (payload: AliyunDriveVerifyPayload) =>
    request<AliyunDriveVerifyResult>('api/v1/remotes/aliyundrive/verify', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  verifyBaiduPan: (payload: BaiduPanVerifyPayload) =>
    request<BaiduPanVerifyResult>('api/v1/remotes/baidupan/verify', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  fetchSFTPHostKey: (payload: { host: string; port?: string; proxy_url?: string }) =>
    request<SFTPHostKeyResult>('api/v1/remotes/sftp/hostkey', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  verifyS3: (payload: S3VerifyPayload) =>
    request<S3VerifyResult>('api/v1/remotes/s3/verify', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  verifyBox: (payload: RcloneStorageVerifyPayload) =>
    request<BoxVerifyResult>('api/v1/remotes/box/verify', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  verifyAzureBlob: (payload: RcloneStorageVerifyPayload) =>
    request<AzureBlobVerifyResult>('api/v1/remotes/azureblob/verify', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  verifySeafile: (payload: RcloneStorageVerifyPayload) =>
    request<SeafileVerifyResult>('api/v1/remotes/seafile/verify', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  seafileAuthToken: (payload: SeafileAuthTokenPayload) =>
    request<SeafileAuthTokenResult>('api/v1/remotes/seafile/auth-token', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  verifyWPS: (payload: WPSVerifyPayload) =>
    request<WPSVerifyResult>('api/v1/remotes/wps/verify', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  verifyXunlei: (payload: XunleiVerifyPayload, onErrorData?: (data: XunleiVerifyResult) => void) =>
    request<XunleiVerifyResult>('api/v1/remotes/xunlei/verify', {
      method: 'POST',
      body: JSON.stringify(payload),
    }, onErrorData),
  verifyGuangYaPan: (payload: GuangYaPanVerifyPayload) =>
    request<GuangYaPanVerifyResult>('api/v1/remotes/guangyapan/verify', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  startGuangYaPanQR: (payload?: { client_id?: string; proxy_url?: string }) =>
    request<GuangYaPanQRStartResult>('api/v1/remotes/guangyapan/qr/start', {
      method: 'POST',
      body: JSON.stringify(payload ?? {}),
    }),
  pollGuangYaPanQR: (sid: string) =>
    request<GuangYaPanQRPollResult>(`api/v1/remotes/guangyapan/qr/${encodeURIComponent(sid)}`),
  cancelGuangYaPanQR: (sid: string) =>
    request<{ cancelled: string }>(`api/v1/remotes/guangyapan/qr/${encodeURIComponent(sid)}`, {
      method: 'DELETE',
    }),
  verifyPikPak: (payload: PikPakVerifyPayload) =>
    request<PikPakVerifyResult>('api/v1/remotes/pikpak/verify', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),

  // Tasks
  listTasks: (signal?: AbortSignalArg) =>
    request<SyncTaskItem[]>('api/v1/tasks', { signal: unwrapSignal(signal) }),
  filterPreviewTask: (
    payload: TaskFilterOptions & {
      path: string;
      type: 'file' | 'dir';
      size: number;
    },
    signal?: AbortSignal,
  ) =>
    request<FilterPreviewResult>('api/v1/tasks/filter-preview', {
      method: 'POST',
      body: JSON.stringify(payload),
      signal,
    }),
  precheckTask: (payload: TaskFilterOptions & {
    task_id?: string;
    remote_id: string;
    local_path: string;
    remote_path: string;
    mode: string;
  }, signal?: AbortSignal) =>
    request<PathPrecheckReport>('api/v1/tasks/precheck', {
      method: 'POST',
      body: JSON.stringify(payload),
      signal,
    }),
  reorderTasks: (remoteId: string, taskIds: string[]) =>
    request<{ task_ids: string[] }>(`api/v1/remotes/${encodeURIComponent(remoteId)}/task-order`, {
      method: 'PUT',
      body: JSON.stringify({ task_ids: taskIds }),
    }),
  createTask: (payload: Partial<SyncTaskItem> & { start_mode?: 'immediate' | 'scheduled' | 'paused' }) =>
    request<SyncTaskItem>('api/v1/tasks', {
      method: 'POST',
      body: JSON.stringify(payload),
    }),
  updateTask: (id: string, payload: Partial<SyncTaskItem>) =>
    request<SyncTaskItem>(`api/v1/tasks/${encodeURIComponent(id)}`, {
      method: 'PUT',
      body: JSON.stringify(payload),
    }),
  deleteTask: (id: string) =>
    request<{ deleted: string }>(`api/v1/tasks/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),
  runTask: (id: string) =>
    request<Record<string, unknown>>(`api/v1/tasks/${encodeURIComponent(id)}/run`, {
      method: 'POST',
    }),
  pauseTask: (id: string) =>
    request<Record<string, unknown>>(`api/v1/tasks/${encodeURIComponent(id)}/pause`, {
      method: 'POST',
    }),
  resumeTask: (id: string) =>
    request<Record<string, unknown>>(`api/v1/tasks/${encodeURIComponent(id)}/resume`, {
      method: 'POST',
    }),
  rescanTask: (id: string) =>
    request<Record<string, unknown>>(`api/v1/tasks/${encodeURIComponent(id)}/rescan`, {
      method: 'POST',
    }),
  startTaskAudit: (id: string, opts?: { mode?: 'full' | 'sample'; samplePercent?: number }) => {
    const query = new URLSearchParams();
    if (opts?.mode === 'sample') {
      query.set('mode', 'sample');
      if (opts.samplePercent) query.set('sample_percent', String(opts.samplePercent));
    }
    const suffix = query.toString() ? `?${query.toString()}` : '';
    return request<AuditRunItem>(`api/v1/tasks/${encodeURIComponent(id)}/audit${suffix}`, {
      method: 'POST',
    });
  },
  cancelTaskAudit: (id: string) =>
    request<Record<string, unknown>>(`api/v1/tasks/${encodeURIComponent(id)}/audit/cancel`, {
      method: 'POST',
    }),
  listTaskAudits: (id: string, limit = 30, signal?: AbortSignal) =>
    request<AuditRunItem[]>(
      `api/v1/tasks/${encodeURIComponent(id)}/audits?limit=${encodeURIComponent(String(limit))}`,
      { signal },
    ),
  listAuditItems: (
    id: string,
    params?: { status?: AuditItemStatus | 'all'; q?: string; limit?: number; offset?: number },
    signal?: AbortSignal,
  ) => {
    const query = new URLSearchParams();
    if (params?.status && params.status !== 'all') query.set('status', params.status);
    if (params?.q) query.set('q', params.q);
    if (params?.limit) query.set('limit', String(params.limit));
    if (params?.offset) query.set('offset', String(params.offset));
    const suffix = query.toString() ? `?${query.toString()}` : '';
    return request<AuditItemPage>(`api/v1/audits/${encodeURIComponent(id)}/items${suffix}`, { signal });
  },
  approveTaskCircuit: (id: string, planId: string) =>
    request<Record<string, unknown>>(`api/v1/tasks/${encodeURIComponent(id)}/circuit/approve`, {
      method: 'POST',
      body: JSON.stringify({ plan_id: planId }),
    }),
  listRuns: (params?: HistoryScope & { limit?: number }, signal?: AbortSignal) => {
    const qs = new URLSearchParams();
    if (params?.remote_id && params.remote_id !== 'all') qs.set('remote_id', params.remote_id);
    if (params?.task_id && params.task_id !== 'all') qs.set('task_id', params.task_id);
    if (params?.limit && params.limit > 0) qs.set('limit', String(params.limit));
    const suffix = qs.toString() ? `?${qs.toString()}` : '';
    return request<SyncRunItem[]>(`api/v1/runs${suffix}`, { signal });
  },

  // Conflicts, Logs, Stats & Maintenance
  listConflicts: (params?: { remote_id?: string; task_id?: string; status?: string }, signal?: AbortSignal) => {
    const qs = new URLSearchParams();
    if (params?.remote_id && params.remote_id !== 'all') qs.set('remote_id', params.remote_id);
    if (params?.task_id && params.task_id !== 'all') qs.set('task_id', params.task_id);
    if (params?.status && params.status !== 'all') qs.set('status', params.status);
    const suffix = qs.toString() ? `?${qs.toString()}` : '';
    return request<ConflictItem[]>(`api/v1/conflicts${suffix}`, { signal });
  },
  searchConflicts: (
    params: { status?: string; task_id?: string; remote_id?: string; q?: string; before_id?: string; before_created_at?: number },
    signal?: AbortSignal,
  ) => {
    const query = new URLSearchParams();
    if (params.status && params.status !== 'all') query.set('status', params.status);
    if (params.task_id && params.task_id !== 'all') query.set('task_id', params.task_id);
    if (params.remote_id && params.remote_id !== 'all') query.set('remote_id', params.remote_id);
    if (params.q) query.set('q', params.q);
    if (params.before_id) {
      query.set('before_id', params.before_id);
      query.set('before_created_at', String(params.before_created_at ?? 0));
    }
    return request<{ items: ConflictItem[]; next_id?: string; next_created_at?: number }>(
      `api/v1/conflicts/search?${query}`,
      { signal },
    );
  },
  resolveConflict: (id: string, action: ConflictResolveAction) =>
    request<Record<string, unknown>>(`api/v1/conflicts/${encodeURIComponent(id)}/resolve`, {
      method: 'POST',
      body: JSON.stringify({ action }),
    }),
  acknowledgeAllConflicts: (params?: { remote_id?: string; task_id?: string }) =>
    request<{ acknowledged: number }>('api/v1/conflicts/acknowledge-all', {
      method: 'POST',
      body: JSON.stringify(params ?? {}),
    }),
  searchLogs: (params: TransferLogFilters & { before_id?: number; limit?: number }, signal?: AbortSignal) => {
    const qs = new URLSearchParams();
    if (params.task_id && params.task_id !== 'all') qs.set('task_id', params.task_id);
    if (params.remote_id && params.remote_id !== 'all') qs.set('remote_id', params.remote_id);
    if (params.action_type && params.action_type !== 'all') qs.set('action_type', params.action_type);
    if (params.status && params.status !== 'all') qs.set('status', params.status);
    if (params.q && params.q.trim()) qs.set('q', params.q.trim());
    if (params.before_id && params.before_id > 0) qs.set('before_id', String(params.before_id));
    if (params.limit && params.limit > 0) qs.set('limit', String(params.limit));
    const suffix = qs.toString() ? `?${qs.toString()}` : '';
    return request<LogSearchResult>(`api/v1/logs/search${suffix}`, { signal });
  },
  clearHistory: (params: ClearHistoryRequest) =>
    request<{ deleted: number }>('api/v1/history/clear', {
      method: 'POST',
      body: JSON.stringify(params),
    }),
  getSystemStats: (signal?: AbortSignalArg) =>
    request<SystemStats>('api/v1/system/stats', { signal: unwrapSignal(signal) }),
  triggerCleanup: () =>
    request<CleanupResult>('api/v1/system/maintenance/cleanup', {
      method: 'POST',
    }),
  configExportUrl: () => apiUrl('api/v1/system/config/export'),
  previewConfigImport: (payload: ConfigImportPayload, signal?: AbortSignal) =>
    request<ConfigImportPlan>('api/v1/system/config/import/preview', {
      method: 'POST',
      body: JSON.stringify(payload),
      signal,
    }),
  importConfig: (payload: ConfigImportPayload, signal?: AbortSignal) =>
    request<ConfigImportPlan>('api/v1/system/config/import', {
      method: 'POST',
      body: JSON.stringify(payload),
      signal,
    }),
  checkUpdate: (force = false) =>
    request<UpdateCheckResult>(`api/v1/system/update${force ? '?force=true' : ''}`, {
      cache: 'no-store',
    }),
  updateAssetDownloadUrl: (assetName: string) =>
    apiUrl(`api/v1/system/update/download?asset=${encodeURIComponent(assetName)}`),
};
