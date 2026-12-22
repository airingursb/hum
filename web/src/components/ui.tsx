import { useState, type ReactNode } from 'react';
import { Link } from 'react-router';
import { ApiError, isApiError } from '../lib/api';
import { agentLabel, stateLabel } from '../lib/format';
import type { DraftState, Provenance } from '../lib/types';
import { principalName, treeHref } from '../lib/version';

/** An error from humd (or the network) with its code, `next` hints and request id. */
export function ErrorBox({ error, title, onRetry, children }: { error: unknown; title?: string; onRetry?: () => void; children?: ReactNode }) {
  if (!error) return null;
  const e: ApiError | null = isApiError(error) ? error : null;
  const message = e ? e.message : error instanceof Error ? error.message : String(error);
  return (
    <div className="alert alert-error" role="alert">
      <div className="alert-head">
        <strong>{title ?? 'Something went wrong'}</strong>
        {e && <code className="code-chip">{e.code}</code>}
        {e && e.status > 0 && <span className="muted small">HTTP {e.status}</span>}
      </div>
      <p className="alert-body">{message}</p>
      {children}
      {e && e.next.length > 0 && (
        <div className="next">
          <span className="muted small">Next</span>
          <ul>
            {e.next.map((n) => (
              <li key={n}>
                <code>{n}</code>
              </li>
            ))}
          </ul>
        </div>
      )}
      <div className="alert-foot">
        {e?.requestId && (
          <span className="muted small mono">
            request_id {e.requestId}
          </span>
        )}
        {onRetry && (
          <button type="button" className="btn btn-small" onClick={onRetry}>
            Try again
          </button>
        )}
      </div>
    </div>
  );
}

export function Loading({ label = 'Loading…' }: { label?: string }) {
  return (
    <div className="loading" role="status" aria-live="polite">
      <span className="spinner" aria-hidden="true" />
      {label}
    </div>
  );
}

export function Empty({ title, children }: { title: string; children?: ReactNode }) {
  return (
    <div className="empty">
      <strong>{title}</strong>
      {children && <div className="muted">{children}</div>}
    </div>
  );
}

const STATE_CLASS: Record<string, string> = {
  open: 'chip-blue',
  in_review: 'chip-purple',
  mergeable: 'chip-green',
  conflicted: 'chip-red',
  merged: 'chip-gray',
  abandoned: 'chip-gray-muted',
  expired: 'chip-gray-muted',
  folded: 'chip-gray',
};

export function StateChip({ state }: { state: DraftState }) {
  return <span className={`chip ${STATE_CLASS[state] ?? 'chip-gray'}`}>{stateLabel(state)}</span>;
}

/** `main@1847`, linking to the tree at that version. */
export function VersionChip({ version, path, dark }: { version: string; path?: string; dark?: boolean }) {
  const cls = `version-chip mono${dark ? ' version-chip-dark' : ''}`;
  if (path) {
    return (
      <Link className={cls} to={treeHref(path, version)}>
        {version}
      </Link>
    );
  }
  return <span className={cls}>{version}</span>;
}

export function AgentBadge({ by }: { by: Provenance | null | undefined }) {
  const label = agentLabel(by);
  if (!label) return null;
  return (
    <span className="agent-badge" title={by?.agent_session ? `session ${by.agent_session}` : undefined}>
      {label}
    </span>
  );
}

export function Avatar({ principal, agent }: { principal: string; agent?: boolean }) {
  const name = principalName(principal);
  const initials = name.slice(0, 2).toUpperCase();
  return (
    <span className={`avatar${agent ? ' avatar-agent' : ''}`} aria-hidden="true">
      {initials}
    </span>
  );
}

/** Copy-to-clipboard for ids and commands. */
export function CopyButton({ text, label = 'Copy' }: { text: string; label?: string }) {
  const [done, setDone] = useState(false);
  return (
    <button
      type="button"
      className="btn btn-ghost btn-small"
      onClick={() => {
        void navigator.clipboard?.writeText(text).then(() => {
          setDone(true);
          setTimeout(() => setDone(false), 1200);
        });
      }}
    >
      {done ? 'Copied' : label}
    </button>
  );
}

export function Card({ title, children, className, actions }: { title?: ReactNode; children: ReactNode; className?: string; actions?: ReactNode }) {
  return (
    <section className={`card${className ? ` ${className}` : ''}`}>
      {(title || actions) && (
        <div className="card-head">
          {title && <h2>{title}</h2>}
          {actions}
        </div>
      )}
      {children}
    </section>
  );
}
