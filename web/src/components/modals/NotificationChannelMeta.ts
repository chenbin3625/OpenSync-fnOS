export const EVENT_LABELS: Record<string, string> = {
  credential_expired: '认证失败',
  credential_expiring: '凭据临近到期',
  remote_error: '连接异常',
  task_error: '同步失败',
  circuit_open: '删除待确认',
  conflicts: '待处理冲突',
  capacity: '空间不足',
  stale_sync: '长期未成功',
  watch_degraded: '监听降级',
  backup_failed: '备份失败',
  daily_summary: '每日摘要',
};

export const EVENT_KEYS: string[] = Object.keys(EVENT_LABELS);

export const EVENT_GROUPS: Array<{ id: string; label: string; keys: string[] }> = [
  { id: 'auth', label: '连接与认证', keys: ['credential_expired', 'credential_expiring', 'remote_error'] },
  { id: 'sync', label: '同步与数据', keys: ['task_error', 'circuit_open', 'conflicts', 'capacity'] },
  { id: 'health', label: '健康与报告', keys: ['stale_sync', 'watch_degraded', 'backup_failed', 'daily_summary'] },
];

export const CRITICAL_EVENT_KEYS: string[] = [
  'credential_expired',
  'task_error',
  'circuit_open',
  'capacity',
  'backup_failed',
];

export const CATEGORY_LABELS: Record<string, string> = {
  im: '国内即时通讯',
  push: '移动与即时推送',
  email: '电子邮件',
  webhook: '通用 Webhook',
};

export const CATEGORY_ORDER: string[] = ['im', 'push', 'email', 'webhook'];

export const POPULAR_CHANNEL_TYPES: string[] = [
  'dingtalk',
  'feishu',
  'wecom',
  'telegram',
  'bark',
  'smtp',
  'webhook',
];

export interface ChannelVisualMeta {
  short: string;
  color: string;
  bg: string;
  tagColor: 'blue' | 'cyan' | 'green' | 'indigo' | 'orange' | 'purple' | 'red' | 'teal' | 'violet' | 'grey';
}

export const CHANNEL_VISUAL_META: Record<string, ChannelVisualMeta> = {
  dingtalk: { short: '钉', color: '#1677ff', bg: 'rgba(22, 119, 255, 0.12)', tagColor: 'blue' },
  feishu: { short: '飞', color: '#00b2a9', bg: 'rgba(0, 178, 169, 0.12)', tagColor: 'cyan' },
  wecom: { short: '企', color: '#1aad19', bg: 'rgba(26, 173, 25, 0.12)', tagColor: 'green' },
  wecom_app: { short: '应', color: '#0d9488', bg: 'rgba(13, 148, 136, 0.12)', tagColor: 'teal' },
  telegram: { short: 'TG', color: '#26a5e4', bg: 'rgba(38, 165, 228, 0.12)', tagColor: 'blue' },
  bark: { short: 'B', color: '#e5484d', bg: 'rgba(229, 72, 77, 0.12)', tagColor: 'red' },
  serverchan: { short: '酱', color: '#f59e0b', bg: 'rgba(245, 158, 11, 0.12)', tagColor: 'orange' },
  pushplus: { short: 'P+', color: '#7c3aed', bg: 'rgba(124, 58, 237, 0.12)', tagColor: 'purple' },
  gotify: { short: 'G', color: '#4f46e5', bg: 'rgba(79, 70, 229, 0.12)', tagColor: 'indigo' },
  ntfy: { short: 'N', color: '#059669', bg: 'rgba(5, 150, 105, 0.12)', tagColor: 'teal' },
  smtp: { short: '@', color: '#6d28d9', bg: 'rgba(109, 40, 217, 0.12)', tagColor: 'violet' },
  webhook: { short: '{}', color: '#475569', bg: 'rgba(71, 85, 105, 0.12)', tagColor: 'grey' },
};

export function getChannelVisualMeta(type: string): ChannelVisualMeta {
  const key = String(type ?? '').trim();
  if (Object.prototype.hasOwnProperty.call(CHANNEL_VISUAL_META, key)) {
    return CHANNEL_VISUAL_META[key];
  }
  return {
    short: key.slice(0, 2).toUpperCase() || 'CH',
    color: '#475569',
    bg: 'rgba(71, 85, 105, 0.12)',
    tagColor: 'grey',
  };
}

export type ProxyMode = 'inherit' | 'direct' | 'custom';

export function parseProxyMode(proxyUrl?: string): { mode: ProxyMode; customUrl: string } {
  const trimmed = (proxyUrl ?? '').trim();
  if (!trimmed) return { mode: 'inherit', customUrl: '' };
  if (trimmed.toLowerCase() === 'direct') return { mode: 'direct', customUrl: '' };
  return { mode: 'custom', customUrl: trimmed };
}

export function serializeProxyMode(mode: ProxyMode, customUrl: string): string {
  if (mode === 'inherit') return '';
  if (mode === 'direct') return 'direct';
  return customUrl.trim();
}

export function isGlobalSettingsEqual(
  a: { enabled: boolean; events: Record<string, boolean> },
  b: { enabled: boolean; events: Record<string, boolean> },
): boolean {
  if (a.enabled !== b.enabled) return false;
  const keys = new Set([...EVENT_KEYS, ...Object.keys(a.events ?? {}), ...Object.keys(b.events ?? {})]);
  for (const key of keys) {
    if (Boolean(a.events?.[key]) !== Boolean(b.events?.[key])) return false;
  }
  return true;
}

export function countEnabledEvents(events: Record<string, boolean> | null | undefined): number {
  if (!events) return 0;
  return Object.values(events).filter(Boolean).length;
}

export function formatProxyBadge(
  proxyUrl?: string,
  supportsProxy = true,
): { label: string; color: 'grey' | 'blue' | 'violet' } {
  if (!supportsProxy) return { label: '直连 SMTP', color: 'grey' };
  const { mode } = parseProxyMode(proxyUrl);
  if (mode === 'direct') return { label: '直连', color: 'grey' };
  if (mode === 'inherit') return { label: '跟随全局代理', color: 'blue' };
  return { label: '自定义代理', color: 'violet' };
}
