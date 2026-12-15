import { create } from 'zustand';
import { wsUrl, type ActiveTransfer, type TaskTransferProgress, type TransferSnapshot } from './api.ts';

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
  transferUpdatedAt: number | null;
  speedHistory: SpeedSample[];
  lastAlert: WSAlert | null;
  alertQueue: WSAlert[];
  taskStateRevision: number;
  conflictRevision: number;
  auditRevision: number;
  connect: () => void;
  setTransferSnapshot: (snapshot: TransferSnapshot) => void;
  clearAlert: () => void;
}

const EMPTY_SNAPSHOT: TransferSnapshot = {
  upload_bps: 0,
  download_bps: 0,
  transfers: [],
  task_progress: [],
};

const MAX_SPEED_SAMPLES = 60;
const MAX_ALERT_QUEUE = 100;
const INITIAL_SEED_SAMPLES = 20;

let reconnectTimer: ReturnType<typeof setTimeout> | null = null;
let alertSeq = 0;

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

  return {
    upload_bps: Number(payload.upload_bps ?? 0) || 0,
    download_bps: Number(payload.download_bps ?? 0) || 0,
    transfers,
    task_progress: taskProgress,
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
  if (type === 'conflict.new') {
    const relPath = typeof p.rel_path === 'string' ? p.rel_path : '';
    return relPath ? `检测到新文件冲突：${relPath}` : '检测到新的文件同步冲突';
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

export const useWSStore = create<WSState>((set, get) => ({
  status: 'disconnected',
  socket: null,
  transferSnapshot: EMPTY_SNAPSHOT,
  transferUpdatedAt: null,
  speedHistory: createInitialSpeedHistory(),
  lastAlert: null,
  alertQueue: [],
  taskStateRevision: 0,
  conflictRevision: 0,
  auditRevision: 0,

  connect: () => {
    if (reconnectTimer !== null) {
      clearTimeout(reconnectTimer);
      reconnectTimer = null;
    }

    const existing = get().socket;
    if (existing && (existing.readyState === WebSocket.OPEN || existing.readyState === WebSocket.CONNECTING)) {
      return;
    }

    set({ status: 'connecting' });
    let ws: WebSocket;
    try {
      ws = new WebSocket(wsUrl('api/v1/ws'));
    } catch {
      set({ status: 'disconnected', socket: null });
      reconnectTimer = setTimeout(() => {
        reconnectTimer = null;
        get().connect();
      }, 3000);
      return;
    }
    set({ socket: ws });

    ws.onopen = () => {
      if (get().socket !== ws) return;
      set({ status: 'connected' });
    };

    ws.onmessage = (evt) => {
      if (get().socket !== ws) return;
      try {
        const frame = JSON.parse(evt.data) as WSEventFrame;
        const now = Date.now();
        const frameTs = normalizeTimestampMs(frame.timestamp, now);

        if (frame.type === 'transfer.snapshot') {
          const snapshot = parseTransferSnapshot(frame.payload);
          set((state) => ({
            transferSnapshot: snapshot,
            transferUpdatedAt: frameTs,
            speedHistory: appendSpeedSample(state.speedHistory, {
              ts: frameTs,
              upBps: snapshot.upload_bps,
              downBps: snapshot.download_bps,
            }),
          }));
          return;
        }

        if (frame.type === 'system.heartbeat') {
          set((state) => {
            const hasActive = state.transferSnapshot.transfers.length > 0;
            return {
              speedHistory: appendSpeedSample(state.speedHistory, {
                ts: frameTs,
                upBps: hasActive ? state.transferSnapshot.upload_bps : 0,
                downBps: hasActive ? state.transferSnapshot.download_bps : 0,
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
          const alert = {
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
      if (reconnectTimer !== null) {
        clearTimeout(reconnectTimer);
      }
      reconnectTimer = setTimeout(() => {
        reconnectTimer = null;
        get().connect();
      }, 3000);
    };

    ws.onerror = () => {
      if (get().socket !== ws) return;
      ws.close();
    };
  },

  setTransferSnapshot: (snapshot) => {
    const now = Date.now();
    set((state) => ({
      transferSnapshot: snapshot,
      transferUpdatedAt: now,
      speedHistory: appendSpeedSample(state.speedHistory, {
        ts: now,
        upBps: snapshot.upload_bps,
        downBps: snapshot.download_bps,
      }),
    }));
  },

  clearAlert: () => {
    set((state) => {
      const [, ...rest] = state.alertQueue;
      return { alertQueue: rest, lastAlert: rest[0] ?? null };
    });
  },
}));
