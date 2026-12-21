import { apiUrl, request, unwrapSignal, type AbortSignalArg, type TodayStats } from './api';

export interface NotificationEvent {
  id: string;
  event_type: string;
  event_key: string;
  title: string;
  message: string;
  status: string;
  created_at: number;
  updated_at: number;
  read_at?: number;
}

export interface PendingItem {
  id: string;
  kind: string;
  title: string;
  message: string;
  created_at: number;
  remote_id?: string;
  task_id?: string;
}

export interface NotificationFieldOption {
  label: string;
  value: string;
}

export type NotificationFieldInputType =
  | 'text'
  | 'password'
  | 'url'
  | 'select'
  | 'switch'
  | 'number';

export interface NotificationFieldSchema {
  key: string;
  label: string;
  input_type: NotificationFieldInputType;
  secret: boolean;
  required: boolean;
  default_value?: string;
  placeholder?: string;
  help?: string;
  options?: NotificationFieldOption[];
  group?: 'basic' | 'security' | 'advanced' | string;
}

export interface NotificationProviderMeta {
  type: string;
  name: string;
  category: 'im' | 'push' | 'email' | 'webhook' | string;
  description: string;
  supports_proxy: boolean;
  default_proxy_mode: 'direct' | 'inherit' | string;
  fields: NotificationFieldSchema[];
}

export interface NotificationGlobalSettings {
  enabled: boolean;
  events: Record<string, boolean>;
}

export interface NotificationChannelItem {
  id: string;
  name: string;
  type: string;
  enabled: boolean;
  config: Record<string, string>;
  secret_status: Record<string, boolean>;
  events: Record<string, boolean> | null;
  proxy_url: string;
  sort_order: number;
  last_success_at: number;
  last_error_at: number;
  last_error: string;
  pending_count: number;
  created_at: number;
  updated_at: number;
}

export interface NotificationChannelUpsertPayload {
  name: string;
  type: string;
  enabled: boolean;
  config: Record<string, string>;
  secrets?: Record<string, string>;
  clear_secrets?: string[];
  events: Record<string, boolean> | null;
  proxy_url: string;
  sort_order?: number;
}

export interface NotificationChannelDraftTestPayload {
  id?: string;
  type: string;
  config: Record<string, string>;
  secrets?: Record<string, string>;
  clear_secrets?: string[];
  proxy_url: string;
}

export interface NotificationDeliveryItem {
  event_id: string;
  channel: string;
  channel_name?: string;
  phase: string;
  event_type: string;
  title: string;
  message: string;
  due_at: number;
  attempts: number;
  last_error: string;
  event_created_at: number;
}

export interface HealthTask {
  task_id: string;
  remote_id: string;
  status: string;
  enabled: boolean;
  last_success_at: number;
  last_success_known: boolean;
  consecutive_failures: number;
  pending_count: number | null;
  long_time_without_sync: boolean;
  last_error?: string;
}

export interface HealthReport {
  generated_at: number;
  tasks: HealthTask[];
  total_tasks: number;
  healthy_tasks: number;
  pending_count: number;
  long_time_without_sync: number;
  today: TodayStats;
}

export interface CredentialExpiry {
  remote_id: string;
  remote_name: string;
  expires_at: number;
  days_remaining: number;
  status: 'valid' | 'expiring' | 'expired' | string;
  auto_refresh: boolean;
}

export interface AutomaticBackupInfo {
  enabled: boolean;
  path: string;
  interval_hours: number;
  retain: number;
  last_success_at: number;
  last_export_at: number;
  passphrase_configured: boolean;
  changed_since_export: boolean | null;
  changed_since_backup: boolean | null;
  last_error?: string;
  backups: Array<{ id: string; path: string; size_bytes: number; checksum: string; created_at: number }>;
}

export const operationsApi = {
  getCenterHistory: (signal?: AbortSignalArg) =>
    request<{ items: NotificationEvent[]; open_count: number }>('api/v1/notifications?view=center-history', { signal: unwrapSignal(signal) }),
  markNotificationsRead: (ids: string[]) =>
    request<{ read: number }>('api/v1/notifications/read', { method: 'POST', body: JSON.stringify({ ids }) }),
  getNotificationProviders: (signal?: AbortSignalArg) =>
    request<NotificationProviderMeta[]>('api/v1/system/notification-providers', { signal: unwrapSignal(signal) }),
  getNotificationSettings: (signal?: AbortSignalArg) =>
    request<NotificationGlobalSettings>('api/v1/system/notification-settings', { signal: unwrapSignal(signal) }),
  saveNotificationSettings: (settings: NotificationGlobalSettings) =>
    request<NotificationGlobalSettings>('api/v1/system/notification-settings', { method: 'PUT', body: JSON.stringify(settings) }),
  listNotificationChannels: (signal?: AbortSignalArg) =>
    request<NotificationChannelItem[]>('api/v1/system/notification-channels', { signal: unwrapSignal(signal) }),
  createNotificationChannel: (payload: NotificationChannelUpsertPayload) =>
    request<NotificationChannelItem>('api/v1/system/notification-channels', { method: 'POST', body: JSON.stringify(payload) }),
  updateNotificationChannel: (id: string, payload: NotificationChannelUpsertPayload) =>
    request<NotificationChannelItem>(`api/v1/system/notification-channels/${encodeURIComponent(id)}`, { method: 'PUT', body: JSON.stringify(payload) }),
  deleteNotificationChannel: (id: string) =>
    request<{ deleted: boolean }>(`api/v1/system/notification-channels/${encodeURIComponent(id)}`, { method: 'DELETE' }),
  testNotificationChannel: (id: string) =>
    request<{ ok: boolean; channel: string; message: string }>(`api/v1/system/notification-channels/${encodeURIComponent(id)}/test`, { method: 'POST' }),
  testNotificationChannelDraft: (payload: NotificationChannelDraftTestPayload) =>
    request<{ ok: boolean; channel: string; message: string }>('api/v1/system/notification-channels/test', { method: 'POST', body: JSON.stringify(payload) }),
  listNotificationDeliveries: (signal?: AbortSignalArg) =>
    request<NotificationDeliveryItem[]>('api/v1/system/notification-deliveries', { signal: unwrapSignal(signal) }),
  retryNotificationDeliveries: (payload?: { event_id?: string; channel?: string; phase?: string }) =>
    request<{ retried: number }>('api/v1/system/notification-deliveries/retry', { method: 'POST', body: JSON.stringify(payload ?? {}) }),
  clearFailedNotificationDeliveries: () =>
    request<{ cleared: number }>('api/v1/system/notification-deliveries', { method: 'DELETE' }),
  testNotification: (channel: string) =>
    request<{ ok: boolean; channel: string; message: string }>('api/v1/system/notification-test', { method: 'POST', body: JSON.stringify({ channel }) }),
  getHealthReport: (signal?: AbortSignalArg) =>
    request<HealthReport>('api/v1/system/health', { signal: unwrapSignal(signal) }),
  getPendingCenter: (signal?: AbortSignalArg) =>
    request<{ items: PendingItem[]; count: number; generated_at: number }>('api/v1/system/pending', { signal: unwrapSignal(signal) }),
  getCredentialExpiry: (signal?: AbortSignalArg) =>
    request<CredentialExpiry[]>('api/v1/remotes/credential-expiry', { signal: unwrapSignal(signal) }),
  getAutomaticBackup: (signal?: AbortSignalArg) =>
    request<AutomaticBackupInfo>('api/v1/system/config/auto-backup', { signal: unwrapSignal(signal) }),
  saveAutomaticBackup: (payload: { admin_password: string; enabled: boolean; path?: string; interval_hours?: number; retain?: number; passphrase?: string }) =>
    request<{ saved: boolean }>('api/v1/system/config/auto-backup', { method: 'PUT', body: JSON.stringify(payload) }),
  runAutomaticBackup: (admin_password: string) => request<{ id: string; path: string; size_bytes: number; checksum: string; created_at: number }>('api/v1/system/config/auto-backup/run', { method: 'POST', body: JSON.stringify({ admin_password }) }),
  diagnosticsUrl: (privateDetails: boolean) => apiUrl(`api/v1/system/diagnostics?privacy=${privateDetails ? 'local' : 'share'}`),
};
