import { useCallback, useEffect, useRef, useState } from 'react';
import { openExternalUrl } from '../../../lib/fnosSdk';

export interface OAuthStartSession {
  session_id: string;
  auth_url: string;
  redirect_uri?: string;
}

export interface OAuthExchangeBaseResult {
  expiry?: string;
}

export interface UseOAuthCodeFlowOptions<
  TStart extends OAuthStartSession,
  TExchange extends OAuthExchangeBaseResult,
> {
  active: boolean;
  autoOpen?: boolean;
  startRequest: () => Promise<TStart>;
  exchangeRequest: (session: TStart, callbackInput: string) => Promise<TExchange>;
  validateStart?: () => boolean;
  onStarted?: (session: TStart) => void;
  onExchanged: (result: TExchange) => void;
  onStartError?: (err: unknown) => void;
  onExchangeError?: (err: unknown) => void;
  clearSessionOnExchange?: boolean;
}

export interface OAuthCodeFlowController<TStart extends OAuthStartSession> {
  session: TStart | null;
  starting: boolean;
  exchanging: boolean;
  callbackInput: string;
  setCallbackInput: (value: string) => void;
  authorized: boolean;
  expiry: string;
  start: () => Promise<void>;
  exchange: () => Promise<void>;
  reset: () => void;
}

/**
 * Shared OAuth Authorization-Code flow controller with generation guards
 * and automatic reset on deactivation or unmount.
 */
export function useOAuthCodeFlow<
  TStart extends OAuthStartSession,
  TExchange extends OAuthExchangeBaseResult,
>(options: UseOAuthCodeFlowOptions<TStart, TExchange>): OAuthCodeFlowController<TStart> {
  const { active } = options;
  const [session, setSession] = useState<TStart | null>(null);
  const [starting, setStarting] = useState(false);
  const [exchanging, setExchanging] = useState(false);
  const [callbackInput, setCallbackInput] = useState('');
  const [authorized, setAuthorized] = useState(false);
  const [expiry, setExpiry] = useState('');

  const optionsRef = useRef(options);
  optionsRef.current = options;

  const activeRef = useRef(active);
  activeRef.current = active;

  const mountedRef = useRef(true);
  const generationRef = useRef(0);

  const reset = useCallback(() => {
    generationRef.current += 1;
    setStarting(false);
    setExchanging(false);
    setSession(null);
    setCallbackInput('');
    setAuthorized(false);
    setExpiry('');
  }, []);

  useEffect(() => {
    if (!active) {
      reset();
    }
  }, [active, reset]);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      generationRef.current += 1;
    };
  }, []);

  const start = useCallback(async () => {
    if (optionsRef.current.validateStart && !optionsRef.current.validateStart()) {
      return;
    }
    const gen = ++generationRef.current;
    setStarting(true);
    setExchanging(false);
    setSession(null);
    setCallbackInput('');
    setAuthorized(false);
    setExpiry('');
    try {
      const res = await optionsRef.current.startRequest();
      if (!mountedRef.current || !activeRef.current || gen !== generationRef.current) return;
      setSession(res);
      optionsRef.current.onStarted?.(res);
      if (optionsRef.current.autoOpen && res.auth_url) {
        void openExternalUrl(res.auth_url);
      }
    } catch (err) {
      if (!mountedRef.current || !activeRef.current || gen !== generationRef.current) return;
      optionsRef.current.onStartError?.(err);
    } finally {
      if (mountedRef.current && gen === generationRef.current) {
        setStarting(false);
      }
    }
  }, []);

  const exchange = useCallback(async () => {
    if (!session || !callbackInput.trim()) return;
    const gen = ++generationRef.current;
    const trimmedInput = callbackInput.trim();
    setExchanging(true);
    try {
      const res = await optionsRef.current.exchangeRequest(session, trimmedInput);
      if (!mountedRef.current || !activeRef.current || gen !== generationRef.current) return;
      optionsRef.current.onExchanged(res);
      if (optionsRef.current.clearSessionOnExchange) {
        setSession(null);
      }
      setAuthorized(true);
      setExpiry(res.expiry || '');
    } catch (err) {
      if (!mountedRef.current || !activeRef.current || gen !== generationRef.current) return;
      optionsRef.current.onExchangeError?.(err);
    } finally {
      if (mountedRef.current && gen === generationRef.current) {
        setExchanging(false);
      }
    }
  }, [session, callbackInput]);

  return {
    session,
    starting,
    exchanging,
    callbackInput,
    setCallbackInput,
    authorized,
    expiry,
    start,
    exchange,
    reset,
  };
}
