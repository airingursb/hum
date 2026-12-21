import { useMemo, useState } from 'react';
import { parseUnifiedDiff } from '../lib/diff';
import { shortHash } from '../lib/sha256';
import type { DiffEntry } from '../lib/types';

const OP_LABEL: Record<string, string> = { add: 'added', modify: 'modified', delete: 'deleted', chmod: 'mode changed' };

export function DiffFile({ entry, defaultOpen = true }: { entry: DiffEntry; defaultOpen?: boolean }) {
  const [open, setOpen] = useState(defaultOpen);
  const parsed = useMemo(() => (entry.unified ? parseUnifiedDiff(entry.unified) : null), [entry.unified]);
  const why = !parsed
    ? entry.pruned
      ? 'Content of one side was reclaimed by retention; no line diff.'
      : entry.op === 'chmod'
        ? `Mode ${entry.old_mode ?? '?'} → ${entry.new_mode ?? '?'}.`
        : 'Binary or over 1 MB: no line diff.'
    : null;

  return (
    <article className="card diff-file">
      <button type="button" className="diff-head" aria-expanded={open} onClick={() => setOpen((o) => !o)}>
        <span className={`caret${open ? ' caret-open' : ''}`} aria-hidden="true" />
        <span className="mono diff-path">{entry.path}</span>
        <span className={`op op-${entry.op}`}>{OP_LABEL[entry.op] ?? entry.op}</span>
        {parsed && (
          <span className="diff-stats">
            <span className="add-count">+{parsed.added}</span> <span className="del-count">−{parsed.removed}</span>
          </span>
        )}
        <span className="spacer" />
        <span className="mono muted small">
          {shortHash(entry.old_blob)}
          {entry.old_blob || entry.new_blob ? ' → ' : ''}
          {shortHash(entry.new_blob)}
        </span>
      </button>
      {open && (
        <div className="diff-body">
          {why && <p className="muted diff-note">{why}</p>}
          {parsed && (
            <div className="code-scroll">
              <table className="diff-table mono">
                <tbody>
                  {parsed.lines.map((l, i) => (
                    <tr key={i} className={`dl dl-${l.kind}`}>
                      <td className="ln" aria-hidden="true">
                        {l.oldNo ?? ''}
                      </td>
                      <td className="ln" aria-hidden="true">
                        {l.newNo ?? ''}
                      </td>
                      <td className="sign" aria-hidden="true">
                        {l.kind === 'add' ? '+' : l.kind === 'del' ? '−' : ''}
                      </td>
                      <td className="code">
                        {l.kind === 'add' && <span className="sr-only">added: </span>}
                        {l.kind === 'del' && <span className="sr-only">removed: </span>}
                        {l.text}
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </div>
      )}
    </article>
  );
}
