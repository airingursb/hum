import { useCallback, useEffect, useRef, useState } from 'react';
import { newIdempotencyKey } from './api';

export interface Loadable<T> {
  data: T | undefined;
  error: unknown;
  loading: boolean;
  reload: () => void;
}

/**
 * Runs `load` when `deps` change and on reload(). Results of a superseded
 * run are dropped. `load` returning undefined (e.g. not ready) leaves the
 * state idle.
 */
export function useLoad<T>(load: (signal: AbortSignal) => Promise<T> | undefined, deps: unknown[]): Loadable<T> {
  const [state, setState] = useState<{ data: T | undefined; error: unknown; loading: boolean }>({
    data: undefined,
    error: undefined,
    loading: true,
  });
  const [tick, setTick] = useState(0);
  const loadRef = useRef(load);
  loadRef.current = load;

  useEffect(() => {
    const ctl = new AbortController();
    const p = loadRef.current(ctl.signal);
    if (!p) {
      setState({ data: undefined, error: undefined, loading: false });
      return () => ctl.abort();
    }
    setState((s) => ({ data: s.data, error: undefined, loading: true }));
    p.then(
      (data) => {
        if (!ctl.signal.aborted) setState({ data, error: undefined, loading: false });
      },
      (error: unknown) => {
        if (ctl.signal.aborted) return;
        setState({ data: undefined, error, loading: false });
      },
    );
    return () => ctl.abort();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [...deps, tick]);

  const reload = useCallback(() => setTick((t) => t + 1), []);
  return { ...state, reload };
}

/**
 * One Idempotency-Key per user action. The same key is reused while the
 * request body stays the same (a retry after a network error or a 5xx
 * replays instead of applying twice) and replaced when the body changes or
 * after success.
 */
export function useIdempotencyKey(): { keyFor: (body: unknown) => string; done: () => void } {
  const ref = useRef<{ body: string; key: string } | null>(null);
  const keyFor = useCallback((body: unknown) => {
    const s = JSON.stringify(body ?? null);
    if (!ref.current || ref.current.body !== s) ref.current = { body: s, key: newIdempotencyKey() };
    return ref.current.key;
  }, []);
  const done = useCallback(() => {
    ref.current = null;
  }, []);
  return { keyFor, done };
}
