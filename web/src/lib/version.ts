// Version names (api/openapi.yaml, Version): `main`, `main@N`,
// `legacy/<repo>`, `legacy/<repo>@N`, `draft/d_...`, `draft/d_...@rN`,
// `git:<sha>`.

export type ParsedVersion =
  | { kind: 'line'; line: string; seq: number | null }
  | { kind: 'draft'; draftId: string; rev: number | null }
  | { kind: 'git'; sha: string };

const LINE = /^(main|legacy\/[a-z0-9][a-z0-9._-]{0,62})(?:@([1-9][0-9]*|0))?$/;
const DRAFT = /^draft\/(d_[0-9A-HJKMNP-TV-Z]{26})(?:@r([0-9]+))?$/;
const GIT = /^git:([0-9a-f]{7,40})$/;

export function parseVersion(v: string): ParsedVersion | null {
  const s = v.trim();
  let m = LINE.exec(s);
  if (m) return { kind: 'line', line: m[1]!, seq: m[2] !== undefined ? Number(m[2]) : null };
  m = DRAFT.exec(s);
  if (m) return { kind: 'draft', draftId: m[1]!, rev: m[2] !== undefined ? Number(m[2]) : null };
  m = GIT.exec(s);
  if (m) return { kind: 'git', sha: m[1]! };
  return null;
}

export function formatVersion(p: ParsedVersion): string {
  switch (p.kind) {
    case 'line':
      return p.seq === null ? p.line : `${p.line}@${p.seq}`;
    case 'draft':
      return p.rev === null ? `draft/${p.draftId}` : `draft/${p.draftId}@r${p.rev}`;
    case 'git':
      return `git:${p.sha}`;
  }
}

/** `main@12`, the pinned name for a line version. */
export function lineAt(line: string, seq: number): string {
  return `${line}@${seq}`;
}

/** True for names that can move (reads answer with X-Hum-Seq / X-Hum-Draft-Rev). */
export function isMoving(v: string): boolean {
  const p = parseVersion(v);
  if (!p) return false;
  if (p.kind === 'line') return p.seq === null;
  if (p.kind === 'draft') return p.rev === null;
  return false;
}

/** The line a version reads from, for picking the line in a selector. */
export function lineOf(v: string): string | null {
  const p = parseVersion(v);
  return p && p.kind === 'line' ? p.line : null;
}

/**
 * Splits a hum path into repo and the rest: `/demo/docs/a.md` ->
 * { repo: 'demo', rest: 'docs/a.md' }. Directories keep their trailing `/`.
 */
export function splitRepoPath(path: string): { repo: string; rest: string } | null {
  const m = /^\/([^/]+)\/(.*)$/.exec(path);
  if (!m) return null;
  return { repo: m[1]!, rest: m[2]! };
}

/**
 * The UI route for a path in the tree: `/tree/<repo>/<rest>?v=<version>`.
 * Segments are percent-encoded; `/` stays as the separator.
 */
export function treeHref(path: string, version?: string | null): string {
  const sp = splitRepoPath(path);
  const base = sp
    ? `/tree/${encodeURIComponent(sp.repo)}/${sp.rest.split('/').map(encodeURIComponent).join('/')}`
    : '/tree';
  return version ? `${base}?v=${encodeURIComponent(version)}` : base;
}

/** Parent directory of a file or directory path, always ending with `/`. */
export function parentDir(path: string): string {
  const trimmed = path.endsWith('/') ? path.slice(0, -1) : path;
  const i = trimmed.lastIndexOf('/');
  return i <= 0 ? '/' : trimmed.slice(0, i + 1);
}

/** `user:alice` -> `alice`; anything else unchanged. */
export function principalName(p: string | null | undefined): string {
  if (!p) return '';
  const i = p.indexOf(':');
  return i >= 0 ? p.slice(i + 1) : p;
}
