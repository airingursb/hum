import { useCallback, useEffect, useRef, useState } from 'react';
import { Link } from 'react-router';
import { AgentBadge, Card, Empty, ErrorBox, Loading, StateChip, VersionChip } from '../components/ui';
import { get, isApiError } from '../lib/api';
import { agentLabel, relativeTime } from '../lib/format';
import { useLoad } from '../lib/hooks';
import { useSession } from '../lib/session';
import type { ActiveChangesResponse, Changeset, DraftList, HiddenChangeset, Ref, RefList, Repo } from '../lib/types';
import { lineAt, principalName, treeHref } from '../lib/version';

// There is no feed endpoint yet: the feed walks GET /changesets/{seq}
// backwards from the main head and keeps the ones touching this repo.
const BATCH = 20;
const WANT = 10;
const MAX_SCAN = 200;

type Filter = 'all' | 'people' | 'agents';

interface Feed {
  items: Changeset[];
  next: number; // next seq to look at, 0 = reached the start
  scanning: boolean;
  error: unknown;
}

function touchesRepo(cs: Changeset, repo: Repo): boolean {
  return cs.files.some((f) => f.path.startsWith(repo.prefix));
}

export function ActivityPage() {
  const { repo } = useSession();
  const refs = useLoad((signal) => get<RefList>('/refs', undefined, signal), []);
  const main = refs.data?.refs.find((r) => r.name === 'main');

  if (!repo) {
    return (
      <div className="page-head">
        <h1 className="h1">Activity</h1>
        <Empty title="No repos you can read">Your key covers no repo root. Ask an admin for a key on a repo, e.g. /demo/.</Empty>
      </div>
    );
  }

  return (
    <div className="two-col">
      <section className="col-main">
        <div className="page-head">
          <h1 className="h1">
            Activity on <span className="mono weight-500">{repo.prefix}</span>
          </h1>
          <p className="muted">
            Merges into <span className="mono">main</span> touching this repo · newest first
          </p>
        </div>
        <ErrorBox error={refs.error} title="Could not read lines" onRetry={refs.reload} />
        {refs.loading && !refs.data ? <Loading /> : main ? <MergeFeed key={`${repo.name}:${main.head_seq}`} repo={repo} head={main.head_seq} /> : null}
      </section>
      <aside className="col-side">
        <OpenDrafts repo={repo} />
        <ActiveChanges repo={repo} />
        <Lines refs={refs.data?.refs} repo={repo} />
      </aside>
    </div>
  );
}

function MergeFeed({ repo, head }: { repo: Repo; head: number }) {
  const [feed, setFeed] = useState<Feed>({ items: [], next: head, scanning: false, error: null });
  const [filter, setFilter] = useState<Filter>('all');
  const live = useRef(true);

  const loadMore = useCallback(
    async (from: number) => {
      setFeed((f) => ({ ...f, scanning: true, error: null }));
      const found: Changeset[] = [];
      let seq = from;
      let scanned = 0;
      try {
        while (seq >= 1 && found.length < WANT && scanned < MAX_SCAN) {
          const seqs: number[] = [];
          for (let s = seq; s >= 1 && seqs.length < BATCH; s--) seqs.push(s);
          const page = await Promise.all(
            seqs.map((s) =>
              get<Changeset | HiddenChangeset>(`/changesets/${s}`).catch((e: unknown) => {
                // A gap (e.g. a seq on another line) is not fatal for the feed.
                if (isApiError(e) && e.status === 404) return null;
                throw e;
              }),
            ),
          );
          for (const cs of page) {
            if (cs && !('hidden' in cs && cs.hidden) && touchesRepo(cs as Changeset, repo)) found.push(cs as Changeset);
          }
          scanned += seqs.length;
          seq -= seqs.length;
        }
        if (live.current) setFeed((f) => ({ items: [...f.items, ...found], next: Math.max(seq, 0), scanning: false, error: null }));
      } catch (e) {
        if (live.current) setFeed((f) => ({ ...f, scanning: false, error: e }));
      }
    },
    [repo],
  );

  useEffect(() => {
    live.current = true;
    void loadMore(head);
    return () => {
      live.current = false;
    };
  }, [head, loadMore]);

  const shown = feed.items.filter((cs) => (filter === 'all' ? true : filter === 'agents' ? !!agentLabel(cs.by) : !agentLabel(cs.by)));

  return (
    <>
      <div className="filters" role="group" aria-label="Filter activity">
        {(
          [
            ['all', 'All'],
            ['people', 'People'],
            ['agents', 'Agents'],
          ] as const
        ).map(([id, label]) => (
          <button key={id} type="button" className={`pill${filter === id ? ' pill-on' : ''}`} aria-pressed={filter === id} onClick={() => setFilter(id)}>
            {label}
          </button>
        ))}
      </div>
      <ErrorBox error={feed.error} title="Could not read changesets" onRetry={() => void loadMore(feed.next)} />
      {shown.length === 0 && !feed.scanning && !feed.error && (
        <Empty title={feed.items.length ? 'Nothing for this filter' : 'No merges yet'}>
          {feed.items.length ? 'Try All.' : `Nothing merged under ${repo.prefix} in the last ${head} versions you can read.`}
        </Empty>
      )}
      <ol className="feed">
        {shown.map((cs) => (
          <FeedItem key={cs.seq} cs={cs} repo={repo} />
        ))}
      </ol>
      {feed.scanning ? (
        <Loading label="Reading changesets…" />
      ) : feed.next >= 1 ? (
        <button type="button" className="btn" onClick={() => void loadMore(feed.next)}>
          Load older (from main@{feed.next})
        </button>
      ) : feed.items.length > 0 ? (
        <p className="muted small">That is everything since main@1.</p>
      ) : null}
    </>
  );
}

const KIND_CHIP: Record<string, [string, string]> = {
  normal: ['Merged', 'chip-green'],
  revert: ['Revert', 'chip-red'],
  import: ['Import', 'chip-gray'],
  cherry_pick: ['Cherry-pick', 'chip-purple'],
  purge: ['Purge', 'chip-gray'],
};

function FeedItem({ cs, repo }: { cs: Changeset; repo: Repo }) {
  const [label, cls] = KIND_CHIP[cs.kind] ?? [cs.kind, 'chip-gray'];
  const version = lineAt(cs.ref, cs.seq);
  const by = cs.by;
  const onBehalf = by.on_behalf_of && by.on_behalf_of !== by.author ? principalName(by.on_behalf_of) : null;
  const files = cs.files.filter((f) => f.path.startsWith(repo.prefix));
  const title = cs.message.split('\n')[0] || '(no message)';
  return (
    <li className="card feed-item">
      <div className="feed-line">
        <span className={`chip chip-square ${cls}`}>{label}</span>
        <span className="weight-600" title={by.author}>
          {by.author_name || principalName(by.author)}
        </span>
        <AgentBadge by={by} />
        <span className="muted">{onBehalf ? `merged for ${onBehalf}` : 'merged'}</span>
        <span className="spacer" />
        <time className="muted small" dateTime={cs.created_at} title={cs.created_at}>
          {relativeTime(cs.created_at)}
        </time>
      </div>
      <div className="feed-title">
        {cs.draft_id ? (
          <Link to={`/drafts/${cs.draft_id}`} className="title-link">
            {title}
          </Link>
        ) : (
          <span className="title-link">{title}</span>
        )}
      </div>
      <div className="meta mono">
        <VersionChip version={version} path={repo.prefix} />
        {cs.draft_id && (
          <span>
            {cs.draft_id}
            {cs.draft_rev ? ` r${cs.draft_rev}` : ''}
          </span>
        )}
        <span>
          {cs.file_count} file{cs.file_count === 1 ? '' : 's'}
        </span>
        {cs.auto_merged_files ? <span>{cs.auto_merged_files} auto-merged</span> : null}
        {by.agent_session && <span>session {by.agent_session}</span>}
        {by.ticket && <span>ticket {by.ticket}</span>}
        {by.key_id && <span title={by.key_id}>key {by.key_id.slice(0, 10)}…</span>}
      </div>
      {files.length > 0 && (
        <ul className="feed-files mono">
          {files.slice(0, 6).map((f) => (
            <li key={f.path}>
              <span className={`op-dot op-${f.op}`} title={f.op} aria-label={f.op} />
              {f.op === 'delete' ? <span className="muted">{f.path}</span> : <Link to={treeHref(f.path, version)}>{f.path}</Link>}
            </li>
          ))}
          {files.length > 6 && <li className="muted">and {files.length - 6} more</li>}
        </ul>
      )}
    </li>
  );
}

function OpenDrafts({ repo }: { repo: Repo }) {
  const drafts = useLoad((signal) => get<DraftList>('/drafts', { prefix: repo.prefix, limit: 20 }, signal), [repo.prefix]);
  return (
    <Card title="Your open drafts" actions={<Link to="/drafts" className="small">All drafts</Link>}>
      <ErrorBox error={drafts.error} onRetry={drafts.reload} />
      {drafts.loading && !drafts.data ? <Loading /> : null}
      {drafts.data && drafts.data.drafts.length === 0 && <p className="muted small">No open drafts under {repo.prefix}.</p>}
      <ul className="side-list">
        {drafts.data?.drafts.map((d) => (
          <li key={d.draft_id}>
            <Link to={`/drafts/${d.draft_id}`} className="weight-600">
              {d.title || d.draft_id}
            </Link>
            <div className="row gap-s wrap small">
              <StateChip state={d.state} />
              <span className="mono muted">
                r{d.rev} · base {lineAt(d.base.ref, d.base.seq)}
              </span>
              {d.conflicts > 0 && <span className="text-red">{d.conflicts} conflict{d.conflicts === 1 ? '' : 's'}</span>}
            </div>
          </li>
        ))}
      </ul>
    </Card>
  );
}

function ActiveChanges({ repo }: { repo: Repo }) {
  const ac = useLoad((signal) => get<ActiveChangesResponse>('/active-changes', { paths: [repo.prefix] }, signal), [repo.prefix]);
  // One row per path with the drafts that changed it (declared-only scopes are folded into the prefix row).
  const byPath = new Map<string, Set<string>>();
  for (const it of ac.data?.items ?? []) {
    const p = it.how === 'declared' ? (it.scope ?? it.path) : it.path;
    if (!byPath.has(p)) byPath.set(p, new Set());
    byPath.get(p)!.add(it.draft_id);
  }
  const rows = [...byPath.entries()].sort((a, b) => b[1].size - a[1].size || a[0].localeCompare(b[0]));
  return (
    <Card title="Being changed right now">
      <p className="muted small card-sub">Live drafts touching this repo, from active-change hints. Hints never block.</p>
      <ErrorBox error={ac.error} onRetry={ac.reload} />
      {ac.loading && !ac.data ? <Loading /> : null}
      {ac.data && rows.length === 0 && <p className="muted small">No live drafts here.</p>}
      <ul className="hint-list mono">
        {rows.slice(0, 12).map(([p, ids]) => (
          <li key={p}>
            {p.endsWith('/') ? <span>{p}</span> : <Link to={treeHref(p)}>{p}</Link>}
            <span className={ids.size > 1 ? 'text-agent' : 'muted'}>
              {ids.size} draft{ids.size === 1 ? '' : 's'}
            </span>
          </li>
        ))}
      </ul>
    </Card>
  );
}

function Lines({ refs, repo }: { refs: Ref[] | undefined; repo: Repo }) {
  if (!refs) return null;
  return (
    <Card title="Lines">
      <dl className="lines">
        {refs.map((r) => (
          <div key={r.name} className="line-row">
            <dt className="mono">{r.name}</dt>
            <dd>
              <Link className="mono" to={treeHref(repo.prefix, lineAt(r.name, r.head_seq))}>
                @{r.head_seq}
              </Link>
              {r.frozen && <span className="chip chip-red chip-tiny">frozen</span>}
              {r.kind === 'legacy' && <span className="muted small"> read-only git history</span>}
            </dd>
          </div>
        ))}
        {repo.export_remote && (
          <div className="line-row">
            <dt>git export</dt>
            <dd className="muted small">
              {repo.export_remote}
              {repo.last_exported_seq ? ` · @${repo.last_exported_seq}` : ''}
            </dd>
          </div>
        )}
      </dl>
    </Card>
  );
}
