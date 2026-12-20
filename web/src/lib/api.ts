// Thin client for humd's /api/v1. Every call carries the access key as a
// bearer token; writes carry an Idempotency-Key the caller chooses so a
// retry of the same user action replays instead of applying twice.

import { loadKey } from './auth';
import type { ApiErrorBody } from './types';

export class ApiError extends Error {
  readonly status: number;
  readonly code: string;
  readonly next: string[];
  readonly details: Record<string, unknown>;
  readonly requestId: string | undefined;
  readonly retryable: boolean;

  constructor(status: number, body: ApiErrorBody) {
    super(body.message);
    this.name = 'ApiError';
    this.status = status;
    this.code = body.code;
    this.next = Array.isArray(body.next) ? body.next : [];
    this.details = body.details && typeof body.details === 'object' ? body.details : {};
    this.requestId = body.request_id;
    this.retryable = body.retryable ?? false;
  }
}

type Query = Record<string, string | number | boolean | string[] | undefined | null>;

export interface RequestOptions {
  method?: 'GET' | 'POST' | 'PUT';
  query?: Query;
  /** JSON body. */
  json?: unknown;
  /** Raw body (uploads). */
  bytes?: Uint8Array;
  /** Required for writes; reuse the same value when retrying one action. */
  idempotencyKey?: string;
  signal?: AbortSignal;
  /** Override the stored key (sign-in validates a key before storing it). */
  key?: string;
}

export interface ApiResponse<T> {
  data: T;
  status: number;
  headers: Headers;
}

let keyProvider: () => string | null = loadKey;
let onUnauthorized: (err: ApiError) => void = () => {};

/** Wires the client to the auth state (see AuthProvider). */
export function configureApi(opts: { key: () => string | null; unauthorized: (err: ApiError) => void }): void {
  keyProvider = opts.key;
  onUnauthorized = opts.unauthorized;
}

export function buildQuery(query: Query | undefined): string {
  if (!query) return '';
  const parts: string[] = [];
  for (const [k, v] of Object.entries(query)) {
    if (v === undefined || v === null || v === '') continue;
    // Arrays use form style without explode: a,b,c (openapi `explode: false`).
    const value = Array.isArray(v) ? v.join(',') : String(v);
    if (Array.isArray(v) && v.length === 0) continue;
    parts.push(`${encodeURIComponent(k)}=${encodeURIComponent(value)}`);
  }
  return parts.length ? `?${parts.join('&')}` : '';
}

export async function request<T>(path: string, opts: RequestOptions = {}): Promise<ApiResponse<T>> {
  const method = opts.method ?? 'GET';
  const headers: Record<string, string> = { Accept: 'application/json' };
  const key = opts.key ?? keyProvider();
  if (key) headers.Authorization = `Bearer ${key}`;
  if (opts.idempotencyKey) headers['Idempotency-Key'] = opts.idempotencyKey;
  let body: BodyInit | undefined;
  if (opts.json !== undefined) {
    headers['Content-Type'] = 'application/json';
    body = JSON.stringify(opts.json);
  } else if (opts.bytes) {
    headers['Content-Type'] = 'application/octet-stream';
    body = new Blob([opts.bytes as BlobPart]);
  }

  let res: Response;
  try {
    res = await fetch(`/api/v1${path}${buildQuery(opts.query)}`, {
      method,
      headers,
      body,
      signal: opts.signal,
      credentials: 'omit',
      cache: 'no-store',
      referrerPolicy: 'no-referrer',
    });
  } catch (e) {
    if (e instanceof DOMException && e.name === 'AbortError') throw e;
    throw new ApiError(0, {
      code: 'NETWORK',
      message: 'Could not reach humd. Check that the server is running and try again.',
      next: [],
      details: {},
      retryable: true,
    });
  }

  const text = await res.text();
  let parsed: unknown = undefined;
  if (text) {
    try {
      parsed = JSON.parse(text);
    } catch {
      parsed = undefined;
    }
  }
  if (!res.ok) {
    const env = parsed as { error?: ApiErrorBody } | undefined;
    const body: ApiErrorBody = env?.error ?? {
      code: `HTTP_${res.status}`,
      message: res.statusText || `HTTP ${res.status}`,
      next: [],
      details: {},
      request_id: res.headers.get('X-Request-Id') ?? undefined,
    };
    if (!body.request_id) body.request_id = res.headers.get('X-Request-Id') ?? undefined;
    const err = new ApiError(res.status, body);
    // A missing, wrong, revoked or expired key: back to sign-in. Sign-in
    // itself passes its own key and handles the error inline.
    if (res.status === 401 && !opts.key) onUnauthorized(err);
    throw err;
  }
  return { data: parsed as T, status: res.status, headers: res.headers };
}

export async function get<T>(path: string, query?: Query, signal?: AbortSignal): Promise<T> {
  return (await request<T>(path, { query, signal })).data;
}

/** A fresh Idempotency-Key for one user action (ULID-like is not needed; uniqueness is). */
export function newIdempotencyKey(): string {
  const bytes = new Uint8Array(16);
  crypto.getRandomValues(bytes);
  return `web:${Array.from(bytes, (b) => b.toString(16).padStart(2, '0')).join('')}`;
}

export function isApiError(e: unknown): e is ApiError {
  return e instanceof ApiError;
}
