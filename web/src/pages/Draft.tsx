import { useState } from 'react';
import { Link, useParams, useSearchParams } from 'react-router';
import { DiffFile } from '../components/DiffView';
import { AgentBadge, Card, Empty, ErrorBox, Loading, StateChip, VersionChip } from '../components/ui';
import { ConflictsTab } from './Conflicts';
import { get, isApiError, request } from '../lib/api';
import { absoluteTime, isActiveState, relativeTime } from '../lib/format';
import { useIdempotencyKey, useLoad } from '../lib/hooks';
import { useSession } from '../lib/session';
import type { ActiveChangesResponse, Draft, DiffResponse, MergeResponse } from '../lib/types';
import { lineAt, principalName, treeHref } from '../lib/version';

type Tab = 'changes' | 'conflicts';

export function DraftPage() {
  const { id = '' } = useParams();
  const [params, setParams] = useSearchParams();
  const draft = useLoad((signal) => get<Draft>(`/drafts/${encodeURIComponent(id)}`, undefined, signal), [id]);
  const [notice, setNotice] = useState<string | null>(null);
  const d = draft.data;
  const tab: Tab = (params.get('tab') as Tab | null) ?? (d && d.conflicts > 0 ? 'conflicts' : 'changes');
  const setTab = (t: Tab) => {
    const p = new URLSearchParams(params);
    p.set('tab', t);
    setParams(p, { replace: true });
  };

  if (draft.error && !d) {
    return (
      <div className="stack">
        <Link to="/drafts" className="small">
          ← Drafts
        </Link>
        {isApiError(draft.error) && draft.error.code === 'NOT_FOUND' ? (
          <Empty title="Draft not found">
            <span className="mono">{id}</span> does not exist, or your key may not read it (drafts are readable by their owner and by keys with merge on all
            their paths).
          </Empty>
        ) : (
          <ErrorBox error={draft.error} title="Could not read the draft" onRetry={draft.reload} />
        )}
      </div>
    );
  }
  if (!d) return <Loading />;

  return (
    <div className="stack">
      <div className="draft-head">
        <Link to="/drafts" className="small">
          ← Drafts
        </Link>
        <div className="row gap wrap">
          <h1 className="h1">{d.title || '(untitled draft)'}</h1>
          <StateChip state={d.state} />
        </div>
        <p className="mono small muted draft-meta">
          {d.draft_id} · r{d.rev} · base {lineAt(d.base.ref, d.base.seq)}
          {d.base.stacked_on ? (
            <>
              {' '}
              · stacked on <Link to={`/drafts/${d.base.stacked_on}`}>{d.base.stacked_on}</Link>
              {d.base.stacked_on_rev ? ` r${d.base.stacked_on_rev}` : ''}
            </>
          ) : null}{' '}
          · scope {d.paths.join(', ')}
        </p>
        <p className="draft-by">
          Opened by <strong>{d.by?.author_name || principalName(d.by?.author ?? d.owner)}</strong> <AgentBadge by={d.by} />
          {d.by?.agent_session ? <span className="muted small mono"> session {d.by.agent_session}</span> : null}
          {principalName(d.owner) !== principalName(d.by?.author ?? d.owner) ? (
            <>
              {' '}
              for <strong>{principalName(d.owner)}</strong>
            </>
          ) : null}
          {d.by?.key_id ? <span className="muted small"> with key <span className="mono">{d.by.key_id}</span></span> : null}
          {d.ticket ? <span className="muted small"> · ticket {d.ticket}</span> : null}
          <span className="muted small">
            {' '}
            · updated <time dateTime={d.updated_at}>{relativeTime(d.updated_at)}</time>
          </span>
        </p>
      </div>

      <div role="tablist" aria-label="Draft sections" className="tabs">
        <button type="button" role="tab" aria-selected={tab === 'changes'} className={`tab${tab === 'changes' ? ' tab-on' : ''}`} onClick={() => setTab('changes')}>
          Changes{d.files ? ` · ${d.files.length} file${d.files.length === 1 ? '' : 's'}` : ''}
        </button>
        <button type="button" role="tab" aria-selected={tab === 'conflicts'} className={`tab${tab === 'conflicts' ? ' tab-on' : ''}`} onClick={() => setTab('conflicts')}>
          Conflicts{d.conflicts ? ` · ${d.conflicts}` : ''}
        </button>
      </div>

      <div className="two-col">
        <section className="col-main" role="tabpanel">
          {notice && (
            <div className="alert alert-ok" role="status">
              {notice}
            </div>
          )}
          {tab === 'changes' ? (
            <ChangesTab key={`${d.draft_id}@${d.rev}`} draft={d} />
          ) : (
            <ConflictsTab
              key={`${d.draft_id}@${d.rev}`}
              draft={d}
              onResolved={(r) => {
                setNotice(`Resolved as r${r.rev}. The draft is now ${r.state}.`);
                draft.reload();
                setTab('changes');
              }}
              onStale={draft.reload}
            />
          )}
        </section>
        <aside className="col-side">
          <Actions draft={d} reload={draft.reload} showConflicts={() => setTab('conflicts')} />
          <FilesCard draft={d} />
          <AlsoChanging draft={d} />
        </aside>
      </div>
    </div>
  );
}

function ChangesTab({ draft }: { draft: Draft }) {
  const [against, setAgainst] = useState('base');
  const diff = useLoad(
    (signal) => get<DiffResponse>(`/drafts/${draft.draft_id}/diff`, { format: 'unified', against, rev: draft.rev || undefined }, signal),
    [draft.draft_id, draft.rev, against],
  );
  const [allOpen, setAllOpen] = useState(true);
  const [gen, setGen] = useState(0);
  if (draft.rev === 0) return <Empty title="No changes yet">The draft is open but nothing has been written to it.</Empty>;
  return (
    <div className="stack-s">
      <div className="toolbar">
        <span className="small muted">
          {diff.data ? (
            <>
              <span className="mono">{diff.data.from}</span> → <span className="mono">{diff.data.to}</span>
            </>
          ) : null}
        </span>
        <span className="spacer" />
        <label className="row gap-s small">
          <span className="muted">Compare r{draft.rev} with</span>
          <select value={against} onChange={(e) => setAgainst(e.target.value)}>
            <option value="base">its base</option>
            {Array.from({ length: Math.max(draft.rev - 1, 0) }, (_, i) => draft.rev - 1 - i).map((r) => (
              <option key={r} value={`r${r}`}>
                r{r}
              </option>
            ))}
          </select>
        </label>
        <button
          type="button"
          className="btn btn-small"
          onClick={() => {
            setAllOpen((o) => !o);
            setGen((g) => g + 1);
          }}
        >
          {allOpen ? 'Collapse all' : 'Expand all'}
        </button>
      </div>
      <ErrorBox error={diff.error} title="Could not read the diff" onRetry={diff.reload} />
      {diff.loading && !diff.data ? <Loading /> : null}
      {diff.data && diff.data.entries.length === 0 && <Empty title="No differences">This revision equals what it is compared with.</Empty>}
      {diff.data?.entries.map((e) => (
        <DiffFile key={`${e.path}:${gen}`} entry={e} defaultOpen={allOpen} />
      ))}
    </div>
  );
}

function Actions({ draft, reload, showConflicts }: { draft: Draft; reload: () => void; showConflicts: () => void }) {
  const { can, me } = useSession();
  const idem = useIdempotencyKey();
  const [busy, setBusy] = useState<string | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [merged, setMerged] = useState<MergeResponse | null>(null);

  const active = isActiveState(draft.state);
  const restorable = (draft.state === 'abandoned' || draft.state === 'expired') && !!draft.restore_until && Date.parse(draft.restore_until) > Date.now();
  const canMerge = can('merge');
  const canWrite = can('write');
  const isOwner = me?.principal === draft.owner;

  async function run(action: 'merge' | 'abandon' | 'restore') {
    const body = action === 'merge' ? { rev: draft.rev } : undefined;
    const key = idem.keyFor({ action, draft: draft.draft_id, rev: draft.rev, body });
    setBusy(action);
    setError(null);
    try {
      const res = await request<MergeResponse | Draft>(`/drafts/${draft.draft_id}/${action}`, { method: 'POST', json: body, idempotencyKey: key });
      idem.done();
      if (action === 'merge') setMerged(res.data as MergeResponse);
      reload();
    } catch (e) {
      // A conflict or a closed draft is a new state, not a retry: the next click gets a new key.
      if (isApiError(e) && !e.retryable) idem.done();
      setError(e);
      if (isApiError(e) && (e.code === 'MERGE_CONFLICT' || e.code === 'CONFLICT_UNRESOLVED')) {
        reload();
        showConflicts();
      }
    } finally {
      setBusy(null);
    }
  }

  let mergeHint: string;
  if (draft.state === 'merged') mergeHint = draft.merged_seq ? `Merged as ${lineAt(draft.ref, draft.merged_seq)}.` : 'Merged.';
  else if (!active) mergeHint = `The draft is ${draft.state}.`;
  else if (draft.conflicts > 0) mergeHint = `Blocked: ${draft.conflicts} unresolved conflict${draft.conflicts === 1 ? '' : 's'}.`;
  else if (draft.rev === 0) mergeHint = 'Nothing written yet.';
  else if (!canMerge) mergeHint = 'Your key has no merge operation. Someone with merge on these paths can merge it.';
  else mergeHint = `One compare-and-swap on ${draft.ref}; files the line changed since the base are merged three-way.`;

  const mergeDisabled = !active || draft.conflicts > 0 || draft.rev === 0 || !canMerge || busy !== null;

  return (
    <Card title="Merge">
      {merged ? (
        <div className="alert alert-ok">
          {merged.unchanged ? (
            <>
              Nothing to add: every file already equals <VersionChip version={lineAt(merged.ref, merged.seq)} />. The draft is closed as merged.
            </>
          ) : (
            <>
              Merged as <VersionChip version={lineAt(merged.ref, merged.seq)} path={draft.paths[0]} />
              {merged.attempts > 1 ? ` after ${merged.attempts} attempts` : ''}.
            </>
          )}
        </div>
      ) : null}
      <button type="button" className="btn btn-merge btn-block" disabled={mergeDisabled} onClick={() => void run('merge')}>
        {busy === 'merge' ? 'Merging…' : draft.state === 'merged' ? 'Merged' : `Merge r${draft.rev} into ${draft.ref}`}
      </button>
      <p className="muted small">{mergeHint}</p>
      {draft.state === 'merged' && draft.merged_seq && draft.paths[0] && (
        <Link className="small" to={treeHref(draft.paths[0], lineAt(draft.ref, draft.merged_seq))}>
          Browse {lineAt(draft.ref, draft.merged_seq)}
        </Link>
      )}
      <ErrorBox error={error} title={`Could not ${busy ?? 'finish'}`}>
        {isApiError(error) && error.code === 'REV_MISMATCH' ? (
          <p className="small">
            The draft moved to r{String(error.details.current ?? '?')} while you were looking.{' '}
            <button type="button" className="btn btn-small" onClick={reload}>
              Reload the draft
            </button>
          </p>
        ) : null}
      </ErrorBox>
      <div className="divider" />
      <div className="row gap wrap">
        {active && (
          <button
            type="button"
            className="btn btn-danger-ghost btn-small"
            disabled={!canWrite || busy !== null}
            title={!canWrite ? 'Your key has no write operation' : undefined}
            onClick={() => {
              if (window.confirm(`Abandon “${draft.title ?? draft.draft_id}”? It can be restored for 30 days.`)) void run('abandon');
            }}
          >
            {busy === 'abandon' ? 'Abandoning…' : 'Abandon'}
          </button>
        )}
        {(draft.state === 'abandoned' || draft.state === 'expired') && (
          <button
            type="button"
            className="btn btn-small"
            disabled={!restorable || !canWrite || busy !== null}
            title={!restorable ? 'The 30-day restore window has passed' : !canWrite ? 'Your key has no write operation' : undefined}
            onClick={() => void run('restore')}
          >
            {busy === 'restore' ? 'Restoring…' : 'Restore'}
          </button>
        )}
        {active && !isOwner && <span className="muted small">Only the owner (or an admin) can abandon.</span>}
        {draft.restore_until && !active && (
          <span className="muted small" title={absoluteTime(draft.restore_until)}>
            {restorable ? `Restorable until ${absoluteTime(draft.restore_until)}` : 'Restore window closed'}
          </span>
        )}
        {active && (
          <span className="muted small" title={absoluteTime(draft.expires_at)}>
            Expires {relativeTime(draft.expires_at)}
          </span>
        )}
      </div>
    </Card>
  );
}

function FilesCard({ draft }: { draft: Draft }) {
  const files = draft.files ?? [];
  return (
    <Card title={`Files · ${files.length}`}>
      {files.length === 0 ? (
        <p className="muted small">No files written.</p>
      ) : (
        <ul className="side-list mono small">
          {files.map((f) => (
            <li key={f.path} className="row gap-s">
              <span className={`op-dot op-${f.op}`} title={f.op} aria-label={f.op} />
              {f.op === 'delete' ? (
                <span className="muted">{f.path}</span>
              ) : (
                <Link to={treeHref(f.path, `draft/${draft.draft_id}`)}>{f.path}</Link>
              )}
              <span className="muted">r{f.rev}</span>
            </li>
          ))}
        </ul>
      )}
    </Card>
  );
}

function AlsoChanging({ draft }: { draft: Draft }) {
  const ac = useLoad(
    (signal) =>
      draft.paths.length && isActiveState(draft.state)
        ? get<ActiveChangesResponse>('/active-changes', { paths: draft.paths.slice(0, 100), exclude_draft: draft.draft_id }, signal)
        : undefined,
    [draft.draft_id, draft.paths.join(','), draft.state],
  );
  const others = new Map<string, { title: string; owner: string; paths: string[] }>();
  for (const it of ac.data?.items ?? []) {
    if (it.draft_id === draft.draft_id) continue;
    const o = others.get(it.draft_id) ?? { title: it.title ?? it.draft_id, owner: it.owner, paths: [] };
    o.paths.push(it.how === 'declared' ? `${it.scope ?? it.path} (declared)` : it.path);
    others.set(it.draft_id, o);
  }
  if (!isActiveState(draft.state)) return null;
  return (
    <Card title="Also changing these paths">
      <ErrorBox error={ac.error} />
      {ac.loading && !ac.data ? <Loading /> : null}
      {ac.data && others.size === 0 && <p className="muted small">No other live draft touches this scope.</p>}
      <ul className="side-list small">
        {[...others.entries()].map(([id, o]) => (
          <li key={id}>
            <Link to={`/drafts/${id}`} className="weight-600">
              {o.title}
            </Link>{' '}
            <span className="muted">({principalName(o.owner)})</span>
            <div className="mono muted">{o.paths.join(', ')}</div>
          </li>
        ))}
      </ul>
      {others.size > 0 && <p className="muted small">Hints only; they never block a merge.</p>}
    </Card>
  );
}
