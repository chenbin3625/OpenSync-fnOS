import type { DriverKey, SyncModeKey } from './format';
import type { RemoteItem, SyncTaskItem } from './api';

export const DRIVER_ORDER: DriverKey[] = [
  'baidupan',
  'aliyundrive',
  'quark',
  'pan115',
  'onedrive',
  'gdrive',
  'cloud189',
  'cloud139',
  'pan123',
  'uc',
  'xunlei',
  'huaweidrive',
  'wps',
  'wopan',
  'dropbox',
  'iclouddrive',
  'mega',
  'pikpak',
  'pcloud',
  'ctfile',
  'guangyapan',
  'webdav',
  's3',
  'box',
  'azureblob',
  'seafile',
  'sftp',
  'smb',
];

export const PROVIDER_CATEGORIES: Record<DriverKey, 'cloud' | 'protocol'> = {
  onedrive: 'cloud',
  gdrive: 'cloud',
  quark: 'cloud',
  uc: 'cloud',
  pan123: 'cloud',
  cloud189: 'cloud',
  cloud139: 'cloud',
  wopan: 'cloud',
  pan115: 'cloud',
  aliyundrive: 'cloud',
  baidupan: 'cloud',
  ctfile: 'cloud',
  huaweidrive: 'cloud',
  wps: 'cloud',
  xunlei: 'cloud',
  guangyapan: 'cloud',
  pikpak: 'cloud',
  dropbox: 'cloud',
  mega: 'cloud',
  pcloud: 'cloud',
  iclouddrive: 'cloud',
  webdav: 'protocol',
  s3: 'protocol',
  box: 'cloud',
  azureblob: 'protocol',
  seafile: 'cloud',
  sftp: 'protocol',
  smb: 'protocol',
};

export interface FileTypeFilterGroup {
  id: string;
  label: string;
  hint: string;
  rules: string[];
}

export const FILE_TYPE_GROUPS: FileTypeFilterGroup[] = [
  {
    id: 'temp',
    label: '临时与系统文件',
    hint: '.DS_Store, @eaDir, #recycle, *.tmp, ~$*',
    rules: ['.DS_Store', '@eaDir', '#recycle', '*.tmp', '~$*'],
  },
  {
    id: 'code',
    label: '代码与缓存目录',
    hint: '.git, node_modules/, __pycache__/',
    rules: ['.git', 'node_modules/', '__pycache__/'],
  },
];

/** Built-in file categories; extensions come from the server and global settings. */
export const FILE_CATEGORY_IDS = ['image', 'video', 'audio', 'document', 'archive', 'online_doc'] as const;

/**
 * Normalizes a user-typed extension the same way the server does: trims,
 * drops a leading "*." or ".", lowercases. Returns '' for unusable input.
 */
export function normalizeCategoryExtension(raw: string): string {
  const ext = raw.trim().replace(/^\*/, '').replace(/^\.+/, '').toLowerCase();
  if (!ext || ext.length > 32 || ext.endsWith('.') || ext.includes('..')) return '';
  if (/[\s/\\*?[\]!#]/u.test(ext)) return '';
  return ext;
}

/**
 * Older builds stored media/document filters as plain ignore rules. A task
 * holding a full legacy group is shown as the matching category instead.
 */
const LEGACY_CATEGORY_RULES: Record<string, string[]> = {
  video: ['*.mp4', '*.mkv', '*.mov', '*.avi', '*.rmvb'],
  audio: ['*.mp3', '*.flac', '*.wav', '*.aac', '*.m4a'],
  image: ['*.jpg', '*.jpeg', '*.png', '*.heic', '*.raw', '*.webp'],
  document: ['*.doc*', '*.xls*', '*.ppt*', '*.pdf'],
};

export function extractLegacyCategoryRules(rules: string[]): { categories: string[]; rest: string[] } {
  const ruleSet = new Set(rules.map((r) => r.trim()));
  const consumed = new Set<string>();
  const categories: string[] = [];
  for (const [id, group] of Object.entries(LEGACY_CATEGORY_RULES)) {
    if (group.every((r) => ruleSet.has(r))) {
      categories.push(id);
      group.forEach((r) => consumed.add(r));
    }
  }
  return { categories, rest: rules.filter((r) => !consumed.has(r.trim())) };
}

export function mergeCategoryIds(...lists: (readonly string[] | undefined)[]): string[] {
  const set = new Set(lists.flatMap((l) => l ?? []));
  return FILE_CATEGORY_IDS.filter((id) => set.has(id));
}

export const SYNOLOGY_MODE_LABELS: Record<SyncModeKey, { label: string; short: string; desc: string }> = {
  bidirectional: {
    label: '双向',
    short: '双向同步',
    desc: 'NAS 本地与云端互相保持完全一致',
  },
  download_only: {
    label: '仅下载远程更改',
    short: '仅下载',
    desc: '仅将云端文件变更单向拉取至 NAS',
  },
  upload_only: {
    label: '仅上传本地更改',
    short: '仅上传',
    desc: '仅将 NAS 本地变更单向推送至云端',
  },
  mirror_upload: {
    label: '镜像上传',
    short: '镜像上传',
    desc: 'NAS → 云盘，覆盖目标变更并清理多余项',
  },
  mirror_download: {
    label: '镜像下载',
    short: '镜像下载',
    desc: '云盘 → NAS，覆盖目标变更并清理多余项',
  },
};

export const ACTION_TYPE_TEXT: Record<string, string> = {
  upload: '上传',
  download: '下载',
  move_local: '本地移动',
  move_remote: '远端移动',
  delete_local: '删除本地',
  trash_local: '移入回收站',
  delete_remote: '删除远端',
  mkdir_local: '建本地目录',
  mkdir_remote: '建远端目录',
  conflict_keep_both: '冲突副本',
  path_precheck: '路径预检',
};

export const CONFLICT_TYPE_TEXT: Record<string, string> = {
  modify_modify: '双端同时修改',
  create_create: '双端同名新建',
  modify_delete: '一端修改一端删除',
  type_mismatch: '文件与目录类型冲突',
  move_move: '双端同时移动',
  path_quarantine: '路径隔离（已跳过）',
};

export const LOCAL_SCAN_TYPE_META: Record<string, { label: string; color: 'green' | 'blue' | 'orange' }> = {
  incremental: { label: '增量扫描', color: 'green' },
  partial: { label: '局部扫描', color: 'blue' },
  full: { label: '全量扫描', color: 'orange' },
};

export const TRIGGER_TYPE_TEXT: Record<string, string> = {
  manual: '手动触发',
  resume: '恢复任务',
  schedule: '定时校验',
  watch: '实时监听',
  rescan: '全量重扫',
  delta: '增量游标',
  circuit_approve: '熔断放行',
  file_retry: '文件重试',
};

export const SCHEDULE_DAYS = ['周一', '周二', '周三', '周四', '周五', '周六', '周日'];

export function makeScheduleGrid(fillFn: (dayIdx: number, hour: number) => boolean): boolean[][] {
  return Array.from({ length: 7 }, (_, d) => Array.from({ length: 24 }, (_, h) => Boolean(fillFn(d, h))));
}

export function normalizeScheduleGrid(raw?: boolean[][] | null): boolean[][] {
  if (!Array.isArray(raw) || raw.length !== 7) {
    return makeScheduleGrid(() => true);
  }
  return raw.map((row) => {
    if (!Array.isArray(row) || row.length !== 24) {
      return Array.from({ length: 24 }, () => true);
    }
    return row.map((v) => Boolean(v));
  });
}

export function countScheduledHours(grid: boolean[][]): number {
  let count = 0;
  for (const row of grid) {
    for (const v of row) {
      if (v) count += 1;
    }
  }
  return count;
}

export function formatSpeedLimitHint(kbps: number): string {
  if (!kbps || kbps <= 0) return '不限速';
  return kbps >= 1024 ? `约 ${(kbps / 1024).toFixed(2)} MB/s` : `${kbps} KB/s`;
}

// Graph exposes the vault under a localized name. These are directory-name
// filters, so show the exact names to the user and allow opting out.
export const PERSONAL_VAULT_FOLDERS = ['个人保管库', 'Personal Vault'];

export function personalVaultFilterScope(
  remote: RemoteItem | null | undefined,
  remotePath: string,
): 'available' | 'discover' | 'off' {
  if (remote?.driver !== 'onedrive' || remote.crypt_enabled || remote.config?.root_folder_id ||
      !/^\/+$/u.test(remotePath.trim())) return 'off';
  const type = remote.config?.drive_type;
  if (!type) return 'discover';
  return type === 'personal' ? 'available' : 'off';
}

export interface DecomposedIgnoreRules {
  excludedFolders: string[];
  excludedTypes: string[];
  customIgnores: string[];
}

/**
 * Splits a flat gitignore_rules array into Synology-style structured filters:
 * - Anchored subfolder exclusions ("/FolderName/" or "/a/b/")
 * - Checked file-type groups (only when all rules of a group are present)
 * - Remaining custom rules
 */
export function decomposeIgnoreRules(rawRules: string[] | undefined): DecomposedIgnoreRules {
  const rules = Array.isArray(rawRules) ? rawRules.map((r) => r.trim()).filter(Boolean) : [];
  // Last match wins. Keep an ordered rule list together, including repeats.
  if (rules.some((rule) => rule.startsWith('!'))) {
    return { excludedFolders: [], excludedTypes: [], customIgnores: rules };
  }
  const ruleSet = new Set(rules);

  const excludedTypes: string[] = [];
  const consumed = new Set<string>();

  for (const group of FILE_TYPE_GROUPS) {
    if (group.rules.every((r) => ruleSet.has(r))) {
      excludedTypes.push(group.id);
      group.rules.forEach((r) => consumed.add(r));
    }
  }

  const excludedFolders: string[] = [];
  const customIgnores: string[] = [];

  for (const rule of rules) {
    if (consumed.has(rule)) continue;
    // Anchored directory rules like "/SubDir/" represent selective-sync excluded folders
    if (rule.startsWith('/') && rule.endsWith('/') && rule.length > 2 && !rule.includes('*') && !rule.includes('?')) {
      const folder = rule.slice(1, -1);
      if (!excludedFolders.includes(folder)) {
        excludedFolders.push(folder);
      }
      continue;
    }
    if (!customIgnores.includes(rule)) {
      customIgnores.push(rule);
    }
  }

  return { excludedFolders, excludedTypes, customIgnores };
}

export function composeIgnoreRules(parts: DecomposedIgnoreRules): string[] {
  const out: string[] = [];
  const seen = new Set<string>();
  const add = (r: string) => {
    const clean = r.trim();
    if (!clean || seen.has(clean)) return;
    seen.add(clean);
    out.push(clean);
  };

  for (const f of parts.excludedFolders) {
    const clean = f.replace(/^\/+|\/+$/g, '');
    if (clean) add(`/${clean}/`);
  }
  for (const gid of parts.excludedTypes) {
    const group = FILE_TYPE_GROUPS.find((g) => g.id === gid);
    if (group) {
      group.rules.forEach(add);
    }
  }
  if (parts.customIgnores.some((rule) => rule.trim().startsWith('!'))) {
    return out.concat(parts.customIgnores.map((rule) => rule.trim()).filter(Boolean));
  }
  for (const c of parts.customIgnores) {
    add(c);
  }
  return out;
}

export function taskRuleFields(rules: string[] | undefined) {
  const { excludedFolders, excludedTypes, customIgnores } = decomposeIgnoreRules(rules);
  const ordered = customIgnores.some((rule) => rule.startsWith('!'));
  const simple = (rule: string) => !ordered && /^\*\.[A-Za-z0-9_+-]+$/.test(rule);
  return {
    excludedFolders, excludedTypes,
    customExts: customIgnores.filter(simple),
    advancedPatternsText: customIgnores.filter((rule) => !simple(rule)).join('\n'),
  };
}

export function getRemoteAccountSummary(rm: RemoteItem): string {
  const cfg = rm.config ?? {};
  switch (rm.driver) {
    case 'webdav': {
      const u = safeEndpointSummary(cfg.url);
      const user = (cfg.user || '').trim();
      return u ? `${u}${user ? ` (${user})` : ''}` : 'WebDAV 服务';
    }
    case 'onedrive': {
      const region = cfg.region === 'cn' ? '世纪互联' : '国际版';
      const driveType = (cfg.drive_type || '').trim();
      return `${region}${driveType ? ` · ${driveType}` : ''}`;
    }
    case 'gdrive':
      return cfg.team_drive ? `共享云端硬盘 (${cfg.team_drive})` : 'Google 云端硬盘';
    case 'wps':
      return cfg.mode === 'business' ? 'WPS 365 企业云盘' : 'WPS 云盘';
    case 'xunlei':
      return cfg.root_folder_id ? `迅雷云盘 · 目录 ${cfg.root_folder_id}` : '迅雷云盘';
    case 'guangyapan': {
      const root = cfg.root_folder_id || cfg.root_path;
      return root ? `光鸭云盘 · 目录 ${root}` : '光鸭云盘';
    }
    case 'pikpak':
      return cfg.root_folder_id ? `PikPak · 目录 ${cfg.root_folder_id}` : 'PikPak';
    case 'dropbox':
      return 'Dropbox';
    case 'mega':
      return 'MEGA（非官方接口）';
    case 'pcloud': {
      const region = cfg.hostname === 'eapi.pcloud.com' ? '欧洲' : '美国';
      const root = (cfg.root_folder_id || '').trim();
      return `pCloud ${region}${root && root !== 'd0' && root !== '0' ? ` · ${root}` : ''}`;
    }
    case 'iclouddrive':
      return cfg.region === 'china' ? 'iCloud Drive（中国区）' : 'iCloud Drive（全球）';
    case 'quark':
      return cfg.root_folder_id ? `根目录 ID: ${cfg.root_folder_id}` : '夸克个人网盘';
    case 'uc':
      return cfg.root_folder_id ? `根目录 ID: ${cfg.root_folder_id}` : 'UC 个人网盘';
    case 'pan123':
      return cfg.protocol === 'web' ? '个人 Web 协议' : '开放平台 API';
    case 'cloud189':
      return cfg.type === 'family'
        ? `家庭云${cfg.family_id ? ` (${cfg.family_id})` : ''}`
        : cfg.username
          ? `个人云 (${cfg.username})`
          : '天翼个人云';
    case 'cloud139': {
      const root = cfg.root_folder_id && cfg.root_folder_id !== '/' ? ` · 目录 ${cfg.root_folder_id}` : '';
      return `新个人云${root}`;
    }
    case 'wopan': {
      const space = cfg.family_id ? `家庭空间 ${cfg.family_id}` : '个人空间';
      const root = cfg.root_folder_id && cfg.root_folder_id !== '0' ? ` · 目录 ${cfg.root_folder_id}` : '';
      return `${space}${root}`;
    }
    case 'pan115': {
      const mode = cfg.login_mode === 'cookie' ? '115 Cookie' : '115 开放平台';
      const root = cfg.root_folder_id && cfg.root_folder_id !== '0' ? ` · 目录 ${cfg.root_folder_id}` : '';
      return `${mode}${root}`;
    }
    case 'aliyundrive': {
      const space =
        cfg.drive_type === 'backup'
          ? '备份盘'
          : cfg.drive_type === 'default'
            ? '默认盘'
            : '资源库';
      return `阿里云盘 (${space})`;
    }
    case 'baidupan':
      return cfg.root_path && cfg.root_path !== '/'
        ? `百度网盘 (${cfg.root_path})`
        : '百度网盘 (开放平台)';
    case 'ctfile':
      return cfg.cloud_type === 'private' ? '城通网盘 (私有空间)' : '城通网盘 (公共空间)';
    case 'huaweidrive':
      return cfg.root_folder_id && cfg.root_folder_id !== 'root'
        ? `华为云空间 · 目录 ${cfg.root_folder_id}`
        : '华为云空间 (Drive API)';
    case 'sftp': {
      const host = (cfg.host || '').trim();
      const port = (cfg.port || '22').trim();
      const user = (cfg.user || '').trim();
      return host ? `sftp://${user ? `${user}@` : ''}${host}:${port}` : 'SFTP 服务器';
    }
    case 'smb': {
      const host = (cfg.host || '').trim();
      const port = (cfg.port || '445').trim();
      const domain = (cfg.domain || '').trim();
      return host ? `smb://${host}:${port}${domain ? ` (${domain})` : ''}` : 'SMB 共享';
    }
    case 's3': {
      const prov = (cfg.provider || 'S3').trim();
      const bucket = (cfg.bucket || '').trim();
      const endpoint = safeEndpointSummary(cfg.endpoint);
      return `${prov}${bucket ? ` / ${bucket}` : ''}${endpoint ? ` · ${endpoint}` : ''}`;
    }
    case 'box':
      return cfg.root_folder_id && cfg.root_folder_id !== '0'
        ? `Box · 根目录 ${cfg.root_folder_id}`
        : 'Box';
    case 'azureblob': {
      const container = (cfg.container || '').trim();
      const endpoint = safeEndpointSummary(cfg.endpoint);
      return `Azure Blob${container ? ` / ${container}` : ''}${endpoint ? ` · ${endpoint}` : ''}`;
    }
    case 'seafile': {
      const endpoint = safeEndpointSummary(cfg.url);
      const library = (cfg.library || '').trim();
      return `Seafile${endpoint ? ` · ${endpoint}` : ''}${library ? ` / ${library}` : ''}`;
    }
    default:
      return rm.driver;
  }
}

function safeEndpointSummary(raw?: string): string {
  const value = (raw || '').trim();
  if (!value) return '';
  try {
    const parsed = new URL(value);
    return `${parsed.protocol}//${parsed.host}${parsed.pathname}`;
  } catch {
    const withoutQuery = value.split(/[?#]/, 1)[0];
    const schemeEnd = withoutQuery.indexOf('://');
    if (schemeEnd >= 0) {
      const authorityStart = schemeEnd + 3;
      const slash = withoutQuery.indexOf('/', authorityStart);
      const authorityEnd = slash >= 0 ? slash : withoutQuery.length;
      const authority = withoutQuery.slice(authorityStart, authorityEnd);
      const at = authority.lastIndexOf('@');
      if (at >= 0) {
        return `${withoutQuery.slice(0, authorityStart)}${authority.slice(at + 1)}${slash >= 0 ? withoutQuery.slice(slash) : ''}`;
      }
    }
    return withoutQuery;
  }
}

export function formatDriverStatusText(status: string): string {
  switch (status) {
    case 'ready':
      return '正常';
    case 'auth_expired':
      return '凭据已过期';
    case 'error':
      return '连接异常';
    default:
      return status || '未知';
  }
}

export function normalizeLocalPath(raw: string): string {
  const trimmed = raw.trim();
  if (!trimmed) return '';
  const isAbs = trimmed.startsWith('/');
  const parts = trimmed.split('/');
  const stack: string[] = [];
  for (const seg of parts) {
    if (!seg || seg === '.') continue;
    if (seg === '..') {
      if (stack.length > 0 && stack[stack.length - 1] !== '..') {
        stack.pop();
      } else if (!isAbs) {
        stack.push('..');
      }
      continue;
    }
    stack.push(seg);
  }
  if (isAbs) {
    return stack.length === 0 ? '/' : `/${stack.join('/')}`;
  }
  return stack.join('/') || '.';
}

export type LocalPathConflictKind =
  | 'duplicate'
  | 'subdir_of_synced_parent'
  | 'parent_of_synced_subdir';

export interface LocalPathConflict {
  kind: LocalPathConflictKind;
  existingTask: SyncTaskItem;
}

function isStrictSubPath(child: string, parent: string): boolean {
  if (!child || !parent || child === parent) return false;
  if (parent === '/') {
    return child.startsWith('/') && child.length > 1;
  }
  return child.startsWith(`${parent}/`);
}

export function findLocalPathConflict(
  candidatePath: string,
  tasks: SyncTaskItem[] | undefined,
  remoteId?: string,
  excludeTaskId?: string,
): LocalPathConflict | null {
  const cand = normalizeLocalPath(candidatePath);
  const rid = remoteId?.trim();
  if (!cand || !rid || !tasks || tasks.length === 0) return null;
  for (const task of tasks) {
    if (task.remote_id !== rid) continue;
    if (excludeTaskId && task.id === excludeTaskId) continue;
    const existing = normalizeLocalPath(task.local_path);
    if (!existing) continue;
    if (cand === existing) {
      return { kind: 'duplicate', existingTask: task };
    }
    if (isStrictSubPath(cand, existing)) {
      return { kind: 'subdir_of_synced_parent', existingTask: task };
    }
    if (isStrictSubPath(existing, cand)) {
      return { kind: 'parent_of_synced_subdir', existingTask: task };
    }
  }
  return null;
}

export function formatLocalPathConflictMessage(
  conflict: LocalPathConflict,
  candidatePath?: string,
): string {
  const existing = conflict.existingTask.local_path;
  const cand = candidatePath ? normalizeLocalPath(candidatePath) : '';
  switch (conflict.kind) {
    case 'duplicate':
      return `当前网盘下源目录「${existing}」已存在同步任务，不能重复创建`;
    case 'subdir_of_synced_parent':
      return cand
        ? `当前网盘下父目录「${existing}」已被同步，子目录「${cand}」禁止嵌套同步`
        : `当前网盘下父目录「${existing}」已被同步，子目录禁止嵌套同步`;
    case 'parent_of_synced_subdir':
      return cand
        ? `当前网盘下子目录「${existing}」已被同步，父目录「${cand}」禁止嵌套同步，请先删除该子目录同步任务`
        : `当前网盘下子目录「${existing}」已被同步，父目录禁止嵌套同步，请先删除该子目录同步任务`;
  }
}

export function getSyncDirectionArrow(mode: SyncTaskItem['mode'] | string): string {
  if (mode === 'upload_only' || mode === 'mirror_upload') return '→';
  if (mode === 'download_only' || mode === 'mirror_download') return '←';
  return '↔';
}
