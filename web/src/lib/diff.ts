// Parses the `unified` text humd sends with format=unified (DiffEntry):
// `diff -u` style, 3 lines of context, `--- a<path>` / `+++ b<path>`
// headers (`/dev/null` for a missing side), and `\ No newline at end of file`
// after a last line without one.

export type DiffLineKind = 'context' | 'add' | 'del' | 'hunk' | 'meta';

export interface DiffLine {
  kind: DiffLineKind;
  text: string;
  /** Line number on the old side (context, del). */
  oldNo: number | null;
  /** Line number on the new side (context, add). */
  newNo: number | null;
}

export interface ParsedDiff {
  oldPath: string | null;
  newPath: string | null;
  lines: DiffLine[];
  added: number;
  removed: number;
}

const HUNK = /^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@(.*)$/;

function headerPath(rest: string): string | null {
  const p = rest.split('\t')[0]!.trim();
  if (p === '/dev/null') return null;
  // `a/demo/x` -> `/demo/x`
  if (p.startsWith('a/') || p.startsWith('b/')) return p.slice(1);
  return p;
}

export function parseUnifiedDiff(text: string): ParsedDiff {
  const out: ParsedDiff = { oldPath: null, newPath: null, lines: [], added: 0, removed: 0 };
  const raw = text.split('\n');
  // A trailing newline produces one empty element that is not a line.
  if (raw.length && raw[raw.length - 1] === '') raw.pop();
  let oldNo = 0;
  let newNo = 0;
  let inHunk = false;
  for (const line of raw) {
    if (!inHunk && line.startsWith('--- ')) {
      out.oldPath = headerPath(line.slice(4));
      continue;
    }
    if (!inHunk && line.startsWith('+++ ')) {
      out.newPath = headerPath(line.slice(4));
      continue;
    }
    const h = HUNK.exec(line);
    if (h) {
      inHunk = true;
      oldNo = Number(h[1]);
      newNo = Number(h[3]);
      out.lines.push({ kind: 'hunk', text: line, oldNo: null, newNo: null });
      continue;
    }
    if (!inHunk) {
      out.lines.push({ kind: 'meta', text: line, oldNo: null, newNo: null });
      continue;
    }
    if (line.startsWith('\\')) {
      out.lines.push({ kind: 'meta', text: line, oldNo: null, newNo: null });
      continue;
    }
    const tag = line[0];
    const body = line.slice(1);
    if (tag === '+') {
      out.lines.push({ kind: 'add', text: body, oldNo: null, newNo: newNo++ });
      out.added++;
    } else if (tag === '-') {
      out.lines.push({ kind: 'del', text: body, oldNo: oldNo++, newNo: null });
      out.removed++;
    } else {
      // ' ' context, or an empty line some producers emit for an empty context line.
      out.lines.push({ kind: 'context', text: tag === ' ' ? body : line, oldNo: oldNo++, newNo: newNo++ });
    }
  }
  return out;
}
