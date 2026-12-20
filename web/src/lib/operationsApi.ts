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

export interface NotificationChannel {
  enabled: boolean;
  credential?: string;
  configured?: boolean;
  sender?: string;
  recipient?: string;
  address?: string;
  username?: string;
}

export interface NotificationSettings {
  enabled: boolean;
  events: Record<string, boolean>;
  channels: Record<string, NotificationChannel>;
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
  getNotificationSettings: (signal?: AbortSignalArg) =>
    request<NotificationSettings>('api/v1/system/notification-settings', { signal: unwrapSignal(signal) }),
  saveNotificationSettings: (settings: NotificationSettings) =>
    request<NotificationSettings>('api/v1/system/notification-settings', { method: 'PUT', body: JSON.stringify(settings) }),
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
