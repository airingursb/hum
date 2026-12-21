// The access key lives only in sessionStorage: it goes away with the tab,
// is never written to localStorage, a cookie or a URL, and is never logged.

const STORAGE_KEY = 'hum.key';

/** Shape of a hum access key (api/openapi.yaml, bearerAuth). */
export const KEY_PATTERN = /^hum_[A-Za-z0-9_-]{43}$/;

export function loadKey(): string | null {
  try {
    return sessionStorage.getItem(STORAGE_KEY);
  } catch {
    return null;
  }
}

export function saveKey(key: string): void {
  try {
    sessionStorage.setItem(STORAGE_KEY, key);
  } catch {
    // Storage blocked: the key stays in memory for this page only.
  }
}

export function clearKey(): void {
  try {
    sessionStorage.removeItem(STORAGE_KEY);
  } catch {
    // nothing stored
  }
}

/** Pulls a key out of pasted text (a key file may hold a trailing newline or comments). */
export function extractKey(text: string): string | null {
  const m = text.match(/(?:^|[^A-Za-z0-9_-])(hum_[A-Za-z0-9_-]{43})(?![A-Za-z0-9_-])/);
  return m?.[1] ?? null;
}
