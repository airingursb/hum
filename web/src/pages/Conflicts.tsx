import { useState } from 'react';
import { Link } from 'react-router';
import { Empty, ErrorBox, Loading } from '../components/ui';
import { get, isApiError, request } from '../lib/api';
import { useIdempotencyKey, useLoad } from '../lib/hooks';
import { useSession } from '../lib/session';
import { contentId, shortHash } from '../lib/sha256';
import type { Conflict, ConflictDetails, Draft, FileResponse, Hunk, Resolution, RevisionResult, Take, UploadCheckResponse, UploadProbe } from '../lib/types';
import { principalName, treeHref } from '../lib/version';

const TAKE_LABEL: Record<string, string> = { draft: 'Keep draft', target: 'Keep target', content: 'Write content…' };

const KIND_TEXT: Record<string, string> = {
  both_modified: 'both sides changed the same lines',
  modify_delete: 'one side changed the file, the other deleted it',
  add_add: 'both sides added the file with different content',
  binary: 'binary file changed on both sides',
  mode: 'both sides changed the file mode',
  case_collision: 'paths differ only by letter case',
  file_dir: 'a file and a directory share the path',
  stack_parent_gone: 'the parent draft of this stack is gone',
};

interface Choice {
  take: Take;
  /** Text for take=content; undefined until loaded from the draft side. */
  text?: string;
  loading?: boolean;
  loadError?: unknown;
}

export function ConflictsTab({ draft, onResolved, onStale }: { draft: Draft; onResolved: (r: RevisionResult) => void; onStale: () => void }) {
  const { can } = useSession();
  const details = useLoad((signal) => get<ConflictDetails>(`/drafts/${draft.draft_id}/conflicts`, undefined, signal), [draft.draft_id, draft.rev]);
  const [choices, setChoices] = useState<Record<string, Choice>>({});
  const [progress, setProgress] = useState<string | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [result, setResult] = useState<RevisionResult | null>(null);
  const idem = useIdempotencyKey();

  if (details.error) return <ErrorBox error={details.error} title="Could not read conflicts" onRetry={details.reload} />;
  if (details.loading && !details.data) return <Loading />;
  const cd = details.data;
  if (!cd) return null;
  if (cd.conflicts.length === 0) {
    return (
      <>
        {result && <ResolvedNote result={result} />}
        <Empty title="No conflicts">
          {draft.state === 'conflicted' ? 'Reload the draft to see its new state.' : 'Nothing to resolve. Conflicts appear here after a merge attempt or a sync.'}
        </Empty>
      </>
    );
  }

  const canWrite = can('write');
  const all = cd.conflicts.every((c) => choices[c.path]);
  const contentPending = cd.conflicts.some((c) => choices[c.path]?.take === 'content' && choices[c.path]?.text === undefined);

  async function pick(c: Conflict, take: Take) {
    setChoices((s) => ({ ...s, [c.path]: { ...s[c.path], take } }));
    if (take !== 'content' || choices[c.path]?.text !== undefined) return;
    // Prefill from the draft's side of the file.
    if (!c.draft) {
      setChoices((s) => ({ ...s, [c.path]: { take, text: '' } }));
      return;
    }
    setChoices((s) => ({ ...s, [c.path]: { take, loading: true } }));
    try {
      const f = await get<FileResponse>('/files', { path: c.path, ref: `draft/${draft.draft_id}@r${cd!.rev}`, hints: false });
      if (typeof f.content !== 'string') throw new Error('The draft side is not a text file under 1 MB; it cannot be edited here.');
      setChoices((s) => ({ ...s, [c.path]: { take, text: f.content } }));
    } catch (e) {
      setChoices((s) => ({ ...s, [c.path]: { take, loadError: e } }));
    }
  }

  async function resolve() {
    if (!cd) return;
    setError(null);
    setResult(null);
    try {
      const resolutions: Resolution[] = [];
      const uploads: { probe: UploadProbe; bytes: Uint8Array }[] = [];
      setProgress('Hashing content…');
      for (const c of cd.conflicts) {
        const ch = choices[c.path]!;
        if (ch.take === 'content') {
          const id = await contentId(ch.text ?? '');
          uploads.push({ probe: { path: c.path, sha256: id.sha256, size: id.size }, bytes: id.bytes });
          resolutions.push({ path: c.path, take: 'content', new_blob: id.sha256 });
        } else {
          resolutions.push({ path: c.path, take: ch.take });
        }
      }
      if (uploads.length) {
        setProgress('Checking which content the draft still needs…');
        const check = await request<UploadCheckResponse>(`/drafts/${draft.draft_id}/uploads:check`, {
          method: 'POST',
          json: { items: uploads.map((u) => u.probe) },
        });
        const need = new Set(check.data.items.filter((i) => i.need).map((i) => i.sha256));
        const todo = uploads.filter((u) => need.has(u.probe.sha256));
        let n = 0;
        for (const u of todo) {
          n++;
          setProgress(`Uploading ${n} of ${todo.length}…`);
          // Content-addressed: no Idempotency-Key; re-uploading the same bytes is a 200.
          await request(`/drafts/${draft.draft_id}/uploads/${u.probe.sha256}`, { method: 'PUT', bytes: u.bytes });
        }
      }
      setProgress('Resolving…');
      const body = { expected_rev: cd.rev, resolutions };
      const res = await request<RevisionResult>(`/drafts/${draft.draft_id}/resolve`, { method: 'POST', json: body, idempotencyKey: idem.keyFor(body) });
      idem.done();
      setResult(res.data);
      setChoices({});
      onResolved(res.data);
    } catch (e) {
      // Retryable failures (network, 5xx, IDEM_IN_PROGRESS) keep the key so a retry
      // replays; anything else is a new attempt next time.
      if (isApiError(e) && !e.retryable && e.status !== 0) idem.done();
      setError(e);
    } finally {
      setProgress(null);
    }
  }

  return (
    <div className="stack-s">
      {result && <ResolvedNote result={result} />}
      <div className="alert alert-conflict">
        <strong>
          {cd.against} touched {cd.conflicts.length} of this draft&apos;s files in ways that do not merge.
        </strong>{' '}
        Pick a side per file. Everything is applied in one resolve call as r{cd.rev + 1}, or not at all.
      </div>

      {cd.conflicts.map((c) => (
        <ConflictCard key={c.path} c={c} cd={cd} draft={draft} choice={choices[c.path]} onPick={(t) => void pick(c, t)} onText={(text) => setChoices((s) => ({ ...s, [c.path]: { take: 'content', text } }))} disabled={!canWrite || progress !== null} />
      ))}

      <div className="resolve-bar">
        <button type="button" className="btn btn-primary btn-large" disabled={!all || contentPending || !canWrite || progress !== null} onClick={() => void resolve()}>
          {progress ? 'Working…' : `Resolve as r${cd.rev + 1}`}
        </button>
        <span className="muted small" aria-live="polite">
          {progress ??
            (!canWrite
              ? 'Your key has no write operation.'
              : all
                ? `One POST /drafts/${draft.draft_id}/resolve with expected_rev ${cd.rev}.`
                : `Pick a side for every file (${cd.conflicts.filter((c) => choices[c.path]).length} of ${cd.conflicts.length}).`)}
        </span>
      </div>

      <ErrorBox error={error} title="Resolve failed; nothing was applied">
        {isApiError(error) && error.code === 'BLOB_MISSING' && (
          <div className="small">
            <p>The server does not have this content in the draft&apos;s staging area:</p>
            <ul className="mono">
              {((error.details.missing as UploadProbe[] | undefined) ?? []).map((m) => (
                <li key={m.sha256}>
                  {m.path} · {shortHash(m.sha256)} · {m.size} B
                </li>
              ))}
            </ul>
            <p>Press Resolve again: it checks and uploads the content first.</p>
          </div>
        )}
        {isApiError(error) && error.code === 'REV_MISMATCH' && (
          <div className="small">
            <p>
              The draft is at r{String(error.details.current ?? '?')} now, not r{String(error.details.expected ?? cd.rev)}. Someone (or an agent) wrote to it
              meanwhile. Reload to see the current conflicts; your choices are lost.
            </p>
            <button type="button" className="btn btn-small" onClick={onStale}>
              Reload the draft
            </button>
          </div>
        )}
      </ErrorBox>
    </div>
  );
}

function ResolvedNote({ result }: { result: RevisionResult }) {
  return (
    <div className="alert alert-ok" role="status">
      Resolved as r{result.rev}. The draft is now <strong>{result.state}</strong>.
    </div>
  );
}

function ConflictCard({
  c,
  cd,
  draft,
  choice,
  onPick,
  onText,
  disabled,
}: {
  c: Conflict;
  cd: ConflictDetails;
  draft: Draft;
  choice: Choice | undefined;
  onPick: (t: Take) => void;
  onText: (t: string) => void;
  disabled: boolean;
}) {
  const tc = c.target_changes ?? [];
  const targetWho = tc.length ? tc.map((t) => `main@${t.seq} ${principalName(t.author)}${t.agent_session ? ' (agent)' : ''}`).join(', ') : cd.against;
  return (
    <article className="card flush conflict">
      <div className="card-bar wrap">
        <Link className="mono weight-500" to={treeHref(c.path, cd.against)}>
          {c.path}
        </Link>
        <span className="small muted">
          {c.kind.replace(/_/g, ' ')}
          {KIND_TEXT[c.kind] ? ` · ${KIND_TEXT[c.kind]}` : ''}
          {c.other_path ? ` · other path ${c.other_path}` : ''}
        </span>
        <span className="spacer" />
        <span className={`chip ${choice ? 'chip-green' : 'chip-red'}`}>{choice ? `take=${choice.take}` : 'unresolved'}</span>
      </div>

      {c.hunks && c.hunks.length > 0 ? (
        c.hunks.map((h, i) => <HunkView key={i} h={h} draft={draft} cd={cd} targetWho={targetWho} />)
      ) : (
        <div className="sides">
          <Side label="base" sub="common ancestor" text={c.base ? `content ${shortHash(c.base)}` : '(no file)'} cls="side-base" mono />
          <Side label="target" sub={targetWho} text={c.target ? `content ${shortHash(c.target)}` : '(deleted)'} cls="side-target" mono />
          <Side label="draft" sub={`r${cd.rev} (${principalName(draft.owner)})`} text={c.draft ? `content ${shortHash(c.draft)}` : '(deleted)'} cls="side-draft" mono />
        </div>
      )}

      <div className="choice-bar" role="radiogroup" aria-label={`Resolve ${c.path}`}>
        {c.resolve.map((t) => (
          <button key={t} type="button" role="radio" aria-checked={choice?.take === t} className={`btn btn-choice${choice?.take === t ? ' btn-choice-on' : ''}`} disabled={disabled} onClick={() => onPick(t)}>
            {TAKE_LABEL[t] ?? t}
          </button>
        ))}
        {choice?.take === 'target' && <span className="small muted">Drops the draft&apos;s change to this file.</span>}
        {choice?.take === 'draft' && <span className="small muted">Keeps the draft&apos;s whole file over the target.</span>}
      </div>

      {choice?.take === 'content' && (
        <div className="content-editor">
          {choice.loading ? <Loading label="Loading the draft side…" /> : null}
          <ErrorBox error={choice.loadError} title="Could not load the draft side" />
          {choice.text !== undefined && (
            <>
              <label className="small muted" htmlFor={`edit-${c.path}`}>
                New content for <span className="mono">{c.path}</span> (prefilled from the draft side; uploaded to this draft before resolving)
              </label>
              <textarea id={`edit-${c.path}`} className="textarea mono" spellCheck={false} rows={Math.min(24, Math.max(6, choice.text.split('\n').length + 1))} value={choice.text} onChange={(e) => onText(e.target.value)} disabled={disabled} />
            </>
          )}
        </div>
      )}
    </article>
  );
}

function range(r: { from: number; to: number }): string {
  if (r.to < r.from) return `empty at ${r.from}`;
  return r.from === r.to ? `line ${r.from}` : `lines ${r.from}–${r.to}`;
}

function HunkView({ h, draft, cd, targetWho }: { h: Hunk; draft: Draft; cd: ConflictDetails; targetWho: string }) {
  const trunc = h.truncated ? '(long: text omitted, read these lines in the file)' : '';
  return (
    <div className="sides">
      <Side label="base" sub={range(h.base_lines)} text={h.base ?? trunc} cls="side-base" />
      <Side label={`target · ${cd.against}`} sub={`${range(h.target_lines)} · ${targetWho}`} text={h.target ?? trunc} cls="side-target" />
      <Side label={`draft · r${cd.rev}`} sub={`${range(h.draft_lines)} · ${principalName(draft.owner)}`} text={h.draft ?? trunc} cls="side-draft" />
    </div>
  );
}

function Side({ label, sub, text, cls, mono }: { label: string; sub: string; text: string; cls: string; mono?: boolean }) {
  return (
    <div className={`side ${cls}`}>
      <div className="side-label">
        <span className="weight-600">{label}</span> <span className="side-sub">{sub}</span>
      </div>
      <pre className={`side-text mono${mono ? ' muted' : ''}`}>{text === '' ? '(empty)' : text}</pre>
    </div>
  );
}
