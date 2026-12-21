import { useState } from 'react';
import { Link, useSearchParams } from 'react-router';
import { AgentBadge, Empty, ErrorBox, Loading, StateChip } from '../components/ui';
import { get } from '../lib/api';
import { absoluteTime, relativeTime } from '../lib/format';
import { useLoad } from '../lib/hooks';
import { useSession } from '../lib/session';
import type { Draft, DraftList, DraftState } from '../lib/types';
import { lineAt, principalName } from '../lib/version';

// GET /drafts filters by state; without `state` it returns the non-terminal ones.
const TABS: { id: string; label: string; states: DraftState[] | null }[] = [
  { id: 'active', label: 'Active', states: null },
  { id: 'open', label: 'Open', states: ['open'] },
  { id: 'conflicted', label: 'Conflicted', states: ['conflicted'] },
  { id: 'merged', label: 'Merged', states: ['merged'] },
  { id: 'abandoned', label: 'Abandoned & expired', states: ['abandoned', 'expired'] },
];

export function DraftsPage() {
  const { repo, me } = useSession();
  const [params, setParams] = useSearchParams();
  const tab = TABS.find((t) => t.id === params.get('state')) ?? TABS[0]!;
  const owner = params.get('owner') ?? '';
  const onlyRepo = params.get('all') !== '1';
  const [ownerInput, setOwnerInput] = useState(owner);
  const [pages, setPages] = useState<{ cursor: string | null; prev: Draft[] }>({ cursor: null, prev: [] });

  const prefix = onlyRepo ? repo?.prefix : undefined;
  const list = useLoad(
    (signal) => get<DraftList>('/drafts', { state: tab.states ?? undefined, owner: owner || undefined, prefix, cursor: pages.cursor, limit: 50 }, signal),
    [tab.id, owner, prefix, pages.cursor],
  );

  function update(next: Record<string, string | null>) {
    const p = new URLSearchParams(params);
    for (const [k, v] of Object.entries(next)) {
      if (v === null || v === '') p.delete(k);
      else p.set(k, v);
    }
    setPages({ cursor: null, prev: [] });
    setParams(p, { replace: true });
  }

  const rows = [...pages.prev, ...(list.data?.drafts ?? [])];

  return (
    <div className="stack">
      <div className="page-head">
        <h1 className="h1">Drafts</h1>
        <p className="muted">
          Changes in progress, kept on the server. {owner ? (
            <>
              Showing drafts of <span className="mono">{owner}</span>.
            </>
          ) : (
            <>
              Showing your drafts (<span className="mono">{me?.principal}</span>).
            </>
          )}
        </p>
      </div>

      <div className="toolbar">
        <div className="filters" role="group" aria-label="Filter by state">
          {TABS.map((t) => (
            <button key={t.id} type="button" className={`pill${t.id === tab.id ? ' pill-on' : ''}`} aria-pressed={t.id === tab.id} onClick={() => update({ state: t.id === 'active' ? null : t.id })}>
              {t.label}
            </button>
          ))}
        </div>
        <span className="spacer" />
        <form
          className="row gap-s"
          onSubmit={(e) => {
            e.preventDefault();
            update({ owner: ownerInput.trim() || null });
          }}
        >
          <label htmlFor="owner" className="small muted">
            Owner
          </label>
          <input id="owner" className="input input-small mono" placeholder="user:alice" value={ownerInput} onChange={(e) => setOwnerInput(e.target.value)} />
          <button type="submit" className="btn btn-small">
            Show
          </button>
        </form>
        {repo && (
          <label className="row gap-s small">
            <input type="checkbox" checked={onlyRepo} onChange={(e) => update({ all: e.target.checked ? null : '1' })} />
            only under <span className="mono">{repo.prefix}</span>
          </label>
        )}
      </div>

      <ErrorBox error={list.error} title="Could not list drafts" onRetry={list.reload} />
      {list.loading && !list.data && rows.length === 0 ? <Loading /> : null}
      {list.data && rows.length === 0 && (
        <Empty title="No drafts here">
          Open one with <span className="mono">hum draft new &quot;title&quot; --paths {repo?.prefix ?? '/repo/'}</span> or from an agent.
        </Empty>
      )}
      {rows.length > 0 && (
        <div className="card flush table-scroll">
          <table className="table drafts-table">
            <thead>
              <tr>
                <th scope="col">Draft</th>
                <th scope="col">State</th>
                <th scope="col">Who</th>
                <th scope="col">Base · rev</th>
                <th scope="col">Conflicts</th>
                <th scope="col">Expires</th>
              </tr>
            </thead>
            <tbody>
              {rows.map((d) => (
                <DraftRow key={d.draft_id} d={d} />
              ))}
            </tbody>
          </table>
        </div>
      )}
      {list.data?.next_cursor && (
        <button type="button" className="btn" onClick={() => setPages({ cursor: list.data!.next_cursor, prev: rows })}>
          More
        </button>
      )}
      <p className="muted small">Stacked drafts show their parent. Abandoned and expired drafts can be restored within 30 days of closing.</p>
    </div>
  );
}

function DraftRow({ d }: { d: Draft }) {
  const terminal = ['merged', 'abandoned', 'expired', 'folded'].includes(d.state);
  return (
    <tr>
      <td>
        <Link to={`/drafts/${d.draft_id}`} className="weight-600 title-link">
          {d.title || '(untitled)'}
        </Link>
        <div className="mono small muted">
          {d.draft_id} · {d.paths.join(', ')}
        </div>
        {d.base.stacked_on && (
          <div className="small text-agent">
            stacked on{' '}
            <Link className="mono" to={`/drafts/${d.base.stacked_on}`}>
              {d.base.stacked_on}
            </Link>
            {d.base.stacked_on_rev ? ` r${d.base.stacked_on_rev}` : ''}
          </div>
        )}
      </td>
      <td>
        <StateChip state={d.state} />
      </td>
      <td>
        <div className="weight-500">{principalName(d.owner)}</div>
        <AgentBadge by={d.by} />
      </td>
      <td className="mono small">
        {lineAt(d.base.ref, d.base.seq)}
        <br />r{d.rev}
      </td>
      <td className="small">{d.conflicts > 0 ? <span className="text-red weight-600">{d.conflicts}</span> : <span className="muted">—</span>}</td>
      <td className="small muted">
        {d.state === 'merged' ? (
          d.merged_seq ? (
            <>merged as {lineAt(d.ref, d.merged_seq)}</>
          ) : (
            'merged'
          )
        ) : terminal ? (
          d.restore_until && Date.parse(d.restore_until) > Date.now() ? (
            <span title={absoluteTime(d.restore_until)}>restore {relativeTime(d.restore_until)}</span>
          ) : (
            'closed'
          )
        ) : (
          <span title={absoluteTime(d.expires_at)}>{relativeTime(d.expires_at)}</span>
        )}
      </td>
    </tr>
  );
}
