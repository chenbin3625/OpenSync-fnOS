import { create } from 'zustand';
import { apiUrl, wsUrl, type ActiveTransfer, type TaskScanProgress, type TaskTransferProgress, type TransferSnapshot } from './api.ts';

export interface WSEventFrame {
  type: string;
  timestamp: number;
  payload: Record<string, unknown>;
}

export interface WSAlert {
  id: number;
  key?: string;
  type: string;
  code?: string;
  message: string;
  timestamp: number;
}

export interface SpeedSample {
  ts: number;
  upBps: number;
  downBps: number;
}

interface WSState {
  status: 'connecting' | 'connected' | 'disconnected';
  socket: WebSocket | null;
  transferSnapshot: TransferSnapshot;
  speedHistory: SpeedSample[];
  lastAlert: WSAlert | null;
  alertQueue: WSAlert[];
  taskStateRevision: number;
  conflictRevision: number;
  auditRevision: number;
  connect: () => void;
  disconnect: () => void;
  clearAlert: () => void;
}

const EMPTY_SNAPSHOT: TransferSnapshot = {
  upload_bps: 0,
  download_bps: 0,
  transfers: [],
  task_progress: [],
  scan_progress: [],
};

const MAX_SPEED_SAMPLES = 60;
const MAX_ALERT_QUEUE = 100;
const INITIAL_SEED_SAMPLES = 20;
const RECONNECT_BASE_MS = 3000;
const RECONNECT_MAX_MS = 30_000;
const WS_TICKET_TIMEOUT_MS = 10_000;

let reconnectTimer: ReturnType<typeof setTimeout> | null = null;
let reconnectAttempts = 0;
let shouldReconnect = false;
let lifecycleBound = false;
let alertSeq = 0;
let connectSeq = 0;
let pendingTicketAbort: AbortController | null = null;

function abortPendingTicket(): void {
  if (pendingTicketAbort) {
    pendingTicketAbort.abort();
    pendingTicketAbort = null;
  }
}

async function requestWSTicket(signal?: AbortSignal): Promise<{ ticket: string | null; fallback: boolean }> {
  if (typeof fetch !== 'function') {
    return { ticket: null, fallback: true };
  }
  const fetchSignal =
    signal && typeof AbortSignal !== 'undefined' && typeof AbortSignal.timeout === 'function' && typeof AbortSignal.any === 'function'
      ? AbortSignal.any([signal, AbortSignal.timeout(WS_TICKET_TIMEOUT_MS)])
      : signal;
  const resp = await fetch(apiUrl('api/v1/ws/ticket'), {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: '{}',
    credentials: 'same-origin',
    cache: 'no-store',
    signal: fetchSignal,
  });
  if (resp.status === 404 || resp.status === 405) {
    return { ticket: null, fallback: true };
  }
  if (!resp.ok) {
    throw new Error(`HTTP ${resp.status}`);
  }
  const payload = (await resp.json()) as { data?: { ticket?: unknown } } | null;
  const rawTicket = payload?.data?.ticket;
  const ticket = typeof rawTicket === 'string' ? rawTicket.trim() : '';
  if (!ticket) {
    throw new Error('missing ws ticket');
  }
  return { ticket, fallback: false };
}

function isDocumentHidden(): boolean {
  return typeof document !== 'undefined' && Boolean(document.hidden);
}

function clearReconnectTimer(): void {
  if (reconnectTimer !== null) {
    clearTimeout(reconnectTimer);
    reconnectTimer = null;
  }
}

function nextReconnectDelayMs(): number {
  const attempt = reconnectAttempts;
  reconnectAttempts += 1;
  if (attempt === 0) {
    return RECONNECT_BASE_MS;
  }
  const base = Math.min(RECONNECT_MAX_MS, RECONNECT_BASE_MS * Math.pow(2, attempt));
  const jitter = Math.floor(Math.random() * 500);
  return Math.min(RECONNECT_MAX_MS, base + jitter);
}

function normalizeTimestampMs(raw: number | undefined, fallback: number): number {
  if (!raw || !Number.isFinite(raw) || raw <= 0) {
    return fallback;
  }
  return raw < 1e12 ? raw * 1000 : raw;
}

function createInitialSpeedHistory(): SpeedSample[] {
  const now = Date.now();
  return Array.from({ length: INITIAL_SEED_SAMPLES }, (_, idx) => ({
    ts: now - (INITIAL_SEED_SAMPLES - 1 - idx) * 2000,
    upBps: 0,
    downBps: 0,
  }));
}

function isLastSampleZero(history: SpeedSample[]): boolean {
  if (history.length === 0) return false;
  const last = history[history.length - 1];
  return last.upBps === 0 && last.downBps === 0;
}

function appendSpeedSample(history: SpeedSample[], sample: SpeedSample): SpeedSample[] {
  const normalized: SpeedSample = {
    ts: normalizeTimestampMs(sample.ts, Date.now()),
    upBps: Math.max(0, Number.isFinite(sample.upBps) ? sample.upBps : 0),
    downBps: Math.max(0, Number.isFinite(sample.downBps) ? sample.downBps : 0),
  };
  const next = [...history, normalized];
  if (next.length > MAX_SPEED_SAMPLES) {
    return next.slice(next.length - MAX_SPEED_SAMPLES);
  }
  return next;
}

function isValidEventFrame(value: unknown): value is WSEventFrame {
  if (!value || typeof value !== 'object' || Array.isArray(value)) {
    return false;
  }
  const candidate = value as Record<string, unknown>;
  if (typeof candidate.type !== 'string' || !candidate.type) {
    return false;
  }
  if (
    candidate.payload !== undefined &&
    (candidate.payload === null || typeof candidate.payload !== 'object' || Array.isArray(candidate.payload))
  ) {
    return false;
  }
  return true;
}

function isSnapshotIdle(snapshot: TransferSnapshot): boolean {
  return (
    snapshot.upload_bps === 0 &&
    snapshot.download_bps === 0 &&
    snapshot.transfers.length === 0 &&
    (snapshot.task_progress?.length ?? 0) === 0 &&
    (snapshot.scan_progress?.length ?? 0) === 0
  );
}

function parseTransferSnapshot(payload: Record<string, unknown> | undefined): TransferSnapshot {
  if (!payload || typeof payload !== 'object') {
    return EMPTY_SNAPSHOT;
  }
  const rawTransfers = Array.isArray(payload.transfers) ? payload.transfers : [];
  const transfers: ActiveTransfer[] = rawTransfers
    .filter((item): item is Record<string, unknown> => Boolean(item && typeof item === 'object'))
    .map((item) => ({
      task_id: String(item.task_id ?? ''),
      rel_path: String(item.rel_path ?? ''),
      direction: item.direction === 'download' ? 'download' : 'upload',
      bytes_done: Number(item.bytes_done ?? 0) || 0,
      bytes_total: Number(item.bytes_total ?? 0) || 0,
      speed_bps: Number(item.speed_bps ?? 0) || 0,
      eta_sec: Number(item.eta_sec ?? 0) || 0,
    }));

  const rawTaskProgress = Array.isArray(payload.task_progress) ? payload.task_progress : [];
  const taskProgress: TaskTransferProgress[] = rawTaskProgress
    .filter((item): item is Record<string, unknown> => Boolean(item && typeof item === 'object'))
    .map((item) => ({
      task_id: String(item.task_id ?? ''),
      direction: item.direction === 'download' ? 'download' : 'upload',
      files_done: Number(item.files_done ?? 0) || 0,
      files_total: Number(item.files_total ?? 0) || 0,
      bytes_done: Number(item.bytes_done ?? 0) || 0,
      bytes_total: Number(item.bytes_total ?? 0) || 0,
    }));

  const rawScanProgress = Array.isArray(payload.scan_progress) ? payload.scan_progress : [];
  const scanProgress: TaskScanProgress[] = rawScanProgress
    .filter((item): item is Record<string, unknown> => Boolean(item && typeof item === 'object'))
    .map((item) => ({
      task_id: String(item.task_id ?? ''),
      phase: String(item.phase ?? ''),
      message: typeof item.message === 'string' && item.message ? item.message : undefined,
      pages: typeof item.pages === 'number' && Number.isFinite(item.pages) ? item.pages : undefined,
      dirs: typeof item.dirs === 'number' && Number.isFinite(item.dirs) ? item.dirs : undefined,
      items: typeof item.items === 'number' && Number.isFinite(item.items) ? item.items : undefined,
      updated_at: typeof item.updated_at === 'number' && Number.isFinite(item.updated_at) ? item.updated_at : undefined,
    }))
    .filter((item) => Boolean(item.task_id));

  return {
    upload_bps: Number(payload.upload_bps ?? 0) || 0,
    download_bps: Number(payload.download_bps ?? 0) || 0,
    transfers,
    task_progress: taskProgress,
    scan_progress: scanProgress,
  };
}

function buildAlertMessage(type: string, payload: Record<string, unknown> | undefined): string {
  const p = payload ?? {};
  const direct = p.message ?? p.error ?? p.reason ?? p.detail;
  if (typeof direct === 'string' && direct.trim()) {
    const prefix =
      typeof p.remote_name === 'string' && p.remote_name.trim()
        ? `[${p.remote_name.trim()}] `
        : typeof p.local_path === 'string' && p.local_path.trim()
          ? `[${p.local_path.trim()}] `
          : typeof p.task_name === 'string' && p.task_name.trim()
            ? `[${p.task_name.trim()}] `
            : '';
    return `${prefix}${direct.trim()}`;
  }
  if (type === 'remote.alert') {
    const remoteId = typeof p.remote_id === 'string' ? p.remote_id : '';
    return remoteId ? `网盘 ${remoteId} 凭据或连接异常，请检查状态` : '网盘连接异常，请检查凭据或网络状态';
  }
  return '收到同步告警事件';
}

function buildAlertKey(type: string, payload: Record<string, unknown> | undefined): string {
  const p = payload ?? {};
  if (type === 'remote.alert') {
    const remoteId = typeof p.remote_id === 'string' ? p.remote_id.trim() : '';
    return `ws-remote-alert:${remoteId || 'default'}`;
  }
  const code = typeof p.code === 'string' ? p.code.trim() : '';
  const taskId = typeof p.task_id === 'string' ? p.task_id.trim() : '';
  return `ws-system-alert:${code || type}:${taskId || 'global'}`;
}

function scheduleReconnect(connectFn: () => void): void {
  if (!shouldReconnect || isDocumentHidden()) {
    return;
  }
  clearReconnectTimer();
  const delay = nextReconnectDelayMs();
  reconnectTimer = setTimeout(() => {
    reconnectTimer = null;
    if (shouldReconnect && !isDocumentHidden()) {
      connectFn();
    }
  }, delay);
}

const handleVisibilityChange = () => {
  if (!shouldReconnect) return;
  if (isDocumentHidden()) {
    connectSeq += 1;
    abortPendingTicket();
    clearReconnectTimer();
    const state = useWSStore.getState();
    const existing = state.socket;
    if (existing && (existing.readyState === WebSocket.OPEN || existing.readyState === WebSocket.CONNECTING)) {
      useWSStore.setState({ socket: null, status: 'disconnected' });
      existing.close();
    } else if (state.status !== 'disconnected') {
      useWSStore.setState({ socket: null, status: 'disconnected' });
    }
    return;
  }
  reconnectAttempts = 0;
  useWSStore.getState().connect();
};

const handleOnline = () => {
  if (!shouldReconnect || isDocumentHidden()) return;
  reconnectAttempts = 0;
  useWSStore.getState().connect();
};

function bindLifecycleListeners(): void {
  if (lifecycleBound) return;
  if (typeof document !== 'undefined' && typeof document.addEventListener === 'function') {
    document.addEventListener('visibilitychange', handleVisibilityChange);
  }
  if (typeof window !== 'undefined' && typeof window.addEventListener === 'function') {
    window.addEventListener('online', handleOnline);
  }
  lifecycleBound = true;
}

function unbindLifecycleListeners(): void {
  if (!lifecycleBound) return;
  if (typeof document !== 'undefined' && typeof document.removeEventListener === 'function') {
    document.removeEventListener('visibilitychange', handleVisibilityChange);
  }
  if (typeof window !== 'undefined' && typeof window.removeEventListener === 'function') {
    window.removeEventListener('online', handleOnline);
  }
  lifecycleBound = false;
}

export const useWSStore = create<WSState>((set, get) => ({
  status: 'disconnected',
  socket: null,
  transferSnapshot: EMPTY_SNAPSHOT,
  speedHistory: createInitialSpeedHistory(),
  lastAlert: null,
  alertQueue: [],
  taskStateRevision: 0,
  conflictRevision: 0,
  auditRevision: 0,

  connect: () => {
    shouldReconnect = true;
    bindLifecycleListeners();
    clearReconnectTimer();

    if (isDocumentHidden()) {
      return;
    }

    const existing = get().socket;
    if (existing && (existing.readyState === WebSocket.OPEN || existing.readyState === WebSocket.CONNECTING)) {
      return;
    }

    abortPendingTicket();
    const seq = ++connectSeq;
    // Clear any CLOSING socket reference before awaiting the ticket so stale events cannot fire.
    set({ status: 'connecting', socket: null });

    const openSocket = (targetUrl: string) => {
      if (!shouldReconnect || isDocumentHidden() || seq !== connectSeq) {
        return;
      }
      const current = get().socket;
      if (current && (current.readyState === WebSocket.OPEN || current.readyState === WebSocket.CONNECTING)) {
        return;
      }

      let ws: WebSocket;
      try {
        ws = new WebSocket(targetUrl);
      } catch {
        set({ status: 'disconnected', socket: null });
        scheduleReconnect(() => get().connect());
        return;
      }
      set({ socket: ws });

      ws.onopen = () => {
        if (get().socket !== ws) return;
        reconnectAttempts = 0;
        set({ status: 'connected' });
      };

      ws.onmessage = (evt) => {
        if (get().socket !== ws) return;
        try {
          const parsed: unknown = JSON.parse(evt.data);
          if (!isValidEventFrame(parsed)) return;
          const frame = parsed;
          const now = Date.now();
          const frameTs = normalizeTimestampMs(frame.timestamp, now);

          if (frame.type === 'transfer.snapshot') {
            const snapshot = parseTransferSnapshot(frame.payload);
            set((state) => {
              const idle = isSnapshotIdle(snapshot);
              const prevIdle = isSnapshotIdle(state.transferSnapshot);
              if (idle && prevIdle && isLastSampleZero(state.speedHistory)) {
                return state;
              }
              const noBandwidth =
                snapshot.upload_bps === 0 &&
                snapshot.download_bps === 0 &&
                snapshot.transfers.length === 0 &&
                isLastSampleZero(state.speedHistory);
              return {
                transferSnapshot: snapshot,
                speedHistory: noBandwidth
                  ? state.speedHistory
                  : appendSpeedSample(state.speedHistory, {
                      ts: frameTs,
                      upBps: snapshot.upload_bps,
                      downBps: snapshot.download_bps,
                    }),
              };
            });
            return;
          }

          if (frame.type === 'system.heartbeat') {
            set((state) => {
              const hasActive = state.transferSnapshot.transfers.length > 0;
              const upBps = hasActive ? state.transferSnapshot.upload_bps : 0;
              const downBps = hasActive ? state.transferSnapshot.download_bps : 0;
              if (upBps === 0 && downBps === 0 && isLastSampleZero(state.speedHistory)) {
                return state;
              }
              return {
                speedHistory: appendSpeedSample(state.speedHistory, {
                  ts: frameTs,
                  upBps,
                  downBps,
                }),
              };
            });
            return;
          }

          if (frame.type === 'task.state') {
            set((state) => ({
              taskStateRevision: state.taskStateRevision + 1,
            }));
            return;
          }

          if (frame.type === 'conflict.new') {
            set((state) => ({
              conflictRevision: state.conflictRevision + 1,
            }));
            return;
          }

          if (frame.type === 'audit.state') {
            set((state) => ({
              auditRevision: state.auditRevision + 1,
            }));
            return;
          }

          if (frame.type === 'remote.alert' || frame.type === 'system.alert') {
            alertSeq += 1;
            const alert: WSAlert = {
              id: alertSeq,
              key: buildAlertKey(frame.type, frame.payload),
              type: frame.type,
              code: typeof frame.payload?.code === 'string' ? frame.payload.code : undefined,
              message: buildAlertMessage(frame.type, frame.payload),
              timestamp: frameTs,
            };
            set((state) => {
              const queue = [...state.alertQueue, alert].slice(-MAX_ALERT_QUEUE);
              const current = state.lastAlert && queue.some((item) => item.id === state.lastAlert?.id)
                ? state.lastAlert
                : queue[0] ?? null;
              return { alertQueue: queue, lastAlert: current };
            });
          }
        } catch {
          // ignore malformed frames
        }
      };

      ws.onclose = () => {
        if (get().socket !== ws) return;
        set({
          status: 'disconnected',
          socket: null,
        });
        scheduleReconnect(() => get().connect());
      };

      ws.onerror = () => {
        if (get().socket !== ws) return;
        ws.close();
      };
    };

    const controller = typeof AbortController !== 'undefined' ? new AbortController() : null;
    pendingTicketAbort = controller;
    void requestWSTicket(controller?.signal)
      .then(({ ticket, fallback }) => {
        if (pendingTicketAbort === controller) {
          pendingTicketAbort = null;
        }
        if (!shouldReconnect || isDocumentHidden() || seq !== connectSeq) {
          return;
        }
        if (ticket) {
          openSocket(wsUrl(`api/v1/ws?ticket=${encodeURIComponent(ticket)}`));
          return;
        }
        if (fallback) {
          openSocket(wsUrl('api/v1/ws'));
          return;
        }
        set({ status: 'disconnected', socket: null });
        scheduleReconnect(() => get().connect());
      })
      .catch(() => {
        if (pendingTicketAbort === controller) {
          pendingTicketAbort = null;
        }
        if (!shouldReconnect || isDocumentHidden() || seq !== connectSeq) {
          return;
        }
        set({ status: 'disconnected', socket: null });
        scheduleReconnect(() => get().connect());
      });
  },

  disconnect: () => {
    shouldReconnect = false;
    reconnectAttempts = 0;
    connectSeq += 1;
    abortPendingTicket();
    clearReconnectTimer();
    unbindLifecycleListeners();
    const existing = get().socket;
    set({ socket: null, status: 'disconnected' });
    if (existing && (existing.readyState === WebSocket.OPEN || existing.readyState === WebSocket.CONNECTING)) {
      existing.close();
    }
  },

  clearAlert: () => {
    set((state) => {
      const [, ...rest] = state.alertQueue;
      return { alertQueue: rest, lastAlert: rest[0] ?? null };
    });
  },
}));
