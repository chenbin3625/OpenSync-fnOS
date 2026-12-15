import { useCallback, useLayoutEffect, useRef, useState } from 'react';

export function useConnectivityTest<T>(scope: string | null) {
  const activeRequest = useRef<AbortController | null>(null);
  const [result, setResult] = useState<T | null>(null);
  const [testing, setTesting] = useState(false);

  const cancel = useCallback(() => {
    const request = activeRequest.current;
    activeRequest.current = null;
    request?.abort();
    setResult(null);
    setTesting(false);
  }, []);

  useLayoutEffect(() => {
    setResult(null);
    setTesting(false);
    return () => {
      const request = activeRequest.current;
      activeRequest.current = null;
      request?.abort();
    };
  }, [scope]);

  async function run(
    request: (signal: AbortSignal) => Promise<T>,
    onResult: (value: T) => void,
    onError: (error: unknown) => void,
  ): Promise<void> {
    if (scope === null) return;
    const previous = activeRequest.current;
    const controller = new AbortController();
    activeRequest.current = controller;
    previous?.abort();
    setResult(null);
    setTesting(true);
    try {
      const value = await request(controller.signal);
      if (activeRequest.current !== controller) return;
      setResult(value);
      onResult(value);
    } catch (error) {
      if (activeRequest.current === controller && !(error instanceof DOMException && error.name === 'AbortError')) {
        onError(error);
      }
    } finally {
      if (activeRequest.current === controller) {
        activeRequest.current = null;
        setTesting(false);
      }
    }
  }

  return { result, testing, run, cancel, reset: cancel };
}
