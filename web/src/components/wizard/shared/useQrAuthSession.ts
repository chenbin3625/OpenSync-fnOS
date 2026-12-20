import { useCallback, useEffect, useRef, useState } from 'react';

export type QrSessionStatus =
  | 'idle'
  | 'waiting'
  | 'scanned'
  | 'pending'
  | 'slow_down'
  | 'confirmed'
  | 'expired'
  | 'denied'
  | 'error';

export type QrPollOutcome<TConfirm = unknown> =
  | {
      kind: 'continue';
      status?: 'waiting' | 'scanned' | 'pending' | 'slow_down';
      message?: string;
      nextIntervalMs?: number;
    }
  | {
      kind: 'confirmed';
      message?: string;
      nickname?: string;
      data?: TConfirm;
    }
  | {
      kind: 'expired';
      message?: string;
    }
  | {
      kind: 'denied';
      message?: string;
    }
  | {
      kind: 'error';
      message: string;
      fatal?: boolean;
    };

export interface QrStartResponse {
  session_id: string;
  expires_in?: number;
  interval?: number;
}

export interface UseQrAuthSessionOptions<TStart extends QrStartResponse, TPoll, TConfirm = unknown> {
  active: boolean;
  pollIntervalMs?: number;
  defaultExpiresInSec?: number;
  minExpiresInSec?: number;
  immediatePoll?: boolean;
  initialStatus?: 'waiting' | 'pending';
  initialMessage?: string;
  expiredMessage?: string;
  startErrorMessage?: string;
  startSession: () => Promise<TStart>;
  pollSession: (sessionId: string) => Promise<TPoll>;
  cancelSession?: (sessionId: string) => Promise<unknown>;
  evaluatePoll: (result: TPoll) => QrPollOutcome<TConfirm>;
  onStarted?: (session: TStart) => { message?: string; initialStatus?: 'waiting' | 'pending'; pollIntervalMs?: number } | void;
  onConfirmed?: (result: TPoll, data?: TConfirm) => void;
  onExpired?: (reason: 'server' | 'timeout', message: string) => void;
  onDenied?: (message: string) => void;
  onStartError?: (err: unknown, message: string) => void;
  onPollError?: (err: unknown) => { status?: 'waiting' | 'pending' | 'error'; message: string; stop?: boolean };
}

export interface QrAuthSessionController<TStart extends QrStartResponse> {
  session: TStart | null;
  starting: boolean;
  status: QrSessionStatus;
  message: string;
  nickname: string;
  remainingSec: number;
  pollIntervalMs: number;
  start: () => Promise<void>;
  reset: () => void;
  cancelIfWaiting: () => void;
}

function isPollingStatus(status: QrSessionStatus): boolean {
  return (
    status === 'waiting' ||
    status === 'scanned' ||
    status === 'pending' ||
    status === 'slow_down'
  );
}

/**
 * Unified QR / Device-Code polling hook with client-side deadline expiry,
 * in-flight poll serialization, generation guards, and best-effort server cancellation.
 * Status transitions (e.g. waiting -> scanned) do NOT tear down polling intervals.
 */
export function useQrAuthSession<TStart extends QrStartResponse, TPoll, TConfirm = unknown>(
  options: UseQrAuthSessionOptions<TStart, TPoll, TConfirm>,
): QrAuthSessionController<TStart> {
  const {
    active,
    pollIntervalMs: defaultPollIntervalMs = 2200,
    defaultExpiresInSec = 180,
    minExpiresInSec = 30,
    immediatePoll = false,
  } = options;

  const [session, setSession] = useState<TStart | null>(null);
  const [starting, setStarting] = useState(false);
  const [status, setStatus] = useState<QrSessionStatus>('idle');
  const [message, setMessage] = useState('');
  const [nickname, setNickname] = useState('');
  const [remainingSec, setRemainingSec] = useState(0);
  const [pollIntervalMs, setPollIntervalMs] = useState(defaultPollIntervalMs);

  const optionsRef = useRef(options);
  optionsRef.current = options;

  const activeRef = useRef(active);
  activeRef.current = active;

  const mountedRef = useRef(true);
  const activeSessionIdRef = useRef<string | null>(null);
  const requestGenerationRef = useRef(0);
  const pollInFlightRef = useRef(false);
  const deadlineMsRef = useRef(0);
  const startingRef = useRef(false);

  const cancelActiveSession = useCallback(() => {
    const sid = activeSessionIdRef.current;
    if (!sid) return;
    activeSessionIdRef.current = null;
    const cancel = optionsRef.current.cancelSession;
    if (cancel) {
      void cancel(sid).catch(() => {});
    }
  }, []);

  const reset = useCallback(() => {
    requestGenerationRef.current += 1;
    cancelActiveSession();
    pollInFlightRef.current = false;
    deadlineMsRef.current = 0;
    startingRef.current = false;
    setSession(null);
    setStarting(false);
    setStatus('idle');
    setMessage('');
    setNickname('');
    setRemainingSec(0);
    setPollIntervalMs(optionsRef.current.pollIntervalMs ?? 2200);
  }, [cancelActiveSession]);

  const cancelIfWaiting = useCallback(() => {
    if (activeSessionIdRef.current || startingRef.current) {
      reset();
    }
  }, [reset]);

  const start = useCallback(async () => {
    const gen = ++requestGenerationRef.current;
    cancelActiveSession();
    pollInFlightRef.current = false;
    deadlineMsRef.current = 0;
    startingRef.current = true;
    setStarting(true);
    setSession(null);
    setStatus('idle');
    setMessage('');
    setNickname('');
    setRemainingSec(0);

    try {
      const res = await optionsRef.current.startSession();
      if (!mountedRef.current || !activeRef.current || gen !== requestGenerationRef.current) {
        const cancel = optionsRef.current.cancelSession;
        if (cancel && res.session_id) {
          void cancel(res.session_id).catch(() => {});
        }
        return;
      }

      const rawExpires = Number(res.expires_in);
      const safeExpiresIn = Math.max(
        minExpiresInSec,
        Number.isFinite(rawExpires) && rawExpires > 0 ? rawExpires : defaultExpiresInSec,
      );
      const startedMeta = optionsRef.current.onStarted?.(res);
      const nextInterval =
        startedMeta?.pollIntervalMs ?? (optionsRef.current.pollIntervalMs ?? defaultPollIntervalMs);
      const nextStatus = startedMeta?.initialStatus ?? optionsRef.current.initialStatus ?? 'waiting';
      const nextMessage = startedMeta?.message ?? optionsRef.current.initialMessage ?? '';

      activeSessionIdRef.current = res.session_id;
      deadlineMsRef.current = Date.now() + safeExpiresIn * 1000;
      setPollIntervalMs(nextInterval);
      setSession(res);
      setStatus(nextStatus);
      setRemainingSec(safeExpiresIn);
      setMessage(nextMessage);
    } catch (err) {
      if (!mountedRef.current || !activeRef.current || gen !== requestGenerationRef.current) return;
      const fallback = optionsRef.current.startErrorMessage ?? '获取登录二维码失败';
      const msg = err instanceof Error ? err.message : fallback;
      setStatus('error');
      setMessage(msg);
      optionsRef.current.onStartError?.(err, msg);
    } finally {
      if (gen === requestGenerationRef.current) {
        startingRef.current = false;
        if (mountedRef.current) {
          setStarting(false);
        }
      }
    }
  }, [cancelActiveSession, defaultExpiresInSec, defaultPollIntervalMs, minExpiresInSec]);

  // Deactivating cancels server sessions and clears stale transient state immediately.
  useEffect(() => {
    if (!active) {
      reset();
    }
  }, [active, reset]);

  // Unmount cleanup cancels any active server session and invalidates in-flight requests.
  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      requestGenerationRef.current += 1;
      cancelActiveSession();
      pollInFlightRef.current = false;
      deadlineMsRef.current = 0;
    };
  }, [cancelActiveSession]);

  const isPolling = Boolean(active && session && isPollingStatus(status));

  // Polling + deadline countdown effect.
  // Intentionally omits `status` from dependencies so waiting -> scanned does not reset timers.
  useEffect(() => {
    if (!isPolling || !session) return;

    const sessionId = session.session_id;
    const gen = requestGenerationRef.current;
    let disposed = false;

    const expireClientSide = () => {
      if (disposed || activeSessionIdRef.current !== sessionId || requestGenerationRef.current !== gen) {
        return;
      }
      disposed = true;
      cancelActiveSession();
      pollInFlightRef.current = false;
      deadlineMsRef.current = 0;
      const msg = optionsRef.current.expiredMessage ?? '二维码已过期，请点击「刷新二维码」重新获取';
      setRemainingSec(0);
      setStatus('expired');
      setMessage(msg);
      optionsRef.current.onExpired?.('timeout', msg);
    };

    const pollOnce = async () => {
      if (
        disposed ||
        pollInFlightRef.current ||
        !activeRef.current ||
        !mountedRef.current ||
        activeSessionIdRef.current !== sessionId ||
        requestGenerationRef.current !== gen
      ) {
        return;
      }
      if (deadlineMsRef.current > 0 && Date.now() >= deadlineMsRef.current) {
        expireClientSide();
        return;
      }
      pollInFlightRef.current = true;
      try {
        const res = await optionsRef.current.pollSession(sessionId);
        if (
          disposed ||
          !activeRef.current ||
          !mountedRef.current ||
          activeSessionIdRef.current !== sessionId ||
          requestGenerationRef.current !== gen
        ) {
          return;
        }
        const outcome = optionsRef.current.evaluatePoll(res);
        if (outcome.kind === 'confirmed') {
          disposed = true;
          activeSessionIdRef.current = null;
          deadlineMsRef.current = 0;
          setRemainingSec(0);
          setStatus('confirmed');
          if (outcome.nickname !== undefined) setNickname(outcome.nickname);
          if (outcome.message !== undefined) setMessage(outcome.message);
          optionsRef.current.onConfirmed?.(res, outcome.data);
        } else if (outcome.kind === 'expired') {
          disposed = true;
          activeSessionIdRef.current = null;
          deadlineMsRef.current = 0;
          const msg =
            outcome.message ??
            optionsRef.current.expiredMessage ??
            '二维码已过期，请点击「刷新二维码」重新获取';
          setRemainingSec(0);
          setStatus('expired');
          setMessage(msg);
          optionsRef.current.onExpired?.('server', msg);
        } else if (outcome.kind === 'denied') {
          disposed = true;
          activeSessionIdRef.current = null;
          deadlineMsRef.current = 0;
          const msg = outcome.message ?? '已拒绝授权，请重新生成';
          setRemainingSec(0);
          setStatus('denied');
          setMessage(msg);
          optionsRef.current.onDenied?.(msg);
        } else if (outcome.kind === 'error') {
          setMessage(outcome.message);
          if (outcome.fatal !== false) {
            disposed = true;
            cancelActiveSession();
            deadlineMsRef.current = 0;
            setRemainingSec(0);
            setStatus('error');
          }
        } else {
          if (outcome.status) setStatus(outcome.status);
          if (outcome.message !== undefined) setMessage(outcome.message);
          if (outcome.nextIntervalMs !== undefined && outcome.nextIntervalMs > 0) {
            setPollIntervalMs(outcome.nextIntervalMs);
          }
        }
      } catch (err) {
        if (
          disposed ||
          !activeRef.current ||
          !mountedRef.current ||
          activeSessionIdRef.current !== sessionId ||
          requestGenerationRef.current !== gen
        ) {
          return;
        }
        const custom = optionsRef.current.onPollError?.(err);
        if (custom) {
          setMessage(custom.message);
          if (custom.stop) {
            disposed = true;
            cancelActiveSession();
            deadlineMsRef.current = 0;
            setRemainingSec(0);
            setStatus(custom.status ?? 'error');
          } else if (custom.status) {
            setStatus(custom.status);
          }
        } else {
          disposed = true;
          cancelActiveSession();
          deadlineMsRef.current = 0;
          setRemainingSec(0);
          setStatus('error');
          setMessage(err instanceof Error ? err.message : '轮询扫码状态失败');
        }
      } finally {
        if (requestGenerationRef.current === gen) {
          pollInFlightRef.current = false;
        }
      }
    };

    if (immediatePoll) {
      void pollOnce();
    }

    const pollTimer = window.setInterval(() => {
      void pollOnce();
    }, Math.max(1000, pollIntervalMs));

    const countdownTimer = window.setInterval(() => {
      if (deadlineMsRef.current <= 0) return;
      const next = Math.max(0, Math.ceil((deadlineMsRef.current - Date.now()) / 1000));
      if (next <= 0) {
        expireClientSide();
        return;
      }
      setRemainingSec(next);
    }, 1000);

    return () => {
      disposed = true;
      window.clearInterval(pollTimer);
      window.clearInterval(countdownTimer);
      if (requestGenerationRef.current === gen) {
        pollInFlightRef.current = false;
      }
    };
  }, [isPolling, session, pollIntervalMs, immediatePoll, cancelActiveSession]);

  return {
    session,
    starting,
    status,
    message,
    nickname,
    remainingSec,
    pollIntervalMs,
    start,
    reset,
    cancelIfWaiting,
  };
}
