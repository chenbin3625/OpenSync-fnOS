import type { TagColor } from '@douyinfe/semi-ui/lib/es/tag';

export type DriverKey =
  | 'webdav'
  | 'quark'
  | 'uc'
  | 'pan123'
  | 'cloud189'
  | 'cloud139'
  | 'wopan'
  | 'pan115'
  | 'aliyundrive'
  | 'baidupan'
  | 'ctfile'
  | 'huaweidrive'
  | 'wps'
  | 'xunlei'
  | 'guangyapan'
  | 'pikpak'
  | 'onedrive'
  | 'gdrive'
  | 'dropbox'
  | 'mega'
  | 'pcloud'
  | 'iclouddrive'
  | 'sftp'
  | 'smb'
  | 's3'
  | 'box'
  | 'azureblob'
  | 'seafile';
export type SyncModeKey = 'upload_only' | 'download_only' | 'bidirectional' | 'mirror_upload' | 'mirror_download';

export const DEFAULT_NEW_TASK_MODE: SyncModeKey = 'upload_only';

export function isMirrorMode(mode: string): mode is 'mirror_upload' | 'mirror_download' {
  return mode === 'mirror_upload' || mode === 'mirror_download';
}

export const NUTSTORE_DAV_URL = 'https://dav.jianguoyun.com/dav/';

export function isNutstoreWebDAV(driver: DriverKey | undefined, vendor?: string): boolean {
  return driver === 'webdav' && vendor?.trim().toLowerCase() === 'nutstore';
}

const DELTA_CAPABLE_DRIVERS = new Set<DriverKey>(['onedrive', 'gdrive', 'huaweidrive']);

export function defaultConnectionPollingIntervalSec(
  driver: string,
  cryptEnabled = false,
): number {
  if (!cryptEnabled && DELTA_CAPABLE_DRIVERS.has(driver as DriverKey)) {
    return 1800;
  }
  return 86400;
}

export const DRIVER_META: Record<
  DriverKey,
  { label: string; shortLabel: string; color: TagColor; subtitle: string }
> = {
  webdav: {
    label: 'WebDAV',
    shortLabel: 'WebDAV',
    color: 'blue',
    subtitle: '标准 / Nextcloud / OpenList',
  },
  quark: {
    label: '夸克网盘',
    shortLabel: '夸克',
    color: 'orange',
    subtitle: '扫码登录 / Cookie',
  },
  uc: {
    label: 'UC 网盘',
    shortLabel: 'UC',
    color: 'amber',
    subtitle: '浏览器 Cookie 接入',
  },
  pan123: {
    label: '123 云盘',
    shortLabel: '123云盘',
    color: 'indigo',
    subtitle: '开放平台 / 个人 Web',
  },
  cloud189: {
    label: '天翼云盘',
    shortLabel: '天翼',
    color: 'blue',
    subtitle: '个人云 / 家庭云 · PC 协议',
  },
  cloud139: {
    label: '移动云盘',
    shortLabel: '移动云盘',
    color: 'light-blue',
    subtitle: '新个人云 · 扫码 / Authorization',
  },
  wopan: {
    label: '联通云盘（沃盘）',
    shortLabel: '沃盘',
    color: 'red',
    subtitle: '个人空间 / 家庭空间 · Token',
  },
  pan115: {
    label: '115 网盘',
    shortLabel: '115',
    color: 'light-blue',
    subtitle: '个人 Cookie / 开放平台扫码与 Token',
  },
  aliyundrive: {
    label: '阿里云盘',
    shortLabel: '阿里云盘',
    color: 'violet',
    subtitle: '开放平台 OpenAPI',
  },
  baidupan: {
    label: '百度网盘',
    shortLabel: '百度网盘',
    color: 'cyan',
    subtitle: '开放平台 xpan API',
  },
  ctfile: {
    label: '城通网盘',
    shortLabel: '城通',
    color: 'blue',
    subtitle: 'OpenAPI · 公共空间 / 私有空间',
  },
  huaweidrive: {
    label: '华为云空间',
    shortLabel: '华为云空间',
    color: 'red',
    subtitle: 'Drive API · OAuth Token',
  },
  wps: {
    label: 'WPS 云盘',
    shortLabel: 'WPS',
    color: 'blue',
    subtitle: '浏览器 Cookie · 个人 / 企业',
  },
  xunlei: {
    label: '迅雷云盘',
    shortLabel: '迅雷',
    color: 'light-blue',
    subtitle: 'Refresh Token · 云盘直传',
  },
  guangyapan: {
    label: '光鸭云盘',
    shortLabel: '光鸭',
    color: 'orange',
    subtitle: '扫码登录 / Token · OSS 分片',
  },
  pikpak: {
    label: 'PikPak',
    shortLabel: 'PikPak',
    color: 'violet',
    subtitle: 'Token / 账号密码 · OSS 分片',
  },
  onedrive: {
    label: 'OneDrive',
    shortLabel: 'OneDrive',
    color: 'cyan',
    subtitle: '国际版 / 世纪互联',
  },
  gdrive: {
    label: 'Google Drive',
    shortLabel: 'GDrive',
    color: 'green',
    subtitle: 'OAuth / rclone Token',
  },
  dropbox: {
    label: 'Dropbox',
    shortLabel: 'Dropbox',
    color: 'blue',
    subtitle: 'rclone Token / DropboxHash',
  },
  mega: {
    label: 'MEGA',
    shortLabel: 'MEGA',
    color: 'red',
    subtitle: '账号密码 / 2FA · 非官方接口',
  },
  pcloud: {
    label: 'pCloud',
    shortLabel: 'pCloud',
    color: 'green',
    subtitle: '美国 / 欧洲区域 · Token / 账号密码',
  },
  iclouddrive: {
    label: 'iCloud Drive',
    shortLabel: 'iCloud',
    color: 'light-blue',
    subtitle: 'Apple ID / 2FA · 仅 Drive',
  },
  sftp: {
    label: 'SFTP',
    shortLabel: 'SFTP',
    color: 'teal',
    subtitle: 'SSH 密钥 / 密码 · 公钥固定',
  },
  smb: {
    label: 'SMB',
    shortLabel: 'SMB',
    color: 'purple',
    subtitle: '局域网共享 / NAS / Windows',
  },
  s3: {
    label: 'S3 对象存储',
    shortLabel: 'S3',
    color: 'light-blue',
    subtitle: 'AWS / R2 / MinIO / OSS',
  },
  box: {
    label: 'Box',
    shortLabel: 'Box',
    color: 'blue',
    subtitle: 'JWT / OAuth Token · SHA1',
  },
  azureblob: {
    label: 'Azure Blob',
    shortLabel: 'Azure',
    color: 'light-blue',
    subtitle: '连接串 / SAS / Entra · MD5',
  },
  seafile: {
    label: 'Seafile',
    shortLabel: 'Seafile',
    color: 'teal',
    subtitle: '账号 Token / 2FA · 加密资料库',
  },
};

export const CONFLICT_POLICY_LABELS: Record<string, string> = {
  keep_both_rename_local: '保留两份（本地重命名副本）',
  local_wins: '本地优先覆盖远端',
  remote_wins: '远端优先覆盖本地',
  skip: '跳过冲突文件',
};

export const DELETE_POLICY_LABELS: Record<string, string> = {
  propagate: '同步传播删除',
  trash_local: '移入本地回收站',
  ignore_delete: '忽略删除操作',
};

export const MIRROR_LOCAL_DELETE_OPTIONS = [
  { value: 'trash_local', label: '移入本地回收站 (.opensync_trash)' },
  { value: 'propagate', label: '直接删除本地文件' },
];

export function getStatusTagMeta(status: string): { label: string; color: TagColor } {
  switch (status) {
    case 'ready':
      return { label: '就绪', color: 'green' };
    case 'idle':
      return { label: '空闲', color: 'grey' };
    case 'queued':
      return { label: '排队中', color: 'grey' };
    case 'scanning':
      return { label: '扫描中', color: 'blue' };
    case 'diffing':
      return { label: '比对中', color: 'indigo' };
    case 'running':
      return { label: '同步中', color: 'cyan' };
    case 'paused':
      return { label: '已暂停', color: 'amber' };
    case 'circuit_open':
      return { label: '熔断拦截', color: 'red' };
    case 'auth_expired':
      return { label: '凭据过期', color: 'orange' };
    case 'error':
    case 'failed':
      return { label: '异常', color: 'red' };
    case 'ok':
    case 'resolved':
    case 'completed':
    case 'success':
      return { label: '成功', color: 'green' };
    case 'partial':
      return { label: '部分完成', color: 'amber' };
    case 'cancelled':
    case 'canceled':
      return { label: '已取消', color: 'grey' };
    case 'open':
      return { label: '待处理', color: 'orange' };
    case 'acknowledged':
      return { label: '已确认', color: 'blue' };
    case 'skipped':
      return { label: '已跳过', color: 'grey' };
    default:
      return { label: status || '未知', color: 'grey' };
  }
}

export function formatBytes(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes <= 0) {
    return '0 B';
  }
  const units = ['B', 'KB', 'MB', 'GB', 'TB'];
  let idx = 0;
  let value = bytes;
  while (value >= 1024 && idx < units.length - 1) {
    value /= 1024;
    idx += 1;
  }
  return `${value >= 100 || idx === 0 ? value.toFixed(0) : value.toFixed(1)} ${units[idx]}`;
}

export function formatSpeed(bps: number): string {
  if (!Number.isFinite(bps) || bps <= 0) {
    return '0 B/s';
  }
  return `${formatBytes(bps)}/s`;
}

export function formatDuration(sec: number): string {
  if (!Number.isFinite(sec) || sec < 0) {
    return '—';
  }
  const rounded = Math.round(sec);
  if (rounded < 60) {
    return `${rounded}s`;
  }
  const hours = Math.floor(rounded / 3600);
  const mins = Math.floor((rounded % 3600) / 60);
  const s = rounded % 60;
  if (hours > 0) {
    return `${hours}h ${mins}m`;
  }
  return `${mins}m ${s}s`;
}

export function formatDurationMs(ms: number): string {
  if (!Number.isFinite(ms) || ms < 0) {
    return '—';
  }
  if (ms === 0) {
    return '0s';
  }
  const sec = ms / 1000;
  if (sec < 0.01) {
    return '<0.01s';
  }
  if (sec < 9.995) {
    return `${sec.toFixed(2)}s`;
  }
  if (sec < 99.95) {
    return `${sec.toFixed(1)}s`;
  }
  return `${Math.round(sec)}s`;
}

export function durationMsToSeconds(ms: number): number | '' {
  if (!Number.isFinite(ms) || ms < 0) {
    return '';
  }
  return Number((ms / 1000).toFixed(3));
}

export function formatTimestamp(ts: number): string {
  if (!ts) {
    return '—';
  }
  // Backend stores unix seconds in DB and unix ms in some fields; normalize safely.
  const ms = ts < 1e12 ? ts * 1000 : ts;
  const d = new Date(ms);
  if (Number.isNaN(d.getTime())) {
    return '—';
  }
  const pad = (n: number) => String(n).padStart(2, '0');
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(
    d.getMinutes(),
  )}:${pad(d.getSeconds())}`;
}

export function getQpsHintForDriver(drv: DriverKey, webDavVendor?: string): string {
  if (isNutstoreWebDAV(drv, webDavVendor)) return '0 使用坚果云默认的 0.3 QPS（约每 30 分钟 540 次请求）。同一服务上的同账号连接共享限频。';
  if (drv === 'quark') return '夸克默认 2.0 QPS，过高易触发风控';
  if (drv === 'uc') return 'UC 网盘默认 2.0 QPS，过高易触发风控';
  if (drv === 'pan123') return '123 云盘默认 3.0 QPS，建议保持 2~5 QPS';
  if (drv === 'cloud189') return '天翼云盘默认 3.0 QPS，建议保持 2~5 QPS';
  if (drv === 'cloud139') return '移动云盘默认 3.0 QPS，建议保持 2~5 QPS';
  if (drv === 'wopan') return '沃盘默认 3.0 QPS';
  if (drv === 'pan115') return '115 网盘默认 1.5 QPS，建议保持 1~2 QPS';
  if (drv === 'aliyundrive') return '阿里云盘 OpenAPI 默认 3.0 QPS，建议保持 2~4 QPS';
  if (drv === 'baidupan') return '百度网盘 OpenAPI 默认 3.0 QPS，建议保持 2~5 QPS';
  if (drv === 'ctfile') return '城通网盘 OpenAPI 默认 3.0 QPS';
  if (drv === 'huaweidrive') return '华为云空间默认 3.0 QPS';
  if (drv === 'wps') return '0 表示按 3 QPS 默认限频；Cookie 失效后需要重新授权';
  if (drv === 'xunlei') return '0 表示按 3 QPS 默认限频；高频操作可能触发风控';
  if (drv === 'guangyapan') return '0 表示按 2 QPS 默认限频；大文件走 OSS 分片';
  if (drv === 'pikpak') return '0 表示按 3 QPS 默认限频；大文件走 OSS 分片';
  if (drv === 'dropbox') return '0 使用 rclone 自适应退避；Dropbox 建议控制并发并启用批处理';
  if (drv === 'mega') return '0 表示不额外限频；MEGA 连续登录或高频操作可能临时封禁';
  if (drv === 'pcloud') return '0 表示按 rclone 默认节流；请确认账号属于美国或欧洲区域';
  if (drv === 'iclouddrive') return '0 表示按 rclone 默认节流；trust token 约 30 天后需重新授权';
  if (drv === 'sftp') return '0 表示不限速（局域网 / 自建 SSH 建议保持 0）';
  if (drv === 'smb') return '0 表示不额外限制请求频率（局域网共享建议保持 0）';
  if (drv === 's3') return '0 表示按默认速率（可按对象存储配额设置限频）';
  if (drv === 'box') return '0 表示按 rclone 自适应退避；Box 共享 OAuth client 已进入退役期，建议使用 JWT';
  if (drv === 'azureblob') return '0 表示按 Azure 存储账户限流自适应退避；大量小文件可适当降低并发';
  if (drv === 'seafile') return '0 表示按 Seafile 服务端能力自适应；自建服务器建议保持默认';
  return '0 表示使用默认速率（不额外限制 API 请求频率）';
}

export const MAX_CONNECTION_QPS = 100;

export type TaskStatusTone = 'normal' | 'syncing' | 'warn' | 'error' | 'paused';

export function getTaskStatusTone(status: string, enabled = true): TaskStatusTone {
  if (status === 'circuit_open' || status === 'error' || status === 'failed' || status === 'auth_expired') {
    return 'error';
  }
  if (status === 'running' || status === 'scanning' || status === 'diffing') {
    return 'syncing';
  }
  if (status === 'paused' || !enabled) {
    return 'paused';
  }
  if (status === 'partial') {
    return 'warn';
  }
  return 'normal';
}

export function calcProgressPercent(done: number, total: number): number {
  if (!Number.isFinite(done) || !Number.isFinite(total) || total <= 0) {
    return 0;
  }
  return Math.max(0, Math.min(100, Math.round((done / total) * 100)));
}

export function formatShortTime(ts: number): string {
  const full = formatTimestamp(ts);
  if (full === '—') return '—';
  return full.length >= 19 ? full.slice(11, 19) : full;
}

export function isMaskedSecret(value: string | null | undefined, allowEmpty = true): boolean {
  const trimmed = (value ?? '').trim();
  if (trimmed === '') return allowEmpty;
  return trimmed === '[REDACTED]' || /^\*+$/.test(trimmed);
}

export function defaultTaskConcurrency(driver?: DriverKey, vendor?: string): number {
  if (isNutstoreWebDAV(driver, vendor)) return 1;
  if (driver && ['mega', 'quark', 'uc', 'pan115', 'wopan', 'aliyundrive', 'huaweidrive', 'wps'].includes(driver)) return 2;
  return 3;
}
