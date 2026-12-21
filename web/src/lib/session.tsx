import { createContext, useCallback, useContext, useEffect, useMemo, useState, type ReactNode } from 'react';
import { configureApi, get, type ApiError } from './api';
import { clearKey, loadKey, saveKey } from './auth';
import type { Key, Repo, RepoList } from './types';

interface Session {
  /** The signed-in key's metadata (GET /whoami), never its secret. */
  me: Key | null;
  /** True while the stored key is being checked on first load. */
  checking: boolean;
  /** Why the last session ended (expired/revoked key), shown on sign-in. */
  endedBy: ApiError | null;
  signIn: (key: string, me: Key) => void;
  signOut: () => void;
  can: (op: string) => boolean;
  repos: Repo[];
  reposError: unknown;
  repo: Repo | null;
  setRepo: (name: string) => void;
}

const SessionContext = createContext<Session | null>(null);
const REPO_KEY = 'hum.repo';

export function SessionProvider({ children }: { children: ReactNode }) {
  // The key itself is kept only in sessionStorage and read per request.
  const [me, setMe] = useState<Key | null>(null);
  const [checking, setChecking] = useState<boolean>(() => loadKey() !== null);
  const [endedBy, setEndedBy] = useState<ApiError | null>(null);
  const [repos, setRepos] = useState<Repo[]>([]);
  const [reposError, setReposError] = useState<unknown>(undefined);
  const [repoName, setRepoName] = useState<string | null>(() => {
    try {
      return localStorage.getItem(REPO_KEY);
    } catch {
      return null;
    }
  });

  const signOut = useCallback(() => {
    clearKey();
    setMe(null);
    setRepos([]);
  }, []);

  useEffect(() => {
    configureApi({
      key: loadKey,
      unauthorized: (err) => {
        clearKey();
        setMe(null);
        setEndedBy(err);
      },
    });
  }, []);

  // A key stored earlier in this tab: check it is still good.
  useEffect(() => {
    if (!loadKey()) return;
    let live = true;
    get<Key>('/whoami')
      .then((k) => live && setMe(k))
      .catch(() => live && signOut())
      .finally(() => live && setChecking(false));
    return () => {
      live = false;
    };
  }, [signOut]);

  useEffect(() => {
    if (!me) return;
    let live = true;
    setReposError(undefined);
    get<RepoList>('/repos')
      .then((r) => live && setRepos(r.repos))
      .catch((e: unknown) => live && setReposError(e));
    return () => {
      live = false;
    };
  }, [me]);

  const signIn = useCallback((key: string, k: Key) => {
    saveKey(key);
    setEndedBy(null);
    setMe(k);
  }, []);

  const setRepo = useCallback((name: string) => {
    setRepoName(name);
    try {
      localStorage.setItem(REPO_KEY, name); // a repo name, not a secret
    } catch {
      // per-tab only
    }
  }, []);

  const value = useMemo<Session>(() => {
    const repo = repos.find((r) => r.name === repoName) ?? repos[0] ?? null;
    return {
      me,
      checking,
      endedBy,
      signIn,
      signOut,
      can: (op: string) => !!me?.ops.includes(op),
      repos,
      reposError,
      repo,
      setRepo,
    };
  }, [me, checking, endedBy, signIn, signOut, repos, reposError, repoName, setRepo]);

  return <SessionContext.Provider value={value}>{children}</SessionContext.Provider>;
}

export function useSession(): Session {
  const s = useContext(SessionContext);
  if (!s) throw new Error('useSession outside SessionProvider');
  return s;
}
