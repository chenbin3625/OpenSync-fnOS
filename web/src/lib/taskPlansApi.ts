import { apiUrl, request, type SyncActionItem, type TransferLogItem } from './api';

export interface TaskPlanSummary {
  total_operations: number;
  delete_files: number;
  delete_dirs: number;
  transfer_files: number;
  overwrite_files: number;
  transfer_bytes: number;
  unknown_transfers: number;
  cleanup_bytes: number;
  unknown_cleanup: number;
}

export interface TaskPlanItem {
  operation: string;
  direction: string;
  path: string;
  target_path?: string;
  entry_type: string;
  size: number;
  size_known: boolean;
  overwrite?: boolean;
  destination?: string;
  reason?: string;
}

export interface TaskPlanPage {
  id: string;
  created_at: number;
  summary: TaskPlanSummary;
  items: TaskPlanItem[];
  total: number;
  has_more: boolean;
  next_offset?: number;
  directories?: { path: string; count: number }[];
}

export interface DryRunResult {
  plan_id: string;
  summary: TaskPlanSummary;
  files_scanned: number;
  scan_complete: boolean;
  scan_warning?: string;
  circuit_reason?: string;
}

interface FileStatus {
  path: string;
  status: string;
  fresh_at?: number;
  baseline?: { synced_at: number; size: number; remote_size: number };
  last_action?: SyncActionItem;
  last_log?: TransferLogItem & { target_path?: string };
  error?: string;
  filter_reason?: string;
}

const taskURL = (task: string) => `api/v1/tasks/${encodeURIComponent(task)}`;
const planURL = (task: string, plan: string) => `${taskURL(task)}/plans/${encodeURIComponent(plan)}`;

export const taskPlansApi = {
  page: (task: string, plan: string, params: URLSearchParams, signal?: AbortSignal) =>
    request<TaskPlanPage>(`${planURL(task, plan)}?${params}`, { signal }),
  csvURL: (task: string, plan: string, params: URLSearchParams) =>
    apiUrl(`${planURL(task, plan)}?${new URLSearchParams({ ...Object.fromEntries(params), format: 'csv' })}`),
  discard: (task: string, plan: string) => request<boolean>(planURL(task, plan), { method: 'DELETE' }),
  preview: (task: string, signal: AbortSignal) =>
    request<DryRunResult>(`${taskURL(task)}/dry-run`, { method: 'POST', signal }),
  retry: (task: string, logIds: number[]) =>
    request<{ task_id: string; status: string }>(`${taskURL(task)}/actions/retry`, {
      method: 'POST', body: JSON.stringify({ log_ids: logIds }),
    }),
  fileStatus: (task: string, path: string, signal?: AbortSignal) =>
    request<FileStatus>(`${taskURL(task)}/file-status?${new URLSearchParams({ path })}`, { signal }),
};
