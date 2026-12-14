import { request } from './api';

export interface TrashItem {
  path: string;
  original_path?: string;
  deleted_at: number;
  expires_at: number;
  size: number;
  version: string;
}

interface TrashPage {
  items: TrashItem[];
  total: number;
  limit: number;
  offset: number;
}

export interface TrashRestoreResult {
  path: string;
  target?: string;
  error?: string;
}

interface CapacityReading {
  available_bytes: number | null;
  reserved_bytes: number;
  reason?: string;
}

interface TransferCapacity {
  download: CapacityReading;
  spool: CapacityReading;
  cloud: CapacityReading;
}

export const transferSafetyApi = {
  trash(task: string, query: string, offset: number, signal?: AbortSignal) {
    const params = new URLSearchParams({ q: query, offset: String(offset) });
    return request<TrashPage>(`api/v1/tasks/${encodeURIComponent(task)}/trash?${params}`, { signal });
  },
  restore(task: string, items: TrashItem[], destination: string, confirmMirror: boolean, signal: AbortSignal) {
    return request<TrashRestoreResult[]>(`api/v1/tasks/${encodeURIComponent(task)}/trash/restore`, {
      method: 'POST',
      signal,
      body: JSON.stringify({ items: items.map(({ path, version }) => ({ path, version })), destination, confirm_mirror: confirmMirror }),
    });
  },
  capacity(task: string, signal?: AbortSignal) {
    return request<TransferCapacity>(`api/v1/tasks/${encodeURIComponent(task)}/capacity`, { signal });
  },
};
